package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

type scriptedFallbackEndpoint struct {
	providerName string
	regionName   string
	chatErr      error
	streamErr    error
	replyText    string
}

func (e *scriptedFallbackEndpoint) Provider() string { return e.providerName }
func (e *scriptedFallbackEndpoint) Region() string   { return e.regionName }
func (e *scriptedFallbackEndpoint) Ping(context.Context) (time.Duration, error) {
	return 2 * time.Millisecond, nil
}
func (e *scriptedFallbackEndpoint) Shutdown() error { return nil }

func (e *scriptedFallbackEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if e.chatErr != nil {
		return nil, e.chatErr
	}
	text := e.replyText
	if text == "" {
		text = "ok from " + e.providerName + "/" + req.Model
	}
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-fb-test",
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
		Usage: openai.Usage{PromptTokens: 12, CompletionTokens: 6, TotalTokens: 18},
	}, nil
}

func (e *scriptedFallbackEndpoint) GenerateChatCompletionStream(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	if e.streamErr != nil {
		close(ch)
		errCh <- e.streamErr
		close(errCh)
		return ch, errCh
	}
	text := e.replyText
	if text == "" {
		text = "stream ok from " + e.providerName + "/" + req.Model
	}
	role := "assistant"
	stop := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-fb-stream",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index: 0,
			Delta: openai.MessageDelta{Role: &role, Content: &text},
		}},
	}
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-fb-stream",
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index:        0,
			FinishReason: &stop,
		}},
		Usage: &openai.Usage{PromptTokens: 12, CompletionTokens: 6, TotalTokens: 18},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (e *scriptedFallbackEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *scriptedFallbackEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

func newFallbackTestProxy(t *testing.T, primaryRPM int, primaryChatErr, primaryStreamErr error) *ModelProxy {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(1 << 20)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		OgemApiKey:     "test-master",
		FileStorageDir: t.TempDir(),
		RetryInterval:  "1s",
		PingInterval:   "0",
		FallbackModels: map[string][]string{
			"claude-sonnet-5-5": {"gpt-6.2-sol"},
		},
		ModelAliases: map[string]string{
			"sonnet-alias": "claude-sonnet-5-5",
		},
		Providers: ogem.ProvidersStatus{
			"claude": {
				Regions: map[string]*ogem.RegionStatus{
					"claude": {
						Latency: 5 * time.Millisecond,
						Models: []*ogem.SupportedModel{
							{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: primaryRPM},
						},
					},
				},
			},
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Latency: 5 * time.Millisecond,
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 60000000},
						},
					},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	claudeEP := &scriptedFallbackEndpoint{
		providerName: "claude",
		regionName:   "claude",
		chatErr:      primaryChatErr,
		streamErr:    primaryStreamErr,
		replyText:    "served by claude primary",
	}
	openaiEP := &scriptedFallbackEndpoint{
		providerName: "openai",
		regionName:   "openai",
		replyText:    "served by openai fallback",
	}

	proxy.mutex.Lock()
	proxy.endpoints = []provider.AiEndpoint{claudeEP, openaiEP}
	proxy.rebuildRoutingSnapshotLocked()
	proxy.mutex.Unlock()

	return proxy
}

