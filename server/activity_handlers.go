package server

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/store"
)

const (
	defaultActivityRingCapacity = 500
	defaultActivityQueryLimit   = 50
	maxActivityQueryLimit       = 200
	maxActivityErrorLen         = 120
)

// ActivityRecord captures sanitized, non-sensitive telemetry for a single inference request.
// It never stores prompts, responses, headers, or credentials.
type ActivityRecord struct {
	ID              string    `json:"id"`
	Timestamp       time.Time `json:"timestamp"`
	OwnerScope      string    `json:"owner_scope"`
	Endpoint        string    `json:"endpoint"`
	Model           string    `json:"model"`
	RequestedModel  string    `json:"requested_model,omitempty"`
	Provider        string    `json:"provider"`
	Region          string    `json:"region,omitempty"`
	StatusCode      int       `json:"status_code"`
	LatencyMS       int64     `json:"latency_ms"`
	OverheadUS      int64     `json:"overhead_us"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CachedTokens    int64     `json:"cached_tokens"`
	ReasoningTokens int64     `json:"reasoning_tokens"`
	TotalTokens     int64     `json:"total_tokens"`
	CostUSD         float64   `json:"cost_usd"`
	CacheStatus     string    `json:"cache_status"`
	Stream          bool      `json:"stream"`
	Hedged          bool      `json:"hedged"`
	Error           string    `json:"error,omitempty"`
}

// ActivitySummary aggregates inference totals across matching activity records.
type ActivitySummary struct {
	TotalRequests   int64   `json:"total_requests"`
	SuccessRequests int64   `json:"success_requests"`
	ErrorRequests   int64   `json:"error_requests"`
	TotalTokens     int64   `json:"total_tokens"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CachedTokens    int64   `json:"cached_tokens"`
	TotalCostUSD    float64 `json:"total_cost_usd"`
	AvgLatencyMS    float64 `json:"avg_latency_ms"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
}

// ModelActivityRanking ranks observed models by token volume and request count.
type ModelActivityRanking struct {
	Model        string  `json:"model"`
	Provider     string  `json:"provider"`
	Requests     int64   `json:"requests"`
	TotalTokens  int64   `json:"total_tokens"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
}

