package monitoring

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

const (
	defaultMaxLabelCardinality = 256
	maxLabelValueLength        = 128
	overflowLabelValue         = "_other"
	aggregateUserLabelValue    = "aggregate"
	maxMetricSeriesCache       = 4096
)

type requestMetricKey struct {
	provider   string
	model      string
	endpoint   string
	method     string
	statusCode string
	userID     string
	teamID     string
}

type cachedReqSeries struct {
	reqCounter  prometheus.Counter
	reqDuration prometheus.Observer
	providerLat prometheus.Observer
}

type usageMetricKey struct {
	provider string
	model    string
	userID   string
	teamID   string
}

type cachedUsageSeries struct {
	tokensInputOnce  sync.Once
	tokensInput      prometheus.Counter
	tokensOutputOnce sync.Once
	tokensOutput     prometheus.Counter
	tokensTotalOnce  sync.Once
	tokensTotal      prometheus.Counter
	costOnce         sync.Once
	costCounter      prometheus.Counter
}

// labelCardinalityCap bounds the number of distinct values admitted for a Prometheus label,
// mapping any excess values to overflowLabelValue ("_other") to prevent memory blowups.
// Reads are lock-free via an immutable copy-on-write map snapshot; at most max writes occur
// over the lifetime of the limiter.
type labelCardinalityCap struct {
	mu       sync.Mutex
	max      int
	seen     map[string]struct{}
	snapshot atomic.Pointer[map[string]struct{}]
}

func newLabelCardinalityCap(maxValues int) *labelCardinalityCap {
	if maxValues <= 0 {
		maxValues = defaultMaxLabelCardinality
	}
	return &labelCardinalityCap{
		max:  maxValues,
		seen: make(map[string]struct{}),
	}
}

func (c *labelCardinalityCap) bound(value string) string {
	if value == "" {
		return ""
	}
	if len(value) > maxLabelValueLength {
		value = value[:maxLabelValueLength]
	}

	if snap := c.snapshot.Load(); snap != nil {
		if _, ok := (*snap)[value]; ok {
			return value
		}
		if len(*snap) >= c.max {
			return overflowLabelValue
		}
	}

	c.mu.Lock()
	if _, ok := c.seen[value]; ok {
		c.mu.Unlock()
		return value
	}
	if len(c.seen) >= c.max {
		c.mu.Unlock()
		return overflowLabelValue
	}
	c.seen[value] = struct{}{}
	next := make(map[string]struct{}, len(c.seen))
	for k := range c.seen {
		next[k] = struct{}{}
	}
	c.snapshot.Store(&next)
	c.mu.Unlock()
	return value
}

// normalizeEndpointPath strips query strings and collapses dynamic resource IDs so
// per-resource paths (e.g. /v1/files/file-123/content) do not explode Prometheus cardinality.
// Zero-allocation fast path when no segment requires dynamic ID substitution.
func normalizeEndpointPath(path string) string {
	if path == "" {
		return ""
	}
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}

	// Fast pass: inspect segments in-place without allocating unless a dynamic ID is present.
	needsRewrite := false
	prevSeg := ""
	hasPrev := false
	pos := 0
	for pos <= len(path) {
		rel := strings.IndexByte(path[pos:], '/')
		var seg string
		if rel < 0 {
			seg = path[pos:]
		} else {
			seg = path[pos : pos+rel]
		}
		if hasPrev && isDynamicResourceParent(prevSeg) && seg != "" && !isKnownSubresource(seg) {
			needsRewrite = true
			break
		}
		prevSeg = seg
		hasPrev = true
		if rel < 0 {
			break
		}
		pos += rel + 1
	}
	if !needsRewrite {
		return path
	}

	var b strings.Builder
	b.Grow(len(path))
	prevSeg = ""
	hasPrev = false
	pos = 0
	for pos <= len(path) {
		if hasPrev {
			b.WriteByte('/')
		}
		rel := strings.IndexByte(path[pos:], '/')
		var seg string
		if rel < 0 {
			seg = path[pos:]
		} else {
			seg = path[pos : pos+rel]
		}
		if hasPrev && isDynamicResourceParent(prevSeg) && seg != "" && !isKnownSubresource(seg) {
			b.WriteString(":id")
			prevSeg = ":id"
		} else {
			b.WriteString(seg)
			prevSeg = seg
		}
		hasPrev = true
		if rel < 0 {
			break
		}
		pos += rel + 1
	}
	return b.String()
}

