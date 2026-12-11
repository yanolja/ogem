package auth

import (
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
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// OIDCSessionCookieName is the HttpOnly HMAC-signed browser session cookie name.
	OIDCSessionCookieName = "ogem_session"
	// OIDCStateCookieName is the short-lived HttpOnly HMAC-signed PKCE/state cookie name.
	OIDCStateCookieName = "ogem_oidc_state"

	defaultOIDCSessionTTL        = 8 * time.Hour
	defaultOIDCStateTTL          = 10 * time.Minute
	defaultOIDCDiscoveryCacheTTL = 10 * time.Minute
	defaultOIDCClockSkew         = 5 * time.Second
	defaultOIDCHTTPTimeout       = 10 * time.Second
	defaultOIDCProviderName      = "SSO"

	maxOIDCResponseBytes int64 = 1 << 20 // 1 MiB
	maxOIDCCookieBytes         = 8 << 10 // 8 KiB
	oidcRandomBytes            = 32

	// Safe fixed error codes for browser login callback redirects (?auth_error=<code>).
	OIDCErrDiscovery        = "discovery_failed"
	OIDCErrInvalidState     = "invalid_state"
	OIDCErrStateExpired     = "state_expired"
	OIDCErrTokenExchange    = "token_exchange_failed"
	OIDCErrInvalidIDToken   = "invalid_id_token"
	OIDCErrOrgNotAllowed    = "org_not_allowed"
	OIDCErrDomainNotAllowed = "domain_not_allowed"
)

// defaultOIDCScopes are the scopes every OpenID provider knows. Providers that
// send organizations in a custom scope (org_roles) need OGEM_OIDC_SCOPES.
var defaultOIDCScopes = []string{"openid", "email", "profile"}

// OIDCError wraps an internal OIDC failure with a fixed, safe error code suitable
// for redirecting browser clients without ever reflecting untrusted error text.
type OIDCError struct {
	Code string
	Err  error
}

func (e *OIDCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	}
	return e.Code
}

func (e *OIDCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// OIDCErrorCode extracts the safe fixed error code from err, or fallback if err is not an *OIDCError.
func OIDCErrorCode(err error, fallback string) string {
	var oidcErr *OIDCError
	if errors.As(err, &oidcErr) && oidcErr != nil && oidcErr.Code != "" {
		return oidcErr.Code
	}
	return fallback
}

// OIDCConfig configures the pure-stdlib OIDC Authorization Code + PKCE S256 authenticator.
type OIDCConfig struct {
	Issuer            string
	ClientID          string
	ClientSecret      string
	RedirectURL       string
	Scopes            []string
	AllowedOrgs       []string
	AllowedDomains    []string
	GroupRoleMapping  map[string]string
	AdminEmails       []string
	SessionSecret     string
	SessionTTL        time.Duration
	ProviderName      string
	DiscoveryURL      string
	HTTPClient        *http.Client
	ClockSkew         time.Duration
	DiscoveryCacheTTL time.Duration
	Now               func() time.Time
}

// OIDCUser holds the verified user claims returned by CompleteCallback.
type OIDCUser struct {
	Subject  string   `json:"sub"`
	Email    string   `json:"email,omitempty"`
	Name     string   `json:"name,omitempty"`
	OrgID    string   `json:"org_id,omitempty"`
	OrgRoles []string `json:"org_roles,omitempty"`
	Groups   []string `json:"groups,omitempty"`
	Role     string   `json:"role,omitempty"`
}

// OIDCSessionStore provides optional server-side session validation and revocation
// for OIDC browser session cookies.
type OIDCSessionStore interface {
	ValidateOIDCSession(sessionID, ipAddress, userAgent string) error
	RevokeOIDCSession(sessionID string) error
}

// OIDCSession is the HMAC-SHA256–signed JSON payload persisted inside the ogem_session cookie.
type OIDCSession struct {
	SID    string   `json:"sid,omitempty"`
	Sub    string   `json:"sub"`
	Email  string   `json:"email,omitempty"`
	Name   string   `json:"name,omitempty"`
	OrgID  string   `json:"org_id,omitempty"`
	Groups []string `json:"groups,omitempty"`
	Role   string   `json:"role,omitempty"`
	Exp    int64    `json:"exp"`
	Iat    int64    `json:"iat"`
}

type oidcDiscoveryDocument struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint,omitempty"`
}

type oidcStatePayload struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	ExpiresAt    int64  `json:"exp"`
}

type oidcTokenResponse struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token,omitempty"`
	TokenType   string `json:"token_type,omitempty"`
}

type oidcIDTokenPayload struct {
	Iss               string          `json:"iss"`
	Sub               string          `json:"sub"`
	Aud               json.RawMessage `json:"aud"`
	Azp               string          `json:"azp"`
	Nonce             string          `json:"nonce"`
	Exp               *float64        `json:"exp"`
	Iat               *float64        `json:"iat"`
	Nbf               *float64        `json:"nbf"`
	Email             string          `json:"email"`
	EmailVerified     *bool           `json:"email_verified"`
	Name              string          `json:"name"`
	PreferredUsername string          `json:"preferred_username"`
	GivenName         string          `json:"given_name"`
	FamilyName        string          `json:"family_name"`
	OrgID             string          `json:"org_id"`
	OrganizationID    string          `json:"organization_id"`
	OrgRoles          json.RawMessage `json:"org_roles"`
	Groups            json.RawMessage `json:"groups"`
	Roles             json.RawMessage `json:"roles"`
}

