package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// DefaultEncryptionKeyEnvVar is the environment variable checked when EncryptionConfig.Key is empty.
	DefaultEncryptionKeyEnvVar = "OGEM_ENCRYPTION_KEY"
	encryptedFieldPrefix       = "enc:v1:"
	aes256KeyBytes             = 32
)

// FieldEncryptor provides authenticated AES-256-GCM field encryption with random 96-bit nonces.
type FieldEncryptor struct {
	aead cipher.AEAD
}

// NewFieldEncryptor initializes an AES-256-GCM FieldEncryptor from cfg.
// Key material is loaded strictly from cfg.Key or the configured environment variable (zero hardcoded keys).
func NewFieldEncryptor(cfg *EncryptionConfig) (*FieldEncryptor, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, errors.New("security: encryption is not enabled")
	}

	alg := strings.ToUpper(strings.TrimSpace(cfg.Algorithm))
	if alg != "" && alg != "AES-256-GCM" {
		return nil, fmt.Errorf("security: unsupported encryption algorithm %q (expected AES-256-GCM)", cfg.Algorithm)
	}

	rawKey := strings.TrimSpace(cfg.Key)
	if rawKey == "" {
		envVar := strings.TrimSpace(cfg.KeyEnvVar)
		if envVar == "" {
			envVar = DefaultEncryptionKeyEnvVar
		}
		rawKey = strings.TrimSpace(os.Getenv(envVar))
		if rawKey == "" {
			return nil, fmt.Errorf("security: encryption enabled but key not configured (set encryption.key or env %s)", envVar)
		}
	}

	keyBytes, err := decodeAES256Key(rawKey)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("security: init AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("security: init AES-GCM: %w", err)
	}

	return &FieldEncryptor{aead: aead}, nil
}

func decodeAES256Key(encoded string) ([]byte, error) {
	// 1. Hex-encoded 32 bytes (64 hex chars).
	if len(encoded) == aes256KeyBytes*2 {
		if decoded, err := hex.DecodeString(encoded); err == nil && len(decoded) == aes256KeyBytes {
			return decoded, nil
		}
	}
	// 2. Standard / URL / Raw base64 encodings.
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(encoded); err == nil && len(decoded) == aes256KeyBytes {
			return decoded, nil
		}
	}
	return nil, fmt.Errorf("security: encryption key must decode to exactly %d bytes (base64 or 64-char hex)", aes256KeyBytes)
}

// EncryptBytes encrypts plaintext with optional associated data (aad) using a fresh crypto/rand nonce.
// Output format is nonce || ciphertext+tag.
func (e *FieldEncryptor) EncryptBytes(plaintext, aad []byte) ([]byte, error) {
	if e == nil || e.aead == nil {
		return nil, errors.New("security: field encryptor is not initialized")
	}
	nonce := make([]byte, e.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("security: generate encryption nonce: %w", err)
	}
	out := make([]byte, len(nonce), len(nonce)+len(plaintext)+e.aead.Overhead())
	copy(out, nonce)
	return e.aead.Seal(out, nonce, plaintext, aad), nil
}

// DecryptBytes authenticates and decrypts bytes produced by EncryptBytes.
func (e *FieldEncryptor) DecryptBytes(ciphertext, aad []byte) ([]byte, error) {
	if e == nil || e.aead == nil {
		return nil, errors.New("security: field encryptor is not initialized")
	}
	nonceSize := e.aead.NonceSize()
	if len(ciphertext) < nonceSize+e.aead.Overhead() {
		return nil, errors.New("security: ciphertext is too short")
	}
	nonce := ciphertext[:nonceSize]
	sealed := ciphertext[nonceSize:]
	plaintext, err := e.aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, fmt.Errorf("security: decrypt field failed: %w", err)
	}
	return plaintext, nil
}

// EncryptString encrypts plaintext into a versioned base64 string prefixed with "enc:v1:".
func (e *FieldEncryptor) EncryptString(plaintext string) (string, error) {
	raw, err := e.EncryptBytes([]byte(plaintext), nil)
	if err != nil {
		return "", err
	}
	return encryptedFieldPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

// DecryptString decrypts a versioned "enc:v1:..." string produced by EncryptString.
func (e *FieldEncryptor) DecryptString(ciphertext string) (string, error) {
	if !strings.HasPrefix(ciphertext, encryptedFieldPrefix) {
		return "", errors.New("security: invalid encrypted field prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, encryptedFieldPrefix))
	if err != nil {
		return "", fmt.Errorf("security: decode encrypted field base64: %w", err)
	}
	plain, err := e.DecryptBytes(raw, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Encrypt satisfies store.FieldCipher by encrypting plaintext into an "enc:v1:..." ciphertext string.
func (e *FieldEncryptor) Encrypt(plaintext string) (string, error) {
	return e.EncryptString(plaintext)
}

// Decrypt satisfies store.FieldCipher by decrypting an "enc:v1:..." ciphertext string.
func (e *FieldEncryptor) Decrypt(ciphertext string) (string, error) {
	return e.DecryptString(ciphertext)
}
