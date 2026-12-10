package config

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestLoadConfig(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("loads config from file", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		configContent := `
port: 9090
retry_interval: "2m"
ping_interval: "30m"
shutdown_timeout: "45s"
request_timeout: "180s"
valkey_endpoint: "localhost:6379"
file_storage_dir: "/tmp/files"
key_store_path: "/tmp/keys.json"
pricing_file: "/tmp/pricing.json"
allow_unauthenticated: true
enable_metrics: false
enable_pii_masking: true
enable_stream_pii_redaction: true
enable_rate_limiting: true
rate_limit_rpm: 1200
rate_limit_tpm: 5000000
enable_cache: true
cache_ttl: "10m"
azure_base_url: "https://my-resource.openai.azure.com"
azure_api_version: "2025-04-01-preview"
azure_deployments:
  gpt-6.2-sol: "gpt62-sol-prod"
  gpt-5.4: "gpt54-prod"
bedrock_region: "us-west-2"
huggingface_base_url: "https://router.huggingface.co/v1"
hedge:
  enabled: true
  adaptive: true
fallback_models:
  gpt-6.2-sol:
    - claude-sonnet-5-5
    - gemini-3.8-flash
`
		err := os.WriteFile(configFile, []byte(configContent), 0600)
		require.NoError(t, err)

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, 9090, cfg.Port)
		assert.Equal(t, "2m", cfg.RetryInterval)
		assert.Equal(t, "30m", cfg.PingInterval)
		assert.Equal(t, "45s", cfg.ShutdownTimeout)
		assert.Equal(t, "180s", cfg.RequestTimeout)
		assert.Equal(t, "localhost:6379", cfg.ValkeyEndpoint)
		assert.Equal(t, "/tmp/files", cfg.FileStorageDir)
		assert.Equal(t, "/tmp/keys.json", cfg.KeyStorePath)
		assert.Equal(t, "/tmp/pricing.json", cfg.PricingFile)
		assert.True(t, cfg.AllowUnauthenticated)
		assert.False(t, cfg.EnableMetrics)
		assert.True(t, cfg.EnablePIIMasking)
		assert.True(t, cfg.EnableStreamPIIRedaction)
		assert.True(t, cfg.EnableRateLimiting)
		assert.Equal(t, 1200, cfg.RateLimitRPM)
		assert.Equal(t, 5000000, cfg.RateLimitTPM)
		assert.True(t, cfg.EnableCache)
		assert.Equal(t, "10m", cfg.CacheTTL)
		assert.Equal(t, "https://my-resource.openai.azure.com", cfg.AzureBaseUrl)
		assert.Equal(t, "2025-04-01-preview", cfg.AzureApiVersion)
		assert.Equal(t, map[string]string{
			"gpt-6.2-sol": "gpt62-sol-prod",
			"gpt-5.4":     "gpt54-prod",
		}, cfg.AzureDeployments)
		assert.Equal(t, "us-west-2", cfg.BedrockRegion)
		assert.Equal(t, "https://router.huggingface.co/v1", cfg.HuggingFaceBaseUrl)
		require.NotNil(t, cfg.HedgeConfig)
		assert.True(t, cfg.HedgeConfig.Enabled)
		assert.True(t, cfg.HedgeConfig.Adaptive)
		assert.Equal(t, "150ms", cfg.HedgeConfig.Delay)
		assert.InDelta(t, 0.10, cfg.HedgeConfig.MaxHedgeRate, 1e-9)
		assert.Equal(t, map[string][]string{
			"gpt-6.2-sol": {"claude-sonnet-5-5", "gemini-3.8-flash"},
		}, cfg.FallbackModels)
	})

	t.Run("uses fail-closed default values", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		configContent := `# empty config`
		err := os.WriteFile(configFile, []byte(configContent), 0600)
		require.NoError(t, err)

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, 8080, cfg.Port)
		assert.Equal(t, "1m", cfg.RetryInterval)
		assert.Equal(t, "1h", cfg.PingInterval)
		assert.Equal(t, "30s", cfg.ShutdownTimeout)
		assert.Equal(t, "120s", cfg.RequestTimeout)
		assert.Equal(t, "./data/files", cfg.FileStorageDir)
		assert.False(t, cfg.AllowUnauthenticated)
		assert.True(t, cfg.EnableMetrics)
		assert.False(t, cfg.EnablePIIMasking)
		assert.False(t, cfg.EnableStreamPIIRedaction)
		assert.False(t, cfg.EnableRateLimiting)
		assert.False(t, cfg.EnableCache)
		require.NotNil(t, cfg.HedgeConfig)
		assert.False(t, cfg.HedgeConfig.Enabled)
		assert.Equal(t, "150ms", cfg.HedgeConfig.Delay)
		assert.InDelta(t, 0.10, cfg.HedgeConfig.MaxHedgeRate, 1e-9)
		assert.False(t, cfg.HedgeConfig.Adaptive)
	})

	t.Run("overrides with environment variables", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		configContent := `
port: 8080
valkey_endpoint: "file-value"
`
		err := os.WriteFile(configFile, []byte(configContent), 0600)
		require.NoError(t, err)

		// Set environment variables
		t.Setenv("PORT", "9999")
		t.Setenv("VALKEY_ENDPOINT", "env-value")
		t.Setenv("COHERE_API_KEY", "test-key")
		t.Setenv("FILE_STORAGE_DIR", "/env/files")
		t.Setenv("ALLOW_UNAUTHENTICATED", "true")
		t.Setenv("KEY_STORE_PATH", "/env/keys.json")
		t.Setenv("PRICING_FILE", "/env/pricing.json")
		t.Setenv("SHUTDOWN_TIMEOUT", "60s")
		t.Setenv("REQUEST_TIMEOUT", "90s")
		t.Setenv("ENABLE_METRICS", "false")
		t.Setenv("ENABLE_PII_MASKING", "true")
		t.Setenv("ENABLE_STREAM_PII_REDACTION", "true")
		t.Setenv("ENABLE_RATE_LIMITING", "true")
		t.Setenv("RATE_LIMIT_RPM", "300")
		t.Setenv("RATE_LIMIT_TPM", "250000")
		t.Setenv("ENABLE_CACHE", "true")
		t.Setenv("CACHE_TTL", "15m")
		t.Setenv("HEDGE_ENABLED", "true")
		t.Setenv("HEDGE_DELAY", "200ms")
		t.Setenv("HEDGE_MAX_RATE", "0.25")
		t.Setenv("HEDGE_ADAPTIVE", "true")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, 9999, cfg.Port)
		assert.Equal(t, "env-value", cfg.ValkeyEndpoint)
		assert.Equal(t, "test-key", cfg.CohereApiKey)
		assert.Equal(t, "/env/files", cfg.FileStorageDir)
		assert.True(t, cfg.AllowUnauthenticated)
		assert.Equal(t, "/env/keys.json", cfg.KeyStorePath)
		assert.Equal(t, "/env/pricing.json", cfg.PricingFile)
		assert.Equal(t, "60s", cfg.ShutdownTimeout)
		assert.Equal(t, "90s", cfg.RequestTimeout)
		assert.False(t, cfg.EnableMetrics)
		assert.True(t, cfg.EnablePIIMasking)
		assert.True(t, cfg.EnableStreamPIIRedaction)
		assert.True(t, cfg.EnableRateLimiting)
		assert.Equal(t, 300, cfg.RateLimitRPM)
		assert.Equal(t, 250000, cfg.RateLimitTPM)
		assert.True(t, cfg.EnableCache)
		assert.Equal(t, "15m", cfg.CacheTTL)
		require.NotNil(t, cfg.HedgeConfig)
		assert.True(t, cfg.HedgeConfig.Enabled)
		assert.Equal(t, "200ms", cfg.HedgeConfig.Delay)
		assert.InDelta(t, 0.25, cfg.HedgeConfig.MaxHedgeRate, 1e-9)
		assert.True(t, cfg.HedgeConfig.Adaptive)
	})

	t.Run("rejects invalid HEDGE_MAX_RATE", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("port: 8080\n"), 0600))

		t.Setenv("HEDGE_MAX_RATE", "1.5")
		_, err := LoadConfig(configFile, logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HEDGE_MAX_RATE")
	})

	t.Run("loads config from remote URL", func(t *testing.T) {
		// Create a test server
		configContent := `
port: 7777
retry_interval: "5m"
`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte(configContent))
			assert.NoError(t, err)
		}))
		defer server.Close()

		// Set environment variable to use remote URL
		t.Setenv("CONFIG_SOURCE", server.URL)

		cfg, err := LoadConfig("local.yaml", logger)
		require.NoError(t, err)
		assert.Equal(t, 7777, cfg.Port)
		assert.Equal(t, "5m", cfg.RetryInterval)
	})

	t.Run("loads config with authentication token", func(t *testing.T) {
		// Create a test server that checks for token
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer test-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte(`port: 8888`))
			assert.NoError(t, err)
		}))
		defer server.Close()

		t.Setenv("CONFIG_SOURCE", server.URL)
		t.Setenv("CONFIG_TOKEN", "test-token")

		cfg, err := LoadConfig("local.yaml", logger)
		require.NoError(t, err)
		assert.Equal(t, 8888, cfg.Port)
	})

	t.Run("fails on invalid YAML", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		invalidYAML := `
port: not-a-number
invalid yaml [[[
`
		err := os.WriteFile(configFile, []byte(invalidYAML), 0600)
		require.NoError(t, err)

		_, err = LoadConfig(configFile, logger)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse config")
	})

	t.Run("fails on missing file", func(t *testing.T) {
		_, err := LoadConfig("/nonexistent/config.yaml", logger)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get config data")
	})

	t.Run("handles all API keys and provider settings from environment", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		err := os.WriteFile(configFile, []byte(`# minimal config`), 0600)
		require.NoError(t, err)

		t.Setenv("OPENAI_API_KEY", "openai-key")
		t.Setenv("CLAUDE_API_KEY", "claude-key")
		t.Setenv("MISTRAL_API_KEY", "mistral-key")
		t.Setenv("XAI_API_KEY", "xai-key")
		t.Setenv("GROQ_API_KEY", "groq-key")
		t.Setenv("OPENROUTER_API_KEY", "openrouter-key")
		t.Setenv("GENAI_STUDIO_API_KEY", "studio-key")
		t.Setenv("GOOGLE_CLOUD_PROJECT", "project-123")
		t.Setenv("MASTER_API_KEY", "master-key")
		t.Setenv("ENABLE_VIRTUAL_KEYS", "true")
		t.Setenv("AZURE_OPENAI_API_KEY", "azure-key")
		t.Setenv("AZURE_OPENAI_ENDPOINT", "https://prod.openai.azure.com")
		t.Setenv("AZURE_OPENAI_API_VERSION", "2025-04-01-preview")
		t.Setenv("AZURE_OPENAI_DEPLOYMENTS", "gpt-6.2-sol=dep-sol,gpt-5.4-mini=dep-mini")
		t.Setenv("AWS_REGION", "us-east-1")
		t.Setenv("AWS_ACCESS_KEY_ID", "aws-access-key")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-key")
		t.Setenv("AWS_SESSION_TOKEN", "aws-session-token")
		t.Setenv("HUGGINGFACE_API_KEY", "hf-key")
		t.Setenv("HUGGINGFACE_BASE_URL", "https://router.huggingface.co/v1")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, "openai-key", cfg.OpenAiApiKey)
		assert.Equal(t, "claude-key", cfg.ClaudeApiKey)
		assert.Equal(t, "mistral-key", cfg.MistralApiKey)
		assert.Equal(t, "xai-key", cfg.XAIApiKey)
		assert.Equal(t, "groq-key", cfg.GroqApiKey)
		assert.Equal(t, "openrouter-key", cfg.OpenRouterApiKey)
		assert.Equal(t, "studio-key", cfg.GenaiStudioApiKey)
		assert.Equal(t, "project-123", cfg.GoogleCloudProject)
		assert.Equal(t, "master-key", cfg.MasterApiKey)
		assert.True(t, cfg.EnableVirtualKeys)
		assert.Equal(t, "azure-key", cfg.AzureApiKey)
		assert.Equal(t, "https://prod.openai.azure.com", cfg.AzureBaseUrl)
		assert.Equal(t, "2025-04-01-preview", cfg.AzureApiVersion)
		assert.Equal(t, map[string]string{
			"gpt-6.2-sol":  "dep-sol",
			"gpt-5.4-mini": "dep-mini",
		}, cfg.AzureDeployments)
		assert.Equal(t, "us-east-1", cfg.BedrockRegion)
		assert.Equal(t, "aws-access-key", cfg.BedrockAccessKeyID)
		assert.Equal(t, "aws-secret-key", cfg.BedrockSecretAccessKey)
		assert.Equal(t, "aws-session-token", cfg.BedrockSessionToken)
		assert.Equal(t, "hf-key", cfg.HuggingFaceApiKey)
		assert.Equal(t, "https://router.huggingface.co/v1", cfg.HuggingFaceBaseUrl)
	})
}

