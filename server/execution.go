package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/routing"
)

const (
	maxLocalRateLimitWaits = 3
	maxLocalRateLimitWait  = 10 * time.Second
)

// sleepWithContext blocks for d or until ctx is canceled. Never uses bare time.Sleep.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type tpmWindow struct {
	start time.Time
	used  int
}

// endpointTPMTracker enforces per-endpoint 1-minute MaxTokensPerMinute budgets
// using pre-flight estimates and post-flight reconciliation with actual usage.
type endpointTPMTracker struct {
	mu      sync.Mutex
	windows map[string]*tpmWindow
}

func newEndpointTPMTracker() *endpointTPMTracker {
	return &endpointTPMTracker{
		windows: make(map[string]*tpmWindow),
	}
}

// Allow checks and reserves estimatedTokens against limitTPM for key.
// If a single request alone exceeds limitTPM on an empty window, returns (false, 0)
// so the execution pipeline fails over without useless sleeping.
func (t *endpointTPMTracker) Allow(key string, limitTPM int, estimatedTokens int) (bool, time.Duration) {
	if t == nil || limitTPM <= 0 || estimatedTokens <= 0 {
		return true, 0
	}

	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	w, ok := t.windows[key]
	if !ok || now.Sub(w.start) >= time.Minute {
		w = &tpmWindow{start: now}
		t.windows[key] = w
	}

	if w.used+estimatedTokens > limitTPM {
		if w.used == 0 {
			return false, 0
		}
		wait := time.Until(w.start.Add(time.Minute))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		return false, wait
	}

	w.used += estimatedTokens
	return true, 0
}

// Reconcile adjusts the active window from pre-flight estimatedTokens to actualTokens.
func (t *endpointTPMTracker) Reconcile(key string, estimatedTokens int, actualTokens int) {
	if t == nil || estimatedTokens == actualTokens {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	w, ok := t.windows[key]
	if !ok {
		return
	}
	w.used += actualTokens - estimatedTokens
	if w.used < 0 {
		w.used = 0
	}
}

func (s *ModelProxy) getTPMTracker() *endpointTPMTracker {
	s.tpmTrackerOnce.Do(func() {
		if s.tpmTracker == nil {
			s.tpmTracker = newEndpointTPMTracker()
		}
	})
	return s.tpmTracker
}

func tpmKeyFor(ep *endpointStatus, modelOrAlias string) string {
	return fmt.Sprintf("%s/%s/%s", ep.endpoint.Provider(), ep.endpoint.Region(), effectiveRateKey(ep.modelStatus, modelOrAlias))
}

// validateVirtualKeyForModel checks virtual key authorization (active, expiry, model allowlist,
// budget, max tokens, max requests) and maps failures to typed HTTP errors.
func (s *ModelProxy) validateVirtualKeyForModel(ctx context.Context, model string) error {
	key, ok := auth.IdentityFromContext(ctx).VirtualKey()
	if !ok || s.authManager == nil {
		return nil
	}
	if _, err := s.authManager.ValidateKey(ctx, key.Key, model); err != nil {
		if s.logger != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", model)
		}
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "budget") ||
			strings.Contains(lower, "token limit") ||
			strings.Contains(lower, "request limit") {
			return RateLimitError{err}
		}
		return ForbiddenError{err}
	}
	return nil
}

// recordInferenceOutcome records atomic proxy stats, Prometheus monitoring metrics, and
// virtual key usage accounting for a completed inference request.
func (s *ModelProxy) recordInferenceOutcome(
	ctx context.Context,
	endpointPath string,
	method string,
	statusCode int,
	meta executionMeta,
	errMsg string,
) {
	if statusCode < 400 {
		s.recordCompletedStats(meta.TotalTokens, meta.CostUSD)

		if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok && s.authManager != nil {
			if err := s.authManager.UpdateUsage(ctx, key.Key, meta.TotalTokens, meta.CostUSD); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
			}
		}
	}

	if s.monitor != nil {
		userID := ""
		if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
			userID = key.ID
		} else if auth.IdentityFromContext(ctx).IsMaster() {
			userID = "master"
		}

		reqMetrics := &monitoring.RequestMetrics{
			Provider:     meta.Provider,
			Model:        meta.Model,
			Endpoint:     endpointPath,
			Method:       method,
			StatusCode:   statusCode,
			Duration:     meta.TotalLatency,
			InputTokens:  meta.InputTokens,
			OutputTokens: meta.OutputTokens,
			TotalTokens:  meta.TotalTokens,
			Cost:         meta.CostUSD,
			UserID:       userID,
			CacheHit:     meta.Cache == cacheStatusHit,
			Error:        errMsg,
		}
		if err := s.monitor.RecordRequestMetrics(reqMetrics); err != nil && s.logger != nil {
			s.logger.Warnw("Failed to record Prometheus request metrics", "error", err)
		}
		if statusCode >= 400 && errMsg != "" {
			_ = s.monitor.RecordError(errMsg, map[string]string{
				"provider": meta.Provider,
				"model":    meta.Model,
				"endpoint": endpointPath,
			})
		}
	}
}

