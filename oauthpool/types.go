// Package oauthpool implements an opt-in multi-account consumer subscription
// OAuth pool supporting Claude Pro/Max, OpenAI ChatGPT/Codex, GitHub Copilot,
// and Google Gemini accounts.
//
// The pool is strictly opt-in (Enabled defaults to false) so enterprise
// deployments never unintentionally route through consumer OAuth sessions.
package oauthpool

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ProviderType identifies a supported consumer subscription OAuth provider.
type ProviderType string

const (
	// ProviderClaude represents Claude Pro/Max OAuth2 PKCE S256 subscriptions.
	ProviderClaude ProviderType = "claude"
	// ProviderCodex represents OpenAI ChatGPT/Codex OAuth2 PKCE S256 & Device Code subscriptions.
	ProviderCodex ProviderType = "codex"
	// ProviderCopilot represents GitHub Copilot Device Flow + short-lived JWT subscriptions.
	ProviderCopilot ProviderType = "copilot"
	// ProviderGemini represents Google OAuth2 PKCE S256 (Gemini / Code Assist) subscriptions.
	ProviderGemini ProviderType = "gemini"
)

// AccountStatus describes the current operational state of an OAuth pool account.
type AccountStatus string

const (
	StatusActive      AccountStatus = "active"
	StatusCoolingDown AccountStatus = "cooling_down"
	StatusExpired     AccountStatus = "expired"
	StatusDisabled    AccountStatus = "disabled"
	StatusError       AccountStatus = "error"
)

const (
	// StrategyFillFirst prefers the lowest-priority-value (highest priority) active
	// account until it enters cooldown or fails, then spills over to the next account.
	StrategyFillFirst = "fill_first"
	// StrategyRoundRobin distributes requests across all active accounts evenly.
	StrategyRoundRobin = "round_robin"

	// FlowTypePKCE identifies the OAuth2 Authorization Code + PKCE S256 flow.
	FlowTypePKCE = "pkce"
	// FlowTypeDevice identifies the OAuth2 Device Authorization Grant (RFC 8628).
	FlowTypeDevice = "device"
)

// Sentinel errors returned by oauthpool operations.
var (
	ErrDisabled             = errors.New("oauthpool: pool is disabled")
	ErrInvalidProvider      = errors.New("oauthpool: invalid provider")
	ErrAccountNotFound      = errors.New("oauthpool: account not found")
	ErrNoAvailableAccount   = errors.New("oauthpool: no available account")
	ErrSessionNotFound      = errors.New("oauthpool: auth session not found")
	ErrSessionExpired       = errors.New("oauthpool: auth session expired")
	ErrInvalidState         = errors.New("oauthpool: invalid oauth state")
	ErrAuthorizationPending = errors.New("oauthpool: authorization pending")
	ErrSlowDown             = errors.New("oauthpool: slow down")
	ErrAccessDenied         = errors.New("oauthpool: access denied")
	ErrUnsupportedModality  = errors.New("oauthpool: unsupported modality")
)

// AllProviders returns the canonical ordered list of supported OAuth providers.
func AllProviders() []ProviderType {
	return []ProviderType{
		ProviderClaude,
		ProviderCodex,
		ProviderCopilot,
		ProviderGemini,
	}
}

// ParseProviderType validates and normalizes a provider string (accepting both
// short names like "claude" and endpoint names like "oauth-claude").
func ParseProviderType(raw string) (ProviderType, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	normalized = strings.TrimPrefix(normalized, "oauth-")
	p := ProviderType(normalized)
	if !p.IsValid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidProvider, raw)
	}
	return p, nil
}

// IsValid reports whether p is one of the supported OAuth provider types.
func (p ProviderType) IsValid() bool {
	switch p {
	case ProviderClaude, ProviderCodex, ProviderCopilot, ProviderGemini:
		return true
	default:
		return false
	}
}

// EndpointName returns the provider.AiEndpoint registration name (e.g., "oauth-claude").
func (p ProviderType) EndpointName() string {
	return "oauth-" + string(p)
}

