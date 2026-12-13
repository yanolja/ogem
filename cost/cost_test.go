package cost

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestDec2026FrontierCatalogPricing(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	tokenCases := []struct {
		model     string
		input     float64
		output    float64
		cached    float64
		ctxWindow int
	}{
		// OpenAI
		{"gpt-6.2-astra", 8.00, 40.00, 0.40, 922000},
		{"gpt-6.2-sol", 2.00, 10.00, 0.10, 922000},
		{"gpt-6-luna", 0.10, 0.50, 0.01, 922000},
		{"gpt-5.6", 5.00, 30.00, 0.50, 1050000},
		{"gpt-5.4", 2.50, 15.00, 0.25, 1050000},
		{"gpt-5.4-mini", 0.75, 4.50, 0.075, 400000},
		{"gpt-5.4-nano", 0.20, 1.25, 0.02, 400000},
		{"text-embedding-3-large", 0.13, 0.00, 0.00, 8191},
		{"text-embedding-3-small", 0.02, 0.00, 0.00, 8191},

		// Anthropic
		{"claude-fable-5-2", 8.00, 40.00, 0.20, 1000000},
		{"claude-opus-5-5", 4.00, 20.00, 0.20, 1000000},
		{"claude-sonnet-5-5", 2.00, 10.00, 0.10, 1000000},
		{"claude-haiku-5-5", 0.10, 0.50, 0.01, 1000000},
		{"claude-opus-4-8", 5.00, 25.00, 0.50, 1000000},
		{"claude-opus-4-6", 5.00, 25.00, 0.50, 1000000},
		{"claude-sonnet-4-6", 3.00, 15.00, 0.30, 1000000},
		{"claude-opus-4-5", 5.00, 25.00, 0.50, 200000},
		{"claude-sonnet-4-5", 3.00, 15.00, 0.30, 200000},
		{"claude-haiku-4-5", 1.00, 5.00, 0.10, 200000},

		// Google Gemini
		{"gemini-4-carbon", 4.00, 20.00, 0.20, 1000000},
		{"gemini-4-argon", 4.00, 20.00, 0.20, 1000000},
		{"gemini-4-neon", 3.00, 15.00, 0.15, 1000000},
		{"gemini-4-hydrogen", 1.50, 7.50, 0.075, 1000000},
		{"gemini-3.8-flash", 0.75, 3.75, 0.075, 1000000},
		{"gemini-3.5-flash-lite", 0.30, 2.50, 0.03, 1000000},
		{"gemini-embedding-2", 0.20, 0.00, 0.00, 8192},

		// xAI
		{"grok-4.7", 2.00, 6.00, 0.50, 500000},
		{"grok-4.6", 2.00, 6.00, 0.50, 500000},
		{"grok-4.20-reasoning", 1.25, 2.50, 0.31, 1000000},
		{"grok-4.20-non-reasoning", 1.25, 2.50, 0.31, 1000000},
		{"grok-code-fast", 1.00, 2.00, 0.25, 256000},

		// Mistral
		{"mistral-large-4-0", 0.70, 2.10, 0.07, 1000000},
		{"mistral-large-latest", 0.70, 2.10, 0.07, 1000000},
		{"mistral-medium-3-5", 1.50, 7.50, 0.15, 256000},
		{"mistral-small-2603", 0.15, 0.60, 0.015, 256000},
		{"mistral-small-latest", 0.15, 0.60, 0.015, 256000},
		{"codestral-latest", 0.30, 0.90, 0.00, 256000},

		// Cohere
		{"command-a-plus-05-2026", 2.50, 10.00, 0.00, 256000},
		{"command-a-03-2025", 2.50, 10.00, 0.00, 256000},
		{"command-a-reasoning-08-2025", 2.50, 10.00, 0.00, 256000},
		{"embed-v4.0", 0.12, 0.00, 0.00, 128000},

		// Groq
		{"openai/gpt-oss-120b", 0.33, 0.71, 0.00, 131072},
		{"openai/gpt-oss-20b", 0.17, 0.36, 0.00, 131072},
		{"qwen/qwen3.8-27b", 0.80, 4.00, 0.00, 131072},

		// DeepSeek
		{"deepseek-chat", 0.28, 0.42, 0.028, 128000},
		{"deepseek-reasoner", 0.55, 2.19, 0.14, 128000},
		{"deepseek-v3", 0.28, 0.42, 0.00, 128000},
		{"deepseek-r1", 0.55, 2.19, 0.00, 128000},

		// Perplexity
		{"sonar", 1.00, 1.00, 0.00, 128000},
		{"sonar-pro", 3.00, 15.00, 0.00, 200000},
		{"sonar-reasoning-pro", 2.00, 8.00, 0.00, 128000},

		// Llama 4 & Open-Weight Cloud Hosts
		{"meta-llama/llama-4-scout-17b-16e-instruct", 0.18, 0.59, 0.00, 1000000},
		{"llama-4-scout-17b-16e-instruct", 0.18, 0.59, 0.00, 1000000},
		{"meta-llama/llama-4-maverick-17b-128e-instruct", 0.27, 0.85, 0.00, 1000000},
		{"llama-4-maverick-17b-128e-instruct", 0.27, 0.85, 0.00, 1000000},
		{"deepseek-ai/deepseek-r1-0528-maas", 0.55, 2.19, 0.00, 128000},

		// Moonshot / Kimi
		{"kimi-k2.5", 0.60, 2.50, 0.15, 256000},

		// Zhipu / GLM
		{"glm-5", 0.50, 2.00, 0.00, 128000},

		// DashScope / Qwen
		{"qwen3.8-27b", 0.40, 1.60, 0.00, 131072},
		{"qwen-max", 1.60, 6.40, 0.00, 131072},

		// Voyage AI embeddings
		{"voyage-4", 0.06, 0.00, 0.00, 32000},
		{"voyage-4-lite", 0.02, 0.00, 0.00, 32000},

		// Jina AI embeddings
		{"jina-embeddings-v4", 0.02, 0.00, 0.00, 32000},
	}

	for _, tc := range tokenCases {
		t.Run(tc.model, func(t *testing.T) {
			p, err := GetModelPricing(tc.model)
			require.NoError(t, err)
			assert.InDelta(t, tc.input, p.InputTokenPrice, 1e-9)
			assert.InDelta(t, tc.output, p.OutputTokenPrice, 1e-9)
			assert.InDelta(t, tc.cached, p.CachedInputTokenCost, 1e-9)
			assert.Equal(t, tc.ctxWindow, p.ContextWindow)
			assert.Equal(t, tc.ctxWindow, ContextWindow("", tc.model))
		})
	}

	t.Run("media and rerank models", func(t *testing.T) {
		imgOpenAI, err := GetModelPricing("gpt-image-1.5")
		require.NoError(t, err)
		require.NotNil(t, imgOpenAI.ImagePricing)
		assert.InDelta(t, 0.04, imgOpenAI.ImagePricing.StandardPrice, 1e-9)

		imgGemini, err := GetModelPricing("gemini-nano-banana-2.1")
		require.NoError(t, err)
		require.NotNil(t, imgGemini.ImagePricing)
		assert.InDelta(t, 0.039, imgGemini.ImagePricing.StandardPrice, 1e-9)

		imgImagen4, err := GetModelPricingForProvider("vertex", "imagen-4.0-generate-001")
		require.NoError(t, err)
		require.NotNil(t, imgImagen4.ImagePricing)
		assert.InDelta(t, 0.04, imgImagen4.ImagePricing.StandardPrice, 1e-9)

		imgImagen4Fast, err := GetModelPricingForProvider("studio", "imagen-4.0-fast-generate-001")
		require.NoError(t, err)
		require.NotNil(t, imgImagen4Fast.ImagePricing)
		assert.InDelta(t, 0.02, imgImagen4Fast.ImagePricing.StandardPrice, 1e-9)

		assert.InDelta(t, 0.08, CalculateImageCost("imagen-4.0-generate-001", nil, 2), 1e-9)
		assert.InDelta(t, 0.06, CalculateImageCost("vertex/imagen-4.0-fast-generate-001", nil, 3), 1e-9)

		assert.InDelta(t, 0.012, CalculateAudioCost("openai", "gpt-4o-transcribe", 2.0, 0), 1e-9)
		assert.InDelta(t, 0.030, CalculateAudioCost("openai", "gpt-4o-mini-tts", 0, 2000), 1e-9)
		assert.InDelta(t, 0.020, CalculateAudioCost("google", "gemini-3.8-flash-tts", 0, 2000), 1e-9)
		assert.InDelta(t, 0.00067, CalculateAudioCost("groq", "whisper-large-v3-turbo", 1.0, 0), 1e-9)
		assert.InDelta(t, 0.00185, CalculateAudioCost("groq", "whisper-large-v3", 1.0, 0), 1e-9)

		assert.InDelta(t, 2.00, CalculateRerankCost("cohere", "rerank-v4.0-pro", 1000), 1e-9)
		assert.InDelta(t, 0.50, CalculateRerankCost("cohere", "rerank-v4.0-fast", 500), 1e-9)
		assert.Equal(t, 0.0, CalculateRerankCost("cohere", "rerank-v4.0-pro", 0))

		assert.InDelta(t, 0.05, CalculateRerankCost("voyage", "rerank-2.5", 1000), 1e-9)
		assert.InDelta(t, 0.10, CalculateRerankCost("voyage", "voyage/rerank-2.5", 2000), 1e-9)
		assert.InDelta(t, 0.05, CalculateRerankCost("jina", "jina-reranker-v2", 1000), 1e-9)
		assert.InDelta(t, 0.025, CalculateRerankCost("jina", "jina/jina-reranker-v2-base-multilingual", 500), 1e-9)

		assert.InDelta(t, 0.06, CalculateEmbeddingCost("voyage-4", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)
		assert.InDelta(t, 0.02, CalculateEmbeddingCost("voyage/voyage-4-lite", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)
		assert.InDelta(t, 0.02, CalculateEmbeddingCost("jina/jina-embeddings-v4", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)
	})

	t.Run("stale 2024/2025 models removed", func(t *testing.T) {
		for _, stale := range []string{
			"gpt-4o",
			"gpt-4o-mini",
			"gemini-2.5-flash",
			"gemini-2.5-pro",
			"claude-3-5-sonnet",
			"claude-3-opus",
			"llama-3.1-70b-versatile",
		} {
			_, err := GetModelPricing(stale)
			assert.Error(t, err, "expected stale model %q to be absent from Dec 2026 catalog", stale)
			assert.Equal(t, 0, ContextWindow("", stale))
		}
	})
}

func TestCalculateDetailedCostAndCaching(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	t.Run("applies cached input discount accurately", func(t *testing.T) {
		// gpt-6.2-sol: input $2.00/M, cached $0.10/M, output $10.00/M, reasoning defaults to output ($10.00/M)
		// 1,000,000 total input with 600,000 cached => 400k * $2 + 600k * $0.10 = $0.80 + $0.06 = $0.86
		// 200,000 output => $2.00
		// 100,000 reasoning => $1.00
		got := CalculateDetailedCost("openai", "gpt-6.2-sol", 1_000_000, 600_000, 200_000, 100_000)
		assert.InDelta(t, 3.86, got, 1e-9)
	})

	t.Run("clamps cachedInputTokens to inputTokens", func(t *testing.T) {
		// cachedInputTokens (2,000,000) > inputTokens (1,000,000) must clamp to 1,000,000 cached, 0 uncached.
		got := CalculateDetailedCost("anthropic", "claude-opus-5-5", 1_000_000, 2_000_000, 0, 0)
		// claude-opus-5-5 cached input = $0.20/M
		assert.InDelta(t, 0.20, got, 1e-9)
	})

	t.Run("clamps negative token counts to zero", func(t *testing.T) {
		got := CalculateDetailedCost("openai", "gpt-6.2-astra", -500, -100, -50, -10)
		assert.Equal(t, 0.0, got)
	})

	t.Run("falls back to input rate when model has no cached discount", func(t *testing.T) {
		// codestral-latest: input $0.30/M, cached unset (0), output $0.90/M
		got := CalculateDetailedCost("mistral", "codestral-latest", 1_000_000, 500_000, 0, 0)
		assert.InDelta(t, 0.30, got, 1e-9)
	})

	t.Run("uses explicit ReasoningTokenCost when configured", func(t *testing.T) {
		UpdateModelPricing("custom", "reasoning-pro", ModelPricing{
			InputTokenPrice:      1.00,
			OutputTokenPrice:     4.00,
			CachedInputTokenCost: 0.20,
			ReasoningTokenCost:   12.00,
			ContextWindow:        512000,
		})
		// 1M input (500k cached) = $0.50 + $0.10 = $0.60
		// 500k output = $2.00
		// 250k reasoning = $3.00
		got := CalculateDetailedCost("custom", "reasoning-pro", 1_000_000, 500_000, 500_000, 250_000)
		assert.InDelta(t, 5.60, got, 1e-9)
		assert.Equal(t, 512000, ContextWindow("custom", "reasoning-pro"))
	})

	t.Run("unknown model falls back to default pricing", func(t *testing.T) {
		got := CalculateDetailedCost("", "totally-unknown-model", 1_000_000, 0, 1_000_000, 0)
		assert.InDelta(t, 3.00, got, 1e-9)
	})
}

func TestCalculateChatCostAndBackwardCompat(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	t.Run("applies cached prompt tokens without double-counting reasoning tokens", func(t *testing.T) {
		// gpt-5.4: input $2.50/M, cached $0.25/M, output $15.00/M (reasoning defaults to $15.00/M)
		// Prompt: 1,000,000 total (400,000 cached) => 600k * 2.50 + 400k * 0.25 = 1.50 + 0.10 = $1.60
		// Completion: 500,000 total including 200,000 reasoning => 300k * 15 + 200k * 15 = $7.50 (NOT $10.50!)
		usage := openai.Usage{
			PromptTokens:     1_000_000,
			CompletionTokens: 500_000,
			PromptTokensDetails: &openai.PromptTokensDetails{
				CachedTokens: 400_000,
			},
			CompletionTokensDetails: &openai.CompletionTokensDetails{
				ReasoningTokens: 200_000,
			},
		}
		got := CalculateChatCost("gpt-5.4", usage)
		assert.InDelta(t, 9.10, got, 1e-9)
	})

	t.Run("CalculateCost helper", func(t *testing.T) {
		// claude-sonnet-5-5: input $2.00/M, output $10.00/M
		got := CalculateCost("claude-sonnet-5-5", 500_000, 250_000)
		assert.InDelta(t, 3.50, got, 1e-9)
	})

	t.Run("CalculateEmbeddingCost", func(t *testing.T) {
		got := CalculateEmbeddingCost("text-embedding-3-large", openai.EmbeddingUsage{TotalTokens: 1_000_000})
		assert.InDelta(t, 0.13, got, 1e-9)
		assert.Equal(t, 0.0, CalculateEmbeddingCost("text-embedding-3-large", openai.EmbeddingUsage{TotalTokens: 0}))
	})

	t.Run("CalculateImageCost handles nil request and modifiers", func(t *testing.T) {
		assert.InDelta(t, 0.08, CalculateImageCost("gpt-image-1.5", nil, 2), 1e-9)
		assert.InDelta(t, 0.039, CalculateImageCost("gemini-nano-banana-2.1", nil, 1), 1e-9)
		assert.Equal(t, 0.0, CalculateImageCost("gpt-image-1.5", nil, 0))

		large := "1792x1024"
		assert.InDelta(t, 0.08, CalculateImageCost("gpt-image-1.5", &openai.ImageGenerationRequest{Size: &large}, 1), 1e-9)
	})

	t.Run("EstimateCost with cached input and reasoning tokens", func(t *testing.T) {
		resp, err := EstimateCost(CostEstimateRequest{
			Model:                      "gemini-4-carbon",
			EstimatedInputTokens:       1_000_000,
			EstimatedCachedInputTokens: 500_000,
			EstimatedOutputTokens:      100_000,
			EstimatedReasoningTokens:   100_000,
		})
		require.NoError(t, err)
		// gemini-4-carbon: input $4, cached $0.20, output $20
		// uncached 500k = $2.00, cached 500k = $0.10, output 100k = $2.00, reasoning 100k = $2.00 => $6.10
		assert.InDelta(t, 2.00, resp.Breakdown.InputCost, 1e-9)
		assert.InDelta(t, 0.10, resp.Breakdown.CachedInputCost, 1e-9)
		assert.InDelta(t, 2.00, resp.Breakdown.OutputCost, 1e-9)
		assert.InDelta(t, 2.00, resp.Breakdown.ReasoningCost, 1e-9)
		assert.InDelta(t, 6.10, resp.EstimatedCost, 1e-9)
	})
}

func TestNormalizeModelNameAndAzurePrefixHandling(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	cases := []struct {
		input string
		want  string
	}{
		// Azure prefixes MUST NOT be shadowed by bare OpenAI model names
		{"azure-gpt-5.4", "azure-gpt-5.4"},
		{"azure-gpt-5.4-mini", "azure-gpt-5.4-mini"},
		{"azure-gpt-5.4-2026-08-01", "azure-gpt-5.4"},
		{"azure/gpt-6.2-sol", "azure-gpt-6.2-sol"},
		{"azure_openai/gpt-6.2-astra", "azure-gpt-6.2-astra"},
		{"AZURE-GPT-6-LUNA", "azure-gpt-6-luna"},

		// Bedrock / Anthropic / Vertex Claude prefixes
		{"us.anthropic.claude-sonnet-5-5-20260514-v1:0", "claude-sonnet-5-5"},
		{"eu.anthropic.claude-opus-5-5-v1:0", "claude-opus-5-5"},
		{"apac.anthropic.claude-haiku-5-5-v1:0", "claude-haiku-5-5"},
		{"global.anthropic.claude-fable-5-2-v1:0", "claude-fable-5-2"},
		{"bedrock/us.anthropic.claude-sonnet-4-6-v1:0", "claude-sonnet-4-6"},
		{"anthropic.claude-opus-4-8-20260301-v1:0", "claude-opus-4-8"},
		{"anthropic/claude-haiku-4-5", "claude-haiku-4-5"},
		{"claude-sonnet-5-5@20260601", "claude-sonnet-5-5"},
		{"claude-opus-5.5", "claude-opus-5-5"},

		// OpenRouter / OpenAI / Google / Vertex / Groq prefixes
		{"openai/gpt-6.2-sol", "gpt-6.2-sol"},
		{"openrouter/openai/gpt-6.2-astra", "gpt-6.2-astra"},
		{"google/gemini-4-carbon", "gemini-4-carbon"},
		{"vertex_ai/gemini-3.8-flash", "gemini-3.8-flash"},
		{"models/gemini-4-hydrogen", "gemini-4-hydrogen"},
		{"x-ai/grok-4.7", "grok-4.7"},
		{"mistralai/mistral-large-4-0", "mistral-large-4-0"},
		{"cohere/command-a-plus-05-2026", "command-a-plus-05-2026"},
		{"openai/gpt-oss-120b", "openai/gpt-oss-120b"},
		{"groq/openai/gpt-oss-20b", "openai/gpt-oss-20b"},
		{"qwen/qwen3.8-27b", "qwen/qwen3.8-27b"},
		{"groq/qwen/qwen3.8-27b", "qwen/qwen3.8-27b"},
	}

	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeModelName(tc.input))
		})
	}

	t.Run("azure pricing falls back to base OpenAI pricing by default and respects azure overrides", func(t *testing.T) {
		p, err := GetModelPricing("azure-gpt-5.4")
		require.NoError(t, err)
		assert.InDelta(t, 2.50, p.InputTokenPrice, 1e-9)

		// Override Azure-specific pricing without mutating OpenAI direct pricing.
		UpdateModelPricing("azure", "gpt-5.4", ModelPricing{
			InputTokenPrice:      2.75,
			OutputTokenPrice:     16.50,
			CachedInputTokenCost: 0.275,
			ContextWindow:        1050000,
		})

		azurePricing, err := GetModelPricing("azure-gpt-5.4")
		require.NoError(t, err)
		assert.InDelta(t, 2.75, azurePricing.InputTokenPrice, 1e-9)

		azureViaProvider := CalculateDetailedCost("azure", "gpt-5.4", 1_000_000, 0, 0, 0)
		assert.InDelta(t, 2.75, azureViaProvider, 1e-9)

		openaiPricing, err := GetModelPricing("gpt-5.4")
		require.NoError(t, err)
		assert.InDelta(t, 2.50, openaiPricing.InputTokenPrice, 1e-9)
	})
}

