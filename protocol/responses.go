package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
)

// ResponsesRequest represents an OpenAI POST /v1/responses request payload.
type ResponsesRequest struct {
	Model              string              `json:"model"`
	Input              ResponsesInput      `json:"input"`
	Instructions       string              `json:"instructions,omitempty"`
	PreviousResponseID string              `json:"previous_response_id,omitempty"`
	MaxOutputTokens    *int32              `json:"max_output_tokens,omitempty"`
	Temperature        *float32            `json:"temperature,omitempty"`
	TopP               *float32            `json:"top_p,omitempty"`
	Text               *ResponseTextConfig `json:"text,omitempty"`
	Tools              []ResponseTool      `json:"tools,omitempty"`
	ToolChoice         *ResponseToolChoice `json:"tool_choice,omitempty"`
	Reasoning          *ResponseReasoning  `json:"reasoning,omitempty"`
	Stream             bool                `json:"stream,omitempty"`
	Metadata           map[string]string   `json:"metadata,omitempty"`
	Store              *bool               `json:"store,omitempty"`
}

// ResponseTextConfig configures structured text output on /v1/responses.
type ResponseTextConfig struct {
	Format *ResponseTextFormat `json:"format,omitempty"`
}

// ResponseTextFormat defines the output format ("text", "json_object", or
// "json_schema") within ResponseTextConfig.
type ResponseTextFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ResponseToolChoice represents the polymorphic "tool_choice" field of
// /v1/responses, accepting string modes ("auto", "none", "required"), flat
// Responses objects ({"type":"function","name":"..."}), and nested Chat
// Completions objects ({"type":"function","function":{"name":"..."}}).
type ResponseToolChoice struct {
	Mode string
	Type string
	Name string
}

// MarshalJSON encodes ResponseToolChoice as a JSON mode string or flat
// Responses function tool_choice object.
func (tc ResponseToolChoice) MarshalJSON() ([]byte, error) {
	if tc.Mode != "" {
		return json.Marshal(tc.Mode)
	}
	if tc.Type != "" || tc.Name != "" {
		t := tc.Type
		if t == "" {
			t = "function"
		}
		type flatChoice struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		return json.Marshal(flatChoice{Type: t, Name: tc.Name})
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes a string mode or flat/nested function tool_choice
// object, failing closed on unsupported types or missing function names.
func (tc *ResponseToolChoice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	tc.Mode = ""
	tc.Type = ""
	tc.Name = ""
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	switch trimmed[0] {
	case '"':
		var rawMode string
		if err := json.Unmarshal(trimmed, &rawMode); err != nil {
			return fmt.Errorf("invalid tool_choice: expected string or object")
		}
		mode := strings.ToLower(strings.TrimSpace(rawMode))
		switch mode {
		case "auto", "none", "required":
			tc.Mode = mode
			return nil
		default:
			return fmt.Errorf("unsupported tool_choice mode")
		}

	case '{':
		var obj struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function *struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return fmt.Errorf("invalid tool_choice: expected string or object")
		}
		objType := strings.ToLower(strings.TrimSpace(obj.Type))
		if objType != "function" {
			return fmt.Errorf("unsupported tool_choice type")
		}
		name := strings.TrimSpace(obj.Name)
		if name == "" && obj.Function != nil {
			name = strings.TrimSpace(obj.Function.Name)
		}
		if name == "" {
			return fmt.Errorf("tool_choice function requires name")
		}
		tc.Type = "function"
		tc.Name = name
		return nil

	default:
		return fmt.Errorf("invalid tool_choice: expected string or object")
	}
}

// ResponsesInput represents the polymorphic "input" field of /v1/responses,
// accepting either a plain text string or an array of structured input items.
type ResponsesInput struct {
	Text   string
	Items  []ResponseInputItem
	IsText bool
}

// ResponsesTextInput constructs a plain-string ResponsesInput.
func ResponsesTextInput(text string) ResponsesInput {
	return ResponsesInput{Text: text, IsText: true}
}

// ResponsesItemsInput constructs a structured-array ResponsesInput.
func ResponsesItemsInput(items ...ResponseInputItem) ResponsesInput {
	return ResponsesInput{Items: items}
}

// IsZero reports whether no input string or item array was provided.
func (r ResponsesInput) IsZero() bool {
	return !r.IsText && r.Text == "" && len(r.Items) == 0
}

// MarshalJSON encodes ResponsesInput as a JSON string or array of items.
func (r ResponsesInput) MarshalJSON() ([]byte, error) {
	if len(r.Items) > 0 {
		return json.Marshal(r.Items)
	}
	if r.IsText || r.Text != "" {
		return json.Marshal(r.Text)
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes either a plain JSON string or an array of input items.
func (r *ResponsesInput) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		r.Text = ""
		r.Items = nil
		r.IsText = false
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return fmt.Errorf("invalid responses input string: %w", err)
		}
		r.Text = text
		r.Items = nil
		r.IsText = true
		return nil
	case '[':
		var items []ResponseInputItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return fmt.Errorf("invalid responses input items: %w", err)
		}
		r.Text = ""
		r.Items = items
		r.IsText = false
		return nil
	default:
		return fmt.Errorf("responses input must be a string or an array of input items")
	}
}

// ResponseInputItem represents an element inside a /v1/responses input array.
type ResponseInputItem struct {
	Type      string               `json:"type,omitempty"`
	Role      string               `json:"role,omitempty"`
	Content   ResponseInputContent `json:"content,omitzero"`
	CallID    string               `json:"call_id,omitempty"`
	Name      string               `json:"name,omitempty"`
	Arguments string               `json:"arguments,omitempty"`
	Output    string               `json:"output,omitempty"`
}

// ResponseInputContent represents polymorphic item content (plain string or parts).
type ResponseInputContent struct {
	Text   string
	Parts  []ResponseInputContentPart
	IsText bool
}

