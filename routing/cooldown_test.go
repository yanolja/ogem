package routing

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/state"
)

func TestModelCooldownTracker_ModelIsolationAndExponentialBackoff(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	tracker := NewModelCooldownTracker(CooldownConfig{
		BaseDuration:      10 * time.Second,
		MaxDuration:       60 * time.Second,
		BackoffMultiplier: 2.0,
		ResetAfter:        5 * time.Minute,
	}, nil)
	tracker.now = func() time.Time { return now }

	ctx := context.Background()

	// 1. 429 on claude-opus-4-6 cools down ONLY claude-opus-4-6, NOT claude-sonnet-4-6!
	d1 := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 0, "429")
	assert.Equal(t, 10*time.Second, d1)

	opusCooled, rem := tracker.IsModelCooledDown(ctx, "claude", "us-east-1", "claude-opus-4-6")
	assert.True(t, opusCooled)
	assert.Equal(t, 10*time.Second, rem)

	sonnetCooled, _ := tracker.IsModelCooledDown(ctx, "claude", "us-east-1", "claude-sonnet-4-6")
	assert.False(t, sonnetCooled, "429 on claude-opus-4-6 MUST NOT cool down claude-sonnet-4-6 on the same key")

	// 2. Exponential backoff: 10s -> 20s -> 40s -> 60s (capped at MaxDuration).
	d2 := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 0, "429")
	assert.Equal(t, 20*time.Second, d2)

	d3 := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 0, "429")
	assert.Equal(t, 40*time.Second, d3)

	d4 := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 0, "429")
	assert.Equal(t, 60*time.Second, d4)

	// 3. Explicit Retry-After overrides exponential backoff.
	dRetry := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 95*time.Second, "retry-after")
	assert.Equal(t, 95*time.Second, dRetry)

	// 4. Snapshot reports active cooldowns deterministically.
	snap := tracker.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, CooldownScopeModel, snap[0].Scope)
	assert.Equal(t, "claude-opus-4-6", snap[0].Model)
	assert.Equal(t, 5, snap[0].ConsecutiveFailures)
	assert.Equal(t, 95*time.Second, snap[0].Remaining)

	// 5. Advancing clock past cooldown makes it available again; RecordSuccess clears streak.
	now = now.Add(96 * time.Second)
	opusCooled, _ = tracker.IsModelCooledDown(ctx, "claude", "us-east-1", "claude-opus-4-6")
	assert.False(t, opusCooled)
	assert.Empty(t, tracker.Snapshot())

	tracker.RecordSuccess(ctx, "claude", "us-east-1", "claude-opus-4-6")
	dReset := tracker.RecordModelFailure(ctx, "claude", "us-east-1", "claude-opus-4-6", 0, "429")
	assert.Equal(t, 10*time.Second, dReset, "RecordSuccess must reset backoff streak to BaseDuration")
}

func TestModelCooldownTracker_AccountCooldownAndCrossPodSync(t *testing.T) {
	sm, stop := state.NewMemoryManager(4 << 20)
	defer stop()

	podA := NewModelCooldownTracker(CooldownConfig{BaseDuration: 30 * time.Second}, sm)
	podB := NewModelCooldownTracker(CooldownConfig{BaseDuration: 30 * time.Second}, sm)
	ctx := context.Background()

	// Pod A cools down claude-opus-4-6 -> Pod B observes it via shared state.Manager.
	podA.RecordModelFailure(ctx, "claude", "default", "claude-opus-4-6", 20*time.Second, "429")
	cooledB, remB := podB.IsModelCooledDown(ctx, "claude", "default", "claude-opus-4-6")
	assert.True(t, cooledB)
	assert.Greater(t, remB, time.Duration(0))

	// Sonnet remains available on Pod B.
	availSonnet, _ := podB.IsAvailable(ctx, "claude", "default", "claude-sonnet-4-6", "acct-1")
	assert.True(t, availSonnet)

	// Account-level failure on acct-1 disables ALL models on acct-1 across pods.
	podA.RecordAccountFailure(ctx, "claude", "default", "acct-1", 30*time.Second, "401 unauthorized")
	// SyncFromShared bypasses Pod B's negative-miss throttle immediately.
	availSonnet, remAcct := podB.SyncFromShared(ctx, "claude", "default", "claude-sonnet-4-6", "acct-1")
	assert.False(t, availSonnet)
	assert.Greater(t, remAcct, time.Duration(0))

	// Account acct-2 on same provider/region remains available!
	availOtherAcct, _ := podB.IsAvailable(ctx, "claude", "default", "claude-sonnet-4-6", "acct-2")
	assert.True(t, availOtherAcct)

	// Clearing account failure restores availability.
	podA.RecordAccountSuccess(ctx, "claude", "default", "acct-1")
	podB.RecordAccountSuccess(ctx, "claude", "default", "acct-1")
	availSonnetAfter, _ := podB.IsAvailable(ctx, "claude", "default", "claude-sonnet-4-6", "acct-1")
	assert.True(t, availSonnetAfter)
}

type countingStateManager struct {
	state.Manager
	loads   atomic.Int64
	saves   atomic.Int64
	deletes atomic.Int64
	mu      sync.Mutex
	store   map[string][]byte
}

func newCountingStateManager() *countingStateManager {
	return &countingStateManager{store: make(map[string][]byte)}
}

func (c *countingStateManager) Allow(context.Context, string, string, string, time.Duration) (bool, time.Duration, error) {
	return true, 0, nil
}

func (c *countingStateManager) Disable(context.Context, string, string, string, time.Duration) error {
	return nil
}

