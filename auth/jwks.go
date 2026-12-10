package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultBackofficeClockSkew           = 5 * time.Second
	defaultBackofficeMaxTokenAge         = 16 * time.Minute
	defaultBackofficeJWKSCacheTTL        = 10 * time.Minute
	defaultBackofficeJWKSRefreshCooldown = 10 * time.Second
	defaultBackofficeJWKSTimeout         = 10 * time.Second

	maxBackofficeJWKSBodyBytes int64 = 1 << 20 // 1 MiB
	maxBackofficeTokenBytes          = 16 << 10
	minBackofficeRSABits             = 2048
	maxBackofficeUnixSeconds         = 1e12

	backofficeRequiredScope    = "backoffice:access"
	backofficeRequiredTokenUse = "backoffice"
	backofficeAudiencePrefix   = "urn:nexthub:backoffice:"
)

// BackofficeVerifierConfig configures RS256 JWKS verification for NEXT Hub
// Service Backoffice bearer JWTs.
type BackofficeVerifierConfig struct {
	Issuer      string
	ServiceID   string
	JWKSURL     string
	HTTPClient  *http.Client
	ClockSkew   time.Duration
	MaxTokenAge time.Duration
	CacheTTL    time.Duration
	Now         func() time.Time
}

// BackofficeClaims holds the verified claims of a NEXT Hub backoffice JWT.
type BackofficeClaims struct {
	Subject        string    `json:"sub"`
	ProjectID      string    `json:"project_id"`
	OrganizationID string    `json:"organization_id,omitempty"`
	ProjectRoles   []string  `json:"project_roles"`
	OrgRoles       []string  `json:"org_roles,omitempty"`
	PlatformRole   string    `json:"platform_role,omitempty"`
	JTI            string    `json:"jti"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// rs256JWKSCache fetches and caches RSA RS256 public keys from a JWKS endpoint
// with bounded response reads, refresh cooldown on unknown kids, and pure-stdlib
// RS256 JWS signature verification. Shared by BackofficeJWTVerifier and OIDCAuthenticator.
type rs256JWKSCache struct {
	httpClient *http.Client
	cacheTTL   time.Duration
	minRefresh time.Duration
	now        func() time.Time

	mu          sync.RWMutex
	refreshMu   sync.Mutex
	jwksURL     string
	keys        map[string]*rsa.PublicKey
	fetchedAt   time.Time
	lastAttempt time.Time
}

func defaultAuthHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultBackofficeJWKSTimeout
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			MaxIdleConns:          16,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

func newRS256JWKSCache(httpClient *http.Client, cacheTTL, minRefresh time.Duration, now func() time.Time) *rs256JWKSCache {
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient(defaultBackofficeJWKSTimeout)
	}
	if cacheTTL <= 0 {
		cacheTTL = defaultBackofficeJWKSCacheTTL
	}
	if minRefresh <= 0 {
		minRefresh = defaultBackofficeJWKSRefreshCooldown
	}
	if now == nil {
		now = time.Now
	}
	return &rs256JWKSCache{
		httpClient: httpClient,
		cacheTTL:   cacheTTL,
		minRefresh: minRefresh,
		now:        now,
		keys:       make(map[string]*rsa.PublicKey),
	}
}

func (c *rs256JWKSCache) verifyRS256Payload(ctx context.Context, jwksURL, token string) ([]byte, error) {
	if token == "" || len(token) > maxBackofficeTokenBytes || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("invalid token format")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, errors.New("invalid jwt structure")
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("invalid jwt header encoding: %w", err)
	}
	var hdr jwsHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return nil, fmt.Errorf("invalid jwt header json: %w", err)
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("unsupported jwt algorithm %q", hdr.Alg)
	}
	if strings.TrimSpace(hdr.Kid) == "" {
		return nil, errors.New("jwt header missing kid")
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) == 0 {
		return nil, errors.New("invalid jwt signature encoding")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	pubKey, err := c.lookupKey(ctx, jwksURL, hdr.Kid)
	if err != nil {
		return nil, err
	}

	signingInput := parts[0] + "." + parts[1]
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		return nil, fmt.Errorf("jwt signature verification failed: %w", err)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("invalid jwt payload encoding: %w", err)
	}
	return payloadBytes, nil
}

func (c *rs256JWKSCache) lookupKey(ctx context.Context, jwksURL, kid string) (*rsa.PublicKey, error) {
	now := c.now()

	c.mu.RLock()
	sameURL := c.jwksURL == jwksURL
	fresh := sameURL && !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < c.cacheTTL
	pub, ok := c.keys[kid]
	lastAttempt := c.lastAttempt
	c.mu.RUnlock()

	if fresh && ok {
		return pub, nil
	}
	if fresh && !ok && !lastAttempt.IsZero() && now.Sub(lastAttempt) <= c.minRefresh {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}

	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	now = c.now()
	c.mu.RLock()
	sameURL = c.jwksURL == jwksURL
	fresh = sameURL && !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < c.cacheTTL
	pub, ok = c.keys[kid]
	lastAttempt = c.lastAttempt
	c.mu.RUnlock()

	if fresh && ok {
		return pub, nil
	}
	if fresh && !ok && !lastAttempt.IsZero() && now.Sub(lastAttempt) <= c.minRefresh {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}

	keys, err := c.fetchJWKS(ctx, jwksURL)
	attemptTime := c.now()
	if err != nil {
		c.mu.Lock()
		if c.jwksURL == jwksURL && !c.fetchedAt.IsZero() && attemptTime.Sub(c.fetchedAt) < c.cacheTTL {
			c.lastAttempt = attemptTime
		}
		c.mu.Unlock()
		return nil, err
	}

	c.mu.Lock()
	c.jwksURL = jwksURL
	c.keys = keys
	c.fetchedAt = attemptTime
	c.lastAttempt = attemptTime
	pub, ok = c.keys[kid]
	c.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	return pub, nil
}

func (c *rs256JWKSCache) fetchJWKS(ctx context.Context, jwksURL string) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create jwks request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- jwksURL is an operator-configured or discovery-validated JWKS endpoint
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch jwks: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("jwks endpoint returned HTTP %d", resp.StatusCode)
	}

	if resp.ContentLength > maxBackofficeJWKSBodyBytes {
		return nil, fmt.Errorf("jwks response exceeds %d bytes", maxBackofficeJWKSBodyBytes)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBackofficeJWKSBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read jwks response: %w", err)
	}
	if int64(len(body)) > maxBackofficeJWKSBodyBytes {
		return nil, fmt.Errorf("jwks response exceeds %d bytes", maxBackofficeJWKSBodyBytes)
	}

	var doc jwksDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("failed to decode jwks json: %w", err)
	}

	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, entry := range doc.Keys {
		if entry.Kty != "RSA" || strings.TrimSpace(entry.Kid) == "" {
			continue
		}
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		if entry.Alg != "" && entry.Alg != "RS256" {
			continue
		}
		pub, err := parseRSAPublicJWK(entry.N, entry.E)
		if err != nil {
			continue
		}
		keys[entry.Kid] = pub
	}
	return keys, nil
}

// BackofficeJWTVerifier verifies NEXT Hub backoffice RS256 JWTs against a
// cached JWKS endpoint using only Go standard library cryptography.
type BackofficeJWTVerifier struct {
	issuer      string
	serviceID   string
	expectedAud string
	jwksURL     string
	clockSkew   time.Duration
	maxTokenAge time.Duration
	cacheTTL    time.Duration
	now         func() time.Time
	jwks        *rs256JWKSCache
}

// NewBackofficeJWTVerifier constructs a new NEXT Hub backoffice RS256 JWT verifier.
func NewBackofficeJWTVerifier(cfg BackofficeVerifierConfig) (*BackofficeJWTVerifier, error) {
	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		return nil, errors.New("backoffice verifier requires issuer")
	}
	serviceID := strings.TrimSpace(cfg.ServiceID)
	if serviceID == "" {
		return nil, errors.New("backoffice verifier requires service_id")
	}

	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if jwksURL == "" {
		jwksURL = strings.TrimRight(issuer, "/") + "/.well-known/jwks.json"
	}
	parsedURL, err := url.Parse(jwksURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("invalid backoffice jwks_url %q", jwksURL)
	}

	clockSkew := cfg.ClockSkew
	if clockSkew <= 0 {
		clockSkew = defaultBackofficeClockSkew
	}
	maxTokenAge := cfg.MaxTokenAge
	if maxTokenAge <= 0 {
		maxTokenAge = defaultBackofficeMaxTokenAge
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = defaultBackofficeJWKSCacheTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient(defaultBackofficeJWKSTimeout)
	}

	return &BackofficeJWTVerifier{
		issuer:      issuer,
		serviceID:   serviceID,
		expectedAud: backofficeAudiencePrefix + serviceID,
		jwksURL:     jwksURL,
		clockSkew:   clockSkew,
		maxTokenAge: maxTokenAge,
		cacheTTL:    cacheTTL,
		now:         nowFn,
		jwks:        newRS256JWKSCache(httpClient, cacheTTL, defaultBackofficeJWKSRefreshCooldown, nowFn),
	}, nil
}

type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ,omitempty"`
}

