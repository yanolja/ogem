package cost

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/yanolja/ogem/openai"
)

// PricingTier represents different pricing tiers for models.
type PricingTier string

const (
	TierGPT6       PricingTier = "gpt-6"
	TierGPT5       PricingTier = "gpt-5"
	TierClaude5    PricingTier = "claude-5"
	TierClaude4    PricingTier = "claude-4"
	TierGemini4    PricingTier = "gemini-4"
	TierGemini3    PricingTier = "gemini-3"
	TierGrok4      PricingTier = "grok-4"
	TierMistral    PricingTier = "mistral"
	TierCohere     PricingTier = "cohere"
	TierGroq       PricingTier = "groq"
	TierDeepSeek   PricingTier = "deepseek"
	TierPerplexity PricingTier = "perplexity"
	TierLlama4     PricingTier = "llama-4"
	TierQwen       PricingTier = "qwen"
	TierMoonshot   PricingTier = "moonshot"
	TierZhipu      PricingTier = "zhipu"
	TierLocal      PricingTier = "local"
	TierImage      PricingTier = "image"
	TierAudio      PricingTier = "audio"
	TierEmbedding  PricingTier = "embedding"
	TierRerank     PricingTier = "rerank"
	TierUnknown    PricingTier = "unknown"
)

const (
	tokensPerMillion           = 1_000_000.0
	unitsPerThousand           = 1_000.0
	secondsPerMinute           = 60.0
	maxPricingFileBytes        = 32 << 20 // 32 MiB
	maxLookupCacheEntries      = 16384
	lookupCacheShardCount      = 16
	vertexRegionalMultiple     = 1.10
	minValidRegionalMultiplier = 0.5
	maxValidRegionalMultiplier = 5.0
)

// ImagePricing contains pricing information for image generation models.
type ImagePricing struct {
	StandardPrice float64 `json:"standard_price,omitempty"` // Price per standard image in USD
	HDPrice       float64 `json:"hd_price,omitempty"`       // Price per HD image in USD (if supported)
}

// AudioPricing contains pricing information for audio transcription and synthesis models.
type AudioPricing struct {
	CostPerMinute  float64 `json:"cost_per_minute,omitempty"`   // USD per minute of audio (STT)
	CostPer1KChars float64 `json:"cost_per_1k_chars,omitempty"` // USD per 1,000 characters (TTS)
}

// ModelPricing contains token, media, rerank pricing and context window metadata for a model.
// Token prices are expressed in USD per 1,000,000 tokens.
type ModelPricing struct {
	InputTokenPrice        float64       `json:"input_token_price,omitempty"`         // Price per 1M input tokens
	OutputTokenPrice       float64       `json:"output_token_price,omitempty"`        // Price per 1M output tokens
	CachedInputTokenCost   float64       `json:"cached_input_token_cost,omitempty"`   // Price per 1M cached input read tokens
	CacheCreationTokenCost float64       `json:"cache_creation_token_cost,omitempty"` // Price per 1M cache write tokens (defaults to 1.25x InputTokenPrice when 0 and CachedInputTokenCost > 0)
	ReasoningTokenCost     float64       `json:"reasoning_token_cost,omitempty"`      // Price per 1M reasoning tokens (defaults to OutputTokenPrice if 0)
	ReasoningTokenPrice    float64       `json:"reasoning_token_price,omitempty"`     // Legacy alias for ReasoningTokenCost
	ContextWindow          int           `json:"context_window,omitempty"`            // Maximum input context window in tokens
	MaxOutputTokens        int           `json:"max_output_tokens,omitempty"`         // Maximum output tokens per response
	RerankCostPer1K        float64       `json:"rerank_cost_per_1k,omitempty"`        // Price per 1,000 rerank searches
	ImagePricing           *ImagePricing `json:"image_pricing,omitempty"`
	AudioPricing           *AudioPricing `json:"audio_pricing,omitempty"`
}

func cloneModelPricing(p ModelPricing) ModelPricing {
	cp := p
	if p.ImagePricing != nil {
		img := *p.ImagePricing
		cp.ImagePricing = &img
	}
	if p.AudioPricing != nil {
		aud := *p.AudioPricing
		cp.AudioPricing = &aud
	}
	return cp
}

type cachedPricingLookup struct {
	pricing ModelPricing
	found   bool
}

type pricingLookupKey struct {
	provider string
	model    string
}

type pricingLookupShard struct {
	mu      sync.RWMutex
	entries map[pricingLookupKey]cachedPricingLookup
}

// pricingLookupCache is a sharded, zero-allocation-on-read cache keyed by
// (provider, model) struct values, avoiding string concatenation and sync.Map boxing.
type pricingLookupCache struct {
	shards [lookupCacheShardCount]pricingLookupShard
}

func hashPricingLookupKey(k pricingLookupKey) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(k.provider); i++ {
		h ^= uint32(k.provider[i])
		h *= 16777619
	}
	h ^= 0
	h *= 16777619
	for i := 0; i < len(k.model); i++ {
		h ^= uint32(k.model[i])
		h *= 16777619
	}
	return h & (lookupCacheShardCount - 1)
}

func (lc *pricingLookupCache) load(k pricingLookupKey) (cachedPricingLookup, bool) {
	shard := &lc.shards[hashPricingLookupKey(k)]
	shard.mu.RLock()
	entry, ok := shard.entries[k]
	shard.mu.RUnlock()
	return entry, ok
}

func (lc *pricingLookupCache) loadOrStore(k pricingLookupKey, val cachedPricingLookup) (cachedPricingLookup, bool) {
	shard := &lc.shards[hashPricingLookupKey(k)]
	shard.mu.Lock()
	if shard.entries == nil {
		shard.entries = make(map[pricingLookupKey]cachedPricingLookup, 8)
	}
	if existing, ok := shard.entries[k]; ok {
		shard.mu.Unlock()
		return existing, true
	}
	shard.entries[k] = val
	shard.mu.Unlock()
	return val, false
}

// Range visits every cached entry across all shards (compatible with sync.Map.Range).
func (lc *pricingLookupCache) Range(fn func(key, value any) bool) {
	for i := range lc.shards {
		shard := &lc.shards[i]
		shard.mu.RLock()
		for k, v := range shard.entries {
			if !fn(k, v) {
				shard.mu.RUnlock()
				return
			}
		}
		shard.mu.RUnlock()
	}
}

// PricingCatalog is an immutable snapshot of global and provider-scoped model pricing.
// Readers access the active catalog lock-free; reloads build a fresh snapshot and
// publish it atomically via SwapDefaultCatalog (automatically discarding stale memoized lookups).
type PricingCatalog struct {
	models          map[string]ModelPricing
	providers       map[string]map[string]ModelPricing
	providerFilter  [4]uint64
	lookupCache     pricingLookupCache
	lookupCacheSize atomic.Int64
}

func providerFilterBit(prov string) (uint32, uint64) {
	var h uint32 = 2166136261
	for i := 0; i < len(prov); i++ {
		h ^= uint32(prov[i])
		h *= 16777619
	}
	return h & 3, uint64(1) << ((h >> 2) & 63)
}

func buildProviderFilter(providers map[string]map[string]ModelPricing) [4]uint64 {
	var f [4]uint64
	for prov := range providers {
		idx, bit := providerFilterBit(prov)
		f[idx] |= bit
	}
	return f
}

func newDefaultCatalog() *PricingCatalog {
	providers := defaultProviderPricingCatalog()
	return &PricingCatalog{
		models:         defaultModelPricingCatalog(),
		providers:      providers,
		providerFilter: buildProviderFilter(providers),
	}
}

func cloneCatalog(src *PricingCatalog) *PricingCatalog {
	if src == nil {
		return newDefaultCatalog()
	}
	models := make(map[string]ModelPricing, len(src.models))
	for k, v := range src.models {
		models[k] = cloneModelPricing(v)
	}
	providers := make(map[string]map[string]ModelPricing, len(src.providers))
	for prov, pm := range src.providers {
		pmCopy := make(map[string]ModelPricing, len(pm))
		for k, v := range pm {
			pmCopy[k] = cloneModelPricing(v)
		}
		providers[prov] = pmCopy
	}
	return &PricingCatalog{
		models:         models,
		providers:      providers,
		providerFilter: buildProviderFilter(providers),
	}
}

func newAtomicDefaultCatalog() *atomic.Pointer[PricingCatalog] {
	var p atomic.Pointer[PricingCatalog]
	p.Store(newDefaultCatalog())
	return &p
}

var (
	defaultCatalog = newAtomicDefaultCatalog()
	catalogWriteMu sync.Mutex
)

// SwapDefaultCatalog atomically replaces the active process-wide pricing catalog.
// Passing nil is a safe no-op.
func SwapDefaultCatalog(cat *PricingCatalog) {
	if cat == nil {
		return
	}
	catalogWriteMu.Lock()
	defer catalogWriteMu.Unlock()
	defaultCatalog.Store(cat)
}

// ResetDefaultCatalog atomically restores the built-in default pricing catalog,
// discarding any file or runtime overrides.
func ResetDefaultCatalog() {
	catalogWriteMu.Lock()
	defer catalogWriteMu.Unlock()
	defaultCatalog.Store(newDefaultCatalog())
}

func resetDefaultPricing() {
	ResetDefaultCatalog()
}

func defaultProviderPricingCatalog() map[string]map[string]ModelPricing {
	qwenOpenWeight := ModelPricing{
		InputTokenPrice:  0.40,
		OutputTokenPrice: 1.60,
		ContextWindow:    131072,
		MaxOutputTokens:  32768,
	}
	qwenGroq := ModelPricing{
		InputTokenPrice:  0.80,
		OutputTokenPrice: 4.00,
		ContextWindow:    131072,
		MaxOutputTokens:  32768,
	}
	catalog := map[string]map[string]ModelPricing{
		"groq": {
			"qwen/qwen3.8-27b": qwenGroq,
		},
	}
	for _, prov := range []string{
		"dashscope",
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
	} {
		catalog[prov] = map[string]ModelPricing{
			"qwen/qwen3.8-27b": qwenOpenWeight,
		}
	}
	return catalog
}

