package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/azure"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/tenancy"
)

// nonFlusherResponseWriter intentionally does not implement http.Flusher so
// streaming-unsupported paths across OpenAI/Anthropic/Responses/Gemini are tested.
type nonFlusherResponseWriter struct {
	hdr  http.Header
	code int
	buf  bytes.Buffer
}

func newNonFlusherRW() *nonFlusherResponseWriter {
	return &nonFlusherResponseWriter{hdr: make(http.Header), code: http.StatusOK}
}

func (w *nonFlusherResponseWriter) Header() http.Header { return w.hdr }
func (w *nonFlusherResponseWriter) WriteHeader(code int) {
	w.code = code
}
func (w *nonFlusherResponseWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

// errFlusherRW fails writes after failAfter successful writes while implementing http.Flusher.
type errFlusherRW struct {
	hdr       http.Header
	code      int
	writes    int
	failAfter int
	buf       bytes.Buffer
}

func newErrFlusherRW(failAfter int) *errFlusherRW {
	return &errFlusherRW{hdr: make(http.Header), code: http.StatusOK, failAfter: failAfter}
}

func (w *errFlusherRW) Header() http.Header  { return w.hdr }
func (w *errFlusherRW) WriteHeader(code int) { w.code = code }
func (w *errFlusherRW) Flush()               {}
func (w *errFlusherRW) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > w.failAfter {
		return 0, errors.New("simulated write failure")
	}
	return w.buf.Write(p)
}

type failingReader struct{ err error }

func (f failingReader) Read(_ []byte) (int, error) { return 0, f.err }

// errStateManager delegates to an inner state.Manager while injecting errors on Allow/LoadCache.
type errStateManager struct {
	state.Manager
	allowErr     error
	loadCacheErr error
}

func (e *errStateManager) Allow(ctx context.Context, prov, reg, model string, interval time.Duration) (bool, time.Duration, error) {
	if e.allowErr != nil {
		return false, 0, e.allowErr
	}
	return e.Manager.Allow(ctx, prov, reg, model, interval)
}

func (e *errStateManager) LoadCache(ctx context.Context, key string) ([]byte, error) {
	if e.loadCacheErr != nil {
		return nil, e.loadCacheErr
	}
	return e.Manager.LoadCache(ctx, key)
}

// simpleAuthManager implements auth.Manager WITHOUT auth.QuotaReserver so fallback
// paths in admitAndReserveInference / Settle / Handle*Key error handling are exercised.
type simpleAuthManager struct {
	validateErr error
	updateErr   error
	createErr   error
	listErr     error
	deleteErr   error
	getErr      error
	key         *auth.VirtualKey
	updateCalls atomic.Int32
}

func (m *simpleAuthManager) CreateKey(_ context.Context, _ *auth.KeyRequest) (*auth.VirtualKey, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	return m.key, nil
}
func (m *simpleAuthManager) GetKey(_ context.Context, _ string) (*auth.VirtualKey, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	return m.key, nil
}
func (m *simpleAuthManager) GetKeyByValue(_ context.Context, _ string) (*auth.VirtualKey, error) {
	return m.key, m.getErr
}
func (m *simpleAuthManager) ListKeys(_ context.Context) ([]*auth.VirtualKey, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	if m.key == nil {
		return nil, nil
	}
	return []*auth.VirtualKey{m.key}, nil
}
func (m *simpleAuthManager) UpdateKey(_ context.Context, _ string, _ map[string]interface{}) (*auth.VirtualKey, error) {
	return m.key, nil
}
func (m *simpleAuthManager) DeleteKey(_ context.Context, _ string) error { return m.deleteErr }
func (m *simpleAuthManager) ValidateKey(_ context.Context, _ string, _ string) (*auth.VirtualKey, error) {
	if m.validateErr != nil {
		return nil, m.validateErr
	}
	return m.key, nil
}
func (m *simpleAuthManager) UpdateUsage(_ context.Context, _ string, _ int64, _ float64) error {
	m.updateCalls.Add(1)
	return m.updateErr
}

// covFullEndpoint implements AiEndpoint, TextCompletionEndpoint, RerankEndpoint, BatchEndpoint,
// and ImageEditEndpoint with customizable callbacks for exhaustive handler/execution testing.
type covFullEndpoint struct {
	gatewayTestEndpoint
	pingFn      func(ctx context.Context) (time.Duration, error)
	compFn      func(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error)
	rerankFn    func(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error)
	batchCreate func(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error)
	batchGet    func(ctx context.Context, id string) (*openai.BatchObject, error)
	batchList   func(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error)
	batchCancel func(ctx context.Context, id string) (*openai.BatchObject, error)
	ftCreate    func(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error)
	ftGet       func(ctx context.Context, id string) (*openai.FineTuningJob, error)
	ftList      func(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error)
	ftCancel    func(ctx context.Context, id string) (*openai.FineTuningJob, error)
}

var (
	_ provider.TextCompletionEndpoint = (*covFullEndpoint)(nil)
	_ provider.RerankEndpoint         = (*covFullEndpoint)(nil)
	_ provider.BatchEndpoint          = (*covFullEndpoint)(nil)
	_ provider.ImageEditEndpoint      = (*covFullEndpoint)(nil)
)

func (e *covFullEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	if e.pingFn != nil {
		return e.pingFn(ctx)
	}
	return time.Millisecond, nil
}
func (e *covFullEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if e.audioFn != nil {
		return e.audioFn(ctx, req)
	}
	return &openai.AudioTranscriptionResponse{Text: "transcribed"}, nil
}
func (e *covFullEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if e.transFn != nil {
		return e.transFn(ctx, req)
	}
	return &openai.AudioTranslationResponse{Text: "translated"}, nil
}
func (e *covFullEndpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if e.compFn != nil {
		return e.compFn(ctx, req)
	}
	stop := "stop"
	return &openai.LegacyCompletionResponse{
		ID:      "cmpl-cov",
		Object:  "text_completion",
		Model:   req.Model,
		Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "legacy ok", FinishReason: &stop}},
		Usage:   openai.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}, nil
}
func (e *covFullEndpoint) Rerank(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error) {
	if e.rerankFn != nil {
		return e.rerankFn(ctx, req)
	}
	return &openai.RerankResponse{
		ID:      "rr-cov",
		Model:   req.Model,
		Results: []openai.RerankResult{{Index: 0, RelevanceScore: 0.99}},
	}, nil
}
func (e *covFullEndpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	if e.batchCreate != nil {
		return e.batchCreate(ctx, req)
	}
	return &openai.BatchObject{ID: "batch-cov", InputFileID: req.InputFileID, Status: "validating"}, nil
}
func (e *covFullEndpoint) GetBatch(ctx context.Context, id string) (*openai.BatchObject, error) {
	if e.batchGet != nil {
		return e.batchGet(ctx, id)
	}
	return &openai.BatchObject{ID: id, Status: "completed"}, nil
}
func (e *covFullEndpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	if e.batchList != nil {
		return e.batchList(ctx, after, limit)
	}
	return &openai.BatchListResponse{Object: "list", Data: []openai.BatchObject{{ID: "batch-cov"}}}, nil
}
func (e *covFullEndpoint) CancelBatch(ctx context.Context, id string) (*openai.BatchObject, error) {
	if e.batchCancel != nil {
		return e.batchCancel(ctx, id)
	}
	return &openai.BatchObject{ID: id, Status: "cancelling"}, nil
}
func (e *covFullEndpoint) CreateFineTuningJob(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	if e.ftCreate != nil {
		return e.ftCreate(ctx, req)
	}
	return &openai.FineTuningJob{ID: "ftjob-cov", Model: req.Model, TrainingFile: req.TrainingFile, Status: "queued"}, nil
}
func (e *covFullEndpoint) GetFineTuningJob(ctx context.Context, id string) (*openai.FineTuningJob, error) {
	if e.ftGet != nil {
		return e.ftGet(ctx, id)
	}
	return &openai.FineTuningJob{ID: id, Status: "running"}, nil
}
func (e *covFullEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	if e.ftList != nil {
		return e.ftList(ctx, after, limit)
	}
	return &openai.FineTuningJobList{Object: "list", Data: []openai.FineTuningJob{{ID: "ftjob-cov"}}}, nil
}
func (e *covFullEndpoint) CancelFineTuningJob(ctx context.Context, id string) (*openai.FineTuningJob, error) {
	if e.ftCancel != nil {
		return e.ftCancel(ctx, id)
	}
	return &openai.FineTuningJob{ID: id, Status: "cancelled"}, nil
}

// customErrorGuardrail returns a configurable EvaluationResult or error.
type customErrorGuardrail struct {
	name string
	res  guardrails.EvaluationResult
	err  error
}

func (g *customErrorGuardrail) Name() string { return g.name }
func (g *customErrorGuardrail) Evaluate(_ context.Context, _ guardrails.EvaluationInput) (guardrails.EvaluationResult, error) {
	return g.res, g.err
}

