package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func waitForZeroResponsesWSSessions(t *testing.T, proxy *ResponsesWSProxy) {
	t.Helper()
	require.Eventually(t, func() bool {
		return proxy.Stats().ActiveSessions == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestResponsesWSPathAndUpgradeHelpers(t *testing.T) {
	assert.True(t, IsResponsesWSPath("/v1/responses"))
	assert.True(t, IsResponsesWSPath("/v1/responses/"))
	assert.True(t, IsResponsesWSPath("/backend-api/codex/responses"))
	assert.False(t, IsResponsesWSPath("/v1/chat/completions"))

	req := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	assert.False(t, IsWebSocketUpgrade(req))
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	assert.True(t, IsWebSocketUpgrade(req))
}

func TestResponsesWSProxyDirectRelayCodexPathAndUsageHook(t *testing.T) {
	var (
		gotPath atomic.Value
		gotAuth atomic.Value
		usageCh = make(chan ResponsesWSUsage, 2)
	)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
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
			var req struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(msg, &req)
			if req.Type == "response.create" {
				_ = conn.WriteMessage(mt, []byte(`{"type":"response.created","response":{"id":"resp_ws_1","status":"in_progress","model":"gpt-5.3-codex"}}`))
				_ = conn.WriteMessage(mt, []byte(`{"type":"response.output_text.delta","delta":"hello codex"}`))
				_ = conn.WriteMessage(mt, []byte(`{"type":"response.completed","response":{"id":"resp_ws_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":120,"output_tokens":45,"total_tokens":165,"input_tokens_details":{"cached_tokens":30},"output_tokens_details":{"reasoning_tokens":12}}}}`))
			}
		}
	}))
	defer upstreamSrv.Close()

	proxy := NewResponsesWSProxy(func(_ context.Context, _ *http.Request, _ string) ([]ResponsesWSUpstream, error) {
		return []ResponsesWSUpstream{
			{
				Mode:     ResponsesWSModeDirect,
				URL:      httpToWSURL(upstreamSrv.URL) + "/backend-api/codex/responses",
				Provider: "codex",
				Headers:  http.Header{"Authorization": []string{"Bearer upstream-codex-token"}},
			},
		}, nil
	}, ResponsesWSConfig{
		AllowPrivateNetworks: true,
		PingInterval:         50 * time.Millisecond,
		UsageHook: func(_ context.Context, u ResponsesWSUsage) {
			usageCh <- u
		},
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(
		httpToWSURL(proxySrv.URL)+"/backend-api/codex/responses",
		http.Header{"Authorization": []string{"Bearer client-secret-not-forwarded"}},
	)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.3-codex","input":"ping"}`)))

	var events []string
	for i := 0; i < 3; i++ {
		_, payload, err := clientConn.ReadMessage()
		require.NoError(t, err)
		var env struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(payload, &env))
		events = append(events, env.Type)
	}
	assert.Equal(t, []string{"response.created", "response.output_text.delta", "response.completed"}, events)
	assert.Equal(t, "/backend-api/codex/responses", gotPath.Load())
	assert.Equal(t, "Bearer upstream-codex-token", gotAuth.Load())

	select {
	case u := <-usageCh:
		assert.Equal(t, "resp_ws_1", u.ResponseID)
		assert.Equal(t, "gpt-5.3-codex", u.Model)
		assert.Equal(t, "codex", u.Provider)
		assert.Equal(t, int32(120), u.InputTokens)
		assert.Equal(t, int32(45), u.OutputTokens)
		assert.Equal(t, int32(165), u.TotalTokens)
		assert.Equal(t, int32(30), u.CachedTokens)
		assert.Equal(t, int32(12), u.ReasoningTokens)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UsageHook")
	}

	_ = clientConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"), time.Now().Add(time.Second))
	_ = clientConn.Close()
	waitForZeroResponsesWSSessions(t, proxy)
	assert.Equal(t, int64(1), proxy.Stats().DirectSessions)
}

