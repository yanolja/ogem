package auth

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	_ Manager             = (*MemoryManager)(nil)
	_ QuotaReserver       = (*MemoryManager)(nil)
	_ KeyLifecycleManager = (*MemoryManager)(nil)
)

// immutableKeyGetter is an internal fast path for managers that store immutable
// copy-on-write *VirtualKey snapshots, allowing Gate.Authenticate to attach verified
// identities without cloning on every request.
type immutableKeyGetter interface {
	getKeyByValueImmutable(ctx context.Context, keyValue string) (*VirtualKey, error)
}

const (
	maxMemoryAuthSnapKeys  = 4096
	usageCounterShardCount = 32
)

type usageCounterShard struct {
	totalTokens   atomic.Int64
	totalRequests atomic.Int64
	totalCostBits atomic.Uint64 // IEEE-754 float64 bits updated via CAS loop
	lastUsedNanos atomic.Int64  // UnixNano; 0 means nil
	_             [32]byte      // pad to 64 bytes (one cache line)
}

type usageShardToken struct {
	idx uint32
}

var (
	usageShardNext   atomic.Uint32
	usageShardTokens = [usageCounterShardCount]usageShardToken{
		{idx: 0}, {idx: 1}, {idx: 2}, {idx: 3}, {idx: 4}, {idx: 5}, {idx: 6}, {idx: 7},
		{idx: 8}, {idx: 9}, {idx: 10}, {idx: 11}, {idx: 12}, {idx: 13}, {idx: 14}, {idx: 15},
		{idx: 16}, {idx: 17}, {idx: 18}, {idx: 19}, {idx: 20}, {idx: 21}, {idx: 22}, {idx: 23},
		{idx: 24}, {idx: 25}, {idx: 26}, {idx: 27}, {idx: 28}, {idx: 29}, {idx: 30}, {idx: 31},
	}
	usageShardPool = sync.Pool{
		New: func() any {
			idx := (usageShardNext.Add(1) - 1) & (usageCounterShardCount - 1)
			return &usageShardTokens[idx]
		},
	}
)

type memoryAuthEntry struct {
	// Read-mostly metadata isolated on its own cache line so high-RPS SettleUsage
	// counter writes never cause false-sharing cache invalidations on Authenticate/ReserveUsage.
	vk        atomic.Pointer[VirtualKey]
	deleted   atomic.Bool
	stripeIdx uint8
	_         [54]byte

	// Set at most once when lock-free unlimited-key updates touch shards[1..N-1].
	sharded atomic.Bool
	_       [63]byte

	// Per-P cache-line-padded usage shards eliminating 192-core atomic contention on hot keys.
	shards [usageCounterShardCount]usageCounterShard
}

func newMemoryAuthEntry(key *VirtualKey) *memoryAuthEntry {
	e := &memoryAuthEntry{
		stripeIdx: stripeIndexForKeyID(key.ID),
	}
	e.vk.Store(key)
	e.initUsageFromVK(key)
	return e
}

func (e *memoryAuthEntry) initUsageFromVK(key *VirtualKey) {
	for i := 1; i < usageCounterShardCount; i++ {
		e.shards[i].totalTokens.Store(0)
		e.shards[i].totalRequests.Store(0)
		e.shards[i].totalCostBits.Store(0)
		e.shards[i].lastUsedNanos.Store(0)
	}
	e.sharded.Store(false)
	if key == nil || key.UsageStats == nil {
		e.shards[0].totalTokens.Store(0)
		e.shards[0].totalRequests.Store(0)
		e.shards[0].totalCostBits.Store(0)
		e.shards[0].lastUsedNanos.Store(0)
		return
	}
	e.shards[0].totalTokens.Store(key.UsageStats.TotalTokens)
	e.shards[0].totalRequests.Store(key.UsageStats.TotalRequests)
	e.shards[0].totalCostBits.Store(math.Float64bits(key.UsageStats.TotalCost))
	if key.UsageStats.LastUsed != nil {
		e.shards[0].lastUsedNanos.Store(key.UsageStats.LastUsed.UnixNano())
	} else {
		e.shards[0].lastUsedNanos.Store(0)
	}
}

func atomicAddFloat64(dst *atomic.Uint64, delta float64) {
	if delta == 0 {
		return
	}
	for {
		oldBits := dst.Load()
		nextBits := math.Float64bits(math.Float64frombits(oldBits) + delta)
		if dst.CompareAndSwap(oldBits, nextBits) {
			return
		}
	}
}

// addUsageAtomic updates live usage counters using per-P sharding (for lock-free hot paths).
func (e *memoryAuthEntry) addUsageAtomic(tokens, requests int64, cost float64, nowUnixNano int64) {
	tok := usageShardPool.Get().(*usageShardToken)
	idx := tok.idx
	if idx != 0 && !e.sharded.Load() {
		e.sharded.Store(true)
	}
	sh := &e.shards[idx]
	if tokens != 0 {
		sh.totalTokens.Add(tokens)
	}
	if requests != 0 {
		sh.totalRequests.Add(requests)
	}
	if cost != 0 {
		atomicAddFloat64(&sh.totalCostBits, cost)
	}
	if nowUnixNano > 0 {
		sh.lastUsedNanos.Store(nowUnixNano)
	}
	usageShardPool.Put(tok)
}

// addUsagePrimary updates shard 0 directly when the caller already holds the per-key stripe lock.
func (e *memoryAuthEntry) addUsagePrimary(tokens, requests int64, cost float64, nowUnixNano int64) {
	sh := &e.shards[0]
	if tokens != 0 {
		sh.totalTokens.Add(tokens)
	}
	if requests != 0 {
		sh.totalRequests.Add(requests)
	}
	if cost != 0 {
		atomicAddFloat64(&sh.totalCostBits, cost)
	}
	if nowUnixNano > 0 {
		sh.lastUsedNanos.Store(nowUnixNano)
	}
}

