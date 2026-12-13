package server

import (
	"context"
	"errors"
	"fmt"
	"github.com/goccy/go-json"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/a2a"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/enterpriseapi"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/passthrough"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/store"
)

const secretMirrorOpTimeout = 5 * time.Second

// SetSecretManager attaches an external secret manager provider and configures
// virtual key mirroring when cfg.StoreVirtualKeys is enabled.
func (s *ModelProxy) SetSecretManager(provider secrets.Provider, cfg *secrets.Config) {
	if s == nil {
		return
	}
	var mirror *secrets.VirtualKeyMirror
	var cfgCopy *secrets.Config
	if cfg != nil {
		cp := *cfg
		cfgCopy = &cp
		if provider != nil && cp.StoreVirtualKeys {
			mirror = secrets.NewVirtualKeyMirror(provider, cp.EffectivePrefix(), cp.ReadOnly)
		}
	}
	s.mutex.Lock()
	s.secretProvider = provider
	s.virtualKeyMirror = mirror
	s.secretManagerCfg = cfgCopy
	s.mutex.Unlock()
}

func (s *ModelProxy) getVirtualKeyMirror() *secrets.VirtualKeyMirror {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	m := s.virtualKeyMirror
	s.mutex.RUnlock()
	return m
}

func (s *ModelProxy) mirrorVirtualKeyCreate(ctx context.Context, keyID, rawKey string) {
	mirror := s.getVirtualKeyMirror()
	if mirror == nil || strings.TrimSpace(keyID) == "" || strings.TrimSpace(rawKey) == "" {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, secretMirrorOpTimeout)
	defer cancel()
	if err := mirror.StoreKey(opCtx, keyID, rawKey); err != nil && !errors.Is(err, secrets.ErrReadOnly) {
		if s.logger != nil {
			s.logger.Warnw("Failed to mirror created virtual key to secret manager", "key_id", keyID, "error", err)
		}
	}
}

func (s *ModelProxy) mirrorVirtualKeyRotate(ctx context.Context, keyID, newRawKey string) {
	mirror := s.getVirtualKeyMirror()
	if mirror == nil || strings.TrimSpace(keyID) == "" || strings.TrimSpace(newRawKey) == "" {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, secretMirrorOpTimeout)
	defer cancel()
	if err := mirror.RotateKey(opCtx, keyID, newRawKey); err != nil && !errors.Is(err, secrets.ErrReadOnly) {
		if s.logger != nil {
			s.logger.Warnw("Failed to mirror rotated virtual key to secret manager", "key_id", keyID, "error", err)
		}
	}
}

func (s *ModelProxy) mirrorVirtualKeyDelete(ctx context.Context, keyID string) {
	mirror := s.getVirtualKeyMirror()
	if mirror == nil || strings.TrimSpace(keyID) == "" {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, secretMirrorOpTimeout)
	defer cancel()
	if err := mirror.DeleteKey(opCtx, keyID); err != nil && !errors.Is(err, secrets.ErrReadOnly) && !errors.Is(err, secrets.ErrSecretNotFound) {
		if s.logger != nil {
			s.logger.Warnw("Failed to delete mirrored virtual key from secret manager", "key_id", keyID, "error", err)
		}
	}
}

// HandleAdminSecretsStatus implements GET /admin/api/secrets/status guarded by RBAC PermKeysRead.
func (s *ModelProxy) HandleAdminSecretsStatus(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermKeysRead), w, r) {
		return
	}

	s.mutex.RLock()
	prov := s.secretProvider
	cfg := s.secretManagerCfg
	s.mutex.RUnlock()

	resp := map[string]any{
		"enabled":            prov != nil,
		"provider":           "",
		"read_only":          false,
		"store_virtual_keys": false,
		"prefix":             "",
	}
	if prov != nil {
		resp["provider"] = prov.Name()
	}
	if cfg != nil {
		if resp["provider"] == "" {
			resp["provider"] = cfg.Provider
		}
		resp["read_only"] = cfg.ReadOnly
		resp["store_virtual_keys"] = cfg.StoreVirtualKeys
		resp["prefix"] = cfg.EffectivePrefix()
	}
	if err := writeJSON(w, resp); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode secrets status response", "error", err)
	}
}

// ---------------------------------------------------------------------------
// Enterprise Subsystem Initialization
// ---------------------------------------------------------------------------

func (s *ModelProxy) initEnterpriseSubsystems(ctx context.Context, cfg *config.Config, secProvider secrets.Provider) error {
	if s == nil || cfg == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Secret Manager & Virtual Key Mirror
	if secProvider != nil {
		s.SetSecretManager(secProvider, cfg.SecretManager)
	} else if cfg.SecretManager != nil && strings.TrimSpace(cfg.SecretManager.Provider) != "" {
		prov, err := secrets.NewProvider(ctx, *cfg.SecretManager)
		if err != nil {
			return fmt.Errorf("failed to initialize secret manager: %w", err)
		}
		if resErr := config.ResolveConfigSecrets(ctx, cfg, prov); resErr != nil {
			_ = prov.Close()
			return fmt.Errorf("failed to resolve config secrets: %w", resErr)
		}
		s.SetSecretManager(prov, cfg.SecretManager)
	}

	// 2. Fallback SessionManager for SAML / SCIM revocation when cfg.Security has no session manager
	if s.SessionManager() == nil && ((cfg.SAML != nil && cfg.SAML.Enabled) || (cfg.SCIM != nil && cfg.SCIM.Enabled)) {
		ttl := defaultSAMLTTL
		if cfg.SAML != nil && cfg.SAML.SessionTTL > 0 {
			ttl = cfg.SAML.SessionTTL
		}
		s.fallbackSessionMgr = security.NewSessionManager(&security.SessionConfig{
			Enabled:           true,
			MaxAge:            ttl,
			InactivityTimeout: ttl,
		})
	}

	// 3. Enterprise Guardrails PolicyRouter (static YAML + dynamic SQL store)
	router, err := s.buildPolicyRouter(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize guardrail policy router: %w", err)
	}
	s.policyRouter = router

	// 4. SCIM v2 Provisioning Handler
	if cfg.SCIM != nil && cfg.SCIM.Enabled {
		s.scimHandler = s.buildSCIMHandler(*cfg.SCIM)
	}

	// 5. SAML 2.0 SP + Cookie Signer
	if cfg.SAML != nil && cfg.SAML.Enabled {
		sp, signer, samlErr := buildSAMLServiceProvider(cfg)
		if samlErr != nil {
			return fmt.Errorf("failed to initialize SAML 2.0 service provider: %w", samlErr)
		}
		s.samlSP = sp
		s.samlSigner = signer
	}

	// Rebuild AuthGate so SAML cookie authenticator is active on data-plane and /auth/me.
	if s.samlSigner != nil {
		s.authGate = s.buildAuthGateForCurrentState(cfg)
	}

	// 6. Enterprise MCP Gateway extensions & MCP OAuth 2.1 Server
	if err := s.configureEnterpriseMCP(ctx, cfg); err != nil {
		return fmt.Errorf("failed to initialize enterprise MCP gateway: %w", err)
	}

	// 7. A2A Protocol Proxy & Registry
	a2aGW, err := s.buildA2AGateway(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize A2A gateway: %w", err)
	}
	s.a2aGateway = a2aGW

	// 8. Native Cloud Passthroughs (Bedrock, Vertex, Gemini/Vertex Live WS)
	if err := s.initCloudPassthroughs(cfg); err != nil {
		return err
	}

	// 9. Specialized Data-Plane APIs (Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals)
	if err := s.initSpecializedEnterpriseAPIs(cfg); err != nil {
		return err
	}

	return nil
}

func (s *ModelProxy) buildAuthGateForCurrentState(cfg *config.Config) *auth.Gate {
	var cookieAuth func(r *http.Request) (auth.Identity, auth.Decision)
	if s.samlSigner != nil {
		cookieAuth = s.authenticateSAMLCookie
	}
	return buildAuthGateWithCookie(cfg, s.authManager, s.oidcAuth, s.jwtManager, cookieAuth)
}

// ---------------------------------------------------------------------------
// SCIM v2 Provisioning & Token Management
// ---------------------------------------------------------------------------

func (s *ModelProxy) buildSCIMHandler(scimCfg auth.SCIMConfig) *auth.SCIMHandler {
	revokeFn := func(userID string) {
		if sm := s.SessionManager(); sm != nil {
			sm.RevokeUserSessions(userID)
		}
		if fallback := s.effectiveSessionManager(); fallback != nil {
			fallback.RevokeUserSessions(userID)
		}
		authMgr := s.getAuthManager()
		if sqlMgr, ok := authMgr.(*auth.SQLKeyManager); ok {
			sqlMgr.InvalidateUserCache(userID)
		} else if authMgr != nil {
			// Best-effort deactivation for non-SQL managers (e.g. MemoryManager).
			if keys, err := authMgr.ListKeys(context.Background()); err == nil {
				for _, vk := range keys {
					if vk != nil && vk.UserID == userID && vk.IsActive {
						_, _ = authMgr.UpdateKey(context.Background(), vk.ID, map[string]any{"is_active": false})
					}
				}
			}
		}
	}

	auditFn := func(_ context.Context, ev auth.SCIMAuditEvent) {
		al := s.AuditLogger()
		if al == nil {
			return
		}
		al.LogEventSync(security.AuditEvent{
			Timestamp: time.Now().UTC(),
			Type:      security.AuditEventConfiguration,
			Severity:  security.AuditSeverityInfo,
			UserID:    ev.ActorID,
			Resource:  ev.ResourceType,
			Action:    ev.Action,
			Result:    "success",
			Message:   fmt.Sprintf("scim %s %s %s", ev.Action, ev.ResourceType, ev.ResourceID),
			Details:   ev.Details,
			Metadata: map[string]string{
				"org_id":      ev.OrgID,
				"resource_id": ev.ResourceID,
			},
		})
	}

	return auth.NewSCIMHandler(scimCfg, s.sqlStore, revokeFn, auditFn, s.logger)
}

func (s *ModelProxy) getSCIMHandler() *auth.SCIMHandler {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	h := s.scimHandler
	s.mutex.RUnlock()
	return h
}