// ResponseInputTextContent constructs plain-string item content.
func ResponseInputTextContent(text string) ResponseInputContent {
	return ResponseInputContent{Text: text, IsText: true}
}

// ResponseInputPartsContent constructs multi-part item content.
func ResponseInputPartsContent(parts ...ResponseInputContentPart) ResponseInputContent {
	return ResponseInputContent{Parts: parts}
}

// IsZero reports whether no string or part content has been set.
func (c ResponseInputContent) IsZero() bool {
	return !c.IsText && c.Text == "" && len(c.Parts) == 0
}

// MarshalJSON encodes ResponseInputContent as a JSON string or array of parts.
func (c ResponseInputContent) MarshalJSON() ([]byte, error) {
	if len(c.Parts) > 0 {
		return json.Marshal(c.Parts)
	}
	if c.IsText || c.Text != "" {
		return json.Marshal(c.Text)
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes either a JSON string or an array of input content parts.
func (c *ResponseInputContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		c.Text = ""
		c.Parts = nil
		c.IsText = false
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return fmt.Errorf("invalid responses content string: %w", err)
		}
		c.Text = text
		c.Parts = nil
		c.IsText = true
		return nil
	case '[':
		var parts []ResponseInputContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return fmt.Errorf("invalid responses content parts: %w", err)
		}
		c.Text = ""
		c.Parts = parts
		c.IsText = false
		return nil
	default:
		return fmt.Errorf("responses content must be a string or an array of parts")
	}
}

// ResponseInputContentPart represents a text or image part inside a Responses
// input item. It accepts both Responses-style string image_url and Chat-style
// {"url": ..., "detail": ...} objects.
type ResponseInputContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// UnmarshalJSON parses ResponseInputContentPart accepting both string and
// object forms of image_url.
func (p *ResponseInputContentPart) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
		Detail   string          `json:"detail"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Type = raw.Type
	p.Text = raw.Text
	p.Detail = raw.Detail
	p.ImageURL = ""

	trimmedURL := bytes.TrimSpace(raw.ImageURL)
	if len(trimmedURL) == 0 || bytes.Equal(trimmedURL, []byte("null")) {
		return nil
	}
	switch trimmedURL[0] {
	case '"':
		var urlStr string
		if err := json.Unmarshal(trimmedURL, &urlStr); err != nil {
			return fmt.Errorf("invalid image_url string: %w", err)
		}
		p.ImageURL = urlStr
		return nil
	case '{':
		var imgObj openai.ImageURL
		if err := json.Unmarshal(trimmedURL, &imgObj); err != nil {
			return fmt.Errorf("invalid image_url object: %w", err)
		}
		p.ImageURL = imgObj.URL
		if p.Detail == "" {
			p.Detail = imgObj.Detail
		}
		return nil
	default:
		return fmt.Errorf("image_url must be a string or an object")
	}
}

// ResponseTool declares a tool in an OpenAI Responses API request. Both the
// flat Responses schema and nested Chat Completions function schema are accepted.
type ResponseTool struct {
	Type        string            `json:"type"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	Parameters  json.RawMessage   `json:"parameters,omitempty"`
	Strict      *bool             `json:"strict,omitempty"`
	Function    *ResponseToolFunc `json:"function,omitempty"`
}

// ResponseToolFunc holds nested function metadata when a client sends Chat-style
// tool definitions to /v1/responses.
type ResponseToolFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ResponseReasoning configures reasoning effort on /v1/responses.
type ResponseReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// ResponseIncompleteDetails explains why a response ended with status "incomplete".
type ResponseIncompleteDetails struct {
	Reason string `json:"reason"`
}

// ResponsesResponse represents an OpenAI POST /v1/responses response payload.
type ResponsesResponse struct {
	ID                string                     `json:"id"`
	Object            string                     `json:"object"`
	CreatedAt         int64                      `json:"created_at"`
	Status            string                     `json:"status"`
	IncompleteDetails *ResponseIncompleteDetails `json:"incomplete_details,omitempty"`
	Model             string                     `json:"model"`
	Output            []ResponseOutputItem       `json:"output"`
	OutputText        string                     `json:"output_text"`
	Usage             *ResponseUsage             `json:"usage,omitempty"`
	Metadata          map[string]string          `json:"metadata,omitempty"`
}

// ResponseOutputItem represents a message, function_call, or reasoning item in
// ResponsesResponse.Output.
type ResponseOutputItem struct {
	Type      string                  `json:"type"`
	ID        string                  `json:"id,omitempty"`
	Status    string                  `json:"status,omitempty"`
	Role      string                  `json:"role,omitempty"`
	Content   []ResponseOutputContent `json:"content,omitempty"`
	CallID    string                  `json:"call_id,omitempty"`
	Name      string                  `json:"name,omitempty"`
	Arguments string                  `json:"arguments,omitempty"`
	Summary   []ResponseOutputContent `json:"summary,omitempty"`
}

// ResponseOutputContent represents a content or reasoning summary part in
// ResponseOutputItem.
type ResponseOutputContent struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations,omitempty"`
}

// ResponseUsage reports token usage in OpenAI Responses API format.
type ResponseUsage struct {
	InputTokens         int32                        `json:"input_tokens"`
	OutputTokens        int32                        `json:"output_tokens"`
	TotalTokens         int32                        `json:"total_tokens"`
	InputTokensDetails  *ResponseInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *ResponseOutputTokensDetails `json:"output_tokens_details,omitempty"`
}

// ResponseInputTokensDetails breaks down cached input tokens.
type ResponseInputTokensDetails struct {
	CachedTokens int32 `json:"cached_tokens"`
}

// ResponseOutputTokensDetails breaks down reasoning output tokens.
type ResponseOutputTokensDetails struct {
	ReasoningTokens int32 `json:"reasoning_tokens"`
}

