package config

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/utils/env"
)

const (
	defaultHedgeDelay      = "150ms"
	defaultMaxHedgeRate    = 0.10
	defaultImageTimeout    = "30s"
	defaultImageCacheTTL   = "1h"
	defaultOTelServiceName = "ogem"
)

// HedgeConfig configures speculative request hedging for tail-latency reduction.
type HedgeConfig struct {
	Enabled      bool    `yaml:"enabled" json:"enabled"`
	Delay        string  `yaml:"delay" json:"delay"`
	MaxHedgeRate float64 `yaml:"max_hedge_rate" json:"max_hedge_rate"`
	Adaptive     bool    `yaml:"adaptive" json:"adaptive"`
}

// CircuitBreakerConfig configures per-endpoint 3-state circuit breakers.
type CircuitBreakerConfig struct {
	Enabled             bool   `yaml:"enabled" json:"enabled"`
	FailureThreshold    int    `yaml:"failure_threshold,omitempty" json:"failure_threshold,omitempty"`
	SuccessThreshold    int    `yaml:"success_threshold,omitempty" json:"success_threshold,omitempty"`
	OpenTimeout         string `yaml:"open_timeout,omitempty" json:"open_timeout,omitempty"`
	HalfOpenMaxInFlight int    `yaml:"half_open_max_in_flight,omitempty" json:"half_open_max_in_flight,omitempty"`
}

// GuardrailsConfig configures the pluggable pre/post/stream guardrails pipeline.
type GuardrailsConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	BlockPromptInjection bool              `yaml:"block_prompt_injection,omitempty" json:"block_prompt_injection,omitempty"`
	BlockedKeywords      []string          `yaml:"blocked_keywords,omitempty" json:"blocked_keywords,omitempty"`
	KeywordAction        string            `yaml:"keyword_action,omitempty" json:"keyword_action,omitempty"`
	MaxInputChars        int               `yaml:"max_input_chars,omitempty" json:"max_input_chars,omitempty"`
	MaxOutputChars       int               `yaml:"max_output_chars,omitempty" json:"max_output_chars,omitempty"`
	WebhookURL           string            `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
	WebhookHeaders       map[string]string `yaml:"webhook_headers,omitempty" json:"webhook_headers,omitempty"`
	WebhookTimeout       string            `yaml:"webhook_timeout,omitempty" json:"webhook_timeout,omitempty"`
	FailureMode          string            `yaml:"failure_mode,omitempty" json:"failure_mode,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// MCPServerConfig configures an upstream Streamable-HTTP MCP server.
