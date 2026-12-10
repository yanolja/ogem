package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

// =============================================================================
// 1. NEXT Hub API-KEY Auth + GET /nexthub/service.json
// =============================================================================

func TestSandboxE2E_PolyLLM_NextHubAuthAndServiceDefinition(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		dataKey   = "ogem-nexthub-data-key-e2e"
		openaiKey = "sk-openai-nexthub-e2e"
	)

	ptUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStubJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
	}))
	t.Cleanup(ptUpstream.Close)

	cfgYAML := fmt.Sprintf(`
allow_unauthenticated: false
ping_interval: "0"
nexthub:
  enabled: true
  display_name: "Ogem Sandbox AI Gateway"
  description: "Air-gapped NEXT Hub parity test gateway"
  documentation: "https://docs.sandbox.test/ogem"
passthrough_routes:
  - name: "systemone"
    description: "Typesafe SystemOne pass-through operation"
    path_prefix: "/typesafe/v1/systemone"
    target_url: %q
    allowed_methods: ["POST"]
    allow_private_networks: true
    public_in_nexthub: true
  - name: "private-internal"
    description: "Hidden internal pass-through"
    path_prefix: "/internal/v1/hidden"
    target_url: %q
    allowed_methods: ["POST"]
    allow_private_networks: true
    public_in_nexthub: false
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
`, ptUpstream.URL, ptUpstream.URL)

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + dataKey,
		"OPENAI_API_KEY=" + openaiKey,
	})

	// 1. Unauthenticated GET /nexthub/service.json returns 200 with dynamic baseUrl,
	//    displayName, canonical operations, and public_in_nexthub: true pass-through ops.
	status, _, raw := inst.doRequest(t, http.MethodGet, "/nexthub/service.json", nil, nil)
	require.Equal(t, http.StatusOK, status, string(raw))

	svcDef := decodeJSONMap(t, raw)
	assert.Equal(t, "Ogem Sandbox AI Gateway", svcDef["displayName"])
	assert.Equal(t, "Air-gapped NEXT Hub parity test gateway", svcDef["description"])
	assert.Equal(t, "https://docs.sandbox.test/ogem", svcDef["documentation"])
	assert.Equal(t, inst.baseURL, svcDef["baseUrl"], "baseUrl must be dynamically resolved from request Host")

	opsRaw, ok := svcDef["operations"].([]any)
	require.True(t, ok, "operations must be a JSON array")

	type opKey struct {
		method string
		path   string
	}
	opsByKey := make(map[opKey]map[string]any, len(opsRaw))
	for _, item := range opsRaw {
		m, ok := item.(map[string]any)
		require.True(t, ok)
		method, _ := m["method"].(string)
		path, _ := m["path"].(string)
		opsByKey[opKey{method: method, path: path}] = m
	}

	// Canonical operations
	assert.Contains(t, opsByKey, opKey{http.MethodGet, "/v1/models"})
	assert.Contains(t, opsByKey, opKey{http.MethodPost, "/v1/chat/completions"})
	assert.Contains(t, opsByKey, opKey{http.MethodPost, "/v1/responses"})
	assert.Contains(t, opsByKey, opKey{http.MethodPost, "/v1/messages"})
	assert.Contains(t, opsByKey, opKey{http.MethodPost, "/v1/messages/batches"})
	assert.Contains(t, opsByKey, opKey{http.MethodGet, "/v1/messages/batches"})
	assert.Contains(t, opsByKey, opKey{http.MethodGet, "/v1/messages/batches/:batch_id/results"})

	// Configured public_in_nexthub: true pass-through operation included; public_in_nexthub: false excluded
	sysOneOp, exists := opsByKey[opKey{http.MethodPost, "/typesafe/v1/systemone"}]
	require.True(t, exists, "public_in_nexthub pass-through op must appear in /nexthub/service.json")
	assert.Equal(t, "systemone", sysOneOp["name"])
	assert.Equal(t, "Typesafe SystemOne pass-through operation", sysOneOp["description"])
	assert.NotContains(t, opsByKey, opKey{http.MethodPost, "/internal/v1/hidden"})

	// Dynamic baseUrl respects X-Forwarded-Proto: https
	status, _, raw = inst.doRequest(t, http.MethodGet, "/nexthub/service.json", map[string]string{
		"X-Forwarded-Proto": "https",
	}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, fmt.Sprintf("https://127.0.0.1:%d", inst.port), decodeJSONMap(t, raw)["baseUrl"])

	// 2. Authenticated inference call using NEXT Hub API-KEY header succeeds
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
		"API-KEY": dataKey,
	}, map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "hello via API-KEY"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")

	// 3. Invalid or empty API-KEY returns 401 Unauthorized (with zero upstream hits)
	beforeOpenAI := len(sandbox.RequestsForHost("api.openai.com"))
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
		"API-KEY": "wrong-nexthub-key",
	}, map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "bad key"}},
	})
	assert.Equal(t, http.StatusUnauthorized, status, string(raw))

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
		"API-KEY": "   ",
	}, map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "blank key"}},
	})
	assert.Equal(t, http.StatusUnauthorized, status, string(raw))
	assert.Len(t, sandbox.RequestsForHost("api.openai.com"), beforeOpenAI, "rejected API-KEY calls must never hit upstream")

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 2. Session-Affinity Sticky Routing (metadata.session_id + X-Session-ID)
// =============================================================================

type parityVertexRegionStub struct {
	region  string
	host    string
	delay   time.Duration
	fail503 atomic.Bool
	hits    atomic.Int64
}

func (s *parityVertexRegionStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer sandbox-gcp-token" {
		writeStubJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": 401, "status": "UNAUTHENTICATED", "message": "expected sandbox-gcp-token"},
		})
		return
	}
	s.hits.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-r.Context().Done():
			return
		}
	}
	if s.fail503.Load() {
		writeStubJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": map[string]any{
				"code":    503,
				"status":  "UNAVAILABLE",
				"message": "simulated regional 503 outage on " + s.region,
			},
		})
		return
	}

	model := "gemini-3.7-flash"
	if idx := strings.Index(r.URL.Path, "/publishers/google/models/"); idx >= 0 {
		rest := r.URL.Path[idx+len("/publishers/google/models/"):]
		if m, _, ok := strings.Cut(rest, ":"); ok && m != "" {
			model = m
		}
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"candidates": []map[string]any{
			{
				"index": 0,
				"content": map[string]any{
					"role":  "model",
					"parts": []map[string]any{{"text": fmt.Sprintf("vertex-region-ok:%s:%s", s.region, model)}},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     14,
			"candidatesTokenCount": 8,
			"totalTokenCount":      22,
		},
	})
}

func TestSandboxE2E_PolyLLM_SessionAffinityStickyRouting(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)
	adcPath := writeSyntheticGCPADC(t)

	regions := map[string]*parityVertexRegionStub{
		"us-central1":  {region: "us-central1", host: "us-central1-aiplatform.googleapis.com"},
		"us-east5":     {region: "us-east5", host: "us-east5-aiplatform.googleapis.com"},
		"europe-west4": {region: "europe-west4", host: "europe-west4-aiplatform.googleapis.com"},
	}
	for _, stub := range regions {
		sandbox.RegisterHost(stub.host, stub)
	}

	const masterKey = "ogem-master-affinity-e2e"
	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
google_cloud_project: "sandbox-gcp-proj"
routing:
  strategy: "round_robin"
  session_affinity:
    enabled: true
    ttl: "10m"