// ResponsesInputMessages extracts ONLY the request's input items (excluding
// top-level Instructions) into canonical OpenAI messages for durable turn
// persistence in previous_response_id conversation chains.
func ResponsesInputMessages(req *ResponsesRequest) ([]openai.Message, error) {
	if req == nil {
		return nil, fmt.Errorf("responses request is required")
	}
	if req.Input.IsZero() || (len(req.Input.Items) == 0 && req.Input.Text == "") {
		return nil, fmt.Errorf("input is required")
	}
	if len(req.Input.Items) == 0 {
		text := req.Input.Text
		return []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &text},
			},
		}, nil
	}
	messages := make([]openai.Message, 0, len(req.Input.Items))
	for i, item := range req.Input.Items {
		msg, err := translateResponseInputItem(item, i)
		if err != nil {
			return nil, err
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

// ResponsesToChat translates an OpenAI Responses API request into ogem's
// canonical OpenAI ChatCompletionRequest. Validation fails closed on missing or
// unsupported fields.
func ResponsesToChat(req *ResponsesRequest) (*openai.ChatCompletionRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("responses request is required")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens < 0 {
		return nil, fmt.Errorf("max_output_tokens must be non-negative")
	}

	inputMessages, err := ResponsesInputMessages(req)
	if err != nil {
		return nil, err
	}

	messages := make([]openai.Message, 0, len(inputMessages)+1)
	if strings.TrimSpace(req.Instructions) != "" {
		instr := req.Instructions
		messages = append(messages, openai.Message{
			Role:    "system",
			Content: &openai.MessageContent{String: &instr},
		})
	}
	messages = append(messages, inputMessages...)

	responseFormat, err := translateResponseTextConfig(req.Text)
	if err != nil {
		return nil, err
	}

	toolChoice, err := translateResponseToolChoice(req.ToolChoice)
	if err != nil {
		return nil, err
	}

	out := &openai.ChatCompletionRequest{
		Model:               model,
		Messages:            messages,
		MaxCompletionTokens: cloneInt32Ptr(req.MaxOutputTokens),
		Temperature:         cloneFloat32Ptr(req.Temperature),
		TopP:                cloneFloat32Ptr(req.TopP),
		ResponseFormat:      responseFormat,
		ToolChoice:          toolChoice,
		Store:               cloneBoolPtr(req.Store),
	}

	if req.Stream {
		stream := true
		includeUsage := true
		out.Stream = &stream
		out.StreamOptions = &openai.StreamOptions{IncludeUsage: &includeUsage}
	}

	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		effort := strings.ToLower(strings.TrimSpace(req.Reasoning.Effort))
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh":
			out.ReasoningEffort = &effort
		default:
			return nil, fmt.Errorf("unsupported reasoning effort %q", req.Reasoning.Effort)
		}
	}

	if len(req.Tools) > 0 {
		var tools []openai.Tool
		for i, t := range req.Tools {
			toolType := strings.ToLower(strings.TrimSpace(t.Type))
			switch toolType {
			case "", "function":
				converted, err := translateResponseFunctionTool(t, i)
				if err != nil {
					return nil, err
				}
				tools = append(tools, converted)
			case "web_search", "web_search_preview":
				out.WebSearchOptions = &openai.WebSearchOptions{}
			default:
				return nil, fmt.Errorf("tools[%d] has unsupported type %q", i, t.Type)
			}
		}
		if len(tools) > 0 {
			out.Tools = tools
		}
	}

	if len(req.Metadata) > 0 {
		out.Metadata = stringMapToOrderedMap(req.Metadata)
	}

	return out, nil
}

func translateResponseTextConfig(cfg *ResponseTextConfig) (*openai.ResponseFormat, error) {
	if cfg == nil || cfg.Format == nil {
		return nil, nil
	}
	f := cfg.Format
	fmtType := strings.ToLower(strings.TrimSpace(f.Type))
	switch fmtType {
	case "text":
		return &openai.ResponseFormat{Type: "text"}, nil
	case "json_object":
		return &openai.ResponseFormat{Type: "json_object"}, nil
	case "json_schema":
		name := strings.TrimSpace(f.Name)
		if name == "" {
			return nil, fmt.Errorf("text.format json_schema requires name")
		}
		trimmedSchema := bytes.TrimSpace(f.Schema)
		if len(trimmedSchema) == 0 || bytes.Equal(trimmedSchema, []byte("null")) {
			return nil, fmt.Errorf("text.format json_schema requires schema")
		}
		schema, err := unmarshalOrderedMap(trimmedSchema)
		if err != nil {
			return nil, fmt.Errorf("text.format json_schema has invalid schema: %w", err)
		}
		js := &openai.JsonSchema{
			Name:   name,
			Schema: schema,
			Strict: cloneBoolPtr(f.Strict),
		}
		if f.Description != "" {
			desc := f.Description
			js.Description = &desc
		}
		return &openai.ResponseFormat{
			Type:       "json_schema",
			JsonSchema: js,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported text.format type %q", f.Type)
	}
}

func translateResponseToolChoice(tc *ResponseToolChoice) (*openai.ToolChoice, error) {
	if tc == nil {
		return nil, nil
	}
	if strings.TrimSpace(tc.Mode) != "" {
		mode := strings.ToLower(strings.TrimSpace(tc.Mode))
		switch mode {
		case "auto":
			v := openai.ToolChoiceAuto
			return &openai.ToolChoice{Value: &v}, nil
		case "none":
			v := openai.ToolChoiceNone
			return &openai.ToolChoice{Value: &v}, nil
		case "required":
			v := openai.ToolChoiceRequired
			return &openai.ToolChoice{Value: &v}, nil
		default:
			return nil, fmt.Errorf("unsupported tool_choice mode %q", tc.Mode)
		}
	}
	if strings.TrimSpace(tc.Type) != "" || strings.TrimSpace(tc.Name) != "" {
		objType := strings.ToLower(strings.TrimSpace(tc.Type))
		if objType != "function" {
			return nil, fmt.Errorf("unsupported tool_choice type %q", tc.Type)
		}
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			return nil, fmt.Errorf("tool_choice function requires name")
		}
		return &openai.ToolChoice{
			Struct: &openai.ToolChoiceStruct{
				Type:     "function",
				Function: &openai.Function{Name: name},
			},
		}, nil
	}
	return nil, fmt.Errorf("tool_choice must specify a mode or function name")
}

