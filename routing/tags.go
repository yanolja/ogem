package routing

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// HeaderOgemTags is the primary HTTP header carrying comma-separated routing tags.
	HeaderOgemTags = "X-Ogem-Tags"
	// HeaderLiteLLMTags is the LiteLLM-compatible HTTP header carrying routing tags.
	HeaderLiteLLMTags = "x-litellm-tags"

	// TagExclusive marks an endpoint as excluded from untagged requests.
	TagExclusive = "exclusive"
	// TagResidencyOnly marks an endpoint as dedicated to explicit residency/tag requests.
	TagResidencyOnly = "residency-only"

	maxParsedTags = 32
	maxTagLength  = 64
)

type requestTagsContextKey struct{}

// WithRequestTags attaches normalized routing tags to ctx so Router.RouteRequest
// can enforce tag-based endpoint selection.
func WithRequestTags(ctx context.Context, tags []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized := normalizeTagSlice(tags)
	if len(normalized) == 0 {
		return ctx
	}
	return context.WithValue(ctx, requestTagsContextKey{}, normalized)
}

// RequestTagsFromContext returns a defensive copy of routing tags stored in ctx.
func RequestTagsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	tags, ok := ctx.Value(requestTagsContextKey{}).([]string)
	if !ok || len(tags) == 0 {
		return nil
	}
	return slices.Clone(tags)
}

// ParseTagHeader parses one or more comma-separated tag header values
// (e.g. from X-Ogem-Tags and x-litellm-tags), trimming whitespace, lowercasing,
// deduplicating, dropping empty or oversized (>64 byte) tags, and capping the
// result at 32 unique tags.
func ParseTagHeader(values ...string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, 8)
	var out []string

	for _, raw := range values {
		if raw == "" {
			continue
		}
		for _, part := range strings.Split(raw, ",") {
			tag := strings.ToLower(strings.TrimSpace(part))
			if tag == "" || len(tag) > maxTagLength {
				continue
			}
			if _, exists := seen[tag]; exists {
				continue
			}
			seen[tag] = struct{}{}
			out = append(out, tag)
			if len(out) >= maxParsedTags {
				return out
			}
		}
	}
	return out
}

// ParseTagsFromHeaders extracts and normalizes routing tags from X-Ogem-Tags and
// x-litellm-tags HTTP request headers.
func ParseTagsFromHeaders(headers http.Header) []string {
	if len(headers) == 0 {
		return nil
	}
	// Look up pre-canonicalized keys directly to avoid per-request textproto.CanonicalMIMEHeaderKey allocations.
	ogemVals := headers["X-Ogem-Tags"]
	litellmVals := headers["X-Litellm-Tags"]
	if len(ogemVals) == 0 && len(litellmVals) == 0 {
		return nil
	}
	if len(litellmVals) == 0 {
		return ParseTagHeader(ogemVals...)
	}
	if len(ogemVals) == 0 {
		return ParseTagHeader(litellmVals...)
	}
	combined := make([]string, 0, len(ogemVals)+len(litellmVals))
	combined = append(combined, ogemVals...)
	combined = append(combined, litellmVals...)
	return ParseTagHeader(combined...)
}