providers:
  vertex:
    regions:
      us-central1:
        models:
          - name: "gemini-3.7-flash"
            rate_key: "aff-us-central1"
            rpm: 60000000
            tpm: 40000000
      us-east5:
        models:
          - name: "gemini-3.7-flash"
            rate_key: "aff-us-east5"
            rpm: 60000000
            tpm: 40000000
      europe-west4:
        models:
          - name: "gemini-3.7-flash"
            rate_key: "aff-eu-west4"
            rpm: 60000000
            tpm: 40000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"GOOGLE_APPLICATION_CREDENTIALS=" + adcPath,
	})

	// Sanity check: without a session ID, round_robin distributes across multiple regions.
	unpinnedRegions := make(map[string]int)
	for i := range 3 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "gemini-3.7-flash",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("unpinned turn %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		unpinnedRegions[hdrs.Get("X-Ogem-Region")]++
	}
	assert.GreaterOrEqual(t, len(unpinnedRegions), 2, "round_robin without session ID should spread across regions, saw %v", unpinnedRegions)

	// 1. 6 consecutive calls with the same metadata.session_id must ALL hit the exact same upstream region.
	beforeMeta := map[string]int64{}
	for name, stub := range regions {
		beforeMeta[name] = stub.hits.Load()
	}

	var metaPinnedRegion string
	for i := range 6 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "gemini-3.7-flash",
			"metadata": map[string]any{"session_id": "conv-metadata-sticky-42"},
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("metadata turn %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		gotRegion := hdrs.Get("X-Ogem-Region")
		require.NotEmpty(t, gotRegion)
		if i == 0 {
			metaPinnedRegion = gotRegion
		} else {
			assert.Equal(t, metaPinnedRegion, gotRegion, "call %d drifted from pinned metadata.session_id region", i)
		}
		assert.Contains(t, string(raw), "vertex-region-ok:"+metaPinnedRegion+":gemini-3.7-flash")
	}

	for name, stub := range regions {
		delta := stub.hits.Load() - beforeMeta[name]
		if name == metaPinnedRegion {
			assert.Equal(t, int64(6), delta, "pinned region %s must receive all 6 metadata.session_id upstream requests", name)
		} else {
			assert.Equal(t, int64(0), delta, "non-pinned region %s must receive 0 metadata.session_id upstream requests", name)
		}
	}

	// 2. 6 consecutive calls with X-Session-ID header must ALL hit the exact same upstream region.
	beforeHdr := map[string]int64{}
	for name, stub := range regions {
		beforeHdr[name] = stub.hits.Load()
	}

	var headerPinnedRegion string
	for i := range 6 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
			"Authorization": "Bearer " + masterKey,
			"X-Session-ID":  "conv-header-sticky-99",
		}, map[string]any{
			"model":    "gemini-3.7-flash",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("header turn %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		gotRegion := hdrs.Get("X-Ogem-Region")
		require.NotEmpty(t, gotRegion)
		if i == 0 {
			headerPinnedRegion = gotRegion
		} else {
			assert.Equal(t, headerPinnedRegion, gotRegion, "call %d drifted from pinned X-Session-ID region", i)
		}
		assert.Contains(t, string(raw), "vertex-region-ok:"+headerPinnedRegion+":gemini-3.7-flash")
	}

	for name, stub := range regions {
		delta := stub.hits.Load() - beforeHdr[name]
		if name == headerPinnedRegion {
			assert.Equal(t, int64(6), delta, "pinned region %s must receive all 6 X-Session-ID upstream requests", name)
		} else {
			assert.Equal(t, int64(0), delta, "non-pinned region %s must receive 0 X-Session-ID upstream requests", name)
		}
	}

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 3. Deployment Tags (x-litellm-tags), Exclusive Tag Isolation, :fast Variant,
//    and Zero-Fallback Residency Groups
// =============================================================================

func TestSandboxE2E_PolyLLM_TagsExclusiveFastVariantAndZeroFallbackResidency(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)
	adcPath := writeSyntheticGCPADC(t)

	sgStub := &parityVertexRegionStub{
		region: "asia-southeast1",
		host:   "asia-southeast1-aiplatform.googleapis.com",
		delay:  0,
	}
	tokyoStub := &parityVertexRegionStub{
		region: "asia-northeast1",
		host:   "asia-northeast1-aiplatform.googleapis.com",
		delay:  100 * time.Millisecond,
	}
	usStub := &parityVertexRegionStub{
		region: "us-central1",
		host:   "us-central1-aiplatform.googleapis.com",
		delay:  0,
	}

	sandbox.RegisterHost(sgStub.host, sgStub)
	sandbox.RegisterHost(tokyoStub.host, tokyoStub)
	sandbox.RegisterHost(usStub.host, usStub)

	const (
		masterKey     = "ogem-master-tags-residency-e2e"
		openRouterKey = "sk-or-sandbox-tags-e2e"
	)

	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
google_cloud_project: "sandbox-gcp-proj"
routing:
  strategy: "round_robin"
fallback_models:
  "gemini-3.7-flash":
    - "gpt-6.2-sol"
  "gemini-3.7-flash:us":
    - "gpt-6.2-sol"
residency_groups:
  "gemini-3.7-flash:us":
    model: "gemini-3.7-flash"
    providers: ["vertex"]
    regions: ["us-*"]
    tags: ["us-residency"]
    allow_fallbacks: false
providers:
  vertex:
    regions:
      asia-southeast1:
        tags: ["asia", "singapore"]
        models:
          - name: "gemini-3.7-flash"
            rate_key: "gem-sg"
            rpm: 60000000
            tpm: 40000000
      asia-northeast1:
        tags: ["asia", "tokyo"]
        models:
          - name: "gemini-3.7-flash"
            rate_key: "gem-tokyo"
            rpm: 60000000
            tpm: 40000000
      us-central1:
        tags: ["us-residency", "exclusive"]
        models:
          - name: "gemini-3.7-flash"
            rate_key: "gem-us"
            rpm: 60000000
            tpm: 40000000
  openrouter:
    regions:
      openrouter:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "or-gpt-fallback"
            rpm: 60000000
            tpm: 40000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"GOOGLE_APPLICATION_CREDENTIALS=" + adcPath,
		"OPENROUTER_API_KEY=" + openRouterKey,
	})

	// 1. Untagged requests must NEVER hit the "exclusive" us-central1 region.
	for i := range 6 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "gemini-3.7-flash",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("untagged %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		gotRegion := hdrs.Get("X-Ogem-Region")
		assert.Contains(t, []string{"asia-southeast1", "asia-northeast1"}, gotRegion)
		assert.NotEqual(t, "us-central1", gotRegion, "untagged request must never hit exclusive us-central1")
	}
	assert.Equal(t, int64(0), usStub.hits.Load(), "exclusive us-central1 must have 0 hits from untagged traffic")
	assert.GreaterOrEqual(t, sgStub.hits.Load(), int64(1), "singapore should have observed low latency")
	assert.GreaterOrEqual(t, tokyoStub.hits.Load(), int64(1), "tokyo should have observed higher latency")

	// 2. Request with x-litellm-tags: singapore strictly hits ONLY asia-southeast1.
	sgBefore := sgStub.hits.Load()
	tokyoBefore := tokyoStub.hits.Load()
	usBefore := usStub.hits.Load()
	for i := range 4 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
			"Authorization":  "Bearer " + masterKey,
			"x-litellm-tags": "singapore",
		}, map[string]any{
			"model":    "gemini-3.7-flash",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("sg-only %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Equal(t, "asia-southeast1", hdrs.Get("X-Ogem-Region"))
		assert.Contains(t, string(raw), "vertex-region-ok:asia-southeast1:gemini-3.7-flash")
	}
	assert.Equal(t, int64(4), sgStub.hits.Load()-sgBefore)
	assert.Equal(t, int64(0), tokyoStub.hits.Load()-tokyoBefore)
	assert.Equal(t, int64(0), usStub.hits.Load()-usBefore)

	// 3. Request with x-litellm-tags: unknown-region returns 503 and NEVER falls back to untagged regions.
	sgBefore = sgStub.hits.Load()
	tokyoBefore = tokyoStub.hits.Load()
	usBefore = usStub.hits.Load()
	orBefore := len(sandbox.RequestsForHost("openrouter.ai"))

	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
		"Authorization":  "Bearer " + masterKey,
		"x-litellm-tags": "unknown-region",
	}, map[string]any{
		"model":    "gemini-3.7-flash",
		"messages": []map[string]any{{"role": "user", "content": "unknown tag check"}},
	})
	assert.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	assert.Equal(t, int64(0), sgStub.hits.Load()-sgBefore)
	assert.Equal(t, int64(0), tokyoStub.hits.Load()-tokyoBefore)
	assert.Equal(t, int64(0), usStub.hits.Load()-usBefore)
	assert.Len(t, sandbox.RequestsForHost("openrouter.ai"), orBefore)

	// 4. Request for gemini-3.7-flash:fast succeeds via latency-sorted variant resolution
	//    (stripping :fast and consistently selecting low-latency asia-southeast1 over 100ms asia-northeast1).
	sgBefore = sgStub.hits.Load()
	tokyoBefore = tokyoStub.hits.Load()
	usBefore = usStub.hits.Load()
	for i := range 3 {
		status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "gemini-3.7-flash:fast",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("fast variant %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Equal(t, "gemini-3.7-flash", hdrs.Get("X-Ogem-Model"), ":fast suffix must be stripped on resolved model")
		assert.Equal(t, "asia-southeast1", hdrs.Get("X-Ogem-Region"), ":fast must prefer faster asia-southeast1 over 100ms asia-northeast1")
	}
	assert.Equal(t, int64(3), sgStub.hits.Load()-sgBefore)
	assert.Equal(t, int64(0), tokyoStub.hits.Load()-tokyoBefore)
	assert.Equal(t, int64(0), usStub.hits.Load()-usBefore, ":fast must still honor exclusive tag isolation")

	// 5a. Residency group gemini-3.7-flash:us hits ONLY the exclusive us-residency region when healthy.
	sgBefore = sgStub.hits.Load()
	tokyoBefore = tokyoStub.hits.Load()
	usBefore = usStub.hits.Load()
	orBefore = len(sandbox.RequestsForHost("openrouter.ai"))

	status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gemini-3.7-flash:us",
		"messages": []map[string]any{{"role": "user", "content": "us residency healthy"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "vertex", hdrs.Get("X-Ogem-Provider"))
	assert.Equal(t, "us-central1", hdrs.Get("X-Ogem-Region"))
	assert.Equal(t, "gemini-3.7-flash", hdrs.Get("X-Ogem-Model"))
	assert.Equal(t, int64(1), usStub.hits.Load()-usBefore)
	assert.Equal(t, int64(0), sgStub.hits.Load()-sgBefore)
	assert.Equal(t, int64(0), tokyoStub.hits.Load()-tokyoBefore)
	assert.Len(t, sandbox.RequestsForHost("openrouter.ai"), orBefore)

	// 5b. When US stub returns 503, gemini-3.7-flash:us (allow_fallbacks: false) MUST fail closed
	//     and NEVER fall back to Asia or OpenRouter despite global fallback_models & caller models[]!
	usStub.fail503.Store(true)
	sgBefore = sgStub.hits.Load()
	tokyoBefore = tokyoStub.hits.Load()
	usBefore = usStub.hits.Load()
	orBefore = len(sandbox.RequestsForHost("openrouter.ai"))

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gemini-3.7-flash:us",
		"models":   []string{"gpt-6.2-sol"},
		"messages": []map[string]any{{"role": "user", "content": "us residency outage zero fallback"}},
	})
	assert.GreaterOrEqual(t, status, http.StatusInternalServerError, "expected 5xx error on US residency outage, got %d: %s", status, string(raw))
	assert.GreaterOrEqual(t, usStub.hits.Load()-usBefore, int64(1), "US residency stub must have been attempted")
	assert.Equal(t, int64(0), sgStub.hits.Load()-sgBefore, "strict residency group must NEVER fall back to singapore")
	assert.Equal(t, int64(0), tokyoStub.hits.Load()-tokyoBefore, "strict residency group must NEVER fall back to tokyo")
	assert.Len(t, sandbox.RequestsForHost("openrouter.ai"), orBefore, "strict residency group must NEVER fall back to OpenRouter")

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 4. Async Post-Response NEXT Hub Billing Callback (with 503 -> 200 Retry)
// =============================================================================

