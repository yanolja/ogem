package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/store"
)

const (
	scimContentType = "application/scim+json"

	scimSchemaUser         = "urn:ietf:params:scim:schemas:core:2.0:User"
	scimSchemaGroup        = "urn:ietf:params:scim:schemas:core:2.0:Group"
	scimSchemaListResponse = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	scimSchemaPatchOp      = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	scimSchemaError        = "urn:ietf:params:scim:api:messages:2.0:Error"
	scimSchemaSPConfig     = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	scimSchemaResourceType = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	scimSchemaSchema       = "urn:ietf:params:scim:schemas:core:2.0:Schema"

	scimDeprovisionReason = "scim_deprovisioned"

	defaultSCIMPageCount = 100
	maxSCIMPageCount     = 200
	maxSCIMBodyBytes     = 1 << 20 // 1 MiB
	scimTokenRandomBytes = 32
)

// SCIMConfig configures the RFC 7643/7644 SCIM v2 provisioning server.
type SCIMConfig struct {
	Enabled            bool              `yaml:"enabled" json:"enabled"`
	StaticTokens       []string          `yaml:"static_tokens,omitempty" json:"-"`
	DefaultOrgID       string            `yaml:"default_org_id,omitempty" json:"default_org_id,omitempty"`
	AllowedDomains     []string          `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	AllowGroupRoleSync bool              `yaml:"allow_group_role_sync,omitempty" json:"allow_group_role_sync,omitempty"`
	GroupRoleMapping   map[string]string `yaml:"group_role_mapping,omitempty" json:"group_role_mapping,omitempty"`
}

// SCIMAuditEvent captures a provisioning or deprovisioning action performed via SCIM v2.
type SCIMAuditEvent struct {
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	OrgID        string         `json:"org_id,omitempty"`
	ActorID      string         `json:"actor_id,omitempty"`
	Details      map[string]any `json:"details,omitempty"`
}

// SCIMAuditFunc receives structured audit events emitted by SCIMHandler.
type SCIMAuditFunc func(ctx context.Context, event SCIMAuditEvent)

// SCIMErrorResponse is the RFC 7644 Section 3.12 error payload.
type SCIMErrorResponse struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	SCIMType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// SCIMListResponse is the RFC 7644 Section 3.4.2 paginated list response.
type SCIMListResponse struct {
	Schemas      []string `json:"schemas"`
	TotalResults int      `json:"totalResults"`
	StartIndex   int      `json:"startIndex"`
	ItemsPerPage int      `json:"itemsPerPage"`
	Resources    []any    `json:"Resources"`
}

// SCIMMeta holds RFC 7643 common resource metadata.
type SCIMMeta struct {
	ResourceType string `json:"resourceType"`
	Created      string `json:"created,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Location     string `json:"location,omitempty"`
}

// SCIMName holds structured name fields for a SCIM User.
type SCIMName struct {
	Formatted  string `json:"formatted,omitempty"`
	FamilyName string `json:"familyName,omitempty"`
	GivenName  string `json:"givenName,omitempty"`
}

// SCIMEmail holds a multi-valued email entry for a SCIM User.
type SCIMEmail struct {
	Value   string `json:"value"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

// SCIMRole holds a multi-valued role entry for a SCIM User.
type SCIMRole struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

// SCIMGroupRef references a SCIM Group from a SCIM User resource.
type SCIMGroupRef struct {
	Value   string `json:"value"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
}

// SCIMUser is the RFC 7643 Core User representation.
type SCIMUser struct {
	Schemas     []string       `json:"schemas"`
	ID          string         `json:"id,omitempty"`
	ExternalID  string         `json:"externalId,omitempty"`
	UserName    string         `json:"userName"`
	Name        *SCIMName      `json:"name,omitempty"`
	DisplayName string         `json:"displayName,omitempty"`
	Emails      []SCIMEmail    `json:"emails,omitempty"`
	Active      *bool          `json:"active,omitempty"`
	Groups      []SCIMGroupRef `json:"groups,omitempty"`
	Roles       []SCIMRole     `json:"roles,omitempty"`
	Meta        *SCIMMeta      `json:"meta,omitempty"`
}

// SCIMMember references a SCIM User inside a SCIM Group resource.
type SCIMMember struct {
	Value   string `json:"value"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
}

// SCIMGroup is the RFC 7643 Core Group representation mapped to store.Team.
type SCIMGroup struct {
	Schemas     []string     `json:"schemas"`
	ID          string       `json:"id,omitempty"`
	ExternalID  string       `json:"externalId,omitempty"`
	DisplayName string       `json:"displayName"`
	Members     []SCIMMember `json:"members"`
	Meta        *SCIMMeta    `json:"meta,omitempty"`
}

// SCIMPatchRequest represents an RFC 7644 Section 3.5.2 PATCH payload.
type SCIMPatchRequest struct {
	Schemas    []string            `json:"schemas"`
	Operations []SCIMPatchOpDetail `json:"Operations"`
}

// SCIMPatchOpDetail describes a single RFC 7644 PATCH operation.
type SCIMPatchOpDetail struct {
	Op    string          `json:"op"`
	Path  string          `json:"path,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

type scimAuthContext struct {
	actorID        string
	orgID          string
	allowedDomains map[string]struct{}
}

// SCIMHandler implements a full RFC 7643/7644 SCIM v2 HTTP handler backed by store.Store.
type SCIMHandler struct {
	cfg              SCIMConfig
	store            *store.Store
	revokeSessions   func(userID string)
	auditFn          SCIMAuditFunc
	logger           *zap.SugaredLogger
	staticTokens     []string
	allowedDomains   map[string]struct{}
	groupRoleMapping map[string]RBACRole
}

// HashSCIMToken returns the lowercase hex-encoded SHA-256 hash of raw.
func HashSCIMToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// GenerateSCIMToken generates a cryptographically random SCIM v2 bearer token
// and its corresponding SHA-256 hex digest for storage in store.SCIMTokenRecord.
func GenerateSCIMToken() (raw, hash string, err error) {
	buf := make([]byte, scimTokenRandomBytes)
	if _, err = io.ReadFull(rand.Reader, buf); err != nil {
		return "", "", fmt.Errorf("auth: generate scim token: %w", err)
	}
	raw = "scim_" + base64.RawURLEncoding.EncodeToString(buf)
	hash = HashSCIMToken(raw)
	return raw, hash, nil
}

// NewSCIMHandler constructs a SCIM v2 provisioning handler.
// revokeSessions is called whenever a user is deactivated or deleted (compatible with
// wrapping security.SessionManager.RevokeUserSessions). auditFn and logger are optional.
func NewSCIMHandler(
	cfg SCIMConfig,
	st *store.Store,
	revokeSessions func(userID string),
	auditFn SCIMAuditFunc,
	logger *zap.SugaredLogger,
) *SCIMHandler {
	staticTokens := cleanNonEmptyStrings(cfg.StaticTokens)
	allowedDomains := normalizeDomainSet(cfg.AllowedDomains)

	var groupRoleMapping map[string]RBACRole
	if len(cfg.GroupRoleMapping) > 0 {
		groupRoleMapping = make(map[string]RBACRole, len(cfg.GroupRoleMapping))
		for grp, rawRole := range cfg.GroupRoleMapping {
			k := strings.ToLower(strings.TrimSpace(grp))
			if k == "" {
				continue
			}
			if role, ok := ParseRBACRole(rawRole); ok {
				groupRoleMapping[k] = role
			}
		}
	}

	return &SCIMHandler{
		cfg:              cfg,
		store:            st,
		revokeSessions:   revokeSessions,
		auditFn:          auditFn,
		logger:           logger,
		staticTokens:     staticTokens,
		allowedDomains:   allowedDomains,
		groupRoleMapping: groupRoleMapping,
	}
}

// Enabled reports whether SCIM provisioning is marked enabled in configuration.
func (h *SCIMHandler) Enabled() bool {
	return h != nil && h.cfg.Enabled
}

// RegisterRoutes registers all SCIM v2 endpoints onto mux under /scim/v2/.
func (h *SCIMHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil || h == nil {
		return
	}
	mux.Handle("/scim/v2/", h)
	mux.Handle("/scim/v2", h)
}

// ServeHTTP handles all RFC 7644 SCIM v2 requests.
func (h *SCIMHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h == nil {
		writeSCIMError(w, http.StatusServiceUnavailable, "", "SCIM handler is not initialized")
		return
	}

	authCtx, ok := h.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		writeSCIMError(w, http.StatusUnauthorized, "", "invalid or missing SCIM bearer token")
		return
	}

	subpath, validPrefix := extractSCIMSubpath(r.URL.Path)
	if !validPrefix {
		writeSCIMError(w, http.StatusNotFound, "", "SCIM endpoint not found")
		return
	}

	switch {
	case subpath == "/ServiceProviderConfig":
		if r.Method != http.MethodGet {
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
			return
		}
		h.handleServiceProviderConfig(w)
		return

	case subpath == "/ResourceTypes":
		if r.Method != http.MethodGet {
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
			return
		}
		h.handleResourceTypes(w, "")
		return

	case strings.HasPrefix(subpath, "/ResourceTypes/"):
		if r.Method != http.MethodGet {
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
			return
		}
		id := strings.TrimPrefix(subpath, "/ResourceTypes/")
		h.handleResourceTypes(w, id)
		return

	case subpath == "/Schemas":
		if r.Method != http.MethodGet {
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
			return
		}
		h.handleSchemas(w, "")
		return

	case strings.HasPrefix(subpath, "/Schemas/"):
		if r.Method != http.MethodGet {
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
			return
		}
		id := strings.TrimPrefix(subpath, "/Schemas/")
		h.handleSchemas(w, id)
		return
	}

	if h.store == nil {
		writeSCIMError(w, http.StatusServiceUnavailable, "", "SCIM persistence store is not configured")
		return
	}

	switch {
	case subpath == "/Users":
		switch r.Method {
		case http.MethodGet:
			h.handleListUsers(w, r, authCtx)
		case http.MethodPost:
			h.handleCreateUser(w, r, authCtx)
		default:
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
		}

	case strings.HasPrefix(subpath, "/Users/"):
		id, err := decodeSCIMPathID(strings.TrimPrefix(subpath, "/Users/"))
		if err != nil {
			writeSCIMError(w, http.StatusBadRequest, "invalidPath", err.Error())
			return
		}
		switch r.Method {
		case http.MethodGet:
			h.handleGetUser(w, r, authCtx, id)
		case http.MethodPut:
			h.handleReplaceUser(w, r, authCtx, id)
		case http.MethodPatch:
			h.handlePatchUser(w, r, authCtx, id)
		case http.MethodDelete:
			h.handleDeleteUser(w, r, authCtx, id)
		default:
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
		}

	case subpath == "/Groups":
		switch r.Method {
		case http.MethodGet:
			h.handleListGroups(w, r, authCtx)
		case http.MethodPost:
			h.handleCreateGroup(w, r, authCtx)
		default:
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
		}

	case strings.HasPrefix(subpath, "/Groups/"):
		id, err := decodeSCIMPathID(strings.TrimPrefix(subpath, "/Groups/"))
		if err != nil {
			writeSCIMError(w, http.StatusBadRequest, "invalidPath", err.Error())
			return
		}
		switch r.Method {
		case http.MethodGet:
			h.handleGetGroup(w, r, authCtx, id)
		case http.MethodPut:
			h.handleReplaceGroup(w, r, authCtx, id)
		case http.MethodPatch:
			h.handlePatchGroup(w, r, authCtx, id)
		case http.MethodDelete:
			h.handleDeleteGroup(w, r, authCtx, id)
		default:
			writeSCIMError(w, http.StatusMethodNotAllowed, "", "method not allowed")
		}

	default:
		writeSCIMError(w, http.StatusNotFound, "", "SCIM resource not found")
	}
}

