package auth

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

const (
	maxAuthBodyBytes   int64 = 1 << 20 // 1 MiB
	maxPEMKeyFileBytes int64 = 64 << 10
	minRSAKeyBits            = 2048
)

// UserRoleResolver resolves the current roles and permissions for an
// authenticated subject (e.g., user ID or provider-scoped subject).
// When nil, auth managers fall back to least-privilege defaults without
// elevating privileges.
type UserRoleResolver interface {
	ResolveRoles(ctx context.Context, subject string) (roles []string, permissions []string, err error)
}

// UserRoleResolverFunc adapts a function to UserRoleResolver.
type UserRoleResolverFunc func(ctx context.Context, subject string) ([]string, []string, error)

// ResolveRoles implements UserRoleResolver.
func (f UserRoleResolverFunc) ResolveRoles(ctx context.Context, subject string) ([]string, []string, error) {
	return f(ctx, subject)
}

func defaultLeastPrivilegeRoles() ([]string, []string) {
	return []string{"user"}, []string{"chat:create", "embedding:create"}
}

// JWTConfig configures JWT token signing and verification (HS256 or RS256).
type JWTConfig struct {
	// JWT signing key (RS256 *rsa.PrivateKey or HS256 []byte).
	SigningKey interface{} `yaml:"-" json:"-"`

	// JWT verification key (for RS256, this is *rsa.PublicKey).
	VerificationKey interface{} `yaml:"-" json:"-"`

	// Optional YAML/config string key material:
	// SecretKey sets the HS256 HMAC secret (never serialized to JSON).
	SecretKey string `yaml:"secret_key,omitempty" json:"-"`

	// PrivateKey sets a PEM-encoded RSA private key or path to a PEM file (never serialized to JSON).
	PrivateKey string `yaml:"private_key,omitempty" json:"-"`

	// PublicKey sets a PEM-encoded RSA public key or path to a PEM file.
	PublicKey string `yaml:"public_key,omitempty" json:"public_key,omitempty"`

	// JWT algorithm (RS256, HS256, etc.)
	Algorithm string `yaml:"algorithm,omitempty" json:"algorithm,omitempty"`

	// Token expiration duration
	TokenExpiration time.Duration `yaml:"token_expiration,omitempty" json:"token_expiration,omitempty"`

	// Refresh token expiration
	RefreshExpiration time.Duration `yaml:"refresh_expiration,omitempty" json:"refresh_expiration,omitempty"`

	// JWT issuer
	Issuer string `yaml:"issuer,omitempty" json:"issuer,omitempty"`

	// JWT audience
	Audience string `yaml:"audience,omitempty" json:"audience,omitempty"`

	// CredentialVerifier verifies username/password logins in HandleLogin.
	// When nil, HandleLogin fails closed (501 Not Implemented).
	CredentialVerifier func(ctx context.Context, username, password string) (*AuthenticatedUser, error) `yaml:"-" json:"-"`

	// RoleResolver optionally resolves current roles and permissions for a
	// subject during token refresh and federated login. When nil, safe
	// least-privilege defaults are used.
	RoleResolver UserRoleResolver `yaml:"-" json:"-"`
}

// IsConfigured reports whether c carries signing or verification key material.
func (c *JWTConfig) IsConfigured() bool {
	if c == nil {
		return false
	}
	return c.SigningKey != nil ||
		c.VerificationKey != nil ||
		strings.TrimSpace(c.SecretKey) != "" ||
		strings.TrimSpace(c.PrivateKey) != "" ||
		strings.TrimSpace(c.PublicKey) != ""
}

// AuthenticatedUser is the verified user identity returned by CredentialVerifier.
type AuthenticatedUser struct {
	UserID       string
	Email        string
	Username     string
	Roles        []string
	Permissions  []string
	TeamID       string
	Organization string
}

