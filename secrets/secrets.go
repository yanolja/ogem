// Package secrets provides SSRF-hardened clients for external and cloud secret managers
// (HashiCorp Vault, AWS Secrets Manager, GCP Secret Manager, Azure Key Vault, and CyberArk Conjur),
// along with TTL caching, secret reference resolution, and virtual API key mirroring.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultSecretHTTPTimeout = 10 * time.Second
	maxSecretResponseBytes   = 2 << 20 // 2 MiB
)

var (
	// ErrSecretNotFound is returned when the requested secret does not exist in the backend.
	ErrSecretNotFound = errors.New("secrets: secret not found")

	// ErrReadOnly is returned when attempting to write or delete a secret in read-only mode.
	ErrReadOnly = errors.New("secrets: provider is read-only")
)

// Provider is the unified interface implemented by all cloud and external secret managers.
type Provider interface {
	Name() string
	GetSecret(ctx context.Context, name string) (string, error)
	SetSecret(ctx context.Context, name, value string) error
	DeleteSecret(ctx context.Context, name string) error
	Close() error
}

// Config configures a secret manager Provider created via NewProvider.
type Config struct {
	Provider             string        `yaml:"provider" json:"provider"`
	ReadOnly             bool          `yaml:"read_only,omitempty" json:"read_only,omitempty"`
	StoreVirtualKeys     bool          `yaml:"store_virtual_keys,omitempty" json:"store_virtual_keys,omitempty"`
	CacheTTL             time.Duration `yaml:"cache_ttl,omitempty" json:"cache_ttl,omitempty"`
	Timeout              time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Prefix               string        `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	KeyPrefix            string        `yaml:"key_prefix,omitempty" json:"key_prefix,omitempty"`

	Vault  VaultConfig  `yaml:"vault,omitempty" json:"vault,omitempty"`
	AWS    AWSConfig    `yaml:"aws,omitempty" json:"aws,omitempty"`
	GCP    GCPConfig    `yaml:"gcp,omitempty" json:"gcp,omitempty"`
	Azure  AzureConfig  `yaml:"azure,omitempty" json:"azure,omitempty"`
	Conjur ConjurConfig `yaml:"conjur,omitempty" json:"conjur,omitempty"`
}

// EffectivePrefix returns Prefix when set, falling back to KeyPrefix.
func (c Config) EffectivePrefix() string {
	if p := strings.TrimSpace(c.Prefix); p != "" {
		return p
	}
	return strings.TrimSpace(c.KeyPrefix)
}

// NewProvider instantiates the configured secret manager Provider, optionally wrapping it
// with read-only enforcement and TTL caching.
func NewProvider(ctx context.Context, cfg Config) (Provider, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		base Provider
		err  error
	)

	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "vault", "hashicorp", "hashicorp_vault", "hashicorp-vault":
		vcfg := cfg.Vault
		if vcfg.Timeout <= 0 {
			vcfg.Timeout = cfg.Timeout
		}
		if cfg.AllowPrivateNetworks {
			vcfg.AllowPrivateNetworks = true
		}
		base, err = NewVaultProvider(ctx, vcfg)

	case "aws", "aws_secrets_manager", "aws-secrets-manager", "secretsmanager":
		acfg := cfg.AWS
		if acfg.Timeout <= 0 {
			acfg.Timeout = cfg.Timeout
		}
		if cfg.AllowPrivateNetworks {
			acfg.AllowPrivateNetworks = true
		}
		base, err = NewAWSProvider(ctx, acfg)

	case "gcp", "gcp_secret_manager", "gcp-secret-manager", "google":
		gcfg := cfg.GCP
		if gcfg.Timeout <= 0 {
			gcfg.Timeout = cfg.Timeout
		}
		if cfg.AllowPrivateNetworks {
			gcfg.AllowPrivateNetworks = true
		}
		base, err = NewGCPProvider(ctx, gcfg)

	case "azure", "azure_key_vault", "azure-key-vault", "keyvault":
		azcfg := cfg.Azure
		if azcfg.Timeout <= 0 {
			azcfg.Timeout = cfg.Timeout
		}
		if cfg.AllowPrivateNetworks {
			azcfg.AllowPrivateNetworks = true
		}
		base, err = NewAzureProvider(ctx, azcfg)

	case "conjur", "cyberark", "cyberark_conjur", "cyberark-conjur":
		ccfg := cfg.Conjur
		if ccfg.Timeout <= 0 {
			ccfg.Timeout = cfg.Timeout
		}
		if cfg.AllowPrivateNetworks {
			ccfg.AllowPrivateNetworks = true
		}
		base, err = NewConjurProvider(ctx, ccfg)

	default:
		return nil, fmt.Errorf("secrets: unsupported provider %q", cfg.Provider)
	}

	if err != nil {
		return nil, err
	}

	out := base
	if cfg.ReadOnly {
		out = &readOnlyProvider{inner: out}
	}
	if cfg.CacheTTL > 0 {
		out = NewCachedProvider(out, cfg.CacheTTL)
	}
	return out, nil
}

type readOnlyProvider struct {
	inner Provider
}

func (r *readOnlyProvider) Name() string {
	return r.inner.Name()
}

func (r *readOnlyProvider) GetSecret(ctx context.Context, name string) (string, error) {
	return r.inner.GetSecret(ctx, name)
}

func (r *readOnlyProvider) SetSecret(_ context.Context, _, _ string) error {
	return ErrReadOnly
}

func (r *readOnlyProvider) DeleteSecret(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *readOnlyProvider) Close() error {
	return r.inner.Close()
}

func newSecretHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = defaultSecretHTTPTimeout
	}
	transport := safenet.SafeTransport(allowPrivate)
	transport.ResponseHeaderTimeout = timeout
	client := safenet.SafeHTTPClient(
		timeout,
		allowPrivate,
		safenet.WithMaxRedirects(3),
		safenet.WithRejectCrossOriginRedirects(true),
		safenet.WithTransport(transport),
	)
	return client, transport
}

func readBoundedSecretBody(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, maxSecretResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("secrets: read response body: %w", err)
	}
	if len(data) > maxSecretResponseBytes {
		return nil, errors.New("secrets: response body exceeds maximum allowed size")
	}
	return data, nil
}

func validateSecretName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("secrets: secret name is required")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errors.New("secrets: secret name contains invalid control characters")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." || seg == "." {
			return "", errors.New("secrets: secret name contains path traversal segment")
		}
	}
	return trimmed, nil
}

func validatePathMount(mount string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(mount), "/")
	if trimmed == "" {
		return "", errors.New("mount path is required")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00?#\\") {
		return "", errors.New("mount path contains invalid characters")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("mount path contains invalid segment")
		}
	}
	return trimmed, nil
}

func validateHeaderValue(val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return errors.New("header value contains invalid control characters")
	}
	return nil
}

func escapePathSegments(p string) string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
