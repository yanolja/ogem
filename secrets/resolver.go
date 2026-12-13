package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheTTL        = 5 * time.Minute
	defaultVirtualKeyPrefx = "ogem/virtual-keys/"
	secretURIPrefix        = "secret://"
	secretTemplateStart    = "${secret:"
)

type cacheEntry struct {
	value     string
	expiresAt time.Time
}

// CachedProvider wraps any Provider with a concurrency-safe in-memory TTL cache
// and automatic invalidation on SetSecret and DeleteSecret.
type CachedProvider struct {
	inner Provider
	ttl   time.Duration
	now   func() time.Time

	mu      sync.RWMutex
	entries map[string]cacheEntry
}

// NewCachedProvider creates a CachedProvider with ttl (defaults to 5m when <= 0).
func NewCachedProvider(inner Provider, ttl time.Duration) *CachedProvider {
	return NewCachedProviderWithClock(inner, ttl, time.Now)
}

// NewCachedProviderWithClock creates a CachedProvider with a custom clock function for testing.
func NewCachedProviderWithClock(inner Provider, ttl time.Duration, nowFn func() time.Time) *CachedProvider {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CachedProvider{
		inner:   inner,
		ttl:     ttl,
		now:     nowFn,
		entries: make(map[string]cacheEntry),
	}
}

// Name returns the underlying provider name.
func (c *CachedProvider) Name() string {
	if c == nil || c.inner == nil {
		return ""
	}
	return c.inner.Name()
}

// GetSecret returns a cached value if still valid, otherwise fetches from the inner Provider.
func (c *CachedProvider) GetSecret(ctx context.Context, name string) (string, error) {
	if c == nil || c.inner == nil {
		return "", errors.New("secrets: cached provider is not initialized")
	}
	key, err := validateSecretName(name)
	if err != nil {
		return "", err
	}

	now := c.now().UTC()
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.value, nil
	}

	val, err := c.inner.GetSecret(ctx, key)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	c.entries[key] = cacheEntry{
		value:     val,
		expiresAt: c.now().UTC().Add(c.ttl),
	}
	c.mu.Unlock()
	return val, nil
}

// SetSecret writes through to the inner Provider and invalidates any cached entry for name.
func (c *CachedProvider) SetSecret(ctx context.Context, name, value string) error {
	if c == nil || c.inner == nil {
		return errors.New("secrets: cached provider is not initialized")
	}
	key, err := validateSecretName(name)
	if err != nil {
		return err
	}
	if err := c.inner.SetSecret(ctx, key, value); err != nil {
		return err
	}
	c.Invalidate(key)
	return nil
}

// DeleteSecret deletes from the inner Provider and invalidates any cached entry for name.
func (c *CachedProvider) DeleteSecret(ctx context.Context, name string) error {
	if c == nil || c.inner == nil {
		return errors.New("secrets: cached provider is not initialized")
	}
	key, err := validateSecretName(name)
	if err != nil {
		return err
	}
	if err := c.inner.DeleteSecret(ctx, key); err != nil {
		return err
	}
	c.Invalidate(key)
	return nil
}

// Invalidate removes a single secret from the local cache.
func (c *CachedProvider) Invalidate(name string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, strings.TrimSpace(name))
	c.mu.Unlock()
}

// InvalidateAll clears all entries from the local cache.
func (c *CachedProvider) InvalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

// Close clears cached secret material and closes the inner Provider.
func (c *CachedProvider) Close() error {
	if c == nil {
		return nil
	}
	c.InvalidateAll()
	if c.inner != nil {
		return c.inner.Close()
	}
	return nil
}