// Account represents a single consumer OAuth subscription credential in the pool.
// All secret token fields are marked json:"-" so accidental JSON marshaling can
// never leak credentials; encrypted disk persistence uses an internal DTO.
type Account struct {
	ID               string            `json:"id"`
	Provider         ProviderType      `json:"provider"`
	Email            string            `json:"email,omitempty"`
	Label            string            `json:"label,omitempty"`
	AccessToken      string            `json:"-"`
	RefreshToken     string            `json:"-"`
	IDToken          string            `json:"-"`
	CopilotToken     string            `json:"-"`
	CopilotExpiresAt time.Time         `json:"copilot_expires_at,omitzero"`
	ExpiresAt        time.Time         `json:"expires_at,omitzero"`
	Scopes           []string          `json:"scopes,omitempty"`
	ProxyURL         string            `json:"proxy_url,omitempty"`
	Priority         int               `json:"priority"`
	Weight           int               `json:"weight"`
	Enabled          bool              `json:"enabled"`
	Status           AccountStatus     `json:"status"`
	LastError        string            `json:"last_error,omitempty"`
	LastRefreshedAt  time.Time         `json:"last_refreshed_at,omitzero"`
	CreatedAt        time.Time         `json:"created_at,omitzero"`
	UpdatedAt        time.Time         `json:"updated_at,omitzero"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// Clone returns a deep copy of the Account safe for concurrent use.
func (a *Account) Clone() *Account {
	if a == nil {
		return nil
	}
	cp := *a
	if a.Scopes != nil {
		cp.Scopes = slices.Clone(a.Scopes)
	}
	if a.Metadata != nil {
		cp.Metadata = maps.Clone(a.Metadata)
	}
	return &cp
}

// EffectiveToken returns the bearer token to send to upstream inference APIs.
// For GitHub Copilot, this is the short-lived CopilotToken when present.
func (a *Account) EffectiveToken() string {
	if a == nil {
		return ""
	}
	if a.Provider == ProviderCopilot {
		if a.CopilotToken != "" {
			return a.CopilotToken
		}
		return a.AccessToken
	}
	return a.AccessToken
}

// EffectiveExpiresAt returns the expiration timestamp that governs proactive refresh.
// For GitHub Copilot, this tracks the short-lived Copilot JWT expiration when set.
func (a *Account) EffectiveExpiresAt() time.Time {
	if a == nil {
		return time.Time{}
	}
	if a.Provider == ProviderCopilot && !a.CopilotExpiresAt.IsZero() {
		return a.CopilotExpiresAt
	}
	return a.ExpiresAt
}

// CanRefresh reports whether the account has credentials allowing token refresh.
func (a *Account) CanRefresh() bool {
	if a == nil {
		return false
	}
	if a.Provider == ProviderCopilot {
		return a.AccessToken != "" || a.RefreshToken != ""
	}
	return a.RefreshToken != ""
}

// CooldownInfo describes an active model-scoped (or account-wide) cooldown.
type CooldownInfo struct {
	Model  string    `json:"model"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`
}

// PublicAccount is a secret-free projection of Account suitable for HTTP APIs,
// logs, and management dashboards. It contains zero access/refresh/ID/Copilot tokens.
type PublicAccount struct {
	ID               string            `json:"id"`
	Provider         ProviderType      `json:"provider"`
	Email            string            `json:"email,omitempty"`
	Label            string            `json:"label,omitempty"`
	ExpiresAt        time.Time         `json:"expires_at,omitzero"`
	CopilotExpiresAt time.Time         `json:"copilot_expires_at,omitzero"`
	Scopes           []string          `json:"scopes,omitempty"`
	ProxyURL         string            `json:"proxy_url,omitempty"`
	Priority         int               `json:"priority"`
	Weight           int               `json:"weight"`
	Enabled          bool              `json:"enabled"`
	Status           AccountStatus     `json:"status"`
	LastError        string            `json:"last_error,omitempty"`
	LastRefreshedAt  time.Time         `json:"last_refreshed_at,omitzero"`
	CreatedAt        time.Time         `json:"created_at,omitzero"`
	UpdatedAt        time.Time         `json:"updated_at,omitzero"`
	HasRefreshToken  bool              `json:"has_refresh_token"`
	ModelCooldowns   []CooldownInfo    `json:"model_cooldowns,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// ToPublic builds a secret-free PublicAccount view of a, incorporating any active
// model cooldowns and redacting embedded credentials in ProxyURL.
func (a *Account) ToPublic(cooldowns []CooldownInfo) PublicAccount {
	if a == nil {
		return PublicAccount{}
	}
	status := a.Status
	if !a.Enabled {
		status = StatusDisabled
	} else if len(cooldowns) > 0 && status == StatusActive {
		status = StatusCoolingDown
	}
	var scopes []string
	if len(a.Scopes) > 0 {
		scopes = slices.Clone(a.Scopes)
	}
	var meta map[string]string
	if len(a.Metadata) > 0 {
		meta = maps.Clone(a.Metadata)
	}
	var cds []CooldownInfo
	if len(cooldowns) > 0 {
		cds = slices.Clone(cooldowns)
	}
	return PublicAccount{
		ID:               a.ID,
		Provider:         a.Provider,
		Email:            a.Email,
		Label:            a.Label,
		ExpiresAt:        a.ExpiresAt,
		CopilotExpiresAt: a.CopilotExpiresAt,
		Scopes:           scopes,
		ProxyURL:         redactProxyURL(a.ProxyURL),
		Priority:         a.Priority,
		Weight:           a.Weight,
		Enabled:          a.Enabled,
		Status:           status,
		LastError:        a.LastError,
		LastRefreshedAt:  a.LastRefreshedAt,
		CreatedAt:        a.CreatedAt,
		UpdatedAt:        a.UpdatedAt,
		HasRefreshToken:  a.CanRefresh(),
		ModelCooldowns:   cds,
		Metadata:         meta,
	}
}

// redactProxyURL strips any embedded user:password from a proxy URL before
// returning it over public management APIs.
func redactProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "[invalid-proxy-url]"
	}
	if parsed.User != nil {
		parsed.User = url.User("redacted")
	}
	return parsed.String()
}

