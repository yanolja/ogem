package routing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/goccy/go-json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/yanolja/ogem/state"
)

const (
	defaultSharedMetricsSyncInterval = 5 * time.Second
	defaultSharedMetricsTTL          = 5 * time.Minute

	sharedMetricsKeyPrefix    = "ogem:routing:metrics:"
	sharedMetricsIndexKey     = "ogem:routing:metrics:_index"
	maxSharedMetricsEndpoints = 256
	maxSharedMergeWeight      = 64
)

// SharedMetricsConfig configures periodic cross-pod synchronization of compact
// per-endpoint latency and health metrics via state.Manager (Valkey/Redis).
type SharedMetricsConfig struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	SyncInterval time.Duration `yaml:"sync_interval,omitempty" json:"sync_interval,omitempty"`
	TTL          time.Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
}

func normalizeSharedMetricsConfig(cfg *SharedMetricsConfig) SharedMetricsConfig {
	if cfg == nil {
		return SharedMetricsConfig{
			SyncInterval: defaultSharedMetricsSyncInterval,
			TTL:          defaultSharedMetricsTTL,
		}
	}
	out := *cfg
	if out.SyncInterval <= 0 {
		out.SyncInterval = defaultSharedMetricsSyncInterval
	}
	if out.TTL <= 0 {
		out.TTL = defaultSharedMetricsTTL
	}
	return out
}

// SharedEndpointMetrics is the compact, fixed-schema JSON payload (~170 bytes)
// stored at ogem:routing:metrics:<provider>/<region> with a bounded TTL.
type SharedEndpointMetrics struct {
	PodID        string    `json:"pod_id"`
	UpdatedAt    time.Time `json:"updated_at"`
	EMALatencyNS int64     `json:"ema_latency_ns"`
	P50NS        int64     `json:"p50_ns"`
	P95NS        int64     `json:"p95_ns"`
	SuccessRate  float64   `json:"success_rate"`
	SampleCount  int64     `json:"sample_count"`
}

type remoteMergeStamp struct {
	podID       string
	updatedAt   time.Time
	sampleCount int64
}

func generatePodID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("pod-%d", time.Now().UnixNano())
	}
	return "pod-" + hex.EncodeToString(b[:])
}

// PodID returns this router's unique pod identifier used for shared metrics sync.
func (r *Router) PodID() string {
	if r == nil {
		return ""
	}
	r.mutex.RLock()
	id := r.podID
	r.mutex.RUnlock()
	return id
}

// SetPodID overrides this router's pod identifier (useful for custom pod naming or tests).
func (r *Router) SetPodID(id string) {
	if r == nil {
		return
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return
	}
	r.mutex.Lock()
	r.podID = trimmed
	r.mutex.Unlock()
}

// SetStateManager wires an optional cross-pod state.Manager (e.g. Valkey/Redis
// or MemoryManager) into both shared latency metrics sync and session affinity.
func (r *Router) SetStateManager(sm state.Manager) {
	if r == nil {
		return
	}
	r.mutex.Lock()
	r.stateManager = sm
	affinity := r.affinityRouter
	r.mutex.Unlock()

	if affinity != nil {
		affinity.SetStateManager(sm)
	}
}

func (r *Router) getStateManager() state.Manager {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	sm := r.stateManager
	r.mutex.RUnlock()
	return sm
}

// StartSharedMetricsSync starts a background goroutine that periodically calls
// SyncSharedMetrics at SharedMetrics.SyncInterval until ctx is canceled or
// Router.Close is called. Safe to call multiple times (idempotent).
func (r *Router) StartSharedMetricsSync(ctx context.Context) {
	if r == nil {
		return
	}
	cfg := r.loadConfig()
	if cfg.SharedMetrics == nil || !cfg.SharedMetrics.Enabled {
		return
	}
	norm := normalizeSharedMetricsConfig(cfg.SharedMetrics)

	if ctx == nil {
		ctx = context.Background()
	}

	r.syncMu.Lock()
	if r.closed || r.syncCancel != nil {
		r.syncMu.Unlock()
		return
	}
	syncCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.syncCancel = cancel
	r.syncDone = done
	r.syncMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(norm.SyncInterval)
		defer ticker.Stop()

		for {
			select {
			case <-syncCtx.Done():
				return
			case <-ticker.C:
				if err := r.SyncSharedMetrics(syncCtx); err != nil && syncCtx.Err() == nil {
					r.logger.Debugw("Shared metrics sync tick failed", "error", err)
				}
			}
		}
	}()
}

