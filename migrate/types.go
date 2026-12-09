package migrate

import (
	"bytes"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
)

const (
	// maxImportConfigBytes bounds YAML config inputs to fail closed against oversized payloads.
	maxImportConfigBytes = 10 << 20 // 10 MiB

	defaultProxyPort       = 8080
	defaultRetryInterval   = "1m"
	defaultPingInterval    = "0"
	defaultShutdownTimeout = "30s"
	defaultRequestTimeout  = "120s"
	defaultCacheTTL        = "5m"
	defaultBedrockRegion   = "us-east-1"
	defaultVertexRegion    = "us-central1"
	defaultWatsonxRegion   = "us-south"
	defaultModelGardenReg  = "global"
	defaultAzureAPIVersion = "2025-04-01-preview"
)

// MigrationResult captures the pure output of migrating a third-party gateway
// configuration into ogem's config.yaml and a separate .env credential draft.
//
// Security invariant: raw API keys and master tokens are NEVER placed inside
// ConfigYAML, Warnings, or Summary. Extracted secrets appear solely in EnvVars,
// EnvLines, and EnvDraft.
type MigrationResult struct {
	ConfigYAML     string            `json:"config_yaml"`
	EnvDraft       string            `json:"env_draft"`
	EnvVars        map[string]string `json:"env_vars"`
	EnvLines       []string          `json:"env_lines"`
	ModelAliases   map[string]string `json:"model_aliases,omitempty"`
	Warnings       []string          `json:"warnings,omitempty"`
	Summary        string            `json:"summary"`
	MigratedModels int               `json:"migrated_models"`
	Providers      []string          `json:"providers"`
}

// generatedConfig mirrors config.Config's YAML schema with omitempty tags so
// rendered configs stay concise and always unmarshal cleanly into config.Config.
type generatedConfig struct {
	Port                 int                           `yaml:"port"`
	ValkeyEndpoint       string                        `yaml:"valkey_endpoint,omitempty"`
	AllowUnauthenticated bool                          `yaml:"allow_unauthenticated"`
	EnableVirtualKeys    bool                          `yaml:"enable_virtual_keys,omitempty"`
	EnableMetrics        bool                          `yaml:"enable_metrics"`
	EnableCache          bool                          `yaml:"enable_cache,omitempty"`
	CacheTTL             string                        `yaml:"cache_ttl,omitempty"`
	RetryInterval        string                        `yaml:"retry_interval,omitempty"`
	PingInterval         string                        `yaml:"ping_interval,omitempty"`
	ShutdownTimeout      string                        `yaml:"shutdown_timeout,omitempty"`
	RequestTimeout       string                        `yaml:"request_timeout,omitempty"`
	GoogleCloudProject   string                        `yaml:"google_cloud_project,omitempty"`
	AzureBaseURL         string                        `yaml:"azure_base_url,omitempty"`
	AzureAPIVersion      string                        `yaml:"azure_api_version,omitempty"`
	AzureDeployments     map[string]string             `yaml:"azure_deployments,omitempty"`
	BedrockRegion        string                        `yaml:"bedrock_region,omitempty"`
	HuggingFaceBaseURL   string                        `yaml:"huggingface_base_url,omitempty"`
	ModelGardenProject   string                        `yaml:"model_garden_project,omitempty"`
	ModelGardenRegion    string                        `yaml:"model_garden_region,omitempty"`
	ElevenLabsBaseURL    string                        `yaml:"elevenlabs_base_url,omitempty"`
	DeepgramBaseURL      string                        `yaml:"deepgram_base_url,omitempty"`
	BFLBaseURL           string                        `yaml:"bfl_base_url,omitempty"`
	WatsonxProjectID     string                        `yaml:"watsonx_project_id,omitempty"`
	WatsonxBaseURL       string                        `yaml:"watsonx_base_url,omitempty"`
	WatsonxIAMURL        string                        `yaml:"watsonx_iam_url,omitempty"`
	ProviderBaseURLs     map[string]string             `yaml:"provider_base_urls,omitempty"`
	Routing              *generatedRouting             `yaml:"routing,omitempty"`
	ModelAliases         map[string]string             `yaml:"model_aliases,omitempty"`
	FallbackModels       map[string][]string           `yaml:"fallback_models,omitempty"`
	Providers            map[string]*generatedProvider `yaml:"providers"`
}

