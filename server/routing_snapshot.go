package server

import (
	"net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/oauthpool"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/tenancy"
)

type provBaseRegKey struct {
	provider   string
	baseRegion string
}

type provModelKey struct {
	provider string
	model    string
}

type provRegModelKey struct {
	provider string
	region   string
	model    string
}

type exactModelKey struct {
	provider string
	region   string
	model    string
}

type acctSpan struct {
	start  int
	length int
}

// routingBucket holds pre-sorted, pre-indexed live endpoints for a single routing
// lookup key. Slices stored inside routingBucket are immutable after build.
type routingBucket struct {
	all                 []*endpointStatus
	allRouting          []*routing.EndpointStatus
	nonExclusive        []*endpointStatus
	nonExclusiveRouting []*routing.EndpointStatus
	acctSpans           []acctSpan
	nonExclAcctSpans    []acctSpan
	hasExclusive        bool
}

// routingSnapshot is an immutable, lock-free read index over live ModelProxy
// endpoints and configured provider status. It is rebuilt only on startup,
// Reload(), RegisterCustomEndpoint(), or updateEndpointStatus().
type routingSnapshot struct {
	endpointCount       int
	byModel             map[string]*routingBucket
	byProvModel         map[provModelKey]*routingBucket
	byProvRegModel      map[provRegModelKey]*routingBucket
	exactModels         map[exactModelKey]struct{}
	liveModels          map[string]struct{}
	configuredProviders map[string]struct{}
	oauthByProvider     map[string][]provider.AiEndpoint
	hasVClaude          bool
	hasSlashModels      bool
}

// runtimeSnapshot holds read-mostly subsystem pointers and config flags swapped
// atomically on startup, Reload(), and setter mutations so hot-path requests
// read them without acquiring ModelProxy.mutex.RLock().
type runtimeSnapshot struct {
	reloaded                    bool
	cfg                         *config.Config
	requestTimeout              time.Duration
	fallbackModels              map[string][]string
	modelAliases                *routing.ModelAliasResolver
	presets                     *routing.PresetRegistry
	residencyGroups             *routing.ResidencyRegistry
	usageCallback               *billing.CallbackDispatcher
	alertMonitor                *alerting.Monitor
	vertexBatch                 *vertex.VertexBatchClient
	passthrough                 *passthroughRouter
	authGate                    *auth.Gate
	oidcAuth                    *auth.OIDCAuthenticator
	jwtManager                  *auth.JWTManager
	guardrails                  *guardrails.Pipeline
	policyRouter                *guardrails.PolicyRouter
	hasGuardrailPolicies        bool
	mcpGateway                  *mcp.Gateway
	realtimeProxy               *protocol.RealtimeProxy
	responsesWSProxy            *protocol.ResponsesWSProxy
	tenantManager               *tenancy.TenantManager
	securityManager             *security.SecurityManager
	piiMasker                   *security.PIIMasker
	enablePIIMasking            bool
	enableStreamPIIRedaction    bool
	rateLimiter                 *security.AdvancedRateLimiter
	tokenRateLimiter            *security.AdvancedRateLimiter
	cacheManager                *cache.CacheManager
	cacheEnabled                bool
	encryptor                   *security.FieldEncryptor
	fallbackPolicy              *routing.FallbackPolicy
	errorClassifier             *routing.ErrorClassifier
	payloadEngine               *payload.Engine
	payloadEngineEnabled        bool
	requestSpool                *diagnostics.RequestSpool
	requestSpoolEnabled         bool
	remotePricingSyncer         *cost.RemotePricingSyncer
	gcpBillingSyncer            *cost.GCPBillingSyncer
	oauthPool                   *oauthpool.Pool
	oauthEndpoints              []provider.AiEndpoint
	auditLogger                 *security.AuditLogger
	sessionAffinityCfg          *routing.SessionAffinityConfig
	callerIDHeaders             []string
	callerIDHeadersCanon        []string
	billingMetadataHeader       string
	billingMetadataHeadersCanon []string
	keepaliveCfg                *protocol.KeepaliveConfig
	streamBootstrapCfg          protocol.BootstrapBufferConfig
	streamBootstrapEnabled      bool
}

