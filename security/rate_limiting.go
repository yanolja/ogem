package security

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// RateLimitConfig configures advanced rate limiting
type RateLimitConfig struct {
	// Enable rate limiting
	Enabled bool `yaml:"enabled"`

	// Global rate limits
	GlobalLimits []RateLimit `yaml:"global_limits,omitempty"`

	// Per-user rate limits
	UserLimits []RateLimit `yaml:"user_limits,omitempty"`

	// Per-IP rate limits
	IPLimits []RateLimit `yaml:"ip_limits,omitempty"`

	// Per-tenant rate limits
	TenantLimits []RateLimit `yaml:"tenant_limits,omitempty"`

	// Per-endpoint rate limits
	EndpointLimits map[string][]RateLimit `yaml:"endpoint_limits,omitempty"`

	// Per-model rate limits
	ModelLimits map[string][]RateLimit `yaml:"model_limits,omitempty"`

	// Burst allowance configuration
	BurstConfig *BurstConfig `yaml:"burst_config,omitempty"`

	// Sliding window configuration
	SlidingWindow *SlidingWindowConfig `yaml:"sliding_window,omitempty"`

	// Adaptive rate limiting
	AdaptiveConfig *AdaptiveRateLimitConfig `yaml:"adaptive_config,omitempty"`

	// Whitelist/blacklist configuration
	AccessControl *AccessControlConfig `yaml:"access_control,omitempty"`

	// Maximum number of tracked rate-limit state buckets (defaults to 100,000)
	MaxStateEntries int `yaml:"max_state_entries,omitempty"`
}

const (
	defaultMaxRateLimitStateEntries = 100_000
	rateLimitEvictionSampleSize     = 64
)

// LimitScope defines the bucket dimension used to aggregate rate-limit counters.
type LimitScope string

const (
	ScopeGlobal   LimitScope = "global"
	ScopeUser     LimitScope = "user"
	ScopeIP       LimitScope = "ip"
	ScopeEndpoint LimitScope = "endpoint"
	ScopeModel    LimitScope = "model"
	ScopeTenant   LimitScope = "tenant"
)

// RateLimitRequest holds caller and target dimensions for scoped rate-limit evaluation.
type RateLimitRequest struct {
	UserID     string
	ClientIP   string
	TenantID   string
	Endpoint   string
	Model      string
	TokenCount int64
	Cost       float64
}

// RateLimit defines a rate limiting rule
type RateLimit struct {
	// Limit type
	Type RateLimitType `yaml:"type"`

	// Optional explicit scope override; when empty, inferred from the rule group.
	Scope LimitScope `yaml:"scope,omitempty"`

	// Maximum requests allowed
	Limit int64 `yaml:"limit"`

	// Time window
	Window time.Duration `yaml:"window"`

	// Priority for conflicting rules
	Priority int `yaml:"priority"`

	// Action to take when limit exceeded
	Action RateLimitAction `yaml:"action"`

	// Custom error message
	ErrorMessage string `yaml:"error_message,omitempty"`
}

// RateLimitType represents different types of rate limits
type RateLimitType string

const (
	RateLimitTypeRequests   RateLimitType = "requests"
	RateLimitTypeTokens     RateLimitType = "tokens"
	RateLimitTypeCost       RateLimitType = "cost"
	RateLimitTypeConcurrent RateLimitType = "concurrent"
)

// RateLimitAction represents actions to take when rate limit is exceeded
type RateLimitAction string

const (
	RateLimitActionBlock RateLimitAction = "block"
	RateLimitActionDelay RateLimitAction = "delay"
	RateLimitActionQueue RateLimitAction = "queue"
	RateLimitActionWarn  RateLimitAction = "warn"
)

// BurstConfig configures burst allowance
type BurstConfig struct {
	// Enable burst allowance
	Enabled bool `yaml:"enabled"`

	// Maximum burst size (multiplier of base limit)
	BurstMultiplier float64 `yaml:"burst_multiplier"`

	// Burst recovery rate (tokens per second)
	RecoveryRate float64 `yaml:"recovery_rate"`

	// Minimum time between bursts
	CooldownPeriod time.Duration `yaml:"cooldown_period"`
}

