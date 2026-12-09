package migrate

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/yanolja/ogem/provider/compat"
)

// ClientTarget is a closed enum of supported client tools for 1-click env generation.
type ClientTarget uint8

const (
	// TargetAll emits environment exports for every supported client tool.
	TargetAll ClientTarget = iota
	// TargetClaudeCode configures Anthropic Claude Code (ANTHROPIC_*).
	TargetClaudeCode
	// TargetCodex configures OpenAI Codex CLI (OPENAI_*).
	TargetCodex
	// TargetGeminiCLI configures Google Gemini CLI (GOOGLE_GEMINI_BASE_URL, GEMINI_API_KEY).
	TargetGeminiCLI
	// TargetOpenAI configures standard OpenAI SDKs and CLIs (OPENAI_*).
	TargetOpenAI
	// TargetOpenRouter configures OpenRouter-compatible clients (OPENROUTER_BASE_URL -> /api/v1).
	TargetOpenRouter
	// TargetCursor configures Cursor IDE custom OpenAI base URL guidance + OPENAI_* vars.
	TargetCursor
)

// Valid reports whether t is a defined ClientTarget enum value.
func (t ClientTarget) Valid() bool {
	return t <= TargetCursor
}

// String returns the canonical lowercase identifier for ClientTarget.
func (t ClientTarget) String() string {
	switch t {
	case TargetAll:
		return "all"
	case TargetClaudeCode:
		return "claude-code"
	case TargetCodex:
		return "codex"
	case TargetGeminiCLI:
		return "gemini-cli"
	case TargetOpenAI:
		return "openai"
	case TargetOpenRouter:
		return "openrouter"
	case TargetCursor:
		return "cursor"
	default:
		return "unknown"
	}
}

// ParseClientTarget parses a user-supplied client target name into a closed ClientTarget.
func ParseClientTarget(s string) (ClientTarget, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return TargetAll, nil
	case "claude-code", "claudecode", "claude", "anthropic":
		return TargetClaudeCode, nil
	case "codex":
		return TargetCodex, nil
	case "gemini-cli", "geminicli", "gemini":
		return TargetGeminiCLI, nil
	case "openai", "oai":
		return TargetOpenAI, nil
	case "openrouter", "or":
		return TargetOpenRouter, nil
	case "cursor":
		return TargetCursor, nil
	default:
		return TargetAll, fmt.Errorf(
			"unknown client target %q: valid targets are all, claude-code, codex, gemini-cli, openai, openrouter, cursor",
			s,
		)
	}
}

type shellKind uint8

const (
	shellSH shellKind = iota + 1
	shellFish
	shellPowerShell
)

func parseShellKind(raw string) (shellKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "sh", "bash", "zsh", "posix":
		return shellSH, nil
	case "fish":
		return shellFish, nil
	case "powershell", "pwsh", "ps1":
		return shellPowerShell, nil
	default:
		return 0, fmt.Errorf("unsupported shell %q: supported shells are sh, fish, powershell", raw)
	}
}

// ClientEnvOptions configures GenerateClientEnv output.
type ClientEnvOptions struct {
	// BaseURL is the ogem proxy base URL (defaults to "http://localhost:8080").
	BaseURL string
	// APIKey is the ogem client key. When empty, a safe shell reference to
	// OPEN_GEMINI_API_KEY is emitted instead of any hardcoded dummy secret.
	APIKey string
	// Target selects which client tool environment variables to emit.
	Target ClientTarget
	// Shell selects output syntax: "sh" (default), "fish", or "powershell".
	Shell string
}

const (
	defaultClientBaseURL = "http://localhost:8080"
	secretTokenByteLen   = 32
)

// EnvVar represents a single environment variable key/value assignment.
type EnvVar struct {
	Name  string
	Value string
}

type clientEnvSpec struct {
	name  string
	value string
	isKey bool
}

