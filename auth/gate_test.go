package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestSecret(t *testing.T) {
	t.Run("zero value fails closed", func(t *testing.T) {
		var s Secret
		assert.False(t, s.IsSet())
		assert.False(t, s.Matches(""))
		assert.False(t, s.Matches("anything"))
		assert.Equal(t, "", s.String())
	})

	t.Run("constant-time matching and redaction", func(t *testing.T) {
		s := NewSecret("super-secret-master-key")
		assert.True(t, s.IsSet())
		assert.True(t, s.Matches("super-secret-master-key"))
		assert.False(t, s.Matches("super-secret-master-ke"))
		assert.False(t, s.Matches("super-secret-master-key2"))
		assert.False(t, s.Matches(""))
		assert.Equal(t, "[REDACTED]", s.String())
		assert.Equal(t, "[REDACTED]", s.GoString())

		text, err := s.MarshalText()
		require.NoError(t, err)
		assert.Equal(t, "[REDACTED]", string(text))
	})
}

func TestMaskKey(t *testing.T) {
	assert.Equal(t, "", MaskKey(""))
	assert.Equal(t, "****", MaskKey("short"))
	assert.Equal(t, "ogem-****cdef", MaskKey("ogem-0123456789abcdef"))
	assert.Equal(t, "sk-****9999", MaskKey("sk-test-key-9999"))
}

