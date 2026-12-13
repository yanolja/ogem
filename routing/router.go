package routing

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/state"
)

// RoutingStrategy defines different routing strategies
type RoutingStrategy string

const (
	// StrategyLatency routes to the endpoint with lowest latency (default)
	StrategyLatency RoutingStrategy = "latency"

	// StrategyCost routes to the endpoint with lowest cost
	StrategyCost RoutingStrategy = "cost"

	// StrategyRoundRobin distributes requests evenly across endpoints
	StrategyRoundRobin RoutingStrategy = "round_robin"

	// StrategyWeightedRoundRobin distributes requests based on endpoint weights
	StrategyWeightedRoundRobin RoutingStrategy = "weighted_round_robin"

	// StrategyLeastConnections routes to endpoint with fewest active connections
	StrategyLeastConnections RoutingStrategy = "least_connections"

	// StrategyRandomWeighted randomly selects endpoint based on weights
	StrategyRandomWeighted RoutingStrategy = "random_weighted"

	// StrategyPerformanceBased routes based on combined performance metrics
	StrategyPerformanceBased RoutingStrategy = "performance_based"

	// StrategyAdaptive dynamically adapts strategy based on conditions
	StrategyAdaptive RoutingStrategy = "adaptive"

	// StrategyFillFirst sticks to the highest-priority healthy, non-cooled-down
	// endpoint until it hits quota/rate-limit/cooldown, maximizing prompt-cache hits.
	StrategyFillFirst RoutingStrategy = "fill_first"

	// StrategyUsageBased routes to the endpoint with the lowest current RPM/TPM
	// utilization ratio using local sliding-window counters and an optional shared hook.
	StrategyUsageBased RoutingStrategy = "usage_based"
)

// RoutingConfig represents routing configuration
type RoutingConfig struct {
	// Primary routing strategy
	Strategy RoutingStrategy `yaml:"strategy"`

	// Fallback strategy if primary fails
	FallbackStrategy RoutingStrategy `yaml:"fallback_strategy"`

	// Cost weight factor (0.0 to 1.0) for performance-based routing
	CostWeight float64 `yaml:"cost_weight"`

	// Latency weight factor (0.0 to 1.0) for performance-based routing
	LatencyWeight float64 `yaml:"latency_weight"`

	// Success rate weight factor (0.0 to 1.0) for performance-based routing
	SuccessRateWeight float64 `yaml:"success_rate_weight"`

	// Load weight factor (0.0 to 1.0) for performance-based routing
	LoadWeight float64 `yaml:"load_weight"`

	// Adaptive thresholds
	AdaptiveConfig *AdaptiveConfig `yaml:"adaptive,omitempty"`

	// Endpoint weights for weighted strategies
	EndpointWeights map[string]float64 `yaml:"endpoint_weights,omitempty"`

	// Circuit breaker configuration
	CircuitBreaker *CircuitBreakerConfig `yaml:"circuit_breaker,omitempty"`

	// Session affinity (sticky routing) configuration
	SessionAffinity *SessionAffinityConfig `yaml:"session_affinity,omitempty" json:"session_affinity,omitempty"`

	// Cross-pod shared latency metrics configuration
	SharedMetrics *SharedMetricsConfig `yaml:"shared_metrics,omitempty" json:"shared_metrics,omitempty"`

	// Cold-leg warmup exploration configuration
	Warmup *WarmupConfig `yaml:"warmup,omitempty" json:"warmup,omitempty"`

	// Enable request routing metrics collection
	EnableMetrics bool `yaml:"enable_metrics"`
}

// AdaptiveConfig configures adaptive routing behavior
type AdaptiveConfig struct {
	// Switch to cost-based routing when cost difference exceeds threshold
	CostThreshold float64 `yaml:"cost_threshold"`

	// Switch to latency-based routing when latency difference exceeds threshold (ms)
	LatencyThreshold time.Duration `yaml:"latency_threshold"`

	// Switch to least-connections when load difference exceeds threshold
	LoadThreshold float64 `yaml:"load_threshold"`

	// Evaluation interval for strategy adaptation
	EvaluationInterval time.Duration `yaml:"evaluation_interval"`

	// Minimum samples before switching strategies
	MinSamples int `yaml:"min_samples"`
}

// CircuitBreakerConfig configures circuit breaker behavior
type CircuitBreakerConfig struct {
	// Failure threshold to open circuit
	FailureThreshold int `yaml:"failure_threshold"`

	// Success threshold to close circuit
	SuccessThreshold int `yaml:"success_threshold"`

	// Timeout before attempting to close circuit
	Timeout time.Duration `yaml:"timeout"`
}

const (
	latencyRingSize        = 64
	minAdaptiveHedgeSample = 10
	minAdaptiveHedgeDelay  = 10 * time.Millisecond
	maxAdaptiveHedgeDelay  = 5 * time.Second
	throughputTPSAlpha     = 0.2
	emaCASMaxAttempts      = 2
	fiveMinNanos           = int64(5 * time.Minute)
	oneMinNanos            = int64(time.Minute)
	oneMsNanos             = int64(time.Millisecond)

	circuitStateClosed   int32 = 0
	circuitStateOpen     int32 = 1
	circuitStateHalfOpen int32 = 2
)

type usageMinuteBucket struct {
	minute atomic.Int64 // unix minute = unixNano / oneMinNanos (0 = unused)
	reqs   atomic.Int64
	tokens atomic.Int64
	_      [40]byte // pad to 64 bytes (one cache line)
}

// EndpointMetrics tracks performance metrics for an endpoint.
// Hot counters, EMA estimators, rolling latency samples, and usage buckets use
// lock-free atomics with cache-line padding so RecordRequestResult,
// RecordTokenUsage, and RecordOutputTokens acquire zero mutexes on hot paths.
type EndpointMetrics struct {
	// Basic metrics (updated atomically directly on the exported fields)
	TotalRequests      int64 `json:"total_requests"`
	SuccessfulRequests int64 `json:"successful_requests"`
	FailedRequests     int64 `json:"failed_requests"`
	_                  [40]byte

	ActiveConnections int64 `json:"active_connections"`
	_                 [56]byte

	// Performance metrics (exported snapshot fields; live values stored in atomics below)
	AverageLatency time.Duration `json:"average_latency"`
	AverageCost    float64       `json:"average_cost"`
	ThroughputRPM  float64       `json:"throughput_rpm"`
	ThroughputTPM  float64       `json:"throughput_tpm"`
	ThroughputTPS  float64       `json:"throughput_tps"`

	// Time-windowed metrics (last 5 minutes)
	RecentLatency     time.Duration `json:"recent_latency"`
	RecentSuccessRate float64       `json:"recent_success_rate"`
	RecentCost        float64       `json:"recent_cost"`

	// Circuit breaker state (legacy mode when no external CircuitBreakerRegistry is wired)
	CircuitState         CircuitState `json:"circuit_state"`
	LastFailureTime      time.Time    `json:"last_failure_time"`
	ConsecutiveFailures  int          `json:"consecutive_failures"`
	ConsecutiveSuccesses int          `json:"consecutive_successes"`

	// LastUsed records the most recent time a request completed against this endpoint.
	// Used by cold-leg warmup exploration to detect stale legs.
	LastUsed time.Time `json:"last_used,omitempty"`

	// Lock-free hot EMA & window atomics isolated on separate cache lines.
	_                     [64]byte
	avgLatencyNS          atomic.Int64
	avgCostBits           atomic.Uint64
	recentLatencyNS       atomic.Int64
	recentCostBits        atomic.Uint64
	recentSuccessRateBits atomic.Uint64
	hasRecentStats        atomic.Bool
	_                     [23]byte

	lastUpdatedNanos    atomic.Int64
	rpmWindowStartNanos atomic.Int64
	rpmWindowRequests   atomic.Int64
	_                   [40]byte

	consecFailures   atomic.Int64
	consecSuccesses  atomic.Int64
	lastFailureNanos atomic.Int64
	circuitStateAtom atomic.Int32
	legacyNeedsReset atomic.Bool
	_                [35]byte

	tpsBits atomic.Uint64
	_       [56]byte

	// Lock-free rolling TTFT / latency ring buffer (1-biased nanoseconds; 0 = empty).
	// Strided slot indexing ((seq*9)&(latencyRingSize-1)) spreads consecutive writers
	// across distinct cache lines while visiting all 64 slots bijectively.
	latencyWriteSeq atomic.Uint64
	_               [56]byte
	latencyRing     [latencyRingSize]atomic.Int64

	// Lock-free 1-minute sliding-window usage buckets (rotates once per 60s).
	usageBuckets  [2]usageMinuteBucket
	usageRotateMu sync.Mutex

	// Snapshot-only fields populated on copies returned by GetEndpointMetrics
	latencySamples [latencyRingSize]time.Duration
	latencyCursor  int
	latencyCount   int

	// Cross-pod shared metrics state (protected by mutex; background sync only)
	sharedP50             time.Duration
	sharedP95             time.Duration
	sharedSamples         int64
	lastPublishedRequests int64
	lastPublishedAt       time.Time

	// Legacy test-override field (protected by mutex; never written on hot path)
	lastUpdated time.Time
	mutex       sync.RWMutex
}

func updateEMADuration(dst *atomic.Int64, sample time.Duration, alpha float64) {
	s := int64(sample)
	for attempt := 0; attempt < emaCASMaxAttempts; attempt++ {
		cur := dst.Load()
		next := int64(float64(cur)*(1-alpha) + float64(s)*alpha)
		if next == cur {
			return
		}
		if dst.CompareAndSwap(cur, next) {
			return
		}
	}
}

func updateEMAFloat64(dst *atomic.Uint64, sample, alpha float64) {
	for attempt := 0; attempt < emaCASMaxAttempts; attempt++ {
		curBits := dst.Load()
		cur := math.Float64frombits(curBits)
		next := cur*(1-alpha) + sample*alpha
		nextBits := math.Float64bits(next)
		if nextBits == curBits {
			return
		}
		if dst.CompareAndSwap(curBits, nextBits) {
			return
		}
	}
}

func (m *EndpointMetrics) loadTotalRequests() int64 {
	return atomic.LoadInt64(&m.TotalRequests)
}

func (m *EndpointMetrics) loadSuccessfulRequests() int64 {
	return atomic.LoadInt64(&m.SuccessfulRequests)
}

