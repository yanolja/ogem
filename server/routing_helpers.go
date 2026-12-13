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
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/utils/array"
)

// ErrPresetNotFound is returned when an "@preset/<slug>" model reference does
// not match any registered preset in ModelProxy's PresetRegistry.
var ErrPresetNotFound = errors.New("preset not found")

type endpointStatus struct {
	// Endpoint to use for generating completions.
	endpoint provider.AiEndpoint

	// Latency of the endpoint.
	latency time.Duration

	// Model status (latency and rate limiting information) of the endpoint.
	modelStatus *ogem.SupportedModel

	// Combined deduplicated region + model routing tags.
	tags []string

	// Precomputed immutable routing/telemetry fields populated by routingSnapshot.
	routingEP          *routing.EndpointStatus
	defaultFingerprint string
	rateKey            string
	tpmKey             string
	providerHdr        []string
	regionHdr          []string
	modelHdr           []string
}

func (e *endpointStatus) asRoutingEndpoint() *routing.EndpointStatus {
	if e == nil {
		return nil
	}
	if e.routingEP != nil {
		return e.routingEP
	}
	return &routing.EndpointStatus{
		Endpoint:    e.endpoint,
		Latency:     e.latency,
		ModelStatus: e.modelStatus,
		Tags:        e.tags,
	}
}

