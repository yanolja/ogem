package oauthpool

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultRefreshAhead is the lead time before token expiration at which the
	// min-heap scheduler proactively refreshes an account.
	DefaultRefreshAhead = 10 * time.Minute

	// DefaultCooldownDuration is the default model-scoped cooldown applied on HTTP 429/529
	// when upstream does not return an explicit Retry-After header.
	DefaultCooldownDuration = 5 * time.Minute

	// DefaultMinRefreshBackoff is the initial transient failure retry delay in the refresh heap.
	DefaultMinRefreshBackoff = 5 * time.Second

	// DefaultMaxRefreshBackoff caps exponential backoff on repeated transient refresh failures.
	DefaultMaxRefreshBackoff = 15 * time.Minute

	// DefaultAuthSessionTTL is the lifetime of pending PKCE/Device OAuth sessions.
	DefaultAuthSessionTTL = 10 * time.Minute
)

// ProviderOAuthConfig configures OAuth endpoints, client identifiers, scopes,
// and upstream API base URLs for a single ProviderType. Every field is
// overridable for custom OAuth apps, self-hosted proxies, and unit tests.
type ProviderOAuthConfig struct {
	ClientID           string            `yaml:"client_id,omitempty" json:"client_id,omitempty"`
	ClientIDEnv        string            `yaml:"client_id_env,omitempty" json:"client_id_env,omitempty"`
	ClientSecret       string            `yaml:"-" json:"-"`
	ClientSecretEnv    string            `yaml:"client_secret_env,omitempty" json:"client_secret_env,omitempty"`
	AuthorizeURL       string            `yaml:"authorize_url,omitempty" json:"authorize_url,omitempty"`
	TokenURL           string            `yaml:"token_url,omitempty" json:"token_url,omitempty"`
	DeviceCodeURL      string            `yaml:"device_code_url,omitempty" json:"device_code_url,omitempty"`
	CopilotTokenURL    string            `yaml:"copilot_token_url,omitempty" json:"copilot_token_url,omitempty"`
	UserInfoURL        string            `yaml:"userinfo_url,omitempty" json:"userinfo_url,omitempty"`
	APIBaseURL         string            `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
	RedirectURI        string            `yaml:"redirect_uri,omitempty" json:"redirect_uri,omitempty"`
	CallbackPort       int               `yaml:"callback_port,omitempty" json:"callback_port,omitempty"`
	Scopes             []string          `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	ProxyURL           string            `yaml:"proxy_url,omitempty" json:"proxy_url,omitempty"`
	TokenRequestFormat string            `yaml:"token_request_format,omitempty" json:"token_request_format,omitempty"` // "form" (default) | "json"
	ExtraHeaders       map[string]string `yaml:"extra_headers,omitempty" json:"extra_headers,omitempty"`
	ExtraAuthParams    map[string]string `yaml:"extra_auth_params,omitempty" json:"extra_auth_params,omitempty"`
}

// Config configures the opt-in consumer subscription OAuth pool.
// Enabled strictly defaults to false.
type Config struct {
	Enabled           bool                                 `yaml:"enabled" json:"enabled"`
	StoreDir          string                               `yaml:"store_dir,omitempty" json:"store_dir,omitempty"`
	EncryptionKeyEnv  string                               `yaml:"encryption_key_env,omitempty" json:"encryption_key_env,omitempty"`
	EncryptionKey     string                               `yaml:"-" json:"-"`
	SelectionStrategy string                               `yaml:"selection_strategy,omitempty" json:"selection_strategy,omitempty"`
	RefreshAhead      time.Duration                        `yaml:"refresh_ahead,omitempty" json:"refresh_ahead,omitempty"`
	CooldownDefault   time.Duration                        `yaml:"cooldown_default,omitempty" json:"cooldown_default,omitempty"`
	MinRefreshBackoff time.Duration                        `yaml:"min_refresh_backoff,omitempty" json:"min_refresh_backoff,omitempty"`
	MaxRefreshBackoff time.Duration                        `yaml:"max_refresh_backoff,omitempty" json:"max_refresh_backoff,omitempty"`
	Providers         map[ProviderType]ProviderOAuthConfig `yaml:"providers,omitempty" json:"providers,omitempty"`
}