// defaultModelPricingCatalog returns the verified Dec 2026 frontier model catalog
// with USD per 1M token pricing and context window metadata.
func defaultModelPricingCatalog() map[string]ModelPricing {
	return map[string]ModelPricing{
		// OpenAI (Dec 2026)
		"gpt-6.2-astra": {
			InputTokenPrice:      8.00,
			OutputTokenPrice:     40.00,
			CachedInputTokenCost: 0.40,
			ContextWindow:        922000,
			MaxOutputTokens:      128000,
		},
		"gpt-6.2-sol": {
			InputTokenPrice:      2.00,
			OutputTokenPrice:     10.00,
			CachedInputTokenCost: 0.10,
			ContextWindow:        922000,
			MaxOutputTokens:      128000,
		},
		"gpt-6-luna": {
			InputTokenPrice:      0.10,
			OutputTokenPrice:     0.50,
			CachedInputTokenCost: 0.01,
			ContextWindow:        922000,
			MaxOutputTokens:      65536,
		},
		"gpt-5.6": {
			InputTokenPrice:      5.00,
			OutputTokenPrice:     30.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        1050000,
			MaxOutputTokens:      128000,
		},
		"gpt-5.4": {
			InputTokenPrice:      2.50,
			OutputTokenPrice:     15.00,
			CachedInputTokenCost: 0.25,
			ContextWindow:        1050000,
			MaxOutputTokens:      128000,
		},
		"gpt-5.4-mini": {
			InputTokenPrice:      0.75,
			OutputTokenPrice:     4.50,
			CachedInputTokenCost: 0.075,
			ContextWindow:        400000,
			MaxOutputTokens:      128000,
		},
		"gpt-5.4-nano": {
			InputTokenPrice:      0.20,
			OutputTokenPrice:     1.25,
			CachedInputTokenCost: 0.02,
			ContextWindow:        400000,
			MaxOutputTokens:      128000,
		},
		"text-embedding-3-large": {
			InputTokenPrice:  0.13,
			OutputTokenPrice: 0.00,
			ContextWindow:    8191,
		},
		"text-embedding-3-small": {
			InputTokenPrice:  0.02,
			OutputTokenPrice: 0.00,
			ContextWindow:    8191,
		},
		"gpt-image-1.5": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.04,
			},
		},
		"gpt-4o-transcribe": {
			AudioPricing: &AudioPricing{
				CostPerMinute: 0.006,
			},
		},
		"gpt-4o-mini-tts": {
			AudioPricing: &AudioPricing{
				CostPer1KChars: 0.015,
			},
		},

		// Anthropic (Claude, Vertex Claude, AWS Bedrock)
		"claude-fable-5-2": {
			InputTokenPrice:      8.00,
			OutputTokenPrice:     40.00,
			CachedInputTokenCost: 0.20,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"claude-opus-5-5": {
			InputTokenPrice:      4.00,
			OutputTokenPrice:     20.00,
			CachedInputTokenCost: 0.20,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"claude-sonnet-5-5": {
			InputTokenPrice:      2.00,
			OutputTokenPrice:     10.00,
			CachedInputTokenCost: 0.10,
			ContextWindow:        1000000,
			MaxOutputTokens:      64000,
		},
		"claude-haiku-5-5": {
			InputTokenPrice:      0.10,
			OutputTokenPrice:     0.50,
			CachedInputTokenCost: 0.01,
			ContextWindow:        1000000,
			MaxOutputTokens:      64000,
		},
		"claude-opus-4-8": {
			InputTokenPrice:      5.00,
			OutputTokenPrice:     25.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        1000000,
			MaxOutputTokens:      64000,
		},
		"claude-opus-4-6": {
			InputTokenPrice:      5.00,
			OutputTokenPrice:     25.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"claude-sonnet-4-6": {
			InputTokenPrice:      3.00,
			OutputTokenPrice:     15.00,
			CachedInputTokenCost: 0.30,
			ContextWindow:        1000000,
			MaxOutputTokens:      64000,
		},
		"claude-opus-4-5": {
			InputTokenPrice:      5.00,
			OutputTokenPrice:     25.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        200000,
			MaxOutputTokens:      64000,
		},
		"claude-sonnet-4-5": {
			InputTokenPrice:      3.00,
			OutputTokenPrice:     15.00,
			CachedInputTokenCost: 0.30,
			ContextWindow:        200000,
			MaxOutputTokens:      64000,
		},
		"claude-haiku-4-5": {
			InputTokenPrice:      1.00,
			OutputTokenPrice:     5.00,
			CachedInputTokenCost: 0.10,
			ContextWindow:        200000,
			MaxOutputTokens:      64000,
		},

		// Google Gemini (AI Studio & Vertex AI)
		"gemini-4-carbon": {
			InputTokenPrice:      4.00,
			OutputTokenPrice:     20.00,
			CachedInputTokenCost: 0.20,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-4-argon": {
			InputTokenPrice:      4.00,
			OutputTokenPrice:     20.00,
			CachedInputTokenCost: 0.20,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-4-neon": {
			InputTokenPrice:      3.00,
			OutputTokenPrice:     15.00,
			CachedInputTokenCost: 0.15,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-4-hydrogen": {
			InputTokenPrice:      1.50,
			OutputTokenPrice:     7.50,
			CachedInputTokenCost: 0.075,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-3.8-flash": {
			InputTokenPrice:      0.75,
			OutputTokenPrice:     3.75,
			CachedInputTokenCost: 0.075,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-3.5-flash-lite": {
			InputTokenPrice:      0.30,
			OutputTokenPrice:     2.50,
			CachedInputTokenCost: 0.03,
			ContextWindow:        1000000,
			MaxOutputTokens:      65536,
		},
		"gemini-embedding-2": {
			InputTokenPrice:  0.20,
			OutputTokenPrice: 0.00,
			ContextWindow:    8192,
		},
		"gemini-3.8-flash-tts": {
			AudioPricing: &AudioPricing{
				CostPer1KChars: 0.010,
			},
		},
		"gemini-nano-banana-2.1": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.039,
			},
		},
		"imagen-4.0-generate-001": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.04,
			},
		},
		"imagen-4.0-fast-generate-001": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.02,
			},
		},

		// xAI
		"grok-4.7": {
			InputTokenPrice:      2.00,
			OutputTokenPrice:     6.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        500000,
			MaxOutputTokens:      128000,
		},
		"grok-4.6": {
			InputTokenPrice:      2.00,
			OutputTokenPrice:     6.00,
			CachedInputTokenCost: 0.50,
			ContextWindow:        500000,
			MaxOutputTokens:      128000,
		},
		"grok-4.20-reasoning": {
			InputTokenPrice:      1.25,
			OutputTokenPrice:     2.50,
			CachedInputTokenCost: 0.31,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"grok-4.20-non-reasoning": {
			InputTokenPrice:      1.25,
			OutputTokenPrice:     2.50,
			CachedInputTokenCost: 0.31,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"grok-code-fast": {
			InputTokenPrice:      1.00,
			OutputTokenPrice:     2.00,
			CachedInputTokenCost: 0.25,
			ContextWindow:        256000,
			MaxOutputTokens:      65536,
		},

		// Mistral
		"mistral-large-4-0": {
			InputTokenPrice:      0.70,
			OutputTokenPrice:     2.10,
			CachedInputTokenCost: 0.07,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"mistral-large-latest": {
			InputTokenPrice:      0.70,
			OutputTokenPrice:     2.10,
			CachedInputTokenCost: 0.07,
			ContextWindow:        1000000,
			MaxOutputTokens:      128000,
		},
		"mistral-medium-3-5": {
			InputTokenPrice:      1.50,
			OutputTokenPrice:     7.50,
			CachedInputTokenCost: 0.15,
			ContextWindow:        256000,
			MaxOutputTokens:      65536,
		},
		"mistral-small-2603": {
			InputTokenPrice:      0.15,
			OutputTokenPrice:     0.60,
			CachedInputTokenCost: 0.015,
			ContextWindow:        256000,
			MaxOutputTokens:      65536,
		},
		"mistral-small-latest": {
			InputTokenPrice:      0.15,
			OutputTokenPrice:     0.60,
			CachedInputTokenCost: 0.015,
			ContextWindow:        256000,
			MaxOutputTokens:      65536,
		},
		"codestral-latest": {
			InputTokenPrice:  0.30,
			OutputTokenPrice: 0.90,
			ContextWindow:    256000,
			MaxOutputTokens:  65536,
		},

		// Cohere
		"command-a-plus-05-2026": {
			InputTokenPrice:  2.50,
			OutputTokenPrice: 10.00,
			ContextWindow:    256000,
			MaxOutputTokens:  32000,
		},
		"command-a-03-2025": {
			InputTokenPrice:  2.50,
			OutputTokenPrice: 10.00,
			ContextWindow:    256000,
			MaxOutputTokens:  32000,
		},
		"command-a-reasoning-08-2025": {
			InputTokenPrice:  2.50,
			OutputTokenPrice: 10.00,
			ContextWindow:    256000,
			MaxOutputTokens:  32000,
		},
		"embed-v4.0": {
			InputTokenPrice:  0.12,
			OutputTokenPrice: 0.00,
			ContextWindow:    128000,
		},
		"rerank-v4.0-pro": {
			RerankCostPer1K: 2.00,
		},
		"rerank-v4.0-fast": {
			RerankCostPer1K: 1.00,
		},

		// Groq
		"openai/gpt-oss-120b": {
			InputTokenPrice:  0.33,
			OutputTokenPrice: 0.71,
			ContextWindow:    131072,
			MaxOutputTokens:  32768,
		},
		"openai/gpt-oss-20b": {
			InputTokenPrice:  0.17,
			OutputTokenPrice: 0.36,
			ContextWindow:    131072,
			MaxOutputTokens:  32768,
		},
		"qwen/qwen3.8-27b": {
			InputTokenPrice:  0.80,
			OutputTokenPrice: 4.00,
			ContextWindow:    131072,
			MaxOutputTokens:  32768,
		},
		"whisper-large-v3-turbo": {
			AudioPricing: &AudioPricing{
				CostPerMinute: 0.00067,
			},
		},
		"whisper-large-v3": {
			AudioPricing: &AudioPricing{
				CostPerMinute: 0.00185,
			},
		},

		// DeepSeek
		"deepseek-chat": {
			InputTokenPrice:      0.28,
			OutputTokenPrice:     0.42,
			CachedInputTokenCost: 0.028,
			ContextWindow:        128000,
			MaxOutputTokens:      8192,
		},
		"deepseek-reasoner": {
			InputTokenPrice:      0.55,
			OutputTokenPrice:     2.19,
			CachedInputTokenCost: 0.14,
			ContextWindow:        128000,
			MaxOutputTokens:      65536,
		},
		"deepseek-v3": {
			InputTokenPrice:  0.28,
			OutputTokenPrice: 0.42,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},
		"deepseek-r1": {
			InputTokenPrice:  0.55,
			OutputTokenPrice: 2.19,
			ContextWindow:    128000,
			MaxOutputTokens:  65536,
		},

		// Perplexity
		"sonar": {
			InputTokenPrice:  1.00,
			OutputTokenPrice: 1.00,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},
		"sonar-pro": {
			InputTokenPrice:  3.00,
			OutputTokenPrice: 15.00,
			ContextWindow:    200000,
			MaxOutputTokens:  8192,
		},
		"sonar-reasoning-pro": {
			InputTokenPrice:  2.00,
			OutputTokenPrice: 8.00,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},

		// Llama 4 & Open-Weight Cloud Hosts (Together, Fireworks, Cerebras, SambaNova,
		// DeepInfra, Nebius, Novita, NVIDIA, Cloudflare, Vertex Model Garden)
		"llama-4-scout-17b-16e-instruct": {
			InputTokenPrice:  0.18,
			OutputTokenPrice: 0.59,
			ContextWindow:    1000000,
			MaxOutputTokens:  16384,
		},
		"llama-4-maverick-17b-128e-instruct": {
			InputTokenPrice:  0.27,
			OutputTokenPrice: 0.85,
			ContextWindow:    1000000,
			MaxOutputTokens:  16384,
		},
		"deepseek-ai/deepseek-r1-0528-maas": {
			InputTokenPrice:  0.55,
			OutputTokenPrice: 2.19,
			ContextWindow:    128000,
			MaxOutputTokens:  65536,
		},

		// Moonshot / Kimi
		"kimi-k2.5": {
			InputTokenPrice:      0.60,
			OutputTokenPrice:     2.50,
			CachedInputTokenCost: 0.15,
			ContextWindow:        256000,
			MaxOutputTokens:      32768,
		},

		// Zhipu / GLM
		"glm-5": {
			InputTokenPrice:  0.50,
			OutputTokenPrice: 2.00,
			ContextWindow:    128000,
			MaxOutputTokens:  16384,
		},

		// DashScope / Qwen
		"qwen3.8-27b": {
			InputTokenPrice:  0.40,
			OutputTokenPrice: 1.60,
			ContextWindow:    131072,
			MaxOutputTokens:  32768,
		},
		"qwen-max": {
			InputTokenPrice:  1.60,
			OutputTokenPrice: 6.40,
			ContextWindow:    131072,
			MaxOutputTokens:  32768,
		},

		// Voyage AI
		"voyage-4": {
			InputTokenPrice:  0.06,
			OutputTokenPrice: 0.00,
			ContextWindow:    32000,
		},
		"voyage-4-lite": {
			InputTokenPrice:  0.02,
			OutputTokenPrice: 0.00,
			ContextWindow:    32000,
		},
		"rerank-2.5": {
			RerankCostPer1K: 0.05,
		},

		// Jina AI
		"jina-embeddings-v4": {
			InputTokenPrice:  0.02,
			OutputTokenPrice: 0.00,
			ContextWindow:    32000,
		},
		"jina-reranker-v2": {
			RerankCostPer1K: 0.05,
		},

		// Upstage
		"solar-pro2": {
			InputTokenPrice:  0.25,
			OutputTokenPrice: 0.75,
			ContextWindow:    65536,
			MaxOutputTokens:  8192,
		},
		"solar-mini": {
			InputTokenPrice:  0.15,
			OutputTokenPrice: 0.15,
			ContextWindow:    32768,
			MaxOutputTokens:  4096,
		},
		"embedding-passage": {
			InputTokenPrice:  0.02,
			OutputTokenPrice: 0.00,
			ContextWindow:    4000,
		},

		// MiniMax
		"minimax-m1": {
			InputTokenPrice:  0.40,
			OutputTokenPrice: 2.20,
			ContextWindow:    1000000,
			MaxOutputTokens:  80000,
		},
		"minimax-text-01": {
			InputTokenPrice:  0.20,
			OutputTokenPrice: 1.10,
			ContextWindow:    1000000,
			MaxOutputTokens:  16384,
		},

		// AI21
		"jamba-large": {
			InputTokenPrice:  2.00,
			OutputTokenPrice: 8.00,
			ContextWindow:    256000,
			MaxOutputTokens:  4096,
		},
		"jamba-mini": {
			InputTokenPrice:  0.20,
			OutputTokenPrice: 0.40,
			ContextWindow:    256000,
			MaxOutputTokens:  4096,
		},

		// Amazon Nova
		"nova-2-pro-v1": {
			InputTokenPrice:  1.25,
			OutputTokenPrice: 5.00,
			ContextWindow:    300000,
			MaxOutputTokens:  16384,
		},
		"nova-2-lite-v1": {
			InputTokenPrice:  0.30,
			OutputTokenPrice: 1.20,
			ContextWindow:    300000,
			MaxOutputTokens:  16384,
		},
		"nova-micro-v1": {
			InputTokenPrice:  0.035,
			OutputTokenPrice: 0.14,
			ContextWindow:    128000,
			MaxOutputTokens:  5120,
		},

		// Inception
		"mercury-coder-small": {
			InputTokenPrice:  0.25,
			OutputTokenPrice: 1.00,
			ContextWindow:    128000,
			MaxOutputTokens:  16384,
		},
		"mercury": {
			InputTokenPrice:  0.25,
			OutputTokenPrice: 1.00,
			ContextWindow:    128000,
			MaxOutputTokens:  16384,
		},

		// Reka
		"reka-flash-3": {
			InputTokenPrice:  0.20,
			OutputTokenPrice: 0.80,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},
		"reka-core": {
			InputTokenPrice:  3.00,
			OutputTokenPrice: 15.00,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},

		// Writer
		"palmyra-x5": {
			InputTokenPrice:  0.60,
			OutputTokenPrice: 6.00,
			ContextWindow:    1000000,
			MaxOutputTokens:  32000,
		},
		"palmyra-x4": {
			InputTokenPrice:  2.50,
			OutputTokenPrice: 10.00,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},

		// StepFun
		"step-2-mini": {
			InputTokenPrice:  0.30,
			OutputTokenPrice: 1.00,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},
		"step-2-16k": {
			InputTokenPrice:  1.50,
			OutputTokenPrice: 5.00,
			ContextWindow:    16384,
			MaxOutputTokens:  8192,
		},

		// ByteDance Volcengine
		"doubao-1.5-pro-32k": {
			InputTokenPrice:  0.11,
			OutputTokenPrice: 0.28,
			ContextWindow:    32768,
			MaxOutputTokens:  12288,
		},

		// Tencent
		"hunyuan-turbo": {
			InputTokenPrice:  0.30,
			OutputTokenPrice: 1.00,
			ContextWindow:    128000,
			MaxOutputTokens:  16384,
		},

		// Sarvam
		"sarvam-m": {
			InputTokenPrice:  0.20,
			OutputTokenPrice: 0.60,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},

		// IBM watsonx
		"ibm/granite-4-h-small": {
			InputTokenPrice:  0.10,
			OutputTokenPrice: 0.30,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},
		"ibm/granite-3-8b-instruct": {
			InputTokenPrice:  0.10,
			OutputTokenPrice: 0.10,
			ContextWindow:    128000,
			MaxOutputTokens:  8192,
		},

		// Black Forest Labs (FLUX image generation)
		"flux-pro-1.1": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.04,
			},
		},
		"flux-pro-1.1-ultra": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.06,
			},
		},
		"flux-kontext-pro": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.04,
			},
		},
		"flux-dev": {
			ImagePricing: &ImagePricing{
				StandardPrice: 0.025,
			},
		},

		// ElevenLabs (TTS / STT)
		"eleven_multilingual_v2": {
			AudioPricing: &AudioPricing{
				CostPer1KChars: 0.18,
			},
		},
		"eleven_flash_v2_5": {
			AudioPricing: &AudioPricing{
				CostPer1KChars: 0.09,
			},
		},
		"scribe_v1": {
			AudioPricing: &AudioPricing{
				CostPerMinute: 0.0067,
			},
		},

		// Deepgram (STT / TTS)
		"nova-3": {
			AudioPricing: &AudioPricing{
				CostPerMinute: 0.0043,
			},
		},
		"aura-2-thalia-en": {
			AudioPricing: &AudioPricing{
				CostPer1KChars: 0.030,
			},
		},
	}
}

