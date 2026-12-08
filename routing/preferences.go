package routing

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// ErrNoMatchingProvider is returned when provider routing preferences eliminate
// every candidate endpoint (fail-closed).
var ErrNoMatchingProvider = errors.New("no matching provider satisfies routing preferences")

// SortOrder controls secondary ranking among candidate endpoints that survive
// provider filtering. Zero value (SortDefault) preserves existing order.
type SortOrder uint8

const (
	SortDefault SortOrder = iota
	SortPrice
	SortLatency
	SortThroughput
)

// ParseSortOrder parses an OpenRouter provider sort directive.
// Empty string maps to SortDefault; unknown values fail closed.
func ParseSortOrder(s string) (SortOrder, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return SortDefault, nil
	case "price":
		return SortPrice, nil
	case "latency":
		return SortLatency, nil
	case "throughput":
		return SortThroughput, nil
	default:
		return SortDefault, fmt.Errorf("invalid sort order %q: must be one of price, latency, throughput", s)
	}
}

// String returns the wire representation of SortOrder.
func (s SortOrder) String() string {
	switch s {
	case SortDefault:
		return ""
	case SortPrice:
		return "price"
	case SortLatency:
		return "latency"
	case SortThroughput:
		return "throughput"
	default:
		return fmt.Sprintf("SortOrder(%d)", uint8(s))
	}
}

func (s SortOrder) isValid() bool {
	return s <= SortThroughput
}

// MarshalJSON encodes SortOrder as a JSON string, failing closed on invalid enum values.
func (s SortOrder) MarshalJSON() ([]byte, error) {
	if !s.isValid() {
		return nil, fmt.Errorf("invalid sort order value %d", uint8(s))
	}
	return json.Marshal(s.String())
}

// UnmarshalJSON decodes a JSON string or null into SortOrder.
func (s *SortOrder) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = SortDefault
		return nil
	}
	var raw string
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("sort order must be a string: %w", err)
	}
	parsed, err := ParseSortOrder(raw)
	if err != nil {
		return err
	}
	*s = parsed
	return nil
}

// DataPolicy expresses per-request provider data collection constraints.
// Zero value (DataPolicyDefault) applies no additional restriction.
type DataPolicy uint8

const (
	DataPolicyDefault DataPolicy = iota
	DataPolicyAllow
	DataPolicyDeny
)

// ParseDataPolicy parses an OpenRouter data_collection directive.
// Empty string maps to DataPolicyDefault; unknown values fail closed.
func ParseDataPolicy(s string) (DataPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return DataPolicyDefault, nil
	case "allow":
		return DataPolicyAllow, nil
	case "deny":
		return DataPolicyDeny, nil
	default:
		return DataPolicyDefault, fmt.Errorf("invalid data_collection policy %q: must be allow or deny", s)
	}
}

// String returns the wire representation of DataPolicy.
func (p DataPolicy) String() string {
	switch p {
	case DataPolicyDefault:
		return ""
	case DataPolicyAllow:
		return "allow"
	case DataPolicyDeny:
		return "deny"
	default:
		return fmt.Sprintf("DataPolicy(%d)", uint8(p))
	}
}

func (p DataPolicy) isValid() bool {
	return p <= DataPolicyDeny
}

// MarshalJSON encodes DataPolicy as a JSON string, failing closed on invalid enum values.
func (p DataPolicy) MarshalJSON() ([]byte, error) {
	if !p.isValid() {
		return nil, fmt.Errorf("invalid data_collection value %d", uint8(p))
	}
	return json.Marshal(p.String())
}

// UnmarshalJSON decodes a JSON string or null into DataPolicy.
func (p *DataPolicy) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = DataPolicyDefault
		return nil
	}
	var raw string
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("data_collection must be a string: %w", err)
	}
	parsed, err := ParseDataPolicy(raw)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// PriceLimit caps maximum accepted pricing in USD per 1,000,000 tokens.
