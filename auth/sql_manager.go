package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/store"
)

const (
	defaultSQLKeyCacheTTL = 15 * time.Second
	keyLockStripeCount    = 64
	maxSQLKeyCacheEntries = 10000
)

var (
	_ Manager             = (*SQLKeyManager)(nil)
	_ QuotaReserver       = (*SQLKeyManager)(nil)
	_ KeyLifecycleManager = (*SQLKeyManager)(nil)
)

// SQLKeyManagerOption configures a SQLKeyManager.
type SQLKeyManagerOption func(*SQLKeyManager)

// WithSQLKeyClock injects a custom clock function (primarily for deterministic testing).
func WithSQLKeyClock(now func() time.Time) SQLKeyManagerOption {
	return func(m *SQLKeyManager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithKeyCacheTTL configures the in-memory virtual key lookup cache TTL.
// Passing d <= 0 disables caching. Defaults to 15s.
func WithKeyCacheTTL(d time.Duration) SQLKeyManagerOption {
	return func(m *SQLKeyManager) {
		m.cacheTTL = d
	}
}

type cachedKeyEntry struct {
	vk             *VirtualKey
	expiresAt      time.Time
	isRotatedGrace bool
}

type keyLockStripe struct {
	mu                 sync.RWMutex
	reservations       map[uint64]QuotaReservation
	reserved           map[string]*keyReservationTotals
	activeReservations atomic.Int64
	_                  [64]byte // prevent false sharing between adjacent lock stripes
}

func (s *keyLockStripe) addReservationLocked(seq uint64, res QuotaReservation) {
	if s.reservations == nil {
		s.reservations = make(map[uint64]QuotaReservation)
	}
	if s.reserved == nil {
		s.reserved = make(map[string]*keyReservationTotals)
	}
	s.reservations[seq] = res
	s.activeReservations.Add(1)
	totals := s.reserved[res.KeyID]
	if totals == nil {
		totals = &keyReservationTotals{}
		s.reserved[res.KeyID] = totals
	}
	totals.requests += res.ReservedRequests
	totals.tokens += res.ReservedTokens
	totals.cost += res.ReservedCost
}

func (s *keyLockStripe) removeReservationByResLocked(res QuotaReservation, prefix string) (QuotaReservation, bool) {
	if s.reservations == nil {
		return QuotaReservation{}, false
	}
	seq := res.seq
	if seq == 0 {
		if res.ID == "" {
			return QuotaReservation{}, false
		}
		var ok bool
		seq, ok = parseReservationID(prefix, res.ID)
		if !ok {
			return QuotaReservation{}, false
		}
	}
	active, ok := s.reservations[seq]
	if !ok {
		return QuotaReservation{}, false
	}
	delete(s.reservations, seq)
	s.activeReservations.Add(-1)
	if totals, exists := s.reserved[active.KeyID]; exists && totals != nil {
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
	}
	return active, true
}

func (s *keyLockStripe) removeReservationLocked(res QuotaReservation) (QuotaReservation, bool) {
	return s.removeReservationByResLocked(res, "sqlres_")
}

func (s *keyLockStripe) clearKeyLocked(keyID string) {
	delete(s.reserved, keyID)
	var removed int64
	for seq, res := range s.reservations {
		if res.KeyID == keyID {
			delete(s.reservations, seq)
			removed++
		}
	}
	if removed > 0 {
		s.activeReservations.Add(-removed)
	}
}

type sqlKeyCacheShard struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]cachedKeyEntry
	snap    atomic.Pointer[map[[sha256.Size]byte]cachedKeyEntry]
	_       [64]byte // prevent false sharing across cache shards
}

func (s *sqlKeyCacheShard) publishLocked() {
	if len(s.entries) == 0 {
		s.snap.Store(nil)
		return
	}
	cp := make(map[[sha256.Size]byte]cachedKeyEntry, len(s.entries))
	for k, v := range s.entries {
		cp[k] = v
	}
	s.snap.Store(&cp)
}

// SQLKeyManager implements Manager, QuotaReserver, and full virtual key lifecycle operations
// (rotation with grace period, block/unblock, budget reset, org/team/user scoping) backed by *store.Store.
type SQLKeyManager struct {
	store         *store.Store
	logger        *slog.Logger
	now           func() time.Time
	stripes       [keyLockStripeCount]keyLockStripe
	cacheShards   [keyLockStripeCount]sqlKeyCacheShard
	indexMu       sync.Mutex
	cacheTTL      time.Duration
	keyIDToHashes map[string]map[[sha256.Size]byte]struct{}
	cacheEntries  atomic.Int64
	writeGen      atomic.Uint64
	resSeq        atomic.Uint64
}