func defaultFallbackChatPricing() ModelPricing {
	return ModelPricing{
		InputTokenPrice:  1.0,
		OutputTokenPrice: 2.0,
	}
}

func effectiveReasoningRate(pricing ModelPricing) float64 {
	if pricing.ReasoningTokenCost > 0 {
		return pricing.ReasoningTokenCost
	}
	if pricing.ReasoningTokenPrice > 0 {
		return pricing.ReasoningTokenPrice
	}
	return pricing.OutputTokenPrice
}

func effectiveCachedInputRate(pricing ModelPricing) float64 {
	if pricing.CachedInputTokenCost > 0 {
		return pricing.CachedInputTokenCost
	}
	return pricing.InputTokenPrice
}

func effectiveCacheCreationRate(pricing ModelPricing) float64 {
	if pricing.CacheCreationTokenCost > 0 {
		return pricing.CacheCreationTokenCost
	}
	if pricing.CachedInputTokenCost > 0 {
		return pricing.InputTokenPrice * 1.25
	}
	return pricing.InputTokenPrice
}

var providerPrefixMappings = []struct {
	prefix   string
	provider string
}{
	{"accounts/fireworks/models/", "fireworks"},
	{"@cf/meta/", "cloudflare"},
	// Local / self-hosted zero-cost engines (13)
	{"ollama/", "ollama"},
	{"vllm/", "vllm"},
	{"lmstudio/", "lmstudio"},
	{"sglang/", "sglang"},
	{"llamacpp/", "llamacpp"},
	{"llamafile/", "llamafile"},
	{"docker/", "docker"},
	{"xinference/", "xinference"},
	{"infinity/", "infinity"},
	{"localai/", "localai"},
	{"triton/", "triton"},
	{"oobabooga/", "oobabooga"},
	{"lemonade/", "lemonade"},
	// Cloud & inference providers
	{"groq/", "groq"},
	{"dashscope/", "dashscope"},
	{"together/", "together"},
	{"together_ai/", "together"},
	{"fireworks/", "fireworks"},
	{"fireworks_ai/", "fireworks"},
	{"cerebras/", "cerebras"},
	{"sambanova/", "sambanova"},
	{"deepinfra/", "deepinfra"},
	{"nebius/", "nebius"},
	{"novita/", "novita"},
	{"nvidia/", "nvidia"},
	{"cloudflare/", "cloudflare"},
	{"modelgarden/", "modelgarden"},
	{"scaleway/", "scaleway"},
	{"ovhcloud/", "ovhcloud"},
	{"baseten/", "baseten"},
	{"friendli/", "friendli"},
	{"lambda/", "lambda"},
	{"hyperbolic/", "hyperbolic"},
	{"crusoe/", "crusoe"},
	{"siliconflow/", "siliconflow"},
	{"vertex_ai/", "vertex"},
	{"vertex/", "vertex"},
	{"vclaude/", "vertex"},
	{"studio/", "studio"},
	{"bedrock/", "bedrock"},
	{"deepseek/", "deepseek"},
	{"perplexity/", "perplexity"},
	{"moonshot/", "moonshot"},
	{"zhipu/", "zhipu"},
	{"zai/", "zai"},
	{"voyage/", "voyage"},
	{"jina/", "jina"},
	{"upstage/", "upstage"},
	{"minimax/", "minimax"},
	{"ai21/", "ai21"},
	{"amazon_nova/", "amazon_nova"},
	{"inception/", "inception"},
	{"reka/", "reka"},
	{"writer/", "writer"},
	{"stepfun/", "stepfun"},
	{"volcengine/", "volcengine"},
	{"tencent/", "tencent"},
	{"sarvam/", "sarvam"},
	{"watsonx/", "watsonx"},
	{"bfl/", "bfl"},
	{"elevenlabs/", "elevenlabs"},
	{"deepgram/", "deepgram"},
}

func isLocalZeroCostProvider(provider string) bool {
	switch provider {
	case "ollama",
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
		"lemonade":
		return true
	default:
		return false
	}
}