func (e *memoryAuthEntry) resetUsageAtomic() {
	if !e.sharded.Load() {
		e.shards[0].totalTokens.Store(0)
		e.shards[0].totalRequests.Store(0)
		e.shards[0].totalCostBits.Store(0)
		return
	}
	for i := range e.shards {
		e.shards[i].totalTokens.Store(0)
		e.shards[i].totalRequests.Store(0)
		e.shards[i].totalCostBits.Store(0)
	}
}

func (e *memoryAuthEntry) restoreUsageAtomic(tokens, requests int64, cost float64) {
	if e.sharded.Load() {
		for i := 1; i < usageCounterShardCount; i++ {
			e.shards[i].totalTokens.Store(0)
			e.shards[i].totalRequests.Store(0)
			e.shards[i].totalCostBits.Store(0)
		}
	}
	e.shards[0].totalTokens.Store(tokens)
	e.shards[0].totalRequests.Store(requests)
	e.shards[0].totalCostBits.Store(math.Float64bits(cost))
}

func (e *memoryAuthEntry) liveUsageTotals() (int64, int64, float64) {
	if !e.sharded.Load() {
		return e.shards[0].totalTokens.Load(),
			e.shards[0].totalRequests.Load(),
			math.Float64frombits(e.shards[0].totalCostBits.Load())
	}
	var tokens, requests int64
	var cost float64
	for i := range e.shards {
		tokens += e.shards[i].totalTokens.Load()
		requests += e.shards[i].totalRequests.Load()
		cost += math.Float64frombits(e.shards[i].totalCostBits.Load())
	}
	return tokens, requests, cost
}

func (e *memoryAuthEntry) cloneWithLiveUsage(src *VirtualKey) *VirtualKey {
	if src == nil {
		return nil
	}
	if e == nil {
		return cloneVirtualKey(src)
	}
	if !e.sharded.Load() {
		return cloneVirtualKeyWithOverlay(
			src,
			e.shards[0].totalTokens.Load(),
			e.shards[0].totalRequests.Load(),
			math.Float64frombits(e.shards[0].totalCostBits.Load()),
			e.shards[0].lastUsedNanos.Load(),
		)
	}
	var tokens, requests, lastUsed int64
	var cost float64
	for i := range e.shards {
		tokens += e.shards[i].totalTokens.Load()
		requests += e.shards[i].totalRequests.Load()
		cost += math.Float64frombits(e.shards[i].totalCostBits.Load())
		if lu := e.shards[i].lastUsedNanos.Load(); lu > lastUsed {
			lastUsed = lu
		}
	}
	return cloneVirtualKeyWithOverlay(src, tokens, requests, cost, lastUsed)
}

type memoryAuthSnapshot struct {
	byValue     map[string]*memoryAuthEntry
	byGraceHash map[string]*memoryAuthEntry
	byID        map[string]*memoryAuthEntry
}

type keyReservationTotals struct {
	requests int64
	tokens   int64
	cost     float64
}

type MemoryManager struct {
	keys         map[string]*VirtualKey
	keyMap       map[string]string
	graceHashMap map[string]string
	authEntries  map[string]*memoryAuthEntry
	authSnap     atomic.Pointer[memoryAuthSnapshot]
	stripes      [keyLockStripeCount]keyLockStripe
	resSeq       atomic.Uint64
	mutex        sync.RWMutex
	persistMu    sync.Mutex
	store        KeyPersistence
	logger       *slog.Logger
}

func NewMemoryManager() *MemoryManager {
	return &MemoryManager{
		keys:         make(map[string]*VirtualKey),
		keyMap:       make(map[string]string),
		graceHashMap: make(map[string]string),
		authEntries:  make(map[string]*memoryAuthEntry),
	}
}

// NewPersistentMemoryManager creates a MemoryManager backed by store and preloads
// existing virtual keys from store. Fails closed if store is nil or loading fails.
func NewPersistentMemoryManager(store KeyPersistence, logger *slog.Logger) (*MemoryManager, error) {
	if store == nil {
		return nil, fmt.Errorf("key persistence store must not be nil")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loaded, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual keys: %w", err)
	}

	m := &MemoryManager{
		keys:         make(map[string]*VirtualKey, len(loaded)),
		keyMap:       make(map[string]string, len(loaded)),
		graceHashMap: make(map[string]string),
		authEntries:  make(map[string]*memoryAuthEntry, len(loaded)),
		store:        store,
		logger:       logger,
	}

	for _, k := range loaded {
		if k == nil || k.ID == "" || k.Key == "" {
			continue
		}
		cloned := cloneVirtualKey(k)
		if cloned.UsageStats == nil {
			cloned.UsageStats = &UsageStats{}
		}
		if cloned.KeyPrefix == "" {
			cloned.KeyPrefix = FormatKeyPrefix(cloned.Key)
		}
		m.keys[cloned.ID] = cloned
		m.keyMap[cloned.Key] = cloned.ID
		m.authEntries[cloned.ID] = newMemoryAuthEntry(cloned)
		if cloned.RotatedFrom != "" && cloned.GraceUntil != nil {
			m.graceHashMap[cloned.RotatedFrom] = cloned.ID
		}
	}
	m.publishAuthSnapLocked()

	return m, nil
}

