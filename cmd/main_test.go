package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/protocol"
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
		EnableMetrics:     true,
		AllowedOrigins:    allowedOrigins,
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
							{Name: "gpt-6-luna", MaxRequestsPerMinute: 12000},
						},
					},
				},
			},
		},
	}
	vkm := auth.NewMemoryManager()
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, vkm, logger)
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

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
		{http.MethodGet, "/admin/api/stats", ""},
		{http.MethodGet, "/admin/api/keys", ""},
		{http.MethodPost, "/admin/api/keys/create", `{}`},
		{http.MethodDelete, "/admin/api/keys/delete?key=k1", ""},
		{http.MethodPost, "/admin/api/reload", ""},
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

	reqStats := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil)
	reqStats.Header.Set("Authorization", "Bearer master-secret")
	wStats := httptest.NewRecorder()
	handler.ServeHTTP(wStats, reqStats)
	assert.Equal(t, http.StatusOK, wStats.Code)

	reqRouting := httptest.NewRequest(http.MethodGet, "/v1/routing/stats", nil)
	reqRouting.Header.Set("Authorization", "Bearer master-secret")
	wRouting := httptest.NewRecorder()
	handler.ServeHTTP(wRouting, reqRouting)
	assert.Equal(t, http.StatusOK, wRouting.Code)
}

func TestBuildHandler_CORSPolicy(t *testing.T) {
	t.Run("default empty AllowedOrigins emits no CORS headers anywhere", func(t *testing.T) {
		handler := newTestHandler(t, nil)

		for _, path := range []string{"/v1/cost/estimate", "/v1/files", "/v1/models", "/admin/api/keys", "/v1/routing/stats"} {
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

func TestBuildHandler_LiteLLMParityAndOperationalRoutes(t *testing.T) {
	handler := newTestHandler(t, nil)

	// Operational endpoints are unauthenticated and return security + request-id headers
	for _, path := range []string{"/healthz", "/readyz", "/health", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, "GET %s should succeed", path)
		assert.True(t, strings.HasPrefix(w.Header().Get("X-Request-ID"), "req_"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	}

	// GET /v1/models requires auth, returns Dec 2026 configured models when authenticated
	reqModelsNoAuth := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	wModelsNoAuth := httptest.NewRecorder()
	handler.ServeHTTP(wModelsNoAuth, reqModelsNoAuth)
	assert.Equal(t, http.StatusUnauthorized, wModelsNoAuth.Code)

	reqModels := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqModels.Header.Set("Authorization", "Bearer api-secret")
	wModels := httptest.NewRecorder()
	handler.ServeHTTP(wModels, reqModels)
	require.Equal(t, http.StatusOK, wModels.Code)
	assert.Contains(t, wModels.Body.String(), "gpt-6.2-sol")

	// POST /v1/tokens/count
	reqCount := httptest.NewRequest(http.MethodPost, "/v1/tokens/count", strings.NewReader(`{"model":"gpt-6.2-sol","text":"hello world"}`))
	reqCount.Header.Set("Authorization", "Bearer api-secret")
	wCount := httptest.NewRecorder()
	handler.ServeHTTP(wCount, reqCount)
	require.Equal(t, http.StatusOK, wCount.Code)
	assert.Contains(t, wCount.Body.String(), `"input_tokens"`)
	assert.Contains(t, wCount.Body.String(), `"context_window"`)

	// POST /v1/messages/count_tokens with x-api-key header
	reqAnthCount := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}]}`))
	reqAnthCount.Header.Set("x-api-key", "api-secret")
	wAnthCount := httptest.NewRecorder()
	handler.ServeHTTP(wAnthCount, reqAnthCount)
	require.Equal(t, http.StatusOK, wAnthCount.Code)
	assert.Contains(t, wAnthCount.Body.String(), `"input_tokens"`)

	// Unauthenticated POST /v1/messages returns Anthropic error envelope
	reqAnthUnauth := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	wAnthUnauth := httptest.NewRecorder()
	handler.ServeHTTP(wAnthUnauth, reqAnthUnauth)
	require.Equal(t, http.StatusUnauthorized, wAnthUnauth.Code)
	var anthErr protocol.AnthropicErrorEnvelope
	require.NoError(t, json.NewDecoder(wAnthUnauth.Body).Decode(&anthErr))
	assert.Equal(t, "error", anthErr.Type)
	assert.Equal(t, "authentication_error", anthErr.Error.Type)

	// New data-plane routes require auth (401 when unauthenticated)
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/models/gpt-6.2-sol"},
		{http.MethodPost, "/v1/completions"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/rerank"},
		{http.MethodGet, "/v1/batches"},
		{http.MethodPost, "/v1/batches"},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code, "%s %s must require auth", tc.method, tc.path)
	}
}

func TestGracefulShutdown_DrainsHTTPBeforeProxyAndValkeyShutdown(t *testing.T) {
	logger := zap.NewNop().Sugar()

	var (
		mu         sync.Mutex
		events     []string
		reqStarted = make(chan struct{})
		releaseReq = make(chan struct{})
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-releaseReq
		record("http_handler_done")
		w.WriteHeader(http.StatusOK)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = srv.Serve(ln)
	}()

	// Launch an in-flight request before triggering shutdown.
	clientDone := make(chan int, 1)
	go func() {
		resp, reqErr := http.Get("http://" + ln.Addr().String() + "/slow")
		if reqErr == nil {
			_ = resp.Body.Close()
			clientDone <- resp.StatusCode
		} else {
			clientDone <- 0
		}
	}()
	<-reqStarted

	pingCtx, pingCancel := context.WithCancel(context.Background())
	var pingWG sync.WaitGroup
	pingWG.Add(1)
	go func() {
		defer pingWG.Done()
		<-pingCtx.Done()
		record("ping_stopped")
	}()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		gracefulShutdown(
			srv,
			5*time.Second,
			pingCancel,
			&pingWG,
			func() { record("proxy_shutdown") },
			func() { record("valkey_closed") },
			logger,
		)
	}()

	// Release in-flight HTTP handler slightly after Shutdown begins; it MUST complete cleanly before teardown!
	time.Sleep(30 * time.Millisecond)
	close(releaseReq)

	require.Equal(t, http.StatusOK, <-clientDone)
	<-shutdownDone

	assert.Equal(t, []string{
		"http_handler_done",
		"ping_stopped",
		"proxy_shutdown",
		"valkey_closed",
	}, events)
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
