package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultAzureKeyVaultAPIVersion = "7.4"
	defaultAzureVaultScope         = "https://vault.azure.net/.default"
	defaultAzureVaultResource      = "https://vault.azure.net"
	defaultAzureIMDSEndpoint       = "http://169.254.169.254/metadata/identity/oauth2/token"
)

// AzureConfig configures the Azure Key Vault REST API provider.
type AzureConfig struct {
	VaultName            string        `yaml:"vault_name,omitempty" json:"vault_name,omitempty"`
	VaultURL             string        `yaml:"vault_url,omitempty" json:"vault_url,omitempty"`
	TenantID             string        `yaml:"tenant_id,omitempty" json:"tenant_id,omitempty"`
	ClientID             string        `yaml:"client_id,omitempty" json:"client_id,omitempty"`
	ClientSecret         string        `yaml:"client_secret,omitempty" json:"-"`
	TokenEndpoint        string        `yaml:"token_endpoint,omitempty" json:"token_endpoint,omitempty"`
	IMDSEndpoint         string        `yaml:"imds_endpoint,omitempty" json:"imds_endpoint,omitempty"`
	BearerToken          string        `yaml:"bearer_token,omitempty" json:"-"`
	APIVersion           string        `yaml:"api_version,omitempty" json:"api_version,omitempty"`
	Timeout              time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

type azureAuthMode int

const (
	azureAuthStatic azureAuthMode = iota
	azureAuthClientCredentials
	azureAuthIMDS
)

// AzureProvider implements Provider against Azure Key Vault REST API.
type AzureProvider struct {
	vaultURL      string
	apiVersion    string
	authMode      azureAuthMode
	clientID      string
	clientSecret  string
	tokenEndpoint string
	imdsEndpoint  string

	client        *http.Client
	transport     *http.Transport
	imdsClient    *http.Client
	imdsTransport *http.Transport

	tokenMu        sync.Mutex
	cachedToken    string
	tokenExpiresAt time.Time
}

// NewAzureProvider validates cfg and returns an SSRF-hardened Azure Key Vault provider
// supporting static bearer tokens, Entra ID client credentials OAuth2, and IMDS Managed Identity.
func NewAzureProvider(_ context.Context, cfg AzureConfig) (*AzureProvider, error) {
	vaultURL := strings.TrimSpace(cfg.VaultURL)
	if vaultURL == "" {
		vaultName := strings.TrimSpace(cfg.VaultName)
		if vaultName == "" {
			vaultName = strings.TrimSpace(os.Getenv("AZURE_KEY_VAULT_NAME"))
		}
		if vaultName == "" {
			return nil, errors.New("secrets: Azure vault_name or vault_url is required")
		}
		if strings.ContainsAny(vaultName, "/\\ \t\r\n?#") {
			return nil, errors.New("secrets: Azure vault_name contains invalid characters")
		}
		vaultURL = fmt.Sprintf("https://%s.vault.azure.net", vaultName)
	}
	parsedVaultURL, err := safenet.ValidateHTTPURL(vaultURL, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid Azure Key Vault URL: %w", err)
	}

	apiVersion := strings.TrimSpace(cfg.APIVersion)
	if apiVersion == "" {
		apiVersion = defaultAzureKeyVaultAPIVersion
	}

	tenantID := strings.TrimSpace(cfg.TenantID)
	if tenantID == "" {
		tenantID = strings.TrimSpace(os.Getenv("AZURE_TENANT_ID"))
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		clientID = strings.TrimSpace(os.Getenv("AZURE_CLIENT_ID"))
	}
	clientSecret := strings.TrimSpace(cfg.ClientSecret)
	if clientSecret == "" {
		clientSecret = strings.TrimSpace(os.Getenv("AZURE_CLIENT_SECRET"))
	}
	staticToken := strings.TrimSpace(cfg.BearerToken)

	client, transport := newSecretHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	p := &AzureProvider{
		vaultURL:   strings.TrimRight(parsedVaultURL.String(), "/"),
		apiVersion: apiVersion,
		clientID:   clientID,
		client:     client,
		transport:  transport,
	}

	switch {
	case staticToken != "":
		if err := validateHeaderValue(staticToken); err != nil {
			transport.CloseIdleConnections()
			return nil, fmt.Errorf("secrets: invalid Azure bearer_token: %w", err)
		}
		p.authMode = azureAuthStatic
		p.cachedToken = staticToken

	case tenantID != "" && clientID != "" && clientSecret != "":
		tokenEndpoint := strings.TrimSpace(cfg.TokenEndpoint)
		if tokenEndpoint == "" {
			tokenEndpoint = fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", url.PathEscape(tenantID))
		}
		parsedTokenURL, err := safenet.ValidateHTTPURL(tokenEndpoint, cfg.AllowPrivateNetworks)
		if err != nil {
			transport.CloseIdleConnections()
			return nil, fmt.Errorf("secrets: invalid Azure token_endpoint: %w", err)
		}
		p.authMode = azureAuthClientCredentials
		p.clientSecret = clientSecret
		p.tokenEndpoint = parsedTokenURL.String()

	default:
		imdsEndpoint := strings.TrimSpace(cfg.IMDSEndpoint)
		isDefaultIMDS := false
		if imdsEndpoint == "" {
			imdsEndpoint = defaultAzureIMDSEndpoint
			isDefaultIMDS = true
		}
		// Validate custom IMDS endpoint against SSRF policy; the canonical Azure IMDS link-local
		// address (169.254.169.254) uses a zero-redirect transport strictly for Managed Identity.
		allowIMDSPrivate := cfg.AllowPrivateNetworks || isDefaultIMDS
		parsedIMDS, err := safenet.ValidateHTTPURL(imdsEndpoint, allowIMDSPrivate)
		if err != nil {
			transport.CloseIdleConnections()
			return nil, fmt.Errorf("secrets: invalid Azure IMDS endpoint: %w", err)
		}
		imdsTimeout := cfg.Timeout
		if imdsTimeout <= 0 {
			imdsTimeout = defaultSecretHTTPTimeout
		}
		imdsTr := safenet.SafeTransport(allowIMDSPrivate)
		imdsTr.ResponseHeaderTimeout = imdsTimeout
		imdsCli := safenet.SafeHTTPClient(
			imdsTimeout,
			allowIMDSPrivate,
			safenet.WithMaxRedirects(0),
			safenet.WithTransport(imdsTr),
		)
		p.authMode = azureAuthIMDS
		p.imdsEndpoint = parsedIMDS.String()
		p.imdsClient = imdsCli
		p.imdsTransport = imdsTr
	}

	return p, nil
}

// Name returns "azure".
func (a *AzureProvider) Name() string {
	return "azure"
}

// GetSecret retrieves a secret from Azure Key Vault via GET /secrets/{name}?api-version={v}.
func (a *AzureProvider) GetSecret(ctx context.Context, name string) (string, error) {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return "", err
	}

	endpoint := a.secretURL(secretName)
	respBody, status, err := a.doVaultRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("secrets: Azure Key Vault GET %q returned HTTP %d", secretName, status)
	}

	var parsed struct {
		Value *string `json:"value"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("secrets: decode Azure Key Vault response: %w", err)
	}
	if parsed.Value == nil {
		return "", ErrSecretNotFound
	}
	return *parsed.Value, nil
}

// SetSecret writes a secret to Azure Key Vault via PUT /secrets/{name}?api-version={v}.
func (a *AzureProvider) SetSecret(ctx context.Context, name, value string) error {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return err
	}

	body, err := json.Marshal(map[string]string{"value": value})
	if err != nil {
		return fmt.Errorf("secrets: marshal Azure Key Vault PUT payload: %w", err)
	}

	endpoint := a.secretURL(secretName)
	_, status, err := a.doVaultRequest(ctx, http.MethodPut, endpoint, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Azure Key Vault PUT %q returned HTTP %d", secretName, status)
	}
	return nil
}

// DeleteSecret deletes a secret from Azure Key Vault via DELETE /secrets/{name}?api-version={v}.
func (a *AzureProvider) DeleteSecret(ctx context.Context, name string) error {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return err
	}

	endpoint := a.secretURL(secretName)
	_, status, err := a.doVaultRequest(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: Azure Key Vault DELETE %q returned HTTP %d", secretName, status)
	}
	return nil
}

// Close releases idle HTTP connections.
func (a *AzureProvider) Close() error {
	if a == nil {
		return nil
	}
	if a.transport != nil {
		a.transport.CloseIdleConnections()
	}
	if a.imdsTransport != nil {
		a.imdsTransport.CloseIdleConnections()
	}
	return nil
}

func (a *AzureProvider) secretURL(name string) string {
	return fmt.Sprintf("%s/secrets/%s?api-version=%s", a.vaultURL, url.PathEscape(name), url.QueryEscape(a.apiVersion))
}

func (a *AzureProvider) doVaultRequest(ctx context.Context, method, endpoint string, body []byte) ([]byte, int, error) {
	tok, err := a.getAccessToken(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	respBody, status, err := a.executeVaultRequest(ctx, method, endpoint, body, tok)
	if err != nil {
		return nil, 0, err
	}
	if status == http.StatusUnauthorized && a.authMode != azureAuthStatic {
		newTok, tokErr := a.getAccessToken(ctx, true)
		if tokErr == nil {
			return a.executeVaultRequest(ctx, method, endpoint, body, newTok)
		}
	}
	return respBody, status, nil
}

func (a *AzureProvider) executeVaultRequest(ctx context.Context, method, endpoint string, body []byte, token string) ([]byte, int, error) {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: create Azure Key Vault request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	// #nosec G704 -- Azure Key Vault URL validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: Azure Key Vault request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedSecretBody(resp.Body)
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return respBody, resp.StatusCode, nil
}

func (a *AzureProvider) getAccessToken(ctx context.Context, forceRefresh bool) (string, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()

	if a.authMode == azureAuthStatic {
		return a.cachedToken, nil
	}
	if !forceRefresh && a.cachedToken != "" && time.Now().UTC().Before(a.tokenExpiresAt) {
		return a.cachedToken, nil
	}

	var (
		tok string
		ttl time.Duration
		err error
	)
	if a.authMode == azureAuthClientCredentials {
		tok, ttl, err = a.fetchEntraToken(ctx)
	} else {
		tok, ttl, err = a.fetchIMDSToken(ctx)
	}
	if err != nil {
		return "", err
	}

	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if ttl > 2*time.Minute {
		ttl -= time.Minute
	}
	a.cachedToken = tok
	a.tokenExpiresAt = time.Now().UTC().Add(ttl)
	return tok, nil
}

func (a *AzureProvider) fetchEntraToken(ctx context.Context) (string, time.Duration, error) {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", a.clientID)
	form.Set("client_secret", a.clientSecret)
	form.Set("scope", defaultAzureVaultScope)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("secrets: create Azure OAuth2 token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Azure token endpoint validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := a.client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("secrets: Azure OAuth2 token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readBoundedSecretBody(resp.Body)
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("secrets: Azure OAuth2 token endpoint returned HTTP %d", resp.StatusCode)
	}
	return parseAzureTokenResponse(respBody)
}

func (a *AzureProvider) fetchIMDSToken(ctx context.Context) (string, time.Duration, error) {
	parsed, err := url.Parse(a.imdsEndpoint)
	if err != nil {
		return "", 0, fmt.Errorf("secrets: parse Azure IMDS endpoint: %w", err)
	}
	q := parsed.Query()
	q.Set("api-version", "2018-02-01")
	q.Set("resource", defaultAzureVaultResource)
	if a.clientID != "" {
		q.Set("client_id", a.clientID)
	}
	parsed.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", 0, fmt.Errorf("secrets: create Azure IMDS request: %w", err)
	}
	req.Header.Set("Metadata", "true")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Azure IMDS endpoint validated at construction and bound to zero-redirect client
	resp, err := a.imdsClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("secrets: Azure IMDS token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readBoundedSecretBody(resp.Body)
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("secrets: Azure IMDS returned HTTP %d", resp.StatusCode)
	}
	return parseAzureTokenResponse(respBody)
}

func parseAzureTokenResponse(respBody []byte) (string, time.Duration, error) {
	var parsed struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", 0, fmt.Errorf("secrets: decode Azure token response: %w", err)
	}
	tok := strings.TrimSpace(parsed.AccessToken)
	if tok == "" {
		return "", 0, errors.New("secrets: Azure token response missing access_token")
	}
	if err := validateHeaderValue(tok); err != nil {
		return "", 0, fmt.Errorf("secrets: Azure returned invalid token: %w", err)
	}
	secs := parseFlexibleInt64(parsed.ExpiresIn)
	return tok, time.Duration(secs) * time.Second, nil
}

func parseFlexibleInt64(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}
