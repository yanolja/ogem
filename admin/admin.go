package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/yanolja/ogem/auth"
)

const maxAdminRequestBodyBytes = 64 << 10 // 64 KiB

var parsedDashboardTemplate = template.Must(template.New("dashboard").Parse(dashboardTemplate))

// StatsSnapshot is a point-in-time value snapshot of proxy runtime statistics.
type StatsSnapshot struct {
	TotalRequests  int64   `json:"total_requests"`
	ActiveRequests int64   `json:"active_requests"`
	TotalTokens    int64   `json:"total_tokens"`
	TotalCostUSD   float64 `json:"total_cost_usd"`
	EndpointCount  int     `json:"endpoint_count"`
}

// StatsProvider supplies live runtime metrics to AdminServer.
type StatsProvider interface {
	Stats() StatsSnapshot
}

// Reloader triggers a live configuration reload when POST /admin/api/reload is called.
type Reloader interface {
	Reload(ctx context.Context) error
}

// ProviderSummary describes non-sensitive catalog metadata for a supported provider.
type ProviderSummary struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Category   string `json:"category"`
	Configured bool   `json:"configured"`
	ZDR        bool   `json:"zdr"`
	Accounts   int    `json:"accounts,omitempty"`
}

// ProviderCatalogProvider supplies non-sensitive provider summaries to AdminServer.
type ProviderCatalogProvider interface {
	ProviderSummaries() []ProviderSummary
}

// AccountPoolStatus describes non-sensitive key health counts for a provider account pool.
type AccountPoolStatus struct {
	Provider    string `json:"provider"`
	Region      string `json:"region"`
	TotalKeys   int    `json:"total_keys"`
	HealthyKeys int    `json:"healthy_keys"`
}

// AccountStatusProvider supplies live account pool health snapshots to AdminServer.
type AccountStatusProvider interface {
	AccountStatuses() []AccountPoolStatus
}

type AdminServer struct {
	virtualKeyManager auth.Manager
	guard             auth.Guard
	startTime         time.Time

	mu              sync.RWMutex
	statsProvider   StatsProvider
	reloader        Reloader
	providerCatalog ProviderCatalogProvider
	accountStatus   AccountStatusProvider
}

type DashboardData struct {
	TotalRequests  int64        `json:"total_requests"`
	ActiveRequests int64        `json:"active_requests"`
	TotalTokens    int64        `json:"total_tokens"`
	TotalCost      float64      `json:"total_cost"`
	ActiveKeys     int          `json:"active_keys"`
	EndpointCount  int          `json:"endpoint_count"`
	SystemStatus   SystemStatus `json:"system_status"`
}

type SystemStatus struct {
	Uptime     string `json:"uptime"`
	Memory     string `json:"memory"`
	Goroutines int    `json:"goroutines"`
	Version    string `json:"version"`
}

// NewAdminServer constructs an AdminServer protected by guard.
// A nil guard fails closed (denying all requests with 403 Forbidden).
func NewAdminServer(vkm auth.Manager, guard auth.Guard) *AdminServer {
	if guard == nil {
		guard = auth.DenyAllGuard()
	}
	return &AdminServer{
		virtualKeyManager: vkm,
		guard:             guard,
		startTime:         time.Now(),
	}
}

// SetStatsProvider attaches an optional live StatsProvider to AdminServer.
func (a *AdminServer) SetStatsProvider(p StatsProvider) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.statsProvider = p
	a.mu.Unlock()
}

// SetReloader attaches an optional live Reloader hook for POST /admin/api/reload.
func (a *AdminServer) SetReloader(r Reloader) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.reloader = r
	a.mu.Unlock()
}

// SetProviderCatalog attaches an optional ProviderCatalogProvider for GET /admin/api/providers.
func (a *AdminServer) SetProviderCatalog(p ProviderCatalogProvider) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.providerCatalog = p
	a.mu.Unlock()
}

// SetAccountStatusProvider attaches an optional AccountStatusProvider for GET /admin/api/accounts.
func (a *AdminServer) SetAccountStatusProvider(p AccountStatusProvider) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.accountStatus = p
	a.mu.Unlock()
}

