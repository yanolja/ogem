package server

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/oauthpool"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
)

const (
	defaultControlPlanePageLimit = 50
	maxControlPlanePageLimit     = 500
)

func setControlPlaneSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func parseControlPlanePagination(r *http.Request) (limit, offset int, ok bool) {
	limit = defaultControlPlanePageLimit
	offset = 0
	q := r.URL.Query()
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return 0, 0, false
		}
		if v > maxControlPlanePageLimit {
			v = maxControlPlanePageLimit
		}
		limit = v
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return 0, 0, false
		}
		offset = v
	}
	return limit, offset, true
}

func parseOptionalRFC3339(raw string) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		// Also accept date-only YYYY-MM-DD convenience values from backoffice UI date pickers.
		if t2, err2 := time.Parse("2006-01-02", trimmed); err2 == nil {
			utc := t2.UTC()
			return &utc, nil
		}
		return nil, err
	}
	utc := t.UTC()
	return &utc, nil
}

func muxHasExactPattern(m *http.ServeMux, pattern string) bool {
	if m == nil {
		return false
	}
	req, err := http.NewRequest(http.MethodGet, "http://localhost"+pattern, nil)
	if err != nil {
		return false
	}
	_, matched := m.Handler(req)
	return matched == pattern
}

// RegisterControlPlaneRoutes mounts all Enterprise Control-Plane REST endpoints
// guarded by fine-grained RBAC permissions (with Master API key and verified
// OIDC cookie + CSRF support).
func (s *ModelProxy) RegisterControlPlaneRoutes(m *http.ServeMux) {
	if s == nil || m == nil {
		return
	}

	// Virtual keys full lifecycle under /admin/api/keys and /admin/api/keys/{id}...
	// Guard against duplicate registration when RegisterAdminRoutes was also called.
	if !muxHasExactPattern(m, "/admin/api/keys") {
		m.HandleFunc("/admin/api/keys", s.HandleAdminKeysCollection)
	}
	if !muxHasExactPattern(m, "/admin/api/keys/") {
		m.HandleFunc("/admin/api/keys/", s.HandleKeysSubpath)
	}

	// Organizations CRUD
	m.HandleFunc("/admin/api/orgs", s.HandleAdminOrgs)
	m.HandleFunc("/admin/api/orgs/", s.HandleAdminOrgByID)

	// Teams CRUD
	m.HandleFunc("/admin/api/teams", s.HandleAdminTeams)
	m.HandleFunc("/admin/api/teams/", s.HandleAdminTeamByID)

	// Users CRUD
	m.HandleFunc("/admin/api/users", s.HandleAdminUsers)
	m.HandleFunc("/admin/api/users/", s.HandleAdminUserByID)

	// Durable Spend Logs & Aggregations
	m.HandleFunc("/admin/api/spend/logs", s.HandleAdminSpendLogs)
	m.HandleFunc("/admin/api/spend/aggregate", s.HandleAdminSpendAggregate)

	// Tamper-Evident Audit Logs
	m.HandleFunc("/admin/api/audit/logs", s.HandleAdminAuditLogs)
	m.HandleFunc("/admin/api/audit/verify", s.HandleAdminAuditVerify)

	// Diagnostics Wire Spool
	m.HandleFunc("/admin/api/diagnostics/spool", s.HandleAdminDiagnosticsSpool)
	m.HandleFunc("/admin/api/diagnostics/spool/", s.HandleAdminDiagnosticsSpoolItem)

	// Remote Pricing Sync & GCP Billing Regional Pricing Sync
	m.HandleFunc("/admin/api/pricing/status", s.HandleAdminPricingStatus)
	m.HandleFunc("/admin/api/pricing/sync", s.HandleAdminPricingSync)
	m.HandleFunc("/admin/api/pricing/gcp-billing/status", s.HandleAdminGCPBillingPricingStatus)
	m.HandleFunc("/admin/api/pricing/gcp-billing/sync", s.HandleAdminGCPBillingPricingSync)

	// Routing Cooldowns & Credential Pools
	m.HandleFunc("/admin/api/routing/cooldowns", s.HandleAdminRoutingCooldowns)
	m.HandleFunc("/admin/api/routing/cooldowns/clear", s.HandleAdminRoutingCooldownsClear)
	m.HandleFunc("/admin/api/routing/credentials", s.HandleAdminRoutingCredentials)

	// Payload Rules
	m.HandleFunc("/admin/api/payload-rules", s.HandleAdminPayloadRules)

	// Consumer OAuth Pool (both /admin/api/oauth-pool/* and /v1/oauth-pool/*)
	m.HandleFunc("/admin/api/oauth-pool", s.HandleOAuthPool)
	m.HandleFunc("/admin/api/oauth-pool/", s.HandleOAuthPool)
	m.HandleFunc("/v1/oauth-pool", s.HandleOAuthPool)
	m.HandleFunc("/v1/oauth-pool/", s.HandleOAuthPool)

	// External Secret Manager status
	m.HandleFunc("/admin/api/secrets/status", s.HandleAdminSecretsStatus)

	// SCIM v2 Provisioning Token CRUD
	m.HandleFunc("/admin/api/scim/tokens", s.HandleAdminSCIMTokens)
	m.HandleFunc("/admin/api/scim/tokens/", s.HandleAdminSCIMTokenByID)

	// Dynamic MCP Server Registry & Toolsets
	m.HandleFunc("/admin/api/mcp/servers", s.HandleAdminMCPServers)
	m.HandleFunc("/admin/api/mcp/servers/", s.HandleAdminMCPServerByName)
	m.HandleFunc("/admin/api/mcp/toolsets", s.HandleAdminMCPToolsets)

	// Dynamic Scoped Guardrail Policies
	m.HandleFunc("/admin/api/guardrails", s.HandleAdminGuardrails)
	m.HandleFunc("/admin/api/guardrails/", s.HandleAdminGuardrailByID)

	// A2A Agents Registry & Emergency Kill-Switch aliases
	m.HandleFunc("/admin/api/agents", s.HandleAdminA2AAgents)
	m.HandleFunc("/admin/api/agents/", s.HandleAdminA2AAgents)

	// Specialized Enterprise API Admin UI aliases
	m.HandleFunc("/admin/api/prompts", s.HandleAdminPrompts)
	m.HandleFunc("/admin/api/prompts/", s.HandleAdminPrompts)
	m.HandleFunc("/admin/api/evals", s.HandleAdminEvals)
	m.HandleFunc("/admin/api/evals/", s.HandleAdminEvals)
	m.HandleFunc("/admin/api/vector_stores", s.HandleAdminVectorStores)
	m.HandleFunc("/admin/api/vector_stores/", s.HandleAdminVectorStores)
}

// adminKeyItem is a backwards-compatible superset of both admin.KeyInfo and auth.KeyResponse.
type adminKeyItem struct {
	auth.KeyResponse
	VirtualKey string     `json:"virtual_key"`
	Used       float64    `json:"used"`
	Requests   int64      `json:"requests,omitempty"`
	LastUsed   *time.Time `json:"last_used"`
}

