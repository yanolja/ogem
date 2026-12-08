package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/utils/array"
)

type endpointStatus struct {
	// Endpoint to use for generating completions.
	endpoint provider.AiEndpoint

	// Latency of the endpoint.
	latency time.Duration

	// Model status (latency and rate limiting information) of the endpoint.
	modelStatus *ogem.SupportedModel
}

func parseModelIdentifier(modelIdentifier string) (providerName string, region string, model string, err error) {
	trimmed := strings.TrimSpace(modelIdentifier)
	if trimmed == "" {
		return "", "", "", fmt.Errorf("empty model name")
	}
	parts := strings.Split(trimmed, "/")

	switch len(parts) {
	case 1:
		return "", "", parts[0], nil
	case 2:
		return parts[0], "", parts[1], nil
	case 3:
		return parts[0], parts[1], parts[2], nil
	default:
		return "", "", "", fmt.Errorf("invalid model name: %s", modelIdentifier)
	}
}

// snapshotEndpoints returns a shallow copy of the active endpoints slice without holding
// s.mutex across network I/O.
func (s *ModelProxy) snapshotEndpoints() []provider.AiEndpoint {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	copied := make([]provider.AiEndpoint, len(s.endpoints))
	copy(copied, s.endpoints)
	return copied
}

// resolveModelChain expands comma-separated client model lists with configured server-side
// fallback chains while deduplicating and preventing cycles.
func (s *ModelProxy) resolveModelChain(rawModel string) []string {
	return s.resolveModelChainWithExtra(rawModel, nil)
}

// resolveModelChainWithExtra expands rawModel, caller-supplied extra fallback models
// (e.g. OpenRouter `models: [...]` or `ogem/auto` fallbacks), and server-configured
// fallback chains in priority order without duplicates.
func (s *ModelProxy) resolveModelChainWithExtra(rawModel string, extraModels []string) []string {
	parts := strings.Split(rawModel, ",")
	seen := make(map[string]struct{}, (len(parts)+len(extraModels))*2)
	chain := make([]string, 0, (len(parts)+len(extraModels))*2)

	addUnique := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || routing.IsAutoModel(m) {
			return
		}
		if _, exists := seen[m]; exists {
			return
		}
		seen[m] = struct{}{}
		chain = append(chain, m)
	}

	for _, part := range parts {
		addUnique(part)
	}
	for _, extra := range extraModels {
		addUnique(extra)
	}

	s.mutex.RLock()
	fallbacks := s.fallbackModels
	if len(fallbacks) == 0 && s.config != nil {
		fallbacks = s.config.FallbackModels
	}
	// Expand configured fallback chains for each initially requested model.
	initial := make([]string, len(chain))
	copy(initial, chain)
	for _, m := range initial {
		if fbList, ok := fallbacks[m]; ok {
			for _, fb := range fbList {
				addUnique(fb)
			}
		}
		if _, _, bareModel, err := parseModelIdentifier(m); err == nil && bareModel != m {
			if fbList, ok := fallbacks[bareModel]; ok {
				for _, fb := range fbList {
					addUnique(fb)
				}
			}
		}
	}
	s.mutex.RUnlock()

	return chain
}

type zdrProvider interface {
	ZeroDataRetention() bool
}

func isEndpointZDR(ep provider.AiEndpoint) bool {
	if ep == nil {
		return false
	}
	if z, ok := ep.(zdrProvider); ok {
		return z.ZeroDataRetention()
	}
	if alias, ok := ep.(*regionAliasEndpoint); ok && alias != nil {
		return isEndpointZDR(alias.AiEndpoint)
	}
	return false
}