// OIDCAuthenticator implements OIDC Authorization Code + PKCE S256 login, RS256 JWKS
// ID-token validation, org/domain allowlisting, and signed HttpOnly session cookies
// using only Go standard library packages.
type OIDCAuthenticator struct {
	issuer            string
	clientID          string
	clientSecret      string
	redirectURL       string
	redirectOrigin    string
	secureCookies     bool
	scopes            []string
	allowedOrgs       map[string]struct{}
	allowedDomains    map[string]struct{}
	groupRoleMapping  map[string]RBACRole
	adminEmails       []string
	rbacPolicy        *RBACPolicy
	stateHMACKey      []byte
	sessionHMACKey    []byte
	sessionTTL        time.Duration
	providerName      string
	discoveryURL      string
	httpClient        *http.Client
	clockSkew         time.Duration
	discoveryCacheTTL time.Duration
	now               func() time.Time
	jwks              *rs256JWKSCache

	discMu          sync.RWMutex
	discRefreshMu   sync.Mutex
	cachedDiscovery *oidcDiscoveryDocument
	discFetchedAt   time.Time

	sessionStoreMu sync.RWMutex
	sessionStore   OIDCSessionStore
}

// NewOIDCAuthenticator validates cfg and creates a ready-to-use OIDCAuthenticator.
func NewOIDCAuthenticator(cfg OIDCConfig) (*OIDCAuthenticator, error) {
	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		return nil, errors.New("oidc authenticator requires issuer")
	}
	if err := validateHTTPURL(issuer); err != nil {
		return nil, fmt.Errorf("invalid oidc issuer %q: %w", issuer, err)
	}

	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		return nil, errors.New("oidc authenticator requires client_id")
	}

	redirectURL := strings.TrimSpace(cfg.RedirectURL)
	if redirectURL == "" {
		return nil, errors.New("oidc authenticator requires redirect_url")
	}
	parsedRedirect, err := url.Parse(redirectURL)
	if err != nil || (parsedRedirect.Scheme != "http" && parsedRedirect.Scheme != "https") || parsedRedirect.Host == "" {
		return nil, fmt.Errorf("invalid oidc redirect_url %q", redirectURL)
	}

	sessionSecret := strings.TrimSpace(cfg.SessionSecret)
	if sessionSecret == "" {
		return nil, errors.New("oidc authenticator requires session_secret")
	}

	discoveryURL := strings.TrimSpace(cfg.DiscoveryURL)
	if discoveryURL == "" {
		discoveryURL = strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	}
	if err := validateHTTPURL(discoveryURL); err != nil {
		return nil, fmt.Errorf("invalid oidc discovery_url %q: %w", discoveryURL, err)
	}

	scopes := cleanNonEmptyStrings(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = append([]string(nil), defaultOIDCScopes...)
	}

	var allowedOrgs map[string]struct{}
	if cleanedOrgs := cleanNonEmptyStrings(cfg.AllowedOrgs); len(cleanedOrgs) > 0 {
		allowedOrgs = make(map[string]struct{}, len(cleanedOrgs))
		for _, org := range cleanedOrgs {
			allowedOrgs[org] = struct{}{}
		}
	}

	var allowedDomains map[string]struct{}
	if cleanedDomains := cleanNonEmptyStrings(cfg.AllowedDomains); len(cleanedDomains) > 0 {
		allowedDomains = make(map[string]struct{}, len(cleanedDomains))
		for _, dom := range cleanedDomains {
			normalized := strings.ToLower(strings.TrimPrefix(dom, "@"))
			if normalized != "" {
				allowedDomains[normalized] = struct{}{}
			}
		}
	}

	sessionTTL := cfg.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = defaultOIDCSessionTTL
	}
	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" {
		providerName = defaultOIDCProviderName
	}
	clockSkew := cfg.ClockSkew
	if clockSkew <= 0 {
		clockSkew = defaultOIDCClockSkew
	}
	discoveryCacheTTL := cfg.DiscoveryCacheTTL
	if discoveryCacheTTL <= 0 {
		discoveryCacheTTL = defaultOIDCDiscoveryCacheTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient(defaultOIDCHTTPTimeout)
	}

	stateKey := deriveDomainKey("ogem:oidc:state:v1", sessionSecret)
	sessionKey := deriveDomainKey("ogem:oidc:session:v1", sessionSecret)
	redirectOrigin := strings.ToLower(parsedRedirect.Scheme) + "://" + strings.ToLower(parsedRedirect.Host)

	var groupRoleMapping map[string]RBACRole
	if len(cfg.GroupRoleMapping) > 0 {
		groupRoleMapping = make(map[string]RBACRole, len(cfg.GroupRoleMapping))
		for group, rawRole := range cfg.GroupRoleMapping {
			g := strings.TrimSpace(group)
			if g == "" {
				continue
			}
			if role, ok := ParseRBACRole(rawRole); ok {
				groupRoleMapping[g] = role
			}
		}
	}
	adminEmails := cleanNonEmptyStrings(cfg.AdminEmails)

	return &OIDCAuthenticator{
		issuer:            issuer,
		clientID:          clientID,
		clientSecret:      strings.TrimSpace(cfg.ClientSecret),
		redirectURL:       redirectURL,
		redirectOrigin:    redirectOrigin,
		secureCookies:     strings.EqualFold(parsedRedirect.Scheme, "https"),
		scopes:            scopes,
		allowedOrgs:       allowedOrgs,
		allowedDomains:    allowedDomains,
		groupRoleMapping:  groupRoleMapping,
		adminEmails:       adminEmails,
		rbacPolicy:        NewDefaultRBACPolicy(),
		stateHMACKey:      stateKey,
		sessionHMACKey:    sessionKey,
		sessionTTL:        sessionTTL,
		providerName:      providerName,
		discoveryURL:      discoveryURL,
		httpClient:        httpClient,
		clockSkew:         clockSkew,
		discoveryCacheTTL: discoveryCacheTTL,
		now:               nowFn,
		jwks:              newRS256JWKSCache(httpClient, defaultJWKSCacheTTL, defaultJWKSRefreshCooldown, nowFn),
	}, nil
}

