package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	})
}

func TestOAuth2Manager_StateCookieFlags(t *testing.T) {
	mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
		"github": {
			Provider:     "github",
			ClientID:     "test-client",
			ClientSecret: "test-secret",
			RedirectURL:  "https://example.com/callback",
		},
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)

	// Login sets oauth_state with Secure, HttpOnly, SameSite=Lax
	loginReq := httptest.NewRequest(http.MethodGet, "/auth/oauth2/login?provider=github", nil)
	loginRec := httptest.NewRecorder()
	mgr.HandleOAuth2Login(loginRec, loginReq)
	assert.Equal(t, http.StatusTemporaryRedirect, loginRec.Code)

	cookies := loginRec.Result().Cookies()
	require.Len(t, cookies, 1)
	stateCookie := cookies[0]
	assert.Equal(t, "oauth_state", stateCookie.Name)
	assert.True(t, stateCookie.Secure)
	assert.True(t, stateCookie.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, stateCookie.SameSite)
	assert.NotEmpty(t, stateCookie.Value)

	// Callback clears oauth_state with Secure, HttpOnly, SameSite=Lax, MaxAge=-1
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=github&state="+stateCookie.Value+"&error=access_denied", nil)
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	mgr.HandleOAuth2Callback(cbRec, cbReq)
	assert.Equal(t, http.StatusBadRequest, cbRec.Code)

	cbCookies := cbRec.Result().Cookies()
	require.Len(t, cbCookies, 1)
	clearCookie := cbCookies[0]
	assert.Equal(t, "oauth_state", clearCookie.Name)
	assert.True(t, clearCookie.Secure)
	assert.True(t, clearCookie.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, clearCookie.SameSite)
	assert.Equal(t, -1, clearCookie.MaxAge)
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
	vk, err := vm.CreateKey(ctx, &KeyRequest{Name: "nexthub-caller"})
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

func TestGate_BackofficeJWTAuthentication(t *testing.T) {
	priv := generateBackofficeTestRSAKey(t)
	now := time.Now().UTC()

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{rsaPublicToJWK("bo-kid-1", &priv.PublicKey)},
		})
	}))
	defer jwksSrv.Close()

	verifier, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-ogem",
		JWKSURL:   jwksSrv.URL,
		Now:       func() time.Time { return now },
	})
	require.NoError(t, err)

	gate := NewGate(GateConfig{
		APIKey:             NewSecret("static-api-key"),
		MasterKey:          NewSecret("static-master-key"),
		BackofficeVerifier: verifier,
	})

	tok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "bo-kid-1"}, validBackofficePayload(now))

	t.Run("valid backoffice JWT with matching project header authenticates as scoped virtual key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-NEXTHUB-CLIENT-PROJECT-ID", "proj_42")

		id, dec := gate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleVirtualKey, id.Role())
		assert.False(t, id.IsMaster())
		assert.Equal(t, "nexthub_bo:proj_42", id.KeyID())

		vk, ok := id.VirtualKey()
		require.True(t, ok)
		assert.Equal(t, "nexthub_bo:proj_42", vk.ID)
		assert.Equal(t, "user_123", vk.Name)
		assert.True(t, vk.IsActive)
		assert.Equal(t, "proj_42", vk.Metadata["nexthub_project_id"])
		assert.Equal(t, "user_123", vk.Metadata["nexthub_user_id"])
		assert.Equal(t, "org_99", vk.Metadata["nexthub_org_id"])
	})

	t.Run("rejects backoffice JWT when project header is missing or mismatched", func(t *testing.T) {
		reqNoHdr := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
		reqNoHdr.Header.Set("Authorization", "Bearer "+tok)
		_, dec := gate.Authenticate(reqNoHdr)
		assert.Equal(t, DecisionUnauthorized, dec)

		reqWrongProj := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
		reqWrongProj.Header.Set("Authorization", "Bearer "+tok)
		reqWrongProj.Header.Set("X-NEXTHUB-CLIENT-PROJECT-ID", "proj_other")
		_, dec = gate.Authenticate(reqWrongProj)
		assert.Equal(t, DecisionUnauthorized, dec)
	})

	t.Run("backoffice JWT never grants master control-plane access", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-NEXTHUB-CLIENT-PROJECT-ID", "proj_42")

		assert.Equal(t, DecisionForbidden, gate.AuthorizeMaster(req))
	})

	t.Run("backoffice verifier configured enforces fail-closed even if AllowUnauthenticated is true", func(t *testing.T) {
		boOnlyGate := NewGate(GateConfig{
			AllowUnauthenticated: true,
			BackofficeVerifier:   verifier,
		})
		req := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
		_, dec := boOnlyGate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)
	})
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
