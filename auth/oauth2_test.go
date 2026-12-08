package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"golang.org/x/oauth2"
)

func testStateCookie(value string) *http.Cookie {
	return &http.Cookie{
		Name:     "oauth_state",
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

func testBearerToken(value string) *oauth2.Token {
	return &oauth2.Token{
		AccessToken: value,
		TokenType:   "Bearer",
	}
}

func newTestOAuth2JWTManager(t *testing.T) *JWTManager {
	t.Helper()
	cfg := DefaultJWTConfig()
	cfg.SigningKey = []byte("oauth2-test-jwt-secret-key-32b!!")
	return NewJWTManager(cfg, zaptest.NewLogger(t).Sugar())
}

func newMockOAuth2Server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.FormValue("code") == "bad-code" {
			http.Error(w, "invalid_grant", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "mock-provider-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer mock-provider-access-token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuth2UserInfo{
				ID:       "998877",
				Email:    "dev@example.com",
				Name:     "Dev User",
				Username: "devuser",
			})
		case "Bearer github-fallback-token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuth2UserInfo{
				ID:    "gh-1",
				Email: "gh@example.com",
				Name:  "Octo Cat",
			})
		case "Bearer ms-fallback-token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuth2UserInfo{
				ID:    "ms-1",
				Email: "ms@example.com",
				Name:  "MS User",
			})
		case "Bearer bad-json-token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{not-json"))
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestNewOAuth2Manager_ProvidersAndValidation(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	jwtMgr := newTestOAuth2JWTManager(t)

	idpBase := "https://idp.example.com"
	mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
		"google": {
			Provider:     "google",
			ClientID:     "g-id",
			ClientSecret: "g-sec",
			RedirectURL:  "https://app.example.com/cb",
		},
		"microsoft": {
			Provider:     "microsoft",
			ClientID:     "m-id",
			ClientSecret: "m-sec",
			RedirectURL:  "https://app.example.com/cb",
		},
		"github": {
			Provider:     "github",
			ClientID:     "gh-id",
			ClientSecret: "gh-sec",
			RedirectURL:  "https://app.example.com/cb",
		},
		"corp": {
			Provider:     "generic",
			ClientID:     "c-id",
			ClientSecret: "c-sec",
			AuthURL:      idpBase + "/auth",
			TokenURL:     idpBase + "/token",
			UserInfoURL:  idpBase + "/userinfo",
			RedirectURL:  "https://app.example.com/cb",
		},
	}, jwtMgr, logger)
	require.NoError(t, err)
	require.NotNil(t, mgr)

	for _, provider := range []string{"google", "microsoft", "github", "corp"} {
		authURL, err := mgr.GetAuthURL(provider, "state-123")
		require.NoError(t, err)
		assert.Contains(t, authURL, "state=state-123")
	}

	_, err = mgr.GetAuthURL("unknown", "state-123")
	require.Error(t, err)

	// Invalid configs rejected.
	_, err = NewOAuth2Manager(map[string]*OAuth2Config{"nil": nil}, jwtMgr, logger)
	require.Error(t, err)

	_, err = NewOAuth2Manager(map[string]*OAuth2Config{
		"bad-generic": {Provider: "generic", ClientID: "id"},
	}, jwtMgr, logger)
	require.Error(t, err)

	_, err = NewOAuth2Manager(map[string]*OAuth2Config{
		"unsupported": {Provider: "unknown-idp"},
	}, jwtMgr, logger)
	require.Error(t, err)
}

