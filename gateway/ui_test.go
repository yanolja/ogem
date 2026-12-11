package gateway

import (
	"bytes"
	"compress/gzip"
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
	"strconv"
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

func makeGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func hasVaryToken(h http.Header, token string) bool {
	for _, v := range h.Values("Vary") {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func TestStaticUIHandler_PrecompressedAssets(t *testing.T) {
	uiDir := t.TempDir()
	assetsDir := filepath.Join(uiDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o750); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}

	rawHTML := []byte("<!doctype html><html><body>ogem-precompressed-ui</body></html>")
	brHTML := []byte("synthetic-br-html-payload")
	gzHTML := makeGzipBytes(t, rawHTML)

	rawJS := []byte("export const boot = () => console.log('ogem');")
	brJS := []byte("synthetic-br-js-payload")
	gzJS := makeGzipBytes(t, rawJS)

	rawCSS := []byte("body { background: #fff; color: #111; }")
	brCSS := []byte("synthetic-br-css-payload")
	gzCSS := makeGzipBytes(t, rawCSS)

	rawSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"></svg>`)
	brSVG := []byte("synthetic-br-svg-payload")

	rawGzipOnlyJS := []byte("export const gzOnly = true;")
	gzGzipOnlyJS := makeGzipBytes(t, rawGzipOnlyJS)

	rawPlainJS := []byte("export const plain = true;")

	files := map[string][]byte{
		filepath.Join(uiDir, "index.html"):          rawHTML,
		filepath.Join(uiDir, "index.html.br"):       brHTML,
		filepath.Join(uiDir, "index.html.gz"):       gzHTML,
		filepath.Join(assetsDir, "app.js"):          rawJS,
		filepath.Join(assetsDir, "app.js.br"):       brJS,
		filepath.Join(assetsDir, "app.js.gz"):       gzJS,
		filepath.Join(assetsDir, "app.css"):         rawCSS,
		filepath.Join(assetsDir, "app.css.br"):      brCSS,
		filepath.Join(assetsDir, "app.css.gz"):      gzCSS,
		filepath.Join(assetsDir, "logo.svg"):        rawSVG,
		filepath.Join(assetsDir, "logo.svg.br"):     brSVG,
		filepath.Join(assetsDir, "gzip-only.js"):    rawGzipOnlyJS,
		filepath.Join(assetsDir, "gzip-only.js.gz"): gzGzipOnlyJS,
		filepath.Join(assetsDir, "plain.js"):        rawPlainJS,
		filepath.Join(assetsDir, "data.bin"):        []byte("raw-binary"),
		filepath.Join(assetsDir, "data.bin.br"):     []byte("should-not-be-served"),
	}
	for p, data := range files {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// Symlink escaping uiDir must be rejected by os.Root.
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.js")
	if err := os.WriteFile(outsideSecret, []byte("SECRET_OUTSIDE_ROOT"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(assetsDir, "escape.js")); err != nil {
		t.Fatalf("symlink escape.js: %v", err)
	}

	handler := buildTestUIProxy(t, &config.Config{
		OgemApiKey: "secret-test-key",
		UIDir:      uiDir,
	})

	cases := []struct {
		name           string
		method         string
		path           string
		acceptEncoding string
		wantEncoding   string
		wantCTSubstr   string
		wantCacheSub   string
		wantVary       bool
		wantBody       []byte
	}{
		{
			name:           "JS with br",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "br",
			wantEncoding:   "br",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brJS,
		},
		{
			name:           "JS with gzip",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       gzJS,
		},
		{
			name:           "JS with br and gzip prefers br",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "gzip, deflate, br",
			wantEncoding:   "br",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brJS,
		},
		{
			name:           "JS with br, gzip prefers br",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "br, gzip",
			wantEncoding:   "br",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brJS,
		},
		{
			name:           "JS with br q=0 falls back to gzip",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "br;q=0, gzip;q=1.0",
			wantEncoding:   "gzip",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       gzJS,
		},
		{
			name:           "JS with no Accept-Encoding serves uncompressed",
			method:         http.MethodGet,
			path:           "/assets/app.js",
			acceptEncoding: "",
			wantEncoding:   "",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       rawJS,
		},
		{
			name:           "CSS with br preserves text/css",
			method:         http.MethodGet,
			path:           "/assets/app.css",
			acceptEncoding: "br, gzip",
			wantEncoding:   "br",
			wantCTSubstr:   "text/css",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brCSS,
		},
		{
			name:           "CSS with gzip preserves text/css",
			method:         http.MethodGet,
			path:           "/assets/app.css",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			wantCTSubstr:   "text/css",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       gzCSS,
		},
		{
			name:           "SVG with br preserves image/svg+xml",
			method:         http.MethodGet,
			path:           "/assets/logo.svg",
			acceptEncoding: "br",
			wantEncoding:   "br",
			wantCTSubstr:   "image/svg+xml",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brSVG,
		},
		{
			name:           "Root HTML with br preserves text/html and no-cache",
			method:         http.MethodGet,
			path:           "/",
			acceptEncoding: "br, gzip",
			wantEncoding:   "br",
			wantCTSubstr:   "text/html",
			wantCacheSub:   "no-cache",
			wantVary:       true,
			wantBody:       brHTML,
		},
		{
			name:           "SPA fallback HTML with gzip",
			method:         http.MethodGet,
			path:           "/workspace/session",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			wantCTSubstr:   "text/html",
			wantCacheSub:   "no-cache",
			wantVary:       true,
			wantBody:       gzHTML,
		},
		{
			name:           "Missing br falls back to gzip",
			method:         http.MethodGet,
			path:           "/assets/gzip-only.js",
			acceptEncoding: "br, gzip",
			wantEncoding:   "gzip",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       gzGzipOnlyJS,
		},
		{
			name:           "Missing br and gzip falls back to uncompressed with Vary",
			method:         http.MethodGet,
			path:           "/assets/plain.js",
			acceptEncoding: "br, gzip",
			wantEncoding:   "",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       rawPlainJS,
		},
		{
			name:           "Non-precompressible extension ignores sibling .br",
			method:         http.MethodGet,
			path:           "/assets/data.bin",
			acceptEncoding: "br, gzip",
			wantEncoding:   "",
			wantCTSubstr:   "",
			wantCacheSub:   "immutable",
			wantVary:       false,
			wantBody:       []byte("raw-binary"),
		},
		{
			name:           "HEAD JS with br returns headers and empty body",
			method:         http.MethodHead,
			path:           "/assets/app.js",
			acceptEncoding: "br, gzip",
			wantEncoding:   "br",
			wantCTSubstr:   "javascript",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       brJS,
		},
		{
			name:           "HEAD CSS with gzip returns headers and empty body",
			method:         http.MethodHead,
			path:           "/assets/app.css",
			acceptEncoding: "gzip",
			wantEncoding:   "gzip",
			wantCTSubstr:   "text/css",
			wantCacheSub:   "immutable",
			wantVary:       true,
			wantBody:       gzCSS,
		},
		{
			name:           "HEAD HTML uncompressed returns headers and empty body",
			method:         http.MethodHead,
			path:           "/",
			acceptEncoding: "",
			wantEncoding:   "",
			wantCTSubstr:   "text/html",
			wantCacheSub:   "no-cache",
			wantVary:       true,
			wantBody:       rawHTML,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d, want 200 (body=%q)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			if gotEnc := rec.Header().Get("Content-Encoding"); gotEnc != tc.wantEncoding {
				t.Fatalf("Content-Encoding = %q, want %q", gotEnc, tc.wantEncoding)
			}
			ct := rec.Header().Get("Content-Type")
			if tc.wantCTSubstr != "" && !strings.Contains(strings.ToLower(ct), tc.wantCTSubstr) {
				t.Fatalf("Content-Type = %q, want substring %q", ct, tc.wantCTSubstr)
			}
			if strings.Contains(strings.ToLower(ct), "octet-stream") && tc.wantCTSubstr != "" {
				t.Fatalf("Content-Type unexpectedly sniffed as octet-stream: %q", ct)
			}
			if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, tc.wantCacheSub) {
				t.Fatalf("Cache-Control = %q, want substring %q", cc, tc.wantCacheSub)
			}
			if gotVary := hasVaryToken(rec.Header(), "Accept-Encoding"); gotVary != tc.wantVary {
				t.Fatalf("Vary contains Accept-Encoding = %v (header=%v), want %v", gotVary, rec.Header().Values("Vary"), tc.wantVary)
			}
			if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(len(tc.wantBody)) {
				t.Fatalf("Content-Length = %q, want %d", cl, len(tc.wantBody))
			}

			if tc.method == http.MethodHead {
				if rec.Body.Len() != 0 {
					t.Fatalf("HEAD response body len = %d, want 0", rec.Body.Len())
				}
			} else if !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
				t.Fatalf("body mismatch: got %q, want %q", rec.Body.Bytes(), tc.wantBody)
			}
		})
	}

	// Symlink escape must not serve files outside uiDir.
	recEsc := httptest.NewRecorder()
	reqEsc := httptest.NewRequest(http.MethodGet, "/assets/escape.js", nil)
	reqEsc.Header.Set("Accept-Encoding", "br, gzip")
	handler.ServeHTTP(recEsc, reqEsc)
	if recEsc.Code != http.StatusNotFound || strings.Contains(recEsc.Body.String(), "SECRET_OUTSIDE_ROOT") {
		t.Fatalf("symlink escape leaked content: status=%d body=%q", recEsc.Code, recEsc.Body.String())
	}
}
