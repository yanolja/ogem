package routing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultHedgeDelay    = 150 * time.Millisecond
	defaultMaxHedgeRate  = 0.10
	minMaxHedgeRate      = 0.01
	maxMaxHedgeRate      = 1.0
	defaultHedgeBurstCap = 4
	hedgeTokenScale      = 1_000_000
)

// HedgePolicy configures speculative (hedged) multi-region execution.
// Its zero value is fail-safe with hedging disabled.
type HedgePolicy struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	Delay        time.Duration `yaml:"delay" json:"delay"`
	MaxHedgeRate float64       `yaml:"max_hedge_rate" json:"max_hedge_rate"`
	Adaptive     bool          `yaml:"adaptive" json:"adaptive"`
}

func normalizeHedgePolicy(p HedgePolicy) HedgePolicy {
	if p.Delay <= 0 {
		p.Delay = defaultHedgeDelay
	}
	switch {
	case math.IsNaN(p.MaxHedgeRate) || math.IsInf(p.MaxHedgeRate, 0) || p.MaxHedgeRate <= 0:
		p.MaxHedgeRate = defaultMaxHedgeRate
	case p.MaxHedgeRate < minMaxHedgeRate:
		p.MaxHedgeRate = minMaxHedgeRate
	case p.MaxHedgeRate > maxMaxHedgeRate:
		p.MaxHedgeRate = maxMaxHedgeRate
	}
	return p
}

// HedgeBudget enforces a request-ratio token bucket cap on speculative hedge requests
// so widespread upstream slowdowns cannot cause a 2x request amplification storm.
type HedgeBudget struct {
	mu            sync.Mutex
	tokensMicro   int64
	rateMicro     int64
	burstCapMicro int64
}

// NewHedgeBudget creates a token-bucket hedge limiter with the given max hedge rate
// (fraction in [0.01, 1.0]) and maximum burst capacity in whole hedge tokens.
func NewHedgeBudget(maxRate float64, burstCap int) *HedgeBudget {
	rate := normalizeHedgePolicy(HedgePolicy{MaxHedgeRate: maxRate}).MaxHedgeRate
	if burstCap <= 0 {
		burstCap = defaultHedgeBurstCap
	}
	burstMicro := int64(burstCap) * hedgeTokenScale
	initialMicro := int64(hedgeTokenScale)
	if initialMicro > burstMicro {
		initialMicro = burstMicro
	}
	return &HedgeBudget{
		tokensMicro:   initialMicro,
		rateMicro:     int64(math.Round(rate * hedgeTokenScale)),
		burstCapMicro: burstMicro,
	}
}

// Credit records one primary request and adds MaxHedgeRate fractional hedge tokens
// up to the configured burst cap.
func (b *HedgeBudget) Credit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.tokensMicro += b.rateMicro
	if b.tokensMicro > b.burstCapMicro {
		b.tokensMicro = b.burstCapMicro
	}
	b.mu.Unlock()
}

// Allow attempts to consume one whole hedge token. Returns true iff a hedge is permitted.
func (b *HedgeBudget) Allow() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokensMicro < hedgeTokenScale {
		return false
	}
	b.tokensMicro -= hedgeTokenScale
	return true
}

// SetRate hot-updates the fractional hedge credit rate.
func (b *HedgeBudget) SetRate(maxRate float64) {
	if b == nil {
		return
	}
	rate := normalizeHedgePolicy(HedgePolicy{MaxHedgeRate: maxRate}).MaxHedgeRate
	b.mu.Lock()
	b.rateMicro = int64(math.Round(rate * hedgeTokenScale))
	if b.tokensMicro > b.burstCapMicro {
		b.tokensMicro = b.burstCapMicro
	}
	b.mu.Unlock()
}

// HedgeCandidate describes a single callable endpoint target for hedged execution.
type HedgeCandidate[T any] struct {
	Name string
	Call func(ctx context.Context) (T, error)
}

// HedgeResult captures the winning value and execution metadata from ExecuteHedge.
type HedgeResult[T any] struct {
	Value       T
	WinnerIndex int
	Hedged      bool
	Attempts    int
	Latency     time.Duration
}

// HedgeStats holds atomic snapshot counters for a HedgeExecutor.
type HedgeStats struct {
	TotalRequests  int64 `json:"total_requests"`
	HedgedRequests int64 `json:"hedged_requests"`
	HedgeWins      int64 `json:"hedge_wins"`
	BudgetDenied   int64 `json:"budget_denied"`
}

