package auth

import (
	"crypto/subtle"
	"strings"
)

// Secret wraps a sensitive credential so callers cannot accidentally compare it
// with non-constant-time == or leak it into logs/JSON/YAML.
//
// Zero value is unset and fails closed: Matches always returns false when unset.
type Secret struct {
	raw []byte
}

// NewSecret constructs a Secret from a raw string. An empty string yields an unset Secret.
func NewSecret(raw string) Secret {
	if raw == "" {
		return Secret{}
	}
	b := make([]byte, len(raw))
	copy(b, raw)
	return Secret{raw: b}
}

// IsSet reports whether the secret contains a non-empty value (2-state output).
func (s Secret) IsSet() bool {
	return len(s.raw) > 0
}

// Matches compares candidate against the secret in constant time (2-state output).
// Always returns false when the secret is unset (fail-closed).
func (s Secret) Matches(candidate string) bool {
	if len(s.raw) == 0 || len(candidate) != len(s.raw) {
		return false
	}
	var diff byte
	for i := 0; i < len(s.raw); i++ {
		diff |= s.raw[i] ^ candidate[i]
	}
	return subtle.ConstantTimeByteEq(diff, 0) == 1
}

// String never reveals the underlying secret.
func (s Secret) String() string {
	if len(s.raw) == 0 {
		return ""
	}
	return "[REDACTED]"
}

// GoString never reveals the underlying secret.
func (s Secret) GoString() string {
	return s.String()
}

// MarshalText prevents accidental serialization of secrets in logs or structured output.
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

// MaskKey returns a display-safe redacted representation of a virtual API key.
// Full key material should only be returned once at creation time.
func MaskKey(raw string) string {
	if raw == "" {
		return ""
	}
	if len(raw) <= 8 {
		return "****"
	}
	prefix := ""
	rest := raw
	if idx := strings.IndexByte(raw, '-'); idx > 0 && idx < 8 && len(raw)-idx-1 > 4 {
		prefix = raw[:idx+1]
		rest = raw[idx+1:]
	}
	return prefix + "****" + rest[len(rest)-4:]
}
