package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

type benchFastEndpoint struct {
	providerName string
	regionName   string
	chunkCount   int
	seq          atomic.Uint64
	chunks       []*openai.ChatCompletionStreamResponse
}

func newBenchFastEndpoint(providerName, regionName string, chunkCount int) *benchFastEndpoint {
	ep := &benchFastEndpoint{
		providerName: providerName,
		regionName:   regionName,
		chunkCount:   chunkCount,
		chunks:       make([]*openai.ChatCompletionStreamResponse, 0, chunkCount+2),
	}
	role := "assistant"
	firstText := "Hello"
	ep.chunks = append(ep.chunks, &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-bench-stream",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   "claude-sonnet-5-5",
		Choices: []openai.ChoiceDelta{{
			Index: 0,
			Delta: openai.MessageDelta{
				Role:    &role,
				Content: &firstText,
			},
		}},
	})
	for i := 1; i < chunkCount; i++ {
		tok := fmt.Sprintf(" token-%d", i)
		ep.chunks = append(ep.chunks, &openai.ChatCompletionStreamResponse{
			Id:      "chatcmpl-bench-stream",
			Object:  "chat.completion.chunk",
			Created: 1730000000,
			Model:   "claude-sonnet-5-5",
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					Content: &tok,
				},
			}},
		})
	}
	stopReason := "stop"
	ep.chunks = append(ep.chunks, &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-bench-stream",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   "claude-sonnet-5-5",
		Choices: []openai.ChoiceDelta{{
			Index:        0,
			FinishReason: &stopReason,
		}},
		Usage: &openai.Usage{
			PromptTokens:     42,
			CompletionTokens: clampInt32(int64(chunkCount)),
			TotalTokens:      clampInt32(int64(42 + chunkCount)),
		},
	})
	return ep
}

func (e *benchFastEndpoint) Provider() string { return e.providerName }
func (e *benchFastEndpoint) Region() string   { return e.regionName }
func (e *benchFastEndpoint) Ping(context.Context) (time.Duration, error) {
	return 5 * time.Millisecond, nil
}
func (e *benchFastEndpoint) Shutdown() error { return nil }

func (e *benchFastEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	idNum := e.seq.Add(1)
	content := "This is a fast benchmark response from the mock upstream provider."
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-bench-" + strconv.FormatUint(idNum, 10),
		Object:  "chat.completion",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			FinishReason: "stop",
			Message: openai.Message{
				Role: "assistant",
				Content: &openai.MessageContent{
					String: &content,
				},
			},
		}},
		Usage: openai.Usage{
			PromptTokens:     42,
			CompletionTokens: 16,
			TotalTokens:      58,
		},
	}, nil
}

