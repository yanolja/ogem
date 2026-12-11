package security

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/yanolja/ogem/guardrails"
)

const (
	// DefaultKMSKeyEnvVar is the environment variable checked for LocalEnvelopeKMS master KEK material.
	DefaultKMSKeyEnvVar = "OGEM_KMS_KEY"
	// DefaultVaultTokenEnvVar is the environment variable checked for VaultTransitKMS authentication.
	DefaultVaultTokenEnvVar = "VAULT_TOKEN"
	// DefaultVaultTransitMount is the default HashiCorp Vault Transit secrets engine mount path.
	DefaultVaultTransitMount = "transit"

	kmsEnvelopePrefix         = "kms:v1:"
	kmsEnvelopeAAD            = "ogem-kms-envelope:v1"
	defaultKMSTimeout         = 5 * time.Second
	defaultKMSEnvelopeTimeout = 10 * time.Second
	maxKMSResponseBytes       = 1 << 20 // 1 MiB
)

// KMSProvider wraps and unwraps Data Encryption Keys (DEKs) using an external or local Key Management Service.
type KMSProvider interface {
	EncryptDEK(ctx context.Context, plaintext []byte) ([]byte, error)
	DecryptDEK(ctx context.Context, ciphertext []byte) ([]byte, error)
	KeyID() string
	Close() error
}

// NewKMSProvider constructs the configured KMSProvider implementation.
// Supported providers: "local" (or empty default), "vault", and HTTP KMS bridge adapters
// ("http", "aws", "gcp", "azure").
func NewKMSProvider(cfg *KMSConfig) (KMSProvider, error) {
	if cfg == nil {
		return nil, errors.New("security: KMS configuration is required")
	}

	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "local":
		return NewLocalEnvelopeKMS(cfg)
	case "vault":
		return NewVaultTransitKMS(cfg)
	case "http", "aws", "gcp", "azure":
		return NewHTTPKMS(cfg)
	default:
		return nil, fmt.Errorf("security: unsupported KMS provider %q", cfg.Provider)
	}
}

// LocalEnvelopeKMS implements KMSProvider using a local AES-256-GCM master Key Encryption Key (KEK).
// Key material is loaded strictly from cfg.Credentials["key"] or an environment variable (OGEM_KMS_KEY).
type LocalEnvelopeKMS struct {
	keyID string
	aead  cipher.AEAD
	aad   []byte
}

// NewLocalEnvelopeKMS initializes a local AES-256-GCM KEK wrapper.
func NewLocalEnvelopeKMS(cfg *KMSConfig) (*LocalEnvelopeKMS, error) {
	if cfg == nil {
		return nil, errors.New("security: KMS configuration is required")
	}

	rawKey := ""
	envVar := DefaultKMSKeyEnvVar
	if cfg.Credentials != nil {
		rawKey = strings.TrimSpace(cfg.Credentials["key"])
		if customEnv := strings.TrimSpace(cfg.Credentials["key_env_var"]); customEnv != "" {
			envVar = customEnv
		}
	}
	if rawKey == "" {
		rawKey = strings.TrimSpace(os.Getenv(envVar))
	}
	if rawKey == "" {
		return nil, fmt.Errorf("security: local KMS key not configured (set kms.credentials.key or env %s)", envVar)
	}

	keyBytes, err := decodeAES256Key(rawKey)
	if err != nil {
		return nil, fmt.Errorf("security: invalid local KMS master key: %w", err)
	}
	defer clear(keyBytes)

	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("security: init local KMS AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("security: init local KMS AES-GCM: %w", err)
	}

	keyID := strings.TrimSpace(cfg.KeyID)
	if keyID == "" {
		keyID = "local-default"
	}

	return &LocalEnvelopeKMS{
		keyID: keyID,
		aead:  aead,
		aad:   []byte("ogem-kms-dek:" + keyID),
	}, nil
}

// EncryptDEK wraps plaintext DEK bytes with the local AES-256-GCM master KEK.
func (k *LocalEnvelopeKMS) EncryptDEK(ctx context.Context, plaintext []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, errors.New("security: local KMS is not initialized")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(plaintext) == 0 {
		return nil, errors.New("security: DEK plaintext must not be empty")
	}

	nonce := make([]byte, k.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("security: generate KMS wrapping nonce: %w", err)
	}
	out := make([]byte, len(nonce), len(nonce)+len(plaintext)+k.aead.Overhead())
	copy(out, nonce)
	return k.aead.Seal(out, nonce, plaintext, k.aad), nil
}

