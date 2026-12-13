package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultVaultMount        = "secret"
	defaultVaultAppRoleMount = "approle"
	defaultVaultKeyField     = "value"
)

// VaultConfig configures the HashiCorp Vault KV v1/v2 secret manager provider.
type VaultConfig struct {
	Address              string        `yaml:"address" json:"address"`
	Token                string        `yaml:"token,omitempty" json:"-"`
	Namespace            string        `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Mount                string        `yaml:"mount,omitempty" json:"mount,omitempty"`
	KVVersion            int           `yaml:"kv_version,omitempty" json:"kv_version,omitempty"` // 1 or 2 (default 2)
	KeyField             string        `yaml:"key_field,omitempty" json:"key_field,omitempty"`   // default "value"
	RoleID               string        `yaml:"role_id,omitempty" json:"role_id,omitempty"`
	SecretID             string        `yaml:"secret_id,omitempty" json:"-"`
	AppRoleMount         string        `yaml:"approle_mount,omitempty" json:"approle_mount,omitempty"`
	Timeout              time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// VaultProvider implements Provider against HashiCorp Vault KV v1 and KV v2 engines.
type VaultProvider struct {
	baseURL      string
	mount        string
	kvVersion    int
	keyField     string
	namespace    string
	roleID       string
	secretID     string
	appRoleMount string
	client       *http.Client
	transport    *http.Transport

	tokenMu        sync.RWMutex
	token          string
	tokenExpiresAt time.Time
}

// NewVaultProvider validates cfg, authenticates via static token or AppRole login,
// and returns an SSRF-hardened VaultProvider.
func NewVaultProvider(ctx context.Context, cfg VaultConfig) (*VaultProvider, error) {
	ctx = normalizeContext(ctx)

	addr := strings.TrimSpace(cfg.Address)
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("VAULT_ADDR"))
	}
	parsedURL, err := safenet.ValidateHTTPURL(addr, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid Vault address: %w", err)
	}

	mountRaw := strings.TrimSpace(cfg.Mount)
	if mountRaw == "" {
		mountRaw = defaultVaultMount
	}
	mount, err := validatePathMount(mountRaw)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid Vault mount: %w", err)
	}

	appRoleRaw := strings.TrimSpace(cfg.AppRoleMount)
	if appRoleRaw == "" {
		appRoleRaw = defaultVaultAppRoleMount
	}
	appRoleMount, err := validatePathMount(appRoleRaw)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid Vault approle mount: %w", err)
	}

	kvVersion := cfg.KVVersion
	if kvVersion == 0 {
		kvVersion = 2
	}
	if kvVersion != 1 && kvVersion != 2 {
		return nil, fmt.Errorf("secrets: unsupported Vault kv_version %d (expected 1 or 2)", kvVersion)
	}

	keyField := strings.TrimSpace(cfg.KeyField)
	if keyField == "" {
		keyField = defaultVaultKeyField
	}

	namespace := strings.TrimSpace(cfg.Namespace)
	if namespace == "" {
		namespace = strings.TrimSpace(os.Getenv("VAULT_NAMESPACE"))
	}
	if err := validateHeaderValue(namespace); err != nil {
		return nil, fmt.Errorf("secrets: invalid Vault namespace: %w", err)
	}

	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("VAULT_TOKEN"))
	}
	roleID := strings.TrimSpace(cfg.RoleID)
	if roleID == "" {
		roleID = strings.TrimSpace(os.Getenv("VAULT_ROLE_ID"))
	}
	secretID := strings.TrimSpace(cfg.SecretID)
	if secretID == "" {
		secretID = strings.TrimSpace(os.Getenv("VAULT_SECRET_ID"))
	}

	if token != "" {
		if err := validateHeaderValue(token); err != nil {
			return nil, fmt.Errorf("secrets: invalid Vault token: %w", err)
		}
	} else if roleID == "" || secretID == "" {
		return nil, errors.New("secrets: Vault requires token or AppRole (role_id + secret_id)")
	}

	client, transport := newSecretHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	p := &VaultProvider{
		baseURL:      strings.TrimRight(parsedURL.String(), "/"),
		mount:        mount,
		kvVersion:    kvVersion,
		keyField:     keyField,
		namespace:    namespace,
		roleID:       roleID,
		secretID:     secretID,
		appRoleMount: appRoleMount,
		client:       client,
		transport:    transport,
		token:        token,
	}

	if p.token == "" {
		if err := p.loginAppRole(ctx); err != nil {
			p.transport.CloseIdleConnections()
			return nil, err
		}
	}
	return p, nil
}

// Name returns "vault".
func (v *VaultProvider) Name() string {
	return "vault"
}

// GetSecret reads a secret from Vault KV v1 or KV v2.
// Supports optional "path#field" syntax to extract a specific key from the secret map.
func (v *VaultProvider) GetSecret(ctx context.Context, name string) (string, error) {
	ctx = normalizeContext(ctx)
	path, field, err := v.splitSecretPathAndField(name)
	if err != nil {
		return "", err
	}

	endpoint := v.secretURL(path)
	respBody, status, err := v.doRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("secrets: Vault GET %q returned HTTP %d", path, status)
	}

	dataMap, err := v.parseKVData(respBody)
	if err != nil {
		return "", err
	}
	if len(dataMap) == 0 {
		return "", ErrSecretNotFound
	}

	if val, ok := dataMap[field]; ok {
		return stringifyVaultValue(val)
	}
	if len(dataMap) == 1 {
		for _, val := range dataMap {
			return stringifyVaultValue(val)
		}
	}
	rawJSON, err := json.Marshal(dataMap)
	if err != nil {
		return "", fmt.Errorf("secrets: marshal Vault secret map: %w", err)
	}
	return string(rawJSON), nil
}

// SetSecret writes a secret to Vault KV v1 or KV v2.
func (v *VaultProvider) SetSecret(ctx context.Context, name, value string) error {
	ctx = normalizeContext(ctx)
	path, field, err := v.splitSecretPathAndField(name)
	if err != nil {
		return err
	}

	var payload any
	if v.kvVersion == 2 {
		payload = map[string]any{
			"data": map[string]any{field: value},
		}
	} else {
		payload = map[string]any{field: value}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("secrets: marshal Vault write payload: %w", err)
	}

	endpoint := v.secretURL(path)
	_, status, err := v.doRequest(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Vault POST %q returned HTTP %d", path, status)
	}
	return nil
}

// DeleteSecret deletes a secret from Vault KV v1 or KV v2.
func (v *VaultProvider) DeleteSecret(ctx context.Context, name string) error {
	ctx = normalizeContext(ctx)
	path, _, err := v.splitSecretPathAndField(name)
	if err != nil {
		return err
	}

	endpoint := v.secretURL(path)
	_, status, err := v.doRequest(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Vault DELETE %q returned HTTP %d", path, status)
	}
	return nil
}

// Close releases idle HTTP connections.
func (v *VaultProvider) Close() error {
	if v != nil && v.transport != nil {
		v.transport.CloseIdleConnections()
	}
	return nil
}

func (v *VaultProvider) secretURL(path string) string {
	escapedPath := escapePathSegments(path)
	if v.kvVersion == 2 {
		return v.baseURL + "/v1/" + v.mount + "/data/" + escapedPath
	}
	return v.baseURL + "/v1/" + v.mount + "/" + escapedPath
}

func (v *VaultProvider) splitSecretPathAndField(name string) (path, field string, err error) {
	cleaned, err := validateSecretName(name)
	if err != nil {
		return "", "", err
	}
	field = v.keyField
	path = cleaned
	if p, f, hasHash := strings.Cut(cleaned, "#"); hasHash {
		path = strings.TrimSpace(p)
		if strings.TrimSpace(f) != "" {
			field = strings.TrimSpace(f)
		}
	}
	path = strings.Trim(path, "/")
	if path == "" {
		return "", "", errors.New("secrets: Vault secret path is required")
	}
	return path, field, nil
}

func (v *VaultProvider) currentToken(ctx context.Context) (string, error) {
	v.tokenMu.RLock()
	tok := v.token
	exp := v.tokenExpiresAt
	hasAppRole := v.roleID != "" && v.secretID != ""
	v.tokenMu.RUnlock()

	if tok != "" && (!hasAppRole || exp.IsZero() || time.Now().UTC().Before(exp)) {
		return tok, nil
	}
	if !hasAppRole {
		if tok == "" {
			return "", errors.New("secrets: Vault token is not configured")
		}
		return tok, nil
	}
	if err := v.loginAppRole(ctx); err != nil {
		return "", err
	}
	v.tokenMu.RLock()
	tok = v.token
	v.tokenMu.RUnlock()
	return tok, nil
}

func (v *VaultProvider) loginAppRole(ctx context.Context) error {
	body, err := json.Marshal(map[string]string{
		"role_id":   v.roleID,
		"secret_id": v.secretID,
	})
	if err != nil {
		return fmt.Errorf("secrets: marshal Vault AppRole login request: %w", err)
	}

	loginURL := v.baseURL + "/v1/auth/" + v.appRoleMount + "/login"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("secrets: create Vault AppRole login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if v.namespace != "" {
		req.Header.Set("X-Vault-Namespace", v.namespace)
	}

	// #nosec G704 -- Vault URL validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("secrets: Vault AppRole login failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readBoundedSecretBody(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("secrets: Vault AppRole login returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("secrets: decode Vault AppRole login response: %w", err)
	}
	tok := strings.TrimSpace(parsed.Auth.ClientToken)
	if tok == "" {
		return errors.New("secrets: Vault AppRole login response missing client_token")
	}
	if err := validateHeaderValue(tok); err != nil {
		return fmt.Errorf("secrets: Vault AppRole returned invalid token: %w", err)
	}

	var exp time.Time
	if parsed.Auth.LeaseDuration > 0 {
		ttl := time.Duration(parsed.Auth.LeaseDuration) * time.Second
		// Refresh slightly before lease expiry.
		if ttl > 30*time.Second {
			ttl -= 15 * time.Second
		}
		exp = time.Now().UTC().Add(ttl)
	}

	v.tokenMu.Lock()
	v.token = tok
	v.tokenExpiresAt = exp
	v.tokenMu.Unlock()
	return nil
}

func (v *VaultProvider) doRequest(ctx context.Context, method, endpoint string, body []byte) ([]byte, int, error) {
	tok, err := v.currentToken(ctx)
	if err != nil {
		return nil, 0, err
	}

	respBody, status, err := v.executeOnce(ctx, method, endpoint, body, tok)
	if err != nil {
		return nil, 0, err
	}

	// If token expired and AppRole credentials are configured, re-authenticate once and retry.
	if status == http.StatusForbidden && v.roleID != "" && v.secretID != "" {
		if loginErr := v.loginAppRole(ctx); loginErr == nil {
			v.tokenMu.RLock()
			newTok := v.token
			v.tokenMu.RUnlock()
			return v.executeOnce(ctx, method, endpoint, body, newTok)
		}
	}

	return respBody, status, nil
}

func (v *VaultProvider) executeOnce(ctx context.Context, method, endpoint string, body []byte, token string) ([]byte, int, error) {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: create Vault request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Vault-Token", token)
	if v.namespace != "" {
		req.Header.Set("X-Vault-Namespace", v.namespace)
	}

	// #nosec G704 -- Vault URL validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: Vault request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedSecretBody(resp.Body)
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return respBody, resp.StatusCode, nil
}

func (v *VaultProvider) parseKVData(respBody []byte) (map[string]any, error) {
	if v.kvVersion == 2 {
		var envelope struct {
			Data struct {
				Data     map[string]any `json:"data"`
				Metadata struct {
					Destroyed    bool   `json:"destroyed"`
					DeletionTime string `json:"deletion_time"`
				} `json:"metadata"`
			} `json:"data"`
		}
		if err := json.Unmarshal(respBody, &envelope); err != nil {
			return nil, fmt.Errorf("secrets: decode Vault KV v2 response: %w", err)
		}
		if envelope.Data.Metadata.Destroyed || strings.TrimSpace(envelope.Data.Metadata.DeletionTime) != "" {
			return nil, ErrSecretNotFound
		}
		return envelope.Data.Data, nil
	}

	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return nil, fmt.Errorf("secrets: decode Vault KV v1 response: %w", err)
	}
	return envelope.Data, nil
}

func stringifyVaultValue(val any) (string, error) {
	switch typed := val.(type) {
	case string:
		return typed, nil
	case nil:
		return "", ErrSecretNotFound
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return "", fmt.Errorf("secrets: encode Vault value: %w", err)
		}
		return string(raw), nil
	}
}