// ProviderName returns the configured human-readable SSO provider display name.
func (a *OIDCAuthenticator) ProviderName() string {
	if a == nil || a.providerName == "" {
		return defaultOIDCProviderName
	}
	return a.providerName
}

// SetSessionStore configures an optional server-side session store for validating
// and revoking OIDC session cookies. Passing nil reverts to stateless HMAC cookie validation.
func (a *OIDCAuthenticator) SetSessionStore(store OIDCSessionStore) {
	if a == nil {
		return
	}
	a.sessionStoreMu.Lock()
	a.sessionStore = store
	a.sessionStoreMu.Unlock()
}

func (a *OIDCAuthenticator) getSessionStore() OIDCSessionStore {
	if a == nil {
		return nil
	}
	a.sessionStoreMu.RLock()
	s := a.sessionStore
	a.sessionStoreMu.RUnlock()
	return s
}

// IsSecureRequest reports whether cookies should carry the Secure attribute for r.
func (a *OIDCAuthenticator) IsSecureRequest(r *http.Request) bool {
	if a != nil && a.secureCookies {
		return true
	}
	return isRequestHTTPS(r)
}

// StartLogin generates random state, nonce, and PKCE S256 verifier/challenge, signs
// a short-lived (10m) state cookie, and returns the IdP authorization URL and state cookie.
func (a *OIDCAuthenticator) StartLogin(ctx context.Context) (string, *http.Cookie, error) {
	return a.StartLoginForRequest(ctx, nil)
}

// StartLoginForRequest behaves like StartLogin and adapts cookie Secure flag to r when HTTPS.
func (a *OIDCAuthenticator) StartLoginForRequest(ctx context.Context, r *http.Request) (string, *http.Cookie, error) {
	if a == nil {
		return "", nil, &OIDCError{Code: OIDCErrDiscovery, Err: errors.New("oidc authenticator is not configured")}
	}
	doc, err := a.getDiscovery(ctx)
	if err != nil {
		return "", nil, &OIDCError{Code: OIDCErrDiscovery, Err: err}
	}

	state, err := randomBase64URL(oidcRandomBytes)
	if err != nil {
		return "", nil, fmt.Errorf("failed to generate oidc state: %w", err)
	}
	nonce, err := randomBase64URL(oidcRandomBytes)
	if err != nil {
		return "", nil, fmt.Errorf("failed to generate oidc nonce: %w", err)
	}
	codeVerifier, err := randomBase64URL(oidcRandomBytes)
	if err != nil {
		return "", nil, fmt.Errorf("failed to generate pkce verifier: %w", err)
	}

	challengeSum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])

	now := a.now().UTC()
	exp := now.Add(defaultOIDCStateTTL)
	signedState, err := signPayload(a.stateHMACKey, oidcStatePayload{
		State:        state,
		Nonce:        nonce,
		CodeVerifier: codeVerifier,
		ExpiresAt:    exp.Unix(),
	})
	if err != nil {
		return "", nil, fmt.Errorf("failed to sign oidc state cookie: %w", err)
	}

	authURL, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", nil, &OIDCError{Code: OIDCErrDiscovery, Err: fmt.Errorf("invalid authorization_endpoint: %w", err)}
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", a.clientID)
	q.Set("redirect_uri", a.redirectURL)
	q.Set("scope", strings.Join(a.scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	authURL.RawQuery = q.Encode()

	// #nosec G124 -- HttpOnly=true, SameSite=Lax; Secure is dynamically true for HTTPS RedirectURL, TLS, or X-Forwarded-Proto: https
	cookie := &http.Cookie{
		Name:     OIDCStateCookieName,
		Value:    signedState,
		Path:     "/auth",
		HttpOnly: true,
		Secure:   a.IsSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(defaultOIDCStateTTL.Seconds()),
		Expires:  exp,
	}
	return authURL.String(), cookie, nil
}

// CompleteCallback verifies the state cookie, exchanges code + PKCE code_verifier at
// the OIDC token endpoint, cryptographically verifies the RS256 ID token against JWKS,
// validates all standard OIDC claims, and enforces AllowedOrgs and AllowedDomains.
func (a *OIDCAuthenticator) CompleteCallback(ctx context.Context, code, state, stateCookieValue string) (*OIDCUser, error) {
	if a == nil {
		return nil, &OIDCError{Code: OIDCErrDiscovery, Err: errors.New("oidc authenticator is not configured")}
	}
	code = strings.TrimSpace(code)
	state = strings.TrimSpace(state)
	stateCookieValue = strings.TrimSpace(stateCookieValue)
	if code == "" || state == "" || stateCookieValue == "" {
		return nil, &OIDCError{Code: OIDCErrInvalidState, Err: errors.New("missing callback code, state, or state cookie")}
	}

	var st oidcStatePayload
	if err := verifySignedPayload(a.stateHMACKey, stateCookieValue, &st); err != nil {
		return nil, &OIDCError{Code: OIDCErrInvalidState, Err: fmt.Errorf("invalid state cookie: %w", err)}
	}

	now := a.now().UTC()
	if st.ExpiresAt <= 0 || now.After(time.Unix(st.ExpiresAt, 0).UTC().Add(a.clockSkew)) {
		return nil, &OIDCError{Code: OIDCErrStateExpired, Err: errors.New("login state expired")}
	}
	if st.State == "" || subtle.ConstantTimeCompare([]byte(state), []byte(st.State)) != 1 {
		return nil, &OIDCError{Code: OIDCErrInvalidState, Err: errors.New("state parameter mismatch")}
	}
	if st.Nonce == "" || st.CodeVerifier == "" {
		return nil, &OIDCError{Code: OIDCErrInvalidState, Err: errors.New("incomplete login state payload")}
	}

	doc, err := a.getDiscovery(ctx)
	if err != nil {
		return nil, &OIDCError{Code: OIDCErrDiscovery, Err: err}
	}

	tokenResp, err := a.exchangeCode(ctx, doc.TokenEndpoint, code, st.CodeVerifier)
	if err != nil {
		return nil, &OIDCError{Code: OIDCErrTokenExchange, Err: err}
	}

	payloadBytes, err := a.jwks.verifyRS256Payload(ctx, doc.JWKSURI, tokenResp.IDToken)
	if err != nil {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: err}
	}

	var claims oidcIDTokenPayload
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: fmt.Errorf("invalid id_token payload json: %w", err)}
	}

	return a.validateIDTokenClaims(&claims, st.Nonce)
}

