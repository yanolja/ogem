package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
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
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
)

// capabilityMockEndpoint implements AiEndpoint plus optional TextCompletionEndpoint,
// RerankEndpoint, and BatchEndpoint for comprehensive LiteLLM parity tests.
type capabilityMockEndpoint struct {
	flexMockEndpoint
	mu              sync.Mutex
	nativeCompCalls int
	rerankCalls     int
	batches         map[string]*openai.BatchObject
	batchSeq        int
}

var (
	_ provider.TextCompletionEndpoint = (*capabilityMockEndpoint)(nil)
	_ provider.RerankEndpoint         = (*capabilityMockEndpoint)(nil)
	_ provider.BatchEndpoint          = (*capabilityMockEndpoint)(nil)
)

func (m *capabilityMockEndpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	m.mu.Lock()
	m.nativeCompCalls++
	m.mu.Unlock()
	stop := "stop"
	return &openai.LegacyCompletionResponse{
		ID:      "cmpl-native-1",
		Object:  "text_completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.LegacyCompletionChoice{{Text: "native completion reply", Index: 0, FinishReason: &stop}},
		Usage:   openai.Usage{PromptTokens: 6, CompletionTokens: 4, TotalTokens: 10},
	}, nil
}

func (m *capabilityMockEndpoint) Rerank(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error) {
	m.mu.Lock()
	m.rerankCalls++
	m.mu.Unlock()
	doc0 := req.Documents[0]
	return &openai.RerankResponse{
		ID:     "rr-1",
		Object: "list",
		Model:  req.Model,
		Results: []openai.RerankResult{
			{Index: 0, RelevanceScore: 0.98, Document: &doc0},
		},
	}, nil
}

func (m *capabilityMockEndpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.batches == nil {
		m.batches = make(map[string]*openai.BatchObject)
	}
	m.batchSeq++
	id := fmt.Sprintf("batch_%d", m.batchSeq)
	b := &openai.BatchObject{
		ID:               id,
		Object:           "batch",
		Endpoint:         req.Endpoint,
		InputFileID:      req.InputFileID,
		CompletionWindow: req.CompletionWindow,
		Status:           "validating",
		CreatedAt:        time.Now().Unix(),
	}
	m.batches[id] = b
	cp := *b
	return &cp, nil
}

func (m *capabilityMockEndpoint) GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[batchID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	cp := *b
	return &cp, nil
}

func (m *capabilityMockEndpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := make([]openai.BatchObject, 0, len(m.batches))
	for _, b := range m.batches {
		list = append(list, *b)
	}
	return &openai.BatchListResponse{Object: "list", Data: list}, nil
}

func (m *capabilityMockEndpoint) CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[batchID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	b.Status = "cancelling"
	cp := *b
	return &cp, nil
}