// DecryptDEK unwraps ciphertext produced by EncryptDEK.
func (k *LocalEnvelopeKMS) DecryptDEK(ctx context.Context, ciphertext []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, errors.New("security: local KMS is not initialized")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	nonceSize := k.aead.NonceSize()
	if len(ciphertext) < nonceSize+k.aead.Overhead() {
		return nil, errors.New("security: wrapped DEK ciphertext is too short")
	}
	nonce := ciphertext[:nonceSize]
	sealed := ciphertext[nonceSize:]
	plaintext, err := k.aead.Open(nil, nonce, sealed, k.aad)
	if err != nil {
		return nil, fmt.Errorf("security: unwrap DEK failed: %w", err)
	}
	return plaintext, nil
}

// KeyID returns the logical key identifier.
func (k *LocalEnvelopeKMS) KeyID() string {
	if k == nil {
		return ""
	}
	return k.keyID
}

// Close releases resources held by LocalEnvelopeKMS idempotently.
func (k *LocalEnvelopeKMS) Close() error {
	return nil
}

// VaultTransitKMS implements KMSProvider against HashiCorp Vault's Transit secrets engine HTTP API.
type VaultTransitKMS struct {
	keyID      string
	encryptURL string
	decryptURL string
	token      string
	namespace  string
	client     *http.Client
	transport  *http.Transport
}

// NewVaultTransitKMS initializes a HashiCorp Vault Transit KMS provider with SSRF protection.
func NewVaultTransitKMS(cfg *KMSConfig) (*VaultTransitKMS, error) {
	if cfg == nil {
		return nil, errors.New("security: KMS configuration is required")
	}
	parsedURL, err := guardrails.ValidateWebhookURL(cfg.Endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("security: invalid Vault KMS endpoint: %w", err)
	}

	keyID := strings.TrimSpace(cfg.KeyID)
	if err := validateKMSPathSegment(keyID, false); err != nil {
		return nil, fmt.Errorf("security: invalid Vault KMS key_id: %w", err)
	}

	mount := strings.TrimSpace(cfg.Mount)
	if mount == "" && cfg.Credentials != nil {
		mount = strings.TrimSpace(cfg.Credentials["mount"])
	}
	if mount == "" {
		mount = DefaultVaultTransitMount
	}
	mount = strings.Trim(mount, "/")
	if err := validateKMSPathSegment(mount, true); err != nil {
		return nil, fmt.Errorf("security: invalid Vault transit mount: %w", err)
	}

	token := ""
	namespace := ""
	if cfg.Credentials != nil {
		token = strings.TrimSpace(cfg.Credentials["token"])
		namespace = strings.TrimSpace(cfg.Credentials["namespace"])
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv(DefaultVaultTokenEnvVar))
	}
	if token == "" {
		return nil, fmt.Errorf("security: Vault KMS token not configured (set kms.credentials.token or env %s)", DefaultVaultTokenEnvVar)
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("security: Vault KMS token contains invalid control characters")
	}
	if strings.ContainsAny(namespace, "\r\n") {
		return nil, errors.New("security: Vault KMS namespace contains invalid control characters")
	}

	basePath := strings.TrimRight(parsedURL.Path, "/")
	encryptURL := cloneURLWithPath(parsedURL, basePath+"/v1/"+mount+"/encrypt/"+keyID)
	decryptURL := cloneURLWithPath(parsedURL, basePath+"/v1/"+mount+"/decrypt/"+keyID)

	client, transport := newKMSHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	return &VaultTransitKMS{
		keyID:      keyID,
		encryptURL: encryptURL,
		decryptURL: decryptURL,
		token:      token,
		namespace:  namespace,
		client:     client,
		transport:  transport,
	}, nil
}

type vaultEncryptRequest struct {
	Plaintext string `json:"plaintext"`
}

type vaultEncryptResponse struct {
	Data struct {
		Ciphertext string `json:"ciphertext"`
	} `json:"data"`
	Errors []string `json:"errors,omitempty"`
}

type vaultDecryptRequest struct {
	Ciphertext string `json:"ciphertext"`
}

type vaultDecryptResponse struct {
	Data struct {
		Plaintext string `json:"plaintext"`
	} `json:"data"`
	Errors []string `json:"errors,omitempty"`
}

