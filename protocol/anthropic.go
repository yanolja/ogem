package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/yanolja/ogem/openai"
)

// AnthropicMessagesRequest represents a native Anthropic POST /v1/messages request.
type AnthropicMessagesRequest struct {
	Model         string               `json:"model"`
	MaxTokens     int32                `json:"max_tokens"`
	Messages      []AnthropicMessage   `json:"messages"`
	System        AnthropicSystem      `json:"system,omitzero"`
	Temperature   *float32             `json:"temperature,omitempty"`
	TopP          *float32             `json:"top_p,omitempty"`
	TopK          *int32               `json:"top_k,omitempty"`
	StopSequences []string             `json:"stop_sequences,omitempty"`
	Stream        bool                 `json:"stream,omitempty"`
	Tools         []AnthropicTool      `json:"tools,omitempty"`
	ToolChoice    *AnthropicToolChoice `json:"tool_choice,omitempty"`
	Thinking      *AnthropicThinking   `json:"thinking,omitempty"`
	Metadata      map[string]any       `json:"metadata,omitempty"`
}

// AnthropicSystem represents the polymorphic Anthropic "system" field, which
// accepts either a plain string or an array of content blocks.
type AnthropicSystem struct {
	Text   string
	Blocks []AnthropicContentBlock
}

// AnthropicSystemText constructs a plain-string Anthropic system prompt.
func AnthropicSystemText(text string) AnthropicSystem {
	return AnthropicSystem{Text: text}
}

// AnthropicSystemBlocks constructs a block-array Anthropic system prompt.
func AnthropicSystemBlocks(blocks ...AnthropicContentBlock) AnthropicSystem {
	return AnthropicSystem{Blocks: blocks}
}

// IsZero reports whether the system prompt is empty.
func (s AnthropicSystem) IsZero() bool {
	return s.Text == "" && len(s.Blocks) == 0
}

// MarshalJSON encodes AnthropicSystem as a JSON string or block array.
func (s AnthropicSystem) MarshalJSON() ([]byte, error) {
	if len(s.Blocks) > 0 {
		return json.Marshal(s.Blocks)
	}
	if s.Text != "" {
		return json.Marshal(s.Text)
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes either a plain JSON string, an array of content blocks,
// or null into AnthropicSystem.
func (s *AnthropicSystem) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		s.Text = ""
		s.Blocks = nil
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return fmt.Errorf("invalid anthropic system string: %w", err)
		}
		s.Text = text
		s.Blocks = nil
		return nil
	case '[':
		var blocks []AnthropicContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return fmt.Errorf("invalid anthropic system blocks: %w", err)
		}
		s.Text = ""
		s.Blocks = blocks
		return nil
	default:
		return fmt.Errorf("anthropic system must be a string or an array of content blocks")
	}
}

// AnthropicMessage represents a single user or assistant turn in Anthropic Messages API.
type AnthropicMessage struct {
	Role    string           `json:"role"`
	Content AnthropicContent `json:"content"`
}

// AnthropicContent represents polymorphic Anthropic content, supporting either
// a plain string or an array of content blocks.
type AnthropicContent struct {
	Text   string
	Blocks []AnthropicContentBlock
	IsText bool
}

// AnthropicTextContent constructs plain-string Anthropic content.
func AnthropicTextContent(text string) AnthropicContent {
	return AnthropicContent{Text: text, IsText: true}
}

// AnthropicBlockContent constructs block-array Anthropic content.
func AnthropicBlockContent(blocks ...AnthropicContentBlock) AnthropicContent {
	return AnthropicContent{Blocks: blocks}
}

// IsZero reports whether no string or block content has been set.
func (c AnthropicContent) IsZero() bool {
	return !c.IsText && c.Text == "" && len(c.Blocks) == 0
}