// HandleAdminKeysCollection implements GET and POST /admin/api/keys with RBAC enforcement.
func (s *ModelProxy) HandleAdminKeysCollection(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermKeysRead), w, r) {
			return
		}
		authMgr := s.getAuthManager()
		if authMgr == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "Virtual key manager not configured")
			return
		}
		q := r.URL.Query()
		orgID := strings.TrimSpace(q.Get("org_id"))
		teamID := strings.TrimSpace(q.Get("team_id"))
		userID := strings.TrimSpace(q.Get("user_id"))

		var (
			keys []*auth.VirtualKey
			err  error
		)
		if sqlMgr, ok := authMgr.(*auth.SQLKeyManager); ok && (orgID != "" || teamID != "" || userID != "") {
			keys, err = sqlMgr.ListKeysFiltered(r.Context(), store.VirtualKeyFilter{
				OrgID:  orgID,
				TeamID: teamID,
				UserID: userID,
			})
		} else {
			keys, err = authMgr.ListKeys(r.Context())
		}
		if err != nil {
			s.logger.Errorw("Failed to list virtual keys", "error", err)
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "key_list_failed", "Failed to list keys")
			return
		}

		items := make([]adminKeyItem, 0, len(keys))
		for _, key := range keys {
			if orgID != "" && key.OrgID != orgID {
				continue
			}
			if teamID != "" && key.TeamID != teamID {
				continue
			}
			if userID != "" && key.UserID != userID {
				continue
			}
			kr := keyToResponse(key, true)
			var used float64
			var reqs int64
			var lastUsed *time.Time
			if key.UsageStats != nil {
				used = key.UsageStats.TotalCost
				reqs = key.UsageStats.TotalRequests
				lastUsed = key.UsageStats.LastUsed
			}
			items = append(items, adminKeyItem{
				KeyResponse: kr,
				VirtualKey:  kr.Key,
				Used:        used,
				Requests:    reqs,
				LastUsed:    lastUsed,
			})
		}
		slices.SortFunc(items, func(a, b adminKeyItem) int {
			return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
		if err := writeJSON(w, items); err != nil {
			s.logger.Errorw("Failed to encode admin keys list response", "error", err)
		}
	case http.MethodPost:
		s.HandleCreateKey(w, r)
	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// --- Organizations CRUD (/admin/api/orgs, /admin/api/orgs/{id}) ---

type orgListResponse struct {
	Durable bool                  `json:"durable"`
	Data    []*store.Organization `json:"data"`
	Total   int64                 `json:"total"`
	Limit   int                   `json:"limit"`
	Offset  int                   `json:"offset"`
}

func (s *ModelProxy) HandleAdminOrgs(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermOrgsRead), w, r) {
			return
		}
		limit, offset, ok := parseControlPlanePagination(r)
		if !ok {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit or offset")
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			_ = writeJSON(w, orgListResponse{
				Durable: false,
				Data:    []*store.Organization{},
				Total:   0,
				Limit:   limit,
				Offset:  offset,
			})
			return
		}
		q := r.URL.Query()
		orgs, total, err := sqlSt.ListOrganizations(r.Context(), store.OrgFilter{
			Status: strings.TrimSpace(q.Get("status")),
			Query:  strings.TrimSpace(q.Get("q")),
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			s.logger.Errorw("Failed to list organizations", "error", err)
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "orgs_list_failed", "Failed to list organizations")
			return
		}
		if orgs == nil {
			orgs = []*store.Organization{}
		}
		_ = writeJSON(w, orgListResponse{
			Durable: true,
			Data:    orgs,
			Total:   total,
			Limit:   limit,
			Offset:  offset,
		})

	case http.MethodPost:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermOrgsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var org store.Organization
		if err := json.Unmarshal(bodyBytes, &org); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if strings.TrimSpace(org.Name) == "" {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_name", "Organization name is required")
			return
		}
		if strings.TrimSpace(org.Slug) == "" {
			org.Slug = slugifyIdentifier(org.Name)
		}
		if err := sqlSt.CreateOrganization(r.Context(), &org); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				protocol.WriteOpenAIError(w, http.StatusConflict, "invalid_request_error", "org_exists", "Organization already exists")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "org_create_failed", sanitizePublicErrorMessage(err.Error(), "Failed to create organization"))
			return
		}
		s.emitControlPlaneAudit(r, "create", "organization", org.ID, "success", map[string]any{
			"name": org.Name,
			"slug": org.Slug,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&org)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *ModelProxy) HandleAdminOrgByID(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	orgID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/orgs/"), "/")
	if orgID == "" || strings.Contains(orgID, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_org_id", "Invalid organization ID")
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermOrgsRead), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		org, err := sqlSt.GetOrganization(r.Context(), orgID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "org_not_found", "Organization not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "org_get_failed", "Failed to fetch organization")
			return
		}
		_ = writeJSON(w, org)

	case http.MethodPut, http.MethodPatch:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermOrgsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		existing, err := sqlSt.GetOrganization(r.Context(), orgID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "org_not_found", "Organization not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "org_get_failed", "Failed to fetch organization")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var patch struct {
			Name           *string           `json:"name"`
			Slug           *string           `json:"slug"`
			Description    *string           `json:"description"`
			BudgetUSD      *float64          `json:"budget_usd"`
			BudgetDuration *string           `json:"budget_duration"`
			SoftBudgetPct  *float64          `json:"soft_budget_pct"`
			AllowedModels  []string          `json:"allowed_models"`
			Metadata       map[string]string `json:"metadata"`
			Status         *string           `json:"status"`
		}
		if err := json.Unmarshal(bodyBytes, &patch); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if patch.Name != nil && strings.TrimSpace(*patch.Name) != "" {
			existing.Name = strings.TrimSpace(*patch.Name)
		}
		if patch.Slug != nil && strings.TrimSpace(*patch.Slug) != "" {
			existing.Slug = strings.TrimSpace(*patch.Slug)
		}
		if patch.Description != nil {
			existing.Description = *patch.Description
		}
		if patch.BudgetUSD != nil {
			v := *patch.BudgetUSD
			existing.BudgetUSD = &v
		}
		if patch.BudgetDuration != nil {
			existing.BudgetDuration = strings.TrimSpace(*patch.BudgetDuration)
		}
		if patch.SoftBudgetPct != nil {
			existing.SoftBudgetPct = *patch.SoftBudgetPct
		}
		if patch.AllowedModels != nil {
			existing.AllowedModels = patch.AllowedModels
		}
		if patch.Metadata != nil {
			existing.Metadata = patch.Metadata
		}
		if patch.Status != nil && strings.TrimSpace(*patch.Status) != "" {
			existing.Status = strings.TrimSpace(*patch.Status)
		}
		if err := sqlSt.UpdateOrganization(r.Context(), existing); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				protocol.WriteOpenAIError(w, http.StatusConflict, "invalid_request_error", "org_exists", "Organization slug already exists")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "org_update_failed", sanitizePublicErrorMessage(err.Error(), "Failed to update organization"))
			return
		}
		s.emitControlPlaneAudit(r, "update", "organization", orgID, "success", map[string]any{
			"name":   existing.Name,
			"status": existing.Status,
		})
		_ = writeJSON(w, existing)

	case http.MethodDelete:
		if !auth.Enforce(s.RequirePermission(auth.PermOrgsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		if err := sqlSt.DeleteOrganization(r.Context(), orgID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "org_not_found", "Organization not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "org_delete_failed", "Failed to delete organization")
			return
		}
		s.emitControlPlaneAudit(r, "delete", "organization", orgID, "success", nil)
		w.WriteHeader(http.StatusNoContent)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// --- Teams CRUD (/admin/api/teams, /admin/api/teams/{id}) ---

type teamListResponse struct {
	Durable bool          `json:"durable"`
	Data    []*store.Team `json:"data"`
	Total   int64         `json:"total"`
	Limit   int           `json:"limit"`
	Offset  int           `json:"offset"`
}

func (s *ModelProxy) HandleAdminTeams(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermTeamsRead), w, r) {
			return
		}
		limit, offset, ok := parseControlPlanePagination(r)
		if !ok {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit or offset")
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			_ = writeJSON(w, teamListResponse{
				Durable: false,
				Data:    []*store.Team{},
				Total:   0,
				Limit:   limit,
				Offset:  offset,
			})
			return
		}
		q := r.URL.Query()
		teams, total, err := sqlSt.ListTeams(r.Context(), store.TeamFilter{
			OrgID:  strings.TrimSpace(q.Get("org_id")),
			Status: strings.TrimSpace(q.Get("status")),
			Query:  strings.TrimSpace(q.Get("q")),
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			s.logger.Errorw("Failed to list teams", "error", err)
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "teams_list_failed", "Failed to list teams")
			return
		}
		if teams == nil {
			teams = []*store.Team{}
		}
		_ = writeJSON(w, teamListResponse{
			Durable: true,
			Data:    teams,
			Total:   total,
			Limit:   limit,
			Offset:  offset,
		})

	case http.MethodPost:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermTeamsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var team store.Team
		if err := json.Unmarshal(bodyBytes, &team); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if strings.TrimSpace(team.Name) == "" {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_name", "Team name is required")
			return
		}
		if err := sqlSt.CreateTeam(r.Context(), &team); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				protocol.WriteOpenAIError(w, http.StatusConflict, "invalid_request_error", "team_exists", "Team already exists")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "team_create_failed", sanitizePublicErrorMessage(err.Error(), "Failed to create team"))
			return
		}
		s.emitControlPlaneAudit(r, "create", "team", team.ID, "success", map[string]any{
			"name":   team.Name,
			"org_id": team.OrgID,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&team)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *ModelProxy) HandleAdminTeamByID(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	teamID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/teams/"), "/")
	if teamID == "" || strings.Contains(teamID, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_team_id", "Invalid team ID")
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermTeamsRead), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		team, err := sqlSt.GetTeam(r.Context(), teamID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "team_not_found", "Team not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "team_get_failed", "Failed to fetch team")
			return
		}
		_ = writeJSON(w, team)

	case http.MethodPut, http.MethodPatch:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermTeamsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		existing, err := sqlSt.GetTeam(r.Context(), teamID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "team_not_found", "Team not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "team_get_failed", "Failed to fetch team")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var patch struct {
			OrgID          *string           `json:"org_id"`
			Name           *string           `json:"name"`
			Description    *string           `json:"description"`
			BudgetUSD      *float64          `json:"budget_usd"`
			BudgetDuration *string           `json:"budget_duration"`
			SoftBudgetPct  *float64          `json:"soft_budget_pct"`
			MaxRPM         *int64            `json:"max_rpm"`
			MaxTPM         *int64            `json:"max_tpm"`
			AllowedModels  []string          `json:"allowed_models"`
			Metadata       map[string]string `json:"metadata"`
			Status         *string           `json:"status"`
		}
		if err := json.Unmarshal(bodyBytes, &patch); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if patch.OrgID != nil {
			existing.OrgID = strings.TrimSpace(*patch.OrgID)
		}
		if patch.Name != nil && strings.TrimSpace(*patch.Name) != "" {
			existing.Name = strings.TrimSpace(*patch.Name)
		}
		if patch.Description != nil {
			existing.Description = *patch.Description
		}
		if patch.BudgetUSD != nil {
			v := *patch.BudgetUSD
			existing.BudgetUSD = &v
		}
		if patch.BudgetDuration != nil {
			existing.BudgetDuration = strings.TrimSpace(*patch.BudgetDuration)
		}
		if patch.SoftBudgetPct != nil {
			existing.SoftBudgetPct = *patch.SoftBudgetPct
		}
		if patch.MaxRPM != nil {
			v := *patch.MaxRPM
			existing.MaxRPM = &v
		}
		if patch.MaxTPM != nil {
			v := *patch.MaxTPM
			existing.MaxTPM = &v
		}
		if patch.AllowedModels != nil {
			existing.AllowedModels = patch.AllowedModels
		}
		if patch.Metadata != nil {
			existing.Metadata = patch.Metadata
		}
		if patch.Status != nil && strings.TrimSpace(*patch.Status) != "" {
			existing.Status = strings.TrimSpace(*patch.Status)
		}
		if err := sqlSt.UpdateTeam(r.Context(), existing); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "team_update_failed", sanitizePublicErrorMessage(err.Error(), "Failed to update team"))
			return
		}
		s.emitControlPlaneAudit(r, "update", "team", teamID, "success", map[string]any{
			"name":   existing.Name,
			"org_id": existing.OrgID,
			"status": existing.Status,
		})
		_ = writeJSON(w, existing)

	case http.MethodDelete:
		if !auth.Enforce(s.RequirePermission(auth.PermTeamsWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		if err := sqlSt.DeleteTeam(r.Context(), teamID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "team_not_found", "Team not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "team_delete_failed", "Failed to delete team")
			return
		}
		s.emitControlPlaneAudit(r, "delete", "team", teamID, "success", nil)
		w.WriteHeader(http.StatusNoContent)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// --- Users CRUD (/admin/api/users, /admin/api/users/{id}) ---

type userListResponse struct {
	Durable bool          `json:"durable"`
	Data    []*store.User `json:"data"`
	Total   int64         `json:"total"`
	Limit   int           `json:"limit"`
	Offset  int           `json:"offset"`
}

func (s *ModelProxy) HandleAdminUsers(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermUsersRead), w, r) {
			return
		}
		limit, offset, ok := parseControlPlanePagination(r)
		if !ok {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit or offset")
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			_ = writeJSON(w, userListResponse{
				Durable: false,
				Data:    []*store.User{},
				Total:   0,
				Limit:   limit,
				Offset:  offset,
			})
			return
		}
		q := r.URL.Query()
		users, total, err := sqlSt.ListUsers(r.Context(), store.UserFilter{
			OrgID:  strings.TrimSpace(q.Get("org_id")),
			TeamID: strings.TrimSpace(q.Get("team_id")),
			Role:   strings.TrimSpace(q.Get("role")),
			Status: strings.TrimSpace(q.Get("status")),
			Query:  strings.TrimSpace(q.Get("q")),
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			s.logger.Errorw("Failed to list users", "error", err)
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "users_list_failed", "Failed to list users")
			return
		}
		if users == nil {
			users = []*store.User{}
		}
		_ = writeJSON(w, userListResponse{
			Durable: true,
			Data:    users,
			Total:   total,
			Limit:   limit,
			Offset:  offset,
		})

	case http.MethodPost:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermUsersWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var user store.User
		if err := json.Unmarshal(bodyBytes, &user); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if strings.TrimSpace(user.Email) == "" {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_email", "User email is required")
			return
		}
		if user.Role != "" {
			if _, valid := auth.ParseRBACRole(user.Role); !valid {
				protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_role", "Unsupported RBAC role")
				return
			}
		}
		if err := sqlSt.CreateUser(r.Context(), &user); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				protocol.WriteOpenAIError(w, http.StatusConflict, "invalid_request_error", "user_exists", "User with that email or SSO subject already exists")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "user_create_failed", sanitizePublicErrorMessage(err.Error(), "Failed to create user"))
			return
		}
		s.emitControlPlaneAudit(r, "create", "user", user.ID, "success", map[string]any{
			"email":   user.Email,
			"role":    user.Role,
			"org_id":  user.OrgID,
			"team_id": user.TeamID,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&user)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *ModelProxy) HandleAdminUserByID(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	rawPath := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/users/"), "/")
	if rawPath == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_user_id", "Invalid user ID")
		return
	}
	if userID, subResource, hasSub := strings.Cut(rawPath, "/"); hasSub {
		if userID == "" || subResource != "sessions" {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_user_id", "Invalid user ID")
			return
		}
		s.handleAdminUserSessions(w, r, userID)
		return
	}
	userID := rawPath

	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermUsersRead), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		user, err := sqlSt.GetUser(r.Context(), userID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "user_not_found", "User not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "user_get_failed", "Failed to fetch user")
			return
		}
		_ = writeJSON(w, user)

	case http.MethodPut, http.MethodPatch:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		if !auth.Enforce(s.RequirePermission(auth.PermUsersWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		existing, err := sqlSt.GetUser(r.Context(), userID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "user_not_found", "User not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "user_get_failed", "Failed to fetch user")
			return
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var patch struct {
			OrgID          *string           `json:"org_id"`
			TeamID         *string           `json:"team_id"`
			Email          *string           `json:"email"`
			Name           *string           `json:"name"`
			Role           *string           `json:"role"`
			SSOSub         *string           `json:"sso_sub"`
			BudgetUSD      *float64          `json:"budget_usd"`
			BudgetDuration *string           `json:"budget_duration"`
			Metadata       map[string]string `json:"metadata"`
			Status         *string           `json:"status"`
		}
		if err := json.Unmarshal(bodyBytes, &patch); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
		if patch.OrgID != nil {
			existing.OrgID = strings.TrimSpace(*patch.OrgID)
		}
		if patch.TeamID != nil {
			existing.TeamID = strings.TrimSpace(*patch.TeamID)
		}
		if patch.Email != nil && strings.TrimSpace(*patch.Email) != "" {
			existing.Email = strings.TrimSpace(*patch.Email)
		}
		if patch.Name != nil {
			existing.Name = *patch.Name
		}
		if patch.Role != nil && strings.TrimSpace(*patch.Role) != "" {
			if _, valid := auth.ParseRBACRole(*patch.Role); !valid {
				protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_role", "Unsupported RBAC role")
				return
			}
			existing.Role = strings.TrimSpace(*patch.Role)
		}
		if patch.SSOSub != nil {
			existing.SSOSub = strings.TrimSpace(*patch.SSOSub)
		}
		if patch.BudgetUSD != nil {
			v := *patch.BudgetUSD
			existing.BudgetUSD = &v
		}
		if patch.BudgetDuration != nil {
			existing.BudgetDuration = strings.TrimSpace(*patch.BudgetDuration)
		}
		if patch.Metadata != nil {
			existing.Metadata = patch.Metadata
		}
		if patch.Status != nil && strings.TrimSpace(*patch.Status) != "" {
			existing.Status = strings.TrimSpace(*patch.Status)
		}
		if err := sqlSt.UpdateUser(r.Context(), existing); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				protocol.WriteOpenAIError(w, http.StatusConflict, "invalid_request_error", "user_exists", "User with that email or SSO subject already exists")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "user_update_failed", sanitizePublicErrorMessage(err.Error(), "Failed to update user"))
			return
		}
		s.emitControlPlaneAudit(r, "update", "user", userID, "success", map[string]any{
			"email":  existing.Email,
			"role":   existing.Role,
			"status": existing.Status,
		})
		_ = writeJSON(w, existing)

	case http.MethodDelete:
		if !auth.Enforce(s.RequirePermission(auth.PermUsersWrite), w, r) {
			return
		}
		sqlSt := s.SQLStore()
		if sqlSt == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "database_not_configured", "SQL database persistence is not configured")
			return
		}
		if err := sqlSt.DeleteUser(r.Context(), userID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "user_not_found", "User not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "user_delete_failed", "Failed to delete user")
			return
		}
		s.emitControlPlaneAudit(r, "delete", "user", userID, "success", nil)
		w.WriteHeader(http.StatusNoContent)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *ModelProxy) handleAdminUserSessions(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodDelete {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermUsersWrite), w, r) {
		return
	}
	sm := s.SessionManager()
	if sm == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "session_manager_disabled", "Session manager is disabled (set security.session_management.enabled: true)")
		return
	}

	revokedCount := sm.RevokeUserSessions(userID)
	if sqlSt := s.SQLStore(); sqlSt != nil {
		if user, err := sqlSt.GetUser(r.Context(), userID); err == nil && user != nil && user.SSOSub != "" && user.SSOSub != userID {
			revokedCount += sm.RevokeUserSessions(user.SSOSub)
		}
	}

	s.emitControlPlaneAudit(r, "revoke_sessions", "user", userID, "success", map[string]any{
		"revoked_count": revokedCount,
	})
	_ = writeJSON(w, map[string]any{
		"revoked":                 true,
		"revoked_count":           revokedCount,
		"user_id":                 userID,
		"session_manager_enabled": true,
	})
}

