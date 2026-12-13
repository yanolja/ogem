package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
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
			} else if p.Name == "ollama" {
				cfg.ProviderBaseURLs = map[string]string{
					"ollama": "http://127.0.0.1:11434/v1",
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
	assert.Len(t, nativeProviderCatalog, 17)
	assert.Equal(t, 120, compat.PresetCount())

	seen := make(map[string]struct{}, 137)
	for _, def := range nativeProviderCatalog {
		assert.NotEmpty(t, def.name)
		assert.NotEqual(t, "vclaude", def.name, "vclaude is merged into vertex and must not appear as a separate native provider")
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
	assert.Len(t, seen, 137)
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

	t.Run("unfiltered returns all 137 sorted providers with zero secret or internal URL leakage", func(t *testing.T) {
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
		assert.Equal(t, 137, resp.Total)
		assert.Equal(t, 17, resp.NativeCount)
		assert.Equal(t, 120, resp.PresetCount)
		require.Len(t, resp.Data, 137)

		byName := make(map[string]ProviderCatalogEntry, len(resp.Data))
		for i, item := range resp.Data {
			if i > 0 {
				assert.Less(t, resp.Data[i-1].Name, item.Name, "entries must be strictly sorted by name")
			}
			byName[item.Name] = item
		}

		_, hasSeparateVClaude := byName["vclaude"]
		assert.False(t, hasSeparateVClaude, "vclaude must not appear as a separate built-in provider")
		assert.Equal(t, "Google Vertex AI (Gemini & Claude)", byName["vertex"].Description)
		assert.True(t, byName["vertex"].Capabilities.Chat)
		assert.True(t, byName["vertex"].Capabilities.Stream)
		assert.True(t, byName["vertex"].Capabilities.Embeddings)
		assert.True(t, byName["vertex"].Capabilities.Images)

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
		assert.Equal(t, 137, sum)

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
		assert.Equal(t, 127, respFalse.Total)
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

func TestVertexVClaudeLegacyAliasingAndBackwardsCompatibility(t *testing.T) {
	t.Run("vclaude/<model> and provider preferences transparently alias to unified vertex when only vertex is configured", func(t *testing.T) {
		vertexEP := &oneClickMockEndpoint{
			providerName: "vertex",
			regionName:   "us-east5",
			chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				msg := "from-unified-vertex:" + req.Model
				return &openai.ChatCompletionResponse{
					Id:    "chatcmpl-vertex-1",
					Model: req.Model,
					Choices: []openai.Choice{{
						Index:        0,
						Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}},
						FinishReason: "stop",
					}},
				}, nil
			},
		}
		claudeEP := &oneClickMockEndpoint{
			providerName: "claude",
			regionName:   "claude",
			chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				msg := "from-direct-claude:" + req.Model
				return &openai.ChatCompletionResponse{
					Id:    "chatcmpl-claude-1",
					Model: req.Model,
					Choices: []openai.Choice{{
						Index:        0,
						Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}},
						FinishReason: "stop",
					}},
				}, nil
			},
		}

		cfg := &config.Config{
			AllowUnauthenticated: true,
			Providers: ogem.ProvidersStatus{
				"vertex": {
					Regions: map[string]*ogem.RegionStatus{
						"us-east5": {
							Models: []*ogem.SupportedModel{
								{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 60000000},
								{Name: "gemini-3.8-flash", MaxRequestsPerMinute: 60000000},
							},
						},
					},
				},
				"claude": {
					Regions: map[string]*ogem.RegionStatus{
						"claude": {
							Models: []*ogem.SupportedModel{
								{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 60000000},
							},
						},
					},
				},
			},
		}
		proxy := newOneClickTestProxy(t, cfg, []provider.AiEndpoint{vertexEP, claudeEP})

		// 1. Explicit legacy prefix vclaude/claude-sonnet-5-5 routes cleanly to unified vertex.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"vclaude/claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "from-unified-vertex:claude-sonnet-5-5")
		assert.Equal(t, 1, vertexEP.reqCount())
		assert.Equal(t, 0, claudeEP.reqCount())

		// 2. Explicit legacy region-qualified prefix vclaude/us-east5/claude-sonnet-5-5 routes to unified vertex.
		recReg := httptest.NewRecorder()
		reqReg := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"vclaude/us-east5/claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(recReg, reqReg)
		require.Equal(t, http.StatusOK, recReg.Code, recReg.Body.String())
		assert.Contains(t, recReg.Body.String(), "from-unified-vertex:claude-sonnet-5-5")
		assert.Equal(t, 2, vertexEP.reqCount())

		// 3. provider.only: ["vclaude"] aliases to vertex and excludes direct claude.
		recOnly := httptest.NewRecorder()
		reqOnly := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"claude-sonnet-5-5","provider":{"only":["vclaude"]},"messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(recOnly, reqOnly)
		require.Equal(t, http.StatusOK, recOnly.Code, recOnly.Body.String())
		assert.Contains(t, recOnly.Body.String(), "from-unified-vertex:claude-sonnet-5-5")
		assert.Equal(t, 3, vertexEP.reqCount())
		assert.Equal(t, 0, claudeEP.reqCount())

		// 4. provider.only: ["vclaude/us-east5"] aliases to vertex/us-east5.
		recOnlyReg := httptest.NewRecorder()
		reqOnlyReg := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"claude-sonnet-5-5","provider":{"only":["vclaude/us-east5"]},"messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(recOnlyReg, reqOnlyReg)
		require.Equal(t, http.StatusOK, recOnlyReg.Code, recOnlyReg.Body.String())
		assert.Contains(t, recOnlyReg.Body.String(), "from-unified-vertex:claude-sonnet-5-5")
		assert.Equal(t, 4, vertexEP.reqCount())

		// 5. provider.order: ["vclaude", "claude"] prefers unified vertex over direct claude.
		recOrder := httptest.NewRecorder()
		reqOrder := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"claude-sonnet-5-5","provider":{"order":["vclaude","claude"]},"messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(recOrder, reqOrder)
		require.Equal(t, http.StatusOK, recOrder.Code, recOrder.Body.String())
		assert.Contains(t, recOrder.Body.String(), "from-unified-vertex:claude-sonnet-5-5")
		assert.Equal(t, 5, vertexEP.reqCount())

		// 6. provider.ignore: ["vclaude"] ignores unified vertex and routes to direct claude.
		recIgnore := httptest.NewRecorder()
		reqIgnore := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"claude-sonnet-5-5","provider":{"ignore":["vclaude"]},"messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(recIgnore, reqIgnore)
		require.Equal(t, http.StatusOK, recIgnore.Code, recIgnore.Body.String())
		assert.Contains(t, recIgnore.Body.String(), "from-direct-claude:claude-sonnet-5-5")
		assert.Equal(t, 1, claudeEP.reqCount())

		// 7. isNativeGeminiEndpoint rejects Vertex Claude models and accepts Vertex Gemini models.
		assert.False(t, isNativeGeminiEndpoint(&endpointStatus{
			endpoint:    vertexEP,
			modelStatus: &ogem.SupportedModel{Name: "claude-sonnet-5-5"},
		}))
		assert.True(t, isNativeGeminiEndpoint(&endpointStatus{
			endpoint:    vertexEP,
			modelStatus: &ogem.SupportedModel{Name: "gemini-3.8-flash"},
		}))
	})

	t.Run("legacy providers.vclaude config logs deprecation warning and continues routing cleanly", func(t *testing.T) {
		core, recorded := observer.New(zap.WarnLevel)
		logger := zap.New(core).Sugar()

		// buildEndpoints with legacy providers.vclaude logs deprecation warning (even without real GCP ADC).
		legacyCfg := &config.Config{
			GoogleCloudProject: "",
			Providers: ogem.ProvidersStatus{
				"vclaude": {
					Regions: map[string]*ogem.RegionStatus{
						"us-east5": {
							Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5"}},
						},
						"europe-west1": {
							Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5"}},
						},
					},
				},
			},
		}
		_ = buildEndpoints(legacyCfg.Providers, legacyCfg, nil, logger)
		deprecationWarnings := 0
		for _, entry := range recorded.All() {
			if strings.Contains(entry.Message, "Provider 'vclaude' is deprecated; configure claude-* models under 'vertex' instead") {
				deprecationWarnings++
			}
		}
		assert.Equal(t, 1, deprecationWarnings, "expected single deprecation warning for legacy providers.vclaude")

		// When a legacy vclaude endpoint is live alongside vertex, vclaude/<model> routes directly to vclaude.
		vclaudeEP := &oneClickMockEndpoint{
			providerName: "vclaude",
			regionName:   "us-east5",
			chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				msg := "from-legacy-vclaude:" + req.Model
				return &openai.ChatCompletionResponse{
					Id:    "chatcmpl-vclaude-legacy",
					Model: req.Model,
					Choices: []openai.Choice{{
						Index:        0,
						Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &msg}},
						FinishReason: "stop",
					}},
				}, nil
			},
		}
		vertexEP := &oneClickMockEndpoint{
			providerName: "vertex",
			regionName:   "us-east5",
		}
		bothCfg := &config.Config{
			AllowUnauthenticated: true,
			Providers: ogem.ProvidersStatus{
				"vclaude": {
					Regions: map[string]*ogem.RegionStatus{
						"us-east5": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5"}}},
					},
				},
				"vertex": {
					Regions: map[string]*ogem.RegionStatus{
						"us-east5": {Models: []*ogem.SupportedModel{{Name: "claude-sonnet-5-5"}}},
					},
				},
			},
		}
		proxy := newOneClickTestProxy(t, bothCfg, []provider.AiEndpoint{vclaudeEP, vertexEP})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"vclaude/claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`,
		))
		proxy.HandleChatCompletions(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "from-legacy-vclaude:claude-sonnet-5-5")
		assert.Equal(t, 1, vclaudeEP.reqCount())
		assert.Equal(t, 0, vertexEP.reqCount())
	})
}

