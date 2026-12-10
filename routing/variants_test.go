package routing

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVariantKindStringSuffixAndIsValid(t *testing.T) {
	tests := []struct {
		kind    VariantKind
		str     string
		suffix  string
		isValid bool
	}{
		{VariantNone, "", "", true},
		{VariantNitro, "nitro", ":nitro", true},
		{VariantFloor, "floor", ":floor", true},
		{VariantFree, "free", ":free", true},
		{VariantThinking, "thinking", ":thinking", true},
		{VariantOnline, "online", ":online", true},
		{VariantPreset, "preset", "", true},
		{VariantExacto, "exacto", ":exacto", true},
		{VariantFast, "fast", ":fast", true},
		{VariantKind(99), "VariantKind(99)", "", false},
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("kind_%d", tc.kind), func(t *testing.T) {
			assert.Equal(t, tc.str, tc.kind.String())
			assert.Equal(t, tc.suffix, tc.kind.Suffix())
			assert.Equal(t, tc.isValid, tc.kind.IsValid())
		})
	}
}

func TestParseModelVariant(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantBase  string
		wantKind  VariantKind
		wantSlug  string
		wantValid bool
	}{
		{
			name:      "empty string",
			raw:       "",
			wantBase:  "",
			wantKind:  VariantNone,
			wantValid: false,
		},
		{
			name:      "whitespace only",
			raw:       "   \t\n ",
			wantBase:  "",
			wantKind:  VariantNone,
			wantValid: false,
		},
		{
			name:      "plain model without variant",
			raw:       "gpt-6.2-sol",
			wantBase:  "gpt-6.2-sol",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "nitro suffix",
			raw:       "gpt-6.2-sol:nitro",
			wantBase:  "gpt-6.2-sol",
			wantKind:  VariantNitro,
			wantValid: true,
		},
		{
			name:      "floor suffix",
			raw:       "gpt-6.2-sol:floor",
			wantBase:  "gpt-6.2-sol",
			wantKind:  VariantFloor,
			wantValid: true,
		},
		{
			name:      "free suffix",
			raw:       "meta-llama/llama-4-scout:free",
			wantBase:  "meta-llama/llama-4-scout",
			wantKind:  VariantFree,
			wantValid: true,
		},
		{
			name:      "thinking suffix",
			raw:       "claude-sonnet-5-5:thinking",
			wantBase:  "claude-sonnet-5-5",
			wantKind:  VariantThinking,
			wantValid: true,
		},
		{
			name:      "online suffix",
			raw:       "gemini-4-carbon:online",
			wantBase:  "gemini-4-carbon",
			wantKind:  VariantOnline,
			wantValid: true,
		},
		{
			name:      "exacto suffix",
			raw:       "openai/gpt-6.2-sol:exacto",
			wantBase:  "openai/gpt-6.2-sol",
			wantKind:  VariantExacto,
			wantValid: true,
		},
		{
			name:      "exacto suffix case insensitive with @batch",
			raw:       "claude-sonnet-5-5:EXACTO@batch",
			wantBase:  "claude-sonnet-5-5@batch",
			wantKind:  VariantExacto,
			wantValid: true,
		},
		{
			name:      "preserves Ollama tag while stripping trailing :exacto",
			raw:       "qwen3.8:27b:exacto",
			wantBase:  "qwen3.8:27b",
			wantKind:  VariantExacto,
			wantValid: true,
		},
		{
			name:      "bare exacto suffix fails closed",
			raw:       ":exacto",
			wantBase:  "",
			wantKind:  VariantExacto,
			wantValid: false,
		},
		{
			name:      "fast suffix",
			raw:       "gemini-3.7-flash:fast",
			wantBase:  "gemini-3.7-flash",
			wantKind:  VariantFast,
			wantValid: true,
		},
		{
			name:      "fast suffix case insensitive with @batch",
			raw:       "claude-sonnet-5-5:FAST@batch",
			wantBase:  "claude-sonnet-5-5@batch",
			wantKind:  VariantFast,
			wantValid: true,
		},
		{
			name:      "preserves Ollama tag while stripping trailing :fast",
			raw:       "qwen3.8:27b:fast",
			wantBase:  "qwen3.8:27b",
			wantKind:  VariantFast,
			wantValid: true,
		},
		{
			name:      "bare fast suffix fails closed",
			raw:       ":fast",
			wantBase:  "",
			wantKind:  VariantFast,
			wantValid: false,
		},
		{
			name:      "case insensitive suffix with surrounding spaces",
			raw:       "  openai/gpt-6.2-astra:NITRO  ",
			wantBase:  "openai/gpt-6.2-astra",
			wantKind:  VariantNitro,
			wantValid: true,
		},
		{
			name:      "preserves @batch before variant suffix",
			raw:       "gpt-6.2-sol@batch:floor",
			wantBase:  "gpt-6.2-sol@batch",
			wantKind:  VariantFloor,
			wantValid: true,
		},
		{
			name:      "preserves @batch after variant suffix",
			raw:       "gpt-6.2-sol:floor@batch",
			wantBase:  "gpt-6.2-sol@batch",
			wantKind:  VariantFloor,
			wantValid: true,
		},
		{
			name:      "preserves uppercase @BATCH after variant suffix",
			raw:       "gpt-6.2-sol:THINKING@BATCH",
			wantBase:  "gpt-6.2-sol@BATCH",
			wantKind:  VariantThinking,
			wantValid: true,
		},
		{
			name:      "preserves @batch without variant",
			raw:       "gpt-6.2-sol@batch",
			wantBase:  "gpt-6.2-sol@batch",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "preserves Ollama qwen tag",
			raw:       "qwen3.8:27b",
			wantBase:  "qwen3.8:27b",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "preserves Ollama llama4 tag",
			raw:       "llama4:scout",
			wantBase:  "llama4:scout",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "preserves Ollama gpt-oss tag",
			raw:       "gpt-oss:20b",
			wantBase:  "gpt-oss:20b",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "preserves Ollama tag while stripping trailing :free",
			raw:       "qwen3.8:27b:free",
			wantBase:  "qwen3.8:27b",
			wantKind:  VariantFree,
			wantValid: true,
		},
		{
			name:      "preserves Bedrock version suffix",
			raw:       "anthropic.claude-sonnet-5-5-v1:0",
			wantBase:  "anthropic.claude-sonnet-5-5-v1:0",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "preserves Bedrock version suffix while stripping :thinking",
			raw:       "us.anthropic.claude-sonnet-5-5-v1:0:thinking",
			wantBase:  "us.anthropic.claude-sonnet-5-5-v1:0",
			wantKind:  VariantThinking,
			wantValid: true,
		},
		{
			name:      "preserves unknown colon suffix",
			raw:       "custom-model:v2-beta",
			wantBase:  "custom-model:v2-beta",
			wantKind:  VariantNone,
			wantValid: true,
		},
		{
			name:      "bare variant suffix fails closed",
			raw:       ":nitro",
			wantBase:  "",
			wantKind:  VariantNitro,
			wantValid: false,
		},
		{
			name:      "bare variant suffix with @batch fails closed",
			raw:       ":floor@batch",
			wantBase:  "",
			wantKind:  VariantFloor,
			wantValid: false,
		},
		{
			name:      "valid preset slug",
			raw:       "@preset/email-copywriter",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "email-copywriter",
			wantValid: true,
		},
		{
			name:      "valid preset slug normalized to lowercase",
			raw:       "@PRESET/Code_Review-v1.2",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "code_review-v1.2",
			wantValid: true,
		},
		{
			name:      "empty preset slug fails closed",
			raw:       "@preset/",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "whitespace preset slug fails closed",
			raw:       "@preset/   ",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "path traversal preset slug fails closed",
			raw:       "@preset/../secret",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "nested slash preset slug fails closed",
			raw:       "@preset/org/slug",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "preset slug with space fails closed",
			raw:       "@preset/bad slug",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "preset slug starting with hyphen fails closed",
			raw:       "@preset/-bad",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "preset slug exceeding max length fails closed",
			raw:       "@preset/" + strings.Repeat("a", maxPresetSlugBytes+1),
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
		{
			name:      "preset slug with double dot fails closed",
			raw:       "@preset/foo..bar",
			wantBase:  "",
			wantKind:  VariantPreset,
			wantSlug:  "",
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseModelVariant(tc.raw)
			assert.Equal(t, tc.wantBase, got.BaseModel)
			assert.Equal(t, tc.wantKind, got.Variant)
			assert.Equal(t, tc.wantSlug, got.PresetSlug)
			assert.Equal(t, tc.wantValid, got.Valid())
		})
	}

	t.Run("invalid VariantKind fails Valid", func(t *testing.T) {
		p := ParsedModelVariant{BaseModel: "gpt-6.2-sol", Variant: VariantKind(42)}
		assert.False(t, p.Valid())
	})
}

