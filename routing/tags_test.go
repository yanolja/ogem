package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/openai"
)

func TestOgemTagsPreservedAcrossProvidersStatusUpdate(t *testing.T) {
	origTags := []string{"us-residency", "exclusive"}
	origModel := &ogem.SupportedModel{
		Name: "gemini-3.7-flash",
		Tags: []string{"fast", "us-residency"},
	}
	providers := ogem.ProvidersStatus{
		"vertex": {
			Protocol: "vertex",
			Regions: map[string]*ogem.RegionStatus{
				"us-central1": {
					Models:  []*ogem.SupportedModel{origModel},
					Tags:    origTags,
					Latency: 50 * time.Millisecond,
				},
			},
		},
	}

	// Updating Latency and LastChecked must preserve Tags without wiping or aliasing.
	now := time.Now().UTC()
	err := providers.Update("vertex", "us-central1", func(status *ogem.RegionStatus) error {
		assert.Equal(t, []string{"us-residency", "exclusive"}, status.Tags)
		status.Latency = 35 * time.Millisecond
		status.LastChecked = now
		return nil
	})
	require.NoError(t, err)

	updated := providers["vertex"].Regions["us-central1"]
	assert.Equal(t, 35*time.Millisecond, updated.Latency)
	assert.Equal(t, now, updated.LastChecked)
	assert.Equal(t, []string{"us-residency", "exclusive"}, updated.Tags)
	assert.Equal(t, []string{"fast", "us-residency"}, updated.Models[0].Tags)

	// Mutating original slice after update must not affect stored Tags.
	origTags[0] = "mutated"
	assert.Equal(t, "us-residency", updated.Tags[0])

	// Callback error must discard any mutation to Tags.
	sentinel := errors.New("probe failed")
	err = providers.Update("vertex", "us-central1", func(status *ogem.RegionStatus) error {
		status.Tags[0] = "corrupted"
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, []string{"us-residency", "exclusive"}, providers["vertex"].Regions["us-central1"].Tags)

	// Verify YAML and JSON round-trip for RegionStatus.Tags and SupportedModel.Tags.
	rawYAML, err := yaml.Marshal(providers)
	require.NoError(t, err)
	var fromYAML ogem.ProvidersStatus
	require.NoError(t, yaml.Unmarshal(rawYAML, &fromYAML))
	assert.Equal(t, []string{"us-residency", "exclusive"}, fromYAML["vertex"].Regions["us-central1"].Tags)
	assert.Equal(t, []string{"fast", "us-residency"}, fromYAML["vertex"].Regions["us-central1"].Models[0].Tags)

	rawJSON, err := json.Marshal(providers)
	require.NoError(t, err)
	var fromJSON ogem.ProvidersStatus
	require.NoError(t, json.Unmarshal(rawJSON, &fromJSON))
	assert.Equal(t, []string{"us-residency", "exclusive"}, fromJSON["vertex"].Regions["us-central1"].Tags)
	assert.Equal(t, []string{"fast", "us-residency"}, fromJSON["vertex"].Regions["us-central1"].Models[0].Tags)
}

func TestParseTagHeader(t *testing.T) {
	t.Run("trims, lowercases, deduplicates, drops empties and oversized tags", func(t *testing.T) {
		over64 := strings.Repeat("a", maxTagLength+1)
		exact64 := strings.Repeat("b", maxTagLength)
		got := ParseTagHeader(
			"  US-Residency , , Fast , us-residency ",
			fmt.Sprintf("HIPAA, %s, %s, hipaa", over64, exact64),
		)
		assert.Equal(t, []string{"us-residency", "fast", "hipaa", exact64}, got)
	})

	t.Run("caps at 32 unique tags", func(t *testing.T) {
		var parts []string
		for i := 0; i < 50; i++ {
			parts = append(parts, fmt.Sprintf("tag-%02d", i))
		}
		got := ParseTagHeader(strings.Join(parts, ","))
		require.Len(t, got, maxParsedTags)
		assert.Equal(t, "tag-00", got[0])
		assert.Equal(t, "tag-31", got[31])
	})

	t.Run("empty input returns nil", func(t *testing.T) {
		assert.Nil(t, ParseTagHeader())
		assert.Nil(t, ParseTagHeader("", "  , , "))
	})

	t.Run("ParseTagsFromHeaders combines X-Ogem-Tags and x-litellm-tags", func(t *testing.T) {
		h := http.Header{}
		h.Add("X-Ogem-Tags", "us-residency, tier-1")
		h.Add("x-litellm-tags", "TIER-1, compliance")
		got := ParseTagsFromHeaders(h)
		assert.Equal(t, []string{"us-residency", "tier-1", "compliance"}, got)
		assert.Nil(t, ParseTagsFromHeaders(nil))
	})
}

func TestFilterByTags(t *testing.T) {
	epUntagged := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}
	epTaggedGeneral := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Tags:     []string{"us-residency", "fast"},
	}
	epExclusive := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"},
		Tags:     []string{"US-Residency", "Exclusive"},
	}
	epResidencyOnly := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "europe-west4"},
		ModelStatus: &ogem.SupportedModel{
			Name: "gemini-3.7-flash",
			Tags: []string{"eu-residency", "residency-only"},
		},
	}

	all := []*EndpointStatus{epUntagged, epTaggedGeneral, epExclusive, epResidencyOnly}
	snapshot := append([]*EndpointStatus(nil), all...)

	t.Run("untagged request keeps non-exclusive endpoints and excludes exclusive/residency-only", func(t *testing.T) {
		got := FilterByTags(all, nil)
		assert.Equal(t, []*EndpointStatus{epUntagged, epTaggedGeneral}, got)
		assert.Equal(t, snapshot, all, "input slice must not be mutated")

		gotBlank := FilterByTags(all, []string{"", "   "})
		assert.Equal(t, []*EndpointStatus{epUntagged, epTaggedGeneral}, gotBlank)
	})

	t.Run("tagged request matches case-insensitively across EndpointStatus.Tags and ModelStatus.Tags", func(t *testing.T) {
		gotUS := FilterByTags(all, []string{"US-RESIDENCY"})
		assert.Equal(t, []*EndpointStatus{epTaggedGeneral, epExclusive}, gotUS)

		gotEU := FilterByTags(all, []string{"eu-residency"})
		assert.Equal(t, []*EndpointStatus{epResidencyOnly}, gotEU)

		gotMulti := FilterByTags(all, []string{"fast", "eu-residency"})
		assert.Equal(t, []*EndpointStatus{epTaggedGeneral, epResidencyOnly}, gotMulti)

		gotNone := FilterByTags(all, []string{"nonexistent"})
		assert.Empty(t, gotNone)
	})

	t.Run("FilterCandidatesByTags mirrors FilterByTags semantics", func(t *testing.T) {
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "openai", Region: "us-east-1"},
			{Index: 1, Provider: "vertex", Region: "us-central1", Tags: []string{"us-residency"}},
			{Index: 2, Provider: "vertex", Region: "us-east4", Tags: []string{"us-residency", "exclusive"}},
			{Index: 3, Provider: "vertex", Region: "europe-west4", Tags: []string{"eu-residency", "residency-only"}},
		}
		untagged := FilterCandidatesByTags(candidates, nil)
		require.Len(t, untagged, 2)
		assert.Equal(t, 0, untagged[0].Index)
		assert.Equal(t, 1, untagged[1].Index)

		usOnly := FilterCandidatesByTags(candidates, []string{"us-residency"})
		require.Len(t, usOnly, 2)
		assert.Equal(t, 1, usOnly[0].Index)
		assert.Equal(t, 2, usOnly[1].Index)
	})
}