// PlainText returns concatenated text extracted from string or text-block content.
func (c AnthropicContent) PlainText() string {
	if len(c.Blocks) == 0 {
		return c.Text
	}
	var parts []string
	for _, b := range c.Blocks {
		if b.Type == "" || b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// MarshalJSON encodes AnthropicContent as a JSON string or array of blocks.
func (c AnthropicContent) MarshalJSON() ([]byte, error) {
	if len(c.Blocks) > 0 {
		return json.Marshal(c.Blocks)
	}
	if c.IsText || c.Text != "" {
		return json.Marshal(c.Text)
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes either a JSON string, a content block array, or null.
func (c *AnthropicContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		c.Text = ""
		c.Blocks = nil
		c.IsText = false
		return nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return fmt.Errorf("invalid anthropic content string: %w", err)
		}
		c.Text = text
		c.Blocks = nil
		c.IsText = true
		return nil
	case '[':
		var blocks []AnthropicContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return fmt.Errorf("invalid anthropic content blocks: %w", err)
		}
		c.Text = ""
		c.Blocks = blocks
		c.IsText = false
		return nil
	default:
		return fmt.Errorf("anthropic content must be a string or an array of content blocks")
	}
}

// AnthropicImageSource describes an inline base64 or remote URL image block source.
type AnthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// AnthropicContentBlock represents a typed block in Anthropic messages and responses.
type AnthropicContentBlock struct {
	Type         string                `json:"type"`
	Text         string                `json:"text,omitempty"`
	Thinking     string                `json:"thinking,omitempty"`
	Signature    string                `json:"signature,omitempty"`
	Source       *AnthropicImageSource `json:"source,omitempty"`
	ID           string                `json:"id,omitempty"`
	Name         string                `json:"name,omitempty"`
	Input        json.RawMessage       `json:"input,omitempty"`
	ToolUseID    string                `json:"tool_use_id,omitempty"`
	Content      AnthropicContent      `json:"content,omitzero"`
	IsError      bool                  `json:"is_error,omitempty"`
	CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
}

// MarshalJSON serializes each AnthropicContentBlock variant cleanly so empty
// required fields (e.g. text:"" or input:{}) are preserved and unrelated fields
// such as zero Content are omitted across all JSON encoders.
func (b AnthropicContentBlock) MarshalJSON() ([]byte, error) {
	switch b.Type {
	case "text":
		type wireTextBlock struct {
			Type         string               `json:"type"`
			Text         string               `json:"text"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireTextBlock{
			Type:         "text",
			Text:         b.Text,
			CacheControl: b.CacheControl,
		})
	case "thinking":
		type wireThinkingBlock struct {
			Type         string               `json:"type"`
			Thinking     string               `json:"thinking"`
			Signature    string               `json:"signature,omitempty"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireThinkingBlock{
			Type:         "thinking",
			Thinking:     b.Thinking,
			Signature:    b.Signature,
			CacheControl: b.CacheControl,
		})
	case "image":
		type wireImageBlock struct {
			Type         string                `json:"type"`
			Source       *AnthropicImageSource `json:"source,omitempty"`
			CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireImageBlock{
			Type:         "image",
			Source:       b.Source,
			CacheControl: b.CacheControl,
		})
	case "tool_use":
		input := b.Input
		if len(bytes.TrimSpace(input)) == 0 {
			input = json.RawMessage(`{}`)
		}
		type wireToolUseBlock struct {
			Type         string               `json:"type"`
			ID           string               `json:"id"`
			Name         string               `json:"name"`
			Input        json.RawMessage      `json:"input"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireToolUseBlock{
			Type:         "tool_use",
			ID:           b.ID,
			Name:         b.Name,
			Input:        input,
			CacheControl: b.CacheControl,
		})
	case "tool_result":
		var contentPtr *AnthropicContent
		if !b.Content.IsZero() {
			cp := b.Content
			contentPtr = &cp
		}
		type wireToolResultBlock struct {
			Type         string               `json:"type"`
			ToolUseID    string               `json:"tool_use_id"`
			Content      *AnthropicContent    `json:"content,omitempty"`
			IsError      bool                 `json:"is_error,omitempty"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireToolResultBlock{
			Type:         "tool_result",
			ToolUseID:    b.ToolUseID,
			Content:      contentPtr,
			IsError:      b.IsError,
			CacheControl: b.CacheControl,
		})
	default:
		var contentPtr *AnthropicContent
		if !b.Content.IsZero() {
			cp := b.Content
			contentPtr = &cp
		}
		type wireGenericBlock struct {
			Type         string                `json:"type"`
			Text         string                `json:"text,omitempty"`
			Thinking     string                `json:"thinking,omitempty"`
			Signature    string                `json:"signature,omitempty"`
			Source       *AnthropicImageSource `json:"source,omitempty"`
			ID           string                `json:"id,omitempty"`
			Name         string                `json:"name,omitempty"`
			Input        json.RawMessage       `json:"input,omitempty"`
			ToolUseID    string                `json:"tool_use_id,omitempty"`
			Content      *AnthropicContent     `json:"content,omitempty"`
			IsError      bool                  `json:"is_error,omitempty"`
			CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireGenericBlock{
			Type:         b.Type,
			Text:         b.Text,
			Thinking:     b.Thinking,
			Signature:    b.Signature,
			Source:       b.Source,
			ID:           b.ID,
			Name:         b.Name,
			Input:        b.Input,
			ToolUseID:    b.ToolUseID,
			Content:      contentPtr,
			IsError:      b.IsError,
			CacheControl: b.CacheControl,
		})
	}
}

// AnthropicTool declares a function tool in an Anthropic Messages request.
type AnthropicTool struct {
	Name         string               `json:"name"`
	Description  string               `json:"description,omitempty"`
	InputSchema  json.RawMessage      `json:"input_schema,omitempty"`
	CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
}

// AnthropicToolChoice controls tool selection in an Anthropic Messages request.
type AnthropicToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

// AnthropicThinking configures extended thinking / reasoning token budgets.
type AnthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens *int32 `json:"budget_tokens,omitempty"`
}

