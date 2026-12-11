package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultValkeyKeyPrefix        = "ogem:vk"
	defaultValkeyReservationLease = 5 * time.Minute
)

var (
	_ Manager             = (*ValkeyKeyManager)(nil)
	_ QuotaReserver       = (*ValkeyKeyManager)(nil)
	_ KeyLifecycleManager = (*ValkeyKeyManager)(nil)
)

// ValkeyKeyManagerOption configures a ValkeyKeyManager.
type ValkeyKeyManagerOption func(*ValkeyKeyManager)

// WithKeyPrefix sets the storage key prefix used by ValkeyKeyManager (default "ogem:vk").
func WithKeyPrefix(prefix string) ValkeyKeyManagerOption {
	return func(m *ValkeyKeyManager) {
		trimmed := strings.TrimRight(strings.TrimSpace(prefix), ":")
		if trimmed != "" {
			m.prefix = trimmed
		}
	}
}

// WithKeyTTL sets the TTL applied to virtual key records written to CacheStore.
func WithKeyTTL(ttl time.Duration) ValkeyKeyManagerOption {
	return func(m *ValkeyKeyManager) {
		if ttl > 0 {
			m.ttl = ttl
		}
	}
}

// WithReservationLease sets the expiry lease duration for in-flight quota reservations.
func WithReservationLease(lease time.Duration) ValkeyKeyManagerOption {
	return func(m *ValkeyKeyManager) {
		if lease > 0 {
			m.reservationLease = lease
		}
	}
}

type vkRecord struct {
	Version   int64       `json:"version"`
	Deleted   bool        `json:"deleted,omitempty"`
	DeletedAt *time.Time  `json:"deleted_at,omitempty"`
	Key       *VirtualKey `json:"key,omitempty"`
}

