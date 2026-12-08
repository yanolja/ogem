package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const geminiV1BetaModelsPrefix = "/v1beta/models/"

// GeminiGenerateContentRequest represents a native Google Generative Language
// API v1beta POST /v1beta/models/{model}:generateContent (and :streamGenerateContent)
// request body.
type GeminiGenerateContentRequest struct {
	Model             string                  `json:"model,omitempty"`
	Contents          []GeminiContent         `json:"contents"`
	SystemInstruction *GeminiContent          `json:"systemInstruction,omitempty"`
	GenerationConfig  *GeminiGenerationConfig `json:"generationConfig,omitempty"`
	SafetySettings    []GeminiSafetySetting   `json:"safetySettings,omitempty"`
	Tools             []GeminiTool            `json:"tools,omitempty"`
	ToolConfig        *GeminiToolConfig       `json:"toolConfig,omitempty"`
}

// GeminiSafetySetting configures content safety blocking thresholds on
// Gemini generateContent requests.
type GeminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

// GeminiGenerationConfig configures sampling, output limits, structured output,
// and native thinking behavior for Gemini generateContent requests.
type GeminiGenerationConfig struct {
	Temperature      *float32              `json:"temperature,omitempty"`
	TopP             *float32              `json:"topP,omitempty"`
	TopK             *int32                `json:"topK,omitempty"`
	CandidateCount   *int32                `json:"candidateCount,omitempty"`
	MaxOutputTokens  *int32                `json:"maxOutputTokens,omitempty"`
	StopSequences    []string              `json:"stopSequences,omitempty"`
	ResponseMimeType string                `json:"responseMimeType,omitempty"`
	ResponseSchema   json.RawMessage       `json:"responseSchema,omitempty"`
	ThinkingConfig   *GeminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

// GeminiThinkingConfig configures native Gemini reasoning/thought generation.
type GeminiThinkingConfig struct {
	ThinkingBudget  *int32 `json:"thinkingBudget,omitempty"`
	IncludeThoughts bool   `json:"includeThoughts,omitempty"`
}

// GeminiTool groups function declarations available to the model.
type GeminiTool struct {
	FunctionDeclarations []GeminiFunctionDeclaration `json:"functionDeclarations,omitempty"`
}

// GeminiFunctionDeclaration declares a single callable function schema.
type GeminiFunctionDeclaration struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	Parameters           json.RawMessage `json:"parameters,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

// GeminiToolConfig controls how the model invokes declared tools.
type GeminiToolConfig struct {
	FunctionCallingConfig *GeminiFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

// GeminiFunctionCallingConfig constrains function calling mode and allowed functions.
type GeminiFunctionCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// GeminiContent represents a single conversational turn ("user" or "model") or
// system instruction made of ordered parts.
type GeminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts"`
}

// GeminiPart represents one typed unit of content within a GeminiContent turn.
type GeminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	InlineData       *GeminiBlob             `json:"inlineData,omitempty"`
	FileData         *GeminiFileData         `json:"fileData,omitempty"`
	FunctionCall     *GeminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *GeminiFunctionResponse `json:"functionResponse,omitempty"`
}

// GeminiBlob carries base64-encoded inline media bytes and MIME type.
type GeminiBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// GeminiFileData references media by URI and optional MIME type.
type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

// GeminiFunctionCall represents a model-predicted function invocation.
type GeminiFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// GeminiFunctionResponse carries the structured JSON result of a function call.
type GeminiFunctionResponse struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// GeminiGenerateContentResponse represents a native Google Generative Language
// API v1beta generateContent response or SSE stream chunk.
type GeminiGenerateContentResponse struct {
	Candidates    []GeminiCandidate    `json:"candidates,omitempty"`
	UsageMetadata *GeminiUsageMetadata `json:"usageMetadata,omitempty"`
	ModelVersion  string               `json:"modelVersion,omitempty"`
}

// GeminiCandidate represents a single generated response candidate.
type GeminiCandidate struct {
	Content      *GeminiContent `json:"content,omitempty"`
	FinishReason string         `json:"finishReason,omitempty"`
	Index        int32          `json:"index"`
}

// GeminiUsageMetadata reports prompt, output, cached, and thought token counts.
type GeminiUsageMetadata struct {
	PromptTokenCount        int32 `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount    int32 `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount         int32 `json:"totalTokenCount,omitempty"`
	CachedContentTokenCount int32 `json:"cachedContentTokenCount,omitempty"`
	ThoughtsTokenCount      int32 `json:"thoughtsTokenCount,omitempty"`
}

// GeminiCountTokensRequest represents POST /v1beta/models/{model}:countTokens input.
type GeminiCountTokensRequest struct {
	Contents               []GeminiContent               `json:"contents,omitempty"`
	SystemInstruction      *GeminiContent                `json:"systemInstruction,omitempty"`
	Tools                  []GeminiTool                  `json:"tools,omitempty"`
	GenerateContentRequest *GeminiGenerateContentRequest `json:"generateContentRequest,omitempty"`
}

// GeminiCountTokensResponse represents POST /v1beta/models/{model}:countTokens output.
type GeminiCountTokensResponse struct {
	TotalTokens int `json:"totalTokens"`
}

// GeminiModelInfo describes a model returned by GET /v1beta/models.
type GeminiModelInfo struct {
	Name                       string   `json:"name"`
	Version                    string   `json:"version,omitempty"`
	DisplayName                string   `json:"displayName,omitempty"`
	Description                string   `json:"description,omitempty"`
	InputTokenLimit            int32    `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           int32    `json:"outputTokenLimit,omitempty"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
}

