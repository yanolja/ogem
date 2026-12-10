package alerting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/state"
)

// AlertKind identifies the operational anomaly or recovery event represented by an Alert.
type AlertKind string

const (
	AlertKindCreditExhaustion    AlertKind = "credit_exhaustion"
	AlertKindPassthrough4xxBurst AlertKind = "passthrough_4xx_burst"
	AlertKindFailureEpisode      AlertKind = "failure_episode"
	AlertKindLatencyRegression   AlertKind = "latency_regression"
	AlertKindBalanceLow          AlertKind = "balance_low"
	AlertKindEpisodeRecovered    AlertKind = "episode_recovered"
)

const (
	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"

	WebhookFormatSlack = "slack"
	WebhookFormatJSON  = "json"

	DefaultWebhookTimeout       = 10 * time.Second
	DefaultQuietPeriod          = 15 * time.Minute
	DefaultBurst4xxWindow       = 5 * time.Minute
	DefaultBurst4xxMinCallers   = 3
	DefaultFailureEpisodeWindow = 5 * time.Minute
	DefaultFailureMinRequests   = 10
	DefaultFailureRateThreshold = 0.25
	DefaultBalanceCheckInterval = 15 * time.Minute
	DefaultRecentAlertsLimit    = 50
	DefaultMaxRedirects         = 3

	quietCacheKeyPrefix = "ogem:alert:quiet:"

	maxTrackedScopes        = 1024
	maxCallersPerScope      = 512
	maxEpisodeSamples       = 2048
	maxQuietEntries         = 4096
	maxWebhookQueueSize     = 256
	maxErrorSnippetRunes    = 200
	maxBalanceResponseBytes = int64(1 << 20)
	maxDrainBytes           = int64(16 << 10)
)

var (
	// ErrInvalidConfig indicates a malformed or insecure alerting configuration.
	ErrInvalidConfig = errors.New("invalid alerting configuration")

	// ErrWebhookFailed indicates an outbound alert webhook request failed.
	ErrWebhookFailed = errors.New("alert webhook delivery failed")

	// ErrBalanceCheckFailed indicates a provider balance check request or parse failed.
	ErrBalanceCheckFailed = errors.New("provider balance check failed")
)

var creditExhaustionPatterns = []string{
	"insufficient_quota",
	"credit balance is too low",
	"out of credits",
	"billing hard limit",
	"exceeded your current quota",
	"payment required",
	"insufficient_balance",
	"insufficient credits",
}

var secretTokenPattern = regexp.MustCompile(`(?i)\b(bearer\s+[a-z0-9._\-+/=]{8,}|sk-[a-z0-9_\-]{12,}|xox[baprs]-[a-z0-9\-]{10,})`)