// SlidingWindowConfig configures sliding window rate limiting
type SlidingWindowConfig struct {
	// Enable sliding window
	Enabled bool `yaml:"enabled"`

	// Window size for sliding calculations
	WindowSize time.Duration `yaml:"window_size"`

	// Number of sub-windows for precision
	SubWindows int `yaml:"sub_windows"`
}

// AdaptiveRateLimitConfig configures adaptive rate limiting
type AdaptiveRateLimitConfig struct {
	// Enable adaptive rate limiting
	Enabled bool `yaml:"enabled"`

	// Factor to adjust limits based on system load
	LoadFactor float64 `yaml:"load_factor"`

	// Factor to adjust limits based on error rates
	ErrorFactor float64 `yaml:"error_factor"`

	// Minimum adjustment interval
	AdjustmentInterval time.Duration `yaml:"adjustment_interval"`

	// Maximum adjustment percentage
	MaxAdjustment float64 `yaml:"max_adjustment"`
}

// AccessControlConfig configures IP-based access control
type AccessControlConfig struct {
	// Whitelisted IP addresses/ranges
	Whitelist []string `yaml:"whitelist,omitempty"`

	// Blacklisted IP addresses/ranges
	Blacklist []string `yaml:"blacklist,omitempty"`

	// Trusted proxy headers
	TrustedProxies    []string `yaml:"trusted_proxies,omitempty"`
	TrustProxyHeaders bool     `yaml:"trust_proxy_headers"`

	// Geolocation restrictions
	GeoRestrictions *GeoRestrictions `yaml:"geo_restrictions,omitempty"`
}

// ExtractClientIP extracts the client IP from r safely supporting IPv4 and IPv6.
// X-Forwarded-For and X-Real-IP headers are only honored when trustProxyHeaders is true.
func ExtractClientIP(r *http.Request, trustProxyHeaders bool) string {
	if r == nil {
		return ""
	}
	if trustProxyHeaders {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			ips := strings.Split(forwarded, ",")
			if ip := parseIPCandidate(ips[0]); ip != "" {
				return ip
			}
		}
		if realIP := r.Header.Get("X-Real-IP"); realIP != "" {
			if ip := parseIPCandidate(realIP); ip != "" {
				return ip
			}
		}
	}
	return parseIPCandidate(r.RemoteAddr)
}

func parseIPCandidate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return host
	}
	trimmed := strings.TrimPrefix(strings.TrimSuffix(raw, "]"), "[")
	if net.ParseIP(trimmed) != nil {
		return trimmed
	}
	return raw
}

// GeoRestrictions configures geographic access restrictions
type GeoRestrictions struct {
	// Allowed countries (ISO 3166-1 alpha-2)
	AllowedCountries []string `yaml:"allowed_countries,omitempty"`

	// Blocked countries
	BlockedCountries []string `yaml:"blocked_countries,omitempty"`

	// Default action for unknown locations
	DefaultAction string `yaml:"default_action"` // "allow" or "block"
}

// RateLimitResult represents the result of a rate limit check
type RateLimitResult struct {
	// Whether the request is allowed
	Allowed bool

	// Rate limit that was applied
	AppliedLimit *RateLimit

	// Current usage count
	Current int64

	// Time until reset
	ResetTime time.Time

	// Remaining requests
	Remaining int64

	// Action to take
	Action RateLimitAction

	// Error message if blocked
	ErrorMessage string

	// Delay duration if action is delay
	DelayDuration time.Duration
}

// RateLimitState tracks state for a specific rate limit
type RateLimitState struct {
	// Current count
	Count int64

	// Window start time
	WindowStart time.Time

	// Last access time
	LastAccess time.Time

	// Burst tokens available
	BurstTokens float64

	// Historical data for sliding window
	History []int64

	// Concurrent requests counter
	Concurrent int64

	// Total cost accumulated
	TotalCost float64

	// Mutex for thread safety
	mutex sync.RWMutex
}

