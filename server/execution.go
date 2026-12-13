package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/tenancy"
)

const (
	maxLocalRateLimitWaits            = 2
	maxLocalRateLimitWait             = 3 * time.Second
	maxLocalRateLimitWaitWithFallback = 2 * time.Second
	usageSettleTimeout                = 3 * time.Second
)

func isFallbackServed(requestedModel, actualModel string, usedFallbackModel bool) bool {
	if !usedFallbackModel || requestedModel == "" || actualModel == "" {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(requestedModel), strings.TrimSpace(actualModel))
}

func boundedLocalRateLimitWait(shortestWaiting time.Duration, hasFallbackModels bool, endpointCount int) (time.Duration, bool) {
	if hasFallbackModels && shortestWaiting > maxLocalRateLimitWaitWithFallback {
		// Fail over immediately to fallback models instead of blocking behind a saturated primary.
		return 0, false
	}
	waitCap := maxLocalRateLimitWait
	if (hasFallbackModels || endpointCount > 1) && maxLocalRateLimitWaitWithFallback < waitCap {
		waitCap = maxLocalRateLimitWaitWithFallback
	}
	waitDur := shortestWaiting
	if waitDur > waitCap {
		waitDur = waitCap
	}
	return waitDur, true
}

var errHedgeAttemptSkipped = errors.New("hedge attempt skipped by local admission")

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
	mu    sync.Mutex
	start time.Time
	used  int
}

// endpointTPMTracker enforces per-endpoint 1-minute MaxTokensPerMinute budgets
// using pre-flight estimates and post-flight reconciliation with actual usage.
// Uses per-endpoint locks inside sync.Map to avoid global lock contention across regions.
type endpointTPMTracker struct {
	windows sync.Map // map[string]*tpmWindow
}

func newEndpointTPMTracker() *endpointTPMTracker {
	return &endpointTPMTracker{}
}

func (t *endpointTPMTracker) loadWindow(key string) (*tpmWindow, bool) {
	if raw, ok := t.windows.Load(key); ok {
		if w, valid := raw.(*tpmWindow); valid {
			return w, true
		}
	}
	return nil, false
}

func (t *endpointTPMTracker) getOrCreateWindow(key string, now time.Time) *tpmWindow {
	if w, ok := t.loadWindow(key); ok {
		return w
	}
	created := &tpmWindow{start: now}
	actual, _ := t.windows.LoadOrStore(key, created)
	w, _ := actual.(*tpmWindow)
	return w
}

// CanAllow checks whether estimatedTokens would currently fit within limitTPM
// for key without mutating any counters or window state.
func (t *endpointTPMTracker) CanAllow(key string, limitTPM int, estimatedTokens int) bool {
	if t == nil || limitTPM <= 0 || estimatedTokens <= 0 {
		return true
	}

	w, ok := t.loadWindow(key)
	if !ok {
		return estimatedTokens <= limitTPM
	}
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if now.Sub(w.start) >= time.Minute {
		return estimatedTokens <= limitTPM
	}
	return w.used+estimatedTokens <= limitTPM
}

// Allow checks and reserves estimatedTokens against limitTPM for key.
// If a single request alone exceeds limitTPM on an empty window, returns (false, 0)
// so the execution pipeline fails over without useless sleeping.
func (t *endpointTPMTracker) Allow(key string, limitTPM int, estimatedTokens int) (bool, time.Duration) {
	if t == nil || limitTPM <= 0 || estimatedTokens <= 0 {
		return true, 0
	}

	now := time.Now()
	w := t.getOrCreateWindow(key, now)
	w.mu.Lock()
	defer w.mu.Unlock()

	if now.Sub(w.start) >= time.Minute {
		w.start = now
		w.used = 0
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

	w, ok := t.loadWindow(key)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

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
	if ep.tpmKey != "" && (ep.modelStatus != nil && (ep.modelStatus.RateKey != "" || ep.modelStatus.Name != "")) {
		return ep.tpmKey
	}
	return ep.endpoint.Provider() + "/" + ep.endpoint.Region() + "/" + effectiveRateKey(ep.modelStatus, modelOrAlias)
}

func mapVirtualKeyError(err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "budget") ||
		strings.Contains(lower, "token limit") ||
		strings.Contains(lower, "request limit") {
		return RateLimitError{err}
	}
	return ForbiddenError{err}
}

func mapTenantAdmissionError(err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "max_tokens_per_request") {
		return RateLimitError{err}
	}
	return ForbiddenError{err}
}

func sanitizeUpstreamHTTPStatusError(httpErr *provider.HTTPStatusError) *provider.HTTPStatusError {
	if httpErr == nil {
		return nil
	}
	return &provider.HTTPStatusError{
		StatusCode: httpErr.StatusCode,
		Code:       sanitizePublicErrorMessage(httpErr.Code, ""),
		Type:       sanitizePublicErrorMessage(httpErr.Type, ""),
		Message:    sanitizePublicErrorMessage(httpErr.Message, ""),
		RetryAfter: httpErr.RetryAfter,
	}
}

func mapUpstreamClientError(httpErr *provider.HTTPStatusError) error {
	if httpErr == nil {
		return BadRequestError{fmt.Errorf("invalid upstream request")}
	}
	sanitized := sanitizeUpstreamHTTPStatusError(httpErr)
	switch httpErr.StatusCode {
	case http.StatusForbidden:
		return ForbiddenError{sanitized}
	case http.StatusNotFound:
		return NotFoundError{sanitized}
	default:
		return BadRequestError{sanitized}
	}
}