func (h *SCIMHandler) authenticate(r *http.Request) (scimAuthContext, bool) {
	token, state := parseBearerToken(r)
	if state != bearerPresent || token == "" {
		return scimAuthContext{}, false
	}

	// Constant-time comparison against every configured static token.
	matchedStatic := false
	tokenBytes := []byte(token)
	for _, candidate := range h.staticTokens {
		if subtle.ConstantTimeCompare(tokenBytes, []byte(candidate)) == 1 {
			matchedStatic = true
		}
	}
	if matchedStatic {
		return scimAuthContext{
			actorID:        "scim-static",
			orgID:          strings.TrimSpace(h.cfg.DefaultOrgID),
			allowedDomains: h.allowedDomains,
		}, true
	}

	if h.store == nil {
		return scimAuthContext{}, false
	}

	tokenHash := HashSCIMToken(token)
	rec, err := h.store.GetSCIMTokenByHash(r.Context(), tokenHash)
	if err != nil || rec == nil || !rec.Active {
		return scimAuthContext{}, false
	}
	if touchErr := h.store.TouchSCIMToken(r.Context(), rec.ID, time.Now().UTC()); touchErr != nil && h.logger != nil {
		h.logger.Warnw("failed to update SCIM token last_used_at", "token_id", rec.ID, "error", touchErr)
	}

	orgID := strings.TrimSpace(rec.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(h.cfg.DefaultOrgID)
	}

	tokenDomains := normalizeDomainSet(rec.AllowedDomains)
	effectiveDomains := intersectDomainSets(h.allowedDomains, tokenDomains)

	return scimAuthContext{
		actorID:        "scim-token:" + rec.ID,
		orgID:          orgID,
		allowedDomains: effectiveDomains,
	}, true
}

func (h *SCIMHandler) handleServiceProviderConfig(w http.ResponseWriter) {
	payload := map[string]any{
		"schemas": []string{scimSchemaSPConfig},
		"patch": map[string]any{
			"supported": true,
		},
		"bulk": map[string]any{
			"supported":      false,
			"maxOperations":  0,
			"maxPayloadSize": 0,
		},
		"filter": map[string]any{
			"supported":  true,
			"maxResults": maxSCIMPageCount,
		},
		"changePassword": map[string]any{
			"supported": false,
		},
		"sort": map[string]any{
			"supported": false,
		},
		"etag": map[string]any{
			"supported": false,
		},
		"authenticationSchemes": []map[string]any{
			{
				"type":        "oauthbearertoken",
				"name":        "OAuth Bearer Token",
				"description": "Authentication scheme using the HTTP Bearer token standard",
				"primary":     true,
			},
		},
		"meta": SCIMMeta{
			ResourceType: "ServiceProviderConfig",
			Location:     "/scim/v2/ServiceProviderConfig",
		},
	}
	writeSCIMJSON(w, http.StatusOK, payload)
}

func (h *SCIMHandler) handleResourceTypes(w http.ResponseWriter, id string) {
	userRT := map[string]any{
		"schemas":     []string{scimSchemaResourceType},
		"id":          "User",
		"name":        "User",
		"endpoint":    "/Users",
		"description": "User Account",
		"schema":      scimSchemaUser,
		"meta": SCIMMeta{
			ResourceType: "ResourceType",
			Location:     "/scim/v2/ResourceTypes/User",
		},
	}
	groupRT := map[string]any{
		"schemas":     []string{scimSchemaResourceType},
		"id":          "Group",
		"name":        "Group",
		"endpoint":    "/Groups",
		"description": "Group",
		"schema":      scimSchemaGroup,
		"meta": SCIMMeta{
			ResourceType: "ResourceType",
			Location:     "/scim/v2/ResourceTypes/Group",
		},
	}

	if id != "" {
		switch {
		case strings.EqualFold(id, "User"):
			writeSCIMJSON(w, http.StatusOK, userRT)
		case strings.EqualFold(id, "Group"):
			writeSCIMJSON(w, http.StatusOK, groupRT)
		default:
			writeSCIMError(w, http.StatusNotFound, "", "resource type not found")
		}
		return
	}

	writeSCIMJSON(w, http.StatusOK, SCIMListResponse{
		Schemas:      []string{scimSchemaListResponse},
		TotalResults: 2,
		StartIndex:   1,
		ItemsPerPage: 2,
		Resources:    []any{userRT, groupRT},
	})
}