func TestHandleModels_TenantFiltered(t *testing.T) {
	logger := zap.NewNop().Sugar()
	vkm := auth.NewMemoryManager()
	keyGPT, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "gpt-tenant",
		Models: []string{"gpt-6*"},
	})
	require.NoError(t, err)

	proxy := &ModelProxy{
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{
					{Name: "gpt-6.2-sol"},
					{Name: "gpt-6-luna"},
				}},
			}},
			"claude": {Regions: map[string]*ogem.RegionStatus{
				"claude": {Models: []*ogem.SupportedModel{
					{Name: "claude-sonnet-5-5"},
				}},
			}},
		},
		authManager: vkm,
		logger:      logger,
		startedAt:   time.Now(),
	}

	// Master sees all 3 models.
	reqMaster := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqMaster = reqMaster.WithContext(auth.WithIdentity(reqMaster.Context(), auth.MasterIdentity()))
	wMaster := httptest.NewRecorder()
	proxy.HandleListModels(wMaster, reqMaster)
	require.Equal(t, http.StatusOK, wMaster.Code)
	var masterList openai.ModelListResponse
	require.NoError(t, json.NewDecoder(wMaster.Body).Decode(&masterList))
	assert.Len(t, masterList.Data, 3)

	// Restricted virtual key only sees gpt-6* models.
	reqVK := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqVK = reqVK.WithContext(auth.WithIdentity(reqVK.Context(), auth.VirtualKeyIdentity(keyGPT)))
	wVK := httptest.NewRecorder()
	proxy.HandleListModels(wVK, reqVK)
	require.Equal(t, http.StatusOK, wVK.Code)
	var vkList openai.ModelListResponse
	require.NoError(t, json.NewDecoder(wVK.Body).Decode(&vkList))
	require.Len(t, vkList.Data, 2)
	assert.Equal(t, "gpt-6-luna", vkList.Data[0].ID)
	assert.Equal(t, "gpt-6.2-sol", vkList.Data[1].ID)

	// Allowed model GET -> 200
	getOK := httptest.NewRequest(http.MethodGet, "/v1/models/gpt-6.2-sol", nil)
	getOK = getOK.WithContext(auth.WithIdentity(getOK.Context(), auth.VirtualKeyIdentity(keyGPT)))
	wOK := httptest.NewRecorder()
	proxy.HandleGetModel(wOK, getOK)
	require.Equal(t, http.StatusOK, wOK.Code)
	var mObj openai.ModelObject
	require.NoError(t, json.NewDecoder(wOK.Body).Decode(&mObj))
	assert.Equal(t, "gpt-6.2-sol", mObj.ID)
	assert.Equal(t, "openai", mObj.OwnedBy)

	// Disallowed model GET -> 404
	getDenied := httptest.NewRequest(http.MethodGet, "/v1/models/claude-sonnet-5-5", nil)
	getDenied = getDenied.WithContext(auth.WithIdentity(getDenied.Context(), auth.VirtualKeyIdentity(keyGPT)))
	wDenied := httptest.NewRecorder()
	proxy.HandleGetModel(wDenied, getDenied)
	assert.Equal(t, http.StatusNotFound, wDenied.Code)
}

func TestHandleMessages_SyncStreamAndCountTokens(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	ep := &flexMockEndpoint{providerName: "claude", regionName: "claude"}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep},
		endpointStatus: ogem.ProvidersStatus{
			"claude": {Regions: map[string]*ogem.RegionStatus{
				"claude": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 6000}}},
			}},
		},
		config:       &config.Config{OgemApiKey: "test-api-key"},
		stateManager: sm,
		logger:       logger,
	}

	t.Run("sync /v1/messages returns native Anthropic response and attribution headers", func(t *testing.T) {
		body := `{"model":"claude-sonnet-5-5","max_tokens":128,"messages":[{"role":"user","content":"Hello Claude"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", "test-api-key")
		w := httptest.NewRecorder()

		proxy.HandleAnthropicAuthentication(proxy.HandleMessages)(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "claude", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "claude-sonnet-5-5", w.Header().Get("X-Ogem-Model"))

		var resp protocol.AnthropicMessagesResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, "message", resp.Type)
		assert.Equal(t, "assistant", resp.Role)
		require.Len(t, resp.Content, 1)
		assert.Contains(t, resp.Content[0].Text, "claude-sonnet-5-5")
	})

	t.Run("streaming /v1/messages emits Anthropic SSE events", func(t *testing.T) {
		body := `{"model":"claude-sonnet-5-5","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"Stream please"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", "test-api-key")
		w := httptest.NewRecorder()

		proxy.HandleAnthropicAuthentication(proxy.HandleMessages)(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
		sse := w.Body.String()
		assert.Contains(t, sse, "event: message_start")
		assert.Contains(t, sse, "event: content_block_start")
		assert.Contains(t, sse, "event: content_block_delta")
		assert.Contains(t, sse, "hello stream")
		assert.Contains(t, sse, "event: message_delta")
		assert.Contains(t, sse, "event: message_stop")
	})

	t.Run("unauthenticated /v1/messages returns Anthropic JSON error envelope", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
		w := httptest.NewRecorder()

		proxy.HandleAnthropicAuthentication(proxy.HandleMessages)(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var env protocol.AnthropicErrorEnvelope
		require.NoError(t, json.NewDecoder(w.Body).Decode(&env))
		assert.Equal(t, "error", env.Type)
		assert.Equal(t, "authentication_error", env.Error.Type)
	})

	t.Run("/v1/messages/count_tokens returns input token estimate", func(t *testing.T) {
		body := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"Count these tokens please"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		w := httptest.NewRecorder()

		proxy.HandleMessagesCountTokens(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var resp protocol.AnthropicCountTokensResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Greater(t, resp.InputTokens, 0)
	})
}

func TestHandleResponses_SyncAndStreaming(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	ep := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
		stateManager: sm,
		logger:       logger,
	}

	t.Run("sync /v1/responses", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol","input":"Hello Responses API"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleResponses(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "gpt-6.2-sol", w.Header().Get("X-Ogem-Model"))
		var resp protocol.ResponsesResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, "response", resp.Object)
		assert.Equal(t, "completed", resp.Status)
		assert.Contains(t, resp.OutputText, "gpt-6.2-sol")
	})

	t.Run("streaming /v1/responses", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol","input":"Stream Responses","stream":true}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		w := httptest.NewRecorder()
		proxy.HandleResponses(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		sse := w.Body.String()
		assert.Contains(t, sse, "event: response.created")
		assert.Contains(t, sse, "event: response.output_text.delta")
		assert.Contains(t, sse, "hello stream")
		assert.Contains(t, sse, "event: response.completed")
	})
}

