package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultAzureContentSafetyAPIVersion is the default Azure AI Content Safety REST API version.
	DefaultAzureContentSafetyAPIVersion = "2024-09-01"

	// DefaultAzureSeverityThreshold blocks Azure Content Safety categories with severity >= 4 on the 0..6 scale.
	DefaultAzureSeverityThreshold = 4

	azureMaxSeverity = 6.0
)

var defaultAzureCategories = []string{"Hate", "SelfHarm", "Sexual", "Violence"}

// AzureContentSafetyConfig configures the Azure AI Content Safety & Prompt Shields adapter.
type AzureContentSafetyConfig struct {
	Name                 string            `json:"name,omitempty" yaml:"name,omitempty"`
	Endpoint             string            `json:"endpoint" yaml:"endpoint"`
	APIKey               string            `json:"api_key" yaml:"api_key"`
	APIVersion           string            `json:"api_version,omitempty" yaml:"api_version,omitempty"`
	EnableTextAnalyze    *bool             `json:"enable_text_analyze,omitempty" yaml:"enable_text_analyze,omitempty"`
	EnablePromptShield   bool              `json:"enable_prompt_shield,omitempty" yaml:"enable_prompt_shield,omitempty"`
	Categories           []string          `json:"categories,omitempty" yaml:"categories,omitempty"`
	SeverityThreshold    int               `json:"severity_threshold,omitempty" yaml:"severity_threshold,omitempty"`
	CategoryThresholds   map[string]int    `json:"category_thresholds,omitempty" yaml:"category_thresholds,omitempty"`
	Action               string            `json:"action,omitempty" yaml:"action,omitempty"`
	Headers              map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration     `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode       `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	Phases               []Phase           `json:"phases,omitempty" yaml:"phases,omitempty"`
	AllowPrivateNetworks bool              `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// AzureContentSafetyGuardrail integrates Azure AI Content Safety Text Analyze
// (/contentsafety/text:analyze) and Prompt Shields (/contentsafety/text:shieldPrompt).
type AzureContentSafetyGuardrail struct {
	name               string
	analyzeURL         string
	shieldURL          string
	apiKey             string
	enableTextAnalyze  bool
	enablePromptShield bool
	categories         []string
	severityThreshold  int
	categoryThresholds map[string]int
	action             Action
	headers            map[string]string
	timeout            time.Duration
	failureMode        FailureMode
	phases             map[Phase]struct{}
	maxResponseBytes   int64
	transport          *http.Transport
	httpClient         *http.Client
}

type azureTextAnalyzeRequest struct {
	Text       string   `json:"text"`
	Categories []string `json:"categories,omitempty"`
	OutputType string   `json:"outputType,omitempty"`
}

type azureCategoryAnalysis struct {
	Category string `json:"category"`
	Severity int    `json:"severity"`
}

type azureTextAnalyzeResponse struct {
	CategoriesAnalysis []azureCategoryAnalysis `json:"categoriesAnalysis"`
}

type azureShieldPromptRequest struct {
	UserPrompt string   `json:"userPrompt"`
	Documents  []string `json:"documents,omitempty"`
}

type azureShieldAnalysis struct {
	AttackDetected bool `json:"attackDetected"`
}

type azureShieldPromptResponse struct {
	UserPromptAnalysis *azureShieldAnalysis  `json:"userPromptAnalysis,omitempty"`
	DocumentsAnalysis  []azureShieldAnalysis `json:"documentsAnalysis,omitempty"`
}

// NewAzureContentSafetyGuardrail validates cfg and creates an SSRF-hardened Azure Content Safety guardrail.
func NewAzureContentSafetyGuardrail(cfg AzureContentSafetyConfig) (*AzureContentSafetyGuardrail, error) {
	baseEndpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if baseEndpoint == "" {
		return nil, fmt.Errorf("%w: azure content safety endpoint is required", ErrInvalidConfig)
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: azure content safety api_key is required", ErrInvalidConfig)
	}
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, fmt.Errorf("%w: azure content safety api_key contains invalid control characters", ErrInvalidConfig)
	}

	enableText := true
	if cfg.EnableTextAnalyze != nil {
		enableText = *cfg.EnableTextAnalyze
	}
	enableShield := cfg.EnablePromptShield
	if !enableText && !enableShield {
		return nil, fmt.Errorf("%w: at least one of enable_text_analyze or enable_prompt_shield must be enabled", ErrInvalidConfig)
	}

	apiVersion := strings.TrimSpace(cfg.APIVersion)
	if apiVersion == "" {
		apiVersion = DefaultAzureContentSafetyAPIVersion
	}
	query := url.Values{}
	query.Set("api-version", apiVersion)

	analyzeURL := baseEndpoint + "/contentsafety/text:analyze?" + query.Encode()
	shieldURL := baseEndpoint + "/contentsafety/text:shieldPrompt?" + query.Encode()

	if _, err := ValidateWebhookURL(analyzeURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, err
	}
	if _, err := ValidateWebhookURL(shieldURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, err
	}

	if cfg.SeverityThreshold < 0 || cfg.SeverityThreshold > 7 {
		return nil, fmt.Errorf("%w: azure severity_threshold must be between 0 and 7", ErrInvalidConfig)
	}
	threshold := cfg.SeverityThreshold
	if threshold == 0 {
		threshold = DefaultAzureSeverityThreshold
	}

	catThresholds := make(map[string]int, len(cfg.CategoryThresholds))
	for k, v := range cfg.CategoryThresholds {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		if v < 0 || v > 7 {
			return nil, fmt.Errorf("%w: azure category threshold for %q must be between 0 and 7", ErrInvalidConfig, k)
		}
		catThresholds[key] = v
	}

	categories := make([]string, 0, len(cfg.Categories))
	for _, c := range cfg.Categories {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			categories = append(categories, trimmed)
		}
	}
	if len(categories) == 0 {
		categories = append([]string(nil), defaultAzureCategories...)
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
		name = "azure_content_safety"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	client, transport := newAdapterHTTPClient(timeout, cfg.AllowPrivateNetworks)

	return &AzureContentSafetyGuardrail{
		name:               name,
		analyzeURL:         analyzeURL,
		shieldURL:          shieldURL,
		apiKey:             apiKey,
		enableTextAnalyze:  enableText,
		enablePromptShield: enableShield,
		categories:         categories,
		severityThreshold:  threshold,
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
func (g *AzureContentSafetyGuardrail) Name() string {
	if g == nil {
		return "azure_content_safety"
	}
	return g.name
}

// FailureMode returns the configured error handling policy.
func (g *AzureContentSafetyGuardrail) FailureMode() FailureMode {
	if g == nil {
		return FailureModeClosed
	}
	return g.failureMode
}

// Close releases idle HTTP connections held by the Azure Content Safety transport.
func (g *AzureContentSafetyGuardrail) Close() error {
	if g == nil || g.transport == nil {
		return nil
	}
	g.transport.CloseIdleConnections()
	return nil
}

// Evaluate runs Prompt Shields (when enabled) and/or Text Analyze against input.Content.
func (g *AzureContentSafetyGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return handleAdapterFailure("azure_content_safety", FailureModeClosed, "azure content safety guardrail not initialized", fmt.Errorf("nil azure content safety guardrail"))
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	// Run Prompt Shields when enabled on pre-call inputs or when Prompt Shields is the sole mode.
	if g.enablePromptShield && (input.Phase == PhasePreCall || !g.enableTextAnalyze) {
		shieldRes, triggered, err := g.evaluatePromptShield(callCtx, input)
		if err != nil {
			return handleAdapterFailure(g.name, g.failureMode, "azure prompt shield request failed", err)
		}
		if triggered {
			return shieldRes, nil
		}
	}

	if !g.enableTextAnalyze {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	textRes, err := g.evaluateTextAnalyze(callCtx, input.Content)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "azure text analyze request failed", err)
	}
	return textRes, nil
}

func (g *AzureContentSafetyGuardrail) evaluatePromptShield(ctx context.Context, input EvaluationInput) (EvaluationResult, bool, error) {
	docs := extractShieldDocuments(input.Metadata)
	rawResp, err := g.postJSON(ctx, g.shieldURL, azureShieldPromptRequest{
		UserPrompt: input.Content,
		Documents:  docs,
	})
	if err != nil {
		return EvaluationResult{}, false, err
	}

	var parsed azureShieldPromptResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return EvaluationResult{}, false, fmt.Errorf("malformed prompt shield JSON: %w", err)
	}

	var attacks []string
	if parsed.UserPromptAnalysis != nil && parsed.UserPromptAnalysis.AttackDetected {
		attacks = append(attacks, "user_prompt_attack")
	}
	for i, doc := range parsed.DocumentsAnalysis {
		if doc.AttackDetected {
			attacks = append(attacks, fmt.Sprintf("document_%d_attack", i))
		}
	}

	if len(attacks) == 0 {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, false, nil
	}

	return EvaluationResult{
		Action:    g.action,
		Guardrail: g.name,
		Reason:    "azure prompt shield detected attack: " + strings.Join(attacks, ", "),
		Score:     1.0,
	}, true, nil
}

func (g *AzureContentSafetyGuardrail) evaluateTextAnalyze(ctx context.Context, content string) (EvaluationResult, error) {
	rawResp, err := g.postJSON(ctx, g.analyzeURL, azureTextAnalyzeRequest{
		Text:       content,
		Categories: g.categories,
		OutputType: "FourSeverityLevels",
	})
	if err != nil {
		return EvaluationResult{}, err
	}

	var parsed azureTextAnalyzeResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return EvaluationResult{}, fmt.Errorf("malformed text analyze JSON: %w", err)
	}

	var triggered []string
	maxScore := 0.0
	for _, cat := range parsed.CategoriesAnalysis {
		score := clampScore(float64(cat.Severity) / azureMaxSeverity)
		if score > maxScore {
			maxScore = score
		}
		threshold := g.severityThreshold
		if custom, ok := g.categoryThresholds[strings.ToLower(strings.TrimSpace(cat.Category))]; ok {
			threshold = custom
		}
		if cat.Severity >= threshold {
			triggered = append(triggered, fmt.Sprintf("%s(severity=%d)", cat.Category, cat.Severity))
		}
	}

	if len(triggered) == 0 {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: g.name,
			Score:     maxScore,
		}, nil
	}

	return EvaluationResult{
		Action:    g.action,
		Guardrail: g.name,
		Reason:    "azure content safety triggered: " + strings.Join(triggered, ", "),
		Score:     maxScore,
	}, nil
}

func (g *AzureContentSafetyGuardrail) postJSON(ctx context.Context, endpoint string, payload any) ([]byte, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode azure content safety payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create azure content safety request: %w", err)
	}
	for k, v := range g.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Ocp-Apim-Subscription-Key", g.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("azure content safety returned HTTP %d", resp.StatusCode)
	}
	return readBoundedBody(resp.Body, g.maxResponseBytes)
}

func extractShieldDocuments(meta map[string]string) []string {
	if len(meta) == 0 {
		return nil
	}
	var docs []string
	if raw, ok := meta["documents"]; ok && strings.TrimSpace(raw) != "" {
		var list []string
		if err := json.Unmarshal([]byte(raw), &list); err == nil {
			for _, d := range list {
				if d != "" {
					docs = append(docs, d)
				}
			}
		} else {
			docs = append(docs, raw)
		}
	}
	if doc, ok := meta["document"]; ok && doc != "" {
		docs = append(docs, doc)
	}
	return docs
}
