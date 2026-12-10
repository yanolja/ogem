package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/admin"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/state"
)

type oneClickMockEndpoint struct {
	providerName string
	regionName   string
	zdr          bool

	mu          sync.Mutex
	seenReqs    []*openai.ChatCompletionRequest
	chatFn      func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn    func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	pingLatency time.Duration
	pingErr     error
}

func (m *oneClickMockEndpoint) Provider() string { return m.providerName }
func (m *oneClickMockEndpoint) Region() string   { return m.regionName }
func (m *oneClickMockEndpoint) ZeroDataRetention() bool {
	return m.zdr
}
func (m *oneClickMockEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	return m.pingLatency, m.pingErr
}
func (m *oneClickMockEndpoint) Shutdown() error { return nil }

func (m *oneClickMockEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if req != nil {
		cp := *req
		m.mu.Lock()
		m.seenReqs = append(m.seenReqs, &cp)
		m.mu.Unlock()
	}
	if m.chatFn != nil {
		return m.chatFn(ctx, req)
	}
	msg := fmt.Sprintf("reply-from-%s-%s", m.providerName, m.regionName)
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-" + m.regionName,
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
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		},
	}, nil
}

func (m *oneClickMockEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if req != nil {
		cp := *req
		m.mu.Lock()
		m.seenReqs = append(m.seenReqs, &cp)
		m.mu.Unlock()
	}
	if m.streamFn != nil {
		return m.streamFn(ctx, req)
	}
	ch := make(chan *openai.ChatCompletionStreamResponse, 1)
	errCh := make(chan error, 1)
	txt := "stream-" + req.Model
	finish := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-stream-1",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{
			{
				Index:        0,
				Delta:        openai.MessageDelta{Content: &txt},
				FinishReason: &finish,
			},
		},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (m *oneClickMockEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *oneClickMockEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *oneClickMockEndpoint) lastReq() *openai.ChatCompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.seenReqs) == 0 {
		return nil
	}
	return m.seenReqs[len(m.seenReqs)-1]
}

func (m *oneClickMockEndpoint) reqCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.seenReqs)
}