// NewSQLKeyManager creates a SQLKeyManager backed by st. Fails closed if st is nil.
func NewSQLKeyManager(st *store.Store, logger *slog.Logger, opts ...SQLKeyManagerOption) (*SQLKeyManager, error) {
	if st == nil {
		return nil, errors.New("sql store must not be nil")
	}
	m := &SQLKeyManager{
		store:         st,
		logger:        logger,
		now:           time.Now,
		cacheTTL:      defaultSQLKeyCacheTTL,
		keyIDToHashes: make(map[string]map[[sha256.Size]byte]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

func hashKeyBytes(keyValue string) [sha256.Size]byte {
	if len(keyValue) <= 128 {
		var buf [128]byte
		n := copy(buf[:], keyValue)
		return sha256.Sum256(buf[:n])
	}
	return sha256.Sum256([]byte(keyValue))
}

func encodeKeyHashHex(sum [sha256.Size]byte) string {
	var buf [sha256.Size * 2]byte
	hex.Encode(buf[:], sum[:])
	return string(buf[:])
}

func (m *SQLKeyManager) stripeFor(keyID string) *keyLockStripe {
	var h uint32 = 2166136261
	for i := 0; i < len(keyID); i++ {
		h ^= uint32(keyID[i])
		h *= 16777619
	}
	return &m.stripes[h%keyLockStripeCount]
}

func isCachedEntryValid(entry cachedKeyEntry, now time.Time) bool {
	if entry.vk == nil || !now.Before(entry.expiresAt) {
		return false
	}
	if entry.isRotatedGrace && (entry.vk.GraceUntil == nil || !now.Before(*entry.vk.GraceUntil)) {
		return false
	}
	return true
}

func (m *SQLKeyManager) cacheShardFor(keySum [sha256.Size]byte) *sqlKeyCacheShard {
	return &m.cacheShards[keySum[0]&(keyLockStripeCount-1)]
}

func (m *SQLKeyManager) cacheGetImmutable(keySum [sha256.Size]byte, now time.Time) (*VirtualKey, bool) {
	if m.cacheTTL <= 0 {
		return nil, false
	}
	snap := m.cacheShardFor(keySum).snap.Load()
	if snap == nil {
		return nil, false
	}
	entry, ok := (*snap)[keySum]
	if !ok || !isCachedEntryValid(entry, now) {
		return nil, false
	}
	return entry.vk, true
}

func (m *SQLKeyManager) cacheGet(keySum [sha256.Size]byte, now time.Time) (*VirtualKey, bool) {
	vk, ok := m.cacheGetImmutable(keySum, now)
	if !ok {
		return nil, false
	}
	return cloneVirtualKey(vk), true
}

func (m *SQLKeyManager) cacheGetID(keySum [sha256.Size]byte, now time.Time) (string, bool) {
	vk, ok := m.cacheGetImmutable(keySum, now)
	if !ok || vk.ID == "" {
		return "", false
	}
	return vk.ID, true
}

func (m *SQLKeyManager) cacheGetByKeyID(keyID string, now time.Time) (*VirtualKey, bool) {
	if m.cacheTTL <= 0 || keyID == "" {
		return nil, false
	}
	m.indexMu.Lock()
	hashes := m.keyIDToHashes[keyID]
	var matched *VirtualKey
	for h := range hashes {
		if vk, ok := m.cacheGetImmutable(h, now); ok {
			matched = vk
			break
		}
	}
	m.indexMu.Unlock()
	if matched == nil {
		return nil, false
	}
	return cloneVirtualKey(matched), true
}

func (m *SQLKeyManager) evictExpiredCacheEntriesLocked(now time.Time) {
	for i := range m.cacheShards {
		shard := &m.cacheShards[i]
		shard.mu.Lock()
		changed := false
		for h, entry := range shard.entries {
			if !now.Before(entry.expiresAt) {
				delete(shard.entries, h)
				m.cacheEntries.Add(-1)
				changed = true
				if entry.vk != nil {
					if set := m.keyIDToHashes[entry.vk.ID]; set != nil {
						delete(set, h)
						if len(set) == 0 {
							delete(m.keyIDToHashes, entry.vk.ID)
						}
					}
				}
			}
		}
		if changed {
			shard.publishLocked()
		}
		shard.mu.Unlock()
	}
	if m.cacheEntries.Load() >= maxSQLKeyCacheEntries {
		for i := range m.cacheShards {
			shard := &m.cacheShards[i]
			shard.mu.Lock()
			shard.entries = nil
			shard.snap.Store(nil)
			shard.mu.Unlock()
		}
		m.keyIDToHashes = make(map[string]map[[sha256.Size]byte]struct{})
		m.cacheEntries.Store(0)
	}
}

func (m *SQLKeyManager) cachePut(keySum [sha256.Size]byte, keyHashHex string, vk *VirtualKey, now time.Time) {
	if m.cacheTTL <= 0 || vk == nil || vk.ID == "" {
		return
	}
	isGrace := vk.RotatedFrom != "" && vk.RotatedFrom == keyHashHex
	exp := now.Add(m.cacheTTL)
	if isGrace && vk.GraceUntil != nil && vk.GraceUntil.Before(exp) {
		exp = *vk.GraceUntil
	}
	if !now.Before(exp) {
		return
	}

	m.indexMu.Lock()
	if m.cacheEntries.Load() >= maxSQLKeyCacheEntries {
		m.evictExpiredCacheEntriesLocked(now)
	}

	shard := m.cacheShardFor(keySum)
	shard.mu.Lock()
	if shard.entries == nil {
		shard.entries = make(map[[sha256.Size]byte]cachedKeyEntry, 4)
	}
	_, existed := shard.entries[keySum]
	shard.entries[keySum] = cachedKeyEntry{
		vk:             cloneVirtualKey(vk),
		expiresAt:      exp,
		isRotatedGrace: isGrace,
	}
	if !existed {
		m.cacheEntries.Add(1)
	}
	shard.publishLocked()
	shard.mu.Unlock()

	set := m.keyIDToHashes[vk.ID]
	if set == nil {
		set = make(map[[sha256.Size]byte]struct{}, 2)
		m.keyIDToHashes[vk.ID] = set
	}
	set[keySum] = struct{}{}
	m.indexMu.Unlock()
}

func (m *SQLKeyManager) cacheInvalidateByKeyID(keyID string) {
	if keyID == "" {
		return
	}
	m.indexMu.Lock()
	if hashes, ok := m.keyIDToHashes[keyID]; ok {
		for h := range hashes {
			shard := m.cacheShardFor(h)
			shard.mu.Lock()
			if _, exists := shard.entries[h]; exists {
				delete(shard.entries, h)
				m.cacheEntries.Add(-1)
				shard.publishLocked()
			}
			shard.mu.Unlock()
		}
		delete(m.keyIDToHashes, keyID)
	}
	m.indexMu.Unlock()
}

// InvalidateUserCache evicts all cached virtual keys belonging to userID and bumps writeGen
// so concurrent lookups cannot repopulate stale active keys after external deprovisioning (e.g. SCIM).
func (m *SQLKeyManager) InvalidateUserCache(userID string) {
	if m == nil {
		return
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	m.writeGen.Add(1)
	m.indexMu.Lock()
	for i := range m.cacheShards {
		shard := &m.cacheShards[i]
		shard.mu.Lock()
		changed := false
		for h, entry := range shard.entries {
			if entry.vk != nil && entry.vk.UserID == userID {
				keyID := entry.vk.ID
				delete(shard.entries, h)
				m.cacheEntries.Add(-1)
				changed = true
				if keyID != "" {
					if hashes, ok := m.keyIDToHashes[keyID]; ok {
						delete(hashes, h)
						if len(hashes) == 0 {
							delete(m.keyIDToHashes, keyID)
						}
					}
				}
			}
		}
		if changed {
			shard.publishLocked()
		}
		shard.mu.Unlock()
	}
	m.indexMu.Unlock()
}

func (m *SQLKeyManager) cacheUpdateUsageByKeyID(
	keyID string,
	tokens, requests int64,
	cost float64,
	usedAt time.Time,
	updateLastUsed bool,
	rolledOver bool,
	newResetAt *time.Time,
) {
	if m.cacheTTL <= 0 || keyID == "" {
		return
	}
	m.indexMu.Lock()
	if hashes, ok := m.keyIDToHashes[keyID]; ok {
		for h := range hashes {
			shard := m.cacheShardFor(h)
			shard.mu.Lock()
			entry, exists := shard.entries[h]
			if !exists || entry.vk == nil {
				shard.mu.Unlock()
				continue
			}
			// Copy-on-write so lock-free readers holding previous *VirtualKey pointers never race.
			next := cloneVirtualKeyWithUsage(entry.vk, tokens, requests, cost, usedAt, updateLastUsed, rolledOver, newResetAt)
			entry.vk = next
			shard.entries[h] = entry
			shard.publishLocked()
			shard.mu.Unlock()
		}
	}
	m.indexMu.Unlock()
}

func recordToVirtualKey(rec *store.VirtualKeyRecord) *VirtualKey {
	if rec == nil {
		return nil
	}
	vk := &VirtualKey{
		ID:             rec.ID,
		Key:            rec.KeyEncOrRaw,
		KeyPrefix:      rec.KeyPrefix,
		Name:           rec.Name,
		Description:    rec.Description,
		OrgID:          rec.OrgID,
		TeamID:         rec.TeamID,
		UserID:         rec.UserID,
		BudgetDuration: rec.BudgetDuration,
		SoftBudgetPct:  rec.SoftBudgetPct,
		CreatedAt:      rec.CreatedAt,
		IsActive:       rec.IsActive,
		Blocked:        rec.Blocked,
		BlockedReason:  rec.BlockedReason,
		RotatedFrom:    rec.RotatedFrom,
		UsageStats: &UsageStats{
			TotalTokens:   rec.TotalTokens,
			TotalRequests: rec.TotalRequests,
			TotalCost:     rec.TotalCost,
		},
	}
	if rec.Models != nil {
		vk.Models = append([]string(nil), rec.Models...)
	}
	if rec.MaxTokens != nil {
		v := *rec.MaxTokens
		vk.MaxTokens = &v
	}
	if rec.MaxRequests != nil {
		v := *rec.MaxRequests
		vk.MaxRequests = &v
	}
	if rec.MaxRPM != nil {
		v := *rec.MaxRPM
		vk.MaxRPM = &v
	}
	if rec.MaxTPM != nil {
		v := *rec.MaxTPM
		vk.MaxTPM = &v
	}
	if rec.BudgetUSD != nil {
		v := *rec.BudgetUSD
		vk.Budget = &v
	}
	if rec.BudgetResetAt != nil {
		t := *rec.BudgetResetAt
		vk.BudgetResetAt = &t
	}
	if rec.LastUsed != nil {
		t := *rec.LastUsed
		vk.UsageStats.LastUsed = &t
	}
	if rec.ExpiresAt != nil {
		t := *rec.ExpiresAt
		vk.ExpiresAt = &t
	}
	if rec.GraceUntil != nil {
		t := *rec.GraceUntil
		vk.GraceUntil = &t
	}
	if rec.Metadata != nil {
		vk.Metadata = make(map[string]string, len(rec.Metadata))
		for k, v := range rec.Metadata {
			vk.Metadata[k] = v
		}
	}
	return vk
}

func virtualKeyToRecord(vk *VirtualKey, keyHash string) *store.VirtualKeyRecord {
	rec := &store.VirtualKeyRecord{
		ID:             vk.ID,
		KeyHash:        keyHash,
		KeyPrefix:      vk.KeyPrefix,
		KeyEncOrRaw:    vk.Key,
		Name:           vk.Name,
		Description:    vk.Description,
		OrgID:          vk.OrgID,
		TeamID:         vk.TeamID,
		UserID:         vk.UserID,
		BudgetDuration: vk.BudgetDuration,
		SoftBudgetPct:  vk.SoftBudgetPct,
		IsActive:       vk.IsActive,
		Blocked:        vk.Blocked,
		BlockedReason:  vk.BlockedReason,
		RotatedFrom:    vk.RotatedFrom,
		CreatedAt:      vk.CreatedAt,
	}
	if vk.Models != nil {
		rec.Models = append([]string(nil), vk.Models...)
	}
	if vk.MaxTokens != nil {
		v := *vk.MaxTokens
		rec.MaxTokens = &v
	}
	if vk.MaxRequests != nil {
		v := *vk.MaxRequests
		rec.MaxRequests = &v
	}
	if vk.MaxRPM != nil {
		v := *vk.MaxRPM
		rec.MaxRPM = &v
	}
	if vk.MaxTPM != nil {
		v := *vk.MaxTPM
		rec.MaxTPM = &v
	}
	if vk.Budget != nil {
		v := *vk.Budget
		rec.BudgetUSD = &v
	}
	if vk.BudgetResetAt != nil {
		t := *vk.BudgetResetAt
		rec.BudgetResetAt = &t
	}
	if vk.ExpiresAt != nil {
		t := *vk.ExpiresAt
		rec.ExpiresAt = &t
	}
	if vk.GraceUntil != nil {
		t := *vk.GraceUntil
		rec.GraceUntil = &t
	}
	if vk.UsageStats != nil {
		rec.TotalTokens = vk.UsageStats.TotalTokens
		rec.TotalRequests = vk.UsageStats.TotalRequests
		rec.TotalCost = vk.UsageStats.TotalCost
		if vk.UsageStats.LastUsed != nil {
			t := *vk.UsageStats.LastUsed
			rec.LastUsed = &t
		}
	}
	if vk.Metadata != nil {
		rec.Metadata = make(map[string]string, len(vk.Metadata))
		for k, v := range vk.Metadata {
			rec.Metadata[k] = v
		}
	}
	return rec
}

// CreateKey generates and persists a new virtual API key in SQL.
func (m *SQLKeyManager) CreateKey(ctx context.Context, req *KeyRequest) (*VirtualKey, error) {
	if req == nil {
		return nil, errors.New("key request must not be nil")
	}
	ctx = normalizeContext(ctx)

	keyID, err := GenerateKeyID()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key ID: %w", err)
	}
	keyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	now := m.now().UTC()
	vk := &VirtualKey{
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
		UsageStats:     &UsageStats{},
	}
	if req.Models != nil {
		vk.Models = append([]string(nil), req.Models...)
	}
	if req.MaxTokens != nil {
		v := *req.MaxTokens
		vk.MaxTokens = &v
	}
	if req.MaxRequests != nil {
		v := *req.MaxRequests
		vk.MaxRequests = &v
	}
	if req.MaxRPM != nil {
		v := *req.MaxRPM
		vk.MaxRPM = &v
	}
	if req.MaxTPM != nil {
		v := *req.MaxTPM
		vk.MaxTPM = &v
	}
	if req.Budget != nil {
		v := *req.Budget
		vk.Budget = &v
	}
	if req.BudgetDuration > 0 {
		resetAt := now.Add(req.BudgetDuration)
		vk.BudgetResetAt = &resetAt
	}
	if req.Metadata != nil {
		vk.Metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			vk.Metadata[k] = v
		}
	}
	if req.ExpiresAt != nil {
		t := req.ExpiresAt.UTC()
		vk.ExpiresAt = &t
	}

	rec := virtualKeyToRecord(vk, hashKeyValue(keyValue))
	if err := m.store.InsertVirtualKey(ctx, rec); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key: %w", err)
	}
	return cloneVirtualKey(vk), nil
}

// GetKey retrieves a virtual key by its ID.
func (m *SQLKeyManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	rec, err := m.store.GetVirtualKeyByID(ctx, keyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, err
	}
	return recordToVirtualKey(rec), nil
}

// GetKeyByValue retrieves a virtual key by its secret API key value (including during rotation grace period).
// Uses the in-memory TTL cache on the hot path with zero SQL queries.
func (m *SQLKeyManager) getKeyByValueImmutable(ctx context.Context, keyValue string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(keyValue) == "" {
		return nil, fmt.Errorf("key not found")
	}
	now := m.now().UTC()
	sum := hashKeyBytes(keyValue)

	if cached, ok := m.cacheGetImmutable(sum, now); ok {
		return cached, nil
	}

	hashHex := encodeKeyHashHex(sum)
	g0 := m.writeGen.Load()
	rec, err := m.store.GetVirtualKeyByHash(ctx, hashHex, now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, err
	}
	vk := recordToVirtualKey(rec)
	if m.writeGen.Load() == g0 {
		m.cachePut(sum, hashHex, vk, now)
	}
	return vk, nil
}

func (m *SQLKeyManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	vk, err := m.getKeyByValueImmutable(ctx, keyValue)
	if err != nil {
		return nil, err
	}
	return cloneVirtualKey(vk), nil
}

// ListKeys returns all persisted virtual keys.
func (m *SQLKeyManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) {
	return m.ListKeysFiltered(ctx, store.VirtualKeyFilter{})
}

// ListKeysFiltered returns virtual keys matching filter (org, team, user, active, pagination).
func (m *SQLKeyManager) ListKeysFiltered(ctx context.Context, filter store.VirtualKeyFilter) ([]*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	recs, err := m.store.ListVirtualKeys(ctx, filter)
	if err != nil {
		return nil, err
	}
	out := make([]*VirtualKey, 0, len(recs))
	for _, rec := range recs {
		out = append(out, recordToVirtualKey(rec))
	}
	return out, nil
}

// UpdateKey applies partial updates to a virtual key and persists them to SQL.
func (m *SQLKeyManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	rec, err := m.store.GetVirtualKeyByID(ctx, keyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, err
	}

	vk := recordToVirtualKey(rec)
	applySQLKeyUpdates(vk, updates, m.now().UTC())

	updatedRec := virtualKeyToRecord(vk, rec.KeyHash)
	if err := m.store.UpdateVirtualKey(ctx, updatedRec); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, fmt.Errorf("failed to persist virtual key update: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return cloneVirtualKey(vk), nil
}

func applySQLKeyUpdates(key *VirtualKey, updates map[string]interface{}, now time.Time) {
	if len(updates) == 0 {
		return
	}
	// Apply standard MemoryManager fields first.
	applyKeyUpdatesLocked(key, updates)

	// Support additional scalar/nullable types and enterprise ownership fields.
	if v, ok := updates["max_tokens"].(int64); ok {
		cp := v
		key.MaxTokens = &cp
	} else if _, exists := updates["max_tokens"]; exists && updates["max_tokens"] == nil {
		key.MaxTokens = nil
	}
	if v, ok := updates["max_requests"].(int64); ok {
		cp := v
		key.MaxRequests = &cp
	} else if _, exists := updates["max_requests"]; exists && updates["max_requests"] == nil {
		key.MaxRequests = nil
	}
	if v, ok := updates["max_rpm"].(*int64); ok {
		if v == nil {
			key.MaxRPM = nil
		} else {
			cp := *v
			key.MaxRPM = &cp
		}
	} else if v, ok := updates["max_rpm"].(int64); ok {
		cp := v
		key.MaxRPM = &cp
	} else if _, exists := updates["max_rpm"]; exists && updates["max_rpm"] == nil {
		key.MaxRPM = nil
	}
	if v, ok := updates["max_tpm"].(*int64); ok {
		if v == nil {
			key.MaxTPM = nil
		} else {
			cp := *v
			key.MaxTPM = &cp
		}
	} else if v, ok := updates["max_tpm"].(int64); ok {
		cp := v
		key.MaxTPM = &cp
	} else if _, exists := updates["max_tpm"]; exists && updates["max_tpm"] == nil {
		key.MaxTPM = nil
	}
	if v, ok := updates["budget"].(float64); ok {
		cp := v
		key.Budget = &cp
	} else if _, exists := updates["budget"]; exists && updates["budget"] == nil {
		key.Budget = nil
	}
	if v, ok := updates["budget_usd"].(*float64); ok {
		if v == nil {
			key.Budget = nil
		} else {
			cp := *v
			key.Budget = &cp
		}
	} else if v, ok := updates["budget_usd"].(float64); ok {
		cp := v
		key.Budget = &cp
	} else if _, exists := updates["budget_usd"]; exists && updates["budget_usd"] == nil {
		key.Budget = nil
	}
	if rawDur, ok := updates["budget_duration"].(string); ok {
		if parsed, err := time.ParseDuration(strings.TrimSpace(rawDur)); err == nil {
			key.BudgetDuration = parsed
			if parsed <= 0 {
				key.BudgetResetAt = nil
			} else if key.BudgetResetAt == nil {
				next := now.Add(parsed)
				key.BudgetResetAt = &next
			}
		}
	}
	if v, ok := updates["soft_budget_pct"].(float64); ok {
		key.SoftBudgetPct = v
	}
	if v, ok := updates["org_id"].(string); ok {
		key.OrgID = strings.TrimSpace(v)
	}
	if v, ok := updates["team_id"].(string); ok {
		key.TeamID = strings.TrimSpace(v)
	}
	if v, ok := updates["user_id"].(string); ok {
		key.UserID = strings.TrimSpace(v)
	}
	if v, ok := updates["blocked"].(bool); ok {
		key.Blocked = v
		if !v {
			key.BlockedReason = ""
		}
	}
	if v, ok := updates["blocked_reason"].(string); ok {
		key.BlockedReason = v
	}
	if v, ok := updates["expires_at"].(time.Time); ok {
		if v.IsZero() {
			key.ExpiresAt = nil
		} else {
			t := v.UTC()
			key.ExpiresAt = &t
		}
	} else if _, exists := updates["expires_at"]; exists && updates["expires_at"] == nil {
		key.ExpiresAt = nil
	}
}

// DeleteKey removes a virtual key from SQL and clears any in-flight reservations for it.
func (m *SQLKeyManager) DeleteKey(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	if err := m.store.DeleteVirtualKey(ctx, keyID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to delete virtual key: %w", err)
	}

	stripe.clearKeyLocked(keyID)
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return nil
}

// RotateKey issues a new `ogem-...` key value for keyID. When gracePeriod > 0, the previous
// secret key remains valid until now + gracePeriod while sharing the same key ID and quotas.
func (m *SQLKeyManager) RotateKey(ctx context.Context, keyID string, gracePeriod time.Duration) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)

	newKeyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}
	newHash := hashKeyValue(newKeyValue)
	newPrefix := FormatKeyPrefix(newKeyValue)

	var graceUntil *time.Time
	if gracePeriod > 0 {
		t := m.now().UTC().Add(gracePeriod)
		graceUntil = &t
	}

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	rec, err := m.store.RotateVirtualKey(ctx, keyID, newHash, newPrefix, newKeyValue, graceUntil)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, fmt.Errorf("failed to rotate virtual key: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return recordToVirtualKey(rec), nil
}

