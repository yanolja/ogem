package routing

import (
	"math"
	"time"
)

const (
	defaultWarmupStaleAfter      = 5 * time.Minute
	defaultWarmupExplorationRate = 0.05
)

// WarmupConfig configures cold-leg warmup exploration so latency and
// performance-based routing never permanently starve a recovered or unused leg.
type WarmupConfig struct {
	Enabled         bool          `yaml:"enabled" json:"enabled"`
	StaleAfter      time.Duration `yaml:"stale_after,omitempty" json:"stale_after,omitempty"`
	ExplorationRate float64       `yaml:"exploration_rate,omitempty" json:"exploration_rate,omitempty"`
}

func normalizeWarmupConfig(cfg *WarmupConfig) WarmupConfig {
	if cfg == nil {
		return WarmupConfig{
			StaleAfter:      defaultWarmupStaleAfter,
			ExplorationRate: defaultWarmupExplorationRate,
		}
	}
	out := *cfg
	if out.StaleAfter <= 0 {
		out.StaleAfter = defaultWarmupStaleAfter
	}
	if math.IsNaN(out.ExplorationRate) || math.IsInf(out.ExplorationRate, 0) || out.ExplorationRate <= 0 {
		out.ExplorationRate = defaultWarmupExplorationRate
	} else if out.ExplorationRate > 1.0 {
		out.ExplorationRate = 1.0
	}
	return out
}

func warmupExplorationInterval(rate float64) uint64 {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		rate = defaultWarmupExplorationRate
	}
	if rate >= 1.0 {
		return 1
	}
	interval := uint64(math.Round(1.0 / rate))
	if interval < 1 {
		return 1
	}
	return interval
}

// StaleEndpoints returns all healthy candidate endpoints whose recorded LastUsed
// timestamp is zero or at least Warmup.StaleAfter old (default 5m).
// Endpoints with an active open circuit breaker are excluded.
// Safe to call for background warmup probing without mutating router state or
// the caller's slice.
func (r *Router) StaleEndpoints(endpoints []*EndpointStatus) []*EndpointStatus {
	if r == nil || len(endpoints) == 0 {
		return nil
	}

	cfg := r.loadConfig()
	staleAfter := normalizeWarmupConfig(cfg.Warmup).StaleAfter
	now := time.Now()
	reg := r.circuitBreakers.Load()

	var stale []*EndpointStatus

	for _, ep := range endpoints {
		if ep == nil || ep.Endpoint == nil {
			continue
		}
		prov := ep.Endpoint.Provider()
		region := ep.Endpoint.Region()
		if reg != nil && !reg.CanAllow(prov, region) {
			continue
		}
		metrics, exists := r.lookupEndpointMetricsPair(prov, region)
		if !exists {
			stale = append(stale, ep)
			continue
		}

		if reg == nil {
			metrics.mutex.RLock()
			circuitState := metrics.CircuitState
			lastFailure := metrics.LastFailureTime
			metrics.mutex.RUnlock()
			if circuitState == CircuitOpen {
				if cfg.CircuitBreaker == nil || now.Sub(lastFailure) <= cfg.CircuitBreaker.Timeout {
					continue
				}
			}
		}

		lastUsed := metrics.loadLastUsed()
		if lastUsed.IsZero() || now.Sub(lastUsed) >= staleAfter {
			stale = append(stale, ep)
		}
	}

	return stale
}

// maybeSelectWarmupEndpoint checks whether any healthy alternative endpoint
// (other than primary) is stale and, on a deterministic 1/ExplorationRate
// cadence, selects one of the stale alternatives so its latency sample is refreshed.
func (r *Router) maybeSelectWarmupEndpoint(
	primary *EndpointStatus,
	available []*EndpointStatus,
	warmupCfg *WarmupConfig,
) (*EndpointStatus, bool) {
	if r == nil || primary == nil || len(available) < 2 || warmupCfg == nil || !warmupCfg.Enabled {
		return primary, false
	}

	norm := normalizeWarmupConfig(warmupCfg)
	primaryKey := endpointStatusKey(primary)
	now := time.Now()

	var staleAlternatives []*EndpointStatus

	for _, ep := range available {
		if ep == nil || ep.Endpoint == nil || ep == primary {
			continue
		}
		key := endpointStatusKey(ep)
		if key == "" || key == primaryKey {
			continue
		}
		metrics, exists := r.lookupEndpointMetricsPair(ep.Endpoint.Provider(), ep.Endpoint.Region())
		if !exists {
			staleAlternatives = append(staleAlternatives, ep)
			continue
		}
		lastUsed := metrics.loadLastUsed()
		if lastUsed.IsZero() || now.Sub(lastUsed) >= norm.StaleAfter {
			staleAlternatives = append(staleAlternatives, ep)
		}
	}

	if len(staleAlternatives) == 0 {
		return primary, false
	}

	interval := warmupExplorationInterval(norm.ExplorationRate)
	count := r.warmupCounter.Add(1)
	if count%interval != 0 {
		return primary, false
	}

	probeIdx := (count / interval) - 1
	return staleAlternatives[probeIdx%uint64(len(staleAlternatives))], true
}