type generatedRouting struct {
	Strategy routing.RoutingStrategy `yaml:"strategy"`
}

type generatedProvider struct {
	BaseURL   string                      `yaml:"base_url,omitempty"`
	Protocol  string                      `yaml:"protocol,omitempty"`
	APIKeyEnv string                      `yaml:"api_key_env,omitempty"`
	Regions   map[string]*generatedRegion `yaml:"regions"`
}

type generatedRegion struct {
	Models []*generatedModel `yaml:"models,omitempty"`
}

type generatedModel struct {
	Name       string   `yaml:"name"`
	OtherNames []string `yaml:"other_names,omitempty"`
	RateKey    string   `yaml:"rate_key,omitempty"`
	RPM        int      `yaml:"rpm,omitempty"`
	TPM        int      `yaml:"tpm,omitempty"`
}

type providerEnvSpec struct {
	SingleEnv      string
	MultiEnv       string
	BaseURLEnv     string
	RequiresAPIKey bool
	DefaultRegion  string
}

var nativeProviders = map[string]providerEnvSpec{
	"openai":      {SingleEnv: "OPENAI_API_KEY", MultiEnv: "OPENAI_API_KEYS", RequiresAPIKey: true, DefaultRegion: "openai"},
	"claude":      {SingleEnv: "CLAUDE_API_KEY", MultiEnv: "CLAUDE_API_KEYS", RequiresAPIKey: true, DefaultRegion: "claude"},
	"studio":      {SingleEnv: "GENAI_STUDIO_API_KEY", MultiEnv: "GENAI_STUDIO_API_KEYS", RequiresAPIKey: true, DefaultRegion: "studio"},
	"vertex":      {RequiresAPIKey: false, DefaultRegion: defaultVertexRegion},
	"modelgarden": {RequiresAPIKey: false, DefaultRegion: defaultModelGardenReg},
	"bedrock":     {RequiresAPIKey: false, DefaultRegion: defaultBedrockRegion},
	"azure":       {SingleEnv: "AZURE_OPENAI_API_KEY", MultiEnv: "AZURE_OPENAI_API_KEYS", BaseURLEnv: "AZURE_OPENAI_ENDPOINT", RequiresAPIKey: true, DefaultRegion: "azure"},
	"mistral":     {SingleEnv: "MISTRAL_API_KEY", MultiEnv: "MISTRAL_API_KEYS", RequiresAPIKey: true, DefaultRegion: "mistral"},
	"xai":         {SingleEnv: "XAI_API_KEY", MultiEnv: "XAI_API_KEYS", RequiresAPIKey: true, DefaultRegion: "xai"},
	"groq":        {SingleEnv: "GROQ_API_KEY", MultiEnv: "GROQ_API_KEYS", RequiresAPIKey: true, DefaultRegion: "groq"},
	"cohere":      {SingleEnv: "COHERE_API_KEY", MultiEnv: "COHERE_API_KEYS", RequiresAPIKey: true, DefaultRegion: "cohere"},
	"openrouter":  {SingleEnv: "OPENROUTER_API_KEY", MultiEnv: "OPENROUTER_API_KEYS", RequiresAPIKey: true, DefaultRegion: "openrouter"},
	"huggingface": {SingleEnv: "HUGGINGFACE_API_KEY", MultiEnv: "HUGGINGFACE_API_KEYS", BaseURLEnv: "HUGGINGFACE_BASE_URL", RequiresAPIKey: true, DefaultRegion: "huggingface"},
	"elevenlabs":  {SingleEnv: "ELEVENLABS_API_KEY", MultiEnv: "ELEVENLABS_API_KEYS", BaseURLEnv: "ELEVENLABS_BASE_URL", RequiresAPIKey: true, DefaultRegion: "elevenlabs"},
	"deepgram":    {SingleEnv: "DEEPGRAM_API_KEY", MultiEnv: "DEEPGRAM_API_KEYS", BaseURLEnv: "DEEPGRAM_BASE_URL", RequiresAPIKey: true, DefaultRegion: "deepgram"},
	"bfl":         {SingleEnv: "BFL_API_KEY", MultiEnv: "BFL_API_KEYS", BaseURLEnv: "BFL_BASE_URL", RequiresAPIKey: true, DefaultRegion: "bfl"},
	"watsonx":     {SingleEnv: "WATSONX_API_KEY", MultiEnv: "WATSONX_API_KEYS", BaseURLEnv: "WATSONX_BASE_URL", RequiresAPIKey: true, DefaultRegion: defaultWatsonxRegion},
}

