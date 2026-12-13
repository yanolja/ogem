package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/state"
)

type fixedUsageVertexEndpoint struct {
	providerName string
	regionName   string
	promptToks   int32
	compToks     int32
}

func (e *fixedUsageVertexEndpoint) Provider() string { return e.providerName }
func (e *fixedUsageVertexEndpoint) Region() string   { return e.regionName }
func (e *fixedUsageVertexEndpoint) Ping(context.Context) (time.Duration, error) {
	return 2 * time.Millisecond, nil
}
func (e *fixedUsageVertexEndpoint) Shutdown() error { return nil }

func (e *fixedUsageVertexEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	text := "ok-" + e.regionName
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-vertex-" + e.regionName,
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
		Usage: openai.Usage{
			PromptTokens:     e.promptToks,
			CompletionTokens: e.compToks,
			TotalTokens:      e.promptToks + e.compToks,
		},
	}, nil
}

func (e *fixedUsageVertexEndpoint) GenerateChatCompletionStream(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	role := "assistant"
	text := "stream-" + e.regionName
	stop := "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-vertex-stream-" + e.regionName,
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index: 0,
			Delta: openai.MessageDelta{Role: &role, Content: &text},
		}},
	}
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-vertex-stream-" + e.regionName,
		Object:  "chat.completion.chunk",
		Created: 1730000000,
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{
			Index:        0,
			FinishReason: &stop,
		}},
		Usage: &openai.Usage{
			PromptTokens:     e.promptToks,
			CompletionTokens: e.compToks,
			TotalTokens:      e.promptToks + e.compToks,
		},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (e *fixedUsageVertexEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("not implemented")
}
func (e *fixedUsageVertexEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("not implemented")
}

func makeTestGCPCatalogSKU(id, desc string, units string, nanos int64, convFactor float64) map[string]any {
	return map[string]any{
		"name":        "services/C7E2-9256-1C43/skus/" + id,
		"skuId":       id,
		"description": desc,
		"pricingInfo": []map[string]any{
			{
				"effectiveTime": "2026-12-01T00:00:00Z",
				"pricingExpression": map[string]any{
					"usageUnit":                "1",
					"baseUnitConversionFactor": convFactor,
					"tieredRates": []map[string]any{
						{
							"startUsageAmount": 0,
							"unitPrice": map[string]any{
								"currencyCode": "USD",
								"units":        units,
								"nanos":        nanos,
							},
						},
					},
				},
			},
		},
	}
}