// HedgeExecutor coordinates speculative hedged execution with hot-reloadable policy,
// a bounded token-bucket hedge budget, and atomic telemetry counters.
type HedgeExecutor struct {
	mu     sync.RWMutex
	policy HedgePolicy
	budget *HedgeBudget

	totalRequests  atomic.Int64
	hedgedRequests atomic.Int64
	hedgeWins      atomic.Int64
	budgetDenied   atomic.Int64
}

// NewHedgeExecutor constructs a thread-safe HedgeExecutor with normalized policy defaults.
func NewHedgeExecutor(policy HedgePolicy) *HedgeExecutor {
	norm := normalizeHedgePolicy(policy)
	return &HedgeExecutor{
		policy: norm,
		budget: NewHedgeBudget(norm.MaxHedgeRate, defaultHedgeBurstCap),
	}
}

// UpdatePolicy hot-reloads the executor's HedgePolicy atomically under lock.
func (e *HedgeExecutor) UpdatePolicy(policy HedgePolicy) {
	if e == nil {
		return
	}
	norm := normalizeHedgePolicy(policy)
	e.mu.Lock()
	e.policy = norm
	if e.budget == nil {
		e.budget = NewHedgeBudget(norm.MaxHedgeRate, defaultHedgeBurstCap)
	} else {
		e.budget.SetRate(norm.MaxHedgeRate)
	}
	e.mu.Unlock()
}

// Policy returns a value snapshot of the current normalized HedgePolicy.
func (e *HedgeExecutor) Policy() HedgePolicy {
	if e == nil {
		return HedgePolicy{}
	}
	e.mu.RLock()
	p := e.policy
	e.mu.RUnlock()
	return p
}

// Stats returns an atomic point-in-time snapshot of hedging telemetry.
func (e *HedgeExecutor) Stats() HedgeStats {
	if e == nil {
		return HedgeStats{}
	}
	return HedgeStats{
		TotalRequests:  e.totalRequests.Load(),
		HedgedRequests: e.hedgedRequests.Load(),
		HedgeWins:      e.hedgeWins.Load(),
		BudgetDenied:   e.budgetDenied.Load(),
	}
}

func (e *HedgeExecutor) snapshotPolicyAndBudget() (HedgePolicy, *HedgeBudget) {
	e.mu.RLock()
	p := e.policy
	b := e.budget
	e.mu.RUnlock()
	return p, b
}

func (e *HedgeExecutor) allowHedge(b *HedgeBudget) bool {
	if b != nil && b.Allow() {
		return true
	}
	e.budgetDenied.Add(1)
	return false
}

type hedgeOutcome[T any] struct {
	idx int
	val T
	err error
}

func invokeCandidate[T any](ctx context.Context, idx int, c HedgeCandidate[T]) (T, error) {
	if c.Call == nil {
		var zero T
		return zero, fmt.Errorf("hedge: candidate %d (%s) has nil call function", idx, c.Name)
	}
	return c.Call(ctx)
}

