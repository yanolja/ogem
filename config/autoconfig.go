package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
)

const (
	defaultLocalProbeTimeout = 250 * time.Millisecond
	maxLocalProbeBytes       = 2 << 20 // 2 MiB
	maxFallbacksPerModel     = 3

	defaultPresetRPM = 1_000
	defaultPresetTPM = 5_000_000
	defaultLocalRPM  = 120
	defaultLocalTPM  = 1_000_000
)

// DetectedProvider summarizes a provider discovered during zero-config startup.
// EnvVar records only the environment variable name (or "local_probe") and
// NEVER stores raw API keys or secrets.
type DetectedProvider struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"` // "native" | "preset" | "local"
	Region       string   `json:"region"`
	AccountCount int      `json:"account_count"`
	Models       []string `json:"models"`
	EnvVar       string   `json:"env_var"`
}

// AutoDiscoverOptions configures DiscoverConfig behavior.
type AutoDiscoverOptions struct {
	// LookupEnv resolves environment variable values. Defaults to os.Getenv.
	LookupEnv func(string) string

	// DetectLocal enables concurrent probing of local inference engines
	// (ollama, lmstudio, vllm, sglang) within LocalProbeTimeout.
	DetectLocal bool

	// LocalProbeTimeout bounds all parallel local probes. Defaults to 250ms.
	LocalProbeTimeout time.Duration

	// LocalProber optionally overrides HTTP probing for deterministic testing.
	LocalProber func(ctx context.Context, provider, baseURL string) ([]string, error)
}

type autoModelSpec struct {
	name       string
	otherNames []string
	rateKey    string
	rpm        int
	tpm        int
}

type localProbeTarget struct {
	name           string
	defaultBaseURL string
	envBaseURL     string
	isOllama       bool
}

var defaultLocalProbeTargets = []localProbeTarget{
	{
		name:           "ollama",
		defaultBaseURL: "http://localhost:11434",
		envBaseURL:     "OLLAMA_BASE_URL",
		isOllama:       true,
	},
	{
		name:           "lmstudio",
		defaultBaseURL: "http://localhost:1234/v1",
		envBaseURL:     "LMSTUDIO_BASE_URL",
	},
	{
		name:           "vllm",
		defaultBaseURL: "http://localhost:8000/v1",
		envBaseURL:     "VLLM_BASE_URL",
	},
	{
		name:           "sglang",
		defaultBaseURL: "http://localhost:30000/v1",
		envBaseURL:     "SGLANG_BASE_URL",
	},
}

func isAutoProbedLocalName(name string) bool {
	for _, t := range defaultLocalProbeTargets {
		if t.name == name {
			return true
		}
	}
	return false
}

// DiscoverConfig scans environment variables across all 17 native providers and
// all 120 built-in OpenAI-compatible presets (and optionally probes local
// inference servers), synthesizing a complete fail-closed *Config with Dec 2026
// flagship models, RPM/TPM limits, AutoRouter tiers, and cross-provider
// FallbackModels.
func DiscoverConfig(ctx context.Context, opts AutoDiscoverOptions) (*Config, []DetectedProvider) {
	if ctx == nil {
		ctx = context.Background()
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}

	cfg := newDefaultAutoConfig()
	applyCoreAutoEnvOverrides(cfg, lookup)

	detected := make([]DetectedProvider, 0)
	chatProviders := make([]providerChatEntry, 0)

	registerProvider := func(
		name string,
		provType string,
		region string,
		accountCount int,
		envVar string,
		models []*ogem.SupportedModel,
		chatCapable bool,
	) {
		if len(models) == 0 {
			return
		}
		if existing, ok := cfg.Providers[name]; ok && existing != nil {
			if existing.Regions == nil {
				existing.Regions = make(map[string]*ogem.RegionStatus)
			}
			if regStatus, exists := existing.Regions[region]; exists && regStatus != nil {
				regStatus.Models = append(regStatus.Models, models...)
			} else {
				existing.Regions[region] = &ogem.RegionStatus{
					Models: models,
				}
			}
		} else {
			cfg.Providers[name] = &ogem.ProviderStatus{
				Regions: map[string]*ogem.RegionStatus{
					region: {
						Models: models,
					},
				},
			}
		}
		modelNames := make([]string, len(models))
		chatModels := make([]string, 0, len(models))
		for i, m := range models {
			modelNames[i] = m.Name
			if chatCapable && isChatModelName(m.Name) {
				chatModels = append(chatModels, m.Name)
			}
		}
		mergedDetected := false
		for i := range detected {
			if detected[i].Name == name {
				detected[i].Models = append(detected[i].Models, modelNames...)
				mergedDetected = true
				break
			}
		}
		if !mergedDetected {
			detected = append(detected, DetectedProvider{
				Name:         name,
				Type:         provType,
				Region:       region,
				AccountCount: accountCount,
				Models:       modelNames,
				EnvVar:       envVar,
			})
		}
		if len(chatModels) > 0 {
			mergedChat := false
			for i := range chatProviders {
				if chatProviders[i].name == name {
					chatProviders[i].models = append(chatProviders[i].models, chatModels...)
					mergedChat = true
					break
				}
			}
			if !mergedChat {
				chatProviders = append(chatProviders, providerChatEntry{
					name:   name,
					models: chatModels,
				})
			}
		}
	}

	// 1. Scan all 17 native providers in deterministic order.
	detectNativeProviders(cfg, lookup, registerProvider)

	// 2. Scan all 120 compat presets in deterministic alphabetical order.
	deferredLocalPresets := make(map[string]deferredLocalEnv)
	detectCompatPresets(cfg, lookup, opts.DetectLocal, deferredLocalPresets, registerProvider)

	// 3. Optionally probe local engines (ollama, lmstudio, vllm, sglang) in parallel.
	if opts.DetectLocal {
		detectLocalProviders(ctx, cfg, opts, lookup, deferredLocalPresets, registerProvider)
	}

	// 4. Synthesize AutoRouter tiers and smart cross-provider FallbackModels.
	allChatModels := collectUniqueChatModels(chatProviders)
	cfg.AutoRouter = buildAutoRouterConfig(allChatModels)
	cfg.FallbackModels = buildSmartFallbackModels(chatProviders)

	return cfg, detected
}