func (a *OIDCAuthenticator) validateIDTokenClaims(claims *oidcIDTokenPayload, expectedNonce string) (*OIDCUser, error) {
	if claims.Iss != a.issuer {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: fmt.Errorf("invalid issuer %q", claims.Iss)}
	}
	if !oidcAudienceMatches(claims.Aud, claims.Azp, a.clientID) {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("invalid audience")}
	}
	if claims.Nonce == "" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("nonce mismatch")}
	}

	sub := strings.TrimSpace(claims.Sub)
	if sub == "" {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("missing sub claim")}
	}

	expTime, err := parseFiniteUnixTime(claims.Exp)
	if err != nil {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: fmt.Errorf("invalid exp claim: %w", err)}
	}
	now := a.now().UTC()
	if !expTime.Add(a.clockSkew).After(now) {
		return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("id_token expired")}
	}
	if claims.Nbf != nil {
		nbfTime, err := parseFiniteUnixTime(claims.Nbf)
		if err != nil {
			return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: fmt.Errorf("invalid nbf claim: %w", err)}
		}
		if nbfTime.After(now.Add(a.clockSkew)) {
			return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("id_token not yet valid")}
		}
	}
	if claims.Iat != nil {
		iatTime, err := parseFiniteUnixTime(claims.Iat)
		if err != nil {
			return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: fmt.Errorf("invalid iat claim: %w", err)}
		}
		if iatTime.After(now.Add(a.clockSkew + 5*time.Minute)) {
			return nil, &OIDCError{Code: OIDCErrInvalidIDToken, Err: errors.New("id_token issued in the future")}
		}
	}

	orgIDs := extractOIDCOrgIDs(claims.OrgRoles, claims.OrgID, claims.OrganizationID)
	matchedOrg := ""
	if len(a.allowedOrgs) > 0 {
		for _, oid := range orgIDs {
			if _, ok := a.allowedOrgs[oid]; ok {
				matchedOrg = oid
				break
			}
		}
		if matchedOrg == "" {
			return nil, &OIDCError{Code: OIDCErrOrgNotAllowed, Err: errors.New("user organization is not in allowed_orgs")}
		}
	} else if len(orgIDs) > 0 {
		matchedOrg = orgIDs[0]
	}

	email := strings.TrimSpace(claims.Email)
	if len(a.allowedDomains) > 0 {
		if claims.EmailVerified == nil || !*claims.EmailVerified {
			return nil, &OIDCError{Code: OIDCErrDomainNotAllowed, Err: errors.New("verified email is required by allowed_domains")}
		}
		domain, ok := extractEmailDomain(email)
		if !ok {
			return nil, &OIDCError{Code: OIDCErrDomainNotAllowed, Err: errors.New("missing or invalid email claim")}
		}
		if _, allowed := a.allowedDomains[domain]; !allowed {
			return nil, &OIDCError{Code: OIDCErrDomainNotAllowed, Err: errors.New("email domain is not in allowed_domains")}
		}
	}

	displayName := strings.TrimSpace(claims.Name)
	if displayName == "" {
		full := strings.TrimSpace(strings.TrimSpace(claims.GivenName) + " " + strings.TrimSpace(claims.FamilyName))
		if full != "" {
			displayName = full
		} else if pref := strings.TrimSpace(claims.PreferredUsername); pref != "" {
			displayName = pref
		} else {
			displayName = email
		}
	}

	groups := extractOIDCStringClaims(claims.Groups)
	roleClaims := extractOIDCRoleClaims(claims.Roles, claims.OrgRoles, a.allowedOrgs)
	effectiveRole := a.rbacPolicy.MapOIDCGroupsToRole(groups, roleClaims, email, a.groupRoleMapping, a.adminEmails)

	return &OIDCUser{
		Subject:  sub,
		Email:    email,
		Name:     displayName,
		OrgID:    matchedOrg,
		OrgRoles: orgIDs,
		Groups:   groups,
		Role:     string(effectiveRole),
	}, nil
}

