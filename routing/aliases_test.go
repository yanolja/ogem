package routing

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelAliasResolverNilAndEmpty(t *testing.T) {
	t.Run("nil receiver is fail-safe", func(t *testing.T) {
		var r *ModelAliasResolver
		resolved, matched := r.Resolve("claude-sonnet-4-5-20250929")
		assert.Equal(t, "claude-sonnet-4-5-20250929", resolved)
		assert.False(t, matched)
		assert.Equal(t, 0, r.Len())
		assert.Empty(t, r.Snapshot())
		r.Update(map[string]string{"a": "b"})
	})

	t.Run("empty resolver and empty model", func(t *testing.T) {
		r := NewModelAliasResolver(nil)
		assert.Equal(t, 0, r.Len())

		resolved, matched := r.Resolve("gpt-6.2-sol")
		assert.Equal(t, "gpt-6.2-sol", resolved)
		assert.False(t, matched)

		resolved, matched = r.Resolve("   ")
		assert.Equal(t, "   ", resolved)
		assert.False(t, matched)
	})

	t.Run("ignores blank keys and targets", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"":             "gpt-6.2-sol",
			"   ":          "gpt-6.2-sol",
			"valid-key":    "",
			"valid-key-2":  "   ",
			"gpt-5-codex":  "gpt-6.2-astra",
			" claude-** ":  "gemini-4-carbon",
			"claude-***":   "gemini-4-carbon", // deduplicates collapsed wildcard
			"claude-son*":  "claude-sonnet-5-5",
			"CLAUDE-SON**": "claude-sonnet-5-5",
		})
		assert.Equal(t, 5, r.Len())
		got, ok := r.Resolve("gpt-5-codex")
		assert.True(t, ok)
		assert.Equal(t, "gpt-6.2-astra", got)
	})
}

func TestModelAliasResolverPrecedenceAndVariants(t *testing.T) {
	r := NewModelAliasResolver(map[string]string{
		"claude-sonnet-4-5-20250929": "gemini-4-carbon",
		"claude-opus-4-6":            "gpt-6.2-astra:thinking",
		"gpt-5-codex":                "deepseek-reasoner",
		"claude-sonnet-*":            "gpt-6.2-sol",
		"claude-*-latest":            "claude-sonnet-5-5",
		"claude-*":                   "gpt-6-luna",
		"*-codex":                    "qwen3.8:27b",
		"*":                          "gemini-3.8-flash",
		"gpt-6.2-sol:free":           "qwen3.8:27b",
		"qwen3.8:*":                  "ollama/qwen3.8:27b",
		"@preset/default-code":       "@preset/team-code",
	})

	tests := []struct {
		name        string
		input       string
		wantModel   string
		wantMatched bool
	}{
		{
			name:        "exact case-insensitive match beats all wildcards",
			input:       "Claude-Sonnet-4-5-20250929",
			wantModel:   "gemini-4-carbon",
			wantMatched: true,
		},
		{
			name:        "longest prefix wildcard beats shorter prefix",
			input:       "claude-sonnet-4-6",
			wantModel:   "gpt-6.2-sol",
			wantMatched: true,
		},
		{
			name:        "more literal chars breaks equal prefix tie",
			input:       "claude-haiku-latest",
			wantModel:   "claude-sonnet-5-5",
			wantMatched: true,
		},
		{
			name:        "shorter prefix wildcard beats catch-all",
			input:       "claude-haiku-4-5",
			wantModel:   "gpt-6-luna",
			wantMatched: true,
		},
		{
			name:        "exact match beats suffix wildcard",
			input:       "gpt-5-codex",
			wantModel:   "deepseek-reasoner",
			wantMatched: true,
		},
		{
			name:        "suffix wildcard beats catch-all star",
			input:       "o4-mini-codex",
			wantModel:   "qwen3.8:27b",
			wantMatched: true,
		},
		{
			name:        "catch-all star handles unknown models",
			input:       "some-custom-ide-model",
			wantModel:   "gemini-3.8-flash",
			wantMatched: true,
		},
		{
			name:        "preserves :nitro variant suffix when target has none",
			input:       "claude-sonnet-4-5-20250929:nitro",
			wantModel:   "gemini-4-carbon:nitro",
			wantMatched: true,
		},
		{
			name:        "preserves :exacto variant suffix when target has none",
			input:       "claude-sonnet-4-5-20250929:exacto",
			wantModel:   "gemini-4-carbon:exacto",
			wantMatched: true,
		},
		{
			name:        "preserves :floor variant suffix on wildcard match",
			input:       "claude-sonnet-4-6:floor",
			wantModel:   "gpt-6.2-sol:floor",
			wantMatched: true,
		},
		{
			name:        "preserves :free variant suffix",
			input:       "claude-haiku-4-5:free",
			wantModel:   "gpt-6-luna:free",
			wantMatched: true,
		},
		{
			name:        "preserves :thinking variant suffix (case-normalized)",
			input:       "claude-sonnet-4-6:THINKING",
			wantModel:   "gpt-6.2-sol:thinking",
			wantMatched: true,
		},
		{
			name:        "preserves :online variant suffix",
			input:       "claude-sonnet-4-5-20250929:online",
			wantModel:   "gemini-4-carbon:online",
			wantMatched: true,
		},
		{
			name:        "does not double-append suffix when target already specifies variant",
			input:       "claude-opus-4-6:floor",
			wantModel:   "gpt-6.2-astra:thinking",
			wantMatched: true,
		},
		{
			name:        "exact match including variant takes priority and does not re-append",
			input:       "gpt-6.2-sol:free",
			wantModel:   "qwen3.8:27b",
			wantMatched: true,
		},
		{
			name:        "Ollama tag is matched via wildcard and not treated as OpenRouter variant",
			input:       "qwen3.8:27b",
			wantModel:   "ollama/qwen3.8:27b",
			wantMatched: true,
		},
		{
			name:        "preset alias works without adding bogus suffix",
			input:       "@preset/default-code",
			wantModel:   "@preset/team-code",
			wantMatched: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, matched := r.Resolve(tc.input)
			assert.Equal(t, tc.wantMatched, matched)
			assert.Equal(t, tc.wantModel, got)
		})
	}
}