func toLowerASCIIFast(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			return strings.ToLower(s)
		}
		if c >= 0x80 {
			return strings.ToLower(s)
		}
	}
	return s
}

func isExclusiveTagList(tags []string) bool {
	for _, t := range tags {
		norm := toLowerASCIIFast(strings.TrimSpace(t))
		if norm == routing.TagExclusive || norm == routing.TagResidencyOnly {
			return true
		}
	}
	return false
}

func endpointStatusIsExclusive(ep *endpointStatus) bool {
	if ep == nil {
		return false
	}
	if isExclusiveTagList(ep.tags) {
		return true
	}
	if ep.modelStatus != nil && isExclusiveTagList(ep.modelStatus.Tags) {
		return true
	}
	return false
}

func computeMultiAccountSpans(eps []*endpointStatus) []acctSpan {
	if len(eps) <= 1 {
		return nil
	}
	var spans []acctSpan
	i := 0
	for i < len(eps) {
		pi := eps[i].endpoint.Provider()
		bi := baseRegionName(eps[i].endpoint.Region())
		j := i + 1
		for j < len(eps) && eps[j].endpoint.Provider() == pi && baseRegionName(eps[j].endpoint.Region()) == bi {
			j++
		}
		if j-i > 1 {
			spans = append(spans, acctSpan{start: i, length: j - i})
		}
		i = j
	}
	return spans
}

func sortAndFinalizeBucket(b *routingBucket) {
	if b == nil || len(b.all) == 0 {
		return
	}
	if len(b.all) > 1 {
		sort.SliceStable(b.all, func(i, j int) bool {
			if b.all[i].latency != b.all[j].latency {
				return b.all[i].latency < b.all[j].latency
			}
			pi, pj := b.all[i].endpoint.Provider(), b.all[j].endpoint.Provider()
			if pi != pj {
				return pi < pj
			}
			return baseRegionName(b.all[i].endpoint.Region()) < baseRegionName(b.all[j].endpoint.Region())
		})
	}

	b.allRouting = make([]*routing.EndpointStatus, len(b.all))
	hasExcl := false
	for i, ep := range b.all {
		b.allRouting[i] = ep.routingEP
		if !hasExcl && endpointStatusIsExclusive(ep) {
			hasExcl = true
		}
	}
	b.acctSpans = computeMultiAccountSpans(b.all)
	b.hasExclusive = hasExcl

	if !hasExcl {
		b.nonExclusive = b.all
		b.nonExclusiveRouting = b.allRouting
		b.nonExclAcctSpans = b.acctSpans
		return
	}

	b.nonExclusive = make([]*endpointStatus, 0, len(b.all))
	b.nonExclusiveRouting = make([]*routing.EndpointStatus, 0, len(b.all))
	for i, ep := range b.all {
		if !endpointStatusIsExclusive(ep) {
			b.nonExclusive = append(b.nonExclusive, ep)
			b.nonExclusiveRouting = append(b.nonExclusiveRouting, b.allRouting[i])
		}
	}
	b.nonExclAcctSpans = computeMultiAccountSpans(b.nonExclusive)
}

