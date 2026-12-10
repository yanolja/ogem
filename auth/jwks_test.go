package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func generateBackofficeTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

func rsaPublicToJWK(kid string, pub *rsa.PublicKey) map[string]string {
	return map[string]string{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func signTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, header map[string]any, payload map[string]any) string {
	t.Helper()
	hdrJSON, err := json.Marshal(header)
	require.NoError(t, err)
	payJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	hB64 := base64.RawURLEncoding.EncodeToString(hdrJSON)
	pB64 := base64.RawURLEncoding.EncodeToString(payJSON)
	signingInput := hB64 + "." + pB64

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	require.NoError(t, err)

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func validBackofficePayload(now time.Time) map[string]any {
	return map[string]any{
		"iss":             "https://auth.example.com",
		"aud":             "urn:nexthub:backoffice:svc-ogem",
		"sub":             "user_123",
		"jti":             "jti_abc_001",
		"scope":           "backoffice:access",
		"token_use":       "backoffice",
		"project_id":      "proj_42",
		"organization_id": "org_99",
		"project_roles":   []string{"project:admin", "project:viewer"},
		"org_roles":       []string{"org:member"},
		"platform_role":   "user",
		"iat":             now.Unix(),
		"exp":             now.Add(15 * time.Minute).Unix(),
	}
}

func TestNewBackofficeJWTVerifier_ValidationAndDefaults(t *testing.T) {
	_, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{ServiceID: "svc-1"})
	require.Error(t, err)

	_, err = NewBackofficeJWTVerifier(BackofficeVerifierConfig{Issuer: "https://auth.example.com"})
	require.Error(t, err)

	_, err = NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-1",
		JWKSURL:   "ftp://invalid.example.com/jwks.json",
	})
	require.Error(t, err)

	v, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com/",
		ServiceID: "svc-ogem",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://auth.example.com/.well-known/jwks.json", v.jwksURL)
	assert.Equal(t, "urn:nexthub:backoffice:svc-ogem", v.expectedAud)
	assert.Equal(t, defaultBackofficeClockSkew, v.clockSkew)
	assert.Equal(t, defaultBackofficeMaxTokenAge, v.maxTokenAge)
	assert.Equal(t, defaultBackofficeJWKSCacheTTL, v.cacheTTL)
}

func TestBackofficeJWTVerifier_VerifyValidAndClaims(t *testing.T) {
	priv := generateBackofficeTestRSAKey(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var fetchCount atomic.Int32
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{rsaPublicToJWK("kid-1", &priv.PublicKey)},
		})
	}))
	defer jwksSrv.Close()

	verifier, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-ogem",
		JWKSURL:   jwksSrv.URL,
		Now:       func() time.Time { return now },
	})
	require.NoError(t, err)

	t.Run("valid token with string audience", func(t *testing.T) {
		tok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1", "typ": "JWT"}, validBackofficePayload(now))
		claims, err := verifier.Verify(context.Background(), tok, "proj_42")
		require.NoError(t, err)
		require.NotNil(t, claims)
		assert.Equal(t, "user_123", claims.Subject)
		assert.Equal(t, "proj_42", claims.ProjectID)
		assert.Equal(t, "org_99", claims.OrganizationID)
		assert.Equal(t, []string{"project:admin", "project:viewer"}, claims.ProjectRoles)
		assert.Equal(t, []string{"org:member"}, claims.OrgRoles)
		assert.Equal(t, "user", claims.PlatformRole)
		assert.Equal(t, "jti_abc_001", claims.JTI)
		assert.Equal(t, now.Add(15*time.Minute), claims.ExpiresAt)
		assert.Equal(t, int32(1), fetchCount.Load())
	})

	t.Run("valid token with array audience uses cached JWKS", func(t *testing.T) {
		p := validBackofficePayload(now)
		p["aud"] = []string{"urn:nexthub:other", "urn:nexthub:backoffice:svc-ogem"}
		tok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, p)

		claims, err := verifier.Verify(context.Background(), tok, "proj_42")
		require.NoError(t, err)
		assert.Equal(t, "proj_42", claims.ProjectID)
		assert.Equal(t, int32(1), fetchCount.Load(), "should reuse cached JWKS")
	})

	t.Run("accepts token within clock skew", func(t *testing.T) {
		p := validBackofficePayload(now)
		// Expired 3s ago (within 5s default clock skew)
		p["iat"] = now.Add(-10 * time.Minute).Unix()
		p["exp"] = now.Add(-3 * time.Second).Unix()
		tok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, p)
		_, err := verifier.Verify(context.Background(), tok, "proj_42")
		require.NoError(t, err)
	})
}