// ResponsesToChatWithHistory translates req into a ChatCompletionRequest and
// cleanly prepends prior conversation turns (for previous_response_id chaining)
// without mutating priorMessages. Top-level req.Instructions is prepended only
// for the current turn ahead of priorMessages + currentInputMessages without
// stripping any explicit system or developer messages persisted in priorMessages.
func ResponsesToChatWithHistory(req *ResponsesRequest, priorMessages []openai.Message) (*openai.ChatCompletionRequest, error) {
	chatReq, err := ResponsesToChat(req)
	if err != nil {
		return nil, err
	}
	if len(priorMessages) == 0 {
		return chatReq, nil
	}

	prior := cloneMessages(priorMessages)
	if strings.TrimSpace(req.Instructions) == "" {
		merged := make([]openai.Message, 0, len(prior)+len(chatReq.Messages))
		merged = append(merged, prior...)
		merged = append(merged, chatReq.Messages...)
		chatReq.Messages = merged
		return chatReq, nil
	}

	// ResponsesToChat placed req.Instructions at chatReq.Messages[0].
	// Preserve ALL priorMessages (including explicit system/developer input items)
	// and place only the current turn's top-level instructions at index 0.
	merged := make([]openai.Message, 0, len(prior)+len(chatReq.Messages))
	merged = append(merged, chatReq.Messages[0])
	merged = append(merged, prior...)
	merged = append(merged, chatReq.Messages[1:]...)
	chatReq.Messages = merged
	return chatReq, nil
}

func translateResponseInputItem(item ResponseInputItem, idx int) (openai.Message, error) {
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	switch itemType {
	case "function_call":
		callID := strings.TrimSpace(item.CallID)
		name := strings.TrimSpace(item.Name)
		if callID == "" {
			return openai.Message{}, fmt.Errorf("input[%d] function_call requires call_id", idx)
		}
		if name == "" {
			return openai.Message{}, fmt.Errorf("input[%d] function_call requires name", idx)
		}
		return openai.Message{
			Role: "assistant",
			ToolCalls: []openai.ToolCall{
				{
					Id:   callID,
					Type: "function",
					Function: &openai.FunctionCall{
						Name:      name,
						Arguments: normalizeArgumentsString(item.Arguments),
					},
				},
			},
		}, nil

	case "function_call_output":
		callID := strings.TrimSpace(item.CallID)
		if callID == "" {
			return openai.Message{}, fmt.Errorf("input[%d] function_call_output requires call_id", idx)
		}
		outText := item.Output
		return openai.Message{
			Role:       "tool",
			ToolCallId: &callID,
			Content:    &openai.MessageContent{String: &outText},
		}, nil

	case "", "message":
		role := strings.ToLower(strings.TrimSpace(item.Role))
		if role == "developer" {
			// Normalize OpenAI's developer role to system so non-OpenAI providers accept it.
			role = "system"
		}
		switch role {
		case "system", "user", "assistant", "tool":
		default:
			return openai.Message{}, fmt.Errorf("input[%d] has unsupported role %q", idx, item.Role)
		}
		if item.Content.IsZero() {
			return openai.Message{}, fmt.Errorf("input[%d] content is required", idx)
		}
		content, err := translateResponseInputContent(item.Content, idx)
		if err != nil {
			return openai.Message{}, err
		}
		msg := openai.Message{
			Role:    role,
			Content: content,
		}
		if role == "tool" && strings.TrimSpace(item.CallID) != "" {
			callID := strings.TrimSpace(item.CallID)
			msg.ToolCallId = &callID
		}
		return msg, nil

	default:
		return openai.Message{}, fmt.Errorf("input[%d] has unsupported item type %q", idx, item.Type)
	}
}

func translateResponseInputContent(content ResponseInputContent, itemIdx int) (*openai.MessageContent, error) {
	if len(content.Parts) == 0 {
		text := content.Text
		return &openai.MessageContent{String: &text}, nil
	}

	parts := make([]openai.Part, 0, len(content.Parts))
	for j, part := range content.Parts {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "input_text", "text", "output_text":
			parts = append(parts, newTextPart(part.Text, nil))
		case "input_image", "image_url":
			imgURL := strings.TrimSpace(part.ImageURL)
			if imgURL == "" {
				return nil, fmt.Errorf("input[%d].content[%d] image requires image_url", itemIdx, j)
			}
			parts = append(parts, newImagePart(imgURL, part.Detail, nil))
		default:
			return nil, fmt.Errorf("input[%d].content[%d] has unsupported part type %q", itemIdx, j, part.Type)
		}
	}

	if len(parts) == 1 && parts[0].Type == "text" {
		text := parts[0].GetText()
		return &openai.MessageContent{String: &text}, nil
	}
	return &openai.MessageContent{Parts: parts}, nil
}