// HandleSCIM serves /scim/v2/* routes directly (SCIMHandler enforces constant-time SCIM Bearer auth).
func (s *ModelProxy) HandleSCIM(w http.ResponseWriter, r *http.Request) {
	h := s.getSCIMHandler()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "scim_disabled", "SCIM v2 provisioning is not enabled")
		return
	}
	h.ServeHTTP(w, r)
}

// HandleAdminSCIMTokens implements GET (PermUsersRead) and POST (PermUsersWrite) /admin/api/scim/tokens.
func (s *ModelProxy) HandleAdminSCIMTokens(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	perm := auth.PermUsersWrite
	if r.Method == http.MethodGet {
		perm = auth.PermUsersRead
	}
	if !auth.Enforce(s.RequirePermission(perm), w, r) {
		return
	}
	st := s.SQLStore()
	if st == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "SQL storage is required for SCIM token management")
		return
	}

	switch r.Method {
	case http.MethodGet:
		tokens, err := st.ListSCIMTokens(r.Context())
		if err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "scim_tokens_list_failed", "Failed to list SCIM tokens")
			return
		}
		if tokens == nil {
			tokens = []*store.SCIMTokenRecord{}
		}
		s.mutex.RLock()
		enabled := s.scimHandler != nil
		staticCount := 0
		if s.config != nil && s.config.SCIM != nil {
			staticCount = len(s.config.SCIM.StaticTokens)
		}
		s.mutex.RUnlock()
		if err := writeJSON(w, map[string]any{
			"enabled":            enabled,
			"static_token_count": staticCount,
			"tokens":             tokens,
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode SCIM tokens response", "error", err)
		}

	case http.MethodPost:
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var req struct {
			Name           string   `json:"name"`
			OrgID          string   `json:"org_id,omitempty"`
			AllowedDomains []string `json:"allowed_domains,omitempty"`
		}
		if len(strings.TrimSpace(string(bodyBytes))) > 0 {
			if err := json.Unmarshal(bodyBytes, &req); err != nil {
				protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON request body")
				return
			}
		}
		if strings.TrimSpace(req.Name) == "" {
			req.Name = "SCIM Token"
		}
		rawToken, tokenHash, err := auth.GenerateSCIMToken()
		if err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "scim_token_generate_failed", "Failed to generate SCIM token")
			return
		}
		rec := &store.SCIMTokenRecord{
			Name:           strings.TrimSpace(req.Name),
			TokenHash:      tokenHash,
			OrgID:          strings.TrimSpace(req.OrgID),
			AllowedDomains: req.AllowedDomains,
			Active:         true,
		}
		if err := st.CreateSCIMToken(r.Context(), rec); err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "scim_token_create_failed", "Failed to store SCIM token")
			return
		}
		s.emitControlPlaneAudit(r, "create", "scim_token", rec.ID, "success", map[string]any{
			"name":   rec.Name,
			"org_id": rec.OrgID,
		})
		w.WriteHeader(http.StatusCreated)
		if err := writeJSON(w, map[string]any{
			"id":              rec.ID,
			"name":            rec.Name,
			"org_id":          rec.OrgID,
			"allowed_domains": rec.AllowedDomains,
			"active":          rec.Active,
			"token":           rawToken,
			"created_at":      rec.CreatedAt,
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode SCIM token create response", "error", err)
		}

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// HandleAdminSCIMTokenByID implements DELETE /admin/api/scim/tokens/{id} guarded by PermUsersWrite.
func (s *ModelProxy) HandleAdminSCIMTokenByID(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if !auth.Enforce(s.RequirePermission(auth.PermUsersWrite), w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	st := s.SQLStore()
	if st == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "SQL storage is required for SCIM token management")
		return
	}
	tokenID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/scim/tokens/"), "/")
	if tokenID == "" || strings.Contains(tokenID, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_token_id", "SCIM token ID is required")
		return
	}
	if err := st.DeleteSCIMToken(r.Context(), tokenID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "scim_token_not_found", "SCIM token not found")
			return
		}
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "scim_token_delete_failed", "Failed to delete SCIM token")
		return
	}
	s.emitControlPlaneAudit(r, "delete", "scim_token", tokenID, "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Enterprise MCP Gateway, OAuth 2.1, Legacy SSE & Admin CRUD
// ---------------------------------------------------------------------------

func (s *ModelProxy) configureEnterpriseMCP(ctx context.Context, cfg *config.Config) error {
	if cfg == nil {
		return nil
	}

	// Initialize MCP OAuth 2.1 authorization server when enabled.
	if cfg.MCPOAuth != nil && cfg.MCPOAuth.Enabled {
		oa, err := mcp.NewOAuthServer(*cfg.MCPOAuth)
		if err != nil {
			return fmt.Errorf("mcp oauth: %w", err)
		}
		s.mcpOAuth = oa
	}

	hasStoredServers := false
	if s.sqlStore != nil {
		if records, err := s.sqlStore.ListMCPServers(ctx); err == nil && len(records) > 0 {
			hasStoredServers = true
		}
	}

	// Ensure mcpGateway exists whenever static servers, DB servers, MCPEnterprise, or MCPOAuth are active.
	if s.mcpGateway == nil && (cfg.MCPEnterprise != nil || (cfg.MCPOAuth != nil && cfg.MCPOAuth.Enabled) || hasStoredServers) {
		gw, err := s.createEmptyMCPGateway(cfg)
		if err != nil {
			return err
		}
		s.mcpGateway = gw
	}

	if s.mcpGateway != nil {
		s.attachMCPGatewayHooks(s.mcpGateway, cfg)
		if s.sqlStore != nil && hasStoredServers {
			if err := s.mcpGateway.LoadFromStore(ctx, s.sqlStore); err != nil && s.logger != nil {
				s.logger.Warnw("Some persisted MCP servers failed to load from SQL store", "error", err)
			}
		}
	}
	return nil
}

func (s *ModelProxy) createEmptyMCPGateway(cfg *config.Config) (*mcp.Gateway, error) {
	allowAnon := cfg != nil && cfg.AllowUnauthenticated
	toolPolicy := mcp.NewToolPolicy(mcp.ToolPolicyConfig{
		AllowAnonymous: allowAnon,
	})
	gw, err := mcp.NewGateway(nil, toolPolicy, s.logger)
	if err != nil {
		return nil, err
	}
	if cfg != nil && len(cfg.AllowedOrigins) > 0 {
		gw.SetAllowedOrigins(cfg.AllowedOrigins)
	}
	s.attachMCPGatewayHooks(gw, cfg)
	return gw, nil
}

func (s *ModelProxy) attachMCPGatewayHooks(gw *mcp.Gateway, cfg *config.Config) {
	if gw == nil {
		return
	}
	entCfg := mcp.EnterpriseConfig{}
	if cfg != nil && cfg.MCPEnterprise != nil {
		entCfg.Toolsets = cfg.MCPEnterprise.Toolsets
		entCfg.ToolCosts = cfg.MCPEnterprise.ToolCosts
		entCfg.EnableToolSearch = cfg.MCPEnterprise.EnableToolSearch
	}
	entCfg.MeteringHook = s.mcpMeteringHook
	if s.policyRouter != nil {
		entCfg.PreGuardrails = s.policyRouter.Resolve("", "", "", guardrails.ModePreMCPCall)
		entCfg.PostGuardrails = s.policyRouter.Resolve("", "", "", guardrails.ModePostMCPCall)
	}
	gw.ConfigureEnterprise(entCfg)
}

func (s *ModelProxy) mcpMeteringHook(ctx context.Context, ev mcp.ToolInvocationEvent) {
	statusCode := http.StatusOK
	if ev.Denied {
		statusCode = http.StatusForbidden
	} else if ev.Blocked {
		statusCode = http.StatusBadRequest
	} else if !ev.Success {
		statusCode = http.StatusBadGateway
	}
	orgID, teamID, userID, keyID, keyName := extractCallerSpendIdentity(ctx)
	reqID := RequestIDFromContext(ctx)
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	s.recordEnterpriseSpend(ctx, &store.SpendLog{
		RequestID:  reqID,
		Timestamp:  ts,
		OrgID:      orgID,
		TeamID:     teamID,
		UserID:     userID,
		KeyID:      keyID,
		KeyName:    keyName,
		Provider:   "mcp:" + ev.Server,
		Model:      ev.ToolName,
		Endpoint:   "/v1/mcp",
		StatusCode: statusCode,
		LatencyMs:  max(ev.Duration.Milliseconds(), 0),
		CostUSD:    ev.CostUSD,
		ErrorMsg:   ev.Error,
		Metadata: map[string]string{
			"mcp_server": ev.Server,
			"mcp_tool":   ev.ToolName,
			"caller_id":  ev.CallerID,
		},
	})
}

func (s *ModelProxy) getMCPOAuthServer() *mcp.OAuthServer {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	oa := s.mcpOAuth
	s.mutex.RUnlock()
	return oa
}

func extractBearerHeader(r *http.Request) string {
	if r == nil {
		return ""
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

func enrichMCPContext(r *http.Request) *http.Request {
	if r == nil {
		return nil
	}
	ctx := r.Context()
	if ts := strings.TrimSpace(r.Header.Get(mcp.HeaderMCPToolset)); ts != "" {
		ctx = mcp.WithToolset(ctx, ts)
	}
	ctx = mcp.WithCallerHeaders(ctx, r.Header)
	if tok := extractBearerHeader(r); tok != "" {
		ctx = mcp.WithCallerBearerToken(ctx, tok)
	}
	return r.WithContext(ctx)
}

func mcpOAuthClaimsToIdentity(claims *mcp.AccessTokenClaims) auth.Identity {
	if claims == nil {
		return auth.AnonymousIdentity()
	}
	meta := map[string]string{
		"auth_method":     "mcp_oauth",
		"oauth_client_id": claims.ClientID,
		"oauth_scope":     claims.Scope,
	}
	for _, sc := range claims.Scopes {
		if sc == "mcp:tools" || sc == "mcp:*" || sc == "*" {
			meta[mcp.MetadataAllowedToolsKey] = "*"
			break
		}
	}
	sub := strings.TrimSpace(claims.Subject)
	if sub == "" {
		sub = strings.TrimSpace(claims.ClientID)
	}
	if sub == "" {
		sub = "oauth-client"
	}
	vk := &auth.VirtualKey{
		ID:       "mcp_oauth:" + sub,
		Name:     claims.ClientID,
		IsActive: true,
		Metadata: meta,
	}
	return auth.VirtualKeyIdentity(vk)
}

// HandleMCPAuthentication authenticates /v1/mcp* requests via standard Ogem auth.Gate
// OR verified MCP OAuth 2.1 Bearer access tokens, enriching context with toolset,
// caller headers, and bearer token passthrough.
func (s *ModelProxy) HandleMCPAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, decision := s.getAuthGate().Authenticate(r)
		if decision != auth.DecisionAllow {
			if oa := s.getMCPOAuthServer(); oa != nil {
				if claims, err := oa.ValidateBearerRequest(r); err == nil && claims != nil {
					id = mcpOAuthClaimsToIdentity(claims)
					decision = auth.DecisionAllow
				} else {
					oa.WriteUnauthorized(w, r, "invalid_token", "Valid API key or MCP OAuth bearer token is required")
					return
				}
			}
		}
		if !decision.WriteRejection(w) {
			return
		}
		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := enrichMCPContext(r.WithContext(ctx))
		if !s.enforceInboundRateLimit(w, authedReq, false) {
			return
		}
		handler(w, authedReq)
	}
}

// HandleMCPLegacySSE implements GET /v1/mcp/sse legacy HTTP+SSE MCP transport.
func (s *ModelProxy) HandleMCPLegacySSE(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleLegacySSE(w, enrichMCPContext(r))
}

// HandleMCPLegacyMessages implements POST /v1/mcp/messages legacy HTTP+SSE MCP transport.
func (s *ModelProxy) HandleMCPLegacyMessages(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleLegacyMessages(w, enrichMCPContext(r))
}

// MCP OAuth 2.1 Discovery, Dynamic Client Registration, Authorization & Token endpoints.

func (s *ModelProxy) HandleMCPOAuthProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	oa := s.getMCPOAuthServer()
	if oa == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_oauth_disabled", "MCP OAuth 2.1 is not enabled")
		return
	}
	oa.HandleProtectedResourceMetadata(w, r)
}

