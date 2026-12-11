package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/tenancy"
)

// fakeSharedStateManager implements state.Manager + state.RateLimitPeeker (non-*state.MemoryManager)
// to simulate multi-replica shared Valkey state deterministically in unit tests.
type fakeSharedStateManager struct {
	mu           sync.Mutex
	kv           map[string][]byte
	allowCalls   map[string]int
	canAllowOnly map[string]int
	disabled     map[string]time.Duration
	allowResult  func(prov, reg, model string) (bool, time.Duration, error)
}

func newFakeSharedStateManager() *fakeSharedStateManager {
	return &fakeSharedStateManager{
		kv:           make(map[string][]byte),
		allowCalls:   make(map[string]int),
		canAllowOnly: make(map[string]int),
		disabled:     make(map[string]time.Duration),
	}
}

func (f *fakeSharedStateManager) Allow(_ context.Context, prov, reg, model string, _ time.Duration) (bool, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := prov + "/" + reg + "/" + model
	f.allowCalls[key]++
	if f.allowResult != nil {
		return f.allowResult(prov, reg, model)
	}
	return true, 0, nil
}

func (f *fakeSharedStateManager) CanAllow(_ context.Context, prov, reg, model string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := prov + "/" + reg + "/" + model
	f.canAllowOnly[key]++
	if f.allowResult != nil {
		ok, _, err := f.allowResult(prov, reg, model)
		return ok, err
	}
	return true, nil
}

func (f *fakeSharedStateManager) Disable(_ context.Context, prov, reg, model string, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disabled[prov+"/"+reg+"/"+model] = d
	return nil
}

func (f *fakeSharedStateManager) SaveCache(_ context.Context, key string, value []byte, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(value))
	copy(cp, value)
	f.kv[key] = cp
	return nil
}

func (f *fakeSharedStateManager) LoadCache(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.kv[key]
	if !ok {
		return nil, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, nil
}

// stagingMockEndpoint implements AiEndpoint, BatchEndpoint, TextCompletionEndpoint, and FileStagingEndpoint.
type stagingMockEndpoint struct {
	flexMockEndpoint
	mu              sync.Mutex
	uploadedFiles   map[string][]byte
	uploadSeq       int
	failUpload      bool
	failDownload    bool
	batches         map[string]*openai.BatchObject
	ftJobs          map[string]*openai.FineTuningJob
	lastCreateBatch *openai.CreateBatchRequest
	lastCreateFTJob *openai.FineTuningJobRequest
	textCompFn      func(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error)
	embedFn         func(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error)
	pingErr         error
}

var (
	_ provider.BatchEndpoint          = (*stagingMockEndpoint)(nil)
	_ provider.TextCompletionEndpoint = (*stagingMockEndpoint)(nil)
	_ provider.FileStagingEndpoint    = (*stagingMockEndpoint)(nil)
)

func newStagingMockEndpoint(prov, reg string) *stagingMockEndpoint {
	return &stagingMockEndpoint{
		flexMockEndpoint: flexMockEndpoint{providerName: prov, regionName: reg},
		uploadedFiles:    make(map[string][]byte),
		batches:          make(map[string]*openai.BatchObject),
		ftJobs:           make(map[string]*openai.FineTuningJob),
	}
}

func (m *stagingMockEndpoint) Ping(_ context.Context) (time.Duration, error) {
	m.mu.Lock()
	err := m.pingErr
	m.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return 2 * time.Millisecond, nil
}

func (m *stagingMockEndpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if m.textCompFn != nil {
		return m.textCompFn(ctx, req)
	}
	return &openai.LegacyCompletionResponse{
		ID:     "cmpl-native",
		Object: "text_completion",
		Model:  req.Model,
		Choices: []openai.LegacyCompletionChoice{
			{Index: 0, Text: "native completion reply"},
		},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}, nil
}

func (m *stagingMockEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if m.embedFn != nil {
		return m.embedFn(ctx, req)
	}
	count := len(req.Input)
	if count == 0 {
		count = len(req.InputTokens)
	}
	if count == 0 {
		count = 1
	}
	data := make([]openai.EmbeddingObject, count)
	for i := 0; i < count; i++ {
		data[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Index:     clampInt32(int64(i)),
			Embedding: []float32{0.5, -0.25, 1.0},
		}
	}
	return &openai.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data:   data,
		Usage:  openai.EmbeddingUsage{PromptTokens: 12, TotalTokens: 12},
	}, nil
}

func (m *stagingMockEndpoint) UploadUpstreamFile(_ context.Context, _ string, _ string, content []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failUpload {
		return "", errors.New("upstream upload failed")
	}
	m.uploadSeq++
	id := fmt.Sprintf("upfile-%d", m.uploadSeq)
	cp := make([]byte, len(content))
	copy(cp, content)
	m.uploadedFiles[id] = cp
	return id, nil
}

func (m *stagingMockEndpoint) DownloadUpstreamFileContent(_ context.Context, upstreamFileID string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failDownload {
		return nil, errors.New("upstream download failed")
	}
	data, ok := m.uploadedFiles[upstreamFileID]
	if !ok {
		return nil, fmt.Errorf("upstream file %s not found", upstreamFileID)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

func (m *stagingMockEndpoint) CreateBatch(_ context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *req
	m.lastCreateBatch = &cp
	outID := "upfile-batch-out"
	errID := "upfile-batch-err"
	m.uploadedFiles[outID] = []byte(`{"custom_id":"r1","response":{"body":"ok"}}`)
	m.uploadedFiles[errID] = []byte(`{"custom_id":"r2","error":{"message":"err"}}`)
	b := &openai.BatchObject{
		ID:               fmt.Sprintf("batch_%d", len(m.batches)+1),
		Object:           "batch",
		Endpoint:         req.Endpoint,
		InputFileID:      req.InputFileID,
		CompletionWindow: req.CompletionWindow,
		Status:           "completed",
		OutputFileID:     &outID,
		ErrorFileID:      &errID,
	}
	m.batches[b.ID] = b
	return b, nil
}

func (m *stagingMockEndpoint) GetBatch(_ context.Context, batchID string) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[batchID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	cp := *b
	return &cp, nil
}

func (m *stagingMockEndpoint) ListBatches(_ context.Context, _ *string, _ *int32) (*openai.BatchListResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]openai.BatchObject, 0, len(m.batches))
	for _, b := range m.batches {
		out = append(out, *b)
	}
	return &openai.BatchListResponse{Object: "list", Data: out}, nil
}

func (m *stagingMockEndpoint) CancelBatch(_ context.Context, batchID string) (*openai.BatchObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[batchID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	b.Status = "cancelled"
	cp := *b
	return &cp, nil
}

func (m *stagingMockEndpoint) CreateFineTuningJob(_ context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *req
	m.lastCreateFTJob = &cp
	resID := "upfile-ft-result"
	m.uploadedFiles[resID] = []byte("step,loss\n1,0.42\n")
	job := &openai.FineTuningJob{
		ID:             fmt.Sprintf("ftjob-%d", len(m.ftJobs)+1),
		Object:         "fine_tuning.job",
		Model:          req.Model,
		Status:         "succeeded",
		TrainingFile:   req.TrainingFile,
		ValidationFile: req.ValidationFile,
		ResultFiles:    []string{resID},
	}
	m.ftJobs[job.ID] = job
	return job, nil
}

func (m *stagingMockEndpoint) GetFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.ftJobs[jobID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	cp := *j
	return &cp, nil
}

func (m *stagingMockEndpoint) ListFineTuningJobs(_ context.Context, _ *string, _ *int32) (*openai.FineTuningJobList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]openai.FineTuningJob, 0, len(m.ftJobs))
	for _, j := range m.ftJobs {
		out = append(out, *j)
	}
	return &openai.FineTuningJobList{Object: "list", Data: out}, nil
}

func (m *stagingMockEndpoint) CancelFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.ftJobs[jobID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	j.Status = "cancelled"
	cp := *j
	return &cp, nil
}

// 1. P1 #1: Authoritative multi-replica ValkeyKeyManager prevents key resurrection across replicas.
func TestCodex_P1_1_MultiReplicaValkeyKeyManagerNoResurrection(t *testing.T) {
	shared := newFakeSharedStateManager()
	cfg := &config.Config{EnableVirtualKeys: true}
	logger := zap.NewNop().Sugar()

	replicaA, err := NewAuthManager(cfg, shared, logger)
	require.NoError(t, err)
	replicaB, err := NewAuthManager(cfg, shared, logger)
	require.NoError(t, err)

	_, okA := replicaA.(*auth.ValkeyKeyManager)
	require.True(t, okA, "shared state manager must construct authoritative *auth.ValkeyKeyManager")
	_, okB := replicaB.(*auth.ValkeyKeyManager)
	require.True(t, okB)

	// Verify typed-nil *state.ValkeyManager is NOT treated as shared state.
	var typedNil *state.ValkeyManager
	assert.False(t, isSharedStateManager(typedNil))
	assert.False(t, isSharedStateManager(nil))

	key, err := replicaA.CreateKey(context.Background(), &auth.KeyRequest{Name: "multi-replica"})
	require.NoError(t, err)

	// Both replicas validate the created key.
	_, err = replicaB.ValidateKey(context.Background(), key.Key, "gpt-6.2-sol")
	require.NoError(t, err)

	// Replica A deletes (revokes) the key; Replica B attempts usage update & validation.
	require.NoError(t, replicaA.DeleteKey(context.Background(), key.ID))
	_ = replicaB.UpdateUsage(context.Background(), key.Key, 100, 0.01)

	// Revoked key MUST NEVER be resurrected on either replica!
	_, err = replicaB.ValidateKey(context.Background(), key.Key, "gpt-6.2-sol")
	assert.Error(t, err)
	_, err = replicaA.ValidateKey(context.Background(), key.Key, "gpt-6.2-sol")
	assert.Error(t, err)
}