func TestHandleCompletions_NativeAndChatAdapter(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	nativeEP := &capabilityMockEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"}}
	chatOnlyEP := &flexMockEndpoint{providerName: "claude", regionName: "claude"}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{nativeEP, chatOnlyEP},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6-luna", MaxRequestsPerMinute: 6000}}},
			}},
			"claude": {Regions: map[string]*ogem.RegionStatus{
				"claude": {Models: []*ogem.SupportedModel{{Name: "claude-haiku-5-5", MaxRequestsPerMinute: 6000}}},
			}},
		},
		stateManager: sm,
		logger:       logger,
	}

	// Native TextCompletionEndpoint path
	w1 := httptest.NewRecorder()
	proxy.HandleCompletions(w1, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6-luna","prompt":"Once upon a time"}`)))
	require.Equal(t, http.StatusOK, w1.Code)
	var resp1 openai.LegacyCompletionResponse
	require.NoError(t, json.NewDecoder(w1.Body).Decode(&resp1))
	assert.Equal(t, "native completion reply", resp1.Choices[0].Text)
	assert.Equal(t, 1, nativeEP.nativeCompCalls)

	// Adapted chat-only endpoint path
	w2 := httptest.NewRecorder()
	proxy.HandleCompletions(w2, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"claude-haiku-5-5","prompt":"Adapt me"}`)))
	require.Equal(t, http.StatusOK, w2.Code)
	var resp2 openai.LegacyCompletionResponse
	require.NoError(t, json.NewDecoder(w2.Body).Decode(&resp2))
	assert.Equal(t, "text_completion", resp2.Object)
	assert.Contains(t, resp2.Choices[0].Text, "claude-haiku-5-5")
}

func TestHandleRerankAndCountTokens(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	cohereEP := &capabilityMockEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "cohere", regionName: "cohere"}}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{cohereEP},
		endpointStatus: ogem.ProvidersStatus{
			"cohere": {Regions: map[string]*ogem.RegionStatus{
				"cohere": {Models: []*ogem.SupportedModel{{Name: "rerank-v4.0-pro", MaxRequestsPerMinute: 6000}}},
			}},
		},
		stateManager: sm,
		logger:       logger,
	}

	t.Run("/v1/rerank routes to RerankEndpoint and sets attribution headers", func(t *testing.T) {
		body := `{"model":"rerank-v4.0-pro","query":"capital of France","documents":["Paris is in France","Berlin is in Germany"]}`
		w := httptest.NewRecorder()
		proxy.HandleRerank(w, httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(body)))

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "cohere", w.Header().Get("X-Ogem-Provider"))
		assert.Equal(t, "rerank-v4.0-pro", w.Header().Get("X-Ogem-Model"))
		var resp openai.RerankResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		require.Len(t, resp.Results, 1)
		assert.Equal(t, 0.98, resp.Results[0].RelevanceScore)
		assert.Equal(t, 1, cohereEP.rerankCalls)
	})

	t.Run("/v1/tokens/count returns token count and context window metadata", func(t *testing.T) {
		body := `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"How many tokens is this?"}]}`
		w := httptest.NewRecorder()
		proxy.HandleCountTokens(w, httptest.NewRequest(http.MethodPost, "/v1/tokens/count", strings.NewReader(body)))

		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Model           string `json:"model"`
			InputTokens     int32  `json:"input_tokens"`
			TotalTokens     int32  `json:"total_tokens"`
			ContextWindow   int    `json:"context_window"`
			RemainingTokens int    `json:"remaining_tokens"`
			ExceedsWindow   bool   `json:"exceeds_window"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, "gpt-6.2-sol", resp.Model)
		assert.Greater(t, resp.InputTokens, int32(0))
		assert.Greater(t, resp.ContextWindow, 0)
		assert.False(t, resp.ExceedsWindow)
	})
}