func TestOAuth2Manager_GenerateStateTokenAndSecureLoginCookie(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	jwtMgr := newTestOAuth2JWTManager(t)
	srv := newMockOAuth2Server(t)

	mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
		"generic": {
			Provider:     "generic",
			ClientID:     "cid",
			ClientSecret: "csec",
			AuthURL:      srv.URL + "/authorize",
			TokenURL:     srv.URL + "/token",
			UserInfoURL:  srv.URL + "/userinfo",
			RedirectURL:  "https://app.example.com/auth/oauth2/callback?provider=generic",
		},
	}, jwtMgr, logger)
	require.NoError(t, err)

	// GenerateStateToken produces high-entropy URL-safe tokens that differ across calls.
	s1, err := mgr.GenerateStateToken()
	require.NoError(t, err)
	s2, err := mgr.GenerateStateToken()
	require.NoError(t, err)
	assert.NotEqual(t, s1, s2)
	rawBytes, err := base64.URLEncoding.DecodeString(s1)
	require.NoError(t, err)
	assert.Len(t, rawBytes, 32)

	// Missing provider -> 400.
	rec := httptest.NewRecorder()
	mgr.HandleOAuth2Login(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Unknown provider -> 400.
	rec = httptest.NewRecorder()
	mgr.HandleOAuth2Login(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login?provider=nope", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Valid provider -> 307 redirect + secure state cookie matching query parameter.
	rec = httptest.NewRecorder()
	mgr.HandleOAuth2Login(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login?provider=generic", nil))
	assert.Equal(t, http.StatusTemporaryRedirect, rec.Code)

	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	stateCookie := cookies[0]
	assert.Equal(t, "oauth_state", stateCookie.Name)
	assert.True(t, stateCookie.HttpOnly)
	assert.True(t, stateCookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, stateCookie.SameSite)
	assert.Equal(t, 600, stateCookie.MaxAge)
	assert.NotEmpty(t, stateCookie.Value)

	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, stateCookie.Value, loc.Query().Get("state"))
}

func TestOAuth2Manager_CallbackExchangeUserInfoAndRoleResolver(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	jwtMgr := newTestOAuth2JWTManager(t)
	srv := newMockOAuth2Server(t)

	mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
		"corp": {
			Provider:     "generic",
			ClientID:     "cid",
			ClientSecret: "csec",
			AuthURL:      srv.URL + "/authorize",
			TokenURL:     srv.URL + "/token",
			UserInfoURL:  srv.URL + "/userinfo",
			RedirectURL:  "https://app.example.com/cb",
		},
		"github": {
			Provider:     "github",
			ClientID:     "gh-id",
			ClientSecret: "gh-sec",
			UserInfoURL:  srv.URL + "/userinfo",
			RedirectURL:  "https://app.example.com/cb",
		},
		"microsoft": {
			Provider:     "microsoft",
			ClientID:     "ms-id",
			ClientSecret: "ms-sec",
			UserInfoURL:  srv.URL + "/userinfo",
			RedirectURL:  "https://app.example.com/cb",
		},
		"no-userinfo": {
			Provider:     "generic",
			ClientID:     "cid",
			ClientSecret: "csec",
			AuthURL:      srv.URL + "/authorize",
			TokenURL:     srv.URL + "/token",
			RedirectURL:  "https://app.example.com/cb",
		},
	}, jwtMgr, logger)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mgr.RegisterOAuth2Routes(mux)

	// 1. State validation failures (missing provider, missing cookie, mismatched state, empty state).
	t.Run("callback state and input validation", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback", nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Missing cookie
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=abc&code=ok", nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Mismatched state
		req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=wrong&code=ok", nil)
		req.AddCookie(testStateCookie("expected"))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Provider error param clears state cookie and returns 400
		req = httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s1&error=access_denied&error_description=cancelled", nil)
		req.AddCookie(testStateCookie("s1"))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		cleared := rec.Result().Cookies()
		require.Len(t, cleared, 1)
		assert.Equal(t, -1, cleared[0].MaxAge)
		assert.True(t, cleared[0].HttpOnly)
		assert.True(t, cleared[0].Secure)

		// Missing authorization code -> 400
		req = httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s1", nil)
		req.AddCookie(testStateCookie("s1"))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Failed code exchange -> 500
		req = httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s1&code=bad-code", nil)
		req.AddCookie(testStateCookie("s1"))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)

		// Missing userinfo URL -> 500
		req = httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=no-userinfo&state=s1&code=ok", nil)
		req.AddCookie(testStateCookie("s1"))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	// 2. End-to-end callback with default least-privilege roles.
	t.Run("callback succeeds with least-privilege defaults", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=valid-state&code=good-code", nil)
		req.AddCookie(testStateCookie("valid-state"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		claims, err := jwtMgr.ValidateToken(resp.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, "corp:998877", claims.UserID)
		assert.Equal(t, "dev@example.com", claims.Email)
		assert.Equal(t, []string{"user"}, claims.Roles)
		assert.Equal(t, []string{"chat:create", "embedding:create"}, claims.Permissions)
	})

	// 3. End-to-end callback with custom UserRoleResolver (allow & fail-closed deny).
	t.Run("callback with custom role resolver", func(t *testing.T) {
		mgr.SetRoleResolver(UserRoleResolverFunc(func(_ context.Context, subject string) ([]string, []string, error) {
			assert.Equal(t, "corp:998877", subject)
			return []string{"team_admin"}, []string{"chat:create", "keys:manage"}, nil
		}))

		req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s2&code=good-code", nil)
		req.AddCookie(testStateCookie("s2"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp TokenResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		claims, err := jwtMgr.ValidateToken(resp.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, []string{"team_admin"}, claims.Roles)
		assert.Equal(t, []string{"chat:create", "keys:manage"}, claims.Permissions)

		// Resolver error fails closed with 403 Forbidden.
		mgr.SetRoleResolver(UserRoleResolverFunc(func(_ context.Context, _ string) ([]string, []string, error) {
			return nil, nil, errors.New("user disabled")
		}))
		reqDeny := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s3&code=good-code", nil)
		reqDeny.AddCookie(testStateCookie("s3"))
		recDeny := httptest.NewRecorder()
		mux.ServeHTTP(recDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, recDeny.Code)

		mgr.SetRoleResolver(nil)
	})

	// 4. Direct ValidateOAuth2Token, GetUserInfo provider field mappings, and error paths.
	t.Run("ValidateOAuth2Token and GetUserInfo field mappings", func(t *testing.T) {
		info, err := mgr.ValidateOAuth2Token("corp", "mock-provider-access-token")
		require.NoError(t, err)
		assert.Equal(t, "devuser", info.Username)
		assert.Equal(t, "corp", info.Provider)

		ghInfo, err := mgr.GetUserInfo("github", testBearerToken("github-fallback-token"))
		require.NoError(t, err)
		assert.Equal(t, "Octo Cat", ghInfo.Username)

		msInfo, err := mgr.GetUserInfo("microsoft", testBearerToken("ms-fallback-token"))
		require.NoError(t, err)
		assert.Equal(t, "ms@example.com", msInfo.Username)

		_, err = mgr.ValidateOAuth2Token("corp", "invalid-token")
		require.Error(t, err)

		_, err = mgr.ValidateOAuth2Token("corp", "bad-json-token")
		require.Error(t, err)

		_, err = mgr.ExchangeCode("unconfigured", "code")
		require.Error(t, err)

		_, err = mgr.GetUserInfo("unconfigured", testBearerToken("tok"))
		require.Error(t, err)
	})

	// 5. Nil JWTManager fails closed with 500.
	t.Run("callback fails closed without JWTManager", func(t *testing.T) {
		mgrNoJWT, err := NewOAuth2Manager(map[string]*OAuth2Config{
			"corp": {
				Provider:     "generic",
				ClientID:     "cid",
				ClientSecret: "csec",
				AuthURL:      srv.URL + "/authorize",
				TokenURL:     srv.URL + "/token",
				UserInfoURL:  srv.URL + "/userinfo",
			},
		}, nil, logger)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=corp&state=s4&code=good-code", nil)
		req.AddCookie(testStateCookie("s4"))
		rec := httptest.NewRecorder()
		mgrNoJWT.HandleOAuth2Callback(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)

		// Nil receiver SetRoleResolver is safe.
		var nilMgr *OAuth2Manager
		assert.NotPanics(t, func() {
			nilMgr.SetRoleResolver(nil)
		})
	})
}

func TestUnifiedAuthManager_OAuth2Integration(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	srv := newMockOAuth2Server(t)

	jwtCfg := DefaultJWTConfig()
	jwtCfg.SigningKey = []byte("unified-oauth2-secret-key-32b!!!")

	unified, err := NewUnifiedAuthManager(&EnhancedAuthConfig{
		JWT: jwtCfg,
		OAuth2: map[string]*OAuth2Config{
			"corp": {
				Provider:     "generic",
				ClientID:     "cid",
				ClientSecret: "csec",
				AuthURL:      srv.URL + "/authorize",
				TokenURL:     srv.URL + "/token",
				UserInfoURL:  srv.URL + "/userinfo",
				RedirectURL:  "https://app.example.com/cb",
			},
		},
		DefaultRoles:       []string{"user"},
		DefaultPermissions: []string{"chat:create"},
	}, nil, logger)
	require.NoError(t, err)

	authURL, err := unified.GetOAuth2AuthURL("corp")
	require.NoError(t, err)
	assert.Contains(t, authURL, srv.URL+"/authorize")

	userInfo, accessTok, refreshTok, err := unified.HandleOAuth2Callback("corp", "good-code")
	require.NoError(t, err)
	require.NotNil(t, userInfo)
	assert.Equal(t, "998877", userInfo.ID)
	assert.NotEmpty(t, accessTok)
	assert.NotEmpty(t, refreshTok)

	// RegisterAuthRoutes registers OAuth2 routes too.
	mux := http.NewServeMux()
	unified.RegisterAuthRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login?provider=corp", nil))
	assert.Equal(t, http.StatusTemporaryRedirect, rec.Code)

	// Without OAuth2 configured, GetOAuth2AuthURL and HandleOAuth2Callback fail cleanly.
	noOAuth, err := NewUnifiedAuthManager(&EnhancedAuthConfig{}, nil, logger)
	require.NoError(t, err)
	_, err = noOAuth.GetOAuth2AuthURL("corp")
	require.Error(t, err)
	noInfo, noAccess, noRefresh, err := noOAuth.HandleOAuth2Callback("corp", "code")
	require.Error(t, err)
	assert.Nil(t, noInfo)
	assert.Empty(t, noAccess)
	assert.Empty(t, noRefresh)
}
