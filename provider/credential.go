package provider

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultCredentialCooldownBase = 15 * time.Second
	defaultCredentialCooldownMax  = 5 * time.Minute
)

var (
	// ErrNoAvailableCredential is returned when no enabled credential in the pool
	// matches the requested model (e.g. prefix mismatch or excluded_models).
	ErrNoAvailableCredential = errors.New("no available credential for model")

	// ErrAllCredentialsCooledDown is returned when matching credentials exist but
	// every matching credential is currently in account or model-scoped cooldown.
	ErrAllCredentialsCooledDown = fmt.Errorf("%w: all matching credentials are in cooldown", ErrNoAvailableCredential)
)

// CredentialSelectionStrategy defines how CredentialPool picks among eligible credentials.
type CredentialSelectionStrategy string

const (
	// CredentialStrategyFillFirst picks the highest-priority (lowest Priority value,
	// then lowest index) healthy credential until it enters cooldown, maximizing
	// upstream prompt-cache hit rates.
	CredentialStrategyFillFirst CredentialSelectionStrategy = "fill_first"

	// CredentialStrategyWeighted distributes traffic proportionally to each
	// credential's Weight using smooth weighted round-robin.
	CredentialStrategyWeighted CredentialSelectionStrategy = "weighted"

	// CredentialStrategyRoundRobin rotates evenly across eligible credentials.
	CredentialStrategyRoundRobin CredentialSelectionStrategy = "round_robin"
)

func normalizeCredentialStrategy(s CredentialSelectionStrategy) CredentialSelectionStrategy {
	switch strings.ToLower(strings.TrimSpace(string(s))) {
	case "fill_first", "fill-first", "":
		return CredentialStrategyFillFirst
	case "weighted":
		return CredentialStrategyWeighted
	case "round_robin", "round-robin":
		return CredentialStrategyRoundRobin
	default:
		return CredentialStrategyFillFirst
	}
}

// CredentialConfig describes a single upstream provider account / API credential
// with outbound proxy isolation, routing metadata, model prefix/exclusion filters,
// custom headers, and per-account rate ceilings.
type CredentialConfig struct {
	ID             string            `yaml:"id,omitempty" json:"id,omitempty"`
	APIKey         string            `yaml:"api_key" json:"api_key"`
	ProxyURL       string            `yaml:"proxy_url,omitempty" json:"proxy_url,omitempty"`
	BaseURL        string            `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	Weight         int               `yaml:"weight,omitempty" json:"weight,omitempty"`
	Priority       int               `yaml:"priority,omitempty" json:"priority,omitempty"`
	Prefix         string            `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	ExcludedModels []string          `yaml:"excluded_models,omitempty" json:"excluded_models,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	RPMLimit       int               `yaml:"rpm_limit,omitempty" json:"rpm_limit,omitempty"`
	TPMLimit       int               `yaml:"tpm_limit,omitempty" json:"tpm_limit,omitempty"`
	Enabled        *bool             `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// IsEnabled reports whether this credential is active (defaults to true when Enabled is nil).
func (c CredentialConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// Clone returns a deep copy of CredentialConfig so callers cannot mutate shared state.
func (c CredentialConfig) Clone() CredentialConfig {
	cp := c
	if c.Enabled != nil {
		v := *c.Enabled
		cp.Enabled = &v
	}
	if len(c.ExcludedModels) > 0 {
		cp.ExcludedModels = make([]string, len(c.ExcludedModels))
		copy(cp.ExcludedModels, c.ExcludedModels)
	}
	if len(c.Headers) > 0 {
		cp.Headers = make(map[string]string, len(c.Headers))
		for k, v := range c.Headers {
			cp.Headers[k] = v
		}
	}
	return cp
}

// MatchesModel checks whether model satisfies this credential's Prefix and
// ExcludedModels glob rules. When Prefix is non-empty, model must begin with
// Prefix (case-insensitive) and the returned routedModel has Prefix stripped.
func (c CredentialConfig) MatchesModel(model string) (routedModel string, ok bool) {
	trimmed := strings.TrimSpace(model)
	routed := trimmed

	if prefix := strings.TrimSpace(c.Prefix); prefix != "" {
		if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
			return "", false
		}
		routed = trimmed[len(prefix):]
		if strings.TrimSpace(routed) == "" {
			return "", false
		}
	}

	if len(c.ExcludedModels) > 0 {
		lowerOrig := strings.ToLower(trimmed)
		lowerRouted := strings.ToLower(strings.TrimSpace(routed))
		for _, pat := range c.ExcludedModels {
			normPat := strings.ToLower(strings.TrimSpace(pat))
			if normPat == "" {
				continue
			}
			if matchGlob(normPat, lowerOrig) || (lowerRouted != lowerOrig && matchGlob(normPat, lowerRouted)) {
				return "", false
			}
		}
	}

	return routed, true
}

// MaskCredentialKey masks a secret API key for safe admin/status reporting.
func MaskCredentialKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= 8 {
		return "****"
	}
	return trimmed[:4] + "..." + trimmed[len(trimmed)-4:]
}