func parseProviderPreferences(raw *openai.ProviderRoutingPrefs) (*routing.ProviderPreferences, error) {
	if raw == nil {
		return nil, nil
	}
	sortOrder, err := routing.ParseSortOrder(raw.Sort)
	if err != nil {
		return nil, BadRequestError{err}
	}
	dataPolicy, err := routing.ParseDataPolicy(raw.DataCollection)
	if err != nil {
		return nil, BadRequestError{err}
	}
	var maxPrice *routing.PriceLimit
	if raw.MaxPrice != nil {
		if math.IsNaN(raw.MaxPrice.Prompt) || math.IsInf(raw.MaxPrice.Prompt, 0) || raw.MaxPrice.Prompt < 0 ||
			math.IsNaN(raw.MaxPrice.Completion) || math.IsInf(raw.MaxPrice.Completion, 0) || raw.MaxPrice.Completion < 0 {
			return nil, BadRequestError{fmt.Errorf("invalid max_price: values must be non-negative finite numbers")}
		}
		maxPrice = &routing.PriceLimit{
			Prompt:     raw.MaxPrice.Prompt,
			Completion: raw.MaxPrice.Completion,
		}
	}

	var allowFallbacks *bool
	if raw.AllowFallbacks != nil {
		v := *raw.AllowFallbacks
		allowFallbacks = &v
	}

	prefs := &routing.ProviderPreferences{
		Order:          append([]string(nil), raw.Order...),
		Only:           append([]string(nil), raw.Only...),
		Ignore:         append([]string(nil), raw.Ignore...),
		AllowFallbacks: allowFallbacks,
		Sort:           sortOrder,
		ZDR:            raw.ZDR,
		DataCollection: dataPolicy,
		MaxPrice:       maxPrice,
	}
	return prefs, nil
}

func (s *ModelProxy) applyProviderPreferences(endpoints []*endpointStatus, prefs routing.ProviderPreferences) ([]*endpointStatus, error) {
	candidates := make([]routing.EndpointCandidate, len(endpoints))
	for i, ep := range endpoints {
		modelName := ""
		if ep.modelStatus != nil {
			modelName = ep.modelStatus.Name
		}
		inputPrice, outputPrice := 0.0, 0.0
		if pricing, err := cost.GetModelPricingForProvider(ep.endpoint.Provider(), modelName); err == nil {
			inputPrice = pricing.InputTokenPrice
			outputPrice = pricing.OutputTokenPrice
		}
		latency := ep.latency
		throughputTPS := 0.0
		if s.router != nil {
			if metrics := s.router.GetEndpointMetrics(&routing.EndpointStatus{
				Endpoint:    ep.endpoint,
				Latency:     ep.latency,
				ModelStatus: ep.modelStatus,
			}); metrics != nil {
				if latency <= 0 {
					if metrics.RecentLatency > 0 {
						latency = metrics.RecentLatency
					} else {
						latency = metrics.AverageLatency
					}
				}
				if metrics.ThroughputRPM > 0 {
					throughputTPS = metrics.ThroughputRPM / 60.0
				}
			}
		}

		candidates[i] = routing.EndpointCandidate{
			Index:             i,
			Provider:          ep.endpoint.Provider(),
			Region:            ep.endpoint.Region(),
			ZeroDataRetention: isEndpointZDR(ep.endpoint),
			InputPricePer1M:   inputPrice,
			OutputPricePer1M:  outputPrice,
			Latency:           latency,
			ThroughputTPS:     throughputTPS,
		}
	}

	ranked, err := routing.FilterAndRankCandidates(candidates, prefs)
	if err != nil {
		if errors.Is(err, routing.ErrNoMatchingProvider) {
			return nil, UnavailableError{err}
		}
		return nil, BadRequestError{err}
	}

	out := make([]*endpointStatus, 0, len(ranked))
	for _, c := range ranked {
		if c.Index >= 0 && c.Index < len(endpoints) {
			out = append(out, endpoints[c.Index])
		}
	}
	return out, nil
}

// isCircuitBreakerFailure reports whether an upstream error indicates endpoint
// health degradation (5xx, timeout, connection failure) rather than caller-side
// cancellation, rate-limiting (429), or client 4xx validation errors.
func isCircuitBreakerFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if isRateLimitError(err) {
		return false
	}
	var badReq BadRequestError
	var forbidden ForbiddenError
	var notFound NotFoundError
	var guardrailErr GuardrailBlockedError
	if errors.As(err, &badReq) || errors.As(err, &forbidden) || errors.As(err, &notFound) || errors.As(err, &guardrailErr) {
		return false
	}

	msg := strings.ToLower(err.Error())
	for _, code := range []string{"400", "401", "403", "404", "405", "409", "413", "415", "422"} {
		if strings.Contains(msg, "status code: "+code) || strings.Contains(msg, "status "+code) || strings.Contains(msg, "http "+code) {
			return false
		}
	}
	return true
}