func (m *EndpointMetrics) loadFailedRequests() int64 {
	return atomic.LoadInt64(&m.FailedRequests)
}

func (m *EndpointMetrics) loadActiveConnections() int64 {
	return atomic.LoadInt64(&m.ActiveConnections)
}

func (m *EndpointMetrics) loadAverageLatency() time.Duration {
	if m.hasRecentStats.Load() {
		return time.Duration(m.avgLatencyNS.Load())
	}
	if v := m.avgLatencyNS.Load(); v != 0 {
		return time.Duration(v)
	}
	return m.AverageLatency
}

func (m *EndpointMetrics) loadAverageCost() float64 {
	if m.hasRecentStats.Load() {
		return math.Float64frombits(m.avgCostBits.Load())
	}
	return m.AverageCost
}

func (m *EndpointMetrics) loadRecentLatency() time.Duration {
	if m.hasRecentStats.Load() {
		return time.Duration(m.recentLatencyNS.Load())
	}
	if v := m.recentLatencyNS.Load(); v != 0 {
		return time.Duration(v)
	}
	return m.RecentLatency
}

func (m *EndpointMetrics) loadRecentCost() float64 {
	if m.hasRecentStats.Load() {
		return math.Float64frombits(m.recentCostBits.Load())
	}
	return m.RecentCost
}

func (m *EndpointMetrics) loadRecentSuccessRate() float64 {
	if m.hasRecentStats.Load() {
		return math.Float64frombits(m.recentSuccessRateBits.Load())
	}
	return m.RecentSuccessRate
}

func (m *EndpointMetrics) loadThroughputTPS() float64 {
	if bits := m.tpsBits.Load(); bits != 0 {
		return math.Float64frombits(bits)
	}
	return m.ThroughputTPS
}

func (m *EndpointMetrics) loadThroughputRPM(nowNano int64) float64 {
	winStart := m.rpmWindowStartNanos.Load()
	if winStart == 0 {
		return m.ThroughputRPM
	}
	lastUp := m.lastUpdatedNanos.Load()
	if lastUp > 0 && nowNano-lastUp > fiveMinNanos {
		return 0
	}
	winReqs := m.rpmWindowRequests.Load()
	if winReqs <= 1 {
		return 0
	}
	endNano := lastUp
	if endNano <= winStart {
		endNano = nowNano
	}
	elapsed := endNano - winStart
	if elapsed <= 0 {
		return 0
	}
	return float64(winReqs) / (float64(elapsed) / float64(oneMinNanos))
}