func TestResidencyRegistry(t *testing.T) {
	epVertexUSCentral := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Tags:     []string{"us-residency", "exclusive"},
		Latency:  80 * time.Millisecond,
	}
	epVertexUSMulti := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us#acct-1"},
		Tags:     []string{"us-residency"},
		Latency:  60 * time.Millisecond,
	}
	epVertexEU := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "europe-west4"},
		Tags:     []string{"eu-residency"},
		Latency:  20 * time.Millisecond,
	}
	epOpenAIUS := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		Tags:     []string{"us-residency"},
		Latency:  15 * time.Millisecond,
	}
	epVertexUserPrefixTrap := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "user-region"},
		Tags:     []string{"us-residency"},
		Latency:  10 * time.Millisecond,
	}
	all := []*EndpointStatus{epVertexUSCentral, epVertexUSMulti, epVertexEU, epOpenAIUS, epVertexUserPrefixTrap}

	reg := NewResidencyRegistry()
	require.Error(t, reg.Register(ResidencyGroup{Name: "   "}))

	err := reg.Register(ResidencyGroup{
		Name:      "gemini-3.7-flash:us",
		Model:     "gemini-3.7-flash",
		Providers: []string{"vertex"},
		Regions:   []string{"us"},
		Tags:      []string{"us-residency"},
		// AllowFallbacks intentionally omitted -> defaults to false for strict compliance.
	})
	require.NoError(t, err)
	assert.Equal(t, 1, reg.Len())

	t.Run("Resolve is case-insensitive and returns defensive copy", func(t *testing.T) {
		g, ok := reg.Resolve("GEMINI-3.7-FLASH:US")
		require.True(t, ok)
		assert.Equal(t, "gemini-3.7-flash", g.Model)
		assert.False(t, g.AllowFallbacks)
		g.Providers[0] = "hacked"

		g2, ok := reg.Resolve("gemini-3.7-flash:us")
		require.True(t, ok)
		assert.Equal(t, []string{"vertex"}, g2.Providers)

		_, ok = reg.Resolve("gemini-3.7-flash")
		assert.False(t, ok)
	})

	t.Run("FilterEndpoints enforces strict provider, region, and tag compliance", func(t *testing.T) {
		filtered, matched := reg.FilterEndpoints("gemini-3.7-flash:us", all)
		require.True(t, matched)
		assert.Equal(t, []*EndpointStatus{epVertexUSCentral, epVertexUSMulti}, filtered)

		// Unregistered model passes through untouched with matched=false.
		passthrough, matched := reg.FilterEndpoints("gpt-6.2-sol", all)
		assert.False(t, matched)
		assert.Equal(t, all, passthrough)
	})

	t.Run("AllowFallbacks=false fails closed when no compliant endpoint exists", func(t *testing.T) {
		filtered, matched := reg.FilterEndpoints("gemini-3.7-flash:us", []*EndpointStatus{epVertexEU, epOpenAIUS})
		require.True(t, matched)
		assert.Empty(t, filtered)
	})

	t.Run("AllowFallbacks=true falls back to non-exclusive endpoints only when no compliant endpoint exists", func(t *testing.T) {
		require.NoError(t, reg.Register(ResidencyGroup{
			Name:           "gemini-3.7-flash:ap",
			Model:          "gemini-3.7-flash",
			Providers:      []string{"vertex"},
			Regions:        []string{"asia-*"},
			AllowFallbacks: true,
		}))
		// No asia-* endpoint exists -> falls back to non-exclusive endpoints (excludes epVertexUSCentral).
		filtered, matched := reg.FilterEndpoints("gemini-3.7-flash:ap", []*EndpointStatus{epVertexUSCentral, epVertexEU, epOpenAIUS})
		require.True(t, matched)
		assert.Equal(t, []*EndpointStatus{epVertexEU, epOpenAIUS}, filtered)
	})

	t.Run("concurrent register/resolve/filter is race-free", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					if id%2 == 0 {
						_ = reg.Register(ResidencyGroup{
							Name:      "gemini-3.7-flash:eu",
							Model:     "gemini-3.7-flash",
							Providers: []string{"vertex"},
							Regions:   []string{"europe-*"},
							Tags:      []string{"eu-residency"},
						})
					} else {
						_, _ = reg.Resolve("gemini-3.7-flash:eu")
						_, _ = reg.FilterEndpoints("gemini-3.7-flash:eu", all)
						_ = reg.Snapshot()
						_ = reg.Len()
					}
				}
			}(i)
		}
		wg.Wait()
	})
}

