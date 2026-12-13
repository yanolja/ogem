package config

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/enterpriseapi"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/oauthpool"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/utils/env"
)

const (
	defaultHedgeDelay         = "150ms"
	defaultMaxHedgeRate       = 0.10
	defaultImageTimeout       = "30s"
	defaultImageCacheTTL      = "1h"
	defaultOTelServiceName    = "ogem"
	defaultOIDCSessionTTL     = "8h"
	defaultOIDCProviderName   = "SSO"
	defaultCredentialStrategy = "fill_first"
)

// OIDCConfig configures generic OIDC Authorization Code + PKCE S256 browser SSO
// with RS256 JWKS ID token verification, org/domain allowlists, RBAC role mapping, and signed HttpOnly cookies.
type OIDCConfig struct {
	Enabled          bool              `yaml:"enabled" json:"enabled"`
	Issuer           string            `yaml:"issuer,omitempty" json:"issuer,omitempty"`
	ClientID         string            `yaml:"client_id,omitempty" json:"client_id,omitempty"`
	ClientSecret     string            `yaml:"-" json:"-"`
	RedirectURL      string            `yaml:"redirect_url,omitempty" json:"redirect_url,omitempty"`
	Scopes           []string          `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	AllowedOrgs      []string          `yaml:"allowed_orgs,omitempty" json:"allowed_orgs,omitempty"`
	AllowedDomains   []string          `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	GroupRoleMapping map[string]string `yaml:"group_role_mapping,omitempty" json:"group_role_mapping,omitempty"`
	AdminEmails      []string          `yaml:"admin_emails,omitempty" json:"admin_emails,omitempty"`
	SessionSecret    string            `yaml:"-" json:"-"`
	SessionTTL       string            `yaml:"session_ttl,omitempty" json:"session_ttl,omitempty"`
	ProviderName     string            `yaml:"provider_name,omitempty" json:"provider_name,omitempty"`
	DiscoveryURL     string            `yaml:"discovery_url,omitempty" json:"discovery_url,omitempty"`
}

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

// MCPServerConfig configures an upstream Streamable-HTTP or stdio MCP server.
type MCPServerConfig struct {
	Name                 string                  `yaml:"name" json:"name"`
	Transport            string                  `yaml:"transport,omitempty" json:"transport,omitempty"`
	URL                  string                  `yaml:"url,omitempty" json:"url,omitempty"`
	Command              string                  `yaml:"command,omitempty" json:"command,omitempty"`
	Args                 []string                `yaml:"args,omitempty" json:"args,omitempty"`
	Env                  []string                `yaml:"env,omitempty" json:"env,omitempty"`
	Headers              map[string]string       `yaml:"headers,omitempty" json:"headers,omitempty"`
	Auth                 *mcp.UpstreamAuthConfig `yaml:"auth,omitempty" json:"auth,omitempty"`
	Timeout              string                  `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Enabled              bool                    `yaml:"enabled" json:"enabled"`
	AllowPrivateNetworks bool                    `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// AutoRouterConfig configures ordered model preferences for ogem/auto complexity tiers.
type AutoRouterConfig struct {
	FastModels     []string `yaml:"fast_models,omitempty" json:"fast_models,omitempty"`
	BalancedModels []string `yaml:"balanced_models,omitempty" json:"balanced_models,omitempty"`
	FrontierModels []string `yaml:"frontier_models,omitempty" json:"frontier_models,omitempty"`
}

// ResidencyGroupConfig defines a declarative strict data-residency or compliance model group
// (e.g., "gemini-3.7-flash:us" pinned strictly to Vertex US with allow_fallbacks: false).
type ResidencyGroupConfig struct {
	Model          string   `yaml:"model" json:"model"`
	Providers      []string `yaml:"providers,omitempty" json:"providers,omitempty"`
	Regions        []string `yaml:"regions,omitempty" json:"regions,omitempty"`
	Tags           []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	AllowFallbacks bool     `yaml:"allow_fallbacks,omitempty" json:"allow_fallbacks,omitempty"`
}

// VertexBatchConfig configures Anthropic Message Batches (/v1/messages/batches) backed by
// Vertex AI Batch Prediction via GCS JSONL (supporting both Claude-on-Vertex and Gemini-on-Vertex).
type VertexBatchConfig struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	Project        string `yaml:"project,omitempty" json:"project,omitempty"`
	Region         string `yaml:"region,omitempty" json:"region,omitempty"`
	GeminiRegion   string `yaml:"gemini_region,omitempty" json:"gemini_region,omitempty"`
	Bucket         string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	APIBaseURL     string `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
	StorageBaseURL string `yaml:"storage_base_url,omitempty" json:"storage_base_url,omitempty"`
	MaxRequests    int    `yaml:"max_requests,omitempty" json:"max_requests,omitempty"`
}

// PassthroughRouteConfig defines a config-driven generic HTTP pass-through route with
// ogem authentication, SSRF validation, stale keep-alive retry, metering, and alerting.
type PassthroughRouteConfig struct {
	Name                 string            `yaml:"name,omitempty" json:"name,omitempty"`
	Description          string            `yaml:"description,omitempty" json:"description,omitempty"`
	PathPrefix           string            `yaml:"path_prefix" json:"path_prefix"`
	TargetURL            string            `yaml:"target_url" json:"target_url"`
	StripPrefix          bool              `yaml:"strip_prefix,omitempty" json:"strip_prefix,omitempty"`
	APIKeyEnv            string            `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	APIKey               string            `yaml:"-" json:"-"`
	APIKeyHeader         string            `yaml:"api_key_header,omitempty" json:"api_key_header,omitempty"`
	APIKeyPrefix         string            `yaml:"api_key_prefix,omitempty" json:"api_key_prefix,omitempty"`
	ExtraHeaders         map[string]string `yaml:"extra_headers,omitempty" json:"extra_headers,omitempty"`
	AllowedMethods       []string          `yaml:"allowed_methods,omitempty" json:"allowed_methods,omitempty"`
	RetryOnDisconnect    *bool             `yaml:"retry_on_disconnect,omitempty" json:"retry_on_disconnect,omitempty"`
	Timeout              string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	CostPerRequest       float64           `yaml:"cost_per_request,omitempty" json:"cost_per_request,omitempty"`
	// Advertise lists the route in a host platform's service definition (see package extension).
	Advertise bool `yaml:"advertise,omitempty" json:"advertise,omitempty"`
}

// PresetConfig defines a reusable OpenRouter-compatible model preset referenced via "@preset/<slug>".
type PresetConfig struct {
	Model           string                       `yaml:"model,omitempty" json:"model,omitempty"`
	Models          []string                     `yaml:"models,omitempty" json:"models,omitempty"`
	SystemPrompt    string                       `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	Temperature     *float32                     `yaml:"temperature,omitempty" json:"temperature,omitempty"`
	MaxTokens       *int32                       `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	ReasoningEffort string                       `yaml:"reasoning_effort,omitempty" json:"reasoning_effort,omitempty"`
	Provider        *openai.ProviderRoutingPrefs `yaml:"provider,omitempty" json:"provider,omitempty"`
	Transforms      []string                     `yaml:"transforms,omitempty" json:"transforms,omitempty"`
}

type presetProviderMaxPriceYAML struct {
	Prompt     float64 `yaml:"prompt,omitempty"`
	Completion float64 `yaml:"completion,omitempty"`
	Image      float64 `yaml:"image,omitempty"`
	Request    float64 `yaml:"request,omitempty"`
}

