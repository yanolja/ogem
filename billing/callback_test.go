package billing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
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

	"github.com/yanolja/ogem/utils/safenet"
)

func floatPtr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool        { return &v }

func TestBuildPayload_BasicAndWireFormat(t *testing.T) {
	// 1. Standard metadata merge without upstreamCost or margin multiplier.
	ev := UsageEvent{
		RawMetadata:  `{"transactionId":"tx-99","serviceId":"svc-1","snowflake":9007199254740993}`,
		Cost:         0.0125,
		Model:        "gpt-4o-mini",
		Provider:     "openai",
		InputTokens:  120,
		OutputTokens: 45,
		Stream:       boolPtr(true),
		RequestID:    "req-123",
	}

	payload, err := BuildPayload(ev, 1.0)
	require.NoError(t, err)
	assert.Equal(t, "tx-99", payload["transactionId"])
	assert.Equal(t, "svc-1", payload["serviceId"])
	assert.Equal(t, json.Number("9007199254740993"), payload["snowflake"])
	assert.InDelta(t, 0.0125, payload["cost"], 1e-12)
	_, hasUpstream := payload["upstreamCost"]
	assert.False(t, hasUpstream, "upstreamCost MUST be omitted when nil and marginMultiplier == 1.0")

	attrs, ok := payload["attributes"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "gpt-4o-mini", attrs["model"])
	assert.Equal(t, "openai", attrs["provider"])
	assert.Equal(t, int64(120), attrs["input_tokens"])
	assert.Equal(t, int64(45), attrs["output_tokens"])
	assert.Equal(t, true, attrs["stream"])
	assert.Equal(t, "req-123", attrs["request_id"])
	_, hasCached := attrs["cached_tokens"]
	assert.False(t, hasCached, "zero cached_tokens must be omitted")
	_, hasReqModel := attrs["requested_model"]
	assert.False(t, hasReqModel, "empty requested_model must be omitted")

	// 2. Explicit UpstreamCost (including explicit 0.0) without margin multiplier.
	evExplicitZero := UsageEvent{
		Cost:         0.0,
		UpstreamCost: floatPtr(0.0),
	}
	payload, err = BuildPayload(evExplicitZero, 1.0)
	require.NoError(t, err)
	assert.Equal(t, 0.0, payload["cost"])
	upstreamVal, hasUpstream := payload["upstreamCost"]
	assert.True(t, hasUpstream)
	assert.Equal(t, 0.0, upstreamVal)
	_, hasAttrs := payload["attributes"]
	assert.False(t, hasAttrs, "empty attributes must be omitted")

	// 3. Margin multiplier applied when UpstreamCost is nil (derives upstreamCost from Cost).
	evMarginFromCost := UsageEvent{
		RawMetadata: `{"transactionId":"tx-margin-1"}`,
		Cost:        0.04,
	}
	payload, err = BuildPayload(evMarginFromCost, 1.25)
	require.NoError(t, err)
	assert.InDelta(t, 0.05, payload["cost"], 1e-12)
	assert.InDelta(t, 0.04, payload["upstreamCost"], 1e-12)

	// 4. Margin multiplier applied when UpstreamCost is explicitly provided.
	evMarginFromUpstream := UsageEvent{
		Cost:         0.0,
		UpstreamCost: floatPtr(0.10),
	}
	payload, err = BuildPayload(evMarginFromUpstream, 1.5)
	require.NoError(t, err)
	assert.InDelta(t, 0.15, payload["cost"], 1e-12)
	assert.InDelta(t, 0.10, payload["upstreamCost"], 1e-12)

	// 5. Reserved fields in RawMetadata cannot spoof cost/upstreamCost/attributes.
	evSpoof := UsageEvent{
		RawMetadata: `{"transactionId":"tx-spoof","cost":999,"upstreamCost":888,"attributes":{"evil":"x"}}`,
		Cost:        0.02,
	}
	payload, err = BuildPayload(evSpoof, 1.0)
	require.NoError(t, err)
	assert.Equal(t, "tx-spoof", payload["transactionId"])
	assert.InDelta(t, 0.02, payload["cost"], 1e-12)
	_, hasUpstream = payload["upstreamCost"]
	assert.False(t, hasUpstream)
	_, hasAttrs = payload["attributes"]
	assert.False(t, hasAttrs)
}

