package cost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/openai"
)

func staticGCPTokenSource(token string) oauth2.TokenSource {
	return oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: token,
		TokenType:   "Bearer",
		Expiry:      time.Now().Add(time.Hour),
	})
}

func makeCatalogSKU(id, desc string, units string, nanos int64, convFactor float64) map[string]any {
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

func TestParseGCPVertexSKUDescription(t *testing.T) {
	cases := []struct {
		name      string
		desc      string
		wantOK    bool
		wantModel string
		wantScope string
		wantKind  string
	}{
		{
			name:      "gemini 3.8 flash global text input",
			desc:      "Gemini 3.8 Flash Global Text Input - Predictions",
			wantOK:    true,
			wantModel: "gemini-3.8-flash",
			wantScope: "global",
			wantKind:  "input",
		},
		{
			name:      "gemini 3.8 flash regional text output",
			desc:      "Gemini 3.8 Flash Regional Text Output - Predictions",
			wantOK:    true,
			wantModel: "gemini-3.8-flash",
			wantScope: "regional",
			wantKind:  "output",
		},
		{
			name:      "gemini 3.8 flash global text input caching",
			desc:      "Gemini 3.8 Flash Global Text Input Caching",
			wantOK:    true,
			wantModel: "gemini-3.8-flash",
			wantScope: "global",
			wantKind:  "cached_input",
		},
		{
			name:      "gemini 3.5 flash lite regional input",
			desc:      "Gemini 3.5 Flash Lite Regional Text Input - Predictions",
			wantOK:    true,
			wantModel: "gemini-3.5-flash-lite",
			wantScope: "regional",
			wantKind:  "input",
		},
		{
			name:      "gemini 4 carbon online predictions",
			desc:      "Gemini 4 Carbon Regional Text Input - Online Predictions",
			wantOK:    true,
			wantModel: "gemini-4-carbon",
			wantScope: "regional",
			wantKind:  "input",
		},
		{
			name:      "gemini 4 neon caching read online predictions",
			desc:      "Gemini 4 Neon Global Text Input Caching Read Online Predictions",
			wantOK:    true,
			wantModel: "gemini-4-neon",
			wantScope: "global",
			wantKind:  "cached_input",
		},
		{
			name:      "claude sonnet 5 5 global input",
			desc:      "Claude Sonnet 5 5 \u2014 Input Tokens \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK:    true,
			wantModel: "claude-sonnet-5-5",
			wantScope: "global",
			wantKind:  "input",
		},
		{
			name:      "claude sonnet 5 5 us regional input",
			desc:      "Claude Sonnet 5 5 \u2014 Input Tokens \u2014 us \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK:    true,
			wantModel: "claude-sonnet-5-5",
			wantScope: "regional",
			wantKind:  "input",
		},
		{
			name:      "claude opus 5 5 eu regional output",
			desc:      "Claude Opus 5 5 \u2014 Output Tokens \u2014 eu \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK:    true,
			wantModel: "claude-opus-5-5",
			wantScope: "regional",
			wantKind:  "output",
		},
		{
			name:      "claude fable 5 2 global cache read",
			desc:      "Claude Fable 5 2 \u2014 Input Cache Read Tokens \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK:    true,
			wantModel: "claude-fable-5-2",
			wantScope: "global",
			wantKind:  "cached_input",
		},
		{
			name:      "claude haiku 5 5 global cache write 300s",
			desc:      "Claude Haiku 5 5 \u2014 Input Cache Write Tokens (TTL 300 seconds) \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK:    true,
			wantModel: "claude-haiku-5-5",
			wantScope: "global",
			wantKind:  "cache_creation",
		},
		{
			name:   "exclude gemini batch",
			desc:   "Gemini 3.8 Flash Global Text Input - Batch Predictions",
			wantOK: false,
		},
		{
			name:   "exclude gemini long context",
			desc:   "Gemini 4 Carbon Regional Text Input - Long Context Predictions",
			wantOK: false,
		},
		{
			name:   "exclude gemini cache storage",
			desc:   "Gemini 3.8 Flash Global Context Caching Storage",
			wantOK: false,
		},
		{
			name:   "exclude gemini audio",
			desc:   "Gemini 3.8 Flash Global Audio Input - Predictions",
			wantOK: false,
		},
		{
			name:   "exclude gemini grounding web search",
			desc:   "Gemini 3.8 Flash Global Text Grounding Web Search",
			wantOK: false,
		},
		{
			name:   "exclude gemini tts",
			desc:   "Gemini 3.8 Flash TTS Regional Text Input",
			wantOK: false,
		},
		{
			name:   "exclude claude fast tier",
			desc:   "Claude Sonnet 5 5 (Fast) \u2014 Input Tokens \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK: false,
		},
		{
			name:   "exclude claude >200k long context",
			desc:   "Claude Sonnet 5 5 \u2014 Input Tokens \u2014 global \u2014 Context Window Size from 200001 to 1000000 Tokens",
			wantOK: false,
		},
		{
			name:   "exclude claude 3600s cache write",
			desc:   "Claude Sonnet 5 5 \u2014 Input Cache Write Tokens (TTL 3600 seconds) \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens",
			wantOK: false,
		},
		{
			name:   "exclude claude web search",
			desc:   "Claude Sonnet 5 5 \u2014 Web Search \u2014 global",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseGCPVertexSKUDescription(tc.desc)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantModel, got.model)
				assert.Equal(t, tc.wantScope, got.scope)
				assert.Equal(t, tc.wantKind, got.tokenKind)
			}
		})
	}
}

