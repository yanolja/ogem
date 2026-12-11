package monitoring

import (
	"context"
	"encoding/json"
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
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"
)

// newInMemoryOTelMonitor creates an OpenTelemetryMonitor backed by an in-memory SDK
// meter provider so ForceFlush, Shutdown, and metrics execute deterministically
// without external network I/O.
func newInMemoryOTelMonitor(t *testing.T) (*OpenTelemetryMonitor, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	mon := &OpenTelemetryMonitor{
		config: &OpenTelemetryConfig{
			Enabled:        true,
			Endpoint:       "in-memory",
			ServiceName:    "ogem-test",
			ServiceVersion: "1.0.0",
			Environment:    "test",
		},
		logger:           zap.NewNop().Sugar(),
		meterProvider:    mp,
		meter:            mp.Meter("ogem-proxy-test"),
		customCounters:   make(map[string]metric.Int64Counter),
		customGauges:     make(map[string]metric.Float64UpDownCounter),
		customHistograms: make(map[string]metric.Float64Histogram),
	}
	require.NoError(t, mon.createStandardMetrics())
	return mon, reader
}

func TestOpenTelemetryMonitor_FullLifecycle(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Missing endpoint fails validation.
	_, err := NewOpenTelemetryMonitor(&OpenTelemetryConfig{Enabled: true}, logger)
	require.Error(t, err)

	mon, reader := newInMemoryOTelMonitor(t)

	// RecordMetric for counter, gauge, histogram, and unsupported type.
	require.NoError(t, mon.RecordMetric(&Metric{
		Name:   "custom_req_counter",
		Type:   MetricTypeCounter,
		Value:  3,
		Labels: map[string]string{"env": "test"},
	}))
	require.NoError(t, mon.RecordMetric(&Metric{
		Name:   "custom_mem_gauge",
		Type:   MetricTypeGauge,
		Value:  42.5,
		Labels: map[string]string{"env": "test"},
	}))
	require.NoError(t, mon.RecordMetric(&Metric{
		Name:   "custom_latency_hist",
		Type:   MetricTypeHistogram,
		Value:  0.125,
		Labels: map[string]string{"env": "test"},
	}))
	err = mon.RecordMetric(&Metric{
		Name: "unsupported_summary",
		Type: MetricTypeSummary,
	})
	require.Error(t, err)

	// RecordRequestMetrics with tokens, cost, cache hit, and cache miss.
	require.NoError(t, mon.RecordRequestMetrics(&RequestMetrics{
		Provider:     "openai",
		Model:        "gpt-5.4",
		Endpoint:     "/v1/chat/completions",
		Method:       http.MethodPost,
		StatusCode:   http.StatusOK,
		Duration:     150 * time.Millisecond,
		InputTokens:  120,
		OutputTokens: 80,
		TotalTokens:  200,
		Cost:         0.0042,
		UserID:       "user-1",
		TeamID:       "team-1",
		CacheHit:     true,
	}))
	require.NoError(t, mon.RecordRequestMetrics(&RequestMetrics{
		Provider:   "anthropic",
		Model:      "claude-sonnet-5-5",
		Endpoint:   "/v1/messages",
		Method:     http.MethodPost,
		StatusCode: http.StatusTooManyRequests,
		Duration:   20 * time.Millisecond,
		CacheHit:   false,
	}))

	// RecordError & UpdateSystemMetrics.
	require.NoError(t, mon.RecordError("rate_limit", map[string]string{"provider": "openai"}))
	mon.UpdateSystemMetrics(5, 12)

	// StartRequest delegates to global TracerProvider without overwriting it.
	prevTP := otel.GetTracerProvider()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	}()
	ctx, finish := mon.StartRequest(context.Background(), "chat_completion")
	assert.NotNil(t, ctx)
	finish()
	assert.Same(t, tp, otel.GetTracerProvider(), "OpenTelemetryMonitor must never overwrite global TracerProvider")

	// Verify metrics were collected in the manual reader.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.NotEmpty(t, rm.ScopeMetrics)

	// Flush and Close execute cleanly on in-memory providers.
	require.NoError(t, mon.Flush())
	require.NoError(t, mon.Close())
}