// --- Durable Spend Logs & Aggregations (/admin/api/spend/logs, /admin/api/spend/aggregate) ---

type spendLogsResponse struct {
	Durable bool              `json:"durable"`
	Data    []*store.SpendLog `json:"data"`
	Total   int64             `json:"total"`
	Limit   int               `json:"limit"`
	Offset  int               `json:"offset"`
}

type spendAggregateResponse struct {
	Durable bool `json:"durable"`
	*store.SpendAggregateResult
}

func parseSpendFilterFromRequest(r *http.Request) (store.SpendFilter, error) {
	q := r.URL.Query()
	startTime, err := parseOptionalRFC3339(q.Get("start"))
	if err != nil {
		return store.SpendFilter{}, err
	}
	endTime, err := parseOptionalRFC3339(q.Get("end"))
	if err != nil {
		return store.SpendFilter{}, err
	}
	var statusCode *int
	if raw := strings.TrimSpace(q.Get("status_code")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return store.SpendFilter{}, err
		}
		statusCode = &v
	}
	var cacheHit *bool
	if raw := strings.TrimSpace(q.Get("cache_hit")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return store.SpendFilter{}, err
		}
		cacheHit = &v
	}
	return store.SpendFilter{
		StartTime:  startTime,
		EndTime:    endTime,
		OrgID:      strings.TrimSpace(q.Get("org_id")),
		TeamID:     strings.TrimSpace(q.Get("team_id")),
		UserID:     strings.TrimSpace(q.Get("user_id")),
		KeyID:      strings.TrimSpace(q.Get("key_id")),
		Provider:   strings.TrimSpace(q.Get("provider")),
		Model:      strings.TrimSpace(q.Get("model")),
		StatusCode: statusCode,
		CacheHit:   cacheHit,
	}, nil
}