// normalizeLookupToken trims whitespace and lowercases s without allocating when
// s is already trimmed lowercase ASCII (the hot-path common case).
func normalizeLookupToken(s string) string {
	n := len(s)
	if n == 0 {
		return ""
	}
	if s[0] > ' ' && s[0] < 0x80 && s[n-1] > ' ' && s[n-1] < 0x80 {
		clean := true
		for i := 0; i < n; i++ {
			c := s[i]
			if (c >= 'A' && c <= 'Z') || c >= 0x80 {
				clean = false
				break
			}
		}
		if clean {
			return s
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func trimASCIISpace(s string) string {
	n := len(s)
	if n == 0 || (s[0] > ' ' && s[n-1] > ' ') {
		return s
	}
	return trimASCIISpaceSlow(s)
}

func trimASCIISpaceSlow(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func hasSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	off := len(s) - len(lowerSuffix)
	for i := 0; i < len(lowerSuffix); i++ {
		c := s[off+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerSuffix[i] {
			return false
		}
	}
	return true
}

func isVertexProvider(provider, model string) bool {
	if provider == "vertex" || provider == "vclaude" || provider == "vertex_ai" {
		return true
	}
	if provider != "" {
		p := trimASCIISpace(provider)
		if p != "" {
			return strings.EqualFold(p, "vertex") ||
				strings.EqualFold(p, "vclaude") ||
				strings.EqualFold(p, "vertex_ai")
		}
	}
	if strings.IndexByte(model, '/') < 0 {
		return false
	}
	m := trimASCIISpace(model)
	return hasPrefixFoldASCII(m, "vertex/") ||
		hasPrefixFoldASCII(m, "vertex_ai/") ||
		hasPrefixFoldASCII(m, "vclaude/")
}

func stripVertexModelPrefixes(m string) string {
	if strings.IndexByte(m, '/') < 0 {
		return m
	}
	for {
		switch {
		case hasPrefixFoldASCII(m, "vertex_ai/"):
			m = m[len("vertex_ai/"):]
		case hasPrefixFoldASCII(m, "vertex/"):
			m = m[len("vertex/"):]
		case hasPrefixFoldASCII(m, "vclaude/"):
			m = m[len("vclaude/"):]
		case hasPrefixFoldASCII(m, "publishers/anthropic/models/"):
			m = m[len("publishers/anthropic/models/"):]
		case hasPrefixFoldASCII(m, "publishers/google/models/"):
			m = m[len("publishers/google/models/"):]
		case hasPrefixFoldASCII(m, "google/"):
			m = m[len("google/"):]
		case hasPrefixFoldASCII(m, "anthropic/"):
			m = m[len("anthropic/"):]
		case hasPrefixFoldASCII(m, "models/"):
			m = m[len("models/"):]
		default:
			return m
		}
	}
}

func isVertexRegionalPremiumModel(model string) bool {
	m := trimASCIISpace(model)
	if len(m) < 7 {
		return false
	}

	// Fast path: bare lowercase "gemini-" or "claude-" cannot have an outer slash prefix.
	if strings.HasPrefix(m, "gemini-") {
		return isEligibleGeminiVersion(m[len("gemini-"):])
	}
	if strings.HasPrefix(m, "claude-") {
		return !strings.HasPrefix(m, "claude-2") && !strings.HasPrefix(m, "claude-instant")
	}

	m = stripVertexModelPrefixes(m)
	if len(m) < 7 {
		return false
	}

	c0 := m[0]
	if (c0 == 'g' || c0 == 'G') && hasPrefixFoldASCII(m, "gemini-") {
		return isEligibleGeminiVersion(m[len("gemini-"):])
	}
	if (c0 == 'c' || c0 == 'C') && hasPrefixFoldASCII(m, "claude-") {
		return !hasPrefixFoldASCII(m, "claude-2") && !hasPrefixFoldASCII(m, "claude-instant")
	}
	return false
}

func isEligibleGeminiVersion(rest string) bool {
	if len(rest) == 0 || rest[0] < '0' || rest[0] > '9' {
		// Immediately excludes gemini-embedding-*, gemini-nano-banana-*, gemini-pro, etc.
		return false
	}
	i := 0
	major := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		major = major*10 + int(rest[i]-'0')
		i++
	}
	eligible := false
	if major >= 3 {
		eligible = true
	} else if major == 2 && i+1 < len(rest) && (rest[i] == '.' || rest[i] == '-') {
		j := i + 1
		minor := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			minor = minor*10 + int(rest[j]-'0')
			j++
		}
		eligible = j > i+1 && minor >= 5
	}
	if !eligible {
		return false
	}
	tail := rest[i:]
	if len(tail) < 4 {
		return true
	}
	// Exclude TTS, image, and embedding variants (e.g. gemini-3.8-flash-tts).
	if hasSuffixFoldASCII(tail, "-tts") || hasExcludedGeminiSuffix(tail) {
		return false
	}
	return true
}

func hasExcludedGeminiSuffix(rest string) bool {
	n := len(rest)
	for i := 0; i < n; i++ {
		switch rest[i] {
		case '-':
			if i+5 <= n && hasPrefixFoldASCII(rest[i:], "-tts-") {
				return true
			}
			if i+6 <= n && hasPrefixFoldASCII(rest[i:], "-image") {
				return true
			}
		case 'e', 'E':
			if i+9 <= n && hasPrefixFoldASCII(rest[i:], "embedding") {
				return true
			}
		}
	}
	return false
}

// vertexRegionalPricingSnapshot holds live GCP Cloud Billing synced Vertex AI regional
// pricing state published atomically without locking hot-path readers. Stored independently
// of defaultCatalog so RemotePricingSyncer / LoadPricingFile reloads never discard synced
// GCP billing ratios or overrides.
type vertexRegionalPricingSnapshot struct {
	fallbackMultiplier float64
	defaultMultiplier  float64
	modelMultipliers   map[string]float64
	globalOverrides    map[string]ModelPricing
	regionalOverrides  map[string]ModelPricing
}

var defaultVertexRegionalPricing atomic.Pointer[vertexRegionalPricingSnapshot]

func isValidRegionalMultiplier(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= minValidRegionalMultiplier && v <= maxValidRegionalMultiplier
}

// ResetVertexRegionalPricing clears any live GCP Cloud Billing synced regional multipliers
// and overrides, restoring the built-in default 1.10x Vertex regional multiplier.
func ResetVertexRegionalPricing() {
	defaultVertexRegionalPricing.Store(nil)
}

func swapVertexRegionalPricing(snap *vertexRegionalPricingSnapshot) {
	defaultVertexRegionalPricing.Store(snap)
}

func lookupSyncedMultiplier(snap *vertexRegionalPricingSnapshot, model string) (float64, bool) {
	if snap == nil || len(snap.modelMultipliers) == 0 {
		return 0, false
	}
	raw := normalizeLookupToken(model)
	if m, ok := snap.modelMultipliers[raw]; ok && isValidRegionalMultiplier(m) {
		return m, true
	}
	if canonical := normalizeModelName(raw); canonical != raw {
		if m, ok := snap.modelMultipliers[canonical]; ok && isValidRegionalMultiplier(m) {
			return m, true
		}
	}
	return 0, false
}

func lookupSyncedModelPricing(overrides map[string]ModelPricing, model string) (ModelPricing, bool) {
	if len(overrides) == 0 {
		return ModelPricing{}, false
	}
	raw := normalizeLookupToken(model)
	if p, ok := overrides[raw]; ok {
		return p, true
	}
	if canonical := normalizeModelName(raw); canonical != raw {
		if p, ok := overrides[canonical]; ok {
			return p, true
		}
	}
	return ModelPricing{}, false
}

// normalizeVertexRegion strips whitespace and multi-account "#acct-N" suffixes from region.
// Returns the normalized base region and true if it represents a non-global regional endpoint.
func normalizeVertexRegion(region string) (string, bool) {
	reg := trimASCIISpace(region)
	if reg == "" {
		return "", false
	}
	if idx := strings.IndexByte(reg, '#'); idx >= 0 {
		reg = trimASCIISpace(reg[:idx])
		if reg == "" {
			return "", false
		}
	}
	if len(reg) == len("global") && (reg == "global" || strings.EqualFold(reg, "global")) {
		return "global", false
	}
	return reg, true
}

// VertexRegionalMultiplier returns the GCP Vertex AI regional endpoint pricing multiplier
// for a given (provider, region, model) tuple.
//
// Google Cloud Vertex AI bills non-global endpoints (single-region endpoints such as
// us-central1, asia-northeast3, us-east5, europe-west4, and geo-pinned endpoints such as
// us or eu) at a regional premium relative to the global endpoint SKU (default +10% / 1.10x,
// dynamically updated when GCPBillingSyncer is active) for Gemini 2.5+/3.x+/4.x+ and
// Claude-on-Vertex models. Multi-account region suffixes (e.g. "#acct-1") are stripped
// before evaluation. Returns 1.0 for non-Vertex providers, empty or global regions, and
// embedding/image/audio/legacy models.
func VertexRegionalMultiplier(provider, region, model string) float64 {
	return vertexRegionalMultiplierWithSnap(defaultVertexRegionalPricing.Load(), provider, region, model)
}

func vertexRegionalMultiplierWithSnap(snap *vertexRegionalPricingSnapshot, provider, region, model string) float64 {
	if !isVertexProvider(provider, model) {
		return 1.0
	}
	if _, isRegional := normalizeVertexRegion(region); !isRegional {
		return 1.0
	}
	if snap != nil {
		if m, ok := lookupSyncedMultiplier(snap, model); ok {
			return m
		}
	}
	if !isVertexRegionalPremiumModel(model) {
		return 1.0
	}
	if snap != nil {
		if isValidRegionalMultiplier(snap.defaultMultiplier) {
			return snap.defaultMultiplier
		}
		if isValidRegionalMultiplier(snap.fallbackMultiplier) {
			return snap.fallbackMultiplier
		}
	}
	return vertexRegionalMultiple
}

// IsLocalZeroCostProvider reports whether provider is a self-hosted / local
// inference engine whose default token cost is genuinely $0.00.
func IsLocalZeroCostProvider(provider string) bool {
	return isLocalZeroCostProvider(normalizeLookupToken(provider))
}

func inferProviderFromModel(raw string) string {
	for _, mapping := range providerPrefixMappings {
		if strings.HasPrefix(raw, mapping.prefix) {
			return mapping.provider
		}
	}
	return ""
}

func lookupPricing(provider, model string) (ModelPricing, bool) {
	return defaultCatalog.Load().lookup(provider, model)
}

func lookupPricingValue(provider, model string) (ModelPricing, bool) {
	return defaultCatalog.Load().lookupValue(provider, model)
}

func (c *PricingCatalog) lookup(provider, model string) (ModelPricing, bool) {
	p, ok := c.lookupValue(provider, model)
	if !ok {
		return ModelPricing{}, false
	}
	return cloneModelPricing(p), true
}

func (c *PricingCatalog) lookupValue(provider, model string) (ModelPricing, bool) {
	prov := normalizeLookupToken(provider)
	raw := normalizeLookupToken(model)
	if raw == "" {
		return ModelPricing{}, false
	}

	// O(1) direct exact-hit fast-path before provider-prefix scans and normalizeModelName.
	if prov != "" {
		inProviders := false
		if idx, bit := providerFilterBit(prov); (c.providerFilter[idx] & bit) != 0 {
			if pm, ok := c.providers[prov]; ok {
				inProviders = true
				if p, exists := pm[raw]; exists {
					return p, true
				}
			}
		}
		if !inProviders {
			if isLocalZeroCostProvider(prov) {
				if base, exists := c.models[raw]; exists {
					return ModelPricing{
						ContextWindow:   base.ContextWindow,
						MaxOutputTokens: base.MaxOutputTokens,
					}, true
				}
			} else if prov != "azure" {
				if p, exists := c.models[raw]; exists {
					return p, true
				}
			}
		}
	} else if strings.IndexByte(raw, '/') < 0 {
		// Every providerPrefixMappings prefix contains '/', so models without '/'
		// cannot match inferProviderFromModel and resolve directly via c.models[raw].
		if p, exists := c.models[raw]; exists {
			return p, true
		}
	}

	// O(1) bounded per-catalog memoization for aliased, dated, prefixed, and unknown model IDs.
	cacheKey := pricingLookupKey{provider: prov, model: raw}
	if entry, ok := c.lookupCache.load(cacheKey); ok {
		if !entry.found {
			return ModelPricing{}, false
		}
		return entry.pricing, true
	}

	p, found := c.lookupSlow(prov, raw)

	if c.lookupCacheSize.Load() < maxLookupCacheEntries {
		if c.lookupCacheSize.Add(1) <= maxLookupCacheEntries {
			if _, loaded := c.lookupCache.loadOrStore(cacheKey, cachedPricingLookup{
				pricing: cloneModelPricing(p),
				found:   found,
			}); loaded {
				c.lookupCacheSize.Add(-1)
			}
		} else {
			c.lookupCacheSize.Add(-1)
		}
	}

	if !found {
		return ModelPricing{}, false
	}
	return p, true
}

func (c *PricingCatalog) lookupSlow(prov, raw string) (ModelPricing, bool) {
	if prov == "" {
		prov = inferProviderFromModel(raw)
	}
	normalized := normalizeModelName(raw)

	if prov != "" {
		if pm, ok := c.providers[prov]; ok {
			if p, exists := pm[raw]; exists {
				return cloneModelPricing(p), true
			}
			if p, exists := pm[normalized]; exists {
				return cloneModelPricing(p), true
			}
			if strings.HasPrefix(normalized, "azure-") {
				base := strings.TrimPrefix(normalized, "azure-")
				if p, exists := pm[base]; exists {
					return cloneModelPricing(p), true
				}
			}
		}
		if isLocalZeroCostProvider(prov) {
			var local ModelPricing
			if base, exists := c.models[raw]; exists {
				local.ContextWindow = base.ContextWindow
				local.MaxOutputTokens = base.MaxOutputTokens
			} else if base, exists := c.models[normalized]; exists {
				local.ContextWindow = base.ContextWindow
				local.MaxOutputTokens = base.MaxOutputTokens
			}
			return local, true
		}
		if prov == "azure" && !strings.HasPrefix(normalized, "azure-") {
			if p, exists := c.models["azure-"+normalized]; exists {
				return cloneModelPricing(p), true
			}
		}
	}

	if p, exists := c.models[raw]; exists {
		return cloneModelPricing(p), true
	}
	if p, exists := c.models[normalized]; exists {
		return cloneModelPricing(p), true
	}

	if strings.HasPrefix(normalized, "azure-") {
		base := strings.TrimPrefix(normalized, "azure-")
		if pm, ok := c.providers["azure"]; ok {
			if p, exists := pm[base]; exists {
				return cloneModelPricing(p), true
			}
		}
		if p, exists := c.models[base]; exists {
			return cloneModelPricing(p), true
		}
	}

	return ModelPricing{}, false
}

// UpdateModelPricing updates or inserts pricing metadata for a model, optionally scoped to a provider.
// It uses copy-on-write on the immutable catalog and is safe for concurrent use with all readers.
func UpdateModelPricing(provider, model string, pricing ModelPricing) {
	catalogWriteMu.Lock()
	defer catalogWriteMu.Unlock()
	next := cloneCatalog(defaultCatalog.Load())
	next.applyUpdate(provider, model, pricing)
	defaultCatalog.Store(next)
}

// CalculateDetailedCostWithCacheAndRegion calculates the USD cost for a request taking into
// account prompt cache read discounts, cache creation (write) surcharges, reasoning token
// rates, and region-specific provider surcharges (such as Vertex AI's +10% regional endpoint SKU).
// cachedInputTokens and cacheCreationTokens are clamped so cachedInputTokens + cacheCreationTokens <= inputTokens.
func CalculateDetailedCostWithCacheAndRegion(
	provider, region, model string,
	inputTokens, cachedInputTokens, cacheCreationTokens, outputTokens, reasoningTokens int,
) float64 {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if cachedInputTokens < 0 {
		cachedInputTokens = 0
	}
	if cacheCreationTokens < 0 {
		cacheCreationTokens = 0
	}
	if cachedInputTokens > inputTokens {
		cachedInputTokens = inputTokens
	}
	if remaining := inputTokens - cachedInputTokens; cacheCreationTokens > remaining {
		cacheCreationTokens = remaining
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if reasoningTokens < 0 {
		reasoningTokens = 0
	}

	var (
		pricing             ModelPricing
		exists              bool
		usedRegionalPricing bool
	)

	snap := defaultVertexRegionalPricing.Load()
	if snap != nil && isVertexProvider(provider, model) {
		_, isRegional := normalizeVertexRegion(region)
		if isRegional {
			if p, ok := lookupSyncedModelPricing(snap.regionalOverrides, model); ok {
				pricing = p
				exists = true
				usedRegionalPricing = true
			}
		}
		if !exists {
			if p, ok := lookupSyncedModelPricing(snap.globalOverrides, model); ok {
				pricing = p
				exists = true
			}
		}
	}

	if !exists {
		pricing, exists = lookupPricingValue(provider, model)
		if !exists {
			pricing = defaultFallbackChatPricing()
		}
	}

	uncachedInputTokens := inputTokens - cachedInputTokens - cacheCreationTokens
	var total float64
	if uncachedInputTokens > 0 {
		total += float64(uncachedInputTokens) * pricing.InputTokenPrice
	}
	if cachedInputTokens > 0 {
		total += float64(cachedInputTokens) * effectiveCachedInputRate(pricing)
	}
	if cacheCreationTokens > 0 {
		total += float64(cacheCreationTokens) * effectiveCacheCreationRate(pricing)
	}
	if outputTokens > 0 {
		total += float64(outputTokens) * pricing.OutputTokenPrice
	}
	if reasoningTokens > 0 {
		total += float64(reasoningTokens) * effectiveReasoningRate(pricing)
	}
	total /= tokensPerMillion

	if region != "" && !usedRegionalPricing {
		if mult := vertexRegionalMultiplierWithSnap(snap, provider, region, model); mult != 1.0 {
			total *= mult
		}
	}
	return total
}

// CalculateDetailedCostWithCache calculates the USD cost for a request taking into account
// prompt cache read discounts, cache creation (write) surcharges, and reasoning token rates.
// cachedReadTokens and cacheCreationTokens are clamped so cachedReadTokens + cacheCreationTokens <= inputTokens.
func CalculateDetailedCostWithCache(
	provider, model string,
	inputTokens, cachedReadTokens, cacheCreationTokens, outputTokens, reasoningTokens int,
) float64 {
	return CalculateDetailedCostWithCacheAndRegion(provider, "", model, inputTokens, cachedReadTokens, cacheCreationTokens, outputTokens, reasoningTokens)
}

// CalculateDetailedCostForRegion calculates the USD cost for a request taking into account
// cached input token discounts, reasoning token rates, and region-specific provider surcharges.
func CalculateDetailedCostForRegion(provider, region, model string, inputTokens, cachedInputTokens, outputTokens, reasoningTokens int) float64 {
	return CalculateDetailedCostWithCacheAndRegion(provider, region, model, inputTokens, cachedInputTokens, 0, outputTokens, reasoningTokens)
}

// CalculateDetailedCost calculates the USD cost for a request taking into account
// cached input token discounts and reasoning token rates.
// cachedInputTokens is clamped to [0, inputTokens] so non-cached tokens pay the full input rate
// and cached tokens pay CachedInputTokenCost (falling back to InputTokenPrice if unset).
// reasoningTokens pay ReasoningTokenCost (defaulting to OutputTokenPrice if 0).
func CalculateDetailedCost(provider, model string, inputTokens, cachedInputTokens, outputTokens, reasoningTokens int) float64 {
	return CalculateDetailedCostWithCacheAndRegion(provider, "", model, inputTokens, cachedInputTokens, 0, outputTokens, reasoningTokens)
}

// CalculateCost calculates the USD cost for a model given total input and output token counts.
func CalculateCost(model string, inputTokens, outputTokens int) float64 {
	return CalculateDetailedCostWithCacheAndRegion("", "", model, inputTokens, 0, 0, outputTokens, 0)
}

// CalculateChatCostForProviderRegion calculates the USD cost for a chat completion request
// using provider-scoped pricing overrides and region-specific surcharges (such as Vertex AI's
// +10% regional endpoint SKU premium).
func CalculateChatCostForProviderRegion(provider, region, model string, usage openai.Usage) float64 {
	promptTokens := int(usage.PromptTokens)
	cachedTokens := 0
	cacheCreationTokens := 0
	if usage.PromptTokensDetails != nil {
		cachedTokens = int(usage.PromptTokensDetails.CachedTokens)
		cacheCreationTokens = int(usage.PromptTokensDetails.CacheCreationTokens)
	}
	completionTokens := int(usage.CompletionTokens)
	reasoningTokens := 0
	if usage.CompletionTokensDetails != nil {
		reasoningTokens = int(usage.CompletionTokensDetails.ReasoningTokens)
	}

	if completionTokens < 0 {
		completionTokens = 0
	}
	if reasoningTokens < 0 {
		reasoningTokens = 0
	}

	// OpenAI-compatible usage reports reasoning_tokens as a subset of completion_tokens.
	outputTokens := completionTokens
	if reasoningTokens > 0 && completionTokens >= reasoningTokens {
		outputTokens = completionTokens - reasoningTokens
	}

	return RoundUSD(CalculateDetailedCostWithCacheAndRegion(provider, region, model, promptTokens, cachedTokens, cacheCreationTokens, outputTokens, reasoningTokens))
}

// CalculateChatCostForProvider calculates the USD cost for a chat completion request
// using provider-scoped pricing overrides when available.
func CalculateChatCostForProvider(provider, model string, usage openai.Usage) float64 {
	return CalculateChatCostForProviderRegion(provider, "", model, usage)
}

// RoundUSD drops float noise below a trillionth of a dollar: token prices per
// million make sums like 0.000006800000000000001 that showed in usage.cost.
func RoundUSD(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	return math.Round(v*1e12) / 1e12
}

// CalculateChatCost calculates the USD cost for a chat completion request.
func CalculateChatCost(model string, usage openai.Usage) float64 {
	return CalculateChatCostForProvider("", model, usage)
}

// CalculateEmbeddingCostForProvider calculates the USD cost for an embedding request
// using provider-scoped pricing overrides (including zero-cost local providers).
func CalculateEmbeddingCostForProvider(provider, model string, usage openai.EmbeddingUsage) float64 {
	if usage.TotalTokens <= 0 {
		return 0
	}
	pricing, exists := lookupPricing(provider, model)
	if !exists {
		pricing = ModelPricing{
			InputTokenPrice: 0.1, // Default $0.10 per 1M tokens
		}
	}
	return float64(usage.TotalTokens) * pricing.InputTokenPrice / tokensPerMillion
}

// CalculateEmbeddingCost calculates the USD cost for an embedding request.
func CalculateEmbeddingCost(model string, usage openai.EmbeddingUsage) float64 {
	return CalculateEmbeddingCostForProvider("", model, usage)
}

// CalculateImageCost calculates the USD cost for image generation.
func CalculateImageCost(model string, request *openai.ImageGenerationRequest, numImages int) float64 {
	if numImages <= 0 {
		return 0
	}
	pricing, exists := lookupPricing("", model)
	if !exists {
		return float64(numImages) * 0.04 // Default modern image generation price
	}
	if pricing.ImagePricing == nil {
		if isLocalZeroCostProvider(inferProviderFromModel(strings.ToLower(strings.TrimSpace(model)))) {
			return 0
		}
		return float64(numImages) * 0.04 // Default modern image generation price
	}
	return calculateImageCostFromPricing(pricing, request, numImages)
}

func calculateImageCostFromPricing(pricing ModelPricing, request *openai.ImageGenerationRequest, numImages int) float64 {
	baseCost := pricing.ImagePricing.StandardPrice

	if request != nil {
		if request.Quality != nil && strings.ToLower(*request.Quality) == "hd" && pricing.ImagePricing.HDPrice > 0 {
			baseCost = pricing.ImagePricing.HDPrice
		}
		if request.Size != nil {
			switch *request.Size {
			case "1792x1024", "1024x1792":
				baseCost *= 2.0
			case "512x512":
				baseCost *= 0.5
			}
		}
	}

	return float64(numImages) * baseCost
}

// CalculateAudioCost calculates the USD cost for audio transcription (minutes) or synthesis (characters).
func CalculateAudioCost(provider, model string, minutes float64, characters int) float64 {
	pricing, exists := lookupPricing(provider, model)
	if !exists || pricing.AudioPricing == nil {
		return 0
	}
	var total float64
	if minutes > 0 && pricing.AudioPricing.CostPerMinute > 0 {
		total += minutes * pricing.AudioPricing.CostPerMinute
	}
	if characters > 0 && pricing.AudioPricing.CostPer1KChars > 0 {
		total += float64(characters) * pricing.AudioPricing.CostPer1KChars / unitsPerThousand
	}
	return total
}

// CalculateRerankCost calculates the USD cost for rerank API requests given the number of search units.
func CalculateRerankCost(provider, model string, searches int) float64 {
	if searches <= 0 {
		return 0
	}
	pricing, exists := lookupPricing(provider, model)
	if !exists || pricing.RerankCostPer1K <= 0 {
		return 0
	}
	return float64(searches) * pricing.RerankCostPer1K / unitsPerThousand
}

// ContextWindow returns the maximum input context window in tokens for a provider/model pair,
// or 0 if the model is not in the pricing catalog.
func ContextWindow(provider, model string) int {
	pricing, exists := lookupPricing(provider, model)
	if !exists {
		return 0
	}
	return pricing.ContextWindow
}

// GetModelPricing returns the pricing information for a given model.
func GetModelPricing(model string) (ModelPricing, error) {
	return GetModelPricingForProvider("", model)
}

// GetModelPricingForProvider returns the pricing information for a given provider and model.
func GetModelPricingForProvider(provider, model string) (ModelPricing, error) {
	pricing, exists := lookupPricing(provider, model)
	if !exists {
		return ModelPricing{}, fmt.Errorf("pricing not available for model: %s", model)
	}
	return pricing, nil
}

func isASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// stripBedrockVersionSuffix strips a trailing "-v<digits>:<digits>" suffix without regex overhead.
func stripBedrockVersionSuffix(s string) string {
	colon := strings.LastIndexByte(s, ':')
	if colon < 3 || colon == len(s)-1 || !isASCIIDigits(s[colon+1:]) {
		return s
	}
	i := colon - 1
	for i >= 0 && s[i] >= '0' && s[i] <= '9' {
		i--
	}
	if i == colon-1 || i < 1 || s[i] != 'v' || s[i-1] != '-' {
		return s
	}
	return s[:i-1]
}

// stripDateSuffix strips trailing "@YYYYMMDD", "-YYYYMMDD", or "-YYYY-MM-DD" suffixes without regex overhead.
func stripDateSuffix(s string) string {
	n := len(s)
	if n >= 11 {
		base := n - 11
		if s[base] == '-' &&
			s[base+5] == '-' &&
			s[base+8] == '-' &&
			isASCIIDigits(s[base+1:base+5]) &&
			isASCIIDigits(s[base+6:base+8]) &&
			isASCIIDigits(s[base+9:base+11]) {
			return s[:base]
		}
	}
	if n >= 9 {
		base := n - 9
		if (s[base] == '@' || s[base] == '-') && isASCIIDigits(s[base+1:base+9]) {
			return s[:base]
		}
	}
	return s
}

// normalizeModelName normalizes provider-prefixed, regional, and dated model names
// into canonical catalog keys. Azure prefixes are evaluated before base model rules
// so azure-* identifiers are never shadowed by bare OpenAI names.
func normalizeModelName(model string) string {
	lower := normalizeLookupToken(model)
	if lower == "" {
		return ""
	}

	// Handle Azure prefixes FIRST so azure-* models are never shadowed by OpenAI rules.
	if strings.HasPrefix(lower, "azure") {
		for _, azurePrefix := range []string{"azure_openai/", "azure/", "azure-"} {
			if strings.HasPrefix(lower, azurePrefix) {
				rest := strings.TrimPrefix(lower, azurePrefix)
				return "azure-" + normalizeBaseModelName(rest)
			}
		}
	}

	return normalizeBaseModelName(lower)
}

var outerProviderPrefixes = []string{
	"accounts/fireworks/models/",
	"@cf/meta/",
	"openrouter/",
	"bedrock/",
	"vertex_ai/",
	"vertex/",
	"vclaude/",
	"publishers/anthropic/models/",
	"studio/",
	"modelgarden/",
	"groq/",
	"deepseek/",
	"together_ai/",
	"together/",
	"fireworks_ai/",
	"fireworks/",
	"perplexity/",
	"cerebras/",
	"sambanova/",
	"deepinfra/",
	"nebius/",
	"novita/",
	"nvidia/",
	"cloudflare/",
	"dashscope/",
	"moonshot/",
	"zhipu/",
	"zai/",
	"voyage/",
	"jina/",
	"upstage/",
	"minimax/",
	"ai21/",
	"amazon_nova/",
	"inception/",
	"reka/",
	"writer/",
	"stepfun/",
	"volcengine/",
	"tencent/",
	"sarvam/",
	"watsonx/",
	"bfl/",
	"elevenlabs/",
	"deepgram/",
	"scaleway/",
	"ovhcloud/",
	"baseten/",
	"friendli/",
	"lambda/",
	"hyperbolic/",
	"crusoe/",
	"siliconflow/",
	"ollama/",
	"vllm/",
	"lmstudio/",
	"sglang/",
	"llamacpp/",
	"llamafile/",
	"docker/",
	"xinference/",
	"infinity/",
	"localai/",
	"triton/",
	"oobabooga/",
	"lemonade/",
	"models/",
}

var innerVendorPrefixes = []string{
	"us.anthropic.",
	"eu.anthropic.",
	"apac.anthropic.",
	"global.anthropic.",
	"anthropic.",
	"anthropic/",
	"openai/",
	"google/",
	"x-ai/",
	"xai/",
	"mistralai/",
	"mistral/",
	"cohere/",
	"meta-llama/",
	"meta/",
	"deepseek-ai/",
	"moonshotai/",
	"zhipuai/",
	"qwen/",
}

func stripOuterProviderPrefixes(lower string) string {
	for {
		stripped := false
		for _, prefix := range outerProviderPrefixes {
			if strings.HasPrefix(lower, prefix) {
				lower = strings.TrimPrefix(lower, prefix)
				stripped = true
				break
			}
		}
		if !stripped {
			return lower
		}
	}
}

func stripInnerVendorPrefix(lower string) string {
	for _, prefix := range innerVendorPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimPrefix(lower, prefix)
		}
	}
	return lower
}

type modelNormalizationRule struct {
	pattern   string
	canonical string
	exact     bool
}

var extendedProviderModelRules = []modelNormalizationRule{
	// Google Imagen 4
	{pattern: "imagen-4.0-fast-generate-001", canonical: "imagen-4.0-fast-generate-001"},
	{pattern: "imagen-4.0-generate-001", canonical: "imagen-4.0-generate-001"},

	// DeepSeek
	{pattern: "deepseek-chat", canonical: "deepseek-chat"},
	{pattern: "deepseek-reasoner", canonical: "deepseek-reasoner"},
	{pattern: "deepseek-v3", canonical: "deepseek-v3"},
	{pattern: "deepseek-r1", canonical: "deepseek-r1"},

	// Perplexity
	{pattern: "sonar-reasoning-pro", canonical: "sonar-reasoning-pro"},
	{pattern: "sonar-pro", canonical: "sonar-pro"},
	{pattern: "sonar", canonical: "sonar", exact: true},

	// Llama 4 / Open-Weight Cloud Hosts
	{pattern: "llama-4-scout-17b-16e-instruct", canonical: "llama-4-scout-17b-16e-instruct"},
	{pattern: "llama-4-scout", canonical: "llama-4-scout-17b-16e-instruct"},
	{pattern: "llama-4-maverick-17b-128e-instruct", canonical: "llama-4-maverick-17b-128e-instruct"},

	// Moonshot / Kimi
	{pattern: "kimi-k2.5", canonical: "kimi-k2.5"},
	{pattern: "kimi-k2-5", canonical: "kimi-k2.5"},

	// Zhipu / GLM (also served via Z.AI)
	{pattern: "glm-5", canonical: "glm-5", exact: true},

	// DashScope / Qwen
	{pattern: "qwen-max", canonical: "qwen-max"},

	// Voyage AI
	{pattern: "voyage-4-lite", canonical: "voyage-4-lite"},
	{pattern: "voyage-4", canonical: "voyage-4", exact: true},
	{pattern: "rerank-2.5", canonical: "rerank-2.5"},
	{pattern: "rerank-2-5", canonical: "rerank-2.5"},

	// Jina AI
	{pattern: "jina-embeddings-v4", canonical: "jina-embeddings-v4"},
	{pattern: "jina-reranker-v2", canonical: "jina-reranker-v2"},

	// Upstage
	{pattern: "solar-pro2", canonical: "solar-pro2"},
	{pattern: "solar-pro-2", canonical: "solar-pro2"},
	{pattern: "solar-mini", canonical: "solar-mini"},
	{pattern: "embedding-passage", canonical: "embedding-passage"},

	// MiniMax
	{pattern: "minimax-m1", canonical: "minimax-m1"},
	{pattern: "minimax-text-01", canonical: "minimax-text-01"},

	// AI21
	{pattern: "jamba-large", canonical: "jamba-large"},
	{pattern: "jamba-mini", canonical: "jamba-mini"},

	// Amazon Nova
	{pattern: "nova-2-pro", canonical: "nova-2-pro-v1"},
	{pattern: "nova-2-lite", canonical: "nova-2-lite-v1"},
	{pattern: "nova-micro", canonical: "nova-micro-v1"},

	// Inception (most specific first)
	{pattern: "mercury-coder-small", canonical: "mercury-coder-small"},
	{pattern: "mercury", canonical: "mercury", exact: true},

	// Reka
	{pattern: "reka-flash-3", canonical: "reka-flash-3"},
	{pattern: "reka-core", canonical: "reka-core"},

	// Writer
	{pattern: "palmyra-x5", canonical: "palmyra-x5"},
	{pattern: "palmyra-x4", canonical: "palmyra-x4"},

	// StepFun
	{pattern: "step-2-mini", canonical: "step-2-mini"},
	{pattern: "step-2-16k", canonical: "step-2-16k"},

	// ByteDance Volcengine
	{pattern: "doubao-1.5-pro-32k", canonical: "doubao-1.5-pro-32k"},
	{pattern: "doubao-1-5-pro-32k", canonical: "doubao-1.5-pro-32k"},

	// Tencent
	{pattern: "hunyuan-turbo", canonical: "hunyuan-turbo"},

	// Sarvam
	{pattern: "sarvam-m", canonical: "sarvam-m"},

	// IBM watsonx
	{pattern: "granite-4-h-small", canonical: "ibm/granite-4-h-small"},
	{pattern: "granite-3-8b-instruct", canonical: "ibm/granite-3-8b-instruct"},

	// Black Forest Labs (most specific first)
	{pattern: "flux-pro-1.1-ultra", canonical: "flux-pro-1.1-ultra"},
	{pattern: "flux-pro-1.1", canonical: "flux-pro-1.1"},
	{pattern: "flux-kontext-pro", canonical: "flux-kontext-pro"},
	{pattern: "flux-dev", canonical: "flux-dev"},

	// ElevenLabs
	{pattern: "eleven_multilingual_v2", canonical: "eleven_multilingual_v2"},
	{pattern: "eleven_flash_v2_5", canonical: "eleven_flash_v2_5"},
	{pattern: "scribe_v1", canonical: "scribe_v1"},

	// Deepgram
	{pattern: "nova-3", canonical: "nova-3", exact: true},
	{pattern: "aura-2-thalia-en", canonical: "aura-2-thalia-en"},
}

func normalizeExtendedProviderModel(clean string) (string, bool) {
	for _, rule := range extendedProviderModelRules {
		if rule.exact {
			if clean == rule.pattern {
				return rule.canonical, true
			}
		} else if strings.Contains(clean, rule.pattern) {
			return rule.canonical, true
		}
	}
	return "", false
}

func normalizeBaseModelName(lower string) string {
	// Strip outer router/provider wrappers cleanly without losing slash-qualified
	// canonical identifiers such as "openai/gpt-oss-*", "qwen/qwen3.8-27b", or
	// "deepseek-ai/deepseek-r1-0528-maas".
	lower = stripOuterProviderPrefixes(lower)

	// Check slash-qualified open-weight models before stripping vendor prefixes.
	switch {
	case strings.Contains(lower, "gpt-oss-120b"):
		return "openai/gpt-oss-120b"
	case strings.Contains(lower, "gpt-oss-20b"):
		return "openai/gpt-oss-20b"
	case strings.Contains(lower, "qwen3.8-27b"):
		return "qwen/qwen3.8-27b"
	case strings.Contains(lower, "deepseek-r1-0528-maas"):
		return "deepseek-ai/deepseek-r1-0528-maas"
	}

	// Strip Bedrock cross-region / Anthropic / OpenRouter / vendor org prefixes.
	lower = stripInnerVendorPrefix(lower)

	// Strip Bedrock version suffixes (-v1:0), batch tags (@batch), and date pins.
	clean := strings.TrimSuffix(lower, "@batch")
	clean = stripBedrockVersionSuffix(clean)
	clean = stripDateSuffix(clean)

	// OpenAI Dec 2026 models (most specific first)
	switch {
	case strings.Contains(clean, "gpt-6.2-astra"):
		return "gpt-6.2-astra"
	case strings.Contains(clean, "gpt-6.2-sol"):
		return "gpt-6.2-sol"
	case strings.Contains(clean, "gpt-6-luna"):
		return "gpt-6-luna"
	case strings.Contains(clean, "gpt-5.6"):
		return "gpt-5.6"
	case strings.Contains(clean, "gpt-5.4-mini"):
		return "gpt-5.4-mini"
	case strings.Contains(clean, "gpt-5.4-nano"):
		return "gpt-5.4-nano"
	case strings.Contains(clean, "gpt-5.4"):
		return "gpt-5.4"
	case strings.Contains(clean, "text-embedding-3-large"):
		return "text-embedding-3-large"
	case strings.Contains(clean, "text-embedding-3-small"):
		return "text-embedding-3-small"
	case strings.Contains(clean, "gpt-image-1.5"):
		return "gpt-image-1.5"
	case strings.Contains(clean, "gpt-4o-transcribe"):
		return "gpt-4o-transcribe"
	case strings.Contains(clean, "gpt-4o-mini-tts"):
		return "gpt-4o-mini-tts"
	}

	// Anthropic Claude Dec 2026 models (accept both hyphen and dot version forms)
	if strings.Contains(clean, "claude") {
		claudeNorm := clean
		if strings.IndexByte(clean, '.') >= 0 {
			claudeNorm = strings.ReplaceAll(clean, ".", "-")
		}
		switch {
		case strings.Contains(claudeNorm, "claude-fable-5-2"):
			return "claude-fable-5-2"
		case strings.Contains(claudeNorm, "claude-opus-5-5"):
			return "claude-opus-5-5"
		case strings.Contains(claudeNorm, "claude-sonnet-5-5"):
			return "claude-sonnet-5-5"
		case strings.Contains(claudeNorm, "claude-haiku-5-5"):
			return "claude-haiku-5-5"
		case strings.Contains(claudeNorm, "claude-opus-4-8"):
			return "claude-opus-4-8"
		case strings.Contains(claudeNorm, "claude-opus-4-6"):
			return "claude-opus-4-6"
		case strings.Contains(claudeNorm, "claude-sonnet-4-6"):
			return "claude-sonnet-4-6"
		case strings.Contains(claudeNorm, "claude-opus-4-5"):
			return "claude-opus-4-5"
		case strings.Contains(claudeNorm, "claude-sonnet-4-5"):
			return "claude-sonnet-4-5"
		case strings.Contains(claudeNorm, "claude-haiku-4-5"):
			return "claude-haiku-4-5"
		}
	}

	// Google Gemini Dec 2026 models (most specific first)
	switch {
	case strings.Contains(clean, "gemini-4-carbon"):
		return "gemini-4-carbon"
	case strings.Contains(clean, "gemini-4-argon"):
		return "gemini-4-argon"
	case strings.Contains(clean, "gemini-4-neon"):
		return "gemini-4-neon"
	case strings.Contains(clean, "gemini-4-hydrogen"):
		return "gemini-4-hydrogen"
	case strings.Contains(clean, "gemini-3.8-flash-tts"):
		return "gemini-3.8-flash-tts"
	case strings.Contains(clean, "gemini-3.8-flash"):
		return "gemini-3.8-flash"
	case strings.Contains(clean, "gemini-3.5-flash-lite"):
		return "gemini-3.5-flash-lite"
	case strings.Contains(clean, "gemini-embedding-2"):
		return "gemini-embedding-2"
	case strings.Contains(clean, "gemini-nano-banana-2.1"):
		return "gemini-nano-banana-2.1"
	}

	// xAI Grok Dec 2026 models
	switch {
	case strings.Contains(clean, "grok-4.7"):
		return "grok-4.7"
	case strings.Contains(clean, "grok-4.6"):
		return "grok-4.6"
	case strings.Contains(clean, "grok-4.20-non-reasoning"):
		return "grok-4.20-non-reasoning"
	case strings.Contains(clean, "grok-4.20-reasoning"):
		return "grok-4.20-reasoning"
	case strings.Contains(clean, "grok-code-fast"):
		return "grok-code-fast"
	}

	// Mistral Dec 2026 models
	switch {
	case strings.Contains(clean, "mistral-large-4-0"), strings.Contains(clean, "mistral-large-4.0"):
		return "mistral-large-4-0"
	case strings.Contains(clean, "mistral-large-latest"):
		return "mistral-large-latest"
	case strings.Contains(clean, "mistral-medium-3-5"), strings.Contains(clean, "mistral-medium-3.5"):
		return "mistral-medium-3-5"
	case strings.Contains(clean, "mistral-small-2603"):
		return "mistral-small-2603"
	case strings.Contains(clean, "mistral-small-latest"):
		return "mistral-small-latest"
	case strings.Contains(clean, "codestral-latest"):
		return "codestral-latest"
	}

	// Cohere Dec 2026 models (preserve original date identifiers)
	switch {
	case strings.Contains(lower, "command-a-plus-05-2026"):
		return "command-a-plus-05-2026"
	case strings.Contains(lower, "command-a-reasoning-08-2025"):
		return "command-a-reasoning-08-2025"
	case strings.Contains(lower, "command-a-03-2025"):
		return "command-a-03-2025"
	case strings.Contains(clean, "embed-v4.0"):
		return "embed-v4.0"
	case strings.Contains(clean, "rerank-v4.0-pro"):
		return "rerank-v4.0-pro"
	case strings.Contains(clean, "rerank-v4.0-fast"):
		return "rerank-v4.0-fast"
	}

	// Groq Whisper audio models
	switch {
	case strings.Contains(clean, "whisper-large-v3-turbo"):
		return "whisper-large-v3-turbo"
	case strings.Contains(clean, "whisper-large-v3"):
		return "whisper-large-v3"
	}

	if canonical, ok := normalizeExtendedProviderModel(clean); ok {
		return canonical
	}

	return clean
}

// pricingFileEntry decodes either an ogem-native JSON pricing entry (USD per 1M tokens)
// or a LiteLLM model_prices_and_context_window.json entry (USD per single token/unit).
type pricingFileEntry struct {
	// Ogem native fields (USD per 1M tokens)
	InputTokenPrice        *float64      `json:"input_token_price"`
	OutputTokenPrice       *float64      `json:"output_token_price"`
	CachedInputTokenCost   *float64      `json:"cached_input_token_cost"`
	CacheCreationTokenCost *float64      `json:"cache_creation_token_cost"`
	ReasoningTokenCost     *float64      `json:"reasoning_token_cost"`
	ReasoningTokenPrice    *float64      `json:"reasoning_token_price"`
	ContextWindow          *int          `json:"context_window"`
	MaxOutputTokens        *int          `json:"max_output_tokens"`
	RerankCostPer1K        *float64      `json:"rerank_cost_per_1k"`
	ImagePricing           *ImagePricing `json:"image_pricing"`
	AudioPricing           *AudioPricing `json:"audio_pricing"`
	Provider               string        `json:"provider"`

	// LiteLLM model_prices_and_context_window.json subset (USD per token/unit)
	LiteLLMProvider             string   `json:"litellm_provider"`
	Mode                        string   `json:"mode"`
	InputCostPerToken           *float64 `json:"input_cost_per_token"`
	OutputCostPerToken          *float64 `json:"output_cost_per_token"`
	CacheReadInputTokenCost     *float64 `json:"cache_read_input_token_cost"`
	CacheCreationInputTokenCost *float64 `json:"cache_creation_input_token_cost"`
	OutputCostPerReasoningTok   *float64 `json:"output_cost_per_reasoning_token"`
	MaxInputTokens              *int     `json:"max_input_tokens"`
	MaxTokens                   *int     `json:"max_tokens"`
	OutputCostPerImage          *float64 `json:"output_cost_per_image"`
	InputCostPerImage           *float64 `json:"input_cost_per_image"`
	InputCostPerSecond          *float64 `json:"input_cost_per_second"`
	InputCostPerCharacter       *float64 `json:"input_cost_per_character"`
	InputCostPerQuery           *float64 `json:"input_cost_per_query"`
}

func (e pricingFileEntry) toModelPricing(modelName string) (ModelPricing, error) {
	var p ModelPricing

	if e.InputTokenPrice != nil {
		p.InputTokenPrice = *e.InputTokenPrice
	} else if e.InputCostPerToken != nil {
		p.InputTokenPrice = *e.InputCostPerToken * tokensPerMillion
	}

	if e.OutputTokenPrice != nil {
		p.OutputTokenPrice = *e.OutputTokenPrice
	} else if e.OutputCostPerToken != nil {
		p.OutputTokenPrice = *e.OutputCostPerToken * tokensPerMillion
	}

	if e.CachedInputTokenCost != nil {
		p.CachedInputTokenCost = *e.CachedInputTokenCost
	} else if e.CacheReadInputTokenCost != nil {
		p.CachedInputTokenCost = *e.CacheReadInputTokenCost * tokensPerMillion
	}

	if e.CacheCreationTokenCost != nil {
		p.CacheCreationTokenCost = *e.CacheCreationTokenCost
	} else if e.CacheCreationInputTokenCost != nil {
		p.CacheCreationTokenCost = *e.CacheCreationInputTokenCost * tokensPerMillion
	}

	switch {
	case e.ReasoningTokenCost != nil:
		p.ReasoningTokenCost = *e.ReasoningTokenCost
	case e.ReasoningTokenPrice != nil:
		p.ReasoningTokenCost = *e.ReasoningTokenPrice
	case e.OutputCostPerReasoningTok != nil:
		p.ReasoningTokenCost = *e.OutputCostPerReasoningTok * tokensPerMillion
	}

	if e.ContextWindow != nil {
		p.ContextWindow = *e.ContextWindow
	} else if e.MaxInputTokens != nil {
		p.ContextWindow = *e.MaxInputTokens
	} else if e.MaxTokens != nil {
		p.ContextWindow = *e.MaxTokens
	}

	if e.MaxOutputTokens != nil {
		p.MaxOutputTokens = *e.MaxOutputTokens
	}

	if e.RerankCostPer1K != nil {
		p.RerankCostPer1K = *e.RerankCostPer1K
	} else if e.InputCostPerQuery != nil && strings.EqualFold(e.Mode, "rerank") {
		p.RerankCostPer1K = *e.InputCostPerQuery * unitsPerThousand
	}

	if e.ImagePricing != nil {
		img := *e.ImagePricing
		p.ImagePricing = &img
	} else if e.OutputCostPerImage != nil {
		p.ImagePricing = &ImagePricing{StandardPrice: *e.OutputCostPerImage}
	} else if e.InputCostPerImage != nil && strings.Contains(strings.ToLower(e.Mode), "image") {
		p.ImagePricing = &ImagePricing{StandardPrice: *e.InputCostPerImage}
	}

	if e.AudioPricing != nil {
		aud := *e.AudioPricing
		p.AudioPricing = &aud
	} else if e.InputCostPerSecond != nil || e.InputCostPerCharacter != nil {
		aud := &AudioPricing{}
		if e.InputCostPerSecond != nil {
			aud.CostPerMinute = *e.InputCostPerSecond * secondsPerMinute
		}
		if e.InputCostPerCharacter != nil {
			aud.CostPer1KChars = *e.InputCostPerCharacter * unitsPerThousand
		}
		p.AudioPricing = aud
	}

	if err := validateModelPricing(modelName, p); err != nil {
		return ModelPricing{}, err
	}
	return p, nil
}

func isInvalidPrice(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0) || v < 0
}

