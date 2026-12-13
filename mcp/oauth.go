package mcp

import (
	"bytes"
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	// Default OAuth 2.1 server limits and lifetimes.
	defaultOAuthAuthCodeTTL     = 5 * time.Minute
	defaultOAuthAccessTokenTTL  = 1 * time.Hour
	defaultOAuthRefreshTokenTTL = 24 * time.Hour
	defaultOAuthMaxClients      = 1024
	defaultOAuthMaxCodes        = 4096
	defaultOAuthMaxTokens       = 8192
	maxOAuthRequestBodyBytes    = 64 << 10
	maxOAuthTokenResponseBytes  = 1 << 20
	oauthTokenRefreshSkew       = 30 * time.Second
	oauthAccessTokenPrefix      = "ogem_at_"

	// Two-legged upstream MCP authentication modes.
	UpstreamAuthStatic = "static"
	UpstreamAuthBearer = "bearer"
	// #nosec G101 -- upstream auth mode identifier, not a hardcoded credential
	UpstreamAuthOAuth2ClientCredentials = "oauth2_client_credentials"
	// #nosec G101 -- upstream auth mode identifier, not a hardcoded credential
	UpstreamAuthCallerPassthrough = "caller_passthrough"
	UpstreamAuthBYOK              = "byok"

	// HeaderMCPServerAuthPrefix is the caller header prefix for BYOK per-server upstream auth:
	// X-MCP-Server-Auth-{serverName}.
	HeaderMCPServerAuthPrefix = "X-MCP-Server-Auth-"
)

var (
	// ErrInvalidOAuthConfig indicates malformed OAuth server or upstream auth configuration.
	ErrInvalidOAuthConfig = errors.New("invalid mcp oauth configuration")

	// ErrInvalidToken indicates a malformed, forged, revoked, or unrecognized OAuth token.
	ErrInvalidToken = errors.New("invalid mcp oauth access token")

	// ErrTokenExpired indicates a verified OAuth access token has passed its expiration time.
	ErrTokenExpired = errors.New("mcp oauth access token expired")

	// ErrMissingUpstreamAuth indicates caller-supplied upstream credentials were not provided.
	ErrMissingUpstreamAuth = errors.New("missing caller credentials for upstream mcp server")
)

var defaultOAuthScopes = []string{
	"mcp:tools",
	"mcp:resources",
	"mcp:prompts",
}

// AuthorizeRequest carries validated parameters from GET /v1/mcp/oauth/authorize.
type AuthorizeRequest struct {
	ClientID            string
	RedirectURI         string
	Scope               string
	State               string
	Resource            string
	CodeChallenge       string
	CodeChallengeMethod string
}

// OAuthConfig configures the MCP OAuth 2.1 authorization server (RFC 9728, RFC 8414, RFC 7591, PKCE S256).
type OAuthConfig struct {
	// Enabled activates the MCP OAuth 2.1 authorization server endpoints and bearer verification.
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`

	// Issuer is the canonical OAuth 2.1 issuer URL (e.g. "https://gateway.example.com").
	// If empty, metadata handlers infer the scheme and host from the incoming request.
	Issuer string `yaml:"issuer,omitempty" json:"issuer,omitempty"`

	// Resource is the protected MCP resource identifier (defaults to "<Issuer>/v1/mcp").
	Resource string `yaml:"resource,omitempty" json:"resource,omitempty"`

	// SigningKey is the HMAC-SHA256 key used to sign and verify access tokens.
	// If empty, SigningKeySecret is used when provided, otherwise a 32-byte random key is generated.
	SigningKey []byte `yaml:"-" json:"-"`

	// SigningKeySecret is the YAML/config string form of SigningKey.
	SigningKeySecret string `yaml:"signing_key,omitempty" json:"-"`

	// ScopesSupported lists OAuth scopes advertised in discovery metadata.
	ScopesSupported []string `yaml:"scopes_supported,omitempty" json:"scopes_supported,omitempty"`

	// AuthCodeTTL sets authorization code lifetime (default 5m).
	AuthCodeTTL time.Duration `yaml:"auth_code_ttl,omitempty" json:"auth_code_ttl,omitempty"`

	// AccessTokenTTL sets issued access token lifetime (default 1h).
	AccessTokenTTL time.Duration `yaml:"access_token_ttl,omitempty" json:"access_token_ttl,omitempty"`

	// RefreshTokenTTL sets issued refresh token lifetime (default 24h).
	RefreshTokenTTL time.Duration `yaml:"refresh_token_ttl,omitempty" json:"refresh_token_ttl,omitempty"`

	// MaxClients caps the bounded Dynamic Client Registration store (default 1024).
	MaxClients int `yaml:"max_clients,omitempty" json:"max_clients,omitempty"`

	// MaxCodes caps the bounded in-flight authorization code store (default 4096).
	MaxCodes int `yaml:"max_codes,omitempty" json:"max_codes,omitempty"`

	// MaxTokens caps the bounded refresh/revocation store (default 8192).
	MaxTokens int `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`

	// DisableDynamicRegistration disables POST /v1/mcp/oauth/register when true.
	DisableDynamicRegistration bool `yaml:"disable_dynamic_registration,omitempty" json:"disable_dynamic_registration,omitempty"`

	// AuthorizeHook optionally resolves the authenticated user subject and granted scopes
	// during GET /v1/mcp/oauth/authorize. Returning an error denies authorization.
	AuthorizeHook func(r *http.Request, req AuthorizeRequest) (subject string, scopes []string, err error) `yaml:"-" json:"-"`

	// Now optionally overrides time.Now for deterministic expiry testing.
	Now func() time.Time `yaml:"-" json:"-"`
}

// ProtectedResourceMetadata conforms to RFC 9728 OAuth 2.0 Protected Resource Metadata.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
}

// AuthorizationServerMetadata conforms to RFC 8414 OAuth 2.0 Authorization Server Metadata.
type AuthorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported,omitempty"`
}

// ClientRegistrationRequest carries RFC 7591 Dynamic Client Registration inputs.
type ClientRegistrationRequest struct {
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

// ClientRegistrationResponse carries RFC 7591 Dynamic Client Registration outputs.
type ClientRegistrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientSecretExpiresAt   int64    `json:"client_secret_expires_at,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris,omitempty"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope,omitempty"`
}

// TokenResponse represents an OAuth 2.1 token endpoint JSON response.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

