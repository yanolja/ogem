package monitoring

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// MetricType represents different types of metrics
type MetricType string

const (
	MetricTypeCounter   MetricType = "counter"
	MetricTypeGauge     MetricType = "gauge"
	MetricTypeHistogram MetricType = "histogram"
	MetricTypeSummary   MetricType = "summary"
)

// MonitoringConfig represents monitoring configuration
type MonitoringConfig struct {
	// Enable monitoring
	Enabled bool `yaml:"enabled"`

	// Prometheus configuration
	Prometheus *PrometheusConfig `yaml:"prometheus,omitempty"`

	// Datadog configuration
	Datadog *DatadogConfig `yaml:"datadog,omitempty"`

	// OpenTelemetry configuration
	OpenTelemetry *OpenTelemetryConfig `yaml:"opentelemetry,omitempty"`

	// Custom metrics endpoint
	CustomEndpoint *CustomEndpointConfig `yaml:"custom_endpoint,omitempty"`

	// Batched async telemetry exporters
	Langfuse      *LangfuseExporterConfig   `yaml:"langfuse,omitempty" json:"langfuse,omitempty"`
	ClickHouse    *ClickHouseExporterConfig `yaml:"clickhouse,omitempty" json:"clickhouse,omitempty"`
	S3JSONL       *S3JSONLExporterConfig    `yaml:"s3_jsonl,omitempty" json:"s3_jsonl,omitempty"`
	GCS           *GCSExporterConfig        `yaml:"gcs,omitempty" json:"gcs,omitempty"`
	FOCUS         *FOCUSExporterConfig      `yaml:"focus,omitempty" json:"focus,omitempty"`
	WebhookFanout *WebhookFanoutConfig      `yaml:"webhook_fanout,omitempty" json:"webhook_fanout,omitempty"`
	Braintrust    *BraintrustConfig         `yaml:"braintrust,omitempty" json:"braintrust,omitempty"`
	Helicone      *HeliconeConfig           `yaml:"helicone,omitempty" json:"helicone,omitempty"`
	PostHog       *PostHogConfig            `yaml:"posthog,omitempty" json:"posthog,omitempty"`
	ArizePhoenix  *ArizePhoenixConfig       `yaml:"arize_phoenix,omitempty" json:"arize_phoenix,omitempty"`

	// Sampling rate for traces (0.0 to 1.0)
	TracingSampleRate float64 `yaml:"tracing_sample_rate"`

	// Enable detailed model performance metrics
	DetailedMetrics bool `yaml:"detailed_metrics"`
}

// PrometheusConfig represents Prometheus configuration
type PrometheusConfig struct {
	Enabled             bool   `yaml:"enabled"`
	Port                int    `yaml:"port"`
	Path                string `yaml:"path"`
	Namespace           string `yaml:"namespace"`
	Subsystem           string `yaml:"subsystem"`
	MaxLabelCardinality int    `yaml:"max_label_cardinality,omitempty"`
	IncludeUserLabel    bool   `yaml:"include_user_label,omitempty"`
}

// DatadogConfig represents Datadog configuration
type DatadogConfig struct {
	Enabled bool     `yaml:"enabled"`
	APIKey  string   `yaml:"api_key"`
	AppKey  string   `yaml:"app_key,omitempty"`
	Site    string   `yaml:"site"` // e.g., "datadoghq.com", "datadoghq.eu"
	Service string   `yaml:"service"`
	Env     string   `yaml:"env"`
	Version string   `yaml:"version"`
	Tags    []string `yaml:"tags,omitempty"`
}

// OpenTelemetryConfig represents OpenTelemetry configuration
type OpenTelemetryConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Endpoint       string            `yaml:"endpoint"`
	ServiceName    string            `yaml:"service_name"`
	ServiceVersion string            `yaml:"service_version"`
	Environment    string            `yaml:"environment"`
	Headers        map[string]string `yaml:"headers,omitempty"`
	Insecure       bool              `yaml:"insecure"`
}

