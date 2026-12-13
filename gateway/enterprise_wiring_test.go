package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/store"
)

func TestGatewayBuilderEnterpriseRoutesAndCloneConfig(t *testing.T) {
	masterKey := "gw-master-" + t.Name()
	clientKey := "gw-client-" + t.Name()
	scimToken := "gw-scim-" + t.Name()

	cfg := &config.Config{
		MasterApiKey:      masterKey,
		OgemApiKey:        clientKey,
		EnableVirtualKeys: true,
		FileStorageDir:    t.TempDir(),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    ":memory:",
		},
		SCIM: &auth.SCIMConfig{
			Enabled:      true,
			StaticTokens: []string{scimToken},
		},
		MCPOAuth: &mcp.OAuthConfig{
			Enabled:          true,
			Issuer:           "http://gateway.local",
			SigningKeySecret: "gw-mcp-oauth-signing-" + t.Name(),
		},
	}

	svc, err := NewBuilder().
		WithConfig(cfg).
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = svc.Close(context.Background())
	})

	h := svc.Handler()

	// 1. SCIM v2 bypasses LLM data-plane auth and verifies its own SCIM Bearer token preserved through cloneConfig.
	scimReq := httptest.NewRequest(http.MethodGet, "/scim/v2/ServiceProviderConfig", nil)
	scimReq.Header.Set("Authorization", "Bearer "+scimToken)
	scimRec := httptest.NewRecorder()
	h.ServeHTTP(scimRec, scimReq)
	require.Equal(t, http.StatusOK, scimRec.Code, scimRec.Body.String())

	// 2. MCP OAuth 2.1 discovery endpoints mounted on rootMux.
	oaReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil)
	oaRec := httptest.NewRecorder()
	h.ServeHTTP(oaRec, oaReq)
	require.Equal(t, http.StatusOK, oaRec.Code, oaRec.Body.String())
	assert.Contains(t, oaRec.Body.String(), "http://gateway.local")

	// 3. A2A well-known catalog card mounted on rootMux.
	cardReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	cardRec := httptest.NewRecorder()
	h.ServeHTTP(cardRec, cardReq)
	require.Equal(t, http.StatusOK, cardRec.Code, cardRec.Body.String())

	// 4. Control-plane enterprise routes mounted under /admin/api/* with RBAC.
	for _, path := range []string{
		"/admin/api/secrets/status",
		"/admin/api/scim/tokens",
		"/admin/api/mcp/servers",
		"/admin/api/mcp/toolsets",
		"/admin/api/guardrails",
		"/admin/api/agents",
		"/admin/api/prompts",
		"/admin/api/evals",
		"/admin/api/vector_stores",
	} {
		unauthRec := httptest.NewRecorder()
		h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusUnauthorized, unauthRec.Code, "path %s must fail closed without auth", path)

		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+masterKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "path %s should succeed with master key: %s", path, rec.Body.String())
	}

	// 5. Data-plane specialized APIs mounted behind Ogem auth gate.
	vsReq := httptest.NewRequest(http.MethodPost, "/v1/vector_stores", strings.NewReader(`{"name":"gw-vs"}`))
	vsReq.Header.Set("Authorization", "Bearer "+clientKey)
	vsReq.Header.Set("Content-Type", "application/json")
	vsRec := httptest.NewRecorder()
	h.ServeHTTP(vsRec, vsReq)
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, vsRec.Code, vsRec.Body.String())
}
