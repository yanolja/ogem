package guardrails

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

const (
	// DefaultBedrockGuardrailVersion is used when GuardrailVersion is omitted.
	DefaultBedrockGuardrailVersion = "DRAFT"

	bedrockSigningService = "bedrock"
)

var validAWSRegionPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// BedrockGuardrailConfig configures the AWS Bedrock ApplyGuardrail adapter.
type BedrockGuardrailConfig struct {
	Name                 string                  `json:"name,omitempty" yaml:"name,omitempty"`
	GuardrailID          string                  `json:"guardrail_id" yaml:"guardrail_id"`
	GuardrailVersion     string                  `json:"guardrail_version,omitempty" yaml:"guardrail_version,omitempty"`
	Region               string                  `json:"region" yaml:"region"`
	Endpoint             string                  `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	AccessKeyID          string                  `json:"access_key_id,omitempty" yaml:"access_key_id,omitempty"`
	SecretAccessKey      string                  `json:"secret_access_key,omitempty" yaml:"secret_access_key,omitempty"`
	SessionToken         string                  `json:"session_token,omitempty" yaml:"session_token,omitempty"`
	CredentialsProvider  aws.CredentialsProvider `json:"-" yaml:"-"`
	Action               string                  `json:"action,omitempty" yaml:"action,omitempty"`
	PreferAnonymized     bool                    `json:"prefer_anonymized,omitempty" yaml:"prefer_anonymized,omitempty"`
	Headers              map[string]string       `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration           `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode             `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	Phases               []Phase                 `json:"phases,omitempty" yaml:"phases,omitempty"`
	AllowPrivateNetworks bool                    `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// BedrockGuardrail invokes AWS Bedrock Runtime ApplyGuardrail with real AWS SigV4 signing.
type BedrockGuardrail struct {
	name             string
	endpoint         string
	region           string
	staticCreds      *aws.Credentials
	credsMu          sync.Mutex
	credsProvider    aws.CredentialsProvider
	signer           *v4.Signer
	action           Action
	preferAnonymized bool
	headers          map[string]string
	timeout          time.Duration
	failureMode      FailureMode
	phases           map[Phase]struct{}
	maxResponseBytes int64
	transport        *http.Transport
	httpClient       *http.Client
}

type bedrockTextBlock struct {
	Text string `json:"text"`
}

type bedrockContentBlock struct {
	Text *bedrockTextBlock `json:"text,omitempty"`
}

type bedrockApplyRequest struct {
	Source  string                `json:"source"`
	Content []bedrockContentBlock `json:"content"`
}

type bedrockGuardrailOutput struct {
	Text string `json:"text"`
}

type bedrockAssessment struct {
	ContentPolicy *struct {
		Filters []struct {
			Type       string `json:"type"`
			Confidence string `json:"confidence"`
			Action     string `json:"action"`
		} `json:"filters,omitempty"`
	} `json:"contentPolicy,omitempty"`
	TopicPolicy *struct {
		Topics []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Action string `json:"action"`
		} `json:"topics,omitempty"`
	} `json:"topicPolicy,omitempty"`
	WordPolicy *struct {
		CustomWords []struct {
			Action string `json:"action"`
		} `json:"customWords,omitempty"`
		ManagedWordLists []struct {
			Type   string `json:"type"`
			Action string `json:"action"`
		} `json:"managedWordLists,omitempty"`
	} `json:"wordPolicy,omitempty"`
	SensitiveInformationPolicy *struct {
		PIIEntities []struct {
			Type   string `json:"type"`
			Action string `json:"action"`
		} `json:"piiEntities,omitempty"`
		Regexes []struct {
			Name   string `json:"name"`
			Action string `json:"action"`
		} `json:"regexes,omitempty"`
	} `json:"sensitiveInformationPolicy,omitempty"`
}

type bedrockApplyResponse struct {
	Action      string                   `json:"action"`
	Outputs     []bedrockGuardrailOutput `json:"outputs,omitempty"`
	Assessments []bedrockAssessment      `json:"assessments,omitempty"`
}

// NewBedrockGuardrail validates cfg and creates an SSRF-hardened SigV4-signed AWS Bedrock Guardrails adapter.
func NewBedrockGuardrail(cfg BedrockGuardrailConfig) (*BedrockGuardrail, error) {
	guardrailID := strings.TrimSpace(cfg.GuardrailID)
	if guardrailID == "" {
		return nil, fmt.Errorf("%w: bedrock guardrail_id is required", ErrInvalidConfig)
	}
	version := strings.TrimSpace(cfg.GuardrailVersion)
	if version == "" {
		version = DefaultBedrockGuardrailVersion
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		return nil, fmt.Errorf("%w: bedrock region is required", ErrInvalidConfig)
	}
	if !validAWSRegionPattern.MatchString(region) {
		return nil, fmt.Errorf("%w: invalid bedrock region %q", ErrInvalidConfig, region)
	}

	baseEndpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if baseEndpoint == "" {
		baseEndpoint = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	targetURL := fmt.Sprintf("%s/guardrail/%s/version/%s/apply",
		baseEndpoint,
		url.PathEscape(guardrailID),
		url.PathEscape(version),
	)
	if _, err := ValidateWebhookURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, err
	}

	accessKey := strings.TrimSpace(cfg.AccessKeyID)
	secretKey := strings.TrimSpace(cfg.SecretAccessKey)
	if (accessKey == "") != (secretKey == "") {
		return nil, fmt.Errorf("%w: bedrock access_key_id and secret_access_key must both be set or both omitted", ErrInvalidConfig)
	}
	var staticCreds *aws.Credentials
	if accessKey != "" {
		staticCreds = &aws.Credentials{
			AccessKeyID:     accessKey,
			SecretAccessKey: secretKey,
			SessionToken:    strings.TrimSpace(cfg.SessionToken),
		}
	}

	action, err := parseAdapterAction(cfg.Action, true)
	if err != nil {
		return nil, err
	}

	headers, err := sanitizeAdapterHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "bedrock_guardrail"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	client, transport := newAdapterHTTPClient(timeout, cfg.AllowPrivateNetworks)

	return &BedrockGuardrail{
		name:             name,
		endpoint:         targetURL,
		region:           region,
		staticCreds:      staticCreds,
		credsProvider:    cfg.CredentialsProvider,
		signer:           v4.NewSigner(),
		action:           action,
		preferAnonymized: cfg.PreferAnonymized,
		headers:          headers,
		timeout:          timeout,
		failureMode:      normalizeFailureMode(cfg.FailureMode),
		phases:           buildPhaseFilter(cfg.Phases),
		maxResponseBytes: MaxWebhookResponseBytes,
		transport:        transport,
		httpClient:       client,
	}, nil
}

// Name returns the guardrail identifier.
func (g *BedrockGuardrail) Name() string {
	if g == nil {
		return "bedrock_guardrail"
	}
	return g.name
}

// FailureMode returns the configured error handling policy.
func (g *BedrockGuardrail) FailureMode() FailureMode {
	if g == nil {
		return FailureModeClosed
	}
	return g.failureMode
}

// Close releases idle HTTP connections held by the Bedrock Guardrail transport.
func (g *BedrockGuardrail) Close() error {
	if g == nil || g.transport == nil {
		return nil
	}
	g.transport.CloseIdleConnections()
	return nil
}

func (g *BedrockGuardrail) resolveCredentials(ctx context.Context) (aws.Credentials, error) {
	if g.staticCreds != nil {
		return *g.staticCreds, nil
	}
	g.credsMu.Lock()
	provider := g.credsProvider
	g.credsMu.Unlock()

	if provider == nil {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(g.region))
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("load default AWS config: %w", err)
		}
		provider = awsCfg.Credentials
		g.credsMu.Lock()
		if g.credsProvider == nil {
			g.credsProvider = provider
		} else {
			provider = g.credsProvider
		}
		g.credsMu.Unlock()
	}

	creds, err := provider.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("retrieve AWS credentials: %w", err)
	}
	return creds, nil
}

// Evaluate invokes Bedrock Runtime ApplyGuardrail with SigV4 signing, mapping INPUT/OUTPUT
// source and translating GUARDRAIL_INTERVENED into ActionBlock, ActionFlag, or ActionMask.
func (g *BedrockGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return handleAdapterFailure("bedrock_guardrail", FailureModeClosed, "bedrock guardrail not initialized", fmt.Errorf("nil bedrock guardrail"))
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	source := "INPUT"
	if input.Phase == PhasePostCall || input.Phase == PhaseStream {
		source = "OUTPUT"
	}

	bodyBytes, err := json.Marshal(bedrockApplyRequest{
		Source: source,
		Content: []bedrockContentBlock{
			{Text: &bedrockTextBlock{Text: input.Content}},
		},
	})
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to encode bedrock guardrail request", err)
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, g.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to create bedrock guardrail request", err)
	}
	req.ContentLength = int64(len(bodyBytes))
	for k, v := range g.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	creds, err := g.resolveCredentials(callCtx)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to resolve AWS credentials", err)
	}

	sum := sha256.Sum256(bodyBytes)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	if err := g.signer.SignHTTP(callCtx, creds, req, payloadHash, bedrockSigningService, g.region, time.Now().UTC()); err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to sign bedrock guardrail request", err)
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "bedrock guardrail request failed", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return handleAdapterFailure(
			g.name,
			g.failureMode,
			fmt.Sprintf("bedrock guardrail returned HTTP %d", resp.StatusCode),
			fmt.Errorf("bedrock guardrail returned HTTP %d", resp.StatusCode),
		)
	}

	rawBody, err := readBoundedBody(resp.Body, g.maxResponseBytes)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "bedrock guardrail response exceeded limit", err)
	}

	var parsed bedrockApplyResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "bedrock guardrail returned malformed JSON", err)
	}

	switch parsed.Action {
	case "NONE":
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: g.name,
		}, nil

	case "GUARDRAIL_INTERVENED":
		categories, hasAnonymized, hasBlocked := summarizeBedrockAssessments(parsed.Assessments)
		reason := "bedrock guardrail intervened"
		if len(categories) > 0 {
			reason = "bedrock guardrail intervened: " + strings.Join(categories, ", ")
		}

		var outputText string
		if len(parsed.Outputs) > 0 {
			outputText = parsed.Outputs[0].Text
		}

		if outputText != "" && (g.action == ActionMask || g.preferAnonymized || (hasAnonymized && !hasBlocked)) {
			return EvaluationResult{
				Action:          ActionMask,
				Guardrail:       g.name,
				Reason:          reason,
				ModifiedContent: outputText,
				Score:           1.0,
			}, nil
		}

		if g.action == ActionFlag {
			return EvaluationResult{
				Action:    ActionFlag,
				Guardrail: g.name,
				Reason:    reason,
				Score:     1.0,
			}, nil
		}

		return EvaluationResult{
			Action:    ActionBlock,
			Guardrail: g.name,
			Reason:    reason,
			Score:     1.0,
		}, nil

	default:
		return handleAdapterFailure(
			g.name,
			g.failureMode,
			fmt.Sprintf("bedrock guardrail returned unexpected action %q", parsed.Action),
			fmt.Errorf("unexpected bedrock guardrail action %q", parsed.Action),
		)
	}
}

func summarizeBedrockAssessments(assessments []bedrockAssessment) ([]string, bool, bool) {
	var reasons []string
	hasAnonymized := false
	hasBlocked := false

	for _, a := range assessments {
		if a.ContentPolicy != nil {
			for _, f := range a.ContentPolicy.Filters {
				if strings.EqualFold(f.Action, "BLOCKED") {
					hasBlocked = true
					reasons = append(reasons, "content:"+f.Type)
				}
			}
		}
		if a.TopicPolicy != nil {
			for _, t := range a.TopicPolicy.Topics {
				if strings.EqualFold(t.Action, "BLOCKED") {
					hasBlocked = true
					reasons = append(reasons, "topic:"+t.Name)
				}
			}
		}
		if a.WordPolicy != nil {
			for _, cw := range a.WordPolicy.CustomWords {
				if strings.EqualFold(cw.Action, "BLOCKED") {
					hasBlocked = true
					reasons = append(reasons, "word:custom")
				}
			}
			for _, mw := range a.WordPolicy.ManagedWordLists {
				if strings.EqualFold(mw.Action, "BLOCKED") {
					hasBlocked = true
					reasons = append(reasons, "word:"+mw.Type)
				}
			}
		}
		if a.SensitiveInformationPolicy != nil {
			for _, pii := range a.SensitiveInformationPolicy.PIIEntities {
				switch strings.ToUpper(pii.Action) {
				case "ANONYMIZED":
					hasAnonymized = true
					reasons = append(reasons, "pii:"+pii.Type)
				case "BLOCKED":
					hasBlocked = true
					reasons = append(reasons, "pii:"+pii.Type)
				}
			}
			for _, rx := range a.SensitiveInformationPolicy.Regexes {
				switch strings.ToUpper(rx.Action) {
				case "ANONYMIZED":
					hasAnonymized = true
					reasons = append(reasons, "regex:"+rx.Name)
				case "BLOCKED":
					hasBlocked = true
					reasons = append(reasons, "regex:"+rx.Name)
				}
			}
		}
	}

	return sortedUniqueStrings(reasons), hasAnonymized, hasBlocked
}