func buildRoutingSnapshot(endpoints []provider.AiEndpoint, status ogem.ProvidersStatus) *routingSnapshot {
	snap := &routingSnapshot{
		endpointCount:       len(endpoints),
		byModel:             make(map[string]*routingBucket),
		byProvModel:         make(map[provModelKey]*routingBucket),
		byProvRegModel:      make(map[provRegModelKey]*routingBucket),
		exactModels:         make(map[exactModelKey]struct{}),
		liveModels:          make(map[string]struct{}),
		configuredProviders: make(map[string]struct{}),
	}

	liveByProvBase := make(map[provBaseRegKey][]provider.AiEndpoint, len(endpoints))
	for _, ep := range endpoints {
		if ep == nil {
			continue
		}
		prov := ep.Provider()
		reg := ep.Region()
		provLower := toLowerASCIIFast(prov)
		snap.configuredProviders[provLower] = struct{}{}
		if provLower == "vclaude" {
			snap.hasVClaude = true
		}
		baseReg := baseRegionName(reg)
		k := provBaseRegKey{provider: prov, baseRegion: baseReg}
		liveByProvBase[k] = append(liveByProvBase[k], ep)
		if strings.HasPrefix(prov, "oauth-") {
			if snap.oauthByProvider == nil {
				snap.oauthByProvider = make(map[string][]provider.AiEndpoint)
			}
			snap.oauthByProvider[prov] = append(snap.oauthByProvider[prov], ep)
		}
	}

	addExact := func(prov, reg, name string) {
		if name == "" {
			return
		}
		snap.exactModels[exactModelKey{model: name}] = struct{}{}
		snap.exactModels[exactModelKey{provider: prov, model: name}] = struct{}{}
		snap.exactModels[exactModelKey{region: reg, model: name}] = struct{}{}
		snap.exactModels[exactModelKey{provider: prov, region: reg, model: name}] = struct{}{}
	}

	appendToModelBucket := func(name string, eps []*endpointStatus) {
		b := snap.byModel[name]
		if b == nil {
			b = &routingBucket{all: make([]*endpointStatus, 0, len(eps))}
			snap.byModel[name] = b
		}
		b.all = append(b.all, eps...)
	}
	appendToProvModelBucket := func(prov, name string, eps []*endpointStatus) {
		k := provModelKey{provider: prov, model: name}
		b := snap.byProvModel[k]
		if b == nil {
			b = &routingBucket{all: make([]*endpointStatus, 0, len(eps))}
			snap.byProvModel[k] = b
		}
		b.all = append(b.all, eps...)
	}
	appendToProvRegModelBucket := func(prov, reg, name string, eps []*endpointStatus) {
		k := provRegModelKey{provider: prov, region: reg, model: name}
		b := snap.byProvRegModel[k]
		if b == nil {
			b = &routingBucket{all: make([]*endpointStatus, 0, len(eps))}
			snap.byProvRegModel[k] = b
		}
		b.all = append(b.all, eps...)
	}

	// Direct map traversal avoids ogem.ProvidersStatus.ForEach slice overhead
	// while preserving exact default-region model inheritance (defaultModels + regionModels).
	for providerName, provStatus := range status {
		if provStatus == nil || len(provStatus.Regions) == 0 {
			continue
		}
		var defaultModels []*ogem.SupportedModel
		if defReg := provStatus.Regions["default"]; defReg != nil {
			defaultModels = defReg.Models
		}
		for region, regionStatus := range provStatus.Regions {
			if region == "default" {
				continue
			}
			var regionModels []*ogem.SupportedModel
			var regionTags []string
			var regionLatency time.Duration
			if regionStatus != nil {
				regionModels = regionStatus.Models
				regionTags = regionStatus.Tags
				regionLatency = regionStatus.Latency
			}
			var combinedModels []*ogem.SupportedModel
			switch {
			case len(defaultModels) == 0:
				combinedModels = regionModels
			case len(regionModels) == 0:
				combinedModels = defaultModels
			default:
				combinedModels = make([]*ogem.SupportedModel, 0, len(defaultModels)+len(regionModels))
				combinedModels = append(combinedModels, defaultModels...)
				combinedModels = append(combinedModels, regionModels...)
			}
			if len(combinedModels) == 0 {
				continue
			}
			// Always populate exactModels for resolveModelIdentifier compatibility.
			for _, m := range combinedModels {
				if m == nil {
					continue
				}
				addExact(providerName, region, m.Name)
				for _, other := range m.OtherNames {
					addExact(providerName, region, other)
				}
			}

			// ONLY index live, actually-instantiated endpoints into routing buckets.
			// Unconfigured providers are completely excluded from the hot lookup index.
			liveEPs := liveByProvBase[provBaseRegKey{provider: providerName, baseRegion: region}]
			if len(liveEPs) == 0 {
				continue
			}

			provHdrCache := make(map[string][]string, 8)
			regHdrCache := make(map[string][]string, 32)
			modelHdrCache := make(map[string][]string, len(combinedModels))
			getHdrSlice := func(cache map[string][]string, val string) []string {
				if val == "" {
					return nil
				}
				if s, ok := cache[val]; ok {
					return s
				}
				s := []string{val}
				cache[val] = s
				return s
			}

			// Match array.Find semantics: at most one SupportedModel per (provider, region) per lookup key.
			seenKeyInRegion := make(map[string]struct{}, len(combinedModels)*2)
			for _, m := range combinedModels {
				if m == nil {
					continue
				}
				epTags := combineEndpointTags(regionTags, m.Tags)
				mHdr := getHdrSlice(modelHdrCache, m.Name)
				entries := make([]*endpointStatus, 0, len(liveEPs))
				for _, ep := range liveEPs {
					prov := ep.Provider()
					reg := ep.Region()
					rk := effectiveRateKey(m, m.Name)
					rep := &routing.EndpointStatus{
						Endpoint:    ep,
						Latency:     regionLatency,
						ModelStatus: m,
						Tags:        epTags,
					}
					entries = append(entries, &endpointStatus{
						endpoint:           ep,
						latency:            regionLatency,
						modelStatus:        m,
						tags:               epTags,
						routingEP:          rep,
						defaultFingerprint: "open-gemini/" + prov + "/" + reg + "/" + m.Name,
						rateKey:            rk,
						tpmKey:             prov + "/" + reg + "/" + rk,
						providerHdr:        getHdrSlice(provHdrCache, prov),
						regionHdr:          getHdrSlice(regHdrCache, reg),
						modelHdr:           mHdr,
					})
				}

				indexKey := func(name string) {
					if name == "" {
						return
					}
					if _, dup := seenKeyInRegion[name]; dup {
						return
					}
					seenKeyInRegion[name] = struct{}{}
					snap.liveModels[name] = struct{}{}
					if !snap.hasSlashModels && strings.IndexByte(name, '/') >= 0 {
						snap.hasSlashModels = true
					}
					appendToModelBucket(name, entries)
					appendToProvModelBucket(providerName, name, entries)
					appendToProvRegModelBucket(providerName, region, name, entries)
					appendToProvRegModelBucket("", region, name, entries)

					// Index exact #acct-N regions individually when present.
					for _, es := range entries {
						epReg := es.endpoint.Region()
						if epReg != region {
							single := []*endpointStatus{es}
							appendToProvRegModelBucket(providerName, epReg, name, single)
							appendToProvRegModelBucket("", epReg, name, single)
						}
					}
				}

				indexKey(m.Name)
				for _, other := range m.OtherNames {
					indexKey(other)
				}
			}
		}
	}

	for _, b := range snap.byModel {
		sortAndFinalizeBucket(b)
	}
	for _, b := range snap.byProvModel {
		sortAndFinalizeBucket(b)
	}
	for _, b := range snap.byProvRegModel {
		sortAndFinalizeBucket(b)
	}

	return snap
}