func (e *benchFastEndpoint) GenerateChatCompletionStream(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	ch := make(chan *openai.ChatCompletionStreamResponse, len(e.chunks))
	errCh := make(chan error, 1)
	for _, c := range e.chunks {
		ch <- c
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (e *benchFastEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *benchFastEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

// buildBenchProxy constructs a realistic production-scale ModelProxy with:
//   - 30 configured active regions across vertex, bedrock, and openai
//   - 20 unconfigured providers still present in endpointStatus (simulating default catalog)
//   - 100+ configured models
//   - Virtual key authentication, Prometheus metrics, activity ring, and JSON production logger (discarded sink)
func buildBenchProxy(b *testing.B, chunkCount int) (*ModelProxy, http.Handler, string) {
	b.Helper()

	const benchRPM = 1_000_000_000 // ~60ns interval so benchmarks measure proxy overhead, not artificial sleeps

	// Build a catalog of 104 models per region including primary target models.
	makeModels := func() []*ogem.SupportedModel {
		models := make([]*ogem.SupportedModel, 0, 104)
		models = append(models,
			&ogem.SupportedModel{Name: "claude-sonnet-5-5", OtherNames: []string{"claude-sonnet-5-5-20260901"}, MaxRequestsPerMinute: benchRPM},
			&ogem.SupportedModel{Name: "gpt-6.2-sol", OtherNames: []string{"gpt-6.2-sol-latest"}, MaxRequestsPerMinute: benchRPM},
			&ogem.SupportedModel{Name: "gemini-3.7-pro", MaxRequestsPerMinute: benchRPM},
			&ogem.SupportedModel{Name: "gemini-3.7-flash", MaxRequestsPerMinute: benchRPM},
		)
		for i := 0; i < 100; i++ {
			models = append(models, &ogem.SupportedModel{
				Name:                 fmt.Sprintf("catalog-model-%03d", i),
				MaxRequestsPerMinute: benchRPM,
			})
		}
		return models
	}

	providersStatus := ogem.ProvidersStatus{}
	liveEndpoints := make([]provider.AiEndpoint, 0, 30)

	// 30 configured active regions across 3 active providers (15 vertex, 10 bedrock, 5 openai).
	activeSpecs := []struct {
		prov    string
		regions int
	}{
		{"vertex", 15},
		{"bedrock", 10},
		{"openai", 5},
	}
	for _, spec := range activeSpecs {
		regMap := make(map[string]*ogem.RegionStatus, spec.regions)
		for i := 0; i < spec.regions; i++ {
			regName := fmt.Sprintf("%s-region-%02d", spec.prov, i)
			regMap[regName] = &ogem.RegionStatus{
				Models:  makeModels(),
				Latency: time.Duration(10+i) * time.Millisecond,
			}
			liveEndpoints = append(liveEndpoints, newBenchFastEndpoint(spec.prov, regName, chunkCount))
		}
		providersStatus[spec.prov] = &ogem.ProviderStatus{Regions: regMap}
	}

	// 20 unconfigured providers present in endpointStatus with NO live endpoints in s.endpoints.
	// This mirrors real production deployments where default catalog entries remain in ProvidersStatus.
	for p := 0; p < 20; p++ {
		provName := fmt.Sprintf("unconfigured-prov-%02d", p)
		providersStatus[provName] = &ogem.ProviderStatus{
			Regions: map[string]*ogem.RegionStatus{
				"default-region-a": {Models: makeModels(), Latency: 20 * time.Millisecond},
				"default-region-b": {Models: makeModels(), Latency: 25 * time.Millisecond},
			},
		}
	}

	// Use a real production JSON encoder writing to io.Discard so any warning log storm
	// (such as "Failed to get endpoint") reflects its real CPU & allocation cost.
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(io.Discard),
		zapcore.InfoLevel,
	)
	logger := zap.New(core).Sugar()

	sm, cleanup := state.NewMemoryManager(16 << 20)
	b.Cleanup(cleanup)

	authMgr := auth.NewMemoryManager()
	vk, err := authMgr.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "bench-key",
		Models: []string{"*"},
	})
	if err != nil {
		b.Fatalf("CreateKey failed: %v", err)
	}

	cfg := &config.Config{
		OgemApiKey:        "bench-master-key",
		MasterApiKey:      "bench-master-key",
		EnableVirtualKeys: true,
		EnableMetrics:     true,
		FileStorageDir:    b.TempDir(),
		RetryInterval:     "1m",
		PingInterval:      "0",
		Providers:         providersStatus,
		Routing: &routing.RoutingConfig{
			Strategy:      routing.StrategyLatency,
			EnableMetrics: true,
		},
		FallbackModels: map[string][]string{
			"claude-sonnet-5-5": {"gpt-6.2-sol"},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, authMgr, logger)
	if err != nil {
		b.Fatalf("NewProxyServer failed: %v", err)
	}
	b.Cleanup(proxy.Shutdown)

	// Attach the 30 live mock endpoints (simulating configured cloud endpoints).
	proxy.mutex.Lock()
	proxy.endpoints = liveEndpoints
	proxy.mutex.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	mux.HandleFunc("/v1/messages", proxy.HandleAuthentication(proxy.HandleMessages))
	handler := proxy.WrapHTTPHandler(mux)

	return proxy, handler, vk.Key
}

func BenchmarkServerChatCompletionSync(b *testing.B) {
	_, handler, apiKey := buildBenchProxy(b, 40)
	reqBody := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"system","content":"You are a concise assistant."},{"role":"user","content":"Summarize the current deployment status in one sentence."}],"max_tokens":128}`)

	// Warm up one request before timing.
	warmReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	warmReq.Header.Set("Authorization", "Bearer "+apiKey)
	warmReq.Header.Set("Content-Type", "application/json")
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: status=%d body=%s", warmRec.Code, warmRec.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}
	})
}

func BenchmarkServerChatCompletionStream(b *testing.B) {
	_, handler, apiKey := buildBenchProxy(b, 40)
	reqBody := []byte(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"system","content":"You are a concise assistant."},{"role":"user","content":"Stream a 40-token benchmark response."}]}`)

	// Warm up one request before timing.
	warmReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	warmReq.Header.Set("Authorization", "Bearer "+apiKey)
	warmReq.Header.Set("Content-Type", "application/json")
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: status=%d body=%s", warmRec.Code, warmRec.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}
	})
}

func BenchmarkServerAnthropicMessagesStream(b *testing.B) {
	_, handler, apiKey := buildBenchProxy(b, 40)
	reqBody := []byte(`{"model":"claude-sonnet-5-5","max_tokens":256,"stream":true,"system":"You are a concise assistant.","messages":[{"role":"user","content":"Stream a 40-token Anthropic benchmark response."}]}`)

	// Warm up one request before timing.
	warmReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	warmReq.Header.Set("x-api-key", apiKey)
	warmReq.Header.Set("anthropic-version", "2023-06-01")
	warmReq.Header.Set("Content-Type", "application/json")
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: status=%d body=%s", warmRec.Code, warmRec.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("anthropic-version", "2023-06-01")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}
	})
}

func BenchmarkServerRoutingLookup(b *testing.B) {
	proxy, _, _ := buildBenchProxy(b, 40)
	ctx := context.Background()

	// Warm up one lookup before timing.
	eps, err := proxy.sortedEndpointsWithContext(ctx, "", "", "claude-sonnet-5-5", nil)
	if err != nil || len(eps) != 30 {
		b.Fatalf("expected 30 endpoints, got %d (err=%v)", len(eps), err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			found, err := proxy.sortedEndpointsWithContext(ctx, "", "", "claude-sonnet-5-5", nil)
			if err != nil || len(found) != 30 {
				b.Fatalf("unexpected endpoints: len=%d err=%v", len(found), err)
			}
		}
	})
}
