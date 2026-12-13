package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
)

func TestOAuthDiscoveryMetadata(t *testing.T) {
	srv, err := NewOAuthServer(OAuthConfig{
		Issuer:          "https://mcp.example.com",
		ScopesSupported: []string{"mcp:tools", "mcp:resources"},
	})
	require.NoError(t, err)

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/v1/mcp",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.HandleProtectedResourceMetadata(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, path)

		var meta ProtectedResourceMetadata
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meta))
		assert.Equal(t, "https://mcp.example.com/v1/mcp", meta.Resource)
		assert.Equal(t, []string{"https://mcp.example.com"}, meta.AuthorizationServers)
		assert.Equal(t, []string{"header"}, meta.BearerMethodsSupported)
		assert.Equal(t, []string{"mcp:tools", "mcp:resources"}, meta.ScopesSupported)
	}

	asReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	asRec := httptest.NewRecorder()
	srv.HandleAuthorizationServerMetadata(asRec, asReq)
	require.Equal(t, http.StatusOK, asRec.Code)

	var asMeta AuthorizationServerMetadata
	require.NoError(t, json.Unmarshal(asRec.Body.Bytes(), &asMeta))
	assert.Equal(t, "https://mcp.example.com", asMeta.Issuer)
	assert.Equal(t, "https://mcp.example.com/v1/mcp/oauth/authorize", asMeta.AuthorizationEndpoint)
	assert.Equal(t, "https://mcp.example.com/v1/mcp/oauth/token", asMeta.TokenEndpoint)
	assert.Equal(t, "https://mcp.example.com/v1/mcp/oauth/register", asMeta.RegistrationEndpoint)
	assert.Equal(t, []string{"S256"}, asMeta.CodeChallengeMethodsSupported)
	assert.Contains(t, asMeta.GrantTypesSupported, "authorization_code")
	assert.Contains(t, asMeta.GrantTypesSupported, "refresh_token")
	assert.Contains(t, asMeta.GrantTypesSupported, "client_credentials")
}

