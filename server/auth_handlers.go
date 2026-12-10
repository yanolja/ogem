package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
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
	oidcAuth := s.oidcAuth
	s.mutex.RUnlock()

	if gate != nil {
		return gate
	}
	if oidcAuth != nil {
		return buildAuthGateWithOIDC(cfg, authMgr, oidcAuth)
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

func hasAuthCredentials(r *http.Request) bool {
	if r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" ||
		strings.TrimSpace(r.Header.Get("x-api-key")) != "" ||
		strings.TrimSpace(r.Header.Get("API-KEY")) != "" ||
		strings.TrimSpace(r.Header.Get("x-litellm-api-key")) != "" ||
		strings.TrimSpace(r.Header.Get("x-goog-api-key")) != "" {
		return true
	}
	return r.URL != nil && strings.TrimSpace(r.URL.Query().Get("key")) != ""
}

func (s *ModelProxy) isPublicCatalogEnabled() bool {
	s.mutex.RLock()
	enabled := s.config != nil && s.config.PublicCatalog
	s.mutex.RUnlock()
	return enabled
}

// HandlePublicCatalogAuthentication wraps read-only non-sensitive discovery endpoints
// (models, providers, gateway health). When config.PublicCatalog is explicitly enabled
// and a GET request carries no credentials, it serves the endpoint under AnonymousIdentity
// (still subject to inbound rate limiting). Any request carrying credentials, any non-GET
// request, or any request when PublicCatalog is false goes strictly through HandleAuthentication.
func (s *ModelProxy) HandlePublicCatalogAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	strict := s.HandleAuthentication(handler)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && s.isPublicCatalogEnabled() && !hasAuthCredentials(r) {
			anonReq := r.WithContext(auth.WithIdentity(r.Context(), auth.AnonymousIdentity()))
			if !s.enforceInboundRateLimit(w, anonReq, false) {
				return
			}
			handler(w, anonReq)
			return
		}
		strict(w, r)
	}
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
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" && strings.TrimSpace(r.Header.Get("x-api-key")) == "" {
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
		if r.URL != nil && r.URL.RawQuery != "" {
			q := r.URL.Query()
			if q.Has("key") {
				q.Del("key")
				urlCopy := *r.URL
				urlCopy.RawQuery = q.Encode()
				cloned := authedReq.Clone(ctx)
				cloned.URL = &urlCopy
				authedReq = cloned
			}
		}
		if !s.enforceInboundRateLimitWithProtocol(w, authedReq, errorProtocolGemini) {
			return
		}
		handler(w, authedReq)
	}
}

const realtimeSubprotocolKeyPrefix = "openai-insecure-api-key."

func extractRealtimeSubprotocolKey(headers http.Header) (token string, sanitized []string) {
	rawVals := headers.Values("Sec-WebSocket-Protocol")
	if len(rawVals) == 0 {
		return "", nil
	}
	for _, raw := range rawVals {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, realtimeSubprotocolKeyPrefix) {
				if token == "" {
					token = strings.TrimSpace(strings.TrimPrefix(p, realtimeSubprotocolKeyPrefix))
				}
				continue
			}
			sanitized = append(sanitized, p)
		}
	}
	return token, sanitized
}

