package cache

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/openai"
)

func TestCacheManager_UnconditionalTenantIsolationWithPerTenantLimitsFalse(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	ctx := context.Background()

	prompt := "Summarize Q4 financial report for Acme Corp"
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: stringPtr(prompt)},
			},
		},
	}
	secretResp := &openai.ChatCompletionResponse{
		Id:    "tenant-a-secret-resp",
		Model: "gpt-6.2-sol",
	}

	t.Run("StrategySemantic isolates tenants when PerTenantLimits is false", func(t *testing.T) {
		mgr, err := NewCacheManager(&CacheConfig{
			Enabled:         true,
			Strategy:        StrategySemantic,
			Backend:         BackendMemory,
			DefaultTTL:      time.Hour,
			MaxEntries:      100,
			PerTenantLimits: false,
			SemanticConfig: &SemanticConfig{
				SimilarityThreshold: 0.8,
				EmbeddingModel:      "text-embedding-3-small",
			},
		}, nil, logger)
		require.NoError(t, err)
		defer mgr.Stop()

		mgr.SetEmbedder(&testEmbedder{
			vectors: map[string][]float32{
				prompt:                         {1.0, 0.0, 0.0},
				"Summarize Q4 financial brief": {0.99, 0.14, 0.0},
			},
		})

		require.NoError(t, mgr.Store(ctx, req, secretResp, "tenant-a"))

		similarReq := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				{
					Role:    "user",
					Content: &openai.MessageContent{String: stringPtr("Summarize Q4 financial brief")},
				},
			},
		}

		// Tenant A gets a semantic hit.
		hitA, err := mgr.Lookup(ctx, similarReq, "tenant-a")
		require.NoError(t, err)
		assert.True(t, hitA.Found)
		assert.Equal(t, "tenant-a-secret-resp", hitA.Entry.Response.Id)

		// Tenant B MUST NOT see Tenant A's cached response even with PerTenantLimits=false.
		missB, err := mgr.Lookup(ctx, similarReq, "tenant-b")
		require.NoError(t, err)
		assert.False(t, missB.Found)

		// Empty tenant MUST NOT see Tenant A's cached response either.
		missEmpty, err := mgr.Lookup(ctx, similarReq, "")
		require.NoError(t, err)
		assert.False(t, missEmpty.Found)
	})

	t.Run("StrategyToken isolates tenants when PerTenantLimits is false", func(t *testing.T) {
		mgr, err := NewCacheManager(&CacheConfig{
			Enabled:         true,
			Strategy:        StrategyToken,
			Backend:         BackendMemory,
			DefaultTTL:      time.Hour,
			MaxEntries:      100,
			PerTenantLimits: false,
			TokenConfig: &TokenConfig{
				TokenSimilarityThreshold: 0.5,
				MaxTokenDistance:         3,
				EnableFuzzyMatching:      true,
				NormalizeTokens:          true,
				IgnoreCase:               true,
			},
		}, nil, logger)
		require.NoError(t, err)
		defer mgr.Stop()

		require.NoError(t, mgr.Store(ctx, req, secretResp, "tenant-a"))

		// Tenant A gets a token hit.
		hitA, err := mgr.Lookup(ctx, req, "tenant-a")
		require.NoError(t, err)
		assert.True(t, hitA.Found)

		// Tenant B MUST NOT get a token hit even with PerTenantLimits=false.
		missB, err := mgr.Lookup(ctx, req, "tenant-b")
		require.NoError(t, err)
		assert.False(t, missB.Found)
	})

	t.Run("StrategyExact enforces entry.TenantID defense-in-depth", func(t *testing.T) {
		mgr, err := NewCacheManager(&CacheConfig{
			Enabled:         true,
			Strategy:        StrategyExact,
			Backend:         BackendMemory,
			DefaultTTL:      time.Hour,
			MaxEntries:      100,
			PerTenantLimits: false,
		}, nil, logger)
		require.NoError(t, err)
		defer mgr.Stop()

		cacheReq := mgr.convertToCacheRequest(req)
		keyForB := mgr.generateCacheKey(cacheReq, "tenant-b")
		// Simulate a misfiled entry stored under tenant-b's key with TenantID=tenant-a.
		mgr.mutex.Lock()
		mgr.memoryCache[keyForB] = &CacheEntry{
			Key:       keyForB,
			Request:   cacheReq,
			Response:  secretResp,
			TenantID:  "tenant-a",
			ExpiresAt: time.Now().Add(time.Hour),
		}
		mgr.mutex.Unlock()

		res, err := mgr.lookupExact(cacheReq, "tenant-b")
		require.NoError(t, err)
		assert.False(t, res.Found)
	})
}

