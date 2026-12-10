package routing

import (
	"context"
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

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/state"
)

type failingStateManager struct {
	state.Manager
}

func (f failingStateManager) LoadCache(ctx context.Context, key string) ([]byte, error) {
	return nil, errors.New("redis connection refused")
}

func (f failingStateManager) SaveCache(ctx context.Context, key string, value []byte, duration time.Duration) error {
	return errors.New("redis connection refused")
}

func TestExtractSessionID(t *testing.T) {
	t.Run("header priority: custom > X-Session-ID > X-Ogem-Session-ID > metadata > user", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Custom-Session", "custom-1")
		h.Set("X-Session-ID", "std-2")
		h.Set("X-Ogem-Session-ID", "ogem-3")
		meta := map[string]any{"session_id": "meta-4"}

		assert.Equal(t, "custom-1", ExtractSessionID(h, meta, "user-5", &SessionAffinityConfig{
			Header:         "X-Custom-Session",
			FallbackToUser: true,
		}))

		assert.Equal(t, "std-2", ExtractSessionID(h, meta, "user-5", &SessionAffinityConfig{
			FallbackToUser: true,
		}))

		h.Del("X-Session-ID")
		assert.Equal(t, "ogem-3", ExtractSessionID(h, meta, "user-5", nil))

		h.Del("X-Ogem-Session-ID")
		assert.Equal(t, "meta-4", ExtractSessionID(h, meta, "user-5", nil))

		// FallbackToUser disabled by default.
		assert.Equal(t, "", ExtractSessionID(nil, nil, "user-5", &SessionAffinityConfig{FallbackToUser: false}))
		assert.Equal(t, "", ExtractSessionID(nil, map[string]any{"session_id": 12345}, "user-5", nil))

		// FallbackToUser enabled.
		assert.Equal(t, "user-5", ExtractSessionID(nil, nil, "  user-5  ", &SessionAffinityConfig{FallbackToUser: true}))
	})

	t.Run("WithSessionID and SessionIDFromContext", func(t *testing.T) {
		assert.Equal(t, "", SessionIDFromContext(context.Background()))
		ctx := WithSessionID(context.Background(), "  sess-abc  ")
		assert.Equal(t, "sess-abc", SessionIDFromContext(ctx))

		blankCtx := WithSessionID(context.Background(), "   ")
		assert.Equal(t, "", SessionIDFromContext(blankCtx))
	})
}

func TestSessionAffinityRouter_PureHRW_CrossPodConsistencyAndMinimalFailover(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := &SessionAffinityConfig{Enabled: true}

	// Two independent pods with NO shared Redis/state.Manager.
	podA := NewSessionAffinityRouter(cfg, nil, logger)
	podB := NewSessionAffinityRouter(cfg, nil, logger)

	ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}, Latency: 50 * time.Millisecond}
	ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"}, Latency: 40 * time.Millisecond}
	ep3 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-west1"}, Latency: 60 * time.Millisecond}
	ep4 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "europe-west4"}, Latency: 30 * time.Millisecond}

	podAEndpoints := []*EndpointStatus{ep1, ep2, ep3, ep4}
	// Deliberately reversed/permuted slice order on Pod B.
	podBEndpoints := []*EndpointStatus{ep4, ep2, ep1, ep3}

	const totalSessions = 200
	primaryBySession := make(map[string]string, totalSessions)

	for i := 0; i < totalSessions; i++ {
		sid := fmt.Sprintf("session-%04d", i)
		selA, okA := podA.Select(context.Background(), podAEndpoints, "gemini-3.7-flash", sid)
		selB, okB := podB.Select(context.Background(), podBEndpoints, "gemini-3.7-flash", sid)
		require.True(t, okA)
		require.True(t, okB)
		assert.Equal(t, endpointStatusKey(selA), endpointStatusKey(selB), "pods without Redis must compute identical HRW primary")
		primaryBySession[sid] = endpointStatusKey(selA)
	}

	// Remove ep2 (simulate outage): sessions pinned to ep1/ep3/ep4 MUST NOT move!
	// Sessions pinned to ep2 MUST deterministically fail over to the same secondary on both pods.
	downKey := endpointStatusKey(ep2)
	remainingA := []*EndpointStatus{ep1, ep3, ep4}
	remainingB := []*EndpointStatus{ep4, ep3, ep1}

	movedUnrelated := 0
	failedOverCount := 0
	for i := 0; i < totalSessions; i++ {
		sid := fmt.Sprintf("session-%04d", i)
		selA, okA := podA.Select(context.Background(), remainingA, "gemini-3.7-flash", sid)
		selB, okB := podB.Select(context.Background(), remainingB, "gemini-3.7-flash", sid)
		require.True(t, okA)
		require.True(t, okB)
		assert.Equal(t, endpointStatusKey(selA), endpointStatusKey(selB), "failover target must match across pods")

		if primaryBySession[sid] == downKey {
			failedOverCount++
			assert.NotEqual(t, downKey, endpointStatusKey(selA))
		} else if endpointStatusKey(selA) != primaryBySession[sid] {
			movedUnrelated++
		}
	}

	assert.Equal(t, 0, movedUnrelated, "HRW must never reshuffle unrelated healthy sessions")
	assert.Greater(t, failedOverCount, 0, "expected some sessions to be pinned to downed endpoint")
}