// MintSessionCookie creates an HMAC-SHA256–signed HttpOnly session cookie for user.
func (a *OIDCAuthenticator) MintSessionCookie(user *OIDCUser) (*http.Cookie, error) {
	return a.MintSessionCookieForRequest(user, nil)
}

// MintSessionCookieForRequest creates an HMAC-SHA256–signed HttpOnly session cookie for user,
// setting Secure=true when RedirectURL is HTTPS or r arrived over TLS/X-Forwarded-Proto: https.
func (a *OIDCAuthenticator) MintSessionCookieForRequest(user *OIDCUser, r *http.Request) (*http.Cookie, error) {
	return a.MintSessionCookieWithID(user, "", a.IsSecureRequest(r))
}

// MintSessionCookieWithID creates an HMAC-SHA256–signed HttpOnly session cookie for user
// embedding an optional server-side session ID (sid) and explicit Secure cookie attribute.
func (a *OIDCAuthenticator) MintSessionCookieWithID(user *OIDCUser, sid string, secure bool) (*http.Cookie, error) {
	if a == nil {
		return nil, errors.New("oidc authenticator is not configured")
	}
	if user == nil || strings.TrimSpace(user.Subject) == "" {
		return nil, errors.New("oidc user subject is required")
	}

	now := a.now().UTC()
	exp := now.Add(a.sessionTTL)
	groups := cleanNonEmptyStrings(user.Groups)
	role := strings.TrimSpace(user.Role)
	if parsed, ok := ParseRBACRole(role); ok {
		role = string(parsed)
	} else {
		policy := a.rbacPolicy
		if policy == nil {
			policy = NewDefaultRBACPolicy()
		}
		role = string(policy.MapOIDCGroupsToRole(groups, user.OrgRoles, user.Email, a.groupRoleMapping, a.adminEmails))
	}
	session := OIDCSession{
		SID:    strings.TrimSpace(sid),
		Sub:    strings.TrimSpace(user.Subject),
		Email:  strings.TrimSpace(user.Email),
		Name:   strings.TrimSpace(user.Name),
		OrgID:  strings.TrimSpace(user.OrgID),
		Groups: groups,
		Role:   role,
		Exp:    exp.Unix(),
		Iat:    now.Unix(),
	}

	token, err := signPayload(a.sessionHMACKey, session)
	if err != nil {
		return nil, fmt.Errorf("failed to sign session cookie: %w", err)
	}

	// #nosec G124 -- HttpOnly=true, SameSite=Lax; Secure is dynamically true for HTTPS RedirectURL, TLS, or X-Forwarded-Proto: https
	return &http.Cookie{
		Name:     OIDCSessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(a.sessionTTL.Seconds()),
		Expires:  exp,
	}, nil
}

// VerifySessionCookie verifies the HMAC-SHA256 signature, expiry, and configured org/domain
// allowlists of an ogem_session cookie value.
func (a *OIDCAuthenticator) VerifySessionCookie(cookieValue string) (*OIDCSession, error) {
	if a == nil {
		return nil, errors.New("oidc authenticator is not configured")
	}
	var session OIDCSession
	if err := verifySignedPayload(a.sessionHMACKey, cookieValue, &session); err != nil {
		return nil, err
	}
	session.SID = strings.TrimSpace(session.SID)
	session.Sub = strings.TrimSpace(session.Sub)
	session.Email = strings.TrimSpace(session.Email)
	session.Name = strings.TrimSpace(session.Name)
	session.OrgID = strings.TrimSpace(session.OrgID)
	session.Groups = cleanNonEmptyStrings(session.Groups)
	if parsedRole, ok := ParseRBACRole(session.Role); ok {
		session.Role = string(parsedRole)
	} else {
		policy := a.rbacPolicy
		if policy == nil {
			policy = NewDefaultRBACPolicy()
		}
		session.Role = string(policy.MapOIDCGroupsToRole(session.Groups, nil, session.Email, a.groupRoleMapping, a.adminEmails))
	}

	if session.Sub == "" || session.Exp <= 0 || session.Iat <= 0 {
		return nil, errors.New("incomplete session payload")
	}

	now := a.now().UTC()
	if now.Unix() >= session.Exp {
		return nil, errors.New("session expired")
	}
	if session.Iat > now.Unix()+60 {
		return nil, errors.New("session issued in the future")
	}

	if len(a.allowedOrgs) > 0 {
		if _, ok := a.allowedOrgs[session.OrgID]; !ok {
			return nil, errors.New("session organization is no longer allowed")
		}
	}
	if len(a.allowedDomains) > 0 {
		domain, ok := extractEmailDomain(session.Email)
		if !ok {
			return nil, errors.New("session email missing or invalid")
		}
		if _, allowed := a.allowedDomains[domain]; !allowed {
			return nil, errors.New("session email domain is no longer allowed")
		}
	}

	return &session, nil
}