// AdvancedRateLimiter provides sophisticated rate limiting capabilities
type AdvancedRateLimiter struct {
	config          *RateLimitConfig
	states          map[string]*RateLimitState // key -> state
	maxStateEntries int
	logger          *zap.SugaredLogger
	mutex           sync.RWMutex
	stopChan        chan struct{}
	doneChan        chan struct{}
	stopOnce        sync.Once
}

// NewAdvancedRateLimiter creates a new advanced rate limiter
func NewAdvancedRateLimiter(config *RateLimitConfig, logger *zap.SugaredLogger) *AdvancedRateLimiter {
	if config == nil {
		config = DefaultRateLimitConfig()
	}

	maxEntries := config.MaxStateEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxRateLimitStateEntries
	}

	limiter := &AdvancedRateLimiter{
		config:          config,
		states:          make(map[string]*RateLimitState),
		maxStateEntries: maxEntries,
		logger:          logger,
		stopChan:        make(chan struct{}),
		doneChan:        make(chan struct{}),
	}

	// Start cleanup goroutine
	go limiter.cleanupExpiredStates()

	return limiter
}

// Close stops the background state cleanup goroutine idempotently.
func (r *AdvancedRateLimiter) Close() error {
	if r == nil {
		return nil
	}
	r.stopOnce.Do(func() {
		if r.stopChan != nil {
			close(r.stopChan)
		}
	})
	if r.doneChan != nil {
		<-r.doneChan
	}
	return nil
}

// DefaultRateLimitConfig returns default rate limiting configuration
func DefaultRateLimitConfig() *RateLimitConfig {
	return &RateLimitConfig{
		Enabled: true,
		GlobalLimits: []RateLimit{
			{
				Type:   RateLimitTypeRequests,
				Limit:  1000,
				Window: time.Hour,
				Action: RateLimitActionBlock,
			},
		},
		UserLimits: []RateLimit{
			{
				Type:   RateLimitTypeRequests,
				Limit:  100,
				Window: time.Hour,
				Action: RateLimitActionBlock,
			},
		},
		BurstConfig: &BurstConfig{
			Enabled:         true,
			BurstMultiplier: 2.0,
			RecoveryRate:    1.0,
			CooldownPeriod:  time.Minute,
		},
		SlidingWindow: &SlidingWindowConfig{
			Enabled:    true,
			WindowSize: time.Hour,
			SubWindows: 60,
		},
		AdaptiveConfig: &AdaptiveRateLimitConfig{
			Enabled:            false,
			LoadFactor:         0.8,
			ErrorFactor:        0.5,
			AdjustmentInterval: 5 * time.Minute,
			MaxAdjustment:      0.5,
		},
	}
}

// CheckRateLimit checks if a request should be rate limited
func (r *AdvancedRateLimiter) CheckRateLimit(ctx context.Context, userID, endpoint, model string, tokenCount int64, cost float64) (*RateLimitResult, error) {
	req := RateLimitRequest{
		UserID:     userID,
		Endpoint:   endpoint,
		Model:      model,
		TokenCount: tokenCount,
		Cost:       cost,
	}
	if ctx != nil {
		if clientIP, ok := ctx.Value(contextKeyClientIP).(string); ok {
			req.ClientIP = clientIP
		}
		if tenantID, ok := ctx.Value(contextKeyTenantID).(string); ok {
			req.TenantID = tenantID
		}
	}
	return r.CheckRateLimitRequest(ctx, req)
}

