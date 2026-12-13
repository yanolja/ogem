package billing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	json "github.com/goccy/go-json"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	// DefaultAPIKeyHeader is the default HTTP header carrying the billing callback API key.
	// #nosec G101 -- HTTP header name constant, not a hardcoded credential
	DefaultAPIKeyHeader = "x-internal-api-key"

	// DefaultMetadataHeader is the inbound request header carrying the JSON callback
	// metadata that an API gateway in front of Ogem forwards. metadata_header can
	// name others, comma separated, first match wins.
	DefaultMetadataHeader = "X-Ogem-Usage-Metadata"

	// DefaultMarginMultiplier applies no markup by default (sell cost == upstream cost).
	DefaultMarginMultiplier = 1.0

	// DefaultTimeout bounds each outbound billing callback HTTP attempt.
	DefaultTimeout = 10 * time.Second

	// DefaultMaxQueueSize bounds the non-blocking async billing callback queue.
	DefaultMaxQueueSize = 2048

	// DefaultWorkers is the default number of concurrent billing callback delivery workers.
	DefaultWorkers = 4

	// MaxAttributeEntries caps the number of key/value pairs in callback payload "attributes".
	MaxAttributeEntries = 10

	// MaxAttributeKeyLen is the maximum byte length of an attribute key (^[a-z0-9_-]{1,32}$).
	MaxAttributeKeyLen = 32

	// MaxAttributeStringLen is the maximum rune length of an attribute string value.
	MaxAttributeStringLen = 128

	// MaxMetadataBytes caps inbound RawMetadata header payloads to prevent memory abuse.
	MaxMetadataBytes = 16 << 10

	// DefaultMaxRedirects bounds HTTP redirects while enforcing same-origin SSRF checks.
	DefaultMaxRedirects = 3

	maxDrainBytes           int64 = 16 << 10
	maxPooledCallbackBufCap       = 64 << 10
	maxJSONScanDepth              = 64
)

type staticHeader struct {
	key  string
	vals []string
}

type bytesReaderCloser struct {
	bytes.Reader
}

func (b *bytesReaderCloser) Close() error { return nil }

type callbackSendState struct {
	buf bytes.Buffer
	url url.URL
	rc  bytesReaderCloser
	hdr http.Header
	lr  io.LimitedReader
}

var callbackSendStatePool = sync.Pool{
	New: func() any {
		s := &callbackSendState{
			hdr: make(http.Header, 6),
		}
		s.buf.Grow(512)
		return s
	},
}

var (
	// ErrInvalidConfig indicates a malformed or insecure billing callback configuration.
	ErrInvalidConfig = errors.New("invalid billing callback configuration")

	// ErrInvalidMetadata indicates the callback metadata header was not a valid JSON object.
	ErrInvalidMetadata = errors.New("invalid billing callback metadata")

	// ErrInvalidPayload indicates a usage event contained invalid numeric cost fields.
	ErrInvalidPayload = errors.New("invalid billing callback payload")

	// ErrCallbackFailed indicates terminal failure delivering a billing callback.
	ErrCallbackFailed = errors.New("billing callback delivery failed")

	// ErrDispatcherClosed indicates the dispatcher has been closed.
	ErrDispatcherClosed = errors.New("billing callback dispatcher closed")
)

// sensitiveAttributeKeys are dropped defensively from ExtraAttributes so prompts,
// responses, credentials, and PII can never leak into billing callback payloads.
var sensitiveAttributeKeys = map[string]struct{}{
	"prompt":        {},
	"prompts":       {},
	"response":      {},
	"responses":     {},
	"messages":      {},
	"content":       {},
	"api_key":       {},
	"apikey":        {},
	"authorization": {},
	"secret":        {},
	"password":      {},
	"credential":    {},
	"credentials":   {},
	"bearer":        {},
	"cookie":        {},
	"email":         {},
	"phone":         {},
	"ssn":           {},
	"pii":           {},
}

// DefaultRetryDelays returns a fresh copy of the default exponential retry schedule
// (1s, 2s, 4s, 8s, 16s = 31s total, five retries within a minute).
func DefaultRetryDelays() []time.Duration {
	return []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
	}
}

// CallbackConfig configures the asynchronous post-response billing webhook dispatcher.
// It follows the upstream-callback contract of API gateways that bill after the response
// and also supports general-purpose usage/cost webhook reporting.
type CallbackConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	URL                  string            `yaml:"url" json:"url"`
	APIKey               string            `yaml:"-" json:"-"`
	APIKeyHeader         string            `yaml:"api_key_header,omitempty" json:"api_key_header,omitempty"`
	MetadataHeader       string            `yaml:"metadata_header,omitempty" json:"metadata_header,omitempty"`
	RequireMetadata      bool              `yaml:"require_metadata,omitempty" json:"require_metadata,omitempty"`
	ExtraHeaders         map[string]string `yaml:"extra_headers,omitempty" json:"extra_headers,omitempty"`
	MarginMultiplier     float64           `yaml:"margin_multiplier,omitempty" json:"margin_multiplier,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	RetryDelays          []time.Duration   `yaml:"retry_delays,omitempty" json:"retry_delays,omitempty"`
	MaxQueueSize         int               `yaml:"max_queue_size,omitempty" json:"max_queue_size,omitempty"`
	Workers              int               `yaml:"workers,omitempty" json:"workers,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// UsageEvent captures billing and non-sensitive operational metadata for a single completed request.