func (m *MemoryManager) publishAuthSnapLocked() {
	if m.authEntries == nil {
		m.authEntries = make(map[string]*memoryAuthEntry, len(m.keys))
	}
	for id := range m.authEntries {
		if _, ok := m.keys[id]; !ok {
			delete(m.authEntries, id)
		}
	}
	for id, vk := range m.keys {
		entry := m.authEntries[id]
		if entry == nil {
			entry = newMemoryAuthEntry(vk)
			m.authEntries[id] = entry
		} else {
			entry.deleted.Store(false)
			entry.vk.Store(vk)
		}
	}
	if len(m.keys) > maxMemoryAuthSnapKeys {
		m.authSnap.Store(nil)
		return
	}
	byVal := make(map[string]*memoryAuthEntry, len(m.keyMap))
	for rawVal, id := range m.keyMap {
		if entry, ok := m.authEntries[id]; ok {
			byVal[rawVal] = entry
		}
	}
	byID := make(map[string]*memoryAuthEntry, len(m.authEntries))
	for id, entry := range m.authEntries {
		byID[id] = entry
	}
	var byGrace map[string]*memoryAuthEntry
	if len(m.graceHashMap) > 0 {
		byGrace = make(map[string]*memoryAuthEntry, len(m.graceHashMap))
		for h, id := range m.graceHashMap {
			if entry, ok := m.authEntries[id]; ok {
				byGrace[h] = entry
			}
		}
	}
	m.authSnap.Store(&memoryAuthSnapshot{
		byValue:     byVal,
		byGraceHash: byGrace,
		byID:        byID,
	})
}

func (m *MemoryManager) updateAuthEntryLocked(keyID string, vk *VirtualKey) {
	if entry := m.authEntries[keyID]; entry != nil {
		entry.vk.Store(vk)
	}
}

func (m *MemoryManager) snapshotLocked() []*VirtualKey {
	snapshot := make([]*VirtualKey, 0, len(m.keys))
	for id, key := range m.keys {
		snapshot = append(snapshot, m.authEntries[id].cloneWithLiveUsage(key))
	}
	return snapshot
}

func (m *MemoryManager) lockPersist() func() {
	if m.store == nil {
		return func() {}
	}
	m.persistMu.Lock()
	return m.persistMu.Unlock
}

func (m *MemoryManager) CreateKey(ctx context.Context, req *KeyRequest) (*VirtualKey, error) {
	if req == nil {
		return nil, fmt.Errorf("key request must not be nil")
	}

	keyID, err := GenerateKeyID()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key ID: %w", err)
	}

	keyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	now := time.Now()
	key := &VirtualKey{
		ID:             keyID,
		Key:            keyValue,
		KeyPrefix:      FormatKeyPrefix(keyValue),
		Name:           req.Name,
		Description:    req.Description,
		OrgID:          req.OrgID,
		TeamID:         req.TeamID,
		UserID:         req.UserID,
		BudgetDuration: req.BudgetDuration,
		SoftBudgetPct:  req.SoftBudgetPct,
		CreatedAt:      now,
		IsActive:       true,
		UsageStats: &UsageStats{
			TotalTokens:   0,
			TotalRequests: 0,
			TotalCost:     0,
		},
	}
	if req.Models != nil {
		key.Models = make([]string, len(req.Models))
		copy(key.Models, req.Models)
	}
	if req.MaxTokens != nil {
		v := *req.MaxTokens
		key.MaxTokens = &v
	}
	if req.MaxRequests != nil {
		v := *req.MaxRequests
		key.MaxRequests = &v
	}
	if req.MaxRPM != nil {
		v := *req.MaxRPM
		key.MaxRPM = &v
	}
	if req.MaxTPM != nil {
		v := *req.MaxTPM
		key.MaxTPM = &v
	}
	if req.Budget != nil {
		v := *req.Budget
		key.Budget = &v
	}
	if req.BudgetDuration > 0 {
		resetAt := now.Add(req.BudgetDuration)
		key.BudgetResetAt = &resetAt
	}
	if req.Metadata != nil {
		key.Metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			key.Metadata[k] = v
		}
	}
	if req.ExpiresAt != nil {
		t := *req.ExpiresAt
		key.ExpiresAt = &t
	}

	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	m.keys[keyID] = key
	m.keyMap[keyValue] = keyID
	m.publishAuthSnapLocked()
	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			delete(m.keys, keyID)
			delete(m.keyMap, keyValue)
			m.publishAuthSnapLocked()
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key: %w", err)
		}
	}

	return cloned, nil
}

func (m *MemoryManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	if snap := m.authSnap.Load(); snap != nil {
		entry, exists := snap.byID[keyID]
		if !exists || entry.deleted.Load() {
			return nil, fmt.Errorf("key not found")
		}
		if key := entry.vk.Load(); key != nil {
			return entry.cloneWithLiveUsage(key), nil
		}
		return nil, fmt.Errorf("key not found")
	}

	m.mutex.RLock()
	key, exists := m.keys[keyID]
	entry := m.authEntries[keyID]
	m.mutex.RUnlock()
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	return entry.cloneWithLiveUsage(key), nil
}

func (m *MemoryManager) lookupKeyByValueLocked(keyValue string, now time.Time) (*VirtualKey, string, bool) {
	if keyID, exists := m.keyMap[keyValue]; exists {
		if key, ok := m.keys[keyID]; ok {
			return key, keyID, true
		}
		return nil, "", false
	}
	if len(m.graceHashMap) > 0 && keyValue != "" {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		h := hashKeyValue(keyValue)
		if keyID, exists := m.graceHashMap[h]; exists {
			if key, ok := m.keys[keyID]; ok && key.RotatedFrom == h && key.GraceUntil != nil && now.Before(*key.GraceUntil) {
				return key, keyID, true
			}
		}
	}
	return nil, "", false
}