func (h *SCIMHandler) handleSchemas(w http.ResponseWriter, id string) {
	userSchema := map[string]any{
		"schemas":     []string{scimSchemaSchema},
		"id":          scimSchemaUser,
		"name":        "User",
		"description": "User Account",
		"attributes": []map[string]any{
			{"name": "userName", "type": "string", "multiValued": false, "required": true, "caseExact": false, "mutability": "readWrite", "uniqueness": "server"},
			{"name": "externalId", "type": "string", "multiValued": false, "required": false, "caseExact": true, "mutability": "readWrite"},
			{"name": "displayName", "type": "string", "multiValued": false, "required": false, "caseExact": false, "mutability": "readWrite"},
			{"name": "name", "type": "complex", "multiValued": false, "required": false, "mutability": "readWrite"},
			{"name": "emails", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite"},
			{"name": "active", "type": "boolean", "multiValued": false, "required": false, "mutability": "readWrite"},
			{"name": "groups", "type": "complex", "multiValued": true, "required": false, "mutability": "readOnly"},
			{"name": "roles", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite"},
		},
		"meta": SCIMMeta{
			ResourceType: "Schema",
			Location:     "/scim/v2/Schemas/" + scimSchemaUser,
		},
	}
	groupSchema := map[string]any{
		"schemas":     []string{scimSchemaSchema},
		"id":          scimSchemaGroup,
		"name":        "Group",
		"description": "Group",
		"attributes": []map[string]any{
			{"name": "displayName", "type": "string", "multiValued": false, "required": true, "caseExact": false, "mutability": "readWrite"},
			{"name": "externalId", "type": "string", "multiValued": false, "required": false, "caseExact": true, "mutability": "readWrite"},
			{"name": "members", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite"},
		},
		"meta": SCIMMeta{
			ResourceType: "Schema",
			Location:     "/scim/v2/Schemas/" + scimSchemaGroup,
		},
	}

	if id != "" {
		switch id {
		case scimSchemaUser:
			writeSCIMJSON(w, http.StatusOK, userSchema)
		case scimSchemaGroup:
			writeSCIMJSON(w, http.StatusOK, groupSchema)
		default:
			writeSCIMError(w, http.StatusNotFound, "", "schema not found")
		}
		return
	}

	writeSCIMJSON(w, http.StatusOK, SCIMListResponse{
		Schemas:      []string{scimSchemaListResponse},
		TotalResults: 2,
		StartIndex:   1,
		ItemsPerPage: 2,
		Resources:    []any{userSchema, groupSchema},
	})
}

// --- Users ---

func (h *SCIMHandler) handleListUsers(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext) {
	ctx := r.Context()
	startIndex, count := parseSCIMPagination(r)
	rawFilter := strings.TrimSpace(r.URL.Query().Get("filter"))

	var filterExpr scimFilterNode
	if rawFilter != "" {
		parsed, err := parseSCIMFilter(rawFilter)
		if err != nil {
			writeSCIMError(w, http.StatusBadRequest, "invalidFilter", err.Error())
			return
		}
		filterExpr = parsed
	}

	users, _, err := h.store.ListUsers(ctx, store.UserFilter{OrgID: authCtx.orgID})
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to list users")
		return
	}

	teamNames := h.loadTeamNamesMap(ctx, authCtx.orgID)
	matched := make([]SCIMUser, 0, len(users))
	for _, u := range users {
		scimU := h.userToSCIM(u, teamNames)
		if filterExpr == nil || filterExpr.evalUser(&scimU) {
			matched = append(matched, scimU)
		}
	}

	total := len(matched)
	page := paginateSCIMSlice(matched, startIndex, count)
	resources := make([]any, 0, len(page))
	for i := range page {
		resources = append(resources, page[i])
	}

	writeSCIMJSON(w, http.StatusOK, SCIMListResponse{
		Schemas:      []string{scimSchemaListResponse},
		TotalResults: total,
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *SCIMHandler) handleCreateUser(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext) {
	ctx := r.Context()
	var req SCIMUser
	if err := decodeSCIMJSON(r, &req); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}

	email := extractSCIMUserEmail(&req)
	if email == "" {
		writeSCIMError(w, http.StatusBadRequest, "invalidValue", "userName or emails.value is required")
		return
	}
	if !isDomainAllowed(email, authCtx.allowedDomains) {
		writeSCIMError(w, http.StatusForbidden, "invalidValue", "user email domain is not allowed")
		return
	}

	if existing, err := h.store.GetUserByEmail(ctx, email); err == nil && existing != nil {
		writeSCIMError(w, http.StatusConflict, "uniqueness", "a user with this email already exists")
		return
	}

	active := true
	if req.Active != nil {
		active = *req.Active
	}
	status := "active"
	if !active {
		status = "inactive"
	}

	displayName := extractSCIMUserDisplayName(&req)
	role := string(RBACViewer)
	if h.cfg.AllowGroupRoleSync {
		if synced, ok := extractSCIMRole(req.Roles); ok {
			role = string(synced)
		}
	}

	meta := make(map[string]string)
	if ext := strings.TrimSpace(req.ExternalID); ext != "" {
		meta["scim_external_id"] = ext
	}
	if un := strings.TrimSpace(req.UserName); un != "" {
		meta["scim_username"] = un
	}
	if req.Name != nil {
		if gn := strings.TrimSpace(req.Name.GivenName); gn != "" {
			meta["given_name"] = gn
		}
		if fn := strings.TrimSpace(req.Name.FamilyName); fn != "" {
			meta["family_name"] = fn
		}
	}

	user := &store.User{
		OrgID:    authCtx.orgID,
		Email:    email,
		Name:     displayName,
		Role:     role,
		SSOSub:   strings.TrimSpace(req.ExternalID),
		Status:   status,
		Metadata: meta,
	}

	if err := h.store.CreateUser(ctx, user); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeSCIMError(w, http.StatusConflict, "uniqueness", "a user with this email already exists")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to create user")
		return
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.user.create",
		ResourceType: "User",
		ResourceID:   user.ID,
		OrgID:        user.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"email":  user.Email,
			"active": active,
		},
	})

	scimResp := h.userToSCIM(user, nil)
	w.Header().Set("Location", "/scim/v2/Users/"+user.ID)
	writeSCIMJSON(w, http.StatusCreated, scimResp)
}

func (h *SCIMHandler) handleGetUser(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	user, err := h.store.GetUser(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "user not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to get user")
		return
	}
	if !orgScopeAllows(authCtx.orgID, user.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "user not found")
		return
	}

	teamNames := h.loadTeamNamesMap(ctx, authCtx.orgID)
	writeSCIMJSON(w, http.StatusOK, h.userToSCIM(user, teamNames))
}

func (h *SCIMHandler) handleReplaceUser(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	existing, err := h.store.GetUser(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "user not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load user")
		return
	}
	if !orgScopeAllows(authCtx.orgID, existing.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "user not found")
		return
	}

	var req SCIMUser
	if err := decodeSCIMJSON(r, &req); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}

	email := extractSCIMUserEmail(&req)
	if email == "" {
		writeSCIMError(w, http.StatusBadRequest, "invalidValue", "userName or emails.value is required")
		return
	}
	if !isDomainAllowed(email, authCtx.allowedDomains) {
		writeSCIMError(w, http.StatusForbidden, "invalidValue", "user email domain is not allowed")
		return
	}

	active := true
	if req.Active != nil {
		active = *req.Active
	}

	existing.Email = email
	existing.Name = extractSCIMUserDisplayName(&req)
	existing.SSOSub = strings.TrimSpace(req.ExternalID)
	if active {
		existing.Status = "active"
	} else {
		existing.Status = "inactive"
	}
	if h.cfg.AllowGroupRoleSync {
		if synced, ok := extractSCIMRole(req.Roles); ok {
			existing.Role = string(synced)
		}
	}

	if existing.Metadata == nil {
		existing.Metadata = make(map[string]string)
	}
	setOrDeleteMeta(existing.Metadata, "scim_external_id", strings.TrimSpace(req.ExternalID))
	setOrDeleteMeta(existing.Metadata, "scim_username", strings.TrimSpace(req.UserName))
	if req.Name != nil {
		setOrDeleteMeta(existing.Metadata, "given_name", strings.TrimSpace(req.Name.GivenName))
		setOrDeleteMeta(existing.Metadata, "family_name", strings.TrimSpace(req.Name.FamilyName))
	} else {
		delete(existing.Metadata, "given_name")
		delete(existing.Metadata, "family_name")
	}

	if err := h.store.UpdateUser(ctx, existing); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeSCIMError(w, http.StatusConflict, "uniqueness", "a user with this email already exists")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to update user")
		return
	}

	var blockedKeys int64
	if !active {
		blockedKeys = h.deprovisionUserCredentials(ctx, existing.ID)
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.user.replace",
		ResourceType: "User",
		ResourceID:   existing.ID,
		OrgID:        existing.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"email":         existing.Email,
			"active":        active,
			"deprovisioned": !active,
			"blocked_keys":  blockedKeys,
		},
	})

	teamNames := h.loadTeamNamesMap(ctx, authCtx.orgID)
	writeSCIMJSON(w, http.StatusOK, h.userToSCIM(existing, teamNames))
}