// CredentialEntry is returned by CredentialPool.Select with the selected
// credential configuration, resolved upstream model name, and isolated HTTP clients.
type CredentialEntry struct {
	Config           CredentialConfig
	RoutedModel      string
	HTTPClient       *http.Client
	StreamHTTPClient *http.Client
}

// CredentialSnapshot provides a safe, masked diagnostic view of a credential's
// configuration, cooldown state, and selection counters.
type CredentialSnapshot struct {
	ID                 string               `json:"id"`
	MaskedAPIKey       string               `json:"masked_api_key"`
	ProxyURL           string               `json:"proxy_url,omitempty"`
	BaseURL            string               `json:"base_url,omitempty"`
	Weight             int                  `json:"weight"`
	Priority           int                  `json:"priority"`
	Prefix             string               `json:"prefix,omitempty"`
	ExcludedModels     []string             `json:"excluded_models,omitempty"`
	RPMLimit           int                  `json:"rpm_limit,omitempty"`
	TPMLimit           int                  `json:"tpm_limit,omitempty"`
	Enabled            bool                 `json:"enabled"`
	AccountCooledDown  bool                 `json:"account_cooled_down"`
	AccountCooldownEnd *time.Time           `json:"account_cooldown_end,omitempty"`
	ModelCooldowns     map[string]time.Time `json:"model_cooldowns,omitempty"`
	TotalSelections    int64                `json:"total_selections"`
	SuccessCount       int64                `json:"success_count"`
	FailureCount       int64                `json:"failure_count"`
}

type credCooldownState struct {
	until               time.Time
	consecutiveFailures int
	reason              string
}

type poolCredential struct {
	index            int
	config           CredentialConfig
	weight           int
	currentWeight    int // smooth weighted round-robin state
	httpClient       *http.Client
	streamHTTPClient *http.Client

	accountCooldown credCooldownState
	modelCooldowns  map[string]*credCooldownState

	totalSelections int64
	successCount    int64
	failureCount    int64
}

// CredentialPool is a concurrency-safe multi-account credential pool supporting
// fill-first, weighted (smooth WRR), and round-robin selection, model prefix &
// excluded_models filtering, model-scoped and account-level cooldowns, isolated
// per-credential HTTP clients (each with its own ProxyURL), and masked Snapshot().
type CredentialPool struct {
	mu       sync.Mutex
	strategy CredentialSelectionStrategy
	creds    []*poolCredential
	byID     map[string]*poolCredential
	rrCursor int
	now      func() time.Time
}

// NewCredentialPool validates configs, constructs isolated per-credential HTTP
// clients honoring each credential's ProxyURL, and returns a thread-safe pool.
func NewCredentialPool(configs []CredentialConfig, strategy CredentialSelectionStrategy) (*CredentialPool, error) {
	pool := &CredentialPool{
		strategy: normalizeCredentialStrategy(strategy),
		creds:    make([]*poolCredential, 0, len(configs)),
		byID:     make(map[string]*poolCredential, len(configs)),
		now:      time.Now,
	}

	for i, raw := range configs {
		cfg := raw.Clone()
		cfg.ID = strings.TrimSpace(cfg.ID)
		if cfg.ID == "" {
			cfg.ID = fmt.Sprintf("cred-%d", i)
		}
		if _, dup := pool.byID[cfg.ID]; dup {
			return nil, fmt.Errorf("duplicate credential id %q", cfg.ID)
		}

		weight := cfg.Weight
		if weight <= 0 {
			weight = 1
		}
		cfg.Weight = weight

		var (
			httpClient   *http.Client
			streamClient *http.Client
			err          error
		)
		if cfg.IsEnabled() || strings.TrimSpace(cfg.ProxyURL) != "" {
			httpClient, err = NewHTTPClientWithOptions(cfg.ProxyURL, cfg.Headers)
			if err != nil {
				return nil, fmt.Errorf("credential %q: %w", cfg.ID, err)
			}
			streamClient, err = NewStreamHTTPClientWithOptions(cfg.ProxyURL, cfg.Headers)
			if err != nil {
				return nil, fmt.Errorf("credential %q: %w", cfg.ID, err)
			}
		}

		pc := &poolCredential{
			index:            i,
			config:           cfg,
			weight:           weight,
			httpClient:       httpClient,
			streamHTTPClient: streamClient,
			modelCooldowns:   make(map[string]*credCooldownState),
		}
		pool.creds = append(pool.creds, pc)
		pool.byID[cfg.ID] = pc
	}

	return pool, nil
}

