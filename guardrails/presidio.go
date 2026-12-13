package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultPresidioLanguage is the default ISO 639-1 language sent to Presidio Analyzer.
	DefaultPresidioLanguage = "en"

	// DefaultPresidioScoreThreshold is the minimum confidence threshold for Presidio PII detections.
	DefaultPresidioScoreThreshold = 0.5
)

// PresidioConfig configures the Microsoft Presidio Analyzer/Anonymizer guardrail adapter.
type PresidioConfig struct {
	Name                 string            `json:"name,omitempty" yaml:"name,omitempty"`
	AnalyzerURL          string            `json:"analyzer_url" yaml:"analyzer_url"`
	AnonymizerURL        string            `json:"anonymizer_url,omitempty" yaml:"anonymizer_url,omitempty"`
	Language             string            `json:"language,omitempty" yaml:"language,omitempty"`
	Entities             []string          `json:"entities,omitempty" yaml:"entities,omitempty"`
	ScoreThreshold       float64           `json:"score_threshold,omitempty" yaml:"score_threshold,omitempty"`
	Action               string            `json:"action,omitempty" yaml:"action,omitempty"`
	Replacement          string            `json:"replacement,omitempty" yaml:"replacement,omitempty"`
	Headers              map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration     `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode       `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	Phases               []Phase           `json:"phases,omitempty" yaml:"phases,omitempty"`
	AllowPrivateNetworks bool              `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// PresidioGuardrail integrates Microsoft Presidio Analyzer and Anonymizer services
// with SSRF-hardened HTTP calls and deterministic local span masking fallback.
type PresidioGuardrail struct {
	name             string
	analyzeEndpoint  string
	anonymizeURL     string
	language         string
	entities         []string
	scoreThreshold   float64
	action           Action
	replacement      string
	headers          map[string]string
	timeout          time.Duration
	failureMode      FailureMode
	phases           map[Phase]struct{}
	maxResponseBytes int64
	transport        *http.Transport
	httpClient       *http.Client
}

type presidioAnalyzeRequest struct {
	Text           string   `json:"text"`
	Language       string   `json:"language"`
	Entities       []string `json:"entities,omitempty"`
	ScoreThreshold float64  `json:"score_threshold"`
}

type presidioRecognizerResult struct {
	EntityType string  `json:"entity_type"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Score      float64 `json:"score"`
}

type presidioAnonymizeRequest struct {
	Text            string                     `json:"text"`
	AnalyzerResults []presidioRecognizerResult `json:"analyzer_results"`
}

type presidioAnonymizeResponse struct {
	Text string `json:"text"`
}