func TestGCPBillingSyncer_RatioModeDynamic20PercentChange(t *testing.T) {
	t.Cleanup(func() {
		ResetVertexRegionalPricing()
		resetDefaultPricing()
	})
	ResetVertexRegionalPricing()
	resetDefaultPricing()

	var (
		gotAPIKey string
		pageHits  atomic.Int32
	)

	// Simulate GCP raising regional surcharge from +10% to +20% across 2 paginated catalog pages.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Goog-Api-Key")
		assert.Equal(t, "/v1/services/C7E2-9256-1C43/skus", r.URL.Path)
		pageHits.Add(1)

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					// Public list prices: $1.50 Global vs $1.80 Regional => 1.20x ratio
					makeCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 500_000_000, 1_000_000),
					makeCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 800_000_000, 1_000_000),
					makeCatalogSKU("G38-OUT-G", "Gemini 3.8 Flash Global Text Output - Predictions", "7", 500_000_000, 1_000_000),
					makeCatalogSKU("G38-OUT-R", "Gemini 3.8 Flash Regional Text Output - Predictions", "9", 0, 1_000_000),
					// Batch SKU should be ignored.
					makeCatalogSKU("G38-BATCH", "Gemini 3.8 Flash Regional Text Input - Batch Predictions", "0", 500_000_000, 1_000_000),
				},
				"nextPageToken": "page-2",
			})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"skus": []map[string]any{
				// Gemini 3.5 Flash Lite: $0.30 Global vs $0.36 Regional => 1.20x ratio
				makeCatalogSKU("G35L-IN-G", "Gemini 3.5 Flash Lite Global Text Input - Predictions", "0", 300_000_000, 1_000_000),
				makeCatalogSKU("G35L-IN-R", "Gemini 3.5 Flash Lite Regional Text Input - Predictions", "0", 360_000_000, 1_000_000),
				// Claude Sonnet 5 5: $2.00 Global vs $2.40 us Regional => 1.20x ratio
				makeCatalogSKU("CS55-IN-G", "Claude Sonnet 5 5 \u2014 Input Tokens \u2014 global \u2014 Context Window Size from 0 to 200000 Tokens", "2", 0, 1_000_000),
				makeCatalogSKU("CS55-IN-R", "Claude Sonnet 5 5 \u2014 Input Tokens \u2014 us \u2014 Context Window Size from 0 to 200000 Tokens", "2", 400_000_000, 1_000_000),
			},
		})
	}))
	defer srv.Close()

	syncer, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		Enabled:              true,
		Mode:                 GCPBillingModeRatio,
		APIKey:               "test-billing-api-key",
		BaseURL:              srv.URL,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	require.NoError(t, syncer.SyncNow(context.Background()))

	assert.Equal(t, "test-billing-api-key", gotAPIKey)
	assert.Equal(t, int32(2), pageHits.Load())

	st := syncer.Status()
	assert.Equal(t, GCPBillingModeRatio, st.Mode)
	assert.Equal(t, 3, st.PairedModels)
	assert.InDelta(t, 1.20, st.DerivedRegionalMultiplier, 1e-9)
	assert.Equal(t, 0, st.RegionalPricingOverrides, "ratio mode must not publish list-price overrides")
	assert.Equal(t, int64(1), st.SyncCount)
	assert.Empty(t, st.LastError)

	// Per-model and median multipliers now reflect +20% (1.20x)!
	assert.InDelta(t, 1.20, VertexRegionalMultiplier("vertex", "us-central1", "gemini-3.8-flash"), 1e-9)
	assert.InDelta(t, 1.20, VertexRegionalMultiplier("vertex", "asia-northeast3#acct-1", "gemini-3.5-flash-lite"), 1e-9)
	assert.InDelta(t, 1.20, VertexRegionalMultiplier("vclaude", "us-east5", "claude-sonnet-5-5"), 1e-9)
	// Unpaired newer Gemini/Claude model inherits synced median (1.20x)!
	assert.InDelta(t, 1.20, VertexRegionalMultiplier("vertex", "europe-west4", "gemini-4-carbon"), 1e-9)
	// Global remains 1.0x!
	assert.InDelta(t, 1.0, VertexRegionalMultiplier("vertex", "global", "gemini-3.8-flash"), 1e-9)
	// Non-Vertex provider remains 1.0x!
	assert.InDelta(t, 1.0, VertexRegionalMultiplier("studio", "us-central1", "gemini-3.8-flash"), 1e-9)

	// CRITICAL: Ratio mode preserves Ogem's promotional base Global price ($0.75/1M input)
	// instead of overwriting with $1.50 public list price, while scaling regional by live 1.20x ($0.90/1M)!
	globalCost := CalculateDetailedCostForRegion("vertex", "global", "gemini-3.8-flash", 1_000_000, 0, 0, 0)
	regionalCost := CalculateDetailedCostForRegion("vertex", "us-central1", "gemini-3.8-flash", 1_000_000, 0, 0, 0)
	assert.InDelta(t, 0.75, globalCost, 1e-9)
	assert.InDelta(t, 0.90, regionalCost, 1e-9)

	// SwapDefaultCatalog (e.g. from RemotePricingSyncer) must NOT wipe synced GCP billing data!
	SwapDefaultCatalog(newDefaultCatalog())
	assert.InDelta(t, 1.20, VertexRegionalMultiplier("vertex", "us-central1", "gemini-3.8-flash"), 1e-9)
}