// AccessTokenClaims represents the verified claims embedded inside an MCP OAuth access token.
type AccessTokenClaims struct {
	TokenID   string    `json:"jti"`
	Issuer    string    `json:"iss"`
	Subject   string    `json:"sub"`
	ClientID  string    `json:"client_id"`
	Audience  string    `json:"aud,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	Scopes    []string  `json:"-"`
	IssuedAt  int64     `json:"iat"`
	ExpiresAt int64     `json:"exp"`
	Expires   time.Time `json:"-"`
}

type registeredOAuthClient struct {
	clientID         string
	secretHash       [32]byte
	hasSecret        bool
	clientName       string
	redirectURIs     []string
	grantTypes       []string
	responseTypes    []string
	authMethod       string
	allowedScopes    []string
	issuedAt         time.Time
	orderElem        *list.Element
	secretIssuedOnce bool
}

type oauthAuthCode struct {
	code          string
	clientID      string
	redirectURI   string
	codeChallenge string
	scope         string
	resource      string
	subject       string
	expiresAt     time.Time
	orderElem     *list.Element
}

type oauthRefreshRecord struct {
	tokenHash [32]byte
	clientID  string
	subject   string
	scope     string
	resource  string
	expiresAt time.Time
	orderElem *list.Element
}

type oauthRevokedRecord struct {
	tokenID   string
	expiresAt time.Time
	orderElem *list.Element
}

// OAuthServer implements MCP OAuth 2.1 discovery, RFC 7591 Dynamic Client Registration,
// PKCE S256 authorization code flow, refresh token rotation, client credentials grant,
// and cryptographic access token verification.
type OAuthServer struct {
	issuer                     string
	resource                   string
	signingKey                 []byte
	scopesSupported            []string
	authCodeTTL                time.Duration
	accessTokenTTL             time.Duration
	refreshTokenTTL            time.Duration
	maxClients                 int
	maxCodes                   int
	maxTokens                  int
	disableDynamicRegistration bool
	authorizeHook              func(r *http.Request, req AuthorizeRequest) (string, []string, error)
	nowFn                      func() time.Time

	mu            sync.Mutex
	clients       map[string]*registeredOAuthClient
	clientOrder   *list.List
	codes         map[string]*oauthAuthCode
	codeOrder     *list.List
	refreshTokens map[[32]byte]*oauthRefreshRecord
	refreshOrder  *list.List
	revoked       map[string]*oauthRevokedRecord
	revokedOrder  *list.List
}

// NewOAuthServer creates a thread-safe MCP OAuth 2.1 server with bounded in-memory stores.
func NewOAuthServer(cfg OAuthConfig) (*OAuthServer, error) {
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	if issuer != "" {
		u, err := url.Parse(issuer)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%w: issuer must be a valid http or https URL", ErrInvalidOAuthConfig)
		}
	}

	resource := strings.TrimRight(strings.TrimSpace(cfg.Resource), "/")

	var signingKey []byte
	if len(cfg.SigningKey) > 0 {
		signingKey = make([]byte, len(cfg.SigningKey))
		copy(signingKey, cfg.SigningKey)
	} else if secret := strings.TrimSpace(cfg.SigningKeySecret); secret != "" {
		signingKey = []byte(secret)
	} else {
		signingKey = make([]byte, 32)
		if _, err := rand.Read(signingKey); err != nil {
			return nil, fmt.Errorf("failed to generate oauth signing key: %w", err)
		}
	}

	scopes := make([]string, 0, len(cfg.ScopesSupported))
	for _, sc := range cfg.ScopesSupported {
		if s := strings.TrimSpace(sc); s != "" {
			scopes = append(scopes, s)
		}
	}
	if len(scopes) == 0 {
		scopes = append(scopes, defaultOAuthScopes...)
	}

	authCodeTTL := cfg.AuthCodeTTL
	if authCodeTTL <= 0 {
		authCodeTTL = defaultOAuthAuthCodeTTL
	}
	accessTTL := cfg.AccessTokenTTL
	if accessTTL <= 0 {
		accessTTL = defaultOAuthAccessTokenTTL
	}
	refreshTTL := cfg.RefreshTokenTTL
	if refreshTTL <= 0 {
		refreshTTL = defaultOAuthRefreshTokenTTL
	}
	maxClients := cfg.MaxClients
	if maxClients <= 0 {
		maxClients = defaultOAuthMaxClients
	}
	maxCodes := cfg.MaxCodes
	if maxCodes <= 0 {
		maxCodes = defaultOAuthMaxCodes
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultOAuthMaxTokens
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &OAuthServer{
		issuer:                     issuer,
		resource:                   resource,
		signingKey:                 signingKey,
		scopesSupported:            scopes,
		authCodeTTL:                authCodeTTL,
		accessTokenTTL:             accessTTL,
		refreshTokenTTL:            refreshTTL,
		maxClients:                 maxClients,
		maxCodes:                   maxCodes,
		maxTokens:                  maxTokens,
		disableDynamicRegistration: cfg.DisableDynamicRegistration,
		authorizeHook:              cfg.AuthorizeHook,
		nowFn:                      nowFn,
		clients:                    make(map[string]*registeredOAuthClient),
		clientOrder:                list.New(),
		codes:                      make(map[string]*oauthAuthCode),
		codeOrder:                  list.New(),
		refreshTokens:              make(map[[32]byte]*oauthRefreshRecord),
		refreshOrder:               list.New(),
		revoked:                    make(map[string]*oauthRevokedRecord),
		revokedOrder:               list.New(),
	}, nil
}

func (s *OAuthServer) effectiveIssuer(r *http.Request) string {
	if s.issuer != "" {
		return s.issuer
	}
	if r != nil && r.Host != "" {
		scheme := "https"
		if r.TLS == nil {
			if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); fwd != "" {
				scheme = strings.ToLower(strings.Split(fwd, ",")[0])
			} else {
				scheme = "http"
			}
		}
		return scheme + "://" + r.Host
	}
	return "http://localhost"
}

func (s *OAuthServer) effectiveResource(r *http.Request) string {
	if s.resource != "" {
		return s.resource
	}
	return s.effectiveIssuer(r) + "/v1/mcp"
}

// ClientCount returns the number of currently registered dynamic OAuth clients.
func (s *OAuthServer) ClientCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// HandleProtectedResourceMetadata serves GET /.well-known/oauth-protected-resource
// and /.well-known/oauth-protected-resource/v1/mcp (RFC 9728).
func (s *OAuthServer) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method must be GET")
		return
	}
	issuer := s.effectiveIssuer(r)
	meta := ProtectedResourceMetadata{
		Resource:               s.effectiveResource(r),
		AuthorizationServers:   []string{issuer},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        append([]string(nil), s.scopesSupported...),
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, meta)
}

// HandleAuthorizationServerMetadata serves GET /.well-known/oauth-authorization-server (RFC 8414).
func (s *OAuthServer) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method must be GET")
		return
	}
	issuer := s.effectiveIssuer(r)
	meta := AuthorizationServerMetadata{
		Issuer:                            issuer,
		AuthorizationEndpoint:             issuer + "/v1/mcp/oauth/authorize",
		TokenEndpoint:                     issuer + "/v1/mcp/oauth/token",
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token", "client_credentials"},
		TokenEndpointAuthMethodsSupported: []string{"none", "client_secret_post", "client_secret_basic"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		ScopesSupported:                   append([]string(nil), s.scopesSupported...),
	}
	if !s.disableDynamicRegistration {
		meta.RegistrationEndpoint = issuer + "/v1/mcp/oauth/register"
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, meta)
}

// RegisterClient programmatically registers an OAuth 2.1 client in the bounded client store.
func (s *OAuthServer) RegisterClient(req ClientRegistrationRequest) (*ClientRegistrationResponse, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: oauth server is nil", ErrInvalidOAuthConfig)
	}

	grantTypes := normalizeOAuthStringList(req.GrantTypes)
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	hasAuthCode := false
	hasClientCreds := false
	for _, gt := range grantTypes {
		switch gt {
		case "authorization_code":
			hasAuthCode = true
		case "refresh_token":
		case "client_credentials":
			hasClientCreds = true
		default:
			return nil, fmt.Errorf("%w: unsupported grant_type %q", ErrInvalidOAuthConfig, gt)
		}
	}

	redirectURIs := normalizeOAuthStringList(req.RedirectURIs)
	if hasAuthCode && len(redirectURIs) == 0 {
		return nil, fmt.Errorf("%w: redirect_uris is required for authorization_code grant", ErrInvalidOAuthConfig)
	}
	for _, uri := range redirectURIs {
		if err := validateRedirectURI(uri); err != nil {
			return nil, err
		}
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		if hasClientCreds {
			authMethod = "client_secret_basic"
		} else {
			authMethod = "none"
		}
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		return nil, fmt.Errorf("%w: unsupported token_endpoint_auth_method %q", ErrInvalidOAuthConfig, authMethod)
	}
	if hasClientCreds && authMethod == "none" {
		return nil, fmt.Errorf("%w: client_credentials grant requires confidential client authentication", ErrInvalidOAuthConfig)
	}

	responseTypes := normalizeOAuthStringList(req.ResponseTypes)
	if len(responseTypes) == 0 && hasAuthCode {
		responseTypes = []string{"code"}
	}
	for _, rt := range responseTypes {
		if rt != "code" {
			return nil, fmt.Errorf("%w: unsupported response_type %q", ErrInvalidOAuthConfig, rt)
		}
	}

	clientID, err := randomPrefixedToken("mcpc_", 16)
	if err != nil {
		return nil, err
	}

	var rawSecret string
	var secretHash [32]byte
	hasSecret := authMethod != "none"
	if hasSecret {
		rawSecret, err = randomPrefixedToken("mcps_", 32)
		if err != nil {
			return nil, err
		}
		secretHash = sha256.Sum256([]byte(rawSecret))
	}

	allowedScopes := parseScopeList(req.Scope)
	now := s.nowFn().UTC()

	rec := &registeredOAuthClient{
		clientID:         clientID,
		secretHash:       secretHash,
		hasSecret:        hasSecret,
		clientName:       strings.TrimSpace(req.ClientName),
		redirectURIs:     redirectURIs,
		grantTypes:       grantTypes,
		responseTypes:    responseTypes,
		authMethod:       authMethod,
		allowedScopes:    allowedScopes,
		issuedAt:         now,
		secretIssuedOnce: hasSecret,
	}

	s.mu.Lock()
	for len(s.clients) >= s.maxClients {
		back := s.clientOrder.Back()
		if back == nil {
			break
		}
		evicted, _ := back.Value.(*registeredOAuthClient)
		s.clientOrder.Remove(back)
		if evicted != nil {
			delete(s.clients, evicted.clientID)
		}
	}
	rec.orderElem = s.clientOrder.PushFront(rec)
	s.clients[clientID] = rec
	s.mu.Unlock()

	return &ClientRegistrationResponse{
		ClientID:                clientID,
		ClientSecret:            rawSecret,
		ClientIDIssuedAt:        now.Unix(),
		ClientName:              rec.clientName,
		RedirectURIs:            append([]string(nil), redirectURIs...),
		GrantTypes:              append([]string(nil), grantTypes...),
		ResponseTypes:           append([]string(nil), responseTypes...),
		TokenEndpointAuthMethod: authMethod,
		Scope:                   strings.Join(allowedScopes, " "),
	}, nil
}

// HandleRegister serves POST /v1/mcp/oauth/register (RFC 7591 Dynamic Client Registration).
func (s *OAuthServer) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method must be POST")
		return
	}
	if s.disableDynamicRegistration {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "dynamic client registration is disabled")
		return
	}

	body, err := readBoundedBody(r.Body, maxOAuthRequestBodyBytes)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "failed to read registration payload")
		return
	}

	var req ClientRegistrationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "malformed JSON registration payload")
		return
	}

	resp, err := s.RegisterClient(req)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", sanitizeErrorMessage(err.Error()))
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	// #nosec G117 -- RFC 7591 registration intentionally returns freshly issued client_secret once
	encoded, err := json.Marshal(resp)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to encode registration response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(append(encoded, '\n'))
}

// HandleAuthorize serves GET /v1/mcp/oauth/authorize with strict client_id, redirect_uri,
// and PKCE S256 validation, issuing a short-lived single-use authorization code.
func (s *OAuthServer) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method must be GET")
		return
	}

	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	responseType := strings.TrimSpace(q.Get("response_type"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	scope := strings.TrimSpace(q.Get("scope"))
	state := q.Get("state")
	resource := strings.TrimSpace(q.Get("resource"))

	if clientID == "" || redirectURI == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "client_id and redirect_uri are required")
		return
	}

	s.mu.Lock()
	client, ok := s.clients[clientID]
	var allowedRedirect bool
	var registeredRedirectURI string
	var allowedGrant bool
	var clientScopes []string
	if ok {
		s.clientOrder.MoveToFront(client.orderElem)
		for _, uri := range client.redirectURIs {
			if uri == redirectURI {
				allowedRedirect = true
				registeredRedirectURI = uri
				break
			}
		}
		for _, gt := range client.grantTypes {
			if gt == "authorization_code" {
				allowedGrant = true
				break
			}
		}
		clientScopes = append([]string(nil), client.allowedScopes...)
	}
	s.mu.Unlock()

	// Never redirect when client_id or redirect_uri is invalid (prevents open redirect).
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", "unknown client_id")
		return
	}
	if !allowedRedirect {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "unregistered redirect_uri")
		return
	}
	if !allowedGrant {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client", "client is not authorized for authorization_code grant")
		return
	}
	if responseType != "code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
		return
	}
	if codeChallengeMethod != "S256" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code_challenge_method must be S256")
		return
	}
	if !isValidPKCEChallenge(codeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid or missing code_challenge")
		return
	}

	grantedScopes := resolveGrantedScopes(parseScopeList(scope), clientScopes, s.scopesSupported)
	subject := defaultOAuthSubject(r.Context())

	if s.authorizeHook != nil {
		hookSub, hookScopes, hookErr := s.authorizeHook(r, AuthorizeRequest{
			ClientID:            clientID,
			RedirectURI:         redirectURI,
			Scope:               strings.Join(grantedScopes, " "),
			State:               state,
			Resource:            resource,
			CodeChallenge:       codeChallenge,
			CodeChallengeMethod: codeChallengeMethod,
		})
		if hookErr != nil {
			writeOAuthError(w, http.StatusForbidden, "access_denied", sanitizeErrorMessage(hookErr.Error()))
			return
		}
		if strings.TrimSpace(hookSub) != "" {
			subject = strings.TrimSpace(hookSub)
		}
		if len(hookScopes) > 0 {
			grantedScopes = hookScopes
		}
	}

	code, err := randomPrefixedToken("mcpcode_", 24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate authorization code")
		return
	}

	now := s.nowFn().UTC()
	if resource == "" {
		resource = s.effectiveResource(r)
	}
	entry := &oauthAuthCode{
		code:          code,
		clientID:      clientID,
		redirectURI:   redirectURI,
		codeChallenge: codeChallenge,
		scope:         strings.Join(grantedScopes, " "),
		resource:      resource,
		subject:       subject,
		expiresAt:     now.Add(s.authCodeTTL),
	}

	s.mu.Lock()
	s.pruneExpiredCodesLocked(now)
	for len(s.codes) >= s.maxCodes {
		back := s.codeOrder.Back()
		if back == nil {
			break
		}
		evicted, _ := back.Value.(*oauthAuthCode)
		s.codeOrder.Remove(back)
		if evicted != nil {
			delete(s.codes, evicted.code)
		}
	}
	entry.orderElem = s.codeOrder.PushFront(entry)
	s.codes[code] = entry
	s.mu.Unlock()

	target, err := url.Parse(registeredRedirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid redirect_uri")
		return
	}
	params := target.Query()
	params.Set("code", code)
	if state != "" {
		params.Set("state", state)
	}
	target.RawQuery = params.Encode()

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	// #nosec G710 -- target host and path come exclusively from exact match in pre-registered client redirect_uris
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// HandleToken serves POST /v1/mcp/oauth/token supporting authorization_code (with PKCE S256),
// refresh_token (with rotation), and client_credentials grants.
func (s *OAuthServer) HandleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method must be POST")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	params, err := parseTokenRequestParams(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", sanitizeErrorMessage(err.Error()))
		return
	}

	clientID, clientSecret, hasBasic := extractClientCredentials(r, params)
	grantType := strings.TrimSpace(params.Get("grant_type"))

	switch grantType {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, params, clientID, clientSecret, hasBasic)
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, params, clientID, clientSecret, hasBasic)
	case "client_credentials":
		s.handleClientCredentialsGrant(w, r, params, clientID, clientSecret, hasBasic)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "unsupported grant_type")
	}
}

func (s *OAuthServer) handleAuthCodeGrant(
	w http.ResponseWriter,
	r *http.Request,
	params url.Values,
	clientID, clientSecret string,
	hasBasic bool,
) {
	code := strings.TrimSpace(params.Get("code"))
	redirectURI := strings.TrimSpace(params.Get("redirect_uri"))
	codeVerifier := strings.TrimSpace(params.Get("code_verifier"))

	if code == "" || redirectURI == "" || codeVerifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, redirect_uri, and code_verifier are required")
		return
	}
	if !isValidPKCEVerifier(codeVerifier) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid code_verifier format")
		return
	}

	client, errCode, errMsg := s.authenticateClient(clientID, clientSecret, hasBasic, "authorization_code")
	if errCode != "" {
		status := http.StatusBadRequest
		if errCode == "invalid_client" {
			status = http.StatusUnauthorized
		}
		writeOAuthError(w, status, errCode, errMsg)
		return
	}

	now := s.nowFn().UTC()

	// Consume authorization code atomically (strictly single-use).
	s.mu.Lock()
	entry, exists := s.codes[code]
	if exists {
		if entry.orderElem != nil {
			s.codeOrder.Remove(entry.orderElem)
		}
		delete(s.codes, code)
	}
	s.mu.Unlock()

	if !exists || entry == nil || now.After(entry.expiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid or expired")
		return
	}
	if entry.clientID != client.clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
		return
	}
	if entry.redirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if !verifyPKCES256(codeVerifier, entry.codeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE S256 code_verifier verification failed")
		return
	}

	issueRefresh := clientSupportsGrant(client.grantTypes, "refresh_token")
	resp, err := s.issueTokens(r, client.clientID, entry.subject, entry.scope, entry.resource, issueRefresh)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	writeTokenResponse(w, resp)
}

func (s *OAuthServer) handleRefreshTokenGrant(
	w http.ResponseWriter,
	r *http.Request,
	params url.Values,
	clientID, clientSecret string,
	hasBasic bool,
) {
	rawRefresh := strings.TrimSpace(params.Get("refresh_token"))
	if rawRefresh == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	client, errCode, errMsg := s.authenticateClient(clientID, clientSecret, hasBasic, "refresh_token")
	if errCode != "" {
		status := http.StatusBadRequest
		if errCode == "invalid_client" {
			status = http.StatusUnauthorized
		}
		writeOAuthError(w, status, errCode, errMsg)
		return
	}

	now := s.nowFn().UTC()
	hash := sha256.Sum256([]byte(rawRefresh))

	// Rotate refresh token atomically (old token becomes immediately unusable).
	s.mu.Lock()
	rec, exists := s.refreshTokens[hash]
	if exists {
		if rec.orderElem != nil {
			s.refreshOrder.Remove(rec.orderElem)
		}
		delete(s.refreshTokens, hash)
	}
	s.mu.Unlock()

	if !exists || rec == nil || now.After(rec.expiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid or expired")
		return
	}
	if rec.clientID != client.clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
		return
	}

	grantedScope := rec.scope
	if reqScope := parseScopeList(params.Get("scope")); len(reqScope) > 0 {
		original := parseScopeList(rec.scope)
		if !isScopeSubset(reqScope, original) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "requested scope exceeds original grant")
			return
		}
		grantedScope = strings.Join(reqScope, " ")
	}

	resp, err := s.issueTokens(r, client.clientID, rec.subject, grantedScope, rec.resource, true)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	writeTokenResponse(w, resp)
}

func (s *OAuthServer) handleClientCredentialsGrant(
	w http.ResponseWriter,
	r *http.Request,
	params url.Values,
	clientID, clientSecret string,
	hasBasic bool,
) {
	if clientSecret == "" {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client_secret is required for client_credentials grant")
		return
	}

	client, errCode, errMsg := s.authenticateClient(clientID, clientSecret, hasBasic, "client_credentials")
	if errCode != "" {
		status := http.StatusBadRequest
		if errCode == "invalid_client" {
			status = http.StatusUnauthorized
		}
		writeOAuthError(w, status, errCode, errMsg)
		return
	}

	reqScopes := parseScopeList(params.Get("scope"))
	granted := resolveGrantedScopes(reqScopes, client.allowedScopes, s.scopesSupported)
	resource := strings.TrimSpace(params.Get("resource"))
	if resource == "" {
		resource = s.effectiveResource(r)
	}

	resp, err := s.issueTokens(r, client.clientID, "client:"+client.clientID, strings.Join(granted, " "), resource, false)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	writeTokenResponse(w, resp)
}

func (s *OAuthServer) authenticateClient(
	clientID, clientSecret string,
	hasBasic bool,
	grantType string,
) (*registeredOAuthClient, string, string) {
	if clientID == "" {
		return nil, "invalid_client", "client_id is required"
	}

	s.mu.Lock()
	client, ok := s.clients[clientID]
	var snapshot registeredOAuthClient
	if ok {
		s.clientOrder.MoveToFront(client.orderElem)
		snapshot = *client
		snapshot.grantTypes = append([]string(nil), client.grantTypes...)
		snapshot.allowedScopes = append([]string(nil), client.allowedScopes...)
	}
	s.mu.Unlock()

	if !ok {
		return nil, "invalid_client", "unknown client_id"
	}
	if !clientSupportsGrant(snapshot.grantTypes, grantType) {
		return nil, "unauthorized_client", "client is not authorized for this grant type"
	}
	if snapshot.hasSecret {
		if clientSecret == "" {
			return nil, "invalid_client", "client_secret is required"
		}
		if snapshot.authMethod == "client_secret_basic" && !hasBasic && clientSecret == "" {
			return nil, "invalid_client", "HTTP Basic client authentication is required"
		}
		gotHash := sha256.Sum256([]byte(clientSecret))
		if subtle.ConstantTimeCompare(gotHash[:], snapshot.secretHash[:]) != 1 {
			return nil, "invalid_client", "invalid client credentials"
		}
	}
	return &snapshot, "", ""
}

func (s *OAuthServer) issueTokens(
	r *http.Request,
	clientID, subject, scope, resource string,
	withRefresh bool,
) (*TokenResponse, error) {
	now := s.nowFn().UTC()
	exp := now.Add(s.accessTokenTTL)

	tokenID, err := randomPrefixedToken("jti_", 16)
	if err != nil {
		return nil, err
	}

	claims := AccessTokenClaims{
		TokenID:   tokenID,
		Issuer:    s.effectiveIssuer(r),
		Subject:   subject,
		ClientID:  clientID,
		Audience:  resource,
		Scope:     scope,
		IssuedAt:  now.Unix(),
		ExpiresAt: exp.Unix(),
	}

	accessToken, err := s.signAccessToken(claims)
	if err != nil {
		return nil, err
	}

	resp := &TokenResponse{
		AccessToken: accessToken,
		TokenType:   "Bearer",
		ExpiresIn:   int64(s.accessTokenTTL / time.Second),
		Scope:       scope,
	}

	if withRefresh {
		rawRefresh, err := randomPrefixedToken("ogem_rt_", 32)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256([]byte(rawRefresh))
		rec := &oauthRefreshRecord{
			tokenHash: hash,
			clientID:  clientID,
			subject:   subject,
			scope:     scope,
			resource:  resource,
			expiresAt: now.Add(s.refreshTokenTTL),
		}

		s.mu.Lock()
		s.pruneExpiredRefreshLocked(now)
		for len(s.refreshTokens) >= s.maxTokens {
			back := s.refreshOrder.Back()
			if back == nil {
				break
			}
			evicted, _ := back.Value.(*oauthRefreshRecord)
			s.refreshOrder.Remove(back)
			if evicted != nil {
				delete(s.refreshTokens, evicted.tokenHash)
			}
		}
		rec.orderElem = s.refreshOrder.PushFront(rec)
		s.refreshTokens[hash] = rec
		s.mu.Unlock()

		resp.RefreshToken = rawRefresh
	}

	return resp, nil
}

func (s *OAuthServer) signAccessToken(claims AccessTokenClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return oauthAccessTokenPrefix + encodedPayload + "." + sig, nil
}

// ValidateAccessToken verifies an access token's HMAC-SHA256 signature, issuer (if configured),
// revocation status, and expiration timestamp, returning parsed claims.
func (s *OAuthServer) ValidateAccessToken(token string) (*AccessTokenClaims, error) {
	if s == nil {
		return nil, ErrInvalidToken
	}
	trimmed := strings.TrimSpace(token)
	if !strings.HasPrefix(trimmed, oauthAccessTokenPrefix) {
		return nil, ErrInvalidToken
	}
	body := strings.TrimPrefix(trimmed, oauthAccessTokenPrefix)
	dot := strings.IndexByte(body, '.')
	if dot <= 0 || dot >= len(body)-1 {
		return nil, ErrInvalidToken
	}
	encodedPayload := body[:dot]
	encodedSig := body[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil {
		return nil, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write([]byte(encodedPayload))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, expectedSig) {
		return nil, ErrInvalidToken
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return nil, ErrInvalidToken
	}
	var claims AccessTokenClaims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return nil, ErrInvalidToken
	}
	if claims.TokenID == "" || claims.ClientID == "" || claims.ExpiresAt <= 0 {
		return nil, ErrInvalidToken
	}
	if s.issuer != "" && claims.Issuer != s.issuer {
		return nil, ErrInvalidToken
	}

	now := s.nowFn().UTC()
	if now.Unix() >= claims.ExpiresAt {
		return nil, ErrTokenExpired
	}

	s.mu.Lock()
	s.pruneExpiredRevokedLocked(now)
	_, isRevoked := s.revoked[claims.TokenID]
	s.mu.Unlock()
	if isRevoked {
		return nil, ErrInvalidToken
	}

	claims.Scopes = parseScopeList(claims.Scope)
	claims.Expires = time.Unix(claims.ExpiresAt, 0).UTC()
	return &claims, nil
}

// RevokeToken invalidates an issued access token or refresh token.
func (s *OAuthServer) RevokeToken(token string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return
	}
	if strings.HasPrefix(trimmed, oauthAccessTokenPrefix) {
		claims, err := s.ValidateAccessToken(trimmed)
		if err != nil {
			return
		}
		now := s.nowFn().UTC()
		s.mu.Lock()
		s.pruneExpiredRevokedLocked(now)
		if _, exists := s.revoked[claims.TokenID]; !exists {
			for len(s.revoked) >= s.maxTokens {
				back := s.revokedOrder.Back()
				if back == nil {
					break
				}
				evicted, _ := back.Value.(*oauthRevokedRecord)
				s.revokedOrder.Remove(back)
				if evicted != nil {
					delete(s.revoked, evicted.tokenID)
				}
			}
			rec := &oauthRevokedRecord{
				tokenID:   claims.TokenID,
				expiresAt: claims.Expires,
			}
			rec.orderElem = s.revokedOrder.PushFront(rec)
			s.revoked[claims.TokenID] = rec
		}
		s.mu.Unlock()
		return
	}

	hash := sha256.Sum256([]byte(trimmed))
	s.mu.Lock()
	if rec, ok := s.refreshTokens[hash]; ok {
		if rec.orderElem != nil {
			s.refreshOrder.Remove(rec.orderElem)
		}
		delete(s.refreshTokens, hash)
	}
	s.mu.Unlock()
}

// ValidateBearerRequest extracts and validates an Authorization: Bearer token from r.
func (s *OAuthServer) ValidateBearerRequest(r *http.Request) (*AccessTokenClaims, error) {
	if r == nil {
		return nil, ErrInvalidToken
	}
	token, ok := parseBearerHeader(r.Header.Get("Authorization"))
	if !ok {
		return nil, ErrInvalidToken
	}
	return s.ValidateAccessToken(token)
}

// WriteUnauthorized responds with HTTP 401 and an RFC 9728 WWW-Authenticate header pointing to
// the protected resource metadata document.
func (s *OAuthServer) WriteUnauthorized(w http.ResponseWriter, r *http.Request, errCode, errDesc string) {
	metaURL := s.effectiveIssuer(r) + "/.well-known/oauth-protected-resource"
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s"`, metaURL))
	if errCode == "" {
		errCode = "invalid_token"
	}
	if errDesc == "" {
		errDesc = "valid OAuth 2.1 Bearer access token required"
	}
	writeOAuthError(w, http.StatusUnauthorized, errCode, errDesc)
}