func TestHandleBatches_CrossTenantIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	vkm := auth.NewMemoryManager()
	keyA, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	keyB, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	fm, err := files.NewManager(tmpDir, logger)
	require.NoError(t, err)
	batchEP := &capabilityMockEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"}}

	cfg := &config.Config{
		FileStorageDir:    tmpDir,
		OgemApiKey:        "master-secret",
		EnableVirtualKeys: true,
	}
	gate := buildAuthGate(cfg, vkm)
	proxy := &ModelProxy{
		endpoints:   []provider.AiEndpoint{batchEP},
		config:      cfg,
		fileManager: fm,
		authManager: vkm,
		authGate:    gate,
		logger:      logger,
	}

	uploadBatchFile := func(key string) openai.File {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormFile("file", "batch.jsonl")
		require.NoError(t, err)
		_, err = part.Write([]byte(`{"custom_id":"1"}`))
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("purpose", "batch"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		proxy.HandleAuthentication(proxy.HandleFilesUpload)(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out openai.File
		require.NoError(t, json.NewDecoder(w.Body).Decode(&out))
		return out
	}

	fileA := uploadBatchFile(keyA.Key)

	// Tenant A creates a batch using fileA -> 200
	createBody := fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h"}`, fileA.ID)
	reqCreate := httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody))
	reqCreate.Header.Set("Authorization", "Bearer "+keyA.Key)
	wCreate := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesCreate)(wCreate, reqCreate)
	require.Equal(t, http.StatusOK, wCreate.Code)
	var batchA openai.BatchObject
	require.NoError(t, json.NewDecoder(wCreate.Body).Decode(&batchA))
	require.NotEmpty(t, batchA.ID)

	// Tenant B cannot create a batch using Tenant A's file -> 400
	reqCrossFile := httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody))
	reqCrossFile.Header.Set("Authorization", "Bearer "+keyB.Key)
	wCrossFile := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesCreate)(wCrossFile, reqCrossFile)
	assert.Equal(t, http.StatusBadRequest, wCrossFile.Code)

	// Tenant B cannot GET or CANCEL Tenant A's batch -> 404
	reqCrossGet := httptest.NewRequest(http.MethodGet, "/v1/batches/"+batchA.ID, nil)
	reqCrossGet.Header.Set("Authorization", "Bearer "+keyB.Key)
	wCrossGet := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesGet)(wCrossGet, reqCrossGet)
	assert.Equal(t, http.StatusNotFound, wCrossGet.Code)

	reqCrossCancel := httptest.NewRequest(http.MethodPost, "/v1/batches/"+batchA.ID+"/cancel", nil)
	reqCrossCancel.Header.Set("Authorization", "Bearer "+keyB.Key)
	wCrossCancel := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesCancel)(wCrossCancel, reqCrossCancel)
	assert.Equal(t, http.StatusNotFound, wCrossCancel.Code)

	// Tenant B LIST sees 0 batches; Tenant A LIST sees 1 batch.
	reqListB := httptest.NewRequest(http.MethodGet, "/v1/batches", nil)
	reqListB.Header.Set("Authorization", "Bearer "+keyB.Key)
	wListB := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesList)(wListB, reqListB)
	require.Equal(t, http.StatusOK, wListB.Code)
	var listB openai.BatchListResponse
	require.NoError(t, json.NewDecoder(wListB.Body).Decode(&listB))
	assert.Empty(t, listB.Data)

	reqListA := httptest.NewRequest(http.MethodGet, "/v1/batches", nil)
	reqListA.Header.Set("Authorization", "Bearer "+keyA.Key)
	wListA := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesList)(wListA, reqListA)
	require.Equal(t, http.StatusOK, wListA.Code)
	var listA openai.BatchListResponse
	require.NoError(t, json.NewDecoder(wListA.Body).Decode(&listA))
	assert.Len(t, listA.Data, 1)

	// Tenant A cancels its own batch -> 200
	reqCancelA := httptest.NewRequest(http.MethodPost, "/v1/batches/"+batchA.ID+"/cancel", nil)
	reqCancelA.Header.Set("Authorization", "Bearer "+keyA.Key)
	wCancelA := httptest.NewRecorder()
	proxy.HandleAuthentication(proxy.HandleBatchesCancel)(wCancelA, reqCancelA)
	require.Equal(t, http.StatusOK, wCancelA.Code)
	var canceledA openai.BatchObject
	require.NoError(t, json.NewDecoder(wCancelA.Body).Decode(&canceledA))
	assert.Equal(t, "cancelling", canceledA.Status)
}