func Test_fetchRemoteConfig(t *testing.T) {
	t.Run("fetches config successfully", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("test config content"))
			assert.NoError(t, err)
		}))
		defer server.Close()

		data, err := fetchRemoteConfig(server.URL, "")
		require.NoError(t, err)
		assert.Equal(t, "test config content", string(data))
	})

	t.Run("includes bearer token when provided", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			assert.Equal(t, "Bearer my-token", auth)
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("authenticated content"))
			assert.NoError(t, err)
		}))
		defer server.Close()

		data, err := fetchRemoteConfig(server.URL, "my-token")
		require.NoError(t, err)
		assert.Equal(t, "authenticated content", string(data))
	})

	t.Run("fails on HTTP error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		_, err := fetchRemoteConfig(server.URL, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP 500")
	})

	t.Run("fails on invalid URL", func(t *testing.T) {
		_, err := fetchRemoteConfig("not-a-valid-url", "")
		assert.Error(t, err)
	})

	t.Run("fails on connection refused", func(t *testing.T) {
		_, err := fetchRemoteConfig("http://localhost:99999", "")
		assert.Error(t, err)
	})

	t.Run("rejects oversized remote config via content-length", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(maxRemoteConfigBytes+1))
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("a"), 64<<10)
			remaining := maxRemoteConfigBytes + 1
			for remaining > 0 {
				n := len(chunk)
				if remaining < n {
					n = remaining
				}
				if _, err := w.Write(chunk[:n]); err != nil {
					return
				}
				remaining -= n
			}
		}))
		defer server.Close()

		data, err := fetchRemoteConfig(server.URL, "")
		assert.Nil(t, data)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed size")
	})

	t.Run("rejects oversized chunked remote config via limit reader", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, ok := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if ok {
				flusher.Flush()
			}
			chunk := bytes.Repeat([]byte("b"), 64<<10)
			written := 0
			for written <= maxRemoteConfigBytes {
				n, err := w.Write(chunk)
				if err != nil {
					return
				}
				written += n
			}
		}))
		defer server.Close()

		data, err := fetchRemoteConfig(server.URL, "")
		assert.Nil(t, data)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed size")
	})
}

