package server

import (
	"context"
	"errors"
	"fmt"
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

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/state"
)

type embedMockEndpoint struct {
	providerName string
	regionName   string

	mu            sync.Mutex
	seenReqs      []*openai.ChatCompletionRequest
	chatFn        func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn      func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	shutdownCount atomic.Int32
}

func (m *embedMockEndpoint) Provider() string { return m.providerName }
func (m *embedMockEndpoint) Region() string   { return m.regionName }
func (m *embedMockEndpoint) Ping(context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *embedMockEndpoint) Shutdown() error {
	m.shutdownCount.Add(1)
	return nil
}

func (m *embedMockEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if req != nil {
		cp := *req
		m.mu.Lock()
		m.seenReqs = append(m.seenReqs, &cp)
		m.mu.Unlock()
	}
	if m.chatFn != nil {
		return m.chatFn(ctx, req)
	}
	msg := fmt.Sprintf("inproc-%s-%s-%s", strings.TrimSpace(m.providerName), strings.TrimSpace(m.regionName), req.Model)
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-embed-" + strings.TrimSpace(m.regionName),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &msg},
				},
				FinishReason: "stop",
			},
		},
		Usage: openai.Usage{
			PromptTokens:     12,
			CompletionTokens: 8,
			TotalTokens:      20,
		},
	}, nil
}

func (m *embedMockEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if req != nil {
		cp := *req
		m.mu.Lock()
		m.seenReqs = append(m.seenReqs, &cp)
		m.mu.Unlock()
	}
	if m.streamFn != nil {
		return m.streamFn(ctx, req)
	}
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	p1, p2 := "hello ", "world"
	finish := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-stream-embed",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{
			{Index: 0, Delta: openai.MessageDelta{Content: &p1}},
		},
	}
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-stream-embed",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{
			{Index: 0, Delta: openai.MessageDelta{Content: &p2}, FinishReason: &finish},
		},
		Usage: &openai.Usage{PromptTokens: 6, CompletionTokens: 4, TotalTokens: 10},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (m *embedMockEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *embedMockEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *embedMockEndpoint) lastReq() *openai.ChatCompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.seenReqs) == 0 {
		return nil
	}
	return m.seenReqs[len(m.seenReqs)-1]
}

// nonComparableEndpoint is a value-type AiEndpoint containing a func field to ensure
// endpoint identity checks never panic on non-comparable dynamic types.
type nonComparableEndpoint struct {
	providerName string
	regionName   string
	onShutdown   func()
}

func (e nonComparableEndpoint) Provider() string { return e.providerName }
func (e nonComparableEndpoint) Region() string   { return e.regionName }
func (e nonComparableEndpoint) Ping(context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (e nonComparableEndpoint) Shutdown() error {
	if e.onShutdown != nil {
		e.onShutdown()
	}
	return nil
}
func (e nonComparableEndpoint) GenerateChatCompletion(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) GenerateChatCompletionStream(context.Context, *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return closedErrorStream(fmt.Errorf("not implemented"))
}
func (e nonComparableEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e nonComparableEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

func newEmbedTestProxy(t *testing.T, cfg *config.Config) *ModelProxy {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(2 << 20)
	t.Cleanup(cleanup)

	if cfg == nil {
		cfg = &config.Config{}
	}
	if cfg.FileStorageDir == "" {
		cfg.FileStorageDir = t.TempDir()
	}
	if cfg.RetryInterval == "" {
		cfg.RetryInterval = "1m"
	}
	if cfg.PingInterval == "" {
		cfg.PingInterval = "0"
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)
	return proxy
}

func makeUserChatReq(model, content string) *openai.ChatCompletionRequest {
	msg := content
	return &openai.ChatCompletionRequest{
		Model: model,
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &msg},
			},
		},
	}
}