func (s *OAuthServer) pruneExpiredCodesLocked(now time.Time) {
	for {
		back := s.codeOrder.Back()
		if back == nil {
			return
		}
		oldest, _ := back.Value.(*oauthAuthCode)
		if oldest == nil {
			s.codeOrder.Remove(back)
			continue
		}
		if now.Before(oldest.expiresAt) {
			return
		}
		s.codeOrder.Remove(back)
		delete(s.codes, oldest.code)
	}
}

func (s *OAuthServer) pruneExpiredRefreshLocked(now time.Time) {
	for {
		back := s.refreshOrder.Back()
		if back == nil {
			return
		}
		oldest, _ := back.Value.(*oauthRefreshRecord)
		if oldest == nil {
			s.refreshOrder.Remove(back)
			continue
		}
		if now.Before(oldest.expiresAt) {
			return
		}
		s.refreshOrder.Remove(back)
		delete(s.refreshTokens, oldest.tokenHash)
	}
}

func (s *OAuthServer) pruneExpiredRevokedLocked(now time.Time) {
	for {
		back := s.revokedOrder.Back()
		if back == nil {
			return
		}
		oldest, _ := back.Value.(*oauthRevokedRecord)
		if oldest == nil {
			s.revokedOrder.Remove(back)
			continue
		}
		if now.Before(oldest.expiresAt) {
			return
		}
		s.revokedOrder.Remove(back)
		delete(s.revoked, oldest.tokenID)
	}
}