// ClearSessionCookie builds an expired deletion cookie for ogem_session.
func (a *OIDCAuthenticator) ClearSessionCookie(r *http.Request) *http.Cookie {
	secure := isRequestHTTPS(r)
	if a != nil && a.secureCookies {
		secure = true
	}
	// #nosec G124 -- HttpOnly=true, SameSite=Lax; Secure is dynamically true for HTTPS RedirectURL, TLS, or X-Forwarded-Proto: https
	return &http.Cookie{
		Name:     OIDCSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	}
}

// ClearStateCookie builds an expired deletion cookie for ogem_oidc_state.
func (a *OIDCAuthenticator) ClearStateCookie(r *http.Request) *http.Cookie {
	secure := isRequestHTTPS(r)
	if a != nil && a.secureCookies {
		secure = true
	}
	// #nosec G124 -- HttpOnly=true, SameSite=Lax; Secure is dynamically true for HTTPS RedirectURL, TLS, or X-Forwarded-Proto: https
	return &http.Cookie{
		Name:     OIDCStateCookieName,
		Value:    "",
		Path:     "/auth",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	}
}

// ClearOIDCSessionCookie builds a deletion cookie for ogem_session without requiring an active authenticator.
func ClearOIDCSessionCookie(r *http.Request) *http.Cookie {
	var nilAuth *OIDCAuthenticator
	return nilAuth.ClearSessionCookie(r)
}

// ClearOIDCStateCookie builds a deletion cookie for ogem_oidc_state without requiring an active authenticator.
func ClearOIDCStateCookie(r *http.Request) *http.Cookie {
	var nilAuth *OIDCAuthenticator
	return nilAuth.ClearStateCookie(r)
}

// VerifySameOrigin validates that a state-changing browser request originated from the
// same origin as the gateway or its configured OIDC RedirectURL.
func (a *OIDCAuthenticator) VerifySameOrigin(r *http.Request) bool {
	allowedOrigin := ""
	if a != nil {
		allowedOrigin = a.redirectOrigin
	}
	return VerifySameOriginRequest(r, allowedOrigin)
}

// VerifySameOriginRequest enforces CSRF protection for cookie-authenticated non-safe
// HTTP requests by requiring either a matching Origin header (matching r's host origin or
// allowedOrigin) without cross-site Sec-Fetch-Site, or Sec-Fetch-Site: same-origin.
func VerifySameOriginRequest(r *http.Request, allowedOrigin string) bool {
	if r == nil {
		return false
	}

	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if secFetchSite != "" && !strings.EqualFold(secFetchSite, "same-origin") {
		return false
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		normalizedOrigin, ok := normalizeHTTPOrigin(origin)
		if !ok {
			return false
		}
		if allowedOrigin != "" && strings.EqualFold(normalizedOrigin, allowedOrigin) {
			return true
		}
		reqHost := strings.TrimSpace(r.Host)
		if reqHost == "" && r.URL != nil {
			reqHost = strings.TrimSpace(r.URL.Host)
		}
		if reqHost != "" {
			scheme := "http"
			if isRequestHTTPS(r) {
				scheme = "https"
			}
			reqOrigin := scheme + "://" + strings.ToLower(reqHost)
			if normalizedOrigin == reqOrigin {
				return true
			}
		}
		return false
	}

	return strings.EqualFold(secFetchSite, "same-origin")
}

// AuthenticateCookieRequest authenticates a browser request carrying the ogem_session
// cookie. For non-safe HTTP methods (POST, PUT, PATCH, DELETE, etc.) it strictly
// enforces same-origin CSRF verification. Returns a non-master RoleVirtualKey identity
// with ID "oidc:<org_or_default>:<sha256_12_of_sub>".
func (a *OIDCAuthenticator) AuthenticateCookieRequest(r *http.Request) (Identity, Decision) {
	if a == nil || r == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}

	cookie, err := r.Cookie(OIDCSessionCookieName)
	if err != nil || cookie == nil || strings.TrimSpace(cookie.Value) == "" {
		return AnonymousIdentity(), DecisionUnauthorized
	}

	session, err := a.VerifySessionCookie(cookie.Value)
	if err != nil || session == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}

	if store := a.getSessionStore(); store != nil {
		if strings.TrimSpace(session.SID) == "" {
			return AnonymousIdentity(), DecisionUnauthorized
		}
		if err := store.ValidateOIDCSession(session.SID, extractClientIPForOIDC(r), r.UserAgent()); err != nil {
			return AnonymousIdentity(), DecisionUnauthorized
		}
	}

	if !isSafeHTTPMethod(r.Method) && !a.VerifySameOrigin(r) {
		return AnonymousIdentity(), DecisionForbidden
	}

	orgSeg := sanitizeOIDCKeySegment(session.OrgID)
	if orgSeg == "" {
		orgSeg = "default"
	}
	subSum := sha256.Sum256([]byte(session.Sub))
	subHash := hex.EncodeToString(subSum[:])[:12]

	name := session.Name
	if name == "" {
		name = session.Email
	}
	if name == "" {
		name = session.Sub
	}

	metadata := map[string]string{
		"auth_method": "oidc",
		"oidc_sub":    session.Sub,
		"session_iat": strconv.FormatInt(session.Iat, 10),
	}
	if session.SID != "" {
		metadata["session_id"] = session.SID
	}
	if session.Email != "" {
		metadata["user_email"] = session.Email
	}
	if session.Name != "" {
		metadata["user_name"] = session.Name
	}
	if session.OrgID != "" {
		metadata["org_id"] = session.OrgID
	}
	if session.Role != "" {
		metadata["rbac_role"] = session.Role
	} else {
		metadata["rbac_role"] = string(RBACViewer)
	}
	if len(session.Groups) > 0 {
		metadata["user_groups"] = strings.Join(session.Groups, ",")
	}

	return VirtualKeyIdentity(&VirtualKey{
		ID:       fmt.Sprintf("oidc:%s:%s", orgSeg, subHash),
		Name:     name,
		OrgID:    session.OrgID,
		IsActive: true,
		Metadata: metadata,
	}), DecisionAllow
}

