package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/openai"
)

const (
	maxCacheAPIBodyBytes = 1 << 20 // 1 MiB
	maxCacheBatchItems   = 100
)

// CacheAPI provides REST API endpoints for cache management
type CacheAPI struct {
	mu           sync.RWMutex
	cacheManager *CacheManager
	guard        auth.Guard
	logger       *zap.SugaredLogger
}

// NewCacheAPI creates a new cache API instance protected by guard.
// A nil guard fails closed (denying all requests with 403 Forbidden).
func NewCacheAPI(cacheManager *CacheManager, guard auth.Guard, logger *zap.SugaredLogger) *CacheAPI {
	if guard == nil {
		guard = auth.DenyAllGuard()
	}
	return &CacheAPI{
		cacheManager: cacheManager,
		guard:        guard,
		logger:       logger,
	}
}

// SetManager atomically swaps the active CacheManager targeted by /cache/* endpoints.
func (api *CacheAPI) SetManager(cm *CacheManager) {
	if api == nil {
		return
	}
	api.mu.Lock()
	api.cacheManager = cm
	api.mu.Unlock()
}

func (api *CacheAPI) manager() *CacheManager {
	if api == nil {
		return nil
	}
	api.mu.RLock()
	cm := api.cacheManager
	api.mu.RUnlock()
	return cm
}

func (api *CacheAPI) requireManager(w http.ResponseWriter) *CacheManager {
	cm := api.manager()
	if cm == nil {
		api.writeError(w, http.StatusServiceUnavailable, "cache_unavailable", "Cache manager is not available")
		return nil
	}
	return cm
}

// RegisterRoutes registers all cache API routes guarded by api.guard.
func (api *CacheAPI) RegisterRoutes(router *mux.Router) {
	// Cache statistics and monitoring
	router.HandleFunc("/cache/stats", auth.Protect(api.guard, api.GetCacheStats)).Methods("GET")
	router.HandleFunc("/cache/stats/tenant/{tenant_id}", auth.Protect(api.guard, api.GetTenantCacheStats)).Methods("GET")

	// Cache management
	router.HandleFunc("/cache/clear", auth.Protect(api.guard, api.ClearCache)).Methods("POST")
	router.HandleFunc("/cache/clear/tenant/{tenant_id}", auth.Protect(api.guard, api.ClearTenantCache)).Methods("POST")

	// Cache configuration
	router.HandleFunc("/cache/config", auth.Protect(api.guard, api.GetCacheConfig)).Methods("GET")
	router.HandleFunc("/cache/config", auth.Protect(api.guard, api.UpdateCacheConfig)).Methods("PUT")

	// Cache entries management
	router.HandleFunc("/cache/entries", auth.Protect(api.guard, api.ListCacheEntries)).Methods("GET")
	router.HandleFunc("/cache/entries/{key}", auth.Protect(api.guard, api.GetCacheEntry)).Methods("GET")
	router.HandleFunc("/cache/entries/{key}", auth.Protect(api.guard, api.DeleteCacheEntry)).Methods("DELETE")

	// Adaptive caching
	router.HandleFunc("/cache/adaptive/state", auth.Protect(api.guard, api.GetAdaptiveState)).Methods("GET")
	router.HandleFunc("/cache/adaptive/strategy", auth.Protect(api.guard, api.SetAdaptiveStrategy)).Methods("POST")

	// Cache warming and preloading
	router.HandleFunc("/cache/warm", auth.Protect(api.guard, api.WarmCache)).Methods("POST")
	router.HandleFunc("/cache/preload", auth.Protect(api.guard, api.PreloadCache)).Methods("POST")

	// Cache analysis and insights
	router.HandleFunc("/cache/analysis", auth.Protect(api.guard, api.GetCacheAnalysis)).Methods("GET")
	router.HandleFunc("/cache/insights", auth.Protect(api.guard, api.GetCacheInsights)).Methods("GET")
}

// GetCacheStats handles GET /cache/stats
func (api *CacheAPI) GetCacheStats(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	stats := cm.GetStats()
	api.writeJSON(w, http.StatusOK, stats)
}

// GetTenantCacheStats handles GET /cache/stats/tenant/{tenant_id}
func (api *CacheAPI) GetTenantCacheStats(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	tenantID := mux.Vars(r)["tenant_id"]

	stats := cm.GetStats()
	tenantStats, exists := stats.TenantStats[tenantID]
	if !exists {
		api.writeError(w, http.StatusNotFound, "tenant_not_found", "Tenant cache statistics not found")
		return
	}

	response := map[string]interface{}{
		"tenant_id": tenantID,
		"stats":     tenantStats,
	}

	api.writeJSON(w, http.StatusOK, response)
}

