package routing

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestBreakerState_StringMarshalAndLegacyInterop(t *testing.T) {
	cases := []struct {
		state      BreakerState
		wantStr    string
		wantJSON   string
		wantLegacy CircuitState
	}{
		{BreakerClosed, "closed", `"closed"`, CircuitClosed},
		{BreakerOpen, "open", `"open"`, CircuitOpen},
		{BreakerHalfOpen, "half_open", `"half_open"`, CircuitHalfOpen},
		{BreakerState(99), "unknown", `"unknown"`, CircuitOpen},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.wantStr, tc.state.String())
		assert.Equal(t, tc.wantLegacy, tc.state.CircuitState())
		raw, err := json.Marshal(tc.state)
		require.NoError(t, err)
		assert.Equal(t, tc.wantJSON, string(raw))
	}
}

func TestBreakerConfigFromLegacy(t *testing.T) {
	nilCfg := BreakerConfigFromLegacy(true, nil)
	assert.True(t, nilCfg.Enabled)
	assert.Equal(t, defaultBreakerFailureThreshold, nilCfg.FailureThreshold)
	assert.Equal(t, defaultBreakerSuccessThreshold, nilCfg.SuccessThreshold)
	assert.Equal(t, defaultBreakerOpenTimeout, nilCfg.OpenTimeout)
	assert.Equal(t, defaultBreakerHalfOpenMaxInFlight, nilCfg.HalfOpenMaxInFlight)

	legacy := &CircuitBreakerConfig{
		FailureThreshold: 7,
		SuccessThreshold: 3,
		Timeout:          45 * time.Second,
	}
	cfg := BreakerConfigFromLegacy(true, legacy)
	assert.True(t, cfg.Enabled)
	assert.Equal(t, 7, cfg.FailureThreshold)
	assert.Equal(t, 3, cfg.SuccessThreshold)
	assert.Equal(t, 45*time.Second, cfg.OpenTimeout)
	assert.Equal(t, 1, cfg.HalfOpenMaxInFlight)
}

func TestCircuitBreakerRegistry_DisabledPassthroughAndZeroValue(t *testing.T) {
	// Zero value config has Enabled: false.
	reg := NewCircuitBreakerRegistry(BreakerConfig{})
	assert.False(t, DefaultBreakerConfig().Enabled)

	for i := 0; i < 20; i++ {
		assert.True(t, reg.Allow("openai", "us-east-1"))
		reg.RecordFailure("openai", "us-east-1")
	}
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.True(t, reg.Allow("openai", "us-east-1"))
	reg.RecordSuccess("openai", "us-east-1")
	assert.Empty(t, reg.Snapshot())
}

func TestCircuitBreakerRegistry_NilSafe(t *testing.T) {
	var reg *CircuitBreakerRegistry
	assert.True(t, reg.Allow("openai", "us-east-1"))
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.Empty(t, reg.Snapshot())
	assert.NotPanics(t, func() {
		reg.ReleaseProbe("openai", "us-east-1")
		reg.RecordSuccess("openai", "us-east-1")
		reg.RecordFailure("openai", "us-east-1")
		reg.Reset("openai", "us-east-1")
		reg.UpdateConfig(BreakerConfig{Enabled: true})
	})
}