func newDefaultAutoConfig() *Config {
	return &Config{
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
}

func applyCoreAutoEnvOverrides(cfg *Config, lookup func(string) string) {
	strOpt := func(key, fallback string) string {
		if v := strings.TrimSpace(lookup(key)); v != "" {
			return v
		}
		return fallback
	}
	boolOpt := func(key string, fallback bool) bool {
		raw := strings.TrimSpace(lookup(key))
		if raw == "" {
			return fallback
		}
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return fallback
		}
		return parsed
	}
	intOpt := func(key string, fallback int, minVal int, maxVal int) int {
		raw := strings.TrimSpace(lookup(key))
		if raw == "" {
			return fallback
		}
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < minVal || (maxVal > 0 && parsed > maxVal) {
			return fallback
		}
		return parsed
	}

	cfg.Port = intOpt("PORT", cfg.Port, 1, 65535)
	cfg.OgemApiKey = strOpt("OPEN_GEMINI_API_KEY", cfg.OgemApiKey)
	cfg.MasterApiKey = strOpt("MASTER_API_KEY", cfg.MasterApiKey)
	// Strictly fail-closed unless ALLOW_UNAUTHENTICATED explicitly parses as true.
	cfg.AllowUnauthenticated = boolOpt("ALLOW_UNAUTHENTICATED", false)
	cfg.EnableVirtualKeys = boolOpt("ENABLE_VIRTUAL_KEYS", cfg.EnableVirtualKeys)
	cfg.ValkeyEndpoint = strOpt("VALKEY_ENDPOINT", cfg.ValkeyEndpoint)
	cfg.KeyStorePath = strOpt("KEY_STORE_PATH", cfg.KeyStorePath)
	cfg.PricingFile = strOpt("PRICING_FILE", cfg.PricingFile)
	cfg.FileStorageDir = strOpt("FILE_STORAGE_DIR", cfg.FileStorageDir)

	cfg.RetryInterval = strOpt("RETRY_INTERVAL", cfg.RetryInterval)
	cfg.PingInterval = strOpt("PING_INTERVAL", cfg.PingInterval)
	cfg.ShutdownTimeout = strOpt("SHUTDOWN_TIMEOUT", cfg.ShutdownTimeout)
	cfg.RequestTimeout = strOpt("REQUEST_TIMEOUT", cfg.RequestTimeout)
	cfg.ImageTimeout = strOpt("IMAGE_TIMEOUT", cfg.ImageTimeout)
	cfg.ImageCacheTTL = strOpt("IMAGE_CACHE_TTL", cfg.ImageCacheTTL)

	cfg.EnableMetrics = boolOpt("ENABLE_METRICS", cfg.EnableMetrics)
	cfg.PrometheusIncludeUserLabel = boolOpt("PROMETHEUS_INCLUDE_USER_LABEL", cfg.PrometheusIncludeUserLabel)
	cfg.EnablePIIMasking = boolOpt("ENABLE_PII_MASKING", cfg.EnablePIIMasking)
	cfg.EnableStreamPIIRedaction = boolOpt("ENABLE_STREAM_PII_REDACTION", cfg.EnableStreamPIIRedaction)
	cfg.EnableRateLimiting = boolOpt("ENABLE_RATE_LIMITING", cfg.EnableRateLimiting)
	cfg.RateLimitRPM = intOpt("RATE_LIMIT_RPM", cfg.RateLimitRPM, 0, 0)
	cfg.RateLimitTPM = intOpt("RATE_LIMIT_TPM", cfg.RateLimitTPM, 0, 0)
	cfg.EnableCache = boolOpt("ENABLE_CACHE", cfg.EnableCache)
	cfg.CacheTTL = strOpt("CACHE_TTL", cfg.CacheTTL)

	cfg.EnableOTelTracing = boolOpt("ENABLE_OTEL_TRACING", cfg.EnableOTelTracing)
	cfg.OTelEndpoint = strOpt("OTEL_EXPORTER_OTLP_ENDPOINT", cfg.OTelEndpoint)
	cfg.OTelServiceName = strOpt("OTEL_SERVICE_NAME", cfg.OTelServiceName)
	cfg.OTelInsecure = boolOpt("OTEL_INSECURE", cfg.OTelInsecure)

	cfg.EnableRealtime = boolOpt("ENABLE_REALTIME", cfg.EnableRealtime)
	cfg.RealtimeUpstreamURL = strOpt("REALTIME_UPSTREAM_URL", cfg.RealtimeUpstreamURL)
	if rtOrigins := strings.TrimSpace(lookup("REALTIME_ALLOWED_ORIGINS")); rtOrigins != "" {
		cfg.RealtimeAllowedOrigins = splitTrimmedCSV(rtOrigins)
	}

	cfg.EnableTenancyAPI = boolOpt("ENABLE_TENANCY_API", cfg.EnableTenancyAPI)
	cfg.EnableCacheAPI = boolOpt("ENABLE_CACHE_API", cfg.EnableCacheAPI)
	if corsOrigins := strings.TrimSpace(lookup("CORS_ALLOWED_ORIGINS")); corsOrigins != "" {
		cfg.AllowedOrigins = splitTrimmedCSV(corsOrigins)
	}
}

func lookupEnvKeys(lookup func(string) string, multiEnv, singleEnv string) ([]string, string) {
	if multiEnv != "" {
		if raw := strings.TrimSpace(lookup(multiEnv)); raw != "" {
			if keys := splitTrimmedCSV(raw); len(keys) > 0 {
				return keys, multiEnv
			}
		}
	}
	if singleEnv != "" {
		if raw := strings.TrimSpace(lookup(singleEnv)); raw != "" {
			return []string{raw}, singleEnv
		}
	}
	return nil, ""
}

func setProviderAPIKeys(cfg *Config, provider string, keys []string) {
	if len(keys) == 0 {
		return
	}
	if cfg.ProviderAPIKeys == nil {
		cfg.ProviderAPIKeys = make(map[string][]string)
	}
	cfg.ProviderAPIKeys[provider] = slices.Clone(keys)
}

func setProviderBaseURL(cfg *Config, provider, baseURL string) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return
	}
	if cfg.ProviderBaseURLs == nil {
		cfg.ProviderBaseURLs = make(map[string]string)
	}
	cfg.ProviderBaseURLs[provider] = trimmed
}

func buildSupportedModels(specs []autoModelSpec) []*ogem.SupportedModel {
	out := make([]*ogem.SupportedModel, len(specs))
	for i, s := range specs {
		rateKey := s.rateKey
		if rateKey == "" {
			rateKey = s.name
		}
		out[i] = &ogem.SupportedModel{
			Name:                 s.name,
			OtherNames:           slices.Clone(s.otherNames),
			RateKey:              rateKey,
			MaxRequestsPerMinute: s.rpm,
			MaxTokensPerMinute:   s.tpm,
		}
	}
	return out
}

type registerProviderFunc func(
	name string,
	provType string,
	region string,
	accountCount int,
	envVar string,
	models []*ogem.SupportedModel,
	chatCapable bool,
)

