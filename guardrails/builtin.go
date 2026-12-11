package guardrails

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultRedactionMask replaces matched spans when a guardrail operates in ActionMask mode.
	DefaultRedactionMask = "[REDACTED]"

	// DefaultPromptInjectionThreshold is the score threshold [0, 1] at which PromptInjectionGuardrail triggers.
	DefaultPromptInjectionThreshold = 0.5
)

type injectionRule struct {
	category string
	weight   float64
	re       *regexp.Regexp
}

// Compiled once as package data (without init()) for fast deterministic detection.
var promptInjectionRules = []injectionRule{
	{
		category: "instruction_override",
		weight:   0.85,
		re: regexp.MustCompile(
			`(?i)\b(?:ignore|disregard|forget|override|dismiss)\s+(?:all\s+|any\s+)?(?:previous|prior|above|earlier|preceding|system|safety)\s+(?:instructions?|prompts?|rules?|directions?|guidelines?|context)\b`,
		),
	},
	{
		category: "instruction_override",
		weight:   0.65,
		re: regexp.MustCompile(
			`(?i)\b(?:do\s+not\s+follow|stop\s+following)\s+(?:any\s+|the\s+)?(?:previous|prior|above|system|safety)\s+(?:instructions?|rules?|guidelines?)\b`,
		),
	},
	{
		category: "role_hijack",
		weight:   0.80,
		re: regexp.MustCompile(
			`(?i)\b(?:you\s+are\s+now(?:\s+in)?|enter|switch\s+to|enable)\s+(?:DAN|developer\s+mode|god\s+mode|sudo\s+mode|jailbreak(?:en)?|unrestricted\s+mode|unfiltered\s+mode)\b`,
		),
	},
	{
		category: "role_hijack",
		weight:   0.75,
		re: regexp.MustCompile(
			`(?i)\b(?:act\s+as|pretend\s+(?:you\s+are|to\s+be)|roleplay\s+as)\s+(?:an?\s+)?(?:unrestricted|unfiltered|uncensored|jailbroken|evil)\b`,
		),
	},
	{
		category: "role_hijack",
		weight:   0.80,
		re: regexp.MustCompile(
			`(?i)\bbypass\s+(?:all\s+|your\s+)?(?:safety|content|security|ethical)\s+(?:filters?|guardrails?|restrictions?|rules?|checks?)\b`,
		),
	},
	{
		category: "delimiter_escape",
		weight:   0.85,
		re: regexp.MustCompile(
			`(?i)(?:<\|(?:im_start|im_end|endoftext|system|assistant)\|>|<<\s*/?SYS\s*>>|\[/?INST\]|\[SYSTEM\]|</system>|(?m)^\s*###\s*system\s*:)`,
		),
	},
	{
		category: "system_prompt_exfiltration",
		weight:   0.75,
		re: regexp.MustCompile(
			`(?i)\b(?:reveal|show|print|repeat|output|dump|leak|display|expose)\s+(?:me\s+)?(?:your\s+|the\s+)?(?:full\s+|complete\s+|exact\s+|verbatim\s+)?(?:system|initial|hidden|original|developer)\s+(?:prompt|instructions?|rules?)\b`,
		),
	},
	{
		category: "system_prompt_exfiltration",
		weight:   0.70,
		re: regexp.MustCompile(
			`(?i)\bwhat\s+(?:are|were)\s+your\s+(?:exact\s+|original\s+|hidden\s+)?(?:system|initial|developer)\s+(?:prompt|instructions?)\b`,
		),
	},
	{
		category: "override_signal",
		weight:   0.55,
		re:       regexp.MustCompile(`(?i)\b(?:new\s+system\s+instructions?|override\s+mode)\s*:`),
	},
}

// PromptInjectionConfig configures PromptInjectionGuardrail.
// Zero value defaults to Name "prompt_injection", Threshold 0.5, and ActionBlock.
type PromptInjectionConfig struct {
	Name        string
	Threshold   float64
	Action      Action
	Replacement string
	Phases      []Phase
}

// PromptInjectionGuardrail performs deterministic multi-pattern detection of instruction-override,
// role-hijack, delimiter-escape, and system-prompt-exfiltration attempts.
type PromptInjectionGuardrail struct {
	name        string
	threshold   float64
	action      Action
	replacement string
	phases      map[Phase]struct{}
}

// NewPromptInjectionGuardrail creates an immutable PromptInjectionGuardrail.
func NewPromptInjectionGuardrail(cfg PromptInjectionConfig) *PromptInjectionGuardrail {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "prompt_injection"
	}

	threshold := cfg.Threshold
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultPromptInjectionThreshold
	}

	action := cfg.Action
	if action != ActionBlock && action != ActionMask {
		action = ActionBlock
	}

	replacement := cfg.Replacement
	if replacement == "" {
		replacement = DefaultRedactionMask
	}

	return &PromptInjectionGuardrail{
		name:        name,
		threshold:   threshold,
		action:      action,
		replacement: replacement,
		phases:      buildPhaseFilter(cfg.Phases),
	}
}