// GeminiModelListResponse represents the response payload for GET /v1beta/models.
type GeminiModelListResponse struct {
	Models        []GeminiModelInfo `json:"models"`
	NextPageToken string            `json:"nextPageToken,omitempty"`
}

// GeminiErrorEnvelope is the standard Google API JSON error payload.
type GeminiErrorEnvelope struct {
	Error GeminiErrorDetail `json:"error"`
}

// GeminiErrorDetail describes an error inside GeminiErrorEnvelope.
type GeminiErrorDetail struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

// ParseGeminiModelAction parses a Gemini v1beta model action path such as
// "/v1beta/models/gemini-3.8-flash:generateContent" or
// "/v1beta/models/openai/gpt-6.2-sol:streamGenerateContent".
// It fails closed on unsupported prefixes/actions, empty segments, whitespace,
// control characters, percent-encoding, or path traversal ("..").
func ParseGeminiModelAction(path string) (model string, action string, ok bool) {
	if !strings.HasPrefix(path, geminiV1BetaModelsPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, geminiV1BetaModelsPrefix)
	if rest == "" {
		return "", "", false
	}
	if hasUnsafePathChars(rest) {
		return "", "", false
	}

	colonIdx := strings.LastIndex(rest, ":")
	if colonIdx <= 0 || colonIdx >= len(rest)-1 {
		return "", "", false
	}

	modelPart := rest[:colonIdx]
	actionPart := rest[colonIdx+1:]

	switch actionPart {
	case "generateContent", "streamGenerateContent", "countTokens":
	default:
		return "", "", false
	}

	if !isValidGeminiModelPath(modelPart) {
		return "", "", false
	}

	return modelPart, actionPart, true
}

func hasUnsafePathChars(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b == 0x7f || b == '\\' || b == '?' || b == '#' || b == '%' {
			return true
		}
	}
	return false
}