func (m *EndpointMetrics) loadLastUsed() time.Time {
	m.mutex.RLock()
	override := m.LastUsed
	m.mutex.RUnlock()
	if !override.IsZero() {
		return override
	}
	if ns := m.lastUpdatedNanos.Load(); ns > 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

func (m *EndpointMetrics) incActiveConnections() {
	atomic.AddInt64(&m.ActiveConnections, 1)
}

func (m *EndpointMetrics) decActiveConnections() {
	for {
		cur := atomic.LoadInt64(&m.ActiveConnections)
		if cur <= 0 {
			return
		}
		if atomic.CompareAndSwapInt64(&m.ActiveConnections, cur, cur-1) {
			return
		}
	}
}

// recordLatencySampleAtomic inserts a latency sample into the fixed-size lock-free ring buffer.
func (m *EndpointMetrics) recordLatencySampleAtomic(d time.Duration) {
	if d < 0 {
		d = 0
	}
	seq := m.latencyWriteSeq.Add(1) - 1
	m.latencyRing[(seq*9)&(latencyRingSize-1)].Store(int64(d) + 1)
}

func (m *EndpointMetrics) snapshotLatencySamples(dst *[latencyRingSize]time.Duration) (count int, cursor int) {
	seq := m.latencyWriteSeq.Load()
	if seq == 0 {
		m.mutex.RLock()
		count = m.latencyCount
		if count > latencyRingSize {
			count = latencyRingSize
		}
		if count > 0 {
			copy(dst[:count], m.latencySamples[:count])
		}
		cursor = m.latencyCursor
		m.mutex.RUnlock()
		return count, cursor
	}
	if seq < uint64(latencyRingSize) {
		limit := int(seq) // #nosec G115 -- seq < latencyRingSize (64)
		for i := 0; i < limit; i++ {
			if v := m.latencyRing[(uint64(i)*9)&(latencyRingSize-1)].Load(); v > 0 {
				dst[count] = time.Duration(v - 1)
				count++
			}
		}
		return count, limit
	}
	for i := 0; i < latencyRingSize; i++ {
		if v := m.latencyRing[i].Load(); v > 0 {
			dst[count] = time.Duration(v - 1)
			count++
		}
	}
	return count, int(seq & (latencyRingSize - 1)) // #nosec G115 -- masked to [0, 63]
}

// P50Latency returns the 50th-percentile (median) latency across the rolling sample window.
// Falls back to remote cross-pod shared P50 when no local samples exist.
// Returns 0 if no samples have been recorded.
func (m *EndpointMetrics) P50Latency() time.Duration {
	if m == nil {
		return 0
	}
	var buf [latencyRingSize]time.Duration
	count, _ := m.snapshotLatencySamples(&buf)
	if count > 0 {
		return computePercentile(buf[:count], 0.50)
	}
	m.mutex.RLock()
	d := m.sharedP50
	m.mutex.RUnlock()
	return d
}

// P95Latency returns the 95th-percentile latency across the rolling sample window.
// Falls back to remote cross-pod shared P95 when no local samples exist.
// Returns 0 if no samples have been recorded.
func (m *EndpointMetrics) P95Latency() time.Duration {
	if m == nil {
		return 0
	}
	var buf [latencyRingSize]time.Duration
	count, _ := m.snapshotLatencySamples(&buf)
	if count > 0 {
		return computePercentile(buf[:count], 0.95)
	}
	m.mutex.RLock()
	d := m.sharedP95
	m.mutex.RUnlock()
	return d
}

func (m *EndpointMetrics) percentileLatency(p float64) time.Duration {
	var buf [latencyRingSize]time.Duration
	count, _ := m.snapshotLatencySamples(&buf)
	if count <= 0 {
		return 0
	}
	return computePercentile(buf[:count], p)
}

func computePercentile(samples []time.Duration, p float64) time.Duration {
	n := len(samples)
	if n == 0 {
		return 0
	}
	slices.Sort(samples)
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return samples[idx]
}

// CircuitState represents circuit breaker state
type CircuitState string

const (
	CircuitClosed   CircuitState = "closed"
	CircuitOpen     CircuitState = "open"
	CircuitHalfOpen CircuitState = "half_open"
)

// UsageSnapshot represents current RPM/TPM usage and optional ceilings for an endpoint,
// typically supplied by a Valkey/Redis shared usage counter hook for StrategyUsageBased.
type UsageSnapshot struct {
	CurrentRPM float64 `json:"current_rpm"`
	CurrentTPM float64 `json:"current_tpm"`
	RPMLimit   int     `json:"rpm_limit,omitempty"`
	TPMLimit   int     `json:"tpm_limit,omitempty"`
}

// SharedUsageHook reads optional cross-pod (e.g. Valkey/Redis) RPM/TPM usage counters
// for (provider, region, model) during StrategyUsageBased endpoint selection.
type SharedUsageHook func(ctx context.Context, provider, region, model string) (UsageSnapshot, bool)

type routerEndpointKey struct {
	provider string
	region   string
}

type routingMetricLabelKey struct {
	strategy       RoutingStrategy
	provider       string
	region         string
	totalEndpoints int
}

const maxCachedMetricLabelSets = 2048

// Router provides intelligent routing capabilities
type Router struct {
	config            *RoutingConfig
	configPtr         atomic.Pointer[RoutingConfig]
	endpointMetrics   map[string]*EndpointMetrics
	metricsSnap       atomic.Pointer[map[routerEndpointKey]*EndpointMetrics]
	metricLabelsCache sync.Map // map[routingMetricLabelKey]map[string]string
	metricLabelsCount atomic.Int64
	roundRobinIdx     atomic.Uint64
	adaptiveState     *AdaptiveState
	adaptivePtr       atomic.Pointer[AdaptiveState]
	podID             string
	stateManager      state.Manager
	residencyRegistry *ResidencyRegistry
	residencyPtr      atomic.Pointer[ResidencyRegistry]
	affinityRouter    *SessionAffinityRouter
	cooldownTracker   *ModelCooldownTracker
	cooldownPtr       atomic.Pointer[ModelCooldownTracker]
	circuitBreakers   atomic.Pointer[CircuitBreakerRegistry]
	sharedUsageHook   SharedUsageHook
	sharedUsagePtr    atomic.Pointer[SharedUsageHook]
	knownEndpoints    map[string]struct{}
	lastMergedRemote  map[string]remoteMergeStamp
	warmupCounter     atomic.Uint64
	syncMu            sync.Mutex
	syncCancel        context.CancelFunc
	syncDone          chan struct{}
	closed            bool
	// costCalculator removed as cost package has standalone functions
	monitor *monitoring.MonitoringManager
	logger  *zap.SugaredLogger
	mutex   sync.RWMutex
}

// AdaptiveState tracks adaptive routing decisions
type AdaptiveState struct {
	CurrentStrategy RoutingStrategy
	LastEvaluation  time.Time
	SampleCount     int
	StrategyHistory []StrategyChange
	mutex           sync.RWMutex
}

// StrategyChange records when and why routing strategy changed
type StrategyChange struct {
	Timestamp    time.Time              `json:"timestamp"`
	FromStrategy RoutingStrategy        `json:"from_strategy"`
	ToStrategy   RoutingStrategy        `json:"to_strategy"`
	Reason       string                 `json:"reason"`
	Metrics      map[string]interface{} `json:"metrics"`
}

// IsValidStrategy reports whether s is one of the closed set of supported routing strategies.
func IsValidStrategy(s RoutingStrategy) bool {
	switch s {
	case StrategyLatency,
		StrategyCost,
		StrategyRoundRobin,
		StrategyWeightedRoundRobin,
		StrategyLeastConnections,
		StrategyRandomWeighted,
		StrategyPerformanceBased,
		StrategyAdaptive,
		StrategyFillFirst,
		StrategyUsageBased:
		return true
	default:
		return false
	}
}

// ConfigPatch describes validated, partial updates to Router configuration.
type ConfigPatch struct {
	Strategy          *RoutingStrategy   `json:"strategy,omitempty"`
	FallbackStrategy  *RoutingStrategy   `json:"fallback_strategy,omitempty"`
	CostWeight        *float64           `json:"cost_weight,omitempty"`
	LatencyWeight     *float64           `json:"latency_weight,omitempty"`
	SuccessRateWeight *float64           `json:"success_rate_weight,omitempty"`
	LoadWeight        *float64           `json:"load_weight,omitempty"`
	EndpointWeights   map[string]float64 `json:"endpoint_weights,omitempty"`
}

// HealthSnapshot is a thread-safe value view of router health.
type HealthSnapshot struct {
	Initialized       bool
	Strategy          RoutingStrategy
	MonitoringEnabled bool
	HasAdaptive       bool
	AdaptiveStrategy  RoutingStrategy
	LastEvaluation    time.Time
	StrategyChanges   int
}

func cloneRoutingConfig(src *RoutingConfig) *RoutingConfig {
	if src == nil {
		return DefaultRoutingConfig()
	}
	cp := *src
	if src.AdaptiveConfig != nil {
		ac := *src.AdaptiveConfig
		cp.AdaptiveConfig = &ac
	}
	if src.CircuitBreaker != nil {
		cb := *src.CircuitBreaker
		cp.CircuitBreaker = &cb
	}
	if src.SessionAffinity != nil {
		sa := *src.SessionAffinity
		sa.Models = slices.Clone(src.SessionAffinity.Models)
		cp.SessionAffinity = &sa
	}
	if src.SharedMetrics != nil {
		sm := *src.SharedMetrics
		cp.SharedMetrics = &sm
	}
	if src.Warmup != nil {
		w := *src.Warmup
		cp.Warmup = &w
	}
	if src.EndpointWeights != nil {
		cp.EndpointWeights = make(map[string]float64, len(src.EndpointWeights))
		for k, v := range src.EndpointWeights {
			cp.EndpointWeights[k] = v
		}
	}
	return &cp
}

func isValidWeight(w float64) bool {
	return !math.IsNaN(w) && !math.IsInf(w, 0) && w >= 0
}

// NewRouter creates a new intelligent router
func NewRouter(config *RoutingConfig, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) *Router {
	cfg := cloneRoutingConfig(config)

	// Normalize weights for performance-based routing
	totalWeight := cfg.CostWeight + cfg.LatencyWeight + cfg.SuccessRateWeight + cfg.LoadWeight
	if totalWeight > 0 {
		cfg.CostWeight /= totalWeight
		cfg.LatencyWeight /= totalWeight
		cfg.SuccessRateWeight /= totalWeight
		cfg.LoadWeight /= totalWeight
	}

	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	router := &Router{
		config:           cfg,
		endpointMetrics:  make(map[string]*EndpointMetrics),
		podID:            generatePodID(),
		knownEndpoints:   make(map[string]struct{}),
		lastMergedRemote: make(map[string]remoteMergeStamp),
		monitor:          monitor,
		logger:           logger,
	}
	if cfg.SessionAffinity != nil {
		router.affinityRouter = NewSessionAffinityRouter(cfg.SessionAffinity, nil, logger)
	}

	// Initialize adaptive state if using adaptive routing
	if cfg.Strategy == StrategyAdaptive {
		router.adaptiveState = &AdaptiveState{
			CurrentStrategy: StrategyLatency, // Start with latency-based
			LastEvaluation:  time.Now(),
			StrategyHistory: make([]StrategyChange, 0),
		}
		router.adaptivePtr.Store(router.adaptiveState)
	}
	router.configPtr.Store(cfg)

	return router
}

// loadConfig returns the current immutable RoutingConfig snapshot.
func (r *Router) loadConfig() *RoutingConfig {
	if cfg := r.configPtr.Load(); cfg != nil {
		return cfg
	}
	r.mutex.RLock()
	cfg := r.config
	r.mutex.RUnlock()
	return cfg
}

// loadAdaptiveState returns the adaptive state pointer safely.
func (r *Router) loadAdaptiveState() *AdaptiveState {
	return r.adaptivePtr.Load()
}

// UpdateConfig validates and atomically applies a ConfigPatch using copy-on-write.
// Returns a value copy of the updated RoutingConfig.
func (r *Router) UpdateConfig(patch ConfigPatch) (RoutingConfig, error) {
	if patch.Strategy != nil && !IsValidStrategy(*patch.Strategy) {
		return RoutingConfig{}, fmt.Errorf("invalid routing strategy: %q", *patch.Strategy)
	}
	if patch.FallbackStrategy != nil && !IsValidStrategy(*patch.FallbackStrategy) {
		return RoutingConfig{}, fmt.Errorf("invalid fallback strategy: %q", *patch.FallbackStrategy)
	}
	if patch.CostWeight != nil && !isValidWeight(*patch.CostWeight) {
		return RoutingConfig{}, fmt.Errorf("invalid cost_weight")
	}
	if patch.LatencyWeight != nil && !isValidWeight(*patch.LatencyWeight) {
		return RoutingConfig{}, fmt.Errorf("invalid latency_weight")
	}
	if patch.SuccessRateWeight != nil && !isValidWeight(*patch.SuccessRateWeight) {
		return RoutingConfig{}, fmt.Errorf("invalid success_rate_weight")
	}
	if patch.LoadWeight != nil && !isValidWeight(*patch.LoadWeight) {
		return RoutingConfig{}, fmt.Errorf("invalid load_weight")
	}
	for endpoint, weight := range patch.EndpointWeights {
		if endpoint == "" || !isValidWeight(weight) {
			return RoutingConfig{}, fmt.Errorf("invalid endpoint weight for %q", endpoint)
		}
	}

	r.mutex.Lock()
	defer r.mutex.Unlock()

	next := cloneRoutingConfig(r.config)
	if patch.Strategy != nil {
		next.Strategy = *patch.Strategy
	}
	if patch.FallbackStrategy != nil {
		next.FallbackStrategy = *patch.FallbackStrategy
	}
	if patch.CostWeight != nil {
		next.CostWeight = *patch.CostWeight
	}
	if patch.LatencyWeight != nil {
		next.LatencyWeight = *patch.LatencyWeight
	}
	if patch.SuccessRateWeight != nil {
		next.SuccessRateWeight = *patch.SuccessRateWeight
	}
	if patch.LoadWeight != nil {
		next.LoadWeight = *patch.LoadWeight
	}
	if patch.EndpointWeights != nil {
		if next.EndpointWeights == nil {
			next.EndpointWeights = make(map[string]float64, len(patch.EndpointWeights))
		}
		for k, v := range patch.EndpointWeights {
			next.EndpointWeights[k] = v
		}
	}

	if patch.CostWeight != nil || patch.LatencyWeight != nil ||
		patch.SuccessRateWeight != nil || patch.LoadWeight != nil {
		totalWeight := next.CostWeight + next.LatencyWeight + next.SuccessRateWeight + next.LoadWeight
		if totalWeight > 0 {
			next.CostWeight /= totalWeight
			next.LatencyWeight /= totalWeight
			next.SuccessRateWeight /= totalWeight
			next.LoadWeight /= totalWeight
		}
	}

	if next.Strategy == StrategyAdaptive && r.adaptiveState == nil {
		r.adaptiveState = &AdaptiveState{
			CurrentStrategy: StrategyLatency,
			LastEvaluation:  time.Now(),
			StrategyHistory: make([]StrategyChange, 0),
		}
		r.adaptivePtr.Store(r.adaptiveState)
	}

	r.config = next
	r.configPtr.Store(next)
	return *cloneRoutingConfig(next), nil
}

// ResetCircuitBreaker resets circuit breaker counters for provider/region.
// When a CircuitBreakerRegistry is attached via SetCircuitBreakers, both the
// registry and legacy EndpointMetrics are reset. Returns true iff the endpoint
// existed in either the registry or metrics (2-state output).
func (r *Router) ResetCircuitBreaker(provider, region string) bool {
	if r == nil {
		return false
	}
	regReset := false
	if reg := r.circuitBreakers.Load(); reg != nil {
		regReset = reg.resetExisting(provider, region)
	}

	endpointKey := formatEndpointKey(provider, region)

	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()
	if !exists {
		return regReset
	}

	metrics.mutex.Lock()
	metrics.CircuitState = CircuitClosed
	metrics.ConsecutiveFailures = 0
	metrics.ConsecutiveSuccesses = 0
	metrics.circuitStateAtom.Store(circuitStateClosed)
	metrics.consecFailures.Store(0)
	metrics.consecSuccesses.Store(0)
	metrics.legacyNeedsReset.Store(false)
	metrics.mutex.Unlock()
	return true
}

// HealthSnapshot returns a synchronized value snapshot of routing health.
func (r *Router) HealthSnapshot() HealthSnapshot {
	if r == nil {
		return HealthSnapshot{Strategy: "unknown"}
	}
	snap := HealthSnapshot{
		Initialized:       true,
		Strategy:          r.getActiveStrategy(),
		MonitoringEnabled: r.monitor != nil,
	}
	if adaptive := r.loadAdaptiveState(); adaptive != nil {
		adaptive.mutex.RLock()
		snap.HasAdaptive = true
		snap.AdaptiveStrategy = adaptive.CurrentStrategy
		snap.LastEvaluation = adaptive.LastEvaluation
		snap.StrategyChanges = len(adaptive.StrategyHistory)
		adaptive.mutex.RUnlock()
	}
	return snap
}

// DefaultRoutingConfig returns default routing configuration
func DefaultRoutingConfig() *RoutingConfig {
	return &RoutingConfig{
		Strategy:          StrategyLatency,
		FallbackStrategy:  StrategyRoundRobin,
		CostWeight:        0.3,
		LatencyWeight:     0.4,
		SuccessRateWeight: 0.2,
		LoadWeight:        0.1,
		AdaptiveConfig: &AdaptiveConfig{
			CostThreshold:      0.5, // $0.50 difference
			LatencyThreshold:   500 * time.Millisecond,
			LoadThreshold:      0.3, // 30% load difference
			EvaluationInterval: 2 * time.Minute,
			MinSamples:         10,
		},
		CircuitBreaker: &CircuitBreakerConfig{
			FailureThreshold: 5,
			SuccessThreshold: 3,
			Timeout:          30 * time.Second,
		},
		EnableMetrics: true,
	}
}

// SetResidencyRegistry attaches a ResidencyRegistry to the router for
// compliance/residency model group enforcement in RouteRequest.
func (r *Router) SetResidencyRegistry(reg *ResidencyRegistry) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	r.residencyRegistry = reg
	r.residencyPtr.Store(reg)
	r.mutex.Unlock()
}