func (m *MemoryManager) lookupEntryByValue(keyValue string) (*memoryAuthEntry, *VirtualKey, bool) {
	if snap := m.authSnap.Load(); snap != nil {
		if entry, ok := snap.byValue[keyValue]; ok && !entry.deleted.Load() {
			if key := entry.vk.Load(); key != nil {
				return entry, key, true
			}
		}
		if len(snap.byGraceHash) > 0 && keyValue != "" {
			h := hashKeyValue(keyValue)
			if entry, ok := snap.byGraceHash[h]; ok && !entry.deleted.Load() {
				if key := entry.vk.Load(); key != nil && key.RotatedFrom == h && key.GraceUntil != nil && time.Now().UTC().Before(*key.GraceUntil) {
					return entry, key, true
				}
			}
		}
		return nil, nil, false
	}

	m.mutex.RLock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, time.Time{})
	var entry *memoryAuthEntry
	if exists {
		entry = m.authEntries[keyID]
	}
	m.mutex.RUnlock()
	if !exists || entry == nil || entry.deleted.Load() {
		return nil, nil, false
	}
	return entry, key, true
}

func (m *MemoryManager) lookupEntryByID(keyID string) (*memoryAuthEntry, bool) {
	if snap := m.authSnap.Load(); snap != nil {
		entry, ok := snap.byID[keyID]
		if !ok || entry == nil || entry.deleted.Load() {
			return nil, false
		}
		return entry, true
	}

	m.mutex.RLock()
	entry, ok := m.authEntries[keyID]
	m.mutex.RUnlock()
	if !ok || entry == nil || entry.deleted.Load() {
		return nil, false
	}
	return entry, true
}

func (m *MemoryManager) getKeyByValueImmutable(_ context.Context, keyValue string) (*VirtualKey, error) {
	_, key, ok := m.lookupEntryByValue(keyValue)
	if !ok {
		return nil, fmt.Errorf("key not found")
	}
	return key, nil
}

func (m *MemoryManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	entry, key, ok := m.lookupEntryByValue(keyValue)
	if !ok {
		return nil, fmt.Errorf("key not found")
	}
	return entry.cloneWithLiveUsage(key), nil
}

func (m *MemoryManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	keys := make([]*VirtualKey, 0, len(m.keys))
	for id, key := range m.keys {
		keys = append(keys, m.authEntries[id].cloneWithLiveUsage(key))
	}

	return keys, nil
}

func (m *MemoryManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error) {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	previous := key
	entry := m.authEntries[keyID]
	next := entry.cloneWithLiveUsage(key)
	applySQLKeyUpdates(next, updates, time.Now().UTC())
	m.keys[keyID] = next
	m.updateAuthEntryLocked(keyID, next)

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.updateAuthEntryLocked(keyID, previous)
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key update: %w", err)
		}
	}

	return entry.cloneWithLiveUsage(next), nil
}

func applyKeyUpdatesLocked(key *VirtualKey, updates map[string]interface{}) {
	if name, ok := updates["name"].(string); ok {
		key.Name = name
	}
	if description, ok := updates["description"].(string); ok {
		key.Description = description
	}
	if models, ok := updates["models"].([]string); ok {
		if models == nil {
			key.Models = nil
		} else {
			copied := make([]string, len(models))
			copy(copied, models)
			key.Models = copied
		}
	}
	if maxTokens, ok := updates["max_tokens"].(*int64); ok {
		if maxTokens == nil {
			key.MaxTokens = nil
		} else {
			v := *maxTokens
			key.MaxTokens = &v
		}
	}
	if maxRequests, ok := updates["max_requests"].(*int64); ok {
		if maxRequests == nil {
			key.MaxRequests = nil
		} else {
			v := *maxRequests
			key.MaxRequests = &v
		}
	}
	if budget, ok := updates["budget"].(*float64); ok {
		if budget == nil {
			key.Budget = nil
		} else {
			v := *budget
			key.Budget = &v
		}
	}
	budgetResetUpdated := false
	if resetAt, ok := updates["budget_reset_at"].(*time.Time); ok {
		budgetResetUpdated = true
		if resetAt == nil {
			key.BudgetResetAt = nil
		} else {
			t := *resetAt
			key.BudgetResetAt = &t
		}
	}
	if duration, ok := updates["budget_duration"].(time.Duration); ok {
		key.BudgetDuration = duration
		if duration <= 0 {
			key.BudgetResetAt = nil
		} else if !budgetResetUpdated && key.BudgetResetAt == nil {
			t := time.Now().Add(duration)
			key.BudgetResetAt = &t
		}
	} else if durationPtr, ok := updates["budget_duration"].(*time.Duration); ok {
		if durationPtr == nil || *durationPtr <= 0 {
			key.BudgetDuration = 0
			key.BudgetResetAt = nil
		} else {
			key.BudgetDuration = *durationPtr
			if !budgetResetUpdated && key.BudgetResetAt == nil {
				t := time.Now().Add(*durationPtr)
				key.BudgetResetAt = &t
			}
		}
	}
	if metadata, ok := updates["metadata"].(map[string]string); ok {
		if metadata == nil {
			key.Metadata = nil
		} else {
			copied := make(map[string]string, len(metadata))
			for k, v := range metadata {
				copied[k] = v
			}
			key.Metadata = copied
		}
	}
	if expiresAt, ok := updates["expires_at"].(*time.Time); ok {
		if expiresAt == nil {
			key.ExpiresAt = nil
		} else {
			t := *expiresAt
			key.ExpiresAt = &t
		}
	}
	if isActive, ok := updates["is_active"].(bool); ok {
		key.IsActive = isActive
	}
}

func (m *MemoryManager) DeleteKey(ctx context.Context, keyID string) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	previous := key
	prevEntry := m.authEntries[keyID]
	if prevEntry != nil {
		prevEntry.deleted.Store(true)
	}
	delete(m.keys, keyID)
	delete(m.keyMap, key.Key)
	if key.RotatedFrom != "" {
		delete(m.graceHashMap, key.RotatedFrom)
	}
	stripe := &m.stripes[stripeIndexForKeyID(keyID)]
	stripe.mu.Lock()
	stripe.clearKeyLocked(keyID)
	stripe.mu.Unlock()
	m.publishAuthSnapLocked()
	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.keyMap[previous.Key] = keyID
			if prevEntry != nil {
				prevEntry.deleted.Store(false)
				m.authEntries[keyID] = prevEntry
			}
			if previous.RotatedFrom != "" && previous.GraceUntil != nil {
				m.graceHashMap[previous.RotatedFrom] = keyID
			}
			m.publishAuthSnapLocked()
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key deletion: %w", err)
		}
	}

	return nil
}

