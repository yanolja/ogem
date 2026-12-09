package migrate

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
)

type liteLLMConfig struct {
	ModelList       []liteLLMModelEntry    `yaml:"model_list"`
	RouterSettings  *liteLLMRouterSettings `yaml:"router_settings"`
	GeneralSettings *liteLLMGeneral        `yaml:"general_settings"`
	LiteLLMSettings *liteLLMSettings       `yaml:"litellm_settings"`
}

type liteLLMModelEntry struct {
	ModelName     string         `yaml:"model_name"`
	LiteLLMParams liteLLMParams  `yaml:"litellm_params"`
	ModelInfo     map[string]any `yaml:"model_info"`
}

type liteLLMParams struct {
	Model          string `yaml:"model"`
	APIKey         string `yaml:"api_key"`
	APIBase        string `yaml:"api_base"`
	APIVersion     string `yaml:"api_version"`
	RPM            int    `yaml:"rpm"`
	TPM            int    `yaml:"tpm"`
	AWSRegionName  string `yaml:"aws_region_name"`
	VertexProject  string `yaml:"vertex_project"`
	VertexLocation string `yaml:"vertex_location"`
	Timeout        any    `yaml:"timeout"`
}

type liteLLMRouterSettings struct {
	RoutingStrategy string                `yaml:"routing_strategy"`
	Fallbacks       []map[string][]string `yaml:"fallbacks"`
	NumRetries      int                   `yaml:"num_retries"`
	Timeout         any                   `yaml:"timeout"`
}

type liteLLMGeneral struct {
	MasterKey         string `yaml:"master_key"`
	ProxyBatchWriteAt int    `yaml:"proxy_batch_write_at"`
}

type liteLLMSettings struct {
	Cache       bool                  `yaml:"cache"`
	CacheParams map[string]any        `yaml:"cache_params"`
	DropParams  bool                  `yaml:"drop_params"`
	SetVerbose  bool                  `yaml:"set_verbose"`
	Fallbacks   []map[string][]string `yaml:"fallbacks"`
}

var liteLLMPrefixMap = map[string]string{
	"openai":           "openai",
	"anthropic":        "claude",
	"claude":           "claude",
	"gemini":           "studio",
	"google":           "studio",
	"vertex_ai":        "vertex",
	"vertex_ai_beta":   "vertex",
	"vclaude":          "vertex",
	"bedrock":          "bedrock",
	"bedrock_converse": "bedrock",
	"azure":            "azure",
	"azure_ai":         "azure_ai",
	"together_ai":      "together",
	"together":         "together",
	"fireworks_ai":     "fireworks",
	"fireworks":        "fireworks",
	"xai":              "xai",
	"deepseek":         "deepseek",
	"openrouter":       "openrouter",
	"groq":             "groq",
	"mistral":          "mistral",
	"cohere":           "cohere",
	"cohere_chat":      "cohere",
	"ollama":           "ollama",
	"ollama_chat":      "ollama",
	"huggingface":      "huggingface",
	"watsonx":          "watsonx",
	"elevenlabs":       "elevenlabs",
	"deepgram":         "deepgram",
	"bfl":              "bfl",
	"hosted_vllm":      "vllm",
	"lm_studio":        "lmstudio",
	"nvidia_nim":       "nvidia",
	"jina_ai":          "jina",
	"friendliai":       "friendli",
}

