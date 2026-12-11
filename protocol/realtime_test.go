package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func httpToWSURL(raw string) string {
	if strings.HasPrefix(raw, "https://") {
		return "wss://" + strings.TrimPrefix(raw, "https://")
	}
	return "ws://" + strings.TrimPrefix(raw, "http://")
}

func waitForZeroActiveSessions(t *testing.T, proxy *RealtimeProxy) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if proxy.Stats().ActiveSessions == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected ActiveSessions == 0, got %d", proxy.Stats().ActiveSessions)
}

func decodeOpenAIError(t *testing.T, resp *http.Response) OpenAIErrorEnvelope {
	t.Helper()
	var env OpenAIErrorEnvelope
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
	return env
}

func TestRealtimeProxyBidirectionalTextAndBinary(t *testing.T) {
	var (
		gotModel      atomic.Value
		gotAuthHeader atomic.Value
		gotBetaHeader atomic.Value
	)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModel.Store(r.URL.Query().Get("model"))
		gotAuthHeader.Store(r.Header.Get("Authorization"))
		gotBetaHeader.Store(r.Header.Get("OpenAI-Beta"))

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			// Echo back with prefix for text, reversed bytes for binary.
			switch mt {
			case websocket.TextMessage:
				if err := conn.WriteMessage(mt, append([]byte("echo:"), msg...)); err != nil {
					return
				}
			case websocket.BinaryMessage:
				rev := make([]byte, len(msg))
				for i := range msg {
					rev[i] = msg[len(msg)-1-i]
				}
				if err := conn.WriteMessage(mt, rev); err != nil {
					return
				}
			}
		}
	}))
	defer upstreamSrv.Close()

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{
			URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime",
			Headers: http.Header{
				"Authorization": []string{"Bearer upstream-secret"},
				"Upgrade":       []string{"websocket"}, // hop-by-hop should be ignored safely
			},
		}, nil
	}, RealtimeConfig{
		AllowPrivateNetworks: true,
		PingInterval:         50 * time.Millisecond,
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientHeaders := http.Header{
		"Authorization": []string{"Bearer client-secret-must-not-leak"},
		"OpenAI-Beta":   []string{"realtime=v1"},
	}
	clientConn, resp, err := websocket.DefaultDialer.Dial(
		httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-4o-realtime+preview",
		clientHeaders,
	)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	// Verify active session counter while connected (wait briefly for post-Upgrade accounting).
	require.Eventually(t, func() bool {
		return proxy.Stats().ActiveSessions == 1
	}, time.Second, 5*time.Millisecond)

	// Send text frame.
	textPayload := []byte(`{"type":"session.update","session":{"modalities":["text","audio"]}}`)
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, textPayload))

	mt, gotText, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.TextMessage, mt)
	assert.Equal(t, append([]byte("echo:"), textPayload...), gotText)

	// Send binary PCM16 audio frame.
	binaryPayload := []byte{0x01, 0x02, 0x03, 0x04, 0xFE, 0xFF}
	require.NoError(t, clientConn.WriteMessage(websocket.BinaryMessage, binaryPayload))

	mt, gotBin, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.BinaryMessage, mt)
	assert.Equal(t, []byte{0xFF, 0xFE, 0x04, 0x03, 0x02, 0x01}, gotBin)

	// Wait briefly so at least one periodic keepalive ping fires safely.
	time.Sleep(80 * time.Millisecond)

	// Close gracefully from client.
	require.NoError(t, clientConn.WriteMessage(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"),
	))
	_ = clientConn.Close()

	waitForZeroActiveSessions(t, proxy)

	assert.Equal(t, "gpt-4o-realtime preview", gotModel.Load())
	assert.Equal(t, "Bearer upstream-secret", gotAuthHeader.Load())
	// GA handshake by default: untrusted client OpenAI-Beta header is NOT forwarded.
	assert.Equal(t, "", gotBetaHeader.Load())

	stats := proxy.Stats()
	assert.Equal(t, int64(0), stats.ActiveSessions)
	assert.Equal(t, int64(1), stats.TotalSessions)
	assert.Equal(t, int64(2), stats.ClientMessages)
	assert.Equal(t, int64(2), stats.UpstreamMessages)
	expectedBytes := int64(len(textPayload) + len(gotText) + len(binaryPayload) + len(gotBin))
	assert.Equal(t, expectedBytes, stats.BytesRelayed)
	assert.Equal(t, int64(0), stats.Errors)
}

