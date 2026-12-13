package passthrough

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/cost"
)

func testTokenSource(val string) oauth2.TokenSource {
	return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: val})
}

func httpToWSURL(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func TestBedrockConverseAndSigV4(t *testing.T) {
	var (
		gotAuth        string
		gotAmzDate     string
		gotSecToken    string
		gotContentHash string
		gotPath        string
		gotCallerAuth  string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAmzDate = r.Header.Get("X-Amz-Date")
		gotSecToken = r.Header.Get("X-Amz-Security-Token")
		gotContentHash = r.Header.Get("X-Amz-Content-Sha256")
		gotPath = r.URL.EscapedPath()
		gotCallerAuth = r.Header.Get("X-Api-Key")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"output": {"message": {"role": "assistant", "content": [{"text": "Hello from Bedrock"}]}},
			"stopReason": "end_turn",
			"usage": {"inputTokens": 1000, "outputTokens": 500, "totalTokens": 1500}
		}`))
	}))
	defer upstream.Close()

	var (
		cbMu  sync.Mutex
		gotEv UsageEvent
		cbHit bool
	)
	testKeyID := "TESTKEYID00000000001"
	testSecret := "test-secret-signing-material-for-unit-test"
	handler, err := NewBedrockHandler(BedrockPassthroughConfig{
		Region:               "us-west-2",
		AccessKeyID:          testKeyID,
		SecretAccessKey:      testSecret,
		SessionToken:         "test-session-val",
		EndpointOverride:     upstream.URL,
		AllowPrivateNetworks: true,
		UsageCallback: func(_ context.Context, ev UsageEvent) {
			cbMu.Lock()
			defer cbMu.Unlock()
			gotEv = ev
			cbHit = true
		},
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	modelID := "anthropic.claude-sonnet-4-5-20250929-v1:0"
	req := httptest.NewRequest(http.MethodPost, "/bedrock/model/"+modelID+"/converse", strings.NewReader(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`))
	req.Header.Set("Authorization", "Bearer caller-secret-should-be-stripped")
	req.Header.Set("X-Api-Key", "caller-key-should-be-stripped")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "bedrock", rec.Header().Get("X-Ogem-Provider"))
	assert.Equal(t, modelID, rec.Header().Get("X-Ogem-Model"))
	assert.Empty(t, gotCallerAuth)

	// Verify genuine AWS SigV4 signature headers.
	assert.True(t, strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential="+testKeyID+"/"))
	assert.Contains(t, gotAuth, "/us-west-2/bedrock/aws4_request")
	assert.Contains(t, gotAuth, "SignedHeaders=")
	assert.Contains(t, gotAuth, "Signature=")
	assert.NotEmpty(t, gotAmzDate)
	assert.Equal(t, "test-session-val", gotSecToken)
	assert.Len(t, gotContentHash, 64)
	assert.Contains(t, gotPath, "/model/")
	assert.True(t, strings.HasSuffix(gotPath, "/converse"))

	expectedCost := cost.RoundUSD(cost.CalculateCost(modelID, 1000, 500))
	require.Greater(t, expectedCost, 0.0)

	headerCost, err := strconv.ParseFloat(rec.Header().Get("X-Ogem-Cost-USD"), 64)
	require.NoError(t, err)
	assert.InDelta(t, expectedCost, headerCost, 1e-6)

	cbMu.Lock()
	defer cbMu.Unlock()
	require.True(t, cbHit)
	assert.Equal(t, "bedrock", gotEv.Provider)
	assert.Equal(t, modelID, gotEv.Model)
	assert.Equal(t, "converse", gotEv.Action)
	assert.Equal(t, 1000, gotEv.InputTokens)
	assert.Equal(t, 500, gotEv.OutputTokens)
	assert.InDelta(t, expectedCost, gotEv.CostUSD, 1e-9)
	assert.False(t, gotEv.Streaming)
}