func (m *MemoryManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	now := time.Now().UTC()

	// Lock-free fast path via authSnap / atomic usage counters + per-key stripe when reservations exist.
	entry, key, ok := m.lookupEntryByValue(keyValue)
	if !ok {
		return nil, fmt.Errorf("key not found")
	}

	if !needsBudgetRollover(key, now) {
		stripe := &m.stripes[entry.stripeIdx]
		if stripe.activeReservations.Load() == 0 {
			usedTok, usedReq, usedCost := entry.liveUsageTotals()
			if err := validateVirtualKeyWithTotals(key, modelName, now, usedTok, usedReq, usedCost, nil, 0, 0, 0); err != nil {
				return nil, err
			}
			return entry.cloneWithLiveUsage(key), nil
		}
		stripe.mu.RLock()
		usedTok, usedReq, usedCost := entry.liveUsageTotals()
		err := validateVirtualKeyWithTotals(key, modelName, now, usedTok, usedReq, usedCost, stripe.reserved[key.ID], 0, 0, 0)
		stripe.mu.RUnlock()
		if err != nil {
			return nil, err
		}
		return entry.cloneWithLiveUsage(key), nil
	}

	// Slow path: acquire write lock to roll over expired budget window atomically.
	if m.store != nil {
		m.persistMu.Lock()
		defer m.persistMu.Unlock()
	}

	m.mutex.Lock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}
	entry = m.authEntries[keyID]
	stripe := &m.stripes[entry.stripeIdx]
	stripe.mu.Lock()

	var snapshot []*VirtualKey
	if needsBudgetRollover(key, now) {
		next := entry.cloneWithLiveUsage(key)
		rolloverBudgetWindowLocked(next, now)
		entry.resetUsageAtomic()
		m.keys[keyID] = next
		key = next
		entry.vk.Store(next)
		if m.store != nil {
			snapshot = m.snapshotLocked()
		}
	}

	usedTok, usedReq, usedCost := entry.liveUsageTotals()
	err := validateVirtualKeyWithTotals(key, modelName, now, usedTok, usedReq, usedCost, stripe.reserved[keyID], 0, 0, 0)
	stripe.mu.Unlock()
	m.mutex.Unlock()

	if snapshot != nil {
		if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
		}
	}

	if err != nil {
		return nil, err
	}
	return entry.cloneWithLiveUsage(key), nil
}

func sanitizeNonNegativeInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func sanitizeNonNegativeFloat64(v float64) float64 {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func hasNoQuotaLimits(key *VirtualKey) bool {
	return key.MaxTokens == nil && key.MaxRequests == nil && key.Budget == nil && key.BudgetDuration <= 0
}

// ReserveUsage atomically validates the key and reserves quota for an in-flight request
// so concurrent requests cannot overspend MaxRequests, MaxTokens, or Budget.
func (m *MemoryManager) ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error) {
	estTokens = sanitizeNonNegativeInt64(estTokens)
	estCost = sanitizeNonNegativeFloat64(estCost)

	entry, key, ok := m.lookupEntryByValue(keyValue)
	if !ok {
		return nil, QuotaReservation{}, fmt.Errorf("key not found")
	}

	var now time.Time
	if key.ExpiresAt != nil || (key.BudgetDuration > 0 && key.BudgetResetAt != nil) {
		now = time.Now().UTC()
	}

	// Zero-lock, zero-alloc fast path for unlimited keys without budget rollover windows.
	if hasNoQuotaLimits(key) {
		if err := validateVirtualKeyMeta(key, model, now); err != nil {
			return nil, QuotaReservation{}, err
		}
		return key, QuotaReservation{
			ID:               noopReservationID,
			KeyID:            key.ID,
			ReservedTokens:   estTokens,
			ReservedCost:     estCost,
			ReservedRequests: 1,
		}, nil
	}

	// Striped zero-global-lock, zero-alloc path for quota-limited keys when no rollover is due.
	if !needsBudgetRollover(key, now) {
		if err := validateVirtualKeyMeta(key, model, now); err != nil {
			return nil, QuotaReservation{}, err
		}
		stripe := &m.stripes[entry.stripeIdx]
		stripe.mu.Lock()
		if entry.deleted.Load() {
			stripe.mu.Unlock()
			return nil, QuotaReservation{}, fmt.Errorf("key not found")
		}
		key = entry.vk.Load()
		if key == nil {
			stripe.mu.Unlock()
			return nil, QuotaReservation{}, fmt.Errorf("key not found")
		}
		if key.ExpiresAt != nil || (key.BudgetDuration > 0 && key.BudgetResetAt != nil) {
			if now.IsZero() {
				now = time.Now().UTC()
			}
		}
		if !needsBudgetRollover(key, now) {
			if err := validateVirtualKeyMeta(key, model, now); err != nil {
				stripe.mu.Unlock()
				return nil, QuotaReservation{}, err
			}
			usedTok, usedReq, usedCost := entry.liveUsageTotals()
			if err := validateVirtualKeyQuota(key, usedTok, usedReq, usedCost, stripe.reserved[key.ID], 1, estTokens, estCost); err != nil {
				stripe.mu.Unlock()
				return nil, QuotaReservation{}, err
			}
			seq := m.resSeq.Add(1)
			res := QuotaReservation{
				ID:               getMemReservationSlotID(seq),
				KeyID:            key.ID,
				ReservedTokens:   estTokens,
				ReservedCost:     estCost,
				ReservedRequests: 1,
				seq:              seq,
			}
			stripe.addReservationLocked(seq, res)
			stripe.mu.Unlock()
			return key, res, nil
		}
		stripe.mu.Unlock()
	}

	// Slow path: budget rollover due; follow global lock order persistMu -> mutex -> stripe.mu.
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if m.store != nil {
		m.persistMu.Lock()
		defer m.persistMu.Unlock()
	}

	m.mutex.Lock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return nil, QuotaReservation{}, fmt.Errorf("key not found")
	}
	entry = m.authEntries[keyID]
	stripe := &m.stripes[entry.stripeIdx]
	stripe.mu.Lock()

	var snapshot []*VirtualKey
	if needsBudgetRollover(key, now) {
		next := entry.cloneWithLiveUsage(key)
		rolloverBudgetWindowLocked(next, now)
		entry.resetUsageAtomic()
		m.keys[keyID] = next
		key = next
		entry.vk.Store(next)
		if m.store != nil {
			snapshot = m.snapshotLocked()
		}
	}

	usedTok, usedReq, usedCost := entry.liveUsageTotals()
	if err := validateVirtualKeyWithTotals(key, model, now, usedTok, usedReq, usedCost, stripe.reserved[keyID], 1, estTokens, estCost); err != nil {
		stripe.mu.Unlock()
		m.mutex.Unlock()
		if snapshot != nil {
			if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
				m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
			}
		}
		return nil, QuotaReservation{}, err
	}

	seq := m.resSeq.Add(1)
	res := QuotaReservation{
		ID:               getMemReservationSlotID(seq),
		KeyID:            keyID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
		seq:              seq,
	}
	stripe.addReservationLocked(seq, res)
	stripe.mu.Unlock()
	m.mutex.Unlock()

	if snapshot != nil {
		if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
		}
	}

	return key, res, nil
}