// 2. P1 #3: Tenant admission, suspension, quota enforcement, and usage settlement on sync/stream/cache.
func TestCodex_P1_3_TenantAdmissionSuspensionAndSettlement(t *testing.T) {
	logger := zap.NewNop().Sugar()
	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"},
	}
	cfg := &config.Config{
		MasterApiKey:      "master",
		EnableVirtualKeys: true,
		EnableTenancyAPI:  true,
		EnableCache:       true,
		CacheTTL:          "5m",
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
							{Name: "gpt-6-luna", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
		},
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})
	tm := proxy.TenantManager()
	require.NotNil(t, tm)

	tenant := &tenancy.Tenant{
		ID:     "acme-corp",
		Name:   "Acme Corp",
		Type:   tenancy.TenantTypeEnterprise,
		Status: tenancy.TenantStatusActive,
		Limits: &tenancy.TenantLimits{
			RequestsPerHour: 2,
		},
		Settings: &tenancy.TenantSettings{
			AllowedModels: []string{"gpt-6.2-sol"},
		},
	}
	require.NoError(t, tm.CreateTenant(context.Background(), tenant))
	require.Equal(t, tenancy.TenantStatusActive, tenant.Status)

	vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:     "acme-vk",
		Metadata: map[string]string{"tenant_id": "acme-corp"},
	})
	require.NoError(t, err)

	// 1. Disallowed model for tenant -> 403 Forbidden (before upstream dispatch!)
	wDisallowed := httptest.NewRecorder()
	reqDisallowed := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`))
	reqDisallowed.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wDisallowed, reqDisallowed)
	assert.Equal(t, http.StatusForbidden, wDisallowed.Code)

	// 2. Allowed model -> 200 OK & records tenant usage
	wOK1 := httptest.NewRecorder()
	reqOK1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"first"}]}`))
	reqOK1.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wOK1, reqOK1)
	require.Equal(t, http.StatusOK, wOK1.Code)

	// Check /v1/auth/key surfaces bound tenant_id
	wKeyInfo := httptest.NewRecorder()
	reqKeyInfo := httptest.NewRequest(http.MethodGet, "/v1/auth/key", nil)
	reqKeyInfo.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleAuthKeyInfo)(wKeyInfo, reqKeyInfo)
	require.Equal(t, http.StatusOK, wKeyInfo.Code)
	assert.Contains(t, wKeyInfo.Body.String(), `"tenant_id":"acme-corp"`)

	// 3. Streaming request counts as 2nd request and settles usage
	wStream := httptest.NewRecorder()
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"second"}]}`))
	reqStream.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wStream, reqStream)
	require.Equal(t, http.StatusOK, wStream.Code)

	// 4. 3rd request exceeds tenant MaxRequestsPerHour=2 -> 429 Too Many Requests
	wQuota := httptest.NewRecorder()
	reqQuota := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"third"}]}`))
	reqQuota.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wQuota, reqQuota)
	assert.Equal(t, http.StatusTooManyRequests, wQuota.Code)

	// 5. Suspend tenant -> even cached requests are rejected with 403 Forbidden!
	suspTenant, err := tm.GetTenant(context.Background(), "acme-corp")
	require.NoError(t, err)
	suspTenant.Status = tenancy.TenantStatusSuspended
	require.NoError(t, tm.UpdateTenant(context.Background(), suspTenant))

	wSusp := httptest.NewRecorder()
	reqSusp := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"first"}]}`))
	reqSusp.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wSusp, reqSusp)
	assert.Equal(t, http.StatusForbidden, wSusp.Code)

	// 6. Verify user_id metadata & vk.ID tenant binding resolution + SetTenantManager
	require.NoError(t, tm.CreateTenant(context.Background(), &tenancy.Tenant{
		ID:     "user-tenant",
		Name:   "User Tenant",
		Type:   tenancy.TenantTypeEnterprise,
		Status: tenancy.TenantStatusActive,
	}))
	vkUser, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:     "u-vk",
		Metadata: map[string]string{"user_id": "user-tenant"},
	})
	require.NoError(t, err)
	assert.Equal(t, "user-tenant", proxy.resolveTenantID(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(vkUser))))

	proxy.SetTenantManager(tm)
	assert.Equal(t, tm, proxy.TenantManager())
	_ = logger
}

// 3. P1 #4: Atomic QuotaReserver concurrent admission, settlement, and release on failure.
func TestCodex_P1_4_AtomicQuotaReservationSettlementAndRelease(t *testing.T) {
	gate := make(chan struct{})
	var upstreamCalls atomic.Int32
	var failUpstream atomic.Bool

	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{
			providerName: "openai",
			regionName:   "openai",
			chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				upstreamCalls.Add(1)
				if failUpstream.Load() {
					return nil, &provider.HTTPStatusError{StatusCode: http.StatusInternalServerError, Message: "boom"}
				}
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				msg := "ok"
				return &openai.ChatCompletionResponse{
					Id:      "chatcmpl-quota",
					Object:  "chat.completion",
					Model:   req.Model,
					Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}}}},
					Usage:   openai.Usage{PromptTokens: 10, CompletionTokens: 15, TotalTokens: 25},
				}, nil
			},
		},
	}

	cfg := &config.Config{
		MasterApiKey:      "master",
		EnableVirtualKeys: true,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

	maxReqs := int64(1)
	vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:        "one-shot",
		MaxRequests: &maxReqs,
	})
	require.NoError(t, err)

	// 1. Pre-dispatch / upstream failure releases reservation cleanly (quota NOT burned!)
	failUpstream.Store(true)
	wFail := httptest.NewRecorder()
	reqFail := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"fail me"}]}`))
	reqFail.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wFail, reqFail)
	assert.Equal(t, http.StatusInternalServerError, wFail.Code)
	failUpstream.Store(false)

	// 2. Concurrent stampede: 8 goroutines race against MaxRequests=1 -> strictly 1 admitted, 7 rejected with 429!
	const workers = 8
	codes := make([]int, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"race"}]}`))
			req.Header.Set("Authorization", "Bearer "+vk.Key)
			proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
			codes[idx] = w.Code
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	okCount, rlCount := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusTooManyRequests:
			rlCount++
		}
	}
	assert.Equal(t, 1, okCount, "atomic QuotaReserver must admit strictly 1 concurrent request for MaxRequests=1")
	assert.Equal(t, workers-1, rlCount, "remaining concurrent callers must receive 429")

	updated, err := vkm.GetKey(context.Background(), vk.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.UsageStats)
	assert.Equal(t, int64(1), updated.UsageStats.TotalRequests)
	assert.Equal(t, int64(25), updated.UsageStats.TotalTokens)
}

// 4. P1 #5: Normalized route templates, authenticated subject, ClientIP, and TenantID in rate limiting.
func TestCodex_P1_5_NormalizedRouteTemplateAndScopedRateLimits(t *testing.T) {
	cases := map[string]string{
		"/v1/files/file-abc":                                "/v1/files/{id}",
		"/v1/files/file-abc/content":                        "/v1/files/{id}/content",
		"/v1/batches/batch_123":                             "/v1/batches/{id}",
		"/v1/batches/batch_123/cancel":                      "/v1/batches/{id}/cancel",
		"/v1/fine_tuning/jobs/ftjob-1":                      "/v1/fine_tuning/jobs/{id}",
		"/v1/fine_tuning/jobs/ftjob-1/cancel":               "/v1/fine_tuning/jobs/{id}/cancel",
		"/v1/responses/resp_999":                            "/v1/responses/{id}",
		"/v1/models/openai/gpt-oss-120b":                    "/v1/models/{id}",
		"/v1beta/models/gemini-3.8-flash:generateContent":   "/v1beta/models/{model}",
		"/v1/keys/vk-123":                                   "/v1/keys/{id}",
		"/tenants/acme":                                     "/tenants/{id}",
		"/tenants/acme/usage":                               "/tenants/{id}/usage",
		"/cache/stats/tenant/acme":                          "/cache/stats/tenant/{tenant_id}",
		"/cache/clear/tenant/acme":                          "/cache/clear/tenant/{tenant_id}",
		"/v1/routing/circuit-breakers/openai/us-east":       "/v1/routing/circuit-breakers/{provider}/{region}",
		"/v1/routing/circuit-breakers/openai/us-east/reset": "/v1/routing/circuit-breakers/{provider}/{region}/reset",
		"/v1/chat/completions?foo=bar":                      "/v1/chat/completions",
	}
	for raw, want := range cases {
		assert.Equal(t, want, normalizeRouteTemplate(raw), "path %q", raw)
	}

	logger := zap.NewNop().Sugar()
	rl := security.NewAdvancedRateLimiter(&security.RateLimitConfig{
		Enabled: true,
		EndpointLimits: map[string][]security.RateLimit{
			"/v1/files/{id}": {{
				Type:   security.RateLimitTypeRequests,
				Limit:  2,
				Window: time.Minute,
				Action: security.RateLimitActionBlock,
			}},
		},
	}, logger)
	defer func() { _ = rl.Close() }()

	proxy := &ModelProxy{rateLimiter: rl, logger: logger}
	handler := proxy.RateLimitMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Varying file IDs MUST share ONE normalized "/v1/files/{id}" bucket!
	for i, fid := range []string{"file-1", "file-2", "file-3"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/files/"+fid, nil)
		req.RemoteAddr = "203.0.113.5:9000"
		handler.ServeHTTP(w, req)
		if i < 2 {
			assert.Equal(t, http.StatusOK, w.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, w.Code)
		}
	}
}

// 5. P1 #7: Per-choice streaming output policy (n > 1), boundary overlap split keywords, & lookahead flush guardrails.
func TestCodex_P1_7_PerChoiceStreamOutputPolicyAndLookaheadFlush(t *testing.T) {
	t.Run("multi-choice n=2 redacts PII and checks guardrails on Choices[1]", func(t *testing.T) {
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				streamFn: func(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse, 4)
					errCh := make(chan error, 1)
					c0 := "Choice zero safe text " + strings.Repeat("a", 80)
					c1 := "Contact alice@example.com for details " + strings.Repeat("b", 80)
					stop := "stop"
					ch <- &openai.ChatCompletionStreamResponse{
						Id: "chatcmpl-multi",
						Choices: []openai.ChoiceDelta{
							{Index: 0, Delta: openai.MessageDelta{Content: &c0}},
							{Index: 1, Delta: openai.MessageDelta{Content: &c1}},
						},
					}
					ch <- &openai.ChatCompletionStreamResponse{
						Id: "chatcmpl-multi",
						Choices: []openai.ChoiceDelta{
							{Index: 0, FinishReason: &stop},
							{Index: 1, FinishReason: &stop},
						},
					}
					close(ch)
					close(errCh)
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			OgemApiKey:               "api-key",
			EnableStreamPIIRedaction: true,
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","n":2,"stream":true,"messages":[{"role":"user","content":"multi"}]}`))
		req.Header.Set("Authorization", "Bearer api-key")
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		assert.NotContains(t, body, "alice@example.com", "Choices[1] PII must be redacted")
		assert.Contains(t, body, "Choice zero safe text")
	})

	t.Run("banned keyword split across two stream deltas is caught by overlap window", func(t *testing.T) {
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse, 4)
					errCh := make(chan error, 1)
					p1 := "Hello forb"
					p2 := "idden-secret-token world"
					ch <- &openai.ChatCompletionStreamResponse{Id: "c1", Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p1}}}}
					ch <- &openai.ChatCompletionStreamResponse{Id: "c1", Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p2}}}}
					close(ch)
					close(errCh)
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			OgemApiKey: "api-key",
			Guardrails: &config.GuardrailsConfig{
				Enabled:         true,
				BlockedKeywords: []string{"forbidden-secret-token"},
				KeywordAction:   "block",
			},
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"split"}]}`))
		req.Header.Set("Authorization", "Bearer api-key")
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
		body := w.Body.String()
		assert.Contains(t, body, "content_policy_violation")
		assert.NotContains(t, body, "idden-secret-token")
		assert.NotContains(t, body, "[DONE]")
	})

	t.Run("short answer held entirely in redactor lookahead is caught on Flush by PhaseStream guardrail", func(t *testing.T) {
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse, 2)
					errCh := make(chan error, 1)
					short := "badsecret" // shorter than DefaultStreamLookaheadBytes
					ch <- &openai.ChatCompletionStreamResponse{Id: "c-short", Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &short}}}}
					close(ch)
					close(errCh)
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			OgemApiKey:               "api-key",
			EnableStreamPIIRedaction: true,
			Guardrails: &config.GuardrailsConfig{
				Enabled:         true,
				BlockedKeywords: []string{"badsecret"},
				KeywordAction:   "block",
			},
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"short"}]}`))
		req.Header.Set("Authorization", "Bearer api-key")
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
		// Caught BEFORE headers committed -> HTTP 422 JSON error, zero leaked text!
		assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
		assert.NotContains(t, w.Body.String(), "badsecret")
	})

	t.Run("overlap ActionMask masks boundary-split keyword cleanly", func(t *testing.T) {
		kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
			Keywords: []string{"secretword"},
			Action:   guardrails.ActionMask,
			Phases:   []guardrails.Phase{guardrails.PhaseStream},
		})
		require.NoError(t, err)
		pipeline := guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail)
		st := &choiceStreamPolicyState{}

		out1, err := applyStreamOutputPolicy(context.Background(), pipeline, "gpt-6.2-sol", "anon", st, "Hello sec")
		require.NoError(t, err)
		assert.Equal(t, "Hello sec", out1)

		out2, err := applyStreamOutputPolicy(context.Background(), pipeline, "gpt-6.2-sol", "anon", st, "retword done")
		require.NoError(t, err)
		assert.Contains(t, out2, guardrails.DefaultRedactionMask)
		assert.NotContains(t, out2, "retword")

		// Verify helper functions directly
		assert.Equal(t, "world", trimOverlapTail("hello world", 5))
		assert.Equal(t, 6, commonUTF8PrefixLen("Hello sec", "Hello [REDACTED]"))
		outDirect, err := evaluateStreamGuardrail(context.Background(), pipeline, "gpt-6.2-sol", "plain text")
		require.NoError(t, err)
		assert.Equal(t, "plain text", outDirect)
	})
}