func (s *ModelProxy) HandleMCPOAuthAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	oa := s.getMCPOAuthServer()
	if oa == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_oauth_disabled", "MCP OAuth 2.1 is not enabled")
		return
	}
	oa.HandleAuthorizationServerMetadata(w, r)
}

func (s *ModelProxy) HandleMCPOAuthRegister(w http.ResponseWriter, r *http.Request) {
	oa := s.getMCPOAuthServer()
	if oa == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_oauth_disabled", "MCP OAuth 2.1 is not enabled")
		return
	}
	oa.HandleRegister(w, r)
}

func (s *ModelProxy) HandleMCPOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	oa := s.getMCPOAuthServer()
	if oa == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_oauth_disabled", "MCP OAuth 2.1 is not enabled")
		return
	}
	req := r
	if id, dec := s.getAuthGate().Authenticate(r); dec == auth.DecisionAllow && id.Role() != auth.RoleAnonymous {
		req = r.WithContext(auth.WithIdentity(r.Context(), id))
	}
	oa.HandleAuthorize(w, req)
}

func (s *ModelProxy) HandleMCPOAuthToken(w http.ResponseWriter, r *http.Request) {
	oa := s.getMCPOAuthServer()
	if oa == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_oauth_disabled", "MCP OAuth 2.1 is not enabled")
		return
	}
	oa.HandleToken(w, r)
}

// HandleAdminMCPServers implements GET and POST /admin/api/mcp/servers.
func (s *ModelProxy) HandleAdminMCPServers(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
			return
		}
		gw := s.getMCPGateway()
		var servers []mcp.ServerStatus
		if gw != nil {
			servers = gw.ListServers()
		}
		if servers == nil {
			servers = []mcp.ServerStatus{}
		}
		if err := writeJSON(w, map[string]any{
			"object": "list",
			"data":   servers,
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode MCP servers list", "error", err)
		}

	case http.MethodPost:
		if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
			return
		}
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		srvCfg, err := decodeMCPServerConfigPayload(bodyBytes)
		if err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_mcp_server", sanitizePublicErrorMessage(err.Error(), "Invalid MCP server configuration"))
			return
		}

		// Lazily initialize MCP gateway if none existed yet.
		s.mutex.Lock()
		gw := s.mcpGateway
		if gw == nil {
			created, createErr := s.createEmptyMCPGateway(s.config)
			if createErr != nil {
				s.mutex.Unlock()
				protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "mcp_init_failed", "Failed to initialize MCP gateway")
				return
			}
			s.mcpGateway = created
			s.refreshRuntimeSnapshotLocked()
			gw = created
		}
		s.mutex.Unlock()

		if err := gw.AddServer(r.Context(), srvCfg); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "mcp_server_add_failed", sanitizePublicErrorMessage(err.Error(), "Failed to add MCP server"))
			return
		}

		if st := s.SQLStore(); st != nil {
			cfgBytes, _ := json.Marshal(srvCfg)
			rec := &store.MCPServerRecord{
				Name:       srvCfg.Name,
				ConfigJSON: string(cfgBytes),
				Enabled:    srvCfg.Enabled,
			}
			if upsertErr := st.UpsertMCPServer(r.Context(), rec); upsertErr != nil {
				_ = gw.RemoveServer(srvCfg.Name)
				protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "mcp_server_persist_failed", "Failed to persist MCP server")
				return
			}
		}

		s.emitControlPlaneAudit(r, "upsert", "mcp_server", srvCfg.Name, "success", map[string]any{
			"transport": srvCfg.Transport,
			"enabled":   srvCfg.Enabled,
		})

		var createdStatus mcp.ServerStatus
		for _, item := range gw.ListServers() {
			if item.Name == srvCfg.Name {
				createdStatus = item
				break
			}
		}
		w.WriteHeader(http.StatusCreated)
		if err := writeJSON(w, createdStatus); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode MCP server create response", "error", err)
		}

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// HandleAdminMCPServerByName implements DELETE /admin/api/mcp/servers/{name}.
func (s *ModelProxy) HandleAdminMCPServerByName(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodDelete {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/mcp/servers/"), "/")
	if name == "" || strings.Contains(name, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_server_name", "MCP server name is required")
		return
	}

	removedLive := false
	if gw := s.getMCPGateway(); gw != nil {
		if err := gw.RemoveServer(name); err == nil {
			removedLive = true
		}
	}
	removedDB := false
	if st := s.SQLStore(); st != nil {
		if err := st.DeleteMCPServer(r.Context(), name); err == nil {
			removedDB = true
		} else if !errors.Is(err, store.ErrNotFound) {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "mcp_server_delete_failed", "Failed to delete MCP server")
			return
		}
	}
	if !removedLive && !removedDB {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "mcp_server_not_found", "MCP server not found")
		return
	}
	s.emitControlPlaneAudit(r, "delete", "mcp_server", name, "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

// HandleAdminMCPToolsets implements GET /admin/api/mcp/toolsets.
func (s *ModelProxy) HandleAdminMCPToolsets(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
		return
	}
	toolsets := map[string][]string{}
	if gw := s.getMCPGateway(); gw != nil {
		if ts := gw.GetToolsets(); len(ts) > 0 {
			toolsets = ts
		}
	}
	if err := writeJSON(w, map[string]any{"toolsets": toolsets}); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode MCP toolsets response", "error", err)
	}
}

func decodeMCPServerConfigPayload(body []byte) (mcp.ServerConfig, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("invalid JSON payload: %w", err)
	}
	var timeout time.Duration
	if rawTimeout, ok := raw["timeout"]; ok && len(rawTimeout) > 0 && string(rawTimeout) != "null" {
		var strTimeout string
		if err := json.Unmarshal(rawTimeout, &strTimeout); err == nil {
			if strings.TrimSpace(strTimeout) != "" {
				parsed, parseErr := time.ParseDuration(strings.TrimSpace(strTimeout))
				if parseErr != nil || parsed <= 0 {
					return mcp.ServerConfig{}, fmt.Errorf("invalid timeout %q", strTimeout)
				}
				timeout = parsed
			}
			delete(raw, "timeout")
		}
	}
	reencoded, err := json.Marshal(raw)
	if err != nil {
		return mcp.ServerConfig{}, err
	}
	var cfg mcp.ServerConfig
	if err := json.Unmarshal(reencoded, &cfg); err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("invalid MCP server config: %w", err)
	}
	if timeout > 0 {
		cfg.Timeout = timeout
	}
	if _, hasEnabled := raw["enabled"]; !hasEnabled {
		cfg.Enabled = true
	}
	if strings.TrimSpace(cfg.Name) == "" {
		return mcp.ServerConfig{}, errors.New("server name is required")
	}
	return cfg, nil
}

// ---------------------------------------------------------------------------
// A2A Protocol Proxy & Registry
// ---------------------------------------------------------------------------

