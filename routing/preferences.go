package routing

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"github.com/goccy/go-json"
	"math"
	"slices"
	"strconv"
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

// UnmarshalJSON decodes a JSON string, polymorphic sort object ({"by": ..., "partition": ...}),
// or null into SortOrder.
func (s *SortOrder) UnmarshalJSON(data []byte) error {
	var spec SortSpec
	if err := spec.UnmarshalJSON(data); err != nil {
		return err
	}
	*s = spec.By
	return nil
}

// SortPartition controls how OpenRouter's provider.sort directive partitions
// candidates across models or metrics. Zero value (SortPartitionDefault) applies
// the default model partitioning.
type SortPartition uint8

const (
	SortPartitionDefault SortPartition = iota
	SortPartitionModel
	SortPartitionNone
)

// ParseSortPartition parses an OpenRouter provider sort.partition directive.
// Empty string maps to SortPartitionDefault; unknown values fail closed.
func ParseSortPartition(s string) (SortPartition, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return SortPartitionDefault, nil
	case "model":
		return SortPartitionModel, nil
	case "none":
		return SortPartitionNone, nil
	default:
		return SortPartitionDefault, fmt.Errorf("invalid sort partition %q: must be one of model, none", s)
	}
}

// String returns the wire representation of SortPartition.
func (p SortPartition) String() string {
	switch p {
	case SortPartitionDefault:
		return ""
	case SortPartitionModel:
		return "model"
	case SortPartitionNone:
		return "none"
	default:
		return fmt.Sprintf("SortPartition(%d)", uint8(p))
	}
}

func (p SortPartition) isValid() bool {
	return p <= SortPartitionNone
}

// MarshalJSON encodes SortPartition as a JSON string, failing closed on invalid enum values.
func (p SortPartition) MarshalJSON() ([]byte, error) {
	if !p.isValid() {
		return nil, fmt.Errorf("invalid sort partition value %d", uint8(p))
	}
	return json.Marshal(p.String())
}

// UnmarshalJSON decodes a JSON string or null into SortPartition.
func (p *SortPartition) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = SortPartitionDefault
		return nil
	}
	var raw string
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("sort partition must be a string: %w", err)
	}
	parsed, err := ParseSortPartition(raw)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// SortSpec represents the polymorphic OpenRouter provider.sort field, accepting
// either a shorthand string ("price", "latency", "throughput") or an object
// ({"by": "throughput", "partition": "none"}).
type SortSpec struct {
	By        SortOrder     `json:"by,omitempty"`
	Partition SortPartition `json:"partition,omitempty"`
}

// MarshalJSON encodes SortSpec as a JSON string when Partition is
// SortPartitionDefault, or as a JSON object when an explicit partition is set.
func (s SortSpec) MarshalJSON() ([]byte, error) {
	if !s.By.isValid() {
		return nil, fmt.Errorf("invalid sort order value %d", uint8(s.By))
	}
	if !s.Partition.isValid() {
		return nil, fmt.Errorf("invalid sort partition value %d", uint8(s.Partition))
	}
	if s.Partition == SortPartitionDefault {
		return json.Marshal(s.By.String())
	}
	var out struct {
		By        string `json:"by,omitempty"`
		Partition string `json:"partition,omitempty"`
	}
	out.By = s.By.String()
	out.Partition = s.Partition.String()
	return json.Marshal(out)
}

// UnmarshalJSON decodes either a JSON string, a JSON object {"by":..., "partition":...},
// or null into SortSpec.
func (s *SortSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = SortSpec{}
		return nil
	}
	if trimmed[0] == '{' {
		var raw struct {
			By        *string `json:"by"`
			Partition *string `json:"partition"`
		}
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("invalid sort object: %w", err)
		}
		var next SortSpec
		if raw.By != nil {
			parsedBy, err := ParseSortOrder(*raw.By)
			if err != nil {
				return err
			}
			next.By = parsedBy
		}
		if raw.Partition != nil {
			parsedPartition, err := ParseSortPartition(*raw.Partition)
			if err != nil {
				return err
			}
			next.Partition = parsedPartition
		}
		*s = next
		return nil
	}
	var raw string
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("sort order must be a string or object: %w", err)
	}
	parsed, err := ParseSortOrder(raw)
	if err != nil {
		return err
	}
	*s = SortSpec{By: parsed}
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