type UsageEvent struct {
	RawMetadata     string         `json:"raw_metadata,omitempty"`
	Cost            float64        `json:"cost"`
	UpstreamCost    *float64       `json:"upstream_cost,omitempty"`
	Model           string         `json:"model,omitempty"`
	RequestedModel  string         `json:"requested_model,omitempty"`
	Provider        string         `json:"provider,omitempty"`
	InputTokens     int64          `json:"input_tokens,omitempty"`
	OutputTokens    int64          `json:"output_tokens,omitempty"`
	CachedTokens    int64          `json:"cached_tokens,omitempty"`
	Stream          *bool          `json:"stream,omitempty"`
	RequestID       string         `json:"request_id,omitempty"`
	ExtraAttributes map[string]any `json:"extra_attributes,omitempty"`
}

// CallbackStats reports cumulative delivery metrics for a CallbackDispatcher.
type CallbackStats struct {
	Enqueued  int64 `json:"enqueued"`
	Delivered int64 `json:"delivered"`
	Retried   int64 `json:"retried"`
	Failed    int64 `json:"failed"`
	Dropped   int64 `json:"dropped"`
}

// SleepFunc waits for d or returns early if ctx is canceled.
type SleepFunc func(ctx context.Context, d time.Duration) error

type dispatcherOptions struct {
	httpClient *http.Client
	sleepFn    SleepFunc
}

// Option customizes CallbackDispatcher construction (primarily for deterministic testing).
type Option func(*dispatcherOptions)

// WithHTTPClient overrides the HTTP client used for callback delivery.
func WithHTTPClient(client *http.Client) Option {
	return func(o *dispatcherOptions) {
		o.httpClient = client
	}
}

// WithSleepFunc overrides the sleep implementation used between retry attempts.
func WithSleepFunc(fn SleepFunc) Option {
	return func(o *dispatcherOptions) {
		o.sleepFn = fn
	}
}

// CallbackDispatcher asynchronously delivers post-response billing usage callbacks
// over a bounded non-blocking worker pool with exponential retry on transient failures.
type CallbackDispatcher struct {
	enabled          bool
	endpoint         string
	parsedURL        *url.URL
	apiKey           string
	apiKeyHeader     string
	metadataHeader   string
	requireMetadata  bool
	extraHeaders     map[string]string
	staticHeaders    []staticHeader
	marginMultiplier float64
	timeout          time.Duration
	retryDelays      []time.Duration

	logger         *zap.SugaredLogger
	httpClient     *http.Client
	ownedTransport *http.Transport
	sleepFn        SleepFunc

	queue        chan UsageEvent
	mu           sync.RWMutex
	closed       bool
	closeOnce    sync.Once
	wg           sync.WaitGroup
	workerCtx    context.Context
	workerCancel context.CancelFunc

	enqueued  atomic.Int64
	delivered atomic.Int64
	retried   atomic.Int64
	failed    atomic.Int64
	dropped   atomic.Int64
}

// ExtractMetadataHeader returns the trimmed callback metadata header value from h.
// headerNames is one header name or several, comma separated: the first one
// present wins. Empty means DefaultMetadataHeader.
func ExtractMetadataHeader(h http.Header, headerNames string) string {
	if h == nil {
		return ""
	}
	names := strings.TrimSpace(headerNames)
	if names == "" {
		return strings.TrimSpace(h.Get(DefaultMetadataHeader))
	}
	if strings.IndexByte(names, ',') < 0 {
		return strings.TrimSpace(h.Get(names))
	}
	for names != "" {
		var name string
		name, names, _ = strings.Cut(names, ",")
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if val := strings.TrimSpace(h.Get(name)); val != "" {
			return val
		}
	}
	return ""
}

