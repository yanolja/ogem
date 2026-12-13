package config

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
)

func mapLookup(env map[string]string) func(string) string {
	return func(key string) string {
		return env[key]
	}
}

func findDetected(list []DetectedProvider, name string) (DetectedProvider, bool) {
	for _, d := range list {
		if d.Name == name {
			return d, true
		}
	}
	return DetectedProvider{}, false
}

func TestDiscoverConfigZeroKeysFailClosed(t *testing.T) {
	cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
		LookupEnv:   mapLookup(map[string]string{}),
		DetectLocal: false,
	})

	require.NotNil(t, cfg)
	assert.Empty(t, detected)
	assert.Empty(t, cfg.Providers)
	assert.Nil(t, cfg.FallbackModels)
	assert.Nil(t, cfg.AutoRouter)
	assert.False(t, cfg.AllowUnauthenticated, "auth must remain strictly fail-closed by default")
	assert.Equal(t, 8080, cfg.Port)
	assert.Equal(t, "", cfg.OgemApiKey)
	assert.Equal(t, "1m", cfg.RetryInterval)
	assert.Equal(t, "1h", cfg.PingInterval)
	assert.Equal(t, "30s", cfg.ShutdownTimeout)
	assert.Equal(t, "120s", cfg.RequestTimeout)
	assert.True(t, cfg.EnableMetrics)
	require.NotNil(t, cfg.HedgeConfig)
	assert.False(t, cfg.HedgeConfig.Enabled)
}

func TestDiscoverConfigCoreEnvOverridesAndAuthFailClosed(t *testing.T) {
	t.Run("applies standard core env overrides and explicit ALLOW_UNAUTHENTICATED=true", func(t *testing.T) {
		cfg, _ := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"PORT":                          "9091",
				"OPEN_GEMINI_API_KEY":           "ogem-secret-1",
				"MASTER_API_KEY":                "master-secret-1",
				"ALLOW_UNAUTHENTICATED":         "true",
				"ENABLE_VIRTUAL_KEYS":           "true",
				"VALKEY_ENDPOINT":               "valkey:6379",
				"KEY_STORE_PATH":                "/var/lib/ogem/keys.json",
				"PRICING_FILE":                  "/etc/ogem/pricing.json",
				"FILE_STORAGE_DIR":              "/var/lib/ogem/files",
				"RETRY_INTERVAL":                "2m",
				"PING_INTERVAL":                 "30m",
				"SHUTDOWN_TIMEOUT":              "45s",
				"REQUEST_TIMEOUT":               "90s",
				"IMAGE_TIMEOUT":                 "15s",
				"IMAGE_CACHE_TTL":               "2h",
				"ENABLE_METRICS":                "false",
				"PROMETHEUS_INCLUDE_USER_LABEL": "true",
				"ENABLE_PII_MASKING":            "true",
				"ENABLE_STREAM_PII_REDACTION":   "true",
				"ENABLE_RATE_LIMITING":          "true",
				"RATE_LIMIT_RPM":                "500",
				"RATE_LIMIT_TPM":                "2500000",
				"ENABLE_CACHE":                  "true",
				"CACHE_TTL":                     "10m",
				"ENABLE_OTEL_TRACING":           "true",
				"OTEL_EXPORTER_OTLP_ENDPOINT":   "http://otel:4318",
				"OTEL_SERVICE_NAME":             "ogem-prod",
				"OTEL_INSECURE":                 "true",
				"ENABLE_REALTIME":               "true",
				"REALTIME_UPSTREAM_URL":         "wss://api.openai.com/v1/realtime",
				"REALTIME_ALLOWED_ORIGINS":      "https://a.example.com, https://b.example.com",
				"ENABLE_TENANCY_API":            "true",
				"ENABLE_CACHE_API":              "true",
				"CORS_ALLOWED_ORIGINS":          "https://app.example.com",
			}),
		})

		assert.Equal(t, 9091, cfg.Port)
		assert.Equal(t, "ogem-secret-1", cfg.OgemApiKey)
		assert.Equal(t, "master-secret-1", cfg.MasterApiKey)
		assert.True(t, cfg.AllowUnauthenticated)
		assert.True(t, cfg.EnableVirtualKeys)
		assert.Equal(t, "valkey:6379", cfg.ValkeyEndpoint)
		assert.Equal(t, "/var/lib/ogem/keys.json", cfg.KeyStorePath)
		assert.Equal(t, "/etc/ogem/pricing.json", cfg.PricingFile)
		assert.Equal(t, "/var/lib/ogem/files", cfg.FileStorageDir)
		assert.Equal(t, "2m", cfg.RetryInterval)
		assert.Equal(t, "30m", cfg.PingInterval)
		assert.Equal(t, "45s", cfg.ShutdownTimeout)
		assert.Equal(t, "90s", cfg.RequestTimeout)
		assert.Equal(t, "15s", cfg.ImageTimeout)
		assert.Equal(t, "2h", cfg.ImageCacheTTL)
		assert.False(t, cfg.EnableMetrics)
		assert.True(t, cfg.PrometheusIncludeUserLabel)
		assert.True(t, cfg.EnablePIIMasking)
		assert.True(t, cfg.EnableStreamPIIRedaction)
		assert.True(t, cfg.EnableRateLimiting)
		assert.Equal(t, 500, cfg.RateLimitRPM)
		assert.Equal(t, 2500000, cfg.RateLimitTPM)
		assert.True(t, cfg.EnableCache)
		assert.Equal(t, "10m", cfg.CacheTTL)
		assert.True(t, cfg.EnableOTelTracing)
		assert.Equal(t, "http://otel:4318", cfg.OTelEndpoint)
		assert.Equal(t, "ogem-prod", cfg.OTelServiceName)
		assert.True(t, cfg.OTelInsecure)
		assert.True(t, cfg.EnableRealtime)
		assert.Equal(t, "wss://api.openai.com/v1/realtime", cfg.RealtimeUpstreamURL)
		assert.Equal(t, []string{"https://a.example.com", "https://b.example.com"}, cfg.RealtimeAllowedOrigins)
		assert.True(t, cfg.EnableTenancyAPI)
		assert.True(t, cfg.EnableCacheAPI)
		assert.Equal(t, []string{"https://app.example.com"}, cfg.AllowedOrigins)
	})

	t.Run("invalid bool and port values keep fail-closed defaults", func(t *testing.T) {
		cfg, _ := DiscoverConfig(nil, AutoDiscoverOptions{ //nolint:staticcheck // intentionally testing nil ctx handling
			LookupEnv: mapLookup(map[string]string{
				"ALLOW_UNAUTHENTICATED": "not-a-bool",
				"PORT":                  "999999",
				"RATE_LIMIT_RPM":        "-5",
			}),
		})
		assert.False(t, cfg.AllowUnauthenticated)
		assert.Equal(t, 8080, cfg.Port)
		assert.Equal(t, 0, cfg.RateLimitRPM)
	})
}

