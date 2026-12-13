package routing

import (
	"context"
	"github.com/goccy/go-json"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/state"
)

const (
	defaultCooldownBaseDuration      = 15 * time.Second
	defaultCooldownMaxDuration       = 5 * time.Minute
	defaultCooldownBackoffMultiplier = 2.0
	defaultCooldownResetAfter        = 10 * time.Minute
	defaultSharedMissTTL             = 2 * time.Second
	maxSharedMissCacheEntries        = 4096

	cooldownModelKeyPrefix   = "ogem:cooldown:model:"
	cooldownAccountKeyPrefix = "ogem:cooldown:account:"
)

// CooldownConfig configures exponential backoff behavior for model-scoped and
// account-level cooldowns.
type CooldownConfig struct {
	BaseDuration      time.Duration `yaml:"base_duration,omitempty" json:"base_duration,omitempty"`
	MaxDuration       time.Duration `yaml:"max_duration,omitempty" json:"max_duration,omitempty"`
	BackoffMultiplier float64       `yaml:"backoff_multiplier,omitempty" json:"backoff_multiplier,omitempty"`
	ResetAfter        time.Duration `yaml:"reset_after,omitempty" json:"reset_after,omitempty"`
	// SharedMissTTL throttles negative cross-pod LoadCache lookups on healthy endpoints.
	// Zero defaults to 2s; a negative value disables negative-cache throttling.
	SharedMissTTL time.Duration `yaml:"shared_miss_ttl,omitempty" json:"shared_miss_ttl,omitempty"`
}

func normalizeCooldownConfig(cfg CooldownConfig) CooldownConfig {
	if cfg.BaseDuration <= 0 {
		cfg.BaseDuration = defaultCooldownBaseDuration
	}
	if cfg.MaxDuration <= 0 {
		cfg.MaxDuration = defaultCooldownMaxDuration
	}
	if cfg.MaxDuration < cfg.BaseDuration {
		cfg.MaxDuration = cfg.BaseDuration
	}
	if cfg.BackoffMultiplier < 1.0 || math.IsNaN(cfg.BackoffMultiplier) || math.IsInf(cfg.BackoffMultiplier, 0) {
		cfg.BackoffMultiplier = defaultCooldownBackoffMultiplier
	}
	if cfg.ResetAfter <= 0 {
		cfg.ResetAfter = defaultCooldownResetAfter
	}
	if cfg.SharedMissTTL == 0 {
		cfg.SharedMissTTL = defaultSharedMissTTL
	}
	return cfg
}

// CooldownScope indicates whether a cooldown applies to a single model on an
// endpoint or to an entire provider account/credential.
type CooldownScope string

const (
	CooldownScopeModel   CooldownScope = "model"
	CooldownScopeAccount CooldownScope = "account"
)

// CooldownSnapshot is an immutable diagnostic view of a single active cooldown.
type CooldownSnapshot struct {
	Scope               CooldownScope `json:"scope"`
	Provider            string        `json:"provider"`
	Region              string        `json:"region"`
	Model               string        `json:"model,omitempty"`
	AccountID           string        `json:"account_id,omitempty"`
	Until               time.Time     `json:"until"`
	Remaining           time.Duration `json:"remaining"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	Reason              string        `json:"reason,omitempty"`
}

type cooldownEntry struct {
	Scope               CooldownScope `json:"scope"`
	Provider            string        `json:"provider"`
	Region              string        `json:"region"`
	Model               string        `json:"model,omitempty"`
	AccountID           string        `json:"account_id,omitempty"`
	Until               time.Time     `json:"until"`
	LastFailure         time.Time     `json:"last_failure"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	Reason              string        `json:"reason,omitempty"`
}

// ModelCooldownTracker tracks independent cooldowns keyed by (provider, region, model)
// AND optional account-level cooldowns keyed by (provider, region, accountID), so a 429
// on one model (e.g. claude-opus-4-6) does NOT cool down other models (e.g. claude-sonnet-4-6)
// sharing the same provider/key. Supports exponential backoff, Retry-After overrides,
// optional cross-pod sync via state.Manager (Valkey/Redis), and admin Snapshot().
type cooldownLookupKey struct {
	prov   string
	region string
	item   string
}

func normLowerTrimASCII(s string) string {
	trimmed := strings.TrimSpace(s)
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return strings.ToLower(trimmed)
		}
	}
	return trimmed
}