func TestCircuitBreakerRegistry_ReleaseProbePreventsHalfOpenWedge(t *testing.T) {
	start := time.Date(2026, 12, 8, 13, 30, 0, 0, time.UTC)
	clk := newFakeClock(start)

	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    2,
		SuccessThreshold:    2,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxInFlight: 1,
	})
	reg.now = clk.Now

	// Safe no-op on unknown and Closed endpoints.
	reg.ReleaseProbe("openai", "us-east-1")
	assert.Empty(t, reg.Snapshot())

	// Trip to Open.
	reg.RecordFailure("openai", "us-east-1")
	reg.RecordFailure("openai", "us-east-1")
	require.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))

	// ReleaseProbe while Open is a safe no-op.
	reg.ReleaseProbe("openai", "us-east-1")
	assert.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))

	// Advance past OpenTimeout and consume the sole HalfOpen probe slot.
	clk.Advance(10 * time.Second)
	require.True(t, reg.Allow("openai", "us-east-1"))
	require.Equal(t, BreakerHalfOpen, reg.State("openai", "us-east-1"))
	assert.False(t, reg.Allow("openai", "us-east-1"), "second caller must wait while probe is in flight")

	// Simulate local admission rejection / pre-dispatch cancellation: release probe slot.
	reg.ReleaseProbe("openai", "us-east-1")
	// Extra releases must clamp cleanly at 0 without changing state or counters.
	reg.ReleaseProbe("openai", "us-east-1")

	snap := reg.Snapshot()["openai:us-east-1"]
	assert.Equal(t, BreakerHalfOpen, snap.State)
	assert.Equal(t, 0, snap.ConsecutiveSuccesses)
	assert.Equal(t, 0, snap.ConsecutiveFailures)
	assert.Equal(t, int64(1), snap.TotalTrips)

	// Next request can acquire the released probe slot and recover to Closed.
	require.True(t, reg.Allow("openai", "us-east-1"))
	assert.False(t, reg.Allow("openai", "us-east-1"))
	reg.RecordSuccess("openai", "us-east-1")
	assert.Equal(t, BreakerHalfOpen, reg.State("openai", "us-east-1"))

	require.True(t, reg.Allow("openai", "us-east-1"))
	reg.RecordSuccess("openai", "us-east-1")
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.True(t, reg.Allow("openai", "us-east-1"))

	// Verify multi-slot HalfOpenMaxInFlight partial release.
	reg2 := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    1,
		SuccessThreshold:    1,
		OpenTimeout:         5 * time.Second,
		HalfOpenMaxInFlight: 2,
	})
	reg2.now = clk.Now
	reg2.RecordFailure("claude", "us-west-2")
	clk.Advance(5 * time.Second)
	require.True(t, reg2.Allow("claude", "us-west-2"))
	require.True(t, reg2.Allow("claude", "us-west-2"))
	assert.False(t, reg2.Allow("claude", "us-west-2"))
	reg2.ReleaseProbe("claude", "us-west-2")
	require.True(t, reg2.Allow("claude", "us-west-2"))
	assert.False(t, reg2.Allow("claude", "us-west-2"))
	reg2.RecordSuccess("claude", "us-west-2")
	assert.Equal(t, BreakerClosed, reg2.State("claude", "us-west-2"))
}

func TestCircuitBreakerRegistry_FullLifecycleTransitions(t *testing.T) {
	start := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    3,
		SuccessThreshold:    2,
		OpenTimeout:         30 * time.Second,
		HalfOpenMaxInFlight: 1,
	})
	reg.now = clk.Now

	// Unknown endpoint starts Closed and is allowed.
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.True(t, reg.Allow("openai", "us-east-1"))

	// Two failures below threshold, then a success resets the streak.
	reg.RecordFailure("openai", "us-east-1")
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	reg.RecordSuccess("openai", "us-east-1")

	snap := reg.Snapshot()["openai:us-east-1"]
	assert.Equal(t, 0, snap.ConsecutiveFailures)
	assert.Equal(t, 1, snap.ConsecutiveSuccesses)
	assert.Nil(t, snap.OpenedUntil)

	// Three consecutive failures trip Closed -> Open.
	reg.RecordFailure("openai", "us-east-1")
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))

	snap = reg.Snapshot()["openai:us-east-1"]
	assert.Equal(t, BreakerOpen, snap.State)
	assert.Equal(t, int64(1), snap.TotalTrips)
	assert.Equal(t, 3, snap.ConsecutiveFailures)
	require.NotNil(t, snap.OpenedUntil)
	assert.Equal(t, start.Add(30*time.Second), *snap.OpenedUntil)

	// Fast-fail while Open before timeout.
	clk.Advance(29 * time.Second)
	assert.False(t, reg.Allow("openai", "us-east-1"))

	// Stale success/failure while Open must NOT close or double-trip.
	reg.RecordSuccess("openai", "us-east-1")
	assert.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, int64(1), reg.Snapshot()["openai:us-east-1"].TotalTrips)

	// Advance past OpenTimeout -> Open transitions to HalfOpen on Allow.
	clk.Advance(1 * time.Second)
	assert.True(t, reg.Allow("openai", "us-east-1"))
	assert.Equal(t, BreakerHalfOpen, reg.State("openai", "us-east-1"))
	assert.Nil(t, reg.Snapshot()["openai:us-east-1"].OpenedUntil)

	// Second concurrent caller blocked because HalfOpenMaxInFlight == 1.
	assert.False(t, reg.Allow("openai", "us-east-1"))

	// First probe succeeds -> still HalfOpen (SuccessThreshold == 2), slot released.
	reg.RecordSuccess("openai", "us-east-1")
	assert.Equal(t, BreakerHalfOpen, reg.State("openai", "us-east-1"))
	assert.Equal(t, 1, reg.Snapshot()["openai:us-east-1"].ConsecutiveSuccesses)

	// Second probe allowed, third blocked while in-flight.
	assert.True(t, reg.Allow("openai", "us-east-1"))
	assert.False(t, reg.Allow("openai", "us-east-1"))

	// Second probe succeeds -> transitions HalfOpen -> Closed!
	reg.RecordSuccess("openai", "us-east-1")
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.True(t, reg.Allow("openai", "us-east-1"))
	assert.True(t, reg.Allow("openai", "us-east-1"))
}

