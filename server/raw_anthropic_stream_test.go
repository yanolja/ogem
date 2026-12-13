package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	claudeprovider "github.com/yanolja/ogem/provider/claude"
)

type rawAnthRoundTripFunc func(*http.Request) (*http.Response, error)

func (f rawAnthRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type scriptedRawAnthropicEndpoint struct {
	providerName string
	regionName   string
	events       [][2]string
	summary      provider.RawAnthropicStreamSummary
	preEventErr  error
	afterEvent1  error
	rawCalls     atomic.Int64
	typedCalls   atomic.Int64
}

var _ provider.RawAnthropicStreamEndpoint = (*scriptedRawAnthropicEndpoint)(nil)

func (e *scriptedRawAnthropicEndpoint) Provider() string { return e.providerName }
func (e *scriptedRawAnthropicEndpoint) Region() string   { return e.regionName }
func (e *scriptedRawAnthropicEndpoint) Ping(context.Context) (time.Duration, error) {
	return 2 * time.Millisecond, nil
}
func (e *scriptedRawAnthropicEndpoint) Shutdown() error { return nil }

func (e *scriptedRawAnthropicEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	text := "sync ok"
	return &openai.ChatCompletionResponse{
		Id:      "msg_sync_fallback",
		Object:  "chat.completion",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			FinishReason: "stop",
			Message: openai.Message{
				Role:    "assistant",
				Content: &openai.MessageContent{String: &text},
			},
		}},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}, nil
}

func (e *scriptedRawAnthropicEndpoint) GenerateChatCompletionStream(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	e.typedCalls.Add(1)
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	content := "typed fallback text"
	stop := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-typed-fallback",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index:        0,
			Delta:        openai.MessageDelta{Content: &content},
			FinishReason: &stop,
		}},
		Usage: &openai.Usage{PromptTokens: 20, CompletionTokens: 8, TotalTokens: 28},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (e *scriptedRawAnthropicEndpoint) GenerateRawAnthropicStream(
	_ context.Context,
	_ *openai.ChatCompletionRequest,
	onEvent func(eventType, data []byte) error,
) (provider.RawAnthropicStreamSummary, error) {
	e.rawCalls.Add(1)
	if e.preEventErr != nil {
		return provider.RawAnthropicStreamSummary{}, e.preEventErr
	}
	for i, ev := range e.events {
		if err := onEvent([]byte(ev[0]), []byte(ev[1])); err != nil {
			return e.summary, err
		}
		if i == 0 && e.afterEvent1 != nil {
			return provider.RawAnthropicStreamSummary{EventCount: 1}, e.afterEvent1
		}
	}
	return e.summary, nil
}

func (e *scriptedRawAnthropicEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawAnthropicEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}