// AnthropicUsage reports input, output, and prompt-cache token counts.
type AnthropicUsage struct {
	InputTokens              int32 `json:"input_tokens"`
	OutputTokens             int32 `json:"output_tokens"`
	CacheCreationInputTokens int32 `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int32 `json:"cache_read_input_tokens,omitempty"`
}

// AnthropicMessagesResponse represents a native Anthropic POST /v1/messages response.
type AnthropicMessagesResponse struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"`
	Role         string                  `json:"role"`
	Model        string                  `json:"model"`
	Content      []AnthropicContentBlock `json:"content"`
	StopReason   string                  `json:"stop_reason"`
	StopSequence *string                 `json:"stop_sequence"`
	Usage        AnthropicUsage          `json:"usage"`
}

// AnthropicCountTokensRequest represents POST /v1/messages/count_tokens input.
type AnthropicCountTokensRequest struct {
	Model      string               `json:"model"`
	Messages   []AnthropicMessage   `json:"messages"`
	System     AnthropicSystem      `json:"system,omitzero"`
	Tools      []AnthropicTool      `json:"tools,omitempty"`
	ToolChoice *AnthropicToolChoice `json:"tool_choice,omitempty"`
	Thinking   *AnthropicThinking   `json:"thinking,omitempty"`
}

// AnthropicCountTokensResponse represents POST /v1/messages/count_tokens output.
type AnthropicCountTokensResponse struct {
	InputTokens int `json:"input_tokens"`
}

// AnthropicErrorEnvelope is the standard Anthropic JSON error payload.
type AnthropicErrorEnvelope struct {
	Type  string               `json:"type"`
	Error AnthropicErrorDetail `json:"error"`
}

// AnthropicErrorDetail describes an error inside AnthropicErrorEnvelope.
type AnthropicErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// AnthropicToOpenAI translates a native Anthropic Messages request into ogem's
// canonical OpenAI ChatCompletionRequest. Validation fails closed on missing or
// unsupported fields.
func AnthropicToOpenAI(req *AnthropicMessagesRequest) (*openai.ChatCompletionRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("anthropic request is required")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("messages must not be empty")
	}
	if req.MaxTokens < 0 {
		return nil, fmt.Errorf("max_tokens must be non-negative")
	}

	messages := make([]openai.Message, 0, len(req.Messages)+1)

	if !req.System.IsZero() {
		sysMsg, err := translateAnthropicSystem(req.System)
		if err != nil {
			return nil, err
		}
		messages = append(messages, sysMsg)
	}

	for i, msg := range req.Messages {
		translated, err := translateAnthropicMessage(msg, i)
		if err != nil {
			return nil, err
		}
		messages = append(messages, translated...)
	}

	out := &openai.ChatCompletionRequest{
		Model:       model,
		Messages:    messages,
		Temperature: cloneFloat32Ptr(req.Temperature),
		TopP:        cloneFloat32Ptr(req.TopP),
	}

	if req.MaxTokens > 0 {
		mt := req.MaxTokens
		out.MaxTokens = &mt
	}

	if len(req.StopSequences) > 0 {
		seqs := make([]string, len(req.StopSequences))
		copy(seqs, req.StopSequences)
		out.StopSequences = &openai.StopSequences{Sequences: seqs}
	}

	if req.Stream {
		stream := true
		includeUsage := true
		out.Stream = &stream
		out.StreamOptions = &openai.StreamOptions{IncludeUsage: &includeUsage}
	}

	if len(req.Tools) > 0 {
		tools := make([]openai.Tool, 0, len(req.Tools))
		for i, t := range req.Tools {
			name := strings.TrimSpace(t.Name)
			if name == "" {
				return nil, fmt.Errorf("tool[%d] name is required", i)
			}
			fn := openai.FunctionTool{Name: name}
			if t.Description != "" {
				desc := t.Description
				fn.Description = &desc
			}
			if len(bytes.TrimSpace(t.InputSchema)) > 0 {
				params, err := unmarshalOrderedMap(t.InputSchema)
				if err != nil {
					return nil, fmt.Errorf("tool %q has invalid input_schema: %w", name, err)
				}
				fn.Parameters = params
			}
			tools = append(tools, openai.Tool{
				Type:     "function",
				Function: fn,
			})
		}
		out.Tools = tools
	}

	if req.ToolChoice != nil {
		tc, err := translateAnthropicToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		out.ToolChoice = tc
		if req.ToolChoice.DisableParallelToolUse != nil {
			parallel := !*req.ToolChoice.DisableParallelToolUse
			out.ParallelToolCalls = &parallel
		}
	}

	if req.Thinking != nil {
		thinkingType := strings.ToLower(strings.TrimSpace(req.Thinking.Type))
		switch thinkingType {
		case "enabled", "disabled", "adaptive":
		default:
			return nil, fmt.Errorf("unsupported thinking type %q", req.Thinking.Type)
		}
		if req.Thinking.BudgetTokens != nil && *req.Thinking.BudgetTokens < 0 {
			return nil, fmt.Errorf("thinking budget_tokens must be non-negative")
		}
		out.Thinking = &openai.ThinkingConfig{
			Type:         thinkingType,
			BudgetTokens: cloneInt32Ptr(req.Thinking.BudgetTokens),
		}
	}

	if len(req.Metadata) > 0 {
		if userID, ok := req.Metadata["user_id"].(string); ok && strings.TrimSpace(userID) != "" {
			u := userID
			out.User = &u
		}
		out.Metadata = mapToOrderedMap(req.Metadata)
	}

	return out, nil
}

