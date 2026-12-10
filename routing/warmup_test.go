package routing

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/openai"
)

func TestWarmup_DeterministicExplorationProbesStaleLegs(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy: StrategyLatency,
		Warmup: &WarmupConfig{
			Enabled:         true,
			StaleAfter:      5 * time.Minute,
			ExplorationRate: 0.10, // deterministic 1 in 10 requests
		},
	}, nil, logger)

	epFast := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Latency:  20 * time.Millisecond,
	}
	epCold := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"},
		Latency:  250 * time.Millisecond,
	}

	// Mark epFast freshly used; leave epCold never used (LastUsed.IsZero()).
	router.RecordRequestResult(epFast, 20*time.Millisecond, 0.001, true, "")
	assert.False(t, router.GetEndpointMetrics(epFast).LastUsed.IsZero())

	endpoints := []*EndpointStatus{epFast, epCold}
	req := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"}

	counts := map[string]int{}
	for i := 0; i < 100; i++ {
		selected, err := router.RouteRequest(context.Background(), endpoints, req)
		require.NoError(t, err)
		counts[selected.Endpoint.Region()]++
		router.ReleaseConnection(selected.Endpoint.Provider(), selected.Endpoint.Region())
	}

	assert.Equal(t, 90, counts["us-central1"])
	assert.Equal(t, 10, counts["us-east4"], "expected deterministic 10%% warmup probe traffic to cold leg")
}

func TestWarmup_DefaultExplorationRateAndRecoveredRegionPromotion(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy: StrategyLatency,
		Warmup: &WarmupConfig{
			Enabled: true, // defaults: StaleAfter=5m, ExplorationRate=0.05 (1 in 20)
		},
	}, nil, logger)

	epPrimary := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Latency:  100 * time.Millisecond,
	}
	epRecovered := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"},
		Latency:  500 * time.Millisecond,
	}

	// Primary is fresh @ 100ms; epRecovered had an old 500ms latency 10 minutes ago (stale!).
	router.RecordRequestResult(epPrimary, 100*time.Millisecond, 0.001, true, "")
	router.RecordRequestResult(epRecovered, 500*time.Millisecond, 0.001, true, "")
	router.mutex.Lock()
	mRec := router.endpointMetrics[router.getEndpointKey(epRecovered)]
	mRec.mutex.Lock()
	mRec.LastUsed = time.Now().Add(-10 * time.Minute)
	mRec.lastUpdated = time.Now().Add(-10 * time.Minute)
	mRec.mutex.Unlock()
	router.mutex.Unlock()

	endpoints := []*EndpointStatus{epPrimary, epRecovered}
	req := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"}

	// StaleEndpoints reports epRecovered as stale and excludes fresh epPrimary.
	stale := router.StaleEndpoints(endpoints)
	require.Len(t, stale, 1)
	assert.Equal(t, epRecovered, stale[0])

	// First 19 requests route to epPrimary; 20th request deterministically probes stale epRecovered.
	probed := false
	for i := 1; i <= 20; i++ {
		selected, err := router.RouteRequest(context.Background(), endpoints, req)
		require.NoError(t, err)
		if selected == epRecovered {
			assert.Equal(t, 20, i, "default 5%% exploration should probe on 20th request")
			probed = true
			// Probe reveals epRecovered is now super fast (15ms)!
			router.RecordRequestResult(epRecovered, 15*time.Millisecond, 0.001, true, "")
		} else {
			router.RecordRequestResult(epPrimary, 100*time.Millisecond, 0.001, true, "")
		}
	}
	require.True(t, probed)

	// Neither endpoint is stale anymore.
	assert.Empty(t, router.StaleEndpoints(endpoints))

	// Subsequent requests now route directly to the recovered faster region!
	next, err := router.RouteRequest(context.Background(), endpoints, req)
	require.NoError(t, err)
	assert.Equal(t, epRecovered, next)
}