func TestOperationalProbesAndPrometheusMetrics(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	mon, err := monitoring.NewMonitoringManager(monitoring.DefaultMonitoringConfig(), logger)
	require.NoError(t, err)
	defer func() { _ = mon.Close() }()

	// Empty proxy -> /healthz 200, /readyz 503
	emptyProxy := &ModelProxy{monitor: mon, logger: logger, startedAt: time.Now()}
	wHealthz := httptest.NewRecorder()
	emptyProxy.HandleHealthz(wHealthz, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, wHealthz.Code)

	wNotReady := httptest.NewRecorder()
	emptyProxy.HandleReadyz(wNotReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, wNotReady.Code)

	// Configured proxy -> /readyz 200, /metrics exposes real Prometheus metrics after inference
	ep := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
		stateManager: sm,
		monitor:      mon,
		logger:       logger,
		startedAt:    time.Now(),
	}

	wReady := httptest.NewRecorder()
	proxy.HandleReadyz(wReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, wReady.Code)

	wChat := httptest.NewRecorder()
	proxy.HandleChatCompletions(wChat, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"metrics test"}]}`)))
	require.Equal(t, http.StatusOK, wChat.Code)

	wMetrics := httptest.NewRecorder()
	proxy.HandleMetrics(wMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, wMetrics.Code)
	assert.Contains(t, wMetrics.Body.String(), "ogem_proxy_requests_total")
	assert.Contains(t, wMetrics.Body.String(), "gpt-6.2-sol")
}

func TestMiddleware_RequestIDSecurityHeadersRecoveryAndRateLimit(t *testing.T) {
	logger := zap.NewNop().Sugar()
	rl := security.NewAdvancedRateLimiter(&security.RateLimitConfig{
		Enabled: true,
		UserLimits: []security.RateLimit{{
			Type:   security.RateLimitTypeRequests,
			Limit:  2,
			Window: time.Minute,
			Action: security.RateLimitActionBlock,
		}},
	}, logger)
	defer func() { _ = rl.Close() }()

	proxy := &ModelProxy{
		rateLimiter: rl,
		logger:      logger,
	}

	t.Run("RequestID preserves valid ID, replaces CRLF injection, and generates req_ ID", func(t *testing.T) {
		var captured string
		h := proxy.WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured = RequestIDFromContext(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		// Valid inbound ID preserved
		req1 := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req1.Header.Set("X-Request-ID", "client-trace-123")
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, req1)
		assert.Equal(t, "client-trace-123", w1.Header().Get("X-Request-ID"))
		assert.Equal(t, "client-trace-123", captured)
		assert.Equal(t, "nosniff", w1.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", w1.Header().Get("X-Frame-Options"))
		assert.Equal(t, "no-referrer", w1.Header().Get("Referrer-Policy"))
		assert.Equal(t, "no-store", w1.Header().Get("Cache-Control"))

		// Malicious CRLF ID replaced with generated req_*
		req2 := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req2.Header.Set("X-Request-ID", "bad\r\nX-Injected: yes")
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, req2)
		assert.True(t, strings.HasPrefix(w2.Header().Get("X-Request-ID"), "req_"))
	})

	t.Run("RecoveryMiddleware catches panic and returns 500 JSON envelope", func(t *testing.T) {
		h := proxy.WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("unexpected nil deref")
		}))

		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		require.Equal(t, http.StatusInternalServerError, w.Code)
		var env protocol.OpenAIErrorEnvelope
		require.NoError(t, json.NewDecoder(w.Body).Decode(&env))
		assert.Equal(t, "server_error", env.Error.Type)
	})

	t.Run("RateLimitMiddleware enforces RPM cap and returns 429", func(t *testing.T) {
		h := proxy.RateLimitMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.RemoteAddr = "192.0.2.10:12345"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, http.StatusOK, w.Code)
		}
		req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req3.RemoteAddr = "192.0.2.10:12345"
		w3 := httptest.NewRecorder()
		h.ServeHTTP(w3, req3)
		assert.Equal(t, http.StatusTooManyRequests, w3.Code)
		assert.NotEmpty(t, w3.Header().Get("Retry-After"))
	})
}

func TestReload_AtomicSuccessAndFailClosedInvalidConfig(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	pricingPath := filepath.Join(tmpDir, "pricing.json")

	require.NoError(t, os.WriteFile(pricingPath, []byte(`{"custom-reload-model":{"input_token_price":1.5,"output_token_price":3.0}}`), 0o600))

	initialYAML := fmt.Sprintf(`