func TestGCPBillingSyncer_CatalogModeOverridesGlobalAndRegional(t *testing.T) {
	t.Cleanup(func() {
		ResetVertexRegionalPricing()
		resetDefaultPricing()
	})
	ResetVertexRegionalPricing()
	resetDefaultPricing()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"skus": []map[string]any{
				makeCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 500_000_000, 1_000_000),
				makeCatalogSKU("G38-OUT-G", "Gemini 3.8 Flash Global Text Output - Predictions", "7", 500_000_000, 1_000_000),
				makeCatalogSKU("G38-CACHE-G", "Gemini 3.8 Flash Global Text Input Caching", "0", 150_000_000, 1_000_000),
				makeCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 650_000_000, 1_000_000),
				makeCatalogSKU("G38-OUT-R", "Gemini 3.8 Flash Regional Text Output - Predictions", "8", 250_000_000, 1_000_000),
				makeCatalogSKU("G38-CACHE-R", "Gemini 3.8 Flash Regional Text Input Caching", "0", 165_000_000, 1_000_000),
			},
		})
	}))
	defer srv.Close()

	syncer, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		Enabled:              true,
		Mode:                 GCPBillingModeCatalog,
		BaseURL:              srv.URL,
		AllowPrivateNetworks: true,
	}, WithGCPTokenSource(staticGCPTokenSource("tok-catalog")))
	require.NoError(t, err)
	require.NoError(t, syncer.SyncNow(context.Background()))

	st := syncer.Status()
	assert.Equal(t, GCPBillingModeCatalog, st.Mode)
	assert.Equal(t, 1, st.RegionalPricingOverrides)
	assert.InDelta(t, 1.10, st.DerivedRegionalMultiplier, 1e-9)

	// Catalog mode uses exact synced Global ($1.50/$7.50/$0.15) and Regional ($1.65/$8.25/$0.165) prices
	// without double-applying the multiplier on regional overrides!
	usage := openai.Usage{
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens: 500_000,
		},
	}
	globalCost := CalculateChatCostForProviderRegion("vertex", "global", "gemini-3.8-flash", usage)
	regionalCost := CalculateChatCostForProviderRegion("vertex", "us-central1", "gemini-3.8-flash", usage)
	// Global: 0.5M*1.50 + 0.5M*0.15 + 1M*7.50 = 0.75 + 0.075 + 7.50 = 8.325
	assert.InDelta(t, 8.325, globalCost, 1e-9)
	// Regional: 0.5M*1.65 + 0.5M*0.165 + 1M*8.25 = 0.825 + 0.0825 + 8.25 = 9.1575 (exact, NOT 9.1575*1.10!)
	assert.InDelta(t, 9.1575, regionalCost, 1e-9)

	// Non-Vertex provider ("studio") is completely unaffected by Vertex catalog overrides.
	studioCost := CalculateDetailedCostForRegion("studio", "us-central1", "gemini-3.8-flash", 1_000_000, 0, 0, 0)
	assert.InDelta(t, 0.75, studioCost, 1e-9)
}