func TestBuildPayload_AttributesRules(t *testing.T) {
	longStr := strings.Repeat("한", 140) // 140 multi-byte runes

	// RequestedModel == Model must be omitted.
	sameModelPayload, err := BuildPayload(UsageEvent{
		Cost:           0.01,
		Model:          "claude-3-5-sonnet",
		RequestedModel: "claude-3-5-sonnet",
	}, 1.0)
	require.NoError(t, err)
	attrs := sameModelPayload["attributes"].(map[string]any)
	_, hasRequested := attrs["requested_model"]
	assert.False(t, hasRequested)

	// RequestedModel != Model must be included; test sanitization, sensitive filtering, and 10-entry cap.
	ev := UsageEvent{
		Cost:           0.01,
		Model:          "claude-sonnet-4",
		RequestedModel: "ogem/auto",
		Provider:       "anthropic",
		InputTokens:    100,
		OutputTokens:   50,
		CachedTokens:   25,
		Stream:         boolPtr(false),
		RequestID:      "req-xyz",
		ExtraAttributes: map[string]any{
			"BadKey":                            "uppercase rejected",
			"bad.key":                           "dot rejected",
			"bad key":                           "space rejected",
			strings.Repeat("a", 33):             "key > 32 rejected",
			"prompt":                            "secret user prompt dropped",
			"response":                          "secret assistant response dropped",
			"api_key":                           "sk-secret dropped",
			"email":                             "user@example.com dropped",
			"nan_val":                           math.NaN(),
			"inf_val":                           math.Inf(1),
			"slice_val":                         []string{"nope"},
			"map_val":                           map[string]any{"nested": true},
			"empty_str":                         "",
			"a_long_text":                       longStr, // slot 9 (alphabetically first valid extra key)
			"b_valid_num":                       42.5,    // slot 10
			"c_overflow_beyond_ten_max_entries": "dropped due to max 10",
		},
	}

	payload, err := BuildPayload(ev, 1.0)
	require.NoError(t, err)
	attrs = payload["attributes"].(map[string]any)
	assert.Len(t, attrs, MaxAttributeEntries)
	assert.Equal(t, "ogem/auto", attrs["requested_model"])
	assert.Equal(t, int64(25), attrs["cached_tokens"])
	assert.Equal(t, false, attrs["stream"])
	assert.Equal(t, strings.Repeat("한", MaxAttributeStringLen), attrs["a_long_text"])
	assert.Equal(t, 42.5, attrs["b_valid_num"])

	for _, forbidden := range []string{
		"BadKey", "bad.key", "bad key", "prompt", "response", "api_key", "email",
		"nan_val", "inf_val", "slice_val", "map_val", "empty_str",
		"c_overflow_beyond_ten_max_entries",
	} {
		_, exists := attrs[forbidden]
		assert.False(t, exists, "attribute %q must not be present", forbidden)
	}
}

func TestBuildPayload_ValidationErrors(t *testing.T) {
	for _, raw := range []string{
		"{broken",
		"[1,2,3]",
		"null",
		`"just-a-string"`,
		"12345",
		"true",
		`{"a":1}{"b":2}`,
		`{"big":"` + strings.Repeat("x", MaxMetadataBytes) + `"}`,
	} {
		_, err := BuildPayload(UsageEvent{RawMetadata: raw, Cost: 0.01}, 1.0)
		require.ErrorIs(t, err, ErrInvalidMetadata, "raw=%q", raw[:min(len(raw), 32)])
	}

	for _, tc := range []struct {
		name   string
		ev     UsageEvent
		margin float64
	}{
		{"negative cost", UsageEvent{Cost: -0.01}, 1.0},
		{"NaN cost", UsageEvent{Cost: math.NaN()}, 1.0},
		{"Inf cost", UsageEvent{Cost: math.Inf(1)}, 1.0},
		{"negative upstream", UsageEvent{Cost: 0.01, UpstreamCost: floatPtr(-1)}, 1.0},
		{"NaN upstream", UsageEvent{Cost: 0.01, UpstreamCost: floatPtr(math.NaN())}, 1.0},
		{"negative margin", UsageEvent{Cost: 0.01}, -1.5},
		{"NaN margin", UsageEvent{Cost: 0.01}, math.NaN()},
		{"Inf margin", UsageEvent{Cost: 0.01}, math.Inf(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildPayload(tc.ev, tc.margin)
			require.ErrorIs(t, err, ErrInvalidPayload)
		})
	}
}