// UpstreamAuthConfig configures two-legged upstream MCP authentication for a single server.
// Supported modes: static, bearer, oauth2_client_credentials, caller_passthrough, byok.
type UpstreamAuthConfig struct {
	Mode                 string            `json:"mode" yaml:"mode"`
	Token                string            `json:"token,omitempty" yaml:"token,omitempty"`
	Headers              map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	TokenURL             string            `json:"token_url,omitempty" yaml:"token_url,omitempty"`
	ClientID             string            `json:"client_id,omitempty" yaml:"client_id,omitempty"`
	ClientSecret         string            `json:"client_secret,omitempty" yaml:"client_secret,omitempty"`
	Scopes               []string          `json:"scopes,omitempty" yaml:"scopes,omitempty"`
	Audience             string            `json:"audience,omitempty" yaml:"audience,omitempty"`
	Timeout              time.Duration     `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	AllowPrivateNetworks bool              `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// UpstreamAuthProvider resolves per-request authentication headers for an upstream MCP server,
// including SSRF-hardened cached OAuth2 client_credentials tokens, BYOK header forwarding,
// and caller OAuth token passthrough.
type UpstreamAuthProvider struct {
	serverName string
	mode       string
	cfg        UpstreamAuthConfig
	httpClient *http.Client
	transport  *http.Transport
	nowFn      func() time.Time

	mu          sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// NewUpstreamAuthProvider validates cfg and constructs an UpstreamAuthProvider for serverName.
func NewUpstreamAuthProvider(serverName string, cfg UpstreamAuthConfig) (*UpstreamAuthProvider, error) {
	if err := ValidateServerName(serverName); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = UpstreamAuthStatic
	}

	cloned := cfg
	cloned.Mode = mode
	if len(cfg.Headers) > 0 {
		cloned.Headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
				return nil, fmt.Errorf("%w: upstream auth header contains control characters", ErrInvalidOAuthConfig)
			}
			cloned.Headers[key] = v
		}
	}
	if len(cfg.Scopes) > 0 {
		cloned.Scopes = append([]string(nil), cfg.Scopes...)
	}

	p := &UpstreamAuthProvider{
		serverName: serverName,
		mode:       mode,
		cfg:        cloned,
		nowFn:      time.Now,
	}

	switch mode {
	case UpstreamAuthStatic:
		if strings.ContainsAny(cloned.Token, "\r\n") {
			return nil, fmt.Errorf("%w: token contains control characters", ErrInvalidOAuthConfig)
		}
	case UpstreamAuthBearer:
		if strings.TrimSpace(cloned.Token) == "" {
			return nil, fmt.Errorf("%w: bearer mode requires non-empty token", ErrInvalidOAuthConfig)
		}
		if strings.ContainsAny(cloned.Token, "\r\n") {
			return nil, fmt.Errorf("%w: token contains control characters", ErrInvalidOAuthConfig)
		}
	case UpstreamAuthOAuth2ClientCredentials:
		if strings.TrimSpace(cloned.ClientID) == "" || strings.TrimSpace(cloned.ClientSecret) == "" {
			return nil, fmt.Errorf("%w: oauth2_client_credentials requires client_id and client_secret", ErrInvalidOAuthConfig)
		}
		if _, err := safenet.ValidateHTTPURL(cloned.TokenURL, cloned.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
		}
		timeout := cloned.Timeout
		if timeout <= 0 {
			timeout = DefaultServerTimeout
		}
		tr := safenet.SafeTransport(cloned.AllowPrivateNetworks)
		tr.ResponseHeaderTimeout = timeout
		p.transport = tr
		p.httpClient = safenet.SafeHTTPClient(
			timeout,
			cloned.AllowPrivateNetworks,
			safenet.WithTransport(tr),
			safenet.WithMaxRedirects(DefaultMaxRedirects),
			safenet.WithRejectCrossOriginRedirects(true),
		)
	case UpstreamAuthCallerPassthrough, UpstreamAuthBYOK:
		// Credentials resolved dynamically per request context.
	default:
		return nil, fmt.Errorf("%w: unsupported upstream auth mode %q", ErrInvalidOAuthConfig, cfg.Mode)
	}

	return p, nil
}

