package routing

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteHedge_FailSafeAndDisabled(t *testing.T) {
	t.Run("empty candidates returns error", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{Enabled: true, Delay: 10 * time.Millisecond})
		_, err := ExecuteHedge[string](context.Background(), exec, 0, nil)
		require.Error(t, err)
	})

	t.Run("zero-value policy disables hedging and runs primary only", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{})
		assert.False(t, exec.Policy().Enabled)

		var secondaryCalled atomic.Bool
		candidates := []HedgeCandidate[string]{
			{
				Name: "openai/us-east-1",
				Call: func(ctx context.Context) (string, error) {
					time.Sleep(15 * time.Millisecond)
					return "primary-ok", nil
				},
			},
			{
				Name: "openai/us-west-2",
				Call: func(ctx context.Context) (string, error) {
					secondaryCalled.Store(true)
					return "secondary-ok", nil
				},
			},
		}

		res, err := ExecuteHedge(context.Background(), exec, 5*time.Millisecond, candidates)
		require.NoError(t, err)
		assert.Equal(t, "primary-ok", res.Value)
		assert.Equal(t, 0, res.WinnerIndex)
		assert.False(t, res.Hedged)
		assert.Equal(t, 1, res.Attempts)
		assert.False(t, secondaryCalled.Load())

		stats := exec.Stats()
		assert.Equal(t, int64(1), stats.TotalRequests)
		assert.Equal(t, int64(0), stats.HedgedRequests)
	})

	t.Run("nil executor runs primary directly", func(t *testing.T) {
		candidates := []HedgeCandidate[string]{
			{Name: "primary", Call: func(ctx context.Context) (string, error) { return "direct", nil }},
			{Name: "backup", Call: func(ctx context.Context) (string, error) { return "backup", nil }},
		}

		res, err := ExecuteHedge(context.Background(), nil, 1*time.Millisecond, candidates)
		require.NoError(t, err)
		assert.Equal(t, "direct", res.Value)
		assert.Equal(t, 0, res.WinnerIndex)
		assert.False(t, res.Hedged)
		assert.Equal(t, 1, res.Attempts)
	})

	t.Run("single candidate never hedges even when enabled", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{Enabled: true, Delay: 5 * time.Millisecond, MaxHedgeRate: 1.0})
		candidates := []HedgeCandidate[string]{
			{
				Name: "solo",
				Call: func(ctx context.Context) (string, error) {
					time.Sleep(15 * time.Millisecond)
					return "solo-ok", nil
				},
			},
		}

		res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
		require.NoError(t, err)
		assert.Equal(t, "solo-ok", res.Value)
		assert.Equal(t, 0, res.WinnerIndex)
		assert.False(t, res.Hedged)
		assert.Equal(t, 1, res.Attempts)
	})
}

func TestExecuteHedge_FastPrimarySkipsSecondary(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        200 * time.Millisecond,
		MaxHedgeRate: 1.0,
	})

	var secondaryCalled atomic.Bool
	candidates := []HedgeCandidate[string]{
		{
			Name: "openai/us-east-1",
			Call: func(ctx context.Context) (string, error) {
				return "fast-primary", nil
			},
		},
		{
			Name: "openai/us-west-2",
			Call: func(ctx context.Context) (string, error) {
				secondaryCalled.Store(true)
				return "secondary", nil
			},
		},
	}

	res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
	require.NoError(t, err)
	assert.Equal(t, "fast-primary", res.Value)
	assert.Equal(t, 0, res.WinnerIndex)
	assert.False(t, res.Hedged)
	assert.Equal(t, 1, res.Attempts)
	assert.False(t, secondaryCalled.Load())

	stats := exec.Stats()
	assert.Equal(t, int64(1), stats.TotalRequests)
	assert.Equal(t, int64(0), stats.HedgedRequests)
	assert.Equal(t, int64(0), stats.HedgeWins)
}