// FromLiteLLM translates a standard LiteLLM proxy YAML configuration into an
// ogem config.yaml and a separate .env credential draft.
//
// Security invariant: raw API keys and master keys are never embedded into the
// generated ConfigYAML, Warnings, or Summary. os.environ/VAR references are
// preserved as environment hints without ever dereferencing process env vars.
func FromLiteLLM(data []byte) (*MigrationResult, error) {
	if len(data) > maxImportConfigBytes {
		return nil, fmt.Errorf("litellm config exceeds maximum size of %d bytes", maxImportConfigBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("litellm config is empty")
	}

	var src liteLLMConfig
	if err := yaml.Unmarshal(data, &src); err != nil {
		return nil, fmt.Errorf("failed to parse litellm YAML: %w", err)
	}
	if len(src.ModelList) == 0 {
		return nil, fmt.Errorf("litellm config contains no model_list entries")
	}

	cfg := &generatedConfig{
		Port:                 defaultProxyPort,
		AllowUnauthenticated: false,
		EnableMetrics:        true,
		RetryInterval:        defaultRetryInterval,
		PingInterval:         defaultPingInterval,
		ShutdownTimeout:      defaultShutdownTimeout,
		RequestTimeout:       defaultRequestTimeout,
		Providers:            make(map[string]*generatedProvider),
	}

	reg := newProviderModelRegistry()
	secrets := newSecretCollector()
	envVars := map[string]string{
		"OPEN_GEMINI_API_KEY": "",
	}
	envComments := map[string]string{
		"OPEN_GEMINI_API_KEY": "Static bearer token for clients calling ogem (or enable virtual keys)",
	}
	modelAliases := make(map[string]string)
	customProviders := make(map[string]bool)
	rawModelMap := make(map[string]string)
	knownModelNames := make(map[string]bool)
	var warnings []string
	migratedModels := 0

	for idx, entry := range src.ModelList {
		rawModel := strings.TrimSpace(entry.LiteLLMParams.Model)
		modelName := strings.TrimSpace(entry.ModelName)
		if rawModel == "" {
			warnings = append(warnings, fmt.Sprintf("Skipped model_list[%d] (%q): missing litellm_params.model.", idx, modelName))
			continue
		}
		if err := validateSingleLineValue("litellm_params.model", rawModel); err != nil {
			return nil, err
		}
		if err := validateSingleLineValue("model_name", modelName); err != nil {
			return nil, err
		}

		provider, upstreamModel, isCustom, resolveWarn := resolveLiteLLMModel(rawModel, entry.LiteLLMParams.APIBase)
		if resolveWarn != "" {
			warnings = append(warnings, resolveWarn)
		}
		if isCustom {
			customProviders[provider] = true
		}

		region := lookupProviderEnvSpec(provider).DefaultRegion
		if provider == "bedrock" {
			awsReg, err := processLiteLLMRegionOrProject(
				entry.LiteLLMParams.AWSRegionName, "AWS_REGION", "AWS region for Bedrock",
				envVars, envComments, &warnings,
			)
			if err != nil {
				return nil, err
			}
			if awsReg != "" {
				region = awsReg
				if cfg.BedrockRegion == "" {
					cfg.BedrockRegion = awsReg
				}
			} else if cfg.BedrockRegion == "" {
				cfg.BedrockRegion = defaultBedrockRegion
			}
		}

		if provider == "vertex" {
			vProj, err := processLiteLLMRegionOrProject(
				entry.LiteLLMParams.VertexProject, "GOOGLE_CLOUD_PROJECT", "Google Cloud project for Vertex AI",
				envVars, envComments, &warnings,
			)
			if err != nil {
				return nil, err
			}
			if vProj != "" && cfg.GoogleCloudProject == "" {
				cfg.GoogleCloudProject = vProj
			} else if cfg.GoogleCloudProject == "" {
				if _, exists := envVars["GOOGLE_CLOUD_PROJECT"]; !exists {
					envVars["GOOGLE_CLOUD_PROJECT"] = ""
					envComments["GOOGLE_CLOUD_PROJECT"] = "Google Cloud project ID for Vertex AI (authenticate via ADC)"
				}
			}
			vLoc, err := processLiteLLMRegionOrProject(
				entry.LiteLLMParams.VertexLocation, "GOOGLE_CLOUD_LOCATION", "Vertex AI location",
				envVars, envComments, &warnings,
			)
			if err != nil {
				return nil, err
			}
			if vLoc != "" {
				region = vLoc
			}
		}

		if err := handleLiteLLMAPIKey(provider, entry.LiteLLMParams.APIKey, secrets, &warnings); err != nil {
			return nil, err
		}

		if err := handleLiteLLMAPIBase(
			provider, isCustom, entry.LiteLLMParams.APIBase, entry.LiteLLMParams.APIVersion,
			cfg, reg, customProviders, envVars, envComments, &warnings,
		); err != nil {
			return nil, err
		}

		if entry.LiteLLMParams.Timeout != nil {
			if timeoutStr, ok := parseDurationSeconds(entry.LiteLLMParams.Timeout); ok && cfg.RequestTimeout == defaultRequestTimeout {
				cfg.RequestTimeout = timeoutStr
			}
		}

		modelObj := &generatedModel{
			Name:    upstreamModel,
			RateKey: upstreamModel,
		}
		if entry.LiteLLMParams.RPM > 0 {
			modelObj.RPM = entry.LiteLLMParams.RPM
		}
		if entry.LiteLLMParams.TPM > 0 {
			modelObj.TPM = entry.LiteLLMParams.TPM
		}
		reg.addModel(provider, region, modelObj)
		migratedModels++

		rawModelMap[rawModel] = upstreamModel
		knownModelNames[upstreamModel] = true
		if modelName != "" {
			knownModelNames[modelName] = true
			if modelName != upstreamModel {
				if existing, exists := modelAliases[modelName]; exists && existing != upstreamModel {
					warnings = append(warnings, fmt.Sprintf(
						"Model alias %q maps to multiple upstream models (%q and %q); keeping %q in model_aliases.",
						modelName, existing, upstreamModel, existing,
					))
				} else {
					modelAliases[modelName] = upstreamModel
				}
				if provider == "azure" {
					if cfg.AzureDeployments == nil {
						cfg.AzureDeployments = make(map[string]string)
					}
					cfg.AzureDeployments[modelName] = upstreamModel
				}
			}
		}
	}

	if migratedModels == 0 {
		return nil, fmt.Errorf("litellm config produced no valid models after parsing model_list")
	}

	if src.RouterSettings != nil {
		applyLiteLLMRouterSettings(src.RouterSettings, cfg, rawModelMap, knownModelNames, &warnings)
	}

	if src.GeneralSettings != nil {
		if err := applyLiteLLMGeneralSettings(src.GeneralSettings, cfg, secrets, envVars, envComments, &warnings); err != nil {
			return nil, err
		}
	}

	if src.LiteLLMSettings != nil {
		if err := applyLiteLLMSettings(src.LiteLLMSettings, cfg, rawModelMap, knownModelNames, &warnings); err != nil {
			return nil, err
		}
	}

	providers := reg.sortedProviders()
	secrets.materialize(providers, customProviders, envVars, envComments, &warnings)

	// Wire api_key_env on custom OpenAI-compatible providers.
	for name := range customProviders {
		p := reg.ensureProvider(name)
		if p.Protocol == "" {
			p.Protocol = "openai"
		}
		if envName := secrets.customKeyEnvs[name]; envName != "" {
			p.APIKeyEnv = envName
		}
	}

	// Ensure provider-specific env hints exist for ADC / AWS providers.
	for _, p := range providers {
		switch p {
		case "bedrock":
			if _, ok := envVars["AWS_REGION"]; !ok {
				envVars["AWS_REGION"] = cfg.BedrockRegion
				envComments["AWS_REGION"] = "AWS region for Bedrock (credentials via IAM role, SSO, or AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY)"
			}
		case "azure":
			if cfg.AzureBaseURL == "" {
				if _, ok := envVars["AZURE_OPENAI_ENDPOINT"]; !ok {
					envVars["AZURE_OPENAI_ENDPOINT"] = ""
					envComments["AZURE_OPENAI_ENDPOINT"] = "Azure OpenAI resource endpoint URL"
				}
			}
		}
	}

	cfg.Providers = reg.providers
	if len(modelAliases) > 0 {
		cfg.ModelAliases = modelAliases
	}

	header := "# Generated by ogem migrate --from litellm\n" +
		"# Secrets have been stripped from this file and placed in the companion .env draft (chmod 600 .env).\n"
	configYAML, err := renderConfigYAML(header, cfg)
	if err != nil {
		return nil, err
	}

	envLines, envDraft := buildEnvDraft("migrate --from litellm", envVars, envComments)
	summary := buildMigrationSummary("LiteLLM", providers, migratedModels, len(modelAliases), len(warnings))

	res := &MigrationResult{
		ConfigYAML:     configYAML,
		EnvDraft:       envDraft,
		EnvVars:        envVars,
		EnvLines:       envLines,
		ModelAliases:   cloneStringMap(modelAliases),
		Warnings:       warnings,
		Summary:        summary,
		MigratedModels: migratedModels,
		Providers:      providers,
	}

	if err := verifyNoSecretLeak(res, secrets.allLiterals); err != nil {
		return nil, err
	}
	return res, nil
}

func resolveLiteLLMModel(rawModel, apiBase string) (provider, upstreamModel string, isCustom bool, warning string) {
	if prefix, rest, hasSlash := strings.Cut(rawModel, "/"); hasSlash {
		lowerPrefix := strings.ToLower(strings.TrimSpace(prefix))
		rest = strings.TrimSpace(rest)
		if mapped, ok := liteLLMPrefixMap[lowerPrefix]; ok {
			return mapped, rest, false, ""
		}
		if preset, ok := compat.LookupPreset(lowerPrefix); ok {
			return preset.Name, rest, false, ""
		}
		if trimmedAI := strings.TrimSuffix(lowerPrefix, "_ai"); trimmedAI != lowerPrefix {
			if preset, ok := compat.LookupPreset(trimmedAI); ok {
				return preset.Name, rest, false, ""
			}
		}
		customName := sanitizeProviderName(lowerPrefix)
		if customName == "" {
			customName = "custom_openai"
		}
		warn := ""
		if strings.TrimSpace(apiBase) == "" {
			warn = fmt.Sprintf("Unrecognized LiteLLM provider prefix %q for model %q; mapped to custom provider %q (set base_url before starting ogem).", prefix, rawModel, customName)
		}
		return customName, rest, true, warn
	}

	// Prefix-less LiteLLM model name: infer canonical ogem provider.
	inferred, ok := inferProviderFromModelName(rawModel)
	if ok {
		return inferred, rawModel, false, ""
	}
	if strings.TrimSpace(apiBase) != "" {
		customName := deriveProviderNameFromURL(apiBase)
		return customName, rawModel, true, ""
	}
	return "openai", rawModel, false, fmt.Sprintf(
		"Could not infer provider for unprefixed model %q; defaulted to provider \"openai\".",
		rawModel,
	)
}

func inferProviderFromModelName(model string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(lower, "gpt-"),
		strings.HasPrefix(lower, "o1"),
		strings.HasPrefix(lower, "o3"),
		strings.HasPrefix(lower, "o4"),
		strings.HasPrefix(lower, "chatgpt-"),
		strings.HasPrefix(lower, "text-embedding-"),
		strings.HasPrefix(lower, "whisper-"),
		strings.HasPrefix(lower, "tts-"),
		strings.HasPrefix(lower, "dall-e-"):
		return "openai", true
	case strings.HasPrefix(lower, "claude-"):
		return "claude", true
	case strings.HasPrefix(lower, "gemini-"):
		return "studio", true
	case strings.HasPrefix(lower, "grok-"):
		return "xai", true
	case strings.HasPrefix(lower, "mistral-"),
		strings.HasPrefix(lower, "codestral-"),
		strings.HasPrefix(lower, "pixtral-"),
		strings.HasPrefix(lower, "ministral-"):
		return "mistral", true
	case strings.HasPrefix(lower, "command-"),
		strings.HasPrefix(lower, "embed-"),
		strings.HasPrefix(lower, "rerank-"):
		return "cohere", true
	case strings.HasPrefix(lower, "deepseek-"):
		return "deepseek", true
	default:
		return "", false
	}
}

func deriveProviderNameFromURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && parsed.Hostname() != "" {
		if sanitized := sanitizeProviderName(parsed.Hostname()); sanitized != "" {
			return sanitized
		}
	}
	return "custom_openai"
}

func processLiteLLMRegionOrProject(
	rawVal, targetEnv, desc string,
	envVars, envComments map[string]string,
	warnings *[]string,
) (string, error) {
	trimmed := strings.TrimSpace(rawVal)
	if trimmed == "" {
		return "", nil
	}
	if err := validateSingleLineValue(targetEnv, trimmed); err != nil {
		return "", err
	}
	varName, isRef, valid := parseEnvRef(trimmed)
	if isRef {
		if !valid {
			*warnings = append(*warnings, fmt.Sprintf("Ignored malformed env reference for %s; set %s manually.", targetEnv, targetEnv))
			return "", nil
		}
		if varName == targetEnv {
			envVars[targetEnv] = ""
			envComments[targetEnv] = fmt.Sprintf("%s (preserved from os.environ/%s)", desc, varName)
		} else {
			envVars[targetEnv] = "${" + varName + "}"
			envComments[targetEnv] = fmt.Sprintf("%s (mapped from os.environ/%s)", desc, varName)
		}
		return "", nil
	}
	return trimmed, nil
}