func statusCodeString(code int) string {
	switch code {
	case http.StatusOK:
		return "200"
	case http.StatusCreated:
		return "201"
	case http.StatusAccepted:
		return "202"
	case http.StatusNoContent:
		return "204"
	case http.StatusBadRequest:
		return "400"
	case http.StatusUnauthorized:
		return "401"
	case http.StatusForbidden:
		return "403"
	case http.StatusNotFound:
		return "404"
	case http.StatusMethodNotAllowed:
		return "405"
	case http.StatusRequestTimeout:
		return "408"
	case http.StatusConflict:
		return "409"
	case http.StatusRequestEntityTooLarge:
		return "413"
	case http.StatusUnprocessableEntity:
		return "422"
	case http.StatusTooManyRequests:
		return "429"
	case 499:
		return "499"
	case http.StatusInternalServerError:
		return "500"
	case http.StatusBadGateway:
		return "502"
	case http.StatusServiceUnavailable:
		return "503"
	case http.StatusGatewayTimeout:
		return "504"
	default:
		return strconv.Itoa(code)
	}
}

func isDynamicResourceParent(segment string) bool {
	switch segment {
	case "files", "batches", "models", "tenants", "jobs", "keys", "entries", "threads", "runs", "assistants":
		return true
	default:
		return false
	}
}

func isKnownSubresource(segment string) bool {
	switch segment {
	case "content", "cancel", "events", "checkpoints", "stats", "clear", "config", "state", "strategy":
		return true
	default:
		return false
	}
}

// PrometheusMonitor implements monitoring using Prometheus
type PrometheusMonitor struct {
	config   *PrometheusConfig
	registry *prometheus.Registry
	logger   *zap.SugaredLogger

	// Standard metrics
	requestsTotal     *prometheus.CounterVec
	requestDuration   *prometheus.HistogramVec
	tokensTotal       *prometheus.CounterVec
	costTotal         *prometheus.CounterVec
	errorsTotal       *prometheus.CounterVec
	cacheHitsTotal    *prometheus.CounterVec
	providerLatency   *prometheus.HistogramVec
	activeConnections prometheus.Gauge
	queueSize         prometheus.Gauge

	// Custom metrics map with mutex protection for concurrent access
	mu            sync.RWMutex
	customMetrics map[string]prometheus.Collector

	// Lazily resolved fixed-label counters for response cache hit/miss.
	cacheHitOnce     sync.Once
	cacheHitCounter  prometheus.Counter
	cacheMissOnce    sync.Once
	cacheMissCounter prometheus.Counter

	// Lock-free copy-on-write caches for resolved Prometheus Counter/Observer handles,
	// eliminating per-request WithLabelValues label hashing and RWMutex contention.
	reqSeriesMu     sync.Mutex
	reqSeries       map[requestMetricKey]*cachedReqSeries
	reqSeriesSnap   atomic.Pointer[map[requestMetricKey]*cachedReqSeries]
	usageSeriesMu   sync.Mutex
	usageSeries     map[usageMetricKey]*cachedUsageSeries
	usageSeriesSnap atomic.Pointer[map[usageMetricKey]*cachedUsageSeries]

	// Bounded cardinality limiters for high-cardinality labels
	endpointCap  *labelCardinalityCap
	modelCap     *labelCardinalityCap
	userCap      *labelCardinalityCap
	teamCap      *labelCardinalityCap
	errorTypeCap *labelCardinalityCap
}

// NewPrometheusMonitor creates a new Prometheus monitor
func NewPrometheusMonitor(config *PrometheusConfig, logger *zap.SugaredLogger) (*PrometheusMonitor, error) {
	registry := prometheus.NewRegistry()

	maxCard := config.MaxLabelCardinality
	if maxCard <= 0 {
		maxCard = defaultMaxLabelCardinality
	}

	pm := &PrometheusMonitor{
		config:        config,
		registry:      registry,
		logger:        logger,
		customMetrics: make(map[string]prometheus.Collector),
		reqSeries:     make(map[requestMetricKey]*cachedReqSeries),
		usageSeries:   make(map[usageMetricKey]*cachedUsageSeries),
		endpointCap:   newLabelCardinalityCap(maxCard),
		modelCap:      newLabelCardinalityCap(maxCard),
		userCap:       newLabelCardinalityCap(maxCard),
		teamCap:       newLabelCardinalityCap(maxCard),
		errorTypeCap:  newLabelCardinalityCap(maxCard),
	}

	// Initialize standard metrics
	if err := pm.initializeMetrics(); err != nil {
		return nil, fmt.Errorf("failed to initialize metrics: %w", err)
	}

	return pm, nil
}