// EncryptDEK encrypts plaintext via Vault Transit POST /v1/<mount>/encrypt/<key_id>.
func (v *VaultTransitKMS) EncryptDEK(ctx context.Context, plaintext []byte) ([]byte, error) {
	if v == nil || v.client == nil {
		return nil, errors.New("security: Vault KMS is not initialized")
	}
	if len(plaintext) == 0 {
		return nil, errors.New("security: DEK plaintext must not be empty")
	}

	body, err := json.Marshal(vaultEncryptRequest{
		Plaintext: base64.StdEncoding.EncodeToString(plaintext),
	})
	if err != nil {
		return nil, fmt.Errorf("security: marshal Vault encrypt request: %w", err)
	}

	respBody, err := v.doVaultRequest(ctx, v.encryptURL, body)
	if err != nil {
		return nil, err
	}

	var parsed vaultEncryptResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("security: decode Vault encrypt response: %w", err)
	}
	if strings.TrimSpace(parsed.Data.Ciphertext) == "" {
		return nil, errors.New("security: Vault encrypt response missing ciphertext")
	}
	return []byte(parsed.Data.Ciphertext), nil
}

// DecryptDEK decrypts Vault Transit ciphertext via POST /v1/<mount>/decrypt/<key_id>.
func (v *VaultTransitKMS) DecryptDEK(ctx context.Context, ciphertext []byte) ([]byte, error) {
	if v == nil || v.client == nil {
		return nil, errors.New("security: Vault KMS is not initialized")
	}
	if len(ciphertext) == 0 {
		return nil, errors.New("security: wrapped DEK ciphertext must not be empty")
	}

	body, err := json.Marshal(vaultDecryptRequest{
		Ciphertext: string(ciphertext),
	})
	if err != nil {
		return nil, fmt.Errorf("security: marshal Vault decrypt request: %w", err)
	}

	respBody, err := v.doVaultRequest(ctx, v.decryptURL, body)
	if err != nil {
		return nil, err
	}

	var parsed vaultDecryptResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("security: decode Vault decrypt response: %w", err)
	}
	if strings.TrimSpace(parsed.Data.Plaintext) == "" {
		return nil, errors.New("security: Vault decrypt response missing plaintext")
	}
	plain, err := base64.StdEncoding.DecodeString(parsed.Data.Plaintext)
	if err != nil {
		return nil, fmt.Errorf("security: decode Vault plaintext base64: %w", err)
	}
	return plain, nil
}

func (v *VaultTransitKMS) doVaultRequest(ctx context.Context, endpoint string, body []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("security: create Vault KMS request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Vault-Token", v.token)
	if v.namespace != "" {
		req.Header.Set("X-Vault-Namespace", v.namespace)
	}

	// #nosec G704 -- Vault endpoint validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("security: Vault KMS request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedKMSBody(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("security: Vault KMS returned HTTP %d", resp.StatusCode)
	}
	return respBody, nil
}

// KeyID returns the configured Vault Transit key name.
func (v *VaultTransitKMS) KeyID() string {
	if v == nil {
		return ""
	}
	return v.keyID
}

// Close releases idle HTTP connections held by VaultTransitKMS.
func (v *VaultTransitKMS) Close() error {
	if v != nil && v.transport != nil {
		v.transport.CloseIdleConnections()
	}
	return nil
}

// HTTPKMS implements KMSProvider against an authenticated external KMS HTTP bridge endpoint
// (used for "http", "aws", "gcp", and "azure" KMS proxy integrations).
type HTTPKMS struct {
	provider   string
	keyID      string
	region     string
	encryptURL string
	decryptURL string
	headers    map[string]string
	client     *http.Client
	transport  *http.Transport
}