// PercentileThreshold represents an OpenRouter performance preference threshold
// for preferred_min_throughput (tokens/second) or preferred_max_latency (seconds).
// It unmarshals from either a flat JSON number (applied to p50) or a percentile
// cutoff object ({"p50": ..., "p75": ..., "p90": ..., "p99": ...}).
type PercentileThreshold struct {
	Flat *float64 `json:"-"`
	P50  *float64 `json:"p50,omitempty"`
	P75  *float64 `json:"p75,omitempty"`
	P90  *float64 `json:"p90,omitempty"`
	P99  *float64 `json:"p99,omitempty"`
}

// EffectiveValue returns the active threshold value and true when any threshold
// is configured, checking Flat, then P50, P75, P90, and P99.
func (t *PercentileThreshold) EffectiveValue() (float64, bool) {
	if t == nil {
		return 0, false
	}
	for _, p := range []*float64{t.Flat, t.P50, t.P75, t.P90, t.P99} {
		if p != nil {
			return *p, true
		}
	}
	return 0, false
}

func validatePercentileThreshold(name string, t *PercentileThreshold) error {
	if t == nil {
		return nil
	}
	checks := []struct {
		field string
		val   *float64
	}{
		{"value", t.Flat},
		{"p50", t.P50},
		{"p75", t.P75},
		{"p90", t.P90},
		{"p99", t.P99},
	}
	for _, c := range checks {
		if c.val != nil && !isValidPriceCeiling(*c.val) {
			return fmt.Errorf("invalid %s.%s: must be a non-negative finite number", name, c.field)
		}
	}
	return nil
}

// MarshalJSON encodes PercentileThreshold as a flat JSON number when Flat is
// set, or as a percentile cutoff object otherwise.
func (t PercentileThreshold) MarshalJSON() ([]byte, error) {
	if err := validatePercentileThreshold("percentile_threshold", &t); err != nil {
		return nil, err
	}
	if t.Flat != nil {
		return json.Marshal(*t.Flat)
	}
	var out struct {
		P50 *float64 `json:"p50,omitempty"`
		P75 *float64 `json:"p75,omitempty"`
		P90 *float64 `json:"p90,omitempty"`
		P99 *float64 `json:"p99,omitempty"`
	}
	out.P50 = t.P50
	out.P75 = t.P75
	out.P90 = t.P90
	out.P99 = t.P99
	return json.Marshal(out)
}

// UnmarshalJSON decodes either a flat JSON number, a percentile object, or null
// into PercentileThreshold.
func (t *PercentileThreshold) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*t = PercentileThreshold{}
		return nil
	}
	if trimmed[0] == '{' {
		var raw struct {
			P50 *float64 `json:"p50"`
			P75 *float64 `json:"p75"`
			P90 *float64 `json:"p90"`
			P99 *float64 `json:"p99"`
		}
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("invalid percentile threshold object: %w", err)
		}
		next := PercentileThreshold{
			P50: raw.P50,
			P75: raw.P75,
			P90: raw.P90,
			P99: raw.P99,
		}
		if err := validatePercentileThreshold("percentile_threshold", &next); err != nil {
			return err
		}
		*t = next
		return nil
	}
	var flat float64
	if err := json.Unmarshal(trimmed, &flat); err != nil {
		return fmt.Errorf("percentile threshold must be a number or percentile object: %w", err)
	}
	if !isValidPriceCeiling(flat) {
		return fmt.Errorf("invalid percentile threshold: must be a non-negative finite number")
	}
	*t = PercentileThreshold{Flat: &flat}
	return nil
}

// RequiredCapabilities describes request-level parameters/capabilities that
// candidate endpoints must support when ProviderPreferences.RequireParameters
// is true.
type RequiredCapabilities struct {
	Tools            bool `json:"tools,omitempty"`
	StructuredOutput bool `json:"structured_output,omitempty"`
	Vision           bool `json:"vision,omitempty"`
	Reasoning        bool `json:"reasoning,omitempty"`
}