// BlockKey blocks keyID immediately with an optional reason.
func (m *SQLKeyManager) BlockKey(ctx context.Context, keyID string, reason string) error {
	ctx = normalizeContext(ctx)

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	if err := m.store.BlockVirtualKey(ctx, keyID, true, strings.TrimSpace(reason)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to block virtual key: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return nil
}

// UnblockKey clears the blocked state on keyID.
func (m *SQLKeyManager) UnblockKey(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	if err := m.store.BlockVirtualKey(ctx, keyID, false, ""); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to unblock virtual key: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return nil
}

// ResetBudget zeroes accumulated token, request, and cost usage for keyID and advances
// budget_reset_at if budget_duration is configured.
func (m *SQLKeyManager) ResetBudget(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	stripe := m.stripeFor(keyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	rec, err := m.store.GetVirtualKeyByID(ctx, keyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return err
	}
	var nextReset *time.Time
	if rec.BudgetDuration > 0 {
		t := m.now().UTC().Add(rec.BudgetDuration)
		nextReset = &t
	}
	if _, err := m.store.ResetVirtualKeyBudget(ctx, keyID, nextReset); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to reset virtual key budget: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheInvalidateByKeyID(keyID)
	return nil
}

func (m *SQLKeyManager) rolloverIfNeededLocked(ctx context.Context, vk *VirtualKey, now time.Time) bool {
	if !needsBudgetRollover(vk, now) {
		return false
	}
	rolloverBudgetWindowLocked(vk, now)
	if _, err := m.store.ResetVirtualKeyBudget(ctx, vk.ID, vk.BudgetResetAt); err != nil && m.logger != nil {
		m.logger.Warn("failed to persist virtual key budget rollover", "key_id", vk.ID, "error", err)
	}
	m.writeGen.Add(1)
	m.cacheUpdateUsageByKeyID(vk.ID, 0, 0, 0, now, false, true, vk.BudgetResetAt)
	return true
}

func (m *SQLKeyManager) loadAndLockByHash(
	ctx context.Context,
	keyValue string,
	now time.Time,
) (*VirtualKey, *keyLockStripe, func(), error) {
	if strings.TrimSpace(keyValue) == "" {
		return nil, nil, nil, fmt.Errorf("key not found")
	}
	sum := hashKeyBytes(keyValue)

	// Fast path: cache hit avoids SQL I/O entirely and acquires only the per-keyID stripe lock.
	if cachedID, ok := m.cacheGetID(sum, now); ok {
		stripe := m.stripeFor(cachedID)
		stripe.mu.Lock()
		if fresh, ok2 := m.cacheGet(sum, now); ok2 && fresh.ID == cachedID {
			return fresh, stripe, stripe.mu.Unlock, nil
		}
		// Cache entry was invalidated while acquiring the stripe lock; refresh from SQL.
		hashHex := encodeKeyHashHex(sum)
		rec, err := m.store.GetVirtualKeyByHash(ctx, hashHex, now)
		if err != nil {
			stripe.mu.Unlock()
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil, nil, fmt.Errorf("key not found")
			}
			return nil, nil, nil, err
		}
		vk := recordToVirtualKey(rec)
		if vk.ID != cachedID {
			stripe.mu.Unlock()
			stripe = m.stripeFor(vk.ID)
			stripe.mu.Lock()
		}
		m.cachePut(sum, hashHex, vk, now)
		return vk, stripe, stripe.mu.Unlock, nil
	}

	// Cold path: query SQL without holding any stripe lock, then acquire only this key's stripe.
	hashHex := encodeKeyHashHex(sum)
	g0 := m.writeGen.Load()
	rec, err := m.store.GetVirtualKeyByHash(ctx, hashHex, now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, nil, fmt.Errorf("key not found")
		}
		return nil, nil, nil, err
	}
	vk := recordToVirtualKey(rec)
	stripe := m.stripeFor(vk.ID)
	stripe.mu.Lock()

	if fresh, ok := m.cacheGet(sum, now); ok && fresh.ID == vk.ID {
		return fresh, stripe, stripe.mu.Unlock, nil
	}
	if m.writeGen.Load() != g0 {
		// A write occurred concurrently during the unlocked SQL read; reload authoritatively.
		rec, err = m.store.GetVirtualKeyByHash(ctx, hashHex, now)
		if err != nil {
			stripe.mu.Unlock()
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil, nil, fmt.Errorf("key not found")
			}
			return nil, nil, nil, err
		}
		prevID := vk.ID
		vk = recordToVirtualKey(rec)
		if vk.ID != prevID {
			stripe.mu.Unlock()
			stripe = m.stripeFor(vk.ID)
			stripe.mu.Lock()
		}
	}
	m.cachePut(sum, hashHex, vk, now)
	return vk, stripe, stripe.mu.Unlock, nil
}