// Positive values enforce ceilings; zero leaves that dimension uncapped.
type PriceLimit struct {
	Prompt     float64 `json:"prompt,omitempty"`
	Completion float64 `json:"completion,omitempty"`
}

// ProviderPreferences carries OpenRouter-compatible per-request provider
// filtering and ranking directives. Its zero value imposes no restrictions.
type ProviderPreferences struct {
	Order          []string    `json:"order,omitempty"`
	Only           []string    `json:"only,omitempty"`
	Ignore         []string    `json:"ignore,omitempty"`
	AllowFallbacks *bool       `json:"allow_fallbacks,omitempty"`
	Sort           SortOrder   `json:"sort,omitempty"`
	ZDR            bool        `json:"zdr,omitempty"`
	DataCollection DataPolicy  `json:"data_collection,omitempty"`
	MaxPrice       *PriceLimit `json:"max_price,omitempty"`
}

// EndpointCandidate is an immutable metadata snapshot of a candidate provider
// endpoint used for pure preference filtering and ranking.
type EndpointCandidate struct {
	Index             int
	Provider          string
	Region            string
	ZeroDataRetention bool
	InputPricePer1M   float64
	OutputPricePer1M  float64
	Latency           time.Duration
	ThroughputTPS     float64
}

func validatePreferences(prefs ProviderPreferences) error {
	if !prefs.Sort.isValid() {
		return fmt.Errorf("invalid sort order value %d", uint8(prefs.Sort))
	}
	if !prefs.DataCollection.isValid() {
		return fmt.Errorf("invalid data_collection value %d", uint8(prefs.DataCollection))
	}
	if prefs.MaxPrice != nil {
		if !isValidPriceCeiling(prefs.MaxPrice.Prompt) {
			return fmt.Errorf("invalid max_price.prompt: must be a non-negative finite number")
		}
		if !isValidPriceCeiling(prefs.MaxPrice.Completion) {
			return fmt.Errorf("invalid max_price.completion: must be a non-negative finite number")
		}
	}
	return nil
}