// 6. P1 #8: Pre-call & post-call PII masking and guardrails on /v1/completions (native & chat-adapted).
func TestCodex_P1_8_CompletionsPreAndPostCallPolicies(t *testing.T) {
	var seenNativePrompt string
	nativeEP := newStagingMockEndpoint("openai", "openai")
	nativeEP.textCompFn = func(_ context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
		p, _ := req.PromptText()
		seenNativePrompt = p
		outText := "reply with bob@example.com"
		if strings.Contains(p, "trigger-post-block") {
			outText = "contains banned-output-word"
		}
		return &openai.LegacyCompletionResponse{
			ID:      "cmpl-1",
			Object:  "text_completion",
			Model:   req.Model,
			Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: outText}},
			Usage:   openai.Usage{PromptTokens: 8, CompletionTokens: 6, TotalTokens: 14},
		}, nil
	}

	var seenChatPrompt string
	chatOnlyEP := &flexMockEndpoint{
		providerName: "claude",
		regionName:   "claude",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			seenChatPrompt = *req.Messages[0].Content.String
			outText := "chat reply with carol@example.com"
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-1",
				Object:  "chat.completion",
				Model:   req.Model,
				Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &outText}}}},
				Usage:   openai.Usage{PromptTokens: 8, CompletionTokens: 6, TotalTokens: 14},
			}, nil
		},
	}

	cfg := &config.Config{
		OgemApiKey:       "api-key",
		EnablePIIMasking: true,
		Guardrails: &config.GuardrailsConfig{
			Enabled:         true,
			BlockedKeywords: []string{"banned-input-word", "banned-output-word"},
			KeywordAction:   "block",
		},
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
			"claude": {Regions: map[string]*ogem.RegionStatus{
				"claude": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{nativeEP, chatOnlyEP})

	// 1. Pre-call guardrail blocks banned keyword on /v1/completions before upstream
	wBlock := httptest.NewRecorder()
	reqBlock := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"please banned-input-word"}`))
	reqBlock.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleCompletions)(wBlock, reqBlock)
	assert.Equal(t, http.StatusBadRequest, wBlock.Code)

	// 2. Native TextCompletionEndpoint branch: masks inbound PII in prompt & suffix AND masks outbound PII
	wNative := httptest.NewRecorder()
	reqNative := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":["Email alice@example.com"],"suffix":"or dave@example.com"}`))
	reqNative.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleCompletions)(wNative, reqNative)
	require.Equal(t, http.StatusOK, wNative.Code)
	assert.NotContains(t, seenNativePrompt, "alice@example.com")
	assert.NotContains(t, wNative.Body.String(), "bob@example.com")

	// 3. Post-call guardrail blocks banned output on native completions -> 422
	wPostBlock := httptest.NewRecorder()
	reqPostBlock := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"trigger-post-block"}`))
	reqPostBlock.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleCompletions)(wPostBlock, reqPostBlock)
	assert.Equal(t, http.StatusUnprocessableEntity, wPostBlock.Code)

	// 4. Chat-adapter branch: masks inbound PII AND outbound PII
	wChat := httptest.NewRecorder()
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"claude-sonnet-5-5","prompt":"Send to eve@example.com"}`))
	reqChat.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleCompletions)(wChat, reqChat)
	require.Equal(t, http.StatusOK, wChat.Code)
	assert.NotContains(t, seenChatPrompt, "eve@example.com")
	assert.NotContains(t, wChat.Body.String(), "carol@example.com")
}

// 7. P1 #9 & P1 #29: Policy-versioned cache keys, post-policy on cache hit, cache-disable honoring, & canonical fields.
func TestCodex_P1_9_And_P1_29_CachePolicyVersionDisableAndCanonicalKeys(t *testing.T) {
	t.Run("EnableCache=false NEVER reads or writes deterministic temperature=0 state cache", func(t *testing.T) {
		ep := &mockChatEndpoint{}
		cfg := &config.Config{
			OgemApiKey:  "api-key",
			EnableCache: false,
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})
		for i := 1; i <= 2; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","temperature":0,"messages":[{"role":"user","content":"same"}]}`))
			req.Header.Set("Authorization", "Bearer api-key")
			proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "BYPASS", w.Header().Get("X-Ogem-Cache"))
			assert.Contains(t, w.Body.String(), fmt.Sprintf("reply-%d", i))
		}
		assert.Equal(t, 2, ep.calls)
	})

	t.Run("SetGuardrails invalidates cache via policy version and cache hit enforces output policy on deep copy", func(t *testing.T) {
		var calls int
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
					calls++
					msg := fmt.Sprintf("cached-secret-answer-%d", calls)
					return &openai.ChatCompletionResponse{
						Id:      fmt.Sprintf("chatcmpl-c-%d", calls),
						Object:  "chat.completion",
						Model:   req.Model,
						Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}}}},
						Usage:   openai.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
					}, nil
				},
			},
		}
		cfg := &config.Config{
			OgemApiKey:  "api-key",
			EnableCache: true,
			CacheTTL:    "5m",
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

		send := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","temperature":0,"messages":[{"role":"user","content":"hello"}]}`))
			req.Header.Set("Authorization", "Bearer api-key")
			proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
			return w
		}

		// 1st call misses -> upstream (calls=1)
		w1 := send()
		require.Equal(t, http.StatusOK, w1.Code)
		assert.Equal(t, "MISS", w1.Header().Get("X-Ogem-Cache"))
		assert.Equal(t, 1, calls)

		// 2nd call hits cache (calls still 1)
		w2 := send()
		require.Equal(t, http.StatusOK, w2.Code)
		assert.Equal(t, "HIT", w2.Header().Get("X-Ogem-Cache"))
		assert.Equal(t, 1, calls)

		// Now dynamically activate a post-call blocking guardrail -> policyVersion bumps!
		kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
			Keywords: []string{"cached-secret-answer"},
			Action:   guardrails.ActionBlock,
			Phases:   []guardrails.Phase{guardrails.PhasePostCall},
		})
		require.NoError(t, err)
		proxy.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail))

		// Must NOT serve stale un-checked cached entry; must miss & get blocked (422)!
		w3 := send()
		assert.Equal(t, http.StatusUnprocessableEntity, w3.Code)
		assert.Equal(t, 2, calls)
	})

	t.Run("canonical fields produce distinct deterministic cache keys", func(t *testing.T) {
		p := "hi"
		seed1, seed2 := int32(1), int32(2)
		base := &openai.ChatCompletionRequest{
			Model:    "gpt-6.2-sol",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &p}}},
			Seed:     &seed1,
		}
		diffSeed := *base
		diffSeed.Seed = &seed2
		diffTools := *base
		diffTools.Tools = []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "get_weather"}}}

		ctx := context.Background()
		k1, err := generateCacheKeyWithPolicy(ctx, base, "v1")
		require.NoError(t, err)
		k2, err := generateCacheKeyWithPolicy(ctx, base, "v2")
		require.NoError(t, err)
		k3, err := generateCacheKeyWithPolicy(ctx, &diffSeed, "v1")
		require.NoError(t, err)
		k4, err := generateCacheKeyWithPolicy(ctx, &diffTools, "v1")
		require.NoError(t, err)

		assert.NotEqual(t, k1, k2)
		assert.NotEqual(t, k1, k3)
		assert.NotEqual(t, k1, k4)
	})
}

