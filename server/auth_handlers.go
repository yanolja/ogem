package server

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/tenancy"
)

func (s *ModelProxy) getAuthGate() *auth.Gate {
	s.mutex.RLock()
	gate := s.authGate
	cfg := s.config
	authMgr := s.authManager
	s.mutex.RUnlock()

	if gate != nil {
		return gate
	}
	return buildAuthGate(cfg, authMgr)
}

// withCallerTenantContext attaches a verified tenancy.TenantContext to ctx whenever
// the authenticated virtual key carries a tenant binding (e.g., Metadata["tenant_id"]
// or a matching managed tenant ID). Untrusted client headers are never consulted.
func (s *ModelProxy) withCallerTenantContext(ctx context.Context) context.Context {
	tenantID := s.resolveTenantID(ctx)
	if tenantID == "" {
		return ctx
	}
	userID := ""
	if vk, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok && vk != nil {
		userID = vk.ID
	}
	var tenantObj *tenancy.Tenant
	if tm := s.getTenantManager(); tm != nil {
		if fetched, err := tm.GetTenant(ctx, tenantID); err == nil && fetched != nil {
			tenantObj = fetched
		}
	}
	if tenantObj == nil {
		tenantObj = &tenancy.Tenant{ID: tenantID}
	}
	return tenancy.WithTenantContext(ctx, &tenancy.TenantContext{
		Tenant: tenantObj,
		UserID: userID,
	})
}

func (s *ModelProxy) HandleAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, decision := s.getAuthGate().Authenticate(r)
		if !decision.WriteRejection(w) {
			return
		}
		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := r.WithContext(ctx)
		if !s.enforceInboundRateLimit(w, authedReq, false) {
			return
		}
		handler(w, authedReq)
	}
}

// HandleAnthropicAuthentication authenticates requests for /v1/messages* endpoints
// and writes Anthropic-native JSON error envelopes on auth or rate-limit rejections.
func (s *ModelProxy) HandleAnthropicAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, decision := s.getAuthGate().Authenticate(r)
		if decision != auth.DecisionAllow {
			if decision == auth.DecisionForbidden {
				protocol.WriteAnthropicError(w, http.StatusForbidden, "permission_error", "Forbidden")
			} else {
				protocol.WriteAnthropicError(w, http.StatusUnauthorized, "authentication_error", "Unauthorized")
			}
			return
		}
		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := r.WithContext(ctx)
		if !s.enforceInboundRateLimit(w, authedReq, true) {
			return
		}
		handler(w, authedReq)
	}
}

// HandleGeminiAuthentication authenticates native Google Gemini v1beta requests,
// accepting Authorization: Bearer, x-goog-api-key header, or ?key= query parameter,
// and validating strictly through auth.Gate with Google-native JSON errors on denial.
func (s *ModelProxy) HandleGeminiAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authReq := r
		if r.Header.Get("Authorization") == "" && r.Header.Get("x-api-key") == "" {
			googKey := strings.TrimSpace(r.Header.Get("x-goog-api-key"))
			if googKey == "" {
				googKey = strings.TrimSpace(r.URL.Query().Get("key"))
			}
			if googKey != "" {
				cloned := r.Clone(r.Context())
				cloned.Header.Set("Authorization", "Bearer "+googKey)
				authReq = cloned
			}
		}

		id, decision := s.getAuthGate().Authenticate(authReq)
		if decision != auth.DecisionAllow {
			if decision == auth.DecisionForbidden {
				protocol.WriteGeminiError(w, http.StatusForbidden, "PERMISSION_DENIED", "Forbidden")
			} else {
				protocol.WriteGeminiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "API key not valid")
			}
			return
		}

		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := r.WithContext(ctx)
		if !s.enforceInboundRateLimitWithProtocol(w, authedReq, errorProtocolGemini) {
			return
		}
		handler(w, authedReq)
	}
}

// authKeyInfoResponse is the non-secret caller self-inspection payload for GET /v1/auth/key.
type authKeyInfoResponse struct {
	Role            string           `json:"role"`
	ID              string           `json:"id,omitempty"`
	Name            string           `json:"name,omitempty"`
	TenantID        string           `json:"tenant_id,omitempty"`
	MaskedKey       string           `json:"masked_key,omitempty"`
	Models          []string         `json:"models,omitempty"`
	MaxBudget       *float64         `json:"max_budget,omitempty"`
	CurrentSpend    float64          `json:"current_spend,omitempty"`
	RemainingBudget *float64         `json:"remaining_budget,omitempty"`
	MaxTokens       *int64           `json:"max_tokens,omitempty"`
	MaxRequests     *int64           `json:"max_requests,omitempty"`
	IsActive        bool             `json:"is_active"`
	ExpiresAt       *time.Time       `json:"expires_at,omitempty"`
	UsageStats      *auth.UsageStats `json:"usage_stats,omitempty"`
}