func normalizeTagSlice(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	var out []string
	for _, raw := range tags {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if tag == "" || len(tag) > maxTagLength {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
		if len(out) >= maxParsedTags {
			break
		}
	}
	return out
}

func isExclusiveTag(normTag string) bool {
	return normTag == TagExclusive || normTag == TagResidencyOnly
}

func endpointIsExclusive(ep *EndpointStatus) bool {
	if ep == nil {
		return false
	}
	for _, t := range ep.Tags {
		if isExclusiveTag(strings.ToLower(strings.TrimSpace(t))) {
			return true
		}
	}
	if ep.ModelStatus != nil {
		for _, t := range ep.ModelStatus.Tags {
			if isExclusiveTag(strings.ToLower(strings.TrimSpace(t))) {
				return true
			}
		}
	}
	return false
}

func endpointMatchesAnyTag(ep *EndpointStatus, requested map[string]struct{}) bool {
	if ep == nil || len(requested) == 0 {
		return false
	}
	for _, t := range ep.Tags {
		if _, ok := requested[strings.ToLower(strings.TrimSpace(t))]; ok {
			return true
		}
	}
	if ep.ModelStatus != nil {
		for _, t := range ep.ModelStatus.Tags {
			if _, ok := requested[strings.ToLower(strings.TrimSpace(t))]; ok {
				return true
			}
		}
	}
	return false
}

func hasAnyExclusiveEndpoint(endpoints []*EndpointStatus) bool {
	for _, ep := range endpoints {
		if endpointIsExclusive(ep) {
			return true
		}
	}
	return false
}

// FilterByTags filters endpoints based on requested routing tags without
// mutating the input slice.
//
//   - When requestedTags is empty: all endpoints remain eligible EXCEPT those
//     explicitly tagged "exclusive" or "residency-only".
//   - When requestedTags is non-empty: only endpoints carrying at least one
//     matching tag (case-insensitive, checking both EndpointStatus.Tags and
//     EndpointStatus.ModelStatus.Tags) are returned.
func FilterByTags(endpoints []*EndpointStatus, requestedTags []string) []*EndpointStatus {
	if len(endpoints) == 0 {
		return nil
	}

	normalizedReq := normalizeTagSlice(requestedTags)
	if len(normalizedReq) == 0 {
		out := make([]*EndpointStatus, 0, len(endpoints))
		for _, ep := range endpoints {
			if ep == nil {
				continue
			}
			if !endpointIsExclusive(ep) {
				out = append(out, ep)
			}
		}
		return out
	}

	reqSet := make(map[string]struct{}, len(normalizedReq))
	for _, t := range normalizedReq {
		reqSet[t] = struct{}{}
	}

	out := make([]*EndpointStatus, 0, len(endpoints))
	for _, ep := range endpoints {
		if endpointMatchesAnyTag(ep, reqSet) {
			out = append(out, ep)
		}
	}
	return out
}

// FilterCandidatesByTags applies the same tag filtering semantics as FilterByTags
// to EndpointCandidate slices without mutating the input slice.
func FilterCandidatesByTags(candidates []EndpointCandidate, requestedTags []string) []EndpointCandidate {
	if len(candidates) == 0 {
		return nil
	}
	normalizedReq := normalizeTagSlice(requestedTags)
	if len(normalizedReq) == 0 {
		out := make([]EndpointCandidate, 0, len(candidates))
		for _, c := range candidates {
			exclusive := false
			for _, t := range c.Tags {
				if isExclusiveTag(strings.ToLower(strings.TrimSpace(t))) {
					exclusive = true
					break
				}
			}
			if !exclusive {
				out = append(out, c)
			}
		}
		return out
	}

	reqSet := make(map[string]struct{}, len(normalizedReq))
	for _, t := range normalizedReq {
		reqSet[t] = struct{}{}
	}
	out := make([]EndpointCandidate, 0, len(candidates))
	for _, c := range candidates {
		for _, t := range c.Tags {
			if _, ok := reqSet[strings.ToLower(strings.TrimSpace(t))]; ok {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// ResidencyGroup binds a virtual/compliance model identifier (e.g., "gemini-3.7-flash:us")
// to strict provider, region, and tag constraints.
// AllowFallbacks defaults to false for strict data-residency compliance.
type ResidencyGroup struct {
	Name           string   `yaml:"name" json:"name"`
	Model          string   `yaml:"model" json:"model"`
	Providers      []string `yaml:"providers,omitempty" json:"providers,omitempty"`
	Regions        []string `yaml:"regions,omitempty" json:"regions,omitempty"`
	Tags           []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	AllowFallbacks bool     `yaml:"allow_fallbacks,omitempty" json:"allow_fallbacks,omitempty"`
}

func cloneResidencyGroup(g ResidencyGroup) ResidencyGroup {
	out := g
	out.Providers = slices.Clone(g.Providers)
	out.Regions = slices.Clone(g.Regions)
	out.Tags = slices.Clone(g.Tags)
	return out
}

func normalizeStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, raw := range items {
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
	return out
}

// FilterEndpoints restricts endpoints to those satisfying all configured
// Providers, Regions, and Tags constraints on g.
//
// If no endpoint matches and g.AllowFallbacks is false (the default), it fails
// closed by returning nil. If g.AllowFallbacks is true and no compliant endpoint
// exists, it falls back to non-exclusive endpoints via FilterByTags(endpoints, nil).
func (g *ResidencyGroup) FilterEndpoints(endpoints []*EndpointStatus) []*EndpointStatus {
	if g == nil || len(endpoints) == 0 {
		return nil
	}

	providers := normalizeStringList(g.Providers)
	regions := normalizeStringList(g.Regions)
	tags := normalizeTagSlice(g.Tags)

	var providerSet map[string]struct{}
	if len(providers) > 0 {
		providerSet = make(map[string]struct{}, len(providers))
		for _, p := range providers {
			providerSet[p] = struct{}{}
		}
	}

	var tagSet map[string]struct{}
	if len(tags) > 0 {
		tagSet = make(map[string]struct{}, len(tags))
		for _, t := range tags {
			tagSet[t] = struct{}{}
		}
	}

	matched := make([]*EndpointStatus, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep == nil || ep.Endpoint == nil {
			continue
		}
		if len(providerSet) > 0 {
			prov := strings.ToLower(strings.TrimSpace(ep.Endpoint.Provider()))
			if _, ok := providerSet[prov]; !ok {
				continue
			}
		}
		if len(regions) > 0 && !endpointMatchesAnyRegion(ep.Endpoint.Region(), regions) {
			continue
		}
		if len(tagSet) > 0 && !endpointMatchesAnyTag(ep, tagSet) {
			continue
		}
		matched = append(matched, ep)
	}

	if len(matched) > 0 {
		return matched
	}
	if g.AllowFallbacks {
		return FilterByTags(endpoints, nil)
	}
	return nil
}

func endpointMatchesAnyRegion(endpointRegion string, patterns []string) bool {
	reg := strings.ToLower(strings.TrimSpace(endpointRegion))
	if reg == "" {
		return false
	}
	baseReg := reg
	if idx := strings.IndexByte(reg, '#'); idx >= 0 {
		baseReg = reg[:idx]
	}

	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if strings.ContainsRune(pat, '*') {
			collapsed := collapseStars(pat)
			if matchGlobFold(collapsed, reg) || matchGlobFold(collapsed, baseReg) {
				return true
			}
			continue
		}
		if reg == pat || baseReg == pat {
			return true
		}
		// Support regional prefix matching (e.g., "us" matches "us-central1",
		// "eu" matches "eu-west-1", "europe" matches "europe-west4") while
		// requiring a hyphen boundary so "us" never matches unrelated prefixes.
		if strings.HasPrefix(baseReg, pat+"-") {
			return true
		}
	}
	return false
}

// ResidencyRegistry is a concurrency-safe registry of named ResidencyGroups
// keyed by normalized lowercase group name (e.g. "gemini-3.7-flash:us").
type ResidencyRegistry struct {
	mu     sync.RWMutex
	groups map[string]ResidencyGroup
	snap   atomic.Pointer[map[string]ResidencyGroup]
}

// NewResidencyRegistry constructs a ResidencyRegistry preloaded with groups.
// Groups with blank names are ignored.
func NewResidencyRegistry(groups ...ResidencyGroup) *ResidencyRegistry {
	reg := &ResidencyRegistry{
		groups: make(map[string]ResidencyGroup, len(groups)),
	}
	for _, g := range groups {
		_ = reg.Register(g)
	}
	return reg
}

// Register adds or replaces a ResidencyGroup keyed by normalized group.Name.
func (r *ResidencyRegistry) Register(group ResidencyGroup) error {
	if r == nil {
		return fmt.Errorf("residency registry is nil")
	}
	name := strings.TrimSpace(group.Name)
	if name == "" {
		return fmt.Errorf("residency group name is required")
	}
	key := strings.ToLower(name)
	stored := ResidencyGroup{
		Name:           name,
		Model:          strings.TrimSpace(group.Model),
		Providers:      normalizeStringList(group.Providers),
		Regions:        normalizeStringList(group.Regions),
		Tags:           normalizeTagSlice(group.Tags),
		AllowFallbacks: group.AllowFallbacks,
	}

	r.mu.Lock()
	if r.groups == nil {
		r.groups = make(map[string]ResidencyGroup)
	}
	r.groups[key] = stored
	cp := make(map[string]ResidencyGroup, len(r.groups))
	for k, v := range r.groups {
		cp[k] = v
	}
	r.snap.Store(&cp)
	r.mu.Unlock()
	return nil
}

// Resolve looks up a ResidencyGroup by model identifier (case-insensitive).
// Returns a defensive copy and true when found, or (nil, false) otherwise.
func (r *ResidencyRegistry) Resolve(model string) (*ResidencyGroup, bool) {
	if r == nil {
		return nil, false
	}
	m := r.snap.Load()
	if m == nil || len(*m) == 0 {
		return nil, false
	}
	key := normLowerTrimASCII(model)
	if key == "" {
		return nil, false
	}
	g, ok := (*m)[key]
	if !ok {
		return nil, false
	}
	cp := cloneResidencyGroup(g)
	return &cp, true
}

// FilterEndpoints resolves model against registered residency groups and, when
// matched, filters endpoints according to the group's policy.
//
// Returns (filtered, true) when model matched a registered residency group (note
// that filtered may be empty when AllowFallbacks is false and no endpoint matches).
// Returns (endpoints, false) when model is not a registered residency group.
func (r *ResidencyRegistry) FilterEndpoints(model string, endpoints []*EndpointStatus) ([]*EndpointStatus, bool) {
	group, ok := r.Resolve(model)
	if !ok {
		return endpoints, false
	}
	return group.FilterEndpoints(endpoints), true
}

// Snapshot returns a defensive copy of all registered residency groups.
func (r *ResidencyRegistry) Snapshot() map[string]ResidencyGroup {
	if r == nil {
		return map[string]ResidencyGroup{}
	}
	r.mu.RLock()
	out := make(map[string]ResidencyGroup, len(r.groups))
	for k, v := range r.groups {
		out[k] = cloneResidencyGroup(v)
	}
	r.mu.RUnlock()
	return out
}

// Len returns the number of registered residency groups.
func (r *ResidencyRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	n := len(r.groups)
	r.mu.RUnlock()
	return n
}