// 8. P1 #10 & P1 #13: Aggregate-only /metrics default & zero-leak decode error classification.
func TestCodex_P1_10_And_P1_13_AggregateMetricsAndSafeDecodeLogging(t *testing.T) {
	// 1. Default PrometheusIncludeUserLabel=false emits user_id="aggregate" (zero per-key spend exposure)
	ep := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"}}
	cfg := &config.Config{
		MasterApiKey:      "master",
		EnableVirtualKeys: true,
		EnableMetrics:     true,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})
	vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "secret-tenant-key"})
	require.NoError(t, err)

	wChat := httptest.NewRecorder()
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`))
	reqChat.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wChat, reqChat)
	require.Equal(t, http.StatusOK, wChat.Code)

	wMet := httptest.NewRecorder()
	proxy.HandleMetrics(wMet, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, wMet.Code)
	assert.Contains(t, wMet.Body.String(), `user_id="aggregate"`)
	assert.NotContains(t, wMet.Body.String(), vk.ID, "public /metrics must NOT expose virtual key IDs by default")

	// 2. P1 #13: Safe decode error logging never logs raw malformed JSON prompt/secret payloads
	core, logs := observer.New(zap.WarnLevel)
	obsLogger := zap.New(core).Sugar()
	proxy.logger = obsLogger

	rawMalformedBody := `{"model": 12345, "prompt_body": "SENSITIVE_RAW_PAYLOAD_999"}`
	wBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(rawMalformedBody))
	proxy.HandleChatCompletions(wBad, reqBad)
	assert.Equal(t, http.StatusBadRequest, wBad.Code)
	for _, entry := range logs.All() {
		assert.NotContains(t, fmt.Sprint(entry.ContextMap()), "SENSITIVE_RAW_PAYLOAD_999")
	}

	assert.Equal(t, "none", classifyDecodeError(nil))
	assert.Contains(t, classifyDecodeError(&json.SyntaxError{Offset: 4}), "json_syntax_error_offset_4")
	assert.Contains(t, classifyDecodeError(&stdjson.SyntaxError{Offset: 7}), "json_syntax_error_offset_7")
	assert.Equal(t, "json_type_mismatch:model", classifyDecodeError(&json.UnmarshalTypeError{Field: "model"}))
	assert.Equal(t, "json_type_mismatch", classifyDecodeError(&stdjson.UnmarshalTypeError{}))
	assert.Equal(t, "json_type_mismatch:age", classifyDecodeError(&stdjson.UnmarshalTypeError{Field: "age"}))
	assert.Equal(t, "json_unexpected_eof", classifyDecodeError(io.ErrUnexpectedEOF))
	assert.Equal(t, "json_decode_error", classifyDecodeError(errors.New("raw secret snippet")))
}

// 9. P1 #16: Ingress body-phase read deadline rejects slow-body clients with 408 Request Timeout.
func TestCodex_P1_16_SlowBodyReadDeadlineTimeout(t *testing.T) {
	orig := bodyReadTimeout
	bodyReadTimeout = 80 * time.Millisecond
	t.Cleanup(func() { bodyReadTimeout = orig })

	proxy := &ModelProxy{logger: zap.NewNop().Sugar()}
	srv := httptest.NewServer(http.HandlerFunc(proxy.HandleCostEstimate))
	defer srv.Close()

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`{"model":"gpt-6.2-sol"`)) // incomplete body, stalls
		time.Sleep(300 * time.Millisecond)
		_ = pw.Close()
	}()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/cost/estimate", pr)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)

	// Verify Anthropic & Gemini timeout error writers
	type fakeTimeoutErr struct{}
	wA := httptest.NewRecorder()
	writeAnthropicBodyReadError(wA, context.DeadlineExceeded)
	assert.Equal(t, http.StatusRequestTimeout, wA.Code)
	wG := httptest.NewRecorder()
	writeGeminiBodyReadError(wG, context.DeadlineExceeded)
	assert.Equal(t, http.StatusRequestTimeout, wG.Code)
	_ = fakeTimeoutErr{}
}

// 10. P1 #18 & P1 #19: HalfOpen probe release on neutral exits, typed rate-limit & Retry-After honoring, 400 client error isolation.
func TestCodex_P1_18_And_P1_19_HalfOpenProbeReleaseAndTypedRateLimit(t *testing.T) {
	// 1. HalfOpen probe released on local rate-limit rejection (NEVER wedged in HalfOpen!)
	shared := newFakeSharedStateManager()
	blockLocal := true
	shared.allowResult = func(_, _, _ string) (bool, time.Duration, error) {
		if blockLocal {
			return false, 0, nil
		}
		return true, 0, nil
	}

	var calls int
	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{
			providerName: "openai",
			regionName:   "us-east",
			chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				calls++
				msg := "recovered"
				return &openai.ChatCompletionResponse{
					Id:      "chatcmpl-rec",
					Object:  "chat.completion",
					Model:   req.Model,
					Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}}}},
				}, nil
			},
		},
	}

	cb := routing.NewCircuitBreakerRegistry(routing.BreakerConfig{
		Enabled:             true,
		FailureThreshold:    1,
		SuccessThreshold:    1,
		OpenTimeout:         20 * time.Millisecond,
		HalfOpenMaxInFlight: 1,
	})
	cb.RecordFailure("openai", "us-east")
	require.Equal(t, routing.BreakerOpen, cb.State("openai", "us-east"))
	time.Sleep(30 * time.Millisecond)

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"us-east": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
		stateManager:    shared,
		circuitBreakers: cb,
		logger:          zap.NewNop().Sugar(),
	}

	// Local rate limit rejects -> acquires HalfOpen probe then immediately releases it!
	pStr := "probe"
	_, _, err := proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &pStr}}},
	}, "/v1/chat/completions")
	require.Error(t, err)
	assert.Equal(t, 0, calls)

	// Once local rate limit clears, the HalfOpen probe slot MUST still be available and close the circuit!
	blockLocal = false
	resp, _, err := proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &pStr}}},
	}, "/v1/chat/completions")
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 1, calls)
	assert.Equal(t, routing.BreakerClosed, cb.State("openai", "us-east"))

	// 2. P1 #19: 400 context_length_exceeded is NOT a rate limit, does NOT trip breaker, does NOT disable endpoint!
	ctxLenErr := &provider.HTTPStatusError{
		StatusCode: http.StatusBadRequest,
		Code:       "context_length_exceeded",
		Message:    "maximum context length exceeded",
	}
	assert.False(t, isRateLimitError(ctxLenErr))
	assert.False(t, isCircuitBreakerFailure(ctxLenErr))

	ep.chatFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, ctxLenErr
	}
	_, _, err = proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &pStr}}},
	}, "/v1/chat/completions")
	require.Error(t, err)
	var badReq BadRequestError
	assert.ErrorAs(t, err, &badReq)
	assert.Equal(t, routing.BreakerClosed, cb.State("openai", "us-east"), "400 client error must NOT trip breaker")
	assert.Empty(t, shared.disabled, "400 client error must NOT put shared endpoint into cooldown")

	// 3. P1 #19: 429 with Retry-After honors parsed cooldown duration (clamped to [1s, 5m])
	rlErr := &provider.HTTPStatusError{
		StatusCode: http.StatusTooManyRequests,
		Code:       "rate_limit_exceeded",
		RetryAfter: 17 * time.Second,
	}
	ep.chatFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, rlErr
	}
	_, _, err = proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &pStr}}},
	}, "/v1/chat/completions")
	require.Error(t, err)
	var rlOut RateLimitError
	assert.ErrorAs(t, err, &rlOut)
	assert.Equal(t, 17*time.Second, shared.disabled["openai/us-east/gpt-6.2-sol"])
	assert.Equal(t, routing.BreakerClosed, cb.State("openai", "us-east"))

	assert.Equal(t, defaultRateLimitCooldown, clampRateLimitCooldown(0))
	assert.Equal(t, minRateLimitCooldown, clampRateLimitCooldown(100*time.Millisecond))
	assert.Equal(t, maxRateLimitCooldown, clampRateLimitCooldown(10*time.Minute))
}

// 11. P1 #20, P2 #6, P2 #7: Atomic transactional Reload, real /readyz, atomic pricing swap/revert, & live CacheAPI swap.
func TestCodex_P1_20_P2_6_P2_7_AtomicReloadReadyzPricingAndCacheAPI(t *testing.T) {
	t.Cleanup(cost.ResetDefaultCatalog)

	tmpDir := t.TempDir()
	priceFile := filepath.Join(tmpDir, "pricing.json")
	require.NoError(t, os.WriteFile(priceFile, []byte(`{"gpt-6.2-sol":{"input_token_price":42.5,"output_token_price":85.0}}`), 0o600))

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	validYAML := fmt.Sprintf(`
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: %q
pricing_file: %q
enable_cache: true
enable_cache_api: true
circuit_breaker:
  enabled: true
  failure_threshold: 1
  open_timeout: "1m"
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
            max_requests_per_minute: 6000
`, tmpDir, priceFile)
	require.NoError(t, os.WriteFile(cfgPath, []byte(validYAML), 0o600))
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	cfg, err := config.LoadConfig(cfgPath, logger)
	require.NoError(t, err)
	proxy, err := NewProxyServer(sm, cleanup, cfg, auth.NewMemoryManager(), logger)
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.SetConfigPath(cfgPath)

	// Custom pricing applied after successful startup
	pCustom, err := cost.GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 42.5, pCustom.InputTokenPrice, 1e-6)

	// Wire CacheAPI
	cacheAPI := cache.NewCacheAPI(nil, proxy.MasterGuard(), logger)
	proxy.SetCacheAPI(cacheAPI)

	// 1. /readyz -> 200 when endpoint live & routable
	wReady := httptest.NewRecorder()
	proxy.HandleReadyz(wReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, wReady.Code)

	// 2. Trip circuit Open -> /readyz MUST return 503!
	proxy.CircuitBreakers().RecordFailure("openai", "openai")
	wOpen := httptest.NewRecorder()
	proxy.HandleReadyz(wOpen, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, wOpen.Code)

	// Reset circuit, mark ping-unhealthy -> /readyz MUST return 503!
	proxy.CircuitBreakers().Reset("openai", "openai")
	proxy.setEndpointPingHealth("openai", "openai", false)
	wPingBad := httptest.NewRecorder()
	proxy.HandleReadyz(wPingBad, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, wPingBad.Code)
	proxy.setEndpointPingHealth("openai", "openai", true)

	// 3. Reload with ALL configured endpoints failing construction -> MUST ABORT and preserve live endpoints & pricing!
	brokenEndpointsYAML := fmt.Sprintf(`
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: %q
providers:
  unsupported_provider_xyz:
    regions:
      r1:
        models:
          - name: ghost
`, tmpDir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(brokenEndpointsYAML), 0o600))
	err = proxy.Reload(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reload aborted")
	assert.Len(t, proxy.snapshotEndpoints(), 1, "live working endpoint must remain untouched after aborted reload")

	pStillCustom, err := cost.GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.InDelta(t, 42.5, pStillCustom.InputTokenPrice, 1e-6, "aborted reload must NOT alter live pricing")

	// 4. Reload with pricing_file REMOVED -> reverts cleanly to built-in default pricing & swaps CacheManager!
	revertedYAML := fmt.Sprintf(`
retry_interval: "1m"
ping_interval: "0"
file_storage_dir: %q
enable_cache: false
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
            max_requests_per_minute: 6000
`, tmpDir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(revertedYAML), 0o600))
	require.NoError(t, proxy.Reload(context.Background()))

	pReverted, err := cost.GetModelPricing("gpt-6.2-sol")
	require.NoError(t, err)
	assert.NotEqual(t, 42.5, pReverted.InputTokenPrice, "removing pricing_file must revert to built-in defaults")
}

// 12. P1 #23 & P1 #30: Always settle interrupted stream usage & pre-commit vs post-commit stream errors.
func TestCodex_P1_23_And_P1_30_InterruptedStreamSettlementAndFailover(t *testing.T) {
	t.Run("mid-stream error after commit settles partial usage and omits fake [DONE]", func(t *testing.T) {
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse)
					errCh := make(chan error, 1)
					go func() {
						defer close(ch)
						defer close(errCh)
						partial := "Partial generated tokens from upstream model"
						ch <- &openai.ChatCompletionStreamResponse{
							Id:      "chatcmpl-partial",
							Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &partial}}},
						}
						// Wait briefly so the server writes the first chunk before the stream truncates.
						time.Sleep(10 * time.Millisecond)
						errCh <- provider.ErrStreamTruncated
					}()
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			MasterApiKey:      "master",
			EnableVirtualKeys: true,
			EnableTenancyAPI:  true,
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})
		require.NoError(t, proxy.TenantManager().CreateTenant(context.Background(), &tenancy.Tenant{
			ID:     "stream-tenant",
			Name:   "Stream Tenant",
			Type:   tenancy.TenantTypeEnterprise,
			Status: tenancy.TenantStatusActive,
		}))

		vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
			Name:     "stream-key",
			Metadata: map[string]string{"tenant_id": "stream-tenant"},
		})
		require.NoError(t, err)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"tell me a long story"}]}`))
		req.Header.Set("Authorization", "Bearer "+vk.Key)
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)

		body := w.Body.String()
		assert.Contains(t, body, "Partial generated tokens")
		assert.Contains(t, body, "stream_truncated")
		assert.NotContains(t, body, "data: [DONE]", "post-commit stream error must NEVER write fake [DONE]")

		updated, err := vkm.GetKey(context.Background(), vk.ID)
		require.NoError(t, err)
		require.NotNil(t, updated.UsageStats)
		assert.Equal(t, int64(1), updated.UsageStats.TotalRequests)
		assert.Greater(t, updated.UsageStats.TotalTokens, int64(0), "interrupted stream MUST settle consumed tokens")
	})

	t.Run("client disconnect mid-stream still settles usage via background context", func(t *testing.T) {
		sentFirst := make(chan struct{})
		ep := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "openai",
				streamFn: func(ctx context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse, 2)
					errCh := make(chan error, 1)
					go func() {
						defer close(ch)
						defer close(errCh)
						tok := "some streamed words before disconnect"
						ch <- &openai.ChatCompletionStreamResponse{
							Id:      "chatcmpl-disc",
							Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &tok}}},
						}
						close(sentFirst)
						<-ctx.Done()
					}()
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			MasterApiKey:      "master",
			EnableVirtualKeys: true,
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})
		vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "disc-key"})
		require.NoError(t, err)

		reqCtx, cancel := context.WithCancel(context.Background())
		go func() {
			<-sentFirst
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"stream then cancel"}]}`)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+vk.Key)
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)

		updated, err := vkm.GetKey(context.Background(), vk.ID)
		require.NoError(t, err)
		require.NotNil(t, updated.UsageStats)
		assert.Equal(t, int64(1), updated.UsageStats.TotalRequests)
		assert.Greater(t, updated.UsageStats.TotalTokens, int64(0))
	})

	t.Run("pre-commit stream error fails over cleanly to backup endpoint", func(t *testing.T) {
		badEP := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "us-east",
				streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse)
					errCh := make(chan error, 1)
					close(ch)
					errCh <- provider.ErrStreamIdleTimeout
					close(errCh)
					return ch, errCh
				},
			},
		}
		goodEP := &gatewayTestEndpoint{
			flexMockEndpoint: flexMockEndpoint{
				providerName: "openai",
				regionName:   "us-west",
				streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
					ch := make(chan *openai.ChatCompletionStreamResponse, 2)
					errCh := make(chan error, 1)
					okTxt := "backup stream winner"
					ch <- &openai.ChatCompletionStreamResponse{Id: "c-ok", Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &okTxt}}}}
					close(ch)
					close(errCh)
					return ch, errCh
				},
			},
		}

		cfg := &config.Config{
			OgemApiKey: "api-key",
			Providers: ogem.ProvidersStatus{
				"openai": {Regions: map[string]*ogem.RegionStatus{
					"us-east": {Latency: 1 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
					"us-west": {Latency: 5 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
				}},
			},
		}
		proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{badEP, goodEP})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"failover"}]}`))
		req.Header.Set("Authorization", "Bearer api-key")
		proxy.HandleAuthentication(proxy.HandleChatCompletions)(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "backup stream winner")
		assert.Contains(t, w.Body.String(), "data: [DONE]")
	})
}

