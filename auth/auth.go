package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// AuthMethod represents different authentication methods.
type AuthMethod string

const (
	AuthMethodMaster  AuthMethod = "master"
	AuthMethodVirtual AuthMethod = "virtual"
	AuthMethodJWT     AuthMethod = "jwt"
	AuthMethodOAuth2  AuthMethod = "oauth2"
)

type VirtualKey struct {
	ID             string            `json:"id"`
	Key            string            `json:"key"`
	KeyPrefix      string            `json:"key_prefix,omitempty"`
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
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	IsActive       bool              `json:"is_active"`
	Blocked        bool              `json:"blocked,omitempty"`
	BlockedReason  string            `json:"blocked_reason,omitempty"`
	RotatedFrom    string            `json:"rotated_from,omitempty"`
	GraceUntil     *time.Time        `json:"grace_until,omitempty"`
	UsageStats     *UsageStats       `json:"usage_stats,omitempty"`
}

// clonedVKBlock packs a cloned VirtualKey and all its copied scalar/struct pointer
// targets (plus up to 4 allowed models inline) into a single heap allocation.
type clonedVKBlock struct {
	vk            VirtualKey
	usageStats    UsageStats
	maxTokens     int64
	maxRequests   int64
	maxRPM        int64
	maxTPM        int64
	budget        float64
	budgetResetAt time.Time
	expiresAt     time.Time
	graceUntil    time.Time
	lastUsed      time.Time
	modelsInline  [4]string
}

// usageUpdatedVK packs a copy-on-write VirtualKey with updated UsageStats and LastUsed
// into a single heap allocation while sharing immutable metadata, models, and limit pointers.
type usageUpdatedVK struct {
	vk         VirtualKey
	usageStats UsageStats
	lastUsed   time.Time
}

func cloneVirtualKey(src *VirtualKey) *VirtualKey {
	if src == nil {
		return nil
	}
	blk := cloneVirtualKeyBlock(src)
	if src.UsageStats != nil {
		blk.usageStats = *src.UsageStats
		if src.UsageStats.LastUsed != nil {
			blk.lastUsed = *src.UsageStats.LastUsed
			blk.usageStats.LastUsed = &blk.lastUsed
		}
		blk.vk.UsageStats = &blk.usageStats
	}
	return &blk.vk
}

func cloneVirtualKeyBlock(src *VirtualKey) *clonedVKBlock {
	blk := new(clonedVKBlock)
	blk.vk = *src
	dst := &blk.vk
	if src.Models != nil {
		if len(src.Models) > 0 && len(src.Models) <= len(blk.modelsInline) {
			copy(blk.modelsInline[:], src.Models)
			dst.Models = blk.modelsInline[:len(src.Models):len(src.Models)]
		} else {
			dst.Models = make([]string, len(src.Models))
			copy(dst.Models, src.Models)
		}
	}
	if src.MaxTokens != nil {
		blk.maxTokens = *src.MaxTokens
		dst.MaxTokens = &blk.maxTokens
	}
	if src.MaxRequests != nil {
		blk.maxRequests = *src.MaxRequests
		dst.MaxRequests = &blk.maxRequests
	}
	if src.MaxRPM != nil {
		blk.maxRPM = *src.MaxRPM
		dst.MaxRPM = &blk.maxRPM
	}
	if src.MaxTPM != nil {
		blk.maxTPM = *src.MaxTPM
		dst.MaxTPM = &blk.maxTPM
	}
	if src.Budget != nil {
		blk.budget = *src.Budget
		dst.Budget = &blk.budget
	}
	if src.BudgetResetAt != nil {
		blk.budgetResetAt = *src.BudgetResetAt
		dst.BudgetResetAt = &blk.budgetResetAt
	}
	if src.Metadata != nil {
		dst.Metadata = make(map[string]string, len(src.Metadata))
		for k, v := range src.Metadata {
			dst.Metadata[k] = v
		}
	}
	if src.ExpiresAt != nil {
		blk.expiresAt = *src.ExpiresAt
		dst.ExpiresAt = &blk.expiresAt
	}
	if src.GraceUntil != nil {
		blk.graceUntil = *src.GraceUntil
		dst.GraceUntil = &blk.graceUntil
	}
	return blk
}

// cloneVirtualKeyWithOverlay clones src and populates UsageStats from live atomic counters
// without extra allocations for UsageStats or LastUsed.
func cloneVirtualKeyWithOverlay(src *VirtualKey, totalTokens, totalRequests int64, totalCost float64, lastUsedNanos int64) *VirtualKey {
	if src == nil {
		return nil
	}
	blk := cloneVirtualKeyBlock(src)
	blk.usageStats = UsageStats{
		TotalTokens:   totalTokens,
		TotalRequests: totalRequests,
		TotalCost:     totalCost,
	}
	if lastUsedNanos > 0 {
		blk.lastUsed = time.Unix(0, lastUsedNanos)
		blk.usageStats.LastUsed = &blk.lastUsed
	}
	blk.vk.UsageStats = &blk.usageStats
	return &blk.vk
}