func combineEndpointTags(regionTags, modelTags []string) []string {
	if len(regionTags) == 0 && len(modelTags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(regionTags)+len(modelTags))
	out := make([]string, 0, len(regionTags)+len(modelTags))
	addTags := func(src []string) {
		for _, raw := range src {
			norm := strings.ToLower(strings.TrimSpace(raw))
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	addTags(regionTags)
	addTags(modelTags)
	return out
}

func (s *ModelProxy) resolveResidencyGroup(rawModel string) (*routing.ResidencyGroup, bool) {
	if s == nil {
		return nil, false
	}
	reg := s.getResidencyGroups()
	if reg == nil {
		return nil, false
	}
	return reg.Resolve(rawModel)
}

// hasExactConfiguredModel reports whether model matches an exact configured
// model Name or OtherNames entry under the optional provider/region filter.
func (s *ModelProxy) hasExactConfiguredModel(desiredProvider, desiredRegion, model string) bool {
	if s == nil || model == "" {
		return false
	}
	if snap := s.getRoutingSnapshot(); snap != nil {
		_, found := snap.exactModels[exactModelKey{
			provider: desiredProvider,
			region:   desiredRegion,
			model:    model,
		}]
		return found
	}
	return false
}

// hasConfiguredProviderLocked reports whether providerName has at least one
// live endpoint registered in s.endpoints. Caller must hold s.mutex.RLock or Lock.
func (s *ModelProxy) hasConfiguredProviderLocked(providerName string) bool {
	if s == nil {
		return false
	}
	for _, ep := range s.endpoints {
		if ep != nil && strings.EqualFold(ep.Provider(), providerName) {
			return true
		}
	}
	return false
}

// hasConfiguredProvider reports whether providerName has at least one live
// endpoint registered in s.endpoints.
func (s *ModelProxy) hasConfiguredProvider(providerName string) bool {
	if s == nil || providerName == "" {
		return false
	}
	if snap := s.getRoutingSnapshot(); snap != nil {
		_, ok := snap.configuredProviders[toLowerASCIIFast(providerName)]
		return ok
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.hasConfiguredProviderLocked(providerName)
}

// resolveLegacyProviderAliasLocked transparently maps deprecated "vclaude"
// references to unified "vertex" when no explicit "vclaude" endpoint is
// configured in s.endpoints. Caller must hold s.mutex.RLock or Lock.
func (s *ModelProxy) resolveLegacyProviderAliasLocked(providerName string) string {
	if strings.EqualFold(strings.TrimSpace(providerName), "vclaude") && !s.hasConfiguredProviderLocked("vclaude") {
		return "vertex"
	}
	return providerName
}

func (s *ModelProxy) resolveLegacyProviderAlias(providerName string) string {
	if s == nil || providerName == "" {
		return providerName
	}
	if !strings.EqualFold(strings.TrimSpace(providerName), "vclaude") {
		return providerName
	}
	if snap := s.getRoutingSnapshot(); snap != nil {
		if !snap.hasVClaude {
			return "vertex"
		}
		return providerName
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.resolveLegacyProviderAliasLocked(providerName)
}

func rewriteLegacyProviderSlug(slug string) string {
	trimmed := strings.TrimSpace(slug)
	lower := strings.ToLower(trimmed)
	if lower == "vclaude" {
		return "vertex"
	}
	if strings.HasPrefix(lower, "vclaude/") {
		return "vertex/" + trimmed[len("vclaude/"):]
	}
	return slug
}

func rewriteLegacyProviderSlugs(slugs []string) []string {
	if len(slugs) == 0 {
		return slugs
	}
	out := make([]string, len(slugs))
	for i, slug := range slugs {
		out[i] = rewriteLegacyProviderSlug(slug)
	}
	return out
}

// resolveModelIdentifier resolves verbatim configured model IDs (including multi-slash
// IDs like "accounts/fireworks/models/deepseek-v3p1", "@cf/meta/llama-4-scout-17b-16e-instruct",
// and "openai/gpt-oss-120b") BEFORE falling back to slash-splitting provider/region/model.
func (s *ModelProxy) resolveModelIdentifier(modelIdentifier string) (providerName string, region string, model string, err error) {
	trimmed := strings.TrimSpace(modelIdentifier)
	if trimmed == "" {
		return "", "", "", fmt.Errorf("empty model name")
	}

	if s != nil {
		if s.hasExactConfiguredModel("", "", trimmed) {
			return "", "", trimmed, nil
		}
		if firstSlash := strings.IndexByte(trimmed, '/'); firstSlash > 0 && firstSlash < len(trimmed)-1 {
			provCandidate := s.resolveLegacyProviderAlias(trimmed[:firstSlash])
			rest := trimmed[firstSlash+1:]
			if s.hasExactConfiguredModel(provCandidate, "", rest) {
				return provCandidate, "", rest, nil
			}
			if secondSlash := strings.IndexByte(rest, '/'); secondSlash > 0 && secondSlash < len(rest)-1 {
				regCandidate := rest[:secondSlash]
				modelRest := rest[secondSlash+1:]
				if s.hasExactConfiguredModel(provCandidate, regCandidate, modelRest) {
					return provCandidate, regCandidate, modelRest, nil
				}
			}
		}
	}

	prov, reg, model, err := parseModelIdentifier(trimmed)
	if err != nil {
		return "", "", "", err
	}
	if s != nil {
		prov = s.resolveLegacyProviderAlias(prov)
	}
	return prov, reg, model, nil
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
	return s.resolveModelChainWithExtraBuf(nil, rawModel, extraModels)
}

// resolveModelChainWithExtraBuf appends the expanded, deduplicated model fallback
// chain into dst[:0], allowing hot-path callers to pass a stack-allocated backing
// array (e.g. var buf [4]string) for zero heap allocations in the common case.
func (s *ModelProxy) resolveModelChainWithExtraBuf(dst []string, rawModel string, extraModels []string) []string {
	var fallbacks map[string][]string
	if snap := s.runtimeSnap.Load(); snap != nil {
		fallbacks = snap.fallbackModels
		if len(fallbacks) == 0 && snap.cfg != nil {
			fallbacks = snap.cfg.FallbackModels
		}
	} else {
		s.mutex.RLock()
		fallbacks = s.fallbackModels
		if len(fallbacks) == 0 && s.config != nil {
			fallbacks = s.config.FallbackModels
		}
		s.mutex.RUnlock()
	}

	// Zero-alloc fast path for a single model with no caller-supplied extraModels.
	if len(extraModels) == 0 && strings.IndexByte(rawModel, ',') < 0 {
		m := strings.TrimSpace(rawModel)
		if m == "" || routing.IsAutoModel(m) || routing.IsFreeAutoModel(m) {
			return nil
		}
		chain := append(dst[:0], m)
		if len(fallbacks) == 0 {
			return chain
		}
		fbDirect := fallbacks[m]
		var fbBare []string
		if strings.IndexByte(m, '/') >= 0 {
			if _, _, bareModel, err := parseModelIdentifier(m); err == nil && bareModel != m {
				fbBare = fallbacks[bareModel]
			}
		}
		if len(fbDirect) == 0 && len(fbBare) == 0 {
			return chain
		}
		for _, list := range [2][]string{fbDirect, fbBare} {
			for _, raw := range list {
				cand := strings.TrimSpace(raw)
				if cand == "" || routing.IsAutoModel(cand) || routing.IsFreeAutoModel(cand) {
					continue
				}
				dup := false
				for _, existing := range chain {
					if existing == cand {
						dup = true
						break
					}
				}
				if !dup {
					chain = append(chain, cand)
				}
			}
		}
		return chain
	}

	parts := strings.Split(rawModel, ",")
	seen := make(map[string]struct{}, (len(parts)+len(extraModels))*2)
	chain := dst[:0]
	if cap(chain) < (len(parts)+len(extraModels))*2 {
		chain = make([]string, 0, (len(parts)+len(extraModels))*2)
	}

	addUnique := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || routing.IsAutoModel(m) || routing.IsFreeAutoModel(m) {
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

	if len(fallbacks) > 0 {
		initialCount := len(chain)
		for i := 0; i < initialCount; i++ {
			m := chain[i]
			if fbList, ok := fallbacks[m]; ok {
				for _, fb := range fbList {
					addUnique(fb)
				}
			}
			if strings.IndexByte(m, '/') >= 0 {
				if _, _, bareModel, err := parseModelIdentifier(m); err == nil && bareModel != m {
					if fbList, ok := fallbacks[bareModel]; ok {
						for _, fb := range fbList {
							addUnique(fb)
						}
					}
				}
			}
		}
	}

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
	if unwrapped := unwrapEndpoint(ep); unwrapped != nil && unwrapped != ep {
		if z, ok := unwrapped.(zdrProvider); ok {
			return z.ZeroDataRetention()
		}
	}
	if poolEP, ok := unwrapEndpoint(ep).(*provider.CredentialPoolEndpoint); ok {
		return poolEP.Supports(isEndpointZDR) && !poolEP.Supports(func(child provider.AiEndpoint) bool {
			return !isEndpointZDR(child)
		})
	}
	return false
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func convertOpenAIPercentileThreshold(name string, src *openai.PercentileThreshold) (*routing.PercentileThreshold, error) {
	if src == nil {
		return nil, nil
	}
	for _, p := range []*float64{src.Value, src.P50, src.P75, src.P90, src.P99} {
		if p != nil && !isFiniteNonNeg(*p) {
			return nil, BadRequestError{fmt.Errorf("invalid %s: values must be non-negative finite numbers", name)}
		}
	}
	return &routing.PercentileThreshold{
		Flat: cloneFloat64Ptr(src.Value),
		P50:  cloneFloat64Ptr(src.P50),
		P75:  cloneFloat64Ptr(src.P75),
		P90:  cloneFloat64Ptr(src.P90),
		P99:  cloneFloat64Ptr(src.P99),
	}, nil
}

func convertRoutingPercentileThreshold(src *routing.PercentileThreshold) *openai.PercentileThreshold {
	if src == nil {
		return nil
	}
	return &openai.PercentileThreshold{
		Value: cloneFloat64Ptr(src.Flat),
		P50:   cloneFloat64Ptr(src.P50),
		P75:   cloneFloat64Ptr(src.P75),
		P90:   cloneFloat64Ptr(src.P90),
		P99:   cloneFloat64Ptr(src.P99),
	}
}

func parseProviderPreferences(raw *openai.ProviderRoutingPrefs) (*routing.ProviderPreferences, error) {
	return parseProviderPreferencesWithPriceLimit(raw, nil)
}

func parseProviderPreferencesWithPriceLimit(raw *openai.ProviderRoutingPrefs, rawPriceLimit *routing.PriceLimit) (*routing.ProviderPreferences, error) {
	if raw == nil {
		return nil, nil
	}
	sortOrder, err := routing.ParseSortOrder(raw.Sort)
	if err != nil {
		return nil, BadRequestError{err}
	}
	sortPartition, err := routing.ParseSortPartition(raw.SortPartition)
	if err != nil {
		return nil, BadRequestError{err}
	}
	dataPolicy, err := routing.ParseDataPolicy(raw.DataCollection)
	if err != nil {
		return nil, BadRequestError{err}
	}
	minThroughput, err := convertOpenAIPercentileThreshold("preferred_min_throughput", raw.PreferredMinThroughput)
	if err != nil {
		return nil, err
	}
	maxLatency, err := convertOpenAIPercentileThreshold("preferred_max_latency", raw.PreferredMaxLatency)
	if err != nil {
		return nil, err
	}
	var maxPrice *routing.PriceLimit
	if rawPriceLimit != nil {
		if !isFiniteNonNeg(rawPriceLimit.Prompt) || !isFiniteNonNeg(rawPriceLimit.Completion) ||
			(rawPriceLimit.Image != nil && !isFiniteNonNeg(*rawPriceLimit.Image)) ||
			(rawPriceLimit.Request != nil && !isFiniteNonNeg(*rawPriceLimit.Request)) {
			return nil, BadRequestError{fmt.Errorf("invalid max_price: values must be non-negative finite numbers")}
		}
		cp := *rawPriceLimit
		cp.Image = cloneFloat64Ptr(rawPriceLimit.Image)
		cp.Request = cloneFloat64Ptr(rawPriceLimit.Request)
		maxPrice = &cp
	} else if raw.MaxPrice != nil {
		if !isFiniteNonNeg(raw.MaxPrice.Prompt) || !isFiniteNonNeg(raw.MaxPrice.Completion) ||
			!isFiniteNonNeg(raw.MaxPrice.Image) || !isFiniteNonNeg(raw.MaxPrice.Request) {
			return nil, BadRequestError{fmt.Errorf("invalid max_price: values must be non-negative finite numbers")}
		}
		hasPrompt := raw.MaxPrice.Prompt > 0
		hasCompletion := raw.MaxPrice.Completion > 0
		var imgPtr, reqPtr *float64
		if raw.MaxPrice.Image > 0 {
			v := raw.MaxPrice.Image
			imgPtr = &v
		}
		if raw.MaxPrice.Request > 0 {
			v := raw.MaxPrice.Request
			reqPtr = &v
		}
		if !hasPrompt && !hasCompletion && imgPtr == nil && reqPtr == nil {
			// Explicit non-nil MaxPrice struct with zero ceilings enforces free-only ($0.00).
			hasPrompt = true
			hasCompletion = true
		}
		maxPrice = &routing.PriceLimit{
			Prompt:        raw.MaxPrice.Prompt,
			Completion:    raw.MaxPrice.Completion,
			Image:         imgPtr,
			Request:       reqPtr,
			HasPrompt:     hasPrompt,
			HasCompletion: hasCompletion,
		}
	}

	var allowFallbacks *bool
	if raw.AllowFallbacks != nil {
		v := *raw.AllowFallbacks
		allowFallbacks = &v
	}

	prefs := &routing.ProviderPreferences{
		Order:                  append([]string(nil), raw.Order...),
		Only:                   append([]string(nil), raw.Only...),
		Ignore:                 append([]string(nil), raw.Ignore...),
		AllowFallbacks:         allowFallbacks,
		Sort:                   sortOrder,
		SortPartition:          sortPartition,
		ZDR:                    raw.ZDR,
		DataCollection:         dataPolicy,
		MaxPrice:               maxPrice,
		RequireParameters:      raw.RequireParameters,
		Quantizations:          append([]string(nil), raw.Quantizations...),
		PreferredMinThroughput: minThroughput,
		PreferredMaxLatency:    maxLatency,
	}
	return prefs, nil
}

func (s *ModelProxy) applyProviderPreferences(endpoints []*endpointStatus, prefs routing.ProviderPreferences) ([]*endpointStatus, error) {
	if !s.hasConfiguredProvider("vclaude") {
		prefs.Order = rewriteLegacyProviderSlugs(prefs.Order)
		prefs.Only = rewriteLegacyProviderSlugs(prefs.Only)
		prefs.Ignore = rewriteLegacyProviderSlugs(prefs.Ignore)
	}

	candidates := make([]routing.EndpointCandidate, len(endpoints))
	for i, ep := range endpoints {
		modelName := ""
		if ep.modelStatus != nil {
			modelName = ep.modelStatus.Name
		}
		inputPrice, outputPrice := 0.0, 0.0
		hasPricing := false
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(modelName)), ":free") {
			// Explicit :free tier models are always $0/$0 so openrouter/free and :free variants select them.
			inputPrice = 0
			outputPrice = 0
			hasPricing = true
		} else if pricing, err := cost.GetModelPricingForProvider(ep.endpoint.Provider(), modelName); err == nil {
			inputPrice = pricing.InputTokenPrice
			outputPrice = pricing.OutputTokenPrice
			hasPricing = true
		} else if preset, ok := compat.LookupPreset(ep.endpoint.Provider()); ok && preset.Category == compat.CategoryLocal {
			// Self-hosted local inference engines are $0/$0 free so :free variant routes cleanly to them.
			inputPrice = 0
			outputPrice = 0
			hasPricing = true
		}
		latency := ep.latency
		throughputTPS := 0.0
		if s.router != nil {
			if metrics := s.router.GetEndpointMetrics(ep.asRoutingEndpoint()); metrics != nil {
				if metrics.RecentLatency > 0 {
					latency = metrics.RecentLatency
				} else if latency <= 0 && metrics.AverageLatency > 0 {
					latency = metrics.AverageLatency
				}
				if metrics.ThroughputTPS > 0 {
					throughputTPS = metrics.ThroughputTPS
				}
			}
		}

		var supportsTools, supportsStructured, supportsVision, supportsReasoning *bool
		switch strings.ToLower(ep.endpoint.Provider()) {
		case "elevenlabs", "deepgram", "bfl":
			f := false
			supportsTools = &f
			supportsStructured = &f
			supportsVision = &f
			supportsReasoning = &f
		}

		candidates[i] = routing.EndpointCandidate{
			Index:                    i,
			Provider:                 ep.endpoint.Provider(),
			Region:                   ep.endpoint.Region(),
			ZeroDataRetention:        isEndpointZDR(ep.endpoint),
			HasPricing:               hasPricing,
			InputPricePer1M:          inputPrice,
			OutputPricePer1M:         outputPrice,
			Latency:                  latency,
			ThroughputTPS:            throughputTPS,
			Tags:                     ep.tags,
			SupportsTools:            supportsTools,
			SupportsStructuredOutput: supportsStructured,
			SupportsVision:           supportsVision,
			SupportsReasoning:        supportsReasoning,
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
	var httpErr *provider.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr != nil {
		if httpErr.IsRateLimit() || httpErr.IsClientError() {
			return false
		}
		return httpErr.StatusCode == 0 || httpErr.IsRetryable()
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
	eps, err := s.sortedEndpointsWithContext(context.Background(), desiredProvider, desiredRegion, model, nil)
	if err != nil || len(eps) == 0 {
		return eps, err
	}
	// Return shallow-cloned entries for legacy callers/tests that may mutate fields like latency.
	cloned := make([]*endpointStatus, len(eps))
	for i, ep := range eps {
		cp := *ep
		cloned[i] = &cp
	}
	return cloned, nil
}

func (s *ModelProxy) sortedEndpointsWithContext(
	ctx context.Context,
	desiredProvider string,
	desiredRegion string,
	model string,
	residencyGroup *routing.ResidencyGroup,
) ([]*endpointStatus, error) {
	eps, _, err := s.sortedEndpointsWithRouting(ctx, desiredProvider, desiredRegion, model, residencyGroup)
	return eps, err
}

func (s *ModelProxy) lookupBucketFromSnapshot(
	snap *routingSnapshot,
	rawDesiredProvider string,
	desiredProvider string,
	desiredRegion string,
	model string,
) (*routingBucket, []*endpointStatus) {
	if snap == nil {
		return nil, nil
	}

	var primary *routingBucket
	switch {
	case desiredProvider == "" && desiredRegion == "":
		primary = snap.byModel[model]
	case desiredProvider != "" && desiredRegion == "":
		primary = snap.byProvModel[provModelKey{provider: desiredProvider, model: model}]
		// Fallback match for providers hosting slash-qualified model names (e.g. "openai/gpt-oss-120b").
		if snap.hasSlashModels {
			fullModel := rawDesiredProvider + "/" + model
			if slashBucket := snap.byModel[fullModel]; slashBucket != nil && len(slashBucket.all) > 0 {
				if primary == nil || len(primary.all) == 0 {
					return slashBucket, nil
				}
				merged := make([]*endpointStatus, 0, len(primary.all)+len(slashBucket.all))
				merged = append(merged, primary.all...)
				for _, ep := range slashBucket.all {
					dup := false
					for _, existing := range primary.all {
						if existing.endpoint == ep.endpoint {
							dup = true
							break
						}
					}
					if !dup {
						merged = append(merged, ep)
					}
				}
				mb := &routingBucket{all: merged}
				sortAndFinalizeBucket(mb)
				return mb, nil
			}
		}
	default:
		primary = snap.byProvRegModel[provRegModelKey{provider: desiredProvider, region: desiredRegion, model: model}]
	}

	if primary != nil && len(primary.all) > 0 {
		return primary, nil
	}

	// Fallback match for opt-in OAuth pool endpoints (oauth-claude, oauth-codex, oauth-copilot, oauth-gemini)
	// when explicitly targeted by provider prefix even if cfg.Providers did not enumerate models under oauth-*.
	if strings.HasPrefix(desiredProvider, "oauth-") && model != "" && len(snap.oauthByProvider) > 0 {
		if oauthEPs := snap.oauthByProvider[desiredProvider]; len(oauthEPs) > 0 {
			desiredBaseRegion := baseRegionName(desiredRegion)
			out := make([]*endpointStatus, 0, len(oauthEPs))
			for _, ep := range oauthEPs {
				if desiredRegion != "" && ep.Region() != desiredRegion && baseRegionName(ep.Region()) != desiredBaseRegion {
					continue
				}
				ms := &ogem.SupportedModel{Name: model}
				prov := ep.Provider()
				reg := ep.Region()
				rk := effectiveRateKey(ms, model)
				rep := &routing.EndpointStatus{
					Endpoint:    ep,
					ModelStatus: ms,
				}
				out = append(out, &endpointStatus{
					endpoint:           ep,
					modelStatus:        ms,
					routingEP:          rep,
					defaultFingerprint: "open-gemini/" + prov + "/" + reg + "/" + model,
					rateKey:            rk,
					tpmKey:             prov + "/" + reg + "/" + rk,
				})
			}
			if len(out) > 0 {
				return nil, out
			}
		}
	}

	return nil, nil
}

// sortedEndpointsWithRouting resolves and returns pre-sorted live endpoints
// together with their aligned *routing.EndpointStatus slice using the lock-free
// routingSnapshot. The returned slices are read-only on the hot path.
func (s *ModelProxy) sortedEndpointsWithRouting(
	ctx context.Context,
	desiredProvider string,
	desiredRegion string,
	model string,
	residencyGroup *routing.ResidencyGroup,
) ([]*endpointStatus, []*routing.EndpointStatus, error) {
	snap := s.getRoutingSnapshot()

	// Ultra-fast path for direct model lookups with no provider/region pin:
	// avoids strings.TrimSpace, strings.EqualFold, and lookupBucketFromSnapshot dispatch.
	if desiredProvider == "" && desiredRegion == "" && snap != nil {
		if bucket := snap.byModel[model]; bucket != nil && len(bucket.all) > 0 &&
			residencyGroup == nil && len(routing.RequestTagsFromContext(ctx)) == 0 &&
			len(bucket.nonExclAcctSpans) == 0 && (s == nil || !s.debugLog) {
			return bucket.nonExclusive, bucket.nonExclusiveRouting, nil
		}
	}

	rawDesiredProvider := desiredProvider
	if desiredProvider != "" && strings.EqualFold(strings.TrimSpace(desiredProvider), "vclaude") && (snap == nil || !snap.hasVClaude) {
		desiredProvider = "vertex"
	}

	bucket, oauthEPs := s.lookupBucketFromSnapshot(snap, rawDesiredProvider, desiredProvider, desiredRegion, model)

	// Slow-path fallback ONLY on cache miss: handles tests that append models to
	// s.endpointStatus directly after earlier requests populated routingSnap.
	if bucket == nil && len(oauthEPs) == 0 && s != nil {
		s.mutex.RLock()
		hasLive := len(s.endpoints) > 0
		var refreshed *routingSnapshot
		if hasLive {
			refreshed = buildRoutingSnapshot(s.endpoints, s.endpointStatus)
		}
		s.mutex.RUnlock()
		if refreshed != nil {
			b2, o2 := s.lookupBucketFromSnapshot(refreshed, rawDesiredProvider, desiredProvider, desiredRegion, model)
			if b2 != nil || len(o2) > 0 {
				s.routingSnap.Store(refreshed)
				bucket = b2
				oauthEPs = o2
			}
		}
	}

	if bucket == nil && len(oauthEPs) == 0 {
		return nil, nil, nil
	}

	reqTags := routing.RequestTagsFromContext(ctx)

	var (
		endpoints  []*endpointStatus
		routingEPs []*routing.EndpointStatus
	)

	if bucket != nil {
		// Fast path (no residency group, no request tags): zero filtering, zero sorting,
		// and zero allocations unless multi-account #acct-N round-robin spans exist.
		if residencyGroup == nil && len(reqTags) == 0 {
			endpoints = bucket.nonExclusive
			routingEPs = bucket.nonExclusiveRouting
			if len(bucket.nonExclAcctSpans) > 0 {
				endpoints, routingEPs = s.rotateMultiAccountSpans(endpoints, routingEPs, bucket.nonExclAcctSpans)
			}
		} else {
			baseEPs := bucket.all
			baseREPs := bucket.allRouting
			if len(bucket.acctSpans) > 0 {
				baseEPs, baseREPs = s.rotateMultiAccountSpans(baseEPs, baseREPs, bucket.acctSpans)
			}

			var filtered []*routing.EndpointStatus
			if residencyGroup != nil {
				filtered = residencyGroup.FilterEndpoints(baseREPs)
				if len(reqTags) > 0 {
					filtered = routing.FilterByTags(filtered, reqTags)
				}
			} else {
				filtered = routing.FilterByTags(baseREPs, reqTags)
			}

			if len(filtered) > 0 {
				endpoints = make([]*endpointStatus, 0, len(filtered))
				routingEPs = filtered
				// Preserve exact order of filtered while mapping back to *endpointStatus.
				if len(baseEPs) == len(baseREPs) {
					cursor := 0
					for _, rep := range filtered {
						matched := false
						for j := cursor; j < len(baseREPs); j++ {
							if baseREPs[j] == rep {
								endpoints = append(endpoints, baseEPs[j])
								cursor = j + 1
								matched = true
								break
							}
						}
						if !matched {
							for j := 0; j < cursor && j < len(baseREPs); j++ {
								if baseREPs[j] == rep {
									endpoints = append(endpoints, baseEPs[j])
									break
								}
							}
						}
					}
				}
			}
		}
	} else {
		// OAuth pool fallback endpoints.
		endpoints = oauthEPs
		routingEPs = make([]*routing.EndpointStatus, len(endpoints))
		for i, ep := range endpoints {
			routingEPs[i] = ep.asRoutingEndpoint()
		}
		if residencyGroup != nil || len(reqTags) > 0 {
			var filtered []*routing.EndpointStatus
			if residencyGroup != nil {
				filtered = residencyGroup.FilterEndpoints(routingEPs)
				if len(reqTags) > 0 {
					filtered = routing.FilterByTags(filtered, reqTags)
				}
			} else {
				filtered = routing.FilterByTags(routingEPs, reqTags)
			}
			rebuilt := make([]*endpointStatus, 0, len(filtered))
			for _, rep := range filtered {
				for i, origREP := range routingEPs {
					if origREP == rep {
						rebuilt = append(rebuilt, endpoints[i])
						break
					}
				}
			}
			endpoints = rebuilt
			routingEPs = filtered
		}
		if len(endpoints) > 1 {
			sort.SliceStable(endpoints, func(i, j int) bool {
				if endpoints[i].latency != endpoints[j].latency {
					return endpoints[i].latency < endpoints[j].latency
				}
				pi, pj := endpoints[i].endpoint.Provider(), endpoints[j].endpoint.Provider()
				if pi != pj {
					return pi < pj
				}
				return baseRegionName(endpoints[i].endpoint.Region()) < baseRegionName(endpoints[j].endpoint.Region())
			})
			for i, ep := range endpoints {
				routingEPs[i] = ep.asRoutingEndpoint()
			}
		}
	}

	if s != nil && s.debugLog && s.logger != nil {
		s.logger.Debugw("Selected endpoint", "endpoints", array.Map(endpoints, func(e *endpointStatus) string {
			return fmt.Sprintf("%s/%s/%s", e.endpoint.Provider(), e.endpoint.Region(), e.modelStatus.Name)
		}), "model", model)
	}
	return endpoints, routingEPs, nil
}

// prioritizeSessionAffinity promotes the sticky endpoint selected by the router's
// SessionAffinityRouter to the front of endpoints while preserving all remaining
// compliant endpoints as failover backups.
func (s *ModelProxy) prioritizeSessionAffinity(
	ctx context.Context,
	endpoints []*endpointStatus,
	model string,
	chatReq *openai.ChatCompletionRequest,
) []*endpointStatus {
	if s == nil || s.router == nil || len(endpoints) <= 1 {
		return endpoints
	}
	affCfg := s.sessionAffinityConfig()
	if affCfg == nil || !affCfg.Enabled {
		return endpoints
	}
	sid := routing.SessionIDFromContext(ctx)
	if sid == "" && chatReq != nil && chatReq.User != nil && affCfg.FallbackToUser {
		sid = strings.TrimSpace(*chatReq.User)
	}
	if sid == "" {
		return endpoints
	}

	routingEPs := make([]*routing.EndpointStatus, len(endpoints))
	for i, ep := range endpoints {
		routingEPs[i] = ep.asRoutingEndpoint()
	}
	sticky, ok := s.router.SelectWithSessionAffinity(ctx, routingEPs, model, sid)
	if !ok || sticky == nil {
		return endpoints
	}

	for i, ep := range endpoints {
		if ep.endpoint == sticky.Endpoint {
			if i == 0 {
				return endpoints
			}
			reordered := make([]*endpointStatus, 0, len(endpoints))
			reordered = append(reordered, ep)
			reordered = append(reordered, endpoints[:i]...)
			reordered = append(reordered, endpoints[i+1:]...)
			return reordered
		}
	}
	return endpoints
}

// intelligentRouteRequestWithResidency uses the advanced router to select the best endpoint
// while enforcing any active data-residency group constraint.
// Returns (selectedEndpoint, allEndpoints, routerSelected, error).
// When routerSelected is true, the caller MUST ensure either router.RecordRequestResult
// or router.ReleaseConnection is invoked for selectedEndpoint so ActiveConnections never leaks.
func (s *ModelProxy) intelligentRouteRequestWithResidency(
	ctx context.Context,
	desiredProvider string,
	desiredRegion string,
	model string,
	request *openai.ChatCompletionRequest,
	residencyGroup *routing.ResidencyGroup,
) (*endpointStatus, []*endpointStatus, bool, error) {
	allEndpoints, routingEndpoints, err := s.sortedEndpointsWithRouting(ctx, desiredProvider, desiredRegion, model, residencyGroup)
	if err != nil || len(allEndpoints) == 0 {
		return nil, allEndpoints, false, fmt.Errorf("no available endpoints")
	}

	if s.router == nil {
		return allEndpoints[0], allEndpoints, false, nil
	}

	// When routing a residency group, preserve the group name on a shallow copy of request
	// so Router.RouteRequest recognizes residencyMatched and permits exclusive residency endpoints.
	routeReq := request
	if residencyGroup != nil && residencyGroup.Name != "" {
		if request != nil {
			cp := *request
			cp.Model = residencyGroup.Name
			routeReq = &cp
		} else {
			routeReq = &openai.ChatCompletionRequest{Model: residencyGroup.Name}
		}
	}

	selectedEndpoint, err := s.router.RouteRequest(ctx, routingEndpoints, routeReq)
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

func (s *ModelProxy) hasLiveConfiguredModel(model string) bool {
	if s == nil || strings.TrimSpace(model) == "" {
		return false
	}
	if snap := s.getRoutingSnapshot(); snap != nil {
		_, found := snap.liveModels[model]
		return found
	}
	return false
}

func (s *ModelProxy) resolveModelAlias(model string) string {
	aliases := s.getModelAliases()
	if aliases == nil {
		return model
	}
	resolved, _ := aliases.Resolve(model)
	return resolved
}

func hasProviderPreferences(prefs routing.ProviderPreferences) bool {
	return len(prefs.Order) > 0 ||
		len(prefs.Only) > 0 ||
		len(prefs.Ignore) > 0 ||
		prefs.AllowFallbacks != nil ||
		prefs.Sort != routing.SortDefault ||
		prefs.SortPartition != routing.SortPartitionDefault ||
		prefs.ZDR ||
		prefs.DataCollection != routing.DataPolicyDefault ||
		prefs.MaxPrice != nil ||
		prefs.RequireParameters ||
		len(prefs.Quantizations) > 0 ||
		prefs.PreferredMinThroughput != nil ||
		prefs.PreferredMaxLatency != nil
}

func providerPrefsToOpenAI(prefs *routing.ProviderPreferences) *openai.ProviderRoutingPrefs {
	if prefs == nil || !hasProviderPreferences(*prefs) {
		return nil
	}
	out := &openai.ProviderRoutingPrefs{
		Order:                  append([]string(nil), prefs.Order...),
		Only:                   append([]string(nil), prefs.Only...),
		Ignore:                 append([]string(nil), prefs.Ignore...),
		RequireParameters:      prefs.RequireParameters,
		Sort:                   prefs.Sort.String(),
		SortPartition:          prefs.SortPartition.String(),
		ZDR:                    prefs.ZDR,
		DataCollection:         prefs.DataCollection.String(),
		Quantizations:          append([]string(nil), prefs.Quantizations...),
		PreferredMinThroughput: convertRoutingPercentileThreshold(prefs.PreferredMinThroughput),
		PreferredMaxLatency:    convertRoutingPercentileThreshold(prefs.PreferredMaxLatency),
	}
	if prefs.AllowFallbacks != nil {
		v := *prefs.AllowFallbacks
		out.AllowFallbacks = &v
	}
	if prefs.MaxPrice != nil {
		mp := &openai.ProviderMaxPrice{
			Prompt:     prefs.MaxPrice.Prompt,
			Completion: prefs.MaxPrice.Completion,
		}
		if prefs.MaxPrice.Image != nil {
			mp.Image = *prefs.MaxPrice.Image
		}
		if prefs.MaxPrice.Request != nil {
			mp.Request = *prefs.MaxPrice.Request
		}
		out.MaxPrice = mp
	}
	return out
}

func cloneOpenAIPercentileThreshold(src *openai.PercentileThreshold) *openai.PercentileThreshold {
	if src == nil {
		return nil
	}
	return &openai.PercentileThreshold{
		Value: cloneFloat64Ptr(src.Value),
		P50:   cloneFloat64Ptr(src.P50),
		P75:   cloneFloat64Ptr(src.P75),
		P90:   cloneFloat64Ptr(src.P90),
		P99:   cloneFloat64Ptr(src.P99),
	}
}

func requiredCapabilitiesForChat(req *openai.ChatCompletionRequest) *routing.RequiredCapabilities {
	if req == nil {
		return nil
	}
	caps := &routing.RequiredCapabilities{
		Tools:            len(req.Tools) > 0 || len(req.Functions) > 0,
		StructuredOutput: req.ResponseFormat != nil && strings.EqualFold(strings.TrimSpace(req.ResponseFormat.Type), "json_schema"),
	}
	if req.ReasoningEffort != nil && strings.TrimSpace(*req.ReasoningEffort) != "" && !strings.EqualFold(strings.TrimSpace(*req.ReasoningEffort), "none") {
		caps.Reasoning = true
	}
	if req.Thinking != nil && !strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "disabled") {
		caps.Reasoning = true
	}
	if req.Reasoning != nil {
		if req.Reasoning.Enabled != nil && *req.Reasoning.Enabled {
			caps.Reasoning = true
		}
		if strings.TrimSpace(req.Reasoning.Effort) != "" && !strings.EqualFold(strings.TrimSpace(req.Reasoning.Effort), "none") {
			caps.Reasoning = true
		}
		if req.Reasoning.MaxTokens != nil && *req.Reasoning.MaxTokens > 0 {
			caps.Reasoning = true
		}
	}
	for _, msg := range req.Messages {
		if msg.Content == nil {
			continue
		}
		for _, part := range msg.Content.Parts {
			pt := strings.ToLower(strings.TrimSpace(part.Type))
			if part.GetImageURL() != nil || pt == "image_url" || pt == "image" {
				caps.Vision = true
				break
			}
		}
		if caps.Vision {
			break
		}
	}
	if !caps.Tools && !caps.StructuredOutput && !caps.Vision && !caps.Reasoning {
		return nil
	}
	return caps
}

// resolveFallbackModels resolves aliases, @preset/<slug> expansions, and variant
// suffixes (:nitro, :floor, :free, :thinking, :online, :exacto) for each fallback
// candidate in models[], preserving order and deduplicating against primaryModel.
func (s *ModelProxy) resolveFallbackModels(rawModels []string, primaryModel string) []string {
	if len(rawModels) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawModels)+1)
	if p := strings.TrimSpace(primaryModel); p != "" {
		seen[p] = struct{}{}
	}
	out := make([]string, 0, len(rawModels))
	addResolved := func(candidate string) {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" || routing.IsAutoModel(trimmed) || routing.IsFreeAutoModel(trimmed) {
			return
		}
		resolved := s.resolveModelAlias(trimmed)
		v := routing.ParseModelVariant(resolved)
		if v.Variant != routing.VariantNone && v.Variant != routing.VariantPreset && v.Valid() {
			resolved = v.BaseModel
		}
		if resolved == "" || routing.IsAutoModel(resolved) || routing.IsFreeAutoModel(resolved) {
			return
		}
		if _, dup := seen[resolved]; dup {
			return
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}

	for _, raw := range rawModels {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		resolved := s.resolveModelAlias(trimmed)
		v := routing.ParseModelVariant(resolved)
		if v.Variant == routing.VariantPreset && v.Valid() {
			if preset, ok := s.getPresets().Lookup(v.PresetSlug); ok {
				if pm := strings.TrimSpace(preset.Model); pm != "" {
					addResolved(pm)
				}
				for _, extra := range preset.Models {
					addResolved(extra)
				}
			}
			continue
		}
		addResolved(resolved)
	}
	return out
}

func hasSystemMessage(msgs []openai.Message) bool {
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "system") || strings.EqualFold(m.Role, "developer") {
			return true
		}
	}
	return false
}

func appendUniqueModels(existing, extra []string, primaryModel string) []string {
	seen := make(map[string]struct{}, len(existing)+len(extra)+1)
	if p := strings.TrimSpace(primaryModel); p != "" {
		seen[p] = struct{}{}
	}
	out := make([]string, 0, len(existing)+len(extra))
	for _, m := range existing {
		if t := strings.TrimSpace(m); t != "" {
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	for _, m := range extra {
		if t := strings.TrimSpace(m); t != "" {
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	return out
}

// resolveInboundChatRequest resolves CLIProxyAPI-style model aliases, OpenRouter
// @preset/<slug> presets, and OpenRouter model variant suffixes (:nitro, :floor,
// :free, :thinking, :online) without mutating req.
func (s *ModelProxy) resolveInboundChatRequest(req *openai.ChatCompletionRequest) (*openai.ChatCompletionRequest, error) {
	resolved, _, err := s.resolveInboundChatRequestDetailed(req)
	return resolved, err
}

func (s *ModelProxy) resolveInboundChatRequestDetailed(req *openai.ChatCompletionRequest) (*openai.ChatCompletionRequest, routing.VariantKind, error) {
	if req == nil {
		return nil, routing.VariantNone, BadRequestError{fmt.Errorf("request is required")}
	}

	// Zero-allocation fast path for the 99% common case: direct model name with
	// no fallback list, transforms, plugins, provider prefs, reasoning override,
	// alias rewrite, inline thinking suffix, preset, or variant suffix.
	if len(req.Models) == 0 && len(req.Transforms) == 0 && len(req.Plugins) == 0 && req.Provider == nil && req.Reasoning == nil {
		rawModel := req.Model
		model := strings.TrimSpace(rawModel)
		if model == "" {
			return nil, routing.VariantNone, BadRequestError{fmt.Errorf("model is required")}
		}
		aliasMatched := false
		if aliases := s.getModelAliases(); aliases != nil {
			if resolved, matched := aliases.Resolve(model); matched {
				model = resolved
				aliasMatched = true
			}
		}
		if !aliasMatched && model == rawModel {
			if _, _, _, thinkMatched := routing.ParseThinkingSuffix(model); !thinkMatched {
				var v routing.ParsedModelVariant
				if _, isResidency := s.resolveResidencyGroup(model); !isResidency {
					v = routing.ParseModelVariant(model)
				}
				if v.Variant == routing.VariantNone {
					return req, routing.VariantNone, nil
				}
			}
		}
	}

	out := *req
	if len(req.Models) > 0 {
		out.Models = append([]string(nil), req.Models...)
	}
	if strings.TrimSpace(out.Model) == "" && len(out.Models) > 0 {
		for i, candidate := range out.Models {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				out.Model = trimmed
				out.Models = append([]string(nil), out.Models[i+1:]...)
				break
			}
		}
	}
	if strings.TrimSpace(out.Model) == "" {
		return nil, routing.VariantNone, BadRequestError{fmt.Errorf("model is required")}
	}
	if len(req.Transforms) > 0 {
		out.Transforms = append([]string(nil), req.Transforms...)
	}
	if len(req.Plugins) > 0 {
		out.Plugins = append([]openai.OpenRouterPlugin(nil), req.Plugins...)
	}
	if req.Provider != nil {
		pCopy := *req.Provider
		pCopy.Order = append([]string(nil), req.Provider.Order...)
		pCopy.Only = append([]string(nil), req.Provider.Only...)
		pCopy.Ignore = append([]string(nil), req.Provider.Ignore...)
		pCopy.Quantizations = append([]string(nil), req.Provider.Quantizations...)
		if req.Provider.AllowFallbacks != nil {
			v := *req.Provider.AllowFallbacks
			pCopy.AllowFallbacks = &v
		}
		if req.Provider.MaxPrice != nil {
			mp := *req.Provider.MaxPrice
			pCopy.MaxPrice = &mp
		}
		pCopy.PreferredMinThroughput = cloneOpenAIPercentileThreshold(req.Provider.PreferredMinThroughput)
		pCopy.PreferredMaxLatency = cloneOpenAIPercentileThreshold(req.Provider.PreferredMaxLatency)
		out.Provider = &pCopy
	}

	// Apply OpenRouter unified reasoning config (effort, max_tokens, enabled).
	if out.Reasoning != nil {
		if out.Reasoning.Enabled != nil && !*out.Reasoning.Enabled {
			out.ReasoningEffort = nil
			out.Thinking = &openai.ThinkingConfig{Type: "disabled"}
		} else {
			if effort := strings.TrimSpace(out.Reasoning.Effort); effort != "" && out.ReasoningEffort == nil {
				out.ReasoningEffort = &effort
			}
			if out.Reasoning.MaxTokens != nil && *out.Reasoning.MaxTokens > 0 && out.Thinking == nil {
				budget := *out.Reasoning.MaxTokens
				out.Thinking = &openai.ThinkingConfig{
					Type:         "enabled",
					BudgetTokens: &budget,
				}
			}
			if out.Reasoning.Enabled != nil && *out.Reasoning.Enabled && out.ReasoningEffort == nil && out.Thinking == nil {
				effort := "medium"
				out.ReasoningEffort = &effort
			}
		}
	}

	// Apply OpenRouter plugins ("web" -> web_search_options, "context-compression" -> middle-out).
	for _, plugin := range out.Plugins {
		if plugin.Enabled != nil && !*plugin.Enabled {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(plugin.ID)) {
		case "web":
			if out.WebSearchOptions == nil {
				out.WebSearchOptions = &openai.WebSearchOptions{}
			}
		case "context-compression":
			if !hasMiddleOutTransform(out.Transforms) {
				out.Transforms = append(out.Transforms, "middle-out")
			}
		}
	}

	// 1. Apply single-hop CLIProxyAPI-style model alias resolution.
	model := strings.TrimSpace(out.Model)
	if aliases := s.getModelAliases(); aliases != nil {
		if resolved, matched := aliases.Resolve(model); matched {
			model = resolved
		}
	}

	// 1b. Parse inline thinking/reasoning suffixes (e.g., claude-sonnet-4-6(high), claude-opus-4-6(16384), :thinking).
	if baseModel, effort, budgetTokens, matched := routing.ParseThinkingSuffix(model); matched {
		model = baseModel
		if effort != "" && out.ReasoningEffort == nil {
			eff := effort
			out.ReasoningEffort = &eff
		}
		if budgetTokens != nil && out.Thinking == nil {
			if *budgetTokens == 0 {
				out.Thinking = &openai.ThinkingConfig{Type: "disabled"}
			} else {
				b := clampInt32(int64(*budgetTokens))
				out.Thinking = &openai.ThinkingConfig{
					Type:         "enabled",
					BudgetTokens: &b,
				}
			}
		}
	}
	out.Model = model

	// 2. Parse OpenRouter model variant suffix or @preset/<slug> (unless model matches a registered residency group verbatim).
	var v routing.ParsedModelVariant
	if _, isResidency := s.resolveResidencyGroup(model); !isResidency {
		v = routing.ParseModelVariant(model)
	}

	// 3. Expand @preset/<slug> (fail-closed 400 on invalid slug, 404 on unknown preset).
	if v.Variant == routing.VariantPreset {
		if !v.Valid() {
			return nil, routing.VariantNone, BadRequestError{fmt.Errorf("invalid preset identifier %q", model)}
		}
		preset, ok := s.getPresets().Lookup(v.PresetSlug)
		if !ok {
			return nil, routing.VariantNone, NotFoundError{fmt.Errorf("%w: %s", ErrPresetNotFound, v.PresetSlug)}
		}

		presetModel := strings.TrimSpace(preset.Model)
		if presetModel == "" && len(preset.Models) > 0 {
			presetModel = strings.TrimSpace(preset.Models[0])
		}
		if presetModel == "" {
			return nil, routing.VariantNone, BadRequestError{fmt.Errorf("preset %q does not define a model", v.PresetSlug)}
		}
		if aliases := s.getModelAliases(); aliases != nil {
			if resolved, matched := aliases.Resolve(presetModel); matched {
				presetModel = resolved
			}
		}
		out.Model = presetModel
		out.Models = appendUniqueModels(out.Models, preset.Models, presetModel)

		if sysPrompt := strings.TrimSpace(preset.SystemPrompt); sysPrompt != "" && !hasSystemMessage(out.Messages) {
			sysCopy := sysPrompt
			msgs := make([]openai.Message, 0, len(out.Messages)+1)
			msgs = append(msgs, openai.Message{
				Role: "system",
				Content: &openai.MessageContent{
					String: &sysCopy,
				},
			})
			msgs = append(msgs, out.Messages...)
			out.Messages = msgs
		}
		if out.Temperature == nil && preset.Temperature != nil {
			t := *preset.Temperature
			out.Temperature = &t
		}
		if out.MaxTokens == nil && out.MaxCompletionTokens == nil && preset.MaxTokens != nil {
			mt := *preset.MaxTokens
			out.MaxTokens = &mt
		}
		if out.ReasoningEffort == nil && strings.TrimSpace(preset.ReasoningEffort) != "" {
			re := strings.TrimSpace(preset.ReasoningEffort)
			out.ReasoningEffort = &re
		}
		if len(out.Transforms) == 0 && len(preset.Transforms) > 0 {
			out.Transforms = append([]string(nil), preset.Transforms...)
		}
		if out.Provider == nil && preset.Provider != nil {
			out.Provider = providerPrefsToOpenAI(preset.Provider)
		}

		// Re-parse the preset's target model in case it carries a suffix variant (:floor, :nitro, etc.).
		// Disallow nested @preset->@preset references (fail closed, prevents cycles).
		v = routing.ParseModelVariant(out.Model)
		if v.Variant == routing.VariantPreset {
			return nil, routing.VariantNone, BadRequestError{fmt.Errorf("nested preset reference in preset %q is not supported", preset.Name)}
		}
	}

	// 4. Apply OpenRouter variant suffixes (:nitro, :floor, :free, :thinking, :online).
	resolvedVariant := v.Variant
	if v.Variant != routing.VariantNone {
		if !v.Valid() {
			return nil, routing.VariantNone, BadRequestError{fmt.Errorf("invalid model variant %q", out.Model)}
		}
		out.Model = v.BaseModel

		var currentPrefs routing.ProviderPreferences
		if out.Provider != nil {
			parsedPrefs, err := parseProviderPreferences(out.Provider)
			if err != nil {
				return nil, routing.VariantNone, err
			}
			if parsedPrefs != nil {
				currentPrefs = *parsedPrefs
			}
		}
		mergedPrefs := routing.ApplyVariantToPreferences(v.Variant, currentPrefs)
		if hasProviderPreferences(mergedPrefs) {
			out.Provider = providerPrefsToOpenAI(&mergedPrefs)
		}

		if v.Variant == routing.VariantThinking && out.ReasoningEffort == nil {
			if effort := routing.VariantReasoningEffort(v.Variant); effort != "" {
				out.ReasoningEffort = &effort
			}
		}

		if v.Variant == routing.VariantOnline {
			if out.WebSearchOptions == nil {
				out.WebSearchOptions = &openai.WebSearchOptions{}
			}
			onlineCandidates := routing.OnlinePreferredModels()
			availableOnline := make([]string, 0, len(onlineCandidates))
			baseIsOnline := false
			for _, candidate := range onlineCandidates {
				if strings.EqualFold(candidate, v.BaseModel) {
					baseIsOnline = true
				}
				if s.hasLiveConfiguredModel(candidate) {
					availableOnline = append(availableOnline, candidate)
				}
			}
			if len(availableOnline) > 0 && !baseIsOnline {
				out.Model = availableOnline[0]
				fallbacks := make([]string, 0, len(availableOnline))
				fallbacks = append(fallbacks, availableOnline[1:]...)
				fallbacks = append(fallbacks, v.BaseModel)
				out.Models = appendUniqueModels(fallbacks, out.Models, out.Model)
			} else if len(availableOnline) > 1 && baseIsOnline {
				out.Models = appendUniqueModels(out.Models, availableOnline, out.Model)
			}
		}
	}

	return &out, resolvedVariant, nil
}

func (s *ModelProxy) setEndpointPingHealth(providerName, region string, healthy bool) {
	key := providerName + "/" + region
	s.mutex.Lock()
	if s.pingUnhealthy == nil {
		s.pingUnhealthy = make(map[string]bool)
	}
	if healthy {
		delete(s.pingUnhealthy, key)
	} else {
		s.pingUnhealthy[key] = true
	}
	s.mutex.Unlock()
}

func (s *ModelProxy) pingAllEndpoints(ctx context.Context) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		if ctx.Err() != nil {
			return
		}
		latency, err := endpoint.Ping(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.setEndpointPingHealth(endpoint.Provider(), endpoint.Region(), false)
			}
			if s.logger != nil {
				s.logger.Warnw("Failed to ping endpoint", "provider", endpoint.Provider(), "region", endpoint.Region(), "error", err)
			}
			continue
		}
		s.setEndpointPingHealth(endpoint.Provider(), endpoint.Region(), true)
		s.updateEndpointStatus(endpoint.Provider(), endpoint.Region(), latency)
	}
}

func (s *ModelProxy) updateEndpointStatus(providerName string, region string, latency time.Duration) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	baseReg := baseRegionName(region)
	if err := s.endpointStatus.Update(providerName, baseReg, func(regionStatus *ogem.RegionStatus) error {
		regionStatus.Latency = latency
		regionStatus.LastChecked = time.Now()
		return nil
	}); err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to update endpoint status", "provider", providerName, "region", region, "error", err)
		}
		return
	}
	if s.routingSnap.Load() != nil {
		s.rebuildRoutingSnapshotLocked()
	}
}