func TestProviderCredentialHonesty_AndActiveEndpointModelFiltering(t *testing.T) {
	// Ensure ambient AWS/Ollama env vars do not pollute credential checks.
	for _, k := range []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_PROFILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"OLLAMA_BASE_URL",
		"OLLAMA_API_KEY",
	} {
		t.Setenv(k, "")
	}

	t.Run("newEndpoint fails closed when credentials are missing", func(t *testing.T) {
		emptyCfg := &config.Config{
			GoogleCloudProject: "gcp-only-project",
			AzureBaseUrl:       "https://example.openai.azure.com",
		}
		cases := []struct {
			provider string
			region   string
		}{
			{"claude", "claude"},
			{"mistral", "mistral"},
			{"xai", "xai"},
			{"groq", "groq"},
			{"cohere", "cohere"},
			{"openrouter", "openrouter"},
			{"openai", "openai"},
			{"studio", "studio"},
			{"azure", "eastus"},
			{"bedrock", "us-east-1"},
			{"huggingface", "huggingface"},
			{"modelgarden", "global"},
			{"elevenlabs", "elevenlabs"},
			{"deepgram", "deepgram"},
			{"bfl", "bfl"},
			{"watsonx", "us-south"},
			{"ollama", "ollama"},
		}
		for _, tc := range cases {
			ep, err := newEndpoint(tc.provider, tc.region, emptyCfg)
			assert.Error(t, err, "provider %q must fail closed without credentials", tc.provider)
			assert.Nil(t, ep)
		}
	})

	t.Run("only providers with real credentials show Live and contribute models", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(4 << 20)
		defer cleanup()

		cfg := &config.Config{
			AllowUnauthenticated: true,
			FileStorageDir:       t.TempDir(),
			OpenAiApiKey:         testDummyKey("openai-live"),
			OpenRouterApiKey:     testDummyKey("openrouter-live"),
			Providers: ogem.ProvidersStatus{
				"openai": {
					Regions: map[string]*ogem.RegionStatus{
						"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-6.2-sol"}}},
					},
				},
				"openrouter": {
					Regions: map[string]*ogem.RegionStatus{
						"openrouter": {Models: []*ogem.SupportedModel{{Name: "anthropic/claude-sonnet-5-5"}}},
					},
				},
				"claude": {
					Regions: map[string]*ogem.RegionStatus{
						"claude": {Models: []*ogem.SupportedModel{{Name: "claude-fable-5-2"}}},
					},
				},
				"mistral": {
					Regions: map[string]*ogem.RegionStatus{
						"mistral": {Models: []*ogem.SupportedModel{{Name: "mistral-large-4-0"}}},
					},
				},
				"xai": {
					Regions: map[string]*ogem.RegionStatus{
						"xai": {Models: []*ogem.SupportedModel{{Name: "grok-4.7"}}},
					},
				},
				"bedrock": {
					Regions: map[string]*ogem.RegionStatus{
						"us-east-1": {Models: []*ogem.SupportedModel{{Name: "us.anthropic.claude-opus-5-5-v1:0"}}},
					},
				},
				"ollama": {
					Regions: map[string]*ogem.RegionStatus{
						"ollama": {Models: []*ogem.SupportedModel{{Name: "qwen3.8:27b"}}},
					},
				},
			},
		}

		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		active := proxy.snapshotActiveProviders()
		assert.Len(t, active, 2)
		assert.True(t, active["openai"].configured)
		assert.True(t, active["openrouter"].configured)
		assert.False(t, active["claude"].configured)
		assert.False(t, active["mistral"].configured)
		assert.False(t, active["xai"].configured)
		assert.False(t, active["bedrock"].configured)
		assert.False(t, active["ollama"].configured)

		models := proxy.enumerateConfiguredModels()
		ids := make([]string, 0, len(models))
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		assert.Equal(t, []string{"anthropic/claude-sonnet-5-5", "gpt-6.2-sol"}, ids)

		_, foundLive := proxy.findConfiguredModel("gpt-6.2-sol")
		assert.True(t, foundLive)
		_, foundGhost := proxy.findConfiguredModel("grok-4.7")
		assert.False(t, foundGhost)
	})

	t.Run("metadata-only proxy with zero initialized endpoints preserves endpointStatus fallback", func(t *testing.T) {
		proxy := &ModelProxy{
			endpointStatus: ogem.ProvidersStatus{
				"openai": {
					Regions: map[string]*ogem.RegionStatus{
						"openai": {Models: []*ogem.SupportedModel{{Name: "gpt-5.4"}}},
					},
				},
			},
		}
		models := proxy.enumerateConfiguredModels()
		require.Len(t, models, 1)
		assert.Equal(t, "gpt-5.4", models[0].ID)
	})
}

