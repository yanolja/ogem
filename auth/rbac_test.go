package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRBACPolicy_PermissionsMatrix(t *testing.T) {
	policy := NewDefaultRBACPolicy()

	// Platform admin has every permission.
	allPerms := []Permission{
		PermKeysRead, PermKeysWrite, PermOrgsRead, PermOrgsWrite,
		PermTeamsRead, PermTeamsWrite, PermUsersRead, PermUsersWrite,
		PermSpendRead, PermAuditRead, PermConfigReload, PermProvidersRead,
		PermOAuthManage, PermDiagnosticsRead, PermInference,
	}
	for _, perm := range allPerms {
		assert.True(t, policy.HasPermission(RBACPlatformAdmin, perm), "platform_admin must have %s", perm)
	}
	assert.Len(t, policy.PermissionsForRole(RBACPlatformAdmin), len(allPerms))

	// Org admin cannot reload config, manage global OAuth, or write orgs, but can manage teams/keys/users and read audit.
	assert.True(t, policy.HasPermission(RBACOrgAdmin, PermTeamsWrite))
	assert.True(t, policy.HasPermission(RBACOrgAdmin, PermKeysWrite))
	assert.True(t, policy.HasPermission(RBACOrgAdmin, PermAuditRead))
	assert.False(t, policy.HasPermission(RBACOrgAdmin, PermConfigReload))
	assert.False(t, policy.HasPermission(RBACOrgAdmin, PermOAuthManage))
	assert.False(t, policy.HasPermission(RBACOrgAdmin, PermOrgsWrite))

	// Team admin manages keys and reads team/spend, cannot write teams/users or read audit.
	assert.True(t, policy.HasPermission(RBACTeamAdmin, PermKeysWrite))
	assert.True(t, policy.HasPermission(RBACTeamAdmin, PermSpendRead))
	assert.False(t, policy.HasPermission(RBACTeamAdmin, PermTeamsWrite))
	assert.False(t, policy.HasPermission(RBACTeamAdmin, PermAuditRead))

	// Viewer is strictly read-only.
	assert.True(t, policy.HasPermission(RBACViewer, PermKeysRead))
	assert.True(t, policy.HasPermission(RBACViewer, PermSpendRead))
	assert.False(t, policy.HasPermission(RBACViewer, PermKeysWrite))
	assert.False(t, policy.HasPermission(RBACViewer, PermAuditRead))
	assert.False(t, policy.HasPermission(RBACViewer, PermConfigReload))

	// Service account can execute inference and read providers only.
	assert.True(t, policy.HasPermission(RBACServiceAccount, PermInference))
	assert.True(t, policy.HasPermission(RBACServiceAccount, PermProvidersRead))
	assert.False(t, policy.HasPermission(RBACServiceAccount, PermKeysWrite))
	assert.False(t, policy.HasPermission(RBACServiceAccount, PermAuditRead))

	// Unknown role and nil policy fail closed.
	assert.False(t, policy.HasPermission(RBACRole("superuser"), PermKeysRead))
	var nilPolicy *RBACPolicy
	assert.False(t, nilPolicy.HasPermission(RBACPlatformAdmin, PermKeysRead))
}

func TestRBACPolicy_MapOIDCGroupsToRole(t *testing.T) {
	policy := NewDefaultRBACPolicy()
	mapping := map[string]RBACRole{
		"ogem-admins": RBACPlatformAdmin,
		"org-owners":  RBACOrgAdmin,
		"team-leads":  RBACTeamAdmin,
		"bots":        RBACServiceAccount,
	}

	// Admin email override always grants platform_admin regardless of groups.
	assert.Equal(
		t,
		RBACPlatformAdmin,
		policy.MapOIDCGroupsToRole(nil, nil, "Root@Example.com", mapping, []string{"root@example.com"}),
	)

	// Highest privilege group wins (case-insensitive).
	assert.Equal(
		t,
		RBACOrgAdmin,
		policy.MapOIDCGroupsToRole([]string{"team-leads", "ORG-OWNERS"}, nil, "user@example.com", mapping, nil),
	)

	// Matches orgRoles too.
	assert.Equal(
		t,
		RBACTeamAdmin,
		policy.MapOIDCGroupsToRole(nil, []string{"team-leads"}, "user@example.com", mapping, nil),
	)

	// Unmapped groups default to least-privilege viewer.
	assert.Equal(
		t,
		RBACViewer,
		policy.MapOIDCGroupsToRole([]string{"platform_admin", "engineering"}, nil, "dev@example.com", mapping, nil),
	)
	assert.Equal(
		t,
		RBACViewer,
		policy.MapOIDCGroupsToRole([]string{"ogem-admins"}, nil, "dev@example.com", nil, nil),
	)
}

func TestRBACMiddlewareAndContextDerivation(t *testing.T) {
	policy := NewDefaultRBACPolicy()
	handler := policy.RequirePermission(PermKeysWrite)(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// 1. Unauthenticated -> 401 Unauthorized.
	req := httptest.NewRequest(http.MethodPost, "/admin/keys", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 2. Viewer -> 403 Forbidden.
	viewerCtx := WithRBACPrincipal(context.Background(), &RBACPrincipal{
		Subject: "user-1",
		Role:    RBACViewer,
	})
	rec = httptest.NewRecorder()
	handler(rec, req.WithContext(viewerCtx))
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. TeamAdmin -> 200 OK.
	teamCtx := WithRBACPrincipal(context.Background(), &RBACPrincipal{
		Subject: "user-2",
		Role:    RBACTeamAdmin,
	})
	rec = httptest.NewRecorder()
	handler(rec, req.WithContext(teamCtx))
	assert.Equal(t, http.StatusOK, rec.Code)

	// 4. Master Gate Identity ALWAYS resolves to platform_admin and passes RequirePermission(PermConfigReload).
	reloadHandler := RequirePermission(PermConfigReload)(func(w http.ResponseWriter, r *http.Request) {
		p, ok := RBACPrincipalFromContext(r.Context())
		require.True(t, ok)
		assert.Equal(t, RBACPlatformAdmin, p.Role)
		assert.True(t, p.IsMaster)
		w.WriteHeader(http.StatusNoContent)
	})
	masterReq := httptest.NewRequest(http.MethodPost, "/admin/reload", nil).WithContext(WithIdentity(context.Background(), MasterIdentity()))
	rec = httptest.NewRecorder()
	reloadHandler(rec, masterReq)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// 5. OIDC VirtualKey Identity carries mapped rbac_role.
	oidcID := VirtualKeyIdentity(&VirtualKey{
		ID:       "oidc:org1:abc123",
		Name:     "Alice",
		OrgID:    "org1",
		IsActive: true,
		Metadata: map[string]string{
			"auth_method": "oidc",
			"rbac_role":   string(RBACOrgAdmin),
			"user_email":  "alice@example.com",
			"user_groups": "engineering,org-owners",
		},
	})
	principal := PrincipalFromIdentity(oidcID)
	require.NotNil(t, principal)
	assert.Equal(t, RBACOrgAdmin, principal.Role)
	assert.Equal(t, "org1", principal.OrgID)
	assert.Equal(t, []string{"engineering", "org-owners"}, principal.Groups)
}