func (s *ModelProxy) buildA2AGateway(ctx context.Context, cfg *config.Config) (*a2a.Gateway, error) {
	var baseURL string
	if cfg != nil && cfg.A2A != nil {
		baseURL = cfg.A2A.BaseURL
	}

	var prePipe, postPipe *guardrails.Pipeline
	if s.policyRouter != nil {
		prePipe = s.policyRouter.Resolve("", "", "", guardrails.ModePreCall)
		postPipe = s.policyRouter.Resolve("", "", "", guardrails.ModePostCall)
	}
	if (prePipe == nil || prePipe.Len() == 0) && s.guardrails != nil {
		prePipe = s.guardrails
	}
	if (postPipe == nil || postPipe.Len() == 0) && s.guardrails != nil {
		postPipe = s.guardrails
	}

	gw := a2a.NewGateway(a2a.GatewayConfig{
		Store:          s.sqlStore,
		BaseURL:        baseURL,
		Logger:         s.logger,
		PreGuardrails:  prePipe,
		PostGuardrails: postPipe,
		MeteringHook:   s.a2aMeteringHook,
	})

	if s.sqlStore != nil {
		if err := gw.LoadFromStore(ctx); err != nil && s.logger != nil {
			s.logger.Warnw("Failed to load A2A agents from SQL store", "error", err)
		}
	}

	if cfg != nil && cfg.A2A != nil && len(cfg.A2A.Agents) > 0 {
		for i := range cfg.A2A.Agents {
			ag := cfg.A2A.Agents[i]
			if cfg.A2A.AllowPrivateNetworks {
				ag.AdapterConfig.AllowPrivateNetworks = true
			}
			if _, exists := gw.GetAgent(ag.ID); exists {
				continue
			}
			if _, exists := gw.GetAgent(ag.Name); exists {
				continue
			}
			if _, err := gw.RegisterAgent(ctx, &ag); err != nil {
				return nil, fmt.Errorf("register configured A2A agent %q: %w", ag.Name, err)
			}
		}
	}

	return gw, nil
}

func (s *ModelProxy) a2aMeteringHook(ctx context.Context, ev a2a.InvocationEvent) {
	statusCode := http.StatusOK
	if ev.Killed {
		statusCode = http.StatusLocked
	} else if ev.Denied {
		statusCode = http.StatusForbidden
	} else if ev.Blocked {
		statusCode = http.StatusBadRequest
	} else if !ev.Success {
		statusCode = http.StatusBadGateway
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	s.recordEnterpriseSpend(ctx, &store.SpendLog{
		RequestID:  RequestIDFromContext(ctx),
		Timestamp:  ts,
		OrgID:      ev.OrgID,
		TeamID:     ev.TeamID,
		UserID:     ev.UserID,
		KeyID:      ev.KeyID,
		Provider:   "a2a:" + ev.Adapter,
		Model:      ev.AgentName,
		Endpoint:   "/a2a/" + ev.AgentID,
		StatusCode: statusCode,
		LatencyMs:  max(ev.Duration.Milliseconds(), 0),
		CostUSD:    ev.CostUSD,
		Stream:     ev.Streaming,
		ErrorMsg:   ev.Error,
		Metadata: map[string]string{
			"agent_id": ev.AgentID,
			"adapter":  ev.Adapter,
			"method":   ev.Method,
		},
	})
}

func (s *ModelProxy) getA2AGateway() *a2a.Gateway {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	gw := s.a2aGateway
	s.mutex.RUnlock()
	return gw
}

// HandleA2ACatalogCard implements GET /.well-known/agent.json and /.well-known/agent-card.json.
func (s *ModelProxy) HandleA2ACatalogCard(w http.ResponseWriter, r *http.Request) {
	gw := s.getA2AGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "a2a_disabled", "A2A gateway is not initialized")
		return
	}
	req := r
	if id, dec := s.getAuthGate().Authenticate(r); dec == auth.DecisionAllow {
		req = r.WithContext(auth.WithIdentity(r.Context(), id))
	}
	gw.HandleCatalogAgentCard(w, req)
}

// HandleA2ARoute dispatches /a2a/{id}/.well-known/agent*.json, /a2a/{id}, /a2a/{id}/message/send, and /a2a/{id}/message/stream.
func (s *ModelProxy) HandleA2ARoute(w http.ResponseWriter, r *http.Request) {
	gw := s.getA2AGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "a2a_disabled", "A2A gateway is not initialized")
		return
	}
	trimmed := strings.TrimRight(r.URL.Path, "/")
	if strings.HasSuffix(trimmed, "/.well-known/agent.json") || strings.HasSuffix(trimmed, "/.well-known/agent-card.json") {
		gw.HandleAgentCard(w, r)
		return
	}
	gw.HandleRPC(w, r)
}

// HandleA2AAgentsCRUD implements /v1/agents* CRUD + kill-switch + resume.
func (s *ModelProxy) HandleA2AAgentsCRUD(w http.ResponseWriter, r *http.Request) {
	gw := s.getA2AGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "a2a_disabled", "A2A gateway is not initialized")
		return
	}
	gw.HandleAgentsCRUD(w, r)
}

// HandleAdminA2AAgents implements RBAC-guarded /admin/api/agents* control-plane aliases.
func (s *ModelProxy) HandleAdminA2AAgents(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	perm := auth.PermConfigReload
	if r.Method == http.MethodGet {
		perm = auth.PermProvidersRead
	}
	if !auth.Enforce(s.RequirePermission(perm), w, r) {
		return
	}
	gw := s.getA2AGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "a2a_disabled", "A2A gateway is not initialized")
		return
	}
	rewritten := rewritePathPrefix(r, "/admin/api/agents", "/v1/agents")
	gw.HandleAgentsCRUD(w, rewritten)
}

// ---------------------------------------------------------------------------
// Enterprise Guardrails PolicyRouter & Dynamic CRUD
// ---------------------------------------------------------------------------

func (s *ModelProxy) buildPolicyRouter(ctx context.Context, cfg *config.Config) (*guardrails.PolicyRouter, error) {
	failureMode := guardrails.FailureModeClosed
	if cfg != nil && cfg.Guardrails != nil && strings.TrimSpace(cfg.Guardrails.FailureMode) != "" {
		if parsed, err := guardrails.ParseFailureMode(cfg.Guardrails.FailureMode); err == nil {
			failureMode = parsed
		}
	}

	router := guardrails.NewPolicyRouter(failureMode, s.logger)
	router.SetShadowCallback(s.guardrailShadowCallback)

	// Register static YAML guardrail_policies.
	if cfg != nil {
		for i, pol := range cfg.GuardrailPolicies {
			if !pol.Enabled {
				continue
			}
			mode := guardrails.ModePreCall
			if strings.TrimSpace(pol.Mode) != "" {
				parsed, err := guardrails.ParseExecutionMode(pol.Mode)
				if err != nil {
					return nil, fmt.Errorf("guardrail_policies[%d] (%s): %w", i, pol.Name, err)
				}
				mode = parsed
			}
			cfgBytes, err := json.Marshal(pol.Config)
			if err != nil {
				return nil, fmt.Errorf("guardrail_policies[%d] (%s): marshal config: %w", i, pol.Name, err)
			}
			// Compile raw rail (pass ModePreCall when ModeLoggingOnly so AddPolicy wraps with router's ShadowCallback).
			buildMode := string(mode)
			if mode == guardrails.ModeLoggingOnly {
				buildMode = string(guardrails.ModePreCall)
			}
			rec := &store.GuardrailPolicyRecord{
				ID:          fmt.Sprintf("cfg:%s", strings.TrimSpace(pol.Name)),
				Name:        strings.TrimSpace(pol.Name),
				Kind:        strings.TrimSpace(pol.Kind),
				Mode:        buildMode,
				ConfigJSON:  string(cfgBytes),
				ScopeOrgID:  strings.TrimSpace(pol.ScopeOrgID),
				ScopeTeamID: strings.TrimSpace(pol.ScopeTeamID),
				ScopeKeyID:  strings.TrimSpace(pol.ScopeKeyID),
				Enabled:     true,
			}
			rail, err := guardrails.BuildGuardrailFromRecord(rec)
			if err != nil {
				return nil, fmt.Errorf("guardrail_policies[%d] (%s): %w", i, pol.Name, err)
			}
			if err := router.AddPolicy(guardrails.ScopedPolicy{
				ID:          rec.ID,
				Name:        rec.Name,
				Mode:        mode,
				ScopeOrgID:  rec.ScopeOrgID,
				ScopeTeamID: rec.ScopeTeamID,
				ScopeKeyID:  rec.ScopeKeyID,
				Guardrail:   rail,
			}); err != nil {
				return nil, fmt.Errorf("guardrail_policies[%d] (%s): %w", i, pol.Name, err)
			}
		}
	}

	// Load dynamic policies from SQL store when available.
	if s.sqlStore != nil {
		records, err := s.sqlStore.ListGuardrailPolicies(ctx)
		if err != nil {
			return nil, fmt.Errorf("load guardrail policies from store: %w", err)
		}
		if len(records) > 0 {
			if err := router.Reload(records); err != nil {
				return nil, fmt.Errorf("compile persisted guardrail policies: %w", err)
			}
		}
	}

	return router, nil
}

func (s *ModelProxy) guardrailShadowCallback(input guardrails.EvaluationInput, res guardrails.EvaluationResult) {
	if s.logger != nil && res.Action != guardrails.ActionAllow {
		s.logger.Warnw("Shadow guardrail triggered (logging_only)",
			"guardrail", res.Guardrail,
			"action", res.Action,
			"phase", input.Phase,
			"model", input.Model,
			"tenant_id", input.TenantID,
			"reason", res.Reason,
			"score", res.Score,
		)
	}
	al := s.AuditLogger()
	if al != nil && res.Action != guardrails.ActionAllow {
		al.LogEventSync(security.AuditEvent{
			Timestamp: time.Now().UTC(),
			Type:      security.AuditEventSecurityEvent,
			Severity:  security.AuditSeverityWarning,
			Resource:  "guardrail_shadow",
			Action:    string(res.Action),
			Result:    "shadow_logged",
			Message:   fmt.Sprintf("shadow guardrail %s would %s (%s)", res.Guardrail, res.Action, res.Reason),
			Details: map[string]any{
				"guardrail": res.Guardrail,
				"phase":     string(input.Phase),
				"model":     input.Model,
				"tenant_id": input.TenantID,
				"score":     res.Score,
			},
		})
	}
}

func (s *ModelProxy) getPolicyRouter() *guardrails.PolicyRouter {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.policyRouter
	}
	s.mutex.RLock()
	r := s.policyRouter
	s.mutex.RUnlock()
	return r
}

func (s *ModelProxy) getActivePolicyRouter() *guardrails.PolicyRouter {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		if !snap.hasGuardrailPolicies {
			return nil
		}
		return snap.policyRouter
	}
	r := s.getPolicyRouter()
	if r == nil || len(r.Policies()) == 0 {
		return nil
	}
	return r
}