func validateSQLVirtualKeyLocked(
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
	return validateVirtualKeyWithReservationLocked(key, modelName, now, resTotals, addRequests, addTokens, addCost)
}

// ValidateKey checks key existence (including grace-period rotated keys), active/blocked state,
// expiry, model allowlist, and remaining quota/budget.
// Uses lock-free immutable cache snapshots on the hot path so concurrent validations scale linearly across cores.
func (m *SQLKeyManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(keyValue) == "" {
		return nil, fmt.Errorf("key not found")
	}
	now := m.now().UTC()

	// Lock-free fast path: read immutable sharded snapshot without taking any mutex.
	if m.cacheTTL > 0 {
		sum := hashKeyBytes(keyValue)
		if cached, ok := m.cacheGetImmutable(sum, now); ok && !needsBudgetRollover(cached, now) {
			stripe := m.stripeFor(cached.ID)
			var valErr error
			if stripe.activeReservations.Load() == 0 {
				valErr = validateSQLVirtualKeyLocked(cached, modelName, now, nil, 0, 0, 0)
			} else {
				stripe.mu.RLock()
				valErr = validateSQLVirtualKeyLocked(cached, modelName, now, stripe.reserved[cached.ID], 0, 0, 0)
				stripe.mu.RUnlock()
			}
			if valErr != nil {
				return nil, valErr
			}
			return cloneVirtualKey(cached), nil
		}
	}

	vk, stripe, unlock, err := m.loadAndLockByHash(ctx, keyValue, now)
	if err != nil {
		return nil, err
	}
	defer unlock()

	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := validateSQLVirtualKeyLocked(vk, modelName, now, stripe.reserved[vk.ID], 0, 0, 0); err != nil {
		return nil, err
	}
	return vk, nil
}