func newOneClickTestProxy(t *testing.T, cfg *config.Config, endpoints []provider.AiEndpoint) *ModelProxy {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(2 << 20)
	t.Cleanup(cleanup)

	if cfg.FileStorageDir == "" {
		cfg.FileStorageDir = t.TempDir()
	}
	if cfg.RetryInterval == "" {
		cfg.RetryInterval = "1m"
	}
	if cfg.PingInterval == "" {
		cfg.PingInterval = "0"
	}
	var authMgr auth.Manager
	if cfg.EnableVirtualKeys {
		authMgr = auth.NewMemoryManager()
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, authMgr, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	if len(endpoints) > 0 {
		proxy.mutex.Lock()
		proxy.endpoints = endpoints
		proxy.mutex.Unlock()
	}
	return proxy
}

func TestNativeMultiAccountPools_BuildRoundRobinFailoverAndAdminWiring(t *testing.T) {
	t.Run("buildEndpoints spawns N per-account endpoints for native API-key providers and tracks ProviderSummaries + AccountStatuses", func(t *testing.T) {
		cfg := &config.Config{
			FileStorageDir:   t.TempDir(),
			RetryInterval:    "1m",
			PingInterval:     "0",
			MasterApiKey:     testDummyKey("master"),
			OgemApiKey:       testDummyKey("client"),
			OpenAiApiKey:     testDummyKey("openai-1"),
			AzureBaseUrl:     "https://my-az.openai.azure.com",
			WatsonxProjectID: "wx-proj",
			ProviderBaseURLs: map[string]string{
				"ollama": "http://127.0.0.1:11434/v1",
			},
			ProviderAPIKeys: map[string][]string{
				"openai":      {testDummyKey("openai-1"), testDummyKey("openai-2"), testDummyKey("openai-1")}, // duplicates collapsed -> 2
				"claude":      {testDummyKey("claude-1"), testDummyKey("claude-2")},
				"studio":      {testDummyKey("studio-1"), testDummyKey("studio-2")},
				"cohere":      {testDummyKey("cohere-1"), testDummyKey("cohere-2")},
				"groq":        {testDummyKey("groq-1"), testDummyKey("groq-2")},
				"mistral":     {testDummyKey("mistral-1"), testDummyKey("mistral-2")},
				"xai":         {testDummyKey("xai-1"), testDummyKey("xai-2")},
				"openrouter":  {testDummyKey("openrouter-1"), testDummyKey("openrouter-2")},
				"huggingface": {testDummyKey("hf-1"), testDummyKey("hf-2")},
				"elevenlabs":  {testDummyKey("el-1"), testDummyKey("el-2")},
				"deepgram":    {testDummyKey("dg-1"), testDummyKey("dg-2")},
				"bfl":         {testDummyKey("bfl-1"), testDummyKey("bfl-2")},
				"azure":       {testDummyKey("az-1"), testDummyKey("az-2")},
				"watsonx":     {testDummyKey("wx-1"), testDummyKey("wx-2")},
				"deepseek":    {testDummyKey("ds-1"), testDummyKey("ds-2")},
			},
			Providers: ogem.ProvidersStatus{
				"openai":      {Regions: map[string]*ogem.RegionStatus{"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}}}},
				"claude":      {Regions: map[string]*ogem.RegionStatus{"claude": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5"}}}}},
				"studio":      {Regions: map[string]*ogem.RegionStatus{"studio": {Models: []*ogem.SupportedModel{{Name: "gemini-4-carbon"}}}}},
				"cohere":      {Regions: map[string]*ogem.RegionStatus{"cohere": {Models: []*ogem.SupportedModel{{Name: "command-a-plus-05-2026"}}}}},
				"groq":        {Regions: map[string]*ogem.RegionStatus{"groq": {Models: []*ogem.SupportedModel{{Name: "openai/gpt-oss-120b"}}}}},
				"mistral":     {Regions: map[string]*ogem.RegionStatus{"mistral": {Models: []*ogem.SupportedModel{{Name: "mistral-large-4-0"}}}}},
				"xai":         {Regions: map[string]*ogem.RegionStatus{"xai": {Models: []*ogem.SupportedModel{{Name: "grok-4.7"}}}}},
				"openrouter":  {Regions: map[string]*ogem.RegionStatus{"openrouter": {Models: []*ogem.SupportedModel{{Name: "openai/gpt-6.2-sol"}}}}},
				"huggingface": {Regions: map[string]*ogem.RegionStatus{"huggingface": {Models: []*ogem.SupportedModel{{Name: "meta-llama/Llama-4-Scout-17B-16E-Instruct"}}}}},
				"elevenlabs":  {Regions: map[string]*ogem.RegionStatus{"elevenlabs": {Models: []*ogem.SupportedModel{{Name: "eleven_multilingual_v2"}}}}},
				"deepgram":    {Regions: map[string]*ogem.RegionStatus{"deepgram": {Models: []*ogem.SupportedModel{{Name: "nova-3"}}}}},
				"bfl":         {Regions: map[string]*ogem.RegionStatus{"bfl": {Models: []*ogem.SupportedModel{{Name: "flux-pro-1.1"}}}}},
				"azure":       {Regions: map[string]*ogem.RegionStatus{"azure": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol"}}}}},
				"watsonx":     {Regions: map[string]*ogem.RegionStatus{"us-south": {Models: []*ogem.SupportedModel{{Name: "ibm/granite-3-3-8b-instruct"}}}}},
				"deepseek":    {Regions: map[string]*ogem.RegionStatus{"deepseek": {Models: []*ogem.SupportedModel{{Name: "deepseek-chat"}}}}},
				"ollama":      {Regions: map[string]*ogem.RegionStatus{"ollama": {Models: []*ogem.SupportedModel{{Name: "qwen3.8:27b"}}}}},
			},
		}

		sm, cleanup := state.NewMemoryManager(2 << 20)
		t.Cleanup(cleanup)
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		t.Cleanup(proxy.Shutdown)

		// Verify OpenAI spawned 2 distinct account endpoints: openai#acct-1 and openai#acct-2.
		var oaiRegions []string
		for _, ep := range proxy.snapshotEndpoints() {
			if ep.Provider() == "openai" {
				oaiRegions = append(oaiRegions, ep.Region())
			}
		}
		assert.Equal(t, []string{"openai#acct-1", "openai#acct-2"}, oaiRegions)

		// Verify ProviderSummaries returns all 137 built-in providers with live accounts.
		summaries := proxy.ProviderSummaries()
		assert.Len(t, summaries, 17+compat.PresetCount())
		byName := make(map[string]admin.ProviderSummary, len(summaries))
		for _, p := range summaries {
			byName[p.Name] = p
		}
		assert.True(t, byName["openai"].Configured)
		assert.Equal(t, 2, byName["openai"].Accounts)
		assert.True(t, byName["deepseek"].Configured)
		assert.Equal(t, 2, byName["deepseek"].Accounts)
		assert.True(t, byName["ollama"].Configured)
		assert.Equal(t, 1, byName["ollama"].Accounts)
		assert.False(t, byName["perplexity"].Configured)
		assert.Equal(t, 0, byName["perplexity"].Accounts)

		// Verify CatalogProviderSummaries matches 137 built-in providers.
		catSummaries := CatalogProviderSummaries(map[string]int{"openai": 3, "deepseek": 2})
		assert.Len(t, catSummaries, 17+compat.PresetCount())

		// Verify AccountStatuses reports both compat KeyPool (deepseek) and native pools (openai, etc.) without raw keys.
		acctStatuses := proxy.AccountStatuses()
		acctMap := make(map[string]admin.AccountPoolStatus, len(acctStatuses))
		for _, a := range acctStatuses {
			acctMap[a.Provider+"/"+a.Region] = a
		}
		assert.Equal(t, admin.AccountPoolStatus{Provider: "openai", Region: "openai", TotalKeys: 2, HealthyKeys: 2}, acctMap["openai/openai"])
		assert.Equal(t, admin.AccountPoolStatus{Provider: "deepseek", Region: "deepseek", TotalKeys: 2, HealthyKeys: 2}, acctMap["deepseek/deepseek"])
		assert.Equal(t, admin.AccountPoolStatus{Provider: "azure", Region: "azure", TotalKeys: 2, HealthyKeys: 2}, acctMap["azure/azure"])

		// Verify AdminServer is wired automatically in NewProxyServer.
		require.NotNil(t, proxy.AdminServer())
		adminMux := http.NewServeMux()
		proxy.RegisterAdminRoutes(adminMux)

		reqProv := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		reqProv.Header.Set("Authorization", "Bearer "+testDummyKey("master"))
		wProv := httptest.NewRecorder()
		adminMux.ServeHTTP(wProv, reqProv)
		require.Equal(t, http.StatusOK, wProv.Code)
		assert.NotContains(t, wProv.Body.String(), testDummyKey("openai-1"))
		var provResp struct {
			Total      int                     `json:"total"`
			Configured int                     `json:"configured"`
			Providers  []admin.ProviderSummary `json:"providers"`
		}
		require.NoError(t, json.Unmarshal(wProv.Body.Bytes(), &provResp))
		assert.Equal(t, 137, provResp.Total)
		assert.Equal(t, 16, provResp.Configured)

		reqAcct := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		reqAcct.Header.Set("Authorization", "Bearer "+testDummyKey("master"))
		wAcct := httptest.NewRecorder()
		adminMux.ServeHTTP(wAcct, reqAcct)
		require.Equal(t, http.StatusOK, wAcct.Code)
		assert.NotContains(t, wAcct.Body.String(), testDummyKey("openai-1"))
		assert.NotContains(t, wAcct.Body.String(), testDummyKey("ds-1"))
	})

	t.Run("429 failover from openai#acct-1 to openai#acct-2 updates AccountStatuses and round-robins cleanly", func(t *testing.T) {
		ep1 := &oneClickMockEndpoint{
			providerName: "openai",
			regionName:   "openai#acct-1",
			chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				return nil, &provider.HTTPStatusError{
					StatusCode: http.StatusTooManyRequests,
					RetryAfter: 30 * time.Second,
					Message:    "rate limit exceeded on acct-1",
				}
			},
		}
		ep2 := &oneClickMockEndpoint{
			providerName: "openai",
			regionName:   "openai#acct-2",
		}

		cfg := &config.Config{
			AllowUnauthenticated: true,
			CircuitBreaker: &config.CircuitBreakerConfig{
				Enabled:          true,
				FailureThreshold: 2,
				OpenTimeout:      "30s",
			},
			Providers: ogem.ProvidersStatus{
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
		}
		proxy := newOneClickTestProxy(t, cfg, []provider.AiEndpoint{ep1, ep2})

		// First call starts on acct-1, receives 429 with Retry-After, fails over immediately to acct-2.
		userTxt := "hello multi-account"
		resp, meta, err := proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: &userTxt}},
			},
		}, "/v1/chat/completions")
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "openai", meta.Provider)
		assert.Equal(t, "openai#acct-2", meta.Region)
		assert.Equal(t, 1, ep1.reqCount())
		assert.Equal(t, 1, ep2.reqCount())

		// AccountStatuses reflects 2 total keys, 1 healthy (acct-1 cooling down).
		statuses := proxy.AccountStatuses()
		require.Len(t, statuses, 1)
		assert.Equal(t, admin.AccountPoolStatus{
			Provider:    "openai",
			Region:      "openai",
			TotalKeys:   2,
			HealthyKeys: 1,
		}, statuses[0])

		// Explicit account region targeting + updateEndpointStatus base-region mapping.
		eps, err := proxy.sortedEndpoints("openai", "openai#acct-2", "gpt-6.2-sol")
		require.NoError(t, err)
		require.Len(t, eps, 1)
		assert.Equal(t, "openai#acct-2", eps[0].endpoint.Region())
		proxy.updateEndpointStatus("openai", "openai#acct-2", 25*time.Millisecond)

		// Opening circuit breaker on acct-2 drops healthy count to 0; clearing cooldown restores acct-1.
		proxy.circuitBreakers.RecordFailure("openai", "openai#acct-2")
		proxy.circuitBreakers.RecordFailure("openai", "openai#acct-2")
		statuses = proxy.AccountStatuses()
		require.Len(t, statuses, 1)
		assert.Equal(t, 0, statuses[0].HealthyKeys)

		proxy.clearAccountCooldown("openai", "openai#acct-1")
		proxy.setEndpointPingHealth("openai", "openai#acct-1", false)
		statuses = proxy.AccountStatuses()
		assert.Equal(t, 0, statuses[0].HealthyKeys)
		proxy.setEndpointPingHealth("openai", "openai#acct-1", true)
		statuses = proxy.AccountStatuses()
		assert.Equal(t, 1, statuses[0].HealthyKeys)

		// Verify round-robin alternates starting account when both are healthy.
		proxy.circuitBreakers.Reset("openai", "openai#acct-2")
		ep1.chatFn = nil
		ep1.mu.Lock()
		ep1.seenReqs = nil
		ep1.mu.Unlock()
		ep2.mu.Lock()
		ep2.seenReqs = nil
		ep2.mu.Unlock()

		// Use a fresh proxy without disabled stateManager entry for acct-1 to test pure round-robin.
		proxyRR := newOneClickTestProxy(t, cfg, []provider.AiEndpoint{ep1, ep2})
		r1, err := proxyRR.sortedEndpoints("openai", "openai", "gpt-6.2-sol")
		require.NoError(t, err)
		r2, err := proxyRR.sortedEndpoints("openai", "openai", "gpt-6.2-sol")
		require.NoError(t, err)
		require.Len(t, r1, 2)
		require.Len(t, r2, 2)
		assert.NotEqual(t, r1[0].endpoint.Region(), r2[0].endpoint.Region(), "multi-account siblings must round-robin")
	})

	t.Run("nil ModelProxy helpers fail closed cleanly", func(t *testing.T) {
		var nilProxy *ModelProxy
		assert.Nil(t, nilProxy.AdminServer())
		assert.Empty(t, nilProxy.AccountStatuses())
		assert.Nil(t, nilProxy.getModelAliases())
		assert.Nil(t, nilProxy.getPresets())
		assert.False(t, nilProxy.hasLiveConfiguredModel("gpt-6.2-sol"))
		nilProxy.markAccountCooldown("openai", "openai", time.Second)
		nilProxy.clearAccountCooldown("openai", "openai")
		assert.Nil(t, nativeMultiAccountKeys("vertex", &config.Config{}))
		assert.Nil(t, nativeMultiAccountKeys("openai", &config.Config{ProviderAPIKeys: map[string][]string{"OpenAI": {"only-one", " "}}}))
	})
}

func TestModelAliasesOpenRouterVariantsAndPresets(t *testing.T) {
	geminiEP := &oneClickMockEndpoint{providerName: "studio", regionName: "studio"}
	openaiEP := &oneClickMockEndpoint{providerName: "openai", regionName: "openai"}
	ollamaEP := &oneClickMockEndpoint{providerName: "ollama", regionName: "ollama"}
	perplexityEP := &oneClickMockEndpoint{providerName: "perplexity", regionName: "perplexity"}
	groqEP := &oneClickMockEndpoint{providerName: "groq", regionName: "groq"}

	temp02 := float32(0.2)
	maxTok := int32(2048)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		ModelAliases: map[string]string{
			"claude-sonnet-*": "gemini-4-carbon",
			"shortcut-preset": "@preset/coder",
		},
		Presets: map[string]*config.PresetConfig{
			"coder": {
				Model:           "gpt-6.2-sol:floor",
				Models:          []string{"gemini-4-carbon"},
				SystemPrompt:    "You are an expert Go engineer.",
				Temperature:     &temp02,
				MaxTokens:       &maxTok,
				ReasoningEffort: "medium",
				Transforms:      []string{"middle-out"},
				Provider: &openai.ProviderRoutingPrefs{
					Order: []string{"openai", "studio"},
				},
			},
			"no-model": {},
			"nested": {
				Model: "@preset/coder",
			},
		},
		Providers: ogem.ProvidersStatus{
			"studio": {
				Regions: map[string]*ogem.RegionStatus{
					"studio": {Models: []*ogem.SupportedModel{{Name: "gemini-4-carbon", MaxRequestsPerMinute: 6000}}},
				},
			},
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{
						{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
						{Name: "qwen3.8:27b", MaxRequestsPerMinute: 6000},
					}},
				},
			},
			"groq": {
				Regions: map[string]*ogem.RegionStatus{
					"groq": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				},
			},
			"ollama": {
				Regions: map[string]*ogem.RegionStatus{
					"ollama": {Models: []*ogem.SupportedModel{{Name: "qwen3.8:27b", MaxRequestsPerMinute: 6000}}},
				},
			},
			"perplexity": {
				Regions: map[string]*ogem.RegionStatus{
					"perplexity": {Models: []*ogem.SupportedModel{{Name: "sonar-pro", MaxRequestsPerMinute: 6000}}},
				},
			},
		},
	}

	proxy := newOneClickTestProxy(t, cfg, []provider.AiEndpoint{geminiEP, openaiEP, ollamaEP, perplexityEP, groqEP})
	// Record high throughput on groq so :nitro selects groq over openai.
	proxy.router.RecordOutputTokens("groq", "groq", 1000, time.Second)
	proxy.router.RecordOutputTokens("openai", "openai", 50, time.Second)

	t.Run("Claude Code /v1/messages and /v1/chat/completions rewrite claude-sonnet-* to gemini-4-carbon", func(t *testing.T) {
		anthBody := `{"model":"claude-sonnet-4-20250514","max_tokens":128,"messages":[{"role":"user","content":"hello claude code"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(anthBody))
		w := httptest.NewRecorder()
		proxy.HandleMessages(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "studio", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gemini-4-carbon", w.Header().Get("X-Ogem-Model"))
		require.NotNil(t, geminiEP.lastReq())
		assert.Equal(t, "gemini-4-carbon", geminiEP.lastReq().Model)

		// Also verify /v1/chat/completions
		chatBody := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello chat"}]}`
		reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody))
		wChat := httptest.NewRecorder()
		proxy.HandleChatCompletions(wChat, reqChat)
		require.Equal(t, http.StatusOK, wChat.Code)
		assert.Equal(t, "studio", wChat.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gemini-4-carbon", wChat.Header().Get("X-Ogem-Model"))

		// Also verify /v1/responses
		respBody := `{"model":"claude-sonnet-4-5","input":"hello responses"}`
		reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(respBody))
		wResp := httptest.NewRecorder()
		proxy.HandleResponses(wResp, reqResp)
		require.Equal(t, http.StatusOK, wResp.Code)
		assert.Equal(t, "studio", wResp.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gemini-4-carbon", wResp.Header().Get("X-Ogem-Model"))

		// Also verify /v1beta/models/{model}:generateContent
		gemBody := `{"contents":[{"role":"user","parts":[{"text":"hello gemini cli"}]}]}`
		reqGem := httptest.NewRequest(http.MethodPost, "/v1beta/models/claude-sonnet-4:generateContent", strings.NewReader(gemBody))
		wGem := httptest.NewRecorder()
		proxy.HandleGeminiModelAction(wGem, reqGem)
		require.Equal(t, http.StatusOK, wGem.Code)
		assert.Equal(t, "studio", wGem.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gemini-4-carbon", wGem.Header().Get("X-Ogem-Model"))

		// Also verify /v1/completions
		cmplBody := `{"model":"claude-sonnet-4","prompt":"hello legacy completions"}`
		reqCmpl := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(cmplBody))
		wCmpl := httptest.NewRecorder()
		proxy.HandleCompletions(wCmpl, reqCmpl)
		require.Equal(t, http.StatusOK, wCmpl.Code)
		assert.Equal(t, "studio", wCmpl.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gemini-4-carbon", wCmpl.Header().Get("X-Ogem-Model"))
	})

	t.Run("OpenRouter :nitro selects highest-throughput provider", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol:nitro","messages":[{"role":"user","content":"fast"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "groq", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "gpt-6.2-sol", w.Header().Get("X-Ogem-Model"))
	})

	t.Run("OpenRouter :floor sets SortPrice", func(t *testing.T) {
		u := "cheapest"
		resolved, err := proxy.resolveInboundChatRequest(&openai.ChatCompletionRequest{
			Model:    "gpt-6.2-sol:floor",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "gpt-6.2-sol", resolved.Model)
		require.NotNil(t, resolved.Provider)
		assert.Equal(t, "price", resolved.Provider.Sort)
	})

	t.Run("OpenRouter :free routes strictly to $0 local ollama endpoint and rejects paid-only models", func(t *testing.T) {
		// qwen3.8:27b is hosted on both openai (not local) and ollama (local $0/$0) -> must select ollama!
		body := `{"model":"qwen3.8:27b:free","messages":[{"role":"user","content":"free only"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "ollama", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "qwen3.8:27b", w.Header().Get("X-Ogem-Model"))

		// gpt-6.2-sol is paid only -> :free must fail closed with 503!
		paidBody := `{"model":"gpt-6.2-sol:free","messages":[{"role":"user","content":"paid only"}]}`
		reqPaid := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(paidBody))
		wPaid := httptest.NewRecorder()
		proxy.HandleChatCompletions(wPaid, reqPaid)
		assert.Equal(t, http.StatusServiceUnavailable, wPaid.Code)
	})

	t.Run("OpenRouter :thinking sets ReasoningEffort=high when unset and preserves caller override", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol:thinking","provider":{"only":["openai"]},"messages":[{"role":"user","content":"think hard"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.NotNil(t, openaiEP.lastReq().ReasoningEffort)
		assert.Equal(t, "high", *openaiEP.lastReq().ReasoningEffort)

		lowBody := `{"model":"gpt-6.2-sol:thinking","provider":{"only":["openai"]},"reasoning_effort":"low","messages":[{"role":"user","content":"quick"}]}`
		reqLow := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(lowBody))
		wLow := httptest.NewRecorder()
		proxy.HandleChatCompletions(wLow, reqLow)
		require.Equal(t, http.StatusOK, wLow.Code)
		require.NotNil(t, openaiEP.lastReq().ReasoningEffort)
		assert.Equal(t, "low", *openaiEP.lastReq().ReasoningEffort)
	})

	t.Run("OpenRouter :online prefers configured sonar-pro and sets search hint", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol:online","messages":[{"role":"user","content":"latest news"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleChatCompletions(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "perplexity", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "sonar-pro", w.Header().Get("X-Ogem-Model"))
		require.NotNil(t, perplexityEP.lastReq().WebSearchOptions)

		// When online model itself is requested with :online, keeps it and sets search hint.
		u := "search"
		res, err := proxy.resolveInboundChatRequest(&openai.ChatCompletionRequest{
			Model:    "sonar-pro:online",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "sonar-pro", res.Model)
		assert.NotNil(t, res.WebSearchOptions)
	})

	t.Run("OpenRouter @preset/<slug> applies defaults non-mutating and fails closed on unknown/invalid presets", func(t *testing.T) {
		u := "write a test"
		origReq := &openai.ChatCompletionRequest{
			Model:    "@preset/coder",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u}}},
		}
		resolved, err := proxy.resolveInboundChatRequest(origReq)
		require.NoError(t, err)
		// Original request MUST remain unmutated.
		assert.Equal(t, "@preset/coder", origReq.Model)
		assert.Len(t, origReq.Messages, 1)
		assert.Nil(t, origReq.Temperature)

		assert.Equal(t, "gpt-6.2-sol", resolved.Model)
		assert.Equal(t, []string{"gemini-4-carbon"}, resolved.Models)
		require.Len(t, resolved.Messages, 2)
		assert.Equal(t, "system", resolved.Messages[0].Role)
		assert.Equal(t, "You are an expert Go engineer.", *resolved.Messages[0].Content.String)
		require.NotNil(t, resolved.Temperature)
		assert.InDelta(t, 0.2, float64(*resolved.Temperature), 1e-6)
		require.NotNil(t, resolved.MaxTokens)
		assert.Equal(t, int32(2048), *resolved.MaxTokens)
		require.NotNil(t, resolved.ReasoningEffort)
		assert.Equal(t, "medium", *resolved.ReasoningEffort)
		assert.Equal(t, []string{"middle-out"}, resolved.Transforms)
		require.NotNil(t, resolved.Provider)
		assert.Equal(t, []string{"openai", "studio"}, resolved.Provider.Order)
		assert.Equal(t, "price", resolved.Provider.Sort) // inherited from preset's :floor suffix

		// Caller's existing system message & explicit Temperature/Provider must win over preset defaults.
		sys := "Caller system prompt"
		callerTemp := float32(0.9)
		withSys := &openai.ChatCompletionRequest{
			Model:       "shortcut-preset", // alias -> @preset/coder
			Temperature: &callerTemp,
			Provider:    &openai.ProviderRoutingPrefs{Only: []string{"openai"}},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: &sys}},
				{Role: "user", Content: &openai.MessageContent{String: &u}},
			},
		}
		resolvedSys, err := proxy.resolveInboundChatRequest(withSys)
		require.NoError(t, err)
		assert.Len(t, resolvedSys.Messages, 2)
		assert.Equal(t, "Caller system prompt", *resolvedSys.Messages[0].Content.String)
		assert.InDelta(t, 0.9, float64(*resolvedSys.Temperature), 1e-6)
		assert.Equal(t, []string{"openai"}, resolvedSys.Provider.Only)

		// Unknown preset -> 404 ErrPresetNotFound across /v1/chat/completions, /v1/messages, /v1/completions!
		_, errUnknown := proxy.resolveInboundChatRequest(&openai.ChatCompletionRequest{
			Model:    "@preset/missing",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u}}},
		})
		require.Error(t, errUnknown)
		assert.True(t, errors.Is(errUnknown, ErrPresetNotFound))

		w404 := httptest.NewRecorder()
		proxy.HandleChatCompletions(w404, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"@preset/missing","messages":[{"role":"user","content":"hi"}]}`)))
		assert.Equal(t, http.StatusNotFound, w404.Code)
		assert.Contains(t, w404.Body.String(), "preset_not_found")

		wAnth404 := httptest.NewRecorder()
		proxy.HandleMessages(wAnth404, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"@preset/missing","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)))
		assert.Equal(t, http.StatusNotFound, wAnth404.Code)

		wCmpl404 := httptest.NewRecorder()
		proxy.HandleCompletions(wCmpl404, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"@preset/missing","prompt":"hi"}`)))
		assert.Equal(t, http.StatusNotFound, wCmpl404.Code)

		// Invalid preset slug, bare variant, empty-model preset, nested preset -> 400 BadRequest!
		for _, badModel := range []string{"@preset/../evil", "@preset/", ":nitro", "@preset/no-model", "@preset/nested"} {
			wBad := httptest.NewRecorder()
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, badModel)
			proxy.HandleChatCompletions(wBad, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
			assert.Equal(t, http.StatusBadRequest, wBad.Code, "model %q must return 400", badModel)
		}

		// Preset execution via /v1/completions with system prompt + :free variant.
		wCmplPreset := httptest.NewRecorder()
		proxy.HandleCompletions(wCmplPreset, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"@preset/coder","prompt":"hello"}`)))
		assert.Equal(t, http.StatusOK, wCmplPreset.Code)

		// Invalid preset provider preferences in config fail closed in NewProxyServer.
		badCfg := &config.Config{
			FileStorageDir: t.TempDir(),
			Presets: map[string]*config.PresetConfig{
				"bad": {
					Model:    "gpt-6.2-sol",
					Provider: &openai.ProviderRoutingPrefs{Sort: "invalid-sort"},
				},
			},
		}
		sm, cleanup := state.NewMemoryManager(1 << 20)
		t.Cleanup(cleanup)
		_, badErr := NewProxyServer(sm, cleanup, badCfg, nil, zap.NewNop().Sugar())
		require.Error(t, badErr)
	})

	t.Run("Reload hot-swaps modelAliases and presets atomically", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "reload.yaml")
		initialYAML := `
allow_unauthenticated: true
model_aliases:
  "alias-a": "gpt-6.2-sol"
presets:
  p1:
    model: "gpt-6.2-sol"
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(initialYAML), 0o600))
		t.Setenv("OPENAI_API_KEY", "sk-reload-test")

		loaded, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
		require.NoError(t, err)
		loaded.FileStorageDir = t.TempDir()

		sm, cleanup := state.NewMemoryManager(1 << 20)
		t.Cleanup(cleanup)
		rp, err := NewProxyServer(sm, cleanup, loaded, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		t.Cleanup(rp.Shutdown)
		rp.SetConfigPath(cfgPath)

		assert.Equal(t, "gpt-6.2-sol", rp.resolveModelAlias("alias-a"))
		_, ok := rp.getPresets().Lookup("p1")
		assert.True(t, ok)

		// Update config on disk and hot-reload.
		updatedYAML := `
