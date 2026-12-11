package routing

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/provider"
)

// ErrorClass classifies upstream LLM errors for intelligent fallback routing,
// session-affinity rebind decisions, and health/cooldown isolation.
type ErrorClass string

const (
	ErrorClassContextWindow ErrorClass = "context_window"
	ErrorClassContentPolicy ErrorClass = "content_policy"
	ErrorClassRateLimit     ErrorClass = "rate_limit"
	ErrorClassQuota         ErrorClass = "quota"
	ErrorClassOverload      ErrorClass = "overload"
	ErrorClassRequestScoped ErrorClass = "request_scoped"
	ErrorClassAuth          ErrorClass = "auth"
	ErrorClassUnknown       ErrorClass = "unknown"
)

// ShouldTripHealth reports whether an error class represents an endpoint/account
// availability problem that should trip cooldowns or circuit breakers.
// Request-scoped errors (invalid params, context window overflow, content policy
// moderation) are properties of the caller's request and MUST NOT penalize the
// upstream endpoint or account.
func ShouldTripHealth(class ErrorClass) bool {
	switch class {
	case ErrorClassRequestScoped, ErrorClassContextWindow, ErrorClassContentPolicy:
		return false
	default:
		return true
	}
}

// ErrorClassifier classifies errors using precompiled request-scoped error regexes
// in addition to structured provider.HTTPStatusError codes and status classes.
type ErrorClassifier struct {
	requestScoped []*regexp.Regexp
}

// NewErrorClassifier compiles requestScopedPatterns into an ErrorClassifier.
// Invalid regex patterns fail explicitly so misconfiguration is caught at load time.
func NewErrorClassifier(requestScopedPatterns []string) (*ErrorClassifier, error) {
	compiled := make([]*regexp.Regexp, 0, len(requestScopedPatterns))
	for _, raw := range requestScopedPatterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("invalid request_scoped_errors regex %q: %w", p, err)
		}
		compiled = append(compiled, re)
	}
	return &ErrorClassifier{requestScoped: compiled}, nil
}

// Classify returns the canonical ErrorClass for err.
// Errors matching any configured RequestScopedErrors regex always return
// ErrorClassRequestScoped so they never trip endpoint cooldowns or breakers.
func (c *ErrorClassifier) Classify(err error) ErrorClass {
	if err == nil {
		return ErrorClassUnknown
	}
	errMsg := err.Error()

	var statusErr *provider.HTTPStatusError
	hasStatus := errors.As(err, &statusErr) && statusErr != nil

	// 1. User-configured request-scoped regexes take highest precedence so operators
	// can exclude known client-induced upstream messages from tripping health checks.
	if c != nil && len(c.requestScoped) > 0 {
		for _, re := range c.requestScoped {
			if re.MatchString(errMsg) {
				return ErrorClassRequestScoped
			}
			if hasStatus {
				if (statusErr.Message != "" && re.MatchString(statusErr.Message)) ||
					(statusErr.Code != "" && re.MatchString(statusErr.Code)) ||
					(statusErr.Type != "" && re.MatchString(statusErr.Type)) {
					return ErrorClassRequestScoped
				}
			}
		}
	}

	return classifyBuiltIn(errMsg, statusErr, hasStatus)
}

// ClassifyError classifies err using optional requestScopedRegexes (invalid patterns
// are ignored in the one-shot helper; prefer NewErrorClassifier for startup validation).
func ClassifyError(err error, requestScopedRegexes []string) ErrorClass {
	if err == nil {
		return ErrorClassUnknown
	}
	if len(requestScopedRegexes) > 0 {
		errMsg := err.Error()
		var statusErr *provider.HTTPStatusError
		hasStatus := errors.As(err, &statusErr) && statusErr != nil
		for _, raw := range requestScopedRegexes {
			p := strings.TrimSpace(raw)
			if p == "" {
				continue
			}
			re, compErr := regexp.Compile(p)
			if compErr != nil {
				continue
			}
			if re.MatchString(errMsg) || (hasStatus && (re.MatchString(statusErr.Message) || re.MatchString(statusErr.Code) || re.MatchString(statusErr.Type))) {
				return ErrorClassRequestScoped
			}
		}
	}
	var statusErr *provider.HTTPStatusError
	hasStatus := errors.As(err, &statusErr) && statusErr != nil
	return classifyBuiltIn(err.Error(), statusErr, hasStatus)
}