func resolveClientEnvInputs(opts ClientEnvOptions) (string, error) {
	if !opts.Target.Valid() {
		return "", fmt.Errorf("invalid client target %d", opts.Target)
	}

	rawURL := strings.TrimSpace(opts.BaseURL)
	if rawURL == "" {
		rawURL = defaultClientBaseURL
	}
	cleanURL, err := validateHTTPURL(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid base URL: %w", err)
	}

	if err := validateSingleLineValue("api_key", opts.APIKey); err != nil {
		return "", err
	}

	// Derive canonical root URL so passing either "http://localhost:8080" or
	// "http://localhost:8080/v1" yields clean per-protocol URLs.
	rootURL := strings.TrimSuffix(cleanURL, "/api/v1")
	rootURL = strings.TrimSuffix(rootURL, "/v1")
	return rootURL, nil
}

func targetClientEnvSpecs(target ClientTarget, rootURL string) []clientEnvSpec {
	openAIBaseURL := rootURL + "/v1"
	openRouterBaseURL := rootURL + "/api/v1"

	switch target {
	case TargetClaudeCode:
		return []clientEnvSpec{
			{name: "ANTHROPIC_BASE_URL", value: rootURL},
			{name: "ANTHROPIC_API_KEY", isKey: true},
			{name: "ANTHROPIC_AUTH_TOKEN", isKey: true},
		}
	case TargetCodex, TargetOpenAI, TargetCursor:
		return []clientEnvSpec{
			{name: "OPENAI_BASE_URL", value: openAIBaseURL},
			{name: "OPENAI_API_KEY", isKey: true},
		}
	case TargetGeminiCLI:
		return []clientEnvSpec{
			{name: "GOOGLE_GEMINI_BASE_URL", value: rootURL},
			{name: "GEMINI_API_KEY", isKey: true},
		}
	case TargetOpenRouter:
		return []clientEnvSpec{
			{name: "OPENROUTER_BASE_URL", value: openRouterBaseURL},
			{name: "OPENROUTER_API_KEY", isKey: true},
		}
	default: // TargetAll
		return []clientEnvSpec{
			{name: "ANTHROPIC_BASE_URL", value: rootURL},
			{name: "ANTHROPIC_API_KEY", isKey: true},
			{name: "ANTHROPIC_AUTH_TOKEN", isKey: true},
			{name: "OPENAI_BASE_URL", value: openAIBaseURL},
			{name: "OPENAI_API_KEY", isKey: true},
			{name: "GOOGLE_GEMINI_BASE_URL", value: rootURL},
			{name: "GEMINI_API_KEY", isKey: true},
			{name: "OPENROUTER_BASE_URL", value: openRouterBaseURL},
			{name: "OPENROUTER_API_KEY", isKey: true},
		}
	}
}

// ClientEnvVars returns the exact environment variable assignments needed to point
// the selected ClientTarget at opts.BaseURL using opts.APIKey.
// Unlike GenerateClientEnv, it returns raw (unquoted) values suitable for direct
// os/exec Cmd.Env injection, plus OGEM_BASE_URL and OGEM_API_KEY when APIKey is set.
func ClientEnvVars(opts ClientEnvOptions) ([]EnvVar, error) {
	rootURL, err := resolveClientEnvInputs(opts)
	if err != nil {
		return nil, err
	}

	specs := targetClientEnvSpecs(opts.Target, rootURL)
	vars := make([]EnvVar, 0, len(specs)+2)
	vars = append(vars, EnvVar{Name: "OGEM_BASE_URL", Value: rootURL})
	if opts.APIKey != "" {
		vars = append(vars, EnvVar{Name: "OGEM_API_KEY", Value: opts.APIKey})
	}
	for _, spec := range specs {
		if spec.isKey {
			if opts.APIKey == "" {
				continue
			}
			vars = append(vars, EnvVar{Name: spec.name, Value: opts.APIKey})
			continue
		}
		vars = append(vars, EnvVar{Name: spec.name, Value: spec.value})
	}
	return vars, nil
}

