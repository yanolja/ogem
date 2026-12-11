package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

func generateTestRSAKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	return key
}

func writePEMFile(t *testing.T, dir, name, blockType string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestLoadRSAKeysFromFiles_PKCS1_PKCS8_AndFallback(t *testing.T) {
	dir := t.TempDir()
	key := generateTestRSAKey(t, 2048)

	// 1. PKCS#1 private key + PKIX public key
	pkcs1PrivPath := writePEMFile(t, dir, "pkcs1_priv.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
	pkixPubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	pkixPubPath := writePEMFile(t, dir, "pkix_pub.pem", "PUBLIC KEY", pkixPubDER)

	loadedPriv, loadedPub, err := LoadRSAKeysFromFiles(pkcs1PrivPath, pkixPubPath)
	require.NoError(t, err)
	assert.True(t, key.Equal(loadedPriv))
	assert.True(t, key.PublicKey.Equal(loadedPub))

	// 2. PKCS#8 private key + PKCS#1 public key
	pkcs8PrivDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	pkcs8PrivPath := writePEMFile(t, dir, "pkcs8_priv.pem", "PRIVATE KEY", pkcs8PrivDER)
	pkcs1PubPath := writePEMFile(t, dir, "pkcs1_pub.pem", "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&key.PublicKey))

	loadedPriv2, loadedPub2, err := LoadRSAKeysFromFiles(pkcs8PrivPath, pkcs1PubPath)
	require.NoError(t, err)
	assert.True(t, key.Equal(loadedPriv2))
	assert.True(t, key.PublicKey.Equal(loadedPub2))

	// 3. Public key path omitted -> falls back to &privKey.PublicKey
	loadedPriv3, loadedPub3, err := LoadRSAKeysFromFiles(pkcs8PrivPath, "")
	require.NoError(t, err)
	assert.True(t, key.Equal(loadedPriv3))
	assert.True(t, key.PublicKey.Equal(loadedPub3))
}

func TestLoadRSAKeysFromFiles_ValidationErrors(t *testing.T) {
	dir := t.TempDir()
	key1 := generateTestRSAKey(t, 2048)
	key2 := generateTestRSAKey(t, 2048)

	validPrivPath := writePEMFile(t, dir, "valid_priv.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key1))
	otherPubDER, err := x509.MarshalPKIXPublicKey(&key2.PublicKey)
	require.NoError(t, err)
	mismatchedPubPath := writePEMFile(t, dir, "other_pub.pem", "PUBLIC KEY", otherPubDER)

	// ECDSA key wrapped in PKCS#8 & PKIX (not RSA)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecPrivDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	require.NoError(t, err)
	ecPrivPath := writePEMFile(t, dir, "ec_priv.pem", "PRIVATE KEY", ecPrivDER)
	ecPubDER, err := x509.MarshalPKIXPublicKey(&ecKey.PublicKey)
	require.NoError(t, err)
	ecPubPath := writePEMFile(t, dir, "ec_pub.pem", "PUBLIC KEY", ecPubDER)

	// Weak 1024-bit RSA key
	weakKey := generateTestRSAKey(t, 1024)
	weakPrivPath := writePEMFile(t, dir, "weak_priv.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(weakKey))

	// Invalid PEM & oversized file
	badPEMPath := filepath.Join(dir, "bad.pem")
	require.NoError(t, os.WriteFile(badPEMPath, []byte("not a pem"), 0o600))

	corruptDERPath := writePEMFile(t, dir, "corrupt_der.pem", "PRIVATE KEY", []byte("corrupt-der-bytes"))

	oversizedPath := filepath.Join(dir, "oversized.pem")
	require.NoError(t, os.WriteFile(oversizedPath, bytes.Repeat([]byte("A"), int(maxPEMKeyFileBytes)+16), 0o600))

	cases := []struct {
		name     string
		privPath string
		pubPath  string
		wantSub  string
	}{
		{"empty private path", "", "", "private key path is required"},
		{"path traversal private", dir + "/../secret.pem", "", "path traversal"},
		{"path traversal public", validPrivPath, dir + "/../pub.pem", "path traversal"},
		{"nul byte path", dir + "/bad\x00.pem", "", "invalid key path"},
		{"directory instead of regular file", dir, "", "regular file"},
		{"missing file", filepath.Join(dir, "missing.pem"), "", "failed to read private key"},
		{"missing public file", validPrivPath, filepath.Join(dir, "missing_pub.pem"), "failed to read public key"},
		{"oversized file", oversizedPath, "", "exceeds maximum allowed size"},
		{"invalid PEM private", badPEMPath, "", "decode private key PEM"},
		{"invalid PEM public", validPrivPath, badPEMPath, "decode public key PEM"},
		{"corrupt DER private", corruptDERPath, "", "parse RSA private key"},
		{"corrupt DER public", validPrivPath, corruptDERPath, "parse RSA public key"},
		{"non-RSA PKCS8 private", ecPrivPath, "", "not an RSA key"},
		{"non-RSA PKIX public", validPrivPath, ecPubPath, "not an RSA key"},
		{"weak 1024-bit RSA key", weakPrivPath, "", "below minimum"},
		{"mismatched public key", validPrivPath, mismatchedPubPath, "does not match private key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			priv, pub, err := LoadRSAKeysFromFiles(tc.privPath, tc.pubPath)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantSub)
			assert.Nil(t, priv)
			assert.Nil(t, pub)
		})
	}
}

func TestJWTManager_RS256_SignVerifyTamperExpireAndAlgorithmConfusion(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	dir := t.TempDir()
	rsaKey := generateTestRSAKey(t, 2048)

	privPath := writePEMFile(t, dir, "rs256_priv.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))
	priv, pub, err := LoadRSAKeysFromFiles(privPath, "")
	require.NoError(t, err)

	cfg := DefaultJWTConfig()
	cfg.Algorithm = "RS256"
	cfg.SigningKey = priv
	cfg.VerificationKey = pub

	mgr := NewJWTManager(cfg, logger)

	access, refresh, err := mgr.GenerateToken(
		"user-42", "alice@example.com", "alice",
		[]string{"admin"}, []string{"chat:create", "admin:read"},
		"team-a", "org-x",
	)
	require.NoError(t, err)
	assert.NotEmpty(t, access)
	assert.NotEmpty(t, refresh)

	// Valid token parses cleanly.
	claims, err := mgr.ValidateToken(access)
	require.NoError(t, err)
	assert.Equal(t, "user-42", claims.UserID)
	assert.Equal(t, "alice@example.com", claims.Email)
	assert.Equal(t, "alice", claims.Username)
	assert.Equal(t, []string{"admin"}, claims.Roles)
	assert.Equal(t, []string{"chat:create", "admin:read"}, claims.Permissions)
	assert.Equal(t, "team-a", claims.TeamID)
	assert.Equal(t, "org-x", claims.Organization)

	// Tampered token signature is rejected.
	parts := strings.Split(access, ".")
	require.Len(t, parts, 3)
	tampered := parts[0] + "." + parts[1] + ".tamperedSignature"
	_, err = mgr.ValidateToken(tampered)
	require.Error(t, err)

	// Token signed with another RSA key is rejected.
	otherKey := generateTestRSAKey(t, 2048)
	otherCfg := *cfg
	otherCfg.SigningKey = otherKey
	otherCfg.VerificationKey = &otherKey.PublicKey
	otherAccess, _, err := NewJWTManager(&otherCfg, logger).GenerateToken("u", "e", "n", nil, nil, "", "")
	require.NoError(t, err)
	_, err = mgr.ValidateToken(otherAccess)
	require.Error(t, err)

	// Algorithm confusion: HS256 token rejected by RS256 manager.
	hsCfg := DefaultJWTConfig()
	hsCfg.Algorithm = "HS256"
	hsCfg.SigningKey = []byte("super-secret-hmac-key-32-bytes!!")
	hsMgr := NewJWTManager(hsCfg, logger)
	hsToken, _, err := hsMgr.GenerateToken("u", "e", "n", nil, nil, "", "")
	require.NoError(t, err)
	_, err = mgr.ValidateToken(hsToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected signing method")

	// Reverse algorithm confusion: RS256 token rejected by HS256 manager.
	_, err = hsMgr.ValidateToken(access)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected signing method")

	// Expired token is rejected.
	expiredCfg := *cfg
	expiredCfg.TokenExpiration = -time.Minute
	expiredAccess, _, err := NewJWTManager(&expiredCfg, logger).GenerateToken("u", "e", "n", nil, nil, "", "")
	require.NoError(t, err)
	_, err = mgr.ValidateToken(expiredAccess)
	require.Error(t, err)

	// Issuer / audience mismatch rejected.
	wrongIssCfg := *cfg
	wrongIssCfg.Issuer = "other-issuer"
	wrongIssTok, _, err := NewJWTManager(&wrongIssCfg, logger).GenerateToken("u", "e", "n", nil, nil, "", "")
	require.NoError(t, err)
	_, err = mgr.ValidateToken(wrongIssTok)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid issuer")

	wrongAudCfg := *cfg
	wrongAudCfg.Audience = "other-audience"
	wrongAudTok, _, err := NewJWTManager(&wrongAudCfg, logger).GenerateToken("u", "e", "n", nil, nil, "", "")
	require.NoError(t, err)
	_, err = mgr.ValidateToken(wrongAudTok)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid audience")

	// Unsupported algorithm & nil manager fail closed.
	badAlgCfg := DefaultJWTConfig()
	badAlgCfg.Algorithm = "NONE"
	_, _, err = NewJWTManager(badAlgCfg, logger).GenerateToken("u", "e", "n", nil, nil, "", "")
	require.Error(t, err)
	_, err = NewJWTManager(badAlgCfg, logger).ValidateToken(access)
	require.Error(t, err)

	var nilMgr *JWTManager
	_, _, err = nilMgr.GenerateToken("u", "e", "n", nil, nil, "", "")
	require.Error(t, err)
	_, err = nilMgr.ValidateToken(access)
	require.Error(t, err)
}

func encodeJSONMap(t *testing.T, fields map[string]string) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(fields)
	require.NoError(t, err)
	return bytes.NewReader(b)
}

func TestJWTManager_HS256_RefreshAndRotation(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := DefaultJWTConfig()
	cfg.Algorithm = "HS256"
	cfg.SigningKey = []byte("hs256-signing-secret-key-for-tests!")

	mgr := NewJWTManager(cfg, logger)

	_, refreshTok, err := mgr.GenerateToken("user-1", "u1@example.com", "u1", []string{"user"}, []string{"chat:create"}, "team-1", "org-1")
	require.NoError(t, err)

	// Direct RefreshToken method.
	newAccess, err := mgr.RefreshToken(refreshTok, []string{"viewer"}, []string{"chat:read"}, "team-2", "org-2")
	require.NoError(t, err)
	claims, err := mgr.ValidateToken(newAccess)
	require.NoError(t, err)
	assert.Equal(t, "user-1", claims.UserID)
	assert.Equal(t, []string{"viewer"}, claims.Roles)
	assert.Equal(t, "team-2", claims.TeamID)

	// Direct RefreshToken rejects bad token.
	_, err = mgr.RefreshToken("not-a-jwt", nil, nil, "", "")
	require.Error(t, err)

	// HandleRefresh without RoleResolver uses least-privilege defaults and rotates refresh token.
	t.Run("HandleRefresh default least-privilege roles and rotation", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", encodeJSONMap(t, map[string]string{"refresh_token": refreshTok}))
		rec := httptest.NewRecorder()
		mgr.HandleRefresh(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.AccessToken)
		assert.NotEmpty(t, resp.RefreshToken)
		assert.Equal(t, "Bearer", resp.TokenType)

		c, err := mgr.ValidateToken(resp.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, []string{"user"}, c.Roles)
		assert.Equal(t, []string{"chat:create", "embedding:create"}, c.Permissions)

		// Rotated refresh token is itself valid.
		_, err = mgr.ValidateToken(resp.RefreshToken)
		require.NoError(t, err)
	})

	// HandleRefresh with custom RoleResolver resolves updated roles.
	t.Run("HandleRefresh with custom RoleResolver", func(t *testing.T) {
		cfgWithResolver := *cfg
		cfgWithResolver.RoleResolver = UserRoleResolverFunc(func(_ context.Context, subject string) ([]string, []string, error) {
			if subject == "user-1" {
				return []string{"developer"}, []string{"chat:create", "models:read"}, nil
			}
			return nil, nil, errors.New("unknown user")
		})
		mgrWithResolver := NewJWTManager(&cfgWithResolver, logger)

		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", encodeJSONMap(t, map[string]string{"refresh_token": refreshTok}))
		rec := httptest.NewRecorder()
		mgrWithResolver.HandleRefresh(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		c, err := mgrWithResolver.ValidateToken(resp.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, []string{"developer"}, c.Roles)
		assert.Equal(t, []string{"chat:create", "models:read"}, c.Permissions)
	})

	// HandleRefresh fails closed (403) when RoleResolver returns error.
	t.Run("HandleRefresh fails closed on resolver error", func(t *testing.T) {
		cfgDeny := *cfg
		cfgDeny.RoleResolver = UserRoleResolverFunc(func(_ context.Context, _ string) ([]string, []string, error) {
			return nil, nil, errors.New("account suspended")
		})
		mgrDeny := NewJWTManager(&cfgDeny, logger)

		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", encodeJSONMap(t, map[string]string{"refresh_token": refreshTok}))
		rec := httptest.NewRecorder()
		mgrDeny.HandleRefresh(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	// HandleRefresh error cases: GET -> 405, bad JSON -> 400, bad token -> 401, nil config -> 501.
	t.Run("HandleRefresh HTTP validation errors", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mgr.HandleRefresh(rec, httptest.NewRequest(http.MethodGet, "/auth/refresh", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

		rec = httptest.NewRecorder()
		mgr.HandleRefresh(rec, httptest.NewRequest(http.MethodPost, "/auth/refresh", strings.NewReader("{bad")))
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		rec = httptest.NewRecorder()
		mgr.HandleRefresh(rec, httptest.NewRequest(http.MethodPost, "/auth/refresh", strings.NewReader(`{"refresh_token":"invalid"}`)))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		rec = httptest.NewRecorder()
		NewJWTManager(nil, logger).HandleRefresh(rec, httptest.NewRequest(http.MethodPost, "/auth/refresh", nil))
		assert.Equal(t, http.StatusNotImplemented, rec.Code)
	})
}

func TestJWTManager_HandleLogin_FailClosedAndCustomVerifier(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("login-secret-key-32-bytes-long!!")

	// Without CredentialVerifier -> fails closed with 501 Not Implemented.
	mgrNoVerifier := NewJWTManager(cfg, logger)
	rec := httptest.NewRecorder()
	mgrNoVerifier.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/auth/login", encodeJSONMap(t, map[string]string{"username": "alice", "password": "pw"})))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// Method not allowed, bad JSON, oversized body.
	rec = httptest.NewRecorder()
	mgrNoVerifier.HandleLogin(rec, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	rec = httptest.NewRecorder()
	mgrNoVerifier.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader("{bad")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	hugeBody := bytes.NewReader([]byte(`{"username":"` + strings.Repeat("a", int(maxAuthBodyBytes)+100) + `"}`))
	rec = httptest.NewRecorder()
	mgrNoVerifier.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/auth/login", hugeBody))
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	// With custom CredentialVerifier -> rejects bad creds (401), issues tokens for valid creds (200).
	cfgWithVerifier := *cfg
	cfgWithVerifier.CredentialVerifier = func(_ context.Context, username, password string) (*AuthenticatedUser, error) {
		if username == "alice" && password == "correct-pw" {
			return &AuthenticatedUser{
				UserID:      "uid-alice",
				Email:       "alice@example.com",
				Username:    "alice",
				Roles:       []string{"editor"},
				Permissions: []string{"chat:create"},
			}, nil
		}
		return nil, errors.New("invalid credentials")
	}
	mgr := NewJWTManager(&cfgWithVerifier, logger)

	rec = httptest.NewRecorder()
	mgr.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/auth/login", encodeJSONMap(t, map[string]string{"username": "alice", "password": "wrong"})))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = httptest.NewRecorder()
	mgr.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/auth/login", encodeJSONMap(t, map[string]string{"username": "alice", "password": "correct-pw"})))
	require.Equal(t, http.StatusOK, rec.Code)

	var tokResp TokenResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tokResp))
	claims, err := mgr.ValidateToken(tokResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "uid-alice", claims.UserID)
	assert.Equal(t, []string{"editor"}, claims.Roles)
}

func TestJWTManager_ExtractTokenAndMiddleware(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("middleware-secret-key-32-bytes!!")
	mgr := NewJWTManager(cfg, logger)

	access, _, err := mgr.GenerateToken("u-mw", "mw@example.com", "mw", []string{"user"}, []string{"chat:create"}, "", "")
	require.NoError(t, err)

	// Extract from Bearer header
	reqHeader := httptest.NewRequest(http.MethodGet, "/api", nil)
	reqHeader.Header.Set("Authorization", "Bearer "+access)
	tok, err := mgr.ExtractTokenFromRequest(reqHeader)
	require.NoError(t, err)
	assert.Equal(t, access, tok)

	// Extract from cookie
	reqCookie := httptest.NewRequest(http.MethodGet, "/api", nil)
	reqCookie.AddCookie(&http.Cookie{
		Name:     "access_token",
		Value:    access,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	tok, err = mgr.ExtractTokenFromRequest(reqCookie)
	require.NoError(t, err)
	assert.Equal(t, access, tok)

	// Extract from query parameter
	reqQuery := httptest.NewRequest(http.MethodGet, "/api?access_token="+access, nil)
	tok, err = mgr.ExtractTokenFromRequest(reqQuery)
	require.NoError(t, err)
	assert.Equal(t, access, tok)

	// Missing token -> error
	_, err = mgr.ExtractTokenFromRequest(httptest.NewRequest(http.MethodGet, "/api", nil))
	require.Error(t, err)

	// GetClaimsFromContext on nil or empty context -> error
	_, err = GetClaimsFromContext(context.TODO())
	require.Error(t, err)
	_, err = GetClaimsFromContext(context.Background())
	require.Error(t, err)

	// Middleware allows valid token and populates context claims; rejects missing/invalid.
	handler := mgr.JWTMiddleware(func(w http.ResponseWriter, r *http.Request) {
		c, err := GetClaimsFromContext(r.Context())
		require.NoError(t, err)
		assert.Equal(t, "u-mw", c.UserID)
		w.WriteHeader(http.StatusOK)
	})

	rec := httptest.NewRecorder()
	handler(rec, reqHeader)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/api", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	reqBad := httptest.NewRequest(http.MethodGet, "/api", nil)
	reqBad.Header.Set("Authorization", "Bearer invalid.jwt.token")
	rec = httptest.NewRecorder()
	handler(rec, reqBad)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestUnifiedAuthManager_JWTIntegration(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()

	defCfg := DefaultEnhancedAuthConfig()
	require.NotNil(t, defCfg)
	require.NotNil(t, defCfg.JWT)

	jwtCfg := DefaultJWTConfig()
	jwtCfg.SigningKey = []byte("unified-jwt-secret-key-32-bytes!")

	unified, err := NewUnifiedAuthManager(&EnhancedAuthConfig{
		JWT:                jwtCfg,
		MasterAPIKey:       "master-test-key",
		DefaultRoles:       []string{"user"},
		DefaultPermissions: []string{"chat:create"},
	}, nil, logger)
	require.NoError(t, err)

	// Generate & refresh JWT through UnifiedAuthManager.
	access, refresh, err := unified.GenerateJWTToken("u-uni", "uni@example.com", "uni", []string{"admin"}, []string{"chat:create", "models:read"}, "t1", "o1")
	require.NoError(t, err)
	refreshed, err := unified.RefreshJWTToken(refresh, []string{"user"}, []string{"chat:create"}, "t1", "o1")
	require.NoError(t, err)
	assert.NotEmpty(t, refreshed)

	// AuthenticateRequest with JWT Bearer token.
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	authCtx, err := unified.AuthenticateRequest(req)
	require.NoError(t, err)
	assert.Equal(t, "u-uni", authCtx.UserID)

	// Role & permission checks (admin role has full permissions; basic user is restricted).
	assert.True(t, unified.ValidateRole(authCtx, "admin"))
	assert.False(t, unified.ValidateRole(authCtx, "superadmin"))
	assert.True(t, unified.ValidatePermission(authCtx, "chat:create"))
	assert.True(t, unified.ValidatePermission(authCtx, "models:read"))

	// Middleware + RequirePermission + RequireRole.
	protected := unified.Middleware()(unified.RequireRole("admin")(unified.RequirePermission("chat:create")(func(w http.ResponseWriter, r *http.Request) {
		ctxVal, err := GetAuthContextFromContext(r.Context())
		require.NoError(t, err)
		assert.Equal(t, "u-uni", ctxVal.UserID)
		w.WriteHeader(http.StatusOK)
	})))

	rec := httptest.NewRecorder()
	protected(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	// Missing auth -> 401.
	rec = httptest.NewRecorder()
	protected(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Missing required role / permission -> 403.
	userTok, _, err := unified.GenerateJWTToken("u-basic", "b@example.com", "basic", []string{"user"}, []string{"chat:create"}, "", "")
	require.NoError(t, err)
	reqBasic := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	reqBasic.Header.Set("Authorization", "Bearer "+userTok)

	basicCtx, err := unified.AuthenticateRequest(reqBasic)
	require.NoError(t, err)
	assert.True(t, unified.ValidatePermission(basicCtx, "chat:create"))
	assert.False(t, unified.ValidatePermission(basicCtx, "billing:delete"))

	rec = httptest.NewRecorder()
	protected(rec, reqBasic)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	permOnly := unified.Middleware()(unified.RequirePermission("billing:delete")(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec = httptest.NewRecorder()
	permOnly(rec, reqBasic)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// RegisterAuthRoutes registers JWT auth endpoints on mux.
	mux := http.NewServeMux()
	unified.RegisterAuthRoutes(mux)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/login", encodeJSONMap(t, map[string]string{"username": "alice", "password": "pw"})))
	if rec.Code == http.StatusNotFound {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/jwt/login", encodeJSONMap(t, map[string]string{"username": "alice", "password": "pw"})))
	}
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// Without JWT configured, GenerateJWTToken and RefreshJWTToken fail cleanly.
	noJWT, err := NewUnifiedAuthManager(&EnhancedAuthConfig{}, nil, logger)
	require.NoError(t, err)
	_, _, err = noJWT.GenerateJWTToken("u", "e", "n", nil, nil, "", "")
	require.Error(t, err)
	_, err = noJWT.RefreshJWTToken("tok", nil, nil, "", "")
	require.Error(t, err)
}

func TestJWTManager_AuthenticateRequest_ExternalAuthenticatorAndRBAC(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := DefaultJWTConfig()
	cfg.Algorithm = "HS256"
	cfg.SigningKey = []byte("gate-jwt-adapter-secret-32-bytes")
	mgr := NewJWTManager(cfg, logger)

	// 1. Valid JWT authenticates via AuthenticateRequest and populates full metadata + RBAC principal.
	accessToken, _, err := mgr.GenerateToken(
		"user-99",
		"orgadmin@acme.test",
		"alice",
		[]string{"viewer", "org_admin"},
		[]string{"keys:write"},
		"team-core",
		"org-acme",
	)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)

	id, decision := mgr.AuthenticateRequest(req)
	require.Equal(t, DecisionAllow, decision)
	assert.Equal(t, RoleVirtualKey, id.Role())

	vk, ok := id.VirtualKey()
	require.True(t, ok)
	assert.Equal(t, "jwt:user-99", vk.ID)
	assert.Equal(t, "user-99", vk.UserID)
	assert.Equal(t, "org-acme", vk.OrgID)
	assert.Equal(t, "team-core", vk.TeamID)
	assert.Equal(t, "jwt", vk.Metadata[MetaAuthMethod])
	assert.Equal(t, "user-99", vk.Metadata["user_id"])
	assert.Equal(t, "orgadmin@acme.test", vk.Metadata["email"])
	assert.Equal(t, "orgadmin@acme.test", vk.Metadata["user_email"])
	assert.Equal(t, "org-acme", vk.Metadata["org_id"])
	assert.Equal(t, "team-core", vk.Metadata["team_id"])
	assert.Equal(t, "viewer,org_admin", vk.Metadata["roles"])
	assert.Equal(t, string(RBACOrgAdmin), vk.Metadata["rbac_role"])
	assert.NotEmpty(t, vk.Metadata["session_iat"])

	// PrincipalFromIdentity extracts RBAC role, email, org, and team natively.
	principal := PrincipalFromIdentity(id)
	require.NotNil(t, principal)
	assert.Equal(t, "jwt:user-99", principal.Subject)
	assert.Equal(t, "orgadmin@acme.test", principal.Email)
	assert.Equal(t, "alice", principal.Name)
	assert.Equal(t, RBACOrgAdmin, principal.Role)
	assert.Equal(t, "org-acme", principal.OrgID)
	assert.Equal(t, "team-core", principal.TeamID)

	policy := NewDefaultRBACPolicy()
	assert.True(t, policy.HasPermission(principal.Role, PermKeysWrite))
	assert.False(t, policy.HasPermission(principal.Role, PermConfigReload))

	// 2. Wire into auth.Gate via ExternalAuthenticator() and verify end-to-end Gate + RBAC guard.
	gate := NewGate(GateConfig{
		External: mgr.ExternalAuthenticator(),
	})
	gateID, gateDec := gate.Authenticate(req)
	require.Equal(t, DecisionAllow, gateDec)
	gatePrincipal := PrincipalFromIdentity(gateID)
	require.NotNil(t, gatePrincipal)
	assert.Equal(t, RBACOrgAdmin, gatePrincipal.Role)

	// 3. Unknown role falls back safely to least-privilege RBACViewer.
	viewerTok, _, err := mgr.GenerateToken("user-basic", "basic@acme.test", "bob", []string{"custom_unmapped_role"}, nil, "", "org-acme")
	require.NoError(t, err)
	reqBasic := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqBasic.Header.Set("Authorization", "Bearer "+viewerTok)
	basicID, basicDec := mgr.AuthenticateRequest(reqBasic)
	require.Equal(t, DecisionAllow, basicDec)
	basicPrincipal := PrincipalFromIdentity(basicID)
	require.NotNil(t, basicPrincipal)
	assert.Equal(t, RBACViewer, basicPrincipal.Role)

	// 4. Expired JWT rejected with DecisionUnauthorized.
	expiredCfg := *cfg
	expiredCfg.TokenExpiration = -2 * time.Minute
	expiredTok, _, err := NewJWTManager(&expiredCfg, logger).GenerateToken("u-exp", "e@acme.test", "exp", []string{"admin"}, nil, "", "")
	require.NoError(t, err)
	reqExpired := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqExpired.Header.Set("Authorization", "Bearer "+expiredTok)
	expID, expDec := mgr.AuthenticateRequest(reqExpired)
	assert.Equal(t, DecisionUnauthorized, expDec)
	assert.Equal(t, RoleAnonymous, expID.Role())

	_, gateExpDec := gate.Authenticate(reqExpired)
	assert.Equal(t, DecisionUnauthorized, gateExpDec)

	// 5. Wrong signature rejected with DecisionUnauthorized.
	wrongKeyCfg := *cfg
	wrongKeyCfg.SigningKey = []byte("completely-different-secret-key!")
	wrongSigTok, _, err := NewJWTManager(&wrongKeyCfg, logger).GenerateToken("u-bad", "b@acme.test", "bad", []string{"admin"}, nil, "", "")
	require.NoError(t, err)
	reqWrongSig := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqWrongSig.Header.Set("Authorization", "Bearer "+wrongSigTok)
	badID, badDec := mgr.AuthenticateRequest(reqWrongSig)
	assert.Equal(t, DecisionUnauthorized, badDec)
	assert.Equal(t, RoleAnonymous, badID.Role())

	// 6. Missing/malformed Authorization header & nil JWTManager fail closed.
	_, missDec := mgr.AuthenticateRequest(httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, DecisionUnauthorized, missDec)

	reqMalformed := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqMalformed.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	_, malDec := mgr.AuthenticateRequest(reqMalformed)
	assert.Equal(t, DecisionUnauthorized, malDec)

	var nilMgr *JWTManager
	_, nilDec := nilMgr.AuthenticateRequest(req)
	assert.Equal(t, DecisionUnauthorized, nilDec)
	_, nilExtOK := nilMgr.ExternalAuthenticator()(req, accessToken)
	assert.False(t, nilExtOK)
}

func TestJWTConfig_StringKeysAndJSONSerialization(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()

	// Empty config is not configured.
	var nilCfg *JWTConfig
	assert.False(t, nilCfg.IsConfigured())
	assert.False(t, (&JWTConfig{}).IsConfigured())

	// 1. HS256 via SecretKey string (YAML/config-friendly).
	// #nosec G101 -- synthetic test-only HMAC signing secret
	hsCfg := &JWTConfig{
		SecretKey: "yaml-hs256-secret-key-32-bytes!!",
		Issuer:    "ogem-proxy",
		Audience:  "ogem-api",
	}
	assert.True(t, hsCfg.IsConfigured())

	// JSON serialization MUST NOT leak secrets or fail on func/interface fields.
	rawJSON, err := json.Marshal(hsCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "yaml-hs256-secret-key")

	hsMgr := NewJWTManager(hsCfg, logger)
	tok, _, err := hsMgr.GenerateToken("u-yaml", "yaml@example.com", "yamluser", []string{"org_admin"}, nil, "team-1", "org-1")
	require.NoError(t, err)

	claims, err := hsMgr.ValidateToken(tok)
	require.NoError(t, err)
	assert.Equal(t, "u-yaml", claims.UserID)

	// 2. RS256 via inline PEM PrivateKey and PublicKey.
	rsaKey := generateTestRSAKey(t, 2048)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))
	pubDER, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	require.NoError(t, err)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

	rsCfg := &JWTConfig{
		PrivateKey: privPEM,
		PublicKey:  pubPEM,
		Issuer:     "ogem-rs",
		Audience:   "ogem-api",
	}
	assert.True(t, rsCfg.IsConfigured())
	rawRSJSON, err := json.Marshal(rsCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(rawRSJSON), "RSA PRIVATE KEY")

	rsMgr := NewJWTManager(rsCfg, logger)
	rsTok, _, err := rsMgr.GenerateToken("u-rs", "rs@example.com", "rsuser", []string{"platform_admin"}, nil, "", "org-rs")
	require.NoError(t, err)

	// Public-key-only verifier validates the RS256 token cleanly.
	pubOnlyMgr := NewJWTManager(&JWTConfig{
		PublicKey: pubPEM,
		Issuer:    "ogem-rs",
		Audience:  "ogem-api",
	}, logger)
	rsClaims, err := pubOnlyMgr.ValidateToken(rsTok)
	require.NoError(t, err)
	assert.Equal(t, "u-rs", rsClaims.UserID)
}