// CheckRateLimitRequest evaluates all applicable scoped rate limits for req.
func (r *AdvancedRateLimiter) CheckRateLimitRequest(ctx context.Context, req RateLimitRequest) (*RateLimitResult, error) {
	if !r.config.Enabled {
		return &RateLimitResult{Allowed: true}, nil
	}

	if req.ClientIP == "" && ctx != nil {
		if clientIP, ok := ctx.Value(contextKeyClientIP).(string); ok {
			req.ClientIP = clientIP
		}
	}
	if req.TenantID == "" && ctx != nil {
		if tenantID, ok := ctx.Value(contextKeyTenantID).(string); ok {
			req.TenantID = tenantID
		}
	}

	// Check access control first
	if !r.checkAccessControlIP(req.ClientIP) {
		return &RateLimitResult{
			Allowed:      false,
			Action:       RateLimitActionBlock,
			ErrorMessage: "Access denied by IP restrictions",
		}, nil
	}

	// Collect all applicable scoped rate limits
	limits := r.getApplicableLimits(req)
	if len(limits) == 0 {
		return &RateLimitResult{Allowed: true}, nil
	}

	// Check each limit using its own scope-preserving counter key
	for _, scoped := range limits {
		key := r.generateLimitKey(scoped.limit, scoped.scope, req)
		result := r.checkLimit(key, scoped.limit, req.TokenCount, req.Cost)

		if !result.Allowed {
			if r.logger != nil {
				r.logger.Infow("Rate limit exceeded",
					"user_id", req.UserID,
					"client_ip", req.ClientIP,
					"tenant_id", req.TenantID,
					"endpoint", req.Endpoint,
					"model", req.Model,
					"scope", scoped.scope,
					"limit_type", scoped.limit.Type,
					"current", result.Current,
					"limit", scoped.limit.Limit)
			}

			return result, nil
		}
	}

	return &RateLimitResult{Allowed: true}, nil
}

// checkLimit checks a specific rate limit using an RLock fast-path so requests
// for distinct keys never serialize on the global limiter mutex.
func (r *AdvancedRateLimiter) checkLimit(key string, limit RateLimit, tokenCount int64, cost float64) *RateLimitResult {
	r.mutex.RLock()
	state, exists := r.states[key]
	r.mutex.RUnlock()

	if !exists {
		now := time.Now()
		r.mutex.Lock()
		state, exists = r.states[key]
		if !exists {
			maxEntries := r.maxStateEntries
			if maxEntries <= 0 {
				maxEntries = defaultMaxRateLimitStateEntries
			}
			if len(r.states) >= maxEntries {
				r.evictStateEntriesLocked(now, maxEntries)
			}
			var burstTokens float64
			if r.config.BurstConfig != nil && r.config.BurstConfig.Enabled {
				burstTokens = float64(limit.Limit) * r.config.BurstConfig.BurstMultiplier
			}
			state = &RateLimitState{
				WindowStart: now,
				LastAccess:  now,
				BurstTokens: burstTokens,
			}
			if r.config.SlidingWindow != nil && r.config.SlidingWindow.Enabled && r.config.SlidingWindow.SubWindows > 0 {
				state.History = make([]int64, r.config.SlidingWindow.SubWindows)
			}
			r.states[key] = state
		}
		r.mutex.Unlock()
	}

	state.mutex.Lock()
	defer state.mutex.Unlock()

	now := time.Now()

	// Update state based on limit type
	switch limit.Type {
	case RateLimitTypeRequests:
		return r.checkRequestsLimit(state, limit, now, 1)
	case RateLimitTypeTokens:
		return r.checkTokensLimit(state, limit, now, tokenCount)
	case RateLimitTypeCost:
		return r.checkCostLimit(state, limit, now, cost)
	case RateLimitTypeConcurrent:
		return r.checkConcurrentLimit(state, limit, now)
	default:
		return &RateLimitResult{Allowed: true}
	}
}

// evictStateEntriesLocked enforces maxEntries in O(1) bounded work by sampling up
// to rateLimitEvictionSampleSize buckets, deleting expired entries first and
// evicting the oldest sampled bucket if still at capacity. Caller holds r.mutex.Lock().
func (r *AdvancedRateLimiter) evictStateEntriesLocked(now time.Time, maxEntries int) {
	var (
		oldestKey  string
		oldestTime time.Time
		hasOldest  bool
		sampled    int
	)
	for k, st := range r.states {
		if sampled >= rateLimitEvictionSampleSize {
			break
		}
		sampled++
		st.mutex.RLock()
		lastAccess := st.LastAccess
		st.mutex.RUnlock()

		if now.Sub(lastAccess) > time.Hour {
			delete(r.states, k)
			continue
		}
		if !hasOldest || lastAccess.Before(oldestTime) {
			oldestKey = k
			oldestTime = lastAccess
			hasOldest = true
		}
	}
	if len(r.states) >= maxEntries && hasOldest {
		delete(r.states, oldestKey)
	}
}