func canonicalNativeProvider(provider string) string {
	name := strings.ToLower(strings.TrimSpace(provider))
	if name == "vclaude" {
		return "vertex"
	}
	return name
}

func lookupProviderEnvSpec(provider string) providerEnvSpec {
	name := canonicalNativeProvider(provider)
	if spec, ok := nativeProviders[name]; ok {
		return spec
	}
	if preset, ok := compat.LookupPreset(name); ok {
		upper := strings.ToUpper(preset.Name)
		return providerEnvSpec{
			SingleEnv:      preset.EnvAPIKey,
			MultiEnv:       upper + "_API_KEYS",
			BaseURLEnv:     preset.EnvBaseURL,
			RequiresAPIKey: preset.RequiresAPIKey,
			DefaultRegion:  preset.Name,
		}
	}
	prefix := sanitizeEnvPrefix(name)
	if prefix == "" {
		prefix = "CUSTOM_PROVIDER"
	}
	return providerEnvSpec{
		SingleEnv:      prefix + "_API_KEY",
		MultiEnv:       prefix + "_API_KEYS",
		BaseURLEnv:     prefix + "_BASE_URL",
		RequiresAPIKey: true,
		DefaultRegion:  name,
	}
}

func isNativeProvider(name string) bool {
	_, ok := nativeProviders[canonicalNativeProvider(name)]
	return ok
}

func isKnownProvider(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if isNativeProvider(n) {
		return true
	}
	_, ok := compat.LookupPreset(n)
	return ok
}

// sanitizeProviderName normalizes a custom provider name into a lowercase
// identifier safe for YAML map keys, region names, and env var derivation.
func sanitizeProviderName(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(lower))
	lastUnderscore := false
	for _, r := range lower {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastUnderscore = false
		case r == '_' || r == '-' || r == '.' || r == ' ' || r == '/':
			if b.Len() > 0 && !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	return strings.Trim(b.String(), "_")
}

// sanitizeEnvPrefix converts a provider identifier into an uppercase POSIX env var prefix.
func sanitizeEnvPrefix(raw string) string {
	s := strings.ToUpper(sanitizeProviderName(raw))
	if s == "" {
		return ""
	}
	if s[0] >= '0' && s[0] <= '9' {
		return "P_" + s
	}
	return s
}

func isValidEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// parseEnvRef detects LiteLLM-style "os.environ/VAR_NAME" or "os.getenv/VAR_NAME"
// references and returns the referenced variable name without dereferencing it.
func parseEnvRef(raw string) (varName string, isRef bool, valid bool) {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	var rest string
	switch {
	case strings.HasPrefix(lower, "os.environ/"):
		rest = strings.TrimSpace(trimmed[len("os.environ/"):])
	case strings.HasPrefix(lower, "os.getenv/"):
		rest = strings.TrimSpace(trimmed[len("os.getenv/"):])
	default:
		return "", false, false
	}
	return rest, true, isValidEnvVarName(rest)
}

// validateSingleLineValue rejects control characters that could inject new lines
// or corrupt shell / .env output.
func validateSingleLineValue(fieldName, val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("%s contains disallowed control characters", fieldName)
	}
	return nil
}

func validateHTTPURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if err := validateSingleLineValue("url", trimmed); err != nil {
		return "", err
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", trimmed, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("invalid URL %q: must use http or https with a host", trimmed)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("invalid URL %q: embedded userinfo credentials are not permitted", trimmed)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// formatEnvLine encodes a single KEY=VALUE entry for a .env file.
// Env references like ${VAR} remain unquoted so .env loaders expand them;
// literal values containing shell/dotenv metacharacters are single-quoted.
func formatEnvLine(key, val string) string {
	if val == "" {
		return key + "="
	}
	if isBraceEnvRef(val) {
		return key + "=" + val
	}
	if needsDotEnvQuoting(val) {
		return key + "=" + quoteSH(val)
	}
	return key + "=" + val
}

func isBraceEnvRef(val string) bool {
	if !strings.HasPrefix(val, "${") || !strings.HasSuffix(val, "}") {
		return false
	}
	inner := val[2 : len(val)-1]
	return isValidEnvVarName(inner)
}

func needsDotEnvQuoting(val string) bool {
	for _, r := range val {
		switch r {
		case ' ', '\t', '#', '\'', '"', '$', '`', '\\', ';', '&', '|', '<', '>', '(', ')', '!', '*':
			return true
		}
	}
	return false
}

// buildEnvDraft produces deterministic sorted EnvLines and a complete .env draft
// including chmod 0600 guidance.
func buildEnvDraft(source string, envVars map[string]string, envComments map[string]string) ([]string, string) {
	keys := orderedEnvKeys(envVars)
	lines := make([]string, 0, len(keys))
	var draft strings.Builder
	draft.WriteString("# Generated by ogem ")
	draft.WriteString(source)
	draft.WriteString("\n")
	draft.WriteString("# Security: restrict permissions before use -> chmod 600 .env\n")
	draft.WriteString("# Never commit .env files containing API credentials to version control.\n\n")

	for _, k := range keys {
		line := formatEnvLine(k, envVars[k])
		lines = append(lines, line)
		if comment := strings.TrimSpace(envComments[k]); comment != "" {
			draft.WriteString("# ")
			draft.WriteString(comment)
			draft.WriteString("\n")
		}
		draft.WriteString(line)
		draft.WriteString("\n")
	}
	return lines, draft.String()
}

var priorityEnvKeys = []string{
	"PORT",
	"OPEN_GEMINI_API_KEY",
	"MASTER_API_KEY",
	"ALLOW_UNAUTHENTICATED",
}

func orderedEnvKeys(envVars map[string]string) []string {
	keys := make([]string, 0, len(envVars))
	seen := make(map[string]struct{}, len(priorityEnvKeys))
	for _, pk := range priorityEnvKeys {
		if _, ok := envVars[pk]; ok {
			keys = append(keys, pk)
			seen[pk] = struct{}{}
		}
	}
	rest := make([]string, 0, len(envVars))
	for k := range envVars {
		if _, ok := seen[k]; !ok {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

func renderConfigYAML(header string, cfg *generatedConfig) (string, error) {
	var buf bytes.Buffer
	if header != "" {
		buf.WriteString(header)
		if !strings.HasSuffix(header, "\n") {
			buf.WriteByte('\n')
		}
	}
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		_ = enc.Close()
		return "", fmt.Errorf("failed to marshal ogem config YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("failed to finalize ogem config YAML: %w", err)
	}
	return buf.String(), nil
}

// providerModelRegistry accumulates providers, regions, and deduplicated models
// while tracking literal secrets separately from config output.
type providerModelRegistry struct {
	providers map[string]*generatedProvider
	seen      map[string]*generatedModel // key: provider\x00region\x00model
}

func newProviderModelRegistry() *providerModelRegistry {
	return &providerModelRegistry{
		providers: make(map[string]*generatedProvider),
		seen:      make(map[string]*generatedModel),
	}
}

func (r *providerModelRegistry) ensureProvider(providerName string) *generatedProvider {
	p, ok := r.providers[providerName]
	if !ok {
		p = &generatedProvider{
			Regions: make(map[string]*generatedRegion),
		}
		r.providers[providerName] = p
	}
	return p
}

func (r *providerModelRegistry) ensureRegion(providerName, region string) *generatedRegion {
	p := r.ensureProvider(providerName)
	reg, ok := p.Regions[region]
	if !ok {
		reg = &generatedRegion{}
		p.Regions[region] = reg
	}
	return reg
}

func (r *providerModelRegistry) addModel(providerName, region string, m *generatedModel) bool {
	reg := r.ensureRegion(providerName, region)
	dedupKey := providerName + "\x00" + region + "\x00" + m.Name
	if existing, ok := r.seen[dedupKey]; ok {
		if m.RPM > existing.RPM {
			existing.RPM = m.RPM
		}
		if m.TPM > existing.TPM {
			existing.TPM = m.TPM
		}
		for _, alias := range m.OtherNames {
			if alias != "" && alias != existing.Name && !slices.Contains(existing.OtherNames, alias) {
				existing.OtherNames = append(existing.OtherNames, alias)
			}
		}
		return false
	}
	if m.RateKey == "" {
		m.RateKey = m.Name
	}
	r.seen[dedupKey] = m
	reg.Models = append(reg.Models, m)
	return true
}

func (r *providerModelRegistry) sortedProviders() []string {
	out := make([]string, 0, len(r.providers))
	for name := range r.providers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// secretCollector accumulates per-provider literal API keys and env var hints
// without ever embedding raw secrets into config.yaml or warnings.
type secretCollector struct {
	literalKeys   map[string][]string // provider -> deduplicated literal keys in encounter order
	envHints      map[string][]string // provider -> deduplicated os.environ/VAR references
	allLiterals   []string            // every literal secret extracted (for leak verification)
	customKeyEnvs map[string]string   // provider -> resolved env var name
}

func newSecretCollector() *secretCollector {
	return &secretCollector{
		literalKeys:   make(map[string][]string),
		envHints:      make(map[string][]string),
		customKeyEnvs: make(map[string]string),
	}
}

func (s *secretCollector) addLiteral(provider, secret string) error {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return nil
	}
	if err := validateSingleLineValue("api_key for "+provider, trimmed); err != nil {
		return err
	}
	if !slices.Contains(s.literalKeys[provider], trimmed) {
		s.literalKeys[provider] = append(s.literalKeys[provider], trimmed)
	}
	if !slices.Contains(s.allLiterals, trimmed) {
		s.allLiterals = append(s.allLiterals, trimmed)
	}
	return nil
}

func (s *secretCollector) addEnvHint(provider, varName string) {
	if varName == "" {
		return
	}
	if !slices.Contains(s.envHints[provider], varName) {
		s.envHints[provider] = append(s.envHints[provider], varName)
	}
}

// materialize writes all collected provider keys/hints into envVars and envComments,
// emitting redacted warnings whenever hardcoded literal secrets were extracted.
func (s *secretCollector) materialize(
	providers []string,
	customProviders map[string]bool,
	envVars map[string]string,
	envComments map[string]string,
	warnings *[]string,
) {
	for _, provider := range providers {
		spec := lookupProviderEnvSpec(provider)
		lits := s.literalKeys[provider]
		hints := s.envHints[provider]

		switch {
		case len(lits) > 1:
			envName := spec.MultiEnv
			envVars[envName] = strings.Join(lits, ",")
			envComments[envName] = fmt.Sprintf("Multi-account KeyPool for %s (%d keys extracted from source config)", provider, len(lits))
			s.customKeyEnvs[provider] = envName
			*warnings = append(*warnings, fmt.Sprintf(
				"Extracted %d hardcoded API keys for provider %q into %s in .env draft (redacted from config.yaml; run chmod 600 .env).",
				len(lits), provider, envName,
			))
		case len(lits) == 1:
			envName := spec.SingleEnv
			envVars[envName] = lits[0]
			envComments[envName] = fmt.Sprintf("API key for %s (extracted from source config)", provider)
			s.customKeyEnvs[provider] = envName
			*warnings = append(*warnings, fmt.Sprintf(
				"Extracted hardcoded API key for provider %q into %s in .env draft (redacted from config.yaml; run chmod 600 .env).",
				provider, envName,
			))
		case len(hints) > 0:
			primaryHint := hints[0]
			if customProviders[provider] {
				envVars[primaryHint] = ""
				envComments[primaryHint] = fmt.Sprintf("Referenced via os.environ/%s for custom provider %s", primaryHint, provider)
				s.customKeyEnvs[provider] = primaryHint
			} else if spec.SingleEnv != "" {
				if primaryHint == spec.SingleEnv {
					envVars[spec.SingleEnv] = ""
					envComments[spec.SingleEnv] = fmt.Sprintf("Preserved from os.environ/%s", primaryHint)
				} else {
					envVars[spec.SingleEnv] = "${" + primaryHint + "}"
					envComments[spec.SingleEnv] = fmt.Sprintf("Mapped from os.environ/%s to ogem's %s", primaryHint, spec.SingleEnv)
					*warnings = append(*warnings, fmt.Sprintf(
						"Provider %q referenced os.environ/%s; mapped to %s=${%s} in .env draft.",
						provider, primaryHint, spec.SingleEnv, primaryHint,
					))
				}
				s.customKeyEnvs[provider] = spec.SingleEnv
			}
		default:
			if spec.RequiresAPIKey && spec.SingleEnv != "" && !customProviders[provider] {
				if _, exists := envVars[spec.SingleEnv]; !exists {
					envVars[spec.SingleEnv] = ""
					envComments[spec.SingleEnv] = fmt.Sprintf("API key for %s", provider)
				}
				s.customKeyEnvs[provider] = spec.SingleEnv
			}
		}
	}
}

// verifyNoSecretLeak enforces the hard security invariant that no extracted
// literal secret ever appears in ConfigYAML, Warnings, or Summary.
func verifyNoSecretLeak(res *MigrationResult, literals []string) error {
	for _, secret := range literals {
		if len(secret) < 6 {
			continue
		}
		if strings.Contains(res.ConfigYAML, secret) {
			return fmt.Errorf("security invariant violated: raw secret detected in generated config.yaml")
		}
		if strings.Contains(res.Summary, secret) {
			return fmt.Errorf("security invariant violated: raw secret detected in migration summary")
		}
		for _, w := range res.Warnings {
			if strings.Contains(w, secret) {
				return fmt.Errorf("security invariant violated: raw secret detected in migration warnings")
			}
		}
	}
	return nil
}

func parseDurationSeconds(v any) (string, bool) {
	switch tv := v.(type) {
	case int:
		if tv > 0 {
			return fmt.Sprintf("%ds", tv), true
		}
	case int64:
		if tv > 0 {
			return fmt.Sprintf("%ds", tv), true
		}
	case float64:
		if tv > 0 {
			d := time.Duration(tv * float64(time.Second)).Round(time.Millisecond)
			if d > 0 {
				return d.String(), true
			}
		}
	case string:
		s := strings.TrimSpace(tv)
		if s == "" {
			return "", false
		}
		if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
			d := time.Duration(secs * float64(time.Second)).Round(time.Millisecond)
			if d > 0 {
				return d.String(), true
			}
		}
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d.String(), true
		}
	}
	return "", false
}

func buildMigrationSummary(source string, providers []string, modelCount, aliasCount, warningCount int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Migrated %s config: %d model(s) across %d provider(s) [%s]",
		source, modelCount, len(providers), strings.Join(providers, ", "))
	if aliasCount > 0 {
		fmt.Fprintf(&b, ", %d model alias(es)", aliasCount)
	}
	if warningCount > 0 {
		fmt.Fprintf(&b, ", %d warning(s)", warningCount)
	}
	b.WriteString(". Secrets are isolated in the .env draft (chmod 600 .env) and omitted from config.yaml.")
	return b.String()
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	return maps.Clone(in)
}

func starterModelsForProvider(provider string) []*generatedModel {
	switch provider {
	case "openai":
		return []*generatedModel{
			{Name: "gpt-6.2-sol", RateKey: "gpt-6.2-sol", RPM: 10000, TPM: 50000000},
			{Name: "gpt-5.4", RateKey: "gpt-5.4", RPM: 10000, TPM: 50000000},
			{Name: "gpt-5.4-mini", RateKey: "gpt-5.4-mini", RPM: 20000, TPM: 100000000},
		}
	case "claude":
		return []*generatedModel{
			{Name: "claude-sonnet-5-5", RateKey: "claude-sonnet-5-5", RPM: 4000, TPM: 2000000},
			{Name: "claude-opus-5-5", RateKey: "claude-opus-5-5", RPM: 2000, TPM: 800000},
			{Name: "claude-haiku-5-5", RateKey: "claude-haiku-5-5", RPM: 6000, TPM: 4000000},
		}
	case "studio":
		return []*generatedModel{
			{Name: "gemini-3.8-flash", RateKey: "gemini-3.8-flash", RPM: 3000, TPM: 12000000},
			{Name: "gemini-4-carbon", RateKey: "gemini-4-carbon", RPM: 1000, TPM: 4000000},
		}
	case "vertex", "vclaude":
		return []*generatedModel{
			{Name: "gemini-3.8-flash", RateKey: "gemini-3.8-flash", RPM: 1000, TPM: 12000000},
			{Name: "gemini-4-carbon", RateKey: "gemini-4-carbon", RPM: 200, TPM: 4000000},
			{Name: "claude-sonnet-5-5", RateKey: "claude-sonnet-5-5", RPM: 1500, TPM: 800000},
			{Name: "claude-haiku-5-5", RateKey: "claude-haiku-5-5", RPM: 2000, TPM: 1000000},
		}
	case "bedrock":
		return []*generatedModel{
			{Name: "us.anthropic.claude-sonnet-5-5-v1:0", OtherNames: []string{"claude-sonnet-5-5"}, RateKey: "bedrock-claude-sonnet-5-5", RPM: 1000, TPM: 1000000},
			{Name: "us.anthropic.claude-haiku-5-5-v1:0", OtherNames: []string{"claude-haiku-5-5"}, RateKey: "bedrock-claude-haiku-5-5", RPM: 2000, TPM: 2000000},
		}
	case "azure":
		return []*generatedModel{
			{Name: "gpt-6.2-sol", RateKey: "azure-gpt-6.2-sol", RPM: 2000, TPM: 10000000},
			{Name: "gpt-5.4-mini", RateKey: "azure-gpt-5.4-mini", RPM: 5000, TPM: 25000000},
		}
	case "mistral":
		return []*generatedModel{
			{Name: "mistral-large-4-0", OtherNames: []string{"mistral-large-latest"}, RateKey: "mistral-large-4-0", RPM: 1000, TPM: 5000000},
			{Name: "mistral-small-2603", OtherNames: []string{"mistral-small-latest"}, RateKey: "mistral-small-2603", RPM: 2000, TPM: 10000000},
		}
	case "xai":
		return []*generatedModel{
			{Name: "grok-4.7", RateKey: "grok-4.7", RPM: 1000, TPM: 4000000},
			{Name: "grok-4.20-non-reasoning", RateKey: "grok-4.20-non-reasoning", RPM: 2000, TPM: 8000000},
		}
	case "groq":
		return []*generatedModel{
			{Name: "openai/gpt-oss-120b", RateKey: "openai/gpt-oss-120b", RPM: 1000, TPM: 2000000},
			{Name: "openai/gpt-oss-20b", RateKey: "openai/gpt-oss-20b", RPM: 2000, TPM: 4000000},
		}
	case "cohere":
		return []*generatedModel{
			{Name: "command-a-plus-05-2026", RateKey: "command-a-plus-05-2026", RPM: 500, TPM: 2000000},
			{Name: "embed-v4.0", RateKey: "embed-v4.0", RPM: 2000, TPM: 10000000},
		}
	case "openrouter":
		return []*generatedModel{
			{Name: "openai/gpt-6.2-sol", RateKey: "openrouter-gpt-6.2-sol", RPM: 500, TPM: 10000000},
			{Name: "anthropic/claude-sonnet-5-5", RateKey: "openrouter-claude-sonnet-5-5", RPM: 500, TPM: 10000000},
		}
	case "modelgarden":
		return []*generatedModel{
			{Name: "meta/llama-4-scout-17b-16e-instruct-maas", OtherNames: []string{"llama-4-scout"}, RateKey: "modelgarden-llama-4-scout", RPM: 1000, TPM: 10000000},
		}
	case "huggingface":
		return []*generatedModel{
			{Name: "meta-llama/Llama-4-Scout-17B-16E-Instruct", RateKey: "hf-llama-4-scout", RPM: 500, TPM: 2000000},
		}
	case "elevenlabs":
		return []*generatedModel{
			{Name: "eleven_multilingual_v2", RateKey: "elevenlabs-tts", RPM: 200, TPM: 500000},
		}
	case "deepgram":
		return []*generatedModel{
			{Name: "nova-3", RateKey: "deepgram-nova-3", RPM: 500, TPM: 1000000},
		}
	case "bfl":
		return []*generatedModel{
			{Name: "flux-pro-1.1", RateKey: "bfl-flux-pro-1.1", RPM: 120, TPM: 100000},
		}
	case "watsonx":
		return []*generatedModel{
			{Name: "ibm/granite-3-3-8b-instruct", RateKey: "watsonx-granite", RPM: 500, TPM: 2000000},
		}
	default:
		if preset, ok := compat.LookupPreset(provider); ok {
			modelName := preset.PingModel
			if modelName == "" {
				modelName = "default"
			}
			return []*generatedModel{
				{Name: modelName, RateKey: preset.Name + "-" + modelName, RPM: 1000, TPM: 5000000},
			}
		}
		return nil
	}
}