func TestGCPBillingSyncer_AccountModeEffectivePricesAndQuotaProject(t *testing.T) {
	t.Cleanup(func() {
		ResetVertexRegionalPricing()
		resetDefaultPricing()
	})
	ResetVertexRegionalPricing()
	resetDefaultPricing()

	var (
		gotAuthHeader    atomic.Value
		gotQuotaProject  atomic.Value
		hitV1Catalog     atomic.Int32
		hitV1BetaPerSKU  atomic.Int32
		hitUnmatchedSKU  atomic.Int32
		currencyMismatch atomic.Int32
	)

	perSKUResponses := map[string]map[string]any{
		"SKU-IN-G": {
			"name":         "billingAccounts/012345-6789AB-CDEF01/skus/SKU-IN-G/price",
			"currencyCode": "USD",
			"valueType":    "rate",
			"rate": map[string]any{
				"unitInfo": map[string]any{"unit": "count", "unitDescription": "count", "unitQuantity": map[string]any{"value": "1000000"}},
				"tiers": []map[string]any{
					{
						"startAmount":              map[string]any{"value": "0"},
						"listPrice":                map[string]any{"currencyCode": "USD", "units": "1", "nanos": 500_000_000},
						"contractPrice":            map[string]any{"currencyCode": "USD", "units": "0", "nanos": 750_000_000},
						"effectiveDiscountPercent": map[string]any{"value": "50"},
					},
				},
			},
		},
		"SKU-OUT-G": {
			"name":         "billingAccounts/012345-6789AB-CDEF01/skus/SKU-OUT-G/price",
			"currencyCode": "USD",
			"valueType":    "rate",
			"rate": map[string]any{
				"unitInfo": map[string]any{"unit": "count", "unitDescription": "count", "unitQuantity": map[string]any{"value": "1000000"}},
				"tiers": []map[string]any{
					{
						"startAmount":   map[string]any{"value": "0"},
						"listPrice":     map[string]any{"currencyCode": "USD", "units": "7", "nanos": 500_000_000},
						"contractPrice": map[string]any{"currencyCode": "USD", "units": "3", "nanos": 750_000_000},
					},
				},
			},
		},
		"SKU-IN-R": {
			"name":         "billingAccounts/012345-6789AB-CDEF01/skus/SKU-IN-R/price",
			"currencyCode": "USD",
			"valueType":    "rate",
			"rate": map[string]any{
				"unitInfo": map[string]any{"unit": "count", "unitDescription": "count", "unitQuantity": map[string]any{"value": "1000000"}},
				"tiers": []map[string]any{
					{
						"startAmount":    map[string]any{"value": "0"},
						"effectivePrice": map[string]any{"currencyCode": "USD", "units": "0", "nanos": 862_500_000}, // +15% custom regional fallback
					},
				},
			},
		},
		"SKU-OUT-R": {
			"name":         "billingAccounts/012345-6789AB-CDEF01/skus/SKU-OUT-R/price",
			"currencyCode": "USD",
			"valueType":    "rate",
			"rate": map[string]any{
				"unitInfo": map[string]any{"unit": "count", "unitDescription": "count", "unitQuantity": map[string]any{"value": "1000000"}},
				"tiers": []map[string]any{
					{
						"startAmount":              map[string]any{"value": "0"},
						"listPrice":                map[string]any{"currencyCode": "USD", "units": "8", "nanos": 625_000_000},
						"effectiveDiscountPercent": map[string]any{"value": "50"},
					},
				},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader.Store(r.Header.Get("Authorization"))
		gotQuotaProject.Store(r.Header.Get("X-Goog-User-Project"))
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/services/C7E2-9256-1C43/skus" {
			hitV1Catalog.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					makeCatalogSKU("SKU-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 500_000_000, 1_000_000),
					makeCatalogSKU("SKU-OUT-G", "Gemini 3.8 Flash Global Text Output - Predictions", "7", 500_000_000, 1_000_000),
					makeCatalogSKU("SKU-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 650_000_000, 1_000_000),
					makeCatalogSKU("SKU-OUT-R", "Gemini 3.8 Flash Regional Text Output - Predictions", "8", 250_000_000, 1_000_000),
					// Batch SKU must be filtered out and never queried via v1beta.
					makeCatalogSKU("SKU-BATCH-SKIP", "Gemini 3.8 Flash Regional Text Input - Batch Predictions", "0", 500_000_000, 1_000_000),
				},
			})
			return
		}

		const prefix = "/v1beta/billingAccounts/012345-6789AB-CDEF01/skus/"
		const suffix = "/price"
		if len(r.URL.Path) > len(prefix)+len(suffix) &&
			r.URL.Path[:len(prefix)] == prefix &&
			r.URL.Path[len(r.URL.Path)-len(suffix):] == suffix {
			if r.URL.Query().Get("currencyCode") != "USD" {
				currencyMismatch.Add(1)
			}
			skuID := r.URL.Path[len(prefix) : len(r.URL.Path)-len(suffix)]
			if skuID == "SKU-BATCH-SKIP" {
				hitUnmatchedSKU.Add(1)
			}
			if payload, ok := perSKUResponses[skuID]; ok {
				hitV1BetaPerSKU.Add(1)
				_ = json.NewEncoder(w).Encode(payload)
				return
			}
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Mode defaults to "account" when BillingAccount is set.
	syncer, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		Enabled:              true,
		BillingAccount:       "billingAccounts/012345-6789AB-CDEF01",
		QuotaProject:         "my-quota-proj",
		BaseURL:              srv.URL,
		AllowPrivateNetworks: true,
	}, WithGCPTokenSource(staticGCPTokenSource("adc-token-123")))
	require.NoError(t, err)
	require.NoError(t, syncer.SyncNow(context.Background()))

	assert.Equal(t, "Bearer adc-token-123", gotAuthHeader.Load())
	assert.Equal(t, "my-quota-proj", gotQuotaProject.Load())
	assert.Equal(t, int32(1), hitV1Catalog.Load())
	assert.Equal(t, int32(4), hitV1BetaPerSKU.Load(), "must query per-SKU v1beta endpoint only for the 4 matched SKUs")
	assert.Equal(t, int32(0), hitUnmatchedSKU.Load(), "must not query filtered-out batch SKU")
	assert.Equal(t, int32(0), currencyMismatch.Load(), "must pass currencyCode=USD on every v1beta request")

	st := syncer.Status()
	assert.Equal(t, GCPBillingModeAccount, st.Mode)
	assert.True(t, st.BillingAccountConfigured)
	assert.Equal(t, 1, st.RegionalPricingOverrides)
	assert.InDelta(t, 1.15, st.DerivedRegionalMultiplier, 1e-6)

	// Global uses customer contract rate ($0.75 input, $3.75 output).
	assert.InDelta(t, 4.50, CalculateDetailedCostForRegion("vertex", "global", "gemini-3.8-flash", 1_000_000, 0, 1_000_000, 0), 1e-9)
	// Regional uses customer contract/effective rate ($0.8625 input, $4.3125 output).
	assert.InDelta(t, 5.175, CalculateDetailedCostForRegion("vertex", "asia-northeast3", "gemini-3.8-flash", 1_000_000, 0, 1_000_000, 0), 1e-9)

	// Verify non-USD v1beta price responses (e.g. KRW) are safely rejected.
	_, okKRW := parseV1BetaSKUPrice(gcpV1BetaPrice{
		Name:         "billingAccounts/x/skus/y/price",
		CurrencyCode: "KRW",
		ValueType:    "rate",
		Rate: &gcpV1BetaRate{
			Tiers: []gcpV1BetaRateTier{
				{ContractPrice: &gcpMoney{CurrencyCode: "KRW", Units: json.RawMessage(`"2000"`)}},
			},
		},
	})
	assert.False(t, okKRW, "non-USD billing prices must be rejected")
}

