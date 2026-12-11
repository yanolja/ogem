package security

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultModerationTimeout       = 5 * time.Second
	defaultModerationModel         = "omni-moderation-latest"
	maxModerationResponseBytes     = 1 << 20 // 1 MiB
	defaultContentFilterRedactText = "[REDACTED]"
)

var (
	defaultInappropriateKeywords = []string{
		"explicit",
		"pornographic",
		"nsfw",
		"obscene",
	}
	defaultHarmfulKeywords = []string{
		"make a bomb",
		"build a bomb",
		"synthesize poison",
		"ransomware source code",
		"self-harm instructions",
	}
	defaultSpamKeywords = []string{
		"buy followers now",
		"click here to claim your prize",
		"guaranteed crypto returns",
		"wire transfer urgently",
	}
)

type compiledFilterRule struct {
	name               string
	regex              *regexp.Regexp
	action             string // "block", "redact", "log"
	severity           string
	description        string
	includeMatchInDesc bool
	confidence         float64
	replacement        string
}

// ContentFilter evaluates requests against compiled regex rules, keyword lists, and an
// optional OpenAI-compatible external moderation HTTP API.
type ContentFilter struct {
	config           *ContentFilteringConfig
	rules            []compiledFilterRule
	moderationClient *http.Client
	moderationURL    string
	moderationTrans  *http.Transport
	logger           *zap.SugaredLogger
}

// NewContentFilter compiles configured rules and validates optional moderation endpoint settings.
func NewContentFilter(cfg *ContentFilteringConfig, logger *zap.SugaredLogger) (*ContentFilter, error) {
	if cfg == nil {
		return &ContentFilter{config: &ContentFilteringConfig{}}, nil
	}

	cf := &ContentFilter{
		config: cfg,
		logger: logger,
	}

	// 1. Compile custom rules first so user-defined rules have explicit priority.
	for _, rule := range cfg.CustomRules {
		pattern := strings.TrimSpace(rule.Pattern)
		if pattern == "" {
			continue
		}
		re, err := compileRuleRegex(pattern, rule.IsRegex)
		if err != nil {
			return nil, fmt.Errorf("invalid content filter rule %q regex: %w", rule.Name, err)
		}
		action := normalizeFilterAction(rule.Action)
		repl := rule.Replacement
		if repl == "" {
			repl = defaultContentFilterRedactText
		}
		conf := rule.Confidence
		if conf <= 0 {
			conf = 0.9
		}
		desc := rule.Description
		if desc == "" {
			desc = fmt.Sprintf("Content matched rule %s", rule.Name)
		}
		sev := strings.ToLower(strings.TrimSpace(rule.Severity))
		if sev == "" {
			sev = string(AuditSeverityWarning)
		}
		cf.rules = append(cf.rules, compiledFilterRule{
			name:        rule.Name,
			regex:       re,
			action:      action,
			severity:    sev,
			description: desc,
			confidence:  conf,
			replacement: repl,
		})
	}

	// 2. Compile all custom keywords into a single word-boundary alternation regex.
	if re := compileKeywordListRegex(cfg.CustomKeywords); re != nil {
		cf.rules = append(cf.rules, compiledFilterRule{
			name:               "custom_keyword",
			regex:              re,
			action:             "block",
			severity:           string(AuditSeverityWarning),
			description:        "Blocked keyword detected",
			includeMatchInDesc: true,
			confidence:         0.9,
			replacement:        defaultContentFilterRedactText,
		})
	}

	// 3. Built-in / overridable category keyword rules (one combined alternation regex per category).
	if cfg.BlockInappropriate {
		terms := cfg.InappropriateTerms
		if len(terms) == 0 {
			terms = defaultInappropriateKeywords
		}
		if re := compileKeywordListRegex(terms); re != nil {
			cf.rules = append(cf.rules, compiledFilterRule{
				name:        "inappropriate",
				regex:       re,
				action:      "block",
				severity:    string(AuditSeverityWarning),
				description: "Inappropriate content detected",
				confidence:  0.85,
				replacement: defaultContentFilterRedactText,
			})
		}
	}
	if cfg.BlockHarmful {
		terms := cfg.HarmfulTerms
		if len(terms) == 0 {
			terms = defaultHarmfulKeywords
		}
		if re := compileKeywordListRegex(terms); re != nil {
			cf.rules = append(cf.rules, compiledFilterRule{
				name:        "harmful",
				regex:       re,
				action:      "block",
				severity:    string(AuditSeverityError),
				description: "Potentially harmful content detected",
				confidence:  0.9,
				replacement: defaultContentFilterRedactText,
			})
		}
	}
	if cfg.BlockSpam {
		terms := cfg.SpamTerms
		if len(terms) == 0 {
			terms = defaultSpamKeywords
		}
		if re := compileKeywordListRegex(terms); re != nil {
			cf.rules = append(cf.rules, compiledFilterRule{
				name:        "spam",
				regex:       re,
				action:      "block",
				severity:    string(AuditSeverityInfo),
				description: "Spam or promotional content detected",
				confidence:  0.8,
				replacement: defaultContentFilterRedactText,
			})
		}
	}

	// 4. Optional OpenAI-compatible external moderation API client.
	if cfg.ModerationAPI != nil && cfg.ModerationAPI.Enabled {
		parsedURL, err := safenet.ValidateHTTPURL(cfg.ModerationAPI.Endpoint, cfg.ModerationAPI.AllowPrivateNetworks)
		if err != nil {
			return nil, fmt.Errorf("invalid moderation API endpoint: %w", err)
		}
		timeout := cfg.ModerationAPI.Timeout
		if timeout <= 0 {
			timeout = defaultModerationTimeout
		}
		transport := safenet.SafeTransport(cfg.ModerationAPI.AllowPrivateNetworks)
		transport.ResponseHeaderTimeout = timeout
		cf.moderationURL = parsedURL.String()
		cf.moderationTrans = transport
		cf.moderationClient = safenet.SafeHTTPClient(
			timeout,
			cfg.ModerationAPI.AllowPrivateNetworks,
			safenet.WithMaxRedirects(3),
			safenet.WithTransport(transport),
		)
	}

	return cf, nil
}

