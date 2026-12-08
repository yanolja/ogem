package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	t.Run("open mode allows anonymous when neither api key nor virtual keys enabled", func(t *testing.T) {
		openGate := NewGate(GateConfig{})
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)

		id, dec := openGate.Authenticate(req)
		assert.Equal(t, DecisionAllow, dec)
		assert.Equal(t, RoleAnonymous, id.Role())
	})
}

func TestJWTManager_HandleLogin_FailsClosedWithoutVerifier(t *testing.T) {
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("test-signing-key")
	mgr := NewJWTManager(cfg, zap.NewNop().Sugar())

	body, _ := json.Marshal(LoginRequest{Username: "attacker", Password: "any"})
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

	goodBody, _ := json.Marshal(LoginRequest{Username: "alice", Password: "correct"})
	reqGood := httptest.NewRequest(http.MethodPost, "/auth/jwt/login", bytes.NewReader(goodBody))
	recGood := httptest.NewRecorder()
	mgr.HandleLogin(recGood, reqGood)
	assert.Equal(t, http.StatusOK, recGood.Code)
}