func (s *ModelProxy) HandleAdminSpendLogs(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermSpendRead), w, r) {
		return
	}
	limit, offset, ok := parseControlPlanePagination(r)
	if !ok {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit or offset")
		return
	}
	filter, err := parseSpendFilterFromRequest(r)
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_filter", "Invalid query parameter")
		return
	}
	filter.Limit = limit
	filter.Offset = offset

	if sqlSt := s.SQLStore(); sqlSt != nil {
		logs, total, err := sqlSt.QuerySpendLogs(r.Context(), filter)
		if err != nil {
			s.logger.Errorw("Failed to query spend logs", "error", err)
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "spend_query_failed", "Failed to query spend logs")
			return
		}
		if logs == nil {
			logs = []*store.SpendLog{}
		}
		_ = writeJSON(w, spendLogsResponse{
			Durable: true,
			Data:    logs,
			Total:   total,
			Limit:   limit,
			Offset:  offset,
		})
		return
	}

	// Graceful fallback to in-memory activity ring when SQL DB is not enabled.
	ringRecords := s.getActivityRing().SnapshotNewestFirst()
	filtered := make([]*store.SpendLog, 0, len(ringRecords))
	for _, rec := range ringRecords {
		sl := activityRecordToSpendLog(rec)
		if !matchSpendLogFilter(sl, filter) {
			continue
		}
		filtered = append(filtered, sl)
	}
	total := int64(len(filtered))
	start := min(offset, len(filtered))
	end := min(start+limit, len(filtered))
	page := filtered[start:end]
	if page == nil {
		page = []*store.SpendLog{}
	}
	_ = writeJSON(w, spendLogsResponse{
		Durable: false,
		Data:    page,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
	})
}