func TestDatadogMonitor_Comprehensive(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Missing APIKey fails validation.
	_, err := NewDatadogMonitor(&DatadogConfig{Enabled: true}, logger)
	require.Error(t, err)

	// Custom site sets baseURL cleanly.
	dummyDDKey := "test-dd"
	euDD, err := NewDatadogMonitor(&DatadogConfig{
		Enabled: true,
		APIKey:  dummyDDKey,
		Site:    "datadoghq.eu",
	}, logger)
	require.NoError(t, err)
	assert.Equal(t, "https://api.datadoghq.eu", euDD.baseURL)

	var (
		mu             sync.Mutex
		seriesPayloads []DatadogMetricsPayload
		eventsPayloads []DatadogEvent
		gotAPIKey      string
		gotAppKey      string
		returnStatus   atomic.Int32
	)
	returnStatus.Store(http.StatusAccepted)

	eventCh := make(chan struct{}, 10)
	seriesCh := make(chan struct{}, 10)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAPIKey = r.Header.Get("DD-API-KEY")
		gotAppKey = r.Header.Get("DD-APPLICATION-KEY")
		mu.Unlock()

		status := int(returnStatus.Load())
		switch r.URL.Path {
		case "/api/v1/series":
			var p DatadogMetricsPayload
			if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
				mu.Lock()
				seriesPayloads = append(seriesPayloads, p)
				mu.Unlock()
			}
			select {
			case seriesCh <- struct{}{}:
			default:
			}
		case "/api/v1/events":
			var e DatadogEvent
			if err := json.NewDecoder(r.Body).Decode(&e); err == nil {
				mu.Lock()
				eventsPayloads = append(eventsPayloads, e)
				mu.Unlock()
			}
			select {
			case eventCh <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	dd, err := NewDatadogMonitor(&DatadogConfig{
		Enabled: true,
		APIKey:  dummyDDKey,
		AppKey:  "test-app",
		Service: "ogem-proxy",
		Env:     "staging",
		Version: "2.0.0",
		Tags:    []string{"region:us-east"},
	}, logger)
	require.NoError(t, err)
	dd.baseURL = srv.URL

	// convertMetricType covers all MetricType cases + default.
	assert.Equal(t, "count", dd.convertMetricType(MetricTypeCounter))
	assert.Equal(t, "gauge", dd.convertMetricType(MetricTypeGauge))
	assert.Equal(t, "histogram", dd.convertMetricType(MetricTypeHistogram))
	assert.Equal(t, "distribution", dd.convertMetricType(MetricTypeSummary))
	assert.Equal(t, "gauge", dd.convertMetricType(MetricType("other")))

	// RecordMetric sends series with API & App keys and converted tags.
	require.NoError(t, dd.RecordMetric(&Metric{
		Name:      "ogem.custom.latency",
		Type:      MetricTypeHistogram,
		Value:     0.25,
		Labels:    map[string]string{"model": "gpt-5.4"},
		Timestamp: time.Now(),
	}))
	<-seriesCh

	mu.Lock()
	assert.Equal(t, dummyDDKey, gotAPIKey)
	assert.Equal(t, "test-app", gotAppKey)
	require.NotEmpty(t, seriesPayloads)
	assert.Equal(t, "histogram", seriesPayloads[0].Series[0].Type)
	mu.Unlock()

	// RecordError sends both series and async error event.
	require.NoError(t, dd.RecordError("upstream_502", map[string]string{"provider": "openai"}))
	<-seriesCh
	select {
	case <-eventCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Datadog async error event")
	}

	// StartRequest finish sends async duration metric.
	ctx, finish := dd.StartRequest(context.Background(), "chat_completions")
	assert.NotNil(t, ctx)
	finish()
	select {
	case <-seriesCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Datadog StartRequest duration metric")
	}

	// SendCustomEvent succeeds on 2xx.
	require.NoError(t, dd.SendCustomEvent("Deploy", "v2 deployed", map[string]string{"actor": "ci"}))
	<-eventCh

	// Non-2xx returns errors cleanly for metrics, custom events, and async error events.
	returnStatus.Store(http.StatusInternalServerError)
	assert.Error(t, dd.RecordMetric(&Metric{
		Name:      "fail_metric",
		Type:      MetricTypeCounter,
		Value:     1,
		Timestamp: time.Now(),
	}))
	<-seriesCh
	assert.Error(t, dd.SendCustomEvent("Fail", "msg", nil))
	<-eventCh
	// Exercise non-2xx path in sendErrorEvent directly.
	dd.sendErrorEvent("server_err", map[string]string{"code": "500"})
	<-eventCh

	// Flush and Close are safe no-ops.
	assert.NoError(t, dd.Flush())
	assert.NoError(t, dd.Close())
}

func TestCustomMonitor_AllFormatsAndBatch(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Missing URL fails validation.
	_, err := NewCustomMonitor(&CustomEndpointConfig{Enabled: true}, logger)
	require.Error(t, err)

	var (
		mu             sync.Mutex
		receivedBodies []string
		receivedCTs    []string
		receivedAuth   string
		statusCode     atomic.Int32
	)
	statusCode.Store(http.StatusOK)
	reqCh := make(chan struct{}, 32)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		receivedBodies = append(receivedBodies, string(body))
		receivedCTs = append(receivedCTs, r.Header.Get("Content-Type"))
		receivedAuth = r.Header.Get("X-Custom-Token")
		mu.Unlock()
		select {
		case reqCh <- struct{}{}:
		default:
		}
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srv.Close()

	now := time.Unix(1700000000, 123456789)
	sampleMetrics := []*Metric{
		{Name: "m_counter", Type: MetricTypeCounter, Value: 2, Labels: map[string]string{"env": "prod"}, Timestamp: now},
		{Name: "m_gauge", Type: MetricTypeGauge, Value: 3.5, Labels: map[string]string{"env": "prod"}, Timestamp: now},
		{Name: "m_hist", Type: MetricTypeHistogram, Value: 0.4, Labels: map[string]string{"env": "prod"}, Timestamp: now},
		{Name: "m_summary", Type: MetricTypeSummary, Value: 0.9, Labels: map[string]string{"env": "prod"}, Timestamp: now},
	}

	// Test JSON, InfluxDB, StatsD, and default fallback formats.
	for _, format := range []string{"json", "influxdb", "statsd", "unknown_default"} {
		cm, err := NewCustomMonitor(&CustomEndpointConfig{
			Enabled: true,
			URL:     srv.URL,
			Headers: map[string]string{"X-Custom-Token": "tok-123"},
			Format:  format,
		}, logger)
		require.NoError(t, err)

		for _, m := range sampleMetrics {
			require.NoError(t, cm.RecordMetric(m))
			<-reqCh
		}
		require.NoError(t, cm.SendBatchMetrics(nil))
		require.NoError(t, cm.SendBatchMetrics(sampleMetrics))
		<-reqCh
	}

	// Test JSON CustomMonitor for RecordRequestMetrics, RecordError, StartRequest, Flush, Close.
	cm, err := NewCustomMonitor(&CustomEndpointConfig{
		Enabled: true,
		URL:     srv.URL,
		Headers: map[string]string{"X-Custom-Token": "tok-123"},
		Format:  "json",
	}, logger)
	require.NoError(t, err)

	require.NoError(t, cm.RecordRequestMetrics(&RequestMetrics{
		Provider:     "openai",
		Model:        "gpt-5.4",
		Endpoint:     "/v1/chat/completions",
		Method:       http.MethodPost,
		StatusCode:   http.StatusOK,
		Duration:     75 * time.Millisecond,
		InputTokens:  50,
		OutputTokens: 25,
		TotalTokens:  75,
		Cost:         0.002,
		UserID:       "u1",
		TeamID:       "t1",
		CacheHit:     true,
	}))
	for i := 0; i < 6; i++ {
		<-reqCh
	}

	require.NoError(t, cm.RecordError("timeout", map[string]string{"provider": "openai"}))
	<-reqCh

	ctx, finish := cm.StartRequest(context.Background(), "embeddings")
	assert.NotNil(t, ctx)
	finish()
	select {
	case <-reqCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CustomMonitor StartRequest metric")
	}

	// Verify formatting helpers edge cases.
	line := cm.formatInfluxDBLine(InfluxDBLineProtocol{
		Measurement: "sys",
		Tags:        map[string]string{"host": "a"},
		Fields: map[string]interface{}{
			"s": "val",
			"f": 1.25,
			"i": int64(42),
			"b": true,
			"d": uint8(7),
		},
		Timestamp: now,
	})
	assert.True(t, strings.HasPrefix(line, "sys,host=a "))
	assert.Contains(t, line, `s="val"`)
	assert.Contains(t, line, "i=42i")
	assert.Contains(t, line, "b=true")

	statsdLine := cm.formatStatsDLine(StatsDMetric{
		Name:       "req.lat",
		Value:      12.5,
		Type:       "ms",
		SampleRate: 0.5,
		Tags:       []string{"env:prod", "tier:gold"},
	})
	assert.Equal(t, "req.lat:12.5|ms|@0.5|#env:prod,tier:gold", statsdLine)
	assert.Equal(t, "g", cm.convertToStatsDType(MetricType("other")))

	assert.NoError(t, cm.Flush())
	assert.NoError(t, cm.Close())

	mu.Lock()
	assert.Equal(t, "tok-123", receivedAuth)
	assert.NotEmpty(t, receivedBodies)
	assert.NotEmpty(t, receivedCTs)
	mu.Unlock()

	// Error status code from custom endpoint propagates error.
	statusCode.Store(http.StatusBadGateway)
	assert.Error(t, cm.RecordMetric(sampleMetrics[0]))
	<-reqCh
	assert.Error(t, cm.RecordRequestMetrics(&RequestMetrics{
		Provider: "openai",
		Model:    "gpt-5.4",
	}))
	<-reqCh
}

func TestMonitoringManager_MultiBackendFanOutAndErrors(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Constructor validation error branches.
	_, err := NewMonitoringManager(&MonitoringConfig{
		Enabled: true,
		Datadog: &DatadogConfig{Enabled: true, APIKey: ""},
	}, logger)
	require.Error(t, err)

	_, err = NewMonitoringManager(&MonitoringConfig{
		Enabled:       true,
		OpenTelemetry: &OpenTelemetryConfig{Enabled: true, Endpoint: ""},
	}, logger)
	require.Error(t, err)

	_, err = NewMonitoringManager(&MonitoringConfig{
		Enabled:        true,
		CustomEndpoint: &CustomEndpointConfig{Enabled: true, URL: ""},
	}, logger)
	require.Error(t, err)

	// Spin up local HTTP sink for Datadog + Custom endpoints.
	var sinkStatus atomic.Int32
	sinkStatus.Store(http.StatusOK)

	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(int(sinkStatus.Load()))
	}))
	defer sink.Close()

	prom, err := NewPrometheusMonitor(&PrometheusConfig{
		Enabled:             true,
		Namespace:           "ogem_fanout",
		Subsystem:           "test",
		MaxLabelCardinality: 2,
	}, logger)
	require.NoError(t, err)

	dd, err := NewDatadogMonitor(&DatadogConfig{
		Enabled: true,
		APIKey:  "test-dd",
		Service: "ogem",
		Env:     "test",
		Version: "1.0.0",
	}, logger)
	require.NoError(t, err)
	dd.baseURL = sink.URL

	otelMon, _ := newInMemoryOTelMonitor(t)

	cm, err := NewCustomMonitor(&CustomEndpointConfig{
		Enabled: true,
		URL:     sink.URL + "/custom",
		Format:  "json",
	}, logger)
	require.NoError(t, err)

	mgr := &MonitoringManager{
		config:     &MonitoringConfig{Enabled: true},
		prometheus: prom,
		datadog:    dd,
		otel:       otelMon,
		custom:     cm,
		logger:     logger,
	}

	// Fan-out RecordMetric across all 4 backends (counter, gauge, histogram).
	for _, m := range []*Metric{
		{Name: "fanout_counter", Type: MetricTypeCounter, Value: 1, Labels: map[string]string{"k": "v"}, Timestamp: time.Now()},
		{Name: "fanout_gauge", Type: MetricTypeGauge, Value: 10, Labels: map[string]string{"k": "v"}, Timestamp: time.Now()},
		{Name: "fanout_hist", Type: MetricTypeHistogram, Value: 0.2, Labels: map[string]string{"k": "v"}, Timestamp: time.Now()},
	} {
		require.NoError(t, mgr.RecordMetric(m))
	}
	// Repeat gauge/histogram/summary on Prometheus to cover cached collector path + summary path.
	require.NoError(t, prom.RecordMetric(&Metric{Name: "fanout_gauge", Type: MetricTypeGauge, Value: 12, Labels: map[string]string{"k": "v"}}))
	require.NoError(t, prom.RecordMetric(&Metric{Name: "fanout_hist", Type: MetricTypeHistogram, Value: 0.3, Labels: map[string]string{"k": "v"}}))
	require.NoError(t, prom.RecordMetric(&Metric{Name: "fanout_summary", Type: MetricTypeSummary, Value: 0.4, Labels: map[string]string{"k": "v"}}))
	require.NoError(t, prom.RecordMetric(&Metric{Name: "fanout_summary", Type: MetricTypeSummary, Value: 0.5, Labels: map[string]string{"k": "v"}}))

	// Fan-out RecordRequestMetrics across all 4 backends.
	require.NoError(t, mgr.RecordRequestMetrics(&RequestMetrics{
		Provider:     "openai",
		Model:        "gpt-5.4",
		Endpoint:     "/v1/chat/completions",
		Method:       http.MethodPost,
		StatusCode:   http.StatusOK,
		Duration:     40 * time.Millisecond,
		InputTokens:  30,
		OutputTokens: 20,
		TotalTokens:  50,
		Cost:         0.001,
		UserID:       "u1",
		TeamID:       "t1",
		CacheHit:     true,
	}))

	// Fan-out RecordError and StartRequest across all 4 backends.
	require.NoError(t, mgr.RecordError("test_err", map[string]string{"provider": "openai"}))
	ctx, finish := mgr.StartRequest(context.Background(), "fanout_op")
	assert.NotNil(t, ctx)
	finish()

	// Middleware with failing downstream sink exercises warning log path cleanly.
	sinkStatus.Store(http.StatusInternalServerError)
	mw := mgr.Middleware()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/files/file-123/content", nil)
	mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		rc := http.NewResponseController(w)
		_ = rc.Flush()
	})).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusCreated, rec.Code)

	// Error aggregation across backends when sink returns 500 and OTel gets unsupported Summary.
	assert.Error(t, mgr.RecordMetric(&Metric{Name: "err_agg", Type: MetricTypeSummary, Value: 1, Timestamp: time.Now()}))
	assert.Error(t, mgr.RecordRequestMetrics(&RequestMetrics{Provider: "openai", Model: "gpt-5.4"}))
	assert.Error(t, mgr.RecordError("err_agg", nil))
	assert.Error(t, mgr.RecordHealthMetrics(&HealthMetrics{CPUUsage: 10}))

	// Give any async Datadog/Custom goroutines a brief moment to finish before closing sink.
	time.Sleep(50 * time.Millisecond)

	// Flush & Close across all 4 backends.
	require.NoError(t, mgr.Flush())
	require.NoError(t, mgr.Close())
}