func validateModelPricing(modelName string, p ModelPricing) error {
	for _, pair := range []struct {
		name string
		val  float64
	}{
		{"input_token_price", p.InputTokenPrice},
		{"output_token_price", p.OutputTokenPrice},
		{"cached_input_token_cost", p.CachedInputTokenCost},
		{"cache_creation_token_cost", p.CacheCreationTokenCost},
		{"reasoning_token_cost", p.ReasoningTokenCost},
		{"reasoning_token_price", p.ReasoningTokenPrice},
		{"rerank_cost_per_1k", p.RerankCostPer1K},
	} {
		if isInvalidPrice(pair.val) {
			return fmt.Errorf("invalid %s for model %q: %v", pair.name, modelName, pair.val)
		}
	}
	if p.ContextWindow < 0 {
		return fmt.Errorf("invalid context_window for model %q: %d", modelName, p.ContextWindow)
	}
	if p.MaxOutputTokens < 0 {
		return fmt.Errorf("invalid max_output_tokens for model %q: %d", modelName, p.MaxOutputTokens)
	}
	if p.ImagePricing != nil {
		if isInvalidPrice(p.ImagePricing.StandardPrice) || isInvalidPrice(p.ImagePricing.HDPrice) {
			return fmt.Errorf("invalid image_pricing for model %q", modelName)
		}
	}
	if p.AudioPricing != nil {
		if isInvalidPrice(p.AudioPricing.CostPerMinute) || isInvalidPrice(p.AudioPricing.CostPer1KChars) {
			return fmt.Errorf("invalid audio_pricing for model %q", modelName)
		}
	}
	return nil
}

