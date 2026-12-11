package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

type dataPlaneTestEndpoint struct {
	prov      string
	reg       string
	chatFn    func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn  func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	embedFn   func(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error)
	chatCalls atomic.Int32
}

func (e *dataPlaneTestEndpoint) Provider() string { return e.prov }
func (e *dataPlaneTestEndpoint) Region() string   { return e.reg }
func (e *dataPlaneTestEndpoint) Ping(_ context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (e *dataPlaneTestEndpoint) Shutdown() error { return nil }
func (e *dataPlaneTestEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	e.chatCalls.Add(1)
	if e.chatFn != nil {
		return e.chatFn(ctx, req)
	}
	content := "ok from " + e.prov + "/" + e.reg
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-test",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index: 0,
			Message: openai.Message{
				Role:    "assistant",
				Content: &openai.MessageContent{String: &content},
			},
			FinishReason: "stop",
		}},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}, nil
}
func (e *dataPlaneTestEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	e.chatCalls.Add(1)
	if e.streamFn != nil {
		return e.streamFn(ctx, req)
	}
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	go func() {
		defer close(ch)
		defer close(errCh)
		txt := "hello stream"
		stop := "stop"
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "chatcmpl-stream-1",
			Model:   req.Model,
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &txt}}},
		}
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "chatcmpl-stream-1",
			Model:   req.Model,
			Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &stop}},
		}
	}()
	return ch, errCh
}
func (e *dataPlaneTestEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	e.chatCalls.Add(1)
	if e.embedFn != nil {
		return e.embedFn(ctx, req)
	}
	return &openai.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data: []openai.EmbeddingObject{{
			Object:    "embedding",
			Index:     0,
			Embedding: []float32{0.1, 0.2, 0.3},
		}},
		Usage: openai.EmbeddingUsage{PromptTokens: 5, TotalTokens: 5},
	}, nil
}
func (e *dataPlaneTestEndpoint) GenerateImage(_ context.Context, _ *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) TranscribeAudio(_ context.Context, _ *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) TranslateAudio(_ context.Context, _ *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) GenerateSpeech(_ context.Context, _ *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) ModerateContent(_ context.Context, _ *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) CreateFineTuningJob(_ context.Context, _ *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) GetFineTuningJob(_ context.Context, _ string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) ListFineTuningJobs(_ context.Context, _ *string, _ *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("not implemented")
}
func (e *dataPlaneTestEndpoint) CancelFineTuningJob(_ context.Context, _ string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}

func newDataPlaneTestProxy(t *testing.T, cfgMutator func(*config.Config)) *ModelProxy {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       t.TempDir(),
	}
	if cfgMutator != nil {
		cfgMutator(cfg)
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)
	return proxy
}

func TestDataPlane_SSEKeepaliveAndBootstrapFailover(t *testing.T) {
	proxy := newDataPlaneTestProxy(t, func(cfg *config.Config) {
		cfg.Keepalive = &protocol.KeepaliveConfig{
			Interval: 20 * time.Millisecond,
		}
		cfg.StreamBootstrap = &protocol.BootstrapBufferConfig{
			MaxFrames: 16,
		}
	})

	// Endpoint 1 emits an HTTP-200 retryable overload error before any content.
	ep1 := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "us-east",
		streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse, 1)
			errCh := make(chan error, 1)
			go func() {
				defer close(ch)
				defer close(errCh)
				errCh <- errors.New("overloaded_error: upstream temporarily overloaded")
			}()
			return ch, errCh
		},
	}

	// Endpoint 2 succeeds slowly so keepalive fires cleanly mid-stream.
	ep2 := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "us-west",
		streamFn: func(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse, 2)
			errCh := make(chan error, 1)
			go func() {
				defer close(ch)
				defer close(errCh)
				t1 := "first "
				t2 := "second"
				stop := "stop"
				ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-failover",
					Model:   req.Model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &t1}}},
				}
				time.Sleep(55 * time.Millisecond)
				ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-failover",
					Model:   req.Model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &t2}, FinishReason: &stop}},
				}
			}()
			return ch, errCh
		},
	}

	require.NoError(t, proxy.RegisterEndpoint(ep1, "gpt-4o"))
	require.NoError(t, proxy.RegisterEndpoint(ep2, "gpt-4o"))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, "first ")
	assert.Contains(t, body, "second")
	assert.Contains(t, body, ": ogem-keepalive\n\n")
	assert.Contains(t, body, "data: [DONE]\n\n")
	assert.Equal(t, int32(1), ep1.chatCalls.Load())
	assert.Equal(t, int32(1), ep2.chatCalls.Load())
}

