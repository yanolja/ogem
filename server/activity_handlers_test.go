package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
	"go.uber.org/zap"
)

func TestActivityRing_BoundedNewestFirstAndRaceFree(t *testing.T) {
	ring := newActivityRing(5)
	for i := 1; i <= 8; i++ {
		ring.Add(ActivityRecord{ID: fmt.Sprintf("rec-%d", i)})
	}
	snap := ring.SnapshotNewestFirst()
	require.Len(t, snap, 5)
	assert.Equal(t, []string{"rec-8", "rec-7", "rec-6", "rec-5", "rec-4"}, []string{
		snap[0].ID, snap[1].ID, snap[2].ID, snap[3].ID, snap[4].ID,
	})

	// Concurrent writes and snapshots under -race.
	largeRing := newActivityRing(defaultActivityRingCapacity)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				largeRing.Add(ActivityRecord{ID: fmt.Sprintf("w%d-%d", worker, i)})
				if i%25 == 0 {
					_ = largeRing.SnapshotNewestFirst()
				}
			}
		}(g)
	}
	wg.Wait()
	finalSnap := largeRing.SnapshotNewestFirst()
	assert.Len(t, finalSnap, defaultActivityRingCapacity)
}

func TestHandleGetActivity_ScopingRankingsAndFilters(t *testing.T) {
	proxy := &ModelProxy{
		startedAt: time.Now().Add(-2 * time.Minute),
	}

	masterCtx := WithRequestID(auth.WithIdentity(context.Background(), auth.MasterIdentity()), "req-master-1")
	proj1VK := &auth.VirtualKey{ID: "caller:proj_1", Name: "user-1", IsActive: true}
	proj2VK := &auth.VirtualKey{ID: "caller:proj_2", Name: "user-2", IsActive: true}
	proj1Ctx := WithRequestID(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(proj1VK)), "req-p1-1")
	proj2Ctx := WithRequestID(auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(proj2VK)), "req-p2-1")

	// Record 4 outcomes across scopes, models, providers, cache hits, and errors.
	proxy.recordInferenceOutcome(proj1Ctx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:        "openai",
		Region:          "openai",
		Model:           "gpt-5.4",
		RequestedModel:  "openai/gpt-5.4",
		ResponseID:      "resp-1",
		TotalLatency:    120 * time.Millisecond,
		UpstreamLatency: 110 * time.Millisecond,
		CostUSD:         0.015,
		Cache:           cacheStatusMiss,
		Stream:          false,
		Hedged:          false,
		InputTokens:     100,
		OutputTokens:    50,
		CachedTokens:    20,
		ReasoningTokens: 10,
		TotalTokens:     150,
	}, "")

	proxy.recordInferenceOutcome(proj1Ctx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:        "anthropic",
		Region:          "claude",
		Model:           "claude-sonnet-4-6",
		ResponseID:      "resp-2",
		TotalLatency:    200 * time.Millisecond,
		UpstreamLatency: 195 * time.Millisecond,
		CostUSD:         0.04,
		Cache:           cacheStatusHit,
		Stream:          true,
		Hedged:          true,
		InputTokens:     300,
		OutputTokens:    200,
		CachedTokens:    100,
		TotalTokens:     500,
	}, "")

	longErr := "upstream_error:\n" + strings.Repeat("x", 200)
	proxy.recordInferenceOutcome(proj1Ctx, "/v1/chat/completions", http.MethodPost, http.StatusBadGateway, executionMeta{
		Provider:     "openai",
		Region:       "openai",
		Model:        "gpt-5.4",
		TotalLatency: 80 * time.Millisecond,
		Cache:        cacheStatusBypass,
	}, longErr)

	proxy.recordInferenceOutcome(proj2Ctx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:        "vertex",
		Region:          "us-central1",
		Model:           "gemini-3.7-flash",
		ResponseID:      "resp-p2",
		TotalLatency:    50 * time.Millisecond,
		UpstreamLatency: 45 * time.Millisecond,
		CostUSD:         0.002,
		Cache:           cacheStatusBypass,
		InputTokens:     40,
		OutputTokens:    20,
		TotalTokens:     60,
	}, "")

	proxy.recordInferenceOutcome(masterCtx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:        "openai",
		Region:          "openai",
		Model:           "gpt-5.4",
		ResponseID:      "resp-master",
		TotalLatency:    100 * time.Millisecond,
		UpstreamLatency: 90 * time.Millisecond,
		CostUSD:         0.01,
		Cache:           cacheStatusBypass,
		InputTokens:     200,
		OutputTokens:    100,
		TotalTokens:     300,
	}, "")

	t.Run("rejects non-GET method and invalid limit", func(t *testing.T) {
		reqPost := httptest.NewRequest(http.MethodPost, "/v1/activity", nil)
		recPost := httptest.NewRecorder()
		proxy.HandleGetActivity(recPost, reqPost.WithContext(masterCtx))
		assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)

		reqBadLimit := httptest.NewRequest(http.MethodGet, "/v1/activity?limit=0", nil)
		recBadLimit := httptest.NewRecorder()
		proxy.HandleGetActivity(recBadLimit, reqBadLimit.WithContext(masterCtx))
		assert.Equal(t, http.StatusBadRequest, recBadLimit.Code)
	})

	t.Run("project scope isolates activity, sanitizes errors, and sorts by_model by tokens desc", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/activity?limit=2", nil).WithContext(proj1Ctx)
		rec := httptest.NewRecorder()
		proxy.HandleGetActivity(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var got ActivityResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))

		// Summary reflects ALL 3 records for proj_1 (not truncated to limit=2).
		assert.Equal(t, int64(3), got.Summary.TotalRequests)
		assert.Equal(t, int64(2), got.Summary.SuccessRequests)
		assert.Equal(t, int64(1), got.Summary.ErrorRequests)
		assert.Equal(t, int64(650), got.Summary.TotalTokens)
		assert.Equal(t, int64(400), got.Summary.InputTokens)
		assert.Equal(t, int64(250), got.Summary.OutputTokens)
		assert.Equal(t, int64(120), got.Summary.CachedTokens)
		assert.InDelta(t, 0.055, got.Summary.TotalCostUSD, 1e-9)
		assert.InDelta(t, 400.0/3.0, got.Summary.AvgLatencyMS, 1e-6)
		assert.InDelta(t, 1.0/3.0, got.Summary.CacheHitRate, 1e-6)

		// by_model sorted by total_tokens desc: claude-sonnet-4-6 (500) before gpt-5.4 (150).
		require.Len(t, got.ByModel, 2)
		assert.Equal(t, "claude-sonnet-4-6", got.ByModel[0].Model)
		assert.Equal(t, "anthropic", got.ByModel[0].Provider)
		assert.Equal(t, int64(500), got.ByModel[0].TotalTokens)
		assert.Equal(t, "gpt-5.4", got.ByModel[1].Model)
		assert.Equal(t, int64(2), got.ByModel[1].Requests)
		assert.Equal(t, int64(150), got.ByModel[1].TotalTokens)

		// by_provider error rate for openai is 1/2 = 0.5.
		require.Len(t, got.ByProvider, 2)
		var openaiStats ProviderActivityStats
		for _, p := range got.ByProvider {
			if p.Provider == "openai" {
				openaiStats = p
			}
		}
		assert.Equal(t, int64(2), openaiStats.Requests)
		assert.InDelta(t, 0.5, openaiStats.ErrorRate, 1e-6)

		// recent is newest-first and capped to limit=2.
		require.Len(t, got.Recent, 2)
		assert.Equal(t, "req-p1-1", got.Recent[0].ID, "fallback to RequestID when ResponseID is empty")
		assert.Equal(t, http.StatusBadGateway, got.Recent[0].StatusCode)
		assert.LessOrEqual(t, len([]rune(got.Recent[0].Error)), maxActivityErrorLen)
		assert.NotContains(t, got.Recent[0].Error, "\n")

		assert.Equal(t, "resp-2", got.Recent[1].ID)
		assert.True(t, got.Recent[1].Stream)
		assert.True(t, got.Recent[1].Hedged)
		assert.Equal(t, "HIT", got.Recent[1].CacheStatus)
	})

	t.Run("master sees all scopes and supports model/provider filters", func(t *testing.T) {
		reqAll := httptest.NewRequest(http.MethodGet, "/v1/activity", nil).WithContext(masterCtx)
		recAll := httptest.NewRecorder()
		proxy.HandleGetActivity(recAll, reqAll)
		require.Equal(t, http.StatusOK, recAll.Code)

		var allResp ActivityResponse
		require.NoError(t, json.Unmarshal(recAll.Body.Bytes(), &allResp))
		assert.Equal(t, int64(5), allResp.Summary.TotalRequests)
		assert.Len(t, allResp.Recent, 5)
		assert.Equal(t, "resp-master", allResp.Recent[0].ID)

		// Filter by provider=vertex
		reqProv := httptest.NewRequest(http.MethodGet, "/v1/activity?provider=vertex", nil).WithContext(masterCtx)
		recProv := httptest.NewRecorder()
		proxy.HandleGetActivity(recProv, reqProv)
		require.Equal(t, http.StatusOK, recProv.Code)

		var provResp ActivityResponse
		require.NoError(t, json.Unmarshal(recProv.Body.Bytes(), &provResp))
		assert.Equal(t, int64(1), provResp.Summary.TotalRequests)
		require.Len(t, provResp.Recent, 1)
		assert.Equal(t, "resp-p2", provResp.Recent[0].ID)

		// Filter by requested_model=openai/gpt-5.4
		reqModel := httptest.NewRequest(http.MethodGet, "/v1/activity?model=openai/gpt-5.4", nil).WithContext(masterCtx)
		recModel := httptest.NewRecorder()
		proxy.HandleGetActivity(recModel, reqModel)
		require.Equal(t, http.StatusOK, recModel.Code)

		var modelResp ActivityResponse
		require.NoError(t, json.Unmarshal(recModel.Body.Bytes(), &modelResp))
		assert.Equal(t, int64(1), modelResp.Summary.TotalRequests)
		assert.Equal(t, "resp-1", modelResp.Recent[0].ID)
	})
}