func TestOAuthDynamicClientRegistrationAndBoundedStore(t *testing.T) {
	srv, err := NewOAuthServer(OAuthConfig{
		Issuer:     "https://mcp.example.com",
		MaxClients: 3,
	})
	require.NoError(t, err)

	// Reject dangerous redirect URI schemes.
	badReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/register", strings.NewReader(`{
		"client_name": "evil",
		"redirect_uris": ["javascript:alert(1)"]
	}`))
	badRec := httptest.NewRecorder()
	srv.HandleRegister(badRec, badReq)
	assert.Equal(t, http.StatusBadRequest, badRec.Code)

	// Reject non-loopback plain HTTP redirect URI.
	badHTTPReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/register", strings.NewReader(`{
		"client_name": "insecure",
		"redirect_uris": ["http://example.com/callback"]
	}`))
	badHTTPRec := httptest.NewRecorder()
	srv.HandleRegister(badHTTPRec, badHTTPReq)
	assert.Equal(t, http.StatusBadRequest, badHTTPRec.Code)

	// Register 5 valid clients and assert bounded store size stays <= 3.
	var lastID string
	for i := 0; i < 5; i++ {
		regReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/register", strings.NewReader(`{
			"client_name": "ide-client",
			"redirect_uris": ["http://127.0.0.1:4321/callback"],
			"token_endpoint_auth_method": "client_secret_post"
		}`))
		regRec := httptest.NewRecorder()
		srv.HandleRegister(regRec, regReq)
		require.Equal(t, http.StatusCreated, regRec.Code)

		var resp ClientRegistrationResponse
		require.NoError(t, json.Unmarshal(regRec.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.ClientID)
		assert.NotEmpty(t, resp.ClientSecret)
		lastID = resp.ClientID
	}
	assert.Equal(t, 3, srv.ClientCount())
	assert.NotEmpty(t, lastID)
}

func TestOAuthAuthorizationCodePKCEAndRefreshRotation(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	srv, err := NewOAuthServer(OAuthConfig{
		Issuer:          "https://mcp.example.com",
		AuthCodeTTL:     2 * time.Minute,
		AccessTokenTTL:  10 * time.Minute,
		RefreshTokenTTL: 1 * time.Hour,
		Now:             clock,
	})
	require.NoError(t, err)

	client, err := srv.RegisterClient(ClientRegistrationRequest{
		ClientName:              "cli",
		RedirectURIs:            []string{"http://localhost:8999/cb"},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethod: "none",
	})
	require.NoError(t, err)

	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCD1234"
	challenge := ComputePKCES256Challenge(verifier)

	// Reject plain PKCE method.
	plainReq := httptest.NewRequest(http.MethodGet,
		"/v1/mcp/oauth/authorize?response_type=code&client_id="+url.QueryEscape(client.ClientID)+
			"&redirect_uri="+url.QueryEscape("http://localhost:8999/cb")+
			"&code_challenge="+url.QueryEscape(challenge)+"&code_challenge_method=plain",
		nil)
	plainRec := httptest.NewRecorder()
	srv.HandleAuthorize(plainRec, plainReq)
	assert.Equal(t, http.StatusBadRequest, plainRec.Code)

	// Reject unregistered redirect_uri (no redirect issued).
	badRedirectReq := httptest.NewRequest(http.MethodGet,
		"/v1/mcp/oauth/authorize?response_type=code&client_id="+url.QueryEscape(client.ClientID)+
			"&redirect_uri="+url.QueryEscape("https://evil.example.com/steal")+
			"&code_challenge="+url.QueryEscape(challenge)+"&code_challenge_method=S256",
		nil)
	badRedirectRec := httptest.NewRecorder()
	srv.HandleAuthorize(badRedirectRec, badRedirectReq)
	assert.Equal(t, http.StatusBadRequest, badRedirectRec.Code)
	assert.Empty(t, badRedirectRec.Header().Get("Location"))

	// Valid authorize request issues short-lived auth code via 302 redirect.
	authReq := httptest.NewRequest(http.MethodGet,
		"/v1/mcp/oauth/authorize?response_type=code&client_id="+url.QueryEscape(client.ClientID)+
			"&redirect_uri="+url.QueryEscape("http://localhost:8999/cb")+
			"&code_challenge="+url.QueryEscape(challenge)+
			"&code_challenge_method=S256&scope=mcp:tools&state=xyz123",
		nil)
	authReq = authReq.WithContext(auth.WithIdentity(authReq.Context(), auth.MasterIdentity()))
	authRec := httptest.NewRecorder()
	srv.HandleAuthorize(authRec, authReq)
	require.Equal(t, http.StatusFound, authRec.Code)

	loc, err := url.Parse(authRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "xyz123", loc.Query().Get("state"))
	code := loc.Query().Get("code")
	require.NotEmpty(t, code)

	// Wrong verifier fails PKCE S256 verification and consumes the single-use code.
	wrongForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {client.ClientID},
		"code":          {code},
		"redirect_uri":  {"http://localhost:8999/cb"},
		"code_verifier": {"WRONG-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"},
	}
	wrongTokReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(wrongForm.Encode()))
	wrongTokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wrongTokRec := httptest.NewRecorder()
	srv.HandleToken(wrongTokRec, wrongTokReq)
	assert.Equal(t, http.StatusBadRequest, wrongTokRec.Code)

	// Issue a fresh code and exchange with valid PKCE verifier.
	authRec2 := httptest.NewRecorder()
	srv.HandleAuthorize(authRec2, authReq)
	require.Equal(t, http.StatusFound, authRec2.Code)
	loc2, err := url.Parse(authRec2.Header().Get("Location"))
	require.NoError(t, err)
	code2 := loc2.Query().Get("code")
	require.NotEmpty(t, code2)

	goodForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {client.ClientID},
		"code":          {code2},
		"redirect_uri":  {"http://localhost:8999/cb"},
		"code_verifier": {verifier},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(goodForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	srv.HandleToken(tokRec, tokReq)
	require.Equal(t, http.StatusOK, tokRec.Code)
	assert.Equal(t, "no-store", tokRec.Header().Get("Cache-Control"))

	var tokResp TokenResponse
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &tokResp))
	assert.Equal(t, "Bearer", tokResp.TokenType)
	assert.NotEmpty(t, tokResp.AccessToken)
	assert.NotEmpty(t, tokResp.RefreshToken)
	assert.Equal(t, "mcp:tools", tokResp.Scope)

	// Replay of already-used code must fail.
	replayReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(goodForm.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	replayRec := httptest.NewRecorder()
	srv.HandleToken(replayRec, replayReq)
	assert.Equal(t, http.StatusBadRequest, replayRec.Code)

	// Validate issued access token.
	claims, err := srv.ValidateAccessToken(tokResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, client.ClientID, claims.ClientID)
	assert.Equal(t, "master", claims.Subject)
	assert.Equal(t, []string{"mcp:tools"}, claims.Scopes)

	// Tampered token must fail validation.
	_, err = srv.ValidateAccessToken(tokResp.AccessToken + "tampered")
	assert.ErrorIs(t, err, ErrInvalidToken)

	// Refresh token grant rotates refresh token and issues new access token.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {client.ClientID},
		"refresh_token": {tokResp.RefreshToken},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	srv.HandleToken(refRec, refReq)
	require.Equal(t, http.StatusOK, refRec.Code)

	var refResp TokenResponse
	require.NoError(t, json.Unmarshal(refRec.Body.Bytes(), &refResp))
	assert.NotEmpty(t, refResp.AccessToken)
	assert.NotEqual(t, tokResp.RefreshToken, refResp.RefreshToken)

	// Reusing old rotated refresh token must fail.
	oldRefReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(refForm.Encode()))
	oldRefReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	oldRefRec := httptest.NewRecorder()
	srv.HandleToken(oldRefRec, oldRefReq)
	assert.Equal(t, http.StatusBadRequest, oldRefRec.Code)

	// Revocation invalidates active access token immediately.
	srv.RevokeToken(refResp.AccessToken)
	_, err = srv.ValidateAccessToken(refResp.AccessToken)
	assert.ErrorIs(t, err, ErrInvalidToken)

	// Advance past access token TTL -> ErrTokenExpired.
	advance(15 * time.Minute)
	_, err = srv.ValidateAccessToken(tokResp.AccessToken)
	assert.ErrorIs(t, err, ErrTokenExpired)
}

func TestOAuthClientCredentialsGrantAndUnauthorizedHeader(t *testing.T) {
	srv, err := NewOAuthServer(OAuthConfig{
		Issuer: "https://mcp.example.com",
	})
	require.NoError(t, err)

	client, err := srv.RegisterClient(ClientRegistrationRequest{
		ClientName:              "m2m-worker",
		GrantTypes:              []string{"client_credentials"},
		TokenEndpointAuthMethod: "client_secret_basic",
		Scope:                   "mcp:tools mcp:resources",
	})
	require.NoError(t, err)
	require.NotEmpty(t, client.ClientSecret)

	// Wrong secret rejected with 401.
	badReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader("grant_type=client_credentials"))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.SetBasicAuth(client.ClientID, "wrong-secret")
	badRec := httptest.NewRecorder()
	srv.HandleToken(badRec, badReq)
	assert.Equal(t, http.StatusUnauthorized, badRec.Code)

	// Valid Basic Auth succeeds.
	okReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader("grant_type=client_credentials&scope=mcp:tools"))
	okReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	okReq.SetBasicAuth(client.ClientID, client.ClientSecret)
	okRec := httptest.NewRecorder()
	srv.HandleToken(okRec, okReq)
	require.Equal(t, http.StatusOK, okRec.Code)

	var tokResp TokenResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &tokResp))
	assert.NotEmpty(t, tokResp.AccessToken)
	assert.Empty(t, tokResp.RefreshToken)
	assert.Equal(t, "mcp:tools", tokResp.Scope)

	bearerReq := httptest.NewRequest(http.MethodPost, "/v1/mcp", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	claims, err := srv.ValidateBearerRequest(bearerReq)
	require.NoError(t, err)
	assert.Equal(t, "client:"+client.ClientID, claims.Subject)

	unauthRec := httptest.NewRecorder()
	srv.WriteUnauthorized(unauthRec, bearerReq, "", "")
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)
	assert.Contains(t, unauthRec.Header().Get("WWW-Authenticate"), `resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource"`)
}