func TestRegisterEndpoint_ValidationAndLifecycle(t *testing.T) {
	t.Run("fail-closed validation errors", func(t *testing.T) {
		var nilProxy *ModelProxy
		ep := &embedMockEndpoint{providerName: "inproc", regionName: "local"}

		require.ErrorContains(t, nilProxy.RegisterEndpoint(ep, "m1"), "nil")

		proxy := newEmbedTestProxy(t, nil)
		require.ErrorContains(t, proxy.RegisterEndpoint(nil, "m1"), "endpoint")
		require.ErrorContains(t, proxy.RegisterEndpoint(&embedMockEndpoint{providerName: "", regionName: "local"}, "m1"), "provider")
		require.ErrorContains(t, proxy.RegisterEndpoint(&embedMockEndpoint{providerName: "   ", regionName: "local"}, "m1"), "provider")
		require.ErrorContains(t, proxy.RegisterEndpoint(&embedMockEndpoint{providerName: "inproc", regionName: ""}, "m1"), "region")
		require.ErrorContains(t, proxy.RegisterEndpoint(&embedMockEndpoint{providerName: "inproc", regionName: " \t "}, "m1"), "region")
	})

	t.Run("register, normalize whitespace, deduplicate models, and replace cleanly", func(t *testing.T) {
		proxy := newEmbedTestProxy(t, nil)

		// Also cover nil endpointStatus defensive initialization.
		proxy.mutex.Lock()
		proxy.endpointStatus = nil
		proxy.pingUnhealthy["inproc/local"] = true
		proxy.mutex.Unlock()
		if ct := proxy.CooldownTracker(); ct != nil {
			ct.RecordAccountFailure(context.Background(), "inproc", "local", "local", time.Minute, "test")
		}

		ep1 := &embedMockEndpoint{providerName: "  inproc  ", regionName: " local "}
		require.NoError(t, proxy.RegisterEndpoint(ep1, " model-a ", "", "  ", "model-a", "model-b"))
		assert.Equal(t, 1, proxy.Stats().EndpointCount)

		// Direct call works despite whitespace-padded Provider()/Region() on ep1.
		resp1, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("model-a", "hi"))
		require.NoError(t, err)
		require.NotNil(t, resp1)
		assert.Equal(t, "inproc-inproc-local-model-a", *resp1.Choices[0].Message.Content.String)

		// Re-registering the SAME endpoint adds new models without shutting itself down or duplicating.
		require.NoError(t, proxy.RegisterEndpoint(ep1, "model-b", "model-c"))
		assert.Equal(t, int32(0), ep1.shutdownCount.Load())
		assert.Equal(t, 1, proxy.Stats().EndpointCount)

		// Replacing (inproc, local) with ep2 retires ep1 cleanly and routes traffic to ep2.
		ep2 := &embedMockEndpoint{providerName: "inproc", regionName: "local"}
		require.NoError(t, proxy.RegisterEndpoint(ep2, "model-a"))
		assert.Equal(t, int32(1), ep1.shutdownCount.Load(), "replaced endpoint should be shut down")
		assert.Equal(t, int32(0), ep2.shutdownCount.Load())
		assert.Equal(t, 1, proxy.Stats().EndpointCount)

		proxy.mutex.RLock()
		models := proxy.endpointStatus["inproc"].Regions["local"].Models
		proxy.mutex.RUnlock()
		names := make([]string, 0, len(models))
		for _, m := range models {
			names = append(names, m.Name)
		}
		assert.Equal(t, []string{"model-a", "model-b", "model-c"}, names)

		resp2, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("model-a", "hi2"))
		require.NoError(t, err)
		require.NotNil(t, resp2)
		assert.NotNil(t, ep2.lastReq())

		// Re-registering with zero models preserves existing models cleanly.
		require.NoError(t, proxy.RegisterEndpoint(ep2))
		assert.Equal(t, 1, proxy.Stats().EndpointCount)
	})

	t.Run("attaches image downloader and handles non-comparable value endpoints", func(t *testing.T) {
		proxy := newEmbedTestProxy(t, nil)

		// Register a real *claude.Endpoint to exercise attachImageDownloader path.
		claudeEP, err := claude.NewEndpoint(testDummyKey("claude-embed"))
		require.NoError(t, err)
		require.NoError(t, proxy.RegisterEndpoint(claudeEP, "claude-embed-test"))
		assert.Equal(t, 1, proxy.Stats().EndpointCount)

		// Register and replace non-comparable value-type endpoints without panicking.
		var shutdown1 atomic.Int32
		nc1 := nonComparableEndpoint{
			providerName: "valprov",
			regionName:   "valreg",
			onShutdown:   func() { shutdown1.Add(1) },
		}
		nc2 := nonComparableEndpoint{
			providerName: "valprov",
			regionName:   "valreg",
			onShutdown:   func() {},
		}
		require.NoError(t, proxy.RegisterEndpoint(nc1, "val-model"))
		require.NoError(t, proxy.RegisterEndpoint(nc2, "val-model"))
		assert.Equal(t, int32(1), shutdown1.Load())
		assert.False(t, sameEndpoint(nil, nc1))
		assert.True(t, sameEndpoint(nil, nil))
	})
}