// ResidencyRegistry returns the router's configured ResidencyRegistry, if any.
func (r *Router) ResidencyRegistry() *ResidencyRegistry {
	if r == nil {
		return nil
	}
	return r.residencyPtr.Load()
}

// SetCooldownTracker attaches a model-scoped ModelCooldownTracker to the router.
func (r *Router) SetCooldownTracker(tracker *ModelCooldownTracker) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	r.cooldownTracker = tracker
	r.cooldownPtr.Store(tracker)
	r.mutex.Unlock()
}

// CooldownTracker returns the router's attached ModelCooldownTracker, if any.
func (r *Router) CooldownTracker() *ModelCooldownTracker {
	if r == nil {
		return nil
	}
	return r.cooldownPtr.Load()
}

// SetCircuitBreakers attaches a hardened 3-state CircuitBreakerRegistry to the
// router. When set, RouteRequest consults this registry for endpoint availability
// and RecordRequestResult skips legacy string CircuitState mutations so the two
// never diverge (e.g. on 400/429 responses). Safe to call concurrently.
func (r *Router) SetCircuitBreakers(reg *CircuitBreakerRegistry) {
	if r == nil {
		return
	}
	r.circuitBreakers.Store(reg)
}

// CircuitBreakers returns the router's attached CircuitBreakerRegistry, if any.
func (r *Router) CircuitBreakers() *CircuitBreakerRegistry {
	if r == nil {
		return nil
	}
	return r.circuitBreakers.Load()
}

// SetSharedUsageHook attaches an optional cross-pod (e.g. Valkey) RPM/TPM usage
// reader hook used by StrategyUsageBased.
func (r *Router) SetSharedUsageHook(hook SharedUsageHook) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	r.sharedUsageHook = hook
	if hook == nil {
		r.sharedUsagePtr.Store(nil)
	} else {
		h := hook
		r.sharedUsagePtr.Store(&h)
	}
	r.mutex.Unlock()
}

func (r *Router) getSharedUsageHook() SharedUsageHook {
	if r == nil {
		return nil
	}
	if p := r.sharedUsagePtr.Load(); p != nil {
		return *p
	}
	return nil
}

