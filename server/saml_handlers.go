package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/store"
)

const (
	maxSAMLFormBodyBytes = 4 << 20 // 4 MiB
	defaultSAMLTTL       = 8 * time.Hour
)

type samlSessionPayload struct {
	SID        string   `json:"sid,omitempty"`
	Sub        string   `json:"sub"`
	UserID     string   `json:"user_id,omitempty"`
	Email      string   `json:"email,omitempty"`
	Name       string   `json:"name,omitempty"`
	OrgID      string   `json:"org_id,omitempty"`
	Groups     []string `json:"groups,omitempty"`
	Role       string   `json:"role,omitempty"`
	AuthMethod string   `json:"auth_method"`
	Exp        int64    `json:"exp"`
	Iat        int64    `json:"iat"`
}

type samlCookieSigner struct {
	hmacKey       []byte
	sessionTTL    time.Duration
	secureCookies bool
	acsOrigin     string
}

func newSAMLCookieSigner(cfg *config.Config, sp *auth.SAMLServiceProvider) (*samlCookieSigner, error) {
	if sp == nil {
		return nil, nil
	}

	var secret string
	if cfg != nil {
		if cfg.SAML != nil && strings.TrimSpace(cfg.SAML.SessionSecret) != "" {
			secret = strings.TrimSpace(cfg.SAML.SessionSecret)
		} else if cfg.OIDC != nil && strings.TrimSpace(cfg.OIDC.SessionSecret) != "" {
			secret = strings.TrimSpace(cfg.OIDC.SessionSecret)
		}
	}
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("OGEM_SESSION_SECRET"))
	}

	var hmacKey []byte
	if secret != "" {
		sum := sha256.Sum256([]byte("ogem-saml-session:" + secret))
		hmacKey = sum[:]
	} else {
		hmacKey = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, hmacKey); err != nil {
			return nil, fmt.Errorf("failed to generate SAML session signing key: %w", err)
		}
	}

	ttl := sp.SessionTTL()
	if ttl <= 0 {
		ttl = defaultSAMLTTL
	}

	var secureCookies bool
	var acsOrigin string
	if cfg != nil && cfg.SAML != nil {
		if parsed, err := url.Parse(strings.TrimSpace(cfg.SAML.ACSURL)); err == nil && parsed != nil {
			if strings.EqualFold(parsed.Scheme, "https") {
				secureCookies = true
			}
			if parsed.Scheme != "" && parsed.Host != "" {
				acsOrigin = strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
			}
		}
	}

	return &samlCookieSigner{
		hmacKey:       hmacKey,
		sessionTTL:    ttl,
		secureCookies: secureCookies,
		acsOrigin:     acsOrigin,
	}, nil
}

