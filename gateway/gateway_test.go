package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/extension"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

type mockEndpoint struct {
	providerName string
	regionName   string

	chatFn   func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)

	pingCount     atomic.Int32
	shutdownCount atomic.Int32
}

func (m *mockEndpoint) Provider() string { return m.providerName }
func (m *mockEndpoint) Region() string   { return m.regionName }

func (m *mockEndpoint) Ping(context.Context) (time.Duration, error) {
	m.pingCount.Add(1)
	return time.Millisecond, nil
}

func (m *mockEndpoint) Shutdown() error {
	m.shutdownCount.Add(1)
	return nil
}

func (m *mockEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if m.chatFn != nil {
		return m.chatFn(ctx, req)
	}
	reply := fmt.Sprintf("reply:%s:%s:%s", strings.TrimSpace(m.providerName), strings.TrimSpace(m.regionName), req.Model)
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-gw-test",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &reply},
				},
				FinishReason: "stop",
			},
		},
		Usage: openai.Usage{
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		},
	}, nil
}

func (m *mockEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if m.streamFn != nil {
		return m.streamFn(ctx, req)
	}
	chunkCh := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	p1, p2 := "hello ", "gateway"
	finish := "stop"
	chunkCh <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-gw-stream",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{
			{Index: 0, Delta: openai.MessageDelta{Content: &p1}},
		},
	}
	chunkCh <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-gw-stream",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{
			{Index: 0, Delta: openai.MessageDelta{Content: &p2}, FinishReason: &finish},
		},
		Usage: &openai.Usage{PromptTokens: 4, CompletionTokens: 3, TotalTokens: 7},
	}
	close(chunkCh)
	close(errCh)
	return chunkCh, errCh
}

func (m *mockEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("not implemented")
}
func (m *mockEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		AllowUnauthenticated: true,
		RetryInterval:        "1m",
		PingInterval:         "0",
		ShutdownTimeout:      "5s",
		FileStorageDir:       t.TempDir(),
		EnableMetrics:        true,
	}
}

func makeChatReq(model, prompt string) *openai.ChatCompletionRequest {
	return &openai.ChatCompletionRequest{
		Model: model,
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &prompt},
			},
		},
	}
}

func TestModeA_DirectGo_ChatAndStream(t *testing.T) {
	ep := &mockEndpoint{providerName: "inproc", regionName: "local"}
	origCfg := testConfig(t)
	origCfg.Port = 8080

	svc, err := gateway.NewBuilder().
		WithConfig(origCfg).
		WithPort(9090).
		WithEndpoint(ep, "gpt-test").
		WithLogger(zap.NewNop().Sugar()).
		Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc.Close(context.Background())) }()

	// Caller's config must never be mutated, and returned Config() must be a safe copy.
	assert.Equal(t, 8080, origCfg.Port)
	cfgCopy := svc.Config()
	require.NotNil(t, cfgCopy)
	assert.Equal(t, 9090, cfgCopy.Port)
	cfgCopy.Port = 1234
	assert.Equal(t, 9090, svc.Config().Port)
	assert.NotNil(t, svc.Proxy())
	assert.Equal(t, "", svc.URL())
	assert.Equal(t, "", svc.Addr())

	// Non-streaming completion.
	resp, err := svc.ChatCompletion(context.Background(), makeChatReq("gpt-test", "hi"))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	require.NotNil(t, resp.Choices[0].Message.Content)
	require.NotNil(t, resp.Choices[0].Message.Content.String)
	assert.Equal(t, "reply:inproc:local:gpt-test", *resp.Choices[0].Message.Content.String)

	// Streaming completion.
	chunkCh, errCh := svc.ChatCompletionStream(context.Background(), makeChatReq("gpt-test", "stream"))
	var sb strings.Builder
	for chunk := range chunkCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				sb.WriteString(*ch.Delta.Content)
			}
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "hello gateway", sb.String())

	// Dynamic endpoint registration on running Service.
	ep2 := &mockEndpoint{providerName: "dynamic", regionName: "us-east"}
	require.NoError(t, svc.RegisterEndpoint(ep2, "dyn-model"))
	resp2, err := svc.ChatCompletion(context.Background(), makeChatReq("dyn-model", "hello"))
	require.NoError(t, err)
	assert.Equal(t, "reply:dynamic:us-east:dyn-model", *resp2.Choices[0].Message.Content.String)

	// Close transitions to stateClosed; subsequent Mode A calls fail closed with ErrClosed.
	require.NoError(t, svc.Close(context.Background()))
	assert.GreaterOrEqual(t, ep.shutdownCount.Load(), int32(1))
	assert.GreaterOrEqual(t, ep2.shutdownCount.Load(), int32(1))

	_, err = svc.ChatCompletion(context.Background(), makeChatReq("gpt-test", "after-close"))
	assert.ErrorIs(t, err, gateway.ErrClosed)

	cCh, eCh := svc.ChatCompletionStream(context.Background(), makeChatReq("gpt-test", "after-close"))
	_, ok := <-cCh
	assert.False(t, ok)
	assert.ErrorIs(t, <-eCh, gateway.ErrClosed)

	assert.ErrorIs(t, svc.RegisterEndpoint(ep, "gpt-test"), gateway.ErrClosed)
	assert.ErrorIs(t, svc.Reload(context.Background()), gateway.ErrClosed)
}

