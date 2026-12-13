package protocol

import (
	"bytes"
	"fmt"
	"github.com/goccy/go-json"
	"net/http"
	"sort"
	"strings"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const geminiV1BetaModelsPrefix = "/v1beta/models/"

// unmarshalProtoJSON decodes a single JSON object into dst after mapping known
// snake_case top-level keys to their camelCase equivalents when the camelCase
// key is absent. Nested user payloads (such as functionCall.args,
// functionResponse.response, or JSON Schema properties) are never rewritten.
func unmarshalProtoJSON(data []byte, dst any, snakeToCamel map[string]string) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	changed := false
	for snake, camel := range snakeToCamel {
		if val, hasSnake := raw[snake]; hasSnake {
			if _, hasCamel := raw[camel]; !hasCamel {
				raw[camel] = val
			}
			delete(raw, snake)
			changed = true
		}
	}
	if !changed {
		return json.Unmarshal(trimmed, dst)
	}
	normalized, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(normalized, dst)
}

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

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case top-level keys.
func (r *GeminiGenerateContentRequest) UnmarshalJSON(data []byte) error {
	type alias GeminiGenerateContentRequest
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"system_instruction": "systemInstruction",
		"generation_config":  "generationConfig",
		"safety_settings":    "safetySettings",
		"tool_config":        "toolConfig",
	}); err != nil {
		return err
	}
	*r = GeminiGenerateContentRequest(a)
	return nil
}

// GeminiSafetySetting configures content safety blocking thresholds on
// Gemini generateContent requests.
type GeminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
	Method    string `json:"method,omitempty"`
}

// GeminiGenerationConfig configures sampling, output limits, structured output,
// and native thinking behavior for Gemini generateContent requests.
type GeminiGenerationConfig struct {
	Temperature        *float32              `json:"temperature,omitempty"`
	TopP               *float32              `json:"topP,omitempty"`
	TopK               *int32                `json:"topK,omitempty"`
	Seed               *int32                `json:"seed,omitempty"`
	PresencePenalty    *float32              `json:"presencePenalty,omitempty"`
	FrequencyPenalty   *float32              `json:"frequencyPenalty,omitempty"`
	CandidateCount     *int32                `json:"candidateCount,omitempty"`
	MaxOutputTokens    *int32                `json:"maxOutputTokens,omitempty"`
	StopSequences      []string              `json:"stopSequences,omitempty"`
	ResponseMimeType   string                `json:"responseMimeType,omitempty"`
	ResponseSchema     json.RawMessage       `json:"responseSchema,omitempty"`
	ResponseJsonSchema map[string]any        `json:"responseJsonSchema,omitempty"`
	ResponseModalities []string              `json:"responseModalities,omitempty"`
	ThinkingConfig     *GeminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys without
// rewriting keys nested inside responseSchema or responseJsonSchema.
func (c *GeminiGenerationConfig) UnmarshalJSON(data []byte) error {
	type alias GeminiGenerationConfig
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"top_p":                "topP",
		"top_k":                "topK",
		"presence_penalty":     "presencePenalty",
		"frequency_penalty":    "frequencyPenalty",
		"candidate_count":      "candidateCount",
		"max_output_tokens":    "maxOutputTokens",
		"stop_sequences":       "stopSequences",
		"response_mime_type":   "responseMimeType",
		"response_schema":      "responseSchema",
		"response_json_schema": "responseJsonSchema",
		"response_modalities":  "responseModalities",
		"thinking_config":      "thinkingConfig",
	}); err != nil {
		return err
	}
	*c = GeminiGenerationConfig(a)
	return nil
}

// GeminiThinkingConfig configures native Gemini reasoning/thought generation.
type GeminiThinkingConfig struct {
	ThinkingBudget  *int32 `json:"thinkingBudget,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	IncludeThoughts *bool  `json:"includeThoughts,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (c *GeminiThinkingConfig) UnmarshalJSON(data []byte) error {
	type alias GeminiThinkingConfig
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"thinking_budget":  "thinkingBudget",
		"thinking_level":   "thinkingLevel",
		"include_thoughts": "includeThoughts",
	}); err != nil {
		return err
	}
	*c = GeminiThinkingConfig(a)
	return nil
}

// GeminiTool groups function declarations and built-in Gemini tools available to the model.
type GeminiTool struct {
	FunctionDeclarations []GeminiFunctionDeclaration `json:"functionDeclarations,omitempty"`
	GoogleSearch         json.RawMessage             `json:"googleSearch,omitempty"`
	CodeExecution        json.RawMessage             `json:"codeExecution,omitempty"`
	URLContext           json.RawMessage             `json:"urlContext,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (t *GeminiTool) UnmarshalJSON(data []byte) error {
	type alias GeminiTool
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"function_declarations": "functionDeclarations",
		"google_search":         "googleSearch",
		"code_execution":        "codeExecution",
		"url_context":           "urlContext",
	}); err != nil {
		return err
	}
	*t = GeminiTool(a)
	return nil
}

// GeminiFunctionDeclaration declares a single callable function schema.
type GeminiFunctionDeclaration struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	Parameters           json.RawMessage `json:"parameters,omitempty"`
	ParametersJsonSchema map[string]any  `json:"parametersJsonSchema,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys without
// rewriting keys nested inside parameters or parametersJsonSchema.
func (d *GeminiFunctionDeclaration) UnmarshalJSON(data []byte) error {
	type alias GeminiFunctionDeclaration
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"parameters_json_schema": "parametersJsonSchema",
	}); err != nil {
		return err
	}
	*d = GeminiFunctionDeclaration(a)
	return nil
}