func isValidGeminiModelPath(model string) bool {
	if model == "" || strings.HasPrefix(model, "/") || strings.HasSuffix(model, "/") {
		return false
	}
	if strings.Contains(model, "..") {
		return false
	}
	for _, seg := range strings.Split(model, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// GeminiToOpenAI translates a native Google Gemini generateContent request into
// ogem's canonical OpenAI ChatCompletionRequest. Validation fails closed on
// missing, malformed, or unsupported fields.
func GeminiToOpenAI(model string, req *GeminiGenerateContentRequest) (*openai.ChatCompletionRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini request is required")
	}
	cleanModel := normalizeGeminiModelName(model)
	if cleanModel == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(req.Contents) == 0 {
		return nil, fmt.Errorf("contents must not be empty")
	}

	messages := make([]openai.Message, 0, len(req.Contents)+1)

	if req.SystemInstruction != nil && len(req.SystemInstruction.Parts) > 0 {
		sysMsg, hasSys, err := translateGeminiSystemInstruction(req.SystemInstruction)
		if err != nil {
			return nil, err
		}
		if hasSys {
			messages = append(messages, sysMsg)
		}
	}

	tracker := newGeminiCallTracker()
	for i, content := range req.Contents {
		translated, err := translateGeminiContent(content, i, tracker)
		if err != nil {
			return nil, err
		}
		messages = append(messages, translated...)
	}

	out := &openai.ChatCompletionRequest{
		Model:    cleanModel,
		Messages: messages,
	}

	if req.GenerationConfig != nil {
		if err := applyGeminiGenerationConfig(out, req.GenerationConfig); err != nil {
			return nil, err
		}
	}

	if len(req.SafetySettings) > 0 {
		settings, err := translateGeminiSafetySettings(req.SafetySettings)
		if err != nil {
			return nil, err
		}
		out.SafetySettings = settings
	}

	if len(req.Tools) > 0 {
		tools, err := translateGeminiTools(req.Tools)
		if err != nil {
			return nil, err
		}
		if len(tools) > 0 {
			out.Tools = tools
		}
	}

	if req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig != nil {
		if err := applyGeminiToolConfig(out, req.ToolConfig.FunctionCallingConfig); err != nil {
			return nil, err
		}
	}

	return out, nil
}

func normalizeGeminiModelName(model string) string {
	trimmed := strings.TrimSpace(model)
	trimmed = strings.TrimPrefix(trimmed, "models/")
	return strings.TrimSpace(trimmed)
}

func translateGeminiSystemInstruction(sys *GeminiContent) (openai.Message, bool, error) {
	textParts := make([]string, 0, len(sys.Parts))
	for i, part := range sys.Parts {
		if part.InlineData != nil || part.FileData != nil || part.FunctionCall != nil || part.FunctionResponse != nil {
			return openai.Message{}, false, fmt.Errorf("systemInstruction.parts[%d] only supports text parts", i)
		}
		if part.Text != "" {
			textParts = append(textParts, part.Text)
		}
	}
	if len(textParts) == 0 {
		return openai.Message{}, false, nil
	}
	joined := strings.Join(textParts, "\n")
	return openai.Message{
		Role:    "system",
		Content: &openai.MessageContent{String: &joined},
	}, true, nil
}

type geminiCallTracker struct {
	nextIndex int
	pending   map[string][]string
}

func newGeminiCallTracker() *geminiCallTracker {
	return &geminiCallTracker{
		pending: make(map[string][]string),
	}
}

func (c *geminiCallTracker) allocateCallID(name string) string {
	id := fmt.Sprintf("call_%s_%d", name, c.nextIndex)
	c.nextIndex++
	c.pending[name] = append(c.pending[name], id)
	return id
}

func (c *geminiCallTracker) matchResponseID(name string) string {
	queue := c.pending[name]
	if len(queue) > 0 {
		id := queue[0]
		if len(queue) == 1 {
			delete(c.pending, name)
		} else {
			c.pending[name] = queue[1:]
		}
		return id
	}
	id := fmt.Sprintf("call_%s_%d", name, c.nextIndex)
	c.nextIndex++
	return id
}

func countGeminiPartFields(part GeminiPart) int {
	count := 0
	if part.Text != "" {
		count++
	}
	if part.InlineData != nil {
		count++
	}
	if part.FileData != nil {
		count++
	}
	if part.FunctionCall != nil {
		count++
	}
	if part.FunctionResponse != nil {
		count++
	}
	return count
}

func translateGeminiContent(content GeminiContent, idx int, tracker *geminiCallTracker) ([]openai.Message, error) {
	if len(content.Parts) == 0 {
		return nil, fmt.Errorf("contents[%d] parts must not be empty", idx)
	}

	role := strings.ToLower(strings.TrimSpace(content.Role))
	switch role {
	case "", "user":
		return translateGeminiUserParts(content.Parts, idx, tracker, false)
	case "function":
		return translateGeminiUserParts(content.Parts, idx, tracker, true)
	case "model":
		return translateGeminiModelParts(content.Parts, idx, tracker)
	default:
		return nil, fmt.Errorf("contents[%d] has unsupported role %q", idx, content.Role)
	}
}

func translateGeminiUserParts(parts []GeminiPart, msgIdx int, tracker *geminiCallTracker, functionOnly bool) ([]openai.Message, error) {
	var toolMsgs []openai.Message
	var userParts []openai.Part

	for i, part := range parts {
		fieldCount := countGeminiPartFields(part)
		if fieldCount == 0 {
			return nil, fmt.Errorf("contents[%d].parts[%d] has no content", msgIdx, i)
		}
		if fieldCount > 1 {
			return nil, fmt.Errorf("contents[%d].parts[%d] must set exactly one content field", msgIdx, i)
		}
		if part.Thought {
			return nil, fmt.Errorf("contents[%d].parts[%d] thought part is only valid in model content", msgIdx, i)
		}
		if part.FunctionCall != nil {
			return nil, fmt.Errorf("contents[%d].parts[%d] functionCall is only valid in model content", msgIdx, i)
		}

		if part.FunctionResponse != nil {
			name := strings.TrimSpace(part.FunctionResponse.Name)
			if name == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionResponse requires name", msgIdx, i)
			}
			payloadStr, err := compactJSONPayload(part.FunctionResponse.Response, false)
			if err != nil {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionResponse has invalid JSON response: %w", msgIdx, i, err)
			}
			callID := tracker.matchResponseID(name)
			toolMsgs = append(toolMsgs, openai.Message{
				Role:       "tool",
				ToolCallId: &callID,
				Content:    &openai.MessageContent{String: &payloadStr},
			})
			continue
		}

		if functionOnly {
			return nil, fmt.Errorf("contents[%d].parts[%d] function role only supports functionResponse parts", msgIdx, i)
		}

		switch {
		case part.Text != "":
			userParts = append(userParts, newTextPart(part.Text, nil))

		case part.InlineData != nil:
			mimeType := strings.TrimSpace(part.InlineData.MimeType)
			data := strings.TrimSpace(part.InlineData.Data)
			if mimeType == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] inlineData requires mimeType", msgIdx, i)
			}
			if data == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] inlineData requires data", msgIdx, i)
			}
			dataURI := "data:" + mimeType + ";base64," + data
			userParts = append(userParts, newImagePart(dataURI, "", nil))

		case part.FileData != nil:
			fileURI := strings.TrimSpace(part.FileData.FileURI)
			if fileURI == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] fileData requires fileUri", msgIdx, i)
			}
			userParts = append(userParts, newImagePart(fileURI, "", nil))
		}
	}

	// Emit role:"tool" messages before any trailing user text/image parts so
	// every tool_call_id immediately follows the preceding assistant tool_calls.
	out := make([]openai.Message, 0, len(toolMsgs)+1)
	out = append(out, toolMsgs...)

	if len(userParts) > 0 {
		if len(userParts) == 1 && userParts[0].Type == "text" {
			text := userParts[0].GetText()
			out = append(out, openai.Message{
				Role:    "user",
				Content: &openai.MessageContent{String: &text},
			})
		} else {
			out = append(out, openai.Message{
				Role:    "user",
				Content: &openai.MessageContent{Parts: userParts},
			})
		}
	}

	return out, nil
}