// ResolveString resolves secret references in val using provider.
// Supported syntaxes:
//   - Full value reference: "secret://<name>"
//   - Embedded template reference(s): "${secret:<name>}"
//
// Plain values containing neither syntax are returned unchanged without invoking provider.
func ResolveString(ctx context.Context, provider Provider, val string) (string, error) {
	if strings.HasPrefix(val, secretURIPrefix) {
		if provider == nil {
			return "", errors.New("secrets: provider is required to resolve secret:// reference")
		}
		name := strings.TrimSpace(strings.TrimPrefix(val, secretURIPrefix))
		if name == "" {
			return "", errors.New("secrets: empty secret:// reference")
		}
		return provider.GetSecret(ctx, name)
	}

	if !strings.Contains(val, secretTemplateStart) {
		return val, nil
	}
	if provider == nil {
		return "", errors.New("secrets: provider is required to resolve ${secret:...} reference")
	}

	var out strings.Builder
	out.Grow(len(val))
	resolved := make(map[string]string)
	pos := 0

	for {
		idx := strings.Index(val[pos:], secretTemplateStart)
		if idx < 0 {
			out.WriteString(val[pos:])
			break
		}
		out.WriteString(val[pos : pos+idx])
		nameStart := pos + idx + len(secretTemplateStart)
		endRel := strings.IndexByte(val[nameStart:], '}')
		if endRel < 0 {
			return "", errors.New("secrets: unterminated ${secret:...} reference")
		}
		name := strings.TrimSpace(val[nameStart : nameStart+endRel])
		if name == "" {
			return "", errors.New("secrets: empty ${secret:} reference")
		}

		secretVal, ok := resolved[name]
		if !ok {
			var err error
			secretVal, err = provider.GetSecret(ctx, name)
			if err != nil {
				return "", fmt.Errorf("secrets: resolve %q: %w", name, err)
			}
			resolved[name] = secretVal
		}
		out.WriteString(secretVal)
		pos = nameStart + endRel + 1
	}

	return out.String(), nil
}

// VirtualKeyMirror mirrors virtual API key lifecycle mutations (StoreKey, RotateKey, DeleteKey)
// into an external secret manager under a configurable prefix while honoring read-only mode.
type VirtualKeyMirror struct {
	provider Provider
	prefix   string
	readOnly bool
}

// NewVirtualKeyMirror creates a VirtualKeyMirror backed by provider.
// When prefix is empty, defaults to "ogem/virtual-keys/".
func NewVirtualKeyMirror(provider Provider, prefix string, readOnly bool) *VirtualKeyMirror {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = defaultVirtualKeyPrefx
	}
	if !strings.HasSuffix(p, "/") && !strings.HasSuffix(p, "-") && !strings.HasSuffix(p, ":") {
		p += "/"
	}
	return &VirtualKeyMirror{
		provider: provider,
		prefix:   p,
		readOnly: readOnly,
	}
}

// SecretName returns the full backend secret identifier for keyID.
func (m *VirtualKeyMirror) SecretName(keyID string) string {
	return m.prefix + strings.TrimSpace(keyID)
}

// GetKey reads the mirrored raw API key for keyID from the secret manager.
func (m *VirtualKeyMirror) GetKey(ctx context.Context, keyID string) (string, error) {
	if m == nil || m.provider == nil {
		return "", errors.New("secrets: virtual key mirror provider is not initialized")
	}
	cleanID, err := validateSecretName(keyID)
	if err != nil {
		return "", err
	}
	return m.provider.GetSecret(ctx, m.SecretName(cleanID))
}

// StoreKey writes a newly created virtual API key into the external secret manager.
func (m *VirtualKeyMirror) StoreKey(ctx context.Context, keyID, rawKey string) error {
	if m == nil || m.provider == nil {
		return errors.New("secrets: virtual key mirror provider is not initialized")
	}
	if m.readOnly {
		return ErrReadOnly
	}
	cleanID, err := validateSecretName(keyID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(rawKey) == "" {
		return errors.New("secrets: raw key value is required")
	}
	return m.provider.SetSecret(ctx, m.SecretName(cleanID), rawKey)
}

// RotateKey overwrites the mirrored secret for keyID with newRawKey.
func (m *VirtualKeyMirror) RotateKey(ctx context.Context, keyID, newRawKey string) error {
	if m == nil || m.provider == nil {
		return errors.New("secrets: virtual key mirror provider is not initialized")
	}
	if m.readOnly {
		return ErrReadOnly
	}
	cleanID, err := validateSecretName(keyID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(newRawKey) == "" {
		return errors.New("secrets: rotated key value is required")
	}
	return m.provider.SetSecret(ctx, m.SecretName(cleanID), newRawKey)
}

// DeleteKey removes the mirrored secret for keyID from the external secret manager.
func (m *VirtualKeyMirror) DeleteKey(ctx context.Context, keyID string) error {
	if m == nil || m.provider == nil {
		return errors.New("secrets: virtual key mirror provider is not initialized")
	}
	if m.readOnly {
		return ErrReadOnly
	}
	cleanID, err := validateSecretName(keyID)
	if err != nil {
		return err
	}
	return m.provider.DeleteSecret(ctx, m.SecretName(cleanID))
}