func TestProtect_NilGuardFailsClosed(t *testing.T) {
	called := false
	handler := Protect(nil, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.False(t, called)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestGate_AuthorizeMaster(t *testing.T) {
	t.Run("unset master key fails closed", func(t *testing.T) {
		gate := NewGate(GateConfig{APIKey: NewSecret("api-key")})
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.Header.Set("Authorization", "Bearer api-key")
		assert.Equal(t, DecisionForbidden, gate.AuthorizeMaster(req))
	})

	t.Run("missing or malformed header returns unauthorized", func(t *testing.T) {
		gate := NewGate(GateConfig{MasterKey: NewSecret("master-secret")})

		reqMissing := httptest.NewRequest(http.MethodGet, "/admin", nil)
		assert.Equal(t, DecisionUnauthorized, gate.AuthorizeMaster(reqMissing))

		reqMalformed := httptest.NewRequest(http.MethodGet, "/admin", nil)
		reqMalformed.Header.Set("Authorization", "Basic abc")
		assert.Equal(t, DecisionUnauthorized, gate.AuthorizeMaster(reqMalformed))
	})

	t.Run("wrong key forbidden and valid master key allowed", func(t *testing.T) {
		gate := NewGate(GateConfig{MasterKey: NewSecret("master-secret")})

		reqWrong := httptest.NewRequest(http.MethodGet, "/admin", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-secret")
		assert.Equal(t, DecisionForbidden, gate.AuthorizeMaster(reqWrong))

		reqValid := httptest.NewRequest(http.MethodGet, "/admin", nil)
		reqValid.Header.Set("Authorization", "Bearer master-secret")
		assert.Equal(t, DecisionAllow, gate.AuthorizeMaster(reqValid))
	})

	t.Run("x-api-key and x-litellm-api-key are never accepted for master authorization", func(t *testing.T) {
		gate := NewGate(GateConfig{MasterKey: NewSecret("master-secret")})

		reqXKey := httptest.NewRequest(http.MethodGet, "/admin", nil)
		reqXKey.Header.Set("x-api-key", "master-secret")
		assert.Equal(t, DecisionUnauthorized, gate.AuthorizeMaster(reqXKey))

		reqLiteLLM := httptest.NewRequest(http.MethodGet, "/admin", nil)
		reqLiteLLM.Header.Set("x-litellm-api-key", "master-secret")
		assert.Equal(t, DecisionUnauthorized, gate.AuthorizeMaster(reqLiteLLM))
	})
}

func TestDecision_WriteRejection_JSONEnvelopes(t *testing.T) {
	t.Run("401 unauthorized writes OpenAI JSON envelope", func(t *testing.T) {
		rec := httptest.NewRecorder()
		allowed := DecisionUnauthorized.WriteRejection(rec)
		assert.False(t, allowed)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var env struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, "Unauthorized", env.Error.Message)
		assert.Equal(t, "authentication_error", env.Error.Type)
		assert.Equal(t, "invalid_api_key", env.Error.Code)
	})

	t.Run("403 forbidden writes OpenAI JSON envelope", func(t *testing.T) {
		rec := httptest.NewRecorder()
		allowed := DecisionForbidden.WriteRejection(rec)
		assert.False(t, allowed)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var env struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, "Forbidden", env.Error.Message)
		assert.Equal(t, "permission_error", env.Error.Type)
		assert.Equal(t, "insufficient_permissions", env.Error.Code)
	})

	t.Run("allow returns true and writes nothing", func(t *testing.T) {
		rec := httptest.NewRecorder()
		allowed := DecisionAllow.WriteRejection(rec)
		assert.True(t, allowed)
		assert.Empty(t, rec.Body.String())
	})
}

func TestGate_Authenticate(t *testing.T) {
	vkm := NewMemoryManager()
	vk, err := vkm.CreateKey(context.Background(), &KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)

	past := time.Now().Add(-time.Hour)
	expiredVK, err := vkm.CreateKey(context.Background(), &KeyRequest{Name: "expired", ExpiresAt: &past})
	require.NoError(t, err)

	inactiveVK, err := vkm.CreateKey(context.Background(), &KeyRequest{Name: "inactive"})
	require.NoError(t, err)
	_, err = vkm.UpdateKey(context.Background(), inactiveVK.ID, map[string]interface{}{"is_active": false})
	require.NoError(t, err)

	gate := NewGate(GateConfig{
		APIKey:            NewSecret("ogem-api-secret"),
		MasterKey:         NewSecret("ogem-master-secret"),
		VirtualKeys:       vkm,
		EnableVirtualKeys: true,
	})

	t.Run("valid virtual key yields tenant identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		req.Header.Set("Authorization", "Bearer "+vk.Key)

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.Equal(t, vk.ID, id.KeyID())
		gotVK, ok := id.VirtualKey()
		assert.True(t, ok)
		assert.Equal(t, vk.Key, gotVK.Key)
	})

	t.Run("expired virtual key rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		req.Header.Set("Authorization", "Bearer "+expiredVK.Key)

		_, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionForbidden, dec)
	})

	t.Run("inactive virtual key rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		req.Header.Set("Authorization", "Bearer "+inactiveVK.Key)

		_, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionForbidden, dec)
	})

	t.Run("api key yields master identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		req.Header.Set("Authorization", "Bearer ogem-api-secret")

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.True(t, id.IsMaster())
		assert.Equal(t, RoleMaster, id.Role())
	})

	t.Run("x-api-key fallback authenticates virtual key and api key when Authorization is absent", func(t *testing.T) {
		reqVK := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		reqVK.Header.Set("x-api-key", vk.Key)
		id, dec := gate.Authenticate(reqVK)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.Equal(t, vk.ID, id.KeyID())

		reqAPI := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		reqAPI.Header.Set("x-api-key", "ogem-api-secret")
		id, dec = gate.Authenticate(reqAPI)
		assert.Equal(t, DecisionAllow, dec)
		assert.True(t, id.IsMaster())

		reqWrong := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		reqWrong.Header.Set("x-api-key", "wrong-key")
		_, dec = gate.Authenticate(reqWrong)
		assert.Equal(t, DecisionUnauthorized, dec)

		// Malformed Authorization header takes precedence and fails closed even if x-api-key is valid.
		reqMalformed := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		reqMalformed.Header.Set("Authorization", "Basic bad")
		reqMalformed.Header.Set("x-api-key", "ogem-api-secret")
		_, dec = gate.Authenticate(reqMalformed)
		assert.Equal(t, DecisionUnauthorized, dec)
	})

	t.Run("x-litellm-api-key fallback authenticates strictly when Authorization and x-api-key are absent", func(t *testing.T) {
		reqVK := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqVK.Header.Set("x-litellm-api-key", "  "+vk.Key+"  ")
		id, dec := gate.Authenticate(reqVK)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.Equal(t, vk.ID, id.KeyID())

		reqAPI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqAPI.Header.Set("x-litellm-api-key", "ogem-api-secret")
		id, dec = gate.Authenticate(reqAPI)
		assert.Equal(t, DecisionAllow, dec)
		assert.True(t, id.IsMaster())

		reqWrong := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqWrong.Header.Set("x-litellm-api-key", "wrong-key")
		_, dec = gate.Authenticate(reqWrong)
		assert.Equal(t, DecisionUnauthorized, dec)

		reqBlank := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqBlank.Header.Set("x-litellm-api-key", "   ")
		_, dec = gate.Authenticate(reqBlank)
		assert.Equal(t, DecisionUnauthorized, dec)

		reqEmpty := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqEmpty.Header.Set("x-litellm-api-key", "")
		_, dec = gate.Authenticate(reqEmpty)
		assert.Equal(t, DecisionUnauthorized, dec)

		// Malformed Authorization takes precedence and fails closed even if x-litellm-api-key is valid.
		reqMalformedAuth := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqMalformedAuth.Header.Set("Authorization", "Basic bad")
		reqMalformedAuth.Header.Set("x-litellm-api-key", "ogem-api-secret")
		_, dec = gate.Authenticate(reqMalformedAuth)
		assert.Equal(t, DecisionUnauthorized, dec)

		// Present x-api-key (even blank or wrong) takes precedence over x-litellm-api-key and fails closed.
		reqBlankXKey := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqBlankXKey.Header.Set("x-api-key", "   ")
		reqBlankXKey.Header.Set("x-litellm-api-key", "ogem-api-secret")
		_, dec = gate.Authenticate(reqBlankXKey)
		assert.Equal(t, DecisionUnauthorized, dec)

		reqWrongXKey := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqWrongXKey.Header.Set("x-api-key", "wrong-key")
		reqWrongXKey.Header.Set("x-litellm-api-key", "ogem-api-secret")
		_, dec = gate.Authenticate(reqWrongXKey)
		assert.Equal(t, DecisionUnauthorized, dec)

		// Blank x-litellm-api-key fails closed even when AllowUnauthenticated is true.
		openGate := NewGate(GateConfig{AllowUnauthenticated: true})
		reqOpenBlank := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqOpenBlank.Header.Set("x-litellm-api-key", "   ")
		_, dec = openGate.Authenticate(reqOpenBlank)
		assert.Equal(t, DecisionUnauthorized, dec)
	})

	t.Run("default zero-config gate fails closed when no keys are configured", func(t *testing.T) {
		closedGate := NewGate(GateConfig{})
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)

		id, dec := closedGate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
		assert.Equal(t, RoleAnonymous, id.Role())
	})

	t.Run("explicit AllowUnauthenticated allows anonymous only when no keys are configured", func(t *testing.T) {
		openGate := NewGate(GateConfig{AllowUnauthenticated: true})
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)

		id, dec := openGate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleAnonymous, id.Role())

		// If an API key IS configured, AllowUnauthenticated still requires authentication.
		keyedGate := NewGate(GateConfig{
			APIKey:               NewSecret("secret"),
			AllowUnauthenticated: true,
		})
		_, dec = keyedGate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
	})
}