// HandleRealtimeAuthentication authenticates /v1/realtime WebSocket upgrade requests,
// supporting standard Bearer/API-key headers as well as browser WebSocket subprotocol
// credentials ("Sec-WebSocket-Protocol: openai-insecure-api-key.<token>"). Extracted
// client tokens are always stripped before forwarding to the Realtime proxy.
func (s *ModelProxy) HandleRealtimeAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subToken, remainingProtos := extractRealtimeSubprotocolKey(r.Header)
		authReq := r
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" &&
			strings.TrimSpace(r.Header.Get("x-api-key")) == "" &&
			strings.TrimSpace(r.Header.Get("x-litellm-api-key")) == "" &&
			subToken != "" {
			cloned := r.Clone(r.Context())
			cloned.Header.Set("Authorization", "Bearer "+subToken)
			authReq = cloned
		}

		id, decision := s.getAuthGate().Authenticate(authReq)
		if !decision.WriteRejection(w) {
			return
		}

		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := r.WithContext(ctx)
		if subToken != "" {
			cloned := authedReq.Clone(ctx)
			cloned.Header.Del("Sec-WebSocket-Protocol")
			if len(remainingProtos) > 0 {
				cloned.Header.Set("Sec-WebSocket-Protocol", strings.Join(remainingProtos, ", "))
			}
			authedReq = cloned
		}
		if !s.enforceInboundRateLimit(w, authedReq, false) {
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

type openRouterKeyRateLimit struct {
	Requests int    `json:"requests"`
	Interval string `json:"interval"`
}

type openRouterKeyData struct {
	Label              string                  `json:"label"`
	Limit              *float64                `json:"limit"`
	LimitRemaining     *float64                `json:"limit_remaining"`
	LimitReset         *string                 `json:"limit_reset"`
	Usage              float64                 `json:"usage"`
	UsageDaily         float64                 `json:"usage_daily"`
	UsageWeekly        float64                 `json:"usage_weekly"`
	UsageMonthly       float64                 `json:"usage_monthly"`
	IsFreeTier         bool                    `json:"is_free_tier"`
	IncludeBYOKInLimit bool                    `json:"include_byok_in_limit"`
	RateLimit          *openRouterKeyRateLimit `json:"rate_limit,omitempty"`
}

type openRouterKeyEnvelope struct {
	Data openRouterKeyData `json:"data"`
	Role string            `json:"role,omitempty"`
}

func (s *ModelProxy) openRouterRateLimitSummary() *openRouterKeyRateLimit {
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg == nil || !cfg.EnableRateLimiting {
		return nil
	}
	rpm := cfg.RateLimitRPM
	if rpm <= 0 {
		rpm = defaultInboundRateLimitRPM
	}
	return &openRouterKeyRateLimit{
		Requests: rpm,
		Interval: "1m",
	}
}

func formatBudgetResetInterval(vk *auth.VirtualKey) *string {
	if vk == nil {
		return nil
	}
	if vk.BudgetDuration > 0 {
		switch vk.BudgetDuration {
		case 24 * time.Hour:
			s := "daily"
			return &s
		case 7 * 24 * time.Hour:
			s := "weekly"
			return &s
		case 30 * 24 * time.Hour:
			s := "monthly"
			return &s
		}
		d := vk.BudgetDuration.String()
		return &d
	}
	if vk.BudgetResetAt != nil {
		formatted := vk.BudgetResetAt.UTC().Format(time.RFC3339)
		return &formatted
	}
	return nil
}

// HandleAuthKeyInfo implements GET /v1/auth/key, GET /v1/key, and OpenRouter
// /api/v1/key & /api/v1/auth/key parity, returning non-secret metadata for the
// caller's own key. Raw key material is NEVER included in the response.
func (s *ModelProxy) HandleAuthKeyInfo(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	useOpenRouterEnvelope := httpRequest.URL.Path == "/v1/key" || IsOpenRouterPrefix(httpRequest.Context())
	id := auth.IdentityFromContext(httpRequest.Context())

	if useOpenRouterEnvelope {
		rl := s.openRouterRateLimitSummary()
		switch id.Role() {
		case auth.RoleMaster:
			globalSpend := float64(s.totalCostMicroUSD.Load()) / 1_000_000.0
			if err := writeJSON(httpResponse, openRouterKeyEnvelope{
				Role: "master",
				Data: openRouterKeyData{
					Label:              "master",
					Usage:              globalSpend,
					UsageDaily:         globalSpend,
					UsageWeekly:        globalSpend,
					UsageMonthly:       globalSpend,
					IsFreeTier:         false,
					IncludeBYOKInLimit: false,
					RateLimit:          rl,
				},
			}); err != nil {
				s.logger.Errorw("Failed to encode OpenRouter master key info response", "error", err)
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
			label := vk.Name
			if label == "" {
				label = vk.ID
			}
			isFree := vk.Budget != nil && *vk.Budget == 0
			if err := writeJSON(httpResponse, openRouterKeyEnvelope{
				Role: "virtual_key",
				Data: openRouterKeyData{
					Label:              label,
					Limit:              vk.Budget,
					LimitRemaining:     remaining,
					LimitReset:         formatBudgetResetInterval(vk),
					Usage:              currentSpend,
					UsageDaily:         currentSpend,
					UsageWeekly:        currentSpend,
					UsageMonthly:       currentSpend,
					IsFreeTier:         isFree,
					IncludeBYOKInLimit: false,
					RateLimit:          rl,
				},
			}); err != nil {
				s.logger.Errorw("Failed to encode OpenRouter virtual key info response", "error", err)
			}
			return

		default:
			if err := writeJSON(httpResponse, openRouterKeyEnvelope{
				Role: "anonymous",
				Data: openRouterKeyData{
					Label:              "anonymous",
					IsFreeTier:         true,
					IncludeBYOKInLimit: false,
					RateLimit:          rl,
				},
			}); err != nil {
				s.logger.Errorw("Failed to encode OpenRouter anonymous key info response", "error", err)
			}
			return
		}
	}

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

type litellmKeyInfoPayload struct {
	Key  string         `json:"key"`
	Info map[string]any `json:"info"`
}

// HandleLiteLLMKeyInfo implements GET /key/info (LiteLLM drop-in parity), supporting
// caller self-inspection and master-authorized "?key=..." lookups without ever exposing
// raw API key values.
func (s *ModelProxy) HandleLiteLLMKeyInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	id := auth.IdentityFromContext(r.Context())
	queryKey := strings.TrimSpace(r.URL.Query().Get("key"))

	var targetVK *auth.VirtualKey
	if queryKey != "" {
		if id.IsMaster() {
			if s.authManager == nil {
				protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
				return
			}
			vk, err := s.authManager.GetKeyByValue(r.Context(), queryKey)
			if err != nil || vk == nil {
				vk, err = s.authManager.GetKey(r.Context(), queryKey)
			}
			if err != nil || vk == nil {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "key_not_found", "Key not found")
				return
			}
			targetVK = vk
		} else {
			vk, ok := id.VirtualKey()
			if !ok || vk == nil || (queryKey != vk.ID && queryKey != vk.Key) {
				protocol.WriteOpenAIError(w, http.StatusForbidden, "permission_error", "insufficient_permissions", "Forbidden")
				return
			}
			targetVK = vk
		}
	} else if id.Role() == auth.RoleVirtualKey {
		vk, ok := id.VirtualKey()
		if !ok || vk == nil {
			protocol.WriteOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Unauthorized")
			return
		}
		targetVK = vk
	}

	if targetVK != nil {
		if s.authManager != nil {
			if fresh, err := s.authManager.GetKey(r.Context(), targetVK.ID); err == nil && fresh != nil {
				targetVK = fresh
			}
		}
		spend := 0.0
		if targetVK.UsageStats != nil {
			spend = targetVK.UsageStats.TotalCost
		}
		masked := auth.MaskKey(targetVK.Key)
		info := map[string]any{
			"key_alias":  targetVK.Name,
			"key_name":   masked,
			"spend":      spend,
			"max_budget": targetVK.Budget,
			"models":     targetVK.Models,
			"is_active":  targetVK.IsActive,
			"metadata":   targetVK.Metadata,
		}
		if targetVK.ExpiresAt != nil {
			info["expires"] = targetVK.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if targetVK.Metadata != nil {
			if u := targetVK.Metadata["user_id"]; u != "" {
				info["user_id"] = u
			}
			if tid := targetVK.Metadata["team_id"]; tid != "" {
				info["team_id"] = tid
			}
		}
		if err := writeJSON(w, litellmKeyInfoPayload{Key: masked, Info: info}); err != nil {
			s.logger.Errorw("Failed to encode LiteLLM key info response", "error", err)
		}
		return
	}

	role := "anonymous"
	if id.IsMaster() {
		role = "master"
	}
	globalSpend := float64(s.totalCostMicroUSD.Load()) / 1_000_000.0
	if err := writeJSON(w, litellmKeyInfoPayload{
		Key: role,
		Info: map[string]any{
			"key_alias": role,
			"spend":     globalSpend,
			"is_active": true,
		},
	}); err != nil {
		s.logger.Errorw("Failed to encode LiteLLM key info response", "error", err)
	}
}

func parseLiteLLMDuration(raw string) (time.Duration, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return 0, nil
	}
	if strings.HasSuffix(trimmed, "mo") {
		n, err := strconv.Atoi(strings.TrimSuffix(trimmed, "mo"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(n) * 30 * 24 * time.Hour, nil
	}
	if strings.HasSuffix(trimmed, "y") {
		n, err := strconv.Atoi(strings.TrimSuffix(trimmed, "y"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(n) * 365 * 24 * time.Hour, nil
	}
	if strings.HasSuffix(trimmed, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(trimmed, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return d, nil
}

type litellmKeyGenerateRequest struct {
	KeyAlias       string            `json:"key_alias,omitempty"`
	Name           string            `json:"name,omitempty"`
	MaxBudget      *float64          `json:"max_budget,omitempty"`
	BudgetDuration string            `json:"budget_duration,omitempty"`
	Duration       string            `json:"duration,omitempty"`
	Models         []string          `json:"models,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	UserID         string            `json:"user_id,omitempty"`
	TeamID         string            `json:"team_id,omitempty"`
	MaxTokens      *int64            `json:"max_tokens,omitempty"`
	MaxRequests    *int64            `json:"max_requests,omitempty"`
}

// HandleLiteLLMCreateKey implements POST /key/generate (master-key guarded control-plane
// LiteLLM parity) mapping LiteLLM parameters onto authManager.CreateKey.
func (s *ModelProxy) HandleLiteLLMCreateKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	if !auth.Enforce(s.getAuthGate().MasterGuard(), w, r) {
		return
	}
	if s.authManager == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
		return
	}

	bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read LiteLLM key generate request body", "error", err)
		writeBodyReadError(w, err)
		return
	}

	var req litellmKeyGenerateRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid LiteLLM key generate request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	name := strings.TrimSpace(req.KeyAlias)
	if name == "" {
		name = strings.TrimSpace(req.Name)
	}
	if name == "" {
		name = "litellm-key"
	}

	var expiresAt *time.Time
	if strings.TrimSpace(req.Duration) != "" {
		dur, durErr := parseLiteLLMDuration(req.Duration)
		if durErr != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_duration", sanitizePublicErrorMessage(durErr.Error(), "Invalid duration"))
			return
		}
		exp := time.Now().UTC().Add(dur)
		expiresAt = &exp
	}

	var budgetDur time.Duration
	if strings.TrimSpace(req.BudgetDuration) != "" {
		dur, durErr := parseLiteLLMDuration(req.BudgetDuration)
		if durErr != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget_duration", sanitizePublicErrorMessage(durErr.Error(), "Invalid budget_duration"))
			return
		}
		budgetDur = dur
	}

	metadata := make(map[string]string, len(req.Metadata)+3)
	for k, v := range req.Metadata {
		metadata[k] = v
	}
	if uid := strings.TrimSpace(req.UserID); uid != "" {
		metadata["user_id"] = uid
	}
	if tid := strings.TrimSpace(req.TeamID); tid != "" {
		metadata["team_id"] = tid
		if metadata["tenant_id"] == "" {
			metadata["tenant_id"] = tid
		}
	}
	if len(metadata) == 0 {
		metadata = nil
	}

	vk, err := s.authManager.CreateKey(r.Context(), &auth.KeyRequest{
		Name:           name,
		Models:         req.Models,
		MaxTokens:      req.MaxTokens,
		MaxRequests:    req.MaxRequests,
		Budget:         req.MaxBudget,
		BudgetDuration: budgetDur,
		Metadata:       metadata,
		ExpiresAt:      expiresAt,
	})
	if err != nil {
		s.logger.Errorw("Failed to generate LiteLLM virtual key", "error", err)
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "key_create_failed", "Failed to create key")
		return
	}

	resp := map[string]any{
		"id":         vk.ID,
		"token_id":   vk.ID,
		"key":        vk.Key,
		"key_name":   auth.MaskKey(vk.Key),
		"key_alias":  vk.Name,
		"max_budget": vk.Budget,
		"models":     vk.Models,
		"metadata":   vk.Metadata,
		"user_id":    strings.TrimSpace(req.UserID),
		"team_id":    strings.TrimSpace(req.TeamID),
	}
	if vk.ExpiresAt != nil {
		resp["expires"] = vk.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if err := writeJSON(w, resp); err != nil {
		s.logger.Errorw("Failed to encode LiteLLM key generate response", "error", err)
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