func handleLiteLLMAPIKey(provider, rawKey string, secrets *secretCollector, warnings *[]string) error {
	trimmed := strings.TrimSpace(rawKey)
	if trimmed == "" {
		return nil
	}
	varName, isRef, valid := parseEnvRef(trimmed)
	if isRef {
		if !valid {
			*warnings = append(*warnings, fmt.Sprintf(
				"Provider %q has malformed os.environ reference; omitted from config and defaulted to canonical env var.",
				provider,
			))
			return nil
		}
		secrets.addEnvHint(provider, varName)
		return nil
	}
	return secrets.addLiteral(provider, trimmed)
}

func handleLiteLLMAPIBase(
	provider string,
	isCustom bool,
	rawBase, rawVersion string,
	cfg *generatedConfig,
	reg *providerModelRegistry,
	customProviders map[string]bool,
	envVars, envComments map[string]string,
	warnings *[]string,
) error {
	trimmedVer := strings.TrimSpace(rawVersion)
	if trimmedVer != "" {
		if err := validateSingleLineValue("api_version", trimmedVer); err != nil {
			return err
		}
		if provider == "azure" {
			varName, isRef, valid := parseEnvRef(trimmedVer)
			if isRef {
				if valid {
					if varName == "AZURE_OPENAI_API_VERSION" {
						envVars["AZURE_OPENAI_API_VERSION"] = ""
					} else {
						envVars["AZURE_OPENAI_API_VERSION"] = "${" + varName + "}"
					}
					envComments["AZURE_OPENAI_API_VERSION"] = fmt.Sprintf("Azure OpenAI API version (from os.environ/%s)", varName)
				}
			} else if cfg.AzureAPIVersion == "" {
				cfg.AzureAPIVersion = trimmedVer
			}
		}
	}

	trimmedBase := strings.TrimSpace(rawBase)
	if trimmedBase == "" {
		return nil
	}
	varName, isRef, valid := parseEnvRef(trimmedBase)
	if isRef {
		if !valid {
			*warnings = append(*warnings, fmt.Sprintf("Provider %q has malformed api_base env reference; omitted.", provider))
			return nil
		}
		spec := lookupProviderEnvSpec(provider)
		targetEnv := spec.BaseURLEnv
		if targetEnv == "" {
			targetEnv = sanitizeEnvPrefix(provider) + "_BASE_URL"
		}
		if varName == targetEnv {
			envVars[targetEnv] = ""
		} else {
			envVars[targetEnv] = "${" + varName + "}"
		}
		envComments[targetEnv] = fmt.Sprintf("Custom base URL for %s (from os.environ/%s)", provider, varName)
		return nil
	}

	cleanURL, err := validateHTTPURL(trimmedBase)
	if err != nil {
		return fmt.Errorf("invalid api_base for provider %q: %w", provider, err)
	}

	if isCustom {
		p := reg.ensureProvider(provider)
		p.BaseURL = cleanURL
		p.Protocol = "openai"
		return nil
	}

	switch provider {
	case "azure":
		if cfg.AzureBaseURL == "" {
			cfg.AzureBaseURL = cleanURL
		}
	case "huggingface":
		if cfg.HuggingFaceBaseURL == "" {
			cfg.HuggingFaceBaseURL = cleanURL
		}
	case "elevenlabs":
		if cfg.ElevenLabsBaseURL == "" {
			cfg.ElevenLabsBaseURL = cleanURL
		}
	case "deepgram":
		if cfg.DeepgramBaseURL == "" {
			cfg.DeepgramBaseURL = cleanURL
		}
	case "bfl":
		if cfg.BFLBaseURL == "" {
			cfg.BFLBaseURL = cleanURL
		}
	case "watsonx":
		if cfg.WatsonxBaseURL == "" {
			cfg.WatsonxBaseURL = cleanURL
		}
	case "openai":
		lower := strings.ToLower(cleanURL)
		if lower != "https://api.openai.com" && lower != "https://api.openai.com/v1" {
			p := reg.ensureProvider(provider)
			p.BaseURL = cleanURL
			p.Protocol = "openai"
			customProviders[provider] = true
		}
	default:
		if preset, ok := compat.LookupPreset(provider); ok {
			if !strings.EqualFold(strings.TrimRight(preset.DefaultBaseURL, "/"), cleanURL) {
				if cfg.ProviderBaseURLs == nil {
					cfg.ProviderBaseURLs = make(map[string]string)
				}
				cfg.ProviderBaseURLs[provider] = cleanURL
			}
			return nil
		}
		*warnings = append(*warnings, fmt.Sprintf(
			"Custom api_base %q for native provider %q is not directly supported; configure a custom protocol: \"openai\" provider if routing through an OpenAI-compatible gateway.",
			cleanURL, provider,
		))
	}
	return nil
}