// GeminiToolConfig controls how the model invokes declared tools.
type GeminiToolConfig struct {
	FunctionCallingConfig *GeminiFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (c *GeminiToolConfig) UnmarshalJSON(data []byte) error {
	type alias GeminiToolConfig
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"function_calling_config": "functionCallingConfig",
	}); err != nil {
		return err
	}
	*c = GeminiToolConfig(a)
	return nil
}

// GeminiFunctionCallingConfig constrains function calling mode and allowed functions.
type GeminiFunctionCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (c *GeminiFunctionCallingConfig) UnmarshalJSON(data []byte) error {
	type alias GeminiFunctionCallingConfig
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"allowed_function_names": "allowedFunctionNames",
	}); err != nil {
		return err
	}
	*c = GeminiFunctionCallingConfig(a)
	return nil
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

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys without
// rewriting keys inside functionCall.args or functionResponse.response.
func (p *GeminiPart) UnmarshalJSON(data []byte) error {
	type alias GeminiPart
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"thought_signature": "thoughtSignature",
		"inline_data":       "inlineData",
		"file_data":         "fileData",
		"function_call":     "functionCall",
		"function_response": "functionResponse",
	}); err != nil {
		return err
	}
	*p = GeminiPart(a)
	return nil
}

// GeminiBlob carries base64-encoded inline media bytes and MIME type.
type GeminiBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (b *GeminiBlob) UnmarshalJSON(data []byte) error {
	type alias GeminiBlob
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"mime_type": "mimeType",
	}); err != nil {
		return err
	}
	*b = GeminiBlob(a)
	return nil
}

// GeminiFileData references media by URI and optional MIME type.
type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (f *GeminiFileData) UnmarshalJSON(data []byte) error {
	type alias GeminiFileData
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"mime_type": "mimeType",
		"file_uri":  "fileUri",
	}); err != nil {
		return err
	}
	*f = GeminiFileData(a)
	return nil
}

// GeminiFunctionCall represents a model-predicted function invocation.
type GeminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// GeminiFunctionResponse carries the structured JSON result of a function call.
type GeminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// GeminiGenerateContentResponse represents a native Google Generative Language
// API v1beta generateContent response or SSE stream chunk.
type GeminiGenerateContentResponse struct {
	Candidates    []GeminiCandidate    `json:"candidates,omitempty"`
	UsageMetadata *GeminiUsageMetadata `json:"usageMetadata,omitempty"`
	ModelVersion  string               `json:"modelVersion,omitempty"`
	ResponseID    string               `json:"responseId,omitempty"`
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

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (r *GeminiCountTokensRequest) UnmarshalJSON(data []byte) error {
	type alias GeminiCountTokensRequest
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"system_instruction":       "systemInstruction",
		"generate_content_request": "generateContentRequest",
	}); err != nil {
		return err
	}
	*r = GeminiCountTokensRequest(a)
	return nil
}

// GeminiCountTokensResponse represents POST /v1beta/models/{model}:countTokens output.
type GeminiCountTokensResponse struct {
	TotalTokens int `json:"totalTokens"`
}

// GeminiEmbedContentRequest represents POST /v1beta/models/{model}:embedContent input.
type GeminiEmbedContentRequest struct {
	Model                string         `json:"model,omitempty"`
	Content              *GeminiContent `json:"content"`
	TaskType             string         `json:"taskType,omitempty"`
	Title                string         `json:"title,omitempty"`
	OutputDimensionality *int32         `json:"outputDimensionality,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (r *GeminiEmbedContentRequest) UnmarshalJSON(data []byte) error {
	type alias GeminiEmbedContentRequest
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"task_type":             "taskType",
		"output_dimensionality": "outputDimensionality",
	}); err != nil {
		return err
	}
	*r = GeminiEmbedContentRequest(a)
	return nil
}

// GeminiBatchEmbedContentsRequest represents POST /v1beta/models/{model}:batchEmbedContents input.
type GeminiBatchEmbedContentsRequest struct {
	Requests []GeminiEmbedContentRequest `json:"requests"`
}

// GeminiContentEmbedding holds a single embedding vector in Gemini format.
type GeminiContentEmbedding struct {
	Values []float32 `json:"values"`
}

// GeminiEmbedContentResponse represents POST /v1beta/models/{model}:embedContent output.
type GeminiEmbedContentResponse struct {
	Embedding *GeminiContentEmbedding `json:"embedding"`
}

// GeminiBatchEmbedContentsResponse represents POST /v1beta/models/{model}:batchEmbedContents output.
type GeminiBatchEmbedContentsResponse struct {
	Embeddings []GeminiContentEmbedding `json:"embeddings"`
}

// GeminiPredictInstance represents one prompt instance in a Vertex/Gemini Imagen :predict request.
type GeminiPredictInstance struct {
	Prompt string `json:"prompt"`
}

// GeminiPredictOutputOptions configures image output MIME type and compression quality.
type GeminiPredictOutputOptions struct {
	MimeType           string `json:"mimeType,omitempty"`
	CompressionQuality *int32 `json:"compressionQuality,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (o *GeminiPredictOutputOptions) UnmarshalJSON(data []byte) error {
	type alias GeminiPredictOutputOptions
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"mime_type":           "mimeType",
		"compression_quality": "compressionQuality",
	}); err != nil {
		return err
	}
	*o = GeminiPredictOutputOptions(a)
	return nil
}

