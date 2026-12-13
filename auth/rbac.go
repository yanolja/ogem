package auth

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

// RBACRole identifies a granular authorization role for admin, portal, and API principals.
type RBACRole string

const (
	RBACPlatformAdmin  RBACRole = "platform_admin"
	RBACOrgAdmin       RBACRole = "org_admin"
	RBACTeamAdmin      RBACRole = "team_admin"
	RBACViewer         RBACRole = "viewer"
	RBACServiceAccount RBACRole = "service_account"
)

// Permission identifies a typed authorization capability.
type Permission string

const (
	PermKeysRead        Permission = "keys:read"
	PermKeysWrite       Permission = "keys:write"
	PermOrgsRead        Permission = "orgs:read"
	PermOrgsWrite       Permission = "orgs:write"
	PermTeamsRead       Permission = "teams:read"
	PermTeamsWrite      Permission = "teams:write"
	PermUsersRead       Permission = "users:read"
	PermUsersWrite      Permission = "users:write"
	PermSpendRead       Permission = "spend:read"
	PermAuditRead       Permission = "audit:read"
	PermConfigReload    Permission = "config:reload"
	PermProvidersRead   Permission = "providers:read"
	PermOAuthManage     Permission = "oauth:manage"
	PermDiagnosticsRead Permission = "diagnostics:read"
	PermInference       Permission = "inference:execute"
)

// IsValidRBACRole reports whether r is one of the defined RBACRole values.
func IsValidRBACRole(r RBACRole) bool {
	switch r {
	case RBACPlatformAdmin, RBACOrgAdmin, RBACTeamAdmin, RBACViewer, RBACServiceAccount:
		return true
	default:
		return false
	}
}

// ParseRBACRole normalizes raw into a valid RBACRole. Returns ("", false) for unknown values.
func ParseRBACRole(raw string) (RBACRole, bool) {
	r := RBACRole(strings.ToLower(strings.TrimSpace(raw)))
	if IsValidRBACRole(r) {
		return r, true
	}
	return "", false
}

func rbacRoleRank(r RBACRole) int {
	switch r {
	case RBACPlatformAdmin:
		return 50
	case RBACOrgAdmin:
		return 40
	case RBACTeamAdmin:
		return 30
	case RBACServiceAccount:
		return 20
	case RBACViewer:
		return 10
	default:
		return 0
	}
}

// RBACPrincipal represents the authenticated caller's RBAC identity and scope.
type RBACPrincipal struct {
	Subject  string   `json:"subject"`
	Email    string   `json:"email,omitempty"`
	Name     string   `json:"name,omitempty"`
	Role     RBACRole `json:"role"`
	OrgID    string   `json:"org_id,omitempty"`
	TeamID   string   `json:"team_id,omitempty"`
	Groups   []string `json:"groups,omitempty"`
	IsMaster bool     `json:"is_master,omitempty"`
}

func cloneRBACPrincipal(p *RBACPrincipal) *RBACPrincipal {
	if p == nil {
		return nil
	}
	cp := *p
	if p.Groups != nil {
		cp.Groups = make([]string, len(p.Groups))
		copy(cp.Groups, p.Groups)
	}
	return &cp
}

type rbacPrincipalContextKey struct{}

// WithRBACPrincipal attaches a deep copy of principal to ctx using an unexported typed key.
func WithRBACPrincipal(ctx context.Context, principal *RBACPrincipal) context.Context {
	if principal == nil {
		return ctx
	}
	return context.WithValue(ctx, rbacPrincipalContextKey{}, cloneRBACPrincipal(principal))
}

// RBACPrincipalFromContext extracts the verified RBACPrincipal from ctx.
// If no explicit RBACPrincipal was attached, it falls back to deriving one from IdentityFromContext(ctx).
func RBACPrincipalFromContext(ctx context.Context) (*RBACPrincipal, bool) {
	if ctx == nil {
		return nil, false
	}
	if p, ok := ctx.Value(rbacPrincipalContextKey{}).(*RBACPrincipal); ok && p != nil {
		return cloneRBACPrincipal(p), true
	}
	if derived := PrincipalFromIdentity(IdentityFromContext(ctx)); derived != nil {
		return derived, true
	}
	return nil, false
}

