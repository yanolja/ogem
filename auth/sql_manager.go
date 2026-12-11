package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/store"
)

var (
	_ Manager       = (*SQLKeyManager)(nil)
	_ QuotaReserver = (*SQLKeyManager)(nil)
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

// SQLKeyManager implements Manager, QuotaReserver, and full virtual key lifecycle operations
// (rotation with grace period, block/unblock, budget reset, org/team/user scoping) backed by *store.Store.
type SQLKeyManager struct {
	store        *store.Store
	logger       *slog.Logger
	now          func() time.Time
	mu           sync.Mutex
	reservations map[string]QuotaReservation
	reserved     map[string]*keyReservationTotals
	resSeq       atomic.Uint64
}

// NewSQLKeyManager creates a SQLKeyManager backed by st. Fails closed if st is nil.
func NewSQLKeyManager(st *store.Store, logger *slog.Logger, opts ...SQLKeyManagerOption) (*SQLKeyManager, error) {
	if st == nil {
		return nil, errors.New("sql store must not be nil")
	}
	m := &SQLKeyManager{
		store:        st,
		logger:       logger,
		now:          time.Now,
		reservations: make(map[string]QuotaReservation),
		reserved:     make(map[string]*keyReservationTotals),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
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
func (m *SQLKeyManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(keyValue) == "" {
		return nil, fmt.Errorf("key not found")
	}
	rec, err := m.store.GetVirtualKeyByHash(ctx, hashKeyValue(keyValue), m.now().UTC())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, err
	}
	return recordToVirtualKey(rec), nil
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

	m.mu.Lock()
	defer m.mu.Unlock()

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

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.store.DeleteVirtualKey(ctx, keyID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to delete virtual key: %w", err)
	}

	delete(m.reserved, keyID)
	for resID, res := range m.reservations {
		if res.KeyID == keyID {
			delete(m.reservations, resID)
		}
	}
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

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.store.RotateVirtualKey(ctx, keyID, newHash, newPrefix, newKeyValue, graceUntil)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, fmt.Errorf("failed to rotate virtual key: %w", err)
	}
	return recordToVirtualKey(rec), nil
}

// BlockKey blocks keyID immediately with an optional reason.
func (m *SQLKeyManager) BlockKey(ctx context.Context, keyID string, reason string) error {
	ctx = normalizeContext(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.store.BlockVirtualKey(ctx, keyID, true, strings.TrimSpace(reason)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to block virtual key: %w", err)
	}
	return nil
}

// UnblockKey clears the blocked state on keyID.
func (m *SQLKeyManager) UnblockKey(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.store.BlockVirtualKey(ctx, keyID, false, ""); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to unblock virtual key: %w", err)
	}
	return nil
}

// ResetBudget zeroes accumulated token, request, and cost usage for keyID and advances
// budget_reset_at if budget_duration is configured.
func (m *SQLKeyManager) ResetBudget(ctx context.Context, keyID string) error {
	ctx = normalizeContext(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()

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
	return nil
}

func (m *SQLKeyManager) rolloverIfNeededLocked(ctx context.Context, vk *VirtualKey, now time.Time) {
	if !needsBudgetRollover(vk, now) {
		return
	}
	rolloverBudgetWindowLocked(vk, now)
	if _, err := m.store.ResetVirtualKeyBudget(ctx, vk.ID, vk.BudgetResetAt); err != nil && m.logger != nil {
		m.logger.Warn("failed to persist virtual key budget rollover", "key_id", vk.ID, "error", err)
	}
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
func (m *SQLKeyManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	ctx = normalizeContext(ctx)
	now := m.now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.store.GetVirtualKeyByHash(ctx, hashKeyValue(keyValue), now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("key not found")
		}
		return nil, err
	}
	vk := recordToVirtualKey(rec)
	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := validateSQLVirtualKeyLocked(vk, modelName, now, m.reserved[vk.ID], 0, 0, 0); err != nil {
		return nil, err
	}
	return cloneVirtualKey(vk), nil
}

// UpdateUsage increments usage stats for the key matching keyValue.
func (m *SQLKeyManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	ctx = normalizeContext(ctx)
	tokens = sanitizeNonNegativeInt64(tokens)
	cost = sanitizeNonNegativeFloat64(cost)
	now := m.now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.store.GetVirtualKeyByHash(ctx, hashKeyValue(keyValue), now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return err
	}
	vk := recordToVirtualKey(rec)
	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := m.store.AddVirtualKeyUsage(ctx, vk.ID, tokens, 1, cost, now); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("key not found")
		}
		return fmt.Errorf("failed to persist virtual key usage: %w", err)
	}
	return nil
}

// ReserveUsage atomically validates the key and reserves in-flight quota before upstream dispatch.
func (m *SQLKeyManager) ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error) {
	ctx = normalizeContext(ctx)
	estTokens = sanitizeNonNegativeInt64(estTokens)
	estCost = sanitizeNonNegativeFloat64(estCost)
	now := m.now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.store.GetVirtualKeyByHash(ctx, hashKeyValue(keyValue), now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, QuotaReservation{}, fmt.Errorf("key not found")
		}
		return nil, QuotaReservation{}, err
	}
	vk := recordToVirtualKey(rec)
	m.rolloverIfNeededLocked(ctx, vk, now)

	if err := validateSQLVirtualKeyLocked(vk, model, now, m.reserved[vk.ID], 1, estTokens, estCost); err != nil {
		return nil, QuotaReservation{}, err
	}

	res := QuotaReservation{
		ID:               fmt.Sprintf("sqlres_%d", m.resSeq.Add(1)),
		KeyID:            vk.ID,
		ReservedTokens:   estTokens,
		ReservedCost:     estCost,
		ReservedRequests: 1,
	}
	m.reservations[res.ID] = res
	totals := m.reserved[vk.ID]
	if totals == nil {
		totals = &keyReservationTotals{}
		m.reserved[vk.ID] = totals
	}
	totals.requests += res.ReservedRequests
	totals.tokens += res.ReservedTokens
	totals.cost += res.ReservedCost

	return cloneVirtualKey(vk), res, nil
}

func (m *SQLKeyManager) removeReservationLocked(resID string) (QuotaReservation, bool) {
	if resID == "" {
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

// SettleUsage releases an active reservation and commits actual usage atomically to SQL.
func (m *SQLKeyManager) SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error {
	ctx = normalizeContext(ctx)
	actualTokens = sanitizeNonNegativeInt64(actualTokens)
	actualCost = sanitizeNonNegativeFloat64(actualCost)
	if res.KeyID == "" {
		return fmt.Errorf("invalid quota reservation: missing key ID")
	}

	now := m.now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	reqDelta := res.ReservedRequests
	if res.ID != "" {
		active, ok := m.removeReservationLocked(res.ID)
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
	return nil
}

// ReleaseReservation releases an active reservation without recording usage.
func (m *SQLKeyManager) ReleaseReservation(_ context.Context, res QuotaReservation) {
	if res.ID == "" {
		return
	}
	m.mu.Lock()
	m.removeReservationLocked(res.ID)
	m.mu.Unlock()
}