func applyLiteLLMRouterSettings(
	rs *liteLLMRouterSettings,
	cfg *generatedConfig,
	rawModelMap map[string]string,
	knownModelNames map[string]bool,
	warnings *[]string,
) {
	if strategy := strings.TrimSpace(rs.RoutingStrategy); strategy != "" {
		mapped, ok := mapLiteLLMRoutingStrategy(strategy)
		if !ok {
			*warnings = append(*warnings, fmt.Sprintf(
				"Unsupported LiteLLM routing_strategy %q; defaulted to ogem \"latency\" routing.",
				strategy,
			))
			mapped = routing.StrategyLatency
		}
		cfg.Routing = &generatedRouting{Strategy: mapped}
	}

	mergeLiteLLMFallbacks(rs.Fallbacks, cfg, rawModelMap, knownModelNames)

	if timeoutStr, ok := parseDurationSeconds(rs.Timeout); ok {
		cfg.RequestTimeout = timeoutStr
	}

	if rs.NumRetries > 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"LiteLLM router_settings.num_retries=%d noted; ogem handles failover via fallback_models and retry_interval (%s).",
			rs.NumRetries, cfg.RetryInterval,
		))
	}
}

func mapLiteLLMRoutingStrategy(strategy string) (routing.RoutingStrategy, bool) {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "latency-based-routing", "latency":
		return routing.StrategyLatency, true
	case "cost-based-routing", "cost", "lowest-cost":
		return routing.StrategyCost, true
	case "simple-shuffle", "round-robin", "round_robin":
		return routing.StrategyRoundRobin, true
	case "least-busy", "least-connections", "least_connections":
		return routing.StrategyLeastConnections, true
	case "usage-based-routing", "usage-based-routing-v2", "adaptive":
		return routing.StrategyAdaptive, true
	default:
		return "", false
	}
}

