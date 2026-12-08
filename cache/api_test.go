package cache

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/auth"
)

func allowCacheGuard() auth.Guard {
	return auth.GuardFunc(func(*http.Request) auth.Decision {
		return auth.DecisionAllow
	})
}

func masterCacheGuard(secret string) auth.Guard {
	return auth.NewGate(auth.GateConfig{MasterKey: auth.NewSecret(secret)}).MasterGuard()
}

func createTestAPICacheManager(t *testing.T, strategy CacheStrategy) *CacheManager {
	t.Helper()
	logger := zaptest.NewLogger(t).Sugar()
	cfg := &CacheConfig{
		Enabled:       true,
		Strategy:      strategy,
		Backend:       BackendMemory,
		DefaultTTL:    time.Hour,
		MaxTTL:        24 * time.Hour,
		MaxEntries:    1000,
		MaxMemoryMB:   100,
		EnableMetrics: false,
	}
	if strategy == StrategyAdaptive {
		cfg.AdaptiveConfig = &AdaptiveConfig{
			LearningWindow:         time.Hour,
			MinSamples:             10,
			Sensitivity:            0.1,
			HighHitThreshold:       0.8,
			LowHitThreshold:        0.3,
			EnablePatternDetection: true,
			EnableAutoTuning:       false,
			TuningInterval:         time.Hour,
		}
	}
	mgr, err := NewCacheManager(cfg, nil, logger)
	require.NoError(t, err)
	t.Cleanup(func() {
		mgr.Stop()
	})
	return mgr
}

