package routing

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/openai"
)

func TestRouter_StrategyFillFirst(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	tracker := NewModelCooldownTracker(CooldownConfig{BaseDuration: 30 * time.Second}, nil)

	router := NewRouter(&RoutingConfig{
		Strategy: StrategyFillFirst,
	}, nil, logger)
	router.SetCooldownTracker(tracker)

	assert.True(t, IsValidStrategy(StrategyFillFirst))

	epLowPrio := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "anthropic", region: "eu-west-1"},
		Priority: 20,
	}
	epTopPrio := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "anthropic", region: "us-east-1"},
		Priority: 10,
	}
	epSecondPrio := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
		Priority: 10, // same priority as epTopPrio, higher index -> second choice
	}
	endpoints := []*EndpointStatus{epLowPrio, epTopPrio, epSecondPrio}

	ctx := context.Background()
	reqOpus := &openai.ChatCompletionRequest{Model: "claude-opus-4-6"}
	reqSonnet := &openai.ChatCompletionRequest{Model: "claude-sonnet-4-6"}

	// Sticks strictly to highest-priority / lowest-index healthy endpoint (epTopPrio).
	for i := 0; i < 5; i++ {
		got, err := router.RouteRequest(ctx, endpoints, reqOpus)
		require.NoError(t, err)
		assert.Equal(t, endpointStatusKey(epTopPrio), endpointStatusKey(got))
		router.ReleaseConnection(got.Endpoint.Provider(), got.Endpoint.Region())
	}

	// Cool down claude-opus-4-6 on epTopPrio -> opus advances to epSecondPrio,
	// while claude-sonnet-4-6 STILL sticks to epTopPrio!
	tracker.RecordModelFailure(ctx, "anthropic", "us-east-1", "claude-opus-4-6", 30*time.Second, "429")

	gotOpus, err := router.RouteRequest(ctx, endpoints, reqOpus)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(epSecondPrio), endpointStatusKey(gotOpus))
	router.ReleaseConnection(gotOpus.Endpoint.Provider(), gotOpus.Endpoint.Region())

	gotSonnet, err := router.RouteRequest(ctx, endpoints, reqSonnet)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(epTopPrio), endpointStatusKey(gotSonnet))
	router.ReleaseConnection(gotSonnet.Endpoint.Provider(), gotSonnet.Endpoint.Region())

	// Cool down epSecondPrio too -> opus advances to epLowPrio.
	tracker.RecordModelFailure(ctx, "anthropic", "us-west-2", "claude-opus-4-6", 30*time.Second, "429")
	gotOpus2, err := router.RouteRequest(ctx, endpoints, reqOpus)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(epLowPrio), endpointStatusKey(gotOpus2))
	router.ReleaseConnection(gotOpus2.Endpoint.Provider(), gotOpus2.Endpoint.Region())
}

func TestRouter_StrategyUsageBased_LocalAndSharedHook(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy: StrategyUsageBased,
	}, nil, logger)

	assert.True(t, IsValidStrategy(StrategyUsageBased))

	epA := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		RPMLimit: 100,
		TPMLimit: 100000,
	}
	epB := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-west-2"},
		ModelStatus: &ogem.SupportedModel{
			Name:                 "gpt-5.4",
			MaxRequestsPerMinute: 100,
			MaxTokensPerMinute:   100000,
		},
	}
	endpoints := []*EndpointStatus{epA, epB}
	req := &openai.ChatCompletionRequest{Model: "gpt-5.4"}
	ctx := context.Background()

	// Drive local TPM utilization high on epA (80k / 100k = 80%) vs low on epB (10k / 100k = 10%).
	router.RecordTokenUsage("openai", "us-east-1", 80000)
	router.RecordTokenUsage("openai", "us-west-2", 10000)

	sel, err := router.RouteRequest(ctx, endpoints, req)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(epB), endpointStatusKey(sel))
	router.ReleaseConnection(sel.Endpoint.Provider(), sel.Endpoint.Region())

	// Shared Valkey usage hook reports epB is saturated across other pods (95 RPM / 100 = 95%) -> routes to epA (80%).
	router.SetSharedUsageHook(func(_ context.Context, prov, reg, _ string) (UsageSnapshot, bool) {
		if prov == "openai" && reg == "us-west-2" {
			return UsageSnapshot{CurrentRPM: 95, CurrentTPM: 95000}, true
		}
		return UsageSnapshot{}, false
	})

	sel2, err := router.RouteRequest(ctx, endpoints, req)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(epA), endpointStatusKey(sel2))
	router.ReleaseConnection(sel2.Endpoint.Provider(), sel2.Endpoint.Region())
}