func (h *SCIMHandler) handlePatchUser(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	user, err := h.store.GetUser(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "user not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load user")
		return
	}
	if !orgScopeAllows(authCtx.orgID, user.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "user not found")
		return
	}

	var patch SCIMPatchRequest
	if err := decodeSCIMJSON(r, &patch); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}
	if len(patch.Operations) == 0 {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", "Operations must not be empty")
		return
	}

	if user.Metadata == nil {
		user.Metadata = make(map[string]string)
	}

	deactivated := false
	for _, op := range patch.Operations {
		opName := strings.ToLower(strings.TrimSpace(op.Op))
		if opName != "add" && opName != "replace" && opName != "remove" {
			writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", op.Op))
			return
		}
		deact, statusCode, scimType, patchErr := h.applyUserPatchOp(user, opName, strings.TrimSpace(op.Path), op.Value)
		if patchErr != nil {
			writeSCIMError(w, statusCode, scimType, patchErr.Error())
			return
		}
		if deact {
			deactivated = true
		}
	}

	if !isDomainAllowed(user.Email, authCtx.allowedDomains) {
		writeSCIMError(w, http.StatusForbidden, "invalidValue", "user email domain is not allowed")
		return
	}

	if err := h.store.UpdateUser(ctx, user); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeSCIMError(w, http.StatusConflict, "uniqueness", "a user with this email already exists")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to update user")
		return
	}

	var blockedKeys int64
	if deactivated {
		blockedKeys = h.deprovisionUserCredentials(ctx, user.ID)
	}

	action := "scim.user.patch"
	if deactivated {
		action = "scim.user.deprovision"
	}
	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       action,
		ResourceType: "User",
		ResourceID:   user.ID,
		OrgID:        user.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"email":         user.Email,
			"status":        user.Status,
			"deprovisioned": deactivated,
			"blocked_keys":  blockedKeys,
		},
	})

	teamNames := h.loadTeamNamesMap(ctx, authCtx.orgID)
	writeSCIMJSON(w, http.StatusOK, h.userToSCIM(user, teamNames))
}

func (h *SCIMHandler) applyUserPatchOp(
	user *store.User,
	op string,
	path string,
	rawVal json.RawMessage,
) (deactivated bool, errStatus int, scimType string, err error) {
	if path == "" {
		if op == "remove" {
			return false, http.StatusBadRequest, "noTarget", errors.New("remove operation requires a path")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(rawVal, &obj); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("patch operation without path requires a JSON object value")
		}
		for k, v := range obj {
			deact, st, stype, subErr := h.applyUserPatchOp(user, op, k, v)
			if subErr != nil {
				return false, st, stype, subErr
			}
			if deact {
				deactivated = true
			}
		}
		return deactivated, 0, "", nil
	}

	lowerPath := strings.ToLower(path)
	switch {
	case lowerPath == "active":
		if op == "remove" {
			user.Status = "inactive"
			return true, 0, "", nil
		}
		active, ok := parseSCIMBool(rawVal)
		if !ok {
			return false, http.StatusBadRequest, "invalidValue", errors.New("active must be a boolean")
		}
		if active {
			user.Status = "active"
			return false, 0, "", nil
		}
		user.Status = "inactive"
		return true, 0, "", nil

	case lowerPath == "username":
		if op == "remove" {
			return false, http.StatusBadRequest, "mutability", errors.New("userName cannot be removed")
		}
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil || strings.TrimSpace(s) == "" {
			return false, http.StatusBadRequest, "invalidValue", errors.New("userName must be a non-empty string")
		}
		s = strings.TrimSpace(s)
		user.Metadata["scim_username"] = s
		if strings.Contains(s, "@") {
			user.Email = strings.ToLower(s)
		}
		return false, 0, "", nil

	case lowerPath == "externalid":
		if op == "remove" {
			user.SSOSub = ""
			delete(user.Metadata, "scim_external_id")
			return false, 0, "", nil
		}
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("externalId must be a string")
		}
		s = strings.TrimSpace(s)
		user.SSOSub = s
		setOrDeleteMeta(user.Metadata, "scim_external_id", s)
		return false, 0, "", nil

	case lowerPath == "displayname" || lowerPath == "name.formatted":
		if op == "remove" {
			user.Name = ""
			return false, 0, "", nil
		}
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("displayName must be a string")
		}
		user.Name = strings.TrimSpace(s)
		return false, 0, "", nil

	case lowerPath == "name.givenname":
		if op == "remove" {
			delete(user.Metadata, "given_name")
		} else {
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				return false, http.StatusBadRequest, "invalidValue", errors.New("name.givenName must be a string")
			}
			setOrDeleteMeta(user.Metadata, "given_name", strings.TrimSpace(s))
		}
		rebuildUserNameFromParts(user)
		return false, 0, "", nil

	case lowerPath == "name.familyname":
		if op == "remove" {
			delete(user.Metadata, "family_name")
		} else {
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				return false, http.StatusBadRequest, "invalidValue", errors.New("name.familyName must be a string")
			}
			setOrDeleteMeta(user.Metadata, "family_name", strings.TrimSpace(s))
		}
		rebuildUserNameFromParts(user)
		return false, 0, "", nil

	case lowerPath == "name":
		if op == "remove" {
			user.Name = ""
			delete(user.Metadata, "given_name")
			delete(user.Metadata, "family_name")
			return false, 0, "", nil
		}
		var n SCIMName
		if err := json.Unmarshal(rawVal, &n); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("name must be a valid complex object")
		}
		setOrDeleteMeta(user.Metadata, "given_name", strings.TrimSpace(n.GivenName))
		setOrDeleteMeta(user.Metadata, "family_name", strings.TrimSpace(n.FamilyName))
		if f := strings.TrimSpace(n.Formatted); f != "" {
			user.Name = f
		} else {
			rebuildUserNameFromParts(user)
		}
		return false, 0, "", nil

	case lowerPath == "emails" || lowerPath == "emails.value" || strings.HasPrefix(lowerPath, "emails["):
		if op == "remove" {
			return false, http.StatusBadRequest, "mutability", errors.New("primary email cannot be removed")
		}
		email, ok := extractEmailFromRawPatch(rawVal)
		if !ok || email == "" {
			return false, http.StatusBadRequest, "invalidValue", errors.New("invalid email value")
		}
		user.Email = strings.ToLower(strings.TrimSpace(email))
		return false, 0, "", nil

	case lowerPath == "roles":
		if !h.cfg.AllowGroupRoleSync {
			return false, 0, "", nil
		}
		if op == "remove" {
			user.Role = string(RBACViewer)
			return false, 0, "", nil
		}
		var roles []SCIMRole
		if err := json.Unmarshal(rawVal, &roles); err == nil {
			if r, ok := extractSCIMRole(roles); ok {
				user.Role = string(r)
			}
			return false, 0, "", nil
		}
		var single string
		if err := json.Unmarshal(rawVal, &single); err == nil {
			if r, ok := ParseRBACRole(single); ok {
				user.Role = string(r)
			}
			return false, 0, "", nil
		}
		return false, http.StatusBadRequest, "invalidValue", errors.New("invalid roles value")

	default:
		// Ignore non-core extension attributes gracefully unless path is clearly malformed.
		return false, 0, "", nil
	}
}

func (h *SCIMHandler) handleDeleteUser(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	user, err := h.store.GetUser(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "user not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load user")
		return
	}
	if !orgScopeAllows(authCtx.orgID, user.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "user not found")
		return
	}

	// Revoke sessions and block virtual keys BEFORE deleting the user row,
	// because virtual_keys.user_id uses ON DELETE SET NULL.
	blockedKeys := h.deprovisionUserCredentials(ctx, user.ID)

	if err := h.store.DeleteUser(ctx, user.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "user not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to delete user")
		return
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.user.delete",
		ResourceType: "User",
		ResourceID:   user.ID,
		OrgID:        user.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"email":         user.Email,
			"deprovisioned": true,
			"blocked_keys":  blockedKeys,
		},
	})

	w.WriteHeader(http.StatusNoContent)
}

func (h *SCIMHandler) deprovisionUserCredentials(ctx context.Context, userID string) int64 {
	var blocked int64
	if h.store != nil {
		var err error
		blocked, err = h.store.BlockUserVirtualKeys(ctx, userID, scimDeprovisionReason)
		if err != nil && h.logger != nil {
			h.logger.Errorw("failed to block virtual keys for SCIM deprovisioned user", "user_id", userID, "error", err)
		}
	}
	if h.revokeSessions != nil {
		h.revokeSessions(userID)
	}
	return blocked
}

// --- Groups (mapped to store.Team) ---

