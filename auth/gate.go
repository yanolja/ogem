package auth

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Role is the closed set of authentication privilege levels (3 states).
// Zero value is RoleAnonymous (least privilege).
type Role uint8

const (
	RoleAnonymous  Role = iota // Unauthenticated caller (only allowed when auth is disabled)
	RoleVirtualKey             // Authenticated via tenant-scoped virtual key
	RoleMaster                 // Authenticated via master/admin key
)

// Decision is the closed authorization outcome (3 states).
// Zero value is DecisionUnauthorized (fail-closed).
type Decision uint8

const (
	DecisionUnauthorized Decision = iota // 401 Unauthorized
	DecisionForbidden                    // 403 Forbidden
	DecisionAllow                        // Request permitted
)

const (
	unauthorizedJSONEnvelope = `{"error":{"message":"Unauthorized","type":"authentication_error","code":"invalid_api_key"}}` + "\n"
	forbiddenJSONEnvelope    = `{"error":{"message":"Forbidden","type":"permission_error","code":"insufficient_permissions"}}` + "\n"
)

// WriteRejection writes an OpenAI-standard JSON HTTP error response when d is not DecisionAllow.
// Returns true iff the request is allowed to proceed.
func (d Decision) WriteRejection(w http.ResponseWriter) bool {
	switch d {
	case DecisionAllow:
		return true
	case DecisionForbidden:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(forbiddenJSONEnvelope))
		return false
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(unauthorizedJSONEnvelope))
		return false
	}
}

// Guard is the minimal authorization boundary shared with control-plane packages
// (admin, routing). Its output state space is strictly the 3-state Decision enum.
type Guard interface {
	Authorize(r *http.Request) Decision
}

// GuardFunc adapts a function to the Guard interface.
type GuardFunc func(r *http.Request) Decision

func (f GuardFunc) Authorize(r *http.Request) Decision {
	if f == nil {
		return DecisionForbidden
	}
	return f(r)
}

// DenyAllGuard returns a Guard that rejects every request with DecisionForbidden.
func DenyAllGuard() Guard {
	return GuardFunc(func(*http.Request) Decision {
		return DecisionForbidden
	})
}

// Enforce evaluates guard against r and writes the rejection response on denial.
// A nil guard fails closed (403 Forbidden).
func Enforce(guard Guard, w http.ResponseWriter, r *http.Request) bool {
	if guard == nil {
		return DecisionForbidden.WriteRejection(w)
	}
	return guard.Authorize(r).WriteRejection(w)
}

// Protect wraps next with guard, failing closed if guard is nil.
func Protect(guard Guard, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !Enforce(guard, w, r) {
			return
		}
		next(w, r)
	}
}

// Identity is an immutable, verified caller identity carried across layers.
// Zero value represents an anonymous caller (RoleAnonymous).
type Identity struct {
	role       Role
	virtualKey *VirtualKey
}

// AnonymousIdentity returns an unauthenticated identity.
func AnonymousIdentity() Identity {
	return Identity{role: RoleAnonymous}
}

// MasterIdentity returns a full-privilege identity.
func MasterIdentity() Identity {
	return Identity{role: RoleMaster}
}

// VirtualKeyIdentity returns a tenant-scoped identity bound to a deep copy of vk.
// If vk is nil or has an empty ID, it fails safe to AnonymousIdentity.
func VirtualKeyIdentity(vk *VirtualKey) Identity {
	if vk == nil || vk.ID == "" {
		return AnonymousIdentity()
	}
	return Identity{
		role:       RoleVirtualKey,
		virtualKey: cloneVirtualKey(vk),
	}
}

// Role returns the caller's closed 3-state Role.
func (id Identity) Role() Role {
	return id.role
}

// IsMaster reports whether the caller holds master privilege (2-state output).
func (id Identity) IsMaster() bool {
	return id.role == RoleMaster
}

// VirtualKey returns a deep copy of the bound virtual key iff the caller authenticated with one.
func (id Identity) VirtualKey() (*VirtualKey, bool) {
	if id.role != RoleVirtualKey || id.virtualKey == nil {
		return nil, false
	}
	return cloneVirtualKey(id.virtualKey), true
}

// VirtualKeyReadOnly returns the immutable internal virtual key pointer without deep cloning.
// Callers must treat the returned *VirtualKey and all nested slices, maps, and pointers as read-only.
func (id Identity) VirtualKeyReadOnly() (*VirtualKey, bool) {
	if id.role != RoleVirtualKey || id.virtualKey == nil {
		return nil, false
	}
	return id.virtualKey, true
}

// KeyID returns the virtual key ID for RoleVirtualKey identities, or empty otherwise.
func (id Identity) KeyID() string {
	if id.role != RoleVirtualKey || id.virtualKey == nil {
		return ""
	}
	return id.virtualKey.ID
}