// DefaultConfig returns a Config with Enabled strictly false and safe defaults
// for all tuning parameters and provider OAuth endpoints.
func DefaultConfig() Config {
	return Config{
		Enabled:           false,
		StoreDir:          defaultStoreDir(),
		SelectionStrategy: StrategyFillFirst,
		RefreshAhead:      DefaultRefreshAhead,
		CooldownDefault:   DefaultCooldownDuration,
		MinRefreshBackoff: DefaultMinRefreshBackoff,
		MaxRefreshBackoff: DefaultMaxRefreshBackoff,
		Providers:         DefaultProviderConfigs(),
	}
}

func defaultStoreDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(".ogem", "oauthpool")
	}
	return filepath.Join(home, ".ogem", "oauthpool")
}

// DefaultProviderConfigs returns default OAuth2 and upstream API configurations
// for Claude, Codex, GitHub Copilot, and Gemini.
func DefaultProviderConfigs() map[ProviderType]ProviderOAuthConfig {
	return map[ProviderType]ProviderOAuthConfig{
		// #nosec G101 -- public OAuth2 endpoint URLs and env var names (no embedded credentials)
		ProviderClaude: {
			ClientIDEnv:        "OGEM_OAUTH_CLAUDE_CLIENT_ID",
			AuthorizeURL:       "https://claude.ai/oauth/authorize",
			TokenURL:           "https://console.anthropic.com/v1/oauth/token",
			APIBaseURL:         "https://api.anthropic.com",
			RedirectURI:        "https://console.anthropic.com/oauth/code/callback",
			Scopes:             []string{"org:create_api_key", "user:profile", "user:inference"},
			TokenRequestFormat: "form",
			ExtraAuthParams: map[string]string{
				"code": "true",
			},
		},
		// #nosec G101 -- public OAuth2 endpoint URLs and env var names (no embedded credentials)
		ProviderCodex: {
			ClientIDEnv:        "OGEM_OAUTH_CODEX_CLIENT_ID",
			AuthorizeURL:       "https://auth.openai.com/oauth/authorize",
			TokenURL:           "https://auth.openai.com/oauth/token",
			DeviceCodeURL:      "https://auth.openai.com/oauth/device/code",
			APIBaseURL:         "https://api.openai.com/v1",
			RedirectURI:        "http://127.0.0.1:1455/auth/callback",
			CallbackPort:       1455,
			Scopes:             []string{"openid", "profile", "email", "offline_access"},
			TokenRequestFormat: "form",
		},
		// #nosec G101 -- public OAuth2 endpoint URLs and env var names (no embedded credentials)
		ProviderCopilot: {
			ClientIDEnv:        "OGEM_OAUTH_COPILOT_CLIENT_ID",
			DeviceCodeURL:      "https://github.com/login/device/code",
			TokenURL:           "https://github.com/login/oauth/access_token",
			CopilotTokenURL:    "https://api.github.com/copilot_internal/v2/token",
			UserInfoURL:        "https://api.github.com/user",
			APIBaseURL:         "https://api.githubcopilot.com",
			Scopes:             []string{"read:user"},
			TokenRequestFormat: "form",
		},
		// #nosec G101 -- public OAuth2 endpoint URLs and env var names (no embedded credentials)
		ProviderGemini: {
			ClientIDEnv:        "OGEM_OAUTH_GEMINI_CLIENT_ID",
			AuthorizeURL:       "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:           "https://oauth2.googleapis.com/token",
			UserInfoURL:        "https://www.googleapis.com/oauth2/v2/userinfo",
			APIBaseURL:         "https://generativelanguage.googleapis.com/v1beta/openai",
			RedirectURI:        "http://127.0.0.1:8085/oauth2callback",
			CallbackPort:       8085,
			Scopes:             []string{"openid", "email", "profile", "https://www.googleapis.com/auth/cloud-platform"},
			TokenRequestFormat: "form",
			ExtraAuthParams: map[string]string{
				"access_type": "offline",
				"prompt":      "consent",
			},
		},
	}
}

