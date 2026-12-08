package compat

import (
	"strings"
	"sync"
	"time"
)

// KeyHealth is a closed 2-state health indicator for a credential in a KeyPool.
type KeyHealth uint8

const (
	// KeyHealthy indicates the credential is eligible for immediate selection.
	KeyHealthy KeyHealth = 0
	// KeyCoolingDown indicates the credential is temporarily sidelined after a rate-limit or auth failure.
	KeyCoolingDown KeyHealth = 1
)

// String returns a human-readable state label for KeyHealth.
func (h KeyHealth) String() string {
	switch h {
	case KeyHealthy:
		return "healthy"
	case KeyCoolingDown:
		return "cooling_down"
	default:
		return "unknown"
	}
}

const (
	defaultRateLimitCooldownBase = 15 * time.Second
	defaultRateLimitCooldownMax  = 5 * time.Minute
	defaultAuthFailureCooldown   = 10 * time.Minute
	maxExplicitRetryAfter        = 24 * time.Hour
)

// KeyPoolEntryStatus is a sanitized, read-only status snapshot of one key slot.
// Raw key material is never exposed.
type KeyPoolEntryStatus struct {
	Index             int       `json:"index"`
	MaskedKey         string    `json:"masked_key"`
	Health            KeyHealth `json:"health"`
	Healthy           bool      `json:"healthy"`
	ConsecutiveErrors int       `json:"consecutive_errors"`
	CooldownUntil     time.Time `json:"cooldown_until,omitempty"`
}

type keyEntry struct {
	key               string
	masked            string
	health            KeyHealth
	consecutiveErrors int
	cooldownUntil     time.Time
}

// KeyPool manages thread-safe multi-account credential rotation with per-key cooldown isolation.
type KeyPool struct {
	mu      sync.Mutex
	entries []keyEntry
	next    int
	now     func() time.Time
}

// NewKeyPool constructs a KeyPool from raw API keys using the system clock.
// Blank entries are trimmed and ignored, duplicates are removed preserving order,
// and an empty slice is accepted cleanly for keyless local providers.
func NewKeyPool(keys []string) *KeyPool {
	return NewKeyPoolWithClock(keys, time.Now)
}

// NewKeyPoolWithClock constructs a KeyPool with an injectable clock for deterministic testing.
func NewKeyPoolWithClock(keys []string, now func() time.Time) *KeyPool {
	if now == nil {
		now = time.Now
	}

	seen := make(map[string]struct{}, len(keys))
	entries := make([]keyEntry, 0, len(keys))
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		entries = append(entries, keyEntry{
			key:    trimmed,
			masked: maskAPIKey(trimmed),
			health: KeyHealthy,
		})
	}

	return &KeyPool{
		entries: entries,
		now:     now,
	}
}

// Acquire selects the next healthy credential to use.
// Healthy keys are chosen in round-robin order with least-consecutive-errors tiebreak,
// skipping keys currently in cooldown. If the pool is empty or every key is currently
// cooling down, Acquire fails closed and returns (-1, "", false).
func (p *KeyPool) Acquire() (index int, key string, ok bool) {
	idx, key, _, ok := p.AcquireWithRetry()
	return idx, key, ok
}

// AcquireWithRetry selects the next healthy credential to use.
// When the pool is empty it returns (-1, "", 0, false).
// When all credentials are currently cooling down it fails closed, returning
// (-1, "", retryAfter, false) where retryAfter is the earliest remaining cooldown duration.
func (p *KeyPool) AcquireWithRetry() (index int, key string, retryAfter time.Duration, ok bool) {
	if p == nil {
		return -1, "", 0, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	n := len(p.entries)
	if n == 0 {
		return -1, "", 0, false
	}

	now := p.now()
	p.refreshExpiredLocked(now)

	bestHealthy := -1
	bestErrors := 0
	for offset := 0; offset < n; offset++ {
		idx := (p.next + offset) % n
		e := &p.entries[idx]
		if e.health != KeyHealthy {
			continue
		}
		if bestHealthy == -1 || e.consecutiveErrors < bestErrors {
			bestHealthy = idx
			bestErrors = e.consecutiveErrors
		}
	}

	if bestHealthy >= 0 {
		p.next = (bestHealthy + 1) % n
		return bestHealthy, p.entries[bestHealthy].key, 0, true
	}

	// All keys are cooling down; fail closed and report the earliest cooldown expiry.
	earliest := p.entries[0].cooldownUntil
	for i := 1; i < n; i++ {
		if p.entries[i].cooldownUntil.Before(earliest) {
			earliest = p.entries[i].cooldownUntil
		}
	}
	wait := earliest.Sub(now)
	if wait <= 0 {
		wait = time.Millisecond
	}
	return -1, "", wait, false
}

// ReportSuccess clears consecutive errors and marks the given key slot healthy.
func (p *KeyPool) ReportSuccess(index int) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if index < 0 || index >= len(p.entries) {
		return
	}
	e := &p.entries[index]
	e.consecutiveErrors = 0
	e.health = KeyHealthy
	e.cooldownUntil = time.Time{}
}