// JWTManager handles JWT token operations
type JWTManager struct {
	config                  *JWTConfig
	logger                  *zap.SugaredLogger
	resolvedAlgorithm       string
	resolvedSigningKey      interface{}
	resolvedVerificationKey interface{}
}

// JWTClaims represents the structure of JWT claims
type JWTClaims struct {
	UserID       string   `json:"user_id"`
	Email        string   `json:"email"`
	Username     string   `json:"username"`
	Roles        []string `json:"roles"`
	Permissions  []string `json:"permissions"`
	TeamID       string   `json:"team_id,omitempty"`
	Organization string   `json:"organization,omitempty"`
	jwt.RegisteredClaims
}

// NewJWTManager creates a new JWT manager.
// String key material (SecretKey, PrivateKey, PublicKey) is resolved internally
// without mutating config when SigningKey/VerificationKey are not already provided.
func NewJWTManager(config *JWTConfig, logger *zap.SugaredLogger) *JWTManager {
	mgr := &JWTManager{
		config: config,
		logger: logger,
	}
	if config == nil {
		return mgr
	}

	alg := strings.TrimSpace(config.Algorithm)
	if alg == "" {
		switch {
		case config.SigningKey != nil:
			if _, ok := config.SigningKey.(*rsa.PrivateKey); ok {
				alg = "RS256"
			} else {
				alg = "HS256"
			}
		case config.VerificationKey != nil:
			if _, ok := config.VerificationKey.(*rsa.PublicKey); ok {
				alg = "RS256"
			} else {
				alg = "HS256"
			}
		case strings.TrimSpace(config.PrivateKey) != "" || strings.TrimSpace(config.PublicKey) != "":
			alg = "RS256"
		case strings.TrimSpace(config.SecretKey) != "":
			alg = "HS256"
		}
	}
	switch {
	case strings.EqualFold(alg, "HS256"):
		mgr.resolvedAlgorithm = "HS256"
		if config.SigningKey == nil && strings.TrimSpace(config.SecretKey) != "" {
			mgr.resolvedSigningKey = []byte(config.SecretKey)
		}
	case strings.EqualFold(alg, "RS256"):
		mgr.resolvedAlgorithm = "RS256"
		if config.SigningKey == nil && strings.TrimSpace(config.PrivateKey) != "" {
			privKey, err := loadRSAPrivateKeyMaterial(config.PrivateKey)
			if err != nil {
				if logger != nil {
					logger.Warnw("Failed to load JWT RSA private key material", "error", err)
				}
			} else {
				mgr.resolvedSigningKey = privKey
				if config.VerificationKey == nil && strings.TrimSpace(config.PublicKey) == "" {
					mgr.resolvedVerificationKey = &privKey.PublicKey
				}
			}
		}
		if config.VerificationKey == nil && strings.TrimSpace(config.PublicKey) != "" {
			pubKey, err := loadRSAPublicKeyMaterial(config.PublicKey)
			if err != nil {
				if logger != nil {
					logger.Warnw("Failed to load JWT RSA public key material", "error", err)
				}
			} else {
				mgr.resolvedVerificationKey = pubKey
			}
		}
	default:
		mgr.resolvedAlgorithm = alg
	}

	return mgr
}

func (j *JWTManager) effectiveAlgorithm() string {
	if j == nil || j.config == nil {
		return ""
	}
	if alg := strings.TrimSpace(j.config.Algorithm); alg != "" {
		switch {
		case strings.EqualFold(alg, "HS256"):
			return "HS256"
		case strings.EqualFold(alg, "RS256"):
			return "RS256"
		default:
			return alg
		}
	}
	return j.resolvedAlgorithm
}

func (j *JWTManager) effectiveSigningKey() interface{} {
	if j == nil || j.config == nil {
		return nil
	}
	if j.config.SigningKey != nil {
		return j.config.SigningKey
	}
	return j.resolvedSigningKey
}

