package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/extension"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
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
		OpenAiApiKey:      "test-openai-key",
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

		for _, path := range []string{"/v1/cost/estimate", "/v1/files", "/v1/models", "/v1/providers", "/admin/api/keys", "/v1/routing/stats"} {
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

	// GET /v1/providers requires auth, returns full 137-provider catalog, supports filters, rejects POST with 405
	reqProvidersNoAuth := httptest.NewRequest(http.MethodGet, "/v1/providers", nil)
	wProvidersNoAuth := httptest.NewRecorder()
	handler.ServeHTTP(wProvidersNoAuth, reqProvidersNoAuth)
	assert.Equal(t, http.StatusUnauthorized, wProvidersNoAuth.Code)

	reqProviders := httptest.NewRequest(http.MethodGet, "/v1/providers", nil)
	reqProviders.Header.Set("Authorization", "Bearer api-secret")
	wProviders := httptest.NewRecorder()
	handler.ServeHTTP(wProviders, reqProviders)
	require.Equal(t, http.StatusOK, wProviders.Code)
	var provResp server.ProviderListResponse
	require.NoError(t, json.Unmarshal(wProviders.Body.Bytes(), &provResp))
	assert.Equal(t, "list", provResp.Object)
	assert.Equal(t, 137, provResp.Total)
	assert.Equal(t, 17, provResp.NativeCount)
	assert.Equal(t, 120, provResp.PresetCount)
	assert.NotContains(t, wProviders.Body.String(), "api-secret")

	reqProvidersCfg := httptest.NewRequest(http.MethodGet, "/v1/providers?configured=true", nil)
	reqProvidersCfg.Header.Set("Authorization", "Bearer api-secret")
	wProvidersCfg := httptest.NewRecorder()
	handler.ServeHTTP(wProvidersCfg, reqProvidersCfg)
	require.Equal(t, http.StatusOK, wProvidersCfg.Code)
	var provCfgResp server.ProviderListResponse
	require.NoError(t, json.Unmarshal(wProvidersCfg.Body.Bytes(), &provCfgResp))
	require.Len(t, provCfgResp.Data, 1)
	assert.Equal(t, "openai", provCfgResp.Data[0].Name)
	assert.True(t, provCfgResp.Data[0].Configured)

	reqProvidersPost := httptest.NewRequest(http.MethodPost, "/v1/providers", nil)
	reqProvidersPost.Header.Set("Authorization", "Bearer api-secret")
	wProvidersPost := httptest.NewRecorder()
	handler.ServeHTTP(wProvidersPost, reqProvidersPost)
	assert.Equal(t, http.StatusMethodNotAllowed, wProvidersPost.Code)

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

func newFullTestHandler(t *testing.T, allowedOrigins []string) http.Handler {
	t.Helper()
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(2 * 1024 * 1024)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		RetryInterval:     "1m",
		PingInterval:      "0",
		Port:              8080,
		FileStorageDir:    t.TempDir(),
		OgemApiKey:        "api-secret",
		MasterApiKey:      "master-secret",
		OpenAiApiKey:      "test-openai-key",
		EnableVirtualKeys: true,
		EnableMetrics:     true,
		EnableCache:       true,
		EnableCacheAPI:    true,
		EnableTenancyAPI:  true,
		EnableOTelTracing: true,
		OTelServiceName:   "ogem-cmd-test",
		AllowedOrigins:    allowedOrigins,
		Providers: ogem.ProvidersStatus{
			"claude": {
				Regions: map[string]*ogem.RegionStatus{
					"claude": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
		},
	}
	traceShutdown := initTracing(context.Background(), cfg, logger)
	t.Cleanup(func() { shutdownTracing(traceShutdown, 2*time.Second, logger) })

	vkm := auth.NewMemoryManager()
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, vkm, logger)
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	return buildHandler(proxy, cfg)
}

func TestBuildHandler_NewGatewayRoutesTracingAndControlPlanes(t *testing.T) {
	handler := newFullTestHandler(t, []string{"https://app.example"})

	// 1. OTel TracingMiddleware extracts inbound traceparent and echoes traceparent + X-Trace-ID
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	tpReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	tpReq.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	tpRec := httptest.NewRecorder()
	handler.ServeHTTP(tpRec, tpReq)
	require.Equal(t, http.StatusOK, tpRec.Code)
	assert.Equal(t, traceID, tpRec.Header().Get("X-Trace-ID"))
	assert.Contains(t, tpRec.Header().Get("traceparent"), traceID)

	// 2. Tenancy & Cache control-plane routes: require master key AND emit ZERO CORS headers
	for _, ep := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/tenants"},
		{http.MethodGet, "/tenants/stats"},
		{http.MethodGet, "/cache/stats"},
	} {
		// Unauthenticated -> 401
		wUnauth := httptest.NewRecorder()
		handler.ServeHTTP(wUnauth, httptest.NewRequest(ep.method, ep.path, nil))
		assert.Equal(t, http.StatusUnauthorized, wUnauth.Code, "%s %s", ep.method, ep.path)

		// Data-plane API key -> 403
		reqWrong := httptest.NewRequest(ep.method, ep.path, nil)
		reqWrong.Header.Set("Authorization", "Bearer api-secret")
		wWrong := httptest.NewRecorder()
		handler.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code, "%s %s", ep.method, ep.path)

		// Master key -> 200
		reqOK := httptest.NewRequest(ep.method, ep.path, nil)
		reqOK.Header.Set("Authorization", "Bearer master-secret")
		reqOK.Header.Set("Origin", "https://app.example")
		wOK := httptest.NewRecorder()
		handler.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code, "%s %s", ep.method, ep.path)
		assert.Empty(t, wOK.Header().Get("Access-Control-Allow-Origin"), "control path %s must never emit CORS", ep.path)
	}

	// 3. New data-plane routes: auth key info, generation, responses GET/DELETE/405, images/edits,
	//    Gemini v1beta (x-goog-api-key & ?key=), MCP, and Realtime
	authKeyReq := httptest.NewRequest(http.MethodGet, "/v1/auth/key", nil)
	authKeyReq.Header.Set("Authorization", "Bearer api-secret")
	authKeyRec := httptest.NewRecorder()
	handler.ServeHTTP(authKeyRec, authKeyReq)
	assert.Equal(t, http.StatusOK, authKeyRec.Code)
	assert.NotContains(t, authKeyRec.Body.String(), "api-secret")

	genReq := httptest.NewRequest(http.MethodGet, "/v1/generation?id=missing", nil)
	genReq.Header.Set("Authorization", "Bearer api-secret")
	genRec := httptest.NewRecorder()
	handler.ServeHTTP(genRec, genReq)
	assert.Equal(t, http.StatusNotFound, genRec.Code)

	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/v1/responses/resp_missing", http.StatusNotFound},
		{http.MethodDelete, "/v1/responses/resp_missing", http.StatusNotFound},
		{http.MethodPut, "/v1/responses/resp_missing", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/images/edits", http.StatusBadRequest},
		{http.MethodPost, "/v1/mcp", http.StatusServiceUnavailable},
		{http.MethodGet, "/v1/mcp/tools", http.StatusServiceUnavailable},
		{http.MethodGet, "/v1/realtime?model=gpt-6.2-sol", http.StatusServiceUnavailable},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer api-secret")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, tc.want, w.Code, "%s %s", tc.method, tc.path)
	}

	// Gemini v1beta inbound routes via x-goog-api-key & ?key=
	gemListReq := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	gemListReq.Header.Set("x-goog-api-key", "api-secret")
	gemListRec := httptest.NewRecorder()
	handler.ServeHTTP(gemListRec, gemListReq)
	require.Equal(t, http.StatusOK, gemListRec.Code)
	assert.Contains(t, gemListRec.Body.String(), "models/gpt-6.2-sol")

	gemCountReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:countTokens?key=api-secret",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello gemini"}]}]}`))
	gemCountRec := httptest.NewRecorder()
	handler.ServeHTTP(gemCountRec, gemCountReq)
	require.Equal(t, http.StatusOK, gemCountRec.Code)
	assert.Contains(t, gemCountRec.Body.String(), `"totalTokens"`)

	// 4. Method dispatch & 405 Method Not Allowed across files, fine_tuning, batches, and keys muxes
	methodCases := []struct {
		method string
		path   string
		key    string
		want   int
	}{
		{http.MethodGet, "/v1/files", "api-secret", http.StatusOK},
		{http.MethodPost, "/v1/files", "api-secret", http.StatusBadRequest},
		{http.MethodPut, "/v1/files", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/files/file-missing", "api-secret", http.StatusNotFound},
		{http.MethodDelete, "/v1/files/file-missing", "api-secret", http.StatusNotFound},
		{http.MethodPatch, "/v1/files/file-missing", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/files/file-missing/content", "api-secret", http.StatusNotFound},
		{http.MethodPost, "/v1/files/file-missing/content", "api-secret", http.StatusMethodNotAllowed},

		{http.MethodGet, "/v1/fine_tuning/jobs", "api-secret", http.StatusServiceUnavailable},
		{http.MethodPost, "/v1/fine_tuning/jobs", "api-secret", http.StatusBadRequest},
		{http.MethodDelete, "/v1/fine_tuning/jobs", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/fine_tuning/jobs/ft-missing", "api-secret", http.StatusNotFound},
		{http.MethodDelete, "/v1/fine_tuning/jobs/ft-missing", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/fine_tuning/jobs/ft-missing/cancel", "api-secret", http.StatusNotFound},
		{http.MethodGet, "/v1/fine_tuning/jobs/ft-missing/cancel", "api-secret", http.StatusMethodNotAllowed},

		{http.MethodGet, "/v1/batches", "api-secret", http.StatusServiceUnavailable},
		{http.MethodPost, "/v1/batches", "api-secret", http.StatusBadRequest},
		{http.MethodDelete, "/v1/batches", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/batches/batch-missing", "api-secret", http.StatusServiceUnavailable},
		{http.MethodDelete, "/v1/batches/batch-missing", "api-secret", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/batches/batch-missing/cancel", "api-secret", http.StatusServiceUnavailable},
		{http.MethodGet, "/v1/batches/batch-missing/cancel", "api-secret", http.StatusMethodNotAllowed},

		{http.MethodGet, "/v1/keys", "master-secret", http.StatusOK},
		{http.MethodPost, "/v1/keys", "master-secret", http.StatusBadRequest},
		{http.MethodPut, "/v1/keys", "master-secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/keys/k-missing", "master-secret", http.StatusNotFound},
		{http.MethodDelete, "/v1/keys/k-missing", "master-secret", http.StatusInternalServerError},
		{http.MethodPatch, "/v1/keys/k-missing", "master-secret", http.StatusBadRequest},
		{http.MethodPost, "/v1/keys/k-missing", "master-secret", http.StatusMethodNotAllowed},
	}
	for _, tc := range methodCases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, tc.want, w.Code, "%s %s", tc.method, tc.path)
	}
}

func TestLifecycleHelpers_TracingRuntimePingSignalsAndRun(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// 1. parseShutdownTimeout
	assert.Equal(t, defaultShutdownTimeout, parseShutdownTimeout(""))
	assert.Equal(t, defaultShutdownTimeout, parseShutdownTimeout("not-a-duration"))
	assert.Equal(t, defaultShutdownTimeout, parseShutdownTimeout("-5s"))
	assert.Equal(t, 12*time.Second, parseShutdownTimeout("12s"))

	// 2. initTracing & shutdownTracing
	assert.Nil(t, initTracing(context.Background(), nil, logger))
	assert.Nil(t, initTracing(context.Background(), &config.Config{EnableOTelTracing: false}, logger))
	shutdownTracing(nil, 0, logger)

	fn := initTracing(context.Background(), &config.Config{
		EnableOTelTracing: true,
		OTelServiceName:   "ogem-unit",
	}, logger)
	require.NotNil(t, fn)
	shutdownTracing(fn, 0, logger)

	// Error branch of shutdownTracing
	shutdownTracing(func(context.Context) error { return errors.New("flush failed") }, time.Second, logger)

	// 3. setupStateManager (memory + unreachable Valkey error)
	sm, memCleanup, valkeyClose, err := setupStateManager("")
	require.NoError(t, err)
	require.NotNil(t, sm)
	assert.Nil(t, valkeyClose)
	memCleanup()

	smBad, memBad, valkeyBad, err := setupStateManager("127.0.0.1:1")
	assert.Error(t, err)
	assert.Nil(t, smBad)
	assert.Nil(t, memBad)
	assert.Nil(t, valkeyBad)

	// 4. setupProxyRuntime + startPingWorker + handleSignals (SIGHUP reload + SIGTERM shutdown)
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
port: 0
retry_interval: "1m"
ping_interval: "15ms"
ogem_api_key: "test-key"
enable_virtual_keys: true
`), 0o600))

	cfg, err := config.LoadConfig(cfgPath, logger)
	require.NoError(t, err)
	cfg.FileStorageDir = tmpDir

	proxy, vClose, err := setupProxyRuntime(cfgPath, cfg, logger)
	require.NoError(t, err)
	require.NotNil(t, proxy)
	assert.Nil(t, vClose)

	// startPingWorker with nil proxy, disabled ping, and active ping
	var wg sync.WaitGroup
	startPingWorker(context.Background(), &wg, nil, logger)

	pingCtx, pingCancel := context.WithCancel(context.Background())
	startPingWorker(pingCtx, &wg, proxy, logger)
	time.Sleep(25 * time.Millisecond)

	// handleSignals processes SIGHUP (reload) then SIGTERM (graceful shutdown)
	sigCh := make(chan os.Signal, 2)
	sigCh <- syscall.SIGHUP
	sigCh <- syscall.SIGTERM
	var valkeyClosed bool
	handleSignals(sigCh, nil, 2*time.Second, pingCancel, &wg, proxy, func() { valkeyClosed = true }, logger)
	assert.True(t, valkeyClosed)

	// setupProxyRuntime error paths (unreachable Valkey, unwritable key store, bad retry_interval)
	_, _, err = setupProxyRuntime(cfgPath, &config.Config{ValkeyEndpoint: "127.0.0.1:1"}, logger)
	assert.Error(t, err)

	_, _, err = setupProxyRuntime(cfgPath, &config.Config{
		EnableVirtualKeys: true,
		KeyStorePath:      tmpDir, // directory path fails file key store creation
	}, logger)
	assert.Error(t, err)

	_, _, err = setupProxyRuntime(cfgPath, &config.Config{RetryInterval: "bad-dur"}, logger)
	assert.Error(t, err)

	// 5. run() / runServe() error paths: missing config file, bad runtime config, and port bind failure cleanup
	err = runServe(serveOptions{ConfigPath: filepath.Join(tmpDir, "does-not-exist.yaml")}, logger)
	assert.Error(t, err)

	badRuntimeCfg := filepath.Join(tmpDir, "bad-runtime.yaml")
	require.NoError(t, os.WriteFile(badRuntimeCfg, []byte(`
port: 0
retry_interval: "bad-dur"
`), 0o600))
	err = runServe(serveOptions{ConfigPath: badRuntimeCfg}, logger)
	assert.Error(t, err)

	badPortCfg := filepath.Join(tmpDir, "bad-port.yaml")
	require.NoError(t, os.WriteFile(badPortCfg, []byte(`
port: -1
retry_interval: "1m"
ping_interval: "0"
ogem_api_key: "test-key"
`), 0o600))
	err = runServe(serveOptions{ConfigPath: badPortCfg}, logger)
	assert.Error(t, err)
}