func (a *OIDCAuthenticator) getDiscovery(ctx context.Context) (*oidcDiscoveryDocument, error) {
	now := a.now()
	a.discMu.RLock()
	if a.cachedDiscovery != nil && !a.discFetchedAt.IsZero() && now.Sub(a.discFetchedAt) < a.discoveryCacheTTL {
		doc := *a.cachedDiscovery
		a.discMu.RUnlock()
		return &doc, nil
	}
	a.discMu.RUnlock()

	a.discRefreshMu.Lock()
	defer a.discRefreshMu.Unlock()

	now = a.now()
	a.discMu.RLock()
	if a.cachedDiscovery != nil && !a.discFetchedAt.IsZero() && now.Sub(a.discFetchedAt) < a.discoveryCacheTTL {
		doc := *a.cachedDiscovery
		a.discMu.RUnlock()
		return &doc, nil
	}
	a.discMu.RUnlock()

	doc, err := a.fetchDiscovery(ctx)
	if err != nil {
		return nil, err
	}

	a.discMu.Lock()
	a.cachedDiscovery = doc
	a.discFetchedAt = a.now()
	cp := *doc
	a.discMu.Unlock()
	return &cp, nil
}

func (a *OIDCAuthenticator) fetchDiscovery(ctx context.Context) (*oidcDiscoveryDocument, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.discoveryURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build discovery request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- discoveryURL is an operator-configured OIDC discovery URL validated in NewOIDCAuthenticator
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch oidc discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("oidc discovery returned HTTP %d", resp.StatusCode)
	}

	body, err := readBoundedHTTPBody(resp, maxOIDCResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read oidc discovery: %w", err)
	}

	var doc oidcDiscoveryDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("failed to decode oidc discovery json: %w", err)
	}
	if doc.Issuer != "" && doc.Issuer != a.issuer {
		return nil, fmt.Errorf("oidc discovery issuer %q does not match configured issuer %q", doc.Issuer, a.issuer)
	}
	if err := validateHTTPURL(doc.AuthorizationEndpoint); err != nil {
		return nil, fmt.Errorf("invalid discovery authorization_endpoint: %w", err)
	}
	if err := validateHTTPURL(doc.TokenEndpoint); err != nil {
		return nil, fmt.Errorf("invalid discovery token_endpoint: %w", err)
	}
	if err := validateHTTPURL(doc.JWKSURI); err != nil {
		return nil, fmt.Errorf("invalid discovery jwks_uri: %w", err)
	}
	return &doc, nil
}

func (a *OIDCAuthenticator) exchangeCode(ctx context.Context, tokenEndpoint, code, codeVerifier string) (*oidcTokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", a.redirectURL)
	form.Set("client_id", a.clientID)
	form.Set("code_verifier", codeVerifier)
	if a.clientSecret != "" {
		form.Set("client_secret", a.clientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- tokenEndpoint is validated from operator-configured OIDC discovery document
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token endpoint request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}

	body, err := readBoundedHTTPBody(resp, maxOIDCResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}

	var tokenResp oidcTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to decode token response json: %w", err)
	}
	if strings.TrimSpace(tokenResp.IDToken) == "" {
		return nil, errors.New("token response missing id_token")
	}
	return &tokenResp, nil
}

func readBoundedHTTPBody(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}

func deriveDomainKey(domain, secret string) []byte {
	sum := sha256.Sum256([]byte(domain + "\x00" + secret))
	out := make([]byte, len(sum))
	copy(out, sum[:])
	return out
}

func randomBase64URL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func signPayload(key []byte, payload any) (string, error) {
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func verifySignedPayload(key []byte, token string, out any) error {
	if len(token) == 0 || len(token) > maxOIDCCookieBytes || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("invalid signed cookie format")
	}
	payloadB64, sigB64, ok := strings.Cut(token, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return errors.New("invalid signed cookie structure")
	}

	providedSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(providedSig) != sha256.Size {
		return errors.New("invalid signed cookie signature")
	}

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(payloadB64))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(providedSig, expectedSig) {
		return errors.New("cookie signature verification failed")
	}

	payloadJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return errors.New("invalid cookie payload encoding")
	}
	if err := json.Unmarshal(payloadJSON, out); err != nil {
		return fmt.Errorf("invalid cookie payload json: %w", err)
	}
	return nil
}

func oidcAudienceMatches(raw json.RawMessage, azp, expected string) bool {
	if len(raw) == 0 || expected == "" {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == expected
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		found := false
		for _, aud := range list {
			if aud == expected {
				found = true
				break
			}
		}
		if !found {
			return false
		}
		if len(list) > 1 && strings.TrimSpace(azp) != "" {
			return azp == expected
		}
		return true
	}
	return false
}

