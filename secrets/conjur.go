package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/utils/safenet"
)

const defaultConjurTokenTTL = 7 * time.Minute

// ConjurConfig configures the CyberArk Conjur REST API secret manager provider.
type ConjurConfig struct {
	ApplianceURL         string        `yaml:"appliance_url" json:"appliance_url"`
	Account              string        `yaml:"account" json:"account"`
	Login                string        `yaml:"login" json:"login"`
	APIKey               string        `yaml:"api_key" json:"-"`
	TokenTTL             time.Duration `yaml:"token_ttl,omitempty" json:"token_ttl,omitempty"`
	Timeout              time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// ConjurProvider implements Provider against the CyberArk Conjur REST API.
type ConjurProvider struct {
	baseURL   string
	account   string
	login     string
	apiKey    string
	tokenTTL  time.Duration
	client    *http.Client
	transport *http.Transport

	tokenMu        sync.Mutex
	tokenB64       string
	tokenExpiresAt time.Time
}

// NewConjurProvider validates cfg and returns an SSRF-hardened CyberArk Conjur provider.
func NewConjurProvider(_ context.Context, cfg ConjurConfig) (*ConjurProvider, error) {
	applianceURL := strings.TrimSpace(cfg.ApplianceURL)
	if applianceURL == "" {
		applianceURL = strings.TrimSpace(os.Getenv("CONJUR_APPLIANCE_URL"))
	}
	parsedURL, err := safenet.ValidateHTTPURL(applianceURL, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid Conjur appliance_url: %w", err)
	}

	account := strings.TrimSpace(cfg.Account)
	if account == "" {
		account = strings.TrimSpace(os.Getenv("CONJUR_ACCOUNT"))
	}
	if account == "" {
		return nil, errors.New("secrets: Conjur account is required")
	}
	if strings.ContainsAny(account, "/\\ \t\r\n?#") {
		return nil, errors.New("secrets: Conjur account contains invalid characters")
	}

	login := strings.TrimSpace(cfg.Login)
	if login == "" {
		login = strings.TrimSpace(os.Getenv("CONJUR_AUTHN_LOGIN"))
	}
	if login == "" {
		return nil, errors.New("secrets: Conjur login is required")
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("CONJUR_AUTHN_API_KEY"))
	}
	if apiKey == "" {
		return nil, errors.New("secrets: Conjur api_key is required")
	}

	tokenTTL := cfg.TokenTTL
	if tokenTTL <= 0 {
		tokenTTL = defaultConjurTokenTTL
	}

	client, transport := newSecretHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	return &ConjurProvider{
		baseURL:   strings.TrimRight(parsedURL.String(), "/"),
		account:   account,
		login:     login,
		apiKey:    apiKey,
		tokenTTL:  tokenTTL,
		client:    client,
		transport: transport,
	}, nil
}

// Name returns "conjur".
func (c *ConjurProvider) Name() string {
	return "conjur"
}

// GetSecret retrieves a Conjur variable via GET /secrets/{account}/variable/{id}.
func (c *ConjurProvider) GetSecret(ctx context.Context, name string) (string, error) {
	ctx = normalizeContext(ctx)
	varID, err := validateSecretName(name)
	if err != nil {
		return "", err
	}

	endpoint := c.variableURL(varID)
	respBody, status, err := c.doAuthenticatedRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("secrets: Conjur GET %q returned HTTP %d", varID, status)
	}
	return string(respBody), nil
}

// SetSecret writes a Conjur variable via POST /secrets/{account}/variable/{id}.
func (c *ConjurProvider) SetSecret(ctx context.Context, name, value string) error {
	ctx = normalizeContext(ctx)
	varID, err := validateSecretName(name)
	if err != nil {
		return err
	}

	endpoint := c.variableURL(varID)
	_, status, err := c.doAuthenticatedRequest(ctx, http.MethodPost, endpoint, []byte(value))
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Conjur POST %q returned HTTP %d", varID, status)
	}
	return nil
}

// DeleteSecret sends DELETE /secrets/{account}/variable/{id}.
// If the target Conjur appliance rejects DELETE with HTTP 405, returns an explicit error
// instructing operators to remove variables via Conjur policy.
func (c *ConjurProvider) DeleteSecret(ctx context.Context, name string) error {
	ctx = normalizeContext(ctx)
	varID, err := validateSecretName(name)
	if err != nil {
		return err
	}

	endpoint := c.variableURL(varID)
	_, status, err := c.doAuthenticatedRequest(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrSecretNotFound
	}
	if status == http.StatusMethodNotAllowed {
		return errors.New("secrets: Conjur appliance does not support variable deletion via REST API; remove via Conjur policy")
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Conjur DELETE %q returned HTTP %d", varID, status)
	}
	return nil
}

// Close releases idle HTTP connections.
func (c *ConjurProvider) Close() error {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	return nil
}

func (c *ConjurProvider) variableURL(varID string) string {
	return fmt.Sprintf("%s/secrets/%s/variable/%s",
		c.baseURL,
		url.PathEscape(c.account),
		url.PathEscape(varID),
	)
}

func (c *ConjurProvider) authenticate(ctx context.Context, forceRefresh bool) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	if !forceRefresh && c.tokenB64 != "" && time.Now().UTC().Before(c.tokenExpiresAt) {
		return c.tokenB64, nil
	}

	authURL := fmt.Sprintf("%s/authn/%s/%s/authenticate",
		c.baseURL,
		url.PathEscape(c.account),
		url.PathEscape(c.login),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL, strings.NewReader(c.apiKey))
	if err != nil {
		return "", fmt.Errorf("secrets: create Conjur authenticate request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain")

	// #nosec G704 -- Conjur URL validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("secrets: Conjur authenticate request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readBoundedSecretBody(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("secrets: Conjur authenticate returned HTTP %d", resp.StatusCode)
	}
	if len(bytes.TrimSpace(respBody)) == 0 {
		return "", errors.New("secrets: Conjur authenticate returned empty token")
	}

	b64 := base64.StdEncoding.EncodeToString(respBody)
	c.tokenB64 = b64
	c.tokenExpiresAt = time.Now().UTC().Add(c.tokenTTL)
	return b64, nil
}

func (c *ConjurProvider) doAuthenticatedRequest(ctx context.Context, method, endpoint string, body []byte) ([]byte, int, error) {
	tokB64, err := c.authenticate(ctx, false)
	if err != nil {
		return nil, 0, err
	}

	respBody, status, err := c.executeOnce(ctx, method, endpoint, body, tokB64)
	if err != nil {
		return nil, 0, err
	}
	if status == http.StatusUnauthorized {
		newTok, authErr := c.authenticate(ctx, true)
		if authErr == nil {
			return c.executeOnce(ctx, method, endpoint, body, newTok)
		}
	}
	return respBody, status, nil
}

func (c *ConjurProvider) executeOnce(ctx context.Context, method, endpoint string, body []byte, tokenB64 string) ([]byte, int, error) {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: create Conjur request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "text/plain")
	}
	req.Header.Set("Authorization", fmt.Sprintf(`Token token="%s"`, tokenB64))

	// #nosec G704 -- Conjur URL validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: Conjur request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedSecretBody(resp.Body)
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return respBody, resp.StatusCode, nil
}