type vkHashRecord struct {
	KeyID   string `json:"key_id,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

type vkUsageRecord struct {
	TotalTokens   int64      `json:"total_tokens"`
	TotalRequests int64      `json:"total_requests"`
	TotalCost     float64    `json:"total_cost"`
	LastUsed      *time.Time `json:"last_used,omitempty"`
	BudgetResetAt *time.Time `json:"budget_reset_at,omitempty"`
}

type vkIndexRecord struct {
	Version int64    `json:"version"`
	IDs     []string `json:"ids"`
}

type vkReservationEntry struct {
	ID               string    `json:"id"`
	KeyID            string    `json:"key_id"`
	ReservedTokens   int64     `json:"reserved_tokens"`
	ReservedCost     float64   `json:"reserved_cost"`
	ReservedRequests int64     `json:"reserved_requests"`
	ExpiresAt        time.Time `json:"expires_at"`
}

type vkReservationsRecord struct {
	Entries map[string]vkReservationEntry `json:"entries,omitempty"`
}

// ValkeyKeyManager is an authoritative multi-replica virtual key manager backed
// by per-key records in a shared CacheStore (e.g., *state.ValkeyManager or *state.MemoryManager).
//
// Storage layout:
//   - <prefix>:id:<id>           authoritative key metadata, status, limits, and deletion tombstone
//   - <prefix>:hash:<sha256(k)>  lookup index from secret key hash to key ID (tombstoned on delete/rotate)
//   - <prefix>:usage:<id>        per-key usage counters and rolling budget window reset timestamp
//   - <prefix>:res:<id>          per-key active in-flight quota reservations with lease expiry
//   - <prefix>:index             versioned key ID list used by ListKeys
//
// Usage updates write exclusively to <prefix>:usage:<id> and never overwrite key
// definitions or other keys' revocation/deletion state.
type ValkeyKeyManager struct {
	store             CacheStore
	prefix            string
	ttl               time.Duration
	reservationLease  time.Duration
	logger            *slog.Logger
	mu                sync.Mutex
	localReservations map[string]QuotaReservation
}

// NewValkeyKeyManager constructs an authoritative ValkeyKeyManager backed by store.
// Fails closed if store is nil.
func NewValkeyKeyManager(store CacheStore, logger *slog.Logger, opts ...ValkeyKeyManagerOption) (*ValkeyKeyManager, error) {
	if store == nil {
		return nil, fmt.Errorf("cache store must not be nil")
	}
	m := &ValkeyKeyManager{
		store:             store,
		prefix:            defaultValkeyKeyPrefix,
		ttl:               defaultStateKeyTTL,
		reservationLease:  defaultValkeyReservationLease,
		logger:            logger,
		localReservations: make(map[string]QuotaReservation),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func hashKeyValue(keyValue string) string {
	sum := sha256.Sum256([]byte(keyValue))
	return hex.EncodeToString(sum[:])
}

func generateReservationID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate reservation ID: %w", err)
	}
	return "res_" + hex.EncodeToString(buf), nil
}

func (m *ValkeyKeyManager) idKey(keyID string) string {
	return m.prefix + ":id:" + keyID
}

func (m *ValkeyKeyManager) hashKey(keyValue string) string {
	return m.prefix + ":hash:" + hashKeyValue(keyValue)
}

func (m *ValkeyKeyManager) usageKey(keyID string) string {
	return m.prefix + ":usage:" + keyID
}

func (m *ValkeyKeyManager) reservationKey(keyID string) string {
	return m.prefix + ":res:" + keyID
}

func (m *ValkeyKeyManager) indexKey() string {
	return m.prefix + ":index"
}

func (m *ValkeyKeyManager) loadRecord(ctx context.Context, keyID string) (*vkRecord, error) {
	if keyID == "" {
		return nil, fmt.Errorf("key not found")
	}
	data, err := m.store.LoadCache(ctx, m.idKey(keyID))
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual key record: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("key not found")
	}
	var rec vkRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal virtual key record: %w", err)
	}
	if rec.Deleted || rec.Key == nil || rec.Key.ID == "" {
		return nil, fmt.Errorf("key not found")
	}
	return &rec, nil
}

func (m *ValkeyKeyManager) saveRecord(ctx context.Context, keyID string, rec *vkRecord) error {
	toStore := *rec
	if toStore.Key != nil {
		k := cloneVirtualKey(toStore.Key)
		// Usage stats are stored strictly in <prefix>:usage:<id>.
		k.UsageStats = nil
		toStore.Key = k
	}
	// #nosec G117 -- virtual key persistence intentionally serializes VirtualKey records
	data, err := json.Marshal(&toStore)
	if err != nil {
		return fmt.Errorf("failed to marshal virtual key record: %w", err)
	}
	if err := m.store.SaveCache(ctx, m.idKey(keyID), data, m.ttl); err != nil {
		return fmt.Errorf("failed to save virtual key record: %w", err)
	}
	return nil
}

func (m *ValkeyKeyManager) loadHash(ctx context.Context, keyValue string) (string, error) {
	if keyValue == "" {
		return "", fmt.Errorf("key not found")
	}
	data, err := m.store.LoadCache(ctx, m.hashKey(keyValue))
	if err != nil {
		return "", fmt.Errorf("failed to load virtual key hash: %w", err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("key not found")
	}
	var hr vkHashRecord
	if err := json.Unmarshal(data, &hr); err != nil {
		return "", fmt.Errorf("failed to unmarshal virtual key hash: %w", err)
	}
	if hr.Deleted || hr.KeyID == "" {
		return "", fmt.Errorf("key not found")
	}
	return hr.KeyID, nil
}

func (m *ValkeyKeyManager) saveHash(ctx context.Context, keyValue string, hr vkHashRecord) error {
	return m.saveHashByDigest(ctx, hashKeyValue(keyValue), hr)
}

func (m *ValkeyKeyManager) saveHashByDigest(ctx context.Context, digest string, hr vkHashRecord) error {
	data, err := json.Marshal(hr)
	if err != nil {
		return fmt.Errorf("failed to marshal virtual key hash: %w", err)
	}
	if err := m.store.SaveCache(ctx, m.prefix+":hash:"+digest, data, m.ttl); err != nil {
		return fmt.Errorf("failed to save virtual key hash: %w", err)
	}
	return nil
}

func (m *ValkeyKeyManager) loadUsage(ctx context.Context, keyID string) (*vkUsageRecord, error) {
	data, err := m.store.LoadCache(ctx, m.usageKey(keyID))
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual key usage: %w", err)
	}
	if len(data) == 0 {
		return &vkUsageRecord{}, nil
	}
	var usage vkUsageRecord
	if err := json.Unmarshal(data, &usage); err != nil {
		return nil, fmt.Errorf("failed to unmarshal virtual key usage: %w", err)
	}
	return &usage, nil
}

func (m *ValkeyKeyManager) saveUsage(ctx context.Context, keyID string, usage *vkUsageRecord) error {
	data, err := json.Marshal(usage)
	if err != nil {
		return fmt.Errorf("failed to marshal virtual key usage: %w", err)
	}
	if err := m.store.SaveCache(ctx, m.usageKey(keyID), data, m.ttl); err != nil {
		return fmt.Errorf("failed to save virtual key usage: %w", err)
	}
	return nil
}

func (m *ValkeyKeyManager) loadReservations(ctx context.Context, keyID string, now time.Time) (*vkReservationsRecord, bool, error) {
	data, err := m.store.LoadCache(ctx, m.reservationKey(keyID))
	if err != nil {
		return nil, false, fmt.Errorf("failed to load virtual key reservations: %w", err)
	}
	rec := &vkReservationsRecord{Entries: make(map[string]vkReservationEntry)}
	if len(data) == 0 {
		return rec, false, nil
	}
	if err := json.Unmarshal(data, rec); err != nil {
		return nil, false, fmt.Errorf("failed to unmarshal virtual key reservations: %w", err)
	}
	if rec.Entries == nil {
		rec.Entries = make(map[string]vkReservationEntry)
	}
	pruned := false
	for id, entry := range rec.Entries {
		if !entry.ExpiresAt.IsZero() && now.After(entry.ExpiresAt) {
			delete(rec.Entries, id)
			pruned = true
		}
	}
	return rec, pruned, nil
}

func (m *ValkeyKeyManager) saveReservations(ctx context.Context, keyID string, rec *vkReservationsRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("failed to marshal virtual key reservations: %w", err)
	}
	if err := m.store.SaveCache(ctx, m.reservationKey(keyID), data, m.ttl); err != nil {
		return fmt.Errorf("failed to save virtual key reservations: %w", err)
	}
	return nil
}

func reservationTotalsFromRecord(rec *vkReservationsRecord) *keyReservationTotals {
	if rec == nil || len(rec.Entries) == 0 {
		return nil
	}
	totals := &keyReservationTotals{}
	for _, entry := range rec.Entries {
		totals.requests += entry.ReservedRequests
		totals.tokens += entry.ReservedTokens
		totals.cost += entry.ReservedCost
	}
	return totals
}

func (m *ValkeyKeyManager) loadIndex(ctx context.Context) (*vkIndexRecord, error) {
	data, err := m.store.LoadCache(ctx, m.indexKey())
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual key index: %w", err)
	}
	if len(data) == 0 {
		return &vkIndexRecord{}, nil
	}
	var idx vkIndexRecord
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("failed to unmarshal virtual key index: %w", err)
	}
	return &idx, nil
}

func (m *ValkeyKeyManager) updateIndex(ctx context.Context, addID, removeID string) error {
	idx, err := m.loadIndex(ctx)
	if err != nil {
		return err
	}
	set := make(map[string]struct{}, len(idx.IDs)+1)
	for _, id := range idx.IDs {
		if id != "" {
			set[id] = struct{}{}
		}
	}
	if addID != "" {
		set[addID] = struct{}{}
	}
	if removeID != "" {
		delete(set, removeID)
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	idx.Version++
	idx.IDs = ids

	data, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("failed to marshal virtual key index: %w", err)
	}
	if err := m.store.SaveCache(ctx, m.indexKey(), data, m.ttl); err != nil {
		return fmt.Errorf("failed to save virtual key index: %w", err)
	}
	return nil
}

func mergeKeyWithUsage(base *VirtualKey, usage *vkUsageRecord) *VirtualKey {
	merged := cloneVirtualKey(base)
	stats := &UsageStats{}
	if usage != nil {
		stats.TotalTokens = usage.TotalTokens
		stats.TotalRequests = usage.TotalRequests
		stats.TotalCost = usage.TotalCost
		if usage.LastUsed != nil {
			t := *usage.LastUsed
			stats.LastUsed = &t
		}
		if merged.BudgetDuration > 0 && usage.BudgetResetAt != nil {
			t := *usage.BudgetResetAt
			merged.BudgetResetAt = &t
		}
	}
	if merged.BudgetDuration <= 0 {
		merged.BudgetResetAt = nil
	}
	merged.UsageStats = stats
	return merged
}

func (m *ValkeyKeyManager) loadAuthoritativeKeyByValue(ctx context.Context, keyValue string) (*vkRecord, *vkUsageRecord, *VirtualKey, error) {
	keyID, err := m.loadHash(ctx, keyValue)
	if err != nil {
		return nil, nil, nil, err
	}
	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return nil, nil, nil, err
	}
	if subtle.ConstantTimeCompare([]byte(rec.Key.Key), []byte(keyValue)) != 1 {
		// Allow matching a rotated_from hash while still within its active grace window.
		graceMatch := rec.Key.RotatedFrom != "" &&
			rec.Key.GraceUntil != nil &&
			time.Now().UTC().Before(*rec.Key.GraceUntil) &&
			subtle.ConstantTimeCompare([]byte(rec.Key.RotatedFrom), []byte(hashKeyValue(keyValue))) == 1
		if !graceMatch {
			return nil, nil, nil, fmt.Errorf("key not found")
		}
	}
	usage, err := m.loadUsage(ctx, keyID)
	if err != nil {
		return nil, nil, nil, err
	}
	return rec, usage, mergeKeyWithUsage(rec.Key, usage), nil
}

// CreateKey creates a new virtual key and writes its isolated per-key records to CacheStore.
func (m *ValkeyKeyManager) CreateKey(ctx context.Context, req *KeyRequest) (*VirtualKey, error) {
	if req == nil {
		return nil, fmt.Errorf("key request must not be nil")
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

	now := time.Now().UTC()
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
		UsageStats:     &UsageStats{},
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

	m.mu.Lock()
	defer m.mu.Unlock()

	rec := &vkRecord{
		Version: 1,
		Key:     key,
	}
	usage := &vkUsageRecord{}
	if key.BudgetResetAt != nil {
		t := *key.BudgetResetAt
		usage.BudgetResetAt = &t
	}

	if err := m.saveRecord(ctx, keyID, rec); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key: %w", err)
	}
	if err := m.saveUsage(ctx, keyID, usage); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key usage: %w", err)
	}
	if err := m.saveHash(ctx, keyValue, vkHashRecord{KeyID: keyID}); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key hash: %w", err)
	}
	if err := m.updateIndex(ctx, keyID, ""); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key index: %w", err)
	}

	return cloneVirtualKey(key), nil
}

// GetKey fetches the authoritative virtual key and its current usage by key ID.
func (m *ValkeyKeyManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return nil, err
	}
	usage, err := m.loadUsage(ctx, keyID)
	if err != nil {
		return nil, err
	}
	return mergeKeyWithUsage(rec.Key, usage), nil
}

// GetKeyByValue fetches the authoritative virtual key and usage by secret key value.
func (m *ValkeyKeyManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	_, _, merged, err := m.loadAuthoritativeKeyByValue(ctx, keyValue)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// ListKeys lists all non-deleted virtual keys from the authoritative store.
func (m *ValkeyKeyManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	idx, err := m.loadIndex(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]*VirtualKey, 0, len(idx.IDs))
	for _, id := range idx.IDs {
		rec, err := m.loadRecord(ctx, id)
		if err != nil {
			continue
		}
		usage, err := m.loadUsage(ctx, id)
		if err != nil {
			return nil, err
		}
		keys = append(keys, mergeKeyWithUsage(rec.Key, usage))
	}
	return keys, nil
}

// UpdateKey atomically updates key attributes in <prefix>:id:<id>.
func (m *ValkeyKeyManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return nil, err
	}
	usage, err := m.loadUsage(ctx, keyID)
	if err != nil {
		return nil, err
	}

	merged := mergeKeyWithUsage(rec.Key, usage)
	applySQLKeyUpdates(merged, updates, time.Now().UTC())

	rec.Version++
	rec.Key = merged
	if err := m.saveRecord(ctx, keyID, rec); err != nil {
		return nil, fmt.Errorf("failed to persist virtual key update: %w", err)
	}

	_, resetUpdated := updates["budget_reset_at"]
	_, durationUpdated := updates["budget_duration"]
	if resetUpdated || durationUpdated {
		if merged.BudgetDuration <= 0 || merged.BudgetResetAt == nil {
			usage.BudgetResetAt = nil
		} else {
			t := *merged.BudgetResetAt
			usage.BudgetResetAt = &t
		}
		if err := m.saveUsage(ctx, keyID, usage); err != nil {
			return nil, fmt.Errorf("failed to persist virtual key budget window update: %w", err)
		}
	}

	return mergeKeyWithUsage(rec.Key, usage), nil
}

// DeleteKey tombstones the key record and hash index so all replicas immediately reject it.
func (m *ValkeyKeyManager) DeleteKey(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return err
	}
	oldKeyValue := rec.Key.Key
	oldRotatedFrom := rec.Key.RotatedFrom
	now := time.Now().UTC()

	tombstone := &vkRecord{
		Version:   rec.Version + 1,
		Deleted:   true,
		DeletedAt: &now,
	}
	if err := m.saveRecord(ctx, keyID, tombstone); err != nil {
		return fmt.Errorf("failed to persist virtual key tombstone: %w", err)
	}
	if err := m.saveHash(ctx, oldKeyValue, vkHashRecord{Deleted: true}); err != nil {
		return fmt.Errorf("failed to persist virtual key hash tombstone: %w", err)
	}
	if oldRotatedFrom != "" {
		_ = m.saveHashByDigest(ctx, oldRotatedFrom, vkHashRecord{Deleted: true})
	}
	_ = m.saveReservations(ctx, keyID, &vkReservationsRecord{})
	for resID, res := range m.localReservations {
		if res.KeyID == keyID {
			delete(m.localReservations, resID)
		}
	}
	if err := m.updateIndex(ctx, "", keyID); err != nil {
		return fmt.Errorf("failed to update virtual key index on delete: %w", err)
	}
	return nil
}

func (m *ValkeyKeyManager) rolloverUsageIfNeeded(ctx context.Context, key *VirtualKey, usage *vkUsageRecord, now time.Time) (bool, error) {
	if !needsBudgetRollover(key, now) {
		return false, nil
	}
	rolloverBudgetWindowLocked(key, now)
	usage.TotalTokens = 0
	usage.TotalRequests = 0
	usage.TotalCost = 0
	if key.BudgetResetAt != nil {
		t := *key.BudgetResetAt
		usage.BudgetResetAt = &t
	} else {
		usage.BudgetResetAt = nil
	}
	if err := m.saveUsage(ctx, key.ID, usage); err != nil {
		return true, err
	}
	return true, nil
}

// ValidateKey reads the authoritative key, usage, and active reservations from CacheStore
// and enforces status, expiry, model allowlist, and quota limits.
func (m *ValkeyKeyManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	_, usage, merged, err := m.loadAuthoritativeKeyByValue(ctx, keyValue)
	if err != nil {
		return nil, err
	}

	if _, rolloverErr := m.rolloverUsageIfNeeded(ctx, merged, usage, now); rolloverErr != nil && m.logger != nil {
		m.logger.Warn("failed to persist virtual key budget rollover", "key_id", merged.ID, "error", rolloverErr)
	}

	resRec, pruned, err := m.loadReservations(ctx, merged.ID, now)
	if err != nil {
		return nil, err
	}
	if pruned {
		_ = m.saveReservations(ctx, merged.ID, resRec)
	}

	if err := validateVirtualKeyWithReservationLocked(merged, modelName, now, reservationTotalsFromRecord(resRec), 0, 0, 0); err != nil {
		return nil, err
	}
	return cloneVirtualKey(merged), nil
}

// UpdateUsage updates ONLY <prefix>:usage:<id> for keyValue and never writes to
// <prefix>:id:<id> or any other key's records.
func (m *ValkeyKeyManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	ctx = normalizeContext(ctx)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	_, usage, merged, err := m.loadAuthoritativeKeyByValue(ctx, keyValue)
	if err != nil {
		return err
	}

	if needsBudgetRollover(merged, now) {
		rolloverBudgetWindowLocked(merged, now)
		usage.TotalTokens = 0
		usage.TotalRequests = 0
		usage.TotalCost = 0
		if merged.BudgetResetAt != nil {
			t := *merged.BudgetResetAt
			usage.BudgetResetAt = &t
		}
	}

	usage.TotalTokens += tokens
	usage.TotalRequests++
	usage.TotalCost += cost
	usage.LastUsed = &now

	if err := m.saveUsage(ctx, merged.ID, usage); err != nil {
		return fmt.Errorf("failed to persist virtual key usage: %w", err)
	}
	return nil
}

// ReserveUsage atomically validates the authoritative key state and reserves quota
// in <prefix>:res:<id> before upstream dispatch.
func (m *ValkeyKeyManager) ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error) {
	ctx = normalizeContext(ctx)
	estTokens = sanitizeNonNegativeInt64(estTokens)
	estCost = sanitizeNonNegativeFloat64(estCost)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	_, usage, merged, err := m.loadAuthoritativeKeyByValue(ctx, keyValue)
	if err != nil {
		return nil, QuotaReservation{}, err
	}

	if _, rolloverErr := m.rolloverUsageIfNeeded(ctx, merged, usage, now); rolloverErr != nil && m.logger != nil {
		m.logger.Warn("failed to persist virtual key budget rollover", "key_id", merged.ID, "error", rolloverErr)
	}

	resRec, pruned, err := m.loadReservations(ctx, merged.ID, now)
	if err != nil {
		return nil, QuotaReservation{}, err
	}

	if err := validateVirtualKeyWithReservationLocked(merged, model, now, reservationTotalsFromRecord(resRec), 1, estTokens, estCost); err != nil {
		if pruned {
			_ = m.saveReservations(ctx, merged.ID, resRec)
		}
		return nil, QuotaReservation{}, err
	}

	resID, err := generateReservationID()
	if err != nil {
		return nil, QuotaReservation{}, err
	}
	res := QuotaReservation{
		ID:               resID,
		KeyID:            merged.ID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
	}
	resRec.Entries[resID] = vkReservationEntry{
		ID:               resID,
		KeyID:            merged.ID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
		ExpiresAt:        now.Add(m.reservationLease),
	}
	if err := m.saveReservations(ctx, merged.ID, resRec); err != nil {
		return nil, QuotaReservation{}, fmt.Errorf("failed to persist virtual key reservation: %w", err)
	}
	m.localReservations[resID] = res

	return cloneVirtualKey(merged), res, nil
}

// SettleUsage releases an active reservation and commits actual usage exclusively
// to <prefix>:usage:<id>. Idempotent if already settled or released.
func (m *ValkeyKeyManager) SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error {
	ctx = normalizeContext(ctx)
	actualTokens = sanitizeNonNegativeInt64(actualTokens)
	actualCost = sanitizeNonNegativeFloat64(actualCost)
	if res.KeyID == "" {
		return fmt.Errorf("invalid quota reservation: missing key ID")
	}

	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	resRec, _, err := m.loadReservations(ctx, res.KeyID, now)
	if err != nil {
		return err
	}

	reqDelta := res.ReservedRequests
	if res.ID != "" {
		localActive, localOK := m.localReservations[res.ID]
		remoteActive, remoteOK := resRec.Entries[res.ID]
		if !localOK && !remoteOK {
			return nil
		}
		delete(m.localReservations, res.ID)
		if remoteOK {
			delete(resRec.Entries, res.ID)
			if err := m.saveReservations(ctx, res.KeyID, resRec); err != nil {
				return fmt.Errorf("failed to release virtual key reservation on settle: %w", err)
			}
			if remoteActive.ReservedRequests > 0 {
				reqDelta = remoteActive.ReservedRequests
			}
		} else if localOK && localActive.ReservedRequests > 0 {
			reqDelta = localActive.ReservedRequests
		}
	}
	if reqDelta <= 0 {
		reqDelta = 1
	}

	rec, err := m.loadRecord(ctx, res.KeyID)
	if err != nil {
		return err
	}
	usage, err := m.loadUsage(ctx, res.KeyID)
	if err != nil {
		return err
	}

	merged := mergeKeyWithUsage(rec.Key, usage)
	if needsBudgetRollover(merged, now) {
		rolloverBudgetWindowLocked(merged, now)
		usage.TotalTokens = 0
		usage.TotalRequests = 0
		usage.TotalCost = 0
		if merged.BudgetResetAt != nil {
			t := *merged.BudgetResetAt
			usage.BudgetResetAt = &t
		}
	}

	usage.TotalTokens += actualTokens
	usage.TotalRequests += reqDelta
	usage.TotalCost += actualCost
	usage.LastUsed = &now

	if err := m.saveUsage(ctx, res.KeyID, usage); err != nil {
		return fmt.Errorf("failed to persist settled virtual key usage: %w", err)
	}
	return nil
}

// ReleaseReservation releases an active reservation without recording usage.
func (m *ValkeyKeyManager) ReleaseReservation(ctx context.Context, res QuotaReservation) {
	if res.ID == "" || res.KeyID == "" {
		return
	}
	ctx = normalizeContext(ctx)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.localReservations, res.ID)
	resRec, pruned, err := m.loadReservations(ctx, res.KeyID, now)
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("failed to load reservations for release", "key_id", res.KeyID, "error", err)
		}
		return
	}
	_, existed := resRec.Entries[res.ID]
	if existed {
		delete(resRec.Entries, res.ID)
	}
	if existed || pruned {
		if saveErr := m.saveReservations(ctx, res.KeyID, resRec); saveErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist reservation release", "key_id", res.KeyID, "error", saveErr)
		}
	}
}

// BlockKey blocks keyID immediately with an optional reason.
func (m *ValkeyKeyManager) BlockKey(ctx context.Context, keyID string, reason string) error {
	ctx = normalizeContext(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return err
	}
	rec.Version++
	rec.Key.Blocked = true
	rec.Key.BlockedReason = strings.TrimSpace(reason)
	if err := m.saveRecord(ctx, keyID, rec); err != nil {
		return fmt.Errorf("failed to persist virtual key block: %w", err)
	}
	return nil
}

// UnblockKey clears the blocked state on keyID.
func (m *ValkeyKeyManager) UnblockKey(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return err
	}
	rec.Version++
	rec.Key.Blocked = false
	rec.Key.BlockedReason = ""
	if err := m.saveRecord(ctx, keyID, rec); err != nil {
		return fmt.Errorf("failed to persist virtual key unblock: %w", err)
	}
	return nil
}

// ResetBudget zeroes accumulated usage counters for keyID and advances BudgetResetAt if configured.
func (m *ValkeyKeyManager) ResetBudget(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return err
	}
	usage := &vkUsageRecord{}
	if rec.Key.BudgetDuration > 0 {
		nextReset := time.Now().UTC().Add(rec.Key.BudgetDuration)
		usage.BudgetResetAt = &nextReset
		rec.Key.BudgetResetAt = &nextReset
		rec.Version++
		if err := m.saveRecord(ctx, keyID, rec); err != nil {
			return fmt.Errorf("failed to persist virtual key budget reset: %w", err)
		}
	}
	if err := m.saveUsage(ctx, keyID, usage); err != nil {
		return fmt.Errorf("failed to persist virtual key usage reset: %w", err)
	}
	return nil
}

// RotateKey replaces the secret API key material for keyID. When gracePeriod > 0,
// the previous secret remains valid until now + gracePeriod; otherwise its hash is tombstoned immediately.
func (m *ValkeyKeyManager) RotateKey(ctx context.Context, keyID string, gracePeriod time.Duration) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)

	newKeyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.loadRecord(ctx, keyID)
	if err != nil {
		return nil, err
	}
	oldKeyValue := rec.Key.Key
	prevRotatedFrom := rec.Key.RotatedFrom

	// Write new hash first, update authoritative record, then tombstone obsolete hashes.
	if err := m.saveHash(ctx, newKeyValue, vkHashRecord{KeyID: keyID}); err != nil {
		return nil, fmt.Errorf("failed to persist rotated virtual key hash: %w", err)
	}
	rec.Version++
	rec.Key.Key = newKeyValue
	rec.Key.KeyPrefix = FormatKeyPrefix(newKeyValue)
	if gracePeriod > 0 {
		t := time.Now().UTC().Add(gracePeriod)
		rec.Key.RotatedFrom = hashKeyValue(oldKeyValue)
		rec.Key.GraceUntil = &t
	} else {
		rec.Key.RotatedFrom = ""
		rec.Key.GraceUntil = nil
	}
	if err := m.saveRecord(ctx, keyID, rec); err != nil {
		return nil, fmt.Errorf("failed to persist rotated virtual key: %w", err)
	}
	if gracePeriod <= 0 {
		if err := m.saveHash(ctx, oldKeyValue, vkHashRecord{Deleted: true}); err != nil {
			return nil, fmt.Errorf("failed to tombstone previous virtual key hash: %w", err)
		}
	}
	if prevRotatedFrom != "" && prevRotatedFrom != rec.Key.RotatedFrom {
		_ = m.saveHashByDigest(ctx, prevRotatedFrom, vkHashRecord{Deleted: true})
	}

	usage, err := m.loadUsage(ctx, keyID)
	if err != nil {
		return nil, err
	}
	return mergeKeyWithUsage(rec.Key, usage), nil
}