// Mode returns the normalized upstream authentication mode.
func (p *UpstreamAuthProvider) Mode() string {
	if p == nil {
		return UpstreamAuthStatic
	}
	return p.mode
}

// Close releases idle HTTP connections held by an OAuth2 token fetcher.
func (p *UpstreamAuthProvider) Close() {
	if p != nil && p.transport != nil {
		p.transport.CloseIdleConnections()
	}
}

// ResolveHeaders returns the HTTP headers to apply to an outbound upstream MCP request for ctx.
func (p *UpstreamAuthProvider) ResolveHeaders(ctx context.Context) (map[string]string, error) {
	if p == nil {
		return nil, nil
	}

	switch p.mode {
	case UpstreamAuthStatic:
		out := make(map[string]string, len(p.cfg.Headers)+1)
		for k, v := range p.cfg.Headers {
			out[k] = v
		}
		if tok := strings.TrimSpace(p.cfg.Token); tok != "" {
			if _, exists := out["Authorization"]; !exists {
				out["Authorization"] = "Bearer " + tok
			}
		}
		return out, nil

	case UpstreamAuthBearer:
		return map[string]string{
			"Authorization": "Bearer " + strings.TrimSpace(p.cfg.Token),
		}, nil

	case UpstreamAuthOAuth2ClientCredentials:
		tok, err := p.fetchOAuth2Token(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]string{
			"Authorization": "Bearer " + tok,
		}, nil

	case UpstreamAuthCallerPassthrough:
		if bearer := CallerBearerTokenFromContext(ctx); bearer != "" {
			if strings.ContainsAny(bearer, "\r\n") {
				return nil, fmt.Errorf("%w: caller token contains control characters", ErrMissingUpstreamAuth)
			}
			return map[string]string{"Authorization": "Bearer " + bearer}, nil
		}
		hdrs := CallerHeadersFromContext(ctx)
		authVal := strings.TrimSpace(hdrs.Get("Authorization"))
		if authVal == "" {
			return nil, fmt.Errorf("%w: caller Authorization header required for server %q", ErrMissingUpstreamAuth, p.serverName)
		}
		if strings.ContainsAny(authVal, "\r\n") {
			return nil, fmt.Errorf("%w: caller Authorization header contains control characters", ErrMissingUpstreamAuth)
		}
		return map[string]string{"Authorization": authVal}, nil

	case UpstreamAuthBYOK:
		hdrs := CallerHeadersFromContext(ctx)
		headerName := HeaderMCPServerAuthPrefix + p.serverName
		raw := strings.TrimSpace(hdrs.Get(headerName))
		if raw == "" {
			return nil, fmt.Errorf("%w: header %s is required for server %q", ErrMissingUpstreamAuth, headerName, p.serverName)
		}
		if strings.ContainsAny(raw, "\r\n") {
			return nil, fmt.Errorf("%w: BYOK header contains control characters", ErrMissingUpstreamAuth)
		}
		authVal := raw
		if !strings.Contains(raw, " ") {
			authVal = "Bearer " + raw
		}
		return map[string]string{"Authorization": authVal}, nil

	default:
		return nil, fmt.Errorf("%w: unsupported upstream auth mode %q", ErrInvalidOAuthConfig, p.mode)
	}
}