type backofficePayload struct {
	Iss            string          `json:"iss"`
	Aud            json.RawMessage `json:"aud"`
	Sub            string          `json:"sub"`
	JTI            string          `json:"jti"`
	Scope          string          `json:"scope"`
	TokenUse       string          `json:"token_use"`
	ProjectID      string          `json:"project_id"`
	OrganizationID string          `json:"organization_id"`
	OrgID          string          `json:"org_id"`
	ProjectRoles   []string        `json:"project_roles"`
	OrgRoles       []string        `json:"org_roles"`
	PlatformRole   string          `json:"platform_role"`
	Exp            *float64        `json:"exp"`
	Iat            *float64        `json:"iat"`
	Nbf            *float64        `json:"nbf"`
}

type jwksDocument struct {
	Keys []jwkEntry `json:"keys"`
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// Verify cryptographically verifies a NEXT Hub backoffice RS256 JWT and enforces
// all issuer, audience, scope, token_use, project binding, role, and lifetime claims.
func (v *BackofficeJWTVerifier) Verify(ctx context.Context, token string, expectedProjectID string) (*BackofficeClaims, error) {
	if v == nil || v.jwks == nil {
		return nil, errors.New("backoffice verifier is not configured")
	}

	expectedProjectID = strings.TrimSpace(expectedProjectID)
	if expectedProjectID == "" {
		return nil, errors.New("expected project_id is required")
	}

	payloadBytes, err := v.jwks.verifyRS256Payload(ctx, v.jwksURL, token)
	if err != nil {
		return nil, err
	}

	var payload backofficePayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, fmt.Errorf("invalid jwt payload json: %w", err)
	}

	return v.validateClaims(&payload, expectedProjectID)
}

