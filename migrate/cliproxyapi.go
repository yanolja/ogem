package migrate

import (
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/provider/compat"
)

type cliProxyAPIConfig struct {
	Host                string                          `yaml:"host"`
	Port                int                             `yaml:"port"`
	APIKeys             []string                        `yaml:"api-keys"`
	AuthDir             string                          `yaml:"auth-dir"`
	ClaudeAPIKey        []cliProxyProviderEntry         `yaml:"claude-api-key"`
	GeminiAPIKey        []cliProxyProviderEntry         `yaml:"gemini-api-key"`
	CodexAPIKey         []cliProxyProviderEntry         `yaml:"codex-api-key"`
	OpenAIAPIKey        []cliProxyProviderEntry         `yaml:"openai-api-key"`
	OpenAICompatibility []cliProxyOpenAICompatEntry     `yaml:"openai-compatibility"`
	OAuthModelAlias     map[string][]cliProxyAliasEntry `yaml:"oauth-model-alias"`
}

type cliProxyProviderEntry struct {
	APIKey  string               `yaml:"api-key"`
	BaseURL string               `yaml:"base-url"`
	Prefix  string               `yaml:"prefix"`
	Models  []cliProxyModelEntry `yaml:"models"`
}

type cliProxyOpenAICompatEntry struct {
	Name          string                `yaml:"name"`
	BaseURL       string                `yaml:"base-url"`
	Prefix        string                `yaml:"prefix"`
	APIKeyEntries []cliProxyAPIKeyEntry `yaml:"api-key-entries"`
	Models        []cliProxyModelEntry  `yaml:"models"`
}

type cliProxyAPIKeyEntry struct {
	APIKey string `yaml:"api-key"`
}

type cliProxyModelEntry struct {
	Name  string `yaml:"name"`
	Alias string `yaml:"alias"`
}

type cliProxyAliasEntry struct {
	Name  string `yaml:"name"`
	Alias string `yaml:"alias"`
	Fork  bool   `yaml:"fork"`
}

const oauthImportWarning = "Consumer OAuth subscription credentials (oauth-model-alias / auth-dir) are not imported by ogem; " +
	"model aliases were migrated, and we recommend configuring official provider API keys, multi-account KeyPool (<PROVIDER>_API_KEYS), or GCP Application Default Credentials (ADC)."