func TestSandboxE2E_PolyLLM_AsyncBillingCallbackRetryAndSanitization(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		dataKey        = "ogem-data-billing-e2e"
		openaiKey      = "sk-openai-billing-e2e"
		callbackSecret = "nexthub-internal-billing-secret-42"
		promptSentinel = "TOP_SECRET_USER_PROMPT_PAYLOAD_NEVER_LEAK_TO_BILLING"
	)

	var (
		cbMu       sync.Mutex
		cbAttempts atomic.Int64
		cbHeaders  http.Header
		cbRawBody  []byte
		cbPayload  map[string]any
	)
	callbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		attempt := cbAttempts.Add(1)
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"transient 503 on first delivery attempt"}`))
			return
		}
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		cbMu.Lock()
		cbHeaders = r.Header.Clone()
		cbRawBody = append([]byte(nil), body...)
		cbPayload = decoded
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(callbackSrv.Close)

	cfgYAML := fmt.Sprintf(`
allow_unauthenticated: false
ping_interval: "0"
usage_callback:
  enabled: true
  url: %q
  margin_multiplier: 1.2
  allow_private_networks: true
  retry_delays: ["50ms", "100ms"]
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
`, callbackSrv.URL)

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + dataKey,
		"OPENAI_API_KEY=" + openaiKey,
		"OGEM_USAGE_CALLBACK_API_KEY=" + callbackSecret,
	})

	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", map[string]string{
		"API-KEY":                          dataKey,
		"x-ncp-upstream-callback-metadata": `{"transactionId":"tx-sandbox-1","serviceId":"ogem"}`,
	}, map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": promptSentinel}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")

	require.Eventually(t, func() bool {
		cbMu.Lock()
		defer cbMu.Unlock()
		return cbAttempts.Load() == 2 && cbPayload != nil
	}, 5*time.Second, 20*time.Millisecond, "callback dispatcher must retry after 503 and succeed on attempt 2")

	cbMu.Lock()
	defer cbMu.Unlock()

	assert.Equal(t, int64(2), cbAttempts.Load(), "expected exactly 2 callback delivery attempts (503 -> 200)")
	assert.Equal(t, callbackSecret, cbHeaders.Get("x-internal-api-key"))
	assert.Equal(t, "tx-sandbox-1", cbPayload["transactionId"])
	assert.Equal(t, "ogem", cbPayload["serviceId"])

	sellCost, ok := cbPayload["cost"].(float64)
	require.True(t, ok, "cost must be a JSON number: %v", cbPayload["cost"])
	upstreamCost, ok := cbPayload["upstreamCost"].(float64)
	require.True(t, ok, "upstreamCost must be a JSON number: %v", cbPayload["upstreamCost"])
	assert.Greater(t, sellCost, 0.0, "sell cost must be positive")
	assert.Greater(t, upstreamCost, 0.0, "upstreamCost must be positive")
	assert.InDelta(t, sellCost/1.2, upstreamCost, 1e-12, "upstreamCost must equal cost / 1.2")

	attrs, ok := cbPayload["attributes"].(map[string]any)
	require.True(t, ok, "attributes must be present in callback payload")
	assert.Equal(t, "gpt-6.2-sol", attrs["model"])
	assert.Equal(t, "openai", attrs["provider"])
	assert.Equal(t, float64(15), attrs["input_tokens"])
	assert.Equal(t, float64(9), attrs["output_tokens"])
	assert.Equal(t, false, attrs["stream"])

	assert.NotContains(t, string(cbRawBody), promptSentinel, "prompt content must NEVER appear in billing callback payload")
	assert.NotContains(t, string(cbRawBody), dataKey, "inbound API key must NEVER appear in billing callback payload")

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 5. Generic HTTP Pass-Through Route + Stale Keep-Alive EOF Retry +
//    Multi-Caller 4xx Burst & Credit Exhaustion Alerting + GET /v1/alerts/status
// =============================================================================

func TestSandboxE2E_PolyLLM_PassthroughRetryAndMultiCallerAlerting(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		masterKey         = "ogem-master-passthrough-alerts-e2e"
		dataKey           = "ogem-data-passthrough-alerts-e2e"
		upstreamSecretKey = "sys1-upstream-secret-token-77" //nolint:gosec // synthetic test fixture
		billingSecret     = "billing-pt-secret-99"          //nolint:gosec // synthetic test fixture
	)

	// 1. Local pass-through upstream stub supporting:
	//    - normal authenticated POST (validates injected key & stripped inbound auth)
	//    - stale keep-alive EOF disconnect on first attempt (/drop-once)
	//    - upstream 400 validation errors (/fail-400)
	//    - upstream 402 insufficient_quota errors (/fail-402)
	var (
		ptMu           sync.Mutex
		normalHeaders  http.Header
		normalBody     []byte
		dropAttempts   atomic.Int64
		dropSecondBody []byte
	)
	ptStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/typesafe/v1/systemone/drop-once":
			attempt := dropAttempts.Add(1)
			body, _ := io.ReadAll(r.Body)
			if attempt == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			ptMu.Lock()
			dropSecondBody = append([]byte(nil), body...)
			ptMu.Unlock()
			if r.Header.Get("X-SystemOne-Key") != upstreamSecretKey {
				writeStubJSON(w, http.StatusUnauthorized, map[string]any{"error": "missing injected upstream key on retry"})
				return
			}
			writeStubJSON(w, http.StatusOK, map[string]any{
				"retried": true,
				"attempt": attempt,
				"echo":    string(body),
			})
			return

		case "/typesafe/v1/systemone/fail-400":
			writeStubJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"message": "upstream schema validation failed"},
			})
			return

		case "/typesafe/v1/systemone/fail-402":
			writeStubJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]any{
					"code":    "insufficient_quota",
					"message": "insufficient_quota: credit balance is too low",
				},
			})
			return

		case "/typesafe/v1/systemone":
			body, _ := io.ReadAll(r.Body)
			ptMu.Lock()
			normalHeaders = r.Header.Clone()
			normalBody = append([]byte(nil), body...)
			ptMu.Unlock()
			writeStubJSON(w, http.StatusOK, map[string]any{
				"service": "systemone",
				"echo":    string(body),
			})
			return

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ptStub.Close)

	// 2. Local Slack webhook receiver capturing all emitted operational alerts
	var (
		slackMu       sync.Mutex
		slackPayloads []map[string]any
	)
	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		slackMu.Lock()
		slackPayloads = append(slackPayloads, p)
		slackMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(slackSrv.Close)

	// 3. Local billing callback receiver to verify cost_per_request: 0.002 metering
	var (
		cbMu       sync.Mutex
		cbPayloads []map[string]any
	)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		cbMu.Lock()
		cbPayloads = append(cbPayloads, p)
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(cbSrv.Close)

	cfgYAML := fmt.Sprintf(`