type presetProviderPrefsYAML struct {
	Order             []string                    `yaml:"order,omitempty"`
	Only              []string                    `yaml:"only,omitempty"`
	Ignore            []string                    `yaml:"ignore,omitempty"`
	AllowFallbacks    *bool                       `yaml:"allow_fallbacks,omitempty"`
	RequireParameters bool                        `yaml:"require_parameters,omitempty"`
	Sort              string                      `yaml:"sort,omitempty"`
	ZDR               bool                        `yaml:"zdr,omitempty"`
	DataCollection    string                      `yaml:"data_collection,omitempty"`
	Quantizations     []string                    `yaml:"quantizations,omitempty"`
	MaxPrice          *presetProviderMaxPriceYAML `yaml:"max_price,omitempty"`
}

// UnmarshalYAML decodes PresetConfig preserving snake_case YAML tags for nested
// openai.ProviderRoutingPrefs fields (allow_fallbacks, data_collection, max_price).
func (p *PresetConfig) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Model           string                   `yaml:"model,omitempty"`
		Models          []string                 `yaml:"models,omitempty"`
		SystemPrompt    string                   `yaml:"system_prompt,omitempty"`
		Temperature     *float32                 `yaml:"temperature,omitempty"`
		MaxTokens       *int32                   `yaml:"max_tokens,omitempty"`
		ReasoningEffort string                   `yaml:"reasoning_effort,omitempty"`
		Provider        *presetProviderPrefsYAML `yaml:"provider,omitempty"`
		Transforms      []string                 `yaml:"transforms,omitempty"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	p.Model = raw.Model
	p.Models = raw.Models
	p.SystemPrompt = raw.SystemPrompt
	p.Temperature = raw.Temperature
	p.MaxTokens = raw.MaxTokens
	p.ReasoningEffort = raw.ReasoningEffort
	p.Transforms = raw.Transforms
	if raw.Provider != nil {
		prefs := &openai.ProviderRoutingPrefs{
			Order:             raw.Provider.Order,
			Only:              raw.Provider.Only,
			Ignore:            raw.Provider.Ignore,
			AllowFallbacks:    raw.Provider.AllowFallbacks,
			RequireParameters: raw.Provider.RequireParameters,
			Sort:              raw.Provider.Sort,
			ZDR:               raw.Provider.ZDR,
			DataCollection:    raw.Provider.DataCollection,
			Quantizations:     raw.Provider.Quantizations,
		}
		if raw.Provider.MaxPrice != nil {
			prefs.MaxPrice = &openai.ProviderMaxPrice{
				Prompt:     raw.Provider.MaxPrice.Prompt,
				Completion: raw.Provider.MaxPrice.Completion,
				Image:      raw.Provider.MaxPrice.Image,
				Request:    raw.Provider.MaxPrice.Request,
			}
		}
		p.Provider = prefs
	}
	return nil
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

	// API key and optional org/project scoping to access the OpenAI service.
	OpenAiApiKey       string
	OpenAiOrganization string `yaml:"openai_organization"`
	OpenAiProject      string `yaml:"openai_project"`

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
	ModelGardenProject    string `yaml:"model_garden_project"`
	ModelGardenRegion     string `yaml:"model_garden_region"`
	ModelGardenAPIVersion string `yaml:"modelgarden_api_version"`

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
	WatsonxSpaceID   string `yaml:"watsonx_space_id"`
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
	EnableRealtime               bool              `yaml:"enable_realtime"`
	RealtimeUpstreamURL          string            `yaml:"realtime_upstream_url"`
	RealtimeAllowedOrigins       []string          `yaml:"realtime_allowed_origins,omitempty"`
	RealtimeHeaders              map[string]string `yaml:"realtime_headers,omitempty"`
	RealtimeAllowPrivateNetworks bool              `yaml:"realtime_allow_private_networks,omitempty" json:"realtime_allow_private_networks,omitempty"`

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

	// Zero-config environment auto-discovery and local inference probing flags.
	AutoDiscover bool `yaml:"auto_discover"`
	DetectLocal  bool `yaml:"detect_local"`

	// CLIProxyAPI-compatible exact/glob model aliases (pattern -> target model).
	ModelAliases map[string]string `yaml:"model_aliases,omitempty"`

	// OpenRouter-compatible named model presets referenced via "@preset/<slug>".
	Presets map[string]*PresetConfig `yaml:"presets,omitempty"`

	// Declarative data-residency / compliance model groups (strict region/tag pinning, default no fallback).
	ResidencyGroups map[string]*ResidencyGroupConfig `yaml:"residency_groups,omitempty"`

	// Async post-response usage/cost callback to the platform that bills the caller.
	UsageCallback *billing.CallbackConfig `yaml:"usage_callback,omitempty"`

	// Proactive operational alerting (multi-caller 4xx bursts, credit exhaustion, failure/latency episodes, balance checks).
	Alerting *alerting.Config `yaml:"alerting,omitempty"`

	// Vertex AI Batch Prediction backend for Anthropic /v1/messages/batches (Claude-on-Vertex & Gemini-on-Vertex via GCS).
	VertexBatch *VertexBatchConfig `yaml:"vertex_batch,omitempty"`

	// Config-defined generic HTTP pass-through routes with auth, stale keep-alive retry, metering, and alerting.
	PassthroughRoutes []PassthroughRouteConfig `yaml:"passthrough_routes,omitempty"`

	// Request headers that name the calling project or tenant, first match wins
	// (an API gateway in front of Ogem sets one). Used for activity and alerts.
	CallerIDHeaders []string `yaml:"caller_id_headers,omitempty"`

	// Extra response headers that carry the request cost in USD, besides
	// X-Ogem-Cost-USD (an API gateway in front of Ogem may bill from one).
	CostResponseHeaders []string `yaml:"cost_response_headers,omitempty"`

	// Extra request headers browsers may send cross-origin, besides Ogem's own.
	CORSExtraHeaders []string `yaml:"cors_extra_headers,omitempty"`

	// Generic OIDC Authorization Code + PKCE S256 browser SSO configuration.
	OIDC *OIDCConfig `yaml:"oidc,omitempty"`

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

	// UIDir optionally points to a built static web UI directory (containing
	// index.html) served at "/" for browser visits. Empty by default.
	UIDir string `yaml:"ui_dir,omitempty"`

	// PublicCatalog optionally allows unauthenticated read-only GET access to
	// non-sensitive discovery endpoints (/v1/models, /v1/providers,
	// /v1/gateway/health) so browser visitors can explore models before signing in.
	// Defaults to false (fail-closed). Inference and private endpoints always require auth.
	PublicCatalog bool `yaml:"public_catalog,omitempty"`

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

	// Optional SQL persistence (SQLite or PostgreSQL) for virtual keys, orgs/teams/users, tenants, spend logs, and hash-chained audit logs.
	Database *store.Config `yaml:"database,omitempty" json:"database,omitempty"`

	// Optional comprehensive monitoring & async telemetry export configuration (Prometheus, Datadog, OTel, Custom, Langfuse, ClickHouse, S3/JSONL).
	Monitoring *monitoring.MonitoringConfig `yaml:"monitoring,omitempty" json:"monitoring,omitempty"`

	// Optional advanced multi-tier / Valkey / Redis / semantic response cache configuration.
	Cache *cache.CacheConfig `yaml:"cache,omitempty" json:"cache,omitempty"`

	// Optional scheduled remote LiteLLM pricing catalog synchronization.
	RemotePricing *cost.RemoteSyncConfig `yaml:"remote_pricing,omitempty" json:"remote_pricing,omitempty"`

	// Optional live GCP Cloud Billing Catalog / Pricing API synchronization for Vertex AI Global/Regional SKU pricing.
	GCPBillingPricing *cost.GCPBillingSyncConfig `yaml:"gcp_billing_pricing,omitempty" json:"gcp_billing_pricing,omitempty"`

	// Declarative CLIProxyAPI-compatible JSON-path request/response payload transformation rules.
	PayloadRules *payload.RulesConfig `yaml:"payload_rules,omitempty" json:"payload_rules,omitempty"`

	// SSE comment keepalives and non-streaming chunked JSON whitespace keepalives.
	Keepalive *protocol.KeepaliveConfig `yaml:"keepalive,omitempty" json:"keepalive,omitempty"`

	// StreamBootstrapBuffering configuration for HTTP-200 overload error detection and failover.
	StreamBootstrap *protocol.BootstrapBufferConfig `yaml:"stream_bootstrap,omitempty" json:"stream_bootstrap,omitempty"`

	// Error-class-aware fallback policy (context_window_fallbacks, content_policy_fallbacks, request_scoped_errors, enable_pre_call_checks).
	Fallbacks *routing.FallbackPolicy `yaml:"fallbacks,omitempty" json:"fallbacks,omitempty"`

	// Optional deferred error-only diagnostics wire spool.
	Diagnostics *diagnostics.SpoolConfig `yaml:"diagnostics,omitempty" json:"diagnostics,omitempty"`

	// Automatic config file hot-reload watcher settings.
	WatchConfig   bool   `yaml:"watch_config,omitempty" json:"watch_config,omitempty"`
	WatchDebounce string `yaml:"watch_debounce,omitempty" json:"watch_debounce,omitempty"`

	// Per-provider multi-account credentials with outbound proxy isolation and routing metadata.
	ProviderCredentials map[string][]provider.CredentialConfig `yaml:"provider_credentials,omitempty" json:"provider_credentials,omitempty"`

	// Selection strategy for multi-account ProviderCredentials pools: "fill_first" (default), "weighted", or "round_robin".
	CredentialStrategy string `yaml:"credential_strategy,omitempty" json:"credential_strategy,omitempty"`

	// Opt-in multi-account consumer subscription OAuth pool (strictly disabled by default).
	OAuthPool *oauthpool.Config `yaml:"oauth_pool,omitempty" json:"oauth_pool,omitempty"`

	// Optional JWT bearer token authentication configuration (HS256 / RS256).
	JWT *auth.JWTConfig `yaml:"jwt,omitempty" json:"jwt,omitempty"`

	// Optional comprehensive enterprise security manager configuration (KMS, encryption, sessions, audit, content filtering).
	Security *security.SecurityConfig `yaml:"security,omitempty" json:"security,omitempty"`

	// Enterprise audit logging, content filtering, and AES-256-GCM field encryption.
	AuditLog      *security.AuditConfig            `yaml:"audit_log,omitempty" json:"audit_log,omitempty"`
	ContentFilter *security.ContentFilteringConfig `yaml:"content_filter,omitempty" json:"content_filter,omitempty"`
	Encryption    *security.EncryptionConfig       `yaml:"encryption,omitempty" json:"encryption,omitempty"`

	// OpenAI WebSocket Responses API proxy (/v1/responses upgrade + /backend-api/codex/responses).
	EnableResponsesWS      bool   `yaml:"enable_responses_ws,omitempty" json:"enable_responses_ws,omitempty"`
	ResponsesWSUpstreamURL string `yaml:"responses_ws_upstream_url,omitempty" json:"responses_ws_upstream_url,omitempty"`

	// Enterprise identity, secret management, MCP, A2A, guardrails, cloud passthrough, and data-plane APIs.
	SCIM              *auth.SCIMConfig            `yaml:"scim,omitempty" json:"scim,omitempty"`
	SAML              *auth.SAMLConfig            `yaml:"saml,omitempty" json:"saml,omitempty"`
	SecretManager     *secrets.Config             `yaml:"secret_manager,omitempty" json:"secret_manager,omitempty"`
	MCPOAuth          *mcp.OAuthConfig            `yaml:"mcp_oauth,omitempty" json:"mcp_oauth,omitempty"`
	MCPEnterprise     *mcp.EnterpriseConfig       `yaml:"mcp_enterprise,omitempty" json:"mcp_enterprise,omitempty"`
	A2A               *A2AConfig                  `yaml:"a2a,omitempty" json:"a2a,omitempty"`
	GuardrailPolicies []GuardrailPolicyConfig     `yaml:"guardrail_policies,omitempty" json:"guardrail_policies,omitempty"`
	CloudPassthrough  *CloudPassthroughConfig     `yaml:"cloud_passthrough,omitempty" json:"cloud_passthrough,omitempty"`
	Videos            *enterpriseapi.VideosConfig `yaml:"videos,omitempty" json:"videos,omitempty"`
	OCR               *enterpriseapi.OCRConfig    `yaml:"ocr,omitempty" json:"ocr,omitempty"`
	Search            *enterpriseapi.SearchConfig `yaml:"search,omitempty" json:"search,omitempty"`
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

	if c.UsageCallback != nil {
		cbCopy := *c.UsageCallback
		cbCopy.APIKey = redact(cbCopy.APIKey)
		if c.UsageCallback.ExtraHeaders != nil {
			redactedHeaders := make(map[string]string, len(c.UsageCallback.ExtraHeaders))
			for k, v := range c.UsageCallback.ExtraHeaders {
				redactedHeaders[k] = redact(v)
			}
			cbCopy.ExtraHeaders = redactedHeaders
		}
		cp.UsageCallback = &cbCopy
	}

	if c.GCPBillingPricing != nil {
		gcpCopy := *c.GCPBillingPricing
		gcpCopy.APIKey = redact(gcpCopy.APIKey)
		cp.GCPBillingPricing = &gcpCopy
	}

	if c.Alerting != nil {
		alCopy := *c.Alerting
		if c.Alerting.WebhookHeaders != nil {
			redactedHeaders := make(map[string]string, len(c.Alerting.WebhookHeaders))
			for k, v := range c.Alerting.WebhookHeaders {
				redactedHeaders[k] = redact(v)
			}
			alCopy.WebhookHeaders = redactedHeaders
		}
		if len(c.Alerting.BalanceChecks) > 0 {
			checks := make([]alerting.BalanceCheckConfig, len(c.Alerting.BalanceChecks))
			for i, bc := range c.Alerting.BalanceChecks {
				bcCopy := bc
				bcCopy.APIKey = redact(bcCopy.APIKey)
				checks[i] = bcCopy
			}
			alCopy.BalanceChecks = checks
		}
		cp.Alerting = &alCopy
	}

	if len(c.PassthroughRoutes) > 0 {
		routes := make([]PassthroughRouteConfig, len(c.PassthroughRoutes))
		for i, r := range c.PassthroughRoutes {
			rCopy := r
			rCopy.APIKey = redact(rCopy.APIKey)
			if r.ExtraHeaders != nil {
				redactedHeaders := make(map[string]string, len(r.ExtraHeaders))
				for k, v := range r.ExtraHeaders {
					redactedHeaders[k] = redact(v)
				}
				rCopy.ExtraHeaders = redactedHeaders
			}
			routes[i] = rCopy
		}
		cp.PassthroughRoutes = routes
	}

	if c.OIDC != nil {
		oidcCopy := *c.OIDC
		oidcCopy.ClientSecret = redact(oidcCopy.ClientSecret)
		oidcCopy.SessionSecret = redact(oidcCopy.SessionSecret)
		if c.OIDC.Scopes != nil {
			oidcCopy.Scopes = append([]string(nil), c.OIDC.Scopes...)
		}
		if c.OIDC.AllowedOrgs != nil {
			oidcCopy.AllowedOrgs = append([]string(nil), c.OIDC.AllowedOrgs...)
		}
		if c.OIDC.AllowedDomains != nil {
			oidcCopy.AllowedDomains = append([]string(nil), c.OIDC.AllowedDomains...)
		}
		if c.OIDC.GroupRoleMapping != nil {
			mCopy := make(map[string]string, len(c.OIDC.GroupRoleMapping))
			for k, v := range c.OIDC.GroupRoleMapping {
				mCopy[k] = v
			}
			oidcCopy.GroupRoleMapping = mCopy
		}
		if c.OIDC.AdminEmails != nil {
			oidcCopy.AdminEmails = append([]string(nil), c.OIDC.AdminEmails...)
		}
		cp.OIDC = &oidcCopy
	}

	if c.Database != nil {
		dbCopy := *c.Database
		dbCopy.DSN = redactDSN(dbCopy.DSN)
		cp.Database = &dbCopy
	}

	if c.Monitoring != nil {
		monCopy := *c.Monitoring
		if c.Monitoring.Prometheus != nil {
			pCopy := *c.Monitoring.Prometheus
			monCopy.Prometheus = &pCopy
		}
		if c.Monitoring.Datadog != nil {
			ddCopy := *c.Monitoring.Datadog
			ddCopy.APIKey = redact(ddCopy.APIKey)
			ddCopy.AppKey = redact(ddCopy.AppKey)
			if c.Monitoring.Datadog.Tags != nil {
				ddCopy.Tags = append([]string(nil), c.Monitoring.Datadog.Tags...)
			}
			monCopy.Datadog = &ddCopy
		}
		if c.Monitoring.OpenTelemetry != nil {
			otCopy := *c.Monitoring.OpenTelemetry
			otCopy.Headers = redactStringMap(c.Monitoring.OpenTelemetry.Headers, redact)
			monCopy.OpenTelemetry = &otCopy
		}
		if c.Monitoring.CustomEndpoint != nil {
			ceCopy := *c.Monitoring.CustomEndpoint
			ceCopy.Headers = redactStringMap(c.Monitoring.CustomEndpoint.Headers, redact)
			monCopy.CustomEndpoint = &ceCopy
		}
		if c.Monitoring.Langfuse != nil {
			lfCopy := *c.Monitoring.Langfuse
			lfCopy.PublicKey = redact(lfCopy.PublicKey)
			lfCopy.SecretKey = redact(lfCopy.SecretKey)
			lfCopy.Headers = redactStringMap(c.Monitoring.Langfuse.Headers, redact)
			monCopy.Langfuse = &lfCopy
		}
		if c.Monitoring.ClickHouse != nil {
			chCopy := *c.Monitoring.ClickHouse
			chCopy.Password = redact(chCopy.Password)
			chCopy.Headers = redactStringMap(c.Monitoring.ClickHouse.Headers, redact)
			monCopy.ClickHouse = &chCopy
		}
		if c.Monitoring.S3JSONL != nil {
			s3Copy := *c.Monitoring.S3JSONL
			s3Copy.AccessKeyID = redact(s3Copy.AccessKeyID)
			s3Copy.SecretAccessKey = redact(s3Copy.SecretAccessKey)
			s3Copy.SessionToken = redact(s3Copy.SessionToken)
			s3Copy.BearerToken = redact(s3Copy.BearerToken)
			s3Copy.Headers = redactStringMap(c.Monitoring.S3JSONL.Headers, redact)
			monCopy.S3JSONL = &s3Copy
		}
		cp.Monitoring = &monCopy
	}

	if c.Cache != nil {
		cacheCopy := *c.Cache
		if c.Cache.RedisConfig != nil {
			rCopy := *c.Cache.RedisConfig
			rCopy.Password = redact(rCopy.Password)
			rCopy.Address = redactURLCredentials(rCopy.Address)
			cacheCopy.RedisConfig = &rCopy
		}
		cp.Cache = &cacheCopy
	}

	if c.ProviderCredentials != nil {
		redactedCreds := make(map[string][]provider.CredentialConfig, len(c.ProviderCredentials))
		for providerName, creds := range c.ProviderCredentials {
			cloned := make([]provider.CredentialConfig, len(creds))
			for i, cred := range creds {
				cCopy := cred.Clone()
				cCopy.APIKey = redact(cCopy.APIKey)
				cCopy.ProxyURL = redact(cCopy.ProxyURL)
				cCopy.Headers = redactStringMap(cCopy.Headers, redact)
				cloned[i] = cCopy
			}
			redactedCreds[providerName] = cloned
		}
		cp.ProviderCredentials = redactedCreds
	}

	if c.OAuthPool != nil {
		opCopy := *c.OAuthPool
		opCopy.EncryptionKey = redact(opCopy.EncryptionKey)
		if c.OAuthPool.Providers != nil {
			provs := make(map[oauthpool.ProviderType]oauthpool.ProviderOAuthConfig, len(c.OAuthPool.Providers))
			for pType, pCfg := range c.OAuthPool.Providers {
				pCopy := pCfg
				pCopy.ClientSecret = redact(pCopy.ClientSecret)
				pCopy.ProxyURL = redact(pCopy.ProxyURL)
				pCopy.ExtraHeaders = redactStringMap(pCfg.ExtraHeaders, redact)
				provs[pType] = pCopy
			}
			opCopy.Providers = provs
		}
		cp.OAuthPool = &opCopy
	}

	if c.JWT != nil {
		jwtCopy := *c.JWT
		jwtCopy.SecretKey = redact(jwtCopy.SecretKey)
		jwtCopy.PrivateKey = redact(jwtCopy.PrivateKey)
		if jwtCopy.SigningKey != nil {
			jwtCopy.SigningKey = "[REDACTED]"
		}
		cp.JWT = &jwtCopy
	}

	if c.Security != nil {
		secCopy := *c.Security
		secCopy.AuditLogging = redactAuditConfig(c.Security.AuditLogging, redact)
		secCopy.ContentFiltering = redactContentFilterConfig(c.Security.ContentFiltering, redact)
		secCopy.Encryption = redactEncryptionConfig(c.Security.Encryption, redact)
		cp.Security = &secCopy
	}

	cp.AuditLog = redactAuditConfig(c.AuditLog, redact)
	cp.ContentFilter = redactContentFilterConfig(c.ContentFilter, redact)
	cp.Encryption = redactEncryptionConfig(c.Encryption, redact)

	redactEnterpriseConfig(c, &cp, redact)

	return cp
}

func redactAuditConfig(src *security.AuditConfig, redact func(string) string) *security.AuditConfig {
	if src == nil {
		return nil
	}
	alCopy := *src
	if src.Destinations != nil {
		dests := make([]security.AuditDestination, len(src.Destinations))
		for i, d := range src.Destinations {
			dCopy := d
			dCopy.Headers = redactStringMap(d.Headers, redact)
			dCopy.Options = redactAuditOptions(d.Options, redact)
			dests[i] = dCopy
		}
		alCopy.Destinations = dests
	}
	return &alCopy
}

func redactContentFilterConfig(src *security.ContentFilteringConfig, redact func(string) string) *security.ContentFilteringConfig {
	if src == nil {
		return nil
	}
	cfCopy := *src
	if src.ModerationAPI != nil {
		modCopy := *src.ModerationAPI
		modCopy.APIKey = redact(modCopy.APIKey)
		cfCopy.ModerationAPI = &modCopy
	}
	return &cfCopy
}

func redactEncryptionConfig(src *security.EncryptionConfig, redact func(string) string) *security.EncryptionConfig {
	if src == nil {
		return nil
	}
	encCopy := *src
	encCopy.Key = redact(encCopy.Key)
	if src.KMS != nil {
		kmsCopy := *src.KMS
		kmsCopy.Credentials = redactStringMap(src.KMS.Credentials, redact)
		encCopy.KMS = &kmsCopy
	}
	return &encCopy
}

func redactAuditOptions(src map[string]string, redact func(string) string) map[string]string {
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		lower := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(lower, "api_key") ||
			strings.Contains(lower, "apikey") ||
			strings.Contains(lower, "password") ||
			strings.Contains(lower, "token") ||
			strings.Contains(lower, "secret") {
			out[k] = redact(v)
		} else {
			out[k] = v
		}
	}
	return out
}

var dsnKVPasswordRe = regexp.MustCompile(`(?i)\b(password|pass|pwd)\s*=\s*(?:'[^']*'|"[^"]*"|\S+)`)