func TestLoadPricingFile(t *testing.T) {
	t.Cleanup(resetDefaultPricing)

	t.Run("loads ogem native flat JSON", func(t *testing.T) {
		resetDefaultPricing()
		path := filepath.Join(t.TempDir(), "ogem-flat.json")
		content := `{
			"gpt-6.2-sol": {
				"input_token_price": 1.80,
				"output_token_price": 9.00,
				"cached_input_token_cost": 0.09,
				"context_window": 922000,
				"max_output_tokens": 128000
			},
			"custom-internal-v1": {
				"input_token_price": 0.50,
				"output_token_price": 1.50,
				"context_window": 65536
			}
		}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))

		require.NoError(t, LoadPricingFile(path))

		sol, err := GetModelPricing("gpt-6.2-sol")
		require.NoError(t, err)
		assert.InDelta(t, 1.80, sol.InputTokenPrice, 1e-9)
		assert.InDelta(t, 9.00, sol.OutputTokenPrice, 1e-9)
		assert.InDelta(t, 0.09, sol.CachedInputTokenCost, 1e-9)

		custom, err := GetModelPricing("custom-internal-v1")
		require.NoError(t, err)
		assert.InDelta(t, 0.50, custom.InputTokenPrice, 1e-9)
		assert.Equal(t, 65536, ContextWindow("", "custom-internal-v1"))
	})

	t.Run("loads ogem structured providers JSON", func(t *testing.T) {
		resetDefaultPricing()
		path := filepath.Join(t.TempDir(), "ogem-structured.json")
		content := `{
			"version": "2026-12",
			"models": {
				"gpt-6-luna": {
					"input_token_price": 0.08,
					"output_token_price": 0.40,
					"cached_input_token_cost": 0.008,
					"context_window": 922000
				}
			},
			"providers": {
				"azure": {
					"gpt-6.2-sol": {
						"input_token_price": 2.20,
						"output_token_price": 11.00,
						"cached_input_token_cost": 0.11,
						"context_window": 922000
					}
				}
			}
		}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))

		require.NoError(t, LoadPricingFile(path))

		luna, err := GetModelPricing("gpt-6-luna")
		require.NoError(t, err)
		assert.InDelta(t, 0.08, luna.InputTokenPrice, 1e-9)

		assert.InDelta(t, 2.20, CalculateDetailedCost("azure", "gpt-6.2-sol", 1_000_000, 0, 0, 0), 1e-9)
		assert.InDelta(t, 2.00, CalculateDetailedCost("openai", "gpt-6.2-sol", 1_000_000, 0, 0, 0), 1e-9)
	})

	t.Run("loads LiteLLM model_prices_and_context_window.json subset", func(t *testing.T) {
		resetDefaultPricing()
		path := filepath.Join(t.TempDir(), "litellm.json")
		content := `{
			"sample_spec": {
				"max_tokens": "If a single value is specified, it applies to both input and output",
				"input_cost_per_token": "Cost per input token in USD"
			},
			"gpt-6.2-astra": {
				"max_input_tokens": 922000,
				"max_output_tokens": 128000,
				"input_cost_per_token": 0.0000075,
				"output_cost_per_token": 0.000038,
				"cache_read_input_token_cost": 0.000000375,
				"output_cost_per_reasoning_token": 0.000042,
				"litellm_provider": "openai",
				"mode": "chat"
			},
			"vertex_ai/gemini-4-carbon": {
				"max_input_tokens": 1000000,
				"max_output_tokens": 65536,
				"input_cost_per_token": 0.0000045,
				"output_cost_per_token": 0.000022,
				"cache_read_input_token_cost": 0.000000225,
				"litellm_provider": "vertex_ai-language-models",
				"mode": "chat"
			},
			"rerank-custom-v1": {
				"input_cost_per_query": 0.0025,
				"litellm_provider": "cohere",
				"mode": "rerank"
			},
			"tts-custom-v1": {
				"input_cost_per_character": 0.000012,
				"litellm_provider": "openai",
				"mode": "audio_speech"
			},
			"image-custom-v1": {
				"output_cost_per_image": 0.05,
				"litellm_provider": "openai",
				"mode": "image_generation"
			}
		}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))

		require.NoError(t, LoadPricingFile(path))

		astra, err := GetModelPricing("gpt-6.2-astra")
		require.NoError(t, err)
		assert.InDelta(t, 7.50, astra.InputTokenPrice, 1e-9)
		assert.InDelta(t, 38.00, astra.OutputTokenPrice, 1e-9)
		assert.InDelta(t, 0.375, astra.CachedInputTokenCost, 1e-9)
		assert.InDelta(t, 42.00, astra.ReasoningTokenCost, 1e-9)
		assert.Equal(t, 922000, astra.ContextWindow)
		assert.Equal(t, 128000, astra.MaxOutputTokens)

		// Vertex prefixed override must apply to vertex provider without clobbering global gemini-4-carbon
		assert.InDelta(t, 4.50, CalculateDetailedCost("vertex", "gemini-4-carbon", 1_000_000, 0, 0, 0), 1e-9)
		assert.InDelta(t, 4.00, CalculateDetailedCost("studio", "gemini-4-carbon", 1_000_000, 0, 0, 0), 1e-9)

		assert.InDelta(t, 2.50, CalculateRerankCost("cohere", "rerank-custom-v1", 1000), 1e-9)
		assert.InDelta(t, 0.012, CalculateAudioCost("openai", "tts-custom-v1", 0, 1000), 1e-9)
		assert.InDelta(t, 0.05, CalculateImageCost("image-custom-v1", nil, 1), 1e-9)
	})

	t.Run("fails closed on invalid files without mutating catalog", func(t *testing.T) {
		resetDefaultPricing()
		assert.Error(t, LoadPricingFile(""))
		assert.Error(t, LoadPricingFile(filepath.Join(t.TempDir(), "does-not-exist.json")))

		badJSON := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(badJSON, []byte(`{not valid json`), 0600))
		assert.Error(t, LoadPricingFile(badJSON))

		negPrice := filepath.Join(t.TempDir(), "neg.json")
		content := `{
			"gpt-6.2-sol": {
				"input_token_price": 99.0,
				"output_token_price": 99.0
			},
			"bad-model": {
				"input_token_price": -1.0,
				"output_token_price": 2.0
			}
		}`
		require.NoError(t, os.WriteFile(negPrice, []byte(content), 0600))
		assert.Error(t, LoadPricingFile(negPrice))

		// Verify atomic fail-closed: gpt-6.2-sol must still have original $2.00 price.
		sol, err := GetModelPricing("gpt-6.2-sol")
		require.NoError(t, err)
		assert.InDelta(t, 2.00, sol.InputTokenPrice, 1e-9)
	})
}

func TestPricingConcurrencyUnderRace(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	path := filepath.Join(t.TempDir(), "hot-reload.json")
	content := `{
		"gpt-6.2-sol": {
			"input_token_price": 2.00,
			"output_token_price": 10.00,
			"cached_input_token_cost": 0.10,
			"context_window": 922000
		}
	}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	var wg sync.WaitGroup
	const workers = 8
	const iters = 100

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range iters {
				switch (id + j) % 4 {
				case 0:
					UpdateModelPricing("openai", "gpt-6.2-sol", ModelPricing{
						InputTokenPrice:      2.00 + float64(j%3)*0.01,
						OutputTokenPrice:     10.00,
						CachedInputTokenCost: 0.10,
						ContextWindow:        922000,
					})
				case 1:
					_ = LoadPricingFile(path)
				case 2:
					c := CalculateDetailedCost("openai", "gpt-6.2-sol", 100_000, 40_000, 20_000, 5_000)
					assert.Greater(t, c, 0.0)
					assert.Equal(t, 922000, ContextWindow("openai", "gpt-6.2-sol"))
				default:
					_, err := GetModelPricing("us.anthropic.claude-sonnet-5-5-v1:0")
					assert.NoError(t, err)
					c := CalculateChatCost("gemini-4-carbon", openai.Usage{
						PromptTokens:     1000,
						CompletionTokens: 500,
						PromptTokensDetails: &openai.PromptTokensDetails{
							CachedTokens: 200,
						},
					})
					assert.Greater(t, c, 0.0)
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestExtendedProvidersAndOpenWeightCloudHosts(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	openWeightProviders := []string{
		"together",
		"fireworks",
		"cerebras",
		"sambanova",
		"deepinfra",
		"nebius",
		"novita",
		"nvidia",
		"cloudflare",
		"modelgarden",
		"scaleway",
		"ovhcloud",
		"baseten",
		"friendli",
		"lambda",
		"hyperbolic",
		"crusoe",
		"siliconflow",
	}

	for _, prov := range openWeightProviders {
		t.Run(prov, func(t *testing.T) {
			scout, err := GetModelPricingForProvider(prov, "meta-llama/llama-4-scout-17b-16e-instruct")
			require.NoError(t, err)
			assert.InDelta(t, 0.18, scout.InputTokenPrice, 1e-9)
			assert.InDelta(t, 0.59, scout.OutputTokenPrice, 1e-9)
			assert.Equal(t, 1000000, scout.ContextWindow)

			maverick, err := GetModelPricingForProvider(prov, "llama-4-maverick-17b-128e-instruct")
			require.NoError(t, err)
			assert.InDelta(t, 0.27, maverick.InputTokenPrice, 1e-9)
			assert.InDelta(t, 0.85, maverick.OutputTokenPrice, 1e-9)
			assert.Equal(t, 1000000, maverick.ContextWindow)

			qwen, err := GetModelPricingForProvider(prov, "qwen/qwen3.8-27b")
			require.NoError(t, err)
			assert.InDelta(t, 0.40, qwen.InputTokenPrice, 1e-9)
			assert.InDelta(t, 1.60, qwen.OutputTokenPrice, 1e-9)
			assert.Equal(t, 131072, qwen.ContextWindow)

			qwenBare, err := GetModelPricingForProvider(prov, "qwen3.8-27b")
			require.NoError(t, err)
			assert.InDelta(t, 0.40, qwenBare.InputTokenPrice, 1e-9)
			assert.InDelta(t, 1.60, qwenBare.OutputTokenPrice, 1e-9)

			maas, err := GetModelPricingForProvider(prov, "deepseek-ai/deepseek-r1-0528-maas")
			require.NoError(t, err)
			assert.InDelta(t, 0.55, maas.InputTokenPrice, 1e-9)
			assert.InDelta(t, 2.19, maas.OutputTokenPrice, 1e-9)
			assert.Equal(t, 128000, maas.ContextWindow)
		})
	}

	t.Run("provider-specific qwen3.8-27b pricing distinguishes groq from dashscope and open-weight hosts", func(t *testing.T) {
		assert.InDelta(t, 4.80, CalculateDetailedCost("groq", "qwen/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 4.80, CalculateDetailedCost("", "groq/qwen/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 2.00, CalculateDetailedCost("dashscope", "qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 2.00, CalculateDetailedCost("", "dashscope/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 2.00, CalculateDetailedCost("", "together/qwen/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 2.00, CalculateDetailedCost("", "accounts/fireworks/models/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9)
	})

	t.Run("deepseek and moonshot cached input discounts", func(t *testing.T) {
		// deepseek-chat: 1M input (500k cached @ $0.028, 500k uncached @ $0.28) + 1M output ($0.42)
		// = $0.14 + $0.014 + $0.42 = $0.574
		assert.InDelta(t, 0.574, CalculateDetailedCost("deepseek", "deepseek-chat", 1_000_000, 500_000, 1_000_000, 0), 1e-9)

		// deepseek-reasoner: 1M input (500k cached @ $0.14, 500k uncached @ $0.55) + 500k output ($1.095) + 500k reasoning ($1.095)
		// = $0.275 + $0.07 + $2.19 = $2.535
		assert.InDelta(t, 2.535, CalculateDetailedCost("deepseek", "deepseek-reasoner", 1_000_000, 500_000, 500_000, 500_000), 1e-9)

		// kimi-k2.5: 1M input (600k cached @ $0.15, 400k uncached @ $0.60) + 1M output ($2.50)
		// = $0.24 + $0.09 + $2.50 = $2.83
		assert.InDelta(t, 2.83, CalculateDetailedCost("moonshot", "kimi-k2.5", 1_000_000, 600_000, 1_000_000, 0), 1e-9)
	})

	t.Run("perplexity, zhipu, and dashscope qwen-max cost calculations", func(t *testing.T) {
		assert.InDelta(t, 2.00, CalculateDetailedCost("perplexity", "sonar", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 18.00, CalculateDetailedCost("perplexity", "sonar-pro", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 10.00, CalculateDetailedCost("perplexity", "sonar-reasoning-pro", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 2.50, CalculateDetailedCost("zhipu", "glm-5", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 8.00, CalculateDetailedCost("dashscope", "qwen-max", 1_000_000, 0, 1_000_000, 0), 1e-9)
	})
}

func TestLocalZeroCostProvidersAndOverrides(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	localProviders := []string{
		"ollama",
		"vllm",
		"lmstudio",
		"sglang",
		"llamacpp",
		"llamafile",
		"docker",
		"xinference",
		"infinity",
		"localai",
		"triton",
		"oobabooga",
		"lemonade",
	}

	for _, prov := range localProviders {
		t.Run(prov+" returns zero cost by default", func(t *testing.T) {
			// Known cloud model run locally: $0.00 cost, preserves context window metadata.
			p, err := GetModelPricingForProvider(prov, "deepseek-r1")
			require.NoError(t, err)
			assert.Equal(t, 0.0, p.InputTokenPrice)
			assert.Equal(t, 0.0, p.OutputTokenPrice)
			assert.Equal(t, 0.0, p.CachedInputTokenCost)
			assert.Equal(t, 128000, p.ContextWindow)
			assert.Equal(t, 0.0, CalculateDetailedCost(prov, "deepseek-r1", 1_000_000, 200_000, 500_000, 100_000))

			// Prefixed known model run locally (hits normalized lookup branch).
			pNorm, err := GetModelPricingForProvider(prov, "meta-llama/llama-4-scout-17b-16e-instruct")
			require.NoError(t, err)
			assert.Equal(t, 0.0, pNorm.InputTokenPrice)
			assert.Equal(t, 1000000, pNorm.ContextWindow)
			assert.Equal(t, 0.0, CalculateDetailedCost(prov, "meta-llama/llama-4-scout-17b-16e-instruct", 1_000_000, 0, 1_000_000, 0))

			// Unknown local custom model: $0.00 (NOT fallback $1/$2).
			pCustom, err := GetModelPricingForProvider(prov, "my-local-gguf-q4")
			require.NoError(t, err)
			assert.Equal(t, 0.0, pCustom.InputTokenPrice)
			assert.Equal(t, 0.0, pCustom.OutputTokenPrice)
			assert.Equal(t, 0, pCustom.ContextWindow)
			assert.Equal(t, 0.0, CalculateDetailedCost(prov, "my-local-gguf-q4", 1_000_000, 0, 1_000_000, 0))

			// EstimateCost, audio, rerank all $0.00 for local providers.
			est, err := EstimateCost(CostEstimateRequest{
				Provider:              prov,
				Model:                 "deepseek-r1",
				EstimatedInputTokens:  1_000_000,
				EstimatedOutputTokens: 500_000,
			})
			require.NoError(t, err)
			assert.Equal(t, 0.0, est.EstimatedCost)
			assert.Equal(t, 0.0, CalculateAudioCost(prov, "whisper-large-v3", 5.0, 0))
			assert.Equal(t, 0.0, CalculateRerankCost(prov, "rerank-2.5", 1000))

			// Empty model still returns error.
			_, err = GetModelPricingForProvider(prov, "")
			assert.Error(t, err)
		})
	}

	t.Run("prefixed local model names without explicit provider return zero cost", func(t *testing.T) {
		for _, prov := range localProviders {
			assert.Equal(t, 0.0, CalculateCost(prov+"/deepseek-r1", 1_000_000, 1_000_000), "chat cost for %s", prov)
			assert.Equal(t, 0.0, CalculateCost(prov+"/custom-lora-7b", 1_000_000, 1_000_000), "custom chat cost for %s", prov)
			assert.Equal(t, 0.0, CalculateEmbeddingCost(prov+"/nomic-embed-text", openai.EmbeddingUsage{TotalTokens: 1_000_000}), "embedding cost for %s", prov)
			assert.Equal(t, 0.0, CalculateImageCost(prov+"/flux-dev", nil, 2), "image cost for %s", prov)
			assert.Equal(t, 128000, ContextWindow("", prov+"/deepseek-r1"), "context window preserved for %s", prov)
		}
	})

	t.Run("explicit LoadPricingFile override takes precedence over zero-cost local defaults", func(t *testing.T) {
		resetDefaultPricing()
		structuredPath := filepath.Join(t.TempDir(), "local-override.json")
		structured := `{
			"providers": {
				"vllm": {
					"llama-4-scout-17b-16e-instruct": {
						"input_token_price": 0.05,
						"output_token_price": 0.10,
						"context_window": 1000000
					}
				},
				"lmstudio": {
					"custom-gpu-model": {
						"input_token_price": 0.02,
						"output_token_price": 0.04
					}
				}
			}
		}`
		require.NoError(t, os.WriteFile(structuredPath, []byte(structured), 0600))
		require.NoError(t, LoadPricingFile(structuredPath))

		// Overridden models return configured internal chargeback rates.
		assert.InDelta(t, 0.15, CalculateDetailedCost("vllm", "llama-4-scout-17b-16e-instruct", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 0.06, CalculateDetailedCost("lmstudio", "custom-gpu-model", 1_000_000, 0, 1_000_000, 0), 1e-9)

		// Non-overridden local models remain $0.00.
		assert.Equal(t, 0.0, CalculateDetailedCost("vllm", "deepseek-r1", 1_000_000, 0, 1_000_000, 0))
		assert.Equal(t, 0.0, CalculateDetailedCost("ollama", "llama-4-scout-17b-16e-instruct", 1_000_000, 0, 1_000_000, 0))

		// Flat/LiteLLM file with ollama/ prefix overrides ollama without clobbering global deepseek-r1.
		flatPath := filepath.Join(t.TempDir(), "ollama-litellm.json")
		flat := `{
			"ollama/deepseek-r1": {
				"input_cost_per_token": 0.00000003,
				"output_cost_per_token": 0.00000006,
				"litellm_provider": "ollama_chat"
			}
		}`
		require.NoError(t, os.WriteFile(flatPath, []byte(flat), 0600))
		require.NoError(t, LoadPricingFile(flatPath))

		assert.InDelta(t, 0.09, CalculateDetailedCost("ollama", "deepseek-r1", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 0.09, CalculateCost("ollama/deepseek-r1", 1_000_000, 1_000_000), 1e-9)
		// Global cloud deepseek-r1 must remain untouched ($0.55 + $2.19 = $2.74).
		assert.InDelta(t, 2.74, CalculateDetailedCost("deepseek", "deepseek-r1", 1_000_000, 0, 1_000_000, 0), 1e-9)

		// UpdateModelPricing override on newly added local engines (e.g., sglang, localai) takes precedence.
		UpdateModelPricing("sglang", "deepseek-r1", ModelPricing{
			InputTokenPrice:  0.04,
			OutputTokenPrice: 0.08,
			ContextWindow:    128000,
		})
		assert.InDelta(t, 0.12, CalculateDetailedCost("sglang", "deepseek-r1", 1_000_000, 0, 1_000_000, 0), 1e-9)
		assert.InDelta(t, 0.12, CalculateCost("sglang/deepseek-r1", 1_000_000, 1_000_000), 1e-9)
		// Non-overridden sibling local engines stay $0.00.
		assert.Equal(t, 0.0, CalculateCost("llamacpp/deepseek-r1", 1_000_000, 1_000_000))
		assert.Equal(t, 0.0, CalculateCost("lemonade/deepseek-r1", 1_000_000, 1_000_000))

		// Flat pricing file with sglang/ prefix does not clobber global cloud pricing.
		sglangPath := filepath.Join(t.TempDir(), "sglang-flat.json")
		sglangFlat := `{
			"sglang/solar-pro2": {
				"input_token_price": 0.01,
				"output_token_price": 0.02
			}
		}`
		require.NoError(t, os.WriteFile(sglangPath, []byte(sglangFlat), 0600))
		require.NoError(t, LoadPricingFile(sglangPath))
		assert.InDelta(t, 0.03, CalculateCost("sglang/solar-pro2", 1_000_000, 1_000_000), 1e-9)
		assert.InDelta(t, 1.00, CalculateDetailedCost("upstage", "solar-pro2", 1_000_000, 0, 1_000_000, 0), 1e-9)
	})
}

func TestNewProviderPrefixNormalization(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"   ", ""},
		{"vertex/gemini-4-carbon", "gemini-4-carbon"},
		{"studio/imagen-4.0-fast-generate-001", "imagen-4.0-fast-generate-001"},
		{"vertex/imagen-4.0-generate-001", "imagen-4.0-generate-001"},
		{"deepseek/deepseek-chat", "deepseek-chat"},
		{"deepseek/deepseek-reasoner", "deepseek-reasoner"},
		{"deepseek/deepseek-v3-20260301", "deepseek-v3"},
		{"deepseek/deepseek-r1", "deepseek-r1"},
		{"together/meta-llama/Llama-4-Scout-17B-16E-Instruct", "llama-4-scout-17b-16e-instruct"},
		{"together_ai/meta-llama/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"fireworks/accounts/fireworks/models/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"accounts/fireworks/models/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"perplexity/sonar", "sonar"},
		{"perplexity/sonar-20260501", "sonar"},
		{"perplexity/sonar-pro", "sonar-pro"},
		{"perplexity/sonar-reasoning-pro", "sonar-reasoning-pro"},
		{"cerebras/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"sambanova/meta-llama/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"deepinfra/meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"nebius/deepseek-ai/deepseek-r1", "deepseek-r1"},
		{"novita/deepseek/deepseek-v3", "deepseek-v3"},
		{"nvidia/meta/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"cloudflare/@cf/meta/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"@cf/meta/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"dashscope/qwen3.8-27b", "qwen/qwen3.8-27b"},
		{"dashscope/qwen-max-2026-01-25", "qwen-max"},
		{"moonshot/kimi-k2.5", "kimi-k2.5"},
		{"moonshotai/kimi-k2-5", "kimi-k2.5"},
		{"zhipu/glm-5", "glm-5"},
		{"zhipu/glm-5-20260501", "glm-5"},
		{"voyage/voyage-4", "voyage-4"},
		{"voyage/voyage-4-lite", "voyage-4-lite"},
		{"voyage/rerank-2.5", "rerank-2.5"},
		{"jina/jina-embeddings-v4", "jina-embeddings-v4"},
		{"jina/jina-reranker-v2", "jina-reranker-v2"},
		{"modelgarden/meta/llama-4-scout-17b-16e-instruct-maas", "llama-4-scout-17b-16e-instruct"},
		{"modelgarden/deepseek-ai/deepseek-r1-0528-maas", "deepseek-ai/deepseek-r1-0528-maas"},
		{"meta/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"ollama/deepseek-r1", "deepseek-r1"},
		{"vllm/meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"lmstudio/qwen-max", "qwen-max"},
		{"qwen/qwen-max", "qwen-max"},
		{"openrouter/deepseek/deepseek-chat", "deepseek-chat"},
		{"custom-sonar-v2", "custom-sonar-v2"},

		// Expanded 138-provider catalog prefixes & flagship normalization
		{"upstage/solar-pro2", "solar-pro2"},
		{"upstage/solar-pro-2", "solar-pro2"},
		{"upstage/solar-mini", "solar-mini"},
		{"upstage/embedding-passage", "embedding-passage"},
		{"minimax/minimax-m1", "minimax-m1"},
		{"openrouter/minimax/minimax-m1", "minimax-m1"},
		{"minimax/minimax-text-01", "minimax-text-01"},
		{"ai21/jamba-large", "jamba-large"},
		{"ai21/jamba-mini", "jamba-mini"},
		{"amazon_nova/nova-2-pro-v1", "nova-2-pro-v1"},
		{"bedrock/us.amazon.nova-2-pro-v1:0", "nova-2-pro-v1"},
		{"amazon_nova/nova-2-lite-v1", "nova-2-lite-v1"},
		{"amazon_nova/nova-micro-v1", "nova-micro-v1"},
		{"bedrock/amazon.nova-micro-v1:0", "nova-micro-v1"},
		{"inception/mercury-coder-small", "mercury-coder-small"},
		{"inception/mercury", "mercury"},
		{"inception/mercury-20260501", "mercury"},
		{"custom-mercury-v2", "custom-mercury-v2"},
		{"reka/reka-flash-3", "reka-flash-3"},
		{"reka/reka-core", "reka-core"},
		{"writer/palmyra-x5", "palmyra-x5"},
		{"writer/palmyra-x4", "palmyra-x4"},
		{"stepfun/step-2-mini", "step-2-mini"},
		{"stepfun/step-2-16k", "step-2-16k"},
		{"volcengine/doubao-1.5-pro-32k", "doubao-1.5-pro-32k"},
		{"volcengine/doubao-1-5-pro-32k", "doubao-1.5-pro-32k"},
		{"tencent/hunyuan-turbo", "hunyuan-turbo"},
		{"zai/glm-5", "glm-5"},
		{"sarvam/sarvam-m", "sarvam-m"},
		{"watsonx/ibm/granite-4-h-small", "ibm/granite-4-h-small"},
		{"watsonx/granite-4-h-small", "ibm/granite-4-h-small"},
		{"watsonx/ibm/granite-3-8b-instruct", "ibm/granite-3-8b-instruct"},
		{"bfl/flux-pro-1.1", "flux-pro-1.1"},
		{"bfl/flux-pro-1.1-ultra", "flux-pro-1.1-ultra"},
		{"bfl/flux-kontext-pro", "flux-kontext-pro"},
		{"bfl/flux-dev", "flux-dev"},
		{"elevenlabs/eleven_multilingual_v2", "eleven_multilingual_v2"},
		{"elevenlabs/eleven_flash_v2_5", "eleven_flash_v2_5"},
		{"elevenlabs/scribe_v1", "scribe_v1"},
		{"deepgram/nova-3", "nova-3"},
		{"deepgram/nova-3-20260501", "nova-3"},
		{"custom-nova-3-model", "custom-nova-3-model"},
		{"deepgram/aura-2-thalia-en", "aura-2-thalia-en"},
		{"scaleway/meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"ovhcloud/deepseek-ai/deepseek-r1", "deepseek-r1"},
		{"baseten/qwen/qwen3.8-27b", "qwen/qwen3.8-27b"},
		{"friendli/meta-llama/llama-4-maverick-17b-128e-instruct", "llama-4-maverick-17b-128e-instruct"},
		{"lambda/deepseek-r1", "deepseek-r1"},
		{"hyperbolic/qwen/qwen-max", "qwen-max"},
		{"crusoe/meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"siliconflow/deepseek-ai/deepseek-v3", "deepseek-v3"},
		{"sglang/deepseek-r1", "deepseek-r1"},
		{"llamacpp/meta-llama/llama-4-scout-17b-16e-instruct", "llama-4-scout-17b-16e-instruct"},
		{"llamafile/qwen-max", "qwen-max"},
		{"docker/deepseek-v3", "deepseek-v3"},
		{"xinference/qwen3.8-27b", "qwen/qwen3.8-27b"},
		{"infinity/jina-embeddings-v4", "jina-embeddings-v4"},
		{"localai/flux-dev", "flux-dev"},
		{"triton/ibm/granite-3-8b-instruct", "ibm/granite-3-8b-instruct"},
		{"oobabooga/solar-mini", "solar-mini"},
		{"lemonade/sarvam-m", "sarvam-m"},
	}

	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeModelName(tc.input))
		})
	}
}

func TestEdgeCasesAndFullBranchCoverage(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	t.Run("legacy ReasoningTokenPrice and empty UpdateModelPricing", func(t *testing.T) {
		assert.InDelta(t, 9.0, effectiveReasoningRate(ModelPricing{
			OutputTokenPrice:    3.0,
			ReasoningTokenPrice: 9.0,
		}), 1e-9)

		// Empty model name is a safe no-op.
		UpdateModelPricing("", "   ", ModelPricing{InputTokenPrice: 1.0})

		// Legacy ReasoningTokenPrice normalized into ReasoningTokenCost and raw != normalized stored.
		UpdateModelPricing("", "openai/gpt-6.2-sol", ModelPricing{
			InputTokenPrice:     2.25,
			OutputTokenPrice:    10.0,
			ReasoningTokenPrice: 14.0,
		})
		p, err := GetModelPricing("gpt-6.2-sol")
		require.NoError(t, err)
		assert.InDelta(t, 2.25, p.InputTokenPrice, 1e-9)
		assert.InDelta(t, 14.0, p.ReasoningTokenCost, 1e-9)
	})

	t.Run("azure lookup branches", func(t *testing.T) {
		resetDefaultPricing()
		// Direct global azure-* entry accessed via provider="azure".
		UpdateModelPricing("", "azure-gpt-5.4-mini", ModelPricing{
			InputTokenPrice:  0.90,
			OutputTokenPrice: 5.00,
		})
		p, err := GetModelPricingForProvider("azure", "gpt-5.4-mini")
		require.NoError(t, err)
		assert.InDelta(t, 0.90, p.InputTokenPrice, 1e-9)

		// Provider-scoped azure entry accessed via dated model and azure- prefix.
		UpdateModelPricing("azure", "gpt-5.4", ModelPricing{
			InputTokenPrice:  3.10,
			OutputTokenPrice: 17.0,
		})
		pDated, err := GetModelPricingForProvider("azure", "gpt-5.4-2026-08-01")
		require.NoError(t, err)
		assert.InDelta(t, 3.10, pDated.InputTokenPrice, 1e-9)

		pPrefixed, err := GetModelPricingForProvider("azure", "azure-gpt-5.4")
		require.NoError(t, err)
		assert.InDelta(t, 3.10, pPrefixed.InputTokenPrice, 1e-9)
	})

	t.Run("negative usage clamping and unknown model fallbacks", func(t *testing.T) {
		resetDefaultPricing()
		assert.Equal(t, 0.0, CalculateChatCost("gpt-6.2-sol", openai.Usage{
			PromptTokens:     0,
			CompletionTokens: -10,
			CompletionTokensDetails: &openai.CompletionTokensDetails{
				ReasoningTokens: -5,
			},
		}))

		// Unknown embedding model uses $0.10/M fallback.
		assert.InDelta(t, 0.10, CalculateEmbeddingCost("unknown-embed-model", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)

		// Unknown image model and non-image model use $0.04/image fallback.
		assert.InDelta(t, 0.08, CalculateImageCost("unknown-image-model", nil, 2), 1e-9)
		assert.InDelta(t, 0.04, CalculateImageCost("gpt-6.2-sol", nil, 1), 1e-9)

		// HD quality and 512x512 size modifiers.
		UpdateModelPricing("", "custom-hd-img", ModelPricing{
			ImagePricing: &ImagePricing{
				StandardPrice: 0.04,
				HDPrice:       0.08,
			},
		})
		hd := "HD"
		small := "512x512"
		tall := "1024x1792"
		assert.InDelta(t, 0.04, CalculateImageCost("custom-hd-img", &openai.ImageGenerationRequest{Quality: &hd, Size: &small}, 1), 1e-9)
		assert.InDelta(t, 0.16, CalculateImageCost("custom-hd-img", &openai.ImageGenerationRequest{Quality: &hd, Size: &tall}, 1), 1e-9)

		// Audio and rerank return 0 for unknown or non-matching models.
		assert.Equal(t, 0.0, CalculateAudioCost("openai", "unknown-audio", 2.0, 1000))
		assert.Equal(t, 0.0, CalculateAudioCost("openai", "gpt-6.2-sol", 2.0, 1000))
		assert.Equal(t, 0.0, CalculateRerankCost("cohere", "unknown-rerank", 1000))
		assert.Equal(t, 0.0, CalculateRerankCost("cohere", "gpt-6.2-sol", 1000))
	})

	t.Run("EstimateCost error and image estimation with provider override", func(t *testing.T) {
		resetDefaultPricing()
		_, err := EstimateCost(CostEstimateRequest{Model: "nonexistent-model"})
		assert.Error(t, err)

		UpdateModelPricing("vertex", "imagen-4.0-generate-001", ModelPricing{
			ImagePricing: &ImagePricing{
				StandardPrice: 0.05,
				HDPrice:       0.10,
			},
		})
		resp, err := EstimateCost(CostEstimateRequest{
			Provider:     "vertex",
			Model:        "imagen-4.0-generate-001",
			ImageCount:   2,
			ImageSize:    "1792x1024",
			ImageQuality: "hd",
		})
		require.NoError(t, err)
		// 2 * $0.10 (HD) * 2.0 (1792x1024) = $0.40
		assert.InDelta(t, 0.40, resp.Breakdown.ImageCost, 1e-9)
		assert.InDelta(t, 0.40, resp.EstimatedCost, 1e-9)
	})

	t.Run("LoadPricingFile full schema and error coverage", func(t *testing.T) {
		resetDefaultPricing()

		// Opening a directory fails on read.
		assert.Error(t, LoadPricingFile(t.TempDir()))

		// Full native + LiteLLM fields (reasoning, max_tokens, rerank, image, audio, provider aliases).
		richPath := filepath.Join(t.TempDir(), "rich.json")
		richJSON := `{
			"native-full": {
				"input_token_price": 1.0,
				"output_token_price": 2.0,
				"reasoning_token_cost": 5.0,
				"rerank_cost_per_1k": 0.75,
				"image_pricing": {"standard_price": 0.03, "hd_price": 0.06},
				"audio_pricing": {"cost_per_minute": 0.005, "cost_per_1k_chars": 0.012}
			},
			"legacy-reasoning": {
				"input_token_price": 1.0,
				"output_token_price": 2.0,
				"reasoning_token_price": 6.0,
				"max_tokens": 64000
			},
			"litellm-media": {
				"input_cost_per_image": 0.07,
				"input_cost_per_second": 0.0001,
				"mode": "image_generation",
				"litellm_provider": "bedrock_converse"
			},
			"together-alias": {
				"input_cost_per_token": 0.0000002,
				"output_cost_per_token": 0.0000005,
				"litellm_provider": "together_ai"
			},
			"fireworks-alias": {
				"input_cost_per_token": 0.0000003,
				"output_cost_per_token": 0.0000007,
				"litellm_provider": "fireworks_ai"
			},
			"models": {
				"input_token_price": 0.1,
				"output_token_price": 0.2
			}
		}`
		require.NoError(t, os.WriteFile(richPath, []byte(richJSON), 0600))
		require.NoError(t, LoadPricingFile(richPath))

		nf, err := GetModelPricing("native-full")
		require.NoError(t, err)
		assert.InDelta(t, 5.0, nf.ReasoningTokenCost, 1e-9)
		assert.InDelta(t, 0.75, nf.RerankCostPer1K, 1e-9)
		require.NotNil(t, nf.ImagePricing)
		assert.InDelta(t, 0.06, nf.ImagePricing.HDPrice, 1e-9)
		require.NotNil(t, nf.AudioPricing)
		assert.InDelta(t, 0.005, nf.AudioPricing.CostPerMinute, 1e-9)

		lr, err := GetModelPricing("legacy-reasoning")
		require.NoError(t, err)
		assert.InDelta(t, 6.0, lr.ReasoningTokenCost, 1e-9)
		assert.Equal(t, 64000, lr.ContextWindow)

		bm, err := GetModelPricingForProvider("bedrock", "litellm-media")
		require.NoError(t, err)
		require.NotNil(t, bm.ImagePricing)
		assert.InDelta(t, 0.07, bm.ImagePricing.StandardPrice, 1e-9)
		require.NotNil(t, bm.AudioPricing)
		assert.InDelta(t, 0.006, bm.AudioPricing.CostPerMinute, 1e-9)

		ta, err := GetModelPricingForProvider("together", "together-alias")
		require.NoError(t, err)
		assert.InDelta(t, 0.20, ta.InputTokenPrice, 1e-9)

		fa, err := GetModelPricingForProvider("fireworks", "fireworks-alias")
		require.NoError(t, err)
		assert.InDelta(t, 0.30, fa.InputTokenPrice, 1e-9)

		// Error cases in structured and flat parsing + validation.
		invalidFiles := []struct {
			name    string
			content string
		}{
			{"bad-models-section", `{"models": "not-an-object"}`},
			{"invalid-model-in-models", `{"models": {"m": {"context_window": -1}}}`},
			{"bad-providers-section", `{"providers": "not-an-object"}`},
			{"invalid-model-in-providers", `{"providers": {"openai": {"m": {"max_output_tokens": -5}}}}`},
			{"bad-flat-entry", `{"m": "not-an-object"}`},
			{"neg-image-pricing", `{"m": {"image_pricing": {"standard_price": -0.01}}}`},
			{"neg-audio-pricing", `{"m": {"audio_pricing": {"cost_per_minute": -0.01}}}`},
		}
		for _, tc := range invalidFiles {
			p := filepath.Join(t.TempDir(), tc.name+".json")
			require.NoError(t, os.WriteFile(p, []byte(tc.content), 0600))
			assert.Error(t, LoadPricingFile(p), "expected error for %s", tc.name)
		}

		// Direct NaN/Inf validation checks.
		assert.Error(t, validateModelPricing("nan", ModelPricing{InputTokenPrice: math.NaN()}))
		assert.Error(t, validateModelPricing("inf", ModelPricing{OutputTokenPrice: math.Inf(1)}))
		assert.Error(t, validateModelPricing("neg-cache-create", ModelPricing{CacheCreationTokenCost: -0.5}))
	})
}

func TestProviderAwareCostCalculation(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)
	ResetDefaultCatalog()

	usage := openai.Usage{
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
	}

	// qwen/qwen3.8-27b: groq = $0.80 + $4.00 = $4.80; dashscope/together = $0.40 + $1.60 = $2.00; ollama = $0.00.
	assert.InDelta(t, 4.80, CalculateChatCostForProvider("groq", "qwen/qwen3.8-27b", usage), 1e-9)
	assert.InDelta(t, 2.00, CalculateChatCostForProvider("dashscope", "qwen/qwen3.8-27b", usage), 1e-9)
	assert.InDelta(t, 2.00, CalculateChatCostForProvider("together", "qwen/qwen3.8-27b", usage), 1e-9)
	assert.Equal(t, 0.0, CalculateChatCostForProvider("ollama", "qwen/qwen3.8-27b", usage))
	assert.InDelta(t, CalculateChatCost("gpt-6.2-sol", usage), CalculateChatCostForProvider("", "gpt-6.2-sol", usage), 1e-9)

	// Provider-aware embedding pricing (local zero-cost + provider override).
	embedUsage := openai.EmbeddingUsage{TotalTokens: 1_000_000}
	assert.Equal(t, 0.0, CalculateEmbeddingCostForProvider("ollama", "text-embedding-3-large", embedUsage))
	assert.Equal(t, 0.0, CalculateEmbeddingCostForProvider("vllm", "text-embedding-3-large", embedUsage))
	assert.Equal(t, 0.0, CalculateEmbeddingCostForProvider("openai", "text-embedding-3-large", openai.EmbeddingUsage{TotalTokens: 0}))

	UpdateModelPricing("azure", "text-embedding-3-large", ModelPricing{InputTokenPrice: 0.25})
	assert.InDelta(t, 0.25, CalculateEmbeddingCostForProvider("azure", "text-embedding-3-large", embedUsage), 1e-9)
	assert.InDelta(t, 0.13, CalculateEmbeddingCostForProvider("openai", "text-embedding-3-large", embedUsage), 1e-9)
}

func TestCacheCreationPricingAndClamping(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)
	ResetDefaultCatalog()

	t.Run("defaults cache creation rate to 1.25x input when CachedInputTokenCost > 0", func(t *testing.T) {
		// claude-sonnet-5-5: input $2.00/M, cached read $0.10/M, cache write defaults to 1.25 * $2.00 = $2.50/M, output $10.00/M.
		// 1,000,000 input = 400k uncached ($0.80) + 400k cached read ($0.04) + 200k cache creation ($0.50) = $1.34
		// + 100k output ($1.00) = $2.34
		got := CalculateDetailedCostWithCache("anthropic", "claude-sonnet-5-5", 1_000_000, 400_000, 200_000, 100_000, 0)
		assert.InDelta(t, 2.34, got, 1e-9)
	})

	t.Run("falls back to input rate when model has no cache discount", func(t *testing.T) {
		// codestral-latest: input $0.30/M, CachedInputTokenCost == 0 -> cache creation falls back to $0.30/M.
		got := CalculateDetailedCostWithCache("mistral", "codestral-latest", 1_000_000, 0, 500_000, 0, 0)
		assert.InDelta(t, 0.30, got, 1e-9)
	})

	t.Run("clamps cachedReadTokens + cacheCreationTokens <= inputTokens and negative counts", func(t *testing.T) {
		// 1M input, 700k cached read + 500k cache creation -> clamps creation to 300k, uncached = 0.
		// claude-sonnet-5-5: 700k * $0.10 ($0.07) + 300k * $2.50 ($0.75) = $0.82.
		got := CalculateDetailedCostWithCache("anthropic", "claude-sonnet-5-5", 1_000_000, 700_000, 500_000, 0, 0)
		assert.InDelta(t, 0.82, got, 1e-9)

		// Negative cacheCreationTokens clamps to 0.
		gotNeg := CalculateDetailedCostWithCache("anthropic", "claude-sonnet-5-5", 1_000_000, 0, -500, 0, 0)
		assert.InDelta(t, 2.00, gotNeg, 1e-9)
	})

	t.Run("uses explicit CacheCreationTokenCost from native and LiteLLM pricing files", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cache-create.json")
		content := `{
			"native-cache-model": {
				"input_token_price": 2.00,
				"output_token_price": 10.00,
				"cached_input_token_cost": 0.20,
				"cache_creation_token_cost": 4.00
			},
			"litellm-cache-model": {
				"input_cost_per_token": 0.000003,
				"output_cost_per_token": 0.000015,
				"cache_read_input_token_cost": 0.0000003,
				"cache_creation_input_token_cost": 0.00000375
			}
		}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		require.NoError(t, LoadPricingFile(path))

		// native-cache-model: 500k uncached ($1.00) + 250k read ($0.05) + 250k write ($1.00) = $2.05.
		assert.InDelta(t, 2.05, CalculateDetailedCostWithCache("", "native-cache-model", 1_000_000, 250_000, 250_000, 0, 0), 1e-9)
		// litellm-cache-model: 1M cache creation @ $3.75/M = $3.75.
		assert.InDelta(t, 3.75, CalculateDetailedCostWithCache("", "litellm-cache-model", 1_000_000, 0, 1_000_000, 0, 0), 1e-9)
	})
}

func TestAtomicPricingCatalogReloadAndRevert(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)
	ResetDefaultCatalog()

	dir := t.TempDir()
	path := filepath.Join(dir, "pricing.json")

	// Version 1 overrides gpt-6.2-sol and adds custom-v1.
	v1 := `{
		"gpt-6.2-sol": {
			"input_token_price": 9.99,
			"output_token_price": 19.99
		},
		"custom-v1": {
			"input_token_price": 1.25,
			"output_token_price": 2.50
		}
	}`
	require.NoError(t, os.WriteFile(path, []byte(v1), 0600))

	cat1, err := BuildCatalogFromFile(path)
	require.NoError(t, err)
	require.NotNil(t, cat1)

	// BuildCatalogFromFile must NOT mutate active catalog before SwapDefaultCatalog.
	beforeSwap, err := GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 2.00, beforeSwap.InputTokenPrice, 1e-9)

	// SwapDefaultCatalog(nil) is a safe no-op.
	SwapDefaultCatalog(nil)
	stillDefault, err := GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 2.00, stillDefault.InputTokenPrice, 1e-9)

	// Publish cat1 atomically.
	SwapDefaultCatalog(cat1)
	overridden, err := GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 9.99, overridden.InputTokenPrice, 1e-9)
	_, err = GetModelPricing("custom-v1")
	require.NoError(t, err)

	// Version 2 removes both gpt-6.2-sol override and custom-v1; LoadPricingFile must cleanly revert!
	v2 := `{
		"custom-v2": {
			"input_token_price": 0.50,
			"output_token_price": 1.00
		}
	}`
	require.NoError(t, os.WriteFile(path, []byte(v2), 0600))
	require.NoError(t, LoadPricingFile(path))

	reverted, err := GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 2.00, reverted.InputTokenPrice, 1e-9, "removing override must revert to built-in pricing")
	_, err = GetModelPricing("custom-v1")
	assert.Error(t, err, "removed custom model must no longer exist after reload")
	_, err = GetModelPricing("custom-v2")
	require.NoError(t, err)

	// Failed reload (invalid file) leaves live catalog untouched.
	require.NoError(t, os.WriteFile(path, []byte(`{"custom-v2": {"input_token_price": -5}}`), 0600))
	assert.Error(t, LoadPricingFile(path))
	stillV2, err := GetModelPricing("custom-v2")
	require.NoError(t, err)
	assert.InDelta(t, 0.50, stillV2.InputTokenPrice, 1e-9)

	// cloneCatalog(nil) safely returns default catalog.
	assert.NotNil(t, cloneCatalog(nil))

	// ResetDefaultCatalog discards all overrides cleanly.
	ResetDefaultCatalog()
	_, err = GetModelPricing("custom-v2")
	assert.Error(t, err)
}

func TestCalculateChatCostWithAnthropicCacheReadAndWrite(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	t.Run("cache-heavy Claude request prices uncached, cache-read, and cache-creation tokens accurately", func(t *testing.T) {
		// claude-sonnet-5-5: input $2.00/M, cache read $0.10/M, cache write 1.25x = $2.50/M, output $10.00/M
		// PromptTokens = 100 uncached + 10,000 cache-read + 2,000 cache-creation = 12,100
		// Uncached:       100 * 2.00 / 1e6 = 0.0002
		// Cache read:  10,000 * 0.10 / 1e6 = 0.0010
		// Cache write:  2,000 * 2.50 / 1e6 = 0.0050
		// Output:         500 * 10.00 / 1e6 = 0.0050
		// Total = $0.0112
		usage := openai.Usage{
			PromptTokens:     12_100,
			CompletionTokens: 500,
			TotalTokens:      12_600,
			PromptTokensDetails: &openai.PromptTokensDetails{
				CachedTokens:        10_000,
				CacheCreationTokens: 2_000,
			},
		}

		gotClaude := CalculateChatCostForProvider("claude", "claude-sonnet-5-5", usage)
		assert.InDelta(t, 0.0112, gotClaude, 1e-12)

		gotVertex := CalculateChatCostForProvider("vertex", "claude-sonnet-5-5", usage)
		assert.InDelta(t, 0.0112, gotVertex, 1e-12)

		gotVertexPublisher := CalculateChatCostForProvider("vertex", "publishers/anthropic/models/claude-sonnet-5-5", usage)
		assert.InDelta(t, 0.0112, gotVertexPublisher, 1e-12)

		gotVClaude := CalculateChatCostForProvider("vclaude", "claude-sonnet-5-5", usage)
		assert.InDelta(t, 0.0112, gotVClaude, 1e-12)

		gotVClaudePrefixed := CalculateChatCost("vclaude/claude-sonnet-5-5", usage)
		assert.InDelta(t, 0.0112, gotVClaudePrefixed, 1e-12)
	})

	t.Run("explicit CacheCreationTokenCost override is honored by CalculateChatCostForProvider", func(t *testing.T) {
		UpdateModelPricing("claude", "claude-custom-cache", ModelPricing{
			InputTokenPrice:        4.00,
			OutputTokenPrice:       20.00,
			CachedInputTokenCost:   0.40,
			CacheCreationTokenCost: 8.00, // 2x write tier (e.g. 1h TTL)
		})
		// 100k uncached ($0.40) + 500k cache read ($0.20) + 400k cache write ($3.20) + 100k output ($2.00) = $5.80
		usage := openai.Usage{
			PromptTokens:     1_000_000,
			CompletionTokens: 100_000,
			PromptTokensDetails: &openai.PromptTokensDetails{
				CachedTokens:        500_000,
				CacheCreationTokens: 400_000,
			},
		}
		got := CalculateChatCostForProvider("claude", "claude-custom-cache", usage)
		assert.InDelta(t, 5.80, got, 1e-12)
	})
}

func TestExpanded138ProviderFlagshipCatalog(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)
	ResetDefaultCatalog()

	chatCases := []struct {
		provider  string
		model     string
		input     float64
		output    float64
		ctxWindow int
	}{
		// Upstage
		{"upstage", "solar-pro2", 0.25, 0.75, 65536},
		{"upstage", "solar-mini", 0.15, 0.15, 32768},
		// MiniMax
		{"minimax", "minimax-m1", 0.40, 2.20, 1000000},
		{"minimax", "minimax-text-01", 0.20, 1.10, 1000000},
		// AI21
		{"ai21", "jamba-large", 2.00, 8.00, 256000},
		{"ai21", "jamba-mini", 0.20, 0.40, 256000},
		// Amazon Nova
		{"amazon_nova", "nova-2-pro-v1", 1.25, 5.00, 300000},
		{"amazon_nova", "nova-2-lite-v1", 0.30, 1.20, 300000},
		{"amazon_nova", "nova-micro-v1", 0.035, 0.14, 128000},
		// Inception
		{"inception", "mercury-coder-small", 0.25, 1.00, 128000},
		{"inception", "mercury", 0.25, 1.00, 128000},
		// Reka
		{"reka", "reka-flash-3", 0.20, 0.80, 128000},
		{"reka", "reka-core", 3.00, 15.00, 128000},
		// Writer
		{"writer", "palmyra-x5", 0.60, 6.00, 1000000},
		{"writer", "palmyra-x4", 2.50, 10.00, 128000},
		// StepFun
		{"stepfun", "step-2-mini", 0.30, 1.00, 128000},
		{"stepfun", "step-2-16k", 1.50, 5.00, 16384},
		// ByteDance Volcengine
		{"volcengine", "doubao-1.5-pro-32k", 0.11, 0.28, 32768},
		// Tencent
		{"tencent", "hunyuan-turbo", 0.30, 1.00, 128000},
		// Sarvam
		{"sarvam", "sarvam-m", 0.20, 0.60, 128000},
		// IBM watsonx
		{"watsonx", "ibm/granite-4-h-small", 0.10, 0.30, 128000},
		{"watsonx", "ibm/granite-3-8b-instruct", 0.10, 0.10, 128000},
		// Z.AI (GLM alias)
		{"zai", "glm-5", 0.50, 2.00, 128000},
	}

	for _, tc := range chatCases {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			p, err := GetModelPricingForProvider(tc.provider, tc.model)
			require.NoError(t, err)
			assert.InDelta(t, tc.input, p.InputTokenPrice, 1e-9)
			assert.InDelta(t, tc.output, p.OutputTokenPrice, 1e-9)
			assert.Equal(t, tc.ctxWindow, p.ContextWindow)
			assert.Equal(t, tc.ctxWindow, ContextWindow(tc.provider, tc.model))

			wantTotal := tc.input + tc.output
			assert.InDelta(t, wantTotal, CalculateDetailedCost(tc.provider, tc.model, 1_000_000, 0, 1_000_000, 0), 1e-9)
			assert.InDelta(t, wantTotal, CalculateCost(tc.provider+"/"+tc.model, 1_000_000, 1_000_000), 1e-9)
		})
	}

	t.Run("Upstage embedding-passage pricing", func(t *testing.T) {
		p, err := GetModelPricingForProvider("upstage", "embedding-passage")
		require.NoError(t, err)
		assert.InDelta(t, 0.02, p.InputTokenPrice, 1e-9)
		assert.Equal(t, 0.0, p.OutputTokenPrice)
		assert.InDelta(t, 0.02, CalculateEmbeddingCost("embedding-passage", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)
		assert.InDelta(t, 0.02, CalculateEmbeddingCost("upstage/embedding-passage", openai.EmbeddingUsage{TotalTokens: 1_000_000}), 1e-9)
		assert.InDelta(t, 0.01, CalculateEmbeddingCostForProvider("upstage", "embedding-passage", openai.EmbeddingUsage{TotalTokens: 500_000}), 1e-9)
	})

	t.Run("Black Forest Labs FLUX image pricing", func(t *testing.T) {
		fluxCases := []struct {
			model string
			price float64
		}{
			{"flux-pro-1.1", 0.04},
			{"flux-pro-1.1-ultra", 0.06},
			{"flux-kontext-pro", 0.04},
			{"flux-dev", 0.025},
		}
		for _, tc := range fluxCases {
			p, err := GetModelPricingForProvider("bfl", tc.model)
			require.NoError(t, err)
			require.NotNil(t, p.ImagePricing)
			assert.InDelta(t, tc.price, p.ImagePricing.StandardPrice, 1e-9)
			assert.InDelta(t, tc.price*2, CalculateImageCost(tc.model, nil, 2), 1e-9)
			assert.InDelta(t, tc.price*3, CalculateImageCost("bfl/"+tc.model, nil, 3), 1e-9)

			est, err := EstimateCost(CostEstimateRequest{
				Provider:   "bfl",
				Model:      tc.model,
				ImageCount: 4,
			})
			require.NoError(t, err)
			assert.InDelta(t, tc.price*4, est.EstimatedCost, 1e-9)
		}
	})

	t.Run("ElevenLabs and Deepgram audio pricing", func(t *testing.T) {
		// ElevenLabs TTS
		assert.InDelta(t, 0.18, CalculateAudioCost("elevenlabs", "eleven_multilingual_v2", 0, 1000), 1e-9)
		assert.InDelta(t, 0.36, CalculateAudioCost("", "elevenlabs/eleven_multilingual_v2", 0, 2000), 1e-9)
		assert.InDelta(t, 0.09, CalculateAudioCost("elevenlabs", "eleven_flash_v2_5", 0, 1000), 1e-9)
		assert.InDelta(t, 0.045, CalculateAudioCost("", "elevenlabs/eleven_flash_v2_5", 0, 500), 1e-9)
		// ElevenLabs STT
		assert.InDelta(t, 0.0067, CalculateAudioCost("elevenlabs", "scribe_v1", 1.0, 0), 1e-9)
		assert.InDelta(t, 0.0335, CalculateAudioCost("", "elevenlabs/scribe_v1", 5.0, 0), 1e-9)

		// Deepgram STT & TTS
		assert.InDelta(t, 0.0043, CalculateAudioCost("deepgram", "nova-3", 1.0, 0), 1e-9)
		assert.InDelta(t, 0.043, CalculateAudioCost("", "deepgram/nova-3", 10.0, 0), 1e-9)
		assert.InDelta(t, 0.030, CalculateAudioCost("deepgram", "aura-2-thalia-en", 0, 1000), 1e-9)
		assert.InDelta(t, 0.060, CalculateAudioCost("", "deepgram/aura-2-thalia-en", 0, 2000), 1e-9)
	})

	t.Run("new open-weight cloud hosts infer provider and apply open-weight qwen pricing", func(t *testing.T) {
		for _, prov := range []string{
			"scaleway",
			"ovhcloud",
			"baseten",
			"friendli",
			"lambda",
			"hyperbolic",
			"crusoe",
			"siliconflow",
		} {
			assert.InDelta(t, 2.00, CalculateDetailedCost("", prov+"/qwen/qwen3.8-27b", 1_000_000, 0, 1_000_000, 0), 1e-9, "provider %s", prov)
		}
	})

	t.Run("provider-scoped override works via inferred prefix on new cloud providers", func(t *testing.T) {
		UpdateModelPricing("upstage", "solar-pro2", ModelPricing{
			InputTokenPrice:  0.20,
			OutputTokenPrice: 0.60,
			ContextWindow:    65536,
		})
		assert.InDelta(t, 0.80, CalculateCost("upstage/solar-pro2", 1_000_000, 1_000_000), 1e-9)
		assert.InDelta(t, 1.00, CalculateCost("solar-pro2", 1_000_000, 1_000_000), 1e-9)
	})
}

func TestPricingCatalog_FastPathMemoizationAndBound(t *testing.T) {
	t.Cleanup(resetDefaultPricing)
	resetDefaultPricing()

	cat := newDefaultCatalog()

	cases := []struct {
		provider string
		model    string
	}{
		{"", "gpt-5.4"},
		{"openai", "gpt-5.4"},
		{"", "openai/gpt-5.4-2026-01-01"},
		{"", "anthropic/claude-sonnet-4-6"},
		{"anthropic", "claude-sonnet-4-6"},
		{"groq", "qwen/qwen3.8-27b"},
		{"", "groq/qwen/qwen3.8-27b"},
		{"ollama", "gpt-5.4"},
		{"", "ollama/gpt-5.4"},
		{"azure", "gpt-5.4"},
		{"", "azure-gpt-5.4"},
		{"", "nonexistent-model-xyz"},
		{"", ""},
	}

	// Verify fast-path + first-hit + memoized repeat-hit ALL match lookupSlow identically.
	for _, tc := range cases {
		prov := strings.ToLower(strings.TrimSpace(tc.provider))
		raw := strings.ToLower(strings.TrimSpace(tc.model))

		var wantPricing ModelPricing
		var wantFound bool
		if raw != "" {
			wantPricing, wantFound = cat.lookupSlow(prov, raw)
		}

		got1, found1 := cat.lookup(tc.provider, tc.model)
		got2, found2 := cat.lookup(tc.provider, tc.model)
		assert.Equal(t, wantFound, found1, "1st lookup found mismatch for (%q,%q)", tc.provider, tc.model)
		assert.Equal(t, wantPricing, got1, "1st lookup pricing mismatch for (%q,%q)", tc.provider, tc.model)
		assert.Equal(t, wantFound, found2, "2nd lookup found mismatch for (%q,%q)", tc.provider, tc.model)
		assert.Equal(t, wantPricing, got2, "2nd lookup pricing mismatch for (%q,%q)", tc.provider, tc.model)
	}

	// Verify bounded lookupCache prevents unbounded memory growth on arbitrary model spray.
	boundedCat := newDefaultCatalog()
	sprayCount := maxLookupCacheEntries + 512
	for i := 0; i < sprayCount; i++ {
		_, found := boundedCat.lookup("openai", fmt.Sprintf("adversarial/unknown-model-%d", i))
		assert.False(t, found)
	}
	assert.LessOrEqual(t, boundedCat.lookupCacheSize.Load(), int64(maxLookupCacheEntries),
		"lookupCacheSize must stay strictly bounded at maxLookupCacheEntries")

	var actualEntries int64
	boundedCat.lookupCache.Range(func(_, _ any) bool {
		actualEntries++
		return true
	})
	assert.Equal(t, int64(maxLookupCacheEntries), actualEntries,
		"actual sync.Map entry count must equal maxLookupCacheEntries after spray")

	// Verify SwapDefaultCatalog / UpdateModelPricing discards stale memoized lookups.
	pBefore, ok := lookupPricing("", "openai/gpt-5.4-2026-01-01")
	require.True(t, ok)

	UpdateModelPricing("", "gpt-5.4", ModelPricing{
		InputTokenPrice:  99.0,
		OutputTokenPrice: 199.0,
		ContextWindow:    128000,
	})
	pAfter, ok := lookupPricing("", "openai/gpt-5.4-2026-01-01")
	require.True(t, ok)
	assert.NotEqual(t, pBefore.InputTokenPrice, pAfter.InputTokenPrice)
	assert.InDelta(t, 99.0, pAfter.InputTokenPrice, 1e-9)

	// Verify concurrent lookup + UpdateModelPricing is race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_, _ = lookupPricing("", "gpt-5.4")
				_, _ = lookupPricing("", "openai/gpt-5.4-2026-01-01")
				_, _ = lookupPricing("groq", "qwen/qwen3.8-27b")
				if id == 0 && i%25 == 0 {
					UpdateModelPricing("custom", fmt.Sprintf("m-%d", i), ModelPricing{InputTokenPrice: 1.0})
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkPricingCatalogLookup_Exact(b *testing.B) {
	cat := newDefaultCatalog()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = cat.lookup("openai", "gpt-5.4")
	}
}

func BenchmarkPricingCatalogLookup_AliasedMemoized(b *testing.B) {
	cat := newDefaultCatalog()
	// Warm memoized entry once.
	_, _ = cat.lookup("", "openai/gpt-5.4-2026-01-01")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = cat.lookup("", "openai/gpt-5.4-2026-01-01")
	}
}

func BenchmarkCalculateChatCostForProvider_Exact(b *testing.B) {
	usage := openai.Usage{
		PromptTokens:     2500,
		CompletionTokens: 600,
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens: 1000,
		},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = CalculateChatCostForProvider("vertex", "gemini-3.8-flash", usage)
	}
}

func BenchmarkCalculateChatCostForProvider_Aliased(b *testing.B) {
	usage := openai.Usage{
		PromptTokens:     2500,
		CompletionTokens: 600,
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens: 1000,
		},
	}
	// Warm memo cache.
	_ = CalculateChatCostForProvider("vertex", "vertex/gemini-3.8-flash-001", usage)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = CalculateChatCostForProvider("vertex", "vertex/gemini-3.8-flash-001", usage)
	}
}

func BenchmarkCalculateChatCostForProviderRegion_VertexRegional(b *testing.B) {
	usage := openai.Usage{
		PromptTokens:     2500,
		CompletionTokens: 600,
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens: 1000,
		},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = CalculateChatCostForProviderRegion("vertex", "us-central1", "gemini-3.8-flash", usage)
	}
}

func BenchmarkVertexRegionalMultiplier(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = VertexRegionalMultiplier("vertex", "asia-northeast3#acct-1", "gemini-3.8-flash")
	}
}

func TestVertexRegionalPricing(t *testing.T) {
	t.Cleanup(func() {
		ResetVertexRegionalPricing()
		resetDefaultPricing()
	})
	ResetVertexRegionalPricing()
	resetDefaultPricing()

	t.Run("VertexRegionalMultiplier classifies providers, regions, account suffixes, and models", func(t *testing.T) {
		cases := []struct {
			name     string
			provider string
			region   string
			model    string
			want     float64
		}{
			{"vertex global gemini 3.8 flash", "vertex", "global", "gemini-3.8-flash", 1.0},
			{"vertex global with acct suffix", "vertex", "global#acct-2", "gemini-3.8-flash", 1.0},
			{"vertex empty region", "vertex", "", "gemini-3.8-flash", 1.0},
			{"vertex us-central1 gemini 3.8 flash", "vertex", "us-central1", "gemini-3.8-flash", 1.10},
			{"vertex asia-northeast3 gemini 3.5 flash lite", "vertex", "asia-northeast3", "gemini-3.5-flash-lite", 1.10},
			{"vertex us-east5 gemini 4 carbon", "vertex", "us-east5", "gemini-4-carbon", 1.10},
			{"vertex region with #acct-1 suffix", "vertex", "us-central1#acct-1", "gemini-3.8-flash", 1.10},
			{"vertex uppercase provider and region", "VERTEX", "EUROPE-WEST4#acct-3", "Gemini-3.8-Flash", 1.10},
			{"vertex us geo endpoint", "vertex", "us", "gemini-2.5-pro", 1.10},
			{"vertex eu geo endpoint", "vertex", "eu", "gemini-2.5-flash", 1.10},
			{"vertex claude sonnet 5 5 regional", "vertex", "us-east5", "claude-sonnet-5-5", 1.10},
			{"vclaude legacy provider regional", "vclaude", "us-east5#acct-1", "claude-sonnet-5-5", 1.10},
			{"vclaude global endpoint", "vclaude", "global", "claude-sonnet-5-5", 1.0},
			{"inferred vertex prefix from model", "", "us-central1", "vertex/gemini-3.8-flash", 1.10},
			{"inferred vclaude prefix from model", "", "us-east5", "vclaude/claude-opus-5-5", 1.10},
			{"publishers anthropic prefix", "vertex", "us-east5", "publishers/anthropic/models/claude-sonnet-5-5", 1.10},
			{"non-vertex studio stays 1.0", "studio", "us-central1", "gemini-3.8-flash", 1.0},
			{"non-vertex openai stays 1.0", "openai", "us-east-1", "gpt-6.2-sol", 1.0},
			{"non-vertex anthropic stays 1.0", "anthropic", "us-east-1", "claude-sonnet-5-5", 1.0},
			{"vertex embedding stays 1.0", "vertex", "us-central1", "gemini-embedding-2", 1.0},
			{"vertex image model stays 1.0", "vertex", "us-central1", "imagen-4.0-generate-001", 1.0},
			{"vertex nano-banana image stays 1.0", "vertex", "us-central1", "gemini-nano-banana-2.1", 1.0},
			{"vertex tts stays 1.0", "vertex", "us-central1", "gemini-3.8-flash-tts", 1.0},
			{"vertex legacy gemini 2.0 stays 1.0", "vertex", "us-central1", "gemini-2.0-flash", 1.0},
			{"vertex legacy gemini 1.5 stays 1.0", "vertex", "us-central1", "gemini-1.5-pro", 1.0},
			{"vertex open-weight model garden stays 1.0", "vertex", "us-central1", "llama-4-scout-17b-16e-instruct", 1.0},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := VertexRegionalMultiplier(tc.provider, tc.region, tc.model)
				assert.InDelta(t, tc.want, got, 1e-12)
			})
		}
	})

	t.Run("region-aware cost scales input, output, cached read, cache write, and reasoning tokens by 1.10x", func(t *testing.T) {
		models := []struct {
			provider string
			region   string
			model    string
		}{
			{"vertex", "us-central1", "gemini-3.8-flash"},
			{"vertex", "asia-northeast3", "gemini-3.5-flash-lite"},
			{"vertex", "us-east5", "gemini-4-carbon"},
			{"vertex", "us-east5#acct-1", "claude-sonnet-5-5"},
			{"vclaude", "us-east5#acct-2", "claude-sonnet-5-5"},
		}

		for _, m := range models {
			globalDetailed := CalculateDetailedCostWithCacheAndRegion(
				m.provider, "global", m.model,
				1_000_000, 400_000, 100_000, 200_000, 50_000,
			)
			regionalDetailed := CalculateDetailedCostWithCacheAndRegion(
				m.provider, m.region, m.model,
				1_000_000, 400_000, 100_000, 200_000, 50_000,
			)
			assert.InDelta(t, globalDetailed*1.10, regionalDetailed, 1e-9, "detailed cost mismatch for %s/%s", m.provider, m.model)

			// Backwards-compatible functions without region match global (1.0x).
			compat := CalculateDetailedCostWithCache(
				m.provider, m.model,
				1_000_000, 400_000, 100_000, 200_000, 50_000,
			)
			assert.InDelta(t, globalDetailed, compat, 1e-12)

			// CalculateDetailedCostForRegion also applies 1.10x.
			globalSimple := CalculateDetailedCostForRegion(m.provider, "global", m.model, 500_000, 200_000, 100_000, 25_000)
			regionalSimple := CalculateDetailedCostForRegion(m.provider, m.region, m.model, 500_000, 200_000, 100_000, 25_000)
			assert.InDelta(t, globalSimple*1.10, regionalSimple, 1e-9)

			// CalculateChatCostForProviderRegion applies 1.10x across cached, uncached, output, reasoning.
			usage := openai.Usage{
				PromptTokens:     1_000_000,
				CompletionTokens: 250_000,
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens:        400_000,
					CacheCreationTokens: 100_000,
				},
				CompletionTokensDetails: &openai.CompletionTokensDetails{
					ReasoningTokens: 50_000,
				},
			}
			globalChat := CalculateChatCostForProviderRegion(m.provider, "global", m.model, usage)
			regionalChat := CalculateChatCostForProviderRegion(m.provider, m.region, m.model, usage)
			compatChat := CalculateChatCostForProvider(m.provider, m.model, usage)
			assert.InDelta(t, globalChat, compatChat, 1e-12)
			assert.InDelta(t, RoundUSD(globalChat*1.10), regionalChat, 1e-9)
		}
	})
}