// 13. P1 #24 & P2 #11: Realtime GA handshake (no hardcoded OpenAI-Beta), RealtimeHeaders, auth, & UsageHook settlement.
func TestCodex_P1_24_And_P2_11_RealtimeGAHandshakeAndUsageSettlement(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var capturedHeaders http.Header
	var capturedQuery url.Values
	var headersMu sync.Mutex

	upstreamWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headersMu.Lock()
		capturedHeaders = r.Header.Clone()
		capturedQuery = r.URL.Query()
		headersMu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// Emit a response.done event with usage metadata so UsageHook fires!
		doneEvt := `{"type":"response.done","response":{"id":"resp_rt_1","usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150,"input_token_details":{"cached_tokens":10}}}}`
		_ = conn.WriteMessage(websocket.TextMessage, []byte(doneEvt))
		_, _, _ = conn.ReadMessage()
	}))
	defer upstreamWS.Close()

	wsURL := "ws" + strings.TrimPrefix(upstreamWS.URL, "http") + "/v1/realtime"
	cfg := &config.Config{
		MasterApiKey:                 "master",
		OpenAiApiKey:                 "test-upstream-value",
		EnableVirtualKeys:            true,
		EnableTenancyAPI:             true,
		EnableMetrics:                true,
		EnableRealtime:               true,
		RealtimeUpstreamURL:          wsURL,
		RealtimeAllowPrivateNetworks: true,
		RealtimeHeaders:              map[string]string{"X-Realtime-Custom": "custom-val"},
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, nil)
	require.NoError(t, proxy.TenantManager().CreateTenant(context.Background(), &tenancy.Tenant{
		ID:     "rt-tenant",
		Name:   "RT Tenant",
		Type:   tenancy.TenantTypeEnterprise,
		Status: tenancy.TenantStatusActive,
	}))

	vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:     "rt-key",
		Models:   []string{"gpt-realtime"},
		Metadata: map[string]string{"tenant_id": "rt-tenant"},
	})
	require.NoError(t, err)

	// Disallowed model rejected before WS upgrade -> 403
	wForbid := httptest.NewRecorder()
	reqForbid := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-6.2-sol", nil)
	reqForbid.Header.Set("Authorization", "Bearer "+vk.Key)
	proxy.HandleAuthentication(proxy.HandleRealtime)(wForbid, reqForbid)
	assert.Equal(t, http.StatusForbidden, wForbid.Code)

	// Authorized WS session succeeds with GA handshake (no OpenAI-Beta!) and settles RealtimeUsage!
	proxySrv := httptest.NewServer(proxy.HandleAuthentication(proxy.HandleRealtime))
	defer proxySrv.Close()

	dialURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/v1/realtime?model=gpt-realtime"
	clientHeaders := http.Header{"Authorization": {"Bearer " + vk.Key}}
	clientConn, resp, err := websocket.DefaultDialer.Dial(dialURL, clientHeaders)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	_, msg, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(msg), "response.done")
	_ = clientConn.Close()

	headersMu.Lock()
	assert.Empty(t, capturedHeaders.Get("OpenAI-Beta"), "GA handshake must NOT inject hardcoded OpenAI-Beta header")
	assert.Equal(t, "custom-val", capturedHeaders.Get("X-Realtime-Custom"))
	assert.Equal(t, "Bearer test-upstream-value", capturedHeaders.Get("Authorization"))
	assert.Equal(t, "gpt-realtime", capturedQuery.Get("model"))
	headersMu.Unlock()

	// Wait briefly for async UsageHook settlement
	require.Eventually(t, func() bool {
		k, gErr := vkm.GetKey(context.Background(), vk.ID)
		return gErr == nil && k.UsageStats != nil && k.UsageStats.TotalTokens >= 150
	}, 2*time.Second, 15*time.Millisecond)

	assert.GreaterOrEqual(t, proxy.Stats().TotalTokens, int64(150))
}