func TestDiscoverConfigMultiProviderAndMultiAccountKeys(t *testing.T) {
	openAIKey1 := "test-openai-val-1"
	openAIKey2 := "test-openai-val-2"
	openAIKey3 := "test-openai-val-3"
	claudeKey := "test-claude-val-1"
	studioKey := "test-studio-val-1"
	deepSeekKey1 := "test-ds-val-1"
	deepSeekKey2 := "test-ds-val-2"

	cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
		LookupEnv: mapLookup(map[string]string{
			"OPENAI_API_KEYS":      openAIKey1 + " , " + openAIKey2 + ", " + openAIKey3,
			"CLAUDE_API_KEY":       claudeKey,
			"GENAI_STUDIO_API_KEY": studioKey,
			"DEEPSEEK_API_KEYS":    deepSeekKey1 + "," + deepSeekKey2,
			"PERPLEXITY_API_KEY":   "test-pplx-val-1",
			"VOYAGE_API_KEY":       "test-voyage-val-1",
			"ELEVENLABS_API_KEY":   "test-el-val-1",
			"OPENAI_API_KEY":       "ignored-when-plural-set",
			"DEEPSEEK_BASE_URL":    "https://custom.deepseek.example/v1",
		}),
	})

	require.Len(t, detected, 7)

	// Multi-account OpenAI detection.
	oa, ok := findDetected(detected, "openai")
	require.True(t, ok)
	assert.Equal(t, "native", oa.Type)
	assert.Equal(t, "openai", oa.Region)
	assert.Equal(t, 3, oa.AccountCount)
	assert.Equal(t, "OPENAI_API_KEYS", oa.EnvVar)
	assert.Contains(t, oa.Models, "gpt-6.2-astra")
	assert.Contains(t, oa.Models, "gpt-6.2-sol")
	assert.Contains(t, oa.Models, "gpt-6-luna")
	assert.Contains(t, oa.Models, "text-embedding-3-large")
	assert.Contains(t, oa.Models, "gpt-image-1.5")
	assert.Equal(t, openAIKey1, cfg.OpenAiApiKey)
	assert.Equal(t, []string{openAIKey1, openAIKey2, openAIKey3}, cfg.ProviderAPIKeys["openai"])

	// Claude detection.
	cl, ok := findDetected(detected, "claude")
	require.True(t, ok)
	assert.Equal(t, "native", cl.Type)
	assert.Equal(t, "claude", cl.Region)
	assert.Equal(t, 1, cl.AccountCount)
	assert.Equal(t, "CLAUDE_API_KEY", cl.EnvVar)
	assert.Contains(t, cl.Models, "claude-opus-5-5")
	assert.Contains(t, cl.Models, "claude-sonnet-5-5")
	assert.Contains(t, cl.Models, "claude-haiku-5-5")

	// Studio detection.
	st, ok := findDetected(detected, "studio")
	require.True(t, ok)
	assert.Equal(t, "native", st.Type)
	assert.Equal(t, "studio", st.Region)
	assert.Contains(t, st.Models, "gemini-4-carbon")
	assert.Contains(t, st.Models, "gemini-3.8-flash")
	assert.Contains(t, st.Models, "gemini-nano-banana-2.1")

	// Multi-account compat preset detection.
	ds, ok := findDetected(detected, "deepseek")
	require.True(t, ok)
	assert.Equal(t, "preset", ds.Type)
	assert.Equal(t, "deepseek", ds.Region)
	assert.Equal(t, 2, ds.AccountCount)
	assert.Equal(t, "DEEPSEEK_API_KEYS", ds.EnvVar)
	assert.Equal(t, []string{"deepseek-chat", "deepseek-reasoner"}, ds.Models)
	assert.Equal(t, []string{deepSeekKey1, deepSeekKey2}, cfg.ProviderAPIKeys["deepseek"])
	assert.Equal(t, "https://custom.deepseek.example/v1", cfg.ProviderBaseURLs["deepseek"])

	// Verify DetectedProvider JSON NEVER leaks raw secrets.
	detectedJSON, err := json.Marshal(detected)
	require.NoError(t, err)
	for _, val := range []string{openAIKey1, openAIKey2, openAIKey3, claudeKey, studioKey, deepSeekKey1, deepSeekKey2} {
		assert.NotContains(t, string(detectedJSON), val, "DetectedProvider must never contain raw API secrets")
	}

	// Verify Config.Redacted() masks all populated keys.
	redacted := cfg.Redacted()
	assert.Equal(t, "[REDACTED]", redacted.OpenAiApiKey)
	assert.Equal(t, "[REDACTED]", redacted.ClaudeApiKey)
	assert.Equal(t, "[REDACTED]", redacted.GenaiStudioApiKey)
	assert.Equal(t, []string{"[REDACTED]", "[REDACTED]", "[REDACTED]"}, redacted.ProviderAPIKeys["openai"])
	assert.Equal(t, []string{"[REDACTED]", "[REDACTED]"}, redacted.ProviderAPIKeys["deepseek"])

	// Smart cross-provider FallbackModels synthesized across chat providers,
	// excluding non-chat models (embeddings, image, audio, voyage, elevenlabs).
	require.NotNil(t, cfg.FallbackModels)
	assert.Equal(t, []string{"claude-opus-5-5", "gemini-4-carbon", "deepseek-reasoner"}, cfg.FallbackModels["gpt-6.2-astra"])
	assert.Equal(t, []string{"claude-sonnet-5-5", "gemini-3.8-flash", "deepseek-chat"}, cfg.FallbackModels["gpt-6.2-sol"])
	assert.Equal(t, []string{"claude-haiku-5-5", "gemini-3.5-flash-lite", "sonar"}, cfg.FallbackModels["gpt-6-luna"])
	assert.Equal(t, []string{"gpt-6.2-astra", "gemini-4-carbon", "deepseek-reasoner"}, cfg.FallbackModels["claude-opus-5-5"])
	assert.NotContains(t, cfg.FallbackModels, "text-embedding-3-large")
	assert.NotContains(t, cfg.FallbackModels, "voyage-4")
	assert.NotContains(t, cfg.FallbackModels, "eleven_multilingual_v2")

	// AutoRouter tiers populated with canonical Dec 2026 ordering.
	require.NotNil(t, cfg.AutoRouter)
	assert.Equal(t, "gpt-6-luna", cfg.AutoRouter.FastModels[0])
	assert.Equal(t, "gpt-6.2-sol", cfg.AutoRouter.BalancedModels[0])
	assert.Equal(t, "gpt-6.2-astra", cfg.AutoRouter.FrontierModels[0])
}