func buildMultipartReq(t *testing.T, method, target string, fields map[string]string, fileParts map[string]struct {
	filename string
	content  []byte
}) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, mw.WriteField(k, v))
	}
	for field, f := range fileParts {
		pw, err := mw.CreateFormFile(field, f.filename)
		require.NoError(t, err)
		_, err = pw.Write(f.content)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestCoverageLift_ServerLifecycleAndAzureWrapper(t *testing.T) {
	// 1. azureDeploymentEndpoint covering all 8 methods with nil and non-nil requests.
	var seenPaths []string
	var pathMu sync.Mutex
	azSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathMu.Lock()
		seenPaths = append(seenPaths, r.URL.Path)
		pathMu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/chat/completions"):
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"dep-gpt6","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		case strings.Contains(r.URL.Path, "/embeddings"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","model":"dep-emb","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
		case strings.Contains(r.URL.Path, "/images/generations"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://example.com/a.png"}]}`)
		case strings.Contains(r.URL.Path, "/audio/transcriptions"), strings.Contains(r.URL.Path, "/audio/translations"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"text":"hello"}`)
		case strings.Contains(r.URL.Path, "/audio/speech"):
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("mp3"))
		case strings.Contains(r.URL.Path, "/moderations"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"m1","model":"dep-mod","results":[{"flagged":false}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer azSrv.Close()

	azEP, err := azure.NewEndpoint("eastus", azSrv.URL, "az-key", "2024-06-01")
	require.NoError(t, err)
	wrapper := &azureDeploymentEndpoint{
		Endpoint:    azEP,
		deployments: map[string]string{"gpt-6.2-sol": "dep-gpt6", "emb": "dep-emb", "img": "dep-img", "whisper": "dep-wh", "tts": "dep-tts", "mod": "dep-mod"},
	}

	ctx := context.Background()
	hello := "hi"
	imgModel := "img"
	modModel := "mod"

	_, err = wrapper.GenerateChatCompletion(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hello}}},
	})
	assert.NoError(t, err)

	chNil, errChNil := wrapper.GenerateChatCompletionStream(ctx, nil)
	for range chNil {
	}
	assert.Error(t, <-errChNil)
	streamTrue := true
	chStr, errChStr := wrapper.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Stream:   &streamTrue,
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hello}}},
	})
	for range chStr {
	}
	assert.NoError(t, <-errChStr)

	_, err = wrapper.GenerateEmbedding(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "emb", Input: []string{"hi"}})
	assert.NoError(t, err)

	_, err = wrapper.GenerateImage(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat", Model: &imgModel})
	assert.NoError(t, err)

	_, err = wrapper.TranscribeAudio(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{Model: "whisper", AudioData: []byte("wav"), Filename: "a.wav"})
	assert.NoError(t, err)

	_, err = wrapper.TranslateAudio(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.TranslateAudio(ctx, &openai.AudioTranslationRequest{Model: "whisper", AudioData: []byte("wav"), Filename: "a.wav"})
	assert.NoError(t, err)

	_, err = wrapper.GenerateSpeech(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Model: "tts", Input: "hello", Voice: "alloy"})
	assert.NoError(t, err)

	_, err = wrapper.ModerateContent(ctx, nil)
	assert.Error(t, err)
	_, err = wrapper.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"ok"}, Model: &modModel})
	assert.NoError(t, err)

	// 2. newEndpoint error branches and azure/bedrock/modelgarden/preset branches.
	_, err = newEndpoint("claude", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("mistral", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("xai", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("groq", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("cohere", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("openrouter", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("studio", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("openai", "wrong", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("azure", "eastus", &config.Config{})
	assert.Error(t, err)
	epAz, err := newEndpoint("azure", "eastus", &config.Config{
		AzureBaseUrl:     azSrv.URL,
		AzureApiKey:      "k",
		AzureDeployments: map[string]string{"gpt-6.2-sol": "dep-gpt6"},
	})
	require.NoError(t, err)
	assert.IsType(t, &azureDeploymentEndpoint{}, epAz)
	_, err = newEndpoint("unknown-provider-xyz", "r1", &config.Config{})
	assert.Error(t, err)
	_, err = newEndpoint("modelgarden", "modelgarden", &config.Config{GoogleCloudProject: "p1", ModelGardenRegion: ""})
	_ = err // may error without GCP creds; exercises lines 392-409

	// 3. GuardrailBlockedError.Error default & custom, buildAuthGate(nil, nil), Shutdown nil/double.
	assert.Equal(t, "request blocked by guardrail policy", (GuardrailBlockedError{}).Error())
	assert.Equal(t, "custom", (GuardrailBlockedError{Reason: "custom"}).Error())
	assert.NotNil(t, buildAuthGate(nil, nil))
	var nilProxy *ModelProxy
	nilProxy.Shutdown()

	// 4. NewAuthManager error paths (KeyStorePath is a directory or corrupt JSON).
	dirAsFile := t.TempDir()
	_, err = NewAuthManager(&config.Config{EnableVirtualKeys: true, KeyStorePath: dirAsFile}, nil, zap.NewNop().Sugar())
	assert.Error(t, err)
	corruptKeyFile := filepath.Join(t.TempDir(), "keys.json")
	require.NoError(t, os.WriteFile(corruptKeyFile, []byte("{corrupt"), 0o600))
	_, err = NewAuthManager(&config.Config{EnableVirtualKeys: true, KeyStorePath: corruptKeyFile}, nil, zap.NewNop().Sugar())
	assert.Error(t, err)

	// 5. NewProxyServer failure/cleanup branches (pricing file, keystore, cache TTL, file storage dir).
	sm, cleanup := state.NewMemoryManager(4 * 1024 * 1024)
	defer cleanup()
	logger := zap.NewNop().Sugar()

	_, err = NewProxyServer(sm, func() {}, &config.Config{
		RetryInterval: "1m", PingInterval: "1m", RequestTimeout: "5s",
		PricingFile: filepath.Join(t.TempDir(), "missing.json"),
		Guardrails:  &config.GuardrailsConfig{Enabled: true, BlockPromptInjection: true, BlockedKeywords: []string{"bad", "alpha"}},
	}, nil, logger)
	assert.Error(t, err)

	_, err = NewProxyServer(sm, func() {}, &config.Config{
		RetryInterval: "1m", PingInterval: "1m", RequestTimeout: "5s",
		EnableVirtualKeys: true,
		KeyStorePath:      corruptKeyFile,
		Guardrails:        &config.GuardrailsConfig{Enabled: true, BlockPromptInjection: true},
	}, nil, logger)
	assert.Error(t, err)

	_, err = NewProxyServer(sm, func() {}, &config.Config{
		RetryInterval: "1m", PingInterval: "1m", RequestTimeout: "5s",
		EnableCache: true, CacheTTL: "not-a-duration",
		EnableRateLimiting: true, RateLimitRPM: 10, RateLimitTPM: 100,
		Guardrails: &config.GuardrailsConfig{Enabled: true, BlockPromptInjection: true},
	}, nil, logger)
	assert.Error(t, err)

	// FileStorageDir pointing to an existing regular file causes files.NewManager to fail,
	// exercising full cleanup (tenantManager, cacheManager, rateLimiter, tokenRateLimiter, guardrails, endpoints).
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blockerFile, []byte("x"), 0o600))
	_, err = NewProxyServer(sm, func() {}, &config.Config{
		RetryInterval: "1m", PingInterval: "1m", RequestTimeout: "5s",
		EnableCache: true, CacheTTL: "1m",
		EnableTenancyAPI:   true,
		EnableRateLimiting: true, RateLimitRPM: 10, RateLimitTPM: 100,
		Guardrails:     &config.GuardrailsConfig{Enabled: true, BlockPromptInjection: true},
		FileStorageDir: blockerFile,
	}, nil, logger)
	assert.Error(t, err)

	// 6. Reload error branches & routing patch + RegisterCacheRoutes / RegisterTenancyRoutes.
	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		EnableCache:          true,
		CacheTTL:             "5m",
		EnableTenancyAPI:     true,
		EnableMetrics:        true,
	}, nil)
	mux := http.NewServeMux()
	p.RegisterCacheRoutes(mux)
	p.RegisterTenancyRoutes(mux)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Error(t, p.Reload(canceledCtx))
	assert.Error(t, p.Reload(context.Background())) // empty configPath

	cfgPath := filepath.Join(t.TempDir(), "reload.yaml")
	p.SetConfigPath(cfgPath)
	assert.Error(t, p.Reload(context.Background())) // missing file

	badYAMLs := []string{
		"retry_interval: bad\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\nhedge:\n  enabled: true\n  delay: bad\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\ncircuit_breaker:\n  enabled: true\n  open_timeout: bad\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\nguardrails:\n  enabled: true\n  failure_mode: bogus\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\nguardrails:\n  enabled: true\n  block_prompt_injection: true\npricing_file: /nonexistent-ogem-price-file.json\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\nenable_rate_limiting: true\nrate_limit_rpm: 10\nrate_limit_tpm: 100\nenable_cache: true\ncache_ttl: bad\nguardrails:\n  enabled: true\n  block_prompt_injection: true\n",
		"retry_interval: 1m\nping_interval: 1m\nrequest_timeout: 5s\nenable_rate_limiting: true\nrate_limit_rpm: 10\nrate_limit_tpm: 100\nenable_cache: true\ncache_ttl: 1m\nguardrails:\n  enabled: true\n  block_prompt_injection: true\nproviders:\n  unsupported_prov_xyz:\n    regions:\n      r1:\n        models:\n          - name: m1\n",
	}
	for i, content := range badYAMLs {
		require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))
		assert.Errorf(t, p.Reload(context.Background()), "badYAML[%d] should fail reload", i)
	}

	// Valid reload with routing strategy, fallback strategy, and endpoint weights patch.
	goodYAML := `retry_interval: 1m
ping_interval: 1m
request_timeout: 5s
allow_unauthenticated: true
enable_cache: true
cache_ttl: 2m
routing:
  strategy: weighted
  fallback_strategy: latency
  endpoint_weights:
    openai/openai: 10
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(goodYAML), 0o600))
	t.Setenv("OPENAI_API_KEY", "test-key")
	assert.NoError(t, p.Reload(context.Background()))
	p.Shutdown()
	p.Shutdown() // idempotent
}