// 14. P1 #25: Provider-aware cost calculation bills $0.00 for local ollama across chat, stream, completions, embeddings.
func TestCodex_P1_25_ProviderAwareLocalZeroCost(t *testing.T) {
	ollamaEP := newStagingMockEndpoint("ollama", "local")
	ollamaEP.chatFn = func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		msg := "local reply"
		return &openai.ChatCompletionResponse{
			Id:      "chatcmpl-local",
			Object:  "chat.completion",
			Model:   req.Model,
			Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}}}},
			Usage:   openai.Usage{PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000},
		}, nil
	}
	ollamaEP.streamFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		txt := "local stream"
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "chatcmpl-local-s",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &txt}}},
			Usage:   &openai.Usage{PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000},
		}
		close(ch)
		close(errCh)
		return ch, errCh
	}

	cfg := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"ollama": {Regions: map[string]*ogem.RegionStatus{
				"local": {Models: []*ogem.SupportedModel{
					{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
					{Name: "text-embedding-3-small", MaxRequestsPerMinute: 6000},
				}},
			}},
		},
	}
	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ollamaEP})

	// Chat -> $0.000000
	wChat := httptest.NewRecorder()
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`))
	reqChat.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wChat, reqChat)
	require.Equal(t, http.StatusOK, wChat.Code)
	assert.Equal(t, "0.000000", wChat.Header().Get("X-Ogem-Cost-USD"))

	// Completions -> $0.000000
	wCmp := httptest.NewRecorder()
	reqCmp := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi"}`))
	reqCmp.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleCompletions)(wCmp, reqCmp)
	require.Equal(t, http.StatusOK, wCmp.Code)
	assert.Equal(t, "0.000000", wCmp.Header().Get("X-Ogem-Cost-USD"))

	// Embeddings -> $0.000000
	wEmb := httptest.NewRecorder()
	reqEmb := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
	reqEmb.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleEmbeddings)(wEmb, reqEmb)
	require.Equal(t, http.StatusOK, wEmb.Code)
	assert.Equal(t, "0.000000", wEmb.Header().Get("X-Ogem-Cost-USD"))

	// Stream -> total cost remains 0.0
	wStr := httptest.NewRecorder()
	reqStr := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqStr.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wStr, reqStr)
	require.Equal(t, http.StatusOK, wStr.Code)
	assert.Equal(t, 0.0, proxy.Stats().TotalCostUSD)
}

// 15. P1 #31: End-to-end upstream file staging for Batch and Fine-Tuning jobs with durable mapping & tenant isolation.
func TestCodex_P1_31_UpstreamFileStagingForBatchesAndFineTuning(t *testing.T) {
	stagingEP := newStagingMockEndpoint("openai", "openai")
	storageDir := t.TempDir()
	cfg := &config.Config{
		MasterApiKey:      "master",
		EnableVirtualKeys: true,
		FileStorageDir:    storageDir,
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{stagingEP})
	keyA, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	keyB, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	uploadLocal := func(key, filename, purpose, content string) string {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		require.NoError(t, mw.WriteField("purpose", purpose))
		fw, err := mw.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = fw.Write([]byte(content))
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/files", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+key)
		proxy.HandleAuthentication(proxy.HandleFilesUpload)(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var f openai.File
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &f))
		return f.ID
	}

	// 1. Batch job creation stages local file -> upstream ID, rewrites output/error files into Tenant A's local namespace!
	batchLocalID := uploadLocal(keyA.Key, "batch.jsonl", "batch", `{"custom_id":"r1"}`)
	wBatch := httptest.NewRecorder()
	reqBatch := httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h"}`, batchLocalID)))
	reqBatch.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleBatchesCreate)(wBatch, reqBatch)
	require.Equal(t, http.StatusOK, wBatch.Code)

	require.NotNil(t, stagingEP.lastCreateBatch)
	assert.True(t, strings.HasPrefix(stagingEP.lastCreateBatch.InputFileID, "upfile-"), "upstream must receive staged file ID")

	var batchResp openai.BatchObject
	require.NoError(t, json.Unmarshal(wBatch.Body.Bytes(), &batchResp))
	assert.Equal(t, batchLocalID, batchResp.InputFileID, "response must rewrite input_file_id back to caller's local ID")
	require.NotNil(t, batchResp.OutputFileID)
	assert.True(t, strings.HasPrefix(*batchResp.OutputFileID, "file-"), "output_file_id must be staged into caller's local namespace")
	require.NotNil(t, batchResp.ErrorFileID)
	assert.True(t, strings.HasPrefix(*batchResp.ErrorFileID, "file-"))

	// Tenant A can download the staged output file content via /v1/files/{id}/content; Tenant B gets 404!
	wOutA := httptest.NewRecorder()
	reqOutA := httptest.NewRequest(http.MethodGet, "/v1/files/"+*batchResp.OutputFileID+"/content", nil)
	reqOutA.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleFilesContent)(wOutA, reqOutA)
	require.Equal(t, http.StatusOK, wOutA.Code)
	assert.Contains(t, wOutA.Body.String(), `"custom_id":"r1"`)

	wOutB := httptest.NewRecorder()
	reqOutB := httptest.NewRequest(http.MethodGet, "/v1/files/"+*batchResp.OutputFileID+"/content", nil)
	reqOutB.Header.Set("Authorization", "Bearer "+keyB.Key)
	proxy.HandleAuthentication(proxy.HandleFilesContent)(wOutB, reqOutB)
	assert.Equal(t, http.StatusNotFound, wOutB.Code)

	// GET / LIST / CANCEL batch also return caller-scoped IDs
	wGetB := httptest.NewRecorder()
	reqGetB := httptest.NewRequest(http.MethodGet, "/v1/batches/"+batchResp.ID, nil)
	reqGetB.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleBatchesGet)(wGetB, reqGetB)
	require.Equal(t, http.StatusOK, wGetB.Code)
	assert.Contains(t, wGetB.Body.String(), batchLocalID)

	wListB := httptest.NewRecorder()
	reqListB := httptest.NewRequest(http.MethodGet, "/v1/batches", nil)
	reqListB.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleBatchesList)(wListB, reqListB)
	require.Equal(t, http.StatusOK, wListB.Code)
	assert.Contains(t, wListB.Body.String(), batchLocalID)

	wCancelB := httptest.NewRecorder()
	reqCancelB := httptest.NewRequest(http.MethodPost, "/v1/batches/"+batchResp.ID+"/cancel", nil)
	reqCancelB.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleBatchesCancel)(wCancelB, reqCancelB)
	require.Equal(t, http.StatusOK, wCancelB.Code)

	// 2. Fine-tuning job stages training + validation files and rewrites result_files into local namespace
	trainLocalID := uploadLocal(keyA.Key, "train.jsonl", "fine-tune", `{"messages":[]}`)
	valLocalID := uploadLocal(keyA.Key, "val.jsonl", "fine-tune", `{"messages":[]}`)

	wFT := httptest.NewRecorder()
	reqFT := httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-sol","training_file":%q,"validation_file":%q}`, trainLocalID, valLocalID)))
	reqFT.Header.Set("Authorization", "Bearer "+keyA.Key)
	proxy.HandleAuthentication(proxy.HandleFineTuningJobCreate)(wFT, reqFT)
	require.Equal(t, http.StatusOK, wFT.Code)

	require.NotNil(t, stagingEP.lastCreateFTJob)
	assert.True(t, strings.HasPrefix(stagingEP.lastCreateFTJob.TrainingFile, "upfile-"))
	require.NotNil(t, stagingEP.lastCreateFTJob.ValidationFile)
	assert.True(t, strings.HasPrefix(*stagingEP.lastCreateFTJob.ValidationFile, "upfile-"))

	var ftResp openai.FineTuningJob
	require.NoError(t, json.Unmarshal(wFT.Body.Bytes(), &ftResp))
	assert.Equal(t, trainLocalID, ftResp.TrainingFile)
	require.NotNil(t, ftResp.ValidationFile)
	assert.Equal(t, valLocalID, *ftResp.ValidationFile)
	require.Len(t, ftResp.ResultFiles, 1)
	assert.True(t, strings.HasPrefix(ftResp.ResultFiles[0], "file-"))

	// Verify mappings persisted cleanly to disk and reload cleanly
	reloadedMap := newUpstreamFileMappingStore(filepath.Join(storageDir, "upstream_file_mappings.json"))
	upID, ok := reloadedMap.LookupUpstream("openai", "openai", trainLocalID)
	assert.True(t, ok)
	assert.Equal(t, stagingEP.lastCreateFTJob.TrainingFile, upID)

	// Verify upload/download failure handling does not leak raw upstream IDs
	stagingEP.failDownload = true
	noLeakID := "upfile-unseen-999"
	rewritten := proxy.rewriteBatchObjectFiles(context.Background(), files.OwnerScope(keyA.ID), keyA.ID, stagingEP, &openai.BatchObject{
		ID:           "b-fail",
		OutputFileID: &noLeakID,
		ErrorFileID:  &noLeakID,
	})
	assert.Nil(t, rewritten.OutputFileID)
	assert.Nil(t, rewritten.ErrorFileID)
	stagingEP.failDownload = false
}