func TestExtractMetadataHeader(t *testing.T) {
	assert.Equal(t, "", ExtractMetadataHeader(nil, ""))

	h := http.Header{}
	h.Set(DefaultMetadataHeader, `  {"transactionId":"tx-1"}  `)
	h.Set("X-Custom-Billing", `{"org":"acme"}`)

	assert.Equal(t, `{"transactionId":"tx-1"}`, ExtractMetadataHeader(h, ""))
	assert.Equal(t, `{"transactionId":"tx-1"}`, ExtractMetadataHeader(h, DefaultMetadataHeader))
	assert.Equal(t, `{"org":"acme"}`, ExtractMetadataHeader(h, "x-custom-billing"))
	assert.Equal(t, "", ExtractMetadataHeader(h, "x-missing"))

	// Several names, comma separated: the first one present wins.
	gw := http.Header{}
	gw.Set("X-Legacy-Metadata", `{"transactionId":"tx-legacy"}`)
	assert.Equal(t, `{"transactionId":"tx-legacy"}`, ExtractMetadataHeader(gw, "X-Gateway-Metadata, X-Legacy-Metadata"))
	gw.Set("X-Gateway-Metadata", `{"transactionId":"tx-new"}`)
	assert.Equal(t, `{"transactionId":"tx-new"}`, ExtractMetadataHeader(gw, "X-Gateway-Metadata, X-Legacy-Metadata"))
	assert.Equal(t, "", ExtractMetadataHeader(gw, " , "))
}

func TestNewCallbackDispatcher_ConfigSSRFAndSecretRedaction(t *testing.T) {
	// 1. Secret redaction in YAML and JSON serialization.
	cfg := CallbackConfig{
		Enabled: true,
		URL:     "https://billing.example.com/callback",
		APIKey:  "super-secret-callback-key",
	}
	jsonBytes, err := json.Marshal(cfg)
	require.NoError(t, err)
	assert.NotContains(t, string(jsonBytes), "super-secret-callback-key")

	yamlBytes, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	assert.NotContains(t, string(yamlBytes), "super-secret-callback-key")

	// 2. Disabled dispatcher is inert and safe.
	disabled, err := NewCallbackDispatcher(CallbackConfig{Enabled: false}, nil)
	require.NoError(t, err)
	assert.False(t, disabled.Enabled())
	assert.Equal(t, DefaultMetadataHeader, disabled.MetadataHeader())
	assert.False(t, disabled.Report(UsageEvent{Cost: 1.0}))
	assert.NoError(t, disabled.ReportSync(context.Background(), UsageEvent{Cost: 1.0}))
	assert.Equal(t, CallbackStats{}, disabled.Stats())
	assert.NoError(t, disabled.Close(context.Background()))

	// 3. SSRF blocking when AllowPrivateNetworks is false.
	for _, blockedURL := range []string{
		"",
		"ftp://billing.example.com/cb",
		"https://user:pass@billing.example.com/cb",
		"http://127.0.0.1:8080/cb",
		"http://localhost/cb",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.5/cb",
		"http://metadata.google.internal/computeMetadata/v1",
	} {
		_, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  blockedURL,
			AllowPrivateNetworks: false,
		}, zap.NewNop().Sugar())
		require.Error(t, err, "expected SSRF rejection for %q", blockedURL)
		assert.ErrorIs(t, err, safenet.ErrBlockedURL)
	}

	// 4. Proxy policy: nil when !AllowPrivateNetworks, ProxyFromEnvironment when AllowPrivateNetworks.
	publicDisp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "https://billing.example.com/cb",
		AllowPrivateNetworks: false,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = publicDisp.Close(context.Background()) }()
	assert.Nil(t, publicDisp.ownedTransport.Proxy)

	privateDisp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/cb",
		AllowPrivateNetworks: true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = privateDisp.Close(context.Background()) }()
	assert.NotNil(t, privateDisp.ownedTransport.Proxy)

	// 5. Header injection and invalid numeric configs rejected.
	_, err = NewCallbackDispatcher(CallbackConfig{ //nolint:gosec // synthetic invalid-header test fixture
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/cb",
		AllowPrivateNetworks: true,
		APIKey:               "bad\r\nInjected: yes",
	}, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/cb",
		AllowPrivateNetworks: true,
		ExtraHeaders:         map[string]string{"X-Test": "ok\nEvil: 1"},
	}, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/cb",
		AllowPrivateNetworks: true,
		RetryDelays:          []time.Duration{-time.Second},
	}, nil)
	require.ErrorIs(t, err, ErrInvalidConfig)
}

