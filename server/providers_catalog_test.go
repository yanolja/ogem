package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/bfl"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/provider/deepgram"
	"github.com/yanolja/ogem/provider/elevenlabs"
	"github.com/yanolja/ogem/provider/watsonx"
	"github.com/yanolja/ogem/state"
)

func testDummyKey(name string) string {
	return "test-" + name + "-key"
}

func TestNewEndpoint_NewNativeProviders(t *testing.T) {
	t.Run("nil config fails closed", func(t *testing.T) {
		ep, err := newEndpoint("elevenlabs", "elevenlabs", nil)
		require.Error(t, err)
		assert.Nil(t, ep)
	})

	t.Run("elevenlabs wires cleanly and fails closed without key", func(t *testing.T) {
		_, err := newEndpoint("elevenlabs", "elevenlabs", &config.Config{})
		require.Error(t, err)

		ep, err := newEndpoint("elevenlabs", "elevenlabs", &config.Config{
			ElevenLabsApiKey:  "test-el-key",
			ElevenLabsBaseUrl: "https://el.custom.example/v1",
		})
		require.NoError(t, err)
		require.IsType(t, (*elevenlabs.Endpoint)(nil), ep)
		assert.Equal(t, "elevenlabs", ep.Provider())
		assert.Equal(t, "elevenlabs", ep.Region())
		require.NoError(t, ep.Shutdown())

		_, err = newEndpoint("elevenlabs", "elevenlabs", &config.Config{
			ElevenLabsApiKey:  "test-el-key",
			ElevenLabsBaseUrl: "ftp://invalid.example",
		})
		require.Error(t, err)
	})

	t.Run("deepgram wires cleanly and fails closed without key", func(t *testing.T) {
		_, err := newEndpoint("deepgram", "deepgram", &config.Config{})
		require.Error(t, err)

		ep, err := newEndpoint("deepgram", "us-east", &config.Config{
			DeepgramApiKey:  "test-dg-key",
			DeepgramBaseUrl: "https://dg.custom.example/v1",
		})
		require.NoError(t, err)
		require.IsType(t, (*deepgram.Endpoint)(nil), ep)
		assert.Equal(t, "deepgram", ep.Provider())
		assert.Equal(t, "us-east", ep.Region())
		require.NoError(t, ep.Shutdown())
	})

	t.Run("bfl wires cleanly and fails closed without key", func(t *testing.T) {
		_, err := newEndpoint("bfl", "bfl", &config.Config{})
		require.Error(t, err)

		ep, err := newEndpoint("bfl", "eu-west", &config.Config{
			BflApiKey:  testDummyKey("bfl"),
			BflBaseUrl: "https://bfl.custom.example/v1",
		})
		require.NoError(t, err)
		require.IsType(t, (*bfl.Endpoint)(nil), ep)
		assert.Equal(t, "bfl", ep.Provider())
		assert.Equal(t, "eu-west", ep.Region())
		require.NoError(t, ep.Shutdown())
	})

	t.Run("watsonx wires cleanly and fails closed without key or project", func(t *testing.T) {
		_, err := newEndpoint("watsonx", "us-south", &config.Config{
			WatsonxProjectID: "proj-1",
		})
		require.Error(t, err)

		_, err = newEndpoint("watsonx", "us-south", &config.Config{
			WatsonxApiKey: "test-wx-key",
		})
		require.Error(t, err)

		ep, err := newEndpoint("watsonx", "eu-de", &config.Config{
			WatsonxApiKey:    "test-wx-key",
			WatsonxProjectID: "proj-1",
			WatsonxBaseUrl:   "https://eu-de.ml.cloud.ibm.com",
			WatsonxIAMUrl:    "https://iam.cloud.ibm.com/identity/token",
		})
		require.NoError(t, err)
		require.IsType(t, (*watsonx.Endpoint)(nil), ep)
		assert.Equal(t, "watsonx", ep.Provider())
		assert.Equal(t, "eu-de", ep.Region())
		require.NoError(t, ep.Shutdown())
	})
}