func (j *JWTManager) effectiveVerificationKey() interface{} {
	if j == nil || j.config == nil {
		return nil
	}
	if j.config.VerificationKey != nil {
		return j.config.VerificationKey
	}
	return j.resolvedVerificationKey
}

func (j *JWTManager) effectiveTokenExpiration() time.Duration {
	if j != nil && j.config != nil && j.config.TokenExpiration != 0 {
		return j.config.TokenExpiration
	}
	return time.Hour
}

func (j *JWTManager) effectiveRefreshExpiration() time.Duration {
	if j != nil && j.config != nil && j.config.RefreshExpiration != 0 {
		return j.config.RefreshExpiration
	}
	return 7 * 24 * time.Hour
}

// GenerateToken creates a new JWT token for the user
func (j *JWTManager) GenerateToken(userID, email, username string, roles, permissions []string, teamID, organization string) (string, string, error) {
	if j == nil || j.config == nil {
		return "", "", fmt.Errorf("JWT manager not configured")
	}
	now := time.Now()

	// Access token claims
	accessClaims := &JWTClaims{
		UserID:       userID,
		Email:        email,
		Username:     username,
		Roles:        roles,
		Permissions:  permissions,
		TeamID:       teamID,
		Organization: organization,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.config.Issuer,
			Subject:   userID,
			Audience:  []string{j.config.Audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(j.effectiveTokenExpiration())),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}

	// Refresh token claims (minimal)
	refreshClaims := &JWTClaims{
		UserID: userID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.config.Issuer,
			Subject:   userID,
			Audience:  []string{j.config.Audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(j.effectiveRefreshExpiration())),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}

	// Create tokens
	var accessMethod, refreshMethod jwt.SigningMethod
	alg := j.effectiveAlgorithm()
	switch alg {
	case "RS256":
		accessMethod = jwt.SigningMethodRS256
		refreshMethod = jwt.SigningMethodRS256
	case "HS256":
		accessMethod = jwt.SigningMethodHS256
		refreshMethod = jwt.SigningMethodHS256
	default:
		return "", "", fmt.Errorf("unsupported JWT algorithm: %s", alg)
	}

	accessToken := jwt.NewWithClaims(accessMethod, accessClaims)
	refreshToken := jwt.NewWithClaims(refreshMethod, refreshClaims)

	signingKey := j.effectiveSigningKey()
	accessTokenString, err := accessToken.SignedString(signingKey)
	if err != nil {
		return "", "", fmt.Errorf("failed to sign access token: %w", err)
	}

	refreshTokenString, err := refreshToken.SignedString(signingKey)
	if err != nil {
		return "", "", fmt.Errorf("failed to sign refresh token: %w", err)
	}

	return accessTokenString, refreshTokenString, nil
}

// ValidateToken validates and parses a JWT token
func (j *JWTManager) ValidateToken(tokenString string) (*JWTClaims, error) {
	if j == nil || j.config == nil {
		return nil, fmt.Errorf("JWT manager not configured")
	}
	alg := j.effectiveAlgorithm()
	token, err := jwt.ParseWithClaims(tokenString, &JWTClaims{}, func(token *jwt.Token) (interface{}, error) {
		// Validate algorithm
		switch alg {
		case "RS256":
			if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return j.effectiveVerificationKey(), nil
		case "HS256":
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return j.effectiveSigningKey(), nil
		default:
			return nil, fmt.Errorf("unsupported JWT algorithm: %s", alg)
		}
	})

	if err != nil {
		return nil, fmt.Errorf("failed to parse token: %w", err)
	}

	if !token.Valid {
		return nil, fmt.Errorf("invalid token")
	}

	claims, ok := token.Claims.(*JWTClaims)
	if !ok {
		return nil, fmt.Errorf("invalid token claims")
	}

	// Validate issuer and audience
	if claims.Issuer != j.config.Issuer {
		return nil, fmt.Errorf("invalid issuer")
	}

	validAudience := false
	for _, aud := range claims.Audience {
		if aud == j.config.Audience {
			validAudience = true
			break
		}
	}
	if !validAudience {
		return nil, fmt.Errorf("invalid audience")
	}

	return claims, nil
}

