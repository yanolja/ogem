package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

func attachCustomEndpointWithStatus(
	t *testing.T,
	proxy *ModelProxy,
	ep provider.AiEndpoint,
	latency time.Duration,
	regionTags []string,
	models []*ogem.SupportedModel,
) {
	t.Helper()
	proxy.mutex.Lock()
	defer proxy.mutex.Unlock()
	proxy.endpoints = append(proxy.endpoints, ep)
	if proxy.endpointStatus == nil {
		proxy.endpointStatus = ogem.ProvidersStatus{}
	}
	prov := ep.Provider()
	reg := ep.Region()
	if proxy.endpointStatus[prov] == nil {
		proxy.endpointStatus[prov] = &ogem.ProviderStatus{
			Regions: map[string]*ogem.RegionStatus{},
		}
	}
	if proxy.endpointStatus[prov].Regions == nil {
		proxy.endpointStatus[prov].Regions = map[string]*ogem.RegionStatus{}
	}
	proxy.endpointStatus[prov].Regions[reg] = &ogem.RegionStatus{
		Models:  models,
		Tags:    regionTags,
		Latency: latency,
	}
}

func TestGatewayParity_RoutingTagsAndExclusiveIsolation(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
		OgemApiKey:      "test-key",
		FileStorageDir:  t.TempDir(),
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	usExclusive := &flexMockEndpoint{providerName: "vertex", regionName: "us-central1"}
	euStandard := &flexMockEndpoint{providerName: "vertex", regionName: "europe-west4"}

	// Make US faster so untagged requests would pick it if exclusive weren't enforced.
	attachCustomEndpointWithStatus(t, proxy, usExclusive, 5*time.Millisecond, []string{"us-residency", "exclusive"}, []*ogem.SupportedModel{
		{Name: "gemini-3.7-flash", Tags: []string{"tier-a"}},
	})
	attachCustomEndpointWithStatus(t, proxy, euStandard, 50*time.Millisecond, []string{"eu-residency"}, []*ogem.SupportedModel{
		{Name: "gemini-3.7-flash", Tags: []string{"tier-b"}},
	})

	handler := proxy.WrapHTTPHandler(proxy.HandleAuthentication(proxy.HandleChatCompletions))

	// 1. Untagged request must exclude the "exclusive" endpoint and route to euStandard.
	reqUntagged := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqUntagged.Header.Set("Authorization", "Bearer test-key")
	recUntagged := httptest.NewRecorder()
	handler.ServeHTTP(recUntagged, reqUntagged)
	require.Equal(t, http.StatusOK, recUntagged.Code)
	assert.Equal(t, "europe-west4", recUntagged.Header().Get("X-Ogem-Region"))

	// 2. X-Ogem-Tags matching region tag routes strictly to usExclusive.
	reqTagged := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqTagged.Header.Set("Authorization", "Bearer test-key")
	reqTagged.Header.Set("X-Ogem-Tags", "us-residency")
	recTagged := httptest.NewRecorder()
	handler.ServeHTTP(recTagged, reqTagged)
	require.Equal(t, http.StatusOK, recTagged.Code)
	assert.Equal(t, "us-central1", recTagged.Header().Get("X-Ogem-Region"))

	// 3. x-litellm-tags matching model-level tag ("tier-a") routes strictly to usExclusive.
	reqModelTag := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqModelTag.Header.Set("Authorization", "Bearer test-key")
	reqModelTag.Header.Set("x-litellm-tags", "tier-a")
	recModelTag := httptest.NewRecorder()
	handler.ServeHTTP(recModelTag, reqModelTag)
	require.Equal(t, http.StatusOK, recModelTag.Code)
	assert.Equal(t, "us-central1", recModelTag.Header().Get("X-Ogem-Region"))

	// 4. Unmatched tag fails closed with 503.
	reqUnknown := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`))
	reqUnknown.Header.Set("Authorization", "Bearer test-key")
	reqUnknown.Header.Set("X-Ogem-Tags", "ap-northeast-nonexistent")
	recUnknown := httptest.NewRecorder()
	handler.ServeHTTP(recUnknown, reqUnknown)
	assert.Equal(t, http.StatusServiceUnavailable, recUnknown.Code)
}

func TestGatewayParity_ResidencyGroupStrictZeroFallback(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
		OgemApiKey:      "test-key",
		FileStorageDir:  t.TempDir(),
		FallbackModels: map[string][]string{
			"gemini-3.7-flash":    {"gpt-6.2-sol"},
			"gemini-3.7-flash:us": {"gpt-6.2-sol"},
		},
		ResidencyGroups: map[string]*config.ResidencyGroupConfig{
			"gemini-3.7-flash:us": {
				Model:          "gemini-3.7-flash",
				Providers:      []string{"vertex"},
				Regions:        []string{"us-*"},
				Tags:           []string{"us-residency"},
				AllowFallbacks: false,
			},
			"gemini-3.7-flash:kr": {
				Model:          "gemini-3.7-flash",
				Providers:      []string{"vertex"},
				Regions:        []string{"asia-northeast3"},
				AllowFallbacks: false,
			},
		},
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	usEP := &flexMockEndpoint{providerName: "vertex", regionName: "us-central1"}
	euEP := &flexMockEndpoint{providerName: "vertex", regionName: "europe-west4"}
	fallbackEP := &flexMockEndpoint{providerName: "openai", regionName: "openai"}

	attachCustomEndpointWithStatus(t, proxy, usEP, 40*time.Millisecond, []string{"us-residency", "exclusive"}, []*ogem.SupportedModel{
		{Name: "gemini-3.7-flash"},
	})
	attachCustomEndpointWithStatus(t, proxy, euEP, 5*time.Millisecond, []string{"eu-residency"}, []*ogem.SupportedModel{
		{Name: "gemini-3.7-flash"},
	})
	attachCustomEndpointWithStatus(t, proxy, fallbackEP, 1*time.Millisecond, nil, []*ogem.SupportedModel{
		{Name: "gpt-6.2-sol"},
	})

	handler := proxy.WrapHTTPHandler(proxy.HandleAuthentication(proxy.HandleChatCompletions))

	// 1. Valid residency group routes strictly to exclusive US Vertex endpoint (even though EU is faster).
	reqUS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.7-flash:us","messages":[{"role":"user","content":"us data"}]}`))
	reqUS.Header.Set("Authorization", "Bearer test-key")
	recUS := httptest.NewRecorder()
	handler.ServeHTTP(recUS, reqUS)
	require.Equal(t, http.StatusOK, recUS.Code)
	assert.Equal(t, "vertex", recUS.Header().Get("X-Ogem-Provider"))
	assert.Equal(t, "us-central1", recUS.Header().Get("X-Ogem-Region"))
	assert.Equal(t, "gemini-3.7-flash", recUS.Header().Get("X-Ogem-Model"))

	// 2. Residency group with no compliant endpoint AND AllowFallbacks=false MUST fail closed
	// and NEVER fall back to EU Vertex OR to fallback_models/caller models: ["gpt-6.2-sol"]!
	reqKR := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "gemini-3.7-flash:kr",
		"models": ["gpt-6.2-sol"],
		"messages": [{"role":"user","content":"kr data"}]
	}`))
	reqKR.Header.Set("Authorization", "Bearer test-key")
	recKR := httptest.NewRecorder()
	handler.ServeHTTP(recKR, reqKR)
	assert.Equal(t, http.StatusServiceUnavailable, recKR.Code)

	fallbackEP.mu.Lock()
	assert.Equal(t, 0, fallbackEP.chatCalls, "strict residency group must never leak to cross-model fallback")
	fallbackEP.mu.Unlock()
	euEP.mu.Lock()
	assert.Equal(t, 0, euEP.chatCalls, "strict residency group must never leak to non-compliant region")
	euEP.mu.Unlock()

	// 3. Same strict zero-fallback check for streaming!
	reqKRStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "gemini-3.7-flash:kr",
		"models": ["gpt-6.2-sol"],
		"stream": true,
		"messages": [{"role":"user","content":"kr stream"}]
	}`))
	reqKRStream.Header.Set("Authorization", "Bearer test-key")
	recKRStream := httptest.NewRecorder()
	handler.ServeHTTP(recKRStream, reqKRStream)
	assert.Equal(t, http.StatusServiceUnavailable, recKRStream.Code)
	fallbackEP.mu.Lock()
	assert.Equal(t, 0, fallbackEP.streamCalls)
	fallbackEP.mu.Unlock()
}

