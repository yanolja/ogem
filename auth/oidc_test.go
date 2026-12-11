package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockOIDCProvider struct {
	server           *httptest.Server
	issuer           string
	kid              string
	discoveryHits    atomic.Int32
	tokenHits        atomic.Int32
	jwksHits         atomic.Int32
	mu               sync.Mutex
	lastTokenForm    url.Values
	idTokenClaimsFn  func(nonce string) map[string]any
	idTokenHeaderFn  func() map[string]any
	tokenStatusCode  int
	jwksOversized    bool
	discoveryWrongIs bool
}

func newMockOIDCProvider(t *testing.T, privKeyID string, signFn func(hdr, claims map[string]any) string, jwk any) *mockOIDCProvider {
	t.Helper()
	p := &mockOIDCProvider{
		kid:             privKeyID,
		tokenStatusCode: http.StatusOK,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		p.discoveryHits.Add(1)
		p.mu.Lock()
		wrongIss := p.discoveryWrongIs
		p.mu.Unlock()

		iss := p.issuer
		if wrongIss {
			iss = "https://different-issuer.example.com"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 iss,
			"authorization_endpoint": p.server.URL + "/oauth/authorize",
			"token_endpoint":         p.server.URL + "/oauth/token",
			"jwks_uri":               p.server.URL + "/.well-known/jwks.json",
			"end_session_endpoint":   p.server.URL + "/oauth/logout",
		})
	})

	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		p.jwksHits.Add(1)
		p.mu.Lock()
		oversized := p.jwksOversized
		p.mu.Unlock()
		if oversized {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("x"), int(maxJWKSBodyBytes)+16))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwk}})
	})

	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		p.tokenHits.Add(1)
		require.NoError(t, r.ParseForm())
		p.mu.Lock()
		p.lastTokenForm = r.PostForm
		status := p.tokenStatusCode
		claimsFn := p.idTokenClaimsFn
		hdrFn := p.idTokenHeaderFn
		p.mu.Unlock()

		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}

		hdr := map[string]any{"alg": "RS256", "kid": p.kid, "typ": "JWT"}
		if hdrFn != nil {
			hdr = hdrFn()
		}
		claims := claimsFn("")
		idToken := signFn(hdr, claims)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "opaque-access-token",
			"token_type":   "Bearer",
			"id_token":     idToken,
		})
	})

	p.server = httptest.NewServer(mux)
	p.issuer = p.server.URL
	t.Cleanup(p.server.Close)
	return p
}

func TestNewOIDCAuthenticator_ValidationAndDefaults(t *testing.T) {
	_, err := NewOIDCAuthenticator(OIDCConfig{})
	require.Error(t, err)

	_, err = NewOIDCAuthenticator(OIDCConfig{Issuer: "ftp://bad.example"})
	require.Error(t, err)

	_, err = NewOIDCAuthenticator(OIDCConfig{Issuer: "https://idp.example.com"})
	require.Error(t, err)

	_, err = NewOIDCAuthenticator(OIDCConfig{
		Issuer:   "https://idp.example.com",
		ClientID: "cid",
	})
	require.Error(t, err)

	_, err = NewOIDCAuthenticator(OIDCConfig{
		Issuer:      "https://idp.example.com",
		ClientID:    "cid",
		RedirectURL: "ftp://bad.example/cb",
	})
	require.Error(t, err)

	_, err = NewOIDCAuthenticator(OIDCConfig{
		Issuer:      "https://idp.example.com",
		ClientID:    "cid",
		RedirectURL: "https://gw.example.com/auth/callback",
	})
	require.Error(t, err)

	a, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        "https://idp.example.com",
		ClientID:      "cid",
		RedirectURL:   "https://gw.example.com/auth/callback",
		SessionSecret: "secret-key",
	})
	require.NoError(t, err)
	assert.Equal(t, "SSO", a.ProviderName())
	assert.Equal(t, "https://idp.example.com/.well-known/openid-configuration", a.discoveryURL)
	assert.Equal(t, defaultOIDCSessionTTL, a.sessionTTL)
	assert.Equal(t, defaultOIDCScopes, a.scopes)
	assert.True(t, a.secureCookies)
}