// initializeMetrics initializes all Prometheus metrics
func (p *PrometheusMonitor) initializeMetrics() error {
	namespace := p.config.Namespace
	subsystem := p.config.Subsystem

	// Request metrics
	p.requestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "requests_total",
			Help:      "Total number of requests",
		},
		[]string{"provider", "model", "endpoint", "method", "status_code", "user_id", "team_id"},
	)

	p.requestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "request_duration_seconds",
			Help:      "Request duration in seconds",
			Buckets:   prometheus.DefBuckets,
		},
		[]string{"provider", "model", "endpoint", "method"},
	)

	// Token metrics
	p.tokensTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "tokens_total",
			Help:      "Total number of tokens processed",
		},
		[]string{"provider", "model", "type", "user_id", "team_id"}, // type: input, output, total
	)

	// Cost metrics
	p.costTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "cost_total",
			Help:      "Total cost of requests",
		},
		[]string{"provider", "model", "user_id", "team_id"},
	)

	// Error metrics
	p.errorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "errors_total",
			Help:      "Total number of errors",
		},
		[]string{"provider", "model", "endpoint", "error_type"},
	)

	// Cache metrics
	p.cacheHitsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "cache_hits_total",
			Help:      "Total number of cache hits",
		},
		[]string{"cache_type", "hit"}, // hit: true, false
	)

	// Provider latency
	p.providerLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "provider_latency_seconds",
			Help:      "Provider response latency in seconds",
			Buckets:   []float64{0.1, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0},
		},
		[]string{"provider", "model"},
	)

	// System metrics
	p.activeConnections = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "active_connections",
			Help:      "Number of active connections",
		},
	)

	p.queueSize = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "queue_size",
			Help:      "Current queue size",
		},
	)

	// Register all metrics
	collectors := []prometheus.Collector{
		p.requestsTotal,
		p.requestDuration,
		p.tokensTotal,
		p.costTotal,
		p.errorsTotal,
		p.cacheHitsTotal,
		p.providerLatency,
		p.activeConnections,
		p.queueSize,
	}

	for _, collector := range collectors {
		if err := p.registry.Register(collector); err != nil {
			return fmt.Errorf("failed to register metric: %w", err)
		}
	}

	return nil
}

// RecordMetric records a custom metric
func (p *PrometheusMonitor) RecordMetric(metric *Metric) error {
	switch metric.Type {
	case MetricTypeCounter:
		return p.recordCounter(metric)
	case MetricTypeGauge:
		return p.recordGauge(metric)
	case MetricTypeHistogram:
		return p.recordHistogram(metric)
	case MetricTypeSummary:
		return p.recordSummary(metric)
	default:
		return fmt.Errorf("unsupported metric type: %s", metric.Type)
	}
}

// recordCounter records a counter metric
func (p *PrometheusMonitor) recordCounter(metric *Metric) error {
	p.mu.RLock()
	collector, exists := p.customMetrics[metric.Name]
	p.mu.RUnlock()

	if exists {
		if counter, ok := collector.(*prometheus.CounterVec); ok {
			counter.With(metric.Labels).Add(metric.Value)
			return nil
		}
	}

	// Double-check locking pattern to prevent duplicate registration
	p.mu.Lock()
	defer p.mu.Unlock()

	// Check again after acquiring write lock
	if collector, exists := p.customMetrics[metric.Name]; exists {
		if counter, ok := collector.(*prometheus.CounterVec); ok {
			counter.With(metric.Labels).Add(metric.Value)
			return nil
		}
	}

	// Create new counter
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: p.config.Namespace,
			Subsystem: p.config.Subsystem,
			Name:      metric.Name,
			Help:      fmt.Sprintf("Custom counter metric: %s", metric.Name),
		},
		getLabelNames(metric.Labels),
	)

	if err := p.registry.Register(counter); err != nil {
		return fmt.Errorf("failed to register counter %s: %w", metric.Name, err)
	}

	p.customMetrics[metric.Name] = counter
	counter.With(metric.Labels).Add(metric.Value)

	return nil
}

