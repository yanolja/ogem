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
)

// EndpointMetrics tracks performance metrics for an endpoint
type EndpointMetrics struct {
	// Basic metrics
	TotalRequests      int64 `json:"total_requests"`
	SuccessfulRequests int64 `json:"successful_requests"`
	FailedRequests     int64 `json:"failed_requests"`
	ActiveConnections  int64 `json:"active_connections"`

	// Performance metrics
	AverageLatency time.Duration `json:"average_latency"`
	AverageCost    float64       `json:"average_cost"`
	ThroughputRPM  float64       `json:"throughput_rpm"`
	ThroughputTPM  float64       `json:"throughput_tpm"`
	ThroughputTPS  float64       `json:"throughput_tps"`

	// Time-windowed metrics (last 5 minutes)
	RecentLatency     time.Duration `json:"recent_latency"`
	RecentSuccessRate float64       `json:"recent_success_rate"`
	RecentCost        float64       `json:"recent_cost"`

	// Circuit breaker state
	CircuitState         CircuitState `json:"circuit_state"`
	LastFailureTime      time.Time    `json:"last_failure_time"`
	ConsecutiveFailures  int          `json:"consecutive_failures"`
	ConsecutiveSuccesses int          `json:"consecutive_successes"`

	// LastUsed records the most recent time a request completed against this endpoint.
	// Used by cold-leg warmup exploration to detect stale legs.
	LastUsed time.Time `json:"last_used,omitempty"`

	// Rolling TTFT / latency ring buffer (fixed capacity, zero heap growth)
	latencySamples [latencyRingSize]time.Duration
	latencyCursor  int
	latencyCount   int

	// Cross-pod shared metrics state
	sharedP50             time.Duration
	sharedP95             time.Duration
	sharedSamples         int64
	lastPublishedRequests int64
	lastPublishedAt       time.Time

	// Internal tracking
	windowStart       time.Time
	windowRequests    int64
	usageWindowStart  time.Time
	usageWindowReqs   int64
	usageWindowTokens int64
	prevWindowReqs    int64
	prevWindowTokens  int64
	tpsSamples        int64
	lastUpdated       time.Time
	mutex             sync.RWMutex
}

func (m *EndpointMetrics) loadActiveConnections() int64 {
	return atomic.LoadInt64(&m.ActiveConnections)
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

// recordLatencySample inserts a latency sample into the fixed-size ring buffer.
// Caller must hold m.mutex.Lock().
func (m *EndpointMetrics) recordLatencySample(d time.Duration) {
	if d < 0 {
		d = 0
	}
	m.latencySamples[m.latencyCursor] = d
	m.latencyCursor = (m.latencyCursor + 1) % latencyRingSize
	if m.latencyCount < latencyRingSize {
		m.latencyCount++
	}
}

// P50Latency returns the 50th-percentile (median) latency across the rolling sample window.
// Falls back to remote cross-pod shared P50 when no local samples exist.
// Returns 0 if no samples have been recorded.
func (m *EndpointMetrics) P50Latency() time.Duration {
	if m == nil {
		return 0
	}
	m.mutex.RLock()
	d := m.percentileLatencyLocked(0.50)
	if d == 0 && m.latencyCount == 0 {
		d = m.sharedP50
	}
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
	m.mutex.RLock()
	d := m.percentileLatencyLocked(0.95)
	if d == 0 && m.latencyCount == 0 {
		d = m.sharedP95
	}
	m.mutex.RUnlock()
	return d
}

// percentileLatencyLocked computes the p-th percentile while caller holds m.mutex.RLock() or Lock().
func (m *EndpointMetrics) percentileLatencyLocked(p float64) time.Duration {
	count := m.latencyCount
	if count <= 0 {
		return 0
	}
	if count > latencyRingSize {
		count = latencyRingSize
	}
	var buf [latencyRingSize]time.Duration
	copy(buf[:count], m.latencySamples[:count])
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

// Router provides intelligent routing capabilities
type Router struct {
	config            *RoutingConfig
	endpointMetrics   map[string]*EndpointMetrics
	roundRobinIndex   int
	adaptiveState     *AdaptiveState
	podID             string
	stateManager      state.Manager
	residencyRegistry *ResidencyRegistry
	affinityRouter    *SessionAffinityRouter
	cooldownTracker   *ModelCooldownTracker
	circuitBreakers   atomic.Pointer[CircuitBreakerRegistry]
	sharedUsageHook   SharedUsageHook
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
	}

	return router
}

// loadConfig returns the current immutable RoutingConfig snapshot.
func (r *Router) loadConfig() *RoutingConfig {
	r.mutex.RLock()
	cfg := r.config
	r.mutex.RUnlock()
	return cfg
}

// loadAdaptiveState returns the adaptive state pointer safely.
func (r *Router) loadAdaptiveState() *AdaptiveState {
	r.mutex.RLock()
	state := r.adaptiveState
	r.mutex.RUnlock()
	return state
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
	}

	r.config = next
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
	r.mutex.Unlock()
}