// ExecuteHedge runs candidate 0 and, if enabled and candidate 0 does not respond
// within the effective hedge delay (and hedge budget permits), speculatively races
// candidate 1. The first non-error response wins and immediately cancels the loser.
// If candidate 0 errors before the delay expires, candidate 1 is invoked immediately
// as a fast failover without waiting for the delay timer.
func ExecuteHedge[T any](
	ctx context.Context,
	exec *HedgeExecutor,
	delayOverride time.Duration,
	candidates []HedgeCandidate[T],
) (HedgeResult[T], error) {
	if len(candidates) == 0 {
		return HedgeResult[T]{}, errors.New("hedge: no candidates provided")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	start := time.Now()

	// Fail-safe direct execution when executor is nil, disabled, or single candidate.
	if exec == nil {
		val, err := invokeCandidate(ctx, 0, candidates[0])
		return HedgeResult[T]{
			Value:       val,
			WinnerIndex: 0,
			Hedged:      false,
			Attempts:    1,
			Latency:     time.Since(start),
		}, err
	}

	policy, budget := exec.snapshotPolicyAndBudget()
	exec.totalRequests.Add(1)

	if !policy.Enabled || len(candidates) == 1 {
		val, err := invokeCandidate(ctx, 0, candidates[0])
		return HedgeResult[T]{
			Value:       val,
			WinnerIndex: 0,
			Hedged:      false,
			Attempts:    1,
			Latency:     time.Since(start),
		}, err
	}

	// Credit budget once per eligible primary request.
	if budget != nil {
		budget.Credit()
	}

	effectiveDelay := policy.Delay
	if delayOverride > 0 {
		effectiveDelay = delayOverride
	}
	if effectiveDelay <= 0 {
		effectiveDelay = defaultHedgeDelay
	}

	// Buffered for both potential goroutines so losers never block or leak.
	resCh := make(chan hedgeOutcome[T], 2)

	ctx0, cancel0 := context.WithCancel(ctx)
	defer cancel0()

	go func() {
		val, err := invokeCandidate(ctx0, 0, candidates[0])
		resCh <- hedgeOutcome[T]{idx: 0, val: val, err: err}
	}()

	timer := time.NewTimer(effectiveDelay)
	defer timer.Stop()

	// Phase 1: wait for primary completion, hedge timer, or caller cancellation.
	select {
	case out0 := <-resCh:
		cancel0()
		return finishBeforeHedge(ctx, start, out0, candidates[1])

	case <-ctx.Done():
		cancel0()
		return HedgeResult[T]{
			Attempts: 1,
			Latency:  time.Since(start),
		}, ctx.Err()

	case <-timer.C:
		// Guard against boundary race where candidate 0 completed concurrently with timer.
		select {
		case out0 := <-resCh:
			cancel0()
			return finishBeforeHedge(ctx, start, out0, candidates[1])
		default:
		}
	}

	// Phase 2: timer fired while candidate 0 is still in flight; enforce hedge budget.
	if !exec.allowHedge(budget) {
		select {
		case out0 := <-resCh:
			cancel0()
			if out0.err == nil {
				return HedgeResult[T]{
					Value:       out0.val,
					WinnerIndex: 0,
					Hedged:      false,
					Attempts:    1,
					Latency:     time.Since(start),
				}, nil
			}
			return HedgeResult[T]{
				Attempts: 1,
				Latency:  time.Since(start),
			}, out0.err

		case <-ctx.Done():
			cancel0()
			return HedgeResult[T]{
				Attempts: 1,
				Latency:  time.Since(start),
			}, ctx.Err()
		}
	}

	// Launch speculative hedge candidate 1.
	exec.hedgedRequests.Add(1)
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()

	go func() {
		val, err := invokeCandidate(ctx1, 1, candidates[1])
		resCh <- hedgeOutcome[T]{idx: 1, val: val, err: err}
	}()

	// Race both in-flight candidates; first nil error wins and cancels the other.
	var lastErr error
	for remaining := 2; remaining > 0; remaining-- {
		select {
		case out := <-resCh:
			if out.err == nil {
				if out.idx == 0 {
					cancel1()
				} else {
					cancel0()
					exec.hedgeWins.Add(1)
				}
				return HedgeResult[T]{
					Value:       out.val,
					WinnerIndex: out.idx,
					Hedged:      true,
					Attempts:    2,
					Latency:     time.Since(start),
				}, nil
			}
			if out.idx == 0 {
				cancel0()
			} else {
				cancel1()
			}
			lastErr = out.err

		case <-ctx.Done():
			cancel0()
			cancel1()
			return HedgeResult[T]{
				Hedged:   true,
				Attempts: 2,
				Latency:  time.Since(start),
			}, ctx.Err()
		}
	}

	return HedgeResult[T]{
		Hedged:   true,
		Attempts: 2,
		Latency:  time.Since(start),
	}, lastErr
}

func finishBeforeHedge[T any](
	ctx context.Context,
	start time.Time,
	out0 hedgeOutcome[T],
	backup HedgeCandidate[T],
) (HedgeResult[T], error) {
	if out0.err == nil {
		return HedgeResult[T]{
			Value:       out0.val,
			WinnerIndex: 0,
			Hedged:      false,
			Attempts:    1,
			Latency:     time.Since(start),
		}, nil
	}

	// Do not attempt failover if the caller's context is already done.
	if ctx.Err() != nil {
		return HedgeResult[T]{
			Attempts: 1,
			Latency:  time.Since(start),
		}, out0.err
	}

	// Fast failover to candidate 1 without sleeping for the hedge delay.
	val1, err1 := invokeCandidate(ctx, 1, backup)
	if err1 == nil {
		return HedgeResult[T]{
			Value:       val1,
			WinnerIndex: 1,
			Hedged:      false,
			Attempts:    2,
			Latency:     time.Since(start),
		}, nil
	}

	return HedgeResult[T]{
		Attempts: 2,
		Latency:  time.Since(start),
	}, err1
}
