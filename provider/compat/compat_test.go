package compat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func strPtr(s string) *string       { return &s }
func boolPtr(b bool) *bool          { return &b }
func int32Ptr(v int32) *int32       { return &v }
func float32Ptr(v float32) *float32 { return &v }

func TestAllPresets(t *testing.T) {
	all := AllPresets()
	require.Equal(t, 120, PresetCount())
	require.Len(t, all, 120)

	// Verify sorted order and universal invariants across all 120 presets.
	placeholderReplacer := strings.NewReplacer(
		"{account_id}", "acct123",
		"{workspace}", "ws123",
		"{resource}", "my-azure-ai",
		"{tenant_id}", "tenant123",
		"{model}", "llama-4-scout",
	)
	seenNames := make(map[string]struct{}, len(all))
	for i, p := range all {
		if i > 0 {
			assert.Less(t, all[i-1].Name, p.Name, "AllPresets must be sorted by Name")
		}
		assert.NotEmpty(t, p.Name)
		assert.Equal(t, strings.ToLower(strings.TrimSpace(p.Name)), p.Name, "preset name must be canonical lowercase: %q", p.Name)
		_, dup := seenNames[p.Name]
		assert.False(t, dup, "duplicate preset name %q", p.Name)
		seenNames[p.Name] = struct{}{}

		assert.True(t, p.Category.Valid(), "preset %s must have valid Category", p.Name)
		assert.NotEqual(t, "unknown", p.Category.String(), "preset %s category string must not be unknown", p.Name)
		assert.NotEmpty(t, p.DefaultBaseURL, "preset %s default base URL", p.Name)
		assert.NotEmpty(t, p.EnvAPIKey, "preset %s envAPIKey", p.Name)
		assert.NotEmpty(t, p.EnvBaseURL, "preset %s envBaseURL", p.Name)
		assert.NotEmpty(t, p.PingModel, "preset %s pingModel", p.Name)
		assert.NotEqual(t, Capabilities{}, p.Capabilities, "preset %s must declare at least one capability", p.Name)

		if p.Category == CategoryLocal {
			assert.False(t, p.RequiresAPIKey, "local preset %s must not require API key", p.Name)
			assert.True(t, p.ZeroDataRetention, "local preset %s must be ZDR", p.Name)
		} else {
			assert.True(t, p.RequiresAPIKey, "cloud preset %s must require API key", p.Name)
		}

		// Validate URL syntax (and fail-closed behavior for template placeholder URLs).
		if strings.ContainsAny(p.DefaultBaseURL, "{}") {
			_, err := NewPresetEndpoint(p.Name, "us", "", []string{"sk-template-test-1234"})
			require.Error(t, err, "placeholder preset %s must fail closed without baseURLOverride", p.Name)
			expanded := placeholderReplacer.Replace(p.DefaultBaseURL)
			parsed, err := normalizeBaseURL(expanded)
			require.NoError(t, err, "expanded placeholder URL for %s must normalize cleanly", p.Name)
			assert.NotEmpty(t, parsed.Host)
		} else {
			parsed, err := normalizeBaseURL(p.DefaultBaseURL)
			require.NoError(t, err, "preset %s default URL %q must normalize cleanly", p.Name, p.DefaultBaseURL)
			assert.NotEmpty(t, parsed.Host)
		}

		lookedUp, ok := LookupPreset(p.Name)
		require.True(t, ok, "LookupPreset(%q) must succeed", p.Name)
		assert.Equal(t, p, lookedUp)
	}

	// Verify all 19 original presets retain 100% backward-compatible definitions.
	expectedOriginal := map[string]struct {
		cat        Category
		baseURL    string
		envKey     string
		envBaseURL string
		ping       string
		reqKey     bool
		zdr        bool
		caps       Capabilities
	}{
		"deepseek": {
			cat:        CategoryRegional,
			baseURL:    "https://api.deepseek.com/v1",
			envKey:     "DEEPSEEK_API_KEY",
			envBaseURL: "DEEPSEEK_BASE_URL",
			ping:       "deepseek-chat",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, TextCompletions: true},
		},
		"together": {
			cat:        CategoryInference,
			baseURL:    "https://api.together.xyz/v1",
			envKey:     "TOGETHER_API_KEY",
			envBaseURL: "TOGETHER_BASE_URL",
			ping:       "meta-llama/Llama-4-Scout-17B-16E-Instruct",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true, Images: true},
		},
		"fireworks": {
			cat:        CategoryInference,
			baseURL:    "https://api.fireworks.ai/inference/v1",
			envKey:     "FIREWORKS_API_KEY",
			envBaseURL: "FIREWORKS_BASE_URL",
			ping:       "accounts/fireworks/models/deepseek-v3p1",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true},
		},
		"perplexity": {
			cat:        CategoryInference,
			baseURL:    "https://api.perplexity.ai",
			envKey:     "PERPLEXITY_API_KEY",
			envBaseURL: "PERPLEXITY_BASE_URL",
			ping:       "sonar",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true},
		},
		"cerebras": {
			cat:        CategoryInference,
			baseURL:    "https://api.cerebras.ai/v1",
			envKey:     "CEREBRAS_API_KEY",
			envBaseURL: "CEREBRAS_BASE_URL",
			ping:       "llama-4-scout-17b-16e-instruct",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true},
		},
		"sambanova": {
			cat:        CategoryInference,
			baseURL:    "https://api.sambanova.ai/v1",
			envKey:     "SAMBANOVA_API_KEY",
			envBaseURL: "SAMBANOVA_BASE_URL",
			ping:       "Meta-Llama-4-Scout-17B-16E-Instruct",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true},
		},
		"deepinfra": {
			cat:        CategoryInference,
			baseURL:    "https://api.deepinfra.com/v1/openai",
			envKey:     "DEEPINFRA_API_KEY",
			envBaseURL: "DEEPINFRA_BASE_URL",
			ping:       "meta-llama/Llama-4-Scout-17B-16E-Instruct",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
		},
		"nebius": {
			cat:        CategoryInference,
			baseURL:    "https://api.tokenfactory.nebius.com/v1",
			envKey:     "NEBIUS_API_KEY",
			envBaseURL: "NEBIUS_BASE_URL",
			ping:       "Qwen/Qwen3.8-27B",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
		},
		"novita": {
			cat:        CategoryInference,
			baseURL:    "https://api.novita.ai/v3/openai",
			envKey:     "NOVITA_API_KEY",
			envBaseURL: "NOVITA_BASE_URL",
			ping:       "deepseek/deepseek-v3",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, TextCompletions: true},
		},
		"nvidia": {
			cat:        CategoryEnterprise,
			baseURL:    "https://integrate.api.nvidia.com/v1",
			envKey:     "NVIDIA_API_KEY",
			envBaseURL: "NVIDIA_BASE_URL",
			ping:       "meta/llama-4-scout-17b-16e-instruct",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"cloudflare": {
			cat:        CategoryEnterprise,
			baseURL:    "https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1",
			envKey:     "CLOUDFLARE_API_KEY",
			envBaseURL: "CLOUDFLARE_BASE_URL",
			ping:       "@cf/meta/llama-4-scout-17b-16e-instruct",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"dashscope": {
			cat:        CategoryRegional,
			baseURL:    "https://dashscope-intl.aliyuncs.com/compatible-mode/v1",
			envKey:     "DASHSCOPE_API_KEY",
			envBaseURL: "DASHSCOPE_BASE_URL",
			ping:       "qwen3.8-27b",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"moonshot": {
			cat:        CategoryRegional,
			baseURL:    "https://api.moonshot.ai/v1",
			envKey:     "MOONSHOT_API_KEY",
			envBaseURL: "MOONSHOT_BASE_URL",
			ping:       "kimi-k2.5",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true},
		},
		"zhipu": {
			cat:        CategoryRegional,
			baseURL:    "https://open.bigmodel.cn/api/paas/v4",
			envKey:     "ZHIPU_API_KEY",
			envBaseURL: "ZHIPU_BASE_URL",
			ping:       "glm-5",
			reqKey:     true,
			zdr:        false,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"ollama": {
			cat:        CategoryLocal,
			baseURL:    "http://localhost:11434/v1",
			envKey:     "OLLAMA_API_KEY",
			envBaseURL: "OLLAMA_BASE_URL",
			ping:       "qwen3.8:27b",
			reqKey:     false,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"vllm": {
			cat:        CategoryLocal,
			baseURL:    "http://localhost:8000/v1",
			envKey:     "VLLM_API_KEY",
			envBaseURL: "VLLM_BASE_URL",
			ping:       "default",
			reqKey:     false,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true, TextCompletions: true},
		},
		"lmstudio": {
			cat:        CategoryLocal,
			baseURL:    "http://localhost:1234/v1",
			envKey:     "LMSTUDIO_API_KEY",
			envBaseURL: "LMSTUDIO_BASE_URL",
			ping:       "default",
			reqKey:     false,
			zdr:        true,
			caps:       Capabilities{Chat: true, Stream: true, Embeddings: true},
		},
		"voyage": {
			cat:        CategoryInference,
			baseURL:    "https://api.voyageai.com/v1",
			envKey:     "VOYAGE_API_KEY",
			envBaseURL: "VOYAGE_BASE_URL",
			ping:       "voyage-4-lite",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Embeddings: true, Rerank: true},
		},
		"jina": {
			cat:        CategoryInference,
			baseURL:    "https://api.jina.ai/v1",
			envKey:     "JINA_API_KEY",
			envBaseURL: "JINA_BASE_URL",
			ping:       "jina-embeddings-v4",
			reqKey:     true,
			zdr:        true,
			caps:       Capabilities{Embeddings: true, Rerank: true},
		},
	}

	require.Len(t, expectedOriginal, 19)

	for name, exp := range expectedOriginal {
		p, ok := LookupPreset(name)
		require.True(t, ok, "missing original preset %s", name)
		assert.Equal(t, name, p.Name)
		assert.Equal(t, exp.cat, p.Category, "preset %s category", name)
		assert.Equal(t, exp.baseURL, p.DefaultBaseURL, "preset %s baseURL", name)
		assert.Equal(t, exp.envKey, p.EnvAPIKey, "preset %s envKey", name)
		assert.Equal(t, exp.envBaseURL, p.EnvBaseURL, "preset %s envBaseURL", name)
		assert.Equal(t, exp.ping, p.PingModel, "preset %s pingModel", name)
		assert.Equal(t, exp.reqKey, p.RequiresAPIKey, "preset %s requiresAPIKey", name)
		assert.Equal(t, exp.zdr, p.ZeroDataRetention, "preset %s zdr", name)
		assert.Equal(t, exp.caps, p.Capabilities, "preset %s capabilities", name)
	}

	// Spot-check custom env vars, ZDR, and MaxCompletionTokensAsMaxTokens flags across the 101 new presets.
	customEnvChecks := map[string][2]string{
		"github":         {"GITHUB_TOKEN", "GITHUB_MODELS_BASE_URL"},
		"vercel":         {"VERCEL_AI_GATEWAY_API_KEY", "VERCEL_AI_GATEWAY_BASE_URL"},
		"scaleway":       {"SCW_SECRET_KEY", "SCALEWAY_BASE_URL"},
		"heroku":         {"HEROKU_INFERENCE_KEY", "HEROKU_INFERENCE_URL"},
		"bedrock_mantle": {"AWS_BEARER_TOKEN_BEDROCK", "BEDROCK_MANTLE_BASE_URL"},
		"datarobot":      {"DATAROBOT_API_TOKEN", "DATAROBOT_BASE_URL"},
		"friendli":       {"FRIENDLI_TOKEN", "FRIENDLI_BASE_URL"},
		"veniceai":       {"VENICE_AI_API_KEY", "VENICE_AI_BASE_URL"},
		"tensormesh":     {"TENSORMESH_INFERENCE_API_KEY", "TENSORMESH_SERVERLESS_BASE_URL"},
		"scx_ai":         {"SCX_API_KEY", "SCX_BASE_URL"},
		"apertis":        {"APERTIS_API_KEY", "APERTIS_BASE_URL"},
		"replicate":      {"REPLICATE_API_TOKEN", "REPLICATE_BASE_URL"},
		"volcengine":     {"ARK_API_KEY", "ARK_BASE_URL"},
		"vispark":        {"VISPARK_LAB_API_KEY", "VISPARK_LAB_BASE_URL"},
		"docker":         {"DOCKER_MODEL_RUNNER_API_KEY", "DOCKER_MODEL_RUNNER_BASE_URL"},
	}
	for name, envs := range customEnvChecks {
		p, ok := LookupPreset(name)
		require.True(t, ok, "missing preset %s", name)
		assert.Equal(t, envs[0], p.EnvAPIKey, "preset %s EnvAPIKey", name)
		assert.Equal(t, envs[1], p.EnvBaseURL, "preset %s EnvBaseURL", name)
	}

	// Verify corrected preset URLs and specialized flags.
	urlChecks := map[string]string{
		"azure_ai":  "https://{resource}.services.ai.azure.com/models",
		"predibase": "https://serving.app.predibase.com/{tenant_id}/deployments/v2/llms/{model}/v1",
		"arcee":     "https://models.arcee.ai/v1",
		"nebius":    "https://api.tokenfactory.nebius.com/v1",
		"apertis":   "https://api.apertis.ai/v1",
		"lemonade":  "http://localhost:13305/api/v1",
		"llamacpp":  "http://localhost:8080/v1",
		"replicate": "https://openai-proxy.replicate.com/v1",
	}
	for name, wantURL := range urlChecks {
		p, ok := LookupPreset(name)
		require.True(t, ok, "missing preset %s", name)
		assert.Equal(t, wantURL, p.DefaultBaseURL, "preset %s DefaultBaseURL", name)
	}
	_, hasCognition := LookupPreset("cognition")
	assert.False(t, hasCognition, "non-OpenAI-chat cognition preset must be replaced")

	writerPreset, ok := LookupPreset("writer")
	require.True(t, ok)
	assert.Equal(t, "/chat", writerPreset.ChatPath)

	aaiPreset, ok := LookupPreset("assemblyai")
	require.True(t, ok)
	assert.True(t, aaiPreset.NoAuthPrefix)

	voyagePreset, ok := LookupPreset("voyage")
	require.True(t, ok)
	assert.True(t, voyagePreset.RerankTopKField)

	pplxPreset, ok := LookupPreset("perplexity")
	require.True(t, ok)
	assert.True(t, pplxPreset.SupportsWebSearchOptions)

	// Verify withHeader option helper populates DefaultHeaders cleanly.
	withHdrPreset := cloudPreset("hdrtest", CategoryInference, "https://api.example.com/v1", "m", capsChat, withHeader("X-Api-Version", "2026"))
	assert.Equal(t, map[string]string{"X-Api-Version": "2026"}, withHdrPreset.DefaultHeaders)

	maxTokensCompatPresets := []string{
		"crusoe", "perplexity", "ai21", "codestral",
		"chutes", "synthetic", "tensormesh", "publicai", "libertai",
		"darkbloom", "pinstripes", "scx_ai", "resetdata", "empiriolabs", "llamagate",
		"poe", "nanogpt", "apertis", "charity_engine",
		"xiaomi_mimo", "sarvam", "neosantara", "vispark",
	}
	for _, name := range maxTokensCompatPresets {
		p, ok := LookupPreset(name)
		require.True(t, ok, "missing max-tokens-compat preset %s", name)
		assert.True(t, p.MaxCompletionTokensAsMaxTokens, "preset %s must set MaxCompletionTokensAsMaxTokens", name)
	}
	maxTokensCount := 0
	for _, p := range all {
		if p.MaxCompletionTokensAsMaxTokens {
			maxTokensCount++
		}
	}
	assert.Equal(t, len(maxTokensCompatPresets), maxTokensCount)
}