func (a *AdminServer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/admin", auth.Protect(a.guard, a.handleDashboard))
	mux.HandleFunc("/admin/", auth.Protect(a.guard, a.handleDashboard))
	mux.HandleFunc("/admin/api/stats", auth.Protect(a.guard, a.handleAPIStats))
	mux.HandleFunc("/admin/api/keys", auth.Protect(a.guard, a.handleAPIKeys))
	mux.HandleFunc("/admin/api/keys/create", auth.Protect(a.guard, a.handleCreateKey))
	mux.HandleFunc("/admin/api/keys/delete", auth.Protect(a.guard, a.handleDeleteKey))
	mux.HandleFunc("/admin/api/reload", auth.Protect(a.guard, a.handleReload))
	mux.HandleFunc("/admin/api/providers", auth.Protect(a.guard, a.handleAPIProviders))
	mux.HandleFunc("/admin/api/accounts", auth.Protect(a.guard, a.handleAPIAccounts))
}

func setAdminSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeAdminJSONError(w http.ResponseWriter, status int, message, errType string) {
	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]string{
			"message": message,
			"type":    errType,
		},
	})
}

func (a *AdminServer) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}

	data, err := a.getDashboardData(r.Context())
	if err != nil {
		http.Error(w, "Failed to load dashboard data", http.StatusInternalServerError)
		return
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := parsedDashboardTemplate.Execute(w, data); err != nil {
		http.Error(w, "Template execution failed", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleAPIStats(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data, err := a.getDashboardData(r.Context())
	if err != nil {
		http.Error(w, "Failed to load stats", http.StatusInternalServerError)
		return
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(data); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.virtualKeyManager == nil {
		writeAdminJSONError(w, http.StatusServiceUnavailable, "virtual key manager not configured", "server_error")
		return
	}

	keys, err := a.virtualKeyManager.ListKeys(r.Context())
	if err != nil {
		http.Error(w, "Failed to list keys", http.StatusInternalServerError)
		return
	}

	type KeyInfo struct {
		ID          string     `json:"id"`
		Name        string     `json:"name,omitempty"`
		VirtualKey  string     `json:"virtual_key"`
		Budget      *float64   `json:"budget"`
		MaxRequests *int64     `json:"max_requests,omitempty"`
		Used        float64    `json:"used"`
		Requests    int64      `json:"requests,omitempty"`
		Models      []string   `json:"models,omitempty"`
		CreatedAt   time.Time  `json:"created_at"`
		LastUsed    *time.Time `json:"last_used"`
	}

	keyInfos := make([]KeyInfo, 0, len(keys))
	for _, key := range keys {
		var used float64
		var requests int64
		var lastUsed *time.Time
		if key.UsageStats != nil {
			used = key.UsageStats.TotalCost
			requests = key.UsageStats.TotalRequests
			lastUsed = key.UsageStats.LastUsed
		}
		keyInfos = append(keyInfos, KeyInfo{
			ID:          key.ID,
			Name:        key.Name,
			VirtualKey:  auth.MaskKey(key.Key),
			Budget:      key.Budget,
			MaxRequests: key.MaxRequests,
			Used:        used,
			Requests:    requests,
			Models:      key.Models,
			CreatedAt:   key.CreatedAt,
			LastUsed:    lastUsed,
		})
	}
	slices.SortFunc(keyInfos, func(a, b KeyInfo) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.ID, b.ID))
	})

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(keyInfos); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.virtualKeyManager == nil {
		writeAdminJSONError(w, http.StatusServiceUnavailable, "virtual key manager not configured", "server_error")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAdminRequestBodyBytes)
	var req struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Budget      *float64 `json:"budget"`
		MaxRequests *int64   `json:"max_requests"`
		Models      []string `json:"models"`
		Permissions []string `json:"permissions"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if req.Budget != nil && (math.IsNaN(*req.Budget) || math.IsInf(*req.Budget, 0) || *req.Budget < 0) {
		http.Error(w, "Budget must be non-negative", http.StatusBadRequest)
		return
	}
	if req.MaxRequests != nil && *req.MaxRequests < 0 {
		http.Error(w, "Max requests must be non-negative", http.StatusBadRequest)
		return
	}

	name := req.Name
	if name == "" {
		name = "API Key"
	}
	description := req.Description
	if description == "" {
		description = "Generated via admin UI"
	}

	// Only populate model restrictions when the caller explicitly passes them;
	// never copy capability/permission names into Models (nil allows all models).
	var allowedModels []string
	if len(req.Models) > 0 {
		allowedModels = append([]string(nil), req.Models...)
	}

	keyReq := &auth.KeyRequest{
		Name:        name,
		Description: description,
		Models:      allowedModels,
		MaxRequests: req.MaxRequests,
		Budget:      req.Budget,
	}

	virtualKey, err := a.virtualKeyManager.CreateKey(r.Context(), keyReq)
	if err != nil {
		http.Error(w, "Failed to create key", http.StatusInternalServerError)
		return
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"id":           virtualKey.ID,
		"name":         virtualKey.Name,
		"virtual_key":  virtualKey.Key,
		"budget":       virtualKey.Budget,
		"max_requests": virtualKey.MaxRequests,
		"models":       virtualKey.Models,
		"created_at":   virtualKey.CreatedAt,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.virtualKeyManager == nil {
		writeAdminJSONError(w, http.StatusServiceUnavailable, "virtual key manager not configured", "server_error")
		return
	}

	keyID := r.URL.Query().Get("key")
	if keyID == "" {
		http.Error(w, "Missing 'key' parameter", http.StatusBadRequest)
		return
	}

	if err := a.virtualKeyManager.DeleteKey(r.Context(), keyID); err != nil {
		http.Error(w, "Failed to delete key", http.StatusInternalServerError)
		return
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{"status": "deleted"}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleReload(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeAdminJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}

	a.mu.RLock()
	reloader := a.reloader
	a.mu.RUnlock()

	if reloader == nil {
		writeAdminJSONError(w, http.StatusNotImplemented, "config reload not configured", "server_error")
		return
	}

	if err := reloader.Reload(r.Context()); err != nil {
		writeAdminJSONError(w, http.StatusInternalServerError, "config reload failed", "server_error")
		return
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "reloaded",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleAPIProviders(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeAdminJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}

	a.mu.RLock()
	catalog := a.providerCatalog
	a.mu.RUnlock()

	providers := make([]ProviderSummary, 0)
	if catalog != nil {
		providers = append(providers, catalog.ProviderSummaries()...)
	}
	slices.SortFunc(providers, func(x, y ProviderSummary) int {
		return cmp.Or(cmp.Compare(x.Name, y.Name), cmp.Compare(x.Type, y.Type))
	})

	configured := 0
	for _, p := range providers {
		if p.Configured {
			configured++
		}
	}

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Total      int               `json:"total"`
		Configured int               `json:"configured"`
		Providers  []ProviderSummary `json:"providers"`
	}{
		Total:      len(providers),
		Configured: configured,
		Providers:  providers,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) handleAPIAccounts(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(a.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeAdminJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}

	a.mu.RLock()
	provider := a.accountStatus
	a.mu.RUnlock()

	accounts := make([]AccountPoolStatus, 0)
	if provider != nil {
		accounts = append(accounts, provider.AccountStatuses()...)
	}
	slices.SortFunc(accounts, func(x, y AccountPoolStatus) int {
		return cmp.Or(cmp.Compare(x.Provider, y.Provider), cmp.Compare(x.Region, y.Region))
	})

	setAdminSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Accounts []AccountPoolStatus `json:"accounts"`
	}{
		Accounts: accounts,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (a *AdminServer) getDashboardData(ctx context.Context) (*DashboardData, error) {
	var (
		keyRequests int64
		keyTokens   int64
		keyCost     float64
		activeKeys  int
	)

	if a.virtualKeyManager != nil {
		keys, err := a.virtualKeyManager.ListKeys(ctx)
		if err != nil {
			return nil, err
		}

		for _, key := range keys {
			if key.UsageStats != nil {
				keyRequests += key.UsageStats.TotalRequests
				keyTokens += key.UsageStats.TotalTokens
				keyCost += key.UsageStats.TotalCost
			}
			if key.IsActive {
				activeKeys++
			}
		}
	}

	a.mu.RLock()
	sp := a.statsProvider
	a.mu.RUnlock()

	totalRequests := keyRequests
	activeRequests := int64(0)
	totalTokens := keyTokens
	totalCost := keyCost
	endpointCount := 0

	if sp != nil {
		snap := sp.Stats()
		totalRequests = snap.TotalRequests
		activeRequests = snap.ActiveRequests
		totalTokens = snap.TotalTokens
		totalCost = snap.TotalCostUSD
		endpointCount = snap.EndpointCount
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	memoryUsage := fmt.Sprintf("%.1f MB", float64(memStats.Alloc)/(1024*1024))

	var uptime time.Duration
	if !a.startTime.IsZero() {
		uptime = time.Since(a.startTime).Round(time.Second)
		if uptime < 0 {
			uptime = 0
		}
	}

	return &DashboardData{
		TotalRequests:  totalRequests,
		ActiveRequests: activeRequests,
		TotalTokens:    totalTokens,
		TotalCost:      totalCost,
		ActiveKeys:     activeKeys,
		EndpointCount:  endpointCount,
		SystemStatus: SystemStatus{
			Uptime:     uptime.String(),
			Memory:     memoryUsage,
			Goroutines: runtime.NumGoroutine(),
			Version:    "v1.0.0",
		},
	}, nil
}