// RefreshToken generates a new access token from a valid refresh token
func (j *JWTManager) RefreshToken(refreshTokenString string, roles, permissions []string, teamID, organization string) (string, error) {
	claims, err := j.ValidateToken(refreshTokenString)
	if err != nil {
		return "", fmt.Errorf("invalid refresh token: %w", err)
	}

	// Generate new access token
	accessToken, _, err := j.GenerateToken(claims.UserID, claims.Email, claims.Username, roles, permissions, teamID, organization)
	if err != nil {
		return "", fmt.Errorf("failed to generate new access token: %w", err)
	}

	return accessToken, nil
}

// ExtractTokenFromRequest extracts JWT token from HTTP request
func (j *JWTManager) ExtractTokenFromRequest(r *http.Request) (string, error) {
	// Check Authorization header
	authHeader := r.Header.Get("Authorization")
	if authHeader != "" {
		parts := strings.Split(authHeader, " ")
		if len(parts) == 2 && strings.ToLower(parts[0]) == "bearer" {
			return parts[1], nil
		}
	}

	// Check cookie
	cookie, err := r.Cookie("access_token")
	if err == nil && cookie.Value != "" {
		return cookie.Value, nil
	}

	// Check query parameter
	token := r.URL.Query().Get("access_token")
	if token != "" {
		return token, nil
	}

	return "", fmt.Errorf("no token found in request")
}

type jwtClaimsContextKey struct{}

// JWTMiddleware creates HTTP middleware for JWT authentication
func (j *JWTManager) JWTMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, err := j.ExtractTokenFromRequest(r)
		if err != nil {
			http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}

		claims, err := j.ValidateToken(token)
		if err != nil {
			http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}

		// Add claims to request context
		ctx := context.WithValue(r.Context(), jwtClaimsContextKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	}
}

// GetClaimsFromContext extracts JWT claims from request context
func GetClaimsFromContext(ctx context.Context) (*JWTClaims, error) {
	if ctx == nil {
		return nil, fmt.Errorf("no JWT claims found in context")
	}
	claims, ok := ctx.Value(jwtClaimsContextKey{}).(*JWTClaims)
	if !ok || claims == nil {
		return nil, fmt.Errorf("no JWT claims found in context")
	}
	return claims, nil
}

// AuthenticateRequest extracts an Authorization: Bearer <token> header from r,
// verifies the JWT via ValidateToken, and returns a verified Gate Identity and Decision.
// Identity metadata carries user_id, email, org_id, team_id, roles, rbac_role, and session_iat
// so Gate, PrincipalFromIdentity, and tenant session-timeout enforcement work natively.
func (j *JWTManager) AuthenticateRequest(r *http.Request) (Identity, Decision) {
	if j == nil || j.config == nil || r == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}
	token, state := parseBearerToken(r)
	if state != bearerPresent {
		return AnonymousIdentity(), DecisionUnauthorized
	}
	vk, ok := j.authenticateBearerToken(token)
	if !ok || vk == nil {
		return AnonymousIdentity(), DecisionUnauthorized
	}
	return VirtualKeyIdentity(vk), DecisionAllow
}

// ExternalAuthenticator adapts JWTManager to auth.ExternalAuthenticator (GateConfig.External)
// so auth.Gate can verify JWT bearer tokens natively alongside API keys, virtual keys, and OIDC sessions.
func (j *JWTManager) ExternalAuthenticator() ExternalAuthenticator {
	return func(_ *http.Request, token string) (*VirtualKey, bool) {
		return j.authenticateBearerToken(token)
	}
}

