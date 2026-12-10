package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/state"
)

func signOIDCTestJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
	require.NoError(t, err)
	payJSON, err := json.Marshal(claims)
	require.NoError(t, err)

	input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func publicKeyToJWK(kid string, pub *rsa.PublicKey) map[string]string {
	return map[string]string{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func TestOIDCHandlers_FullLifecycleAndSecurity(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var (
		mu          sync.Mutex
		nextNonce   string
		nextOrgList any = []map[string]any{{"id": "org-alpha", "role": "admin"}}
	)

	var idpSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 idpSrv.URL,
			"authorization_endpoint": idpSrv.URL + "/authorize",
			"token_endpoint":         idpSrv.URL + "/token",
			"jwks_uri":               idpSrv.URL + "/jwks.json",
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{publicKeyToJWK("kid-srv-1", &priv.PublicKey)},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		mu.Lock()
		nonce := nextNonce
		orgs := nextOrgList
		mu.Unlock()

		now := time.Now().UTC()
		idTok := signOIDCTestJWT(t, priv, "kid-srv-1", map[string]any{
			"iss":            idpSrv.URL,
			"sub":            "sub-oidc-777",
			"aud":            "ogem-web-client",
			"nonce":          nonce,
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "engineer@example.com",
			"email_verified": true,
			"name":           "Jane Engineer",
			"org_roles":      orgs,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok",
			"token_type":   "Bearer",
			"id_token":     idTok,
		})
	})
	idpSrv = httptest.NewServer(mux)
	defer idpSrv.Close()

	sm, cleanup := state.NewMemoryManager(16 << 20)
	// #nosec G101 -- synthetic test-only OIDC credentials
	cfg := &config.Config{
		OgemApiKey:     testDummyKey("static-api"),
		FileStorageDir: t.TempDir(),
		OIDC: &config.OIDCConfig{
			Enabled:        true,
			Issuer:         idpSrv.URL,
			ClientID:       "ogem-web-client",
			ClientSecret:   testDummyKey("oidc-client-canary"),
			RedirectURL:    "https://gw.example.com/auth/callback",
			AllowedOrgs:    []string{"org-alpha"},
			AllowedDomains: []string{"example.com"},
			SessionSecret:  testDummyKey("oidc-session-canary-0123456789"),
			SessionTTL:     "4h",
			ProviderName:   "Example SSO",
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	// 1. GET /auth/config exposes only oidc_enabled & provider_name — ZERO secrets!
	recCfg := httptest.NewRecorder()
	proxy.HandleAuthConfig(recCfg, httptest.NewRequest(http.MethodGet, "/auth/config", nil))
	require.Equal(t, http.StatusOK, recCfg.Code)
	assert.NotContains(t, recCfg.Body.String(), testDummyKey("oidc-client-canary"))
	assert.NotContains(t, recCfg.Body.String(), testDummyKey("oidc-session-canary-0123456789"))
	var cfgResp authConfigResponse
	require.NoError(t, json.Unmarshal(recCfg.Body.Bytes(), &cfgResp))
	assert.True(t, cfgResp.OIDCEnabled)
	assert.Equal(t, "Example SSO", cfgResp.ProviderName)

	// 2. GET /auth/me unauthenticated -> 401 {"authenticated": false}
	recMeUnauth := httptest.NewRecorder()
	proxy.HandleAuthMe(recMeUnauth, httptest.NewRequest(http.MethodGet, "/auth/me", nil))
	require.Equal(t, http.StatusUnauthorized, recMeUnauth.Code)
	var meUnauth authMeResponse
	require.NoError(t, json.Unmarshal(recMeUnauth.Body.Bytes(), &meUnauth))
	assert.False(t, meUnauth.Authenticated)
	assert.Nil(t, meUnauth.User)

	// 3. GET /auth/login redirects 302 to IdP with PKCE S256 & sets HttpOnly state cookie.
	recLogin := httptest.NewRecorder()
	proxy.HandleAuthLogin(recLogin, httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/login", nil))
	require.Equal(t, http.StatusFound, recLogin.Code)
	loc, err := url.Parse(recLogin.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "S256", loc.Query().Get("code_challenge_method"))
	stateParam := loc.Query().Get("state")
	nonceParam := loc.Query().Get("nonce")
	require.NotEmpty(t, stateParam)
	require.NotEmpty(t, nonceParam)

	var stateCookie *http.Cookie
	for _, c := range recLogin.Result().Cookies() {
		if c.Name == auth.OIDCStateCookieName {
			stateCookie = c
		}
	}
	require.NotNil(t, stateCookie)
	assert.True(t, stateCookie.HttpOnly)
	assert.True(t, stateCookie.Secure)

	// 4. Callback with IdP error does NOT reflect arbitrary strings (uses safe fixed error code).
	recIdpErr := httptest.NewRecorder()
	reqIdpErr := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/callback?error=evil%0d%0aSet-Cookie:x=1", nil)
	reqIdpErr.AddCookie(stateCookie)
	proxy.HandleAuthCallback(recIdpErr, reqIdpErr)
	require.Equal(t, http.StatusFound, recIdpErr.Code)
	assert.Equal(t, "/?auth_error=idp_error", recIdpErr.Header().Get("Location"))

	// 5. Callback with disallowed org redirects with fixed code org_not_allowed.
	mu.Lock()
	nextNonce = nonceParam
	nextOrgList = []map[string]any{{"id": "org-denied", "role": "viewer"}}
	mu.Unlock()
	recDenied := httptest.NewRecorder()
	reqDenied := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/callback?code=c1&state="+url.QueryEscape(stateParam), nil)
	reqDenied.AddCookie(stateCookie)
	proxy.HandleAuthCallback(recDenied, reqDenied)
	require.Equal(t, http.StatusFound, recDenied.Code)
	assert.Equal(t, "/?auth_error=org_not_allowed", recDenied.Header().Get("Location"))

	// 6. Valid callback sets ogem_session cookie, clears state cookie, redirects 302 to /.
	mu.Lock()
	nextOrgList = []map[string]any{{"id": "org-alpha", "role": "admin"}}
	mu.Unlock()
	recCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/callback?code=c2&state="+url.QueryEscape(stateParam), nil)
	reqCB.AddCookie(stateCookie)
	proxy.HandleAuthCallback(recCB, reqCB)
	require.Equal(t, http.StatusFound, recCB.Code)
	assert.Equal(t, "/", recCB.Header().Get("Location"))

	var sessionCookie, clearedState *http.Cookie
	for _, c := range recCB.Result().Cookies() {
		switch c.Name {
		case auth.OIDCSessionCookieName:
			sessionCookie = c
		case auth.OIDCStateCookieName:
			clearedState = c
		}
	}
	require.NotNil(t, sessionCookie)
	assert.True(t, sessionCookie.HttpOnly)
	assert.True(t, sessionCookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, sessionCookie.SameSite)
	assert.Equal(t, "/", sessionCookie.Path)
	require.NotNil(t, clearedState)
	assert.Equal(t, -1, clearedState.MaxAge)

	// 7. GET /auth/me with session cookie -> 200 authenticated OIDC user.
	recMe := httptest.NewRecorder()
	reqMe := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/me", nil)
	reqMe.AddCookie(sessionCookie)
	proxy.HandleAuthMe(recMe, reqMe)
	require.Equal(t, http.StatusOK, recMe.Code)
	var meResp authMeResponse
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &meResp))
	assert.True(t, meResp.Authenticated)
	require.NotNil(t, meResp.User)
	assert.Equal(t, "oidc", meResp.User.AuthMethod)
	assert.Equal(t, "engineer@example.com", meResp.User.Email)
	assert.Equal(t, "Jane Engineer", meResp.User.Name)
	assert.Equal(t, "org-alpha", meResp.User.OrgID)
	assert.Equal(t, "virtual_key", meResp.User.Role)

	// 8. GET /auth/me with valid Bearer API key also succeeds (master role, no secret leaked).
	recMeKey := httptest.NewRecorder()
	reqMeKey := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/me", nil)
	reqMeKey.Header.Set("Authorization", "Bearer "+testDummyKey("static-api"))
	proxy.HandleAuthMe(recMeKey, reqMeKey)
	require.Equal(t, http.StatusOK, recMeKey.Code)
	assert.NotContains(t, recMeKey.Body.String(), testDummyKey("static-api"))
	var meKeyResp authMeResponse
	require.NoError(t, json.Unmarshal(recMeKey.Body.Bytes(), &meKeyResp))
	assert.True(t, meKeyResp.Authenticated)
	require.NotNil(t, meKeyResp.User)
	assert.Equal(t, "master", meKeyResp.User.Role)

	// 9. POST /auth/logout enforces CSRF (rejects cross-origin 403, accepts same-origin 200 and clears cookie).
	recLogoutBad := httptest.NewRecorder()
	reqLogoutBad := httptest.NewRequest(http.MethodPost, "https://gw.example.com/auth/logout", nil)
	reqLogoutBad.Header.Set("Origin", "https://evil.example.org")
	reqLogoutBad.AddCookie(sessionCookie)
	proxy.HandleAuthLogout(recLogoutBad, reqLogoutBad)
	assert.Equal(t, http.StatusForbidden, recLogoutBad.Code)

	recLogoutOK := httptest.NewRecorder()
	reqLogoutOK := httptest.NewRequest(http.MethodPost, "https://gw.example.com/auth/logout", nil)
	reqLogoutOK.Header.Set("Origin", "https://gw.example.com")
	reqLogoutOK.AddCookie(sessionCookie)
	proxy.HandleAuthLogout(recLogoutOK, reqLogoutOK)
	require.Equal(t, http.StatusOK, recLogoutOK.Code)
	assert.Contains(t, recLogoutOK.Body.String(), `"ok":true`)
	var clearedSession *http.Cookie
	for _, c := range recLogoutOK.Result().Cookies() {
		if c.Name == auth.OIDCSessionCookieName {
			clearedSession = c
		}
	}
	require.NotNil(t, clearedSession)
	assert.Equal(t, -1, clearedSession.MaxAge)
}

func TestOIDCHandlers_WhenDisabledAndMethodGuards(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(8 << 20)
	proxy, err := NewProxyServer(sm, cleanup, &config.Config{
		OgemApiKey:     "k1",
		FileStorageDir: t.TempDir(),
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	// GET /auth/config returns oidc_enabled=false
	recCfg := httptest.NewRecorder()
	proxy.HandleAuthConfig(recCfg, httptest.NewRequest(http.MethodGet, "/auth/config", nil))
	require.Equal(t, http.StatusOK, recCfg.Code)
	var cfgResp authConfigResponse
	require.NoError(t, json.Unmarshal(recCfg.Body.Bytes(), &cfgResp))
	assert.False(t, cfgResp.OIDCEnabled)
	assert.Equal(t, "SSO", cfgResp.ProviderName)

	// GET /auth/login and /auth/callback return 404 when disabled
	recLogin := httptest.NewRecorder()
	proxy.HandleAuthLogin(recLogin, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	assert.Equal(t, http.StatusNotFound, recLogin.Code)

	recCB := httptest.NewRecorder()
	proxy.HandleAuthCallback(recCB, httptest.NewRequest(http.MethodGet, "/auth/callback", nil))
	assert.Equal(t, http.StatusNotFound, recCB.Code)

	// Method guards return 405
	for _, tc := range []struct {
		method string
		path   string
		fn     http.HandlerFunc
	}{
		{http.MethodPost, "/auth/config", proxy.HandleAuthConfig},
		{http.MethodPost, "/auth/login", proxy.HandleAuthLogin},
		{http.MethodPost, "/auth/callback", proxy.HandleAuthCallback},
		{http.MethodPost, "/auth/me", proxy.HandleAuthMe},
		{http.MethodGet, "/auth/logout", proxy.HandleAuthLogout},
	} {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "%s %s", tc.method, tc.path)
	}
}
