package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

func newTestHandler(t *testing.T, allowedOrigins []string) http.Handler {
	t.Helper()
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		RetryInterval:     "1m",
		PingInterval:      "1h",
		Port:              8080,
		FileStorageDir:    t.TempDir(),
		OgemApiKey:        "api-secret",
		MasterApiKey:      "master-secret",
		EnableVirtualKeys: true,
		AllowedOrigins:    allowedOrigins,
	}
	vkm := auth.NewMemoryManager()
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, vkm, logger)
	require.NoError(t, err)

	return buildHandler(proxy, cfg)
}

func TestBuildHandler_ControlPlaneRequiresMasterKey(t *testing.T) {
	handler := newTestHandler(t, nil)

	controlEndpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin", ""},
		{http.MethodGet, "/admin/api/keys", ""},
		{http.MethodPost, "/admin/api/keys/create", `{}`},
		{http.MethodDelete, "/admin/api/keys/delete?key=k1", ""},
		{http.MethodGet, "/v1/keys", ""},
		{http.MethodPost, "/v1/keys", `{"name":"test"}`},
		{http.MethodDelete, "/v1/keys/k1", ""},
		{http.MethodGet, "/v1/routing/stats", ""},
		{http.MethodGet, "/v1/routing/health", ""},
		{http.MethodPatch, "/v1/routing/config", `{"strategy":"cost"}`},
		{http.MethodPost, "/v1/routing/circuit-breakers/openai/us-east-1/reset", ""},
	}

	for _, ep := range controlEndpoints {
		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
		wNoAuth := httptest.NewRecorder()
		handler.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code, "%s %s must reject unauthenticated", ep.method, ep.path)

		// Wrong key (even OgemApiKey, not MasterApiKey) -> 403
		reqWrong := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
		reqWrong.Header.Set("Authorization", "Bearer api-secret")
		wWrong := httptest.NewRecorder()
		handler.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code, "%s %s must reject non-master key", ep.method, ep.path)
	}

	// Valid master key reaches admin & routing endpoints
	reqAdmin := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
	reqAdmin.Header.Set("Authorization", "Bearer master-secret")
	wAdmin := httptest.NewRecorder()
	handler.ServeHTTP(wAdmin, reqAdmin)
	assert.Equal(t, http.StatusOK, wAdmin.Code)

	reqRouting := httptest.NewRequest(http.MethodGet, "/v1/routing/stats", nil)
	reqRouting.Header.Set("Authorization", "Bearer master-secret")
	wRouting := httptest.NewRecorder()
	handler.ServeHTTP(wRouting, reqRouting)
	assert.Equal(t, http.StatusOK, wRouting.Code)
}

func TestBuildHandler_CORSPolicy(t *testing.T) {
	t.Run("default empty AllowedOrigins emits no CORS headers anywhere", func(t *testing.T) {
		handler := newTestHandler(t, nil)

		for _, path := range []string{"/v1/cost/estimate", "/v1/files", "/admin/api/keys", "/v1/routing/stats"} {
			req := httptest.NewRequest(http.MethodOptions, path, nil)
			req.Header.Set("Origin", "https://evil.example")
			req.Header.Set("Access-Control-Request-Method", "GET")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"), "path %s must not emit wildcard CORS", path)
		}
	})

	t.Run("explicit AllowedOrigins applies only to data-plane routes and never control-plane", func(t *testing.T) {
		handler := newTestHandler(t, []string{"https://trusted.example"})

		// Trusted origin on data-plane -> allowed
		reqAPI := httptest.NewRequest(http.MethodOptions, "/v1/files", nil)
		reqAPI.Header.Set("Origin", "https://trusted.example")
		reqAPI.Header.Set("Access-Control-Request-Method", "GET")
		wAPI := httptest.NewRecorder()
		handler.ServeHTTP(wAPI, reqAPI)
		assert.Equal(t, "https://trusted.example", wAPI.Header().Get("Access-Control-Allow-Origin"))

		// Untrusted origin on data-plane -> denied
		reqEvil := httptest.NewRequest(http.MethodOptions, "/v1/files", nil)
		reqEvil.Header.Set("Origin", "https://evil.example")
		reqEvil.Header.Set("Access-Control-Request-Method", "GET")
		wEvil := httptest.NewRecorder()
		handler.ServeHTTP(wEvil, reqEvil)
		assert.Empty(t, wEvil.Header().Get("Access-Control-Allow-Origin"))

		// Even trusted origin on control-plane (/admin/*, /v1/keys, /v1/routing/*) -> NO CORS headers
		for _, path := range []string{"/admin/api/keys", "/v1/keys", "/v1/routing/stats"} {
			reqCtrl := httptest.NewRequest(http.MethodOptions, path, nil)
			reqCtrl.Header.Set("Origin", "https://trusted.example")
			reqCtrl.Header.Set("Access-Control-Request-Method", "GET")
			wCtrl := httptest.NewRecorder()
			handler.ServeHTTP(wCtrl, reqCtrl)
			assert.Empty(t, wCtrl.Header().Get("Access-Control-Allow-Origin"), "control path %s must never emit CORS headers", path)
		}
	})
}

func TestSetupServer_SlowlorisProtections(t *testing.T) {
	handler := http.NewServeMux()
	srv := setupServer(8080, handler)
	require.NotNil(t, srv)
	assert.Equal(t, ":8080", srv.Addr)
	assert.Equal(t, handler, srv.Handler)
	assert.Greater(t, srv.ReadHeaderTimeout, time.Duration(0))
	assert.Greater(t, srv.IdleTimeout, time.Duration(0))
	assert.Greater(t, srv.MaxHeaderBytes, 0)
}
