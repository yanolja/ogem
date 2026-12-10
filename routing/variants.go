package routing

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	presetPrefix       = "@preset/"
	batchSuffix        = "@batch"
	maxPresetSlugBytes = 128
)

// VariantKind is a closed enum identifying OpenRouter-compatible model variant
// suffixes (:nitro, :floor, :free, :thinking, :online, :exacto, :fast) and @preset/<slug>.
type VariantKind uint8

const (
	// VariantNone indicates a standard model identifier with no variant modifier.
	VariantNone VariantKind = iota
	// VariantNitro prioritizes highest throughput (SortThroughput).
	VariantNitro
	// VariantFloor prioritizes lowest price (SortPrice).
	VariantFloor
	// VariantFree restricts routing strictly to $0/token free or local endpoints.
	VariantFree
	// VariantThinking requests elevated ("high") reasoning effort.
	VariantThinking
	// VariantOnline hints preference for web-search-capable endpoints/models.
	VariantOnline
	// VariantPreset indicates a named preset reference ("@preset/<slug>").
	VariantPreset
	// VariantExacto routes strictly to high-reliability providers supporting requested parameters.
	VariantExacto
	// VariantFast prioritizes lowest latency (SortLatency), as in the OpenRouter <model>:fast convention.
	VariantFast
)

// String returns the canonical lowercase name of v.
func (v VariantKind) String() string {
	switch v {
	case VariantNone:
		return ""
	case VariantNitro:
		return "nitro"
	case VariantFloor:
		return "floor"
	case VariantFree:
		return "free"
	case VariantThinking:
		return "thinking"
	case VariantOnline:
		return "online"
	case VariantPreset:
		return "preset"
	case VariantExacto:
		return "exacto"
	case VariantFast:
		return "fast"
	default:
		return fmt.Sprintf("VariantKind(%d)", uint8(v))
	}
}

// Suffix returns the wire suffix (e.g. ":nitro", ":fast") for the seven suffix-based
// variants, or "" for VariantNone, VariantPreset, and invalid values.
func (v VariantKind) Suffix() string {
	switch v {
	case VariantNitro, VariantFloor, VariantFree, VariantThinking, VariantOnline, VariantExacto, VariantFast:
		return ":" + v.String()
	default:
		return ""
	}
}

// IsValid reports whether v is a defined VariantKind enum value.
func (v VariantKind) IsValid() bool {
	return v <= VariantFast
}

// ParsedModelVariant holds the parsed components of a raw model identifier.
type ParsedModelVariant struct {
	BaseModel  string      `json:"base_model"`
	Variant    VariantKind `json:"variant"`
	PresetSlug string      `json:"preset_slug,omitempty"`
}

// Valid reports whether the parsed model variant is well-formed and routable.
// For VariantPreset, PresetSlug must be a valid non-empty slug; for all other
// valid variants, BaseModel must be non-empty.
func (p ParsedModelVariant) Valid() bool {
	if !p.Variant.IsValid() {
		return false
	}
	if p.Variant == VariantPreset {
		return isValidPresetSlug(p.PresetSlug)
	}
	return strings.TrimSpace(p.BaseModel) != ""
}

// ParseModelVariant parses OpenRouter-compatible variant suffixes (:nitro,
// :floor, :free, :thinking, :online, :exacto) and "@preset/<slug>" references from raw.
//
// Only the six canonical variant suffixes are ever stripped; Ollama/local
// parameter tags (e.g. "qwen3.8:27b", "llama4:scout", "gpt-oss:20b") and
// Bedrock version suffixes (e.g. "anthropic.claude-sonnet-5-5-v1:0") are always
// preserved verbatim. "@batch" qualifiers are preserved regardless of whether
// they appear before or after the variant suffix.
func ParseModelVariant(raw string) ParsedModelVariant {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedModelVariant{}
	}

	// Handle "@preset/<slug>" (case-insensitive prefix).
	if len(trimmed) >= len(presetPrefix) && strings.EqualFold(trimmed[:len(presetPrefix)], presetPrefix) {
		slug := strings.ToLower(strings.TrimSpace(trimmed[len(presetPrefix):]))
		if !isValidPresetSlug(slug) {
			return ParsedModelVariant{
				Variant: VariantPreset,
			}
		}
		return ParsedModelVariant{
			Variant:    VariantPreset,
			PresetSlug: slug,
		}
	}

	// Preserve a trailing "@batch" suffix if placed after the variant suffix
	// (e.g. "gpt-6.2-sol:floor@batch" -> BaseModel "gpt-6.2-sol@batch").
	candidate := trimmed
	preservedBatch := ""
	if len(candidate) > len(batchSuffix) && strings.EqualFold(candidate[len(candidate)-len(batchSuffix):], batchSuffix) {
		preservedBatch = candidate[len(candidate)-len(batchSuffix):]
		candidate = candidate[:len(candidate)-len(batchSuffix)]
	}

	if base, kind, ok := stripCanonicalVariantSuffix(candidate); ok {
		if base == "" {
			// Bare suffix such as ":nitro" or ":floor@batch" has no base model;
			// fail closed with empty BaseModel so Valid() returns false.
			return ParsedModelVariant{
				Variant: kind,
			}
		}
		return ParsedModelVariant{
			BaseModel: base + preservedBatch,
			Variant:   kind,
		}
	}

	return ParsedModelVariant{
		BaseModel: trimmed,
		Variant:   VariantNone,
	}
}