func TestCategoryAndPresetsByCategory(t *testing.T) {
	categories := []struct {
		cat   Category
		label string
		count int
	}{
		{CategoryEnterprise, "enterprise", 20},
		{CategoryInference, "inference", 54},
		{CategoryAggregator, "aggregator", 14},
		{CategoryRegional, "regional", 19},
		{CategoryLocal, "local", 13},
	}

	total := 0
	for _, tc := range categories {
		assert.True(t, tc.cat.Valid())
		assert.Equal(t, tc.label, tc.cat.String())

		encoded, err := json.Marshal(tc.cat)
		require.NoError(t, err)
		assert.Equal(t, `"`+tc.label+`"`, string(encoded))

		presets := PresetsByCategory(tc.cat)
		assert.Len(t, presets, tc.count, "unexpected preset count for category %s", tc.label)
		total += len(presets)
		for i, p := range presets {
			assert.Equal(t, tc.cat, p.Category)
			if i > 0 {
				assert.Less(t, presets[i-1].Name, p.Name)
			}
		}
	}
	assert.Equal(t, PresetCount(), total)

	// Invalid categories fail closed cleanly.
	for _, invalid := range []Category{Category(0), Category(99)} {
		assert.False(t, invalid.Valid())
		assert.Equal(t, "unknown", invalid.String())
		encoded, err := json.Marshal(invalid)
		require.NoError(t, err)
		assert.Equal(t, `"unknown"`, string(encoded))
		assert.Empty(t, PresetsByCategory(invalid))
	}

	// Preset JSON serialization includes canonical category string and omitempty flag.
	crusoe, ok := LookupPreset("crusoe")
	require.True(t, ok)
	rawJSON, err := json.Marshal(crusoe)
	require.NoError(t, err)
	assert.Contains(t, string(rawJSON), `"category":"enterprise"`)
	assert.Contains(t, string(rawJSON), `"max_completion_tokens_as_max_tokens":true`)

	// Duplicate preset registration panics fail-closed.
	assert.Panics(t, func() {
		indexPresets([]Preset{
			{Name: "dup"},
			{Name: "dup"},
		})
	})
}

func TestLookupPresetNormalizationAndImmutability(t *testing.T) {
	p, ok := LookupPreset("  DeepSeek ")
	require.True(t, ok)
	assert.Equal(t, "deepseek", p.Name)

	p.Name = "mutated"
	p.DefaultBaseURL = "https://evil.example.com"
	p.DefaultHeaders = map[string]string{"X-Test": "1"}

	again, ok := LookupPreset("deepseek")
	require.True(t, ok)
	assert.Equal(t, "deepseek", again.Name)
	assert.Equal(t, "https://api.deepseek.com/v1", again.DefaultBaseURL)
	assert.Empty(t, again.DefaultHeaders)

	_, ok = LookupPreset("nonexistent-provider")
	assert.False(t, ok)

	// Verify clonePreset deep-copies DefaultHeaders when populated.
	cloned := clonePreset(Preset{
		Name:           "custom",
		DefaultHeaders: map[string]string{"X-Org": "acme"},
	})
	cloned.DefaultHeaders["X-Org"] = "mutated"
	assert.Equal(t, "mutated", cloned.DefaultHeaders["X-Org"])
}