// Close cleanly stops any running background shared-metrics sync loop.
// Safe to call multiple times or on a nil Router.
func (r *Router) Close() error {
	if r == nil {
		return nil
	}
	r.syncMu.Lock()
	r.closed = true
	cancel := r.syncCancel
	done := r.syncDone
	r.syncCancel = nil
	r.syncDone = nil
	r.syncMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	return nil
}

// SyncSharedMetrics performs one synchronous round of pulling remote pod
// metrics into local EWMA state and publishing dirty local endpoint metrics to
// state.Manager. It never holds router locks across state I/O and can be called
// directly in unit/E2E tests for deterministic synchronization without sleeps.
func (r *Router) SyncSharedMetrics(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cfg := r.loadConfig()
	if cfg.SharedMetrics == nil || !cfg.SharedMetrics.Enabled {
		return nil
	}
	norm := normalizeSharedMetricsConfig(cfg.SharedMetrics)

	sm := r.getStateManager()
	if sm == nil {
		return nil
	}

	// 1. Load remote endpoint index (bounded list of known provider/region keys).
	remoteIndex := make(map[string]struct{})
	if rawIdx, err := sm.LoadCache(ctx, sharedMetricsIndexKey); err != nil {
		r.logger.Debugw("Failed to load shared metrics index", "error", err)
	} else if len(rawIdx) > 0 {
		var keys []string
		if err := json.Unmarshal(rawIdx, &keys); err == nil {
			for _, k := range keys {
				k = strings.TrimSpace(k)
				if k != "" && len(remoteIndex) < maxSharedMetricsEndpoints {
					remoteIndex[k] = struct{}{}
				}
			}
		}
	}

	// 2. Gather union of local metrics keys, observed candidate keys, and remote index keys.
	keySet := make(map[string]struct{}, len(remoteIndex)+16)
	for k := range remoteIndex {
		keySet[k] = struct{}{}
	}
	r.mutex.RLock()
	podID := r.podID
	for k := range r.endpointMetrics {
		keySet[k] = struct{}{}
	}
	for k := range r.knownEndpoints {
		keySet[k] = struct{}{}
	}
	r.mutex.RUnlock()

	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) > maxSharedMetricsEndpoints {
		keys = keys[:maxSharedMetricsEndpoints]
	}

	// 3. Pull and merge remote samples from other pods (all I/O outside locks).
	for _, endpointKey := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := sm.LoadCache(ctx, sharedMetricsKeyPrefix+endpointKey)
		if err != nil {
			r.logger.Debugw("Failed to load shared endpoint metrics", "endpoint", endpointKey, "error", err)
			continue
		}
		if len(raw) == 0 {
			continue
		}
		var remote SharedEndpointMetrics
		if err := json.Unmarshal(raw, &remote); err != nil {
			continue
		}
		if !isValidSharedMetrics(remote) || remote.PodID == podID {
			continue
		}
		r.mergeRemoteEndpointMetrics(endpointKey, remote)
	}

	// 4. Snapshot dirty local endpoints (only endpoints with new local samples since last publish)
	// so passive reader pods never echo remote values back under a new pod ID.
	type publishItem struct {
		key      string
		payload  SharedEndpointMetrics
		metrics  *EndpointMetrics
		samples  int64
		sentTime time.Time
	}

	now := time.Now().UTC()
	var toPublish []publishItem

	r.mutex.RLock()
	for endpointKey, m := range r.endpointMetrics {
		totalReqs := m.loadTotalRequests()
		m.mutex.RLock()
		lastPubReqs := m.lastPublishedRequests
		lastPubAt := m.lastPublishedAt
		m.mutex.RUnlock()
		if totalReqs > 0 && totalReqs > lastPubReqs {
			ema := m.loadRecentLatency()
			if ema <= 0 {
				ema = m.loadAverageLatency()
			}
			sr := m.loadRecentSuccessRate()
			if !m.hasRecentStats.Load() && totalReqs > 0 {
				sr = float64(m.loadSuccessfulRequests()) / float64(totalReqs)
			}
			ts := now
			if !lastPubAt.IsZero() && !ts.After(lastPubAt) {
				ts = lastPubAt.Add(time.Nanosecond)
			}
			p50 := m.percentileLatency(0.50)
			p95 := m.percentileLatency(0.95)
			toPublish = append(toPublish, publishItem{
				key: endpointKey,
				payload: SharedEndpointMetrics{
					PodID:        podID,
					UpdatedAt:    ts,
					EMALatencyNS: ema.Nanoseconds(),
					P50NS:        p50.Nanoseconds(),
					P95NS:        p95.Nanoseconds(),
					SuccessRate:  clampUnitFloat(sr),
					SampleCount:  totalReqs,
				},
				metrics:  m,
				samples:  totalReqs,
				sentTime: ts,
			})
		}
	}
	r.mutex.RUnlock()

	indexDirty := false
	for _, item := range toPublish {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(item.payload)
		if err != nil {
			continue
		}
		if err := sm.SaveCache(ctx, sharedMetricsKeyPrefix+item.key, data, norm.TTL); err != nil {
			r.logger.Debugw("Failed to publish shared endpoint metrics", "endpoint", item.key, "error", err)
			continue
		}
		item.metrics.mutex.Lock()
		if item.samples > item.metrics.lastPublishedRequests {
			item.metrics.lastPublishedRequests = item.samples
			item.metrics.lastPublishedAt = item.sentTime
		}
		item.metrics.mutex.Unlock()

		if _, exists := remoteIndex[item.key]; !exists {
			remoteIndex[item.key] = struct{}{}
			indexDirty = true
		}
	}

	// 5. Update bounded shared endpoint index if new endpoints were published.
	if indexDirty {
		idxKeys := make([]string, 0, len(remoteIndex))
		for k := range remoteIndex {
			idxKeys = append(idxKeys, k)
		}
		slices.Sort(idxKeys)
		if len(idxKeys) > maxSharedMetricsEndpoints {
			idxKeys = idxKeys[:maxSharedMetricsEndpoints]
		}
		if data, err := json.Marshal(idxKeys); err == nil {
			if err := sm.SaveCache(ctx, sharedMetricsIndexKey, data, norm.TTL); err != nil {
				r.logger.Debugw("Failed to update shared metrics index", "error", err)
			}
		}
	}

	return nil
}