// recordGauge records a gauge metric
func (p *PrometheusMonitor) recordGauge(metric *Metric) error {
	p.mu.RLock()
	collector, exists := p.customMetrics[metric.Name]
	p.mu.RUnlock()

	if exists {
		if gauge, ok := collector.(*prometheus.GaugeVec); ok {
			gauge.With(metric.Labels).Set(metric.Value)
			return nil
		}
	}

	// Double-check locking pattern to prevent duplicate registration
	p.mu.Lock()
	defer p.mu.Unlock()

	// Check again after acquiring write lock
	if collector, exists := p.customMetrics[metric.Name]; exists {
		if gauge, ok := collector.(*prometheus.GaugeVec); ok {
			gauge.With(metric.Labels).Set(metric.Value)
			return nil
		}
	}

	// Create new gauge
	gauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: p.config.Namespace,
			Subsystem: p.config.Subsystem,
			Name:      metric.Name,
			Help:      fmt.Sprintf("Custom gauge metric: %s", metric.Name),
		},
		getLabelNames(metric.Labels),
	)

	if err := p.registry.Register(gauge); err != nil {
		return fmt.Errorf("failed to register gauge %s: %w", metric.Name, err)
	}

	p.customMetrics[metric.Name] = gauge
	gauge.With(metric.Labels).Set(metric.Value)

	return nil
}

// recordHistogram records a histogram metric
func (p *PrometheusMonitor) recordHistogram(metric *Metric) error {
	p.mu.RLock()
	collector, exists := p.customMetrics[metric.Name]
	p.mu.RUnlock()

	if exists {
		if histogram, ok := collector.(*prometheus.HistogramVec); ok {
			histogram.With(metric.Labels).Observe(metric.Value)
			return nil
		}
	}

	// Double-check locking pattern to prevent duplicate registration
	p.mu.Lock()
	defer p.mu.Unlock()

	// Check again after acquiring write lock
	if collector, exists := p.customMetrics[metric.Name]; exists {
		if histogram, ok := collector.(*prometheus.HistogramVec); ok {
			histogram.With(metric.Labels).Observe(metric.Value)
			return nil
		}
	}

	// Create new histogram
	histogram := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: p.config.Namespace,
			Subsystem: p.config.Subsystem,
			Name:      metric.Name,
			Help:      fmt.Sprintf("Custom histogram metric: %s", metric.Name),
			Buckets:   prometheus.DefBuckets,
		},
		getLabelNames(metric.Labels),
	)

	if err := p.registry.Register(histogram); err != nil {
		return fmt.Errorf("failed to register histogram %s: %w", metric.Name, err)
	}

	p.customMetrics[metric.Name] = histogram
	histogram.With(metric.Labels).Observe(metric.Value)

	return nil
}

// recordSummary records a summary metric
func (p *PrometheusMonitor) recordSummary(metric *Metric) error {
	p.mu.RLock()
	collector, exists := p.customMetrics[metric.Name]
	p.mu.RUnlock()

	if exists {
		if summary, ok := collector.(*prometheus.SummaryVec); ok {
			summary.With(metric.Labels).Observe(metric.Value)
			return nil
		}
	}

	// Double-check locking pattern to prevent duplicate registration
	p.mu.Lock()
	defer p.mu.Unlock()

	// Check again after acquiring write lock
	if collector, exists := p.customMetrics[metric.Name]; exists {
		if summary, ok := collector.(*prometheus.SummaryVec); ok {
			summary.With(metric.Labels).Observe(metric.Value)
			return nil
		}
	}

	// Create new summary
	summary := prometheus.NewSummaryVec(
		prometheus.SummaryOpts{
			Namespace: p.config.Namespace,
			Subsystem: p.config.Subsystem,
			Name:      metric.Name,
			Help:      fmt.Sprintf("Custom summary metric: %s", metric.Name),
		},
		getLabelNames(metric.Labels),
	)

	if err := p.registry.Register(summary); err != nil {
		return fmt.Errorf("failed to register summary %s: %w", metric.Name, err)
	}

	p.customMetrics[metric.Name] = summary
	summary.With(metric.Labels).Observe(metric.Value)

	return nil
}