func TestRealtimeProxyModelQueryOverrideAndUsageHook(t *testing.T) {
	gotQuery := make(chan string, 1)
	gotHeader := make(chan string, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery <- r.URL.RawQuery
		gotHeader <- r.Header.Get("X-Upstream-Custom")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// Read one client message, then emit a response.done event with usage + follow-up text frame.
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		doneEvent := `{
			"type": "response.done",
			"response": {
				"id": "resp_rt_1",
				"status": "completed",
				"usage": {
					"input_tokens": 120,
					"output_tokens": 80,
					"total_tokens": 200,
					"input_token_details": {
						"cached_tokens": 30,
						"audio_tokens": 90
					},
					"output_token_details": {
						"audio_tokens": 65
					}
				}
			}
		}`
		_ = conn.WriteMessage(websocket.TextMessage, []byte(doneEvent))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"after.done","ok":true}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer upstreamSrv.Close()

	type capturedUsage struct {
		model string
		usage RealtimeUsage
	}
	usageCh := make(chan capturedUsage, 2)

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		// Upstream URL carries a mismatched model query param and an extra api-version param.
		return RealtimeUpstream{
			URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime?api-version=2025-04-01&model=mismatched-old-model",
			Headers: http.Header{
				"X-Upstream-Custom": []string{"explicit-only"},
			},
		}, nil
	}, RealtimeConfig{
		AllowPrivateNetworks: true,
		UsageHook: func(_ context.Context, model string, usage RealtimeUsage) {
			usageCh <- capturedUsage{model: model, usage: usage}
		},
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	conn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	_, msg1, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(msg1), "response.done")
	_, msg2, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(msg2), "after.done")

	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = conn.Close()

	select {
	case q := <-gotQuery:
		// Requested model MUST overwrite any mismatched model param while preserving other params.
		assert.Contains(t, q, "model=gpt-realtime")
		assert.NotContains(t, q, "mismatched-old-model")
		assert.Contains(t, q, "api-version=2025-04-01")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream request")
	}
	assert.Equal(t, "explicit-only", <-gotHeader)

	select {
	case got := <-usageCh:
		assert.Equal(t, "gpt-realtime", got.model)
		assert.Equal(t, int32(120), got.usage.InputTokens)
		assert.Equal(t, int32(80), got.usage.OutputTokens)
		assert.Equal(t, int32(200), got.usage.TotalTokens)
		assert.Equal(t, int32(30), got.usage.CachedTokens)
		assert.Equal(t, int32(90), got.usage.AudioInputTokens)
		assert.Equal(t, int32(65), got.usage.AudioOutputTokens)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UsageHook callback")
	}

	waitForZeroActiveSessions(t, proxy)
}

func TestRealtimeProxyUsageHookPanicIsolated(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.done","response":{"usage":{"input_tokens":10,"output_tokens":5}}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"still.alive"}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer upstreamSrv.Close()

	var hookCalled atomic.Bool
	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}, RealtimeConfig{
		AllowPrivateNetworks: true,
		UsageHook: func(_ context.Context, _ string, _ RealtimeUsage) {
			hookCalled.Store(true)
			panic("boom in usage hook")
		},
	})
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	conn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	_, m1, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(m1), "response.done")
	_, m2, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(m2), "still.alive")

	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = conn.Close()
	waitForZeroActiveSessions(t, proxy)
	assert.True(t, hookCalled.Load())
}