func (h *SCIMHandler) handleListGroups(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext) {
	ctx := r.Context()
	startIndex, count := parseSCIMPagination(r)
	rawFilter := strings.TrimSpace(r.URL.Query().Get("filter"))

	var filterExpr scimFilterNode
	if rawFilter != "" {
		parsed, err := parseSCIMFilter(rawFilter)
		if err != nil {
			writeSCIMError(w, http.StatusBadRequest, "invalidFilter", err.Error())
			return
		}
		filterExpr = parsed
	}

	teams, _, err := h.store.ListTeams(ctx, store.TeamFilter{OrgID: authCtx.orgID})
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to list groups")
		return
	}

	matched := make([]SCIMGroup, 0, len(teams))
	for _, team := range teams {
		grp, gErr := h.teamToSCIMGroup(ctx, team)
		if gErr != nil {
			writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group members")
			return
		}
		if filterExpr == nil || filterExpr.evalGroup(&grp) {
			matched = append(matched, grp)
		}
	}

	total := len(matched)
	page := paginateSCIMSlice(matched, startIndex, count)
	resources := make([]any, 0, len(page))
	for i := range page {
		resources = append(resources, page[i])
	}

	writeSCIMJSON(w, http.StatusOK, SCIMListResponse{
		Schemas:      []string{scimSchemaListResponse},
		TotalResults: total,
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	})
}

func (h *SCIMHandler) handleCreateGroup(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext) {
	ctx := r.Context()
	var req SCIMGroup
	if err := decodeSCIMJSON(r, &req); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		writeSCIMError(w, http.StatusBadRequest, "invalidValue", "displayName is required")
		return
	}

	existingTeams, _, err := h.store.ListTeams(ctx, store.TeamFilter{OrgID: authCtx.orgID})
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to check existing groups")
		return
	}
	for _, t := range existingTeams {
		if strings.EqualFold(t.Name, displayName) {
			writeSCIMError(w, http.StatusConflict, "uniqueness", "a group with this displayName already exists")
			return
		}
	}

	meta := make(map[string]string)
	if ext := strings.TrimSpace(req.ExternalID); ext != "" {
		meta["scim_external_id"] = ext
	}

	team := &store.Team{
		OrgID:    authCtx.orgID,
		Name:     displayName,
		Status:   "active",
		Metadata: meta,
	}
	if err := h.store.CreateTeam(ctx, team); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeSCIMError(w, http.StatusConflict, "uniqueness", "group already exists")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to create group")
		return
	}

	if len(req.Members) > 0 {
		memberIDs := extractMemberIDs(req.Members)
		if err := h.addMembersToTeam(ctx, authCtx, team, memberIDs); err != nil {
			writeSCIMError(w, http.StatusBadRequest, "invalidValue", err.Error())
			return
		}
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.group.create",
		ResourceType: "Group",
		ResourceID:   team.ID,
		OrgID:        team.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"display_name": team.Name,
			"member_count": len(req.Members),
		},
	})

	grp, err := h.teamToSCIMGroup(ctx, team)
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to build group response")
		return
	}
	w.Header().Set("Location", "/scim/v2/Groups/"+team.ID)
	writeSCIMJSON(w, http.StatusCreated, grp)
}

func (h *SCIMHandler) handleGetGroup(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	team, err := h.store.GetTeam(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "group not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if !orgScopeAllows(authCtx.orgID, team.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "group not found")
		return
	}

	grp, err := h.teamToSCIMGroup(ctx, team)
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group members")
		return
	}
	writeSCIMJSON(w, http.StatusOK, grp)
}

func (h *SCIMHandler) handleReplaceGroup(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	team, err := h.store.GetTeam(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "group not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if !orgScopeAllows(authCtx.orgID, team.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "group not found")
		return
	}

	var req SCIMGroup
	if err := decodeSCIMJSON(r, &req); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		writeSCIMError(w, http.StatusBadRequest, "invalidValue", "displayName is required")
		return
	}

	team.Name = displayName
	if team.Metadata == nil {
		team.Metadata = make(map[string]string)
	}
	setOrDeleteMeta(team.Metadata, "scim_external_id", strings.TrimSpace(req.ExternalID))

	if err := h.store.UpdateTeam(ctx, team); err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to update group")
		return
	}

	if err := h.replaceTeamMembers(ctx, authCtx, team, extractMemberIDs(req.Members)); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidValue", err.Error())
		return
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.group.replace",
		ResourceType: "Group",
		ResourceID:   team.ID,
		OrgID:        team.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"display_name": team.Name,
			"member_count": len(req.Members),
		},
	})

	grp, err := h.teamToSCIMGroup(ctx, team)
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to build group response")
		return
	}
	writeSCIMJSON(w, http.StatusOK, grp)
}

func (h *SCIMHandler) handlePatchGroup(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	team, err := h.store.GetTeam(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "group not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if !orgScopeAllows(authCtx.orgID, team.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "group not found")
		return
	}

	var patch SCIMPatchRequest
	if err := decodeSCIMJSON(r, &patch); err != nil {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}
	if len(patch.Operations) == 0 {
		writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", "Operations must not be empty")
		return
	}

	if team.Metadata == nil {
		team.Metadata = make(map[string]string)
	}

	teamModified := false
	for _, op := range patch.Operations {
		opName := strings.ToLower(strings.TrimSpace(op.Op))
		if opName != "add" && opName != "replace" && opName != "remove" {
			writeSCIMError(w, http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", op.Op))
			return
		}
		modified, statusCode, scimType, patchErr := h.applyGroupPatchOp(ctx, authCtx, team, opName, strings.TrimSpace(op.Path), op.Value)
		if patchErr != nil {
			writeSCIMError(w, statusCode, scimType, patchErr.Error())
			return
		}
		if modified {
			teamModified = true
		}
	}

	if teamModified {
		if err := h.store.UpdateTeam(ctx, team); err != nil {
			writeSCIMError(w, http.StatusInternalServerError, "", "failed to update group")
			return
		}
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.group.patch",
		ResourceType: "Group",
		ResourceID:   team.ID,
		OrgID:        team.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"display_name": team.Name,
			"operations":   len(patch.Operations),
		},
	})

	grp, err := h.teamToSCIMGroup(ctx, team)
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to build group response")
		return
	}
	writeSCIMJSON(w, http.StatusOK, grp)
}

func (h *SCIMHandler) applyGroupPatchOp(
	ctx context.Context,
	authCtx scimAuthContext,
	team *store.Team,
	op string,
	path string,
	rawVal json.RawMessage,
) (teamModified bool, errStatus int, scimType string, err error) {
	if path == "" {
		if op == "remove" {
			return false, http.StatusBadRequest, "noTarget", errors.New("remove operation requires a path")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(rawVal, &obj); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("patch operation without path requires a JSON object value")
		}
		for k, v := range obj {
			mod, st, stype, subErr := h.applyGroupPatchOp(ctx, authCtx, team, op, k, v)
			if subErr != nil {
				return false, st, stype, subErr
			}
			if mod {
				teamModified = true
			}
		}
		return teamModified, 0, "", nil
	}

	lowerPath := strings.ToLower(path)
	switch {
	case lowerPath == "displayname":
		if op == "remove" {
			return false, http.StatusBadRequest, "mutability", errors.New("displayName cannot be removed")
		}
		var name string
		if err := json.Unmarshal(rawVal, &name); err != nil || strings.TrimSpace(name) == "" {
			return false, http.StatusBadRequest, "invalidValue", errors.New("displayName must be a non-empty string")
		}
		team.Name = strings.TrimSpace(name)
		return true, 0, "", nil

	case lowerPath == "externalid":
		if op == "remove" {
			delete(team.Metadata, "scim_external_id")
			return true, 0, "", nil
		}
		var ext string
		if err := json.Unmarshal(rawVal, &ext); err != nil {
			return false, http.StatusBadRequest, "invalidValue", errors.New("externalId must be a string")
		}
		setOrDeleteMeta(team.Metadata, "scim_external_id", strings.TrimSpace(ext))
		return true, 0, "", nil

	case lowerPath == "members":
		switch op {
		case "add":
			ids, parseErr := parseSCIMMemberIDs(rawVal)
			if parseErr != nil {
				return false, http.StatusBadRequest, "invalidValue", parseErr
			}
			if err := h.addMembersToTeam(ctx, authCtx, team, ids); err != nil {
				return false, http.StatusBadRequest, "invalidValue", err
			}
			return false, 0, "", nil

		case "replace":
			ids, parseErr := parseSCIMMemberIDs(rawVal)
			if parseErr != nil {
				return false, http.StatusBadRequest, "invalidValue", parseErr
			}
			if err := h.replaceTeamMembers(ctx, authCtx, team, ids); err != nil {
				return false, http.StatusBadRequest, "invalidValue", err
			}
			return false, 0, "", nil

		case "remove":
			if len(strings.TrimSpace(string(rawVal))) == 0 || string(bytesTrimSpace(rawVal)) == "null" {
				if err := h.replaceTeamMembers(ctx, authCtx, team, nil); err != nil {
					return false, http.StatusInternalServerError, "", err
				}
				return false, 0, "", nil
			}
			ids, parseErr := parseSCIMMemberIDs(rawVal)
			if parseErr != nil {
				return false, http.StatusBadRequest, "invalidValue", parseErr
			}
			if err := h.removeMembersFromTeam(ctx, authCtx, team, ids); err != nil {
				return false, http.StatusBadRequest, "invalidValue", err
			}
			return false, 0, "", nil
		}

	case strings.HasPrefix(lowerPath, "members["):
		targetID, ok := extractMembersValueFilterID(path)
		if !ok {
			return false, http.StatusBadRequest, "invalidPath", fmt.Errorf("invalid members filter path %q", path)
		}
		if op == "remove" {
			if err := h.removeMembersFromTeam(ctx, authCtx, team, []string{targetID}); err != nil {
				return false, http.StatusBadRequest, "invalidValue", err
			}
			return false, 0, "", nil
		}
		return false, http.StatusBadRequest, "invalidPath", fmt.Errorf("unsupported op %q on filtered members path", op)
	}

	return false, 0, "", nil
}