func TestDiscoverConfigAll17NativeProvidersAndFailClosedRequirements(t *testing.T) {
	t.Run("incomplete composite credentials fail closed", func(t *testing.T) {
		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"AZURE_OPENAI_API_KEY": "az-only-no-endpoint",
				"AWS_REGION":           "us-east-1", // missing AWS_ACCESS_KEY_ID and AWS_PROFILE
				"WATSONX_API_KEY":      "wx-only-no-project",
			}),
		})
		assert.Empty(t, detected)
		assert.Empty(t, cfg.Providers)
	})

	t.Run("all 17 native providers discovered cleanly with unified vertex", func(t *testing.T) {
		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"OPENAI_API_KEY":           "k-oa",
				"CLAUDE_API_KEY":           "k-cl",
				"GENAI_STUDIO_API_KEY":     "k-st",
				"GOOGLE_CLOUD_PROJECT":     "proj-gcp",
				"GOOGLE_CLOUD_REGION":      "europe-west4",
				"VCLAUDE_REGION":           "us-east5",
				"MODEL_GARDEN_PROJECT":     "proj-mg",
				"MODEL_GARDEN_REGION":      "us-central1",
				"AZURE_OPENAI_API_KEYS":    "k-az-1,k-az-2",
				"AZURE_OPENAI_ENDPOINT":    "https://my.openai.azure.com",
				"AZURE_OPENAI_API_VERSION": "2025-04-01-preview",
				"AZURE_OPENAI_DEPLOYMENTS": "gpt-6.2-sol=dep-sol,custom-gpt=dep-custom,invalid-entry",
				"AWS_REGION":               "us-west-2",
				"AWS_PROFILE":              "prod-bedrock",
				"COHERE_API_KEYS":          "k-co-1,k-co-2",
				"GROQ_API_KEYS":            "k-gr-1,k-gr-2",
				"MISTRAL_API_KEYS":         "k-mi-1,k-mi-2",
				"XAI_API_KEYS":             "k-xai-1,k-xai-2",
				"OPENROUTER_API_KEYS":      "k-or-1,k-or-2",
				"HUGGINGFACE_API_KEYS":     "k-hf-1,k-hf-2",
				"HUGGINGFACE_BASE_URL":     "https://router.huggingface.co/v1",
				"ELEVENLABS_API_KEYS":      "k-el-1,k-el-2",
				"DEEPGRAM_API_KEYS":        "k-dg-1,k-dg-2",
				"BFL_API_KEYS":             "k-bfl-1,k-bfl-2",
				"WATSONX_API_KEYS":         "k-wx-1,k-wx-2",
				"WATSONX_PROJECT_ID":       "wx-proj-1",
				"WATSONX_REGION":           "eu-de",
			}),
		})

		expectedNative := []string{
			"openai", "claude", "studio", "vertex", "modelgarden",
			"azure", "bedrock", "cohere", "groq", "mistral", "xai",
			"openrouter", "huggingface", "elevenlabs", "deepgram", "bfl", "watsonx",
		}
		require.Len(t, detected, len(expectedNative))
		assert.NotContains(t, cfg.Providers, "vclaude")
		for _, name := range expectedNative {
			d, ok := findDetected(detected, name)
			require.True(t, ok, "missing native provider %s", name)
			assert.Equal(t, "native", d.Type)
			assert.NotEmpty(t, d.Models)
			assert.Contains(t, cfg.Providers, name)
		}

		// Verify region/field details on composite native providers.
		az, _ := findDetected(detected, "azure")
		assert.Equal(t, 2, az.AccountCount)
		assert.Contains(t, az.Models, "custom-gpt")
		assert.Equal(t, "dep-custom", cfg.AzureDeployments["custom-gpt"])

		br, _ := findDetected(detected, "bedrock")
		assert.Equal(t, "us-west-2", br.Region)
		assert.Equal(t, "AWS_REGION+AWS_PROFILE", br.EnvVar)

		vx, _ := findDetected(detected, "vertex")
		assert.Equal(t, "europe-west4", vx.Region)
		assert.Contains(t, vx.Models, "gemini-4-carbon")
		assert.Contains(t, vx.Models, "claude-sonnet-5-5")
		require.Contains(t, cfg.Providers["vertex"].Regions, "europe-west4")
		require.Contains(t, cfg.Providers["vertex"].Regions, "us-east5")

		wx, _ := findDetected(detected, "watsonx")
		assert.Equal(t, "eu-de", wx.Region)
		assert.Equal(t, 2, wx.AccountCount)

		// Verify every configured provider yields at least one region in ProvidersStatus.ForEach
		// (16 single-region providers + 2 regions on unified vertex = 18).
		visited := 0
		cfg.Providers.ForEach(func(_ string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
			assert.NotEmpty(t, models)
			visited++
			return false
		})
		assert.Equal(t, len(expectedNative)+1, visited)
	})

	t.Run("unified vertex defaults to global and honors explicit regional overrides", func(t *testing.T) {
		// Default: single region global carries both Gemini and Claude models.
		cfgDefault, detDefault := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"GOOGLE_CLOUD_PROJECT": "proj-default",
			}),
		})
		require.Len(t, detDefault, 1)
		assert.Equal(t, "vertex", detDefault[0].Name)
		assert.Equal(t, "global", detDefault[0].Region)
		assert.Contains(t, detDefault[0].Models, "gemini-3.8-flash")
		assert.Contains(t, detDefault[0].Models, "claude-sonnet-5-5")
		assert.NotContains(t, cfgDefault.Providers, "vclaude")
		require.Len(t, cfgDefault.Providers["vertex"].Regions, 1)
		require.Contains(t, cfgDefault.Providers["vertex"].Regions, "global")
		assert.Len(t, cfgDefault.Providers["vertex"].Regions["global"].Models, len(nativeGeminiModels)+len(nativeClaudeModels))

		// Explicit GOOGLE_CLOUD_REGION moves both Gemini and Claude to that region when VERTEX_CLAUDE_REGION is unset.
		cfgRegional, detRegional := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"GOOGLE_CLOUD_PROJECT": "proj-regional",
				"GOOGLE_CLOUD_REGION":  "us-central1",
			}),
		})
		require.Len(t, detRegional, 1)
		assert.Equal(t, "us-central1", detRegional[0].Region)
		require.Len(t, cfgRegional.Providers["vertex"].Regions, 1)
		require.Contains(t, cfgRegional.Providers["vertex"].Regions, "us-central1")
		assert.Len(t, cfgRegional.Providers["vertex"].Regions["us-central1"].Models, len(nativeGeminiModels)+len(nativeClaudeModels))

		// Distinct VERTEX_CLAUDE_REGION splits Claude while Gemini stays on global by default.
		cfgSplit, detSplit := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"GOOGLE_CLOUD_PROJECT": "proj-split",
				"VERTEX_CLAUDE_REGION": "us-east5",
			}),
		})
		require.Len(t, detSplit, 1)
		assert.Equal(t, "vertex", detSplit[0].Name)
		assert.Equal(t, "global", detSplit[0].Region)
		require.Len(t, cfgSplit.Providers["vertex"].Regions, 2)
		assert.Len(t, cfgSplit.Providers["vertex"].Regions["global"].Models, len(nativeGeminiModels))
		assert.Len(t, cfgSplit.Providers["vertex"].Regions["us-east5"].Models, len(nativeClaudeModels))
	})

	t.Run("bedrock with AWS_ACCESS_KEY_ID sets key env label", func(t *testing.T) {
		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"AWS_REGION":            "us-east-1",
				"AWS_ACCESS_KEY_ID":     "AKIA-test",
				"AWS_SECRET_ACCESS_KEY": "secret-test",
				"AWS_SESSION_TOKEN":     "token-test",
			}),
		})
		require.Len(t, detected, 1)
		assert.Equal(t, "AWS_REGION+AWS_ACCESS_KEY_ID", detected[0].EnvVar)
		assert.Equal(t, "AKIA-test", cfg.BedrockAccessKeyID)
		assert.Equal(t, "secret-test", cfg.BedrockSecretAccessKey)
		assert.Equal(t, "token-test", cfg.BedrockSessionToken)
	})
}

