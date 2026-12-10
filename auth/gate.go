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
	BackofficeVerifier   *BackofficeJWTVerifier
	OIDCAuthenticator    *OIDCAuthenticator
}

// Gate is the single black box responsible for parsing Bearer/API-key credentials,
// verifying secrets in constant time, and producing verified Identities and Decisions.
type Gate struct {
	apiKey               Secret
	masterKey            Secret
	virtualKeys          Manager
	enableVirtualKeys    bool
	allowUnauthenticated bool
	backofficeVerifier   *BackofficeJWTVerifier
	oidcAuthenticator    *OIDCAuthenticator
}

// NewGate creates a new authentication Gate.
func NewGate(cfg GateConfig) *Gate {
	return &Gate{
		apiKey:               cfg.APIKey,
		masterKey:            cfg.MasterKey,
		virtualKeys:          cfg.VirtualKeys,
		enableVirtualKeys:    cfg.EnableVirtualKeys,
		allowUnauthenticated: cfg.AllowUnauthenticated,
		backofficeVerifier:   cfg.BackofficeVerifier,
		oidcAuthenticator:    cfg.OIDCAuthenticator,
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
	parts := strings.Split(header, " ")
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") || parts[1] == "" {
		return "", bearerMalformed
	}
	return parts[1], bearerPresent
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
// NEXT Hub's API-KEY header strictly when all three are absent.
// When neither APIKey nor VirtualKeys is configured, requests are rejected (fail-closed)
// unless AllowUnauthenticated is explicitly true.
func (g *Gate) Authenticate(r *http.Request) (Identity, Decision) {
	if g == nil || r == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}

	token, state := parseBearerToken(r)
	if state == bearerMissing {
		if vals := r.Header.Values("x-api-key"); len(vals) > 0 {
			trimmed := strings.TrimSpace(vals[0])
			if trimmed == "" {
				return AnonymousIdentity(), DecisionUnauthorized
			}
			token = trimmed
			state = bearerPresent
		} else if vals := r.Header.Values("x-litellm-api-key"); len(vals) > 0 {
			trimmed := strings.TrimSpace(vals[0])
			if trimmed == "" {
				return AnonymousIdentity(), DecisionUnauthorized
			}
			token = trimmed
			state = bearerPresent
		} else if vals := r.Header.Values("api-key"); len(vals) > 0 {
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
				return g.oidcAuthenticator.AuthenticateCookieRequest(r)
			}
		}
		if !g.apiKey.IsSet() && !g.enableVirtualKeys && g.backofficeVerifier == nil && g.oidcAuthenticator == nil {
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
		if vk, err := g.virtualKeys.GetKeyByValue(r.Context(), token); err == nil && vk != nil {
			if !vk.IsActive {
				return AnonymousIdentity(), DecisionForbidden
			}
			if vk.ExpiresAt != nil && time.Now().After(*vk.ExpiresAt) {
				return AnonymousIdentity(), DecisionForbidden
			}
			return VirtualKeyIdentity(vk), DecisionAllow
		}
	}

	if g.apiKey.Matches(token) {
		return MasterIdentity(), DecisionAllow
	}

	if g.backofficeVerifier != nil && strings.Count(token, ".") == 2 {
		if projectID := strings.TrimSpace(r.Header.Get("X-NEXTHUB-CLIENT-PROJECT-ID")); projectID != "" {
			if claims, err := g.backofficeVerifier.Verify(r.Context(), token, projectID); err == nil && claims != nil {
				return VirtualKeyIdentity(&VirtualKey{
					ID:       "nexthub_bo:" + claims.ProjectID,
					Name:     claims.Subject,
					IsActive: true,
					Metadata: map[string]string{
						"nexthub_project_id": claims.ProjectID,
						"nexthub_user_id":    claims.Subject,
						"nexthub_org_id":     claims.OrganizationID,
					},
				}), DecisionAllow
			}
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