func TestRegisterEndpoint_PreservedAcrossReloadAndClosedOnShutdown(t *testing.T) {
	t.Run("custom endpoint survives Reload without shutdown and closes on Shutdown", func(t *testing.T) {
		t.Setenv("OLLAMA_BASE_URL", "http://127.0.0.1:11434/v1")
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		initialYAML := `
retry_interval: 1m
ping_interval: "0"
providers:
  ollama:
    regions:
      ollama:
        models:
          - name: qwen-local
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(initialYAML), 0o600))

		cfg, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
		require.NoError(t, err)
		cfg.FileStorageDir = t.TempDir()

		sm, cleanup := state.NewMemoryManager(2 << 20)
		defer cleanup()

		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		proxy.SetConfigPath(cfgPath)

		customEP := &embedMockEndpoint{providerName: "inproc", regionName: "local"}
		require.NoError(t, proxy.RegisterEndpoint(customEP, "my-embed-model"))
		assert.Equal(t, 2, proxy.Stats().EndpointCount)

		// Verify pre-reload call routes to custom endpoint.
		respBefore, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("my-embed-model", "before"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-inproc-local-my-embed-model", *respBefore.Choices[0].Message.Content.String)

		// Update config on disk with an alias pointing at the custom model, then Reload.
		updatedYAML := `
retry_interval: 1m
ping_interval: "0"
model_aliases:
  embed-fast: my-embed-model
providers:
  ollama:
    regions:
      ollama:
        models:
          - name: qwen-local
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(updatedYAML), 0o600))
		require.NoError(t, proxy.Reload(context.Background()))

		// Custom endpoint MUST NOT have been shut down during Reload.
		assert.Equal(t, int32(0), customEP.shutdownCount.Load())
		assert.Equal(t, 2, proxy.Stats().EndpointCount)

		// Post-reload call via reloaded alias hits the preserved custom endpoint.
		respAfter, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("embed-fast", "after"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-inproc-local-my-embed-model", *respAfter.Choices[0].Message.Content.String)

		// Final Shutdown closes the custom endpoint cleanly (idempotently once).
		proxy.Shutdown()
		assert.Equal(t, int32(1), customEP.shutdownCount.Load())
		proxy.Shutdown()
		assert.Equal(t, int32(1), customEP.shutdownCount.Load())
	})

	t.Run("custom endpoint overrides config provider on Reload and supports custom-only config", func(t *testing.T) {
		t.Setenv("OLLAMA_BASE_URL", "http://127.0.0.1:11434/v1")
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		overrideYAML := `
retry_interval: 1m
ping_interval: "0"
providers:
  ollama:
    regions:
      ollama:
        models:
          - name: config-ollama-model
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(overrideYAML), 0o600))

		proxy := newEmbedTestProxy(t, nil)
		proxy.SetConfigPath(cfgPath)

		overrideEP := &embedMockEndpoint{providerName: "ollama", regionName: "ollama"}
		require.NoError(t, proxy.RegisterEndpoint(overrideEP, "custom-ollama-model"))

		// Reload builds a config ollama endpoint, which must be replaced & retired by overrideEP.
		require.NoError(t, proxy.Reload(context.Background()))
		assert.Equal(t, int32(0), overrideEP.shutdownCount.Load())
		assert.Equal(t, 1, proxy.Stats().EndpointCount)

		// Both config-declared and custom-registered models route to overrideEP.
		resp1, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("config-ollama-model", "hi"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-ollama-ollama-config-ollama-model", *resp1.Choices[0].Message.Content.String)

		resp2, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("custom-ollama-model", "hi"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-ollama-ollama-custom-ollama-model", *resp2.Choices[0].Message.Content.String)

		// Reload with config declaring ONLY a custom in-process provider succeeds via hasCustomEndpointForStatus.
		customOnlyEP := &embedMockEndpoint{providerName: "my_inproc_only", regionName: "mem"}
		require.NoError(t, proxy.RegisterEndpoint(customOnlyEP, "mem-model"))
		customOnlyYAML := `
retry_interval: 1m
ping_interval: "0"
providers:
  my_inproc_only:
    regions:
      mem:
        models:
          - name: mem-model
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(customOnlyYAML), 0o600))
		require.NoError(t, proxy.Reload(context.Background()))
		assert.Equal(t, int32(0), customOnlyEP.shutdownCount.Load())

		// Reload with a broken non-custom provider STILL fails closed and leaves custom endpoints untouched.
		brokenYAML := `
retry_interval: 1m
ping_interval: "0"
providers:
  unknown_broken_provider:
    regions:
      nowhere:
        models:
          - name: nope
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(brokenYAML), 0o600))
		require.Error(t, proxy.Reload(context.Background()))
		assert.Equal(t, int32(0), customOnlyEP.shutdownCount.Load())
		assert.Equal(t, int32(0), overrideEP.shutdownCount.Load())
	})
}

func TestChatCompletion_InProcessPipeline(t *testing.T) {
	t.Run("error paths: nil proxy, nil req, empty messages, missing model, unknown model", func(t *testing.T) {
		var nilProxy *ModelProxy
		_, err := nilProxy.ChatCompletion(context.Background(), makeUserChatReq("m1", "hi"))
		require.Error(t, err)

		proxy := newEmbedTestProxy(t, nil)

		_, err = proxy.ChatCompletion(context.Background(), nil)
		var badReq BadRequestError
		require.ErrorAs(t, err, &badReq)

		_, err = proxy.ChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "m1"})
		require.ErrorAs(t, err, &badReq)

		_, err = proxy.ChatCompletion(context.Background(), makeUserChatReq("   ", "hi"))
		require.ErrorAs(t, err, &badReq)

		_, err = proxy.ChatCompletion(context.Background(), makeUserChatReq("nonexistent-model", "hi"))
		var unavail UnavailableError
		require.ErrorAs(t, err, &unavail)
	})

	t.Run("alias, @preset/<slug>, :nitro variant, fallback chain, and nil ctx", func(t *testing.T) {
		temp := float32(0.25)
		cfg := &config.Config{
			ModelAliases: map[string]string{
				"fast-alias": "primary-model",
			},
			Presets: map[string]*config.PresetConfig{
				"concise": {
					Model:        "primary-model",
					SystemPrompt: "Be concise.",
					Temperature:  &temp,
				},
			},
			FallbackModels: map[string][]string{
				"flaky-model": {"backup-model"},
			},
		}
		proxy := newEmbedTestProxy(t, cfg)

		primaryEP := &embedMockEndpoint{providerName: "inproc-primary", regionName: "us-east"}
		slowEP := &embedMockEndpoint{providerName: "inproc-slow", regionName: "eu-west"}
		fastEP := &embedMockEndpoint{providerName: "inproc-fast", regionName: "us-west"}
		flakyEP := &embedMockEndpoint{
			providerName: "inproc-flaky",
			regionName:   "local",
			chatFn: func(context.Context, *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				return nil, &provider.HTTPStatusError{StatusCode: 503, Message: "upstream overloaded"}
			},
		}
		backupEP := &embedMockEndpoint{providerName: "inproc-backup", regionName: "local"}

		require.NoError(t, proxy.RegisterEndpoint(primaryEP, "primary-model"))
		require.NoError(t, proxy.RegisterEndpoint(slowEP, "nitro-model"))
		require.NoError(t, proxy.RegisterEndpoint(fastEP, "nitro-model"))
		require.NoError(t, proxy.RegisterEndpoint(flakyEP, "flaky-model"))
		require.NoError(t, proxy.RegisterEndpoint(backupEP, "backup-model"))

		// Seed throughput metrics so :nitro decisively picks fastEP over slowEP.
		proxy.router.RecordOutputTokens("inproc-slow", "eu-west", 20, time.Second)  // 20 tok/s
		proxy.router.RecordOutputTokens("inproc-fast", "us-west", 250, time.Second) // 250 tok/s

		// 1. Nil context defaults cleanly to context.Background() + alias resolution.
		//nolint:staticcheck // intentionally testing nil context fallback behavior
		aliasResp, err := proxy.ChatCompletion(nil, makeUserChatReq("fast-alias", "hello"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-inproc-primary-us-east-primary-model", *aliasResp.Choices[0].Message.Content.String)

		// 2. @preset/<slug> resolution injects system prompt & temperature.
		presetResp, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("@preset/concise", "summarize"))
		require.NoError(t, err)
		assert.Equal(t, "primary-model", presetResp.Model)
		seenPresetReq := primaryEP.lastReq()
		require.NotNil(t, seenPresetReq)
		require.Len(t, seenPresetReq.Messages, 2)
		assert.Equal(t, "system", seenPresetReq.Messages[0].Role)
		assert.Equal(t, "Be concise.", *seenPresetReq.Messages[0].Content.String)
		require.NotNil(t, seenPresetReq.Temperature)
		assert.InDelta(t, 0.25, float64(*seenPresetReq.Temperature), 1e-6)

		// 3. :nitro variant routes to highest-throughput custom endpoint.
		nitroResp, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("nitro-model:nitro", "speed"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-inproc-fast-us-west-nitro-model", *nitroResp.Choices[0].Message.Content.String)

		// 4. Fallback chain fails over seamlessly from flakyEP -> backupEP.
		fbResp, err := proxy.ChatCompletion(context.Background(), makeUserChatReq("flaky-model", "fallback"))
		require.NoError(t, err)
		assert.Equal(t, "inproc-inproc-backup-local-backup-model", *fbResp.Choices[0].Message.Content.String)
	})
}

func TestChatCompletionStream_InProcessPipeline(t *testing.T) {
	t.Run("validation and pre-commit errors", func(t *testing.T) {
		var nilProxy *ModelProxy
		chunks, errs := nilProxy.ChatCompletionStream(context.Background(), makeUserChatReq("m1", "hi"))
		_, ok := <-chunks
		assert.False(t, ok)
		require.Error(t, <-errs)

		proxy := newEmbedTestProxy(t, nil)
		chunks, errs = proxy.ChatCompletionStream(context.Background(), nil)
		_, ok = <-chunks
		assert.False(t, ok)
		var badReq BadRequestError
		require.ErrorAs(t, <-errs, &badReq)

		chunks, errs = proxy.ChatCompletionStream(context.Background(), makeUserChatReq("", "hi"))
		_, ok = <-chunks
		assert.False(t, ok)
		require.ErrorAs(t, <-errs, &badReq)

		// Pre-commit upstream failure propagates error cleanly.
		failEP := &embedMockEndpoint{
			providerName: "inproc-fail",
			regionName:   "local",
			streamFn: func(context.Context, *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				ch := make(chan *openai.ChatCompletionStreamResponse)
				errCh := make(chan error, 1)
				errCh <- &provider.HTTPStatusError{StatusCode: 500, Message: "boom"}
				close(ch)
				close(errCh)
				return ch, errCh
			},
		}
		require.NoError(t, proxy.RegisterEndpoint(failEP, "stream-fail"))
		chunks, errs = proxy.ChatCompletionStream(context.Background(), makeUserChatReq("stream-fail", "hi"))
		var gotChunks int
		for range chunks {
			gotChunks++
		}
		assert.Equal(t, 0, gotChunks)
		require.Error(t, <-errs)
	})

	t.Run("multi-chunk delivery and nil ctx default", func(t *testing.T) {
		proxy := newEmbedTestProxy(t, nil)
		ep := &embedMockEndpoint{providerName: "inproc-stream", regionName: "local"}
		require.NoError(t, proxy.RegisterEndpoint(ep, "stream-ok"))

		//nolint:staticcheck // intentionally testing nil context fallback behavior
		chunkCh, errCh := proxy.ChatCompletionStream(nil, makeUserChatReq("stream-ok", "greet"))
		var text strings.Builder
		var chunkCount int
		for chunk := range chunkCh {
			chunkCount++
			if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
				text.WriteString(*chunk.Choices[0].Delta.Content)
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, 2, chunkCount)
		assert.Equal(t, "hello world", text.String())
		assert.GreaterOrEqual(t, proxy.Stats().TotalTokens, int64(10))
	})

	t.Run("mid-stream error propagation delivers emitted chunks plus single error", func(t *testing.T) {
		proxy := newEmbedTestProxy(t, nil)
		ep := &embedMockEndpoint{
			providerName: "inproc-miderr",
			regionName:   "local",
			streamFn: func(context.Context, *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				ch := make(chan *openai.ChatCompletionStreamResponse)
				errCh := make(chan error, 1)
				go func() {
					defer close(errCh)
					defer close(ch)
					part1, part2 := "chunk-1 ", "chunk-2"
					ch <- &openai.ChatCompletionStreamResponse{
						Id:      "cmpl-mid",
						Object:  "chat.completion.chunk",
						Model:   "stream-miderr",
						Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &part1}}},
					}
					ch <- &openai.ChatCompletionStreamResponse{
						Id:      "cmpl-mid",
						Object:  "chat.completion.chunk",
						Model:   "stream-miderr",
						Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &part2}}},
					}
					errCh <- provider.ErrStreamTruncated
				}()
				return ch, errCh
			},
		}
		require.NoError(t, proxy.RegisterEndpoint(ep, "stream-miderr"))

		chunkCh, errCh := proxy.ChatCompletionStream(context.Background(), makeUserChatReq("stream-miderr", "go"))
		var text strings.Builder
		for chunk := range chunkCh {
			if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
				text.WriteString(*chunk.Choices[0].Delta.Content)
			}
		}
		var streamErrs []error
		for err := range errCh {
			if err != nil {
				streamErrs = append(streamErrs, err)
			}
		}
		assert.Equal(t, "chunk-1 chunk-2", text.String())
		require.Len(t, streamErrs, 1)
		assert.True(t, errors.Is(streamErrs[0], provider.ErrStreamTruncated))
	})

	t.Run("mid-stream ctx cancellation with abandoned receiver leaks zero goroutines", func(t *testing.T) {
		proxy := newEmbedTestProxy(t, nil)
		upstreamDone := make(chan struct{})
		ep := &embedMockEndpoint{
			providerName: "inproc-cancel",
			regionName:   "local",
			streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				ch := make(chan *openai.ChatCompletionStreamResponse)
				errCh := make(chan error, 1)
				go func() {
					defer close(upstreamDone)
					defer close(errCh)
					defer close(ch)
					for i := 0; i < 1000; i++ {
						tok := fmt.Sprintf("tok-%d ", i)
						chunk := &openai.ChatCompletionStreamResponse{
							Id:      "cmpl-cancel",
							Object:  "chat.completion.chunk",
							Model:   req.Model,
							Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &tok}}},
						}
						select {
						case ch <- chunk:
						case <-ctx.Done():
							return
						}
					}
				}()
				return ch, errCh
			},
		}
		require.NoError(t, proxy.RegisterEndpoint(ep, "stream-cancel"))

		baselineGoroutines := runtime.NumGoroutine()
		ctx, cancel := context.WithCancel(context.Background())

		chunkCh, errCh := proxy.ChatCompletionStream(ctx, makeUserChatReq("stream-cancel", "stream forever"))

		// Consume only the first chunk, then cancel and abandon chunkCh completely.
		first, ok := <-chunkCh
		require.True(t, ok)
		require.NotNil(t, first)
		cancel()

		// Both upstream goroutine and ChatCompletionStream goroutine (signaled via errCh closure) must exit promptly.
		select {
		case <-upstreamDone:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream streaming goroutine leaked after ctx cancellation")
		}

		var gotErr error
		errClosed := false
		deadline := time.After(3 * time.Second)
		for !errClosed {
			select {
			case e, ok := <-errCh:
				if !ok {
					errClosed = true
				} else if e != nil {
					gotErr = e
				}
			case <-deadline:
				t.Fatal("ChatCompletionStream goroutine leaked after abandoning chunkCh")
			}
		}
		require.Error(t, gotErr)

		// Verify goroutine count settles back to baseline.
		assert.Eventually(t, func() bool {
			return runtime.NumGoroutine() <= baselineGoroutines+2
		}, 2*time.Second, 20*time.Millisecond)
	})

	t.Run("channelStreamSink respects canceled ctx on WriteStart and WriteChunk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		chunkCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		sink := &channelStreamSink{ctx: ctx, chunkCh: chunkCh, errCh: errCh}

		assert.ErrorIs(t, sink.WriteStart(executionMeta{}), context.Canceled)
		assert.ErrorIs(t, sink.WriteChunk(&openai.ChatCompletionStreamResponse{}), context.Canceled)
		sink.WriteMidStreamError(nil)
		sink.WriteMidStreamError(errors.New("first"))
		sink.WriteMidStreamError(errors.New("duplicate-ignored"))
		assert.EqualError(t, <-errCh, "first")
		select {
		case extra := <-errCh:
			t.Fatalf("unexpected duplicate error: %v", extra)
		default:
		}
	})
}