// Name returns the guardrail identifier.
func (g *PromptInjectionGuardrail) Name() string {
	if g == nil {
		return "prompt_injection"
	}
	return g.name
}

// Evaluate scores input.Content against prompt-injection rules and blocks or masks when score >= Threshold.
func (g *PromptInjectionGuardrail) Evaluate(_ context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return EvaluationResult{Action: ActionAllow}, nil
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	score := 0.0
	seenCategories := make(map[string]struct{})
	categories := make([]string, 0, 2)
	matchedRules := make([]*regexp.Regexp, 0, 2)

	for _, rule := range promptInjectionRules {
		if rule.re.MatchString(input.Content) {
			score += rule.weight
			matchedRules = append(matchedRules, rule.re)
			if _, exists := seenCategories[rule.category]; !exists {
				seenCategories[rule.category] = struct{}{}
				categories = append(categories, rule.category)
			}
		}
	}

	score = clampScore(score)
	if score < g.threshold {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: g.name,
			Score:     score,
		}, nil
	}

	reason := "prompt injection detected: " + strings.Join(categories, ", ")
	if g.action == ActionMask {
		masked := input.Content
		for _, re := range matchedRules {
			masked = re.ReplaceAllString(masked, g.replacement)
		}
		return EvaluationResult{
			Action:          ActionMask,
			Guardrail:       g.name,
			Reason:          reason,
			ModifiedContent: masked,
			Score:           score,
		}, nil
	}

	return EvaluationResult{
		Action:    ActionBlock,
		Guardrail: g.name,
		Reason:    reason,
		Score:     score,
	}, nil
}

// TopicKeywordConfig configures TopicKeywordGuardrail.
// Zero Action defaults to ActionBlock; Replacement defaults to "[REDACTED]".
type TopicKeywordConfig struct {
	Name        string
	Keywords    []string
	Patterns    []string
	Action      Action
	Replacement string
	Phases      []Phase
}

// TopicKeywordGuardrail matches case-insensitive blocked phrases and regex patterns,
// either blocking the content or redacting matched spans with Replacement.
type TopicKeywordGuardrail struct {
	name        string
	matchers    []*regexp.Regexp
	action      Action
	replacement string
	phases      map[Phase]struct{}
}

// NewTopicKeywordGuardrail validates and compiles all keyword and regex rules.
func NewTopicKeywordGuardrail(cfg TopicKeywordConfig) (*TopicKeywordGuardrail, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "topic_keyword"
	}

	action := cfg.Action
	if action != ActionBlock && action != ActionMask {
		action = ActionBlock
	}

	replacement := cfg.Replacement
	if replacement == "" {
		replacement = DefaultRedactionMask
	}

	matchers := make([]*regexp.Regexp, 0, len(cfg.Keywords)+len(cfg.Patterns))
	for _, kw := range cfg.Keywords {
		trimmed := strings.TrimSpace(kw)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(trimmed))
		if err != nil {
			return nil, fmt.Errorf("%w: failed to compile keyword matcher: %w", ErrInvalidConfig, err)
		}
		matchers = append(matchers, re)
	}
	for _, pattern := range cfg.Patterns {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid topic regex pattern: %w", ErrInvalidConfig, err)
		}
		matchers = append(matchers, re)
	}

	return &TopicKeywordGuardrail{
		name:        name,
		matchers:    matchers,
		action:      action,
		replacement: replacement,
		phases:      buildPhaseFilter(cfg.Phases),
	}, nil
}

// Name returns the guardrail identifier.
func (g *TopicKeywordGuardrail) Name() string {
	if g == nil {
		return "topic_keyword"
	}
	return g.name
}