func translateResponseFunctionTool(t ResponseTool, idx int) (openai.Tool, error) {
	name := strings.TrimSpace(t.Name)
	description := t.Description
	rawParams := t.Parameters
	strict := t.Strict

	if t.Function != nil {
		if name == "" {
			name = strings.TrimSpace(t.Function.Name)
		}
		if description == "" {
			description = t.Function.Description
		}
		if len(bytes.TrimSpace(rawParams)) == 0 {
			rawParams = t.Function.Parameters
		}
		if strict == nil {
			strict = t.Function.Strict
		}
	}

	if name == "" {
		return openai.Tool{}, fmt.Errorf("tools[%d] function name is required", idx)
	}

	fn := openai.FunctionTool{
		Name:   name,
		Strict: cloneBoolPtr(strict),
	}
	if description != "" {
		desc := description
		fn.Description = &desc
	}
	if len(bytes.TrimSpace(rawParams)) > 0 {
		params, err := unmarshalOrderedMap(rawParams)
		if err != nil {
			return openai.Tool{}, fmt.Errorf("tools[%d] %q has invalid parameters: %w", idx, name, err)
		}
		fn.Parameters = params
	}
	return openai.Tool{
		Type:     "function",
		Function: fn,
	}, nil
}

// ChatToResponses converts an OpenAI ChatCompletionResponse into an OpenAI
// Responses API response payload.
func ChatToResponses(resp *openai.ChatCompletionResponse, req *ResponsesRequest) *ResponsesResponse {
	var metadata map[string]string
	reqModel := ""
	if req != nil {
		reqModel = req.Model
		if len(req.Metadata) > 0 {
			metadata = make(map[string]string, len(req.Metadata))
			for k, v := range req.Metadata {
				metadata[k] = v
			}
		}
	}

	if resp == nil {
		return &ResponsesResponse{
			ID:        generateID("resp_"),
			Object:    "response",
			CreatedAt: time.Now().Unix(),
			Status:    "failed",
			Model:     reqModel,
			Output:    make([]ResponseOutputItem, 0),
			Metadata:  metadata,
		}
	}

	createdAt := resp.Created
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}
	model := resp.Model
	if model == "" {
		model = reqModel
	}

	output := make([]ResponseOutputItem, 0)
	var outputTextBuilder strings.Builder
	status := "completed"
	var incompleteDetails *ResponseIncompleteDetails

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		status = mapFinishReasonToResponsesStatus(choice.FinishReason)
		incompleteDetails = mapFinishReasonToIncompleteDetails(choice.FinishReason)
		msg := choice.Message

		if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
			output = append(output, ResponseOutputItem{
				Type:   "reasoning",
				ID:     generateID("rs_"),
				Status: "completed",
				Summary: []ResponseOutputContent{
					{
						Type: "summary_text",
						Text: *msg.ReasoningContent,
					},
				},
			})
		}

		text := extractMessageText(msg)
		if text != "" || (len(msg.ToolCalls) == 0 && msg.FunctionCall == nil) {
			outputTextBuilder.WriteString(text)
			output = append(output, ResponseOutputItem{
				Type:   "message",
				ID:     generateID("msg_"),
				Status: "completed",
				Role:   "assistant",
				Content: []ResponseOutputContent{
					{
						Type: "output_text",
						Text: text,
					},
				},
			})
		}

		for _, tc := range msg.ToolCalls {
			callID := tc.Id
			if callID == "" {
				callID = generateID("call_")
			}
			name := ""
			args := "{}"
			if tc.Function != nil {
				name = tc.Function.Name
				args = normalizeArgumentsString(tc.Function.Arguments)
			}
			output = append(output, ResponseOutputItem{
				Type:      "function_call",
				ID:        generateID("fc_"),
				Status:    "completed",
				CallID:    callID,
				Name:      name,
				Arguments: args,
			})
		}

		if len(msg.ToolCalls) == 0 && msg.FunctionCall != nil {
			output = append(output, ResponseOutputItem{
				Type:      "function_call",
				ID:        generateID("fc_"),
				Status:    "completed",
				CallID:    generateID("call_"),
				Name:      msg.FunctionCall.Name,
				Arguments: normalizeArgumentsString(msg.FunctionCall.Arguments),
			})
		}
	}

	return &ResponsesResponse{
		ID:                normalizeResponsesID(resp.Id),
		Object:            "response",
		CreatedAt:         createdAt,
		Status:            status,
		IncompleteDetails: incompleteDetails,
		Model:             model,
		Output:            output,
		OutputText:        outputTextBuilder.String(),
		Usage:             convertOpenAIUsageToResponseUsage(&resp.Usage),
		Metadata:          metadata,
	}
}

func normalizeResponsesID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return generateID("resp_")
	}
	if strings.HasPrefix(trimmed, "resp_") {
		return trimmed
	}
	trimmed = strings.TrimPrefix(trimmed, "chatcmpl-")
	return "resp_" + trimmed
}

func mapFinishReasonToResponsesStatus(finishReason string) string {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length", "content_filter":
		return "incomplete"
	default:
		return "completed"
	}
}

func mapFinishReasonToIncompleteDetails(finishReason string) *ResponseIncompleteDetails {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length":
		return &ResponseIncompleteDetails{Reason: "max_output_tokens"}
	case "content_filter":
		return &ResponseIncompleteDetails{Reason: "content_filter"}
	default:
		return nil
	}
}

func convertOpenAIUsageToResponseUsage(u *openai.Usage) *ResponseUsage {
	if u == nil {
		return nil
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	out := &ResponseUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  total,
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		out.InputTokensDetails = &ResponseInputTokensDetails{
			CachedTokens: u.PromptTokensDetails.CachedTokens,
		}
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		out.OutputTokensDetails = &ResponseOutputTokensDetails{
			ReasoningTokens: u.CompletionTokensDetails.ReasoningTokens,
		}
	}
	return out
}

type responseStreamToolCall struct {
	outputIndex int
	itemID      string
	callID      string
	name        string
	args        strings.Builder
}