func TestModeB_InProcessHTTP_FullSurfaceAndSSE(t *testing.T) {
	chunk1Sent := make(chan struct{})
	releaseChunk2 := make(chan struct{})
	streamCtxDone := make(chan struct{})

	ep := &mockEndpoint{
		providerName: "inproc",
		regionName:   "local",
		streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse)
			errCh := make(chan error, 1)
			go func() {
				defer close(errCh)
				defer close(ch)
				p1, p2 := "part-1", "part-2"
				finish := "stop"
				select {
				case ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-sse",
					Object:  "chat.completion.chunk",
					Created: time.Now().Unix(),
					Model:   req.Model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p1}}},
				}:
					select {
					case <-chunk1Sent:
					default:
						close(chunk1Sent)
					}
				case <-ctx.Done():
					close(streamCtxDone)
					return
				}

				select {
				case <-releaseChunk2:
					select {
					case ch <- &openai.ChatCompletionStreamResponse{
						Id:      "chatcmpl-sse",
						Object:  "chat.completion.chunk",
						Created: time.Now().Unix(),
						Model:   req.Model,
						Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p2}, FinishReason: &finish}},
					}:
					case <-ctx.Done():
						close(streamCtxDone)
					}
				case <-ctx.Done():
					close(streamCtxDone)
				}
			}()
			return ch, errCh
		},
	}

	cfg := testConfig(t)
	cfg.AllowUnauthenticated = false
	cfg.OgemApiKey = "sk-ogem-client"
	cfg.MasterApiKey = "sk-ogem-master"
	cfg.EnableVirtualKeys = true
	cfg.EnableTenancyAPI = true
	cfg.EnableCache = true
	cfg.EnableCacheAPI = true
	cfg.AllowedOrigins = []string{"https://app.example.com"}

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithEndpoint(ep, "gpt-stream").
		Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc.Close(context.Background())) }()

	require.NotNil(t, svc.Handler())
	require.NotNil(t, svc.RoundTripper())
	client := svc.HTTPClient()
	require.NotNil(t, client)

	doReq := func(method, rawURL string, body string, headers map[string]string) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, reqErr := http.NewRequestWithContext(context.Background(), method, rawURL, reader)
		require.NoError(t, reqErr)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, doErr := client.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// 1. Operational probes (/healthz, /readyz, /health, /metrics).
	for _, probePath := range []string{"/healthz", "/readyz", "/health", "/metrics"} {
		resp := doReq(http.MethodGet, "http://ogem.local"+probePath, "", nil)
		_, _ = io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode, "probe %s", probePath)
	}

	// 2. Non-streaming OpenAI chat completion via /v1/chat/completions.
	chatPayload := `{"model":"gpt-stream","messages":[{"role":"user","content":"ping"}]}`
	resp := doReq(http.MethodPost, "http://ogem.local/v1/chat/completions", chatPayload, map[string]string{
		"Authorization": "Bearer sk-ogem-client",
		"Content-Type":  "application/json",
		"Origin":        "https://app.example.com",
	})
	rawBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "https://app.example.com", resp.Header.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, string(rawBody), "reply:inproc:local:gpt-stream")

	// 3. OpenRouter drop-in alias /api/v1/chat/completions (including RawPath).
	resp = doReq(http.MethodPost, "http://ogem.local/api/v1/chat/completions", chatPayload, map[string]string{
		"Authorization": "Bearer sk-ogem-client",
		"Content-Type":  "application/json",
	})
	rawBody, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(rawBody), "reply:inproc:local:gpt-stream")

	// RawPath rewrite branch for /api/v1/models/<escaped-id>.
	rawPathReq := &http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme:  "http",
			Host:    "ogem.local",
			Path:    "/api/v1/models/gpt-stream",
			RawPath: "/api/v1/models/gpt-stream",
		},
		Header: http.Header{"Authorization": []string{"Bearer sk-ogem-client"}},
	}
	resp, err = svc.RoundTripper().RoundTrip(rawPathReq)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Confirm /api/v1/keys does NOT expose control-plane endpoints.
	resp = doReq(http.MethodGet, "http://ogem.local/api/v1/keys", "", map[string]string{
		"Authorization": "Bearer sk-ogem-master",
	})
	_, _ = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// 4. Anthropic /v1/messages endpoint.
	anthropicPayload := `{"model":"gpt-stream","max_tokens":64,"messages":[{"role":"user","content":"hello claude"}]}`
	resp = doReq(http.MethodPost, "http://ogem.local/v1/messages", anthropicPayload, map[string]string{
		"x-api-key":         "sk-ogem-client",
		"anthropic-version": "2023-06-01",
		"Content-Type":      "application/json",
	})
	rawBody, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(rawBody), "reply:inproc:local:gpt-stream")

	// 5. OpenRouter /v1/credits endpoint.
	resp = doReq(http.MethodGet, "http://ogem.local/v1/credits", "", map[string]string{
		"Authorization": "Bearer sk-ogem-client",
	})
	_, _ = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// 6. Control-plane /admin (master-key guarded, NO CORS headers).
	resp = doReq(http.MethodGet, "http://ogem.local/admin", "", map[string]string{
		"Authorization": "Bearer sk-ogem-master",
		"Origin":        "https://app.example.com",
	})
	_, _ = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"))

	// Control-plane keys, tenancy, cache, and method-not-allowed guards.
	controlAndMethodCases := []struct {
		method     string
		path       string
		auth       string
		wantStatus int
	}{
		{http.MethodGet, "/v1/keys", "Bearer sk-ogem-master", http.StatusOK},
		{http.MethodPut, "/v1/keys", "Bearer sk-ogem-master", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/keys/nonexistent", "Bearer sk-ogem-master", http.StatusMethodNotAllowed},
		{http.MethodPut, "/v1/keys/nonexistent", "Bearer sk-ogem-master", http.StatusBadRequest},
		{http.MethodGet, "/v1/keys/nonexistent", "Bearer sk-ogem-master", http.StatusNotFound},
		{http.MethodDelete, "/v1/keys/nonexistent", "Bearer sk-ogem-master", http.StatusInternalServerError},
		{http.MethodPost, "/v1/keys", "Bearer sk-ogem-master", http.StatusBadRequest},
		{http.MethodGet, "/tenants", "Bearer sk-ogem-master", http.StatusOK},
		{http.MethodGet, "/cache/stats", "Bearer sk-ogem-master", http.StatusOK},
		{http.MethodPut, "/v1/responses/resp-1", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/responses/resp-1", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodDelete, "/v1/responses/resp-1", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodPut, "/v1/files", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/files", "Bearer sk-ogem-client", http.StatusOK},
		{http.MethodPost, "/v1/files", "Bearer sk-ogem-client", http.StatusBadRequest},
		{http.MethodPut, "/v1/files/file-1", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/files/file-1", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodDelete, "/v1/files/file-1", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodPost, "/v1/files/file-1/content", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/files/file-1/content", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodPut, "/v1/fine_tuning/jobs", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/fine_tuning/jobs", "Bearer sk-ogem-client", http.StatusServiceUnavailable},
		{http.MethodPost, "/v1/fine_tuning/jobs", "Bearer sk-ogem-client", http.StatusBadRequest},
		{http.MethodPut, "/v1/fine_tuning/jobs/ft-1", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/fine_tuning/jobs/ft-1", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodGet, "/v1/fine_tuning/jobs/ft-1/cancel", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/fine_tuning/jobs/ft-1/cancel", "Bearer sk-ogem-client", http.StatusNotFound},
		{http.MethodPut, "/v1/batches", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/batches", "Bearer sk-ogem-client", http.StatusServiceUnavailable},
		{http.MethodPost, "/v1/batches", "Bearer sk-ogem-client", http.StatusBadRequest},
		{http.MethodPut, "/v1/batches/batch-1", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/batches/batch-1", "Bearer sk-ogem-client", http.StatusServiceUnavailable},
		{http.MethodGet, "/v1/batches/batch-1/cancel", "Bearer sk-ogem-client", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/batches/batch-1/cancel", "Bearer sk-ogem-client", http.StatusServiceUnavailable},
	}
	for _, tc := range controlAndMethodCases {
		r := doReq(tc.method, "http://ogem.local"+tc.path, "", map[string]string{"Authorization": tc.auth})
		_, _ = io.ReadAll(r.Body)
		require.NoError(t, r.Body.Close())
		assert.Equal(t, tc.wantStatus, r.StatusCode, "%s %s", tc.method, tc.path)
	}

	// 7. Live incremental SSE streaming (chunk 1 arrives BEFORE chunk 2 is released!).
	streamPayload := `{"model":"gpt-stream","stream":true,"messages":[{"role":"user","content":"sse"}]}`
	sseResp := doReq(http.MethodPost, "http://ogem.local/v1/chat/completions", streamPayload, map[string]string{
		"Authorization": "Bearer sk-ogem-client",
		"Content-Type":  "application/json",
	})
	defer func() { _ = sseResp.Body.Close() }()
	assert.Equal(t, http.StatusOK, sseResp.StatusCode)
	assert.Contains(t, sseResp.Header.Get("Content-Type"), "text/event-stream")

	scanner := bufio.NewScanner(sseResp.Body)
	var firstLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			firstLine = line
			break
		}
	}
	require.NoError(t, scanner.Err())
	assert.Contains(t, firstLine, "part-1")

	// Release second chunk and verify stream completes with [DONE].
	close(releaseChunk2)
	var rest strings.Builder
	for scanner.Scan() {
		rest.WriteString(scanner.Text())
		rest.WriteByte('\n')
	}
	require.NoError(t, scanner.Err())
	assert.Contains(t, rest.String(), "part-2")
	assert.Contains(t, rest.String(), "data: [DONE]")
}

func TestModeB_InProcessSSE_EarlyBodyCloseCancelsHandler(t *testing.T) {
	handlerCancelled := make(chan struct{})
	handlerExited := make(chan struct{})

	ep := &mockEndpoint{
		providerName: "cancel-prov",
		regionName:   "local",
		streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse)
			errCh := make(chan error, 1)
			go func() {
				defer close(handlerExited)
				defer close(errCh)
				defer close(ch)
				first := "chunk-0"
				select {
				case ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-cancel",
					Object:  "chat.completion.chunk",
					Created: time.Now().Unix(),
					Model:   req.Model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &first}}},
				}:
				case <-ctx.Done():
					close(handlerCancelled)
					return
				}
				<-ctx.Done()
				close(handlerCancelled)
			}()
			return ch, errCh
		},
	}

	svc, err := gateway.NewBuilder().
		WithConfig(testConfig(t)).
		WithEndpoint(ep, "cancel-model").
		Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc.Close(context.Background())) }()

	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"http://ogem.local/v1/chat/completions",
		strings.NewReader(`{"model":"cancel-model","stream":true,"messages":[{"role":"user","content":"stop early"}]}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := svc.HTTPClient().Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Read first SSE event, then close Body immediately.
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, line, "chunk-0")

	require.NoError(t, resp.Body.Close())

	select {
	case <-handlerCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected request context to cancel promptly when Response.Body.Close is called")
	}
	select {
	case <-handlerExited:
	case <-time.After(3 * time.Second):
		t.Fatal("expected streaming goroutine to terminate promptly without leaking")
	}
}

func TestRoundTripper_EdgeCasesAndPanicRecovery(t *testing.T) {
	t.Run("nil handler and invalid requests", func(t *testing.T) {
		rt := gateway.NewInProcessRoundTripper(nil)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/", strings.NewReader("x"))
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err)
		assert.Nil(t, resp)

		okRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		resp, err = okRT.RoundTrip(nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err)
		assert.Nil(t, resp)

		resp, err = okRT.RoundTrip(&http.Request{})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err)
		assert.Nil(t, resp)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		cReq, err := http.NewRequestWithContext(canceledCtx, http.MethodGet, "http://example.com/", nil)
		require.NoError(t, err)
		resp, err = okRT.RoundTrip(cReq)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
	})

	t.Run("request normalization, Content-Length, Flush, empty body, and race-free header snapshot", func(t *testing.T) {
		var sawMethod, sawScheme, sawHost, sawRemote, sawURI string
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawMethod = r.Method
			sawScheme = r.URL.Scheme
			sawHost = r.Host
			sawRemote = r.RemoteAddr
			sawURI = r.RequestURI

			// Invalid and interim status codes are ignored.
			w.WriteHeader(50)
			w.WriteHeader(http.StatusContinue)

			w.Header().Set("X-Snapshot", "before")
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusCreated)
			// Duplicate WriteHeader must be ignored.
			w.WriteHeader(http.StatusTeapot)
			// Mutate header map after WriteHeader; must NOT race or change resp.Header.
			w.Header().Set("X-Snapshot", "mutated-after")
			_, _ = w.Write([]byte("hello"))
		})

		rt := gateway.NewInProcessRoundTripper(h)
		req := &http.Request{URL: &url.URL{Path: "/test", RawQuery: "a=1"}}
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, http.StatusCreated, resp.StatusCode)
		assert.Equal(t, "201 Created", resp.Status)
		assert.Equal(t, int64(5), resp.ContentLength)
		assert.Equal(t, "before", resp.Header.Get("X-Snapshot"))
		assert.Equal(t, "hello", string(body))
		assert.Equal(t, http.MethodGet, sawMethod)
		assert.Equal(t, "http", sawScheme)
		assert.Equal(t, "in-process.ogem.local", sawHost)
		assert.Equal(t, "127.0.0.1:0", sawRemote)
		assert.Equal(t, "/test?a=1", sawURI)
	})

	t.Run("implicit 200 on silent handler, Write without WriteHeader, and Flush before WriteHeader", func(t *testing.T) {
		silentRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
		resp, err := silentRT.RoundTrip(&http.Request{URL: &url.URL{Path: "/silent"}})
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, b)
		assert.Equal(t, int64(-1), resp.ContentLength)

		writeOnlyRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("plain text"))
		}))
		resp, err = writeOnlyRT.RoundTrip(&http.Request{URL: &url.URL{Path: "/write"}})
		require.NoError(t, err)
		b, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/plain")
		assert.Equal(t, "plain text", string(b))

		flushFirstRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("flushed"))
		}))
		resp, err = flushFirstRT.RoundTrip(&http.Request{URL: &url.URL{Path: "/flush"}})
		require.NoError(t, err)
		b, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "flushed", string(b))
	})

	t.Run("panic before and after WriteHeader never hangs", func(t *testing.T) {
		beforeRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic("boom before header")
		}))
		resp, err := beforeRT.RoundTrip(&http.Request{URL: &url.URL{Path: "/panic-before"}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom before header")

		afterRT := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			panic("boom mid-stream")
		}))
		resp, err = afterRT.RoundTrip(&http.Request{URL: &url.URL{Path: "/panic-after"}})
		require.NoError(t, err)
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Error(t, readErr)
		assert.Contains(t, readErr.Error(), "boom mid-stream")
	})

	t.Run("context canceled while waiting for response headers", func(t *testing.T) {
		handlerDone := make(chan struct{})
		rt := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			defer close(handlerDone)
			<-r.Context().Done()
		}))

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ogem.local/slow", nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, context.DeadlineExceeded)

		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not exit after client context cancellation")
		}
	})
}

func TestModeC_EmbeddedServer_StartRunCloseLifecycle(t *testing.T) {
	ep := &mockEndpoint{providerName: "netprov", regionName: "local"}
	cfg := testConfig(t)
	cfg.PingInterval = "20ms"

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithListenAddr("127.0.0.1:0").
		WithEndpoint(ep, "net-model").
		Build(context.Background())
	require.NoError(t, err)

	baseURL, err := svc.Start(context.Background())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(baseURL, "http://127.0.0.1:"))
	assert.Equal(t, baseURL, svc.URL())
	assert.NotEmpty(t, svc.Addr())

	// Double Start fails with ErrAlreadyStarted.
	_, err = svc.Start(context.Background())
	assert.ErrorIs(t, err, gateway.ErrAlreadyStarted)

	// Live TCP request against /healthz and /v1/chat/completions.
	httpClient := &http.Client{Timeout: 5 * time.Second}
	healthReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/healthz", nil)
	require.NoError(t, err)
	healthResp, err := httpClient.Do(healthReq)
	require.NoError(t, err)
	_, _ = io.ReadAll(healthResp.Body)
	require.NoError(t, healthResp.Body.Close())
	assert.Equal(t, http.StatusOK, healthResp.StatusCode)

	chatReq, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		baseURL+"/v1/chat/completions",
		strings.NewReader(`{"model":"net-model","messages":[{"role":"user","content":"over tcp"}]}`),
	)
	require.NoError(t, err)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := httpClient.Do(chatReq)
	require.NoError(t, err)
	body, err := io.ReadAll(chatResp.Body)
	require.NoError(t, err)
	require.NoError(t, chatResp.Body.Close())
	assert.Equal(t, http.StatusOK, chatResp.StatusCode)
	assert.Contains(t, string(body), "reply:netprov:local:net-model")

	// Ping loop should have fired at least once.
	require.Eventually(t, func() bool {
		return ep.pingCount.Load() >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// Idempotent Close (including concurrent Close calls and nil ctx).
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, svc.Close(context.Background()))
		}()
	}
	wg.Wait()
	var nilCtx context.Context
	assert.NoError(t, svc.Close(nilCtx))

	// Start after Close fails with ErrClosed.
	_, err = svc.Start(context.Background())
	assert.ErrorIs(t, err, gateway.ErrClosed)
}

func TestModeC_Run_ContextCancelAndWildcardURL(t *testing.T) {
	ep := &mockEndpoint{providerName: "runprov", regionName: "local"}
	cfg := testConfig(t)
	cfg.PingInterval = "20ms"

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithListenAddr(":0").
		WithDisablePingLoop(true).
		WithEndpoint(ep, "run-model").
		Build(context.Background())
	require.NoError(t, err)

	runCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Run(runCtx)
	}()

	require.Eventually(t, func() bool {
		return svc.URL() != ""
	}, 2*time.Second, 5*time.Millisecond)

	// Wildcard :0 must normalize to http://127.0.0.1:<port>.
	assert.True(t, strings.HasPrefix(svc.URL(), "http://127.0.0.1:"), "got URL %q", svc.URL())
	assert.Zero(t, ep.pingCount.Load(), "ping loop should be disabled")

	cancel()
	select {
	case runErr := <-errCh:
		assert.NoError(t, runErr)
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit after context cancellation")
	}

	// Run after Close fails with ErrClosed.
	assert.ErrorIs(t, svc.Run(context.Background()), gateway.ErrClosed)
}

func TestModeC_StartDefaultsAndErrors(t *testing.T) {
	// Default listen addr when Port==0 and ListenAddr=="" is 127.0.0.1:0.
	svc, err := gateway.NewBuilder().
		WithConfig(testConfig(t)).
		Build(context.Background())
	require.NoError(t, err)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = svc.Start(canceledCtx)
	assert.ErrorIs(t, err, context.Canceled)

	urlStr, err := svc.Start(context.Background())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(urlStr, "http://127.0.0.1:"))
	require.NoError(t, svc.Close(context.Background()))

	// Invalid listen address returns listen error.
	badListenSvc, err := gateway.NewBuilder().
		WithConfig(testConfig(t)).
		WithListenAddr("invalid-host-without-port").
		Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, badListenSvc.Close(context.Background())) }()
	_, err = badListenSvc.Start(context.Background())
	require.Error(t, err)

	// Port-based listen address (find a free port then release).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	freePort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	portSvc, err := gateway.NewBuilder().
		WithConfig(testConfig(t)).
		WithPort(freePort).
		Build(context.Background())
	require.NoError(t, err)
	u, err := portSvc.Start(context.Background())
	require.NoError(t, err)
	assert.Contains(t, u, fmt.Sprintf(":%d", freePort))
	require.NoError(t, portSvc.Close(context.Background()))
}

func TestBuilder_MiddlewareOrderTracingAndImmutability(t *testing.T) {
	var order []string
	mw1 := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "mw1-before")
			w.Header().Set("X-MW1", "1")
			next.ServeHTTP(w, r)
			order = append(order, "mw1-after")
		})
	}
	mw2 := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "mw2-before")
			w.Header().Set("X-MW2", "2")
			next.ServeHTTP(w, r)
			order = append(order, "mw2-after")
		})
	}

	cfg := testConfig(t)
	cfg.EnableOTelTracing = true
	cfg.OTelServiceName = "ogem-gateway-test"

	// Verify Builder immutability when branching from a shared base.
	base := gateway.NewBuilder().WithConfig(cfg)
	b1 := base.WithMiddleware(mw1).WithMiddleware(nil).WithMiddleware(mw2)
	b2 := base.WithDisableTracing(true)

	svc1, err := b1.Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc1.Close(context.Background())) }()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://ogem.local/healthz", nil)
	require.NoError(t, err)
	resp, err := svc1.HTTPClient().Do(req)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "1", resp.Header.Get("X-MW1"))
	assert.Equal(t, "2", resp.Header.Get("X-MW2"))
	assert.Equal(t, []string{"mw1-before", "mw2-before", "mw2-after", "mw1-after"}, order)

	// b2 branched from base, so it must NOT have mw1/mw2 and tracing is disabled.
	svc2, err := b2.Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc2.Close(context.Background())) }()

	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://ogem.local/healthz", nil)
	require.NoError(t, err)
	resp2, err := svc2.HTTPClient().Do(req2)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp2.Body)
	require.NoError(t, resp2.Body.Close())
	assert.Empty(t, resp2.Header.Get("X-MW1"))
	assert.Empty(t, resp2.Header.Get("X-MW2"))
}

func TestBuilder_AutoDiscoverAndConfigPathReload(t *testing.T) {
	t.Run("WithAutoDiscover", func(t *testing.T) {
		t.Setenv("FILE_STORAGE_DIR", t.TempDir())
		t.Setenv("OPENAI_API_KEY", "sk-test-autodiscover-key")
		t.Setenv("ALLOW_UNAUTHENTICATED", "true")

		svc, err := gateway.NewBuilder().
			WithAutoDiscover(true).
			WithDetectLocal(false).
			WithPort(8123).
			WithDisablePingLoop(true).
			Build(context.Background())
		require.NoError(t, err)
		defer func() { assert.NoError(t, svc.Close(context.Background())) }()

		cfg := svc.Config()
		require.NotNil(t, cfg)
		assert.True(t, cfg.AutoDiscover)
		assert.False(t, cfg.DetectLocal)
		assert.Equal(t, 8123, cfg.Port)
		assert.Contains(t, cfg.Providers, "openai")
	})

	t.Run("missing default config.yaml triggers zero-config auto-discover", func(t *testing.T) {
		origWD, err := os.Getwd()
		require.NoError(t, err)
		tmpWD := t.TempDir()
		require.NoError(t, os.Chdir(tmpWD))
		t.Cleanup(func() {
			assert.NoError(t, os.Chdir(origWD))
		})

		unsetEnv(t, "CONFIG_SOURCE")
		unsetEnv(t, "AUTO_DISCOVER")
		t.Setenv("FILE_STORAGE_DIR", t.TempDir())

		var nilCtx context.Context
		svc, err := gateway.NewBuilder().Build(nilCtx) // nil ctx uses Background()
		require.NoError(t, err)
		defer func() { assert.NoError(t, svc.Close(context.Background())) }()
		assert.True(t, svc.Config().AutoDiscover)
	})

	t.Run("WithConfigPath and Reload", func(t *testing.T) {
		dir := t.TempDir()
		storageDir := filepath.Join(dir, "files")
		cfgPath := filepath.Join(dir, "config.yaml")

		yamlV1 := fmt.Sprintf(`
port: 8081
allow_unauthenticated: true
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: %q
model_aliases:
  fast-alias: "reloaded-model"
`, storageDir)
		require.NoError(t, os.WriteFile(cfgPath, []byte(yamlV1), 0o600))

		unsetEnv(t, "CONFIG_SOURCE")
		unsetEnv(t, "AUTO_DISCOVER")

		ep := &mockEndpoint{providerName: "reload-prov", regionName: "local"}
		svc, err := gateway.NewBuilder().
			WithConfigPath(cfgPath).
			WithPort(8082).
			WithEndpoint(ep, "reloaded-model", "reloaded-model-v2").
			Build(context.Background())
		require.NoError(t, err)
		defer func() { assert.NoError(t, svc.Close(context.Background())) }()

		assert.Equal(t, 8082, svc.Config().Port)

		resp, err := svc.ChatCompletion(context.Background(), makeChatReq("fast-alias", "v1"))
		require.NoError(t, err)
		assert.Equal(t, "reply:reload-prov:local:reloaded-model", *resp.Choices[0].Message.Content.String)

		// Update YAML alias target on disk and hot-reload.
		yamlV2 := fmt.Sprintf(`
port: 8081
allow_unauthenticated: true
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: %q
model_aliases:
  fast-alias: "reloaded-model-v2"
`, storageDir)
		require.NoError(t, os.WriteFile(cfgPath, []byte(yamlV2), 0o600))

		require.NoError(t, svc.Reload(context.Background()))
		resp2, err := svc.ChatCompletion(context.Background(), makeChatReq("fast-alias", "v2"))
		require.NoError(t, err)
		assert.Equal(t, "reply:reload-prov:local:reloaded-model-v2", *resp2.Choices[0].Message.Content.String)
	})
}

func TestBuilder_FailClosedValidationAndHelpers(t *testing.T) {
	t.Run("invalid ports", func(t *testing.T) {
		_, err := gateway.NewBuilder().WithConfig(testConfig(t)).WithPort(-1).Build(context.Background())
		require.Error(t, err)

		_, err = gateway.NewBuilder().WithConfig(testConfig(t)).WithPort(70000).Build(context.Background())
		require.Error(t, err)

		badCfg := testConfig(t)
		badCfg.Port = 70000
		_, err = gateway.NewBuilder().WithConfig(badCfg).Build(context.Background())
		require.Error(t, err)
	})

	t.Run("invalid endpoints", func(t *testing.T) {
		_, err := gateway.NewBuilder().WithConfig(testConfig(t)).WithEndpoint(nil, "m").Build(context.Background())
		require.Error(t, err)

		_, err = gateway.NewBuilder().WithConfig(testConfig(t)).WithEndpoint(&mockEndpoint{providerName: "   ", regionName: "r"}, "m").Build(context.Background())
		require.Error(t, err)

		_, err = gateway.NewBuilder().WithConfig(testConfig(t)).WithEndpoint(&mockEndpoint{providerName: "p", regionName: ""}, "m").Build(context.Background())
		require.Error(t, err)
	})

	t.Run("config load, auth manager, proxy server, and state manager failures", func(t *testing.T) {
		unsetEnv(t, "CONFIG_SOURCE")
		unsetEnv(t, "AUTO_DISCOVER")
		_, err := gateway.NewBuilder().WithConfigPath(filepath.Join(t.TempDir(), "missing.yaml")).Build(context.Background())
		require.Error(t, err)

		// Invalid KeyStorePath fails auth manager creation and cleans up state.
		badKeyCfg := testConfig(t)
		badKeyCfg.EnableVirtualKeys = true
		badKeyCfg.KeyStorePath = t.TempDir() // directory path instead of file triggers error on load/create
		// Create a file inside a non-directory path to reliably fail NewFileKeyStore:
		blocker := filepath.Join(t.TempDir(), "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		badKeyCfg.KeyStorePath = filepath.Join(blocker, "keys.json")
		_, err = gateway.NewBuilder().WithConfig(badKeyCfg).Build(context.Background())
		require.Error(t, err)

		// Invalid RetryInterval fails NewProxyServer and cleans up state.
		badRetryCfg := testConfig(t)
		badRetryCfg.RetryInterval = "not-a-duration"
		_, err = gateway.NewBuilder().WithConfig(badRetryCfg).Build(context.Background())
		require.Error(t, err)

		// Custom state manager injection works cleanly.
		sm, cleanup := state.NewMemoryManager(1 << 20)
		defer cleanup()
		svc, err := gateway.NewBuilder().
			WithConfig(testConfig(t)).
			WithStateManager(sm).
			Build(context.Background())
		require.NoError(t, err)
		require.NoError(t, svc.Close(context.Background()))
	})

	t.Run("BuildHTTPHandler nil proxy, NewHTTPServer defaults, SetupStateManager, nil Service", func(t *testing.T) {
		mwCalled := false
		h := gateway.BuildHTTPHandler(nil, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mwCalled = true
				next.ServeHTTP(w, r)
			})
		})
		rt := gateway.NewInProcessRoundTripper(h)
		resp, err := rt.RoundTrip(&http.Request{URL: &url.URL{Path: "/v1/models"}})
		require.NoError(t, err)
		var errBody map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&errBody))
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.True(t, mwCalled)

		srv := gateway.NewHTTPServer("127.0.0.1:8080", h)
		assert.Equal(t, "127.0.0.1:8080", srv.Addr)
		assert.Equal(t, 10*time.Second, srv.ReadHeaderTimeout)
		assert.Equal(t, 120*time.Second, srv.IdleTimeout)
		assert.Equal(t, 1<<20, srv.MaxHeaderBytes)

		sm, memCleanup, valkeyClose, err := gateway.SetupStateManager("")
		require.NoError(t, err)
		require.NotNil(t, sm)
		require.NotNil(t, memCleanup)
		assert.Nil(t, valkeyClose)
		memCleanup()

		// Invalid Valkey address returns error.
		_, _, _, err = gateway.SetupStateManager("127.0.0.1:1")
		require.Error(t, err)

		// Nil Builder and nil Service defensive behavior.
		var nilBuilder *gateway.Builder
		fromNilSvc, err := nilBuilder.WithConfig(testConfig(t)).Build(context.Background())
		require.NoError(t, err)
		require.NoError(t, fromNilSvc.Close(context.Background()))

		var nilSvc *gateway.Service
		assert.Nil(t, nilSvc.Proxy())
		assert.Nil(t, nilSvc.Config())
		assert.Nil(t, nilSvc.Handler())
		assert.Nil(t, nilSvc.RoundTripper())
		assert.Nil(t, nilSvc.HTTPClient())
		assert.Equal(t, "", nilSvc.URL())
		assert.Equal(t, "", nilSvc.Addr())
		assert.NoError(t, nilSvc.Close(context.Background()))
		_, err = nilSvc.Start(context.Background())
		assert.ErrorIs(t, err, gateway.ErrClosed)
		_, err = nilSvc.ChatCompletion(context.Background(), makeChatReq("m", "hi"))
		assert.ErrorIs(t, err, gateway.ErrClosed)

		// Ensure no goroutine explosion across tests.
		_ = bytes.NewBuffer(nil)
		assert.Greater(t, runtime.NumGoroutine(), 0)
	})
}

type gwMegaEndpoint struct {
	*mockEndpoint
}

func (g *gwMegaEndpoint) GenerateEmbedding(_ context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return &openai.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data:   []openai.EmbeddingObject{{Object: "embedding", Index: 0, Embedding: []float32{0.5, 0.25}}},
		Usage:  openai.EmbeddingUsage{PromptTokens: 4, TotalTokens: 4},
	}, nil
}

func (g *gwMegaEndpoint) GenerateImage(_ context.Context, _ *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	b64 := "aW1n"
	return &openai.ImageGenerationResponse{Created: 1, Data: []openai.ImageData{{B64JSON: &b64}}}, nil
}

func (g *gwMegaEndpoint) DeleteModel(_ context.Context, _ string) error { return nil }

func (g *gwMegaEndpoint) ProxyRealtimeREST(_ context.Context, subpath, _ string, _ []byte) ([]byte, string, int, error) {
	return []byte(`{"ok":true,"subpath":"` + subpath + `"}`), "application/json", http.StatusOK, nil
}

func (g *gwMegaEndpoint) ListFineTuningJobEvents(_ context.Context, _ string, _ *string, _ *int32) (*openai.FineTuningJobEventList, error) {
	return &openai.FineTuningJobEventList{Object: "list", Data: []openai.FineTuningJobEvent{{ID: "ev-1"}}}, nil
}

func (g *gwMegaEndpoint) ListFineTuningJobCheckpoints(_ context.Context, _ string, _ *string, _ *int32) (*openai.FineTuningJobCheckpointList, error) {
	return &openai.FineTuningJobCheckpointList{Object: "list", Data: []openai.FineTuningJobCheckpoint{{ID: "ck-1"}}}, nil
}

func (g *gwMegaEndpoint) PauseFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	return &openai.FineTuningJob{ID: jobID, Status: "paused"}, nil
}

func (g *gwMegaEndpoint) ResumeFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	return &openai.FineTuningJob{ID: jobID, Status: "running"}, nil
}

func (g *gwMegaEndpoint) CreateMessageBatch(_ context.Context, _ []byte, _ string) ([]byte, error) {
	return []byte(`{"id":"msgbatch_gw_1","type":"message_batch","processing_status":"in_progress"}`), nil
}

func (g *gwMegaEndpoint) ListMessageBatches(_ context.Context, _, _ string) ([]byte, error) {
	return []byte(`{"data":[{"id":"msgbatch_gw_1"}],"has_more":false}`), nil
}

func (g *gwMegaEndpoint) GetMessageBatch(_ context.Context, id, _ string) ([]byte, error) {
	return []byte(`{"id":"` + id + `","type":"message_batch"}`), nil
}

func (g *gwMegaEndpoint) DeleteMessageBatch(_ context.Context, id, _ string) ([]byte, error) {
	return []byte(`{"id":"` + id + `","type":"message_batch_deleted"}`), nil
}

func (g *gwMegaEndpoint) CancelMessageBatch(_ context.Context, id, _ string) ([]byte, error) {
	return []byte(`{"id":"` + id + `","type":"message_batch","processing_status":"canceling"}`), nil
}

func (g *gwMegaEndpoint) GetMessageBatchResults(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("{\"custom_id\":\"1\"}\n")), nil
}

func (g *gwMegaEndpoint) CreateResponse(_ context.Context, _ []byte) ([]byte, error) {
	return []byte(`{"id":"resp_gw_nat","object":"response","status":"completed"}`), nil
}

func (g *gwMegaEndpoint) CreateResponseStream(_ context.Context, _ []byte) (io.ReadCloser, string, error) {
	return io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_gw_s\",\"status\":\"completed\"}}\n\n")), "text/event-stream", nil
}

func (g *gwMegaEndpoint) CompactResponse(_ context.Context, _ []byte) ([]byte, error) {
	return []byte(`{"id":"resp_gw_compact","object":"response.compaction","output":[]}`), nil
}

var (
	_ provider.ModelDeleteEndpoint        = (*gwMegaEndpoint)(nil)
	_ provider.RealtimeRESTEndpoint       = (*gwMegaEndpoint)(nil)
	_ provider.FineTuningExtendedEndpoint = (*gwMegaEndpoint)(nil)
	_ provider.AnthropicBatchEndpoint     = (*gwMegaEndpoint)(nil)
	_ provider.ResponsesEndpoint          = (*gwMegaEndpoint)(nil)
)

func TestA3_GatewayRouteWiringHeadersAndIsolation(t *testing.T) {
	ep := &gwMegaEndpoint{mockEndpoint: &mockEndpoint{providerName: "openai", regionName: "openai"}}
	cfg := testConfig(t)
	cfg.AllowUnauthenticated = false
	cfg.OgemApiKey = "gw-api-key"
	cfg.MasterApiKey = "gw-master-key"
	cfg.EnableVirtualKeys = true
	cfg.AllowedOrigins = []string{"https://console.example.com"}

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithEndpoint(ep, "gpt-4o", "text-embedding-3-small", "gemini-2.5-flash", "imagen-3.0-generate-002").
		WithLogger(zap.NewNop().Sugar()).
		Build(context.Background())
	require.NoError(t, err)
	defer func() { assert.NoError(t, svc.Close(context.Background())) }()

	client := svc.HTTPClient()
	doReq := func(method, path string, body string, headers map[string]string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, reqErr := http.NewRequest(method, "http://ogem.local"+path, rdr)
		require.NoError(t, reqErr)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, doErr := client.Do(req)
		require.NoError(t, doErr)
		return resp
	}
	authHdr := map[string]string{"Authorization": "Bearer gw-api-key"}
	masterHdr := map[string]string{"Authorization": "Bearer gw-master-key"}

	t.Run("OperationalProbesAndCORSHeaders", func(t *testing.T) {
		for _, path := range []string{"/health/liveliness", "/health/liveness", "/health/readiness"} {
			resp := doReq(http.MethodGet, path, "", nil)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		}

		// CORS preflight allows new provider/MCP/OpenRouter/LiteLLM headers and exposes response headers
		pre := doReq(http.MethodOptions, "/v1/chat/completions", "", map[string]string{
			"Origin":                         "https://console.example.com",
			"Access-Control-Request-Method":  "POST",
			"Access-Control-Request-Headers": "anthropic-beta,mcp-protocol-version,openai-organization,x-goog-api-client,x-litellm-api-key,x-openrouter-title",
		})
		_ = pre.Body.Close()
		assert.Equal(t, "https://console.example.com", pre.Header.Get("Access-Control-Allow-Origin"))

		actual := doReq(http.MethodGet, "/v1/models", "", map[string]string{
			"Origin":        "https://console.example.com",
			"Authorization": "Bearer gw-api-key",
		})
		_ = actual.Body.Close()
		exposed := actual.Header.Get("Access-Control-Expose-Headers")
		assert.Contains(t, exposed, "Mcp-Session-Id")
		assert.Contains(t, exposed, "X-Request-Id")
	})

	t.Run("OpenRouterPrefixAndDiscoveryRoutes", func(t *testing.T) {
		// /api/v1/key -> OpenRouter {"data":{...}} envelope
		rKey := doReq(http.MethodGet, "/api/v1/key", "", authHdr)
		bKey, _ := io.ReadAll(rKey.Body)
		_ = rKey.Body.Close()
		require.Equal(t, http.StatusOK, rKey.StatusCode)
		assert.Contains(t, string(bKey), `"data":{`)

		// /api/v1/models -> OpenRouter per-token string pricing
		rMod := doReq(http.MethodGet, "/api/v1/models", "", authHdr)
		bMod, _ := io.ReadAll(rMod.Body)
		_ = rMod.Body.Close()
		require.Equal(t, http.StatusOK, rMod.StatusCode)
		assert.Contains(t, string(bMod), `"architecture":{`)

		// /api/v1/models/count, /api/v1/models/{author}/{slug}/endpoints, /api/v1/endpoints/zdr, /api/v1/embeddings/models
		for _, p := range []string{
			"/api/v1/models/count",
			"/api/v1/models/openai/gpt-4o/endpoints",
			"/api/v1/endpoints/zdr",
			"/api/v1/embeddings/models",
		} {
			r := doReq(http.MethodGet, p, "", authHdr)
			_ = r.Body.Close()
			assert.Equal(t, http.StatusOK, r.StatusCode, p)
		}

		// Method guard on /v1/models/.../endpoints & DELETE /v1/models/{id}
		rEP405 := doReq(http.MethodPost, "/v1/models/openai/gpt-4o/endpoints", "", authHdr)
		_ = rEP405.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, rEP405.StatusCode)

		rDel := doReq(http.MethodDelete, "/v1/models/ft:gpt-4o:1", "", authHdr)
		bDel, _ := io.ReadAll(rDel.Body)
		_ = rDel.Body.Close()
		require.Equal(t, http.StatusOK, rDel.StatusCode)
		assert.Contains(t, string(bDel), `"deleted":true`)

		rMod405 := doReq(http.MethodPut, "/v1/models/gpt-4o", "", authHdr)
		_ = rMod405.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, rMod405.StatusCode)
	})

	t.Run("ResponsesAnthropicGeminiRealtimeAndExactPathValidation", func(t *testing.T) {
		// Responses sub-endpoints + exact path validation
		rInTok := doReq(http.MethodPost, "/v1/responses/input_tokens", `{"model":"gpt-4o","input":"hi"}`, authHdr)
		_ = rInTok.Body.Close()
		assert.Equal(t, http.StatusOK, rInTok.StatusCode)

		rComp := doReq(http.MethodPost, "/v1/responses/compact", `{"model":"gpt-4o","input":"hi"}`, authHdr)
		_ = rComp.Body.Close()
		assert.Equal(t, http.StatusOK, rComp.StatusCode)

		rCreate := doReq(http.MethodPost, "/v1/responses", `{"model":"gpt-4o","input":"hello"}`, authHdr)
		var cr struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(rCreate.Body).Decode(&cr)
		_ = rCreate.Body.Close()
		require.Equal(t, http.StatusOK, rCreate.StatusCode)

		rItems := doReq(http.MethodGet, "/v1/responses/"+cr.ID+"/input_items", "", authHdr)
		_ = rItems.Body.Close()
		assert.Equal(t, http.StatusOK, rItems.StatusCode)

		rCancel := doReq(http.MethodPost, "/v1/responses/"+cr.ID+"/cancel", "", authHdr)
		_ = rCancel.Body.Close()
		assert.Equal(t, http.StatusOK, rCancel.StatusCode)

		// Exact 404 & 405 checks on /v1/responses/, /v1/files/, /v1/batches/, /v1/fine_tuning/jobs/
		for _, tc := range []struct {
			method string
			path   string
			want   int
		}{
			{http.MethodGet, "/v1/responses/", http.StatusNotFound},
			{http.MethodPut, "/v1/responses/r1", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/responses/r1/cancel", http.StatusMethodNotAllowed},
			{http.MethodPost, "/v1/responses/r1/input_items", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/responses/r1/unknown", http.StatusNotFound},
			{http.MethodGet, "/v1/responses/r1/a/b", http.StatusNotFound},
			{http.MethodGet, "/v1/responses//cancel", http.StatusNotFound},
			{http.MethodGet, "/v1/files/", http.StatusNotFound},
			{http.MethodGet, "/v1/files/f1/stray", http.StatusNotFound},
			{http.MethodPost, "/v1/files/f1/content", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/files/f1/a/b", http.StatusNotFound},
			{http.MethodGet, "/v1/batches/", http.StatusNotFound},
			{http.MethodGet, "/v1/batches/b1/stray", http.StatusNotFound},
			{http.MethodGet, "/v1/batches/b1/cancel", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/batches/b1/a/b", http.StatusNotFound},
			{http.MethodGet, "/v1/fine_tuning/jobs/", http.StatusNotFound},
			{http.MethodPost, "/v1/fine_tuning/jobs/j1/events", http.StatusMethodNotAllowed},
			{http.MethodPost, "/v1/fine_tuning/jobs/j1/checkpoints", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/pause", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/resume", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/unknown", http.StatusNotFound},
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/a/b", http.StatusNotFound},
			{http.MethodGet, "/v1/fine_tuning/jobs//events", http.StatusNotFound},
		} {
			r := doReq(tc.method, tc.path, "", authHdr)
			_ = r.Body.Close()
			assert.Equal(t, tc.want, r.StatusCode, "%s %s", tc.method, tc.path)
		}

		// Fine-tuning extended routes dispatch through gateway (OgemApiKey has RoleMaster on data plane)
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/events"},
			{http.MethodGet, "/v1/fine_tuning/jobs/j1/checkpoints"},
			{http.MethodPost, "/v1/fine_tuning/jobs/j1/pause"},
			{http.MethodPost, "/v1/fine_tuning/jobs/j1/resume"},
		} {
			r := doReq(tc.method, tc.path, "", authHdr)
			_ = r.Body.Close()
			assert.Equal(t, http.StatusOK, r.StatusCode, tc.path)
		}

		// Anthropic /v1/models (auth + format + 405), /v1/messages/batches*
		anthHdr := map[string]string{"x-api-key": "gw-api-key", "anthropic-version": "2023-06-01"}
		rAMod := doReq(http.MethodGet, "/v1/models", "", anthHdr)
		bAMod, _ := io.ReadAll(rAMod.Body)
		_ = rAMod.Body.Close()
		require.Equal(t, http.StatusOK, rAMod.StatusCode)
		assert.Contains(t, string(bAMod), `"display_name"`)

		rAMod1 := doReq(http.MethodGet, "/v1/models/gpt-4o", "", anthHdr)
		_ = rAMod1.Body.Close()
		assert.Equal(t, http.StatusOK, rAMod1.StatusCode)

		rAMod405 := doReq(http.MethodPut, "/v1/models/gpt-4o", "", anthHdr)
		_ = rAMod405.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, rAMod405.StatusCode)

		rBC := doReq(http.MethodPost, "/v1/messages/batches", `{"requests":[{"custom_id":"1","params":{"model":"gpt-4o"}}]}`, anthHdr)
		_ = rBC.Body.Close()
		assert.Equal(t, http.StatusOK, rBC.StatusCode)

		for _, tc := range []struct {
			method string
			path   string
			want   int
		}{
			{http.MethodGet, "/v1/messages/batches", http.StatusOK},
			{http.MethodPut, "/v1/messages/batches", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/messages/batches/msgbatch_gw_1", http.StatusOK},
			{http.MethodPost, "/v1/messages/batches/msgbatch_gw_1/cancel", http.StatusOK},
			{http.MethodGet, "/v1/messages/batches/msgbatch_gw_1/results", http.StatusOK},
			{http.MethodDelete, "/v1/messages/batches/msgbatch_gw_1", http.StatusOK},
			{http.MethodGet, "/v1/messages/batches/", http.StatusNotFound},
			{http.MethodPut, "/v1/messages/batches/b1", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/messages/batches/b1/cancel", http.StatusMethodNotAllowed},
			{http.MethodPost, "/v1/messages/batches/b1/results", http.StatusMethodNotAllowed},
			{http.MethodGet, "/v1/messages/batches/b1/unknown", http.StatusNotFound},
			{http.MethodGet, "/v1/messages/batches/b1/a/b", http.StatusNotFound},
		} {
			r := doReq(tc.method, tc.path, "", anthHdr)
			_ = r.Body.Close()
			assert.Equal(t, tc.want, r.StatusCode, "%s %s", tc.method, tc.path)
		}

		// Gemini stable POST /v1/models/{model}:{action}
		rGem := doReq(http.MethodPost, "/v1/models/gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, map[string]string{"x-goog-api-key": "gw-api-key"})
		_ = rGem.Body.Close()
		assert.Equal(t, http.StatusOK, rGem.StatusCode)

		// Realtime REST endpoints
		for _, sub := range []string{"client_secrets", "sessions", "transcription_sessions", "calls"} {
			r := doReq(http.MethodPost, "/v1/realtime/"+sub, `{"model":"gpt-4o"}`, authHdr)
			_ = r.Body.Close()
			assert.Equal(t, http.StatusOK, r.StatusCode, sub)
		}
	})

	t.Run("LiteLLMDropInAndControlPlaneIsolation", func(t *testing.T) {
		// Control-plane POST /key/generate: master allowed, NO CORS headers, non-POST 405, non-master 403
		rGen405 := doReq(http.MethodGet, "/key/generate", "", masterHdr)
		_ = rGen405.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, rGen405.StatusCode)

		rGen := doReq(http.MethodPost, "/key/generate", `{"key_alias":"lite-vk","models":["gpt-4o"]}`, map[string]string{
			"Authorization": "Bearer gw-master-key",
			"Origin":        "https://console.example.com",
		})
		var genBody struct {
			Key string `json:"key"`
		}
		_ = json.NewDecoder(rGen.Body).Decode(&genBody)
		_ = rGen.Body.Close()
		require.Equal(t, http.StatusOK, rGen.StatusCode)
		assert.Empty(t, rGen.Header.Get("Access-Control-Allow-Origin"), "/key/generate is control-plane and must never emit CORS")
		require.NotEmpty(t, genBody.Key)

		// Data-plane LiteLLM endpoints with x-litellm-api-key
		liteHdr := map[string]string{"x-litellm-api-key": genBody.Key}
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/model/info", ""},
			{http.MethodGet, "/v1/model/info", ""},
			{http.MethodGet, "/key/info", ""},
			{http.MethodPost, "/spend/calculate", `{"model":"gpt-4o","prompt_tokens":10,"completion_tokens":5}`},
			{http.MethodPost, "/utils/token_counter", `{"model":"gpt-4o","prompt":"hello"}`},
			{http.MethodPost, "/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`},
			{http.MethodPost, "/completions", `{"model":"gpt-4o","prompt":"hi"}`},
			{http.MethodPost, "/embeddings", `{"model":"gpt-4o","input":"hi"}`},
			{http.MethodGet, "/models", ""},
			{http.MethodPost, "/responses", `{"model":"gpt-4o","input":"hi"}`},
		} {
			r := doReq(tc.method, tc.path, tc.body, liteHdr)
			_ = r.Body.Close()
			assert.Equal(t, http.StatusOK, r.StatusCode, "%s %s", tc.method, tc.path)
		}
	})
}