func (j *JWTManager) authenticateBearerToken(token string) (*VirtualKey, bool) {
	if j == nil || j.config == nil || strings.TrimSpace(token) == "" {
		return nil, false
	}
	claims, err := j.ValidateToken(token)
	if err != nil || claims == nil {
		return nil, false
	}
	return virtualKeyFromJWTClaims(claims)
}

func virtualKeyFromJWTClaims(claims *JWTClaims) (*VirtualKey, bool) {
	if claims == nil {
		return nil, false
	}
	subject := strings.TrimSpace(claims.UserID)
	if subject == "" {
		subject = strings.TrimSpace(claims.Subject)
	}
	if subject == "" {
		return nil, false
	}

	name := strings.TrimSpace(claims.Username)
	if name == "" {
		name = strings.TrimSpace(claims.Email)
	}
	if name == "" {
		name = subject
	}

	orgID := strings.TrimSpace(claims.Organization)
	teamID := strings.TrimSpace(claims.TeamID)
	email := strings.TrimSpace(claims.Email)
	rbacRole := resolveJWTRBACRole(claims.Roles)

	metadata := map[string]string{
		MetaAuthMethod: string(AuthMethodJWT),
		"user_id":      subject,
		"rbac_role":    string(rbacRole),
	}
	if email != "" {
		metadata["email"] = email
		metadata["user_email"] = email
	}
	if username := strings.TrimSpace(claims.Username); username != "" {
		metadata["username"] = username
	}
	if orgID != "" {
		metadata["org_id"] = orgID
	}
	if teamID != "" {
		metadata["team_id"] = teamID
	}
	if len(claims.Roles) > 0 {
		cleanedRoles := make([]string, 0, len(claims.Roles))
		for _, r := range claims.Roles {
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				cleanedRoles = append(cleanedRoles, trimmed)
			}
		}
		if len(cleanedRoles) > 0 {
			metadata["roles"] = strings.Join(cleanedRoles, ",")
		}
	}

	vk := &VirtualKey{
		ID:       "jwt:" + subject,
		Name:     name,
		OrgID:    orgID,
		TeamID:   teamID,
		UserID:   subject,
		IsActive: true,
		Metadata: metadata,
	}
	if claims.IssuedAt != nil && !claims.IssuedAt.IsZero() {
		iat := claims.IssuedAt.UTC()
		vk.CreatedAt = iat
		metadata["session_iat"] = strconv.FormatInt(iat.Unix(), 10)
	}
	if claims.ExpiresAt != nil && !claims.ExpiresAt.IsZero() {
		exp := claims.ExpiresAt.UTC()
		vk.ExpiresAt = &exp
	}

	return vk, true
}

func resolveJWTRBACRole(roles []string) RBACRole {
	best := RBACRole("")
	consider := func(candidate RBACRole) {
		if rbacRoleRank(candidate) > rbacRoleRank(best) {
			best = candidate
		}
	}
	for _, raw := range roles {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if parsed, ok := ParseRBACRole(trimmed); ok {
			consider(parsed)
			continue
		}
		if strings.EqualFold(trimmed, "admin") {
			consider(RBACPlatformAdmin)
		}
	}
	if best == "" {
		return RBACViewer
	}
	return best
}

// TokenResponse represents the response structure for token endpoints
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// LoginRequest represents login request structure
type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Email    string `json:"email,omitempty"`
}