type pricingUpdate struct {
	provider string
	model    string
	pricing  ModelPricing
}

// BuildCatalogFromFile builds a fresh immutable PricingCatalog from built-in defaults
// overlaid with overrides from path. Parsing and validation complete before returning,
// and the active global catalog is never mutated.
func BuildCatalogFromFile(path string) (*PricingCatalog, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || cleaned == "." {
		return nil, fmt.Errorf("pricing file path must not be empty")
	}

	// #nosec G304 -- path is an operator-configured pricing catalog file
	f, err := os.Open(cleaned)
	if err != nil {
		return nil, fmt.Errorf("failed to open pricing file %q: %w", cleaned, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxPricingFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read pricing file %q: %w", cleaned, err)
	}
	if int64(len(data)) > maxPricingFileBytes {
		return nil, fmt.Errorf("pricing file %q exceeds maximum allowed size of %d bytes", cleaned, maxPricingFileBytes)
	}

	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(data, &topLevel); err != nil {
		return nil, fmt.Errorf("failed to parse pricing JSON %q: %w", cleaned, err)
	}

	updates, err := parsePricingUpdates(topLevel)
	if err != nil {
		return nil, fmt.Errorf("invalid pricing file %q: %w", cleaned, err)
	}

	cat := newDefaultCatalog()
	for _, u := range updates {
		cat.applyUpdate(u.provider, u.model, u.pricing)
	}
	return cat, nil
}

// LoadPricingFile rebuilds the active pricing catalog atomically from built-in defaults
// plus overrides from path. It supports both ogem's native pricing JSON schema (flat map
// or structured {"models": ..., "providers": ...}) and LiteLLM's model_prices_and_context_window.json format.
// A failed reload never mutates live pricing, and removing an override reverts to built-in pricing.
func LoadPricingFile(path string) error {
	cat, err := BuildCatalogFromFile(path)
	if err != nil {
		return err
	}
	SwapDefaultCatalog(cat)
	return nil
}

func isStructuredOgemPricing(topLevel map[string]json.RawMessage) bool {
	if _, hasProviders := topLevel["providers"]; !hasProviders {
		if _, hasModels := topLevel["models"]; !hasModels {
			return false
		}
	}
	for k := range topLevel {
		switch k {
		case "providers", "models", "version", "updated_at", "metadata":
			continue
		default:
			return false
		}
	}
	return true
}

func parsePricingUpdates(topLevel map[string]json.RawMessage) ([]pricingUpdate, error) {
	var updates []pricingUpdate

	if isStructuredOgemPricing(topLevel) {
		if rawModels, ok := topLevel["models"]; ok {
			var models map[string]pricingFileEntry
			if err := json.Unmarshal(rawModels, &models); err != nil {
				return nil, fmt.Errorf("parse models section: %w", err)
			}
			for modelName, entry := range models {
				p, err := entry.toModelPricing(modelName)
				if err != nil {
					return nil, err
				}
				updates = append(updates, pricingUpdate{
					provider: entry.Provider,
					model:    modelName,
					pricing:  p,
				})
			}
		}
		if rawProviders, ok := topLevel["providers"]; ok {
			var providers map[string]map[string]pricingFileEntry
			if err := json.Unmarshal(rawProviders, &providers); err != nil {
				return nil, fmt.Errorf("parse providers section: %w", err)
			}
			for provName, models := range providers {
				for modelName, entry := range models {
					p, err := entry.toModelPricing(modelName)
					if err != nil {
						return nil, err
					}
					updates = append(updates, pricingUpdate{
						provider: provName,
						model:    modelName,
						pricing:  p,
					})
				}
			}
		}
		return updates, nil
	}

	for key, raw := range topLevel {
		if key == "sample_spec" {
			continue
		}
		var entry pricingFileEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, fmt.Errorf("parse model %q: %w", key, err)
		}
		p, err := entry.toModelPricing(key)
		if err != nil {
			return nil, err
		}

		prov := strings.ToLower(strings.TrimSpace(entry.Provider))
		if prov == "" {
			prov = strings.ToLower(strings.TrimSpace(entry.LiteLLMProvider))
		}

		// Record global entry unless key carries an explicit non-default provider prefix
		// (except azure-* which has its own distinct normalized key space).
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		inferredProv := inferProviderFromModel(lowerKey)
		if prov == "" {
			prov = inferredProv
		}
		isPrefixedNonGlobal := strings.HasPrefix(lowerKey, "vertex_ai/") ||
			strings.HasPrefix(lowerKey, "bedrock/") ||
			strings.HasPrefix(lowerKey, "openrouter/") ||
			isLocalZeroCostProvider(inferredProv)
		if !isPrefixedNonGlobal {
			updates = append(updates, pricingUpdate{
				provider: "",
				model:    key,
				pricing:  p,
			})
		}
		if prov != "" {
			updates = append(updates, pricingUpdate{
				provider: prov,
				model:    key,
				pricing:  p,
			})
			switch {
			case strings.HasPrefix(prov, "bedrock") && prov != "bedrock":
				updates = append(updates, pricingUpdate{provider: "bedrock", model: key, pricing: p})
			case strings.HasPrefix(prov, "vertex_ai"):
				updates = append(updates, pricingUpdate{provider: "vertex", model: key, pricing: p})
			case strings.HasPrefix(prov, "ollama") && prov != "ollama":
				updates = append(updates, pricingUpdate{provider: "ollama", model: key, pricing: p})
			case prov == "together_ai":
				updates = append(updates, pricingUpdate{provider: "together", model: key, pricing: p})
			case prov == "fireworks_ai":
				updates = append(updates, pricingUpdate{provider: "fireworks", model: key, pricing: p})
			}
		}
	}

	return updates, nil
}