// cloneVirtualKeyWithUsage creates a copy-on-write VirtualKey with updated UsageStats
// (and optional budget rollover) in a single heap allocation. Callers must only invoke
// this on immutable internal VirtualKey instances whose Models/Metadata/limit pointers
// are never mutated in place.
func cloneVirtualKeyWithUsage(
	src *VirtualKey,
	tokensDelta, requestsDelta int64,
	costDelta float64,
	usedAt time.Time,
	updateLastUsed bool,
	rolledOver bool,
	newResetAt *time.Time,
) *VirtualKey {
	u := new(usageUpdatedVK)
	u.vk = *src
	if src.UsageStats != nil && !rolledOver {
		u.usageStats = *src.UsageStats
	}
	if rolledOver {
		if newResetAt != nil {
			t := *newResetAt
			u.vk.BudgetResetAt = &t
		} else {
			u.vk.BudgetResetAt = nil
		}
	}
	u.usageStats.TotalTokens += tokensDelta
	u.usageStats.TotalRequests += requestsDelta
	u.usageStats.TotalCost += costDelta
	if updateLastUsed {
		u.lastUsed = usedAt
		u.usageStats.LastUsed = &u.lastUsed
	} else if src.UsageStats != nil && src.UsageStats.LastUsed != nil && !rolledOver {
		u.lastUsed = *src.UsageStats.LastUsed
		u.usageStats.LastUsed = &u.lastUsed
	}
	u.vk.UsageStats = &u.usageStats
	return &u.vk
}

func formatReservationID(prefix string, seq uint64) string {
	var buf [40]byte
	n := copy(buf[:], prefix)
	return string(strconv.AppendUint(buf[:n], seq, 10))
}