func countHealthySnapshot(snap []KeyPoolEntryStatus) int {
	n := 0
	for _, entry := range snap {
		if entry.Healthy {
			n++
		}
	}
	return n
}

func TestEndpointKeyDedupMaskedSnapshotAndNilSafety(t *testing.T) {
	var nilEp *Endpoint
	assert.Nil(t, nilEp.CredentialPool())
	assert.Nil(t, nilEp.CredentialSnapshot())
	assert.Empty(t, nilEp.KeyPoolSnapshot())

	// Blank-only keys behave as empty pool (rejected when RequiresAPIKey=true, accepted when false).
	_, err := NewEndpoint(Config{
		ProviderName:   "deepseek",
		BaseURL:        "https://api.deepseek.com/v1",
		APIKeys:        []string{"", "   ", "\t"},
		RequiresAPIKey: true,
	})
	require.Error(t, err)

	localEp, err := NewEndpoint(Config{
		ProviderName:   "ollama",
		BaseURL:        "http://localhost:11434/v1",
		APIKeys:        []string{"", "   ", "\t"},
		RequiresAPIKey: false,
	})
	require.NoError(t, err)
	defer func() { _ = localEp.Shutdown() }()
	assert.Empty(t, localEp.KeyPoolSnapshot())

	// Duplicate and whitespace-padded keys are deduplicated preserving order, and raw keys never leak.
	rawKeys := []string{
		"  sk-proj-secretvalue-1234 ",
		"",
		"mid-key-99",
		"sk-proj-secretvalue-1234",
		"short8ch",
		"   ",
	}
	ep, err := NewEndpoint(Config{
		ProviderName:   "deepseek",
		BaseURL:        "https://api.deepseek.com/v1",
		APIKeys:        rawKeys,
		RequiresAPIKey: true,
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	snap := ep.KeyPoolSnapshot()
	require.Len(t, snap, 3)
	assert.Equal(t, 3, countHealthySnapshot(snap))
	assert.Equal(t, "sk-p...1234", snap[0].MaskedKey)
	assert.Equal(t, "mid-...y-99", snap[1].MaskedKey)
	assert.Equal(t, "****", snap[2].MaskedKey)

	encoded, err := json.Marshal(snap)
	require.NoError(t, err)
	body := string(encoded)
	for _, raw := range []string{"sk-proj-secretvalue-1234", "mid-key-99", "short8ch"} {
		assert.NotContains(t, body, raw, "snapshot must never leak raw credential")
	}
}

func TestEndpointModelScopedRateLimitVsAccountAuthCooldown(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		auth := r.Header.Get("Authorization")
		seen = append(seen, auth+":"+body.Model)

		// Rate-limit key-1 ONLY for model-a; model-b remains healthy on key-1!
		if auth == "Bearer sk-acct-11111111" && body.Model == "model-a" {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"model-a rate limit"}}`))
			return
		}
		// Revoke key-2 on model-c via 401 -> account-wide cooldown across all models.
		if auth == "Bearer sk-acct-22222222" && body.Model == "model-c" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"revoked key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		respPayload, _ := json.Marshal(map[string]any{
			"id":     "ok",
			"object": "chat.completion",
			"model":  body.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok:" + auth},
					"finish_reason": "stop",
				},
			},
		})
		_, _ = w.Write(respPayload)
	}))
	defer srv.Close()

	ep, err := NewEndpoint(Config{
		ProviderName:   "deepseek",
		BaseURL:        srv.URL + "/v1",
		APIKeys:        []string{"sk-acct-11111111", "sk-acct-22222222"},
		RequiresAPIKey: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	msg := "hi"
	// 1. model-a hits 429 on key-1 and fails over cleanly to key-2.
	respA, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "model-a",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "ok:Bearer sk-acct-22222222", *respA.Choices[0].Message.Content.String)

	// 2. model-b on the SAME endpoint STILL uses key-1 because 429 cooldown is model-scoped!
	respB, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "model-b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "ok:Bearer sk-acct-11111111", *respB.Choices[0].Message.Content.String)

	// Verify CredentialSnapshot shows model-a cooldown ONLY on key-0, with account NOT cooled down.
	credSnaps := ep.CredentialSnapshot()
	require.Len(t, credSnaps, 2)
	assert.False(t, credSnaps[0].AccountCooledDown)
	assert.Contains(t, credSnaps[0].ModelCooldowns, "model-a")
	assert.NotContains(t, credSnaps[0].ModelCooldowns, "model-b")

	// 3. Round-robin strategy rotates across healthy credentials cleanly.
	rrEp, err := NewEndpoint(Config{
		ProviderName:       "deepseek",
		BaseURL:            srv.URL + "/v1",
		APIKeys:            []string{"sk-acct-11111111", "sk-acct-22222222"},
		CredentialStrategy: provider.CredentialStrategyRoundRobin,
		RequiresAPIKey:     true,
		HTTPClient:         srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = rrEp.Shutdown() }()

	r1, err := rrEp.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "model-b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	r2, err := rrEp.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "model-b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	assert.NotEqual(t, *r1.Choices[0].Message.Content.String, *r2.Choices[0].Message.Content.String)
}

func TestEndpointConcurrentMultiKeyFailoverRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-race-key-0001" {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"race-ok","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint(Config{
		ProviderName:       "deepseek",
		BaseURL:            srv.URL + "/v1",
		APIKeys:            []string{"sk-race-key-0001", "sk-race-key-0002", "sk-race-key-0003", "sk-race-key-0004"},
		CredentialStrategy: provider.CredentialStrategyRoundRobin,
		RequiresAPIKey:     true,
		HTTPClient:         srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	msg := "hi"
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				resp, reqErr := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
					Model:    "m",
					Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
				})
				if reqErr != nil || resp == nil {
					t.Errorf("unexpected error during concurrent failover: %v", reqErr)
					return
				}
				_ = ep.KeyPoolSnapshot()
				_ = ep.CredentialSnapshot()
			}
		}()
	}
	wg.Wait()
	assert.Len(t, ep.KeyPoolSnapshot(), 4)
}

func TestNewEndpointValidationAndURLNormalization(t *testing.T) {
	_, err := NewEndpoint(Config{BaseURL: "https://example.com/v1"})
	require.Error(t, err)

	_, err = NewEndpoint(Config{ProviderName: "test", BaseURL: ""})
	require.Error(t, err)

	_, err = NewEndpoint(Config{ProviderName: "test", BaseURL: "ftp://example.com/v1"})
	require.Error(t, err)

	_, err = NewEndpoint(Config{ProviderName: "test", BaseURL: "https://"})
	require.Error(t, err)

	_, err = NewEndpoint(Config{ProviderName: "test", BaseURL: "https://api.example.com/v1", RequiresAPIKey: true})
	require.Error(t, err)

	// Cloudflare default URL contains {account_id} placeholder and must fail closed without override.
	_, err = NewPresetEndpoint("cloudflare", "global", "", []string{"cf-token-12345678"})
	require.Error(t, err)

	// Unknown preset fails closed.
	_, err = NewPresetEndpoint("unknown-vendor", "us", "", []string{"k-123456789012"})
	require.Error(t, err)

	// Duplicate /v1/v1 and trailing slashes are normalized cleanly.
	ep, err := NewEndpoint(Config{
		ProviderName:   "deepseek",
		BaseURL:        "https://api.deepseek.com/v1/v1///",
		APIKeys:        []string{"sk-norm-test-1234"},
		RequiresAPIKey: true,
		Headers:        map[string]string{"  X-Custom  ": "val", "": "ignored"},
	})
	require.NoError(t, err)
	assert.Equal(t, "deepseek", ep.Provider())
	assert.Equal(t, "default", ep.Region())
	assert.Equal(t, "https://api.deepseek.com/v1", ep.BaseURL())
	assert.Equal(t, "https://api.deepseek.com/v1/chat/completions", ep.endpointURL("/v1/chat/completions", nil))
	assert.Equal(t, "https://api.deepseek.com/v1/chat/completions", ep.endpointURL("chat/completions", nil))
	require.NoError(t, ep.Shutdown())
}

func TestEndpointChatCompletionAndCustomHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer sk-chat-test-1234", r.Header.Get("Authorization"))
		assert.Equal(t, "ogem-test", r.Header.Get("X-App-Name"))

		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "deepseek-chat", req.Model)
		if req.Stream != nil {
			assert.False(t, *req.Stream, "non-streaming call must not send stream=true")
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-upstream-1",
			"created": 1733673600,
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "Hello from DeepSeek!"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 5, "completion_tokens": 4, "total_tokens": 9}
		}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint(Config{
		ProviderName:   "deepseek",
		Region:         "us-east",
		BaseURL:        srv.URL + "/v1",
		APIKeys:        []string{"sk-chat-test-1234"},
		Headers:        map[string]string{"X-App-Name": "ogem-test"},
		RequiresAPIKey: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Nil request fails closed.
	_, err = ep.GenerateChatCompletion(context.Background(), nil)
	require.Error(t, err)

	prompt := "Say hi"
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:  "deepseek-chat",
		Stream: boolPtr(true),
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &prompt}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "chatcmpl-upstream-1", resp.Id)
	assert.Equal(t, "chat.completion", resp.Object)
	assert.Equal(t, "deepseek-chat", resp.Model)
	require.Len(t, resp.Choices, 1)
	require.NotNil(t, resp.Choices[0].Message.Content.String)
	assert.Equal(t, "Hello from DeepSeek!", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, int32(9), resp.Usage.TotalTokens)
}

func TestEndpointChatCompletionStreamSSE(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		attempt := attempts.Add(1)

		// First key gets rate-limited -> must transparently rotate to key #2 for streaming too!
		if r.Header.Get("Authorization") == "Bearer sk-stream-key-1111" {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit on account 1"}}`))
			return
		}

		assert.Equal(t, int32(2), attempt)
		assert.Equal(t, "Bearer sk-stream-key-2222", r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		events := []string{
			": keep-alive\n\n",
			"data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1733673600,\"model\":\"kimi-k2.5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello \"}}]}\n\n",
			"data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1733673600,\"model\":\"kimi-k2.5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world!\"},\"finish_reason\":\"stop\"}]}\n\n",
			"data: [DONE]\n\n",
		}
		for _, ev := range events {
			_, _ = w.Write([]byte(ev))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	ep, err := NewPresetEndpoint("moonshot", "ap-east", srv.URL+"/v1", []string{
		"sk-stream-key-1111",
		"sk-stream-key-2222",
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Nil request fails closed.
	nilRespCh, nilErrCh := ep.GenerateChatCompletionStream(context.Background(), nil)
	assert.Empty(t, <-nilRespCh)
	assert.Error(t, <-nilErrCh)

	prompt := "stream please"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model: "kimi-k2.5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &prompt}},
		},
	})

	var combined strings.Builder
	chunkCount := 0
	for chunk := range respCh {
		chunkCount++
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
			combined.WriteString(*chunk.Choices[0].Delta.Content)
		}
	}
	for streamErr := range errCh {
		require.NoError(t, streamErr)
	}

	assert.Equal(t, 2, chunkCount)
	assert.Equal(t, "Hello world!", combined.String())

	snap := ep.KeyPoolSnapshot()
	require.Len(t, snap, 2)
	assert.False(t, snap[0].Healthy, "rate-limited key 1 must be in cooldown")
	assert.True(t, snap[1].Healthy, "key 2 must remain healthy")
}