func TestRealtimeProxyOriginPolicy(t *testing.T) {
	var upstreamHits atomic.Int64
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, _ = conn.ReadMessage()
	}))
	defer upstreamSrv.Close()

	resolver := func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}

	t.Run("explicit allowlist", func(t *testing.T) {
		proxy := NewRealtimeProxy(resolver, RealtimeConfig{
			AllowPrivateNetworks: true,
			AllowedOrigins:       []string{"https://app.example.com"},
		})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		// Disallowed browser origin -> 403 and upstream NOT dialed.
		_, resp, err := websocket.DefaultDialer.Dial(
			httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime",
			http.Header{"Origin": []string{"https://evil.example.com"}},
		)
		require.Error(t, err)
		require.NotNil(t, resp)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		env := decodeOpenAIError(t, resp)
		assert.Equal(t, "permission_error", env.Error.Type)
		assert.Equal(t, int64(0), upstreamHits.Load())

		// Origin: null -> 403.
		_, nullResp, err := websocket.DefaultDialer.Dial(
			httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime",
			http.Header{"Origin": []string{"null"}},
		)
		require.Error(t, err)
		require.NotNil(t, nullResp)
		_ = nullResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, nullResp.StatusCode)

		// Multiple Origin headers -> 403.
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime", nil)
		req.Header.Add("Origin", "https://app.example.com")
		req.Header.Add("Origin", "https://evil.example.com")
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Exact matching origin -> 101 Switching Protocols.
		conn, okResp, err := websocket.DefaultDialer.Dial(
			httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime",
			http.Header{"Origin": []string{"https://app.example.com"}},
		)
		require.NoError(t, err)
		if okResp != nil && okResp.Body != nil {
			_ = okResp.Body.Close()
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_ = conn.Close()
		waitForZeroActiveSessions(t, proxy)
		assert.Equal(t, int64(1), upstreamHits.Load())
	})

	t.Run("default same-origin when AllowedOrigins empty", func(t *testing.T) {
		proxy := NewRealtimeProxy(resolver, RealtimeConfig{AllowPrivateNetworks: true})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		// Cross-origin browser request -> 403.
		_, badResp, err := websocket.DefaultDialer.Dial(
			httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime",
			http.Header{"Origin": []string{"https://foreign.example.com"}},
		)
		require.Error(t, err)
		require.NotNil(t, badResp)
		_ = badResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, badResp.StatusCode)

		// Same-origin browser request -> allowed.
		conn, okResp, err := websocket.DefaultDialer.Dial(
			httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime",
			http.Header{"Origin": []string{proxySrv.URL}},
		)
		require.NoError(t, err)
		if okResp != nil && okResp.Body != nil {
			_ = okResp.Body.Close()
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_ = conn.Close()
		waitForZeroActiveSessions(t, proxy)
	})
}

