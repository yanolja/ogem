package server

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/security"
)

type oidcSessionStoreAdapter struct {
	sm *security.SessionManager
}

var _ auth.OIDCSessionStore = oidcSessionStoreAdapter{}

func (a oidcSessionStoreAdapter) ValidateOIDCSession(sessionID, ipAddress, userAgent string) error {
	if a.sm == nil {
		return errors.New("session manager is not initialized")
	}
	_, err := a.sm.ValidateSessionWithClient(sessionID, ipAddress, userAgent)
	return err
}

func (a oidcSessionStoreAdapter) RevokeOIDCSession(sessionID string) error {
	if a.sm == nil {
		return errors.New("session manager is not initialized")
	}
	a.sm.RevokeSession(sessionID)
	return nil
}

type authConfigResponse struct {
	OIDCEnabled      bool   `json:"oidc_enabled"`
	ProviderName     string `json:"provider_name"`
	SAMLEnabled      bool   `json:"saml_enabled"`
	SAMLProviderName string `json:"saml_provider_name,omitempty"`
}

type authMeUser struct {
	ID          string   `json:"id,omitempty"`
	Sub         string   `json:"sub,omitempty"`
	Email       string   `json:"email,omitempty"`
	Name        string   `json:"name,omitempty"`
	OrgID       string   `json:"org_id,omitempty"`
	TeamID      string   `json:"team_id,omitempty"`
	ProjectID   string   `json:"project_id,omitempty"`
	Role        string   `json:"role"`
	RBACRole    string   `json:"rbac_role,omitempty"`
	Groups      []string `json:"groups,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
	AuthMethod  string   `json:"auth_method"`
}

type authMeResponse struct {
	Authenticated bool        `json:"authenticated"`
	Role          string      `json:"role,omitempty"`
	Permissions   []string    `json:"permissions,omitempty"`
	User          *authMeUser `json:"user,omitempty"`
}

func permissionStrings(perms []auth.Permission) []string {
	if len(perms) == 0 {
		return []string{}
	}
	out := make([]string, len(perms))
	for i, p := range perms {
		out[i] = string(p)
	}
	sort.Strings(out)
	return out
}

func (s *ModelProxy) getOIDCAuthenticator() *auth.OIDCAuthenticator {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	a := s.oidcAuth
	s.mutex.RUnlock()
	return a
}

func safeOIDCErrorRedirectURL(code string) string {
	switch code {
	case auth.OIDCErrDiscovery:
		return "/?auth_error=discovery_failed"
	case auth.OIDCErrInvalidState:
		return "/?auth_error=invalid_state"
	case auth.OIDCErrStateExpired:
		return "/?auth_error=state_expired"
	case auth.OIDCErrTokenExchange:
		return "/?auth_error=token_exchange_failed"
	case auth.OIDCErrInvalidIDToken:
		return "/?auth_error=invalid_id_token"
	case auth.OIDCErrOrgNotAllowed:
		return "/?auth_error=org_not_allowed"
	case auth.OIDCErrDomainNotAllowed:
		return "/?auth_error=domain_not_allowed"
	case "access_denied":
		return "/?auth_error=access_denied"
	case "idp_error":
		return "/?auth_error=idp_error"
	case "login_unavailable":
		return "/?auth_error=login_unavailable"
	default:
		return "/?auth_error=callback_failed"
	}
}

// HandleAuthConfig implements GET /auth/config returning non-secret browser SSO discovery metadata.
func (s *ModelProxy) HandleAuthConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	oidcAuth := s.getOIDCAuthenticator()
	samlSP, _ := s.getSAMLServiceProvider()
	resp := authConfigResponse{
		OIDCEnabled:  oidcAuth != nil,
		ProviderName: "SSO",
		SAMLEnabled:  samlSP != nil,
	}
	if oidcAuth != nil {
		resp.ProviderName = oidcAuth.ProviderName()
	} else {
		s.mutex.RLock()
		if s.config != nil && s.config.OIDC != nil && strings.TrimSpace(s.config.OIDC.ProviderName) != "" {
			resp.ProviderName = strings.TrimSpace(s.config.OIDC.ProviderName)
		}
		s.mutex.RUnlock()
	}
	if samlSP != nil {
		resp.SAMLProviderName = samlSP.ProviderName()
	} else {
		s.mutex.RLock()
		if s.config != nil && s.config.SAML != nil && strings.TrimSpace(s.config.SAML.ProviderName) != "" {
			resp.SAMLProviderName = strings.TrimSpace(s.config.SAML.ProviderName)
		}
		s.mutex.RUnlock()
	}

	if err := writeJSON(w, resp); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode /auth/config response", "error", err)
	}
}

// HandleAuthLogin implements GET /auth/login redirecting browsers to the configured OIDC provider
// with PKCE S256 challenge and a signed short-lived HttpOnly state cookie.
func (s *ModelProxy) HandleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	oidcAuth := s.getOIDCAuthenticator()
	if oidcAuth == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "oidc_disabled", "OIDC login is not enabled")
		return
	}

	authURL, stateCookie, err := oidcAuth.StartLoginForRequest(r.Context(), r)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to initiate OIDC login", "error", err)
		}
		http.Redirect(w, r, safeOIDCErrorRedirectURL("login_unavailable"), http.StatusFound)
		return
	}

	http.SetCookie(w, stateCookie)
	// #nosec G710 -- authURL is constructed exclusively from the validated OIDC discovery authorization_endpoint, never from request parameters
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleAuthCallback implements GET /auth/callback validating state/PKCE/RS256 ID token,
// setting the signed HttpOnly ogem_session cookie, clearing the temporary state cookie,
// and redirecting back to "/".
func (s *ModelProxy) HandleAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	oidcAuth := s.getOIDCAuthenticator()
	if oidcAuth == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "oidc_disabled", "OIDC login is not enabled")
		return
	}

	// Always expire the single-use PKCE state cookie on callback handling.
	http.SetCookie(w, oidcAuth.ClearStateCookie(r))

	q := r.URL.Query()
	if idpErr := strings.TrimSpace(q.Get("error")); idpErr != "" {
		if s.logger != nil {
			s.logger.Warnw("OIDC provider returned error callback", "error_code", idpErr)
		}
		errCode := "idp_error"
		if idpErr == "access_denied" {
			errCode = "access_denied"
		}
		http.Redirect(w, r, safeOIDCErrorRedirectURL(errCode), http.StatusFound)
		return
	}

	stateCookieVal := ""
	if c, err := r.Cookie(auth.OIDCStateCookieName); err == nil && c != nil {
		stateCookieVal = c.Value
	}

	user, err := oidcAuth.CompleteCallback(r.Context(), q.Get("code"), q.Get("state"), stateCookieVal)
	if err != nil {
		code := auth.OIDCErrorCode(err, "callback_failed")
		if s.logger != nil {
			s.logger.Warnw("OIDC callback verification failed", "code", code, "error", err)
		}
		http.Redirect(w, r, safeOIDCErrorRedirectURL(code), http.StatusFound)
		return
	}

	var sessionCookie *http.Cookie
	if sm := s.SessionManager(); sm != nil {
		sess, sessErr := sm.CreateSession(user.Subject, user.OrgID, user.Role, clientIPFromRequest(r), r.UserAgent(), nil)
		if sessErr != nil {
			if s.logger != nil {
				s.logger.Errorw("Failed to create server-side OIDC session", "error", sessErr)
			}
			http.Redirect(w, r, safeOIDCErrorRedirectURL("callback_failed"), http.StatusFound)
			return
		}
		sessionCookie, err = oidcAuth.MintSessionCookieWithID(user, sess.ID, oidcAuth.IsSecureRequest(r))
		if err != nil {
			sm.RevokeSession(sess.ID)
		}
	} else {
		sessionCookie, err = oidcAuth.MintSessionCookieForRequest(user, r)
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Errorw("Failed to mint OIDC session cookie", "error", err)
		}
		http.Redirect(w, r, safeOIDCErrorRedirectURL("callback_failed"), http.StatusFound)
		return
	}

	http.SetCookie(w, sessionCookie)
	http.Redirect(w, r, "/", http.StatusFound)
}

// HandleAuthMe implements GET /auth/me returning 200 {"authenticated": true, "role": "...",
// "permissions": [...], "user": {...}} when a valid OIDC session cookie, Master API key,
// static API key, virtual key, or external bearer token is present, and 401 {"authenticated": false} otherwise.
func (s *ModelProxy) HandleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	gate := s.getAuthGate()
	policy := s.getRBACPolicy()

	// Check Master API key first so control-plane master callers also resolve cleanly on /auth/me.
	if gate.AuthorizeMaster(r) == auth.DecisionAllow {
		perms := permissionStrings(policy.PermissionsForRole(auth.RBACPlatformAdmin))
		if err := writeJSON(w, authMeResponse{
			Authenticated: true,
			Role:          string(auth.RBACPlatformAdmin),
			Permissions:   perms,
			User: &authMeUser{
				ID:          "master",
				Name:        "master",
				Role:        "master",
				RBACRole:    string(auth.RBACPlatformAdmin),
				Permissions: perms,
				AuthMethod:  "master_key",
			},
		}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode /auth/me response", "error", err)
		}
		return
	}

	id, decision := gate.Authenticate(r)
	if decision != auth.DecisionAllow || id.Role() == auth.RoleAnonymous {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		if err := writeJSON(w, authMeResponse{Authenticated: false}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode unauthenticated /auth/me response", "error", err)
		}
		return
	}

	principal := auth.PrincipalFromIdentity(id)
	rbacRole := auth.RBACViewer
	var groups []string
	if principal != nil {
		rbacRole = principal.Role
		groups = principal.Groups
	}
	perms := permissionStrings(policy.PermissionsForRole(rbacRole))

	user := &authMeUser{
		Role:        "master",
		RBACRole:    string(rbacRole),
		Permissions: perms,
		AuthMethod:  "api_key",
	}

	if id.Role() == auth.RoleVirtualKey {
		vk, ok := id.VirtualKeyReadOnly()
		if !ok || vk == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = writeJSON(w, authMeResponse{Authenticated: false})
			return
		}
		user = &authMeUser{
			ID:          vk.ID,
			Name:        vk.Name,
			OrgID:       vk.OrgID,
			TeamID:      vk.TeamID,
			Role:        "virtual_key",
			RBACRole:    string(rbacRole),
			Groups:      groups,
			Permissions: perms,
			AuthMethod:  "virtual_key",
		}
		if vk.Metadata != nil {
			switch {
			case vk.Metadata["auth_method"] == "oidc":
				user.AuthMethod = "oidc"
				user.Sub = vk.Metadata["oidc_sub"]
				user.Email = vk.Metadata["user_email"]
				if n := vk.Metadata["user_name"]; n != "" {
					user.Name = n
				}
				if o := vk.Metadata["org_id"]; o != "" {
					user.OrgID = o
				}
			case vk.Metadata["auth_method"] == "saml":
				user.AuthMethod = "saml"
				user.Sub = vk.Metadata["saml_sub"]
				user.Email = vk.Metadata["user_email"]
				if n := vk.Metadata["user_name"]; n != "" {
					user.Name = n
				}
				if o := vk.Metadata["org_id"]; o != "" {
					user.OrgID = o
				}
			case vk.Metadata[auth.MetaAuthMethod] == auth.ExternalAuthMethod:
				user.AuthMethod = auth.ExternalAuthMethod
				user.Sub = vk.Metadata[auth.MetaExternalUser]
				if o := vk.Metadata[auth.MetaExternalOrg]; o != "" {
					user.OrgID = o
				}
				user.ProjectID = vk.Metadata[auth.MetaExternalProject]
			case vk.Metadata[auth.MetaAuthMethod] == string(auth.AuthMethodJWT):
				user.AuthMethod = string(auth.AuthMethodJWT)
				user.Sub = vk.Metadata["user_id"]
				user.Email = vk.Metadata["email"]
				if o := vk.Metadata["org_id"]; o != "" {
					user.OrgID = o
				}
			}
		}
	}

	if err := writeJSON(w, authMeResponse{
		Authenticated: true,
		Role:          string(rbacRole),
		Permissions:   perms,
		User:          user,
	}); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode /auth/me response", "error", err)
	}
}

// HandleAuthLogout implements POST /auth/logout enforcing same-origin CSRF protection,
// clearing the ogem_session cookie, and returning 200 {"ok": true}.
func (s *ModelProxy) HandleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	oidcAuth := s.getOIDCAuthenticator()
	var sameOrigin bool
	if oidcAuth != nil {
		sameOrigin = oidcAuth.VerifySameOrigin(r)
	} else {
		sameOrigin = auth.VerifySameOriginRequest(r, "")
	}
	if !sameOrigin {
		protocol.WriteOpenAIError(w, http.StatusForbidden, "permission_error", "csrf_rejected", "Cross-site logout request rejected")
		return
	}

	s.revokeSAMLCookieIfPresent(r)
	if oidcAuth != nil {
		if sm := s.SessionManager(); sm != nil {
			if c, err := r.Cookie(auth.OIDCSessionCookieName); err == nil && c != nil && strings.TrimSpace(c.Value) != "" {
				if sess, vErr := oidcAuth.VerifySessionCookie(c.Value); vErr == nil && sess != nil && strings.TrimSpace(sess.SID) != "" {
					sm.RevokeSession(sess.SID)
				}
			}
		}
		http.SetCookie(w, oidcAuth.ClearSessionCookie(r))
		http.SetCookie(w, oidcAuth.ClearStateCookie(r))
	} else {
		http.SetCookie(w, auth.ClearOIDCSessionCookie(r))
		http.SetCookie(w, auth.ClearOIDCStateCookie(r))
	}

	if err := writeJSON(w, map[string]bool{"ok": true}); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode /auth/logout response", "error", err)
	}
}