// RouteRequest intelligently routes a request to the best endpoint
func (r *Router) RouteRequest(ctx context.Context, endpoints []*EndpointStatus, request *openai.ChatCompletionRequest) (*EndpointStatus, error) {
	if r == nil {
		return nil, fmt.Errorf("router not initialized")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	cfg := r.loadConfig()

	// Enforce residency group constraints before strategy selection.
	residencyMatched := false
	if reg := r.ResidencyRegistry(); reg != nil && request != nil && request.Model != "" {
		if filtered, matched := reg.FilterEndpoints(request.Model, endpoints); matched {
			residencyMatched = true
			if len(filtered) == 0 {
				return nil, fmt.Errorf("no endpoints available for residency group %q", request.Model)
			}
			endpoints = filtered
		}
	}

	// Enforce tag filtering from request context, or exclude exclusive/residency-only
	// endpoints from untagged non-residency traffic.
	if reqTags := RequestTagsFromContext(ctx); len(reqTags) > 0 {
		endpoints = FilterByTags(endpoints, reqTags)
		if len(endpoints) == 0 {
			return nil, fmt.Errorf("no endpoints matching requested tags")
		}
	} else if !residencyMatched && hasAnyExclusiveEndpoint(endpoints) {
		endpoints = FilterByTags(endpoints, nil)
		if len(endpoints) == 0 {
			return nil, fmt.Errorf("no non-exclusive endpoints available")
		}
	}

	// Track candidate endpoint keys for background cross-pod shared metrics sync
	// without performing any Redis/state I/O on the hot path.
	if cfg.SharedMetrics != nil && cfg.SharedMetrics.Enabled {
		r.trackKnownEndpoints(endpoints)
	}

	// Filter out endpoints with open circuits
	availableEndpoints := r.filterAvailableEndpointsWithConfig(endpoints, cfg)
	if len(availableEndpoints) == 0 {
		r.logger.Warn("All endpoints have open circuits, using original list")
		availableEndpoints = endpoints
	}

	// Filter out endpoints currently in model-scoped cooldown when a tracker is attached.
	// Lazily allocates a filtered slice only if at least one endpoint is cooled down.
	if tracker := r.CooldownTracker(); tracker != nil && tracker.HasActiveCooldowns() && request != nil && strings.TrimSpace(request.Model) != "" {
		var nonCooled []*EndpointStatus
		for i, ep := range availableEndpoints {
			if ep == nil || ep.Endpoint == nil {
				if nonCooled == nil {
					nonCooled = make([]*EndpointStatus, 0, len(availableEndpoints))
					nonCooled = append(nonCooled, availableEndpoints[:i]...)
				}
				continue
			}
			if cooled, _ := tracker.IsModelCooledDown(ctx, ep.Endpoint.Provider(), ep.Endpoint.Region(), request.Model); cooled {
				if nonCooled == nil {
					nonCooled = make([]*EndpointStatus, 0, len(availableEndpoints))
					nonCooled = append(nonCooled, availableEndpoints[:i]...)
				}
				continue
			}
			if nonCooled != nil {
				nonCooled = append(nonCooled, ep)
			}
		}
		if len(nonCooled) > 0 {
			availableEndpoints = nonCooled
		}
	}

	// Check session-affinity (sticky) routing first when enabled and a session ID is present.
	var selectedEndpoint *EndpointStatus
	var err error
	strategy := r.getActiveStrategyWithConfig(cfg)

	if cfg.SessionAffinity != nil && cfg.SessionAffinity.Enabled {
		sessionID := SessionIDFromContext(ctx)
		if sessionID == "" && request != nil && request.PromptCacheKey != nil {
			if pck := strings.TrimSpace(*request.PromptCacheKey); pck != "" {
				sessionID = "pck:" + pck
			}
		}
		if sessionID == "" && cfg.SessionAffinity.FallbackToUser && request != nil && request.User != nil {
			sessionID = strings.TrimSpace(*request.User)
		}
		model := ""
		if request != nil {
			model = request.Model
		}
		if sessionID != "" {
			if stickyEp, ok := r.selectWithSessionAffinityCandidates(ctx, availableEndpoints, model, sessionID, cfg); ok {
				selectedEndpoint = stickyEp
			}
		} else if cfg.SessionAffinity.EnablePrefixHash && request != nil && len(request.Messages) > 0 {
			r.mutex.RLock()
			aff := r.affinityRouter
			sm := r.stateManager
			r.mutex.RUnlock()
			if aff == nil {
				aff = NewSessionAffinityRouter(cfg.SessionAffinity, sm, r.logger)
			}
			if stickyEp, ok := aff.SelectByMessages(ctx, availableEndpoints, model, request.Messages); ok {
				selectedEndpoint = stickyEp
			}
		}
	}

	if selectedEndpoint == nil {
		// Update adaptive strategy if needed
		if cfg.Strategy == StrategyAdaptive {
			r.updateAdaptiveStrategyWithConfig(cfg)
		}

		strategy = r.getActiveStrategyWithConfig(cfg)

		// Route based on selected strategy
		switch strategy {
		case StrategyCost:
			selectedEndpoint, err = r.routeByCost(availableEndpoints, request)
		case StrategyRoundRobin:
			selectedEndpoint, err = r.routeRoundRobin(availableEndpoints)
		case StrategyWeightedRoundRobin:
			selectedEndpoint, err = r.routeWeightedRoundRobin(availableEndpoints, cfg)
		case StrategyLeastConnections:
			selectedEndpoint, err = r.routeLeastConnections(availableEndpoints)
		case StrategyRandomWeighted:
			selectedEndpoint, err = r.routeRandomWeighted(availableEndpoints)
		case StrategyPerformanceBased:
			selectedEndpoint, err = r.routePerformanceBased(availableEndpoints, request, cfg)
		case StrategyFillFirst:
			selectedEndpoint, err = r.routeFillFirst(ctx, availableEndpoints, request)
		case StrategyUsageBased:
			selectedEndpoint, err = r.routeUsageBased(ctx, availableEndpoints, request)
		default: // StrategyLatency
			selectedEndpoint, err = r.routeByLatency(availableEndpoints)
		}

		// Try fallback strategy if primary fails
		if err != nil && cfg.FallbackStrategy != strategy {
			r.logger.Warnw("Primary routing strategy failed, trying fallback",
				"primary", strategy, "fallback", cfg.FallbackStrategy, "error", err)

			switch cfg.FallbackStrategy {
			case StrategyCost:
				selectedEndpoint, err = r.routeByCost(availableEndpoints, request)
			case StrategyRoundRobin:
				selectedEndpoint, err = r.routeRoundRobin(availableEndpoints)
			case StrategyLeastConnections:
				selectedEndpoint, err = r.routeLeastConnections(availableEndpoints)
			case StrategyFillFirst:
				selectedEndpoint, err = r.routeFillFirst(ctx, availableEndpoints, request)
			case StrategyUsageBased:
				selectedEndpoint, err = r.routeUsageBased(ctx, availableEndpoints, request)
			default:
				selectedEndpoint, err = r.routeByLatency(availableEndpoints)
			}
		}

		if err != nil {
			return nil, fmt.Errorf("routing failed: %w", err)
		}
		if selectedEndpoint == nil {
			return nil, fmt.Errorf("routing failed: no endpoint selected")
		}

		// Cold-leg warmup exploration for latency/performance strategies so stale or
		// recovered regions are periodically probed and never permanently starved.
		if cfg.Warmup != nil && cfg.Warmup.Enabled &&
			(strategy == StrategyLatency || strategy == StrategyPerformanceBased) {
			if probeEp, probed := r.maybeSelectWarmupEndpoint(selectedEndpoint, availableEndpoints, cfg.Warmup); probed {
				selectedEndpoint = probeEp
			}
		}
	}

	// Update metrics only after an endpoint is successfully selected for dispatch.
	r.incrementActiveConnections(selectedEndpoint)

	// Record routing decision for monitoring
	if cfg.EnableMetrics && r.monitor != nil {
		r.recordRoutingMetrics(strategy, selectedEndpoint, len(availableEndpoints))
	}

	return selectedEndpoint, nil
}

// lookupEndpointMetricsPair fetches an existing *EndpointMetrics lock-free via
// metricsSnap with an RLock fallback to endpointMetrics for white-box test inserts.
func (r *Router) lookupEndpointMetricsPair(provider, region string) (*EndpointMetrics, bool) {
	if snap := r.metricsSnap.Load(); snap != nil {
		if m, ok := (*snap)[routerEndpointKey{provider: provider, region: region}]; ok {
			return m, true
		}
	}
	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[formatEndpointKey(provider, region)]
	r.mutex.RUnlock()
	return metrics, exists
}

// getOrCreateEndpointMetricsPair fetches an existing *EndpointMetrics lock-free
// via metricsSnap and upgrades to Lock only on first-time insertion of a new key.
func (r *Router) getOrCreateEndpointMetricsPair(provider, region string) *EndpointMetrics {
	rk := routerEndpointKey{provider: provider, region: region}
	if snap := r.metricsSnap.Load(); snap != nil {
		if m, ok := (*snap)[rk]; ok {
			return m
		}
	}

	endpointKey := formatEndpointKey(provider, region)
	r.mutex.Lock()
	metrics, exists := r.endpointMetrics[endpointKey]
	if !exists {
		metrics = &EndpointMetrics{
			CircuitState: CircuitClosed,
		}
		r.endpointMetrics[endpointKey] = metrics
	}
	oldSnap := r.metricsSnap.Load()
	newLen := 1
	if oldSnap != nil {
		newLen = len(*oldSnap) + 1
	}
	nextSnap := make(map[routerEndpointKey]*EndpointMetrics, newLen)
	if oldSnap != nil {
		for k, v := range *oldSnap {
			nextSnap[k] = v
		}
	}
	nextSnap[rk] = metrics
	r.metricsSnap.Store(&nextSnap)
	r.mutex.Unlock()
	return metrics
}

// ReleaseConnection decrements the active connection count for provider/region,
// clamping cleanly at zero so the count can never become negative. Call this when
// a routed endpoint is canceled or abandoned before RecordRequestResult runs.
func (r *Router) ReleaseConnection(provider, region string) {
	if r == nil {
		return
	}
	metrics, exists := r.lookupEndpointMetricsPair(provider, region)
	if !exists {
		return
	}

	metrics.decActiveConnections()
}

// AdaptiveHedgeDelay returns the rolling p95 latency for provider/region when at
// least 10 latency samples exist, clamped cleanly to [10ms, 5s]. Otherwise it
// returns fallback.
func (r *Router) AdaptiveHedgeDelay(provider, region string, fallback time.Duration) time.Duration {
	if r == nil {
		return fallback
	}
	metrics, exists := r.lookupEndpointMetricsPair(provider, region)
	if !exists {
		return fallback
	}

	var buf [latencyRingSize]time.Duration
	count, _ := metrics.snapshotLatencySamples(&buf)
	if count < minAdaptiveHedgeSample {
		return fallback
	}

	p95 := computePercentile(buf[:count], 0.95)
	if p95 < minAdaptiveHedgeDelay {
		return minAdaptiveHedgeDelay
	}
	if p95 > maxAdaptiveHedgeDelay {
		return maxAdaptiveHedgeDelay
	}
	return p95
}

func (m *EndpointMetrics) rotateUsageBucket(slot *usageMinuteBucket, curMin int64) {
	m.usageRotateMu.Lock()
	if slot.minute.Load() != curMin {
		slot.reqs.Store(0)
		slot.tokens.Store(0)
		slot.minute.Store(curMin)
	}
	m.usageRotateMu.Unlock()
}

func (m *EndpointMetrics) recordUsageRequest(nowNano int64) {
	curMin := nowNano / oneMinNanos
	slot := &m.usageBuckets[curMin&1]
	if slot.minute.Load() != curMin {
		m.rotateUsageBucket(slot, curMin)
	}
	slot.reqs.Add(1)
}

func (m *EndpointMetrics) recordUsageTokens(nowNano int64, tokens int64) {
	curMin := nowNano / oneMinNanos
	slot := &m.usageBuckets[curMin&1]
	if slot.minute.Load() != curMin {
		m.rotateUsageBucket(slot, curMin)
	}
	slot.tokens.Add(tokens)
}

func (m *EndpointMetrics) currentUsageRates(nowNano int64) (rpm float64, tpm float64) {
	curMin := nowNano / oneMinNanos
	curSlot := &m.usageBuckets[curMin&1]
	prevSlot := &m.usageBuckets[(curMin-1)&1]

	var curReqs, curToks, prevReqs, prevToks int64
	hasData := false
	if curSlot.minute.Load() == curMin {
		curReqs = curSlot.reqs.Load()
		curToks = curSlot.tokens.Load()
		hasData = true
	}
	if prevSlot.minute.Load() == curMin-1 {
		prevReqs = prevSlot.reqs.Load()
		prevToks = prevSlot.tokens.Load()
		hasData = true
	}
	if !hasData {
		if curSlot.minute.Load() == 0 && prevSlot.minute.Load() == 0 {
			return m.loadThroughputRPM(nowNano), m.ThroughputTPM
		}
		return 0, 0
	}
	remNanos := nowNano % oneMinNanos
	prevWeight := 1.0 - float64(remNanos)/float64(oneMinNanos)
	if prevWeight < 0 {
		prevWeight = 0
	}
	return float64(curReqs) + prevWeight*float64(prevReqs),
		float64(curToks) + prevWeight*float64(prevToks)
}

// RecordRequestResult updates endpoint metrics based on request outcome using
// lock-free atomics so hot endpoints acquire zero mutexes on normal requests.
func (r *Router) RecordRequestResult(endpoint *EndpointStatus, latency time.Duration, cost float64, success bool, errorMsg string) {
	if r == nil || endpoint == nil || endpoint.Endpoint == nil {
		return
	}

	prov := endpoint.Endpoint.Provider()
	reg := endpoint.Endpoint.Region()
	cfg := r.loadConfig()
	metrics := r.getOrCreateEndpointMetricsPair(prov, reg)
	hasExternalBreaker := r.circuitBreakers.Load() != nil

	metrics.decActiveConnections()

	now := time.Now()
	nowNano := now.UnixNano()

	// Update basic atomic counters
	total := atomic.AddInt64(&metrics.TotalRequests, 1)

	if success {
		atomic.AddInt64(&metrics.SuccessfulRequests, 1)
		cs := metrics.consecSuccesses.Add(1)
		if metrics.consecFailures.Load() != 0 {
			metrics.consecFailures.Store(0)
		}

		// Legacy circuit breaker transition only when no external CircuitBreakerRegistry
		// is wired AND the endpoint previously recorded failures or entered half-open.
		if !hasExternalBreaker && (metrics.circuitStateAtom.Load() != circuitStateClosed || metrics.legacyNeedsReset.Load()) {
			metrics.mutex.Lock()
			metrics.ConsecutiveFailures = 0
			metrics.ConsecutiveSuccesses = int(cs)
			if cfg.CircuitBreaker != nil &&
				metrics.CircuitState == CircuitHalfOpen &&
				metrics.ConsecutiveSuccesses >= cfg.CircuitBreaker.SuccessThreshold {
				metrics.CircuitState = CircuitClosed
				metrics.circuitStateAtom.Store(circuitStateClosed)
				metrics.legacyNeedsReset.Store(false)
				r.logger.Infow("Circuit breaker closed", "endpoint", formatEndpointKey(prov, reg))
			} else if metrics.CircuitState == CircuitClosed {
				metrics.legacyNeedsReset.Store(false)
			}
			metrics.mutex.Unlock()
		}
	} else {
		atomic.AddInt64(&metrics.FailedRequests, 1)
		cf := metrics.consecFailures.Add(1)
		if metrics.consecSuccesses.Load() != 0 {
			metrics.consecSuccesses.Store(0)
		}
		metrics.lastFailureNanos.Store(nowNano)

		// Update legacy circuit breaker state only when no external CircuitBreakerRegistry is wired.
		if !hasExternalBreaker {
			metrics.mutex.Lock()
			metrics.ConsecutiveFailures = int(cf)
			metrics.ConsecutiveSuccesses = 0
			metrics.LastFailureTime = now
			metrics.legacyNeedsReset.Store(true)
			if cfg.CircuitBreaker != nil &&
				metrics.CircuitState == CircuitClosed &&
				metrics.ConsecutiveFailures >= cfg.CircuitBreaker.FailureThreshold {
				metrics.CircuitState = CircuitOpen
				metrics.circuitStateAtom.Store(circuitStateOpen)
				r.logger.Warnw("Circuit breaker opened", "endpoint", formatEndpointKey(prov, reg), "failures", metrics.ConsecutiveFailures)
			}
			metrics.mutex.Unlock()
		}
	}

	// Record rolling latency sample into lock-free ring buffer
	metrics.recordLatencySampleAtomic(latency)

	// Update overall EWMA performance metrics
	if total == 1 {
		metrics.avgLatencyNS.Store(int64(latency))
		metrics.avgCostBits.Store(math.Float64bits(cost))
	} else {
		updateEMADuration(&metrics.avgLatencyNS, latency, 0.1)
		updateEMAFloat64(&metrics.avgCostBits, cost, 0.1)
	}

	// Update recent metrics (5-minute window); consume rare white-box test timestamp overrides if set.
	prevUpdated := metrics.lastUpdatedNanos.Load()
	if !metrics.lastUpdated.IsZero() || !metrics.LastUsed.IsZero() {
		metrics.mutex.Lock()
		if !metrics.lastUpdated.IsZero() {
			prevUpdated = metrics.lastUpdated.UnixNano()
			metrics.lastUpdated = time.Time{}
		}
		if !metrics.LastUsed.IsZero() {
			metrics.LastUsed = time.Time{}
		}
		metrics.mutex.Unlock()
	}

	recentSR := 1.0
	if !success {
		recentSR = 0.0
	}
	if prevUpdated == 0 || nowNano-prevUpdated > fiveMinNanos {
		metrics.recentLatencyNS.Store(int64(latency))
		metrics.recentCostBits.Store(math.Float64bits(cost))
		metrics.recentSuccessRateBits.Store(math.Float64bits(recentSR))
		metrics.hasRecentStats.Store(true)
	} else {
		updateEMADuration(&metrics.recentLatencyNS, latency, 0.2)
		updateEMAFloat64(&metrics.recentCostBits, cost, 0.2)
		updateEMAFloat64(&metrics.recentSuccessRateBits, recentSR, 0.2)
	}

	// Update rolling 5-minute RPM window counters lock-free
	winStart := metrics.rpmWindowStartNanos.Load()
	if winStart == 0 || nowNano-winStart > fiveMinNanos {
		if metrics.rpmWindowStartNanos.CompareAndSwap(winStart, nowNano) {
			metrics.rpmWindowRequests.Store(1)
		} else {
			metrics.rpmWindowRequests.Add(1)
		}
	} else {
		metrics.rpmWindowRequests.Add(1)
	}

	// Update 1-minute sliding-window request usage for StrategyUsageBased lock-free
	metrics.recordUsageRequest(nowNano)

	// Coalesce lastUpdatedNanos writes to 1ms granularity to avoid unnecessary cache-line dirtying
	if prevUpdated == 0 || nowNano-prevUpdated >= oneMsNanos {
		metrics.lastUpdatedNanos.Store(nowNano)
	}
}

// RecordTokenUsage records observed prompt+completion tokens against (provider, region)
// into a 1-minute sliding window used by StrategyUsageBased to track TPM utilization.
func (r *Router) RecordTokenUsage(provider, region string, tokens int) {
	if r == nil || tokens <= 0 {
		return
	}
	metrics := r.getOrCreateEndpointMetricsPair(provider, region)
	metrics.recordUsageTokens(time.Now().UnixNano(), int64(tokens))
}

// RecordOutputTokens records observed generated output tokens over duration for
// provider/region, updating EndpointMetrics.ThroughputTPS as a rolling EMA in
// output tokens per second. Non-positive token counts or durations are ignored.
func (r *Router) RecordOutputTokens(provider, region string, outputTokens int, duration time.Duration) {
	if r == nil || outputTokens <= 0 || duration <= 0 {
		return
	}
	sampleTPS := float64(outputTokens) / duration.Seconds()
	if math.IsNaN(sampleTPS) || math.IsInf(sampleTPS, 0) || sampleTPS <= 0 {
		return
	}

	metrics := r.getOrCreateEndpointMetricsPair(provider, region)

	for {
		oldBits := metrics.tpsBits.Load()
		var nextTPS float64
		if oldBits == 0 {
			nextTPS = sampleTPS
		} else {
			nextTPS = math.Float64frombits(oldBits)*(1-throughputTPSAlpha) + sampleTPS*throughputTPSAlpha
		}
		if metrics.tpsBits.CompareAndSwap(oldBits, math.Float64bits(nextTPS)) {
			break
		}
	}
}

// routeByLatency routes to endpoint with lowest latency without mutating the caller's slice.
// When SharedMetrics or Warmup is enabled, observed EWMA latency from local or cross-pod
// shared metrics takes precedence over static EndpointStatus.Latency.
func (r *Router) routeByLatency(endpoints []*EndpointStatus) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	cfg := r.loadConfig()
	useObservedEWMA := (cfg.SharedMetrics != nil && cfg.SharedMetrics.Enabled) ||
		(cfg.Warmup != nil && cfg.Warmup.Enabled)

	var (
		bestEp      *EndpointStatus
		bestLatency time.Duration
		hasBest     bool
	)

	if useObservedEWMA {
		for _, ep := range endpoints {
			lat := ep.Latency
			if ep != nil && ep.Endpoint != nil {
				if metrics, exists := r.lookupEndpointMetricsPair(ep.Endpoint.Provider(), ep.Endpoint.Region()); exists {
					if recent := metrics.loadRecentLatency(); recent > 0 {
						lat = recent
					} else if avg := metrics.loadAverageLatency(); avg > 0 {
						lat = avg
					}
				}
			}
			if lat <= 0 {
				lat = math.MaxInt64
			}
			if !hasBest || lat < bestLatency {
				bestEp = ep
				bestLatency = lat
				hasBest = true
			}
		}
	} else {
		for _, ep := range endpoints {
			if !hasBest || ep.Latency < bestLatency {
				bestEp = ep
				bestLatency = ep.Latency
				hasBest = true
			}
		}
	}

	return bestEp, nil
}