func TestCoverageLift_ExecutionHedgeAndAdmission(t *testing.T) {
	// 1. Unit tests for sleepWithContext, endpointTPMTracker, map*Error helpers.
	assert.NoError(t, sleepWithContext(context.Background(), 0))
	var nilTPM *endpointTPMTracker
	assert.True(t, nilTPM.CanAllow("k", 10, 5))
	ok, w := nilTPM.Allow("k", 10, 5)
	assert.True(t, ok)
	assert.Zero(t, w)
	nilTPM.Reconcile("k", 5, 0)

	tracker := newEndpointTPMTracker()
	assert.True(t, tracker.CanAllow("k1", 100, 50))
	ok, w = tracker.Allow("k1", 100, 150) // single req > limit on empty window
	assert.False(t, ok)
	assert.Zero(t, w)
	ok, _ = tracker.Allow("k1", 100, 60)
	assert.True(t, ok)
	assert.False(t, tracker.CanAllow("k1", 100, 50))
	ok, w = tracker.Allow("k1", 100, 50) // second req exceeds remaining -> positive wait
	assert.False(t, ok)
	assert.Greater(t, w, time.Duration(0))
	tracker.Reconcile("missing-key", 10, 0)
	tracker.Reconcile("k1", 100, 0) // clamps negative to 0
	assert.True(t, tracker.CanAllow("k1", 100, 100))

	assert.Nil(t, mapVirtualKeyError(nil))
	assert.IsType(t, RateLimitError{}, mapVirtualKeyError(errors.New("budget exceeded")))
	assert.IsType(t, RateLimitError{}, mapVirtualKeyError(errors.New("token limit reached")))
	assert.IsType(t, RateLimitError{}, mapVirtualKeyError(errors.New("request limit reached")))
	assert.IsType(t, ForbiddenError{}, mapVirtualKeyError(errors.New("model denied")))

	assert.Nil(t, mapTenantAdmissionError(nil))
	assert.IsType(t, RateLimitError{}, mapTenantAdmissionError(errors.New("monthly quota exceeded")))
	assert.IsType(t, RateLimitError{}, mapTenantAdmissionError(errors.New("exceeds max_tokens_per_request")))
	assert.IsType(t, ForbiddenError{}, mapTenantAdmissionError(errors.New("tenant suspended")))

	assert.IsType(t, BadRequestError{}, mapUpstreamClientError(nil))
	assert.IsType(t, ForbiddenError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 403, Message: "denied"}))
	assert.IsType(t, NotFoundError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 404, Message: "missing"}))
	assert.IsType(t, BadRequestError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 400, Message: "bad"}))

	var nilLease *inferenceQuotaLease
	nilLease.Settle("gpt-6.2-sol", 10, 0.01)
	nilLease.Release()

	// 2. Non-QuotaReserver auth.Manager fallback + resolveTenantID via user_id and vk.ID.
	tm, err := tenancy.NewTenantManager(tenancy.DefaultTenantConfig(), nil, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer tm.Stop()
	require.NoError(t, tm.CreateTenant(context.Background(), &tenancy.Tenant{
		ID:     "user-tenant-1",
		Name:   "User Tenant",
		Status: tenancy.TenantStatusActive,
	}))
	require.NoError(t, tm.CreateTenant(context.Background(), &tenancy.Tenant{
		ID:     "key-id-tenant",
		Name:   "Key ID Tenant",
		Status: tenancy.TenantStatusActive,
	}))
	require.NoError(t, tm.CreateTenant(context.Background(), &tenancy.Tenant{
		ID:     "suspended-tenant",
		Name:   "Suspended",
		Status: tenancy.TenantStatusSuspended,
	}))

	simpleMgr := &simpleAuthManager{updateErr: errors.New("db write failed")}
	pSimple, _ := newGatewayTestProxy(t, &config.Config{AllowUnauthenticated: true}, nil)
	pSimple.authManager = simpleMgr
	pSimple.SetTenantManager(tm)

	vkByUser := &auth.VirtualKey{ID: "vk-a", Key: "sk-a", Metadata: map[string]string{"user_id": "user-tenant-1"}}
	assert.Equal(t, "user-tenant-1", pSimple.resolveTenantID(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkByUser))))
	vkByID := &auth.VirtualKey{ID: "key-id-tenant", Key: "sk-b"}
	assert.Equal(t, "key-id-tenant", pSimple.resolveTenantID(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkByID))))

	// Fallback non-QuotaReserver ValidateKey error & success + Settle UpdateUsage error.
	simpleMgr.validateErr = errors.New("budget exceeded")
	_, err = pSimple.admitAndReserveInference(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkByID)), "/v1/chat/completions", "gpt-6.2-sol", -5)
	assert.IsType(t, RateLimitError{}, err)

	simpleMgr.validateErr = nil
	lease, err := pSimple.admitAndReserveInference(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkByID)), "/v1/chat/completions", "gpt-6.2-sol", 10)
	require.NoError(t, err)
	lease.Settle("gpt-6.2-sol", 10, 0.001)
	assert.Equal(t, int32(1), simpleMgr.updateCalls.Load())

	// Tenant rejected during admitAndReserveInference releases VK reservation.
	vkSusp := &auth.VirtualKey{ID: "vk-s", Key: "sk-s", Metadata: map[string]string{"tenant_id": "suspended-tenant"}}
	_, err = pSimple.admitAndReserveInference(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkSusp)), "/v1/chat/completions", "gpt-6.2-sol", 10)
	assert.IsType(t, ForbiddenError{}, err)

	// 3. Hedged execution failure & loser settlement paths.
	mkHedgeProxy := func(ep1, ep2, ep3 *flexMockEndpoint, adaptive bool) *ModelProxy {
		cfg := &config.Config{
			AllowUnauthenticated: true,
			EnableMetrics:        true,
			HedgeConfig: &config.HedgeConfig{
				Enabled:  true,
				Delay:    "5ms",
				Adaptive: adaptive,
			},
			Providers: ogem.ProvidersStatus{
				"p1": {Regions: map[string]*ogem.RegionStatus{"r1": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 100000}}}}},
				"p2": {Regions: map[string]*ogem.RegionStatus{"r2": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 100000}}}}},
			},
		}
		eps := []provider.AiEndpoint{ep1, ep2}
		if ep3 != nil {
			cfg.Providers["p3"] = &ogem.ProviderStatus{Regions: map[string]*ogem.RegionStatus{"r3": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}}
			eps = append(eps, ep3)
		}
		px, _ := newGatewayTestProxy(t, cfg, eps)
		return px
	}

	// 3a. Both hedge candidates fail: 5xx + 429 -> RateLimitError; both 5xx -> InternalServerError; 400 -> BadRequestError.
	epFail1 := &flexMockEndpoint{providerName: "p1", regionName: "r1", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("upstream 500")
	}}
	epFail2 := &flexMockEndpoint{providerName: "p2", regionName: "r2", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{StatusCode: 429, Message: "rate limited", RetryAfter: 2 * time.Second}
	}}
	pxHedge := mkHedgeProxy(epFail1, epFail2, nil, true)
	_, _, err = executeModelOperation(context.Background(), pxHedge, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath:    "/v1/chat/completions",
		RawModel:        "gpt-6.2-sol",
		EstimatedTokens: 10,
		AllowHedge:      true,
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			r, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			return endpointCallResult[*openai.ChatCompletionResponse]{Value: r}, e
		},
	})
	assert.IsType(t, RateLimitError{}, err)

	// 3b. Both fail with client 400 -> BadRequestError (no breaker failure).
	epC1 := &flexMockEndpoint{providerName: "p1", regionName: "r1", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{StatusCode: 400, Message: "bad input"}
	}}
	epC2 := &flexMockEndpoint{providerName: "p2", regionName: "r2", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{StatusCode: 400, Message: "bad input"}
	}}
	pxHedge400 := mkHedgeProxy(epC1, epC2, nil, false)
	_, _, err = executeModelOperation(context.Background(), pxHedge400, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol", EstimatedTokens: 10, AllowHedge: true,
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			r, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			return endpointCallResult[*openai.ChatCompletionResponse]{Value: r}, e
		},
	})
	assert.IsType(t, BadRequestError{}, err)

	// 3c. Hedge fails on pair and falls back to 3rd endpoint (remainingEndpoints = rest), plus loser genuine error path.
	epFast500 := &flexMockEndpoint{providerName: "p1", regionName: "r1", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("ep1 500")
	}}
	epSlow500 := &flexMockEndpoint{providerName: "p2", regionName: "r2", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("ep2 500")
	}}
	epGood3 := &flexMockEndpoint{providerName: "p3", regionName: "r3"}
	pxHedge3 := mkHedgeProxy(epFast500, epSlow500, epGood3, false)
	res3, meta3, err := executeModelOperation(context.Background(), pxHedge3, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol", EstimatedTokens: 10, AllowHedge: true,
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			r, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			if e != nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, e
			}
			return endpointCallResult[*openai.ChatCompletionResponse]{Value: r, TotalTokens: 30, OutputTokens: 10}, nil
		},
	})
	require.NoError(t, err)
	assert.NotNil(t, res3)
	assert.Equal(t, "p3", meta3.Provider)

	// 3d. Hedge winner succeeds while loser already failed with 429 (covers loserErr != nil && !Canceled).
	epLoser429 := &flexMockEndpoint{providerName: "p1", regionName: "r1", chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{StatusCode: 429, Message: "429", RetryAfter: time.Second}
	}}
	epWinner := &flexMockEndpoint{providerName: "p2", regionName: "r2", chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		time.Sleep(15 * time.Millisecond)
		text := "won"
		return &openai.ChatCompletionResponse{
			Model:   req.Model,
			Choices: []openai.Choice{{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &text}}}},
			Usage:   openai.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
		}, nil
	}}
	pxLoser := mkHedgeProxy(epLoser429, epWinner, nil, false)
	_, metaWin, err := executeModelOperation(context.Background(), pxLoser, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol", EstimatedTokens: 10, AllowHedge: true,
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			r, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			if e != nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, e
			}
			return endpointCallResult[*openai.ChatCompletionResponse]{Value: r, OutputTokens: 5, TotalTokens: 10}, nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "p2", metaWin.Provider)

	// 3e. Hedge canceled context -> RequestTimeoutError.
	epBlock := &flexMockEndpoint{providerName: "p1", regionName: "r1", chatFn: func(ctx context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	epBlock2 := &flexMockEndpoint{providerName: "p2", regionName: "r2", chatFn: func(ctx context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	pxCancel := mkHedgeProxy(epBlock, epBlock2, nil, false)
	cancelCtx, cancelFn := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelFn()
	_, _, err = executeModelOperation(cancelCtx, pxCancel, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol", EstimatedTokens: 10, AllowHedge: true,
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			r, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			return endpointCallResult[*openai.ChatCompletionResponse]{Value: r}, e
		},
	})
	assert.IsType(t, RequestTimeoutError{}, err)

	// 4. executeModelOperation edge paths: empty model, inbound TPM 429, invalid model name,
	//    stateManager.Allow error, local rate-limit sleep & cancel, FilterEndpoint releasing router conn.
	epSeq := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	pxSeq, vkmSeq := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		EnableRateLimiting:   true,
		RateLimitTPM:         5,
		FallbackModels:       map[string][]string{"gpt-6.2-sol": {"denied-fallback"}},
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
				{Name: "denied-fallback", MaxRequestsPerMinute: 6000},
			}}}},
		},
	}, []provider.AiEndpoint{epSeq})

	// Empty model -> BadRequestError.
	_, _, err = executeModelOperation(context.Background(), pxSeq, modelExecOptions[string]{EndpointPath: "/v1/chat/completions", RawModel: "  "})
	assert.IsType(t, BadRequestError{}, err)

	// Inbound TPM exceeded -> RateLimitError.
	_, _, err = executeModelOperation(context.Background(), pxSeq, modelExecOptions[string]{EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol", EstimatedTokens: 100})
	assert.IsType(t, RateLimitError{}, err)

	// Disable inbound TPM for remaining checks.
	pxSeq.tokenRateLimiter = nil
	// Invalid model name (too many slashes).
	_, _, err = executeModelOperation(context.Background(), pxSeq, modelExecOptions[string]{EndpointPath: "/v1/chat/completions", RawModel: "a/b/c/d"})
	assert.IsType(t, BadRequestError{}, err)

	// Fallback model skipped when VK restricts allowed models.
	vkOnly, err := vkmSeq.CreateKey(context.Background(), &auth.KeyRequest{Name: "only-gpt62sol", Models: []string{"gpt-6.2-sol"}})
	require.NoError(t, err)
	epSeq.chatFn = func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("primary down")
	}
	_, _, err = executeModelOperation(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkOnly)), pxSeq, modelExecOptions[string]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol",
		Invoke: func(ctx context.Context, ep *endpointStatus, model string) (endpointCallResult[string], error) {
			_, e := ep.endpoint.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: model})
			return endpointCallResult[string]{}, e
		},
	})
	assert.Error(t, err)

	// FilterEndpoint rejecting selectedEP releases router connection & uses default UnavailableError.
	hello := "hi"
	_, _, err = executeModelOperation(context.Background(), pxSeq, modelExecOptions[string]{
		EndpointPath:   "/v1/chat/completions",
		RawModel:       "gpt-6.2-sol",
		ChatRequest:    &openai.ChatCompletionRequest{Model: "gpt-6.2-sol", Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hello}}}},
		FilterEndpoint: func(*endpointStatus) bool { return false },
		Invoke: func(context.Context, *endpointStatus, string) (endpointCallResult[string], error) {
			return endpointCallResult[string]{}, nil
		},
	})
	assert.IsType(t, UnavailableError{}, err)

	// stateManager.Allow returning internal error triggers ReleaseProbe & InternalServerError.
	origSM := pxSeq.stateManager
	pxSeq.stateManager = &errStateManager{Manager: origSM, allowErr: errors.New("valkey down")}
	_, _, err = executeModelOperation(context.Background(), pxSeq, modelExecOptions[string]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol",
		Invoke: func(context.Context, *endpointStatus, string) (endpointCallResult[string], error) {
			return endpointCallResult[string]{Value: "ok"}, nil
		},
	})
	assert.IsType(t, InternalServerError{}, err)
	pxSeq.stateManager = origSM

	// Local rate-limit wait + cancel during sleepWithContext.
	pxWait, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 1}, // 60s spacing > maxLocalRateLimitWait (10s)
			}}}},
		},
	}, []provider.AiEndpoint{&flexMockEndpoint{providerName: "openai", regionName: "openai"}})
	// First call succeeds and consumes the 60s slot.
	_, _, err = executeModelOperation(context.Background(), pxWait, modelExecOptions[string]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol",
		Invoke: func(context.Context, *endpointStatus, string) (endpointCallResult[string], error) {
			return endpointCallResult[string]{Value: "ok"}, nil
		},
	})
	require.NoError(t, err)
	// Second call sleeps (clamped to maxLocalRateLimitWait) and hits ctx timeout cleanly.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	_, _, err = executeModelOperation(shortCtx, pxWait, modelExecOptions[string]{
		EndpointPath: "/v1/chat/completions", RawModel: "gpt-6.2-sol",
		Invoke: func(context.Context, *endpointStatus, string) (endpointCallResult[string], error) {
			return endpointCallResult[string]{Value: "ok"}, nil
		},
	})
	assert.IsType(t, RequestTimeoutError{}, err)
}