// checkRequestsLimit checks request-based rate limit
func (r *AdvancedRateLimiter) checkRequestsLimit(state *RateLimitState, limit RateLimit, now time.Time, increment int64) *RateLimitResult {
	// Reset window if expired
	if now.Sub(state.WindowStart) >= limit.Window {
		state.Count = 0
		state.WindowStart = now
		if r.config.SlidingWindow != nil && r.config.SlidingWindow.Enabled && r.config.SlidingWindow.SubWindows > 0 {
			state.History = make([]int64, r.config.SlidingWindow.SubWindows)
		}
	}

	// Update sliding window if enabled
	if r.config.SlidingWindow != nil && r.config.SlidingWindow.Enabled && len(state.History) > 0 {
		r.updateSlidingWindow(state, now, increment, limit.Window)
	}

	// Check burst allowance
	if r.config.BurstConfig != nil && r.config.BurstConfig.Enabled {
		if state.BurstTokens >= float64(increment) {
			state.BurstTokens -= float64(increment)
			state.Count += increment
			state.LastAccess = now
			return &RateLimitResult{
				Allowed:   true,
				Current:   state.Count,
				Remaining: limit.Limit - state.Count,
				ResetTime: state.WindowStart.Add(limit.Window),
			}
		}
	}

	// Check standard limit
	if state.Count+increment > limit.Limit {
		return &RateLimitResult{
			Allowed:       false,
			AppliedLimit:  &limit,
			Current:       state.Count,
			Remaining:     0,
			ResetTime:     state.WindowStart.Add(limit.Window),
			Action:        limit.Action,
			ErrorMessage:  r.getErrorMessage(limit),
			DelayDuration: r.calculateDelay(state, limit, now),
		}
	}

	state.Count += increment
	state.LastAccess = now

	return &RateLimitResult{
		Allowed:   true,
		Current:   state.Count,
		Remaining: limit.Limit - state.Count,
		ResetTime: state.WindowStart.Add(limit.Window),
	}
}

// checkTokensLimit checks token-based rate limit
func (r *AdvancedRateLimiter) checkTokensLimit(state *RateLimitState, limit RateLimit, now time.Time, tokenCount int64) *RateLimitResult {
	// Similar to requests but counting tokens
	if now.Sub(state.WindowStart) >= limit.Window {
		state.Count = 0
		state.WindowStart = now
	}

	if state.Count+tokenCount > limit.Limit {
		return &RateLimitResult{
			Allowed:      false,
			AppliedLimit: &limit,
			Current:      state.Count,
			Remaining:    0,
			ResetTime:    state.WindowStart.Add(limit.Window),
			Action:       limit.Action,
			ErrorMessage: r.getErrorMessage(limit),
		}
	}

	state.Count += tokenCount
	state.LastAccess = now

	return &RateLimitResult{
		Allowed:   true,
		Current:   state.Count,
		Remaining: limit.Limit - state.Count,
		ResetTime: state.WindowStart.Add(limit.Window),
	}
}

// checkCostLimit checks cost-based rate limit
func (r *AdvancedRateLimiter) checkCostLimit(state *RateLimitState, limit RateLimit, now time.Time, cost float64) *RateLimitResult {
	if now.Sub(state.WindowStart) >= limit.Window {
		state.TotalCost = 0
		state.WindowStart = now
	}

	costLimit := float64(limit.Limit) / 1000.0 // Convert to dollars
	if state.TotalCost+cost > costLimit {
		return &RateLimitResult{
			Allowed:      false,
			AppliedLimit: &limit,
			Current:      int64(state.TotalCost * 1000),
			Remaining:    0,
			ResetTime:    state.WindowStart.Add(limit.Window),
			Action:       limit.Action,
			ErrorMessage: r.getErrorMessage(limit),
		}
	}

	state.TotalCost += cost
	state.LastAccess = now

	return &RateLimitResult{
		Allowed:   true,
		Current:   int64(state.TotalCost * 1000),
		Remaining: int64((costLimit - state.TotalCost) * 1000),
		ResetTime: state.WindowStart.Add(limit.Window),
	}
}