func isValidPriceCeiling(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func normalizeSlug(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func buildSlugSet(slugs []string) map[string]struct{} {
	if len(slugs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(slugs))
	for _, s := range slugs {
		if norm := normalizeSlug(s); norm != "" {
			set[norm] = struct{}{}
		}
	}
	return set
}

func buildOrderRanks(order []string) map[string]int {
	if len(order) == 0 {
		return nil
	}
	ranks := make(map[string]int, len(order))
	for i, s := range order {
		norm := normalizeSlug(s)
		if norm == "" {
			continue
		}
		// Preserve the highest-priority (earliest) rank when duplicates appear.
		if _, exists := ranks[norm]; !exists {
			ranks[norm] = i
		}
	}
	return ranks
}

func candidateMatchesSlugSet(c EndpointCandidate, set map[string]struct{}) bool {
	if len(set) == 0 {
		return false
	}
	prov := normalizeSlug(c.Provider)
	if prov != "" {
		if _, ok := set[prov]; ok {
			return true
		}
	}
	reg := normalizeSlug(c.Region)
	if prov != "" && reg != "" {
		if _, ok := set[prov+"/"+reg]; ok {
			return true
		}
	}
	return false
}

func candidateOrderRank(c EndpointCandidate, ranks map[string]int) int {
	if len(ranks) == 0 {
		return math.MaxInt
	}
	best := math.MaxInt
	prov := normalizeSlug(c.Provider)
	if prov != "" {
		if r, ok := ranks[prov]; ok && r < best {
			best = r
		}
	}
	reg := normalizeSlug(c.Region)
	if prov != "" && reg != "" {
		if r, ok := ranks[prov+"/"+reg]; ok && r < best {
			best = r
		}
	}
	return best
}

func exceedsPriceLimit(c EndpointCandidate, limit *PriceLimit) bool {
	if limit == nil {
		return false
	}
	if limit.Prompt > 0 {
		if math.IsNaN(c.InputPricePer1M) || math.IsInf(c.InputPricePer1M, 0) || c.InputPricePer1M > limit.Prompt {
			return true
		}
	}
	if limit.Completion > 0 {
		if math.IsNaN(c.OutputPricePer1M) || math.IsInf(c.OutputPricePer1M, 0) || c.OutputPricePer1M > limit.Completion {
			return true
		}
	}
	return false
}

func compareFloatAsc(a, b float64) int {
	aNaN, bNaN := math.IsNaN(a), math.IsNaN(b)
	switch {
	case aNaN && bNaN:
		return 0
	case aNaN:
		return 1
	case bNaN:
		return -1
	default:
		return cmp.Compare(a, b)
	}
}

func compareFloatDesc(a, b float64) int {
	aNaN, bNaN := math.IsNaN(a), math.IsNaN(b)
	switch {
	case aNaN && bNaN:
		return 0
	case aNaN:
		return 1
	case bNaN:
		return -1
	default:
		return cmp.Compare(b, a)
	}
}

// FilterAndRankCandidates filters and ranks candidate endpoints according to
// OpenRouter-compatible ProviderPreferences without mutating the input slice.
// Fails closed with ErrNoMatchingProvider when no candidate survives filtering.
func FilterAndRankCandidates(candidates []EndpointCandidate, prefs ProviderPreferences) ([]EndpointCandidate, error) {
	if err := validatePreferences(prefs); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: no candidate endpoints provided", ErrNoMatchingProvider)
	}

	hasOnly := len(prefs.Only) > 0
	onlySet := buildSlugSet(prefs.Only)
	ignoreSet := buildSlugSet(prefs.Ignore)
	hasOrder := len(prefs.Order) > 0
	orderRanks := buildOrderRanks(prefs.Order)
	requireZDR := prefs.ZDR || prefs.DataCollection == DataPolicyDeny
	disallowFallbacks := prefs.AllowFallbacks != nil && !*prefs.AllowFallbacks

	type rankedCandidate struct {
		candidate EndpointCandidate
		orderRank int
		inputPos  int
	}

	survivors := make([]rankedCandidate, 0, len(candidates))
	for pos, c := range candidates {
		if hasOnly && !candidateMatchesSlugSet(c, onlySet) {
			continue
		}
		if len(ignoreSet) > 0 && candidateMatchesSlugSet(c, ignoreSet) {
			continue
		}
		if requireZDR && !c.ZeroDataRetention {
			continue
		}
		if exceedsPriceLimit(c, prefs.MaxPrice) {
			continue
		}
		rank := candidateOrderRank(c, orderRanks)
		if hasOrder && disallowFallbacks && rank == math.MaxInt {
			continue
		}
		survivors = append(survivors, rankedCandidate{
			candidate: c,
			orderRank: rank,
			inputPos:  pos,
		})
	}

	if len(survivors) == 0 {
		return nil, fmt.Errorf("%w: 0 of %d candidate(s) matched", ErrNoMatchingProvider, len(candidates))
	}

	slices.SortFunc(survivors, func(a, b rankedCandidate) int {
		if c := cmp.Compare(a.orderRank, b.orderRank); c != 0 {
			return c
		}
		switch prefs.Sort {
		case SortPrice:
			totalA := a.candidate.InputPricePer1M + a.candidate.OutputPricePer1M
			totalB := b.candidate.InputPricePer1M + b.candidate.OutputPricePer1M
			if c := compareFloatAsc(totalA, totalB); c != 0 {
				return c
			}
		case SortLatency:
			if c := cmp.Compare(a.candidate.Latency, b.candidate.Latency); c != 0 {
				return c
			}
		case SortThroughput:
			if c := compareFloatDesc(a.candidate.ThroughputTPS, b.candidate.ThroughputTPS); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.candidate.Index, b.candidate.Index); c != 0 {
			return c
		}
		return cmp.Compare(a.inputPos, b.inputPos)
	})

	result := make([]EndpointCandidate, len(survivors))
	for i, s := range survivors {
		result[i] = s.candidate
	}
	return result, nil
}