func translateAnthropicSystem(sys AnthropicSystem) (openai.Message, error) {
	if len(sys.Blocks) == 0 {
		text := sys.Text
		return openai.Message{
			Role:    "system",
			Content: &openai.MessageContent{String: &text},
		}, nil
	}

	parts := make([]openai.Part, 0, len(sys.Blocks))
	hasCacheControl := false
	for i, block := range sys.Blocks {
		blockType := strings.ToLower(strings.TrimSpace(block.Type))
		if blockType != "" && blockType != "text" {
			return openai.Message{}, fmt.Errorf("system[%d] has unsupported block type %q", i, block.Type)
		}
		if block.CacheControl != nil {
			hasCacheControl = true
		}
		parts = append(parts, newTextPart(block.Text, block.CacheControl))
	}

	if len(parts) == 1 && !hasCacheControl {
		text := parts[0].GetText()
		return openai.Message{
			Role:    "system",
			Content: &openai.MessageContent{String: &text},
		}, nil
	}

	return openai.Message{
		Role:    "system",
		Content: &openai.MessageContent{Parts: parts},
	}, nil
}

func translateAnthropicMessage(msg AnthropicMessage, idx int) ([]openai.Message, error) {
	role := strings.ToLower(strings.TrimSpace(msg.Role))
	if role != "user" && role != "assistant" {
		return nil, fmt.Errorf("messages[%d] has unsupported role %q", idx, msg.Role)
	}
	if msg.Content.IsZero() {
		return nil, fmt.Errorf("messages[%d] content is required", idx)
	}

	if len(msg.Content.Blocks) == 0 {
		text := msg.Content.Text
		return []openai.Message{{
			Role:    role,
			Content: &openai.MessageContent{String: &text},
		}}, nil
	}

	if role == "user" {
		return translateAnthropicUserBlocks(msg.Content.Blocks, idx)
	}
	return translateAnthropicAssistantBlocks(msg.Content.Blocks, idx)
}

func translateAnthropicUserBlocks(blocks []AnthropicContentBlock, msgIdx int) ([]openai.Message, error) {
	var toolMsgs []openai.Message
	var userParts []openai.Part

	for i, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Type)) {
		case "tool_result":
			toolUseID := strings.TrimSpace(block.ToolUseID)
			if toolUseID == "" {
				return nil, fmt.Errorf("messages[%d].content[%d] tool_result requires tool_use_id", msgIdx, i)
			}
			resultText, extraImages, err := extractToolResultContent(block.Content, msgIdx, i)
			if err != nil {
				return nil, err
			}
			idCopy := toolUseID
			textCopy := resultText
			toolMsgs = append(toolMsgs, openai.Message{
				Role:       "tool",
				ToolCallId: &idCopy,
				Content:    &openai.MessageContent{String: &textCopy},
			})
			userParts = append(userParts, extraImages...)

		case "text":
			userParts = append(userParts, newTextPart(block.Text, block.CacheControl))

		case "image":
			imgURL, err := resolveAnthropicImageSource(block.Source)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content[%d] invalid image: %w", msgIdx, i, err)
			}
			userParts = append(userParts, newImagePart(imgURL, "", block.CacheControl))

		default:
			return nil, fmt.Errorf("messages[%d].content[%d] has unsupported user block type %q", msgIdx, i, block.Type)
		}
	}

	// Emit OpenAI role:"tool" messages before any trailing user text/image content
	// so every tool_call_id immediately follows the preceding assistant tool_calls.
	out := make([]openai.Message, 0, len(toolMsgs)+1)
	out = append(out, toolMsgs...)

	if len(userParts) > 0 {
		if len(userParts) == 1 && userParts[0].Type == "text" && userParts[0].CacheControl == nil {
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

	if len(out) == 0 {
		return nil, fmt.Errorf("messages[%d] produced no content", msgIdx)
	}
	return out, nil
}

func extractToolResultContent(content AnthropicContent, msgIdx, blockIdx int) (string, []openai.Part, error) {
	if len(content.Blocks) == 0 {
		return content.Text, nil, nil
	}
	var textParts []string
	var images []openai.Part
	for j, inner := range content.Blocks {
		switch strings.ToLower(strings.TrimSpace(inner.Type)) {
		case "", "text":
			textParts = append(textParts, inner.Text)
		case "image":
			imgURL, err := resolveAnthropicImageSource(inner.Source)
			if err != nil {
				return "", nil, fmt.Errorf("messages[%d].content[%d].content[%d] invalid image: %w", msgIdx, blockIdx, j, err)
			}
			images = append(images, newImagePart(imgURL, "", inner.CacheControl))
		default:
			return "", nil, fmt.Errorf("messages[%d].content[%d].content[%d] unsupported tool_result block type %q", msgIdx, blockIdx, j, inner.Type)
		}
	}
	return strings.Join(textParts, "\n"), images, nil
}

func translateAnthropicAssistantBlocks(blocks []AnthropicContentBlock, msgIdx int) ([]openai.Message, error) {
	var thinkingParts []string
	var textParts []openai.Part
	var toolCalls []openai.ToolCall

	for i, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Type)) {
		case "thinking":
			if block.Thinking != "" {
				thinkingParts = append(thinkingParts, block.Thinking)
			}

		case "text":
			textParts = append(textParts, newTextPart(block.Text, block.CacheControl))

		case "tool_use":
			id := strings.TrimSpace(block.ID)
			name := strings.TrimSpace(block.Name)
			if id == "" {
				return nil, fmt.Errorf("messages[%d].content[%d] tool_use requires id", msgIdx, i)
			}
			if name == "" {
				return nil, fmt.Errorf("messages[%d].content[%d] tool_use requires name", msgIdx, i)
			}
			args := "{}"
			trimmed := bytes.TrimSpace(block.Input)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				if !json.Valid(trimmed) {
					return nil, fmt.Errorf("messages[%d].content[%d] tool_use input is invalid JSON", msgIdx, i)
				}
				var compacted bytes.Buffer
				if err := json.Compact(&compacted, trimmed); err != nil {
					return nil, fmt.Errorf("messages[%d].content[%d] tool_use input is invalid JSON: %w", msgIdx, i, err)
				}
				args = compacted.String()
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   id,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      name,
					Arguments: args,
				},
			})

		default:
			return nil, fmt.Errorf("messages[%d].content[%d] has unsupported assistant block type %q", msgIdx, i, block.Type)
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
	if len(textParts) == 1 && textParts[0].CacheControl == nil {
		text := textParts[0].GetText()
		msg.Content = &openai.MessageContent{String: &text}
	} else if len(textParts) > 0 {
		msg.Content = &openai.MessageContent{Parts: textParts}
	}

	if msg.Content == nil && len(msg.ToolCalls) == 0 && msg.ReasoningContent == nil {
		return nil, fmt.Errorf("messages[%d] assistant message produced no content", msgIdx)
	}
	return []openai.Message{msg}, nil
}