func TestModelAliasResolverChainingCyclesAndNonMatch(t *testing.T) {
	t.Run("no match preserves original input", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"claude-*": "gemini-4-carbon",
		})
		got, matched := r.Resolve("gpt-6.2-sol")
		assert.False(t, matched)
		assert.Equal(t, "gpt-6.2-sol", got)
	})

	t.Run("single-hop resolution does not re-alias target even if target is also a key", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"hop-0": "hop-1",
			"hop-1": "hop-2",
		})
		got, matched := r.Resolve("hop-0:nitro")
		assert.True(t, matched)
		assert.Equal(t, "hop-1:nitro", got)
	})

	t.Run("2-cycle A->B and B->A swaps cleanly without infinite loop", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"model-a": "model-b",
			"model-b": "model-a",
		})
		gotA, matchedA := r.Resolve("model-a")
		assert.True(t, matchedA)
		assert.Equal(t, "model-b", gotA)

		gotB, matchedB := r.Resolve("model-b")
		assert.True(t, matchedB)
		assert.Equal(t, "model-a", gotB)
	})

	t.Run("self-referencing wildcard fixed point terminates cleanly", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"claude-*": "claude-sonnet-5-5",
		})
		got, matched := r.Resolve("claude-opus-4-6:floor")
		assert.True(t, matched)
		assert.Equal(t, "claude-sonnet-5-5:floor", got)
	})

	t.Run("direct self-alias terminates cleanly", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"gpt-6.2-sol": "gpt-6.2-sol",
		})
		got, matched := r.Resolve("gpt-6.2-sol")
		assert.True(t, matched)
		assert.Equal(t, "gpt-6.2-sol", got)
	})

	t.Run("wildcard rule explicitly matching variant suffix", func(t *testing.T) {
		r := NewModelAliasResolver(map[string]string{
			"llama-*:nitro": "groq-llama-4-scout",
		})
		got, matched := r.Resolve("llama-4-scout:nitro")
		assert.True(t, matched)
		assert.Equal(t, "groq-llama-4-scout", got)
	})

	t.Run("preserveVariantSuffix ignores non-suffix VariantKind", func(t *testing.T) {
		assert.Equal(t, "gpt-6.2-sol", preserveVariantSuffix("gpt-6.2-sol", VariantNone))
		assert.Equal(t, "gpt-6.2-sol", preserveVariantSuffix("gpt-6.2-sol", VariantPreset))
		assert.Equal(t, "@preset/fast", preserveVariantSuffix("@preset/fast", VariantNitro))
	})
}

func TestModelAliasResolverHotReloadSnapshotAndRace(t *testing.T) {
	r := NewModelAliasResolver(map[string]string{
		"claude-sonnet-*": "gemini-4-carbon",
		"gpt-5-codex":     "gpt-6.2-astra",
	})

	snap := r.Snapshot()
	require.Len(t, snap, 2)
	snap["claude-sonnet-*"] = "mutated"
	snap["injected"] = "bad"

	// Mutating Snapshot must never affect resolver internals.
	got, matched := r.Resolve("claude-sonnet-4-6")
	assert.True(t, matched)
	assert.Equal(t, "gemini-4-carbon", got)
	_, matched = r.Resolve("injected")
	assert.False(t, matched)

	// Hot reload via Update atomically swaps rules.
	r.Update(map[string]string{
		"claude-sonnet-*": "deepseek-chat",
	})
	assert.Equal(t, 1, r.Len())
	got, matched = r.Resolve("claude-sonnet-4-6")
	assert.True(t, matched)
	assert.Equal(t, "deepseek-chat", got)
	got, matched = r.Resolve("gpt-5-codex")
	assert.False(t, matched)
	assert.Equal(t, "gpt-5-codex", got)

	// Concurrent Resolve / Update / Snapshot under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 250; j++ {
				if id%2 == 0 {
					r.Update(map[string]string{
						"claude-*":    fmt.Sprintf("target-%d-%d", id, j),
						"gpt-5-codex": "gpt-6.2-astra",
					})
				} else {
					_, _ = r.Resolve("claude-sonnet-4-5:floor")
					_, _ = r.Resolve("gpt-5-codex")
					_ = r.Snapshot()
					_ = r.Len()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestMatchGlobFold(t *testing.T) {
	tests := []struct {
		pattern string
		text    string
		want    bool
	}{
		{"*", "anything", true},
		{"*", "", true},
		{"claude-*", "claude-sonnet-5-5", true},
		{"claude-*", "gpt-6.2-sol", false},
		{"*-codex", "gpt-5-codex", true},
		{"*-codex", "gpt-5-codex-mini", false},
		{"claude-*-2025*", "claude-sonnet-4-5-20250929", true},
		{"claude-*-2025*", "claude-sonnet-4-5-20260101", false},
		{"a*b*c", "axxxbyyyc", true},
		{"a*b*c", "axxxbyyy", false},
		{"exact", "exact", true},
		{"exact", "exact-extra", false},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.want, matchGlobFold(tc.pattern, tc.text), "pattern=%q text=%q", tc.pattern, tc.text)
	}
}