// NewCallbackDispatcher validates cfg and starts a bounded async billing callback dispatcher.
// When cfg.Enabled is false, it returns an inert disabled dispatcher without starting workers.
func NewCallbackDispatcher(cfg CallbackConfig, logger *zap.SugaredLogger, opts ...Option) (*CallbackDispatcher, error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	metadataHeader := strings.TrimSpace(cfg.MetadataHeader)
	if metadataHeader == "" {
		metadataHeader = DefaultMetadataHeader
	}
	if strings.ContainsAny(metadataHeader, "\r\n") {
		return nil, fmt.Errorf("%w: metadata_header contains invalid control characters", ErrInvalidConfig)
	}

	if !cfg.Enabled {
		return &CallbackDispatcher{
			enabled:        false,
			metadataHeader: metadataHeader,
			logger:         logger,
		}, nil
	}

	parsedURL, err := safenet.ValidateHTTPURL(cfg.URL, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	apiKeyHeader := strings.TrimSpace(cfg.APIKeyHeader)
	if apiKeyHeader == "" {
		apiKeyHeader = DefaultAPIKeyHeader
	}
	if strings.ContainsAny(apiKeyHeader, "\r\n") || strings.ContainsAny(cfg.APIKey, "\r\n") {
		return nil, fmt.Errorf("%w: API key or header contains invalid control characters", ErrInvalidConfig)
	}
	apiKeyHeader = http.CanonicalHeaderKey(apiKeyHeader)

	extraHeaders := make(map[string]string, len(cfg.ExtraHeaders))
	for k, v := range cfg.ExtraHeaders {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: extra header contains invalid control characters", ErrInvalidConfig)
		}
		extraHeaders[http.CanonicalHeaderKey(key)] = v
	}

	margin := cfg.MarginMultiplier
	if margin == 0 {
		margin = DefaultMarginMultiplier
	}
	if math.IsNaN(margin) || math.IsInf(margin, 0) || margin < 0 {
		return nil, fmt.Errorf("%w: margin_multiplier must be a finite non-negative number", ErrInvalidConfig)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	var retryDelays []time.Duration
	if cfg.RetryDelays == nil {
		retryDelays = DefaultRetryDelays()
	} else {
		retryDelays = make([]time.Duration, len(cfg.RetryDelays))
		for i, d := range cfg.RetryDelays {
			if d < 0 {
				return nil, fmt.Errorf("%w: retry_delays[%d] must be non-negative", ErrInvalidConfig, i)
			}
			retryDelays[i] = d
		}
	}

	maxQueueSize := cfg.MaxQueueSize
	if maxQueueSize <= 0 {
		maxQueueSize = DefaultMaxQueueSize
	}

	workers := cfg.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}

	var dOpts dispatcherOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&dOpts)
		}
	}

	sleepFn := dOpts.sleepFn
	if sleepFn == nil {
		sleepFn = defaultSleep
	}

	var (
		httpClient     *http.Client
		ownedTransport *http.Transport
	)
	if dOpts.httpClient != nil {
		httpClient = dOpts.httpClient
	} else {
		ownedTransport = safenet.SafeTransport(cfg.AllowPrivateNetworks)
		ownedTransport.ResponseHeaderTimeout = timeout
		ownedTransport.MaxIdleConns = max(ownedTransport.MaxIdleConns, 128)
		ownedTransport.MaxIdleConnsPerHost = 64
		ownedTransport.IdleConnTimeout = 90 * time.Second
		if cfg.AllowPrivateNetworks {
			ownedTransport.Proxy = http.ProxyFromEnvironment
		} else {
			ownedTransport.Proxy = nil
		}

		httpClient = safenet.SafeHTTPClient(
			timeout,
			cfg.AllowPrivateNetworks,
			safenet.WithMaxRedirects(DefaultMaxRedirects),
			safenet.WithRejectCrossOriginRedirects(true),
			safenet.WithTransport(ownedTransport),
		)
	}

	workerCtx, workerCancel := context.WithCancel(context.Background())

	// Pre-build pre-canonicalized static header slices so sendOnce assigns slices directly
	// without per-request MIMEHeader.Set canonicalization or slice allocations.
	staticHeaders := make([]staticHeader, 0, len(extraHeaders)+3)
	for k, v := range extraHeaders {
		if k == "Content-Type" || k == "Accept" || (cfg.APIKey != "" && k == apiKeyHeader) {
			continue
		}
		staticHeaders = append(staticHeaders, staticHeader{key: k, vals: []string{v}})
	}
	staticHeaders = append(staticHeaders,
		staticHeader{key: "Content-Type", vals: []string{"application/json"}},
		staticHeader{key: "Accept", vals: []string{"application/json"}},
	)
	if cfg.APIKey != "" {
		staticHeaders = append(staticHeaders, staticHeader{key: apiKeyHeader, vals: []string{cfg.APIKey}})
	}

	d := &CallbackDispatcher{
		enabled:          true,
		endpoint:         parsedURL.String(),
		parsedURL:        parsedURL,
		apiKey:           cfg.APIKey,
		apiKeyHeader:     apiKeyHeader,
		metadataHeader:   metadataHeader,
		requireMetadata:  cfg.RequireMetadata,
		extraHeaders:     extraHeaders,
		staticHeaders:    staticHeaders,
		marginMultiplier: margin,
		timeout:          timeout,
		retryDelays:      retryDelays,
		logger:           logger,
		httpClient:       httpClient,
		ownedTransport:   ownedTransport,
		sleepFn:          sleepFn,
		queue:            make(chan UsageEvent, maxQueueSize),
		workerCtx:        workerCtx,
		workerCancel:     workerCancel,
	}

	for range workers {
		d.wg.Add(1)
		go d.worker()
	}

	return d, nil
}

// Enabled reports whether the dispatcher is active.
func (d *CallbackDispatcher) Enabled() bool {
	return d != nil && d.enabled
}

// MetadataHeader returns the configured inbound metadata header name.
func (d *CallbackDispatcher) MetadataHeader() string {
	if d == nil || d.metadataHeader == "" {
		return DefaultMetadataHeader
	}
	return d.metadataHeader
}

// BuildPayload constructs the upstream-callback JSON payload from ev.
// It merges top-level fields from ev.RawMetadata, computes cost and optional upstreamCost,
// and attaches sanitized, bounded operational attributes.
func BuildPayload(ev UsageEvent, marginMultiplier float64) (map[string]any, error) {
	sellCost, upstreamCost, hasUpstreamCost, err := computeCallbackCosts(ev, marginMultiplier)
	if err != nil {
		return nil, err
	}

	payload, err := parseMetadataObject(ev.RawMetadata)
	if err != nil {
		return nil, err
	}

	// Ensure reserved billing fields cannot be spoofed by untrusted metadata headers.
	delete(payload, "cost")
	delete(payload, "upstreamCost")
	delete(payload, "attributes")

	payload["cost"] = sellCost
	if hasUpstreamCost {
		payload["upstreamCost"] = upstreamCost
	}

	if attrs := buildAttributes(ev); len(attrs) > 0 {
		payload["attributes"] = attrs
	}

	return payload, nil
}

// Report enqueues ev for asynchronous delivery without ever blocking the caller.
// It returns true if the event was accepted into the queue, and false if the dispatcher
// is disabled, metadata was required but absent, the dispatcher is closed, or the queue is full.
func (d *CallbackDispatcher) Report(ev UsageEvent) bool {
	if d == nil || !d.enabled {
		return false
	}
	if d.requireMetadata && strings.TrimSpace(ev.RawMetadata) == "" {
		return false
	}

	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		d.dropped.Add(1)
		return false
	}

	select {
	case d.queue <- ev:
		d.enqueued.Add(1)
		d.mu.RUnlock()
		return true
	default:
		d.mu.RUnlock()
		d.dropped.Add(1)
		if d.logger != nil && d.logger.Desugar().Core().Enabled(zap.WarnLevel) {
			d.logger.Warnw("billing callback queue full, dropping usage event",
				"queue_size", cap(d.queue),
				"model", ev.Model,
				"provider", ev.Provider,
				"request_id", ev.RequestID,
			)
		}
		return false
	}
}

