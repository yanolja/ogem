package routing

import (
	"github.com/goccy/go-json"
	"sync"
	"sync/atomic"
	"time"
)

// BreakerState is a closed 3-state uint8 enum for per-endpoint circuit breakers.
// The zero value (BreakerClosed) allows normal traffic.
//
// Note: routing/router.go already declares the legacy string-typed CircuitState
// and CircuitBreakerConfig; BreakerState provides CircuitState() for zero-friction
// interop with EndpointStatus without modifying router.go.
type BreakerState uint8

const (
	// BreakerClosed allows normal traffic through to the endpoint.
	BreakerClosed BreakerState = iota
	// BreakerOpen fast-fails traffic until OpenTimeout elapses.
	BreakerOpen
	// BreakerHalfOpen allows bounded probe traffic to test endpoint recovery.
	BreakerHalfOpen
)

// String returns the canonical lowercase representation of the breaker state.
func (s BreakerState) String() string {
	switch s {
	case BreakerClosed:
		return "closed"
	case BreakerOpen:
		return "open"
	case BreakerHalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes the breaker state as its canonical JSON string.
func (s BreakerState) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// CircuitState converts the closed uint8 BreakerState into the legacy string
// CircuitState used by EndpointStatus. Unknown values fail closed as CircuitOpen.
func (s BreakerState) CircuitState() CircuitState {
	switch s {
	case BreakerClosed:
		return CircuitClosed
	case BreakerOpen:
		return CircuitOpen
	case BreakerHalfOpen:
		return CircuitHalfOpen
	default:
		return CircuitOpen
	}
}

const (
	defaultBreakerFailureThreshold    = 5
	defaultBreakerSuccessThreshold    = 2
	defaultBreakerOpenTimeout         = 30 * time.Second
	defaultBreakerHalfOpenMaxInFlight = 1
)

// BreakerConfig configures per-endpoint circuit breaking.
// Its zero value is safe and leaves circuit breaking disabled (Enabled: false).
type BreakerConfig struct {
	Enabled             bool          `yaml:"enabled" json:"enabled"`
	FailureThreshold    int           `yaml:"failure_threshold" json:"failure_threshold"`
	SuccessThreshold    int           `yaml:"success_threshold" json:"success_threshold"`
	OpenTimeout         time.Duration `yaml:"open_timeout" json:"open_timeout"`
	HalfOpenMaxInFlight int           `yaml:"half_open_max_in_flight" json:"half_open_max_in_flight"`
}

// DefaultBreakerConfig returns recommended defaults with Enabled set to false.
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{
		Enabled:             false,
		FailureThreshold:    defaultBreakerFailureThreshold,
		SuccessThreshold:    defaultBreakerSuccessThreshold,
		OpenTimeout:         defaultBreakerOpenTimeout,
		HalfOpenMaxInFlight: defaultBreakerHalfOpenMaxInFlight,
	}
}

// BreakerConfigFromLegacy converts a legacy *CircuitBreakerConfig from RoutingConfig
// into a normalized BreakerConfig. A nil legacy config yields safe defaults.
func BreakerConfigFromLegacy(enabled bool, legacy *CircuitBreakerConfig) BreakerConfig {
	cfg := BreakerConfig{Enabled: enabled}
	if legacy != nil {
		cfg.FailureThreshold = legacy.FailureThreshold
		cfg.SuccessThreshold = legacy.SuccessThreshold
		cfg.OpenTimeout = legacy.Timeout
	}
	return normalizeBreakerConfig(cfg)
}

func normalizeBreakerConfig(cfg BreakerConfig) BreakerConfig {
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = defaultBreakerFailureThreshold
	}
	if cfg.SuccessThreshold <= 0 {
		cfg.SuccessThreshold = defaultBreakerSuccessThreshold
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = defaultBreakerOpenTimeout
	}
	if cfg.HalfOpenMaxInFlight <= 0 {
		cfg.HalfOpenMaxInFlight = defaultBreakerHalfOpenMaxInFlight
	}
	return cfg
}

