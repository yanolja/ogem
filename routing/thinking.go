package routing

import (
	"strconv"
	"strings"

	"github.com/yanolja/ogem/openai"
)

const maxInlineThinkingBudget = 1_000_000

// ParseThinkingSuffix parses inline thinking/reasoning directives from a model name.
//
// Supported forms:
//   - CLIProxyAPI parenthesized syntax:
//     model(high), model(medium), model(low), model(minimal), model(max),
//     model(none), model(auto), model(16384) (numeric token budget)
//   - OpenRouter `:thinking` variant suffix (returns effort="high", budgetTokens=nil).
//
// Trailing `@batch` qualifiers are preserved on baseModel. Unrecognized parenthesized
// strings or non-thinking colons (e.g. Ollama tags like "qwen3.8:27b") return
// (model, "", nil, false) unchanged.
func ParseThinkingSuffix(model string) (baseModel string, effort string, budgetTokens *int, matched bool) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return model, "", nil, false
	}

	candidate := trimmed
	preservedBatch := ""
	if len(candidate) > len(batchSuffix) && strings.EqualFold(candidate[len(candidate)-len(batchSuffix):], batchSuffix) {
		preservedBatch = candidate[len(candidate)-len(batchSuffix):]
		candidate = candidate[:len(candidate)-len(batchSuffix)]
	}

	// 1. CLIProxyAPI parenthesized suffix: <base>(<level-or-budget>)
	if strings.HasSuffix(candidate, ")") {
		openIdx := strings.LastIndexByte(candidate, '(')
		if openIdx > 0 && openIdx < len(candidate)-1 {
			rawBase := strings.TrimSpace(candidate[:openIdx])
			rawArg := strings.TrimSpace(candidate[openIdx+1 : len(candidate)-1])
			if rawBase != "" && rawArg != "" {
				lowerArg := strings.ToLower(rawArg)
				switch lowerArg {
				case "minimal", "low", "medium", "high", "max", "none", "auto":
					return rawBase + preservedBatch, lowerArg, nil, true
				}
				if budget, ok := parseThinkingBudgetArg(rawArg); ok {
					b := budget
					if b == 0 {
						return rawBase + preservedBatch, "none", &b, true
					}
					return rawBase + preservedBatch, "", &b, true
				}
			}
		}
	}

	// 2. OpenRouter `:thinking` variant compatibility.
	parsed := ParseModelVariant(trimmed)
	if parsed.Variant == VariantThinking && parsed.BaseModel != "" {
		return parsed.BaseModel, VariantReasoningEffort(VariantThinking), nil, true
	}

	return model, "", nil, false
}

func parseThinkingBudgetArg(arg string) (int, bool) {
	if len(arg) == 0 {
		return 0, false
	}
	for i := 0; i < len(arg); i++ {
		if arg[i] < '0' || arg[i] > '9' {
			return 0, false
		}
	}
	val, err := strconv.Atoi(arg)
	if err != nil || val < 0 || val > maxInlineThinkingBudget {
		return 0, false
	}
	return val, true
}

// thinkingProviderFamily classifies a target provider name into its thinking wire family.
type thinkingProviderFamily string

const (
	thinkingFamilyClaude  thinkingProviderFamily = "claude"
	thinkingFamilyGemini  thinkingProviderFamily = "gemini"
	thinkingFamilyOpenAI  thinkingProviderFamily = "openai"
	thinkingFamilyGeneric thinkingProviderFamily = "generic"
)

func normalizeThinkingProviderFamily(providerName string) thinkingProviderFamily {
	p := strings.ToLower(strings.TrimSpace(providerName))
	switch {
	case p == "claude" || p == "anthropic" || p == "vclaude" || p == "bedrock" ||
		strings.Contains(p, "claude") || strings.Contains(p, "anthropic"):
		return thinkingFamilyClaude
	case p == "gemini" || p == "studio" || p == "vertex" || p == "google" || p == "aistudio" ||
		strings.Contains(p, "gemini"):
		return thinkingFamilyGemini
	case p == "openai" || p == "azure" || p == "openrouter" || p == "groq" || p == "xai" ||
		p == "mistral" || p == "cohere" || p == "deepseek" || p == "compat" || p == "together" ||
		p == "fireworks" || p == "ollama" || p == "huggingface" || p == "watsonx":
		return thinkingFamilyOpenAI
	default:
		return thinkingFamilyGeneric
	}
}

// SanitizeThinkingForTarget returns a defensive copy of req with provider-incompatible
// thinking/reasoning signatures, encrypted redacted thinking blocks, and foreign
// thought parts stripped for targetProvider so mid-conversation failovers between
// Claude, Gemini, and OpenAI upstreams never fail with HTTP 400 signature mismatches.
//
// The original req is never mutated so retries across multiple candidate providers
// remain isolated and idempotent.
func SanitizeThinkingForTarget(req *openai.ChatCompletionRequest, targetProvider string) *openai.ChatCompletionRequest {
	if req == nil {
		return nil
	}
	family := normalizeThinkingProviderFamily(targetProvider)
	return sanitizeThinkingCopy(req, family, false)
}