// ClearCache handles POST /cache/clear
func (api *CacheAPI) ClearCache(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	if err := cm.Clear(); err != nil {
		if api.logger != nil {
			api.logger.Errorw("Failed to clear cache", "error", err)
		}
		api.writeError(w, http.StatusInternalServerError, "clear_failed", "Failed to clear cache")
		return
	}

	response := map[string]interface{}{
		"message":   "Cache cleared successfully",
		"timestamp": time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// ClearTenantCache handles POST /cache/clear/tenant/{tenant_id}
func (api *CacheAPI) ClearTenantCache(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	tenantID := mux.Vars(r)["tenant_id"]

	if err := cm.ClearTenant(tenantID); err != nil {
		if api.logger != nil {
			api.logger.Errorw("Failed to clear tenant cache", "error", err, "tenant_id", tenantID)
		}
		api.writeError(w, http.StatusInternalServerError, "clear_failed", "Failed to clear tenant cache")
		return
	}

	response := map[string]interface{}{
		"message":   "Tenant cache cleared successfully",
		"tenant_id": tenantID,
		"timestamp": time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// GetCacheConfig handles GET /cache/config
func (api *CacheAPI) GetCacheConfig(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	cm.mutex.RLock()
	var cfgCopy CacheConfig
	if cm.config != nil {
		cfgCopy = *cm.config
	}
	cm.mutex.RUnlock()

	api.writeJSON(w, http.StatusOK, &cfgCopy)
}

// UpdateCacheConfig handles PUT /cache/config
func (api *CacheAPI) UpdateCacheConfig(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	var config CacheConfig
	if !api.decodeJSONBody(w, r, &config) {
		return
	}

	// Validate configuration
	if err := api.validateCacheConfig(&config); err != nil {
		api.writeError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	// Store an immutable copy under mutex so concurrent readers never race.
	cfgCopy := config
	cm.mutex.Lock()
	cm.config = &cfgCopy
	cm.perTenantLimits.Store(cfgCopy.PerTenantLimits)
	cm.mutex.Unlock()

	if api.logger != nil {
		api.logger.Infow("Cache configuration updated")
	}
	api.writeJSON(w, http.StatusOK, config)
}

// ListCacheEntries handles GET /cache/entries
func (api *CacheAPI) ListCacheEntries(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	// Parse query parameters
	tenantID := r.URL.Query().Get("tenant_id")
	model := r.URL.Query().Get("model")
	strategy := r.URL.Query().Get("strategy")

	limit := 50 // default
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}

	offset := 0
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	// Get cache entries
	entries := api.getCacheEntries(cm, tenantID, model, strategy, limit, offset)

	response := ListCacheEntriesResponse{
		Entries: entries,
		Pagination: PaginationInfo{
			Limit:  limit,
			Offset: offset,
			Count:  len(entries),
		},
	}

	api.writeJSON(w, http.StatusOK, response)
}

// GetCacheEntry handles GET /cache/entries/{key}
func (api *CacheAPI) GetCacheEntry(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	key := mux.Vars(r)["key"]

	cm.mutex.RLock()
	entry, exists := cm.memoryCache[key]
	cm.mutex.RUnlock()

	if !exists {
		api.writeError(w, http.StatusNotFound, "entry_not_found", "Cache entry not found")
		return
	}

	materialized, err := cm.materializeEntry(entry)
	if err != nil {
		if api.logger != nil {
			api.logger.Errorw("Failed to materialize cache entry", "error", err, "key", key)
		}
		api.writeError(w, http.StatusInternalServerError, "decompress_failed", "Failed to read cache entry")
		return
	}

	api.writeJSON(w, http.StatusOK, materialized)
}

// DeleteCacheEntry handles DELETE /cache/entries/{key}
func (api *CacheAPI) DeleteCacheEntry(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	key := mux.Vars(r)["key"]

	cm.mutex.Lock()
	entry, exists := cm.memoryCache[key]
	if exists {
		cm.removeSemanticEntryLocked(entry)
		delete(cm.memoryCache, key)
		cm.removeFromAccessOrder(key)
	}
	cm.mutex.Unlock()

	if !exists {
		api.writeError(w, http.StatusNotFound, "entry_not_found", "Cache entry not found")
		return
	}

	response := map[string]interface{}{
		"message":   "Cache entry deleted successfully",
		"key":       key,
		"timestamp": time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// GetAdaptiveState handles GET /cache/adaptive/state
func (api *CacheAPI) GetAdaptiveState(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	if cm.adaptiveState == nil {
		api.writeError(w, http.StatusNotFound, "adaptive_disabled", "Adaptive caching is not enabled")
		return
	}

	cm.adaptiveState.mutex.RLock()
	defer cm.adaptiveState.mutex.RUnlock()

	// Create a copy to avoid race conditions
	state := AdaptiveStateResponse{
		CurrentStrategy:  cm.adaptiveState.CurrentStrategy,
		LastEvaluation:   cm.adaptiveState.LastEvaluation,
		SampleCount:      cm.adaptiveState.SampleCount,
		StrategyHistory:  cm.adaptiveState.StrategyHistory,
		PatternDetection: cm.adaptiveState.PatternDetection,
	}

	api.writeJSON(w, http.StatusOK, state)
}

// SetAdaptiveStrategy handles POST /cache/adaptive/strategy
func (api *CacheAPI) SetAdaptiveStrategy(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	if cm.adaptiveState == nil {
		api.writeError(w, http.StatusBadRequest, "adaptive_disabled", "Adaptive caching is not enabled")
		return
	}

	var req SetStrategyRequest
	if !api.decodeJSONBody(w, r, &req) {
		return
	}

	// Validate strategy
	if !api.isValidStrategy(req.Strategy) {
		api.writeError(w, http.StatusBadRequest, "invalid_strategy", "Invalid cache strategy")
		return
	}

	cm.adaptiveState.mutex.Lock()
	oldStrategy := cm.adaptiveState.CurrentStrategy
	cm.adaptiveState.CurrentStrategy = req.Strategy

	// Record strategy change
	change := StrategyChange{
		Timestamp:    time.Now(),
		FromStrategy: oldStrategy,
		ToStrategy:   req.Strategy,
		Reason:       "manual_override",
		HitRate:      cm.GetStats().HitRate,
	}
	cm.adaptiveState.StrategyHistory = append(cm.adaptiveState.StrategyHistory, change)
	cm.adaptiveState.mutex.Unlock()

	if api.logger != nil {
		api.logger.Infow("Cache strategy manually changed",
			"from", oldStrategy,
			"to", req.Strategy,
			"reason", req.Reason)
	}

	response := map[string]interface{}{
		"message":      "Strategy updated successfully",
		"old_strategy": oldStrategy,
		"new_strategy": req.Strategy,
		"reason":       req.Reason,
		"timestamp":    time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// WarmCache handles POST /cache/warm
func (api *CacheAPI) WarmCache(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	var req WarmCacheRequest
	if !api.decodeJSONBody(w, r, &req) {
		return
	}

	if len(req.Entries) == 0 && len(req.Patterns) == 0 {
		api.writeError(w, http.StatusBadRequest, "validation_error", "entries or patterns are required")
		return
	}

	var defaultTTL time.Duration
	if req.TTL != "" {
		parsed, err := time.ParseDuration(req.TTL)
		if err != nil || parsed <= 0 {
			api.writeError(w, http.StatusBadRequest, "validation_error", "ttl must be a positive duration")
			return
		}
		defaultTTL = parsed
	}

	models := req.Models
	if len(req.Patterns) > 0 && len(models) == 0 {
		models = []string{""}
	}
	if len(req.Entries) > maxCacheBatchItems || len(req.Patterns) > maxCacheBatchItems || len(models) > maxCacheBatchItems {
		api.writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("warm request exceeds maximum batch size of %d items", maxCacheBatchItems))
		return
	}
	totalItems := len(req.Entries) + len(req.Patterns)*len(models)
	if totalItems > maxCacheBatchItems {
		api.writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("warm request exceeds maximum batch size of %d items", maxCacheBatchItems))
		return
	}

	warmed := 0
	failed := 0
	var errs []string

	for i, entry := range req.Entries {
		if err := api.storePreloadEntry(r.Context(), cm, i, entry, req.TenantID, defaultTTL); err != nil {
			failed++
			errs = append(errs, err.Error())
		} else {
			warmed++
		}
	}

	patternIdx := 0
	for _, pattern := range req.Patterns {
		for _, model := range models {
			if err := api.warmPatternEntry(r.Context(), cm, patternIdx, pattern, model, req.TenantID, defaultTTL); err != nil {
				failed++
				errs = append(errs, err.Error())
			} else {
				warmed++
			}
			patternIdx++
		}
	}

	response := CacheBatchResponse{
		Message:   "Cache warming completed",
		Warmed:    warmed,
		Failed:    failed,
		Errors:    errs,
		TenantID:  req.TenantID,
		Timestamp: time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// PreloadCache handles POST /cache/preload
func (api *CacheAPI) PreloadCache(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	var req PreloadCacheRequest
	if !api.decodeJSONBody(w, r, &req) {
		return
	}

	if len(req.Entries) == 0 {
		api.writeError(w, http.StatusBadRequest, "validation_error", "at least one entry is required")
		return
	}
	if len(req.Entries) > maxCacheBatchItems {
		api.writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("entries exceed maximum batch size of %d", maxCacheBatchItems))
		return
	}

	warmed := 0
	failed := 0
	var errs []string

	for i, entry := range req.Entries {
		if err := api.storePreloadEntry(r.Context(), cm, i, entry, req.TenantID, 0); err != nil {
			failed++
			errs = append(errs, err.Error())
		} else {
			warmed++
		}
	}

	response := CacheBatchResponse{
		Message:   "Cache preloading completed",
		Warmed:    warmed,
		Failed:    failed,
		Errors:    errs,
		TenantID:  req.TenantID,
		Timestamp: time.Now(),
	}

	api.writeJSON(w, http.StatusOK, response)
}

// GetCacheAnalysis handles GET /cache/analysis
func (api *CacheAPI) GetCacheAnalysis(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	analysis := api.generateCacheAnalysis(cm)
	api.writeJSON(w, http.StatusOK, analysis)
}

// GetCacheInsights handles GET /cache/insights
func (api *CacheAPI) GetCacheInsights(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(api.guard, w, r) {
		return
	}
	cm := api.requireManager(w)
	if cm == nil {
		return
	}
	insights := api.generateCacheInsights(cm)
	api.writeJSON(w, http.StatusOK, insights)
}

// Request/Response types

type ListCacheEntriesResponse struct {
	Entries    []*CacheEntryInfo `json:"entries"`
	Pagination PaginationInfo    `json:"pagination"`
}

type CacheEntryInfo struct {
	Key         string    `json:"key"`
	Hash        string    `json:"hash"`
	Model       string    `json:"model"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	AccessCount int64     `json:"access_count"`
	LastAccess  time.Time `json:"last_access"`
	TenantID    string    `json:"tenant_id,omitempty"`
	Compressed  bool      `json:"compressed"`
	Size        int64     `json:"size"`
}

type PaginationInfo struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	Count  int `json:"count"`
	Total  int `json:"total,omitempty"`
}

type AdaptiveStateResponse struct {
	CurrentStrategy  CacheStrategy    `json:"current_strategy"`
	LastEvaluation   time.Time        `json:"last_evaluation"`
	SampleCount      int              `json:"sample_count"`
	StrategyHistory  []StrategyChange `json:"strategy_history"`
	PatternDetection *PatternData     `json:"pattern_detection,omitempty"`
}

type SetStrategyRequest struct {
	Strategy CacheStrategy `json:"strategy"`
	Reason   string        `json:"reason,omitempty"`
}

type WarmCacheRequest struct {
	Patterns []string       `json:"patterns,omitempty"`
	Entries  []PreloadEntry `json:"entries,omitempty"`
	TenantID string         `json:"tenant_id,omitempty"`
	Models   []string       `json:"models,omitempty"`
	TTL      string         `json:"ttl,omitempty"`
}

type PreloadCacheRequest struct {
	Entries  []PreloadEntry `json:"entries"`
	TenantID string         `json:"tenant_id,omitempty"`
}

type PreloadEntry struct {
	Model        string                         `json:"model"`
	Messages     []string                       `json:"messages"`
	Response     *openai.ChatCompletionResponse `json:"response,omitempty"`
	ResponseText string                         `json:"response_text,omitempty"`
	TTL          string                         `json:"ttl,omitempty"`
}

type CacheBatchResponse struct {
	Message   string    `json:"message"`
	Warmed    int       `json:"warmed"`
	Failed    int       `json:"failed"`
	Errors    []string  `json:"errors,omitempty"`
	TenantID  string    `json:"tenant_id,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

type CacheAnalysis struct {
	Summary         AnalysisSummary            `json:"summary"`
	Performance     PerformanceAnalysis        `json:"performance"`
	Usage           UsageAnalysis              `json:"usage"`
	Recommendations []Recommendation           `json:"recommendations"`
	TenantAnalysis  map[string]*TenantAnalysis `json:"tenant_analysis,omitempty"`
	GeneratedAt     time.Time                  `json:"generated_at"`
}

type AnalysisSummary struct {
	TotalEntries     int64    `json:"total_entries"`
	MemoryUsageMB    float64  `json:"memory_usage_mb"`
	HitRate          float64  `json:"hit_rate"`
	AverageLatency   string   `json:"average_latency"`
	ActiveStrategies []string `json:"active_strategies"`
}

type PerformanceAnalysis struct {
	HitRateByStrategy map[string]float64 `json:"hit_rate_by_strategy"`
	LatencyByStrategy map[string]string  `json:"latency_by_strategy"`
	CacheEfficiency   float64            `json:"cache_efficiency"`
	EvictionRate      float64            `json:"eviction_rate"`
	CompressionRatio  float64            `json:"compression_ratio"`
}

type UsageAnalysis struct {
	TopModels             []ModelUsage     `json:"top_models"`
	TimeDistribution      map[string]int64 `json:"time_distribution"`
	TenantDistribution    map[string]int64 `json:"tenant_distribution"`
	QuerySizeDistribution []int            `json:"query_size_distribution"`
}

type ModelUsage struct {
	Model      string  `json:"model"`
	Requests   int64   `json:"requests"`
	HitRate    float64 `json:"hit_rate"`
	AvgLatency string  `json:"avg_latency"`
}

type TenantAnalysis struct {
	TenantID        string   `json:"tenant_id"`
	CacheEntries    int64    `json:"cache_entries"`
	HitRate         float64  `json:"hit_rate"`
	MemoryUsageMB   float64  `json:"memory_usage_mb"`
	TopModels       []string `json:"top_models"`
	Recommendations []string `json:"recommendations"`
}

type Recommendation struct {
	Type        string `json:"type"`
	Priority    string `json:"priority"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Impact      string `json:"impact"`
}

type CacheInsights struct {
	Trends      TrendAnalysis   `json:"trends"`
	Patterns    PatternAnalysis `json:"patterns"`
	Anomalies   []Anomaly       `json:"anomalies"`
	Predictions PredictionData  `json:"predictions"`
	GeneratedAt time.Time       `json:"generated_at"`
}

type TrendAnalysis struct {
	HitRateTrend     string           `json:"hit_rate_trend"`
	UsageTrend       string           `json:"usage_trend"`
	PerformanceTrend string           `json:"performance_trend"`
	HourlyPatterns   map[string]int64 `json:"hourly_patterns"`
}

type PatternAnalysis struct {
	CommonQueries    []string               `json:"common_queries"`
	SeasonalPatterns map[string]int64       `json:"seasonal_patterns"`
	UserBehavior     map[string]interface{} `json:"user_behavior"`
}

type Anomaly struct {
	Type        string    `json:"type"`
	Severity    string    `json:"severity"`
	Description string    `json:"description"`
	DetectedAt  time.Time `json:"detected_at"`
	Value       float64   `json:"value"`
	Expected    float64   `json:"expected"`
}

type PredictionData struct {
	ExpectedHitRate     float64          `json:"expected_hit_rate"`
	ExpectedLoad        float64          `json:"expected_load"`
	CapacityForecasting map[string]int64 `json:"capacity_forecasting"`
	Recommendations     []string         `json:"recommendations"`
}

// Helper methods

func (api *CacheAPI) storePreloadEntry(ctx context.Context, cm *CacheManager, idx int, entry PreloadEntry, tenantID string, defaultTTL time.Duration) error {
	model := strings.TrimSpace(entry.Model)
	if model == "" {
		return fmt.Errorf("entry %d: model is required", idx)
	}
	if len(entry.Messages) == 0 {
		return fmt.Errorf("entry %d: at least one message is required", idx)
	}

	messages := make([]openai.Message, 0, len(entry.Messages))
	for _, msg := range entry.Messages {
		if strings.TrimSpace(msg) == "" {
			return fmt.Errorf("entry %d: message content must not be empty", idx)
		}
		text := msg
		messages = append(messages, openai.Message{
			Role: "user",
			Content: &openai.MessageContent{
				String: &text,
			},
		})
	}

	resp := entry.Response
	if resp == nil {
		if strings.TrimSpace(entry.ResponseText) == "" {
			return fmt.Errorf("entry %d: response or response_text is required", idx)
		}
		reply := entry.ResponseText
		resp = &openai.ChatCompletionResponse{
			Id:      fmt.Sprintf("preloaded-%d-%d", time.Now().UnixNano(), idx),
			Object:  "chat.completion",
			Created: time.Now().Unix(),
			Model:   model,
			Choices: []openai.Choice{
				{
					Index: 0,
					Message: openai.Message{
						Role: "assistant",
						Content: &openai.MessageContent{
							String: &reply,
						},
					},
					FinishReason: "stop",
				},
			},
		}
	}

	ttl := defaultTTL
	if entry.TTL != "" {
		parsed, err := time.ParseDuration(entry.TTL)
		if err != nil || parsed <= 0 {
			return fmt.Errorf("entry %d: invalid ttl", idx)
		}
		ttl = parsed
	}

	chatReq := &openai.ChatCompletionRequest{
		Model:    model,
		Messages: messages,
	}
	if err := cm.Set(ctx, chatReq, resp, tenantID, ttl); err != nil {
		return fmt.Errorf("entry %d: failed to store entry", idx)
	}
	return nil
}

func (api *CacheAPI) warmPatternEntry(ctx context.Context, cm *CacheManager, idx int, pattern, model, tenantID string, ttl time.Duration) error {
	trimmedPattern := strings.TrimSpace(pattern)
	if trimmedPattern == "" {
		return fmt.Errorf("pattern %d: pattern must not be empty", idx)
	}
	lowerPattern := strings.ToLower(trimmedPattern)
	trimmedModel := strings.TrimSpace(model)

	// Find an existing matching cached entry for this tenant/model and refresh it via Set.
	cm.mutex.RLock()
	var matched *CacheEntry
	now := time.Now()
	for _, entry := range cm.memoryCache {
		if entry.TenantID != tenantID {
			continue
		}
		if now.After(entry.ExpiresAt) || entry.Request == nil {
			continue
		}
		if trimmedModel != "" && entry.Request.Model != trimmedModel {
			continue
		}
		if entryMatchesPattern(entry.Request, lowerPattern) {
			matched = entry
			break
		}
	}
	cm.mutex.RUnlock()

	if matched == nil {
		return fmt.Errorf("pattern %d: no matching cached entry found", idx)
	}

	materialized, err := cm.materializeEntry(matched)
	if err != nil || materialized.Response == nil {
		return fmt.Errorf("pattern %d: failed to materialize cached entry", idx)
	}

	chatReq := &openai.ChatCompletionRequest{
		Model:          materialized.Request.Model,
		Messages:       materialized.Request.Messages,
		Tools:          materialized.Request.Tools,
		ToolChoice:     materialized.Request.ToolChoice,
		ResponseFormat: materialized.Request.ResponseFormat,
		Seed:           materialized.Request.Seed,
		StopSequences:  materialized.Request.Stop,
		Provider:       materialized.Request.ProviderPrefs,
	}
	if err := cm.Set(ctx, chatReq, materialized.Response, materialized.TenantID, ttl); err != nil {
		return fmt.Errorf("pattern %d: failed to refresh cached entry", idx)
	}
	return nil
}

func entryMatchesPattern(req *CacheRequest, lowerPattern string) bool {
	for _, msg := range req.Messages {
		if msg.Content == nil {
			continue
		}
		if msg.Content.String != nil && strings.Contains(strings.ToLower(*msg.Content.String), lowerPattern) {
			return true
		}
		for _, part := range msg.Content.Parts {
			if part.HasText() && strings.Contains(strings.ToLower(part.GetText()), lowerPattern) {
				return true
			}
		}
	}
	return false
}

func (api *CacheAPI) getCacheEntries(cm *CacheManager, tenantID, model, strategy string, limit, offset int) []*CacheEntryInfo {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	var entries []*CacheEntryInfo
	count := 0

	for _, entry := range cm.memoryCache {
		// Apply filters
		if tenantID != "" && entry.TenantID != tenantID {
			continue
		}
		if model != "" && entry.Request.Model != model {
			continue
		}

		// Skip entries before offset
		if count < offset {
			count++
			continue
		}

		// Stop when limit reached
		if len(entries) >= limit {
			break
		}

		// Convert to response format
		info := &CacheEntryInfo{
			Key:         entry.Key,
			Hash:        entry.Hash,
			Model:       entry.Request.Model,
			CreatedAt:   entry.CreatedAt,
			ExpiresAt:   entry.ExpiresAt,
			AccessCount: entry.AccessCount,
			LastAccess:  entry.LastAccess,
			TenantID:    entry.TenantID,
			Compressed:  entry.Compressed,
			Size:        entry.OriginalSize,
		}

		entries = append(entries, info)
	}

	return entries
}

func (api *CacheAPI) validateCacheConfig(config *CacheConfig) error {
	if config.MaxEntries <= 0 {
		return fmt.Errorf("max_entries must be positive")
	}
	if config.MaxMemoryMB <= 0 {
		return fmt.Errorf("max_memory_mb must be positive")
	}
	if config.DefaultTTL <= 0 {
		return fmt.Errorf("default_ttl must be positive")
	}
	return nil
}

func (api *CacheAPI) isValidStrategy(strategy CacheStrategy) bool {
	validStrategies := []CacheStrategy{
		StrategyNone, StrategyExact, StrategySemantic,
		StrategyToken, StrategyHybrid, StrategyAdaptive,
	}

	for _, valid := range validStrategies {
		if strategy == valid {
			return true
		}
	}
	return false
}

func (api *CacheAPI) generateCacheAnalysis(cm *CacheManager) *CacheAnalysis {
	stats := cm.GetStats()

	// Generate summary
	summary := AnalysisSummary{
		TotalEntries:     stats.TotalEntries,
		MemoryUsageMB:    stats.MemoryUsageMB,
		HitRate:          stats.HitRate,
		AverageLatency:   stats.AverageLatency.String(),
		ActiveStrategies: []string{string(cm.getActiveStrategy())},
	}

	// Generate performance analysis safely (guarding against 0/0 NaN)
	totalLookups := stats.Hits + stats.Misses
	performance := PerformanceAnalysis{
		HitRateByStrategy: map[string]float64{
			"exact":    safeRatio(stats.ExactHits, totalLookups),
			"semantic": safeRatio(stats.SemanticHits, totalLookups),
			"token":    safeRatio(stats.TokenHits, totalLookups),
		},
		CacheEfficiency:  stats.HitRate,
		EvictionRate:     safeRatio(stats.Evictions, stats.Stores),
		CompressionRatio: api.computeCompressionRatio(cm),
	}

	// Generate usage analysis
	usage := api.generateUsageAnalysis(cm)

	// Generate recommendations
	recommendations := api.generateRecommendations(stats)

	return &CacheAnalysis{
		Summary:         summary,
		Performance:     performance,
		Usage:           usage,
		Recommendations: recommendations,
		TenantAnalysis:  api.generateTenantAnalysis(cm, stats),
		GeneratedAt:     time.Now(),
	}
}

func (api *CacheAPI) computeCompressionRatio(cm *CacheManager) float64 {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	var totalOriginal, totalCompressed int64
	for _, entry := range cm.memoryCache {
		if entry.Compressed && entry.OriginalSize > 0 && entry.CompressedSize > 0 {
			totalOriginal += entry.OriginalSize
			totalCompressed += entry.CompressedSize
		}
	}
	return safeRatio(totalCompressed, totalOriginal)
}

func (api *CacheAPI) generateUsageAnalysis(cm *CacheManager) UsageAnalysis {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	modelCount := make(map[string]int64)
	modelHits := make(map[string]int64)
	modelAccesses := make(map[string]int64)
	timeCount := make(map[string]int64)
	tenantCount := make(map[string]int64)
	querySizes := make([]int, 0, len(cm.memoryCache))

	for _, entry := range cm.memoryCache {
		if entry.Request != nil {
			modelCount[entry.Request.Model]++
			modelAccesses[entry.Request.Model] += entry.AccessCount
			if entry.AccessCount > 1 {
				modelHits[entry.Request.Model] += entry.AccessCount - 1
			}
			querySizes = append(querySizes, cm.estimateQueryLength(entry.Request))
		}

		hour := entry.CreatedAt.Format("15")
		timeCount[hour]++

		if entry.TenantID != "" {
			tenantCount[entry.TenantID]++
		}
	}

	sort.Ints(querySizes)

	// Convert to top models format in deterministic order.
	models := make([]string, 0, len(modelCount))
	for model := range modelCount {
		models = append(models, model)
	}
	sort.Strings(models)

	topModels := make([]ModelUsage, 0, len(models))
	for _, model := range models {
		topModels = append(topModels, ModelUsage{
			Model:    model,
			Requests: modelCount[model],
			HitRate:  safeRatio(modelHits[model], modelAccesses[model]),
		})
	}

	return UsageAnalysis{
		TopModels:             topModels,
		TimeDistribution:      timeCount,
		TenantDistribution:    tenantCount,
		QuerySizeDistribution: querySizes,
	}
}

func (api *CacheAPI) generateRecommendations(stats *CacheStats) []Recommendation {
	var recommendations []Recommendation

	if stats.HitRate < 0.5 {
		recommendations = append(recommendations, Recommendation{
			Type:        "performance",
			Priority:    "high",
			Title:       "Low Cache Hit Rate",
			Description: "Consider enabling semantic or hybrid caching to improve hit rates",
			Impact:      "Could improve performance by 30-50%",
		})
	}

	if stats.MemoryUsageMB > 400 {
		recommendations = append(recommendations, Recommendation{
			Type:        "capacity",
			Priority:    "medium",
			Title:       "High Memory Usage",
			Description: "Consider enabling compression or reducing TTL values",
			Impact:      "Could reduce memory usage by 20-40%",
		})
	}

	return recommendations
}

func (api *CacheAPI) generateTenantAnalysis(cm *CacheManager, stats *CacheStats) map[string]*TenantAnalysis {
	tenantModels := make(map[string]map[string]int64)
	cm.mutex.RLock()
	for _, entry := range cm.memoryCache {
		if entry.TenantID == "" || entry.Request == nil {
			continue
		}
		if tenantModels[entry.TenantID] == nil {
			tenantModels[entry.TenantID] = make(map[string]int64)
		}
		tenantModels[entry.TenantID][entry.Request.Model]++
	}
	cm.mutex.RUnlock()

	tenantAnalysis := make(map[string]*TenantAnalysis)

	for tenantID, tenantStats := range stats.TenantStats {
		topModels := make([]string, 0, len(tenantModels[tenantID]))
		for model := range tenantModels[tenantID] {
			topModels = append(topModels, model)
		}
		sort.Slice(topModels, func(i, j int) bool {
			ci := tenantModels[tenantID][topModels[i]]
			cj := tenantModels[tenantID][topModels[j]]
			if ci == cj {
				return topModels[i] < topModels[j]
			}
			return ci > cj
		})

		var recs []string
		if tenantStats.HitRate < 0.5 {
			recs = append(recs, "Consider tuning cache TTL or enabling hybrid caching for better hit rates")
		}

		analysis := &TenantAnalysis{
			TenantID:        tenantID,
			CacheEntries:    tenantStats.Entries,
			HitRate:         tenantStats.HitRate,
			MemoryUsageMB:   tenantStats.MemoryMB,
			TopModels:       topModels,
			Recommendations: recs,
		}
		tenantAnalysis[tenantID] = analysis
	}

	return tenantAnalysis
}

func (api *CacheAPI) generateCacheInsights(cm *CacheManager) *CacheInsights {
	stats := cm.GetStats()
	usage := api.generateUsageAnalysis(cm)

	hitRateTrend := "stable"
	if stats.HitRate >= 0.7 {
		hitRateTrend = "healthy"
	} else if stats.Hits+stats.Misses > 0 && stats.HitRate < 0.3 {
		hitRateTrend = "low"
	}

	seasonal := map[string]int64{
		"morning":   0,
		"afternoon": 0,
		"evening":   0,
	}
	for hourStr, count := range usage.TimeDistribution {
		hour, err := strconv.Atoi(hourStr)
		if err != nil {
			continue
		}
		switch {
		case hour >= 6 && hour < 12:
			seasonal["morning"] += count
		case hour >= 12 && hour < 18:
			seasonal["afternoon"] += count
		default:
			seasonal["evening"] += count
		}
	}

	var recs []string
	if stats.HitRate < 0.5 && stats.Hits+stats.Misses > 0 {
		recs = append(recs, "Review cache strategy and TTL settings to improve hit rate")
	}

	return &CacheInsights{
		Trends: TrendAnalysis{
			HitRateTrend:     hitRateTrend,
			UsageTrend:       "stable",
			PerformanceTrend: "stable",
			HourlyPatterns:   usage.TimeDistribution,
		},
		Patterns: PatternAnalysis{
			CommonQueries:    []string{},
			SeasonalPatterns: seasonal,
			UserBehavior: map[string]interface{}{
				"active_tenants": len(usage.TenantDistribution),
				"total_entries":  stats.TotalEntries,
			},
		},
		Anomalies: []Anomaly{},
		Predictions: PredictionData{
			ExpectedHitRate: stats.HitRate,
			ExpectedLoad:    float64(stats.Hits + stats.Misses),
			CapacityForecasting: map[string]int64{
				"current_entries": stats.TotalEntries,
			},
			Recommendations: recs,
		},
		GeneratedAt: time.Now(),
	}
}

func (api *CacheAPI) decodeJSONBody(w http.ResponseWriter, r *http.Request, dst interface{}) bool {
	if r.Body == nil {
		api.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON payload")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCacheAPIBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			api.writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds maximum allowed size")
			return false
		}
		api.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON payload")
		return false
	}
	return true
}

func (api *CacheAPI) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(data); err != nil && api.logger != nil {
		api.logger.Errorw("Failed to encode JSON response", "error", err)
	}
}

func (api *CacheAPI) writeError(w http.ResponseWriter, status int, errorType, message string) {
	errorResponse := map[string]interface{}{
		"error": map[string]interface{}{
			"type":    errorType,
			"message": message,
			"code":    status,
		},
	}

	api.writeJSON(w, status, errorResponse)
}