// ProviderHealth summarizes account health for a single OAuth provider.
type ProviderHealth struct {
	Provider     ProviderType `json:"provider"`
	EndpointName string       `json:"endpoint_name"`
	Total        int          `json:"total"`
	Active       int          `json:"active"`
	CoolingDown  int          `json:"cooling_down"`
	Expired      int          `json:"expired"`
	Disabled     int          `json:"disabled"`
	Error        int          `json:"error"`
}

// PoolStatus is the management API snapshot of the OAuth pool state.
type PoolStatus struct {
	Enabled             bool                            `json:"enabled"`
	SelectionStrategy   string                          `json:"selection_strategy"`
	RefreshAhead        string                          `json:"refresh_ahead"`
	CooldownDefault     string                          `json:"cooldown_default"`
	TotalAccounts       int                             `json:"total_accounts"`
	ActiveAccounts      int                             `json:"active_accounts"`
	CoolingDownAccounts int                             `json:"cooling_down_accounts"`
	ExpiredAccounts     int                             `json:"expired_accounts"`
	DisabledAccounts    int                             `json:"disabled_accounts"`
	ErrorAccounts       int                             `json:"error_accounts"`
	Providers           map[ProviderType]ProviderHealth `json:"providers"`
}

// AccountPatch specifies mutable metadata updates for an existing account.
type AccountPatch struct {
	Enabled  *bool
	Priority *int
	Weight   *int
	Label    *string
	ProxyURL *string
}

// ImportAccountRequest allows importing pre-existing OAuth tokens (e.g., for
// migrating accounts from CLIProxyAPI or local CLI credential files).
type ImportAccountRequest struct {
	ID           string            `json:"id,omitempty"`
	Provider     ProviderType      `json:"provider"`
	Email        string            `json:"email,omitempty"`
	Label        string            `json:"label,omitempty"`
	AccessToken  string            `json:"access_token,omitempty"`
	RefreshToken string            `json:"refresh_token,omitempty"`
	IDToken      string            `json:"id_token,omitempty"`
	CopilotToken string            `json:"copilot_token,omitempty"`
	ExpiresAt    *time.Time        `json:"expires_at,omitempty"`
	ExpiresIn    int64             `json:"expires_in,omitempty"`
	Scopes       []string          `json:"scopes,omitempty"`
	ProxyURL     string            `json:"proxy_url,omitempty"`
	Priority     int               `json:"priority,omitempty"`
	Weight       int               `json:"weight,omitempty"`
	Enabled      *bool             `json:"enabled,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}