func detectNativeProviders(cfg *Config, lookup func(string) string, register registerProviderFunc) {
	// 1. OpenAI
	if keys, envVar := lookupEnvKeys(lookup, "OPENAI_API_KEYS", "OPENAI_API_KEY"); len(keys) > 0 {
		cfg.OpenAiApiKey = keys[0]
		if org := strings.TrimSpace(lookup("OPENAI_ORG_ID")); org != "" {
			cfg.OpenAiOrganization = org
		} else if org := strings.TrimSpace(lookup("OPENAI_ORGANIZATION")); org != "" {
			cfg.OpenAiOrganization = org
		}
		if proj := strings.TrimSpace(lookup("OPENAI_PROJECT_ID")); proj != "" {
			cfg.OpenAiProject = proj
		} else if proj := strings.TrimSpace(lookup("OPENAI_PROJECT")); proj != "" {
			cfg.OpenAiProject = proj
		}
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "openai", keys)
		}
		register("openai", "native", "openai", len(keys), envVar, buildSupportedModels(nativeOpenAIModels), true)
	}

	// 2. Anthropic Claude
	if keys, envVar := lookupEnvKeys(lookup, "CLAUDE_API_KEYS", "CLAUDE_API_KEY"); len(keys) > 0 {
		cfg.ClaudeApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "claude", keys)
		}
		register("claude", "native", "claude", len(keys), envVar, buildSupportedModels(nativeClaudeModels), true)
	}

	// 3. Google AI Studio (Gemini API)
	if keys, envVar := lookupEnvKeys(lookup, "GENAI_STUDIO_API_KEYS", "GENAI_STUDIO_API_KEY"); len(keys) > 0 {
		cfg.GenaiStudioApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "studio", keys)
		}
		register("studio", "native", "studio", len(keys), envVar, buildSupportedModels(nativeGeminiModels), true)
	}

	// 4. Google Vertex AI (unified Gemini + Claude)
	if gcpProject := strings.TrimSpace(lookup("GOOGLE_CLOUD_PROJECT")); gcpProject != "" {
		cfg.GoogleCloudProject = gcpProject
		vertexRegion := strings.TrimSpace(lookup("VERTEX_REGION"))
		if vertexRegion == "" {
			vertexRegion = strings.TrimSpace(lookup("GOOGLE_CLOUD_REGION"))
		}
		if vertexRegion == "" {
			vertexRegion = "us-central1"
		}
		claudeRegion := strings.TrimSpace(lookup("VERTEX_CLAUDE_REGION"))
		if claudeRegion == "" {
			claudeRegion = strings.TrimSpace(lookup("VCLAUDE_REGION"))
		}
		if claudeRegion == "" {
			claudeRegion = vertexRegion
		}
		register("vertex", "native", vertexRegion, 1, "GOOGLE_CLOUD_PROJECT", buildSupportedModels(nativeGeminiModels), true)
		register("vertex", "native", claudeRegion, 1, "GOOGLE_CLOUD_PROJECT", buildSupportedModels(nativeClaudeModels), true)
	}

	// 6. Vertex AI Model Garden MaaS
	if mgProject := strings.TrimSpace(lookup("MODEL_GARDEN_PROJECT")); mgProject != "" {
		cfg.ModelGardenProject = mgProject
		mgRegion := strings.TrimSpace(lookup("MODEL_GARDEN_REGION"))
		if mgRegion == "" {
			mgRegion = "global"
		}
		cfg.ModelGardenRegion = mgRegion
		cfg.ModelGardenAPIVersion = strings.TrimSpace(lookup("MODELGARDEN_API_VERSION"))
		register("modelgarden", "native", mgRegion, 1, "MODEL_GARDEN_PROJECT", buildSupportedModels(nativeModelGardenModels), true)
	}

	// 7. Azure OpenAI (fail-closed: requires BOTH API key AND endpoint)
	azureKeys, azureKeyEnv := lookupEnvKeys(lookup, "AZURE_OPENAI_API_KEYS", "AZURE_OPENAI_API_KEY")
	azureEndpoint := strings.TrimSpace(lookup("AZURE_OPENAI_ENDPOINT"))
	if len(azureKeys) > 0 && azureEndpoint != "" {
		cfg.AzureApiKey = azureKeys[0]
		cfg.AzureBaseUrl = azureEndpoint
		cfg.AzureApiVersion = strings.TrimSpace(lookup("AZURE_OPENAI_API_VERSION"))
		if len(azureKeys) > 1 {
			setProviderAPIKeys(cfg, "azure", azureKeys)
		}
		models := buildSupportedModels(nativeAzureModels)
		if deploymentsRaw := strings.TrimSpace(lookup("AZURE_OPENAI_DEPLOYMENTS")); deploymentsRaw != "" {
			deployments := parseKeyValueCSV(deploymentsRaw)
			if len(deployments) > 0 {
				cfg.AzureDeployments = deployments
				models = appendExtraAzureDeploymentModels(models, deployments)
			}
		}
		register("azure", "native", "azure", len(azureKeys), azureKeyEnv+"+AZURE_OPENAI_ENDPOINT", models, true)
	}

	// 8. AWS Bedrock (fail-closed: requires AWS_REGION AND (AWS_ACCESS_KEY_ID || AWS_PROFILE))
	awsRegion := strings.TrimSpace(lookup("AWS_REGION"))
	awsAccessKey := strings.TrimSpace(lookup("AWS_ACCESS_KEY_ID"))
	awsProfile := strings.TrimSpace(lookup("AWS_PROFILE"))
	if awsRegion != "" && (awsAccessKey != "" || awsProfile != "") {
		cfg.BedrockRegion = awsRegion
		cfg.BedrockAccessKeyID = awsAccessKey
		cfg.BedrockSecretAccessKey = strings.TrimSpace(lookup("AWS_SECRET_ACCESS_KEY"))
		cfg.BedrockSessionToken = strings.TrimSpace(lookup("AWS_SESSION_TOKEN"))
		envVar := "AWS_REGION+AWS_ACCESS_KEY_ID"
		if awsAccessKey == "" {
			envVar = "AWS_REGION+AWS_PROFILE"
		}
		register("bedrock", "native", awsRegion, 1, envVar, buildSupportedModels(nativeBedrockModels), true)
	}

	// 9. Cohere
	if keys, envVar := lookupEnvKeys(lookup, "COHERE_API_KEYS", "COHERE_API_KEY"); len(keys) > 0 {
		cfg.CohereApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "cohere", keys)
		}
		register("cohere", "native", "cohere", len(keys), envVar, buildSupportedModels(nativeCohereModels), true)
	}

	// 10. Groq
	if keys, envVar := lookupEnvKeys(lookup, "GROQ_API_KEYS", "GROQ_API_KEY"); len(keys) > 0 {
		cfg.GroqApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "groq", keys)
		}
		register("groq", "native", "groq", len(keys), envVar, buildSupportedModels(nativeGroqModels), true)
	}

	// 11. Mistral AI
	if keys, envVar := lookupEnvKeys(lookup, "MISTRAL_API_KEYS", "MISTRAL_API_KEY"); len(keys) > 0 {
		cfg.MistralApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "mistral", keys)
		}
		register("mistral", "native", "mistral", len(keys), envVar, buildSupportedModels(nativeMistralModels), true)
	}

	// 12. xAI (Grok)
	if keys, envVar := lookupEnvKeys(lookup, "XAI_API_KEYS", "XAI_API_KEY"); len(keys) > 0 {
		cfg.XAIApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "xai", keys)
		}
		register("xai", "native", "xai", len(keys), envVar, buildSupportedModels(nativeXAIModels), true)
	}

	// 13. OpenRouter
	if keys, envVar := lookupEnvKeys(lookup, "OPENROUTER_API_KEYS", "OPENROUTER_API_KEY"); len(keys) > 0 {
		cfg.OpenRouterApiKey = keys[0]
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "openrouter", keys)
		}
		register("openrouter", "native", "openrouter", len(keys), envVar, buildSupportedModels(nativeOpenRouterModels), true)
	}

	// 14. HuggingFace Inference API
	if keys, envVar := lookupEnvKeys(lookup, "HUGGINGFACE_API_KEYS", "HUGGINGFACE_API_KEY"); len(keys) > 0 {
		cfg.HuggingFaceApiKey = keys[0]
		cfg.HuggingFaceBaseUrl = strings.TrimSpace(lookup("HUGGINGFACE_BASE_URL"))
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "huggingface", keys)
		}
		register("huggingface", "native", "huggingface", len(keys), envVar, buildSupportedModels(nativeHuggingFaceModels), true)
	}

	// 15. ElevenLabs (Audio TTS/STT)
	if keys, envVar := lookupEnvKeys(lookup, "ELEVENLABS_API_KEYS", "ELEVENLABS_API_KEY"); len(keys) > 0 {
		cfg.ElevenLabsApiKey = keys[0]
		cfg.ElevenLabsBaseUrl = strings.TrimSpace(lookup("ELEVENLABS_BASE_URL"))
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "elevenlabs", keys)
		}
		register("elevenlabs", "native", "elevenlabs", len(keys), envVar, buildSupportedModels(nativeElevenLabsModels), false)
	}

	// 16. Deepgram (Audio STT/TTS)
	if keys, envVar := lookupEnvKeys(lookup, "DEEPGRAM_API_KEYS", "DEEPGRAM_API_KEY"); len(keys) > 0 {
		cfg.DeepgramApiKey = keys[0]
		cfg.DeepgramBaseUrl = strings.TrimSpace(lookup("DEEPGRAM_BASE_URL"))
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "deepgram", keys)
		}
		register("deepgram", "native", "deepgram", len(keys), envVar, buildSupportedModels(nativeDeepgramModels), false)
	}

	// 17. Black Forest Labs (FLUX Images)
	if keys, envVar := lookupEnvKeys(lookup, "BFL_API_KEYS", "BFL_API_KEY"); len(keys) > 0 {
		cfg.BflApiKey = keys[0]
		cfg.BflBaseUrl = strings.TrimSpace(lookup("BFL_BASE_URL"))
		if len(keys) > 1 {
			setProviderAPIKeys(cfg, "bfl", keys)
		}
		register("bfl", "native", "bfl", len(keys), envVar, buildSupportedModels(nativeBFLModels), false)
	}

	// 18. IBM watsonx.ai (fail-closed: requires API key AND project ID or space ID)
	wxKeys, wxKeyEnv := lookupEnvKeys(lookup, "WATSONX_API_KEYS", "WATSONX_API_KEY")
	wxProject := strings.TrimSpace(lookup("WATSONX_PROJECT_ID"))
	wxSpace := strings.TrimSpace(lookup("WATSONX_SPACE_ID"))
	if len(wxKeys) > 0 && (wxProject != "" || wxSpace != "") {
		cfg.WatsonxApiKey = wxKeys[0]
		cfg.WatsonxProjectID = wxProject
		cfg.WatsonxSpaceID = wxSpace
		cfg.WatsonxBaseUrl = strings.TrimSpace(lookup("WATSONX_BASE_URL"))
		cfg.WatsonxIAMUrl = strings.TrimSpace(lookup("WATSONX_IAM_URL"))
		if len(wxKeys) > 1 {
			setProviderAPIKeys(cfg, "watsonx", wxKeys)
		}
		wxRegion := strings.TrimSpace(lookup("WATSONX_REGION"))
		if wxRegion == "" {
			wxRegion = "us-south"
		}
		wxScopeEnv := "WATSONX_PROJECT_ID"
		if wxProject == "" {
			wxScopeEnv = "WATSONX_SPACE_ID"
		}
		register("watsonx", "native", wxRegion, len(wxKeys), wxKeyEnv+"+"+wxScopeEnv, buildSupportedModels(nativeWatsonxModels), true)
	}
}