func TestExecuteHedge_SlowPrimaryBeatenByHedgeAndCanceled(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        20 * time.Millisecond,
		MaxHedgeRate: 0.10, // Default rate should still allow first slow request to hedge
	})

	primaryCanceled := make(chan struct{})
	primaryExited := make(chan struct{})

	candidates := []HedgeCandidate[string]{
		{
			Name: "vertex/us-central1",
			Call: func(ctx context.Context) (string, error) {
				defer close(primaryExited)
				select {
				case <-ctx.Done():
					close(primaryCanceled)
					return "", ctx.Err()
				case <-time.After(5 * time.Second):
					return "too-slow-primary", nil
				}
			},
		},
		{
			Name: "vertex/europe-west4",
			Call: func(ctx context.Context) (string, error) {
				return "fast-hedge-winner", nil
			},
		},
	}

	start := time.Now()
	res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "fast-hedge-winner", res.Value)
	assert.Equal(t, 1, res.WinnerIndex)
	assert.True(t, res.Hedged)
	assert.Equal(t, 2, res.Attempts)
	assert.Less(t, elapsed, 500*time.Millisecond)

	// Primary's context MUST be canceled promptly and goroutine must exit cleanly.
	select {
	case <-primaryCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected primary context to be canceled promptly after hedge won")
	}
	select {
	case <-primaryExited:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected primary goroutine to exit cleanly without leaking")
	}

	stats := exec.Stats()
	assert.Equal(t, int64(1), stats.TotalRequests)
	assert.Equal(t, int64(1), stats.HedgedRequests)
	assert.Equal(t, int64(1), stats.HedgeWins)
	assert.Equal(t, int64(0), stats.BudgetDenied)
}

func TestExecuteHedge_PrimaryWinsAfterHedgeLaunchedCancelsHedge(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        15 * time.Millisecond,
		MaxHedgeRate: 1.0,
	})

	hedgeStarted := make(chan struct{})
	hedgeCanceled := make(chan struct{})
	hedgeExited := make(chan struct{})

	candidates := []HedgeCandidate[string]{
		{
			Name: "primary",
			Call: func(ctx context.Context) (string, error) {
				<-hedgeStarted
				return "primary-after-hedge", nil
			},
		},
		{
			Name: "backup",
			Call: func(ctx context.Context) (string, error) {
				defer close(hedgeExited)
				close(hedgeStarted)
				select {
				case <-ctx.Done():
					close(hedgeCanceled)
					return "", ctx.Err()
				case <-time.After(5 * time.Second):
					return "slow-backup", nil
				}
			},
		},
	}

	res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
	require.NoError(t, err)
	assert.Equal(t, "primary-after-hedge", res.Value)
	assert.Equal(t, 0, res.WinnerIndex)
	assert.True(t, res.Hedged)
	assert.Equal(t, 2, res.Attempts)

	select {
	case <-hedgeCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected hedge context to be canceled promptly when primary won")
	}
	select {
	case <-hedgeExited:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected hedge goroutine to exit cleanly")
	}

	stats := exec.Stats()
	assert.Equal(t, int64(1), stats.HedgedRequests)
	assert.Equal(t, int64(0), stats.HedgeWins)
}

func TestExecuteHedge_FastPrimaryFailureTriggersImmediateFailover(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        5 * time.Second, // Very long delay; must NOT sleep for it!
		MaxHedgeRate: 0.10,
	})

	candidates := []HedgeCandidate[string]{
		{
			Name: "openai/us-east-1",
			Call: func(ctx context.Context) (string, error) {
				return "", errors.New("upstream 503")
			},
		},
		{
			Name: "openai/us-west-2",
			Call: func(ctx context.Context) (string, error) {
				return "failover-ok", nil
			},
		},
	}

	start := time.Now()
	res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "failover-ok", res.Value)
	assert.Equal(t, 1, res.WinnerIndex)
	assert.False(t, res.Hedged)
	assert.Equal(t, 2, res.Attempts)
	assert.Less(t, elapsed, 500*time.Millisecond, "fast failover must not wait for hedge delay")
}