func TestConfig_AllowedOriginsAndRedacted(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()
	configFile := filepath.Join(tmpDir, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("port: 8080\n"), 0600))

	t.Run("defaults AllowedOrigins to empty", func(t *testing.T) {
		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Empty(t, cfg.AllowedOrigins)
	})

	t.Run("nil config Redacted returns empty struct safely", func(t *testing.T) {
		var nilCfg *Config
		assert.Equal(t, Config{}, nilCfg.Redacted())
	})

	t.Run("parses CORS_ALLOWED_ORIGINS and redacts ALL secrets", func(t *testing.T) {
		t.Setenv("CORS_ALLOWED_ORIGINS", "https://app.example.com, https://studio.example.com ")
		t.Setenv("OPEN_GEMINI_API_KEY", "secret-api")
		t.Setenv("MASTER_API_KEY", "secret-master")
		t.Setenv("OPENAI_API_KEY", "secret-openai")
		t.Setenv("GENAI_STUDIO_API_KEY", "secret-studio")
		t.Setenv("MISTRAL_API_KEY", "secret-mistral")
		t.Setenv("XAI_API_KEY", "secret-xai")
		t.Setenv("GROQ_API_KEY", "secret-groq")
		t.Setenv("OPENROUTER_API_KEY", "secret-openrouter")
		t.Setenv("COHERE_API_KEY", "secret-cohere")
		t.Setenv("AZURE_OPENAI_API_KEY", "secret-azure")
		t.Setenv("AWS_ACCESS_KEY_ID", "secret-aws-id")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-aws-secret")
		t.Setenv("AWS_SESSION_TOKEN", "secret-aws-session")
		t.Setenv("HUGGINGFACE_API_KEY", "secret-hf")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, []string{"https://app.example.com", "https://studio.example.com"}, cfg.AllowedOrigins)

		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.OgemApiKey)
		assert.Equal(t, "[REDACTED]", redacted.MasterApiKey)
		assert.Equal(t, "[REDACTED]", redacted.OpenAiApiKey)
		assert.Equal(t, "[REDACTED]", redacted.GenaiStudioApiKey)
		assert.Equal(t, "[REDACTED]", redacted.MistralApiKey)
		assert.Equal(t, "[REDACTED]", redacted.XAIApiKey)
		assert.Equal(t, "[REDACTED]", redacted.GroqApiKey)
		assert.Equal(t, "[REDACTED]", redacted.OpenRouterApiKey)
		assert.Equal(t, "[REDACTED]", redacted.CohereApiKey)
		assert.Equal(t, "[REDACTED]", redacted.AzureApiKey)
		assert.Equal(t, "[REDACTED]", redacted.BedrockAccessKeyID)
		assert.Equal(t, "[REDACTED]", redacted.BedrockSecretAccessKey)
		assert.Equal(t, "[REDACTED]", redacted.BedrockSessionToken)
		assert.Equal(t, "[REDACTED]", redacted.HuggingFaceApiKey)
		// Unset secret remains empty
		assert.Equal(t, "", redacted.ClaudeApiKey)
		// Original secrets remain untouched
		assert.Equal(t, "secret-master", cfg.MasterApiKey)
		assert.Equal(t, "secret-azure", cfg.AzureApiKey)
		assert.Equal(t, "secret-aws-secret", cfg.BedrockSecretAccessKey)
		assert.Equal(t, "secret-aws-session", cfg.BedrockSessionToken)
		assert.Equal(t, "secret-hf", cfg.HuggingFaceApiKey)
	})
}

func TestDefaultConfigYAML_Dec2026FrontierModels(t *testing.T) {
	logger := zap.NewNop().Sugar()
	rootConfig := filepath.Join("..", "config.yaml")

	cfg, err := LoadConfig(rootConfig, logger)
	require.NoError(t, err)

	assert.False(t, cfg.AllowUnauthenticated)
	assert.True(t, cfg.EnableMetrics)
	assert.Equal(t, "30s", cfg.ShutdownTimeout)
	assert.Equal(t, "120s", cfg.RequestTimeout)
	require.NotNil(t, cfg.HedgeConfig)
	assert.Equal(t, "150ms", cfg.HedgeConfig.Delay)
	assert.InDelta(t, 0.10, cfg.HedgeConfig.MaxHedgeRate, 1e-9)
	assert.Contains(t, cfg.FallbackModels, "gpt-6.2-sol")

	expectedProviders := []string{
		"openai", "vertex", "studio", "claude",
		"xai", "mistral", "cohere", "groq", "openrouter", "azure", "bedrock",
	}
	for _, p := range expectedProviders {
		assert.Contains(t, cfg.Providers, p, "config.yaml must declare provider %q", p)
	}
	assert.NotContains(t, cfg.Providers, "vclaude", "vclaude models must be merged into vertex")
	require.Contains(t, cfg.Providers["vertex"].Regions, "us-east5")
	vertexEast5Models := make([]string, 0, len(cfg.Providers["vertex"].Regions["us-east5"].Models))
	for _, m := range cfg.Providers["vertex"].Regions["us-east5"].Models {
		vertexEast5Models = append(vertexEast5Models, m.Name)
	}
	for _, expectedClaude := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5"} {
		assert.Contains(t, vertexEast5Models, expectedClaude, "vertex us-east5 must include %q", expectedClaude)
	}
}

func TestLocalProvidersYAML_Dec2026Models(t *testing.T) {
	data, err := os.ReadFile("local_providers.yaml")
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal(data, &parsed))
	assert.Contains(t, parsed, "local_providers")

	content := string(data)
	assert.Contains(t, content, "qwen3.8:27b")
	assert.Contains(t, content, "gpt-oss:20b")
	assert.Contains(t, content, "llama4:scout")
}