func TestDataPlane_ThinkingSuffixAndCrossProviderSanitization(t *testing.T) {
	proxy := newDataPlaneTestProxy(t, nil)

	var capturedEffort string
	var capturedBudget int32
	var capturedThinkingBlocks int

	epOpenAI := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "openai",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			if req.ReasoningEffort != nil {
				capturedEffort = *req.ReasoningEffort
			}
			if req.Thinking != nil && req.Thinking.BudgetTokens != nil {
				capturedBudget = *req.Thinking.BudgetTokens
			}
			for _, m := range req.Messages {
				capturedThinkingBlocks += len(m.ThinkingBlocks)
			}
			txt := "sanitized ok"
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-think",
				Model:   req.Model,
				Choices: []openai.Choice{{Index: 0, Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}}, FinishReason: "stop"}},
				Usage:   openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			}, nil
		},
	}

	epClaude := &dataPlaneTestEndpoint{
		prov: "claude",
		reg:  "claude",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			if req.Thinking != nil && req.Thinking.BudgetTokens != nil {
				capturedBudget = *req.Thinking.BudgetTokens
			}
			txt := "claude thinking ok"
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-claude-think",
				Model:   req.Model,
				Choices: []openai.Choice{{Index: 0, Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}}, FinishReason: "stop"}},
				Usage:   openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			}, nil
		},
	}

	require.NoError(t, proxy.RegisterEndpoint(epOpenAI, "gpt-5"))
	require.NoError(t, proxy.RegisterEndpoint(epClaude, "claude-opus-4-6"))

	// 1. Inline (high) thinking suffix + foreign Anthropic ThinkingBlock stripped for OpenAI target
	reqBody := `{
		"model": "gpt-5(high)",
		"messages": [
			{"role": "assistant", "content": "prev", "thinking_blocks": [{"type": "thinking", "thinking": "secret", "signature": "sig_anthropic_123"}]},
			{"role": "user", "content": "next"}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "high", capturedEffort)
	assert.Equal(t, 0, capturedThinkingBlocks, "Anthropic thinking blocks must be sanitized for OpenAI target")

	// 2. Inline numeric thinking budget (16384)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-opus-4-6(16384)","messages":[{"role":"user","content":"solve"}]}`))
	rec2 := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Equal(t, int32(16384), capturedBudget)
}

func TestDataPlane_ErrorClassFallbacksAndModelScopedCooldowns(t *testing.T) {
	proxy := newDataPlaneTestProxy(t, func(cfg *config.Config) {
		cfg.Fallbacks = &routing.FallbackPolicy{
			ContextWindowFallbacks: map[string][]string{
				"small-ctx": {"large-ctx"},
			},
		}
	})

	epSmall := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "us-east",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			if req.Model == "small-ctx" {
				return nil, &provider.HTTPStatusError{
					StatusCode: http.StatusBadRequest,
					Code:       "context_length_exceeded",
					Message:    "maximum context length exceeded",
				}
			}
			if req.Model == "model-a" {
				return nil, &provider.HTTPStatusError{
					StatusCode: http.StatusTooManyRequests,
					Code:       "rate_limit_exceeded",
					Message:    "too many requests for model-a",
				}
			}
			txt := "ok " + req.Model
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-" + req.Model,
				Model:   req.Model,
				Choices: []openai.Choice{{Index: 0, Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}}, FinishReason: "stop"}},
			}, nil
		},
	}
	epBackup := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "us-west",
	}

	require.NoError(t, proxy.RegisterEndpoint(epSmall, "small-ctx", "model-a", "model-b"))
	require.NoError(t, proxy.RegisterEndpoint(epBackup, "large-ctx", "model-a"))

	// 1. Context window overflow triggers ContextWindowFallbacks -> large-ctx, and NEVER trips cooldown/breaker!
	rec := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"small-ctx","messages":[{"role":"user","content":"long prompt"}]}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "ok from openai/us-west")
	assert.Empty(t, proxy.CooldownTracker().Snapshot(), "context_window error must not trip endpoint cooldown")

	// 2. Model-level 429 on model-a cools down (openai, us-east, model-a) and fails over to openai/us-west,
	//    while model-b on (openai, us-east) stays 100% available!
	recA := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(recA, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"a"}]}`)))
	require.Equal(t, http.StatusOK, recA.Code, recA.Body.String())
	assert.Contains(t, recA.Body.String(), "ok from openai/us-west")

	availA, _ := proxy.CooldownTracker().IsAvailable(context.Background(), "openai", "us-east", "model-a", "us-east")
	availB, _ := proxy.CooldownTracker().IsAvailable(context.Background(), "openai", "us-east", "model-b", "us-east")
	assert.False(t, availA, "model-a should be cooled down on openai/us-east")
	assert.True(t, availB, "model-b must NOT be cooled down by model-a 429")

	recB := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(recB, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-b","messages":[{"role":"user","content":"b"}]}`)))
	require.Equal(t, http.StatusOK, recB.Code, recB.Body.String())
	assert.Contains(t, recB.Body.String(), "ok model-b")
}