func TestJWTManager_HandleLogin_FailsClosedWithoutVerifier(t *testing.T) {
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("test-signing-key")
	mgr := NewJWTManager(cfg, zap.NewNop().Sugar())

	// #nosec G117 -- unit test login request fixture
	body, err := json.Marshal(LoginRequest{Username: "attacker", Password: "any"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/auth/jwt/login", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	mgr.HandleLogin(rec, req)

	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// With verifier rejecting invalid credentials -> 401
	cfg.CredentialVerifier = func(ctx context.Context, username, password string) (*AuthenticatedUser, error) {
		if username == "alice" && password == "correct" {
			return &AuthenticatedUser{UserID: "u1", Username: "alice", Email: "alice@example.com"}, nil
		}
		return nil, errors.New("invalid")
	}

	reqBad := httptest.NewRequest(http.MethodPost, "/auth/jwt/login", bytes.NewReader(body))
	recBad := httptest.NewRecorder()
	mgr.HandleLogin(recBad, reqBad)
	assert.Equal(t, http.StatusUnauthorized, recBad.Code)

	// #nosec G117 -- unit test login request fixture
	goodBody, err := json.Marshal(LoginRequest{Username: "alice", Password: "correct"})
	require.NoError(t, err)
	reqGood := httptest.NewRequest(http.MethodPost, "/auth/jwt/login", bytes.NewReader(goodBody))
	recGood := httptest.NewRecorder()
	mgr.HandleLogin(recGood, reqGood)
	assert.Equal(t, http.StatusOK, recGood.Code)
}

func TestMatchesAllowedModel(t *testing.T) {
	tests := []struct {
		name      string
		allowed   string
		requested string
		want      bool
	}{
		{"exact match", "gpt-6", "gpt-6", true},
		{"provider-prefixed exact match", "gpt-6", "openai/openai/gpt-6", true},
		{"region-prefixed exact match", "gpt-6", "openai/us-east-1/gpt-6", true},
		{"rejects gpt-6.2-sol for gpt-6", "gpt-6", "gpt-6.2-sol", false},
		{"rejects gpt-6-mini for gpt-6", "gpt-6", "gpt-6-mini", false},
		{"rejects provider-prefixed gpt-6.2-sol for gpt-6", "gpt-6", "openai/openai/gpt-6.2-sol", false},
		{"rejects substring suffix match", "gpt-6", "custom-gpt-6", false},
		{"rejects prefix before slash", "gpt-6", "gpt-6/other", false},
		{"prefix wildcard matches exact base", "gpt-6*", "gpt-6", true},
		{"prefix wildcard matches gpt-6.2-sol", "gpt-6*", "gpt-6.2-sol", true},
		{"prefix wildcard matches gpt-6-mini", "gpt-6*", "gpt-6-mini", true},
		{"prefix wildcard matches provider-prefixed model", "gpt-6*", "openai/openai/gpt-6.2-sol", true},
		{"prefix wildcard rejects unrelated model", "gpt-6*", "gpt-5.4", false},
		{"wildcard matches all plain", "*", "claude-sonnet-5-5", true},
		{"wildcard matches all prefixed", "*", "anthropic/us-east-1/claude-sonnet-5-5", true},
		{"provider-qualified exact match", "openai/openai/gpt-6", "openai/openai/gpt-6", true},
		{"provider-qualified rejects different provider", "openai/openai/gpt-6", "azure/eastus/gpt-6", false},
		{"provider-qualified wildcard matches", "openai/*", "openai/openai/gpt-6.2-sol", true},
		{"provider-qualified wildcard rejects different provider", "openai/*", "anthropic/us-east-1/claude-sonnet-5-5", false},
		{"empty allow entry rejects", "", "gpt-6", false},
		{"trailing slash in requested rejected", "gpt-6", "openai/", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, matchesAllowedModel(tt.allowed, tt.requested))
		})
	}
}