// ReportSync synchronously delivers ev with the configured retry schedule.
func (d *CallbackDispatcher) ReportSync(ctx context.Context, ev UsageEvent) error {
	if d == nil || !d.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if d.requireMetadata && strings.TrimSpace(ev.RawMetadata) == "" {
		return nil
	}
	return d.deliver(ctx, ev)
}

// Stats returns a point-in-time snapshot of callback delivery counters.
func (d *CallbackDispatcher) Stats() CallbackStats {
	if d == nil {
		return CallbackStats{}
	}
	return CallbackStats{
		Enqueued:  d.enqueued.Load(),
		Delivered: d.delivered.Load(),
		Retried:   d.retried.Load(),
		Failed:    d.failed.Load(),
		Dropped:   d.dropped.Load(),
	}
}

// Close stops accepting new events and drains pending queued callbacks up to ctx's deadline.
// Calling Close multiple times is safe and idempotent.
func (d *CallbackDispatcher) Close(ctx context.Context) error {
	if d == nil || !d.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	d.closeOnce.Do(func() {
		d.mu.Lock()
		d.closed = true
		close(d.queue)
		d.mu.Unlock()
	})

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	var retErr error
	select {
	case <-done:
		d.workerCancel()
	case <-ctx.Done():
		d.workerCancel()
		retErr = ctx.Err()
	}

	if d.ownedTransport != nil {
		d.ownedTransport.CloseIdleConnections()
	}
	return retErr
}

func (d *CallbackDispatcher) worker() {
	defer d.wg.Done()
	for ev := range d.queue {
		if d.workerCtx.Err() != nil {
			d.failed.Add(1)
			continue
		}
		_ = d.deliver(d.workerCtx, ev)
	}
}

func appendJSONFloat(dst *bytes.Buffer, f float64) {
	var scratch [32]byte
	abs := math.Abs(f)
	fmtChar := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtChar = 'e'
	}
	b := strconv.AppendFloat(scratch[:0], f, fmtChar, -1, 64)
	if fmtChar == 'e' {
		// Match encoding/json exponent formatting (strip leading '+' / extra '0' in e+07 -> e+7).
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && (b[n-3] == '+' || b[n-3] == '-') && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	dst.Write(b)
}

func appendJSONInt64(dst *bytes.Buffer, v int64) {
	var scratch [24]byte
	dst.Write(strconv.AppendInt(scratch[:0], v, 10))
}

func appendJSONString(dst *bytes.Buffer, s string) {
	simple := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			simple = false
			break
		}
	}
	if simple {
		dst.WriteByte('"')
		dst.WriteString(s)
		dst.WriteByte('"')
		return
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		dst.WriteString(`""`)
		return
	}
	dst.Write(encoded)
}