// GenerateClientEnv renders strictly shell-escaped environment assignments for
// connecting client tools (Claude Code, Codex, Gemini CLI, OpenAI SDKs,
// OpenRouter clients, Cursor) to an ogem proxy.
//
// All user-supplied values are strictly single-quote escaped so injected shell
// metacharacters can never execute commands when evaluated.
func GenerateClientEnv(opts ClientEnvOptions) (string, error) {
	if !opts.Target.Valid() {
		return "", fmt.Errorf("invalid client target %d", opts.Target)
	}

	sh, err := parseShellKind(opts.Shell)
	if err != nil {
		return "", err
	}

	rootURL, err := resolveClientEnvInputs(opts)
	if err != nil {
		return "", err
	}
	openAIBaseURL := rootURL + "/v1"

	usePlaceholder := opts.APIKey == ""
	keyVal := opts.APIKey
	if usePlaceholder {
		keyVal = defaultAuthPlaceholder(sh)
	}

	var b strings.Builder
	writeComment := func(line string) {
		b.WriteString("# ")
		b.WriteString(line)
		b.WriteByte('\n')
	}

	switch opts.Target {
	case TargetClaudeCode:
		writeComment("Claude Code -> ogem")
	case TargetCodex:
		writeComment("OpenAI Codex CLI -> ogem")
	case TargetGeminiCLI:
		writeComment("Google Gemini CLI -> ogem")
	case TargetOpenAI:
		writeComment("OpenAI SDK / CLI -> ogem")
	case TargetOpenRouter:
		writeComment("OpenRouter SDK / CLI -> ogem")
	case TargetCursor:
		writeComment("Cursor IDE -> ogem")
		writeComment("In Cursor: Settings -> Models -> Override OpenAI Base URL -> " + openAIBaseURL)
		writeComment("Set the OpenAI API Key field in Cursor to your ogem API key.")
	case TargetAll:
		writeComment("ogem 1-click client environment (Claude Code, Codex, Gemini CLI, OpenAI, OpenRouter, Cursor)")
		writeComment("Cursor IDE: Settings -> Models -> Override OpenAI Base URL -> " + openAIBaseURL)
	}

	for _, spec := range targetClientEnvSpecs(opts.Target, rootURL) {
		val := spec.value
		isEnvRef := false
		if spec.isKey {
			val = keyVal
			isEnvRef = usePlaceholder
		}
		b.WriteString(formatShellExport(sh, spec.name, val, isEnvRef))
		b.WriteByte('\n')
	}

	return b.String(), nil
}

func defaultAuthPlaceholder(sh shellKind) string {
	switch sh {
	case shellFish:
		return `"$OPEN_GEMINI_API_KEY"`
	case shellPowerShell:
		return `"${env:OPEN_GEMINI_API_KEY}"`
	default:
		return `"${OPEN_GEMINI_API_KEY}"`
	}
}

func formatShellExport(sh shellKind, name, val string, isEnvRef bool) string {
	formatted := val
	if !isEnvRef {
		switch sh {
		case shellFish:
			formatted = quoteFish(val)
		case shellPowerShell:
			formatted = quotePowerShell(val)
		default:
			formatted = quoteSH(val)
		}
	}

	switch sh {
	case shellFish:
		return fmt.Sprintf("set -gx %s %s", name, formatted)
	case shellPowerShell:
		return fmt.Sprintf("$env:%s = %s", name, formatted)
	default:
		return fmt.Sprintf("export %s=%s", name, formatted)
	}
}