func TestMemoryManager_ValidateKey_ModelAllowlist(t *testing.T) {
	ctx := context.Background()
	vkm := NewMemoryManager()

	t.Run("exact model allowlist blocks prefix-adjacent models", func(t *testing.T) {
		vk, err := vkm.CreateKey(ctx, &KeyRequest{
			Name:   "gpt6-only",
			Models: []string{"gpt-6"},
		})
		require.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6")
		assert.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "openai/openai/gpt-6")
		assert.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6.2-sol")
		assert.Error(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6-mini")
		assert.Error(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "openai/openai/gpt-6.2-sol")
		assert.Error(t, err)
	})

	t.Run("prefix wildcard allowlist matches family", func(t *testing.T) {
		vk, err := vkm.CreateKey(ctx, &KeyRequest{
			Name:   "gpt6-family",
			Models: []string{"gpt-6*"},
		})
		require.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6.2-sol")
		assert.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "openai/openai/gpt-6.2-sol")
		assert.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-5.4")
		assert.Error(t, err)
	})

	t.Run("wildcard allows all models", func(t *testing.T) {
		vk, err := vkm.CreateKey(ctx, &KeyRequest{
			Name:   "all-models",
			Models: []string{"*"},
		})
		require.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6.2-sol")
		assert.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "anthropic/us-east-1/claude-opus-5-5")
		assert.NoError(t, err)
	})
}