// Config configures the proactive operational alerting monitor.
type Config struct {
	Enabled              bool                 `yaml:"enabled" json:"enabled"`
	WebhookURL           string               `yaml:"webhook_url" json:"webhook_url"`
	WebhookFormat        string               `yaml:"webhook_format,omitempty" json:"webhook_format,omitempty"`
	WebhookHeaders       map[string]string    `yaml:"webhook_headers,omitempty" json:"webhook_headers,omitempty"`
	WebhookTimeout       time.Duration        `yaml:"webhook_timeout,omitempty" json:"webhook_timeout,omitempty"`
	AllowPrivateNetworks bool                 `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	QuietPeriod          time.Duration        `yaml:"quiet_period,omitempty" json:"quiet_period,omitempty"`
	Burst4xx             Burst4xxConfig       `yaml:"burst_4xx,omitempty" json:"burst_4xx,omitempty"`
	CreditExhaustion     bool                 `yaml:"credit_exhaustion,omitempty" json:"credit_exhaustion,omitempty"`
	FailureEpisode       FailureEpisodeConfig `yaml:"failure_episode,omitempty" json:"failure_episode,omitempty"`
	BalanceChecks        []BalanceCheckConfig `yaml:"balance_checks,omitempty" json:"balance_checks,omitempty"`
}

// Burst4xxConfig detects upstream regressions when multiple distinct callers
// receive 4xx errors on the same route or provider inside a sliding window.
type Burst4xxConfig struct {
	Enabled            bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Window             time.Duration `yaml:"window,omitempty" json:"window,omitempty"`
	MinDistinctCallers int           `yaml:"min_distinct_callers,omitempty" json:"min_distinct_callers,omitempty"`
}

// FailureEpisodeConfig tracks rolling 5xx/transport error rates and P95 latency regressions.
type FailureEpisodeConfig struct {
	Enabled              bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Window               time.Duration `yaml:"window,omitempty" json:"window,omitempty"`
	MinRequests          int           `yaml:"min_requests,omitempty" json:"min_requests,omitempty"`
	FailureRateThreshold float64       `yaml:"failure_rate_threshold,omitempty" json:"failure_rate_threshold,omitempty"`
	P95LatencyThreshold  time.Duration `yaml:"p95_latency_threshold,omitempty" json:"p95_latency_threshold,omitempty"`
}

// BalanceCheckConfig configures a periodic upstream provider credit balance check.
type BalanceCheckConfig struct {
	Name                 string        `yaml:"name" json:"name"`
	URL                  string        `yaml:"url" json:"url"`
	APIKey               string        `yaml:"-" json:"-"`
	APIKeyHeader         string        `yaml:"api_key_header,omitempty" json:"api_key_header,omitempty"`
	APIKeyPrefix         string        `yaml:"api_key_prefix,omitempty" json:"api_key_prefix,omitempty"`
	MinBalanceUSD        float64       `yaml:"min_balance_usd" json:"min_balance_usd"`
	Interval             time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// DefaultConfig returns a Config pre-populated with recommended production defaults.
func DefaultConfig() Config {
	return Config{
		WebhookFormat:  WebhookFormatSlack,
		WebhookTimeout: DefaultWebhookTimeout,
		QuietPeriod:    DefaultQuietPeriod,
		Burst4xx: Burst4xxConfig{
			Enabled:            true,
			Window:             DefaultBurst4xxWindow,
			MinDistinctCallers: DefaultBurst4xxMinCallers,
		},
		CreditExhaustion: true,
		FailureEpisode: FailureEpisodeConfig{
			Enabled:              false,
			Window:               DefaultFailureEpisodeWindow,
			MinRequests:          DefaultFailureMinRequests,
			FailureRateThreshold: DefaultFailureRateThreshold,
		},
	}
}

// UnmarshalYAML applies defaults for Burst4xx.Enabled and CreditExhaustion (both true
// when alerting is enabled) before decoding explicit YAML overrides.
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	type rawConfig Config
	aux := rawConfig{
		Burst4xx: Burst4xxConfig{
			Enabled: true,
		},
		CreditExhaustion: true,
	}
	if err := value.Decode(&aux); err != nil {
		return err
	}
	*c = Config(aux)
	return nil
}

// Alert represents a single operational alert or episode recovery notification.
type Alert struct {
	Kind      AlertKind      `json:"kind"`
	Severity  string         `json:"severity"`
	Key       string         `json:"key"`
	Title     string         `json:"title"`
	Message   string         `json:"message"`
	Provider  string         `json:"provider,omitempty"`
	Model     string         `json:"model,omitempty"`
	Route     string         `json:"route,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

// EpisodeStatus describes a currently active failure or latency episode.
type EpisodeStatus struct {
	Key          string    `json:"key"`
	Kind         AlertKind `json:"kind"`
	Provider     string    `json:"provider,omitempty"`
	Model        string    `json:"model,omitempty"`
	Route        string    `json:"route,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
	FailureRate  float64   `json:"failure_rate,omitempty"`
	P95LatencyMs int64     `json:"p95_latency_ms,omitempty"`
	SampleCount  int       `json:"sample_count,omitempty"`
}

// StatusCounters summarizes cumulative alerting activity for operational inspection.
type StatusCounters struct {
	Fired         int64 `json:"fired"`
	Suppressed    int64 `json:"suppressed"`
	WebhookErrors int64 `json:"webhook_errors"`
}

// StatusSnapshot is returned by Monitor.Status (e.g. for GET /v1/alerts/status).
type StatusSnapshot struct {
	Enabled        bool            `json:"enabled"`
	RecentAlerts   []Alert         `json:"recent_alerts"`
	ActiveEpisodes []EpisodeStatus `json:"active_episodes"`
	Counters       StatusCounters  `json:"counters"`
}

type monitorOptions struct {
	clockFn    func() time.Time
	httpClient *http.Client
}

// Option customizes Monitor construction (primarily for deterministic testing).
type Option func(*monitorOptions)

// WithClock overrides the clock used for sliding windows, deduplication, and timestamps.
func WithClock(fn func() time.Time) Option {
	return func(o *monitorOptions) {
		o.clockFn = fn
	}
}

// WithHTTPClient overrides the HTTP client used for webhook delivery and balance checks.
func WithHTTPClient(client *http.Client) Option {
	return func(o *monitorOptions) {
		o.httpClient = client
	}
}

type compiledBalanceCheck struct {
	name           string
	endpoint       string
	apiKey         string
	apiKeyHeader   string
	apiKeyPrefix   string
	minBalanceUSD  float64
	interval       time.Duration
	httpClient     *http.Client
	ownedTransport *http.Transport
}

type burstBucket struct {
	callers    map[string]time.Time
	lastSeenAt time.Time
}

type episodeSample struct {
	ts      time.Time
	failed  bool
	latency time.Duration
}

type episodeBucket struct {
	provider      string
	model         string
	route         string
	samples       []episodeSample
	lastSeenAt    time.Time
	failureActive *EpisodeStatus
	latencyActive *EpisodeStatus
}

// Monitor evaluates upstream provider telemetry in real time, deduplicates alerts across
// pods via state.Manager, checks provider balances, and delivers Slack or JSON webhooks.
type Monitor struct {
	enabled         bool
	cfg             Config
	webhookEndpoint string
	webhookFormat   string
	webhookHeaders  map[string]string
	webhookClient   *http.Client
	ownedTransport  *http.Transport
	balanceChecks   []compiledBalanceCheck

	stateManager state.Manager
	logger       *zap.SugaredLogger
	clockFn      func() time.Time

	mu           sync.Mutex
	burstBuckets map[string]*burstBucket
	episodes     map[string]*episodeBucket
	recentAlerts []Alert

	dedupMu    sync.Mutex
	quietUntil map[string]time.Time

	webhookMu     sync.RWMutex
	webhookQueue  chan Alert
	webhookClosed bool

	lifecycleMu        sync.Mutex
	closed             bool
	balanceLoopStarted bool
	closeOnce          sync.Once
	wg                 sync.WaitGroup
	loopCtx            context.Context
	loopCancel         context.CancelFunc
	workerCtx          context.Context
	workerCancel       context.CancelFunc

	fired         atomic.Int64
	suppressed    atomic.Int64
	webhookErrors atomic.Int64
}

// IsCreditExhaustion reports whether statusCode or errMsg indicates an upstream
// billing/credit exhaustion failure (as opposed to transient rate limits or client bugs).
func IsCreditExhaustion(statusCode int, errMsg string) bool {
	if statusCode == http.StatusPaymentRequired {
		return true
	}
	if errMsg == "" {
		return false
	}
	lower := strings.ToLower(errMsg)
	for _, pat := range creditExhaustionPatterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// NewMonitor validates cfg and initializes a proactive operational alerting Monitor.
// When cfg.Enabled is false, it returns an inert disabled Monitor without starting goroutines.
func NewMonitor(cfg Config, sm state.Manager, logger *zap.SugaredLogger, opts ...Option) (*Monitor, error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	var mOpts monitorOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&mOpts)
		}
	}

	clockFn := mOpts.clockFn
	if clockFn == nil {
		clockFn = time.Now
	}

	if !cfg.Enabled {
		return &Monitor{
			enabled: false,
			cfg:     cfg,
			logger:  logger,
			clockFn: clockFn,
		}, nil
	}

	// Default Burst4xx and CreditExhaustion to enabled when alerting is enabled
	// and the caller did not explicitly configure any individual detector.
	if !cfg.Burst4xx.Enabled && !cfg.CreditExhaustion && !cfg.FailureEpisode.Enabled && len(cfg.BalanceChecks) == 0 {
		cfg.Burst4xx.Enabled = true
		cfg.CreditExhaustion = true
	}

	format := strings.ToLower(strings.TrimSpace(cfg.WebhookFormat))
	if format == "" {
		format = WebhookFormatSlack
	}
	if format != WebhookFormatSlack && format != WebhookFormatJSON {
		return nil, fmt.Errorf("%w: unsupported webhook_format %q (must be %q or %q)", ErrInvalidConfig, cfg.WebhookFormat, WebhookFormatSlack, WebhookFormatJSON)
	}
	cfg.WebhookFormat = format

	if cfg.WebhookTimeout < 0 {
		return nil, fmt.Errorf("%w: webhook_timeout must be non-negative", ErrInvalidConfig)
	}
	if cfg.WebhookTimeout == 0 {
		cfg.WebhookTimeout = DefaultWebhookTimeout
	}

	if cfg.QuietPeriod < 0 {
		return nil, fmt.Errorf("%w: quiet_period must be non-negative", ErrInvalidConfig)
	}
	if cfg.QuietPeriod == 0 {
		cfg.QuietPeriod = DefaultQuietPeriod
	}

	if cfg.Burst4xx.Window < 0 || cfg.Burst4xx.MinDistinctCallers < 0 {
		return nil, fmt.Errorf("%w: burst_4xx window and min_distinct_callers must be non-negative", ErrInvalidConfig)
	}
	if cfg.Burst4xx.Window == 0 {
		cfg.Burst4xx.Window = DefaultBurst4xxWindow
	}
	if cfg.Burst4xx.MinDistinctCallers == 0 {
		cfg.Burst4xx.MinDistinctCallers = DefaultBurst4xxMinCallers
	}

	if cfg.FailureEpisode.Window < 0 || cfg.FailureEpisode.MinRequests < 0 || cfg.FailureEpisode.P95LatencyThreshold < 0 {
		return nil, fmt.Errorf("%w: failure_episode thresholds must be non-negative", ErrInvalidConfig)
	}
	if math.IsNaN(cfg.FailureEpisode.FailureRateThreshold) || math.IsInf(cfg.FailureEpisode.FailureRateThreshold, 0) ||
		cfg.FailureEpisode.FailureRateThreshold < 0 || cfg.FailureEpisode.FailureRateThreshold > 1 {
		return nil, fmt.Errorf("%w: failure_rate_threshold must be between 0 and 1", ErrInvalidConfig)
	}
	if cfg.FailureEpisode.Window == 0 {
		cfg.FailureEpisode.Window = DefaultFailureEpisodeWindow
	}
	if cfg.FailureEpisode.MinRequests == 0 {
		cfg.FailureEpisode.MinRequests = DefaultFailureMinRequests
	}
	if cfg.FailureEpisode.FailureRateThreshold == 0 {
		cfg.FailureEpisode.FailureRateThreshold = DefaultFailureRateThreshold
	}

	webhookHeaders := make(map[string]string, len(cfg.WebhookHeaders))
	for k, v := range cfg.WebhookHeaders {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: webhook header contains invalid control characters", ErrInvalidConfig)
		}
		webhookHeaders[key] = v
	}

	var (
		webhookEndpoint string
		webhookClient   *http.Client
		ownedTransport  *http.Transport
	)
	if trimmedURL := strings.TrimSpace(cfg.WebhookURL); trimmedURL != "" {
		parsedURL, err := guardrails.ValidateWebhookURL(trimmedURL, cfg.AllowPrivateNetworks)
		if err != nil {
			return nil, fmt.Errorf("%w: webhook_url: %w", ErrInvalidConfig, err)
		}
		webhookEndpoint = parsedURL.String()
		if mOpts.httpClient != nil {
			webhookClient = mOpts.httpClient
		} else {
			webhookClient, ownedTransport = newHardenedHTTPClient(cfg.WebhookTimeout, cfg.AllowPrivateNetworks)
		}
	}

	balanceChecks := make([]compiledBalanceCheck, 0, len(cfg.BalanceChecks))
	for i, bc := range cfg.BalanceChecks {
		parsedURL, err := guardrails.ValidateWebhookURL(bc.URL, bc.AllowPrivateNetworks)
		if err != nil {
			closeOwnedTransports(ownedTransport, balanceChecks)
			return nil, fmt.Errorf("%w: balance_checks[%d].url: %w", ErrInvalidConfig, i, err)
		}
		if math.IsNaN(bc.MinBalanceUSD) || math.IsInf(bc.MinBalanceUSD, 0) || bc.MinBalanceUSD < 0 {
			closeOwnedTransports(ownedTransport, balanceChecks)
			return nil, fmt.Errorf("%w: balance_checks[%d].min_balance_usd must be finite and non-negative", ErrInvalidConfig, i)
		}
		if bc.Interval < 0 {
			closeOwnedTransports(ownedTransport, balanceChecks)
			return nil, fmt.Errorf("%w: balance_checks[%d].interval must be non-negative", ErrInvalidConfig, i)
		}
		interval := bc.Interval
		if interval == 0 {
			interval = DefaultBalanceCheckInterval
		}

		header := strings.TrimSpace(bc.APIKeyHeader)
		prefix := bc.APIKeyPrefix
		if header == "" {
			header = "Authorization"
			if prefix == "" {
				prefix = "Bearer "
			}
		}
		if strings.ContainsAny(header, "\r\n") || strings.ContainsAny(prefix, "\r\n") || strings.ContainsAny(bc.APIKey, "\r\n") {
			closeOwnedTransports(ownedTransport, balanceChecks)
			return nil, fmt.Errorf("%w: balance_checks[%d] header/key contains invalid control characters", ErrInvalidConfig, i)
		}

		name := strings.TrimSpace(bc.Name)
		if name == "" {
			name = parsedURL.Hostname()
			if name == "" {
				name = fmt.Sprintf("balance-check-%d", i)
			}
		}

		var (
			bcClient    *http.Client
			bcTransport *http.Transport
		)
		if mOpts.httpClient != nil {
			bcClient = mOpts.httpClient
		} else {
			bcClient, bcTransport = newHardenedHTTPClient(cfg.WebhookTimeout, bc.AllowPrivateNetworks)
		}

		balanceChecks = append(balanceChecks, compiledBalanceCheck{
			name:           name,
			endpoint:       parsedURL.String(),
			apiKey:         bc.APIKey,
			apiKeyHeader:   header,
			apiKeyPrefix:   prefix,
			minBalanceUSD:  bc.MinBalanceUSD,
			interval:       interval,
			httpClient:     bcClient,
			ownedTransport: bcTransport,
		})
	}

	loopCtx, loopCancel := context.WithCancel(context.Background())
	workerCtx, workerCancel := context.WithCancel(context.Background())

	m := &Monitor{
		enabled:         true,
		cfg:             cfg,
		webhookEndpoint: webhookEndpoint,
		webhookFormat:   format,
		webhookHeaders:  webhookHeaders,
		webhookClient:   webhookClient,
		ownedTransport:  ownedTransport,
		balanceChecks:   balanceChecks,
		stateManager:    sm,
		logger:          logger,
		clockFn:         clockFn,
		burstBuckets:    make(map[string]*burstBucket),
		episodes:        make(map[string]*episodeBucket),
		recentAlerts:    make([]Alert, 0, DefaultRecentAlertsLimit),
		quietUntil:      make(map[string]time.Time),
		loopCtx:         loopCtx,
		loopCancel:      loopCancel,
		workerCtx:       workerCtx,
		workerCancel:    workerCancel,
	}

	if webhookEndpoint != "" {
		m.webhookQueue = make(chan Alert, maxWebhookQueueSize)
		m.wg.Add(1)
		go m.webhookWorker()
	}

	return m, nil
}

// Enabled reports whether the alerting monitor is active.
func (m *Monitor) Enabled() bool {
	return m != nil && m.enabled
}

// ObserveUpstreamFailure evaluates an upstream failure for credit exhaustion,
// multi-caller 4xx bursts, and 5xx/transport failure episodes.
func (m *Monitor) ObserveUpstreamFailure(ctx context.Context, provider, model, route string, statusCode int, errMsg string, callerID string) {
	if m == nil || !m.enabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := m.clockFn()
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	route = strings.TrimSpace(route)
	callerID = strings.TrimSpace(callerID)

	var pending []Alert

	// 1. Credit exhaustion detection.
	creditMatched := false
	if m.cfg.CreditExhaustion && IsCreditExhaustion(statusCode, errMsg) {
		creditMatched = true
		scope := firstNonEmpty(provider, route, model, "unknown")
		snippet := sanitizeErrorSnippet(errMsg)
		details := map[string]any{
			"status_code": statusCode,
		}
		if snippet != "" {
			details["error"] = snippet
		}
		msg := fmt.Sprintf("Upstream credit exhaustion detected for %s (HTTP %d)", scope, statusCode)
		if snippet != "" {
			msg = fmt.Sprintf("%s: %s", msg, snippet)
		}
		pending = append(pending, Alert{
			Kind:      AlertKindCreditExhaustion,
			Severity:  SeverityCritical,
			Key:       "credit:" + scope,
			Title:     fmt.Sprintf("Credit exhaustion on %s", scope),
			Message:   msg,
			Provider:  provider,
			Model:     model,
			Route:     route,
			Details:   details,
			Timestamp: now,
		})
	}

	// 2. Multi-caller 4xx burst detection (skip when already classified as credit exhaustion).
	if m.cfg.Burst4xx.Enabled && !creditMatched && statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError && callerID != "" {
		if alert, ok := m.recordBurst4xx(now, provider, model, route, statusCode, errMsg, callerID); ok {
			pending = append(pending, alert)
		}
	}

	// 3. Failure episode tracking (5xx or transport errors where statusCode <= 0).
	if m.cfg.FailureEpisode.Enabled && (statusCode <= 0 || statusCode >= http.StatusInternalServerError) {
		if alert, ok := m.recordEpisodeFailure(now, provider, model, route, statusCode); ok {
			pending = append(pending, alert)
		}
	}

	for _, alert := range pending {
		m.emitAlert(ctx, alert)
	}
}

// ObserveUpstreamSuccess updates rolling failure/latency episode windows, detects P95
// latency regressions, and emits episode_recovered notifications when active episodes heal.
func (m *Monitor) ObserveUpstreamSuccess(ctx context.Context, provider, model, route string, latency time.Duration) {
	if m == nil || !m.enabled || !m.cfg.FailureEpisode.Enabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := m.clockFn()
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	route = strings.TrimSpace(route)
	if latency < 0 {
		latency = 0
	}

	pending := m.recordEpisodeSuccess(now, provider, model, route, latency)
	for _, alert := range pending {
		m.emitAlert(ctx, alert)
	}
}

// CheckBalances queries all configured provider balance endpoints and fires balance_low
// alerts whenever a provider's remaining balance drops below MinBalanceUSD.
func (m *Monitor) CheckBalances(ctx context.Context) error {
	if m == nil || !m.enabled || len(m.balanceChecks) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var errs []error
	for _, bc := range m.balanceChecks {
		if err := m.checkSingleBalance(ctx, bc); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// StartBalanceLoop starts background periodic balance checks for every configured
// BalanceCheckConfig. The loops stop cleanly when ctx is canceled or Close is called.
func (m *Monitor) StartBalanceLoop(ctx context.Context) {
	if m == nil || !m.enabled || len(m.balanceChecks) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.lifecycleMu.Lock()
	if m.closed || m.balanceLoopStarted {
		m.lifecycleMu.Unlock()
		return
	}
	m.balanceLoopStarted = true
	m.wg.Add(1 + len(m.balanceChecks))
	m.lifecycleMu.Unlock()

	loopCtx, cancel := context.WithCancel(ctx)
	go func() {
		defer m.wg.Done()
		defer cancel()
		select {
		case <-m.loopCtx.Done():
		case <-loopCtx.Done():
		}
	}()

	for _, bc := range m.balanceChecks {
		check := bc
		go func() {
			defer m.wg.Done()
			if err := m.checkSingleBalance(loopCtx, check); err != nil && loopCtx.Err() == nil {
				m.logger.Warnw("provider balance check failed", "check", check.name, "error", err)
			}

			ticker := time.NewTicker(check.interval)
			defer ticker.Stop()
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-ticker.C:
					if err := m.checkSingleBalance(loopCtx, check); err != nil && loopCtx.Err() == nil {
						m.logger.Warnw("provider balance check failed", "check", check.name, "error", err)
					}
				}
			}
		}()
	}
}

// Status returns a snapshot of recent alerts (newest first, up to 50), active episodes,
// and cumulative alert counters suitable for GET /v1/alerts/status.
func (m *Monitor) Status() StatusSnapshot {
	if m == nil {
		return StatusSnapshot{
			RecentAlerts:   []Alert{},
			ActiveEpisodes: []EpisodeStatus{},
		}
	}

	m.mu.Lock()
	recent := make([]Alert, 0, len(m.recentAlerts))
	for i := len(m.recentAlerts) - 1; i >= 0; i-- {
		recent = append(recent, cloneAlert(m.recentAlerts[i]))
	}

	active := make([]EpisodeStatus, 0)
	for _, b := range m.episodes {
		if b.failureActive != nil {
			active = append(active, *b.failureActive)
		}
		if b.latencyActive != nil {
			active = append(active, *b.latencyActive)
		}
	}
	m.mu.Unlock()

	slices.SortFunc(active, func(a, b EpisodeStatus) int {
		return strings.Compare(a.Key, b.Key)
	})

	return StatusSnapshot{
		Enabled:        m.enabled,
		RecentAlerts:   recent,
		ActiveEpisodes: active,
		Counters: StatusCounters{
			Fired:         m.fired.Load(),
			Suppressed:    m.suppressed.Load(),
			WebhookErrors: m.webhookErrors.Load(),
		},
	}
}

// Close stops balance check loops, drains queued async webhook deliveries up to ctx's
// deadline, and releases owned HTTP transport connections. Safe to call multiple times.
func (m *Monitor) Close(ctx context.Context) error {
	if m == nil || !m.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.closeOnce.Do(func() {
		m.lifecycleMu.Lock()
		m.closed = true
		m.loopCancel()
		m.lifecycleMu.Unlock()

		m.webhookMu.Lock()
		if !m.webhookClosed {
			m.webhookClosed = true
			if m.webhookQueue != nil {
				close(m.webhookQueue)
			}
		}
		m.webhookMu.Unlock()
	})

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	var retErr error
	select {
	case <-done:
		m.workerCancel()
	case <-ctx.Done():
		m.workerCancel()
		retErr = ctx.Err()
	}

	closeOwnedTransports(m.ownedTransport, m.balanceChecks)
	return retErr
}

func (m *Monitor) recordBurst4xx(now time.Time, provider, model, route string, statusCode int, errMsg, callerID string) (Alert, bool) {
	scope := firstNonEmpty(route, provider, model, "unknown")
	cutoff := now.Add(-m.cfg.Burst4xx.Window)

	m.mu.Lock()
	defer m.mu.Unlock()

	bucket, exists := m.burstBuckets[scope]
	if !exists {
		if len(m.burstBuckets) >= maxTrackedScopes {
			evictOldestBurstScope(m.burstBuckets)
		}
		bucket = &burstBucket{
			callers: make(map[string]time.Time),
		}
		m.burstBuckets[scope] = bucket
	}

	for id, ts := range bucket.callers {
		if ts.Before(cutoff) {
			delete(bucket.callers, id)
		}
	}

	if _, seen := bucket.callers[callerID]; !seen && len(bucket.callers) >= maxCallersPerScope {
		evictOldestCaller(bucket.callers)
	}
	bucket.callers[callerID] = now
	bucket.lastSeenAt = now

	distinctCount := len(bucket.callers)
	if distinctCount < m.cfg.Burst4xx.MinDistinctCallers {
		return Alert{}, false
	}

	details := map[string]any{
		"distinct_callers":     distinctCount,
		"min_distinct_callers": m.cfg.Burst4xx.MinDistinctCallers,
		"window_seconds":       int64(m.cfg.Burst4xx.Window.Seconds()),
		"status_code":          statusCode,
	}
	if snippet := sanitizeErrorSnippet(errMsg); snippet != "" {
		details["sample_error"] = snippet
	}

	return Alert{
		Kind:      AlertKindPassthrough4xxBurst,
		Severity:  SeverityWarning,
		Key:       "4xx_burst:" + scope,
		Title:     fmt.Sprintf("Multi-caller 4xx burst on %s (%d callers)", scope, distinctCount),
		Message:   fmt.Sprintf("%d distinct callers received HTTP 4xx (latest %d) on %s within %s", distinctCount, statusCode, scope, m.cfg.Burst4xx.Window),
		Provider:  provider,
		Model:     model,
		Route:     route,
		Details:   details,
		Timestamp: now,
	}, true
}

func (m *Monitor) recordEpisodeFailure(now time.Time, provider, model, route string, statusCode int) (Alert, bool) {
	scope := episodeScopeKey(provider, model, route)
	cutoff := now.Add(-m.cfg.FailureEpisode.Window)

	m.mu.Lock()
	defer m.mu.Unlock()

	bucket := m.getOrCreateEpisodeLocked(scope, provider, model, route)
	bucket.samples = pruneSamples(bucket.samples, cutoff)
	bucket.samples = appendSampleBounded(bucket.samples, episodeSample{
		ts:     now,
		failed: true,
	})
	bucket.lastSeenAt = now

	total := len(bucket.samples)
	if total < m.cfg.FailureEpisode.MinRequests {
		return Alert{}, false
	}

	failures := 0
	for _, s := range bucket.samples {
		if s.failed {
			failures++
		}
	}

	rate := float64(failures) / float64(total)
	if rate < m.cfg.FailureEpisode.FailureRateThreshold {
		return Alert{}, false
	}

	alertKey := "failure_episode:" + scope
	if bucket.failureActive == nil {
		bucket.failureActive = &EpisodeStatus{
			Key:         alertKey,
			Kind:        AlertKindFailureEpisode,
			Provider:    provider,
			Model:       model,
			Route:       route,
			StartedAt:   now,
			LastSeenAt:  now,
			FailureRate: rate,
			SampleCount: total,
		}
	} else {
		bucket.failureActive.LastSeenAt = now
		bucket.failureActive.FailureRate = rate
		bucket.failureActive.SampleCount = total
	}

	return Alert{
		Kind:     AlertKindFailureEpisode,
		Severity: SeverityCritical,
		Key:      alertKey,
		Title:    fmt.Sprintf("Upstream failure episode on %s (%.1f%% errors)", scope, rate*100),
		Message:  fmt.Sprintf("Upstream %s failure rate %.1f%% (%d/%d requests) exceeded threshold %.1f%% in %s (latest HTTP %d)", scope, rate*100, failures, total, m.cfg.FailureEpisode.FailureRateThreshold*100, m.cfg.FailureEpisode.Window, statusCode),
		Provider: provider,
		Model:    model,
		Route:    route,
		Details: map[string]any{
			"failure_rate":           rate,
			"failure_rate_threshold": m.cfg.FailureEpisode.FailureRateThreshold,
			"failures":               failures,
			"total_requests":         total,
			"window_seconds":         int64(m.cfg.FailureEpisode.Window.Seconds()),
			"latest_status_code":     statusCode,
		},
		Timestamp: now,
	}, true
}

func (m *Monitor) recordEpisodeSuccess(now time.Time, provider, model, route string, latency time.Duration) []Alert {
	scope := episodeScopeKey(provider, model, route)
	cutoff := now.Add(-m.cfg.FailureEpisode.Window)

	m.mu.Lock()
	defer m.mu.Unlock()

	bucket := m.getOrCreateEpisodeLocked(scope, provider, model, route)
	bucket.samples = pruneSamples(bucket.samples, cutoff)
	bucket.samples = appendSampleBounded(bucket.samples, episodeSample{
		ts:      now,
		failed:  false,
		latency: latency,
	})
	bucket.lastSeenAt = now

	total := len(bucket.samples)
	failures := 0
	latencies := make([]time.Duration, 0, total)
	for _, s := range bucket.samples {
		if s.failed {
			failures++
		} else {
			latencies = append(latencies, s.latency)
		}
	}

	var alerts []Alert

	// Check failure episode recovery.
	if bucket.failureActive != nil {
		rate := float64(failures) / float64(total)
		recovered := (total >= m.cfg.FailureEpisode.MinRequests && rate < m.cfg.FailureEpisode.FailureRateThreshold) || (failures == 0 && total > 0)
		if recovered {
			prev := *bucket.failureActive
			bucket.failureActive = nil
			alerts = append(alerts, Alert{
				Kind:     AlertKindEpisodeRecovered,
				Severity: SeverityInfo,
				Key:      "recovered:" + prev.Key,
				Title:    fmt.Sprintf("Recovered: %s failure episode", scope),
				Message:  fmt.Sprintf("Upstream %s recovered from failure episode after %s (current error rate %.1f%% across %d requests)", scope, now.Sub(prev.StartedAt).Round(time.Second), rate*100, total),
				Provider: provider,
				Model:    model,
				Route:    route,
				Details: map[string]any{
					"recovered_kind":   string(AlertKindFailureEpisode),
					"failure_rate":     rate,
					"total_requests":   total,
					"duration_seconds": int64(now.Sub(prev.StartedAt).Seconds()),
				},
				Timestamp: now,
			})
		}
	}

	// Check P95 latency regression & recovery.
	if threshold := m.cfg.FailureEpisode.P95LatencyThreshold; threshold > 0 && len(latencies) >= m.cfg.FailureEpisode.MinRequests {
		p95 := computeP95(latencies)
		alertKey := "latency_regression:" + scope
		if p95 >= threshold {
			if bucket.latencyActive == nil {
				bucket.latencyActive = &EpisodeStatus{
					Key:          alertKey,
					Kind:         AlertKindLatencyRegression,
					Provider:     provider,
					Model:        model,
					Route:        route,
					StartedAt:    now,
					LastSeenAt:   now,
					P95LatencyMs: p95.Milliseconds(),
					SampleCount:  len(latencies),
				}
			} else {
				bucket.latencyActive.LastSeenAt = now
				bucket.latencyActive.P95LatencyMs = p95.Milliseconds()
				bucket.latencyActive.SampleCount = len(latencies)
			}
			alerts = append(alerts, Alert{
				Kind:     AlertKindLatencyRegression,
				Severity: SeverityWarning,
				Key:      alertKey,
				Title:    fmt.Sprintf("P95 latency regression on %s (%s)", scope, p95.Round(time.Millisecond)),
				Message:  fmt.Sprintf("Upstream %s P95 latency %s exceeded threshold %s over %d requests", scope, p95.Round(time.Millisecond), threshold, len(latencies)),
				Provider: provider,
				Model:    model,
				Route:    route,
				Details: map[string]any{
					"p95_latency_ms":           p95.Milliseconds(),
					"p95_latency_threshold_ms": threshold.Milliseconds(),
					"sample_count":             len(latencies),
					"window_seconds":           int64(m.cfg.FailureEpisode.Window.Seconds()),
				},
				Timestamp: now,
			})
		} else if bucket.latencyActive != nil {
			prev := *bucket.latencyActive
			bucket.latencyActive = nil
			alerts = append(alerts, Alert{
				Kind:     AlertKindEpisodeRecovered,
				Severity: SeverityInfo,
				Key:      "recovered:" + prev.Key,
				Title:    fmt.Sprintf("Recovered: %s P95 latency", scope),
				Message:  fmt.Sprintf("Upstream %s P95 latency recovered to %s (threshold %s) after %s", scope, p95.Round(time.Millisecond), threshold, now.Sub(prev.StartedAt).Round(time.Second)),
				Provider: provider,
				Model:    model,
				Route:    route,
				Details: map[string]any{
					"recovered_kind":           string(AlertKindLatencyRegression),
					"p95_latency_ms":           p95.Milliseconds(),
					"p95_latency_threshold_ms": threshold.Milliseconds(),
					"duration_seconds":         int64(now.Sub(prev.StartedAt).Seconds()),
				},
				Timestamp: now,
			})
		}
	}

	return alerts
}

func (m *Monitor) getOrCreateEpisodeLocked(scope, provider, model, route string) *episodeBucket {
	if b, ok := m.episodes[scope]; ok {
		return b
	}
	if len(m.episodes) >= maxTrackedScopes {
		evictOldestEpisodeScope(m.episodes)
	}
	b := &episodeBucket{
		provider: provider,
		model:    model,
		route:    route,
	}
	m.episodes[scope] = b
	return b
}

func (m *Monitor) emitAlert(ctx context.Context, alert Alert) {
	now := alert.Timestamp
	if now.IsZero() {
		now = m.clockFn()
		alert.Timestamp = now
	}

	if m.shouldSuppress(ctx, alert.Key, now) {
		m.suppressed.Add(1)
		return
	}

	m.fired.Add(1)
	cloned := cloneAlert(alert)

	m.mu.Lock()
	if len(m.recentAlerts) >= DefaultRecentAlertsLimit {
		copy(m.recentAlerts, m.recentAlerts[1:])
		m.recentAlerts[len(m.recentAlerts)-1] = cloned
	} else {
		m.recentAlerts = append(m.recentAlerts, cloned)
	}
	m.mu.Unlock()

	switch alert.Severity {
	case SeverityCritical:
		m.logger.Errorw("operational alert fired",
			"kind", alert.Kind,
			"severity", alert.Severity,
			"key", alert.Key,
			"provider", alert.Provider,
			"model", alert.Model,
			"route", alert.Route,
			"title", alert.Title,
		)
	case SeverityInfo:
		m.logger.Infow("operational alert fired",
			"kind", alert.Kind,
			"severity", alert.Severity,
			"key", alert.Key,
			"provider", alert.Provider,
			"model", alert.Model,
			"route", alert.Route,
			"title", alert.Title,
		)
	default:
		m.logger.Warnw("operational alert fired",
			"kind", alert.Kind,
			"severity", alert.Severity,
			"key", alert.Key,
			"provider", alert.Provider,
			"model", alert.Model,
			"route", alert.Route,
			"title", alert.Title,
		)
	}

	if m.webhookEndpoint == "" {
		return
	}

	m.webhookMu.RLock()
	if m.webhookClosed || m.webhookQueue == nil {
		m.webhookMu.RUnlock()
		return
	}
	select {
	case m.webhookQueue <- cloneAlert(alert):
		m.webhookMu.RUnlock()
	default:
		m.webhookMu.RUnlock()
		m.webhookErrors.Add(1)
		m.logger.Warnw("alert webhook queue full, dropping webhook notification", "key", alert.Key, "kind", alert.Kind)
	}
}

func (m *Monitor) shouldSuppress(ctx context.Context, alertKey string, now time.Time) bool {
	if m.cfg.QuietPeriod <= 0 {
		return false
	}

	m.dedupMu.Lock()
	defer m.dedupMu.Unlock()

	// 1. Fast local in-memory quiet-period check.
	if until, ok := m.quietUntil[alertKey]; ok {
		if now.Before(until) {
			return true
		}
		delete(m.quietUntil, alertKey)
	}

	// 2. Cross-pod quiet-period check via state.Manager (falls back to memory on error).
	cacheKey := quietCacheKey(alertKey)
	if m.stateManager != nil {
		val, err := m.stateManager.LoadCache(ctx, cacheKey)
		if err != nil {
			m.logger.Debugw("alert dedup state load failed, falling back to in-memory dedup", "error", err)
		} else if len(val) > 0 {
			if firedUnixNano, parseErr := strconv.ParseInt(strings.TrimSpace(string(val)), 10, 64); parseErr == nil {
				until := time.Unix(0, firedUnixNano).Add(m.cfg.QuietPeriod)
				if now.Before(until) {
					m.recordLocalQuietLocked(alertKey, until, now)
					return true
				}
			} else {
				// Non-timestamp marker written by another pod/implementation; honor TTL presence.
				m.recordLocalQuietLocked(alertKey, now.Add(m.cfg.QuietPeriod), now)
				return true
			}
		}
	}

	// 3. Not suppressed: record marker locally and in shared state.Manager.
	until := now.Add(m.cfg.QuietPeriod)
	m.recordLocalQuietLocked(alertKey, until, now)

	if m.stateManager != nil {
		marker := []byte(strconv.FormatInt(now.UnixNano(), 10))
		if err := m.stateManager.SaveCache(ctx, cacheKey, marker, m.cfg.QuietPeriod); err != nil {
			m.logger.Debugw("alert dedup state save failed, using in-memory dedup only", "error", err)
		}
	}

	return false
}

func (m *Monitor) recordLocalQuietLocked(alertKey string, until, now time.Time) {
	if len(m.quietUntil) >= maxQuietEntries {
		for k, exp := range m.quietUntil {
			if !now.Before(exp) {
				delete(m.quietUntil, k)
			}
		}
		if len(m.quietUntil) >= maxQuietEntries {
			// Evict earliest-expiring key to stay strictly bounded.
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, exp := range m.quietUntil {
				if first || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
					first = false
				}
			}
			if oldestKey != "" {
				delete(m.quietUntil, oldestKey)
			}
		}
	}
	m.quietUntil[alertKey] = until
}

func (m *Monitor) webhookWorker() {
	defer m.wg.Done()
	for alert := range m.webhookQueue {
		if m.workerCtx.Err() != nil {
			return
		}
		if err := m.sendWebhook(m.workerCtx, alert); err != nil {
			m.webhookErrors.Add(1)
			m.logger.Warnw("failed to deliver alert webhook",
				"kind", alert.Kind,
				"key", alert.Key,
				"error", err,
			)
		}
	}
}

func (m *Monitor) sendWebhook(ctx context.Context, alert Alert) error {
	bodyBytes, err := encodeWebhookPayload(m.webhookFormat, alert)
	if err != nil {
		return err
	}

	callCtx, cancel := context.WithTimeout(ctx, m.cfg.WebhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, m.webhookEndpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWebhookFailed, err)
	}
	for k, v := range m.webhookHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.webhookClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWebhookFailed, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%w: HTTP %d", ErrWebhookFailed, resp.StatusCode)
	}
	return nil
}

func (m *Monitor) checkSingleBalance(ctx context.Context, bc compiledBalanceCheck) error {
	callCtx, cancel := context.WithTimeout(ctx, m.cfg.WebhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, bc.endpoint, nil)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBalanceCheckFailed, bc.name, err)
	}
	req.Header.Set("Accept", "application/json")
	if bc.apiKey != "" {
		req.Header.Set(bc.apiKeyHeader, formatAPIKeyHeaderValue(bc.apiKeyPrefix, bc.apiKey))
	}

	resp, err := bc.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBalanceCheckFailed, bc.name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%w: %s: HTTP %d", ErrBalanceCheckFailed, bc.name, resp.StatusCode)
	}

	rawBody, err := readBoundedBody(resp.Body, maxBalanceResponseBytes)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBalanceCheckFailed, bc.name, err)
	}

	remaining, hasLimit, err := parseBalanceRemaining(rawBody)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBalanceCheckFailed, bc.name, err)
	}
	if !hasLimit || remaining >= bc.minBalanceUSD {
		return nil
	}

	severity := SeverityWarning
	if remaining <= 0 {
		severity = SeverityCritical
	}

	m.emitAlert(ctx, Alert{
		Kind:     AlertKindBalanceLow,
		Severity: severity,
		Key:      "balance_low:" + bc.name,
		Title:    fmt.Sprintf("Low balance for %s ($%.2f remaining)", bc.name, remaining),
		Message:  fmt.Sprintf("Provider %s remaining balance $%.4f is below minimum threshold $%.2f", bc.name, remaining, bc.minBalanceUSD),
		Provider: bc.name,
		Details: map[string]any{
			"check_name":      bc.name,
			"remaining_usd":   remaining,
			"min_balance_usd": bc.minBalanceUSD,
		},
		Timestamp: m.clockFn(),
	})

	return nil
}

type balanceResponse struct {
	Data *struct {
		Limit          *float64 `json:"limit"`
		Usage          *float64 `json:"usage"`
		LimitRemaining *float64 `json:"limit_remaining"`
		TotalCredits   *float64 `json:"total_credits"`
		TotalUsage     *float64 `json:"total_usage"`
		RemainingUSD   *float64 `json:"remaining_usd"`
		Balance        *float64 `json:"balance"`
	} `json:"data"`
	RemainingUSD *float64 `json:"remaining_usd"`
	Balance      *float64 `json:"balance"`
	BalanceUSD   *float64 `json:"balance_usd"`
}

func parseBalanceRemaining(raw []byte) (remaining float64, hasLimit bool, err error) {
	var parsed balanceResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, false, fmt.Errorf("invalid balance JSON: %w", err)
	}

	checkFinite := func(v float64) (float64, bool, error) {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false, fmt.Errorf("non-finite balance value")
		}
		return v, true, nil
	}

	if parsed.Data != nil {
		d := parsed.Data
		switch {
		case d.LimitRemaining != nil:
			return checkFinite(*d.LimitRemaining)
		case d.Limit != nil && d.Usage != nil:
			return checkFinite(*d.Limit - *d.Usage)
		case d.TotalCredits != nil && d.TotalUsage != nil:
			return checkFinite(*d.TotalCredits - *d.TotalUsage)
		case d.RemainingUSD != nil:
			return checkFinite(*d.RemainingUSD)
		case d.Balance != nil:
			return checkFinite(*d.Balance)
		case d.Limit == nil && d.LimitRemaining == nil && d.Usage != nil:
			// OpenRouter unlimited key (no cap set): no low-balance condition.
			return 0, false, nil
		}
	}

	switch {
	case parsed.RemainingUSD != nil:
		return checkFinite(*parsed.RemainingUSD)
	case parsed.Balance != nil:
		return checkFinite(*parsed.Balance)
	case parsed.BalanceUSD != nil:
		return checkFinite(*parsed.BalanceUSD)
	default:
		return 0, false, fmt.Errorf("no recognized balance field in response")
	}
}

type slackTextObject struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type slackBlock struct {
	Type     string            `json:"type"`
	Text     *slackTextObject  `json:"text,omitempty"`
	Fields   []slackTextObject `json:"fields,omitempty"`
	Elements []slackTextObject `json:"elements,omitempty"`
}

type slackWebhookPayload struct {
	Text      string         `json:"text"`
	Blocks    []slackBlock   `json:"blocks"`
	Kind      AlertKind      `json:"kind"`
	Severity  string         `json:"severity"`
	Key       string         `json:"key"`
	Provider  string         `json:"provider,omitempty"`
	Model     string         `json:"model,omitempty"`
	Route     string         `json:"route,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

func encodeWebhookPayload(format string, alert Alert) ([]byte, error) {
	if format == WebhookFormatJSON {
		return json.Marshal(alert)
	}

	headerText := truncateRunes(fmt.Sprintf("[%s] %s", strings.ToUpper(alert.Severity), alert.Title), 150)
	fields := []slackTextObject{
		{Type: "mrkdwn", Text: fmt.Sprintf("*Kind:*\n`%s`", alert.Kind)},
		{Type: "mrkdwn", Text: fmt.Sprintf("*Severity:*\n`%s`", alert.Severity)},
	}
	if alert.Provider != "" {
		fields = append(fields, slackTextObject{Type: "mrkdwn", Text: fmt.Sprintf("*Provider:*\n`%s`", alert.Provider)})
	}
	if alert.Model != "" {
		fields = append(fields, slackTextObject{Type: "mrkdwn", Text: fmt.Sprintf("*Model:*\n`%s`", alert.Model)})
	}
	if alert.Route != "" {
		fields = append(fields, slackTextObject{Type: "mrkdwn", Text: fmt.Sprintf("*Route:*\n`%s`", alert.Route)})
	}

	blocks := []slackBlock{
		{
			Type: "header",
			Text: &slackTextObject{Type: "plain_text", Text: headerText},
		},
		{
			Type: "section",
			Text: &slackTextObject{Type: "mrkdwn", Text: alert.Message},
		},
		{
			Type:   "section",
			Fields: fields,
		},
		{
			Type: "context",
			Elements: []slackTextObject{
				{Type: "mrkdwn", Text: fmt.Sprintf("Key: `%s` | Timestamp: `%s`", alert.Key, alert.Timestamp.UTC().Format(time.RFC3339))},
			},
		},
	}

	payload := slackWebhookPayload{
		Text:      fmt.Sprintf("[%s] %s — %s", strings.ToUpper(alert.Severity), alert.Title, alert.Message),
		Blocks:    blocks,
		Kind:      alert.Kind,
		Severity:  alert.Severity,
		Key:       alert.Key,
		Provider:  alert.Provider,
		Model:     alert.Model,
		Route:     alert.Route,
		Details:   alert.Details,
		Timestamp: alert.Timestamp,
	}
	return json.Marshal(payload)
}

func newHardenedHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *http.Transport) {
	transport := guardrails.SafeTransport(allowPrivate)
	transport.ResponseHeaderTimeout = timeout
	if allowPrivate {
		transport.Proxy = http.ProxyFromEnvironment
	} else {
		transport.Proxy = nil
	}

	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > DefaultMaxRedirects {
				return fmt.Errorf("%w: too many redirects", guardrails.ErrBlockedURL)
			}
			if _, err := guardrails.ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			if len(via) == 0 || !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: cross-origin redirect is not permitted", guardrails.ErrBlockedURL)
			}
			return nil
		},
	}
	return client, transport
}