func operationNameFromEndpointPath(endpointPath string) string {
	switch {
	case strings.HasPrefix(endpointPath, "/v1/embeddings"):
		return "embeddings"
	case strings.HasPrefix(endpointPath, "/v1/images"):
		return "images"
	case strings.HasPrefix(endpointPath, "/v1/audio"):
		return "audio"
	case strings.HasPrefix(endpointPath, "/v1/rerank"):
		return "rerank"
	case strings.HasPrefix(endpointPath, "/v1/moderations"):
		return "moderations"
	case strings.HasPrefix(endpointPath, "/v1/completions"):
		return "text_completion"
	default:
		return "chat"
	}
}

func (s *ModelProxy) sortedEndpoints(desiredProvider string, desiredRegion string, model string) ([]*endpointStatus, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// Also support exact slash-qualified model names (e.g. "openai/gpt-oss-120b" on Groq or OpenRouter)
	// when parseModelIdentifier split on "/".
	fullModel := model
	if desiredProvider != "" && desiredRegion == "" {
		fullModel = desiredProvider + "/" + model
	}

	endpoints := []*endpointStatus{}
	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, regionStatus ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		// Try exact provider/region filter first.
		matchByFilter := (desiredProvider == "" || desiredProvider == providerName) &&
			(desiredRegion == "" || desiredRegion == region)

		var modelStatus *ogem.SupportedModel
		var found bool
		if matchByFilter {
			modelStatus, found = array.Find(models, func(m *ogem.SupportedModel) bool {
				return m.Name == model || array.Contains(m.OtherNames, model)
			})
		}
		// Fallback match for providers hosting slash-qualified model names (e.g. "openai/gpt-oss-120b").
		if !found && desiredProvider != "" && desiredRegion == "" {
			modelStatus, found = array.Find(models, func(m *ogem.SupportedModel) bool {
				return m.Name == fullModel || array.Contains(m.OtherNames, fullModel)
			})
		}
		if !found {
			return false
		}

		endpoint, err := s.endpointLocked(providerName, region)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Failed to get endpoint", "provider", providerName, "region", region, "error", err)
			}
			return false
		}
		endpoints = append(endpoints, &endpointStatus{
			endpoint:    endpoint,
			latency:     regionStatus.Latency,
			modelStatus: modelStatus,
		})
		return false
	})

	// Use default latency-based sorting if no router is configured
	sort.Slice(endpoints, func(i, j int) bool {
		return endpoints[i].latency < endpoints[j].latency
	})

	if s.logger != nil {
		s.logger.Infow("Selected endpoint", "endpoints", array.Map(endpoints, func(e *endpointStatus) string {
			return fmt.Sprintf("%s/%s/%s", e.endpoint.Provider(), e.endpoint.Region(), e.modelStatus.Name)
		}), "model", model)
	}
	return endpoints, nil
}

// intelligentRouteRequest uses the advanced router to select the best endpoint.
// Returns (selectedEndpoint, allEndpoints, routerSelected, error).
// When routerSelected is true, the caller MUST ensure either router.RecordRequestResult
// or router.ReleaseConnection is invoked for selectedEndpoint so ActiveConnections never leaks.
func (s *ModelProxy) intelligentRouteRequest(
	ctx context.Context,
	desiredProvider string,
	desiredRegion string,
	model string,
	request *openai.ChatCompletionRequest,
) (*endpointStatus, []*endpointStatus, bool, error) {
	allEndpoints, err := s.sortedEndpoints(desiredProvider, desiredRegion, model)
	if err != nil || len(allEndpoints) == 0 {
		return nil, allEndpoints, false, fmt.Errorf("no available endpoints")
	}

	if s.router == nil {
		return allEndpoints[0], allEndpoints, false, nil
	}

	routingEndpoints := make([]*routing.EndpointStatus, 0, len(allEndpoints))
	for _, ep := range allEndpoints {
		routingEndpoints = append(routingEndpoints, &routing.EndpointStatus{
			Endpoint:    ep.endpoint,
			Latency:     ep.latency,
			ModelStatus: ep.modelStatus,
		})
	}

	selectedEndpoint, err := s.router.RouteRequest(ctx, routingEndpoints, request)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Intelligent routing failed, falling back to default", "error", err)
		}
		return allEndpoints[0], allEndpoints, false, nil
	}

	for _, ep := range allEndpoints {
		if ep.endpoint == selectedEndpoint.Endpoint {
			return ep, allEndpoints, true, nil
		}
	}

	return allEndpoints[0], allEndpoints, false, nil
}

