package routing

import (
	"errors"
	"fmt"
	"github.com/goccy/go-json"
	"slices"
	"strings"

	"github.com/yanolja/ogem/openai"
)

// ErrNoAvailableModels is returned when SelectAutoModel receives no routable
// models to choose from (fail-closed).
var ErrNoAvailableModels = errors.New("no available models for auto-routing")

// ComplexityTier represents the closed 3-state request complexity classification
// used by ogem/auto and openrouter/auto model selection.
type ComplexityTier uint8

const (
	TierFast ComplexityTier = iota
	TierBalanced
	TierFrontier
)

// String returns the canonical label for ComplexityTier.
func (t ComplexityTier) String() string {
	switch t {
	case TierFast:
		return "fast"
	case TierBalanced:
		return "balanced"
	case TierFrontier:
		return "frontier"
	default:
		return fmt.Sprintf("ComplexityTier(%d)", uint8(t))
	}
}

// AutoRouteDecision describes the selected concrete model, complexity tier,
// concise routing rationale, and ordered fallback models.
type AutoRouteDecision struct {
	SelectedModel string         `json:"selected_model"`
	Tier          ComplexityTier `json:"tier"`
	Reason        string         `json:"reason"`
	Fallbacks     []string       `json:"fallbacks,omitempty"`
}

// AutoRouterConfig defines ordered preferred models for each complexity tier.
// Any empty tier slice automatically falls back to verified Dec 2026 defaults.
type AutoRouterConfig struct {
	FastModels     []string `yaml:"fast_models" json:"fast_models"`
	BalancedModels []string `yaml:"balanced_models" json:"balanced_models"`
	FrontierModels []string `yaml:"frontier_models" json:"frontier_models"`
}

var (
	defaultFastModels = []string{
		"gpt-6-luna",
		"gemini-3.5-flash-lite",
		"claude-haiku-5-5",
		"mistral-small-2603",
		"openai/gpt-oss-20b",
	}
	defaultBalancedModels = []string{
		"gpt-6.2-sol",
		"gemini-3.8-flash",
		"claude-sonnet-5-5",
		"grok-4.20-non-reasoning",
		"mistral-large-4-0",
	}
	defaultFrontierModels = []string{
		"gpt-6.2-astra",
		"claude-opus-5-5",
		"gemini-4-carbon",
		"claude-fable-5-2",
		"grok-4.7",
	}
)

// DefaultAutoRouterConfig returns a fresh copy of the verified Dec 2026
// complexity-tier model rankings.
func DefaultAutoRouterConfig() AutoRouterConfig {
	return AutoRouterConfig{
		FastModels:     slices.Clone(defaultFastModels),
		BalancedModels: slices.Clone(defaultBalancedModels),
		FrontierModels: slices.Clone(defaultFrontierModels),
	}
}

// IsAutoModel reports whether model is a general dynamic auto-routing alias
// ("ogem/auto", "openrouter/auto", or "auto", case-insensitive).
// Free-only auto-routing meta-models ("openrouter/free", "ogem/free") are
// intentionally matched separately by IsFreeAutoModel so callers can
// distinguish general auto-routing from free-only auto-routing.
func IsAutoModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "ogem/auto", "openrouter/auto", "auto":
		return true
	default:
		return false
	}
}

// IsFreeAutoModel reports whether model is a free-tier auto-routing meta-model
// ("openrouter/free" or "ogem/free", case-insensitive).
func IsFreeAutoModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "openrouter/free", "ogem/free":
		return true
	default:
		return false
	}
}

const (
	balancedCharThreshold = 2_000
	frontierCharThreshold = 32_000
	heavyCodeCharFloor    = 2_000
	balancedMessageFloor  = 6
	frontierToolCount     = 8
	frontierToolTurns     = 10
)

var frontierReasoningKeywords = []string{
	"formal verification",
	"formal proof",
	"mathematical proof",
	"step-by-step proof",
	"prove mathematically",
	"theorem",
	"security audit",
	"vulnerability analysis",
	"root cause analysis",
	"architecture design",
	"system architecture",
	"distributed system",
	"distributed consensus",
	"race condition",
	"deadlock",
	"dynamic programming",
	"algorithmic complexity",
	"multi-step reasoning",
	"deep analysis",
	"comprehensive analysis",
	"prove that",
}