// PriceLimit caps maximum accepted pricing in USD per 1,000,000 tokens
// (Prompt, Completion) and optional per-image / per-request USD ceilings
// (Image, Request).
// A prompt ceiling is enforced when HasPrompt is true or Prompt > 0; a
// completion ceiling is enforced when HasCompletion is true or Completion > 0;
// image and request ceilings are enforced whenever their pointer is non-nil.
// Use NewPriceLimit or JSON decoding (e.g. {"prompt": 0}) to distinguish an
// explicit $0.00 free-only ceiling from an omitted (uncapped) dimension.
type PriceLimit struct {
	Prompt        float64  `json:"prompt,omitempty"`
	Completion    float64  `json:"completion,omitempty"`
	Image         *float64 `json:"image,omitempty"`
	Request       *float64 `json:"request,omitempty"`
	HasPrompt     bool     `json:"-"`
	HasCompletion bool     `json:"-"`
}

// NewPriceLimit constructs a PriceLimit from optional per-1M token USD ceilings.
// A nil pointer leaves that dimension uncapped, whereas a non-nil pointer to 0.0
// explicitly enforces a $0.00 (free-only) ceiling. Returns nil when both are nil.
func NewPriceLimit(prompt, completion *float64) *PriceLimit {
	if prompt == nil && completion == nil {
		return nil
	}
	pl := &PriceLimit{}
	if prompt != nil {
		pl.Prompt = *prompt
		pl.HasPrompt = true
	}
	if completion != nil {
		pl.Completion = *completion
		pl.HasCompletion = true
	}
	return pl
}

func (p *PriceLimit) hasPromptCeiling() bool {
	return p != nil && (p.HasPrompt || p.Prompt > 0)
}

func (p *PriceLimit) hasCompletionCeiling() bool {
	return p != nil && (p.HasCompletion || p.Completion > 0)
}

func (p *PriceLimit) hasImageCeiling() bool {
	return p != nil && p.Image != nil
}

func (p *PriceLimit) hasRequestCeiling() bool {
	return p != nil && p.Request != nil
}

type flexiblePriceFloat struct {
	value float64
	set   bool
}

func (f *flexiblePriceFloat) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = flexiblePriceFloat{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return fmt.Errorf("empty numeric string")
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("invalid numeric string %q: %w", s, err)
		}
		*f = flexiblePriceFloat{value: v, set: true}
		return nil
	}
	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*f = flexiblePriceFloat{value: v, set: true}
	return nil
}

// MarshalJSON encodes PriceLimit while preserving explicit zero ceilings.
func (p PriceLimit) MarshalJSON() ([]byte, error) {
	if !isValidPriceCeiling(p.Prompt) {
		return nil, fmt.Errorf("invalid max_price.prompt: must be a non-negative finite number")
	}
	if !isValidPriceCeiling(p.Completion) {
		return nil, fmt.Errorf("invalid max_price.completion: must be a non-negative finite number")
	}
	if p.Image != nil && !isValidPriceCeiling(*p.Image) {
		return nil, fmt.Errorf("invalid max_price.image: must be a non-negative finite number")
	}
	if p.Request != nil && !isValidPriceCeiling(*p.Request) {
		return nil, fmt.Errorf("invalid max_price.request: must be a non-negative finite number")
	}
	var out struct {
		Prompt     *float64 `json:"prompt,omitempty"`
		Completion *float64 `json:"completion,omitempty"`
		Image      *float64 `json:"image,omitempty"`
		Request    *float64 `json:"request,omitempty"`
	}
	if p.hasPromptCeiling() {
		v := p.Prompt
		out.Prompt = &v
	}
	if p.hasCompletionCeiling() {
		v := p.Completion
		out.Completion = &v
	}
	if p.Image != nil {
		v := *p.Image
		out.Image = &v
	}
	if p.Request != nil {
		v := *p.Request
		out.Request = &v
	}
	return json.Marshal(out)
}

