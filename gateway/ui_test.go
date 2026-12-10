package gateway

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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

func buildTestUIProxy(t *testing.T, cfg *config.Config) http.Handler {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(16 * 1024 * 1024)
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	if err != nil {
		cleanup()
		t.Fatalf("NewProxyServer failed: %v", err)
	}
	t.Cleanup(proxy.Shutdown)
	return BuildHTTPHandler(proxy, cfg)
}

func TestStaticUIHandler_ServesIndexAssetsAndProtectsAPIPaths(t *testing.T) {
	uiDir := t.TempDir()
	assetsDir := filepath.Join(uiDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o750); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<!doctype html><html><body>ogem-ui</body></html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app.js"), []byte("console.log('ogem');"), 0o600); err != nil {
		t.Fatalf("write app.js: %v", err)
	}

	cfg := &config.Config{
		OgemApiKey: "secret-test-key",
		UIDir:      uiDir,
	}
	handler := buildTestUIProxy(t, cfg)

	// Root GET serves index.html unauthenticated.
	recRoot := httptest.NewRecorder()
	handler.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	if recRoot.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", recRoot.Code)
	}
	if !strings.Contains(recRoot.Body.String(), "ogem-ui") {
		t.Fatalf("GET / body missing ogem-ui: %q", recRoot.Body.String())
	}
	if ct := recRoot.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html", ct)
	}
	if cc := recRoot.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("GET / Cache-Control = %q, want no-cache", cc)
	}

	// Hashed asset serves with immutable cache control.
	recAsset := httptest.NewRecorder()
	handler.ServeHTTP(recAsset, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if recAsset.Code != http.StatusOK {
		t.Fatalf("GET /assets/app.js = %d, want 200", recAsset.Code)
	}
	if !strings.Contains(recAsset.Body.String(), "console.log('ogem')") {
		t.Fatalf("GET /assets/app.js body mismatch: %q", recAsset.Body.String())
	}
	if cc := recAsset.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("GET /assets/app.js Cache-Control = %q, want immutable", cc)
	}

	// Missing asset extension returns 404 JSON, never index.html.
	recMissingAsset := httptest.NewRecorder()
	handler.ServeHTTP(recMissingAsset, httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil))
	if recMissingAsset.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/missing.js = %d, want 404", recMissingAsset.Code)
	}

	// Unmatched API & auth paths must return 404 JSON, never index.html.
	for _, apiPath := range []string{"/v1/does-not-exist", "/api/v1/does-not-exist", "/admin/unknown", "/auth/unknown"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, apiPath, nil))
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "ogem-ui") {
			t.Fatalf("GET %s leaked UI HTML: status=%d body=%q", apiPath, rec.Code, rec.Body.String())
		}
	}

	// Registered /auth/config serves JSON rather than index.html even when UIDir is enabled.
	recAuthCfg := httptest.NewRecorder()
	handler.ServeHTTP(recAuthCfg, httptest.NewRequest(http.MethodGet, "/auth/config", nil))
	if recAuthCfg.Code != http.StatusOK || !strings.Contains(recAuthCfg.Body.String(), `"oidc_enabled":false`) {
		t.Fatalf("GET /auth/config = %d %q, want 200 oidc_enabled=false", recAuthCfg.Code, recAuthCfg.Body.String())
	}

	// Non-GET on "/" returns 404 JSON.
	recPost := httptest.NewRecorder()
	handler.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/", nil))
	if recPost.Code != http.StatusNotFound {
		t.Fatalf("POST / = %d, want 404", recPost.Code)
	}

	// Path traversal cannot escape UIDir.
	recTrav := httptest.NewRecorder()
	handler.ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/../../etc/passwd", nil))
	if strings.Contains(recTrav.Body.String(), "root:") {
		t.Fatalf("path traversal leaked host file")
	}
}