func TestGatewayParity_SessionAffinityFastVariantAndSharedMetrics(t *testing.T) {
	t.Run("session affinity pins multi-turn requests via header and metadata.session_id including with :fast", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{
			CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
			OgemApiKey:      "test-key",
			FileStorageDir:  t.TempDir(),
			Routing: &routing.RoutingConfig{
				Strategy: routing.StrategyRoundRobin,
				SessionAffinity: &routing.SessionAffinityConfig{
					Enabled: true,
					TTL:     10 * time.Minute,
				},
			},
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		ep1 := &flexMockEndpoint{providerName: "vertex", regionName: "us-east5"}
		ep2 := &flexMockEndpoint{providerName: "vertex", regionName: "us-central1"}
		ep3 := &flexMockEndpoint{providerName: "vertex", regionName: "europe-west1"}
		attachCustomEndpointWithStatus(t, proxy, ep1, 10*time.Millisecond, nil, []*ogem.SupportedModel{{Name: "claude-sonnet-4-6", MaxRequestsPerMinute: 60000000}})
		attachCustomEndpointWithStatus(t, proxy, ep2, 30*time.Millisecond, nil, []*ogem.SupportedModel{{Name: "claude-sonnet-4-6", MaxRequestsPerMinute: 60000000}})
		attachCustomEndpointWithStatus(t, proxy, ep3, 60*time.Millisecond, nil, []*ogem.SupportedModel{{Name: "claude-sonnet-4-6", MaxRequestsPerMinute: 60000000}})

		handler := proxy.WrapHTTPHandler(proxy.HandleAuthentication(proxy.HandleChatCompletions))

		// Sticky via X-Session-ID despite round-robin strategy
		var pinnedRegion string
		for i := 0; i < 6; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"turn"}]}`))
			req.Header.Set("Authorization", "Bearer test-key")
			req.Header.Set("X-Session-ID", "conv-sticky-42")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			if i == 0 {
				pinnedRegion = rec.Header().Get("X-Ogem-Region")
			} else {
				assert.Equal(t, pinnedRegion, rec.Header().Get("X-Ogem-Region"))
			}
		}

		// Sticky via body metadata.session_id EVEN when :fast variant triggers ProviderPrefs!
		var fastPinned string
		for i := 0; i < 5; i++ {
			body := `{"model":"claude-sonnet-4-6:fast","metadata":{"session_id":"body-sess-99"},"messages":[{"role":"user","content":"fast sticky"}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-key")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "claude-sonnet-4-6", rec.Header().Get("X-Ogem-Model"))
			if i == 0 {
				fastPinned = rec.Header().Get("X-Ogem-Region")
			} else {
				assert.Equal(t, fastPinned, rec.Header().Get("X-Ogem-Region"))
			}
		}
	})

	t.Run(":fast variant selects lowest-latency endpoint and strips :fast suffix", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{
			CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
			OgemApiKey:      "test-key",
			FileStorageDir:  t.TempDir(),
			Routing: &routing.RoutingConfig{
				Strategy: routing.StrategyRoundRobin,
			},
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		slowEP := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
		fastEP := &flexMockEndpoint{providerName: "groq", regionName: "groq"}
		attachCustomEndpointWithStatus(t, proxy, slowEP, 250*time.Millisecond, nil, []*ogem.SupportedModel{{Name: "llama-4"}})
		attachCustomEndpointWithStatus(t, proxy, fastEP, 12*time.Millisecond, nil, []*ogem.SupportedModel{{Name: "llama-4"}})

		resp, err := proxy.ChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model: "llama-4:fast",
			Messages: []openai.Message{{
				Role:    "user",
				Content: &openai.MessageContent{String: ptrStr("hello fast")},
			}},
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "llama-4", resp.Model)
		fastEP.mu.Lock()
		assert.Equal(t, 1, fastEP.chatCalls)
		fastEP.mu.Unlock()
		slowEP.mu.Lock()
		assert.Equal(t, 0, slowEP.chatCalls)
		slowEP.mu.Unlock()
	})

	t.Run("SyncRoutingMetrics shares latency metrics across two proxies via shared state.Manager", func(t *testing.T) {
		sharedSM, cleanup := state.NewMemoryManager(16 << 20)
		defer cleanup()

		makeCfg := func() *config.Config {
			return &config.Config{
				AllowUnauthenticated: true,
				FileStorageDir:       t.TempDir(),
				Routing: &routing.RoutingConfig{
					Strategy: routing.StrategyLatency,
					SharedMetrics: &routing.SharedMetricsConfig{
						Enabled:      true,
						SyncInterval: time.Hour, // deterministic manual sync via SyncRoutingMetrics
						TTL:          5 * time.Minute,
					},
				},
			}
		}

		podA, err := NewProxyServer(sharedSM, nil, makeCfg(), nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer podA.Shutdown()

		podB, err := NewProxyServer(sharedSM, nil, makeCfg(), nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer podB.Shutdown()

		slowA := &flexMockEndpoint{providerName: "vertex", regionName: "us-west1"}
		fastA := &flexMockEndpoint{providerName: "vertex", regionName: "us-east5"}
		attachCustomEndpointWithStatus(t, podA, slowA, 0, nil, []*ogem.SupportedModel{{Name: "gemini-3.7-flash"}})
		attachCustomEndpointWithStatus(t, podA, fastA, 0, nil, []*ogem.SupportedModel{{Name: "gemini-3.7-flash"}})

		slowB := &flexMockEndpoint{providerName: "vertex", regionName: "us-west1"}
		fastB := &flexMockEndpoint{providerName: "vertex", regionName: "us-east5"}
		attachCustomEndpointWithStatus(t, podB, slowB, 0, nil, []*ogem.SupportedModel{{Name: "gemini-3.7-flash"}})
		attachCustomEndpointWithStatus(t, podB, fastB, 0, nil, []*ogem.SupportedModel{{Name: "gemini-3.7-flash"}})

		// Pod A observes us-west1 is slow (400ms) and us-east5 is fast (15ms).
		podA.router.RecordRequestResult(&routing.EndpointStatus{Endpoint: slowA}, 400*time.Millisecond, 0.001, true, "")
		podA.router.RecordRequestResult(&routing.EndpointStatus{Endpoint: fastA}, 15*time.Millisecond, 0.001, true, "")

		// Pod A publishes; Pod B pulls!
		require.NoError(t, podA.SyncRoutingMetrics(context.Background()))
		require.NoError(t, podB.SyncRoutingMetrics(context.Background()))

		// Pod B now routes directly to fastB (us-east5) without having seen local traffic!
		_, err = podB.ChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model: "gemini-3.7-flash",
			Messages: []openai.Message{{
				Role:    "user",
				Content: &openai.MessageContent{String: ptrStr("hello pod B")},
			}},
		})
		require.NoError(t, err)
		fastB.mu.Lock()
		assert.Equal(t, 1, fastB.chatCalls)
		fastB.mu.Unlock()
		slowB.mu.Lock()
		assert.Equal(t, 0, slowB.chatCalls)
		slowB.mu.Unlock()
	})
}