func (s *ModelProxy) reloadPolicyRouter(ctx context.Context) error {
	router := s.getPolicyRouter()
	st := s.SQLStore()
	if router == nil || st == nil {
		return nil
	}
	records, err := st.ListGuardrailPolicies(ctx)
	if err != nil {
		return err
	}
	if err := router.Reload(records); err != nil {
		return err
	}

	// Refresh MCP and A2A gateway guardrail pipelines live.
	if mcpGW := s.getMCPGateway(); mcpGW != nil {
		mcpGW.SetGuardrails(
			router.Resolve("", "", "", guardrails.ModePreMCPCall),
			router.Resolve("", "", "", guardrails.ModePostMCPCall),
		)
	}
	if a2aGW := s.getA2AGateway(); a2aGW != nil {
		pre := router.Resolve("", "", "", guardrails.ModePreCall)
		post := router.Resolve("", "", "", guardrails.ModePostCall)
		if (pre == nil || pre.Len() == 0) && s.getGuardrails() != nil {
			pre = s.getGuardrails()
		}
		if (post == nil || post.Len() == 0) && s.getGuardrails() != nil {
			post = s.getGuardrails()
		}
		a2aGW.SetGuardrails(pre, post)
	}

	s.policyEpoch.Add(1)
	s.mutex.Lock()
	s.refreshRuntimeSnapshotLocked()
	s.mutex.Unlock()
	if cm := s.getCacheManager(); cm != nil {
		cm.SetPolicyVersion(s.policyVersion())
	}
	return nil
}

func extractCallerGuardrailScope(ctx context.Context) (orgID, teamID, keyID string) {
	id := auth.IdentityFromContext(ctx)
	if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
		keyID = vk.ID
		orgID = vk.OrgID
		teamID = vk.TeamID
		if vk.Metadata != nil {
			if orgID == "" {
				orgID = strings.TrimSpace(vk.Metadata["org_id"])
			}
			if teamID == "" {
				teamID = strings.TrimSpace(vk.Metadata["team_id"])
			}
		}
	}
	return orgID, teamID, keyID
}

func (s *ModelProxy) resolvePreCallPipelines(ctx context.Context) []*guardrails.Pipeline {
	base := s.getGuardrails()
	router := s.getActivePolicyRouter()
	if (base == nil || base.Len() == 0) && router == nil {
		return nil
	}
	var pipes []*guardrails.Pipeline
	if base != nil && base.Len() > 0 {
		pipes = append(pipes, base)
	}
	if router != nil {
		orgID, teamID, keyID := extractCallerGuardrailScope(ctx)
		if p := router.Resolve(orgID, teamID, keyID, guardrails.ModePreCall); p != nil && p.Len() > 0 {
			pipes = append(pipes, p)
		}
		if shadow := router.Resolve(orgID, teamID, keyID, guardrails.ModeLoggingOnly); shadow != nil && shadow.Len() > 0 {
			pipes = append(pipes, shadow)
		}
	}
	return pipes
}

func (s *ModelProxy) resolvePostCallPipelines(ctx context.Context) []*guardrails.Pipeline {
	base := s.getGuardrails()
	router := s.getActivePolicyRouter()
	if (base == nil || base.Len() == 0) && router == nil {
		return nil
	}
	var pipes []*guardrails.Pipeline
	if base != nil && base.Len() > 0 {
		pipes = append(pipes, base)
	}
	if router != nil {
		orgID, teamID, keyID := extractCallerGuardrailScope(ctx)
		if p := router.Resolve(orgID, teamID, keyID, guardrails.ModePostCall); p != nil && p.Len() > 0 {
			pipes = append(pipes, p)
		}
	}
	return pipes
}

func (s *ModelProxy) resolveDuringCallPipeline(ctx context.Context) *guardrails.Pipeline {
	router := s.getActivePolicyRouter()
	if router == nil {
		return nil
	}
	orgID, teamID, keyID := extractCallerGuardrailScope(ctx)
	p := router.Resolve(orgID, teamID, keyID, guardrails.ModeDuringCall)
	if p == nil || p.Len() == 0 {
		return nil
	}
	return p
}

func evaluatePipelinesSequential(
	ctx context.Context,
	pipelines []*guardrails.Pipeline,
	input guardrails.EvaluationInput,
) (guardrails.EvaluationResult, error) {
	current := input
	finalRes := guardrails.EvaluationResult{Action: guardrails.ActionAllow}
	masked := false

	for _, pipe := range pipelines {
		if pipe == nil || pipe.Len() == 0 {
			continue
		}
		res, err := pipe.Evaluate(ctx, current)
		if err != nil || res.Action == guardrails.ActionBlock {
			return res, err
		}
		if res.Action == guardrails.ActionMask {
			current.Content = res.ModifiedContent
			finalRes = res
			masked = true
		} else if !masked && res.Action == guardrails.ActionFlag {
			finalRes = res
		}
	}
	if masked {
		finalRes.Action = guardrails.ActionMask
		finalRes.ModifiedContent = current.Content
	}
	return finalRes, nil
}

func collectChatRequestPromptText(req *openai.ChatCompletionRequest) string {
	if req == nil {
		return ""
	}
	var b strings.Builder
	for i := range req.Messages {
		mc := req.Messages[i].Content
		if mc == nil {
			continue
		}
		if mc.String != nil && *mc.String != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(*mc.String)
		}
		for _, part := range mc.Parts {
			if part.HasText() {
				if txt := part.GetText(); txt != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(txt)
				}
			}
		}
	}
	return b.String()
}