func TestLoadConfig_NewSubsystemsAndRedaction(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("loads YAML fields for all new subsystems and redacts deeply without mutating live config", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		configContent := `
model_garden_project: "mg-proj-1"
model_garden_region: "us-central1"
image_timeout: "15s"
image_cache_ttl: "2h"
provider_api_keys:
  DeepSeek:
    - "ds-key-1"
    - "ds-key-2"
  together:
    - "tg-key-1"
provider_base_urls:
  Ollama: "http://127.0.0.1:11434/v1"
circuit_breaker:
  enabled: true
  failure_threshold: 4
  success_threshold: 2
  open_timeout: "45s"
  half_open_max_in_flight: 2
guardrails:
  enabled: true
  block_prompt_injection: true
  blocked_keywords:
    - "secret-project"
  keyword_action: "mask"
  max_input_chars: 10000
  max_output_chars: 8000
  webhook_url: "https://guard.example.com/eval"
  webhook_headers:
    Authorization: "Bearer super-secret-guard"
    X-Custom: "secret-hdr"
  webhook_timeout: "3s"
  failure_mode: "closed"
  allow_private_networks: false
mcp_servers:
  - name: "github"
    url: "https://mcp.example.com/github"
    headers:
      Authorization: "Bearer gh-secret-token"
    timeout: "10s"
    enabled: true
    allow_private_networks: false
enable_realtime: true
realtime_upstream_url: "wss://api.openai.com/v1/realtime"
realtime_allowed_origins:
  - "https://voice.example.com"
enable_otel_tracing: true
otel_endpoint: "http://otel-collector:4318"
otel_service_name: "ogem-prod"
otel_insecure: true
enable_tenancy_api: true
enable_cache_api: true
auto_router:
  fast_models: ["gpt-6-luna"]
  balanced_models: ["gpt-6.2-sol"]
  frontier_models: ["gpt-6.2-astra"]
`
		require.NoError(t, os.WriteFile(configFile, []byte(configContent), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.Equal(t, "mg-proj-1", cfg.ModelGardenProject)
		assert.Equal(t, "us-central1", cfg.ModelGardenRegion)
		assert.Equal(t, "15s", cfg.ImageTimeout)
		assert.Equal(t, "2h", cfg.ImageCacheTTL)
		assert.Equal(t, []string{"ds-key-1", "ds-key-2"}, cfg.ProviderAPIKeys["deepseek"])
		assert.Equal(t, []string{"tg-key-1"}, cfg.ProviderAPIKeys["together"])
		assert.Equal(t, "http://127.0.0.1:11434/v1", cfg.ProviderBaseURLs["ollama"])

		require.NotNil(t, cfg.CircuitBreaker)
		assert.True(t, cfg.CircuitBreaker.Enabled)
		assert.Equal(t, 4, cfg.CircuitBreaker.FailureThreshold)
		assert.Equal(t, 2, cfg.CircuitBreaker.SuccessThreshold)
		assert.Equal(t, "45s", cfg.CircuitBreaker.OpenTimeout)
		assert.Equal(t, 2, cfg.CircuitBreaker.HalfOpenMaxInFlight)

		require.NotNil(t, cfg.Guardrails)
		assert.True(t, cfg.Guardrails.Enabled)
		assert.True(t, cfg.Guardrails.BlockPromptInjection)
		assert.Equal(t, []string{"secret-project"}, cfg.Guardrails.BlockedKeywords)
		assert.Equal(t, "mask", cfg.Guardrails.KeywordAction)
		assert.Equal(t, 10000, cfg.Guardrails.MaxInputChars)
		assert.Equal(t, 8000, cfg.Guardrails.MaxOutputChars)
		assert.Equal(t, "https://guard.example.com/eval", cfg.Guardrails.WebhookURL)
		assert.Equal(t, "Bearer super-secret-guard", cfg.Guardrails.WebhookHeaders["Authorization"])

		require.Len(t, cfg.MCPServers, 1)
		assert.Equal(t, "github", cfg.MCPServers[0].Name)
		assert.Equal(t, "Bearer gh-secret-token", cfg.MCPServers[0].Headers["Authorization"])

		assert.True(t, cfg.EnableRealtime)
		assert.Equal(t, "wss://api.openai.com/v1/realtime", cfg.RealtimeUpstreamURL)
		assert.Equal(t, []string{"https://voice.example.com"}, cfg.RealtimeAllowedOrigins)

		assert.True(t, cfg.EnableOTelTracing)
		assert.Equal(t, "http://otel-collector:4318", cfg.OTelEndpoint)
		assert.Equal(t, "ogem-prod", cfg.OTelServiceName)
		assert.True(t, cfg.OTelInsecure)
		assert.True(t, cfg.EnableTenancyAPI)
		assert.True(t, cfg.EnableCacheAPI)

		require.NotNil(t, cfg.AutoRouter)
		assert.Equal(t, []string{"gpt-6-luna"}, cfg.AutoRouter.FastModels)
		assert.Equal(t, []string{"gpt-6.2-sol"}, cfg.AutoRouter.BalancedModels)
		assert.Equal(t, []string{"gpt-6.2-astra"}, cfg.AutoRouter.FrontierModels)

		// Verify Redacted() masks ALL secret fields and deep-copies maps/slices.
		redacted := cfg.Redacted()
		assert.Equal(t, []string{"[REDACTED]", "[REDACTED]"}, redacted.ProviderAPIKeys["deepseek"])
		assert.Equal(t, []string{"[REDACTED]"}, redacted.ProviderAPIKeys["together"])
		require.NotNil(t, redacted.Guardrails)
		assert.Equal(t, "[REDACTED]", redacted.Guardrails.WebhookHeaders["Authorization"])
		assert.Equal(t, "[REDACTED]", redacted.Guardrails.WebhookHeaders["X-Custom"])
		require.Len(t, redacted.MCPServers, 1)
		assert.Equal(t, "[REDACTED]", redacted.MCPServers[0].Headers["Authorization"])

		// Live config must NOT be mutated!
		assert.Equal(t, []string{"ds-key-1", "ds-key-2"}, cfg.ProviderAPIKeys["deepseek"])
		assert.Equal(t, "Bearer super-secret-guard", cfg.Guardrails.WebhookHeaders["Authorization"])
		assert.Equal(t, "Bearer gh-secret-token", cfg.MCPServers[0].Headers["Authorization"])
	})

	t.Run("environment overrides take precedence for compat providers, realtime, otel, image, and control APIs", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "config.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("# empty\n"), 0o600))

		t.Setenv("MODEL_GARDEN_PROJECT", "env-mg-proj")
		t.Setenv("MODEL_GARDEN_REGION", "global")
		t.Setenv("IMAGE_TIMEOUT", "20s")
		t.Setenv("IMAGE_CACHE_TTL", "30m")
		t.Setenv("DEEPSEEK_API_KEYS", "ds-env-1, ds-env-2")
		t.Setenv("TOGETHER_API_KEY", "tg-env-single")
		t.Setenv("OLLAMA_BASE_URL", "http://ollama.local:11434/v1")
		t.Setenv("ENABLE_REALTIME", "true")
		t.Setenv("REALTIME_UPSTREAM_URL", "wss://rt.example.com/v1/realtime")
		t.Setenv("REALTIME_ALLOWED_ORIGINS", "https://a.example.com, https://b.example.com")
		t.Setenv("ENABLE_OTEL_TRACING", "true")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector:4318")
		t.Setenv("OTEL_SERVICE_NAME", "")
		t.Setenv("OTEL_INSECURE", "true")
		t.Setenv("ENABLE_TENANCY_API", "true")
		t.Setenv("ENABLE_CACHE_API", "true")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.Equal(t, "env-mg-proj", cfg.ModelGardenProject)
		assert.Equal(t, "global", cfg.ModelGardenRegion)
		assert.Equal(t, "20s", cfg.ImageTimeout)
		assert.Equal(t, "30m", cfg.ImageCacheTTL)
		assert.Equal(t, []string{"ds-env-1", "ds-env-2"}, cfg.ProviderAPIKeys["deepseek"])
		assert.Equal(t, []string{"tg-env-single"}, cfg.ProviderAPIKeys["together"])
		assert.Equal(t, "http://ollama.local:11434/v1", cfg.ProviderBaseURLs["ollama"])
		assert.True(t, cfg.EnableRealtime)
		assert.Equal(t, "wss://rt.example.com/v1/realtime", cfg.RealtimeUpstreamURL)
		assert.Equal(t, []string{"https://a.example.com", "https://b.example.com"}, cfg.RealtimeAllowedOrigins)
		assert.True(t, cfg.EnableOTelTracing)
		assert.Equal(t, "collector:4318", cfg.OTelEndpoint)
		assert.Equal(t, "ogem", cfg.OTelServiceName)
		assert.True(t, cfg.OTelInsecure)
		assert.True(t, cfg.EnableTenancyAPI)
		assert.True(t, cfg.EnableCacheAPI)
	})

	t.Run("PrometheusIncludeUserLabel defaults false and RealtimeHeaders are redacted", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "rt_metrics.yaml")
		yamlBody := `
enable_realtime: true
realtime_headers:
  X-Custom-Realtime: secret-rt-token
  OpenAI-Beta: realtime=v1
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.False(t, cfg.PrometheusIncludeUserLabel)
		assert.Equal(t, "secret-rt-token", cfg.RealtimeHeaders["X-Custom-Realtime"])

		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.RealtimeHeaders["X-Custom-Realtime"])
		assert.Equal(t, "[REDACTED]", redacted.RealtimeHeaders["OpenAI-Beta"])
		// Original config remains unmutated
		assert.Equal(t, "secret-rt-token", cfg.RealtimeHeaders["X-Custom-Realtime"])

		t.Setenv("PROMETHEUS_INCLUDE_USER_LABEL", "true")
		cfg2, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.True(t, cfg2.PrometheusIncludeUserLabel)
	})
}

func TestLoadConfig_NewNativeProvidersAndRedaction(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("loads native provider settings from YAML and redacts all 4 secret keys", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "native.yaml")
		yamlBody := `
elevenlabs_api_key: "yaml-el-secret"
elevenlabs_base_url: "https://el.internal.example/v1"
deepgram_api_key: "yaml-dg-secret"
deepgram_base_url: "https://dg.internal.example/v1"
bfl_api_key: "yaml-bfl-secret"
bfl_base_url: "https://bfl.internal.example/v1"
watsonx_api_key: "yaml-wx-secret"
watsonx_project_id: "proj-yaml-123"
watsonx_base_url: "https://eu-de.ml.cloud.ibm.com"
watsonx_iam_url: "https://iam.cloud.ibm.com/identity/token"
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.Equal(t, "yaml-el-secret", cfg.ElevenLabsApiKey)
		assert.Equal(t, "https://el.internal.example/v1", cfg.ElevenLabsBaseUrl)
		assert.Equal(t, "yaml-dg-secret", cfg.DeepgramApiKey)
		assert.Equal(t, "https://dg.internal.example/v1", cfg.DeepgramBaseUrl)
		assert.Equal(t, "yaml-bfl-secret", cfg.BflApiKey)
		assert.Equal(t, "https://bfl.internal.example/v1", cfg.BflBaseUrl)
		assert.Equal(t, "yaml-wx-secret", cfg.WatsonxApiKey)
		assert.Equal(t, "proj-yaml-123", cfg.WatsonxProjectID)
		assert.Equal(t, "https://eu-de.ml.cloud.ibm.com", cfg.WatsonxBaseUrl)
		assert.Equal(t, "https://iam.cloud.ibm.com/identity/token", cfg.WatsonxIAMUrl)

		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.ElevenLabsApiKey)
		assert.Equal(t, "[REDACTED]", redacted.DeepgramApiKey)
		assert.Equal(t, "[REDACTED]", redacted.BflApiKey)
		assert.Equal(t, "[REDACTED]", redacted.WatsonxApiKey)
		// Non-secret endpoints and project IDs remain intact
		assert.Equal(t, "https://el.internal.example/v1", redacted.ElevenLabsBaseUrl)
		assert.Equal(t, "https://dg.internal.example/v1", redacted.DeepgramBaseUrl)
		assert.Equal(t, "https://bfl.internal.example/v1", redacted.BflBaseUrl)
		assert.Equal(t, "proj-yaml-123", redacted.WatsonxProjectID)
		assert.Equal(t, "https://eu-de.ml.cloud.ibm.com", redacted.WatsonxBaseUrl)
		assert.Equal(t, "https://iam.cloud.ibm.com/identity/token", redacted.WatsonxIAMUrl)

		// Original live config must remain unmutated
		assert.Equal(t, "yaml-el-secret", cfg.ElevenLabsApiKey)
		assert.Equal(t, "yaml-dg-secret", cfg.DeepgramApiKey)
		assert.Equal(t, "yaml-bfl-secret", cfg.BflApiKey)
		assert.Equal(t, "yaml-wx-secret", cfg.WatsonxApiKey)
	})

	t.Run("env vars override YAML for all 4 new native providers and compat presets across categories", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "override.yaml")
		yamlBody := `
elevenlabs_api_key: "yaml-el"
deepgram_api_key: "yaml-dg"
bfl_api_key: "yaml-bfl"
watsonx_api_key: "yaml-wx"
watsonx_project_id: "yaml-proj"
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		t.Setenv("ELEVENLABS_API_KEY", "env-el-secret")
		t.Setenv("ELEVENLABS_BASE_URL", "https://api.elevenlabs.io/v1")
		t.Setenv("DEEPGRAM_API_KEY", "env-dg-secret")
		t.Setenv("DEEPGRAM_BASE_URL", "https://api.deepgram.com/v1")
		t.Setenv("BFL_API_KEY", "env-bfl-secret")
		t.Setenv("BFL_BASE_URL", "https://api.bfl.ai/v1")
		t.Setenv("WATSONX_API_KEY", "env-wx-secret")
		t.Setenv("WATSONX_PROJECT_ID", "env-wx-project")
		t.Setenv("WATSONX_BASE_URL", "https://us-south.ml.cloud.ibm.com")
		t.Setenv("WATSONX_IAM_URL", "https://iam.test.example/identity/token")

		// Also verify compat preset env auto-wiring across categories (including custom env key names).
		t.Setenv("SCW_SECRET_KEY", "scw-secret-token")
		t.Setenv("UPSTAGE_API_KEY", "upstage-secret-token")
		t.Setenv("AIML_API_KEY", "aiml-secret-token")
		t.Setenv("SGLANG_BASE_URL", "http://127.0.0.1:30000/v1")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.Equal(t, "env-el-secret", cfg.ElevenLabsApiKey)
		assert.Equal(t, "https://api.elevenlabs.io/v1", cfg.ElevenLabsBaseUrl)
		assert.Equal(t, "env-dg-secret", cfg.DeepgramApiKey)
		assert.Equal(t, "https://api.deepgram.com/v1", cfg.DeepgramBaseUrl)
		assert.Equal(t, "env-bfl-secret", cfg.BflApiKey)
		assert.Equal(t, "https://api.bfl.ai/v1", cfg.BflBaseUrl)
		assert.Equal(t, "env-wx-secret", cfg.WatsonxApiKey)
		assert.Equal(t, "env-wx-project", cfg.WatsonxProjectID)
		assert.Equal(t, "https://us-south.ml.cloud.ibm.com", cfg.WatsonxBaseUrl)
		assert.Equal(t, "https://iam.test.example/identity/token", cfg.WatsonxIAMUrl)

		assert.Equal(t, []string{"scw-secret-token"}, cfg.ProviderAPIKeys["scaleway"])
		assert.Equal(t, []string{"upstage-secret-token"}, cfg.ProviderAPIKeys["upstage"])
		assert.Equal(t, []string{"aiml-secret-token"}, cfg.ProviderAPIKeys["aiml"])
		assert.Equal(t, "http://127.0.0.1:30000/v1", cfg.ProviderBaseURLs["sglang"])

		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.ElevenLabsApiKey)
		assert.Equal(t, "[REDACTED]", redacted.DeepgramApiKey)
		assert.Equal(t, "[REDACTED]", redacted.BflApiKey)
		assert.Equal(t, "[REDACTED]", redacted.WatsonxApiKey)
		assert.Equal(t, []string{"[REDACTED]"}, redacted.ProviderAPIKeys["scaleway"])
		assert.Equal(t, []string{"[REDACTED]"}, redacted.ProviderAPIKeys["upstage"])
		assert.Equal(t, []string{"[REDACTED]"}, redacted.ProviderAPIKeys["aiml"])
	})

	t.Run("unset native secret keys remain empty after Redacted", func(t *testing.T) {
		cfg := &Config{}
		redacted := cfg.Redacted()
		assert.Empty(t, redacted.ElevenLabsApiKey)
		assert.Empty(t, redacted.DeepgramApiKey)
		assert.Empty(t, redacted.BflApiKey)
		assert.Empty(t, redacted.WatsonxApiKey)
	})
}

func TestLoadConfig_OneClickExtensionsAndUniversalMultiAccount(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("parses auto_discover, detect_local, model_aliases, and full presets YAML", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "oneclick.yaml")
		yamlBody := `