// checkConcurrentLimit checks concurrent request limit
func (r *AdvancedRateLimiter) checkConcurrentLimit(state *RateLimitState, limit RateLimit, now time.Time) *RateLimitResult {
	if state.Concurrent >= limit.Limit {
		return &RateLimitResult{
			Allowed:      false,
			AppliedLimit: &limit,
			Current:      state.Concurrent,
			Remaining:    0,
			Action:       limit.Action,
			ErrorMessage: r.getErrorMessage(limit),
		}
	}

	state.Concurrent++
	state.LastAccess = now

	return &RateLimitResult{
		Allowed:   true,
		Current:   state.Concurrent,
		Remaining: limit.Limit - state.Concurrent,
	}
}

// ReleaseResource decrements concurrent request counters for matching rules.
func (r *AdvancedRateLimiter) ReleaseResource(userID, endpoint, model string) {
	r.ReleaseResourceRequest(RateLimitRequest{
		UserID:   userID,
		Endpoint: endpoint,
		Model:    model,
	})
}

// ReleaseResourceRequest decrements concurrent request counters for all applicable scoped rules.
func (r *AdvancedRateLimiter) ReleaseResourceRequest(req RateLimitRequest) {
	limits := r.getApplicableLimits(req)

	for _, scoped := range limits {
		if scoped.limit.Type != RateLimitTypeConcurrent {
			continue
		}
		key := r.generateLimitKey(scoped.limit, scoped.scope, req)
		r.mutex.RLock()
		state, exists := r.states[key]
		r.mutex.RUnlock()
		if exists {
			state.mutex.Lock()
			if state.Concurrent > 0 {
				state.Concurrent--
			}
			state.mutex.Unlock()
		}
	}
}

// updateSlidingWindow updates sliding window counters
func (r *AdvancedRateLimiter) updateSlidingWindow(state *RateLimitState, now time.Time, increment int64, window time.Duration) {
	if len(state.History) == 0 || window <= 0 {
		return
	}
	subWindowDuration := window / time.Duration(len(state.History))
	if subWindowDuration <= 0 {
		return
	}
	subWindowIndex := int(now.Sub(state.WindowStart) / subWindowDuration)
	if subWindowIndex < 0 {
		subWindowIndex = 0
	}

	if subWindowIndex >= len(state.History) {
		// Shift history
		shift := subWindowIndex - len(state.History) + 1
		if shift >= len(state.History) {
			for i := range state.History {
				state.History[i] = 0
			}
		} else {
			for i := 0; i < len(state.History)-shift; i++ {
				state.History[i] = state.History[i+shift]
			}
			for i := len(state.History) - shift; i < len(state.History); i++ {
				state.History[i] = 0
			}
		}
		subWindowIndex = len(state.History) - 1
		state.WindowStart = now.Add(-time.Duration(subWindowIndex) * subWindowDuration)
	}

	state.History[subWindowIndex] += increment
}

type scopedRateLimit struct {
	limit RateLimit
	scope LimitScope
}

func resolveLimitScope(rule RateLimit, defaultScope LimitScope) LimitScope {
	if rule.Scope != "" {
		return rule.Scope
	}
	return defaultScope
}