port: 8080
retry_interval: 1m
ping_interval: 0
file_storage_dir: %q
enable_metrics: true
hedge:
  enabled: false
  delay: 100ms
  max_hedge_rate: 0.10
fallback_models:
  gpt-6.2-sol:
    - claude-sonnet-5-5
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
            rpm: 1000
`, tmpDir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(initialYAML), 0o600))
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	cfg, err := config.LoadConfig(cfgPath, logger)
	require.NoError(t, err)
	cfg.OpenAiApiKey = "test-openai-key"
	cfg.MasterApiKey = "master-1"

	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	proxy, err := NewProxyServer(sm, cleanup, cfg, auth.NewMemoryManager(), logger)
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.SetConfigPath(cfgPath)

	require.False(t, proxy.hedgeExecutor.Policy().Enabled)
	require.Equal(t, []string{"gpt-6.2-sol", "claude-sonnet-5-5"}, proxy.resolveModelChain("gpt-6.2-sol"))

	// Write updated valid config enabling hedging, new fallback chain, and pricing override.
	updatedYAML := fmt.Sprintf(`
port: 8080
retry_interval: 30s
ping_interval: 0
file_storage_dir: %q
pricing_file: %q
enable_metrics: true
hedge:
  enabled: true
  delay: 50ms
  max_hedge_rate: 0.25
  adaptive: true