func TestCallbackDispatcher_ReportSyncAndRequireMetadata(t *testing.T) {
	var (
		mu          sync.Mutex
		gotHeaders  http.Header
		gotPayload  map[string]any
		requestHits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		mu.Lock()
		gotHeaders = r.Header.Clone()
		gotPayload = decoded
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	disp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  srv.URL,
		APIKey:               "callback-secret-key",
		RequireMetadata:      true,
		ExtraHeaders:         map[string]string{"X-Service": "ogem"},
		MarginMultiplier:     1.2,
		AllowPrivateNetworks: true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = disp.Close(context.Background()) }()

	// RequireMetadata == true skips requests without metadata cleanly.
	require.NoError(t, disp.ReportSync(context.Background(), UsageEvent{Cost: 0.05}))
	assert.False(t, disp.Report(UsageEvent{Cost: 0.05}))
	assert.Equal(t, int32(0), requestHits.Load())
	assert.Equal(t, CallbackStats{}, disp.Stats())

	// With metadata, sends the configured headers and body.
	err = disp.ReportSync(context.Background(), UsageEvent{
		RawMetadata:    `{"transactionId":"tx-42","serviceId":"ogem-gw"}`,
		Cost:           0.10,
		Model:          "gpt-4o",
		RequestedModel: "ogem/auto",
		Provider:       "openai",
		InputTokens:    500,
		OutputTokens:   200,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), requestHits.Load())

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "callback-secret-key", gotHeaders.Get(DefaultAPIKeyHeader))
	assert.Equal(t, "ogem", gotHeaders.Get("X-Service"))
	assert.Equal(t, "application/json", gotHeaders.Get("Content-Type"))
	assert.Equal(t, "tx-42", gotPayload["transactionId"])
	assert.Equal(t, "ogem-gw", gotPayload["serviceId"])
	assert.InDelta(t, 0.12, gotPayload["cost"], 1e-12)
	assert.InDelta(t, 0.10, gotPayload["upstreamCost"], 1e-12)

	stats := disp.Stats()
	assert.Equal(t, int64(1), stats.Delivered)
	assert.Equal(t, int64(0), stats.Failed)
}

func TestCallbackDispatcher_RetrySemantics(t *testing.T) {
	t.Run("retries on 5xx with exact schedule then succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		defer srv.Close()

		var slept []time.Duration
		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  srv.URL,
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second},
		}, zap.NewNop().Sugar(), WithSleepFunc(func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		}))
		require.NoError(t, err)
		defer func() { _ = disp.Close(context.Background()) }()

		err = disp.ReportSync(context.Background(), UsageEvent{Cost: 0.05})
		require.NoError(t, err)
		assert.Equal(t, int32(3), attempts.Load())
		assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, slept)
		assert.Equal(t, CallbackStats{Delivered: 1, Retried: 2}, disp.Stats())
	})

	t.Run("never retries on 4xx including 429", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests} {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
			}))

			var sleepCalled atomic.Int32
			disp, err := NewCallbackDispatcher(CallbackConfig{
				Enabled:              true,
				URL:                  srv.URL,
				AllowPrivateNetworks: true,
				RetryDelays:          DefaultRetryDelays(),
			}, zap.NewNop().Sugar(), WithSleepFunc(func(_ context.Context, _ time.Duration) error {
				sleepCalled.Add(1)
				return nil
			}))
			require.NoError(t, err)

			err = disp.ReportSync(context.Background(), UsageEvent{Cost: 0.01})
			require.ErrorIs(t, err, ErrCallbackFailed)
			assert.Equal(t, int32(1), attempts.Load(), "HTTP %d must NOT be retried", status)
			assert.Equal(t, int32(0), sleepCalled.Load(), "HTTP %d must NOT sleep", status)
			assert.Equal(t, CallbackStats{Failed: 1}, disp.Stats())

			require.NoError(t, disp.Close(context.Background()))
			srv.Close()
		}
	})

	t.Run("exhausts all 5 default retries on persistent 500", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		var slept []time.Duration
		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  srv.URL,
			AllowPrivateNetworks: true,
		}, zap.NewNop().Sugar(), WithSleepFunc(func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		}))
		require.NoError(t, err)
		defer func() { _ = disp.Close(context.Background()) }()

		err = disp.ReportSync(context.Background(), UsageEvent{Cost: 0.01})
		require.ErrorIs(t, err, ErrCallbackFailed)
		assert.Equal(t, int32(6), attempts.Load())
		assert.Equal(t, DefaultRetryDelays(), slept)
		assert.Equal(t, CallbackStats{Retried: 5, Failed: 1}, disp.Stats())
	})

	t.Run("retries on transport error and aborts on context cancel", func(t *testing.T) {
		var attempts atomic.Int32
		failingClient := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, errors.New("connection reset by peer")
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  "http://127.0.0.1:9999/cb",
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{time.Second, 2 * time.Second},
		}, zap.NewNop().Sugar(), WithHTTPClient(failingClient), WithSleepFunc(func(c context.Context, _ time.Duration) error {
			cancel()
			return c.Err()
		}))
		require.NoError(t, err)
		defer func() { _ = disp.Close(context.Background()) }()

		err = disp.ReportSync(ctx, UsageEvent{Cost: 0.01})
		require.ErrorIs(t, err, ErrCallbackFailed)
		assert.Equal(t, int32(1), attempts.Load())
		assert.Equal(t, CallbackStats{Retried: 1, Failed: 1}, disp.Stats())
	})
}