func (p *PrometheusMonitor) getOrCreateReqSeries(k requestMetricKey) *cachedReqSeries {
	if snap := p.reqSeriesSnap.Load(); snap != nil {
		if entry, ok := (*snap)[k]; ok {
			return entry
		}
		if len(*snap) >= maxMetricSeriesCache {
			return nil
		}
	}

	p.reqSeriesMu.Lock()
	if entry, ok := p.reqSeries[k]; ok {
		p.reqSeriesMu.Unlock()
		return entry
	}
	if len(p.reqSeries) >= maxMetricSeriesCache {
		p.reqSeriesMu.Unlock()
		return nil
	}
	entry := &cachedReqSeries{
		reqCounter: p.requestsTotal.WithLabelValues(
			k.provider, k.model, k.endpoint, k.method, k.statusCode, k.userID, k.teamID,
		),
		reqDuration: p.requestDuration.WithLabelValues(
			k.provider, k.model, k.endpoint, k.method,
		),
	}
	if k.provider != "" {
		entry.providerLat = p.providerLatency.WithLabelValues(k.provider, k.model)
	}
	p.reqSeries[k] = entry
	next := make(map[requestMetricKey]*cachedReqSeries, len(p.reqSeries))
	for mk, mv := range p.reqSeries {
		next[mk] = mv
	}
	p.reqSeriesSnap.Store(&next)
	p.reqSeriesMu.Unlock()
	return entry
}

func (p *PrometheusMonitor) getOrCreateUsageSeries(k usageMetricKey) *cachedUsageSeries {
	if snap := p.usageSeriesSnap.Load(); snap != nil {
		if entry, ok := (*snap)[k]; ok {
			return entry
		}
		if len(*snap) >= maxMetricSeriesCache {
			return nil
		}
	}

	p.usageSeriesMu.Lock()
	if entry, ok := p.usageSeries[k]; ok {
		p.usageSeriesMu.Unlock()
		return entry
	}
	if len(p.usageSeries) >= maxMetricSeriesCache {
		p.usageSeriesMu.Unlock()
		return nil
	}
	entry := &cachedUsageSeries{}
	p.usageSeries[k] = entry
	next := make(map[usageMetricKey]*cachedUsageSeries, len(p.usageSeries))
	for mk, mv := range p.usageSeries {
		next[mk] = mv
	}
	p.usageSeriesSnap.Store(&next)
	p.usageSeriesMu.Unlock()
	return entry
}

