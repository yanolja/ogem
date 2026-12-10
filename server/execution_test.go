package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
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
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
)

// flexMockEndpoint is a configurable test endpoint supporting chat, streaming, audio, speech,
// completions, rerank, and batch APIs with optional latency/errors.
type flexMockEndpoint struct {
	providerName string
	regionName   string

	mu            sync.Mutex
	chatCalls     int
	streamCalls   int
	lastAudioReq  *openai.AudioTranscriptionRequest
	lastTransReq  *openai.AudioTranslationRequest
	lastSpeechReq *openai.TextToSpeechRequest
	lastChatReq   *openai.ChatCompletionRequest

	chatFn   func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	audioFn  func(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error)
	transFn  func(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error)
	speechFn func(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error)
}

func (m *flexMockEndpoint) Provider() string { return m.providerName }
func (m *flexMockEndpoint) Region() string   { return m.regionName }
func (m *flexMockEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *flexMockEndpoint) Shutdown() error { return nil }

func (m *flexMockEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	m.mu.Lock()
	m.chatCalls++
	cp := *req
	m.lastChatReq = &cp
	fn := m.chatFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	text := fmt.Sprintf("ok-from-%s-%s-%s", m.providerName, m.regionName, req.Model)
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-mock",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			FinishReason: "stop",
			Message: openai.Message{
				Role:    "assistant",
				Content: &openai.MessageContent{String: &text},
			},
		}},
		Usage: openai.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
	}, nil
}

func (m *flexMockEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	m.mu.Lock()
	m.streamCalls++
	fn := m.streamFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	go func() {
		defer close(respCh)
		defer close(errCh)
		c := "hello stream"
		stop := "stop"
		respCh <- &openai.ChatCompletionStreamResponse{
			Id:    "chatcmpl-stream-1",
			Model: req.Model,
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{Content: &c},
			}},
		}
		respCh <- &openai.ChatCompletionStreamResponse{
			Id:    "chatcmpl-stream-1",
			Model: req.Model,
			Choices: []openai.ChoiceDelta{{
				Index:        0,
				FinishReason: &stop,
			}},
			Usage: &openai.Usage{PromptTokens: 15, CompletionTokens: 5, TotalTokens: 20},
		}
	}()
	return respCh, errCh
}

func (m *flexMockEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return &openai.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data:   []openai.EmbeddingObject{{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2}}},
		Usage:  openai.EmbeddingUsage{PromptTokens: 10, TotalTokens: 10},
	}, nil
}

func (m *flexMockEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	u := "https://example.invalid/img.png"
	return &openai.ImageGenerationResponse{Created: time.Now().Unix(), Data: []openai.ImageData{{URL: &u}}}, nil
}

func (m *flexMockEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	m.mu.Lock()
	cp := *req
	cp.AudioData = append([]byte(nil), req.AudioData...)
	m.lastAudioReq = &cp
	fn := m.audioFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &openai.AudioTranscriptionResponse{Text: "transcribed audio text"}, nil
}

func (m *flexMockEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	m.mu.Lock()
	cp := *req
	cp.AudioData = append([]byte(nil), req.AudioData...)
	m.lastTransReq = &cp
	fn := m.transFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &openai.AudioTranslationResponse{Text: "translated audio text"}, nil
}

func (m *flexMockEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastSpeechReq = &cp
	fn := m.speechFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &openai.TextToSpeechResponse{Data: []byte("AUDIO-BYTES")}, nil
}

func (m *flexMockEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return &openai.ModerationResponse{ID: "modr-1", Model: *req.Model, Results: []openai.ModerationResult{{Flagged: false}}}, nil
}
func (m *flexMockEndpoint) CreateFineTuningJob(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}
func (m *flexMockEndpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}
func (m *flexMockEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("unsupported")
}
func (m *flexMockEndpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}