func (s *ModelProxy) HandleAdminSpendAggregate(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermSpendRead), w, r) {
		return
	}
	baseFilter, err := parseSpendFilterFromRequest(r)
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_filter", "Invalid query parameter")
		return
	}
	limit, _, ok := parseControlPlanePagination(r)
	if !ok {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit")
		return
	}
	groupBy := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("group_by")))
	aggFilter := store.SpendAggregateFilter{
		StartTime: baseFilter.StartTime,
		EndTime:   baseFilter.EndTime,
		OrgID:     baseFilter.OrgID,
		TeamID:    baseFilter.TeamID,
		UserID:    baseFilter.UserID,
		KeyID:     baseFilter.KeyID,
		Provider:  baseFilter.Provider,
		Model:     baseFilter.Model,
		GroupBy:   groupBy,
		Limit:     limit,
	}

	if sqlSt := s.SQLStore(); sqlSt != nil {
		res, err := sqlSt.AggregateSpend(r.Context(), aggFilter)
		if err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "spend_aggregate_failed", sanitizePublicErrorMessage(err.Error(), "Failed to aggregate spend"))
			return
		}
		_ = writeJSON(w, spendAggregateResponse{
			Durable:              true,
			SpendAggregateResult: res,
		})
		return
	}

	// Graceful in-memory aggregation fallback when SQL DB is disabled.
	ringRecords := s.getActivityRing().SnapshotNewestFirst()
	res := aggregateRingSpend(ringRecords, aggFilter)
	_ = writeJSON(w, spendAggregateResponse{
		Durable:              false,
		SpendAggregateResult: res,
	})
}

func activityRecordToSpendLog(rec ActivityRecord) *store.SpendLog {
	return &store.SpendLog{
		ID:               rec.ID,
		RequestID:        rec.ID,
		Timestamp:        rec.Timestamp,
		KeyID:            rec.OwnerScope,
		Provider:         rec.Provider,
		Region:           rec.Region,
		Model:            rec.Model,
		RequestedModel:   rec.RequestedModel,
		Endpoint:         rec.Endpoint,
		StatusCode:       rec.StatusCode,
		LatencyMs:        rec.LatencyMS,
		PromptTokens:     rec.InputTokens,
		CompletionTokens: rec.OutputTokens,
		TotalTokens:      rec.TotalTokens,
		CachedTokens:     rec.CachedTokens,
		CostUSD:          rec.CostUSD,
		CacheHit:         rec.CacheStatus == string(cacheStatusHit),
		Stream:           rec.Stream,
		ErrorMsg:         rec.Error,
	}
}

func matchSpendLogFilter(sl *store.SpendLog, f store.SpendFilter) bool {
	if f.StartTime != nil && sl.Timestamp.Before(*f.StartTime) {
		return false
	}
	if f.EndTime != nil && sl.Timestamp.After(*f.EndTime) {
		return false
	}
	if f.OrgID != "" && sl.OrgID != f.OrgID {
		return false
	}
	if f.TeamID != "" && sl.TeamID != f.TeamID {
		return false
	}
	if f.UserID != "" && sl.UserID != f.UserID {
		return false
	}
	if f.KeyID != "" && sl.KeyID != f.KeyID {
		return false
	}
	if f.Provider != "" && !strings.EqualFold(sl.Provider, f.Provider) {
		return false
	}
	if f.Model != "" && !strings.EqualFold(sl.Model, f.Model) && !strings.EqualFold(sl.RequestedModel, f.Model) {
		return false
	}
	if f.StatusCode != nil && sl.StatusCode != *f.StatusCode {
		return false
	}
	if f.CacheHit != nil && sl.CacheHit != *f.CacheHit {
		return false
	}
	return true
}

