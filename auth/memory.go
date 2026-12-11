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

type keyReservationTotals struct {
	requests int64
	tokens   int64
	cost     float64
}

type MemoryManager struct {
	keys         map[string]*VirtualKey
	keyMap       map[string]string
	graceHashMap map[string]string
	reservations map[string]QuotaReservation
	reserved     map[string]*keyReservationTotals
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
		reservations: make(map[string]QuotaReservation),
		reserved:     make(map[string]*keyReservationTotals),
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
		reservations: make(map[string]QuotaReservation),
		reserved:     make(map[string]*keyReservationTotals),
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
		if cloned.RotatedFrom != "" && cloned.GraceUntil != nil {
			m.graceHashMap[cloned.RotatedFrom] = cloned.ID
		}
	}

	return m, nil
}

func (m *MemoryManager) snapshotLocked() []*VirtualKey {
	snapshot := make([]*VirtualKey, 0, len(m.keys))
	for _, key := range m.keys {
		snapshot = append(snapshot, cloneVirtualKey(key))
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
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key: %w", err)
		}
	}

	return cloned, nil
}

func (m *MemoryManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	key, exists := m.keys[keyID]
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	return cloneVirtualKey(key), nil
}

func (m *MemoryManager) lookupKeyByValueLocked(keyValue string, now time.Time) (*VirtualKey, string, bool) {
	if keyID, exists := m.keyMap[keyValue]; exists {
		if key, ok := m.keys[keyID]; ok {
			return key, keyID, true
		}
		return nil, "", false
	}
	if len(m.graceHashMap) > 0 && keyValue != "" {
		h := hashKeyValue(keyValue)
		if keyID, exists := m.graceHashMap[h]; exists {
			if key, ok := m.keys[keyID]; ok && key.RotatedFrom == h && key.GraceUntil != nil && now.Before(*key.GraceUntil) {
				return key, keyID, true
			}
		}
	}
	return nil, "", false
}

func (m *MemoryManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	key, _, exists := m.lookupKeyByValueLocked(keyValue, time.Now().UTC())
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	return cloneVirtualKey(key), nil
}

func (m *MemoryManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	keys := make([]*VirtualKey, 0, len(m.keys))
	for _, key := range m.keys {
		keys = append(keys, cloneVirtualKey(key))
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

	previous := cloneVirtualKey(key)
	applySQLKeyUpdates(key, updates, time.Now().UTC())

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key update: %w", err)
		}
	}

	return cloned, nil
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

	previous := cloneVirtualKey(key)
	delete(m.keys, keyID)
	delete(m.keyMap, key.Key)
	if key.RotatedFrom != "" {
		delete(m.graceHashMap, key.RotatedFrom)
	}
	delete(m.reserved, keyID)
	for resID, res := range m.reservations {
		if res.KeyID == keyID {
			delete(m.reservations, resID)
		}
	}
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
			if previous.RotatedFrom != "" && previous.GraceUntil != nil {
				m.graceHashMap[previous.RotatedFrom] = keyID
			}
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key deletion: %w", err)
		}
	}

	return nil
}

func (m *MemoryManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	now := time.Now().UTC()

	m.mutex.RLock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.RUnlock()
		return nil, fmt.Errorf("key not found")
	}

	needsRollover := needsBudgetRollover(key, now)
	if !needsRollover {
		if err := validateVirtualKeyWithReservationLocked(key, modelName, now, m.reserved[keyID], 0, 0, 0); err != nil {
			m.mutex.RUnlock()
			return nil, err
		}
		cloned := cloneVirtualKey(key)
		m.mutex.RUnlock()
		return cloned, nil
	}
	m.mutex.RUnlock()

	// Slow path: acquire write lock to roll over expired budget window atomically.
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, keyID, exists = m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	var snapshot []*VirtualKey
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
		if m.store != nil {
			snapshot = m.snapshotLocked()
		}
	}

	err := validateVirtualKeyWithReservationLocked(key, modelName, now, m.reserved[keyID], 0, 0, 0)
	var cloned *VirtualKey
	if err == nil {
		cloned = cloneVirtualKey(key)
	}
	m.mutex.Unlock()

	if snapshot != nil {
		if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
		}
	}

	if err != nil {
		return nil, err
	}
	return cloned, nil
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