// 16. P1 #32: Embeddings wire unions end-to-end (scalar string, []string, []int, [][]int, base64 encoding_format).
func TestCodex_P1_32_EmbeddingsWireUnionsAndBase64(t *testing.T) {
	embEP := newStagingMockEndpoint("openai", "openai")
	cfg := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "text-embedding-3-small", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{embEP})

	// 1. Scalar string + encoding_format="base64" (Python openai SDK default!)
	wB64 := httptest.NewRecorder()
	reqB64 := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello world","encoding_format":"base64"}`))
	reqB64.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleEmbeddings)(wB64, reqB64)
	require.Equal(t, http.StatusOK, wB64.Code)

	var rawWire struct {
		Data []struct {
			Embedding string `json:"embedding"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(wB64.Body.Bytes(), &rawWire))
	require.Len(t, rawWire.Data, 1)
	decoded, err := base64.StdEncoding.DecodeString(rawWire.Data[0].Embedding)
	require.NoError(t, err)
	require.Len(t, decoded, 12) // 3 float32 values = 12 bytes IEEE-754 LE
	assert.InDelta(t, 0.5, float64(math.Float32frombits(binary.LittleEndian.Uint32(decoded[0:4]))), 1e-6)
	assert.InDelta(t, -0.25, float64(math.Float32frombits(binary.LittleEndian.Uint32(decoded[4:8]))), 1e-6)
	assert.InDelta(t, 1.0, float64(math.Float32frombits(binary.LittleEndian.Uint32(decoded[8:12]))), 1e-6)

	// 2. Token ID array []int and nested [][]int accepted cleanly!
	for _, body := range []string{
		`{"model":"text-embedding-3-small","input":[101, 202, 303],"encoding_format":"float"}`,
		`{"model":"text-embedding-3-small","input":[[101, 202],[303, 404]]}`,
	} {
		wTok := httptest.NewRecorder()
		reqTok := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body))
		reqTok.Header.Set("Authorization", "Bearer api-key")
		proxy.HandleAuthentication(proxy.HandleEmbeddings)(wTok, reqTok)
		require.Equal(t, http.StatusOK, wTok.Code, "body: %s", body)
	}

	// 3. Invalid encoding_format -> 400
	wBadFmt := httptest.NewRecorder()
	reqBadFmt := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi","encoding_format":"int8"}`))
	reqBadFmt.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleEmbeddings)(wBadFmt, reqBadFmt)
	assert.Equal(t, http.StatusBadRequest, wBadFmt.Code)
}

// 17. P1 #33: Fail-closed explicit SafetySettings routing on Gemini v1beta (sync & stream).
func TestCodex_P1_33_GeminiSafetySettingsFailClosed(t *testing.T) {
	openAIEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"}}
	vertexEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "vertex", regionName: "us-central1"}}

	// 1. Only non-Gemini backend -> explicit safetySettings MUST fail closed with 400 INVALID_ARGUMENT (sync & stream)!
	cfgNonGem := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxyNonGem, _ := newGatewayTestProxy(t, cfgNonGem, []provider.AiEndpoint{openAIEP})

	safetyPayload := `{
		"contents": [{"role":"user","parts":[{"text":"hello"}]}],
		"safetySettings": [{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_LOW_AND_ABOVE"}]
	}`

	wSync := httptest.NewRecorder()
	reqSync := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", strings.NewReader(safetyPayload))
	reqSync.Header.Set("x-goog-api-key", "api-key")
	proxyNonGem.HandleGeminiAuthentication(proxyNonGem.HandleGeminiModelAction)(wSync, reqSync)
	assert.Equal(t, http.StatusBadRequest, wSync.Code)
	assert.Contains(t, wSync.Body.String(), "INVALID_ARGUMENT")

	wStream := httptest.NewRecorder()
	reqStream := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", strings.NewReader(safetyPayload))
	reqStream.Header.Set("x-goog-api-key", "api-key")
	proxyNonGem.HandleGeminiAuthentication(proxyNonGem.HandleGeminiModelAction)(wStream, reqStream)
	assert.Equal(t, http.StatusBadRequest, wStream.Code)
	assert.Contains(t, wStream.Body.String(), "INVALID_ARGUMENT")

	// 2. Mixed backends (openai faster latency + vertex slower) -> routes STRICTLY to vertex!
	cfgMixed := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Latency: 1 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000}}},
			}},
			"vertex": {Regions: map[string]*ogem.RegionStatus{
				"us-central1": {Latency: 50 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	proxyMixed, _ := newGatewayTestProxy(t, cfgMixed, []provider.AiEndpoint{openAIEP, vertexEP})
	wMixed := httptest.NewRecorder()
	reqMixed := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", strings.NewReader(safetyPayload))
	reqMixed.Header.Set("x-goog-api-key", "api-key")
	proxyMixed.HandleGeminiAuthentication(proxyMixed.HandleGeminiModelAction)(wMixed, reqMixed)
	require.Equal(t, http.StatusOK, wMixed.Code)
	assert.Equal(t, "vertex", wMixed.Header().Get("X-Ogem-Provider"))
}

// 18. P2 #1: Non-mutating hedging candidate readiness check (CanAllow does not consume backup RPM/TPM).
func TestCodex_P2_1_NonMutatingHedgingReadinessCheck(t *testing.T) {
	shared := newFakeSharedStateManager()
	fastPrimary := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "us-east"},
	}
	backup := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "us-west"},
	}

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{fastPrimary, backup},
		endpointStatus: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"us-east": {Latency: 1 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 10000}}},
				"us-west": {Latency: 5 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000, MaxTokensPerMinute: 10000}}},
			}},
		},
		stateManager:  shared,
		hedgeExecutor: routing.NewHedgeExecutor(routing.HedgePolicy{Enabled: true, Delay: 200 * time.Millisecond, MaxHedgeRate: 1.0}),
		router:        routing.NewRouter(routing.DefaultRoutingConfig(), nil, zap.NewNop().Sugar()),
		logger:        zap.NewNop().Sugar(),
	}

	p := "fast win"
	_, meta, err := proxy.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-6.2-sol",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &p}}},
	}, "/v1/chat/completions")
	require.NoError(t, err)
	assert.Equal(t, "us-east", meta.Region)
	assert.False(t, meta.Hedged)

	// Candidate selection peeked BOTH via CanAllow, but ONLY the launched primary consumed Allow!
	assert.GreaterOrEqual(t, shared.canAllowOnly["openai/us-west/gpt-6.2-sol"], 1)
	assert.Equal(t, 0, shared.allowCalls["openai/us-west/gpt-6.2-sol"], "unlaunched hedge backup MUST NOT consume RPM quota")
	assert.Equal(t, 1, shared.allowCalls["openai/us-east/gpt-6.2-sol"])
}