// GeminiPredictParameters configures Imagen :predict generation parameters.
type GeminiPredictParameters struct {
	SampleCount      *int32                      `json:"sampleCount,omitempty"`
	AspectRatio      string                      `json:"aspectRatio,omitempty"`
	PersonGeneration string                      `json:"personGeneration,omitempty"`
	OutputOptions    *GeminiPredictOutputOptions `json:"outputOptions,omitempty"`
}

// UnmarshalJSON accepts both ProtoJSON camelCase and snake_case keys.
func (p *GeminiPredictParameters) UnmarshalJSON(data []byte) error {
	type alias GeminiPredictParameters
	var a alias
	if err := unmarshalProtoJSON(data, &a, map[string]string{
		"sample_count":      "sampleCount",
		"aspect_ratio":      "aspectRatio",
		"person_generation": "personGeneration",
		"output_options":    "outputOptions",
	}); err != nil {
		return err
	}
	*p = GeminiPredictParameters(a)
	return nil
}

// GeminiPredictRequest represents POST /v1beta/models/{model}:predict input (Imagen).
type GeminiPredictRequest struct {
	Instances  []GeminiPredictInstance  `json:"instances"`
	Parameters *GeminiPredictParameters `json:"parameters,omitempty"`
}

// GeminiPredictPrediction represents one generated image prediction in a :predict response.
type GeminiPredictPrediction struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	MimeType           string `json:"mimeType"`
}