func (s *ModelProxy) checkEndpointRateLimits(
	ctx context.Context,
	ep *endpointStatus,
	modelOrAlias string,
	estimatedTokens int,
) (accepted bool, wait time.Duration, tpmReserved bool, err error) {
	rateKey := effectiveRateKey(ep.modelStatus, modelOrAlias)

	if s.stateManager != nil {
		ok, rpmWait, allowErr := s.stateManager.Allow(
			ctx,
			ep.endpoint.Provider(),
			ep.endpoint.Region(),
			rateKey,
			requestInterval(ep.modelStatus),
		)
		if allowErr != nil {
			if s.logger != nil {
				s.logger.Warnw("Failed to check rate limit",
					"error", allowErr,
					"provider", ep.endpoint.Provider(),
					"region", ep.endpoint.Region(),
					"model", modelOrAlias,
				)
			}
			return false, 0, false, InternalServerError{fmt.Errorf("rate limit check failed")}
		}
		if !ok {
			return false, rpmWait, false, nil
		}
	}

	if ep.modelStatus != nil && ep.modelStatus.MaxTokensPerMinute > 0 && estimatedTokens > 0 {
		tpmKey := tpmKeyFor(ep, modelOrAlias)
		ok, tpmWait := s.getTPMTracker().Allow(tpmKey, ep.modelStatus.MaxTokensPerMinute, estimatedTokens)
		if !ok {
			return false, tpmWait, false, nil
		}
		return true, 0, true, nil
	}

	return true, 0, false, nil
}

func (s *ModelProxy) recordRouterOutcome(ep *endpointStatus, latency time.Duration, costUSD float64, success bool, errMsg string) {
	if s.router == nil || ep == nil {
		return
	}
	s.router.RecordRequestResult(&routing.EndpointStatus{
		Endpoint:    ep.endpoint,
		Latency:     ep.latency,
		ModelStatus: ep.modelStatus,
	}, latency, costUSD, success, errMsg)
}

type endpointCallResult[T any] struct {
	Value           T
	ResponseID      string
	InputTokens     int64
	OutputTokens    int64
	CachedTokens    int64
	ReasoningTokens int64
	TotalTokens     int64
	CostUSD         float64
}

type modelExecOptions[T any] struct {
	EndpointPath    string
	RawModel        string
	ExtraModels     []string
	ProviderPrefs   *routing.ProviderPreferences
	EstimatedTokens int
	FilterEndpoint  func(ep *endpointStatus) bool
	ChatRequest     *openai.ChatCompletionRequest
	AllowHedge      bool
	Invoke          func(ctx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[T], error)
}

