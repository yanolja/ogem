package auth

import (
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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func generateJWKSTestRSAKey(t *testing.T) *rsa.PrivateKey {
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

func TestJWKSVerifier_ChecksSignatureAndKeyID(t *testing.T) {
	priv := generateJWKSTestRSAKey(t)
	other := generateJWKSTestRSAKey(t)
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{rsaPublicToJWK("kid-1", &priv.PublicKey)}})
	}))
	defer srv.Close()

	_, err := NewJWKSVerifier(" ", nil)
	require.Error(t, err)

	v, err := NewJWKSVerifier(srv.URL, srv.Client())
	require.NoError(t, err)
	payload := map[string]any{"iss": "https://issuer.example.com", "sub": "user-1"}

	good := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, payload)
	body, err := v.VerifySignature(context.Background(), good)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, "user-1", got["sub"])

	forged := signTestRS256JWT(t, other, map[string]any{"alg": "RS256", "kid": "kid-1"}, payload)
	_, err = v.VerifySignature(context.Background(), forged)
	assert.Error(t, err)

	unknown := signTestRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-unknown"}, payload)
	_, err = v.VerifySignature(context.Background(), unknown)
	assert.Error(t, err)

	none := signTestRS256JWT(t, priv, map[string]any{"alg": "none", "kid": "kid-1"}, payload)
	_, err = v.VerifySignature(context.Background(), none)
	assert.Error(t, err)

	var nilVerifier *JWKSVerifier
	_, err = nilVerifier.VerifySignature(context.Background(), good)
	assert.Error(t, err)
}