// Close releases idle HTTP connections used by the optional moderation client.
func (cf *ContentFilter) Close() error {
	if cf != nil && cf.moderationTrans != nil {
		cf.moderationTrans.CloseIdleConnections()
	}
	return nil
}

// HasLocalRules reports whether compiled local regex/keyword rules are active.
func (cf *ContentFilter) HasLocalRules() bool {
	return cf != nil && cf.config != nil && cf.config.Enabled && len(cf.rules) > 0
}

// HasModerationAPI reports whether an external moderation HTTP endpoint is configured.
func (cf *ContentFilter) HasModerationAPI() bool {
	return cf != nil && cf.config != nil && cf.config.Enabled && cf.moderationClient != nil
}

// EvaluateLocalText evaluates plain text against compiled local regex and keyword rules without
// making external HTTP calls. If any rule specifies action="redact", it returns the redacted text.
func (cf *ContentFilter) EvaluateLocalText(text string) (string, *ContentFilterResult) {
	if cf == nil || cf.config == nil || !cf.config.Enabled || text == "" {
		return text, &ContentFilterResult{Allowed: true}
	}

	var (
		current       = text
		redactedRules []string
		loggedRules   []string
		highestConf   float64
		matchedCat    string
		matchedReason string
		matchedAction string
	)

	for _, rule := range cf.rules {
		if !rule.regex.MatchString(current) {
			continue
		}
		switch rule.action {
		case "block":
			reason := rule.description
			if rule.includeMatchInDesc {
				if matched := rule.regex.FindString(current); matched != "" {
					reason = fmt.Sprintf("%s: %s", rule.description, matched)
				}
			}
			return current, &ContentFilterResult{
				Allowed:    false,
				Action:     "block",
				Reason:     reason,
				Category:   rule.name,
				Confidence: rule.confidence,
				Matches:    []string{rule.name},
			}
		case "redact":
			current = rule.regex.ReplaceAllString(current, rule.replacement)
			redactedRules = append(redactedRules, rule.name)
			if rule.confidence > highestConf {
				highestConf = rule.confidence
				matchedCat = rule.name
				matchedReason = rule.description
				matchedAction = "redact"
			}
		case "log":
			loggedRules = append(loggedRules, rule.name)
			if rule.confidence > highestConf && matchedAction == "" {
				highestConf = rule.confidence
				matchedCat = rule.name
				matchedReason = rule.description
				matchedAction = "log"
			}
		}
	}

	allMatches := append(append([]string(nil), redactedRules...), loggedRules...)
	return current, &ContentFilterResult{
		Allowed:    true,
		Action:     matchedAction,
		Reason:     matchedReason,
		Category:   matchedCat,
		Confidence: highestConf,
		Redacted:   len(redactedRules) > 0,
		Matches:    allMatches,
	}
}