func TestExecution_Non429FailoverAndAttributionHeaders(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	ep1 := &flexMockEndpoint{
		providerName: "vertex",
		regionName:   "us-central1",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return nil, fmt.Errorf("unexpected status code: 500: upstream overloaded")
		},
	}
	ep2 := &flexMockEndpoint{
		providerName: "vertex",
		regionName:   "us-east1",
	}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep1, ep2},
		endpointStatus: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"us-central1": {
						Latency: 5 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000}},
					},
					"us-east1": {
						Latency: 25 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000}},
					},
				},
			},
		},
		stateManager: sm,
		router:       routing.NewRouter(routing.DefaultRoutingConfig(), nil, logger),
		logger:       logger,
	}

	reqBody := `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	w := httptest.NewRecorder()

	proxy.HandleChatCompletions(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "vertex", w.Header().Get("X-Ogem-Provider"))
	assert.Equal(t, "us-east1", w.Header().Get("X-Ogem-Region"))
	assert.Equal(t, "gemini-3.8-flash", w.Header().Get("X-Ogem-Model"))
	assert.NotEmpty(t, w.Header().Get("X-Ogem-Latency-Ms"))
	assert.NotEmpty(t, w.Header().Get("X-Ogem-Overhead-Us"))
	assert.NotEmpty(t, w.Header().Get("X-Ogem-Cost-USD"))
	assert.Equal(t, "BYPASS", w.Header().Get("X-Ogem-Cache"))
	assert.Equal(t, "false", w.Header().Get("X-Ogem-Hedged"))

	var resp openai.ChatCompletionResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "ok-from-vertex-us-east1-gemini-3.8-flash", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, 1, ep1.chatCalls)
	assert.Equal(t, 1, ep2.chatCalls)
}

func TestExecution_ServerSideFallbackModelChain(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	failingOpenAI := &flexMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return nil, fmt.Errorf("unexpected status code: 503: service unavailable")
		},
	}
	healthyClaude := &flexMockEndpoint{
		providerName: "claude",
		regionName:   "claude",
	}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{failingOpenAI, healthyClaude},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}},
					},
				},
			},
			"claude": {
				Regions: map[string]*ogem.RegionStatus{
					"claude": {
						Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 6000}},
					},
				},
			},
		},
		fallbackModels: map[string][]string{
			"gpt-6.2-sol": {"claude-sonnet-5-5", "gemini-3.8-flash"},
		},
		stateManager: sm,
		logger:       logger,
	}

	reqBody := `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"fallback test"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	w := httptest.NewRecorder()

	proxy.HandleChatCompletions(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "claude", w.Header().Get("X-Ogem-Provider"))
	assert.Equal(t, "claude-sonnet-5-5", w.Header().Get("X-Ogem-Model"))
	assert.Equal(t, 1, failingOpenAI.chatCalls)
	assert.Equal(t, 1, healthyClaude.chatCalls)
}

