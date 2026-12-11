package tenancy

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/security"
)

const defaultUsageFlushInterval = 2 * time.Second

// TenantManager provides multi-tenancy management capabilities
type TenantManager struct {
	config        *TenantConfig
	tenants       map[string]*Tenant
	usageTracking map[string]*UsageMetrics
	dirtyTenants  map[string]struct{}
	persistence   TenantPersistence
	monitor       *monitoring.MonitoringManager
	logger        *zap.SugaredLogger
	mutex         sync.RWMutex
	persistMu     sync.Mutex

	// Background services
	usageResetTicker *time.Ticker
	cleanupTicker    *time.Ticker
	usageFlushTicker *time.Ticker
	flushInterval    time.Duration
	stopChan         chan struct{}
	stopOnce         sync.Once
	bgWg             sync.WaitGroup
}

// TenantConfig configures the tenant manager
type TenantConfig struct {
	// Enable multi-tenancy
	Enabled bool `yaml:"enabled"`

	// Default tenant configuration
	DefaultTenantType TenantType `yaml:"default_tenant_type"`

	// Usage tracking configuration
	TrackUsage         bool          `yaml:"track_usage"`
	UsageResetInterval time.Duration `yaml:"usage_reset_interval"`
	UsageRetentionDays int           `yaml:"usage_retention_days"`

	// Auto-provisioning
	AllowAutoProvisioning bool       `yaml:"allow_auto_provisioning"`
	AutoProvisioningType  TenantType `yaml:"auto_provisioning_type"`

	// Hierarchical tenancy
	EnableHierarchy bool `yaml:"enable_hierarchy"`
	MaxDepth        int  `yaml:"max_depth"`

	// Tenant isolation
	StrictIsolation bool `yaml:"strict_isolation"`
	SharedResources bool `yaml:"shared_resources"`

	// Storage configuration
	StorageType string `yaml:"storage_type"` // "memory", "database", "sqlite", "postgres", "file", "redis"
	DatabaseURL string `yaml:"database_url,omitempty"`
	FilePath    string `yaml:"file_path,omitempty"`
	RedisURL    string `yaml:"redis_url,omitempty"`

	// Background service intervals
	CleanupInterval time.Duration `yaml:"cleanup_interval"`

	// Limits enforcement
	EnforceLimits      bool    `yaml:"enforce_limits"`
	SoftLimitThreshold float64 `yaml:"soft_limit_threshold"` // 0.8 = 80%

	// Billing integration
	BillingEnabled    bool   `yaml:"billing_enabled"`
	BillingProvider   string `yaml:"billing_provider,omitempty"`
	BillingWebhookURL string `yaml:"billing_webhook_url,omitempty"`
}

// NewTenantManager creates a new tenant manager
func NewTenantManager(config *TenantConfig, _ *security.SecurityManager, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) (*TenantManager, error) {
	return NewTenantManagerWithPersistence(config, nil, nil, monitor, logger)
}

// NewTenantManagerWithPersistence creates a new tenant manager backed by an explicit TenantPersistence
// implementation (for example, NewSQLTenantPersistence sharing the gateway's *store.Store).
func NewTenantManagerWithPersistence(config *TenantConfig, persistence TenantPersistence, _ *security.SecurityManager, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) (*TenantManager, error) {
	if config == nil {
		config = DefaultTenantConfig()
	} else {
		// Ensure essential intervals have default values if not provided to prevent panics.
		if config.UsageResetInterval <= 0 {
			config.UsageResetInterval = time.Hour
		}
		if config.CleanupInterval <= 0 {
			config.CleanupInterval = 24 * time.Hour
		}
	}

	manager := &TenantManager{
		config:        config,
		tenants:       make(map[string]*Tenant),
		usageTracking: make(map[string]*UsageMetrics),
		dirtyTenants:  make(map[string]struct{}),
		persistence:   persistence,
		monitor:       monitor,
		logger:        logger,
		flushInterval: defaultUsageFlushInterval,
		stopChan:      make(chan struct{}),
	}

	// Initialize storage backend and reload persisted tenants
	if err := manager.initializeStorage(); err != nil {
		return nil, fmt.Errorf("failed to initialize tenant storage: %w", err)
	}

	// Start background services
	if config.Enabled {
		manager.startBackgroundServices()
	}

	return manager, nil
}

// DefaultTenantConfig returns default tenant configuration
func DefaultTenantConfig() *TenantConfig {
	return &TenantConfig{
		Enabled:               true,
		DefaultTenantType:     TenantTypePersonal,
		TrackUsage:            true,
		UsageResetInterval:    time.Hour,
		UsageRetentionDays:    90,
		AllowAutoProvisioning: true,
		AutoProvisioningType:  TenantTypePersonal,
		EnableHierarchy:       true,
		MaxDepth:              3,
		StrictIsolation:       true,
		SharedResources:       false,
		StorageType:           "memory",
		CleanupInterval:       24 * time.Hour,
		EnforceLimits:         true,
		SoftLimitThreshold:    0.8,
		BillingEnabled:        false,
	}
}

