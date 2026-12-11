package security

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func randomTestAES256Key(t *testing.T) (raw []byte, b64, hexStr string) {
	t.Helper()
	raw = make([]byte, 32)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return raw, base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(raw)
}

func TestLocalEnvelopeKMS_AndEnvelopeRoundTrip(t *testing.T) {
	ctx := context.Background()
	_, b64Key, hexKey := randomTestAES256Key(t)
	_, otherB64Key, _ := randomTestAES256Key(t)

	// Fails closed when key is missing.
	t.Setenv(DefaultKMSKeyEnvVar, "")
	_, err := NewKMSProvider(&KMSConfig{Provider: "local", KeyID: "kek-1"})
	require.Error(t, err)

	// Credentials["key"] (base64) works and supports default empty provider.
	kms, err := NewKMSProvider(&KMSConfig{
		Provider:    "",
		KeyID:       "kek-prod",
		Credentials: map[string]string{"key": b64Key},
	})
	require.NoError(t, err)
	defer func() { _ = kms.Close() }()
	assert.Equal(t, "kek-prod", kms.KeyID())

	// Envelope encryption uses fresh DEK + nonce on every call.
	secret := []byte("super-sensitive-tenant-payload-2026")
	env1, err := EncryptWithKMS(ctx, kms, secret)
	require.NoError(t, err)
	env2, err := EncryptWithKMS(ctx, kms, secret)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(env1, "kms:v1:"))
	assert.NotEqual(t, env1, env2)

	plain1, err := DecryptWithKMS(ctx, kms, env1)
	require.NoError(t, err)
	assert.Equal(t, secret, plain1)

	plain2, err := DecryptWithKMS(ctx, kms, env2)
	require.NoError(t, err)
	assert.Equal(t, secret, plain2)

	// Tampered envelope payload rejected.
	parts := strings.Split(env1, ":")
	require.Len(t, parts, 4)
	tampered := parts[0] + ":" + parts[1] + ":" + parts[2] + ":" + parts[3][:len(parts[3])-2] + "AA"
	_, err = DecryptWithKMS(ctx, kms, tampered)
	require.Error(t, err)

	// Wrong KEK cannot unwrap.
	otherKMS, err := NewLocalEnvelopeKMS(&KMSConfig{
		Provider:    "local",
		KeyID:       "kek-prod",
		Credentials: map[string]string{"key": otherB64Key},
	})
	require.NoError(t, err)
	defer func() { _ = otherKMS.Close() }()
	_, err = DecryptWithKMS(ctx, otherKMS, env1)
	require.Error(t, err)

	// Wrong KeyID AAD fails unwrap even with same KEK.
	diffIDKMS, err := NewLocalEnvelopeKMS(&KMSConfig{
		Provider:    "local",
		KeyID:       "kek-other-id",
		Credentials: map[string]string{"key": b64Key},
	})
	require.NoError(t, err)
	defer func() { _ = diffIDKMS.Close() }()
	_, err = DecryptWithKMS(ctx, diffIDKMS, env1)
	require.Error(t, err)

	// Env var OGEM_KMS_KEY (hex format) works.
	t.Setenv(DefaultKMSKeyEnvVar, hexKey)
	envKMS, err := NewKMSProvider(&KMSConfig{Provider: "local"})
	require.NoError(t, err)
	defer func() { _ = envKMS.Close() }()
	assert.Equal(t, "local-default", envKMS.KeyID())
	env3, err := EncryptWithKMS(ctx, envKMS, []byte("from-env"))
	require.NoError(t, err)
	pt3, err := DecryptWithKMS(ctx, envKMS, env3)
	require.NoError(t, err)
	assert.Equal(t, []byte("from-env"), pt3)
}