func TestRealtimeProxyErrorResponses(t *testing.T) {
	t.Run("missing model returns 400", func(t *testing.T) {
		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			t.Fatal("resolver must not be called when model is missing")
			return RealtimeUpstream{}, nil
		}, RealtimeConfig{})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		proxy.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		env := decodeOpenAIError(t, rec.Result())
		assert.Equal(t, "invalid_request_error", env.Error.Type)
		require.NotNil(t, env.Error.Code)
		assert.Equal(t, "missing_model", *env.Error.Code)
		assert.Equal(t, int64(1), proxy.Stats().Errors)
	})

	t.Run("non-GET method returns 405", func(t *testing.T) {
		proxy := NewRealtimeProxy(nil, RealtimeConfig{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/realtime?model=gpt-realtime", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("nil resolver returns 503", func(t *testing.T) {
		proxy := NewRealtimeProxy(nil, RealtimeConfig{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("model not found returns 404", func(t *testing.T) {
		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{}, ErrRealtimeModelNotFound
		}, RealtimeConfig{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=unknown", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		env := decodeOpenAIError(t, rec.Result())
		assert.Equal(t, "not_found_error", env.Error.Type)
	})

	t.Run("resolver failure returns 502 without leaking details", func(t *testing.T) {
		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{}, errors.New("secret-token-xyz dial error")
		}, RealtimeConfig{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret-token-xyz")
	})

	t.Run("invalid upstream scheme returns 502", func(t *testing.T) {
		for _, badURL := range []string{"", "http://example.com/v1/realtime", "https://example.com/v1/realtime", "ws:///missing-host", "://bad"} {
			proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
				return RealtimeUpstream{URL: badURL}, nil
			}, RealtimeConfig{})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime", nil)
			proxy.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadGateway, rec.Code, "url=%q", badURL)
		}
	})

	t.Run("upstream unreachable returns 502", func(t *testing.T) {
		// Start and immediately close a listener so the port refuses connections.
		deadSrv := httptest.NewServer(http.NewServeMux())
		deadURL := httpToWSURL(deadSrv.URL) + "/v1/realtime"
		deadSrv.Close()

		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{URL: deadURL}, nil
		}, RealtimeConfig{AllowPrivateNetworks: true, HandshakeTimeout: 2 * time.Second})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		_, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
		require.Error(t, err)
		require.NotNil(t, resp)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
		env := decodeOpenAIError(t, resp)
		require.NotNil(t, env.Error.Code)
		assert.Equal(t, "upstream_unavailable", *env.Error.Code)
		assert.Equal(t, int64(0), proxy.Stats().ActiveSessions)
	})

	t.Run("non-websocket client request fails upgrade cleanly", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _, _ = conn.ReadMessage()
		}))
		defer upstreamSrv.Close()

		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
		}, RealtimeConfig{AllowPrivateNetworks: true})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		resp, err := http.Get(proxySrv.URL + "/v1/realtime?model=gpt-realtime")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, int64(0), proxy.Stats().ActiveSessions)
		assert.Equal(t, int64(1), proxy.Stats().Errors)
	})
}

func TestRealtimeProxyGracefulClosePropagation(t *testing.T) {
	t.Run("upstream initiated close propagates to client", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			// Wait for one trigger message then close gracefully with a reason.
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "upstream complete"),
				time.Now().Add(time.Second),
			)
		}))
		defer upstreamSrv.Close()

		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
		}, RealtimeConfig{AllowPrivateNetworks: true})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		defer func() { _ = clientConn.Close() }()

		require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte("trigger")))

		_, _, readErr := clientConn.ReadMessage()
		var closeErr *websocket.CloseError
		require.ErrorAs(t, readErr, &closeErr)
		assert.Equal(t, websocket.CloseNormalClosure, closeErr.Code)
		assert.Equal(t, "upstream complete", closeErr.Text)

		waitForZeroActiveSessions(t, proxy)
		assert.Equal(t, int64(0), proxy.Stats().Errors)
	})

	t.Run("client initiated close propagates to upstream", func(t *testing.T) {
		upstreamClose := make(chan *websocket.CloseError, 1)
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _, err = conn.ReadMessage()
			var ce *websocket.CloseError
			if errors.As(err, &ce) {
				upstreamClose <- ce
			}
		}))
		defer upstreamSrv.Close()

		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
		}, RealtimeConfig{AllowPrivateNetworks: true})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.NoError(t, clientConn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, "client leaving"),
			time.Now().Add(time.Second),
		))
		_ = clientConn.Close()

		select {
		case ce := <-upstreamClose:
			assert.Equal(t, websocket.CloseGoingAway, ce.Code)
			assert.Equal(t, "client leaving", ce.Text)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream close propagation")
		}

		waitForZeroActiveSessions(t, proxy)
		assert.Equal(t, int64(0), proxy.Stats().Errors)
	})
}