func (s *ModelProxy) rebuildRoutingSnapshotLocked() *routingSnapshot {
	snap := buildRoutingSnapshot(s.endpoints, s.endpointStatus)
	s.routingSnap.Store(snap)
	return snap
}

// getRoutingSnapshot returns the pre-indexed lock-free routing snapshot.
// If unset (for example on struct-literal unit tests or proxies whose mock
// endpoints were attached after NewProxyServer), it lazily builds one.
func (s *ModelProxy) getRoutingSnapshot() *routingSnapshot {
	if s == nil {
		return nil
	}
	if snap := s.routingSnap.Load(); snap != nil {
		return snap
	}
	s.mutex.RLock()
	snap := buildRoutingSnapshot(s.endpoints, s.endpointStatus)
	hasLive := len(s.endpoints) > 0
	s.mutex.RUnlock()
	if hasLive {
		// Publish only once live endpoints exist so tests attaching endpoints
		// after NewProxyServer(0 endpoints) see their full set on first request.
		s.routingSnap.CompareAndSwap(nil, snap)
	}
	return snap
}

// rotateMultiAccountSpans copies eps/reps and rotates each multi-account #acct-N
// span by s.accountRRIdx while leaving the immutable snapshot untouched.
func (s *ModelProxy) rotateMultiAccountSpans(
	eps []*endpointStatus,
	reps []*routing.EndpointStatus,
	spans []acctSpan,
) ([]*endpointStatus, []*routing.EndpointStatus) {
	if len(spans) == 0 || len(eps) <= 1 {
		return eps, reps
	}
	outEPs := make([]*endpointStatus, len(eps))
	copy(outEPs, eps)
	var outREPs []*routing.EndpointStatus
	if len(reps) == len(eps) {
		outREPs = make([]*routing.EndpointStatus, len(reps))
		copy(outREPs, reps)
	}
	for _, sp := range spans {
		if sp.length <= 1 || sp.start+sp.length > len(eps) {
			continue
		}
		idx := s.accountRRIdx.Add(1) - 1
		// #nosec G115 -- modulo uint64(sp.length) is strictly bounded by sp.length-1
		offset := int(idx % uint64(sp.length))
		if offset == 0 {
			continue
		}
		end := sp.start + sp.length
		srcEPs := eps[sp.start:end]
		dstEPs := outEPs[sp.start:end]
		copy(dstEPs, srcEPs[offset:])
		copy(dstEPs[sp.length-offset:], srcEPs[:offset])
		if outREPs != nil {
			srcREPs := reps[sp.start:end]
			dstREPs := outREPs[sp.start:end]
			copy(dstREPs, srcREPs[offset:])
			copy(dstREPs[sp.length-offset:], srcREPs[:offset])
		}
	}
	return outEPs, outREPs
}