allow_unauthenticated: false
ping_interval: "0"
nexthub:
  enabled: true
usage_callback:
  enabled: true
  url: %q
  allow_private_networks: true
  retry_delays: ["25ms"]
alerting:
  enabled: true
  webhook_url: %q
  webhook_format: "slack"
  allow_private_networks: true
  quiet_period: "5m"
  credit_exhaustion: true
  burst_4xx:
    enabled: true
    window: "5m"
    min_distinct_callers: 3
passthrough_routes:
  - name: "systemone"
    description: "Typesafe SystemOne endpoint"
    path_prefix: "/typesafe/v1/systemone"
    target_url: %q
    strip_prefix: false
    api_key_env: "SYSTEMONE_API_KEY"
    api_key_header: "X-SystemOne-Key"
    allowed_methods: ["POST"]
    retry_on_disconnect: true
    timeout: "10s"
    cost_per_request: 0.002
    allow_private_networks: true
    public_in_nexthub: true
`, cbSrv.URL, slackSrv.URL, ptStub.URL)

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + dataKey,
		"MASTER_API_KEY=" + masterKey,
		"SYSTEMONE_API_KEY=" + upstreamSecretKey,
		"OGEM_USAGE_CALLBACK_API_KEY=" + billingSecret,
	})

	// 1. Unauthenticated request -> 401 Unauthorized
	status, _, raw := inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone", nil, map[string]any{"query": "unauth"})
	assert.Equal(t, http.StatusUnauthorized, status, string(raw))

	// 2. Authenticated POST injects upstream API key, strips inbound ogem auth headers,
	//    forwards request body, returns upstream response, and reports cost_per_request: 0.002.
	status, _, raw = inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone", map[string]string{
		"Authorization": "Bearer " + dataKey,
		"API-KEY":       dataKey,
	}, map[string]any{"action": "verify-key-injection", "count": 3})
	require.Equal(t, http.StatusOK, status, string(raw))
	respObj := decodeJSONMap(t, raw)
	assert.Equal(t, "systemone", respObj["service"])
	assert.Contains(t, respObj["echo"], `"verify-key-injection"`)

	ptMu.Lock()
	assert.Equal(t, upstreamSecretKey, normalHeaders.Get("X-SystemOne-Key"), "upstream must receive injected SYSTEMONE_API_KEY")
	assert.Empty(t, normalHeaders.Get("Authorization"), "inbound Authorization header must be stripped before forwarding")
	assert.Empty(t, normalHeaders.Get("Api-Key"), "inbound API-KEY header must be stripped before forwarding")
	assert.Contains(t, string(normalBody), `"verify-key-injection"`)
	ptMu.Unlock()

	require.Eventually(t, func() bool {
		cbMu.Lock()
		defer cbMu.Unlock()
		return len(cbPayloads) >= 1
	}, 3*time.Second, 20*time.Millisecond)
	cbMu.Lock()
	assert.InDelta(t, 0.002, cbPayloads[0]["cost"], 1e-9, "passthrough route must bill cost_per_request: 0.002")
	cbMu.Unlock()

	// 3. Stale keep-alive EOF retry: stub hijacks/closes first POST, succeeds on second -> caller gets 200 OK transparently!
	status, _, raw = inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone/drop-once", map[string]string{
		"API-KEY": dataKey,
	}, map[string]any{"payload": "must-survive-stale-eof"})
	require.Equal(t, http.StatusOK, status, string(raw))
	retryResp := decodeJSONMap(t, raw)
	assert.Equal(t, true, retryResp["retried"])
	assert.Equal(t, float64(2), retryResp["attempt"])
	assert.Contains(t, retryResp["echo"], `"must-survive-stale-eof"`)
	assert.Equal(t, int64(2), dropAttempts.Load(), "ogem must transparently retry POST once on stale EOF")
	ptMu.Lock()
	assert.Contains(t, string(dropSecondBody), `"must-survive-stale-eof"`)
	ptMu.Unlock()

	// 4. Multi-caller 4xx burst alerting:
	//    4a. Single caller proj-solo sends 5x 400 requests -> NO passthrough_4xx_burst alert!
	for i := range 5 {
		status, _, raw = inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone/fail-400", map[string]string{
			"API-KEY":              dataKey,
			"X-NextHub-Project-ID": "proj-solo",
		}, map[string]any{"attempt": i})
		assert.Equal(t, http.StatusBadRequest, status, string(raw))
	}

	// Give async webhook worker a brief moment and verify zero 4xx burst alerts fired for solo caller.
	time.Sleep(150 * time.Millisecond)
	slackMu.Lock()
	for _, p := range slackPayloads {
		assert.NotEqual(t, "passthrough_4xx_burst", p["kind"], "single caller 4xx storm must NOT trigger multi-caller burst alert")
	}
	slackMu.Unlock()

	//    4b. 3 distinct callers (proj-a, proj-b, proj-c) each get upstream 400 -> Slack webhook receives passthrough_4xx_burst!
	for _, proj := range []string{"proj-a", "proj-b", "proj-c"} {
		status, _, raw = inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone/fail-400", map[string]string{
			"API-KEY":              dataKey,
			"X-NextHub-Project-ID": proj,
		}, map[string]any{"caller": proj})
		assert.Equal(t, http.StatusBadRequest, status, string(raw))
	}

	hasSlackKind := func(kind string) (map[string]any, bool) {
		slackMu.Lock()
		defer slackMu.Unlock()
		for _, p := range slackPayloads {
			if p["kind"] == kind {
				return p, true
			}
		}
		return nil, false
	}

	require.Eventually(t, func() bool {
		_, ok := hasSlackKind("passthrough_4xx_burst")
		return ok
	}, 5*time.Second, 20*time.Millisecond, "Slack webhook must receive passthrough_4xx_burst alert")

	burstAlert, ok := hasSlackKind("passthrough_4xx_burst")
	require.True(t, ok)
	assert.Equal(t, "/typesafe/v1/systemone", burstAlert["route"])
	assert.NotEmpty(t, burstAlert["blocks"], "Slack payload must include Block Kit blocks")

	//    4c. Upstream 402 Payment Required (insufficient_quota) -> Slack webhook receives credit_exhaustion alert!
	status, _, raw = inst.doJSON(t, http.MethodPost, "/typesafe/v1/systemone/fail-402", map[string]string{
		"API-KEY":              dataKey,
		"X-NextHub-Project-ID": "proj-billing-check",
	}, map[string]any{"trigger": "402"})
	assert.Equal(t, http.StatusPaymentRequired, status, string(raw))

	require.Eventually(t, func() bool {
		_, ok := hasSlackKind("credit_exhaustion")
		return ok
	}, 5*time.Second, 20*time.Millisecond, "Slack webhook must receive credit_exhaustion alert")

	creditAlert, ok := hasSlackKind("credit_exhaustion")
	require.True(t, ok)
	assert.Equal(t, "critical", creditAlert["severity"])
	assert.NotEmpty(t, creditAlert["blocks"])

	// 5. GET /v1/alerts/status auth & snapshot verification:
	//    - Unauthenticated -> 401
	//    - Data key (non-master) -> 403
	//    - Master key -> 200 with both alerts in recent_alerts
	status, _, _ = inst.doRequest(t, http.MethodGet, "/v1/alerts/status", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, status, "/v1/alerts/status must reject unauthenticated requests")

	status, _, _ = inst.doRequest(t, http.MethodGet, "/v1/alerts/status", bearerHdr(dataKey), nil)
	assert.Equal(t, http.StatusForbidden, status, "/v1/alerts/status must reject non-master data key")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/alerts/status", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	snap := decodeJSONMap(t, raw)
	assert.Equal(t, true, snap["enabled"])

	recent, ok := snap["recent_alerts"].([]any)
	require.True(t, ok)
	seenKinds := make(map[string]bool)
	for _, item := range recent {
		if m, ok := item.(map[string]any); ok {
			if k, ok := m["kind"].(string); ok {
				seenKinds[k] = true
			}
		}
	}
	assert.True(t, seenKinds["passthrough_4xx_burst"], "recent_alerts must contain passthrough_4xx_burst; got %v", seenKinds)
	assert.True(t, seenKinds["credit_exhaustion"], "recent_alerts must contain credit_exhaustion; got %v", seenKinds)

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 6. Anthropic Message Batches (/v1/messages/batches) via Vertex AI GCS Batch
//    Prediction (Claude-on-Vertex + Gemini-on-Vertex + Atomic Single-Billing)
// =============================================================================

type sandboxVertexBatchStubs struct {
	gcsSrv    *httptest.Server
	vertexSrv *httptest.Server
	bucket    string

	mu                  sync.Mutex
	objects             map[string][]byte
	jobs                map[string]map[string]any // jobName -> Vertex BatchPredictionJob JSON
	jobByBatchID        map[string]string         // batchID -> jobName
	nextJobSeq          int
	canceledJobs        []string
	atomicBilledCreates map[string]int
}

func newSandboxVertexBatchStubs(t *testing.T, bucket string) *sandboxVertexBatchStubs {
	t.Helper()
	st := &sandboxVertexBatchStubs{
		bucket:              bucket,
		objects:             make(map[string][]byte),
		jobs:                make(map[string]map[string]any),
		jobByBatchID:        make(map[string]string),
		atomicBilledCreates: make(map[string]int),
	}
	st.gcsSrv = httptest.NewServer(http.HandlerFunc(st.handleGCS))
	st.vertexSrv = httptest.NewServer(http.HandlerFunc(st.handleVertex))
	t.Cleanup(st.gcsSrv.Close)
	t.Cleanup(st.vertexSrv.Close)
	return st
}

func (st *sandboxVertexBatchStubs) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer sandbox-gcp-token" {
		writeStubJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": 401, "status": "UNAUTHENTICATED", "message": "expected sandbox-gcp-token"},
		})
		return false
	}
	return true
}

func (st *sandboxVertexBatchStubs) handleGCS(w http.ResponseWriter, r *http.Request) {
	if !st.checkAuth(w, r) {
		return
	}

	rawPath := r.URL.EscapedPath()
	uploadPrefix := "/upload/storage/v1/b/" + url.PathEscape(st.bucket) + "/o"
	if r.Method == http.MethodPost && rawPath == uploadPrefix {
		objName := r.URL.Query().Get("name")
		if objName == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(r.Body)
		ifGen0 := r.URL.Query().Get("ifGenerationMatch") == "0"

		st.mu.Lock()
		if ifGen0 {
			if _, exists := st.objects[objName]; exists {
				st.mu.Unlock()
				writeStubJSON(w, http.StatusPreconditionFailed, map[string]any{
					"error": map[string]any{"code": 412, "status": "FAILED_PRECONDITION", "message": "object already exists"},
				})
				return
			}
			st.atomicBilledCreates[objName]++
		}
		st.objects[objName] = append([]byte(nil), data...)
		st.mu.Unlock()

		writeStubJSON(w, http.StatusOK, map[string]any{"name": objName, "bucket": st.bucket})
		return
	}

	storagePrefix := "/storage/v1/b/" + url.PathEscape(st.bucket) + "/o"
	if rawPath == storagePrefix && r.Method == http.MethodGet {
		prefix := r.URL.Query().Get("prefix")
		st.mu.Lock()
		var names []string
		for name := range st.objects {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		st.mu.Unlock()
		sort.Strings(names)
		items := make([]map[string]string, 0, len(names))
		for _, n := range names {
			items = append(items, map[string]string{"name": n})
		}
		writeStubJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}

	if strings.HasPrefix(rawPath, storagePrefix+"/") {
		escaped := strings.TrimPrefix(rawPath, storagePrefix+"/")
		objName, err := url.PathUnescape(escaped)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			st.mu.Lock()
			data, ok := st.objects[objName]
			st.mu.Unlock()
			if !ok {
				writeStubJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			st.mu.Lock()
			_, ok := st.objects[objName]
			delete(st.objects, objName)
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	w.WriteHeader(http.StatusNotFound)
}

func (st *sandboxVertexBatchStubs) handleVertex(w http.ResponseWriter, r *http.Request) {
	if !st.checkAuth(w, r) {
		return
	}

	p := strings.TrimPrefix(r.URL.Path, "/v1/")

	// POST projects/{proj}/locations/{loc}/batchPredictionJobs
	if r.Method == http.MethodPost && strings.HasSuffix(p, "/batchPredictionJobs") {
		var req struct {
			DisplayName  string `json:"displayName"`
			Model        string `json:"model"`
			OutputConfig struct {
				GCSDestination struct {
					OutputURIPrefix string `json:"outputUriPrefix"`
				} `json:"gcsDestination"`
			} `json:"outputConfig"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": 400, "message": "bad json"}})
			return
		}

		st.mu.Lock()
		st.nextJobSeq++
		jobID := fmt.Sprintf("job-%d", st.nextJobSeq)
		jobName := p + "/" + jobID
		nowRFC3339 := time.Now().UTC().Format(time.RFC3339)
		job := map[string]any{
			"name":        jobName,
			"displayName": req.DisplayName,
			"model":       req.Model,
			"state":       "JOB_STATE_RUNNING",
			"createTime":  nowRFC3339,
			"updateTime":  nowRFC3339,
			"outputInfo": map[string]any{
				"gcsOutputDirectory": req.OutputConfig.GCSDestination.OutputURIPrefix,
			},
		}
		st.jobs[jobName] = job
		st.jobByBatchID[req.DisplayName] = jobName
		st.mu.Unlock()

		writeStubJSON(w, http.StatusOK, job)
		return
	}

	// POST projects/.../batchPredictionJobs/{jobID}:cancel
	if r.Method == http.MethodPost && strings.HasSuffix(p, ":cancel") {
		jobName := strings.TrimSuffix(p, ":cancel")
		st.mu.Lock()
		job, ok := st.jobs[jobName]
		if ok {
			job["state"] = "JOB_STATE_CANCELLING"
			job["updateTime"] = time.Now().UTC().Format(time.RFC3339)
			st.canceledJobs = append(st.canceledJobs, jobName)
		}
		st.mu.Unlock()
		if !ok {
			writeStubJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "job not found"}})
			return
		}
		writeStubJSON(w, http.StatusOK, map[string]any{})
		return
	}

	// GET projects/.../batchPredictionJobs/{jobID}
	if r.Method == http.MethodGet && strings.Contains(p, "/batchPredictionJobs/") {
		st.mu.Lock()
		job, ok := st.jobs[p]
		var copyJob map[string]any
		if ok {
			copyJob = make(map[string]any, len(job))
			for k, v := range job {
				copyJob[k] = v
			}
		}
		st.mu.Unlock()
		if !ok {
			writeStubJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "job not found"}})
			return
		}
		writeStubJSON(w, http.StatusOK, copyJob)
		return
	}

	w.WriteHeader(http.StatusNotFound)
}