func (m *MemoryManager) addReservationLocked(keyID string, estTokens int64, estCost float64) QuotaReservation {
	if m.reservations == nil {
		m.reservations = make(map[string]QuotaReservation)
	}
	if m.reserved == nil {
		m.reserved = make(map[string]*keyReservationTotals)
	}
	res := QuotaReservation{
		ID:               fmt.Sprintf("res_%d", m.resSeq.Add(1)),
		KeyID:            keyID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
	}
	m.reservations[res.ID] = res
	totals := m.reserved[keyID]
	if totals == nil {
		totals = &keyReservationTotals{}
		m.reserved[keyID] = totals
	}
	totals.requests += res.ReservedRequests
	totals.tokens += res.ReservedTokens
	totals.cost += res.ReservedCost
	return res
}

func (m *MemoryManager) removeReservationLocked(resID string) (QuotaReservation, bool) {
	if resID == "" || m.reservations == nil {
		return QuotaReservation{}, false
	}
	active, ok := m.reservations[resID]
	if !ok {
		return QuotaReservation{}, false
	}
	delete(m.reservations, resID)
	if totals, exists := m.reserved[active.KeyID]; exists && totals != nil {
		totals.requests -= active.ReservedRequests
		totals.tokens -= active.ReservedTokens
		totals.cost -= active.ReservedCost
		if totals.requests < 0 {
			totals.requests = 0
		}
		if totals.tokens < 0 {
			totals.tokens = 0
		}
		if totals.cost < 1e-12 {
			totals.cost = 0
		}
		if totals.requests == 0 && totals.tokens == 0 && totals.cost == 0 {
			delete(m.reserved, active.KeyID)
		}
	}
	return active, true
}

// ReserveUsage atomically validates the key and reserves quota for an in-flight request
// so concurrent requests cannot overspend MaxRequests, MaxTokens, or Budget.
func (m *MemoryManager) ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error) {
	estTokens = sanitizeNonNegativeInt64(estTokens)
	estCost = sanitizeNonNegativeFloat64(estCost)
	now := time.Now().UTC()

	m.mutex.Lock()
	key, keyID, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return nil, QuotaReservation{}, fmt.Errorf("key not found")
	}

	if !needsBudgetRollover(key, now) || m.store == nil {
		if needsBudgetRollover(key, now) {
			rolloverBudgetWindowLocked(key, now)
		}
		if err := validateVirtualKeyWithReservationLocked(key, model, now, m.reserved[keyID], 1, estTokens, estCost); err != nil {
			m.mutex.Unlock()
			return nil, QuotaReservation{}, err
		}
		res := m.addReservationLocked(keyID, estTokens, estCost)
		cloned := cloneVirtualKey(key)
		m.mutex.Unlock()
		return cloned, res, nil
	}
	m.mutex.Unlock()

	// Rollover path with persistence: acquire persistMu before mutex to keep lock order consistent.
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, keyID, exists = m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return nil, QuotaReservation{}, fmt.Errorf("key not found")
	}

	var snapshot []*VirtualKey
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
		if m.store != nil {
			snapshot = m.snapshotLocked()
		}
	}

	if err := validateVirtualKeyWithReservationLocked(key, model, now, m.reserved[keyID], 1, estTokens, estCost); err != nil {
		m.mutex.Unlock()
		if snapshot != nil {
			if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
				m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
			}
		}
		return nil, QuotaReservation{}, err
	}

	res := m.addReservationLocked(keyID, estTokens, estCost)
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if snapshot != nil {
		if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
		}
	}

	return cloned, res, nil
}