type identityContextKey struct{}

// WithIdentity attaches a verified Identity to ctx using an unexported typed key.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

// IdentityFromContext retrieves the verified Identity from ctx.
// Returns AnonymousIdentity if none is present.
func IdentityFromContext(ctx context.Context) Identity {
	if ctx == nil {
		return AnonymousIdentity()
	}
	if id, ok := ctx.Value(identityContextKey{}).(Identity); ok {
		return id
	}
	return AnonymousIdentity()
}

// GateConfig configures the HTTP authentication and authorization gate.
// Zero value fails closed (AllowUnauthenticated defaults to false).
type GateConfig struct {
	APIKey               Secret
	MasterKey            Secret
	VirtualKeys          Manager
	EnableVirtualKeys    bool
	AllowUnauthenticated bool
	OIDCAuthenticator    *OIDCAuthenticator
	// CookieAuthenticator optionally validates browser session cookies (e.g. SAML 2.0 SSO)
	// when no Bearer/API-key header is present and OIDC did not authenticate the request.
	CookieAuthenticator func(r *http.Request) (Identity, Decision)
	// External verifies bearer tokens that are neither a virtual key nor a
	// master key, such as a host console's signed JWT. Nil turns it off.
	External ExternalAuthenticator
}

// CallerScope is the owner scope of requests made for an outside project: the
// project an API gateway names in a caller ID header, or the project of an
// external identity. Both map to the same scope, so a console user of a project
// sees that project's gateway traffic in Activity.
func CallerScope(projectID string) string {
	return "caller:" + strings.TrimSpace(projectID)
}

// Metadata keys of an external identity's VirtualKey, shown by /auth/me.
const (
	ExternalAuthMethod  = "external"
	MetaAuthMethod      = "auth_method"
	MetaExternalProject = "external_project_id"
	MetaExternalUser    = "external_user_id"
	MetaExternalOrg     = "external_org_id"
)

// ExternalAuthenticator verifies a bearer token issued outside Ogem. It returns
// the identity to act as and true, or false when the token is not one it accepts.
type ExternalAuthenticator func(r *http.Request, token string) (*VirtualKey, bool)

// Gate is the single black box responsible for parsing Bearer/API-key credentials,
// verifying secrets in constant time, and producing verified Identities and Decisions.
type Gate struct {
	apiKey               Secret
	masterKey            Secret
	virtualKeys          Manager
	enableVirtualKeys    bool
	allowUnauthenticated bool
	external             ExternalAuthenticator
	oidcAuthenticator    *OIDCAuthenticator
	cookieAuthenticator  func(r *http.Request) (Identity, Decision)
}

// NewGate creates a new authentication Gate.
func NewGate(cfg GateConfig) *Gate {
	return &Gate{
		apiKey:               cfg.APIKey,
		masterKey:            cfg.MasterKey,
		virtualKeys:          cfg.VirtualKeys,
		enableVirtualKeys:    cfg.EnableVirtualKeys,
		allowUnauthenticated: cfg.AllowUnauthenticated,
		external:             cfg.External,
		oidcAuthenticator:    cfg.OIDCAuthenticator,
		cookieAuthenticator:  cfg.CookieAuthenticator,
	}
}

type bearerState uint8

const (
	bearerMissing bearerState = iota
	bearerMalformed
	bearerPresent
)

func parseBearerToken(r *http.Request) (string, bearerState) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return "", bearerMissing
	}
	idx := strings.IndexByte(header, ' ')
	if idx <= 0 || idx+1 >= len(header) {
		return "", bearerMalformed
	}
	scheme := header[:idx]
	token := header[idx+1:]
	if strings.IndexByte(token, ' ') >= 0 || !strings.EqualFold(scheme, "bearer") {
		return "", bearerMalformed
	}
	return token, bearerPresent
}

// AuthorizeMaster verifies that r presents the configured master API key in constant time.
// Fails closed with DecisionForbidden if MasterKey is not configured.
func (g *Gate) AuthorizeMaster(r *http.Request) Decision {
	if g == nil || r == nil || !g.masterKey.IsSet() {
		return DecisionForbidden
	}
	token, state := parseBearerToken(r)
	if state != bearerPresent {
		return DecisionUnauthorized
	}
	if g.masterKey.Matches(token) {
		return DecisionAllow
	}
	return DecisionForbidden
}

// MasterGuard returns a Guard enforcing AuthorizeMaster.
func (g *Gate) MasterGuard() Guard {
	if g == nil {
		return DenyAllGuard()
	}
	return GuardFunc(g.AuthorizeMaster)
}