func (p *UpstreamAuthProvider) fetchOAuth2Token(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.nowFn().UTC()
	if p.cachedToken != "" && now.Add(oauthTokenRefreshSkew).Before(p.tokenExpiry) {
		return p.cachedToken, nil
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", p.cfg.ClientID)
	form.Set("client_secret", p.cfg.ClientSecret)
	if len(p.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(p.cfg.Scopes, " "))
	}
	if strings.TrimSpace(p.cfg.Audience) != "" {
		form.Set("audience", strings.TrimSpace(p.cfg.Audience))
	}

	// #nosec G704 -- TokenURL validated via safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to build oauth2 token request for %q: %w", p.serverName, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	// TokenURL was validated via safenet.ValidateHTTPURL and httpClient enforces SafeTransport + redirect controls.
	// #nosec G704 -- SSRF-hardened safenet.SafeHTTPClient with URL validation and dial-time IP control
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth2 token request failed for %q: %w", p.serverName, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, maxOAuthTokenResponseBytes)
	if err != nil {
		return "", fmt.Errorf("oauth2 token response too large for %q: %w", p.serverName, err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("oauth2 token endpoint for %q returned HTTP %d", p.serverName, resp.StatusCode)
	}

	var tokResp TokenResponse
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return "", fmt.Errorf("oauth2 token response malformed for %q: %w", p.serverName, err)
	}
	token := strings.TrimSpace(tokResp.AccessToken)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("oauth2 token endpoint for %q returned empty or invalid access_token", p.serverName)
	}

	expiresIn := time.Duration(tokResp.ExpiresIn) * time.Second
	if expiresIn <= 0 {
		expiresIn = 5 * time.Minute
	}
	p.cachedToken = token
	p.tokenExpiry = now.Add(expiresIn)
	return token, nil
}