func TestPublicCatalogAuthIsolation(t *testing.T) {
	// Default (PublicCatalog: false): discovery endpoints stay fail-closed (401).
	closedHandler := buildTestUIProxy(t, &config.Config{
		OgemApiKey:    "secret-test-key",
		PublicCatalog: false,
	})
	for _, path := range []string{"/api/v1/models", "/api/v1/providers", "/api/v1/gateway/health"} {
		rec := httptest.NewRecorder()
		closedHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("PublicCatalog=false GET %s = %d, want 401", path, rec.Code)
		}
	}

	// Opt-in (PublicCatalog: true): read-only discovery allows anonymous GET,
	// rejects invalid credentials, and keeps inference & private routes strictly 401.
	openCatalogHandler := buildTestUIProxy(t, &config.Config{
		OgemApiKey:    "secret-test-key",
		PublicCatalog: true,
	})
	for _, path := range []string{"/api/v1/models", "/api/v1/providers", "/api/v1/gateway/health"} {
		rec := httptest.NewRecorder()
		openCatalogHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("PublicCatalog=true anonymous GET %s = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}

		// Invalid Authorization header must still be rejected with 401.
		reqBad := httptest.NewRequest(http.MethodGet, path, nil)
		reqBad.Header.Set("Authorization", "Bearer wrong-key")
		recBad := httptest.NewRecorder()
		openCatalogHandler.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("PublicCatalog=true invalid-auth GET %s = %d, want 401", path, recBad.Code)
		}
	}

	// Private & inference endpoints MUST stay fail-closed (401) even when PublicCatalog=true.
	privateRequests := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/activity"},
		{http.MethodGet, "/api/v1/credits"},
		{http.MethodGet, "/api/v1/auth/key"},
		{http.MethodPost, "/api/v1/chat/completions"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodDelete, "/v1/models/gpt-6.2-sol"},
	}
	for _, tc := range privateRequests {
		rec := httptest.NewRecorder()
		openCatalogHandler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("PublicCatalog=true %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestGatewayOIDCSSO_EndToEndBrowserLoginProtectsAPIAndUI(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	var (
		mu        sync.Mutex
		nextNonce string
	)
	var idpSrv *httptest.Server
	idpMux := http.NewServeMux()
	idpMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 idpSrv.URL,
			"authorization_endpoint": idpSrv.URL + "/authorize",
			"token_endpoint":         idpSrv.URL + "/token",
			"jwks_uri":               idpSrv.URL + "/jwks.json",
		})
	})
	idpMux.HandleFunc("/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{map[string]string{
				"kty": "RSA",
				"kid": "gw-oidc-1",
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes()),
			}},
		})
	})
	idpMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		nonce := nextNonce
		mu.Unlock()
		hdrJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "gw-oidc-1", "typ": "JWT"})
		now := time.Now().UTC()
		payJSON, _ := json.Marshal(map[string]any{
			"iss":            idpSrv.URL,
			"sub":            "gw-user-1",
			"aud":            "ogem-ui",
			"nonce":          nonce,
			"exp":            now.Add(10 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "user@example.com",
			"email_verified": true,
			"name":           "Gateway User",
			"org_roles":      []map[string]any{{"id": "org-main", "role": "member"}},
		})
		input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
		digest := sha256.Sum256([]byte(input))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id_token": input + "." + base64.RawURLEncoding.EncodeToString(sig),
		})
	})
	idpSrv = httptest.NewServer(idpMux)
	defer idpSrv.Close()

	uiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<!doctype html><html><body>ogem-sso-ui</body></html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	// #nosec G101 -- synthetic test-only OIDC session key
	handler := buildTestUIProxy(t, &config.Config{
		UIDir:         uiDir,
		PublicCatalog: false,
		OIDC: &config.OIDCConfig{
			Enabled:       true,
			Issuer:        idpSrv.URL,
			ClientID:      "ogem-ui",
			RedirectURL:   "https://gw.example.com/auth/callback",
			AllowedOrgs:   []string{"org-main"},
			SessionSecret: "test-gw-oidc-hmac-val-0123456789",
			ProviderName:  "Example SSO",
			SessionTTL:    "8h",
		},
	})

	// 1. Unauthenticated /api/v1/models is rejected with 401; /auth/config returns enabled=true.
	recAPI := httptest.NewRecorder()
	handler.ServeHTTP(recAPI, httptest.NewRequest(http.MethodGet, "https://gw.example.com/api/v1/models", nil))
	if recAPI.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/v1/models = %d, want 401", recAPI.Code)
	}

	recCfg := httptest.NewRecorder()
	handler.ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/config", nil))
	if recCfg.Code != http.StatusOK || !strings.Contains(recCfg.Body.String(), `"oidc_enabled":true`) {
		t.Fatalf("GET /auth/config = %d %q", recCfg.Code, recCfg.Body.String())
	}

	// 2. /auth/login -> /auth/callback mints ogem_session cookie.
	recLogin := httptest.NewRecorder()
	handler.ServeHTTP(recLogin, httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/login", nil))
	if recLogin.Code != http.StatusFound {
		t.Fatalf("GET /auth/login = %d, want 302", recLogin.Code)
	}
	loc, err := url.Parse(recLogin.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	mu.Lock()
	nextNonce = loc.Query().Get("nonce")
	mu.Unlock()

	var stateCookie *http.Cookie
	for _, c := range recLogin.Result().Cookies() {
		if c.Name == auth.OIDCStateCookieName {
			stateCookie = c
		}
	}
	if stateCookie == nil {
		t.Fatalf("missing state cookie from /auth/login")
	}

	reqCB := httptest.NewRequest(http.MethodGet, "https://gw.example.com/auth/callback?code=ok&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	reqCB.AddCookie(stateCookie)
	recCB := httptest.NewRecorder()
	handler.ServeHTTP(recCB, reqCB)
	if recCB.Code != http.StatusFound || recCB.Header().Get("Location") != "/" {
		t.Fatalf("GET /auth/callback = %d loc=%q", recCB.Code, recCB.Header().Get("Location"))
	}

	var sessCookie *http.Cookie
	for _, c := range recCB.Result().Cookies() {
		if c.Name == auth.OIDCSessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatalf("missing session cookie from /auth/callback")
	}

	// 3. With ogem_session cookie, /auth/me, /api/v1/models, and /api/v1/activity all return 200!
	for _, path := range []string{"/auth/me", "/api/v1/models", "/api/v1/activity"} {
		req := httptest.NewRequest(http.MethodGet, "https://gw.example.com"+path, nil)
		req.AddCookie(sessCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated GET %s = %d body=%q", path, rec.Code, rec.Body.String())
		}
	}

	// 4. Logout clears session cookie and enforces CSRF.
	reqLogout := httptest.NewRequest(http.MethodPost, "https://gw.example.com/auth/logout", nil)
	reqLogout.Header.Set("Origin", "https://gw.example.com")
	reqLogout.AddCookie(sessCookie)
	recLogout := httptest.NewRecorder()
	handler.ServeHTTP(recLogout, reqLogout)
	if recLogout.Code != http.StatusOK {
		t.Fatalf("POST /auth/logout = %d body=%q", recLogout.Code, recLogout.Body.String())
	}
}