func TestCircuitBreakerRegistry_HalfOpenConcurrencyAndProbeFailureRetrip(t *testing.T) {
	start := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    2,
		SuccessThreshold:    3,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxInFlight: 2,
	})
	reg.now = clk.Now

	// Trip to Open.
	reg.RecordFailure("claude", "us-west-2")
	reg.RecordFailure("claude", "us-west-2")
	require.Equal(t, BreakerOpen, reg.State("claude", "us-west-2"))

	// Advance past timeout and grant up to 2 probes.
	clk.Advance(10 * time.Second)
	assert.True(t, reg.Allow("claude", "us-west-2"))
	assert.True(t, reg.Allow("claude", "us-west-2"))
	assert.False(t, reg.Allow("claude", "us-west-2"))
	assert.Equal(t, BreakerHalfOpen, reg.State("claude", "us-west-2"))

	// One probe succeeds, then the second probe fails -> immediately re-trips to Open!
	reg.RecordSuccess("claude", "us-west-2")
	assert.Equal(t, BreakerHalfOpen, reg.State("claude", "us-west-2"))

	clk.Advance(2 * time.Second)
	reg.RecordFailure("claude", "us-west-2")
	assert.Equal(t, BreakerOpen, reg.State("claude", "us-west-2"))
	assert.False(t, reg.Allow("claude", "us-west-2"))

	snap := reg.Snapshot()["claude:us-west-2"]
	assert.Equal(t, int64(2), snap.TotalTrips)
	require.NotNil(t, snap.OpenedUntil)
	assert.Equal(t, start.Add(22*time.Second), *snap.OpenedUntil)
}

func TestCircuitBreakerRegistry_EndpointIsolationAndReset(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC))
	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:          true,
		FailureThreshold: 1,
		OpenTimeout:      time.Minute,
	})
	reg.now = clk.Now

	// Trip endpoint with region and check empty-region endpoint stays healthy.
	reg.RecordFailure("vertex", "us-central1")
	assert.Equal(t, BreakerOpen, reg.State("vertex", "us-central1"))
	assert.False(t, reg.Allow("vertex", "us-central1"))

	assert.Equal(t, BreakerClosed, reg.State("vertex", ""))
	assert.True(t, reg.Allow("vertex", ""))

	// Snapshot includes both endpoints with canonical keys.
	snaps := reg.Snapshot()
	require.Contains(t, snaps, "vertex:us-central1")
	require.Contains(t, snaps, "vertex")
	assert.Equal(t, "vertex", snaps["vertex"].Endpoint)

	// Resetting unknown endpoint is a safe no-op.
	reg.Reset("nonexistent", "eu-west-1")

	// Resetting Open endpoint immediately restores Closed traffic.
	reg.Reset("vertex", "us-central1")
	assert.Equal(t, BreakerClosed, reg.State("vertex", "us-central1"))
	assert.True(t, reg.Allow("vertex", "us-central1"))
	assert.Nil(t, reg.Snapshot()["vertex:us-central1"].OpenedUntil)
}

