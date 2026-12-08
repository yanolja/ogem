package server

import (
	"net/http"
	"strings"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/protocol"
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

func (s *ModelProxy) HandleAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, decision := s.getAuthGate().Authenticate(r)
		if !decision.WriteRejection(w) {
			return
		}
		authedReq := r.WithContext(auth.WithIdentity(r.Context(), id))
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
		authedReq := r.WithContext(auth.WithIdentity(r.Context(), id))
		if !s.enforceInboundRateLimit(w, authedReq, true) {
			return
		}
		handler(w, authedReq)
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
		s.logger.Warnw("Invalid create key request JSON", "error", err)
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