func TestDiscoverConfigAll120CompatPresets(t *testing.T) {
	allPresets := compat.AllPresets()
	require.Equal(t, 120, len(allPresets), "expected 120 built-in compat presets")

	env := make(map[string]string, len(allPresets))
	for _, p := range allPresets {
		if p.RequiresAPIKey {
			env[p.EnvAPIKey] = "key-for-" + p.Name
		} else {
			env[p.EnvBaseURL] = p.DefaultBaseURL
		}
	}
	// Exercise alt plural env var (e.g. volcengine EnvAPIKey is ARK_API_KEY -> ARK_API_KEYS).
	env["ARK_API_KEYS"] = "ark-key-1,ark-key-2"

	cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
		LookupEnv:   mapLookup(env),
		DetectLocal: false,
	})

	assert.Len(t, detected, len(allPresets))
	assert.Len(t, cfg.Providers, len(allPresets))

	volc, ok := findDetected(detected, "volcengine")
	require.True(t, ok)
	assert.Equal(t, 2, volc.AccountCount)
	assert.Equal(t, "ARK_API_KEYS", volc.EnvVar)

	// Verify curated flagship models for key presets and PingModel fallback for others.
	for name, wantModel := range map[string]string{
		"deepseek":   "deepseek-reasoner",
		"upstage":    "solar-pro2",
		"perplexity": "sonar-pro",
		"minimax":    "MiniMax-M1",
		"together":   "Qwen/Qwen3.8-27B-Instruct",
		"fireworks":  "accounts/fireworks/models/deepseek-v3p1",
		"voyage":     "voyage-4",
		"jina":       "jina-embeddings-v4",
		"nvidia":     "meta/llama-4-scout-17b-16e-instruct",
	} {
		d, found := findDetected(detected, name)
		require.True(t, found, "preset %s should be detected", name)
		assert.Contains(t, d.Models, wantModel)
	}
}