func TestApplyVariantToPreferences(t *testing.T) {
	t.Run("nitro sets SortThroughput when SortDefault", func(t *testing.T) {
		in := ProviderPreferences{Only: []string{"groq", "cerebras"}}
		out := ApplyVariantToPreferences(VariantNitro, in)
		assert.Equal(t, SortThroughput, out.Sort)
		assert.Equal(t, SortDefault, in.Sort, "input prefs must not be mutated")
		out.Only[0] = "mutated"
		assert.Equal(t, "groq", in.Only[0], "input slices must not share backing array")
	})

	t.Run("nitro preserves explicit existing sort", func(t *testing.T) {
		in := ProviderPreferences{Sort: SortLatency}
		out := ApplyVariantToPreferences(VariantNitro, in)
		assert.Equal(t, SortLatency, out.Sort)
	})

	t.Run("floor sets SortPrice when SortDefault", func(t *testing.T) {
		in := ProviderPreferences{}
		out := ApplyVariantToPreferences(VariantFloor, in)
		assert.Equal(t, SortPrice, out.Sort)
		assert.Equal(t, SortDefault, in.Sort)
	})

	t.Run("floor preserves explicit existing sort", func(t *testing.T) {
		in := ProviderPreferences{Sort: SortThroughput}
		out := ApplyVariantToPreferences(VariantFloor, in)
		assert.Equal(t, SortThroughput, out.Sort)
	})

	t.Run("free enforces strictly $0/$0 max_price and filters paid endpoints", func(t *testing.T) {
		promptMax := 5.0
		completionMax := 15.0
		allowFallbacks := true
		in := ProviderPreferences{
			Order:          []string{"openai", "ollama"},
			AllowFallbacks: &allowFallbacks,
			MaxPrice:       NewPriceLimit(&promptMax, &completionMax),
		}
		out := ApplyVariantToPreferences(VariantFree, in)
		require.NotNil(t, out.MaxPrice)
		assert.True(t, out.MaxPrice.HasPrompt)
		assert.True(t, out.MaxPrice.HasCompletion)
		assert.Equal(t, 0.0, out.MaxPrice.Prompt)
		assert.Equal(t, 0.0, out.MaxPrice.Completion)

		// Original input MaxPrice and AllowFallbacks remain untouched.
		assert.Equal(t, 5.0, in.MaxPrice.Prompt)
		assert.Equal(t, 15.0, in.MaxPrice.Completion)
		*out.AllowFallbacks = false
		assert.True(t, *in.AllowFallbacks)

		// Verify integration with FilterAndRankCandidates: paid and unknown-price
		// endpoints are excluded; only known $0 endpoints survive.
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "openai", HasPricing: true, InputPricePer1M: 2.5, OutputPricePer1M: 10.0},
			{Index: 1, Provider: "unknown", HasPricing: false},
			{Index: 2, Provider: "ollama", HasPricing: true, InputPricePer1M: 0, OutputPricePer1M: 0},
		}
		survivors, err := FilterAndRankCandidates(candidates, out)
		require.NoError(t, err)
		require.Len(t, survivors, 1)
		assert.Equal(t, "ollama", survivors[0].Provider)
	})

	t.Run("exacto sets RequireParameters true and defensively clones all preference fields", func(t *testing.T) {
		imgCap := 0.05
		reqCap := 0.01
		minTPS := 100.0
		maxLat := 1.5
		in := ProviderPreferences{
			Only:                   []string{"anthropic", "openai"},
			Quantizations:          []string{"fp8", "bf16"},
			MaxPrice:               &PriceLimit{Prompt: 3.0, HasPrompt: true, Image: &imgCap, Request: &reqCap},
			RequiredCaps:           &RequiredCapabilities{Tools: true, StructuredOutput: true},
			PreferredMinThroughput: &PercentileThreshold{Flat: &minTPS},
			PreferredMaxLatency:    &PercentileThreshold{P90: &maxLat},
		}
		out := ApplyVariantToPreferences(VariantExacto, in)
		assert.True(t, out.RequireParameters)
		assert.False(t, in.RequireParameters, "input prefs must not be mutated")

		// Mutate all cloned slices/pointers and verify input remains untouched.
		out.Quantizations[0] = "int4"
		*out.MaxPrice.Image = 99.0
		*out.MaxPrice.Request = 99.0
		out.RequiredCaps.Tools = false
		*out.PreferredMinThroughput.Flat = 1.0
		*out.PreferredMaxLatency.P90 = 99.0

		assert.Equal(t, "fp8", in.Quantizations[0])
		assert.Equal(t, 0.05, *in.MaxPrice.Image)
		assert.Equal(t, 0.01, *in.MaxPrice.Request)
		assert.True(t, in.RequiredCaps.Tools)
		assert.Equal(t, 100.0, *in.PreferredMinThroughput.Flat)
		assert.Equal(t, 1.5, *in.PreferredMaxLatency.P90)

		// Verify integration with FilterAndRankCandidates: non-tool-capable provider excluded.
		exactoPrefs := ApplyVariantToPreferences(VariantExacto, ProviderPreferences{
			RequiredCaps: &RequiredCapabilities{Tools: true},
		})
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "flaky", SupportsTools: boolPtr(false)},
			{Index: 1, Provider: "reliable", SupportsTools: boolPtr(true)},
		}
		survivors, err := FilterAndRankCandidates(candidates, exactoPrefs)
		require.NoError(t, err)
		require.Len(t, survivors, 1)
		assert.Equal(t, "reliable", survivors[0].Provider)
	})

	t.Run("fast sets SortLatency when SortDefault and ranks lowest latency first", func(t *testing.T) {
		in := ProviderPreferences{Only: []string{"vertex", "groq"}}
		out := ApplyVariantToPreferences(VariantFast, in)
		assert.Equal(t, SortLatency, out.Sort)
		assert.Equal(t, SortDefault, in.Sort, "input prefs must not be mutated")
		out.Only[0] = "mutated"
		assert.Equal(t, "vertex", in.Only[0], "input slices must not share backing array")

		candidates := []EndpointCandidate{
			{Index: 0, Provider: "vertex", Latency: 250 * 1e6},
			{Index: 1, Provider: "groq", Latency: 40 * 1e6},
		}
		fastPrefs := ApplyVariantToPreferences(VariantFast, in)
		survivors, err := FilterAndRankCandidates(candidates, fastPrefs)
		require.NoError(t, err)
		require.Len(t, survivors, 2)
		assert.Equal(t, "groq", survivors[0].Provider)
		assert.Equal(t, "vertex", survivors[1].Provider)
	})

	t.Run("fast preserves explicit existing sort", func(t *testing.T) {
		in := ProviderPreferences{Sort: SortPrice}
		out := ApplyVariantToPreferences(VariantFast, in)
		assert.Equal(t, SortPrice, out.Sort)
	})

	t.Run("thinking, online, none, and preset return cloned preferences unchanged", func(t *testing.T) {
		promptCap := 2.0
		in := ProviderPreferences{
			Ignore:   []string{"slow"},
			Sort:     SortLatency,
			ZDR:      true,
			MaxPrice: NewPriceLimit(&promptCap, nil),
		}
		for _, kind := range []VariantKind{VariantNone, VariantThinking, VariantOnline, VariantPreset} {
			out := ApplyVariantToPreferences(kind, in)
			assert.Equal(t, in.Sort, out.Sort)
			assert.Equal(t, in.ZDR, out.ZDR)
			require.NotNil(t, out.MaxPrice)
			assert.Equal(t, 2.0, out.MaxPrice.Prompt)
			out.MaxPrice.Prompt = 99.0
			assert.Equal(t, 2.0, in.MaxPrice.Prompt)
		}
	})
}