// NewHTTPKMS initializes an HTTP KMS bridge provider with SSRF protection and header authentication.
func NewHTTPKMS(cfg *KMSConfig) (*HTTPKMS, error) {
	if cfg == nil {
		return nil, errors.New("security: KMS configuration is required")
	}
	parsedURL, err := guardrails.ValidateWebhookURL(cfg.Endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("security: invalid HTTP KMS endpoint: %w", err)
	}
	keyID := strings.TrimSpace(cfg.KeyID)
	if keyID == "" {
		return nil, errors.New("security: HTTP KMS key_id is required")
	}

	headers := make(map[string]string)
	if cfg.Credentials != nil {
		if tok := strings.TrimSpace(cfg.Credentials["token"]); tok != "" {
			if strings.ContainsAny(tok, "\r\n") {
				return nil, errors.New("security: HTTP KMS token contains invalid control characters")
			}
			headers["Authorization"] = "Bearer " + tok
		} else if tok := strings.TrimSpace(cfg.Credentials["bearer_token"]); tok != "" {
			if strings.ContainsAny(tok, "\r\n") {
				return nil, errors.New("security: HTTP KMS bearer_token contains invalid control characters")
			}
			headers["Authorization"] = "Bearer " + tok
		}
		if apiKey := strings.TrimSpace(cfg.Credentials["api_key"]); apiKey != "" {
			if strings.ContainsAny(apiKey, "\r\n") {
				return nil, errors.New("security: HTTP KMS api_key contains invalid control characters")
			}
			headers["X-API-Key"] = apiKey
		}
		if hdrName := strings.TrimSpace(cfg.Credentials["auth_header"]); hdrName != "" {
			hdrVal := cfg.Credentials["auth_value"]
			if strings.ContainsAny(hdrName, "\r\n") || strings.ContainsAny(hdrVal, "\r\n") {
				return nil, errors.New("security: HTTP KMS custom auth header contains invalid control characters")
			}
			headers[hdrName] = hdrVal
		}
	}

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = "http"
	}

	basePath := strings.TrimRight(parsedURL.Path, "/")
	encryptURL := cloneURLWithPath(parsedURL, basePath+"/encrypt")
	decryptURL := cloneURLWithPath(parsedURL, basePath+"/decrypt")

	client, transport := newKMSHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	return &HTTPKMS{
		provider:   provider,
		keyID:      keyID,
		region:     strings.TrimSpace(cfg.Region),
		encryptURL: encryptURL,
		decryptURL: decryptURL,
		headers:    headers,
		client:     client,
		transport:  transport,
	}, nil
}

type httpKMSEncryptRequest struct {
	Provider  string `json:"provider"`
	KeyID     string `json:"key_id"`
	Region    string `json:"region,omitempty"`
	Plaintext string `json:"plaintext"`
}

type httpKMSEncryptResponse struct {
	Ciphertext     string `json:"ciphertext"`
	CiphertextBlob string `json:"ciphertext_blob"`
}

type httpKMSDecryptRequest struct {
	Provider   string `json:"provider"`
	KeyID      string `json:"key_id"`
	Region     string `json:"region,omitempty"`
	Ciphertext string `json:"ciphertext"`
}

type httpKMSDecryptResponse struct {
	Plaintext string `json:"plaintext"`
}

// EncryptDEK sends plaintext DEK bytes to POST <endpoint>/encrypt.
func (h *HTTPKMS) EncryptDEK(ctx context.Context, plaintext []byte) ([]byte, error) {
	if h == nil || h.client == nil {
		return nil, errors.New("security: HTTP KMS is not initialized")
	}
	if len(plaintext) == 0 {
		return nil, errors.New("security: DEK plaintext must not be empty")
	}

	body, err := json.Marshal(httpKMSEncryptRequest{
		Provider:  h.provider,
		KeyID:     h.keyID,
		Region:    h.region,
		Plaintext: base64.StdEncoding.EncodeToString(plaintext),
	})
	if err != nil {
		return nil, fmt.Errorf("security: marshal HTTP KMS encrypt request: %w", err)
	}

	respBody, err := h.doRequest(ctx, h.encryptURL, body)
	if err != nil {
		return nil, err
	}

	var parsed httpKMSEncryptResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("security: decode HTTP KMS encrypt response: %w", err)
	}
	encoded := strings.TrimSpace(parsed.Ciphertext)
	if encoded == "" {
		encoded = strings.TrimSpace(parsed.CiphertextBlob)
	}
	if encoded == "" {
		return nil, errors.New("security: HTTP KMS encrypt response missing ciphertext")
	}
	wrapped, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("security: decode HTTP KMS ciphertext base64: %w", err)
	}
	return wrapped, nil
}