func TestRawAnthropicStreamPassthrough_RealVertexClaudeGlobalAndRegionalCost(t *testing.T) {
	modelName := "claude-sonnet-5-5"
	ssePayload := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_vtx_e2e_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":1000,"output_tokens":0,"cache_read_input_tokens":500,"cache_creation_input_tokens":200}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello "}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"from Vertex Claude"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":300}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n") + "\n"

	runRegion := func(t *testing.T, region string) (float64, string) {
		t.Helper()
		var capturedURL string
		mockClient := &http.Client{
			Transport: rawAnthRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				capturedURL = req.URL.String()
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(bytes.NewReader([]byte(ssePayload))),
				}, nil
			}),
		}

		fakeCreds := &google.Credentials{
			ProjectID:   "proj-raw-anth",
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "unit-token"}),
		}
		ep, err := claudeprovider.NewVertexEndpointWithCredentials("proj-raw-anth", region, fakeCreds)
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		t.Cleanup(func() { _ = ep.Shutdown() })

		proxy, authMgr, vk := newRawStreamTestProxy(t, modelName, ep)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
		handler := proxy.WrapHTTPHandler(mux)

		reqBody := `{"model":"claude-sonnet-5-5","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, capturedURL, ":streamRawPredict")
		assert.Equal(t, ep.Provider(), rec.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, region, rec.Header().Get("X-Ogem-Region"))
		assert.Equal(t, modelName, rec.Header().Get("X-Ogem-Model"))
		assert.NotEmpty(t, rec.Header().Get("Request-Id"))
		assert.NotEmpty(t, rec.Header().Get("X-Ogem-Latency-Ms"))
		assert.NotEmpty(t, rec.Header().Get("X-Ogem-Overhead-Us"))

		body := rec.Body.String()
		assert.Equal(t, ssePayload, body, "raw Anthropic SSE events must be forwarded verbatim without duplicate message_stop")
		assert.Equal(t, 1, strings.Count(body, "event: message_stop"))

		// Total prompt = 1000 uncached + 500 cache_read + 200 cache_creation = 1700; output = 300.
		expectedCost := cost.RoundUSD(cost.CalculateDetailedCostWithCacheAndRegion(
			ep.Provider(), region, modelName, 1700, 500, 200, 300, 0,
		))
		require.Greater(t, expectedCost, 0.0)

		gen, ok := proxy.getResponseStore().GetGeneration("msg_vtx_e2e_1", "vk:"+vk.ID, false)
		require.True(t, ok, "expected generation record saved for raw Anthropic stream")
		assert.Equal(t, int32(1700), gen.PromptTokens)
		assert.Equal(t, int32(300), gen.CompletionTokens)
		assert.Equal(t, int32(500), gen.CachedTokens)
		assert.InDelta(t, expectedCost, gen.TotalCostUSD, 1e-9)

		activity := proxy.getActivityRing().SnapshotNewestFirst()
		require.Len(t, activity, 1)
		assert.Equal(t, "msg_vtx_e2e_1", activity[0].ID)
		assert.Equal(t, int64(1700), activity[0].InputTokens)
		assert.Equal(t, int64(300), activity[0].OutputTokens)
		assert.Equal(t, int64(500), activity[0].CachedTokens)
		assert.Equal(t, int64(2000), activity[0].TotalTokens)
		assert.InDelta(t, expectedCost, activity[0].CostUSD, 1e-9)
		assert.True(t, activity[0].Stream)

		vkAfter, err := authMgr.GetKey(context.Background(), vk.ID)
		require.NoError(t, err)
		require.NotNil(t, vkAfter.UsageStats)
		assert.Equal(t, int64(2000), vkAfter.UsageStats.TotalTokens)
		assert.InDelta(t, expectedCost, vkAfter.UsageStats.TotalCost, 1e-9)

		return activity[0].CostUSD, capturedURL
	}

	globalCost, globalURL := runRegion(t, "global")
	assert.Contains(t, globalURL, "https://aiplatform.googleapis.com/v1/projects/proj-raw-anth/locations/global/")

	regionalCost, regionalURL := runRegion(t, "us-east5")
	assert.Contains(t, regionalURL, "https://us-east5-aiplatform.googleapis.com/v1/projects/proj-raw-anth/locations/us-east5/")
	assert.InDelta(t, globalCost*1.10, regionalCost, 1e-6, "regional Vertex Claude stream should apply +10%% regional multiplier over global")
}

func TestRawAnthropicStreamPassthrough_FailoverAndUnsupportedFallback(t *testing.T) {
	modelName := "claude-sonnet-5-5"
	goodEvents := [][2]string{
		{"message_start", `{"type":"message_start","message":{"id":"msg_backup_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":50,"output_tokens":0}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}

	t.Run("pre-first-event 429 fails over to backup endpoint", func(t *testing.T) {
		primary := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "us-east5",
			preEventErr:  &provider.HTTPStatusError{StatusCode: http.StatusTooManyRequests, Type: "rate_limit_error", Message: "rate limited"},
		}
		backup := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "global",
			events:       goodEvents,
			summary:      provider.RawAnthropicStreamSummary{ID: "msg_backup_1", Model: modelName, InputTokens: 50, OutputTokens: 12, StopReason: "end_turn", EventCount: len(goodEvents)},
		}

		proxy, _, vk := newRawStreamTestProxy(t, modelName, primary, backup)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(1), primary.rawCalls.Load())
		assert.Equal(t, int64(1), backup.rawCalls.Load())
		assert.Equal(t, int64(0), primary.typedCalls.Load())
		assert.Equal(t, int64(0), backup.typedCalls.Load())
		assert.Equal(t, "global", rec.Header().Get("X-Ogem-Region"))
		assert.Contains(t, rec.Body.String(), `"text":"recovered"`)
	})

	t.Run("inline 529 after message_start buffers and fails over to backup", func(t *testing.T) {
		primary := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "us-east5",
			events: [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"msg_primary_abort","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":50,"output_tokens":0}}}`},
			},
			afterEvent1: &provider.HTTPStatusError{StatusCode: 529, Type: "overloaded_error", Message: "Overloaded"},
		}
		backup := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "global",
			events:       goodEvents,
			summary:      provider.RawAnthropicStreamSummary{ID: "msg_backup_1", Model: modelName, InputTokens: 50, OutputTokens: 12, StopReason: "end_turn", EventCount: len(goodEvents)},
		}

		proxy, _, vk := newRawStreamTestProxy(t, modelName, primary, backup)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(1), primary.rawCalls.Load())
		assert.Equal(t, int64(1), backup.rawCalls.Load())
		assert.Equal(t, "global", rec.Header().Get("X-Ogem-Region"))
		assert.NotContains(t, rec.Body.String(), "msg_primary_abort")
		assert.Contains(t, rec.Body.String(), `"text":"recovered"`)
	})

	t.Run("ErrRawStreamUnsupported transparently falls back to typed stream", func(t *testing.T) {
		ep := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "global",
			preEventErr:  provider.ErrRawStreamUnsupported,
		}

		proxy, _, vk := newRawStreamTestProxy(t, "gemini-3.8-flash", ep)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gemini-3.8-flash","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(1), ep.rawCalls.Load(), "raw path attempted first")
		assert.Equal(t, int64(1), ep.typedCalls.Load(), "typed path must execute on ErrRawStreamUnsupported")
		assert.Contains(t, rec.Body.String(), "event: message_start")
		assert.Contains(t, rec.Body.String(), "typed fallback text")
		assert.Contains(t, rec.Body.String(), "event: message_stop")
	})

	t.Run("OpenAI /v1/chat/completions sink never calls GenerateRawAnthropicStream", func(t *testing.T) {
		ep := &scriptedRawAnthropicEndpoint{
			providerName: "vertex",
			regionName:   "global",
			events:       goodEvents,
		}
		proxy, _, vk := newRawStreamTestProxy(t, modelName, ep)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(0), ep.rawCalls.Load())
		assert.Equal(t, int64(1), ep.typedCalls.Load())
		assert.Contains(t, rec.Body.String(), "typed fallback text")
		assert.Contains(t, rec.Body.String(), "data: [DONE]")
	})
}