func skipJSONWhitespace(s string, pos int) int {
	for pos < len(s) {
		switch s[pos] {
		case ' ', '\t', '\n', '\r':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// scanJSONString validates an RFC 8259 JSON string starting at s[pos] == '"'.
// Returns the index immediately after the closing '"', whether any escape sequence was seen,
// and whether the string is valid.
func scanJSONString(s string, pos int) (int, bool, bool) {
	if pos >= len(s) || s[pos] != '"' {
		return pos, false, false
	}
	pos++
	hasEscape := false
	for pos < len(s) {
		c := s[pos]
		if c == '"' {
			return pos + 1, hasEscape, true
		}
		if c < 0x20 {
			return pos, hasEscape, false
		}
		if c == '\\' {
			hasEscape = true
			pos++
			if pos >= len(s) {
				return pos, true, false
			}
			switch s[pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				pos++
			case 'u':
				if pos+4 >= len(s) ||
					!isHexDigit(s[pos+1]) || !isHexDigit(s[pos+2]) ||
					!isHexDigit(s[pos+3]) || !isHexDigit(s[pos+4]) {
					return pos, true, false
				}
				pos += 5
			default:
				return pos, true, false
			}
			continue
		}
		if c < 0x80 {
			pos++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[pos:])
		if r == utf8.RuneError && size == 1 {
			return pos, hasEscape, false
		}
		pos += size
	}
	return pos, hasEscape, false
}

func scanJSONNumber(s string, pos int) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	if s[pos] == '-' {
		pos++
		if pos >= len(s) {
			return pos, false
		}
	}
	if s[pos] == '0' {
		pos++
	} else if s[pos] >= '1' && s[pos] <= '9' {
		pos++
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
	} else {
		return pos, false
	}
	if pos < len(s) && s[pos] == '.' {
		pos++
		if pos >= len(s) || s[pos] < '0' || s[pos] > '9' {
			return pos, false
		}
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
	}
	if pos < len(s) && (s[pos] == 'e' || s[pos] == 'E') {
		pos++
		if pos < len(s) && (s[pos] == '+' || s[pos] == '-') {
			pos++
		}
		if pos >= len(s) || s[pos] < '0' || s[pos] > '9' {
			return pos, false
		}
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
	}
	return pos, true
}

func scanJSONValue(s string, pos int, depth int) (int, bool) {
	if depth > maxJSONScanDepth {
		return pos, false
	}
	pos = skipJSONWhitespace(s, pos)
	if pos >= len(s) {
		return pos, false
	}
	switch s[pos] {
	case '"':
		next, _, ok := scanJSONString(s, pos)
		return next, ok
	case '{':
		pos = skipJSONWhitespace(s, pos+1)
		if pos < len(s) && s[pos] == '}' {
			return pos + 1, true
		}
		for {
			next, _, ok := scanJSONString(s, pos)
			if !ok {
				return next, false
			}
			pos = skipJSONWhitespace(s, next)
			if pos >= len(s) || s[pos] != ':' {
				return pos, false
			}
			next, ok = scanJSONValue(s, pos+1, depth+1)
			if !ok {
				return next, false
			}
			pos = skipJSONWhitespace(s, next)
			if pos >= len(s) {
				return pos, false
			}
			if s[pos] == '}' {
				return pos + 1, true
			}
			if s[pos] != ',' {
				return pos, false
			}
			pos = skipJSONWhitespace(s, pos+1)
		}
	case '[':
		pos = skipJSONWhitespace(s, pos+1)
		if pos < len(s) && s[pos] == ']' {
			return pos + 1, true
		}
		for {
			next, ok := scanJSONValue(s, pos, depth+1)
			if !ok {
				return next, false
			}
			pos = skipJSONWhitespace(s, next)
			if pos >= len(s) {
				return pos, false
			}
			if s[pos] == ']' {
				return pos + 1, true
			}
			if s[pos] != ',' {
				return pos, false
			}
			pos = skipJSONWhitespace(s, pos+1)
		}
	case 't':
		if strings.HasPrefix(s[pos:], "true") {
			return pos + 4, true
		}
		return pos, false
	case 'f':
		if strings.HasPrefix(s[pos:], "false") {
			return pos + 5, true
		}
		return pos, false
	case 'n':
		if strings.HasPrefix(s[pos:], "null") {
			return pos + 4, true
		}
		return pos, false
	default:
		return scanJSONNumber(s, pos)
	}
}

// appendSanitizedMetadataFields validates a JSON object string and copies all non-reserved
// top-level "key":value spans verbatim into dst with zero map or string allocations.
// Returns needFallback=true when escaped keys or duplicate keys require full JSON decoding.
func appendSanitizedMetadataFields(dst *bytes.Buffer, trimmed string) (wroteAny bool, needFallback bool, err error) {
	if len(trimmed) > MaxMetadataBytes {
		return false, false, fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalidMetadata, MaxMetadataBytes)
	}
	if trimmed[0] != '{' {
		return false, false, fmt.Errorf("%w: metadata must be a JSON object", ErrInvalidMetadata)
	}

	pos := skipJSONWhitespace(trimmed, 1)
	if pos < len(trimmed) && trimmed[pos] == '}' {
		pos = skipJSONWhitespace(trimmed, pos+1)
		if pos != len(trimmed) {
			return false, false, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidMetadata)
		}
		return false, false, nil
	}

	var seenKeys [16]string
	seenN := 0
	startLen := dst.Len()

	for {
		keyStart := pos
		keyEnd, hasEscape, ok := scanJSONString(trimmed, pos)
		if !ok {
			dst.Truncate(startLen)
			return false, false, fmt.Errorf("%w: invalid JSON key", ErrInvalidMetadata)
		}
		if hasEscape {
			dst.Truncate(startLen)
			return false, true, nil
		}
		key := trimmed[keyStart+1 : keyEnd-1]

		for i := 0; i < seenN; i++ {
			if seenKeys[i] == key {
				dst.Truncate(startLen)
				return false, true, nil
			}
		}
		if seenN < len(seenKeys) {
			seenKeys[seenN] = key
			seenN++
		} else {
			dst.Truncate(startLen)
			return false, true, nil
		}

		pos = skipJSONWhitespace(trimmed, keyEnd)
		if pos >= len(trimmed) || trimmed[pos] != ':' {
			dst.Truncate(startLen)
			return false, false, fmt.Errorf("%w: expected ':' after key", ErrInvalidMetadata)
		}
		valStart := skipJSONWhitespace(trimmed, pos+1)
		valEnd, ok := scanJSONValue(trimmed, valStart, 1)
		if !ok {
			dst.Truncate(startLen)
			return false, false, fmt.Errorf("%w: invalid JSON value", ErrInvalidMetadata)
		}

		if key != "cost" && key != "upstreamCost" && key != "attributes" {
			if wroteAny {
				dst.WriteByte(',')
			}
			dst.WriteString(trimmed[keyStart:keyEnd])
			dst.WriteByte(':')
			dst.WriteString(trimmed[valStart:valEnd])
			wroteAny = true
		}

		pos = skipJSONWhitespace(trimmed, valEnd)
		if pos >= len(trimmed) {
			dst.Truncate(startLen)
			return false, false, fmt.Errorf("%w: unterminated JSON object", ErrInvalidMetadata)
		}
		if trimmed[pos] == '}' {
			pos = skipJSONWhitespace(trimmed, pos+1)
			if pos != len(trimmed) {
				dst.Truncate(startLen)
				return false, false, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidMetadata)
			}
			return wroteAny, false, nil
		}
		if trimmed[pos] != ',' {
			dst.Truncate(startLen)
			return false, false, fmt.Errorf("%w: expected ',' or '}' in JSON object", ErrInvalidMetadata)
		}
		pos = skipJSONWhitespace(trimmed, pos+1)
	}
}