var balancedCodingKeywords = []string{
	"code review",
	"unit test",
	"refactor",
	"debug",
	"sql query",
	"regex",
	"implement",
	"write a function",
	"explain this code",
	"stack trace",
}

type promptSignals struct {
	totalChars          int
	messageCount        int
	hasImages           bool
	hasTools            bool
	toolCount           int
	hasJSONSchema       bool
	explicitReasoning   bool
	codeBlockCount      int
	hasFrontierKeywords bool
	hasCodingKeywords   bool
}

func inspectPromptSignals(req *openai.ChatCompletionRequest) promptSignals {
	var sig promptSignals
	if req == nil {
		return sig
	}

	sig.messageCount = len(req.Messages)
	sig.toolCount = len(req.Tools) + len(req.Functions)
	sig.hasTools = sig.toolCount > 0
	sig.hasJSONSchema = req.ResponseFormat != nil && req.ResponseFormat.JsonSchema != nil

	if req.ReasoningEffort != nil {
		effort := strings.ToLower(strings.TrimSpace(*req.ReasoningEffort))
		if effort != "" && effort != "none" {
			sig.explicitReasoning = true
		}
	}
	if req.Thinking != nil {
		thinkingType := strings.ToLower(strings.TrimSpace(req.Thinking.Type))
		if thinkingType != "disabled" {
			sig.explicitReasoning = true
		}
	}
	if req.Audio != nil {
		sig.hasImages = true
	}

	for _, msg := range req.Messages {
		if msg.Content != nil {
			if msg.Content.String != nil {
				inspectText(*msg.Content.String, &sig)
			}
			for _, part := range msg.Content.Parts {
				if part.HasText() {
					inspectText(part.GetText(), &sig)
				}
				partType := strings.ToLower(strings.TrimSpace(part.Type))
				if part.GetImageURL() != nil || partType == "image_url" || partType == "image" {
					sig.hasImages = true
				}
			}
		}
		if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
			sig.totalChars += len(*msg.ReasoningContent)
		}
		for _, tc := range msg.ToolCalls {
			sig.hasTools = true
			if tc.Function != nil {
				sig.totalChars += len(tc.Function.Name) + len(tc.Function.Arguments)
			}
		}
		if msg.FunctionCall != nil {
			sig.hasTools = true
			sig.totalChars += len(msg.FunctionCall.Name) + len(msg.FunctionCall.Arguments)
		}
	}

	for _, tool := range req.Tools {
		sig.totalChars += len(tool.Function.Name)
		if tool.Function.Description != nil {
			sig.totalChars += len(*tool.Function.Description)
		}
		if tool.Function.Parameters != nil {
			if raw, err := json.Marshal(tool.Function.Parameters); err == nil {
				sig.totalChars += len(raw)
			}
		}
	}
	for _, fn := range req.Functions {
		sig.totalChars += len(fn.Name)
		if fn.Description != nil {
			sig.totalChars += len(*fn.Description)
		}
		if fn.Parameters != nil {
			if raw, err := json.Marshal(fn.Parameters); err == nil {
				sig.totalChars += len(raw)
			}
		}
	}
	if req.ResponseFormat != nil && req.ResponseFormat.JsonSchema != nil {
		sig.totalChars += len(req.ResponseFormat.JsonSchema.Name)
		if req.ResponseFormat.JsonSchema.Schema != nil {
			if raw, err := json.Marshal(req.ResponseFormat.JsonSchema.Schema); err == nil {
				sig.totalChars += len(raw)
			}
		}
	}

	return sig
}

func inspectText(text string, sig *promptSignals) {
	if text == "" {
		return
	}
	sig.totalChars += len(text)

	// Pair triple-backtick fences so one fenced snippet counts as one code block.
	fenceCount := strings.Count(text, "```")
	if fenceCount >= 2 {
		sig.codeBlockCount += fenceCount / 2
	} else if fenceCount == 1 {
		sig.codeBlockCount++
	}

	lower := strings.ToLower(text)
	if !sig.hasFrontierKeywords {
		for _, kw := range frontierReasoningKeywords {
			if containsBoundedPhrase(lower, kw) {
				sig.hasFrontierKeywords = true
				break
			}
		}
	}
	if !sig.hasCodingKeywords {
		for _, kw := range balancedCodingKeywords {
			if containsBoundedPhrase(lower, kw) {
				sig.hasCodingKeywords = true
				break
			}
		}
	}
}

