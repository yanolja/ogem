package routing

import (
	"context"
	"sync"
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
	availSonnet, remAcct := podB.IsAvailable(ctx, "claude", "default", "claude-sonnet-4-6", "acct-1")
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