func aggregateRingSpend(records []ActivityRecord, f store.SpendAggregateFilter) *store.SpendAggregateResult {
	res := &store.SpendAggregateResult{
		GroupBy: f.GroupBy,
		Buckets: []store.SpendBucket{},
	}
	type acc struct {
		bucket     store.SpendBucket
		latencySum int64
	}
	buckets := make(map[string]*acc)
	var totalLatency int64

	baseFilter := store.SpendFilter{
		StartTime: f.StartTime,
		EndTime:   f.EndTime,
		OrgID:     f.OrgID,
		TeamID:    f.TeamID,
		UserID:    f.UserID,
		KeyID:     f.KeyID,
		Provider:  f.Provider,
		Model:     f.Model,
	}

	for _, rec := range records {
		sl := activityRecordToSpendLog(rec)
		if !matchSpendLogFilter(sl, baseFilter) {
			continue
		}
		res.TotalRequests++
		if sl.StatusCode >= http.StatusBadRequest {
			res.ErrorCount++
		}
		if sl.CacheHit {
			res.CacheHits++
		}
		res.PromptTokens += sl.PromptTokens
		res.CompletionTokens += sl.CompletionTokens
		res.TotalTokens += sl.TotalTokens
		res.CachedTokens += sl.CachedTokens
		res.TotalCostUSD += sl.CostUSD
		totalLatency += sl.LatencyMs

		if f.GroupBy != "" {
			var key string
			switch f.GroupBy {
			case "day":
				key = sl.Timestamp.UTC().Format("2006-01-02")
			case "model":
				key = sl.Model
			case "provider":
				key = sl.Provider
			case "key":
				key = sl.KeyID
			case "org":
				key = sl.OrgID
			case "team":
				key = sl.TeamID
			case "user":
				key = sl.UserID
			default:
				key = sl.Model
			}
			if key == "" {
				key = "(unknown)"
			}
			a, ok := buckets[key]
			if !ok {
				a = &acc{bucket: store.SpendBucket{GroupKey: key}}
				buckets[key] = a
			}
			a.bucket.RequestCount++
			if sl.StatusCode >= http.StatusBadRequest {
				a.bucket.ErrorCount++
			}
			if sl.CacheHit {
				a.bucket.CacheHits++
			}
			a.bucket.PromptTokens += sl.PromptTokens
			a.bucket.CompletionTokens += sl.CompletionTokens
			a.bucket.TotalTokens += sl.TotalTokens
			a.bucket.CachedTokens += sl.CachedTokens
			a.bucket.CostUSD += sl.CostUSD
			a.latencySum += sl.LatencyMs
		}
	}

	if res.TotalRequests > 0 {
		res.AvgLatencyMs = float64(totalLatency) / float64(res.TotalRequests)
	}
	if len(buckets) > 0 {
		out := make([]store.SpendBucket, 0, len(buckets))
		for _, a := range buckets {
			if a.bucket.RequestCount > 0 {
				a.bucket.AvgLatencyMs = float64(a.latencySum) / float64(a.bucket.RequestCount)
			}
			out = append(out, a.bucket)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].CostUSD != out[j].CostUSD {
				return out[i].CostUSD > out[j].CostUSD
			}
			return out[i].GroupKey < out[j].GroupKey
		})
		if f.Limit > 0 && len(out) > f.Limit {
			out = out[:f.Limit]
		}
		res.Buckets = out
	}
	return res
}

// --- Tamper-Evident Audit Logs (/admin/api/audit/logs, /admin/api/audit/verify) ---

type auditLogsResponse struct {
	Durable bool              `json:"durable"`
	Data    []*store.AuditLog `json:"data"`
	Total   int64             `json:"total"`
	Limit   int               `json:"limit"`
	Offset  int               `json:"offset"`
}

type auditVerifyResponse struct {
	Durable bool `json:"durable"`
	*store.AuditChainVerification
}

func (s *ModelProxy) HandleAdminAuditLogs(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermAuditRead), w, r) {
		return
	}
	limit, offset, ok := parseControlPlanePagination(r)
	if !ok {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pagination", "Invalid limit or offset")
		return
	}
	sqlSt := s.SQLStore()
	if sqlSt == nil {
		_ = writeJSON(w, auditLogsResponse{
			Durable: false,
			Data:    []*store.AuditLog{},
			Total:   0,
			Limit:   limit,
			Offset:  offset,
		})
		return
	}
	q := r.URL.Query()
	startTime, err := parseOptionalRFC3339(q.Get("start"))
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_start", "Invalid start timestamp")
		return
	}
	endTime, err := parseOptionalRFC3339(q.Get("end"))
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_end", "Invalid end timestamp")
		return
	}
	logs, total, err := sqlSt.QueryAuditLogs(r.Context(), store.AuditFilter{
		StartTime:    startTime,
		EndTime:      endTime,
		EventType:    strings.TrimSpace(q.Get("event_type")),
		Category:     strings.TrimSpace(q.Get("category")),
		Severity:     strings.TrimSpace(q.Get("severity")),
		ActorID:      strings.TrimSpace(q.Get("actor_id")),
		ActorEmail:   strings.TrimSpace(q.Get("actor_email")),
		Action:       strings.TrimSpace(q.Get("action")),
		ResourceType: strings.TrimSpace(q.Get("resource_type")),
		ResourceID:   strings.TrimSpace(q.Get("resource_id")),
		OrgID:        strings.TrimSpace(q.Get("org_id")),
		TeamID:       strings.TrimSpace(q.Get("team_id")),
		RequestID:    strings.TrimSpace(q.Get("request_id")),
		Result:       strings.TrimSpace(q.Get("result")),
		Limit:        limit,
		Offset:       offset,
	})
	if err != nil {
		s.logger.Errorw("Failed to query audit logs", "error", err)
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "audit_query_failed", "Failed to query audit logs")
		return
	}
	if logs == nil {
		logs = []*store.AuditLog{}
	}
	_ = writeJSON(w, auditLogsResponse{
		Durable: true,
		Data:    logs,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
	})
}

func (s *ModelProxy) HandleAdminAuditVerify(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermAuditRead), w, r) {
		return
	}
	sqlSt := s.SQLStore()
	if sqlSt == nil {
		_ = writeJSON(w, auditVerifyResponse{
			Durable: false,
			AuditChainVerification: &store.AuditChainVerification{
				Valid:          true,
				EntriesChecked: 0,
			},
		})
		return
	}
	res, err := sqlSt.VerifyAuditChain(r.Context())
	if err != nil {
		s.logger.Errorw("Failed to verify audit log chain", "error", err)
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "audit_verify_failed", "Failed to verify audit chain")
		return
	}
	_ = writeJSON(w, auditVerifyResponse{
		Durable:                true,
		AuditChainVerification: res,
	})
}

// --- Diagnostics Wire Spool (/admin/api/diagnostics/spool, /admin/api/diagnostics/spool/{request_id}) ---

type diagnosticsSpoolListResponse struct {
	Enabled bool                       `json:"enabled"`
	Stats   diagnostics.SpoolStats     `json:"stats"`
	Data    []*diagnostics.WireSummary `json:"data"`
}