func resolveAnthropicImageSource(src *AnthropicImageSource) (string, error) {
	if src == nil {
		return "", fmt.Errorf("image source is required")
	}
	switch strings.ToLower(strings.TrimSpace(src.Type)) {
	case "base64":
		mediaType := strings.TrimSpace(src.MediaType)
		data := strings.TrimSpace(src.Data)
		if mediaType == "" {
			return "", fmt.Errorf("base64 image requires media_type")
		}
		if data == "" {
			return "", fmt.Errorf("base64 image requires data")
		}
		return "data:" + mediaType + ";base64," + data, nil
	case "url":
		u := strings.TrimSpace(src.URL)
		if u == "" {
			return "", fmt.Errorf("url image requires url")
		}
		return u, nil
	default:
		return "", fmt.Errorf("unsupported image source type %q", src.Type)
	}
}

func translateAnthropicToolChoice(tc *AnthropicToolChoice) (*openai.ToolChoice, error) {
	switch strings.ToLower(strings.TrimSpace(tc.Type)) {
	case "auto":
		v := openai.ToolChoiceAuto
		return &openai.ToolChoice{Value: &v}, nil
	case "any":
		v := openai.ToolChoiceRequired
		return &openai.ToolChoice{Value: &v}, nil
	case "none":
		v := openai.ToolChoiceNone
		return &openai.ToolChoice{Value: &v}, nil
	case "tool":
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			return nil, fmt.Errorf("tool_choice of type \"tool\" requires name")
		}
		return &openai.ToolChoice{
			Struct: &openai.ToolChoiceStruct{
				Type:     "function",
				Function: &openai.Function{Name: name},
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported tool_choice type %q", tc.Type)
	}
}

// OpenAIToAnthropic converts an OpenAI ChatCompletionResponse into a native
// AnthropicMessagesResponse.
func OpenAIToAnthropic(resp *openai.ChatCompletionResponse, requestedModel string) *AnthropicMessagesResponse {
	if resp == nil {
		return &AnthropicMessagesResponse{
			ID:           generateID("msg_"),
			Type:         "message",
			Role:         "assistant",
			Model:        requestedModel,
			Content:      make([]AnthropicContentBlock, 0),
			StopReason:   "end_turn",
			StopSequence: nil,
		}
	}

	model := requestedModel
	if model == "" {
		model = resp.Model
	}

	content := make([]AnthropicContentBlock, 0)
	finishReason := ""
	hasToolUse := false

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		finishReason = choice.FinishReason
		msg := choice.Message

		if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
			content = append(content, AnthropicContentBlock{
				Type:     "thinking",
				Thinking: *msg.ReasoningContent,
			})
		}

		if text := extractMessageText(msg); text != "" {
			content = append(content, AnthropicContentBlock{
				Type: "text",
				Text: text,
			})
		}

		for _, tc := range msg.ToolCalls {
			id := tc.Id
			if id == "" {
				id = generateID("toolu_")
			}
			name := ""
			rawArgs := ""
			if tc.Function != nil {
				name = tc.Function.Name
				rawArgs = tc.Function.Arguments
			}
			content = append(content, AnthropicContentBlock{
				Type:  "tool_use",
				ID:    id,
				Name:  name,
				Input: normalizeJSONObject(rawArgs),
			})
			hasToolUse = true
		}

		if len(msg.ToolCalls) == 0 && msg.FunctionCall != nil {
			content = append(content, AnthropicContentBlock{
				Type:  "tool_use",
				ID:    generateID("toolu_"),
				Name:  msg.FunctionCall.Name,
				Input: normalizeJSONObject(msg.FunctionCall.Arguments),
			})
			hasToolUse = true
		}
	}

	usage := AnthropicUsage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
	}
	if resp.Usage.PromptTokensDetails != nil && resp.Usage.PromptTokensDetails.CachedTokens > 0 {
		usage.CacheReadInputTokens = resp.Usage.PromptTokensDetails.CachedTokens
	}

	return &AnthropicMessagesResponse{
		ID:           normalizeAnthropicMessageID(resp.Id),
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      content,
		StopReason:   mapFinishReasonToAnthropic(finishReason, hasToolUse),
		StopSequence: nil,
		Usage:        usage,
	}
}

