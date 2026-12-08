package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"
)

type VirtualKey struct {
	ID             string            `json:"id"`
	Key            string            `json:"key"`
	Name           string            `json:"name"`
	Description    string            `json:"description,omitempty"`
	Models         []string          `json:"models,omitempty"`
	MaxTokens      *int64            `json:"max_tokens,omitempty"`
	MaxRequests    *int64            `json:"max_requests,omitempty"`
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	IsActive       bool              `json:"is_active"`
	UsageStats     *UsageStats       `json:"usage_stats,omitempty"`
}

func cloneVirtualKey(src *VirtualKey) *VirtualKey {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Models != nil {
		dst.Models = make([]string, len(src.Models))
		copy(dst.Models, src.Models)
	}
	if src.MaxTokens != nil {
		v := *src.MaxTokens
		dst.MaxTokens = &v
	}
	if src.MaxRequests != nil {
		v := *src.MaxRequests
		dst.MaxRequests = &v
	}
	if src.Budget != nil {
		v := *src.Budget
		dst.Budget = &v
	}
	if src.BudgetResetAt != nil {
		t := *src.BudgetResetAt
		dst.BudgetResetAt = &t
	}
	if src.Metadata != nil {
		dst.Metadata = make(map[string]string, len(src.Metadata))
		for k, v := range src.Metadata {
			dst.Metadata[k] = v
		}
	}
	if src.ExpiresAt != nil {
		t := *src.ExpiresAt
		dst.ExpiresAt = &t
	}
	if src.UsageStats != nil {
		stats := *src.UsageStats
		if src.UsageStats.LastUsed != nil {
			t := *src.UsageStats.LastUsed
			stats.LastUsed = &t
		}
		dst.UsageStats = &stats
	}
	return &dst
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
	Models         []string          `json:"models,omitempty"`
	MaxTokens      *int64            `json:"max_tokens,omitempty"`
	MaxRequests    *int64            `json:"max_requests,omitempty"`
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
}

type KeyResponse struct {
	ID             string            `json:"id"`
	Key            string            `json:"key"`
	Name           string            `json:"name"`
	Description    string            `json:"description,omitempty"`
	Models         []string          `json:"models,omitempty"`
	MaxTokens      *int64            `json:"max_tokens,omitempty"`
	MaxRequests    *int64            `json:"max_requests,omitempty"`
	Budget         *float64          `json:"budget,omitempty"`
	BudgetDuration time.Duration     `json:"budget_duration,omitempty"`
	BudgetResetAt  *time.Time        `json:"budget_reset_at,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	IsActive       bool              `json:"is_active"`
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
}

// QuotaReserver is an optional interface implemented by virtual key managers that
// atomically reserve quota before upstream dispatch and settle actual usage afterward.
type QuotaReserver interface {
	ReserveUsage(ctx context.Context, keyValue, model string, estTokens int64, estCost float64) (*VirtualKey, QuotaReservation, error)
	SettleUsage(ctx context.Context, res QuotaReservation, actualTokens int64, actualCost float64) error
	ReleaseReservation(ctx context.Context, res QuotaReservation)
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