// SettleUsage atomically releases res and commits actualTokens and actualCost to the key's usage stats.
func (m *MemoryManager) SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error {
	actualTokens = sanitizeNonNegativeInt64(actualTokens)
	actualCost = sanitizeNonNegativeFloat64(actualCost)
	if res.KeyID == "" {
		return fmt.Errorf("invalid quota reservation: missing key ID")
	}

	// Fast path when no persistence store is configured (0 global mutex locks, 0 allocs).
	if m.store == nil {
		entry, ok := m.lookupEntryByID(res.KeyID)
		if !ok {
			if res.ID != "" && res.ID != noopReservationID {
				stripe := &m.stripes[stripeIndexForKeyID(res.KeyID)]
				stripe.mu.Lock()
				_, removed := stripe.removeReservationByResLocked(res, "res_")
				stripe.mu.Unlock()
				if !removed {
					return nil
				}
			}
			return fmt.Errorf("key not found")
		}

		now := time.Now()
		key := entry.vk.Load()
		if key != nil && !needsBudgetRollover(key, now) {
			// Unlimited / direct settle: completely lock-free atomic counter update.
			if res.ID == "" || res.ID == noopReservationID {
				reqDelta := res.ReservedRequests
				if reqDelta <= 0 {
					reqDelta = 1
				}
				entry.addUsageAtomic(actualTokens, reqDelta, actualCost, now.UnixNano())
				return nil
			}

			// Quota-limited settle: hold only the per-key stripe lock while releasing reservation
			// and committing actual usage atomically so concurrent ReserveUsage never sees a gap.
			stripe := &m.stripes[entry.stripeIdx]
			stripe.mu.Lock()
			active, removed := stripe.removeReservationByResLocked(res, "res_")
			if !removed {
				stripe.mu.Unlock()
				return nil
			}
			if entry.deleted.Load() {
				stripe.mu.Unlock()
				return fmt.Errorf("key not found")
			}
			key = entry.vk.Load()
			if key == nil {
				stripe.mu.Unlock()
				return fmt.Errorf("key not found")
			}
			reqDelta := active.ReservedRequests
			if reqDelta <= 0 {
				reqDelta = res.ReservedRequests
			}
			if reqDelta <= 0 {
				reqDelta = 1
			}
			if !needsBudgetRollover(key, now) {
				entry.addUsagePrimary(actualTokens, reqDelta, actualCost, now.UnixNano())
				stripe.mu.Unlock()
				return nil
			}
			// Rare rollover race: fall through with res already removed (clear res.ID so slow path won't skip).
			stripe.mu.Unlock()
			res.ID = ""
			res.seq = 0
			res.ReservedRequests = reqDelta
		}
	}

	// Slow path: persistence enabled or budget rollover due.
	if m.store != nil {
		m.persistMu.Lock()
		defer m.persistMu.Unlock()
	}

	m.mutex.Lock()
	stripe := &m.stripes[stripeIndexForKeyID(res.KeyID)]
	stripe.mu.Lock()

	reqDelta := res.ReservedRequests
	if res.ID != "" && res.ID != noopReservationID {
		active, ok := stripe.removeReservationByResLocked(res, "res_")
		if !ok {
			stripe.mu.Unlock()
			m.mutex.Unlock()
			return nil
		}
		if active.ReservedRequests > 0 {
			reqDelta = active.ReservedRequests
		}
	}
	if reqDelta <= 0 {
		reqDelta = 1
	}

	key, exists := m.keys[res.KeyID]
	if !exists {
		stripe.mu.Unlock()
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}
	entry := m.authEntries[res.KeyID]

	now := time.Now()
	if needsBudgetRollover(key, now) {
		next := entry.cloneWithLiveUsage(key)
		rolloverBudgetWindowLocked(next, now)
		entry.resetUsageAtomic()
		m.keys[res.KeyID] = next
		entry.vk.Store(next)
	}
	entry.addUsagePrimary(actualTokens, reqDelta, actualCost, now.UnixNano())
	stripe.mu.Unlock()

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			return fmt.Errorf("failed to persist virtual key usage: %w", err)
		}
	}

	return nil
}