auto_discover: true
detect_local: true
model_aliases:
  "claude-sonnet-*": "gemini-4-carbon"
  "gpt-4o": "gpt-6.2-sol"
presets:
  coder:
    model: "gpt-6.2-sol"
    models:
      - "claude-sonnet-5-5"
      - "gemini-4-carbon"
    system_prompt: "You are a concise Go engineer."
    temperature: 0.2
    max_tokens: 4096
    reasoning_effort: "high"
    transforms:
      - "middle-out"
    provider:
      order:
        - "openai"
        - "claude"
      only:
        - "openai"
        - "claude"
      ignore:
        - "openrouter"
      allow_fallbacks: false
      sort: "throughput"
      zdr: true
      data_collection: "deny"
      max_price:
        prompt: 5.0
        completion: 15.0
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.True(t, cfg.AutoDiscover)
		assert.True(t, cfg.DetectLocal)
		assert.Equal(t, map[string]string{
			"claude-sonnet-*": "gemini-4-carbon",
			"gpt-4o":          "gpt-6.2-sol",
		}, cfg.ModelAliases)

		require.Contains(t, cfg.Presets, "coder")
		preset := cfg.Presets["coder"]
		require.NotNil(t, preset)
		assert.Equal(t, "gpt-6.2-sol", preset.Model)
		assert.Equal(t, []string{"claude-sonnet-5-5", "gemini-4-carbon"}, preset.Models)
		assert.Equal(t, "You are a concise Go engineer.", preset.SystemPrompt)
		require.NotNil(t, preset.Temperature)
		assert.InDelta(t, 0.2, float64(*preset.Temperature), 1e-6)
		require.NotNil(t, preset.MaxTokens)
		assert.Equal(t, int32(4096), *preset.MaxTokens)
		assert.Equal(t, "high", preset.ReasoningEffort)
		assert.Equal(t, []string{"middle-out"}, preset.Transforms)

		require.NotNil(t, preset.Provider)
		assert.Equal(t, []string{"openai", "claude"}, preset.Provider.Order)
		assert.Equal(t, []string{"openai", "claude"}, preset.Provider.Only)
		assert.Equal(t, []string{"openrouter"}, preset.Provider.Ignore)
		require.NotNil(t, preset.Provider.AllowFallbacks)
		assert.False(t, *preset.Provider.AllowFallbacks)
		assert.Equal(t, "throughput", preset.Provider.Sort)
		assert.True(t, preset.Provider.ZDR)
		assert.Equal(t, "deny", preset.Provider.DataCollection)
		require.NotNil(t, preset.Provider.MaxPrice)
		assert.InDelta(t, 5.0, preset.Provider.MaxPrice.Prompt, 1e-9)
		assert.InDelta(t, 15.0, preset.Provider.MaxPrice.Completion, 1e-9)
	})

	t.Run("fails closed on malformed preset YAML", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "bad_preset.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("presets:\n  broken:\n    temperature: not-a-float\n"), 0o600))

		_, err := LoadConfig(configFile, logger)
		require.Error(t, err)
	})

	t.Run("env AUTO_DISCOVER and DETECT_LOCAL override YAML", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "flags.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("auto_discover: false\ndetect_local: false\n"), 0o600))

		t.Setenv("AUTO_DISCOVER", "true")
		t.Setenv("DETECT_LOCAL", "true")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.True(t, cfg.AutoDiscover)
		assert.True(t, cfg.DetectLocal)
	})

	t.Run("universal multi-account env parsing for ALL native API-key providers and redaction", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "multi.yaml")
		yamlBody := `
provider_api_keys:
  OpenAI:
    - "yaml-oai-1"
    - "yaml-oai-2"
  "  ":
    - "ignored-empty-provider"
  emptyvals:
    - "  "
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		// Test <PROVIDER>_API_KEYS (with duplicates/whitespace) across native providers.
		t.Setenv("OPENAI_API_KEYS", "sk-oai-1, sk-oai-2, sk-oai-1")
		t.Setenv("CLAUDE_API_KEYS", "sk-ant-1,sk-ant-2")
		t.Setenv("GENAI_STUDIO_API_KEYS", "gm-1,gm-2")
		t.Setenv("COHERE_API_KEYS", "co-1,co-2")
		t.Setenv("GROQ_API_KEYS", "gsk-1,gsk-2")
		t.Setenv("MISTRAL_API_KEYS", "mis-1,mis-2")
		t.Setenv("XAI_API_KEYS", "xai-1,xai-2")
		// Test comma-separated <PROVIDER>_API_KEY fallback for remaining native providers.
		t.Setenv("OPENROUTER_API_KEY", "or-1, or-2")
		t.Setenv("HUGGINGFACE_API_KEY", "hf-1,hf-2")
		t.Setenv("ELEVENLABS_API_KEY", "el-1,el-2")
		t.Setenv("DEEPGRAM_API_KEY", "dg-1,dg-2")
		t.Setenv("BFL_API_KEY", "bfl-1,bfl-2")
		t.Setenv("AZURE_OPENAI_API_KEY", "az-1,az-2")
		t.Setenv("WATSONX_API_KEYS", "wx-1,wx-2")
		// Compat preset alt multi-key env (EnvAPIKey + "S") and comma-separated single env.
		t.Setenv("CEREBRAS_API_KEY", "cb-1, cb-2")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		assert.Equal(t, "sk-oai-1", cfg.OpenAiApiKey)
		assert.Equal(t, []string{"sk-oai-1", "sk-oai-2"}, cfg.ProviderAPIKeys["openai"])
		assert.Equal(t, "sk-ant-1", cfg.ClaudeApiKey)
		assert.Equal(t, []string{"sk-ant-1", "sk-ant-2"}, cfg.ProviderAPIKeys["claude"])
		assert.Equal(t, "gm-1", cfg.GenaiStudioApiKey)
		assert.Equal(t, []string{"gm-1", "gm-2"}, cfg.ProviderAPIKeys["studio"])
		assert.Equal(t, []string{"co-1", "co-2"}, cfg.ProviderAPIKeys["cohere"])
		assert.Equal(t, []string{"gsk-1", "gsk-2"}, cfg.ProviderAPIKeys["groq"])
		assert.Equal(t, []string{"mis-1", "mis-2"}, cfg.ProviderAPIKeys["mistral"])
		assert.Equal(t, []string{"xai-1", "xai-2"}, cfg.ProviderAPIKeys["xai"])
		assert.Equal(t, "or-1", cfg.OpenRouterApiKey)
		assert.Equal(t, []string{"or-1", "or-2"}, cfg.ProviderAPIKeys["openrouter"])
		assert.Equal(t, "hf-1", cfg.HuggingFaceApiKey)
		assert.Equal(t, []string{"hf-1", "hf-2"}, cfg.ProviderAPIKeys["huggingface"])
		assert.Equal(t, "el-1", cfg.ElevenLabsApiKey)
		assert.Equal(t, []string{"el-1", "el-2"}, cfg.ProviderAPIKeys["elevenlabs"])
		assert.Equal(t, "dg-1", cfg.DeepgramApiKey)
		assert.Equal(t, []string{"dg-1", "dg-2"}, cfg.ProviderAPIKeys["deepgram"])
		assert.Equal(t, "bfl-1", cfg.BflApiKey)
		assert.Equal(t, []string{"bfl-1", "bfl-2"}, cfg.ProviderAPIKeys["bfl"])
		assert.Equal(t, "az-1", cfg.AzureApiKey)
		assert.Equal(t, []string{"az-1", "az-2"}, cfg.ProviderAPIKeys["azure"])
		assert.Equal(t, "wx-1", cfg.WatsonxApiKey)
		assert.Equal(t, []string{"wx-1", "wx-2"}, cfg.ProviderAPIKeys["watsonx"])
		assert.Equal(t, []string{"cb-1", "cb-2"}, cfg.ProviderAPIKeys["cerebras"])
		assert.NotContains(t, cfg.ProviderAPIKeys, "")
		assert.NotContains(t, cfg.ProviderAPIKeys, "emptyvals")

		// Verify Redacted() masks EVERY native multi-account key without mutating cfg.
		redacted := cfg.Redacted()
		for _, p := range []string{
			"openai", "claude", "studio", "cohere", "groq", "mistral", "xai",
			"openrouter", "huggingface", "elevenlabs", "deepgram", "bfl", "azure", "watsonx", "cerebras",
		} {
			assert.Equal(t, []string{"[REDACTED]", "[REDACTED]"}, redacted.ProviderAPIKeys[p], "provider %s must be redacted", p)
		}
		assert.Equal(t, "sk-oai-1", cfg.OpenAiApiKey)
		assert.Equal(t, []string{"sk-oai-1", "sk-oai-2"}, cfg.ProviderAPIKeys["openai"])
	})

	t.Run("YAML provider_api_keys populates native single-key field when env unset", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "yaml_multi.yaml")
		yamlBody := `