const (
	defaultRateLimitCooldown = 1 * time.Minute
	minRateLimitCooldown     = 1 * time.Second
	maxRateLimitCooldown     = 5 * time.Minute
)

func clampRateLimitCooldown(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return defaultRateLimitCooldown
	}
	if retryAfter < minRateLimitCooldown {
		return minRateLimitCooldown
	}
	if retryAfter > maxRateLimitCooldown {
		return maxRateLimitCooldown
	}
	return retryAfter
}

func (s *ModelProxy) disableRateLimitedEndpoint(ctx context.Context, endpoint *endpointStatus, modelOrAlias string) {
	s.disableRateLimitedEndpointFor(ctx, endpoint, modelOrAlias, 0)
}

func (s *ModelProxy) disableRateLimitedEndpointFor(ctx context.Context, endpoint *endpointStatus, modelOrAlias string, retryAfter time.Duration) {
	if endpoint == nil {
		return
	}
	cooldown := clampRateLimitCooldown(retryAfter)
	if s.stateManager == nil {
		return
	}
	if err := s.stateManager.Disable(ctx, endpoint.endpoint.Provider(), endpoint.endpoint.Region(), modelOrAlias, cooldown); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to disable rate-limited endpoint",
			"error", err,
			"provider", endpoint.endpoint.Provider(),
			"region", endpoint.endpoint.Region(),
			"model", modelOrAlias,
			"cooldown", cooldown,
		)
	}
}