func normalizeAnthropicMessageID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return generateID("msg_")
	}
	if strings.HasPrefix(trimmed, "msg_") {
		return trimmed
	}
	trimmed = strings.TrimPrefix(trimmed, "chatcmpl-")
	return "msg_" + trimmed
}

func mapFinishReasonToAnthropic(finishReason string, hasToolUse bool) string {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	case "stop_sequence":
		return "stop_sequence"
	default:
		// Some OpenAI-compatible backends report finish_reason:"stop" alongside
		// tool_calls; Anthropic clients require stop_reason:"tool_use" to dispatch tools.
		if hasToolUse {
			return "tool_use"
		}
		return "end_turn"
	}
}

type anthropicBlockKind int

const (
	anthropicBlockNone anthropicBlockKind = iota
	anthropicBlockThinking
	anthropicBlockText
	anthropicBlockToolUse
)

// AnthropicStreamTranslator translates a sequence of OpenAI ChatCompletionStreamResponse
// chunks into strictly ordered Anthropic Messages API SSE frames.
type AnthropicStreamTranslator struct {
	messageID       string
	model           string
	inputTokens     int32
	outputTokens    int32
	cacheReadTokens int32
	usageSeen       bool

	started         bool
	finished        bool
	activeKind      anthropicBlockKind
	activeIndex     int
	nextIndex       int
	activeToolIdx   int32
	nextAutoToolIdx int32
	hasToolUse      bool
	finishReason    string
	emittedText     strings.Builder
}

// NewAnthropicStreamTranslator creates a stateful SSE translator for a single
// Anthropic Messages stream.
func NewAnthropicStreamTranslator(messageID, model string, inputTokens int32) *AnthropicStreamTranslator {
	id := strings.TrimSpace(messageID)
	if id == "" {
		id = generateID("msg_")
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	return &AnthropicStreamTranslator{
		messageID:     id,
		model:         model,
		inputTokens:   inputTokens,
		activeKind:    anthropicBlockNone,
		activeIndex:   -1,
		activeToolIdx: -1,
	}
}

// StartFrames emits the initial Anthropic message_start SSE frame. It is
// idempotent if called more than once.
func (t *AnthropicStreamTranslator) StartFrames() [][]byte {
	if t.started {
		return nil
	}
	t.started = true

	type startMessage struct {
		ID           string                  `json:"id"`
		Type         string                  `json:"type"`
		Role         string                  `json:"role"`
		Model        string                  `json:"model"`
		Content      []AnthropicContentBlock `json:"content"`
		StopReason   *string                 `json:"stop_reason"`
		StopSequence *string                 `json:"stop_sequence"`
		Usage        AnthropicUsage          `json:"usage"`
	}
	type startEvent struct {
		Type    string       `json:"type"`
		Message startMessage `json:"message"`
	}

	frame := formatSSEFrame("message_start", startEvent{
		Type: "message_start",
		Message: startMessage{
			ID:           t.messageID,
			Type:         "message",
			Role:         "assistant",
			Model:        t.model,
			Content:      make([]AnthropicContentBlock, 0),
			StopReason:   nil,
			StopSequence: nil,
			Usage: AnthropicUsage{
				InputTokens:  t.inputTokens,
				OutputTokens: 0,
			},
		},
	})
	if frame == nil {
		return nil
	}
	return [][]byte{frame}
}

// TranslateChunk converts one OpenAI stream chunk into zero or more Anthropic
// SSE frames, maintaining strict content_block_start/delta/stop ordering across
// thinking, text, and tool_use transitions.
func (t *AnthropicStreamTranslator) TranslateChunk(chunk *openai.ChatCompletionStreamResponse) [][]byte {
	if chunk == nil || t.finished {
		return nil
	}

	if chunk.Usage != nil {
		t.usageSeen = true
		if chunk.Usage.PromptTokens > 0 {
			t.inputTokens = chunk.Usage.PromptTokens
		}
		if chunk.Usage.CompletionTokens > 0 {
			t.outputTokens = chunk.Usage.CompletionTokens
		}
		if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
			t.cacheReadTokens = chunk.Usage.PromptTokensDetails.CachedTokens
		}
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
		frames = append(frames, t.ensureBlock(anthropicBlockThinking, -1, "", "")...)
		frames = append(frames, t.emitThinkingDelta(*delta.ReasoningContent))
		t.emittedText.WriteString(*delta.ReasoningContent)
	}

	if delta.Content != nil && *delta.Content != "" {
		frames = append(frames, t.ensureBlock(anthropicBlockText, -1, "", "")...)
		frames = append(frames, t.emitTextDelta(*delta.Content))
		t.emittedText.WriteString(*delta.Content)
	}

	if delta.Refusal != nil && *delta.Refusal != "" {
		frames = append(frames, t.ensureBlock(anthropicBlockText, -1, "", "")...)
		frames = append(frames, t.emitTextDelta(*delta.Refusal))
		t.emittedText.WriteString(*delta.Refusal)
	}

	for _, tc := range delta.ToolCalls {
		callIdx := t.resolveToolIndex(tc)
		toolID := ""
		if tc.Id != nil {
			toolID = *tc.Id
		}
		toolName := ""
		toolArgs := ""
		if tc.Function != nil {
			toolName = tc.Function.Name
			toolArgs = tc.Function.Arguments
		}
		frames = append(frames, t.ensureBlock(anthropicBlockToolUse, callIdx, toolID, toolName)...)
		if toolArgs != "" {
			frames = append(frames, t.emitInputJSONDelta(toolArgs))
			t.emittedText.WriteString(toolArgs)
		}
	}

	if len(delta.ToolCalls) == 0 && delta.FunctionCall != nil {
		callIdx := t.activeToolIdx
		if t.activeKind != anthropicBlockToolUse || delta.FunctionCall.Name != "" {
			callIdx = t.nextAutoToolIdx
			t.nextAutoToolIdx++
		}
		frames = append(frames, t.ensureBlock(anthropicBlockToolUse, callIdx, "", delta.FunctionCall.Name)...)
		if delta.FunctionCall.Arguments != "" {
			frames = append(frames, t.emitInputJSONDelta(delta.FunctionCall.Arguments))
			t.emittedText.WriteString(delta.FunctionCall.Arguments)
		}
	}

	return frames
}