func (s *ModelProxy) HandleAdminDiagnosticsSpool(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermDiagnosticsRead), w, r) {
			return
		}
		limit, _, ok := parseControlPlanePagination(r)
		if !ok {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "Invalid limit")
			return
		}
		statusFilter := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 {
				protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_status", "Invalid status filter")
				return
			}
			statusFilter = v
		}
		sp := s.RequestSpool()
		if sp == nil || !sp.Enabled() {
			_ = writeJSON(w, diagnosticsSpoolListResponse{
				Enabled: false,
				Stats:   diagnostics.SpoolStats{Enabled: false},
				Data:    []*diagnostics.WireSummary{},
			})
			return
		}
		items := sp.List(limit, statusFilter)
		if items == nil {
			items = []*diagnostics.WireSummary{}
		}
		_ = writeJSON(w, diagnosticsSpoolListResponse{
			Enabled: true,
			Stats:   sp.Stats(),
			Data:    items,
		})

	case http.MethodDelete:
		if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
			return
		}
		sp := s.RequestSpool()
		if sp == nil || !sp.Enabled() {
			_ = writeJSON(w, map[string]any{"cleared": true, "enabled": false})
			return
		}
		if err := sp.Clear(); err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "spool_clear_failed", "Failed to clear spool")
			return
		}
		s.emitControlPlaneAudit(r, "clear", "diagnostics_spool", "*", "success", nil)
		_ = writeJSON(w, map[string]any{"cleared": true, "enabled": true})

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *ModelProxy) HandleAdminDiagnosticsSpoolItem(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	reqID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/diagnostics/spool/"), "/")
	if reqID == "" || strings.Contains(reqID, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_id", "Invalid request ID")
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermDiagnosticsRead), w, r) {
			return
		}
		sp := s.RequestSpool()
		if sp == nil || !sp.Enabled() {
			protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "spool_record_not_found", "Wire capture record not found")
			return
		}
		rec, err := sp.Get(reqID)
		if err != nil {
			if errors.Is(err, diagnostics.ErrRecordNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "spool_record_not_found", "Wire capture record not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "spool_get_failed", "Failed to read wire capture record")
			return
		}
		_ = writeJSON(w, rec)

	case http.MethodDelete:
		if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
			return
		}
		sp := s.RequestSpool()
		if sp == nil || !sp.Enabled() {
			protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "spool_record_not_found", "Wire capture record not found")
			return
		}
		if err := sp.Delete(reqID); err != nil {
			if errors.Is(err, diagnostics.ErrRecordNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "spool_record_not_found", "Wire capture record not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "spool_delete_failed", "Failed to delete wire capture record")
			return
		}
		s.emitControlPlaneAudit(r, "delete", "diagnostics_spool", reqID, "success", nil)
		w.WriteHeader(http.StatusNoContent)

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// --- Remote Pricing Sync (/admin/api/pricing/status, POST /admin/api/pricing/sync) ---

func (s *ModelProxy) HandleAdminPricingStatus(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}
	syncer := s.RemotePricingSyncer()
	if syncer == nil {
		_ = writeJSON(w, cost.RemoteSyncStatus{
			Enabled: false,
		})
		return
	}
	_ = writeJSON(w, syncer.Status())
}

func (s *ModelProxy) HandleAdminPricingSync(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
		return
	}
	syncer := s.RemotePricingSyncer()
	if syncer == nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "remote_pricing_disabled", "Remote pricing sync is not enabled")
		return
	}
	err := syncer.SyncNow(r.Context())
	status := syncer.Status()
	if err != nil {
		s.emitControlPlaneAudit(r, "sync", "remote_pricing", "catalog", "error", map[string]any{
			"error": sanitizePublicErrorMessage(err.Error(), "sync failed"),
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  sanitizePublicErrorMessage(err.Error(), "Remote pricing sync failed"),
			"status": status,
		})
		return
	}
	s.emitControlPlaneAudit(r, "sync", "remote_pricing", "catalog", "success", map[string]any{
		"model_count":         status.ModelCount,
		"catalog_model_count": status.CatalogModelCount,
	})
	_ = writeJSON(w, status)
}

func (s *ModelProxy) HandleAdminGCPBillingPricingStatus(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}
	syncer := s.GCPBillingSyncer()
	if syncer == nil {
		_ = writeJSON(w, cost.GCPBillingSyncStatus{
			Enabled: false,
		})
		return
	}
	_ = writeJSON(w, syncer.Status())
}

func (s *ModelProxy) HandleAdminGCPBillingPricingSync(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
		return
	}
	syncer := s.GCPBillingSyncer()
	if syncer == nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "gcp_billing_pricing_disabled", "GCP billing pricing sync is not enabled")
		return
	}
	err := syncer.SyncNow(r.Context())
	status := syncer.Status()
	if err != nil {
		s.emitControlPlaneAudit(r, "sync", "gcp_billing_pricing", "vertex", "error", map[string]any{
			"error": sanitizePublicErrorMessage(err.Error(), "sync failed"),
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  sanitizePublicErrorMessage(err.Error(), "GCP billing pricing sync failed"),
			"status": status,
		})
		return
	}
	s.emitControlPlaneAudit(r, "sync", "gcp_billing_pricing", "vertex", "success", map[string]any{
		"paired_models":               status.PairedModels,
		"derived_regional_multiplier": status.DerivedRegionalMultiplier,
		"regional_pricing_overrides":  status.RegionalPricingOverrides,
	})
	_ = writeJSON(w, status)
}

// --- Routing Cooldowns (/admin/api/routing/cooldowns, POST /admin/api/routing/cooldowns/clear) ---

type routingCooldownsResponse struct {
	Count     int                        `json:"count"`
	Cooldowns []routing.CooldownSnapshot `json:"cooldowns"`
}

func (s *ModelProxy) HandleAdminRoutingCooldowns(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}
	tracker := s.CooldownTracker()
	var snaps []routing.CooldownSnapshot
	if tracker != nil {
		snaps = tracker.Snapshot()
	}
	if snaps == nil {
		snaps = []routing.CooldownSnapshot{}
	}
	_ = writeJSON(w, routingCooldownsResponse{
		Count:     len(snaps),
		Cooldowns: snaps,
	})
}