// ResidencyRegistry returns the router's configured ResidencyRegistry, if any.
func (r *Router) ResidencyRegistry() *ResidencyRegistry {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	reg := r.residencyRegistry
	r.mutex.RUnlock()
	return reg
}

// SetCooldownTracker attaches a model-scoped ModelCooldownTracker to the router.
func (r *Router) SetCooldownTracker(tracker *ModelCooldownTracker) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	r.cooldownTracker = tracker
	r.mutex.Unlock()
}

// CooldownTracker returns the router's attached ModelCooldownTracker, if any.
func (r *Router) CooldownTracker() *ModelCooldownTracker {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	t := r.cooldownTracker
	r.mutex.RUnlock()
	return t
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
	r.mutex.Unlock()
}

func (r *Router) getSharedUsageHook() SharedUsageHook {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	hook := r.sharedUsageHook
	r.mutex.RUnlock()
	return hook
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
	if tracker := r.CooldownTracker(); tracker != nil && request != nil && strings.TrimSpace(request.Model) != "" {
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

// getOrCreateEndpointMetrics fetches an existing *EndpointMetrics under RLock
// and upgrades to Lock only on first-time insertion of a new endpoint key.
func (r *Router) getOrCreateEndpointMetrics(endpointKey string) *EndpointMetrics {
	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()
	if exists {
		return metrics
	}

	r.mutex.Lock()
	metrics, exists = r.endpointMetrics[endpointKey]
	if !exists {
		metrics = &EndpointMetrics{
			CircuitState: CircuitClosed,
		}
		r.endpointMetrics[endpointKey] = metrics
	}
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
	endpointKey := formatEndpointKey(provider, region)

	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()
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
	endpointKey := formatEndpointKey(provider, region)

	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()
	if !exists {
		return fallback
	}

	metrics.mutex.RLock()
	count := metrics.latencyCount
	if count < minAdaptiveHedgeSample {
		metrics.mutex.RUnlock()
		return fallback
	}
	if count > latencyRingSize {
		count = latencyRingSize
	}
	var buf [latencyRingSize]time.Duration
	copy(buf[:count], metrics.latencySamples[:count])
	metrics.mutex.RUnlock()

	p95 := computePercentile(buf[:count], 0.95)
	if p95 < minAdaptiveHedgeDelay {
		return minAdaptiveHedgeDelay
	}
	if p95 > maxAdaptiveHedgeDelay {
		return maxAdaptiveHedgeDelay
	}
	return p95
}

// RecordRequestResult updates endpoint metrics based on request outcome
func (r *Router) RecordRequestResult(endpoint *EndpointStatus, latency time.Duration, cost float64, success bool, errorMsg string) {
	if r == nil || endpoint == nil || endpoint.Endpoint == nil {
		return
	}

	endpointKey := r.getEndpointKey(endpoint)
	cfg := r.loadConfig()
	metrics := r.getOrCreateEndpointMetrics(endpointKey)
	hasExternalBreaker := r.circuitBreakers.Load() != nil

	metrics.decActiveConnections()

	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()

	now := time.Now()

	// Update basic metrics
	metrics.TotalRequests++

	if success {
		metrics.SuccessfulRequests++
		metrics.ConsecutiveSuccesses++
		metrics.ConsecutiveFailures = 0

		// Update legacy circuit breaker state only when no external CircuitBreakerRegistry is wired.
		if !hasExternalBreaker && cfg.CircuitBreaker != nil &&
			metrics.CircuitState == CircuitHalfOpen &&
			metrics.ConsecutiveSuccesses >= cfg.CircuitBreaker.SuccessThreshold {
			metrics.CircuitState = CircuitClosed
			r.logger.Infow("Circuit breaker closed", "endpoint", endpointKey)
		}
	} else {
		metrics.FailedRequests++
		metrics.ConsecutiveFailures++
		metrics.ConsecutiveSuccesses = 0
		metrics.LastFailureTime = now

		// Update legacy circuit breaker state only when no external CircuitBreakerRegistry is wired.
		if !hasExternalBreaker && cfg.CircuitBreaker != nil &&
			metrics.CircuitState == CircuitClosed &&
			metrics.ConsecutiveFailures >= cfg.CircuitBreaker.FailureThreshold {
			metrics.CircuitState = CircuitOpen
			r.logger.Warnw("Circuit breaker opened", "endpoint", endpointKey, "failures", metrics.ConsecutiveFailures)
		}
	}

	// Record rolling latency sample (bounded ring buffer)
	metrics.recordLatencySample(latency)

	// Update performance metrics
	if metrics.TotalRequests == 1 {
		metrics.AverageLatency = latency
		metrics.AverageCost = cost
	} else {
		// Exponentially weighted moving average
		alpha := 0.1
		metrics.AverageLatency = time.Duration(float64(metrics.AverageLatency)*(1-alpha) + float64(latency)*alpha)
		metrics.AverageCost = metrics.AverageCost*(1-alpha) + cost*alpha
	}

	// Update recent metrics (5-minute window) and throughput before overwriting lastUpdated
	prevUpdated := metrics.lastUpdated
	if prevUpdated.IsZero() || now.Sub(prevUpdated) > 5*time.Minute {
		metrics.RecentLatency = latency
		metrics.RecentSuccessRate = 1.0
		if !success {
			metrics.RecentSuccessRate = 0.0
		}
		metrics.RecentCost = cost
		if !prevUpdated.IsZero() {
			metrics.ThroughputRPM = 0
		}
	} else {
		windowAlpha := 0.2
		metrics.RecentLatency = time.Duration(float64(metrics.RecentLatency)*(1-windowAlpha) + float64(latency)*windowAlpha)
		metrics.RecentCost = metrics.RecentCost*(1-windowAlpha) + cost*windowAlpha

		recentSuccessRate := 1.0
		if !success {
			recentSuccessRate = 0.0
		}
		metrics.RecentSuccessRate = metrics.RecentSuccessRate*(1-windowAlpha) + recentSuccessRate*windowAlpha
	}

	// Update rolling 5-minute throughput (requests per minute)
	if metrics.windowStart.IsZero() {
		if !prevUpdated.IsZero() && now.Sub(prevUpdated) <= 5*time.Minute {
			metrics.windowStart = prevUpdated
			metrics.windowRequests = metrics.TotalRequests
		} else {
			metrics.windowStart = now
			metrics.windowRequests = 1
		}
	} else if now.Sub(metrics.windowStart) > 5*time.Minute {
		metrics.windowStart = now
		metrics.windowRequests = 1
	} else {
		metrics.windowRequests++
	}

	if metrics.windowRequests > 1 {
		if minutes := now.Sub(metrics.windowStart).Minutes(); minutes > 0 {
			metrics.ThroughputRPM = float64(metrics.windowRequests) / minutes
		}
	}

	// Update 1-minute sliding-window request usage for StrategyUsageBased.
	metrics.advanceUsageWindowLocked(now)
	metrics.usageWindowReqs++

	metrics.LastUsed = now
	metrics.lastUpdated = now
}

// RecordTokenUsage records observed prompt+completion tokens against (provider, region)
// into a 1-minute sliding window used by StrategyUsageBased to track TPM utilization.
func (r *Router) RecordTokenUsage(provider, region string, tokens int) {
	if r == nil || tokens <= 0 {
		return
	}
	metrics := r.getOrCreateEndpointMetrics(formatEndpointKey(provider, region))

	now := time.Now()
	metrics.mutex.Lock()
	metrics.advanceUsageWindowLocked(now)
	metrics.usageWindowTokens += int64(tokens)
	_, tpm := metrics.currentUsageRatesLocked(now)
	metrics.ThroughputTPM = tpm
	metrics.mutex.Unlock()
}

func (m *EndpointMetrics) advanceUsageWindowLocked(now time.Time) {
	if m.usageWindowStart.IsZero() {
		m.usageWindowStart = now
		return
	}
	elapsed := now.Sub(m.usageWindowStart)
	if elapsed >= 2*time.Minute {
		m.prevWindowReqs = 0
		m.prevWindowTokens = 0
		m.usageWindowReqs = 0
		m.usageWindowTokens = 0
		m.usageWindowStart = now
	} else if elapsed >= time.Minute {
		m.prevWindowReqs = m.usageWindowReqs
		m.prevWindowTokens = m.usageWindowTokens
		m.usageWindowReqs = 0
		m.usageWindowTokens = 0
		m.usageWindowStart = m.usageWindowStart.Add(time.Minute)
	}
}

func (m *EndpointMetrics) currentUsageRatesLocked(now time.Time) (rpm float64, tpm float64) {
	if m.usageWindowStart.IsZero() {
		return m.ThroughputRPM, m.ThroughputTPM
	}
	elapsed := now.Sub(m.usageWindowStart)
	if elapsed >= 2*time.Minute {
		return 0, 0
	}
	var curReqs, prevReqs, curToks, prevToks int64
	if elapsed >= time.Minute {
		prevReqs = m.usageWindowReqs
		prevToks = m.usageWindowTokens
		elapsed -= time.Minute
	} else {
		curReqs = m.usageWindowReqs
		curToks = m.usageWindowTokens
		prevReqs = m.prevWindowReqs
		prevToks = m.prevWindowTokens
	}
	prevWeight := 1.0 - (elapsed.Seconds() / 60.0)
	if prevWeight < 0 {
		prevWeight = 0
	}
	return float64(curReqs) + prevWeight*float64(prevReqs),
		float64(curToks) + prevWeight*float64(prevToks)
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

	metrics := r.getOrCreateEndpointMetrics(formatEndpointKey(provider, region))

	metrics.mutex.Lock()
	if metrics.tpsSamples == 0 {
		metrics.ThroughputTPS = sampleTPS
	} else {
		metrics.ThroughputTPS = metrics.ThroughputTPS*(1-throughputTPSAlpha) + sampleTPS*throughputTPSAlpha
	}
	metrics.tpsSamples++
	metrics.mutex.Unlock()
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
		r.mutex.RLock()
		for _, ep := range endpoints {
			lat := ep.Latency
			if key := endpointStatusKey(ep); key != "" {
				if metrics, exists := r.endpointMetrics[key]; exists {
					metrics.mutex.RLock()
					if metrics.RecentLatency > 0 {
						lat = metrics.RecentLatency
					} else if metrics.AverageLatency > 0 {
						lat = metrics.AverageLatency
					}
					metrics.mutex.RUnlock()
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
		r.mutex.RUnlock()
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

	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.roundRobinIndex = (r.roundRobinIndex + 1) % len(endpoints)
	return endpoints[r.roundRobinIndex], nil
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
	r.mutex.Lock()
	target := float64(r.roundRobinIndex) / float64(len(endpoints)) * totalWeight
	r.roundRobinIndex = (r.roundRobinIndex + 1) % len(endpoints)
	r.mutex.Unlock()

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

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	minConnections := int64(math.MaxInt64)
	var selectedEndpoint *EndpointStatus

	for _, endpoint := range endpoints {
		endpointKey := r.getEndpointKey(endpoint)
		metrics, exists := r.endpointMetrics[endpointKey]
		var connections int64
		if exists {
			connections = metrics.loadActiveConnections()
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
	now := time.Now()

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
		endpointKey := formatEndpointKey(prov, reg)

		var (
			localRPM   float64
			localTPM   float64
			activeConn int64
		)
		r.mutex.RLock()
		metrics, exists := r.endpointMetrics[endpointKey]
		r.mutex.RUnlock()
		if exists {
			activeConn = metrics.loadActiveConnections()
			metrics.mutex.RLock()
			localRPM, localTPM = metrics.currentUsageRatesLocked(now)
			metrics.mutex.RUnlock()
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
	metrics := r.getOrCreateEndpointMetrics(r.getEndpointKey(endpoint))
	metrics.incActiveConnections()
}

func (r *Router) calculateDynamicWeight(endpoint *EndpointStatus) float64 {
	endpointKey := r.getEndpointKey(endpoint)

	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()

	if !exists {
		return 1.0 // Default weight for new endpoints
	}

	metrics.mutex.RLock()
	defer metrics.mutex.RUnlock()

	// Base weight on success rate and inverse of latency
	successRate := metrics.RecentSuccessRate
	if metrics.TotalRequests > 0 {
		successRate = float64(metrics.SuccessfulRequests) / float64(metrics.TotalRequests)
	}

	latencyMs := float64(metrics.RecentLatency.Milliseconds())
	if latencyMs == 0 {
		latencyMs = 1 // Avoid division by zero
	}

	// Weight = success_rate * (1 / latency_factor)
	latencyFactor := math.Log(latencyMs + 1) // Logarithmic scaling
	weight := successRate * (1.0 / latencyFactor)

	return math.Max(weight, 0.01) // Minimum weight
}

func (r *Router) calculatePerformanceScoreWithUsage(endpoint *EndpointStatus, model string, usage openai.Usage, cfg *RoutingConfig) float64 {
	endpointKey := r.getEndpointKey(endpoint)

	r.mutex.RLock()
	metrics, exists := r.endpointMetrics[endpointKey]
	r.mutex.RUnlock()

	if !exists {
		return 0.5 // Neutral score for new endpoints
	}

	activeConns := metrics.loadActiveConnections()

	metrics.mutex.RLock()
	recentLatency := metrics.RecentLatency
	recentSuccessRate := metrics.RecentSuccessRate
	metrics.mutex.RUnlock()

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
		metrics.mutex.RLock()
		avgLatency += metrics.RecentLatency
		avgCost += metrics.RecentCost
		avgLoad += float64(activeConns)
		endpointCount++
		metrics.mutex.RUnlock()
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

	labels := map[string]string{
		"strategy":        string(strategy),
		"provider":        endpoint.Endpoint.Provider(),
		"region":          endpoint.Endpoint.Region(),
		"total_endpoints": strconv.Itoa(totalEndpoints),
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
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	endpointKey := r.getEndpointKey(endpoint)
	if metrics, exists := r.endpointMetrics[endpointKey]; exists {
		activeConns := metrics.loadActiveConnections()
		// Return a copy to avoid race conditions
		metrics.mutex.RLock()
		cp := &EndpointMetrics{
			TotalRequests:        metrics.TotalRequests,
			SuccessfulRequests:   metrics.SuccessfulRequests,
			FailedRequests:       metrics.FailedRequests,
			ActiveConnections:    activeConns,
			AverageLatency:       metrics.AverageLatency,
			AverageCost:          metrics.AverageCost,
			ThroughputRPM:        metrics.ThroughputRPM,
			ThroughputTPM:        metrics.ThroughputTPM,
			ThroughputTPS:        metrics.ThroughputTPS,
			RecentLatency:        metrics.RecentLatency,
			RecentSuccessRate:    metrics.RecentSuccessRate,
			RecentCost:           metrics.RecentCost,
			CircuitState:         metrics.CircuitState,
			LastFailureTime:      metrics.LastFailureTime,
			ConsecutiveFailures:  metrics.ConsecutiveFailures,
			ConsecutiveSuccesses: metrics.ConsecutiveSuccesses,
			LastUsed:             metrics.LastUsed,
			latencySamples:       metrics.latencySamples,
			latencyCursor:        metrics.latencyCursor,
			latencyCount:         metrics.latencyCount,
			sharedP50:            metrics.sharedP50,
			sharedP95:            metrics.sharedP95,
			sharedSamples:        metrics.sharedSamples,
		}
		metrics.mutex.RUnlock()

		if reg := r.circuitBreakers.Load(); reg != nil {
			if snap, ok := reg.snapshotEndpoint(endpoint.Endpoint.Provider(), endpoint.Endpoint.Region()); ok {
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