func TestNewEndpoint_CompatPresetsAllFiveCategories(t *testing.T) {
	t.Run("representative preset from each of the 5 categories", func(t *testing.T) {
		t.Setenv("SCW_SECRET_KEY", "scw-env-key")

		cfg := &config.Config{
			ProviderAPIKeys: map[string][]string{
				"cerebras": {"cerebras-key"},
				"aiml":     {"aiml-key"},
				"upstage":  {"upstage-key"},
			},
		}

		cases := []struct {
			name     string
			region   string
			wantCat  compat.Category
			wantZDR  bool
			checkCfg *config.Config
		}{
			{name: "scaleway", region: "fr-par", wantCat: compat.CategoryEnterprise, wantZDR: true, checkCfg: cfg},
			{name: "cerebras", region: "us", wantCat: compat.CategoryInference, wantZDR: true, checkCfg: cfg},
			{name: "aiml", region: "global", wantCat: compat.CategoryAggregator, wantZDR: false, checkCfg: cfg},
			{name: "upstage", region: "kr", wantCat: compat.CategoryRegional, wantZDR: false, checkCfg: cfg},
			{name: "sglang", region: "local", wantCat: compat.CategoryLocal, wantZDR: true, checkCfg: &config.Config{}},
		}

		for _, tc := range cases {
			preset, ok := compat.LookupPreset(tc.name)
			require.True(t, ok, "preset %q must exist", tc.name)
			assert.Equal(t, tc.wantCat, preset.Category, "preset %q category", tc.name)

			ep, err := newEndpoint(tc.name, tc.region, tc.checkCfg)
			require.NoError(t, err, "newEndpoint(%q) failed", tc.name)
			require.IsType(t, (*compat.Endpoint)(nil), ep)
			assert.Equal(t, tc.name, ep.Provider())
			assert.Equal(t, tc.region, ep.Region())
			assert.Equal(t, tc.wantZDR, isEndpointZDR(ep), "preset %q ZDR", tc.name)
			require.NoError(t, ep.Shutdown())
		}
	})

	t.Run("all 120 compat presets auto-wire cleanly through newEndpoint", func(t *testing.T) {
		presets := compat.AllPresets()
		require.Len(t, presets, 120)

		for _, p := range presets {
			cfg := &config.Config{}
			if p.RequiresAPIKey {
				cfg.ProviderAPIKeys = map[string][]string{
					p.Name: {"test-key-" + p.Name},
				}
			}
			if strings.Contains(p.DefaultBaseURL, "{") {
				cfg.ProviderBaseURLs = map[string]string{
					p.Name: "https://tenant.example.com/v1",
				}
			}
			ep, err := newEndpoint(p.Name, p.Name, cfg)
			require.NoError(t, err, "preset %q failed to wire", p.Name)
			assert.Equal(t, p.Name, ep.Provider())
			assert.Equal(t, p.Name, ep.Region())
			require.NoError(t, ep.Shutdown())
		}
	})
}

func TestNativeAndPresetCatalogInvariants(t *testing.T) {
	assert.Len(t, nativeProviderCatalog, 18)
	assert.Equal(t, 120, compat.PresetCount())

	seen := make(map[string]struct{}, 138)
	for _, def := range nativeProviderCatalog {
		assert.NotEmpty(t, def.name)
		assert.True(t, def.category.Valid(), "native provider %q has invalid category", def.name)
		_, dup := seen[def.name]
		assert.False(t, dup, "duplicate native provider %q", def.name)
		seen[def.name] = struct{}{}
	}
	for _, preset := range compat.AllPresets() {
		_, overlap := seen[preset.Name]
		assert.False(t, overlap, "preset %q collides with native provider", preset.Name)
		seen[preset.Name] = struct{}{}
	}
	assert.Len(t, seen, 138)
}

func TestNormalizeRouteTemplate_Providers(t *testing.T) {
	assert.Equal(t, "/v1/providers", normalizeRouteTemplate("/v1/providers"))
	assert.Equal(t, "/v1/providers", normalizeRouteTemplate("/v1/providers/"))
	assert.Equal(t, "/v1/providers", normalizeRouteTemplate("/v1/providers?category=local&configured=true"))
	assert.Equal(t, "/v1/providers/{id}", normalizeRouteTemplate("/v1/providers/openai"))
	assert.Equal(t, "/v1/providers/{id}", normalizeRouteTemplate("/v1/providers/scaleway?foo=bar"))
}