func (st *sandboxVertexBatchStubs) completeBatch(t *testing.T, batchID string, succeededCount int, outputJSONL string) {
	t.Helper()
	st.mu.Lock()
	defer st.mu.Unlock()
	jobName, ok := st.jobByBatchID[batchID]
	require.True(t, ok, "unknown batchID %q", batchID)
	job := st.jobs[jobName]
	nowRFC3339 := time.Now().UTC().Format(time.RFC3339)
	job["state"] = "JOB_STATE_SUCCEEDED"
	job["endTime"] = nowRFC3339
	job["updateTime"] = nowRFC3339
	job["completionStats"] = map[string]any{
		"successfulCount": fmt.Sprintf("%d", succeededCount),
		"failedCount":     "0",
	}
	st.objects["batches/"+batchID+"/output/predictions-00001.jsonl"] = []byte(outputJSONL)
}

func (st *sandboxVertexBatchStubs) getObject(objName string) ([]byte, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	data, ok := st.objects[objName]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), data...), true
}

func parseJSONLLines(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var rows []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), "invalid JSONL row: %s", line)
		rows = append(rows, m)
	}
	require.NoError(t, scanner.Err())
	return rows
}

func TestSandboxE2E_PolyLLM_VertexBatchClaudeAndGeminiLifecycle(t *testing.T) {
	sandbox := newSandboxProxy(t)
	stubs := newStubSuite(t, sandbox)
	adcPath := writeSyntheticGCPADC(t)

	const (
		dataKey       = "ogem-data-vertex-batch-e2e"
		billingSecret = "billing-vertex-batch-secret" //nolint:gosec // synthetic test fixture
		bucketName    = "ogem-sandbox-batch-bucket"
	)

	gcpBatch := newSandboxVertexBatchStubs(t, bucketName)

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
	t.Cleanup(billingSrv.Close)

	cfgYAML := fmt.Sprintf(`
allow_unauthenticated: false
ping_interval: "0"
google_cloud_project: "sandbox-gcp-proj"
usage_callback:
  enabled: true
  url: %q
  allow_private_networks: true
  retry_delays: ["25ms"]
vertex_batch:
  enabled: true
  project: "sandbox-gcp-proj"
  region: "us-east5"
  gemini_region: "global"
  bucket: %q
  api_base_url: %q
  storage_base_url: %q
  max_requests: 100
`, billingSrv.URL, bucketName, gcpBatch.vertexSrv.URL+"/v1", gcpBatch.gcsSrv.URL)

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + dataKey,
		"GOOGLE_APPLICATION_CREDENTIALS=" + adcPath,
		"OGEM_USAGE_CALLBACK_API_KEY=" + billingSecret,
	})

	anthHdrs := map[string]string{
		"x-api-key":         dataKey,
		"anthropic-version": "2023-06-01",
	}

	callbacksForBatch := func(batchID string) []map[string]any {
		cbMu.Lock()
		defer cbMu.Unlock()
		var out []map[string]any
		for _, p := range cbPayloads {
			if attrs, ok := p["attributes"].(map[string]any); ok && attrs["batch_id"] == batchID {
				out = append(out, p)
			}
		}
		return out
	}

	// =========================================================================
	// Part A: Full Claude-on-Vertex Batch Lifecycle
	// =========================================================================
	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/messages/batches", anthHdrs, map[string]any{
		"requests": []map[string]any{
			{
				"custom_id": "claude-req-1",
				"params": map[string]any{
					"model":      "claude-sonnet-5-5",
					"max_tokens": 256,
					"messages":   []map[string]any{{"role": "user", "content": "Say hello from Claude batch 1"}},
				},
			},
			{
				"custom_id": "claude-req-2",
				"params": map[string]any{
					"model":      "claude-sonnet-5-5",
					"max_tokens": 256,
					"messages":   []map[string]any{{"role": "user", "content": "Say hello from Claude batch 2"}},
				},
			},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	claudeCreated := decodeJSONMap(t, raw)
	claudeBatchID, _ := claudeCreated["id"].(string)
	require.True(t, strings.HasPrefix(claudeBatchID, "msgbatch_vtx_"), "expected msgbatch_vtx_* ID, got %q", claudeBatchID)
	assert.Equal(t, "message_batch", claudeCreated["type"])
	assert.Equal(t, "in_progress", claudeCreated["processing_status"])
	assert.GreaterOrEqual(t, stubs.gcpOAuthTokenCount.Load(), int64(1), "GCP OAuth2 token exchange must flow through SandboxProxy")

	// Verify GCS input JSONL was uploaded with Vertex's required anthropic_version
	claudeInputRaw, ok := gcpBatch.getObject("batches/" + claudeBatchID + "/input.jsonl")
	require.True(t, ok, "Claude batch input.jsonl must be uploaded to GCS")
	claudeInputRows := parseJSONLLines(t, claudeInputRaw)
	require.Len(t, claudeInputRows, 2)
	assert.Equal(t, "vertex-2023-10-16", claudeInputRows[0]["request"].(map[string]any)["anthropic_version"])

	// GET while in_progress
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+claudeBatchID, anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	claudeInProg := decodeJSONMap(t, raw)
	assert.Equal(t, "in_progress", claudeInProg["processing_status"])
	assert.Equal(t, float64(2), claudeInProg["request_counts"].(map[string]any)["processing"])
	assert.Empty(t, callbacksForBatch(claudeBatchID), "in_progress batch must NOT trigger billing callback")

	// Transition Vertex Claude batch job to SUCCEEDED with 2 output rows
	claudeOutputJSONL := strings.Join([]string{
		`{"custom_id":"claude-req-1","response":{"id":"msg_vtx_c1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"Claude vertex batch reply 1"}],"stop_reason":"end_turn","usage":{"input_tokens":1200,"output_tokens":300}}}`,
		`{"custom_id":"claude-req-2","response":{"id":"msg_vtx_c2","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"Claude vertex batch reply 2"}],"stop_reason":"end_turn","usage":{"input_tokens":800,"output_tokens":200}}}`,
	}, "\n") + "\n"
	gcpBatch.completeBatch(t, claudeBatchID, 2, claudeOutputJSONL)

	// GET after transition -> ended (and triggers atomic single-billing callback ONCE!)
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+claudeBatchID, anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	claudeEnded := decodeJSONMap(t, raw)
	assert.Equal(t, "ended", claudeEnded["processing_status"])
	assert.Equal(t, "/v1/messages/batches/"+claudeBatchID+"/results", claudeEnded["results_url"])
	assert.Equal(t, float64(2), claudeEnded["request_counts"].(map[string]any)["succeeded"])

	require.Eventually(t, func() bool {
		return len(callbacksForBatch(claudeBatchID)) == 1
	}, 3*time.Second, 20*time.Millisecond, "completed Claude Vertex batch must trigger billing callback")

	// Poll GET again + stream /results to confirm normalized Anthropic JSONL AND zero double-billing!
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+claudeBatchID, anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))

	status, hdrs, raw := inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+claudeBatchID+"/results", anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "application/x-jsonl", hdrs.Get("Content-Type"))

	claudeResults := parseJSONLLines(t, raw)
	require.Len(t, claudeResults, 2)
	assert.Equal(t, "claude-req-1", claudeResults[0]["custom_id"])
	res0 := claudeResults[0]["result"].(map[string]any)
	assert.Equal(t, "succeeded", res0["type"])
	msg0 := res0["message"].(map[string]any)
	assert.Equal(t, "Claude vertex batch reply 1", msg0["content"].([]any)[0].(map[string]any)["text"])
	assert.Equal(t, "claude-req-2", claudeResults[1]["custom_id"])

	// Verify atomic single-billing callback triggered EXACTLY ONCE for Claude batch
	time.Sleep(120 * time.Millisecond)
	claudeCBs := callbacksForBatch(claudeBatchID)
	require.Len(t, claudeCBs, 1, "atomic GCS marker must guarantee single-billing across repeated GET + /results calls")
	assert.Greater(t, claudeCBs[0]["cost"].(float64), 0.0)
	claudeAttrs := claudeCBs[0]["attributes"].(map[string]any)
	assert.Equal(t, "claude", claudeAttrs["batch_kind"])
	assert.Equal(t, float64(2000), claudeAttrs["input_tokens"])
	assert.Equal(t, float64(500), claudeAttrs["output_tokens"])

	// GET /v1/messages/batches lists the Claude Vertex batch
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches", anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), claudeBatchID)

	// POST /v1/messages/batches/{id}/cancel
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/messages/batches/"+claudeBatchID+"/cancel", anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "canceling", decodeJSONMap(t, raw)["processing_status"])

	// DELETE /v1/messages/batches/{id} removes GCS artifacts & returns message_batch_deleted
	status, _, raw = inst.doRequest(t, http.MethodDelete, "/v1/messages/batches/"+claudeBatchID, anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	delObj := decodeJSONMap(t, raw)
	assert.Equal(t, claudeBatchID, delObj["id"])
	assert.Equal(t, "message_batch_deleted", delObj["type"])

	status, _, _ = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+claudeBatchID, anthHdrs, nil)
	assert.Equal(t, http.StatusNotFound, status, "deleted batch must return 404")

	// =========================================================================
	// Part B: Full Gemini-on-Vertex Batch Lifecycle with OpenAI-Format Chat Params
	// =========================================================================
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/messages/batches", anthHdrs, map[string]any{
		"requests": []map[string]any{
			{
				"custom_id": "gem-oa-req-1",
				"params": map[string]any{
					"model":                 "gemini-3.8-flash",
					"max_completion_tokens": 256,
					"reasoning_effort":      "low",
					"response_format":       map[string]any{"type": "json_object"},
					"messages": []map[string]any{
						{"role": "system", "content": "Return compact JSON only."},
						{"role": "user", "content": "Summarize Seoul weather in JSON."},
					},
					"tools": []map[string]any{
						{
							"type": "function",
							"function": map[string]any{
								"name":        "lookup_weather",
								"description": "Lookup city weather",
								"parameters":  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
							},
						},
					},
				},
			},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	gemCreated := decodeJSONMap(t, raw)
	gemBatchID, _ := gemCreated["id"].(string)
	require.True(t, strings.HasPrefix(gemBatchID, "msgbatch_vtx_"), "expected msgbatch_vtx_* ID for Gemini batch, got %q", gemBatchID)
	assert.Equal(t, "in_progress", gemCreated["processing_status"])

	// Verify OpenAI-format chat params were translated cleanly into Vertex Gemini batch JSONL
	gemInputRaw, ok := gcpBatch.getObject("batches/" + gemBatchID + "/input.jsonl")
	require.True(t, ok, "Gemini batch input.jsonl must be uploaded to GCS")
	gemInputRows := parseJSONLLines(t, gemInputRaw)
	require.Len(t, gemInputRows, 1)
	assert.Equal(t, "gem-oa-req-1", gemInputRows[0]["custom_id"])
	gemReqObj := gemInputRows[0]["request"].(map[string]any)
	assert.NotNil(t, gemReqObj["systemInstruction"], "OpenAI role=system must translate to Gemini systemInstruction")
	genCfg := gemReqObj["generationConfig"].(map[string]any)
	assert.Equal(t, float64(256), genCfg["maxOutputTokens"])
	assert.Equal(t, "application/json", genCfg["responseMimeType"])
	assert.NotEmpty(t, gemReqObj["tools"], "OpenAI function tools must translate to Gemini functionDeclarations")

	// Transition Gemini batch job to SUCCEEDED with Vertex Gemini output JSONL
	gemOutputJSONL := `{"key":"gem-oa-req-1","response":{"responseId":"resp_gem_vtx_1","modelVersion":"gemini-3.8-flash","candidates":[{"content":{"role":"model","parts":[{"text":"{\"city\":\"Seoul\",\"sunny\":true}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1500,"candidatesTokenCount":400,"totalTokenCount":1900}}}` + "\n"
	gcpBatch.completeBatch(t, gemBatchID, 1, gemOutputJSONL)

	// Stream normalized Anthropic JSONL results (which also triggers atomic single-billing once)
	status, hdrs, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+gemBatchID+"/results", anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "application/x-jsonl", hdrs.Get("Content-Type"))

	gemResults := parseJSONLLines(t, raw)
	require.Len(t, gemResults, 1)
	assert.Equal(t, "gem-oa-req-1", gemResults[0]["custom_id"])
	gemRes := gemResults[0]["result"].(map[string]any)
	assert.Equal(t, "succeeded", gemRes["type"])
	gemMsg := gemRes["message"].(map[string]any)
	assert.Equal(t, "message", gemMsg["type"])
	assert.Equal(t, "assistant", gemMsg["role"])
	assert.Equal(t, "end_turn", gemMsg["stop_reason"])
	assert.Equal(t, `{"city":"Seoul","sunny":true}`, gemMsg["content"].([]any)[0].(map[string]any)["text"])
	gemUsage := gemMsg["usage"].(map[string]any)
	assert.Equal(t, float64(1500), gemUsage["input_tokens"])
	assert.Equal(t, float64(400), gemUsage["output_tokens"])
	assert.Equal(t, float64(1900), gemUsage["total_tokens"])

	// Poll status twice after /results to ensure atomic single-billing still fires ONLY ONCE
	for range 2 {
		status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+gemBatchID, anthHdrs, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Equal(t, "ended", decodeJSONMap(t, raw)["processing_status"])
	}

	require.Eventually(t, func() bool {
		return len(callbacksForBatch(gemBatchID)) == 1
	}, 3*time.Second, 20*time.Millisecond, "completed Gemini Vertex batch must trigger billing callback")

	time.Sleep(120 * time.Millisecond)
	gemCBs := callbacksForBatch(gemBatchID)
	require.Len(t, gemCBs, 1, "Gemini Vertex batch must trigger atomic billing callback EXACTLY ONCE")
	assert.Greater(t, gemCBs[0]["cost"].(float64), 0.0)
	gemAttrs := gemCBs[0]["attributes"].(map[string]any)
	assert.Equal(t, "gemini", gemAttrs["batch_kind"])
	assert.Equal(t, float64(1500), gemAttrs["input_tokens"])
	assert.Equal(t, float64(400), gemAttrs["output_tokens"])

	// Delete Gemini batch cleanly
	status, _, raw = inst.doRequest(t, http.MethodDelete, "/v1/messages/batches/"+gemBatchID, anthHdrs, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "message_batch_deleted", decodeJSONMap(t, raw)["type"])

	inst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 7. Cross-Pod Shared Routing Metrics (In-Process Gateway SDK / Two Pods
//    Sharing One state.Manager)
// =============================================================================

type sharedMetricsMockEndpoint struct {
	providerName string
	regionName   string
	delay        time.Duration
	calls        atomic.Int64
}

func (m *sharedMetricsMockEndpoint) Provider() string { return m.providerName }
func (m *sharedMetricsMockEndpoint) Region() string   { return m.regionName }
func (m *sharedMetricsMockEndpoint) Ping(context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *sharedMetricsMockEndpoint) Shutdown() error { return nil }

func (m *sharedMetricsMockEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	m.calls.Add(1)
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	reply := fmt.Sprintf("pod-reply:%s:%s:%s", m.providerName, m.regionName, req.Model)
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-shared-" + m.regionName,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &reply},
				},
				FinishReason: "stop",
			},
		},
		Usage: openai.Usage{
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		},
	}, nil
}