func makeCooldownKey(prov, region, item string) cooldownLookupKey {
	return cooldownLookupKey{
		prov:   normLowerTrimASCII(prov),
		region: normLowerTrimASCII(region),
		item:   normLowerTrimASCII(item),
	}
}

type ModelCooldownTracker struct {
	mu               sync.RWMutex
	cfg              CooldownConfig
	modelEntries     map[cooldownLookupKey]*cooldownEntry
	acctEntries      map[cooldownLookupKey]*cooldownEntry
	modelMissChecked map[cooldownLookupKey]time.Time
	acctMissChecked  map[cooldownLookupKey]time.Time
	modelCount       atomic.Int64
	acctCount        atomic.Int64
	hasStateManager  atomic.Bool
	stateManager     state.Manager
	now              func() time.Time
}

// HasActiveCooldowns reports whether any local cooldowns exist or a shared
// cross-pod state manager is attached that must be consulted on checks.
func (t *ModelCooldownTracker) HasActiveCooldowns() bool {
	if t == nil {
		return false
	}
	return t.hasStateManager.Load() || t.modelCount.Load() > 0 || t.acctCount.Load() > 0
}

// NewModelCooldownTracker creates a thread-safe ModelCooldownTracker.
func NewModelCooldownTracker(cfg CooldownConfig, sm state.Manager) *ModelCooldownTracker {
	t := &ModelCooldownTracker{
		cfg:              normalizeCooldownConfig(cfg),
		modelEntries:     make(map[cooldownLookupKey]*cooldownEntry),
		acctEntries:      make(map[cooldownLookupKey]*cooldownEntry),
		modelMissChecked: make(map[cooldownLookupKey]time.Time),
		acctMissChecked:  make(map[cooldownLookupKey]time.Time),
		stateManager:     sm,
		now:              time.Now,
	}
	t.hasStateManager.Store(sm != nil)
	return t
}

// SetStateManager updates the optional cross-pod state manager (e.g. ValkeyManager).
func (t *ModelCooldownTracker) SetStateManager(sm state.Manager) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stateManager = sm
	t.hasStateManager.Store(sm != nil)
	t.modelMissChecked = make(map[cooldownLookupKey]time.Time)
	t.acctMissChecked = make(map[cooldownLookupKey]time.Time)
	t.mu.Unlock()
}

func sharedModelCooldownKey(prov, region, model string) string {
	return cooldownModelKeyPrefix +
		normLowerTrimASCII(prov) + ":" +
		normLowerTrimASCII(region) + ":" +
		normLowerTrimASCII(model)
}

func sharedAccountCooldownKey(prov, region, accountID string) string {
	return cooldownAccountKeyPrefix +
		normLowerTrimASCII(prov) + ":" +
		normLowerTrimASCII(region) + ":" +
		normLowerTrimASCII(accountID)
}

func (t *ModelCooldownTracker) currentTime() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *ModelCooldownTracker) computeDurationLocked(consecutiveFailures int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > provider.MaxRetryAfter {
			return provider.MaxRetryAfter
		}
		return retryAfter
	}
	exp := float64(consecutiveFailures - 1)
	if exp < 0 {
		exp = 0
	}
	raw := float64(t.cfg.BaseDuration) * math.Pow(t.cfg.BackoffMultiplier, exp)
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw >= float64(t.cfg.MaxDuration) {
		return t.cfg.MaxDuration
	}
	d := time.Duration(raw)
	if d < t.cfg.BaseDuration {
		return t.cfg.BaseDuration
	}
	return d
}

// RecordModelFailure puts (prov, region, model) into cooldown using exponential
// backoff or retryAfter when > 0, and returns the applied cooldown duration.
func (t *ModelCooldownTracker) RecordModelFailure(
	ctx context.Context,
	prov, region, model string,
	retryAfter time.Duration,
	reason string,
) time.Duration {
	if t == nil {
		return 0
	}
	key := makeCooldownKey(prov, region, model)
	now := t.currentTime()

	t.mu.Lock()
	entry, exists := t.modelEntries[key]
	if !exists {
		entry = &cooldownEntry{
			Scope:    CooldownScopeModel,
			Provider: prov,
			Region:   region,
			Model:    model,
		}
		t.modelEntries[key] = entry
	}
	if !entry.LastFailure.IsZero() && now.Sub(entry.LastFailure) > t.cfg.ResetAfter {
		entry.ConsecutiveFailures = 0
	}
	entry.ConsecutiveFailures++
	dur := t.computeDurationLocked(entry.ConsecutiveFailures, retryAfter)
	entry.LastFailure = now
	entry.Until = now.Add(dur)
	entry.Reason = reason
	delete(t.modelMissChecked, key)
	t.modelCount.Store(int64(len(t.modelEntries)))
	entryCopy := *entry
	sm := t.stateManager
	t.mu.Unlock()

	if sm != nil {
		t.saveSharedEntry(ctx, sm, sharedModelCooldownKey(prov, region, model), entryCopy, dur)
	}
	return dur
}