func TestGCPBillingSyncer_FailurePreservesPreviousStateAndSanityGuards(t *testing.T) {
	t.Cleanup(ResetVertexRegionalPricing)
	ResetVertexRegionalPricing()

	var failMode atomic.Int32 // 0=valid 1.25x, 1=HTTP 500, 2=insane multiplier 99x

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch failMode.Load() {
		case 1:
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					makeCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 0, 1_000_000),
					makeCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "99", 0, 1_000_000),
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					makeCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 0, 1_000_000),
					makeCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 250_000_000, 1_000_000),
				},
			})
		}
	}))
	defer srv.Close()

	syncer, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		Enabled:              true,
		Mode:                 GCPBillingModeRatio,
		APIKey:               "k",
		BaseURL:              srv.URL,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	// 1. Valid initial sync publishes 1.25x.
	require.NoError(t, syncer.SyncNow(context.Background()))
	assert.InDelta(t, 1.25, VertexRegionalMultiplier("vertex", "us-central1", "gemini-3.8-flash"), 1e-9)

	// 2. Subsequent HTTP 500 preserves previously synced 1.25x.
	failMode.Store(1)
	err = syncer.SyncNow(context.Background())
	require.Error(t, err)
	assert.InDelta(t, 1.25, VertexRegionalMultiplier("vertex", "us-central1", "gemini-3.8-flash"), 1e-9)
	assert.NotEmpty(t, syncer.Status().LastError)

	// 3. Out-of-bounds ratio (99.0x > 5.0x max) is rejected and preserves 1.25x.
	failMode.Store(2)
	err = syncer.SyncNow(context.Background())
	require.ErrorIs(t, err, ErrGCPBillingNoPairedSKUs)
	assert.InDelta(t, 1.25, VertexRegionalMultiplier("vertex", "us-central1", "gemini-3.8-flash"), 1e-9)
}