func mapUpstreamRateLimitError(callErr error) error {
	var httpErr *provider.HTTPStatusError
	if errors.As(callErr, &httpErr) && httpErr != nil && httpErr.StatusCode >= http.StatusBadRequest {
		return RateLimitError{sanitizeUpstreamHTTPStatusError(httpErr)}
	}
	return RateLimitError{fmt.Errorf("upstream rate limit exceeded")}
}

func mapUpstreamStatusError(callErr error, fallback error) error {
	var httpErr *provider.HTTPStatusError
	if errors.As(callErr, &httpErr) && httpErr != nil {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return RateLimitError{sanitizeUpstreamHTTPStatusError(httpErr)}
		}
		if httpErr.IsClientError() {
			return mapUpstreamClientError(httpErr)
		}
		if httpErr.StatusCode == http.StatusRequestTimeout || httpErr.StatusCode == http.StatusGatewayTimeout {
			return RequestTimeoutError{sanitizeUpstreamHTTPStatusError(httpErr)}
		}
		if httpErr.StatusCode == 529 {
			return UnavailableError{sanitizeUpstreamHTTPStatusError(httpErr)}
		}
	}
	return fallback
}

// resolveTenantID resolves the verified tenant identifier bound to ctx:
//  1. Explicit tenancy.TenantContext attached to ctx,
//  2. Virtual key Metadata["tenant_id"],
//  3. Virtual key Metadata["user_id"] or key ID when matching a managed tenant.
func (s *ModelProxy) resolveTenantID(ctx context.Context) string {
	if tc, ok := tenancy.GetTenantFromContext(ctx); ok && tc != nil && tc.Tenant != nil {
		if tid := strings.TrimSpace(tc.Tenant.ID); tid != "" {
			return tid
		}
	}
	vk, ok := auth.IdentityFromContext(ctx).VirtualKeyReadOnly()
	if !ok || vk == nil {
		return ""
	}
	if vk.Metadata != nil {
		if tid := strings.TrimSpace(vk.Metadata["tenant_id"]); tid != "" {
			return tid
		}
	}
	tm := s.getTenantManager()
	if tm == nil {
		return ""
	}
	if vk.Metadata != nil {
		if uid := strings.TrimSpace(vk.Metadata["user_id"]); uid != "" {
			if _, err := tm.GetTenant(ctx, uid); err == nil {
				return uid
			}
		}
	}
	if vk.ID != "" {
		if _, err := tm.GetTenant(ctx, vk.ID); err == nil {
			return vk.ID
		}
	}
	return ""
}

func (s *ModelProxy) estimateOperationCost(endpointPath, model string, estTokens int) float64 {
	if estTokens <= 0 || strings.TrimSpace(model) == "" {
		return 0
	}
	provHint, regHint, bareModel, err := s.resolveModelIdentifier(model)
	if err != nil {
		bareModel = model
	}
	if strings.HasPrefix(endpointPath, "/v1/embeddings") {
		toks := clampInt32(int64(estTokens))
		return cost.CalculateEmbeddingCostForProvider(provHint, bareModel, openai.EmbeddingUsage{
			PromptTokens: toks,
			TotalTokens:  toks,
		})
	}
	return cost.CalculateChatCostForProviderRegion(provHint, regHint, bareModel, openai.Usage{
		PromptTokens: clampInt32(int64(estTokens)),
	})
}

// validateVirtualKeyForModel checks virtual key authorization (active, expiry, model allowlist,
// budget, max tokens, max requests) and maps failures to typed HTTP errors.
func (s *ModelProxy) validateVirtualKeyForModel(ctx context.Context, model string) error {
	key, ok := auth.IdentityFromContext(ctx).VirtualKeyReadOnly()
	if !ok || key == nil || key.Key == "" || s.authManager == nil {
		return nil
	}
	if _, err := s.authManager.ValidateKey(ctx, key.Key, model); err != nil {
		if s.logger != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", model)
		}
		return mapVirtualKeyError(err)
	}
	return nil
}

// admitTenantRequest enforces tenant active status, expiry, model allowlist, and
// hourly/daily/monthly request, token, and cost quotas when multi-tenancy is active.
func (s *ModelProxy) admitTenantRequest(ctx context.Context, model string, estTokens int64, estCost float64) error {
	tm := s.getTenantManager()
	if tm == nil {
		return nil
	}
	tenantID := s.resolveTenantID(ctx)
	if tenantID == "" {
		return nil
	}
	if err := tm.AdmitRequest(ctx, tenantID, model, estTokens, estCost); err != nil {
		if s.logger != nil {
			s.logger.Warnw("Tenant admission rejected", "error", err, "tenant_id", tenantID, "model", model)
		}
		return mapTenantAdmissionError(err)
	}
	return nil
}

// inferenceQuotaLease manages atomic virtual-key quota reservation/settlement and
// tenant usage accounting for a single inference request (sync or streaming).
// Returned by value so callers keep it on the stack with zero heap allocations.
// Either Settle or Release executes at most once using a bounded background
// context so canceled client requests never drop usage settlement.
type inferenceQuotaLease struct {
	proxy       *ModelProxy
	vk          *auth.VirtualKey
	tenantID    string
	reserver    auth.QuotaReserver
	reservation auth.QuotaReservation
	reserved    bool
	settled     bool
}