// 19. P2 #2, P2 #4, P2 #5: Explicit $0 max_price + HasPricing, real ThroughputTPS, multi-slash exact model IDs, & strict middle-out.
func TestCodex_P2_2_P2_4_P2_5_PricingTPSMultiSlashAndStrictMiddleOut(t *testing.T) {
	// 1. P2 #2: Explicit {"max_price": {"prompt": 0}} selects free $0 ollama, excludes paid openai & unknown-price custom provider!
	paidEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "openai", regionName: "openai"}}
	freeEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "ollama", regionName: "local"}}
	unknownEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "mysterycloud", regionName: "r1"}}

	cfg := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{"openai": {Latency: 1 * time.Millisecond, Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
				{Name: "gpt-6-luna", MaxRequestsPerMinute: 6000},
			}}}},
			"ollama": {Regions: map[string]*ogem.RegionStatus{"local": {Latency: 20 * time.Millisecond, Models: []*ogem.SupportedModel{
				{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
				{Name: "gpt-6-luna", MaxRequestsPerMinute: 6000},
			}}}},
			"mysterycloud": {Regions: map[string]*ogem.RegionStatus{"r1": {Latency: 1 * time.Millisecond, Models: []*ogem.SupportedModel{{Name: "unpriced-xyz", MaxRequestsPerMinute: 6000}}}}},
		},
	}
	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{paidEP, freeEP, unknownEP})

	wFree := httptest.NewRecorder()
	reqFree := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"provider":{"max_price":{"prompt":0}},
		"messages":[{"role":"user","content":"free only"}]
	}`))
	reqFree.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wFree, reqFree)
	require.Equal(t, http.StatusOK, wFree.Code)
	assert.Equal(t, "ollama", wFree.Header().Get("X-Ogem-Provider"))

	// Unknown-price endpoint excluded under max_price ceiling -> 503
	wUnknown := httptest.NewRecorder()
	reqUnknown := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"unpriced-xyz",
		"provider":{"max_price":{"prompt":1.0}},
		"messages":[{"role":"user","content":"cap unknown"}]
	}`))
	reqUnknown.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wUnknown, reqUnknown)
	assert.Equal(t, http.StatusServiceUnavailable, wUnknown.Code)

	// Real ThroughputTPS recorded via RecordOutputTokens ranks faster token/s endpoint first under sort:"throughput"!
	proxy.router.RecordOutputTokens("openai", "openai", 50, time.Second) // 50 tps
	proxy.router.RecordOutputTokens("ollama", "local", 500, time.Second) // 500 tps
	wTPS := httptest.NewRecorder()
	reqTPS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6-luna",
		"provider":{"sort":"throughput"},
		"messages":[{"role":"user","content":"fastest tps"}]
	}`))
	reqTPS.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wTPS, reqTPS)
	require.Equal(t, http.StatusOK, wTPS.Code)
	assert.Equal(t, "ollama", wTPS.Header().Get("X-Ogem-Provider"))

	// 2. P2 #4: Verbatim multi-slash model IDs resolve cleanly BEFORE slash splitting!
	fwEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "fireworks", regionName: "us"}}
	cfEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "cloudflare", regionName: "global"}}
	groqEP := &gatewayTestEndpoint{flexMockEndpoint: flexMockEndpoint{providerName: "groq", regionName: "groq"}}

	cfgMulti := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"fireworks":  {Regions: map[string]*ogem.RegionStatus{"us": {Models: []*ogem.SupportedModel{{Name: "accounts/fireworks/models/deepseek-v3p1", MaxRequestsPerMinute: 6000}}}}},
			"cloudflare": {Regions: map[string]*ogem.RegionStatus{"global": {Models: []*ogem.SupportedModel{{Name: "@cf/meta/llama-4-scout-17b-16e-instruct", MaxRequestsPerMinute: 6000}}}}},
			"groq":       {Regions: map[string]*ogem.RegionStatus{"groq": {Models: []*ogem.SupportedModel{{Name: "openai/gpt-oss-120b", MaxRequestsPerMinute: 6000}}}}},
		},
	}
	proxyMulti, _ := newGatewayTestProxy(t, cfgMulti, []provider.AiEndpoint{fwEP, cfEP, groqEP})

	for _, tc := range []struct {
		model    string
		wantProv string
	}{
		{"accounts/fireworks/models/deepseek-v3p1", "fireworks"},
		{"fireworks/accounts/fireworks/models/deepseek-v3p1", "fireworks"},
		{"fireworks/us/accounts/fireworks/models/deepseek-v3p1", "fireworks"},
		{"@cf/meta/llama-4-scout-17b-16e-instruct", "cloudflare"},
		{"openai/gpt-oss-120b", "groq"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, tc.model)))
		req.Header.Set("Authorization", "Bearer api-key")
		proxyMulti.HandleAuthentication(proxyMulti.HandleChatCompletions)(w, req)
		require.Equal(t, http.StatusOK, w.Code, "model=%s body=%s", tc.model, w.Body.String())
		assert.Equal(t, tc.wantProv, w.Header().Get("X-Ogem-Provider"), "model=%s", tc.model)
	}

	// 3. P2 #5: Strict middle-out fails closed with HTTP 400 when max_tokens >= context window!
	wStrict := httptest.NewRecorder()
	reqStrict := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"max_tokens": 99999999,
		"transforms":["middle-out"],
		"messages":[{"role":"user","content":"impossible output cap"}]
	}`))
	reqStrict.Header.Set("Authorization", "Bearer api-key")
	proxy.HandleAuthentication(proxy.HandleChatCompletions)(wStrict, reqStrict)
	assert.Equal(t, http.StatusBadRequest, wStrict.Code)
	assert.Contains(t, wStrict.Body.String(), "context window")
}

// 20. P2 #8, P2 #9, P2 #10, P2 #14: Shared StateResponseStore across replicas, separate Instructions, response.incomplete persistence, & OpenRouter generation envelope.
func TestCodex_P2_8_9_10_14_SharedResponsesDeltaInstructionsAndIncomplete(t *testing.T) {
	shared := newFakeSharedStateManager()
	var lastSeenMsgs []openai.Message

	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{
			providerName: "openai",
			regionName:   "openai",
			chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				lastSeenMsgs = append([]openai.Message(nil), req.Messages...)
				msg := "turn-answer"
				return &openai.ChatCompletionResponse{
					Id:      "chatcmpl-turn",
					Object:  "chat.completion",
					Model:   req.Model,
					Choices: []openai.Choice{{Index: 0, FinishReason: "stop", Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}}}},
					Usage:   openai.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
				}, nil
			},
			streamFn: func(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				ch := make(chan *openai.ChatCompletionStreamResponse, 2)
				errCh := make(chan error, 1)
				txt := "truncated stream answer"
				lenReason := "length"
				ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-inc",
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &txt}}},
				}
				ch <- &openai.ChatCompletionStreamResponse{
					Id:      "chatcmpl-inc",
					Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &lenReason}},
				}
				close(ch)
				close(errCh)
				return ch, errCh
			},
		},
	}

	cfg := &config.Config{
		OgemApiKey: "api-key",
		Providers: ogem.ProvidersStatus{
			"openai": {Regions: map[string]*ogem.RegionStatus{
				"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}}},
			}},
		},
	}
	logger := zap.NewNop().Sugar()

	// Construct TWO independent proxy replicas sharing ONE shared state manager!
	replicaA, err := NewProxyServer(shared, nil, cfg, nil, logger)
	require.NoError(t, err)
	defer replicaA.Shutdown()
	replicaA.endpoints = []provider.AiEndpoint{ep}

	replicaB, err := NewProxyServer(shared, nil, cfg, nil, logger)
	require.NoError(t, err)
	defer replicaB.Shutdown()
	replicaB.endpoints = []provider.AiEndpoint{ep}

	// Turn 1 on Replica A with instructions "SYS-1"
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","instructions":"SYS-1","input":"hello turn 1"}`))
	req1.Header.Set("Authorization", "Bearer api-key")
	replicaA.HandleAuthentication(replicaA.HandleResponses)(w1, req1)
	require.Equal(t, http.StatusOK, w1.Code)
	var r1 protocol.ResponsesResponse
	require.NoError(t, json.Unmarshal(w1.Body.Bytes(), &r1))
	require.NotEmpty(t, r1.ID)

	// Turn 2 on Replica B (different replica!) chaining previous_response_id with NEW instructions "SYS-2":
	// Must retrieve history from shared StateResponseStore AND MUST NOT carry stale "SYS-1"!
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-sol","instructions":"SYS-2","previous_response_id":%q,"input":"hello turn 2"}`, r1.ID)))
	req2.Header.Set("Authorization", "Bearer api-key")
	replicaB.HandleAuthentication(replicaB.HandleResponses)(w2, req2)
	require.Equal(t, http.StatusOK, w2.Code)

	require.Len(t, lastSeenMsgs, 4) // system(SYS-2), user(turn 1), assistant(turn-answer), user(turn 2)
	assert.Equal(t, "system", lastSeenMsgs[0].Role)
	assert.Equal(t, "SYS-2", *lastSeenMsgs[0].Content.String)
	for _, m := range lastSeenMsgs {
		if m.Content != nil && m.Content.String != nil {
			assert.NotContains(t, *m.Content.String, "SYS-1", "stale turn-1 Instructions must NOT leak into turn-2 history")
		}
	}

	// P2 #10: Streaming /v1/responses ending with finish_reason="length" emits response.incomplete AND persists it!
	wInc := httptest.NewRecorder()
	reqInc := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"input":"cut me off"}`))
	reqInc.Header.Set("Authorization", "Bearer api-key")
	replicaA.HandleAuthentication(replicaA.HandleResponses)(wInc, reqInc)
	require.Equal(t, http.StatusOK, wInc.Code)
	assert.Contains(t, wInc.Body.String(), "response.incomplete")

	// Extract stored incomplete response ID and retrieve it from Replica B!
	var incompleteID string
	for _, line := range strings.Split(wInc.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var env struct {
			Type     string                      `json:"type"`
			Response *protocol.ResponsesResponse `json:"response"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &env); err == nil && env.Type == "response.incomplete" && env.Response != nil {
			incompleteID = env.Response.ID
		}
	}
	require.NotEmpty(t, incompleteID)

	wGetInc := httptest.NewRecorder()
	reqGetInc := httptest.NewRequest(http.MethodGet, "/v1/responses/"+incompleteID, nil)
	reqGetInc.Header.Set("Authorization", "Bearer api-key")
	replicaB.HandleAuthentication(replicaB.HandleGetResponse)(wGetInc, reqGetInc)
	require.Equal(t, http.StatusOK, wGetInc.Code)
	assert.Contains(t, wGetInc.Body.String(), `"status":"incomplete"`)

	// P2 #14: GET /v1/generation?id=... returns OpenRouter envelope {"data":{...}} across replicas with zero owner_id!
	wGen := httptest.NewRecorder()
	reqGen := httptest.NewRequest(http.MethodGet, "/v1/generation?id="+r1.ID, nil)
	reqGen.Header.Set("Authorization", "Bearer api-key")
	replicaB.HandleAuthentication(replicaB.HandleGetGeneration)(wGen, reqGen)
	require.Equal(t, http.StatusOK, wGen.Code)
	assert.NotContains(t, wGen.Body.String(), `"owner_id"`)
	var genEnv protocol.OpenRouterGenerationEnvelope
	require.NoError(t, json.Unmarshal(wGen.Body.Bytes(), &genEnv))
	assert.Equal(t, "openai", genEnv.Data.ProviderName)
	assert.Equal(t, int32(20), genEnv.Data.TokensPrompt)
	assert.Equal(t, int32(10), genEnv.Data.TokensCompletion)
}
