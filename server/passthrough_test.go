package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/state"
)

func TestPassthroughRouter_ValidationFailClosed(t *testing.T) {
	t.Run("rejects empty or non-slash path prefix", func(t *testing.T) {
		_, err := newPassthroughRouter([]config.PassthroughRouteConfig{
			{PathPrefix: "no-leading-slash", TargetURL: "https://example.com"},
		})
		require.Error(t, err)
	})

	t.Run("rejects duplicate normalized prefixes", func(t *testing.T) {
		_, err := newPassthroughRouter([]config.PassthroughRouteConfig{
			{PathPrefix: "/proxy/api/", TargetURL: "https://example.com"},
			{PathPrefix: "/proxy/api", TargetURL: "https://example.com"},
		})
		require.Error(t, err)
	})

	t.Run("blocks private loopback URL when AllowPrivateNetworks is false", func(t *testing.T) {
		_, err := newPassthroughRouter([]config.PassthroughRouteConfig{
			{PathPrefix: "/internal", TargetURL: "http://127.0.0.1:9999", AllowPrivateNetworks: false},
		})
		require.Error(t, err)
	})

	t.Run("rejects invalid timeout and CRLF headers", func(t *testing.T) {
		_, err := newPassthroughRouter([]config.PassthroughRouteConfig{
			{PathPrefix: "/bad-to", TargetURL: "https://example.com", Timeout: "-5s"},
		})
		require.Error(t, err)

		_, err = newPassthroughRouter([]config.PassthroughRouteConfig{
			{PathPrefix: "/bad-hdr", TargetURL: "https://example.com", ExtraHeaders: map[string]string{"X-Test": "ok\r\nInjected: 1"}},
		})
		require.Error(t, err)
	})
}

func TestHandlePassthrough_AuthStripInjectPrefixBillingAndAlerting(t *testing.T) {
	var (
		capturedMu      sync.Mutex
		capturedPath    string
		capturedQuery   string
		capturedHeaders http.Header
		capturedBody    string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capturedMu.Lock()
		capturedPath = r.URL.Path
		capturedQuery = r.URL.RawQuery
		capturedHeaders = r.Header.Clone()
		capturedBody = string(body)
		capturedMu.Unlock()

		if strings.Contains(r.URL.Path, "/fail400") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad upstream parameter"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/echo-cost") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"model":"sys-v1","usage":{"cost":0.042,"input_tokens":100,"output_tokens":50}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "keep-alive, X-Custom-Hop")
		w.Header().Set("X-Custom-Hop", "must-strip")
		w.Header().Set("X-Upstream-Echo", "kept")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	var (
		cbMu       sync.Mutex
		cbPayloads []map[string]any
	)
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		cbMu.Lock()
		cbPayloads = append(cbPayloads, p)
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer billingSrv.Close()

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
		OgemApiKey:      "caller-secret",
		FileStorageDir:  t.TempDir(),
		UsageCallback: &billing.CallbackConfig{
			Enabled:              true,
			URL:                  billingSrv.URL,
			APIKey:               "billing-key",
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{},
		},
		Alerting: &alerting.Config{
			Enabled:          true,
			CreditExhaustion: true,
			Burst4xx: alerting.Burst4xxConfig{
				Enabled:            true,
				Window:             time.Minute,
				MinDistinctCallers: 2,
			},
			FailureEpisode: alerting.FailureEpisodeConfig{
				Enabled: true,
			},
		},
		PassthroughRoutes: []config.PassthroughRouteConfig{
			{
				Name:                 "systemone-fixed",
				PathPrefix:           "/typesafe/v1/systemone/",
				TargetURL:            upstream.URL + "/backend?static=1",
				StripPrefix:          true,
				APIKey:               "upstream-token-1",
				APIKeyHeader:         "Authorization",
				ExtraHeaders:         map[string]string{"X-Service-Env": "prod"},
				AllowedMethods:       []string{"POST", "GET"},
				AllowPrivateNetworks: true,
				CostPerRequest:       0.015,
			},
			{ //nolint:gosec // synthetic test fixture key
				Name:                 "systemone-dynamic",
				PathPrefix:           "/typesafe/v1/systemone/dynamic",
				TargetURL:            upstream.URL,
				StripPrefix:          true,
				APIKey:               "upstream-token-2",
				APIKeyHeader:         "X-Custom-Key",
				AllowPrivateNetworks: true,
				CostPerRequest:       0,
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	handler := proxy.WrapHTTPHandler(proxy.HandleAuthentication(proxy.HandlePassthrough))

	t.Run("strips inbound auth, injects upstream auth, strips prefix, merges query, and bills fixed cost", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/typesafe/v1/systemone/run?foo=bar", strings.NewReader(`{"hello":"world"}`))
		req.Header.Set("Authorization", "Bearer caller-secret")
		req.Header.Set("API-KEY", "leaked-api-key")
		req.Header.Set("Cookie", "session=secret-cookie")
		req.Header.Set("X-Api-Key", "leaked-key")
		req.Header.Set("X-Litellm-Api-Key", "leaked-litellm")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ogem-Usage-Metadata", `{"projectId":"proj-1"}`)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "kept", rec.Header().Get("X-Upstream-Echo"))
		assert.Empty(t, rec.Header().Get("X-Custom-Hop"))
		assert.JSONEq(t, `{"ok":true}`, rec.Body.String())

		capturedMu.Lock()
		assert.Equal(t, "/backend/run", capturedPath)
		assert.Equal(t, "static=1&foo=bar", capturedQuery)
		assert.Equal(t, "Bearer upstream-token-1", capturedHeaders.Get("Authorization"))
		assert.Equal(t, "prod", capturedHeaders.Get("X-Service-Env"))
		assert.Empty(t, capturedHeaders.Get("Api-Key"))
		assert.Empty(t, capturedHeaders.Get("X-Api-Key"))
		assert.Empty(t, capturedHeaders.Get("X-Litellm-Api-Key"))
		assert.Empty(t, capturedHeaders.Get("Cookie"))
		assert.Equal(t, `{"hello":"world"}`, capturedBody)
		capturedMu.Unlock()

		require.Eventually(t, func() bool {
			cbMu.Lock()
			defer cbMu.Unlock()
			return len(cbPayloads) >= 1
		}, 2*time.Second, 10*time.Millisecond)

		cbMu.Lock()
		assert.InDelta(t, 0.015, cbPayloads[0]["cost"], 1e-9)
		assert.Equal(t, "proj-1", cbPayloads[0]["projectId"])
		cbMu.Unlock()
	})

	t.Run("longest prefix wins and extracts upstream echoed usage.cost when CostPerRequest is 0", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/typesafe/v1/systemone/dynamic/echo-cost", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer caller-secret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		capturedMu.Lock()
		assert.Equal(t, "/echo-cost", capturedPath)
		assert.Equal(t, "upstream-token-2", capturedHeaders.Get("X-Custom-Key"))
		assert.Empty(t, capturedHeaders.Get("Authorization"))
		capturedMu.Unlock()

		require.Eventually(t, func() bool {
			cbMu.Lock()
			defer cbMu.Unlock()
			return len(cbPayloads) >= 2
		}, 2*time.Second, 10*time.Millisecond)

		cbMu.Lock()
		last := cbPayloads[len(cbPayloads)-1]
		assert.InDelta(t, 0.042, last["cost"], 1e-9)
		attrs, _ := last["attributes"].(map[string]any)
		assert.Equal(t, "sys-v1", attrs["model"])
		cbMu.Unlock()
	})

	t.Run("enforces AllowedMethods with 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/typesafe/v1/systemone/run", nil)
		req.Header.Set("Authorization", "Bearer caller-secret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("feeds multi-caller 4xx burst into AlertMonitor", func(t *testing.T) {
		for _, projID := range []string{"caller-a", "caller-b"} {
			req := httptest.NewRequest(http.MethodPost, "/typesafe/v1/systemone/fail400", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer caller-secret")
			req.Header.Set("X-Ogem-Caller-ID", projID)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code)
		}

		snap := proxy.AlertMonitor().Status()
		require.NotEmpty(t, snap.RecentAlerts)
		assert.Equal(t, alerting.AlertKindPassthrough4xxBurst, snap.RecentAlerts[0].Kind)
	})
}

