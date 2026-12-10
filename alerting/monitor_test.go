package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/state"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type failingStateManager struct {
	saveKeys []string
	loadKeys []string
	mu       sync.Mutex
	failErr  error
}

func (f *failingStateManager) Allow(_ context.Context, _, _, _ string, _ time.Duration) (bool, time.Duration, error) {
	return true, 0, nil
}
func (f *failingStateManager) Disable(_ context.Context, _, _, _ string, _ time.Duration) error {
	return nil
}
func (f *failingStateManager) SaveCache(_ context.Context, key string, _ []byte, _ time.Duration) error {
	f.mu.Lock()
	f.saveKeys = append(f.saveKeys, key)
	f.mu.Unlock()
	return f.failErr
}
func (f *failingStateManager) LoadCache(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	f.loadKeys = append(f.loadKeys, key)
	f.mu.Unlock()
	return nil, f.failErr
}

func TestIsCreditExhaustion(t *testing.T) {
	assert.True(t, IsCreditExhaustion(http.StatusPaymentRequired, ""))
	assert.True(t, IsCreditExhaustion(http.StatusTooManyRequests, "Error: insufficient_quota for organization"))
	assert.True(t, IsCreditExhaustion(http.StatusBadRequest, "Your credit balance is too low to access the Anthropic API."))
	assert.True(t, IsCreditExhaustion(http.StatusForbidden, "Account is OUT OF CREDITS"))
	assert.True(t, IsCreditExhaustion(http.StatusTooManyRequests, "Billing hard limit has been reached"))
	assert.True(t, IsCreditExhaustion(http.StatusTooManyRequests, "You exceeded your current quota, please check your plan"))
	assert.True(t, IsCreditExhaustion(http.StatusBadRequest, "Payment Required to continue"))

	assert.False(t, IsCreditExhaustion(http.StatusTooManyRequests, "Rate limit reached for requests per min"))
	assert.False(t, IsCreditExhaustion(http.StatusBadRequest, "invalid_request_error: missing messages"))
	assert.False(t, IsCreditExhaustion(http.StatusInternalServerError, "upstream overloaded"))
}