// RecordAccountFailure puts an entire account/key into cooldown across all models
// (e.g., on HTTP 401/402 auth or billing exhaustion).
func (t *ModelCooldownTracker) RecordAccountFailure(
	ctx context.Context,
	prov, region, accountID string,
	retryAfter time.Duration,
	reason string,
) time.Duration {
	if t == nil {
		return 0
	}
	key := makeCooldownKey(prov, region, accountID)
	now := t.currentTime()

	t.mu.Lock()
	entry, exists := t.acctEntries[key]
	if !exists {
		entry = &cooldownEntry{
			Scope:     CooldownScopeAccount,
			Provider:  prov,
			Region:    region,
			AccountID: accountID,
		}
		t.acctEntries[key] = entry
	}
	if !entry.LastFailure.IsZero() && now.Sub(entry.LastFailure) > t.cfg.ResetAfter {
		entry.ConsecutiveFailures = 0
	}
	entry.ConsecutiveFailures++
	dur := t.computeDurationLocked(entry.ConsecutiveFailures, retryAfter)
	entry.LastFailure = now
	entry.Until = now.Add(dur)
	entry.Reason = reason
	delete(t.acctMissChecked, key)
	t.acctCount.Store(int64(len(t.acctEntries)))
	entryCopy := *entry
	sm := t.stateManager
	t.mu.Unlock()

	if sm != nil {
		t.saveSharedEntry(ctx, sm, sharedAccountCooldownKey(prov, region, accountID), entryCopy, dur)
	}
	return dur
}

// RecordSuccess clears any active cooldown and failure streak for (prov, region, model).
// Healthy endpoints with no local cooldown entry return immediately without shared I/O.
func (t *ModelCooldownTracker) RecordSuccess(ctx context.Context, prov, region, model string) {
	if t == nil || t.modelCount.Load() == 0 {
		return
	}
	key := makeCooldownKey(prov, region, model)

	t.mu.RLock()
	_, exists := t.modelEntries[key]
	t.mu.RUnlock()
	if !exists {
		return
	}

	t.mu.Lock()
	existed := false
	var sm state.Manager
	if _, ok := t.modelEntries[key]; ok {
		delete(t.modelEntries, key)
		delete(t.modelMissChecked, key)
		t.modelCount.Store(int64(len(t.modelEntries)))
		existed = true
		sm = t.stateManager
	}
	t.mu.Unlock()

	if existed && sm != nil {
		t.clearSharedEntry(ctx, sm, sharedModelCooldownKey(prov, region, model))
	}
}

// RecordAccountSuccess clears any active account-level cooldown and failure streak.
// Healthy accounts with no local cooldown entry return immediately without shared I/O.
func (t *ModelCooldownTracker) RecordAccountSuccess(ctx context.Context, prov, region, accountID string) {
	if t == nil || t.acctCount.Load() == 0 {
		return
	}
	key := makeCooldownKey(prov, region, accountID)

	t.mu.RLock()
	_, exists := t.acctEntries[key]
	t.mu.RUnlock()
	if !exists {
		return
	}

	t.mu.Lock()
	existed := false
	var sm state.Manager
	if _, ok := t.acctEntries[key]; ok {
		delete(t.acctEntries, key)
		delete(t.acctMissChecked, key)
		t.acctCount.Store(int64(len(t.acctEntries)))
		existed = true
		sm = t.stateManager
	}
	t.mu.Unlock()

	if existed && sm != nil {
		t.clearSharedEntry(ctx, sm, sharedAccountCooldownKey(prov, region, accountID))
	}
}