// PrincipalFromIdentity converts an authenticated Gate Identity into an RBACPrincipal.
// Master key identities ALWAYS receive RBACPlatformAdmin.
func PrincipalFromIdentity(id Identity) *RBACPrincipal {
	switch id.Role() {
	case RoleMaster:
		return &RBACPrincipal{
			Subject:  "master",
			Name:     "master",
			Role:     RBACPlatformAdmin,
			IsMaster: true,
		}
	case RoleVirtualKey:
		vk, ok := id.VirtualKey()
		if !ok || vk == nil {
			return nil
		}
		role := RBACServiceAccount
		var email, orgID string
		var groups []string
		if vk.OrgID != "" {
			orgID = vk.OrgID
		}
		if vk.Metadata != nil {
			if e := strings.TrimSpace(vk.Metadata["user_email"]); e != "" {
				email = e
			}
			if o := strings.TrimSpace(vk.Metadata["org_id"]); o != "" && orgID == "" {
				orgID = o
			}
			if g := strings.TrimSpace(vk.Metadata["user_groups"]); g != "" {
				for _, part := range strings.Split(g, ",") {
					if trimmed := strings.TrimSpace(part); trimmed != "" {
						groups = append(groups, trimmed)
					}
				}
			}
			if rawRole := strings.TrimSpace(vk.Metadata["rbac_role"]); rawRole != "" {
				if parsed, valid := ParseRBACRole(rawRole); valid {
					role = parsed
				} else if vk.Metadata["auth_method"] == "oidc" || vk.Metadata["auth_method"] == "saml" {
					role = RBACViewer
				}
			} else if vk.Metadata["auth_method"] == "oidc" || vk.Metadata["auth_method"] == "saml" {
				// Least privilege default for SSO sessions without an explicit role.
				role = RBACViewer
			}
		}
		return &RBACPrincipal{
			Subject: vk.ID,
			Email:   email,
			Name:    vk.Name,
			Role:    role,
			OrgID:   orgID,
			TeamID:  vk.TeamID,
			Groups:  groups,
		}
	default:
		return nil
	}
}

// RBACPolicy evaluates role-based permissions and OIDC group-to-role mappings.
type RBACPolicy struct {
	rolePerms map[RBACRole]map[Permission]struct{}
}

// NewDefaultRBACPolicy returns the standard OGEM least-privilege RBAC policy matrix.
func NewDefaultRBACPolicy() *RBACPolicy {
	allPerms := []Permission{
		PermKeysRead,
		PermKeysWrite,
		PermOrgsRead,
		PermOrgsWrite,
		PermTeamsRead,
		PermTeamsWrite,
		PermUsersRead,
		PermUsersWrite,
		PermSpendRead,
		PermAuditRead,
		PermConfigReload,
		PermProvidersRead,
		PermOAuthManage,
		PermDiagnosticsRead,
		PermInference,
	}

	makeSet := func(perms ...Permission) map[Permission]struct{} {
		m := make(map[Permission]struct{}, len(perms))
		for _, perm := range perms {
			m[perm] = struct{}{}
		}
		return m
	}

	return &RBACPolicy{
		rolePerms: map[RBACRole]map[Permission]struct{}{
			RBACPlatformAdmin: makeSet(allPerms...),
			RBACOrgAdmin: makeSet(
				PermKeysRead,
				PermKeysWrite,
				PermOrgsRead,
				PermTeamsRead,
				PermTeamsWrite,
				PermUsersRead,
				PermUsersWrite,
				PermSpendRead,
				PermAuditRead,
				PermProvidersRead,
				PermDiagnosticsRead,
				PermInference,
			),
			RBACTeamAdmin: makeSet(
				PermKeysRead,
				PermKeysWrite,
				PermTeamsRead,
				PermUsersRead,
				PermSpendRead,
				PermProvidersRead,
				PermInference,
			),
			RBACViewer: makeSet(
				PermKeysRead,
				PermOrgsRead,
				PermTeamsRead,
				PermUsersRead,
				PermSpendRead,
				PermProvidersRead,
				PermDiagnosticsRead,
			),
			RBACServiceAccount: makeSet(
				PermInference,
				PermProvidersRead,
			),
		},
	}
}