func (s *ModelProxy) buildRuntimeSnapshotLocked(reloaded bool) *runtimeSnapshot {
	snap := &runtimeSnapshot{
		reloaded:              reloaded,
		cfg:                   s.config,
		requestTimeout:        s.requestTimeout,
		fallbackModels:        s.fallbackModels,
		modelAliases:          s.modelAliases,
		presets:               s.presets,
		residencyGroups:       s.residencyGroups,
		usageCallback:         s.usageCallback,
		alertMonitor:          s.alertMonitor,
		vertexBatch:           s.vertexBatch,
		passthrough:           s.passthrough,
		authGate:              s.authGate,
		oidcAuth:              s.oidcAuth,
		jwtManager:            s.jwtManager,
		guardrails:            s.guardrails,
		policyRouter:          s.policyRouter,
		mcpGateway:            s.mcpGateway,
		realtimeProxy:         s.realtimeProxy,
		responsesWSProxy:      s.responsesWSProxy,
		tenantManager:         s.tenantManager,
		securityManager:       s.securityManager,
		piiMasker:             s.piiMasker,
		rateLimiter:           s.rateLimiter,
		tokenRateLimiter:      s.activeTokenRateLimiter,
		cacheManager:          s.cacheManager,
		encryptor:             s.encryptor,
		fallbackPolicy:        s.fallbackPolicy,
		errorClassifier:       s.errorClassifier,
		payloadEngine:         s.payloadEngine,
		requestSpool:          s.requestSpool,
		remotePricingSyncer:   s.remotePricingSyncer,
		gcpBillingSyncer:      s.gcpBillingSyncer,
		oauthPool:             s.oauthPool,
		oauthEndpoints:        s.oauthEndpoints,
		auditLogger:           s.auditLogger,
		billingMetadataHeader: billing.DefaultMetadataHeader,
	}
	if !reloaded {
		snap.tokenRateLimiter = s.tokenRateLimiter
	}
	if snap.policyRouter != nil {
		snap.hasGuardrailPolicies = len(snap.policyRouter.Policies()) > 0
	}
	if snap.payloadEngine != nil {
		snap.payloadEngineEnabled = snap.payloadEngine.Enabled()
	}
	if snap.requestSpool != nil {
		snap.requestSpoolEnabled = snap.requestSpool.Enabled()
	}
	if snap.cacheManager != nil {
		snap.cacheEnabled = true
	}
	if snap.usageCallback != nil {
		snap.billingMetadataHeader = snap.usageCallback.MetadataHeader()
	}
	if cfg := s.config; cfg != nil {
		snap.enablePIIMasking = cfg.EnablePIIMasking
		snap.enableStreamPIIRedaction = cfg.EnableStreamPIIRedaction
		if cfg.EnableCache {
			snap.cacheEnabled = true
		}
		if cfg.Routing != nil {
			snap.sessionAffinityCfg = cfg.Routing.SessionAffinity
		}
		snap.callerIDHeaders = cfg.CallerIDHeaders
		if len(cfg.CallerIDHeaders) > 0 {
			canon := make([]string, 0, len(cfg.CallerIDHeaders))
			for _, h := range cfg.CallerIDHeaders {
				if trimmed := strings.TrimSpace(h); trimmed != "" {
					canon = append(canon, textproto.CanonicalMIMEHeaderKey(trimmed))
				}
			}
			snap.callerIDHeadersCanon = canon
		}
		if snap.usageCallback == nil && cfg.UsageCallback != nil && strings.TrimSpace(cfg.UsageCallback.MetadataHeader) != "" {
			snap.billingMetadataHeader = strings.TrimSpace(cfg.UsageCallback.MetadataHeader)
		}
		if cfg.Keepalive != nil {
			cp := *cfg.Keepalive
			snap.keepaliveCfg = &cp
		}
		if cfg.StreamBootstrap != nil {
			if cfg.StreamBootstrap.MaxFrames >= 0 {
				snap.streamBootstrapCfg = *cfg.StreamBootstrap
				snap.streamBootstrapEnabled = true
			}
		} else {
			snap.streamBootstrapCfg = protocol.BootstrapBufferConfig{MaxFrames: protocol.DefaultBootstrapMaxFrames}
			snap.streamBootstrapEnabled = true
		}
	} else {
		snap.streamBootstrapCfg = protocol.BootstrapBufferConfig{MaxFrames: protocol.DefaultBootstrapMaxFrames}
		snap.streamBootstrapEnabled = true
	}
	snap.billingMetadataHeadersCanon = canonicalizeHeaderList(snap.billingMetadataHeader)
	return snap
}

func canonicalizeHeaderList(spec string) []string {
	if strings.TrimSpace(spec) == "" {
		return []string{textproto.CanonicalMIMEHeaderKey(billing.DefaultMetadataHeader)}
	}
	parts := strings.Split(spec, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, textproto.CanonicalMIMEHeaderKey(trimmed))
		}
	}
	return out
}

func (s *ModelProxy) refreshRuntimeSnapshotLocked() {
	reloaded := false
	if prev := s.runtimeSnap.Load(); prev != nil {
		reloaded = prev.reloaded
	}
	s.runtimeSnap.Store(s.buildRuntimeSnapshotLocked(reloaded))
}