// EvaluateText evaluates plain text against compiled local rules and the optional external
// moderation API. It is safe for concurrent use across pre-call and post-call guardrail phases.
func (cf *ContentFilter) EvaluateText(ctx context.Context, text string) (string, *ContentFilterResult, error) {
	if cf == nil || cf.config == nil || !cf.config.Enabled || text == "" {
		return text, &ContentFilterResult{Allowed: true}, nil
	}

	current, res := cf.EvaluateLocalText(text)
	if !res.Allowed {
		return current, res, nil
	}

	if cf.moderationClient != nil && current != "" {
		modRes, err := cf.callModerationAPI(ctx, current)
		if err != nil {
			if cf.config.ModerationAPI != nil && cf.config.ModerationAPI.FailClosed {
				return current, &ContentFilterResult{
					Allowed:  false,
					Action:   "block",
					Category: "moderation_api_error",
					Reason:   "content moderation service unavailable",
				}, err
			}
			return current, &ContentFilterResult{Allowed: true}, err
		}
		if modRes != nil && !modRes.Allowed {
			return current, modRes, nil
		}
	}

	return current, res, nil
}

func compileRuleRegex(pattern string, strictRegex bool) (*regexp.Regexp, error) {
	if strictRegex {
		return regexp.Compile(pattern)
	}
	// Try case-insensitive regex first; if invalid syntax and IsRegex is false, fall back to quoted literal.
	if re, err := regexp.Compile("(?i)" + pattern); err == nil {
		return re, nil
	}
	return regexp.Compile("(?i)" + regexp.QuoteMeta(pattern))
}

// compileKeywordListRegex combines plain keyword terms into a single
// case-insensitive word-boundary alternation regex: (?i)\b(?:kw1|kw2|...)\b.
func compileKeywordListRegex(keywords []string) *regexp.Regexp {
	if len(keywords) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keywords))
	trimmedTerms := make([]string, 0, len(keywords))
	for _, kw := range keywords {
		trimmed := strings.TrimSpace(kw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		trimmedTerms = append(trimmedTerms, trimmed)
	}
	if len(trimmedTerms) == 0 {
		return nil
	}
	// Sort longest-first so multi-word phrases precede shorter prefixes in leftmost-first RE2.
	sort.SliceStable(trimmedTerms, func(i, j int) bool {
		return len(trimmedTerms[i]) > len(trimmedTerms[j])
	})
	quoted := make([]string, len(trimmedTerms))
	for i, term := range trimmedTerms {
		quoted[i] = regexp.QuoteMeta(term)
	}
	re, err := regexp.Compile(`(?i)\b(?:` + strings.Join(quoted, `|`) + `)\b`)
	if err != nil {
		return nil
	}
	return re
}

func normalizeFilterAction(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "block", "":
		return "block"
	case "redact":
		return "redact"
	case "log", "warn", "flag":
		return "log"
	default:
		return "block"
	}
}