func translateGeminiModelParts(parts []GeminiPart, msgIdx int, tracker *geminiCallTracker) ([]openai.Message, error) {
	var thinkingParts []string
	var thoughtSigs []string
	var textParts []openai.Part
	var toolCalls []openai.ToolCall

	for i, part := range parts {
		fieldCount := countGeminiPartFields(part)
		if fieldCount == 0 {
			if part.ThoughtSignature != "" {
				tp := newTextPart("", nil)
				tp.ThoughtSignature = part.ThoughtSignature
				textParts = append(textParts, tp)
				continue
			}
			return nil, fmt.Errorf("contents[%d].parts[%d] has no content", msgIdx, i)
		}
		if fieldCount > 1 {
			return nil, fmt.Errorf("contents[%d].parts[%d] must set exactly one content field", msgIdx, i)
		}

		switch {
		case part.Text != "":
			if part.Thought {
				thinkingParts = append(thinkingParts, part.Text)
				if part.ThoughtSignature != "" {
					thoughtSigs = append(thoughtSigs, part.ThoughtSignature)
				}
			} else {
				tp := newTextPart(part.Text, nil)
				tp.ThoughtSignature = part.ThoughtSignature
				textParts = append(textParts, tp)
			}

		case part.FunctionCall != nil:
			name := strings.TrimSpace(part.FunctionCall.Name)
			if name == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionCall requires name", msgIdx, i)
			}
			args, err := compactJSONPayload(part.FunctionCall.Args, true)
			if err != nil {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionCall has invalid JSON args: %w", msgIdx, i, err)
			}
			callID := tracker.allocateCallID(name)
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   callID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      name,
					Arguments: args,
				},
				ThoughtSignature: part.ThoughtSignature,
			})

		case part.FunctionResponse != nil:
			return nil, fmt.Errorf("contents[%d].parts[%d] functionResponse is not valid in model content", msgIdx, i)

		default:
			return nil, fmt.Errorf("contents[%d].parts[%d] unsupported media part in model content", msgIdx, i)
		}
	}

	// Preserve any thoughtSignature that appeared directly on a thought:true part.
	for _, sig := range thoughtSigs {
		attached := false
		for idx := range toolCalls {
			if toolCalls[idx].ThoughtSignature == "" {
				toolCalls[idx].ThoughtSignature = sig
				attached = true
				break
			}
		}
		if !attached {
			for idx := range textParts {
				if textParts[idx].ThoughtSignature == "" {
					textParts[idx].ThoughtSignature = sig
					attached = true
					break
				}
			}
		}
		if !attached {
			tp := newTextPart("", nil)
			tp.ThoughtSignature = sig
			textParts = append(textParts, tp)
		}
	}

	msg := openai.Message{
		Role:      "assistant",
		ToolCalls: toolCalls,
	}
	if len(thinkingParts) > 0 {
		reasoning := strings.Join(thinkingParts, "\n")
		msg.ReasoningContent = &reasoning
	}
	if len(textParts) == 1 && textParts[0].ThoughtSignature == "" {
		text := textParts[0].GetText()
		msg.Content = &openai.MessageContent{String: &text}
	} else if len(textParts) > 0 {
		msg.Content = &openai.MessageContent{Parts: textParts}
	}

	return []openai.Message{msg}, nil
}

func translateGeminiSafetySettings(in []GeminiSafetySetting) ([]openai.SafetySetting, error) {
	out := make([]openai.SafetySetting, 0, len(in))
	for i, s := range in {
		cat := strings.TrimSpace(s.Category)
		thr := strings.TrimSpace(s.Threshold)
		if cat == "" {
			return nil, fmt.Errorf("safetySettings[%d] category is required", i)
		}
		if thr == "" {
			return nil, fmt.Errorf("safetySettings[%d] threshold is required", i)
		}
		out = append(out, openai.SafetySetting{
			Category:  cat,
			Threshold: thr,
		})
	}
	return out, nil
}

func compactJSONPayload(raw json.RawMessage, requireObject bool) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}", nil
	}
	if !json.Valid(trimmed) {
		return "", fmt.Errorf("invalid JSON")
	}
	if requireObject && (trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}') {
		return "", fmt.Errorf("expected JSON object")
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return "", err
	}
	return compacted.String(), nil
}

func applyGeminiGenerationConfig(out *openai.ChatCompletionRequest, gc *GeminiGenerationConfig) error {
	out.Temperature = cloneFloat32Ptr(gc.Temperature)
	out.TopP = cloneFloat32Ptr(gc.TopP)

	if gc.TopK != nil && *gc.TopK < 0 {
		return fmt.Errorf("topK must be non-negative")
	}
	if gc.CandidateCount != nil {
		if *gc.CandidateCount <= 0 {
			return fmt.Errorf("candidateCount must be positive")
		}
		out.CandidateCount = cloneInt32Ptr(gc.CandidateCount)
	}
	if gc.MaxOutputTokens != nil {
		if *gc.MaxOutputTokens < 0 {
			return fmt.Errorf("maxOutputTokens must be non-negative")
		}
		if *gc.MaxOutputTokens > 0 {
			out.MaxTokens = cloneInt32Ptr(gc.MaxOutputTokens)
		}
	}
	if len(gc.StopSequences) > 0 {
		seqs := make([]string, len(gc.StopSequences))
		copy(seqs, gc.StopSequences)
		out.StopSequences = &openai.StopSequences{Sequences: seqs}
	}

	if err := applyGeminiResponseFormat(out, gc.ResponseMimeType, gc.ResponseSchema); err != nil {
		return err
	}

	if gc.ThinkingConfig != nil {
		tc, err := translateGeminiThinkingConfig(gc.ThinkingConfig)
		if err != nil {
			return err
		}
		out.Thinking = tc
	}

	return nil
}

