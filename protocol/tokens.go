package protocol

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

// Token estimation constants calibrated against modern BPE tokenizers
// (o200k_base / cl100k_base / Claude / Gemini) using quarter-token units so
// estimation stays deterministic without external vocabulary downloads.
const (
	quarterTokensPerToken = 4

	unitsASCIILetter = 1 // ~4 ASCII letters per token
	unitsASCIISpace  = 1 // ~4 horizontal spaces per token
	unitsASCIIDigit  = 2 // ~2 digits per token
	unitsASCIIPunct  = 2 // ~2 punctuation/code symbols per token
	unitsNewline     = 3 // newline delimiters frequently start standalone tokens
	unitsLatinExt    = 2 // accented Latin characters (~0.5 token each)
	unitsNonASCIIBMP = 4 // Cyrillic, Arabic, Greek, Devanagari (~1 token each)
	unitsCJK         = 5 // Han, Hiragana, Katakana (~1.25 tokens each)
	unitsHangul      = 6 // Hangul syllables (~1.5 tokens each)
	unitsEmoji       = 8 // 4-byte emoji / supplementary symbols (~2 tokens each)

	chatReplyPrimingTokens = 3
	chatMessageOverhead    = 3
	chatToolCallOverhead   = 4
	chatToolSchemaOverhead = 8
	chatSchemaOverhead     = 6

	imageTokensLow        = 85
	imageTokensDefault    = 255
	imageTokensHigh       = 765
	audioTokensDefault    = 128
	fileTokensDefault     = 128
	documentTokensDefault = 256
)

// ContextWindowEstimate reports token usage relative to a model's context window.
type ContextWindowEstimate struct {
	Model           string `json:"model"`
	InputTokens     int    `json:"input_tokens"`
	ContextWindow   int    `json:"context_window"`
	RemainingTokens int    `json:"remaining_tokens"`
	ExceedsWindow   bool   `json:"exceeds_window"`
}

// OpenAIErrorEnvelope is the standard OpenAI HTTP JSON error payload.
type OpenAIErrorEnvelope struct {
	Error OpenAIErrorDetail `json:"error"`
}

// OpenAIErrorDetail describes an error inside OpenAIErrorEnvelope.
type OpenAIErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

// asciiTokenUnitTable maps ASCII byte values (0..127) to their quarter-token units.
var asciiTokenUnitTable = [128]uint8{
	// 0..31: control chars; '\t'(9)=1, '\n'(10)=3, '\r'(13)=1, others=2
	2, 2, 2, 2, 2, 2, 2, 2, 2, 1, 3, 2, 2, 1, 2, 2,
	2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2,
	// 32..47: ' '(32)=1, punct=2
	1, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2,
	// 48..63: '0'..'9'(48..57)=2, punct=2
	2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2,
	// 64..79: '@'(64)=2, 'A'..'O'(65..79)=1
	2, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	// 80..95: 'P'..'Z'(80..90)=1, punct(91..95)=2
	1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 2, 2, 2, 2, 2,
	// 96..111: '`'(96)=2, 'a'..'o'(97..111)=1
	2, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	// 112..127: 'p'..'z'(112..122)=1, punct(123..127)=2
	1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 2, 2, 2, 2, 2,
}

// AccumulateTextTokenUnits computes additive quarter-token units for text without
// allocating. Summing AccumulateTextTokenUnits across chunks and passing the sum
// to TokensFromQuarterUnits produces the exact same result as EstimateTextTokens
// on the concatenated string.
func AccumulateTextTokenUnits(text string) int64 {
	var units int64
	for i := 0; i < len(text); {
		b := text[i]
		if b < 0x80 {
			units += int64(asciiTokenUnitTable[b])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		units += runeTokenUnits(r)
		i += size
	}
	return units
}

// TokensFromQuarterUnits converts accumulated quarter-token units to an estimated
// BPE token count matching EstimateTextTokens.
func TokensFromQuarterUnits(units int64) int {
	if units <= 0 {
		return 0
	}
	tokens := (units + quarterTokensPerToken - 1) / quarterTokensPerToken
	if tokens < 1 {
		return 1
	}
	return int(tokens)
}

// EstimateTextTokens estimates the BPE token count of text deterministically
// without external dependencies or network fetches.
func EstimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return TokensFromQuarterUnits(AccumulateTextTokenUnits(text))
}