// Normalized returns a copy of Config with all unset defaults populated and
// per-provider overrides merged on top of DefaultProviderConfigs.
// Enabled is preserved exactly as configured (false remains false).
func (c Config) Normalized() Config {
	out := c
	if strings.TrimSpace(out.StoreDir) == "" {
		out.StoreDir = defaultStoreDir()
	}
	strategy := strings.ToLower(strings.TrimSpace(out.SelectionStrategy))
	if strategy == "" {
		strategy = StrategyFillFirst
	}
	out.SelectionStrategy = strategy
	if out.RefreshAhead <= 0 {
		out.RefreshAhead = DefaultRefreshAhead
	}
	if out.CooldownDefault <= 0 {
		out.CooldownDefault = DefaultCooldownDuration
	}
	if out.MinRefreshBackoff <= 0 {
		out.MinRefreshBackoff = DefaultMinRefreshBackoff
	}
	if out.MaxRefreshBackoff <= 0 {
		out.MaxRefreshBackoff = DefaultMaxRefreshBackoff
	}
	if out.MaxRefreshBackoff < out.MinRefreshBackoff {
		out.MaxRefreshBackoff = out.MinRefreshBackoff
	}

	merged := DefaultProviderConfigs()
	for p, override := range c.Providers {
		base := merged[p]
		merged[p] = mergeProviderConfig(base, override)
	}
	out.Providers = merged
	return out
}

func mergeProviderConfig(base, override ProviderOAuthConfig) ProviderOAuthConfig {
	out := base
	if override.ClientID != "" {
		out.ClientID = override.ClientID
	}
	if override.ClientIDEnv != "" {
		out.ClientIDEnv = override.ClientIDEnv
	}
	if override.ClientSecret != "" {
		out.ClientSecret = override.ClientSecret
	}
	if override.ClientSecretEnv != "" {
		out.ClientSecretEnv = override.ClientSecretEnv
	}
	if override.AuthorizeURL != "" {
		out.AuthorizeURL = override.AuthorizeURL
	}
	if override.TokenURL != "" {
		out.TokenURL = override.TokenURL
	}
	if override.DeviceCodeURL != "" {
		out.DeviceCodeURL = override.DeviceCodeURL
	}
	if override.CopilotTokenURL != "" {
		out.CopilotTokenURL = override.CopilotTokenURL
	}
	if override.UserInfoURL != "" {
		out.UserInfoURL = override.UserInfoURL
	}
	if override.APIBaseURL != "" {
		out.APIBaseURL = override.APIBaseURL
	}
	if override.RedirectURI != "" {
		out.RedirectURI = override.RedirectURI
	}
	if override.CallbackPort != 0 {
		out.CallbackPort = override.CallbackPort
	}
	if len(override.Scopes) > 0 {
		out.Scopes = slices.Clone(override.Scopes)
	} else if len(base.Scopes) > 0 {
		out.Scopes = slices.Clone(base.Scopes)
	}
	if override.ProxyURL != "" {
		out.ProxyURL = override.ProxyURL
	}
	if override.TokenRequestFormat != "" {
		out.TokenRequestFormat = strings.ToLower(strings.TrimSpace(override.TokenRequestFormat))
	}
	if len(base.ExtraHeaders) > 0 || len(override.ExtraHeaders) > 0 {
		hdrs := make(map[string]string, len(base.ExtraHeaders)+len(override.ExtraHeaders))
		maps.Copy(hdrs, base.ExtraHeaders)
		maps.Copy(hdrs, override.ExtraHeaders)
		out.ExtraHeaders = hdrs
	}
	if len(base.ExtraAuthParams) > 0 || len(override.ExtraAuthParams) > 0 {
		params := make(map[string]string, len(base.ExtraAuthParams)+len(override.ExtraAuthParams))
		maps.Copy(params, base.ExtraAuthParams)
		maps.Copy(params, override.ExtraAuthParams)
		out.ExtraAuthParams = params
	}
	return out
}