func TestDiscoverConfigLocalHTTPProbesOllamaAndVLLM(t *testing.T) {
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/tags", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen3.8:27b"},{"name":"llama4:scout"},{"name":"qwen3.8:27b"},{"name":" "}]}`))
	}))
	defer ollamaSrv.Close()

	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"Qwen/Qwen3.8-27B-Instruct"},{"id":"openai/gpt-oss-20b"}]}`))
	}))
	defer vllmSrv.Close()

	lmStudioFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer lmStudioFailSrv.Close()

	sglangBadJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{bad json`))
	}))
	defer sglangBadJSONSrv.Close()

	cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
		LookupEnv: mapLookup(map[string]string{
			"OLLAMA_BASE_URL":   ollamaSrv.URL,
			"VLLM_BASE_URL":     vllmSrv.URL + "/v1",
			"LMSTUDIO_BASE_URL": lmStudioFailSrv.URL,
			"SGLANG_BASE_URL":   sglangBadJSONSrv.URL + "/v1",
			"VLLM_API_KEY":      "vllm-local-token",
		}),
		DetectLocal:       true,
		LocalProbeTimeout: time.Second,
	})

	// Ollama probed via /api/tags, deduplicated, and OpenAI compat /v1 stored.
	ol, ok := findDetected(detected, "ollama")
	require.True(t, ok)
	assert.Equal(t, "local", ol.Type)
	assert.Equal(t, "ollama", ol.Region)
	assert.Equal(t, []string{"qwen3.8:27b", "llama4:scout"}, ol.Models)
	assert.Equal(t, ollamaSrv.URL+"/v1", cfg.ProviderBaseURLs["ollama"])

	// vLLM probed via /v1/models with API key retained.
	vl, ok := findDetected(detected, "vllm")
	require.True(t, ok)
	assert.Equal(t, "local", vl.Type)
	assert.Equal(t, []string{"Qwen/Qwen3.8-27B-Instruct", "openai/gpt-oss-20b"}, vl.Models)
	assert.Equal(t, []string{"vllm-local-token"}, cfg.ProviderAPIKeys["vllm"])

	// LM Studio and SGLang probes failed, but explicit env base URLs preserved static preset fallback.
	lm, ok := findDetected(detected, "lmstudio")
	require.True(t, ok)
	assert.Equal(t, "local", lm.Type)
	assert.Equal(t, []string{"default"}, lm.Models)

	sg, ok := findDetected(detected, "sglang")
	require.True(t, ok)
	assert.Equal(t, "local", sg.Type)

	// Cross-provider fallbacks synthesized across local chat providers!
	require.NotNil(t, cfg.FallbackModels)
	assert.NotEmpty(t, cfg.FallbackModels["qwen3.8:27b"])
	assert.NotContains(t, cfg.FallbackModels["qwen3.8:27b"], "qwen3.8:27b")
	require.NotNil(t, cfg.AutoRouter)
	assert.NotEmpty(t, cfg.AutoRouter.FastModels)
	assert.NotEmpty(t, cfg.AutoRouter.BalancedModels)
	assert.NotEmpty(t, cfg.AutoRouter.FrontierModels)
}

func TestDiscoverConfigInjectableLocalProberAndConcurrency(t *testing.T) {
	t.Run("custom LocalProber discovers models in parallel and respects timeout", func(t *testing.T) {
		var mu sync.Mutex
		probed := make(map[string]string)

		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv:         mapLookup(map[string]string{}),
			DetectLocal:       true,
			LocalProbeTimeout: 0, // exercise 250ms default
			LocalProber: func(_ context.Context, provider, baseURL string) ([]string, error) {
				mu.Lock()
				probed[provider] = baseURL
				mu.Unlock()
				switch provider {
				case "ollama":
					return []string{"qwen3.8:27b", "gpt-oss:20b"}, nil
				case "lmstudio":
					return []string{}, nil // empty list -> ignored
				case "vllm":
					return nil, errors.New("connection refused")
				case "sglang":
					return []string{"meta-llama/Llama-4-Scout-17B-16E-Instruct"}, nil
				default:
					return nil, errors.New("unexpected")
				}
			},
		})

		assert.Len(t, probed, 4)
		assert.Equal(t, "http://localhost:11434", probed["ollama"])
		assert.Equal(t, "http://localhost:1234/v1", probed["lmstudio"])
		assert.Equal(t, "http://localhost:8000/v1", probed["vllm"])
		assert.Equal(t, "http://localhost:30000/v1", probed["sglang"])

		require.Len(t, detected, 2)
		assert.Equal(t, "ollama", detected[0].Name)
		assert.Equal(t, "local_probe", detected[0].EnvVar)
		assert.Equal(t, "sglang", detected[1].Name)
		assert.Equal(t, "local_probe", detected[1].EnvVar)

		require.NotNil(t, cfg.FallbackModels)
		assert.Equal(t, []string{"meta-llama/Llama-4-Scout-17B-16E-Instruct"}, cfg.FallbackModels["qwen3.8:27b"])
	})

	t.Run("single chat provider does not synthesize cross-provider FallbackModels", func(t *testing.T) {
		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"OPENAI_API_KEY":     "sk-only-one-chat",
				"ELEVENLABS_API_KEY": "el-audio-only",
				"VOYAGE_API_KEY":     "voyage-embed-only",
			}),
		})
		require.Len(t, detected, 3)
		assert.Nil(t, cfg.FallbackModels, "need >= 2 chat providers before synthesizing fallbacks")
		require.NotNil(t, cfg.AutoRouter, "single chat provider still populates AutoRouter")
		assert.Contains(t, cfg.AutoRouter.FrontierModels, "gpt-6.2-astra")
		assert.Contains(t, cfg.AutoRouter.BalancedModels, "gpt-6.2-sol")
		assert.Contains(t, cfg.AutoRouter.FastModels, "gpt-6-luna")
	})

	t.Run("buildLocalProbeURL and helper edge cases", func(t *testing.T) {
		u, err := buildLocalProbeURL("ollama", "http://localhost:11434/v1/")
		require.NoError(t, err)
		assert.Equal(t, "http://localhost:11434/api/tags", u)

		u, err = buildLocalProbeURL("vllm", "http://localhost:8000")
		require.NoError(t, err)
		assert.Equal(t, "http://localhost:8000/v1/models", u)

		_, err = buildLocalProbeURL("ollama", "")
		assert.Error(t, err)
		_, err = buildLocalProbeURL("ollama", "ftp://localhost:11434")
		assert.Error(t, err)

		assert.Equal(t, "", normalizeLocalCompatBaseURL(defaultLocalProbeTargets[0], "  "))
		assert.Equal(t, "http://localhost:8000/v1", normalizeLocalCompatBaseURL(defaultLocalProbeTargets[2], "http://localhost:8000/v1/"))

		assert.False(t, isChatModelName(""))
		assert.False(t, isChatModelName("text-embedding-3-large"))
		assert.False(t, isChatModelName("nova-3"))
		assert.True(t, isChatModelName("gpt-6.2-sol"))

		assert.Equal(t, routing.TierFrontier, classifyAutoModelTier("custom-opus-v9"))
		assert.Equal(t, routing.TierFast, classifyAutoModelTier("custom-mini-8b"))
		assert.Equal(t, routing.TierBalanced, classifyAutoModelTier("custom-general-model"))

		// Single-tier fallback guarantees every AutoRouter tier is populated.
		ar := buildAutoRouterConfig([]string{"custom-general-model"})
		require.NotNil(t, ar)
		assert.Equal(t, []string{"custom-general-model"}, ar.FastModels)
		assert.Equal(t, []string{"custom-general-model"}, ar.BalancedModels)
		assert.Equal(t, []string{"custom-general-model"}, ar.FrontierModels)

		// Default os.Getenv path works safely when LookupEnv is nil.
		t.Setenv("OPENAI_API_KEY", "sk-env-default-lookup")
		cfgDefault, detDefault := DiscoverConfig(context.Background(), AutoDiscoverOptions{})
		assert.Equal(t, "sk-env-default-lookup", cfgDefault.OpenAiApiKey)
		_, found := findDetected(detDefault, "openai")
		assert.True(t, found)

		// Probe with fallback OpenAI-style /api/tags response for Ollama and empty PingModel preset guard.
		oaCompatOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"id":"llama4:scout"}]}`))
		}))
		defer oaCompatOllama.Close()
		models, err := probeLocalProviderHTTP(context.Background(), &http.Client{Timeout: time.Second}, "ollama", oaCompatOllama.URL)
		require.NoError(t, err)
		assert.Equal(t, []string{"llama4:scout"}, models)

		assert.Nil(t, buildPresetSupportedModels(compat.Preset{Name: "empty"}))
		assert.True(t, strings.HasPrefix(buildPresetSupportedModels(compat.Preset{Name: "x", PingModel: "m1"})[0].RateKey, "x-"))
	})

	t.Run("discovers OpenAI org/project, ModelGarden API version, and watsonx space_id", func(t *testing.T) {
		cfg, detected := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"OPENAI_API_KEY":          "sk-test",
				"OPENAI_ORG_ID":           "org-1",
				"OPENAI_PROJECT_ID":       "proj-1",
				"MODEL_GARDEN_PROJECT":    "mg-proj",
				"MODELGARDEN_API_VERSION": "v1beta1",
				"WATSONX_API_KEY":         "wx-key",
				"WATSONX_SPACE_ID":        "wx-space-1",
			}),
		})
		assert.Equal(t, "org-1", cfg.OpenAiOrganization)
		assert.Equal(t, "proj-1", cfg.OpenAiProject)
		assert.Equal(t, "v1beta1", cfg.ModelGardenAPIVersion)
		assert.Equal(t, "wx-space-1", cfg.WatsonxSpaceID)
		_, foundWX := findDetected(detected, "watsonx")
		assert.True(t, foundWX)

		cfgAlt, _ := DiscoverConfig(context.Background(), AutoDiscoverOptions{
			LookupEnv: mapLookup(map[string]string{
				"OPENAI_API_KEY":      "sk-test",
				"OPENAI_ORGANIZATION": "org-alt",
				"OPENAI_PROJECT":      "proj-alt",
			}),
		})
		assert.Equal(t, "org-alt", cfgAlt.OpenAiOrganization)
		assert.Equal(t, "proj-alt", cfgAlt.OpenAiProject)
	})
}