func TestConfigYAMLDefaultsSSRFAndSecretRedaction(t *testing.T) {
	// 1. YAML defaults: Burst4xx.Enabled and CreditExhaustion default to true.
	var cfg Config
	err := yaml.Unmarshal([]byte(`
enabled: true
webhook_url: https://hooks.slack.com/services/T00/B00/XXX
quiet_period: 10m
`), &cfg)
	require.NoError(t, err)
	assert.True(t, cfg.Enabled)
	assert.True(t, cfg.Burst4xx.Enabled)
	assert.True(t, cfg.CreditExhaustion)
	assert.Equal(t, 10*time.Minute, cfg.QuietPeriod)

	// Explicit YAML false overrides defaults.
	var cfgOverride Config
	err = yaml.Unmarshal([]byte(`
enabled: true
webhook_url: https://hooks.slack.com/services/T00/B00/XXX
burst_4xx:
  enabled: false
credit_exhaustion: false
failure_episode:
  enabled: true
  p95_latency_threshold: 15s
`), &cfgOverride)
	require.NoError(t, err)
	assert.False(t, cfgOverride.Burst4xx.Enabled)
	assert.False(t, cfgOverride.CreditExhaustion)
	assert.True(t, cfgOverride.FailureEpisode.Enabled)
	assert.Equal(t, 15*time.Second, cfgOverride.FailureEpisode.P95LatencyThreshold)

	// 2. BalanceCheckConfig.APIKey is redacted in JSON and YAML.
	bc := BalanceCheckConfig{ //nolint:gosec // synthetic test fixture key
		Name:          "openrouter",
		URL:           "https://openrouter.ai/api/v1/auth/key",
		APIKey:        "sk-or-v1-super-secret",
		MinBalanceUSD: 10,
	}
	jBytes, err := json.Marshal(bc)
	require.NoError(t, err)
	assert.NotContains(t, string(jBytes), "sk-or-v1-super-secret")
	yBytes, err := yaml.Marshal(bc)
	require.NoError(t, err)
	assert.NotContains(t, string(yBytes), "sk-or-v1-super-secret")

	// 3. SSRF enforcement on WebhookURL and BalanceChecks.
	for _, blocked := range []string{
		"http://127.0.0.1/hook",
		"http://localhost:8080/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/",
		"ftp://hooks.slack.com/x",
		"https://user:pass@hooks.slack.com/x",
	} {
		_, err := NewMonitor(Config{
			Enabled:              true,
			WebhookURL:           blocked,
			AllowPrivateNetworks: false,
		}, nil, nil)
		require.Error(t, err, "expected SSRF block for webhook_url=%q", blocked)
		assert.ErrorIs(t, err, guardrails.ErrBlockedURL)
	}

	_, err = NewMonitor(Config{
		Enabled: true,
		BalanceChecks: []BalanceCheckConfig{
			{Name: "local", URL: "http://127.0.0.1:8080/balance", MinBalanceUSD: 5, AllowPrivateNetworks: false},
		},
	}, nil, nil)
	require.ErrorIs(t, err, guardrails.ErrBlockedURL)

	// 4. Transport Proxy policy: nil when !AllowPrivateNetworks, ProxyFromEnvironment when AllowPrivateNetworks.
	pubMon, err := NewMonitor(Config{
		Enabled:              true,
		WebhookURL:           "https://hooks.slack.com/services/T00/B00/XXX",
		AllowPrivateNetworks: false,
	}, nil, nil)
	require.NoError(t, err)
	defer func() { _ = pubMon.Close(context.Background()) }()
	assert.Nil(t, pubMon.ownedTransport.Proxy)

	privMon, err := NewMonitor(Config{
		Enabled:              true,
		WebhookURL:           "http://127.0.0.1:9999/hook",
		AllowPrivateNetworks: true,
	}, nil, nil)
	require.NoError(t, err)
	defer func() { _ = privMon.Close(context.Background()) }()
	assert.NotNil(t, privMon.ownedTransport.Proxy)

	// 5. Invalid format, header injection, and invalid thresholds rejected.
	_, err = NewMonitor(Config{Enabled: true, WebhookFormat: "xml"}, nil, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = NewMonitor(Config{
		Enabled:        true,
		WebhookHeaders: map[string]string{"X-Test": "bad\r\nInject: 1"},
	}, nil, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = NewMonitor(Config{
		Enabled:        true,
		FailureEpisode: FailureEpisodeConfig{Enabled: true, FailureRateThreshold: 1.5},
	}, nil, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	// 6. Disabled and nil monitor are safe no-ops.
	disabled, err := NewMonitor(Config{Enabled: false}, nil, nil)
	require.NoError(t, err)
	assert.False(t, disabled.Enabled())
	disabled.ObserveUpstreamFailure(context.Background(), "openai", "gpt-4o", "/v1/chat", 402, "out of credits", "c1")
	disabled.ObserveUpstreamSuccess(context.Background(), "openai", "gpt-4o", "/v1/chat", time.Second)
	assert.NoError(t, disabled.CheckBalances(context.Background()))
	disabled.StartBalanceLoop(context.Background())
	assert.False(t, disabled.Status().Enabled)
	assert.NoError(t, disabled.Close(context.Background()))

	var nilMon *Monitor
	assert.False(t, nilMon.Enabled())
	nilMon.ObserveUpstreamFailure(context.Background(), "openai", "gpt-4o", "/v1/chat", 500, "err", "c1")
	nilMon.ObserveUpstreamSuccess(context.Background(), "openai", "gpt-4o", "/v1/chat", time.Second)
	assert.NoError(t, nilMon.CheckBalances(context.Background()))
	nilMon.StartBalanceLoop(context.Background())
	assert.Empty(t, nilMon.Status().RecentAlerts)
	assert.NoError(t, nilMon.Close(context.Background()))
}

func TestMonitor_Burst4xxMultiCallerDetection(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	mon, err := NewMonitor(Config{
		Enabled: true,
		Burst4xx: Burst4xxConfig{
			Enabled:            true,
			Window:             5 * time.Minute,
			MinDistinctCallers: 3,
		},
		QuietPeriod: 15 * time.Minute,
	}, nil, zap.NewNop().Sugar(), WithClock(clk.Now))
	require.NoError(t, err)
	defer func() { _ = mon.Close(context.Background()) }()

	ctx := context.Background()

	// 1. Single caller repeating 10x HTTP 400 is a client bug -> MUST NOT alert.
	for range 10 {
		mon.ObserveUpstreamFailure(ctx, "systemone", "sys-v1", "/typesafe/v1/systemone", http.StatusBadRequest, "bad request", "caller-A")
	}
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// 2. Empty callerID is ignored for burst detection.
	for range 5 {
		mon.ObserveUpstreamFailure(ctx, "systemone", "sys-v1", "/typesafe/v1/systemone", http.StatusBadRequest, "bad request", "")
	}
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// 3. Second distinct caller still below threshold (2 < 3).
	clk.Advance(1 * time.Minute)
	mon.ObserveUpstreamFailure(ctx, "systemone", "sys-v1", "/typesafe/v1/systemone", http.StatusUnprocessableEntity, "schema error", "caller-B")
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// 4. Third distinct caller within 5m triggers passthrough_4xx_burst!
	clk.Advance(1 * time.Minute)
	mon.ObserveUpstreamFailure(ctx, "systemone", "sys-v1", "/typesafe/v1/systemone", http.StatusBadRequest, "upstream broke", "caller-C")

	st := mon.Status()
	require.Equal(t, int64(1), st.Counters.Fired)
	require.Len(t, st.RecentAlerts, 1)
	alert := st.RecentAlerts[0]
	assert.Equal(t, AlertKindPassthrough4xxBurst, alert.Kind)
	assert.Equal(t, SeverityWarning, alert.Severity)
	assert.Equal(t, "4xx_burst:/typesafe/v1/systemone", alert.Key)
	assert.Equal(t, 3, alert.Details["distinct_callers"])

	// 5. Sliding window eviction: 2 callers on another route, then 6m passes before 3rd caller -> NO alert.
	mon.ObserveUpstreamFailure(ctx, "other", "m", "/typesafe/v1/other", http.StatusBadRequest, "bad", "c1")
	mon.ObserveUpstreamFailure(ctx, "other", "m", "/typesafe/v1/other", http.StatusBadRequest, "bad", "c2")
	clk.Advance(6 * time.Minute)
	mon.ObserveUpstreamFailure(ctx, "other", "m", "/typesafe/v1/other", http.StatusBadRequest, "bad", "c3")
	assert.Equal(t, int64(1), mon.Status().Counters.Fired)
}

func TestMonitor_CreditExhaustionAndRedaction(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	// Minimal Config{Enabled: true} defaults both CreditExhaustion and Burst4xx to enabled.
	mon, err := NewMonitor(Config{
		Enabled: true,
	}, nil, zap.NewNop().Sugar(), WithClock(clk.Now))
	require.NoError(t, err)
	defer func() { _ = mon.Close(context.Background()) }()

	ctx := context.Background()
	for _, caller := range []string{"c1", "c2", "c3"} {
		mon.ObserveUpstreamFailure(ctx, "openrouter", "openai/gpt-4o", "/v1/chat/completions", http.StatusPaymentRequired,
			"Payment required for Bearer secret_token_12345678 and sk-proj-abcdefghijklmnop", caller)
	}

	st := mon.Status()
	// Fired once for credit:openrouter, suppressed twice during quiet period, and NEVER double-fired as 4xx_burst.
	assert.Equal(t, int64(1), st.Counters.Fired)
	assert.Equal(t, int64(2), st.Counters.Suppressed)
	require.Len(t, st.RecentAlerts, 1)
	alert := st.RecentAlerts[0]
	assert.Equal(t, AlertKindCreditExhaustion, alert.Kind)
	assert.Equal(t, SeverityCritical, alert.Severity)
	assert.Equal(t, "credit:openrouter", alert.Key)
	assert.NotContains(t, alert.Message, "secret_token_12345678")
	assert.NotContains(t, alert.Message, "sk-proj-abcdefghijklmnop")
	assert.Contains(t, alert.Message, "[REDACTED]")
}

func TestMonitor_FailureEpisodeLatencyAndRecovery(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	mon, err := NewMonitor(Config{
		Enabled: true,
		FailureEpisode: FailureEpisodeConfig{
			Enabled:              true,
			Window:               5 * time.Minute,
			MinRequests:          10,
			FailureRateThreshold: 0.25,
			P95LatencyThreshold:  15 * time.Second,
		},
		QuietPeriod: 15 * time.Minute,
	}, nil, zap.NewNop().Sugar(), WithClock(clk.Now))
	require.NoError(t, err)
	defer func() { _ = mon.Close(context.Background()) }()

	ctx := context.Background()

	// 4xx client errors must NOT count toward 5xx failure episode.
	for range 12 {
		mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "/v1/chat", http.StatusBadRequest, "bad param", "")
	}
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// 6 fast successes + 3 failures (5xx + transport error 0): total 9 < MinRequests(10) -> no alert yet.
	for range 6 {
		mon.ObserveUpstreamSuccess(ctx, "openai", "gpt-4o", "/v1/chat", 200*time.Millisecond)
	}
	mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "/v1/chat", http.StatusBadGateway, "502", "")
	mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "/v1/chat", http.StatusServiceUnavailable, "503", "")
	mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "/v1/chat", 0, "dial tcp timeout", "")
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// 4th failure brings total to 10 (40% >= 25%) -> triggers failure_episode!
	mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "/v1/chat", http.StatusInternalServerError, "500", "")
	st := mon.Status()
	require.Equal(t, int64(1), st.Counters.Fired)
	require.Len(t, st.ActiveEpisodes, 1)
	assert.Equal(t, AlertKindFailureEpisode, st.ActiveEpisodes[0].Kind)
	assert.Equal(t, "failure_episode:openai:gpt-4o", st.ActiveEpisodes[0].Key)
	assert.Equal(t, AlertKindFailureEpisode, st.RecentAlerts[0].Kind)
	assert.Equal(t, SeverityCritical, st.RecentAlerts[0].Severity)

	// 10 more fast successes bring failure rate to 4/20 = 20% < 25% -> recovers & emits episode_recovered!
	clk.Advance(1 * time.Minute)
	for range 10 {
		mon.ObserveUpstreamSuccess(ctx, "openai", "gpt-4o", "/v1/chat", 300*time.Millisecond)
	}
	st = mon.Status()
	assert.Empty(t, st.ActiveEpisodes)
	assert.Equal(t, int64(2), st.Counters.Fired)
	assert.Equal(t, AlertKindEpisodeRecovered, st.RecentAlerts[0].Kind)
	assert.Equal(t, SeverityInfo, st.RecentAlerts[0].Severity)

	// Now test P95 latency regression on a fresh window.
	clk.Advance(6 * time.Minute)
	for range 9 {
		mon.ObserveUpstreamSuccess(ctx, "anthropic", "claude-sonnet-4", "/v1/messages", 500*time.Millisecond)
	}
	// 10th request at 20s pushes P95 to 20s >= 15s -> fires latency_regression!
	mon.ObserveUpstreamSuccess(ctx, "anthropic", "claude-sonnet-4", "/v1/messages", 20*time.Second)
	st = mon.Status()
	require.Len(t, st.ActiveEpisodes, 1)
	assert.Equal(t, AlertKindLatencyRegression, st.ActiveEpisodes[0].Kind)
	assert.Equal(t, AlertKindLatencyRegression, st.RecentAlerts[0].Kind)
	assert.Equal(t, SeverityWarning, st.RecentAlerts[0].Severity)

	// Advance past window and send 10 fast requests -> P95 drops to 400ms < 15s -> episode_recovered!
	clk.Advance(6 * time.Minute)
	for range 10 {
		mon.ObserveUpstreamSuccess(ctx, "anthropic", "claude-sonnet-4", "/v1/messages", 400*time.Millisecond)
	}
	st = mon.Status()
	assert.Empty(t, st.ActiveEpisodes)
	assert.Equal(t, AlertKindEpisodeRecovered, st.RecentAlerts[0].Kind)
	assert.Equal(t, string(AlertKindLatencyRegression), st.RecentAlerts[0].Details["recovered_kind"])
}