func TestGatewayParity_BillingCallbackAndAlertingHooks(t *testing.T) {
	var (
		cbMu       sync.Mutex
		cbPayloads []map[string]any
		cbAPIKey   string
	)
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		cbMu.Lock()
		cbAPIKey = r.Header.Get("x-internal-api-key")
		cbPayloads = append(cbPayloads, p)
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer billingSrv.Close()

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		CallerIDHeaders: []string{"X-Ogem-Caller-ID"},
		OgemApiKey:      "test-key",
		FileStorageDir:  t.TempDir(),
		ModelAliases: map[string]string{
			"fast-alias": "gpt-6.2-sol",
		},
		UsageCallback: &billing.CallbackConfig{ //nolint:gosec // synthetic test fixture key
			Enabled:              true,
			URL:                  billingSrv.URL,
			APIKey:               "internal-cb-secret",
			MarginMultiplier:     1.2,
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{},
		},
		Alerting: &alerting.Config{
			Enabled:          true,
			CreditExhaustion: true,
			Burst4xx: alerting.Burst4xxConfig{
				Enabled:            true,
				Window:             time.Minute,
				MinDistinctCallers: 2,
			},
			FailureEpisode: alerting.FailureEpisodeConfig{
				Enabled:              true,
				Window:               time.Minute,
				MinRequests:          2,
				FailureRateThreshold: 0.5,
			},
			QuietPeriod: time.Minute,
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	ep := &flexMockEndpoint{providerName: "openai", regionName: "openai"}
	attachCustomEndpointWithStatus(t, proxy, ep, 10*time.Millisecond, nil, []*ogem.SupportedModel{
		{Name: "gpt-6.2-sol"},
	})

	handler := proxy.WrapHTTPHandler(proxy.HandleAuthentication(proxy.HandleChatCompletions))

	// 1. Sync chat completion triggers the async usage callback with merged metadata + requested_model + margin.
	reqSync := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fast-alias","messages":[{"role":"user","content":"bill me"}]}`))
	reqSync.Header.Set("Authorization", "Bearer test-key")
	reqSync.Header.Set("X-Ogem-Usage-Metadata", `{"executionId":"exec-1","tenant":"acme"}`)
	recSync := httptest.NewRecorder()
	handler.ServeHTTP(recSync, reqSync)
	require.Equal(t, http.StatusOK, recSync.Code)

	// 2. Streaming chat completion also emits billing callback with stream=true.
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"stream bill"}]}`))
	reqStream.Header.Set("Authorization", "Bearer test-key")
	reqStream.Header.Set("X-Ogem-Usage-Metadata", `{"executionId":"exec-2"}`)
	recStream := httptest.NewRecorder()
	handler.ServeHTTP(recStream, reqStream)
	require.Equal(t, http.StatusOK, recStream.Code)

	require.Eventually(t, func() bool {
		cbMu.Lock()
		defer cbMu.Unlock()
		return len(cbPayloads) >= 2
	}, 2*time.Second, 10*time.Millisecond)

	cbMu.Lock()
	assert.Equal(t, "internal-cb-secret", cbAPIKey)
	byExec := map[string]map[string]any{}
	for _, p := range cbPayloads {
		if id, ok := p["executionId"].(string); ok {
			byExec[id] = p
		}
	}
	require.Contains(t, byExec, "exec-1")
	require.Contains(t, byExec, "exec-2")
	attrs1, _ := byExec["exec-1"]["attributes"].(map[string]any)
	assert.Equal(t, "gpt-6.2-sol", attrs1["model"])
	assert.Equal(t, "fast-alias", attrs1["requested_model"])
	assert.Equal(t, "openai", attrs1["provider"])
	assert.Equal(t, false, attrs1["stream"])
	assert.Contains(t, byExec["exec-1"], "upstreamCost")
	attrs2, _ := byExec["exec-2"]["attributes"].(map[string]any)
	assert.Equal(t, true, attrs2["stream"])
	cbMu.Unlock()

	// 3. Upstream 402 triggers immediate credit_exhaustion alert.
	ep.mu.Lock()
	ep.chatFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{
			StatusCode: http.StatusPaymentRequired,
			Type:       "billing_error",
			Message:    "insufficient_quota: credit balance is too low",
		}
	}
	ep.mu.Unlock()

	req402 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"fail 402"}]}`))
	req402.Header.Set("Authorization", "Bearer test-key")
	rec402 := httptest.NewRecorder()
	handler.ServeHTTP(rec402, req402)
	assert.Equal(t, http.StatusPaymentRequired, rec402.Code)

	// 4. Multi-caller 400 errors trigger passthrough_4xx_burst alert.
	ep.mu.Lock()
	ep.chatFn = func(_ context.Context, _ *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		return nil, &provider.HTTPStatusError{
			StatusCode: http.StatusBadRequest,
			Type:       "invalid_request_error",
			Message:    "upstream schema mismatch",
		}
	}
	ep.mu.Unlock()

	for _, proj := range []string{"proj-alpha", "proj-beta"} {
		req400 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"fail 400"}]}`))
		req400.Header.Set("Authorization", "Bearer test-key")
		req400.Header.Set("X-Ogem-Caller-ID", proj)
		rec400 := httptest.NewRecorder()
		handler.ServeHTTP(rec400, req400)
		assert.Equal(t, http.StatusBadRequest, rec400.Code)
	}

	snap := proxy.AlertMonitor().Status()
	kinds := make(map[alerting.AlertKind]bool)
	for _, a := range snap.RecentAlerts {
		kinds[a.Kind] = true
	}
	assert.True(t, kinds[alerting.AlertKindCreditExhaustion], "expected credit_exhaustion alert")
	assert.True(t, kinds[alerting.AlertKindPassthrough4xxBurst], "expected passthrough_4xx_burst alert")
}

func TestGatewayParity_VertexBatchRoutingAndCompletionBilling(t *testing.T) {
	// Fake GCS + Vertex AI Batch Prediction REST server.
	var (
		gcsMu      sync.Mutex
		gcsObjects = map[string][]byte{}
		vertexJob  = map[string]any{
			"name":  "projects/test-proj/locations/global/batchPredictionJobs/job-101",
			"state": "JOB_STATE_SUCCEEDED",
			"outputInfo": map[string]any{
				"gcsOutputDirectory": "gs://test-bucket/batches/out/",
			},
			"completionStats": map[string]any{
				"successfulCount": "1",
				"failedCount":     "0",
			},
		}
		canceled bool
	)

	fakeGCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// GCS upload: POST /upload/storage/v1/b/{bucket}/o?uploadType=media&name={obj}
		if strings.HasPrefix(r.URL.Path, "/upload/storage/v1/b/") {
			objName := r.URL.Query().Get("name")
			ifGen0 := r.URL.Query().Get("ifGenerationMatch") == "0"
			data, _ := io.ReadAll(r.Body)

			gcsMu.Lock()
			if ifGen0 {
				if _, exists := gcsObjects[objName]; exists {
					gcsMu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			gcsObjects[objName] = data
			// Whenever a batch meta.json is uploaded, also seed a sample Gemini output shard so Results & Billing work!
			if strings.HasSuffix(objName, "/meta.json") {
				batchDir := strings.TrimSuffix(objName, "/meta.json")
				shardName := batchDir + "/output/predictions-00001.jsonl"
				row := `{"key":"req-1","response":{"responseId":"resp_gem_1","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Batch hello!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":500,"totalTokenCount":1500}}}` + "\n"
				gcsObjects[shardName] = []byte(row)
			}
			gcsMu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"name": objName})
			return
		}

		// GCS list / get / delete: /storage/v1/b/{bucket}/o...
		if strings.HasPrefix(r.URL.Path, "/storage/v1/b/test-bucket/o") {
			rest := strings.TrimPrefix(r.URL.Path, "/storage/v1/b/test-bucket/o")
			if rest == "" || rest == "/" {
				prefix := r.URL.Query().Get("prefix")
				gcsMu.Lock()
				items := make([]map[string]string, 0)
				for name := range gcsObjects {
					if strings.HasPrefix(name, prefix) {
						items = append(items, map[string]string{"name": name})
					}
				}
				gcsMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				return
			}
			objName := strings.TrimPrefix(rest, "/")
			gcsMu.Lock()
			data, ok := gcsObjects[objName]
			if r.Method == http.MethodDelete {
				delete(gcsObjects, objName)
				gcsMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			gcsMu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.Query().Get("alt") == "media" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"name": objName})
			return
		}

		// Vertex AI batchPredictionJobs endpoints
		if strings.HasSuffix(r.URL.Path, "/batchPredictionJobs") && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(vertexJob)
			return
		}
		if strings.HasSuffix(r.URL.Path, ":cancel") && r.Method == http.MethodPost {
			gcsMu.Lock()
			canceled = true
			vertexJob["state"] = "JOB_STATE_CANCELLING"
			gcsMu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if strings.Contains(r.URL.Path, "/batchPredictionJobs/") && r.Method == http.MethodGet {
			gcsMu.Lock()
			jobCopy := make(map[string]any, len(vertexJob))
			for k, v := range vertexJob {
				jobCopy[k] = v
			}
			gcsMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(jobCopy)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeGCP.Close()

	var (
		cbMu       sync.Mutex
		cbPayloads []map[string]any
	)
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		cbMu.Lock()
		cbPayloads = append(cbPayloads, p)
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer billingSrv.Close()

	sm, cleanup := state.NewMemoryManager(16 << 20)
	vm := auth.NewMemoryManager()
	vkA, err := vm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	vkB, err := vm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	cfg := &config.Config{
		CallerIDHeaders:   []string{"X-Ogem-Caller-ID"},
		OgemApiKey:        "master-data-key",
		EnableVirtualKeys: true,
		FileStorageDir:    t.TempDir(),
		UsageCallback: &billing.CallbackConfig{
			Enabled:              true,
			URL:                  billingSrv.URL,
			APIKey:               "cb-key",
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, vm, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	// Inject VertexBatchClient with static OAuth2 token source & billing hook backed by fakeGCP.
	vbClient, err := vertex.NewVertexBatchClient(vertex.BatchConfig{
		Project:        "test-proj",
		Region:         "us-east5",
		GeminiRegion:   "global",
		Bucket:         "test-bucket",
		APIBaseURL:     fakeGCP.URL + "/v1",
		StorageBaseURL: fakeGCP.URL,
		HTTPClient:     fakeGCP.Client(),
		TokenSource:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fake-gcp-token"}), //nolint:gosec // synthetic test bearer token
		OnBatchCompleted: func(_ context.Context, summary vertex.BatchBillingSummary) {
			proxy.UsageCallback().Report(billing.UsageEvent{
				Cost:         0.00125,
				Model:        summary.Model,
				Provider:     "vertex",
				InputTokens:  summary.InputTokens,
				OutputTokens: summary.OutputTokens,
				ExtraAttributes: map[string]any{
					"batch_id": summary.BatchID,
				},
			})
		},
	})
	require.NoError(t, err)
	proxy.SetVertexBatchClient(vbClient)

	// 1. Tenant A creates a Gemini batch -> dispatched to VertexBatchClient!
	createBody := `{"requests":[{"custom_id":"req-1","params":{"model":"gemini-2.5-flash","max_tokens":128,"messages":[{"role":"user","content":"hello batch"}]}}]}`
	reqCreate := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(createBody))
	reqCreate.Header.Set("x-api-key", vkA.Key)
	recCreate := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchCreate)(recCreate, reqCreate)
	require.Equal(t, http.StatusOK, recCreate.Code, recCreate.Body.String())

	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))
	assert.True(t, vertex.IsVertexBatchID(created.ID), "expected msgbatch_vtx_* ID, got %q", created.ID)

	// 2. Tenant B CANNOT read Tenant A's batch (strict tenant isolation)!
	reqGetB := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+created.ID, nil)
	reqGetB.Header.Set("x-api-key", vkB.Key)
	recGetB := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchGet)(recGetB, reqGetB)
	assert.Equal(t, http.StatusNotFound, recGetB.Code)

	// 3. Tenant A lists batches -> sees own Vertex batch; Tenant B sees empty list.
	reqListA := httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil)
	reqListA.Header.Set("x-api-key", vkA.Key)
	recListA := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchList)(recListA, reqListA)
	require.Equal(t, http.StatusOK, recListA.Code)
	assert.Contains(t, recListA.Body.String(), created.ID)

	reqListB := httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil)
	reqListB.Header.Set("x-api-key", vkB.Key)
	recListB := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchList)(recListB, reqListB)
	require.Equal(t, http.StatusOK, recListB.Code)
	assert.NotContains(t, recListB.Body.String(), created.ID)

	// 4. Tenant A retrieves status (also fires atomic OnBatchCompleted -> billing callback ONCE!).
	reqGetA := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+created.ID, nil)
	reqGetA.Header.Set("x-api-key", vkA.Key)
	recGetA := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchGet)(recGetA, reqGetA)
	require.Equal(t, http.StatusOK, recGetA.Code)

	require.Eventually(t, func() bool {
		cbMu.Lock()
		defer cbMu.Unlock()
		return len(cbPayloads) == 1
	}, 2*time.Second, 10*time.Millisecond)

	// 5. Tenant A streams JSONL results.
	reqResA := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+created.ID+"/results", nil)
	reqResA.Header.Set("x-api-key", vkA.Key)
	recResA := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchResults)(recResA, reqResA)
	require.Equal(t, http.StatusOK, recResA.Code)
	assert.Equal(t, "application/x-jsonl", recResA.Header().Get("Content-Type"))
	assert.Contains(t, recResA.Body.String(), "Batch hello!")

	// 6. Tenant A cancels batch.
	reqCancel := httptest.NewRequest(http.MethodPost, "/v1/messages/batches/"+created.ID+"/cancel", nil)
	reqCancel.Header.Set("x-api-key", vkA.Key)
	recCancel := httptest.NewRecorder()
	proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchCancel)(recCancel, reqCancel)
	require.Equal(t, http.StatusOK, recCancel.Code)
	gcsMu.Lock()
	assert.True(t, canceled)
	gcsMu.Unlock()
}

func TestGatewayParity_HotReloadSwapsSubsystems(t *testing.T) {
	tmpDir := t.TempDir()
	cfgFile := filepath.Join(tmpDir, "reload.yaml")
	initialYAML := `