func runeTokenUnits(r rune) int64 {
	if r < 0x80 {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			return unitsASCIILetter
		case r >= '0' && r <= '9':
			return unitsASCIIDigit
		case r == ' ' || r == '\t' || r == '\r':
			return unitsASCIISpace
		case r == '\n':
			return unitsNewline
		default:
			return unitsASCIIPunct
		}
	}

	switch {
	case r <= 0x024F:
		return unitsLatinExt
	case isHangul(r):
		return unitsHangul
	case isCJK(r):
		return unitsCJK
	case isEmojiOrSupplementary(r):
		return unitsEmoji
	default:
		return unitsNonASCIIBMP
	}
}

func isHangul(r rune) bool {
	return (r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0x1100 && r <= 0x11FF) ||
		(r >= 0x3130 && r <= 0x318F)
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x3000 && r <= 0x30FF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFF00 && r <= 0xFFEF) ||
		(r >= 0x20000 && r <= 0x2FA1F)
}

func isEmojiOrSupplementary(r rune) bool {
	return r >= 0x1F000 ||
		(r >= 0x2600 && r <= 0x27BF) ||
		(r > 0xFFFF && !unicode.IsLetter(r))
}

func estimateImageTokens(img *openai.ImageURL) int {
	if img == nil {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(img.Detail)) {
	case "low":
		return imageTokensLow
	case "high":
		return imageTokensHigh
	default:
		return imageTokensDefault
	}
}

func estimatePartTokens(part openai.Part) int {
	switch part.Type {
	case "thought":
		if part.HasText() {
			return EstimateTextTokens(part.GetText())
		}
		if part.ThoughtSignature != "" {
			return 16
		}
		return 0
	case "refusal":
		if part.Refusal != nil && *part.Refusal != "" {
			return EstimateTextTokens(*part.Refusal)
		}
		return 0
	case "input_audio":
		if part.InputAudio == nil {
			return 0
		}
		est := len(part.InputAudio.Data) / 256
		if est < audioTokensDefault {
			est = audioTokensDefault
		}
		return est
	case "file":
		if part.File == nil {
			return 0
		}
		toks := EstimateTextTokens(part.File.Filename) + EstimateTextTokens(part.File.FileID)
		if part.File.FileData != "" {
			dataEst := len(part.File.FileData) / 16
			if dataEst < fileTokensDefault {
				dataEst = fileTokensDefault
			}
			toks += dataEst
		} else {
			toks += fileTokensDefault
		}
		return toks
	case "document":
		if part.Document == nil {
			return 0
		}
		toks := EstimateTextTokens(part.Document.Title) + EstimateTextTokens(part.Document.Context)
		switch {
		case part.Document.Text != "":
			toks += EstimateTextTokens(part.Document.Text)
		case part.Document.Data != "":
			dataEst := len(part.Document.Data) / 16
			if dataEst < documentTokensDefault {
				dataEst = documentTokensDefault
			}
			toks += dataEst
		default:
			toks += documentTokensDefault + EstimateTextTokens(part.Document.URL) + EstimateTextTokens(part.Document.FileID)
		}
		return toks
	default:
		if part.HasText() {
			return EstimateTextTokens(part.GetText())
		}
		if img := part.GetImageURL(); img != nil {
			return estimateImageTokens(img)
		}
		return 0
	}
}