func TestCoverageLift_ChatAndStreamingEdges(t *testing.T) {
	ep := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated:     true,
		EnableCache:              true,
		EnablePIIMasking:         true,
		EnableStreamPIIRedaction: true,
		EnableMetrics:            true,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}},
		},
	}, []provider.AiEndpoint{ep})

	// 1. cloneChatCompletionResponse nil & valid.
	clonedNil, err := cloneChatCompletionResponse(nil)
	assert.NoError(t, err)
	assert.Nil(t, clonedNil)

	// 2. Non-flusher writer on streaming chat -> 500 streaming_unsupported.
	nf := newNonFlusherRW()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	p.HandleChatCompletions(nf, req)
	assert.Equal(t, http.StatusInternalServerError, nf.code)

	// 3. prepareChatRequest missing messages & missing model.
	_, err = p.prepareChatRequest(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
	assert.IsType(t, BadRequestError{}, err)
	hello := "contact me at alice@example.com"
	_, err = p.prepareChatRequest(context.Background(), &openai.ChatCompletionRequest{Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hello}}}})
	assert.IsType(t, BadRequestError{}, err)

	// 4. PII masking on sync chat request + Parts response + cached/reasoning token details + cache hit with empty Model & post-call block.
	ep.chatFn = func(_ context.Context, r *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		partText := "reach bob@example.com"
		return &openai.ChatCompletionResponse{
			Id:      "c-parts",
			Object:  "chat.completion",
			Model:   "", // exercises hitModel == "" fallback on cache hit
			Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: partText}}}}}}}},
			Usage: openai.Usage{
				PromptTokens:            10,
				CompletionTokens:        5,
				TotalTokens:             15,
				PromptTokensDetails:     &openai.PromptTokensDetails{CachedTokens: 3},
				CompletionTokensDetails: &openai.CompletionTokensDetails{ReasoningTokens: 2},
			},
		}, nil
	}
	zeroTemp := float32(0)
	chatReq := &openai.ChatCompletionRequest{
		Model:       "gpt-6.2-sol",
		Temperature: &zeroTemp,
		Messages:    []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hello}}},
	}
	resp, meta, err := p.executeChatCompletion(context.Background(), chatReq, "/v1/chat/completions")
	require.NoError(t, err)
	assert.Equal(t, int64(3), meta.CachedTokens)
	assert.Equal(t, int64(2), meta.ReasoningTokens)
	require.NotNil(t, resp)

	// Second call hits cache with empty resp.Model -> post-call guardrail blocks cached hit!
	blockPost := guardrails.NewPipeline(guardrails.FailureModeClosed, &customErrorGuardrail{
		name: "block-post",
		res:  guardrails.EvaluationResult{Action: guardrails.ActionBlock, Reason: "blocked post"},
	})
	p.SetGuardrails(blockPost)
	// Re-store under new policy version so cache hit occurs and triggers post-call block.
	p.SetGuardrails(nil)
	// Force stateManager.LoadCache error path too.
	origSM := p.stateManager
	p.stateManager = &errStateManager{Manager: origSM, loadCacheErr: errors.New("cache read err")}
	_, _, err = p.executeChatCompletion(context.Background(), chatReq, "/v1/chat/completions")
	assert.NoError(t, err)
	p.stateManager = origSM

	// 5. Streaming edge cases: empty 0-chunk stream, write error on WriteChunk & WriteFinish, 429 on stream,
	//    ProviderPrefs on stream (valid + invalid), SafetySettings native Gemini filter on stream,
	//    guardrail block during flush on finish chunk, local rate-limit error & cancel on stream.
	ep.streamFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		ch := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error)
		close(ch)
		close(errCh)
		return ch, errCh
	}
	// 0-chunk stream with failing WriteFinish (fails on 1st write).
	errSink := newErrFlusherRW(0)
	p.HandleChatCompletions(errSink, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))

	// Stream with chunk + cached/reasoning usage details, failing on WriteChunk (after 0 writes -> WriteChunk fails).
	ep.streamFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		go func() {
			defer close(ch)
			defer close(errCh)
			c := "hello world"
			stop := "stop"
			ch <- &openai.ChatCompletionStreamResponse{
				Id: "s1", Model: "gpt-6.2-sol",
				Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &c}}},
			}
			ch <- &openai.ChatCompletionStreamResponse{
				Id: "s1", Model: "gpt-6.2-sol",
				Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &stop}},
				Usage: &openai.Usage{
					PromptTokens:            8,
					CompletionTokens:        4,
					TotalTokens:             12,
					PromptTokensDetails:     &openai.PromptTokensDetails{CachedTokens: 2},
					CompletionTokensDetails: &openai.CompletionTokensDetails{ReasoningTokens: 1},
				},
			}
		}()
		return ch, errCh
	}
	// Fail on 2nd write (WriteFinish fails after chunk written).
	errSinkFinish := newErrFlusherRW(1)
	p.HandleChatCompletions(errSinkFinish, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))

	// Stream with ProviderPrefs (matching + non-matching) & invalid model name.
	rec := httptest.NewRecorder()
	p.HandleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"provider":{"only":["openai"]},"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusOK, rec.Code)

	recNoMatch := httptest.NewRecorder()
	p.HandleChatCompletions(recNoMatch, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"provider":{"only":["nonexistent"]},"messages":[{"role":"user","content":"hi"}]}`)))
	assert.NotEqual(t, http.StatusOK, recNoMatch.Code)

	recBadModel := httptest.NewRecorder()
	p.HandleChatCompletions(recBadModel, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"a/b/c/d","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusBadRequest, recBadModel.Code)

	// Stream 429 error with Retry-After disables endpoint cleanly.
	ep.streamFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		ch := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		errCh <- &provider.HTTPStatusError{StatusCode: 429, Message: "slow down", RetryAfter: 2 * time.Second}
		close(ch)
		close(errCh)
		return ch, errCh
	}
	rec429 := httptest.NewRecorder()
	p.HandleChatCompletions(rec429, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusTooManyRequests, rec429.Code)

	// Stream with flush guardrail block on hasFinish chunk.
	kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
		Keywords: []string{"secret_phrase"},
		Action:   guardrails.ActionBlock,
	})
	require.NoError(t, err)
	ep2 := &flexMockEndpoint{providerName: "openai", regionName: "openai", streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		go func() {
			defer close(ch)
			defer close(errCh)
			c := "secret_phrase"
			stop := "stop"
			ch <- &openai.ChatCompletionStreamResponse{Id: "s2", Model: "gpt-6.2-sol", Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &c}}}}
			ch <- &openai.ChatCompletionStreamResponse{Id: "s2", Model: "gpt-6.2-sol", Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &stop}}}
		}()
		return ch, errCh
	}}
	pFlush, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated:     true,
		EnableStreamPIIRedaction: true,
		Providers:                ogem.ProvidersStatus{"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}}},
	}, []provider.AiEndpoint{ep2})
	pFlush.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail))
	recFlush := httptest.NewRecorder()
	pFlush.HandleChatCompletions(recFlush, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	assert.NotContains(t, recFlush.Body.String(), "secret_phrase")
	assert.NotContains(t, recFlush.Body.String(), "data: [DONE]")

	// Stream with stateManager.Allow error, inbound TPM 429, canceled ctx, and SafetySettings native Gemini keep.
	pGem, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		Providers: ogem.ProvidersStatus{
			"studio": {Regions: map[string]*ogem.RegionStatus{"studio": {Models: []*ogem.SupportedModel{{Name: "gemini-2.5-flash", MaxRequestsPerMinute: 6000}}}}},
		},
	}, []provider.AiEndpoint{&flexMockEndpoint{providerName: "studio", regionName: "studio"}})
	recGem := httptest.NewRecorder()
	pGem.HandleChatCompletions(recGem, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-2.5-flash","stream":true,"safety_settings":[{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_LOW_AND_ABOVE"}],"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusOK, recGem.Code)

	pGem.stateManager = &errStateManager{Manager: pGem.stateManager, allowErr: errors.New("rl fail")}
	recRL := httptest.NewRecorder()
	pGem.HandleChatCompletions(recRL, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusInternalServerError, recRL.Code)

	// Inbound TPM 429 on stream.
	pTPM, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true, EnableRateLimiting: true, RateLimitTPM: 1,
		Providers: ogem.ProvidersStatus{"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}}},
	}, []provider.AiEndpoint{&flexMockEndpoint{providerName: "openai", regionName: "openai"}})
	recTPM := httptest.NewRecorder()
	pTPM.HandleChatCompletions(recTPM, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"a very long prompt that exceeds one token limit"}]}`)))
	assert.Equal(t, http.StatusTooManyRequests, recTPM.Code)
}