// executeModelOperation is the single unified black-box execution pipeline for all
// non-streaming inference APIs. It handles virtual-key policy checks, inbound TPM
// limits, server-side fallback model chains, intelligent routing, speculative hedging,
// per-endpoint RPM+TPM checks, non-429 endpoint failover, cancelable waits, and telemetry.
func executeModelOperation[T any](
	ctx context.Context,
	s *ModelProxy,
	opts modelExecOptions[T],
) (T, executionMeta, error) {
	var zero T
	reqStart := time.Now()

	s.totalRequests.Add(1)
	s.activeRequests.Add(1)
	defer s.activeRequests.Add(-1)

	execCtx, cancelTimeout := s.withRequestTimeout(ctx)
	defer cancelTimeout()

	models := s.resolveModelChainWithExtra(opts.RawModel, opts.ExtraModels)
	if len(models) == 0 {
		err := BadRequestError{fmt.Errorf("model is required")}
		meta := executionMeta{TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 400, meta, "invalid_model")
		return zero, meta, err
	}

	// Enforce virtual key authorization on the primary requested model first (fail-closed).
	if err := s.validateVirtualKeyForModel(execCtx, models[0]); err != nil {
		ce := classifyError(err)
		meta := executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", ce.status, meta, ce.message)
		return zero, meta, err
	}

	// Enforce inbound per-key/per-IP TPM rate limit when configured.
	if err := s.enforceInboundTokenRateLimit(execCtx, opts.EndpointPath, models[0], int64(opts.EstimatedTokens)); err != nil {
		meta := executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 429, meta, "token_rate_limit_exceeded")
		return zero, meta, err
	}

	var lastErr error
	for modelIdx, candidateModel := range models {
		if execCtx.Err() != nil {
			lastErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			break
		}

		// For server-side fallback models, ensure the caller's virtual key permits that fallback model.
		if modelIdx > 0 {
			if err := s.validateVirtualKeyForModel(execCtx, candidateModel); err != nil {
				continue
			}
		}

		desiredProvider, desiredRegion, modelOrAlias, err := parseModelIdentifier(candidateModel)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Invalid model name", "error", err, "model", candidateModel)
			}
			lastErr = BadRequestError{fmt.Errorf("invalid model name: %s", candidateModel)}
			continue
		}

		var (
			endpoints      []*endpointStatus
			selectedEP     *endpointStatus
			routerSelected bool
		)
		if opts.ProviderPrefs != nil {
			endpoints, err = s.sortedEndpoints(desiredProvider, desiredRegion, modelOrAlias)
			if err == nil && len(endpoints) > 0 {
				endpoints, err = s.applyProviderPreferences(endpoints, *opts.ProviderPrefs)
				if err != nil {
					lastErr = err
					continue
				}
			}
		} else if opts.ChatRequest != nil {
			var allEndpoints []*endpointStatus
			selectedEP, allEndpoints, routerSelected, err = s.intelligentRouteRequest(execCtx, desiredProvider, desiredRegion, modelOrAlias, opts.ChatRequest)
			if err == nil && len(allEndpoints) > 0 {
				endpoints = make([]*endpointStatus, 0, len(allEndpoints))
				endpoints = append(endpoints, selectedEP)
				for _, ep := range allEndpoints {
					if ep != selectedEP {
						endpoints = append(endpoints, ep)
					}
				}
			}
		} else {
			endpoints, err = s.sortedEndpoints(desiredProvider, desiredRegion, modelOrAlias)
		}

		if err != nil || len(endpoints) == 0 {
			if routerSelected && selectedEP != nil && s.router != nil {
				s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
			}
			lastErr = UnavailableError{fmt.Errorf("no available endpoints")}
			continue
		}

		if opts.FilterEndpoint != nil {
			filtered := make([]*endpointStatus, 0, len(endpoints))
			selectedKept := false
			for _, ep := range endpoints {
				if opts.FilterEndpoint(ep) {
					filtered = append(filtered, ep)
					if ep == selectedEP {
						selectedKept = true
					}
				}
			}
			if routerSelected && !selectedKept && selectedEP != nil && s.router != nil {
				s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
				routerSelected = false
			}
			endpoints = filtered
			if len(endpoints) == 0 {
				lastErr = UnavailableError{fmt.Errorf("no available endpoints supporting this operation")}
				continue
			}
		}

		res, meta, execErr := executeAcrossEndpoints(
			execCtx,
			s,
			endpoints,
			selectedEP,
			routerSelected,
			modelOrAlias,
			reqStart,
			opts,
		)
		if execErr == nil {
			s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 200, meta, "")
			return res, meta, nil
		}

		lastErr = execErr
		// Never continue fallback chain after caller context cancellation/timeout.
		if execCtx.Err() != nil {
			break
		}
	}

	if lastErr == nil {
		lastErr = UnavailableError{fmt.Errorf("no available endpoints")}
	}
	ce := classifyError(lastErr)
	meta := executionMeta{
		Model:        models[0],
		TotalLatency: time.Since(reqStart),
		Cache:        cacheStatusBypass,
	}
	s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", ce.status, meta, ce.message)
	return zero, meta, lastErr
}