type activityMockEndpoint struct {
	provider.AiEndpoint
	providerName string
	regionName   string
}

func (m *activityMockEndpoint) Provider() string { return m.providerName }
func (m *activityMockEndpoint) Region() string   { return m.regionName }

func TestHandleGatewayHealth(t *testing.T) {
	ep1 := &activityMockEndpoint{providerName: "openai", regionName: "openai#acct-1"}
	ep2 := &activityMockEndpoint{providerName: "openai", regionName: "openai#acct-2"}
	ep3 := &activityMockEndpoint{providerName: "vertex", regionName: "us-central1"}

	cb := routing.NewCircuitBreakerRegistry(routing.BreakerConfig{
		Enabled:          true,
		FailureThreshold: 1,
		OpenTimeout:      time.Minute,
	})
	cb.RecordFailure("openai", "openai#acct-2")

	router := routing.NewRouter(routing.DefaultRoutingConfig(), nil, nil)
	hedge := routing.NewHedgeExecutor(routing.HedgePolicy{Enabled: true, Delay: 100 * time.Millisecond})

	proxy := &ModelProxy{
		endpoints: []provider.AiEndpoint{ep1, ep2, ep3},
		endpointStatus: ogem.ProvidersStatus{
			"openai": &ogem.ProviderStatus{
				Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-5.4"}}},
				},
			},
			"vertex": &ogem.ProviderStatus{
				Regions: map[string]*ogem.RegionStatus{
					"us-central1": {Models: []*ogem.SupportedModel{{Name: "gemini-3.7-flash"}}},
				},
			},
		},
		pingUnhealthy:   make(map[string]bool),
		circuitBreakers: cb,
		router:          router,
		hedgeExecutor:   hedge,
		startedAt:       time.Now().Add(-42 * time.Second),
	}

	// Non-GET rejected
	reqPost := httptest.NewRequest(http.MethodPost, "/v1/gateway/health", nil)
	recPost := httptest.NewRecorder()
	proxy.HandleGatewayHealth(recPost, reqPost)
	assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)

	req := httptest.NewRequest(http.MethodGet, "/v1/gateway/health", nil)
	rec := httptest.NewRecorder()
	proxy.HandleGatewayHealth(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var got struct {
		Status              string                    `json:"status"`
		Uptime              string                    `json:"uptime"`
		RoutingStrategy     string                    `json:"routing_strategy"`
		ConfiguredEndpoints int                       `json:"configured_endpoints"`
		RoutableEndpoints   int                       `json:"routable_endpoints"`
		ActiveProviders     []string                  `json:"active_providers"`
		RegionsByProvider   map[string][]string       `json:"regions_by_provider"`
		CircuitBreakers     map[string]map[string]any `json:"circuit_breakers"`
		HedgingEnabled      bool                      `json:"hedging_enabled"`
		CacheEnabled        bool                      `json:"cache_enabled"`
		MetricsEnabled      bool                      `json:"metrics_enabled"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "ok", got.Status)
	assert.NotEmpty(t, got.Uptime)
	assert.NotEmpty(t, got.RoutingStrategy)
	assert.Equal(t, 2, got.ConfiguredEndpoints)
	assert.Equal(t, 2, got.RoutableEndpoints, "openai#acct-2 breaker is open so 2 of 3 are routable")
	assert.Equal(t, []string{"openai", "vertex"}, got.ActiveProviders)
	assert.Equal(t, map[string][]string{
		"openai": {"openai"},
		"vertex": {"us-central1"},
	}, got.RegionsByProvider)
	require.Contains(t, got.CircuitBreakers, "openai:openai#acct-2")
	assert.Equal(t, "open", got.CircuitBreakers["openai:openai#acct-2"]["state"])
	assert.True(t, got.HedgingEnabled)
	assert.False(t, got.CacheEnabled)
	assert.False(t, got.MetricsEnabled)

	// Mark remaining endpoints unhealthy -> status becomes degraded.
	proxy.pingUnhealthy["openai/openai#acct-1"] = true
	proxy.pingUnhealthy["vertex/us-central1"] = true
	recDeg := httptest.NewRecorder()
	proxy.HandleGatewayHealth(recDeg, httptest.NewRequest(http.MethodGet, "/v1/gateway/health", nil))
	require.Equal(t, http.StatusOK, recDeg.Code)
	var degResp struct {
		Status            string `json:"status"`
		RoutableEndpoints int    `json:"routable_endpoints"`
	}
	require.NoError(t, json.Unmarshal(recDeg.Body.Bytes(), &degResp))
	assert.Equal(t, "degraded", degResp.Status)
	assert.Equal(t, 0, degResp.RoutableEndpoints)
}

func TestGatewayBillingCostHeader_StreamingUsageAndGatewayProjectScoping(t *testing.T) {
	var (
		cbMu       sync.Mutex
		cbPayloads []map[string]any
		cbDone     = make(chan struct{}, 8)
	)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			cbMu.Lock()
			cbPayloads = append(cbPayloads, p)
			cbMu.Unlock()
			cbDone <- struct{}{}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer cbSrv.Close()

	mockEP := &oneClickMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			txt := "hello backoffice"
			return &openai.ChatCompletionResponse{
				Id:      "chatcmpl-nonstream-1",
				Object:  "chat.completion",
				Created: time.Now().Unix(),
				Model:   req.Model,
				Choices: []openai.Choice{{
					Index:        0,
					Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}},
					FinishReason: "stop",
				}},
				Usage: openai.Usage{
					PromptTokens:     1000,
					CompletionTokens: 500,
					TotalTokens:      1500,
				},
			}, nil
		},
		streamFn: func(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse, 2)
			errCh := make(chan error, 1)
			part := "streamed answer"
			finish := "stop"
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "chatcmpl-stream-1",
				Object:  "chat.completion.chunk",
				Created: time.Now().Unix(),
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{
					Index: 0,
					Delta: openai.MessageDelta{Content: &part},
				}},
				// Partial initial chunk with PromptTokens only
				Usage: &openai.Usage{PromptTokens: 1000},
			}
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "chatcmpl-stream-1",
				Object:  "chat.completion.chunk",
				Created: time.Now().Unix(),
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{
					Index:        0,
					FinishReason: &finish,
				}},
				// Final chunk with CompletionTokens only -> must preserve PromptTokens=1000!
				Usage: &openai.Usage{CompletionTokens: 500},
			}
			close(ch)
			close(errCh)
			return ch, errCh
		},
	}

	sm, cleanup := state.NewMemoryManager(4 << 20)
	defer cleanup()
	cfg := &config.Config{
		OgemApiKey:     "gateway-service-key",
		FileStorageDir: t.TempDir(),
		UsageCallback: &billing.CallbackConfig{
			Enabled:              true,
			URL:                  cbSrv.URL,
			APIKey:               "cb-internal-key",
			MetadataHeader:       "X-Gateway-Metadata, X-Legacy-Gateway-Metadata",
			AllowPrivateNetworks: true,
		},
		CallerIDHeaders:     []string{"X-Gateway-Project-ID"},
		CostResponseHeaders: []string{"X-Gateway-Cost"},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000}},
					},
				},
			},
		},
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.mutex.Lock()
	proxy.endpoints = []provider.AiEndpoint{mockEP}
	proxy.mutex.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	mux.HandleFunc("/v1/activity", proxy.HandleAuthentication(proxy.HandleGetActivity))
	handler := proxy.WrapHTTPHandler(mux)

	// 1. Non-streaming gateway-forwarded call (RoleMaster API key + X-Gateway-Project-ID + metadata header):
	//    emits X-Gateway-Cost, delivers billing callback, and records activity under caller:proj-gw-1!
	reqNS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`))
	reqNS.Header.Set("Authorization", "Bearer gateway-service-key")
	reqNS.Header.Set("X-Gateway-Project-ID", "proj-gw-1")
	reqNS.Header.Set("X-Gateway-Metadata", `{"transactionId":"tx-ns-1","projectId":"proj-gw-1"}`)
	recNS := httptest.NewRecorder()
	handler.ServeHTTP(recNS, reqNS)
	require.Equal(t, http.StatusOK, recNS.Code, recNS.Body.String())
	assert.Equal(t, "0.007000", recNS.Header().Get("X-Ogem-Cost-USD"))
	assert.Equal(t, "0.007000", recNS.Header().Get("X-Gateway-Cost"))

	// 2. Streaming call forwarded with projectId ONLY in X-Gateway-Metadata:
	//    merges chunk usage (1000+500=1500), delivers billing callback with Cost > 0, and records under caller:proj-gw-1!
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"stream me"}]}`))
	reqStream.Header.Set("Authorization", "Bearer gateway-service-key")
	reqStream.Header.Set("X-Gateway-Metadata", `{"transactionId":"tx-st-1","projectId":"proj-gw-1"}`)
	recStream := httptest.NewRecorder()
	handler.ServeHTTP(recStream, reqStream)
	require.Equal(t, http.StatusOK, recStream.Code, recStream.Body.String())
	assert.Contains(t, recStream.Body.String(), "data: [DONE]")

	// Wait for both async billing callbacks.
	for i := 0; i < 2; i++ {
		select {
		case <-cbDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for billing callback %d", i+1)
		}
	}

	cbMu.Lock()
	require.Len(t, cbPayloads, 2)
	txSeen := make(map[string]map[string]any, 2)
	for _, p := range cbPayloads {
		if tx, ok := p["transactionId"].(string); ok {
			txSeen[tx] = p
		}
	}
	cbMu.Unlock()

	require.Contains(t, txSeen, "tx-ns-1")
	require.Contains(t, txSeen, "tx-st-1")
	assert.InDelta(t, 0.007, txSeen["tx-ns-1"]["cost"], 1e-6)
	assert.InDelta(t, 0.007, txSeen["tx-st-1"]["cost"], 1e-6)

	// 3. Backoffice caller scoped to caller:proj-gw-1 sees BOTH calls (non-streaming + streaming)!
	proj1Ctx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{
		ID:       "caller:proj-gw-1",
		Name:     "user-1",
		IsActive: true,
	}))
	recAct1 := httptest.NewRecorder()
	proxy.HandleGetActivity(recAct1, httptest.NewRequest(http.MethodGet, "/v1/activity", nil).WithContext(proj1Ctx))
	require.Equal(t, http.StatusOK, recAct1.Code)
	var act1 ActivityResponse
	require.NoError(t, json.Unmarshal(recAct1.Body.Bytes(), &act1))
	assert.Equal(t, int64(2), act1.Summary.TotalRequests)
	assert.Equal(t, int64(3000), act1.Summary.TotalTokens)
	assert.InDelta(t, 0.014, act1.Summary.TotalCostUSD, 1e-6)

	// 4. Different project (caller:proj-gw-other) sees ZERO records from proj-gw-1,
	//    and CANNOT spoof X-Gateway-Project-ID to inject activity into proj-gw-1!
	projOtherCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{
		ID:       "caller:proj-gw-other",
		Name:     "user-2",
		IsActive: true,
	}))
	spoofCtx := withCallerProjectID(projOtherCtx, "proj-gw-1")
	assert.Equal(t, "caller:proj-gw-other", ownerScopeFromContext(spoofCtx))

	recActOther := httptest.NewRecorder()
	proxy.HandleGetActivity(recActOther, httptest.NewRequest(http.MethodGet, "/v1/activity", nil).WithContext(projOtherCtx))
	require.Equal(t, http.StatusOK, recActOther.Code)
	var actOther ActivityResponse
	require.NoError(t, json.Unmarshal(recActOther.Body.Bytes(), &actOther))
	assert.Equal(t, int64(0), actOther.Summary.TotalRequests)
}