// CustomEndpointConfig represents custom metrics endpoint configuration
type CustomEndpointConfig struct {
	Enabled bool              `yaml:"enabled"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers,omitempty"`
	Format  string            `yaml:"format"` // "json", "influxdb", "statsd"
}

// Metric represents a metric with labels
type Metric struct {
	Name      string
	Type      MetricType
	Value     float64
	Labels    map[string]string
	Timestamp time.Time
}

// RequestMetrics represents metrics for a single request
type RequestMetrics struct {
	Provider     string
	Model        string
	Endpoint     string
	Method       string
	StatusCode   int
	Duration     time.Duration
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Cost         float64
	UserID       string
	TeamID       string
	CacheHit     bool
	Error        string
}

// MonitoringManager handles all monitoring integrations
type MonitoringManager struct {
	config       *MonitoringConfig
	prometheus   *PrometheusMonitor
	datadog      *DatadogMonitor
	otel         *OpenTelemetryMonitor
	custom       *CustomMonitor
	exportersMu  sync.RWMutex
	exporters    []ExportSink
	hasExporters atomic.Bool
	logger       *zap.SugaredLogger
}

// Monitor interface for different monitoring backends
type Monitor interface {
	RecordMetric(metric *Metric) error
	RecordRequestMetrics(metrics *RequestMetrics) error
	RecordError(errorMsg string, labels map[string]string) error
	StartRequest(ctx context.Context, operation string) (context.Context, func()) // Returns context and finish function
	Flush() error
	Close() error
}