func TestResponsesWSProxyDirectBootstrapOverloadFailoverToSecondWS(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	// Upstream 1 connects cleanly, sends response.created, then emits retryable server_is_overloaded!
	var hits1 atomic.Int32
	upstream1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, err = conn.ReadMessage()
		if err != nil {
			return
		}
		hits1.Add(1)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_fail","status":"in_progress"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","response":{"id":"resp_fail","error":{"code":"server_is_overloaded","message":"busy"}}}`))
	}))
	defer upstream1.Close()

	// Upstream 2 succeeds cleanly!
	var hits2 atomic.Int32
	upstream2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		hits2.Add(1)
		assert.Contains(t, string(msg), `"input":"hello failover"`)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_ok_2","status":"in_progress"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"recovered"}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_ok_2","status":"completed"}}`))
	}))
	defer upstream2.Close()

	proxy := NewResponsesWSProxy(func(_ context.Context, _ *http.Request, _ string) ([]ResponsesWSUpstream, error) {
		return []ResponsesWSUpstream{
			{Mode: ResponsesWSModeDirect, URL: httpToWSURL(upstream1.URL) + "/v1/responses", Provider: "primary"},
			{Mode: ResponsesWSModeDirect, URL: httpToWSURL(upstream2.URL) + "/v1/responses", Provider: "secondary"},
		}, nil
	}, ResponsesWSConfig{
		AllowPrivateNetworks: true,
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/responses", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5","input":"hello failover"}`)))

	var received []string
	for i := 0; i < 3; i++ {
		_, payload, err := clientConn.ReadMessage()
		require.NoError(t, err)
		received = append(received, string(payload))
	}
	assert.Contains(t, received[0], "resp_ok_2")
	assert.Contains(t, received[1], "recovered")
	assert.Contains(t, received[2], "response.completed")
	assert.Equal(t, int32(1), hits1.Load())
	assert.Equal(t, int32(1), hits2.Load())
	assert.GreaterOrEqual(t, proxy.Stats().FailoverCount, int64(1))

	_ = clientConn.Close()
	waitForZeroResponsesWSSessions(t, proxy)
}

func TestResponsesWSProxyDirectFailoverToHTTPBridge(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	overloadedWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"code":"rate_limit_exceeded","message":"429"}}`))
	}))
	defer overloadedWS.Close()

	proxy := NewResponsesWSProxy(func(_ context.Context, _ *http.Request, _ string) ([]ResponsesWSUpstream, error) {
		return []ResponsesWSUpstream{
			{Mode: ResponsesWSModeDirect, URL: httpToWSURL(overloadedWS.URL) + "/v1/responses"},
		}, nil
	}, ResponsesWSConfig{
		AllowPrivateNetworks: true,
		HTTPExecutor: func(_ context.Context, req *ResponsesRequest, _ http.Header) (*HTTPResponseStream, error) {
			sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_http_fb\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"from-http-bridge\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http_fb\",\"status\":\"completed\"}}\n\n"
			return &HTTPResponseStream{
				SSEStream: io.NopCloser(strings.NewReader(sse)),
				Provider:  "http-fallback",
			}, nil
		},
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/responses", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5","input":"fallback test"}`)))

	var types []string
	var sawDelta string
	for i := 0; i < 3; i++ {
		_, payload, err := clientConn.ReadMessage()
		require.NoError(t, err)
		var env struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		require.NoError(t, json.Unmarshal(payload, &env))
		types = append(types, env.Type)
		if env.Delta != "" {
			sawDelta = env.Delta
		}
	}
	assert.Equal(t, []string{"response.created", "response.output_text.delta", "response.completed"}, types)
	assert.Equal(t, "from-http-bridge", sawDelta)
	assert.GreaterOrEqual(t, proxy.Stats().FailoverCount, int64(1))

	_ = clientConn.Close()
	waitForZeroResponsesWSSessions(t, proxy)
}

func TestResponsesWSProxyHTTPBridgeChatStreamAndPreviousResponseIDChaining(t *testing.T) {
	var (
		mu          sync.Mutex
		seenPrevIDs []string
		turnCount   int
		usageCh     = make(chan ResponsesWSUsage, 4)
	)

	proxy := NewResponsesWSProxy(nil, ResponsesWSConfig{
		HTTPExecutor: func(_ context.Context, req *ResponsesRequest, _ http.Header) (*HTTPResponseStream, error) {
			mu.Lock()
			turnCount++
			turn := turnCount
			seenPrevIDs = append(seenPrevIDs, req.PreviousResponseID)
			mu.Unlock()

			ch := make(chan *openai.ChatCompletionStreamResponse, 4)
			errCh := make(chan error, 1)

			part := fmt.Sprintf("turn-%d", turn)
			finish := "stop"
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "chatcmpl-1",
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &part}}},
			}
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "chatcmpl-1",
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &finish}},
				Usage:   &openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			}
			close(ch)
			close(errCh)

			return &HTTPResponseStream{
				ChatChunks: ch,
				ChatErrs:   errCh,
				Provider:   "anthropic-chat-bridge",
			}, nil
		},
		UsageHook: func(_ context.Context, u ResponsesWSUsage) {
			usageCh <- u
		},
	})

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	clientConn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1/responses?model=claude-sonnet-4", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	readUntilCompleted := func() (respID string, text string) {
		for {
			_, payload, err := clientConn.ReadMessage()
			require.NoError(t, err)
			var env struct {
				Type     string `json:"type"`
				Delta    string `json:"delta"`
				Response *struct {
					ID string `json:"id"`
				} `json:"response"`
			}
			require.NoError(t, json.Unmarshal(payload, &env))
			if env.Type == "response.output_text.delta" {
				text += env.Delta
			}
			if env.Type == "response.completed" {
				require.NotNil(t, env.Response)
				return env.Response.ID, text
			}
		}
	}

	// Turn 1: no previous_response_id
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"first turn"}`)))
	respID1, text1 := readUntilCompleted()
	assert.NotEmpty(t, respID1)
	assert.Equal(t, "turn-1", text1)

	// Turn 2: omit previous_response_id -> proxy automatically chains respID1!
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"second turn"}`)))
	respID2, text2 := readUntilCompleted()
	assert.NotEmpty(t, respID2)
	assert.NotEqual(t, respID1, respID2)
	assert.Equal(t, "turn-2", text2)

	// Turn 3: explicit previous_response_id -> preserved verbatim!
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"third turn","previous_response_id":"resp_explicit_42"}`)))
	_, text3 := readUntilCompleted()
	assert.Equal(t, "turn-3", text3)

	mu.Lock()
	assert.Equal(t, []string{"", respID1, "resp_explicit_42"}, seenPrevIDs)
	mu.Unlock()

	for i := 0; i < 3; i++ {
		select {
		case u := <-usageCh:
			assert.Equal(t, int32(15), u.TotalTokens)
			assert.Equal(t, "anthropic-chat-bridge", u.Provider)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bridge UsageHook")
		}
	}

	_ = clientConn.Close()
	waitForZeroResponsesWSSessions(t, proxy)
	assert.Equal(t, int64(1), proxy.Stats().BridgeSessions)
}