func (s *ModelProxy) HandleAdminRoutingCooldownsClear(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
		return
	}

	var req struct {
		Provider string `json:"provider"`
		Region   string `json:"region"`
		Model    string `json:"model"`
	}
	bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
	if err != nil {
		writeBodyReadError(w, err)
		return
	}
	if len(strings.TrimSpace(string(bodyBytes))) > 0 {
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
			return
		}
	}

	hasFilter := req.Provider != "" || req.Region != "" || req.Model != ""
	tracker := s.CooldownTracker()
	var prevSnaps []routing.CooldownSnapshot
	if tracker != nil {
		prevSnaps = tracker.Snapshot()
		if hasFilter {
			for _, snap := range prevSnaps {
				if req.Provider != "" && snap.Provider != req.Provider {
					continue
				}
				if req.Region != "" && snap.Region != req.Region {
					continue
				}
				if req.Model != "" && snap.Model != req.Model {
					continue
				}
				if snap.Scope == routing.CooldownScopeAccount {
					tracker.RecordAccountSuccess(r.Context(), snap.Provider, snap.Region, snap.AccountID)
				} else {
					tracker.RecordSuccess(r.Context(), snap.Provider, snap.Region, snap.Model)
				}
			}
			if req.Provider != "" && req.Region != "" && req.Model != "" {
				tracker.Clear(req.Provider, req.Region, req.Model)
			}
		} else {
			for _, snap := range prevSnaps {
				if snap.Scope == routing.CooldownScopeAccount {
					tracker.RecordAccountSuccess(r.Context(), snap.Provider, snap.Region, snap.AccountID)
				} else {
					tracker.RecordSuccess(r.Context(), snap.Provider, snap.Region, snap.Model)
				}
			}
			tracker.ClearAll()
		}
	}

	if enabler, ok := s.stateManager.(state.EndpointEnabler); ok && enabler != nil {
		type enableTarget struct {
			provider string
			region   string
			model    string
		}
		seen := make(map[enableTarget]struct{})
		enableOnce := func(prov, reg, model string) {
			if prov == "" || reg == "" || model == "" {
				return
			}
			tgt := enableTarget{provider: prov, region: reg, model: model}
			if _, exists := seen[tgt]; exists {
				return
			}
			seen[tgt] = struct{}{}
			if err := enabler.Enable(r.Context(), prov, reg, model); err != nil && s.logger != nil {
				s.logger.Debugw("Failed to re-enable endpoint in state manager", "provider", prov, "region", reg, "model", model, "error", err)
			}
		}

		for _, snap := range prevSnaps {
			if req.Provider != "" && snap.Provider != req.Provider {
				continue
			}
			if req.Region != "" && snap.Region != req.Region {
				continue
			}
			if req.Model != "" && snap.Model != req.Model {
				continue
			}
			if snap.Model != "" {
				enableOnce(snap.Provider, snap.Region, snap.Model)
			}
		}

		if req.Provider != "" && req.Region != "" && req.Model != "" {
			enableOnce(req.Provider, req.Region, req.Model)
		}

		// Also re-enable matching active endpoint/model pairs (including rate_key aliases
		// and multi-account region#acct-N siblings) so stateManager.Disable never stays stuck.
		s.mutex.RLock()
		activeEndpoints := make([]provider.AiEndpoint, len(s.endpoints))
		copy(activeEndpoints, s.endpoints)
		var configuredTargets []enableTarget
		s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, baseReg string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
			if req.Provider != "" && providerName != req.Provider {
				return false
			}
			for _, ep := range activeEndpoints {
				if ep == nil || ep.Provider() != providerName {
					continue
				}
				epReg := ep.Region()
				if epReg != baseReg && !strings.HasPrefix(epReg, baseReg+"#acct-") {
					continue
				}
				if req.Region != "" && epReg != req.Region && baseReg != req.Region {
					continue
				}
				for _, m := range models {
					if m == nil {
						continue
					}
					rk := effectiveRateKey(m, m.Name)
					if req.Model != "" && m.Name != req.Model && rk != req.Model {
						continue
					}
					if m.Name != "" {
						configuredTargets = append(configuredTargets, enableTarget{provider: providerName, region: epReg, model: m.Name})
					}
					if rk != "" && rk != m.Name {
						configuredTargets = append(configuredTargets, enableTarget{provider: providerName, region: epReg, model: rk})
					}
				}
			}
			return false
		})
		s.mutex.RUnlock()

		for _, tgt := range configuredTargets {
			enableOnce(tgt.provider, tgt.region, tgt.model)
		}
	}

	s.emitControlPlaneAudit(r, "clear", "routing_cooldowns", req.Provider+"/"+req.Region+"/"+req.Model, "success", nil)

	remaining := 0
	if tracker != nil {
		remaining = len(tracker.Snapshot())
	}
	_ = writeJSON(w, map[string]any{
		"cleared":   true,
		"remaining": remaining,
	})
}

type routingCredentialsResponse struct {
	Pools map[string][]provider.CredentialSnapshot `json:"pools"`
	Count int                                      `json:"count"`
}

func credentialPoolKey(providerName, region string) string {
	prov := strings.TrimSpace(providerName)
	reg := strings.TrimSpace(region)
	if reg == "" || reg == prov {
		return prov
	}
	return prov + "/" + reg
}

// HandleAdminRoutingCredentials implements GET /admin/api/routing/credentials
// returning masked credential pool snapshots across all active CredentialPoolEndpoints.
// Raw API keys and proxy passwords are never exposed.
func (s *ModelProxy) HandleAdminRoutingCredentials(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}

	pools := make(map[string][]provider.CredentialSnapshot)
	totalCreds := 0
	for _, ep := range s.snapshotEndpoints() {
		if ep == nil {
			continue
		}
		poolEP, ok := unwrapEndpoint(ep).(*provider.CredentialPoolEndpoint)
		if !ok || poolEP == nil {
			continue
		}
		snaps := poolEP.Snapshot()
		if snaps == nil {
			snaps = []provider.CredentialSnapshot{}
		}
		key := credentialPoolKey(ep.Provider(), ep.Region())
		pools[key] = append(pools[key], snaps...)
		totalCreds += len(snaps)
	}

	_ = writeJSON(w, routingCredentialsResponse{
		Pools: pools,
		Count: totalCreds,
	})
}

// --- Payload Rules (/admin/api/payload-rules) ---

type payloadRulesResponse struct {
	Enabled   bool                 `json:"enabled"`
	RuleCount int                  `json:"rule_count"`
	Config    *payload.RulesConfig `json:"config,omitempty"`
}

func (s *ModelProxy) HandleAdminPayloadRules(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}
	eng := s.PayloadEngine()
	s.mutex.RLock()
	var cfgRules *payload.RulesConfig
	if s.config != nil {
		cfgRules = s.config.PayloadRules
	}
	s.mutex.RUnlock()

	if eng == nil {
		_ = writeJSON(w, payloadRulesResponse{
			Enabled:   false,
			RuleCount: 0,
			Config:    cfgRules,
		})
		return
	}
	_ = writeJSON(w, payloadRulesResponse{
		Enabled:   eng.Enabled(),
		RuleCount: eng.RuleCount(),
		Config:    cfgRules,
	})
}

// --- Consumer OAuth Pool (/admin/api/oauth-pool/* and /v1/oauth-pool/*) ---

func (s *ModelProxy) HandleOAuthPool(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if !auth.Enforce(s.RequirePermission(auth.PermOAuthManage), w, r) {
		return
	}

	subpath := r.URL.Path
	switch {
	case strings.HasPrefix(subpath, "/admin/api/oauth-pool"):
		subpath = strings.TrimPrefix(subpath, "/admin/api/oauth-pool")
	case strings.HasPrefix(subpath, "/v1/oauth-pool"):
		subpath = strings.TrimPrefix(subpath, "/v1/oauth-pool")
	}
	if subpath == "" {
		subpath = "/status"
	}

	pool := s.OAuthPool()
	if pool == nil || !pool.Enabled() {
		if subpath == "/status" && r.Method == http.MethodGet {
			_ = writeJSON(w, map[string]any{
				"enabled":         false,
				"accounts":        0,
				"total_accounts":  0,
				"active_accounts": 0,
				"providers":       map[string]any{},
			})
			return
		}
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "oauth_pool_disabled", "OAuth pool is disabled (set oauth_pool.enabled: true)")
		return
	}

	if isMutatingHTTPMethod(r.Method) {
		s.emitControlPlaneAudit(r, strings.ToLower(r.Method), "oauth_pool", subpath, "invoked", nil)
	}

	clone := r.Clone(r.Context())
	urlCopy := *r.URL
	urlCopy.Path = subpath
	urlCopy.RawPath = ""
	clone.URL = &urlCopy

	oauthpool.NewHandler(pool, s.logger).ServeHTTP(w, clone)
}

func slugifyIdentifier(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "org"
	}
	return out
}