func TestGetAuthContextFromRequest(t *testing.T) {
	t.Run("never trusts raw client headers when unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req.Header.Set("X-User-ID", "spoofed-admin")
		req.Header.Set("X-Tenant-ID", "victim-tenant")
		req.Header.Set("X-Key-ID", "key_victim")

		assert.Nil(t, GetAuthContextFromRequest(req))
	})

	t.Run("returns nil for anonymous identity even with spoofed headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req.Header.Set("X-User-ID", "spoofed-user")
		req.Header.Set("X-Tenant-ID", "spoofed-tenant")
		req = req.WithContext(WithIdentity(req.Context(), AnonymousIdentity()))

		assert.Nil(t, GetAuthContextFromRequest(req))
	})

	t.Run("returns nil for nil request", func(t *testing.T) {
		assert.Nil(t, GetAuthContextFromRequest(nil))
	})

	t.Run("translates verified virtual key identity and ignores spoofed headers", func(t *testing.T) {
		vk := &VirtualKey{ID: "key_real123", Name: "tenant-alpha"}
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req.Header.Set("X-User-ID", "spoofed-admin")
		req.Header.Set("X-Tenant-ID", "spoofed-tenant")
		req.Header.Set("X-Key-ID", "key_spoofed")
		req = req.WithContext(WithIdentity(req.Context(), VirtualKeyIdentity(vk)))

		authCtx := GetAuthContextFromRequest(req)
		require.NotNil(t, authCtx)
		assert.Equal(t, "virtual:key_real123", authCtx.UserID)
		assert.Equal(t, "key_real123", authCtx.KeyID)
		assert.Empty(t, authCtx.TenantID)
		assert.Equal(t, string(AuthMethodVirtual), authCtx.Claims["method"])
		assert.Equal(t, "tenant-alpha", authCtx.Claims["username"])
	})

	t.Run("translates verified master identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req = req.WithContext(WithIdentity(req.Context(), MasterIdentity()))

		authCtx := GetAuthContextFromRequest(req)
		require.NotNil(t, authCtx)
		assert.Equal(t, "master", authCtx.UserID)
		assert.Equal(t, "master", authCtx.KeyID)
		assert.Equal(t, string(AuthMethodMaster), authCtx.Claims["method"])
	})

	t.Run("returns verified AuthContext attached via WithAuthContext", func(t *testing.T) {
		expected := &AuthContext{
			UserID:   "jwt-user-1",
			TenantID: "team-42",
			Claims:   map[string]interface{}{"method": string(AuthMethodJWT)},
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req = req.WithContext(WithAuthContext(req.Context(), expected))

		got := GetAuthContextFromRequest(req)
		assert.Equal(t, expected, got)

		fromCtx, err := GetAuthContextFromContext(req.Context())
		require.NoError(t, err)
		assert.Equal(t, expected, fromCtx)

		var nilCtx context.Context
		_, err = GetAuthContextFromContext(nilCtx)
		require.Error(t, err)
	})
}

func TestJWTManager_MiddlewareTypedContextKey(t *testing.T) {
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("test-signing-key")
	mgr := NewJWTManager(cfg, zap.NewNop().Sugar())

	accessToken, _, err := mgr.GenerateToken("u1", "alice@example.com", "alice", []string{"user"}, []string{"chat:create"}, "team-1", "org-1")
	require.NoError(t, err)

	var gotClaims *JWTClaims
	handler := mgr.JWTMiddleware(func(w http.ResponseWriter, r *http.Request) {
		var claimsErr error
		gotClaims, claimsErr = GetClaimsFromContext(r.Context())
		require.NoError(t, claimsErr)
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	rec := httptest.NewRecorder()
	handler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, gotClaims)
	assert.Equal(t, "u1", gotClaims.UserID)
}

func TestGate_APIKeyHeaderFallback(t *testing.T) {
	ctx := context.Background()
	vm := NewMemoryManager()
	vk, err := vm.CreateKey(ctx, &KeyRequest{Name: "gateway-caller"})
	require.NoError(t, err)

	gate := NewGate(GateConfig{
		APIKey:            NewSecret("static-master-key"),
		VirtualKeys:       vm,
		EnableVirtualKeys: true,
	})

	t.Run("accepts API-KEY header for static key when other auth headers are absent", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("API-KEY", "static-master-key")
		id, decision := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, decision)
		assert.Equal(t, RoleMaster, id.Role())
	})

	t.Run("accepts API-KEY header for virtual key when other auth headers are absent", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("API-KEY", vk.Key)
		id, decision := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, decision)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.Equal(t, vk.ID, id.KeyID())
	})

	t.Run("rejects empty or whitespace API-KEY header even when unauthenticated allowed", func(t *testing.T) {
		openGate := NewGate(GateConfig{AllowUnauthenticated: true})
		for _, val := range []string{"", "   \t "} {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("API-KEY", val)
			_, decision := openGate.Authenticate(req)
			assert.Equal(t, DecisionUnauthorized, decision)
		}
	})

	t.Run("strictly lower precedence than Authorization, x-api-key, and x-litellm-api-key", func(t *testing.T) {
		// Invalid Authorization must not fall back to valid API-KEY
		req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req1.Header.Set("Authorization", "Bearer wrong-token")
		req1.Header.Set("API-KEY", "static-master-key")
		_, dec1 := gate.Authenticate(req1)
		assert.Equal(t, DecisionUnauthorized, dec1)

		// Invalid x-api-key must not fall back to valid API-KEY
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req2.Header.Set("x-api-key", "wrong-anthropic-key")
		req2.Header.Set("API-KEY", "static-master-key")
		_, dec2 := gate.Authenticate(req2)
		assert.Equal(t, DecisionUnauthorized, dec2)

		// Invalid x-litellm-api-key must not fall back to valid API-KEY
		req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req3.Header.Set("x-litellm-api-key", "wrong-litellm-key")
		req3.Header.Set("API-KEY", "static-master-key")
		_, dec3 := gate.Authenticate(req3)
		assert.Equal(t, DecisionUnauthorized, dec3)
	})
}