func (p *CredentialPool) currentTime() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}
	return time.Now()
}

// EnabledCount returns the number of enabled credentials in the pool without allocating a snapshot.
func (p *CredentialPool) EnabledCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	count := 0
	for _, c := range p.creds {
		if c.config.IsEnabled() {
			count++
		}
	}
	p.mu.Unlock()
	return count
}

// Select picks the next eligible credential for model using the pool's configured strategy.
func (p *CredentialPool) Select(model string) (*CredentialEntry, error) {
	if p == nil {
		return nil, ErrNoAvailableCredential
	}
	return p.SelectWithStrategy(model, p.strategy)
}

// SelectFast picks the next eligible credential for model using the pool's configured
// strategy without allocating a CredentialEntry or cloning CredentialConfig slices/maps,
// and also returns the total enabled credential count under the same lock acquisition.
func (p *CredentialPool) SelectFast(model string) (credID, apiKey string, httpClient, streamHTTPClient *http.Client, enabledCount int, err error) {
	if p == nil {
		return "", "", nil, nil, 0, ErrNoAvailableCredential
	}
	normStrategy := normalizeCredentialStrategy(p.strategy)
	normModel := strings.ToLower(strings.TrimSpace(model))

	p.mu.Lock()
	chosen, _, enabled, selErr := p.selectLocked(model, normModel, normStrategy)
	if selErr != nil {
		p.mu.Unlock()
		return "", "", nil, nil, enabled, selErr
	}
	credID = chosen.config.ID
	apiKey = chosen.config.APIKey
	httpClient = chosen.httpClient
	streamHTTPClient = chosen.streamHTTPClient
	p.mu.Unlock()
	return credID, apiKey, httpClient, streamHTTPClient, enabled, nil
}

// SelectWithStrategy picks the next eligible credential for model using an explicit
// selection strategy (fill_first, weighted, or round_robin).
func (p *CredentialPool) SelectWithStrategy(model string, strategy CredentialSelectionStrategy) (*CredentialEntry, error) {
	if p == nil {
		return nil, ErrNoAvailableCredential
	}
	normStrategy := normalizeCredentialStrategy(strategy)
	normModel := strings.ToLower(strings.TrimSpace(model))

	p.mu.Lock()
	defer p.mu.Unlock()

	chosen, routedModel, _, err := p.selectLocked(model, normModel, normStrategy)
	if err != nil {
		return nil, err
	}

	return &CredentialEntry{
		Config:           chosen.config.Clone(),
		RoutedModel:      routedModel,
		HTTPClient:       chosen.httpClient,
		StreamHTTPClient: chosen.streamHTTPClient,
	}, nil
}