// ProviderActivityStats aggregates per-provider volume, latency, cost, and error rate.
type ProviderActivityStats struct {
	Provider     string  `json:"provider"`
	Requests     int64   `json:"requests"`
	TotalTokens  int64   `json:"total_tokens"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
	ErrorRate    float64 `json:"error_rate"`
}

// ActivityResponse is the JSON payload returned by GET /v1/activity.
type ActivityResponse struct {
	Summary    ActivitySummary         `json:"summary"`
	ByModel    []ModelActivityRanking  `json:"by_model"`
	ByProvider []ProviderActivityStats `json:"by_provider"`
	Recent     []ActivityRecord        `json:"recent"`
}

// GatewayHealthResponse is the non-sensitive live status payload returned by GET /v1/gateway/health.
type GatewayHealthResponse struct {
	Status              string                             `json:"status"`
	Uptime              string                             `json:"uptime"`
	RoutingStrategy     string                             `json:"routing_strategy"`
	ConfiguredEndpoints int                                `json:"configured_endpoints"`
	RoutableEndpoints   int                                `json:"routable_endpoints"`
	ActiveProviders     []string                           `json:"active_providers"`
	RegionsByProvider   map[string][]string                `json:"regions_by_provider"`
	CircuitBreakers     map[string]routing.CircuitSnapshot `json:"circuit_breakers"`
	HedgingEnabled      bool                               `json:"hedging_enabled"`
	CacheEnabled        bool                               `json:"cache_enabled"`
	MetricsEnabled      bool                               `json:"metrics_enabled"`
}

const (
	activityShardCount = 32
	activityShardInit  = 64
)

type activityEntry struct {
	rec      ActivityRecord
	zeroSeq  uint64 // populated only when rec.Timestamp.IsZero()
	localSeq uint64
}

type activityShard struct {
	mu      sync.RWMutex
	entries []activityEntry
	head    int
	count   int
	seq     uint64
	_       [64]byte // cache-line isolation between adjacent shards
}

type activityShardToken struct {
	idx uint32
}

var (
	activityShardNext   atomic.Uint32
	activityShardTokens = [activityShardCount]activityShardToken{
		{idx: 0}, {idx: 1}, {idx: 2}, {idx: 3}, {idx: 4}, {idx: 5}, {idx: 6}, {idx: 7},
		{idx: 8}, {idx: 9}, {idx: 10}, {idx: 11}, {idx: 12}, {idx: 13}, {idx: 14}, {idx: 15},
		{idx: 16}, {idx: 17}, {idx: 18}, {idx: 19}, {idx: 20}, {idx: 21}, {idx: 22}, {idx: 23},
		{idx: 24}, {idx: 25}, {idx: 26}, {idx: 27}, {idx: 28}, {idx: 29}, {idx: 30}, {idx: 31},
	}
	activityShardPool = sync.Pool{
		New: func() any {
			idx := (activityShardNext.Add(1) - 1) & (activityShardCount - 1)
			return &activityShardTokens[idx]
		},
	}
)

// activityRing is a bounded, thread-safe circular buffer of sanitized ActivityRecord entries.
// When capacity >= activityShardCount, writes stripe across 32 cache-line-padded sub-rings
// via a static zero-alloc token pool to eliminate multi-core lock contention.
type activityRing struct {
	cap       int
	sharded   bool
	zeroTSSeq atomic.Uint64
	_         [40]byte
	shards    [activityShardCount]activityShard
}

func newActivityRing(capacity int) *activityRing {
	if capacity <= 0 {
		capacity = defaultActivityRingCapacity
	}
	r := &activityRing{
		cap:     capacity,
		sharded: capacity >= activityShardCount,
	}
	if !r.sharded {
		r.shards[0].entries = make([]activityEntry, capacity)
	}
	return r
}

func (r *activityRing) Add(rec ActivityRecord) {
	if r == nil || r.cap <= 0 {
		return
	}

	var zeroSeq uint64
	if r.sharded && rec.Timestamp.IsZero() {
		zeroSeq = r.zeroTSSeq.Add(1)
	}

	var shard *activityShard
	var tok *activityShardToken
	if r.sharded {
		tok, _ = activityShardPool.Get().(*activityShardToken)
		if tok == nil {
			tok = &activityShardTokens[0]
		}
		shard = &r.shards[tok.idx]
	} else {
		shard = &r.shards[0]
	}

	shard.mu.Lock()
	shard.seq++
	entry := activityEntry{
		rec:      rec,
		zeroSeq:  zeroSeq,
		localSeq: shard.seq,
	}
	if len(shard.entries) == 0 {
		shard.entries = make([]activityEntry, min(r.cap, activityShardInit))
	} else if shard.count == len(shard.entries) && len(shard.entries) < r.cap {
		nextCap := min(len(shard.entries)*4, r.cap)
		grown := make([]activityEntry, nextCap)
		oldest := shard.head
		n1 := copy(grown, shard.entries[oldest:])
		copy(grown[n1:], shard.entries[:oldest])
		shard.entries = grown
		shard.head = shard.count
	}
	shard.entries[shard.head] = entry
	shard.head++
	if shard.head == len(shard.entries) {
		shard.head = 0
	}
	if shard.count < len(shard.entries) {
		shard.count++
	}
	shard.mu.Unlock()

	if tok != nil {
		activityShardPool.Put(tok)
	}
}

// SnapshotNewestFirst returns a copy of all retained records ordered newest-first.
func (r *activityRing) SnapshotNewestFirst() []ActivityRecord {
	if r == nil || r.cap <= 0 {
		return nil
	}
	if !r.sharded {
		shard := &r.shards[0]
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		if shard.count == 0 {
			return nil
		}
		out := make([]ActivityRecord, shard.count)
		ringLen := len(shard.entries)
		for i := 0; i < shard.count; i++ {
			idx := shard.head - 1 - i
			if idx < 0 {
				idx += ringLen
			}
			out[i] = shard.entries[idx].rec
		}
		return out
	}

	var all []activityEntry
	for sIdx := 0; sIdx < activityShardCount; sIdx++ {
		shard := &r.shards[sIdx]
		shard.mu.RLock()
		if shard.count > 0 {
			ringLen := len(shard.entries)
			if all == nil {
				all = make([]activityEntry, 0, min(r.cap*2, shard.count*4))
			}
			for i := 0; i < shard.count; i++ {
				idx := shard.head - 1 - i
				if idx < 0 {
					idx += ringLen
				}
				all = append(all, shard.entries[idx])
			}
		}
		shard.mu.RUnlock()
	}
	if len(all) == 0 {
		return nil
	}

	sort.Slice(all, func(i, j int) bool {
		ti, tj := all[i].rec.Timestamp, all[j].rec.Timestamp
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		if all[i].zeroSeq != all[j].zeroSeq {
			return all[i].zeroSeq > all[j].zeroSeq
		}
		return all[i].localSeq > all[j].localSeq
	})

	n := min(len(all), r.cap)
	out := make([]ActivityRecord, n)
	for i := 0; i < n; i++ {
		out[i] = all[i].rec
	}
	return out
}

func (s *ModelProxy) getActivityRing() *activityRing {
	if s == nil {
		return nil
	}
	s.activityOnce.Do(func() {
		if s.activity == nil {
			s.activity = newActivityRing(defaultActivityRingCapacity)
		}
	})
	return s.activity
}

var activityErrReplacer = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")

func sanitizeActivityError(errMsg string) string {
	if errMsg == "" {
		return ""
	}
	cleaned := strings.TrimSpace(activityErrReplacer.Replace(errMsg))
	if cleaned == "" {
		return ""
	}
	runes := []rune(cleaned)
	if len(runes) > maxActivityErrorLen {
		return string(runes[:maxActivityErrorLen])
	}
	return cleaned
}

func ownerScopeFromContext(ctx context.Context) string {
	id := auth.IdentityFromContext(ctx)
	if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil && vk.ID != "" {
		return vk.ID
	}
	if projectID := callerProjectIDFromContext(ctx); projectID != "" {
		return auth.CallerScope(projectID)
	}
	if id.IsMaster() {
		return "master"
	}
	return "anonymous"
}

func callerAttributionFromContext(ctx context.Context) (orgID, teamID, userID, keyID, keyName string) {
	id := auth.IdentityFromContext(ctx)
	if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
		keyID = vk.ID
		keyName = vk.Name
		orgID = vk.OrgID
		teamID = vk.TeamID
		userID = vk.UserID
		if vk.Metadata != nil {
			if orgID == "" {
				orgID = strings.TrimSpace(vk.Metadata["org_id"])
				if orgID == "" {
					orgID = strings.TrimSpace(vk.Metadata[auth.MetaExternalOrg])
				}
			}
			if teamID == "" {
				teamID = strings.TrimSpace(vk.Metadata["team_id"])
				if teamID == "" {
					teamID = strings.TrimSpace(vk.Metadata["tenant_id"])
				}
			}
			if userID == "" {
				userID = strings.TrimSpace(vk.Metadata["user_id"])
				if userID == "" {
					userID = strings.TrimSpace(vk.Metadata["oidc_sub"])
				}
				if userID == "" {
					userID = strings.TrimSpace(vk.Metadata[auth.MetaExternalUser])
				}
			}
		}
		return orgID, teamID, userID, keyID, keyName
	}
	if id.IsMaster() {
		keyID = "master"
		keyName = "master"
	}
	return orgID, teamID, userID, keyID, keyName
}

func (s *ModelProxy) recordActivityOutcome(
	ctx context.Context,
	endpointPath string,
	statusCode int,
	meta executionMeta,
	errMsg string,
) {
	ring := s.getActivityRing()
	if ring == nil {
		return
	}

	now := time.Now().UTC()
	id := meta.ResponseID
	if id == "" {
		id = RequestIDFromContext(ctx)
	}
	reqID := RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = id
	}
	reqModel := meta.RequestedModel
	if reqModel == "" {
		reqModel = requestedModelFromContext(ctx)
	}
	overheadUS := (meta.TotalLatency - meta.UpstreamLatency).Microseconds()
	if overheadUS < 0 {
		overheadUS = 0
	}
	cacheDisp := string(meta.Cache)
	if cacheDisp == "" {
		cacheDisp = string(cacheStatusBypass)
	}
	costUSD := meta.CostUSD
	if math.IsNaN(costUSD) || math.IsInf(costUSD, 0) || costUSD < 0 {
		costUSD = 0
	}
	latencyMS := max(meta.TotalLatency.Milliseconds(), 0)
	inputTokens := max(meta.InputTokens, 0)
	outputTokens := max(meta.OutputTokens, 0)
	cachedTokens := max(meta.CachedTokens, 0)
	reasoningTokens := max(meta.ReasoningTokens, 0)
	totalTokens := max(meta.TotalTokens, 0)
	sanitizedErr := sanitizeActivityError(errMsg)
	isStream := meta.Stream || meta.Streamed
	cacheHit := meta.Cache == cacheStatusHit
	ownerScope := ownerScopeFromContext(ctx)

	ring.Add(ActivityRecord{
		ID:              id,
		Timestamp:       now,
		OwnerScope:      ownerScope,
		Endpoint:        endpointPath,
		Model:           meta.Model,
		RequestedModel:  reqModel,
		Provider:        meta.Provider,
		Region:          meta.Region,
		StatusCode:      statusCode,
		LatencyMS:       latencyMS,
		OverheadUS:      overheadUS,
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		CachedTokens:    cachedTokens,
		ReasoningTokens: reasoningTokens,
		TotalTokens:     totalTokens,
		CostUSD:         costUSD,
		CacheStatus:     cacheDisp,
		Stream:          isStream,
		Hedged:          meta.Hedged,
		Error:           sanitizedErr,
	})

	orgID, teamID, userID, keyID, keyName := callerAttributionFromContext(ctx)
	if s.SQLStore() != nil {
		spendRec := &store.SpendLog{
			ID:               id,
			RequestID:        reqID,
			Timestamp:        now,
			OrgID:            orgID,
			TeamID:           teamID,
			UserID:           userID,
			KeyID:            keyID,
			KeyName:          keyName,
			Provider:         meta.Provider,
			Region:           meta.Region,
			Model:            meta.Model,
			RequestedModel:   reqModel,
			Endpoint:         endpointPath,
			StatusCode:       statusCode,
			LatencyMs:        latencyMS,
			PromptTokens:     inputTokens,
			CompletionTokens: outputTokens,
			TotalTokens:      totalTokens,
			CachedTokens:     cachedTokens,
			CostUSD:          costUSD,
			CacheHit:         cacheHit,
			Stream:           isStream,
			ErrorMsg:         sanitizedErr,
			Metadata: map[string]string{
				"owner_scope": ownerScope,
			},
		}
		s.enqueueSpendLog(spendRec)
	}

	if mon := s.getMonitor(); mon != nil {
		mon.ExportRecord(monitoring.ExportRecord{
			ID:               id,
			RequestID:        reqID,
			Timestamp:        now,
			OrgID:            orgID,
			TeamID:           teamID,
			UserID:           userID,
			KeyID:            keyID,
			KeyName:          keyName,
			Provider:         meta.Provider,
			Region:           meta.Region,
			Model:            meta.Model,
			RequestedModel:   reqModel,
			Endpoint:         endpointPath,
			Method:           http.MethodPost,
			StatusCode:       statusCode,
			LatencyMs:        latencyMS,
			PromptTokens:     inputTokens,
			CompletionTokens: outputTokens,
			TotalTokens:      totalTokens,
			CachedTokens:     cachedTokens,
			CostUSD:          costUSD,
			CacheHit:         cacheHit,
			Stream:           isStream,
			ErrorMsg:         sanitizedErr,
		})
	}
}

// HandleGetActivity implements GET /v1/activity (and /api/v1/activity) returning
// caller-scoped live inference telemetry, model rankings, provider rollups, and recent calls.
func (s *ModelProxy) HandleGetActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	q := r.URL.Query()
	limit := defaultActivityQueryLimit
	if limitParam := strings.TrimSpace(q.Get("limit")); limitParam != "" {
		parsed, err := strconv.Atoi(limitParam)
		if err != nil || parsed <= 0 {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "Parameter 'limit' must be a positive integer")
			return
		}
		if parsed > maxActivityQueryLimit {
			parsed = maxActivityQueryLimit
		}
		limit = parsed
	}
	modelFilter := strings.TrimSpace(q.Get("model"))
	providerFilter := strings.TrimSpace(q.Get("provider"))

	id := auth.IdentityFromContext(r.Context())
	var scopeFilter string
	switch id.Role() {
	case auth.RoleMaster:
		scopeFilter = ""
	case auth.RoleVirtualKey:
		vk, ok := id.VirtualKeyReadOnly()
		if !ok || vk == nil || vk.ID == "" {
			protocol.WriteOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Unauthorized")
			return
		}
		scopeFilter = vk.ID
	default:
		scopeFilter = "anonymous"
	}

	records := s.getActivityRing().SnapshotNewestFirst()

	if sqlSt := s.SQLStore(); sqlSt != nil {
		filter := store.SpendFilter{
			Provider: providerFilter,
			Model:    modelFilter,
			Limit:    max(limit, defaultActivityRingCapacity),
		}
		if scopeFilter != "" && scopeFilter != "anonymous" && !strings.HasPrefix(scopeFilter, "caller:") {
			filter.KeyID = scopeFilter
		}
		if dbLogs, _, err := sqlSt.QuerySpendLogs(r.Context(), filter); err == nil && len(dbLogs) > 0 {
			seenIDs := make(map[string]struct{}, len(records))
			for _, rec := range records {
				if rec.ID != "" {
					seenIDs[rec.ID] = struct{}{}
				}
			}
			for _, sl := range dbLogs {
				if sl == nil {
					continue
				}
				recID := sl.ID
				if recID == "" {
					recID = sl.RequestID
				}
				if recID != "" {
					if _, dup := seenIDs[recID]; dup {
						continue
					}
					seenIDs[recID] = struct{}{}
				}
				scope := ""
				if sl.Metadata != nil {
					scope = sl.Metadata["owner_scope"]
				}
				if scope == "" {
					if sl.KeyID != "" {
						scope = sl.KeyID
					} else {
						scope = "anonymous"
					}
				}
				cacheDisp := string(cacheStatusBypass)
				if sl.CacheHit {
					cacheDisp = string(cacheStatusHit)
				}
				records = append(records, ActivityRecord{
					ID:             recID,
					Timestamp:      sl.Timestamp,
					OwnerScope:     scope,
					Endpoint:       sl.Endpoint,
					Model:          sl.Model,
					RequestedModel: sl.RequestedModel,
					Provider:       sl.Provider,
					Region:         sl.Region,
					StatusCode:     sl.StatusCode,
					LatencyMS:      sl.LatencyMs,
					InputTokens:    sl.PromptTokens,
					OutputTokens:   sl.CompletionTokens,
					CachedTokens:   sl.CachedTokens,
					TotalTokens:    sl.TotalTokens,
					CostUSD:        sl.CostUSD,
					CacheStatus:    cacheDisp,
					Stream:         sl.Stream,
					Error:          sl.ErrorMsg,
				})
			}
			sort.SliceStable(records, func(i, j int) bool {
				return records[i].Timestamp.After(records[j].Timestamp)
			})
		}
	}

	type modelAgg struct {
		model        string
		provider     string
		requests     int64
		totalTokens  int64
		totalCostUSD float64
		latencySumMS int64
	}
	type providerAgg struct {
		provider     string
		requests     int64
		errorCount   int64
		totalTokens  int64
		totalCostUSD float64
		latencySumMS int64
	}

	var (
		summary      ActivitySummary
		latencySumMS int64
		cacheHits    int64
		modelMap     = make(map[string]*modelAgg)
		providerMap  = make(map[string]*providerAgg)
		recent       = make([]ActivityRecord, 0, min(len(records), limit))
	)

	for _, rec := range records {
		if scopeFilter != "" && rec.OwnerScope != scopeFilter {
			continue
		}
		if modelFilter != "" && !strings.EqualFold(rec.Model, modelFilter) && !strings.EqualFold(rec.RequestedModel, modelFilter) {
			continue
		}
		if providerFilter != "" && !strings.EqualFold(rec.Provider, providerFilter) {
			continue
		}

		summary.TotalRequests++
		if rec.StatusCode >= http.StatusBadRequest {
			summary.ErrorRequests++
		} else if rec.StatusCode > 0 {
			summary.SuccessRequests++
		}
		summary.TotalTokens += rec.TotalTokens
		summary.InputTokens += rec.InputTokens
		summary.OutputTokens += rec.OutputTokens
		summary.CachedTokens += rec.CachedTokens
		summary.TotalCostUSD += rec.CostUSD
		latencySumMS += rec.LatencyMS
		if rec.CacheStatus == string(cacheStatusHit) {
			cacheHits++
		}

		if rec.Model != "" {
			mk := rec.Model + "\x00" + rec.Provider
			ma, ok := modelMap[mk]
			if !ok {
				ma = &modelAgg{model: rec.Model, provider: rec.Provider}
				modelMap[mk] = ma
			}
			ma.requests++
			ma.totalTokens += rec.TotalTokens
			ma.totalCostUSD += rec.CostUSD
			ma.latencySumMS += rec.LatencyMS
		}

		if rec.Provider != "" {
			pa, ok := providerMap[rec.Provider]
			if !ok {
				pa = &providerAgg{provider: rec.Provider}
				providerMap[rec.Provider] = pa
			}
			pa.requests++
			if rec.StatusCode >= http.StatusBadRequest {
				pa.errorCount++
			}
			pa.totalTokens += rec.TotalTokens
			pa.totalCostUSD += rec.CostUSD
			pa.latencySumMS += rec.LatencyMS
		}

		if len(recent) < limit {
			recent = append(recent, rec)
		}
	}

	if summary.TotalRequests > 0 {
		summary.AvgLatencyMS = float64(latencySumMS) / float64(summary.TotalRequests)
		summary.CacheHitRate = float64(cacheHits) / float64(summary.TotalRequests)
	}

	byModel := make([]ModelActivityRanking, 0, len(modelMap))
	for _, ma := range modelMap {
		avgLat := 0.0
		if ma.requests > 0 {
			avgLat = float64(ma.latencySumMS) / float64(ma.requests)
		}
		byModel = append(byModel, ModelActivityRanking{
			Model:        ma.model,
			Provider:     ma.provider,
			Requests:     ma.requests,
			TotalTokens:  ma.totalTokens,
			TotalCostUSD: ma.totalCostUSD,
			AvgLatencyMS: avgLat,
		})
	}
	sort.Slice(byModel, func(i, j int) bool {
		if byModel[i].TotalTokens != byModel[j].TotalTokens {
			return byModel[i].TotalTokens > byModel[j].TotalTokens
		}
		if byModel[i].Requests != byModel[j].Requests {
			return byModel[i].Requests > byModel[j].Requests
		}
		if byModel[i].Model != byModel[j].Model {
			return byModel[i].Model < byModel[j].Model
		}
		return byModel[i].Provider < byModel[j].Provider
	})

	byProvider := make([]ProviderActivityStats, 0, len(providerMap))
	for _, pa := range providerMap {
		avgLat := 0.0
		errRate := 0.0
		if pa.requests > 0 {
			avgLat = float64(pa.latencySumMS) / float64(pa.requests)
			errRate = float64(pa.errorCount) / float64(pa.requests)
		}
		byProvider = append(byProvider, ProviderActivityStats{
			Provider:     pa.provider,
			Requests:     pa.requests,
			TotalTokens:  pa.totalTokens,
			TotalCostUSD: pa.totalCostUSD,
			AvgLatencyMS: avgLat,
			ErrorRate:    errRate,
		})
	}
	sort.Slice(byProvider, func(i, j int) bool {
		if byProvider[i].Requests != byProvider[j].Requests {
			return byProvider[i].Requests > byProvider[j].Requests
		}
		if byProvider[i].TotalTokens != byProvider[j].TotalTokens {
			return byProvider[i].TotalTokens > byProvider[j].TotalTokens
		}
		return byProvider[i].Provider < byProvider[j].Provider
	})

	resp := ActivityResponse{
		Summary:    summary,
		ByModel:    byModel,
		ByProvider: byProvider,
		Recent:     recent,
	}
	if err := writeJSON(w, resp); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode activity response", "error", err)
	}
}

// HandleGatewayHealth implements GET /v1/gateway/health (and /api/v1/gateway/health)
// as an authenticated data-plane health summary inheriting data-plane CORS policy.
func (s *ModelProxy) HandleGatewayHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	activeEndpoints := make([]provider.AiEndpoint, len(s.endpoints))
	copy(activeEndpoints, s.endpoints)
	unhealthy := make(map[string]bool, len(s.pingUnhealthy))
	for k, v := range s.pingUnhealthy {
		unhealthy[k] = v
	}
	configuredCount := 0
	s.endpointStatus.ForEach(func(_ string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, _ []*ogem.SupportedModel) bool {
		configuredCount++
		return false
	})
	metricsEnabled := s.monitor != nil
	cacheEnabled := s.cacheManager != nil
	hedgingEnabled := s.hedgeExecutor != nil && s.hedgeExecutor.Policy().Enabled
	startedAt := s.startedAt
	s.mutex.RUnlock()

	breakerSnaps := make(map[string]routing.CircuitSnapshot)
	if s.circuitBreakers != nil {
		if snap := s.circuitBreakers.Snapshot(); snap != nil {
			breakerSnaps = snap
		}
	}

	now := time.Now()
	routableCount := 0
	providerSet := make(map[string]struct{})
	regionSets := make(map[string]map[string]struct{})

	for _, ep := range activeEndpoints {
		if ep == nil {
			continue
		}
		prov := ep.Provider()
		reg := ep.Region()
		if prov != "" {
			providerSet[prov] = struct{}{}
			if reg != "" {
				baseReg := baseRegionName(reg)
				if regionSets[prov] == nil {
					regionSets[prov] = make(map[string]struct{})
				}
				regionSets[prov][baseReg] = struct{}{}
			}
		}

		pingKey := prov + "/" + reg
		if unhealthy[pingKey] {
			continue
		}
		cbKey := prov
		if reg != "" {
			cbKey = prov + ":" + reg
		}
		if snap, ok := breakerSnaps[cbKey]; ok && snap.State == routing.BreakerOpen {
			if snap.OpenedUntil == nil || now.Before(*snap.OpenedUntil) {
				continue
			}
		}
		routableCount++
	}

	activeProviders := make([]string, 0, len(providerSet))
	for prov := range providerSet {
		activeProviders = append(activeProviders, prov)
	}
	sort.Strings(activeProviders)

	regionsByProvider := make(map[string][]string, len(regionSets))
	for prov, rSet := range regionSets {
		regs := make([]string, 0, len(rSet))
		for reg := range rSet {
			regs = append(regs, reg)
		}
		sort.Strings(regs)
		regionsByProvider[prov] = regs
	}

	uptime := time.Duration(0)
	if !startedAt.IsZero() {
		uptime = time.Since(startedAt).Round(time.Second)
	}

	routingStrategy := ""
	if s.router != nil {
		routingStrategy = string(s.router.HealthSnapshot().Strategy)
	}

	status := "ok"
	if (len(activeEndpoints) > 0 || configuredCount > 0) && routableCount == 0 {
		status = "degraded"
	}

	resp := GatewayHealthResponse{
		Status:              status,
		Uptime:              uptime.String(),
		RoutingStrategy:     routingStrategy,
		ConfiguredEndpoints: configuredCount,
		RoutableEndpoints:   routableCount,
		ActiveProviders:     activeProviders,
		RegionsByProvider:   regionsByProvider,
		CircuitBreakers:     breakerSnaps,
		HedgingEnabled:      hedgingEnabled,
		CacheEnabled:        cacheEnabled,
		MetricsEnabled:      metricsEnabled,
	}
	if err := writeJSON(w, resp); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode gateway health response", "error", err)
	}
}