func TestRealtimeProxyMaxMessageBytesEnforcement(t *testing.T) {
	upstreamClose := make(chan *websocket.CloseError, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				var ce *websocket.CloseError
				if errors.As(err, &ce) {
					upstreamClose <- ce
				}
				return
			}
		}
	}))
	defer upstreamSrv.Close()

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}, RealtimeConfig{
		AllowPrivateNetworks: true,
		MaxMessageBytes:      64,
	})
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	defer func() { _ = clientConn.Close() }()

	// Oversized 256-byte message must trigger CloseMessageTooBig (1009).
	oversized := bytes.Repeat([]byte("a"), 256)
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, oversized))

	_, _, readErr := clientConn.ReadMessage()
	var clientClose *websocket.CloseError
	require.ErrorAs(t, readErr, &clientClose)
	assert.Equal(t, websocket.CloseMessageTooBig, clientClose.Code)

	select {
	case ce := <-upstreamClose:
		assert.Equal(t, websocket.CloseMessageTooBig, ce.Code)
	case <-time.After(2 * time.Second):
		t.Fatal("expected upstream to receive CloseMessageTooBig")
	}

	waitForZeroActiveSessions(t, proxy)
	assert.GreaterOrEqual(t, proxy.Stats().Errors, int64(1))
}

func TestRealtimeProxyConcurrentSessionsZeroLeak(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, msg); err != nil {
				return
			}
		}
	}))
	defer upstreamSrv.Close()

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}, RealtimeConfig{AllowPrivateNetworks: true})
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	const numClients = 8
	var wg sync.WaitGroup
	for i := 0; i < numClients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
			if !assert.NoError(t, err) {
				return
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			defer func() { _ = conn.Close() }()

			for j := 0; j < 3; j++ {
				if !assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("ping-payload"))) {
					return
				}
				_, msg, err := conn.ReadMessage()
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "ping-payload", string(msg))
			}
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "ok"))
		}()
	}
	wg.Wait()

	waitForZeroActiveSessions(t, proxy)
	stats := proxy.Stats()
	assert.Equal(t, int64(0), stats.ActiveSessions)
	assert.Equal(t, int64(numClients), stats.TotalSessions)
	assert.Equal(t, int64(numClients*3), stats.ClientMessages)
	assert.Equal(t, int64(numClients*3), stats.UpstreamMessages)
}

func TestRealtimeCloseHelpers(t *testing.T) {
	assert.True(t, isForwardableCloseCode(websocket.CloseNormalClosure))
	assert.True(t, isForwardableCloseCode(3000))
	assert.True(t, isForwardableCloseCode(4999))
	assert.False(t, isForwardableCloseCode(websocket.CloseNoStatusReceived))
	assert.False(t, isForwardableCloseCode(websocket.CloseAbnormalClosure))
	assert.False(t, isForwardableCloseCode(websocket.CloseTLSHandshake))
	assert.False(t, isForwardableCloseCode(999))
	assert.False(t, isForwardableCloseCode(5000))

	// Multi-byte UTF-8 truncation must preserve valid UTF-8 and <= 123 bytes.
	longKorean := strings.Repeat("가", 60) // 180 bytes (3 bytes per rune)
	truncated := truncateCloseReason(longKorean)
	assert.LessOrEqual(t, len(truncated), maxCloseReasonBytes)
	assert.True(t, utf8.ValidString(truncated))
	assert.Equal(t, "short", truncateCloseReason("short"))

	// Pseudo-codes must be mapped to safe sendable wire codes.
	noStatusFrame := closeFrameForError(&websocket.CloseError{Code: websocket.CloseNoStatusReceived})
	assert.Equal(t, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), noStatusFrame)

	abnormalFrame := closeFrameForError(&websocket.CloseError{Code: websocket.CloseAbnormalClosure})
	assert.Equal(t, websocket.FormatCloseMessage(websocket.CloseGoingAway, "peer disconnected"), abnormalFrame)

	limitFrame := closeFrameForError(websocket.ErrReadLimit)
	assert.Equal(t, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message exceeds maximum allowed size"), limitFrame)
}