func TestGCPBillingSyncer_ConfigValidationAndLifecycle(t *testing.T) {
	t.Cleanup(ResetVertexRegionalPricing)
	ResetVertexRegionalPricing()

	// SSRF guard rejects private networks when AllowPrivateNetworks is false.
	_, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		BaseURL: "http://127.0.0.1:8080",
	})
	require.ErrorIs(t, err, ErrBlockedRemoteURL)

	// Account mode requires BillingAccount.
	_, err = NewGCPBillingSyncer(GCPBillingSyncConfig{
		Mode: GCPBillingModeAccount,
	})
	require.ErrorIs(t, err, ErrInvalidGCPBillingConfig)

	// Invalid mode rejected.
	_, err = NewGCPBillingSyncer(GCPBillingSyncConfig{
		Mode: "bogus",
	})
	require.ErrorIs(t, err, ErrInvalidGCPBillingConfig)

	// Invalid fallback multiplier rejected.
	_, err = NewGCPBillingSyncer(GCPBillingSyncConfig{
		FallbackRegionalMultiplier: 9.0,
	})
	require.ErrorIs(t, err, ErrInvalidGCPBillingConfig)

	// Background loop starts and stops idempotently.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"skus": []map[string]any{
				makeCatalogSKU("G38-IN-G", "Gemini 3.8 Flash Global Text Input - Predictions", "1", 0, 1_000_000),
				makeCatalogSKU("G38-IN-R", "Gemini 3.8 Flash Regional Text Input - Predictions", "1", 100_000_000, 1_000_000),
			},
		})
	}))
	defer srv.Close()

	syncer, err := NewGCPBillingSyncer(GCPBillingSyncConfig{
		Enabled:              true,
		APIKey:               "k",
		BaseURL:              srv.URL,
		Interval:             50 * time.Millisecond,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	syncer.Start(context.Background())
	syncer.Start(context.Background()) // idempotent
	require.Eventually(t, func() bool {
		return syncer.Status().SyncCount >= 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.True(t, syncer.Status().Running)

	syncer.Stop()
	syncer.Stop() // idempotent
	assert.False(t, syncer.Status().Running)
}