allow_unauthenticated: true
residency_groups:
  "m:us":
    model: "m"
    regions: ["us-central1"]
`
	require.NoError(t, os.WriteFile(cfgFile, []byte(initialYAML), 0o600))

	cfg, err := config.LoadConfig(cfgFile, zap.NewNop().Sugar())
	require.NoError(t, err)
	cfg.FileStorageDir = tmpDir

	sm, cleanup := state.NewMemoryManager(16 << 20)
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.SetConfigPath(cfgFile)

	_, ok := proxy.resolveResidencyGroup("m:us")
	assert.True(t, ok)
	assert.Nil(t, proxy.AlertMonitor())
	assert.Empty(t, proxy.PassthroughPrefixes())

	updatedYAML := `
allow_unauthenticated: true
residency_groups:
  "m:eu":
    model: "m"
    regions: ["europe-west4"]
alerting:
  enabled: true
  credit_exhaustion: true
passthrough_routes:
  - name: "ext"
    path_prefix: "/ext/v1"
    target_url: "https://example.com"
`
	require.NoError(t, os.WriteFile(cfgFile, []byte(updatedYAML), 0o600))
	require.NoError(t, proxy.Reload(context.Background()))

	_, okUS := proxy.resolveResidencyGroup("m:us")
	assert.False(t, okUS)
	_, okEU := proxy.resolveResidencyGroup("m:eu")
	assert.True(t, okEU)
	require.NotNil(t, proxy.AlertMonitor())
	assert.True(t, proxy.AlertMonitor().Enabled())
	assert.Equal(t, []string{"/ext/v1"}, proxy.PassthroughPrefixes())
}

func ptrStr(s string) *string { return &s }

// Ensure bytes import stays used cleanly if needed.
var _ = bytes.NewReader