func TestWarmup_StaleEndpointsExcludesOpenCircuitAndRotatesAcrossMultipleStaleLegs(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy:          StrategyPerformanceBased,
		LatencyWeight:     0.5,
		SuccessRateWeight: 0.5,
		CircuitBreaker: &CircuitBreakerConfig{
			FailureThreshold: 2,
			SuccessThreshold: 1,
			Timeout:          1 * time.Minute,
		},
		Warmup: &WarmupConfig{
			Enabled:         true,
			StaleAfter:      5 * time.Minute,
			ExplorationRate: 0.50, // every 2nd request
		},
	}, nil, logger)

	epPrimary := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}, Latency: 20 * time.Millisecond}
	epCold1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"}, Latency: 200 * time.Millisecond}
	epCold2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-west1"}, Latency: 250 * time.Millisecond}
	epOpenCB := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "europe-west4"}, Latency: 300 * time.Millisecond}

	router.RecordRequestResult(epPrimary, 20*time.Millisecond, 0.001, true, "")

	// Open circuit on epOpenCB and make its LastUsed stale -> must still be excluded from StaleEndpoints!
	router.RecordRequestResult(epOpenCB, 300*time.Millisecond, 0.001, false, "500")
	router.RecordRequestResult(epOpenCB, 300*time.Millisecond, 0.001, false, "500")
	router.mutex.Lock()
	mOpen := router.endpointMetrics[router.getEndpointKey(epOpenCB)]
	mOpen.mutex.Lock()
	mOpen.LastUsed = time.Now().Add(-10 * time.Minute)
	mOpen.mutex.Unlock()
	router.mutex.Unlock()

	endpoints := []*EndpointStatus{epPrimary, epCold1, epCold2, epOpenCB}
	stale := router.StaleEndpoints(endpoints)
	assert.Equal(t, []*EndpointStatus{epCold1, epCold2}, stale)

	// Performance-based routing should probe both epCold1 and epCold2 in rotation without hitting epOpenCB.
	req := &openai.ChatCompletionRequest{
		Model: "gemini-3.7-flash",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}},
		},
	}

	seen := map[string]int{}
	for i := 0; i < 8; i++ {
		sel, err := router.RouteRequest(context.Background(), endpoints, req)
		require.NoError(t, err)
		seen[sel.Endpoint.Region()]++
		router.ReleaseConnection(sel.Endpoint.Provider(), sel.Endpoint.Region())
	}
	assert.Equal(t, 0, seen["europe-west4"], "open-circuit endpoint must never receive warmup probes")
	assert.Equal(t, 2, seen["us-east4"])
	assert.Equal(t, 2, seen["us-west1"])
	assert.Equal(t, 4, seen["us-central1"])
}

func TestWarmup_DoesNotOverrideSessionAffinity(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy: StrategyLatency,
		SessionAffinity: &SessionAffinityConfig{
			Enabled: true,
		},
		Warmup: &WarmupConfig{
			Enabled:         true,
			StaleAfter:      5 * time.Minute,
			ExplorationRate: 1.0, // 100% probe if warmup were allowed to override affinity
		},
	}, nil, logger)

	ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}, Latency: 20 * time.Millisecond}
	ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"}, Latency: 200 * time.Millisecond}
	endpoints := []*EndpointStatus{ep1, ep2}

	ctx := WithSessionID(context.Background(), "sticky-session-xyz")
	req := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"}

	expected, err := router.RouteRequest(ctx, endpoints, req)
	require.NoError(t, err)
	router.ReleaseConnection(expected.Endpoint.Provider(), expected.Endpoint.Region())

	for i := 0; i < 10; i++ {
		got, err := router.RouteRequest(ctx, endpoints, req)
		require.NoError(t, err)
		assert.Equal(t, expected, got, "warmup must never break session affinity stickiness")
		router.ReleaseConnection(got.Endpoint.Provider(), got.Endpoint.Region())
	}
}

func TestWarmup_ConcurrentRouteRequestRaceFree(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy: StrategyLatency,
		Warmup: &WarmupConfig{
			Enabled:         true,
			StaleAfter:      5 * time.Minute,
			ExplorationRate: 0.20,
		},
	}, nil, logger)

	ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"}, Latency: 20 * time.Millisecond}
	ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "openai", region: "us-west-2"}, Latency: 120 * time.Millisecond}
	router.RecordRequestResult(ep1, 20*time.Millisecond, 0.001, true, "")

	req := &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				ep, err := router.RouteRequest(context.Background(), []*EndpointStatus{ep1, ep2}, req)
				assert.NoError(t, err)
				if ep != nil {
					router.ReleaseConnection(ep.Endpoint.Provider(), ep.Endpoint.Region())
				}
				_ = router.StaleEndpoints([]*EndpointStatus{ep1, ep2})
			}
		}()
	}
	wg.Wait()
}