// NewMonitoringManager creates a new monitoring manager
func NewMonitoringManager(config *MonitoringConfig, logger *zap.SugaredLogger) (*MonitoringManager, error) {
	if !config.Enabled {
		return &MonitoringManager{
			config: config,
			logger: logger,
		}, nil
	}

	manager := &MonitoringManager{
		config: config,
		logger: logger,
	}

	// Initialize Prometheus if enabled
	if config.Prometheus != nil && config.Prometheus.Enabled {
		prometheus, err := NewPrometheusMonitor(config.Prometheus, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Prometheus monitor: %w", err)
		}
		manager.prometheus = prometheus
	}

	// Initialize Datadog if enabled
	if config.Datadog != nil && config.Datadog.Enabled {
		datadog, err := NewDatadogMonitor(config.Datadog, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Datadog monitor: %w", err)
		}
		manager.datadog = datadog
	}

	// Initialize OpenTelemetry if enabled
	if config.OpenTelemetry != nil && config.OpenTelemetry.Enabled {
		otel, err := NewOpenTelemetryMonitor(config.OpenTelemetry, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize OpenTelemetry monitor: %w", err)
		}
		manager.otel = otel
	}

	// Initialize Custom endpoint if enabled
	if config.CustomEndpoint != nil && config.CustomEndpoint.Enabled {
		custom, err := NewCustomMonitor(config.CustomEndpoint, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize custom monitor: %w", err)
		}
		manager.custom = custom
	}

	// Initialize optional batched telemetry exporters
	if config.Langfuse != nil && config.Langfuse.Enabled {
		exp, err := NewLangfuseExporter(*config.Langfuse, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize Langfuse exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.ClickHouse != nil && config.ClickHouse.Enabled {
		exp, err := NewClickHouseExporter(*config.ClickHouse, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize ClickHouse exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.S3JSONL != nil && config.S3JSONL.Enabled {
		exp, err := NewS3JSONLExporter(*config.S3JSONL, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize S3 JSONL exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.GCS != nil && config.GCS.Enabled {
		exp, err := NewGCSExporter(*config.GCS, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize GCS exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.FOCUS != nil && config.FOCUS.Enabled {
		exp, err := NewFOCUSExporter(*config.FOCUS, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize FOCUS exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.WebhookFanout != nil && config.WebhookFanout.Enabled {
		exp, err := NewWebhookFanout(*config.WebhookFanout, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize webhook fanout exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.Braintrust != nil && config.Braintrust.Enabled {
		exp, err := NewBraintrustExporter(*config.Braintrust, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize Braintrust exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.Helicone != nil && config.Helicone.Enabled {
		exp, err := NewHeliconeExporter(*config.Helicone, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize Helicone exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.PostHog != nil && config.PostHog.Enabled {
		exp, err := NewPostHogExporter(*config.PostHog, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize PostHog exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	if config.ArizePhoenix != nil && config.ArizePhoenix.Enabled {
		exp, err := NewArizePhoenixExporter(*config.ArizePhoenix, logger)
		if err != nil {
			_ = manager.Close()
			return nil, fmt.Errorf("failed to initialize Arize Phoenix exporter: %w", err)
		}
		manager.exporters = append(manager.exporters, exp)
	}
	manager.hasExporters.Store(len(manager.exporters) > 0)

	return manager, nil
}

// Exporters returns a snapshot of registered ExportSinks.
func (m *MonitoringManager) Exporters() []ExportSink {
	if m == nil {
		return nil
	}
	m.exportersMu.RLock()
	out := append([]ExportSink(nil), m.exporters...)
	m.exportersMu.RUnlock()
	return out
}

// ExportRecord fans out an ExportRecord non-blockingly to every registered ExportSink.
func (m *MonitoringManager) ExportRecord(rec ExportRecord) {
	if m == nil || m.config == nil || !m.config.Enabled || !m.hasExporters.Load() {
		return
	}
	m.exportersMu.RLock()
	for _, sink := range m.exporters {
		sink.Enqueue(rec)
	}
	m.exportersMu.RUnlock()
}

// RecordMetric records a metric across all enabled monitors
func (m *MonitoringManager) RecordMetric(metric *Metric) error {
	if !m.config.Enabled {
		return nil
	}

	var errs []error

	if m.prometheus != nil {
		if err := m.prometheus.RecordMetric(metric); err != nil {
			errs = append(errs, fmt.Errorf("prometheus: %w", err))
		}
	}

	if m.datadog != nil {
		if err := m.datadog.RecordMetric(metric); err != nil {
			errs = append(errs, fmt.Errorf("datadog: %w", err))
		}
	}

	if m.otel != nil {
		if err := m.otel.RecordMetric(metric); err != nil {
			errs = append(errs, fmt.Errorf("opentelemetry: %w", err))
		}
	}

	if m.custom != nil {
		if err := m.custom.RecordMetric(metric); err != nil {
			errs = append(errs, fmt.Errorf("custom: %w", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("monitoring errors: %v", errs)
	}

	return nil
}

// RecordRequestMetrics records request metrics across all enabled monitors
func (m *MonitoringManager) RecordRequestMetrics(metrics *RequestMetrics) error {
	if !m.config.Enabled {
		return nil
	}

	var errs []error

	if m.prometheus != nil {
		if err := m.prometheus.RecordRequestMetrics(metrics); err != nil {
			errs = append(errs, fmt.Errorf("prometheus: %w", err))
		}
	}

	if m.datadog != nil {
		if err := m.datadog.RecordRequestMetrics(metrics); err != nil {
			errs = append(errs, fmt.Errorf("datadog: %w", err))
		}
	}

	if m.otel != nil {
		if err := m.otel.RecordRequestMetrics(metrics); err != nil {
			errs = append(errs, fmt.Errorf("opentelemetry: %w", err))
		}
	}

	if m.custom != nil {
		if err := m.custom.RecordRequestMetrics(metrics); err != nil {
			errs = append(errs, fmt.Errorf("custom: %w", err))
		}
	}

	if m.hasExporters.Load() {
		rec := ExportRecordFromRequestMetrics(metrics)
		m.exportersMu.RLock()
		for _, sink := range m.exporters {
			sink.Enqueue(rec)
		}
		m.exportersMu.RUnlock()
	}

	if len(errs) > 0 {
		return fmt.Errorf("monitoring errors: %v", errs)
	}

	return nil
}

// RecordError records an error across all enabled monitors
func (m *MonitoringManager) RecordError(errorMsg string, labels map[string]string) error {
	if !m.config.Enabled {
		return nil
	}

	var errs []error

	if m.prometheus != nil {
		if err := m.prometheus.RecordError(errorMsg, labels); err != nil {
			errs = append(errs, fmt.Errorf("prometheus: %w", err))
		}
	}

	if m.datadog != nil {
		if err := m.datadog.RecordError(errorMsg, labels); err != nil {
			errs = append(errs, fmt.Errorf("datadog: %w", err))
		}
	}

	if m.otel != nil {
		if err := m.otel.RecordError(errorMsg, labels); err != nil {
			errs = append(errs, fmt.Errorf("opentelemetry: %w", err))
		}
	}

	if m.custom != nil {
		if err := m.custom.RecordError(errorMsg, labels); err != nil {
			errs = append(errs, fmt.Errorf("custom: %w", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("monitoring errors: %v", errs)
	}

	return nil
}

// StartRequest starts request tracing across all enabled monitors
func (m *MonitoringManager) StartRequest(ctx context.Context, operation string) (context.Context, func()) {
	if !m.config.Enabled {
		return ctx, noopFinish
	}

	// Fast path when only Prometheus is active (common production configuration).
	if m.datadog == nil && m.otel == nil && m.custom == nil {
		if m.prometheus != nil {
			return m.prometheus.StartRequest(ctx, operation)
		}
		return ctx, noopFinish
	}

	var finishFuncs [4]func()
	n := 0

	if m.prometheus != nil {
		newCtx, finish := m.prometheus.StartRequest(ctx, operation)
		ctx = newCtx
		finishFuncs[n] = finish
		n++
	}

	if m.datadog != nil {
		newCtx, finish := m.datadog.StartRequest(ctx, operation)
		ctx = newCtx
		finishFuncs[n] = finish
		n++
	}

	if m.otel != nil {
		newCtx, finish := m.otel.StartRequest(ctx, operation)
		ctx = newCtx
		finishFuncs[n] = finish
		n++
	}

	if m.custom != nil {
		newCtx, finish := m.custom.StartRequest(ctx, operation)
		ctx = newCtx
		finishFuncs[n] = finish
		n++
	}

	if n == 0 {
		return ctx, noopFinish
	}
	if n == 1 {
		return ctx, finishFuncs[0]
	}

	fns := finishFuncs
	count := n
	return ctx, func() {
		for i := 0; i < count; i++ {
			fns[i]()
		}
	}
}

// Middleware creates HTTP middleware for request monitoring
func (m *MonitoringManager) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !m.config.Enabled {
				next.ServeHTTP(w, r)
				return
			}

			start := time.Now()

			// Start request tracing
			ctx, finish := m.StartRequest(r.Context(), r.URL.Path)
			defer finish()

			// Wrap response writer to capture status code
			wrapped := &responseWriterWrapper{ResponseWriter: w, statusCode: 200}

			// Execute request
			next.ServeHTTP(wrapped, r.WithContext(ctx))

			// Record request metrics
			duration := time.Since(start)
			if err := m.RecordRequestMetrics(&RequestMetrics{
				Endpoint:   r.URL.Path,
				Method:     r.Method,
				StatusCode: wrapped.statusCode,
				Duration:   duration,
			}); err != nil && m.logger != nil {
				m.logger.Warnw("Failed to record request metrics", "endpoint", r.URL.Path, "error", err)
			}
		})
	}
}

// responseWriterWrapper wraps http.ResponseWriter to capture status code
// while preserving SSE flushing (http.Flusher) and ResponseController unwrapping.
type responseWriterWrapper struct {
	http.ResponseWriter
	statusCode int
}

var _ http.Flusher = (*responseWriterWrapper)(nil)

func (w *responseWriterWrapper) WriteHeader(statusCode int) {
	w.statusCode = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

// Flush delegates to the underlying ResponseWriter if it implements http.Flusher.
func (w *responseWriterWrapper) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap returns the underlying http.ResponseWriter for http.ResponseController.
func (w *responseWriterWrapper) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Flush flushes all monitors
func (m *MonitoringManager) Flush() error {
	if !m.config.Enabled {
		return nil
	}

	var errs []error

	if m.prometheus != nil {
		if err := m.prometheus.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("prometheus: %w", err))
		}
	}

	if m.datadog != nil {
		if err := m.datadog.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("datadog: %w", err))
		}
	}

	if m.otel != nil {
		if err := m.otel.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("opentelemetry: %w", err))
		}
	}

	if m.custom != nil {
		if err := m.custom.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("custom: %w", err))
		}
	}

	if sinks := m.Exporters(); len(sinks) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		for _, sink := range sinks {
			if err := sink.Flush(ctx); err != nil {
				errs = append(errs, fmt.Errorf("exporter %s: %w", sink.Name(), err))
			}
		}
		cancel()
	}

	if len(errs) > 0 {
		return fmt.Errorf("monitoring flush errors: %v", errs)
	}

	return nil
}

// Shutdown gracefully flushes and shuts down all monitors and async telemetry exporters bounded by ctx.
func (m *MonitoringManager) Shutdown(ctx context.Context) error {
	if m == nil || m.config == nil || !m.config.Enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var errs []error

	if m.prometheus != nil {
		if err := m.prometheus.Close(); err != nil {
			errs = append(errs, fmt.Errorf("prometheus: %w", err))
		}
	}

	if m.datadog != nil {
		if err := m.datadog.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("datadog: %w", err))
		}
	}

	if m.otel != nil {
		if err := m.otel.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("opentelemetry: %w", err))
		}
	}

	if m.custom != nil {
		if err := m.custom.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("custom: %w", err))
		}
	}

	for _, sink := range m.Exporters() {
		if err := sink.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("exporter %s: %w", sink.Name(), err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("monitoring close errors: %v", errs)
	}

	return nil
}

// Close closes all monitors and registered exporters.
func (m *MonitoringManager) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return m.Shutdown(ctx)
}

// GetPrometheusHandler returns the Prometheus metrics handler if enabled
func (m *MonitoringManager) GetPrometheusHandler() http.Handler {
	if m.prometheus != nil {
		return m.prometheus.GetHandler()
	}
	return nil
}

// DefaultMonitoringConfig returns a default monitoring configuration
func DefaultMonitoringConfig() *MonitoringConfig {
	return &MonitoringConfig{
		Enabled: true,
		Prometheus: &PrometheusConfig{
			Enabled:   true,
			Port:      9090,
			Path:      "/metrics",
			Namespace: "ogem",
			Subsystem: "proxy",
		},
		TracingSampleRate: 0.1, // 10% sampling
		DetailedMetrics:   true,
	}
}

// HealthMetrics represents system health metrics
type HealthMetrics struct {
	CPUUsage    float64
	MemoryUsage float64
	DiskUsage   float64
	Uptime      time.Duration
	Version     string
}

// RecordHealthMetrics records system health metrics
func (m *MonitoringManager) RecordHealthMetrics(health *HealthMetrics) error {
	if !m.config.Enabled {
		return nil
	}

	metrics := []*Metric{
		{
			Name:      "system_cpu_usage",
			Type:      MetricTypeGauge,
			Value:     health.CPUUsage,
			Timestamp: time.Now(),
		},
		{
			Name:      "system_memory_usage",
			Type:      MetricTypeGauge,
			Value:     health.MemoryUsage,
			Timestamp: time.Now(),
		},
		{
			Name:      "system_disk_usage",
			Type:      MetricTypeGauge,
			Value:     health.DiskUsage,
			Timestamp: time.Now(),
		},
		{
			Name:      "system_uptime_seconds",
			Type:      MetricTypeGauge,
			Value:     health.Uptime.Seconds(),
			Timestamp: time.Now(),
		},
	}

	for _, metric := range metrics {
		if err := m.RecordMetric(metric); err != nil {
			return err
		}
	}

	return nil
}
