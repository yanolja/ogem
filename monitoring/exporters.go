package monitoring

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/guardrails"
)

const (
	defaultExporterBufferSize    = 4096
	defaultExporterBatchSize     = 100
	defaultExporterFlushInterval = 5 * time.Second
	defaultExporterTimeout       = 10 * time.Second
	defaultExporterMaxRetries    = 2
	exporterBaseBackoff          = 50 * time.Millisecond
)

var validSQLIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// ExportRecord is the unified telemetry record exported to external analytics/observability sinks
// (Langfuse, ClickHouse, S3/JSONL) covering both RequestMetrics and SpendLog fields.
type ExportRecord struct {
	ID               string            `json:"id"`
	RequestID        string            `json:"request_id,omitempty"`
	Timestamp        time.Time         `json:"timestamp"`
	OrgID            string            `json:"org_id,omitempty"`
	TeamID           string            `json:"team_id,omitempty"`
	UserID           string            `json:"user_id,omitempty"`
	KeyID            string            `json:"key_id,omitempty"`
	KeyName          string            `json:"key_name,omitempty"`
	Provider         string            `json:"provider"`
	Region           string            `json:"region,omitempty"`
	Model            string            `json:"model"`
	RequestedModel   string            `json:"requested_model,omitempty"`
	Endpoint         string            `json:"endpoint,omitempty"`
	Method           string            `json:"method,omitempty"`
	StatusCode       int               `json:"status_code"`
	LatencyMs        int64             `json:"latency_ms"`
	TTFTMs           int64             `json:"ttft_ms,omitempty"`
	PromptTokens     int64             `json:"prompt_tokens"`
	CompletionTokens int64             `json:"completion_tokens"`
	TotalTokens      int64             `json:"total_tokens"`
	CachedTokens     int64             `json:"cached_tokens,omitempty"`
	CostUSD          float64           `json:"cost_usd"`
	CacheHit         bool              `json:"cache_hit"`
	Stream           bool              `json:"stream,omitempty"`
	ErrorMsg         string            `json:"error_msg,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// ExportRecordFromRequestMetrics converts RequestMetrics into an ExportRecord.
func ExportRecordFromRequestMetrics(m *RequestMetrics) ExportRecord {
	if m == nil {
		return ExportRecord{Timestamp: time.Now().UTC()}
	}
	total := m.TotalTokens
	if total == 0 && (m.InputTokens > 0 || m.OutputTokens > 0) {
		total = m.InputTokens + m.OutputTokens
	}
	return ExportRecord{
		ID:               generateExportID("rec"),
		Timestamp:        time.Now().UTC(),
		TeamID:           m.TeamID,
		UserID:           m.UserID,
		Provider:         m.Provider,
		Model:            m.Model,
		Endpoint:         m.Endpoint,
		Method:           m.Method,
		StatusCode:       m.StatusCode,
		LatencyMs:        m.Duration.Milliseconds(),
		PromptTokens:     m.InputTokens,
		CompletionTokens: m.OutputTokens,
		TotalTokens:      total,
		CostUSD:          m.Cost,
		CacheHit:         m.CacheHit,
		ErrorMsg:         m.Error,
	}
}

// ExporterStats reports runtime counters and buffer state for an ExportSink.
type ExporterStats struct {
	Name          string    `json:"name"`
	Enqueued      int64     `json:"enqueued"`
	Exported      int64     `json:"exported"`
	Dropped       int64     `json:"dropped"`
	FailedBatches int64     `json:"failed_batches"`
	Retries       int64     `json:"retries"`
	BufferLen     int       `json:"buffer_len"`
	BufferCap     int       `json:"buffer_cap"`
	LastError     string    `json:"last_error,omitempty"`
	LastFlushAt   time.Time `json:"last_flush_at,omitempty"`
}

// ExportSink is the non-blocking batched async export interface for request/spend telemetry.
type ExportSink interface {
	Name() string
	Enqueue(record ExportRecord) bool
	Flush(ctx context.Context) error
	Shutdown(ctx context.Context) error
	Stats() ExporterStats
}

// BatchSender transmits one batch of records to a concrete backend.
type BatchSender func(ctx context.Context, batch []ExportRecord) error

// BatchExporterOptions configures BatchExporter buffering, batching, and retry behavior.
type BatchExporterOptions struct {
	Name          string
	BufferSize    int
	BatchSize     int
	FlushInterval time.Duration
	MaxRetries    int
	DropOldest    bool
	Logger        *zap.SugaredLogger
	OnClose       func()
}

type flushRequest struct {
	ctx  context.Context
	done chan error
}

// BatchExporter implements ExportSink using a bounded ring buffer and single background flush loop.
// Enqueue never blocks the caller; drops are tracked atomically via Stats().Dropped.
type BatchExporter struct {
	name          string
	sender        BatchSender
	batchSize     int
	flushInterval time.Duration
	maxRetries    int
	dropOldest    bool
	logger        *zap.SugaredLogger
	onClose       func()

	mu     sync.Mutex
	ring   []ExportRecord
	head   int
	count  int
	closed bool

	notifyCh chan struct{}
	flushCh  chan flushRequest
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	enqueued      atomic.Int64
	exported      atomic.Int64
	dropped       atomic.Int64
	failedBatches atomic.Int64
	retries       atomic.Int64

	statusMu    sync.RWMutex
	lastError   string
	lastFlushAt time.Time
}

var _ ExportSink = (*BatchExporter)(nil)

// NewBatchExporter constructs and starts a non-blocking async BatchExporter.
func NewBatchExporter(opts BatchExporterOptions, sender BatchSender) (*BatchExporter, error) {
	if sender == nil {
		return nil, errors.New("monitoring: batch exporter sender must not be nil")
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "batch_exporter"
	}
	bufSize := opts.BufferSize
	if bufSize <= 0 {
		bufSize = defaultExporterBufferSize
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultExporterBatchSize
	}
	if batchSize > bufSize {
		batchSize = bufSize
	}
	flushInterval := opts.FlushInterval
	if flushInterval <= 0 {
		flushInterval = defaultExporterFlushInterval
	}
	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultExporterMaxRetries
	}

	e := &BatchExporter{
		name:          name,
		sender:        sender,
		batchSize:     batchSize,
		flushInterval: flushInterval,
		maxRetries:    maxRetries,
		dropOldest:    opts.DropOldest,
		logger:        opts.Logger,
		onClose:       opts.OnClose,
		ring:          make([]ExportRecord, bufSize),
		notifyCh:      make(chan struct{}, 1),
		flushCh:       make(chan flushRequest),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	go e.run()
	return e, nil
}

// Name returns the configured exporter name.
func (e *BatchExporter) Name() string {
	if e == nil {
		return ""
	}
	return e.name
}

// Enqueue adds record to the bounded ring buffer without blocking.
// Returns false if the exporter is closed or the ring buffer was full (incrementing Dropped).
func (e *BatchExporter) Enqueue(record ExportRecord) bool {
	if e == nil {
		return false
	}
	if record.ID == "" {
		record.ID = generateExportID("rec")
	}
	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now().UTC()
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		e.dropped.Add(1)
		return false
	}

	if e.count >= len(e.ring) {
		e.dropped.Add(1)
		if e.dropOldest {
			e.ring[e.head] = cloneExportRecord(record)
			e.head = (e.head + 1) % len(e.ring)
			e.enqueued.Add(1)
			e.mu.Unlock()
			e.signalFlush()
			return false
		}
		e.mu.Unlock()
		return false
	}

	tail := (e.head + e.count) % len(e.ring)
	e.ring[tail] = cloneExportRecord(record)
	e.count++
	shouldSignal := e.count >= e.batchSize
	e.mu.Unlock()

	e.enqueued.Add(1)
	if shouldSignal {
		e.signalFlush()
	}
	return true
}

func (e *BatchExporter) signalFlush() {
	select {
	case e.notifyCh <- struct{}{}:
	default:
	}
}

func (e *BatchExporter) popBatch(maxItems int) []ExportRecord {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.count == 0 {
		return nil
	}
	n := e.count
	if maxItems > 0 && n > maxItems {
		n = maxItems
	}
	batch := make([]ExportRecord, n)
	for i := 0; i < n; i++ {
		idx := (e.head + i) % len(e.ring)
		batch[i] = e.ring[idx]
		e.ring[idx] = ExportRecord{}
	}
	e.head = (e.head + n) % len(e.ring)
	e.count -= n
	return batch
}

func (e *BatchExporter) run() {
	defer close(e.doneCh)

	ticker := time.NewTicker(e.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-e.notifyCh:
			for {
				e.mu.Lock()
				hasFullBatch := e.count >= e.batchSize
				e.mu.Unlock()
				if !hasFullBatch {
					break
				}
				batch := e.popBatch(e.batchSize)
				if len(batch) == 0 {
					break
				}
				_ = e.sendWithRetry(context.Background(), batch)
			}

		case <-ticker.C:
			_ = e.drainAll(context.Background())

		case req := <-e.flushCh:
			err := e.drainAll(req.ctx)
			req.done <- err

		case <-e.stopCh:
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = e.drainAll(ctx)
			cancel()
			return
		}
	}
}

func (e *BatchExporter) drainAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var firstErr error
	for {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return firstErr
		}
		batch := e.popBatch(e.batchSize)
		if len(batch) == 0 {
			return firstErr
		}
		if err := e.sendWithRetry(ctx, batch); err != nil && firstErr == nil {
			firstErr = err
		}
	}
}

func (e *BatchExporter) sendWithRetry(ctx context.Context, batch []ExportRecord) error {
	var lastErr error
	backoff := exporterBaseBackoff
	for attempt := 0; attempt <= e.maxRetries; attempt++ {
		if attempt > 0 {
			e.retries.Add(1)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				lastErr = ctx.Err()
				break
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
			backoff = min(backoff*2, 5*time.Second)
		}

		err := e.sender(ctx, batch)
		if err == nil {
			e.exported.Add(int64(len(batch)))
			e.statusMu.Lock()
			e.lastError = ""
			e.lastFlushAt = time.Now().UTC()
			e.statusMu.Unlock()
			return nil
		}
		lastErr = err
		if !isRetriableExportErr(err) {
			break
		}
	}

	e.failedBatches.Add(1)
	e.statusMu.Lock()
	if lastErr != nil {
		e.lastError = lastErr.Error()
	}
	e.statusMu.Unlock()
	if e.logger != nil {
		e.logger.Warnw("Telemetry batch export failed",
			"exporter", e.name,
			"batch_size", len(batch),
			"error", lastErr)
	}
	return lastErr
}

// Flush drains all currently buffered records before returning or ctx expiry.
func (e *BatchExporter) Flush(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req := flushRequest{
		ctx:  ctx,
		done: make(chan error, 1),
	}
	select {
	case e.flushCh <- req:
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown stops accepting new records, flushes remaining buffered records, and releases resources idempotently.
func (e *BatchExporter) Shutdown(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.stopOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		close(e.stopCh)
	})

	var waitErr error
	select {
	case <-e.doneCh:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}
	if e.onClose != nil {
		e.onClose()
	}
	return waitErr
}

// Stats returns a point-in-time snapshot of exporter metrics and ring buffer occupancy.
func (e *BatchExporter) Stats() ExporterStats {
	if e == nil {
		return ExporterStats{}
	}
	e.mu.Lock()
	bufLen := e.count
	bufCap := len(e.ring)
	e.mu.Unlock()

	e.statusMu.RLock()
	lastErr := e.lastError
	lastFlush := e.lastFlushAt
	e.statusMu.RUnlock()

	return ExporterStats{
		Name:          e.name,
		Enqueued:      e.enqueued.Load(),
		Exported:      e.exported.Load(),
		Dropped:       e.dropped.Load(),
		FailedBatches: e.failedBatches.Load(),
		Retries:       e.retries.Load(),
		BufferLen:     bufLen,
		BufferCap:     bufCap,
		LastError:     lastErr,
		LastFlushAt:   lastFlush,
	}
}

type nonRetriableExportError struct {
	err error
}

func (e nonRetriableExportError) Error() string { return e.err.Error() }
func (e nonRetriableExportError) Unwrap() error { return e.err }

func isRetriableExportErr(err error) bool {
	if err == nil {
		return false
	}
	var nonRet nonRetriableExportError
	if errors.As(err, &nonRet) {
		return false
	}
	if errors.Is(err, guardrails.ErrBlockedURL) || errors.Is(err, context.Canceled) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false
	}
	return true
}

func newExporterHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = defaultExporterTimeout
	}
	transport := guardrails.SafeTransport(allowPrivate)
	transport.ResponseHeaderTimeout = timeout
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > guardrails.DefaultMaxRedirects {
				return fmt.Errorf("%w: too many redirects", guardrails.ErrBlockedURL)
			}
			if _, err := guardrails.ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			return nil
		},
	}
	return client, transport
}

func validateHeaders(headers map[string]string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	clean := make(map[string]string, len(headers))
	for k, v := range headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("monitoring: exporter header %q contains invalid control characters", k)
		}
		clean[key] = v
	}
	return clean, nil
}

// ---------------------------------------------------------------------------
// Langfuse Exporter (Ingestion API + OTLP JSON mode)
// ---------------------------------------------------------------------------

// LangfuseExporterConfig configures the batched Langfuse telemetry exporter.
type LangfuseExporterConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint" json:"endpoint"` // e.g. "https://cloud.langfuse.com"
	PublicKey            string            `yaml:"public_key" json:"public_key"`
	SecretKey            string            `yaml:"secret_key" json:"-"`
	Mode                 string            `yaml:"mode,omitempty" json:"mode,omitempty"` // "ingestion" (default) or "otlp"
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewLangfuseExporter constructs a batched async ExportSink targeting Langfuse's
// /api/public/ingestion or /api/public/otel/v1/traces endpoint.
func NewLangfuseExporter(cfg LangfuseExporterConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("monitoring: langfuse endpoint is required")
	}
	if strings.TrimSpace(cfg.PublicKey) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, errors.New("monitoring: langfuse public_key and secret_key are required")
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "ingestion"
	}
	var targetURL string
	switch mode {
	case "ingestion":
		targetURL = endpoint + "/api/public/ingestion"
	case "otlp":
		targetURL = endpoint + "/api/public/otel/v1/traces"
	default:
		return nil, fmt.Errorf("monitoring: unsupported langfuse mode %q (expected ingestion or otlp)", cfg.Mode)
	}

	if _, err := guardrails.ValidateWebhookURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid langfuse endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey+":"+cfg.SecretKey))
	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		var (
			bodyBytes  []byte
			marshalErr error
		)
		if mode == "otlp" {
			bodyBytes, marshalErr = buildLangfuseOTLPPayload(batch)
		} else {
			bodyBytes, marshalErr = buildLangfuseIngestionPayload(batch)
		}
		if marshalErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("marshal langfuse batch: %w", marshalErr)}
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create langfuse request: %w", reqErr)}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// #nosec G704 -- URL validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("langfuse request failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("langfuse returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "langfuse",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

func buildLangfuseIngestionPayload(batch []ExportRecord) ([]byte, error) {
	events := make([]map[string]any, 0, len(batch)*2)
	for _, rec := range batch {
		endTime := rec.Timestamp.UTC()
		startTime := endTime.Add(-time.Duration(rec.LatencyMs) * time.Millisecond)
		traceID := rec.RequestID
		if traceID == "" {
			traceID = rec.ID
		}
		level := "DEFAULT"
		if rec.StatusCode >= 400 || rec.ErrorMsg != "" {
			level = "ERROR"
		}

		meta := map[string]any{
			"provider":    rec.Provider,
			"region":      rec.Region,
			"endpoint":    rec.Endpoint,
			"status_code": rec.StatusCode,
			"cache_hit":   rec.CacheHit,
			"stream":      rec.Stream,
			"org_id":      rec.OrgID,
			"team_id":     rec.TeamID,
			"key_id":      rec.KeyID,
		}
		for k, v := range rec.Metadata {
			meta[k] = v
		}

		events = append(events, map[string]any{
			"id":        "tr_" + rec.ID,
			"type":      "trace-create",
			"timestamp": endTime.Format(time.RFC3339Nano),
			"body": map[string]any{
				"id":        traceID,
				"name":      rec.Endpoint,
				"userId":    rec.UserID,
				"timestamp": startTime.Format(time.RFC3339Nano),
				"metadata":  meta,
			},
		})

		genBody := map[string]any{
			"id":                  "gen_" + rec.ID,
			"traceId":             traceID,
			"name":                rec.Model,
			"model":               rec.Model,
			"startTime":           startTime.Format(time.RFC3339Nano),
			"endTime":             endTime.Format(time.RFC3339Nano),
			"level":               level,
			"statusMessage":       rec.ErrorMsg,
			"calculatedTotalCost": rec.CostUSD,
			"usage": map[string]any{
				"input":  rec.PromptTokens,
				"output": rec.CompletionTokens,
				"total":  rec.TotalTokens,
				"unit":   "TOKENS",
			},
			"metadata": meta,
		}
		if rec.TTFTMs > 0 {
			genBody["completionStartTime"] = startTime.Add(time.Duration(rec.TTFTMs) * time.Millisecond).Format(time.RFC3339Nano)
		}

		events = append(events, map[string]any{
			"id":        "ge_" + rec.ID,
			"type":      "generation-create",
			"timestamp": endTime.Format(time.RFC3339Nano),
			"body":      genBody,
		})
	}
	return json.Marshal(map[string]any{"batch": events})
}

func buildLangfuseOTLPPayload(batch []ExportRecord) ([]byte, error) {
	spans := make([]map[string]any, 0, len(batch))
	for _, rec := range batch {
		end := rec.Timestamp.UTC()
		start := end.Add(-time.Duration(rec.LatencyMs) * time.Millisecond)
		traceHash := sha256.Sum256([]byte(rec.ID + ":" + rec.RequestID))
		traceIDHex := hex.EncodeToString(traceHash[:16])
		spanIDHex := hex.EncodeToString(traceHash[16:24])

		attrs := []map[string]any{
			otlpStringAttr("gen_ai.system", rec.Provider),
			otlpStringAttr("gen_ai.request.model", rec.Model),
			otlpIntAttr("gen_ai.usage.input_tokens", rec.PromptTokens),
			otlpIntAttr("gen_ai.usage.output_tokens", rec.CompletionTokens),
			otlpDoubleAttr("ogem.cost_usd", rec.CostUSD),
			otlpIntAttr("http.status_code", int64(rec.StatusCode)),
			otlpStringAttr("ogem.org_id", rec.OrgID),
			otlpStringAttr("ogem.team_id", rec.TeamID),
			otlpStringAttr("ogem.user_id", rec.UserID),
			otlpStringAttr("ogem.key_id", rec.KeyID),
		}

		spans = append(spans, map[string]any{
			"traceId":           traceIDHex,
			"spanId":            spanIDHex,
			"name":              "ogem.llm." + rec.Model,
			"kind":              3, // SPAN_KIND_CLIENT
			"startTimeUnixNano": fmt.Sprintf("%d", start.UnixNano()),
			"endTimeUnixNano":   fmt.Sprintf("%d", end.UnixNano()),
			"attributes":        attrs,
		})
	}

	payload := map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						otlpStringAttr("service.name", "ogem"),
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{"name": "ogem.monitoring"},
						"spans": spans,
					},
				},
			},
		},
	}
	return json.Marshal(payload)
}