func TestGate_ExternalAuthenticator(t *testing.T) {
	external := func(r *http.Request, token string) (*VirtualKey, bool) {
		if token != "console-token" || r.Header.Get("X-Console-Project") != "proj_42" {
			return nil, false
		}
		return &VirtualKey{ID: "console:proj_42", Name: "user-1", IsActive: true}, true
	}
	gate := NewGate(GateConfig{APIKey: NewSecret("master"), External: external})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer console-token")
	req.Header.Set("X-Console-Project", "proj_42")
	id, decision := gate.Authenticate(req)
	assert.Equal(t, DecisionAllow, decision)
	vk, ok := id.VirtualKey()
	require.True(t, ok)
	assert.Equal(t, "console:proj_42", vk.ID)

	req.Header.Set("X-Console-Project", "proj_other")
	_, decision = gate.Authenticate(req)
	assert.Equal(t, DecisionUnauthorized, decision)

	// With no other credential configured, an external authenticator alone still fails closed.
	open := NewGate(GateConfig{External: external, AllowUnauthenticated: true})
	_, decision = open.Authenticate(httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, DecisionUnauthorized, decision)
}

func TestGate_OIDCSessionCookieAuthentication(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oidcAuth, err := NewOIDCAuthenticator(OIDCConfig{
		Issuer:        "https://idp.example.com",
		ClientID:      "ogem-web",
		RedirectURL:   "https://gw.example.com/auth/callback",
		SessionSecret: "test-session-secret-0123456789abcdef",
		Now:           func() time.Time { return now },
	})
	require.NoError(t, err)

	sessionCookie, err := oidcAuth.MintSessionCookie(&OIDCUser{
		Subject: "user-sub-42",
		Email:   "alice@example.com",
		Name:    "Alice",
		OrgID:   "org-acme",
	})
	require.NoError(t, err)

	gate := NewGate(GateConfig{
		APIKey:            NewSecret("static-api-key"),
		MasterKey:         NewSecret("static-master-key"),
		OIDCAuthenticator: oidcAuth,
	})

	t.Run("valid OIDC session cookie authenticates GET without Authorization header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://gw.example.com/v1/models", nil)
		req.AddCookie(sessionCookie)

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.False(t, id.IsMaster())
		assert.True(t, strings.HasPrefix(id.KeyID(), "oidc:org-acme:"))
		vk, ok := id.VirtualKey()
		require.True(t, ok)
		assert.Equal(t, "alice@example.com", vk.Metadata["user_email"])
		assert.Equal(t, "oidc", vk.Metadata["auth_method"])
	})

	t.Run("explicit invalid Bearer header is NEVER overridden by valid session cookie", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://gw.example.com/v1/models", nil)
		req.Header.Set("Authorization", "Bearer wrong-token")
		req.AddCookie(sessionCookie)

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
		assert.Equal(t, RoleAnonymous, id.Role())
	})

	t.Run("explicit invalid x-api-key header is NEVER overridden by valid session cookie", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://gw.example.com/v1/models", nil)
		req.Header.Set("x-api-key", "wrong-api-key")
		req.AddCookie(sessionCookie)

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
		assert.Equal(t, RoleAnonymous, id.Role())
	})

	t.Run("OIDC cookie enforces CSRF on POST and never grants master access", func(t *testing.T) {
		reqCSRF := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
		reqCSRF.Header.Set("Origin", "https://evil.example.net")
		reqCSRF.AddCookie(sessionCookie)
		_, dec := gate.Authenticate(reqCSRF)
		assert.Equal(t, DecisionForbidden, dec)

		reqSameOrigin := httptest.NewRequest(http.MethodPost, "https://gw.example.com/v1/chat/completions", nil)
		reqSameOrigin.Header.Set("Origin", "https://gw.example.com")
		reqSameOrigin.AddCookie(sessionCookie)
		id, dec := gate.Authenticate(reqSameOrigin)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())

		assert.Equal(t, DecisionUnauthorized, gate.AuthorizeMaster(reqSameOrigin))
	})

	t.Run("OIDC configured enforces fail-closed even if AllowUnauthenticated is true", func(t *testing.T) {
		oidcOnlyGate := NewGate(GateConfig{
			AllowUnauthenticated: true,
			OIDCAuthenticator:    oidcAuth,
		})
		req := httptest.NewRequest(http.MethodGet, "https://gw.example.com/v1/models", nil)
		_, dec := oidcOnlyGate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
	})
}