func TestRealtimeProxyOriginEdgeCasesAndPingPong(t *testing.T) {
	p := NewRealtimeProxy(nil, RealtimeConfig{})
	for _, tc := range []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{"empty host rejected", "", "http://localhost:8080", false},
		{"non-http scheme rejected", "localhost:8080", "ftp://localhost:8080", false},
		{"origin with path rejected", "localhost:8080", "http://localhost:8080/path", false},
		{"origin with query rejected", "localhost:8080", "http://localhost:8080?x=1", false},
		{"malformed url rejected", "localhost:8080", "://bad", false},
		{"same origin case insensitive host", "Example.COM:443", "https://example.com:443", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=m", nil)
			req.Host = tc.host
			req.Header.Set("Origin", tc.origin)
			assert.Equal(t, tc.want, p.isOriginAllowed(req))
		})
	}

	// Test client-sent Ping -> Pong response and abrupt upstream TCP drop.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	dropUpstream := make(chan struct{})
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		<-dropUpstream
		// Drop TCP abruptly without sending a WebSocket close frame.
		_ = conn.UnderlyingConn().Close()
	}))
	defer upstreamSrv.Close()

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}, RealtimeConfig{AllowPrivateNetworks: true})
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	defer func() { _ = clientConn.Close() }()

	pongCh := make(chan string, 1)
	clientConn.SetPongHandler(func(appData string) error {
		pongCh <- appData
		return nil
	})
	require.NoError(t, clientConn.WriteControl(websocket.PingMessage, []byte("hello-ping"), time.Now().Add(time.Second)))

	// Read loop in background so gorilla processes control frames (Pong + Close).
	readDone := make(chan error, 1)
	go func() {
		_, _, rerr := clientConn.ReadMessage()
		readDone <- rerr
	}()

	select {
	case got := <-pongCh:
		assert.Equal(t, "hello-ping", got)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pong reply")
	}

	close(dropUpstream)

	select {
	case rerr := <-readDone:
		var ce *websocket.CloseError
		require.ErrorAs(t, rerr, &ce)
		assert.Equal(t, websocket.CloseGoingAway, ce.Code)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for close after abrupt upstream disconnect")
	}

	waitForZeroActiveSessions(t, proxy)
	assert.GreaterOrEqual(t, proxy.Stats().Errors, int64(1))
}

func TestRealtimeProxyServerContextCancel(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer upstreamSrv.Close()

	proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
		return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
	}, RealtimeConfig{AllowPrivateNetworks: true})

	reqCtx, cancelReq := context.WithCancel(context.Background())
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r.WithContext(reqCtx))
	}))
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?model=gpt-realtime", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	defer func() { _ = clientConn.Close() }()

	// Cancel server request context while session is active.
	cancelReq()

	_, _, readErr := clientConn.ReadMessage()
	var ce *websocket.CloseError
	require.ErrorAs(t, readErr, &ce)
	assert.Equal(t, websocket.CloseGoingAway, ce.Code)

	waitForZeroActiveSessions(t, proxy)
}