func parseReservationID(prefix, id string) (uint64, bool) {
	if len(id) <= len(prefix) || id[:len(prefix)] != prefix {
		return 0, false
	}
	var v uint64
	for i := len(prefix); i < len(id); i++ {
		c := id[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if v > (mathMaxUint64-uint64(c-'0'))/10 {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
	}
	return v, true
}

const (
	mathMaxUint64      = ^uint64(0)
	noopReservationID  = "res_0"
	resSlotIDTableSize = 4096
	resSlotIDTableMask = resSlotIDTableSize - 1
)

var (
	memResSlotOnce sync.Once
	memResSlotIDs  [resSlotIDTableSize]string
	sqlResSlotOnce sync.Once
	sqlResSlotIDs  [resSlotIDTableSize]string
)

func getMemReservationSlotID(seq uint64) string {
	memResSlotOnce.Do(func() {
		for i := range memResSlotIDs {
			memResSlotIDs[i] = formatReservationID("res_", uint64(i+1))
		}
	})
	return memResSlotIDs[(seq-1)&resSlotIDTableMask]
}

func getSQLReservationSlotID(seq uint64) string {
	sqlResSlotOnce.Do(func() {
		for i := range sqlResSlotIDs {
			sqlResSlotIDs[i] = formatReservationID("sqlres_", uint64(i+1))
		}
	})
	return sqlResSlotIDs[(seq-1)&resSlotIDTableMask]
}

func stripeIndexForKeyID(keyID string) uint8 {
	var h uint32 = 2166136261
	for i := 0; i < len(keyID); i++ {
		h ^= uint32(keyID[i])
		h *= 16777619
	}
	return uint8(h & (keyLockStripeCount - 1)) // #nosec G115 -- masked to [0, keyLockStripeCount-1]
}

type UsageStats struct {
	TotalTokens   int64      `json:"total_tokens"`
	TotalRequests int64      `json:"total_requests"`
	TotalCost     float64    `json:"total_cost"`
	LastUsed      *time.Time `json:"last_used,omitempty"`
}

// AuthManager interface for authentication management
type AuthManager interface {
	ValidateKey(ctx context.Context, key string) (*VirtualKey, error)
	CreateKey(ctx context.Context, req *KeyRequest) (*KeyResponse, error)
	ListKeys(ctx context.Context) ([]*VirtualKey, error)
	DeleteKey(ctx context.Context, keyID string) error
}

// AuthContext holds authentication information
type AuthContext struct {
	UserID   string                 `json:"user_id"`
	TenantID string                 `json:"tenant_id,omitempty"`
	KeyID    string                 `json:"key_id,omitempty"`
	Claims   map[string]interface{} `json:"claims,omitempty"`
}

type authContextKey struct{}

// WithAuthContext attaches a verified AuthContext to ctx using an unexported typed key.
func WithAuthContext(ctx context.Context, authCtx *AuthContext) context.Context {
	return context.WithValue(ctx, authContextKey{}, authCtx)
}

// GetAuthContextFromContext extracts a verified AuthContext from ctx.
func GetAuthContextFromContext(ctx context.Context) (*AuthContext, error) {
	if ctx == nil {
		return nil, fmt.Errorf("no auth context found")
	}
	authCtx, ok := ctx.Value(authContextKey{}).(*AuthContext)
	if !ok || authCtx == nil {
		return nil, fmt.Errorf("no auth context found")
	}
	return authCtx, nil
}

// GetAuthContextFromRequest extracts verified auth context from HTTP request.
// Unverified client headers (such as X-User-ID, X-Tenant-ID, X-Key-ID) are never trusted.
func GetAuthContextFromRequest(r *http.Request) *AuthContext {
	if r == nil {
		return nil
	}
	// Check for verified auth context in request context.
	if authCtx, ok := r.Context().Value(authContextKey{}).(*AuthContext); ok && authCtx != nil {
		return authCtx
	}

	// Translate verified Gate Identity when present.
	id := IdentityFromContext(r.Context())
	switch id.Role() {
	case RoleVirtualKey:
		vk, ok := id.VirtualKey()
		if !ok || vk == nil {
			return nil
		}
		return &AuthContext{
			UserID: "virtual:" + vk.ID,
			KeyID:  vk.ID,
			Claims: map[string]interface{}{
				"method":      string(AuthMethodVirtual),
				"username":    vk.Name,
				"virtual_key": vk,
			},
		}
	case RoleMaster:
		return &AuthContext{
			UserID: "master",
			KeyID:  "master",
			Claims: map[string]interface{}{
				"method":      string(AuthMethodMaster),
				"username":    "master",
				"roles":       []string{"admin"},
				"permissions": []string{"*"},
			},
		}
	default:
		return nil
	}
}

// VirtualKeyManager interface for managing virtual keys
type VirtualKeyManager interface {
	CreateKey(ctx context.Context, req *KeyRequest) (*KeyResponse, error)
	ListKeys(ctx context.Context) ([]*VirtualKey, error)
	DeleteKey(ctx context.Context, keyID string) error
	GetKey(ctx context.Context, keyID string) (*VirtualKey, error)
	UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error)
	ValidateKey(ctx context.Context, key string) (*VirtualKey, error)
	UpdateUsage(ctx context.Context, keyID string, tokens int64, requests int64, cost float64) error
}

type KeyRequest struct {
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
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
}

type KeyResponse struct {
	ID             string            `json:"id"`
	Key            string            `json:"key"`
	KeyPrefix      string            `json:"key_prefix,omitempty"`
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
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	SoftBudgetPct  float64           `json:"soft_budget_pct,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	IsActive       bool              `json:"is_active"`
	Blocked        bool              `json:"blocked,omitempty"`
	BlockedReason  string            `json:"blocked_reason,omitempty"`
	UsageStats     *UsageStats       `json:"usage_stats,omitempty"`
}

type Manager interface {
	CreateKey(ctx context.Context, req *KeyRequest) (*VirtualKey, error)
	GetKey(ctx context.Context, keyID string) (*VirtualKey, error)
	GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error)
	ListKeys(ctx context.Context) ([]*VirtualKey, error)
	UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error)
	DeleteKey(ctx context.Context, keyID string) error
	ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error)
	UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error
}

// QuotaReservation represents an active in-flight quota reservation held against a virtual key.
type QuotaReservation struct {
	ID               string
	KeyID            string
	ReservedTokens   int64
	ReservedCost     float64
	ReservedRequests int64
	seq              uint64
}

// QuotaReserver is an optional interface implemented by virtual key managers that
// atomically reserve quota before upstream dispatch and settle actual usage afterward.
type QuotaReserver interface {
	ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error)
	SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error
	ReleaseReservation(ctx context.Context, res QuotaReservation)
}

// KeyLifecycleManager is an optional interface implemented by virtual key managers
// supporting secret rotation (with optional grace period), blocking/unblocking, and budget reset.
type KeyLifecycleManager interface {
	RotateKey(ctx context.Context, keyID string, gracePeriod time.Duration) (*VirtualKey, error)
	BlockKey(ctx context.Context, keyID string, reason string) error
	UnblockKey(ctx context.Context, keyID string) error
	ResetBudget(ctx context.Context, keyID string) error
}

func GenerateAPIKey() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return "ogem-" + hex.EncodeToString(bytes), nil
}

func GenerateKeyID() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return "key_" + hex.EncodeToString(bytes), nil
}

// FormatKeyPrefix returns a non-secret display prefix for an API key (e.g. "ogem-1a2b3c4d").
func FormatKeyPrefix(rawKey string) string {
	const prefixLen = 13
	if len(rawKey) <= prefixLen {
		return rawKey
	}
	return rawKey[:prefixLen]
}