func (s *ModelProxy) admitAndReserveInference(
	ctx context.Context,
	endpointPath string,
	model string,
	estTokens int64,
) (inferenceQuotaLease, error) {
	if estTokens < 0 {
		estTokens = 0
	}
	tenantID := s.resolveTenantID(ctx)
	vk, hasVK := auth.IdentityFromContext(ctx).VirtualKeyReadOnly()
	if !hasVK || vk == nil || vk.Key == "" || s.authManager == nil {
		vk = nil
	}

	// Only compute pre-flight cost estimate when a virtual-key budget cap or
	// tenant admission check actually consumes it; actual post-call cost is
	// always computed and settled accurately in Settle().
	var estCost float64
	if tenantID != "" || (vk != nil && vk.Budget != nil && *vk.Budget > 0) {
		estCost = s.estimateOperationCost(endpointPath, model, int(estTokens))
	}

	lease := inferenceQuotaLease{
		proxy:    s,
		tenantID: tenantID,
		vk:       vk,
	}

	if vk != nil {
		if qr, ok := s.authManager.(auth.QuotaReserver); ok && qr != nil {
			_, res, err := qr.ReserveUsage(ctx, vk.Key, model, estTokens, estCost)
			if err != nil {
				if s.logger != nil {
					s.logger.Warnw("Virtual key quota reservation rejected", "error", err, "key_id", vk.ID, "model", model)
				}
				return inferenceQuotaLease{}, mapVirtualKeyError(err)
			}
			lease.reserver = qr
			lease.reservation = res
			lease.reserved = true
		} else {
			if err := s.validateVirtualKeyForModel(ctx, model); err != nil {
				return inferenceQuotaLease{}, err
			}
		}
	}

	if lease.tenantID != "" {
		if tm := s.getTenantManager(); tm != nil {
			if err := tm.AdmitRequest(ctx, lease.tenantID, model, estTokens, estCost); err != nil {
				lease.Release()
				if s.logger != nil {
					s.logger.Warnw("Tenant admission rejected", "error", err, "tenant_id", lease.tenantID, "model", model)
				}
				return inferenceQuotaLease{}, mapTenantAdmissionError(err)
			}
		}
	}

	return lease, nil
}

func (l *inferenceQuotaLease) Settle(model string, actualTokens int64, actualCost float64) {
	if l == nil || l.settled {
		return
	}
	l.settled = true
	hasAuthWork := (l.reserved && l.reserver != nil) || (l.vk != nil && l.vk.Key != "" && l.proxy != nil && l.proxy.authManager != nil)
	var tm *tenancy.TenantManager
	if l.tenantID != "" && l.proxy != nil {
		tm = l.proxy.getTenantManager()
	}
	if !hasAuthWork && tm == nil {
		return
	}

	// Skip context.WithTimeout/timer allocation for purely in-memory settlement.
	settleCtx := context.Background()
	var cancel context.CancelFunc
	_, isMemAuth := l.proxy.authManager.(*auth.MemoryManager)
	if !isMemAuth || tm != nil {
		settleCtx, cancel = context.WithTimeout(settleCtx, usageSettleTimeout)
		defer cancel()
	}

	if l.reserved && l.reserver != nil {
		if err := l.reserver.SettleUsage(settleCtx, l.reservation, actualTokens, actualCost); err != nil && l.proxy != nil && l.proxy.logger != nil {
			l.proxy.logger.Warnw("Failed to settle virtual key quota reservation", "error", err, "key_id", l.reservation.KeyID)
		}
	} else if l.vk != nil && l.vk.Key != "" && l.proxy != nil && l.proxy.authManager != nil {
		if err := l.proxy.authManager.UpdateUsage(settleCtx, l.vk.Key, actualTokens, actualCost); err != nil && l.proxy.logger != nil {
			l.proxy.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", l.vk.ID)
		}
	}

	if tm != nil {
		if err := tm.RecordInferenceUsage(settleCtx, l.tenantID, model, actualTokens, actualCost); err != nil && l.proxy != nil && l.proxy.logger != nil {
			l.proxy.logger.Warnw("Failed to record tenant inference usage", "error", err, "tenant_id", l.tenantID, "model", model)
		}
	}
}

func (l *inferenceQuotaLease) Release() {
	if l == nil || l.settled {
		return
	}
	l.settled = true
	if l.reserved && l.reserver != nil {
		releaseCtx := context.Background()
		var cancel context.CancelFunc
		if l.proxy == nil {
			releaseCtx, cancel = context.WithTimeout(releaseCtx, usageSettleTimeout)
			defer cancel()
		} else if _, isMemAuth := l.proxy.authManager.(*auth.MemoryManager); !isMemAuth {
			releaseCtx, cancel = context.WithTimeout(releaseCtx, usageSettleTimeout)
			defer cancel()
		}
		l.reserver.ReleaseReservation(releaseCtx, l.reservation)
	}
}