func TestCacheManager_CanonicalCacheKeyCoversFullRequestSurface(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mgr, err := NewCacheManager(&CacheConfig{
		Enabled:       true,
		Strategy:      StrategyExact,
		Backend:       BackendMemory,
		DefaultTTL:    time.Hour,
		MaxEntries:    100,
		EnableMetrics: false,
	}, nil, logger)
	require.NoError(t, err)
	defer mgr.Stop()

	ctx := context.Background()
	baseReq := func() *openai.ChatCompletionRequest {
		return &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: stringPtr("What is the weather?")}},
			},
		}
	}

	reqBase := baseReq()
	keyBase := mgr.generateCacheKey(mgr.convertToCacheRequest(reqBase), "t1")
	require.NotEmpty(t, keyBase)

	// Distinct Tools -> distinct key.
	reqTool := baseReq()
	reqTool.Tools = []openai.Tool{
		{Type: "function", Function: openai.FunctionTool{Name: "get_weather"}},
	}
	keyTool := mgr.generateCacheKey(mgr.convertToCacheRequest(reqTool), "t1")
	assert.NotEqual(t, keyBase, keyTool)

	// Distinct ToolChoice -> distinct key.
	reqChoice := baseReq()
	reqChoice.Tools = reqTool.Tools
	choiceVal := openai.ToolChoiceValue("required")
	reqChoice.ToolChoice = &openai.ToolChoice{Value: &choiceVal}
	keyChoice := mgr.generateCacheKey(mgr.convertToCacheRequest(reqChoice), "t1")
	assert.NotEqual(t, keyTool, keyChoice)

	// Distinct ResponseFormat -> distinct key.
	reqSchema := baseReq()
	reqSchema.ResponseFormat = &openai.ResponseFormat{Type: "json_object"}
	keySchema := mgr.generateCacheKey(mgr.convertToCacheRequest(reqSchema), "t1")
	assert.NotEqual(t, keyBase, keySchema)

	// Distinct Seed -> distinct key.
	reqSeed1 := baseReq()
	reqSeed1.Seed = int32Ptr(42)
	reqSeed2 := baseReq()
	reqSeed2.Seed = int32Ptr(99)
	assert.NotEqual(t, mgr.generateCacheKey(mgr.convertToCacheRequest(reqSeed1), "t1"), mgr.generateCacheKey(mgr.convertToCacheRequest(reqSeed2), "t1"))

	// Distinct StopSequences -> distinct key.
	reqStop := baseReq()
	reqStop.StopSequences = &openai.StopSequences{Sequences: []string{"END"}}
	assert.NotEqual(t, keyBase, mgr.generateCacheKey(mgr.convertToCacheRequest(reqStop), "t1"))

	// Distinct ProviderRoutingPrefs -> distinct key.
	reqProv := baseReq()
	reqProv.Provider = &openai.ProviderRoutingPrefs{Only: []string{"anthropic"}, ZDR: true}
	assert.NotEqual(t, keyBase, mgr.generateCacheKey(mgr.convertToCacheRequest(reqProv), "t1"))

	// Distinct PolicyVersion -> distinct key and Store/Lookup isolation.
	mgr.SetPolicyVersion("policy-v1")
	require.NoError(t, mgr.Store(ctx, reqBase, &openai.ChatCompletionResponse{Id: "resp-v1"}, "t1"))
	hitV1, err := mgr.Lookup(ctx, reqBase, "t1")
	require.NoError(t, err)
	assert.True(t, hitV1.Found)
	assert.Equal(t, "resp-v1", hitV1.Entry.Response.Id)

	mgr.SetPolicyVersion("policy-v2")
	missV2, err := mgr.Lookup(ctx, reqBase, "t1")
	require.NoError(t, err)
	assert.False(t, missV2.Found)

	// Unmarshalable payload fails closed (returns empty key and skips cache instead of lossy fallback).
	badCacheReq := &CacheRequest{
		Model:    "gpt-6.2-sol",
		Settings: map[string]interface{}{"unmarshalable": make(chan int)},
	}
	assert.Empty(t, mgr.generateCacheKey(badCacheReq, "t1"))
	assert.Empty(t, mgr.generateHash(badCacheReq))

	lookupBad, err := mgr.lookupExact(badCacheReq, "t1")
	require.NoError(t, err)
	assert.False(t, lookupBad.Found)
}

func TestCacheAPI_SetManagerLiveSwapAndConcurrency(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mgr1 := createTestAPICacheManager(t, StrategyExact)
	mgr2 := createTestAPICacheManager(t, StrategyExact)

	ctx := context.Background()
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("manager 1 entry")}},
		},
	}
	require.NoError(t, mgr1.Store(ctx, req, &openai.ChatCompletionResponse{Id: "m1-resp"}, "t1"))

	api := NewCacheAPI(mgr1, allowCacheGuard(), logger)
	router := mux.NewRouter()
	api.RegisterRoutes(router)

	// Before swap, /cache/stats reflects mgr1 (1 entry).
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cache/stats", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var stats1 CacheStats
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &stats1))
	assert.Equal(t, int64(1), stats1.TotalEntries)

	// Hot-swap to mgr2 (0 entries initially, then store 2 entries).
	api.SetManager(mgr2)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cache/stats", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var stats2 CacheStats
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &stats2))
	assert.Equal(t, int64(0), stats2.TotalEntries)

	// Swapping to nil fails safely with 503 instead of panicking.
	api.SetManager(nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cache/stats", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Race-free concurrent SetManager swaps alongside live HTTP reads.
	api.SetManager(mgr1)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if worker%2 == 0 {
					if j%2 == 0 {
						api.SetManager(mgr1)
					} else {
						api.SetManager(mgr2)
					}
				} else {
					r := httptest.NewRecorder()
					router.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/cache/stats", nil))
					assert.Equal(t, http.StatusOK, r.Code)
					r2 := httptest.NewRecorder()
					router.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, "/cache/entries", nil))
					assert.Equal(t, http.StatusOK, r2.Code)
				}
			}
		}(i)
	}
	wg.Wait()
}
