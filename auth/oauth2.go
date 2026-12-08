package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2/microsoft"
)

// OAuth2Config represents OAuth2 provider configuration
type OAuth2Config struct {
	// Provider type (google, microsoft, github, generic)
	Provider string `yaml:"provider"`

	// OAuth2 client credentials
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`

	// OAuth2 endpoints (for generic providers)
	AuthURL     string `yaml:"auth_url,omitempty"`
	TokenURL    string `yaml:"token_url,omitempty"`
	UserInfoURL string `yaml:"user_info_url,omitempty"`

	// OAuth2 scopes
	Scopes []string `yaml:"scopes"`

	// Redirect URL
	RedirectURL string `yaml:"redirect_url"`

	// Additional parameters
	Params map[string]string `yaml:"params,omitempty"`
}

// OAuth2Manager handles OAuth2 authentication flows
type OAuth2Manager struct {
	mu           sync.RWMutex
	configs      map[string]*oauth2.Config
	userInfoURLs map[string]string
	roleResolver UserRoleResolver
	logger       *zap.SugaredLogger
	jwtManager   *JWTManager
}

// OAuth2UserInfo represents user information from OAuth2 provider
type OAuth2UserInfo struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Username string `json:"login,omitempty"`
	Picture  string `json:"picture,omitempty"`
	Provider string `json:"-"`
}

// NewOAuth2Manager creates a new OAuth2 manager
func NewOAuth2Manager(configs map[string]*OAuth2Config, jwtManager *JWTManager, logger *zap.SugaredLogger) (*OAuth2Manager, error) {
	oauth2Configs := make(map[string]*oauth2.Config)
	userInfoURLs := make(map[string]string)

	for name, config := range configs {
		if config == nil {
			return nil, fmt.Errorf("OAuth2 config for %s must not be nil", name)
		}
		oauth2Config, err := createOAuth2Config(config)
		if err != nil {
			return nil, fmt.Errorf("failed to create OAuth2 config for %s: %w", name, err)
		}
		oauth2Configs[name] = oauth2Config
		if strings.TrimSpace(config.UserInfoURL) != "" {
			userInfoURLs[name] = strings.TrimSpace(config.UserInfoURL)
		}
	}

	return &OAuth2Manager{
		configs:      oauth2Configs,
		userInfoURLs: userInfoURLs,
		logger:       logger,
		jwtManager:   jwtManager,
	}, nil
}

// SetRoleResolver configures an optional callback to resolve roles and
// permissions for OAuth2-authenticated subjects. When nil, the manager falls
// back to jwtManager's RoleResolver (if configured) or least-privilege defaults.
func (o *OAuth2Manager) SetRoleResolver(resolver UserRoleResolver) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.roleResolver = resolver
	o.mu.Unlock()
}

func (o *OAuth2Manager) resolveUserRoles(ctx context.Context, subject string) ([]string, []string, error) {
	o.mu.RLock()
	resolver := o.roleResolver
	o.mu.RUnlock()

	if resolver != nil {
		return resolver.ResolveRoles(ctx, subject)
	}
	if o.jwtManager != nil {
		return o.jwtManager.resolveUserRoles(ctx, subject)
	}
	roles, permissions := defaultLeastPrivilegeRoles()
	return roles, permissions, nil
}

// createOAuth2Config creates oauth2.Config from OAuth2Config
func createOAuth2Config(config *OAuth2Config) (*oauth2.Config, error) {
	oauth2Config := &oauth2.Config{
		ClientID:     config.ClientID,
		ClientSecret: config.ClientSecret,
		RedirectURL:  config.RedirectURL,
		Scopes:       config.Scopes,
	}

	switch strings.ToLower(config.Provider) {
	case "google":
		oauth2Config.Endpoint = google.Endpoint
		if len(oauth2Config.Scopes) == 0 {
			oauth2Config.Scopes = []string{"openid", "email", "profile"}
		}
	case "microsoft":
		oauth2Config.Endpoint = microsoft.AzureADEndpoint("")
		if len(oauth2Config.Scopes) == 0 {
			oauth2Config.Scopes = []string{"openid", "email", "profile"}
		}
	case "github":
		// #nosec G101 -- OAuth provider endpoint URL, not a credential
		oauth2Config.Endpoint = oauth2.Endpoint{
			AuthURL:  "https://github.com/login/oauth/authorize",
			TokenURL: "https://github.com/login/oauth/access_token",
		}
		if len(oauth2Config.Scopes) == 0 {
			oauth2Config.Scopes = []string{"user:email"}
		}
	case "generic":
		if config.AuthURL == "" || config.TokenURL == "" {
			return nil, fmt.Errorf("auth_url and token_url are required for generic provider")
		}
		oauth2Config.Endpoint = oauth2.Endpoint{
			AuthURL:  config.AuthURL,
			TokenURL: config.TokenURL,
		}
	default:
		return nil, fmt.Errorf("unsupported OAuth2 provider: %s", config.Provider)
	}

	return oauth2Config, nil
}

// GenerateStateToken generates a cryptographically secure state token for OAuth2 flow.
func (o *OAuth2Manager) GenerateStateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate random OAuth2 state bytes: %w", err)
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// GetAuthURL generates OAuth2 authorization URL
func (o *OAuth2Manager) GetAuthURL(provider, state string) (string, error) {
	config, exists := o.configs[provider]
	if !exists {
		return "", fmt.Errorf("OAuth2 provider %s not configured", provider)
	}

	return config.AuthCodeURL(state, oauth2.AccessTypeOffline), nil
}

// ExchangeCode exchanges authorization code for access token
func (o *OAuth2Manager) ExchangeCode(provider, code string) (*oauth2.Token, error) {
	config, exists := o.configs[provider]
	if !exists {
		return nil, fmt.Errorf("OAuth2 provider %s not configured", provider)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	token, err := config.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange code for token: %w", err)
	}

	return token, nil
}

// GetUserInfo fetches user information from OAuth2 provider
func (o *OAuth2Manager) GetUserInfo(provider string, token *oauth2.Token) (*OAuth2UserInfo, error) {
	config, exists := o.configs[provider]
	if !exists {
		return nil, fmt.Errorf("OAuth2 provider %s not configured", provider)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := config.Client(ctx, token)

	userInfoURL := o.userInfoURLs[provider]
	if userInfoURL == "" {
		switch strings.ToLower(provider) {
		case "google":
			userInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"
		case "microsoft":
			userInfoURL = "https://graph.microsoft.com/v1.0/me"
		case "github":
			userInfoURL = "https://api.github.com/user"
		default:
			return nil, fmt.Errorf("user info URL not configured for provider %s", provider)
		}
	}

	resp, err := client.Get(userInfoURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch user info: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch user info: HTTP %d", resp.StatusCode)
	}

	var userInfo OAuth2UserInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAuthBodyBytes)).Decode(&userInfo); err != nil {
		return nil, fmt.Errorf("failed to decode user info: %w", err)
	}

	userInfo.Provider = provider

	// Handle provider-specific field mappings
	switch strings.ToLower(provider) {
	case "github":
		if userInfo.Username == "" {
			userInfo.Username = userInfo.Name
		}
	case "microsoft":
		if userInfo.Username == "" {
			userInfo.Username = userInfo.Email
		}
	}

	return &userInfo, nil
}

// HandleOAuth2Login handles OAuth2 login initiation
func (o *OAuth2Manager) HandleOAuth2Login(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		http.Error(w, "Provider parameter required", http.StatusBadRequest)
		return
	}

	state, err := o.GenerateStateToken()
	if err != nil {
		if o.logger != nil {
			o.logger.Errorw("Failed to generate OAuth2 state token", "provider", provider, "error", err)
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	authURL, err := o.GetAuthURL(provider, state)
	if err != nil {
		if o.logger != nil {
			o.logger.Errorw("Failed to generate auth URL", "provider", provider, "error", err)
		}
		http.Error(w, "Invalid provider", http.StatusBadRequest)
		return
	}

	// Store state in session/cookie for verification
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600, // 10 minutes
	})

	http.Redirect(w, r, authURL, http.StatusTemporaryRedirect)
}

// HandleOAuth2Callback handles OAuth2 callback
func (o *OAuth2Manager) HandleOAuth2Callback(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		http.Error(w, "Provider parameter required", http.StatusBadRequest)
		return
	}

	// Verify state parameter in constant time
	state := r.URL.Query().Get("state")
	stateCookie, err := r.Cookie("oauth_state")
	if err != nil || state == "" || stateCookie.Value == "" ||
		subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(state)) != 1 {
		http.Error(w, "Invalid state parameter", http.StatusBadRequest)
		return
	}

	// Clear state cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	// Check for error in callback
	if errorParam := r.URL.Query().Get("error"); errorParam != "" {
		errorDesc := r.URL.Query().Get("error_description")
		if o.logger != nil {
			o.logger.Errorw("OAuth2 callback error", "error", errorParam, "description", errorDesc)
		}
		http.Error(w, "OAuth2 authentication failed: "+errorParam, http.StatusBadRequest)
		return
	}

	// Exchange code for token
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "Authorization code required", http.StatusBadRequest)
		return
	}

	token, err := o.ExchangeCode(provider, code)
	if err != nil {
		if o.logger != nil {
			o.logger.Errorw("Failed to exchange code", "provider", provider, "error", err)
		}
		http.Error(w, "Failed to exchange authorization code", http.StatusInternalServerError)
		return
	}

	// Get user information
	userInfo, err := o.GetUserInfo(provider, token)
	if err != nil {
		if o.logger != nil {
			o.logger.Errorw("Failed to get user info", "provider", provider, "error", err)
		}
		http.Error(w, "Failed to get user information", http.StatusInternalServerError)
		return
	}

	if o.jwtManager == nil || o.jwtManager.config == nil {
		if o.logger != nil {
			o.logger.Error("JWT manager not configured for OAuth2 callback")
		}
		http.Error(w, "Authentication service misconfigured", http.StatusInternalServerError)
		return
	}

	// Resolve roles and permissions via optional callback (least-privilege default when nil).
	userID := fmt.Sprintf("%s:%s", provider, userInfo.ID)
	roles, permissions, err := o.resolveUserRoles(r.Context(), userID)
	if err != nil {
		if o.logger != nil {
			o.logger.Warnw("Failed to resolve roles for OAuth2 subject", "provider", provider, "error", err)
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	accessToken, refreshToken, err := o.jwtManager.GenerateToken(
		userID,
		userInfo.Email,
		userInfo.Username,
		roles,
		permissions,
		"", // teamID
		"", // organization
	)
	if err != nil {
		if o.logger != nil {
			o.logger.Errorw("Failed to generate JWT tokens", "error", err)
		}
		http.Error(w, "Failed to generate tokens", http.StatusInternalServerError)
		return
	}

	// Return tokens as JSON
	response := TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(o.jwtManager.config.TokenExpiration.Seconds()),
	}

	w.Header().Set("Content-Type", "application/json")
	// #nosec G117 -- OAuth2 callback intentionally returns issued access_token
	if err := json.NewEncoder(w).Encode(response); err != nil && o.logger != nil {
		o.logger.Errorw("Failed to encode OAuth2 token response", "error", err)
	}
}

// RegisterOAuth2Routes registers OAuth2 routes
func (o *OAuth2Manager) RegisterOAuth2Routes(mux *http.ServeMux) {
	mux.HandleFunc("/auth/oauth2/login", o.HandleOAuth2Login)
	mux.HandleFunc("/auth/oauth2/callback", o.HandleOAuth2Callback)
}

// ValidateOAuth2Token validates an OAuth2 access token with the provider
func (o *OAuth2Manager) ValidateOAuth2Token(provider string, tokenString string) (*OAuth2UserInfo, error) {
	// Create a token object
	token := &oauth2.Token{
		AccessToken: tokenString,
		TokenType:   "Bearer",
	}

	// Get user info to validate token
	userInfo, err := o.GetUserInfo(provider, token)
	if err != nil {
		return nil, fmt.Errorf("invalid OAuth2 token: %w", err)
	}

	return userInfo, nil
}