func requestInterval(modelStatus *ogem.SupportedModel) time.Duration {
	if modelStatus == nil || modelStatus.MaxRequestsPerMinute <= 0 {
		return 0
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

// classifyRateLimitError determines whether err is a verified upstream rate-limit
// or throttling error, returning any parsed Retry-After duration.
// Non-rate-limit HTTP 4xx errors (such as 400 context_length_exceeded) are NEVER
// misclassified as rate limits.
func classifyRateLimitError(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	if retryAfter, ok := provider.IsRateLimitError(err); ok {
		return retryAfter, true
	}
	// If err is a typed HTTPStatusError that did NOT pass IsRateLimit(), trust it
	// and never fall through to string matching (e.g., 400 context_length_exceeded).
	var httpErr *provider.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr != nil {
		return 0, false
	}

	lowered := strings.ToLower(err.Error())
	if strings.Contains(lowered, "resource_exhausted") ||
		strings.Contains(lowered, "throttlingexception") ||
		strings.Contains(lowered, "throttling_exception") ||
		strings.Contains(lowered, "rate_limit_exceeded") ||
		strings.Contains(lowered, "rate_limit_error") ||
		strings.Contains(lowered, "overloaded_error") ||
		strings.Contains(lowered, "too many requests") ||
		strings.Contains(lowered, "status 429") ||
		strings.Contains(lowered, "status code: 429") ||
		strings.Contains(lowered, "http 429") {
		return 0, true
	}
	return 0, false
}

func isRateLimitError(err error) bool {
	_, ok := classifyRateLimitError(err)
	return ok
}

func isVertexClaudeModelName(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	name = strings.TrimPrefix(name, "publishers/anthropic/models/")
	name = strings.TrimPrefix(name, "anthropic/")
	return strings.HasPrefix(name, "claude-") || strings.HasPrefix(name, "claude_") || name == "claude"
}

// isNativeGeminiEndpoint reports whether ep is a Google Gemini native backend
// capable of enforcing Google safetySettings categories directly.
func isNativeGeminiEndpoint(ep *endpointStatus) bool {
	if ep == nil || ep.endpoint == nil {
		return false
	}
	switch ep.endpoint.Provider() {
	case "studio":
		return true
	case "vertex":
		if ep.modelStatus != nil && isVertexClaudeModelName(ep.modelStatus.Name) {
			return false
		}
		return true
	default:
		return false
	}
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