// Authenticate authenticates a data-plane request and returns the verified Identity and Decision.
// Supports Authorization: Bearer <token>, falling back to Anthropic's x-api-key header when
// Authorization is absent, LiteLLM's x-litellm-api-key header when both are absent, and
// an API-KEY header (as API gateways that inject a service key send it) when all three are absent.
// When neither APIKey nor VirtualKeys is configured, requests are rejected (fail-closed)
// unless AllowUnauthenticated is explicitly true.
func (g *Gate) Authenticate(r *http.Request) (Identity, Decision) {
	if g == nil || r == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}

	token, state := parseBearerToken(r)
	if state == bearerMissing {
		// Use pre-canonicalized header names so http.Header.Values hits its zero-alloc fast path.
		if vals := r.Header.Values("X-Api-Key"); len(vals) > 0 {
			trimmed := strings.TrimSpace(vals[0])
			if trimmed == "" {
				return AnonymousIdentity(), DecisionUnauthorized
			}
			token = trimmed
			state = bearerPresent
		} else if vals := r.Header.Values("X-Litellm-Api-Key"); len(vals) > 0 {
			trimmed := strings.TrimSpace(vals[0])
			if trimmed == "" {
				return AnonymousIdentity(), DecisionUnauthorized
			}
			token = trimmed
			state = bearerPresent
		} else if vals := r.Header.Values("Api-Key"); len(vals) > 0 {
			trimmed := strings.TrimSpace(vals[0])
			if trimmed == "" {
				return AnonymousIdentity(), DecisionUnauthorized
			}
			token = trimmed
			state = bearerPresent
		}
	}

	switch state {
	case bearerMissing:
		if g.oidcAuthenticator != nil {
			if c, err := r.Cookie(OIDCSessionCookieName); err == nil && c != nil && strings.TrimSpace(c.Value) != "" {
				id, dec := g.oidcAuthenticator.AuthenticateCookieRequest(r)
				if dec == DecisionAllow || g.cookieAuthenticator == nil {
					return id, dec
				}
			}
		}
		if g.cookieAuthenticator != nil {
			if c, err := r.Cookie(OIDCSessionCookieName); err == nil && c != nil && strings.TrimSpace(c.Value) != "" {
				return g.cookieAuthenticator(r)
			}
		}
		if !g.apiKey.IsSet() && !g.enableVirtualKeys && g.external == nil && g.oidcAuthenticator == nil && g.cookieAuthenticator == nil {
			if g.allowUnauthenticated {
				return AnonymousIdentity(), DecisionAllow
			}
			return AnonymousIdentity(), DecisionUnauthorized
		}
		return AnonymousIdentity(), DecisionUnauthorized
	case bearerMalformed:
		return AnonymousIdentity(), DecisionUnauthorized
	}

	if g.enableVirtualKeys && g.virtualKeys != nil {
		var (
			vk  *VirtualKey
			err error
		)
		if imm, ok := g.virtualKeys.(immutableKeyGetter); ok {
			vk, err = imm.getKeyByValueImmutable(r.Context(), token)
		} else {
			vk, err = g.virtualKeys.GetKeyByValue(r.Context(), token)
		}
		if err == nil && vk != nil {
			if !vk.IsActive {
				return AnonymousIdentity(), DecisionForbidden
			}
			if vk.ExpiresAt != nil && time.Now().After(*vk.ExpiresAt) {
				return AnonymousIdentity(), DecisionForbidden
			}
			// Managers implementing immutableKeyGetter (or built-in managers) return a safely
			// isolated/immutable *VirtualKey; Identity.VirtualKey() clones on demand.
			switch g.virtualKeys.(type) {
			case immutableKeyGetter, *ValkeyKeyManager:
				if vk.ID == "" {
					return AnonymousIdentity(), DecisionAllow
				}
				return Identity{role: RoleVirtualKey, virtualKey: vk}, DecisionAllow
			default:
				return VirtualKeyIdentity(vk), DecisionAllow
			}
		}
	}

	if g.apiKey.Matches(token) {
		return MasterIdentity(), DecisionAllow
	}

	if g.external != nil {
		if vk, ok := g.external(r, token); ok && vk != nil && vk.IsActive {
			return VirtualKeyIdentity(vk), DecisionAllow
		}
	}

	return AnonymousIdentity(), DecisionUnauthorized
}

// Middleware authenticates incoming requests and attaches the verified Identity to context.
func (g *Gate) Middleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, decision := g.Authenticate(r)
		if !decision.WriteRejection(w) {
			return
		}
		ctx := WithIdentity(r.Context(), id)
		next(w, r.WithContext(ctx))
	}
}

// RequireMaster wraps next with master-key authorization.
func (g *Gate) RequireMaster(next http.HandlerFunc) http.HandlerFunc {
	return Protect(g.MasterGuard(), next)
}