func TestNewCacheAPI(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mgr := createTestAPICacheManager(t, StrategyExact)

	t.Run("nil guard defaults to fail-closed deny-all guard", func(t *testing.T) {
		api := NewCacheAPI(mgr, nil, logger)
		require.NotNil(t, api)
		require.NotNil(t, api.guard)

		req := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
		rec := httptest.NewRecorder()
		api.GetCacheStats(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("stores provided guard and manager", func(t *testing.T) {
		guard := allowCacheGuard()
		api := NewCacheAPI(mgr, guard, logger)
		require.NotNil(t, api)
		assert.Equal(t, mgr, api.cacheManager)
		assert.Equal(t, logger, api.logger)
	})
}

func TestCacheAPI_FailClosedAuthorization(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mgr := createTestAPICacheManager(t, StrategyAdaptive)

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/cache/stats", ""},
		{http.MethodGet, "/cache/stats/tenant/tenant-1", ""},
		{http.MethodPost, "/cache/clear", ""},
		{http.MethodPost, "/cache/clear/tenant/tenant-1", ""},
		{http.MethodGet, "/cache/config", ""},
		{http.MethodPut, "/cache/config", `{"MaxEntries":100,"MaxMemoryMB":100,"DefaultTTL":60000000000}`},
		{http.MethodGet, "/cache/entries", ""},
		{http.MethodGet, "/cache/entries/test-key", ""},
		{http.MethodDelete, "/cache/entries/test-key", ""},
		{http.MethodGet, "/cache/adaptive/state", ""},
		{http.MethodPost, "/cache/adaptive/strategy", `{"strategy":"exact"}`},
		{http.MethodPost, "/cache/warm", `{"patterns":["hello"]}`},
		{http.MethodPost, "/cache/preload", `{"entries":[]}`},
		{http.MethodGet, "/cache/analysis", ""},
		{http.MethodGet, "/cache/insights", ""},
	}

	t.Run("nil guard fails closed across all registered routes", func(t *testing.T) {
		api := NewCacheAPI(mgr, nil, logger)
		router := mux.NewRouter()
		api.RegisterRoutes(router)

		for _, tc := range routes {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s must fail closed with 403", tc.method, tc.path)
		}
	})

	t.Run("nil guard fails closed on direct handler invocations", func(t *testing.T) {
		api := &CacheAPI{cacheManager: mgr, logger: logger}

		directCalls := []struct {
			name    string
			handler http.HandlerFunc
			method  string
			path    string
		}{
			{"GetCacheStats", api.GetCacheStats, http.MethodGet, "/cache/stats"},
			{"GetTenantCacheStats", api.GetTenantCacheStats, http.MethodGet, "/cache/stats/tenant/t1"},
			{"ClearCache", api.ClearCache, http.MethodPost, "/cache/clear"},
			{"ClearTenantCache", api.ClearTenantCache, http.MethodPost, "/cache/clear/tenant/t1"},
			{"GetCacheConfig", api.GetCacheConfig, http.MethodGet, "/cache/config"},
			{"UpdateCacheConfig", api.UpdateCacheConfig, http.MethodPut, "/cache/config"},
			{"ListCacheEntries", api.ListCacheEntries, http.MethodGet, "/cache/entries"},
			{"GetCacheEntry", api.GetCacheEntry, http.MethodGet, "/cache/entries/k1"},
			{"DeleteCacheEntry", api.DeleteCacheEntry, http.MethodDelete, "/cache/entries/k1"},
			{"GetAdaptiveState", api.GetAdaptiveState, http.MethodGet, "/cache/adaptive/state"},
			{"SetAdaptiveStrategy", api.SetAdaptiveStrategy, http.MethodPost, "/cache/adaptive/strategy"},
			{"WarmCache", api.WarmCache, http.MethodPost, "/cache/warm"},
			{"PreloadCache", api.PreloadCache, http.MethodPost, "/cache/preload"},
			{"GetCacheAnalysis", api.GetCacheAnalysis, http.MethodGet, "/cache/analysis"},
			{"GetCacheInsights", api.GetCacheInsights, http.MethodGet, "/cache/insights"},
		}

		for _, tc := range directCalls {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code, "direct call %s must fail closed with 403", tc.name)
		}
	})

	t.Run("master key guard enforces 401 missing auth, 403 wrong key, 200 valid master key", func(t *testing.T) {
		const masterSecret = "cache-master-secret"
		api := NewCacheAPI(mgr, masterCacheGuard(masterSecret), logger)
		router := mux.NewRouter()
		api.RegisterRoutes(router)

		// Missing auth -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
		recNoAuth := httptest.NewRecorder()
		router.ServeHTTP(recNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, recNoAuth.Code)

		// Wrong key -> 403
		reqWrong := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-secret")
		recWrong := httptest.NewRecorder()
		router.ServeHTTP(recWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, recWrong.Code)

		// Valid master key -> 200
		reqOK := httptest.NewRequest(http.MethodGet, "/cache/stats", nil)
		reqOK.Header.Set("Authorization", "Bearer "+masterSecret)
		recOK := httptest.NewRecorder()
		router.ServeHTTP(recOK, reqOK)
		assert.Equal(t, http.StatusOK, recOK.Code)

		// Valid master key on mutating endpoint -> 200
		reqStrat := httptest.NewRequest(http.MethodPost, "/cache/adaptive/strategy", strings.NewReader(`{"strategy":"exact","reason":"test"}`))
		reqStrat.Header.Set("Authorization", "Bearer "+masterSecret)
		recStrat := httptest.NewRecorder()
		router.ServeHTTP(recStrat, reqStrat)
		assert.Equal(t, http.StatusOK, recStrat.Code)
	})
}

func TestCacheAPI_OversizedBodyRejected(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mgr := createTestAPICacheManager(t, StrategyAdaptive)
	api := NewCacheAPI(mgr, allowCacheGuard(), logger)
	router := mux.NewRouter()
	api.RegisterRoutes(router)

	largeValue := strings.Repeat("x", maxCacheAPIBodyBytes+1024)

	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{
			name:   "PUT /cache/config",
			method: http.MethodPut,
			path:   "/cache/config",
			body:   mustMarshalJSON(t, map[string]interface{}{"MaxEntries": 100, "MaxMemoryMB": 100, "DefaultTTL": time.Minute, "Extra": largeValue}),
		},
		{
			name:   "POST /cache/adaptive/strategy",
			method: http.MethodPost,
			path:   "/cache/adaptive/strategy",
			body:   mustMarshalJSON(t, SetStrategyRequest{Strategy: StrategyExact, Reason: largeValue}),
		},
		{
			name:   "POST /cache/warm",
			method: http.MethodPost,
			path:   "/cache/warm",
			body:   mustMarshalJSON(t, WarmCacheRequest{Patterns: []string{largeValue}}),
		},
		{
			name:   "POST /cache/preload",
			method: http.MethodPost,
			path:   "/cache/preload",
			body:   mustMarshalJSON(t, PreloadCacheRequest{TenantID: largeValue}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

			var errResp map[string]map[string]interface{}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, "request_too_large", errResp["error"]["type"])
		})
	}
}

func mustMarshalJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