// ReportRateLimited places only the specified key slot into cooldown.
// When retryAfter > 0 it is honored (capped at 24h); otherwise exponential backoff
// starting at 15s and capped at 5m is applied based on consecutive errors.
func (p *KeyPool) ReportRateLimited(index int, retryAfter time.Duration) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if index < 0 || index >= len(p.entries) {
		return
	}
	e := &p.entries[index]
	e.consecutiveErrors++

	cooldown := retryAfter
	if cooldown <= 0 {
		cooldown = rateLimitBackoff(e.consecutiveErrors)
	} else if cooldown > maxExplicitRetryAfter {
		cooldown = maxExplicitRetryAfter
	}

	e.health = KeyCoolingDown
	e.cooldownUntil = p.now().Add(cooldown)
}

// ReportAuthFailure places an unauthorized/revoked key slot into a 10-minute cooldown
// so healthy accounts continue serving traffic without interruption.
func (p *KeyPool) ReportAuthFailure(index int) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if index < 0 || index >= len(p.entries) {
		return
	}
	e := &p.entries[index]
	e.consecutiveErrors++
	e.health = KeyCoolingDown
	e.cooldownUntil = p.now().Add(defaultAuthFailureCooldown)
}

// Len returns the total number of distinct credentials in the pool.
func (p *KeyPool) Len() int {
	if p == nil {
		return 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// HealthyCount returns the number of credentials currently eligible without cooldown.
func (p *KeyPool) HealthyCount() int {
	if p == nil {
		return 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.refreshExpiredLocked(p.now())
	healthy := 0
	for i := range p.entries {
		if p.entries[i].health == KeyHealthy {
			healthy++
		}
	}
	return healthy
}

// Snapshot returns a sanitized copy of every key slot's current status.
// Raw credentials are never included.
func (p *KeyPool) Snapshot() []KeyPoolEntryStatus {
	if p == nil {
		return []KeyPoolEntryStatus{}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.refreshExpiredLocked(p.now())
	out := make([]KeyPoolEntryStatus, len(p.entries))
	for i := range p.entries {
		e := &p.entries[i]
		out[i] = KeyPoolEntryStatus{
			Index:             i,
			MaskedKey:         e.masked,
			Health:            e.health,
			Healthy:           e.health == KeyHealthy,
			ConsecutiveErrors: e.consecutiveErrors,
			CooldownUntil:     e.cooldownUntil,
		}
	}
	return out
}

func (p *KeyPool) currentTime() time.Time {
	if p == nil {
		return time.Now()
	}
	p.mu.Lock()
	fn := p.now
	p.mu.Unlock()
	return fn()
}

func (p *KeyPool) refreshExpiredLocked(now time.Time) {
	for i := range p.entries {
		e := &p.entries[i]
		if e.health == KeyCoolingDown && !now.Before(e.cooldownUntil) {
			e.health = KeyHealthy
			e.cooldownUntil = time.Time{}
		}
	}
}

func rateLimitBackoff(consecutiveErrors int) time.Duration {
	d := defaultRateLimitCooldownBase
	for i := 1; i < consecutiveErrors && d < defaultRateLimitCooldownMax; i++ {
		d *= 2
		if d > defaultRateLimitCooldownMax {
			return defaultRateLimitCooldownMax
		}
	}
	return d
}

func maskAPIKey(raw string) string {
	n := len(raw)
	switch {
	case n == 0:
		return ""
	case n <= 8:
		return "***"
	case n < 12:
		return raw[:2] + "..." + raw[n-2:]
	default:
		return raw[:3] + "..." + raw[n-4:]
	}
}