func TestRealtimeProxyWaveA2_CallIDIntentAndSubprotocol(t *testing.T) {
	t.Run("accepts call_id and intent=transcription without model and negotiates realtime subprotocol", func(t *testing.T) {
		gotQueries := make(chan string, 4)
		gotSubproto := make(chan string, 4)
		upgrader := websocket.Upgrader{
			CheckOrigin:  func(*http.Request) bool { return true },
			Subprotocols: []string{"realtime"},
		}
		upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQueries <- r.URL.RawQuery
			gotSubproto <- r.Header.Get("Sec-WebSocket-Protocol")
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _, _ = conn.ReadMessage()
		}))
		defer upstreamSrv.Close()

		var resolvedModels []string
		var mu sync.Mutex
		proxy := NewRealtimeProxy(func(_ context.Context, model string) (RealtimeUpstream, error) {
			mu.Lock()
			resolvedModels = append(resolvedModels, model)
			mu.Unlock()
			return RealtimeUpstream{URL: httpToWSURL(upstreamSrv.URL) + "/v1/realtime"}, nil
		}, RealtimeConfig{AllowPrivateNetworks: true})
		proxySrv := httptest.NewServer(proxy)
		defer proxySrv.Close()

		// 1. call_id without model, requesting "realtime" subprotocol.
		dialer := websocket.Dialer{Subprotocols: []string{"realtime", "openai-insecure-api-key.ignored"}}
		conn1, resp1, err := dialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?call_id=call_sip_123", nil)
		require.NoError(t, err)
		assert.Equal(t, "realtime", conn1.Subprotocol())
		if resp1 != nil && resp1.Body != nil {
			_ = resp1.Body.Close()
		}
		_ = conn1.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_ = conn1.Close()

		q1 := <-gotQueries
		assert.Contains(t, q1, "call_id=call_sip_123")
		assert.NotContains(t, q1, "model=")
		assert.Equal(t, "realtime", <-gotSubproto)

		// 2. intent=transcription without model.
		conn2, resp2, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/realtime?intent=transcription", nil)
		require.NoError(t, err)
		assert.Equal(t, "", conn2.Subprotocol())
		if resp2 != nil && resp2.Body != nil {
			_ = resp2.Body.Close()
		}
		_ = conn2.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_ = conn2.Close()

		q2 := <-gotQueries
		assert.Contains(t, q2, "intent=transcription")
		assert.NotContains(t, q2, "model=")
		assert.Equal(t, "", <-gotSubproto)

		waitForZeroActiveSessions(t, proxy)
		mu.Lock()
		assert.Equal(t, []string{"", ""}, resolvedModels)
		mu.Unlock()
	})

	t.Run("unsupported intent without model or call_id returns 400 missing_model", func(t *testing.T) {
		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			t.Fatal("resolver must not be called")
			return RealtimeUpstream{}, nil
		}, RealtimeConfig{})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?intent=chat", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		env := decodeOpenAIError(t, rec.Result())
		require.NotNil(t, env.Error.Code)
		assert.Equal(t, "missing_model", *env.Error.Code)
	})
}

func TestRealtimeProxySSRFProtectionDefaultDeny(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var upstreamHit atomic.Bool
	localUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit.Store(true)
		conn, _ := upgrader.Upgrade(w, r, nil)
		if conn != nil {
			_ = conn.Close()
		}
	}))
	defer localUpstream.Close()

	// Default AllowPrivateNetworks == false blocks loopback, 0.0.0.0/8, private, metadata, and embedded creds.
	for _, blockedURL := range []string{
		httpToWSURL(localUpstream.URL) + "/v1/realtime",
		"ws://localhost:8080/v1/realtime",
		"ws://0.1.2.3:8080/v1/realtime",
		"ws://169.254.169.254/latest/meta-data",
		"ws://10.0.0.5:8080/v1/realtime",
		"ws://[::1]:8080/v1/realtime",
		"wss://user:pass@api.openai.com/v1/realtime",
	} {
		proxy := NewRealtimeProxy(func(_ context.Context, _ string) (RealtimeUpstream, error) {
			return RealtimeUpstream{URL: blockedURL}, nil
		}, RealtimeConfig{})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime", nil)
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadGateway, rec.Code, "expected SSRF block for %s", blockedURL)
		env := decodeOpenAIError(t, rec.Result())
		require.NotNil(t, env.Error.Code)
		assert.Equal(t, "upstream_blocked", *env.Error.Code, "url=%s", blockedURL)
	}
	assert.False(t, upstreamHit.Load(), "SSRF-blocked realtime upstream must never be contacted")
}
