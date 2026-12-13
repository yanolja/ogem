package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultLakeraEndpoint is the official Lakera Guard v2 API endpoint.
const DefaultLakeraEndpoint = "https://api.lakera.ai/v2/guard"

// LakeraConfig configures the Lakera Guard v2 guardrail adapter.
type LakeraConfig struct {
	Name                 string            `json:"name,omitempty" yaml:"name,omitempty"`
	Endpoint             string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	APIKey               string            `json:"api_key" yaml:"api_key"`
	ProjectID            string            `json:"project_id,omitempty" yaml:"project_id,omitempty"`
	Action               string            `json:"action,omitempty" yaml:"action,omitempty"`
	Headers              map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration     `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode       `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	Phases               []Phase           `json:"phases,omitempty" yaml:"phases,omitempty"`
	AllowPrivateNetworks bool              `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// LakeraGuardrail integrates Lakera Guard v2 (/v2/guard) with breakdown and payload inspection.
type LakeraGuardrail struct {
	name             string
	endpoint         string
	apiKey           string
	projectID        string
	action           Action
	headers          map[string]string
	timeout          time.Duration
	failureMode      FailureMode
	phases           map[Phase]struct{}
	maxResponseBytes int64
	transport        *http.Transport
	httpClient       *http.Client
}

type lakeraMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type lakeraGuardRequest struct {
	Messages  []lakeraMessage `json:"messages"`
	ProjectID string          `json:"project_id,omitempty"`
	Breakdown bool            `json:"breakdown"`
	Payload   bool            `json:"payload"`
}

type lakeraBreakdownItem struct {
	ProjectID    string `json:"project_id,omitempty"`
	PolicyID     string `json:"policy_id,omitempty"`
	DetectorID   string `json:"detector_id,omitempty"`
	DetectorType string `json:"detector_type"`
	Detected     bool   `json:"detected"`
	MessageID    int    `json:"message_id,omitempty"`
}

type lakeraPayloadItem struct {
	Start        int    `json:"start"`
	End          int    `json:"end"`
	Text         string `json:"text,omitempty"`
	DetectorType string `json:"detector_type"`
}

type lakeraGuardResponse struct {
	Flagged   bool                  `json:"flagged"`
	Breakdown []lakeraBreakdownItem `json:"breakdown,omitempty"`
	Payload   []lakeraPayloadItem   `json:"payload,omitempty"`
}

// NewLakeraGuardrail validates cfg and builds an SSRF-hardened Lakera Guard v2 adapter.
func NewLakeraGuardrail(cfg LakeraConfig) (*LakeraGuardrail, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: lakera api_key is required", ErrInvalidConfig)
	}
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, fmt.Errorf("%w: lakera api_key contains invalid control characters", ErrInvalidConfig)
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = DefaultLakeraEndpoint
	}
	parsed, err := ValidateWebhookURL(endpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, err
	}

	action, err := parseAdapterAction(cfg.Action, false)
	if err != nil {
		return nil, err
	}

	headers, err := sanitizeAdapterHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "lakera"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	client, transport := newAdapterHTTPClient(timeout, cfg.AllowPrivateNetworks)

	return &LakeraGuardrail{
		name:             name,
		endpoint:         parsed.String(),
		apiKey:           apiKey,
		projectID:        strings.TrimSpace(cfg.ProjectID),
		action:           action,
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
func (g *LakeraGuardrail) Name() string {
	if g == nil {
		return "lakera"
	}
	return g.name
}

// FailureMode returns the configured error handling policy.
func (g *LakeraGuardrail) FailureMode() FailureMode {
	if g == nil {
		return FailureModeClosed
	}
	return g.failureMode
}

// Close releases idle HTTP connections held by the Lakera transport.
func (g *LakeraGuardrail) Close() error {
	if g == nil || g.transport == nil {
		return nil
	}
	g.transport.CloseIdleConnections()
	return nil
}

// Evaluate sends the input content to Lakera Guard v2 and blocks or flags when flagged is true.
func (g *LakeraGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return handleAdapterFailure("lakera", FailureModeClosed, "lakera guardrail not initialized", fmt.Errorf("nil lakera guardrail"))
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	role := "user"
	if input.Phase == PhasePostCall || input.Phase == PhaseStream {
		role = "assistant"
	}

	bodyBytes, err := json.Marshal(lakeraGuardRequest{
		Messages:  []lakeraMessage{{Role: role, Content: input.Content}},
		ProjectID: g.projectID,
		Breakdown: true,
		Payload:   true,
	})
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to encode lakera request", err)
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, g.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to create lakera request", err)
	}
	for k, v := range g.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+g.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "lakera guard request failed", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return handleAdapterFailure(
			g.name,
			g.failureMode,
			fmt.Sprintf("lakera guard returned HTTP %d", resp.StatusCode),
			fmt.Errorf("lakera guard returned HTTP %d", resp.StatusCode),
		)
	}

	rawBody, err := readBoundedBody(resp.Body, g.maxResponseBytes)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "lakera guard response exceeded limit", err)
	}

	var parsed lakeraGuardResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "lakera guard returned malformed JSON", err)
	}

	if !parsed.Flagged {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: g.name,
			Score:     0,
		}, nil
	}

	detectors := make([]string, 0, len(parsed.Breakdown))
	for _, b := range parsed.Breakdown {
		if b.Detected && b.DetectorType != "" {
			detectors = append(detectors, b.DetectorType)
		}
	}
	if len(detectors) == 0 {
		for _, p := range parsed.Payload {
			if p.DetectorType != "" {
				detectors = append(detectors, p.DetectorType)
			}
		}
	}
	unique := sortedUniqueStrings(detectors)

	reason := "lakera guard flagged content"
	if len(unique) > 0 {
		reason = "lakera guard flagged: " + strings.Join(unique, ", ")
	}

	return EvaluationResult{
		Action:    g.action,
		Guardrail: g.name,
		Reason:    reason,
		Score:     1.0,
	}, nil
}