func TestIdentity_VirtualKeyReadOnly(t *testing.T) {
	if vk, ok := AnonymousIdentity().VirtualKeyReadOnly(); ok || vk != nil {
		t.Fatalf("expected AnonymousIdentity.VirtualKeyReadOnly() to return nil, false")
	}
	if vk, ok := MasterIdentity().VirtualKeyReadOnly(); ok || vk != nil {
		t.Fatalf("expected MasterIdentity.VirtualKeyReadOnly() to return nil, false")
	}

	src := &VirtualKey{
		ID:       "key_ro_1",
		Key:      "ogem-secret",
		Name:     "RO Key",
		OrgID:    "org_ro",
		Models:   []string{"gpt-5.4"},
		Metadata: map[string]string{"env": "prod"},
		IsActive: true,
	}
	id := VirtualKeyIdentity(src)

	// VirtualKeyReadOnly returns the same internal pointer across calls without reallocating.
	ro1, ok1 := id.VirtualKeyReadOnly()
	ro2, ok2 := id.VirtualKeyReadOnly()
	assert.True(t, ok1)
	assert.True(t, ok2)
	assert.Same(t, ro1, ro2)
	assert.Equal(t, "key_ro_1", ro1.ID)
	assert.Equal(t, "org_ro", ro1.OrgID)

	// VirtualKey() still returns an isolated deep clone.
	cloned, ok := id.VirtualKey()
	assert.True(t, ok)
	assert.NotSame(t, ro1, cloned)
	cloned.Models[0] = "mutated"
	assert.Equal(t, "gpt-5.4", ro1.Models[0])
}