func TestMonitor_CrossPodDeduplicationAndFallback(t *testing.T) {
	t.Run("cross-pod dedup via shared state.Manager", func(t *testing.T) {
		sm, stop := state.NewMemoryManager(1 << 20)
		defer stop()

		clk := newFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
		cfg := Config{
			Enabled:          true,
			CreditExhaustion: true,
			QuietPeriod:      15 * time.Minute,
		}

		podA, err := NewMonitor(cfg, sm, zap.NewNop().Sugar(), WithClock(clk.Now))
		require.NoError(t, err)
		defer func() { _ = podA.Close(context.Background()) }()

		podB, err := NewMonitor(cfg, sm, zap.NewNop().Sugar(), WithClock(clk.Now))
		require.NoError(t, err)
		defer func() { _ = podB.Close(context.Background()) }()

		ctx := context.Background()

		// Pod A fires alert and stores quiet marker in shared state under ogem:alert:quiet:<sha256>.
		podA.ObserveUpstreamFailure(ctx, "openrouter", "gpt-4o", "/v1/chat", http.StatusPaymentRequired, "out of credits", "u1")
		assert.Equal(t, int64(1), podA.Status().Counters.Fired)

		cached, err := sm.LoadCache(ctx, quietCacheKey("credit:openrouter"))
		require.NoError(t, err)
		assert.NotEmpty(t, cached)

		// Pod B observes the same alert 2 minutes later -> suppressed by shared state!
		clk.Advance(2 * time.Minute)
		podB.ObserveUpstreamFailure(ctx, "openrouter", "gpt-4o", "/v1/chat", http.StatusPaymentRequired, "out of credits", "u2")
		assert.Equal(t, int64(0), podB.Status().Counters.Fired)
		assert.Equal(t, int64(1), podB.Status().Counters.Suppressed)

		// After QuietPeriod expires (total +16m), Pod B fires again.
		clk.Advance(14 * time.Minute)
		podB.ObserveUpstreamFailure(ctx, "openrouter", "gpt-4o", "/v1/chat", http.StatusPaymentRequired, "out of credits", "u3")
		assert.Equal(t, int64(1), podB.Status().Counters.Fired)
	})

	t.Run("falls back to in-memory dedup when state.Manager errors", func(t *testing.T) {
		fsm := &failingStateManager{failErr: errors.New("valkey unavailable")}
		clk := newFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))

		mon, err := NewMonitor(Config{
			Enabled:          true,
			CreditExhaustion: true,
			QuietPeriod:      10 * time.Minute,
		}, fsm, zap.NewNop().Sugar(), WithClock(clk.Now))
		require.NoError(t, err)
		defer func() { _ = mon.Close(context.Background()) }()

		ctx := context.Background()
		mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "", http.StatusPaymentRequired, "no credit", "")
		mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "", http.StatusPaymentRequired, "no credit", "")
		assert.Equal(t, int64(1), mon.Status().Counters.Fired)
		assert.Equal(t, int64(1), mon.Status().Counters.Suppressed)

		clk.Advance(11 * time.Minute)
		mon.ObserveUpstreamFailure(ctx, "openai", "gpt-4o", "", http.StatusPaymentRequired, "no credit", "")
		assert.Equal(t, int64(2), mon.Status().Counters.Fired)
	})
}