// ReleaseReservation releases an active reservation without recording usage (e.g. on dispatch error).
func (m *MemoryManager) ReleaseReservation(_ context.Context, res QuotaReservation) {
	if res.ID == "" || res.ID == noopReservationID {
		return
	}
	if res.KeyID != "" {
		stripe := &m.stripes[stripeIndexForKeyID(res.KeyID)]
		stripe.mu.Lock()
		stripe.removeReservationByResLocked(res, "res_")
		stripe.mu.Unlock()
		return
	}
	for i := range m.stripes {
		stripe := &m.stripes[i]
		stripe.mu.Lock()
		_, removed := stripe.removeReservationByResLocked(res, "res_")
		stripe.mu.Unlock()
		if removed {
			return
		}
	}
}

func needsBudgetRollover(key *VirtualKey, now time.Time) bool {
	return key.BudgetDuration > 0 && key.BudgetResetAt != nil && !now.Before(*key.BudgetResetAt)
}

func advanceBudgetReset(current time.Time, duration time.Duration, now time.Time) time.Time {
	nextReset := current
	for !nextReset.After(now) {
		nextReset = nextReset.Add(duration)
	}
	return nextReset
}

func rolloverBudgetWindowLocked(key *VirtualKey, now time.Time) {
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	key.UsageStats.TotalTokens = 0
	key.UsageStats.TotalRequests = 0
	key.UsageStats.TotalCost = 0

	nextReset := advanceBudgetReset(*key.BudgetResetAt, key.BudgetDuration, now)
	key.BudgetResetAt = &nextReset
}

func validateVirtualKeyMeta(key *VirtualKey, modelName string, now time.Time) error {
	if key.Blocked {
		if key.BlockedReason != "" {
			return fmt.Errorf("key is blocked: %s", key.BlockedReason)
		}
		return fmt.Errorf("key is blocked")
	}

	if !key.IsActive {
		return fmt.Errorf("key is inactive")
	}

	if key.ExpiresAt != nil && now.After(*key.ExpiresAt) {
		return fmt.Errorf("key has expired")
	}

	if len(key.Models) > 0 {
		allowed := false
		for _, allowedModel := range key.Models {
			if matchesAllowedModel(allowedModel, modelName) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("model %s not allowed for this key", modelName)
		}
	}
	return nil
}

func validateVirtualKeyQuota(
	key *VirtualKey,
	usedTokens, usedRequests int64,
	usedCost float64,
	resTotals *keyReservationTotals,
	addRequests int64,
	addTokens int64,
	addCost float64,
) error {
	var resTokens, resRequests int64
	var resCost float64
	if resTotals != nil {
		resTokens = resTotals.tokens
		resRequests = resTotals.requests
		resCost = resTotals.cost
	}

	if key.MaxTokens != nil {
		if usedTokens+resTokens >= *key.MaxTokens || (addTokens > 0 && usedTokens+resTokens+addTokens > *key.MaxTokens) {
			return fmt.Errorf("token limit exceeded")
		}
	}

	if key.MaxRequests != nil {
		if usedRequests+resRequests >= *key.MaxRequests || (addRequests > 0 && usedRequests+resRequests+addRequests > *key.MaxRequests) {
			return fmt.Errorf("request limit exceeded")
		}
	}

	if key.Budget != nil {
		if usedCost+resCost >= *key.Budget || (addCost > 0 && usedCost+resCost+addCost > *key.Budget) {
			return fmt.Errorf("budget limit exceeded")
		}
	}

	return nil
}

func validateVirtualKeyWithTotals(
	key *VirtualKey,
	modelName string,
	now time.Time,
	usedTokens, usedRequests int64,
	usedCost float64,
	resTotals *keyReservationTotals,
	addRequests int64,
	addTokens int64,
	addCost float64,
) error {
	if err := validateVirtualKeyMeta(key, modelName, now); err != nil {
		return err
	}
	return validateVirtualKeyQuota(key, usedTokens, usedRequests, usedCost, resTotals, addRequests, addTokens, addCost)
}

func validateVirtualKeyWithReservationLocked(
	key *VirtualKey,
	modelName string,
	now time.Time,
	resTotals *keyReservationTotals,
	addRequests int64,
	addTokens int64,
	addCost float64,
) error {
	var usedTokens, usedRequests int64
	var usedCost float64
	if key.UsageStats != nil {
		usedTokens = key.UsageStats.TotalTokens
		usedRequests = key.UsageStats.TotalRequests
		usedCost = key.UsageStats.TotalCost
	}
	return validateVirtualKeyWithTotals(key, modelName, now, usedTokens, usedRequests, usedCost, resTotals, addRequests, addTokens, addCost)
}

func (m *MemoryManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	now := time.Now().UTC()

	// Fast path when no persistence store is configured (0 global mutex locks, 0 allocs).
	if m.store == nil {
		entry, key, ok := m.lookupEntryByValue(keyValue)
		if !ok {
			return fmt.Errorf("key not found")
		}
		if !needsBudgetRollover(key, now) {
			if hasNoQuotaLimits(key) {
				entry.addUsageAtomic(tokens, 1, cost, now.UnixNano())
				return nil
			}
			stripe := &m.stripes[entry.stripeIdx]
			stripe.mu.Lock()
			if entry.deleted.Load() {
				stripe.mu.Unlock()
				return fmt.Errorf("key not found")
			}
			key = entry.vk.Load()
			if key != nil && !needsBudgetRollover(key, now) {
				entry.addUsagePrimary(tokens, 1, cost, now.UnixNano())
				stripe.mu.Unlock()
				return nil
			}
			stripe.mu.Unlock()
		}
	}

	if m.store != nil {
		m.persistMu.Lock()
		defer m.persistMu.Unlock()
	}

	m.mutex.Lock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}
	entry := m.authEntries[keyID]
	stripe := &m.stripes[entry.stripeIdx]
	stripe.mu.Lock()

	if needsBudgetRollover(key, now) {
		next := entry.cloneWithLiveUsage(key)
		rolloverBudgetWindowLocked(next, now)
		entry.resetUsageAtomic()
		m.keys[keyID] = next
		entry.vk.Store(next)
	}
	entry.addUsagePrimary(tokens, 1, cost, now.UnixNano())
	stripe.mu.Unlock()

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			return fmt.Errorf("failed to persist virtual key usage: %w", err)
		}
	}

	return nil
}