func redactStringMap(src map[string]string, redact func(string) string) map[string]string {
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = redact(v)
	}
	return out
}

func redactURLCredentials(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.Contains(trimmed, "://") {
		return raw
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.User == nil {
		return raw
	}
	if _, hasPass := parsed.User.Password(); hasPass {
		parsed.User = url.UserPassword(parsed.User.Username(), "REDACTED")
	} else {
		parsed.User = url.User("REDACTED")
	}
	return parsed.String()
}

func redactDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if parsed, err := url.Parse(trimmed); err == nil && parsed.User != nil {
			if _, hasPass := parsed.User.Password(); hasPass {
				parsed.User = url.UserPassword(parsed.User.Username(), "REDACTED")
			} else {
				parsed.User = url.User("REDACTED")
			}
			// Also scrub password query parameters if any.
			if q := parsed.Query(); q.Has("password") {
				q.Set("password", "REDACTED")
				parsed.RawQuery = q.Encode()
			}
			return parsed.String()
		}
	}
	if dsnKVPasswordRe.MatchString(trimmed) {
		return dsnKVPasswordRe.ReplaceAllString(trimmed, "$1=[REDACTED]")
	}
	return dsn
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
		CredentialStrategy:       defaultCredentialStrategy,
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
	if strings.TrimSpace(os.Getenv("AUTO_DISCOVER")) != "" {
		config.AutoDiscover = env.OptionalBoolVariable("AUTO_DISCOVER", config.AutoDiscover)
	}
	if strings.TrimSpace(os.Getenv("DETECT_LOCAL")) != "" {
		config.DetectLocal = env.OptionalBoolVariable("DETECT_LOCAL", config.DetectLocal)
	}
	config.GoogleCloudProject = env.OptionalStringVariable("GOOGLE_CLOUD_PROJECT", config.GoogleCloudProject)

	// OpenAI organization and project scoping environment overrides.
	config.OpenAiOrganization = firstNonEmptyEnv(config.OpenAiOrganization, "OPENAI_ORG_ID", "OPENAI_ORGANIZATION")
	config.OpenAiProject = firstNonEmptyEnv(config.OpenAiProject, "OPENAI_PROJECT_ID", "OPENAI_PROJECT")

	// Azure OpenAI non-key environment overrides.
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

	// HuggingFace non-key environment overrides.
	config.HuggingFaceBaseUrl = env.OptionalStringVariable("HUGGINGFACE_BASE_URL", config.HuggingFaceBaseUrl)

	// Vertex AI Model Garden environment overrides.
	config.ModelGardenProject = env.OptionalStringVariable("MODEL_GARDEN_PROJECT", config.ModelGardenProject)
	config.ModelGardenRegion = env.OptionalStringVariable("MODEL_GARDEN_REGION", config.ModelGardenRegion)
	config.ModelGardenAPIVersion = env.OptionalStringVariable("MODELGARDEN_API_VERSION", config.ModelGardenAPIVersion)

	// ElevenLabs non-key environment overrides.
	config.ElevenLabsBaseUrl = env.OptionalStringVariable("ELEVENLABS_BASE_URL", config.ElevenLabsBaseUrl)

	// Deepgram non-key environment overrides.
	config.DeepgramBaseUrl = env.OptionalStringVariable("DEEPGRAM_BASE_URL", config.DeepgramBaseUrl)

	// Black Forest Labs (BFL) non-key environment overrides.
	config.BflBaseUrl = env.OptionalStringVariable("BFL_BASE_URL", config.BflBaseUrl)

	// IBM watsonx.ai non-key environment overrides.
	config.WatsonxProjectID = env.OptionalStringVariable("WATSONX_PROJECT_ID", config.WatsonxProjectID)
	config.WatsonxSpaceID = env.OptionalStringVariable("WATSONX_SPACE_ID", config.WatsonxSpaceID)
	config.WatsonxBaseUrl = env.OptionalStringVariable("WATSONX_BASE_URL", config.WatsonxBaseUrl)
	config.WatsonxIAMUrl = env.OptionalStringVariable("WATSONX_IAM_URL", config.WatsonxIAMUrl)

	// Image downloader policy environment overrides.
	config.ImageTimeout = env.OptionalStringVariable("IMAGE_TIMEOUT", config.ImageTimeout)
	config.ImageCacheTTL = env.OptionalStringVariable("IMAGE_CACHE_TTL", config.ImageCacheTTL)

	// Normalize YAML provider maps and apply universal multi-account & compat env overrides.
	normalizeProviderMaps(&config)
	applyNativeAPIKeyEnvOverrides(&config)
	applyCompatProviderEnvOverrides(&config)

	// WebSocket Realtime API proxy environment overrides.
	config.EnableRealtime = env.OptionalBoolVariable("ENABLE_REALTIME", config.EnableRealtime)
	config.RealtimeUpstreamURL = env.OptionalStringVariable("REALTIME_UPSTREAM_URL", config.RealtimeUpstreamURL)
	if rtOriginsEnv := env.OptionalStringVariable("REALTIME_ALLOWED_ORIGINS", ""); rtOriginsEnv != "" {
		config.RealtimeAllowedOrigins = splitTrimmedCSV(rtOriginsEnv)
	}
	config.RealtimeAllowPrivateNetworks = env.OptionalBoolVariable("REALTIME_ALLOW_PRIVATE_NETWORKS", config.RealtimeAllowPrivateNetworks)
	config.RealtimeAllowPrivateNetworks = env.OptionalBoolVariable("OGEM_REALTIME_ALLOW_PRIVATE_NETWORKS", config.RealtimeAllowPrivateNetworks)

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

	// Optional usage callback, operational alerting, Vertex batch, pass-through and header env overrides.
	applyIntegrationEnvOverrides(&config)
	applyOIDCEnvOverrides(&config)
	applyEnterpriseEnvOverrides(&config)

	normalizedStrat, err := normalizeCredentialStrategyName(config.CredentialStrategy)
	if err != nil {
		return nil, err
	}
	config.CredentialStrategy = normalizedStrat

	if originsEnv := env.OptionalStringVariable("CORS_ALLOWED_ORIGINS", ""); originsEnv != "" {
		config.AllowedOrigins = splitTrimmedCSV(originsEnv)
	}
	if uiDirEnv := strings.TrimSpace(env.OptionalStringVariable("OGEM_UI_DIR", "")); uiDirEnv != "" {
		config.UIDir = uiDirEnv
	}
	config.PublicCatalog = env.OptionalBoolVariable("OGEM_PUBLIC_CATALOG", config.PublicCatalog)

	return &config, nil
}