allow_unauthenticated: true
model_aliases:
  "alias-b": "gpt-6.2-sol"
presets:
  p2:
    model: "gpt-6.2-sol"
    system_prompt: "reloaded prompt"
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(updatedYAML), 0o600))
		require.NoError(t, rp.Reload(context.Background()))

		assert.Equal(t, "alias-a", rp.resolveModelAlias("alias-a"))
		assert.Equal(t, "gpt-6.2-sol", rp.resolveModelAlias("alias-b"))
		_, okOld := rp.getPresets().Lookup("p1")
		assert.False(t, okOld)
		p2, okNew := rp.getPresets().Lookup("p2")
		assert.True(t, okNew)
		assert.Equal(t, "reloaded prompt", p2.SystemPrompt)
	})
}

func TestHandleGetCreditsAndAppAttribution(t *testing.T) {
	t.Run("HandleGetCredits returns VirtualKey budget/usage, unlimited VirtualKey, Master global spend, and 405 on POST", func(t *testing.T) {
		cfg := &config.Config{
			FileStorageDir:    t.TempDir(),
			OgemApiKey:        "master-credits-secret",
			MasterApiKey:      "master-credits-secret",
			EnableVirtualKeys: true,
		}
		proxy := newOneClickTestProxy(t, cfg, nil)
		proxy.recordCompletedStats(500, 1.25)

		// 405 on non-GET
		wPost := httptest.NewRecorder()
		proxy.HandleAuthentication(proxy.HandleGetCredits)(wPost, func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/credits", nil)
			r.Header.Set("Authorization", "Bearer master-credits-secret")
			return r
		}())
		assert.Equal(t, http.StatusMethodNotAllowed, wPost.Code)

		// Master key -> unlimited with global spend
		reqMaster := httptest.NewRequest(http.MethodGet, "/v1/credits", nil)
		reqMaster.Header.Set("Authorization", "Bearer master-credits-secret")
		wMaster := httptest.NewRecorder()
		proxy.HandleAuthentication(proxy.HandleGetCredits)(wMaster, reqMaster)
		require.Equal(t, http.StatusOK, wMaster.Code)
		var masterResp struct {
			Data struct {
				TotalCredits float64 `json:"total_credits"`
				TotalUsage   float64 `json:"total_usage"`
				Unlimited    bool    `json:"unlimited"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(wMaster.Body.Bytes(), &masterResp))
		assert.InDelta(t, 0.0, masterResp.Data.TotalCredits, 1e-9)
		assert.InDelta(t, 1.25, masterResp.Data.TotalUsage, 1e-6)
		assert.True(t, masterResp.Data.Unlimited)

		// Budgeted virtual key
		budget := 50.0
		vk, err := proxy.authManager.CreateKey(context.Background(), &auth.KeyRequest{
			Name:   "budgeted-key",
			Budget: &budget,
		})
		require.NoError(t, err)
		require.NoError(t, proxy.authManager.UpdateUsage(context.Background(), vk.Key, 1000, 7.5))

		reqVK := httptest.NewRequest(http.MethodGet, "/v1/credits", nil)
		reqVK.Header.Set("Authorization", "Bearer "+vk.Key)
		wVK := httptest.NewRecorder()
		proxy.HandleAuthentication(proxy.HandleGetCredits)(wVK, reqVK)
		require.Equal(t, http.StatusOK, wVK.Code)
		var vkResp struct {
			Data struct {
				TotalCredits float64 `json:"total_credits"`
				TotalUsage   float64 `json:"total_usage"`
				Unlimited    bool    `json:"unlimited"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(wVK.Body.Bytes(), &vkResp))
		assert.InDelta(t, 50.0, vkResp.Data.TotalCredits, 1e-9)
		assert.InDelta(t, 7.5, vkResp.Data.TotalUsage, 1e-6)
		assert.False(t, vkResp.Data.Unlimited)
		assert.NotContains(t, wVK.Body.String(), vk.Key)

		// Unlimited virtual key (nil budget)
		vkUnlim, err := proxy.authManager.CreateKey(context.Background(), &auth.KeyRequest{Name: "unlim-key"})
		require.NoError(t, err)
		reqUnlim := httptest.NewRequest(http.MethodGet, "/v1/credits", nil)
		reqUnlim.Header.Set("Authorization", "Bearer "+vkUnlim.Key)
		wUnlim := httptest.NewRecorder()
		proxy.HandleAuthentication(proxy.HandleGetCredits)(wUnlim, reqUnlim)
		require.Equal(t, http.StatusOK, wUnlim.Code)
		var unlimResp struct {
			Data struct {
				Unlimited bool `json:"unlimited"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(wUnlim.Body.Bytes(), &unlimResp))
		assert.True(t, unlimResp.Data.Unlimited)
	})

	t.Run("AppAttributionMiddleware sanitizes HTTP-Referer and X-Title onto active OTel span", func(t *testing.T) {
		exporter := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		var capturedAttr AppAttribution
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedAttr = AppAttributionFromContext(r.Context())
			w.WriteHeader(http.StatusOK)
		})

		proxy := newOneClickTestProxy(t, &config.Config{AllowUnauthenticated: true}, nil)
		handler := proxy.WrapHTTPHandler(inner)

		longTitle := strings.Repeat("A", 300)
		ctx, span := tp.Tracer("test").Start(context.Background(), "inbound-req")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", bytes.NewReader([]byte(`{}`))).WithContext(ctx)
		req.Header.Set("HTTP-Referer", "  https://myapp.example.com/path\r\nInjected: bad\x00 ")
		req.Header.Set("X-Title", longTitle+"\nnewline")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		span.End()

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "https://myapp.example.com/pathInjected: bad", capturedAttr.Referer)
		assert.Len(t, capturedAttr.Title, maxAppAttributionLength)
		assert.False(t, strings.ContainsAny(capturedAttr.Referer, "\r\n\x00"))
		assert.False(t, strings.ContainsAny(capturedAttr.Title, "\r\n\x00"))

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		attrs := make(map[string]string)
		for _, kv := range spans[0].Attributes {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
		assert.Equal(t, capturedAttr.Referer, attrs["ogem.app.referer"])
		assert.Equal(t, capturedAttr.Title, attrs["ogem.app.title"])

		// Nil context and missing headers return zero AppAttribution safely.
		var nilCtx context.Context
		assert.Equal(t, AppAttribution{}, AppAttributionFromContext(nilCtx))
		assert.Equal(t, AppAttribution{}, AppAttributionFromContext(context.Background()))
		assert.Equal(t, "", sanitizeAppHeaderValue("  \r\n ", 10))
		assert.Equal(t, "", sanitizeAppHeaderValue("abc", 0))

		// Verify /api/v1/messages panic recovery writes Anthropic error envelope.
		panicHandler := proxy.WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("simulated crash")
		}))
		wPanic := httptest.NewRecorder()
		panicHandler.ServeHTTP(wPanic, httptest.NewRequest(http.MethodPost, "/api/v1/messages", nil))
		assert.Equal(t, http.StatusInternalServerError, wPanic.Code)
		assert.Contains(t, wPanic.Body.String(), `"type":"error"`)
	})
}