type deferredLocalEnv struct {
	preset  compat.Preset
	keys    []string
	baseURL string
	envVar  string
}

func detectCompatPresets(
	cfg *Config,
	lookup func(string) string,
	detectLocal bool,
	deferredLocal map[string]deferredLocalEnv,
	register registerProviderFunc,
) {
	for _, preset := range compat.AllPresets() {
		keys, keyEnv := lookupCompatPresetKeys(lookup, preset)
		baseURL := strings.TrimSpace(lookup(preset.EnvBaseURL))

		if preset.RequiresAPIKey {
			if len(keys) == 0 {
				continue
			}
			setProviderAPIKeys(cfg, preset.Name, keys)
			if baseURL != "" {
				setProviderBaseURL(cfg, preset.Name, baseURL)
			}
			models := buildPresetSupportedModels(preset)
			register(preset.Name, "preset", preset.Name, len(keys), keyEnv, models, preset.Capabilities.Chat)
			continue
		}

		// Local preset (RequiresAPIKey == false): only register from env if
		// explicit base URL or API key(s) were supplied.
		if len(keys) == 0 && baseURL == "" {
			continue
		}
		envVar := keyEnv
		if envVar == "" {
			envVar = preset.EnvBaseURL
		}
		if detectLocal && isAutoProbedLocalName(preset.Name) {
			deferredLocal[preset.Name] = deferredLocalEnv{
				preset:  preset,
				keys:    keys,
				baseURL: baseURL,
				envVar:  envVar,
			}
			continue
		}
		if len(keys) > 0 {
			setProviderAPIKeys(cfg, preset.Name, keys)
		}
		if baseURL != "" {
			setProviderBaseURL(cfg, preset.Name, baseURL)
		}
		accountCount := len(keys)
		if accountCount == 0 {
			accountCount = 1
		}
		models := buildPresetSupportedModels(preset)
		register(preset.Name, "local", preset.Name, accountCount, envVar, models, preset.Capabilities.Chat)
	}
}

func lookupCompatPresetKeys(lookup func(string) string, preset compat.Preset) ([]string, string) {
	multiEnv := strings.ToUpper(preset.Name) + "_API_KEYS"
	if keys, envVar := lookupEnvKeys(lookup, multiEnv, ""); len(keys) > 0 {
		return keys, envVar
	}
	if strings.HasSuffix(preset.EnvAPIKey, "_API_KEY") {
		altMulti := preset.EnvAPIKey + "S"
		if altMulti != multiEnv {
			if keys, envVar := lookupEnvKeys(lookup, altMulti, ""); len(keys) > 0 {
				return keys, envVar
			}
		}
	}
	return lookupEnvKeys(lookup, "", preset.EnvAPIKey)
}