func TestMonitor_BalanceChecksAndLoop(t *testing.T) {
	var (
		mu          sync.Mutex
		authHeaders = make(map[string]string)
		loopHits    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders[r.URL.Path] = r.Header.Get("Authorization") + "|" + r.Header.Get("X-Balance-Key")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/openrouter-low":
			_, _ = w.Write([]byte(`{"data":{"limit":50.0,"usage":48.0,"limit_remaining":2.0}}`))
		case "/openrouter-zero":
			_, _ = w.Write([]byte(`{"data":{"limit":50.0,"usage":50.0,"limit_remaining":0.0}}`))
		case "/openrouter-calc":
			_, _ = w.Write([]byte(`{"data":{"limit":50.0,"usage":47.5}}`))
		case "/openrouter-credits":
			_, _ = w.Write([]byte(`{"data":{"total_credits":100.0,"total_usage":98.5}}`))
		case "/openrouter-unlimited":
			_, _ = w.Write([]byte(`{"data":{"limit":null,"limit_remaining":null,"usage":42.0}}`))
		case "/generic-remaining":
			_, _ = w.Write([]byte(`{"remaining_usd":1.25}`))
		case "/generic-healthy":
			_, _ = w.Write([]byte(`{"balance":25.0}`))
		case "/loop":
			loopHits.Add(1)
			_, _ = w.Write([]byte(`{"balance":1.0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mon, err := NewMonitor(Config{
		Enabled:     true,
		QuietPeriod: 15 * time.Minute,
		BalanceChecks: []BalanceCheckConfig{
			{Name: "or-low", URL: srv.URL + "/openrouter-low", APIKey: "key-or", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
			{Name: "or-zero", URL: srv.URL + "/openrouter-zero", APIKey: "key-zero", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
			{Name: "or-calc", URL: srv.URL + "/openrouter-calc", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
			{Name: "or-credits", URL: srv.URL + "/openrouter-credits", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
			{Name: "or-unlimited", URL: srv.URL + "/openrouter-unlimited", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
			{Name: "gen-low", URL: srv.URL + "/generic-remaining", APIKey: "custom-tok", APIKeyHeader: "X-Balance-Key", MinBalanceUSD: 5.0, AllowPrivateNetworks: true}, //nolint:gosec // synthetic test fixture key
			{Name: "gen-ok", URL: srv.URL + "/generic-healthy", MinBalanceUSD: 5.0, AllowPrivateNetworks: true},
		},
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = mon.Close(context.Background()) }()

	require.NoError(t, mon.CheckBalances(context.Background()))

	mu.Lock()
	assert.Equal(t, "Bearer key-or|", authHeaders["/openrouter-low"])
	assert.Equal(t, "|custom-tok", authHeaders["/generic-remaining"])
	mu.Unlock()

	st := mon.Status()
	// 5 low-balance alerts expected: or-low, or-zero, or-calc, or-credits, gen-low.
	// or-unlimited and gen-ok must NOT alert.
	assert.Equal(t, int64(5), st.Counters.Fired)

	byKey := make(map[string]Alert, len(st.RecentAlerts))
	for _, a := range st.RecentAlerts {
		byKey[a.Key] = a
	}
	assert.Equal(t, SeverityWarning, byKey["balance_low:or-low"].Severity)
	assert.Equal(t, SeverityCritical, byKey["balance_low:or-zero"].Severity)
	assert.InDelta(t, 2.5, byKey["balance_low:or-calc"].Details["remaining_usd"], 1e-9)
	assert.InDelta(t, 1.5, byKey["balance_low:or-credits"].Details["remaining_usd"], 1e-9)
	assert.InDelta(t, 1.25, byKey["balance_low:gen-low"].Details["remaining_usd"], 1e-9)
	_, hasUnlimited := byKey["balance_low:or-unlimited"]
	assert.False(t, hasUnlimited)
	_, hasHealthy := byKey["balance_low:gen-ok"]
	assert.False(t, hasHealthy)

	// Test StartBalanceLoop periodic execution and clean shutdown.
	loopMon, err := NewMonitor(Config{
		Enabled: true,
		BalanceChecks: []BalanceCheckConfig{
			{
				Name:                 "loop-provider",
				URL:                  srv.URL + "/loop",
				MinBalanceUSD:        10.0,
				Interval:             15 * time.Millisecond,
				AllowPrivateNetworks: true,
			},
		},
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)

	loopMon.StartBalanceLoop(context.Background())
	// Calling StartBalanceLoop again is a safe idempotent no-op.
	loopMon.StartBalanceLoop(context.Background())

	require.Eventually(t, func() bool {
		return loopHits.Load() >= 2
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, loopMon.Close(context.Background()))
	// Deduplicated so only 1 alert fired despite multiple ticks.
	assert.Equal(t, int64(1), loopMon.Status().Counters.Fired)
}

func TestMonitor_WebhookFormatsErrorsAndRingBuffer(t *testing.T) {
	t.Run("slack webhook format with structured fields", func(t *testing.T) {
		var (
			mu         sync.Mutex
			gotBody    map[string]any
			gotHeader  string
			receivedCh = make(chan struct{}, 1)
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(raw, &parsed)
			mu.Lock()
			gotBody = parsed
			gotHeader = r.Header.Get("X-Alert-Token")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			select {
			case receivedCh <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		mon, err := NewMonitor(Config{
			Enabled:              true,
			WebhookURL:           srv.URL,
			WebhookFormat:        WebhookFormatSlack,
			WebhookHeaders:       map[string]string{"X-Alert-Token": "tok-1"},
			AllowPrivateNetworks: true,
			CreditExhaustion:     true,
		}, nil, zap.NewNop().Sugar())
		require.NoError(t, err)

		mon.ObserveUpstreamFailure(context.Background(), "openrouter", "gpt-4o", "/v1/chat", http.StatusPaymentRequired, "out of credits", "c1")
		<-receivedCh
		require.NoError(t, mon.Close(context.Background()))

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "tok-1", gotHeader)
		assert.Contains(t, gotBody["text"], "Credit exhaustion on openrouter")
		blocks, ok := gotBody["blocks"].([]any)
		assert.True(t, ok)
		assert.GreaterOrEqual(t, len(blocks), 3)
		assert.Equal(t, string(AlertKindCreditExhaustion), gotBody["kind"])
		assert.Equal(t, SeverityCritical, gotBody["severity"])
		assert.Equal(t, "credit:openrouter", gotBody["key"])
	})

	t.Run("json webhook format and webhook error counting", func(t *testing.T) {
		var (
			mu      sync.Mutex
			gotJSON Alert
			calls   atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 2 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var a Alert
			_ = json.Unmarshal(raw, &a)
			mu.Lock()
			gotJSON = a
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		mon, err := NewMonitor(Config{
			Enabled:              true,
			WebhookURL:           srv.URL,
			WebhookFormat:        WebhookFormatJSON,
			AllowPrivateNetworks: true,
			CreditExhaustion:     true,
		}, nil, zap.NewNop().Sugar())
		require.NoError(t, err)

		mon.ObserveUpstreamFailure(context.Background(), "provider-a", "m1", "/r1", http.StatusPaymentRequired, "out of credits", "")
		mon.ObserveUpstreamFailure(context.Background(), "provider-b", "m2", "/r2", http.StatusPaymentRequired, "out of credits", "")

		// Close drains all queued webhook deliveries cleanly.
		require.NoError(t, mon.Close(context.Background()))

		mu.Lock()
		assert.Equal(t, AlertKindCreditExhaustion, gotJSON.Kind)
		assert.Equal(t, "credit:provider-a", gotJSON.Key)
		mu.Unlock()

		st := mon.Status()
		assert.Equal(t, int64(2), st.Counters.Fired)
		assert.Equal(t, int64(1), st.Counters.WebhookErrors)
	})

	t.Run("recent alerts ring buffer capped at 50 newest-first and race-free", func(t *testing.T) {
		mon, err := NewMonitor(Config{
			Enabled:          true,
			CreditExhaustion: true,
		}, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer func() { _ = mon.Close(context.Background()) }()

		var wg sync.WaitGroup
		for i := range 65 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				provider := fmt.Sprintf("provider-%03d", idx)
				mon.ObserveUpstreamFailure(context.Background(), provider, "m", "/r", http.StatusPaymentRequired, "out of credits", "")
				_ = mon.Status()
			}(i)
		}
		wg.Wait()

		st := mon.Status()
		assert.Equal(t, int64(65), st.Counters.Fired)
		assert.Len(t, st.RecentAlerts, DefaultRecentAlertsLimit)
	})
}

func TestMonitor_SecurityRedirectsBoundsAndDefaultConfig(t *testing.T) {
	// DefaultConfig populates recommended defaults.
	dc := DefaultConfig()
	assert.Equal(t, WebhookFormatSlack, dc.WebhookFormat)
	assert.Equal(t, DefaultQuietPeriod, dc.QuietPeriod)
	assert.True(t, dc.Burst4xx.Enabled)
	assert.True(t, dc.CreditExhaustion)

	// Cross-origin redirect on balance endpoint is blocked to prevent API key leakage.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"balance":0.5}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	oversized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		buf := make([]byte, maxBalanceResponseBytes+16)
		for i := range buf {
			buf[i] = 'a'
		}
		_, _ = w.Write(buf)
	}))
	defer oversized.Close()

	mon, err := NewMonitor(Config{
		Enabled: true,
		BalanceChecks: []BalanceCheckConfig{
			{Name: "redir", URL: redirector.URL, APIKey: "secret", MinBalanceUSD: 5, AllowPrivateNetworks: true},
			{Name: "huge", URL: oversized.URL, MinBalanceUSD: 5, AllowPrivateNetworks: true},
		},
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = mon.Close(context.Background()) }()

	err = mon.CheckBalances(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, guardrails.ErrBlockedURL)
	assert.Contains(t, err.Error(), "exceeded limit")
	assert.Equal(t, int64(0), mon.Status().Counters.Fired)

	// WithHTTPClient option works cleanly.
	var customCalls atomic.Int32
	customMon, err := NewMonitor(Config{
		Enabled: true,
		BalanceChecks: []BalanceCheckConfig{
			{Name: "custom", URL: "https://api.example.com/balance", MinBalanceUSD: 5},
		},
	}, nil, zap.NewNop().Sugar(), WithHTTPClient(&http.Client{
		Transport: alertRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			customCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"balance":1.0}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}))
	require.NoError(t, err)
	defer func() { _ = customMon.Close(context.Background()) }()

	require.NoError(t, customMon.CheckBalances(context.Background()))
	assert.Equal(t, int32(1), customCalls.Load())
	assert.Equal(t, int64(1), customMon.Status().Counters.Fired)
}

type alertRoundTripFunc func(*http.Request) (*http.Response, error)

func (f alertRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
