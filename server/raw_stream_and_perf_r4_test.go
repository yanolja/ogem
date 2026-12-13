package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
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

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	openaiprovider "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

type scriptedRawOpenAIEndpoint struct {
	providerName string
	regionName   string
	frames       []string
	summary      provider.RawStreamSummary
	preFrameErr  error
	afterFrame1  error
	rawCalls     atomic.Int64
	typedCalls   atomic.Int64
}

var _ provider.RawOpenAIStreamEndpoint = (*scriptedRawOpenAIEndpoint)(nil)

func (e *scriptedRawOpenAIEndpoint) Provider() string { return e.providerName }
func (e *scriptedRawOpenAIEndpoint) Region() string   { return e.regionName }
func (e *scriptedRawOpenAIEndpoint) Ping(context.Context) (time.Duration, error) {
	return 2 * time.Millisecond, nil
}
func (e *scriptedRawOpenAIEndpoint) Shutdown() error { return nil }

func (e *scriptedRawOpenAIEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	text := "sync ok"
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-raw-sync",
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

func (e *scriptedRawOpenAIEndpoint) GenerateChatCompletionStream(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	e.typedCalls.Add(1)
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	if e.preFrameErr != nil {
		close(ch)
		errCh <- e.preFrameErr
		close(errCh)
		return ch, errCh
	}
	content := "typed stream reply"
	stop := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-typed-path",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index:        0,
			Delta:        openai.MessageDelta{Content: &content},
			FinishReason: &stop,
		}},
		Usage: &openai.Usage{PromptTokens: 10, CompletionTokens: 6, TotalTokens: 16},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (e *scriptedRawOpenAIEndpoint) GenerateRawOpenAIStream(
	_ context.Context,
	_ *openai.ChatCompletionRequest,
	onFrame func(data []byte) error,
) (provider.RawStreamSummary, error) {
	e.rawCalls.Add(1)
	if e.preFrameErr != nil {
		return provider.RawStreamSummary{}, e.preFrameErr
	}
	for i, frame := range e.frames {
		if err := onFrame([]byte(frame)); err != nil {
			return e.summary, err
		}
		if i == 0 && e.afterFrame1 != nil {
			return provider.RawStreamSummary{ChunkCount: 1}, e.afterFrame1
		}
	}
	return e.summary, nil
}

func (e *scriptedRawOpenAIEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not supported")
}
func (e *scriptedRawOpenAIEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not supported")
}

func newRawStreamTestProxy(t *testing.T, modelName string, endpoints ...provider.AiEndpoint) (*ModelProxy, *auth.MemoryManager, *auth.VirtualKey) {
	t.Helper()
	logger := zap.NewNop().Sugar()
	authMgr := auth.NewMemoryManager()
	vk, err := authMgr.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "raw-stream-user",
		Models: []string{"*"},
	})
	require.NoError(t, err)

	sm, cleanup := state.NewMemoryManager(16 << 20)
	t.Cleanup(cleanup)

	providersStatus := ogem.ProvidersStatus{}
	for i, ep := range endpoints {
		prov := ep.Provider()
		ps, ok := providersStatus[prov]
		if !ok {
			ps = &ogem.ProviderStatus{Regions: map[string]*ogem.RegionStatus{}}
			providersStatus[prov] = ps
		}
		ps.Regions[ep.Region()] = &ogem.RegionStatus{
			Models: []*ogem.SupportedModel{
				{Name: modelName, MaxRequestsPerMinute: 60000000},
			},
			Latency: time.Duration(i+1) * time.Millisecond,
		}
	}

	cfg := &config.Config{
		OgemApiKey:        "test-master-key",
		MasterApiKey:      "test-master-key",
		EnableVirtualKeys: true,
		FileStorageDir:    t.TempDir(),
		RetryInterval:     "1m",
		PingInterval:      "0",
		Providers:         providersStatus,
		Routing: &routing.RoutingConfig{
			Strategy:      routing.StrategyLatency,
			EnableMetrics: true,
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, authMgr, logger)
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	proxy.mutex.Lock()
	proxy.endpoints = endpoints
	proxy.rebuildRoutingSnapshotLocked()
	proxy.mutex.Unlock()
	return proxy, authMgr, vk
}

