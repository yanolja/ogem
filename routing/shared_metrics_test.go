package routing

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/state"
)

type spyStateManager struct {
	state.Manager
	loads atomic.Int64
	saves atomic.Int64
}

func (s *spyStateManager) LoadCache(ctx context.Context, key string) ([]byte, error) {
	s.loads.Add(1)
	return s.Manager.LoadCache(ctx, key)
}

func (s *spyStateManager) SaveCache(ctx context.Context, key string, value []byte, duration time.Duration) error {
	s.saves.Add(1)
	return s.Manager.SaveCache(ctx, key, value, duration)
}

func TestSharedMetrics_CompactBoundedJSONAndCrossPodRoutingConvergence(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mem, stop := state.NewMemoryManager(4 << 20)
	defer stop()
	spy := &spyStateManager{Manager: mem}

	cfg := &RoutingConfig{
		Strategy: StrategyLatency,
		SharedMetrics: &SharedMetricsConfig{
			Enabled:      true,
			SyncInterval: 5 * time.Second,
			TTL:          5 * time.Minute,
		},
	}

	podA := NewRouter(cfg, nil, logger)
	podA.SetPodID("pod-alpha")
	podA.SetStateManager(spy)

	podB := NewRouter(cfg, nil, logger)
	podB.SetPodID("pod-beta")
	podB.SetStateManager(spy)

	epUSCentral := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"},
		Latency:  100 * time.Millisecond, // Static initial ping identical on both legs
	}
	epUSEast := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"},
		Latency:  100 * time.Millisecond,
	}

	// Pod A observes real traffic: us-central1 is fast (30ms), us-east4 is slow (400ms).
	for i := 0; i < 15; i++ {
		podA.RecordRequestResult(epUSCentral, 30*time.Millisecond, 0.001, true, "")
		podA.RecordRequestResult(epUSEast, 400*time.Millisecond, 0.001, true, "")
	}

	// Deterministic synchronous sync on Pod A publishes compact JSON (~170-200 bytes) per endpoint.
	require.NoError(t, podA.SyncSharedMetrics(context.Background()))

	rawCentral, err := mem.LoadCache(context.Background(), "ogem:routing:metrics:vertex/us-central1")
	require.NoError(t, err)
	require.NotEmpty(t, rawCentral)
	assert.LessOrEqual(t, len(rawCentral), 256, "shared endpoint payload must stay compact and bounded")

	var decoded SharedEndpointMetrics
	require.NoError(t, json.Unmarshal(rawCentral, &decoded))
	assert.Equal(t, "pod-alpha", decoded.PodID)
	assert.Equal(t, int64(15), decoded.SampleCount)
	assert.Equal(t, int64(30*time.Millisecond), decoded.EMALatencyNS)
	assert.Equal(t, int64(30*time.Millisecond), decoded.P50NS)
	assert.Equal(t, int64(30*time.Millisecond), decoded.P95NS)
	assert.InDelta(t, 1.0, decoded.SuccessRate, 1e-6)
	assert.False(t, decoded.UpdatedAt.IsZero())

	// Fresh Pod B has zero local requests, pulls Pod A's shared metrics, and converges.
	require.NoError(t, podB.SyncSharedMetrics(context.Background()))

	bCentral := podB.GetEndpointMetrics(epUSCentral)
	bEast := podB.GetEndpointMetrics(epUSEast)
	require.NotNil(t, bCentral)
	require.NotNil(t, bEast)
	assert.Equal(t, 30*time.Millisecond, bCentral.RecentLatency)
	assert.Equal(t, 400*time.Millisecond, bEast.RecentLatency)
	assert.Equal(t, 30*time.Millisecond, bCentral.P50Latency())
	assert.Equal(t, 400*time.Millisecond, bEast.P95Latency())

	// Verify RouteRequest hot path NEVER blocks on Redis/state I/O!
	loadsBefore := spy.loads.Load()
	savesBefore := spy.saves.Load()

	req := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"}
	for i := 0; i < 20; i++ {
		// Put slow leg first to verify routing actually picks fast leg via synced EWMA.
		selected, err := podB.RouteRequest(context.Background(), []*EndpointStatus{epUSEast, epUSCentral}, req)
		require.NoError(t, err)
		assert.Equal(t, "us-central1", selected.Endpoint.Region())
		podB.ReleaseConnection(selected.Endpoint.Provider(), selected.Endpoint.Region())
	}

	assert.Equal(t, loadsBefore, spy.loads.Load(), "RouteRequest hot path must perform zero Redis reads")
	assert.Equal(t, savesBefore, spy.saves.Load(), "RouteRequest hot path must perform zero Redis writes")
}