// BlockKey blocks keyID immediately with an optional reason.
func (m *MemoryManager) BlockKey(ctx context.Context, keyID string, reason string) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	previous := key
	next := cloneVirtualKey(key)
	next.Blocked = true
	next.BlockedReason = strings.TrimSpace(reason)
	m.keys[keyID] = next
	m.updateAuthEntryLocked(keyID, next)

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.updateAuthEntryLocked(keyID, previous)
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key block: %w", err)
		}
	}
	return nil
}

// UnblockKey clears the blocked state on keyID.
func (m *MemoryManager) UnblockKey(ctx context.Context, keyID string) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	previous := key
	next := cloneVirtualKey(key)
	next.Blocked = false
	next.BlockedReason = ""
	m.keys[keyID] = next
	m.updateAuthEntryLocked(keyID, next)

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.updateAuthEntryLocked(keyID, previous)
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key unblock: %w", err)
		}
	}
	return nil
}

// ResetBudget zeroes accumulated usage counters for keyID and advances BudgetResetAt if configured.
func (m *MemoryManager) ResetBudget(ctx context.Context, keyID string) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	previous := key
	entry := m.authEntries[keyID]
	stripe := &m.stripes[entry.stripeIdx]
	stripe.mu.Lock()
	prevTokens, prevRequests, prevCost := entry.liveUsageTotals()
	next := entry.cloneWithLiveUsage(key)
	if next.UsageStats == nil {
		next.UsageStats = &UsageStats{}
	}
	next.UsageStats.TotalTokens = 0
	next.UsageStats.TotalRequests = 0
	next.UsageStats.TotalCost = 0
	if next.BudgetDuration > 0 {
		nextReset := time.Now().UTC().Add(next.BudgetDuration)
		next.BudgetResetAt = &nextReset
	}
	entry.resetUsageAtomic()
	m.keys[keyID] = next
	entry.vk.Store(next)
	stripe.mu.Unlock()

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			stripe.mu.Lock()
			m.keys[keyID] = previous
			entry.restoreUsageAtomic(prevTokens, prevRequests, prevCost)
			entry.vk.Store(previous)
			stripe.mu.Unlock()
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key budget reset: %w", err)
		}
	}

	return nil
}

// RotateKey replaces the secret API key material for keyID with a newly generated key.
// When gracePeriod > 0, the previous secret remains valid until now + gracePeriod.
func (m *MemoryManager) RotateKey(ctx context.Context, keyID string, gracePeriod time.Duration) (*VirtualKey, error) {
	newKeyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	previous := key
	entry := m.authEntries[keyID]
	next := entry.cloneWithLiveUsage(key)
	oldKeyValue := next.Key
	prevRotatedFrom := next.RotatedFrom

	delete(m.keyMap, oldKeyValue)
	if prevRotatedFrom != "" {
		delete(m.graceHashMap, prevRotatedFrom)
	}

	next.Key = newKeyValue
	next.KeyPrefix = FormatKeyPrefix(newKeyValue)
	m.keyMap[newKeyValue] = keyID

	var newGraceHash string
	if gracePeriod > 0 {
		t := time.Now().UTC().Add(gracePeriod)
		newGraceHash = hashKeyValue(oldKeyValue)
		next.RotatedFrom = newGraceHash
		next.GraceUntil = &t
		if m.graceHashMap == nil {
			m.graceHashMap = make(map[string]string)
		}
		m.graceHashMap[newGraceHash] = keyID
	} else {
		next.RotatedFrom = ""
		next.GraceUntil = nil
	}
	m.keys[keyID] = next
	m.publishAuthSnapLocked()

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := entry.cloneWithLiveUsage(next)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			delete(m.keyMap, newKeyValue)
			if newGraceHash != "" {
				delete(m.graceHashMap, newGraceHash)
			}
			m.keys[keyID] = previous
			m.keyMap[oldKeyValue] = keyID
			if prevRotatedFrom != "" && previous.GraceUntil != nil {
				m.graceHashMap[prevRotatedFrom] = keyID
			}
			m.publishAuthSnapLocked()
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key rotation: %w", err)
		}
	}

	return cloned, nil
}

// matchesAllowedModel checks whether a requested model name matches an allowlist entry.
// Supported rules:
//   - exact match (allowed == requested)
//   - explicit wildcard ("*")
//   - explicit prefix wildcard (strings.HasSuffix(allowed, "*"))
//   - provider/region-prefixed exact or prefix-wildcard match against the final "/" segment
func matchesAllowedModel(allowed, requested string) bool {
	if allowed == "" {
		return false
	}
	if allowed == "*" {
		return true
	}
	if allowed == requested {
		return true
	}
	isPrefixWildcard := strings.HasSuffix(allowed, "*")
	prefix := ""
	if isPrefixWildcard {
		prefix = strings.TrimSuffix(allowed, "*")
		if strings.HasPrefix(requested, prefix) {
			return true
		}
	}
	if idx := strings.LastIndex(requested, "/"); idx >= 0 && idx < len(requested)-1 {
		modelSegment := requested[idx+1:]
		if allowed == modelSegment {
			return true
		}
		if isPrefixWildcard && strings.HasPrefix(modelSegment, prefix) {
			return true
		}
	}
	return false
}