// CircuitSnapshot captures an immutable point-in-time view of an endpoint's
// circuit breaker for health checks, routing APIs, and Prometheus metrics.
type CircuitSnapshot struct {
	Endpoint             string       `json:"endpoint"`
	State                BreakerState `json:"state"`
	ConsecutiveFailures  int          `json:"consecutive_failures"`
	ConsecutiveSuccesses int          `json:"consecutive_successes"`
	TotalTrips           int64        `json:"total_trips"`
	LastStateChange      time.Time    `json:"last_state_change"`
	OpenedUntil          *time.Time   `json:"opened_until,omitempty"`
}

type breakerKey struct {
	provider string
	region   string
}

type circuitEntry struct {
	state                BreakerState
	consecutiveFailures  int
	consecutiveSuccesses atomic.Int64
	halfOpenInFlight     int
	totalTrips           int64
	lastStateChange      time.Time
	openedUntil          time.Time
}

// CircuitBreakerRegistry tracks independent 3-state circuit breakers per
// (provider, region) endpoint. All exported methods are safe for concurrent use.
type CircuitBreakerRegistry struct {
	enabled       atomic.Bool
	mu            sync.RWMutex
	cfg           BreakerConfig
	entries       map[string]*circuitEntry
	entriesByPair map[breakerKey]*circuitEntry
	now           func() time.Time
}

// NewCircuitBreakerRegistry creates a thread-safe per-endpoint circuit breaker registry.
func NewCircuitBreakerRegistry(cfg BreakerConfig) *CircuitBreakerRegistry {
	normalized := normalizeBreakerConfig(cfg)
	reg := &CircuitBreakerRegistry{
		cfg:           normalized,
		entries:       make(map[string]*circuitEntry),
		entriesByPair: make(map[breakerKey]*circuitEntry),
		now:           time.Now,
	}
	reg.enabled.Store(normalized.Enabled)
	return reg
}

// UpdateConfig hot-reloads the circuit breaker configuration safely.
func (r *CircuitBreakerRegistry) UpdateConfig(cfg BreakerConfig) {
	if r == nil {
		return
	}
	normalized := normalizeBreakerConfig(cfg)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.cfg = normalized
	r.enabled.Store(normalized.Enabled)
	for _, entry := range r.entries {
		if !normalized.Enabled {
			entry.halfOpenInFlight = 0
		}
		if entry.state == BreakerOpen && !entry.lastStateChange.IsZero() {
			entry.openedUntil = entry.lastStateChange.Add(normalized.OpenTimeout)
		}
	}
}