func (h *SCIMHandler) handleDeleteGroup(w http.ResponseWriter, r *http.Request, authCtx scimAuthContext, id string) {
	ctx := r.Context()
	team, err := h.store.GetTeam(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "group not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if !orgScopeAllows(authCtx.orgID, team.OrgID) {
		writeSCIMError(w, http.StatusNotFound, "", "group not found")
		return
	}

	// Detach current members before deleting the team record.
	if err := h.replaceTeamMembers(ctx, authCtx, team, nil); err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to detach group members")
		return
	}

	if err := h.store.DeleteTeam(ctx, team.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSCIMError(w, http.StatusNotFound, "", "group not found")
			return
		}
		writeSCIMError(w, http.StatusInternalServerError, "", "failed to delete group")
		return
	}

	h.emitAudit(ctx, SCIMAuditEvent{
		Action:       "scim.group.delete",
		ResourceType: "Group",
		ResourceID:   team.ID,
		OrgID:        team.OrgID,
		ActorID:      authCtx.actorID,
		Details: map[string]any{
			"display_name": team.Name,
		},
	})

	w.WriteHeader(http.StatusNoContent)
}

func (h *SCIMHandler) addMembersToTeam(ctx context.Context, authCtx scimAuthContext, team *store.Team, userIDs []string) error {
	groupRole, hasRoleSync := h.resolveGroupSyncRole(team.Name)
	for _, uid := range userIDs {
		user, err := h.store.GetUser(ctx, uid)
		if err != nil {
			return fmt.Errorf("member user %q not found", uid)
		}
		if !orgScopeAllows(authCtx.orgID, user.OrgID) {
			return fmt.Errorf("member user %q not found", uid)
		}
		user.TeamID = team.ID
		if hasRoleSync {
			user.Role = string(groupRole)
		}
		if err := h.store.UpdateUser(ctx, user); err != nil {
			return fmt.Errorf("failed to assign member %q: %w", uid, err)
		}
	}
	return nil
}

func (h *SCIMHandler) removeMembersFromTeam(ctx context.Context, authCtx scimAuthContext, team *store.Team, userIDs []string) error {
	groupRole, hasRoleSync := h.resolveGroupSyncRole(team.Name)
	for _, uid := range userIDs {
		user, err := h.store.GetUser(ctx, uid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return fmt.Errorf("failed to load member %q: %w", uid, err)
		}
		if !orgScopeAllows(authCtx.orgID, user.OrgID) {
			continue
		}
		if user.TeamID != team.ID {
			continue
		}
		user.TeamID = ""
		if hasRoleSync && user.Role == string(groupRole) {
			user.Role = string(RBACViewer)
		}
		if err := h.store.UpdateUser(ctx, user); err != nil {
			return fmt.Errorf("failed to remove member %q: %w", uid, err)
		}
	}
	return nil
}

func (h *SCIMHandler) replaceTeamMembers(ctx context.Context, authCtx scimAuthContext, team *store.Team, newIDs []string) error {
	currentUsers, _, err := h.store.ListUsers(ctx, store.UserFilter{TeamID: team.ID})
	if err != nil {
		return fmt.Errorf("failed to list current group members: %w", err)
	}

	desired := make(map[string]struct{}, len(newIDs))
	for _, id := range newIDs {
		desired[id] = struct{}{}
	}

	var toRemove []string
	for _, u := range currentUsers {
		if _, keep := desired[u.ID]; !keep {
			toRemove = append(toRemove, u.ID)
		}
	}

	if err := h.addMembersToTeam(ctx, authCtx, team, newIDs); err != nil {
		return err
	}
	if err := h.removeMembersFromTeam(ctx, authCtx, team, toRemove); err != nil {
		return err
	}
	return nil
}

func (h *SCIMHandler) resolveGroupSyncRole(groupName string) (RBACRole, bool) {
	if !h.cfg.AllowGroupRoleSync {
		return "", false
	}
	key := strings.ToLower(strings.TrimSpace(groupName))
	if key == "" {
		return "", false
	}
	if len(h.groupRoleMapping) > 0 {
		role, ok := h.groupRoleMapping[key]
		return role, ok
	}
	return ParseRBACRole(key)
}

func (h *SCIMHandler) loadTeamNamesMap(ctx context.Context, orgID string) map[string]string {
	teams, _, err := h.store.ListTeams(ctx, store.TeamFilter{OrgID: orgID})
	if err != nil || len(teams) == 0 {
		return nil
	}
	out := make(map[string]string, len(teams))
	for _, t := range teams {
		out[t.ID] = t.Name
	}
	return out
}

func (h *SCIMHandler) userToSCIM(u *store.User, teamNames map[string]string) SCIMUser {
	active := strings.EqualFold(u.Status, "active")
	extID := u.SSOSub
	userName := u.Email
	var givenName, familyName string
	if u.Metadata != nil {
		if extID == "" {
			extID = u.Metadata["scim_external_id"]
		}
		if un := u.Metadata["scim_username"]; un != "" {
			userName = un
		}
		givenName = u.Metadata["given_name"]
		familyName = u.Metadata["family_name"]
	}

	var nameObj *SCIMName
	if u.Name != "" || givenName != "" || familyName != "" {
		nameObj = &SCIMName{
			Formatted:  u.Name,
			GivenName:  givenName,
			FamilyName: familyName,
		}
	}

	var groups []SCIMGroupRef
	if u.TeamID != "" {
		display := ""
		if teamNames != nil {
			display = teamNames[u.TeamID]
		}
		groups = []SCIMGroupRef{
			{
				Value:   u.TeamID,
				Ref:     "/scim/v2/Groups/" + u.TeamID,
				Display: display,
			},
		}
	}

	var roles []SCIMRole
	if u.Role != "" {
		roles = []SCIMRole{
			{
				Value:   u.Role,
				Primary: true,
			},
		}
	}

	return SCIMUser{
		Schemas:     []string{scimSchemaUser},
		ID:          u.ID,
		ExternalID:  extID,
		UserName:    userName,
		Name:        nameObj,
		DisplayName: u.Name,
		Emails: []SCIMEmail{
			{
				Value:   u.Email,
				Type:    "work",
				Primary: true,
			},
		},
		Active: &active,
		Groups: groups,
		Roles:  roles,
		Meta: &SCIMMeta{
			ResourceType: "User",
			Created:      u.CreatedAt.UTC().Format(time.RFC3339),
			LastModified: u.UpdatedAt.UTC().Format(time.RFC3339),
			Location:     "/scim/v2/Users/" + u.ID,
		},
	}
}