// DecryptDEK sends wrapped DEK bytes to POST <endpoint>/decrypt.
func (h *HTTPKMS) DecryptDEK(ctx context.Context, ciphertext []byte) ([]byte, error) {
	if h == nil || h.client == nil {
		return nil, errors.New("security: HTTP KMS is not initialized")
	}
	if len(ciphertext) == 0 {
		return nil, errors.New("security: wrapped DEK ciphertext must not be empty")
	}

	body, err := json.Marshal(httpKMSDecryptRequest{
		Provider:   h.provider,
		KeyID:      h.keyID,
		Region:     h.region,
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	})
	if err != nil {
		return nil, fmt.Errorf("security: marshal HTTP KMS decrypt request: %w", err)
	}

	respBody, err := h.doRequest(ctx, h.decryptURL, body)
	if err != nil {
		return nil, err
	}

	var parsed httpKMSDecryptResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("security: decode HTTP KMS decrypt response: %w", err)
	}
	if strings.TrimSpace(parsed.Plaintext) == "" {
		return nil, errors.New("security: HTTP KMS decrypt response missing plaintext")
	}
	plain, err := base64.StdEncoding.DecodeString(parsed.Plaintext)
	if err != nil {
		return nil, fmt.Errorf("security: decode HTTP KMS plaintext base64: %w", err)
	}
	return plain, nil
}

func (h *HTTPKMS) doRequest(ctx context.Context, endpoint string, body []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("security: create HTTP KMS request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}

	// #nosec G704 -- KMS endpoint validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("security: HTTP KMS request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedKMSBody(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("security: HTTP KMS returned HTTP %d", resp.StatusCode)
	}
	return respBody, nil
}

// KeyID returns the configured external KMS key identifier.
func (h *HTTPKMS) KeyID() string {
	if h == nil {
		return ""
	}
	return h.keyID
}

// Close releases idle HTTP connections held by HTTPKMS.
func (h *HTTPKMS) Close() error {
	if h != nil && h.transport != nil {
		h.transport.CloseIdleConnections()
	}
	return nil
}

// EncryptWithKMS performs AES-256-GCM envelope encryption by generating a fresh random 32-byte DEK,
// encrypting plaintext with AES-256-GCM, wrapping the DEK via kms, and encoding the result as:
// kms:v1:<base64(wrappedDEK)>:<base64(nonce+ciphertext)>.
func EncryptWithKMS(ctx context.Context, kms KMSProvider, plaintext []byte) (string, error) {
	if kms == nil {
		return "", errors.New("security: KMS provider must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	dek := make([]byte, aes256KeyBytes)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return "", fmt.Errorf("security: generate envelope DEK: %w", err)
	}
	defer clear(dek)

	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", fmt.Errorf("security: init envelope AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("security: init envelope AES-GCM: %w", err)
	}

	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("security: generate envelope nonce: %w", err)
	}
	sealed := make([]byte, len(nonce), len(nonce)+len(plaintext)+aead.Overhead())
	copy(sealed, nonce)
	sealed = aead.Seal(sealed, nonce, plaintext, []byte(kmsEnvelopeAAD))

	wrappedDEK, err := kms.EncryptDEK(ctx, dek)
	if err != nil {
		return "", fmt.Errorf("security: wrap envelope DEK: %w", err)
	}
	if len(wrappedDEK) == 0 {
		return "", errors.New("security: KMS returned empty wrapped DEK")
	}

	return kmsEnvelopePrefix +
		base64.StdEncoding.EncodeToString(wrappedDEK) + ":" +
		base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptWithKMS unwraps the DEK from an envelope string produced by EncryptWithKMS
// and decrypts the AES-256-GCM payload.
func DecryptWithKMS(ctx context.Context, kms KMSProvider, envelope string) ([]byte, error) {
	if kms == nil {
		return nil, errors.New("security: KMS provider must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !strings.HasPrefix(envelope, kmsEnvelopePrefix) {
		return nil, errors.New("security: invalid KMS envelope prefix")
	}

	rest := strings.TrimPrefix(envelope, kmsEnvelopePrefix)
	wrappedB64, payloadB64, ok := strings.Cut(rest, ":")
	if !ok || wrappedB64 == "" || payloadB64 == "" || strings.Contains(payloadB64, ":") {
		return nil, errors.New("security: malformed KMS envelope structure")
	}

	wrappedDEK, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return nil, fmt.Errorf("security: decode wrapped DEK base64: %w", err)
	}
	payload, err := base64.StdEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, fmt.Errorf("security: decode envelope payload base64: %w", err)
	}

	dek, err := kms.DecryptDEK(ctx, wrappedDEK)
	if err != nil {
		return nil, fmt.Errorf("security: unwrap envelope DEK: %w", err)
	}
	defer clear(dek)

	if len(dek) != aes256KeyBytes {
		return nil, fmt.Errorf("security: unwrapped DEK has invalid length %d (expected %d)", len(dek), aes256KeyBytes)
	}

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("security: init envelope AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("security: init envelope AES-GCM: %w", err)
	}

	nonceSize := aead.NonceSize()
	if len(payload) < nonceSize+aead.Overhead() {
		return nil, errors.New("security: KMS envelope payload is too short")
	}
	nonce := payload[:nonceSize]
	ciphertext := payload[nonceSize:]

	plaintext, err := aead.Open(nil, nonce, ciphertext, []byte(kmsEnvelopeAAD))
	if err != nil {
		return nil, fmt.Errorf("security: decrypt KMS envelope payload failed: %w", err)
	}
	return plaintext, nil
}