func applyGeminiResponseFormat(out *openai.ChatCompletionRequest, rawMimeType string, rawSchema json.RawMessage) error {
	mimeType := strings.ToLower(strings.TrimSpace(rawMimeType))
	trimmedSchema := bytes.TrimSpace(rawSchema)
	hasSchema := len(trimmedSchema) > 0 && !bytes.Equal(trimmedSchema, []byte("null"))

	switch mimeType {
	case "":
		if !hasSchema {
			return nil
		}
		schema, err := parseGeminiSchema(trimmedSchema)
		if err != nil {
			return fmt.Errorf("invalid responseSchema: %w", err)
		}
		out.ResponseFormat = &openai.ResponseFormat{
			Type: "json_schema",
			JsonSchema: &openai.JsonSchema{
				Name:   "response_schema",
				Schema: schema,
			},
		}
		return nil

	case "text/plain":
		if hasSchema {
			return fmt.Errorf("responseSchema requires responseMimeType application/json")
		}
		return nil

	case "application/json":
		if hasSchema {
			schema, err := parseGeminiSchema(trimmedSchema)
			if err != nil {
				return fmt.Errorf("invalid responseSchema: %w", err)
			}
			out.ResponseFormat = &openai.ResponseFormat{
				Type: "json_schema",
				JsonSchema: &openai.JsonSchema{
					Name:   "response_schema",
					Schema: schema,
				},
			}
			return nil
		}
		out.ResponseFormat = &openai.ResponseFormat{Type: "json_object"}
		return nil

	default:
		return fmt.Errorf("unsupported responseMimeType %q", rawMimeType)
	}
}

func parseGeminiSchema(raw json.RawMessage) (*orderedmap.Map, error) {
	schema, err := unmarshalOrderedMap(raw)
	if err != nil {
		return nil, err
	}
	normalizeGeminiSchemaMap(schema)
	return schema, nil
}

// normalizeGeminiSchemaMap lowers OpenAPI/Gemini uppercase type names
// ("OBJECT", "STRING", etc.) so schemas work across OpenAI, Anthropic, and
// Gemini backends alike.
func normalizeGeminiSchemaMap(m *orderedmap.Map) {
	if m == nil {
		return
	}
	for _, entry := range m.Entries() {
		switch v := entry.Value.(type) {
		case string:
			if entry.Key == "type" {
				if lowered, ok := normalizeGeminiSchemaType(v); ok {
					m.Set(entry.Key, lowered)
				}
			}
		case *orderedmap.Map:
			normalizeGeminiSchemaMap(v)
		case []any:
			normalizeGeminiSchemaSlice(v)
		}
	}
}

func normalizeGeminiSchemaSlice(items []any) {
	for _, item := range items {
		switch v := item.(type) {
		case *orderedmap.Map:
			normalizeGeminiSchemaMap(v)
		case map[string]any:
			normalizeGeminiGenericMap(v)
		case []any:
			normalizeGeminiSchemaSlice(v)
		}
	}
}

func normalizeGeminiGenericMap(m map[string]any) {
	for k, val := range m {
		switch v := val.(type) {
		case string:
			if k == "type" {
				if lowered, ok := normalizeGeminiSchemaType(v); ok {
					m[k] = lowered
				}
			}
		case map[string]any:
			normalizeGeminiGenericMap(v)
		case []any:
			normalizeGeminiSchemaSlice(v)
		}
	}
}

func normalizeGeminiSchemaType(s string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "OBJECT":
		return "object", true
	case "STRING":
		return "string", true
	case "INTEGER":
		return "integer", true
	case "NUMBER":
		return "number", true
	case "BOOLEAN":
		return "boolean", true
	case "ARRAY":
		return "array", true
	case "NULL":
		return "null", true
	default:
		return "", false
	}
}

func translateGeminiThinkingConfig(tc *GeminiThinkingConfig) (*openai.ThinkingConfig, error) {
	if tc.ThinkingBudget != nil {
		budget := *tc.ThinkingBudget
		if budget < -1 {
			return nil, fmt.Errorf("thinkingBudget must be >= -1")
		}
		if budget == 0 {
			return &openai.ThinkingConfig{
				Type:         "disabled",
				BudgetTokens: cloneInt32Ptr(tc.ThinkingBudget),
			}, nil
		}
		if budget == -1 {
			return &openai.ThinkingConfig{
				Type: "enabled",
			}, nil
		}
		return &openai.ThinkingConfig{
			Type:         "enabled",
			BudgetTokens: cloneInt32Ptr(tc.ThinkingBudget),
		}, nil
	}

	if tc.IncludeThoughts {
		return &openai.ThinkingConfig{Type: "enabled"}, nil
	}
	return &openai.ThinkingConfig{Type: "disabled"}, nil
}

func translateGeminiTools(geminiTools []GeminiTool) ([]openai.Tool, error) {
	var tools []openai.Tool
	for ti, gt := range geminiTools {
		for fi, decl := range gt.FunctionDeclarations {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				return nil, fmt.Errorf("tools[%d].functionDeclarations[%d] name is required", ti, fi)
			}
			fn := openai.FunctionTool{Name: name}
			if decl.Description != "" {
				desc := decl.Description
				fn.Description = &desc
			}

			rawParams := bytes.TrimSpace(decl.Parameters)
			if len(rawParams) == 0 || bytes.Equal(rawParams, []byte("null")) {
				rawParams = bytes.TrimSpace(decl.ParametersJSONSchema)
			}
			if len(rawParams) > 0 && !bytes.Equal(rawParams, []byte("null")) {
				params, err := parseGeminiSchema(rawParams)
				if err != nil {
					return nil, fmt.Errorf("tool %q has invalid parameters schema: %w", name, err)
				}
				fn.Parameters = params
			}

			tools = append(tools, openai.Tool{
				Type:     "function",
				Function: fn,
			})
		}
	}
	return tools, nil
}