func TestExecuteHedge_BothFailReturnsErrorWithoutGoroutineLeak(t *testing.T) {
	t.Run("both fail during hedged race", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{
			Enabled:      true,
			Delay:        10 * time.Millisecond,
			MaxHedgeRate: 1.0,
		})

		var wg sync.WaitGroup
		wg.Add(2)

		errPrimary := errors.New("primary failed")
		errBackup := errors.New("backup failed")

		candidates := []HedgeCandidate[string]{
			{
				Name: "primary",
				Call: func(ctx context.Context) (string, error) {
					defer wg.Done()
					time.Sleep(25 * time.Millisecond)
					return "", errPrimary
				},
			},
			{
				Name: "backup",
				Call: func(ctx context.Context) (string, error) {
					defer wg.Done()
					time.Sleep(5 * time.Millisecond)
					return "", errBackup
				},
			},
		}

		res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
		require.Error(t, err)
		assert.True(t, errors.Is(err, errPrimary) || errors.Is(err, errBackup))
		assert.True(t, res.Hedged)
		assert.Equal(t, 2, res.Attempts)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("candidate goroutines did not exit cleanly")
		}
	})

	t.Run("both fail during fast failover", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{
			Enabled:      true,
			Delay:        2 * time.Second,
			MaxHedgeRate: 1.0,
		})

		errBackup := errors.New("backup also failed")
		candidates := []HedgeCandidate[string]{
			{
				Name: "primary",
				Call: func(ctx context.Context) (string, error) {
					return "", errors.New("primary fast error")
				},
			},
			{
				Name: "backup",
				Call: func(ctx context.Context) (string, error) {
					return "", errBackup
				},
			},
		}

		res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
		require.ErrorIs(t, err, errBackup)
		assert.False(t, res.Hedged)
		assert.Equal(t, 2, res.Attempts)
	})

	t.Run("backup errors first then primary succeeds", func(t *testing.T) {
		exec := NewHedgeExecutor(HedgePolicy{
			Enabled:      true,
			Delay:        10 * time.Millisecond,
			MaxHedgeRate: 1.0,
		})

		backupDone := make(chan struct{})
		candidates := []HedgeCandidate[string]{
			{
				Name: "primary",
				Call: func(ctx context.Context) (string, error) {
					<-backupDone
					return "primary-recovered", nil
				},
			},
			{
				Name: "backup",
				Call: func(ctx context.Context) (string, error) {
					defer close(backupDone)
					return "", errors.New("backup transient error")
				},
			},
		}

		res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
		require.NoError(t, err)
		assert.Equal(t, "primary-recovered", res.Value)
		assert.Equal(t, 0, res.WinnerIndex)
		assert.True(t, res.Hedged)
		assert.Equal(t, 2, res.Attempts)
	})
}

func TestExecuteHedge_BudgetEnforcesMaxHedgeRateUnderConcurrency(t *testing.T) {
	const (
		totalReqs = 100
		maxRate   = 0.10
	)

	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        5 * time.Millisecond,
		MaxHedgeRate: maxRate,
	})

	var (
		wg             sync.WaitGroup
		secondaryCalls atomic.Int64
	)

	for i := 0; i < totalReqs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			candidates := []HedgeCandidate[string]{
				{
					Name: "slow-primary",
					Call: func(ctx context.Context) (string, error) {
						select {
						case <-ctx.Done():
							return "", ctx.Err()
						case <-time.After(25 * time.Millisecond):
							return "primary", nil
						}
					},
				},
				{
					Name: "fast-backup",
					Call: func(ctx context.Context) (string, error) {
						secondaryCalls.Add(1)
						return "backup", nil
					},
				},
			}

			res, err := ExecuteHedge(context.Background(), exec, 0, candidates)
			assert.NoError(t, err)
			assert.NotEmpty(t, res.Value)
		}()
	}

	wg.Wait()

	stats := exec.Stats()
	assert.Equal(t, int64(totalReqs), stats.TotalRequests)
	// Initial 1 token + 100 * 0.10 = at most 11 hedges allowed (strict cap well below 2x!).
	assert.LessOrEqual(t, stats.HedgedRequests, int64(11), "hedge rate must stay capped by MaxHedgeRate")
	assert.GreaterOrEqual(t, stats.HedgedRequests, int64(1), "at least one hedge should be permitted")
	assert.Equal(t, stats.HedgedRequests, secondaryCalls.Load())
	assert.Equal(t, int64(totalReqs)-stats.HedgedRequests, stats.BudgetDenied)
}