// HandleAdminGuardrails implements GET and POST /admin/api/guardrails.
func (s *ModelProxy) HandleAdminGuardrails(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	switch r.Method {
	case http.MethodGet:
		if !auth.Enforce(s.RequirePermission(auth.PermProvidersRead), w, r) {
			return
		}
		type guardrailListItem struct {
			ID          string         `json:"id"`
			Name        string         `json:"name"`
			Kind        string         `json:"kind"`
			Mode        string         `json:"mode"`
			Config      map[string]any `json:"config,omitempty"`
			ScopeOrgID  string         `json:"scope_org_id,omitempty"`
			ScopeTeamID string         `json:"scope_team_id,omitempty"`
			ScopeKeyID  string         `json:"scope_key_id,omitempty"`
			Enabled     bool           `json:"enabled"`
			Source      string         `json:"source"`
			CreatedAt   *time.Time     `json:"created_at,omitempty"`
			UpdatedAt   *time.Time     `json:"updated_at,omitempty"`
		}

		items := make([]guardrailListItem, 0)
		s.mutex.RLock()
		if s.config != nil {
			redactedCfg := s.config.Redacted()
			for _, pol := range redactedCfg.GuardrailPolicies {
				mode := strings.TrimSpace(pol.Mode)
				if mode == "" {
					mode = string(guardrails.ModePreCall)
				}
				items = append(items, guardrailListItem{
					ID:          "cfg:" + pol.Name,
					Name:        pol.Name,
					Kind:        pol.Kind,
					Mode:        mode,
					Config:      pol.Config,
					ScopeOrgID:  pol.ScopeOrgID,
					ScopeTeamID: pol.ScopeTeamID,
					ScopeKeyID:  pol.ScopeKeyID,
					Enabled:     pol.Enabled,
					Source:      "config",
				})
			}
		}
		s.mutex.RUnlock()

		if st := s.SQLStore(); st != nil {
			recs, err := st.ListGuardrailPolicies(r.Context())
			if err != nil {
				protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "guardrails_list_failed", "Failed to list guardrail policies")
				return
			}
			for _, rec := range recs {
				var parsed map[string]any
				if strings.TrimSpace(rec.ConfigJSON) != "" {
					_ = json.Unmarshal([]byte(rec.ConfigJSON), &parsed)
				}
				createdAt := rec.CreatedAt
				updatedAt := rec.UpdatedAt
				items = append(items, guardrailListItem{
					ID:          rec.ID,
					Name:        rec.Name,
					Kind:        rec.Kind,
					Mode:        rec.Mode,
					Config:      redactGuardrailMap(parsed),
					ScopeOrgID:  rec.ScopeOrgID,
					ScopeTeamID: rec.ScopeTeamID,
					ScopeKeyID:  rec.ScopeKeyID,
					Enabled:     rec.Enabled,
					Source:      "database",
					CreatedAt:   &createdAt,
					UpdatedAt:   &updatedAt,
				})
			}
		}

		if err := writeJSON(w, map[string]any{
			"object": "list",
			"data":   items,
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode guardrails list response", "error", err)
		}

	case http.MethodPost:
		if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
			return
		}
		st := s.SQLStore()
		if st == nil {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "SQL storage is required for dynamic guardrail policies")
			return
		}
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
		if err != nil {
			writeBodyReadError(w, err)
			return
		}
		var req struct {
			ID          string         `json:"id,omitempty"`
			Name        string         `json:"name"`
			Kind        string         `json:"kind"`
			Mode        string         `json:"mode,omitempty"`
			Config      map[string]any `json:"config,omitempty"`
			ConfigJSON  string         `json:"config_json,omitempty"`
			ScopeOrgID  string         `json:"scope_org_id,omitempty"`
			ScopeTeamID string         `json:"scope_team_id,omitempty"`
			ScopeKeyID  string         `json:"scope_key_id,omitempty"`
			Enabled     *bool          `json:"enabled,omitempty"`
		}
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid guardrail policy JSON")
			return
		}
		if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Kind) == "" {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_guardrail", "name and kind are required")
			return
		}
		mode := strings.TrimSpace(req.Mode)
		if mode == "" {
			mode = string(guardrails.ModePreCall)
		}
		if _, err := guardrails.ParseExecutionMode(mode); err != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_mode", sanitizePublicErrorMessage(err.Error(), "Invalid execution mode"))
			return
		}
		cfgJSON := strings.TrimSpace(req.ConfigJSON)
		if cfgJSON == "" {
			if req.Config != nil {
				rawCfg, mErr := json.Marshal(req.Config)
				if mErr != nil {
					protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_config", "Failed to marshal guardrail config")
					return
				}
				cfgJSON = string(rawCfg)
			} else {
				cfgJSON = "{}"
			}
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}

		rec := &store.GuardrailPolicyRecord{
			ID:          strings.TrimSpace(req.ID),
			Name:        strings.TrimSpace(req.Name),
			Kind:        strings.TrimSpace(req.Kind),
			Mode:        mode,
			ConfigJSON:  cfgJSON,
			ScopeOrgID:  strings.TrimSpace(req.ScopeOrgID),
			ScopeTeamID: strings.TrimSpace(req.ScopeTeamID),
			ScopeKeyID:  strings.TrimSpace(req.ScopeKeyID),
			Enabled:     enabled,
		}

		// Validate compilation before persisting.
		if _, buildErr := guardrails.BuildGuardrailFromRecord(rec); buildErr != nil {
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_guardrail_config", sanitizePublicErrorMessage(buildErr.Error(), "Invalid guardrail policy configuration"))
			return
		}

		if err := st.UpsertGuardrailPolicy(r.Context(), rec); err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "guardrail_save_failed", "Failed to save guardrail policy")
			return
		}
		if err := s.reloadPolicyRouter(r.Context()); err != nil {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "guardrail_reload_failed", "Failed to activate guardrail policy")
			return
		}
		s.emitControlPlaneAudit(r, "upsert", "guardrail_policy", rec.ID, "success", map[string]any{
			"name": rec.Name,
			"kind": rec.Kind,
			"mode": rec.Mode,
		})

		var parsedCfg map[string]any
		_ = json.Unmarshal([]byte(rec.ConfigJSON), &parsedCfg)
		w.WriteHeader(http.StatusCreated)
		if err := writeJSON(w, map[string]any{
			"id":            rec.ID,
			"name":          rec.Name,
			"kind":          rec.Kind,
			"mode":          rec.Mode,
			"config":        redactGuardrailMap(parsedCfg),
			"scope_org_id":  rec.ScopeOrgID,
			"scope_team_id": rec.ScopeTeamID,
			"scope_key_id":  rec.ScopeKeyID,
			"enabled":       rec.Enabled,
			"created_at":    rec.CreatedAt,
			"updated_at":    rec.UpdatedAt,
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode guardrail create response", "error", err)
		}

	default:
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// HandleAdminGuardrailByID implements DELETE /admin/api/guardrails/{id}.
func (s *ModelProxy) HandleAdminGuardrailByID(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if r.Method != http.MethodDelete {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !auth.Enforce(s.RequirePermission(auth.PermConfigReload), w, r) {
		return
	}
	st := s.SQLStore()
	if st == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "SQL storage is required for dynamic guardrail policies")
		return
	}
	policyID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/guardrails/"), "/")
	if policyID == "" || strings.Contains(policyID, "/") {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_policy_id", "Guardrail policy ID is required")
		return
	}
	if err := st.DeleteGuardrailPolicy(r.Context(), policyID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "guardrail_not_found", "Guardrail policy not found")
			return
		}
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "guardrail_delete_failed", "Failed to delete guardrail policy")
		return
	}
	if err := s.reloadPolicyRouter(r.Context()); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to reload policy router after deletion", "policy_id", policyID, "error", err)
	}
	s.emitControlPlaneAudit(r, "delete", "guardrail_policy", policyID, "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

func redactGuardrailMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		lower := strings.ToLower(strings.TrimSpace(k))
		isSecret := strings.Contains(lower, "api_key") ||
			strings.Contains(lower, "apikey") ||
			strings.Contains(lower, "secret") ||
			strings.Contains(lower, "token") ||
			strings.Contains(lower, "password") ||
			strings.Contains(lower, "authorization") ||
			strings.Contains(lower, "access_key")
		switch typed := v.(type) {
		case string:
			if isSecret && typed != "" {
				out[k] = "[REDACTED]"
			} else {
				out[k] = typed
			}
		case map[string]any:
			if lower == "headers" {
				masked := make(map[string]any, len(typed))
				for hk := range typed {
					masked[hk] = "[REDACTED]"
				}
				out[k] = masked
			} else {
				out[k] = redactGuardrailMap(typed)
			}
		default:
			out[k] = v
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Native Cloud Passthroughs (Bedrock, Vertex, Gemini/Vertex Live WS)
// ---------------------------------------------------------------------------

func (s *ModelProxy) initCloudPassthroughs(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	var zapLogger *zap.Logger
	if s.logger != nil {
		zapLogger = s.logger.Desugar()
	}

	// Bedrock passthrough
	var bedrockCfg *passthrough.BedrockPassthroughConfig
	if cfg.CloudPassthrough != nil && cfg.CloudPassthrough.Bedrock != nil {
		cp := *cfg.CloudPassthrough.Bedrock
		if cp.Enabled || strings.TrimSpace(cp.Region) != "" || strings.TrimSpace(cp.EndpointOverride) != "" {
			bedrockCfg = &cp
		}
	} else if strings.TrimSpace(cfg.BedrockRegion) != "" {
		bedrockCfg = &passthrough.BedrockPassthroughConfig{
			Enabled: true,
			Region:  cfg.BedrockRegion,
		}
	}
	if bedrockCfg != nil {
		if strings.TrimSpace(bedrockCfg.Region) == "" {
			bedrockCfg.Region = cfg.BedrockRegion
		}
		if strings.TrimSpace(bedrockCfg.AccessKeyID) == "" {
			bedrockCfg.AccessKeyID = cfg.BedrockAccessKeyID
		}
		if strings.TrimSpace(bedrockCfg.SecretAccessKey) == "" {
			bedrockCfg.SecretAccessKey = cfg.BedrockSecretAccessKey
		}
		if strings.TrimSpace(bedrockCfg.SessionToken) == "" {
			bedrockCfg.SessionToken = cfg.BedrockSessionToken
		}
		bedrockCfg.UsageCallback = s.cloudPassthroughUsageCallback
		bedrockCfg.Logger = zapLogger
		h, err := passthrough.NewBedrockHandler(*bedrockCfg)
		if err != nil {
			return fmt.Errorf("failed to initialize Bedrock passthrough: %w", err)
		}
		s.bedrockPassthrough = h
	}

	// Vertex passthrough
	var vertexCfg *passthrough.VertexPassthroughConfig
	if cfg.CloudPassthrough != nil && cfg.CloudPassthrough.Vertex != nil {
		cp := *cfg.CloudPassthrough.Vertex
		if cp.Enabled || strings.TrimSpace(cp.Project) != "" || strings.TrimSpace(cp.EndpointOverride) != "" {
			vertexCfg = &cp
		}
	} else if strings.TrimSpace(cfg.GoogleCloudProject) != "" {
		vertexCfg = &passthrough.VertexPassthroughConfig{
			Enabled: true,
			Project: cfg.GoogleCloudProject,
		}
	}
	if vertexCfg != nil {
		if strings.TrimSpace(vertexCfg.Project) == "" {
			vertexCfg.Project = cfg.GoogleCloudProject
		}
		vertexCfg.UsageCallback = s.cloudPassthroughUsageCallback
		vertexCfg.Logger = zapLogger
		h, err := passthrough.NewVertexHandler(*vertexCfg)
		if err != nil {
			return fmt.Errorf("failed to initialize Vertex passthrough: %w", err)
		}
		s.vertexPassthrough = h
	}

	// Live WebSocket passthrough (/vertex_ai/live, /v1beta/live)
	var liveCfg *passthrough.LiveWSConfig
	if cfg.CloudPassthrough != nil && cfg.CloudPassthrough.LiveWS != nil {
		cp := *cfg.CloudPassthrough.LiveWS
		if cp.Enabled || strings.TrimSpace(cp.UpstreamURL) != "" || strings.TrimSpace(cp.VertexUpstreamURL) != "" || strings.TrimSpace(cp.StudioUpstreamURL) != "" || strings.TrimSpace(cp.VertexProject) != "" || strings.TrimSpace(cp.StudioAPIKey) != "" {
			liveCfg = &cp
		}
	} else if strings.TrimSpace(cfg.GoogleCloudProject) != "" || strings.TrimSpace(cfg.GenaiStudioApiKey) != "" {
		liveCfg = &passthrough.LiveWSConfig{
			Enabled:       true,
			VertexProject: cfg.GoogleCloudProject,
			StudioAPIKey:  cfg.GenaiStudioApiKey,
		}
	}
	if liveCfg != nil {
		if strings.TrimSpace(liveCfg.VertexProject) == "" {
			liveCfg.VertexProject = cfg.GoogleCloudProject
		}
		if strings.TrimSpace(liveCfg.StudioAPIKey) == "" {
			liveCfg.StudioAPIKey = cfg.GenaiStudioApiKey
		}
		if len(liveCfg.AllowedOrigins) == 0 && len(cfg.AllowedOrigins) > 0 {
			liveCfg.AllowedOrigins = append([]string(nil), cfg.AllowedOrigins...)
		}
		liveCfg.SessionCallback = s.liveWSSessionCallback
		liveCfg.Logger = zapLogger
		h, err := passthrough.NewLiveWSHandler(*liveCfg)
		if err != nil {
			return fmt.Errorf("failed to initialize Live WebSocket passthrough: %w", err)
		}
		s.liveWSPassthrough = h
	}

	return nil
}

func (s *ModelProxy) cloudPassthroughUsageCallback(ctx context.Context, ev passthrough.UsageEvent) {
	orgID, teamID, userID, keyID, keyName := extractCallerSpendIdentity(ctx)
	totalTokens := int64(ev.InputTokens + ev.OutputTokens)
	s.recordEnterpriseSpend(ctx, &store.SpendLog{
		RequestID:        RequestIDFromContext(ctx),
		Timestamp:        time.Now().UTC(),
		OrgID:            orgID,
		TeamID:           teamID,
		UserID:           userID,
		KeyID:            keyID,
		KeyName:          keyName,
		Provider:         ev.Provider,
		Model:            ev.Model,
		Endpoint:         ev.RequestPath,
		StatusCode:       ev.StatusCode,
		LatencyMs:        max(ev.Latency.Milliseconds(), 0),
		PromptTokens:     int64(ev.InputTokens),
		CompletionTokens: int64(ev.OutputTokens),
		TotalTokens:      totalTokens,
		CachedTokens:     int64(ev.CachedInputTokens),
		CostUSD:          ev.CostUSD,
		Stream:           ev.Streaming,
		Metadata: map[string]string{
			"passthrough_action": ev.Action,
		},
	})
}

func (s *ModelProxy) liveWSSessionCallback(ctx context.Context, ev passthrough.LiveSessionEvent) {
	orgID, teamID, userID, keyID, keyName := extractCallerSpendIdentity(ctx)
	statusCode := http.StatusSwitchingProtocols
	if ev.Error != "" {
		statusCode = http.StatusBadGateway
	}
	s.recordEnterpriseSpend(ctx, &store.SpendLog{
		RequestID:        RequestIDFromContext(ctx),
		Timestamp:        time.Now().UTC(),
		OrgID:            orgID,
		TeamID:           teamID,
		UserID:           userID,
		KeyID:            keyID,
		KeyName:          keyName,
		Provider:         ev.Provider,
		Model:            ev.Model,
		Endpoint:         ev.Path,
		StatusCode:       statusCode,
		LatencyMs:        max(ev.Duration.Milliseconds(), 0),
		PromptTokens:     int64(ev.InputTokens),
		CompletionTokens: int64(ev.OutputTokens),
		TotalTokens:      int64(ev.InputTokens + ev.OutputTokens),
		CachedTokens:     int64(ev.CachedInputTokens),
		CostUSD:          ev.CostUSD,
		Stream:           true,
		ErrorMsg:         ev.Error,
	})
}

// HandleBedrockPassthrough serves /bedrock/* native AWS Bedrock SDK passthrough requests.
func (s *ModelProxy) HandleBedrockPassthrough(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.bedrockPassthrough
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "bedrock_passthrough_disabled", "Bedrock passthrough is not configured")
		return
	}
	h.ServeHTTP(w, r)
}