func appendDirectAttributes(dst *bytes.Buffer, ev UsageEvent) {
	hasAttrs := ev.Model != "" ||
		(ev.RequestedModel != "" && ev.RequestedModel != ev.Model) ||
		ev.Provider != "" ||
		ev.InputTokens > 0 ||
		ev.OutputTokens > 0 ||
		ev.CachedTokens > 0 ||
		ev.Stream != nil ||
		ev.RequestID != ""
	if !hasAttrs {
		return
	}

	dst.WriteString(`,"attributes":{`)
	first := true
	writeKey := func(k string) {
		if !first {
			dst.WriteByte(',')
		}
		first = false
		dst.WriteByte('"')
		dst.WriteString(k)
		dst.WriteString(`":`)
	}

	if ev.Model != "" {
		writeKey("model")
		appendJSONString(dst, truncateRunes(ev.Model, MaxAttributeStringLen))
	}
	if ev.RequestedModel != "" && ev.RequestedModel != ev.Model {
		writeKey("requested_model")
		appendJSONString(dst, truncateRunes(ev.RequestedModel, MaxAttributeStringLen))
	}
	if ev.Provider != "" {
		writeKey("provider")
		appendJSONString(dst, truncateRunes(ev.Provider, MaxAttributeStringLen))
	}
	if ev.InputTokens > 0 {
		writeKey("input_tokens")
		appendJSONInt64(dst, ev.InputTokens)
	}
	if ev.OutputTokens > 0 {
		writeKey("output_tokens")
		appendJSONInt64(dst, ev.OutputTokens)
	}
	if ev.CachedTokens > 0 {
		writeKey("cached_tokens")
		appendJSONInt64(dst, ev.CachedTokens)
	}
	if ev.Stream != nil {
		writeKey("stream")
		if *ev.Stream {
			dst.WriteString("true")
		} else {
			dst.WriteString("false")
		}
	}
	if ev.RequestID != "" {
		writeKey("request_id")
		appendJSONString(dst, truncateRunes(ev.RequestID, MaxAttributeStringLen))
	}
	dst.WriteByte('}')
}

func computeCallbackCosts(ev UsageEvent, marginMultiplier float64) (sellCost, upstreamCost float64, hasUpstreamCost bool, err error) {
	if math.IsNaN(marginMultiplier) || math.IsInf(marginMultiplier, 0) || marginMultiplier < 0 {
		return 0, 0, false, fmt.Errorf("%w: margin_multiplier must be finite and non-negative", ErrInvalidPayload)
	}
	if marginMultiplier == 0 {
		marginMultiplier = DefaultMarginMultiplier
	}

	if math.IsNaN(ev.Cost) || math.IsInf(ev.Cost, 0) || ev.Cost < 0 {
		return 0, 0, false, fmt.Errorf("%w: cost must be finite and non-negative", ErrInvalidPayload)
	}
	if ev.UpstreamCost != nil {
		u := *ev.UpstreamCost
		if math.IsNaN(u) || math.IsInf(u, 0) || u < 0 {
			return 0, 0, false, fmt.Errorf("%w: upstream_cost must be finite and non-negative", ErrInvalidPayload)
		}
	}

	if marginMultiplier != 1.0 {
		if ev.UpstreamCost != nil {
			upstreamCost = normalizeZero(*ev.UpstreamCost)
		} else {
			upstreamCost = normalizeZero(ev.Cost)
		}
		sellCost = upstreamCost * marginMultiplier
		if math.IsNaN(sellCost) || math.IsInf(sellCost, 0) || sellCost < 0 {
			return 0, 0, false, fmt.Errorf("%w: computed sell cost is not finite", ErrInvalidPayload)
		}
		sellCost = normalizeZero(sellCost)
		hasUpstreamCost = true
		return sellCost, upstreamCost, hasUpstreamCost, nil
	}

	sellCost = normalizeZero(ev.Cost)
	if ev.UpstreamCost != nil {
		upstreamCost = normalizeZero(*ev.UpstreamCost)
		hasUpstreamCost = true
	}
	return sellCost, upstreamCost, hasUpstreamCost, nil
}

// encodeCallbackEvent encodes ev directly into dst without intermediate map[string]any
// allocations on the fast path (any RawMetadata with unique unescaped top-level keys
// and no ExtraAttributes), falling back to BuildPayload + json.Marshal otherwise.
func encodeCallbackEvent(dst *bytes.Buffer, ev UsageEvent, marginMultiplier float64) error {
	if len(ev.ExtraAttributes) == 0 {
		sellCost, upstreamCost, hasUpstreamCost, err := computeCallbackCosts(ev, marginMultiplier)
		if err != nil {
			return err
		}

		dst.Reset()
		dst.WriteByte('{')
		wroteField := false

		if trimmed := strings.TrimSpace(ev.RawMetadata); trimmed != "" {
			wrote, needFallback, metaErr := appendSanitizedMetadataFields(dst, trimmed)
			if metaErr != nil {
				return metaErr
			}
			if needFallback {
				dst.Reset()
				payload, err := BuildPayload(ev, marginMultiplier)
				if err != nil {
					return err
				}
				bodyBytes, err := json.Marshal(payload)
				if err != nil {
					return fmt.Errorf("%w: failed to marshal payload: %w", ErrInvalidPayload, err)
				}
				dst.Write(bodyBytes)
				return nil
			}
			wroteField = wrote
		}

		if wroteField {
			dst.WriteByte(',')
		}
		dst.WriteString(`"cost":`)
		appendJSONFloat(dst, sellCost)
		if hasUpstreamCost {
			dst.WriteString(`,"upstreamCost":`)
			appendJSONFloat(dst, upstreamCost)
		}
		appendDirectAttributes(dst, ev)
		dst.WriteByte('}')
		return nil
	}

	payload, err := BuildPayload(ev, marginMultiplier)
	if err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%w: failed to marshal payload: %w", ErrInvalidPayload, err)
	}
	dst.Reset()
	dst.Write(bodyBytes)
	return nil
}