// UpdateUsage increments usage stats for the key matching keyValue.
func (m *SQLKeyManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	ctx = normalizeContext(ctx)
	tokens = sanitizeNonNegativeInt64(tokens)
	cost = sanitizeNonNegativeFloat64(cost)
	now := m.now().UTC()

	vk, _, unlock, err := m.loadAndLockByHash(ctx, keyValue, now)
	if err != nil {
		return err
	}
	defer unlock()

	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := m.store.AddVirtualKeyUsage(ctx, vk.ID, tokens, 1, cost, now); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to persist virtual key usage: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheUpdateUsageByKeyID(vk.ID, tokens, 1, cost, now, true, false, nil)
	return nil
}

// ReserveUsage atomically validates the key and reserves in-flight quota before upstream dispatch.
func (m *SQLKeyManager) ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error) {
	ctx = normalizeContext(ctx)
	estTokens = sanitizeNonNegativeInt64(estTokens)
	estCost = sanitizeNonNegativeFloat64(estCost)
	now := m.now().UTC()

	vk, stripe, unlock, err := m.loadAndLockByHash(ctx, keyValue, now)
	if err != nil {
		return nil, QuotaReservation{}, err
	}
	defer unlock()

	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := validateSQLVirtualKeyLocked(vk, model, now, stripe.reserved[vk.ID], 1, estTokens, estCost); err != nil {
		return nil, QuotaReservation{}, err
	}

	seq := m.resSeq.Add(1)
	res := QuotaReservation{
		ID:               getSQLReservationSlotID(seq),
		KeyID:            vk.ID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
		seq:              seq,
	}
	stripe.addReservationLocked(seq, res)

	return vk, res, nil
}

