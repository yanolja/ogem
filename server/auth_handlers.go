package server

import (
	"net/http"
	"strings"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
)

func (s *ModelProxy) getAuthGate() *auth.Gate {
	if s.authGate != nil {
		return s.authGate
	}
	var apiKey, masterKey auth.Secret
	var enableVirtualKeys bool
	if s.config != nil {
		apiKey = auth.NewSecret(s.config.OgemApiKey)
		masterKey = auth.NewSecret(s.config.MasterApiKey)
		enableVirtualKeys = s.config.EnableVirtualKeys
	}
	return auth.NewGate(auth.GateConfig{
		APIKey:            apiKey,
		MasterKey:         masterKey,
		VirtualKeys:       s.authManager,
		EnableVirtualKeys: enableVirtualKeys,
	})
}

func (s *ModelProxy) HandleAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return s.getAuthGate().Middleware(handler)
}

func keyToResponse(key *auth.VirtualKey, mask bool) auth.KeyResponse {
	keyValue := key.Key
	if mask {
		keyValue = auth.MaskKey(keyValue)
	}
	return auth.KeyResponse{
		ID:          key.ID,
		Key:         keyValue,
		Name:        key.Name,
		Description: key.Description,
		Models:      key.Models,
		MaxTokens:   key.MaxTokens,
		MaxRequests: key.MaxRequests,
		Budget:      key.Budget,
		Metadata:    key.Metadata,
		CreatedAt:   key.CreatedAt,
		ExpiresAt:   key.ExpiresAt,
		IsActive:    key.IsActive,
		UsageStats:  key.UsageStats,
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

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxControlBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var keyRequest auth.KeyRequest
	if err := json.Unmarshal(bodyBytes, &keyRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	virtualKey, err := s.authManager.CreateKey(httpRequest.Context(), &keyRequest)
	if err != nil {
		s.logger.Errorw("Failed to create virtual key", "error", err)
		http.Error(httpResponse, "Failed to create key", http.StatusInternalServerError)
		return
	}

	response := keyToResponse(virtualKey, false)
	if err := writeJSON(httpResponse, response); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) HandleListKeys(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Only allow master key to list virtual keys
	if !auth.Enforce(s.getAuthGate().MasterGuard(), httpResponse, httpRequest) {
		return
	}

	keys, err := s.authManager.ListKeys(httpRequest.Context())
	if err != nil {
		s.logger.Errorw("Failed to list virtual keys", "error", err)
		http.Error(httpResponse, "Failed to list keys", http.StatusInternalServerError)
		return
	}

	responses := make([]auth.KeyResponse, len(keys))
	for i, key := range keys {
		responses[i] = keyToResponse(key, true)
	}

	if err := writeJSON(httpResponse, responses); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) HandleGetKey(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Allow both master key and the key owner to view key details
	keyID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/keys/")
	if keyID == "" {
		http.Error(httpResponse, "Key ID required", http.StatusBadRequest)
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
			http.Error(httpResponse, "Forbidden", http.StatusForbidden)
			return
		}
	}

	key, err := s.authManager.GetKey(httpRequest.Context(), keyID)
	if err != nil {
		s.logger.Errorw("Failed to get virtual key", "error", err, "key_id", keyID)
		http.Error(httpResponse, "Key not found", http.StatusNotFound)
		return
	}

	response := keyToResponse(key, true)
	if err := writeJSON(httpResponse, response); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) HandleDeleteKey(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Only allow master key to delete virtual keys
	if !auth.Enforce(s.getAuthGate().MasterGuard(), httpResponse, httpRequest) {
		return
	}

	keyID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/keys/")
	if keyID == "" {
		http.Error(httpResponse, "Key ID required", http.StatusBadRequest)
		return
	}

	err := s.authManager.DeleteKey(httpRequest.Context(), keyID)
	if err != nil {
		s.logger.Errorw("Failed to delete virtual key", "error", err, "key_id", keyID)
		http.Error(httpResponse, "Failed to delete key", http.StatusInternalServerError)
		return
	}

	httpResponse.WriteHeader(http.StatusNoContent)
}