func TestFallbackTransparency_HeadersSyncAndStream(t *testing.T) {
	t.Run("sync chat fallback sets X-Ogem-Fallback and X-Ogem-Requested-Model", func(t *testing.T) {
		proxy := newFallbackTestProxy(
			t,
			60000000,
			&provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
			nil,
		)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "true", rec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", rec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", rec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", rec.Header().Get("X-Ogem-Provider"))
	})

	t.Run("primary served directly omits X-Ogem-Fallback", func(t *testing.T) {
		proxy := newFallbackTestProxy(t, 60000000, nil, nil)
		for _, model := range []string{"claude-sonnet-5-5", "claude/claude-sonnet-5-5", "sonnet-alias"} {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			proxy.HandleChatCompletions(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, "model=%s", model)
			assert.Empty(t, rec.Header().Get("X-Ogem-Fallback"), "model=%s", model)
			assert.Empty(t, rec.Header().Get("X-Ogem-Requested-Model"), "model=%s", model)
			assert.Equal(t, "claude-sonnet-5-5", rec.Header().Get("X-Ogem-Model"), "model=%s", model)
			assert.Equal(t, "claude", rec.Header().Get("X-Ogem-Provider"), "model=%s", model)
		}
	})

	t.Run("streaming chat fallback sets X-Ogem-Fallback before first SSE chunk", func(t *testing.T) {
		proxy := newFallbackTestProxy(
			t,
			60000000,
			nil,
			&provider.HTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "rate limited"},
		)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "true", rec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", rec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", rec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", rec.Header().Get("X-Ogem-Provider"))
		assert.Contains(t, rec.Body.String(), "served by openai fallback")
		assert.Contains(t, rec.Body.String(), "data: [DONE]")
	})

	t.Run("anthropic messages sync and stream fallback set X-Ogem-Fallback", func(t *testing.T) {
		proxy := newFallbackTestProxy(
			t,
			60000000,
			&provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
			&provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
		)

		syncReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		syncReq.Header.Set("Content-Type", "application/json")
		syncRec := httptest.NewRecorder()
		proxy.HandleMessages(syncRec, syncReq)
		require.Equal(t, http.StatusOK, syncRec.Code)
		assert.Equal(t, "true", syncRec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", syncRec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", syncRec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", syncRec.Header().Get("X-Ogem-Provider"))

		streamReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		streamReq.Header.Set("Content-Type", "application/json")
		streamRec := httptest.NewRecorder()
		proxy.HandleMessages(streamRec, streamReq)
		require.Equal(t, http.StatusOK, streamRec.Code)
		assert.Equal(t, "true", streamRec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", streamRec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", streamRec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", streamRec.Header().Get("X-Ogem-Provider"))
		assert.Contains(t, streamRec.Body.String(), "event: message_stop")
	})

	t.Run("gemini generateContent and streamGenerateContent fallback set X-Ogem-Fallback", func(t *testing.T) {
		proxy := newFallbackTestProxy(
			t,
			60000000,
			&provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
			&provider.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
		)

		genReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/claude-sonnet-5-5:generateContent", bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		genReq.Header.Set("Content-Type", "application/json")
		genRec := httptest.NewRecorder()
		proxy.HandleGeminiModelAction(genRec, genReq)
		require.Equal(t, http.StatusOK, genRec.Code)
		assert.Equal(t, "true", genRec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", genRec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", genRec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", genRec.Header().Get("X-Ogem-Provider"))

		streamReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/claude-sonnet-5-5:streamGenerateContent?alt=sse", bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		streamReq.Header.Set("Content-Type", "application/json")
		streamRec := httptest.NewRecorder()
		proxy.HandleGeminiModelAction(streamRec, streamReq)
		require.Equal(t, http.StatusOK, streamRec.Code)
		assert.Equal(t, "true", streamRec.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", streamRec.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", streamRec.Header().Get("X-Ogem-Model"))
		assert.Equal(t, "openai", streamRec.Header().Get("X-Ogem-Provider"))
	})
}

func TestFallbackFailFast_LongLocalRateLimitWait(t *testing.T) {
	t.Run("boundedLocalRateLimitWait bounds waits and fails fast with fallback", func(t *testing.T) {
		dur, shouldWait := boundedLocalRateLimitWait(10*time.Second, true, 1)
		assert.False(t, shouldWait)
		assert.Equal(t, time.Duration(0), dur)

		dur, shouldWait = boundedLocalRateLimitWait(500*time.Millisecond, true, 1)
		assert.True(t, shouldWait)
		assert.Equal(t, 500*time.Millisecond, dur)

		dur, shouldWait = boundedLocalRateLimitWait(10*time.Second, false, 2)
		assert.True(t, shouldWait)
		assert.Equal(t, 2*time.Second, dur)

		dur, shouldWait = boundedLocalRateLimitWait(10*time.Second, false, 1)
		assert.True(t, shouldWait)
		assert.Equal(t, 3*time.Second, dur)

		assert.Equal(t, 2, maxLocalRateLimitWaits)
		assert.Equal(t, 3*time.Second, maxLocalRateLimitWait)
	})

	t.Run("sync and stream fail over immediately instead of waiting 30s on saturated primary", func(t *testing.T) {
		// Primary has 1 RPM (60s spacing between requests), fallback has high RPM.
		proxy := newFallbackTestProxy(t, 1, nil, nil)

		// First request consumes the primary's 1 RPM slot.
		req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first"}]}`))
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec1, req1)
		require.Equal(t, http.StatusOK, rec1.Code)
		assert.Equal(t, "claude-sonnet-5-5", rec1.Header().Get("X-Ogem-Model"))
		assert.Empty(t, rec1.Header().Get("X-Ogem-Fallback"))

		// Second sync request sees ~60s wait (> 2s) and must fail over immediately to fallback.
		startSync := time.Now()
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"second"}]}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec2, req2)
		elapsedSync := time.Since(startSync)

		require.Equal(t, http.StatusOK, rec2.Code)
		assert.Less(t, elapsedSync, 500*time.Millisecond, "sync fallback should fail fast without sleeping")
		assert.Equal(t, "true", rec2.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", rec2.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", rec2.Header().Get("X-Ogem-Model"))

		// Streaming request also fails over immediately without blocking.
		startStream := time.Now()
		req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"third"}]}`))
		req3.Header.Set("Content-Type", "application/json")
		rec3 := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec3, req3)
		elapsedStream := time.Since(startStream)

		require.Equal(t, http.StatusOK, rec3.Code)
		assert.Less(t, elapsedStream, 500*time.Millisecond, "stream fallback should fail fast without sleeping")
		assert.Equal(t, "true", rec3.Header().Get("X-Ogem-Fallback"))
		assert.Equal(t, "claude-sonnet-5-5", rec3.Header().Get("X-Ogem-Requested-Model"))
		assert.Equal(t, "gpt-6.2-sol", rec3.Header().Get("X-Ogem-Model"))
	})
}

func TestRoutingSnapshot_ZeroLogSpamForUnconfiguredProviders(t *testing.T) {
	core, observed := observer.New(zapcore.WarnLevel)
	logger := zap.New(core).Sugar()

	sm, cleanup := state.NewMemoryManager(1 << 20)
	t.Cleanup(cleanup)

	providers := ogem.ProvidersStatus{
		"openai": {
			Regions: map[string]*ogem.RegionStatus{
				"openai": {
					Latency: 5 * time.Millisecond,
					Models: []*ogem.SupportedModel{
						{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 60000000},
					},
				},
			},
		},
	}
	for i := 0; i < 20; i++ {
		pName := fmt.Sprintf("unconfigured-provider-%02d", i)
		providers[pName] = &ogem.ProviderStatus{
			Regions: map[string]*ogem.RegionStatus{
				"us-east-1": {
					Latency: 5 * time.Millisecond,
					Models: []*ogem.SupportedModel{
						{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 60000000},
					},
				},
			},
		}
	}

	cfg := &config.Config{
		OgemApiKey:     "test-master",
		FileStorageDir: t.TempDir(),
		RetryInterval:  "1s",
		PingInterval:   "0",
		Providers:      providers,
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, logger)
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	ep := &scriptedFallbackEndpoint{
		providerName: "openai",
		regionName:   "openai",
		replyText:    "clean response",
	}
	proxy.mutex.Lock()
	proxy.endpoints = []provider.AiEndpoint{ep}
	proxy.rebuildRoutingSnapshotLocked()
	proxy.mutex.Unlock()

	// Clear any startup messages and verify zero warnings on hot-path routing and execution.
	observed.TakeAll()

	for i := 0; i < 25; i++ {
		eps, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "claude-sonnet-5-5", nil)
		require.NoError(t, err)
		require.Len(t, eps, 1)
		assert.Equal(t, "openai", eps[0].endpoint.Provider())

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		proxy.HandleChatCompletions(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		sReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
		sReq.Header.Set("Content-Type", "application/json")
		sRec := httptest.NewRecorder()
		proxy.HandleChatCompletions(sRec, sReq)
		require.Equal(t, http.StatusOK, sRec.Code)
	}

	logs := observed.All()
	for _, entry := range logs {
		assert.False(t, strings.Contains(entry.Message, "Failed to get endpoint"), "unexpected warning log: %s", entry.Message)
	}
	assert.Empty(t, logs, "expected zero warning logs during hot-path routing with 20 unconfigured providers")
}

func TestRoutingSnapshot_InvalidatedOnReload(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test-reload")

	sm, cleanup := state.NewMemoryManager(1 << 20)
	t.Cleanup(cleanup)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfgV1 := fmt.Sprintf(`