func TestCircuitBreakerRegistry_HotReloadUpdateConfig(t *testing.T) {
	start := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:          true,
		FailureThreshold: 2,
		SuccessThreshold: 1,
		OpenTimeout:      60 * time.Second,
	})
	reg.now = clk.Now

	// Trip to Open with 60s timeout.
	reg.RecordFailure("gemini", "asia-northeast1")
	reg.RecordFailure("gemini", "asia-northeast1")
	require.Equal(t, BreakerOpen, reg.State("gemini", "asia-northeast1"))

	clk.Advance(10 * time.Second)
	assert.False(t, reg.Allow("gemini", "asia-northeast1"))

	// Hot-reload OpenTimeout down to 5s -> already-open circuit becomes eligible immediately.
	reg.UpdateConfig(BreakerConfig{
		Enabled:          true,
		FailureThreshold: 2,
		SuccessThreshold: 1,
		OpenTimeout:      5 * time.Second,
	})
	assert.True(t, reg.Allow("gemini", "asia-northeast1"))
	assert.Equal(t, BreakerHalfOpen, reg.State("gemini", "asia-northeast1"))

	// Hot-reload to disable -> Allow always returns true and probe slot clears.
	reg.UpdateConfig(BreakerConfig{Enabled: false})
	assert.True(t, reg.Allow("gemini", "asia-northeast1"))
	assert.True(t, reg.Allow("gemini", "asia-northeast1"))

	// Re-enable -> HalfOpen probe slot was cleared so a fresh probe can enter and close it.
	reg.UpdateConfig(BreakerConfig{
		Enabled:          true,
		FailureThreshold: 2,
		SuccessThreshold: 1,
		OpenTimeout:      5 * time.Second,
	})
	assert.True(t, reg.Allow("gemini", "asia-northeast1"))
	reg.RecordSuccess("gemini", "asia-northeast1")
	assert.Equal(t, BreakerClosed, reg.State("gemini", "asia-northeast1"))
}

func TestCircuitBreakerRegistry_SnapshotJSONAndCorruptStateFailClosed(t *testing.T) {
	reg := NewCircuitBreakerRegistry(BreakerConfig{Enabled: true})
	reg.now = nil // Exercises time.Now fallback in currentTime().

	assert.True(t, reg.Allow("bedrock", "us-east-1"))
	snaps := reg.Snapshot()
	raw, err := json.Marshal(snaps)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"state":"closed"`)

	// Inject invalid state directly to verify fail-closed default branch.
	reg.mu.Lock()
	reg.entries["bedrock:us-east-1"].state = BreakerState(255)
	reg.mu.Unlock()
	assert.False(t, reg.Allow("bedrock", "us-east-1"))
}

func TestCircuitBreakerRegistry_ConcurrentStress(t *testing.T) {
	start := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    3,
		SuccessThreshold:    2,
		OpenTimeout:         5 * time.Second,
		HalfOpenMaxInFlight: 2,
	})
	reg.now = clk.Now

	endpoints := [][2]string{
		{"openai", "us-east-1"},
		{"claude", "us-west-2"},
		{"vertex", "us-central1"},
	}

	var allowedCount atomic.Int64
	var wg sync.WaitGroup

	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				ep := endpoints[(id+i)%len(endpoints)]
				if reg.Allow(ep[0], ep[1]) {
					allowedCount.Add(1)
					switch (id + i) % 5 {
					case 0:
						reg.RecordFailure(ep[0], ep[1])
					case 1:
						reg.ReleaseProbe(ep[0], ep[1])
					default:
						reg.RecordSuccess(ep[0], ep[1])
					}
				}
				switch i % 25 {
				case 0:
					clk.Advance(2 * time.Second)
				case 7:
					_ = reg.State(ep[0], ep[1])
				case 13:
					_ = reg.Snapshot()
				case 19:
					reg.UpdateConfig(BreakerConfig{
						Enabled:             true,
						FailureThreshold:    3 + (i % 3),
						SuccessThreshold:    2,
						OpenTimeout:         5 * time.Second,
						HalfOpenMaxInFlight: 2,
					})
				case 23:
					reg.Reset(ep[0], ep[1])
				}
			}
		}(g)
	}

	wg.Wait()
	assert.Greater(t, allowedCount.Load(), int64(0))
	assert.NotEmpty(t, reg.Snapshot())
}