// RecordRequestMetrics records request-specific metrics with bounded label cardinality
// using lock-free cached Counter/Observer handles to avoid per-request label hashing and RWMutex contention.
func (p *PrometheusMonitor) RecordRequestMetrics(metrics *RequestMetrics) error {
	model := p.modelCap.bound(metrics.Model)
	endpoint := p.endpointCap.bound(normalizeEndpointPath(metrics.Endpoint))
	userID := aggregateUserLabelValue
	if p.config != nil && p.config.IncludeUserLabel {
		userID = p.userCap.bound(metrics.UserID)
	}
	teamID := p.teamCap.bound(metrics.TeamID)
	statusCode := statusCodeString(metrics.StatusCode)
	durationSecs := metrics.Duration.Seconds()

	reqKey := requestMetricKey{
		provider:   metrics.Provider,
		model:      model,
		endpoint:   endpoint,
		method:     metrics.Method,
		statusCode: statusCode,
		userID:     userID,
		teamID:     teamID,
	}
	if s := p.getOrCreateReqSeries(reqKey); s != nil {
		s.reqCounter.Inc()
		s.reqDuration.Observe(durationSecs)
		if s.providerLat != nil {
			s.providerLat.Observe(durationSecs)
		}
	} else {
		p.requestsTotal.WithLabelValues(
			metrics.Provider, model, endpoint, metrics.Method, statusCode, userID, teamID,
		).Inc()
		p.requestDuration.WithLabelValues(
			metrics.Provider, model, endpoint, metrics.Method,
		).Observe(durationSecs)
		if metrics.Provider != "" {
			p.providerLatency.WithLabelValues(metrics.Provider, model).Observe(durationSecs)
		}
	}

	if metrics.InputTokens > 0 || metrics.OutputTokens > 0 || metrics.TotalTokens > 0 || metrics.Cost > 0 {
		usageKey := usageMetricKey{
			provider: metrics.Provider,
			model:    model,
			userID:   userID,
			teamID:   teamID,
		}
		if u := p.getOrCreateUsageSeries(usageKey); u != nil {
			if metrics.InputTokens > 0 {
				u.tokensInputOnce.Do(func() {
					u.tokensInput = p.tokensTotal.WithLabelValues(metrics.Provider, model, "input", userID, teamID)
				})
				u.tokensInput.Add(float64(metrics.InputTokens))
			}
			if metrics.OutputTokens > 0 {
				u.tokensOutputOnce.Do(func() {
					u.tokensOutput = p.tokensTotal.WithLabelValues(metrics.Provider, model, "output", userID, teamID)
				})
				u.tokensOutput.Add(float64(metrics.OutputTokens))
			}
			if metrics.TotalTokens > 0 {
				u.tokensTotalOnce.Do(func() {
					u.tokensTotal = p.tokensTotal.WithLabelValues(metrics.Provider, model, "total", userID, teamID)
				})
				u.tokensTotal.Add(float64(metrics.TotalTokens))
			}
			if metrics.Cost > 0 {
				u.costOnce.Do(func() {
					u.costCounter = p.costTotal.WithLabelValues(metrics.Provider, model, userID, teamID)
				})
				u.costCounter.Add(metrics.Cost)
			}
		} else {
			if metrics.InputTokens > 0 {
				p.tokensTotal.WithLabelValues(metrics.Provider, model, "input", userID, teamID).Add(float64(metrics.InputTokens))
			}
			if metrics.OutputTokens > 0 {
				p.tokensTotal.WithLabelValues(metrics.Provider, model, "output", userID, teamID).Add(float64(metrics.OutputTokens))
			}
			if metrics.TotalTokens > 0 {
				p.tokensTotal.WithLabelValues(metrics.Provider, model, "total", userID, teamID).Add(float64(metrics.TotalTokens))
			}
			if metrics.Cost > 0 {
				p.costTotal.WithLabelValues(metrics.Provider, model, userID, teamID).Add(metrics.Cost)
			}
		}
	}

	// Record cache hit: ["cache_type", "hit"] via lazily resolved counter (avoids per-request label hashing).
	if metrics.CacheHit {
		p.cacheHitOnce.Do(func() {
			p.cacheHitCounter = p.cacheHitsTotal.WithLabelValues("response", "true")
		})
		p.cacheHitCounter.Inc()
	} else {
		p.cacheMissOnce.Do(func() {
			p.cacheMissCounter = p.cacheHitsTotal.WithLabelValues("response", "false")
		})
		p.cacheMissCounter.Inc()
	}

	return nil
}

// RecordError records error metrics with bounded label cardinality.
func (p *PrometheusMonitor) RecordError(errorMsg string, labels map[string]string) error {
	p.errorsTotal.WithLabelValues(
		getLabel(labels, "provider"),
		p.modelCap.bound(getLabel(labels, "model")),
		p.endpointCap.bound(normalizeEndpointPath(getLabel(labels, "endpoint"))),
		p.errorTypeCap.bound(errorMsg),
	).Inc()
	return nil
}

func noopFinish() {}

// StartRequest starts request tracing (no-op for Prometheus when debug logging is disabled).
func (p *PrometheusMonitor) StartRequest(ctx context.Context, operation string) (context.Context, func()) {
	if p.logger == nil || !p.logger.Desugar().Core().Enabled(zap.DebugLevel) {
		return ctx, noopFinish
	}
	start := time.Now()

	return ctx, func() {
		p.logger.Debugw("Request completed", "operation", operation, "duration", time.Since(start))
	}
}

// GetHandler returns the Prometheus HTTP handler
func (p *PrometheusMonitor) GetHandler() http.Handler {
	return promhttp.HandlerFor(p.registry, promhttp.HandlerOpts{})
}

// UpdateSystemMetrics updates system-level metrics
func (p *PrometheusMonitor) UpdateSystemMetrics(activeConns int, queueSize int) {
	p.activeConnections.Set(float64(activeConns))
	p.queueSize.Set(float64(queueSize))
}

// Flush flushes metrics (no-op for Prometheus)
func (p *PrometheusMonitor) Flush() error {
	return nil
}

// Close closes the monitor (no-op for Prometheus)
func (p *PrometheusMonitor) Close() error {
	return nil
}

// Helper functions

// getLabelNames extracts label names from a labels map
func getLabelNames(labels map[string]string) []string {
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	return names
}

// getLabel safely gets a label value
func getLabel(labels map[string]string, key string) string {
	if labels == nil {
		return ""
	}
	return labels[key]
}