// SanitizeThinkingForFailover sanitizes thinking blocks when failing over from
// fromProvider to targetProvider. In addition to stripping cross-family artifacts,
// if fromProvider and targetProvider differ (e.g., failing over from Anthropic direct
// "claude" to Vertex "vclaude" or AWS "bedrock", or "studio" to "vertex"), it strips
// cryptographic thinking signatures because signatures are deployment-bound and fail
// validation on a different upstream endpoint.
func SanitizeThinkingForFailover(req *openai.ChatCompletionRequest, fromProvider, targetProvider string) *openai.ChatCompletionRequest {
	if req == nil {
		return nil
	}
	family := normalizeThinkingProviderFamily(targetProvider)
	fromNorm := strings.ToLower(strings.TrimSpace(fromProvider))
	targetNorm := strings.ToLower(strings.TrimSpace(targetProvider))
	stripAllSignatures := fromNorm != "" && fromNorm != targetNorm
	return sanitizeThinkingCopy(req, family, stripAllSignatures)
}

func sanitizeThinkingCopy(
	req *openai.ChatCompletionRequest,
	targetFamily thinkingProviderFamily,
	stripAllSignatures bool,
) *openai.ChatCompletionRequest {
	cp := *req

	// Sanitize top-level thinking configuration for the target provider family.
	if req.Thinking != nil {
		switch targetFamily {
		case thinkingFamilyClaude:
			tCopy := *req.Thinking
			tCopy.ThinkingLevel = ""
			tCopy.IncludeThoughts = nil
			cp.Thinking = &tCopy
		case thinkingFamilyGemini:
			tCopy := *req.Thinking
			tCopy.Display = ""
			cp.Thinking = &tCopy
		default:
			// OpenAI and generic OpenAI-compatible upstreams reject Anthropic/Gemini `thinking` blocks.
			cp.Thinking = nil
		}
	}

	if len(req.Messages) == 0 {
		return &cp
	}

	msgs := make([]openai.Message, len(req.Messages))
	for i, origMsg := range req.Messages {
		msg := origMsg

		// 1. Handle Anthropic ThinkingBlocks (signed thinking / redacted_thinking).
		switch targetFamily {
		case thinkingFamilyClaude:
			if stripAllSignatures {
				msg.ThinkingBlocks = nil
			} else if len(origMsg.ThinkingBlocks) > 0 {
				var kept []openai.ThinkingBlock
				for _, tb := range origMsg.ThinkingBlocks {
					switch strings.ToLower(strings.TrimSpace(tb.Type)) {
					case "thinking":
						// Anthropic rejects thinking blocks without a cryptographic signature.
						if strings.TrimSpace(tb.Signature) != "" {
							kept = append(kept, tb)
						}
					case "redacted_thinking":
						if strings.TrimSpace(tb.Data) != "" {
							kept = append(kept, tb)
						}
					}
				}
				msg.ThinkingBlocks = kept
			}
		default:
			// Gemini, OpenAI, and generic targets cannot verify Anthropic thinking blocks.
			msg.ThinkingBlocks = nil
		}

		// 2. Handle ReasoningContent on historical messages.
		if targetFamily == thinkingFamilyOpenAI || targetFamily == thinkingFamilyGeneric {
			msg.ReasoningContent = nil
		}

		// 3. Handle Content.Parts (Gemini ThoughtSignature, thought parts, encrypted reasoning parts).
		if origMsg.Content != nil {
			contentCopy := *origMsg.Content
			if len(origMsg.Content.Parts) > 0 {
				parts := make([]openai.Part, 0, len(origMsg.Content.Parts))
				for _, part := range origMsg.Content.Parts {
					partType := strings.ToLower(strings.TrimSpace(part.Type))

					if isForeignReasoningPartType(partType, targetFamily, stripAllSignatures) {
						continue
					}

					// Strip Gemini ThoughtSignature on non-Gemini targets or cross-endpoint failover.
					if targetFamily != thinkingFamilyGemini || stripAllSignatures {
						part.ThoughtSignature = ""
					}
					parts = append(parts, part)
				}
				contentCopy.Parts = parts
			}
			msg.Content = &contentCopy
		}

		// 4. Handle ToolCalls ThoughtSignature (Gemini-only).
		if len(origMsg.ToolCalls) > 0 {
			tcs := make([]openai.ToolCall, len(origMsg.ToolCalls))
			for j, tc := range origMsg.ToolCalls {
				if targetFamily != thinkingFamilyGemini || stripAllSignatures {
					tc.ThoughtSignature = ""
				}
				tcs[j] = tc
			}
			msg.ToolCalls = tcs
		}

		msgs[i] = msg
	}
	cp.Messages = msgs

	return &cp
}

func isForeignReasoningPartType(partType string, targetFamily thinkingProviderFamily, stripAllSignatures bool) bool {
	switch partType {
	case "thought":
		// Gemini thought parts are incompatible with Claude/OpenAI or cross-endpoint failover.
		return targetFamily != thinkingFamilyGemini || stripAllSignatures
	case "thinking", "redacted_thinking":
		// Anthropic block types embedded as parts must be dropped on non-Claude or cross-endpoint failover.
		return targetFamily != thinkingFamilyClaude || stripAllSignatures
	case "encrypted_reasoning", "reasoning":
		// OpenAI/Responses encrypted reasoning blocks are never portable across providers.
		return true
	default:
		return false
	}
}