func detectLocalProviders(
	ctx context.Context,
	cfg *Config,
	opts AutoDiscoverOptions,
	lookup func(string) string,
	deferredLocal map[string]deferredLocalEnv,
	register registerProviderFunc,
) {
	timeout := opts.LocalProbeTimeout
	if timeout <= 0 {
		timeout = defaultLocalProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	prober := opts.LocalProber
	if prober == nil {
		client := &http.Client{Timeout: timeout}
		prober = func(pCtx context.Context, providerName, baseURL string) ([]string, error) {
			return probeLocalProviderHTTP(pCtx, client, providerName, baseURL)
		}
	}

	type probeOutcome struct {
		target   localProbeTarget
		baseURL  string
		hasEnv   bool
		models   []string
		probeErr error
	}

	outcomes := make([]probeOutcome, len(defaultLocalProbeTargets))
	var wg sync.WaitGroup
	for i, target := range defaultLocalProbeTargets {
		baseURL := target.defaultBaseURL
		hasEnv := false
		if envOverride := strings.TrimSpace(lookup(target.envBaseURL)); envOverride != "" {
			baseURL = envOverride
			hasEnv = true
		}
		outcomes[i] = probeOutcome{
			target:  target,
			baseURL: baseURL,
			hasEnv:  hasEnv,
		}
		wg.Add(1)
		go func(idx int, t localProbeTarget, u string) {
			defer wg.Done()
			models, err := prober(probeCtx, t.name, u)
			outcomes[idx].models = sanitizeProbedModels(models)
			outcomes[idx].probeErr = err
		}(i, target, baseURL)
	}
	wg.Wait()

	for _, outcome := range outcomes {
		name := outcome.target.name
		def, hasDeferred := deferredLocal[name]

		if outcome.probeErr == nil && len(outcome.models) > 0 {
			if hasDeferred && len(def.keys) > 0 {
				setProviderAPIKeys(cfg, name, def.keys)
			}
			if outcome.hasEnv {
				setProviderBaseURL(cfg, name, normalizeLocalCompatBaseURL(outcome.target, outcome.baseURL))
			}
			accountCount := 1
			if hasDeferred && len(def.keys) > 0 {
				accountCount = len(def.keys)
			}
			envVar := "local_probe"
			if hasDeferred && def.envVar != "" {
				envVar = def.envVar
			}
			models := make([]*ogem.SupportedModel, len(outcome.models))
			for i, m := range outcome.models {
				models[i] = &ogem.SupportedModel{
					Name:                 m,
					RateKey:              name + "-" + m,
					MaxRequestsPerMinute: defaultLocalRPM,
					MaxTokensPerMinute:   defaultLocalTPM,
				}
			}
			register(name, "local", name, accountCount, envVar, models, true)
			continue
		}

		// If the local engine did not respond to the probe, preserve explicit
		// environment-configured presets instead of dropping them silently.
		if hasDeferred {
			if len(def.keys) > 0 {
				setProviderAPIKeys(cfg, name, def.keys)
			}
			if def.baseURL != "" {
				setProviderBaseURL(cfg, name, def.baseURL)
			}
			accountCount := len(def.keys)
			if accountCount == 0 {
				accountCount = 1
			}
			register(name, "local", name, accountCount, def.envVar, buildPresetSupportedModels(def.preset), def.preset.Capabilities.Chat)
		}
	}
}

func normalizeLocalCompatBaseURL(target localProbeTarget, rawBaseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if trimmed == "" {
		return ""
	}
	if target.isOllama && !strings.HasSuffix(trimmed, "/v1") {
		return trimmed + "/v1"
	}
	return trimmed
}

func buildLocalProbeURL(providerName, baseURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return "", fmt.Errorf("empty base URL for local provider %q", providerName)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("invalid base URL for local provider %q", providerName)
	}
	if providerName == "ollama" {
		trimmed = strings.TrimSuffix(trimmed, "/v1")
		return trimmed + "/api/tags", nil
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed + "/models", nil
	}
	return trimmed + "/v1/models", nil
}

func probeLocalProviderHTTP(ctx context.Context, client *http.Client, providerName, baseURL string) ([]string, error) {
	probeURL, err := buildLocalProbeURL(providerName, baseURL)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return nil, err
	}

	// #nosec G704 -- probeURL targets localhost or operator-configured local engine base URL for read-only model discovery
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("local provider %s probe returned HTTP %d", providerName, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalProbeBytes))
	if err != nil {
		return nil, err
	}

	if providerName == "ollama" {
		var tags struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &tags); err == nil && len(tags.Models) > 0 {
			out := make([]string, 0, len(tags.Models))
			for _, m := range tags.Models {
				if trimmed := strings.TrimSpace(m.Name); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			return out, nil
		}
	}

	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("failed to parse local provider %s models: %w", providerName, err)
	}

	out := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		if trimmed := strings.TrimSpace(m.ID); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out, nil
}

func sanitizeProbedModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func parseKeyValueCSV(raw string) map[string]string {
	out := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func appendExtraAzureDeploymentModels(existing []*ogem.SupportedModel, deployments map[string]string) []*ogem.SupportedModel {
	seen := make(map[string]struct{}, len(existing))
	for _, m := range existing {
		seen[strings.ToLower(m.Name)] = struct{}{}
	}
	keys := make([]string, 0, len(deployments))
	for k := range deployments {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, ok := seen[strings.ToLower(k)]; ok {
			continue
		}
		existing = append(existing, &ogem.SupportedModel{
			Name:                 k,
			RateKey:              "azure-" + k,
			MaxRequestsPerMinute: 2_000,
			MaxTokensPerMinute:   10_000_000,
		})
	}
	return existing
}

func buildPresetSupportedModels(preset compat.Preset) []*ogem.SupportedModel {
	if curated, ok := curatedCompatPresetModels[preset.Name]; ok && len(curated) > 0 {
		return buildSupportedModels(curated)
	}
	ping := strings.TrimSpace(preset.PingModel)
	if ping == "" {
		return nil
	}
	rpm, tpm := defaultPresetRPM, defaultPresetTPM
	if !preset.RequiresAPIKey {
		rpm, tpm = defaultLocalRPM, defaultLocalTPM
	}
	return []*ogem.SupportedModel{
		{
			Name:                 ping,
			RateKey:              preset.Name + "-" + ping,
			MaxRequestsPerMinute: rpm,
			MaxTokensPerMinute:   tpm,
		},
	}
}

// --- AutoRouter & Cross-Provider Fallback Synthesis ---

type providerChatEntry struct {
	name   string
	models []string
}

func isChatModelName(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	if lower == "" {
		return false
	}
	nonChatSubstrings := []string{
		"embedding",
		"embed-",
		"rerank",
		"voyage-",
		"gpt-image",
		"nano-banana",
		"flux-",
		"flux.",
		"whisper",
		"transcribe",
		"-tts",
		"eleven_",
		"scribe_",
		"aura-",
	}
	for _, sub := range nonChatSubstrings {
		if strings.Contains(lower, sub) {
			return false
		}
	}
	return lower != "nova-3"
}

func classifyAutoModelTier(model string) routing.ComplexityTier {
	lower := strings.ToLower(strings.TrimSpace(model))
	if _, ok := autoFrontierModelSet[lower]; ok {
		return routing.TierFrontier
	}
	if _, ok := autoBalancedModelSet[lower]; ok {
		return routing.TierBalanced
	}
	if _, ok := autoFastModelSet[lower]; ok {
		return routing.TierFast
	}
	switch {
	case strings.Contains(lower, "opus") || strings.Contains(lower, "astra") ||
		strings.Contains(lower, "carbon") || strings.Contains(lower, "reasoner") ||
		strings.Contains(lower, "reasoning") || strings.Contains(lower, "120b") ||
		strings.Contains(lower, "maverick"):
		return routing.TierFrontier
	case strings.Contains(lower, "haiku") || strings.Contains(lower, "luna") ||
		strings.Contains(lower, "mini") || strings.Contains(lower, "nano") ||
		strings.Contains(lower, "lite") || strings.Contains(lower, "small") ||
		strings.Contains(lower, "20b") || strings.Contains(lower, "8b"):
		return routing.TierFast
	default:
		return routing.TierBalanced
	}
}

func collectUniqueChatModels(entries []providerChatEntry) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, e := range entries {
		for _, m := range e.models {
			lower := strings.ToLower(m)
			if _, dup := seen[lower]; dup {
				continue
			}
			seen[lower] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

func buildAutoRouterConfig(chatModels []string) *AutoRouterConfig {
	if len(chatModels) == 0 {
		return nil
	}
	defaults := routing.DefaultAutoRouterConfig()
	return &AutoRouterConfig{
		FastModels:     rankTierModels(chatModels, routing.TierFast, defaults.FastModels),
		BalancedModels: rankTierModels(chatModels, routing.TierBalanced, defaults.BalancedModels),
		FrontierModels: rankTierModels(chatModels, routing.TierFrontier, defaults.FrontierModels),
	}
}

func rankTierModels(chatModels []string, tier routing.ComplexityTier, canonicalOrder []string) []string {
	byLower := make(map[string]string, len(chatModels))
	for _, m := range chatModels {
		byLower[strings.ToLower(m)] = m
	}

	used := make(map[string]struct{}, len(chatModels))
	out := make([]string, 0, len(chatModels))

	// 1. Canonical Dec 2026 preference order first.
	for _, pref := range canonicalOrder {
		lower := strings.ToLower(pref)
		if actual, ok := byLower[lower]; ok {
			if _, dup := used[lower]; !dup {
				used[lower] = struct{}{}
				out = append(out, actual)
			}
		}
	}

	// 2. Remaining detected models classified into this tier.
	for _, m := range chatModels {
		lower := strings.ToLower(m)
		if _, dup := used[lower]; dup {
			continue
		}
		if classifyAutoModelTier(m) == tier {
			used[lower] = struct{}{}
			out = append(out, m)
		}
	}

	// 3. Guarantee non-empty tier by falling back to any remaining detected chat model.
	if len(out) == 0 {
		out = append(out, chatModels[0])
	}
	return out
}

func buildSmartFallbackModels(entries []providerChatEntry) map[string][]string {
	if len(entries) < 2 {
		return nil
	}

	fallbacks := make(map[string][]string)
	for i, src := range entries {
		for _, model := range src.models {
			if _, exists := fallbacks[model]; exists {
				continue
			}
			targetTier := classifyAutoModelTier(model)
			chain := make([]string, 0, maxFallbacksPerModel)
			seenModels := map[string]struct{}{
				strings.ToLower(model): {},
			}
			usedProviders := make(map[string]struct{}, len(entries))

			// Pass 1: same-tier peer model from other providers.
			for j, peer := range entries {
				if i == j || len(chain) >= maxFallbacksPerModel {
					continue
				}
				if candidate := pickPeerModelForTier(peer.models, targetTier, seenModels); candidate != "" {
					seenModels[strings.ToLower(candidate)] = struct{}{}
					usedProviders[peer.name] = struct{}{}
					chain = append(chain, candidate)
				}
			}

			// Pass 2: best available chat model from any remaining other provider.
			for j, peer := range entries {
				if i == j || len(chain) >= maxFallbacksPerModel {
					continue
				}
				if _, used := usedProviders[peer.name]; used {
					continue
				}
				if candidate := pickFirstUnusedModel(peer.models, seenModels); candidate != "" {
					seenModels[strings.ToLower(candidate)] = struct{}{}
					usedProviders[peer.name] = struct{}{}
					chain = append(chain, candidate)
				}
			}

			if len(chain) > 0 {
				fallbacks[model] = chain
			}
		}
	}

	if len(fallbacks) == 0 {
		return nil
	}
	return fallbacks
}

func pickPeerModelForTier(models []string, tier routing.ComplexityTier, seen map[string]struct{}) string {
	for _, m := range models {
		if _, dup := seen[strings.ToLower(m)]; dup {
			continue
		}
		if classifyAutoModelTier(m) == tier {
			return m
		}
	}
	return ""
}

func pickFirstUnusedModel(models []string, seen map[string]struct{}) string {
	for _, m := range models {
		if _, dup := seen[strings.ToLower(m)]; !dup {
			return m
		}
	}
	return ""
}

// --- Verified Dec 2026 Default Model Catalogs ---

var (
	autoFrontierModelSet = map[string]struct{}{
		"gpt-6.2-astra":                     {},
		"claude-opus-5-5":                   {},
		"gemini-4-carbon":                   {},
		"grok-4.7":                          {},
		"deepseek-reasoner":                 {},
		"sonar-reasoning-pro":               {},
		"us.anthropic.claude-opus-5-5-v1:0": {},
		"openai/gpt-oss-120b":               {},
		"command-a-03-2025":                 {},
		"minimax-m1":                        {},
		"glm-5":                             {},
		"kimi-k2.5":                         {},
		"qwen-max":                          {},
		"google/gemini-4-carbon":            {},
		"x-ai/grok-4.7":                     {},
		"deepseek-ai/deepseek-v3.2-maas":    {},
	}

	autoBalancedModelSet = map[string]struct{}{
		"gpt-6.2-sol":                              {},
		"gpt-5.4":                                  {},
		"claude-sonnet-5-5":                        {},
		"claude-sonnet-4-6":                        {},
		"gemini-3.8-flash":                         {},
		"grok-4.20-reasoning":                      {},
		"grok-4.20-non-reasoning":                  {},
		"mistral-large-4-0":                        {},
		"deepseek-chat":                            {},
		"sonar-pro":                                {},
		"solar-pro2":                               {},
		"us.anthropic.claude-sonnet-5-5-v1:0":      {},
		"us.anthropic.claude-sonnet-4-6-v1:0":      {},
		"openai/gpt-6.2-sol":                       {},
		"anthropic/claude-sonnet-5-5":              {},
		"mistralai/mistral-large-4-0":              {},
		"meta/llama-4-scout-17b-16e-instruct-maas": {},
		"qwen/qwen3.8-27b-maas":                    {},
		"ibm/granite-4-h-small":                    {},
	}

	autoFastModelSet = map[string]struct{}{
		"gpt-6-luna":                         {},
		"gpt-5.4-mini":                       {},
		"claude-haiku-5-5":                   {},
		"claude-haiku-4-5":                   {},
		"gemini-3.5-flash-lite":              {},
		"mistral-small-2603":                 {},
		"openai/gpt-oss-20b":                 {},
		"sonar":                              {},
		"us.anthropic.claude-haiku-5-5-v1:0": {},
		"ibm/granite-3-8b-instruct":          {},
	}

	nativeOpenAIModels = []autoModelSpec{
		{name: "gpt-6.2-astra", rpm: 5_000, tpm: 30_000_000},
		{name: "gpt-6.2-sol", rpm: 10_000, tpm: 50_000_000},
		{name: "gpt-6-luna", rpm: 30_000, tpm: 150_000_000},
		{name: "gpt-5.4", rpm: 10_000, tpm: 50_000_000},
		{name: "gpt-5.4-mini", rpm: 20_000, tpm: 100_000_000},
		{name: "text-embedding-3-large", rpm: 10_000, tpm: 50_000_000},
		{name: "text-embedding-3-small", rpm: 20_000, tpm: 100_000_000},
		{name: "gpt-image-1.5", rpm: 500, tpm: 1_000_000},
		{name: "gpt-4o-transcribe", rpm: 1_000, tpm: 10_000_000},
		{name: "gpt-4o-mini-tts", rpm: 1_000, tpm: 10_000_000},
	}

	nativeClaudeModels = []autoModelSpec{
		{name: "claude-opus-5-5", rpm: 2_000, tpm: 800_000},
		{name: "claude-sonnet-5-5", rpm: 4_000, tpm: 2_000_000},
		{name: "claude-haiku-5-5", rpm: 6_000, tpm: 4_000_000},
		{name: "claude-sonnet-4-6", rpm: 4_000, tpm: 2_000_000},
		{name: "claude-haiku-4-5", rpm: 6_000, tpm: 4_000_000},
	}

	nativeGeminiModels = []autoModelSpec{
		{name: "gemini-4-carbon", rpm: 1_000, tpm: 4_000_000},
		{name: "gemini-3.8-flash", rpm: 3_000, tpm: 12_000_000},
		{name: "gemini-3.5-flash-lite", rpm: 4_000, tpm: 16_000_000},
		{name: "gemini-embedding-2", rpm: 3_000, tpm: 10_000_000},
		{name: "gemini-nano-banana-2.1", rpm: 500, tpm: 2_000_000},
	}

	nativeModelGardenModels = []autoModelSpec{
		{
			name:       "meta/llama-4-scout-17b-16e-instruct-maas",
			otherNames: []string{"llama-4-scout"},
			rateKey:    "modelgarden-llama-4-scout",
			rpm:        1_000,
			tpm:        10_000_000,
		},
		{
			name:    "deepseek-ai/deepseek-v3.2-maas",
			rateKey: "modelgarden-deepseek-v3.2",
			rpm:     500,
			tpm:     5_000_000,
		},
		{
			name:    "qwen/qwen3.8-27b-maas",
			rateKey: "modelgarden-qwen3.8-27b",
			rpm:     1_000,
			tpm:     10_000_000,
		},
	}

	nativeAzureModels = []autoModelSpec{
		{name: "gpt-6.2-sol", rateKey: "azure-gpt-6.2-sol", rpm: 2_000, tpm: 10_000_000},
		{name: "gpt-5.4", rateKey: "azure-gpt-5.4", rpm: 2_000, tpm: 10_000_000},
		{name: "gpt-5.4-mini", rateKey: "azure-gpt-5.4-mini", rpm: 5_000, tpm: 25_000_000},
		{name: "text-embedding-3-large", rateKey: "azure-text-embedding-3-large", rpm: 2_000, tpm: 10_000_000},
	}

	nativeBedrockModels = []autoModelSpec{
		{
			name:       "us.anthropic.claude-opus-5-5-v1:0",
			otherNames: []string{"claude-opus-5-5"},
			rateKey:    "bedrock-claude-opus-5-5",
			rpm:        500,
			tpm:        500_000,
		},
		{
			name:       "us.anthropic.claude-sonnet-5-5-v1:0",
			otherNames: []string{"claude-sonnet-5-5"},
			rateKey:    "bedrock-claude-sonnet-5-5",
			rpm:        1_000,
			tpm:        1_000_000,
		},
		{
			name:       "us.anthropic.claude-haiku-5-5-v1:0",
			otherNames: []string{"claude-haiku-5-5"},
			rateKey:    "bedrock-claude-haiku-5-5",
			rpm:        2_000,
			tpm:        2_000_000,
		},
		{
			name:       "us.anthropic.claude-sonnet-4-6-v1:0",
			otherNames: []string{"claude-sonnet-4-6"},
			rateKey:    "bedrock-claude-sonnet-4-6",
			rpm:        1_000,
			tpm:        1_000_000,
		},
	}

	nativeCohereModels = []autoModelSpec{
		{name: "command-a-03-2025", rpm: 500, tpm: 2_000_000},
		{name: "embed-v4.0", rpm: 2_000, tpm: 10_000_000},
		{name: "rerank-v4.0-pro", rpm: 1_000, tpm: 5_000_000},
	}

	nativeGroqModels = []autoModelSpec{
		{name: "openai/gpt-oss-120b", rpm: 1_000, tpm: 2_000_000},
		{name: "openai/gpt-oss-20b", rpm: 2_000, tpm: 4_000_000},
		{name: "whisper-large-v3-turbo", rpm: 2_000, tpm: 10_000_000},
	}

	nativeMistralModels = []autoModelSpec{
		{name: "mistral-large-4-0", otherNames: []string{"mistral-large-latest"}, rpm: 1_000, tpm: 5_000_000},
		{name: "mistral-small-2603", otherNames: []string{"mistral-small-latest"}, rpm: 2_000, tpm: 10_000_000},
	}

	nativeXAIModels = []autoModelSpec{
		{name: "grok-4.7", rpm: 1_000, tpm: 4_000_000},
		{name: "grok-4.20-reasoning", rpm: 1_000, tpm: 6_000_000},
		{name: "grok-4.20-non-reasoning", rpm: 2_000, tpm: 8_000_000},
	}

	nativeOpenRouterModels = []autoModelSpec{
		{name: "openai/gpt-6.2-sol", rateKey: "openrouter-gpt-6.2-sol", rpm: 500, tpm: 10_000_000},
		{name: "anthropic/claude-sonnet-5-5", rateKey: "openrouter-claude-sonnet-5-5", rpm: 500, tpm: 10_000_000},
		{name: "google/gemini-4-carbon", rateKey: "openrouter-gemini-4-carbon", rpm: 500, tpm: 10_000_000},
		{name: "x-ai/grok-4.7", rateKey: "openrouter-grok-4.7", rpm: 500, tpm: 10_000_000},
		{name: "mistralai/mistral-large-4-0", rateKey: "openrouter-mistral-large-4-0", rpm: 500, tpm: 10_000_000},
	}

	nativeHuggingFaceModels = []autoModelSpec{
		{name: "meta-llama/Llama-4-Scout-17B-16E-Instruct", rateKey: "hf-llama-4-scout", rpm: 500, tpm: 4_000_000},
		{name: "Qwen/Qwen3.8-27B-Instruct", rateKey: "hf-qwen3.8-27b", rpm: 500, tpm: 4_000_000},
		{name: "black-forest-labs/FLUX.1-dev", rateKey: "hf-flux-1-dev", rpm: 200, tpm: 1_000_000},
		{name: "openai/whisper-large-v3-turbo", rateKey: "hf-whisper-v3-turbo", rpm: 500, tpm: 4_000_000},
	}

	nativeElevenLabsModels = []autoModelSpec{
		{name: "eleven_multilingual_v2", rpm: 300, tpm: 1_000_000},
		{name: "eleven_flash_v2_5", rpm: 600, tpm: 2_000_000},
		{name: "scribe_v1", rpm: 300, tpm: 1_000_000},
	}

	nativeDeepgramModels = []autoModelSpec{
		{name: "nova-3", rpm: 600, tpm: 2_000_000},
		{name: "aura-2-thalia-en", rpm: 600, tpm: 2_000_000},
	}

	nativeBFLModels = []autoModelSpec{
		{name: "flux-pro-1.1", rpm: 200, tpm: 1_000_000},
		{name: "flux-pro-1.1-ultra", rpm: 100, tpm: 500_000},
	}

	nativeWatsonxModels = []autoModelSpec{
		{name: "ibm/granite-4-h-small", rateKey: "watsonx-granite-4-h-small", rpm: 500, tpm: 4_000_000},
		{name: "ibm/granite-3-8b-instruct", rateKey: "watsonx-granite-3-8b", rpm: 1_000, tpm: 8_000_000},
	}

	curatedCompatPresetModels = map[string][]autoModelSpec{
		"deepseek": {
			{name: "deepseek-chat", rateKey: "deepseek-chat", rpm: 2_000, tpm: 10_000_000},
			{name: "deepseek-reasoner", rateKey: "deepseek-reasoner", rpm: 1_000, tpm: 5_000_000},
		},
		"perplexity": {
			{name: "sonar-pro", rateKey: "perplexity-sonar-pro", rpm: 1_000, tpm: 5_000_000},
			{name: "sonar-reasoning-pro", rateKey: "perplexity-sonar-reasoning-pro", rpm: 500, tpm: 2_000_000},
			{name: "sonar", rateKey: "perplexity-sonar", rpm: 2_000, tpm: 10_000_000},
		},
		"upstage": {
			{name: "solar-pro2", rateKey: "upstage-solar-pro2", rpm: 1_000, tpm: 5_000_000},
			{name: "solar-embedding-1-large", rateKey: "upstage-solar-embedding", rpm: 2_000, tpm: 10_000_000},
		},
		"minimax": {
			{name: "MiniMax-M1", rateKey: "minimax-m1", rpm: 1_000, tpm: 5_000_000},
			{name: "MiniMax-Text-01", rateKey: "minimax-text-01", rpm: 1_000, tpm: 5_000_000},
		},
		"together": {
			{name: "meta-llama/Llama-4-Scout-17B-16E-Instruct", rateKey: "together-llama-4-scout", rpm: 1_000, tpm: 8_000_000},
			{name: "meta-llama/Llama-4-Maverick-17B-128E-Instruct-FP8", rateKey: "together-llama-4-maverick", rpm: 1_000, tpm: 8_000_000},
			{name: "Qwen/Qwen3.8-27B-Instruct", rateKey: "together-qwen3.8-27b", rpm: 1_000, tpm: 8_000_000},
		},
		"fireworks": {
			{name: "accounts/fireworks/models/deepseek-v3p1", rateKey: "fireworks-deepseek-v3p1", rpm: 1_000, tpm: 8_000_000},
			{name: "accounts/fireworks/models/llama4-scout-instruct-basic", rateKey: "fireworks-llama4-scout", rpm: 1_000, tpm: 8_000_000},
		},
		"voyage": {
			{name: "voyage-4", rateKey: "voyage-4", rpm: 2_000, tpm: 10_000_000},
			{name: "voyage-4-lite", rateKey: "voyage-4-lite", rpm: 3_000, tpm: 15_000_000},
			{name: "rerank-2.5", rateKey: "voyage-rerank-2.5", rpm: 1_000, tpm: 5_000_000},
		},
		"jina": {
			{name: "jina-embeddings-v4", rateKey: "jina-embeddings-v4", rpm: 2_000, tpm: 10_000_000},
			{name: "jina-reranker-v2", rateKey: "jina-reranker-v2", rpm: 1_000, tpm: 5_000_000},
		},
		"cerebras": {
			{name: "llama-4-scout-17b-16e-instruct", rateKey: "cerebras-llama-4-scout", rpm: 2_000, tpm: 10_000_000},
			{name: "qwen-3-32b", rateKey: "cerebras-qwen-3-32b", rpm: 2_000, tpm: 10_000_000},
		},
		"sambanova": {
			{name: "Meta-Llama-4-Scout-17B-16E-Instruct", rateKey: "sambanova-llama-4-scout", rpm: 1_000, tpm: 6_000_000},
			{name: "DeepSeek-V3-0324", rateKey: "sambanova-deepseek-v3", rpm: 1_000, tpm: 6_000_000},
		},
		"dashscope": {
			{name: "qwen3.8-27b", rateKey: "dashscope-qwen3.8-27b", rpm: 1_000, tpm: 6_000_000},
			{name: "qwen-max", rateKey: "dashscope-qwen-max", rpm: 1_000, tpm: 6_000_000},
		},
		"moonshot": {
			{name: "kimi-k2.5", rateKey: "moonshot-kimi-k2.5", rpm: 1_000, tpm: 6_000_000},
		},
		"zhipu": {
			{name: "glm-5", rateKey: "zhipu-glm-5", rpm: 1_000, tpm: 6_000_000},
			{name: "glm-4.5-air", rateKey: "zhipu-glm-4.5-air", rpm: 2_000, tpm: 10_000_000},
		},
		"deepinfra": {
			{name: "meta-llama/Llama-4-Scout-17B-16E-Instruct", rateKey: "deepinfra-llama-4-scout", rpm: 1_000, tpm: 8_000_000},
			{name: "Qwen/Qwen3.8-27B-Instruct", rateKey: "deepinfra-qwen3.8-27b", rpm: 1_000, tpm: 8_000_000},
		},
		"nebius": {
			{name: "Qwen/Qwen3.8-27B", rateKey: "nebius-qwen3.8-27b", rpm: 1_000, tpm: 8_000_000},
			{name: "meta-llama/Llama-4-Scout-17B-16E-Instruct", rateKey: "nebius-llama-4-scout", rpm: 1_000, tpm: 8_000_000},
		},
	}
)