func executeAcrossEndpoints[T any](
	ctx context.Context,
	s *ModelProxy,
	endpoints []*endpointStatus,
	selectedEP *endpointStatus,
	routerSelected bool,
	modelOrAlias string,
	reqStart time.Time,
	opts modelExecOptions[T],
) (T, executionMeta, error) {
	var zero T
	var routerRecorded atomic.Bool
	defer func() {
		if routerSelected && !routerRecorded.Load() && selectedEP != nil && s.router != nil {
			s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
		}
	}()

	// Attempt speculative multi-region hedging across the top 2 ready endpoints when enabled.
	remainingEndpoints := endpoints
	if opts.AllowHedge && s.hedgeExecutor != nil && s.hedgeExecutor.Policy().Enabled && len(endpoints) >= 2 {
		ready := make([]*endpointStatus, 0, 2)
		readyReserved := make([]bool, 0, 2)
		rest := make([]*endpointStatus, 0, len(endpoints))

		for _, ep := range endpoints {
			if len(ready) < 2 {
				if s.circuitBreakers != nil && s.circuitBreakers.State(ep.endpoint.Provider(), ep.endpoint.Region()) != routing.BreakerClosed {
					rest = append(rest, ep)
					continue
				}
				ok, _, reserved, rlErr := s.checkEndpointRateLimits(ctx, ep, modelOrAlias, opts.EstimatedTokens)
				if rlErr == nil && ok {
					ready = append(ready, ep)
					readyReserved = append(readyReserved, reserved)
					continue
				}
			}
			rest = append(rest, ep)
		}

		if len(ready) == 2 {
			val, meta, hedgeErr := executeHedgedPair(ctx, s, ready, readyReserved, selectedEP, &routerRecorded, modelOrAlias, reqStart, opts)
			if hedgeErr == nil {
				return val, meta, nil
			}
			if ctx.Err() != nil {
				return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
			}
			if len(rest) == 0 {
				return zero, executionMeta{}, hedgeErr
			}
			remainingEndpoints = rest
		} else {
			// Refund any single reserved endpoint so the sequential loop handles it uniformly.
			for i, ep := range ready {
				if readyReserved[i] {
					s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
				}
			}
		}
	}

	var lastErr error
	opName := operationNameFromEndpointPath(opts.EndpointPath)
	for waitAttempt := 0; waitAttempt <= maxLocalRateLimitWaits; waitAttempt++ {
		var (
			bestEndpoint    *endpointStatus
			shortestWaiting time.Duration
		)

		for _, ep := range remainingEndpoints {
			if ctx.Err() != nil {
				return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			if s.circuitBreakers != nil && !s.circuitBreakers.Allow(ep.endpoint.Provider(), ep.endpoint.Region()) {
				if s.logger != nil {
					s.logger.Infow("Endpoint skipped by circuit breaker",
						"provider", ep.endpoint.Provider(),
						"region", ep.endpoint.Region(),
						"model", ep.modelStatus.Name,
					)
				}
				continue
			}

			accepted, waiting, tpmReserved, rlErr := s.checkEndpointRateLimits(ctx, ep, modelOrAlias, opts.EstimatedTokens)
			if rlErr != nil {
				return zero, executionMeta{}, rlErr
			}
			if !accepted {
				if waiting > 0 && (bestEndpoint == nil || waiting < shortestWaiting) {
					bestEndpoint = ep
					shortestWaiting = waiting
				}
				if s.logger != nil {
					s.logger.Infow("Endpoint rate limited locally",
						"provider", ep.endpoint.Provider(),
						"region", ep.endpoint.Region(),
						"model", ep.modelStatus.Name,
						"waiting", waiting,
					)
				}
				continue
			}

			callStart := time.Now()
			spanCtx, span := monitoring.StartGenAISpan(ctx, opName, ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name)
			callRes, callErr := opts.Invoke(spanCtx, ep, ep.modelStatus.Name)
			monitoring.RecordGenAISpanResult(
				span,
				clampInt32(callRes.InputTokens),
				clampInt32(callRes.OutputTokens),
				clampInt32(callRes.CachedTokens),
				callRes.CostUSD,
				callErr,
			)
			span.End()
			upstreamLatency := time.Since(callStart)

			if ep == selectedEP {
				routerRecorded.Store(true)
			}

			if callErr != nil {
				if tpmReserved {
					s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
				}
				estCost := cost.CalculateChatCost(ep.modelStatus.Name, openai.Usage{PromptTokens: clampInt32(int64(opts.EstimatedTokens))})
				s.recordRouterOutcome(ep, upstreamLatency, estCost, false, callErr.Error())

				if s.circuitBreakers != nil && isCircuitBreakerFailure(callErr) {
					s.circuitBreakers.RecordFailure(ep.endpoint.Provider(), ep.endpoint.Region())
				}

				if ctx.Err() != nil {
					return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
				}

				if isRateLimitError(callErr) {
					s.disableRateLimitedEndpoint(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias))
					lastErr = RateLimitError{fmt.Errorf("upstream rate limit exceeded")}
					continue
				}

				// Non-429 upstream error (5xx, timeout, connection error): fail over to next healthy endpoint.
				if s.logger != nil {
					s.logger.Warnw("Upstream endpoint failed, failing over",
						"provider", ep.endpoint.Provider(),
						"region", ep.endpoint.Region(),
						"model", ep.modelStatus.Name,
						"error", callErr,
					)
				}
				lastErr = InternalServerError{fmt.Errorf("upstream inference failed")}
				continue
			}

			if tpmReserved {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, int(callRes.TotalTokens))
			}

			if s.circuitBreakers != nil {
				s.circuitBreakers.RecordSuccess(ep.endpoint.Provider(), ep.endpoint.Region())
			}
			s.recordRouterOutcome(ep, upstreamLatency, callRes.CostUSD, true, "")

			meta := executionMeta{
				Provider:        ep.endpoint.Provider(),
				Region:          ep.endpoint.Region(),
				Model:           ep.modelStatus.Name,
				ResponseID:      callRes.ResponseID,
				TotalLatency:    time.Since(reqStart),
				UpstreamLatency: upstreamLatency,
				CostUSD:         callRes.CostUSD,
				Cache:           cacheStatusBypass,
				Hedged:          false,
				InputTokens:     callRes.InputTokens,
				OutputTokens:    callRes.OutputTokens,
				CachedTokens:    callRes.CachedTokens,
				ReasoningTokens: callRes.ReasoningTokens,
				TotalTokens:     callRes.TotalTokens,
			}
			return callRes.Value, meta, nil
		}

		// If at least one endpoint only needs a short local RPM/TPM spacing wait, sleep cancelably and retry.
		if bestEndpoint != nil && shortestWaiting > 0 && waitAttempt < maxLocalRateLimitWaits {
			waitDur := shortestWaiting
			if waitDur > maxLocalRateLimitWait {
				waitDur = maxLocalRateLimitWait
			}
			if err := sleepWithContext(ctx, waitDur); err != nil {
				return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
			}
			continue
		}

		break
	}

	if lastErr != nil {
		return zero, executionMeta{}, lastErr
	}
	return zero, executionMeta{}, UnavailableError{fmt.Errorf("no available endpoints")}
}