type callerHeadersContextKey struct{}
type callerBearerContextKey struct{}

// WithCallerHeaders attaches a cloned, canonicalized copy of caller HTTP headers to ctx for
// caller_passthrough and BYOK upstream MCP authentication.
func WithCallerHeaders(ctx context.Context, headers http.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(headers) == 0 {
		return ctx
	}
	canonical := make(http.Header, len(headers))
	for k, vals := range headers {
		for _, v := range vals {
			canonical.Add(k, v)
		}
	}
	return context.WithValue(ctx, callerHeadersContextKey{}, canonical)
}

// CallerHeadersFromContext retrieves caller HTTP headers attached via WithCallerHeaders.
func CallerHeadersFromContext(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	if h, ok := ctx.Value(callerHeadersContextKey{}).(http.Header); ok && h != nil {
		return h
	}
	return nil
}

// WithCallerBearerToken attaches an explicit caller OAuth Bearer token to ctx for caller_passthrough.
func WithCallerBearerToken(ctx context.Context, token string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, callerBearerContextKey{}, strings.TrimSpace(token))
}

// CallerBearerTokenFromContext retrieves a caller Bearer token attached via WithCallerBearerToken.
func CallerBearerTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if tok, ok := ctx.Value(callerBearerContextKey{}).(string); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}