// SettleUsage atomically releases res and commits actualTokens and actualCost to the key's usage stats.
func (m *MemoryManager) SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error {
	actualTokens = sanitizeNonNegativeInt64(actualTokens)
	actualCost = sanitizeNonNegativeFloat64(actualCost)
	if res.KeyID == "" {
		return fmt.Errorf("invalid quota reservation: missing key ID")
	}

	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	reqDelta := res.ReservedRequests
	if res.ID != "" {
		active, ok := m.removeReservationLocked(res.ID)
		if !ok {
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
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	now := time.Now()
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
	}

	key.UsageStats.TotalTokens += actualTokens
	key.UsageStats.TotalRequests += reqDelta
	key.UsageStats.TotalCost += actualCost
	key.UsageStats.LastUsed = &now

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
	if res.ID == "" {
		return
	}
	m.mutex.Lock()
	m.removeReservationLocked(res.ID)
	m.mutex.Unlock()
}

func needsBudgetRollover(key *VirtualKey, now time.Time) bool {
	return key.BudgetDuration > 0 && key.BudgetResetAt != nil && !now.Before(*key.BudgetResetAt)
}

func rolloverBudgetWindowLocked(key *VirtualKey, now time.Time) {
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	key.UsageStats.TotalTokens = 0
	key.UsageStats.TotalRequests = 0
	key.UsageStats.TotalCost = 0

	nextReset := *key.BudgetResetAt
	for !nextReset.After(now) {
		nextReset = nextReset.Add(key.BudgetDuration)
	}
	key.BudgetResetAt = &nextReset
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

	var usedTokens, usedRequests int64
	var usedCost float64
	if key.UsageStats != nil {
		usedTokens = key.UsageStats.TotalTokens
		usedRequests = key.UsageStats.TotalRequests
		usedCost = key.UsageStats.TotalCost
	}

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

func (m *MemoryManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	now := time.Now().UTC()

	m.mutex.Lock()
	key, _, exists := m.lookupKeyByValueLocked(keyValue, now)
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
	}

	key.UsageStats.TotalTokens += tokens
	key.UsageStats.TotalRequests++
	key.UsageStats.TotalCost += cost
	key.UsageStats.LastUsed = &now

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

	previous := cloneVirtualKey(key)
	key.Blocked = true
	key.BlockedReason = strings.TrimSpace(reason)

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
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

	previous := cloneVirtualKey(key)
	key.Blocked = false
	key.BlockedReason = ""

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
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

	previous := cloneVirtualKey(key)
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	key.UsageStats.TotalTokens = 0
	key.UsageStats.TotalRequests = 0
	key.UsageStats.TotalCost = 0
	if key.BudgetDuration > 0 {
		nextReset := time.Now().UTC().Add(key.BudgetDuration)
		key.BudgetResetAt = &nextReset
	}

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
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

	previous := cloneVirtualKey(key)
	oldKeyValue := key.Key
	prevRotatedFrom := key.RotatedFrom

	delete(m.keyMap, oldKeyValue)
	if prevRotatedFrom != "" {
		delete(m.graceHashMap, prevRotatedFrom)
	}

	key.Key = newKeyValue
	key.KeyPrefix = FormatKeyPrefix(newKeyValue)
	m.keyMap[newKeyValue] = keyID

	var newGraceHash string
	if gracePeriod > 0 {
		t := time.Now().UTC().Add(gracePeriod)
		newGraceHash = hashKeyValue(oldKeyValue)
		key.RotatedFrom = newGraceHash
		key.GraceUntil = &t
		if m.graceHashMap == nil {
			m.graceHashMap = make(map[string]string)
		}
		m.graceHashMap[newGraceHash] = keyID
	} else {
		key.RotatedFrom = ""
		key.GraceUntil = nil
	}

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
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