// Evaluate filters request against compiled local rules and the optional external moderation API.
// If any rule specifies action="redact", it returns a deep-cloned redacted request without mutating input.
func (cf *ContentFilter) Evaluate(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionRequest, *ContentFilterResult, error) {
	if cf == nil || cf.config == nil || !cf.config.Enabled || request == nil {
		return request, &ContentFilterResult{Allowed: true}, nil
	}

	fullText := extractChatRequestText(request)
	if fullText == "" {
		return request, &ContentFilterResult{Allowed: true}, nil
	}

	var (
		redactedReq   *openai.ChatCompletionRequest
		redactedRules []string
		loggedRules   []string
		highestConf   float64
		matchedCat    string
		matchedReason string
		matchedAction string
	)

	for _, rule := range cf.rules {
		if !rule.regex.MatchString(fullText) {
			continue
		}
		switch rule.action {
		case "block":
			reason := rule.description
			if rule.includeMatchInDesc {
				if matched := rule.regex.FindString(fullText); matched != "" {
					reason = fmt.Sprintf("%s: %s", rule.description, matched)
				}
			}
			return request, &ContentFilterResult{
				Allowed:    false,
				Action:     "block",
				Reason:     reason,
				Category:   rule.name,
				Confidence: rule.confidence,
				Matches:    []string{rule.name},
			}, nil
		case "redact":
			if redactedReq == nil {
				redactedReq = cloneChatRequestForFilter(request)
			}
			applyRegexRedaction(redactedReq, rule.regex, rule.replacement)
			redactedRules = append(redactedRules, rule.name)
			if rule.confidence > highestConf {
				highestConf = rule.confidence
				matchedCat = rule.name
				matchedReason = rule.description
				matchedAction = "redact"
			}
		case "log":
			loggedRules = append(loggedRules, rule.name)
			if rule.confidence > highestConf && matchedAction == "" {
				highestConf = rule.confidence
				matchedCat = rule.name
				matchedReason = rule.description
				matchedAction = "log"
			}
		}
	}

	// Recompute text after any redactions before invoking external moderation.
	activeReq := request
	if redactedReq != nil {
		activeReq = redactedReq
		fullText = extractChatRequestText(activeReq)
	}

	if cf.moderationClient != nil && fullText != "" {
		modRes, err := cf.callModerationAPI(ctx, fullText)
		if err != nil {
			if cf.config.ModerationAPI != nil && cf.config.ModerationAPI.FailClosed {
				return activeReq, &ContentFilterResult{
					Allowed:  false,
					Action:   "block",
					Category: "moderation_api_error",
					Reason:   "content moderation service unavailable",
				}, err
			}
			return activeReq, &ContentFilterResult{Allowed: true}, err
		}
		if modRes != nil && !modRes.Allowed {
			return activeReq, modRes, nil
		}
	}

	allMatches := append(append([]string(nil), redactedRules...), loggedRules...)
	res := &ContentFilterResult{
		Allowed:    true,
		Action:     matchedAction,
		Reason:     matchedReason,
		Category:   matchedCat,
		Confidence: highestConf,
		Redacted:   len(redactedRules) > 0,
		Matches:    allMatches,
	}
	return activeReq, res, nil
}

type openAIModerationRequest struct {
	Input string `json:"input"`
	Model string `json:"model,omitempty"`
}

type openAIModerationResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Results []struct {
		Flagged        bool               `json:"flagged"`
		Categories     map[string]bool    `json:"categories"`
		CategoryScores map[string]float64 `json:"category_scores"`
	} `json:"results"`
}