func TestSessionAffinityRouter_WithStateManager_BindingAndFailover(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	sm, stop := state.NewMemoryManager(4 << 20)
	defer stop()

	cfg := &SessionAffinityConfig{
		Enabled: true,
		TTL:     15 * time.Minute,
	}
	podA := NewSessionAffinityRouter(cfg, sm, logger)
	podB := NewSessionAffinityRouter(cfg, sm, logger)

	ep1 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "anthropic", region: "us-east-1"}}
	ep2 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"}}
	ep3 := &EndpointStatus{Endpoint: &mockEndpoint{provider: "anthropic", region: "eu-west-1"}}

	sessionID := "secret-session-token-12345"
	model := "claude-sonnet-5-5"

	// 1. Pod A binds session to initial HRW winner from {ep1, ep2}.
	first, ok := podA.Select(context.Background(), []*EndpointStatus{ep1, ep2}, model, sessionID)
	require.True(t, ok)
	firstKey := endpointStatusKey(first)

	// Verify binding is stored under hashed key (never raw sessionID) with provider/region value.
	expectedKey := affinityCacheKey(model, sessionID)
	assert.True(t, strings.HasPrefix(expectedKey, "ogem:affinity:"))
	assert.NotContains(t, expectedKey, sessionID)

	raw, err := sm.LoadCache(context.Background(), expectedKey)
	require.NoError(t, err)
	assert.Equal(t, firstKey, string(raw))

	// 2. Even when a new endpoint ep3 joins, Pod B honors the state-backed sticky binding!
	stickyB, ok := podB.Select(context.Background(), []*EndpointStatus{ep1, ep2, ep3}, model, sessionID)
	require.True(t, ok)
	assert.Equal(t, firstKey, endpointStatusKey(stickyB))

	// 3. When the pinned endpoint goes down, Pod A fails over deterministically and updates state binding.
	var withoutPinned []*EndpointStatus
	for _, ep := range []*EndpointStatus{ep1, ep2, ep3} {
		if endpointStatusKey(ep) != firstKey {
			withoutPinned = append(withoutPinned, ep)
		}
	}
	failoverA, ok := podA.Select(context.Background(), withoutPinned, model, sessionID)
	require.True(t, ok)
	failoverKey := endpointStatusKey(failoverA)
	assert.NotEqual(t, firstKey, failoverKey)

	rawAfter, err := sm.LoadCache(context.Background(), expectedKey)
	require.NoError(t, err)
	assert.Equal(t, failoverKey, string(rawAfter))

	// 4. Failing state manager fails open cleanly to pure HRW.
	resilient := NewSessionAffinityRouter(cfg, failingStateManager{}, logger)
	epResilient, ok := resilient.Select(context.Background(), []*EndpointStatus{ep1, ep2}, model, sessionID)
	require.True(t, ok)
	assert.Equal(t, firstKey, endpointStatusKey(epResilient))
}

func TestSessionAffinityRouter_ModelAllowlistGlobs(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	aff := NewSessionAffinityRouter(&SessionAffinityConfig{
		Enabled: true,
		Models:  []string{"claude-*", "gemini-3.*"},
	}, nil, logger)

	ep := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}}

	sel, ok := aff.Select(context.Background(), []*EndpointStatus{ep}, "claude-sonnet-5-5", "sess-1")
	require.True(t, ok)
	assert.Equal(t, ep, sel)

	sel, ok = aff.Select(context.Background(), []*EndpointStatus{ep}, "gemini-3.7-flash", "sess-1")
	require.True(t, ok)
	assert.Equal(t, ep, sel)

	sel, ok = aff.Select(context.Background(), []*EndpointStatus{ep}, "gpt-6.2-sol", "sess-1")
	assert.False(t, ok)
	assert.Nil(t, sel)
}