func TestExecuteHedge_BurstCapPreventsOutageAmplification(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{
		Enabled:      true,
		Delay:        5 * time.Millisecond,
		MaxHedgeRate: 0.10,
	})

	// 200 fast primary requests accumulate tokens, which MUST clamp at defaultHedgeBurstCap (4).
	for i := 0; i < 200; i++ {
		candidates := []HedgeCandidate[string]{
			{Name: "primary", Call: func(ctx context.Context) (string, error) { return "fast", nil }},
			{Name: "backup", Call: func(ctx context.Context) (string, error) { return "backup", nil }},
		}
		res, err := ExecuteHedge(context.Background(), exec, 100*time.Millisecond, candidates)
		require.NoError(t, err)
		assert.False(t, res.Hedged)
	}

	// Sudden outage: 40 concurrent slow requests.
	// Max allowed hedges during storm = burstCap(4) + 40*0.10(4) = 8 (never 40!).
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			candidates := []HedgeCandidate[string]{
				{
					Name: "stalled-primary",
					Call: func(ctx context.Context) (string, error) {
						select {
						case <-ctx.Done():
							return "", ctx.Err()
						case <-time.After(20 * time.Millisecond):
							return "primary", nil
						}
					},
				},
				{
					Name: "backup",
					Call: func(ctx context.Context) (string, error) {
						return "backup", nil
					},
				},
			}
			_, err := ExecuteHedge(context.Background(), exec, 0, candidates)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	stats := exec.Stats()
	assert.LessOrEqual(t, stats.HedgedRequests, int64(defaultHedgeBurstCap+4))
	assert.Greater(t, stats.BudgetDenied, int64(25))
}

func TestHedgeExecutor_HotReloadAndContextCancellation(t *testing.T) {
	exec := NewHedgeExecutor(HedgePolicy{Enabled: false})
	assert.Equal(t, defaultHedgeDelay, exec.Policy().Delay)
	assert.InDelta(t, defaultMaxHedgeRate, exec.Policy().MaxHedgeRate, 1e-9)

	// Hot-reload policy with clamped values
	exec.UpdatePolicy(HedgePolicy{
		Enabled:      true,
		Delay:        10 * time.Millisecond,
		MaxHedgeRate: 5.0, // clamped to 1.0
		Adaptive:     true,
	})
	p := exec.Policy()
	assert.True(t, p.Enabled)
	assert.True(t, p.Adaptive)
	assert.Equal(t, 10*time.Millisecond, p.Delay)
	assert.InDelta(t, 1.0, p.MaxHedgeRate, 1e-9)

	// Caller cancellation propagates immediately
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()

	candidates := []HedgeCandidate[string]{
		{
			Name: "primary",
			Call: func(c context.Context) (string, error) {
				<-c.Done()
				return "", c.Err()
			},
		},
		{
			Name: "backup",
			Call: func(c context.Context) (string, error) {
				<-c.Done()
				return "", c.Err()
			},
		},
	}

	_, err := ExecuteHedge(ctx, exec, 5*time.Millisecond, candidates)
	require.ErrorIs(t, err, context.Canceled)
}