func (v *BackofficeJWTVerifier) validateClaims(payload *backofficePayload, expectedProjectID string) (*BackofficeClaims, error) {
	if payload.Iss != v.issuer {
		return nil, fmt.Errorf("invalid issuer %q", payload.Iss)
	}
	if !audienceMatches(payload.Aud, v.expectedAud) {
		return nil, errors.New("invalid audience")
	}
	if payload.Scope != backofficeRequiredScope {
		return nil, fmt.Errorf("invalid scope %q", payload.Scope)
	}
	if payload.TokenUse != backofficeRequiredTokenUse {
		return nil, fmt.Errorf("invalid token_use %q", payload.TokenUse)
	}
	if payload.ProjectID == "" || payload.ProjectID != expectedProjectID {
		return nil, errors.New("project_id claim mismatch")
	}
	if strings.TrimSpace(payload.Sub) == "" {
		return nil, errors.New("missing sub claim")
	}
	if strings.TrimSpace(payload.JTI) == "" {
		return nil, errors.New("missing jti claim")
	}

	projectRoles := cleanNonEmptyStrings(payload.ProjectRoles)
	if len(projectRoles) == 0 {
		return nil, errors.New("project_roles claim must be non-empty")
	}

	expTime, err := parseFiniteUnixTime(payload.Exp)
	if err != nil {
		return nil, fmt.Errorf("invalid exp claim: %w", err)
	}
	iatTime, err := parseFiniteUnixTime(payload.Iat)
	if err != nil {
		return nil, fmt.Errorf("invalid iat claim: %w", err)
	}

	now := v.now().UTC()
	if now.After(expTime.Add(v.clockSkew)) {
		return nil, errors.New("token expired")
	}
	if iatTime.After(now.Add(v.clockSkew)) {
		return nil, errors.New("token issued in the future")
	}
	if expTime.Before(iatTime) {
		return nil, errors.New("token exp precedes iat")
	}
	if expTime.Sub(iatTime) > v.maxTokenAge {
		return nil, errors.New("token lifetime exceeds max age")
	}
	if payload.Nbf != nil {
		nbfTime, err := parseFiniteUnixTime(payload.Nbf)
		if err != nil {
			return nil, fmt.Errorf("invalid nbf claim: %w", err)
		}
		if nbfTime.After(now.Add(v.clockSkew)) {
			return nil, errors.New("token not yet valid")
		}
	}

	orgID := payload.OrganizationID
	if orgID == "" {
		orgID = payload.OrgID
	}

	return &BackofficeClaims{
		Subject:        payload.Sub,
		ProjectID:      payload.ProjectID,
		OrganizationID: orgID,
		ProjectRoles:   projectRoles,
		OrgRoles:       cleanNonEmptyStrings(payload.OrgRoles),
		PlatformRole:   payload.PlatformRole,
		JTI:            payload.JTI,
		ExpiresAt:      expTime,
	}, nil
}