func TestRouter_RouteRequest_TagsAndResidency(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{Strategy: StrategyLatency}, nil, logger)

	reg := NewResidencyRegistry(ResidencyGroup{
		Name:      "gemini-3.7-flash:us",
		Model:     "gemini-3.7-flash",
		Providers: []string{"vertex"},
		Regions:   []string{"us"},
		Tags:      []string{"us-residency"},
	})
	router.SetResidencyRegistry(reg)

	epFastEU := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "europe-west4"},
		Latency:  10 * time.Millisecond,
		Tags:     []string{"eu-residency"},
	}
	epSlowUSExclusive := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Latency:  90 * time.Millisecond,
		Tags:     []string{"us-residency", "exclusive"},
	}
	epMidUSGeneral := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		Latency:  50 * time.Millisecond,
		Tags:     []string{"us-residency"},
	}

	endpoints := []*EndpointStatus{epFastEU, epSlowUSExclusive, epMidUSGeneral}

	// 1. Residency group overrides latency and routes strictly to vertex/us/us-residency.
	selected, err := router.RouteRequest(context.Background(), endpoints, &openai.ChatCompletionRequest{
		Model: "gemini-3.7-flash:us",
	})
	require.NoError(t, err)
	assert.Equal(t, epSlowUSExclusive, selected)

	// 2. Residency group fails closed when no compliant endpoint exists.
	_, err = router.RouteRequest(context.Background(), []*EndpointStatus{epFastEU, epMidUSGeneral}, &openai.ChatCompletionRequest{
		Model: "gemini-3.7-flash:us",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "residency group")

	// 3. Explicit request tags via context filter endpoints.
	ctx := WithRequestTags(context.Background(), []string{"us-residency"})
	selected, err = router.RouteRequest(ctx, endpoints, &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"})
	require.NoError(t, err)
	assert.Equal(t, epMidUSGeneral, selected, "lowest latency among us-residency endpoints")

	// 4. Unmatched request tags fail closed.
	ctxNoMatch := WithRequestTags(context.Background(), []string{"hipaa-only"})
	_, err = router.RouteRequest(ctxNoMatch, endpoints, &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"})
	require.Error(t, err)

	// 5. Untagged non-residency request excludes exclusive endpoint even if it's the only one.
	_, err = router.RouteRequest(context.Background(), []*EndpointStatus{epSlowUSExclusive}, &openai.ChatCompletionRequest{
		Model: "gemini-3.7-flash",
	})
	require.Error(t, err)
}