// routeByCost routes to endpoint with lowest cost using single-pass O(N) selection.
// Request token usage is estimated once outside the endpoint loop.
func (r *Router) routeByCost(endpoints []*EndpointStatus, request *openai.ChatCompletionRequest) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	usage := estimateRequestUsage(request)
	model := ""
	if request != nil {
		model = request.Model
	}

	var (
		bestEp   *EndpointStatus
		bestCost float64
		hasBest  bool
	)

	for _, endpoint := range endpoints {
		estimatedCost := estimateCostWithUsage(endpoint, model, usage)
		if !hasBest || estimatedCost < bestCost {
			bestEp = endpoint
			bestCost = estimatedCost
			hasBest = true
		}
	}

	return bestEp, nil
}

// routeRoundRobin distributes requests evenly
func (r *Router) routeRoundRobin(endpoints []*EndpointStatus) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	idx := r.roundRobinIdx.Add(1)
	// #nosec G115 -- modulo uint64(len(endpoints)) is bounded by len(endpoints)-1
	return endpoints[int(idx%uint64(len(endpoints)))], nil
}

// routeWeightedRoundRobin distributes requests based on weights
func (r *Router) routeWeightedRoundRobin(endpoints []*EndpointStatus, cfg *RoutingConfig) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	// If no weights configured, fall back to normal round robin
	if len(cfg.EndpointWeights) == 0 {
		return r.routeRoundRobin(endpoints)
	}

	// Calculate total weight
	var totalWeight float64
	for _, endpoint := range endpoints {
		weight := r.getEndpointWeight(endpoint, cfg)
		totalWeight += weight
	}

	if totalWeight == 0 {
		return r.routeRoundRobin(endpoints)
	}

	// Select based on weight distribution
	idx := r.roundRobinIdx.Add(1) - 1
	// #nosec G115 -- modulo uint64(len(endpoints)) is bounded by len(endpoints)-1
	target := float64(idx%uint64(len(endpoints))) / float64(len(endpoints)) * totalWeight

	var currentWeight float64
	for _, endpoint := range endpoints {
		currentWeight += r.getEndpointWeight(endpoint, cfg)
		if currentWeight >= target {
			return endpoint, nil
		}
	}

	// Fallback to first endpoint
	return endpoints[0], nil
}

// routeLeastConnections routes to endpoint with fewest active connections
func (r *Router) routeLeastConnections(endpoints []*EndpointStatus) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	minConnections := int64(math.MaxInt64)
	var selectedEndpoint *EndpointStatus

	for _, endpoint := range endpoints {
		var connections int64
		if endpoint != nil && endpoint.Endpoint != nil {
			if metrics, exists := r.lookupEndpointMetricsPair(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region()); exists {
				connections = metrics.loadActiveConnections()
			}
		}

		if connections < minConnections {
			minConnections = connections
			selectedEndpoint = endpoint
		}
	}

	if selectedEndpoint == nil {
		return endpoints[0], nil
	}

	return selectedEndpoint, nil
}

// routeRandomWeighted randomly selects endpoint based on weights
func (r *Router) routeRandomWeighted(endpoints []*EndpointStatus) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	// Calculate weights based on performance metrics
	var totalWeight float64
	weights := make([]float64, len(endpoints))

	for i, endpoint := range endpoints {
		weight := r.calculateDynamicWeight(endpoint)
		weights[i] = weight
		totalWeight += weight
	}

	if totalWeight == 0 {
		return endpoints[0], nil
	}

	// Random selection based on weights
	target := totalWeight * (float64(time.Now().UnixNano()%1000000) / 1000000.0)
	var currentWeight float64

	for i, weight := range weights {
		currentWeight += weight
		if currentWeight >= target {
			return endpoints[i], nil
		}
	}

	return endpoints[len(endpoints)-1], nil
}

// routePerformanceBased routes based on combined performance metrics using single-pass O(N) selection.
func (r *Router) routePerformanceBased(endpoints []*EndpointStatus, request *openai.ChatCompletionRequest, cfg *RoutingConfig) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	var usage openai.Usage
	model := ""
	if cfg.CostWeight > 0 && request != nil {
		usage = estimateRequestUsage(request)
		model = request.Model
	}

	var (
		bestEp    *EndpointStatus
		bestScore float64
		hasBest   bool
	)

	for _, endpoint := range endpoints {
		score := r.calculatePerformanceScoreWithUsage(endpoint, model, usage, cfg)
		if !hasBest || score > bestScore {
			bestEp = endpoint
			bestScore = score
			hasBest = true
		}
	}

	return bestEp, nil
}

// routeFillFirst sticks strictly to the highest-priority (lowest Priority value,
// then lowest slice index) healthy, non-cooled-down endpoint until it hits
// rate-limit/quota/cooldown, maximizing upstream prompt-cache hit rates.
func (r *Router) routeFillFirst(ctx context.Context, endpoints []*EndpointStatus, request *openai.ChatCompletionRequest) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	model := ""
	if request != nil {
		model = strings.TrimSpace(request.Model)
	}
	tracker := r.CooldownTracker()

	var (
		bestEp        *EndpointStatus
		bestPriority  int
		bestCooled    bool
		bestRemaining time.Duration
		hasBest       bool
	)

	for _, ep := range endpoints {
		if ep == nil {
			continue
		}
		var (
			cooled    bool
			remaining time.Duration
		)
		if tracker != nil && ep.Endpoint != nil && model != "" {
			cooled, remaining = tracker.IsModelCooledDown(ctx, ep.Endpoint.Provider(), ep.Endpoint.Region(), model)
		}

		better := !hasBest
		if !better {
			// Healthy, non-cooled-down endpoints strictly precede cooled-down ones.
			if cooled != bestCooled {
				better = !cooled
			} else if cooled && remaining != bestRemaining {
				// If both are cooled down, prefer shortest remaining cooldown.
				better = remaining < bestRemaining
			} else if ep.Priority != bestPriority {
				better = ep.Priority < bestPriority
			}
		}
		if better {
			bestEp = ep
			bestPriority = ep.Priority
			bestCooled = cooled
			bestRemaining = remaining
			hasBest = true
		}
	}

	if !hasBest {
		return nil, fmt.Errorf("no endpoints available")
	}
	return bestEp, nil
}