ogem_api_key: "test-master"
retry_interval: "1s"
ping_interval: "0"
file_storage_dir: %q
providers:
  openai:
    regions:
      openai:
        latency: 5ms
        models:
          - name: "model-alpha-v1"
            max_requests_per_minute: 60000000
`, dir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgV1), 0o600))

	loadedV1, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
	require.NoError(t, err)
	proxy, err := NewProxyServer(sm, cleanup, loadedV1, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)
	proxy.SetConfigPath(cfgPath)

	snapBefore := proxy.getRoutingSnapshot()
	require.NotNil(t, snapBefore)

	epsV1, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "model-alpha-v1", nil)
	require.NoError(t, err)
	require.Len(t, epsV1, 1)
	assert.Equal(t, "model-alpha-v1", epsV1[0].modelStatus.Name)

	epsMissing, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "model-beta-v2", nil)
	require.NoError(t, err)
	assert.Empty(t, epsMissing)

	// Rewrite config with model-beta-v2 replacing model-alpha-v1 and reload.
	cfgV2 := fmt.Sprintf(`
ogem_api_key: "test-master"
retry_interval: "1s"
ping_interval: "0"
file_storage_dir: %q
providers:
  openai:
    regions:
      openai:
        latency: 5ms
        models:
          - name: "model-beta-v2"
            max_requests_per_minute: 60000000