func (h *SCIMHandler) teamToSCIMGroup(ctx context.Context, team *store.Team) (SCIMGroup, error) {
	users, _, err := h.store.ListUsers(ctx, store.UserFilter{TeamID: team.ID})
	if err != nil {
		return SCIMGroup{}, err
	}
	members := make([]SCIMMember, 0, len(users))
	for _, u := range users {
		display := u.Name
		if display == "" {
			display = u.Email
		}
		members = append(members, SCIMMember{
			Value:   u.ID,
			Ref:     "/scim/v2/Users/" + u.ID,
			Display: display,
			Type:    "User",
		})
	}
	extID := ""
	if team.Metadata != nil {
		extID = team.Metadata["scim_external_id"]
	}
	return SCIMGroup{
		Schemas:     []string{scimSchemaGroup},
		ID:          team.ID,
		ExternalID:  extID,
		DisplayName: team.Name,
		Members:     members,
		Meta: &SCIMMeta{
			ResourceType: "Group",
			Created:      team.CreatedAt.UTC().Format(time.RFC3339),
			LastModified: team.UpdatedAt.UTC().Format(time.RFC3339),
			Location:     "/scim/v2/Groups/" + team.ID,
		},
	}, nil
}

func (h *SCIMHandler) emitAudit(ctx context.Context, event SCIMAuditEvent) {
	if h.auditFn != nil {
		h.auditFn(ctx, event)
	}
}

// --- SCIM Filter Parser & Evaluator (RFC 7644 Section 3.4.2.2) ---

type scimFilterNode interface {
	evalUser(u *SCIMUser) bool
	evalGroup(g *SCIMGroup) bool
}

type scimLogicalNode struct {
	op    string // "and" or "or"
	left  scimFilterNode
	right scimFilterNode
}

func (n *scimLogicalNode) evalUser(u *SCIMUser) bool {
	if n.op == "and" {
		return n.left.evalUser(u) && n.right.evalUser(u)
	}
	return n.left.evalUser(u) || n.right.evalUser(u)
}

func (n *scimLogicalNode) evalGroup(g *SCIMGroup) bool {
	if n.op == "and" {
		return n.left.evalGroup(g) && n.right.evalGroup(g)
	}
	return n.left.evalGroup(g) || n.right.evalGroup(g)
}

type scimAttrFilterNode struct {
	attr     string
	operator string // eq, ne, co, sw, ew, pr
	value    string
	isBool   bool
	boolVal  bool
}

func (n *scimAttrFilterNode) evalUser(u *SCIMUser) bool {
	attr := strings.ToLower(n.attr)
	switch attr {
	case "id":
		return evalSCIMStringOp(u.ID, n.operator, n.value, true)
	case "username":
		return evalSCIMStringOp(u.UserName, n.operator, n.value, false)
	case "externalid":
		return evalSCIMStringOp(u.ExternalID, n.operator, n.value, true)
	case "displayname", "name.formatted":
		return evalSCIMStringOp(u.DisplayName, n.operator, n.value, false)
	case "name.givenname":
		val := ""
		if u.Name != nil {
			val = u.Name.GivenName
		}
		return evalSCIMStringOp(val, n.operator, n.value, false)
	case "name.familyname":
		val := ""
		if u.Name != nil {
			val = u.Name.FamilyName
		}
		return evalSCIMStringOp(val, n.operator, n.value, false)
	case "emails", "emails.value":
		for _, em := range u.Emails {
			if evalSCIMStringOp(em.Value, n.operator, n.value, false) {
				return true
			}
		}
		return false
	case "active":
		actual := false
		if u.Active != nil {
			actual = *u.Active
		}
		if n.operator == "pr" {
			return u.Active != nil
		}
		want := n.boolVal
		if !n.isBool {
			b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(n.value)))
			if err != nil {
				return false
			}
			want = b
		}
		switch n.operator {
		case "eq":
			return actual == want
		case "ne":
			return actual != want
		default:
			return false
		}
	default:
		if strings.HasPrefix(attr, "emails[") && strings.HasSuffix(attr, "].value") {
			for _, em := range u.Emails {
				if evalSCIMStringOp(em.Value, n.operator, n.value, false) {
					return true
				}
			}
		}
		return false
	}
}

func (n *scimAttrFilterNode) evalGroup(g *SCIMGroup) bool {
	attr := strings.ToLower(n.attr)
	switch attr {
	case "id":
		return evalSCIMStringOp(g.ID, n.operator, n.value, true)
	case "displayname":
		return evalSCIMStringOp(g.DisplayName, n.operator, n.value, false)
	case "externalid":
		return evalSCIMStringOp(g.ExternalID, n.operator, n.value, true)
	default:
		return false
	}
}

func evalSCIMStringOp(actual, op, target string, caseExact bool) bool {
	if op == "pr" {
		return actual != ""
	}
	a, t := actual, target
	if !caseExact {
		a = strings.ToLower(a)
		t = strings.ToLower(t)
	}
	switch op {
	case "eq":
		return a == t
	case "ne":
		return a != t
	case "co":
		return strings.Contains(a, t)
	case "sw":
		return strings.HasPrefix(a, t)
	case "ew":
		return strings.HasSuffix(a, t)
	default:
		return false
	}
}

type scimTokenKind int

const (
	scimTokIdent scimTokenKind = iota
	scimTokString
	scimTokLParen
	scimTokRParen
)

type scimToken struct {
	kind scimTokenKind
	val  string
}

func tokenizeSCIMFilter(input string) ([]scimToken, error) {
	var tokens []scimToken
	i := 0
	n := len(input)
	for i < n {
		c := input[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '(' {
			tokens = append(tokens, scimToken{kind: scimTokLParen, val: "("})
			i++
			continue
		}
		if c == ')' {
			tokens = append(tokens, scimToken{kind: scimTokRParen, val: ")"})
			i++
			continue
		}
		if c == '"' {
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := input[i]
				if ch == '\\' && i+1 < n {
					i++
					sb.WriteByte(input[i])
					i++
					continue
				}
				if ch == '"' {
					i++
					closed = true
					break
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, errors.New("unterminated string literal in SCIM filter")
			}
			tokens = append(tokens, scimToken{kind: scimTokString, val: sb.String()})
			continue
		}
		start := i
		bracketDepth := 0
		for i < n {
			ch := input[i]
			if ch == '[' {
				bracketDepth++
				i++
				continue
			}
			if ch == ']' {
				if bracketDepth == 0 {
					return nil, errors.New("unexpected ']' in SCIM filter")
				}
				bracketDepth--
				i++
				continue
			}
			if bracketDepth > 0 {
				if ch == '"' {
					i++
					for i < n && input[i] != '"' {
						if input[i] == '\\' && i+1 < n {
							i++
						}
						i++
					}
					if i < n {
						i++
					}
					continue
				}
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '(' || ch == ')' || ch == '"' {
				break
			}
			i++
		}
		if bracketDepth != 0 {
			return nil, errors.New("unclosed '[' in SCIM filter")
		}
		tokens = append(tokens, scimToken{kind: scimTokIdent, val: input[start:i]})
	}
	return tokens, nil
}

type scimFilterParser struct {
	tokens []scimToken
	pos    int
}

func parseSCIMFilter(raw string) (scimFilterNode, error) {
	tokens, err := tokenizeSCIMFilter(raw)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, errors.New("empty SCIM filter")
	}
	p := &scimFilterParser{tokens: tokens}
	node, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.tokens) {
		return nil, fmt.Errorf("unexpected token %q in SCIM filter", p.tokens[p.pos].val)
	}
	return node, nil
}

func (p *scimFilterParser) parseOr() (scimFilterNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.pos < len(p.tokens) && p.tokens[p.pos].kind == scimTokIdent && strings.EqualFold(p.tokens[p.pos].val, "or") {
		p.pos++
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &scimLogicalNode{op: "or", left: left, right: right}
	}
	return left, nil
}

func (p *scimFilterParser) parseAnd() (scimFilterNode, error) {
	left, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for p.pos < len(p.tokens) && p.tokens[p.pos].kind == scimTokIdent && strings.EqualFold(p.tokens[p.pos].val, "and") {
		p.pos++
		right, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		left = &scimLogicalNode{op: "and", left: left, right: right}
	}
	return left, nil
}