// containsBoundedPhrase checks ASCII word boundaries around phrase so short
// words like "debug" or "theorem" do not false-match substrings of other words.
func containsBoundedPhrase(lowerText, phrase string) bool {
	start := 0
	for {
		idx := strings.Index(lowerText[start:], phrase)
		if idx < 0 {
			return false
		}
		absIdx := start + idx
		endIdx := absIdx + len(phrase)
		leftOK := absIdx == 0 || !isASCIIWordByte(lowerText[absIdx-1])
		rightOK := endIdx == len(lowerText) || !isASCIIWordByte(lowerText[endIdx])
		if leftOK && rightOK {
			return true
		}
		start = absIdx + 1
	}
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func classifyComplexity(sig promptSignals) (ComplexityTier, string) {
	if sig.explicitReasoning {
		return TierFrontier, "explicit reasoning configuration requested"
	}
	if sig.totalChars >= frontierCharThreshold {
		return TierFrontier, "large input context requires frontier capacity"
	}
	if sig.hasFrontierKeywords {
		return TierFrontier, "complex reasoning and analysis cues detected"
	}
	if sig.codeBlockCount >= 2 && sig.totalChars >= heavyCodeCharFloor {
		return TierFrontier, "heavy coding context with multiple code blocks"
	}
	if sig.toolCount >= frontierToolCount || (sig.hasTools && sig.messageCount >= frontierToolTurns) {
		return TierFrontier, "complex multi-turn tool orchestration"
	}

	if sig.hasImages {
		return TierBalanced, "multimodal input detected"
	}
	if sig.hasTools {
		return TierBalanced, "tool calling definitions present"
	}
	if sig.hasJSONSchema {
		return TierBalanced, "structured json_schema output requested"
	}
	if sig.codeBlockCount >= 1 || sig.hasCodingKeywords {
		return TierBalanced, "code generation or debugging cues detected"
	}
	if sig.messageCount >= balancedMessageFloor {
		return TierBalanced, "multi-turn conversation context"
	}
	if sig.totalChars >= balancedCharThreshold {
		return TierBalanced, "moderate prompt length"
	}

	return TierFast, "short general query suited for fast tier"
}

func tierSearchOrder(target ComplexityTier) [3]ComplexityTier {
	switch target {
	case TierFrontier:
		return [3]ComplexityTier{TierFrontier, TierBalanced, TierFast}
	case TierBalanced:
		// Upgrade to Frontier before downgrading to Fast so tool/vision/code capability is preserved.
		return [3]ComplexityTier{TierBalanced, TierFrontier, TierFast}
	default:
		return [3]ComplexityTier{TierFast, TierBalanced, TierFrontier}
	}
}

func tierModels(cfg AutoRouterConfig, tier ComplexityTier) []string {
	switch tier {
	case TierFast:
		if len(cfg.FastModels) > 0 {
			return cfg.FastModels
		}
		return defaultFastModels
	case TierBalanced:
		if len(cfg.BalancedModels) > 0 {
			return cfg.BalancedModels
		}
		return defaultBalancedModels
	default:
		if len(cfg.FrontierModels) > 0 {
			return cfg.FrontierModels
		}
		return defaultFrontierModels
	}
}

type normalizedAvailable struct {
	original string
	lower    string
}

func sanitizeAvailableModels(availableModels []string) []normalizedAvailable {
	seen := make(map[string]struct{}, len(availableModels))
	out := make([]normalizedAvailable, 0, len(availableModels))
	for _, raw := range availableModels {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || IsAutoModel(trimmed) || IsFreeAutoModel(trimmed) {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, normalizedAvailable{original: trimmed, lower: lower})
	}
	return out
}

func matchAvailableModelWithOptions(preferred string, available []normalizedAvailable, used map[string]struct{}, stripFreeSuffix bool) (normalizedAvailable, bool) {
	prefLower := strings.ToLower(strings.TrimSpace(preferred))
	if prefLower == "" {
		return normalizedAvailable{}, false
	}

	candidateKey := func(av normalizedAvailable) string {
		if stripFreeSuffix {
			return strings.TrimSuffix(av.lower, ":free")
		}
		return av.lower
	}

	// Pass 1: exact case-insensitive match.
	for _, av := range available {
		if _, taken := used[av.lower]; taken {
			continue
		}
		if candidateKey(av) == prefLower {
			return av, true
		}
	}

	// Pass 2: provider-prefixed available model (e.g. "openai/gpt-6.2-sol" matches "gpt-6.2-sol").
	suffix := "/" + prefLower
	for _, av := range available {
		if _, taken := used[av.lower]; taken {
			continue
		}
		if strings.HasSuffix(candidateKey(av), suffix) {
			return av, true
		}
	}

	// Pass 3: unprefixed available model matching a provider-prefixed config entry
	// (e.g. "gpt-oss-20b" matches "openai/gpt-oss-20b").
	if strings.Contains(prefLower, "/") {
		for _, av := range available {
			if _, taken := used[av.lower]; taken {
				continue
			}
			key := candidateKey(av)
			if key != "" && strings.HasSuffix(prefLower, "/"+key) {
				return av, true
			}
		}
	}

	return normalizedAvailable{}, false
}

func selectAutoModelInternal(req *openai.ChatCompletionRequest, availableModels []string, cfg AutoRouterConfig, freeOnly bool) (AutoRouteDecision, error) {
	if req == nil {
		return AutoRouteDecision{}, errors.New("chat completion request is required")
	}
	available := sanitizeAvailableModels(availableModels)
	if len(available) == 0 {
		return AutoRouteDecision{}, ErrNoAvailableModels
	}

	signals := inspectPromptSignals(req)
	targetTier, reason := classifyComplexity(signals)

	used := make(map[string]struct{}, len(available))
	ordered := make([]string, 0, len(available))
	matchedTier := targetTier
	matchedAnyTier := false

	for _, tier := range tierSearchOrder(targetTier) {
		for _, pref := range tierModels(cfg, tier) {
			if av, ok := matchAvailableModelWithOptions(pref, available, used, freeOnly); ok {
				if !matchedAnyTier {
					matchedTier = tier
					matchedAnyTier = true
				}
				used[av.lower] = struct{}{}
				ordered = append(ordered, av.original)
			}
		}
	}

	// Append any remaining configured models that were not in the tier lists
	// so custom/self-hosted deployments still route deterministically.
	for _, av := range available {
		if _, taken := used[av.lower]; !taken {
			used[av.lower] = struct{}{}
			ordered = append(ordered, av.original)
		}
	}

	if !matchedAnyTier {
		reason = fmt.Sprintf("%s (fell back to configured available models)", reason)
	} else if matchedTier != targetTier {
		reason = fmt.Sprintf("%s (fell back to %s tier: no %s tier model available)", reason, matchedTier.String(), targetTier.String())
	}
	if freeOnly {
		reason = "free auto-router: " + reason
	}

	decision := AutoRouteDecision{
		SelectedModel: ordered[0],
		Tier:          targetTier,
		Reason:        reason,
	}
	if len(ordered) > 1 {
		decision.Fallbacks = ordered[1:]
	}
	return decision, nil
}

// SelectAutoModel inspects prompt complexity signals from req and selects the
// highest-priority matching model from availableModels along with ordered
// fallbacks. Never mutates req, availableModels, or cfg.
// Fails closed with ErrNoAvailableModels when no routable models are provided.
func SelectAutoModel(req *openai.ChatCompletionRequest, availableModels []string, cfg AutoRouterConfig) (AutoRouteDecision, error) {
	return selectAutoModelInternal(req, availableModels, cfg, false)
}

// SelectFreeAutoModel inspects prompt complexity signals from req and selects
// the highest-priority matching model from availableFreeModels (handling both
// plain free/local model IDs and ":free"-suffixed model IDs) along with ordered
// fallbacks. Never mutates req or availableFreeModels.
// Fails closed with ErrNoAvailableModels when no routable free models are provided.
func SelectFreeAutoModel(req *openai.ChatCompletionRequest, availableFreeModels []string) (AutoRouteDecision, error) {
	return selectAutoModelInternal(req, availableFreeModels, AutoRouterConfig{}, true)
}