// FromCLIProxyAPI translates a CLIProxyAPI config.yaml into an ogem config.yaml
// and a separate .env credential draft.
//
// Security invariant: raw API keys and gateway keys are never embedded into the
// generated ConfigYAML, Warnings, or Summary. Multiple keys per provider are
// grouped into comma-separated <PROVIDER>_API_KEYS entries in EnvDraft.
func FromCLIProxyAPI(data []byte) (*MigrationResult, error) {
	if len(data) > maxImportConfigBytes {
		return nil, fmt.Errorf("cliproxyapi config exceeds maximum size of %d bytes", maxImportConfigBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("cliproxyapi config is empty")
	}

	var src cliProxyAPIConfig
	if err := yaml.Unmarshal(data, &src); err != nil {
		return nil, fmt.Errorf("failed to parse cliproxyapi YAML: %w", err)
	}

	if src.Port < 0 || src.Port > 65535 {
		return nil, fmt.Errorf("invalid cliproxyapi port %d: must be in 0..65535", src.Port)
	}

	hasAnySection := len(src.ClaudeAPIKey) > 0 ||
		len(src.GeminiAPIKey) > 0 ||
		len(src.CodexAPIKey) > 0 ||
		len(src.OpenAIAPIKey) > 0 ||
		len(src.OpenAICompatibility) > 0 ||
		len(src.OAuthModelAlias) > 0 ||
		len(src.APIKeys) > 0
	if !hasAnySection {
		return nil, fmt.Errorf("cliproxyapi config contains no recognizable provider, alias, or key entries")
	}

	port := src.Port
	if port == 0 {
		port = defaultProxyPort
	}

	cfg := &generatedConfig{
		Port:                 port,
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
	var warnings []string
	migratedModels := 0

	if host := strings.TrimSpace(src.Host); host != "" && host != "0.0.0.0" && host != "::" {
		if err := validateSingleLineValue("host", host); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf(
			"CLIProxyAPI host=%q noted; ogem listens on :%d (place behind a reverse proxy or loopback firewall if restricting bind interface).",
			host, port,
		))
	}

	// Gateway client keys -> OPEN_GEMINI_API_KEY (never written to config.yaml).
	if err := handleCLIProxyGatewayKeys(src.APIKeys, cfg, secrets, envVars, envComments, &warnings); err != nil {
		return nil, err
	}

	// Native provider sections: Claude, Gemini (Studio), Codex/OpenAI.
	n, err := migrateCLIProxyNativeSection("claude", src.ClaudeAPIKey, reg, secrets, customProviders, modelAliases, &warnings)
	if err != nil {
		return nil, err
	}
	migratedModels += n

	n, err = migrateCLIProxyNativeSection("studio", src.GeminiAPIKey, reg, secrets, customProviders, modelAliases, &warnings)
	if err != nil {
		return nil, err
	}
	migratedModels += n

	openAIEntries := make([]cliProxyProviderEntry, 0, len(src.CodexAPIKey)+len(src.OpenAIAPIKey))
	openAIEntries = append(openAIEntries, src.CodexAPIKey...)
	openAIEntries = append(openAIEntries, src.OpenAIAPIKey...)
	n, err = migrateCLIProxyNativeSection("openai", openAIEntries, reg, secrets, customProviders, modelAliases, &warnings)
	if err != nil {
		return nil, err
	}
	migratedModels += n

	// Custom openai-compatibility providers -> base_url + protocol: "openai" + api_key_env.
	n, err = migrateCLIProxyOpenAICompat(src.OpenAICompatibility, reg, secrets, customProviders, modelAliases, &warnings)
	if err != nil {
		return nil, err
	}
	migratedModels += n

	// OAuth model aliases -> model_aliases + explicit consumer OAuth warning.
	oauthWarned := false
	if len(src.OAuthModelAlias) > 0 {
		if err := migrateCLIProxyOAuthAliases(src.OAuthModelAlias, modelAliases, &warnings); err != nil {
			return nil, err
		}
		warnings = append(warnings, oauthImportWarning)
		oauthWarned = true
	}
	if strings.TrimSpace(src.AuthDir) != "" && !oauthWarned {
		warnings = append(warnings, oauthImportWarning)
	}

	providers := reg.sortedProviders()
	secrets.materialize(providers, customProviders, envVars, envComments, &warnings)

	for name := range customProviders {
		p := reg.ensureProvider(name)
		if p.Protocol == "" {
			p.Protocol = "openai"
		}
		if envName := secrets.customKeyEnvs[name]; envName != "" {
			p.APIKeyEnv = envName
		}
	}

	cfg.Providers = reg.providers
	if len(modelAliases) > 0 {
		cfg.ModelAliases = modelAliases
	}

	header := "# Generated by ogem migrate --from cliproxyapi\n" +
		"# Secrets have been stripped from this file and placed in the companion .env draft (chmod 600 .env).\n"
	configYAML, err := renderConfigYAML(header, cfg)
	if err != nil {
		return nil, err
	}

	envLines, envDraft := buildEnvDraft("migrate --from cliproxyapi", envVars, envComments)
	summary := buildMigrationSummary("CLIProxyAPI", providers, migratedModels, len(modelAliases), len(warnings))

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

func handleCLIProxyGatewayKeys(
	rawKeys []string,
	cfg *generatedConfig,
	secrets *secretCollector,
	envVars, envComments map[string]string,
	warnings *[]string,
) error {
	var cleanKeys []string
	for _, raw := range rawKeys {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		if err := validateSingleLineValue("api-keys entry", k); err != nil {
			return err
		}
		if !slices.Contains(cleanKeys, k) {
			cleanKeys = append(cleanKeys, k)
		}
	}
	if len(cleanKeys) == 0 {
		return nil
	}

	first := cleanKeys[0]
	varName, isRef, valid := parseEnvRef(first)
	if isRef && valid {
		if varName == "OPEN_GEMINI_API_KEY" {
			envVars["OPEN_GEMINI_API_KEY"] = ""
		} else {
			envVars["OPEN_GEMINI_API_KEY"] = "${" + varName + "}"
		}
		envComments["OPEN_GEMINI_API_KEY"] = fmt.Sprintf("Gateway client key (mapped from os.environ/%s)", varName)
		return nil
	}

	for _, k := range cleanKeys {
		if !slices.Contains(secrets.allLiterals, k) {
			secrets.allLiterals = append(secrets.allLiterals, k)
		}
	}

	envVars["OPEN_GEMINI_API_KEY"] = first
	envComments["OPEN_GEMINI_API_KEY"] = "Gateway client API key extracted from CLIProxyAPI api-keys"
	if len(cleanKeys) > 1 {
		cfg.EnableVirtualKeys = true
		envVars["MASTER_API_KEY"] = ""
		envComments["MASTER_API_KEY"] = "Set a master key to manage additional virtual client keys via POST /v1/keys"
		*warnings = append(*warnings, fmt.Sprintf(
			"CLIProxyAPI configured %d gateway api-keys; extracted the primary key into OPEN_GEMINI_API_KEY in .env draft (redacted from config.yaml) and enabled virtual keys for provisioning additional client keys.",
			len(cleanKeys),
		))
	} else {
		*warnings = append(*warnings, "Extracted gateway api-key into OPEN_GEMINI_API_KEY in .env draft (redacted from config.yaml; run chmod 600 .env).")
	}
	return nil
}

func migrateCLIProxyNativeSection(
	provider string,
	entries []cliProxyProviderEntry,
	reg *providerModelRegistry,
	secrets *secretCollector,
	customProviders map[string]bool,
	modelAliases map[string]string,
	warnings *[]string,
) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	region := lookupProviderEnvSpec(provider).DefaultRegion
	explicitModels := 0
	var customBaseURL string

	for _, entry := range entries {
		if err := collectCLIProxyKey(provider, entry.APIKey, secrets, warnings); err != nil {
			return 0, err
		}

		if rawURL := strings.TrimSpace(entry.BaseURL); rawURL != "" {
			cleanURL, err := validateHTTPURL(rawURL)
			if err != nil {
				return 0, fmt.Errorf("invalid base-url for %s: %w", provider, err)
			}
			if customBaseURL == "" {
				customBaseURL = cleanURL
			} else if !strings.EqualFold(customBaseURL, cleanURL) {
				*warnings = append(*warnings, fmt.Sprintf(
					"Multiple base-url values configured for provider %q; keeping %q and ignoring %q.",
					provider, customBaseURL, cleanURL,
				))
			}
		}

		prefix := strings.Trim(strings.TrimSpace(entry.Prefix), "/")
		if err := validateSingleLineValue("prefix", prefix); err != nil {
			return 0, err
		}

		for _, m := range entry.Models {
			added, err := registerCLIProxyModel(provider, region, prefix, m, reg, modelAliases, warnings)
			if err != nil {
				return 0, err
			}
			if added {
				explicitModels++
			}
		}
	}

	if customBaseURL != "" {
		if provider == "openai" {
			lower := strings.ToLower(customBaseURL)
			if lower != "https://api.openai.com" && lower != "https://api.openai.com/v1" {
				p := reg.ensureProvider(provider)
				p.BaseURL = customBaseURL
				p.Protocol = "openai"
				customProviders[provider] = true
			}
		} else {
			*warnings = append(*warnings, fmt.Sprintf(
				"Custom base-url %q on native provider %q was not applied; ogem's native %q endpoint uses the official upstream URL (configure a custom protocol: \"openai\" provider for OpenAI-compatible relays).",
				customBaseURL, provider, provider,
			))
		}
	}

	if explicitModels == 0 {
		defaults := starterModelsForProvider(provider)
		for _, m := range defaults {
			if reg.addModel(provider, region, m) {
				explicitModels++
			}
		}
		*warnings = append(*warnings, fmt.Sprintf(
			"No explicit models listed for provider %q; populated %d starter model(s) in config.yaml.",
			provider, explicitModels,
		))
	}

	return explicitModels, nil
}

func migrateCLIProxyOpenAICompat(
	entries []cliProxyOpenAICompatEntry,
	reg *providerModelRegistry,
	secrets *secretCollector,
	customProviders map[string]bool,
	modelAliases map[string]string,
	warnings *[]string,
) (int, error) {
	migrated := 0
	for idx, entry := range entries {
		rawName := strings.TrimSpace(entry.Name)
		if err := validateSingleLineValue("openai-compatibility.name", rawName); err != nil {
			return 0, err
		}
		provider := sanitizeProviderName(rawName)
		if provider == "" {
			if strings.TrimSpace(entry.BaseURL) != "" {
				provider = deriveProviderNameFromURL(entry.BaseURL)
			} else {
				*warnings = append(*warnings, fmt.Sprintf("Skipped openai-compatibility[%d]: missing both name and base-url.", idx))
				continue
			}
		}

		rawURL := strings.TrimSpace(entry.BaseURL)
		if rawURL == "" {
			if preset, ok := compat.LookupPreset(provider); ok {
				rawURL = preset.DefaultBaseURL
			} else {
				*warnings = append(*warnings, fmt.Sprintf("Skipped openai-compatibility provider %q: missing base-url.", provider))
				continue
			}
		}

		cleanURL, err := validateHTTPURL(rawURL)
		if err != nil {
			return 0, fmt.Errorf("invalid base-url for openai-compatibility provider %q: %w", provider, err)
		}

		p := reg.ensureProvider(provider)
		p.BaseURL = cleanURL
		p.Protocol = "openai"
		customProviders[provider] = true
		reg.ensureRegion(provider, provider)

		for _, keyEntry := range entry.APIKeyEntries {
			if err := collectCLIProxyKey(provider, keyEntry.APIKey, secrets, warnings); err != nil {
				return 0, err
			}
		}

		prefix := strings.Trim(strings.TrimSpace(entry.Prefix), "/")
		if err := validateSingleLineValue("openai-compatibility.prefix", prefix); err != nil {
			return 0, err
		}

		entryModels := 0
		for _, m := range entry.Models {
			added, err := registerCLIProxyModel(provider, provider, prefix, m, reg, modelAliases, warnings)
			if err != nil {
				return 0, err
			}
			if added {
				entryModels++
				migrated++
			}
		}
		if entryModels == 0 {
			*warnings = append(*warnings, fmt.Sprintf(
				"Custom openai-compatibility provider %q has no explicit models; add models under providers.%s.regions.%s.models.",
				provider, provider, provider,
			))
		}
	}
	return migrated, nil
}

func collectCLIProxyKey(provider, rawKey string, secrets *secretCollector, warnings *[]string) error {
	trimmed := strings.TrimSpace(rawKey)
	if trimmed == "" {
		return nil
	}
	varName, isRef, valid := parseEnvRef(trimmed)
	if isRef {
		if !valid {
			*warnings = append(*warnings, fmt.Sprintf("Provider %q has malformed env reference; skipped.", provider))
			return nil
		}
		secrets.addEnvHint(provider, varName)
		return nil
	}
	return secrets.addLiteral(provider, trimmed)
}

func registerCLIProxyModel(
	provider, region, prefix string,
	m cliProxyModelEntry,
	reg *providerModelRegistry,
	modelAliases map[string]string,
	warnings *[]string,
) (bool, error) {
	name := strings.TrimSpace(m.Name)
	alias := strings.TrimSpace(m.Alias)
	if name == "" {
		return false, nil
	}
	if err := validateSingleLineValue("model name", name); err != nil {
		return false, err
	}
	if err := validateSingleLineValue("model alias", alias); err != nil {
		return false, err
	}

	added := reg.addModel(provider, region, &generatedModel{
		Name:    name,
		RateKey: name,
	})

	recordAlias := func(k, target string) {
		if k == "" || k == target {
			return
		}
		if existing, exists := modelAliases[k]; exists && existing != target {
			*warnings = append(*warnings, fmt.Sprintf(
				"Model alias %q maps to multiple targets (%q and %q); keeping %q.",
				k, existing, target, existing,
			))
			return
		}
		modelAliases[k] = target
	}

	if alias != "" {
		recordAlias(alias, name)
	}
	if prefix != "" {
		recordAlias(prefix+"/"+name, name)
		if alias != "" {
			recordAlias(prefix+"/"+alias, name)
		}
	}
	return added, nil
}

func migrateCLIProxyOAuthAliases(
	groups map[string][]cliProxyAliasEntry,
	modelAliases map[string]string,
	warnings *[]string,
) error {
	groupNames := make([]string, 0, len(groups))
	for k := range groups {
		groupNames = append(groupNames, k)
	}
	sort.Strings(groupNames)

	for _, group := range groupNames {
		for _, entry := range groups[group] {
			name := strings.TrimSpace(entry.Name)
			alias := strings.TrimSpace(entry.Alias)
			if name == "" || alias == "" || alias == name {
				continue
			}
			if err := validateSingleLineValue("oauth-model-alias.name", name); err != nil {
				return err
			}
			if err := validateSingleLineValue("oauth-model-alias.alias", alias); err != nil {
				return err
			}
			if existing, exists := modelAliases[alias]; exists && existing != name {
				*warnings = append(*warnings, fmt.Sprintf(
					"OAuth model alias %q (group %q) conflicts with existing target %q; keeping %q.",
					alias, group, existing, existing,
				))
				continue
			}
			modelAliases[alias] = name
		}
	}
	return nil
}
