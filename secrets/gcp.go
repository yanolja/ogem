package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultGCPEndpoint    = "https://secretmanager.googleapis.com"
	gcpCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
)

// GCPConfig configures the Google Cloud Secret Manager REST API provider.
type GCPConfig struct {
	ProjectID            string             `yaml:"project_id" json:"project_id"`
	Endpoint             string             `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	BearerToken          string             `yaml:"bearer_token,omitempty" json:"-"`
	TokenSource          oauth2.TokenSource `yaml:"-" json:"-"`
	Timeout              time.Duration      `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool               `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// GCPProvider implements Provider against GCP Secret Manager v1 REST API.
type GCPProvider struct {
	projectID   string
	baseURL     string
	tokenSource oauth2.TokenSource
	client      *http.Client
	transport   *http.Transport
}

// NewGCPProvider validates cfg, initializes OAuth2 credentials (via TokenSource, static BearerToken,
// or google.DefaultTokenSource), and returns an SSRF-hardened GCPProvider.
func NewGCPProvider(ctx context.Context, cfg GCPConfig) (*GCPProvider, error) {
	ctx = normalizeContext(ctx)

	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" {
		projectID = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	if projectID == "" {
		projectID = strings.TrimSpace(os.Getenv("GCP_PROJECT"))
	}
	if projectID == "" {
		return nil, errors.New("secrets: GCP project_id is required")
	}
	if strings.ContainsAny(projectID, "/\r\n\x00?#\\") {
		return nil, errors.New("secrets: GCP project_id contains invalid characters")
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = defaultGCPEndpoint
	}
	parsedEndpoint, err := safenet.ValidateHTTPURL(endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid GCP Secret Manager endpoint: %w", err)
	}

	var ts oauth2.TokenSource
	switch {
	case cfg.TokenSource != nil:
		ts = cfg.TokenSource
	case strings.TrimSpace(cfg.BearerToken) != "":
		tok := strings.TrimSpace(cfg.BearerToken)
		if err := validateHeaderValue(tok); err != nil {
			return nil, fmt.Errorf("secrets: invalid GCP bearer_token: %w", err)
		}
		ts = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tok})
	default:
		defaultTS, err := google.DefaultTokenSource(ctx, gcpCloudPlatformScope)
		if err != nil {
			return nil, fmt.Errorf("secrets: initialize GCP default token source: %w", err)
		}
		ts = defaultTS
	}

	client, transport := newSecretHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	return &GCPProvider{
		projectID:   projectID,
		baseURL:     strings.TrimRight(parsedEndpoint.String(), "/"),
		tokenSource: ts,
		client:      client,
		transport:   transport,
	}, nil
}

// Name returns "gcp".
func (g *GCPProvider) Name() string {
	return "gcp"
}

// GetSecret accesses the latest version of a secret via versions/latest:access.
func (g *GCPProvider) GetSecret(ctx context.Context, name string) (string, error) {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/latest:access",
		g.baseURL, url.PathEscape(g.projectID), url.PathEscape(secretName))

	respBody, status, err := g.doRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("secrets: GCP access secret %q returned HTTP %d", secretName, status)
	}

	var parsed struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("secrets: decode GCP access response: %w", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(parsed.Payload.Data)
	if err != nil {
		return "", fmt.Errorf("secrets: decode GCP secret payload base64: %w", err)
	}
	return string(decoded), nil
}

// SetSecret adds a new secret version via :addVersion, automatically creating the secret
// resource first when it does not yet exist.
func (g *GCPProvider) SetSecret(ctx context.Context, name, value string) error {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return err
	}

	addBody, err := json.Marshal(map[string]any{
		"payload": map[string]string{
			"data": base64.StdEncoding.EncodeToString([]byte(value)),
		},
	})
	if err != nil {
		return fmt.Errorf("secrets: marshal GCP addVersion payload: %w", err)
	}

	addURL := fmt.Sprintf("%s/v1/projects/%s/secrets/%s:addVersion",
		g.baseURL, url.PathEscape(g.projectID), url.PathEscape(secretName))

	_, status, err := g.doRequest(ctx, http.MethodPost, addURL, addBody)
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 {
		return nil
	}
	if status != http.StatusNotFound {
		return fmt.Errorf("secrets: GCP addVersion %q returned HTTP %d", secretName, status)
	}

	// Create secret container, then retry addVersion.
	createBody, err := json.Marshal(map[string]any{
		"replication": map[string]any{
			"automatic": map[string]any{},
		},
	})
	if err != nil {
		return fmt.Errorf("secrets: marshal GCP create secret payload: %w", err)
	}
	createURL := fmt.Sprintf("%s/v1/projects/%s/secrets?secretId=%s",
		g.baseURL, url.PathEscape(g.projectID), url.QueryEscape(secretName))

	_, createStatus, err := g.doRequest(ctx, http.MethodPost, createURL, createBody)
	if err != nil {
		return err
	}
	if createStatus != http.StatusConflict && (createStatus < 200 || createStatus >= 300) {
		return fmt.Errorf("secrets: GCP create secret %q returned HTTP %d", secretName, createStatus)
	}

	_, retryStatus, err := g.doRequest(ctx, http.MethodPost, addURL, addBody)
	if err != nil {
		return err
	}
	if retryStatus < 200 || retryStatus >= 300 {
		return fmt.Errorf("secrets: GCP addVersion %q after create returned HTTP %d", secretName, retryStatus)
	}
	return nil
}

// DeleteSecret destroys the latest secret version via versions/latest:destroy.
func (g *GCPProvider) DeleteSecret(ctx context.Context, name string) error {
	ctx = normalizeContext(ctx)
	secretName, err := validateSecretName(name)
	if err != nil {
		return err
	}

	destroyURL := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/latest:destroy",
		g.baseURL, url.PathEscape(g.projectID), url.PathEscape(secretName))

	_, status, err := g.doRequest(ctx, http.MethodPost, destroyURL, []byte("{}"))
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrSecretNotFound
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("secrets: GCP destroy secret %q returned HTTP %d", secretName, status)
	}
	return nil
}

// Close releases idle HTTP connections.
func (g *GCPProvider) Close() error {
	if g != nil && g.transport != nil {
		g.transport.CloseIdleConnections()
	}
	return nil
}

func (g *GCPProvider) doRequest(ctx context.Context, method, endpoint string, body []byte) ([]byte, int, error) {
	if g.tokenSource == nil {
		return nil, 0, errors.New("secrets: GCP token source is not initialized")
	}
	tok, err := g.tokenSource.Token()
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: acquire GCP OAuth2 token: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, 0, errors.New("secrets: GCP token source returned empty access token")
	}

	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: create GCP request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)

	// #nosec G704 -- GCP endpoint validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("secrets: GCP request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedSecretBody(resp.Body)
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return respBody, resp.StatusCode, nil
}