func (c *countingStateManager) SaveCache(_ context.Context, key string, value []byte, _ time.Duration) error {
	c.saves.Add(1)
	c.mu.Lock()
	cp := append([]byte(nil), value...)
	c.store[key] = cp
	c.mu.Unlock()
	return nil
}

func (c *countingStateManager) LoadCache(_ context.Context, key string) ([]byte, error) {
	c.loads.Add(1)
	c.mu.Lock()
	val := c.store[key]
	c.mu.Unlock()
	if len(val) == 0 {
		return nil, nil
	}
	return append([]byte(nil), val...), nil
}

type countingDeleterStateManager struct {
	*countingStateManager
}

func (c *countingDeleterStateManager) DeleteCache(_ context.Context, key string) error {
	c.deletes.Add(1)
	c.mu.Lock()
	delete(c.store, key)
	c.mu.Unlock()
	return nil
}

func TestModelCooldownTracker_NegativeCacheThrottleAndSuccessFastPath(t *testing.T) {
	baseSM := newCountingStateManager()
	sm := &countingDeleterStateManager{countingStateManager: baseSM}

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	podA := NewModelCooldownTracker(CooldownConfig{
		BaseDuration:  30 * time.Second,
		SharedMissTTL: 2 * time.Second,
	}, sm)
	podA.now = clock

	podB := NewModelCooldownTracker(CooldownConfig{
		BaseDuration:  30 * time.Second,
		SharedMissTTL: 2 * time.Second,
	}, sm)
	podB.now = clock

	ctx := context.Background()

	// 1. 100 repeated healthy checks on Pod B must hit LoadCache ONLY ONCE per key
	//    (1 account + 1 model = 2 total) within SharedMissTTL!
	for i := 0; i < 100; i++ {
		avail, rem := podB.IsAvailable(ctx, "openai", "us-east-1", "gpt-5.4", "acct-1")
		assert.True(t, avail)
		assert.Zero(t, rem)
	}
	assert.Equal(t, int64(2), sm.loads.Load(), "healthy checks within SharedMissTTL must be throttled")

	// 2. 100 RecordSuccess + RecordAccountSuccess on healthy endpoints must make ZERO shared writes/deletes!
	for i := 0; i < 100; i++ {
		podB.RecordSuccess(ctx, "openai", "us-east-1", "gpt-5.4")
		podB.RecordAccountSuccess(ctx, "openai", "us-east-1", "acct-1")
	}
	assert.Equal(t, int64(0), sm.saves.Load(), "healthy RecordSuccess must not write shared tombstones")
	assert.Equal(t, int64(0), sm.deletes.Load(), "healthy RecordSuccess must not call DeleteCache")

	// 3. Pod A records a cooldown -> Pod B observes it once SharedMissTTL elapses.
	podA.RecordModelFailure(ctx, "openai", "us-east-1", "gpt-5.4", 30*time.Second, "429")
	assert.Equal(t, int64(1), sm.saves.Load())

	// Still within 2s miss TTL: negative cache suppresses LoadCache.
	advance(1 * time.Second)
	availStillCached, _ := podB.IsAvailable(ctx, "openai", "us-east-1", "gpt-5.4", "acct-1")
	assert.True(t, availStillCached)
	assert.Equal(t, int64(2), sm.loads.Load())

	// After 2s miss TTL elapses: Pod B checks shared state and sees the cooldown!
	advance(2 * time.Second)
	availAfterTTL, remAfterTTL := podB.IsAvailable(ctx, "openai", "us-east-1", "gpt-5.4", "acct-1")
	assert.False(t, availAfterTTL)
	assert.Greater(t, remAfterTTL, time.Duration(0))

	// 4. RecordSuccess when a local cooldown DOES exist calls DeleteCache (not SaveCache tombstone).
	savesBefore := sm.saves.Load()
	podB.RecordSuccess(ctx, "openai", "us-east-1", "gpt-5.4")
	assert.Equal(t, savesBefore, sm.saves.Load(), "DeleteCache-capable state manager must not write SaveCache tombstones")
	assert.Equal(t, int64(1), sm.deletes.Load(), "RecordSuccess on active cooldown must call DeleteCache")

	// 5. Fallback to tombstone SaveCache when state.Manager does NOT implement DeleteCache.
	podFallback := NewModelCooldownTracker(CooldownConfig{BaseDuration: 30 * time.Second}, baseSM)
	podFallback.now = clock
	podFallback.RecordModelFailure(ctx, "claude", "us-west-2", "claude-opus-4-6", 20*time.Second, "429")
	savesAfterFail := baseSM.saves.Load()
	podFallback.RecordSuccess(ctx, "claude", "us-west-2", "claude-opus-4-6")
	assert.Equal(t, savesAfterFail+1, baseSM.saves.Load(), "non-deleter state manager falls back to tombstone SaveCache")
}

func TestModelCooldownTracker_ConcurrentRace(t *testing.T) {
	tracker := NewModelCooldownTracker(CooldownConfig{BaseDuration: time.Second, MaxDuration: 10 * time.Second}, nil)
	ctx := context.Background()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				tracker.RecordModelFailure(ctx, "openai", "us-east-1", "gpt-5.4", 0, "429")
				_, _ = tracker.IsAvailable(ctx, "openai", "us-east-1", "gpt-5.4", "acc-1")
				_ = tracker.Snapshot()
				if i%5 == 0 {
					tracker.RecordSuccess(ctx, "openai", "us-east-1", "gpt-5.4")
				}
			}
		}(g)
	}
	wg.Wait()
}