func TestSharedMetrics_SampleCountWeightedMergeAndIdempotency(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mem, stop := state.NewMemoryManager(4 << 20)
	defer stop()

	cfg := &RoutingConfig{
		Strategy: StrategyLatency,
		SharedMetrics: &SharedMetricsConfig{
			Enabled: true,
		},
	}

	podA := NewRouter(cfg, nil, logger)
	podA.SetPodID("pod-a")
	podA.SetStateManager(mem)

	podB := NewRouter(cfg, nil, logger)
	podB.SetPodID("pod-b")
	podB.SetStateManager(mem)

	ep := &EndpointStatus{Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"}}

	// Pod A records 10 samples at 100ms (100% success).
	for i := 0; i < 10; i++ {
		podA.RecordRequestResult(ep, 100*time.Millisecond, 0.001, true, "")
	}
	// Pod B records 30 samples at 300ms (all successful).
	for i := 0; i < 30; i++ {
		podB.RecordRequestResult(ep, 300*time.Millisecond, 0.001, true, "")
	}

	// Pod B publishes 30 samples @ 300ms.
	require.NoError(t, podB.SyncSharedMetrics(context.Background()))

	// Pod A pulls Pod B's 30 samples and merges with its own 10 samples:
	// alpha = 30 / (10 + 30) = 0.75 -> 100ms*0.25 + 300ms*0.75 = 250ms.
	require.NoError(t, podA.SyncSharedMetrics(context.Background()))
	mergedA := podA.GetEndpointMetrics(ep)
	require.NotNil(t, mergedA)
	assert.InDelta(t, float64(250*time.Millisecond), float64(mergedA.RecentLatency), float64(2*time.Millisecond))

	// Calling SyncSharedMetrics repeatedly with no new remote data must be idempotent (no double-merge).
	beforeRepeat := mergedA.RecentLatency
	require.NoError(t, podA.SyncSharedMetrics(context.Background()))
	require.NoError(t, podA.SyncSharedMetrics(context.Background()))
	afterRepeat := podA.GetEndpointMetrics(ep).RecentLatency
	assert.Equal(t, beforeRepeat, afterRepeat)
}

func TestSharedMetrics_BackgroundSyncAndCleanClose(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	mem, stop := state.NewMemoryManager(4 << 20)
	defer stop()

	cfg := &RoutingConfig{
		Strategy: StrategyLatency,
		SharedMetrics: &SharedMetricsConfig{
			Enabled:      true,
			SyncInterval: 15 * time.Millisecond,
			TTL:          1 * time.Minute,
		},
	}

	podA := NewRouter(cfg, nil, logger)
	podA.SetStateManager(mem)
	podB := NewRouter(cfg, nil, logger)
	podB.SetStateManager(mem)

	ep := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}}
	podA.RecordRequestResult(ep, 45*time.Millisecond, 0.001, true, "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start twice to verify idempotency.
	podA.StartSharedMetricsSync(ctx)
	podA.StartSharedMetricsSync(ctx)
	podB.StartSharedMetricsSync(ctx)

	require.Eventually(t, func() bool {
		m := podB.GetEndpointMetrics(ep)
		return m != nil && m.RecentLatency == 45*time.Millisecond
	}, 1*time.Second, 10*time.Millisecond, "background sync should propagate metrics between pods")

	// Concurrent RouteRequest + Close must be completely race-free and idempotent.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, _ = podB.RouteRequest(context.Background(), []*EndpointStatus{ep}, &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"})
		}
	}()

	require.NoError(t, podA.Close())
	require.NoError(t, podA.Close())
	cancel()
	require.NoError(t, podB.Close())
	wg.Wait()
}