// getApplicableLimits returns all rate limits applicable to req along with their preserved scopes.
func (r *AdvancedRateLimiter) getApplicableLimits(req RateLimitRequest) []scopedRateLimit {
	var limits []scopedRateLimit

	// Global limits
	for _, rule := range r.config.GlobalLimits {
		limits = append(limits, scopedRateLimit{
			limit: rule,
			scope: resolveLimitScope(rule, ScopeGlobal),
		})
	}

	// User limits (falls back to client IP when UserID is empty so anonymous traffic cannot bypass)
	if req.UserID != "" || req.ClientIP != "" {
		for _, rule := range r.config.UserLimits {
			limits = append(limits, scopedRateLimit{
				limit: rule,
				scope: resolveLimitScope(rule, ScopeUser),
			})
		}
	}

	// IP limits
	if req.ClientIP != "" {
		for _, rule := range r.config.IPLimits {
			limits = append(limits, scopedRateLimit{
				limit: rule,
				scope: resolveLimitScope(rule, ScopeIP),
			})
		}
	}

	// Tenant limits
	if req.TenantID != "" {
		for _, rule := range r.config.TenantLimits {
			limits = append(limits, scopedRateLimit{
				limit: rule,
				scope: resolveLimitScope(rule, ScopeTenant),
			})
		}
	}

	// Endpoint limits (matches exact or normalized path so dynamic IDs share one endpoint rule)
	if len(r.config.EndpointLimits) > 0 && req.Endpoint != "" {
		normEP := normalizeRateLimitEndpoint(req.Endpoint)
		if endpointLimits, exists := r.config.EndpointLimits[req.Endpoint]; exists {
			for _, rule := range endpointLimits {
				limits = append(limits, scopedRateLimit{
					limit: rule,
					scope: resolveLimitScope(rule, ScopeEndpoint),
				})
			}
		} else if normEP != req.Endpoint {
			if endpointLimits, exists := r.config.EndpointLimits[normEP]; exists {
				for _, rule := range endpointLimits {
					limits = append(limits, scopedRateLimit{
						limit: rule,
						scope: resolveLimitScope(rule, ScopeEndpoint),
					})
				}
			}
		}
	}

	// Model limits
	if req.Model != "" {
		if modelLimits, exists := r.config.ModelLimits[req.Model]; exists {
			for _, rule := range modelLimits {
				limits = append(limits, scopedRateLimit{
					limit: rule,
					scope: resolveLimitScope(rule, ScopeModel),
				})
			}
		}
	}

	return limits
}