// RefreshRequest represents refresh token request
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// HandleLogin handles user login and token generation
func (j *JWTManager) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.Body == nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)

	var loginReq LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&loginReq); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if j == nil || j.config == nil || j.config.CredentialVerifier == nil {
		http.Error(w, "Password authentication is not configured", http.StatusNotImplemented)
		return
	}

	user, err := j.config.CredentialVerifier(r.Context(), loginReq.Username, loginReq.Password)
	if err != nil || user == nil || user.UserID == "" {
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	accessToken, refreshToken, err := j.GenerateToken(
		user.UserID,
		user.Email,
		user.Username,
		user.Roles,
		user.Permissions,
		user.TeamID,
		user.Organization,
	)
	if err != nil {
		if j.logger != nil {
			j.logger.Errorw("Failed to generate tokens", "error", err)
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	response := TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(j.config.TokenExpiration.Seconds()),
	}

	w.Header().Set("Content-Type", "application/json")
	// #nosec G117 -- JWT token endpoint intentionally returns issued access_token
	if err := json.NewEncoder(w).Encode(response); err != nil && j.logger != nil {
		j.logger.Errorw("Failed to encode login token response", "error", err)
	}
}

// HandleRefresh handles token refresh and rotates the refresh token.
func (j *JWTManager) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if j == nil || j.config == nil {
		http.Error(w, "JWT authentication is not configured", http.StatusNotImplemented)
		return
	}

	if r.Body == nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)

	var refreshReq RefreshRequest
	if err := json.NewDecoder(r.Body).Decode(&refreshReq); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	claims, err := j.ValidateToken(refreshReq.RefreshToken)
	if err != nil {
		if j.logger != nil {
			j.logger.Errorw("Failed to validate refresh token", "error", err)
		}
		http.Error(w, "Invalid refresh token", http.StatusUnauthorized)
		return
	}

	subject := claims.UserID
	if subject == "" {
		subject = claims.Subject
	}

	roles, permissions, err := j.resolveUserRoles(r.Context(), subject)
	if err != nil {
		if j.logger != nil {
			j.logger.Warnw("Failed to resolve roles during token refresh", "error", err)
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	accessToken, rotatedRefreshToken, err := j.GenerateToken(
		claims.UserID,
		claims.Email,
		claims.Username,
		roles,
		permissions,
		claims.TeamID,
		claims.Organization,
	)
	if err != nil {
		if j.logger != nil {
			j.logger.Errorw("Failed to refresh token", "error", err)
		}
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	response := TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: rotatedRefreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(j.config.TokenExpiration.Seconds()),
	}

	w.Header().Set("Content-Type", "application/json")
	// #nosec G117 -- JWT token endpoint intentionally returns issued access_token
	if err := json.NewEncoder(w).Encode(response); err != nil && j.logger != nil {
		j.logger.Errorw("Failed to encode refresh token response", "error", err)
	}
}

func (j *JWTManager) resolveUserRoles(ctx context.Context, subject string) ([]string, []string, error) {
	if j != nil && j.config != nil && j.config.RoleResolver != nil {
		return j.config.RoleResolver.ResolveRoles(ctx, subject)
	}
	roles, permissions := defaultLeastPrivilegeRoles()
	return roles, permissions, nil
}

// LoadRSAKeysFromFiles loads RSA private and public keys from PEM files.
// Private keys may be encoded in PKCS#1 or PKCS#8 format. Public keys may be
// encoded in PKIX or PKCS#1 format; when publicKeyPath is empty, the public
// key is derived directly from the private key.
func LoadRSAKeysFromFiles(privateKeyPath, publicKeyPath string) (*rsa.PrivateKey, *rsa.PublicKey, error) {
	return loadRSAKeys(privateKeyPath, publicKeyPath)
}

func loadRSAKeys(privateKeyPath, publicKeyPath string) (*rsa.PrivateKey, *rsa.PublicKey, error) {
	if strings.TrimSpace(privateKeyPath) == "" {
		return nil, nil, fmt.Errorf("private key path is required")
	}

	privData, err := readBoundedPEMFile(privateKeyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read private key file: %w", err)
	}

	privBlock, _ := pem.Decode(privData)
	if privBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode private key PEM block")
	}

	privKey, err := parseRSAPrivateKey(privBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if err := privKey.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid RSA private key: %w", err)
	}
	if privKey.N.BitLen() < minRSAKeyBits {
		return nil, nil, fmt.Errorf("RSA key size %d bits is below minimum %d bits", privKey.N.BitLen(), minRSAKeyBits)
	}

	if strings.TrimSpace(publicKeyPath) == "" {
		return privKey, &privKey.PublicKey, nil
	}

	pubData, err := readBoundedPEMFile(publicKeyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read public key file: %w", err)
	}

	pubBlock, _ := pem.Decode(pubData)
	if pubBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode public key PEM block")
	}

	pubKey, err := parseRSAPublicKey(pubBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if !pubKey.Equal(&privKey.PublicKey) {
		return nil, nil, fmt.Errorf("public key does not match private key")
	}

	return privKey, pubKey, nil
}