// KMSEnvelopeCipher implements store.FieldCipher using KMS-backed AES-256-GCM
// envelope encryption ("kms:v1:..."), with optional fallback decryption for
// legacy local AES-256-GCM ("enc:v1:...") and plaintext rows.
type KMSEnvelopeCipher struct {
	kms      KMSProvider
	fallback *FieldEncryptor
	timeout  time.Duration
}

// NewKMSEnvelopeCipher creates a KMSEnvelopeCipher backed by kms and an optional
// fallback FieldEncryptor for decrypting existing "enc:v1:..." values.
func NewKMSEnvelopeCipher(kms KMSProvider, fallback *FieldEncryptor) *KMSEnvelopeCipher {
	return &KMSEnvelopeCipher{
		kms:      kms,
		fallback: fallback,
		timeout:  defaultKMSEnvelopeTimeout,
	}
}

// Encrypt encrypts plaintext into a "kms:v1:..." KMS envelope ciphertext string.
// Empty strings are returned unchanged.
func (c *KMSEnvelopeCipher) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if c == nil || c.kms == nil {
		return "", errors.New("security: KMS envelope cipher is not initialized")
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultKMSEnvelopeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return EncryptWithKMS(ctx, c.kms, []byte(plaintext))
}

// Decrypt decrypts "kms:v1:..." envelopes via KMS, falls back to the optional local
// FieldEncryptor for "enc:v1:..." values, and passes legacy plaintext values through unchanged.
func (c *KMSEnvelopeCipher) Decrypt(ciphertext string) (string, error) {
	if strings.HasPrefix(ciphertext, kmsEnvelopePrefix) {
		if c == nil || c.kms == nil {
			return "", errors.New("security: KMS envelope cipher is not initialized")
		}
		timeout := c.timeout
		if timeout <= 0 {
			timeout = defaultKMSEnvelopeTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		plain, err := DecryptWithKMS(ctx, c.kms, ciphertext)
		if err != nil {
			return "", err
		}
		return string(plain), nil
	}
	if strings.HasPrefix(ciphertext, encryptedFieldPrefix) {
		if c != nil && c.fallback != nil {
			return c.fallback.Decrypt(ciphertext)
		}
		return "", errors.New("security: encrypted field uses enc:v1 format but no fallback field encryptor is configured")
	}
	return ciphertext, nil
}

func newKMSHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = defaultKMSTimeout
	}
	transport := guardrails.SafeTransport(allowPrivate)
	transport.ResponseHeaderTimeout = timeout
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > guardrails.DefaultMaxRedirects {
				return fmt.Errorf("%w: too many redirects", guardrails.ErrBlockedURL)
			}
			if _, err := guardrails.ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			return nil
		},
	}
	return client, transport
}

func readBoundedKMSBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxKMSResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("security: read KMS response: %w", err)
	}
	if int64(len(body)) > maxKMSResponseBytes {
		return nil, errors.New("security: KMS response exceeded maximum allowed size")
	}
	return body, nil
}

func cloneURLWithPath(base *url.URL, path string) string {
	cloned := *base
	cloned.Path = path
	cloned.RawPath = ""
	cloned.RawQuery = ""
	cloned.Fragment = ""
	return cloned.String()
}

func validateKMSPathSegment(raw string, allowSlash bool) error {
	if raw == "" {
		return errors.New("value must not be empty")
	}
	if strings.Contains(raw, "..") {
		return errors.New("path traversal is not allowed")
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		isAllowedPunct := ch == '.' || ch == '_' || ch == '-' || (allowSlash && ch == '/')
		if !isAlpha && !isDigit && !isAllowedPunct {
			return fmt.Errorf("invalid character %q", ch)
		}
	}
	return nil
}