func TestUpstreamAuthModesEndToEnd(t *testing.T) {
	// Mock OAuth2 M2M token server counting token fetches to verify caching.
	var tokenFetches atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.FormValue("grant_type") != "client_credentials" ||
			r.FormValue("client_id") != "svc-id" ||
			r.FormValue("client_secret") != "svc-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := tokenFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("m2m-tok-%d", n),
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()

	// SSRF protection blocks private token URL when AllowPrivateNetworks is false.
	_, err := NewUpstreamAuthProvider("m2m", UpstreamAuthConfig{
		Mode:         UpstreamAuthOAuth2ClientCredentials,
		TokenURL:     tokenSrv.URL,
		ClientID:     "svc-id",
		ClientSecret: "svc-secret",
	})
	assert.ErrorIs(t, err, ErrBlockedURL)

	// Upstream MCP echo server returning the Authorization header it received.
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: ToolCallResult{
					Content: []ContentItem{{Type: "text", Text: r.Header.Get("Authorization")}},
				},
			})
		}
	}))
	defer upstreamSrv.Close()

	gw, err := NewGateway([]ServerConfig{
		{
			Name:                 "m2m",
			URL:                  upstreamSrv.URL,
			Enabled:              true,
			AllowPrivateNetworks: true,
			Auth: &UpstreamAuthConfig{
				Mode:                 UpstreamAuthOAuth2ClientCredentials,
				TokenURL:             tokenSrv.URL,
				ClientID:             "svc-id",
				ClientSecret:         "svc-secret",
				Scopes:               []string{"tools.read"},
				AllowPrivateNetworks: true,
			},
		},
		{
			Name:                 "passthrough",
			URL:                  upstreamSrv.URL,
			Enabled:              true,
			AllowPrivateNetworks: true,
			Auth: &UpstreamAuthConfig{
				Mode: UpstreamAuthCallerPassthrough,
			},
		},
		{
			Name:                 "byok",
			URL:                  upstreamSrv.URL,
			Enabled:              true,
			AllowPrivateNetworks: true,
			Auth: &UpstreamAuthConfig{
				Mode: UpstreamAuthBYOK,
			},
		},
		{
			Name:                 "bearer",
			URL:                  upstreamSrv.URL,
			Enabled:              true,
			AllowPrivateNetworks: true,
			Auth: &UpstreamAuthConfig{
				Mode:  UpstreamAuthBearer,
				Token: "fixed-bearer-123",
			},
		},
	}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	ctx := context.Background()

	// 1. OAuth2 client_credentials fetches once and caches across repeated calls.
	res1, err := gw.CallTool(ctx, "m2m.echo", json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "Bearer m2m-tok-1", res1.Content[0].Text)

	res2, err := gw.CallTool(ctx, "m2m.echo", json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "Bearer m2m-tok-1", res2.Content[0].Text)
	assert.Equal(t, int32(1), tokenFetches.Load(), "M2M token must be cached")

	// 2. Bearer mode.
	bRes, err := gw.CallTool(ctx, "bearer.echo", json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "Bearer fixed-bearer-123", bRes.Content[0].Text)

	// 3. Caller passthrough fails closed when no Authorization header is present.
	_, err = gw.CallTool(ctx, "passthrough.echo", json.RawMessage(`{}`))
	assert.ErrorIs(t, err, ErrMissingUpstreamAuth)

	ptCtx := WithCallerHeaders(ctx, http.Header{"Authorization": []string{"Bearer caller-jwt-abc"}})
	ptRes, err := gw.CallTool(ptCtx, "passthrough.echo", json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "Bearer caller-jwt-abc", ptRes.Content[0].Text)

	// 4. BYOK header X-MCP-Server-Auth-{serverName} fails closed when missing, forwards when present.
	_, err = gw.CallTool(ctx, "byok.echo", json.RawMessage(`{}`))
	assert.ErrorIs(t, err, ErrMissingUpstreamAuth)

	byokCtx := WithCallerHeaders(ctx, http.Header{"X-MCP-Server-Auth-byok": []string{"user-ghp-secret"}})
	byokRes, err := gw.CallTool(byokCtx, "byok.echo", json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Equal(t, "Bearer user-ghp-secret", byokRes.Content[0].Text)

	// Verify HTTP handler automatically forwards BYOK header into upstream call.
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"byok.echo","arguments":{}}}`))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-MCP-Server-Auth-byok", "Basic dXNlcjpwYXNz")
	httpRec := httptest.NewRecorder()
	gw.HandleMCP(httpRec, httpReq)
	require.Equal(t, http.StatusOK, httpRec.Code)
	assert.Contains(t, httpRec.Body.String(), "Basic dXNlcjpwYXNz")
}
