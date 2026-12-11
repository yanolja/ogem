package store

import "time"

// Organization represents a top-level customer or business unit.
type Organization struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Slug           string            `json:"slug"`
	Description    string            `json:"description,omitempty"`
	BudgetUSD      *float64          `json:"budget_usd,omitempty"`
	BudgetDuration string            `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	SpentUSD       float64           `json:"spent_usd"`
	AllowedModels  []string          `json:"allowed_models,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Status         string            `json:"status"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// OrgFilter filters organization list queries.
type OrgFilter struct {
	Status string
	Query  string
	Limit  int
	Offset int
}

// Team represents a team scoped under an organization (or standalone).
type Team struct {
	ID             string            `json:"id"`
	OrgID          string            `json:"org_id,omitempty"`
	Name           string            `json:"name"`
	Description    string            `json:"description,omitempty"`
	BudgetUSD      *float64          `json:"budget_usd,omitempty"`
	BudgetDuration string            `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	SpentUSD       float64           `json:"spent_usd"`
	MaxRPM         *int64            `json:"max_rpm,omitempty"`
	MaxTPM         *int64            `json:"max_tpm,omitempty"`
	AllowedModels  []string          `json:"allowed_models,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Status         string            `json:"status"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// TeamFilter filters team list queries.
type TeamFilter struct {
	OrgID  string
	Status string
	Query  string
	Limit  int
	Offset int
}

// User represents a platform or team user with optional SSO binding and budget.
type User struct {
	ID             string            `json:"id"`
	OrgID          string            `json:"org_id,omitempty"`
	TeamID         string            `json:"team_id,omitempty"`
	Email          string            `json:"email"`
	Name           string            `json:"name"`
	Role           string            `json:"role"`
	SSOSub         string            `json:"sso_sub,omitempty"`
	BudgetUSD      *float64          `json:"budget_usd,omitempty"`
	BudgetDuration string            `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SpentUSD       float64           `json:"spent_usd"`
	Status         string            `json:"status"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// UserFilter filters user list queries.
type UserFilter struct {
	OrgID  string
	TeamID string
	Role   string
	Status string
	Query  string
	Limit  int
	Offset int
}

// VirtualKeyRecord represents a persisted virtual API key row in the virtual_keys table.
type VirtualKeyRecord struct {
	ID             string            `json:"id"`
	KeyHash        string            `json:"key_hash"`
	KeyPrefix      string            `json:"key_prefix"`
	KeyEncOrRaw    string            `json:"-"`
	Name           string            `json:"name"`
	Description    string            `json:"description,omitempty"`
	OrgID          string            `json:"org_id,omitempty"`
	TeamID         string            `json:"team_id,omitempty"`
	UserID         string            `json:"user_id,omitempty"`
	Models         []string          `json:"models,omitempty"`
	MaxTokens      *int64            `json:"max_tokens,omitempty"`
	MaxRequests    *int64            `json:"max_requests,omitempty"`
	MaxRPM         *int64            `json:"max_rpm,omitempty"`
	MaxTPM         *int64            `json:"max_tpm,omitempty"`
	BudgetUSD      *float64          `json:"budget_usd,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	TotalTokens    int64             `json:"total_tokens"`
	TotalRequests  int64             `json:"total_requests"`
	TotalCost      float64           `json:"total_cost"`
	LastUsed       *time.Time        `json:"last_used,omitempty"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	IsActive       bool              `json:"is_active"`
	Blocked        bool              `json:"blocked"`
	BlockedReason  string            `json:"blocked_reason,omitempty"`
	RotatedFrom    string            `json:"rotated_from,omitempty"`
	GraceUntil     *time.Time        `json:"grace_until,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// VirtualKeyFilter filters virtual key list queries.
type VirtualKeyFilter struct {
	OrgID      string
	TeamID     string
	UserID     string
	ActiveOnly bool
	Limit      int
	Offset     int
}

// SpendLog records a single inference request's token usage, latency, and cost.
type SpendLog struct {
	ID               string            `json:"id"`
	RequestID        string            `json:"request_id"`
	Timestamp        time.Time         `json:"timestamp"`
	OrgID            string            `json:"org_id,omitempty"`
	TeamID           string            `json:"team_id,omitempty"`
	UserID           string            `json:"user_id,omitempty"`
	KeyID            string            `json:"key_id,omitempty"`
	KeyName          string            `json:"key_name,omitempty"`
	Provider         string            `json:"provider"`
	Region           string            `json:"region,omitempty"`
	Model            string            `json:"model"`
	RequestedModel   string            `json:"requested_model,omitempty"`
	Endpoint         string            `json:"endpoint,omitempty"`
	StatusCode       int               `json:"status_code"`
	LatencyMs        int64             `json:"latency_ms"`
	TTFTMs           int64             `json:"ttft_ms,omitempty"`
	PromptTokens     int64             `json:"prompt_tokens"`
	CompletionTokens int64             `json:"completion_tokens"`
	TotalTokens      int64             `json:"total_tokens"`
	CachedTokens     int64             `json:"cached_tokens,omitempty"`
	CostUSD          float64           `json:"cost_usd"`
	CacheHit         bool              `json:"cache_hit"`
	Stream           bool              `json:"stream"`
	ErrorMsg         string            `json:"error_msg,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// SpendFilter filters SpendLog queries.
type SpendFilter struct {
	StartTime  *time.Time
	EndTime    *time.Time
	OrgID      string
	TeamID     string
	UserID     string
	KeyID      string
	Provider   string
	Model      string
	StatusCode *int
	CacheHit   *bool
	Limit      int
	Offset     int
}

// SpendAggregateFilter configures rollup aggregation queries over spend_logs.
type SpendAggregateFilter struct {
	StartTime *time.Time
	EndTime   *time.Time
	OrgID     string
	TeamID    string
	UserID    string
	KeyID     string
	Provider  string
	Model     string
	GroupBy   string // "day", "model", "provider", "team", "org", "key", "user"
	Limit     int
}

// SpendBucket holds aggregated spend and usage metrics for a single group key.
type SpendBucket struct {
	GroupKey         string  `json:"group_key"`
	RequestCount     int64   `json:"request_count"`
	ErrorCount       int64   `json:"error_count"`
	CacheHits        int64   `json:"cache_hits"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	AvgLatencyMs     float64 `json:"avg_latency_ms"`
}

// SpendAggregateResult contains overall summary totals and grouped rollup buckets.
type SpendAggregateResult struct {
	GroupBy          string        `json:"group_by,omitempty"`
	TotalRequests    int64         `json:"total_requests"`
	ErrorCount       int64         `json:"error_count"`
	CacheHits        int64         `json:"cache_hits"`
	PromptTokens     int64         `json:"prompt_tokens"`
	CompletionTokens int64         `json:"completion_tokens"`
	TotalTokens      int64         `json:"total_tokens"`
	CachedTokens     int64         `json:"cached_tokens"`
	TotalCostUSD     float64       `json:"total_cost_usd"`
	AvgLatencyMs     float64       `json:"avg_latency_ms"`
	Buckets          []SpendBucket `json:"buckets,omitempty"`
}

// AuditLog represents an immutable, hash-chained security/admin audit record.
type AuditLog struct {
	ID           string    `json:"id"`
	Seq          int64     `json:"seq"`
	Timestamp    time.Time `json:"timestamp"`
	EventType    string    `json:"event_type"`
	Category     string    `json:"category"`
	Severity     string    `json:"severity"`
	ActorID      string    `json:"actor_id,omitempty"`
	ActorEmail   string    `json:"actor_email,omitempty"`
	ActorRole    string    `json:"actor_role,omitempty"`
	Action       string    `json:"action,omitempty"`
	ResourceType string    `json:"resource_type,omitempty"`
	ResourceID   string    `json:"resource_id,omitempty"`
	OrgID        string    `json:"org_id,omitempty"`
	TeamID       string    `json:"team_id,omitempty"`
	IPAddress    string    `json:"ip_address,omitempty"`
	UserAgent    string    `json:"user_agent,omitempty"`
	RequestID    string    `json:"request_id,omitempty"`
	Result       string    `json:"result,omitempty"`
	BeforeJSON   string    `json:"before_json,omitempty"`
	AfterJSON    string    `json:"after_json,omitempty"`
	DetailsJSON  string    `json:"details_json,omitempty"`
	PrevHash     string    `json:"prev_hash"`
	EntryHash    string    `json:"entry_hash"`
}

// AuditFilter filters audit log queries.
type AuditFilter struct {
	StartTime    *time.Time
	EndTime      *time.Time
	EventType    string
	Category     string
	Severity     string
	ActorID      string
	ActorEmail   string
	Action       string
	ResourceType string
	ResourceID   string
	OrgID        string
	TeamID       string
	RequestID    string
	Result       string
	Limit        int
	Offset       int
}

// AuditChainVerification reports the outcome of verifying the SHA-256 audit hash chain.
type AuditChainVerification struct {
	Valid          bool   `json:"valid"`
	EntriesChecked int64  `json:"entries_checked"`
	FirstBrokenID  string `json:"first_broken_id,omitempty"`
	FirstBrokenSeq int64  `json:"first_broken_seq,omitempty"`
	LastHash       string `json:"last_hash,omitempty"`
	Reason         string `json:"reason,omitempty"`
}