func applyGeminiToolConfig(out *openai.ChatCompletionRequest, fcc *GeminiFunctionCallingConfig) error {
	mode := strings.ToUpper(strings.TrimSpace(fcc.Mode))
	switch mode {
	case "", "MODE_UNSPECIFIED":
		return nil
	case "AUTO":
		v := openai.ToolChoiceAuto
		out.ToolChoice = &openai.ToolChoice{Value: &v}
		return nil
	case "NONE":
		v := openai.ToolChoiceNone
		out.ToolChoice = &openai.ToolChoice{Value: &v}
		return nil
	case "ANY":
		if len(fcc.AllowedFunctionNames) == 1 {
			fnName := strings.TrimSpace(fcc.AllowedFunctionNames[0])
			if fnName == "" {
				return fmt.Errorf("allowedFunctionNames must not contain empty names")
			}
			out.ToolChoice = &openai.ToolChoice{
				Struct: &openai.ToolChoiceStruct{
					Type:     "function",
					Function: &openai.Function{Name: fnName},
				},
			}
			return nil
		}
		if len(fcc.AllowedFunctionNames) > 1 {
			allowed := make(map[string]struct{}, len(fcc.AllowedFunctionNames))
			for _, rawName := range fcc.AllowedFunctionNames {
				fnName := strings.TrimSpace(rawName)
				if fnName == "" {
					return fmt.Errorf("allowedFunctionNames must not contain empty names")
				}
				allowed[fnName] = struct{}{}
			}
			if len(out.Tools) > 0 {
				filtered := make([]openai.Tool, 0, len(out.Tools))
				for _, t := range out.Tools {
					if _, ok := allowed[t.Function.Name]; ok {
						filtered = append(filtered, t)
					}
				}
				if len(filtered) > 0 {
					out.Tools = filtered
				}
			}
		}
		v := openai.ToolChoiceRequired
		out.ToolChoice = &openai.ToolChoice{Value: &v}
		return nil
	default:
		return fmt.Errorf("unsupported functionCallingConfig mode %q", fcc.Mode)
	}
}

// OpenAIToGemini converts an OpenAI ChatCompletionResponse into a native
// GeminiGenerateContentResponse.
func OpenAIToGemini(resp *openai.ChatCompletionResponse, requestedModel string) *GeminiGenerateContentResponse {
	modelVersion := strings.TrimSpace(requestedModel)
	if resp == nil {
		return &GeminiGenerateContentResponse{
			Candidates:   make([]GeminiCandidate, 0),
			ModelVersion: modelVersion,
		}
	}
	if modelVersion == "" {
		modelVersion = resp.Model
	}

	candidates := make([]GeminiCandidate, 0, len(resp.Choices))
	for _, choice := range resp.Choices {
		parts := extractGeminiPartsFromMessage(choice.Message)
		candidates = append(candidates, GeminiCandidate{
			Content: &GeminiContent{
				Role:  "model",
				Parts: parts,
			},
			FinishReason: mapFinishReasonToGemini(choice.FinishReason),
			Index:        choice.Index,
		})
	}

	return &GeminiGenerateContentResponse{
		Candidates:    candidates,
		UsageMetadata: buildGeminiUsage(&resp.Usage),
		ModelVersion:  modelVersion,
	}
}

func extractGeminiPartsFromMessage(msg openai.Message) []GeminiPart {
	parts := make([]GeminiPart, 0)

	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		parts = append(parts, GeminiPart{
			Text:    *msg.ReasoningContent,
			Thought: true,
		})
	}

	emittedContent := false
	if msg.Content != nil {
		if msg.Content.String != nil {
			if *msg.Content.String != "" {
				parts = append(parts, GeminiPart{
					Text: *msg.Content.String,
				})
				emittedContent = true
			}
		} else if len(msg.Content.Parts) > 0 {
			for _, part := range msg.Content.Parts {
				text := part.GetText()
				if text != "" || part.ThoughtSignature != "" {
					parts = append(parts, GeminiPart{
						Text:             text,
						ThoughtSignature: part.ThoughtSignature,
					})
					emittedContent = true
				}
			}
		}
	}
	if !emittedContent && msg.Refusal != nil && *msg.Refusal != "" {
		parts = append(parts, GeminiPart{
			Text: *msg.Refusal,
		})
	}

	for _, tc := range msg.ToolCalls {
		name := ""
		rawArgs := ""
		if tc.Function != nil {
			name = tc.Function.Name
			rawArgs = tc.Function.Arguments
		}
		parts = append(parts, GeminiPart{
			FunctionCall: &GeminiFunctionCall{
				Name: name,
				Args: normalizeJSONObject(rawArgs),
			},
			ThoughtSignature: tc.ThoughtSignature,
		})
	}

	if len(msg.ToolCalls) == 0 && msg.FunctionCall != nil {
		parts = append(parts, GeminiPart{
			FunctionCall: &GeminiFunctionCall{
				Name: msg.FunctionCall.Name,
				Args: normalizeJSONObject(msg.FunctionCall.Arguments),
			},
		})
	}

	return parts
}

func buildGeminiUsage(u *openai.Usage) *GeminiUsageMetadata {
	if u == nil {
		return nil
	}
	total := u.TotalTokens
	if total == 0 && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		total = u.PromptTokens + u.CompletionTokens
	}
	meta := &GeminiUsageMetadata{
		PromptTokenCount:     u.PromptTokens,
		CandidatesTokenCount: u.CompletionTokens,
		TotalTokenCount:      total,
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		meta.CachedContentTokenCount = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		meta.ThoughtsTokenCount = u.CompletionTokensDetails.ReasoningTokens
	}
	return meta
}

func mapFinishReasonToGemini(finishReason string) string {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "", "stop", "tool_calls", "function_call":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	case "recitation":
		return "RECITATION"
	default:
		return "OTHER"
	}
}