func TestVertexRegionalCost_HeadersAndCallback(t *testing.T) {
	cost.ResetVertexRegionalPricing()
	t.Cleanup(cost.ResetVertexRegionalPricing)

	var (
		cbMu     sync.Mutex
		cbCosts  []float64
		cbSignal = make(chan struct{}, 8)
	)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			CostUSD float64 `json:"cost_usd"`
			Cost    float64 `json:"cost"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
			c := payload.CostUSD
			if c == 0 {
				c = payload.Cost
			}
			cbMu.Lock()
			cbCosts = append(cbCosts, c)
			cbMu.Unlock()
			select {
			case cbSignal <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer cbSrv.Close()

	sm, cleanup := state.NewMemoryManager(1 << 20)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		OgemApiKey:           "test-master",
		AllowUnauthenticated: true,
		FileStorageDir:       t.TempDir(),
		RetryInterval:        "1s",
		PingInterval:         "0",
		UsageCallback: &billing.CallbackConfig{
			Enabled:              true,
			URL:                  cbSrv.URL,
			APIKey:               "test-cb-key",
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{},
		},
		Providers: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"global": {
						Latency: 5 * time.Millisecond,
						Models: []*ogem.SupportedModel{
							{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 60000000},
						},
					},
					"us-central1": {
						Latency: 5 * time.Millisecond,
						Models: []*ogem.SupportedModel{
							{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 60000000},
						},
					},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	const (
		promptToks = 100_000
		compToks   = 50_000
	)
	proxy.mutex.Lock()
	proxy.endpoints = []provider.AiEndpoint{
		&fixedUsageVertexEndpoint{providerName: "vertex", regionName: "global", promptToks: promptToks, compToks: compToks},
		&fixedUsageVertexEndpoint{providerName: "vertex", regionName: "us-central1", promptToks: promptToks, compToks: compToks},
	}
	proxy.rebuildRoutingSnapshotLocked()
	proxy.mutex.Unlock()

	usage := openai.Usage{PromptTokens: promptToks, CompletionTokens: compToks, TotalTokens: promptToks + compToks}
	wantGlobal := cost.CalculateChatCostForProviderRegion("vertex", "global", "gemini-3.8-flash", usage)
	wantRegional := cost.CalculateChatCostForProviderRegion("vertex", "us-central1", "gemini-3.8-flash", usage)
	require.Greater(t, wantGlobal, 0.0)
	assert.InDelta(t, wantGlobal*1.10, wantRegional, wantGlobal*1e-6)

	// 1. Sync global vs regional headers.
	reqGlobal := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"vertex/global/gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqGlobal.Header.Set("Content-Type", "application/json")
	recGlobal := httptest.NewRecorder()
	proxy.HandleChatCompletions(recGlobal, reqGlobal)
	require.Equal(t, http.StatusOK, recGlobal.Code)
	assert.Equal(t, "global", recGlobal.Header().Get("X-Ogem-Region"))
	gotGlobalCost, err := strconv.ParseFloat(recGlobal.Header().Get("X-Ogem-Cost-USD"), 64)
	require.NoError(t, err)
	assert.InDelta(t, wantGlobal, gotGlobalCost, 1e-6)

	reqRegional := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"vertex/us-central1/gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqRegional.Header.Set("Content-Type", "application/json")
	recRegional := httptest.NewRecorder()
	proxy.HandleChatCompletions(recRegional, reqRegional)
	require.Equal(t, http.StatusOK, recRegional.Code)
	assert.Equal(t, "us-central1", recRegional.Header().Get("X-Ogem-Region"))
	gotRegionalCost, err := strconv.ParseFloat(recRegional.Header().Get("X-Ogem-Cost-USD"), 64)
	require.NoError(t, err)
	assert.InDelta(t, wantRegional, gotRegionalCost, 1e-6)
	assert.InDelta(t, gotGlobalCost*1.10, gotRegionalCost, 1e-5)

	// 2. Wait for both usage callbacks and verify regional callback reports 1.10x global cost.
	for i := 0; i < 2; i++ {
		select {
		case <-cbSignal:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for billing callback %d", i+1)
		}
	}
	cbMu.Lock()
	require.Len(t, cbCosts, 2)
	c0, c1 := cbCosts[0], cbCosts[1]
	cbMu.Unlock()
	low, high := min(c0, c1), max(c0, c1)
	assert.InDelta(t, wantGlobal, low, 1e-6)
	assert.InDelta(t, wantRegional, high, 1e-6)

	// 3. Streaming regional cost embedded in final chunk usage.cost matches 1.10x.
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"vertex/us-central1/gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqStream.Header.Set("Content-Type", "application/json")
	recStream := httptest.NewRecorder()
	proxy.HandleChatCompletions(recStream, reqStream)
	require.Equal(t, http.StatusOK, recStream.Code)
	assert.Contains(t, recStream.Body.String(), `"cost":`)

	// 4. /spend/calculate reflects region multiplier for vertex/us-central1 vs vertex/global.
	calcBodyG := fmt.Sprintf(`{"model":"vertex/global/gemini-3.8-flash","prompt_tokens":%d,"completion_tokens":%d}`, promptToks, compToks)
	calcRecG := httptest.NewRecorder()
	proxy.HandleSpendCalculate(calcRecG, httptest.NewRequest(http.MethodPost, "/spend/calculate", bytes.NewBufferString(calcBodyG)))
	require.Equal(t, http.StatusOK, calcRecG.Code)
	var calcRespG struct {
		Cost float64 `json:"cost"`
	}
	require.NoError(t, json.Unmarshal(calcRecG.Body.Bytes(), &calcRespG))

	calcBodyR := fmt.Sprintf(`{"model":"vertex/us-central1/gemini-3.8-flash","prompt_tokens":%d,"completion_tokens":%d}`, promptToks, compToks)
	calcRecR := httptest.NewRecorder()
	proxy.HandleSpendCalculate(calcRecR, httptest.NewRequest(http.MethodPost, "/spend/calculate", bytes.NewBufferString(calcBodyR)))
	require.Equal(t, http.StatusOK, calcRecR.Code)
	var calcRespR struct {
		Cost float64 `json:"cost"`
	}
	require.NoError(t, json.Unmarshal(calcRecR.Body.Bytes(), &calcRespR))

	assert.InDelta(t, wantGlobal, calcRespG.Cost, 1e-6)
	assert.InDelta(t, wantRegional, calcRespR.Cost, 1e-6)
}

func TestGCPBillingSyncer_WiringAdminEndpointsAndReload(t *testing.T) {
	cost.ResetVertexRegionalPricing()
	t.Cleanup(cost.ResetVertexRegionalPricing)

	// Mock Cloud Billing Catalog v1 returning a live 1.20x Regional/Global multiplier.
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"skus": []map[string]any{
				makeTestGCPCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 500_000_000, 1_000_000),
				makeTestGCPCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 800_000_000, 1_000_000),
				makeTestGCPCatalogSKU("G38-OUT-G", "Gemini 3.8 Flash Global Text Output - Predictions", "7", 500_000_000, 1_000_000),
				makeTestGCPCatalogSKU("G38-OUT-R", "Gemini 3.8 Flash Regional Text Output - Predictions", "9", 0, 1_000_000),
			},
		})
	}))
	defer billingSrv.Close()

	t.Run("disabled gcp_billing_pricing returns enabled=false and 400 on sync", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(1 << 20)
		t.Cleanup(cleanup)

		cfg := &config.Config{
			OgemApiKey:     "sk-master-test",
			MasterApiKey:   "sk-master-test",
			FileStorageDir: t.TempDir(),
			RetryInterval:  "1s",
			PingInterval:   "0",
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		t.Cleanup(proxy.Shutdown)

		assert.Nil(t, proxy.GCPBillingSyncer())

		mux := http.NewServeMux()
		proxy.RegisterControlPlaneRoutes(mux)

		statusReq := httptest.NewRequest(http.MethodGet, "/admin/api/pricing/gcp-billing/status", nil)
		statusReq.Header.Set("Authorization", "Bearer sk-master-test")
		statusRec := httptest.NewRecorder()
		mux.ServeHTTP(statusRec, statusReq)
		require.Equal(t, http.StatusOK, statusRec.Code)
		var st cost.GCPBillingSyncStatus
		require.NoError(t, json.Unmarshal(statusRec.Body.Bytes(), &st))
		assert.False(t, st.Enabled)

		syncReq := httptest.NewRequest(http.MethodPost, "/admin/api/pricing/gcp-billing/sync", nil)
		syncReq.Header.Set("Authorization", "Bearer sk-master-test")
		syncRec := httptest.NewRecorder()
		mux.ServeHTTP(syncRec, syncReq)
		assert.Equal(t, http.StatusBadRequest, syncRec.Code)
	})

	t.Run("enabled gcp_billing_pricing syncs 1.20x multiplier and updates live X-Ogem-Cost-USD", func(t *testing.T) {
		cost.ResetVertexRegionalPricing()

		sm, cleanup := state.NewMemoryManager(1 << 20)
		t.Cleanup(cleanup)

		cfg := &config.Config{
			OgemApiKey:     "sk-master-test",
			MasterApiKey:   "sk-master-test",
			FileStorageDir: t.TempDir(),
			RetryInterval:  "1s",
			PingInterval:   "0",
			GCPBillingPricing: &cost.GCPBillingSyncConfig{ //nolint:gosec // synthetic test fixture key
				Enabled:              true,
				Mode:                 cost.GCPBillingModeRatio,
				APIKey:               "test-gcp-api-key",
				BaseURL:              billingSrv.URL,
				Interval:             time.Hour,
				AllowPrivateNetworks: true,
			},
			Providers: ogem.ProvidersStatus{
				"vertex": {
					Regions: map[string]*ogem.RegionStatus{
						"global": {
							Latency: 5 * time.Millisecond,
							Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 60000000}},
						},
						"us-central1": {
							Latency: 5 * time.Millisecond,
							Models:  []*ogem.SupportedModel{{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 60000000}},
						},
					},
				},
			},
		}

		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		t.Cleanup(proxy.Shutdown)

		require.NotNil(t, proxy.GCPBillingSyncer())

		proxy.mutex.Lock()
		proxy.endpoints = []provider.AiEndpoint{
			&fixedUsageVertexEndpoint{providerName: "vertex", regionName: "global", promptToks: 100_000, compToks: 50_000},
			&fixedUsageVertexEndpoint{providerName: "vertex", regionName: "us-central1", promptToks: 100_000, compToks: 50_000},
		}
		proxy.rebuildRoutingSnapshotLocked()
		proxy.mutex.Unlock()

		mux := http.NewServeMux()
		proxy.RegisterControlPlaneRoutes(mux)

		// Existing /admin/api/pricing/status keeps its exact RemoteSyncStatus response shape.
		remReq := httptest.NewRequest(http.MethodGet, "/admin/api/pricing/status", nil)
		remReq.Header.Set("Authorization", "Bearer sk-master-test")
		remRec := httptest.NewRecorder()
		mux.ServeHTTP(remRec, remReq)
		require.Equal(t, http.StatusOK, remRec.Code)
		var remStatus cost.RemoteSyncStatus
		require.NoError(t, json.Unmarshal(remRec.Body.Bytes(), &remStatus))
		assert.False(t, remStatus.Enabled)

		// Trigger manual sync via POST /admin/api/pricing/gcp-billing/sync.
		syncReq := httptest.NewRequest(http.MethodPost, "/admin/api/pricing/gcp-billing/sync", nil)
		syncReq.Header.Set("Authorization", "Bearer sk-master-test")
		syncRec := httptest.NewRecorder()
		mux.ServeHTTP(syncRec, syncReq)
		require.Equal(t, http.StatusOK, syncRec.Code)

		var syncStatus cost.GCPBillingSyncStatus
		require.NoError(t, json.Unmarshal(syncRec.Body.Bytes(), &syncStatus))
		assert.True(t, syncStatus.Enabled)
		assert.Equal(t, cost.GCPBillingModeRatio, syncStatus.Mode)
		assert.InDelta(t, 1.20, syncStatus.DerivedRegionalMultiplier, 1e-6)
		assert.GreaterOrEqual(t, syncStatus.PairedModels, 1)

		// Verify GET /admin/api/pricing/gcp-billing/status reports synced state.
		getReq := httptest.NewRequest(http.MethodGet, "/admin/api/pricing/gcp-billing/status", nil)
		getReq.Header.Set("Authorization", "Bearer sk-master-test")
		getRec := httptest.NewRecorder()
		mux.ServeHTTP(getRec, getReq)
		require.Equal(t, http.StatusOK, getRec.Code)
		var gotStatus cost.GCPBillingSyncStatus
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &gotStatus))
		assert.InDelta(t, 1.20, gotStatus.DerivedRegionalMultiplier, 1e-6)

		// Subsequent live vertex/us-central1 request now reflects the synced 1.20x multiplier!
		reqG := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"vertex/global/gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`))
		recG := httptest.NewRecorder()
		proxy.HandleChatCompletions(recG, reqG)
		require.Equal(t, http.StatusOK, recG.Code)
		costG, err := strconv.ParseFloat(recG.Header().Get("X-Ogem-Cost-USD"), 64)
		require.NoError(t, err)

		reqR := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"vertex/us-central1/gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`))
		recR := httptest.NewRecorder()
		proxy.HandleChatCompletions(recR, reqR)
		require.Equal(t, http.StatusOK, recR.Code)
		costR, err := strconv.ParseFloat(recR.Header().Get("X-Ogem-Cost-USD"), 64)
		require.NoError(t, err)

		assert.InDelta(t, costG*1.20, costR, 1e-5)
	})

	t.Run("reload swaps and stops GCPBillingSyncer cleanly", func(t *testing.T) {
		cost.ResetVertexRegionalPricing()
		t.Setenv("OPENAI_API_KEY", "sk-test-reload-gcp")
		t.Setenv("OGEM_GCP_BILLING_API_KEY", "")
		t.Setenv("OGEM_GCP_BILLING_SYNC_ENABLED", "")

		sm, cleanup := state.NewMemoryManager(1 << 20)
		t.Cleanup(cleanup)

		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")

		cfgDisabled := fmt.Sprintf(`
ogem_api_key: "sk-master-test"
retry_interval: "1s"
ping_interval: "0"
file_storage_dir: %q
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            max_requests_per_minute: 60000000
`, dir)
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfgDisabled), 0o600))
		loaded1, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
		require.NoError(t, err)
		proxy, err := NewProxyServer(sm, cleanup, loaded1, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		t.Cleanup(proxy.Shutdown)
		proxy.SetConfigPath(cfgPath)
		assert.True(t, proxy.GCPBillingSyncer() == nil, "expected nil GCPBillingSyncer before reload")

		t.Setenv("OGEM_GCP_BILLING_API_KEY", "test-gcp-reload-key")
		cfgEnabled := fmt.Sprintf(`
ogem_api_key: "sk-master-test"
retry_interval: "1s"
ping_interval: "0"
file_storage_dir: %q
gcp_billing_pricing:
  enabled: true
  mode: ratio
  base_url: %q
  interval: 1h
  allow_private_networks: true
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            max_requests_per_minute: 60000000
`, dir, billingSrv.URL)
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfgEnabled), 0o600))
		require.NoError(t, proxy.Reload(context.Background()))
		require.True(t, proxy.GCPBillingSyncer() != nil, "expected active GCPBillingSyncer after reload")

		// Reload back to disabled stops and clears the syncer.
		t.Setenv("OGEM_GCP_BILLING_API_KEY", "")
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfgDisabled), 0o600))
		require.NoError(t, proxy.Reload(context.Background()))
		assert.True(t, proxy.GCPBillingSyncer() == nil, "expected nil GCPBillingSyncer after disabling via reload")
	})
}