func TestHandleListProviders_CatalogFiltersAuthAndZeroSecretExposure(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(1024 * 1024)
	defer cleanup()

	const (
		canaryOgemKey    = "ogem-canary-auth-key-9988"
		canaryOpenAIKey  = "sk-canary-openai-secret-1111"
		canaryELKey      = "el-canary-secret-2222"
		canaryDGKey      = "dg-canary-secret-3333"
		canaryBFLKey     = "bfl-canary-secret-4444"
		canaryWXKey      = "wx-canary-secret-5555"
		canaryScaleway   = "scw-canary-secret-6666"
		canaryOVH        = "ovh-canary-secret-7777"
		canaryUpstage    = "upstage-canary-secret-8888"
		canaryAIML       = "aiml-canary-secret-9999"
		canaryELBaseURL  = "https://el-internal-proxy.corp.local/v1"
		canaryOVHBaseURL = "https://ovh-internal-proxy.corp.local/v1"
		canaryWXIAMURL   = "https://iam-internal.corp.local/identity/token"
	)

	cfg := &config.Config{
		RetryInterval:     "1m",
		PingInterval:      "0",
		FileStorageDir:    t.TempDir(),
		OgemApiKey:        canaryOgemKey,
		OpenAiApiKey:      canaryOpenAIKey,
		ElevenLabsApiKey:  canaryELKey,
		ElevenLabsBaseUrl: canaryELBaseURL,
		DeepgramApiKey:    canaryDGKey,
		BflApiKey:         canaryBFLKey,
		WatsonxApiKey:     canaryWXKey,
		WatsonxProjectID:  "wx-project-internal-001",
		WatsonxIAMUrl:     canaryWXIAMURL,
		ProviderAPIKeys: map[string][]string{
			"scaleway": {canaryScaleway},
			"ovhcloud": {canaryOVH},
			"upstage":  {canaryUpstage},
			"aiml":     {canaryAIML},
		},
		ProviderBaseURLs: map[string]string{
			"ovhcloud": canaryOVHBaseURL,
		},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol"}}},
				},
			},
			"elevenlabs": {
				Regions: map[string]*ogem.RegionStatus{
					"elevenlabs": {Models: []*ogem.SupportedModel{{Name: "eleven_multilingual_v2"}}},
				},
			},
			"deepgram": {
				Regions: map[string]*ogem.RegionStatus{
					"deepgram": {Models: []*ogem.SupportedModel{{Name: "nova-3"}}},
				},
			},
			"bfl": {
				Regions: map[string]*ogem.RegionStatus{
					"bfl": {Models: []*ogem.SupportedModel{{Name: "flux-pro-1.1"}}},
				},
			},
			"watsonx": {
				Regions: map[string]*ogem.RegionStatus{
					"us-south": {Models: []*ogem.SupportedModel{{Name: "ibm/granite-3-8b-instruct"}}},
				},
			},
			"scaleway": {
				Regions: map[string]*ogem.RegionStatus{
					"fr-par": {Models: []*ogem.SupportedModel{{Name: "llama-3.3-70b-instruct"}}},
				},
			},
			"ovhcloud": {
				Regions: map[string]*ogem.RegionStatus{
					"eu": {Models: []*ogem.SupportedModel{{Name: "Mistral-Small-3.2-24B-Instruct"}}},
				},
			},
			"upstage": {
				Regions: map[string]*ogem.RegionStatus{
					"kr": {Models: []*ogem.SupportedModel{{Name: "solar-pro2"}}},
				},
			},
			"aiml": {
				Regions: map[string]*ogem.RegionStatus{
					"global": {Models: []*ogem.SupportedModel{{Name: "gpt-6-luna"}}},
				},
			},
			"sglang": {
				Regions: map[string]*ogem.RegionStatus{
					"local": {Models: []*ogem.SupportedModel{{Name: "default"}}},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, auth.NewMemoryManager(), logger)
	require.NoError(t, err)
	defer proxy.Shutdown()

	authedHandler := proxy.HandleAuthentication(proxy.HandleListProviders)

	t.Run("requires authentication", func(t *testing.T) {
		rec := httptest.NewRecorder()
		authedHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/providers", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		recWrong := httptest.NewRecorder()
		reqWrong := httptest.NewRequest(http.MethodGet, "/v1/providers", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-key")
		authedHandler.ServeHTTP(recWrong, reqWrong)
		assert.Equal(t, http.StatusUnauthorized, recWrong.Code)
	})

	t.Run("rejects non-GET with 405", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/v1/providers", nil)
			req.Header.Set("Authorization", "Bearer "+canaryOgemKey)
			authedHandler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "method %s", method)
		}
	})

	t.Run("unfiltered returns all 138 sorted providers with zero secret or internal URL leakage", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/providers", nil)
		req.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		rawBody := rec.Body.String()
		for _, forbidden := range []string{
			canaryOgemKey, canaryOpenAIKey, canaryELKey, canaryDGKey,
			canaryBFLKey, canaryWXKey, canaryScaleway, canaryOVH,
			canaryUpstage, canaryAIML, canaryELBaseURL, canaryOVHBaseURL,
			canaryWXIAMURL, "corp.local", "wx-project-internal-001",
			"default_base_url", "default_headers", "env_api_key",
		} {
			assert.NotContains(t, rawBody, forbidden, "response must never expose %q", forbidden)
		}

		var resp ProviderListResponse
		require.NoError(t, json.Unmarshal([]byte(rawBody), &resp))
		assert.Equal(t, "list", resp.Object)
		assert.Equal(t, 138, resp.Total)
		assert.Equal(t, 18, resp.NativeCount)
		assert.Equal(t, 120, resp.PresetCount)
		require.Len(t, resp.Data, 138)

		byName := make(map[string]ProviderCatalogEntry, len(resp.Data))
		for i, item := range resp.Data {
			if i > 0 {
				assert.Less(t, resp.Data[i-1].Name, item.Name, "entries must be strictly sorted by name")
			}
			byName[item.Name] = item
		}

		// Verify all 10 configured providers show configured=true and accurate metadata.
		for _, name := range []string{"openai", "elevenlabs", "deepgram", "bfl", "watsonx", "scaleway", "ovhcloud", "upstage", "aiml", "sglang"} {
			entry, ok := byName[name]
			require.True(t, ok, "missing provider %q", name)
			assert.True(t, entry.Configured, "provider %q should be configured", name)
		}
		assert.False(t, byName["claude"].Configured)
		assert.False(t, byName["ollama"].Configured)

		// Verify type, category, ZDR, and capabilities spot checks.
		assert.Equal(t, "native", byName["openai"].Type)
		assert.Equal(t, "enterprise", byName["openai"].Category)
		assert.False(t, byName["openai"].ZDR)
		assert.True(t, byName["openai"].Capabilities.Chat)
		assert.True(t, byName["openai"].Capabilities.TextCompletions)

		assert.Equal(t, "native", byName["elevenlabs"].Type)
		assert.True(t, byName["elevenlabs"].Capabilities.Audio)
		assert.False(t, byName["elevenlabs"].Capabilities.Chat)

		assert.Equal(t, "native", byName["deepgram"].Type)
		assert.True(t, byName["deepgram"].Capabilities.Audio)
		assert.False(t, byName["deepgram"].Capabilities.Chat)

		assert.Equal(t, "native", byName["bfl"].Type)
		assert.True(t, byName["bfl"].Capabilities.Images)
		assert.False(t, byName["bfl"].Capabilities.Chat)

		assert.Equal(t, "native", byName["watsonx"].Type)
		assert.Equal(t, "enterprise", byName["watsonx"].Category)
		assert.True(t, byName["watsonx"].Capabilities.Chat)
		assert.True(t, byName["watsonx"].Capabilities.Embeddings)

		assert.Equal(t, "preset", byName["scaleway"].Type)
		assert.True(t, byName["scaleway"].ZDR, "scaleway with default base URL preserves ZDR")
		assert.Equal(t, "preset", byName["ovhcloud"].Type)
		assert.False(t, byName["ovhcloud"].ZDR, "ovhcloud with custom base URL fails-closed ZDR to false")
		assert.Equal(t, "preset", byName["sglang"].Type)
		assert.Equal(t, "local", byName["sglang"].Category)
		assert.True(t, byName["sglang"].ZDR)
	})

	t.Run("category filter covers all 5 categories and rejects invalid category", func(t *testing.T) {
		sum := 0
		for _, cat := range []string{"enterprise", "inference", "aggregator", "regional", "local"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/providers?category="+strings.ToUpper(cat), nil)
			req.Header.Set("Authorization", "Bearer "+canaryOgemKey)
			authedHandler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)

			var resp ProviderListResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, resp.Total, len(resp.Data))
			assert.Equal(t, resp.Total, resp.NativeCount+resp.PresetCount)
			assert.Greater(t, resp.Total, 0, "category %q must have entries", cat)
			for _, item := range resp.Data {
				assert.Equal(t, cat, item.Category)
			}
			sum += resp.Total
		}
		assert.Equal(t, 138, sum)

		recBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodGet, "/v1/providers?category=invalid", nil)
		reqBad.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(recBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, recBad.Code)
	})

	t.Run("configured filter supports true, false, combined filters, and rejects invalid values", func(t *testing.T) {
		recTrue := httptest.NewRecorder()
		reqTrue := httptest.NewRequest(http.MethodGet, "/v1/providers?configured=true", nil)
		reqTrue.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(recTrue, reqTrue)
		require.Equal(t, http.StatusOK, recTrue.Code)

		var respTrue ProviderListResponse
		require.NoError(t, json.Unmarshal(recTrue.Body.Bytes(), &respTrue))
		assert.Equal(t, 10, respTrue.Total)
		assert.Equal(t, 5, respTrue.NativeCount)
		assert.Equal(t, 5, respTrue.PresetCount)
		for _, item := range respTrue.Data {
			assert.True(t, item.Configured)
		}

		recFalse := httptest.NewRecorder()
		reqFalse := httptest.NewRequest(http.MethodGet, "/v1/providers?configured=false", nil)
		reqFalse.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(recFalse, reqFalse)
		require.Equal(t, http.StatusOK, recFalse.Code)

		var respFalse ProviderListResponse
		require.NoError(t, json.Unmarshal(recFalse.Body.Bytes(), &respFalse))
		assert.Equal(t, 128, respFalse.Total)
		for _, item := range respFalse.Data {
			assert.False(t, item.Configured)
		}

		// Combined filter: category=local & configured=true -> only sglang
		recCombined := httptest.NewRecorder()
		reqCombined := httptest.NewRequest(http.MethodGet, "/v1/providers?category=local&configured=true", nil)
		reqCombined.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(recCombined, reqCombined)
		require.Equal(t, http.StatusOK, recCombined.Code)

		var respCombined ProviderListResponse
		require.NoError(t, json.Unmarshal(recCombined.Body.Bytes(), &respCombined))
		require.Len(t, respCombined.Data, 1)
		assert.Equal(t, "sglang", respCombined.Data[0].Name)

		// Invalid configured filter fails closed with 400
		recBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodGet, "/v1/providers?configured=maybe", nil)
		reqBad.Header.Set("Authorization", "Bearer "+canaryOgemKey)
		authedHandler.ServeHTTP(recBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, recBad.Code)
	})

	t.Run("multi-region endpoints intersect ZDR fail-closed and ignore nil entries", func(t *testing.T) {
		zdrEP, err := compat.NewPresetEndpoint("scaleway", "fr-par", "", []string{"scw-key"})
		require.NoError(t, err)
		defer func() { _ = zdrEP.Shutdown() }()

		nonZDREP, err := compat.NewPresetEndpoint("scaleway", "custom", "https://proxy.example.com/v1", []string{"scw-key"})
		require.NoError(t, err)
		defer func() { _ = nonZDREP.Shutdown() }()

		localProxy := &ModelProxy{
			endpoints: []provider.AiEndpoint{nil, zdrEP, nonZDREP},
		}
		active := localProxy.snapshotActiveProviders()
		assert.True(t, active["scaleway"].configured)
		assert.False(t, active["scaleway"].zdr, "mixed ZDR and non-ZDR regions must fail closed to zdr=false")
	})
}