func (p *CredentialPool) selectLocked(model, normModel string, normStrategy CredentialSelectionStrategy) (*poolCredential, string, int, error) {
	now := p.currentTime()

	type candidate struct {
		cred        *poolCredential
		routedModel string
	}

	var (
		matchedAny   bool
		enabledCount int
		eligibleBuf  [8]candidate
	)
	eligible := eligibleBuf[:0]

	for _, c := range p.creds {
		if !c.config.IsEnabled() {
			continue
		}
		enabledCount++
		routed, ok := c.config.MatchesModel(model)
		if !ok {
			continue
		}
		matchedAny = true

		if c.isCooledDownLocked(normModel, now) {
			continue
		}
		eligible = append(eligible, candidate{cred: c, routedModel: routed})
	}

	if len(eligible) == 0 {
		if matchedAny {
			return nil, "", enabledCount, ErrAllCredentialsCooledDown
		}
		return nil, "", enabledCount, ErrNoAvailableCredential
	}

	var chosen candidate
	switch normStrategy {
	case CredentialStrategyRoundRobin:
		idx := p.rrCursor % len(eligible)
		p.rrCursor = (p.rrCursor + 1) % max(len(eligible), 1)
		chosen = eligible[idx]

	case CredentialStrategyWeighted:
		// Smooth Weighted Round-Robin (Nginx SWRR) across eligible credentials.
		totalWeight := 0
		bestIdx := 0
		for i, cand := range eligible {
			totalWeight += cand.cred.weight
			cand.cred.currentWeight += cand.cred.weight
			if i == 0 || cand.cred.currentWeight > eligible[bestIdx].cred.currentWeight {
				bestIdx = i
			}
		}
		eligible[bestIdx].cred.currentWeight -= totalWeight
		chosen = eligible[bestIdx]

	default: // CredentialStrategyFillFirst
		bestIdx := 0
		for i := 1; i < len(eligible); i++ {
			if eligible[i].cred.config.Priority < eligible[bestIdx].cred.config.Priority ||
				(eligible[i].cred.config.Priority == eligible[bestIdx].cred.config.Priority &&
					eligible[i].cred.index < eligible[bestIdx].cred.index) {
				bestIdx = i
			}
		}
		chosen = eligible[bestIdx]
	}

	chosen.cred.totalSelections++
	return chosen.cred, chosen.routedModel, enabledCount, nil
}

func (c *poolCredential) isCooledDownLocked(normModel string, now time.Time) bool {
	if now.Before(c.accountCooldown.until) {
		return true
	}
	if normModel != "" {
		if mc, ok := c.modelCooldowns[normModel]; ok && mc != nil && now.Before(mc.until) {
			return true
		}
	}
	return false
}

// RecordModelCooldown places ONLY (credID, model) into cooldown so other models on
// the same credential remain eligible. If duration <= 0, exponential backoff starting
// at 15s (capped at 5m) is applied.
func (p *CredentialPool) RecordModelCooldown(credID, model string, duration time.Duration, reason string) {
	if p == nil {
		return
	}
	normModel := strings.ToLower(strings.TrimSpace(model))
	if normModel == "" {
		p.RecordAccountCooldown(credID, duration, reason)
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	c, ok := p.byID[credID]
	if !ok {
		return
	}
	now := p.currentTime()
	mc, exists := c.modelCooldowns[normModel]
	if !exists {
		mc = &credCooldownState{}
		c.modelCooldowns[normModel] = mc
	}
	mc.consecutiveFailures++
	applied := computeCredentialCooldown(mc.consecutiveFailures, duration)
	mc.until = now.Add(applied)
	mc.reason = reason
	c.failureCount++
}

// RecordAccountCooldown places the entire credential into cooldown across all models
// (e.g., on HTTP 401 unauthorized or 402 billing exhaustion).
func (p *CredentialPool) RecordAccountCooldown(credID string, duration time.Duration, reason string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	c, ok := p.byID[credID]
	if !ok {
		return
	}
	now := p.currentTime()
	c.accountCooldown.consecutiveFailures++
	applied := computeCredentialCooldown(c.accountCooldown.consecutiveFailures, duration)
	c.accountCooldown.until = now.Add(applied)
	c.accountCooldown.reason = reason
	c.failureCount++
}

// RecordSuccess clears any active model-scoped cooldown for (credID, model) and
// increments the credential's success counter.
func (p *CredentialPool) RecordSuccess(credID, model string) {
	if p == nil {
		return
	}
	normModel := strings.ToLower(strings.TrimSpace(model))

	p.mu.Lock()
	defer p.mu.Unlock()

	c, ok := p.byID[credID]
	if !ok {
		return
	}
	if normModel != "" {
		delete(c.modelCooldowns, normModel)
	}
	c.accountCooldown = credCooldownState{}
	c.successCount++
}

// IsCredentialAvailable reports whether credID is enabled and free of both account
// and model-scoped cooldowns for model.
func (p *CredentialPool) IsCredentialAvailable(credID, model string) (bool, time.Duration) {
	if p == nil {
		return false, 0
	}
	normModel := strings.ToLower(strings.TrimSpace(model))

	p.mu.Lock()
	defer p.mu.Unlock()

	c, ok := p.byID[credID]
	if !ok || !c.config.IsEnabled() {
		return false, 0
	}
	now := p.currentTime()
	var maxRem time.Duration
	if now.Before(c.accountCooldown.until) {
		if rem := c.accountCooldown.until.Sub(now); rem > maxRem {
			maxRem = rem
		}
	}
	if normModel != "" {
		if mc, exists := c.modelCooldowns[normModel]; exists && mc != nil && now.Before(mc.until) {
			if rem := mc.until.Sub(now); rem > maxRem {
				maxRem = rem
			}
		}
	}
	if maxRem > 0 {
		return false, maxRem
	}
	return true, 0
}

// HTTPClient returns the cached isolated *http.Client for credID.
func (p *CredentialPool) HTTPClient(credID string) (*http.Client, bool) {
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.byID[credID]
	if !ok || c.httpClient == nil {
		return nil, false
	}
	return c.httpClient, true
}

// StreamHTTPClient returns the cached isolated streaming *http.Client for credID.
func (p *CredentialPool) StreamHTTPClient(credID string) (*http.Client, bool) {
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.byID[credID]
	if !ok || c.streamHTTPClient == nil {
		return nil, false
	}
	return c.streamHTTPClient, true
}

// CloseIdleConnections closes idle TCP connections on all dedicated (proxied)
// credential transports without tearing down the process-wide SharedDefaultTransport.
func (p *CredentialPool) CloseIdleConnections() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.creds {
		if strings.TrimSpace(c.config.ProxyURL) == "" {
			continue
		}
		CloseIdleConnectionsIfDedicated(c.httpClient)
		CloseIdleConnectionsIfDedicated(c.streamHTTPClient)
	}
}