func TestOIDCAuthenticator_FullLoginAndCallbackFlow(t *testing.T) {
	priv := generateJWKSTestRSAKey(t)
	otherPriv := generateJWKSTestRSAKey(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	curTime := now
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}

	var activeSignKey = priv
	idp := newMockOIDCProvider(
		t,
		"oidc-kid-1",
		func(hdr, claims map[string]any) string {
			mu.Lock()
			k := activeSignKey
			mu.Unlock()
			return signTestRS256JWT(t, k, hdr, claims)
		},
		rsaPublicToJWK("oidc-kid-1", &priv.PublicKey),
	)

	// #nosec G101 -- synthetic test-only OIDC credentials
	// #nosec G101 -- synthetic test session secret
	authClient, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:         idp.issuer,
		ClientID:       "ogem-client",
		ClientSecret:   "test-oidc-client-val",
		RedirectURL:    "https://gw.example.com/auth/callback",
		AllowedOrgs:    []string{"org_allowed"},
		AllowedDomains: []string{"Example.com"},
		SessionSecret:  "test-session-hmac-val-0123456789",
		ProviderName:   "Example SSO",
		Now:            nowFn,
	})
	require.NoError(t, err)

	// 1. StartLogin generates PKCE S256 challenge, random state/nonce, signed HttpOnly state cookie.
	authURLStr, stateCookie, err := authClient.StartLogin(context.Background())
	require.NoError(t, err)
	require.NotNil(t, stateCookie)
	assert.Equal(t, OIDCStateCookieName, stateCookie.Name)
	assert.True(t, stateCookie.HttpOnly)
	assert.True(t, stateCookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, stateCookie.SameSite)
	assert.Equal(t, int32(1), idp.discoveryHits.Load())

	parsedAuth, err := url.Parse(authURLStr)
	require.NoError(t, err)
	q := parsedAuth.Query()
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "ogem-client", q.Get("client_id"))
	assert.Equal(t, "https://gw.example.com/auth/callback", q.Get("redirect_uri"))
	assert.Equal(t, "openid email profile", q.Get("scope"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	stateVal := q.Get("state")
	nonceVal := q.Get("nonce")
	challengeVal := q.Get("code_challenge")
	assert.NotEmpty(t, stateVal)
	assert.NotEmpty(t, nonceVal)
	assert.NotEmpty(t, challengeVal)

	// 2. CompleteCallback succeeds with org_roles as [{"id":"org_allowed","role":"admin"}].
	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "user-001",
			"aud":            "ogem-client",
			"nonce":          nonceVal,
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "dev@example.com",
			"email_verified": true,
			"name":           "Dev User",
			"org_roles": []map[string]any{
				{"id": "org_other", "role": "viewer"},
				{"id": "org_allowed", "role": "admin"},
			},
		}
	}
	idp.mu.Unlock()

	user, err := authClient.CompleteCallback(context.Background(), "auth-code-123", stateVal, stateCookie.Value)
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Equal(t, "user-001", user.Subject)
	assert.Equal(t, "dev@example.com", user.Email)
	assert.Equal(t, "Dev User", user.Name)
	assert.Equal(t, "org_allowed", user.OrgID)

	// Discovery was cached (still 1 hit) and token exchange sent PKCE code_verifier + client_secret.
	assert.Equal(t, int32(1), idp.discoveryHits.Load())
	assert.Equal(t, int32(1), idp.tokenHits.Load())
	idp.mu.Lock()
	form := idp.lastTokenForm
	idp.mu.Unlock()
	assert.Equal(t, "authorization_code", form.Get("grant_type"))
	assert.Equal(t, "auth-code-123", form.Get("code"))
	assert.Equal(t, "ogem-client", form.Get("client_id"))
	assert.Equal(t, "test-oidc-client-val", form.Get("client_secret"))
	assert.Equal(t, "https://gw.example.com/auth/callback", form.Get("redirect_uri"))
	verifier := form.Get("code_verifier")
	require.NotEmpty(t, verifier)
	sum := sha256.Sum256([]byte(verifier))
	assert.Equal(t, challengeVal, base64.RawURLEncoding.EncodeToString(sum[:]))

	// 3. org_roles as []string is also supported!
	authURL2, stateCookie2, err := authClient.StartLogin(context.Background())
	require.NoError(t, err)
	u2, _ := url.Parse(authURL2)
	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "user-002",
			"aud":            []string{"other-aud", "ogem-client"},
			"azp":            "ogem-client",
			"nonce":          u2.Query().Get("nonce"),
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "user2@example.com",
			"email_verified": true,
			"org_roles":      []string{"org_allowed"},
		}
	}
	idp.mu.Unlock()
	user2, err := authClient.CompleteCallback(context.Background(), "code-2", u2.Query().Get("state"), stateCookie2.Value)
	require.NoError(t, err)
	assert.Equal(t, "org_allowed", user2.OrgID)
	assert.Equal(t, "user2@example.com", user2.Name)

	// 4. Rejects org not in AllowedOrgs.
	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "user-003",
			"aud":            "ogem-client",
			"nonce":          u2.Query().Get("nonce"),
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "user3@example.com",
			"email_verified": true,
			"org_roles":      []map[string]any{{"id": "org_forbidden", "role": "admin"}},
		}
	}
	idp.mu.Unlock()
	_, err = authClient.CompleteCallback(context.Background(), "code-3", u2.Query().Get("state"), stateCookie2.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrOrgNotAllowed, OIDCErrorCode(err, ""))

	// 5. Rejects unverified email or wrong domain when AllowedDomains is set.
	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "user-004",
			"aud":            "ogem-client",
			"nonce":          u2.Query().Get("nonce"),
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "user4@example.com",
			"email_verified": false,
			"org_roles":      []string{"org_allowed"},
		}
	}
	idp.mu.Unlock()
	_, err = authClient.CompleteCallback(context.Background(), "code-4", u2.Query().Get("state"), stateCookie2.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrDomainNotAllowed, OIDCErrorCode(err, ""))

	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "user-005",
			"aud":            "ogem-client",
			"nonce":          u2.Query().Get("nonce"),
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "user5@evil.org",
			"email_verified": true,
			"org_roles":      []string{"org_allowed"},
		}
	}
	idp.mu.Unlock()
	_, err = authClient.CompleteCallback(context.Background(), "code-5", u2.Query().Get("state"), stateCookie2.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrDomainNotAllowed, OIDCErrorCode(err, ""))

	// 6. Rejects tampered state cookie, mismatched state, expired state, and session cookie replayed as state cookie.
	_, err = authClient.CompleteCallback(context.Background(), "code", "wrong-state", stateCookie2.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrInvalidState, OIDCErrorCode(err, ""))

	_, err = authClient.CompleteCallback(context.Background(), "code", u2.Query().Get("state"), stateCookie2.Value+"tamper")
	require.Error(t, err)
	assert.Equal(t, OIDCErrInvalidState, OIDCErrorCode(err, ""))

	sessCookie, err := authClient.MintSessionCookie(user)
	require.NoError(t, err)
	_, err = authClient.CompleteCallback(context.Background(), "code", u2.Query().Get("state"), sessCookie.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrInvalidState, OIDCErrorCode(err, ""))

	// 7. Rejects wrong signature key, wrong nonce, wrong issuer, wrong aud, expired id_token, empty sub.
	badTokenCases := []struct {
		name  string
		setup func()
	}{
		{
			name: "wrong signing key",
			setup: func() {
				mu.Lock()
				activeSignKey = otherPriv
				mu.Unlock()
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "u", "aud": "ogem-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "wrong nonce",
			setup: func() {
				mu.Lock()
				activeSignKey = priv
				mu.Unlock()
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "u", "aud": "ogem-client", "nonce": "wrong-nonce",
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "wrong issuer",
			setup: func() {
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": "https://other.example.com", "sub": "u", "aud": "ogem-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "wrong audience",
			setup: func() {
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "u", "aud": "different-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "expired id_token",
			setup: func() {
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "u", "aud": "ogem-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(-1 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "empty sub",
			setup: func() {
				idp.mu.Lock()
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "", "aud": "ogem-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
		{
			name: "unsupported alg HS256",
			setup: func() {
				idp.mu.Lock()
				idp.idTokenHeaderFn = func() map[string]any { return map[string]any{"alg": "HS256", "kid": "oidc-kid-1"} }
				idp.idTokenClaimsFn = func(_ string) map[string]any {
					return map[string]any{
						"iss": idp.issuer, "sub": "u", "aud": "ogem-client", "nonce": u2.Query().Get("nonce"),
						"exp": now.Add(10 * time.Minute).Unix(), "email": "a@example.com", "email_verified": true, "org_roles": []string{"org_allowed"},
					}
				}
				idp.mu.Unlock()
			},
		},
	}

	for _, tc := range badTokenCases {
		t.Run(tc.name, func(t *testing.T) {
			idp.mu.Lock()
			idp.idTokenHeaderFn = nil
			idp.mu.Unlock()
			tc.setup()
			_, err := authClient.CompleteCallback(context.Background(), "code-bad", u2.Query().Get("state"), stateCookie2.Value)
			require.Error(t, err)
			assert.Equal(t, OIDCErrInvalidIDToken, OIDCErrorCode(err, ""))
		})
	}

	// 8. State expiry after 11 minutes.
	mu.Lock()
	curTime = now.Add(11 * time.Minute)
	mu.Unlock()
	_, err = authClient.CompleteCallback(context.Background(), "code-late", u2.Query().Get("state"), stateCookie2.Value)
	require.Error(t, err)
	assert.Equal(t, OIDCErrStateExpired, OIDCErrorCode(err, ""))
}

func TestOIDCAuthenticator_SessionCookieCSRFAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	a, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        "https://idp.example.com",
		ClientID:      "ogem-web",
		RedirectURL:   "https://gw.example.com/auth/callback",
		SessionSecret: "session-secret-0123456789abcdef",
		SessionTTL:    2 * time.Hour,
		Now:           nowFn,
	})
	require.NoError(t, err)

	cookie, err := a.MintSessionCookie(&OIDCUser{
		Subject: "sub-unique-99",
		Email:   "bob@example.com",
		Name:    "Bob",
		OrgID:   "",
	})
	require.NoError(t, err)
	assert.Equal(t, OIDCSessionCookieName, cookie.Name)
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
	assert.Equal(t, "/", cookie.Path)

	// Expected deterministic identity ID: oidc:default:<sha256_12_of_sub>
	subSum := sha256.Sum256([]byte("sub-unique-99"))
	expectedID := "oidc:default:" + hex.EncodeToString(subSum[:])[:12]

	// Safe GET passes without Origin.
	reqGet := httptest.NewRequest(http.MethodGet, "https://gw.example.com/v1/models", nil)
	reqGet.AddCookie(cookie)
	id, dec := a.AuthenticateCookieRequest(reqGet)
	assert.Equal(t, DecisionAllow, dec)
	assert.Equal(t, RoleVirtualKey, id.Role())
	assert.False(t, id.IsMaster())
	assert.Equal(t, expectedID, id.KeyID())
	vk, ok := id.VirtualKey()
	require.True(t, ok)
	assert.Equal(t, "bob@example.com", vk.Metadata["user_email"])
	assert.Equal(t, "Bob", vk.Metadata["user_name"])
	assert.Equal(t, "oidc", vk.Metadata["auth_method"])

	// Non-safe POST without Origin or Sec-Fetch-Site is rejected (403 CSRF).
	reqPostNoHdr := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
	reqPostNoHdr.AddCookie(cookie)
	_, dec = a.AuthenticateCookieRequest(reqPostNoHdr)
	assert.Equal(t, DecisionForbidden, dec)

	// Cross-site Origin is rejected (403).
	reqPostEvil := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
	reqPostEvil.Header.Set("Origin", "https://attacker.example.net")
	reqPostEvil.AddCookie(cookie)
	_, dec = a.AuthenticateCookieRequest(reqPostEvil)
	assert.Equal(t, DecisionForbidden, dec)

	// Cross-site Sec-Fetch-Site is rejected even if Origin matches!
	reqPostCrossFetch := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
	reqPostCrossFetch.Header.Set("Origin", "https://gw.example.com")
	reqPostCrossFetch.Header.Set("Sec-Fetch-Site", "cross-site")
	reqPostCrossFetch.AddCookie(cookie)
	_, dec = a.AuthenticateCookieRequest(reqPostCrossFetch)
	assert.Equal(t, DecisionForbidden, dec)

	// Matching Origin passes.
	reqPostOK := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
	reqPostOK.Header.Set("Origin", "https://gw.example.com")
	reqPostOK.Header.Set("Sec-Fetch-Site", "same-origin")
	reqPostOK.AddCookie(cookie)
	id, dec = a.AuthenticateCookieRequest(reqPostOK)
	assert.Equal(t, DecisionAllow, dec)
	assert.Equal(t, expectedID, id.KeyID())

	// Sec-Fetch-Site: same-origin without Origin passes.
	reqDeleteOK := httptest.NewRequest(http.MethodDelete, "https://gw.example.com/v1/files/f1", nil)
	reqDeleteOK.Header.Set("Sec-Fetch-Site", "same-origin")
	reqDeleteOK.AddCookie(cookie)
	_, dec = a.AuthenticateCookieRequest(reqDeleteOK)
	assert.Equal(t, DecisionAllow, dec)

	// HTTP RedirectURL + TLS or X-Forwarded-Proto: https still sets Secure cookie flag.
	httpAuth, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        "https://idp.example.com",
		ClientID:      "ogem-web",
		RedirectURL:   "http://localhost:8080/auth/callback",
		SessionSecret: "session-secret-0123456789abcdef",
		Now:           nowFn,
	})
	require.NoError(t, err)
	cPlain, err := httpAuth.MintSessionCookieForRequest(&OIDCUser{Subject: "u1"}, httptest.NewRequest(http.MethodGet, "http://localhost:8080/auth/callback", nil))
	require.NoError(t, err)
	assert.False(t, cPlain.Secure)

	reqTLS := httptest.NewRequest(http.MethodGet, "https://localhost:8080/auth/callback", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	cTLS, err := httpAuth.MintSessionCookieForRequest(&OIDCUser{Subject: "u1"}, reqTLS)
	require.NoError(t, err)
	assert.True(t, cTLS.Secure)

	reqFwd := httptest.NewRequest(http.MethodGet, "http://gw.example.com/auth/callback", nil)
	reqFwd.Header.Set("X-Forwarded-Proto", "https, http")
	cFwd, err := httpAuth.MintSessionCookieForRequest(&OIDCUser{Subject: "u1"}, reqFwd)
	require.NoError(t, err)
	assert.True(t, cFwd.Secure)

	// Tampered cookie is rejected.
	_, err = a.VerifySessionCookie(cookie.Value[:len(cookie.Value)-2] + "ZZ")
	assert.Error(t, err)

	// Concurrent verification is race-free.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, vErr := a.VerifySessionCookie(cookie.Value)
			assert.NoError(t, vErr)
			if sess != nil {
				assert.Equal(t, "sub-unique-99", sess.Sub)
			}
		}()
	}
	wg.Wait()

	// Expired session cookie is rejected.
	mu.Lock()
	now = now.Add(2*time.Hour + time.Second)
	mu.Unlock()
	_, err = a.VerifySessionCookie(cookie.Value)
	assert.Error(t, err)
	_, dec = a.AuthenticateCookieRequest(reqGet)
	assert.Equal(t, DecisionUnauthorized, dec)
}