// HandleAuthKeyInfo implements GET /v1/auth/key (OpenRouter /api/v1/auth/key &
// LiteLLM /key/info parity), returning non-secret metadata for the caller's own key.
// Raw key material is NEVER included in the response.
func (s *ModelProxy) HandleAuthKeyInfo(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	id := auth.IdentityFromContext(httpRequest.Context())
	switch id.Role() {
	case auth.RoleMaster:
		if err := writeJSON(httpResponse, authKeyInfoResponse{
			Role:     "master",
			IsActive: true,
		}); err != nil {
			s.logger.Errorw("Failed to encode master key info response", "error", err)
		}
		return

	case auth.RoleVirtualKey:
		vk, ok := id.VirtualKey()
		if !ok || vk == nil {
			protocol.WriteOpenAIError(httpResponse, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Unauthorized")
			return
		}
		if s.authManager != nil {
			if fresh, err := s.authManager.GetKey(httpRequest.Context(), vk.ID); err == nil && fresh != nil {
				vk = fresh
			}
		}

		currentSpend := 0.0
		if vk.UsageStats != nil {
			currentSpend = vk.UsageStats.TotalCost
		}
		var remaining *float64
		if vk.Budget != nil {
			rem := math.Max(0, *vk.Budget-currentSpend)
			remaining = &rem
		}

		resp := authKeyInfoResponse{
			Role:            "virtual_key",
			ID:              vk.ID,
			Name:            vk.Name,
			TenantID:        s.resolveTenantID(httpRequest.Context()),
			MaskedKey:       auth.MaskKey(vk.Key),
			Models:          vk.Models,
			MaxBudget:       vk.Budget,
			CurrentSpend:    currentSpend,
			RemainingBudget: remaining,
			MaxTokens:       vk.MaxTokens,
			MaxRequests:     vk.MaxRequests,
			IsActive:        vk.IsActive,
			ExpiresAt:       vk.ExpiresAt,
			UsageStats:      vk.UsageStats,
		}
		if err := writeJSON(httpResponse, resp); err != nil {
			s.logger.Errorw("Failed to encode virtual key info response", "error", err)
		}
		return

	default:
		if err := writeJSON(httpResponse, authKeyInfoResponse{
			Role:     "anonymous",
			IsActive: true,
		}); err != nil {
			s.logger.Errorw("Failed to encode anonymous key info response", "error", err)
		}
	}
}

func keyToResponse(key *auth.VirtualKey, mask bool) auth.KeyResponse {
	keyValue := key.Key
	if mask {
		keyValue = auth.MaskKey(keyValue)
	}
	return auth.KeyResponse{
		ID:             key.ID,
		Key:            keyValue,
		Name:           key.Name,
		Description:    key.Description,
		Models:         key.Models,
		MaxTokens:      key.MaxTokens,
		MaxRequests:    key.MaxRequests,
		Budget:         key.Budget,
		BudgetDuration: key.BudgetDuration,
		BudgetResetAt:  key.BudgetResetAt,
		Metadata:       key.Metadata,
		CreatedAt:      key.CreatedAt,
		ExpiresAt:      key.ExpiresAt,
		IsActive:       key.IsActive,
		UsageStats:     key.UsageStats,
	}
}

func (s *ModelProxy) HandleCreateKey(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	// Only allow master key to create virtual keys
	if !auth.Enforce(s.getAuthGate().MasterGuard(), httpResponse, httpRequest) {
		return
	}
	if s.authManager == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
		return
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxControlBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read create key request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var keyRequest auth.KeyRequest
	if err := json.Unmarshal(bodyBytes, &keyRequest); err != nil {
		s.logger.Warnw("Invalid create key request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	virtualKey, err := s.authManager.CreateKey(httpRequest.Context(), &keyRequest)
	if err != nil {
		s.logger.Errorw("Failed to create virtual key", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "key_create_failed", "Failed to create key")
		return
	}

	response := keyToResponse(virtualKey, false)
	if err := writeJSON(httpResponse, response); err != nil {
		s.logger.Errorw("Failed to encode create key response", "error", err)
	}
}

func (s *ModelProxy) HandleListKeys(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Only allow master key to list virtual keys
	if !auth.Enforce(s.getAuthGate().MasterGuard(), httpResponse, httpRequest) {
		return
	}
	if s.authManager == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
		return
	}

	keys, err := s.authManager.ListKeys(httpRequest.Context())
	if err != nil {
		s.logger.Errorw("Failed to list virtual keys", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "key_list_failed", "Failed to list keys")
		return
	}

	responses := make([]auth.KeyResponse, len(keys))
	for i, key := range keys {
		responses[i] = keyToResponse(key, true)
	}

	if err := writeJSON(httpResponse, responses); err != nil {
		s.logger.Errorw("Failed to encode key list response", "error", err)
	}
}

func (s *ModelProxy) HandleGetKey(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Allow both master key and the key owner to view key details
	keyID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/keys/")
	if keyID == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_key_id", "Key ID required")
		return
	}

	// Check if it's master key or the key itself
	gate := s.getAuthGate()
	if gate.AuthorizeMaster(httpRequest) != auth.DecisionAllow {
		id, decision := gate.Authenticate(httpRequest)
		if !decision.WriteRejection(httpResponse) {
			return
		}
		if id.Role() != auth.RoleVirtualKey || id.KeyID() != keyID {
			protocol.WriteOpenAIError(httpResponse, http.StatusForbidden, "permission_error", "insufficient_permissions", "Forbidden")
			return
		}
	}
	if s.authManager == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
		return
	}

	key, err := s.authManager.GetKey(httpRequest.Context(), keyID)
	if err != nil {
		s.logger.Warnw("Virtual key not found", "key_id", keyID)
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "key_not_found", "Key not found")
		return
	}

	response := keyToResponse(key, true)
	if err := writeJSON(httpResponse, response); err != nil {
		s.logger.Errorw("Failed to encode key response", "error", err)
	}
}

func (s *ModelProxy) HandleDeleteKey(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Only allow master key to delete virtual keys
	if !auth.Enforce(s.getAuthGate().MasterGuard(), httpResponse, httpRequest) {
		return
	}
	if s.authManager == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
		return
	}

	keyID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/keys/")
	if keyID == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_key_id", "Key ID required")
		return
	}

	err := s.authManager.DeleteKey(httpRequest.Context(), keyID)
	if err != nil {
		s.logger.Warnw("Failed to delete virtual key", "error", err, "key_id", keyID)
		protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "key_delete_failed", "Failed to delete key")
		return
	}

	httpResponse.WriteHeader(http.StatusNoContent)
}