func TestRouter_RouteRequest_SessionAffinityAndCircuitBreakerFailover(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	sm, stop := state.NewMemoryManager(4 << 20)
	defer stop()

	router := NewRouter(&RoutingConfig{
		Strategy: StrategyLatency,
		CircuitBreaker: &CircuitBreakerConfig{
			FailureThreshold: 2,
			SuccessThreshold: 1,
			Timeout:          30 * time.Second,
		},
		SessionAffinity: &SessionAffinityConfig{
			Enabled:        true,
			TTL:            10 * time.Minute,
			FallbackToUser: true,
		},
	}, nil, logger)
	router.SetStateManager(sm)

	epFast := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}, Latency: 10 * time.Millisecond}
	epMid := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-east4"}, Latency: 50 * time.Millisecond}
	epSlow := &EndpointStatus{Endpoint: &mockEndpoint{provider: "vertex", region: "us-west1"}, Latency: 150 * time.Millisecond}
	endpoints := []*EndpointStatus{epFast, epMid, epSlow}

	// Find a session ID whose HRW primary is NOT epFast so we prove affinity overrides latency routing.
	sessionID := ""
	for i := 0; i < 100; i++ {
		candidate := fmt.Sprintf("sticky-sess-%d", i)
		if endpointStatusKey(SelectHRW(endpoints, candidate)) != endpointStatusKey(epFast) {
			sessionID = candidate
			break
		}
	}
	require.NotEmpty(t, sessionID)

	ctx := WithSessionID(context.Background(), sessionID)
	req := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash"}

	// Repeated RouteRequest calls stick to the exact same HRW primary.
	pinned, err := router.RouteRequest(ctx, endpoints, req)
	require.NoError(t, err)
	assert.NotEqual(t, endpointStatusKey(epFast), endpointStatusKey(pinned))
	router.ReleaseConnection(pinned.Endpoint.Provider(), pinned.Endpoint.Region())

	for i := 0; i < 5; i++ {
		again, err := router.RouteRequest(ctx, endpoints, req)
		require.NoError(t, err)
		assert.Equal(t, endpointStatusKey(pinned), endpointStatusKey(again))
		router.ReleaseConnection(again.Endpoint.Provider(), again.Endpoint.Region())
	}

	// Direct SelectWithSessionAffinity matches the same pinned endpoint.
	direct, ok := router.SelectWithSessionAffinity(context.Background(), endpoints, req.Model, sessionID)
	require.True(t, ok)
	assert.Equal(t, endpointStatusKey(pinned), endpointStatusKey(direct))

	// Trip the circuit breaker on the pinned endpoint -> automatic deterministic failover!
	router.RecordRequestResult(pinned, 200*time.Millisecond, 0.001, false, "503")
	router.RecordRequestResult(pinned, 200*time.Millisecond, 0.001, false, "503")

	failover, err := router.RouteRequest(ctx, endpoints, req)
	require.NoError(t, err)
	assert.NotEqual(t, endpointStatusKey(pinned), endpointStatusKey(failover))
	router.ReleaseConnection(failover.Endpoint.Provider(), failover.Endpoint.Region())

	// FallbackToUser routes sticky using request.User when no context session ID is set.
	user := "user-sticky-42"
	userReq := &openai.ChatCompletionRequest{Model: "gemini-3.7-flash", User: &user}
	u1, err := router.RouteRequest(context.Background(), []*EndpointStatus{epFast, epMid}, userReq)
	require.NoError(t, err)
	u2, err := router.RouteRequest(context.Background(), []*EndpointStatus{epFast, epMid}, userReq)
	require.NoError(t, err)
	assert.Equal(t, endpointStatusKey(u1), endpointStatusKey(u2))

	// Concurrent affinity routing under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			gCtx := WithSessionID(context.Background(), fmt.Sprintf("concurrent-%d", id))
			for j := 0; j < 25; j++ {
				ep, err := router.RouteRequest(gCtx, []*EndpointStatus{epFast, epMid}, req)
				assert.NoError(t, err)
				if ep != nil {
					router.ReleaseConnection(ep.Endpoint.Provider(), ep.Endpoint.Region())
				}
			}
		}(g)
	}
	wg.Wait()
}
