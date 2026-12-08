package server

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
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
	"github.com/yanolja/ogem/state"
)

type mockChatEndpoint struct {
	mu    sync.Mutex
	calls int
}

func (m *mockChatEndpoint) Provider() string { return "openai" }
func (m *mockChatEndpoint) Region() string   { return "openai" }
func (m *mockChatEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *mockChatEndpoint) Shutdown() error { return nil }
func (m *mockChatEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	content := fmt.Sprintf("reply-%d", m.calls)
	return &openai.ChatCompletionResponse{
		Id:     fmt.Sprintf("chatcmpl-%d", m.calls),
		Object: "chat.completion",
		Model:  req.Model,
		Choices: []openai.Choice{
			{
				Index:        0,
				FinishReason: "stop",
				Message: openai.Message{
					Role: "assistant",
					Content: &openai.MessageContent{
						String: &content,
					},
				},
			},
		},
		Usage: openai.Usage{
			PromptTokens:     5,
			CompletionTokens: 5,
			TotalTokens:      10,
		},
	}, nil
}
func (m *mockChatEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return nil, nil
}
func (m *mockChatEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, nil
}
func (m *mockChatEndpoint) CreateFineTuningJob(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, nil
}
func (m *mockChatEndpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, nil
}
func (m *mockChatEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, nil
}
func (m *mockChatEndpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, nil
}

func TestGenerateCacheKey_TenantIsolation(t *testing.T) {
	prompt := "Tell me a secret"
	zero := float32(0)
	req := &openai.ChatCompletionRequest{
		Model:       "gpt-6.2-sol",
		Temperature: &zero,
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: &prompt,
				},
			},
		},
	}

	ctxA := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "vk-tenant-a"}))
	ctxB := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "vk-tenant-b"}))
	ctxMaster := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	ctxAnon := auth.WithIdentity(context.Background(), auth.AnonymousIdentity())

	keyA1, err := generateCacheKey(ctxA, req)
	require.NoError(t, err)
	keyA2, err := generateCacheKey(ctxA, req)
	require.NoError(t, err)
	keyB, err := generateCacheKey(ctxB, req)
	require.NoError(t, err)
	keyMaster, err := generateCacheKey(ctxMaster, req)
	require.NoError(t, err)
	keyAnon, err := generateCacheKey(ctxAnon, req)
	require.NoError(t, err)

	// Same virtual key gets deterministic hit
	assert.Equal(t, keyA1, keyA2)
	assert.True(t, strings.HasPrefix(keyA1, "ogem:cache:vk:vk-tenant-a:"))
	assert.True(t, strings.HasPrefix(keyB, "ogem:cache:vk:vk-tenant-b:"))
	assert.True(t, strings.HasPrefix(keyMaster, "ogem:cache:master:"))
	assert.True(t, strings.HasPrefix(keyAnon, "ogem:cache:anon:"))

	// Distinct tenants/roles never share cache keys
	assert.NotEqual(t, keyA1, keyB)
	assert.NotEqual(t, keyA1, keyMaster)
	assert.NotEqual(t, keyA1, keyAnon)
	assert.NotEqual(t, keyB, keyMaster)
	assert.NotEqual(t, keyB, keyAnon)
	assert.NotEqual(t, keyMaster, keyAnon)
}

func TestChatResponseCache_CrossTenantIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	stateManager, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	vkm := auth.NewMemoryManager()
	keyA, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	keyB, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	mockEP := &mockChatEndpoint{}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{mockEP},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
		},
		config:       &config.Config{EnableCache: true},
		stateManager: stateManager,
		cleanup:      cleanup,
		logger:       logger,
		authManager:  vkm,
	}

	makeReq := func() *openai.ChatCompletionRequest {
		prompt := "deterministic prompt"
		zero := float32(0)
		return &openai.ChatCompletionRequest{
			Model:       "gpt-6.2-sol",
			Temperature: &zero,
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						String: &prompt,
					},
				},
			},
		}
	}

	ctxA := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(keyA))
	ctxB := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(keyB))
	ctxMaster := auth.WithIdentity(context.Background(), auth.MasterIdentity())

	// 1. Tenant A misses cache -> calls upstream (1)
	respA1, err := proxy.generateChatCompletion(ctxA, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-1", *respA1.Choices[0].Message.Content.String)
	assert.Equal(t, 1, mockEP.calls)

	// 2. Tenant A repeats identical request -> deterministic cache hit (still 1)
	respA2, err := proxy.generateChatCompletion(ctxA, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-1", *respA2.Choices[0].Message.Content.String)
	assert.Equal(t, 1, mockEP.calls)

	// 3. Tenant B sends identical request -> must NOT see Tenant A's cached response (calls upstream -> 2)
	respB1, err := proxy.generateChatCompletion(ctxB, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-2", *respB1.Choices[0].Message.Content.String)
	assert.Equal(t, 2, mockEP.calls)

	// 4. Tenant B repeats identical request -> deterministic cache hit for Tenant B (still 2)
	respB2, err := proxy.generateChatCompletion(ctxB, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-2", *respB2.Choices[0].Message.Content.String)
	assert.Equal(t, 2, mockEP.calls)

	// 5. Master sends identical request -> isolated from virtual keys (calls upstream -> 3)
	respM1, err := proxy.generateChatCompletion(ctxMaster, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-3", *respM1.Choices[0].Message.Content.String)
	assert.Equal(t, 3, mockEP.calls)

	// 6. Master repeats identical request -> cache hit (still 3)
	respM2, err := proxy.generateChatCompletion(ctxMaster, makeReq(), false)
	require.NoError(t, err)
	require.Equal(t, "reply-3", *respM2.Choices[0].Message.Content.String)
	assert.Equal(t, 3, mockEP.calls)
}

func TestClampInt32(t *testing.T) {
	assert.Equal(t, int32(math.MinInt32), clampInt32(math.MinInt64))
	assert.Equal(t, int32(math.MinInt32), clampInt32(int64(math.MinInt32)-1))
	assert.Equal(t, int32(math.MinInt32), clampInt32(math.MinInt32))
	assert.Equal(t, int32(0), clampInt32(0))
	assert.Equal(t, int32(42), clampInt32(42))
	assert.Equal(t, int32(math.MaxInt32), clampInt32(math.MaxInt32))
	assert.Equal(t, int32(math.MaxInt32), clampInt32(int64(math.MaxInt32)+1))
	assert.Equal(t, int32(math.MaxInt32), clampInt32(math.MaxInt64))
}