// GeminiPredictResponse represents POST /v1beta/models/{model}:predict output (Imagen).
type GeminiPredictResponse struct {
	Predictions []GeminiPredictPrediction `json:"predictions"`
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
	case "generateContent", "streamGenerateContent", "countTokens", "embedContent", "batchEmbedContents", "predict":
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
		tools, hasGoogleSearch, err := translateGeminiTools(req.Tools)
		if err != nil {
			return nil, err
		}
		if len(tools) > 0 {
			out.Tools = tools
		}
		if hasGoogleSearch && out.WebSearchOptions == nil {
			out.WebSearchOptions = &openai.WebSearchOptions{}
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

func (c *geminiCallTracker) allocateCallID(name, explicitID string) string {
	id := strings.TrimSpace(explicitID)
	if id == "" {
		id = fmt.Sprintf("call_%s_%d", name, c.nextIndex)
		c.nextIndex++
	}
	c.pending[name] = append(c.pending[name], id)
	return id
}

func (c *geminiCallTracker) matchResponseID(name, explicitID string) string {
	if id := strings.TrimSpace(explicitID); id != "" {
		queue := c.pending[name]
		for i, queued := range queue {
			if queued == id {
				queue = append(queue[:i], queue[i+1:]...)
				if len(queue) == 0 {
					delete(c.pending, name)
				} else {
					c.pending[name] = queue
				}
				break
			}
		}
		return id
	}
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
			callID := tracker.matchResponseID(name, part.FunctionResponse.ID)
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
	var contentParts []openai.Part
	var toolCalls []openai.ToolCall

	for i, part := range parts {
		fieldCount := countGeminiPartFields(part)
		if fieldCount == 0 {
			if part.ThoughtSignature != "" {
				if part.Thought {
					contentParts = append(contentParts, openai.Part{
						Type:             "thought",
						ThoughtSignature: part.ThoughtSignature,
					})
				} else {
					tp := newTextPart("", nil)
					tp.ThoughtSignature = part.ThoughtSignature
					contentParts = append(contentParts, tp)
				}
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
					t := part.Text
					contentParts = append(contentParts, openai.Part{
						Type: "thought",
						Text: &t,
						Content: openai.Content{
							TextContent: &openai.TextContent{Text: t},
						},
						ThoughtSignature: part.ThoughtSignature,
					})
				}
			} else {
				tp := newTextPart(part.Text, nil)
				tp.ThoughtSignature = part.ThoughtSignature
				contentParts = append(contentParts, tp)
			}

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
			imgPart := newImagePart(dataURI, "", nil)
			imgPart.ThoughtSignature = part.ThoughtSignature
			contentParts = append(contentParts, imgPart)

		case part.FunctionCall != nil:
			name := strings.TrimSpace(part.FunctionCall.Name)
			if name == "" {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionCall requires name", msgIdx, i)
			}
			args, err := compactJSONPayload(part.FunctionCall.Args, true)
			if err != nil {
				return nil, fmt.Errorf("contents[%d].parts[%d] functionCall has invalid JSON args: %w", msgIdx, i, err)
			}
			callID := tracker.allocateCallID(name, part.FunctionCall.ID)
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

	msg := openai.Message{
		Role:      "assistant",
		ToolCalls: toolCalls,
	}
	if len(thinkingParts) > 0 {
		reasoning := strings.Join(thinkingParts, "\n")
		msg.ReasoningContent = &reasoning
	}
	if len(contentParts) == 1 && contentParts[0].Type == "text" && contentParts[0].ThoughtSignature == "" {
		text := contentParts[0].GetText()
		msg.Content = &openai.MessageContent{String: &text}
	} else if len(contentParts) > 0 {
		msg.Content = &openai.MessageContent{Parts: contentParts}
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
			Method:    strings.TrimSpace(s.Method),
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
	out.Seed = cloneInt32Ptr(gc.Seed)
	out.PresencePenalty = cloneFloat32Ptr(gc.PresencePenalty)
	out.FrequencyPenalty = cloneFloat32Ptr(gc.FrequencyPenalty)

	if gc.TopK != nil {
		if *gc.TopK < 0 {
			return fmt.Errorf("topK must be non-negative")
		}
		tk := float32(*gc.TopK)
		out.TopK = &tk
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
	if len(gc.ResponseModalities) > 0 {
		mods := make([]string, len(gc.ResponseModalities))
		copy(mods, gc.ResponseModalities)
		out.ResponseModalities = mods
	}

	if err := applyGeminiResponseFormat(out, gc.ResponseMimeType, gc.ResponseSchema, gc.ResponseJsonSchema); err != nil {
		return err
	}

	if gc.ThinkingConfig != nil {
		tc, err := translateGeminiThinkingConfig(gc.ThinkingConfig)
		if err != nil {
			return err
		}
		out.Thinking = tc
		if tc != nil && tc.ThinkingLevel != "" && tc.ThinkingLevel != "THINKING_LEVEL_UNSPECIFIED" && out.ReasoningEffort == nil {
			effort := strings.ToLower(tc.ThinkingLevel)
			out.ReasoningEffort = &effort
		}
	}

	return nil
}

func validateResponseMimeType(rawMimeType string) (string, error) {
	mimeType := strings.ToLower(strings.TrimSpace(rawMimeType))
	switch mimeType {
	case "", "text/plain", "application/json", "text/x.enum":
		return mimeType, nil
	default:
		return "", fmt.Errorf("unsupported responseMimeType %q", rawMimeType)
	}
}

func parseGeminiJSONSchemaMap(m map[string]any) (*orderedmap.Map, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return parseGeminiSchema(raw)
}

func applyGeminiResponseFormat(out *openai.ChatCompletionRequest, rawMimeType string, rawSchema json.RawMessage, jsonSchemaMap map[string]any) error {
	mimeType, err := validateResponseMimeType(rawMimeType)
	if err != nil {
		return err
	}

	trimmedSchema := bytes.TrimSpace(rawSchema)
	hasRawSchema := len(trimmedSchema) > 0 && !bytes.Equal(trimmedSchema, []byte("null"))
	hasJSONSchema := len(jsonSchemaMap) > 0
	hasSchema := hasRawSchema || hasJSONSchema

	resolveSchema := func() (*orderedmap.Map, error) {
		if hasRawSchema {
			return parseGeminiSchema(trimmedSchema)
		}
		return parseGeminiJSONSchemaMap(jsonSchemaMap)
	}

	switch mimeType {
	case "":
		if !hasSchema {
			return nil
		}
		schema, err := resolveSchema()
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

	case "text/x.enum":
		if hasSchema {
			schema, err := resolveSchema()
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
		}
		return nil

	case "application/json":
		if hasSchema {
			schema, err := resolveSchema()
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
	}
	return nil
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
	level := strings.ToUpper(strings.TrimSpace(tc.ThinkingLevel))
	if level != "" {
		switch level {
		case "MINIMAL", "LOW", "MEDIUM", "HIGH", "XHIGH", "THINKING_LEVEL_UNSPECIFIED":
		default:
			return nil, fmt.Errorf("unsupported thinkingLevel %q", tc.ThinkingLevel)
		}
	}

	if tc.ThinkingBudget != nil && level != "" {
		return nil, fmt.Errorf("thinkingBudget and thinkingLevel cannot both be set")
	}

	if tc.ThinkingBudget != nil {
		budget := *tc.ThinkingBudget
		if budget < -1 {
			return nil, fmt.Errorf("thinkingBudget must be >= -1")
		}
		if budget == 0 {
			return &openai.ThinkingConfig{
				Type:            "disabled",
				BudgetTokens:    cloneInt32Ptr(tc.ThinkingBudget),
				IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
			}, nil
		}
		if budget == -1 {
			return &openai.ThinkingConfig{
				Type:            "enabled",
				IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
			}, nil
		}
		return &openai.ThinkingConfig{
			Type:            "enabled",
			BudgetTokens:    cloneInt32Ptr(tc.ThinkingBudget),
			IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
		}, nil
	}

	if level != "" && level != "THINKING_LEVEL_UNSPECIFIED" {
		return &openai.ThinkingConfig{
			Type:            "enabled",
			ThinkingLevel:   level,
			IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
		}, nil
	}

	if tc.IncludeThoughts != nil && *tc.IncludeThoughts {
		return &openai.ThinkingConfig{
			Type:            "enabled",
			ThinkingLevel:   level,
			IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
		}, nil
	}

	// Do NOT emit Type:"disabled" merely because includeThoughts is false or omitted.
	return &openai.ThinkingConfig{
		ThinkingLevel:   level,
		IncludeThoughts: cloneBoolPtr(tc.IncludeThoughts),
	}, nil
}

func translateGeminiTools(geminiTools []GeminiTool) ([]openai.Tool, bool, error) {
	var tools []openai.Tool
	hasGoogleSearch := false
	for ti, gt := range geminiTools {
		if isNonEmptyJSON(gt.GoogleSearch) {
			hasGoogleSearch = true
		}
		for fi, decl := range gt.FunctionDeclarations {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				return nil, false, fmt.Errorf("tools[%d].functionDeclarations[%d] name is required", ti, fi)
			}
			fn := openai.FunctionTool{Name: name}
			if decl.Description != "" {
				desc := decl.Description
				fn.Description = &desc
			}

			rawParams := bytes.TrimSpace(decl.Parameters)
			if len(rawParams) > 0 && !bytes.Equal(rawParams, []byte("null")) {
				params, err := parseGeminiSchema(rawParams)
				if err != nil {
					return nil, false, fmt.Errorf("tool %q has invalid parameters schema: %w", name, err)
				}
				fn.Parameters = params
			} else if len(decl.ParametersJsonSchema) > 0 {
				params, err := parseGeminiJSONSchemaMap(decl.ParametersJsonSchema)
				if err != nil {
					return nil, false, fmt.Errorf("tool %q has invalid parametersJsonSchema: %w", name, err)
				}
				fn.Parameters = params
			}

			tools = append(tools, openai.Tool{
				Type:     "function",
				Function: fn,
			})
		}
	}
	return tools, hasGoogleSearch, nil
}

func validateAndFilterGeminiAllowedFunctions(out *openai.ChatCompletionRequest, names []string) ([]string, map[string]struct{}, error) {
	cleaned := make([]string, 0, len(names))
	allowed := make(map[string]struct{}, len(names))
	for _, rawName := range names {
		fnName := strings.TrimSpace(rawName)
		if fnName == "" {
			return nil, nil, fmt.Errorf("allowedFunctionNames must not contain empty names")
		}
		cleaned = append(cleaned, fnName)
		allowed[fnName] = struct{}{}
	}

	declared := make(map[string]struct{}, len(out.Tools))
	for _, t := range out.Tools {
		if t.Function.Name != "" {
			declared[t.Function.Name] = struct{}{}
		}
	}
	for _, fnName := range cleaned {
		if _, ok := declared[fnName]; !ok {
			return nil, nil, fmt.Errorf("allowedFunctionNames references undeclared function %q", fnName)
		}
	}
	return cleaned, allowed, nil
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
	case "VALIDATED":
		if len(fcc.AllowedFunctionNames) > 0 {
			_, allowed, err := validateAndFilterGeminiAllowedFunctions(out, fcc.AllowedFunctionNames)
			if err != nil {
				return err
			}
			filtered := make([]openai.Tool, 0, len(out.Tools))
			for _, t := range out.Tools {
				if _, ok := allowed[t.Function.Name]; ok {
					filtered = append(filtered, t)
				}
			}
			out.Tools = filtered
		}
		v := openai.ToolChoiceAuto
		out.ToolChoice = &openai.ToolChoice{Value: &v}
		return nil
	case "ANY":
		if len(fcc.AllowedFunctionNames) > 0 {
			cleaned, allowed, err := validateAndFilterGeminiAllowedFunctions(out, fcc.AllowedFunctionNames)
			if err != nil {
				return err
			}
			if len(cleaned) == 1 {
				out.ToolChoice = &openai.ToolChoice{
					Struct: &openai.ToolChoiceStruct{
						Type:     "function",
						Function: &openai.Function{Name: cleaned[0]},
					},
				}
				return nil
			}
			filtered := make([]openai.Tool, 0, len(out.Tools))
			for _, t := range out.Tools {
				if _, ok := allowed[t.Function.Name]; ok {
					filtered = append(filtered, t)
				}
			}
			out.Tools = filtered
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
		ResponseID:    resp.Id,
	}
}

func parseBase64DataURI(uri string) (mimeType, data string, ok bool) {
	if !strings.HasPrefix(uri, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(uri, "data:")
	const marker = ";base64,"
	idx := strings.Index(rest, marker)
	if idx <= 0 {
		return "", "", false
	}
	mimeType = strings.TrimSpace(rest[:idx])
	data = strings.TrimSpace(rest[idx+len(marker):])
	if mimeType == "" || data == "" {
		return "", "", false
	}
	return mimeType, data, true
}

func extractGeminiPartsFromMessage(msg openai.Message) []GeminiPart {
	parts := make([]GeminiPart, 0)

	hasThoughtParts := false
	if msg.Content != nil {
		for _, p := range msg.Content.Parts {
			if p.Type == "thought" {
				hasThoughtParts = true
				break
			}
		}
	}

	if !hasThoughtParts && msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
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
				switch part.Type {
				case "thought":
					text := part.GetText()
					if text != "" || part.ThoughtSignature != "" {
						parts = append(parts, GeminiPart{
							Thought:          true,
							Text:             text,
							ThoughtSignature: part.ThoughtSignature,
						})
					}
				case "image_url", "image":
					if img := part.GetImageURL(); img != nil && strings.TrimSpace(img.URL) != "" {
						if mimeType, data, ok := parseBase64DataURI(img.URL); ok {
							parts = append(parts, GeminiPart{
								InlineData:       &GeminiBlob{MimeType: mimeType, Data: data},
								ThoughtSignature: part.ThoughtSignature,
							})
						} else {
							parts = append(parts, GeminiPart{
								FileData:         &GeminiFileData{FileURI: img.URL},
								ThoughtSignature: part.ThoughtSignature,
							})
						}
						emittedContent = true
					}
				default:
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
				ID:   tc.Id,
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
	id               string
	name             string
	args             strings.Builder
	thoughtSignature string
	emitted          bool
}

type geminiCandidateStreamState struct {
	index           int32
	emittedFinish   bool
	finishReason    string
	pendingTools    map[int32]*geminiPendingToolCall
	toolOrder       []int32
	nextAutoToolIdx int32
	activeToolIdx   int32
}

// GeminiStreamTranslator translates a sequence of OpenAI ChatCompletionStreamResponse
// chunks into authentic Google Gemini v1beta SSE frames ("data: <JSON>\n\n").
// Reasoning deltas emit Thought:true parts, text deltas stream directly, and
// streamed tool-call JSON fragments are buffered per candidate and call index
// until a complete JSON object is formed or the stream finishes.
type GeminiStreamTranslator struct {
	model          string
	responseID     string
	finished       bool
	candidates     map[int32]*geminiCandidateStreamState
	candidateOrder []int32
}

// NewGeminiStreamTranslator creates a stateful SSE translator for a single
// Gemini streamGenerateContent response stream.
func NewGeminiStreamTranslator(model string) *GeminiStreamTranslator {
	return &GeminiStreamTranslator{
		model:      strings.TrimSpace(model),
		candidates: make(map[int32]*geminiCandidateStreamState),
	}
}

func (t *GeminiStreamTranslator) getCandidateState(index int32) *geminiCandidateStreamState {
	if state, ok := t.candidates[index]; ok {
		return state
	}
	state := &geminiCandidateStreamState{
		index:         index,
		pendingTools:  make(map[int32]*geminiPendingToolCall),
		activeToolIdx: -1,
	}
	t.candidates[index] = state
	t.candidateOrder = append(t.candidateOrder, index)
	return state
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
	if t.responseID == "" && chunk.Id != "" {
		t.responseID = chunk.Id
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
				ResponseID:    t.responseID,
			}); frame != nil {
				return [][]byte{frame}
			}
		}
		return nil
	}

	outCandidates := make([]GeminiCandidate, 0, len(chunk.Choices))
	for _, choice := range chunk.Choices {
		state := t.getCandidateState(choice.Index)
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
			callIdx := state.resolveToolIndex(tc)
			id := ""
			if tc.Id != nil {
				id = *tc.Id
			}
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
			if part, ready := state.accumulateToolCall(callIdx, id, name, argsDelta, tcSig); ready {
				parts = append(parts, part)
			}
		}

		if len(delta.ToolCalls) == 0 && delta.FunctionCall != nil {
			callIdx := state.activeToolIdx
			if callIdx < 0 || delta.FunctionCall.Name != "" {
				callIdx = state.nextAutoToolIdx
				state.nextAutoToolIdx++
				state.activeToolIdx = callIdx
			}
			fnSig := deltaSig
			deltaSig = ""
			if part, ready := state.accumulateToolCall(callIdx, "", delta.FunctionCall.Name, delta.FunctionCall.Arguments, fnSig); ready {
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
			state.finishReason = *choice.FinishReason
			finishReason = mapFinishReasonToGemini(*choice.FinishReason)
			parts = append(parts, state.flushPendingTools()...)
			state.emittedFinish = true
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
			outCandidates = append(outCandidates, cand)
		}
	}

	if len(outCandidates) == 0 && chunkUsage == nil {
		return nil
	}

	resp := &GeminiGenerateContentResponse{
		ModelVersion: t.model,
		ResponseID:   t.responseID,
	}
	if len(outCandidates) > 0 {
		resp.Candidates = outCandidates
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

// FinishFrames flushes any buffered tool calls or un-emitted finish reasons into
// a final Gemini SSE frame. Subsequent calls are safe no-ops.
func (t *GeminiStreamTranslator) FinishFrames() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true

	if len(t.candidateOrder) == 0 {
		frame := formatGeminiSSEFrame(&GeminiGenerateContentResponse{
			Candidates: []GeminiCandidate{{
				FinishReason: "STOP",
				Index:        0,
			}},
			ModelVersion: t.model,
			ResponseID:   t.responseID,
		})
		if frame == nil {
			return nil
		}
		return [][]byte{frame}
	}

	outCandidates := make([]GeminiCandidate, 0, len(t.candidateOrder))
	for _, idx := range t.candidateOrder {
		state := t.candidates[idx]
		flushedTools := state.flushPendingTools()
		if len(flushedTools) == 0 && state.emittedFinish {
			continue
		}
		cand := GeminiCandidate{
			FinishReason: mapFinishReasonToGemini(state.finishReason),
			Index:        state.index,
		}
		if len(flushedTools) > 0 {
			cand.Content = &GeminiContent{
				Role:  "model",
				Parts: flushedTools,
			}
		}
		state.emittedFinish = true
		outCandidates = append(outCandidates, cand)
	}

	if len(outCandidates) == 0 {
		return nil
	}

	frame := formatGeminiSSEFrame(&GeminiGenerateContentResponse{
		Candidates:   outCandidates,
		ModelVersion: t.model,
		ResponseID:   t.responseID,
	})
	if frame == nil {
		return nil
	}
	return [][]byte{frame}
}

func (s *geminiCandidateStreamState) resolveToolIndex(tc openai.ToolCallDelta) int32 {
	if tc.Index != nil && *tc.Index >= 0 {
		idx := *tc.Index
		if idx >= s.nextAutoToolIdx {
			s.nextAutoToolIdx = idx + 1
		}
		s.activeToolIdx = idx
		return idx
	}
	startsNew := (tc.Id != nil && *tc.Id != "") || (tc.Function != nil && tc.Function.Name != "")
	if startsNew || s.activeToolIdx < 0 {
		idx := s.nextAutoToolIdx
		s.nextAutoToolIdx++
		s.activeToolIdx = idx
		return idx
	}
	return s.activeToolIdx
}

func (s *geminiCandidateStreamState) accumulateToolCall(callIdx int32, id, name, argsDelta, thoughtSig string) (GeminiPart, bool) {
	pending, exists := s.pendingTools[callIdx]
	if !exists {
		pending = &geminiPendingToolCall{}
		s.pendingTools[callIdx] = pending
		s.toolOrder = append(s.toolOrder, callIdx)
	}
	if pending.emitted {
		return GeminiPart{}, false
	}
	if id != "" {
		pending.id = id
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
				ID:   pending.id,
				Name: pending.name,
				Args: argsJSON,
			},
			ThoughtSignature: pending.thoughtSignature,
		}, true
	}
	return GeminiPart{}, false
}

func (s *geminiCandidateStreamState) flushPendingTools() []GeminiPart {
	if len(s.toolOrder) == 0 {
		return nil
	}
	var flushed []GeminiPart
	for _, idx := range s.toolOrder {
		pending := s.pendingTools[idx]
		if pending == nil || pending.emitted || pending.name == "" {
			continue
		}
		pending.emitted = true
		flushed = append(flushed, GeminiPart{
			FunctionCall: &GeminiFunctionCall{
				ID:   pending.id,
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
	buf, _ := sseBuildBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	buf.WriteString("data: ")
	if err := json.NewEncoder(buf).Encode(payload); err != nil {
		if buf.Cap() <= maxPooledProtoSSEBufCap {
			buf.Reset()
			sseBuildBufPool.Put(buf)
		}
		return nil
	}
	buf.WriteByte('\n')
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	if buf.Cap() <= maxPooledProtoSSEBufCap {
		buf.Reset()
		sseBuildBufPool.Put(buf)
	}
	return out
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

// GeminiEmbedContentToOpenAI translates a native Gemini :embedContent request
// into an OpenAI EmbeddingRequest.
func GeminiEmbedContentToOpenAI(model string, req *GeminiEmbedContentRequest) (*openai.EmbeddingRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini embedContent request is required")
	}
	cleanModel := normalizeGeminiModelName(model)
	if cleanModel == "" {
		cleanModel = normalizeGeminiModelName(req.Model)
	}
	if cleanModel == "" {
		return nil, fmt.Errorf("model is required")
	}
	text, err := extractGeminiEmbedText(req.Content)
	if err != nil {
		return nil, err
	}
	if req.OutputDimensionality != nil && *req.OutputDimensionality <= 0 {
		return nil, fmt.Errorf("outputDimensionality must be positive")
	}
	return &openai.EmbeddingRequest{
		Model:      cleanModel,
		Input:      []string{text},
		Dimensions: cloneInt32Ptr(req.OutputDimensionality),
	}, nil
}

// GeminiBatchEmbedContentsToOpenAI translates a native Gemini :batchEmbedContents
// request into a single batched OpenAI EmbeddingRequest.
func GeminiBatchEmbedContentsToOpenAI(model string, req *GeminiBatchEmbedContentsRequest) (*openai.EmbeddingRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini batchEmbedContents request is required")
	}
	if len(req.Requests) == 0 {
		return nil, fmt.Errorf("requests must not be empty")
	}
	cleanModel := normalizeGeminiModelName(model)
	if cleanModel == "" {
		cleanModel = normalizeGeminiModelName(req.Requests[0].Model)
	}
	if cleanModel == "" {
		return nil, fmt.Errorf("model is required")
	}

	inputs := make([]string, 0, len(req.Requests))
	var dims *int32
	for i, sub := range req.Requests {
		text, err := extractGeminiEmbedText(sub.Content)
		if err != nil {
			return nil, fmt.Errorf("requests[%d]: %w", i, err)
		}
		if sub.OutputDimensionality != nil {
			if *sub.OutputDimensionality <= 0 {
				return nil, fmt.Errorf("requests[%d] outputDimensionality must be positive", i)
			}
			if dims == nil {
				dims = cloneInt32Ptr(sub.OutputDimensionality)
			} else if *dims != *sub.OutputDimensionality {
				return nil, fmt.Errorf("requests[%d] outputDimensionality %d does not match batch dimensionality %d", i, *sub.OutputDimensionality, *dims)
			}
		}
		inputs = append(inputs, text)
	}

	return &openai.EmbeddingRequest{
		Model:      cleanModel,
		Input:      inputs,
		Dimensions: dims,
	}, nil
}

func extractGeminiEmbedText(content *GeminiContent) (string, error) {
	if content == nil || len(content.Parts) == 0 {
		return "", fmt.Errorf("content.parts must not be empty")
	}
	texts := make([]string, 0, len(content.Parts))
	for i, part := range content.Parts {
		if part.InlineData != nil || part.FileData != nil || part.FunctionCall != nil || part.FunctionResponse != nil {
			return "", fmt.Errorf("content.parts[%d] only supports text parts for embeddings", i)
		}
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	if len(texts) == 0 {
		return "", fmt.Errorf("content.parts must contain non-empty text")
	}
	return strings.Join(texts, "\n"), nil
}

// OpenAIEmbeddingToGeminiSingle converts an OpenAI EmbeddingResponse into a
// native Gemini :embedContent response payload.
func OpenAIEmbeddingToGeminiSingle(resp *openai.EmbeddingResponse) *GeminiEmbedContentResponse {
	vals := make([]float32, 0)
	if resp != nil && len(resp.Data) > 0 && len(resp.Data[0].Embedding) > 0 {
		vals = make([]float32, len(resp.Data[0].Embedding))
		copy(vals, resp.Data[0].Embedding)
	}
	return &GeminiEmbedContentResponse{
		Embedding: &GeminiContentEmbedding{Values: vals},
	}
}

// OpenAIEmbeddingToGeminiBatch converts an OpenAI EmbeddingResponse into a
// native Gemini :batchEmbedContents response payload ordered by Index.
func OpenAIEmbeddingToGeminiBatch(resp *openai.EmbeddingResponse) *GeminiBatchEmbedContentsResponse {
	if resp == nil || len(resp.Data) == 0 {
		return &GeminiBatchEmbedContentsResponse{
			Embeddings: make([]GeminiContentEmbedding, 0),
		}
	}
	ordered := make([]openai.EmbeddingObject, len(resp.Data))
	copy(ordered, resp.Data)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Index < ordered[j].Index
	})
	out := make([]GeminiContentEmbedding, 0, len(ordered))
	for _, item := range ordered {
		vals := make([]float32, len(item.Embedding))
		copy(vals, item.Embedding)
		out = append(out, GeminiContentEmbedding{Values: vals})
	}
	return &GeminiBatchEmbedContentsResponse{Embeddings: out}
}

// GeminiPredictToOpenAI translates an Imagen :predict request into an OpenAI
// ImageGenerationRequest requesting base64 JSON output.
func GeminiPredictToOpenAI(model string, req *GeminiPredictRequest) (*openai.ImageGenerationRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini predict request is required")
	}
	cleanModel := normalizeGeminiModelName(model)
	if cleanModel == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(req.Instances) == 0 {
		return nil, fmt.Errorf("instances must not be empty")
	}
	prompt := strings.TrimSpace(req.Instances[0].Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("instances[0].prompt is required")
	}

	b64Format := "b64_json"
	out := &openai.ImageGenerationRequest{
		Prompt:         prompt,
		Model:          &cleanModel,
		ResponseFormat: &b64Format,
	}

	if req.Parameters != nil {
		if req.Parameters.SampleCount != nil {
			if *req.Parameters.SampleCount <= 0 {
				return nil, fmt.Errorf("parameters.sampleCount must be positive")
			}
			out.N = cloneInt32Ptr(req.Parameters.SampleCount)
		}
		if ar := strings.TrimSpace(req.Parameters.AspectRatio); ar != "" {
			size := mapGeminiAspectRatioToSize(ar)
			out.Size = &size
		}
		if req.Parameters.OutputOptions != nil {
			if mt := strings.ToLower(strings.TrimSpace(req.Parameters.OutputOptions.MimeType)); mt != "" {
				var fmtName string
				switch mt {
				case "image/png":
					fmtName = "png"
				case "image/jpeg", "image/jpg":
					fmtName = "jpeg"
				case "image/webp":
					fmtName = "webp"
				default:
					return nil, fmt.Errorf("unsupported outputOptions mimeType %q", req.Parameters.OutputOptions.MimeType)
				}
				out.OutputFormat = &fmtName
			}
			if req.Parameters.OutputOptions.CompressionQuality != nil {
				out.OutputCompression = cloneInt32Ptr(req.Parameters.OutputOptions.CompressionQuality)
			}
		}
	}

	return out, nil
}

func mapGeminiAspectRatioToSize(aspectRatio string) string {
	switch strings.TrimSpace(aspectRatio) {
	case "1:1":
		return "1024x1024"
	case "16:9":
		return "1792x1024"
	case "9:16":
		return "1024x1792"
	case "4:3":
		return "1536x1024"
	case "3:4":
		return "1024x1536"
	default:
		return strings.TrimSpace(aspectRatio)
	}
}

// OpenAIImageToGeminiPredict converts an OpenAI ImageGenerationResponse into a
// native Imagen :predict response payload.
func OpenAIImageToGeminiPredict(resp *openai.ImageGenerationResponse) *GeminiPredictResponse {
	if resp == nil || len(resp.Data) == 0 {
		return &GeminiPredictResponse{
			Predictions: make([]GeminiPredictPrediction, 0),
		}
	}
	mimeType := "image/png"
	switch strings.ToLower(strings.TrimSpace(resp.OutputFormat)) {
	case "jpeg", "jpg":
		mimeType = "image/jpeg"
	case "webp":
		mimeType = "image/webp"
	}

	preds := make([]GeminiPredictPrediction, 0, len(resp.Data))
	for _, item := range resp.Data {
		b64 := ""
		if item.B64JSON != nil {
			b64 = *item.B64JSON
		}
		preds = append(preds, GeminiPredictPrediction{
			BytesBase64Encoded: b64,
			MimeType:           mimeType,
		})
	}
	return &GeminiPredictResponse{Predictions: preds}
}

// WriteGeminiError writes a standard Google Generative Language API JSON error
// envelope to w.
func WriteGeminiError(w http.ResponseWriter, statusCode int, status, message string) {
	if statusCode <= 0 {
		statusCode = http.StatusInternalServerError
	}
	if status == "" {
		status = DefaultGeminiErrorStatus(statusCode)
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

// DefaultGeminiErrorStatus maps an HTTP status code to the corresponding Google
// API canonical gRPC/REST error status string.
func DefaultGeminiErrorStatus(httpStatus int) string {
	switch httpStatus {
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
		if httpStatus >= http.StatusInternalServerError {
			return "INTERNAL"
		}
		return "INVALID_ARGUMENT"
	}
}