func (c *PricingCatalog) applyUpdate(provider, model string, pricing ModelPricing) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	raw := strings.ToLower(strings.TrimSpace(model))
	if raw == "" {
		return
	}
	normalized := normalizeModelName(raw)
	cp := cloneModelPricing(pricing)
	if cp.ReasoningTokenCost == 0 && cp.ReasoningTokenPrice > 0 {
		cp.ReasoningTokenCost = cp.ReasoningTokenPrice
	}

	if prov != "" {
		if c.providers[prov] == nil {
			c.providers[prov] = make(map[string]ModelPricing)
		}
		idx, bit := providerFilterBit(prov)
		c.providerFilter[idx] |= bit
		key := normalized
		if prov == "azure" {
			key = strings.TrimPrefix(normalized, "azure-")
		}
		c.providers[prov][key] = cp
		if raw != key {
			c.providers[prov][raw] = cloneModelPricing(cp)
		}
		return
	}

	c.models[normalized] = cp
	if raw != normalized {
		c.models[raw] = cloneModelPricing(cp)
	}
}

// CostEstimateRequest represents a request for cost estimation.
type CostEstimateRequest struct {
	Provider                   string `json:"provider,omitempty"`
	Model                      string `json:"model"`
	EstimatedInputTokens       int32  `json:"estimated_input_tokens,omitempty"`
	EstimatedCachedInputTokens int32  `json:"estimated_cached_input_tokens,omitempty"`
	EstimatedOutputTokens      int32  `json:"estimated_output_tokens,omitempty"`
	EstimatedReasoningTokens   int32  `json:"estimated_reasoning_tokens,omitempty"`
	ImageCount                 int32  `json:"image_count,omitempty"`
	ImageSize                  string `json:"image_size,omitempty"`
	ImageQuality               string `json:"image_quality,omitempty"`
}