// routeUsageBased selects the endpoint with the lowest current RPM/TPM utilization
// ratio, combining local sliding-window usage counters with an optional cross-pod
// SharedUsageHook (e.g. Valkey/Redis shared counters).
func (r *Router) routeUsageBased(ctx context.Context, endpoints []*EndpointStatus, request *openai.ChatCompletionRequest) (*EndpointStatus, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no endpoints available")
	}

	model := ""
	if request != nil {
		model = strings.TrimSpace(request.Model)
	}
	hook := r.getSharedUsageHook()
	nowNano := time.Now().UnixNano()

	var (
		bestEp       *EndpointStatus
		bestRatio    float64
		bestPriority int
		hasBest      bool
	)

	for _, ep := range endpoints {
		if ep == nil || ep.Endpoint == nil {
			continue
		}
		prov := ep.Endpoint.Provider()
		reg := ep.Endpoint.Region()

		var (
			localRPM   float64
			localTPM   float64
			activeConn int64
		)
		if metrics, exists := r.lookupEndpointMetricsPair(prov, reg); exists {
			activeConn = metrics.loadActiveConnections()
			localRPM, localTPM = metrics.currentUsageRates(nowNano)
		}

		rpmLimit := ep.RPMLimit
		tpmLimit := ep.TPMLimit
		if ep.ModelStatus != nil {
			if rpmLimit <= 0 && ep.ModelStatus.MaxRequestsPerMinute > 0 {
				rpmLimit = ep.ModelStatus.MaxRequestsPerMinute
			}
			if tpmLimit <= 0 && ep.ModelStatus.MaxTokensPerMinute > 0 {
				tpmLimit = ep.ModelStatus.MaxTokensPerMinute
			}
		}

		curRPM := localRPM
		curTPM := localTPM
		if hook != nil {
			if snap, ok := hook(ctx, prov, reg, model); ok {
				if snap.CurrentRPM > curRPM {
					curRPM = snap.CurrentRPM
				}
				if snap.CurrentTPM > curTPM {
					curTPM = snap.CurrentTPM
				}
				if rpmLimit <= 0 && snap.RPMLimit > 0 {
					rpmLimit = snap.RPMLimit
				}
				if tpmLimit <= 0 && snap.TPMLimit > 0 {
					tpmLimit = snap.TPMLimit
				}
			}
		}

		var utilization float64
		hasLimit := false
		if rpmLimit > 0 {
			utilization = math.Max(utilization, curRPM/float64(rpmLimit))
			hasLimit = true
		}
		if tpmLimit > 0 {
			utilization = math.Max(utilization, curTPM/float64(tpmLimit))
			hasLimit = true
		}
		if !hasLimit {
			// Fall back to observed load when explicit RPM/TPM ceilings are not configured.
			utilization = float64(activeConn) + curRPM/60.0 + curTPM/100000.0
		}

		diff := utilization - bestRatio
		if !hasBest || diff < -1e-9 || (math.Abs(diff) <= 1e-9 && ep.Priority < bestPriority) {
			bestEp = ep
			bestRatio = utilization
			bestPriority = ep.Priority
			hasBest = true
		}
	}

	if !hasBest {
		return nil, fmt.Errorf("no endpoints available")
	}
	return bestEp, nil
}

// Helper methods

func formatEndpointKey(provider, region string) string {
	return provider + "/" + region
}

func (r *Router) getEndpointKey(endpoint *EndpointStatus) string {
	return endpointStatusKey(endpoint)
}

func (r *Router) getEndpointWeight(endpoint *EndpointStatus, cfg *RoutingConfig) float64 {
	key := r.getEndpointKey(endpoint)
	if weight, exists := cfg.EndpointWeights[key]; exists {
		return weight
	}
	return 1.0 // Default weight
}

func (r *Router) filterAvailableEndpoints(endpoints []*EndpointStatus) []*EndpointStatus {
	return r.filterAvailableEndpointsWithConfig(endpoints, r.loadConfig())
}

func (r *Router) filterAvailableEndpointsWithConfig(endpoints []*EndpointStatus, cfg *RoutingConfig) []*EndpointStatus {
	if reg := r.circuitBreakers.Load(); reg != nil {
		if !reg.enabled.Load() {
			return endpoints
		}
		var available []*EndpointStatus
		for i, endpoint := range endpoints {
			if endpoint == nil || endpoint.Endpoint == nil {
				if available == nil {
					available = make([]*EndpointStatus, 0, len(endpoints))
					available = append(available, endpoints[:i]...)
				}
				continue
			}
			if !reg.CanAllow(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region()) {
				if available == nil {
					available = make([]*EndpointStatus, 0, len(endpoints))
					available = append(available, endpoints[:i]...)
				}
				continue
			}
			if available != nil {
				available = append(available, endpoint)
			}
		}
		if available == nil {
			return endpoints
		}
		return available
	}

	var available []*EndpointStatus

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	now := time.Now()

	for i, endpoint := range endpoints {
		endpointKey := r.getEndpointKey(endpoint)
		metrics, exists := r.endpointMetrics[endpointKey]

		isAvail := true
		if exists {
			metrics.mutex.RLock()
			circuitState := metrics.CircuitState
			lastFailure := metrics.LastFailureTime
			metrics.mutex.RUnlock()

			switch circuitState {
			case CircuitClosed, CircuitHalfOpen:
				isAvail = true
			case CircuitOpen:
				// Check if timeout has passed
				if cfg.CircuitBreaker != nil && now.Sub(lastFailure) > cfg.CircuitBreaker.Timeout {
					// Transition to half-open
					metrics.mutex.Lock()
					metrics.CircuitState = CircuitHalfOpen
					metrics.circuitStateAtom.Store(circuitStateHalfOpen)
					metrics.legacyNeedsReset.Store(true)
					metrics.mutex.Unlock()
					isAvail = true
					r.logger.Infow("Circuit breaker transitioned to half-open", "endpoint", endpointKey)
				} else {
					isAvail = false
				}
			default:
				isAvail = false
			}
		}

		if !isAvail {
			if available == nil {
				available = make([]*EndpointStatus, 0, len(endpoints))
				available = append(available, endpoints[:i]...)
			}
			continue
		}
		if available != nil {
			available = append(available, endpoint)
		}
	}

	if available == nil {
		return endpoints
	}
	return available
}

func (r *Router) incrementActiveConnections(endpoint *EndpointStatus) {
	if r == nil || endpoint == nil || endpoint.Endpoint == nil {
		return
	}
	metrics := r.getOrCreateEndpointMetricsPair(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region())
	metrics.incActiveConnections()
}

func (r *Router) calculateDynamicWeight(endpoint *EndpointStatus) float64 {
	if endpoint == nil || endpoint.Endpoint == nil {
		return 1.0
	}
	metrics, exists := r.lookupEndpointMetricsPair(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region())
	if !exists {
		return 1.0 // Default weight for new endpoints
	}

	// Base weight on success rate and inverse of latency
	successRate := metrics.loadRecentSuccessRate()
	if total := metrics.loadTotalRequests(); total > 0 {
		successRate = float64(metrics.loadSuccessfulRequests()) / float64(total)
	}

	latencyMs := float64(metrics.loadRecentLatency().Milliseconds())
	if latencyMs == 0 {
		latencyMs = 1 // Avoid division by zero
	}

	// Weight = success_rate * (1 / latency_factor)
	latencyFactor := math.Log(latencyMs + 1) // Logarithmic scaling
	weight := successRate * (1.0 / latencyFactor)

	return math.Max(weight, 0.01) // Minimum weight
}

func (r *Router) calculatePerformanceScoreWithUsage(endpoint *EndpointStatus, model string, usage openai.Usage, cfg *RoutingConfig) float64 {
	if endpoint == nil || endpoint.Endpoint == nil {
		return 0.5
	}
	metrics, exists := r.lookupEndpointMetricsPair(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region())
	if !exists {
		return 0.5 // Neutral score for new endpoints
	}

	activeConns := metrics.loadActiveConnections()
	recentLatency := metrics.loadRecentLatency()
	recentSuccessRate := metrics.loadRecentSuccessRate()

	// Calculate normalized scores for each factor
	var costScore, latencyScore, successRateScore, loadScore float64

	// Cost score (lower cost = higher score)
	if cfg.CostWeight > 0 {
		estimatedCost := estimateCostWithUsage(endpoint, model, usage)
		if estimatedCost > 0 {
			maxCost := 1.0 // Assume $1 as max cost for normalization
			costScore = math.Max(0, (maxCost-estimatedCost)/maxCost)
		} else {
			costScore = 1.0
		}
	}

	// Latency score (lower latency = higher score)
	if cfg.LatencyWeight > 0 {
		latencyMs := float64(recentLatency.Milliseconds())
		maxLatency := 5000.0 // Assume 5s as max latency for normalization
		latencyScore = math.Max(0, (maxLatency-latencyMs)/maxLatency)
	}

	// Success rate score
	if cfg.SuccessRateWeight > 0 {
		successRateScore = recentSuccessRate
	}

	// Load score (lower load = higher score)
	if cfg.LoadWeight > 0 {
		maxConnections := 100.0 // Assume 100 as max connections for normalization
		loadScore = math.Max(0, (maxConnections-float64(activeConns))/maxConnections)
	}

	// Weighted combination
	totalScore := costScore*cfg.CostWeight +
		latencyScore*cfg.LatencyWeight +
		successRateScore*cfg.SuccessRateWeight +
		loadScore*cfg.LoadWeight

	return totalScore
}

func estimateRequestUsage(request *openai.ChatCompletionRequest) openai.Usage {
	if request == nil {
		return openai.Usage{
			CompletionTokens: 100,
			TotalTokens:      100,
		}
	}
	// Estimate input tokens once per request
	inputTokens := 0
	for _, message := range request.Messages {
		if message.Content != nil {
			if message.Content.String != nil {
				inputTokens += len(*message.Content.String) / 4 // Rough estimation: 4 chars per token
			} else if message.Content.Parts != nil {
				// Estimate tokens for multipart content
				for _, part := range message.Content.Parts {
					if part.Content.TextContent != nil {
						inputTokens += len(part.Content.TextContent.Text) / 4
					}
					// Add some tokens for non-text parts (images, etc.)
					if part.Content.ImageContent != nil {
						inputTokens += 100 // Rough estimate for image description
					}
				}
			}
		}
	}

	// Estimate output tokens based on max_completion_tokens or default
	outputTokens := 100 // Default estimation
	if request.MaxCompletionTokens != nil {
		outputTokens = int(*request.MaxCompletionTokens)
	}

	clampedInput := min(max(inputTokens, 0), math.MaxInt32)
	clampedOutput := min(max(outputTokens, 0), math.MaxInt32)
	clampedTotal := min(clampedInput+clampedOutput, math.MaxInt32)

	return openai.Usage{
		PromptTokens:     int32(clampedInput),  // #nosec G115 -- clamped to [0, math.MaxInt32]
		CompletionTokens: int32(clampedOutput), // #nosec G115 -- clamped to [0, math.MaxInt32]
		TotalTokens:      int32(clampedTotal),  // #nosec G115 -- clamped to [0, math.MaxInt32]
	}
}