// UnmarshalJSON decodes JSON into PriceLimit, accepting both JSON numbers and
// numeric strings (e.g. "0.000005"), and recording HasPrompt/HasCompletion
// whenever the corresponding key is present and non-null (including 0).
func (p *PriceLimit) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = PriceLimit{}
		return nil
	}
	var raw struct {
		Prompt     flexiblePriceFloat `json:"prompt"`
		Completion flexiblePriceFloat `json:"completion"`
		Image      flexiblePriceFloat `json:"image"`
		Request    flexiblePriceFloat `json:"request"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("invalid max_price: %w", err)
	}
	var next PriceLimit
	if raw.Prompt.set {
		if !isValidPriceCeiling(raw.Prompt.value) {
			return fmt.Errorf("invalid max_price.prompt: must be a non-negative finite number")
		}
		next.Prompt = raw.Prompt.value
		next.HasPrompt = true
	}
	if raw.Completion.set {
		if !isValidPriceCeiling(raw.Completion.value) {
			return fmt.Errorf("invalid max_price.completion: must be a non-negative finite number")
		}
		next.Completion = raw.Completion.value
		next.HasCompletion = true
	}
	if raw.Image.set {
		if !isValidPriceCeiling(raw.Image.value) {
			return fmt.Errorf("invalid max_price.image: must be a non-negative finite number")
		}
		v := raw.Image.value
		next.Image = &v
	}
	if raw.Request.set {
		if !isValidPriceCeiling(raw.Request.value) {
			return fmt.Errorf("invalid max_price.request: must be a non-negative finite number")
		}
		v := raw.Request.value
		next.Request = &v
	}
	*p = next
	return nil
}

// ProviderPreferences carries OpenRouter-compatible per-request provider
// filtering and ranking directives. Its zero value imposes no restrictions.
type ProviderPreferences struct {
	Order                  []string              `json:"order,omitempty"`
	Only                   []string              `json:"only,omitempty"`
	Ignore                 []string              `json:"ignore,omitempty"`
	AllowFallbacks         *bool                 `json:"allow_fallbacks,omitempty"`
	Sort                   SortOrder             `json:"sort,omitempty"`
	SortPartition          SortPartition         `json:"sort_partition,omitempty"`
	ZDR                    bool                  `json:"zdr,omitempty"`
	DataCollection         DataPolicy            `json:"data_collection,omitempty"`
	MaxPrice               *PriceLimit           `json:"max_price,omitempty"`
	RequireParameters      bool                  `json:"require_parameters,omitempty"`
	RequiredCaps           *RequiredCapabilities `json:"-"`
	Quantizations          []string              `json:"quantizations,omitempty"`
	PreferredMinThroughput *PercentileThreshold  `json:"preferred_min_throughput,omitempty"`
	PreferredMaxLatency    *PercentileThreshold  `json:"preferred_max_latency,omitempty"`
}

type providerPreferencesJSON struct {
	Order                  []string             `json:"order,omitempty"`
	Only                   []string             `json:"only,omitempty"`
	Ignore                 []string             `json:"ignore,omitempty"`
	AllowFallbacks         *bool                `json:"allow_fallbacks,omitempty"`
	Sort                   *SortSpec            `json:"sort,omitempty"`
	SortPartition          SortPartition        `json:"sort_partition,omitempty"`
	ZDR                    bool                 `json:"zdr,omitempty"`
	DataCollection         DataPolicy           `json:"data_collection,omitempty"`
	MaxPrice               *PriceLimit          `json:"max_price,omitempty"`
	RequireParameters      bool                 `json:"require_parameters,omitempty"`
	Quantizations          []string             `json:"quantizations,omitempty"`
	PreferredMinThroughput *PercentileThreshold `json:"preferred_min_throughput,omitempty"`
	PreferredMaxLatency    *PercentileThreshold `json:"preferred_max_latency,omitempty"`
}

// MarshalJSON encodes ProviderPreferences to OpenRouter-compatible wire JSON,
// emitting sort as a plain string when SortPartition is SortPartitionDefault
// or as {"by": ..., "partition": ...} when SortPartition is set.
func (p ProviderPreferences) MarshalJSON() ([]byte, error) {
	if err := validatePreferences(p); err != nil {
		return nil, err
	}
	wire := providerPreferencesJSON{
		Order:                  p.Order,
		Only:                   p.Only,
		Ignore:                 p.Ignore,
		AllowFallbacks:         p.AllowFallbacks,
		ZDR:                    p.ZDR,
		DataCollection:         p.DataCollection,
		MaxPrice:               p.MaxPrice,
		RequireParameters:      p.RequireParameters,
		Quantizations:          p.Quantizations,
		PreferredMinThroughput: p.PreferredMinThroughput,
		PreferredMaxLatency:    p.PreferredMaxLatency,
	}
	if p.Sort != SortDefault || p.SortPartition != SortPartitionDefault {
		wire.Sort = &SortSpec{
			By:        p.Sort,
			Partition: p.SortPartition,
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes OpenRouter-compatible provider routing JSON, including
// both string and object forms of sort as well as flat and percentile forms of
// preferred_min_throughput and preferred_max_latency.
func (p *ProviderPreferences) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = ProviderPreferences{}
		return nil
	}
	var wire providerPreferencesJSON
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	next := ProviderPreferences{
		Order:                  wire.Order,
		Only:                   wire.Only,
		Ignore:                 wire.Ignore,
		AllowFallbacks:         wire.AllowFallbacks,
		SortPartition:          wire.SortPartition,
		ZDR:                    wire.ZDR,
		DataCollection:         wire.DataCollection,
		MaxPrice:               wire.MaxPrice,
		RequireParameters:      wire.RequireParameters,
		Quantizations:          wire.Quantizations,
		PreferredMinThroughput: wire.PreferredMinThroughput,
		PreferredMaxLatency:    wire.PreferredMaxLatency,
	}
	if wire.Sort != nil {
		next.Sort = wire.Sort.By
		if wire.Sort.Partition != SortPartitionDefault {
			next.SortPartition = wire.Sort.Partition
		}
	}
	*p = next
	return nil
}

// EndpointCandidate is an immutable metadata snapshot of a candidate provider
// endpoint used for pure preference filtering and ranking.
//
// HasPricing indicates that InputPricePer1M and OutputPricePer1M represent known
// pricing metadata (including known $0.00 free endpoints). When HasPricing is
// false and both prices are zero (or non-finite/negative), pricing is unknown:
// the candidate is excluded whenever MaxPrice specifies a ceiling and sorted
// after all known-pricing candidates when Sort == SortPrice.
type EndpointCandidate struct {
	Index                    int
	Provider                 string
	Region                   string
	ZeroDataRetention        bool
	HasPricing               bool
	InputPricePer1M          float64
	OutputPricePer1M         float64
	ImagePrice               float64
	RequestPrice             float64
	Latency                  time.Duration
	ThroughputTPS            float64
	Quantization             string
	Tags                     []string
	SupportsTools            *bool
	SupportsStructuredOutput *bool
	SupportsVision           *bool
	SupportsReasoning        *bool
}

func validatePreferences(prefs ProviderPreferences) error {
	if !prefs.Sort.isValid() {
		return fmt.Errorf("invalid sort order value %d", uint8(prefs.Sort))
	}
	if !prefs.SortPartition.isValid() {
		return fmt.Errorf("invalid sort partition value %d", uint8(prefs.SortPartition))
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
		if prefs.MaxPrice.Image != nil && !isValidPriceCeiling(*prefs.MaxPrice.Image) {
			return fmt.Errorf("invalid max_price.image: must be a non-negative finite number")
		}
		if prefs.MaxPrice.Request != nil && !isValidPriceCeiling(*prefs.MaxPrice.Request) {
			return fmt.Errorf("invalid max_price.request: must be a non-negative finite number")
		}
	}
	if err := validatePercentileThreshold("preferred_min_throughput", prefs.PreferredMinThroughput); err != nil {
		return err
	}
	if err := validatePercentileThreshold("preferred_max_latency", prefs.PreferredMaxLatency); err != nil {
		return err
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

func candidateHasKnownPricing(c EndpointCandidate) bool {
	if !isValidPriceCeiling(c.InputPricePer1M) || !isValidPriceCeiling(c.OutputPricePer1M) {
		return false
	}
	return c.HasPricing || c.InputPricePer1M > 0 || c.OutputPricePer1M > 0
}

func candidateHasKnownImagePricing(c EndpointCandidate) bool {
	if !isValidPriceCeiling(c.ImagePrice) {
		return false
	}
	return c.HasPricing || c.ImagePrice > 0
}

func candidateHasKnownRequestPricing(c EndpointCandidate) bool {
	if !isValidPriceCeiling(c.RequestPrice) {
		return false
	}
	return c.HasPricing || c.RequestPrice > 0
}

func exceedsPriceLimit(c EndpointCandidate, limit *PriceLimit) bool {
	if limit == nil {
		return false
	}
	checkPrompt := limit.hasPromptCeiling()
	checkCompletion := limit.hasCompletionCeiling()
	checkImage := limit.hasImageCeiling()
	checkRequest := limit.hasRequestCeiling()
	if !checkPrompt && !checkCompletion && !checkImage && !checkRequest {
		return false
	}
	if checkPrompt || checkCompletion {
		if !candidateHasKnownPricing(c) {
			return true
		}
		if checkPrompt && c.InputPricePer1M > limit.Prompt {
			return true
		}
		if checkCompletion && c.OutputPricePer1M > limit.Completion {
			return true
		}
	}
	if checkImage {
		if !candidateHasKnownImagePricing(c) || c.ImagePrice > *limit.Image {
			return true
		}
	}
	if checkRequest {
		if !candidateHasKnownRequestPricing(c) || c.RequestPrice > *limit.Request {
			return true
		}
	}
	return false
}

func lacksRequiredCapabilities(c EndpointCandidate, req *RequiredCapabilities) bool {
	if req == nil {
		return false
	}
	if req.Tools && c.SupportsTools != nil && !*c.SupportsTools {
		return true
	}
	if req.StructuredOutput && c.SupportsStructuredOutput != nil && !*c.SupportsStructuredOutput {
		return true
	}
	if req.Vision && c.SupportsVision != nil && !*c.SupportsVision {
		return true
	}
	if req.Reasoning && c.SupportsReasoning != nil && !*c.SupportsReasoning {
		return true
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
	hasQuantizations := len(prefs.Quantizations) > 0
	quantizationSet := buildSlugSet(prefs.Quantizations)
	requireZDR := prefs.ZDR || prefs.DataCollection == DataPolicyDeny
	disallowFallbacks := prefs.AllowFallbacks != nil && !*prefs.AllowFallbacks
	minThroughput, hasMinThroughput := prefs.PreferredMinThroughput.EffectiveValue()
	maxLatencySec, hasMaxLatency := prefs.PreferredMaxLatency.EffectiveValue()

	type rankedCandidate struct {
		candidate      EndpointCandidate
		orderRank      int
		softPrefMisses int
		inputPos       int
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
		if hasQuantizations {
			q := normalizeSlug(c.Quantization)
			if q == "" {
				continue
			}
			if _, ok := quantizationSet[q]; !ok {
				continue
			}
		}
		if prefs.RequireParameters && lacksRequiredCapabilities(c, prefs.RequiredCaps) {
			continue
		}
		if exceedsPriceLimit(c, prefs.MaxPrice) {
			continue
		}
		rank := candidateOrderRank(c, orderRanks)
		if hasOrder && disallowFallbacks && rank == math.MaxInt {
			continue
		}
		misses := 0
		if hasMinThroughput {
			if math.IsNaN(c.ThroughputTPS) || math.IsInf(c.ThroughputTPS, 0) || c.ThroughputTPS < minThroughput {
				misses++
			}
		}
		if hasMaxLatency {
			if c.Latency <= 0 || c.Latency.Seconds() > maxLatencySec {
				misses++
			}
		}
		survivors = append(survivors, rankedCandidate{
			candidate:      c,
			orderRank:      rank,
			softPrefMisses: misses,
			inputPos:       pos,
		})
	}

	if len(survivors) == 0 {
		return nil, fmt.Errorf("%w: 0 of %d candidate(s) matched", ErrNoMatchingProvider, len(candidates))
	}

	slices.SortFunc(survivors, func(a, b rankedCandidate) int {
		if c := cmp.Compare(a.orderRank, b.orderRank); c != 0 {
			return c
		}
		if c := cmp.Compare(a.softPrefMisses, b.softPrefMisses); c != 0 {
			return c
		}
		switch prefs.Sort {
		case SortPrice:
			knownA := candidateHasKnownPricing(a.candidate)
			knownB := candidateHasKnownPricing(b.candidate)
			switch {
			case knownA && !knownB:
				return -1
			case !knownA && knownB:
				return 1
			case knownA && knownB:
				totalA := a.candidate.InputPricePer1M + a.candidate.OutputPricePer1M
				totalB := b.candidate.InputPricePer1M + b.candidate.OutputPricePer1M
				if c := compareFloatAsc(totalA, totalB); c != 0 {
					return c
				}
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

	// Per OpenRouter Provider Routing spec: when allow_fallbacks is false,
	// explicit multi-provider order/only lists keep all matching listed
	// providers (unlisted providers were already excluded above). Only when
	// neither order nor only is specified do we pin to the single top-ranked
	// primary provider.
	if disallowFallbacks && !hasOrder && !hasOnly && len(survivors) > 1 {
		survivors = survivors[:1]
	}

	result := make([]EndpointCandidate, len(survivors))
	for i, s := range survivors {
		result[i] = s.candidate
	}
	return result, nil
}