func TestBedrockConverseStreamEventStreamDecoding(t *testing.T) {
	enc := eventstream.NewEncoder()
	var frame1Buf, frame2Buf bytes.Buffer

	msg1 := eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue("contentBlockDelta")},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: []byte(`{"contentBlockIndex":0,"delta":{"text":"Streaming chunk"}}`),
	}
	require.NoError(t, enc.Encode(&frame1Buf, msg1))

	msg2 := eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue("metadata")},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: []byte(`{"usage":{"inputTokens":2400,"outputTokens":800,"totalTokens":3200},"metrics":{"latencyMs":120}}`),
	}
	require.NoError(t, enc.Encode(&frame2Buf, msg2))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "))
		w.Header().Set("Content-Type", bedrockEventStreamMediaType)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(frame1Buf.Bytes())
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write(frame2Buf.Bytes())
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	var (
		cbMu  sync.Mutex
		gotEv UsageEvent
		cbHit bool
	)
	handler, err := NewBedrockHandler(BedrockPassthroughConfig{
		Region:               "us-east-1",
		AccessKeyID:          "AKIATESTSTREAM123456",
		SecretAccessKey:      "secret-stream-key",
		EndpointOverride:     upstream.URL,
		AllowPrivateNetworks: true,
		UsageCallback: func(_ context.Context, ev UsageEvent) {
			cbMu.Lock()
			defer cbMu.Unlock()
			gotEv = ev
			cbHit = true
		},
	})
	require.NoError(t, err)

	proxySrv := httptest.NewServer(handler)
	defer proxySrv.Close()

	modelID := "anthropic.claude-sonnet-4-5-20250929-v1:0"
	resp, err := http.Post(proxySrv.URL+"/bedrock/model/"+modelID+"/converse-stream", "application/json", strings.NewReader(`{"messages":[]}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "bedrock", resp.Header.Get("X-Ogem-Provider"))

	rawStream, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// Verify client received valid, unmodified AWS EventStream binary frames.
	dec := eventstream.NewDecoder()
	reader := bytes.NewReader(rawStream)
	var decodedTypes []string
	for {
		m, decErr := dec.Decode(reader, nil)
		if errors.Is(decErr, io.EOF) {
			break
		}
		require.NoError(t, decErr)
		decodedTypes = append(decodedTypes, m.Headers.Get(":event-type").String())
	}
	assert.Equal(t, []string{"contentBlockDelta", "metadata"}, decodedTypes)

	cbMu.Lock()
	defer cbMu.Unlock()
	require.True(t, cbHit)
	assert.True(t, gotEv.Streaming)
	assert.Equal(t, "converse-stream", gotEv.Action)
	assert.Equal(t, 2400, gotEv.InputTokens)
	assert.Equal(t, 800, gotEv.OutputTokens)
	assert.Greater(t, gotEv.CostUSD, 0.0)
}

func TestBedrockInvokeStreamAndAgentRuntime(t *testing.T) {
	enc := eventstream.NewEncoder()
	innerChunk := `{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":600,"outputTokenCount":250}}`
	chunkPayload, err := json.Marshal(map[string]string{
		"bytes": base64.StdEncoding.EncodeToString([]byte(innerChunk)),
	})
	require.NoError(t, err)

	var streamFrame bytes.Buffer
	require.NoError(t, enc.Encode(&streamFrame, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue("chunk")},
		},
		Payload: chunkPayload,
	}))

	var agentAuthHeader string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/invoke"):
			// Titan response format
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"inputTextTokenCount":320,"results":[{"tokenCount":140,"outputText":"hello"}]}`))
		case strings.HasSuffix(r.URL.Path, "/invoke-with-response-stream"):
			w.Header().Set("Content-Type", bedrockEventStreamMediaType)
			_, _ = w.Write(streamFrame.Bytes())
		case strings.Contains(r.URL.Path, "/agents/"):
			agentAuthHeader = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"completion":"agent done","usage":{"inputTokens":90,"outputTokens":40}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	var (
		mu     sync.Mutex
		events []UsageEvent
	)
	handler, err := NewBedrockHandler(BedrockPassthroughConfig{
		Region:               "eu-central-1",
		AccessKeyID:          "AKIAINVOKE12345",
		SecretAccessKey:      "secret-invoke",
		EndpointOverride:     upstream.URL,
		AgentSigningService:  "bedrock-agent-runtime",
		AllowPrivateNetworks: true,
		UsageCallback: func(_ context.Context, ev UsageEvent) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, ev)
		},
	})
	require.NoError(t, err)

	// 1. Invoke (Titan JSON)
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/bedrock/model/amazon.titan-text-express-v1/invoke", strings.NewReader(`{"inputText":"hi"}`))
	handler.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Code)

	// 2. Invoke-with-response-stream (EventStream invocationMetrics)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/bedrock/model/meta.llama3-70b-instruct-v1:0/invoke-with-response-stream", strings.NewReader(`{"prompt":"hi"}`))
	handler.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)

	// 3. Bedrock Agent Runtime
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/bedrock/agents/AGENT123/agentAliases/ALIAS456/sessions/SESS789/text", strings.NewReader(`{"inputText":"run"}`))
	handler.ServeHTTP(rec3, req3)
	require.Equal(t, http.StatusOK, rec3.Code)
	assert.Contains(t, agentAuthHeader, "/eu-central-1/bedrock-agent-runtime/aws4_request")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 3)
	assert.Equal(t, 320, events[0].InputTokens)
	assert.Equal(t, 140, events[0].OutputTokens)
	assert.Equal(t, 600, events[1].InputTokens)
	assert.Equal(t, 250, events[1].OutputTokens)
	assert.Equal(t, "invoke-agent", events[2].Action)
}

func TestVertexPassthroughJSONAndSSE(t *testing.T) {
	var (
		mu       sync.Mutex
		gotAuths []string
		gotPaths []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello \"}]}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Vertex\"}]}}],\"usageMetadata\":{\"promptTokenCount\":500,\"candidatesTokenCount\":200,\"cachedContentTokenCount\":100}}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"candidates": [{"content": {"parts": [{"text": "OK"}]}}],
			"usageMetadata": {"promptTokenCount": 1200, "candidatesTokenCount": 300, "cachedContentTokenCount": 200}
		}`))
	}))
	defer upstream.Close()

	var (
		cbMu   sync.Mutex
		events []UsageEvent
	)
	handler, err := NewVertexHandler(VertexPassthroughConfig{
		Project:              "my-gcp-project",
		DefaultLocation:      "us-central1",
		EndpointOverride:     upstream.URL,
		TokenSource:          testTokenSource("gcp-test-access-val"),
		AllowPrivateNetworks: true,
		UsageCallback: func(_ context.Context, ev UsageEvent) {
			cbMu.Lock()
			defer cbMu.Unlock()
			events = append(events, ev)
		},
	})
	require.NoError(t, err)

	// 1. Shorthand JSON generateContent
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/vertex_ai/models/gemini-2.5-pro:generateContent", strings.NewReader(`{"contents":[]}`))
	handler.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Code)
	assert.Equal(t, "vertex", rec1.Header().Get("X-Ogem-Provider"))
	costHeader, err := strconv.ParseFloat(rec1.Header().Get("X-Ogem-Cost-USD"), 64)
	require.NoError(t, err)
	assert.Greater(t, costHeader, 0.0)

	// 2. Full Vertex v1beta1 SSE streamGenerateContent
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/vertex_ai/v1beta1/projects/proj-2/locations/europe-west4/publishers/google/models/gemini-2.5-flash:streamGenerateContent?alt=sse", strings.NewReader(`{"contents":[]}`))
	handler.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, "vertex", rec2.Header().Get("X-Ogem-Provider"))
	assert.Contains(t, rec2.Body.String(), `"text":"Vertex"`)

	mu.Lock()
	require.Equal(t, []string{"Bearer gcp-test-access-val", "Bearer gcp-test-access-val"}, gotAuths)
	assert.Equal(t, "/v1/projects/my-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro:generateContent", gotPaths[0])
	assert.Equal(t, "/v1beta1/projects/proj-2/locations/europe-west4/publishers/google/models/gemini-2.5-flash:streamGenerateContent", gotPaths[1])
	mu.Unlock()

	cbMu.Lock()
	defer cbMu.Unlock()
	require.Len(t, events, 2)
	assert.Equal(t, 1200, events[0].InputTokens)
	assert.Equal(t, 300, events[0].OutputTokens)
	assert.Equal(t, 200, events[0].CachedInputTokens)
	assert.False(t, events[0].Streaming)

	assert.Equal(t, 500, events[1].InputTokens)
	assert.Equal(t, 200, events[1].OutputTokens)
	assert.Equal(t, 100, events[1].CachedInputTokens)
	assert.True(t, events[1].Streaming)
	assert.Greater(t, events[1].CostUSD, 0.0)
}