// FinishFrames closes any open content block and emits message_delta and
// message_stop frames. Calling FinishFrames multiple times is a safe no-op.
func (t *AnthropicStreamTranslator) FinishFrames() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true

	var frames [][]byte
	if stopFrame := t.closeActiveBlock(); stopFrame != nil {
		frames = append(frames, stopFrame)
	}

	outTokens := t.outputTokens
	if !t.usageSeen && outTokens == 0 && t.emittedText.Len() > 0 {
		outTokens = clampInt32(EstimateTextTokens(t.emittedText.String()))
	}

	type messageDeltaBody struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
	}
	type messageDeltaUsage struct {
		OutputTokens         int32 `json:"output_tokens"`
		InputTokens          int32 `json:"input_tokens,omitempty"`
		CacheReadInputTokens int32 `json:"cache_read_input_tokens,omitempty"`
	}
	type messageDeltaEvent struct {
		Type  string            `json:"type"`
		Delta messageDeltaBody  `json:"delta"`
		Usage messageDeltaUsage `json:"usage"`
	}

	usage := messageDeltaUsage{
		OutputTokens:         outTokens,
		CacheReadInputTokens: t.cacheReadTokens,
	}
	if t.usageSeen && t.inputTokens > 0 {
		usage.InputTokens = t.inputTokens
	}

	if deltaFrame := formatSSEFrame("message_delta", messageDeltaEvent{
		Type: "message_delta",
		Delta: messageDeltaBody{
			StopReason:   mapFinishReasonToAnthropic(t.finishReason, t.hasToolUse),
			StopSequence: nil,
		},
		Usage: usage,
	}); deltaFrame != nil {
		frames = append(frames, deltaFrame)
	}

	type messageStopEvent struct {
		Type string `json:"type"`
	}
	if stopFrame := formatSSEFrame("message_stop", messageStopEvent{Type: "message_stop"}); stopFrame != nil {
		frames = append(frames, stopFrame)
	}

	return frames
}

func (t *AnthropicStreamTranslator) resolveToolIndex(tc openai.ToolCallDelta) int32 {
	if tc.Index != nil {
		if *tc.Index >= t.nextAutoToolIdx {
			t.nextAutoToolIdx = *tc.Index + 1
		}
		return *tc.Index
	}
	startsNew := (tc.Id != nil && *tc.Id != "") || (tc.Function != nil && tc.Function.Name != "")
	if startsNew || t.activeKind != anthropicBlockToolUse {
		idx := t.nextAutoToolIdx
		t.nextAutoToolIdx++
		return idx
	}
	return t.activeToolIdx
}