func TestBuildHTTPHandler_AlertsAndPassthroughRoutes(t *testing.T) {
	var (
		upstreamMu     sync.Mutex
		upstreamPath   string
		upstreamAPIKey string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamMu.Lock()
		upstreamPath = r.URL.Path
		upstreamAPIKey = r.Header.Get("X-Upstream-Secret")
		upstreamMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"proxied":true}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{ //nolint:gosec // synthetic test fixture keys
		OgemApiKey:     "gw-data-key",
		MasterApiKey:   "gw-master-key",
		AllowedOrigins: []string{"https://console.example.com"},
		FileStorageDir: t.TempDir(),
		Alerting: &alerting.Config{
			Enabled:          true,
			CreditExhaustion: true,
		},
		PassthroughRoutes: []config.PassthroughRouteConfig{
			{ //nolint:gosec // synthetic test fixture key
				Name:                 "systemone",
				PathPrefix:           "/typesafe/v1/systemone",
				TargetURL:            upstream.URL,
				StripPrefix:          true,
				APIKey:               "preserved-secret-123",
				APIKeyHeader:         "X-Upstream-Secret",
				AllowedMethods:       []string{"POST", "GET"},
				AllowPrivateNetworks: true,
				Advertise:            true,
			},
		},
	}

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(context.Background())
	require.NoError(t, err)
	defer func() { _ = svc.Close(context.Background()) }()

	client := svc.HTTPClient()

	// 1. /v1/alerts/status is master-key guarded and NEVER emits CORS headers.
	reqUnauth, _ := http.NewRequest(http.MethodGet, "http://ogem.local/v1/alerts/status", nil)
	respUnauth, err := client.Do(reqUnauth)
	require.NoError(t, err)
	_ = respUnauth.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, respUnauth.StatusCode)

	reqAlerts, _ := http.NewRequest(http.MethodGet, "http://ogem.local/v1/alerts/status", nil)
	reqAlerts.Header.Set("Authorization", "Bearer gw-master-key")
	reqAlerts.Header.Set("Origin", "https://console.example.com")
	respAlerts, err := client.Do(reqAlerts)
	require.NoError(t, err)
	bodyAlerts, _ := io.ReadAll(respAlerts.Body)
	_ = respAlerts.Body.Close()
	require.Equal(t, http.StatusOK, respAlerts.StatusCode)
	assert.Empty(t, respAlerts.Header.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, string(bodyAlerts), `"enabled":true`)

	// 3. Passthrough route works on BOTH exact prefix and subpaths using API-KEY auth,
	//    and Builder.WithConfig preserved json:"-" PassthroughRoutes[0].APIKey!
	for _, tc := range []struct {
		reqPath  string
		wantPath string
	}{
		{"/typesafe/v1/systemone", "/"},
		{"/typesafe/v1/systemone/run", "/run"},
	} {
		reqPT, _ := http.NewRequest(http.MethodPost, "http://ogem.local"+tc.reqPath, strings.NewReader(`{}`))
		reqPT.Header.Set("API-KEY", "gw-data-key")
		respPT, err := client.Do(reqPT)
		require.NoError(t, err)
		bodyPT, _ := io.ReadAll(respPT.Body)
		_ = respPT.Body.Close()
		require.Equal(t, http.StatusOK, respPT.StatusCode, tc.reqPath)
		assert.JSONEq(t, `{"proxied":true}`, string(bodyPT))

		upstreamMu.Lock()
		assert.Equal(t, tc.wantPath, upstreamPath)
		assert.Equal(t, "preserved-secret-123", upstreamAPIKey)
		upstreamMu.Unlock()
	}
}