func otlpStringAttr(key, val string) map[string]any {
	return map[string]any{"key": key, "value": map[string]any{"stringValue": val}}
}

func otlpIntAttr(key string, val int64) map[string]any {
	return map[string]any{"key": key, "value": map[string]any{"intValue": fmt.Sprintf("%d", val)}}
}

func otlpDoubleAttr(key string, val float64) map[string]any {
	return map[string]any{"key": key, "value": map[string]any{"doubleValue": val}}
}

// ---------------------------------------------------------------------------
// ClickHouse Exporter (HTTP JSONEachRow insert)
// ---------------------------------------------------------------------------

// ClickHouseExporterConfig configures the batched ClickHouse HTTP JSONEachRow exporter.
type ClickHouseExporterConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint" json:"endpoint"` // e.g. "http://clickhouse:8123"
	Database             string            `yaml:"database,omitempty" json:"database,omitempty"`
	Table                string            `yaml:"table" json:"table"` // e.g. "ogem_spend_logs"
	Username             string            `yaml:"username,omitempty" json:"username,omitempty"`
	Password             string            `yaml:"password,omitempty" json:"-"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewClickHouseExporter constructs a batched async ExportSink performing HTTP JSONEachRow inserts.
func NewClickHouseExporter(cfg ClickHouseExporterConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("monitoring: clickhouse endpoint is required")
	}
	table := strings.TrimSpace(cfg.Table)
	if table == "" {
		table = "ogem_spend_logs"
	}
	if !validSQLIdentifier.MatchString(table) {
		return nil, fmt.Errorf("monitoring: invalid clickhouse table identifier %q", table)
	}
	dbName := strings.TrimSpace(cfg.Database)
	if dbName != "" && !validSQLIdentifier.MatchString(dbName) {
		return nil, fmt.Errorf("monitoring: invalid clickhouse database identifier %q", dbName)
	}

	var queryBuilder strings.Builder
	queryBuilder.WriteString("INSERT INTO ")
	if dbName != "" {
		queryBuilder.WriteString(dbName)
		queryBuilder.WriteByte('.')
	}
	queryBuilder.WriteString(table)
	queryBuilder.WriteString(" FORMAT JSONEachRow")
	insertSQL := queryBuilder.String()
	parsedBase, err := guardrails.ValidateWebhookURL(endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("monitoring: invalid clickhouse endpoint: %w", err)
	}
	q := parsedBase.Query()
	q.Set("query", insertSQL)
	parsedBase.RawQuery = q.Encode()
	targetURL := parsedBase.String()

	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, rec := range batch {
			row := map[string]any{
				"id":                rec.ID,
				"request_id":        rec.RequestID,
				"timestamp":         rec.Timestamp.UTC().Format("2006-01-02 15:04:05.000"),
				"org_id":            rec.OrgID,
				"team_id":           rec.TeamID,
				"user_id":           rec.UserID,
				"key_id":            rec.KeyID,
				"key_name":          rec.KeyName,
				"provider":          rec.Provider,
				"region":            rec.Region,
				"model":             rec.Model,
				"requested_model":   rec.RequestedModel,
				"endpoint":          rec.Endpoint,
				"method":            rec.Method,
				"status_code":       rec.StatusCode,
				"latency_ms":        rec.LatencyMs,
				"ttft_ms":           rec.TTFTMs,
				"prompt_tokens":     rec.PromptTokens,
				"completion_tokens": rec.CompletionTokens,
				"total_tokens":      rec.TotalTokens,
				"cached_tokens":     rec.CachedTokens,
				"cost_usd":          rec.CostUSD,
				"cache_hit":         boolToUint8(rec.CacheHit),
				"stream":            boolToUint8(rec.Stream),
				"error_msg":         rec.ErrorMsg,
			}
			if encErr := enc.Encode(row); encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode clickhouse JSONEachRow: %w", encErr)}
			}
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(buf.Bytes()))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create clickhouse request: %w", reqErr)}
		}
		req.Header.Set("Content-Type", "application/x-ndjson")
		if cfg.Username != "" {
			req.Header.Set("X-ClickHouse-User", cfg.Username)
		}
		if cfg.Password != "" {
			req.Header.Set("X-ClickHouse-Key", cfg.Password)
		}
		if dbName != "" {
			req.Header.Set("X-ClickHouse-Database", dbName)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// #nosec G704 -- URL validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("clickhouse insert failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("clickhouse returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "clickhouse",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

func boolToUint8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// JSONL / S3-Compatible HTTP PUT Exporter
// ---------------------------------------------------------------------------

// S3JSONLExporterConfig configures a batched JSONL HTTP PUT exporter compatible with
// Amazon S3, MinIO, Cloudflare R2, and generic HTTP PUT object gateways.
type S3JSONLExporterConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint" json:"endpoint"` // e.g. "https://s3.us-east-1.amazonaws.com" or MinIO URL
	Bucket               string            `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	Prefix               string            `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Region               string            `yaml:"region,omitempty" json:"region,omitempty"`
	AccessKeyID          string            `yaml:"access_key_id,omitempty" json:"access_key_id,omitempty"`
	SecretAccessKey      string            `yaml:"secret_access_key,omitempty" json:"-"`
	SessionToken         string            `yaml:"session_token,omitempty" json:"-"`
	BearerToken          string            `yaml:"bearer_token,omitempty" json:"-"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewS3JSONLExporter constructs a batched async ExportSink that writes NDJSON/JSONL batches
// via HTTP PUT (with optional AWS SigV4 signing when AccessKeyID and SecretAccessKey are set).
func NewS3JSONLExporter(cfg S3JSONLExporterConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("monitoring: s3/jsonl exporter endpoint is required")
	}
	if _, err := guardrails.ValidateWebhookURL(endpoint, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid s3/jsonl exporter endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}

	useSigV4 := strings.TrimSpace(cfg.AccessKeyID) != "" && strings.TrimSpace(cfg.SecretAccessKey) != ""
	var signer *v4.Signer
	if useSigV4 {
		signer = v4.NewSigner()
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	var batchSeq atomic.Uint64

	sender := func(ctx context.Context, batch []ExportRecord) error {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, rec := range batch {
			if encErr := enc.Encode(rec); encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode jsonl record: %w", encErr)}
			}
		}
		payload := buf.Bytes()
		now := time.Now().UTC()
		seq := batchSeq.Add(1)

		var pathParts []string
		if bucket != "" {
			pathParts = append(pathParts, url.PathEscape(bucket))
		}
		if prefix != "" {
			for _, seg := range strings.Split(prefix, "/") {
				if seg != "" {
					pathParts = append(pathParts, url.PathEscape(seg))
				}
			}
		}
		pathParts = append(pathParts,
			now.Format("2006"),
			now.Format("01"),
			now.Format("02"),
			fmt.Sprintf("%d-%d.jsonl", now.UnixMilli(), seq),
		)
		targetURL := endpoint + "/" + strings.Join(pathParts, "/")

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(payload))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create jsonl PUT request: %w", reqErr)}
		}
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if cfg.BearerToken != "" && !useSigV4 {
			req.Header.Set("Authorization", "Bearer "+cfg.BearerToken)
		}

		if useSigV4 {
			sum := sha256.Sum256(payload)
			payloadHash := hex.EncodeToString(sum[:])
			req.Header.Set("X-Amz-Content-Sha256", payloadHash)
			creds := aws.Credentials{
				AccessKeyID:     cfg.AccessKeyID,
				SecretAccessKey: cfg.SecretAccessKey,
				SessionToken:    cfg.SessionToken,
			}
			if signErr := signer.SignHTTP(ctx, creds, req, payloadHash, "s3", region, now); signErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("sign s3 PUT request: %w", signErr)}
			}
		}

		// #nosec G704 -- URL validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("s3/jsonl PUT failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("s3/jsonl endpoint returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "s3_jsonl",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

func cloneExportRecord(rec ExportRecord) ExportRecord {
	cp := rec
	if rec.Metadata != nil {
		cp.Metadata = make(map[string]string, len(rec.Metadata))
		for k, v := range rec.Metadata {
			cp.Metadata[k] = v
		}
	}
	return cp
}

func generateExportID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixNano(), hex.EncodeToString(buf))
}