provider_api_keys:
  openai:
    - "yaml-k1"
    - "yaml-k2"
  claude:
    - "yaml-c1"
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, "yaml-k1", cfg.OpenAiApiKey)
		assert.Equal(t, []string{"yaml-k1", "yaml-k2"}, cfg.ProviderAPIKeys["openai"])
		assert.Equal(t, "yaml-c1", cfg.ClaudeApiKey)
		assert.Equal(t, []string{"yaml-c1"}, cfg.ProviderAPIKeys["claude"])
	})
}

func TestLoadConfig_ProviderScopingAndVersionFields(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("loads scoping and version fields from YAML", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "scoping.yaml")
		yamlBody := `
openai_organization: "org-yaml"
openai_project: "proj-yaml"
modelgarden_api_version: "v1beta1"
watsonx_space_id: "space-yaml"
presets:
  strict:
    model: "gpt-5.4"
    provider:
      require_parameters: true
      quantizations: ["fp8", "bf16"]
      max_price:
        prompt: 1.5
        completion: 4.5
        image: 0.04
        request: 0.002
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, "org-yaml", cfg.OpenAiOrganization)
		assert.Equal(t, "proj-yaml", cfg.OpenAiProject)
		assert.Equal(t, "v1beta1", cfg.ModelGardenAPIVersion)
		assert.Equal(t, "space-yaml", cfg.WatsonxSpaceID)

		require.Contains(t, cfg.Presets, "strict")
		require.NotNil(t, cfg.Presets["strict"].Provider)
		assert.True(t, cfg.Presets["strict"].Provider.RequireParameters)
		assert.Equal(t, []string{"fp8", "bf16"}, cfg.Presets["strict"].Provider.Quantizations)
		require.NotNil(t, cfg.Presets["strict"].Provider.MaxPrice)
		assert.InDelta(t, 0.04, cfg.Presets["strict"].Provider.MaxPrice.Image, 1e-9)
		assert.InDelta(t, 0.002, cfg.Presets["strict"].Provider.MaxPrice.Request, 1e-9)

		// Redacted() preserves non-secret scoping fields and masks secrets.
		cfg.OpenAiApiKey = "sk-secret"
		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.OpenAiApiKey)
		assert.Equal(t, "org-yaml", redacted.OpenAiOrganization)
		assert.Equal(t, "proj-yaml", redacted.OpenAiProject)
		assert.Equal(t, "v1beta1", redacted.ModelGardenAPIVersion)
		assert.Equal(t, "space-yaml", redacted.WatsonxSpaceID)
	})

	t.Run("env overrides scoping and version fields with alias priority", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "scoping_env.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("openai_organization: org-yaml\nopenai_project: proj-yaml\n"), 0o600))

		t.Setenv("OPENAI_ORGANIZATION", "org-fallback")
		t.Setenv("OPENAI_PROJECT", "proj-fallback")
		t.Setenv("MODELGARDEN_API_VERSION", "v1")
		t.Setenv("WATSONX_SPACE_ID", "space-env")

		cfg1, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, "org-fallback", cfg1.OpenAiOrganization)
		assert.Equal(t, "proj-fallback", cfg1.OpenAiProject)
		assert.Equal(t, "v1", cfg1.ModelGardenAPIVersion)
		assert.Equal(t, "space-env", cfg1.WatsonxSpaceID)

		// OPENAI_ORG_ID and OPENAI_PROJECT_ID take precedence over OPENAI_ORGANIZATION / OPENAI_PROJECT.
		t.Setenv("OPENAI_ORG_ID", "org-primary")
		t.Setenv("OPENAI_PROJECT_ID", "proj-primary")

		cfg2, err := LoadConfig(configFile, logger)
		require.NoError(t, err)
		assert.Equal(t, "org-primary", cfg2.OpenAiOrganization)
		assert.Equal(t, "proj-primary", cfg2.OpenAiProject)
	})
}

func TestLoadConfig_PolyLLMParityYAMLRedactionAndEnvOverrides(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("parses YAML fields and redacts all parity secrets without mutating original", func(t *testing.T) {
		t.Setenv("SYSTEMONE_API_KEY", "sys1-secret-token")

		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "parity.yaml")
		yamlBody := `
google_cloud_project: "gcp-proj-1"
providers:
  vertex:
    regions:
      us-central1:
        tags: ["us-residency", "exclusive"]
        models:
          - name: "gemini-3.7-flash"
            tags: ["fast-tier"]
routing:
  strategy: "latency"
  session_affinity:
    enabled: true
    ttl: 15m
    header: "X-Custom-Session"
    fallback_to_user: true
    models: ["claude-*"]
  shared_metrics:
    enabled: true
    sync_interval: 3s
    ttl: 2m
  warmup:
    enabled: true
    stale_after: 2m
    exploration_rate: 0.1
residency_groups:
  "gemini-3.7-flash:us":
    model: "gemini-3.7-flash"
    providers: ["vertex"]
    regions: ["us-*"]
    tags: ["us-residency"]
    allow_fallbacks: false
usage_callback:
  enabled: true
  url: "https://billing.example.com/callback"
  api_key_header: "x-internal-api-key"
  metadata_header: "x-ncp-upstream-callback-metadata"
  require_metadata: true
  margin_multiplier: 1.15
  extra_headers:
    X-Billing-Secret: "billing-hdr-secret"
alerting:
  enabled: true
  webhook_url: "https://hooks.slack.com/services/T00/B00/XXX"
  webhook_format: "slack"
  webhook_headers:
    Authorization: "Bearer alert-secret"
  quiet_period: 10m
  burst_4xx:
    enabled: true
    window: 5m
    min_distinct_callers: 3
  credit_exhaustion: true
  failure_episode:
    enabled: true
    window: 5m
    min_requests: 10
    failure_rate_threshold: 0.25
  balance_checks:
    - name: "openrouter"
      url: "https://openrouter.ai/api/v1/credits"
      min_balance_usd: 10.0
      interval: 15m
vertex_batch:
  enabled: true
  region: "us-east5"
  gemini_region: "global"
  bucket: "ogem-batch-bucket"
  max_requests: 5000
passthrough_routes:
  - name: "systemone"
    description: "SystemOne proxy"
    path_prefix: "/typesafe/v1/systemone"
    target_url: "https://systemone.example.com/v1"
    strip_prefix: true
    api_key_env: "SYSTEMONE_API_KEY"
    api_key_header: "X-SystemOne-Key"
    extra_headers:
      X-Internal-Token: "pt-hdr-secret"
    allowed_methods: ["POST"]
    retry_on_disconnect: true
    timeout: 30s
    cost_per_request: 0.01
    public_in_nexthub: true
nexthub:
  enabled: true
  display_name: "Ogem Prod"
  description: "Unified AI Gateway"
  documentation: "https://docs.example.com"
  base_url: "https://gateway.example.com"
  auth_issuer: "https://auth.example.com"
  service_id: "svc-ogem-yaml"
  jwks_url: "https://auth.example.com/.well-known/jwks.json"
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		// Tags & routing configs
		require.NotNil(t, cfg.Providers["vertex"])
		require.NotNil(t, cfg.Providers["vertex"].Regions["us-central1"])
		assert.Equal(t, []string{"us-residency", "exclusive"}, cfg.Providers["vertex"].Regions["us-central1"].Tags)
		assert.Equal(t, []string{"fast-tier"}, cfg.Providers["vertex"].Regions["us-central1"].Models[0].Tags)
		require.NotNil(t, cfg.Routing)
		require.NotNil(t, cfg.Routing.SessionAffinity)
		assert.True(t, cfg.Routing.SessionAffinity.Enabled)
		assert.Equal(t, "X-Custom-Session", cfg.Routing.SessionAffinity.Header)
		require.NotNil(t, cfg.Routing.SharedMetrics)
		assert.True(t, cfg.Routing.SharedMetrics.Enabled)
		require.NotNil(t, cfg.Routing.Warmup)
		assert.True(t, cfg.Routing.Warmup.Enabled)
		assert.InDelta(t, 0.1, cfg.Routing.Warmup.ExplorationRate, 1e-9)

		// Residency groups
		rg := cfg.ResidencyGroups["gemini-3.7-flash:us"]
		require.NotNil(t, rg)
		assert.Equal(t, "gemini-3.7-flash", rg.Model)
		assert.Equal(t, []string{"vertex"}, rg.Providers)
		assert.Equal(t, []string{"us-*"}, rg.Regions)
		assert.False(t, rg.AllowFallbacks)

		// Vertex batch inherits GoogleCloudProject when omitted
		require.NotNil(t, cfg.VertexBatch)
		assert.True(t, cfg.VertexBatch.Enabled)
		assert.Equal(t, "gcp-proj-1", cfg.VertexBatch.Project)
		assert.Equal(t, "ogem-batch-bucket", cfg.VertexBatch.Bucket)

		// Passthrough route resolved APIKeyEnv
		require.Len(t, cfg.PassthroughRoutes, 1)
		assert.Equal(t, "sys1-secret-token", cfg.PassthroughRoutes[0].APIKey)
		assert.True(t, cfg.PassthroughRoutes[0].PublicInNextHub)

		// NextHub config
		require.NotNil(t, cfg.NextHub)
		assert.True(t, cfg.NextHub.Enabled)
		assert.Equal(t, "Ogem Prod", cfg.NextHub.DisplayName)
		assert.Equal(t, "https://auth.example.com", cfg.NextHub.AuthIssuer)
		assert.Equal(t, "svc-ogem-yaml", cfg.NextHub.ServiceID)
		assert.Equal(t, "https://auth.example.com/.well-known/jwks.json", cfg.NextHub.JWKSURL)

		// Populate secret fields and verify Redacted() masks all of them cleanly
		cfg.UsageCallback.APIKey = "cb-secret"
		cfg.Alerting.BalanceChecks[0].APIKey = "bal-secret"

		redacted := cfg.Redacted()
		assert.Equal(t, "[REDACTED]", redacted.UsageCallback.APIKey)
		assert.Equal(t, "[REDACTED]", redacted.UsageCallback.ExtraHeaders["X-Billing-Secret"])
		assert.Equal(t, "[REDACTED]", redacted.Alerting.WebhookHeaders["Authorization"])
		assert.Equal(t, "[REDACTED]", redacted.Alerting.BalanceChecks[0].APIKey)
		assert.Equal(t, "[REDACTED]", redacted.PassthroughRoutes[0].APIKey)
		assert.Equal(t, "[REDACTED]", redacted.PassthroughRoutes[0].ExtraHeaders["X-Internal-Token"])

		// Original config remains unmutated
		assert.Equal(t, "cb-secret", cfg.UsageCallback.APIKey)
		assert.Equal(t, "billing-hdr-secret", cfg.UsageCallback.ExtraHeaders["X-Billing-Secret"])
		assert.Equal(t, "Bearer alert-secret", cfg.Alerting.WebhookHeaders["Authorization"])
		assert.Equal(t, "bal-secret", cfg.Alerting.BalanceChecks[0].APIKey)
		assert.Equal(t, "sys1-secret-token", cfg.PassthroughRoutes[0].APIKey)
		assert.Equal(t, "pt-hdr-secret", cfg.PassthroughRoutes[0].ExtraHeaders["X-Internal-Token"])
	})

	t.Run("applies parity environment variable overrides", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "empty.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("port: 8080\n"), 0o600))

		t.Setenv("NCP_UPSTREAM_CALLBACK_URL", "https://ncp.example.com/usage")
		t.Setenv("NEXTHUB_SERVICE_API_KEY", "nh-service-secret")
		t.Setenv("SLACK_WEBHOOK_URL", "https://hooks.slack.com/services/T1/B1/S1")
		t.Setenv("POLYLLM_BATCH_BUCKET", "polyllm-batch-gcs")
		t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-env-proj")
		t.Setenv("NEXTHUB_SERVICE_DEFINITION", "true")
		t.Setenv("NEXTHUB_BASE_URL", "https://gateway.example.com")
		t.Setenv("NEXTHUB_AUTH_ISSUER", "https://auth.example.com")
		t.Setenv("NEXTHUB_SERVICE_ID", "svc-ogem-env")
		t.Setenv("NEXTHUB_JWKS_URL", "https://jwks.example.com/keys.json")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		require.NotNil(t, cfg.UsageCallback)
		assert.True(t, cfg.UsageCallback.Enabled)
		assert.Equal(t, "https://ncp.example.com/usage", cfg.UsageCallback.URL)
		assert.Equal(t, "nh-service-secret", cfg.UsageCallback.APIKey)

		require.NotNil(t, cfg.Alerting)
		assert.True(t, cfg.Alerting.Enabled)
		assert.Equal(t, "https://hooks.slack.com/services/T1/B1/S1", cfg.Alerting.WebhookURL)
		assert.True(t, cfg.Alerting.CreditExhaustion)
		assert.True(t, cfg.Alerting.Burst4xx.Enabled)

		require.NotNil(t, cfg.VertexBatch)
		assert.True(t, cfg.VertexBatch.Enabled)
		assert.Equal(t, "polyllm-batch-gcs", cfg.VertexBatch.Bucket)
		assert.Equal(t, "gcp-env-proj", cfg.VertexBatch.Project)

		require.NotNil(t, cfg.NextHub)
		assert.True(t, cfg.NextHub.Enabled)
		assert.Equal(t, "https://gateway.example.com", cfg.NextHub.BaseURL)
		assert.Equal(t, "https://auth.example.com", cfg.NextHub.AuthIssuer)
		assert.Equal(t, "svc-ogem-env", cfg.NextHub.ServiceID)
		assert.Equal(t, "https://jwks.example.com/keys.json", cfg.NextHub.JWKSURL)
	})
}