// CostEstimateResponse represents the cost estimation response.
type CostEstimateResponse struct {
	Model         string        `json:"model"`
	Pricing       ModelPricing  `json:"pricing"`
	EstimatedCost float64       `json:"estimated_cost"`
	Breakdown     CostBreakdown `json:"breakdown,omitempty"`
}

// CostBreakdown provides detailed cost breakdown.
type CostBreakdown struct {
	InputCost       float64 `json:"input_cost,omitempty"`
	CachedInputCost float64 `json:"cached_input_cost,omitempty"`
	OutputCost      float64 `json:"output_cost,omitempty"`
	ReasoningCost   float64 `json:"reasoning_cost,omitempty"`
	ImageCost       float64 `json:"image_cost,omitempty"`
}

// EstimateCost estimates the cost for a given request.
func EstimateCost(req CostEstimateRequest) (CostEstimateResponse, error) {
	pricing, err := GetModelPricingForProvider(req.Provider, req.Model)
	if err != nil {
		return CostEstimateResponse{}, err
	}

	response := CostEstimateResponse{
		Model:   req.Model,
		Pricing: pricing,
	}

	var breakdown CostBreakdown
	var totalCost float64

	if req.EstimatedInputTokens > 0 || req.EstimatedCachedInputTokens > 0 || req.EstimatedOutputTokens > 0 || req.EstimatedReasoningTokens > 0 {
		inputTokens := max(0, int(req.EstimatedInputTokens))
		cachedTokens := min(max(0, int(req.EstimatedCachedInputTokens)), inputTokens)
		outputTokens := max(0, int(req.EstimatedOutputTokens))
		reasoningTokens := max(0, int(req.EstimatedReasoningTokens))
		uncachedInput := inputTokens - cachedTokens

		inputCost := float64(uncachedInput) * pricing.InputTokenPrice / tokensPerMillion
		cachedCost := float64(cachedTokens) * effectiveCachedInputRate(pricing) / tokensPerMillion
		outputCost := float64(outputTokens) * pricing.OutputTokenPrice / tokensPerMillion
		reasoningCost := float64(reasoningTokens) * effectiveReasoningRate(pricing) / tokensPerMillion

		breakdown.InputCost = inputCost
		breakdown.CachedInputCost = cachedCost
		breakdown.OutputCost = outputCost
		breakdown.ReasoningCost = reasoningCost
		totalCost += inputCost + cachedCost + outputCost + reasoningCost
	}

	if req.ImageCount > 0 && pricing.ImagePricing != nil {
		imageReq := &openai.ImageGenerationRequest{
			N: &req.ImageCount,
		}
		if req.ImageSize != "" {
			imageReq.Size = &req.ImageSize
		}
		if req.ImageQuality != "" {
			imageReq.Quality = &req.ImageQuality
		}

		imageCost := calculateImageCostFromPricing(pricing, imageReq, int(req.ImageCount))
		breakdown.ImageCost = imageCost
		totalCost += imageCost
	}

	response.EstimatedCost = totalCost
	response.Breakdown = breakdown

	return response, nil
}
