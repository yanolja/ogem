package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/oauthpool"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
)

func newTestControlPlaneProxy(t *testing.T, mutator func(cfg *config.Config)) (*ModelProxy, *http.ServeMux) {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(16 << 20)
	dbPath := filepath.Join(t.TempDir(), "ogem.db")
	// #nosec G101 -- synthetic test-only keys
	cfg := &config.Config{
		OgemApiKey:        "sk-ogem-api-test",
		MasterApiKey:      "sk-ogem-master-test",
		EnableVirtualKeys: true,
		EnableTenancyAPI:  true,
		FileStorageDir:    t.TempDir(),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    dbPath,
		},
	}
	if mutator != nil {
		mutator(cfg)
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	m := http.NewServeMux()
	proxy.RegisterAdminRoutes(m)
	proxy.RegisterControlPlaneRoutes(m)
	m.HandleFunc("/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			proxy.HandleListKeys(w, r)
		case http.MethodPost:
			proxy.HandleCreateKey(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	m.HandleFunc("/v1/keys/", proxy.HandleKeysSubpath)
	m.HandleFunc("/auth/me", proxy.HandleAuthMe)
	m.HandleFunc("/v1/activity", proxy.HandleAuthentication(proxy.HandleGetActivity))
	return proxy, m
}

func doJSONRequest(t *testing.T, h http.Handler, method, path, bearer string, body any, extraHeaders map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Host = "gw.example.com"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestControlPlane_VirtualKeyFullLifecycleAndSQLPersistence(t *testing.T) {
	proxy, m := newTestControlPlaneProxy(t, nil)
	require.NotNil(t, proxy.SQLStore())

	// 1. OgemApiKey (non-master) MUST be rejected with 403 on control-plane routes.
	rec := doJSONRequest(t, m, http.MethodGet, "/v1/keys", "sk-ogem-api-test", nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 2. Unauthenticated MUST be rejected with 401.
	rec = doJSONRequest(t, m, http.MethodGet, "/v1/keys", "", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 3. Create parent Org + Team, then create virtual key via POST /admin/api/keys
	require.NoError(t, proxy.SQLStore().CreateOrganization(context.Background(), &store.Organization{
		ID:   "org-1",
		Name: "Org One",
		Slug: "org-one",
	}))
	require.NoError(t, proxy.SQLStore().CreateTeam(context.Background(), &store.Team{
		ID:    "team-1",
		OrgID: "org-1",
		Name:  "Team One",
	}))
	budget := 25.0
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/keys", "sk-ogem-master-test", map[string]any{
		"name":        "prod-service",
		"description": "Production inference key",
		"org_id":      "org-1",
		"team_id":     "team-1",
		"budget":      budget,
		"models":      []string{"gpt-4o"},
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.NotEmpty(t, created.ID)
	assert.NotEmpty(t, created.Key)
	assert.Equal(t, "org-1", created.OrgID)
	assert.Equal(t, "team-1", created.TeamID)
	origSecret := created.Key

	// 4. List keys via GET /admin/api/keys (masked, includes virtual_key superset field)
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/keys?org_id=org-1", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var listed []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed, 1)
	assert.Equal(t, created.ID, listed[0]["id"])
	assert.NotEqual(t, origSecret, listed[0]["key"])
	assert.Equal(t, listed[0]["key"], listed[0]["virtual_key"])

	// 5. Standard virtual key (RBACServiceAccount) is forbidden from listing/creating keys,
	//    but CAN self-inspect GET /v1/keys/{own_id}.
	rec = doJSONRequest(t, m, http.MethodGet, "/v1/keys", origSecret, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doJSONRequest(t, m, http.MethodGet, "/v1/keys/"+created.ID, origSecret, nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	// 6. Update key via PATCH /v1/keys/{id}
	rec = doJSONRequest(t, m, http.MethodPatch, "/v1/keys/"+created.ID, "sk-ogem-master-test", map[string]any{
		"name": "prod-service-renamed",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var updated auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, "prod-service-renamed", updated.Name)

	// 7. Block and Unblock key
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/keys/"+created.ID+"/block", "sk-ogem-master-test", map[string]any{
		"reason": "suspected leak",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var blocked auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &blocked))
	assert.True(t, blocked.Blocked)
	assert.Equal(t, "suspected leak", blocked.BlockedReason)

	_, valErr := proxy.AuthManager().ValidateKey(context.Background(), origSecret, "gpt-4o")
	assert.Error(t, valErr)

	rec = doJSONRequest(t, m, http.MethodPost, "/v1/keys/"+created.ID+"/unblock", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var unblocked auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unblocked))
	assert.False(t, unblocked.Blocked)

	// 8. Record spend and reset budget
	require.NoError(t, proxy.AuthManager().UpdateUsage(context.Background(), origSecret, 1000, 12.50))
	rec = doJSONRequest(t, m, http.MethodPost, "/v1/keys/"+created.ID+"/reset-budget", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resetResp auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resetResp))
	require.NotNil(t, resetResp.UsageStats)
	assert.InDelta(t, 0.0, resetResp.UsageStats.TotalCost, 1e-9)

	// 9. Rotate key with 1h grace period — both new and old secrets validate during grace window!
	rec = doJSONRequest(t, m, http.MethodPost, "/v1/keys/"+created.ID+"/rotate", "sk-ogem-master-test", map[string]any{
		"grace_period_seconds": 3600,
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rotated auth.KeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rotated))
	assert.NotEmpty(t, rotated.Key)
	assert.NotEqual(t, origSecret, rotated.Key)

	vkNew, err := proxy.AuthManager().ValidateKey(context.Background(), rotated.Key, "gpt-4o")
	require.NoError(t, err)
	assert.Equal(t, created.ID, vkNew.ID)
	vkOld, err := proxy.AuthManager().ValidateKey(context.Background(), origSecret, "gpt-4o")
	require.NoError(t, err)
	assert.Equal(t, created.ID, vkOld.ID)

	// 10. Delete key -> 204, subsequent GET -> 404
	rec = doJSONRequest(t, m, http.MethodDelete, "/admin/api/keys/"+created.ID, "sk-ogem-master-test", nil, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	rec = doJSONRequest(t, m, http.MethodGet, "/v1/keys/"+created.ID, "sk-ogem-master-test", nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestControlPlane_OrgsTeamsUsersAndAuditChain(t *testing.T) {
	proxy, m := newTestControlPlaneProxy(t, nil)

	// Create Org
	rec := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "sk-ogem-master-test", map[string]any{
		"name":       "Acme Corp",
		"slug":       "acme",
		"budget_usd": 500.0,
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var org store.Organization
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &org))
	assert.Equal(t, "acme", org.Slug)

	// List & Update Org
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var orgList orgListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &orgList))
	assert.True(t, orgList.Durable)
	assert.Equal(t, int64(1), orgList.Total)

	rec = doJSONRequest(t, m, http.MethodPatch, "/admin/api/orgs/"+org.ID, "sk-ogem-master-test", map[string]any{
		"description": "Enterprise AI platform",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Create, Get, Update, List Team
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/teams", "sk-ogem-master-test", map[string]any{
		"org_id":     org.ID,
		"name":       "Core ML",
		"budget_usd": 100.0,
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var team store.Team
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &team))
	assert.Equal(t, org.ID, team.OrgID)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/teams?org_id="+org.ID, "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var teamList teamListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &teamList))
	assert.Equal(t, int64(1), teamList.Total)

	rec = doJSONRequest(t, m, http.MethodPut, "/admin/api/teams/"+team.ID, "sk-ogem-master-test", map[string]any{
		"description": "Updated team",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Create, Get, Update, List User
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/users", "sk-ogem-master-test", map[string]any{
		"org_id":  org.ID,
		"team_id": team.ID,
		"email":   "alice@acme.example",
		"name":    "Alice",
		"role":    "team_admin",
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var user store.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &user))
	assert.Equal(t, "alice@acme.example", user.Email)

	rec = doJSONRequest(t, m, http.MethodPatch, "/admin/api/users/"+user.ID, "sk-ogem-master-test", map[string]any{
		"role": "org_admin",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var updatedUser store.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updatedUser))
	assert.Equal(t, "org_admin", updatedUser.Role)

	// Wait briefly for async audit events to flush into SQL audit_logs, then query & verify hash chain!
	require.Eventually(t, func() bool {
		logs, total, err := proxy.SQLStore().QueryAuditLogs(context.Background(), store.AuditFilter{Limit: 20})
		return err == nil && total >= 5 && len(logs) >= 5
	}, 3*time.Second, 25*time.Millisecond)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/audit/logs?limit=20", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var auditResp auditLogsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &auditResp))
	assert.True(t, auditResp.Durable)
	assert.GreaterOrEqual(t, auditResp.Total, int64(5))

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/audit/verify", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var verifyResp auditVerifyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verifyResp))
	assert.True(t, verifyResp.Durable)
	assert.True(t, verifyResp.Valid)
	assert.GreaterOrEqual(t, verifyResp.EntriesChecked, int64(5))

	// Delete User, Team, Org
	assert.Equal(t, http.StatusNoContent, doJSONRequest(t, m, http.MethodDelete, "/admin/api/users/"+user.ID, "sk-ogem-master-test", nil, nil).Code)
	assert.Equal(t, http.StatusNoContent, doJSONRequest(t, m, http.MethodDelete, "/admin/api/teams/"+team.ID, "sk-ogem-master-test", nil, nil).Code)
	assert.Equal(t, http.StatusNoContent, doJSONRequest(t, m, http.MethodDelete, "/admin/api/orgs/"+org.ID, "sk-ogem-master-test", nil, nil).Code)
}

func TestControlPlane_RBAC_OIDCCookieCSRF_AndAuthMe(t *testing.T) {
	proxy, m := newTestControlPlaneProxy(t, func(cfg *config.Config) {
		// #nosec G101 -- synthetic OIDC test config
		cfg.OIDC = &config.OIDCConfig{
			Enabled:       true,
			Issuer:        "https://idp.example.com",
			ClientID:      "ogem-web",
			ClientSecret:  "secret-123",
			RedirectURL:   "https://gw.example.com/auth/callback",
			SessionSecret: "session-hmac-secret-at-least-32-bytes-long",
			GroupRoleMapping: map[string]string{
				"Platform Admins": "platform_admin",
				"Viewers":         "viewer",
			},
			AdminEmails: []string{"root@example.com"},
		}
	})

	oidcAuth := proxy.getOIDCAuthenticator()
	require.NotNil(t, oidcAuth)

	adminCookie, err := oidcAuth.MintSessionCookie(&auth.OIDCUser{
		Subject: "sub-admin",
		Email:   "root@example.com",
		Name:    "Root Admin",
		OrgID:   "org-root",
		Groups:  []string{"Platform Admins"},
		Role:    string(auth.RBACPlatformAdmin),
	})
	require.NoError(t, err)

	viewerCookie, err := oidcAuth.MintSessionCookie(&auth.OIDCUser{
		Subject: "sub-viewer",
		Email:   "viewer@example.com",
		Name:    "Read Only",
		OrgID:   "org-root",
		Groups:  []string{"Viewers"},
		Role:    string(auth.RBACViewer),
	})
	require.NoError(t, err)

	// 1. GET /auth/me with Master key -> role: platform_admin + permissions
	rec := doJSONRequest(t, m, http.MethodGet, "/auth/me", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var meMaster authMeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meMaster))
	assert.True(t, meMaster.Authenticated)
	assert.Equal(t, "platform_admin", meMaster.Role)
	assert.Contains(t, meMaster.Permissions, string(auth.PermOrgsWrite))
	assert.Contains(t, meMaster.Permissions, string(auth.PermOAuthManage))

	// 2. GET /auth/me with OIDC viewer cookie -> role: viewer, backwards-compat user.role: virtual_key
	rec = doJSONRequest(t, m, http.MethodGet, "/auth/me", "", nil, nil, viewerCookie)
	require.Equal(t, http.StatusOK, rec.Code)
	var meViewer authMeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meViewer))
	assert.True(t, meViewer.Authenticated)
	assert.Equal(t, "viewer", meViewer.Role)
	assert.Contains(t, meViewer.Permissions, string(auth.PermOrgsRead))
	assert.NotContains(t, meViewer.Permissions, string(auth.PermOrgsWrite))
	require.NotNil(t, meViewer.User)
	assert.Equal(t, "virtual_key", meViewer.User.Role)
	assert.Equal(t, "viewer", meViewer.User.RBACRole)

	// 3. Viewer cookie CAN read orgs, CANNOT create orgs
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs", "", nil, nil, viewerCookie)
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "", map[string]any{"name": "Denied"}, map[string]string{
		"Origin": "https://gw.example.com",
	}, viewerCookie)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4. Admin OIDC cookie mutating request WITHOUT CSRF header MUST be rejected (403)
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "", map[string]any{"name": "NoCSRF"}, nil, adminCookie)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 5. Admin OIDC cookie mutating request WITH cross-origin Origin MUST be rejected (403)
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "", map[string]any{"name": "EvilOrigin"}, map[string]string{
		"Origin":           "https://evil.example.com",
		"X-Requested-With": "XMLHttpRequest",
	}, adminCookie)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 6. Admin OIDC cookie mutating request WITH same-origin Origin succeeds (201)
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "", map[string]any{"name": "AllowedOrigin"}, map[string]string{
		"Origin": "https://gw.example.com",
	}, adminCookie)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// 7. Admin OIDC cookie mutating request WITH X-Requested-With (no cross-origin Origin) succeeds (201)
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", "", map[string]any{"name": "AllowedXRW"}, map[string]string{
		"X-Requested-With": "XMLHttpRequest",
	}, adminCookie)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