func stripCanonicalVariantSuffix(s string) (string, VariantKind, bool) {
	idx := strings.LastIndexByte(s, ':')
	if idx < 0 {
		return s, VariantNone, false
	}
	suffix := s[idx+1:]
	kind, ok := parseCanonicalVariantName(suffix)
	if !ok {
		return s, VariantNone, false
	}
	return strings.TrimSpace(s[:idx]), kind, true
}

func parseCanonicalVariantName(s string) (VariantKind, bool) {
	switch strings.ToLower(s) {
	case "nitro":
		return VariantNitro, true
	case "floor":
		return VariantFloor, true
	case "free":
		return VariantFree, true
	case "thinking":
		return VariantThinking, true
	case "online":
		return VariantOnline, true
	case "exacto":
		return VariantExacto, true
	case "fast":
		return VariantFast, true
	default:
		return VariantNone, false
	}
}

func isValidPresetSlug(slug string) bool {
	if len(slug) == 0 || len(slug) > maxPresetSlugBytes {
		return false
	}
	if strings.Contains(slug, "..") {
		return false
	}
	for i := 0; i < len(slug); i++ {
		b := slug[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

// ApplyVariantToPreferences returns a defensive copy of prefs augmented with
// the routing constraints implied by variant. It never mutates the input prefs.
//
//   - VariantNitro sets Sort = SortThroughput when prefs.Sort == SortDefault.
//   - VariantFloor sets Sort = SortPrice when prefs.Sort == SortDefault.
//   - VariantFree enforces MaxPrice = $0/$0 (free/local endpoints only).
//   - VariantExacto sets RequireParameters = true for high-reliability tool and
//     structured-output routing.
//   - VariantFast sets Sort = SortLatency when prefs.Sort == SortDefault.
func ApplyVariantToPreferences(variant VariantKind, prefs ProviderPreferences) ProviderPreferences {
	out := cloneProviderPreferences(prefs)
	switch variant {
	case VariantNitro:
		if out.Sort == SortDefault {
			out.Sort = SortThroughput
		}
	case VariantFloor:
		if out.Sort == SortDefault {
			out.Sort = SortPrice
		}
	case VariantFree:
		zero := 0.0
		out.MaxPrice = NewPriceLimit(&zero, &zero)
	case VariantExacto:
		out.RequireParameters = true
	case VariantFast:
		if out.Sort == SortDefault {
			out.Sort = SortLatency
		}
	}
	return out
}

// VariantReasoningEffort returns the default reasoning effort directive implied
// by variant ("high" for VariantThinking, "" otherwise).
func VariantReasoningEffort(variant VariantKind) string {
	if variant == VariantThinking {
		return "high"
	}
	return ""
}

var defaultOnlineModels = []string{
	"sonar-pro",
	"sonar-reasoning-pro",
	"sonar",
}

// OnlinePreferredModels returns a fresh copy of the canonical search-capable
// model identifiers preferred when VariantOnline is requested.
func OnlinePreferredModels() []string {
	return slices.Clone(defaultOnlineModels)
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func clonePercentileThreshold(t *PercentileThreshold) *PercentileThreshold {
	if t == nil {
		return nil
	}
	return &PercentileThreshold{
		Flat: cloneFloatPtr(t.Flat),
		P50:  cloneFloatPtr(t.P50),
		P75:  cloneFloatPtr(t.P75),
		P90:  cloneFloatPtr(t.P90),
		P99:  cloneFloatPtr(t.P99),
	}
}

func cloneProviderPreferences(prefs ProviderPreferences) ProviderPreferences {
	out := prefs
	out.Order = slices.Clone(prefs.Order)
	out.Only = slices.Clone(prefs.Only)
	out.Ignore = slices.Clone(prefs.Ignore)
	out.Quantizations = slices.Clone(prefs.Quantizations)
	if prefs.AllowFallbacks != nil {
		v := *prefs.AllowFallbacks
		out.AllowFallbacks = &v
	}
	if prefs.MaxPrice != nil {
		cp := *prefs.MaxPrice
		cp.Image = cloneFloatPtr(prefs.MaxPrice.Image)
		cp.Request = cloneFloatPtr(prefs.MaxPrice.Request)
		out.MaxPrice = &cp
	}
	if prefs.RequiredCaps != nil {
		cp := *prefs.RequiredCaps
		out.RequiredCaps = &cp
	}
	out.PreferredMinThroughput = clonePercentileThreshold(prefs.PreferredMinThroughput)
	out.PreferredMaxLatency = clonePercentileThreshold(prefs.PreferredMaxLatency)
	return out
}

// PresetDefinition defines a reusable OpenRouter-compatible model preset
// referenced via "@preset/<slug>".
type PresetDefinition struct {
	Name            string               `yaml:"name,omitempty" json:"name,omitempty"`
	Model           string               `yaml:"model,omitempty" json:"model,omitempty"`
	Models          []string             `yaml:"models,omitempty" json:"models,omitempty"`
	SystemPrompt    string               `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	Temperature     *float32             `yaml:"temperature,omitempty" json:"temperature,omitempty"`
	MaxTokens       *int32               `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	ReasoningEffort string               `yaml:"reasoning_effort,omitempty" json:"reasoning_effort,omitempty"`
	Provider        *ProviderPreferences `yaml:"provider,omitempty" json:"provider,omitempty"`
	Transforms      []string             `yaml:"transforms,omitempty" json:"transforms,omitempty"`
}

func clonePresetDefinition(def PresetDefinition) PresetDefinition {
	out := def
	out.Models = slices.Clone(def.Models)
	out.Transforms = slices.Clone(def.Transforms)
	if def.Temperature != nil {
		v := *def.Temperature
		out.Temperature = &v
	}
	if def.MaxTokens != nil {
		v := *def.MaxTokens
		out.MaxTokens = &v
	}
	if def.Provider != nil {
		cp := cloneProviderPreferences(*def.Provider)
		out.Provider = &cp
	}
	return out
}

// PresetRegistry is a concurrency-safe, hot-reloadable registry of named
// PresetDefinition entries indexed by normalized lowercase slug.
type PresetRegistry struct {
	mu      sync.RWMutex
	presets map[string]PresetDefinition
}

// NewPresetRegistry constructs a PresetRegistry preloaded with presets.
func NewPresetRegistry(presets map[string]PresetDefinition) *PresetRegistry {
	reg := &PresetRegistry{}
	reg.Update(presets)
	return reg
}

func normalizePresetLookupKey(slug string) (string, bool) {
	trimmed := strings.TrimSpace(slug)
	if len(trimmed) >= len(presetPrefix) && strings.EqualFold(trimmed[:len(presetPrefix)], presetPrefix) {
		trimmed = strings.TrimSpace(trimmed[len(presetPrefix):])
	}
	lower := strings.ToLower(trimmed)
	if !isValidPresetSlug(lower) {
		return "", false
	}
	return lower, true
}

// Lookup returns a defensive copy of the PresetDefinition registered under
// slug (accepting either "<slug>" or "@preset/<slug>", case-insensitive).
// Fails closed with (zero, false) on a nil receiver or invalid/unknown slug.
func (r *PresetRegistry) Lookup(slug string) (PresetDefinition, bool) {
	if r == nil {
		return PresetDefinition{}, false
	}
	key, ok := normalizePresetLookupKey(slug)
	if !ok {
		return PresetDefinition{}, false
	}
	r.mu.RLock()
	def, found := r.presets[key]
	r.mu.RUnlock()
	if !found {
		return PresetDefinition{}, false
	}
	return clonePresetDefinition(def), true
}

// Update atomically replaces the registry contents with defensive copies of all
// valid entries in presets. Invalid slugs are skipped (fail-closed).
func (r *PresetRegistry) Update(presets map[string]PresetDefinition) {
	if r == nil {
		return
	}
	next := make(map[string]PresetDefinition, len(presets))
	// Process keys in sorted order so case-colliding keys resolve deterministically.
	keys := make([]string, 0, len(presets))
	for k := range presets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rawKey := range keys {
		normKey, ok := normalizePresetLookupKey(rawKey)
		if !ok {
			continue
		}
		next[normKey] = clonePresetDefinition(presets[rawKey])
	}

	r.mu.Lock()
	r.presets = next
	r.mu.Unlock()
}

// Snapshot returns a defensive copy of all registered presets.
func (r *PresetRegistry) Snapshot() map[string]PresetDefinition {
	if r == nil {
		return map[string]PresetDefinition{}
	}
	r.mu.RLock()
	out := make(map[string]PresetDefinition, len(r.presets))
	for k, v := range r.presets {
		out[k] = clonePresetDefinition(v)
	}
	r.mu.RUnlock()
	return out
}

// Len returns the number of registered presets.
func (r *PresetRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	n := len(r.presets)
	r.mu.RUnlock()
	return n
}