// normalizeRateLimitEndpoint strips query strings and collapses dynamic resource IDs
// so per-resource paths (e.g. /v1/files/file-a and /v1/files/file-b) map to /v1/files/:id.
func normalizeRateLimitEndpoint(path string) string {
	if path == "" {
		return ""
	}
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	parts := strings.Split(path, "/")
	for i := 0; i < len(parts); i++ {
		if i > 0 && isRateLimitDynamicParent(parts[i-1]) && parts[i] != "" && !isRateLimitKnownSubresource(parts[i]) {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

func isRateLimitDynamicParent(segment string) bool {
	switch segment {
	case "files", "batches", "models", "tenants", "jobs", "keys", "entries", "threads", "runs", "assistants":
		return true
	default:
		return false
	}
}

func isRateLimitKnownSubresource(segment string) bool {
	switch segment {
	case "content", "cancel", "events", "checkpoints", "stats", "clear", "config", "state", "strategy":
		return true
	default:
		return false
	}
}

// generateLimitKey constructs a scope-preserving counter key so global/user/IP/tenant
// quotas cannot be bypassed by varying endpoints, resource IDs, or model names.
func (r *AdvancedRateLimiter) generateLimitKey(limit RateLimit, scope LimitScope, req RateLimitRequest) string {
	keyParts := []string{string(limit.Type)}

	switch scope {
	case ScopeGlobal:
		keyParts = append(keyParts, "global")
	case ScopeUser:
		caller := req.UserID
		if caller == "" {
			caller = req.ClientIP
		}
		if caller == "" {
			caller = "anonymous"
		}
		keyParts = append(keyParts, "user", caller)
	case ScopeIP:
		ip := req.ClientIP
		if ip == "" {
			ip = "unknown"
		}
		keyParts = append(keyParts, "ip", ip)
	case ScopeEndpoint:
		normEP := normalizeRateLimitEndpoint(req.Endpoint)
		keyParts = append(keyParts, "endpoint", normEP)
		if req.UserID != "" {
			keyParts = append(keyParts, "user", req.UserID)
		} else if req.ClientIP != "" {
			keyParts = append(keyParts, "ip", req.ClientIP)
		}
	case ScopeModel:
		keyParts = append(keyParts, "model", req.Model)
		if req.UserID != "" {
			keyParts = append(keyParts, "user", req.UserID)
		}
	case ScopeTenant:
		tenant := req.TenantID
		if tenant == "" {
			tenant = "default"
		}
		keyParts = append(keyParts, "tenant", tenant)
	default:
		keyParts = append(keyParts, "global")
	}

	return fmt.Sprintf("ratelimit:%s:%d", strings.Join(keyParts, ":"), limit.Window.Nanoseconds())
}

// checkAccessControlIP checks IP-based access control
func (r *AdvancedRateLimiter) checkAccessControlIP(ip string) bool {
	if r.config.AccessControl == nil {
		return true
	}

	if ip == "" {
		return true // Allow if no IP available
	}

	// Check blacklist first
	for _, blockedIP := range r.config.AccessControl.Blacklist {
		if r.matchesIPPattern(ip, blockedIP) {
			return false
		}
	}

	// Check whitelist if configured
	if len(r.config.AccessControl.Whitelist) > 0 {
		for _, allowedIP := range r.config.AccessControl.Whitelist {
			if r.matchesIPPattern(ip, allowedIP) {
				return true
			}
		}
		return false // Not in whitelist
	}

	return true
}

// matchesIPPattern checks if IP matches a pattern (simplified implementation)
func (r *AdvancedRateLimiter) matchesIPPattern(ip, pattern string) bool {
	// Simplified pattern matching - in production, use proper CIDR matching
	return ip == pattern || pattern == "*"
}

// getErrorMessage returns appropriate error message for rate limit
func (r *AdvancedRateLimiter) getErrorMessage(limit RateLimit) string {
	if limit.ErrorMessage != "" {
		return limit.ErrorMessage
	}

	switch limit.Type {
	case RateLimitTypeRequests:
		return fmt.Sprintf("Request rate limit exceeded: %d requests per %v", limit.Limit, limit.Window)
	case RateLimitTypeTokens:
		return fmt.Sprintf("Token rate limit exceeded: %d tokens per %v", limit.Limit, limit.Window)
	case RateLimitTypeCost:
		return fmt.Sprintf("Cost rate limit exceeded: $%.3f per %v", float64(limit.Limit)/1000.0, limit.Window)
	case RateLimitTypeConcurrent:
		return fmt.Sprintf("Concurrent request limit exceeded: %d concurrent requests", limit.Limit)
	default:
		return "Rate limit exceeded"
	}
}

// calculateDelay calculates delay duration for delay action
func (r *AdvancedRateLimiter) calculateDelay(state *RateLimitState, limit RateLimit, now time.Time) time.Duration {
	if limit.Action != RateLimitActionDelay {
		return 0
	}

	// Calculate delay based on how much the limit was exceeded
	excess := float64(state.Count) / float64(limit.Limit)
	baseDelay := time.Second

	return time.Duration(float64(baseDelay) * excess)
}

// cleanupExpiredStates removes expired rate limit states
func (r *AdvancedRateLimiter) cleanupExpiredStates() {
	defer close(r.doneChan)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.mutex.Lock()
			now := time.Now()

			for key, state := range r.states {
				state.mutex.RLock()
				expired := now.Sub(state.LastAccess) > time.Hour
				state.mutex.RUnlock()

				if expired {
					delete(r.states, key)
				}
			}
			r.mutex.Unlock()
		case <-r.stopChan:
			return
		}
	}
}

// GetRateLimitStats returns rate limiting statistics
func (r *AdvancedRateLimiter) GetRateLimitStats() map[string]interface{} {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	burstEnabled := r.config.BurstConfig != nil && r.config.BurstConfig.Enabled
	slidingEnabled := r.config.SlidingWindow != nil && r.config.SlidingWindow.Enabled
	adaptiveEnabled := r.config.AdaptiveConfig != nil && r.config.AdaptiveConfig.Enabled

	return map[string]interface{}{
		"enabled":          r.config.Enabled,
		"active_states":    len(r.states),
		"global_limits":    len(r.config.GlobalLimits),
		"user_limits":      len(r.config.UserLimits),
		"ip_limits":        len(r.config.IPLimits),
		"tenant_limits":    len(r.config.TenantLimits),
		"endpoint_limits":  len(r.config.EndpointLimits),
		"model_limits":     len(r.config.ModelLimits),
		"burst_enabled":    burstEnabled,
		"sliding_window":   slidingEnabled,
		"adaptive_enabled": adaptiveEnabled,
	}
}