type MCPServerConfig struct {
	Name                 string            `yaml:"name" json:"name"`
	URL                  string            `yaml:"url" json:"url"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Timeout              string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// AutoRouterConfig configures ordered model preferences for ogem/auto complexity tiers.
type AutoRouterConfig struct {
	FastModels     []string `yaml:"fast_models,omitempty" json:"fast_models,omitempty"`
	BalancedModels []string `yaml:"balanced_models,omitempty" json:"balanced_models,omitempty"`
	FrontierModels []string `yaml:"frontier_models,omitempty" json:"frontier_models,omitempty"`
}

// Config represents the full application configuration.
type Config struct {
	// Valkey (open-source version of Redis) endpoint to store rate limiting information.
	// E.g., localhost:6379
	ValkeyEndpoint string `yaml:"valkey_endpoint"`

	// API key to access the Ogem service. The user should provide this key in the Authorization header with the Bearer scheme.
	OgemApiKey string

	// AllowUnauthenticated permits starting the proxy without OgemApiKey or virtual keys.
	// Defaults to false (fail-closed) so misconfigured deployments never run open.
	AllowUnauthenticated bool `yaml:"allow_unauthenticated"`

	// Project ID of the Google Cloud project to use Vertex AI.
	// E.g., my-project-12345
	GoogleCloudProject string `yaml:"google_cloud_project"`

	// API key to access the GenAI Studio service.
	GenaiStudioApiKey string

	// API key to access the OpenAI service.
	OpenAiApiKey string

	// API key to access the Claude service.
	ClaudeApiKey string

	// API key to access the Mistral AI service.
	MistralApiKey string

	// API key to access the xAI service.
	XAIApiKey string

	// API key to access the Groq service.
	GroqApiKey string

	// API key to access the OpenRouter service.
	OpenRouterApiKey string

	// API key to access the Cohere service.
	CohereApiKey string

	// Azure OpenAI configuration.
	AzureApiKey      string            `yaml:"-"`
	AzureBaseUrl     string            `yaml:"azure_base_url"`
	AzureApiVersion  string            `yaml:"azure_api_version"`
	AzureDeployments map[string]string `yaml:"azure_deployments,omitempty"`

	// AWS Bedrock configuration.
	BedrockRegion          string `yaml:"bedrock_region"`
	BedrockAccessKeyID     string `yaml:"-"`
	BedrockSecretAccessKey string `yaml:"-"`
	BedrockSessionToken    string `yaml:"-"`

	// HuggingFace Inference API configuration.
	HuggingFaceApiKey  string `yaml:"-"`
	HuggingFaceBaseUrl string `yaml:"huggingface_base_url"`

	// Vertex AI Model Garden MaaS configuration.
	ModelGardenProject string `yaml:"model_garden_project"`
	ModelGardenRegion  string `yaml:"model_garden_region"`

	// ElevenLabs Audio (TTS & STT) configuration.
	ElevenLabsApiKey  string `yaml:"elevenlabs_api_key"`
	ElevenLabsBaseUrl string `yaml:"elevenlabs_base_url"`

	// Deepgram Audio (STT & TTS) configuration.
	DeepgramApiKey  string `yaml:"deepgram_api_key"`
	DeepgramBaseUrl string `yaml:"deepgram_base_url"`

	// Black Forest Labs (FLUX image generation) configuration.
	BflApiKey  string `yaml:"bfl_api_key"`
	BflBaseUrl string `yaml:"bfl_base_url"`

	// IBM watsonx.ai configuration.
	WatsonxApiKey    string `yaml:"watsonx_api_key"`
	WatsonxProjectID string `yaml:"watsonx_project_id"`
	WatsonxBaseUrl   string `yaml:"watsonx_base_url"`
	WatsonxIAMUrl    string `yaml:"watsonx_iam_url"`

	// Image downloader policy settings.
	ImageTimeout  string `yaml:"image_timeout"`
	ImageCacheTTL string `yaml:"image_cache_ttl"`

	// Multi-account API keys and custom base URLs for OpenAI-compatible providers.
	ProviderAPIKeys  map[string][]string `yaml:"provider_api_keys,omitempty"`
	ProviderBaseURLs map[string]string   `yaml:"provider_base_urls,omitempty"`

	// Per-endpoint 3-state circuit breakers.
	CircuitBreaker *CircuitBreakerConfig `yaml:"circuit_breaker,omitempty"`

	// Pluggable pre/post/stream guardrails pipeline.
	Guardrails *GuardrailsConfig `yaml:"guardrails,omitempty"`

	// Upstream MCP tool servers aggregated behind /v1/mcp and /v1/mcp/tools.
	MCPServers []MCPServerConfig `yaml:"mcp_servers,omitempty"`

	// WebSocket Realtime API proxy (/v1/realtime).
	EnableRealtime         bool              `yaml:"enable_realtime"`
	RealtimeUpstreamURL    string            `yaml:"realtime_upstream_url"`
	RealtimeAllowedOrigins []string          `yaml:"realtime_allowed_origins,omitempty"`
	RealtimeHeaders        map[string]string `yaml:"realtime_headers,omitempty"`

	// OpenTelemetry distributed tracing configuration.
	EnableOTelTracing bool   `yaml:"enable_otel_tracing"`
	OTelEndpoint      string `yaml:"otel_endpoint"`
	OTelServiceName   string `yaml:"otel_service_name"`
	OTelInsecure      bool   `yaml:"otel_insecure"`

	// Optional master-guarded control-plane API flags.
	EnableTenancyAPI bool `yaml:"enable_tenancy_api"`
	EnableCacheAPI   bool `yaml:"enable_cache_api"`

	// Dynamic auto-routing model preferences (ogem/auto, openrouter/auto).
	AutoRouter *AutoRouterConfig `yaml:"auto_router,omitempty"`

	// Interval to retry when no available endpoints are found. E.g., 10m
	RetryInterval string `yaml:"retry_interval"`

	// Interval to update the status of the providers. E.g., 1h30m
	PingInterval string `yaml:"ping_interval"`

	// Graceful HTTP server shutdown timeout. E.g., 30s
	ShutdownTimeout string `yaml:"shutdown_timeout"`

	// Per-request upstream timeout. E.g., 120s
	RequestTimeout string `yaml:"request_timeout"`

	// Port to listen for incoming requests.
	Port int `yaml:"port"`

	// Configuration for each provider.
	Providers ogem.ProvidersStatus `yaml:"providers"`

	// Ordered cross-model fallback chains (model -> ordered fallback models).
	FallbackModels map[string][]string `yaml:"fallback_models,omitempty"`

	// Enable virtual key authentication system.
	EnableVirtualKeys bool `yaml:"enable_virtual_keys"`

	// Master API key for managing virtual keys.
	MasterApiKey string

	// Optional disk persistence path for virtual keys.
	KeyStorePath string `yaml:"key_store_path"`

	// Optional JSON pricing catalog override file (ogem or LiteLLM format).
	PricingFile string `yaml:"pricing_file"`

	// Advanced routing configuration.
	Routing *routing.RoutingConfig `yaml:"routing,omitempty"`

	// Speculative request hedging configuration.
	HedgeConfig *HedgeConfig `yaml:"hedge,omitempty"`

	// Directory path for file storage (uploads, fine-tuning files).
	FileStorageDir string `yaml:"file_storage_dir"`

	// AllowedOrigins specifies explicit CORS origins for data-plane API routes.
	// Empty by default (disables cross-origin browser requests). Control-plane
	// routes (/admin/*, /v1/keys*, /v1/routing/*) never attach CORS headers.
	AllowedOrigins []string `yaml:"allowed_origins"`

	// Observability, security, rate-limiting, and caching feature flags.
	EnableMetrics              bool   `yaml:"enable_metrics"`
	PrometheusIncludeUserLabel bool   `yaml:"prometheus_include_user_label"`
	EnablePIIMasking           bool   `yaml:"enable_pii_masking"`
	EnableStreamPIIRedaction   bool   `yaml:"enable_stream_pii_redaction"`
	EnableRateLimiting         bool   `yaml:"enable_rate_limiting"`
	RateLimitRPM               int    `yaml:"rate_limit_rpm"`
	RateLimitTPM               int    `yaml:"rate_limit_tpm"`
	EnableCache                bool   `yaml:"enable_cache"`
	CacheTTL                   string `yaml:"cache_ttl"`
}

// Redacted returns a shallow copy of Config with all non-empty API secrets masked
// so startup logging cannot leak credentials.
func (c *Config) Redacted() Config {
	if c == nil {
		return Config{}
	}
	cp := *c
	redact := func(s string) string {
		if s == "" {
			return ""
		}
		return "[REDACTED]"
	}
	cp.OgemApiKey = redact(cp.OgemApiKey)
	cp.MasterApiKey = redact(cp.MasterApiKey)
	cp.GenaiStudioApiKey = redact(cp.GenaiStudioApiKey)
	cp.OpenAiApiKey = redact(cp.OpenAiApiKey)
	cp.ClaudeApiKey = redact(cp.ClaudeApiKey)
	cp.MistralApiKey = redact(cp.MistralApiKey)
	cp.XAIApiKey = redact(cp.XAIApiKey)
	cp.GroqApiKey = redact(cp.GroqApiKey)
	cp.OpenRouterApiKey = redact(cp.OpenRouterApiKey)
	cp.CohereApiKey = redact(cp.CohereApiKey)
	cp.AzureApiKey = redact(cp.AzureApiKey)
	cp.BedrockAccessKeyID = redact(cp.BedrockAccessKeyID)
	cp.BedrockSecretAccessKey = redact(cp.BedrockSecretAccessKey)
	cp.BedrockSessionToken = redact(cp.BedrockSessionToken)
	cp.HuggingFaceApiKey = redact(cp.HuggingFaceApiKey)
	cp.ElevenLabsApiKey = redact(cp.ElevenLabsApiKey)
	cp.DeepgramApiKey = redact(cp.DeepgramApiKey)
	cp.BflApiKey = redact(cp.BflApiKey)
	cp.WatsonxApiKey = redact(cp.WatsonxApiKey)

	if c.ProviderAPIKeys != nil {
		redactedKeys := make(map[string][]string, len(c.ProviderAPIKeys))
		for providerName, keys := range c.ProviderAPIKeys {
			masked := make([]string, len(keys))
			for i, k := range keys {
				masked[i] = redact(k)
			}
			redactedKeys[providerName] = masked
		}
		cp.ProviderAPIKeys = redactedKeys
	}

	if c.Guardrails != nil {
		gCopy := *c.Guardrails
		if c.Guardrails.BlockedKeywords != nil {
			gCopy.BlockedKeywords = make([]string, len(c.Guardrails.BlockedKeywords))
			copy(gCopy.BlockedKeywords, c.Guardrails.BlockedKeywords)
		}
		if c.Guardrails.WebhookHeaders != nil {
			redactedHeaders := make(map[string]string, len(c.Guardrails.WebhookHeaders))
			for k, v := range c.Guardrails.WebhookHeaders {
				redactedHeaders[k] = redact(v)
			}
			gCopy.WebhookHeaders = redactedHeaders
		}
		cp.Guardrails = &gCopy
	}

	if c.MCPServers != nil {
		redactedServers := make([]MCPServerConfig, len(c.MCPServers))
		for i, srv := range c.MCPServers {
			sCopy := srv
			if srv.Headers != nil {
				redactedHeaders := make(map[string]string, len(srv.Headers))
				for k, v := range srv.Headers {
					redactedHeaders[k] = redact(v)
				}
				sCopy.Headers = redactedHeaders
			}
			redactedServers[i] = sCopy
		}
		cp.MCPServers = redactedServers
	}

	if c.RealtimeHeaders != nil {
		redactedRT := make(map[string]string, len(c.RealtimeHeaders))
		for k, v := range c.RealtimeHeaders {
			redactedRT[k] = redact(v)
		}
		cp.RealtimeHeaders = redactedRT
	}

	return cp
}

// LoadConfig loads the configuration from the specified path.
func LoadConfig(path string, logger *zap.SugaredLogger) (*Config, error) {
	// Setting default values (fail-closed defaults for security features).
	config := Config{
		ValkeyEndpoint:           "",
		OgemApiKey:               "",
		AllowUnauthenticated:     false,
		RetryInterval:            "1m",
		PingInterval:             "1h",
		ShutdownTimeout:          "30s",
		RequestTimeout:           "120s",
		ImageTimeout:             defaultImageTimeout,
		ImageCacheTTL:            defaultImageCacheTTL,
		OTelServiceName:          defaultOTelServiceName,
		Port:                     8080,
		Providers:                ogem.ProvidersStatus{},
		FileStorageDir:           "./data/files",
		EnableMetrics:            true,
		EnablePIIMasking:         false,
		EnableStreamPIIRedaction: false,
		EnableRateLimiting:       false,
		EnableCache:              false,
		HedgeConfig: &HedgeConfig{
			Enabled:      false,
			Delay:        defaultHedgeDelay,
			MaxHedgeRate: defaultMaxHedgeRate,
			Adaptive:     false,
		},
	}

	// Checks if config is specified via environment variable.
	configSource := env.OptionalStringVariable("CONFIG_SOURCE", path)
	configToken := env.OptionalStringVariable("CONFIG_TOKEN", "")
	configData, err := func(configSource string, configToken string) ([]byte, error) {
		// Handle URL or local path
		if strings.HasPrefix(configSource, "http://") || strings.HasPrefix(configSource, "https://") {
			logger.Infow("Fetching remote config", "url", configSource)
			return fetchRemoteConfig(configSource, configToken)
		}
		logger.Infow("Loading local config", "path", configSource)
		// #nosec G304 -- configSource is an operator-configured config file path
		return os.ReadFile(filepath.Clean(configSource))
	}(configSource, configToken)

	if err != nil {
		return nil, fmt.Errorf("failed to get config data: %w", err)
	}

	// Overrides config with the YAML data.
	if err := yaml.Unmarshal(configData, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	// Ensure HedgeConfig defaults when configured in YAML with omitted fields.
	if config.HedgeConfig != nil {
		if config.HedgeConfig.Delay == "" {
			config.HedgeConfig.Delay = defaultHedgeDelay
		}
		if config.HedgeConfig.MaxHedgeRate <= 0 {
			config.HedgeConfig.MaxHedgeRate = defaultMaxHedgeRate
		}
	}

	// Overrides config with environment variables.
	// Therefore, the values from the environment variables precede the values from the YAML file.
	config.ValkeyEndpoint = env.OptionalStringVariable("VALKEY_ENDPOINT", config.ValkeyEndpoint)
	config.OgemApiKey = env.OptionalStringVariable("OPEN_GEMINI_API_KEY", config.OgemApiKey)
	config.AllowUnauthenticated = env.OptionalBoolVariable("ALLOW_UNAUTHENTICATED", config.AllowUnauthenticated)
	config.GoogleCloudProject = env.OptionalStringVariable("GOOGLE_CLOUD_PROJECT", config.GoogleCloudProject)
	config.OpenAiApiKey = env.OptionalStringVariable("OPENAI_API_KEY", config.OpenAiApiKey)
	config.GenaiStudioApiKey = env.OptionalStringVariable("GENAI_STUDIO_API_KEY", config.GenaiStudioApiKey)
	config.ClaudeApiKey = env.OptionalStringVariable("CLAUDE_API_KEY", config.ClaudeApiKey)
	config.MistralApiKey = env.OptionalStringVariable("MISTRAL_API_KEY", config.MistralApiKey)
	config.XAIApiKey = env.OptionalStringVariable("XAI_API_KEY", config.XAIApiKey)
	config.GroqApiKey = env.OptionalStringVariable("GROQ_API_KEY", config.GroqApiKey)
	config.OpenRouterApiKey = env.OptionalStringVariable("OPENROUTER_API_KEY", config.OpenRouterApiKey)
	config.CohereApiKey = env.OptionalStringVariable("COHERE_API_KEY", config.CohereApiKey)

	// Azure OpenAI environment overrides.
	config.AzureApiKey = env.OptionalStringVariable("AZURE_OPENAI_API_KEY", config.AzureApiKey)
	config.AzureBaseUrl = env.OptionalStringVariable("AZURE_OPENAI_ENDPOINT", config.AzureBaseUrl)
	config.AzureApiVersion = env.OptionalStringVariable("AZURE_OPENAI_API_VERSION", config.AzureApiVersion)
	if deploymentsEnv := env.OptionalStringVariable("AZURE_OPENAI_DEPLOYMENTS", ""); deploymentsEnv != "" {
		deployments := make(map[string]string)
		for k, v := range config.AzureDeployments {
			deployments[k] = v
		}
		for _, pair := range strings.Split(deploymentsEnv, ",") {
			model, deployment, ok := strings.Cut(pair, "=")
			if !ok {
				continue
			}
			model = strings.TrimSpace(model)
			deployment = strings.TrimSpace(deployment)
			if model != "" && deployment != "" {
				deployments[model] = deployment
			}
		}
		config.AzureDeployments = deployments
	}

	// AWS Bedrock environment overrides.
	config.BedrockRegion = env.OptionalStringVariable("AWS_REGION", config.BedrockRegion)
	config.BedrockAccessKeyID = env.OptionalStringVariable("AWS_ACCESS_KEY_ID", config.BedrockAccessKeyID)
	config.BedrockSecretAccessKey = env.OptionalStringVariable("AWS_SECRET_ACCESS_KEY", config.BedrockSecretAccessKey)
	config.BedrockSessionToken = env.OptionalStringVariable("AWS_SESSION_TOKEN", config.BedrockSessionToken)

	// HuggingFace environment overrides.
	config.HuggingFaceApiKey = env.OptionalStringVariable("HUGGINGFACE_API_KEY", config.HuggingFaceApiKey)
	config.HuggingFaceBaseUrl = env.OptionalStringVariable("HUGGINGFACE_BASE_URL", config.HuggingFaceBaseUrl)

	// Vertex AI Model Garden environment overrides.
	config.ModelGardenProject = env.OptionalStringVariable("MODEL_GARDEN_PROJECT", config.ModelGardenProject)
	config.ModelGardenRegion = env.OptionalStringVariable("MODEL_GARDEN_REGION", config.ModelGardenRegion)

	// ElevenLabs environment overrides.
	config.ElevenLabsApiKey = env.OptionalStringVariable("ELEVENLABS_API_KEY", config.ElevenLabsApiKey)
	config.ElevenLabsBaseUrl = env.OptionalStringVariable("ELEVENLABS_BASE_URL", config.ElevenLabsBaseUrl)

	// Deepgram environment overrides.
	config.DeepgramApiKey = env.OptionalStringVariable("DEEPGRAM_API_KEY", config.DeepgramApiKey)
	config.DeepgramBaseUrl = env.OptionalStringVariable("DEEPGRAM_BASE_URL", config.DeepgramBaseUrl)

	// Black Forest Labs (BFL) environment overrides.
	config.BflApiKey = env.OptionalStringVariable("BFL_API_KEY", config.BflApiKey)
	config.BflBaseUrl = env.OptionalStringVariable("BFL_BASE_URL", config.BflBaseUrl)

	// IBM watsonx.ai environment overrides.
	config.WatsonxApiKey = env.OptionalStringVariable("WATSONX_API_KEY", config.WatsonxApiKey)
	config.WatsonxProjectID = env.OptionalStringVariable("WATSONX_PROJECT_ID", config.WatsonxProjectID)
	config.WatsonxBaseUrl = env.OptionalStringVariable("WATSONX_BASE_URL", config.WatsonxBaseUrl)
	config.WatsonxIAMUrl = env.OptionalStringVariable("WATSONX_IAM_URL", config.WatsonxIAMUrl)

	// Image downloader policy environment overrides.
	config.ImageTimeout = env.OptionalStringVariable("IMAGE_TIMEOUT", config.ImageTimeout)
	config.ImageCacheTTL = env.OptionalStringVariable("IMAGE_CACHE_TTL", config.ImageCacheTTL)

	// Normalize YAML provider maps and apply compat preset environment overrides.
	applyCompatProviderEnvOverrides(&config)

	// WebSocket Realtime API proxy environment overrides.
	config.EnableRealtime = env.OptionalBoolVariable("ENABLE_REALTIME", config.EnableRealtime)
	config.RealtimeUpstreamURL = env.OptionalStringVariable("REALTIME_UPSTREAM_URL", config.RealtimeUpstreamURL)
	if rtOriginsEnv := env.OptionalStringVariable("REALTIME_ALLOWED_ORIGINS", ""); rtOriginsEnv != "" {
		config.RealtimeAllowedOrigins = splitTrimmedCSV(rtOriginsEnv)
	}

	// OpenTelemetry distributed tracing environment overrides.
	config.EnableOTelTracing = env.OptionalBoolVariable("ENABLE_OTEL_TRACING", config.EnableOTelTracing)
	config.OTelEndpoint = env.OptionalStringVariable("OTEL_EXPORTER_OTLP_ENDPOINT", config.OTelEndpoint)
	config.OTelServiceName = env.OptionalStringVariable("OTEL_SERVICE_NAME", config.OTelServiceName)
	if strings.TrimSpace(config.OTelServiceName) == "" {
		config.OTelServiceName = defaultOTelServiceName
	}
	config.OTelInsecure = env.OptionalBoolVariable("OTEL_INSECURE", config.OTelInsecure)

	// Optional control-plane API environment overrides.
	config.EnableTenancyAPI = env.OptionalBoolVariable("ENABLE_TENANCY_API", config.EnableTenancyAPI)
	config.EnableCacheAPI = env.OptionalBoolVariable("ENABLE_CACHE_API", config.EnableCacheAPI)

	// Runtime intervals, timeouts, and storage paths.
	config.RetryInterval = env.OptionalStringVariable("RETRY_INTERVAL", config.RetryInterval)
	config.PingInterval = env.OptionalStringVariable("PING_INTERVAL", config.PingInterval)
	config.ShutdownTimeout = env.OptionalStringVariable("SHUTDOWN_TIMEOUT", config.ShutdownTimeout)
	config.RequestTimeout = env.OptionalStringVariable("REQUEST_TIMEOUT", config.RequestTimeout)
	config.Port = env.OptionalIntVariable("PORT", config.Port)
	config.EnableVirtualKeys = env.OptionalBoolVariable("ENABLE_VIRTUAL_KEYS", config.EnableVirtualKeys)
	config.MasterApiKey = env.OptionalStringVariable("MASTER_API_KEY", config.MasterApiKey)
	config.KeyStorePath = env.OptionalStringVariable("KEY_STORE_PATH", config.KeyStorePath)
	config.PricingFile = env.OptionalStringVariable("PRICING_FILE", config.PricingFile)
	config.FileStorageDir = env.OptionalStringVariable("FILE_STORAGE_DIR", config.FileStorageDir)

	// Observability, security, rate-limiting, and caching environment overrides.
	config.EnableMetrics = env.OptionalBoolVariable("ENABLE_METRICS", config.EnableMetrics)
	config.PrometheusIncludeUserLabel = env.OptionalBoolVariable("PROMETHEUS_INCLUDE_USER_LABEL", config.PrometheusIncludeUserLabel)
	config.EnablePIIMasking = env.OptionalBoolVariable("ENABLE_PII_MASKING", config.EnablePIIMasking)
	config.EnableStreamPIIRedaction = env.OptionalBoolVariable("ENABLE_STREAM_PII_REDACTION", config.EnableStreamPIIRedaction)
	config.EnableRateLimiting = env.OptionalBoolVariable("ENABLE_RATE_LIMITING", config.EnableRateLimiting)
	config.RateLimitRPM = env.OptionalIntVariable("RATE_LIMIT_RPM", config.RateLimitRPM)
	config.RateLimitTPM = env.OptionalIntVariable("RATE_LIMIT_TPM", config.RateLimitTPM)
	config.EnableCache = env.OptionalBoolVariable("ENABLE_CACHE", config.EnableCache)
	config.CacheTTL = env.OptionalStringVariable("CACHE_TTL", config.CacheTTL)

	// Optional hedging environment overrides.
	if err := applyHedgeEnvOverrides(&config); err != nil {
		return nil, err
	}

	if originsEnv := env.OptionalStringVariable("CORS_ALLOWED_ORIGINS", ""); originsEnv != "" {
		config.AllowedOrigins = splitTrimmedCSV(originsEnv)
	}

	return &config, nil
}

func splitTrimmedCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func applyCompatProviderEnvOverrides(cfg *Config) {
	if len(cfg.ProviderAPIKeys) > 0 {
		normalized := make(map[string][]string, len(cfg.ProviderAPIKeys))
		for k, vals := range cfg.ProviderAPIKeys {
			name := strings.ToLower(strings.TrimSpace(k))
			if name == "" {
				continue
			}
			cleaned := make([]string, 0, len(vals))
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					cleaned = append(cleaned, trimmed)
				}
			}
			if len(cleaned) > 0 {
				normalized[name] = cleaned
			}
		}
		cfg.ProviderAPIKeys = normalized
	}

	if len(cfg.ProviderBaseURLs) > 0 {
		normalized := make(map[string]string, len(cfg.ProviderBaseURLs))
		for k, v := range cfg.ProviderBaseURLs {
			name := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			if name != "" && val != "" {
				normalized[name] = val
			}
		}
		cfg.ProviderBaseURLs = normalized
	}

	for _, preset := range compat.AllPresets() {
		envPrefix := strings.ToUpper(preset.Name)
		if multiRaw := strings.TrimSpace(os.Getenv(envPrefix + "_API_KEYS")); multiRaw != "" {
			if keys := splitTrimmedCSV(multiRaw); len(keys) > 0 {
				if cfg.ProviderAPIKeys == nil {
					cfg.ProviderAPIKeys = make(map[string][]string)
				}
				cfg.ProviderAPIKeys[preset.Name] = keys
			}
		} else if singleRaw := strings.TrimSpace(os.Getenv(preset.EnvAPIKey)); singleRaw != "" {
			if cfg.ProviderAPIKeys == nil {
				cfg.ProviderAPIKeys = make(map[string][]string)
			}
			cfg.ProviderAPIKeys[preset.Name] = []string{singleRaw}
		}

		if baseURL := strings.TrimSpace(os.Getenv(preset.EnvBaseURL)); baseURL != "" {
			if cfg.ProviderBaseURLs == nil {
				cfg.ProviderBaseURLs = make(map[string]string)
			}
			cfg.ProviderBaseURLs[preset.Name] = baseURL
		}
	}
}

func applyHedgeEnvOverrides(cfg *Config) error {
	_, hasEnabled := os.LookupEnv("HEDGE_ENABLED")
	delayEnv, hasDelay := os.LookupEnv("HEDGE_DELAY")
	maxRateEnv, hasMaxRate := os.LookupEnv("HEDGE_MAX_RATE")
	_, hasAdaptive := os.LookupEnv("HEDGE_ADAPTIVE")

	if !hasEnabled && !hasDelay && !hasMaxRate && !hasAdaptive {
		return nil
	}

	if cfg.HedgeConfig == nil {
		cfg.HedgeConfig = &HedgeConfig{
			Delay:        defaultHedgeDelay,
			MaxHedgeRate: defaultMaxHedgeRate,
		}
	}
	if hasEnabled {
		cfg.HedgeConfig.Enabled = env.OptionalBoolVariable("HEDGE_ENABLED", cfg.HedgeConfig.Enabled)
	}
	if hasDelay && strings.TrimSpace(delayEnv) != "" {
		cfg.HedgeConfig.Delay = strings.TrimSpace(delayEnv)
	}
	if hasMaxRate && strings.TrimSpace(maxRateEnv) != "" {
		rate, err := strconv.ParseFloat(strings.TrimSpace(maxRateEnv), 64)
		if err != nil || rate <= 0 || rate > 1 {
			return fmt.Errorf("invalid HEDGE_MAX_RATE %q: must be a float in (0, 1]", maxRateEnv)
		}
		cfg.HedgeConfig.MaxHedgeRate = rate
	}
	if hasAdaptive {
		cfg.HedgeConfig.Adaptive = env.OptionalBoolVariable("HEDGE_ADAPTIVE", cfg.HedgeConfig.Adaptive)
	}
	return nil
}

const maxRemoteConfigBytes = 10 << 20 // 10 MiB

func fetchRemoteConfig(url string, token string) ([]byte, error) {
	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	// #nosec G704 -- url is an operator-configured CONFIG_SOURCE remote config URL
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch config: HTTP %d", resp.StatusCode)
	}

	if resp.ContentLength > maxRemoteConfigBytes {
		return nil, fmt.Errorf("remote config response exceeds maximum allowed size of %d bytes (content-length: %d)", maxRemoteConfigBytes, resp.ContentLength)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxRemoteConfigBytes {
		return nil, fmt.Errorf("remote config response exceeds maximum allowed size of %d bytes", maxRemoteConfigBytes)
	}

	return data, nil
}