// Snapshot returns a thread-safe status snapshot of all credentials in the pool
// with API keys masked and proxy credentials redacted.
func (p *CredentialPool) Snapshot() []CredentialSnapshot {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.currentTime()
	out := make([]CredentialSnapshot, 0, len(p.creds))
	for _, c := range p.creds {
		snap := CredentialSnapshot{
			ID:              c.config.ID,
			MaskedAPIKey:    MaskCredentialKey(c.config.APIKey),
			ProxyURL:        RedactProxyURL(c.config.ProxyURL),
			BaseURL:         c.config.BaseURL,
			Weight:          c.weight,
			Priority:        c.config.Priority,
			Prefix:          c.config.Prefix,
			RPMLimit:        c.config.RPMLimit,
			TPMLimit:        c.config.TPMLimit,
			Enabled:         c.config.IsEnabled(),
			TotalSelections: c.totalSelections,
			SuccessCount:    c.successCount,
			FailureCount:    c.failureCount,
		}
		if len(c.config.ExcludedModels) > 0 {
			snap.ExcludedModels = make([]string, len(c.config.ExcludedModels))
			copy(snap.ExcludedModels, c.config.ExcludedModels)
		}
		if now.Before(c.accountCooldown.until) {
			snap.AccountCooledDown = true
			until := c.accountCooldown.until
			snap.AccountCooldownEnd = &until
		}
		for m, mc := range c.modelCooldowns {
			if mc != nil && now.Before(mc.until) {
				if snap.ModelCooldowns == nil {
					snap.ModelCooldowns = make(map[string]time.Time)
				}
				snap.ModelCooldowns[m] = mc.until
			}
		}
		out = append(out, snap)
	}
	return out
}

func computeCredentialCooldown(consecutiveFailures int, explicit time.Duration) time.Duration {
	if explicit > 0 {
		if explicit > MaxRetryAfter {
			return MaxRetryAfter
		}
		return explicit
	}
	exp := float64(consecutiveFailures - 1)
	if exp < 0 {
		exp = 0
	}
	raw := float64(defaultCredentialCooldownBase) * math.Pow(2.0, exp)
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw >= float64(defaultCredentialCooldownMax) {
		return defaultCredentialCooldownMax
	}
	return time.Duration(raw)
}

// matchGlob matches '*' wildcards iteratively in O(len(pattern)+len(text)) worst-case time.
func matchGlob(pattern, text string) bool {
	pi, ti := 0, 0
	starIdx := -1
	matchIdx := 0

	for ti < len(text) {
		if pi < len(pattern) && pattern[pi] == text[ti] {
			pi++
			ti++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