// EstimateChatTokens estimates total input tokens for an OpenAI chat completion
// request, including message framing overhead, roles, text/multimodal parts,
// tool calls, tool schemas, and structured output schemas.
func EstimateChatTokens(req *openai.ChatCompletionRequest) int {
	if req == nil {
		return 0
	}

	total := 0
	for _, msg := range req.Messages {
		total += chatMessageOverhead + EstimateTextTokens(msg.Role)
		if msg.Name != nil && *msg.Name != "" {
			total += 1 + EstimateTextTokens(*msg.Name)
		}
		if msg.ToolCallId != nil && *msg.ToolCallId != "" {
			total += 1 + EstimateTextTokens(*msg.ToolCallId)
		}
		hasThoughtParts := false
		if msg.Content != nil {
			if msg.Content.String != nil {
				total += EstimateTextTokens(*msg.Content.String)
			}
			for _, part := range msg.Content.Parts {
				if part.Type == "thought" {
					hasThoughtParts = true
				}
				total += estimatePartTokens(part)
			}
		}
		if !hasThoughtParts && msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
			total += EstimateTextTokens(*msg.ReasoningContent)
		} else if !hasThoughtParts && len(msg.ThinkingBlocks) > 0 {
			for _, tb := range msg.ThinkingBlocks {
				if tb.Thinking != "" {
					total += EstimateTextTokens(tb.Thinking)
				} else if tb.Data != "" {
					est := len(tb.Data) / 8
					if est < 16 {
						est = 16
					}
					total += est
				}
			}
		}
		if msg.Refusal != nil && *msg.Refusal != "" {
			total += EstimateTextTokens(*msg.Refusal)
		}
		for _, tc := range msg.ToolCalls {
			total += chatToolCallOverhead
			if tc.Id != "" {
				total += EstimateTextTokens(tc.Id)
			}
			if tc.Function != nil {
				total += EstimateTextTokens(tc.Function.Name)
				total += EstimateTextTokens(tc.Function.Arguments)
			}
		}
		if msg.FunctionCall != nil {
			total += chatToolCallOverhead
			total += EstimateTextTokens(msg.FunctionCall.Name)
			total += EstimateTextTokens(msg.FunctionCall.Arguments)
		}
	}

	for _, tool := range req.Tools {
		total += chatToolSchemaOverhead
		total += EstimateTextTokens(tool.Type)
		total += EstimateTextTokens(tool.Function.Name)
		if tool.Function.Description != nil {
			total += EstimateTextTokens(*tool.Function.Description)
		}
		if tool.Function.Parameters != nil {
			total += estimateSchemaValueTokens(tool.Function.Parameters)
		}
		if len(tool.RawAnthropic) > 0 && tool.Function.Name == "" {
			total += estimateRawJSONBytesTokens(tool.RawAnthropic)
		}
		if len(tool.Custom) > 0 {
			total += estimateRawJSONBytesTokens(tool.Custom)
		}
	}

	for _, fn := range req.Functions {
		total += chatToolSchemaOverhead + EstimateTextTokens(fn.Name)
		if fn.Description != nil {
			total += EstimateTextTokens(*fn.Description)
		}
		if fn.Parameters != nil {
			total += estimateSchemaValueTokens(fn.Parameters)
		}
	}

	if req.ToolChoice != nil {
		if req.ToolChoice.Value != nil {
			total += 2 + EstimateTextTokens(string(*req.ToolChoice.Value))
		}
		if req.ToolChoice.Struct != nil {
			total += 4 + EstimateTextTokens(req.ToolChoice.Struct.Type)
			if req.ToolChoice.Struct.Function != nil {
				total += EstimateTextTokens(req.ToolChoice.Struct.Function.Name)
			}
		}
	}

	if req.ResponseFormat != nil && req.ResponseFormat.JsonSchema != nil {
		total += chatSchemaOverhead + EstimateTextTokens(req.ResponseFormat.JsonSchema.Name)
		if req.ResponseFormat.JsonSchema.Description != nil {
			total += EstimateTextTokens(*req.ResponseFormat.JsonSchema.Description)
		}
		if req.ResponseFormat.JsonSchema.Schema != nil {
			total += estimateSchemaValueTokens(req.ResponseFormat.JsonSchema.Schema)
		}
	}

	if len(req.Messages) > 0 {
		total += chatReplyPrimingTokens
	}

	return total
}

// estimateRawJSONBytesTokens estimates tokens directly from raw JSON byte length
// (~3 bytes/token for punctuation-heavy JSON) without marshaling or string copying.
func estimateRawJSONBytesTokens(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	tokens := (len(raw) + 2) / 3
	if tokens < 1 {
		return 1
	}
	return tokens
}