func TestBuildHTTPHandler_ExternalAuthActivityAndGatewayHealth(t *testing.T) {
	// A host console signs its users in and sends its own token with the project
	// it acts for; the distribution registers the check (see package extension).
	t.Cleanup(func() { extension.Register(extension.Hooks{}) })
	extension.Register(extension.Hooks{Authenticate: func(r *http.Request, token string) (*auth.VirtualKey, bool) {
		project := r.Header.Get("X-Console-Project-ID")
		if token != "console-token-"+project || project == "" {
			return nil, false
		}
		return &auth.VirtualKey{ID: auth.CallerScope(project), Name: "user-" + project, IsActive: true}, true
	}})

	ep := &mockEndpoint{providerName: "openai", regionName: "openai"}
	cfg := &config.Config{ //nolint:gosec // synthetic test fixture keys
		OgemApiKey:        "gw-static-api-key",
		MasterApiKey:      "gw-static-master-key",
		EnableVirtualKeys: true,
		EnableMetrics:     true,
		AllowedOrigins:    []string{"https://backoffice.example.com"},
		FileStorageDir:    t.TempDir(),
		CORSExtraHeaders:  []string{"X-Console-Project-ID"},
	}

	svc, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithEndpoint(ep, "gpt-5.4").
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(context.Background())
	require.NoError(t, err)
	defer func() { _ = svc.Close(context.Background()) }()

	client := svc.HTTPClient()
	tokA := "console-token-proj-a"
	tokB := "console-token-proj-b"

	// 1. Unauthenticated requests to /v1/activity and /v1/gateway/health fail closed (401).
	for _, p := range []string{"/v1/activity", "/api/v1/activity", "/v1/gateway/health", "/api/v1/gateway/health"} {
		req, _ := http.NewRequest(http.MethodGet, "http://ogem.local"+p, nil)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, p)
	}

	// 2. CORS preflight accepts the configured console header on data-plane routes.
	preReq, _ := http.NewRequest(http.MethodOptions, "http://ogem.local/api/v1/activity", nil)
	preReq.Header.Set("Origin", "https://backoffice.example.com")
	preReq.Header.Set("Access-Control-Request-Method", "GET")
	preReq.Header.Set("Access-Control-Request-Headers", "authorization,x-console-project-id")
	preResp, err := client.Do(preReq)
	require.NoError(t, err)
	_ = preResp.Body.Close()
	assert.Equal(t, "https://backoffice.example.com", preResp.Header.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, strings.ToLower(preResp.Header.Get("Access-Control-Allow-Headers")), "x-console-project-id")

	// 3. Project A and Project B invoke chat completions with console tokens (even with EnableVirtualKeys=true).
	chatBody := `{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}]}`
	reqA, _ := http.NewRequest(http.MethodPost, "http://ogem.local/v1/chat/completions", strings.NewReader(chatBody))
	reqA.Header.Set("Authorization", "Bearer "+tokA)
	reqA.Header.Set("X-Console-Project-ID", "proj-a")
	reqA.Header.Set("Origin", "https://backoffice.example.com")
	reqA.Header.Set("Content-Type", "application/json")
	respA, err := client.Do(reqA)
	require.NoError(t, err)
	_, _ = io.ReadAll(respA.Body)
	_ = respA.Body.Close()
	require.Equal(t, http.StatusOK, respA.StatusCode)
	exposed := strings.ToLower(respA.Header.Get("Access-Control-Expose-Headers"))
	for _, hdr := range []string{
		"x-ogem-provider", "x-ogem-region", "x-ogem-model", "x-ogem-cost-usd",
		"x-ogem-latency-ms", "x-ogem-overhead-us", "x-ogem-cache", "x-ogem-hedged",
	} {
		assert.Contains(t, exposed, hdr)
	}

	reqB, _ := http.NewRequest(http.MethodPost, "http://ogem.local/api/v1/chat/completions", strings.NewReader(chatBody))
	reqB.Header.Set("Authorization", "Bearer "+tokB)
	reqB.Header.Set("X-Console-Project-ID", "proj-b")
	reqB.Header.Set("Content-Type", "application/json")
	respB, err := client.Do(reqB)
	require.NoError(t, err)
	_, _ = io.ReadAll(respB.Body)
	_ = respB.Body.Close()
	require.Equal(t, http.StatusOK, respB.StatusCode)

	// 4. Project A activity (/v1/activity and /api/v1/activity) is strictly scoped to proj-a.
	for _, actPath := range []string{"/v1/activity", "/api/v1/activity"} {
		actReq, _ := http.NewRequest(http.MethodGet, "http://ogem.local"+actPath, nil)
		actReq.Header.Set("Authorization", "Bearer "+tokA)
		actReq.Header.Set("X-Console-Project-ID", "proj-a")
		actReq.Header.Set("Origin", "https://backoffice.example.com")
		actResp, err := client.Do(actReq)
		require.NoError(t, err)
		body, _ := io.ReadAll(actResp.Body)
		_ = actResp.Body.Close()
		require.Equal(t, http.StatusOK, actResp.StatusCode, actPath)
		assert.Equal(t, "https://backoffice.example.com", actResp.Header.Get("Access-Control-Allow-Origin"))

		var payload struct {
			Summary struct {
				TotalRequests int64 `json:"total_requests"`
			} `json:"summary"`
			Recent []struct {
				OwnerScope string `json:"owner_scope"`
				Model      string `json:"model"`
			} `json:"recent"`
		}
		require.NoError(t, json.Unmarshal(body, &payload))
		assert.Equal(t, int64(1), payload.Summary.TotalRequests)
		require.Len(t, payload.Recent, 1)
		assert.Equal(t, auth.CallerScope("proj-a"), payload.Recent[0].OwnerScope)
		assert.Equal(t, "gpt-5.4", payload.Recent[0].Model)
	}

	// 5. Master API key sees activity across all scopes (proj-a + proj-b = 2).
	masterActReq, _ := http.NewRequest(http.MethodGet, "http://ogem.local/v1/activity", nil)
	masterActReq.Header.Set("Authorization", "Bearer gw-static-api-key")
	masterActResp, err := client.Do(masterActReq)
	require.NoError(t, err)
	masterBody, _ := io.ReadAll(masterActResp.Body)
	_ = masterActResp.Body.Close()
	require.Equal(t, http.StatusOK, masterActResp.StatusCode)
	var masterPayload struct {
		Summary struct {
			TotalRequests int64 `json:"total_requests"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(masterBody, &masterPayload))
	assert.Equal(t, int64(2), masterPayload.Summary.TotalRequests)

	// 6. Authenticated /v1/gateway/health and /api/v1/gateway/health inherit CORS and return live status.
	for _, hPath := range []string{"/v1/gateway/health", "/api/v1/gateway/health"} {
		hReq, _ := http.NewRequest(http.MethodGet, "http://ogem.local"+hPath, nil)
		hReq.Header.Set("Authorization", "Bearer "+tokA)
		hReq.Header.Set("X-Console-Project-ID", "proj-a")
		hReq.Header.Set("Origin", "https://backoffice.example.com")
		hResp, err := client.Do(hReq)
		require.NoError(t, err)
		hBody, _ := io.ReadAll(hResp.Body)
		_ = hResp.Body.Close()
		require.Equal(t, http.StatusOK, hResp.StatusCode, hPath)
		assert.Equal(t, "https://backoffice.example.com", hResp.Header.Get("Access-Control-Allow-Origin"))

		var health struct {
			Status            string              `json:"status"`
			RoutableEndpoints int                 `json:"routable_endpoints"`
			ActiveProviders   []string            `json:"active_providers"`
			RegionsByProvider map[string][]string `json:"regions_by_provider"`
			MetricsEnabled    bool                `json:"metrics_enabled"`
		}
		require.NoError(t, json.Unmarshal(hBody, &health))
		assert.Equal(t, "ok", health.Status)
		assert.Equal(t, 1, health.RoutableEndpoints)
		assert.Equal(t, []string{"openai"}, health.ActiveProviders)
		assert.Equal(t, map[string][]string{"openai": {"openai"}}, health.RegionsByProvider)
		assert.True(t, health.MetricsEnabled)
	}

	// 7. A console token must NEVER be authorized for control-plane /admin or /v1/keys.
	for _, cpPath := range []string{"/admin", "/v1/keys"} {
		cpReq, _ := http.NewRequest(http.MethodGet, "http://ogem.local"+cpPath, nil)
		cpReq.Header.Set("Authorization", "Bearer "+tokA)
		cpReq.Header.Set("X-Console-Project-ID", "proj-a")
		cpResp, err := client.Do(cpReq)
		require.NoError(t, err)
		_ = cpResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, cpResp.StatusCode, cpPath)
	}
}

func TestBuildHTTPHandler_EnterpriseControlPlaneAndResponsesWS(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	// #nosec G101 -- synthetic test-only keys
	cfg := &config.Config{
		OgemApiKey:        "sk-ogem-client-cp",
		MasterApiKey:      "sk-ogem-master-cp",
		EnableVirtualKeys: true,
		EnableResponsesWS: true,
		AllowedOrigins:    []string{"https://app.example.com"},
		FileStorageDir:    t.TempDir(),
	}
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	handler := gateway.BuildHTTPHandler(proxy, cfg)

	// 1. All new enterprise control-plane routes respond 200 for Master key and NEVER emit CORS headers.
	cpPaths := []string{
		"/admin/api/orgs",
		"/admin/api/teams",
		"/admin/api/users",
		"/admin/api/spend/logs",
		"/admin/api/spend/aggregate",
		"/admin/api/audit/logs",
		"/admin/api/audit/verify",
		"/admin/api/diagnostics/spool",
		"/admin/api/pricing/status",
		"/admin/api/routing/cooldowns",
		"/admin/api/payload-rules",
		"/admin/api/oauth-pool/status",
		"/v1/oauth-pool/status",
	}
	for _, p := range cpPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer sk-ogem-master-cp")
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, p)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"), "control-plane route must never emit CORS headers: %s", p)

		// Client API key must be rejected with 403 on control-plane routes.
		reqClient := httptest.NewRequest(http.MethodGet, p, nil)
		reqClient.Header.Set("Authorization", "Bearer sk-ogem-client-cp")
		recClient := httptest.NewRecorder()
		handler.ServeHTTP(recClient, reqClient)
		assert.Equal(t, http.StatusForbidden, recClient.Code, p)
	}

	// 2. /backend-api/codex/responses and /v1/responses accept WS upgrade with Bearer or subprotocol auth.
	for _, wsPath := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		req := httptest.NewRequest(http.MethodGet, wsPath, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Protocol", "openai-insecure-api-key.sk-ogem-client-cp")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		// Auth succeeded and reached the gorilla/websocket upgrader (400 missing Sec-WebSocket-Version, not 401/404/405).
		assert.Equal(t, http.StatusBadRequest, rec.Code, wsPath)
	}

	// Unauthenticated WS upgrade on /backend-api/codex/responses fails closed with 401.
	reqNoAuth := httptest.NewRequest(http.MethodGet, "/backend-api/codex/responses", nil)
	reqNoAuth.Header.Set("Connection", "Upgrade")
	reqNoAuth.Header.Set("Upgrade", "websocket")
	recNoAuth := httptest.NewRecorder()
	handler.ServeHTTP(recNoAuth, reqNoAuth)
	assert.Equal(t, http.StatusUnauthorized, recNoAuth.Code)
}