func readBoundedPEMFile(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("key path must not be empty")
	}
	if strings.ContainsRune(path, '\x00') {
		return nil, fmt.Errorf("invalid key path")
	}
	for _, seg := range strings.Split(filepath.ToSlash(path), "/") {
		if seg == ".." {
			return nil, fmt.Errorf("path traversal is not permitted in key path")
		}
	}

	cleaned := filepath.Clean(path)
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return nil, fmt.Errorf("invalid key file path")
	}

	f, err := os.OpenInRoot(dir, base)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("key path must be a regular file")
	}

	data, err := io.ReadAll(io.LimitReader(f, maxPEMKeyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxPEMKeyFileBytes {
		return nil, fmt.Errorf("key file exceeds maximum allowed size (%d bytes)", maxPEMKeyFileBytes)
	}
	return data, nil
}

func loadRSAPrivateKeyMaterial(raw string) (*rsa.PrivateKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("private key material is empty")
	}
	var pemBytes []byte
	if strings.Contains(trimmed, "-----BEGIN") {
		pemBytes = []byte(trimmed)
	} else {
		var err error
		pemBytes, err = readBoundedPEMFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key file: %w", err)
		}
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("failed to decode private key PEM block")
	}
	privKey, err := parseRSAPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	if err := privKey.Validate(); err != nil {
		return nil, fmt.Errorf("invalid RSA private key: %w", err)
	}
	if privKey.N.BitLen() < minRSAKeyBits {
		return nil, fmt.Errorf("RSA key size %d bits is below minimum %d bits", privKey.N.BitLen(), minRSAKeyBits)
	}
	return privKey, nil
}

func loadRSAPublicKeyMaterial(raw string) (*rsa.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("public key material is empty")
	}
	var pemBytes []byte
	if strings.Contains(trimmed, "-----BEGIN") {
		pemBytes = []byte(trimmed)
	} else {
		var err error
		pemBytes, err = readBoundedPEMFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("failed to read public key file: %w", err)
		}
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("failed to decode public key PEM block")
	}
	return parseRSAPublicKey(block.Bytes)
}

func parseRSAPrivateKey(der []byte) (*rsa.PrivateKey, error) {
	if privKey, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return privKey, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("failed to parse RSA private key as PKCS#1 or PKCS#8: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("PKCS#8 private key is not an RSA key")
	}
	return rsaKey, nil
}

func parseRSAPublicKey(der []byte) (*rsa.PublicKey, error) {
	if parsed, err := x509.ParsePKIXPublicKey(der); err == nil {
		rsaKey, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("PKIX public key is not an RSA key")
		}
		return rsaKey, nil
	}
	rsaKey, err := x509.ParsePKCS1PublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("failed to parse RSA public key as PKIX or PKCS#1: %w", err)
	}
	return rsaKey, nil
}

// DefaultJWTConfig returns a default JWT configuration
func DefaultJWTConfig() *JWTConfig {
	return &JWTConfig{
		Algorithm:         "HS256",
		TokenExpiration:   time.Hour * 1,      // 1 hour
		RefreshExpiration: time.Hour * 24 * 7, // 7 days
		Issuer:            "ogem-proxy",
		Audience:          "ogem-api",
	}
}