func TestOpenRouterPricingHonesty_NoFakeFreeForUnknownModels(t *testing.T) {
	proxy := &ModelProxy{
		endpointStatus: ogem.ProvidersStatus{
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"us-east5": {
						Models: []*ogem.SupportedModel{
							{Name: "claude-opus-4-6"},
							{Name: "unknown-frontier-model-x"},
						},
					},
				},
			},
			"openrouter": {
				Regions: map[string]*ogem.RegionStatus{
					"openrouter": {
						Models: []*ogem.SupportedModel{
							{Name: "meta-llama/demo:free"},
						},
					},
				},
			},
			"ollama": {
				Regions: map[string]*ogem.RegionStatus{
					"ollama": {
						Models: []*ogem.SupportedModel{
							{Name: "qwen3.8:27b"},
						},
					},
				},
			},
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-image-1.5"},
						},
					},
				},
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req = req.WithContext(WithOpenRouterPrefix(req.Context()))
	rec := httptest.NewRecorder()
	proxy.HandleListModels(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID            string            `json:"id"`
			ContextLength int               `json:"context_length"`
			Pricing       map[string]string `json:"pricing"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	byID := make(map[string]struct {
		ctx     int
		pricing map[string]string
	}, len(resp.Data))
	for _, m := range resp.Data {
		byID[m.ID] = struct {
			ctx     int
			pricing map[string]string
		}{ctx: m.ContextLength, pricing: m.Pricing}
	}

	// Known claude-opus-4-6 has real pricing & 1M context window (NOT free!).
	opus := byID["claude-opus-4-6"]
	assert.Equal(t, 1000000, opus.ctx)
	assert.Equal(t, "0.000005", opus.pricing["prompt"])
	assert.Equal(t, "0.000025", opus.pricing["completion"])
	assert.Equal(t, "0.0000005", opus.pricing["input_cache_read"])

	// Unknown model omits prompt & completion rather than emitting fake "0"!
	unknown := byID["unknown-frontier-model-x"]
	_, hasPrompt := unknown.pricing["prompt"]
	_, hasCompletion := unknown.pricing["completion"]
	assert.False(t, hasPrompt, "unknown model must not emit fake prompt=0")
	assert.False(t, hasCompletion, "unknown model must not emit fake completion=0")

	// Explicitly :free and local ollama models emit "0" honestly.
	freeModel := byID["meta-llama/demo:free"]
	assert.Equal(t, "0", freeModel.pricing["prompt"])
	assert.Equal(t, "0", freeModel.pricing["completion"])

	localModel := byID["qwen3.8:27b"]
	assert.Equal(t, "0", localModel.pricing["prompt"])
	assert.Equal(t, "0", localModel.pricing["completion"])

	// Image model emits image price and does not emit fake prompt=0 / completion=0.
	imgModel := byID["gpt-image-1.5"]
	assert.Equal(t, "0.04", imgModel.pricing["image"])
	_, hasImgPrompt := imgModel.pricing["prompt"]
	assert.False(t, hasImgPrompt)

	// Endpoint descriptor also omits prompt/completion for unknown models.
	desc := proxy.buildEndpointDescriptor("vertex", "us-east5", "unknown-frontier-model-x", nil)
	assert.Empty(t, desc.Pricing.Prompt)
	assert.Empty(t, desc.Pricing.Completion)
}