func (m *sharedMetricsMockEndpoint) GenerateChatCompletionStream(context.Context, *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	ch := make(chan *openai.ChatCompletionStreamResponse)
	errCh := make(chan error, 1)
	close(ch)
	errCh <- errors.New("not implemented")
	close(errCh)
	return ch, errCh
}

func (m *sharedMetricsMockEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("not implemented")
}
func (m *sharedMetricsMockEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}

func TestSandboxE2E_PolyLLM_CrossPodSharedRoutingMetrics(t *testing.T) {
	sharedSM, cleanup := state.NewMemoryManager(16 << 20)
	t.Cleanup(cleanup)

	makePodConfig := func() *config.Config {
		return &config.Config{
			AllowUnauthenticated: true,
			PingInterval:         "0",
			RetryInterval:        "1m",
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

	ctx := context.Background()

	// Pod A observes high latency (~120ms) on region-1 and low latency (~5ms) on region-2.
	epARegion1 := &sharedMetricsMockEndpoint{providerName: "vertex", regionName: "region-1", delay: 120 * time.Millisecond}
	epARegion2 := &sharedMetricsMockEndpoint{providerName: "vertex", regionName: "region-2", delay: 5 * time.Millisecond}

	podA, err := gateway.NewBuilder().
		WithConfig(makePodConfig()).
		WithStateManager(sharedSM).
		WithEndpoint(epARegion1, "gemini-3.8-flash").
		WithEndpoint(epARegion2, "gemini-3.8-flash").
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = podA.Close(shutdownCtx)
	})

	// Pod B starts cold with region-1 registered FIRST (so without shared metrics it would pick region-1).
	// Use a 3ms delay (> default 1ms GCRA requestInterval on sharedSM) so back-to-back requests never trip local RPM spacing.
	epBRegion1 := &sharedMetricsMockEndpoint{providerName: "vertex", regionName: "region-1", delay: 3 * time.Millisecond}
	epBRegion2 := &sharedMetricsMockEndpoint{providerName: "vertex", regionName: "region-2", delay: 3 * time.Millisecond}

	podB, err := gateway.NewBuilder().
		WithConfig(makePodConfig()).
		WithStateManager(sharedSM).
		WithEndpoint(epBRegion1, "gemini-3.8-flash").
		WithEndpoint(epBRegion2, "gemini-3.8-flash").
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = podB.Close(shutdownCtx)
	})

	// 1. Pod A runs real traffic against region-1 (slow) and region-2 (fast) to populate EWMA latency metrics.
	prompt := "observe latency"
	for range 2 {
		_, err := podA.ChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "vertex/region-1/gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		})
		require.NoError(t, err)

		_, err = podA.ChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "vertex/region-2/gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		})
		require.NoError(t, err)
	}
	assert.Equal(t, int64(2), epARegion1.calls.Load())
	assert.Equal(t, int64(2), epARegion2.calls.Load())

	// 2. Pod A publishes its observed latency metrics to shared state.Manager; Pod B pulls them.
	require.NoError(t, podA.Proxy().SyncRoutingMetrics(ctx))
	require.NoError(t, podB.Proxy().SyncRoutingMetrics(ctx))

	// 3. Cold Pod B routes immediately to region-2 on its very first unqualified request (both Mode A SDK & Mode B HTTP).
	resp, err := podB.ChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.NotEmpty(t, resp.Choices)
	assert.Equal(t, "pod-reply:vertex:region-2:gemini-3.8-flash", *resp.Choices[0].Message.Content.String)

	// Also verify via Pod B's zero-socket HTTPClient so X-Ogem-Region header is verified end-to-end.
	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"http://ogem.local/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"cold pod B http"}]}`),
	)
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := podB.HTTPClient().Do(httpReq)
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(httpResp.Body)
	_ = httpResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, httpResp.StatusCode, string(bodyBytes))
	assert.Equal(t, "region-2", httpResp.Header.Get("X-Ogem-Region"))
	assert.Contains(t, string(bodyBytes), "pod-reply:vertex:region-2:gemini-3.8-flash")

	assert.Equal(t, int64(2), epBRegion2.calls.Load(), "cold Pod B must route immediately to fast region-2")
	assert.Equal(t, int64(0), epBRegion1.calls.Load(), "cold Pod B must avoid slow region-1 learned from Pod A")
}
