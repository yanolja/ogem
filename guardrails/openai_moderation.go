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

const (
	// DefaultOpenAIModerationEndpoint is the default OpenAI Moderations API endpoint.
	DefaultOpenAIModerationEndpoint = "https://api.openai.com/v1/moderations"

	// DefaultOpenAIModerationModel is the default moderation classifier model.
	DefaultOpenAIModerationModel = "omni-moderation-latest"
)

// OpenAIModerationConfig configures the OpenAI Moderation (/v1/moderations) guardrail adapter.
type OpenAIModerationConfig struct {
	Name                 string             `json:"name,omitempty" yaml:"name,omitempty"`
	Endpoint             string             `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	APIKey               string             `json:"api_key" yaml:"api_key"`
	Model                string             `json:"model,omitempty" yaml:"model,omitempty"`
	Organization         string             `json:"organization,omitempty" yaml:"organization,omitempty"`
	ScoreThreshold       float64            `json:"score_threshold,omitempty" yaml:"score_threshold,omitempty"`
	CategoryThresholds   map[string]float64 `json:"category_thresholds,omitempty" yaml:"category_thresholds,omitempty"`
	Action               string             `json:"action,omitempty" yaml:"action,omitempty"`
	Headers              map[string]string  `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration      `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode        `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	Phases               []Phase            `json:"phases,omitempty" yaml:"phases,omitempty"`
	AllowPrivateNetworks bool               `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// OpenAIModerationGuardrail evaluates text against OpenAI's /v1/moderations API
// with support for global and per-category score thresholds.
type OpenAIModerationGuardrail struct {
	name               string
	endpoint           string
	apiKey             string
	model              string
	organization       string
	scoreThreshold     float64
	categoryThresholds map[string]float64
	action             Action
	headers            map[string]string
	timeout            time.Duration
	failureMode        FailureMode
	phases             map[Phase]struct{}
	maxResponseBytes   int64
	transport          *http.Transport
	httpClient         *http.Client
}

type openAIModerationRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type openAIModerationResult struct {
	Flagged        bool               `json:"flagged"`
	Categories     map[string]bool    `json:"categories"`
	CategoryScores map[string]float64 `json:"category_scores"`
}

type openAIModerationResponse struct {
	ID      string                   `json:"id"`
	Model   string                   `json:"model"`
	Results []openAIModerationResult `json:"results"`
}

// NewOpenAIModerationGuardrail validates cfg and builds an SSRF-hardened OpenAI Moderation adapter.
func NewOpenAIModerationGuardrail(cfg OpenAIModerationConfig) (*OpenAIModerationGuardrail, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: openai moderation api_key is required", ErrInvalidConfig)
	}
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, fmt.Errorf("%w: openai moderation api_key contains invalid control characters", ErrInvalidConfig)
	}
	org := strings.TrimSpace(cfg.Organization)
	if strings.ContainsAny(org, "\r\n") {
		return nil, fmt.Errorf("%w: openai moderation organization contains invalid control characters", ErrInvalidConfig)
	}

	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		rawEndpoint = DefaultOpenAIModerationEndpoint
	}
	parsed, err := ValidateWebhookURL(rawEndpoint, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, err
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/v1/moderations"
	}

	if cfg.ScoreThreshold < 0 || cfg.ScoreThreshold > 1 {
		return nil, fmt.Errorf("%w: openai moderation score_threshold must be within [0, 1]", ErrInvalidConfig)
	}
	catThresholds := make(map[string]float64, len(cfg.CategoryThresholds))
	for k, v := range cfg.CategoryThresholds {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if v < 0 || v > 1 {
			return nil, fmt.Errorf("%w: openai moderation category threshold for %q must be within [0, 1]", ErrInvalidConfig, key)
		}
		catThresholds[key] = v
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
		name = "openai_moderation"
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultOpenAIModerationModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	client, transport := newAdapterHTTPClient(timeout, cfg.AllowPrivateNetworks)

	return &OpenAIModerationGuardrail{
		name:               name,
		endpoint:           parsed.String(),
		apiKey:             apiKey,
		model:              model,
		organization:       org,
		scoreThreshold:     cfg.ScoreThreshold,
		categoryThresholds: catThresholds,
		action:             action,
		headers:            headers,
		timeout:            timeout,
		failureMode:        normalizeFailureMode(cfg.FailureMode),
		phases:             buildPhaseFilter(cfg.Phases),
		maxResponseBytes:   MaxWebhookResponseBytes,
		transport:          transport,
		httpClient:         client,
	}, nil
}

// Name returns the guardrail identifier.
func (g *OpenAIModerationGuardrail) Name() string {
	if g == nil {
		return "openai_moderation"
	}
	return g.name
}

// FailureMode returns the configured error handling policy.
func (g *OpenAIModerationGuardrail) FailureMode() FailureMode {
	if g == nil {
		return FailureModeClosed
	}
	return g.failureMode
}

// Close releases idle HTTP connections held by the OpenAI Moderation transport.
func (g *OpenAIModerationGuardrail) Close() error {
	if g == nil || g.transport == nil {
		return nil
	}
	g.transport.CloseIdleConnections()
	return nil
}

// Evaluate calls /v1/moderations and inspects results[0].flagged as well as configured score thresholds.
func (g *OpenAIModerationGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return handleAdapterFailure("openai_moderation", FailureModeClosed, "openai moderation guardrail not initialized", fmt.Errorf("nil openai moderation guardrail"))
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	bodyBytes, err := json.Marshal(openAIModerationRequest{
		Model: g.model,
		Input: input.Content,
	})
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to encode openai moderation request", err)
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, g.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "failed to create openai moderation request", err)
	}
	for k, v := range g.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+g.apiKey)
	if g.organization != "" {
		req.Header.Set("OpenAI-Organization", g.organization)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "openai moderation request failed", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return handleAdapterFailure(
			g.name,
			g.failureMode,
			fmt.Sprintf("openai moderation returned HTTP %d", resp.StatusCode),
			fmt.Errorf("openai moderation returned HTTP %d", resp.StatusCode),
		)
	}

	rawBody, err := readBoundedBody(resp.Body, g.maxResponseBytes)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "openai moderation response exceeded limit", err)
	}

	var parsed openAIModerationResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "openai moderation returned malformed JSON", err)
	}
	if len(parsed.Results) == 0 {
		return handleAdapterFailure(g.name, g.failureMode, "openai moderation returned empty results", fmt.Errorf("empty moderation results"))
	}

	res := parsed.Results[0]
	maxScore := 0.0
	var triggered []string

	for cat, score := range res.CategoryScores {
		if score > maxScore {
			maxScore = score
		}
		if threshold, hasCustom := g.categoryThresholds[cat]; hasCustom && score >= threshold {
			triggered = append(triggered, cat)
		} else if g.scoreThreshold > 0 && score >= g.scoreThreshold {
			triggered = append(triggered, cat)
		}
	}

	if res.Flagged {
		for cat, isFlagged := range res.Categories {
			if isFlagged {
				triggered = append(triggered, cat)
			}
		}
	}

	if !res.Flagged && len(triggered) == 0 {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: g.name,
			Score:     clampScore(maxScore),
		}, nil
	}

	unique := sortedUniqueStrings(triggered)
	reason := "openai moderation flagged content"
	if len(unique) > 0 {
		reason = "openai moderation flagged: " + strings.Join(unique, ", ")
	}
	score := clampScore(maxScore)
	if score == 0 {
		score = 1.0
	}

	return EvaluationResult{
		Action:    g.action,
		Guardrail: g.name,
		Reason:    reason,
		Score:     score,
	}, nil
}