func classifyBuiltIn(errMsg string, statusErr *provider.HTTPStatusError, hasStatus bool) ErrorClass {
	var parts []string
	parts = append(parts, strings.ToLower(errMsg))
	if hasStatus {
		if statusErr.Code != "" {
			parts = append(parts, strings.ToLower(statusErr.Code))
		}
		if statusErr.Type != "" {
			parts = append(parts, strings.ToLower(statusErr.Type))
		}
		if statusErr.Message != "" {
			parts = append(parts, strings.ToLower(statusErr.Message))
		}
	}
	combined := strings.Join(parts, " ")

	// Context window overflow (check before generic 400).
	if containsAny(combined,
		"context_length_exceeded",
		"maximum context length",
		"prompt is too long",
		"input is too long",
		"exceeds the context window",
		"exceeds context length",
		"token limit exceeded",
		"too many tokens",
		"context window",
		"max_tokens_exceeded",
		"request_too_large",
		"payload too large",
	) || (hasStatus && statusErr.StatusCode == http.StatusRequestEntityTooLarge) {
		return ErrorClassContextWindow
	}

	// Content policy / safety moderation (check before generic 400).
	if containsAny(combined,
		"content_policy_violation",
		"content_filter",
		"content policy",
		"safety_policy",
		"blocked by safety",
		"prohibited_content",
		"responsibleaipolicyviolation",
		"usage policy",
		"harmful content",
		"moderation",
	) {
		return ErrorClassContentPolicy
	}

	// Billing / quota exhaustion (distinct from transient rate-limit).
	if (hasStatus && statusErr.StatusCode == http.StatusPaymentRequired) ||
		containsAny(combined,
			"insufficient_quota",
			"billing_hard_limit",
			"credit balance is too low",
			"exceeded your current quota",
			"quota_exceeded",
			"payment required",
			"out of credits",
			"account_deactivated",
		) {
		return ErrorClassQuota
	}

	// Authentication / authorization failures.
	if (hasStatus && (statusErr.StatusCode == http.StatusUnauthorized || statusErr.StatusCode == http.StatusForbidden)) ||
		containsAny(combined,
			"invalid_api_key",
			"authentication_error",
			"invalid x-api-key",
			"permission_denied",
			"unauthorized",
			"forbidden",
			"api key not valid",
			"invalid_authentication",
		) {
		return ErrorClassAuth
	}

	// Upstream overload / capacity saturation (529 Anthropic, overloaded_error, 503 overloaded).
	if (hasStatus && statusErr.StatusCode == 529) ||
		containsAny(combined,
			"overloaded_error",
			"overloaded",
			"capacity",
			"model_overloaded",
			"server is busy",
		) {
		return ErrorClassOverload
	}

	// Rate limit / throttling (429 and verified throttling codes).
	if (hasStatus && statusErr.IsRateLimit()) ||
		containsAny(combined,
			"rate_limit_exceeded",
			"rate limit",
			"resource_exhausted",
			"throttling_exception",
			"too many requests",
		) {
		return ErrorClassRateLimit
	}

	// Remaining 4xx errors (excluding 408/429) are request-scoped client errors
	// (malformed JSON, unsupported parameter, invalid schema, bad tool definition).
	if hasStatus && statusErr.IsClientError() {
		return ErrorClassRequestScoped
	}
	if containsAny(combined, "invalid_request_error", "validation_error", "malformed", "unsupported parameter") {
		return ErrorClassRequestScoped
	}

	return ErrorClassUnknown
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

// FallbackPolicy defines error-class-aware model fallback chains and pre-call
// context window filtering.
type FallbackPolicy struct {
	ContextWindowFallbacks map[string][]string `yaml:"context_window_fallbacks,omitempty" json:"context_window_fallbacks,omitempty"`
	ContentPolicyFallbacks map[string][]string `yaml:"content_policy_fallbacks,omitempty" json:"content_policy_fallbacks,omitempty"`
	DefaultFallbacks       map[string][]string `yaml:"default_fallbacks,omitempty" json:"default_fallbacks,omitempty"`
	RequestScopedErrors    []string            `yaml:"request_scoped_errors,omitempty" json:"request_scoped_errors,omitempty"`
	EnablePreCallChecks    bool                `yaml:"enable_pre_call_checks,omitempty" json:"enable_pre_call_checks,omitempty"`
}

// ResolveFallbacks returns the ordered, deduplicated fallback models for (model, class),
// excluding model itself. Class-specific chains take precedence over DefaultFallbacks,
// and DefaultFallbacks are appended afterward as a secondary net.
func (p *FallbackPolicy) ResolveFallbacks(model string, class ErrorClass) []string {
	if p == nil {
		return nil
	}
	normModel := strings.ToLower(strings.TrimSpace(model))
	var combined []string

	switch class {
	case ErrorClassContextWindow:
		combined = append(combined, lookupFallbackList(p.ContextWindowFallbacks, normModel)...)
	case ErrorClassContentPolicy:
		combined = append(combined, lookupFallbackList(p.ContentPolicyFallbacks, normModel)...)
	}
	combined = append(combined, lookupFallbackList(p.DefaultFallbacks, normModel)...)

	if len(combined) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(combined)+1)
	if normModel != "" {
		seen[normModel] = struct{}{}
	}
	out := make([]string, 0, len(combined))
	for _, cand := range combined {
		trimmed := strings.TrimSpace(cand)
		lower := strings.ToLower(trimmed)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// SelectPreCallCandidates builds the candidate chain [model, ContextWindowFallbacks..., DefaultFallbacks...]
// and applies PreCallContextCheck when EnablePreCallChecks is true.
func (p *FallbackPolicy) SelectPreCallCandidates(model string, estimatedInputTokens int) []string {
	trimmed := strings.TrimSpace(model)
	var chain []string
	if trimmed != "" {
		chain = append(chain, trimmed)
	}
	if p != nil {
		chain = append(chain, p.ResolveFallbacks(trimmed, ErrorClassContextWindow)...)
	}
	if p == nil || !p.EnablePreCallChecks || estimatedInputTokens <= 0 {
		return dedupeModelsPreserveOrder(chain)
	}
	return PreCallContextCheck(trimmed, estimatedInputTokens, chain)
}

func lookupFallbackList(table map[string][]string, normModel string) []string {
	if len(table) == 0 {
		return nil
	}
	// 1. Exact case-insensitive match.
	for k, v := range table {
		if strings.ToLower(strings.TrimSpace(k)) == normModel {
			return slices.Clone(v)
		}
	}
	// 2. Wildcard pattern match (longest prefix / deterministic order).
	keys := make([]string, 0, len(table))
	for k := range table {
		if strings.ContainsRune(k, '*') {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		pat := collapseStars(strings.ToLower(strings.TrimSpace(k)))
		if matchGlobFold(pat, normModel) {
			return slices.Clone(table[k])
		}
	}
	return nil
}

// knownModelContextWindows provides fallback context window limits for common
// legacy/external model IDs that may not appear in the built-in pricing catalog.
var knownModelContextWindows = map[string]int{
	"gpt-4":                  8192,
	"gpt-4-0613":             8192,
	"gpt-4-32k":              32768,
	"gpt-3.5-turbo":          16385,
	"gpt-4-turbo":            128000,
	"gpt-4o":                 128000,
	"gpt-4o-mini":            128000,
	"gpt-4.1":                1047576,
	"gpt-4.1-mini":           1047576,
	"gpt-4.1-nano":           1047576,
	"o1":                     200000,
	"o1-mini":                128000,
	"o3":                     200000,
	"o3-mini":                200000,
	"o4-mini":                200000,
	"claude-3-opus":          200000,
	"claude-3-5-sonnet":      200000,
	"claude-3-7-sonnet":      200000,
	"claude-sonnet-4":        200000,
	"claude-opus-4":          200000,
	"claude-sonnet-4-5":      200000,
	"claude-opus-4-5":        200000,
	"claude-sonnet-4-6":      1000000,
	"claude-opus-4-6":        1000000,
	"gemini-1.5-pro":         2097152,
	"gemini-1.5-flash":       1048576,
	"gemini-2.0-flash":       1048576,
	"gemini-2.5-pro":         1048576,
	"gemini-2.5-flash":       1048576,
	"deepseek-chat":          65536,
	"deepseek-reasoner":      65536,
	"llama-3.1-70b-instruct": 131072,
	"llama-3.3-70b-instruct": 131072,
	"mistral-large-latest":   131072,
}

// LookupContextWindow returns the known input context window in tokens for model
// using cost.GetModelPricing first and falling back to knownModelContextWindows.
// Returns 0 when the model's context window is unknown.
func LookupContextWindow(model string) int {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return 0
	}
	// Strip inline thinking/variant suffixes before pricing lookup.
	if base, _, _, ok := ParseThinkingSuffix(trimmed); ok {
		trimmed = base
	}
	parsed := ParseModelVariant(trimmed)
	if parsed.BaseModel != "" {
		trimmed = parsed.BaseModel
	}

	if pricing, err := cost.GetModelPricing(trimmed); err == nil && pricing.ContextWindow > 0 {
		return pricing.ContextWindow
	}

	lower := strings.ToLower(trimmed)
	if cw, ok := knownModelContextWindows[lower]; ok {
		return cw
	}
	// Strip provider prefix (e.g. "openai/gpt-4o" -> "gpt-4o").
	if idx := strings.LastIndexByte(lower, '/'); idx >= 0 && idx+1 < len(lower) {
		if cw, ok := knownModelContextWindows[lower[idx+1:]]; ok {
			return cw
		}
	}
	return 0
}

// PreCallContextCheck filters candidate models (starting with model if not already
// included in candidates) by skipping models whose known context window is strictly
// smaller than estimatedInputTokens. Models with unknown context window (0) are
// preserved (fail-open for custom/local models).
func PreCallContextCheck(model string, estimatedInputTokens int, candidates []string) []string {
	ordered := make([]string, 0, len(candidates)+1)
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		ordered = append(ordered, trimmed)
	}
	ordered = append(ordered, candidates...)
	ordered = dedupeModelsPreserveOrder(ordered)

	if estimatedInputTokens <= 0 || len(ordered) == 0 {
		return ordered
	}

	eligible := make([]string, 0, len(ordered))
	for _, cand := range ordered {
		cw := LookupContextWindow(cand)
		if cw > 0 && cw < estimatedInputTokens {
			continue
		}
		eligible = append(eligible, cand)
	}
	return eligible
}

func dedupeModelsPreserveOrder(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, m := range models {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