func TestEndpointMultiKeyAutomaticFailover(t *testing.T) {
	t.Run("429 on key 1 transparently rotates to key 2", func(t *testing.T) {
		var seenAuth []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			seenAuth = append(seenAuth, auth)
			if auth == "Bearer sk-key-alpha-1111" {
				w.Header().Set("Retry-After", "45")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"too many requests"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-2","object":"chat.completion","model":"sonar","choices":[{"index":0,"message":{"role":"assistant","content":"served by key 2"},"finish_reason":"stop"}]}`))
		}))
		defer srv.Close()

		before := time.Now()
		ep, err := NewEndpoint(Config{
			ProviderName:   "perplexity",
			BaseURL:        srv.URL,
			APIKeys:        []string{"sk-key-alpha-1111", "sk-key-beta-2222"},
			RequiresAPIKey: true,
			HTTPClient:     srv.Client(),
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		msg := "hi"
		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "sonar",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "served by key 2", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, []string{"Bearer sk-key-alpha-1111", "Bearer sk-key-beta-2222"}, seenAuth)

		snap := ep.KeyPoolSnapshot()
		assert.False(t, snap[0].Healthy)
		assert.Equal(t, int64(1), snap[0].FailureCount)
		assert.True(t, snap[0].CooldownUntil.After(before.Add(40*time.Second)))
		assert.Contains(t, snap[0].ModelCooldowns, "sonar")
		assert.True(t, snap[1].Healthy)
		assert.Equal(t, int64(0), snap[1].FailureCount)
	})

	t.Run("401 and 403 isolate revoked keys and succeed on healthy key", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer sk-revoked-1111":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			case "Bearer sk-forbidden-2222":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"key suspended"}}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ok-3","object":"chat.completion","model":"glm-5","choices":[{"index":0,"message":{"role":"assistant","content":"served by key 3"},"finish_reason":"stop"}]}`))
			}
		}))
		defer srv.Close()

		before := time.Now()
		ep, err := NewEndpoint(Config{
			ProviderName: "zhipu",
			BaseURL:      srv.URL,
			APIKeys: []string{
				"sk-revoked-1111",
				"sk-forbidden-2222",
				"sk-healthy-3333",
			},
			RequiresAPIKey: true,
			HTTPClient:     srv.Client(),
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		msg := "hi"
		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "glm-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "served by key 3", *resp.Choices[0].Message.Content.String)

		snap := ep.KeyPoolSnapshot()
		assert.False(t, snap[0].Healthy)
		assert.True(t, snap[0].CooldownUntil.After(before.Add(9*time.Minute)))
		assert.False(t, snap[1].Healthy)
		assert.True(t, snap[1].CooldownUntil.After(before.Add(9*time.Minute)))
		assert.True(t, snap[2].Healthy)
	})

	t.Run("400 bad request does not failover or penalize key", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid temperature"}}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint(Config{
			ProviderName:   "cerebras",
			BaseURL:        srv.URL,
			APIKeys:        []string{"sk-badreq-1111", "sk-badreq-2222"},
			RequiresAPIKey: true,
			HTTPClient:     srv.Client(),
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		msg := "hi"
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "llama-4-scout-17b-16e-instruct",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "400")
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, 2, countHealthySnapshot(ep.KeyPoolSnapshot()))
	})

	t.Run("all keys rate-limited caps attempts at 3 and surfaces quota error", func(t *testing.T) {
		var calls atomic.Int32
		retryDate := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", retryDate)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"quota exhausted"}}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint(Config{
			ProviderName: "together",
			BaseURL:      srv.URL,
			APIKeys: []string{
				"sk-cap-11111111",
				"sk-cap-22222222",
				"sk-cap-33333333",
				"sk-cap-44444444",
			},
			RequiresAPIKey: true,
			HTTPClient:     srv.Client(),
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		msg := "hi"
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "test",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")
		assert.Equal(t, int32(3), calls.Load())
		assert.Equal(t, 1, countHealthySnapshot(ep.KeyPoolSnapshot()), "4th key remains untouched after 3-attempt cap")
	})
}

func TestEndpointEmbeddingsRerankAndLegacyCompletions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			var req openai.EmbeddingRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "voyage-4-lite", req.Model)
			assert.Equal(t, []string{"hello world"}, req.Input)
			_, _ = w.Write([]byte(`{"object":"list","model":"voyage-4-lite","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`))
		case "/v1/rerank":
			var req openai.RerankRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "what is ogem?", req.Query)
			require.Len(t, req.Documents, 2)
			if req.Model == "rerank-voyage" {
				// Voyage-style response using "data" and string documents.
				_, _ = w.Write([]byte(`{"object":"list","model":"rerank-voyage","data":[{"index":1,"relevance_score":0.95,"document":"ogem is a Go AI gateway"},{"index":0,"relevance_score":0.12,"document":"unrelated"}]}`))
				return
			}
			// Together/Jina-style response using "results" and object documents.
			_, _ = w.Write([]byte(`{"id":"rr-1","model":"jina-reranker-v2","results":[{"index":1,"relevance_score":0.98,"document":{"text":"ogem is a Go AI gateway"}}]}`))
		case "/v1/completions":
			var req openai.LegacyCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "deepseek-chat", req.Model)
			_, _ = w.Write([]byte(`{"id":"cmpl-legacy-1","created":1733673600,"choices":[{"text":"42","index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewPresetEndpoint("together", "us-west", srv.URL+"/v1", []string{"sk-multi-surface-1234"})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Embeddings
	_, err = ep.GenerateEmbedding(context.Background(), nil)
	require.Error(t, err)
	embResp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "voyage-4-lite",
		Input: []string{"hello world"},
	})
	require.NoError(t, err)
	require.Len(t, embResp.Data, 1)
	assert.Equal(t, []float32{0.1, 0.2, 0.3}, embResp.Data[0].Embedding)

	// Rerank (results format)
	_, err = ep.Rerank(context.Background(), nil)
	require.Error(t, err)
	rrResp, err := ep.Rerank(context.Background(), &openai.RerankRequest{
		Model: "jina-reranker-v2",
		Query: "what is ogem?",
		Documents: []openai.RerankDocument{
			{Text: "unrelated"},
			{Text: "ogem is a Go AI gateway"},
		},
		TopN:            int32Ptr(1),
		ReturnDocuments: boolPtr(true),
	})
	require.NoError(t, err)
	require.Len(t, rrResp.Results, 1)
	assert.Equal(t, int32(1), rrResp.Results[0].Index)
	assert.InDelta(t, 0.98, rrResp.Results[0].RelevanceScore, 1e-6)
	require.NotNil(t, rrResp.Results[0].Document)
	assert.Equal(t, "ogem is a Go AI gateway", rrResp.Results[0].Document.Text)

	// Rerank (Voyage "data" format)
	voyageResp, err := ep.Rerank(context.Background(), &openai.RerankRequest{
		Model: "rerank-voyage",
		Query: "what is ogem?",
		Documents: []openai.RerankDocument{
			{Text: "unrelated"},
			{Text: "ogem is a Go AI gateway"},
		},
	})
	require.NoError(t, err)
	require.Len(t, voyageResp.Results, 2)
	assert.Equal(t, int32(1), voyageResp.Results[0].Index)
	require.NotNil(t, voyageResp.Results[0].Document)
	assert.Equal(t, "ogem is a Go AI gateway", voyageResp.Results[0].Document.Text)

	// Legacy text completions
	_, err = ep.GenerateCompletion(context.Background(), nil)
	require.Error(t, err)
	compResp, err := ep.GenerateCompletion(context.Background(), &openai.LegacyCompletionRequest{
		Model:  "deepseek-chat",
		Prompt: "Answer:",
		Stream: boolPtr(true),
	})
	require.NoError(t, err)
	assert.Equal(t, "text_completion", compResp.Object)
	assert.Equal(t, "deepseek-chat", compResp.Model)
	require.Len(t, compResp.Choices, 1)
	assert.Equal(t, "42", compResp.Choices[0].Text)
}

func readTestMultipart(t *testing.T, r *http.Request) (map[string]string, string, []byte) {
	t.Helper()
	mr, err := r.MultipartReader()
	require.NoError(t, err)

	fields := make(map[string]string)
	var (
		fileName  string
		fileBytes []byte
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		data, readErr := io.ReadAll(io.LimitReader(part, 1<<20))
		require.NoError(t, readErr)
		_ = part.Close()

		if part.FormName() == "file" {
			fileName = part.FileName()
			fileBytes = data
		} else {
			fields[part.FormName()] = string(data)
		}
	}
	return fields, fileName, fileBytes
}

func TestEndpointImagesAudioSpeechModerationAndFineTuning(t *testing.T) {
	rawAudio := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00audio-bytes-payload")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1733673600,"data":[{"url":"https://cdn.example.com/img.png"}]}`))
		case "/v1/audio/transcriptions":
			fields, fileName, gotBytes := readTestMultipart(t, r)
			assert.Equal(t, "whisper-v3", fields["model"])
			assert.Equal(t, "en", fields["language"])
			assert.Equal(t, "tech terms", fields["prompt"])
			assert.Equal(t, "0.2", fields["temperature"])
			assert.Equal(t, rawAudio, gotBytes)
			assert.Equal(t, "clip.wav", fileName)

			if fields["response_format"] == "text" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("plain transcript"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"hello transcribed world"}`))
		case "/v1/audio/translations":
			fields, _, gotBytes := readTestMultipart(t, r)
			assert.Equal(t, "whisper-v3", fields["model"])
			assert.Equal(t, rawAudio, gotBytes)

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"translated to english"}`))
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-mp3-binary"))
		case "/v1/moderations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"modr-1","model":"omni-moderation","results":[{"flagged":false}]}`))
		case "/v1/fine_tuning/jobs":
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"id":"ftjob-123","object":"fine_tuning.job","model":"llama-4","status":"queued"}`))
				return
			}
			assert.Equal(t, "ftjob-100", r.URL.Query().Get("after"))
			assert.Equal(t, "5", r.URL.Query().Get("limit"))
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"ftjob-123","status":"running"}],"has_more":false}`))
		case "/v1/fine_tuning/jobs/ftjob-123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ftjob-123","status":"succeeded"}`))
		case "/v1/fine_tuning/jobs/ftjob-123/cancel":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ftjob-123","status":"cancelled"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewPresetEndpoint("fireworks", "us-central", srv.URL+"/v1", []string{"fw-key-test-9999"})
	require.NoError(t, err)
	// BaseURL override changed origin away from api.fireworks.ai, so ZDR must be cleared (fail-closed).
	assert.False(t, ep.ZeroDataRetention())
	assert.True(t, ep.Capabilities().Audio)
	defer func() { _ = ep.Shutdown() }()

	// Image generation
	_, err = ep.GenerateImage(context.Background(), nil)
	require.Error(t, err)
	imgResp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
		Prompt: "a serene mountain lake",
	})
	require.NoError(t, err)
	require.Len(t, imgResp.Data, 1)
	assert.Equal(t, "https://cdn.example.com/img.png", *imgResp.Data[0].URL)

	// Audio transcription (JSON & plain text + fail-closed validation)
	_, err = ep.TranscribeAudio(context.Background(), nil)
	require.Error(t, err)
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-v3"})
	require.Error(t, err, "empty audio bytes must fail closed")

	transResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:       "whisper-v3",
		AudioData:   rawAudio,
		Filename:    "/tmp/clip.wav",
		ContentType: "audio/wav",
		Language:    strPtr("en"),
		Prompt:      strPtr("tech terms"),
		Temperature: float32Ptr(0.2),
	})
	require.NoError(t, err)
	assert.Equal(t, "hello transcribed world", transResp.Text)

	textResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:          "whisper-v3",
		AudioData:      rawAudio,
		Filename:       "clip.wav",
		Language:       strPtr("en"),
		Prompt:         strPtr("tech terms"),
		ResponseFormat: strPtr("text"),
		Temperature:    float32Ptr(0.2),
	})
	require.NoError(t, err)
	assert.Equal(t, "plain transcript", textResp.Text)

	// Audio translation
	_, err = ep.TranslateAudio(context.Background(), nil)
	require.Error(t, err)
	trlResp, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:     "whisper-v3",
		AudioData: rawAudio,
		Filename:  "clip.wav",
	})
	require.NoError(t, err)
	assert.Equal(t, "translated to english", trlResp.Text)

	// Speech TTS
	_, err = ep.GenerateSpeech(context.Background(), nil)
	require.Error(t, err)
	ttsResp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "tts-1",
		Input: "hello",
		Voice: "alloy",
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("ID3-mp3-binary"), ttsResp.Data)

	// Moderation
	_, err = ep.ModerateContent(context.Background(), nil)
	require.Error(t, err)
	modResp, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{
		Input: []string{"hello"},
	})
	require.NoError(t, err)
	require.Len(t, modResp.Results, 1)
	assert.False(t, modResp.Results[0].Flagged)

	// Fine-tuning CRUD + path traversal fail-closed check
	_, err = ep.CreateFineTuningJob(context.Background(), nil)
	require.Error(t, err)
	created, err := ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{
		Model:        "llama-4",
		TrainingFile: "file-abc",
	})
	require.NoError(t, err)
	assert.Equal(t, "ftjob-123", created.ID)

	_, err = ep.GetFineTuningJob(context.Background(), "../escape")
	require.Error(t, err)
	gotJob, err := ep.GetFineTuningJob(context.Background(), "ftjob-123")
	require.NoError(t, err)
	assert.Equal(t, "succeeded", gotJob.Status)

	listResp, err := ep.ListFineTuningJobs(context.Background(), strPtr("ftjob-100"), int32Ptr(5))
	require.NoError(t, err)
	require.Len(t, listResp.Data, 1)

	_, err = ep.CancelFineTuningJob(context.Background(), "../escape")
	require.Error(t, err)
	cancelled, err := ep.CancelFineTuningJob(context.Background(), "ftjob-123")
	require.NoError(t, err)
	assert.Equal(t, "cancelled", cancelled.Status)
}

func TestEndpointPingModesAndKeylessOllama(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []struct {
			method string
			path   string
			auth   string
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, struct {
			method string
			path   string
			auth   string
		}{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen3.8:27b"}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"ping-1","object":"chat.completion","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	// 1. Keyless local Ollama: pings via GET /models with NO Authorization header and serves chat without a key.
	ollama, err := NewPresetEndpoint("ollama", "local", srv.URL+"/v1", nil)
	require.NoError(t, err)
	// BaseURL override points to ephemeral 127.0.0.1 test server (different origin from localhost:11434), so ZDR is cleared.
	assert.False(t, ollama.ZeroDataRetention())
	assert.Empty(t, ollama.KeyPoolSnapshot())

	latency, err := ollama.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, latency, time.Duration(0))

	prompt := "hello local model"
	chatResp, err := ollama.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "qwen3.8:27b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "pong", *chatResp.Choices[0].Message.Content.String)

	// 2. Embed/rerank-only Voyage: pings via GET /models WITH Authorization header.
	voyage, err := NewPresetEndpoint("voyage", "us", srv.URL+"/v1", []string{"pa-voyage-key-1234"})
	require.NoError(t, err)
	_, err = voyage.Ping(context.Background())
	require.NoError(t, err)

	// 3. Chat-capable DeepSeek: pings via POST /chat/completions WITH Authorization header.
	deepseek, err := NewPresetEndpoint("deepseek", "global", srv.URL+"/v1", []string{"sk-deepseek-key-5678"})
	require.NoError(t, err)
	_, err = deepseek.Ping(context.Background())
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 4)

	assert.Equal(t, http.MethodGet, requests[0].method)
	assert.Equal(t, "/v1/models", requests[0].path)
	assert.Empty(t, requests[0].auth, "keyless Ollama must not send Authorization header")

	assert.Equal(t, http.MethodPost, requests[1].method)
	assert.Equal(t, "/v1/chat/completions", requests[1].path)
	assert.Empty(t, requests[1].auth, "keyless Ollama chat must not send Authorization header")

	assert.Equal(t, http.MethodGet, requests[2].method)
	assert.Equal(t, "/v1/models", requests[2].path)
	assert.Equal(t, "Bearer pa-voyage-key-1234", requests[2].auth)

	assert.Equal(t, http.MethodPost, requests[3].method)
	assert.Equal(t, "/v1/chat/completions", requests[3].path)
	assert.Equal(t, "Bearer sk-deepseek-key-5678", requests[3].auth)
}

func TestParseRetryAfterEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, time.Duration(0), parseRetryAfter("", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter("0", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter("-5", now))
	assert.Equal(t, 12*time.Second, parseRetryAfter("12", now))
	assert.Equal(t, maxParsedRetryAfter, parseRetryAfter("999999", now))
	assert.Equal(t, time.Duration(0), parseRetryAfter("garbage", now))

	future := now.Add(90 * time.Second).UTC().Format(http.TimeFormat)
	assert.Equal(t, 90*time.Second, parseRetryAfter(future, now))

	past := now.Add(-10 * time.Second).UTC().Format(http.TimeFormat)
	assert.Equal(t, time.Duration(0), parseRetryAfter(past, now))

	farFuture := now.Add(2 * time.Hour).UTC().Format(http.TimeFormat)
	assert.Equal(t, maxParsedRetryAfter, parseRetryAfter(farFuture, now))
}

func TestEndpointErrorPathsAndEdgeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"backend unavailable"}}`))
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") == "Bearer sk-single-429-1234" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
				return
			}
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer sk-bad-") {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`not-valid-json`))
		case "/v1/fine_tuning/jobs/ftjob-badjson":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{invalid`))
		case "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{invalid`))
		case "/v1/audio/translations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{invalid`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
		}
	}))
	defer srv.Close()

	ep, err := NewEndpoint(Config{
		ProviderName:     "custom",
		Region:           "eu",
		BaseURL:          srv.URL + "/v1?api-version=2026",
		APIKeys:          []string{"sk-edge-key-1234"},
		RequiresAPIKey:   true,
		HTTPClient:       srv.Client(),
		StreamHTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Query parameter preserved when constructing endpoint URLs.
	assert.Contains(t, ep.endpointURL("/fine_tuning/jobs", nil), "api-version=2026")
	assert.Contains(t, ep.endpointURL("/fine_tuning/jobs", map[string][]string{"limit": {"10"}}), "limit=10")

	// Cancelled context fails immediately before hitting network.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	msg := "hello"
	_, err = ep.GenerateChatCompletion(cancelledCtx, &openai.ChatCompletionRequest{
		Model:    "m",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.ErrorIs(t, err, context.Canceled)

	// Invalid JSON decode error paths.
	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "m",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.Error(t, err)

	_, err = ep.GetFineTuningJob(context.Background(), "ftjob-badjson")
	require.Error(t, err)

	// Ping returning 500 surfaces error.
	_, err = ep.Ping(context.Background())
	require.Error(t, err)

	// Audio missing model & invalid JSON response.
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("abc")})
	require.Error(t, err)
	_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: []byte("abc")})
	require.Error(t, err)

	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "whisper",
		AudioData: []byte("wavdata"),
	})
	require.Error(t, err)

	_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:     "whisper",
		AudioData: []byte("wavdata"),
	})
	require.Error(t, err)

	// Plain-text SRT/VTT audio format decoding.
	text, err := decodeAudioTextResponse([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nHi"), "application/octet-stream", strPtr("vtt"))
	require.NoError(t, err)
	assert.Contains(t, text, "WEBVTT")

	// Single-key pool still updates cooldown state on 429.
	singleEp, err := NewEndpoint(Config{
		ProviderName:   "single",
		BaseURL:        srv.URL + "/v1",
		APIKeys:        []string{"sk-single-429-1234"},
		RequiresAPIKey: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)
	_, err = singleEp.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "m",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quota")
	assert.False(t, singleEp.KeyPoolSnapshot()[0].Healthy)

	// Multi-key 401 across all keys surfaces auth error cleanly.
	authEp, err := NewEndpoint(Config{
		ProviderName:   "authfail",
		BaseURL:        srv.URL + "/v1",
		APIKeys:        []string{"sk-bad-11111111", "sk-bad-22222222"},
		RequiresAPIKey: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)
	_, err = authEp.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "emb",
		Input: []string{"x"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Equal(t, 0, countHealthySnapshot(authEp.KeyPoolSnapshot()))

	// Streaming upstream error propagates onto errCh.
	respCh, errCh := authEp.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "m",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	assert.Nil(t, <-respCh)
	assert.Error(t, <-errCh)
}

func TestNewPresetEndpointZDROriginClearing(t *testing.T) {
	t.Run("default base URL preserves preset ZDR", func(t *testing.T) {
		fw, err := NewPresetEndpoint("fireworks", "us", "", []string{"fw-key-12345678"})
		require.NoError(t, err)
		defer func() { _ = fw.Shutdown() }()
		assert.True(t, fw.ZeroDataRetention())

		ol, err := NewPresetEndpoint("ollama", "local", "", nil)
		require.NoError(t, err)
		defer func() { _ = ol.Shutdown() }()
		assert.True(t, ol.ZeroDataRetention())
	})

	t.Run("same-origin override preserves preset ZDR", func(t *testing.T) {
		fw, err := NewPresetEndpoint("fireworks", "us", "https://API.FIREWORKS.AI:443/custom/v1", []string{"fw-key-12345678"})
		require.NoError(t, err)
		defer func() { _ = fw.Shutdown() }()
		assert.True(t, fw.ZeroDataRetention())

		ol, err := NewPresetEndpoint("ollama", "local", "http://LOCALHOST:11434/v1", nil)
		require.NoError(t, err)
		defer func() { _ = ol.Shutdown() }()
		assert.True(t, ol.ZeroDataRetention())
	})

	t.Run("origin-changing override clears preset ZDR", func(t *testing.T) {
		cases := []struct {
			name     string
			override string
		}{
			{name: "different host", override: "https://proxy.thirdparty.example/inference/v1"},
			{name: "scheme downgrade", override: "http://api.fireworks.ai/inference/v1"},
			{name: "different port", override: "https://api.fireworks.ai:8443/inference/v1"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ep, err := NewPresetEndpoint("fireworks", "us", tc.override, []string{"fw-key-12345678"})
				require.NoError(t, err)
				defer func() { _ = ep.Shutdown() }()
				assert.False(t, ep.ZeroDataRetention(), "origin change must clear preset ZDR")
			})
		}
	})

	t.Run("explicit Config.ZeroDataRetention allows custom origin attestation", func(t *testing.T) {
		ep, err := NewEndpoint(Config{
			ProviderName:      "fireworks",
			Region:            "vpc",
			BaseURL:           "https://zdr-gateway.internal.example/v1",
			APIKeys:           []string{"fw-key-12345678"},
			RequiresAPIKey:    true,
			ZeroDataRetention: true,
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()
		assert.True(t, ep.ZeroDataRetention())
	})
}

func TestEndpointExhaustedKeyPoolReturnsTyped429RetryAfter(t *testing.T) {
	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok-other-model","object":"chat.completion","model":"llama-4-scout","choices":[{"index":0,"message":{"role":"assistant","content":"other model ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	pool, err := provider.NewCredentialPool([]provider.CredentialConfig{
		{ID: "cool-0", APIKey: "sk-cool-11111111"},
		{ID: "cool-1", APIKey: "sk-cool-22222222"},
	}, provider.CredentialStrategyFillFirst)
	require.NoError(t, err)
	defer pool.CloseIdleConnections()

	pool.RecordModelCooldown("cool-0", "llama-4", 45*time.Second, "rate_limited")
	pool.RecordModelCooldown("cool-1", "llama-4", 12*time.Second, "rate_limited")

	ep, err := NewEndpoint(Config{
		ProviderName:     "fireworks",
		BaseURL:          srv.URL + "/v1",
		CredentialPool:   pool,
		RequiresAPIKey:   true,
		HTTPClient:       srv.Client(),
		StreamHTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	msg := "hello"
	req := &openai.ChatCompletionRequest{
		Model:    "llama-4",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	}

	_, err = ep.GenerateChatCompletion(context.Background(), req)
	require.Error(t, err)
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.Equal(t, "key_pool_exhausted", statusErr.Code)
	assert.Greater(t, statusErr.RetryAfter, 10*time.Second)
	assert.LessOrEqual(t, statusErr.RetryAfter, 12*time.Second)
	assert.True(t, statusErr.IsRateLimit())

	retryAfter, isRL := provider.IsRateLimitError(err)
	assert.True(t, isRL)
	assert.Greater(t, retryAfter, 10*time.Second)
	assert.LessOrEqual(t, retryAfter, 12*time.Second)

	// Streaming call also fails fast with typed 429 without touching upstream.
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
	for range respCh {
		t.Fatal("unexpected stream chunk when key pool is cooling down")
	}
	streamErr := <-errCh
	require.ErrorAs(t, streamErr, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.Greater(t, statusErr.RetryAfter, 10*time.Second)
	assert.LessOrEqual(t, statusErr.RetryAfter, 12*time.Second)

	assert.Zero(t, upstreamCalls.Load(), "endpoint must never call upstream with credentials known to be in cooldown")

	// A different model on the same pool succeeds immediately thanks to model-scoped cooldowns.
	otherResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "llama-4-scout",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "other model ok", *otherResp.Choices[0].Message.Content.String)
	assert.Equal(t, int32(1), upstreamCalls.Load())
}

func TestMaxCompletionTokensAsMaxTokensWireTranslation(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(body, &raw))
		mu.Lock()
		payloads = append(payloads, raw)
		mu.Unlock()

		if streamFlag, ok := raw["stream"].(bool); ok && streamFlag {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1733673600,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	// Preset with MaxCompletionTokensAsMaxTokens enabled propagates cleanly through NewPresetEndpoint.
	compatEp, err := NewPresetEndpoint("crusoe", "us", srv.URL+"/v1", []string{"sk-crusoe-test-1234"})
	require.NoError(t, err)
	defer func() { _ = compatEp.Shutdown() }()
	assert.True(t, compatEp.MaxCompletionTokensAsMaxTokens())
	assert.False(t, compatEp.ZeroDataRetention(), "origin override must still clear ZDR")

	// Regular preset leaves MaxCompletionTokensAsMaxTokens disabled.
	regularEp, err := NewPresetEndpoint("deepseek", "us", srv.URL+"/v1", []string{"sk-deepseek-test-1234"})
	require.NoError(t, err)
	defer func() { _ = regularEp.Shutdown() }()
	assert.False(t, regularEp.MaxCompletionTokensAsMaxTokens())

	prompt := "hello"

	// 1. Sync chat request translates max_completion_tokens -> max_tokens without mutating caller's request.
	syncReq := &openai.ChatCompletionRequest{
		Model:               "meta-llama/Llama-4-Scout-17B-16E-Instruct",
		Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		MaxCompletionTokens: int32Ptr(256),
	}
	_, err = compatEp.GenerateChatCompletion(context.Background(), syncReq)
	require.NoError(t, err)
	require.NotNil(t, syncReq.MaxCompletionTokens, "caller request MaxCompletionTokens must not be mutated")
	assert.Equal(t, int32(256), *syncReq.MaxCompletionTokens)
	assert.Nil(t, syncReq.MaxTokens, "caller request MaxTokens must remain nil")

	// 2. Streaming chat request also translates max_completion_tokens -> max_tokens without mutating caller's request.
	streamReq := &openai.ChatCompletionRequest{
		Model:               "meta-llama/Llama-4-Scout-17B-16E-Instruct",
		Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		MaxCompletionTokens: int32Ptr(128),
	}
	respCh, errCh := compatEp.GenerateChatCompletionStream(context.Background(), streamReq)
	chunks := 0
	for range respCh {
		chunks++
	}
	for sErr := range errCh {
		require.NoError(t, sErr)
	}
	assert.Equal(t, 1, chunks)
	require.NotNil(t, streamReq.MaxCompletionTokens, "caller streaming request MaxCompletionTokens must not be mutated")
	assert.Equal(t, int32(128), *streamReq.MaxCompletionTokens)
	assert.Nil(t, streamReq.MaxTokens, "caller streaming request MaxTokens must remain nil")

	// 3. Explicit MaxTokens is NOT overwritten when both MaxTokens and MaxCompletionTokens are provided.
	bothReq := &openai.ChatCompletionRequest{
		Model:               "meta-llama/Llama-4-Scout-17B-16E-Instruct",
		Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		MaxTokens:           int32Ptr(64),
		MaxCompletionTokens: int32Ptr(512),
	}
	_, err = compatEp.GenerateChatCompletion(context.Background(), bothReq)
	require.NoError(t, err)

	// 4. Regular endpoint preserves max_completion_tokens unchanged.
	regularReq := &openai.ChatCompletionRequest{
		Model:               "deepseek-chat",
		Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		MaxCompletionTokens: int32Ptr(300),
	}
	_, err = regularEp.GenerateChatCompletion(context.Background(), regularReq)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, payloads, 4)

	// Payload 0: sync translated
	assert.Equal(t, float64(256), payloads[0]["max_tokens"])
	_, hasMCT := payloads[0]["max_completion_tokens"]
	assert.False(t, hasMCT, "sync wire payload must omit max_completion_tokens after translation")

	// Payload 1: stream translated
	assert.Equal(t, true, payloads[1]["stream"])
	assert.Equal(t, float64(128), payloads[1]["max_tokens"])
	_, hasMCT = payloads[1]["max_completion_tokens"]
	assert.False(t, hasMCT, "streaming wire payload must omit max_completion_tokens after translation")

	// Payload 2: both set -> MaxTokens preserved
	assert.Equal(t, float64(64), payloads[2]["max_tokens"])
	assert.Equal(t, float64(512), payloads[2]["max_completion_tokens"])

	// Payload 3: regular endpoint -> max_completion_tokens untouched
	_, hasMT := payloads[3]["max_tokens"]
	assert.False(t, hasMT)
	assert.Equal(t, float64(300), payloads[3]["max_completion_tokens"])
}

func TestWriterChatPathAssemblyAIAuthVoyageRerankTopKAndPingFixes(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []struct {
			method string
			path   string
			auth   string
			xKey   string
			body   map[string]any
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyMap map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &bodyMap)
			}
		}
		mu.Lock()
		requests = append(requests, struct {
			method string
			path   string
			auth   string
			xKey   string
			body   map[string]any
		}{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			xKey:   r.Header.Get("X-Api-Key"),
			body:   bodyMap,
		})
		mu.Unlock()

		switch r.URL.Path {
		case "/v1/chat":
			if streamFlag, ok := bodyMap["stream"].(bool); ok && streamFlag {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"id\":\"wr-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"palmyra-x5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi writer\"},\"finish_reason\":\"stop\"}]}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"wr-1","object":"chat.completion","model":"palmyra-x5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c-1","object":"chat.completion","model":"sonar","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		case "/v1/rerank":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","model":"rerank-2.5","data":[{"index":0,"relevance_score":0.9}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Writer uses custom /chat path for sync chat, streaming chat, and Ping.
	writerEP, err := NewPresetEndpoint("writer", "us", srv.URL+"/v1", []string{"wr-key-1234"})
	require.NoError(t, err)
	defer func() { _ = writerEP.Shutdown() }()

	prompt := "hello writer"
	_, err = writerEP.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "palmyra-x5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	require.NoError(t, err)

	respCh, errCh := writerEP.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "palmyra-x5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	for range respCh {
	}
	require.NoError(t, <-errCh)

	_, err = writerEP.Ping(context.Background())
	require.NoError(t, err)

	// 2. AssemblyAI sends raw Authorization header (no "Bearer ") AND pings via GET /models because PingModel=="default".
	aaiEP, err := NewPresetEndpoint("assemblyai", "us", srv.URL+"/v1", []string{"aai-raw-token-9999"})
	require.NoError(t, err)
	defer func() { _ = aaiEP.Shutdown() }()

	_, err = aaiEP.Ping(context.Background())
	require.NoError(t, err)

	// 3. Voyage sends "top_k" instead of "top_n" on /rerank.
	voyageEP, err := NewPresetEndpoint("voyage", "us", srv.URL+"/v1", []string{"pa-voyage-1234"})
	require.NoError(t, err)
	defer func() { _ = voyageEP.Shutdown() }()

	_, err = voyageEP.Rerank(context.Background(), &openai.RerankRequest{
		Model:     "rerank-2.5",
		Query:     "go gateway",
		Documents: []openai.RerankDocument{{Text: "ogem"}},
		TopN:      int32Ptr(3),
	})
	require.NoError(t, err)

	// 4. Perplexity (MaxCompletionTokensAsMaxTokens) chat Ping converts max_completion_tokens -> max_tokens.
	pplxEP, err := NewPresetEndpoint("perplexity", "us", srv.URL+"/v1", []string{"pplx-key-1234"})
	require.NoError(t, err)
	defer func() { _ = pplxEP.Shutdown() }()

	_, err = pplxEP.Ping(context.Background())
	require.NoError(t, err)

	// 5. Custom AuthHeader + AuthPrefix propagates cleanly.
	customAuthEP, err := NewEndpoint(Config{
		ProviderName:   "custom-auth",
		BaseURL:        srv.URL + "/v1",
		APIKeys:        []string{"tok-42"},
		AuthHeader:     "X-Api-Key",
		AuthPrefix:     "Token ",
		RequiresAPIKey: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = customAuthEP.Shutdown() }()

	_, err = customAuthEP.Ping(context.Background())
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 7)

	// Writer sync, stream, and chat ping all hit /v1/chat; chat ping uses max_completion_tokens=1.
	assert.Equal(t, "/v1/chat", requests[0].path)
	assert.Equal(t, "/v1/chat", requests[1].path)
	assert.Equal(t, "/v1/chat", requests[2].path)
	assert.Equal(t, float64(1), requests[2].body["max_completion_tokens"])
	_, hasLegacyMT := requests[2].body["max_tokens"]
	assert.False(t, hasLegacyMT)

	// AssemblyAI ping hits GET /v1/models with raw key (no "Bearer ").
	assert.Equal(t, http.MethodGet, requests[3].method)
	assert.Equal(t, "/v1/models", requests[3].path)
	assert.Equal(t, "aai-raw-token-9999", requests[3].auth)

	// Voyage rerank sends top_k and omits top_n.
	assert.Equal(t, "/v1/rerank", requests[4].path)
	assert.Equal(t, float64(3), requests[4].body["top_k"])
	_, hasTopN := requests[4].body["top_n"]
	assert.False(t, hasTopN)

	// Perplexity ping uses max_tokens=1 (translated from max_completion_tokens).
	assert.Equal(t, "/v1/chat/completions", requests[5].path)
	assert.Equal(t, float64(1), requests[5].body["max_tokens"])
	_, hasMCT := requests[5].body["max_completion_tokens"]
	assert.False(t, hasMCT)

	// Custom auth header + prefix.
	assert.Equal(t, "Token tok-42", requests[6].xKey)
	assert.Empty(t, requests[6].auth)
}

func TestPlaceholderPresetZDRAndExtensionStripping(t *testing.T) {
	t.Run("databricks, snowflake, and predibase preserve ZDR on valid HTTPS tenant URLs and fail closed otherwise", func(t *testing.T) {
		validCases := []struct {
			preset string
			url    string
		}{
			{"databricks", "https://dbc-1234-5678.cloud.databricks.com/serving-endpoints"},
			{"snowflake", "https://org-acct.us-east-1.snowflakecomputing.com/api/v2/cortex/v1"},
			{"predibase", "https://serving.app.predibase.com/tenant-1/deployments/v2/llms/llama-4/v1"},
		}
		for _, tc := range validCases {
			ep, err := NewPresetEndpoint(tc.preset, "us", tc.url, []string{"token-12345678"})
			require.NoError(t, err, "preset=%s", tc.preset)
			assert.True(t, ep.ZeroDataRetention(), "preset %s with %s must preserve ZDR", tc.preset, tc.url)
			require.NoError(t, ep.Shutdown())
		}

		invalidCases := []struct {
			name   string
			preset string
			url    string
		}{
			{"databricks wrong domain", "databricks", "https://evil.example.com/serving-endpoints"},
			{"databricks http downgrade", "databricks", "http://myws.cloud.databricks.com/serving-endpoints"},
			{"databricks non-443 port", "databricks", "https://myws.cloud.databricks.com:8443/serving-endpoints"},
			{"databricks missing prefix", "databricks", "https://cloud.databricks.com/serving-endpoints"},
			{"databricks spoofed suffix", "databricks", "https://evilcloud.databricks.com/serving-endpoints"},
			{"databricks userinfo", "databricks", "https://user:pass@myws.cloud.databricks.com/serving-endpoints"},
			{"snowflake wrong domain", "snowflake", "https://snowflakecomputing.com.evil.io/api/v2/cortex/v1"},
			{"snowflake ip literal", "snowflake", "https://127.0.0.1/api/v2/cortex/v1"},
			{"predibase wrong host", "predibase", "https://proxy.evil.com/t1/deployments/v2/llms/m1/v1"},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				ep, err := NewPresetEndpoint(tc.preset, "us", tc.url, []string{"token-12345678"})
				require.NoError(t, err)
				assert.False(t, ep.ZeroDataRetention(), "case %s must clear ZDR fail-closed", tc.name)
				require.NoError(t, ep.Shutdown())
			})
		}

		// Unit-test helper edge cases directly.
		assert.False(t, matchesPresetZDROrigin("http://{ws}.example.com/v1", "https://a.example.com/v1"))
		assert.False(t, matchesPresetZDROrigin("https://{ws}.com/v1", "https://a.com/v1"))
		assert.False(t, matchesPresetZDROrigin("://bad", "https://a.example.com/v1"))
		assert.False(t, matchesPresetZDROrigin("https://api.example.com/v1", "://bad"))
		assert.False(t, matchesPresetZDROrigin("https://{ws}:8443.example.com/v1", "https://a.example.com/v1"))
		assert.False(t, isValidHostPrefix(""))
		assert.False(t, isValidHostPrefix(".lead"))
		assert.False(t, isValidHostPrefix("a..b"))
		assert.False(t, isValidHostPrefix("bad_char"))
	})

	t.Run("prepareChatRequest strips non-OpenAI extensions without mutating caller request", func(t *testing.T) {
		var (
			mu       sync.Mutex
			payloads []map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var m map[string]any
			require.NoError(t, json.Unmarshal(raw, &m))
			mu.Lock()
			payloads = append(payloads, m)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
		}))
		defer srv.Close()

		strictEP, err := NewPresetEndpoint("deepseek", "us", srv.URL+"/v1", []string{"sk-strict-1234"})
		require.NoError(t, err)
		defer func() { _ = strictEP.Shutdown() }()

		pplxEP, err := NewPresetEndpoint("perplexity", "us", srv.URL+"/v1", []string{"sk-pplx-1234"})
		require.NoError(t, err)
		defer func() { _ = pplxEP.Shutdown() }()

		text := "hello"
		size := "medium"
		req := &openai.ChatCompletionRequest{
			Model: "deepseek-chat",
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{
								Type:             "text",
								Text:             &text,
								CacheControl:     &openai.CacheControl{Type: "ephemeral"},
								ThoughtSignature: "sig-abc",
							},
						},
					},
				},
			},
			Thinking:         &openai.ThinkingConfig{Type: "enabled", BudgetTokens: int32Ptr(1024)},
			CacheControl:     &openai.CacheControl{Type: "ephemeral"},
			WebSearchOptions: &openai.WebSearchOptions{SearchContextSize: &size},
			Models:           []string{"fallback-model"},
			Transforms:       []string{"middle-out"},
		}

		_, err = strictEP.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)

		// Caller's original request and parts remain untouched.
		require.NotNil(t, req.Thinking)
		require.NotNil(t, req.CacheControl)
		require.NotNil(t, req.WebSearchOptions)
		require.NotNil(t, req.Messages[0].Content.Parts[0].CacheControl)
		assert.Equal(t, "sig-abc", req.Messages[0].Content.Parts[0].ThoughtSignature)

		_, err = pplxEP.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, payloads, 2)

		// Strict compat endpoint strips Thinking, CacheControl, WebSearchOptions, Models, Transforms, and part extensions.
		for _, forbidden := range []string{"thinking", "cache_control", "web_search_options", "models", "transforms"} {
			_, exists := payloads[0][forbidden]
			assert.False(t, exists, "strict compat payload must strip %q", forbidden)
		}
		msgs0 := payloads[0]["messages"].([]any)
		content0 := msgs0[0].(map[string]any)["content"].([]any)
		part0 := content0[0].(map[string]any)
		_, hasPartCC := part0["cache_control"]
		_, hasPartSig := part0["thought_signature"]
		assert.False(t, hasPartCC)
		assert.False(t, hasPartSig)

		// Perplexity preserves web_search_options while still stripping Thinking & CacheControl.
		_, pplxHasWSO := payloads[1]["web_search_options"]
		assert.True(t, pplxHasWSO, "perplexity must preserve web_search_options")
		_, pplxHasThinking := payloads[1]["thinking"]
		_, pplxHasCC := payloads[1]["cache_control"]
		assert.False(t, pplxHasThinking)
		assert.False(t, pplxHasCC)
	})
}