func mergeLiteLLMFallbacks(
	fallbacks []map[string][]string,
	cfg *generatedConfig,
	rawModelMap map[string]string,
	knownModelNames map[string]bool,
) {
	if len(fallbacks) == 0 {
		return
	}
	if cfg.FallbackModels == nil {
		cfg.FallbackModels = make(map[string][]string)
	}
	resolveName := func(raw string) string {
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		if knownModelNames[s] {
			return s
		}
		if resolved, ok := rawModelMap[s]; ok {
			return resolved
		}
		return s
	}

	for _, entry := range fallbacks {
		keys := make([]string, 0, len(entry))
		for k := range entry {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, primary := range keys {
			resolvedPrimary := resolveName(primary)
			if resolvedPrimary == "" {
				continue
			}
			for _, target := range entry[primary] {
				resolvedTarget := resolveName(target)
				if resolvedTarget == "" || resolvedTarget == resolvedPrimary {
					continue
				}
				if !slices.Contains(cfg.FallbackModels[resolvedPrimary], resolvedTarget) {
					cfg.FallbackModels[resolvedPrimary] = append(cfg.FallbackModels[resolvedPrimary], resolvedTarget)
				}
			}
		}
	}
	if len(cfg.FallbackModels) == 0 {
		cfg.FallbackModels = nil
	}
}

func applyLiteLLMGeneralSettings(
	gs *liteLLMGeneral,
	cfg *generatedConfig,
	secrets *secretCollector,
	envVars, envComments map[string]string,
	warnings *[]string,
) error {
	rawMaster := strings.TrimSpace(gs.MasterKey)
	if rawMaster != "" {
		cfg.EnableVirtualKeys = true
		varName, isRef, valid := parseEnvRef(rawMaster)
		if isRef {
			if !valid {
				*warnings = append(*warnings, "general_settings.master_key had a malformed os.environ reference; set MASTER_API_KEY in .env.")
				envVars["MASTER_API_KEY"] = ""
			} else if varName == "MASTER_API_KEY" {
				envVars["MASTER_API_KEY"] = ""
				envComments["MASTER_API_KEY"] = "Master key for virtual key and admin APIs (preserved from os.environ/MASTER_API_KEY)"
			} else {
				envVars["MASTER_API_KEY"] = "${" + varName + "}"
				envComments["MASTER_API_KEY"] = fmt.Sprintf("Master key for virtual key and admin APIs (mapped from os.environ/%s)", varName)
			}
		} else {
			if err := validateSingleLineValue("general_settings.master_key", rawMaster); err != nil {
				return err
			}
			envVars["MASTER_API_KEY"] = rawMaster
			envComments["MASTER_API_KEY"] = "Master key extracted from LiteLLM general_settings.master_key"
			if !slices.Contains(secrets.allLiterals, rawMaster) {
				secrets.allLiterals = append(secrets.allLiterals, rawMaster)
			}
			*warnings = append(*warnings, "Extracted hardcoded general_settings.master_key into MASTER_API_KEY in .env draft (redacted from config.yaml; run chmod 600 .env).")
		}
	}

	if gs.ProxyBatchWriteAt > 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"LiteLLM general_settings.proxy_batch_write_at=%d ignored; ogem tracks metrics and costs in-process without database batch writes.",
			gs.ProxyBatchWriteAt,
		))
	}
	return nil
}