// NewPresidioGuardrail validates cfg and builds an SSRF-hardened Microsoft Presidio guardrail.
func NewPresidioGuardrail(cfg PresidioConfig) (*PresidioGuardrail, error) {
	analyzerBase := strings.TrimRight(strings.TrimSpace(cfg.AnalyzerURL), "/")
	if analyzerBase == "" {
		return nil, fmt.Errorf("%w: presidio analyzer_url is required", ErrInvalidConfig)
	}
	analyzeEndpoint := analyzerBase + "/analyze"
	if _, err := ValidateWebhookURL(analyzeEndpoint, cfg.AllowPrivateNetworks); err != nil {
		return nil, err
	}

	var anonymizeEndpoint string
	if rawAnon := strings.TrimRight(strings.TrimSpace(cfg.AnonymizerURL), "/"); rawAnon != "" {
		anonymizeEndpoint = rawAnon + "/anonymize"
		if _, err := ValidateWebhookURL(anonymizeEndpoint, cfg.AllowPrivateNetworks); err != nil {
			return nil, err
		}
	}

	action, err := parseAdapterAction(cfg.Action, true)
	if err != nil {
		return nil, err
	}

	if cfg.ScoreThreshold < 0 || cfg.ScoreThreshold > 1 {
		return nil, fmt.Errorf("%w: presidio score_threshold must be within [0, 1]", ErrInvalidConfig)
	}
	threshold := cfg.ScoreThreshold
	if threshold == 0 {
		threshold = DefaultPresidioScoreThreshold
	}

	headers, err := sanitizeAdapterHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "presidio"
	}
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" {
		lang = DefaultPresidioLanguage
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	entities := make([]string, 0, len(cfg.Entities))
	for _, e := range cfg.Entities {
		if trimmed := strings.TrimSpace(e); trimmed != "" {
			entities = append(entities, trimmed)
		}
	}

	client, transport := newAdapterHTTPClient(timeout, cfg.AllowPrivateNetworks)

	return &PresidioGuardrail{
		name:             name,
		analyzeEndpoint:  analyzeEndpoint,
		anonymizeURL:     anonymizeEndpoint,
		language:         lang,
		entities:         entities,
		scoreThreshold:   threshold,
		action:           action,
		replacement:      cfg.Replacement,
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
func (g *PresidioGuardrail) Name() string {
	if g == nil {
		return "presidio"
	}
	return g.name
}

// FailureMode returns the configured error handling policy.
func (g *PresidioGuardrail) FailureMode() FailureMode {
	if g == nil {
		return FailureModeClosed
	}
	return g.failureMode
}

// Close releases idle HTTP connections held by the Presidio transport.
func (g *PresidioGuardrail) Close() error {
	if g == nil || g.transport == nil {
		return nil
	}
	g.transport.CloseIdleConnections()
	return nil
}

// Evaluate calls Presidio /analyze and, when PII entities are detected, either anonymizes
// (via /anonymize or deterministic local span masking) or returns ActionBlock / ActionFlag.
func (g *PresidioGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return handleAdapterFailure("presidio", FailureModeClosed, "presidio guardrail not initialized", fmt.Errorf("nil presidio guardrail"))
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	analyzeReq := presidioAnalyzeRequest{
		Text:           input.Content,
		Language:       g.language,
		Entities:       g.entities,
		ScoreThreshold: g.scoreThreshold,
	}
	rawResp, err := g.postJSON(callCtx, g.analyzeEndpoint, analyzeReq)
	if err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "presidio analyzer request failed", err)
	}

	var findings []presidioRecognizerResult
	if err := json.Unmarshal(rawResp, &findings); err != nil {
		return handleAdapterFailure(g.name, g.failureMode, "presidio analyzer returned malformed JSON", err)
	}

	filtered := make([]presidioRecognizerResult, 0, len(findings))
	entityTypes := make([]string, 0, len(findings))
	maxScore := 0.0
	for _, f := range findings {
		if f.Score < g.scoreThreshold {
			continue
		}
		filtered = append(filtered, f)
		if f.EntityType != "" {
			entityTypes = append(entityTypes, f.EntityType)
		}
		if f.Score > maxScore {
			maxScore = f.Score
		}
	}

	if len(filtered) == 0 {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	uniqueTypes := sortedUniqueStrings(entityTypes)
	reason := "presidio detected PII"
	if len(uniqueTypes) > 0 {
		reason = "presidio detected PII entities: " + strings.Join(uniqueTypes, ", ")
	}

	if g.action == ActionMask {
		var masked string
		if g.anonymizeURL != "" {
			anonRaw, anonErr := g.postJSON(callCtx, g.anonymizeURL, presidioAnonymizeRequest{
				Text:            input.Content,
				AnalyzerResults: filtered,
			})
			if anonErr != nil {
				return handleAdapterFailure(g.name, g.failureMode, "presidio anonymizer request failed", anonErr)
			}
			var anonResp presidioAnonymizeResponse
			if unmarshalErr := json.Unmarshal(anonRaw, &anonResp); unmarshalErr != nil {
				return handleAdapterFailure(g.name, g.failureMode, "presidio anonymizer returned malformed JSON", unmarshalErr)
			}
			masked = anonResp.Text
		} else {
			masked = maskPresidioSpansLocally(input.Content, filtered, g.replacement)
		}
		return EvaluationResult{
			Action:          ActionMask,
			Guardrail:       g.name,
			Reason:          reason,
			ModifiedContent: masked,
			Score:           clampScore(maxScore),
		}, nil
	}

	return EvaluationResult{
		Action:    g.action,
		Guardrail: g.name,
		Reason:    reason,
		Score:     clampScore(maxScore),
	}, nil
}

func (g *PresidioGuardrail) postJSON(ctx context.Context, endpoint string, payload any) ([]byte, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode presidio payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create presidio request: %w", err)
	}
	for k, v := range g.headers {
		req.Header.Set(k, v)
	}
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
		return nil, fmt.Errorf("presidio endpoint returned HTTP %d", resp.StatusCode)
	}
	return readBoundedBody(resp.Body, g.maxResponseBytes)
}

// maskPresidioSpansLocally replaces detected rune spans deterministically without a remote anonymizer.
// Overlapping spans are resolved deterministically by preferring earlier starts, higher scores, and longer spans.
func maskPresidioSpansLocally(content string, findings []presidioRecognizerResult, customReplacement string) string {
	runes := []rune(content)
	n := len(runes)
	if n == 0 || len(findings) == 0 {
		return content
	}

	valid := make([]presidioRecognizerResult, 0, len(findings))
	for _, f := range findings {
		start := f.Start
		end := f.End
		if start < 0 {
			start = 0
		}
		if end > n {
			end = n
		}
		if start >= end {
			continue
		}
		f.Start = start
		f.End = end
		valid = append(valid, f)
	}
	if len(valid) == 0 {
		return content
	}

	sort.Slice(valid, func(i, j int) bool {
		if valid[i].Start != valid[j].Start {
			return valid[i].Start < valid[j].Start
		}
		if valid[i].Score != valid[j].Score {
			return valid[i].Score > valid[j].Score
		}
		if valid[i].End != valid[j].End {
			return valid[i].End > valid[j].End
		}
		return valid[i].EntityType < valid[j].EntityType
	})

	selected := make([]presidioRecognizerResult, 0, len(valid))
	lastEnd := 0
	for _, span := range valid {
		if span.Start < lastEnd {
			continue
		}
		selected = append(selected, span)
		lastEnd = span.End
	}

	var b strings.Builder
	b.Grow(len(content))
	cursor := 0
	for _, span := range selected {
		if span.Start > cursor {
			b.WriteString(string(runes[cursor:span.Start]))
		}
		if customReplacement != "" {
			b.WriteString(customReplacement)
		} else if span.EntityType != "" {
			b.WriteByte('<')
			b.WriteString(span.EntityType)
			b.WriteByte('>')
		} else {
			b.WriteString(DefaultRedactionMask)
		}
		cursor = span.End
	}
	if cursor < n {
		b.WriteString(string(runes[cursor:]))
	}
	return b.String()
}