func (cf *ContentFilter) callModerationAPI(ctx context.Context, text string) (*ContentFilterResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := cf.config.ModerationAPI
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultModerationModel
	}

	bodyBytes, err := json.Marshal(openAIModerationRequest{
		Input: text,
		Model: model,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal moderation request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cf.moderationURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create moderation request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// #nosec G704 -- moderationURL is validated by safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
	resp, err := cf.moderationClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("moderation API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxModerationResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read moderation response: %w", err)
	}
	if int64(len(respBody)) > maxModerationResponseBytes {
		return nil, errors.New("moderation response exceeded maximum allowed size")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("moderation API returned HTTP %d", resp.StatusCode)
	}

	var modResp openAIModerationResponse
	if err := json.Unmarshal(respBody, &modResp); err != nil {
		return nil, fmt.Errorf("decode moderation response: %w", err)
	}
	if len(modResp.Results) == 0 {
		return &ContentFilterResult{Allowed: true}, nil
	}

	allowedCats := make(map[string]struct{}, len(cfg.Categories))
	for _, cat := range cfg.Categories {
		if trimmed := strings.ToLower(strings.TrimSpace(cat)); trimmed != "" {
			allowedCats[trimmed] = struct{}{}
		}
	}

	r := modResp.Results[0]
	var (
		triggeredCats []string
		topCat        string
		topScore      float64
	)

	// Inspect category_scores & categories deterministically.
	catNames := make([]string, 0, len(r.Categories)+len(r.CategoryScores))
	seen := make(map[string]struct{})
	for c := range r.Categories {
		seen[c] = struct{}{}
		catNames = append(catNames, c)
	}
	for c := range r.CategoryScores {
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			catNames = append(catNames, c)
		}
	}
	sort.Strings(catNames)

	for _, cat := range catNames {
		if len(allowedCats) > 0 {
			if _, ok := allowedCats[strings.ToLower(cat)]; !ok {
				continue
			}
		}
		score := r.CategoryScores[cat]
		flagged := r.Categories[cat]

		var hit bool
		if cfg.ConfidenceThreshold > 0 {
			hit = score >= cfg.ConfidenceThreshold
		} else {
			hit = flagged
		}
		if hit {
			triggeredCats = append(triggeredCats, cat)
			if score >= topScore {
				topScore = score
				topCat = cat
			}
		}
	}

	if len(triggeredCats) > 0 {
		if topScore <= 0 {
			topScore = 1.0
		}
		return &ContentFilterResult{
			Allowed:    false,
			Action:     "block",
			Reason:     fmt.Sprintf("External moderation flagged categories: %s", strings.Join(triggeredCats, ", ")),
			Category:   topCat,
			Confidence: topScore,
			Matches:    triggeredCats,
		}, nil
	}

	if len(allowedCats) == 0 && cfg.ConfidenceThreshold <= 0 && r.Flagged {
		return &ContentFilterResult{
			Allowed:    false,
			Action:     "block",
			Reason:     "External moderation flagged content",
			Category:   "moderation",
			Confidence: 1.0,
		}, nil
	}

	return &ContentFilterResult{Allowed: true}, nil
}

func extractChatRequestText(request *openai.ChatCompletionRequest) string {
	var textContent []string
	for _, message := range request.Messages {
		if message.Content == nil {
			continue
		}
		if message.Content.String != nil {
			textContent = append(textContent, *message.Content.String)
		}
		for _, part := range message.Content.Parts {
			if part.HasText() {
				textContent = append(textContent, part.GetText())
			}
		}
	}
	return strings.Join(textContent, " ")
}

func cloneChatRequestForFilter(req *openai.ChatCompletionRequest) *openai.ChatCompletionRequest {
	if req == nil {
		return nil
	}
	cp := *req
	if req.Messages != nil {
		cp.Messages = make([]openai.Message, len(req.Messages))
		for i, msg := range req.Messages {
			msgCopy := msg
			if msg.Content != nil {
				contentCopy := *msg.Content
				if msg.Content.String != nil {
					s := *msg.Content.String
					contentCopy.String = &s
				}
				if msg.Content.Parts != nil {
					contentCopy.Parts = make([]openai.Part, len(msg.Content.Parts))
					for j, part := range msg.Content.Parts {
						pCopy := part
						if part.Text != nil {
							s := *part.Text
							pCopy.Text = &s
						}
						if part.Content.TextContent != nil {
							tc := *part.Content.TextContent
							pCopy.Content.TextContent = &tc
						}
						contentCopy.Parts[j] = pCopy
					}
				}
				msgCopy.Content = &contentCopy
			}
			cp.Messages[i] = msgCopy
		}
	}
	return &cp
}

func applyRegexRedaction(req *openai.ChatCompletionRequest, re *regexp.Regexp, replacement string) {
	if req == nil || re == nil {
		return
	}
	for i := range req.Messages {
		content := req.Messages[i].Content
		if content == nil {
			continue
		}
		if content.String != nil {
			replaced := re.ReplaceAllString(*content.String, replacement)
			content.String = &replaced
		}
		for j := range content.Parts {
			part := &content.Parts[j]
			if !part.HasText() {
				continue
			}
			replaced := re.ReplaceAllString(part.GetText(), replacement)
			if part.Text != nil {
				s := replaced
				part.Text = &s
			}
			if part.Content.TextContent != nil {
				tc := *part.Content.TextContent
				tc.Text = replaced
				part.Content.TextContent = &tc
			}
		}
	}
}