func marshalCallbackEvent(ev UsageEvent, marginMultiplier float64) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(256)
	if err := encodeCallbackEvent(&buf, ev, marginMultiplier); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (d *CallbackDispatcher) deliver(ctx context.Context, ev UsageEvent) error {
	sb := callbackSendStatePool.Get().(*callbackSendState)
	defer func() {
		sb.rc.Reset(nil)
		sb.lr.R = nil
		clear(sb.hdr)
		if sb.buf.Cap() <= maxPooledCallbackBufCap {
			sb.buf.Reset()
			callbackSendStatePool.Put(sb)
		}
	}()

	if err := encodeCallbackEvent(&sb.buf, ev, d.marginMultiplier); err != nil {
		d.failed.Add(1)
		if d.logger != nil && d.logger.Desugar().Core().Enabled(zap.WarnLevel) {
			d.logger.Warnw("billing callback payload invalid, skipping delivery",
				"error", err,
				"model", ev.Model,
				"provider", ev.Provider,
				"request_id", ev.RequestID,
			)
		}
		return err
	}

	var lastErr error
	for attempt := 0; ; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			d.failed.Add(1)
			return fmt.Errorf("%w: %w", ErrCallbackFailed, ctxErr)
		}

		statusCode, reqErr := d.sendOnce(ctx, sb)
		if reqErr == nil && statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
			d.delivered.Add(1)
			return nil
		}

		retryable := false
		switch {
		case reqErr != nil:
			lastErr = reqErr
			// Retry transport errors and per-attempt timeouts, but not parent context cancellation.
			if ctx.Err() == nil {
				retryable = true
			}
		case statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError:
			// Never retry 4xx responses (including 429).
			d.failed.Add(1)
			if d.logger != nil && d.logger.Desugar().Core().Enabled(zap.WarnLevel) {
				d.logger.Warnw("billing callback rejected with non-retryable 4xx response",
					"status_code", statusCode,
					"model", ev.Model,
					"provider", ev.Provider,
					"request_id", ev.RequestID,
				)
			}
			return fmt.Errorf("%w: HTTP %d (non-retryable)", ErrCallbackFailed, statusCode)
		case statusCode >= http.StatusInternalServerError:
			lastErr = fmt.Errorf("HTTP %d", statusCode)
			retryable = true
		default:
			d.failed.Add(1)
			return fmt.Errorf("%w: unexpected HTTP %d", ErrCallbackFailed, statusCode)
		}

		if !retryable || attempt >= len(d.retryDelays) {
			d.failed.Add(1)
			if d.logger != nil && d.logger.Desugar().Core().Enabled(zap.WarnLevel) {
				d.logger.Warnw("billing callback delivery failed after retries",
					"attempts", attempt+1,
					"error", lastErr,
					"model", ev.Model,
					"provider", ev.Provider,
					"request_id", ev.RequestID,
				)
			}
			return fmt.Errorf("%w: after %d attempt(s): %w", ErrCallbackFailed, attempt+1, lastErr)
		}

		d.retried.Add(1)
		if sleepErr := d.sleepFn(ctx, d.retryDelays[attempt]); sleepErr != nil {
			d.failed.Add(1)
			return fmt.Errorf("%w: retry wait interrupted: %w", ErrCallbackFailed, sleepErr)
		}
	}
}

func (d *CallbackDispatcher) sendOnce(ctx context.Context, sb *callbackSendState) (int, error) {
	callCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	bodyBytes := sb.buf.Bytes()
	sb.rc.Reset(bodyBytes)

	var req *http.Request
	if d.parsedURL != nil {
		sb.url = *d.parsedURL
		clear(sb.hdr)
		for _, sh := range d.staticHeaders {
			sb.hdr[sh.key] = sh.vals
		}
		reqBase := http.Request{
			Method:        http.MethodPost,
			URL:           &sb.url,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        sb.hdr,
			Body:          &sb.rc,
			ContentLength: int64(len(bodyBytes)),
			Host:          sb.url.Host,
		}
		req = reqBase.WithContext(callCtx)
	} else {
		var err error
		req, err = http.NewRequestWithContext(callCtx, http.MethodPost, d.endpoint, &sb.rc)
		if err != nil {
			return 0, err
		}
		for _, sh := range d.staticHeaders {
			req.Header[sh.key] = sh.vals
		}
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	statusCode := resp.StatusCode
	sb.lr.R = resp.Body
	sb.lr.N = maxDrainBytes
	_, _ = io.Copy(io.Discard, &sb.lr)
	sb.lr.R = nil
	_ = resp.Body.Close()

	return statusCode, nil
}

// parseFlatMetadataObject decodes flat JSON objects (unescaped keys and scalar values:
// unescaped strings, json.Number, bool, nil) directly without allocating a json.Decoder or
// copying strings. Returns needFallback=true for nested objects/arrays or escaped strings.
func parseFlatMetadataObject(trimmed string) (map[string]any, bool, error) {
	pos := skipJSONWhitespace(trimmed, 1)
	if pos < len(trimmed) && trimmed[pos] == '}' {
		pos = skipJSONWhitespace(trimmed, pos+1)
		if pos != len(trimmed) {
			return nil, false, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidMetadata)
		}
		return make(map[string]any, 4), false, nil
	}

	obj := make(map[string]any, 8)
	for {
		keyStart := pos
		keyEnd, hasEscape, ok := scanJSONString(trimmed, pos)
		if !ok {
			return nil, false, fmt.Errorf("%w: invalid JSON key", ErrInvalidMetadata)
		}
		if hasEscape {
			return nil, true, nil
		}
		key := trimmed[keyStart+1 : keyEnd-1]

		pos = skipJSONWhitespace(trimmed, keyEnd)
		if pos >= len(trimmed) || trimmed[pos] != ':' {
			return nil, false, fmt.Errorf("%w: expected ':' after key", ErrInvalidMetadata)
		}
		valStart := skipJSONWhitespace(trimmed, pos+1)
		if valStart >= len(trimmed) {
			return nil, false, fmt.Errorf("%w: missing JSON value", ErrInvalidMetadata)
		}

		var valEnd int
		switch trimmed[valStart] {
		case '"':
			end, esc, valid := scanJSONString(trimmed, valStart)
			if !valid {
				return nil, false, fmt.Errorf("%w: invalid JSON string value", ErrInvalidMetadata)
			}
			if esc {
				return nil, true, nil
			}
			obj[key] = trimmed[valStart+1 : end-1]
			valEnd = end
		case '{', '[':
			return nil, true, nil
		case 't':
			if !strings.HasPrefix(trimmed[valStart:], "true") {
				return nil, false, fmt.Errorf("%w: invalid JSON token", ErrInvalidMetadata)
			}
			obj[key] = true
			valEnd = valStart + 4
		case 'f':
			if !strings.HasPrefix(trimmed[valStart:], "false") {
				return nil, false, fmt.Errorf("%w: invalid JSON token", ErrInvalidMetadata)
			}
			obj[key] = false
			valEnd = valStart + 5
		case 'n':
			if !strings.HasPrefix(trimmed[valStart:], "null") {
				return nil, false, fmt.Errorf("%w: invalid JSON token", ErrInvalidMetadata)
			}
			obj[key] = nil
			valEnd = valStart + 4
		default:
			end, valid := scanJSONNumber(trimmed, valStart)
			if !valid {
				return nil, false, fmt.Errorf("%w: invalid JSON number", ErrInvalidMetadata)
			}
			obj[key] = json.Number(trimmed[valStart:end])
			valEnd = end
		}

		pos = skipJSONWhitespace(trimmed, valEnd)
		if pos >= len(trimmed) {
			return nil, false, fmt.Errorf("%w: unterminated JSON object", ErrInvalidMetadata)
		}
		if trimmed[pos] == '}' {
			pos = skipJSONWhitespace(trimmed, pos+1)
			if pos != len(trimmed) {
				return nil, false, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidMetadata)
			}
			return obj, false, nil
		}
		if trimmed[pos] != ',' {
			return nil, false, fmt.Errorf("%w: expected ',' or '}' in JSON object", ErrInvalidMetadata)
		}
		pos = skipJSONWhitespace(trimmed, pos+1)
	}
}