// SettleUsage releases an active reservation and commits actual usage atomically to SQL.
func (m *SQLKeyManager) SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error {
	ctx = normalizeContext(ctx)
	actualTokens = sanitizeNonNegativeInt64(actualTokens)
	actualCost = sanitizeNonNegativeFloat64(actualCost)
	if res.KeyID == "" {
		return fmt.Errorf("invalid quota reservation: missing key ID")
	}

	now := m.now().UTC()

	stripe := m.stripeFor(res.KeyID)
	stripe.mu.Lock()
	defer stripe.mu.Unlock()

	reqDelta := res.ReservedRequests
	if res.ID != "" {
		active, ok := stripe.removeReservationLocked(res)
		if !ok {
			return nil
		}
		if active.ReservedRequests > 0 {
			reqDelta = active.ReservedRequests
		}
	}
	if reqDelta <= 0 {
		reqDelta = 1
	}

	// Fast path: if key is cached and no budget rollover is due, skip the extra SQL SELECT.
	if cached, ok := m.cacheGetByKeyID(res.KeyID, now); ok && !needsBudgetRollover(cached, now) {
		if err := m.store.AddVirtualKeyUsage(ctx, res.KeyID, actualTokens, reqDelta, actualCost, now); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				m.writeGen.Add(1)
				m.cacheInvalidateByKeyID(res.KeyID)
				return fmt.Errorf("key not found")
			}
			return fmt.Errorf("failed to persist settled virtual key usage: %w", err)
		}
		m.writeGen.Add(1)
		m.cacheUpdateUsageByKeyID(res.KeyID, actualTokens, reqDelta, actualCost, now, true, false, nil)
		return nil
	}

	rec, err := m.store.GetVirtualKeyByID(ctx, res.KeyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return err
	}
	vk := recordToVirtualKey(rec)
	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := m.store.AddVirtualKeyUsage(ctx, res.KeyID, actualTokens, reqDelta, actualCost, now); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to persist settled virtual key usage: %w", err)
	}
	m.writeGen.Add(1)
	m.cacheUpdateUsageByKeyID(res.KeyID, actualTokens, reqDelta, actualCost, now, true, false, nil)
	return nil
}

// ReleaseReservation releases an active reservation without recording usage.
func (m *SQLKeyManager) ReleaseReservation(_ context.Context, res QuotaReservation) {
	if res.ID == "" {
		return
	}
	if res.KeyID != "" {
		stripe := m.stripeFor(res.KeyID)
		stripe.mu.Lock()
		stripe.removeReservationLocked(res)
		stripe.mu.Unlock()
		return
	}
	for i := range m.stripes {
		stripe := &m.stripes[i]
		stripe.mu.Lock()
		_, removed := stripe.removeReservationLocked(res)
		stripe.mu.Unlock()
		if removed {
			return
		}
	}
}