func applyLiteLLMSettings(
	ls *liteLLMSettings,
	cfg *generatedConfig,
	rawModelMap map[string]string,
	knownModelNames map[string]bool,
	warnings *[]string,
) error {
	if ls.Cache {
		cfg.EnableCache = true
		cfg.CacheTTL = defaultCacheTTL
		if ttlRaw, ok := ls.CacheParams["ttl"]; ok {
			if ttlStr, valid := parseDurationSeconds(ttlRaw); valid {
				cfg.CacheTTL = ttlStr
			}
		}
		if hostRaw, ok := ls.CacheParams["host"]; ok {
			host := strings.TrimSpace(fmt.Sprint(hostRaw))
			if host != "" {
				if err := validateSingleLineValue("cache_params.host", host); err != nil {
					return err
				}
				// Never pass os.environ refs or URLs with embedded credentials into valkey_endpoint.
				if _, isRef, _ := parseEnvRef(host); isRef {
					*warnings = append(*warnings, "LiteLLM cache_params.host used an os.environ reference; set VALKEY_ENDPOINT in .env.")
				} else if strings.Contains(host, "://") || strings.Contains(host, "@") {
					parseTarget := host
					if !strings.Contains(parseTarget, "://") {
						parseTarget = "redis://" + parseTarget
					}
					if parsed, err := url.Parse(parseTarget); err == nil && parsed.Host != "" {
						if parsed.User != nil {
							*warnings = append(*warnings, "Stripped embedded credentials from LiteLLM cache_params.host; configure Valkey authentication securely outside config.yaml.")
						}
						cfg.ValkeyEndpoint = parsed.Host
					} else {
						*warnings = append(*warnings, "Skipped unparseable LiteLLM cache_params.host; set VALKEY_ENDPOINT manually.")
					}
				} else {
					port := "6379"
					if portRaw, hasPort := ls.CacheParams["port"]; hasPort {
						if p := strings.TrimSpace(fmt.Sprint(portRaw)); p != "" {
							if _, err := strconv.Atoi(p); err == nil {
								port = p
							}
						}
					}
					if strings.Contains(host, ":") {
						cfg.ValkeyEndpoint = host
					} else {
						cfg.ValkeyEndpoint = net.JoinHostPort(host, port)
					}
				}
			}
		}
		if _, hasPass := ls.CacheParams["password"]; hasPass {
			*warnings = append(*warnings, "LiteLLM cache_params.password was omitted from config.yaml; configure Valkey authentication securely outside config.yaml.")
		}
	}

	mergeLiteLLMFallbacks(ls.Fallbacks, cfg, rawModelMap, knownModelNames)

	if ls.DropParams {
		*warnings = append(*warnings, "LiteLLM litellm_settings.drop_params=true noted; ogem adapts provider-specific parameters natively.")
	}
	if ls.SetVerbose {
		*warnings = append(*warnings, "LiteLLM litellm_settings.set_verbose=true noted; control ogem log verbosity via startup flags/environment.")
	}
	return nil
}