`, dir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgV2), 0o600))
	require.NoError(t, proxy.Reload(context.Background()))

	snapAfter := proxy.getRoutingSnapshot()
	require.NotNil(t, snapAfter)
	assert.NotSame(t, snapBefore, snapAfter, "Reload must swap in a new routingSnapshot")

	epsOld, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "model-alpha-v1", nil)
	require.NoError(t, err)
	assert.Empty(t, epsOld, "removed model must no longer be routable after Reload")

	epsNew, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "model-beta-v2", nil)
	require.NoError(t, err)
	require.Len(t, epsNew, 1, "new model must be immediately routable after Reload")
	assert.Equal(t, "model-beta-v2", epsNew[0].modelStatus.Name)
}

func TestRoutingSnapshot_DefaultRegionModelInheritance(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(1 << 20)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		OgemApiKey:     "test-master",
		FileStorageDir: t.TempDir(),
		RetryInterval:  "1s",
		PingInterval:   "0",
		Providers: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"default": {
						Models: []*ogem.SupportedModel{
							{Name: "gemini-3.8-flash", RateKey: "gemini-3.8-flash"},
							{Name: "gemini-3.5-flash-lite", RateKey: "gemini-3.5-flash-lite"},
						},
					},
					"global": {
						Latency: 5 * time.Millisecond,
						Models: []*ogem.SupportedModel{
							{Name: "claude-sonnet-5-5", RateKey: "claude-sonnet-5-5"},
						},
					},
					"us-central1": {
						Latency: 10 * time.Millisecond,
						Tags:    []string{"regional", "exclusive"},
					},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	globalEP := &scriptedFallbackEndpoint{providerName: "vertex", regionName: "global", replyText: "from-global"}
	regionalEP := &scriptedFallbackEndpoint{providerName: "vertex", regionName: "us-central1", replyText: "from-regional"}
	proxy.mutex.Lock()
	proxy.endpoints = []provider.AiEndpoint{globalEP, regionalEP}
	proxy.rebuildRoutingSnapshotLocked()
	proxy.mutex.Unlock()

	// Default untagged traffic for inherited default Gemini models routes to vertex/global.
	for _, model := range []string{"gemini-3.8-flash", "gemini-3.5-flash-lite"} {
		eps, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", model, nil)
		require.NoError(t, err)
		require.Len(t, eps, 1, "model %s should route to untagged vertex/global", model)
		assert.Equal(t, "vertex", eps[0].endpoint.Provider())
		assert.Equal(t, "global", eps[0].endpoint.Region())
	}

	// Region-specific Claude model in vertex/global routes to vertex/global.
	claudeEPs, err := proxy.sortedEndpointsWithContext(context.Background(), "", "", "claude-sonnet-5-5", nil)
	require.NoError(t, err)
	require.Len(t, claudeEPs, 1)
	assert.Equal(t, "global", claudeEPs[0].endpoint.Region())

	// Explicit regional tag routes inherited default Gemini model to vertex/us-central1.
	regionalCtx := routing.WithRequestTags(context.Background(), []string{"regional"})
	regEPs, err := proxy.sortedEndpointsWithContext(regionalCtx, "", "", "gemini-3.8-flash", nil)
	require.NoError(t, err)
	require.Len(t, regEPs, 1)
	assert.Equal(t, "us-central1", regEPs[0].endpoint.Region())
}