func TestBackofficeJWTVerifier_RejectsInvalidTokensAndClaims(t *testing.T) {
	priv := generateBackofficeTestRSAKey(t)
	otherPriv := generateBackofficeTestRSAKey(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{rsaPublicToJWK("kid-1", &priv.PublicKey)},
		})
	}))
	defer jwksSrv.Close()

	verifier, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-ogem",
		JWKSURL:   jwksSrv.URL,
		Now:       func() time.Time { return now },
	})
	require.NoError(t, err)

	t.Run("rejects non-RS256 algorithms including none and HS256", func(t *testing.T) {
		for _, alg := range []string{"none", "HS256", "RS384", "RS512", "PS256", ""} {
			tok := signTestRS256JWT(t, priv, map[string]any{"alg": alg, "kid": "kid-1"}, validBackofficePayload(now))
			_, err := verifier.Verify(context.Background(), tok, "proj_42")
			assert.Error(t, err, "alg %q must be rejected", alg)
		}
	})

	t.Run("rejects missing kid, bad structure, bad signature, and wrong key", func(t *testing.T) {
		noKid := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256"}, validBackofficePayload(now))
		_, err := verifier.Verify(context.Background(), noKid, "proj_42")
		assert.Error(t, err)

		_, err = verifier.Verify(context.Background(), "not-a-jwt", "proj_42")
		assert.Error(t, err)

		wrongKeyTok := signTestRS256JWT(t, otherPriv, map[string]any{"alg": "RS256", "kid": "kid-1"}, validBackofficePayload(now))
		_, err = verifier.Verify(context.Background(), wrongKeyTok, "proj_42")
		assert.Error(t, err)

		// Tampered payload
		goodTok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, validBackofficePayload(now))
		tampered := goodTok[:len(goodTok)-2] + "AA"
		if tampered == goodTok {
			tampered = goodTok[:len(goodTok)-2] + "BB"
		}
		_, err = verifier.Verify(context.Background(), tampered, "proj_42")
		assert.Error(t, err)
	})

	claimCases := []struct {
		name              string
		expectedProjectID string
		mutate            func(p map[string]any)
	}{
		{
			name:              "empty expected project id",
			expectedProjectID: "",
			mutate:            func(p map[string]any) {},
		},
		{
			name:              "wrong issuer",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["iss"] = "https://evil.example.com" },
		},
		{
			name:              "wrong string aud",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["aud"] = "urn:nexthub:backoffice:other-svc" },
		},
		{
			name:              "wrong array aud",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["aud"] = []string{"urn:nexthub:backoffice:other-svc"} },
		},
		{
			name:              "wrong scope",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["scope"] = "openid profile" },
		},
		{
			name:              "wrong token_use",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["token_use"] = "access" },
		},
		{
			name:              "project_id mismatch",
			expectedProjectID: "proj_99",
			mutate:            func(p map[string]any) {},
		},
		{
			name:              "missing project_id",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { delete(p, "project_id") },
		},
		{
			name:              "missing sub",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["sub"] = "" },
		},
		{
			name:              "missing jti",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { delete(p, "jti") },
		},
		{
			name:              "empty project_roles",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { p["project_roles"] = []string{} },
		},
		{
			name:              "expired beyond clock skew",
			expectedProjectID: "proj_42",
			mutate: func(p map[string]any) {
				p["iat"] = now.Add(-15 * time.Minute).Unix()
				p["exp"] = now.Add(-10 * time.Second).Unix()
			},
		},
		{
			name:              "iat in future beyond clock skew",
			expectedProjectID: "proj_42",
			mutate: func(p map[string]any) {
				p["iat"] = now.Add(10 * time.Second).Unix()
				p["exp"] = now.Add(10 * time.Minute).Unix()
			},
		},
		{
			name:              "exp minus iat exceeds maxTokenAge",
			expectedProjectID: "proj_42",
			mutate: func(p map[string]any) {
				p["iat"] = now.Unix()
				p["exp"] = now.Add(20 * time.Minute).Unix()
			},
		},
		{
			name:              "missing exp",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { delete(p, "exp") },
		},
		{
			name:              "missing iat",
			expectedProjectID: "proj_42",
			mutate:            func(p map[string]any) { delete(p, "iat") },
		},
	}

	for _, tc := range claimCases {
		t.Run(tc.name, func(t *testing.T) {
			p := validBackofficePayload(now)
			tc.mutate(p)
			tok := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, p)
			_, err := verifier.Verify(context.Background(), tok, tc.expectedProjectID)
			assert.Error(t, err)
		})
	}
}