type geminiPendingToolCall struct {
	name             string
	args             strings.Builder
	thoughtSignature string
	emitted          bool
}

// GeminiStreamTranslator translates a sequence of OpenAI ChatCompletionStreamResponse
// chunks into authentic Google Gemini v1beta SSE frames ("data: <JSON>\n\n").
// Reasoning deltas emit Thought:true parts, text deltas stream directly, and
// streamed tool-call JSON fragments are buffered per call index until a complete
// JSON object is formed or the stream finishes.
type GeminiStreamTranslator struct {
	model           string
	finished        bool
	emittedFinish   bool
	finishReason    string
	pendingTools    map[int32]*geminiPendingToolCall
	toolOrder       []int32
	nextAutoToolIdx int32
	activeToolIdx   int32
}

// NewGeminiStreamTranslator creates a stateful SSE translator for a single
// Gemini streamGenerateContent response stream.
func NewGeminiStreamTranslator(model string) *GeminiStreamTranslator {
	return &GeminiStreamTranslator{
		model:         strings.TrimSpace(model),
		pendingTools:  make(map[int32]*geminiPendingToolCall),
		activeToolIdx: -1,
	}
}

// TranslateChunk converts one OpenAI stream chunk into zero or more authentic
// Gemini SSE frames ("data: <GeminiGenerateContentResponse JSON>\n\n").
func (t *GeminiStreamTranslator) TranslateChunk(chunk *openai.ChatCompletionStreamResponse) [][]byte {
	if chunk == nil || t.finished {
		return nil
	}
	if t.model == "" && chunk.Model != "" {
		t.model = chunk.Model
	}

	var chunkUsage *GeminiUsageMetadata
	if chunk.Usage != nil {
		chunkUsage = buildGeminiUsage(chunk.Usage)
	}

	if len(chunk.Choices) == 0 {
		if chunkUsage != nil {
			if frame := formatGeminiSSEFrame(&GeminiGenerateContentResponse{
				UsageMetadata: chunkUsage,
				ModelVersion:  t.model,
			}); frame != nil {
				return [][]byte{frame}
			}
		}
		return nil
	}

	choice := chunk.Choices[0]
	delta := choice.Delta

	parts := make([]GeminiPart, 0)
	deltaSig := ""
	if delta.ThoughtSignature != nil {
		deltaSig = *delta.ThoughtSignature
	}

	if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
		gp := GeminiPart{
			Text:    *delta.ReasoningContent,
			Thought: true,
		}
		if deltaSig != "" && (delta.Content == nil || *delta.Content == "") && len(delta.ToolCalls) == 0 {
			gp.ThoughtSignature = deltaSig
			deltaSig = ""
		}
		parts = append(parts, gp)
	}

	if delta.Content != nil && *delta.Content != "" {
		gp := GeminiPart{
			Text: *delta.Content,
		}
		if deltaSig != "" {
			gp.ThoughtSignature = deltaSig
			deltaSig = ""
		}
		parts = append(parts, gp)
	}

	if delta.Refusal != nil && *delta.Refusal != "" {
		parts = append(parts, GeminiPart{
			Text: *delta.Refusal,
		})
	}

	for _, tc := range delta.ToolCalls {
		callIdx := t.resolveToolIndex(tc)
		name := ""
		argsDelta := ""
		if tc.Function != nil {
			name = tc.Function.Name
			argsDelta = tc.Function.Arguments
		}
		tcSig := tc.ThoughtSignature
		if tcSig == "" && deltaSig != "" {
			tcSig = deltaSig
			deltaSig = ""
		}
		if part, ready := t.accumulateToolCall(callIdx, name, argsDelta, tcSig); ready {
			parts = append(parts, part)
		}
	}

	if len(delta.ToolCalls) == 0 && delta.FunctionCall != nil {
		callIdx := t.activeToolIdx
		if callIdx < 0 || delta.FunctionCall.Name != "" {
			callIdx = t.nextAutoToolIdx
			t.nextAutoToolIdx++
			t.activeToolIdx = callIdx
		}
		fnSig := deltaSig
		deltaSig = ""
		if part, ready := t.accumulateToolCall(callIdx, delta.FunctionCall.Name, delta.FunctionCall.Arguments, fnSig); ready {
			parts = append(parts, part)
		}
	}

	if deltaSig != "" {
		parts = append(parts, GeminiPart{
			ThoughtSignature: deltaSig,
		})
	}

	finishReason := ""
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		t.finishReason = *choice.FinishReason
		finishReason = mapFinishReasonToGemini(*choice.FinishReason)
		parts = append(parts, t.flushPendingTools()...)
	}

	if len(parts) == 0 && finishReason == "" && chunkUsage == nil {
		return nil
	}

	resp := &GeminiGenerateContentResponse{
		ModelVersion: t.model,
	}
	if len(parts) > 0 || finishReason != "" {
		cand := GeminiCandidate{
			FinishReason: finishReason,
			Index:        choice.Index,
		}
		if len(parts) > 0 {
			cand.Content = &GeminiContent{
				Role:  "model",
				Parts: parts,
			}
		}
		resp.Candidates = []GeminiCandidate{cand}
		if finishReason != "" {
			t.emittedFinish = true
		}
	}
	if chunkUsage != nil {
		resp.UsageMetadata = chunkUsage
	}

	frame := formatGeminiSSEFrame(resp)
	if frame == nil {
		return nil
	}
	return [][]byte{frame}
}