func parseMetadataObject(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return make(map[string]any, 4), nil
	}
	if len(trimmed) > MaxMetadataBytes {
		return nil, fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalidMetadata, MaxMetadataBytes)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: metadata must be a JSON object", ErrInvalidMetadata)
	}

	if obj, needFallback, err := parseFlatMetadataObject(trimmed); err != nil {
		return nil, err
	} else if !needFallback {
		return obj, nil
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()

	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}
	if obj == nil {
		return nil, fmt.Errorf("%w: metadata must be a JSON object", ErrInvalidMetadata)
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidMetadata)
	}

	return obj, nil
}

func buildAttributes(ev UsageEvent) map[string]any {
	count := 0
	if ev.Model != "" {
		count++
	}
	if ev.RequestedModel != "" && ev.RequestedModel != ev.Model {
		count++
	}
	if ev.Provider != "" {
		count++
	}
	if ev.InputTokens > 0 {
		count++
	}
	if ev.OutputTokens > 0 {
		count++
	}
	if ev.CachedTokens > 0 {
		count++
	}
	if ev.Stream != nil {
		count++
	}
	if ev.RequestID != "" {
		count++
	}
	if count == 0 && len(ev.ExtraAttributes) == 0 {
		return nil
	}

	capHint := min(count+len(ev.ExtraAttributes), MaxAttributeEntries)
	attrs := make(map[string]any, capHint)

	if ev.Model != "" {
		attrs["model"] = truncateRunes(ev.Model, MaxAttributeStringLen)
	}
	if ev.RequestedModel != "" && ev.RequestedModel != ev.Model {
		attrs["requested_model"] = truncateRunes(ev.RequestedModel, MaxAttributeStringLen)
	}
	if ev.Provider != "" {
		attrs["provider"] = truncateRunes(ev.Provider, MaxAttributeStringLen)
	}
	if ev.InputTokens > 0 {
		attrs["input_tokens"] = ev.InputTokens
	}
	if ev.OutputTokens > 0 {
		attrs["output_tokens"] = ev.OutputTokens
	}
	if ev.CachedTokens > 0 {
		attrs["cached_tokens"] = ev.CachedTokens
	}
	if ev.Stream != nil {
		attrs["stream"] = *ev.Stream
	}
	if ev.RequestID != "" {
		attrs["request_id"] = truncateRunes(ev.RequestID, MaxAttributeStringLen)
	}

	if len(ev.ExtraAttributes) > 0 && len(attrs) < MaxAttributeEntries {
		keys := make([]string, 0, len(ev.ExtraAttributes))
		for k := range ev.ExtraAttributes {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		for _, k := range keys {
			if len(attrs) >= MaxAttributeEntries {
				break
			}
			if _, blocked := sensitiveAttributeKeys[k]; blocked {
				continue
			}
			if !isValidAttributeKey(k) {
				continue
			}
			if _, exists := attrs[k]; exists {
				continue
			}
			if sanitized, ok := sanitizeAttributeValue(ev.ExtraAttributes[k]); ok {
				attrs[k] = sanitized
			}
		}
	}

	return attrs
}

func isValidAttributeKey(k string) bool {
	if len(k) == 0 || len(k) > MaxAttributeKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func sanitizeAttributeValue(v any) (any, bool) {
	switch val := v.(type) {
	case string:
		if val == "" {
			return nil, false
		}
		return truncateRunes(val, MaxAttributeStringLen), true
	case bool:
		return val, true
	case int:
		return int64(val), true
	case int8:
		return int64(val), true
	case int16:
		return int64(val), true
	case int32:
		return int64(val), true
	case int64:
		return val, true
	case uint:
		return uint64(val), true
	case uint8:
		return uint64(val), true
	case uint16:
		return uint64(val), true
	case uint32:
		return uint64(val), true
	case uint64:
		return val, true
	case float32:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return normalizeZero(f), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, false
		}
		return normalizeZero(val), true
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return i, true
		}
		f, err := val.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return normalizeZero(f), true
	default:
		return nil, false
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func normalizeZero(v float64) float64 {
	if v == 0 {
		return 0
	}
	return v
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