// HandleVertexPassthrough serves /vertex_ai/* native Google Vertex AI SDK passthrough requests.
func (s *ModelProxy) HandleVertexPassthrough(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.vertexPassthrough
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "vertex_passthrough_disabled", "Vertex AI passthrough is not configured")
		return
	}
	h.ServeHTTP(w, r)
}

// HandleLiveWSPassthrough serves /vertex_ai/live and /v1beta/live bidirectional WebSocket proxy.
func (s *ModelProxy) HandleLiveWSPassthrough(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.liveWSPassthrough
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "live_ws_disabled", "Live WebSocket passthrough is not configured")
		return
	}
	h.ServeHTTP(w, r)
}

// HandleLiveWSAuthentication authenticates /vertex_ai/live and /v1beta/live supporting
// Bearer/API-key headers, x-goog-api-key, ?key= query param, and browser WebSocket subprotocol tokens.
func (s *ModelProxy) HandleLiveWSAuthentication(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subToken, remainingProtos := extractRealtimeSubprotocolKey(r.Header)
		authReq := r
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" &&
			strings.TrimSpace(r.Header.Get("x-api-key")) == "" &&
			strings.TrimSpace(r.Header.Get("x-litellm-api-key")) == "" {
			token := strings.TrimSpace(r.Header.Get("x-goog-api-key"))
			if token == "" {
				token = strings.TrimSpace(r.URL.Query().Get("key"))
			}
			if token == "" {
				token = subToken
			}
			if token != "" {
				cloned := r.Clone(r.Context())
				cloned.Header.Set("Authorization", "Bearer "+token)
				authReq = cloned
			}
		}

		id, decision := s.getAuthGate().Authenticate(authReq)
		if !decision.WriteRejection(w) {
			return
		}

		ctx := s.withCallerTenantContext(auth.WithIdentity(r.Context(), id))
		authedReq := r.WithContext(ctx)
		if subToken != "" {
			cloned := authedReq.Clone(ctx)
			cloned.Header.Del("Sec-WebSocket-Protocol")
			if len(remainingProtos) > 0 {
				cloned.Header.Set("Sec-WebSocket-Protocol", strings.Join(remainingProtos, ", "))
			}
			authedReq = cloned
		}
		if r.URL != nil && r.URL.RawQuery != "" {
			q := r.URL.Query()
			if q.Has("key") {
				q.Del("key")
				urlCopy := *r.URL
				urlCopy.RawQuery = q.Encode()
				cloned := authedReq.Clone(ctx)
				cloned.URL = &urlCopy
				authedReq = cloned
			}
		}
		if !s.enforceInboundRateLimit(w, authedReq, false) {
			return
		}
		handler(w, authedReq)
	}
}

// ---------------------------------------------------------------------------
// Specialized Data-Plane APIs (Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals)
// ---------------------------------------------------------------------------

func (s *ModelProxy) initSpecializedEnterpriseAPIs(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	var zapLogger *zap.Logger
	if s.logger != nil {
		zapLogger = s.logger.Desugar()
	}

	tenantExtractor := s.enterpriseTenantExtractor
	spendHook := s.enterpriseSpendHook

	chatFn := func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
		resp, _, err := s.executeChatCompletion(ctx, req, "/v1/chat/completions")
		return resp, err
	}

	embedFn := func(ctx context.Context, model string, texts []string) ([][]float64, error) {
		resp, _, err := s.generateEmbedding(ctx, &openai.EmbeddingRequest{
			Model: model,
			Input: texts,
		})
		if err != nil {
			return nil, err
		}
		if resp == nil || len(resp.Data) == 0 {
			return nil, errors.New("empty embedding response")
		}
		out := make([][]float64, len(resp.Data))
		for i, item := range resp.Data {
			vec := make([]float64, len(item.Embedding))
			for j, v := range item.Embedding {
				vec[j] = float64(v)
			}
			out[i] = vec
		}
		return out, nil
	}

	var fileReader enterpriseapi.FileReader
	if s.fileManager != nil {
		fm := s.fileManager
		fileReader = func(fileID string) (string, []byte, error) {
			fCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			scope := files.AdminScope()
			meta, err := fm.Retrieve(fCtx, scope, fileID)
			if err != nil {
				return "", nil, err
			}
			data, err := fm.GetContent(fCtx, scope, fileID)
			if err != nil {
				return "", nil, err
			}
			name := fileID
			if meta != nil && strings.TrimSpace(meta.Filename) != "" {
				name = meta.Filename
			}
			return name, data, nil
		}
	}

	if s.sqlStore != nil {
		vrHandler, err := enterpriseapi.NewVectorRAGHandler(enterpriseapi.VectorRAGConfig{
			Store:           s.sqlStore,
			Embed:           embedFn,
			Chat:            chatFn,
			FileReader:      fileReader,
			SpendHook:       spendHook,
			TenantExtractor: tenantExtractor,
			Logger:          zapLogger,
		})
		if err != nil {
			return fmt.Errorf("failed to initialize Vector/RAG handler: %w", err)
		}
		s.vectorRAGHandler = vrHandler

		promptsHandler, err := enterpriseapi.NewPromptsHandler(enterpriseapi.PromptsConfig{
			Store:           s.sqlStore,
			TenantExtractor: tenantExtractor,
			Logger:          zapLogger,
		})
		if err != nil {
			return fmt.Errorf("failed to initialize Prompts handler: %w", err)
		}
		s.promptsHandler = promptsHandler

		evalsHandler, err := enterpriseapi.NewEvalsHandler(enterpriseapi.EvalsConfig{
			Store:           s.sqlStore,
			Chat:            chatFn,
			SpendHook:       spendHook,
			TenantExtractor: tenantExtractor,
			Logger:          zapLogger,
		})
		if err != nil {
			return fmt.Errorf("failed to initialize Evals handler: %w", err)
		}
		s.evalsHandler = evalsHandler

		vidCfg := enterpriseapi.VideosConfig{}
		if cfg.Videos != nil {
			vidCfg = *cfg.Videos
		}
		vidCfg.Store = s.sqlStore
		if strings.TrimSpace(vidCfg.OpenAI.APIKey) == "" {
			vidCfg.OpenAI.APIKey = cfg.OpenAiApiKey
		}
		if strings.TrimSpace(vidCfg.Vertex.Project) == "" {
			vidCfg.Vertex.Project = cfg.GoogleCloudProject
		}
		vidCfg.SpendHook = spendHook
		vidCfg.TenantExtractor = tenantExtractor
		vidCfg.Logger = zapLogger
		videosHandler, err := enterpriseapi.NewVideosHandler(vidCfg)
		if err != nil {
			return fmt.Errorf("failed to initialize Videos handler: %w", err)
		}
		s.videosHandler = videosHandler
	}

	ocrCfg := enterpriseapi.OCRConfig{}
	if cfg.OCR != nil {
		ocrCfg = *cfg.OCR
	}
	if strings.TrimSpace(ocrCfg.MistralAPIKey) == "" {
		ocrCfg.MistralAPIKey = cfg.MistralApiKey
	}
	ocrCfg.Chat = chatFn
	ocrCfg.SpendHook = spendHook
	ocrCfg.TenantExtractor = tenantExtractor
	ocrCfg.Logger = zapLogger
	ocrHandler, err := enterpriseapi.NewOCRHandler(ocrCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize OCR handler: %w", err)
	}
	s.ocrHandler = ocrHandler

	searchCfg := enterpriseapi.SearchConfig{}
	if cfg.Search != nil {
		searchCfg = *cfg.Search
	}
	if strings.TrimSpace(searchCfg.Perplexity.APIKey) == "" {
		if keys := cfg.ProviderAPIKeys["perplexity"]; len(keys) > 0 {
			searchCfg.Perplexity.APIKey = keys[0]
		}
	}
	if strings.TrimSpace(searchCfg.Gemini.APIKey) == "" {
		searchCfg.Gemini.APIKey = cfg.GenaiStudioApiKey
	}
	searchCfg.SpendHook = spendHook
	searchCfg.TenantExtractor = tenantExtractor
	searchCfg.Logger = zapLogger
	searchHandler, err := enterpriseapi.NewSearchHandler(searchCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize Search handler: %w", err)
	}
	s.searchHandler = searchHandler

	return nil
}