// CanAllow performs a non-mutating readiness check reporting whether (provider, region)
// would currently permit traffic (either Closed, Open past OpenTimeout, or HalfOpen
// with spare probe capacity). Safe for Router candidate filtering without consuming
// HalfOpen probe slots.
func (r *CircuitBreakerRegistry) CanAllow(provider, region string) bool {
	if r == nil || !r.enabled.Load() {
		return true
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if !r.cfg.Enabled {
		return true
	}

	entry, exists := r.entriesByPair[breakerKey{provider: provider, region: region}]
	if !exists {
		return true
	}

	switch entry.state {
	case BreakerClosed:
		return true
	case BreakerOpen:
		return !r.currentTime().Before(entry.openedUntil)
	case BreakerHalfOpen:
		return entry.halfOpenInFlight < r.cfg.HalfOpenMaxInFlight
	default:
		return false
	}
}

// Allow reports whether a request to (provider, region) is permitted.
// It returns true when the registry is nil, disabled, or the circuit is Closed.
// When Open and OpenTimeout has elapsed, it transitions to HalfOpen and grants
// up to HalfOpenMaxInFlight concurrent probe requests.
func (r *CircuitBreakerRegistry) Allow(provider, region string) bool {
	if r == nil || !r.enabled.Load() {
		return true
	}

	bk := breakerKey{provider: provider, region: region}

	// RLock fast-path for already-tracked Closed (or still-Open) circuits with zero string allocation.
	r.mu.RLock()
	if !r.cfg.Enabled {
		r.mu.RUnlock()
		return true
	}
	if entry, exists := r.entriesByPair[bk]; exists {
		switch entry.state {
		case BreakerClosed:
			r.mu.RUnlock()
			return true
		case BreakerOpen:
			if r.currentTime().Before(entry.openedUntil) {
				r.mu.RUnlock()
				return false
			}
		}
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.cfg.Enabled {
		return true
	}

	now := r.currentTime()
	entry := r.getOrCreateEntryLocked(provider, region, now)

	switch entry.state {
	case BreakerClosed:
		return true
	case BreakerOpen:
		if !now.Before(entry.openedUntil) {
			entry.state = BreakerHalfOpen
			entry.consecutiveFailures = 0
			entry.consecutiveSuccesses.Store(0)
			entry.halfOpenInFlight = 1
			entry.lastStateChange = now
			entry.openedUntil = time.Time{}
			return true
		}
		return false
	case BreakerHalfOpen:
		if entry.halfOpenInFlight < r.cfg.HalfOpenMaxInFlight {
			entry.halfOpenInFlight++
			return true
		}
		return false
	default:
		// Fail closed on any invalid state.
		return false
	}
}

// ReleaseProbe releases a previously acquired HalfOpen probe slot without
// recording a success or failure. Call this when an allowed HalfOpen attempt
// is rejected locally or canceled before upstream dispatch so the endpoint
// does not stay wedged in HalfOpen. Safe to call on nil receivers or when no
// probe slot is held (clamped at 0).
func (r *CircuitBreakerRegistry) ReleaseProbe(provider, region string) {
	if r == nil || !r.enabled.Load() {
		return
	}

	bk := breakerKey{provider: provider, region: region}
	r.mu.RLock()
	if entry, exists := r.entriesByPair[bk]; !exists || entry.halfOpenInFlight == 0 {
		r.mu.RUnlock()
		return
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, exists := r.entriesByPair[bk]
	if !exists {
		return
	}
	if entry.halfOpenInFlight > 0 {
		entry.halfOpenInFlight--
	}
}

// RecordSuccess records a successful request outcome for (provider, region).
// In Closed state it resets the consecutive failure counter; in HalfOpen state
// it releases a probe slot and closes the circuit once SuccessThreshold
// consecutive successes are observed.
func (r *CircuitBreakerRegistry) RecordSuccess(provider, region string) {
	if r == nil || !r.enabled.Load() {
		return
	}

	bk := breakerKey{provider: provider, region: region}

	// RLock fast-path when circuit is already Closed with zero consecutive failures.
	r.mu.RLock()
	if !r.cfg.Enabled {
		r.mu.RUnlock()
		return
	}
	if entry, exists := r.entriesByPair[bk]; exists && entry.state == BreakerClosed && entry.consecutiveFailures == 0 {
		entry.consecutiveSuccesses.Add(1)
		r.mu.RUnlock()
		return
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.cfg.Enabled {
		return
	}

	now := r.currentTime()
	entry := r.getOrCreateEntryLocked(provider, region, now)

	switch entry.state {
	case BreakerClosed:
		entry.consecutiveFailures = 0
		entry.consecutiveSuccesses.Add(1)
	case BreakerHalfOpen:
		if entry.halfOpenInFlight > 0 {
			entry.halfOpenInFlight--
		}
		entry.consecutiveFailures = 0
		succ := entry.consecutiveSuccesses.Add(1)
		if int(succ) >= r.cfg.SuccessThreshold {
			entry.state = BreakerClosed
			entry.consecutiveFailures = 0
			entry.consecutiveSuccesses.Store(0)
			entry.halfOpenInFlight = 0
			entry.lastStateChange = now
			entry.openedUntil = time.Time{}
		}
	case BreakerOpen:
		// Ignore stale successes while the circuit is Open (fail-closed).
	}
}

// RecordFailure records a failed request outcome for (provider, region).
// In Closed state it trips to Open once FailureThreshold consecutive failures
// occur; in HalfOpen state a single probe failure immediately re-trips to Open.
func (r *CircuitBreakerRegistry) RecordFailure(provider, region string) {
	if r == nil || !r.enabled.Load() {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.cfg.Enabled {
		return
	}

	now := r.currentTime()
	entry := r.getOrCreateEntryLocked(provider, region, now)

	switch entry.state {
	case BreakerClosed:
		entry.consecutiveSuccesses.Store(0)
		entry.consecutiveFailures++
		if entry.consecutiveFailures >= r.cfg.FailureThreshold {
			entry.state = BreakerOpen
			entry.halfOpenInFlight = 0
			entry.totalTrips++
			entry.lastStateChange = now
			entry.openedUntil = now.Add(r.cfg.OpenTimeout)
		}
	case BreakerHalfOpen:
		entry.state = BreakerOpen
		entry.consecutiveSuccesses.Store(0)
		entry.consecutiveFailures++
		entry.halfOpenInFlight = 0
		entry.totalTrips++
		entry.lastStateChange = now
		entry.openedUntil = now.Add(r.cfg.OpenTimeout)
	case BreakerOpen:
		entry.consecutiveFailures++
	}
}

// State returns the current breaker state for (provider, region).
func (r *CircuitBreakerRegistry) State(provider, region string) BreakerState {
	if r == nil {
		return BreakerClosed
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, exists := r.entriesByPair[breakerKey{provider: provider, region: region}]
	if !exists {
		return BreakerClosed
	}
	return entry.state
}

// Reset manually returns the endpoint's circuit breaker to BreakerClosed and
// clears consecutive failure/success counters and any open window.
func (r *CircuitBreakerRegistry) Reset(provider, region string) {
	_ = r.resetExisting(provider, region)
}

func (r *CircuitBreakerRegistry) resetExisting(provider, region string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, exists := r.entriesByPair[breakerKey{provider: provider, region: region}]
	if !exists {
		return false
	}

	entry.state = BreakerClosed
	entry.consecutiveFailures = 0
	entry.consecutiveSuccesses.Store(0)
	entry.halfOpenInFlight = 0
	entry.openedUntil = time.Time{}
	entry.lastStateChange = r.currentTime()
	return true
}

func (r *CircuitBreakerRegistry) snapshotEndpoint(provider, region string) (CircuitSnapshot, bool) {
	if r == nil {
		return CircuitSnapshot{}, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, exists := r.entriesByPair[breakerKey{provider: provider, region: region}]
	if !exists {
		return CircuitSnapshot{}, false
	}
	return snapshotFromEntry(circuitEndpointKey(provider, region), entry), true
}

// Snapshot returns a point-in-time copy of all tracked endpoint circuits.
func (r *CircuitBreakerRegistry) Snapshot() map[string]CircuitSnapshot {
	if r == nil {
		return map[string]CircuitSnapshot{}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]CircuitSnapshot, len(r.entries))
	for key, entry := range r.entries {
		out[key] = snapshotFromEntry(key, entry)
	}
	return out
}

func snapshotFromEntry(key string, entry *circuitEntry) CircuitSnapshot {
	snap := CircuitSnapshot{
		Endpoint:             key,
		State:                entry.state,
		ConsecutiveFailures:  entry.consecutiveFailures,
		ConsecutiveSuccesses: int(entry.consecutiveSuccesses.Load()),
		TotalTrips:           entry.totalTrips,
		LastStateChange:      entry.lastStateChange,
	}
	if entry.state == BreakerOpen && !entry.openedUntil.IsZero() {
		until := entry.openedUntil
		snap.OpenedUntil = &until
	}
	return snap
}

func (r *CircuitBreakerRegistry) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *CircuitBreakerRegistry) getOrCreateEntryLocked(provider, region string, now time.Time) *circuitEntry {
	bk := breakerKey{provider: provider, region: region}
	entry, exists := r.entriesByPair[bk]
	if !exists {
		key := circuitEndpointKey(provider, region)
		entry = &circuitEntry{
			state:           BreakerClosed,
			lastStateChange: now,
		}
		r.entries[key] = entry
		r.entriesByPair[bk] = entry
	}
	return entry
}

func circuitEndpointKey(provider, region string) string {
	if region == "" {
		return provider
	}
	return provider + ":" + region
}