func TestCodingAgentAffinity_HeadersPrefixCompactionRebindAndSubagent(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	strPtr := func(s string) *string { return &s }

	t.Run("extracts prompt_cache_key, x-claude-session-id, anthropic-session-id, and prefix hash", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Claude-Session-ID", "claude-sess-1")
		assert.Equal(t, "claude-sess-1", ExtractSessionID(h, nil, "", nil))

		h2 := http.Header{}
		h2.Set("Anthropic-Session-ID", "anth-sess-2")
		assert.Equal(t, "anth-sess-2", ExtractSessionID(h2, nil, "", nil))

		req := &openai.ChatCompletionRequest{
			Model:          "gpt-5.4",
			PromptCacheKey: strPtr("repo-cache-key-42"),
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: strPtr("You are a coding assistant.")}},
				{Role: "user", Content: &openai.MessageContent{String: strPtr("Fix bug #1")}},
			},
		}
		assert.Equal(t, "pck:repo-cache-key-42", ExtractAffinityKey(nil, req, nil, nil))

		// Without explicit header or prompt_cache_key, extracts compaction-resilient prefix hash.
		req.PromptCacheKey = nil
		prefixKey := ExtractAffinityKey(nil, req, nil, nil)
		assert.Contains(t, prefixKey, "lcp:")

		// Simulated conversation compaction: system prompt stays intact, middle turns replaced by summary.
		compactedReq := &openai.ChatCompletionRequest{
			Model: "gpt-5.4",
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: strPtr("You are a coding assistant.")}},
				{Role: "user", Content: &openai.MessageContent{String: strPtr("[Summary of prior 30 turns] Continue implementing tests.")}},
			},
		}
		assert.Equal(t, prefixKey, ExtractAffinityKey(nil, compactedReq, nil, nil),
			"message-prefix hash must survive conversation compaction when system prompt stays stable")
	})

	t.Run("SelectByMessages survives conversation compaction via LCP fallback", func(t *testing.T) {
		aff := NewSessionAffinityRouter(&SessionAffinityConfig{
			Enabled:          true,
			EnablePrefixHash: true,
		}, nil, logger)

		ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-east-1"}}
		ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-west-2"}}
		ep3 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "eu-west-1"}}
		endpoints := []*EndpointStatus{ep1, ep2, ep3}

		turn1 := []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: strPtr("System instructions for ogem repo")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Refactor router.go")}},
		}
		epTurn1, ok := aff.SelectByMessages(context.Background(), endpoints, "claude-opus-4-6", turn1)
		require.True(t, ok)

		// Turn 5 after compaction: middle turns summarized, new user prompt appended.
		compactedTurn := []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: strPtr("System instructions for ogem repo")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Compacted summary...")}},
			{Role: "assistant", Content: &openai.MessageContent{String: strPtr("Understood.")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Run tests now.")}},
		}
		epCompacted, ok := aff.SelectByMessages(context.Background(), endpoints, "claude-opus-4-6", compactedTurn)
		require.True(t, ok)
		assert.Equal(t, endpointStatusKey(epTurn1), endpointStatusKey(epCompacted))
	})

	t.Run("PinSubagent inherits parent coding-agent endpoint", func(t *testing.T) {
		aff := NewSessionAffinityRouter(&SessionAffinityConfig{Enabled: true}, nil, logger)
		ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-east-1"}}
		ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-west-2"}}
		ep3 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "eu-west-1"}}
		endpoints := []*EndpointStatus{ep1, ep2, ep3}

		parentKey := "parent-coding-agent-001"
		childKey := "subagent-researcher-999"
		grandChildKey := "subagent-leaf-777"

		parentEp, ok := aff.Select(context.Background(), endpoints, "claude-opus-4-6", parentKey)
		require.True(t, ok)

		aff.PinSubagent(parentKey, childKey)
		aff.PinSubagent(childKey, grandChildKey)

		childEp, ok := aff.Select(context.Background(), endpoints, "claude-opus-4-6", childKey)
		require.True(t, ok)
		assert.Equal(t, endpointStatusKey(parentEp), endpointStatusKey(childEp))

		grandChildEp, ok := aff.Select(context.Background(), endpoints, "claude-opus-4-6", grandChildKey)
		require.True(t, ok)
		assert.Equal(t, endpointStatusKey(parentEp), endpointStatusKey(grandChildEp))
	})

	t.Run("RebindOn policies never, quota, and error", func(t *testing.T) {
		ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-east-1"}}
		ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "claude", region: "us-west-2"}}
		endpoints := []*EndpointStatus{ep1, ep2}

		// RebindNever refuses all rebinds.
		neverAff := NewSessionAffinityRouter(&SessionAffinityConfig{Enabled: true, RebindOn: RebindNever}, nil, logger)
		assert.False(t, neverAff.ShouldRebind(ErrorClassRateLimit))
		assert.False(t, neverAff.ShouldRebind(ErrorClassQuota))
		assert.False(t, neverAff.ShouldRebind(ErrorClassUnknown))
		_, rebound := neverAff.Rebind(context.Background(), endpoints, "claude-opus-4-6", "s1", endpointStatusKey(ep1), ErrorClassQuota)
		assert.False(t, rebound)

		// RebindQuota rebinds on quota/rate-limit/overload, NOT on generic 500/auth/request-scoped.
		quotaAff := NewSessionAffinityRouter(&SessionAffinityConfig{Enabled: true, RebindOn: RebindQuota}, nil, logger)
		assert.True(t, quotaAff.ShouldRebind(ErrorClassQuota))
		assert.True(t, quotaAff.ShouldRebind(ErrorClassRateLimit))
		assert.True(t, quotaAff.ShouldRebind(ErrorClassOverload))
		assert.False(t, quotaAff.ShouldRebind(ErrorClassAuth))
		assert.False(t, quotaAff.ShouldRebind(ErrorClassRequestScoped))

		nextEp, rebound := quotaAff.Rebind(context.Background(), endpoints, "claude-opus-4-6", "s2", endpointStatusKey(ep1), ErrorClassRateLimit)
		require.True(t, rebound)
		assert.Equal(t, endpointStatusKey(ep2), endpointStatusKey(nextEp))

		// RebindError (default) rebinds on endpoint failures, NOT on request-scoped / context / content policy errors.
		errAff := NewSessionAffinityRouter(&SessionAffinityConfig{Enabled: true}, nil, logger)
		assert.Equal(t, RebindError, errAff.Config().RebindOn)
		assert.True(t, errAff.ShouldRebind(ErrorClassRateLimit))
		assert.True(t, errAff.ShouldRebind(ErrorClassAuth))
		assert.True(t, errAff.ShouldRebind(ErrorClassUnknown))
		assert.False(t, errAff.ShouldRebind(ErrorClassRequestScoped))
		assert.False(t, errAff.ShouldRebind(ErrorClassContextWindow))
		assert.False(t, errAff.ShouldRebind(ErrorClassContentPolicy))
	})
}