func extractOIDCOrgIDs(rawOrgRoles json.RawMessage, topOrgID, topOrganizationID string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 4)
	add := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	if len(rawOrgRoles) > 0 {
		// Shape 1: [{"id":"org_1","role":"admin"}] (or org_id / organization_id)
		var objList []struct {
			ID             string `json:"id"`
			OrgID          string `json:"org_id"`
			OrganizationID string `json:"organization_id"`
		}
		if err := json.Unmarshal(rawOrgRoles, &objList); err == nil {
			for _, item := range objList {
				switch {
				case strings.TrimSpace(item.ID) != "":
					add(item.ID)
				case strings.TrimSpace(item.OrgID) != "":
					add(item.OrgID)
				case strings.TrimSpace(item.OrganizationID) != "":
					add(item.OrganizationID)
				}
			}
		} else {
			// Shape 2: ["org_1", "org_2"]
			var strList []string
			if err := json.Unmarshal(rawOrgRoles, &strList); err == nil {
				for _, item := range strList {
					add(item)
				}
			} else {
				// Shape 3: {"org_1": "admin"}
				var objMap map[string]any
				if err := json.Unmarshal(rawOrgRoles, &objMap); err == nil {
					keys := make([]string, 0, len(objMap))
					for k := range objMap {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					for _, k := range keys {
						add(k)
					}
				}
			}
		}
	}

	add(topOrgID)
	add(topOrganizationID)
	return out
}

func extractOIDCStringClaims(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(val string) {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, item := range list {
			add(item)
		}
		return out
	}

	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		for _, part := range strings.FieldsFunc(single, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t'
		}) {
			add(part)
		}
		return out
	}

	return nil
}

func extractOIDCRoleClaims(rawRoles, rawOrgRoles json.RawMessage, allowedOrgs map[string]struct{}) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(val string) {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	for _, r := range extractOIDCStringClaims(rawRoles) {
		add(r)
	}

	if len(rawOrgRoles) > 0 {
		orgAllowed := func(orgID string) bool {
			if len(allowedOrgs) == 0 {
				return true
			}
			_, ok := allowedOrgs[strings.TrimSpace(orgID)]
			return ok
		}

		// Shape 1: [{"id":"org_1","role":"admin","roles":["owner"]}]
		var objList []struct {
			ID             string   `json:"id"`
			OrgID          string   `json:"org_id"`
			OrganizationID string   `json:"organization_id"`
			Role           string   `json:"role"`
			Roles          []string `json:"roles"`
		}
		if err := json.Unmarshal(rawOrgRoles, &objList); err == nil {
			for _, item := range objList {
				oid := strings.TrimSpace(item.ID)
				if oid == "" {
					oid = strings.TrimSpace(item.OrgID)
				}
				if oid == "" {
					oid = strings.TrimSpace(item.OrganizationID)
				}
				if !orgAllowed(oid) {
					continue
				}
				if r := strings.TrimSpace(item.Role); r != "" {
					add(r)
					if oid != "" {
						add(oid + ":" + r)
					}
				}
				for _, r := range item.Roles {
					if trimmed := strings.TrimSpace(r); trimmed != "" {
						add(trimmed)
						if oid != "" {
							add(oid + ":" + trimmed)
						}
					}
				}
			}
		} else {
			// Shape 2: {"org_1": "admin"} or {"org_1": ["admin"]}
			var objMap map[string]json.RawMessage
			if err := json.Unmarshal(rawOrgRoles, &objMap); err == nil {
				keys := make([]string, 0, len(objMap))
				for k := range objMap {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, oid := range keys {
					if !orgAllowed(oid) {
						continue
					}
					for _, r := range extractOIDCStringClaims(objMap[oid]) {
						add(r)
						add(oid + ":" + r)
					}
				}
			}
		}
	}

	return out
}

func extractEmailDomain(email string) (string, bool) {
	trimmed := strings.TrimSpace(email)
	at := strings.LastIndexByte(trimmed, '@')
	if at <= 0 || at >= len(trimmed)-1 {
		return "", false
	}
	domain := strings.ToLower(strings.TrimSpace(trimmed[at+1:]))
	if domain == "" || strings.ContainsAny(domain, " \t\r\n/") {
		return "", false
	}
	return domain, true
}

func validateHTTPURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("url is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("url must use http or https with a non-empty host")
	}
	return nil
}

func normalizeHTTPOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil {
		return "", false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return scheme + "://" + strings.ToLower(u.Host), true
}

func isRequestHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if fwdProto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); fwdProto != "" {
		if first, _, ok := strings.Cut(fwdProto, ","); ok {
			fwdProto = first
		}
		return strings.EqualFold(strings.TrimSpace(fwdProto), "https")
	}
	return false
}

func isSafeHTTPMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func extractClientIPForOIDC(r *http.Request) string {
	if r == nil {
		return ""
	}
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return host
	}
	trimmed := strings.TrimPrefix(strings.TrimSuffix(raw, "]"), "[")
	if net.ParseIP(trimmed) != nil {
		return trimmed
	}
	return raw
}

func sanitizeOIDCKeySegment(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), 64))
	for i := 0; i < len(trimmed) && b.Len() < 64; i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		}
	}
	return b.String()
}