func applyIntegrationEnvOverrides(cfg *Config) {
	// Usage callback (OGEM_USAGE_CALLBACK_URL, OGEM_USAGE_CALLBACK_API_KEY, OGEM_USAGE_CALLBACK_METADATA_HEADER).
	cbURL := firstNonEmptyEnv("", "OGEM_USAGE_CALLBACK_URL")
	cbKey := firstNonEmptyEnv("", "OGEM_USAGE_CALLBACK_API_KEY")
	cbHeader := firstNonEmptyEnv("", "OGEM_USAGE_CALLBACK_METADATA_HEADER")
	if cbHeader != "" {
		if cfg.UsageCallback == nil {
			cfg.UsageCallback = &billing.CallbackConfig{}
		}
		cfg.UsageCallback.MetadataHeader = cbHeader
	}
	if cbURL != "" || cbKey != "" {
		if cfg.UsageCallback == nil {
			cfg.UsageCallback = &billing.CallbackConfig{}
		}
		if cbURL != "" {
			cfg.UsageCallback.URL = cbURL
			cfg.UsageCallback.Enabled = true
		}
		if cbKey != "" {
			cfg.UsageCallback.APIKey = cbKey
		}
	}

	// Proactive operational alerting webhook (OGEM_ALERT_WEBHOOK_URL or SLACK_WEBHOOK_URL).
	alertURL := firstNonEmptyEnv("", "OGEM_ALERT_WEBHOOK_URL", "SLACK_WEBHOOK_URL")
	if alertURL != "" {
		if cfg.Alerting == nil {
			d := alerting.DefaultConfig()
			cfg.Alerting = &d
		}
		cfg.Alerting.WebhookURL = alertURL
		cfg.Alerting.Enabled = true
	}

	// Vertex AI Message Batches via GCS (OGEM_VERTEX_BATCH_BUCKET).
	vbBucket := firstNonEmptyEnv("", "OGEM_VERTEX_BATCH_BUCKET")
	vbRegion := firstNonEmptyEnv("", "OGEM_VERTEX_BATCH_REGION")
	vbGeminiRegion := firstNonEmptyEnv("", "OGEM_VERTEX_BATCH_GEMINI_REGION")
	if vbBucket != "" || vbRegion != "" || vbGeminiRegion != "" {
		if cfg.VertexBatch == nil {
			cfg.VertexBatch = &VertexBatchConfig{}
		}
		if vbBucket != "" {
			cfg.VertexBatch.Bucket = vbBucket
			cfg.VertexBatch.Enabled = true
		}
		if vbRegion != "" {
			cfg.VertexBatch.Region = vbRegion
		}
		if vbGeminiRegion != "" {
			cfg.VertexBatch.GeminiRegion = vbGeminiRegion
		}
	}
	if cfg.VertexBatch != nil && strings.TrimSpace(cfg.VertexBatch.Project) == "" && strings.TrimSpace(cfg.GoogleCloudProject) != "" {
		cfg.VertexBatch.Project = cfg.GoogleCloudProject
	}

	// Live GCP Cloud Billing SKU / Regional multiplier sync for Vertex AI.
	gcpSyncEnabledRaw := strings.TrimSpace(os.Getenv("OGEM_GCP_BILLING_SYNC_ENABLED"))
	gcpSyncMode := firstNonEmptyEnv("", "OGEM_GCP_BILLING_SYNC_MODE")
	gcpBillingAcct := firstNonEmptyEnv("", "OGEM_GCP_BILLING_ACCOUNT")
	gcpQuotaProj := firstNonEmptyEnv("", "OGEM_GCP_BILLING_QUOTA_PROJECT")
	gcpBillingKey := firstNonEmptyEnv("", "OGEM_GCP_BILLING_API_KEY")
	gcpSyncInterval := firstNonEmptyEnv("", "OGEM_GCP_BILLING_SYNC_INTERVAL")
	gcpRegionalMult := firstNonEmptyEnv("", "OGEM_VERTEX_REGIONAL_MULTIPLIER")
	if gcpSyncEnabledRaw != "" || gcpSyncMode != "" || gcpBillingAcct != "" || gcpQuotaProj != "" || gcpBillingKey != "" || gcpSyncInterval != "" || gcpRegionalMult != "" {
		if cfg.GCPBillingPricing == nil {
			def := cost.DefaultGCPBillingSyncConfig()
			cfg.GCPBillingPricing = &def
		}
		if gcpSyncEnabledRaw != "" {
			cfg.GCPBillingPricing.Enabled = env.OptionalBoolVariable("OGEM_GCP_BILLING_SYNC_ENABLED", cfg.GCPBillingPricing.Enabled)
		} else {
			cfg.GCPBillingPricing.Enabled = true
		}
		if gcpSyncMode != "" {
			cfg.GCPBillingPricing.Mode = gcpSyncMode
		}
		if gcpBillingAcct != "" {
			cfg.GCPBillingPricing.BillingAccount = gcpBillingAcct
		}
		if gcpQuotaProj != "" {
			cfg.GCPBillingPricing.QuotaProject = gcpQuotaProj
		}
		if gcpBillingKey != "" {
			cfg.GCPBillingPricing.APIKey = gcpBillingKey
		}
		if gcpSyncInterval != "" {
			if d, err := time.ParseDuration(gcpSyncInterval); err == nil && d > 0 {
				cfg.GCPBillingPricing.Interval = d
			}
		}
		if gcpRegionalMult != "" {
			if f, err := strconv.ParseFloat(gcpRegionalMult, 64); err == nil && f >= 0.5 && f <= 5.0 {
				cfg.GCPBillingPricing.FallbackRegionalMultiplier = f
			}
		}
	}
	if cfg.GCPBillingPricing != nil && cfg.GCPBillingPricing.Enabled && strings.TrimSpace(cfg.GCPBillingPricing.QuotaProject) == "" && strings.TrimSpace(cfg.GoogleCloudProject) != "" {
		cfg.GCPBillingPricing.QuotaProject = cfg.GoogleCloudProject
	}

	// Resolve pass-through APIKeyEnv secrets from environment.
	for i := range cfg.PassthroughRoutes {
		envName := strings.TrimSpace(cfg.PassthroughRoutes[i].APIKeyEnv)
		if envName != "" {
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				cfg.PassthroughRoutes[i].APIKey = val
			}
		}
	}

	// Header names (comma separated).
	if v := splitCSVEnv("OGEM_CALLER_ID_HEADERS"); len(v) > 0 {
		cfg.CallerIDHeaders = v
	}
	if v := splitCSVEnv("OGEM_COST_RESPONSE_HEADERS"); len(v) > 0 {
		cfg.CostResponseHeaders = v
	}
	if v := splitCSVEnv("OGEM_CORS_EXTRA_HEADERS"); len(v) > 0 {
		cfg.CORSExtraHeaders = v
	}
}