func closeOwnedTransports(webhookTransport *http.Transport, checks []compiledBalanceCheck) {
	if webhookTransport != nil {
		webhookTransport.CloseIdleConnections()
	}
	for _, bc := range checks {
		if bc.ownedTransport != nil {
			bc.ownedTransport.CloseIdleConnections()
		}
	}
}

func quietCacheKey(alertKey string) string {
	sum := sha256.Sum256([]byte(alertKey))
	return quietCacheKeyPrefix + hex.EncodeToString(sum[:])
}

func episodeScopeKey(provider, model, route string) string {
	switch {
	case provider != "" && model != "":
		return provider + ":" + model
	case provider != "":
		return provider
	case route != "":
		return route
	case model != "":
		return model
	default:
		return "unknown"
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func pruneSamples(samples []episodeSample, cutoff time.Time) []episodeSample {
	idx := 0
	for idx < len(samples) && samples[idx].ts.Before(cutoff) {
		idx++
	}
	if idx == 0 {
		return samples
	}
	remaining := len(samples) - idx
	copy(samples, samples[idx:])
	return samples[:remaining]
}

func appendSampleBounded(samples []episodeSample, s episodeSample) []episodeSample {
	if len(samples) >= maxEpisodeSamples {
		copy(samples, samples[1:])
		samples[len(samples)-1] = s
		return samples
	}
	return append(samples, s)
}

func computeP95(latencies []time.Duration) time.Duration {
	if len(latencies) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(latencies))
	copy(sorted, latencies)
	slices.Sort(sorted)
	idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func evictOldestBurstScope(m map[string]*burstBucket) {
	var oldestKey string
	var oldestTS time.Time
	first := true
	for k, b := range m {
		if first || b.lastSeenAt.Before(oldestTS) {
			oldestKey = k
			oldestTS = b.lastSeenAt
			first = false
		}
	}
	if oldestKey != "" {
		delete(m, oldestKey)
	}
}

func evictOldestCaller(m map[string]time.Time) {
	var oldestID string
	var oldestTS time.Time
	first := true
	for id, ts := range m {
		if first || ts.Before(oldestTS) {
			oldestID = id
			oldestTS = ts
			first = false
		}
	}
	if oldestID != "" {
		delete(m, oldestID)
	}
}

func evictOldestEpisodeScope(m map[string]*episodeBucket) {
	var oldestKey string
	var oldestTS time.Time
	first := true
	for k, b := range m {
		if first || b.lastSeenAt.Before(oldestTS) {
			oldestKey = k
			oldestTS = b.lastSeenAt
			first = false
		}
	}
	if oldestKey != "" {
		delete(m, oldestKey)
	}
}

func cloneAlert(a Alert) Alert {
	out := a
	if len(a.Details) > 0 {
		out.Details = make(map[string]any, len(a.Details))
		for k, v := range a.Details {
			out.Details[k] = v
		}
	}
	return out
}

func sanitizeErrorSnippet(errMsg string) string {
	trimmed := strings.TrimSpace(errMsg)
	if trimmed == "" {
		return ""
	}
	collapsed := strings.Join(strings.Fields(trimmed), " ")
	redacted := secretTokenPattern.ReplaceAllString(collapsed, "[REDACTED]")
	return truncateRunes(redacted, maxErrorSnippetRunes)
}

func formatAPIKeyHeaderValue(prefix, apiKey string) string {
	if prefix == "" {
		return apiKey
	}
	if strings.HasSuffix(prefix, " ") {
		return prefix + apiKey
	}
	return prefix + " " + apiKey
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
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

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeded limit of %d bytes", maxBytes)
	}
	return data, nil
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(a.Hostname())
	hostB := strings.ToLower(b.Hostname())
	if hostA == "" || hostA != hostB {
		return false
	}
	portA := effectivePort(a)
	portB := effectivePort(b)
	return portA != "" && portA == portB
}