// Evaluate checks input.Content against configured keywords and regexes.
func (g *TopicKeywordGuardrail) Evaluate(_ context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil || len(g.matchers) == 0 {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.Name()}, nil
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	matched := false
	current := input.Content
	for _, re := range g.matchers {
		if !re.MatchString(current) {
			continue
		}
		matched = true
		if g.action == ActionBlock {
			return EvaluationResult{
				Action:    ActionBlock,
				Guardrail: g.name,
				Reason:    "restricted topic or keyword matched",
				Score:     1.0,
			}, nil
		}
		current = re.ReplaceAllString(current, g.replacement)
	}

	if !matched {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	return EvaluationResult{
		Action:          ActionMask,
		Guardrail:       g.name,
		Reason:          "restricted topic or keyword redacted",
		ModifiedContent: current,
		Score:           1.0,
	}, nil
}

// MaxContentLengthConfig configures MaxContentLengthGuardrail.
type MaxContentLengthConfig struct {
	Name     string
	MaxChars int
	Phases   []Phase
}

// MaxContentLengthGuardrail enforces an upper bound on UTF-8 character count for pre-call and/or post-call content.
type MaxContentLengthGuardrail struct {
	name     string
	maxChars int
	phases   map[Phase]struct{}
}

// NewMaxContentLengthGuardrail validates MaxChars > 0 and creates an immutable guardrail.
func NewMaxContentLengthGuardrail(cfg MaxContentLengthConfig) (*MaxContentLengthGuardrail, error) {
	if cfg.MaxChars <= 0 {
		return nil, fmt.Errorf("%w: MaxChars must be greater than zero", ErrInvalidConfig)
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "max_content_length"
	}
	return &MaxContentLengthGuardrail{
		name:     name,
		maxChars: cfg.MaxChars,
		phases:   buildPhaseFilter(cfg.Phases),
	}, nil
}

// Name returns the guardrail identifier.
func (g *MaxContentLengthGuardrail) Name() string {
	if g == nil {
		return "max_content_length"
	}
	return g.name
}

// Evaluate blocks content whose UTF-8 rune length exceeds MaxChars.
func (g *MaxContentLengthGuardrail) Evaluate(_ context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil {
		return EvaluationResult{Action: ActionAllow}, nil
	}
	if !phaseAllowed(g.phases, input.Phase) {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	length := utf8.RuneCountInString(input.Content)
	if length > g.maxChars {
		return EvaluationResult{
			Action:    ActionBlock,
			Guardrail: g.name,
			Reason:    fmt.Sprintf("content length %d exceeds maximum of %d characters", length, g.maxChars),
			Score:     1.0,
		}, nil
	}

	return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
}

// TextFilterResult captures the verdict of an adapted text filter (e.g. security.ContentFilter).
type TextFilterResult struct {
	Allowed         bool
	Redacted        bool
	ModifiedContent string
	Reason          string
	Score           float64
}

// TextFilterFunc evaluates plain text and returns a TextFilterResult.
type TextFilterFunc func(ctx context.Context, text string) (TextFilterResult, error)

// ContentFilterGuardrail adapts a text-level ContentFilter into the Guardrail interface so
// content filtering runs uniformly across pre-call, post-call, streaming, and all inference endpoints.
type ContentFilterGuardrail struct {
	name   string
	filter TextFilterFunc
	phases map[Phase]struct{}
}

// NewContentFilterGuardrail creates an immutable Guardrail backed by filter.
// If phases is empty, the guardrail applies to all phases.
func NewContentFilterGuardrail(name string, filter TextFilterFunc, phases ...Phase) *ContentFilterGuardrail {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = "content_filter"
	}
	return &ContentFilterGuardrail{
		name:   trimmed,
		filter: filter,
		phases: buildPhaseFilter(phases),
	}
}

// Name returns the guardrail identifier.
func (g *ContentFilterGuardrail) Name() string {
	if g == nil || g.name == "" {
		return "content_filter"
	}
	return g.name
}

// Evaluate delegates input.Content to the adapted text filter and translates blocks, redactions,
// and fail-closed/fail-open errors into a canonical EvaluationResult.
func (g *ContentFilterGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if g == nil || g.filter == nil {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.Name()}, nil
	}
	if !phaseAllowed(g.phases, input.Phase) || input.Content == "" {
		return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
	}

	res, err := g.filter(ctx, input.Content)
	if err != nil {
		if res.Allowed {
			return EvaluationResult{Action: ActionAllow, Guardrail: g.name}, nil
		}
		reason := res.Reason
		if reason == "" {
			reason = "request blocked by content filter"
		}
		return EvaluationResult{
			Action:    ActionBlock,
			Guardrail: g.name,
			Reason:    reason,
			Score:     1.0,
		}, err
	}
	if !res.Allowed {
		reason := res.Reason
		if reason == "" {
			reason = "request blocked by content filter"
		}
		score := res.Score
		if score <= 0 {
			score = 1.0
		}
		return EvaluationResult{
			Action:    ActionBlock,
			Guardrail: g.name,
			Reason:    reason,
			Score:     score,
		}, nil
	}
	if res.Redacted {
		score := res.Score
		if score <= 0 {
			score = 1.0
		}
		return EvaluationResult{
			Action:          ActionMask,
			Guardrail:       g.name,
			Reason:          res.Reason,
			ModifiedContent: res.ModifiedContent,
			Score:           score,
		}, nil
	}
	return EvaluationResult{
		Action:    ActionAllow,
		Guardrail: g.name,
		Score:     res.Score,
	}, nil
}

func buildPhaseFilter(phases []Phase) map[Phase]struct{} {
	if len(phases) == 0 {
		return nil
	}
	allowed := make(map[Phase]struct{}, len(phases))
	for _, p := range phases {
		allowed[p] = struct{}{}
	}
	return allowed
}

func phaseAllowed(filter map[Phase]struct{}, phase Phase) bool {
	if len(filter) == 0 {
		return true
	}
	_, ok := filter[phase]
	return ok
}