func audienceMatches(raw json.RawMessage, expected string) bool {
	if len(raw) == 0 {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == expected
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, aud := range list {
			if aud == expected {
				return true
			}
		}
	}
	return false
}

func parseFiniteUnixTime(raw *float64) (time.Time, error) {
	if raw == nil {
		return time.Time{}, errors.New("missing timestamp")
	}
	val := *raw
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > maxBackofficeUnixSeconds {
		return time.Time{}, errors.New("non-finite or out-of-range timestamp")
	}
	sec, frac := math.Modf(val)
	return time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC(), nil
}

func cleanNonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseRSAPublicJWK(nB64, eB64 string) (*rsa.PublicKey, error) {
	if nB64 == "" || eB64 == "" {
		return nil, errors.New("missing rsa modulus or exponent")
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(nB64)
	if err != nil || len(nBytes) == 0 {
		return nil, errors.New("invalid rsa modulus encoding")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eB64)
	if err != nil || len(eBytes) == 0 {
		return nil, errors.New("invalid rsa exponent encoding")
	}

	n := new(big.Int).SetBytes(nBytes)
	if n.Sign() <= 0 || n.BitLen() < minBackofficeRSABits {
		return nil, errors.New("rsa modulus too small or invalid")
	}

	eBig := new(big.Int).SetBytes(eBytes)
	if !eBig.IsInt64() {
		return nil, errors.New("rsa exponent out of range")
	}
	eVal := eBig.Int64()
	if eVal <= 1 || eVal > math.MaxInt32 || eVal%2 == 0 {
		return nil, errors.New("invalid rsa exponent")
	}

	return &rsa.PublicKey{
		N: n,
		E: int(eVal),
	}, nil
}