// ResponsesStreamTranslator translates OpenAI ChatCompletionStreamResponse
// chunks into OpenAI Responses API SSE frames.
type ResponsesStreamTranslator struct {
	responseID string
	model      string
	createdAt  int64

	started         bool
	finished        bool
	sequenceNumber  int
	nextOutputIndex int

	reasoningStarted bool
	reasoningIndex   int
	reasoningItemID  string
	reasoningText    strings.Builder

	messageStarted bool
	messageIndex   int
	messageItemID  string
	outputText     strings.Builder

	toolCalls       map[int32]*responseStreamToolCall
	toolCallOrder   []int32
	nextAutoToolIdx int32
	lastToolIdx     int32

	finishReason string
	usage        *ResponseUsage
}

// NewResponsesStreamTranslator creates a stateful SSE translator for a single
// /v1/responses stream.
func NewResponsesStreamTranslator(responseID, model string) *ResponsesStreamTranslator {
	id := strings.TrimSpace(responseID)
	if id == "" {
		id = generateID("resp_")
	}
	return &ResponsesStreamTranslator{
		responseID:  id,
		model:       model,
		createdAt:   time.Now().Unix(),
		toolCalls:   make(map[int32]*responseStreamToolCall),
		lastToolIdx: -1,
	}
}

func (t *ResponsesStreamTranslator) nextSeq() int {
	seq := t.sequenceNumber
	t.sequenceNumber++
	return seq
}

// StartFrames emits response.created and response.in_progress SSE frames. It is
// idempotent if called more than once.
func (t *ResponsesStreamTranslator) StartFrames() [][]byte {
	if t.started {
		return nil
	}
	t.started = true

	baseResp := ResponsesResponse{
		ID:         t.responseID,
		Object:     "response",
		CreatedAt:  t.createdAt,
		Status:     "in_progress",
		Model:      t.model,
		Output:     make([]ResponseOutputItem, 0),
		OutputText: "",
	}

	type lifecycleEvent struct {
		Type           string            `json:"type"`
		SequenceNumber int               `json:"sequence_number"`
		Response       ResponsesResponse `json:"response"`
	}

	var frames [][]byte
	if f := formatSSEFrame("response.created", lifecycleEvent{
		Type:           "response.created",
		SequenceNumber: t.nextSeq(),
		Response:       baseResp,
	}); f != nil {
		frames = append(frames, f)
	}
	if f := formatSSEFrame("response.in_progress", lifecycleEvent{
		Type:           "response.in_progress",
		SequenceNumber: t.nextSeq(),
		Response:       baseResp,
	}); f != nil {
		frames = append(frames, f)
	}
	return frames
}

// TranslateChunk converts one OpenAI chat stream chunk into zero or more
// Responses API SSE frames.
func (t *ResponsesStreamTranslator) TranslateChunk(chunk *openai.ChatCompletionStreamResponse) [][]byte {
	if chunk == nil || t.finished {
		return nil
	}

	if chunk.Usage != nil {
		t.usage = convertOpenAIUsageToResponseUsage(chunk.Usage)
	}

	if len(chunk.Choices) == 0 {
		return nil
	}

	choice := chunk.Choices[0]
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		t.finishReason = *choice.FinishReason
	}

	delta := choice.Delta
	var frames [][]byte

	if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
		frames = append(frames, t.ensureReasoningItem()...)
		t.reasoningText.WriteString(*delta.ReasoningContent)
		type reasoningDeltaEvent struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			ItemID         string `json:"item_id"`
			OutputIndex    int    `json:"output_index"`
			SummaryIndex   int    `json:"summary_index"`
			Delta          string `json:"delta"`
		}
		if f := formatSSEFrame("response.reasoning_summary_text.delta", reasoningDeltaEvent{
			Type:           "response.reasoning_summary_text.delta",
			SequenceNumber: t.nextSeq(),
			ItemID:         t.reasoningItemID,
			OutputIndex:    t.reasoningIndex,
			SummaryIndex:   0,
			Delta:          *delta.ReasoningContent,
		}); f != nil {
			frames = append(frames, f)
		}
	}

	if delta.Content != nil && *delta.Content != "" {
		frames = append(frames, t.emitOutputTextDelta(*delta.Content)...)
	}

	if delta.Refusal != nil && *delta.Refusal != "" {
		frames = append(frames, t.emitOutputTextDelta(*delta.Refusal)...)
	}

	for _, tc := range delta.ToolCalls {
		frames = append(frames, t.translateToolCallDelta(tc)...)
	}

	if len(delta.ToolCalls) == 0 && delta.FunctionCall != nil {
		idx := t.lastToolIdx
		if idx < 0 || delta.FunctionCall.Name != "" {
			idx = t.nextAutoToolIdx
			t.nextAutoToolIdx++
		}
		frames = append(frames, t.translateToolCallDelta(openai.ToolCallDelta{
			Index:    &idx,
			Function: delta.FunctionCall,
		})...)
	}

	return frames
}