// estimateSchemaValueTokens estimates tokens for JSON schema / parameter values
// without allocating via json.Marshal when the value is already raw JSON bytes
// or an in-memory *orderedmap.Map / map / slice structure.
func estimateSchemaValueTokens(v any) int {
	switch val := v.(type) {
	case nil:
		return 0
	case json.RawMessage:
		return estimateRawJSONBytesTokens(val)
	case []byte:
		return estimateRawJSONBytesTokens(val)
	case string:
		return EstimateTextTokens(val) + 1
	case *orderedmap.Map:
		if val == nil {
			return 0
		}
		total := 2 // opening/closing braces
		for _, k := range val.Keys() {
			total += EstimateTextTokens(k) + 2 // key quotes + colon/comma
			if child, ok := val.Get(k); ok {
				total += estimateSchemaValueTokens(child)
			}
		}
		return total
	case map[string]any:
		total := 2
		for k, child := range val {
			total += EstimateTextTokens(k) + 2
			total += estimateSchemaValueTokens(child)
		}
		return total
	case []any:
		total := 2
		for _, elem := range val {
			total += estimateSchemaValueTokens(elem) + 1
		}
		return total
	case []string:
		total := 2
		for _, s := range val {
			total += EstimateTextTokens(s) + 2
		}
		return total
	case bool, int, int32, int64, uint, uint32, uint64, float32, float64:
		return 1
	default:
		if raw, err := json.Marshal(val); err == nil {
			return estimateRawJSONBytesTokens(raw)
		}
		return 0
	}
}

// EstimateContextWindow compares inputTokens against the model's configured
// context window in the pricing catalog. Unknown models report ContextWindow=0.
func EstimateContextWindow(provider, model string, inputTokens int) ContextWindowEstimate {
	if inputTokens < 0 {
		inputTokens = 0
	}
	window := cost.ContextWindow(provider, model)
	est := ContextWindowEstimate{
		Model:         model,
		InputTokens:   inputTokens,
		ContextWindow: window,
	}
	if window > 0 {
		if inputTokens > window {
			est.RemainingTokens = 0
			est.ExceedsWindow = true
		} else {
			est.RemainingTokens = window - inputTokens
		}
	}
	return est
}

// CountTokens estimates input tokens for POST /v1/tokens/count requests,
// supporting plain text and/or chat messages and tool definitions.
func CountTokens(req *openai.TokenCountRequest) (*openai.TokenCountResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("token count request is required")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	if req.Text == nil && len(req.Messages) == 0 {
		return nil, fmt.Errorf("either text or messages is required")
	}

	total := 0
	if req.Text != nil {
		total += EstimateTextTokens(*req.Text)
	}
	if len(req.Messages) > 0 || len(req.Tools) > 0 {
		total += EstimateChatTokens(&openai.ChatCompletionRequest{
			Model:    model,
			Messages: req.Messages,
			Tools:    req.Tools,
		})
	}

	tokens := clampInt32(total)
	return &openai.TokenCountResponse{
		Model:       model,
		InputTokens: tokens,
		TotalTokens: tokens,
		Estimated:   true,
	}, nil
}

// WriteOpenAIError writes a standard OpenAI JSON error envelope to w.
func WriteOpenAIError(w http.ResponseWriter, statusCode int, errType, code, message string) {
	if errType == "" {
		errType = defaultOpenAIErrorType(statusCode)
	}
	var codePtr *string
	if code != "" {
		c := code
		codePtr = &c
	}
	payload, err := json.Marshal(OpenAIErrorEnvelope{
		Error: OpenAIErrorDetail{
			Message: message,
			Type:    errType,
			Param:   nil,
			Code:    codePtr,
		},
	})
	if err != nil {
		payload = []byte(`{"error":{"message":"internal error","type":"server_error","param":null,"code":null}}`)
		statusCode = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func defaultOpenAIErrorType(statusCode int) string {
	switch {
	case statusCode == http.StatusUnauthorized:
		return "authentication_error"
	case statusCode == http.StatusForbidden:
		return "permission_error"
	case statusCode == http.StatusNotFound:
		return "not_found_error"
	case statusCode == http.StatusTooManyRequests:
		return "rate_limit_error"
	case statusCode >= http.StatusInternalServerError:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}