func TestBuildHandler_CodexC2CircuitBreakerCacheReloadAndRateLimitedEstimate(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	writeCfg := func(enableCache bool) {
		body := `
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: "` + tmpDir + `"
enable_metrics: true
enable_cache: ` + map[bool]string{true: "true", false: "false"}[enableCache] + `
enable_cache_api: true
enable_rate_limiting: true
rate_limit_rpm: 2
circuit_breaker:
  enabled: true
  failure_threshold: 1
  open_timeout: "1m"
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
            max_requests_per_minute: 6000
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(body), 0o600))
	}
	writeCfg(false)

	t.Setenv("OPEN_GEMINI_API_KEY", "api-secret")
	t.Setenv("MASTER_API_KEY", "master-secret")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	cfg, err := config.LoadConfig(cfgPath, logger)
	require.NoError(t, err)

	proxy, err := server.NewProxyServer(sm, cleanup, cfg, auth.NewMemoryManager(), logger)
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.SetConfigPath(cfgPath)

	handler := buildHandler(proxy, cfg)

	// 1. P1 #18: Routing API shares the EXACT dispatch CircuitBreakerRegistry
	proxy.CircuitBreakers().RecordFailure("openai", "openai")
	wCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodGet, "/v1/routing/circuit-breakers/openai/openai", nil)
	reqCB.Header.Set("Authorization", "Bearer master-secret")
	handler.ServeHTTP(wCB, reqCB)
	require.Equal(t, http.StatusOK, wCB.Code)
	assert.Contains(t, wCB.Body.String(), `"open"`)

	// Resetting via HTTP API clears the EXACT dispatch breaker
	wReset := httptest.NewRecorder()
	reqReset := httptest.NewRequest(http.MethodPost, "/v1/routing/circuit-breakers/openai/openai/reset", nil)
	reqReset.Header.Set("Authorization", "Bearer master-secret")
	handler.ServeHTTP(wReset, reqReset)
	require.Equal(t, http.StatusOK, wReset.Code)
	assert.True(t, proxy.CircuitBreakers().Allow("openai", "openai"))

	// 2. P2 #7: /cache/stats starts 503 when cache disabled, then returns 200 immediately after Reload enables cache
	wCacheBefore := httptest.NewRecorder()
	reqCacheBefore := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
	reqCacheBefore.Header.Set("Authorization", "Bearer master-secret")
	handler.ServeHTTP(wCacheBefore, reqCacheBefore)
	assert.Equal(t, http.StatusServiceUnavailable, wCacheBefore.Code)

	writeCfg(true)
	require.NoError(t, proxy.Reload(context.Background()))

	wCacheAfter := httptest.NewRecorder()
	reqCacheAfter := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
	reqCacheAfter.Header.Set("Authorization", "Bearer master-secret")
	handler.ServeHTTP(wCacheAfter, reqCacheAfter)
	assert.Equal(t, http.StatusOK, wCacheAfter.Code)

	// 3. P1 #16: /v1/cost/estimate is rate-limited by IP
	for i := 0; i < 2; i++ {
		wEst := httptest.NewRecorder()
		reqEst := httptest.NewRequest(http.MethodPost, "/v1/cost/estimate", strings.NewReader(`{"model":"gpt-6.2-sol","input_tokens":10,"output_tokens":5}`))
		reqEst.RemoteAddr = "198.51.100.10:5000"
		handler.ServeHTTP(wEst, reqEst)
		assert.Equal(t, http.StatusOK, wEst.Code)
	}
	wEst429 := httptest.NewRecorder()
	reqEst429 := httptest.NewRequest(http.MethodPost, "/v1/cost/estimate", strings.NewReader(`{"model":"gpt-6.2-sol","input_tokens":10,"output_tokens":5}`))
	reqEst429.RemoteAddr = "198.51.100.10:5000"
	handler.ServeHTTP(wEst429, reqEst429)
	assert.Equal(t, http.StatusTooManyRequests, wEst429.Code)
}

func TestBuildHandler_AppliesTheRegisteredExtensionHandler(t *testing.T) {
	t.Cleanup(func() { extension.Register(extension.Hooks{}) })
	extension.Register(extension.Hooks{Handler: func(next http.Handler, cfg *config.Config) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/host/service.json" {
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}})
	h := buildHandler(&server.ModelProxy{}, &config.Config{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/host/service.json", nil))
	assert.Equal(t, `{"ok":true}`, rec.Body.String())
}

func TestSetupProxyRuntime_UsesSQLKeyManagerWhenDatabaseConfigured(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ogem.db")
	// #nosec G101 -- synthetic test-only key
	cfg := &config.Config{
		Port:              8080,
		MasterApiKey:      "sk-master-sql",
		EnableVirtualKeys: true,
		FileStorageDir:    filepath.Join(dir, "files"),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    dbPath,
		},
	}

	proxy, valkeyClose, err := setupProxyRuntime("", cfg, zap.NewNop().Sugar())
	require.NoError(t, err)
	require.Nil(t, valkeyClose)
	defer proxy.Shutdown()

	require.NotNil(t, proxy.SQLStore())
	_, isSQLMgr := proxy.AuthManager().(*auth.SQLKeyManager)
	assert.True(t, isSQLMgr, "setupProxyRuntime must wire auth.SQLKeyManager on shared SQLStore")
}