func TestCallbackDispatcher_AsyncQueueDrainAndBackpressure(t *testing.T) {
	t.Run("concurrent Report and clean Close drain", func(t *testing.T) {
		var delivered atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			delivered.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  srv.URL,
			AllowPrivateNetworks: true,
			MaxQueueSize:         128,
			Workers:              4,
		}, zap.NewNop().Sugar())
		require.NoError(t, err)

		const total = 40
		var wg sync.WaitGroup
		for i := range total {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ok := disp.Report(UsageEvent{
					RawMetadata: `{"transactionId":"tx"}`,
					Cost:        float64(idx) * 0.001,
					Model:       "gpt-4o",
				})
				assert.True(t, ok)
			}(i)
		}
		wg.Wait()

		require.NoError(t, disp.Close(context.Background()))
		// Close is idempotent.
		require.NoError(t, disp.Close(context.Background()))

		// Reporting after Close does not panic and records a drop.
		assert.False(t, disp.Report(UsageEvent{Cost: 0.01}))

		stats := disp.Stats()
		assert.Equal(t, int64(total), delivered.Load())
		assert.Equal(t, int64(total), stats.Enqueued)
		assert.Equal(t, int64(total), stats.Delivered)
		assert.Equal(t, int64(1), stats.Dropped)
		assert.Equal(t, int64(0), stats.Failed)
	})

	t.Run("full queue drops without blocking", func(t *testing.T) {
		block := make(chan struct{})
		started := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-block:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  srv.URL,
			AllowPrivateNetworks: true,
			MaxQueueSize:         2,
			Workers:              1,
			RetryDelays:          []time.Duration{},
		}, zap.NewNop().Sugar())
		require.NoError(t, err)

		// First event picked up by worker; wait until worker is blocked inside handler.
		assert.True(t, disp.Report(UsageEvent{Cost: 0.01}))
		<-started

		// Next 2 events fill the buffer of size 2.
		assert.True(t, disp.Report(UsageEvent{Cost: 0.02}))
		assert.True(t, disp.Report(UsageEvent{Cost: 0.03}))

		// Fourth event must immediately return false (non-blocking) and increment Dropped.
		assert.False(t, disp.Report(UsageEvent{Cost: 0.04}))
		assert.Equal(t, int64(1), disp.Stats().Dropped)

		close(block)
		require.NoError(t, disp.Close(context.Background()))
		assert.Equal(t, int64(3), disp.Stats().Delivered)
	})

	t.Run("Close respects context deadline on stuck endpoint", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusGatewayTimeout)
		}))
		defer srv.Close()
		defer close(release)

		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  srv.URL,
			AllowPrivateNetworks: true,
			Timeout:              5 * time.Second,
			Workers:              1,
			RetryDelays:          []time.Duration{},
		}, zap.NewNop().Sugar())
		require.NoError(t, err)

		require.True(t, disp.Report(UsageEvent{Cost: 0.01}))
		<-started

		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		err = disp.Close(closeCtx)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("cross-origin redirect blocked to protect API key", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()

		disp, err := NewCallbackDispatcher(CallbackConfig{
			Enabled:              true,
			URL:                  redirector.URL,
			APIKey:               "secret-must-not-leak",
			AllowPrivateNetworks: true,
			RetryDelays:          []time.Duration{},
		}, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer func() { _ = disp.Close(context.Background()) }()

		err = disp.ReportSync(context.Background(), UsageEvent{Cost: 0.01})
		require.Error(t, err)
		assert.ErrorIs(t, err, safenet.ErrBlockedURL)
	})
}