// CreateTenant creates a new tenant
func (tm *TenantManager) CreateTenant(ctx context.Context, tenant *Tenant) error {
	if !tm.config.Enabled {
		return fmt.Errorf("multi-tenancy is disabled")
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	tm.mutex.Lock()

	// Validate tenant
	if err := tm.validateTenant(tenant); err != nil {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant validation failed: %w", err)
	}

	// Check if tenant already exists
	if _, exists := tm.tenants[tenant.ID]; exists {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant %s already exists", tenant.ID)
	}

	// Set creation metadata
	now := time.Now()
	tenant.CreatedAt = now
	tenant.UpdatedAt = now

	// Set defaults if not provided
	if tenant.Settings == nil {
		tenant.Settings = tm.getDefaultTenantSettings(tenant.Type)
	}
	if tenant.Limits == nil {
		tenant.Limits = DefaultTenantLimits(tenant.Type)
	}
	if tenant.Security == nil {
		tenant.Security = tm.getDefaultTenantSecurity()
	}

	// Store an isolated deep copy so caller mutations cannot race with live state.
	stored := cloneTenant(tenant)
	tm.tenants[stored.ID] = stored

	// Initialize usage tracking
	var snapUsage *UsageMetrics
	if tm.config.TrackUsage {
		usage := &UsageMetrics{
			LastUpdated: now,
		}
		tm.usageTracking[stored.ID] = usage
		snapUsage = cloneUsage(usage)
	}
	delete(tm.dirtyTenants, stored.ID)
	snapTenant := cloneTenant(stored)
	tm.mutex.Unlock()

	// Persist to storage outside tm.mutex (serialized by tm.persistMu).
	if err := tm.persistSnapshot(snapTenant, snapUsage); err != nil {
		tm.mutex.Lock()
		delete(tm.tenants, stored.ID)
		delete(tm.usageTracking, stored.ID)
		delete(tm.dirtyTenants, stored.ID)
		tm.mutex.Unlock()
		return fmt.Errorf("failed to persist tenant: %w", err)
	}

	// Log tenant creation
	if tm.logger != nil {
		tm.logger.Infow("Tenant created",
			"tenant_id", snapTenant.ID,
			"tenant_name", snapTenant.Name,
			"tenant_type", snapTenant.Type,
			"status", snapTenant.Status)
	}

	// Record metrics
	if tm.monitor != nil {
		tm.recordTenantMetric("tenant_created", snapTenant)
	}

	return nil
}

// GetTenant retrieves a deep copy of a tenant by ID.
func (tm *TenantManager) GetTenant(ctx context.Context, tenantID string) (*Tenant, error) {
	tm.mutex.RLock()
	defer tm.mutex.RUnlock()

	tenant, exists := tm.tenants[tenantID]
	if !exists {
		return nil, fmt.Errorf("tenant %s not found", tenantID)
	}

	return cloneTenant(tenant), nil
}

// UpdateTenant updates an existing tenant with an isolated deep copy.
func (tm *TenantManager) UpdateTenant(ctx context.Context, tenant *Tenant) error {
	if !tm.config.Enabled {
		return fmt.Errorf("multi-tenancy is disabled")
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	tm.mutex.Lock()

	// Check if tenant exists
	existing, exists := tm.tenants[tenant.ID]
	if !exists {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant %s not found", tenant.ID)
	}

	// Validate updated tenant
	if err := tm.validateTenant(tenant); err != nil {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant validation failed: %w", err)
	}

	// Preserve creation time
	tenant.CreatedAt = existing.CreatedAt
	tenant.UpdatedAt = time.Now()

	// Store an isolated deep copy
	stored := cloneTenant(tenant)
	tm.tenants[stored.ID] = stored
	delete(tm.dirtyTenants, stored.ID)
	snapTenant := cloneTenant(stored)
	snapUsage := cloneUsage(tm.usageTracking[stored.ID])
	tm.mutex.Unlock()

	// Persist to storage outside tm.mutex.
	if err := tm.persistSnapshot(snapTenant, snapUsage); err != nil {
		tm.mutex.Lock()
		tm.tenants[stored.ID] = existing
		tm.mutex.Unlock()
		return fmt.Errorf("failed to persist tenant: %w", err)
	}

	if tm.logger != nil {
		tm.logger.Infow("Tenant updated",
			"tenant_id", snapTenant.ID,
			"tenant_name", snapTenant.Name)
	}

	if tm.monitor != nil {
		tm.recordTenantMetric("tenant_updated", snapTenant)
	}

	return nil
}

// PatchTenantMetadata atomically merges patch into a tenant's metadata map under lock
// and returns an isolated deep copy of the updated tenant.
func (tm *TenantManager) PatchTenantMetadata(ctx context.Context, tenantID string, patch map[string]string) (*Tenant, error) {
	if !tm.config.Enabled {
		return nil, fmt.Errorf("multi-tenancy is disabled")
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	tm.mutex.Lock()

	tenant, exists := tm.tenants[tenantID]
	if !exists {
		tm.mutex.Unlock()
		return nil, fmt.Errorf("tenant %s not found", tenantID)
	}

	previous := cloneTenant(tenant)
	if tenant.Metadata == nil {
		tenant.Metadata = make(map[string]string, len(patch))
	}
	for k, v := range patch {
		tenant.Metadata[k] = v
	}
	tenant.UpdatedAt = time.Now()
	delete(tm.dirtyTenants, tenantID)
	snapTenant := cloneTenant(tenant)
	snapUsage := cloneUsage(tm.usageTracking[tenantID])
	tm.mutex.Unlock()

	if err := tm.persistSnapshot(snapTenant, snapUsage); err != nil {
		tm.mutex.Lock()
		tm.tenants[tenantID] = previous
		tm.mutex.Unlock()
		return nil, fmt.Errorf("failed to persist tenant metadata patch: %w", err)
	}

	if tm.logger != nil {
		tm.logger.Infow("Tenant metadata patched", "tenant_id", tenantID)
	}
	if tm.monitor != nil {
		tm.recordTenantMetric("tenant_updated", snapTenant)
	}

	return cloneTenant(snapTenant), nil
}

// DeleteTenantMetadataKey atomically deletes key from a tenant's metadata map under lock
// and returns an isolated deep copy of the updated tenant.
func (tm *TenantManager) DeleteTenantMetadataKey(ctx context.Context, tenantID, key string) (*Tenant, error) {
	if !tm.config.Enabled {
		return nil, fmt.Errorf("multi-tenancy is disabled")
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	tm.mutex.Lock()

	tenant, exists := tm.tenants[tenantID]
	if !exists {
		tm.mutex.Unlock()
		return nil, fmt.Errorf("tenant %s not found", tenantID)
	}

	previous := cloneTenant(tenant)
	if tenant.Metadata != nil {
		delete(tenant.Metadata, key)
	}
	tenant.UpdatedAt = time.Now()
	delete(tm.dirtyTenants, tenantID)
	snapTenant := cloneTenant(tenant)
	snapUsage := cloneUsage(tm.usageTracking[tenantID])
	tm.mutex.Unlock()

	if err := tm.persistSnapshot(snapTenant, snapUsage); err != nil {
		tm.mutex.Lock()
		tm.tenants[tenantID] = previous
		tm.mutex.Unlock()
		return nil, fmt.Errorf("failed to persist tenant metadata key deletion: %w", err)
	}

	if tm.logger != nil {
		tm.logger.Infow("Tenant metadata key deleted", "tenant_id", tenantID, "key", key)
	}
	if tm.monitor != nil {
		tm.recordTenantMetric("tenant_updated", snapTenant)
	}

	return cloneTenant(snapTenant), nil
}

// DeleteTenant soft deletes a tenant
func (tm *TenantManager) DeleteTenant(ctx context.Context, tenantID string) error {
	if !tm.config.Enabled {
		return fmt.Errorf("multi-tenancy is disabled")
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	tm.mutex.Lock()

	tenant, exists := tm.tenants[tenantID]
	if !exists {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant %s not found", tenantID)
	}

	// Soft delete
	previous := cloneTenant(tenant)
	now := time.Now()
	tenant.Status = TenantStatusDeleted
	tenant.DeletedAt = &now
	tenant.UpdatedAt = now
	delete(tm.dirtyTenants, tenantID)
	snapTenant := cloneTenant(tenant)
	snapUsage := cloneUsage(tm.usageTracking[tenantID])
	tm.mutex.Unlock()

	// Persist to storage outside tm.mutex.
	if err := tm.persistSnapshot(snapTenant, snapUsage); err != nil {
		tm.mutex.Lock()
		tm.tenants[tenantID] = previous
		tm.mutex.Unlock()
		return fmt.Errorf("failed to persist tenant deletion: %w", err)
	}

	if tm.logger != nil {
		tm.logger.Infow("Tenant deleted",
			"tenant_id", tenantID,
			"tenant_name", snapTenant.Name)
	}

	if tm.monitor != nil {
		tm.recordTenantMetric("tenant_deleted", snapTenant)
	}

	return nil
}

// ListTenants returns all tenants (optionally filtered)
func (tm *TenantManager) ListTenants(ctx context.Context, filter *TenantFilter) ([]*Tenant, error) {
	tm.mutex.RLock()
	defer tm.mutex.RUnlock()

	var tenants []*Tenant

	for _, tenant := range tm.tenants {
		if filter == nil || tm.matchesFilter(tenant, filter) {
			tenants = append(tenants, cloneTenant(tenant))
		}
	}

	return tenants, nil
}

// TenantFilter defines filtering criteria for listing tenants
type TenantFilter struct {
	Status        *TenantStatus `json:"status,omitempty"`
	Type          *TenantType   `json:"type,omitempty"`
	ParentID      *string       `json:"parent_id,omitempty"`
	CreatedAfter  *time.Time    `json:"created_after,omitempty"`
	CreatedBefore *time.Time    `json:"created_before,omitempty"`
}

// CheckAccess validates if a request is authorized for a tenant
func (tm *TenantManager) CheckAccess(ctx context.Context, tenantID, userID string, resource, action string) (*AccessResult, error) {
	tenant, err := tm.GetTenant(ctx, tenantID)
	if err != nil {
		return &AccessResult{Allowed: false, Reason: "tenant not found"}, err
	}

	result := &AccessResult{
		Allowed:   true,
		TenantID:  tenantID,
		UserID:    userID,
		Resource:  resource,
		Action:    action,
		CheckedAt: time.Now(),
	}

	// Check tenant status
	if !tenant.IsActive() {
		result.Allowed = false
		result.Reason = fmt.Sprintf("tenant status is %s", tenant.Status)
		return result, nil
	}

	// Check subscription expiry
	if tenant.IsExpired() {
		result.Allowed = false
		result.Reason = "tenant subscription expired"
		return result, nil
	}

	// Check usage limits
	if tm.config.EnforceLimits {
		limitResult, err := tm.checkUsageLimits(tenant, resource)
		if err != nil {
			tm.logger.Warnw("Failed to check usage limits", "tenant_id", tenantID, "error", err)
		}
		if limitResult != nil && !limitResult.Allowed {
			result.Allowed = false
			result.Reason = limitResult.Reason
			result.LimitResult = limitResult
			return result, nil
		}
	}

	// Additional security checks can be added here

	return result, nil
}

// AccessResult represents the result of an access check
type AccessResult struct {
	Allowed     bool         `json:"allowed"`
	TenantID    string       `json:"tenant_id"`
	UserID      string       `json:"user_id"`
	Resource    string       `json:"resource"`
	Action      string       `json:"action"`
	Reason      string       `json:"reason,omitempty"`
	CheckedAt   time.Time    `json:"checked_at"`
	LimitResult *LimitResult `json:"limit_result,omitempty"`
}

// LimitResult represents the result of a limit check
type LimitResult struct {
	Allowed    bool    `json:"allowed"`
	Reason     string  `json:"reason"`
	LimitType  string  `json:"limit_type"`
	Current    int64   `json:"current"`
	Limit      int64   `json:"limit"`
	Percentage float64 `json:"percentage"`
}

// AdmitRequest atomically checks that tenantID exists, is active, is not expired,
// allows model, and has remaining request, token, and spend quota across hourly,
// daily, and monthly windows for an incoming request with estTokens and estCost.
func (tm *TenantManager) AdmitRequest(ctx context.Context, tenantID, model string, estTokens int64, estCost float64) error {
	if tm == nil || tm.config == nil || !tm.config.Enabled {
		return nil
	}
	if estTokens < 0 {
		estTokens = 0
	}
	if estCost < 0 || math.IsNaN(estCost) || math.IsInf(estCost, 0) {
		estCost = 0
	}

	tm.mutex.RLock()
	defer tm.mutex.RUnlock()

	tenant, exists := tm.tenants[tenantID]
	if !exists {
		return fmt.Errorf("tenant %s not found", tenantID)
	}
	if tenant.Status != TenantStatusActive {
		return fmt.Errorf("tenant %s is not active (status: %s)", tenantID, tenant.Status)
	}
	if tenant.IsExpired() {
		return fmt.Errorf("tenant %s subscription expired", tenantID)
	}
	if model != "" && !tenant.IsModelAllowed(model) {
		return fmt.Errorf("model %s is not allowed for tenant %s", model, tenantID)
	}

	limits := tenant.GetEffectiveLimits()
	if model != "" && limits != nil && limits.ModelLimits != nil {
		if ml, ok := limits.ModelLimits[model]; ok && ml != nil {
			if !ml.Enabled {
				return fmt.Errorf("model %s is disabled for tenant %s", model, tenantID)
			}
			if ml.MaxTokensPerRequest > 0 && estTokens > int64(ml.MaxTokensPerRequest) {
				return fmt.Errorf("estimated tokens %d exceeds model %s max_tokens_per_request %d", estTokens, model, ml.MaxTokensPerRequest)
			}
		}
	}

	if tm.config.EnforceLimits {
		limitRes := tm.checkUsageLimitsWithDeltaLocked(tenant, tm.usageTracking[tenantID], 1, estTokens, estCost)
		if limitRes != nil && !limitRes.Allowed {
			return fmt.Errorf("tenant %s quota exceeded: %s", tenantID, limitRes.Reason)
		}
	}

	return nil
}

// RecordInferenceUsage atomically records request, token, and cost usage for an inference call.
func (tm *TenantManager) RecordInferenceUsage(ctx context.Context, tenantID, model string, tokens int64, cost float64) error {
	if tm == nil || tm.config == nil || !tm.config.Enabled || !tm.config.TrackUsage {
		return nil
	}
	if tenantID == "" {
		return fmt.Errorf("tenant ID is required")
	}
	if tokens < 0 {
		tokens = 0
	}
	if cost < 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		cost = 0
	}

	now := time.Now()

	tm.mutex.Lock()
	if _, exists := tm.tenants[tenantID]; !exists {
		tm.mutex.Unlock()
		return fmt.Errorf("tenant %s not found", tenantID)
	}
	metrics, exists := tm.usageTracking[tenantID]
	if !exists || metrics == nil {
		metrics = &UsageMetrics{LastUpdated: now}
		tm.usageTracking[tenantID] = metrics
	}
	metrics.RequestsThisHour++
	metrics.RequestsThisDay++
	metrics.RequestsThisMonth++
	metrics.TokensThisHour += tokens
	metrics.TokensThisDay += tokens
	metrics.TokensThisMonth += tokens
	metrics.CostThisHour += cost
	metrics.CostThisDay += cost
	metrics.CostThisMonth += cost
	metrics.LastUpdated = now
	tm.markDirtyLocked(tenantID)
	monitor := tm.monitor
	tm.mutex.Unlock()

	if monitor != nil {
		tm.recordUsageMetric(tenantID, &UsageRecord{Type: "request", Count: 1, Model: model, Timestamp: now})
		if tokens > 0 {
			tm.recordUsageMetric(tenantID, &UsageRecord{Type: "token", Count: tokens, Model: model, Timestamp: now})
		}
		if cost > 0 {
			tm.recordUsageMetric(tenantID, &UsageRecord{Type: "cost", Amount: cost, Model: model, Timestamp: now})
		}
	}
	return nil
}

// RecordUsage records usage for a tenant
func (tm *TenantManager) RecordUsage(ctx context.Context, tenantID string, usage *UsageRecord) error {
	if !tm.config.TrackUsage {
		return nil
	}

	tm.mutex.Lock()
	metrics, exists := tm.usageTracking[tenantID]
	if !exists {
		metrics = &UsageMetrics{LastUpdated: time.Now()}
		tm.usageTracking[tenantID] = metrics
	}

	// Update metrics based on usage type
	switch usage.Type {
	case "request":
		metrics.RequestsThisHour += usage.Count
		metrics.RequestsThisDay += usage.Count
		metrics.RequestsThisMonth += usage.Count
	case "token":
		metrics.TokensThisHour += usage.Count
		metrics.TokensThisDay += usage.Count
		metrics.TokensThisMonth += usage.Count
	case "cost":
		metrics.CostThisHour += usage.Amount
		metrics.CostThisDay += usage.Amount
		metrics.CostThisMonth += usage.Amount
	}

	metrics.LastUpdated = time.Now()

	if _, ok := tm.tenants[tenantID]; ok {
		tm.markDirtyLocked(tenantID)
	}
	monitor := tm.monitor
	tm.mutex.Unlock()

	// Record metrics for monitoring
	if monitor != nil {
		tm.recordUsageMetric(tenantID, usage)
	}

	return nil
}

// UsageRecord represents a usage entry
type UsageRecord struct {
	Type      string    `json:"type"` // "request", "token", "cost"
	Count     int64     `json:"count"`
	Amount    float64   `json:"amount"`
	Model     string    `json:"model,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// GetUsageMetrics returns current usage metrics for a tenant
func (tm *TenantManager) GetUsageMetrics(ctx context.Context, tenantID string) (*UsageMetrics, error) {
	tm.mutex.RLock()
	defer tm.mutex.RUnlock()

	metrics, exists := tm.usageTracking[tenantID]
	if !exists {
		return &UsageMetrics{LastUpdated: time.Now()}, nil
	}

	// Return a copy
	metricsCopy := *metrics
	return &metricsCopy, nil
}

// Helper methods

func (tm *TenantManager) validateTenant(tenant *Tenant) error {
	if tenant.ID == "" {
		return fmt.Errorf("tenant ID is required")
	}
	if tenant.Name == "" {
		return fmt.Errorf("tenant name is required")
	}
	if tenant.Type == "" {
		tenant.Type = tm.config.DefaultTenantType
	}
	if tenant.Status == "" {
		tenant.Status = TenantStatusActive
	}

	// Validate hierarchical relationships
	if tm.config.EnableHierarchy && tenant.ParentID != "" {
		if _, exists := tm.tenants[tenant.ParentID]; !exists {
			return fmt.Errorf("parent tenant %s not found", tenant.ParentID)
		}
	}

	return nil
}

func (tm *TenantManager) getDefaultTenantSettings(tenantType TenantType) *TenantSettings {
	settings := &TenantSettings{
		AllowedModels:      []string{"*"},
		AllowedProviders:   []string{"*"},
		Features:           make(map[string]bool),
		EnableMetrics:      true,
		EnableAuditLogging: true,
		LogLevel:           "info",
		DataRegion:         "us-east-1",
	}

	// Set features based on tenant type
	switch tenantType {
	case TenantTypeEnterprise:
		settings.Features["advanced_analytics"] = true
		settings.Features["custom_models"] = true
		settings.Features["priority_support"] = true
		settings.Features["sso"] = true
		settings.Features["audit_logs"] = true
	case TenantTypeTeam:
		settings.Features["team_collaboration"] = true
		settings.Features["shared_workspaces"] = true
		settings.Features["basic_analytics"] = true
	case TenantTypeTrial:
		settings.Features["basic_features"] = true
	default: // Personal
		settings.Features["personal_workspace"] = true
	}

	return settings
}

func (tm *TenantManager) getDefaultTenantSecurity() *TenantSecurity {
	return &TenantSecurity{
		RequireSSO:         false,
		AllowedAuthMethods: []string{"password", "oauth2"},
		SessionTimeout:     24 * time.Hour,
		PIIMaskingEnabled:  true,
		PIIMaskingStrategy: "replace",
		EncryptionRequired: false,
		DataRetentionDays:  90,
		AuditRetentionDays: 365,
		RequireMFA:         false,
		PasswordPolicy: &PasswordPolicy{
			MinLength:        8,
			RequireUppercase: true,
			RequireLowercase: true,
			RequireNumbers:   true,
			RequireSymbols:   false,
			MaxAge:           90 * 24 * time.Hour,
			PreventReuse:     5,
		},
	}
}

func (tm *TenantManager) matchesFilter(tenant *Tenant, filter *TenantFilter) bool {
	if filter == nil {
		return true
	}
	if filter.Status != nil && tenant.Status != *filter.Status {
		return false
	}
	if filter.Type != nil && tenant.Type != *filter.Type {
		return false
	}
	if filter.ParentID != nil && tenant.ParentID != *filter.ParentID {
		return false
	}
	if filter.CreatedAfter != nil && tenant.CreatedAt.Before(*filter.CreatedAfter) {
		return false
	}
	if filter.CreatedBefore != nil && tenant.CreatedAt.After(*filter.CreatedBefore) {
		return false
	}
	return true
}

func (tm *TenantManager) checkUsageLimits(tenant *Tenant, resource string) (*LimitResult, error) {
	if tenant == nil {
		return &LimitResult{
			Allowed:   false,
			Reason:    "tenant not found",
			LimitType: "tenant_status",
		}, nil
	}

	tm.mutex.RLock()
	usage := tm.usageTracking[tenant.ID]
	var usageCopy *UsageMetrics
	if usage != nil {
		cp := *usage
		usageCopy = &cp
	}
	tm.mutex.RUnlock()

	return tm.checkUsageLimitsWithDeltaLocked(tenant, usageCopy, 0, 0, 0), nil
}

func (tm *TenantManager) checkUsageLimitsWithDeltaLocked(
	tenant *Tenant,
	usage *UsageMetrics,
	deltaRequests int64,
	deltaTokens int64,
	deltaCost float64,
) *LimitResult {
	if tenant == nil {
		return &LimitResult{
			Allowed:   false,
			Reason:    "tenant not found",
			LimitType: "tenant_status",
		}
	}
	if tenant.Status != TenantStatusActive {
		return &LimitResult{
			Allowed:   false,
			Reason:    fmt.Sprintf("tenant status is %s", tenant.Status),
			LimitType: "tenant_status",
		}
	}
	if tenant.IsExpired() {
		return &LimitResult{
			Allowed:   false,
			Reason:    "tenant subscription expired",
			LimitType: "subscription_expired",
		}
	}

	limits := tenant.GetEffectiveLimits()
	if limits == nil {
		return nil
	}
	if usage == nil {
		usage = &UsageMetrics{}
	}

	intChecks := []struct {
		current   int64
		delta     int64
		limit     int64
		limitType string
		reason    string
	}{
		{usage.RequestsThisHour, deltaRequests, limits.RequestsPerHour, "requests_per_hour", "hourly request limit exceeded"},
		{usage.RequestsThisDay, deltaRequests, limits.RequestsPerDay, "requests_per_day", "daily request limit exceeded"},
		{usage.RequestsThisMonth, deltaRequests, limits.RequestsPerMonth, "requests_per_month", "monthly request limit exceeded"},
		{usage.TokensThisHour, deltaTokens, limits.TokensPerHour, "tokens_per_hour", "hourly token limit exceeded"},
		{usage.TokensThisDay, deltaTokens, limits.TokensPerDay, "tokens_per_day", "daily token limit exceeded"},
		{usage.TokensThisMonth, deltaTokens, limits.TokensPerMonth, "tokens_per_month", "monthly token limit exceeded"},
	}

	for _, c := range intChecks {
		if c.limit <= 0 {
			continue
		}
		projected := c.current + c.delta
		pct := float64(projected) / float64(c.limit)
		if c.current >= c.limit || (c.delta > 0 && projected > c.limit) {
			return &LimitResult{
				Allowed:    false,
				Reason:     c.reason,
				LimitType:  c.limitType,
				Current:    c.current,
				Limit:      c.limit,
				Percentage: pct * 100,
			}
		}
		if tm.config != nil && tm.config.SoftLimitThreshold > 0 && pct >= tm.config.SoftLimitThreshold && tm.logger != nil {
			tm.logger.Warnw("Approaching tenant quota limit",
				"tenant_id", tenant.ID,
				"limit_type", c.limitType,
				"current", c.current,
				"limit", c.limit,
				"percentage", pct*100)
		}
	}

	costChecks := []struct {
		current   float64
		delta     float64
		limit     float64
		limitType string
		reason    string
	}{
		{usage.CostThisHour, deltaCost, limits.CostPerHour, "cost_per_hour", "hourly cost limit exceeded"},
		{usage.CostThisDay, deltaCost, limits.CostPerDay, "cost_per_day", "daily cost limit exceeded"},
		{usage.CostThisMonth, deltaCost, limits.CostPerMonth, "cost_per_month", "monthly cost limit exceeded"},
	}

	for _, c := range costChecks {
		if c.limit <= 0 {
			continue
		}
		projected := c.current + c.delta
		pct := projected / c.limit
		if c.current >= c.limit || (c.delta > 0 && projected > c.limit) {
			return &LimitResult{
				Allowed:    false,
				Reason:     c.reason,
				LimitType:  c.limitType,
				Current:    int64(math.Round(c.current * 1000)),
				Limit:      int64(math.Round(c.limit * 1000)),
				Percentage: pct * 100,
			}
		}
		if tm.config != nil && tm.config.SoftLimitThreshold > 0 && pct >= tm.config.SoftLimitThreshold && tm.logger != nil {
			tm.logger.Warnw("Approaching tenant cost limit",
				"tenant_id", tenant.ID,
				"limit_type", c.limitType,
				"current", c.current,
				"limit", c.limit,
				"percentage", pct*100)
		}
	}

	return nil
}

func (tm *TenantManager) initializeStorage() error {
	if tm.persistence == nil {
		storageType := strings.ToLower(strings.TrimSpace(tm.config.StorageType))
		dbURL := strings.TrimSpace(tm.config.DatabaseURL)
		filePath := strings.TrimSpace(tm.config.FilePath)

		switch storageType {
		case "", "memory":
			if dbURL != "" {
				p, err := newOwnedSQLTenantPersistence("", dbURL)
				if err != nil {
					return err
				}
				tm.persistence = p
			} else if filePath != "" {
				p, err := NewFileTenantPersistence(filePath)
				if err != nil {
					return err
				}
				tm.persistence = p
			}
		case "database", "sql", "sqlite", "sqlite3", "postgres", "postgresql":
			if dbURL != "" {
				driver := ""
				switch storageType {
				case "sqlite", "sqlite3":
					driver = "sqlite"
				case "postgres", "postgresql":
					driver = "postgres"
				}
				p, err := newOwnedSQLTenantPersistence(driver, dbURL)
				if err != nil {
					return err
				}
				tm.persistence = p
			} else if filePath != "" {
				p, err := NewFileTenantPersistence(filePath)
				if err != nil {
					return err
				}
				tm.persistence = p
			} else {
				return fmt.Errorf("storage_type %q requires database_url or file_path", tm.config.StorageType)
			}
		case "file":
			target := filePath
			if target == "" {
				target = dbURL
			}
			p, err := NewFileTenantPersistence(target)
			if err != nil {
				return err
			}
			tm.persistence = p
		default:
			if dbURL != "" {
				p, err := newOwnedSQLTenantPersistence("", dbURL)
				if err != nil {
					return err
				}
				tm.persistence = p
			} else if filePath != "" {
				p, err := NewFileTenantPersistence(filePath)
				if err != nil {
					return err
				}
				tm.persistence = p
			}
		}
	}

	if tm.persistence != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		snapshots, err := tm.persistence.LoadAll(ctx)
		if err != nil {
			_ = tm.persistence.Close()
			tm.persistence = nil
			return fmt.Errorf("failed to reload persisted tenants: %w", err)
		}
		for _, snap := range snapshots {
			if snap == nil || snap.Tenant == nil || snap.Tenant.ID == "" {
				continue
			}
			cloned := cloneTenant(snap.Tenant)
			tm.tenants[cloned.ID] = cloned
			if snap.Usage != nil {
				u := *snap.Usage
				tm.usageTracking[cloned.ID] = &u
			} else if tm.config.TrackUsage {
				tm.usageTracking[cloned.ID] = &UsageMetrics{LastUpdated: cloned.UpdatedAt}
			}
		}
	}

	if tm.logger != nil {
		tm.logger.Infow("Tenant storage initialized",
			"type", tm.config.StorageType,
			"persistent", tm.persistence != nil,
			"loaded_tenants", len(tm.tenants))
	}
	return nil
}

func (tm *TenantManager) persistSnapshot(tenant *Tenant, usage *UsageMetrics) error {
	if tm.persistence == nil || tenant == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return tm.persistence.SaveTenant(ctx, tenant, usage)
}

func (tm *TenantManager) markDirtyLocked(tenantID string) {
	if tm.persistence == nil || tenantID == "" {
		return
	}
	if tm.dirtyTenants == nil {
		tm.dirtyTenants = make(map[string]struct{})
	}
	tm.dirtyTenants[tenantID] = struct{}{}
}

func (tm *TenantManager) flushDirtyTenants() {
	if tm == nil || tm.persistence == nil {
		return
	}

	// Fast check without acquiring persistMu when nothing is dirty.
	tm.mutex.RLock()
	empty := len(tm.dirtyTenants) == 0
	tm.mutex.RUnlock()
	if empty {
		return
	}

	tm.persistMu.Lock()
	defer tm.persistMu.Unlock()

	type dirtySnapshot struct {
		tenant *Tenant
		usage  *UsageMetrics
	}

	tm.mutex.Lock()
	if len(tm.dirtyTenants) == 0 {
		tm.mutex.Unlock()
		return
	}
	dirty := tm.dirtyTenants
	tm.dirtyTenants = make(map[string]struct{})
	batch := make([]dirtySnapshot, 0, len(dirty))
	for id := range dirty {
		if tenant, ok := tm.tenants[id]; ok && tenant != nil {
			batch = append(batch, dirtySnapshot{
				tenant: cloneTenant(tenant),
				usage:  cloneUsage(tm.usageTracking[id]),
			})
		}
	}
	tm.mutex.Unlock()

	var failedIDs []string
	for _, item := range batch {
		if err := tm.persistSnapshot(item.tenant, item.usage); err != nil {
			failedIDs = append(failedIDs, item.tenant.ID)
			if tm.logger != nil {
				tm.logger.Warnw("Failed to asynchronously persist tenant usage", "tenant_id", item.tenant.ID, "error", err)
			}
		}
	}

	if len(failedIDs) > 0 {
		tm.mutex.Lock()
		for _, id := range failedIDs {
			if _, ok := tm.tenants[id]; ok {
				tm.markDirtyLocked(id)
			}
		}
		tm.mutex.Unlock()
	}
}

func (tm *TenantManager) startBackgroundServices() {
	// Usage reset service
	if tm.config.TrackUsage {
		tm.usageResetTicker = time.NewTicker(tm.config.UsageResetInterval)
		tm.bgWg.Add(1)
		go tm.runUsageResetService()
	}

	// Cleanup service
	tm.cleanupTicker = time.NewTicker(tm.config.CleanupInterval)
	tm.bgWg.Add(1)
	go tm.runCleanupService()

	// Async dirty-tenant usage persistence flush service
	if tm.persistence != nil {
		interval := tm.flushInterval
		if interval <= 0 {
			interval = defaultUsageFlushInterval
		}
		tm.usageFlushTicker = time.NewTicker(interval)
		tm.bgWg.Add(1)
		go tm.runUsageFlushService()
	}
}

func (tm *TenantManager) runUsageResetService() {
	defer tm.bgWg.Done()
	for {
		select {
		case <-tm.usageResetTicker.C:
			tm.resetUsageCounters()
		case <-tm.stopChan:
			return
		}
	}
}

func (tm *TenantManager) runCleanupService() {
	defer tm.bgWg.Done()
	for {
		select {
		case <-tm.cleanupTicker.C:
			tm.cleanupExpiredData()
		case <-tm.stopChan:
			return
		}
	}
}

func (tm *TenantManager) runUsageFlushService() {
	defer tm.bgWg.Done()
	for {
		select {
		case <-tm.usageFlushTicker.C:
			tm.flushDirtyTenants()
		case <-tm.stopChan:
			return
		}
	}
}

func (tm *TenantManager) resetUsageCounters() {
	tm.mutex.Lock()

	now := time.Now()
	for tenantID, usage := range tm.usageTracking {
		// Reset hourly counters every hour
		if now.Sub(usage.LastUpdated) >= time.Hour {
			usage.RequestsThisHour = 0
			usage.TokensThisHour = 0
			usage.CostThisHour = 0
		}

		// Reset daily counters at midnight
		if now.Hour() == 0 && usage.LastUpdated.Day() != now.Day() {
			usage.RequestsThisDay = 0
			usage.TokensThisDay = 0
			usage.CostThisDay = 0
		}

		// Reset monthly counters at month start
		if now.Day() == 1 && usage.LastUpdated.Month() != now.Month() {
			usage.RequestsThisMonth = 0
			usage.TokensThisMonth = 0
			usage.CostThisMonth = 0
		}

		usage.LastUpdated = now
		if _, ok := tm.tenants[tenantID]; ok {
			tm.markDirtyLocked(tenantID)
		}
	}
	tm.mutex.Unlock()

	tm.flushDirtyTenants()
}

func (tm *TenantManager) cleanupExpiredData() {
	tm.mutex.Lock()

	now := time.Now()
	retentionPeriod := time.Duration(tm.config.UsageRetentionDays) * 24 * time.Hour

	// Clean up old usage data
	for tenantID, usage := range tm.usageTracking {
		if now.Sub(usage.LastUpdated) > retentionPeriod {
			delete(tm.usageTracking, tenantID)
		}
	}

	// Clean up deleted tenants after retention period
	var purgeIDs []string
	for tenantID, tenant := range tm.tenants {
		if tenant.Status == TenantStatusDeleted && tenant.DeletedAt != nil {
			if now.Sub(*tenant.DeletedAt) > retentionPeriod {
				delete(tm.tenants, tenantID)
				delete(tm.usageTracking, tenantID)
				delete(tm.dirtyTenants, tenantID)
				purgeIDs = append(purgeIDs, tenantID)
			}
		}
	}
	tm.mutex.Unlock()

	if len(purgeIDs) > 0 && tm.persistence != nil {
		tm.persistMu.Lock()
		defer tm.persistMu.Unlock()
		for _, tenantID := range purgeIDs {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := tm.persistence.DeleteTenant(ctx, tenantID); err != nil && tm.logger != nil {
				tm.logger.Warnw("Failed to purge deleted tenant from persistence", "tenant_id", tenantID, "error", err)
			}
			cancel()
		}
	}
}

func (tm *TenantManager) recordTenantMetric(action string, tenant *Tenant) {
	metric := &monitoring.Metric{
		Name:  "tenant_operations_total",
		Type:  monitoring.MetricTypeCounter,
		Value: 1,
		Labels: map[string]string{
			"action":      action,
			"tenant_type": string(tenant.Type),
			"tenant_id":   tenant.ID,
		},
		Timestamp: time.Now(),
	}

	if err := tm.monitor.RecordMetric(metric); err != nil {
		tm.logger.Warnw("Failed to record tenant metric", "error", err)
	}
}

func (tm *TenantManager) recordUsageMetric(tenantID string, usage *UsageRecord) {
	metric := &monitoring.Metric{
		Name:  "tenant_usage_total",
		Type:  monitoring.MetricTypeCounter,
		Value: float64(usage.Count),
		Labels: map[string]string{
			"tenant_id": tenantID,
			"type":      usage.Type,
			"model":     usage.Model,
			"provider":  usage.Provider,
		},
		Timestamp: usage.Timestamp,
	}

	if err := tm.monitor.RecordMetric(metric); err != nil {
		tm.logger.Warnw("Failed to record usage metric", "error", err)
	}
}

// Stop gracefully stops the tenant manager, flushing any dirty tenant usage synchronously
// before closing the persistence backend. Safe to call multiple times.
func (tm *TenantManager) Stop() {
	if tm == nil {
		return
	}
	tm.stopOnce.Do(func() {
		if tm.stopChan != nil {
			close(tm.stopChan)
		}

		if tm.usageResetTicker != nil {
			tm.usageResetTicker.Stop()
		}
		if tm.cleanupTicker != nil {
			tm.cleanupTicker.Stop()
		}
		if tm.usageFlushTicker != nil {
			tm.usageFlushTicker.Stop()
		}

		// Wait for background goroutines to exit before final synchronous flush and Close.
		tm.bgWg.Wait()
		tm.flushDirtyTenants()

		if tm.persistence != nil {
			if err := tm.persistence.Close(); err != nil && tm.logger != nil {
				tm.logger.Warnw("Failed to close tenant persistence", "error", err)
			}
		}

		if tm.logger != nil {
			tm.logger.Info("Tenant manager stopped")
		}
	})
}

// Close flushes dirty tenant usage and stops the tenant manager.
func (tm *TenantManager) Close() error {
	tm.Stop()
	return nil
}

// GetTenantStats returns overall tenant statistics
func (tm *TenantManager) GetTenantStats() map[string]interface{} {
	tm.mutex.RLock()
	defer tm.mutex.RUnlock()

	stats := make(map[string]interface{})

	// Count tenants by status and type
	statusCounts := make(map[TenantStatus]int)
	typeCounts := make(map[TenantType]int)

	for _, tenant := range tm.tenants {
		statusCounts[tenant.Status]++
		typeCounts[tenant.Type]++
	}

	stats["total_tenants"] = len(tm.tenants)
	stats["tenants_by_status"] = statusCounts
	stats["tenants_by_type"] = typeCounts
	stats["usage_tracking_enabled"] = tm.config.TrackUsage
	stats["tracked_usage_entries"] = len(tm.usageTracking)

	return stats
}