// splitCSVEnv is the trimmed, non-empty comma-separated values of an env var.
func splitCSVEnv(name string) []string {
	var out []string
	for _, part := range strings.Split(os.Getenv(name), ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func applyOIDCEnvOverrides(cfg *Config) {
	issuer := firstNonEmptyEnv("", "OGEM_OIDC_ISSUER")
	clientID := firstNonEmptyEnv("", "OGEM_OIDC_CLIENT_ID")
	clientSecret := firstNonEmptyEnv("", "OGEM_OIDC_CLIENT_SECRET")
	redirectURL := firstNonEmptyEnv("", "OGEM_OIDC_REDIRECT_URL")
	scopesEnv := firstNonEmptyEnv("", "OGEM_OIDC_SCOPES")
	allowedOrgsEnv := firstNonEmptyEnv("", "OGEM_OIDC_ALLOWED_ORGS")
	allowedDomainsEnv := firstNonEmptyEnv("", "OGEM_OIDC_ALLOWED_DOMAINS")
	adminEmailsEnv := firstNonEmptyEnv("", "OGEM_OIDC_ADMIN_EMAILS")
	sessionSecret := firstNonEmptyEnv("", "OGEM_SESSION_SECRET")
	sessionTTL := firstNonEmptyEnv("", "OGEM_SESSION_TTL")
	providerName := firstNonEmptyEnv("", "OGEM_OIDC_PROVIDER_NAME")
	discoveryURL := firstNonEmptyEnv("", "OGEM_OIDC_DISCOVERY_URL")
	enabledRaw := strings.TrimSpace(os.Getenv("OGEM_OIDC_ENABLED"))

	hasAnyEnv := issuer != "" || clientID != "" || clientSecret != "" || redirectURL != "" ||
		scopesEnv != "" || allowedOrgsEnv != "" || allowedDomainsEnv != "" ||
		adminEmailsEnv != "" || sessionSecret != "" || sessionTTL != "" ||
		providerName != "" || discoveryURL != "" || enabledRaw != ""

	if cfg.OIDC == nil {
		if !hasAnyEnv {
			return
		}
		cfg.OIDC = &OIDCConfig{}
	}

	if issuer != "" {
		cfg.OIDC.Issuer = issuer
	}
	if clientID != "" {
		cfg.OIDC.ClientID = clientID
	}
	if clientSecret != "" {
		cfg.OIDC.ClientSecret = clientSecret
	}
	if redirectURL != "" {
		cfg.OIDC.RedirectURL = redirectURL
	}
	if scopesEnv != "" {
		if strings.Contains(scopesEnv, ",") {
			cfg.OIDC.Scopes = splitTrimmedCSV(scopesEnv)
		} else {
			cfg.OIDC.Scopes = strings.Fields(scopesEnv)
		}
	}
	if allowedOrgsEnv != "" {
		cfg.OIDC.AllowedOrgs = splitTrimmedCSV(allowedOrgsEnv)
	}
	if allowedDomainsEnv != "" {
		cfg.OIDC.AllowedDomains = splitTrimmedCSV(allowedDomainsEnv)
	}
	if adminEmailsEnv != "" {
		cfg.OIDC.AdminEmails = splitTrimmedCSV(adminEmailsEnv)
	}
	if sessionSecret != "" {
		cfg.OIDC.SessionSecret = sessionSecret
	}
	if sessionTTL != "" {
		cfg.OIDC.SessionTTL = sessionTTL
	}
	if providerName != "" {
		cfg.OIDC.ProviderName = providerName
	}
	if discoveryURL != "" {
		cfg.OIDC.DiscoveryURL = discoveryURL
	}

	if len(cfg.OIDC.Scopes) == 0 {
		cfg.OIDC.Scopes = []string{"openid", "email", "profile"}
	}
	if strings.TrimSpace(cfg.OIDC.SessionTTL) == "" {
		cfg.OIDC.SessionTTL = defaultOIDCSessionTTL
	}
	if strings.TrimSpace(cfg.OIDC.ProviderName) == "" {
		cfg.OIDC.ProviderName = defaultOIDCProviderName
	}

	if enabledRaw != "" {
		cfg.OIDC.Enabled = env.OptionalBoolVariable("OGEM_OIDC_ENABLED", cfg.OIDC.Enabled)
	} else if !cfg.OIDC.Enabled &&
		strings.TrimSpace(cfg.OIDC.Issuer) != "" &&
		strings.TrimSpace(cfg.OIDC.ClientID) != "" &&
		strings.TrimSpace(cfg.OIDC.RedirectURL) != "" &&
		strings.TrimSpace(cfg.OIDC.SessionSecret) != "" {
		cfg.OIDC.Enabled = true
	}
}

func applyEnterpriseEnvOverrides(cfg *Config) {
	// SQL database persistence overrides.
	dbDriver := firstNonEmptyEnv("", "OGEM_DATABASE_DRIVER")
	dbDSN := firstNonEmptyEnv("", "OGEM_DATABASE_DSN")
	if dbDriver != "" || dbDSN != "" {
		if cfg.Database == nil {
			cfg.Database = &store.Config{}
		}
		if dbDriver != "" {
			cfg.Database.Driver = dbDriver
		}
		if dbDSN != "" {
			cfg.Database.DSN = dbDSN
		}
	}

	// Watch config & WebSocket Responses API overrides.
	if strings.TrimSpace(os.Getenv("OGEM_WATCH_CONFIG")) != "" {
		cfg.WatchConfig = env.OptionalBoolVariable("OGEM_WATCH_CONFIG", cfg.WatchConfig)
	}
	if watchDebounce := firstNonEmptyEnv("", "OGEM_WATCH_DEBOUNCE"); watchDebounce != "" {
		cfg.WatchDebounce = watchDebounce
	}
	if strings.TrimSpace(os.Getenv("ENABLE_RESPONSES_WS")) != "" {
		cfg.EnableResponsesWS = env.OptionalBoolVariable("ENABLE_RESPONSES_WS", cfg.EnableResponsesWS)
	} else if strings.TrimSpace(os.Getenv("OGEM_ENABLE_RESPONSES_WS")) != "" {
		cfg.EnableResponsesWS = env.OptionalBoolVariable("OGEM_ENABLE_RESPONSES_WS", cfg.EnableResponsesWS)
	}
	if wsURL := firstNonEmptyEnv("", "RESPONSES_WS_UPSTREAM_URL", "OGEM_RESPONSES_WS_UPSTREAM_URL"); wsURL != "" {
		cfg.ResponsesWSUpstreamURL = wsURL
	}
	if strategy := firstNonEmptyEnv("", "OGEM_CREDENTIAL_STRATEGY"); strategy != "" {
		cfg.CredentialStrategy = strategy
	}

	// Resolve OAuthPool secret material strictly from env vars when configured.
	if cfg.OAuthPool != nil {
		if strings.TrimSpace(cfg.OAuthPool.EncryptionKey) == "" {
			envName := strings.TrimSpace(cfg.OAuthPool.EncryptionKeyEnv)
			if envName == "" {
				envName = "OGEM_OAUTH_POOL_ENCRYPTION_KEY"
			}
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				cfg.OAuthPool.EncryptionKey = val
			}
		}
		for pType, pCfg := range cfg.OAuthPool.Providers {
			if strings.TrimSpace(pCfg.ClientSecret) == "" && strings.TrimSpace(pCfg.ClientSecretEnv) != "" {
				if val := strings.TrimSpace(os.Getenv(strings.TrimSpace(pCfg.ClientSecretEnv))); val != "" {
					pCfg.ClientSecret = val
					cfg.OAuthPool.Providers[pType] = pCfg
				}
			}
		}
	}

	// Normalize ProviderCredentials map keys to lowercase.
	if len(cfg.ProviderCredentials) > 0 {
		normalized := make(map[string][]provider.CredentialConfig, len(cfg.ProviderCredentials))
		for k, creds := range cfg.ProviderCredentials {
			name := strings.ToLower(strings.TrimSpace(k))
			if name == "" || len(creds) == 0 {
				continue
			}
			normalized[name] = creds
		}
		cfg.ProviderCredentials = normalized
	}

	applyEnterpriseFeatureEnvOverrides(cfg)
}

func normalizeCredentialStrategyName(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "fill_first", "fill-first":
		return string(provider.CredentialStrategyFillFirst), nil
	case "weighted":
		return string(provider.CredentialStrategyWeighted), nil
	case "round_robin", "round-robin":
		return string(provider.CredentialStrategyRoundRobin), nil
	default:
		return "", fmt.Errorf("invalid credential_strategy %q (expected fill_first, weighted, or round_robin)", raw)
	}
}