func (t *AnthropicStreamTranslator) ensureBlock(kind anthropicBlockKind, toolIdx int32, toolID, toolName string) [][]byte {
	if t.activeKind == kind && (kind != anthropicBlockToolUse || t.activeToolIdx == toolIdx) {
		return nil
	}

	var frames [][]byte
	if stopFrame := t.closeActiveBlock(); stopFrame != nil {
		frames = append(frames, stopFrame)
	}

	idx := t.nextIndex
	t.nextIndex++
	t.activeKind = kind
	t.activeIndex = idx

	var block AnthropicContentBlock
	switch kind {
	case anthropicBlockThinking:
		t.activeToolIdx = -1
		block = AnthropicContentBlock{Type: "thinking", Thinking: ""}
	case anthropicBlockText:
		t.activeToolIdx = -1
		block = AnthropicContentBlock{Type: "text", Text: ""}
	case anthropicBlockToolUse:
		t.activeToolIdx = toolIdx
		t.hasToolUse = true
		if toolID == "" {
			toolID = generateID("toolu_")
		}
		block = AnthropicContentBlock{
			Type:  "tool_use",
			ID:    toolID,
			Name:  toolName,
			Input: json.RawMessage(`{}`),
		}
	}

	type contentBlockStartEvent struct {
		Type         string                `json:"type"`
		Index        int                   `json:"index"`
		ContentBlock AnthropicContentBlock `json:"content_block"`
	}
	if startFrame := formatSSEFrame("content_block_start", contentBlockStartEvent{
		Type:         "content_block_start",
		Index:        idx,
		ContentBlock: block,
	}); startFrame != nil {
		frames = append(frames, startFrame)
	}

	return frames
}

func (t *AnthropicStreamTranslator) closeActiveBlock() []byte {
	if t.activeKind == anthropicBlockNone {
		return nil
	}
	idx := t.activeIndex
	t.activeKind = anthropicBlockNone
	t.activeIndex = -1
	t.activeToolIdx = -1

	type contentBlockStopEvent struct {
		Type  string `json:"type"`
		Index int    `json:"index"`
	}
	return formatSSEFrame("content_block_stop", contentBlockStopEvent{
		Type:  "content_block_stop",
		Index: idx,
	})
}

func (t *AnthropicStreamTranslator) emitThinkingDelta(thinking string) []byte {
	type thinkingDelta struct {
		Type     string `json:"type"`
		Thinking string `json:"thinking"`
	}
	type deltaEvent struct {
		Type  string        `json:"type"`
		Index int           `json:"index"`
		Delta thinkingDelta `json:"delta"`
	}
	return formatSSEFrame("content_block_delta", deltaEvent{
		Type:  "content_block_delta",
		Index: t.activeIndex,
		Delta: thinkingDelta{Type: "thinking_delta", Thinking: thinking},
	})
}

func (t *AnthropicStreamTranslator) emitTextDelta(text string) []byte {
	type textDelta struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type deltaEvent struct {
		Type  string    `json:"type"`
		Index int       `json:"index"`
		Delta textDelta `json:"delta"`
	}
	return formatSSEFrame("content_block_delta", deltaEvent{
		Type:  "content_block_delta",
		Index: t.activeIndex,
		Delta: textDelta{Type: "text_delta", Text: text},
	})
}

func (t *AnthropicStreamTranslator) emitInputJSONDelta(partialJSON string) []byte {
	type inputJSONDelta struct {
		Type        string `json:"type"`
		PartialJSON string `json:"partial_json"`
	}
	type deltaEvent struct {
		Type  string         `json:"type"`
		Index int            `json:"index"`
		Delta inputJSONDelta `json:"delta"`
	}
	return formatSSEFrame("content_block_delta", deltaEvent{
		Type:  "content_block_delta",
		Index: t.activeIndex,
		Delta: inputJSONDelta{Type: "input_json_delta", PartialJSON: partialJSON},
	})
}

// WriteAnthropicError writes a standard Anthropic JSON error envelope to w.
func WriteAnthropicError(w http.ResponseWriter, statusCode int, errType, message string) {
	if errType == "" {
		errType = defaultAnthropicErrorType(statusCode)
	}
	payload, err := json.Marshal(AnthropicErrorEnvelope{
		Type: "error",
		Error: AnthropicErrorDetail{
			Type:    errType,
			Message: message,
		},
	})
	if err != nil {
		payload = []byte(`{"type":"error","error":{"type":"api_error","message":"internal error"}}`)
		statusCode = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func defaultAnthropicErrorType(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		if statusCode >= http.StatusInternalServerError {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// AnthropicCountTokens validates and converts an Anthropic token-counting
// request and estimates its input token count via EstimateChatTokens.
func AnthropicCountTokens(req *AnthropicCountTokensRequest) (*AnthropicCountTokensResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("anthropic count tokens request is required")
	}
	chatReq, err := AnthropicToOpenAI(&AnthropicMessagesRequest{
		Model:      req.Model,
		Messages:   req.Messages,
		System:     req.System,
		Tools:      req.Tools,
		ToolChoice: req.ToolChoice,
		Thinking:   req.Thinking,
	})
	if err != nil {
		return nil, err
	}
	return &AnthropicCountTokensResponse{
		InputTokens: EstimateChatTokens(chatReq),
	}, nil
}