func TestNewEndpointWithCredentialsAndSetHTTPClients(t *testing.T) {
	var (
		mu       sync.Mutex
		hits     []string
		failOnce = true
	)

	srvPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shouldFail := failOnce
		failOnce = false
		hits = append(hits, "primary:"+r.Header.Get("Authorization")+":"+r.Header.Get("X-Tenant"))
		mu.Unlock()
		if shouldFail {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"primary rate limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-p","object":"chat.completion","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"from-primary"},"finish_reason":"stop"}]}`))
	}))
	defer srvPrimary.Close()

	srvSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		hits = append(hits, "secondary:"+r.Header.Get("Authorization")+":"+r.Header.Get("X-Tenant")+":"+body["model"].(string))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-s","object":"chat.completion","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"from-secondary"},"finish_reason":"stop"}]}`))
	}))
	defer srvSecondary.Close()

	preset, ok := LookupPreset("deepseek")
	require.True(t, ok)

	// Empty preset name rejected.
	_, err := NewEndpointWithCredentials(Preset{}, "us", []provider.CredentialConfig{
		{ID: "c1", APIKey: "sk-1"},
	}, provider.CredentialStrategyFillFirst)
	require.Error(t, err)

	// #nosec G101 -- synthetic test API key fixtures
	poolEP, err := NewEndpointWithCredentials(preset, "us-east", []provider.CredentialConfig{
		{
			ID:       "acct-1",
			APIKey:   "sk-acct-1-11112222",
			BaseURL:  srvPrimary.URL + "/v1",
			Priority: 1,
			Prefix:   "ds/",
			Headers:  map[string]string{"X-Tenant": "t1"},
		},
		{
			ID:       "acct-2",
			APIKey:   "sk-acct-2-33334444",
			BaseURL:  srvSecondary.URL + "/v1",
			Priority: 2,
			Prefix:   "ds/",
			Headers:  map[string]string{"X-Tenant": "t2"},
		},
	}, provider.CredentialStrategyFillFirst)
	require.NoError(t, err)
	defer func() { assert.NoError(t, poolEP.Shutdown()) }()

	assert.Equal(t, "deepseek", poolEP.Provider())
	assert.Equal(t, "us-east", poolEP.Region())

	prompt := "hello"
	req := &openai.ChatCompletionRequest{
		Model:    "ds/deepseek-chat",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	}
	resp, err := poolEP.GenerateChatCompletion(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "cmpl-s", resp.Id)
	assert.Equal(t, "from-secondary", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, "ds/deepseek-chat", req.Model, "caller request must not be mutated")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hits, 2)
	assert.Equal(t, "primary:Bearer sk-acct-1-11112222:t1", hits[0])
	assert.Equal(t, "secondary:Bearer sk-acct-2-33334444:t2:deepseek-chat", hits[1])

	// SetHTTPClients nil-safety check on compat.Endpoint.
	var nilEP *Endpoint
	nilEP.SetHTTPClients(provider.NewHTTPClient(), provider.NewStreamHTTPClient())

	ep, err := NewPresetEndpoint("deepseek", "us", srvPrimary.URL+"/v1", []string{"sk-12345678"})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()
	origClient := ep.httpClient
	origStream := ep.streamClient
	ep.SetHTTPClients(nil, nil)
	assert.Same(t, origClient, ep.httpClient)
	assert.Same(t, origStream, ep.streamClient)
	customClient := provider.NewHTTPClient()
	ep.SetHTTPClients(customClient, nil)
	assert.Same(t, customClient, ep.httpClient)
	assert.Same(t, origStream, ep.streamClient)
}