func executeHedgedPair[T any](
	ctx context.Context,
	s *ModelProxy,
	pair []*endpointStatus,
	reserved []bool,
	selectedEP *endpointStatus,
	routerRecorded *atomic.Bool,
	modelOrAlias string,
	reqStart time.Time,
	opts modelExecOptions[T],
) (T, executionMeta, error) {
	var zero T
	policy := s.hedgeExecutor.Policy()
	var delayOverride time.Duration
	if policy.Adaptive && s.router != nil {
		delayOverride = s.router.AdaptiveHedgeDelay(pair[0].endpoint.Provider(), pair[0].endpoint.Region(), policy.Delay)
	}

	type attemptInfo struct {
		mu       sync.Mutex
		launched bool
		latency  time.Duration
		err      error
	}
	infos := [2]attemptInfo{}

	opName := operationNameFromEndpointPath(opts.EndpointPath)
	candidates := make([]routing.HedgeCandidate[endpointCallResult[T]], 2)
	for i := 0; i < 2; i++ {
		ep := pair[i]
		idx := i
		candidates[idx] = routing.HedgeCandidate[endpointCallResult[T]]{
			Name: fmt.Sprintf("%s/%s", ep.endpoint.Provider(), ep.endpoint.Region()),
			Call: func(attemptCtx context.Context) (endpointCallResult[T], error) {
				start := time.Now()
				infos[idx].mu.Lock()
				infos[idx].launched = true
				infos[idx].mu.Unlock()

				spanCtx, span := monitoring.StartGenAISpan(attemptCtx, opName, ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name)
				res, err := opts.Invoke(spanCtx, ep, ep.modelStatus.Name)
				monitoring.RecordGenAISpanResult(
					span,
					clampInt32(res.InputTokens),
					clampInt32(res.OutputTokens),
					clampInt32(res.CachedTokens),
					res.CostUSD,
					err,
				)
				span.End()
				dur := time.Since(start)

				infos[idx].mu.Lock()
				infos[idx].latency = dur
				infos[idx].err = err
				infos[idx].mu.Unlock()

				return res, err
			},
		}
	}

	hedgeRes, hedgeErr := routing.ExecuteHedge(ctx, s.hedgeExecutor, delayOverride, candidates)

	if hedgeErr != nil {
		// Refund TPM reservations and record router/circuit-breaker/rate-limit feedback for launched candidates.
		var rateLimited bool
		for i := 0; i < 2; i++ {
			ep := pair[i]
			if reserved[i] {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
			}
			infos[i].mu.Lock()
			launched := infos[i].launched
			dur := infos[i].latency
			cErr := infos[i].err
			infos[i].mu.Unlock()

			if launched && cErr != nil {
				if ep == selectedEP {
					routerRecorded.Store(true)
				}
				s.recordRouterOutcome(ep, dur, 0, false, cErr.Error())
				if s.circuitBreakers != nil && isCircuitBreakerFailure(cErr) {
					s.circuitBreakers.RecordFailure(ep.endpoint.Provider(), ep.endpoint.Region())
				}
				if isRateLimitError(cErr) {
					rateLimited = true
					s.disableRateLimitedEndpoint(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias))
				}
			}
		}
		if ctx.Err() != nil {
			return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
		}
		if rateLimited {
			return zero, executionMeta{}, RateLimitError{fmt.Errorf("upstream rate limit exceeded")}
		}
		return zero, executionMeta{}, InternalServerError{fmt.Errorf("hedged upstream inference failed")}
	}

	winnerIdx := hedgeRes.WinnerIndex
	loserIdx := 1 - winnerIdx
	winnerEP := pair[winnerIdx]
	loserEP := pair[loserIdx]

	// Reconcile winner TPM with actual tokens and refund loser's reservation.
	if reserved[winnerIdx] {
		s.getTPMTracker().Reconcile(tpmKeyFor(winnerEP, modelOrAlias), opts.EstimatedTokens, int(hedgeRes.Value.TotalTokens))
	}
	if reserved[loserIdx] {
		s.getTPMTracker().Reconcile(tpmKeyFor(loserEP, modelOrAlias), opts.EstimatedTokens, 0)
	}

	if winnerEP == selectedEP {
		routerRecorded.Store(true)
	}
	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(winnerEP.endpoint.Provider(), winnerEP.endpoint.Region())
	}
	s.recordRouterOutcome(winnerEP, hedgeRes.Latency, hedgeRes.Value.CostUSD, true, "")

	// If loser failed with a real upstream error (not cancellation from hedge win), record it.
	infos[loserIdx].mu.Lock()
	loserLaunched := infos[loserIdx].launched
	loserDur := infos[loserIdx].latency
	loserErr := infos[loserIdx].err
	infos[loserIdx].mu.Unlock()
	if loserLaunched && loserErr != nil && !errors.Is(loserErr, context.Canceled) {
		if loserEP == selectedEP {
			routerRecorded.Store(true)
		}
		s.recordRouterOutcome(loserEP, loserDur, 0, false, loserErr.Error())
		if s.circuitBreakers != nil && isCircuitBreakerFailure(loserErr) {
			s.circuitBreakers.RecordFailure(loserEP.endpoint.Provider(), loserEP.endpoint.Region())
		}
		if isRateLimitError(loserErr) {
			s.disableRateLimitedEndpoint(ctx, loserEP, effectiveRateKey(loserEP.modelStatus, modelOrAlias))
		}
	}

	meta := executionMeta{
		Provider:        winnerEP.endpoint.Provider(),
		Region:          winnerEP.endpoint.Region(),
		Model:           winnerEP.modelStatus.Name,
		ResponseID:      hedgeRes.Value.ResponseID,
		TotalLatency:    time.Since(reqStart),
		UpstreamLatency: hedgeRes.Latency,
		CostUSD:         hedgeRes.Value.CostUSD,
		Cache:           cacheStatusBypass,
		Hedged:          hedgeRes.Hedged,
		InputTokens:     hedgeRes.Value.InputTokens,
		OutputTokens:    hedgeRes.Value.OutputTokens,
		CachedTokens:    hedgeRes.Value.CachedTokens,
		ReasoningTokens: hedgeRes.Value.ReasoningTokens,
		TotalTokens:     hedgeRes.Value.TotalTokens,
	}
	return hedgeRes.Value.Value, meta, nil
}