// FinishFrames closes all opened items and emits the final response.completed
// SSE frame containing the assembled ResponsesResponse and usage. It is
// idempotent if called more than once.
func (t *ResponsesStreamTranslator) FinishFrames() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true

	var frames [][]byte
	type indexedItem struct {
		outputIndex int
		item        ResponseOutputItem
	}
	completedItems := make([]indexedItem, 0)

	if t.reasoningStarted {
		fullSummary := t.reasoningText.String()
		type reasoningDoneEvent struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			ItemID         string `json:"item_id"`
			OutputIndex    int    `json:"output_index"`
			SummaryIndex   int    `json:"summary_index"`
			Text           string `json:"text"`
		}
		if f := formatSSEFrame("response.reasoning_summary_text.done", reasoningDoneEvent{
			Type:           "response.reasoning_summary_text.done",
			SequenceNumber: t.nextSeq(),
			ItemID:         t.reasoningItemID,
			OutputIndex:    t.reasoningIndex,
			SummaryIndex:   0,
			Text:           fullSummary,
		}); f != nil {
			frames = append(frames, f)
		}

		item := ResponseOutputItem{
			Type:   "reasoning",
			ID:     t.reasoningItemID,
			Status: "completed",
			Summary: []ResponseOutputContent{
				{
					Type: "summary_text",
					Text: fullSummary,
				},
			},
		}
		if f := t.emitOutputItemDone(t.reasoningIndex, item); f != nil {
			frames = append(frames, f)
		}
		completedItems = append(completedItems, indexedItem{outputIndex: t.reasoningIndex, item: item})
	}

	if t.messageStarted {
		fullText := t.outputText.String()
		type textDoneEvent struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			ItemID         string `json:"item_id"`
			OutputIndex    int    `json:"output_index"`
			ContentIndex   int    `json:"content_index"`
			Text           string `json:"text"`
		}
		if f := formatSSEFrame("response.output_text.done", textDoneEvent{
			Type:           "response.output_text.done",
			SequenceNumber: t.nextSeq(),
			ItemID:         t.messageItemID,
			OutputIndex:    t.messageIndex,
			ContentIndex:   0,
			Text:           fullText,
		}); f != nil {
			frames = append(frames, f)
		}

		part := ResponseOutputContent{Type: "output_text", Text: fullText}
		type contentPartDoneEvent struct {
			Type           string                `json:"type"`
			SequenceNumber int                   `json:"sequence_number"`
			ItemID         string                `json:"item_id"`
			OutputIndex    int                   `json:"output_index"`
			ContentIndex   int                   `json:"content_index"`
			Part           ResponseOutputContent `json:"part"`
		}
		if f := formatSSEFrame("response.content_part.done", contentPartDoneEvent{
			Type:           "response.content_part.done",
			SequenceNumber: t.nextSeq(),
			ItemID:         t.messageItemID,
			OutputIndex:    t.messageIndex,
			ContentIndex:   0,
			Part:           part,
		}); f != nil {
			frames = append(frames, f)
		}

		item := ResponseOutputItem{
			Type:    "message",
			ID:      t.messageItemID,
			Status:  "completed",
			Role:    "assistant",
			Content: []ResponseOutputContent{part},
		}
		if f := t.emitOutputItemDone(t.messageIndex, item); f != nil {
			frames = append(frames, f)
		}
		completedItems = append(completedItems, indexedItem{outputIndex: t.messageIndex, item: item})
	}

	for _, callIdx := range t.toolCallOrder {
		tc := t.toolCalls[callIdx]
		finalArgs := normalizeArgumentsString(tc.args.String())

		type fnArgsDoneEvent struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			ItemID         string `json:"item_id"`
			OutputIndex    int    `json:"output_index"`
			Arguments      string `json:"arguments"`
		}
		if f := formatSSEFrame("response.function_call_arguments.done", fnArgsDoneEvent{
			Type:           "response.function_call_arguments.done",
			SequenceNumber: t.nextSeq(),
			ItemID:         tc.itemID,
			OutputIndex:    tc.outputIndex,
			Arguments:      finalArgs,
		}); f != nil {
			frames = append(frames, f)
		}

		item := ResponseOutputItem{
			Type:      "function_call",
			ID:        tc.itemID,
			Status:    "completed",
			CallID:    tc.callID,
			Name:      tc.name,
			Arguments: finalArgs,
		}
		if f := t.emitOutputItemDone(tc.outputIndex, item); f != nil {
			frames = append(frames, f)
		}
		completedItems = append(completedItems, indexedItem{outputIndex: tc.outputIndex, item: item})
	}

	sort.Slice(completedItems, func(i, j int) bool {
		return completedItems[i].outputIndex < completedItems[j].outputIndex
	})
	finalOutput := make([]ResponseOutputItem, 0, len(completedItems))
	for _, ci := range completedItems {
		finalOutput = append(finalOutput, ci.item)
	}

	status := mapFinishReasonToResponsesStatus(t.finishReason)
	incompleteDetails := mapFinishReasonToIncompleteDetails(t.finishReason)
	finalResp := ResponsesResponse{
		ID:                t.responseID,
		Object:            "response",
		CreatedAt:         t.createdAt,
		Status:            status,
		IncompleteDetails: incompleteDetails,
		Model:             t.model,
		Output:            finalOutput,
		OutputText:        t.outputText.String(),
		Usage:             t.usage,
	}

	terminalEvent := "response.completed"
	if status == "incomplete" {
		terminalEvent = "response.incomplete"
	}

	type completedEvent struct {
		Type           string            `json:"type"`
		SequenceNumber int               `json:"sequence_number"`
		Response       ResponsesResponse `json:"response"`
	}
	if f := formatSSEFrame(terminalEvent, completedEvent{
		Type:           terminalEvent,
		SequenceNumber: t.nextSeq(),
		Response:       finalResp,
	}); f != nil {
		frames = append(frames, f)
	}

	return frames
}

func (t *ResponsesStreamTranslator) ensureReasoningItem() [][]byte {
	if t.reasoningStarted {
		return nil
	}
	t.reasoningStarted = true
	t.reasoningIndex = t.nextOutputIndex
	t.nextOutputIndex++
	t.reasoningItemID = generateID("rs_")

	item := ResponseOutputItem{
		Type:    "reasoning",
		ID:      t.reasoningItemID,
		Status:  "in_progress",
		Summary: make([]ResponseOutputContent, 0),
	}
	if f := t.emitOutputItemAdded(t.reasoningIndex, item); f != nil {
		return [][]byte{f}
	}
	return nil
}

