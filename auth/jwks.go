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
	"strings"
	"sync"
	"time"
)

const (
	defaultJWKSCacheTTL        = 10 * time.Minute
	defaultJWKSRefreshCooldown = 10 * time.Second
	defaultJWKSTimeout         = 10 * time.Second

	maxJWKSBodyBytes  int64 = 1 << 20 // 1 MiB
	maxJWTBytes             = 16 << 10
	minJWKSRSABits          = 2048
	maxJWTUnixSeconds       = 1e12
)

// rs256JWKSCache fetches and caches RSA RS256 public keys from a JWKS endpoint
// with bounded response reads, refresh cooldown on unknown kids, and pure-stdlib
// RS256 JWS signature verification. Shared by JWKSVerifier and OIDCAuthenticator.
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
		timeout = defaultJWKSTimeout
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
		httpClient = defaultAuthHTTPClient(defaultJWKSTimeout)
	}
	if cacheTTL <= 0 {
		cacheTTL = defaultJWKSCacheTTL
	}
	if minRefresh <= 0 {
		minRefresh = defaultJWKSRefreshCooldown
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
	if token == "" || len(token) > maxJWTBytes || strings.ContainsAny(token, " \t\r\n") {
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

	if resp.ContentLength > maxJWKSBodyBytes {
		return nil, fmt.Errorf("jwks response exceeds %d bytes", maxJWKSBodyBytes)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read jwks response: %w", err)
	}
	if int64(len(body)) > maxJWKSBodyBytes {
		return nil, fmt.Errorf("jwks response exceeds %d bytes", maxJWKSBodyBytes)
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

type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ,omitempty"`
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
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > maxJWTUnixSeconds {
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
	if n.Sign() <= 0 || n.BitLen() < minJWKSRSABits {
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

// JWKSVerifier checks RS256 JWT signatures against a JWKS endpoint, with cached
// keys, bounded reads and a refresh cooldown on unknown key ids. Claims (issuer,
// audience, lifetime) are the caller's to check: distributions that accept a
// console's signed tokens build on it (see extension.Hooks.Authenticate).
type JWKSVerifier struct {
	url   string
	cache *rs256JWKSCache
}

// NewJWKSVerifier returns a verifier for the keys at jwksURL. httpClient may be nil.
func NewJWKSVerifier(jwksURL string, httpClient *http.Client) (*JWKSVerifier, error) {
	u := strings.TrimSpace(jwksURL)
	if u == "" {
		return nil, errors.New("jwks url is required")
	}
	if httpClient == nil {
		httpClient = defaultAuthHTTPClient(defaultJWKSTimeout)
	}
	return &JWKSVerifier{url: u, cache: newRS256JWKSCache(httpClient, defaultJWKSCacheTTL, defaultJWKSRefreshCooldown, time.Now)}, nil
}

// VerifySignature returns the JWT payload JSON when token is an RS256 JWS signed by a key of the JWKS.
func (v *JWKSVerifier) VerifySignature(ctx context.Context, token string) ([]byte, error) {
	if v == nil || v.cache == nil {
		return nil, errors.New("jwks verifier is not configured")
	}
	return v.cache.verifyRS256Payload(ctx, v.url, token)
}