func BenchmarkGateAuthenticate_StaticAPIKey(b *testing.B) {
	gate := NewGate(GateConfig{
		APIKey: NewSecret("ogem-static-benchmark-key-0123456789abcdef"),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer ogem-static-benchmark-key-0123456789abcdef")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, dec := gate.Authenticate(req)
		if dec != DecisionAllow {
			b.Fatal("expected allow")
		}
	}
}

func BenchmarkGateAuthenticate_XAPIKey(b *testing.B) {
	gate := NewGate(GateConfig{
		APIKey: NewSecret("ogem-static-benchmark-key-0123456789abcdef"),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("x-api-key", "ogem-static-benchmark-key-0123456789abcdef")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, dec := gate.Authenticate(req)
		if dec != DecisionAllow {
			b.Fatal("expected allow")
		}
	}
}

func BenchmarkGateAuthenticate_VirtualKeyMemory(b *testing.B) {
	mgr := NewMemoryManager()
	maxTokens := int64(1000000)
	budget := 100.0
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:      "bench-key",
		Models:    []string{"gpt-*", "gemini-*"},
		MaxTokens: &maxTokens,
		Budget:    &budget,
		Metadata:  map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	gate := NewGate(GateConfig{
		VirtualKeys:       mgr,
		EnableVirtualKeys: true,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+vk.Key)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, dec := gate.Authenticate(req)
		if dec != DecisionAllow {
			b.Fatal("expected allow")
		}
	}
}

func BenchmarkMemoryManager_ValidateKey_Parallel(b *testing.B) {
	mgr := NewMemoryManager()
	maxTokens := int64(1000000)
	budget := 100.0
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:      "bench-key",
		Models:    []string{"gpt-*", "gemini-*"},
		MaxTokens: &maxTokens,
		Budget:    &budget,
		Metadata:  map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := mgr.ValidateKey(ctx, vk.Key, "gemini-3.8-flash"); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkMemoryManager_ReserveAndSettle(b *testing.B) {
	mgr := NewMemoryManager()
	maxTokens := int64(1_000_000_000)
	budget := 1_000_000.0
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:      "bench-reserve-key",
		Models:    []string{"gpt-*", "gemini-*"},
		MaxTokens: &maxTokens,
		Budget:    &budget,
		Metadata:  map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, res, err := mgr.ReserveUsage(ctx, vk.Key, "gemini-3.8-flash", 100, 0.001)
		if err != nil {
			b.Fatal(err)
		}
		if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryManager_ReserveAndSettle_Unlimited(b *testing.B) {
	mgr := NewMemoryManager()
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:     "bench-unlimited-key",
		Models:   []string{"gpt-*", "gemini-*"},
		Metadata: map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, res, err := mgr.ReserveUsage(ctx, vk.Key, "gemini-3.8-flash", 100, 0.001)
		if err != nil {
			b.Fatal(err)
		}
		if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryManager_ReserveAndSettle_Unlimited_Parallel(b *testing.B) {
	mgr := NewMemoryManager()
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:     "bench-unlimited-key",
		Models:   []string{"gpt-*", "gemini-*"},
		Metadata: map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, res, err := mgr.ReserveUsage(ctx, vk.Key, "gemini-3.8-flash", 100, 0.001)
			if err != nil {
				b.Error(err)
				return
			}
			if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkMemoryManager_ReserveAndSettle_Budgeted_Parallel(b *testing.B) {
	mgr := NewMemoryManager()
	const numKeys = 64
	keys := make([]*VirtualKey, numKeys)
	maxTokens := int64(1_000_000_000_000)
	budget := 1_000_000_000.0
	for i := 0; i < numKeys; i++ {
		vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
			Name:      "bench-budget-key",
			Models:    []string{"gpt-*", "gemini-*"},
			MaxTokens: &maxTokens,
			Budget:    &budget,
			Metadata:  map[string]string{"env": "prod"},
		})
		if err != nil {
			b.Fatal(err)
		}
		keys[i] = vk
	}
	ctx := context.Background()
	var workerSeq atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := workerSeq.Add(1)
		keyVal := keys[idx%numKeys].Key
		for pb.Next() {
			_, res, err := mgr.ReserveUsage(ctx, keyVal, "gemini-3.8-flash", 100, 0.001)
			if err != nil {
				b.Error(err)
				return
			}
			if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkMemoryManager_SettleUsage_Only(b *testing.B) {
	mgr := NewMemoryManager()
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:     "bench-settle-key",
		Models:   []string{"gemini-*"},
		Metadata: map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	res := QuotaReservation{KeyID: vk.ID, ReservedRequests: 1}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryManager_SettleUsage_Parallel(b *testing.B) {
	mgr := NewMemoryManager()
	vk, err := mgr.CreateKey(context.Background(), &KeyRequest{
		Name:     "bench-settle-key",
		Models:   []string{"gemini-*"},
		Metadata: map[string]string{"env": "prod"},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	res := QuotaReservation{ID: noopReservationID, KeyID: vk.ID, ReservedRequests: 1}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := mgr.SettleUsage(ctx, res, 120, 0.0012); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestMemoryManager_ShardedUsageAndResetConcurrency(t *testing.T) {
	ctx := context.Background()
	mgr := NewMemoryManager()
	vk, err := mgr.CreateKey(ctx, &KeyRequest{
		Name:   "sharded-unlimited",
		Models: []string{"gemini-*"},
	})
	require.NoError(t, err)

	const (
		goroutines = 32
		iters      = 200
	)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				_, res, rErr := mgr.ReserveUsage(ctx, vk.Key, "gemini-3.8-flash", 10, 0.001)
				require.NoError(t, rErr)
				assert.Equal(t, noopReservationID, res.ID)
				require.NoError(t, mgr.SettleUsage(ctx, res, 15, 0.0025))
			}
		}()
	}
	wg.Wait()

	got, err := mgr.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	require.NotNil(t, got.UsageStats)
	assert.Equal(t, int64(goroutines*iters), got.UsageStats.TotalRequests)
	assert.Equal(t, int64(goroutines*iters*15), got.UsageStats.TotalTokens)
	assert.InDelta(t, float64(goroutines*iters)*0.0025, got.UsageStats.TotalCost, 1e-6)
	assert.NotNil(t, got.UsageStats.LastUsed)

	// ValidateKey and GetKeyByValue must also overlay all 32 shards accurately.
	gotByVal, err := mgr.GetKeyByValue(ctx, vk.Key)
	require.NoError(t, err)
	assert.Equal(t, got.UsageStats.TotalRequests, gotByVal.UsageStats.TotalRequests)
	assert.Equal(t, got.UsageStats.TotalTokens, gotByVal.UsageStats.TotalTokens)

	// ResetBudget must clear all 32 shards cleanly.
	require.NoError(t, mgr.ResetBudget(ctx, vk.ID))
	afterReset, err := mgr.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), afterReset.UsageStats.TotalRequests)
	assert.Equal(t, int64(0), afterReset.UsageStats.TotalTokens)
	assert.InDelta(t, 0.0, afterReset.UsageStats.TotalCost, 1e-12)
}