func (t *ResponsesStreamTranslator) emitOutputTextDelta(text string) [][]byte {
	var frames [][]byte
	if !t.messageStarted {
		t.messageStarted = true
		t.messageIndex = t.nextOutputIndex
		t.nextOutputIndex++
		t.messageItemID = generateID("msg_")

		item := ResponseOutputItem{
			Type:    "message",
			ID:      t.messageItemID,
			Status:  "in_progress",
			Role:    "assistant",
			Content: make([]ResponseOutputContent, 0),
		}
		if f := t.emitOutputItemAdded(t.messageIndex, item); f != nil {
			frames = append(frames, f)
		}

		type contentPartAddedEvent struct {
			Type           string                `json:"type"`
			SequenceNumber int                   `json:"sequence_number"`
			ItemID         string                `json:"item_id"`
			OutputIndex    int                   `json:"output_index"`
			ContentIndex   int                   `json:"content_index"`
			Part           ResponseOutputContent `json:"part"`
		}
		if f := formatSSEFrame("response.content_part.added", contentPartAddedEvent{
			Type:           "response.content_part.added",
			SequenceNumber: t.nextSeq(),
			ItemID:         t.messageItemID,
			OutputIndex:    t.messageIndex,
			ContentIndex:   0,
			Part:           ResponseOutputContent{Type: "output_text", Text: ""},
		}); f != nil {
			frames = append(frames, f)
		}
	}

	t.outputText.WriteString(text)

	type textDeltaEvent struct {
		Type           string `json:"type"`
		SequenceNumber int    `json:"sequence_number"`
		ItemID         string `json:"item_id"`
		OutputIndex    int    `json:"output_index"`
		ContentIndex   int    `json:"content_index"`
		Delta          string `json:"delta"`
	}
	if f := formatSSEFrame("response.output_text.delta", textDeltaEvent{
		Type:           "response.output_text.delta",
		SequenceNumber: t.nextSeq(),
		ItemID:         t.messageItemID,
		OutputIndex:    t.messageIndex,
		ContentIndex:   0,
		Delta:          text,
	}); f != nil {
		frames = append(frames, f)
	}
	return frames
}

func (t *ResponsesStreamTranslator) translateToolCallDelta(tc openai.ToolCallDelta) [][]byte {
	callIdx := t.resolveToolIndex(tc)
	t.lastToolIdx = callIdx

	var frames [][]byte
	state, exists := t.toolCalls[callIdx]
	if !exists {
		callID := ""
		if tc.Id != nil {
			callID = *tc.Id
		}
		if callID == "" {
			callID = generateID("call_")
		}
		name := ""
		if tc.Function != nil {
			name = tc.Function.Name
		}

		state = &responseStreamToolCall{
			outputIndex: t.nextOutputIndex,
			itemID:      generateID("fc_"),
			callID:      callID,
			name:        name,
		}
		t.nextOutputIndex++
		t.toolCalls[callIdx] = state
		t.toolCallOrder = append(t.toolCallOrder, callIdx)

		item := ResponseOutputItem{
			Type:      "function_call",
			ID:        state.itemID,
			Status:    "in_progress",
			CallID:    state.callID,
			Name:      state.name,
			Arguments: "",
		}
		if f := t.emitOutputItemAdded(state.outputIndex, item); f != nil {
			frames = append(frames, f)
		}
	} else {
		if state.callID == "" && tc.Id != nil && *tc.Id != "" {
			state.callID = *tc.Id
		}
		if state.name == "" && tc.Function != nil && tc.Function.Name != "" {
			state.name = tc.Function.Name
		}
	}

	if tc.Function != nil && tc.Function.Arguments != "" {
		state.args.WriteString(tc.Function.Arguments)
		type fnArgsDeltaEvent struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			ItemID         string `json:"item_id"`
			OutputIndex    int    `json:"output_index"`
			Delta          string `json:"delta"`
		}
		if f := formatSSEFrame("response.function_call_arguments.delta", fnArgsDeltaEvent{
			Type:           "response.function_call_arguments.delta",
			SequenceNumber: t.nextSeq(),
			ItemID:         state.itemID,
			OutputIndex:    state.outputIndex,
			Delta:          tc.Function.Arguments,
		}); f != nil {
			frames = append(frames, f)
		}
	}

	return frames
}

func (t *ResponsesStreamTranslator) resolveToolIndex(tc openai.ToolCallDelta) int32 {
	if tc.Index != nil {
		if *tc.Index >= t.nextAutoToolIdx {
			t.nextAutoToolIdx = *tc.Index + 1
		}
		return *tc.Index
	}
	startsNew := (tc.Id != nil && *tc.Id != "") || (tc.Function != nil && tc.Function.Name != "")
	if startsNew || t.lastToolIdx < 0 {
		idx := t.nextAutoToolIdx
		t.nextAutoToolIdx++
		return idx
	}
	return t.lastToolIdx
}

func (t *ResponsesStreamTranslator) emitOutputItemAdded(outputIndex int, item ResponseOutputItem) []byte {
	type outputItemAddedEvent struct {
		Type           string             `json:"type"`
		SequenceNumber int                `json:"sequence_number"`
		OutputIndex    int                `json:"output_index"`
		Item           ResponseOutputItem `json:"item"`
	}
	return formatSSEFrame("response.output_item.added", outputItemAddedEvent{
		Type:           "response.output_item.added",
		SequenceNumber: t.nextSeq(),
		OutputIndex:    outputIndex,
		Item:           item,
	})
}

func (t *ResponsesStreamTranslator) emitOutputItemDone(outputIndex int, item ResponseOutputItem) []byte {
	type outputItemDoneEvent struct {
		Type           string             `json:"type"`
		SequenceNumber int                `json:"sequence_number"`
		OutputIndex    int                `json:"output_index"`
		Item           ResponseOutputItem `json:"item"`
	}
	return formatSSEFrame("response.output_item.done", outputItemDoneEvent{
		Type:           "response.output_item.done",
		SequenceNumber: t.nextSeq(),
		OutputIndex:    outputIndex,
		Item:           item,
	})
}