func TestControlPlane_SpendDiagnosticsPricingCooldownsPayloadAndOAuth(t *testing.T) {
	// Fake remote pricing server
	pricingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1-test"`)
		_, _ = w.Write([]byte(`{
			"gpt-4o": {
				"litellm_provider": "openai",
				"input_cost_per_token": 0.0000025,
				"output_cost_per_token": 0.00001
			},
			"claude-sonnet-4-6": {
				"litellm_provider": "anthropic",
				"input_cost_per_token": 0.000003,
				"output_cost_per_token": 0.000015
			}
		}`))
	}))
	defer pricingSrv.Close()

	spoolDir := t.TempDir()
	proxy, m := newTestControlPlaneProxy(t, func(cfg *config.Config) {
		cfg.Diagnostics = &diagnostics.SpoolConfig{
			Enabled:    true,
			Dir:        spoolDir,
			MaxEntries: 50,
		}
		cfg.RemotePricing = &cost.RemoteSyncConfig{
			Enabled:              true,
			URL:                  pricingSrv.URL,
			Interval:             time.Hour,
			MinModels:            1,
			AllowPrivateNetworks: true,
		}
		cfg.PayloadRules = &payload.RulesConfig{
			Default: []payload.Rule{
				{
					Name:   "default-store-false",
					Models: []string{"gpt-*"},
					Params: map[string]any{"store": false},
				},
			},
		}
	})

	// 1. Async SpendLog writer + /admin/api/spend/logs + /admin/api/spend/aggregate + /v1/activity
	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	proxy.recordInferenceOutcome(masterCtx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:     "openai",
		Region:       "openai",
		Model:        "gpt-4o",
		ResponseID:   "resp_spend_1",
		InputTokens:  100,
		OutputTokens: 50,
		TotalTokens:  150,
		CostUSD:      0.0125,
		TotalLatency: 45 * time.Millisecond,
	}, "")

	require.Eventually(t, func() bool {
		logs, total, err := proxy.SQLStore().QuerySpendLogs(context.Background(), store.SpendFilter{Limit: 10})
		return err == nil && total == 1 && len(logs) == 1
	}, 3*time.Second, 20*time.Millisecond)

	rec := doJSONRequest(t, m, http.MethodGet, "/admin/api/spend/logs?provider=openai", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var spendLogs spendLogsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spendLogs))
	assert.True(t, spendLogs.Durable)
	require.Len(t, spendLogs.Data, 1)
	assert.Equal(t, "gpt-4o", spendLogs.Data[0].Model)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/spend/aggregate?group_by=provider", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var aggResp spendAggregateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &aggResp))
	assert.True(t, aggResp.Durable)
	assert.Equal(t, int64(1), aggResp.TotalRequests)
	assert.InDelta(t, 0.0125, aggResp.TotalCostUSD, 1e-6)
	require.Len(t, aggResp.Buckets, 1)
	assert.Equal(t, "openai", aggResp.Buckets[0].GroupKey)

	// /v1/activity merges SQL + ring without double counting resp_spend_1
	rec = doJSONRequest(t, m, http.MethodGet, "/v1/activity", "sk-ogem-api-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var actResp ActivityResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &actResp))
	assert.Equal(t, int64(1), actResp.Summary.TotalRequests)

	// 2. Diagnostics Wire Spool
	require.NoError(t, proxy.RequestSpool().RecordError(&diagnostics.WireRecord{
		RequestID:  "req_err_42",
		Method:     http.MethodPost,
		Path:       "/v1/chat/completions",
		Provider:   "openai",
		Model:      "gpt-4o",
		StatusCode: http.StatusBadGateway,
		Error:      "upstream bad gateway",
	}))
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/diagnostics/spool", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var spoolList diagnosticsSpoolListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spoolList))
	assert.True(t, spoolList.Enabled)
	require.Len(t, spoolList.Data, 1)
	assert.Equal(t, "req_err_42", spoolList.Data[0].RequestID)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/diagnostics/spool/req_err_42", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var wireRec diagnostics.WireRecord
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wireRec))
	assert.Equal(t, http.StatusBadGateway, wireRec.StatusCode)

	assert.Equal(t, http.StatusNoContent, doJSONRequest(t, m, http.MethodDelete, "/admin/api/diagnostics/spool/req_err_42", "sk-ogem-master-test", nil, nil).Code)

	// 3. Remote Pricing Sync
	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/pricing/sync", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pStatus cost.RemoteSyncStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pStatus))
	assert.True(t, pStatus.Enabled)
	assert.Equal(t, 2, pStatus.ModelCount)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/pricing/status", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// 4. Routing Cooldowns
	proxy.CooldownTracker().RecordModelFailure(context.Background(), "anthropic", "claude", "claude-opus-4-6", 30*time.Second, "rate_limit")
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/routing/cooldowns", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var cdResp routingCooldownsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cdResp))
	assert.Equal(t, 1, cdResp.Count)

	rec = doJSONRequest(t, m, http.MethodPost, "/admin/api/routing/cooldowns/clear", "sk-ogem-master-test", map[string]any{}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, proxy.CooldownTracker().Snapshot())

	// 5. Payload Rules
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/payload-rules", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var prResp payloadRulesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prResp))
	assert.True(t, prResp.Enabled)
	assert.Equal(t, 1, prResp.RuleCount)

	// 6. Consumer OAuth Pool disabled status returns {"enabled": false, "accounts": 0}
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/oauth-pool/status", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var oauthDisabled map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &oauthDisabled))
	assert.Equal(t, false, oauthDisabled["enabled"])
	assert.Equal(t, float64(0), oauthDisabled["accounts"])

	rec = doJSONRequest(t, m, http.MethodGet, "/v1/oauth-pool/status", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestControlPlane_SpendInMemoryFallbackAndEnabledOAuthPool(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	// #nosec G101 -- synthetic test-only key
	cfg := &config.Config{
		MasterApiKey:   "sk-ogem-master-test",
		FileStorageDir: t.TempDir(),
		OAuthPool: &oauthpool.Config{
			Enabled:  true,
			StoreDir: t.TempDir(),
		},
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	m := http.NewServeMux()
	proxy.RegisterControlPlaneRoutes(m)

	// No DB configured -> spend logs & aggregate gracefully fall back to in-memory with durable=false
	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	proxy.recordInferenceOutcome(masterCtx, "/v1/chat/completions", http.MethodPost, http.StatusOK, executionMeta{
		Provider:    "claude",
		Model:       "claude-sonnet-4-6",
		TotalTokens: 200,
		CostUSD:     0.005,
	}, "")

	rec := doJSONRequest(t, m, http.MethodGet, "/admin/api/spend/logs", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var logsResp spendLogsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &logsResp))
	assert.False(t, logsResp.Durable)
	assert.Len(t, logsResp.Data, 1)

	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/spend/aggregate?group_by=model", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var aggResp spendAggregateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &aggResp))
	assert.False(t, aggResp.Durable)
	assert.Equal(t, int64(1), aggResp.TotalRequests)
	require.Len(t, aggResp.Buckets, 1)
	assert.Equal(t, "claude-sonnet-4-6", aggResp.Buckets[0].GroupKey)

	// Enabled OAuth Pool delegates cleanly to oauthpool.NewHandler
	require.NotNil(t, proxy.OAuthPool())
	rec = doJSONRequest(t, m, http.MethodGet, "/admin/api/oauth-pool/status", "sk-ogem-master-test", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var statusResp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &statusResp))
	assert.Equal(t, true, statusResp["enabled"])
}