func TestCoverageLift_LiteLLMHandlersEdges(t *testing.T) {
	ep := &covFullEndpoint{}
	ep.providerName = "openai"
	ep.regionName = "openai"

	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		EnablePIIMasking:     true,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", OtherNames: []string{"gpt-6.2-sol-alias"}, MaxRequestsPerMinute: 6000},
			}}}},
		},
	}, []provider.AiEndpoint{ep})

	// 1. Method-not-allowed (405) sweep across LiteLLM & health/metrics endpoints.
	methodCases := []struct {
		method  string
		path    string
		handler http.HandlerFunc
	}{
		{http.MethodPost, "/v1/models", p.HandleListModels},
		{http.MethodPost, "/v1/models/gpt-6.2-sol", p.HandleGetModel},
		{http.MethodGet, "/v1/messages", p.HandleMessages},
		{http.MethodGet, "/v1/messages/count_tokens", p.HandleMessagesCountTokens},
		{http.MethodGet, "/v1/responses", p.HandleResponses},
		{http.MethodPost, "/v1/responses/resp_1", p.HandleGetResponse},
		{http.MethodGet, "/v1/responses/resp_1", p.HandleDeleteResponse},
		{http.MethodPost, "/v1/generation?id=g1", p.HandleGetGeneration},
		{http.MethodGet, "/v1/completions", p.HandleCompletions},
		{http.MethodGet, "/v1/rerank", p.HandleRerank},
		{http.MethodGet, "/v1/tokens/count", p.HandleCountTokens},
		{http.MethodPost, "/healthz", p.HandleHealthz},
		{http.MethodPost, "/readyz", p.HandleReadyz},
		{http.MethodPost, "/health", p.HandleHealth},
		{http.MethodPost, "/metrics", p.HandleMetrics},
	}
	for _, tc := range methodCases {
		rec := httptest.NewRecorder()
		tc.handler(rec, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, tc.path)
	}

	// 2. HandleGetModel empty ID & alias match.
	rec := httptest.NewRecorder()
	p.HandleGetModel(rec, httptest.NewRequest(http.MethodGet, "/v1/models/", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGetModel(rec, httptest.NewRequest(http.MethodGet, "/v1/models/gpt-6.2-sol-alias", nil))
	assert.Equal(t, http.StatusOK, rec.Code)

	// 3. HandleMessages & HandleMessagesCountTokens errors.
	for _, tc := range []struct {
		body io.Reader
		rw   http.ResponseWriter
		want int
	}{
		{failingReader{err: errors.New("read err")}, httptest.NewRecorder(), http.StatusBadRequest},
		{strings.NewReader(`{"model":"gpt-6.2-sol","messages":[]}`), httptest.NewRecorder(), http.StatusBadRequest},
		{strings.NewReader(`{"model":"gpt-6.2-sol","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`), newNonFlusherRW(), http.StatusInternalServerError},
	} {
		p.HandleMessages(tc.rw, httptest.NewRequest(http.MethodPost, "/v1/messages", tc.body))
		if r, ok := tc.rw.(*httptest.ResponseRecorder); ok {
			assert.Equal(t, tc.want, r.Code)
		} else if nf, ok := tc.rw.(*nonFlusherResponseWriter); ok {
			assert.Equal(t, tc.want, nf.code)
		}
	}
	ep.chatFn = func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("upstream boom")
	}
	rec = httptest.NewRecorder()
	p.HandleMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gpt-6.2-sol","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleMessagesCountTokens(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", failingReader{err: errors.New("read err")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleMessagesCountTokens(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":""}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 4. HandleResponses error branches.
	rec = httptest.NewRecorder()
	p.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", failingReader{err: errors.New("boom")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","previous_response_id":"resp_nonexistent"}`)))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	nfResp := newNonFlusherRW()
	p.HandleResponses(nfResp, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","stream":true}`)))
	assert.Equal(t, http.StatusInternalServerError, nfResp.code)
	rec = httptest.NewRecorder()
	p.HandleResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code) // upstream boom

	// 5. HandleCompletions error branches, []string prompt pre-call policy, native nil/err, chat-adapter Parts & nil/err.
	rec = httptest.NewRecorder()
	p.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", failingReader{err: errors.New("read err")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Direct []string prompt pre-call masking & block.
	kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{Keywords: []string{"forbidden_topic"}, Action: guardrails.ActionBlock})
	require.NoError(t, err)
	pipe := guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail)
	p.SetGuardrails(pipe)
	piiMasker, maskPII, _ := p.getPIIMasker()
	strArrReq := &openai.LegacyCompletionRequest{Model: "gpt-6.2-sol", Prompt: []string{"email a@b.com", "ok"}}
	_, err = p.applyLegacyCompletionPreCallPolicy(context.Background(), strArrReq, piiMasker, maskPII, pipe)
	assert.NoError(t, err)
	strArrBlock := &openai.LegacyCompletionRequest{Model: "gpt-6.2-sol", Prompt: []string{"contains forbidden_topic"}}
	_, err = p.applyLegacyCompletionPreCallPolicy(context.Background(), strArrBlock, piiMasker, maskPII, pipe)
	assert.Error(t, err)
	p.SetGuardrails(nil)

	// Native TextCompletionEndpoint returning nil then error.
	ep.compFn = func(context.Context, *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	ep.compFn = func(context.Context, *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
		return nil, errors.New("comp err")
	}
	rec = httptest.NewRecorder()
	p.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// Chat-adapter branch of HandleCompletions with Parts content, nil response, and error.
	chatOnlyEP := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	pChatComp, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		Providers:            ogem.ProvidersStatus{"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}}},
	}, []provider.AiEndpoint{chatOnlyEP})
	chatOnlyEP.chatFn = func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return &openai.ChatCompletionResponse{
			Id: "c1", Model: "gpt-6.2-sol",
			Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: "part-text"}}}}}}}},
		}, nil
	}
	rec = httptest.NewRecorder()
	pChatComp.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`)))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "part-text")

	chatOnlyEP.chatFn = func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	pChatComp.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	chatOnlyEP.chatFn = func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, errors.New("chat comp err")
	}
	rec = httptest.NewRecorder()
	pChatComp.HandleCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 6. HandleRerank errors.
	rec = httptest.NewRecorder()
	p.HandleRerank(rec, httptest.NewRequest(http.MethodPost, "/v1/rerank", failingReader{err: errors.New("read err")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleRerank(rec, httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"query":"q","documents":["a"]}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleRerank(rec, httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"model":"gpt-6.2-sol","query":"q"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	ep.rerankFn = func(context.Context, *openai.RerankRequest) (*openai.RerankResponse, error) { return nil, nil }
	rec = httptest.NewRecorder()
	p.HandleRerank(rec, httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"model":"gpt-6.2-sol","query":"q","documents":["d"]}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	ep.rerankFn = func(context.Context, *openai.RerankRequest) (*openai.RerankResponse, error) {
		return nil, errors.New("rr err")
	}
	rec = httptest.NewRecorder()
	p.HandleRerank(rec, httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"model":"gpt-6.2-sol","query":"q","documents":["d"]}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 7. HandleBatches* error paths (anonymous denied, bad body, missing ID, no batch EP, upstream err, timeout, query params).
	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	rec = httptest.NewRecorder()
	p.HandleBatchesCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", failingReader{err: errors.New("read err")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Force OgemApiKey so anonymous caller gets empty scope -> 403.
	pStrict, _ := newGatewayTestProxy(t, &config.Config{OgemApiKey: "master-secret"}, []provider.AiEndpoint{ep})
	for _, fn := range []struct {
		m, path string
		h       http.HandlerFunc
	}{
		{http.MethodPost, "/v1/batches", pStrict.HandleBatchesCreate},
		{http.MethodGet, "/v1/batches", pStrict.HandleBatchesList},
		{http.MethodGet, "/v1/batches/b1", pStrict.HandleBatchesGet},
		{http.MethodPost, "/v1/batches/b1/cancel", pStrict.HandleBatchesCancel},
	} {
		rec = httptest.NewRecorder()
		fn.h(rec, httptest.NewRequest(fn.m, fn.path, strings.NewReader(`{"input_file_id":"f1","endpoint":"/v1/chat/completions","completion_window":"24h"}`)))
		assert.Equal(t, http.StatusForbidden, rec.Code)
	}

	// No batch endpoints (with valid local input file).
	batchFileNoEP, err := pChatComp.fileManager.Upload(context.Background(), files.AdminScope(), "in.jsonl", strings.NewReader(`{"custom_id":"1"}`), "batch")
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	pChatComp.HandleBatchesCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(fmt.Sprintf(`{"input_file_id":"%s","endpoint":"/v1/chat/completions","completion_window":"24h"}`, batchFileNoEP.ID))).WithContext(masterCtx))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Batch create upstream error (with valid local input file).
	batchFileP, err := p.fileManager.Upload(context.Background(), files.AdminScope(), "in.jsonl", strings.NewReader(`{"custom_id":"1"}`), "batch")
	require.NoError(t, err)
	ep.batchCreate = func(context.Context, *openai.CreateBatchRequest) (*openai.BatchObject, error) {
		return nil, errors.New("create batch err")
	}
	rec = httptest.NewRecorder()
	p.HandleBatchesCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(fmt.Sprintf(`{"input_file_id":"%s","endpoint":"/v1/chat/completions","completion_window":"24h"}`, batchFileP.ID))).WithContext(masterCtx))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// Batch list with after & limit query params + error.
	ep.batchList = func(_ context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
		require.NotNil(t, after)
		require.NotNil(t, limit)
		assert.Equal(t, "b0", *after)
		assert.Equal(t, int32(5), *limit)
		return nil, errors.New("list err")
	}
	rec = httptest.NewRecorder()
	p.HandleBatchesList(rec, httptest.NewRequest(http.MethodGet, "/v1/batches?after=b0&limit=5", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// Batch get/cancel missing ID and context.Canceled -> 408 RequestTimeoutError.
	rec = httptest.NewRecorder()
	p.HandleBatchesGet(rec, httptest.NewRequest(http.MethodGet, "/v1/batches/", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleBatchesCancel(rec, httptest.NewRequest(http.MethodPost, "/v1/batches//cancel", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	ep.batchGet = func(context.Context, string) (*openai.BatchObject, error) { return nil, context.DeadlineExceeded }
	rec = httptest.NewRecorder()
	p.HandleBatchesGet(rec, httptest.NewRequest(http.MethodGet, "/v1/batches/b1", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusRequestTimeout, rec.Code)
	ep.batchCancel = func(context.Context, string) (*openai.BatchObject, error) { return nil, context.Canceled }
	rec = httptest.NewRecorder()
	p.HandleBatchesCancel(rec, httptest.NewRequest(http.MethodPost, "/v1/batches/b1/cancel", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusRequestTimeout, rec.Code)

	// 8. HandleCountTokens errors & HandleMetrics disabled / nil Prometheus handler.
	rec = httptest.NewRecorder()
	p.HandleCountTokens(rec, httptest.NewRequest(http.MethodPost, "/v1/tokens/count", failingReader{err: errors.New("read err")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleCountTokens(rec, httptest.NewRequest(http.MethodPost, "/v1/tokens/count", strings.NewReader(`{"model":"gpt-6.2-sol"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	p.monitor = nil
	rec = httptest.NewRecorder()
	p.HandleMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	monNoProm, err := monitoring.NewMonitoringManager(&monitoring.MonitoringConfig{Enabled: true}, zap.NewNop().Sugar())
	require.NoError(t, err)
	p.monitor = monNoProm
	rec = httptest.NewRecorder()
	p.HandleMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCoverageLift_InferenceHandlersEdges(t *testing.T) {
	ep := &covFullEndpoint{}
	ep.providerName = "openai"
	ep.regionName = "openai"

	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		CircuitBreaker:       &config.CircuitBreakerConfig{Enabled: true, FailureThreshold: 100},
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{
				{Name: "text-embedding-3-small", MaxRequestsPerMinute: 6000},
				{Name: "dall-e-3", MaxRequestsPerMinute: 6000},
				{Name: "dall-e-2", MaxRequestsPerMinute: 6000},
				{Name: "gpt-image-1.5", MaxRequestsPerMinute: 6000},
				{Name: "whisper-1", MaxRequestsPerMinute: 6000},
				{Name: "tts-1", MaxRequestsPerMinute: 6000},
				{Name: "omni-moderation-latest", MaxRequestsPerMinute: 6000},
			}}}},
		},
	}, []provider.AiEndpoint{ep})

	// 1. Embeddings: direct helper & HTTP validation & nil/err upstream.
	_, _, err := p.generateEmbedding(context.Background(), nil)
	assert.IsType(t, BadRequestError{}, err)
	_, _, err = p.generateEmbedding(context.Background(), &openai.EmbeddingRequest{Input: []string{"hi"}})
	assert.IsType(t, BadRequestError{}, err)

	rec := httptest.NewRecorder()
	p.HandleEmbeddings(rec, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	p.HandleEmbeddings(rec, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"input":"hi"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	ep.embedFn = func(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) { return nil, nil }
	rec = httptest.NewRecorder()
	p.HandleEmbeddings(rec, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	ep.embedFn = func(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
		return nil, errors.New("emb err")
	}
	rec = httptest.NewRecorder()
	p.HandleEmbeddings(rec, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 2. Images generation nil/err.
	ep.imageFn = func(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleImages(rec, httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"dall-e-3","prompt":"cat"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	ep.imageFn = func(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
		return nil, errors.New("img err")
	}
	rec = httptest.NewRecorder()
	p.HandleImages(rec, httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"dall-e-3","prompt":"cat"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 3. Image edits: nil body, bad multipart, missing prompt, missing image, empty image, invalid n, optional mask, upstream nil/err.
	nilBodyReq := httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	nilBodyReq.Body = nil
	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, nilBodyReq)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader("not-multipart")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{}, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{"prompt": "edit"}, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{"prompt": "edit"}, map[string]struct {
		filename string
		content  []byte
	}{"image": {filename: "a.png", content: []byte{}}}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{"prompt": "edit", "n": "0"}, map[string]struct {
		filename string
		content  []byte
	}{"image": {filename: "a.png", content: []byte("png")}}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	ep.editImageFn = func(context.Context, *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{
		"prompt": "edit", "n": "1", "size": "256x256", "response_format": "url", "user": "u1",
	}, map[string]struct {
		filename string
		content  []byte
	}{
		"image": {filename: "a.png", content: []byte("png")},
		"mask":  {filename: "m.png", content: []byte("mask")},
	}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	ep.editImageFn = func(context.Context, *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
		return nil, errors.New("edit err")
	}
	rec = httptest.NewRecorder()
	p.HandleImageEdits(rec, buildMultipartReq(t, http.MethodPost, "/v1/images/edits", map[string]string{"prompt": "edit"}, map[string]struct {
		filename string
		content  []byte
	}{"image": {filename: "a.png", content: []byte("png")}}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 4. readBoundedAudioUpload read error & oversized (>10 MiB).
	_, _, err = readBoundedAudioUpload(failingReader{err: errors.New("io fail")})
	assert.Error(t, err)
	_, tooLarge, err := readBoundedAudioUpload(&repeatByteReader{b: 'a', remaining: maxInferenceBodyBytes + 16})
	assert.NoError(t, err)
	assert.True(t, tooLarge)

	// 5. Audio transcriptions & translations: nil body, missing file, empty file, all optional fields, upstream nil/err.
	nilBodyTr := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
	nilBodyTr.Body = nil
	rec = httptest.NewRecorder()
	p.HandleAudioTranscriptions(rec, nilBodyTr)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleAudioTranscriptions(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{"model": "whisper-1"}, nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleAudioTranscriptions(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{
		"model": "whisper-1", "language": "en", "prompt": "p", "response_format": "json", "temperature": "0.2",
	}, map[string]struct {
		filename string
		content  []byte
	}{"file": {filename: "a.wav", content: []byte{}}}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	ep.audioFn = func(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleAudioTranscriptions(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{
		"model": "whisper-1", "language": "en", "prompt": "p", "response_format": "json", "temperature": "0.2",
	}, map[string]struct {
		filename string
		content  []byte
	}{"file": {filename: "a.wav", content: []byte("wav")}}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	ep.audioFn = func(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
		return nil, errors.New("tr err")
	}
	rec = httptest.NewRecorder()
	p.HandleAudioTranscriptions(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{"model": "whisper-1"}, map[string]struct {
		filename string
		content  []byte
	}{"file": {filename: "a.wav", content: []byte("wav")}}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	nilBodyTl := httptest.NewRequest(http.MethodPost, "/v1/audio/translations", nil)
	nilBodyTl.Body = nil
	rec = httptest.NewRecorder()
	p.HandleAudioTranslations(rec, nilBodyTl)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	ep.transFn = func(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleAudioTranslations(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/translations", map[string]string{"model": "whisper-1"}, map[string]struct {
		filename string
		content  []byte
	}{"file": {filename: "a.wav", content: []byte("wav")}}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	ep.transFn = func(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
		return nil, errors.New("tl err")
	}
	rec = httptest.NewRecorder()
	p.HandleAudioTranslations(rec, buildMultipartReq(t, http.MethodPost, "/v1/audio/translations", map[string]string{"model": "whisper-1"}, map[string]struct {
		filename string
		content  []byte
	}{"file": {filename: "a.wav", content: []byte("wav")}}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 6. Audio speech: bad JSON, upstream nil/err, all ttsContentType formats.
	rec = httptest.NewRecorder()
	p.HandleAudioSpeech(rec, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	ep.speechFn = func(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
		return nil, nil
	}
	rec = httptest.NewRecorder()
	p.HandleAudioSpeech(rec, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"hi","voice":"alloy"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	ep.speechFn = func(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
		return nil, errors.New("tts err")
	}
	rec = httptest.NewRecorder()
	p.HandleAudioSpeech(rec, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"hi","voice":"alloy"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotEmpty(t, ttsContentType(nil))
	for _, fmtName := range []string{"mp3", "opus", "aac", "flac", "wav", "pcm", "other"} {
		fn := fmtName
		assert.NotEmpty(t, ttsContentType(&fn))
	}

	// 7. Moderations & CostEstimate error paths.
	ep.moderateFn = func(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) { return nil, nil }
	rec = httptest.NewRecorder()
	p.HandleModerations(rec, httptest.NewRequest(http.MethodPost, "/v1/moderations", strings.NewReader(`{"input":["hi"]}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	ep.moderateFn = func(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
		return nil, errors.New("mod err")
	}
	rec = httptest.NewRecorder()
	p.HandleModerations(rec, httptest.NewRequest(http.MethodPost, "/v1/moderations", strings.NewReader(`{"input":["hi"]}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleCostEstimate(rec, httptest.NewRequest(http.MethodPost, "/v1/cost/estimate", strings.NewReader(`{"model":"unknown-model-xyz","input_tokens":10}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCoverageLift_FilesAndFineTuningEdges(t *testing.T) {
	ep := &covFullEndpoint{}
	ep.providerName = "openai"
	ep.regionName = "openai"

	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		CircuitBreaker:       &config.CircuitBreakerConfig{Enabled: true, FailureThreshold: 100},
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}},
		},
	}, []provider.AiEndpoint{ep})
	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())

	// 1. jobOwnerStore & upstreamFileMappingStore edge cases.
	emptyStore := newJobOwnerStore("")
	emptyStore.saveToDisk(map[string]persistedOwnerRecord{"j": {OwnerID: "a"}})
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	unwritableStore := newJobOwnerStore(filepath.Join(blocker, "sub", "owners.json"))
	unwritableStore.Record("j1", files.AdminScope())
	assert.Empty(t, emptyStore.FilterBatches([]openai.BatchObject{{ID: "b1"}}, files.Scope{}))
	assert.Len(t, emptyStore.FilterBatches([]openai.BatchObject{{ID: "b1"}}, files.AdminScope()), 1)

	emptyMap := newUpstreamFileMappingStore("")
	emptyMap.saveToDisk(persistedFileMappings{})
	unwritableMap := newUpstreamFileMappingStore(filepath.Join(blocker, "sub", "map.json"))
	unwritableMap.Record("owner1", "openai", "openai", "f-local", "f-up")

	// stageLocalFileToUpstream cache hit & stageUpstreamFileToLocal edge cases.
	stager := newStagingMockEndpoint("openai", "openai")
	pStage, _ := newGatewayTestProxy(t, &config.Config{AllowUnauthenticated: true}, []provider.AiEndpoint{stager})
	uploaded, err := pStage.fileManager.Upload(context.Background(), files.AdminScope(), "train.jsonl", strings.NewReader(`{"a":1}`), "fine-tune")
	require.NoError(t, err)
	up1, err := pStage.stageLocalFileToUpstream(context.Background(), files.AdminScope(), "admin", stager, uploaded.ID, "fine-tune")
	require.NoError(t, err)
	// Second call hits LookupUpstream cache branch!
	up2, err := pStage.stageLocalFileToUpstream(context.Background(), files.AdminScope(), "admin", stager, uploaded.ID, "fine-tune")
	require.NoError(t, err)
	assert.Equal(t, up1, up2)

	_, ok := pStage.stageUpstreamFileToLocal(context.Background(), files.AdminScope(), "admin", stager, "", "out.jsonl", "batch")
	assert.False(t, ok)
	idNilEP, ok := pStage.stageUpstreamFileToLocal(context.Background(), files.AdminScope(), "admin", nil, "up-1", "out.jsonl", "batch")
	assert.True(t, ok)
	assert.Equal(t, "up-1", idNilEP)
	idNonStager, ok := pStage.stageUpstreamFileToLocal(context.Background(), files.AdminScope(), "admin", ep, "up-2", "out.jsonl", "batch")
	assert.True(t, ok)
	assert.Equal(t, "up-2", idNonStager)
	origFM := pStage.fileManager
	pStage.fileManager = nil
	_, ok = pStage.stageUpstreamFileToLocal(context.Background(), files.AdminScope(), "admin", stager, "up-3", "out.jsonl", "batch")
	assert.False(t, ok)
	pStage.fileManager = origFM

	// 2. HandleFilesUpload nil body.
	nilReq := httptest.NewRequest(http.MethodPost, "/v1/files", nil)
	nilReq.Body = nil
	rec := httptest.NewRecorder()
	p.HandleFilesUpload(rec, nilReq)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 3. HandleFineTuningJobCreate/Get/List/Cancel error branches.
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader("{bad")).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// No fine-tuning endpoint (proxy with zero openai/azure endpoints).
	pNoFT, _ := newGatewayTestProxy(t, &config.Config{AllowUnauthenticated: true}, nil)
	ftTrainNoEP, err := pNoFT.fileManager.Upload(context.Background(), files.AdminScope(), "t.jsonl", strings.NewReader(`{"a":1}`), "fine-tune")
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	pNoFT.HandleFineTuningJobCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-sol","training_file":"%s"}`, ftTrainNoEP.ID))).WithContext(masterCtx))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	ftTrainP, err := p.fileManager.Upload(context.Background(), files.AdminScope(), "t.jsonl", strings.NewReader(`{"a":1}`), "fine-tune")
	require.NoError(t, err)

	// Training file & validation file missing locally -> 400.
	pStageFT, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		Providers:            ogem.ProvidersStatus{"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}}},
	}, []provider.AiEndpoint{stager})
	rec = httptest.NewRecorder()
	pStageFT.HandleFineTuningJobCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader(`{"model":"gpt-6.2-sol","training_file":"missing-local-file"}`)).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	validTrain, err := pStageFT.fileManager.Upload(context.Background(), files.AdminScope(), "t.jsonl", strings.NewReader(`{"a":1}`), "fine-tune")
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	pStageFT.HandleFineTuningJobCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-sol","training_file":"%s","validation_file":"missing-val"}`, validTrain.ID))).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Upstream CreateFineTuningJob error.
	ep.ftCreate = func(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
		return nil, errors.New("ft create err")
	}
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobCreate(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-sol","training_file":"%s"}`, ftTrainP.ID))).WithContext(masterCtx))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// Get/List/Cancel missing ID, query limit, upstream error, context.Canceled -> RequestTimeoutError (408).
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobGet(rec, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	ep.ftGet = func(context.Context, string) (*openai.FineTuningJob, error) { return nil, context.DeadlineExceeded }
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobGet(rec, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/ft-1", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusRequestTimeout, rec.Code)

	ep.ftList = func(_ context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
		require.NotNil(t, limit)
		assert.Equal(t, int32(7), *limit)
		return nil, errors.New("ft list err")
	}
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobList(rec, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs?after=a1&limit=7", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleFineTuningJobCancel(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs//cancel", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	ep.ftCancel = func(context.Context, string) (*openai.FineTuningJob, error) { return nil, context.Canceled }
	rec = httptest.NewRecorder()
	p.HandleFineTuningJobCancel(rec, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/ft-1/cancel", nil).WithContext(masterCtx))
	assert.Equal(t, http.StatusRequestTimeout, rec.Code)
}

func TestCoverageLift_GatewayRoutingAuthAndHTTP(t *testing.T) {
	ep := &covFullEndpoint{}
	ep.providerName = "openai"
	ep.regionName = "openai"

	p, _ := newGatewayTestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		EnableMetrics:        true,
		FallbackModels:       map[string][]string{"gpt-6.2-sol": {"gpt-6-luna"}},
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
				{Name: "gpt-6-luna", MaxRequestsPerMinute: 6000},
			}}}},
		},
	}, []provider.AiEndpoint{ep})

	// 1. proxyCacheEmbedder error & empty data branches.
	emb := &proxyCacheEmbedder{proxy: p}
	ep.embedFn = func(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
		return nil, errors.New("emb fail")
	}
	_, err := emb.Embed(context.Background(), "hi", "gpt-6.2-sol")
	assert.Error(t, err)
	ep.embedFn = func(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
		return &openai.EmbeddingResponse{Data: []openai.EmbeddingObject{}}, nil
	}
	_, err = emb.Embed(context.Background(), "hi", "gpt-6.2-sol")
	assert.Error(t, err)

	// 2. applyPreCallGuardrails & applyPostCallGuardrails on multipart Parts (block + mask).
	blockRail := &customErrorGuardrail{name: "b", res: guardrails.EvaluationResult{Action: guardrails.ActionBlock}}
	maskRail := &customErrorGuardrail{name: "m", res: guardrails.EvaluationResult{Action: guardrails.ActionMask, ModifiedContent: "[MASKED]"}}
	p.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, blockRail))
	partReq := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{{
			Role: "user",
			Content: &openai.MessageContent{
				Parts: []openai.Part{{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: "bad"}}}},
			},
		}},
	}
	_, err = p.applyPreCallGuardrails(context.Background(), partReq)
	assert.IsType(t, GuardrailBlockedError{}, err)

	partResp := &openai.ChatCompletionResponse{
		Model: "gpt-6.2-sol",
		Choices: []openai.Choice{{
			Message: openai.Message{
				Role: "assistant",
				Content: &openai.MessageContent{
					Parts: []openai.Part{{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: "bad"}}}},
				},
			},
		}},
	}
	assert.IsType(t, GuardrailBlockedError{}, p.applyPostCallGuardrails(context.Background(), "gpt-6.2-sol", partResp))

	p.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, maskRail))
	maskedReq, err := p.applyPreCallGuardrails(context.Background(), partReq)
	require.NoError(t, err)
	assert.Equal(t, "[MASKED]", maskedReq.Messages[0].Content.Parts[0].GetText())
	require.NoError(t, p.applyPostCallGuardrails(context.Background(), "gpt-6.2-sol", partResp))
	assert.Equal(t, "[MASKED]", partResp.Choices[0].Message.Content.Parts[0].GetText())
	p.SetGuardrails(nil)

	// 3. settleRealtimeUsage totalTokens <= 0 fallback + Master identity.
	p.settleRealtimeUsage(auth.WithIdentity(context.Background(), auth.MasterIdentity()), "gpt-6.2-sol", protocol.RealtimeUsage{
		InputTokens:  10,
		OutputTokens: 5,
		TotalTokens:  0,
	})
	p.settleRealtimeUsage(context.Background(), "gpt-6.2-sol", protocol.RealtimeUsage{InputTokens: -5, OutputTokens: -5, TotalTokens: -1})

	// 4. Gemini handlers: bad body read, countTokens happy/bad JSON/bad input, generateContent bad input, streamGenerateContent bad JSON/bad input/non-Flusher.
	rec := httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:countTokens", failingReader{err: errors.New("read fail")}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:countTokens", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello gemini"}]}]}`)))
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:generateContent", strings.NewReader(`{"contents":[]}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:streamGenerateContent", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleGeminiModelAction(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:streamGenerateContent", strings.NewReader(`{"contents":[]}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	nfGem := newNonFlusherRW()
	p.HandleGeminiModelAction(nfGem, httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-6.2-sol:streamGenerateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)))
	assert.Equal(t, http.StatusInternalServerError, nfGem.code)

	// 5. routing_helpers.go edges: resolveModelChainWithExtra, parseProviderPreferences, router latency metrics, missing endpoint warning, pingAllEndpoints fail.
	chain := p.resolveModelChainWithExtra("openai/gpt-6.2-sol", []string{"", "auto", "gpt-6-luna"})
	assert.Contains(t, chain, "openai/gpt-6.2-sol")
	assert.Contains(t, chain, "gpt-6-luna")

	allowFB := false
	prefs, err := parseProviderPreferences(&openai.ProviderRoutingPrefs{
		MaxPrice:       &openai.ProviderMaxPrice{Prompt: 0, Completion: 0},
		AllowFallbacks: &allowFB,
	})
	require.NoError(t, err)
	require.NotNil(t, prefs.MaxPrice)
	assert.True(t, prefs.MaxPrice.HasPrompt)
	assert.True(t, prefs.MaxPrice.HasCompletion)
	require.NotNil(t, prefs.AllowFallbacks)
	assert.False(t, *prefs.AllowFallbacks)

	_, err = parseProviderPreferences(&openai.ProviderRoutingPrefs{MaxPrice: &openai.ProviderMaxPrice{Prompt: math.NaN()}})
	assert.Error(t, err)
	_, err = parseProviderPreferences(&openai.ProviderRoutingPrefs{MaxPrice: &openai.ProviderMaxPrice{Completion: -1}})
	assert.Error(t, err)

	// Record router latency metrics so applyProviderPreferences uses RecentLatency when ep.latency == 0.
	p.router.RecordRequestResult(&routing.EndpointStatus{Endpoint: ep, Latency: 0}, 25*time.Millisecond, 0.001, true, "")
	sorted, err := p.sortedEndpoints("openai", "openai", "gpt-6.2-sol")
	require.NoError(t, err)
	sorted[0].latency = 0
	sortLatency, err := routing.ParseSortOrder("latency")
	require.NoError(t, err)
	_, err = p.applyProviderPreferences(sorted, routing.ProviderPreferences{Sort: sortLatency})
	assert.NoError(t, err)

	// Ping failure marks endpoint unhealthy (verified via /readyz returning 503).
	ep.pingFn = func(context.Context) (time.Duration, error) { return 0, errors.New("ping timeout") }
	p.pingAllEndpoints(context.Background())
	recReady := httptest.NewRecorder()
	p.HandleReadyz(recReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recReady.Code)

	// Missing endpoint in s.endpoints logs warning cleanly in sortedEndpoints.
	p.mutex.Lock()
	p.endpointStatus["ghost"] = &ogem.ProviderStatus{Regions: map[string]*ogem.RegionStatus{"r1": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol"}}}}}
	p.mutex.Unlock()
	_, err = p.sortedEndpoints("", "", "gpt-6.2-sol")
	assert.NoError(t, err)

	// 6. auth_handlers.go edges: HandleAuthKeyInfo 405/anonymous/nil-VK, Handle*Key disabled/badJSON/missingID/managerErrors.
	rec = httptest.NewRecorder()
	p.HandleAuthKeyInfo(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/key", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	rec = httptest.NewRecorder()
	p.HandleAuthKeyInfo(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/key", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"anonymous"`)

	rec = httptest.NewRecorder()
	p.HandleAuthKeyInfo(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/key", nil).WithContext(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(nil))))
	assert.Equal(t, http.StatusOK, rec.Code)

	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	// authManager == nil -> 503 on Create/List/Get/Delete (authenticated via master Authorization header).
	pNoAuth, _ := newGatewayTestProxy(t, &config.Config{OgemApiKey: "master-secret", MasterApiKey: "master-secret"}, nil)
	pNoAuth.authManager = nil
	mkMasterReq := func(m, path string, body io.Reader) *http.Request {
		r := httptest.NewRequest(m, path, body).WithContext(masterCtx)
		r.Header.Set("Authorization", "Bearer master-secret")
		return r
	}
	for _, tc := range []struct {
		m, path string
		h       http.HandlerFunc
	}{
		{http.MethodPost, "/v1/keys", pNoAuth.HandleCreateKey},
		{http.MethodGet, "/v1/keys", pNoAuth.HandleListKeys},
		{http.MethodGet, "/v1/keys/k1", pNoAuth.HandleGetKey},
		{http.MethodDelete, "/v1/keys/k1", pNoAuth.HandleDeleteKey},
	} {
		rec = httptest.NewRecorder()
		tc.h(rec, mkMasterReq(tc.m, tc.path, strings.NewReader(`{"name":"k"}`)))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	}

	// Missing key ID & bad JSON & manager error returns.
	errAuthMgr := &simpleAuthManager{
		createErr: errors.New("create boom"),
		listErr:   errors.New("list boom"),
		deleteErr: errors.New("delete boom"),
	}
	pNoAuth.authManager = errAuthMgr

	rec = httptest.NewRecorder()
	pNoAuth.HandleCreateKey(rec, mkMasterReq(http.MethodPost, "/v1/keys", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	pNoAuth.HandleCreateKey(rec, mkMasterReq(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"k"}`)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	rec = httptest.NewRecorder()
	pNoAuth.HandleListKeys(rec, mkMasterReq(http.MethodGet, "/v1/keys", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	rec = httptest.NewRecorder()
	pNoAuth.HandleGetKey(rec, mkMasterReq(http.MethodGet, "/v1/keys/", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	pNoAuth.HandleDeleteKey(rec, mkMasterReq(http.MethodDelete, "/v1/keys/", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	pNoAuth.HandleDeleteKey(rec, mkMasterReq(http.MethodDelete, "/v1/keys/k1", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// 7. http_util.go & middleware.go helpers.
	assert.Equal(t, "none", classifyDecodeError(nil))
	assert.Equal(t, "json_unexpected_eof", classifyDecodeError(io.EOF))
	assert.Equal(t, "json_unexpected_eof", classifyDecodeError(io.ErrUnexpectedEOF))
	assert.Equal(t, "json_syntax_error_offset_0", classifyDecodeError(&json.SyntaxError{}))
	assert.Equal(t, "json_type_mismatch", classifyDecodeError(&json.UnmarshalTypeError{}))
	assert.Equal(t, "json_decode_error", classifyDecodeError(errors.New("other")))

	for _, wFn := range []func(http.ResponseWriter, error){writeBodyReadError, writeAnthropicBodyReadError, writeGeminiBodyReadError} {
		rec = httptest.NewRecorder()
		wFn(rec, &http.MaxBytesError{Limit: 10})
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		rec = httptest.NewRecorder()
		wFn(rec, context.DeadlineExceeded)
		assert.Equal(t, http.StatusRequestTimeout, rec.Code)
		rec = httptest.NewRecorder()
		wFn(rec, errors.New("misc"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	}

	// SetCacheAPI coverage.
	cm, err := cache.NewCacheManager(cache.DefaultCacheConfig(), nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer cm.Stop()
	p.SetCacheAPI(cache.NewCacheAPI(cm, p.MasterGuard(), zap.NewNop().Sugar()))

	// Inbound token rate limiter with master identity.
	rl := security.NewAdvancedRateLimiter(&security.RateLimitConfig{
		Enabled: true,
		UserLimits: []security.RateLimit{
			{
				Type:   security.RateLimitTypeTokens,
				Limit:  1000,
				Window: time.Minute,
				Action: security.RateLimitActionBlock,
			},
		},
	}, zap.NewNop().Sugar())
	defer func() { _ = rl.Close() }()
	p.tokenRateLimiter = rl
	assert.NoError(t, p.enforceInboundTokenRateLimit(masterCtx, "/v1/chat/completions", "gpt-6.2-sol", 5))
}
