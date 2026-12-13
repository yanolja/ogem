package secrets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	awsSecretsManagerService = "secretsmanager"
	awsSecretsManagerContent = "application/x-amz-json-1.1"
	defaultAWSRegion         = "us-east-1"
)

// AWSConfig configures the AWS Secrets Manager provider.
type AWSConfig struct {
	Region                     string        `yaml:"region,omitempty" json:"region,omitempty"`
	Endpoint                   string        `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	AccessKeyID                string        `yaml:"access_key_id,omitempty" json:"access_key_id,omitempty"`
	SecretAccessKey            string        `yaml:"secret_access_key,omitempty" json:"-"`
	SessionToken               string        `yaml:"session_token,omitempty" json:"-"`
	ForceDeleteWithoutRecovery bool          `yaml:"force_delete_without_recovery,omitempty" json:"force_delete_without_recovery,omitempty"`
	Timeout                    time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks       bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// AWSProvider implements Provider against AWS Secrets Manager using AWS SigV4 request signing.
type AWSProvider struct {
	region      string
	endpoint    string
	creds       aws.CredentialsProvider
	signer      *v4.Signer
	forceDelete bool
	client      *http.Client
	transport   *http.Transport
}

// NewAWSProvider initializes an SSRF-hardened AWS Secrets Manager provider signed with SigV4.
func NewAWSProvider(ctx context.Context, cfg AWSConfig) (*AWSProvider, error) {
	ctx = normalizeContext(ctx)

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}

	var credsProvider aws.CredentialsProvider
	accessKey := strings.TrimSpace(cfg.AccessKeyID)
	secretKey := strings.TrimSpace(cfg.SecretAccessKey)
	sessionToken := strings.TrimSpace(cfg.SessionToken)

	if accessKey != "" && secretKey != "" {
		credsProvider = credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken)
	} else {
		var loadOpts []func(*awsconfig.LoadOptions) error
		if region != "" {
			loadOpts = append(loadOpts, awsconfig.WithRegion(region))
		}
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
		if err != nil {
			return nil, fmt.Errorf("secrets: load default AWS config: %w", err)
		}
		if region == "" && awsCfg.Region != "" {
			region = awsCfg.Region
		}
		credsProvider = awsCfg.Credentials
	}

	if region == "" {
		region = defaultAWSRegion
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://secretsmanager.%s.amazonaws.com", region)
	}
	parsedEndpoint, err := safenet.ValidateHTTPURL(endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("secrets: invalid AWS Secrets Manager endpoint: %w", err)
	}

	client, transport := newSecretHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	return &AWSProvider{
		region:      region,
		endpoint:    parsedEndpoint.String(),
		creds:       credsProvider,
		signer:      v4.NewSigner(),
		forceDelete: cfg.ForceDeleteWithoutRecovery,
		client:      client,
		transport:   transport,
	}, nil
}

// Name returns "aws".
func (a *AWSProvider) Name() string {
	return "aws"
}

// GetSecret fetches the secret value via AWS Secrets Manager GetSecretValue.
func (a *AWSProvider) GetSecret(ctx context.Context, name string) (string, error) {
	ctx = normalizeContext(ctx)
	secretID, err := validateSecretName(name)
	if err != nil {
		return "", err
	}

	respBody, err := a.callAPI(ctx, "GetSecretValue", map[string]any{
		"SecretId": secretID,
	})
	if err != nil {
		return "", err
	}

	var parsed struct {
		SecretString *string `json:"SecretString"`
		SecretBinary string  `json:"SecretBinary"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("secrets: decode AWS GetSecretValue response: %w", err)
	}
	if parsed.SecretString != nil {
		return *parsed.SecretString, nil
	}
	if parsed.SecretBinary != "" {
		decoded, decErr := base64.StdEncoding.DecodeString(parsed.SecretBinary)
		if decErr != nil {
			return "", fmt.Errorf("secrets: decode AWS SecretBinary: %w", decErr)
		}
		return string(decoded), nil
	}
	return "", ErrSecretNotFound
}

// SetSecret updates an existing secret via PutSecretValue, or creates it via CreateSecret if missing.
func (a *AWSProvider) SetSecret(ctx context.Context, name, value string) error {
	ctx = normalizeContext(ctx)
	secretID, err := validateSecretName(name)
	if err != nil {
		return err
	}

	_, err = a.callAPI(ctx, "PutSecretValue", map[string]any{
		"SecretId":     secretID,
		"SecretString": value,
	})
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrSecretNotFound) {
		return err
	}

	_, createErr := a.callAPI(ctx, "CreateSecret", map[string]any{
		"Name":         secretID,
		"SecretString": value,
	})
	return createErr
}

// DeleteSecret deletes a secret via AWS Secrets Manager DeleteSecret.
func (a *AWSProvider) DeleteSecret(ctx context.Context, name string) error {
	ctx = normalizeContext(ctx)
	secretID, err := validateSecretName(name)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"SecretId": secretID,
	}
	if a.forceDelete {
		payload["ForceDeleteWithoutRecovery"] = true
	}

	_, err = a.callAPI(ctx, "DeleteSecret", payload)
	return err
}

// Close releases idle HTTP connections.
func (a *AWSProvider) Close() error {
	if a != nil && a.transport != nil {
		a.transport.CloseIdleConnections()
	}
	return nil
}

func (a *AWSProvider) callAPI(ctx context.Context, action string, bodyObj any) ([]byte, error) {
	if a.creds == nil {
		return nil, errors.New("secrets: AWS credentials provider is not initialized")
	}
	creds, err := a.creds.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("secrets: retrieve AWS credentials: %w", err)
	}

	payload, err := json.Marshal(bodyObj)
	if err != nil {
		return nil, fmt.Errorf("secrets: marshal AWS %s request: %w", action, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("secrets: create AWS %s request: %w", action, err)
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", awsSecretsManagerContent)
	req.Header.Set("X-Amz-Target", awsSecretsManagerService+"."+action)

	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	if err := a.signer.SignHTTP(ctx, creds, req, payloadHash, awsSecretsManagerService, a.region, time.Now().UTC()); err != nil {
		return nil, fmt.Errorf("secrets: sign AWS %s request: %w", action, err)
	}

	// #nosec G704 -- AWS endpoint validated with safenet.ValidateHTTPURL and dialed via safenet.SafeTransport
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("secrets: AWS %s request failed: %w", action, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := readBoundedSecretBody(resp.Body)
	if readErr != nil {
		return nil, readErr
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return respBody, nil
	}

	var awsErr struct {
		Type    string `json:"__type"`
		Code    string `json:"code"`
		Message string `json:"message"`
		MsgAlt  string `json:"Message"`
	}
	_ = json.Unmarshal(respBody, &awsErr)
	errType := awsErr.Type
	if errType == "" {
		errType = awsErr.Code
	}
	if strings.Contains(errType, "ResourceNotFoundException") || resp.StatusCode == http.StatusNotFound {
		return nil, ErrSecretNotFound
	}
	msg := awsErr.Message
	if msg == "" {
		msg = awsErr.MsgAlt
	}
	if errType != "" && msg != "" {
		return nil, fmt.Errorf("secrets: AWS %s returned HTTP %d (%s: %s)", action, resp.StatusCode, errType, msg)
	}
	return nil, fmt.Errorf("secrets: AWS %s returned HTTP %d", action, resp.StatusCode)
}