func TestLoadConfig_OIDCAndNextHubCallbackEnvOverrides(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("auto-enables OIDC when required env vars are set and redacts secrets", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "oidc.yaml")
		require.NoError(t, os.WriteFile(configFile, []byte("port: 8080\n"), 0o600))

		t.Setenv("NEXTHUB_OIDC_ISSUER", "https://idp.example.com")
		t.Setenv("NEXTHUB_OIDC_CLIENT_ID", "client-abc")
		t.Setenv("NEXTHUB_OIDC_CLIENT_SECRET", "oidc-secret-xyz")
		t.Setenv("NEXTHUB_OIDC_REDIRECT_URL", "https://gw.example.com/auth/callback")
		t.Setenv("NEXTHUB_OIDC_ALLOWED_ORGS", "org-1, org-2")
		t.Setenv("OGEM_OIDC_ALLOWED_DOMAINS", "example.com, corp.example")
		t.Setenv("OGEM_SESSION_SECRET", "session-hmac-secret-32-bytes-long")
		t.Setenv("NEXTHUB_UPSTREAM_CALLBACK_URL", "https://billing.example.com/v1/usage")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		require.NotNil(t, cfg.OIDC)
		assert.True(t, cfg.OIDC.Enabled)
		assert.Equal(t, "https://idp.example.com", cfg.OIDC.Issuer)
		assert.Equal(t, "client-abc", cfg.OIDC.ClientID)
		assert.Equal(t, "oidc-secret-xyz", cfg.OIDC.ClientSecret)
		assert.Equal(t, "https://gw.example.com/auth/callback", cfg.OIDC.RedirectURL)
		assert.Equal(t, []string{"openid", "email", "profile", "org_roles"}, cfg.OIDC.Scopes)
		assert.Equal(t, []string{"org-1", "org-2"}, cfg.OIDC.AllowedOrgs)
		assert.Equal(t, []string{"example.com", "corp.example"}, cfg.OIDC.AllowedDomains)
		assert.Equal(t, "session-hmac-secret-32-bytes-long", cfg.OIDC.SessionSecret)
		assert.Equal(t, "8h", cfg.OIDC.SessionTTL)
		assert.Equal(t, "SSO", cfg.OIDC.ProviderName)

		require.NotNil(t, cfg.UsageCallback)
		assert.True(t, cfg.UsageCallback.Enabled)
		assert.Equal(t, "https://billing.example.com/v1/usage", cfg.UsageCallback.URL)

		redacted := cfg.Redacted()
		require.NotNil(t, redacted.OIDC)
		assert.Equal(t, "[REDACTED]", redacted.OIDC.ClientSecret)
		assert.Equal(t, "[REDACTED]", redacted.OIDC.SessionSecret)
		assert.Equal(t, "client-abc", redacted.OIDC.ClientID)
		assert.Equal(t, "oidc-secret-xyz", cfg.OIDC.ClientSecret)
		assert.Equal(t, "session-hmac-secret-32-bytes-long", cfg.OIDC.SessionSecret)
	})

	t.Run("OGEM_OIDC_* overrides NEXTHUB_OIDC_* and YAML cannot inject secrets", func(t *testing.T) {
		tmpDir := t.TempDir()
		configFile := filepath.Join(tmpDir, "oidc_yaml.yaml")
		yamlBody := `
oidc:
  issuer: "https://yaml-idp.example.com"
  client_id: "yaml-client"
  client_secret: "should-be-ignored"
  session_secret: "should-also-be-ignored"
  redirect_url: "https://gw.example.com/auth/callback"
  provider_name: "Corporate SSO"
  session_ttl: "4h"
  discovery_url: "https://yaml-idp.example.com/custom-discovery"
`
		require.NoError(t, os.WriteFile(configFile, []byte(yamlBody), 0o600))

		t.Setenv("NEXTHUB_OIDC_ISSUER", "https://fallback-idp.example.com")
		t.Setenv("OGEM_OIDC_ISSUER", "https://primary-idp.example.com")
		t.Setenv("OGEM_OIDC_PROVIDER_NAME", "Acme SSO")
		t.Setenv("OGEM_SESSION_TTL", "12h")

		cfg, err := LoadConfig(configFile, logger)
		require.NoError(t, err)

		require.NotNil(t, cfg.OIDC)
		// Missing OGEM_SESSION_SECRET -> stays disabled (YAML secrets ignored via yaml:"-").
		assert.False(t, cfg.OIDC.Enabled)
		assert.Empty(t, cfg.OIDC.ClientSecret)
		assert.Empty(t, cfg.OIDC.SessionSecret)
		assert.Equal(t, "https://primary-idp.example.com", cfg.OIDC.Issuer)
		assert.Equal(t, "Acme SSO", cfg.OIDC.ProviderName)
		assert.Equal(t, "12h", cfg.OIDC.SessionTTL)
		assert.Equal(t, "https://yaml-idp.example.com/custom-discovery", cfg.OIDC.DiscoveryURL)
	})
}