// ProviderConfig returns the merged OAuth configuration for provider p.
func (c Config) ProviderConfig(p ProviderType) (ProviderOAuthConfig, error) {
	if !p.IsValid() {
		return ProviderOAuthConfig{}, fmt.Errorf("%w: %q", ErrInvalidProvider, p)
	}
	norm := c.Normalized()
	cfg, ok := norm.Providers[p]
	if !ok {
		return ProviderOAuthConfig{}, fmt.Errorf("%w: %q", ErrInvalidProvider, p)
	}
	if cfg.ClientID == "" && strings.TrimSpace(cfg.ClientIDEnv) != "" {
		cfg.ClientID = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.ClientIDEnv)))
	}
	if cfg.ClientSecret == "" && strings.TrimSpace(cfg.ClientSecretEnv) != "" {
		cfg.ClientSecret = os.Getenv(strings.TrimSpace(cfg.ClientSecretEnv))
	}
	return cfg, nil
}

// ResolveEncryptionKey returns the configured explicit key or env-var key if present.
// When empty, Store auto-generates and persists a machine-local 0600 .key file.
func (c Config) ResolveEncryptionKey() string {
	if c.EncryptionKey != "" {
		return c.EncryptionKey
	}
	if envName := strings.TrimSpace(c.EncryptionKeyEnv); envName != "" {
		return os.Getenv(envName)
	}
	return ""
}

// Validate checks Config fields for correctness.
func (c Config) Validate() error {
	strategy := strings.ToLower(strings.TrimSpace(c.SelectionStrategy))
	if strategy != "" && strategy != StrategyFillFirst && strategy != StrategyRoundRobin {
		return fmt.Errorf("oauthpool: invalid selection_strategy %q (must be %q or %q)", c.SelectionStrategy, StrategyFillFirst, StrategyRoundRobin)
	}
	if c.RefreshAhead < 0 {
		return fmt.Errorf("oauthpool: refresh_ahead must be non-negative")
	}
	if c.CooldownDefault < 0 {
		return fmt.Errorf("oauthpool: cooldown_default must be non-negative")
	}
	for p, pcfg := range c.Providers {
		if !p.IsValid() {
			return fmt.Errorf("%w: %q", ErrInvalidProvider, p)
		}
		if err := validateProviderOAuthConfig(p, pcfg); err != nil {
			return err
		}
	}
	return nil
}

func validateProviderOAuthConfig(p ProviderType, pcfg ProviderOAuthConfig) error {
	for label, rawURL := range map[string]string{
		"authorize_url":     pcfg.AuthorizeURL,
		"token_url":         pcfg.TokenURL,
		"device_code_url":   pcfg.DeviceCodeURL,
		"copilot_token_url": pcfg.CopilotTokenURL,
		"userinfo_url":      pcfg.UserInfoURL,
		"api_base_url":      pcfg.APIBaseURL,
		"redirect_uri":      pcfg.RedirectURI,
	} {
		if strings.TrimSpace(rawURL) == "" {
			continue
		}
		if err := validateHTTPURL(rawURL); err != nil {
			return fmt.Errorf("oauthpool: provider %s invalid %s: %w", p, label, err)
		}
	}
	if strings.TrimSpace(pcfg.ProxyURL) != "" {
		if err := validateProxyURL(pcfg.ProxyURL); err != nil {
			return fmt.Errorf("oauthpool: provider %s invalid proxy_url: %w", p, err)
		}
	}
	if pcfg.CallbackPort < 0 || pcfg.CallbackPort > 65535 {
		return fmt.Errorf("oauthpool: provider %s invalid callback_port %d", p, pcfg.CallbackPort)
	}
	if f := strings.ToLower(strings.TrimSpace(pcfg.TokenRequestFormat)); f != "" && f != "form" && f != "json" {
		return fmt.Errorf("oauthpool: provider %s invalid token_request_format %q", p, pcfg.TokenRequestFormat)
	}
	return nil
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("host is required")
	}
	return nil
}

func validateProxyURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
		return fmt.Errorf("unsupported proxy scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("proxy host is required")
	}
	return nil
}