func (cs *samlCookieSigner) isSecureRequest(r *http.Request) bool {
	if cs != nil && cs.secureCookies {
		return true
	}
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (cs *samlCookieSigner) sign(payload samlSessionPayload) (string, error) {
	if cs == nil || len(cs.hmacKey) == 0 {
		return "", errors.New("saml cookie signer is not initialized")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, cs.hmacKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (cs *samlCookieSigner) verify(cookieValue string) (*samlSessionPayload, error) {
	if cs == nil || len(cs.hmacKey) == 0 {
		return nil, errors.New("saml cookie signer is not initialized")
	}
	parts := strings.Split(strings.TrimSpace(cookieValue), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, errors.New("malformed saml session cookie")
	}
	providedSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid saml session cookie signature encoding")
	}
	mac := hmac.New(sha256.New, cs.hmacKey)
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(providedSig, expectedSig) {
		return nil, errors.New("invalid saml session cookie signature")
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid saml session cookie payload encoding")
	}
	var payload samlSessionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("invalid saml session cookie payload")
	}
	if payload.AuthMethod != "saml" || strings.TrimSpace(payload.Sub) == "" || payload.Exp <= 0 || payload.Iat <= 0 {
		return nil, errors.New("incomplete saml session payload")
	}

	now := time.Now().UTC().Unix()
	if now >= payload.Exp {
		return nil, errors.New("saml session expired")
	}
	if payload.Iat > now+60 {
		return nil, errors.New("saml session issued in the future")
	}
	return &payload, nil
}

func (cs *samlCookieSigner) mintSessionCookie(identity *auth.SAMLIdentity, userID, sid string, r *http.Request) (*http.Cookie, error) {
	if identity == nil || strings.TrimSpace(identity.NameID) == "" {
		return nil, errors.New("saml identity subject is required")
	}
	now := time.Now().UTC()
	exp := now.Add(cs.sessionTTL)
	if !identity.ExpiresAt.IsZero() && identity.ExpiresAt.After(now) && identity.ExpiresAt.Before(exp) {
		exp = identity.ExpiresAt.UTC()
	}

	role := strings.TrimSpace(identity.Role)
	if parsed, ok := auth.ParseRBACRole(role); ok {
		role = string(parsed)
	} else {
		role = string(auth.RBACViewer)
	}

	payload := samlSessionPayload{
		SID:        strings.TrimSpace(sid),
		Sub:        strings.TrimSpace(identity.NameID),
		UserID:     strings.TrimSpace(userID),
		Email:      strings.TrimSpace(identity.Email),
		Name:       strings.TrimSpace(identity.Name),
		OrgID:      strings.TrimSpace(identity.OrgID),
		Groups:     append([]string(nil), identity.Groups...),
		Role:       role,
		AuthMethod: "saml",
		Exp:        exp.Unix(),
		Iat:        now.Unix(),
	}
	token, err := cs.sign(payload)
	if err != nil {
		return nil, err
	}

	maxAge := int(time.Until(exp).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}

	// #nosec G124 -- HttpOnly=true, SameSite=Lax; Secure is dynamically true for HTTPS ACSURL, TLS, or X-Forwarded-Proto: https
	return &http.Cookie{
		Name:     auth.OIDCSessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   cs.isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
		Expires:  exp,
	}, nil
}

func samlSessionToIdentity(sess *samlSessionPayload) auth.Identity {
	if sess == nil || strings.TrimSpace(sess.Sub) == "" {
		return auth.AnonymousIdentity()
	}
	displayName := strings.TrimSpace(sess.Name)
	if displayName == "" {
		displayName = strings.TrimSpace(sess.Email)
	}
	if displayName == "" {
		displayName = sess.Sub
	}
	role := strings.TrimSpace(sess.Role)
	if parsed, ok := auth.ParseRBACRole(role); ok {
		role = string(parsed)
	} else {
		role = string(auth.RBACViewer)
	}
	vk := &auth.VirtualKey{
		ID:       "saml:" + sess.Sub,
		Name:     displayName,
		UserID:   sess.UserID,
		OrgID:    sess.OrgID,
		IsActive: true,
		Metadata: map[string]string{
			"auth_method": "saml",
			"saml_sub":    sess.Sub,
			"user_email":  sess.Email,
			"user_name":   sess.Name,
			"org_id":      sess.OrgID,
			"rbac_role":   role,
			"user_groups": strings.Join(sess.Groups, ","),
		},
	}
	return auth.VirtualKeyIdentity(vk)
}

func buildSAMLServiceProvider(cfg *config.Config) (*auth.SAMLServiceProvider, *samlCookieSigner, error) {
	if cfg == nil || cfg.SAML == nil || !cfg.SAML.Enabled {
		return nil, nil, nil
	}
	sp, err := auth.NewSAMLServiceProvider(*cfg.SAML)
	if err != nil {
		return nil, nil, err
	}
	signer, err := newSAMLCookieSigner(cfg, sp)
	if err != nil {
		return nil, nil, err
	}
	return sp, signer, nil
}

func (s *ModelProxy) getSAMLServiceProvider() (*auth.SAMLServiceProvider, *samlCookieSigner) {
	if s == nil {
		return nil, nil
	}
	s.mutex.RLock()
	sp := s.samlSP
	signer := s.samlSigner
	s.mutex.RUnlock()
	return sp, signer
}

func (s *ModelProxy) effectiveSessionManager() *security.SessionManager {
	if s == nil {
		return nil
	}
	if sm := s.SessionManager(); sm != nil {
		return sm
	}
	s.mutex.RLock()
	fallback := s.fallbackSessionMgr
	s.mutex.RUnlock()
	return fallback
}

func (s *ModelProxy) authenticateSAMLCookie(r *http.Request) (auth.Identity, auth.Decision) {
	if s == nil || r == nil {
		return auth.AnonymousIdentity(), auth.DecisionUnauthorized
	}
	_, signer := s.getSAMLServiceProvider()
	if signer == nil {
		return auth.AnonymousIdentity(), auth.DecisionUnauthorized
	}
	c, err := r.Cookie(auth.OIDCSessionCookieName)
	if err != nil || c == nil || strings.TrimSpace(c.Value) == "" {
		return auth.AnonymousIdentity(), auth.DecisionUnauthorized
	}
	sess, err := signer.verify(c.Value)
	if err != nil {
		return auth.AnonymousIdentity(), auth.DecisionUnauthorized
	}
	if sess.SID != "" {
		if sm := s.effectiveSessionManager(); sm != nil {
			if _, valErr := sm.ValidateSessionWithClient(sess.SID, clientIPFromRequest(r), r.UserAgent()); valErr != nil {
				return auth.AnonymousIdentity(), auth.DecisionUnauthorized
			}
		}
	}
	return samlSessionToIdentity(sess), auth.DecisionAllow
}

func (s *ModelProxy) authenticateSAMLCookiePrincipal(r *http.Request) (*auth.RBACPrincipal, auth.Decision) {
	if s == nil || r == nil {
		return nil, auth.DecisionUnauthorized
	}
	_, signer := s.getSAMLServiceProvider()
	if signer == nil {
		return nil, auth.DecisionUnauthorized
	}
	c, err := r.Cookie(auth.OIDCSessionCookieName)
	if err != nil || c == nil || strings.TrimSpace(c.Value) == "" {
		return nil, auth.DecisionUnauthorized
	}
	id, dec := s.authenticateSAMLCookie(r)
	if dec != auth.DecisionAllow {
		return nil, dec
	}
	if isMutatingHTTPMethod(r.Method) && !auth.VerifySameOriginRequest(r, signer.acsOrigin) {
		return nil, auth.DecisionForbidden
	}
	principal := auth.PrincipalFromIdentity(id)
	if principal == nil {
		return nil, auth.DecisionForbidden
	}
	return principal, auth.DecisionAllow
}

func (s *ModelProxy) revokeSAMLCookieIfPresent(r *http.Request) {
	if s == nil || r == nil {
		return
	}
	_, signer := s.getSAMLServiceProvider()
	if signer == nil {
		return
	}
	sm := s.effectiveSessionManager()
	if sm == nil {
		return
	}
	c, err := r.Cookie(auth.OIDCSessionCookieName)
	if err != nil || c == nil || strings.TrimSpace(c.Value) == "" {
		return
	}
	if sess, vErr := signer.verify(c.Value); vErr == nil && sess != nil && strings.TrimSpace(sess.SID) != "" {
		sm.RevokeSession(sess.SID)
	}
}

// safeSAMLRelayState validates RelayState to prevent open redirects, accepting only
// relative site paths starting with a single "/".
func safeSAMLRelayState(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, `/\`) {
		return "/"
	}
	if strings.ContainsAny(trimmed, "\r\n\\") {
		return "/"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return trimmed
}

func (s *ModelProxy) upsertSAMLUser(ctx context.Context, identity *auth.SAMLIdentity) string {
	st := s.SQLStore()
	if st == nil || identity == nil {
		return ""
	}
	email := strings.TrimSpace(identity.Email)
	if email == "" && strings.Contains(identity.NameID, "@") {
		email = strings.TrimSpace(identity.NameID)
	}
	name := strings.TrimSpace(identity.Name)
	if name == "" {
		name = email
	}
	if name == "" {
		name = identity.NameID
	}

	var existing *store.User
	if email != "" {
		if u, err := st.GetUserByEmail(ctx, email); err == nil && u != nil {
			existing = u
		}
	}
	if existing == nil && strings.TrimSpace(identity.NameID) != "" {
		if u, err := st.GetUserBySSOSub(ctx, strings.TrimSpace(identity.NameID)); err == nil && u != nil {
			existing = u
		}
	}

	if existing != nil {
		changed := false
		if name != "" && existing.Name != name {
			existing.Name = name
			changed = true
		}
		if identity.Role != "" && existing.Role != identity.Role {
			existing.Role = identity.Role
			changed = true
		}
		if identity.NameID != "" && existing.SSOSub != identity.NameID {
			existing.SSOSub = identity.NameID
			changed = true
		}
		if changed {
			if err := st.UpdateUser(ctx, existing); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to update SAML user in SQL store", "user_id", existing.ID, "error", err)
			}
		}
		return existing.ID
	}

	if email == "" {
		return ""
	}

	var validOrgID string
	if orgID := strings.TrimSpace(identity.OrgID); orgID != "" {
		if org, err := st.GetOrganization(ctx, orgID); err == nil && org != nil {
			validOrgID = org.ID
		}
	}

	newUser := &store.User{
		OrgID:  validOrgID,
		Email:  email,
		Name:   name,
		Role:   identity.Role,
		SSOSub: strings.TrimSpace(identity.NameID),
		Status: "active",
		Metadata: map[string]string{
			"auth_provider": "saml",
		},
	}
	if err := st.CreateUser(ctx, newUser); err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to upsert SAML user into SQL store", "email", email, "error", err)
		}
		return ""
	}
	return newUser.ID
}

// HandleSAMLMetadata implements GET /auth/saml/metadata returning SAML 2.0 SP Metadata XML.
func (s *ModelProxy) HandleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	sp, _ := s.getSAMLServiceProvider()
	if sp == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "saml_disabled", "SAML 2.0 SSO is not enabled")
		return
	}

	xmlBytes, err := sp.MetadataXML()
	if err != nil {
		if s.logger != nil {
			s.logger.Errorw("Failed to render SAML SP metadata XML", "error", err)
		}
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "saml_metadata_error", "Failed to generate SAML metadata")
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- SAML SP metadata XML generated strictly from validated server config
	_, _ = w.Write(xmlBytes)
}

// HandleSAMLLogin implements GET /auth/saml/login initiating an HTTP-Redirect SAML 2.0 AuthnRequest.
func (s *ModelProxy) HandleSAMLLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	sp, _ := s.getSAMLServiceProvider()
	if sp == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "saml_disabled", "SAML 2.0 SSO is not enabled")
		return
	}

	relayState := safeSAMLRelayState(r.URL.Query().Get("relay_state"))
	redirectURL, _, err := sp.BuildAuthnRequest(relayState)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to build SAML AuthnRequest", "error", err)
		}
		http.Redirect(w, r, "/?auth_error=saml_login_failed", http.StatusFound)
		return
	}

	// #nosec G710 -- redirectURL is constructed exclusively from the validated IdP SSO URL in SAMLConfig
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// HandleSAMLACS implements POST /auth/saml/acs validating the XMLDSig-signed SAMLResponse,
// upserting the user in SQL storage, creating a server-side session, setting the signed
// HttpOnly ogem_session cookie, recording an audit log entry, and redirecting to RelayState or "/".
func (s *ModelProxy) HandleSAMLACS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	sp, signer := s.getSAMLServiceProvider()
	if sp == nil || signer == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "saml_disabled", "SAML 2.0 SSO is not enabled")
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxSAMLFormBodyBytes+1))
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "Failed to read SAML ACS form body")
		return
	}
	if int64(len(bodyBytes)) > maxSAMLFormBodyBytes {
		protocol.WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "SAML response exceeds maximum allowed size")
		return
	}

	formValues, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_form", "Invalid form-encoded SAML ACS payload")
		return
	}

	samlResponse := strings.TrimSpace(formValues.Get("SAMLResponse"))
	relayState := formValues.Get("RelayState")
	if samlResponse == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_saml_response", "SAMLResponse parameter is required")
		return
	}

	identity, err := sp.ValidateResponse(samlResponse, relayState)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("SAML ACS assertion validation failed", "error", err)
		}
		s.emitControlPlaneAudit(r, "saml_login", "session", "", "failure", map[string]any{
			"reason": err.Error(),
		})
		protocol.WriteOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_saml_response", "SAML assertion validation failed")
		return
	}

	userID := s.upsertSAMLUser(r.Context(), identity)
	sessionSubject := userID
	if sessionSubject == "" {
		sessionSubject = identity.NameID
	}

	var sid string
	if sm := s.effectiveSessionManager(); sm != nil {
		sess, sessErr := sm.CreateSession(
			sessionSubject,
			identity.OrgID,
			identity.Role,
			clientIPFromRequest(r),
			r.UserAgent(),
			map[string]string{
				"auth_method": "saml",
				"email":       identity.Email,
			},
		)
		if sessErr != nil {
			if s.logger != nil {
				s.logger.Errorw("Failed to create server-side SAML session", "error", sessErr)
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "session_create_failed", "Failed to create session")
			return
		}
		sid = sess.ID
	}

	cookie, err := signer.mintSessionCookie(identity, userID, sid, r)
	if err != nil {
		if sid != "" {
			if sm := s.effectiveSessionManager(); sm != nil {
				sm.RevokeSession(sid)
			}
		}
		if s.logger != nil {
			s.logger.Errorw("Failed to sign SAML session cookie", "error", err)
		}
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "session_cookie_failed", "Failed to sign session cookie")
		return
	}

	s.emitControlPlaneAudit(r, "saml_login", "session", sid, "success", map[string]any{
		"user_id": userID,
		"sub":     identity.NameID,
		"email":   identity.Email,
		"role":    identity.Role,
		"org_id":  identity.OrgID,
	})

	http.SetCookie(w, cookie)
	target := safeSAMLRelayState(identity.RelayState)
	// #nosec G710 -- target is strictly validated by safeSAMLRelayState to a relative local path starting with "/"
	http.Redirect(w, r, target, http.StatusFound)
}