func (s *ModelProxy) enterpriseTenantExtractor(r *http.Request) enterpriseapi.TenantInfo {
	if r == nil {
		return enterpriseapi.TenantInfo{}
	}
	ctx := r.Context()
	info := enterpriseapi.TenantInfo{
		TenantID: s.resolveTenantID(ctx),
	}
	id := auth.IdentityFromContext(ctx)
	if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
		info.KeyID = vk.ID
		info.OrgID = vk.OrgID
		info.TeamID = vk.TeamID
		info.UserID = vk.UserID
		if vk.Metadata != nil {
			if info.OrgID == "" {
				info.OrgID = strings.TrimSpace(vk.Metadata["org_id"])
			}
			if info.TeamID == "" {
				info.TeamID = strings.TrimSpace(vk.Metadata["team_id"])
			}
			if info.UserID == "" {
				info.UserID = strings.TrimSpace(vk.Metadata["user_id"])
			}
		}
	}
	return info
}

func (s *ModelProxy) enterpriseSpendHook(ctx context.Context, ev enterpriseapi.SpendEvent) {
	s.recordEnterpriseSpend(ctx, &store.SpendLog{
		RequestID:        RequestIDFromContext(ctx),
		Timestamp:        time.Now().UTC(),
		OrgID:            ev.Tenant.OrgID,
		TeamID:           ev.Tenant.TeamID,
		UserID:           ev.Tenant.UserID,
		KeyID:            ev.Tenant.KeyID,
		Provider:         ev.Provider,
		Model:            ev.Model,
		Endpoint:         ev.Operation,
		StatusCode:       http.StatusOK,
		PromptTokens:     int64(ev.InputTokens),
		CompletionTokens: int64(ev.OutputTokens),
		TotalTokens:      int64(ev.InputTokens + ev.OutputTokens),
		CostUSD:          ev.CostUSD,
		Metadata:         ev.Metadata,
	})
}

func (s *ModelProxy) recordEnterpriseSpend(ctx context.Context, rec *store.SpendLog) {
	if s == nil || rec == nil {
		return
	}
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	s.enqueueSpendLog(rec)

	if mon := s.getMonitor(); mon != nil {
		mon.ExportRecord(monitoring.ExportRecord{
			ID:               rec.ID,
			RequestID:        rec.RequestID,
			Timestamp:        rec.Timestamp,
			OrgID:            rec.OrgID,
			TeamID:           rec.TeamID,
			UserID:           rec.UserID,
			KeyID:            rec.KeyID,
			KeyName:          rec.KeyName,
			Provider:         rec.Provider,
			Model:            rec.Model,
			Endpoint:         rec.Endpoint,
			StatusCode:       rec.StatusCode,
			LatencyMs:        rec.LatencyMs,
			PromptTokens:     rec.PromptTokens,
			CompletionTokens: rec.CompletionTokens,
			TotalTokens:      rec.TotalTokens,
			CachedTokens:     rec.CachedTokens,
			CostUSD:          rec.CostUSD,
			Stream:           rec.Stream,
			ErrorMsg:         rec.ErrorMsg,
			Metadata:         rec.Metadata,
		})
	}

	if cb := s.getUsageCallback(); cb != nil && cb.Enabled() {
		stream := rec.Stream
		cb.Report(billing.UsageEvent{
			RawMetadata:  billingMetadataFromContext(ctx),
			Cost:         rec.CostUSD,
			Model:        rec.Model,
			Provider:     rec.Provider,
			InputTokens:  rec.PromptTokens,
			OutputTokens: rec.CompletionTokens,
			CachedTokens: rec.CachedTokens,
			Stream:       &stream,
			RequestID:    rec.RequestID,
		})
	}
}

func extractCallerSpendIdentity(ctx context.Context) (orgID, teamID, userID, keyID, keyName string) {
	id := auth.IdentityFromContext(ctx)
	if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
		keyID = vk.ID
		keyName = vk.Name
		orgID = vk.OrgID
		teamID = vk.TeamID
		userID = vk.UserID
		if vk.Metadata != nil {
			if orgID == "" {
				orgID = strings.TrimSpace(vk.Metadata["org_id"])
			}
			if teamID == "" {
				teamID = strings.TrimSpace(vk.Metadata["team_id"])
			}
			if userID == "" {
				userID = strings.TrimSpace(vk.Metadata["user_id"])
			}
		}
	}
	return orgID, teamID, userID, keyID, keyName
}

// Data-plane HTTP handlers for Specialized Enterprise APIs.

func (s *ModelProxy) HandleVectorRAG(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.vectorRAGHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "Vector stores and RAG require SQL storage")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *ModelProxy) HandleVideos(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.videosHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "Video generation API requires SQL storage")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *ModelProxy) HandleOCR(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.ocrHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "ocr_unavailable", "OCR handler is not initialized")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *ModelProxy) HandleSearch(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.searchHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "search_unavailable", "Search handler is not initialized")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *ModelProxy) HandlePrompts(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.promptsHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "Prompt registry requires SQL storage")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *ModelProxy) HandleEvals(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.evalsHandler
	s.mutex.RUnlock()
	if h == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "Evaluations API requires SQL storage")
		return
	}
	h.ServeHTTP(w, r)
}

// Control-plane Admin UI aliases (/admin/api/prompts*, /admin/api/evals*, /admin/api/vector_stores*).

func (s *ModelProxy) handleAdminEnterpriseAlias(w http.ResponseWriter, r *http.Request, adminPrefix, apiPrefix string, target http.Handler) {
	setControlPlaneSecurityHeaders(w)
	perm := auth.PermConfigReload
	if r.Method == http.MethodGet {
		perm = auth.PermProvidersRead
	}
	principal, dec := s.authenticateControlPlanePrincipal(r)
	if dec != auth.DecisionAllow {
		dec.WriteRejection(w)
		return
	}
	if principal == nil || !s.getRBACPolicy().HasPermission(principal.Role, perm) {
		auth.DecisionForbidden.WriteRejection(w)
		return
	}
	if target == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "sql_store_required", "SQL storage is required for this endpoint")
		return
	}
	rewritten := rewritePathPrefix(r, adminPrefix, apiPrefix)
	if principal.IsMaster || principal.Role == auth.RBACPlatformAdmin {
		rewritten = rewritten.WithContext(auth.WithIdentity(rewritten.Context(), auth.MasterIdentity()))
	} else {
		rewritten = rewritten.WithContext(auth.WithIdentity(rewritten.Context(), auth.VirtualKeyIdentity(&auth.VirtualKey{
			ID:       principal.Subject,
			Name:     principal.Name,
			OrgID:    principal.OrgID,
			TeamID:   principal.TeamID,
			IsActive: true,
		})))
	}
	target.ServeHTTP(w, rewritten)
}

func (s *ModelProxy) HandleAdminPrompts(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.promptsHandler
	s.mutex.RUnlock()
	var target http.Handler
	if h != nil {
		target = h
	}
	s.handleAdminEnterpriseAlias(w, r, "/admin/api/prompts", "/v1/prompts", target)
}

func (s *ModelProxy) HandleAdminEvals(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.evalsHandler
	s.mutex.RUnlock()
	var target http.Handler
	if h != nil {
		target = h
	}
	s.handleAdminEnterpriseAlias(w, r, "/admin/api/evals", "/v1/evals", target)
}

func (s *ModelProxy) HandleAdminVectorStores(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	h := s.vectorRAGHandler
	s.mutex.RUnlock()
	var target http.Handler
	if h != nil {
		target = h
	}
	s.handleAdminEnterpriseAlias(w, r, "/admin/api/vector_stores", "/v1/vector_stores", target)
}

func rewritePathPrefix(r *http.Request, oldPrefix, newPrefix string) *http.Request {
	cloned := r.Clone(r.Context())
	urlCopy := *r.URL
	if strings.HasPrefix(urlCopy.Path, oldPrefix) {
		urlCopy.Path = newPrefix + strings.TrimPrefix(urlCopy.Path, oldPrefix)
	}
	if urlCopy.RawPath != "" && strings.HasPrefix(urlCopy.RawPath, oldPrefix) {
		urlCopy.RawPath = newPrefix + strings.TrimPrefix(urlCopy.RawPath, oldPrefix)
	}
	cloned.URL = &urlCopy
	return cloned
}

// resolveChatPromptReference expands prompt_id / prompt_version / prompt_variables
// using stored versioned prompts before standard chat validation and routing.
func (s *ModelProxy) resolveChatPromptReference(
	ctx context.Context,
	req *openai.ChatCompletionRequest,
) (*openai.ChatCompletionRequest, error) {
	if req == nil || strings.TrimSpace(req.PromptID) == "" {
		return req, nil
	}
	st := s.SQLStore()
	if st == nil {
		return nil, UnavailableError{errors.New("prompt registry requires SQL storage")}
	}
	resolved, err := enterpriseapi.ResolvePrompt(ctx, st, req.PromptID, req.PromptVersion, req.PromptVariables)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, NotFoundError{fmt.Errorf("prompt %q not found", req.PromptID)}
		}
		return nil, BadRequestError{fmt.Errorf("failed to resolve prompt %q: %w", req.PromptID, err)}
	}

	cp := *req
	cp.PromptID = ""
	cp.PromptVersion = 0
	cp.PromptVariables = nil
	if strings.TrimSpace(cp.Model) == "" && strings.TrimSpace(resolved.Model) != "" {
		cp.Model = strings.TrimSpace(resolved.Model)
	}

	injected := make([]openai.Message, 0, len(req.Messages)+2)
	if strings.TrimSpace(resolved.SystemPrompt) != "" {
		sys := resolved.SystemPrompt
		injected = append(injected, openai.Message{
			Role:    "system",
			Content: &openai.MessageContent{String: &sys},
		})
	}
	if strings.TrimSpace(resolved.Rendered) != "" {
		body := resolved.Rendered
		injected = append(injected, openai.Message{
			Role:    "user",
			Content: &openai.MessageContent{String: &body},
		})
	}
	if len(req.Messages) > 0 {
		injected = append(injected, slices.Clone(req.Messages)...)
	}
	cp.Messages = injected
	return &cp, nil
}