// HasPermission reports whether role is granted perm. Fails closed for unknown roles or nil policy.
func (p *RBACPolicy) HasPermission(role RBACRole, perm Permission) bool {
	if p == nil || perm == "" {
		return false
	}
	perms, ok := p.rolePerms[role]
	if !ok {
		return false
	}
	_, allowed := perms[perm]
	return allowed
}

// PermissionsForRole returns a sorted copy of all permissions granted to role.
func (p *RBACPolicy) PermissionsForRole(role RBACRole) []Permission {
	if p == nil {
		return nil
	}
	perms, ok := p.rolePerms[role]
	if !ok {
		return nil
	}
	out := make([]Permission, 0, len(perms))
	for perm := range perms {
		out = append(out, perm)
	}
	slices.Sort(out)
	return out
}

// MapOIDCGroupsToRole resolves an OIDC user's effective RBACRole from their verified
// groups, orgRoles, and email using explicit mapping and adminEmails allowlist.
// Always fails safe to least-privilege RBACViewer when no rule matches.
func (p *RBACPolicy) MapOIDCGroupsToRole(
	groups []string,
	orgRoles []string,
	email string,
	mapping map[string]RBACRole,
	adminEmails []string,
) RBACRole {
	normalizedEmail := strings.ToLower(strings.TrimSpace(email))
	if normalizedEmail != "" {
		for _, adminEmail := range adminEmails {
			if strings.ToLower(strings.TrimSpace(adminEmail)) == normalizedEmail {
				return RBACPlatformAdmin
			}
		}
	}

	if len(mapping) == 0 {
		return RBACViewer
	}

	// Build normalized lookup so case differences in IdP group names do not cause unexpected misses.
	normalizedMap := make(map[string]RBACRole, len(mapping))
	for k, v := range mapping {
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "" && IsValidRBACRole(v) {
			normalizedMap[key] = v
		}
	}

	best := RBACRole("")
	consider := func(candidate string) {
		key := strings.ToLower(strings.TrimSpace(candidate))
		if key == "" {
			return
		}
		role, ok := normalizedMap[key]
		if !ok {
			return
		}
		if rbacRoleRank(role) > rbacRoleRank(best) {
			best = role
		}
	}

	for _, g := range groups {
		consider(g)
	}
	for _, r := range orgRoles {
		consider(r)
	}

	if best == "" {
		return RBACViewer
	}
	return best
}

// PermissionGuard returns an auth.Guard enforcing perm against the request's RBACPrincipal
// (or derived Gate Identity). Returns DecisionUnauthorized when unauthenticated and
// DecisionForbidden when authenticated without perm.
func (p *RBACPolicy) PermissionGuard(perm Permission) Guard {
	policy := p
	if policy == nil {
		policy = NewDefaultRBACPolicy()
	}
	return GuardFunc(func(r *http.Request) Decision {
		if r == nil {
			return DecisionUnauthorized
		}
		principal, ok := RBACPrincipalFromContext(r.Context())
		if !ok || principal == nil {
			return DecisionUnauthorized
		}
		if principal.IsMaster {
			return DecisionAllow
		}
		if policy.HasPermission(principal.Role, perm) {
			return DecisionAllow
		}
		return DecisionForbidden
	})
}

// RequirePermission wraps next with permission enforcement under policy.
func (p *RBACPolicy) RequirePermission(perm Permission) func(http.HandlerFunc) http.HandlerFunc {
	guard := p.PermissionGuard(perm)
	return func(next http.HandlerFunc) http.HandlerFunc {
		return Protect(guard, next)
	}
}

// RequirePermission enforces perm using the default RBAC policy.
func RequirePermission(perm Permission) func(http.HandlerFunc) http.HandlerFunc {
	return NewDefaultRBACPolicy().RequirePermission(perm)
}