func TestResponsesWSProxySSRFOriginAndErrorGates(t *testing.T) {
	// SSRF blocks loopback, 0.0.0.0/8, private, and cloud metadata endpoints by default!
	for _, blocked := range []string{
		"ws://0.0.0.0:8080/v1/responses",
		"ws://0.1.2.3:8080/v1/responses",
		"ws://127.0.0.1:8080/v1/responses",
		"ws://localhost:8080/v1/responses",
		"ws://169.254.169.254/latest/meta-data",
		"ws://10.0.0.5:8080/v1/responses",
		"ws://[::1]:8080/v1/responses",
		"wss://user:pass@api.openai.com/v1/responses",
		"http://api.openai.com/v1/responses",
	} {
		_, err := validateWSUpstreamURL(blocked, false)
		assert.ErrorIs(t, err, ErrResponsesWSBlockedURL, "expected SSRF block for %s", blocked)
	}

	// End-to-end SSRF denial before upgrading client when AllowPrivateNetworks=false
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

	ssrfProxy := NewResponsesWSProxy(func(_ context.Context, _ *http.Request, _ string) ([]ResponsesWSUpstream, error) {
		return []ResponsesWSUpstream{{Mode: ResponsesWSModeDirect, URL: httpToWSURL(localUpstream.URL) + "/v1/responses"}}, nil
	}, ResponsesWSConfig{
		AllowPrivateNetworks: false,
	})
	ssrfSrv := httptest.NewServer(ssrfProxy)
	defer ssrfSrv.Close()

	_, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(ssrfSrv.URL)+"/v1/responses", nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	assert.False(t, upstreamHit.Load(), "SSRF-blocked upstream must never be contacted")

	// Origin allowlist rejection
	originProxy := NewResponsesWSProxy(nil, ResponsesWSConfig{
		AllowedOrigins: []string{"https://app.example.com"},
		HTTPExecutor: func(_ context.Context, _ *ResponsesRequest, _ http.Header) (*HTTPResponseStream, error) {
			return &HTTPResponseStream{Response: &ResponsesResponse{ID: "resp_1", Status: "completed"}}, nil
		},
	})
	originSrv := httptest.NewServer(originProxy)
	defer originSrv.Close()

	_, resp, err = websocket.DefaultDialer.Dial(httpToWSURL(originSrv.URL)+"/v1/responses", http.Header{"Origin": []string{"https://evil.example"}})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	// Model not found -> 404
	notFoundProxy := NewResponsesWSProxy(func(_ context.Context, _ *http.Request, _ string) ([]ResponsesWSUpstream, error) {
		return nil, ErrResponsesWSModelNotFound
	}, ResponsesWSConfig{})
	notFoundSrv := httptest.NewServer(notFoundProxy)
	defer notFoundSrv.Close()

	_, resp, err = websocket.DefaultDialer.Dial(httpToWSURL(notFoundSrv.URL)+"/v1/responses?model=unknown", nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	_ = resp.Body.Close()

	// Non-GET -> 405, missing Upgrade -> 400
	rec := httptest.NewRecorder()
	notFoundProxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	rec2 := httptest.NewRecorder()
	notFoundProxy.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/responses", nil))
	assert.Equal(t, http.StatusBadRequest, rec2.Code)
}

func TestResponsesWSProxyBridgeCancelAndNonStreamResponse(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})

	proxy := NewResponsesWSProxy(nil, ResponsesWSConfig{
		HTTPExecutor: func(ctx context.Context, req *ResponsesRequest, _ http.Header) (*HTTPResponseStream, error) {
			if req.Input.Text == "slow" {
				close(started)
				<-ctx.Done()
				close(canceled)
				return nil, ctx.Err()
			}
			return &HTTPResponseStream{
				Response: &ResponsesResponse{
					ID:         "resp_sync_1",
					Status:     "completed",
					Model:      req.Model,
					OutputText: "quick answer",
				},
			}, nil
		},
	})
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	conn, resp, err := websocket.DefaultDialer.Dial(httpToWSURL(srv.URL)+"/v1/responses?model=gpt-5", nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	// Cancel a slow turn cleanly, then send a second turn on the same socket.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"slow"}`)))
	<-started
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel"}`)))
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected slow turn context to be canceled")
	}

	// Wait briefly for turn goroutine cleanup then send a fast turn.
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"fast"}`)))

	var gotDelta, gotCompleted bool
	for !gotCompleted {
		_, payload, err := conn.ReadMessage()
		require.NoError(t, err)
		var env struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		require.NoError(t, json.Unmarshal(payload, &env))
		if env.Type == "response.output_text.delta" && env.Delta == "quick answer" {
			gotDelta = true
		}
		if env.Type == "response.completed" {
			gotCompleted = true
		}
	}
	assert.True(t, gotDelta)

	// Invalid event type returns structured WS error without dropping connection.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"unknown.op"}`)))
	_, errPayload, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(errPayload), "unsupported_event_type")

	_ = conn.Close()
	waitForZeroResponsesWSSessions(t, proxy)
}