func TestLiveWSProxyBidirectionalAndOriginCheck(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var (
		mu             sync.Mutex
		gotAuthHeader  string
		gotStudioKey   string
		upstreamDialed bool
	)
	upstreamWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamDialed = true
		gotAuthHeader = r.Header.Get("Authorization")
		gotStudioKey = r.Header.Get("x-goog-api-key")
		mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch mt {
			case websocket.TextMessage:
				reply := `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":45}}`
				if err := conn.WriteMessage(websocket.TextMessage, []byte(reply)); err != nil {
					return
				}
			case websocket.BinaryMessage:
				if err := conn.WriteMessage(websocket.BinaryMessage, append([]byte("echo:"), data...)); err != nil {
					return
				}
			}
		}
	}))
	defer upstreamWS.Close()

	sessionCh := make(chan LiveSessionEvent, 4)
	handler, err := NewLiveWSHandler(LiveWSConfig{
		UpstreamURL:          httpToWSURL(upstreamWS.URL),
		VertexProject:        "test-proj",
		VertexLocation:       "us-central1",
		StudioAPIKey:         "studio-secret-key-123",
		TokenSource:          testTokenSource("vertex-live-val"),
		AllowedOrigins:       []string{"https://allowed.example.com"},
		AllowPrivateNetworks: true,
		MaxMessageBytes:      1 << 20,
		SessionCallback: func(_ context.Context, ev LiveSessionEvent) {
			sessionCh <- ev
		},
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	// 1. Disallowed Origin MUST be rejected with 403 before dialing upstream.
	_, badResp, err := websocket.DefaultDialer.Dial(
		httpToWSURL(proxySrv.URL)+"/vertex_ai/live",
		http.Header{"Origin": []string{"https://evil.example.com"}},
	)
	require.Error(t, err)
	require.NotNil(t, badResp)
	_ = badResp.Body.Close()
	assert.Equal(t, http.StatusForbidden, badResp.StatusCode)

	mu.Lock()
	assert.False(t, upstreamDialed, "upstream must not be dialed when origin is rejected")
	mu.Unlock()

	// 2. Null Origin MUST also be rejected.
	_, nullResp, err := websocket.DefaultDialer.Dial(
		httpToWSURL(proxySrv.URL)+"/vertex_ai/live",
		http.Header{"Origin": []string{"null"}},
	)
	require.Error(t, err)
	require.NotNil(t, nullResp)
	_ = nullResp.Body.Close()
	assert.Equal(t, http.StatusForbidden, nullResp.StatusCode)

	// 3. Allowed Origin on /vertex_ai/live -> relays text + binary frames & emits telemetry.
	clientConn, resp, err := websocket.DefaultDialer.Dial(
		httpToWSURL(proxySrv.URL)+"/vertex_ai/live",
		http.Header{"Origin": []string{"https://allowed.example.com"}},
	)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"setup":{"model":"gemini-2.5-flash"}}`)))
	mt, textReply, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.TextMessage, mt)
	assert.Contains(t, string(textReply), `"turnComplete":true`)

	require.NoError(t, clientConn.WriteMessage(websocket.BinaryMessage, []byte{0x01, 0x02, 0x03}))
	mt, binReply, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.BinaryMessage, mt)
	assert.Equal(t, []byte("echo:\x01\x02\x03"), binReply)

	require.NoError(t, clientConn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"),
		time.Now().Add(time.Second),
	))
	_ = clientConn.Close()

	select {
	case ev := <-sessionCh:
		assert.Equal(t, "vertex", ev.Provider)
		assert.Equal(t, "gemini-2.5-flash", ev.Model)
		assert.Equal(t, int64(2), ev.ClientMessages)
		assert.Equal(t, int64(2), ev.UpstreamMessages)
		assert.Equal(t, 120, ev.InputTokens)
		assert.Equal(t, 45, ev.OutputTokens)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for vertex live session callback")
	}

	mu.Lock()
	assert.Equal(t, "Bearer vertex-live-val", gotAuthHeader)
	mu.Unlock()

	// 4. Studio mode (/v1beta/live) injects x-goog-api-key header.
	studioConn, studioResp, err := websocket.DefaultDialer.Dial(httpToWSURL(proxySrv.URL)+"/v1beta/live", nil)
	require.NoError(t, err)
	_ = studioResp.Body.Close()

	require.NoError(t, studioConn.WriteMessage(websocket.TextMessage, []byte(`{"setup":{"model":"gemini-2.5-flash"}}`)))
	_, _, err = studioConn.ReadMessage()
	require.NoError(t, err)
	_ = studioConn.Close()

	select {
	case ev := <-sessionCh:
		assert.Equal(t, "studio", ev.Provider)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for studio live session callback")
	}

	mu.Lock()
	assert.Equal(t, "studio-secret-key-123", gotStudioKey)
	mu.Unlock()
}

func TestPassthroughSSRFBlockedByDefault(t *testing.T) {
	_, err := NewBedrockHandler(BedrockPassthroughConfig{
		EndpointOverride: "http://127.0.0.1:9999",
	})
	require.Error(t, err)

	_, err = NewVertexHandler(VertexPassthroughConfig{
		EndpointOverride: "http://169.254.169.254",
	})
	require.Error(t, err)

	_, err = NewLiveWSHandler(LiveWSConfig{
		UpstreamURL: "ws://127.0.0.1:9999/ws",
	})
	require.Error(t, err)
}