func TestVariantHelpers(t *testing.T) {
	assert.Equal(t, "high", VariantReasoningEffort(VariantThinking))
	assert.Equal(t, "", VariantReasoningEffort(VariantNone))
	assert.Equal(t, "", VariantReasoningEffort(VariantNitro))
	assert.Equal(t, "", VariantReasoningEffort(VariantExacto))
	assert.Equal(t, "", VariantReasoningEffort(VariantFast))

	models1 := OnlinePreferredModels()
	require.Contains(t, models1, "sonar-pro")
	models1[0] = "mutated"
	models2 := OnlinePreferredModels()
	assert.Equal(t, "sonar-pro", models2[0], "OnlinePreferredModels must return a defensive copy")
}

func TestPresetRegistry(t *testing.T) {
	t.Run("nil receiver is fail-safe", func(t *testing.T) {
		var reg *PresetRegistry
		def, ok := reg.Lookup("code")
		assert.False(t, ok)
		assert.Equal(t, PresetDefinition{}, def)
		assert.Equal(t, 0, reg.Len())
		assert.Empty(t, reg.Snapshot())
		reg.Update(map[string]PresetDefinition{"code": {Model: "gpt-6.2-sol"}})
	})

	t.Run("lookup, deep defensive copy, update, and invalid slug filtering", func(t *testing.T) {
		temp := float32(0.2)
		maxTok := int32(4096)
		allowFB := false
		promptCap := 1.5

		input := map[string]PresetDefinition{
			"Code-Review": {
				Name:            "Code Review",
				Model:           "claude-sonnet-5-5",
				Models:          []string{"claude-sonnet-5-5", "gpt-6.2-sol"},
				SystemPrompt:    "Review code thoroughly.",
				Temperature:     &temp,
				MaxTokens:       &maxTok,
				ReasoningEffort: "high",
				Provider: &ProviderPreferences{
					Only:           []string{"claude", "openai"},
					AllowFallbacks: &allowFB,
					Sort:           SortLatency,
					MaxPrice:       NewPriceLimit(&promptCap, nil),
				},
				Transforms: []string{"middle-out"},
			},
			"@preset/fast-qa": {
				Name:  "Fast QA",
				Model: "gpt-6-luna",
			},
			"../invalid": {
				Model: "should-be-ignored",
			},
			"": {
				Model: "should-be-ignored",
			},
		}

		reg := NewPresetRegistry(input)
		assert.Equal(t, 2, reg.Len())

		// Mutate input pointers/slices after construction to verify defensive cloning on insert.
		temp = 1.9
		maxTok = 10
		allowFB = true
		input["Code-Review"].Models[0] = "mutated"
		input["Code-Review"].Provider.Only[0] = "mutated"

		// Lookup by slug and by @preset/<slug>, case-insensitively.
		def, ok := reg.Lookup("code-review")
		require.True(t, ok)
		assert.Equal(t, "claude-sonnet-5-5", def.Model)
		assert.Equal(t, []string{"claude-sonnet-5-5", "gpt-6.2-sol"}, def.Models)
		require.NotNil(t, def.Temperature)
		assert.InDelta(t, float32(0.2), *def.Temperature, 1e-6)
		require.NotNil(t, def.MaxTokens)
		assert.Equal(t, int32(4096), *def.MaxTokens)
		require.NotNil(t, def.Provider)
		assert.Equal(t, []string{"claude", "openai"}, def.Provider.Only)
		require.NotNil(t, def.Provider.AllowFallbacks)
		assert.False(t, *def.Provider.AllowFallbacks)
		assert.Equal(t, []string{"middle-out"}, def.Transforms)

		defPrefixed, ok := reg.Lookup("@preset/CODE-REVIEW")
		require.True(t, ok)
		assert.Equal(t, "claude-sonnet-5-5", defPrefixed.Model)

		fastDef, ok := reg.Lookup("fast-qa")
		require.True(t, ok)
		assert.Equal(t, "gpt-6-luna", fastDef.Model)

		// Mutate returned lookup copy and ensure registry remains untouched.
		*def.Temperature = 0.99
		def.Models[0] = "hacked"
		def.Transforms[0] = "hacked"
		def.Provider.Only[0] = "hacked"

		defAgain, ok := reg.Lookup("code-review")
		require.True(t, ok)
		assert.InDelta(t, float32(0.2), *defAgain.Temperature, 1e-6)
		assert.Equal(t, "claude-sonnet-5-5", defAgain.Models[0])
		assert.Equal(t, "middle-out", defAgain.Transforms[0])
		assert.Equal(t, "claude", defAgain.Provider.Only[0])

		// Invalid/unknown lookups fail closed.
		_, ok = reg.Lookup("../invalid")
		assert.False(t, ok)
		_, ok = reg.Lookup("nonexistent")
		assert.False(t, ok)
		_, ok = reg.Lookup("@preset/")
		assert.False(t, ok)

		// Snapshot is also defensively cloned.
		snap := reg.Snapshot()
		require.Len(t, snap, 2)
		snap["code-review"].Models[0] = "snap-mutated"
		defCheck, _ := reg.Lookup("code-review")
		assert.Equal(t, "claude-sonnet-5-5", defCheck.Models[0])

		// Hot-reload Update replaces entries atomically.
		reg.Update(map[string]PresetDefinition{
			"new-preset": {Model: "gemini-4-carbon"},
		})
		assert.Equal(t, 1, reg.Len())
		_, ok = reg.Lookup("code-review")
		assert.False(t, ok)
		newDef, ok := reg.Lookup("new-preset")
		require.True(t, ok)
		assert.Equal(t, "gemini-4-carbon", newDef.Model)
	})

	t.Run("concurrent lookups and hot-reload updates are race-free", func(t *testing.T) {
		reg := NewPresetRegistry(map[string]PresetDefinition{
			"alpha": {Model: "gpt-6.2-sol", Models: []string{"gpt-6.2-sol"}},
		})

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 200; j++ {
					if id%2 == 0 {
						reg.Update(map[string]PresetDefinition{
							"alpha": {Model: fmt.Sprintf("model-%d-%d", id, j), Models: []string{"m1"}},
						})
					} else {
						if def, ok := reg.Lookup("alpha"); ok {
							_ = def.Model
						}
						_ = reg.Snapshot()
						_ = reg.Len()
					}
				}
			}(i)
		}
		wg.Wait()
	})
}