func TestNilDispatcherSafety(t *testing.T) {
	var d *CallbackDispatcher
	assert.False(t, d.Enabled())
	assert.Equal(t, DefaultMetadataHeader, d.MetadataHeader())
	assert.False(t, d.Report(UsageEvent{Cost: 1}))
	assert.NoError(t, d.ReportSync(context.Background(), UsageEvent{Cost: 1}))
	assert.Equal(t, CallbackStats{}, d.Stats())
	assert.NoError(t, d.Close(context.Background()))
}

func TestDefaultSleepAndAttributeTypes(t *testing.T) {
	require.NoError(t, defaultSleep(context.Background(), 0))
	require.NoError(t, defaultSleep(context.Background(), 1*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, defaultSleep(ctx, time.Second), context.Canceled)

	payload, err := BuildPayload(UsageEvent{
		Cost: 0.01,
		ExtraAttributes: map[string]any{
			"a_int":     int(7),
			"b_int32":   int32(8),
			"c_uint":    uint(9),
			"d_float32": float32(1.5),
			"e_jnum_i":  json.Number("42"),
			"f_jnum_f":  json.Number("3.14"),
			"g_jnum_na": json.Number("not-a-num"),
		},
	}, 1.0)
	require.NoError(t, err)
	attrs := payload["attributes"].(map[string]any)
	assert.Equal(t, int64(7), attrs["a_int"])
	assert.Equal(t, int64(8), attrs["b_int32"])
	assert.Equal(t, uint64(9), attrs["c_uint"])
	assert.Equal(t, float64(1.5), attrs["d_float32"])
	assert.Equal(t, int64(42), attrs["e_jnum_i"])
	assert.Equal(t, float64(3.14), attrs["f_jnum_f"])
	_, hasBadNum := attrs["g_jnum_na"]
	assert.False(t, hasBadNum)
}

func TestCallbackDispatcher_TransportPoolingAndFastMarshalParity(t *testing.T) {
	disp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:18080/usage",
		APIKey:               "secret-key",
		AllowPrivateNetworks: true,
		RetryDelays:          []time.Duration{},
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = disp.Close(context.Background()) }()

	require.NotNil(t, disp.ownedTransport)
	assert.GreaterOrEqual(t, disp.ownedTransport.MaxIdleConnsPerHost, 64)
	assert.GreaterOrEqual(t, disp.ownedTransport.MaxIdleConns, 128)

	// Verify fast-path direct JSON encoding matches BuildPayload JSON identically
	// across metadata, spoofed keys, escaped keys, duplicate keys, nested JSON, and tiny floats.
	events := []UsageEvent{
		{Cost: 0.0125, Model: "gemini-3.8-flash", Provider: "vertex", InputTokens: 100, OutputTokens: 50, CachedTokens: 20, Stream: boolPtr(true), RequestID: "req-1"},
		{Cost: 0.0, UpstreamCost: floatPtr(0.0)},
		{Cost: 0.04, Model: "claude-sonnet-5-5", RequestedModel: "ogem/auto", Provider: "vertex", Stream: boolPtr(false)},
		{
			RawMetadata:  `{"transactionId":"tx-99","serviceId":"svc-1","snowflake":9007199254740993,"flag":true,"nilVal":null}`,
			Cost:         1e-8,
			Model:        "gemini-3.8-flash",
			Provider:     "vertex",
			InputTokens:  120,
			OutputTokens: 45,
			RequestID:    "req-meta-1",
		},
		{
			RawMetadata: `{"transactionId":"tx-spoof","cost":999,"upstreamCost":888,"attributes":{"evil":"x"}}`,
			Cost:        0.02,
			Model:       "gemini-3.8-flash",
		},
		{
			RawMetadata: `{"transactionId":"tx-esc","\u0063ost":999,"nested":{"arr":[1,2,"a\"b"]}}`,
			Cost:        0.03,
			Model:       "gemini-3.8-flash",
		},
		{
			RawMetadata: `{"dup":1,"dup":2,"ok":"yes"}`,
			Cost:        0.05,
			Model:       "gemini-3.8-flash",
		},
	}
	for _, ev := range events {
		for _, margin := range []float64{1.0, 1.25} {
			fastBytes, err := marshalCallbackEvent(ev, margin)
			require.NoError(t, err)

			mapPayload, err := BuildPayload(ev, margin)
			require.NoError(t, err)
			mapBytes, err := json.Marshal(mapPayload)
			require.NoError(t, err)

			assert.JSONEq(t, string(mapBytes), string(fastBytes))
		}
	}

	// Verify malformed metadata fails closed with ErrInvalidMetadata in encodeCallbackEvent too.
	for _, bad := range []string{"{broken", "[1,2]", "null", `"str"`, `{"a":1}{"b":2}`, `{"a":1} trailing`} {
		_, err := marshalCallbackEvent(UsageEvent{RawMetadata: bad, Cost: 0.01}, 1.0)
		require.ErrorIs(t, err, ErrInvalidMetadata, "raw=%q", bad)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func BenchmarkExtractMetadataHeader(b *testing.B) {
	h := http.Header{}
	h.Set(DefaultMetadataHeader, `{"transactionId":"tx-1","serviceId":"svc-1"}`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ExtractMetadataHeader(h, DefaultMetadataHeader)
	}
}

func BenchmarkBuildPayload_WithMetadata(b *testing.B) {
	stream := true
	ev := UsageEvent{
		RawMetadata:  `{"transactionId":"tx-99","serviceId":"svc-1","snowflake":9007199254740993}`,
		Cost:         0.0125,
		Model:        "gemini-3.8-flash",
		Provider:     "vertex",
		InputTokens:  1200,
		OutputTokens: 350,
		CachedTokens: 400,
		Stream:       &stream,
		RequestID:    "req-123456",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = BuildPayload(ev, 1.0)
	}
}

func BenchmarkBuildPayload_NoMetadata(b *testing.B) {
	stream := false
	ev := UsageEvent{
		Cost:         0.0125,
		Model:        "gemini-3.8-flash",
		Provider:     "vertex",
		InputTokens:  1200,
		OutputTokens: 350,
		Stream:       &stream,
		RequestID:    "req-123456",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = BuildPayload(ev, 1.0)
	}
}

func BenchmarkDeliver_MarshalAndSend(b *testing.B) {
	noopClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	disp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/usage",
		APIKey:               "test-key",
		AllowPrivateNetworks: true,
		RetryDelays:          []time.Duration{},
	}, zap.NewNop().Sugar(), WithHTTPClient(noopClient))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = disp.Close(context.Background()) }()

	stream := true
	ev := UsageEvent{
		RawMetadata:  `{"transactionId":"tx-99","serviceId":"svc-1"}`,
		Cost:         0.0125,
		Model:        "gemini-3.8-flash",
		Provider:     "vertex",
		InputTokens:  1200,
		OutputTokens: 350,
		CachedTokens: 400,
		Stream:       &stream,
		RequestID:    "req-123456",
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := disp.deliver(ctx, ev); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReport_Enqueue(b *testing.B) {
	noopClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	disp, err := NewCallbackDispatcher(CallbackConfig{
		Enabled:              true,
		URL:                  "http://127.0.0.1:9999/usage",
		APIKey:               "test-key",
		AllowPrivateNetworks: true,
		MaxQueueSize:         8192,
		Workers:              4,
		RetryDelays:          []time.Duration{},
	}, zap.NewNop().Sugar(), WithHTTPClient(noopClient))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = disp.Close(context.Background()) }()

	ev := UsageEvent{
		Cost:         0.0125,
		Model:        "gemini-3.8-flash",
		Provider:     "vertex",
		InputTokens:  1200,
		OutputTokens: 350,
		RequestID:    "req-123456",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		disp.Report(ev)
	}
}