// endpointLocked locates a registered endpoint; caller must hold s.mutex.RLock or Lock.
func (s *ModelProxy) endpointLocked(providerName string, region string) (provider.AiEndpoint, error) {
	for _, endpoint := range s.endpoints {
		if endpoint.Provider() == providerName && endpoint.Region() == region {
			return endpoint, nil
		}
	}
	return nil, fmt.Errorf("endpoint not found for provider: %s, region: %s", providerName, region)
}

func (s *ModelProxy) pingAllEndpoints(ctx context.Context) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		if ctx.Err() != nil {
			return
		}
		latency, err := endpoint.Ping(ctx)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Failed to ping endpoint", "provider", endpoint.Provider(), "region", endpoint.Region(), "error", err)
			}
			continue
		}
		s.updateEndpointStatus(endpoint.Provider(), endpoint.Region(), latency)
	}
}

func (s *ModelProxy) updateEndpointStatus(providerName string, region string, latency time.Duration) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if err := s.endpointStatus.Update(providerName, region, func(regionStatus *ogem.RegionStatus) error {
		regionStatus.Latency = latency
		regionStatus.LastChecked = time.Now()
		return nil
	}); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to update endpoint status", "provider", providerName, "region", region, "error", err)
	}
}

func (s *ModelProxy) disableRateLimitedEndpoint(ctx context.Context, endpoint *endpointStatus, modelOrAlias string) {
	if s.stateManager == nil {
		return
	}
	if err := s.stateManager.Disable(ctx, endpoint.endpoint.Provider(), endpoint.endpoint.Region(), modelOrAlias, 1*time.Minute); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to disable rate-limited endpoint",
			"error", err,
			"provider", endpoint.endpoint.Provider(),
			"region", endpoint.endpoint.Region(),
			"model", modelOrAlias,
		)
	}
}

func requestInterval(modelStatus *ogem.SupportedModel) time.Duration {
	if modelStatus == nil || modelStatus.MaxRequestsPerMinute == 0 {
		return time.Millisecond
	}
	return time.Duration(time.Minute.Nanoseconds() / int64(modelStatus.MaxRequestsPerMinute))
}

func effectiveRateKey(modelStatus *ogem.SupportedModel, fallback string) string {
	if modelStatus != nil && modelStatus.RateKey != "" {
		return modelStatus.RateKey
	}
	if modelStatus != nil && modelStatus.Name != "" {
		return modelStatus.Name
	}
	return fallback
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	loweredError := strings.ToLower(err.Error())
	return strings.Contains(loweredError, "429") ||
		strings.Contains(loweredError, "quota") ||
		strings.Contains(loweredError, "rate limit") ||
		strings.Contains(loweredError, "exceeded") ||
		strings.Contains(loweredError, "throughput") ||
		strings.Contains(loweredError, "exhausted")
}

// virtualKeyAllowsModel mirrors auth.MemoryManager model allowlist rules so
// GET /v1/models and GET /v1/models/{id} filter consistently with ValidateKey.
func virtualKeyAllowsModel(vk *auth.VirtualKey, modelID, providerName string) bool {
	if vk == nil || len(vk.Models) == 0 {
		return true
	}
	candidates := []string{modelID}
	if providerName != "" && !strings.Contains(modelID, "/") {
		candidates = append(candidates, providerName+"/"+modelID)
	}
	for _, allowed := range vk.Models {
		if allowed == "" {
			continue
		}
		if allowed == "*" {
			return true
		}
		isPrefix := strings.HasSuffix(allowed, "*")
		prefix := strings.TrimSuffix(allowed, "*")
		for _, candidate := range candidates {
			if allowed == candidate {
				return true
			}
			if isPrefix && strings.HasPrefix(candidate, prefix) {
				return true
			}
			if idx := strings.LastIndex(candidate, "/"); idx >= 0 && idx < len(candidate)-1 {
				seg := candidate[idx+1:]
				if allowed == seg || (isPrefix && strings.HasPrefix(seg, prefix)) {
					return true
				}
			}
		}
	}
	return false
}