// IsModelCooledDown reports whether (prov, region, model) is currently in cooldown,
// along with the remaining duration. Checks both local memory and optional Valkey state
// with per-key negative-cache throttling to avoid synchronous Valkey calls on healthy requests.
func (t *ModelCooldownTracker) IsModelCooledDown(ctx context.Context, prov, region, model string) (bool, time.Duration) {
	if t == nil {
		return false, 0
	}
	if !t.hasStateManager.Load() && t.modelCount.Load() == 0 {
		return false, 0
	}
	key := makeCooldownKey(prov, region, model)
	now := t.currentTime()

	t.mu.RLock()
	entry, exists := t.modelEntries[key]
	sm := t.stateManager
	missTTL := t.cfg.SharedMissTTL
	var until time.Time
	if exists && entry != nil {
		until = entry.Until
	}
	missChecked, hasMiss := t.modelMissChecked[key]
	t.mu.RUnlock()

	if exists && now.Before(until) {
		return true, until.Sub(now)
	}

	if sm != nil {
		if hasMiss && missTTL > 0 && now.Sub(missChecked) < missTTL {
			return false, 0
		}
		if remote, ok := t.loadSharedEntry(ctx, sm, sharedModelCooldownKey(prov, region, model)); ok && now.Before(remote.Until) {
			t.mu.Lock()
			local, hasLocal := t.modelEntries[key]
			if !hasLocal || remote.Until.After(local.Until) {
				cp := remote
				t.modelEntries[key] = &cp
				t.modelCount.Store(int64(len(t.modelEntries)))
			}
			delete(t.modelMissChecked, key)
			t.mu.Unlock()
			return true, remote.Until.Sub(now)
		}
		if missTTL > 0 {
			t.mu.Lock()
			t.recordMissLocked(t.modelMissChecked, key, now, missTTL)
			t.mu.Unlock()
		}
	}

	return false, 0
}

// IsAccountCooledDown reports whether (prov, region, accountID) has an active account-level cooldown.
func (t *ModelCooldownTracker) IsAccountCooledDown(ctx context.Context, prov, region, accountID string) (bool, time.Duration) {
	if t == nil {
		return false, 0
	}
	if !t.hasStateManager.Load() && t.acctCount.Load() == 0 {
		return false, 0
	}
	key := makeCooldownKey(prov, region, accountID)
	now := t.currentTime()

	t.mu.RLock()
	entry, exists := t.acctEntries[key]
	sm := t.stateManager
	missTTL := t.cfg.SharedMissTTL
	var until time.Time
	if exists && entry != nil {
		until = entry.Until
	}
	missChecked, hasMiss := t.acctMissChecked[key]
	t.mu.RUnlock()

	if exists && now.Before(until) {
		return true, until.Sub(now)
	}

	if sm != nil {
		if hasMiss && missTTL > 0 && now.Sub(missChecked) < missTTL {
			return false, 0
		}
		if remote, ok := t.loadSharedEntry(ctx, sm, sharedAccountCooldownKey(prov, region, accountID)); ok && now.Before(remote.Until) {
			t.mu.Lock()
			local, hasLocal := t.acctEntries[key]
			if !hasLocal || remote.Until.After(local.Until) {
				cp := remote
				t.acctEntries[key] = &cp
				t.acctCount.Store(int64(len(t.acctEntries)))
			}
			delete(t.acctMissChecked, key)
			t.mu.Unlock()
			return true, remote.Until.Sub(now)
		}
		if missTTL > 0 {
			t.mu.Lock()
			t.recordMissLocked(t.acctMissChecked, key, now, missTTL)
			t.mu.Unlock()
		}
	}

	return false, 0
}

// SyncFromShared bypasses any cached negative miss for (prov, region, model, accountID)
// and refreshes local cooldown state immediately from the shared state manager.
func (t *ModelCooldownTracker) SyncFromShared(ctx context.Context, prov, region, model, accountID string) (bool, time.Duration) {
	if t == nil {
		return true, 0
	}
	acctKey := makeCooldownKey(prov, region, accountID)
	var modelKey cooldownLookupKey
	if model != "" {
		modelKey = makeCooldownKey(prov, region, model)
	}
	t.mu.Lock()
	delete(t.acctMissChecked, acctKey)
	if model != "" {
		delete(t.modelMissChecked, modelKey)
	}
	t.mu.Unlock()

	return t.IsAvailable(ctx, prov, region, model, accountID)
}

func (t *ModelCooldownTracker) recordMissLocked(m map[cooldownLookupKey]time.Time, key cooldownLookupKey, now time.Time, missTTL time.Duration) {
	if len(m) >= maxSharedMissCacheEntries {
		for k, checkedAt := range m {
			if now.Sub(checkedAt) >= missTTL {
				delete(m, k)
			}
		}
		if len(m) >= maxSharedMissCacheEntries {
			clear(m)
		}
	}
	m[key] = now
}