fallback_models:
  gpt-6.2-sol:
    - gemini-3.8-flash
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
            rpm: 2000
`, tmpDir, pricingPath)
	require.NoError(t, os.WriteFile(cfgPath, []byte(updatedYAML), 0o600))

	require.NoError(t, proxy.Reload(context.Background()))
	assert.True(t, proxy.hedgeExecutor.Policy().Enabled)
	assert.Equal(t, 50*time.Millisecond, proxy.hedgeExecutor.Policy().Delay)
	assert.True(t, proxy.hedgeExecutor.Policy().Adaptive)
	assert.Equal(t, []string{"gpt-6.2-sol", "gemini-3.8-flash"}, proxy.resolveModelChain("gpt-6.2-sol"))

	p, err := cost.GetModelPricing("custom-reload-model")
	require.NoError(t, err)
	assert.Equal(t, 1.5, p.InputTokenPrice)

	// Corrupt config file -> Reload MUST fail closed without disturbing live state!
	require.NoError(t, os.WriteFile(cfgPath, []byte("invalid: [yaml: broken"), 0o600))
	require.Error(t, proxy.Reload(context.Background()))
	assert.True(t, proxy.hedgeExecutor.Policy().Enabled)
	assert.Equal(t, []string{"gpt-6.2-sol", "gemini-3.8-flash"}, proxy.resolveModelChain("gpt-6.2-sol"))
}

func TestProviderWiringAndDurableKeyPersistence(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	// Custom endpoint with missing env var must return error cleanly (no log.Fatalf).
	_, err := newCustomEndpoint("selfhost", "openai", "http://127.0.0.1:9999/v1", "OGEM_TEST_MISSING_ENV_VAR_XYZ", "selfhost")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OGEM_TEST_MISSING_ENV_VAR_XYZ")

	// Azure provider with deployment mapping
	azureEP, err := newEndpoint("azure", "eastus", &config.Config{
		AzureBaseUrl:     "https://example.openai.azure.com",
		AzureApiKey:      "az-key",
		AzureApiVersion:  "2025-04-01-preview",
		AzureDeployments: map[string]string{"gpt-6.2-sol": "prod-gpt62"},
	})
	require.NoError(t, err)
	assert.Equal(t, "azure", azureEP.Provider())
	assert.Equal(t, "eastus", azureEP.Region())
	require.NoError(t, azureEP.Shutdown())

	// HuggingFace provider
	hfEP, err := newEndpoint("huggingface", "huggingface", &config.Config{
		HuggingFaceApiKey:  "hf-key",
		HuggingFaceBaseUrl: "https://router.huggingface.co/hf-inference",
	})
	require.NoError(t, err)
	assert.Equal(t, "huggingface", hfEP.Provider())
	require.NoError(t, hfEP.Shutdown())

	// Bedrock provider
	brEP, err := newEndpoint("bedrock", "us-east-1", &config.Config{
		BedrockRegion:          "us-east-1",
		BedrockAccessKeyID:     "AKIAEXAMPLE",
		BedrockSecretAccessKey: "secret",
	})
	require.NoError(t, err)
	assert.Equal(t, "bedrock", brEP.Provider())
	assert.Equal(t, "us-east-1", brEP.Region())
	require.NoError(t, brEP.Shutdown())

	// Durable FileKeyStore via NewAuthManager survives restart!
	keyPath := filepath.Join(tmpDir, "keys.json")
	cfg := &config.Config{
		EnableVirtualKeys: true,
		KeyStorePath:      keyPath,
	}
	mgr1, err := NewAuthManager(cfg, nil, logger)
	require.NoError(t, err)
	created, err := mgr1.CreateKey(context.Background(), &auth.KeyRequest{Name: "persisted-key"})
	require.NoError(t, err)

	mgr2, err := NewAuthManager(cfg, nil, logger)
	require.NoError(t, err)
	loaded, err := mgr2.GetKeyByValue(context.Background(), created.Key)
	require.NoError(t, err)
	assert.Equal(t, created.ID, loaded.ID)
}