// recordInferenceOutcome records atomic proxy stats and Prometheus monitoring metrics
// for an inference request. Virtual-key and tenant quota settlement is handled atomically
// by inferenceQuotaLease so usage is never double-counted or dropped.
func (s *ModelProxy) recordInferenceOutcome(
	ctx context.Context,
	endpointPath string,
	method string,
	statusCode int,
	meta executionMeta,
	errMsg string,
) {
	if statusCode < 400 || meta.TotalTokens > 0 || meta.CostUSD > 0 {
		s.recordCompletedStats(meta.TotalTokens, meta.CostUSD)
	}
	s.recordActivityOutcome(ctx, endpointPath, statusCode, meta, errMsg)

	if s.monitor != nil {
		userID := ""
		if key, ok := auth.IdentityFromContext(ctx).VirtualKeyReadOnly(); ok {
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

	if statusCode < 400 {
		if cb := s.getUsageCallback(); cb != nil && cb.Enabled() {
			reqModel := meta.RequestedModel
			if reqModel == "" {
				reqModel = requestedModelFromContext(ctx)
			}
			streamFlag := meta.Stream || meta.Streamed
			cb.Report(billing.UsageEvent{
				RawMetadata:    billingMetadataFromContext(ctx),
				Cost:           meta.CostUSD,
				Model:          meta.Model,
				RequestedModel: reqModel,
				Provider:       meta.Provider,
				InputTokens:    meta.InputTokens,
				OutputTokens:   meta.OutputTokens,
				CachedTokens:   meta.CachedTokens,
				Stream:         &streamFlag,
				RequestID:      RequestIDFromContext(ctx),
			})
		}
		if meta.Provider != "" && meta.Provider != "cache" {
			if am := s.getAlertMonitor(); am != nil && am.Enabled() {
				lat := meta.UpstreamLatency
				if lat <= 0 {
					lat = meta.TotalLatency
				}
				am.ObserveUpstreamSuccess(ctx, meta.Provider, meta.Model, endpointPath, lat)
			}
		}
	}
}

func upstreamErrorStatusCode(err error) int {
	if err == nil {
		return http.StatusBadGateway
	}
	var httpErr *provider.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode > 0 {
		return httpErr.StatusCode
	}
	if isRateLimitError(err) {
		return http.StatusTooManyRequests
	}
	return http.StatusBadGateway
}

func (s *ModelProxy) observeUpstreamFailure(ctx context.Context, prov, modelName, endpointPath string, callErr error) {
	if s == nil || callErr == nil || errors.Is(callErr, context.Canceled) {
		return
	}
	am := s.getAlertMonitor()
	if am == nil || !am.Enabled() {
		return
	}
	am.ObserveUpstreamFailure(ctx, prov, modelName, endpointPath, upstreamErrorStatusCode(callErr), callErr.Error(), s.alertCallerID(ctx))
}

// canAllowEndpointRateLimits performs a non-mutating readiness check for hedging
// candidate selection without consuming RPM or TPM quota.
func (s *ModelProxy) canAllowEndpointRateLimits(
	ctx context.Context,
	ep *endpointStatus,
	modelOrAlias string,
	estimatedTokens int,
) (bool, error) {
	rateKey := effectiveRateKey(ep.modelStatus, modelOrAlias)
	if peeker, ok := s.stateManager.(state.RateLimitPeeker); ok && peeker != nil {
		ready, err := peeker.CanAllow(
			ctx,
			ep.endpoint.Provider(),
			ep.endpoint.Region(),
			rateKey,
			requestInterval(ep.modelStatus),
		)
		if err != nil || !ready {
			return false, err
		}
	}
	if ep.modelStatus != nil && ep.modelStatus.MaxTokensPerMinute > 0 && estimatedTokens > 0 {
		if !s.getTPMTracker().CanAllow(tpmKeyFor(ep, modelOrAlias), ep.modelStatus.MaxTokensPerMinute, estimatedTokens) {
			return false, nil
		}
	}
	return true, nil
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
	s.router.RecordRequestResult(ep.asRoutingEndpoint(), latency, costUSD, success, errMsg)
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
	FilterRejectErr error
	ChatRequest     *openai.ChatCompletionRequest
	AllowHedge      bool
	Invoke          func(ctx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[T], error)
}

func (s *ModelProxy) applyPreCallFallbackSelection(
	models []string,
	estInputTokens int,
	residency *routing.ResidencyGroup,
) []string {
	if s == nil || len(models) == 0 || estInputTokens <= 0 {
		return models
	}
	if residency != nil && !residency.AllowFallbacks {
		return models
	}
	fp := s.getFallbackPolicy()
	if fp == nil || !fp.EnablePreCallChecks {
		return models
	}
	candidates := fp.SelectPreCallCandidates(models[0], estInputTokens)
	if len(candidates) == 0 {
		return models
	}
	seen := make(map[string]struct{}, len(candidates)+len(models))
	out := make([]string, 0, len(candidates)+len(models))
	for _, m := range candidates {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	for _, m := range models {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return models
	}
	return out
}

func (s *ModelProxy) resolveErrorClassFallbacks(
	failedModel string,
	err error,
	seen map[string]struct{},
	residency *routing.ResidencyGroup,
) []string {
	if s == nil || err == nil {
		return nil
	}
	if residency != nil && !residency.AllowFallbacks {
		return nil
	}
	fp := s.getFallbackPolicy()
	if fp == nil {
		return nil
	}
	errClass := s.getErrorClassifier().Classify(err)
	if errClass == routing.ErrorClassRequestScoped {
		return nil
	}
	candidates := fp.ResolveFallbacks(failedModel, errClass)
	if len(candidates) == 0 {
		return nil
	}
	var added []string
	for _, c := range candidates {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		added = append(added, trimmed)
	}
	return added
}

func (s *ModelProxy) isEndpointCooldownAvailable(ctx context.Context, prov, reg, model string) bool {
	ct := s.CooldownTracker()
	if ct == nil {
		return true
	}
	avail, _ := ct.IsAvailable(ctx, prov, reg, model, reg)
	return avail
}

func (s *ModelProxy) recordEndpointFailureHealth(
	ctx context.Context,
	prov, reg, model string,
	callErr error,
	breakerAcquired bool,
) routing.ErrorClass {
	errClass := s.getErrorClassifier().Classify(callErr)
	if !routing.ShouldTripHealth(errClass) {
		// Request-scoped errors (400 invalid params, context window overflow, content policy)
		// MUST NEVER trip endpoint circuit breakers or model/account cooldowns.
		if breakerAcquired && s.circuitBreakers != nil {
			s.circuitBreakers.ReleaseProbe(prov, reg)
		}
		return errClass
	}

	if breakerAcquired && s.circuitBreakers != nil {
		if isCircuitBreakerFailure(callErr) {
			s.circuitBreakers.RecordFailure(prov, reg)
		} else {
			s.circuitBreakers.ReleaseProbe(prov, reg)
		}
	}

	if ct := s.CooldownTracker(); ct != nil {
		retryAfter, _ := classifyRateLimitError(callErr)
		switch errClass {
		case routing.ErrorClassRateLimit, routing.ErrorClassOverload:
			ct.RecordModelFailure(ctx, prov, reg, model, retryAfter, string(errClass))
		case routing.ErrorClassAuth, routing.ErrorClassQuota:
			ct.RecordAccountFailure(ctx, prov, reg, reg, retryAfter, string(errClass))
		}
	}
	return errClass
}

func (s *ModelProxy) recordEndpointSuccessHealth(ctx context.Context, prov, reg, model string) {
	if ct := s.CooldownTracker(); ct != nil {
		ct.RecordSuccess(ctx, prov, reg, model)
		ct.RecordAccountSuccess(ctx, prov, reg, reg)
	}
}

// executeModelOperation is the single unified black-box execution pipeline for all
// non-streaming inference APIs. It handles atomic virtual-key quota reservation,
// tenant admission/settlement, inbound TPM limits, server-side fallback model chains,
// intelligent routing, non-mutating hedging selection, per-endpoint RPM+TPM checks,
// HalfOpen circuit breaker probe management, typed rate-limit & client-error handling,
// cancelable waits, and telemetry.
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

	var residencyGroup *routing.ResidencyGroup
	var modelChainBuf [4]string
	var models []string
	if grp, ok := s.resolveResidencyGroup(strings.TrimSpace(opts.RawModel)); ok && grp != nil {
		residencyGroup = grp
		if !grp.AllowFallbacks {
			// Strict data-residency compliance: never expand cross-model or caller-supplied fallbacks.
			models = append(modelChainBuf[:0], grp.Model)
		} else {
			models = s.resolveModelChainWithExtraBuf(modelChainBuf[:0], grp.Model, opts.ExtraModels)
		}
	} else {
		models = s.resolveModelChainWithExtraBuf(modelChainBuf[:0], opts.RawModel, opts.ExtraModels)
	}
	if len(models) == 0 {
		err := BadRequestError{fmt.Errorf("model is required")}
		meta := executionMeta{TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 400, meta, "invalid_model")
		return zero, meta, err
	}

	origPrimaryModel := models[0]
	models = s.applyPreCallFallbackSelection(models, opts.EstimatedTokens, residencyGroup)
	reqModel := requestedModelFromContext(execCtx)
	if reqModel == "" {
		reqModel = origPrimaryModel
	}

	// Atomically reserve virtual-key quota and check tenant admission BEFORE dispatching upstream.
	lease, admitErr := s.admitAndReserveInference(execCtx, opts.EndpointPath, models[0], int64(opts.EstimatedTokens))
	if admitErr != nil {
		ce := classifyError(admitErr)
		meta := executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", ce.status, meta, ce.message)
		return zero, meta, admitErr
	}
	defer lease.Release()

	// Enforce inbound per-key/per-IP TPM rate limit when configured.
	if err := s.enforceInboundTokenRateLimit(execCtx, opts.EndpointPath, models[0], int64(opts.EstimatedTokens)); err != nil {
		meta := executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}
		s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 429, meta, "token_rate_limit_exceeded")
		return zero, meta, err
	}

	var seenModels map[string]struct{}

	var lastErr, requestedErr error
	for modelIdx := 0; modelIdx < len(models); modelIdx++ {
		candidateModel := models[modelIdx]
		if execCtx.Err() != nil {
			lastErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			break
		}

		// For server-side fallback models, ensure the caller's virtual key and tenant permit that model.
		if modelIdx > 0 {
			if err := s.validateVirtualKeyForModel(execCtx, candidateModel); err != nil {
				continue
			}
			estCost := s.estimateOperationCost(opts.EndpointPath, candidateModel, opts.EstimatedTokens)
			if err := s.admitTenantRequest(execCtx, candidateModel, int64(opts.EstimatedTokens), estCost); err != nil {
				continue
			}
		}

		desiredProvider, desiredRegion, modelOrAlias, err := s.resolveModelIdentifier(candidateModel)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Invalid model name", "error", err, "model", candidateModel)
			}
			lastErr = BadRequestError{fmt.Errorf("invalid model name: %s", candidateModel)}
			continue
		}

		var activeResidency *routing.ResidencyGroup
		if modelIdx == 0 {
			activeResidency = residencyGroup
		}
		affinityModel := modelOrAlias
		if activeResidency != nil && activeResidency.Name != "" {
			affinityModel = activeResidency.Name
		}

		var (
			endpoints      []*endpointStatus
			selectedEP     *endpointStatus
			routerSelected bool
		)
		if opts.ProviderPrefs != nil {
			endpoints, err = s.sortedEndpointsWithContext(execCtx, desiredProvider, desiredRegion, modelOrAlias, activeResidency)
			if err == nil && len(endpoints) > 0 {
				endpoints, err = s.applyProviderPreferences(endpoints, *opts.ProviderPrefs)
				if err != nil {
					lastErr = err
					continue
				}
				endpoints = s.prioritizeSessionAffinity(execCtx, endpoints, affinityModel, opts.ChatRequest)
			}
		} else if opts.ChatRequest != nil {
			var allEndpoints []*endpointStatus
			selectedEP, allEndpoints, routerSelected, err = s.intelligentRouteRequestWithResidency(execCtx, desiredProvider, desiredRegion, modelOrAlias, opts.ChatRequest, activeResidency)
			if err == nil && len(allEndpoints) > 0 {
				if allEndpoints[0] == selectedEP {
					endpoints = allEndpoints
				} else {
					endpoints = make([]*endpointStatus, 0, len(allEndpoints))
					endpoints = append(endpoints, selectedEP)
					for _, ep := range allEndpoints {
						if ep != selectedEP {
							endpoints = append(endpoints, ep)
						}
					}
				}
			}
		} else {
			endpoints, err = s.sortedEndpointsWithContext(execCtx, desiredProvider, desiredRegion, modelOrAlias, activeResidency)
			if err == nil && len(endpoints) > 0 {
				endpoints = s.prioritizeSessionAffinity(execCtx, endpoints, affinityModel, nil)
			}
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
				if opts.FilterRejectErr != nil {
					lastErr = opts.FilterRejectErr
				} else {
					lastErr = UnavailableError{fmt.Errorf("no available endpoints supporting this operation")}
				}
				continue
			}
		}

		usedFallbackModel := modelIdx > 0 || !strings.EqualFold(candidateModel, origPrimaryModel)
		res, meta, execErr := executeAcrossEndpoints(
			execCtx,
			s,
			endpoints,
			selectedEP,
			routerSelected,
			modelOrAlias,
			modelIdx < len(models)-1,
			reqStart,
			opts,
		)
		if execErr == nil {
			if meta.RequestedModel == "" {
				meta.RequestedModel = reqModel
			}
			meta.FallbackUsed = isFallbackServed(meta.RequestedModel, meta.Model, usedFallbackModel)
			lease.Settle(meta.Model, meta.TotalTokens, meta.CostUSD)
			s.recordInferenceOutcome(ctx, opts.EndpointPath, "POST", 200, meta, "")
			return res, meta, nil
		}

		lastErr = execErr
		if modelIdx == 0 {
			requestedErr = execErr
		}
		// Never continue fallback chain after caller context cancellation/timeout.
		if execCtx.Err() != nil {
			break
		}
		// Inject error-class-specific fallback models (context_window, content_policy, rate_limit, etc.) next.
		if s.getFallbackPolicy() != nil {
			if seenModels == nil {
				seenModels = make(map[string]struct{}, len(models)+4)
				for _, m := range models {
					seenModels[strings.TrimSpace(m)] = struct{}{}
				}
			}
			if classFallbacks := s.resolveErrorClassFallbacks(candidateModel, execErr, seenModels, residencyGroup); len(classFallbacks) > 0 {
				nextIdx := modelIdx + 1
				expanded := make([]string, 0, len(models)+len(classFallbacks))
				expanded = append(expanded, models[:nextIdx]...)
				expanded = append(expanded, classFallbacks...)
				expanded = append(expanded, models[nextIdx:]...)
				models = expanded
				continue
			}
		}
		// A request the model refuses as invalid (a parameter it does not support) is the
		// caller's to fix. Another model would answer a request the caller did not make.
		if isInvalidRequestError(execErr) {
			break
		}
	}

	// The caller asked for the first model: its failure says why, not the last fallback's
	// (gpt-6.2-astra answered with a Vertex 404 for gemini-4-carbon, 2026-12-11).
	if requestedErr != nil {
		lastErr = requestedErr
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
	hasFallbackModels bool,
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
	// Uses non-mutating readiness inspection so RPM/TPM/breaker state is ONLY acquired when
	// an attempt actually launches.
	remainingEndpoints := endpoints
	if opts.AllowHedge && s.hedgeExecutor != nil && s.hedgeExecutor.Policy().Enabled && len(endpoints) >= 2 {
		ready := make([]*endpointStatus, 0, 2)
		rest := make([]*endpointStatus, 0, len(endpoints))

		for _, ep := range endpoints {
			if len(ready) < 2 {
				if !s.isEndpointCooldownAvailable(ctx, ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name) {
					rest = append(rest, ep)
					continue
				}
				if s.circuitBreakers != nil && s.circuitBreakers.State(ep.endpoint.Provider(), ep.endpoint.Region()) != routing.BreakerClosed {
					rest = append(rest, ep)
					continue
				}
				ok, rlErr := s.canAllowEndpointRateLimits(ctx, ep, modelOrAlias, opts.EstimatedTokens)
				if rlErr == nil && ok {
					ready = append(ready, ep)
					continue
				}
			}
			rest = append(rest, ep)
		}

		if len(ready) == 2 {
			val, meta, hedgeErr := executeHedgedPair(ctx, s, ready, selectedEP, &routerRecorded, modelOrAlias, reqStart, opts)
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
		}
	}

	// Prioritize endpoints that are NOT currently in model/account cooldown.
	// Lazily allocate a filtered slice only when a cooldown tracker has active cooldowns.
	if ct := s.CooldownTracker(); ct != nil && ct.HasActiveCooldowns() && len(remainingEndpoints) > 0 {
		var avail []*endpointStatus
		for i, ep := range remainingEndpoints {
			if ok, _ := ct.IsAvailable(ctx, ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name, ep.endpoint.Region()); !ok {
				if avail == nil {
					avail = make([]*endpointStatus, 0, len(remainingEndpoints))
					avail = append(avail, remainingEndpoints[:i]...)
				}
				continue
			}
			if avail != nil {
				avail = append(avail, ep)
			}
		}
		if avail != nil {
			if len(avail) > 0 {
				remainingEndpoints = avail
			} else if hasFallbackModels {
				return zero, executionMeta{}, RateLimitError{fmt.Errorf("all endpoints for model %s are in cooldown", modelOrAlias)}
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

			prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
			if s.circuitBreakers != nil && !s.circuitBreakers.Allow(prov, reg) {
				if s.logger != nil {
					s.logger.Infow("Endpoint skipped by circuit breaker",
						"provider", prov,
						"region", reg,
						"model", ep.modelStatus.Name,
					)
				}
				continue
			}

			accepted, waiting, tpmReserved, rlErr := s.checkEndpointRateLimits(ctx, ep, modelOrAlias, opts.EstimatedTokens)
			if rlErr != nil {
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				return zero, executionMeta{}, rlErr
			}
			if !accepted {
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				if waiting > 0 && (bestEndpoint == nil || waiting < shortestWaiting) {
					bestEndpoint = ep
					shortestWaiting = waiting
				}
				if s.logger != nil {
					s.logger.Infow("Endpoint rate limited locally",
						"provider", prov,
						"region", reg,
						"model", ep.modelStatus.Name,
						"waiting", waiting,
					)
				}
				continue
			}

			if ctx.Err() != nil {
				if tpmReserved {
					s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
				}
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			callStart := time.Now()
			spanCtx, span := monitoring.StartGenAISpan(ctx, opName, prov, reg, ep.modelStatus.Name)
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
				estCost := cost.CalculateChatCostForProviderRegion(prov, reg, ep.modelStatus.Name, openai.Usage{PromptTokens: clampInt32(int64(opts.EstimatedTokens))})
				s.recordRouterOutcome(ep, upstreamLatency, estCost, false, callErr.Error())

				_ = s.recordEndpointFailureHealth(ctx, prov, reg, ep.modelStatus.Name, callErr, true)

				if ctx.Err() != nil {
					return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
				}
				s.observeUpstreamFailure(ctx, prov, ep.modelStatus.Name, opts.EndpointPath, callErr)

				if retryAfter, isRL := classifyRateLimitError(callErr); isRL {
					s.disableRateLimitedEndpointFor(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias), retryAfter)
					lastErr = mapUpstreamRateLimitError(callErr)
					continue
				}

				var httpErr *provider.HTTPStatusError
				if errors.As(callErr, &httpErr) && httpErr != nil && httpErr.IsClientError() {
					lastErr = mapUpstreamClientError(httpErr)
					continue
				}

				// Non-429 upstream error (5xx, timeout, connection error): fail over to next healthy endpoint.
				if s.logger != nil {
					s.logger.Warnw("Upstream endpoint failed, failing over",
						"provider", prov,
						"region", reg,
						"model", ep.modelStatus.Name,
						"error", callErr,
					)
				}
				lastErr = mapUpstreamStatusError(callErr, InternalServerError{fmt.Errorf("upstream inference failed")})
				continue
			}

			if tpmReserved {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, int(callRes.TotalTokens))
			}

			if s.circuitBreakers != nil {
				s.circuitBreakers.RecordSuccess(prov, reg)
			}
			s.recordEndpointSuccessHealth(ctx, prov, reg, ep.modelStatus.Name)
			s.recordRouterOutcome(ep, upstreamLatency, callRes.CostUSD, true, "")
			if s.router != nil && callRes.OutputTokens > 0 && upstreamLatency > 0 {
				s.router.RecordOutputTokens(prov, reg, int(callRes.OutputTokens), upstreamLatency)
			}

			meta := executionMeta{
				Provider:        prov,
				Region:          reg,
				Model:           ep.modelStatus.Name,
				providerHdr:     ep.providerHdr,
				regionHdr:       ep.regionHdr,
				modelHdr:        ep.modelHdr,
				RequestedModel:  requestedModelFromContext(ctx),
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
		if bestEndpoint != nil && shortestWaiting > 0 {
			if waitAttempt < maxLocalRateLimitWaits {
				waitDur, shouldWait := boundedLocalRateLimitWait(shortestWaiting, hasFallbackModels, len(remainingEndpoints))
				if !shouldWait {
					if lastErr == nil {
						lastErr = RateLimitError{fmt.Errorf("local rate limit wait exceeded for model %s", modelOrAlias)}
					}
					break
				}
				if err := sleepWithContext(ctx, waitDur); err != nil {
					return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
				}
				continue
			}
			if lastErr == nil {
				lastErr = RateLimitError{fmt.Errorf("local rate limit exceeded for model %s", modelOrAlias)}
			}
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
		mu              sync.Mutex
		launched        bool
		tpmReserved     bool
		breakerAcquired bool
		latency         time.Duration
		err             error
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
				prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
				if attemptCtx.Err() != nil {
					return endpointCallResult[T]{}, attemptCtx.Err()
				}

				// Acquire RPM, TPM, and circuit breaker admission ONLY when this attempt launches.
				accepted, _, tpmReserved, rlErr := s.checkEndpointRateLimits(attemptCtx, ep, modelOrAlias, opts.EstimatedTokens)
				if rlErr != nil || !accepted {
					return endpointCallResult[T]{}, errHedgeAttemptSkipped
				}
				if s.circuitBreakers != nil && !s.circuitBreakers.Allow(prov, reg) {
					if tpmReserved {
						s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
					}
					return endpointCallResult[T]{}, errHedgeAttemptSkipped
				}
				if attemptCtx.Err() != nil {
					if tpmReserved {
						s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
					}
					if s.circuitBreakers != nil {
						s.circuitBreakers.ReleaseProbe(prov, reg)
					}
					return endpointCallResult[T]{}, attemptCtx.Err()
				}

				start := time.Now()
				infos[idx].mu.Lock()
				infos[idx].launched = true
				infos[idx].tpmReserved = tpmReserved
				infos[idx].breakerAcquired = s.circuitBreakers != nil
				infos[idx].mu.Unlock()

				spanCtx, span := monitoring.StartGenAISpan(attemptCtx, opName, prov, reg, ep.modelStatus.Name)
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
		var rateLimitErr error
		var mappedErr error
		for i := 0; i < 2; i++ {
			ep := pair[i]
			prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
			infos[i].mu.Lock()
			launched := infos[i].launched
			tpmReserved := infos[i].tpmReserved
			breakerAcquired := infos[i].breakerAcquired
			dur := infos[i].latency
			cErr := infos[i].err
			infos[i].mu.Unlock()

			if tpmReserved {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), opts.EstimatedTokens, 0)
			}

			if launched && cErr != nil {
				if ep == selectedEP {
					routerRecorded.Store(true)
				}
				s.recordRouterOutcome(ep, dur, 0, false, cErr.Error())
				_ = s.recordEndpointFailureHealth(ctx, prov, reg, ep.modelStatus.Name, cErr, breakerAcquired)
				if ctx.Err() == nil {
					s.observeUpstreamFailure(ctx, prov, ep.modelStatus.Name, opts.EndpointPath, cErr)
				}
				if retryAfter, isRL := classifyRateLimitError(cErr); isRL {
					rateLimitErr = mapUpstreamRateLimitError(cErr)
					s.disableRateLimitedEndpointFor(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias), retryAfter)
				}
				if candidateErr := mapUpstreamStatusError(cErr, nil); candidateErr != nil {
					mappedErr = candidateErr
				}
			} else if breakerAcquired && s.circuitBreakers != nil {
				s.circuitBreakers.ReleaseProbe(prov, reg)
			}
		}
		if ctx.Err() != nil {
			return zero, executionMeta{}, RequestTimeoutError{fmt.Errorf("request canceled")}
		}
		if rateLimitErr != nil {
			return zero, executionMeta{}, rateLimitErr
		}
		if mappedErr != nil {
			return zero, executionMeta{}, mappedErr
		}
		return zero, executionMeta{}, InternalServerError{fmt.Errorf("hedged upstream inference failed")}
	}

	winnerIdx := hedgeRes.WinnerIndex
	loserIdx := 1 - winnerIdx
	winnerEP := pair[winnerIdx]
	loserEP := pair[loserIdx]
	winnerProv, winnerReg := winnerEP.endpoint.Provider(), winnerEP.endpoint.Region()
	loserProv, loserReg := loserEP.endpoint.Provider(), loserEP.endpoint.Region()

	infos[winnerIdx].mu.Lock()
	winnerTPMReserved := infos[winnerIdx].tpmReserved
	infos[winnerIdx].mu.Unlock()

	if winnerTPMReserved {
		s.getTPMTracker().Reconcile(tpmKeyFor(winnerEP, modelOrAlias), opts.EstimatedTokens, int(hedgeRes.Value.TotalTokens))
	}

	if winnerEP == selectedEP {
		routerRecorded.Store(true)
	}
	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(winnerProv, winnerReg)
	}
	s.recordEndpointSuccessHealth(ctx, winnerProv, winnerReg, winnerEP.modelStatus.Name)
	s.recordRouterOutcome(winnerEP, hedgeRes.Latency, hedgeRes.Value.CostUSD, true, "")
	if s.router != nil && hedgeRes.Value.OutputTokens > 0 && hedgeRes.Latency > 0 {
		s.router.RecordOutputTokens(winnerProv, winnerReg, int(hedgeRes.Value.OutputTokens), hedgeRes.Latency)
	}

	// Settle loser cleanly: refund TPM, release HalfOpen probe on neutral cancellation,
	// and only record failure/cooldown on genuine upstream errors.
	infos[loserIdx].mu.Lock()
	loserLaunched := infos[loserIdx].launched
	loserTPMReserved := infos[loserIdx].tpmReserved
	loserBreakerAcquired := infos[loserIdx].breakerAcquired
	loserDur := infos[loserIdx].latency
	loserErr := infos[loserIdx].err
	infos[loserIdx].mu.Unlock()

	if loserTPMReserved {
		s.getTPMTracker().Reconcile(tpmKeyFor(loserEP, modelOrAlias), opts.EstimatedTokens, 0)
	}
	if loserLaunched {
		if loserErr != nil && !errors.Is(loserErr, context.Canceled) && !errors.Is(loserErr, errHedgeAttemptSkipped) {
			if loserEP == selectedEP {
				routerRecorded.Store(true)
			}
			s.recordRouterOutcome(loserEP, loserDur, 0, false, loserErr.Error())
			_ = s.recordEndpointFailureHealth(ctx, loserProv, loserReg, loserEP.modelStatus.Name, loserErr, loserBreakerAcquired)
			s.observeUpstreamFailure(ctx, loserProv, loserEP.modelStatus.Name, opts.EndpointPath, loserErr)
			if retryAfter, isRL := classifyRateLimitError(loserErr); isRL {
				s.disableRateLimitedEndpointFor(ctx, loserEP, effectiveRateKey(loserEP.modelStatus, modelOrAlias), retryAfter)
			}
		} else if loserBreakerAcquired && s.circuitBreakers != nil {
			s.circuitBreakers.ReleaseProbe(loserProv, loserReg)
		}
	}

	meta := executionMeta{
		Provider:        winnerProv,
		Region:          winnerReg,
		Model:           winnerEP.modelStatus.Name,
		providerHdr:     winnerEP.providerHdr,
		regionHdr:       winnerEP.regionHdr,
		modelHdr:        winnerEP.modelHdr,
		RequestedModel:  requestedModelFromContext(ctx),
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

// isInvalidRequestError: the upstream refused the request itself (400, 422).
func isInvalidRequestError(err error) bool {
	if err == nil {
		return false
	}
	var badReq BadRequestError
	if errors.As(err, &badReq) {
		return true
	}
	var httpErr *provider.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr != nil {
		return httpErr.StatusCode == http.StatusBadRequest || httpErr.StatusCode == http.StatusUnprocessableEntity
	}
	return false
}