// FinishFrames flushes any buffered tool calls or un-emitted finish reason into
// a final Gemini SSE frame. Subsequent calls are safe no-ops.
func (t *GeminiStreamTranslator) FinishFrames() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true

	flushedTools := t.flushPendingTools()
	if len(flushedTools) == 0 && t.emittedFinish {
		return nil
	}

	cand := GeminiCandidate{
		FinishReason: mapFinishReasonToGemini(t.finishReason),
		Index:        0,
	}
	if len(flushedTools) > 0 {
		cand.Content = &GeminiContent{
			Role:  "model",
			Parts: flushedTools,
		}
	}
	t.emittedFinish = true

	frame := formatGeminiSSEFrame(&GeminiGenerateContentResponse{
		Candidates:   []GeminiCandidate{cand},
		ModelVersion: t.model,
	})
	if frame == nil {
		return nil
	}
	return [][]byte{frame}
}

func (t *GeminiStreamTranslator) resolveToolIndex(tc openai.ToolCallDelta) int32 {
	if tc.Index != nil && *tc.Index >= 0 {
		idx := *tc.Index
		if idx >= t.nextAutoToolIdx {
			t.nextAutoToolIdx = idx + 1
		}
		t.activeToolIdx = idx
		return idx
	}
	startsNew := (tc.Id != nil && *tc.Id != "") || (tc.Function != nil && tc.Function.Name != "")
	if startsNew || t.activeToolIdx < 0 {
		idx := t.nextAutoToolIdx
		t.nextAutoToolIdx++
		t.activeToolIdx = idx
		return idx
	}
	return t.activeToolIdx
}

func (t *GeminiStreamTranslator) accumulateToolCall(callIdx int32, name, argsDelta, thoughtSig string) (GeminiPart, bool) {
	pending, exists := t.pendingTools[callIdx]
	if !exists {
		pending = &geminiPendingToolCall{}
		t.pendingTools[callIdx] = pending
		t.toolOrder = append(t.toolOrder, callIdx)
	}
	if pending.emitted {
		return GeminiPart{}, false
	}
	if name != "" {
		pending.name = name
	}
	if argsDelta != "" {
		pending.args.WriteString(argsDelta)
	}
	if thoughtSig != "" {
		pending.thoughtSignature = thoughtSig
	}
	if pending.name == "" {
		return GeminiPart{}, false
	}
	if argsJSON, ok := completeJSONObject(pending.args.String()); ok {
		pending.emitted = true
		return GeminiPart{
			FunctionCall: &GeminiFunctionCall{
				Name: pending.name,
				Args: argsJSON,
			},
			ThoughtSignature: pending.thoughtSignature,
		}, true
	}
	return GeminiPart{}, false
}

func (t *GeminiStreamTranslator) flushPendingTools() []GeminiPart {
	if len(t.toolOrder) == 0 {
		return nil
	}
	var flushed []GeminiPart
	for _, idx := range t.toolOrder {
		pending := t.pendingTools[idx]
		if pending == nil || pending.emitted || pending.name == "" {
			continue
		}
		pending.emitted = true
		flushed = append(flushed, GeminiPart{
			FunctionCall: &GeminiFunctionCall{
				Name: pending.name,
				Args: normalizeJSONObject(pending.args.String()),
			},
			ThoughtSignature: pending.thoughtSignature,
		})
	}
	return flushed
}

func completeJSONObject(raw string) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	if !json.Valid(trimmed) {
		return nil, false
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil, false
	}
	return json.RawMessage(compacted.Bytes()), true
}

func formatGeminiSSEFrame(payload *GeminiGenerateContentResponse) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(len(data) + 8)
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	return buf.Bytes()
}

// GeminiCountTokens validates and converts a Gemini countTokens request and
// estimates its total input tokens deterministically via EstimateChatTokens.
func GeminiCountTokens(model string, req *GeminiCountTokensRequest) (*GeminiCountTokensResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini count tokens request is required")
	}

	effectiveModel := model
	var genReq *GeminiGenerateContentRequest
	if req.GenerateContentRequest != nil {
		genReq = req.GenerateContentRequest
		if normalizeGeminiModelName(effectiveModel) == "" && genReq.Model != "" {
			effectiveModel = genReq.Model
		}
	} else {
		genReq = &GeminiGenerateContentRequest{
			Contents:          req.Contents,
			SystemInstruction: req.SystemInstruction,
			Tools:             req.Tools,
		}
	}

	chatReq, err := GeminiToOpenAI(effectiveModel, genReq)
	if err != nil {
		return nil, err
	}
	return &GeminiCountTokensResponse{
		TotalTokens: EstimateChatTokens(chatReq),
	}, nil
}

// WriteGeminiError writes a standard Google Generative Language API JSON error
// envelope to w.
func WriteGeminiError(w http.ResponseWriter, statusCode int, status, message string) {
	if statusCode <= 0 {
		statusCode = http.StatusInternalServerError
	}
	if status == "" {
		status = defaultGeminiErrorStatus(statusCode)
	}
	payload, err := json.Marshal(GeminiErrorEnvelope{
		Error: GeminiErrorDetail{
			Code:    statusCode,
			Message: message,
			Status:  status,
		},
	})
	if err != nil {
		payload = []byte(`{"error":{"code":500,"message":"internal error","status":"INTERNAL"}}`)
		statusCode = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func defaultGeminiErrorStatus(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusRequestTimeout:
		return "DEADLINE_EXCEEDED"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	default:
		if statusCode >= http.StatusInternalServerError {
			return "INTERNAL"
		}
		return "INVALID_ARGUMENT"
	}
}