func (p *scimFilterParser) parsePrimary() (scimFilterNode, error) {
	if p.pos >= len(p.tokens) {
		return nil, errors.New("unexpected end of SCIM filter")
	}
	if p.tokens[p.pos].kind == scimTokLParen {
		p.pos++
		node, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.pos >= len(p.tokens) || p.tokens[p.pos].kind != scimTokRParen {
			return nil, errors.New("missing closing ')' in SCIM filter")
		}
		p.pos++
		return node, nil
	}
	if p.tokens[p.pos].kind != scimTokIdent {
		return nil, fmt.Errorf("expected attribute name, got %q", p.tokens[p.pos].val)
	}
	attr := p.tokens[p.pos].val
	p.pos++

	if p.pos >= len(p.tokens) || p.tokens[p.pos].kind != scimTokIdent {
		return nil, fmt.Errorf("expected operator after attribute %q", attr)
	}
	op := strings.ToLower(p.tokens[p.pos].val)
	p.pos++

	if op == "pr" {
		return &scimAttrFilterNode{attr: attr, operator: "pr"}, nil
	}
	switch op {
	case "eq", "ne", "co", "sw", "ew":
	default:
		return nil, fmt.Errorf("unsupported SCIM filter operator %q", op)
	}

	if p.pos >= len(p.tokens) {
		return nil, fmt.Errorf("missing value for operator %q on attribute %q", op, attr)
	}
	valTok := p.tokens[p.pos]
	p.pos++

	node := &scimAttrFilterNode{
		attr:     attr,
		operator: op,
		value:    valTok.val,
	}
	if valTok.kind == scimTokIdent {
		if strings.EqualFold(valTok.val, "true") {
			node.isBool = true
			node.boolVal = true
		} else if strings.EqualFold(valTok.val, "false") {
			node.isBool = true
			node.boolVal = false
		}
	}
	return node, nil
}

// --- SCIM Helpers ---

func extractSCIMSubpath(rawPath string) (string, bool) {
	cleaned := strings.TrimRight(rawPath, "/")
	const prefix = "/scim/v2"
	if cleaned == prefix {
		return "", true
	}
	if idx := strings.Index(cleaned, prefix+"/"); idx >= 0 {
		return cleaned[idx+len(prefix):], true
	}
	return "", false
}

func decodeSCIMPathID(segment string) (string, error) {
	if segment == "" || strings.Contains(segment, "/") {
		return "", errors.New("invalid resource identifier")
	}
	decoded, err := url.PathUnescape(segment)
	if err != nil || strings.TrimSpace(decoded) == "" {
		return "", errors.New("invalid resource identifier")
	}
	return decoded, nil
}

func parseSCIMPagination(r *http.Request) (startIndex, count int) {
	startIndex = 1
	count = defaultSCIMPageCount

	if raw := strings.TrimSpace(r.URL.Query().Get("startIndex")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			startIndex = v
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("count")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			if v < 0 {
				count = 0
			} else if v > maxSCIMPageCount {
				count = maxSCIMPageCount
			} else {
				count = v
			}
		}
	}
	return startIndex, count
}

func paginateSCIMSlice[T any](items []T, startIndex, count int) []T {
	if count <= 0 || len(items) == 0 {
		return nil
	}
	offset := startIndex - 1
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return nil
	}
	end := min(offset+count, len(items))
	return items[offset:end]
}

func decodeSCIMJSON(r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
		return errors.New("request body is required")
	}
	limited := io.LimitReader(r.Body, maxSCIMBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if len(data) > maxSCIMBodyBytes {
		return errors.New("request body exceeds maximum size")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}

func writeSCIMJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", scimContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSCIMError(w http.ResponseWriter, status int, scimType, detail string) {
	writeSCIMJSON(w, status, SCIMErrorResponse{
		Schemas:  []string{scimSchemaError},
		Status:   strconv.Itoa(status),
		SCIMType: scimType,
		Detail:   detail,
	})
}

func normalizeDomainSet(domains []string) map[string]struct{} {
	cleaned := cleanNonEmptyStrings(domains)
	if len(cleaned) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(cleaned))
	for _, d := range cleaned {
		norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "@"))
		if norm != "" {
			out[norm] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func intersectDomainSets(global, scoped map[string]struct{}) map[string]struct{} {
	if len(global) == 0 {
		return scoped
	}
	if len(scoped) == 0 {
		return global
	}
	out := make(map[string]struct{})
	for d := range scoped {
		if _, ok := global[d]; ok {
			out[d] = struct{}{}
		}
	}
	// If both sets are non-empty and disjoint, return a sentinel empty non-nil set
	// that rejects all domains rather than widening to unrestricted.
	if len(out) == 0 {
		out[""] = struct{}{}
	}
	return out
}

func isDomainAllowed(email string, allowed map[string]struct{}) bool {
	if len(allowed) == 0 {
		return true
	}
	dom, ok := extractEmailDomain(email)
	if !ok {
		return false
	}
	_, exists := allowed[dom]
	return exists
}

func orgScopeAllows(scopeOrgID, resourceOrgID string) bool {
	if scopeOrgID == "" || resourceOrgID == "" {
		return true
	}
	return scopeOrgID == resourceOrgID
}

func extractSCIMUserEmail(u *SCIMUser) string {
	for _, em := range u.Emails {
		if em.Primary && strings.TrimSpace(em.Value) != "" {
			return strings.ToLower(strings.TrimSpace(em.Value))
		}
	}
	for _, em := range u.Emails {
		if strings.TrimSpace(em.Value) != "" {
			return strings.ToLower(strings.TrimSpace(em.Value))
		}
	}
	return strings.ToLower(strings.TrimSpace(u.UserName))
}

func extractSCIMUserDisplayName(u *SCIMUser) string {
	if d := strings.TrimSpace(u.DisplayName); d != "" {
		return d
	}
	if u.Name != nil {
		if f := strings.TrimSpace(u.Name.Formatted); f != "" {
			return f
		}
		parts := cleanNonEmptyStrings([]string{u.Name.GivenName, u.Name.FamilyName})
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	return strings.TrimSpace(u.UserName)
}

func extractSCIMRole(roles []SCIMRole) (RBACRole, bool) {
	best := RBACRole("")
	for _, r := range roles {
		parsed, ok := ParseRBACRole(r.Value)
		if !ok {
			continue
		}
		if rbacRoleRank(parsed) > rbacRoleRank(best) {
			best = parsed
		}
	}
	if best == "" {
		return "", false
	}
	return best, true
}

func parseSCIMBool(raw json.RawMessage) (bool, bool) {
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		parsed, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(s)))
		if err == nil {
			return parsed, true
		}
	}
	return false, false
}

func extractEmailFromRawPatch(raw json.RawMessage) (string, bool) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single) != "" {
		return strings.TrimSpace(single), true
	}
	var obj SCIMEmail
	if err := json.Unmarshal(raw, &obj); err == nil && strings.TrimSpace(obj.Value) != "" {
		return strings.TrimSpace(obj.Value), true
	}
	var list []SCIMEmail
	if err := json.Unmarshal(raw, &list); err == nil && len(list) > 0 {
		for _, em := range list {
			if em.Primary && strings.TrimSpace(em.Value) != "" {
				return strings.TrimSpace(em.Value), true
			}
		}
		for _, em := range list {
			if strings.TrimSpace(em.Value) != "" {
				return strings.TrimSpace(em.Value), true
			}
		}
	}
	return "", false
}

func extractMemberIDs(members []SCIMMember) []string {
	out := make([]string, 0, len(members))
	for _, m := range members {
		id := strings.TrimSpace(m.Value)
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func parseSCIMMemberIDs(raw json.RawMessage) ([]string, error) {
	var list []SCIMMember
	if err := json.Unmarshal(raw, &list); err == nil {
		return extractMemberIDs(list), nil
	}
	var single SCIMMember
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.Value) != "" {
		return []string{strings.TrimSpace(single.Value)}, nil
	}
	var idStr string
	if err := json.Unmarshal(raw, &idStr); err == nil && strings.TrimSpace(idStr) != "" {
		return []string{strings.TrimSpace(idStr)}, nil
	}
	return nil, errors.New("members value must be a member object or array of member objects")
}

func extractMembersValueFilterID(path string) (string, bool) {
	start := strings.IndexByte(path, '[')
	end := strings.LastIndexByte(path, ']')
	if start < 0 || end <= start+1 {
		return "", false
	}
	inner := strings.TrimSpace(path[start+1 : end])
	tokens, err := tokenizeSCIMFilter(inner)
	if err != nil || len(tokens) != 3 {
		return "", false
	}
	if !strings.EqualFold(tokens[0].val, "value") || !strings.EqualFold(tokens[1].val, "eq") {
		return "", false
	}
	id := strings.TrimSpace(tokens[2].val)
	if id == "" {
		return "", false
	}
	return id, true
}

func setOrDeleteMeta(meta map[string]string, key, val string) {
	if val == "" {
		delete(meta, key)
		return
	}
	meta[key] = val
}

func rebuildUserNameFromParts(user *store.User) {
	parts := cleanNonEmptyStrings([]string{user.Metadata["given_name"], user.Metadata["family_name"]})
	if len(parts) > 0 {
		user.Name = strings.Join(parts, " ")
	}
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