func isValidSharedMetrics(m SharedEndpointMetrics) bool {
	if strings.TrimSpace(m.PodID) == "" || m.SampleCount <= 0 {
		return false
	}
	if m.EMALatencyNS < 0 || m.P50NS < 0 || m.P95NS < 0 {
		return false
	}
	if math.IsNaN(m.SuccessRate) || math.IsInf(m.SuccessRate, 0) || m.SuccessRate < 0 || m.SuccessRate > 1 {
		return false
	}
	return true
}

func clampUnitFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func (r *Router) mergeRemoteEndpointMetrics(endpointKey string, remote SharedEndpointMetrics) {
	r.mutex.Lock()
	if r.lastMergedRemote == nil {
		r.lastMergedRemote = make(map[string]remoteMergeStamp)
	}
	if prev, ok := r.lastMergedRemote[endpointKey]; ok &&
		prev.podID == remote.PodID &&
		prev.updatedAt.Equal(remote.UpdatedAt) &&
		prev.sampleCount == remote.SampleCount {
		r.mutex.Unlock()
		return
	}

	metrics, exists := r.endpointMetrics[endpointKey]
	if !exists {
		metrics = &EndpointMetrics{
			CircuitState: CircuitClosed,
		}
		r.endpointMetrics[endpointKey] = metrics
		if slash := strings.IndexByte(endpointKey, '/'); slash >= 0 {
			rk := routerEndpointKey{
				provider: endpointKey[:slash],
				region:   endpointKey[slash+1:],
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
		}
	}
	r.lastMergedRemote[endpointKey] = remoteMergeStamp{
		podID:       remote.PodID,
		updatedAt:   remote.UpdatedAt,
		sampleCount: remote.SampleCount,
	}
	r.mutex.Unlock()

	remoteEMA := time.Duration(remote.EMALatencyNS)
	remoteP50 := time.Duration(remote.P50NS)
	remoteP95 := time.Duration(remote.P95NS)
	remoteSR := clampUnitFloat(remote.SuccessRate)

	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()

	localSamples := metrics.loadTotalRequests() + metrics.sharedSamples
	wLocal := float64(min(localSamples, maxSharedMergeWeight))
	wRemote := float64(min(remote.SampleCount, maxSharedMergeWeight))

	if wLocal <= 0 {
		if remoteEMA > 0 {
			metrics.recentLatencyNS.Store(int64(remoteEMA))
			metrics.avgLatencyNS.Store(int64(remoteEMA))
		}
		metrics.recentSuccessRateBits.Store(math.Float64bits(remoteSR))
		metrics.hasRecentStats.Store(true)
		if remoteP50 > 0 {
			metrics.sharedP50 = remoteP50
		}
		if remoteP95 > 0 {
			metrics.sharedP95 = remoteP95
		}
	} else {
		alpha := wRemote / (wLocal + wRemote)
		if remoteEMA > 0 {
			baseRecent := metrics.loadRecentLatency()
			if baseRecent <= 0 {
				baseRecent = metrics.loadAverageLatency()
			}
			if baseRecent <= 0 {
				metrics.recentLatencyNS.Store(int64(remoteEMA))
				metrics.avgLatencyNS.Store(int64(remoteEMA))
			} else {
				mergedRecent := time.Duration(float64(baseRecent)*(1-alpha) + float64(remoteEMA)*alpha)
				metrics.recentLatencyNS.Store(int64(mergedRecent))
				curAvg := metrics.loadAverageLatency()
				if curAvg <= 0 {
					metrics.avgLatencyNS.Store(int64(remoteEMA))
				} else {
					mergedAvg := time.Duration(float64(curAvg)*(1-alpha) + float64(remoteEMA)*alpha)
					metrics.avgLatencyNS.Store(int64(mergedAvg))
				}
			}
		}
		mergedSR := clampUnitFloat(metrics.loadRecentSuccessRate()*(1-alpha) + remoteSR*alpha)
		metrics.recentSuccessRateBits.Store(math.Float64bits(mergedSR))
		metrics.hasRecentStats.Store(true)
		if remoteP50 > 0 {
			if metrics.sharedP50 <= 0 {
				metrics.sharedP50 = remoteP50
			} else {
				metrics.sharedP50 = time.Duration(float64(metrics.sharedP50)*(1-alpha) + float64(remoteP50)*alpha)
			}
		}
		if remoteP95 > 0 {
			if metrics.sharedP95 <= 0 {
				metrics.sharedP95 = remoteP95
			} else {
				metrics.sharedP95 = time.Duration(float64(metrics.sharedP95)*(1-alpha) + float64(remoteP95)*alpha)
			}
		}
	}

	metrics.sharedSamples = min(metrics.sharedSamples+remote.SampleCount, maxSharedMergeWeight)
}

func (r *Router) trackKnownEndpoints(endpoints []*EndpointStatus) {
	if len(endpoints) == 0 {
		return
	}
	var missing []string
	r.mutex.RLock()
	for _, ep := range endpoints {
		key := endpointStatusKey(ep)
		if key == "" {
			continue
		}
		if _, ok := r.knownEndpoints[key]; !ok {
			missing = append(missing, key)
		}
	}
	r.mutex.RUnlock()

	if len(missing) == 0 {
		return
	}
	r.mutex.Lock()
	if r.knownEndpoints == nil {
		r.knownEndpoints = make(map[string]struct{}, len(missing))
	}
	for _, key := range missing {
		if len(r.knownEndpoints) >= maxSharedMetricsEndpoints {
			break
		}
		r.knownEndpoints[key] = struct{}{}
	}
	r.mutex.Unlock()
}