func TestVaultTransitKMS_EncryptDecryptAndSSRF(t *testing.T) {
	ctx := context.Background()
	_, b64Key, _ := randomTestAES256Key(t)
	localKEK, err := NewLocalEnvelopeKMS(&KMSConfig{
		Provider:    "local",
		KeyID:       "vault-sim",
		Credentials: map[string]string{"key": b64Key},
	})
	require.NoError(t, err)

	vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "hvs.test-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Vault-Namespace") != "prod/ai" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/v1/custom-transit/encrypt/ogem-master":
			var req vaultEncryptRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			pt, decErr := base64.StdEncoding.DecodeString(req.Plaintext)
			require.NoError(t, decErr)
			wrapped, encErr := localKEK.EncryptDEK(r.Context(), pt)
			require.NoError(t, encErr)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"ciphertext": "vault:v1:" + base64.StdEncoding.EncodeToString(wrapped),
				},
			})
		case "/v1/custom-transit/decrypt/ogem-master":
			var req vaultDecryptRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.True(t, strings.HasPrefix(req.Ciphertext, "vault:v1:"))
			rawWrapped, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Ciphertext, "vault:v1:"))
			require.NoError(t, decErr)
			pt, decErr := localKEK.DecryptDEK(r.Context(), rawWrapped)
			require.NoError(t, decErr)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"plaintext": base64.StdEncoding.EncodeToString(pt),
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer vaultSrv.Close()

	// SSRF blocked when AllowPrivateNetworks is false.
	_, err = NewKMSProvider(&KMSConfig{
		Provider: "vault",
		Endpoint: vaultSrv.URL,
		KeyID:    "ogem-master",
		// #nosec G101 -- synthetic test Vault token fixture
		Credentials:          map[string]string{"token": "hvs.test-token"},
		AllowPrivateNetworks: false,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SSRF")

	// Missing token fails closed.
	t.Setenv(DefaultVaultTokenEnvVar, "")
	_, err = NewKMSProvider(&KMSConfig{
		Provider:             "vault",
		Endpoint:             vaultSrv.URL,
		KeyID:                "ogem-master",
		AllowPrivateNetworks: true,
	})
	require.Error(t, err)

	// Env VAULT_TOKEN + custom mount + namespace full envelope encryption round-trip.
	t.Setenv(DefaultVaultTokenEnvVar, "hvs.test-token")
	vaultKMS, err := NewKMSProvider(&KMSConfig{
		Provider:             "vault",
		Endpoint:             vaultSrv.URL,
		Mount:                "custom-transit",
		KeyID:                "ogem-master",
		Credentials:          map[string]string{"namespace": "prod/ai"},
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = vaultKMS.Close() }()
	assert.Equal(t, "ogem-master", vaultKMS.KeyID())

	env, err := EncryptWithKMS(ctx, vaultKMS, []byte("vault-protected-secret"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(env, "kms:v1:"))

	plain, err := DecryptWithKMS(ctx, vaultKMS, env)
	require.NoError(t, err)
	assert.Equal(t, []byte("vault-protected-secret"), plain)
}

func TestHTTPKMS_BridgeProvidersAndSecurityManagerWiring(t *testing.T) {
	ctx := context.Background()
	_, b64Key, _ := randomTestAES256Key(t)
	localKEK, err := NewLocalEnvelopeKMS(&KMSConfig{
		Provider:    "local",
		KeyID:       "bridge-sim",
		Credentials: map[string]string{"key": b64Key},
	})
	require.NoError(t, err)

	kmsProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer kms-proxy-tok" || r.Header.Get("X-API-Key") != "proxy-api-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/kms/encrypt":
			var req httpKMSEncryptRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "aws", req.Provider)
			assert.Equal(t, "arn:aws:kms:us-east-1:123:key/abc", req.KeyID)
			assert.Equal(t, "us-east-1", req.Region)
			pt, decErr := base64.StdEncoding.DecodeString(req.Plaintext)
			require.NoError(t, decErr)
			wrapped, encErr := localKEK.EncryptDEK(r.Context(), pt)
			require.NoError(t, encErr)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ciphertext": base64.StdEncoding.EncodeToString(wrapped),
			})
		case "/kms/decrypt":
			var req httpKMSDecryptRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			raw, decErr := base64.StdEncoding.DecodeString(req.Ciphertext)
			require.NoError(t, decErr)
			pt, decErr := localKEK.DecryptDEK(r.Context(), raw)
			require.NoError(t, decErr)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"plaintext": base64.StdEncoding.EncodeToString(pt),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kmsProxy.Close()

	// Wire through SecurityManager (KMS-only encryption without static local key).
	t.Setenv(DefaultEncryptionKeyEnvVar, "")
	mgr, err := NewSecurityManager(&SecurityConfig{
		Enabled: true,
		Encryption: &EncryptionConfig{
			Enabled: true,
			KMS: &KMSConfig{
				Provider: "aws",
				Endpoint: kmsProxy.URL + "/kms",
				KeyID:    "arn:aws:kms:us-east-1:123:key/abc",
				Region:   "us-east-1",
				// #nosec G101 -- synthetic test KMS credentials fixture
				Credentials: map[string]string{
					"token":   "kms-proxy-tok",
					"api_key": "proxy-api-key",
				},
				AllowPrivateNetworks: true,
			},
		},
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	require.NotNil(t, mgr.KMSProvider())
	assert.Equal(t, "arn:aws:kms:us-east-1:123:key/abc", mgr.KMSProvider().KeyID())

	env, err := EncryptWithKMS(ctx, mgr.KMSProvider(), []byte("aws-bridge-secret"))
	require.NoError(t, err)
	out, err := DecryptWithKMS(ctx, mgr.KMSProvider(), env)
	require.NoError(t, err)
	assert.Equal(t, []byte("aws-bridge-secret"), out)

	// Unsupported provider fails closed.
	_, err = NewKMSProvider(&KMSConfig{Provider: "unknown-kms"})
	require.Error(t, err)
}

func TestKMSEnvelopeCipher_RoundTripFallbackAndPlaintext(t *testing.T) {
	_, kmsB64, _ := randomTestAES256Key(t)
	_, localB64, _ := randomTestAES256Key(t)

	kms, err := NewLocalEnvelopeKMS(&KMSConfig{
		Provider:    "local",
		KeyID:       "kek-cipher-test",
		Credentials: map[string]string{"key": kmsB64},
	})
	require.NoError(t, err)
	defer func() { _ = kms.Close() }()

	fallbackEnc, err := NewFieldEncryptor(&EncryptionConfig{
		Enabled:   true,
		Algorithm: "AES-256-GCM",
		Key:       localB64,
	})
	require.NoError(t, err)

	cipherWithFallback := NewKMSEnvelopeCipher(kms, fallbackEnc)

	// Empty plaintext returns empty without calling KMS.
	emptyEnc, err := cipherWithFallback.Encrypt("")
	require.NoError(t, err)
	assert.Empty(t, emptyEnc)
	emptyDec, err := cipherWithFallback.Decrypt("")
	require.NoError(t, err)
	assert.Empty(t, emptyDec)

	// Round-trip KMS envelope encryption ("kms:v1:...").
	// #nosec G101 -- synthetic test fixture
	const secret = "sk-ogem-kms-envelope-secret-2026"
	ct1, err := cipherWithFallback.Encrypt(secret)
	require.NoError(t, err)
	ct2, err := cipherWithFallback.Encrypt(secret)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ct1, "kms:v1:"))
	assert.NotEqual(t, ct1, ct2)
	assert.NotContains(t, ct1, secret)

	pt1, err := cipherWithFallback.Decrypt(ct1)
	require.NoError(t, err)
	assert.Equal(t, secret, pt1)

	pt2, err := cipherWithFallback.Decrypt(ct2)
	require.NoError(t, err)
	assert.Equal(t, secret, pt2)

	// Legacy "enc:v1:" ciphertext decrypts transparently via fallback FieldEncryptor.
	legacyEnc, err := fallbackEnc.Encrypt("legacy-local-aes-secret")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(legacyEnc, "enc:v1:"))

	legacyDec, err := cipherWithFallback.Decrypt(legacyEnc)
	require.NoError(t, err)
	assert.Equal(t, "legacy-local-aes-secret", legacyDec)

	// Legacy plaintext row passes through unchanged.
	plainPass, err := cipherWithFallback.Decrypt(`{"legacy":"plaintext"}`)
	require.NoError(t, err)
	assert.Equal(t, `{"legacy":"plaintext"}`, plainPass)

	// Without fallback FieldEncryptor, "enc:v1:" fails closed with an explicit error.
	cipherNoFallback := NewKMSEnvelopeCipher(kms, nil)
	_, err = cipherNoFallback.Decrypt(legacyEnc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fallback")

	// Still decrypts "kms:v1:" and passes plaintext through when fallback is nil.
	ptNoFB, err := cipherNoFallback.Decrypt(ct1)
	require.NoError(t, err)
	assert.Equal(t, secret, ptNoFB)
	plainNoFB, err := cipherNoFallback.Decrypt("legacy-raw")
	require.NoError(t, err)
	assert.Equal(t, "legacy-raw", plainNoFB)

	// Nil receiver / nil KMS fails closed on non-empty encrypt and kms:v1 decrypt.
	var nilCipher *KMSEnvelopeCipher
	_, err = nilCipher.Encrypt("secret")
	require.Error(t, err)
	_, err = nilCipher.Decrypt(ct1)
	require.Error(t, err)
}