func TestDataPlane_PayloadRulesSpoolAndStreamEmbeddingsCache(t *testing.T) {
	spoolDir := t.TempDir()
	proxy := newDataPlaneTestProxy(t, func(cfg *config.Config) {
		cfg.PayloadRules = &payload.RulesConfig{
			Default: []payload.Rule{
				{
					Name:   "inject-temp",
					Models: []string{"gpt-*"},
					Params: map[string]any{"temperature": 0.25},
				},
			},
			Override: []payload.Rule{
				{
					Name:      "tag-response",
					Direction: payload.DirectionResponse,
					Models:    []string{"gpt-*"},
					Params:    map[string]any{"system_fingerprint": "fp_rule_tagged"},
				},
			},
		}
		cfg.Diagnostics = &diagnostics.SpoolConfig{
			Enabled:    true,
			Dir:        spoolDir,
			MaxEntries: 20,
		}
		cfg.Cache = &cache.CacheConfig{
			Enabled:    true,
			Strategy:   cache.StrategyExact,
			Backend:    cache.BackendMemory,
			DefaultTTL: time.Minute,
		}
	})

	var observedTemp float32
	ep := &dataPlaneTestEndpoint{
		prov: "openai",
		reg:  "openai",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			if req.Model == "fail-model" {
				return nil, &provider.HTTPStatusError{StatusCode: http.StatusBadGateway, Message: "bad gateway"}
			}
			if req.Temperature != nil {
				observedTemp = *req.Temperature
			}
			txt := "cached ok"
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-pr",
				Model:   req.Model,
				Choices: []openai.Choice{{Index: 0, Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}}, FinishReason: "stop"}},
				Usage:   openai.Usage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8},
			}, nil
		},
	}
	require.NoError(t, proxy.RegisterEndpoint(ep, "gpt-4o", "fail-model", "text-embedding-3-small"))

	// 1. Payload rules: default request param + response override
	rec := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"rules"}]}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.InDelta(t, 0.25, observedTemp, 1e-5)
	var respObj map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &respObj))
	assert.Equal(t, "fp_rule_tagged", respObj["system_fingerprint"])

	// 2. Diagnostics spool captures upstream error automatically
	recErr := httptest.NewRecorder()
	errReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fail-model","messages":[{"role":"user","content":"boom"}]}`))
	errReq = errReq.WithContext(WithRequestID(errReq.Context(), "req_spool_auto_1"))
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(recErr, errReq)
	assert.Equal(t, http.StatusInternalServerError, recErr.Code)
	spooled, err := proxy.RequestSpool().Get("req_spool_auto_1")
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, spooled.StatusCode)

	// 3. Streaming cache miss -> store -> hit replay without hitting upstream twice
	callsBeforeStream := ep.chatCalls.Load()
	streamBody := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"stream cache me"}]}`
	recS1 := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(recS1, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(streamBody)))
	require.Equal(t, http.StatusOK, recS1.Code)
	assert.Equal(t, callsBeforeStream+1, ep.chatCalls.Load())

	recS2 := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(recS2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(streamBody)))
	require.Equal(t, http.StatusOK, recS2.Code)
	assert.Equal(t, callsBeforeStream+1, ep.chatCalls.Load(), "second identical stream request should replay from stream cache")
	assert.Equal(t, "HIT", recS2.Header().Get("X-Ogem-Cache"))
	assert.Contains(t, recS2.Body.String(), "hello stream")

	// 4. Embeddings cache miss -> store -> hit without hitting upstream twice
	callsBeforeEmbed := ep.chatCalls.Load()
	embedBody := `{"model":"text-embedding-3-small","input":"hello embedding"}`
	recE1 := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleEmbeddings)(recE1, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(embedBody)))
	require.Equal(t, http.StatusOK, recE1.Code)
	assert.Equal(t, callsBeforeEmbed+1, ep.chatCalls.Load())

	recE2 := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleEmbeddings)(recE2, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(embedBody)))
	require.Equal(t, http.StatusOK, recE2.Code)
	assert.Equal(t, callsBeforeEmbed+1, ep.chatCalls.Load(), "second identical embedding request should hit cache")
	assert.Equal(t, "HIT", recE2.Header().Get("X-Ogem-Cache"))
}

func TestDataPlane_ResponsesWebSocketBridge(t *testing.T) {
	proxy := newDataPlaneTestProxy(t, func(cfg *config.Config) {
		cfg.EnableResponsesWS = true
	})

	ep := &dataPlaneTestEndpoint{prov: "openai", reg: "openai"}
	require.NoError(t, proxy.RegisterEndpoint(ep, "gpt-4o"))

	srv := httptest.NewServer(proxy.HandleRealtimeAuthentication(proxy.HandleResponses))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/responses"
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gpt-4o",
		"input": "hello over websocket",
	}))

	var seenTypes []string
	var fullText strings.Builder
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, raw, readErr := conn.ReadMessage()
		require.NoError(t, readErr)
		var ev struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		require.NoError(t, json.Unmarshal(raw, &ev))
		seenTypes = append(seenTypes, ev.Type)
		if ev.Type == "response.output_text.delta" {
			fullText.WriteString(ev.Delta)
		}
		if ev.Type == "response.completed" || ev.Type == "response.failed" || ev.Type == "error" {
			break
		}
	}

	assert.Contains(t, seenTypes, "response.created")
	assert.Contains(t, seenTypes, "response.completed")
	assert.Equal(t, "hello stream", fullText.String())
}