func TestExecution_SpeculativeHedgedMultiRegion(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	var primaryCanceled atomic.Bool
	slowPrimary := &flexMockEndpoint{
		providerName: "vertex",
		regionName:   "us-central1",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			select {
			case <-ctx.Done():
				primaryCanceled.Store(true)
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
				text := "slow-primary"
				return &openai.ChatCompletionResponse{
					Id:      "chatcmpl-slow",
					Model:   req.Model,
					Choices: []openai.Choice{{FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &text}}}},
				}, nil
			}
		},
	}
	fastBackup := &flexMockEndpoint{
		providerName: "vertex",
		regionName:   "us-east4",
	}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{slowPrimary, fastBackup},
		endpointStatus: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"us-central1": {
						Latency: 5 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-4-carbon", MaxRequestsPerMinute: 6000}},
					},
					"us-east4": {
						Latency: 15 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-4-carbon", MaxRequestsPerMinute: 6000}},
					},
				},
			},
		},
		stateManager: sm,
		router:       routing.NewRouter(routing.DefaultRoutingConfig(), nil, logger),
		hedgeExecutor: routing.NewHedgeExecutor(routing.HedgePolicy{
			Enabled:      true,
			Delay:        15 * time.Millisecond,
			MaxHedgeRate: 1.0,
		}),
		logger: logger,
	}

	reqBody := `{"model":"gemini-4-carbon","messages":[{"role":"user","content":"hedge me"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	w := httptest.NewRecorder()

	proxy.HandleChatCompletions(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "true", w.Header().Get("X-Ogem-Hedged"))
	assert.Equal(t, "us-east4", w.Header().Get("X-Ogem-Region"))
	assert.Eventually(t, primaryCanceled.Load, time.Second, 5*time.Millisecond, "slow primary must be canceled when hedge wins")
}

func TestExecution_TPMEnforcementFailover(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	ep1 := &flexMockEndpoint{providerName: "vertex", regionName: "us-central1"}
	ep2 := &flexMockEndpoint{providerName: "vertex", regionName: "us-west1"}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep1, ep2},
		endpointStatus: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"us-central1": {
						Latency: 5 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 30}},
					},
					"us-west1": {
						Latency: 20 * time.Millisecond,
						Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 10000}},
					},
				},
			},
		},
		stateManager: sm,
		logger:       logger,
	}

	reqBody := `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"first request consumes 30 actual tokens"}]}`

	// First request goes to ep1 and consumes 30 actual tokens (full TPM budget of ep1).
	w1 := httptest.NewRecorder()
	proxy.HandleChatCompletions(w1, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody)))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "us-central1", w1.Header().Get("X-Ogem-Region"))

	// Second request cannot fit in ep1's 30 TPM window -> transparently fails over to ep2!
	w2 := httptest.NewRecorder()
	proxy.HandleChatCompletions(w2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody)))
	require.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "us-west1", w2.Header().Get("X-Ogem-Region"))
}

func TestSleepWithContext_Cancelable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := sleepWithContext(ctx, 10*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 200*time.Millisecond)
}

func TestStreaming_AuthUsageChannelDrainAndPIIRedaction(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	vkm := auth.NewMemoryManager()
	restrictedKey, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "gpt-only",
		Models: []string{"gpt-6.2-sol"},
	})
	require.NoError(t, err)

	// Endpoint closes errorCh BEFORE final chunk is read (testing channel-drain fix)
	// AND splits PII email across multiple streaming deltas!
	streamEP := &flexMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			respCh := make(chan *openai.ChatCompletionStreamResponse, 5)
			errCh := make(chan error, 1)

			parts := []string{"Contact ", "alice@", "example.com ", "for help."}
			for _, p := range parts {
				txt := p
				respCh <- &openai.ChatCompletionStreamResponse{
					Id:    "chatcmpl-pii-1",
					Model: req.Model,
					Choices: []openai.ChoiceDelta{{
						Index: 0,
						Delta: openai.MessageDelta{Content: &txt},
					}},
				}
			}
			stop := "stop"
			respCh <- &openai.ChatCompletionStreamResponse{
				Id:    "chatcmpl-pii-1",
				Model: req.Model,
				Choices: []openai.ChoiceDelta{{
					Index:        0,
					FinishReason: &stop,
				}},
				Usage: &openai.Usage{PromptTokens: 40, CompletionTokens: 12, TotalTokens: 52},
			}
			// Deliberately close errorCh FIRST (simulating LIFO defer order) before closing respCh!
			close(errCh)
			close(respCh)
			return respCh, errCh
		},
	}

	piiMasker, err := security.NewPIIMasker(security.DefaultPIIMaskingConfig(), logger)
	require.NoError(t, err)

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{streamEP},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
							{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
		},
		config: &config.Config{
			EnableVirtualKeys:        true,
			EnableStreamPIIRedaction: true,
		},
		stateManager: sm,
		authManager:  vkm,
		router:       routing.NewRouter(routing.DefaultRoutingConfig(), nil, logger),
		piiMasker:    piiMasker,
		logger:       logger,
	}

	t.Run("rejects disallowed model on streaming request", func(t *testing.T) {
		body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req = req.WithContext(auth.WithIdentity(req.Context(), auth.VirtualKeyIdentity(restrictedKey)))
		w := httptest.NewRecorder()

		proxy.HandleChatCompletions(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), `"permission_error"`)
	})

	t.Run("drains all chunks, redacts split PII, flushes remainder, and accounts usage", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req = req.WithContext(auth.WithIdentity(req.Context(), auth.VirtualKeyIdentity(restrictedKey)))
		w := httptest.NewRecorder()

		proxy.HandleChatCompletions(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
		assert.Equal(t, "openai", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gpt-6.2-sol", w.Header().Get("X-Ogem-Model"))

		rawSSE := w.Body.String()
		assert.Contains(t, rawSSE, "data: [DONE]")
		assert.NotContains(t, rawSSE, "alice@example.com", "split PII email must be redacted in stream")
		assert.Contains(t, rawSSE, "[EMAIL]")
		assert.Contains(t, rawSSE, "for help.", "final buffered text must be flushed before [DONE]")

		// Verify usage accounting recorded the 52 tokens from the final usage chunk!
		updatedKey, err := vkm.GetKey(context.Background(), restrictedKey.ID)
		require.NoError(t, err)
		require.NotNil(t, updatedKey.UsageStats)
		assert.Equal(t, int64(52), updatedKey.UsageStats.TotalTokens)
		assert.Equal(t, int64(1), updatedKey.UsageStats.TotalRequests)
		assert.Greater(t, updatedKey.UsageStats.TotalCost, 0.0)

		stats := proxy.Stats()
		assert.Equal(t, int64(52), stats.TotalTokens)
		assert.Greater(t, stats.TotalCostUSD, 0.0)
	})
}

func TestStreaming_MidStreamErrorSafeJSONAndFallbackReset(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	t.Run("mid-stream error produces valid JSON SSE error frame without injection", func(t *testing.T) {
		brokenMidStream := &flexMockEndpoint{
			providerName: "openai",
			regionName:   "openai",
			streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
				errCh := make(chan error, 1)
				go func() {
					defer close(respCh)
					defer close(errCh)
					part := "partial"
					respCh <- &openai.ChatCompletionStreamResponse{
						Id:      "chatcmpl-err",
						Model:   req.Model,
						Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &part}}},
					}
					errCh <- errors.New("boom \"quoted\"\nwith newline")
				}()
				return respCh, errCh
			},
		}

		proxy := &ModelProxy{
			endpoints: []provider.AiEndpoint{brokenMidStream},
			endpointStatus: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
			stateManager: sm,
			logger:       logger,
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		lines := strings.Split(w.Body.String(), "\n")
		foundErrJSON := false
		for _, line := range lines {
			if strings.HasPrefix(line, "data: ") && !strings.Contains(line, "[DONE]") {
				payload := strings.TrimPrefix(line, "data: ")
				var obj map[string]any
				require.NoError(t, json.Unmarshal([]byte(payload), &obj), "every SSE data line must be valid JSON")
				if _, hasErr := obj["error"]; hasErr {
					foundErrJSON = true
				}
			}
		}
		assert.True(t, foundErrJSON, "mid-stream error must emit valid JSON error frame")
	})

	t.Run("streaming fallback model succeeds without spurious error frame", func(t *testing.T) {
		failPrimary := &flexMockEndpoint{
			providerName: "openai",
			regionName:   "openai",
			streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				respCh := make(chan *openai.ChatCompletionStreamResponse)
				errCh := make(chan error, 1)
				errCh <- errors.New("status code: 503")
				close(respCh)
				close(errCh)
				return respCh, errCh
			},
		}
		healthyFallback := &flexMockEndpoint{providerName: "claude", regionName: "claude"}

		proxy := &ModelProxy{
			endpoints: []provider.AiEndpoint{failPrimary, healthyFallback},
			endpointStatus: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
				"claude": {Regions: map[string]*ogem.RegionStatus{
					"claude": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 6000}}},
				}},
			},
			fallbackModels: map[string][]string{"gpt-6.2-sol": {"claude-sonnet-5-5"}},
			stateManager:   sm,
			logger:         logger,
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "claude-sonnet-5-5", w.Header().Get("X-Ogem-Model"))
		assert.NotContains(t, w.Body.String(), `"error"`)
		assert.Contains(t, w.Body.String(), "hello stream")
		assert.Contains(t, w.Body.String(), "data: [DONE]")
	})
}

func TestAudioTranscriptionAndSpeechContentType(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	ep := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{
					{Name: "gpt-4o-transcribe", MaxRequestsPerMinute: 6000},
					{Name: "gpt-4o-mini-tts", MaxRequestsPerMinute: 6000},
				}},
			}},
		},
		stateManager: sm,
		logger:       logger,
	}

	t.Run("audio transcription forwards real audio bytes, filename, and content type", func(t *testing.T) {
		audioPayload := []byte("RIFF\x24\x00\x00\x00WAVEfmt-sample-bytes")
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)

		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", `form-data; name="file"; filename="clip.wav"`)
		hdr.Set("Content-Type", "audio/wav")
		part, err := writer.CreatePart(hdr)
		require.NoError(t, err)
		_, err = part.Write(audioPayload)
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("model", "gpt-4o-transcribe"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()

		proxy.HandleAudioTranscriptions(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.NotNil(t, ep.lastAudioReq)
		assert.Equal(t, audioPayload, ep.lastAudioReq.AudioData)
		assert.Equal(t, "clip.wav", ep.lastAudioReq.Filename)
		assert.Equal(t, "audio/wav", ep.lastAudioReq.ContentType)
	})

	t.Run("text-to-speech maps response_format to accurate Content-Type", func(t *testing.T) {
		formats := []struct {
			format      string
			contentType string
		}{
			{"wav", "audio/wav"},
			{"flac", "audio/flac"},
			{"opus", "audio/opus"},
			{"aac", "audio/aac"},
			{"pcm", "audio/pcm"},
			{"mp3", "audio/mpeg"},
			{"", "audio/mpeg"},
		}
		for _, tc := range formats {
			payload := fmt.Sprintf(`{"model":"gpt-4o-mini-tts","input":"hello","voice":"alloy","response_format":%q}`, tc.format)
			req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(payload))
			w := httptest.NewRecorder()

			proxy.HandleAudioSpeech(w, req)

			require.Equal(t, http.StatusOK, w.Code, "format %q", tc.format)
			assert.Equal(t, tc.contentType, w.Header().Get("Content-Type"), "format %q", tc.format)
			assert.Equal(t, "AUDIO-BYTES", w.Body.String())
		}
	})
}

func TestJobOwnerStore_PersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/fine_tuning_owners.json"

	store1 := newJobOwnerStore(path)
	store1.RecordWithOwner("ftjob-tenant-a", files.OwnerScope("vk-a"), "vk-a")
	store1.RecordWithOwner("ftjob-admin", files.AdminScope(), "")

	// Simulate server restart by loading fresh store from same file.
	store2 := newJobOwnerStore(path)
	assert.True(t, store2.CanAccess("ftjob-tenant-a", files.OwnerScope("vk-a")))
	assert.False(t, store2.CanAccess("ftjob-tenant-a", files.OwnerScope("vk-b")))
	assert.True(t, store2.CanAccess("ftjob-tenant-a", files.AdminScope()))
	assert.True(t, store2.CanAccess("ftjob-admin", files.AdminScope()))
	assert.False(t, store2.CanAccess("ftjob-admin", files.OwnerScope("vk-a")))
}

// A request the requested model refuses as invalid (an unsupported temperature) is not
// served by another model, and the caller sees the requested model's error, not the
// last fallback's. Before, gpt-6.2-astra answered with a Vertex 404 for gemini-4-carbon.
func TestExecution_FallbackChainStopsOnInvalidRequestAndReportsTheRequestedModel(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	refusing := &flexMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return nil, &provider.HTTPStatusError{StatusCode: http.StatusBadRequest, Message: "temperature does not support 0.7 with this model"}
		},
	}
	fallback := &flexMockEndpoint{providerName: "claude", regionName: "claude"}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{refusing, fallback},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-astra", MaxRequestsPerMinute: 6000}}}}},
			"claude": {Regions: map[string]*ogem.RegionStatus{"claude": {Models: []*ogem.SupportedModel{{Name: "claude-opus-5-5", MaxRequestsPerMinute: 6000}}}}},
		},
		fallbackModels: map[string][]string{"gpt-6.2-astra": {"claude-opus-5-5"}},
		stateManager:   sm,
		logger:         logger,
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-astra","temperature":0.7,"messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	proxy.HandleChatCompletions(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, 0, fallback.chatCalls)
}

// When the requested model is unavailable and every fallback fails too, the error is
// the requested model's.
func TestExecution_FallbackChainReportsTheRequestedModelsError(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	limited := &flexMockEndpoint{
		providerName: "openai", regionName: "openai",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return nil, &provider.HTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "quota exceeded"}
		},
	}
	missing := &flexMockEndpoint{
		providerName: "vertex", regionName: "us-west4",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return nil, &provider.HTTPStatusError{StatusCode: http.StatusNotFound, Message: "publisher model not found"}
		},
	}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{limited, missing},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-5.4", MaxRequestsPerMinute: 6000}}}}},
			"vertex": {Regions: map[string]*ogem.RegionStatus{"us-west4": {Models: []*ogem.SupportedModel{{Name: "gemini-4-hydrogen", MaxRequestsPerMinute: 6000}}}}},
		},
		fallbackModels: map[string][]string{"gpt-5.4": {"gemini-4-hydrogen"}},
		stateManager:   sm,
		logger:         logger,
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	proxy.HandleChatCompletions(w, req)

	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, 1, missing.chatCalls)
}