// IsAvailable reports whether (prov, region, model, accountID) is clear of BOTH
// account-level and model-scoped cooldowns. When unavailable, returns the longest
// remaining cooldown duration.
func (t *ModelCooldownTracker) IsAvailable(ctx context.Context, prov, region, model, accountID string) (bool, time.Duration) {
	if t == nil {
		return true, 0
	}
	var maxRem time.Duration
	if cd, rem := t.IsAccountCooledDown(ctx, prov, region, accountID); cd && rem > maxRem {
		maxRem = rem
	}
	if model != "" {
		if cd, rem := t.IsModelCooledDown(ctx, prov, region, model); cd && rem > maxRem {
			maxRem = rem
		}
	}
	if maxRem > 0 {
		return false, maxRem
	}
	return true, 0
}

// Clear removes a specific model cooldown entry from local tracking.
func (t *ModelCooldownTracker) Clear(prov, region, model string) {
	if t == nil {
		return
	}
	key := makeCooldownKey(prov, region, model)
	t.mu.Lock()
	delete(t.modelEntries, key)
	delete(t.modelMissChecked, key)
	t.modelCount.Store(int64(len(t.modelEntries)))
	t.mu.Unlock()
}

// ClearAll resets all local model and account cooldown entries.
func (t *ModelCooldownTracker) ClearAll() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.modelEntries = make(map[cooldownLookupKey]*cooldownEntry)
	t.acctEntries = make(map[cooldownLookupKey]*cooldownEntry)
	t.modelMissChecked = make(map[cooldownLookupKey]time.Time)
	t.acctMissChecked = make(map[cooldownLookupKey]time.Time)
	t.modelCount.Store(0)
	t.acctCount.Store(0)
	t.mu.Unlock()
}

// Snapshot returns a deterministically sorted slice of all currently active
// model-scoped and account-level cooldowns for admin diagnostics.
func (t *ModelCooldownTracker) Snapshot() []CooldownSnapshot {
	if t == nil {
		return nil
	}
	now := t.currentTime()

	t.mu.RLock()
	out := make([]CooldownSnapshot, 0, len(t.modelEntries)+len(t.acctEntries))
	for _, entry := range t.modelEntries {
		if entry != nil && now.Before(entry.Until) {
			out = append(out, CooldownSnapshot{
				Scope:               CooldownScopeModel,
				Provider:            entry.Provider,
				Region:              entry.Region,
				Model:               entry.Model,
				Until:               entry.Until,
				Remaining:           entry.Until.Sub(now),
				ConsecutiveFailures: entry.ConsecutiveFailures,
				Reason:              entry.Reason,
			})
		}
	}
	for _, entry := range t.acctEntries {
		if entry != nil && now.Before(entry.Until) {
			out = append(out, CooldownSnapshot{
				Scope:               CooldownScopeAccount,
				Provider:            entry.Provider,
				Region:              entry.Region,
				AccountID:           entry.AccountID,
				Until:               entry.Until,
				Remaining:           entry.Until.Sub(now),
				ConsecutiveFailures: entry.ConsecutiveFailures,
				Reason:              entry.Reason,
			})
		}
	}
	t.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].AccountID < out[j].AccountID
	})
	return out
}

func (t *ModelCooldownTracker) saveSharedEntry(ctx context.Context, sm state.Manager, key string, entry cooldownEntry, ttl time.Duration) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ttl <= 0 {
		return
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = sm.SaveCache(ctx, key, raw, ttl)
}

type sharedCacheDeleter interface {
	DeleteCache(ctx context.Context, key string) error
}

func (t *ModelCooldownTracker) clearSharedEntry(ctx context.Context, sm state.Manager, key string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deleter, ok := sm.(sharedCacheDeleter); ok {
		_ = deleter.DeleteCache(ctx, key)
		return
	}
	// Fallback when state.Manager does not implement DeleteCache: overwrite with an
	// already-expired tombstone with minimal TTL so cross-pod readers immediately clear.
	tombstone, err := json.Marshal(cooldownEntry{Until: time.Time{}})
	if err != nil {
		return
	}
	_ = sm.SaveCache(ctx, key, tombstone, time.Millisecond)
}

func (t *ModelCooldownTracker) loadSharedEntry(ctx context.Context, sm state.Manager, key string) (cooldownEntry, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := sm.LoadCache(ctx, key)
	if err != nil || len(raw) == 0 {
		return cooldownEntry{}, false
	}
	var entry cooldownEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return cooldownEntry{}, false
	}
	if entry.Until.IsZero() {
		return cooldownEntry{}, false
	}
	return entry, true
}