func TestOIDCAuthenticator_RBACGroupsRolesAndLegacyCookieCompatibility(t *testing.T) {
	priv := generateJWKSTestRSAKey(t)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idp := newMockOIDCProvider(
		t,
		"oidc-rbac-kid",
		func(hdr, claims map[string]any) string {
			return signTestRS256JWT(t, priv, hdr, claims)
		},
		rsaPublicToJWK("oidc-rbac-kid", &priv.PublicKey),
	)

	// #nosec G101 -- synthetic test session secret
	authClient, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        idp.issuer,
		ClientID:      "ogem-rbac",
		RedirectURL:   "https://gw.example.com/auth/callback",
		AllowedOrgs:   []string{"org_allowed"},
		SessionSecret: "rbac-session-secret-0123456789ab",
		GroupRoleMapping: map[string]string{
			"platform-ops":      string(RBACPlatformAdmin),
			"org_allowed:admin": string(RBACOrgAdmin),
			"team-leads":        string(RBACTeamAdmin),
		},
		AdminEmails: []string{"superadmin@example.com"},
		Now:         nowFn,
	})
	require.NoError(t, err)

	// 1. Groups + org_roles claim maps to org_admin, while admin role on non-allowed org is ignored.
	authURL, stateCookie, err := authClient.StartLogin(context.Background())
	require.NoError(t, err)
	parsed, _ := url.Parse(authURL)

	idp.mu.Lock()
	idp.idTokenClaimsFn = func(_ string) map[string]any {
		return map[string]any{
			"iss":            idp.issuer,
			"sub":            "u-rbac-1",
			"aud":            "ogem-rbac",
			"nonce":          parsed.Query().Get("nonce"),
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "lead@example.com",
			"email_verified": true,
			"groups":         []string{"team-leads", "engineering"},
			"org_roles": []map[string]any{
				{"id": "org_other", "role": "platform-ops"},
				{"id": "org_allowed", "role": "admin"},
			},
		}
	}
	idp.mu.Unlock()

	user, err := authClient.CompleteCallback(context.Background(), "code-1", parsed.Query().Get("state"), stateCookie.Value)
	require.NoError(t, err)
	assert.Equal(t, []string{"team-leads", "engineering"}, user.Groups)
	assert.Equal(t, string(RBACOrgAdmin), user.Role)

	sessCookie, err := authClient.MintSessionCookie(user)
	require.NoError(t, err)

	sess, err := authClient.VerifySessionCookie(sessCookie.Value)
	require.NoError(t, err)
	assert.Equal(t, string(RBACOrgAdmin), sess.Role)
	assert.Equal(t, []string{"team-leads", "engineering"}, sess.Groups)

	req := httptest.NewRequest(http.MethodGet, "https://gw.example.com/admin/teams", nil)
	req.AddCookie(sessCookie)
	id, dec := authClient.AuthenticateCookieRequest(req)
	assert.Equal(t, DecisionAllow, dec)

	vk, ok := id.VirtualKey()
	require.True(t, ok)
	assert.Equal(t, strconv.FormatInt(sess.Iat, 10), vk.Metadata["session_iat"])
	assert.Equal(t, "oidc", vk.Metadata["auth_method"])

	principal := PrincipalFromIdentity(id)
	require.NotNil(t, principal)
	assert.Equal(t, RBACOrgAdmin, principal.Role)
	assert.Equal(t, "org_allowed", principal.OrgID)
	assert.Equal(t, []string{"team-leads", "engineering"}, principal.Groups)

	// 2. Legacy cookie payload (without groups/role fields) remains valid and defaults least-privilege (viewer),
	//    or platform_admin if email matches AdminEmails.
	legacyToken, err := signPayload(authClient.sessionHMACKey, map[string]any{
		"sub":    "u-legacy",
		"email":  "viewer@example.com",
		"name":   "Legacy Viewer",
		"org_id": "org_allowed",
		"exp":    now.Add(time.Hour).Unix(),
		"iat":    now.Unix(),
	})
	require.NoError(t, err)
	legacySess, err := authClient.VerifySessionCookie(legacyToken)
	require.NoError(t, err)
	assert.Equal(t, string(RBACViewer), legacySess.Role)

	legacyAdminToken, err := signPayload(authClient.sessionHMACKey, map[string]any{
		"sub":    "u-legacy-admin",
		"email":  "superadmin@example.com",
		"name":   "Legacy Superadmin",
		"org_id": "org_allowed",
		"exp":    now.Add(time.Hour).Unix(),
		"iat":    now.Unix(),
	})
	require.NoError(t, err)
	legacyAdminSess, err := authClient.VerifySessionCookie(legacyAdminToken)
	require.NoError(t, err)
	assert.Equal(t, string(RBACPlatformAdmin), legacyAdminSess.Role)
}