func TestRawOpenAIStreamPassthrough_EndToEndAndMetrics(t *testing.T) {
	modelName := "gpt-5.4"
	frame1 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1730000001,"model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}]}`
	frame2 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1730000001,"model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"raw world"},"finish_reason":"stop"}]}`
	frame3 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1730000001,"model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`

	rawEP := &scriptedRawOpenAIEndpoint{
		providerName: "openai",
		regionName:   "openai",
		frames:       []string{frame1, frame2, frame3},
		summary: provider.RawStreamSummary{
			ID:           "chatcmpl-raw-1",
			Model:        modelName,
			FinishReason: "stop",
			ChunkCount:   3,
			Usage: &openai.Usage{
				PromptTokens:     100,
				CompletionTokens: 50,
				TotalTokens:      150,
			},
		},
	}

	proxy, authMgr, vk := newRawStreamTestProxy(t, modelName, rawEP)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	handler := proxy.WrapHTTPHandler(mux)

	body := `{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+vk.Key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(1), rawEP.rawCalls.Load(), "expected zero-transcode RawOpenAIStreamEndpoint fast path")
	assert.Equal(t, int64(0), rawEP.typedCalls.Load(), "typed stream path should not be invoked")

	assert.Equal(t, "openai", rec.Header().Get("X-Ogem-Provider"))
	assert.Equal(t, "openai", rec.Header().Get("X-Ogem-Region"))
	assert.Equal(t, modelName, rec.Header().Get("X-Ogem-Model"))
	assert.NotEmpty(t, rec.Header().Get("X-Ogem-Latency-Ms"))
	assert.NotEmpty(t, rec.Header().Get("X-Ogem-Overhead-Us"))
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")

	expectedBody := "data: " + frame1 + "\n\n" +
		"data: " + frame2 + "\n\n" +
		"data: " + frame3 + "\n\n" +
		"data: [DONE]\n\n"
	assert.Equal(t, expectedBody, rec.Body.String())

	// Verify generation metadata, activity ring, and virtual key usage settlement.
	gen, ok := proxy.getResponseStore().GetGeneration("chatcmpl-raw-1", "vk:"+vk.ID, false)
	require.True(t, ok, "expected generation record saved for raw stream")
	assert.Equal(t, modelName, gen.Model)
	assert.Equal(t, int32(100), gen.PromptTokens)
	assert.Equal(t, int32(50), gen.CompletionTokens)

	activity := proxy.getActivityRing().SnapshotNewestFirst()
	require.Len(t, activity, 1)
	assert.Equal(t, "chatcmpl-raw-1", activity[0].ID)
	assert.Equal(t, int64(150), activity[0].TotalTokens)
	assert.True(t, activity[0].Stream)

	vkAfter, err := authMgr.GetKey(context.Background(), vk.ID)
	require.NoError(t, err)
	require.NotNil(t, vkAfter.UsageStats)
	assert.Equal(t, int64(150), vkAfter.UsageStats.TotalTokens)
	assert.Equal(t, int64(1), vkAfter.UsageStats.TotalRequests)
}

func TestRawOpenAIStreamPassthrough_RealOpenAIEndpointE2E(t *testing.T) {
	modelName := "gpt-5.4"
	frame1 := `{"id":"chatcmpl-real-sse","object":"chat.completion.chunk","created":1730000010,"model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"fast "},"finish_reason":null}]}`
	frame2 := `{"id":"chatcmpl-real-sse","object":"chat.completion.chunk","created":1730000010,"model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"passthrough"},"finish_reason":"stop"}]}`
	frame3 := `{"id":"chatcmpl-real-sse","object":"chat.completion.chunk","created":1730000010,"model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":42,"completion_tokens":18,"total_tokens":60}}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: "+frame1+"\n\n")
		_, _ = io.WriteString(w, "data: "+frame2+"\n\n")
		_, _ = io.WriteString(w, "data: "+frame3+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	realEP, err := openaiprovider.NewEndpoint("openai", "openai", upstream.URL, "sk-upstream-test")
	require.NoError(t, err)
	defer func() { _ = realEP.Shutdown() }()

	proxy, _, vk := newRawStreamTestProxy(t, modelName, realEP)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	handler := proxy.WrapHTTPHandler(mux)

	body := `{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+vk.Key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "data: "+frame1+"\n\n")
	assert.Contains(t, rec.Body.String(), "data: "+frame2+"\n\n")
	assert.Contains(t, rec.Body.String(), "data: [DONE]\n\n")

	activity := proxy.getActivityRing().SnapshotNewestFirst()
	require.Len(t, activity, 1)
	assert.Equal(t, "chatcmpl-real-sse", activity[0].ID)
	assert.Equal(t, int64(60), activity[0].TotalTokens)
}

func TestRawOpenAIStreamPassthrough_PreFrameFailoverAndTypedFallback(t *testing.T) {
	modelName := "gpt-5.4"
	goodFrame := `{"id":"chatcmpl-secondary","object":"chat.completion.chunk","created":1730000020,"model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"recovered"},"finish_reason":"stop"}]}`

	t.Run("fails over cleanly when primary errors before frame 1", func(t *testing.T) {
		primary := &scriptedRawOpenAIEndpoint{
			providerName: "openai",
			regionName:   "us-east-1",
			preFrameErr:  &provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
		}
		secondary := &scriptedRawOpenAIEndpoint{
			providerName: "openai",
			regionName:   "us-west-2",
			frames:       []string{goodFrame},
			summary:      provider.RawStreamSummary{ID: "chatcmpl-secondary", Model: modelName, FinishReason: "stop", EstimatedOutput: 4, ChunkCount: 1},
		}

		proxy, _, vk := newRawStreamTestProxy(t, modelName, primary, secondary)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(1), primary.rawCalls.Load())
		assert.Equal(t, int64(1), secondary.rawCalls.Load())
		assert.Equal(t, "us-west-2", rec.Header().Get("X-Ogem-Region"))
		assert.Contains(t, rec.Body.String(), "data: "+goodFrame+"\n\n")
		assert.Contains(t, rec.Body.String(), "data: [DONE]\n\n")
	})

	t.Run("buffers non-substantive role frame and fails over on inline overload error", func(t *testing.T) {
		emptyRoleFrame := `{"id":"chatcmpl-primary-empty","object":"chat.completion.chunk","created":1730000020,"model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`
		primary := &scriptedRawOpenAIEndpoint{
			providerName: "openai",
			regionName:   "us-east-1",
			frames:       []string{emptyRoleFrame},
			afterFrame1:  &provider.HTTPStatusError{StatusCode: 529, Type: "overloaded_error", Message: "server_is_overloaded"},
		}
		secondary := &scriptedRawOpenAIEndpoint{
			providerName: "openai",
			regionName:   "us-west-2",
			frames:       []string{goodFrame},
			summary:      provider.RawStreamSummary{ID: "chatcmpl-secondary", Model: modelName, FinishReason: "stop", EstimatedOutput: 4, ChunkCount: 1},
		}

		proxy, _, vk := newRawStreamTestProxy(t, modelName, primary, secondary)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
		handler := proxy.WrapHTTPHandler(mux)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(1), primary.rawCalls.Load())
		assert.Equal(t, int64(1), secondary.rawCalls.Load())
		assert.Equal(t, "us-west-2", rec.Header().Get("X-Ogem-Region"))
		assert.NotContains(t, rec.Body.String(), "chatcmpl-primary-empty")
		assert.Contains(t, rec.Body.String(), "data: "+goodFrame+"\n\n")
	})

	t.Run("bypasses raw passthrough on Anthropic /v1/messages sink", func(t *testing.T) {
		ep := &scriptedRawOpenAIEndpoint{
			providerName: "openai",
			regionName:   "openai",
			frames:       []string{goodFrame},
			summary:      provider.RawStreamSummary{ID: "chatcmpl-raw", Model: modelName, ChunkCount: 1},
		}
		proxy, _, vk := newRawStreamTestProxy(t, modelName, ep)
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
		handler := proxy.WrapHTTPHandler(mux)

		body := `{"model":"gpt-5.4","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", vk.Key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, int64(0), ep.rawCalls.Load(), "Anthropic sink must never take OpenAI raw passthrough")
		assert.Equal(t, int64(1), ep.typedCalls.Load())
		assert.Contains(t, rec.Body.String(), "event: message_start")
		assert.Contains(t, rec.Body.String(), "typed stream reply")
	})
}

func TestReadBoundedBodyPooled_LimitsAndOversize413(t *testing.T) {
	t.Run("exact limit succeeds", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), 128)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		rec := httptest.NewRecorder()
		got, pb, err := readBoundedBodyPooled(rec, req, 128)
		require.NoError(t, err)
		defer releaseBodyReadBuf(pb)
		assert.Equal(t, payload, got)
	})

	t.Run("known ContentLength over limit fails fast with MaxBytesError", func(t *testing.T) {
		payload := bytes.Repeat([]byte("b"), 129)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		rec := httptest.NewRecorder()
		_, pb, err := readBoundedBodyPooled(rec, req, 128)
		assert.Nil(t, pb)
		require.Error(t, err)
		assert.True(t, isBodyTooLarge(err))

		writeBodyReadError(rec, err)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("unknown ContentLength chunked body over limit returns MaxBytesError", func(t *testing.T) {
		payload := bytes.Repeat([]byte("c"), 129)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.NopCloser(bytes.NewReader(payload)))
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		_, pb, err := readBoundedBodyPooled(rec, req, 128)
		assert.Nil(t, pb)
		require.Error(t, err)
		assert.True(t, isBodyTooLarge(err))

		// Verify readBoundedBody enforces the same boundary.
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.NopCloser(bytes.NewReader(payload)))
		req2.ContentLength = -1
		_, err2 := readBoundedBody(httptest.NewRecorder(), req2, 128)
		require.Error(t, err2)
		assert.True(t, isBodyTooLarge(err2))
	})
}

func TestWriteAttributionHeaders_SmallIntAndFallback(t *testing.T) {
	// Warm lazy tables once.
	_ = formatSmallIntHeader(1)
	_ = formatCostHeader(0.001234)

	rec := httptest.NewRecorder()
	writeAttributionHeaders(rec, executionMeta{
		Provider:        "openai",
		Region:          "openai",
		Model:           "gpt-5.4",
		providerHdr:     []string{"openai"},
		regionHdr:       []string{"openai"},
		modelHdr:        []string{"gpt-5.4"},
		TotalLatency:    250 * time.Millisecond,
		UpstreamLatency: 249*time.Millisecond + 750*time.Microsecond, // 250us overhead
		CostUSD:         0.001234,
		Cache:           cacheStatusBypass,
	})
	assert.Equal(t, "250", rec.Header().Get("X-Ogem-Latency-Ms"))
	assert.Equal(t, "250", rec.Header().Get("X-Ogem-Overhead-Us"))
	assert.Equal(t, "0.001234", rec.Header().Get("X-Ogem-Cost-USD"))

	recLarge := httptest.NewRecorder()
	writeAttributionHeaders(recLarge, executionMeta{
		TotalLatency:    5123 * time.Millisecond,
		UpstreamLatency: 5000 * time.Millisecond, // 123000us overhead (> smallIntHdrLimit)
		CostUSD:         1e-9,                    // rounds to 0.000000
		Cache:           cacheStatusHit,
	})
	assert.Equal(t, "5123", recLarge.Header().Get("X-Ogem-Latency-Ms"))
	assert.Equal(t, "123000", recLarge.Header().Get("X-Ogem-Overhead-Us"))
	assert.Equal(t, "0.000000", recLarge.Header().Get("X-Ogem-Cost-USD"))

	recBigCost := httptest.NewRecorder()
	writeAttributionHeaders(recBigCost, executionMeta{
		CostUSD: 1.234567,
		Cache:   cacheStatusBypass,
	})
	assert.Equal(t, "1.234567", recBigCost.Header().Get("X-Ogem-Cost-USD"))

	allocs := testing.AllocsPerRun(100, func() {
		_ = formatSmallIntHeader(42)
		_ = formatSmallIntHeader(999)
		_ = formatCostHeader(0.000123)
		_ = formatCostHeader(0.008191)
	})
	assert.Equal(t, 0.0, allocs, "formatSmallIntHeader and formatCostHeader must perform zero allocations within table bounds")
}

func TestActivityRing_ShardedConcurrencyAndOrdering(t *testing.T) {
	ring := newActivityRing(defaultActivityRingCapacity)
	base := time.Now().UTC().Truncate(time.Second)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				ts := base.Add(time.Duration(i*16+worker) * time.Microsecond)
				ring.Add(ActivityRecord{
					ID:        fmt.Sprintf("w%d-%d", worker, i),
					Timestamp: ts,
					Model:     "gpt-5.4",
					Provider:  "openai",
				})
			}
		}(g)
	}
	wg.Wait()

	snap := ring.SnapshotNewestFirst()
	require.Len(t, snap, defaultActivityRingCapacity)
	for i := 1; i < len(snap); i++ {
		assert.False(t, snap[i].Timestamp.After(snap[i-1].Timestamp), "records must be ordered newest-first at index %d", i)
	}
}