func randomPrefixedToken(prefix string, numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

func normalizeOAuthStringList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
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

func parseScopeList(raw string) []string {
	fields := strings.Fields(raw)
	return normalizeOAuthStringList(fields)
}

func resolveGrantedScopes(requested, clientAllowed, serverSupported []string) []string {
	allowed := serverSupported
	if len(clientAllowed) > 0 {
		allowed = clientAllowed
	}
	if len(requested) == 0 {
		return append([]string(nil), allowed...)
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, sc := range allowed {
		allowedSet[sc] = struct{}{}
	}
	out := make([]string, 0, len(requested))
	for _, sc := range requested {
		if _, ok := allowedSet[sc]; ok || len(allowedSet) == 0 {
			out = append(out, sc)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), allowed...)
	}
	return out
}

func isScopeSubset(requested, granted []string) bool {
	allowed := make(map[string]struct{}, len(granted))
	for _, sc := range granted {
		allowed[sc] = struct{}{}
	}
	for _, sc := range requested {
		if _, ok := allowed[sc]; !ok {
			return false
		}
	}
	return true
}

func clientSupportsGrant(grants []string, target string) bool {
	for _, g := range grants {
		if g == target {
			return true
		}
	}
	return false
}

func validateRedirectURI(raw string) error {
	if strings.ContainsAny(raw, "\r\n\t ") {
		return fmt.Errorf("%w: redirect_uri contains whitespace or control characters", ErrInvalidOAuthConfig)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return fmt.Errorf("%w: invalid redirect_uri %q", ErrInvalidOAuthConfig, raw)
	}
	if u.Fragment != "" {
		return fmt.Errorf("%w: redirect_uri must not contain a fragment", ErrInvalidOAuthConfig)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("%w: https redirect_uri requires host", ErrInvalidOAuthConfig)
		}
	case "http":
		if u.Host == "" || !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("%w: http redirect_uri is only permitted on loopback hosts", ErrInvalidOAuthConfig)
		}
	case "javascript", "data", "vbscript", "file":
		return fmt.Errorf("%w: forbidden redirect_uri scheme %q", ErrInvalidOAuthConfig, scheme)
	default:
		// Native/custom app URI schemes (e.g. cursor://, vscode://) are permitted by OAuth 2.1.
	}
	return nil
}

func isValidPKCEChallenge(challenge string) bool {
	if len(challenge) < 43 || len(challenge) > 128 {
		return false
	}
	for i := 0; i < len(challenge); i++ {
		c := challenge[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func isValidPKCEVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			return false
		}
	}
	return true
}

// ComputePKCES256Challenge computes the RFC 7636 S256 code_challenge for verifier.
func ComputePKCES256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	computed := ComputePKCES256Challenge(verifier)
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

func defaultOAuthSubject(ctx context.Context) string {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return "master"
	case auth.RoleVirtualKey:
		if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
			if strings.TrimSpace(vk.UserID) != "" {
				return strings.TrimSpace(vk.UserID)
			}
			return "vk:" + vk.ID
		}
		return "vk:unknown"
	default:
		return "oauth-user"
	}
}

func parseTokenRequestParams(r *http.Request) (url.Values, error) {
	body, err := readBoundedBody(r.Body, maxOAuthRequestBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read token request body")
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct != "" {
		if mediaType, _, parseErr := mime.ParseMediaType(ct); parseErr == nil && strings.EqualFold(mediaType, "application/json") {
			var raw map[string]any
			if err := json.Unmarshal(body, &raw); err != nil {
				return nil, fmt.Errorf("malformed JSON token request")
			}
			vals := url.Values{}
			for k, v := range raw {
				if str, ok := v.(string); ok {
					vals.Set(k, str)
				}
			}
			return vals, nil
		}
	}

	vals, err := url.ParseQuery(string(bytes.TrimSpace(body)))
	if err != nil {
		return nil, fmt.Errorf("malformed form-encoded token request")
	}
	return vals, nil
}

func extractClientCredentials(r *http.Request, params url.Values) (clientID, clientSecret string, hasBasic bool) {
	if id, sec, ok := r.BasicAuth(); ok {
		return strings.TrimSpace(id), sec, true
	}
	return strings.TrimSpace(params.Get("client_id")), params.Get("client_secret"), false
}

func parseBearerHeader(header string) (string, bool) {
	trimmed := strings.TrimSpace(header)
	if len(trimmed) < 8 || !strings.EqualFold(trimmed[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(trimmed[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func writeTokenResponse(w http.ResponseWriter, resp *TokenResponse) {
	// #nosec G117 -- OAuth 2.1 token endpoint intentionally serializes issued access_token and refresh_token
	encoded, err := json.Marshal(resp)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to encode token response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(encoded, '\n'))
}

func writeOAuthError(w http.ResponseWriter, status int, errCode, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             errCode,
		"error_description": desc,
	})
}
