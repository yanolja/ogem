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

// JWT Configuration
type JWTConfig struct {
	// JWT signing key (RS256 or HS256)
	SigningKey interface{}

	// JWT verification key (for RS256, this is the public key)
	VerificationKey interface{}

	// JWT algorithm (RS256, HS256, etc.)
	Algorithm string

	// Token expiration duration
	TokenExpiration time.Duration

	// Refresh token expiration
	RefreshExpiration time.Duration

	// JWT issuer
	Issuer string

	// JWT audience
	Audience string

	// CredentialVerifier verifies username/password logins in HandleLogin.
	// When nil, HandleLogin fails closed (501 Not Implemented).
	CredentialVerifier func(ctx context.Context, username, password string) (*AuthenticatedUser, error)

	// RoleResolver optionally resolves current roles and permissions for a
	// subject during token refresh and federated login. When nil, safe
	// least-privilege defaults are used.
	RoleResolver UserRoleResolver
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
	config *JWTConfig
	logger *zap.SugaredLogger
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

// NewJWTManager creates a new JWT manager
func NewJWTManager(config *JWTConfig, logger *zap.SugaredLogger) *JWTManager {
	return &JWTManager{
		config: config,
		logger: logger,
	}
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
			ExpiresAt: jwt.NewNumericDate(now.Add(j.config.TokenExpiration)),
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
			ExpiresAt: jwt.NewNumericDate(now.Add(j.config.RefreshExpiration)),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}

	// Create tokens
	var accessMethod, refreshMethod jwt.SigningMethod
	switch j.config.Algorithm {
	case "RS256":
		accessMethod = jwt.SigningMethodRS256
		refreshMethod = jwt.SigningMethodRS256
	case "HS256":
		accessMethod = jwt.SigningMethodHS256
		refreshMethod = jwt.SigningMethodHS256
	default:
		return "", "", fmt.Errorf("unsupported JWT algorithm: %s", j.config.Algorithm)
	}

	accessToken := jwt.NewWithClaims(accessMethod, accessClaims)
	refreshToken := jwt.NewWithClaims(refreshMethod, refreshClaims)

	accessTokenString, err := accessToken.SignedString(j.config.SigningKey)
	if err != nil {
		return "", "", fmt.Errorf("failed to sign access token: %w", err)
	}

	refreshTokenString, err := refreshToken.SignedString(j.config.SigningKey)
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
	token, err := jwt.ParseWithClaims(tokenString, &JWTClaims{}, func(token *jwt.Token) (interface{}, error) {
		// Validate algorithm
		switch j.config.Algorithm {
		case "RS256":
			if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return j.config.VerificationKey, nil
		case "HS256":
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return j.config.SigningKey, nil
		default:
			return nil, fmt.Errorf("unsupported JWT algorithm: %s", j.config.Algorithm)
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