func TestHandlePassthrough_RetryOnStaleDisconnect(t *testing.T) {
	// Raw TCP listener that abruptly closes the very first connection without writing headers
	// (simulating a stale keep-alive EOF) and responds 200 OK on the retry connection.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	var attempts atomic.Int32
	var receivedBody atomic.Value
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			n := attempts.Add(1)
			go func(c net.Conn, attempt int32) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, parseErr := http.ReadRequest(br)
				if parseErr != nil {
					return
				}
				body, _ := io.ReadAll(req.Body)
				_ = req.Body.Close()
				if attempt == 1 {
					// Abrupt close before response headers -> EOF on client.Do!
					return
				}
				receivedBody.Store(string(body))
				resp := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 13\r\nConnection: close\r\n\r\n{\"retried\":1}"
				_, _ = io.WriteString(c, resp)
			}(conn, n)
		}
	}()

	targetURL := "http://" + ln.Addr().String()

	t.Run("retries once when RetryOnDisconnect defaults to true", func(t *testing.T) {
		attempts.Store(0)
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{
			CallerIDHeaders:      []string{"X-Ogem-Caller-ID"},
			AllowUnauthenticated: true,
			FileStorageDir:       t.TempDir(),
			PassthroughRoutes: []config.PassthroughRouteConfig{
				{
					Name:                 "flaky-keepalive",
					PathPrefix:           "/retry-test",
					TargetURL:            targetURL,
					StripPrefix:          true,
					AllowPrivateNetworks: true,
				},
			},
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		req := httptest.NewRequest(http.MethodPost, "/retry-test/exec", bytes.NewBufferString(`{"payload":"preserved"}`))
		rec := httptest.NewRecorder()
		proxy.HandlePassthrough(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"retried":1}`, rec.Body.String())
		assert.Equal(t, int32(2), attempts.Load())
		assert.Equal(t, `{"payload":"preserved"}`, receivedBody.Load())
	})

	t.Run("does not retry when RetryOnDisconnect is explicitly false", func(t *testing.T) {
		attempts.Store(0)
		falseVal := false
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{
			CallerIDHeaders:      []string{"X-Ogem-Caller-ID"},
			AllowUnauthenticated: true,
			FileStorageDir:       t.TempDir(),
			PassthroughRoutes: []config.PassthroughRouteConfig{
				{
					Name:                 "no-retry",
					PathPrefix:           "/no-retry",
					TargetURL:            targetURL,
					StripPrefix:          true,
					RetryOnDisconnect:    &falseVal,
					AllowPrivateNetworks: true,
				},
			},
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		req := httptest.NewRequest(http.MethodPost, "/no-retry/exec", bytes.NewBufferString(`{"payload":"once"}`))
		rec := httptest.NewRecorder()
		proxy.HandlePassthrough(rec, req)

		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.Equal(t, int32(1), attempts.Load())
	})
}