func TestBackofficeJWTVerifier_KeyRotationCooldownAndBounds(t *testing.T) {
	key1 := generateBackofficeTestRSAKey(t)
	key2 := generateBackofficeTestRSAKey(t)

	var (
		mu          sync.Mutex
		currentTime = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		activeKeys  = []any{rsaPublicToJWK("kid-1", &key1.PublicKey)}
		fetchCount  atomic.Int32
	)

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		mu.Lock()
		keysCopy := append([]any(nil), activeKeys...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keysCopy})
	}))
	defer jwksSrv.Close()

	verifier, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-ogem",
		JWKSURL:   jwksSrv.URL,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return currentTime
		},
	})
	require.NoError(t, err)

	// 1. Prime cache with kid-1.
	tok1 := signTestRS256JWT(t, key1, map[string]any{"alg": "RS256", "kid": "kid-1"}, validBackofficePayload(currentTime))
	_, err = verifier.Verify(context.Background(), tok1, "proj_42")
	require.NoError(t, err)
	assert.Equal(t, int32(1), fetchCount.Load())

	// 2. Rotate server JWKS to kid-2, but within 10s cooldown an unknown kid must NOT refetch.
	mu.Lock()
	activeKeys = []any{rsaPublicToJWK("kid-2", &key2.PublicKey)}
	currentTime = currentTime.Add(5 * time.Second)
	now5 := currentTime
	mu.Unlock()

	tok2 := signTestRS256JWT(t, key2, map[string]any{"alg": "RS256", "kid": "kid-2"}, validBackofficePayload(now5))
	_, err = verifier.Verify(context.Background(), tok2, "proj_42")
	require.Error(t, err)
	assert.Equal(t, int32(1), fetchCount.Load(), "must respect 10s cooldown before refetching unknown kid")

	// 3. Advance clock past 10s cooldown -> unknown kid triggers JWKS refresh and succeeds!
	mu.Lock()
	currentTime = currentTime.Add(6 * time.Second) // total 11s since fetch
	now11 := currentTime
	mu.Unlock()

	tok2Fresh := signTestRS256JWT(t, key2, map[string]any{"alg": "RS256", "kid": "kid-2"}, validBackofficePayload(now11))
	claims, err := verifier.Verify(context.Background(), tok2Fresh, "proj_42")
	require.NoError(t, err)
	assert.Equal(t, "proj_42", claims.ProjectID)
	assert.Equal(t, int32(2), fetchCount.Load())

	// 4. Concurrent verifications are race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, verifyErr := verifier.Verify(context.Background(), tok2Fresh, "proj_42")
			assert.NoError(t, verifyErr)
			if c != nil {
				assert.Equal(t, "proj_42", c.ProjectID)
			}
		}()
	}
	wg.Wait()

	// 5. Oversized JWKS payload (> 1 MiB) is rejected.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("a"), int(maxBackofficeJWKSBodyBytes)+10))
	}))
	defer bigSrv.Close()

	bigVerifier, err := NewBackofficeJWTVerifier(BackofficeVerifierConfig{
		Issuer:    "https://auth.example.com",
		ServiceID: "svc-ogem",
		JWKSURL:   bigSrv.URL,
		Now:       func() time.Time { return now11 },
	})
	require.NoError(t, err)
	_, err = bigVerifier.Verify(context.Background(), tok2Fresh, "proj_42")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
}