func firstNonEmptyEnv(fallback string, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return fallback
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

func dedupeNonEmptyKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func normalizeProviderMaps(cfg *Config) {
	if len(cfg.ProviderAPIKeys) > 0 {
		normalized := make(map[string][]string, len(cfg.ProviderAPIKeys))
		for k, vals := range cfg.ProviderAPIKeys {
			name := strings.ToLower(strings.TrimSpace(k))
			if name == "" {
				continue
			}
			cleaned := dedupeNonEmptyKeys(vals)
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
}

type nativeAPIKeyBinding struct {
	provider  string
	singleEnv string
	multiEnv  string
	target    *string
}

// applyNativeAPIKeyEnvOverrides supports universal multi-account key parsing via
// comma-separated <PROVIDER>_API_KEYS and comma-separated <PROVIDER>_API_KEY
// across all native API-key providers, populating ProviderAPIKeys[provider]
// alongside the primary single-key field.
func applyNativeAPIKeyEnvOverrides(cfg *Config) {
	bindings := []nativeAPIKeyBinding{
		{provider: "openai", singleEnv: "OPENAI_API_KEY", multiEnv: "OPENAI_API_KEYS", target: &cfg.OpenAiApiKey},
		{provider: "claude", singleEnv: "CLAUDE_API_KEY", multiEnv: "CLAUDE_API_KEYS", target: &cfg.ClaudeApiKey},
		{provider: "studio", singleEnv: "GENAI_STUDIO_API_KEY", multiEnv: "GENAI_STUDIO_API_KEYS", target: &cfg.GenaiStudioApiKey},
		{provider: "cohere", singleEnv: "COHERE_API_KEY", multiEnv: "COHERE_API_KEYS", target: &cfg.CohereApiKey},
		{provider: "groq", singleEnv: "GROQ_API_KEY", multiEnv: "GROQ_API_KEYS", target: &cfg.GroqApiKey},
		{provider: "mistral", singleEnv: "MISTRAL_API_KEY", multiEnv: "MISTRAL_API_KEYS", target: &cfg.MistralApiKey},
		{provider: "xai", singleEnv: "XAI_API_KEY", multiEnv: "XAI_API_KEYS", target: &cfg.XAIApiKey},
		{provider: "openrouter", singleEnv: "OPENROUTER_API_KEY", multiEnv: "OPENROUTER_API_KEYS", target: &cfg.OpenRouterApiKey},
		{provider: "huggingface", singleEnv: "HUGGINGFACE_API_KEY", multiEnv: "HUGGINGFACE_API_KEYS", target: &cfg.HuggingFaceApiKey},
		{provider: "elevenlabs", singleEnv: "ELEVENLABS_API_KEY", multiEnv: "ELEVENLABS_API_KEYS", target: &cfg.ElevenLabsApiKey},
		{provider: "deepgram", singleEnv: "DEEPGRAM_API_KEY", multiEnv: "DEEPGRAM_API_KEYS", target: &cfg.DeepgramApiKey},
		{provider: "bfl", singleEnv: "BFL_API_KEY", multiEnv: "BFL_API_KEYS", target: &cfg.BflApiKey},
		{provider: "azure", singleEnv: "AZURE_OPENAI_API_KEY", multiEnv: "AZURE_OPENAI_API_KEYS", target: &cfg.AzureApiKey},
		{provider: "watsonx", singleEnv: "WATSONX_API_KEY", multiEnv: "WATSONX_API_KEYS", target: &cfg.WatsonxApiKey},
	}

	for _, b := range bindings {
		if multiRaw := strings.TrimSpace(os.Getenv(b.multiEnv)); multiRaw != "" {
			if keys := dedupeNonEmptyKeys(splitTrimmedCSV(multiRaw)); len(keys) > 0 {
				*b.target = keys[0]
				setProviderAPIKeys(cfg, b.provider, keys)
				continue
			}
		}

		if singleRaw := strings.TrimSpace(os.Getenv(b.singleEnv)); singleRaw != "" {
			if keys := dedupeNonEmptyKeys(splitTrimmedCSV(singleRaw)); len(keys) > 0 {
				*b.target = keys[0]
				setProviderAPIKeys(cfg, b.provider, keys)
				continue
			}
		}

		if yamlKeys := dedupeNonEmptyKeys(cfg.ProviderAPIKeys[b.provider]); len(yamlKeys) > 0 {
			setProviderAPIKeys(cfg, b.provider, yamlKeys)
			if strings.TrimSpace(*b.target) == "" {
				*b.target = yamlKeys[0]
			}
		} else if existing := strings.TrimSpace(*b.target); existing != "" {
			if keys := dedupeNonEmptyKeys(splitTrimmedCSV(existing)); len(keys) > 0 {
				*b.target = keys[0]
				setProviderAPIKeys(cfg, b.provider, keys)
			}
		}
	}
}

func applyCompatProviderEnvOverrides(cfg *Config) {
	for _, preset := range compat.AllPresets() {
		envPrefix := strings.ToUpper(preset.Name)
		multiRaw := strings.TrimSpace(os.Getenv(envPrefix + "_API_KEYS"))
		if multiRaw == "" && strings.HasSuffix(preset.EnvAPIKey, "_API_KEY") {
			altMulti := preset.EnvAPIKey + "S"
			if altMulti != envPrefix+"_API_KEYS" {
				multiRaw = strings.TrimSpace(os.Getenv(altMulti))
			}
		}
		if multiRaw != "" {
			if keys := dedupeNonEmptyKeys(splitTrimmedCSV(multiRaw)); len(keys) > 0 {
				setProviderAPIKeys(cfg, preset.Name, keys)
			}
		} else if singleRaw := strings.TrimSpace(os.Getenv(preset.EnvAPIKey)); singleRaw != "" {
			if keys := dedupeNonEmptyKeys(splitTrimmedCSV(singleRaw)); len(keys) > 0 {
				setProviderAPIKeys(cfg, preset.Name, keys)
			}
		}

		if baseURL := strings.TrimSpace(os.Getenv(preset.EnvBaseURL)); baseURL != "" {
			setProviderBaseURL(cfg, preset.Name, baseURL)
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