// quoteSH wraps s in POSIX single quotes, escaping embedded single quotes as '\”.
// Inside POSIX single quotes no expansion, globbing, or command substitution occurs.
func quoteSH(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteFish wraps s in Fish single quotes, escaping backslashes and single quotes.
// Inside Fish single quotes only \\ and \' are special; variables and command
// substitutions are strictly inert.
func quoteFish(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	return "'" + escaped + "'"
}

// quotePowerShell wraps s in PowerShell single quotes, doubling ASCII single
// quotes and Unicode smart-quote equivalents (U+2018..U+201B) that PowerShell
// also recognizes as string delimiters.
func quotePowerShell(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\'', '\u2018', '\u2019', '\u201a', '\u201b':
			b.WriteRune(r)
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// GenerateSecretToken generates a cryptographically random 256-bit (32-byte)
// hex-encoded secret token prefixed with prefix (defaulting to "ogem_").
func GenerateSecretToken(prefix string) (string, error) {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		trimmed = "ogem_"
	} else {
		for i := 0; i < len(trimmed); i++ {
			c := trimmed[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
			if !ok {
				return "", fmt.Errorf("invalid token prefix %q: only ASCII letters, digits, '_' and '-' are permitted", prefix)
			}
		}
		last := trimmed[len(trimmed)-1]
		if last != '_' && last != '-' {
			trimmed += "_"
		}
	}

	var buf [secretTokenByteLen]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return trimmed + hex.EncodeToString(buf[:]), nil
}

var starterProviderAliases = map[string]string{
	"anthropic":    "claude",
	"gemini":       "studio",
	"google":       "studio",
	"vertex_ai":    "vertex",
	"vclaude":      "vertex",
	"together_ai":  "together",
	"fireworks_ai": "fireworks",
	"hosted_vllm":  "vllm",
	"lm_studio":    "lmstudio",
}

// GenerateStarterFiles creates an initial ogem config.yaml and companion .env
// file for `ogem init`.
//
// Security invariant: clientKey and masterKey are NEVER written into configYAML;
// they are placed solely in envFile alongside chmod 0600 guidance.
func GenerateStarterFiles(providers []string, port int, clientKey, masterKey string) (configYAML string, envFile string, err error) {
	if port < 0 || port > 65535 {
		return "", "", fmt.Errorf("invalid port %d: must be in 0..65535", port)
	}
	if port == 0 {
		port = defaultProxyPort
	}

	if err := validateSingleLineValue("clientKey", clientKey); err != nil {
		return "", "", err
	}
	if err := validateSingleLineValue("masterKey", masterKey); err != nil {
		return "", "", err
	}

	resolvedClientKey := strings.TrimSpace(clientKey)
	if resolvedClientKey == "" {
		resolvedClientKey, err = GenerateSecretToken("ogem_")
		if err != nil {
			return "", "", err
		}
	}

	resolvedMasterKey := strings.TrimSpace(masterKey)
	if resolvedMasterKey == "" {
		resolvedMasterKey, err = GenerateSecretToken("ogem_master_")
		if err != nil {
			return "", "", err
		}
	}

	normalizedProviders, err := normalizeStarterProviders(providers)
	if err != nil {
		return "", "", err
	}

	cfg := &generatedConfig{
		Port:                 port,
		AllowUnauthenticated: false,
		EnableVirtualKeys:    true,
		EnableMetrics:        true,
		RetryInterval:        defaultRetryInterval,
		PingInterval:         defaultPingInterval,
		ShutdownTimeout:      defaultShutdownTimeout,
		RequestTimeout:       defaultRequestTimeout,
		Providers:            make(map[string]*generatedProvider),
	}

	envVars := map[string]string{
		"PORT":                  strconv.Itoa(port),
		"OPEN_GEMINI_API_KEY":   resolvedClientKey,
		"MASTER_API_KEY":        resolvedMasterKey,
		"ALLOW_UNAUTHENTICATED": "false",
	}
	envComments := map[string]string{
		"PORT":                  "HTTP listen port for ogem proxy",
		"OPEN_GEMINI_API_KEY":   "Static bearer API key for clients calling ogem",
		"MASTER_API_KEY":        "Master API key for virtual key management (/v1/keys) and admin APIs",
		"ALLOW_UNAUTHENTICATED": "Keep false in production (fail-closed authentication)",
	}

	reg := newProviderModelRegistry()
	primaryModels := make([]string, 0, len(normalizedProviders))

	for _, p := range normalizedProviders {
		spec := lookupProviderEnvSpec(p)
		models := starterModelsForProvider(p)
		for _, m := range models {
			reg.addModel(p, spec.DefaultRegion, m)
		}
		if len(models) > 0 {
			primaryModels = append(primaryModels, models[0].Name)
		}

		addStarterProviderEnv(p, spec, cfg, envVars, envComments)
	}

	// Build sensible cross-provider fallback chains when 2+ providers are enabled.
	if len(primaryModels) >= 2 {
		fallbacks := make(map[string][]string, len(primaryModels))
		for i, primary := range primaryModels {
			chain := make([]string, 0, len(primaryModels)-1)
			for j, candidate := range primaryModels {
				if i == j || candidate == primary || slices.Contains(chain, candidate) {
					continue
				}
				chain = append(chain, candidate)
			}
			if len(chain) > 0 {
				fallbacks[primary] = chain
			}
		}
		if len(fallbacks) > 0 {
			cfg.FallbackModels = fallbacks
		}
	}

	cfg.Providers = reg.providers

	header := "# Generated by ogem init\n" +
		"# Keep all API keys and secrets in .env (chmod 600 .env) — never commit secrets into config.yaml.\n"
	configYAML, err = renderConfigYAML(header, cfg)
	if err != nil {
		return "", "", err
	}

	// Hard defense-in-depth check: clientKey and masterKey must never appear in config.yaml.
	for _, secret := range []string{resolvedClientKey, resolvedMasterKey} {
		if len(secret) >= 6 && strings.Contains(configYAML, secret) {
			return "", "", fmt.Errorf("security invariant violated: secret detected in starter config.yaml")
		}
	}

	_, envFile = buildEnvDraft("init", envVars, envComments)
	return configYAML, envFile, nil
}

func normalizeStarterProviders(providers []string) ([]string, error) {
	if len(providers) == 0 {
		return []string{"claude", "openai", "studio"}, nil
	}
	seen := make(map[string]struct{}, len(providers))
	out := make([]string, 0, len(providers))
	for _, raw := range providers {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if mapped, ok := starterProviderAliases[name]; ok {
			name = mapped
		}
		if !isKnownProvider(name) {
			return nil, fmt.Errorf("unknown provider %q: must be a built-in native or compat preset provider", raw)
		}
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return []string{"claude", "openai", "studio"}, nil
	}
	sort.Strings(out)
	return out, nil
}

func addStarterProviderEnv(
	provider string,
	spec providerEnvSpec,
	cfg *generatedConfig,
	envVars, envComments map[string]string,
) {
	switch provider {
	case "vertex", "vclaude":
		envVars["GOOGLE_CLOUD_PROJECT"] = ""
		envComments["GOOGLE_CLOUD_PROJECT"] = "Google Cloud project ID for Vertex AI (authenticate via ADC / GOOGLE_APPLICATION_CREDENTIALS)"
	case "modelgarden":
		envVars["MODEL_GARDEN_PROJECT"] = ""
		envComments["MODEL_GARDEN_PROJECT"] = "Google Cloud project ID for Vertex AI Model Garden MaaS"
		cfg.ModelGardenRegion = defaultModelGardenReg
	case "bedrock":
		cfg.BedrockRegion = defaultBedrockRegion
		envVars["AWS_REGION"] = defaultBedrockRegion
		envComments["AWS_REGION"] = "AWS region for Bedrock (credentials via IAM role, SSO, or AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY)"
	case "azure":
		cfg.AzureAPIVersion = defaultAzureAPIVersion
		envVars["AZURE_OPENAI_API_KEY"] = ""
		envComments["AZURE_OPENAI_API_KEY"] = "Azure OpenAI API key"
		envVars["AZURE_OPENAI_ENDPOINT"] = ""
		envComments["AZURE_OPENAI_ENDPOINT"] = "Azure OpenAI endpoint URL (e.g., https://your-resource.openai.azure.com)"
	case "watsonx":
		envVars["WATSONX_API_KEY"] = ""
		envComments["WATSONX_API_KEY"] = "IBM Cloud IAM API key for watsonx.ai"
		envVars["WATSONX_PROJECT_ID"] = ""
		envComments["WATSONX_PROJECT_ID"] = "IBM watsonx.ai project ID"
	default:
		if preset, ok := compat.LookupPreset(provider); ok {
			if preset.RequiresAPIKey {
				envVars[preset.EnvAPIKey] = ""
				envComments[preset.EnvAPIKey] = fmt.Sprintf("API key for %s (or set %s for multi-account KeyPool)", preset.Name, spec.MultiEnv)
			} else {
				envVars[preset.EnvBaseURL] = preset.DefaultBaseURL
				envComments[preset.EnvBaseURL] = fmt.Sprintf("Local/self-hosted endpoint URL for %s (API key optional)", preset.Name)
			}
			return
		}
		if spec.SingleEnv != "" {
			envVars[spec.SingleEnv] = ""
			envComments[spec.SingleEnv] = fmt.Sprintf("API key for %s", provider)
		}
	}
}