type mockOIDCSessionStore struct {
	mu       sync.Mutex
	active   map[string]bool
	lastSID  string
	lastIP   string
	lastUA   string
	validate func(sid, ip, ua string) error
}

func (m *mockOIDCSessionStore) ValidateOIDCSession(sessionID, ipAddress, userAgent string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastSID = sessionID
	m.lastIP = ipAddress
	m.lastUA = userAgent
	if m.validate != nil {
		return m.validate(sessionID, ipAddress, userAgent)
	}
	if !m.active[sessionID] {
		return errors.New("session not active")
	}
	return nil
}

func (m *mockOIDCSessionStore) RevokeOIDCSession(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, sessionID)
	return nil
}

func TestOIDCAuthenticator_ServerSideSessionStoreValidation(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	// #nosec G101 -- synthetic test session secret
	a, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        "https://idp.example.com",
		ClientID:      "ogem-web",
		RedirectURL:   "https://gw.example.com/auth/callback",
		SessionSecret: "session-store-test-secret-0123456789",
		SessionTTL:    2 * time.Hour,
		Now:           func() time.Time { return now },
	})
	require.NoError(t, err)

	store := &mockOIDCSessionStore{
		active: map[string]bool{"sid-active-1": true},
	}
	a.SetSessionStore(store)

	user := &OIDCUser{
		Subject: "sub-session-user",
		Email:   "user@example.com",
		Name:    "Session User",
		OrgID:   "org-1",
		Role:    string(RBACOrgAdmin),
	}

	// Cookie without SID must be rejected when a server-side session store is configured.
	statelessCookie, err := a.MintSessionCookie(user)
	require.NoError(t, err)
	reqStateless := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/me", nil)
	reqStateless.AddCookie(statelessCookie)
	_, dec := a.AuthenticateCookieRequest(reqStateless)
	assert.Equal(t, DecisionUnauthorized, dec)

	// Cookie with active SID succeeds, forwards client IP and User-Agent, and sets metadata["session_id"].
	statefulCookie, err := a.MintSessionCookieWithID(user, "sid-active-1", true)
	require.NoError(t, err)
	assert.True(t, statefulCookie.Secure)

	reqValid := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/me", nil)
	reqValid.RemoteAddr = "198.51.100.25:54321"
	reqValid.Header.Set("User-Agent", "OgemBrowser/1.0")
	reqValid.AddCookie(statefulCookie)

	id, dec := a.AuthenticateCookieRequest(reqValid)
	require.Equal(t, DecisionAllow, dec)
	vk, ok := id.VirtualKey()
	require.True(t, ok)
	assert.Equal(t, "sid-active-1", vk.Metadata["session_id"])

	store.mu.Lock()
	assert.Equal(t, "sid-active-1", store.lastSID)
	assert.Equal(t, "198.51.100.25", store.lastIP)
	assert.Equal(t, "OgemBrowser/1.0", store.lastUA)
	store.mu.Unlock()

	// Revoking session immediately invalidates the previously valid cookie.
	require.NoError(t, store.RevokeOIDCSession("sid-active-1"))
	_, dec = a.AuthenticateCookieRequest(reqValid)
	assert.Equal(t, DecisionUnauthorized, dec)
}