func estimateCostWithUsage(endpoint *EndpointStatus, model string, usage openai.Usage) float64 {
	providerName := ""
	if endpoint != nil && endpoint.Endpoint != nil {
		providerName = endpoint.Endpoint.Provider()
	}
	return cost.CalculateChatCostForProvider(providerName, model, usage)
}

func (r *Router) estimateRequestCost(endpoint *EndpointStatus, request *openai.ChatCompletionRequest) (float64, error) {
	model := ""
	if request != nil {
		model = request.Model
	}
	return estimateCostWithUsage(endpoint, model, estimateRequestUsage(request)), nil
}

func (r *Router) getActiveStrategy() RoutingStrategy {
	return r.getActiveStrategyWithConfig(r.loadConfig())
}

func (r *Router) getActiveStrategyWithConfig(cfg *RoutingConfig) RoutingStrategy {
	if cfg.Strategy == StrategyAdaptive {
		if adaptive := r.loadAdaptiveState(); adaptive != nil {
			adaptive.mutex.RLock()
			defer adaptive.mutex.RUnlock()
			return adaptive.CurrentStrategy
		}
	}
	return cfg.Strategy
}

func (r *Router) updateAdaptiveStrategy() {
	r.updateAdaptiveStrategyWithConfig(r.loadConfig())
}

func (r *Router) updateAdaptiveStrategyWithConfig(cfg *RoutingConfig) {
	adaptive := r.loadAdaptiveState()
	if adaptive == nil || cfg.AdaptiveConfig == nil {
		return
	}

	adaptive.mutex.Lock()
	defer adaptive.mutex.Unlock()

	now := time.Now()
	if now.Sub(adaptive.LastEvaluation) < cfg.AdaptiveConfig.EvaluationInterval {
		return
	}

	if adaptive.SampleCount < cfg.AdaptiveConfig.MinSamples {
		adaptive.SampleCount++
		return
	}

	// Analyze current performance and decide if strategy should change
	newStrategy := r.evaluateBestStrategy(cfg)
	if newStrategy != adaptive.CurrentStrategy {
		r.logger.Infow("Adaptive routing strategy change",
			"from", adaptive.CurrentStrategy,
			"to", newStrategy,
			"reason", "performance_optimization")

		adaptive.StrategyHistory = append(adaptive.StrategyHistory, StrategyChange{
			Timestamp:    now,
			FromStrategy: adaptive.CurrentStrategy,
			ToStrategy:   newStrategy,
			Reason:       "performance_optimization",
		})

		adaptive.CurrentStrategy = newStrategy
	}

	adaptive.LastEvaluation = now
	adaptive.SampleCount = 0
}

func (r *Router) evaluateBestStrategy(cfg *RoutingConfig) RoutingStrategy {
	// Analyze recent performance across all endpoints
	var avgLatency time.Duration
	var avgCost float64
	var avgLoad float64
	var endpointCount int

	r.mutex.RLock()
	for _, metrics := range r.endpointMetrics {
		activeConns := metrics.loadActiveConnections()
		avgLatency += metrics.loadRecentLatency()
		avgCost += metrics.loadRecentCost()
		avgLoad += float64(activeConns)
		endpointCount++
	}
	r.mutex.RUnlock()

	if endpointCount == 0 {
		return StrategyLatency // Default fallback
	}

	avgLatency /= time.Duration(endpointCount)
	avgCost /= float64(endpointCount)
	avgLoad /= float64(endpointCount)

	// Decision logic based on thresholds
	if avgCost > cfg.AdaptiveConfig.CostThreshold {
		return StrategyCost
	}

	if avgLatency > cfg.AdaptiveConfig.LatencyThreshold {
		return StrategyLatency
	}

	if avgLoad > cfg.AdaptiveConfig.LoadThreshold {
		return StrategyLeastConnections
	}

	// Default to performance-based if no specific condition is met
	return StrategyPerformanceBased
}

func (r *Router) recordRoutingMetrics(strategy RoutingStrategy, endpoint *EndpointStatus, totalEndpoints int) {
	if r.monitor == nil {
		return
	}

	key := routingMetricLabelKey{
		strategy:       strategy,
		provider:       endpoint.Endpoint.Provider(),
		region:         endpoint.Endpoint.Region(),
		totalEndpoints: totalEndpoints,
	}
	var labels map[string]string
	if cached, ok := r.metricLabelsCache.Load(key); ok {
		labels, _ = cached.(map[string]string)
	}
	if labels == nil {
		labels = map[string]string{
			"strategy":        string(strategy),
			"provider":        key.provider,
			"region":          key.region,
			"total_endpoints": strconv.Itoa(totalEndpoints),
		}
		if r.metricLabelsCount.Load() < maxCachedMetricLabelSets {
			if _, loaded := r.metricLabelsCache.LoadOrStore(key, labels); !loaded {
				r.metricLabelsCount.Add(1)
			}
		}
	}

	metric := &monitoring.Metric{
		Name:      "routing_decisions_total",
		Type:      monitoring.MetricTypeCounter,
		Value:     1,
		Labels:    labels,
		Timestamp: time.Now(),
	}

	if err := r.monitor.RecordMetric(metric); err != nil {
		r.logger.Warnw("Failed to record routing metrics", "error", err)
	}
}

// GetEndpointMetrics returns current metrics for an endpoint
func (r *Router) GetEndpointMetrics(endpoint *EndpointStatus) *EndpointMetrics {
	if r == nil || endpoint == nil || endpoint.Endpoint == nil {
		return nil
	}
	prov := endpoint.Endpoint.Provider()
	reg := endpoint.Endpoint.Region()
	if metrics, exists := r.lookupEndpointMetricsPair(prov, reg); exists {
		nowNano := time.Now().UnixNano()
		activeConns := metrics.loadActiveConnections()
		_, tpm := metrics.currentUsageRates(nowNano)

		var samples [latencyRingSize]time.Duration
		latCount, latCursor := metrics.snapshotLatencySamples(&samples)

		metrics.mutex.RLock()
		circuitState := metrics.CircuitState
		lastFailure := metrics.LastFailureTime
		consecFail := metrics.ConsecutiveFailures
		consecSucc := metrics.ConsecutiveSuccesses
		sharedP50 := metrics.sharedP50
		sharedP95 := metrics.sharedP95
		sharedSamples := metrics.sharedSamples
		overrideLastUsed := metrics.LastUsed
		metrics.mutex.RUnlock()

		if lastFailure.IsZero() {
			if failNS := metrics.lastFailureNanos.Load(); failNS > 0 {
				lastFailure = time.Unix(0, failNS)
			}
		}
		if consecFail == 0 {
			consecFail = int(metrics.consecFailures.Load())
		}
		if consecSucc == 0 {
			consecSucc = int(metrics.consecSuccesses.Load())
		}
		lastUsed := overrideLastUsed
		if lastUsed.IsZero() {
			if ns := metrics.lastUpdatedNanos.Load(); ns > 0 {
				lastUsed = time.Unix(0, ns)
			}
		}

		// Return a copy to avoid race conditions
		cp := &EndpointMetrics{
			TotalRequests:        metrics.loadTotalRequests(),
			SuccessfulRequests:   metrics.loadSuccessfulRequests(),
			FailedRequests:       metrics.loadFailedRequests(),
			ActiveConnections:    activeConns,
			AverageLatency:       metrics.loadAverageLatency(),
			AverageCost:          metrics.loadAverageCost(),
			ThroughputRPM:        metrics.loadThroughputRPM(nowNano),
			ThroughputTPM:        tpm,
			ThroughputTPS:        metrics.loadThroughputTPS(),
			RecentLatency:        metrics.loadRecentLatency(),
			RecentSuccessRate:    metrics.loadRecentSuccessRate(),
			RecentCost:           metrics.loadRecentCost(),
			CircuitState:         circuitState,
			LastFailureTime:      lastFailure,
			ConsecutiveFailures:  consecFail,
			ConsecutiveSuccesses: consecSucc,
			LastUsed:             lastUsed,
			latencySamples:       samples,
			latencyCursor:        latCursor,
			latencyCount:         latCount,
			sharedP50:            sharedP50,
			sharedP95:            sharedP95,
			sharedSamples:        sharedSamples,
		}

		if regCB := r.circuitBreakers.Load(); regCB != nil {
			if snap, ok := regCB.snapshotEndpoint(prov, reg); ok {
				cp.CircuitState = snap.State.CircuitState()
				cp.ConsecutiveFailures = snap.ConsecutiveFailures
				cp.ConsecutiveSuccesses = snap.ConsecutiveSuccesses
			}
		}
		return cp
	}

	return nil
}

// GetRoutingStats returns overall routing statistics
func (r *Router) GetRoutingStats() map[string]interface{} {
	cfg := cloneRoutingConfig(r.loadConfig())
	stats := map[string]interface{}{
		"strategy": r.getActiveStrategyWithConfig(cfg),
		"config":   cfg,
	}

	if adaptive := r.loadAdaptiveState(); adaptive != nil {
		adaptive.mutex.RLock()
		stats["adaptive_state"] = map[string]interface{}{
			"current_strategy": adaptive.CurrentStrategy,
			"last_evaluation":  adaptive.LastEvaluation,
			"sample_count":     adaptive.SampleCount,
			"strategy_history": adaptive.StrategyHistory,
		}
		adaptive.mutex.RUnlock()
	}

	return stats
}

// EndpointStatus represents the status of an endpoint for routing
type EndpointStatus struct {
	Endpoint    provider.AiEndpoint
	Latency     time.Duration
	ModelStatus *ogem.SupportedModel
	Tags        []string
	Priority    int
	RPMLimit    int
	TPMLimit    int
}
