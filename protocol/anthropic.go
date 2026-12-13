package protocol

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
)

// AnthropicMessagesRequest represents a native Anthropic POST /v1/messages request.
type AnthropicMessagesRequest struct {
	Model             string                 `json:"model"`
	MaxTokens         int32                  `json:"max_tokens"`
	Messages          []AnthropicMessage     `json:"messages"`
	System            AnthropicSystem        `json:"system,omitzero"`
	Temperature       *float32               `json:"temperature,omitempty"`
	TopP              *float32               `json:"top_p,omitempty"`
	TopK              *int32                 `json:"top_k,omitempty"`
	StopSequences     []string               `json:"stop_sequences,omitempty"`
	Stream            bool                   `json:"stream,omitempty"`
	Tools             []AnthropicTool        `json:"tools,omitempty"`
	ToolChoice        *AnthropicToolChoice   `json:"tool_choice,omitempty"`
	Thinking          *AnthropicThinking     `json:"thinking,omitempty"`
	OutputConfig      *AnthropicOutputConfig `json:"output_config,omitempty"`
	CacheControl      *openai.CacheControl   `json:"cache_control,omitempty"`
	ServiceTier       string                 `json:"service_tier,omitempty"`
	Speed             string                 `json:"speed,omitempty"`
	InferenceGeo      string                 `json:"inference_geo,omitempty"`
	Container         json.RawMessage        `json:"container,omitempty"`
	MCPServers        json.RawMessage        `json:"mcp_servers,omitempty"`
	ContextManagement json.RawMessage        `json:"context_management,omitempty"`
	Compaction        json.RawMessage        `json:"compaction,omitempty"`
	Metadata          map[string]any         `json:"metadata,omitempty"`
}

// AnthropicOutputConfig configures Anthropic output effort and structured output format.
type AnthropicOutputConfig struct {
	Effort string                 `json:"effort,omitempty"`
	Format *AnthropicOutputFormat `json:"format,omitempty"`
}

// AnthropicOutputFormat configures structured output inside Anthropic output_config.
type AnthropicOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema,omitempty"`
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

func trimAnthropicJSONSpace(b []byte) []byte {
	start := 0
	for start < len(b) {
		c := b[start]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		start++
	}
	end := len(b)
	for end > start {
		c := b[end-1]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		end--
	}
	return b[start:end]
}

func unquoteSimpleAnthropicJSONString(b []byte) (string, bool) {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return "", false
	}
	for i := 1; i < len(b)-1; i++ {
		c := b[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
			return "", false
		}
	}
	return string(b[1 : len(b)-1]), true
}

// UnmarshalJSON decodes either a plain JSON string, an array of content blocks,
// or null into AnthropicSystem.
func (s *AnthropicSystem) UnmarshalJSON(data []byte) error {
	trimmed := trimAnthropicJSONSpace(data)
	if len(trimmed) == 0 || (len(trimmed) == 4 && string(trimmed) == "null") {
		s.Text = ""
		s.Blocks = nil
		return nil
	}
	switch trimmed[0] {
	case '"':
		if text, ok := unquoteSimpleAnthropicJSONString(trimmed); ok {
			s.Text = text
			s.Blocks = nil
			return nil
		}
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
	trimmed := trimAnthropicJSONSpace(data)
	if len(trimmed) == 0 || (len(trimmed) == 4 && string(trimmed) == "null") {
		c.Text = ""
		c.Blocks = nil
		c.IsText = false
		return nil
	}
	switch trimmed[0] {
	case '"':
		if text, ok := unquoteSimpleAnthropicJSONString(trimmed); ok {
			c.Text = text
			c.Blocks = nil
			c.IsText = true
			return nil
		}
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

// AnthropicImageSource describes an inline base64, remote URL, plain text,
// Files API, or nested content block source for image or document blocks.
type AnthropicImageSource struct {
	Type      string          `json:"type"`
	MediaType string          `json:"media_type,omitempty"`
	Data      string          `json:"data,omitempty"`
	URL       string          `json:"url,omitempty"`
	Text      string          `json:"text,omitempty"`
	FileID    string          `json:"file_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

// AnthropicContentBlock represents a typed block in Anthropic messages and responses.
type AnthropicContentBlock struct {
	Type         string                `json:"type"`
	Text         string                `json:"text,omitempty"`
	Thinking     string                `json:"thinking,omitempty"`
	Signature    string                `json:"signature,omitempty"`
	Data         string                `json:"data,omitempty"`
	Title        string                `json:"title,omitempty"`
	Context      string                `json:"context,omitempty"`
	Citations    json.RawMessage       `json:"citations,omitempty"`
	Source       *AnthropicImageSource `json:"source,omitempty"`
	ID           string                `json:"id,omitempty"`
	Name         string                `json:"name,omitempty"`
	Input        json.RawMessage       `json:"input,omitempty"`
	ToolUseID    string                `json:"tool_use_id,omitempty"`
	Content      AnthropicContent      `json:"content,omitzero"`
	IsError      bool                  `json:"is_error,omitempty"`
	CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
	RawContent   json.RawMessage       `json:"-"`
}

func isAnthropicServerToolResultType(blockType string) bool {
	return blockType != "tool_result" && strings.HasSuffix(blockType, "_tool_result")
}

// UnmarshalJSON decodes AnthropicContentBlock while allowing server tool result
// blocks (e.g., web_search_tool_result) to carry JSON object error payloads in content.
func (b *AnthropicContentBlock) UnmarshalJSON(data []byte) error {
	var header struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	blockType := strings.ToLower(strings.TrimSpace(header.Type))
	trimmedContent := bytes.TrimSpace(header.Content)
	if isAnthropicServerToolResultType(blockType) && len(trimmedContent) > 0 && trimmedContent[0] == '{' {
		var noContent struct {
			Type         string                `json:"type"`
			Text         string                `json:"text,omitempty"`
			Thinking     string                `json:"thinking,omitempty"`
			Signature    string                `json:"signature,omitempty"`
			Data         string                `json:"data,omitempty"`
			Title        string                `json:"title,omitempty"`
			Context      string                `json:"context,omitempty"`
			Citations    json.RawMessage       `json:"citations,omitempty"`
			Source       *AnthropicImageSource `json:"source,omitempty"`
			ID           string                `json:"id,omitempty"`
			Name         string                `json:"name,omitempty"`
			Input        json.RawMessage       `json:"input,omitempty"`
			ToolUseID    string                `json:"tool_use_id,omitempty"`
			IsError      bool                  `json:"is_error,omitempty"`
			CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
		}
		if err := json.Unmarshal(data, &noContent); err != nil {
			return err
		}
		*b = AnthropicContentBlock{
			Type:         noContent.Type,
			Text:         noContent.Text,
			Thinking:     noContent.Thinking,
			Signature:    noContent.Signature,
			Data:         noContent.Data,
			Title:        noContent.Title,
			Context:      noContent.Context,
			Citations:    noContent.Citations,
			Source:       noContent.Source,
			ID:           noContent.ID,
			Name:         noContent.Name,
			Input:        noContent.Input,
			ToolUseID:    noContent.ToolUseID,
			IsError:      noContent.IsError,
			CacheControl: noContent.CacheControl,
			RawContent:   cloneRawJSON(trimmedContent),
		}
		return nil
	}

	type blockAlias AnthropicContentBlock
	var alias blockAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*b = AnthropicContentBlock(alias)
	return nil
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
			Citations    json.RawMessage      `json:"citations,omitempty"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireTextBlock{
			Type:         "text",
			Text:         b.Text,
			Citations:    b.Citations,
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
	case "redacted_thinking":
		type wireRedactedThinkingBlock struct {
			Type         string               `json:"type"`
			Data         string               `json:"data"`
			CacheControl *openai.CacheControl `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireRedactedThinkingBlock{
			Type:         "redacted_thinking",
			Data:         b.Data,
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
		var contentVal any
		if !b.Content.IsZero() {
			cp := b.Content
			contentVal = &cp
		} else if len(b.RawContent) > 0 {
			contentVal = b.RawContent
		}
		type wireGenericBlock struct {
			Type         string                `json:"type"`
			Text         string                `json:"text,omitempty"`
			Thinking     string                `json:"thinking,omitempty"`
			Signature    string                `json:"signature,omitempty"`
			Data         string                `json:"data,omitempty"`
			Title        string                `json:"title,omitempty"`
			Context      string                `json:"context,omitempty"`
			Citations    json.RawMessage       `json:"citations,omitempty"`
			Source       *AnthropicImageSource `json:"source,omitempty"`
			ID           string                `json:"id,omitempty"`
			Name         string                `json:"name,omitempty"`
			Input        json.RawMessage       `json:"input,omitempty"`
			ToolUseID    string                `json:"tool_use_id,omitempty"`
			Content      any                   `json:"content,omitempty"`
			IsError      bool                  `json:"is_error,omitempty"`
			CacheControl *openai.CacheControl  `json:"cache_control,omitempty"`
		}
		return json.Marshal(wireGenericBlock{
			Type:         b.Type,
			Text:         b.Text,
			Thinking:     b.Thinking,
			Signature:    b.Signature,
			Data:         b.Data,
			Title:        b.Title,
			Context:      b.Context,
			Citations:    b.Citations,
			Source:       b.Source,
			ID:           b.ID,
			Name:         b.Name,
			Input:        b.Input,
			ToolUseID:    b.ToolUseID,
			Content:      contentVal,
			IsError:      b.IsError,
			CacheControl: b.CacheControl,
		})
	}
}

// AnthropicTool declares a custom function tool or built-in/server tool in an
// Anthropic Messages request.
type AnthropicTool struct {
	Type                string               `json:"type,omitempty"`
	Name                string               `json:"name,omitempty"`
	Description         string               `json:"description,omitempty"`
	InputSchema         json.RawMessage      `json:"input_schema,omitempty"`
	Strict              *bool                `json:"strict,omitempty"`
	DeferLoading        *bool                `json:"defer_loading,omitempty"`
	EagerInputStreaming *bool                `json:"eager_input_streaming,omitempty"`
	CacheControl        *openai.CacheControl `json:"cache_control,omitempty"`
	Raw                 json.RawMessage      `json:"-"`
}

func isAnthropicServerToolType(toolType string) bool {
	tt := strings.ToLower(strings.TrimSpace(toolType))
	return tt != "" && tt != "custom"
}

// UnmarshalJSON decodes AnthropicTool while preserving the raw JSON object for
// lossless built-in/server tool passthrough.
func (t *AnthropicTool) UnmarshalJSON(data []byte) error {
	type toolAlias AnthropicTool
	var alias toolAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*t = AnthropicTool(alias)
	t.Raw = cloneRawJSON(data)
	return nil
}

// MarshalJSON serializes AnthropicTool, preserving the raw JSON for server tools
// when available.
func (t AnthropicTool) MarshalJSON() ([]byte, error) {
	if isAnthropicServerToolType(t.Type) && len(t.Raw) > 0 && json.Valid(t.Raw) {
		return t.Raw, nil
	}
	type toolAlias AnthropicTool
	return json.Marshal(toolAlias(t))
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
	Display      string `json:"display,omitempty"`
}

// AnthropicCacheCreation reports ephemeral prompt cache creation token breakdowns by TTL.
type AnthropicCacheCreation struct {
	Ephemeral5mInputTokens int32 `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens int32 `json:"ephemeral_1h_input_tokens,omitempty"`
}

// AnthropicUsage reports input, output, and prompt-cache token counts.
type AnthropicUsage struct {
	InputTokens              int32                   `json:"input_tokens"`
	OutputTokens             int32                   `json:"output_tokens"`
	CacheCreationInputTokens int32                   `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int32                   `json:"cache_read_input_tokens,omitempty"`
	CacheCreation            *AnthropicCacheCreation `json:"cache_creation,omitempty"`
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
	Model             string                 `json:"model"`
	Messages          []AnthropicMessage     `json:"messages"`
	System            AnthropicSystem        `json:"system,omitzero"`
	Tools             []AnthropicTool        `json:"tools,omitempty"`
	ToolChoice        *AnthropicToolChoice   `json:"tool_choice,omitempty"`
	Thinking          *AnthropicThinking     `json:"thinking,omitempty"`
	OutputConfig      *AnthropicOutputConfig `json:"output_config,omitempty"`
	CacheControl      *openai.CacheControl   `json:"cache_control,omitempty"`
	ServiceTier       string                 `json:"service_tier,omitempty"`
	Speed             string                 `json:"speed,omitempty"`
	InferenceGeo      string                 `json:"inference_geo,omitempty"`
	Container         json.RawMessage        `json:"container,omitempty"`
	MCPServers        json.RawMessage        `json:"mcp_servers,omitempty"`
	ContextManagement json.RawMessage        `json:"context_management,omitempty"`
	Compaction        json.RawMessage        `json:"compaction,omitempty"`
}

// AnthropicCountTokensResponse represents POST /v1/messages/count_tokens output.
type AnthropicCountTokensResponse struct {
	InputTokens int `json:"input_tokens"`
}

// AnthropicErrorEnvelope is the standard Anthropic JSON error payload.
type AnthropicErrorEnvelope struct {
	Type      string               `json:"type"`
	Error     AnthropicErrorDetail `json:"error"`
	RequestID string               `json:"request_id,omitempty"`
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
		Model:        model,
		Messages:     messages,
		Temperature:  cloneFloat32Ptr(req.Temperature),
		TopP:         cloneFloat32Ptr(req.TopP),
		CacheControl: cloneCacheControl(req.CacheControl),
	}

	if req.TopK != nil {
		if *req.TopK < 0 {
			return nil, fmt.Errorf("top_k must be non-negative")
		}
		tk := float32(*req.TopK)
		out.TopK = &tk
	}

	if st := strings.TrimSpace(req.ServiceTier); st != "" {
		out.ServiceTier = &st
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
			converted, err := translateAnthropicTool(t, i)
			if err != nil {
				return nil, err
			}
			tools = append(tools, converted)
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
			Display:      strings.TrimSpace(req.Thinking.Display),
		}
	}

	if req.OutputConfig != nil {
		if err := applyAnthropicOutputConfig(out, req.OutputConfig); err != nil {
			return nil, err
		}
	}

	applyAnthropicRequestExtras(out, req)

	if len(req.Metadata) > 0 {
		if userID, ok := req.Metadata["user_id"].(string); ok && strings.TrimSpace(userID) != "" {
			u := userID
			out.User = &u
		}
		out.Metadata = mapToOrderedMap(req.Metadata)
	}

	return out, nil
}

func ensureAnthropicExtra(out *openai.ChatCompletionRequest) *openai.AnthropicRequestExtras {
	if out.AnthropicExtra == nil {
		out.AnthropicExtra = &openai.AnthropicRequestExtras{}
	}
	return out.AnthropicExtra
}

func applyAnthropicOutputConfig(out *openai.ChatCompletionRequest, cfg *AnthropicOutputConfig) error {
	if effort := strings.ToLower(strings.TrimSpace(cfg.Effort)); effort != "" {
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
			e := effort
			out.ReasoningEffort = &e
			ensureAnthropicExtra(out).Effort = effort
		default:
			return fmt.Errorf("unsupported output_config effort %q", cfg.Effort)
		}
	}

	if cfg.Format != nil {
		fmtType := strings.ToLower(strings.TrimSpace(cfg.Format.Type))
		switch fmtType {
		case "json_schema":
			trimmed := bytes.TrimSpace(cfg.Format.Schema)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				return fmt.Errorf("output_config.format json_schema requires schema")
			}
			schema, err := unmarshalOrderedMap(trimmed)
			if err != nil {
				return fmt.Errorf("output_config.format has invalid schema: %w", err)
			}
			out.ResponseFormat = &openai.ResponseFormat{
				Type: "json_schema",
				JsonSchema: &openai.JsonSchema{
					Name:   "output_schema",
					Schema: schema,
				},
			}
		default:
			return fmt.Errorf("unsupported output_config format type %q", cfg.Format.Type)
		}
	}

	if rawCfg, err := json.Marshal(cfg); err == nil {
		ensureAnthropicExtra(out).OutputConfig = rawCfg
	}
	return nil
}

func applyAnthropicRequestExtras(out *openai.ChatCompletionRequest, req *AnthropicMessagesRequest) {
	if speed := strings.TrimSpace(req.Speed); speed != "" {
		ensureAnthropicExtra(out).Speed = speed
	}
	if geo := strings.TrimSpace(req.InferenceGeo); geo != "" {
		ensureAnthropicExtra(out).InferenceGeo = geo
	}
	if isNonEmptyJSON(req.Container) {
		ensureAnthropicExtra(out).Container = cloneRawJSON(req.Container)
	}
	if isNonEmptyJSON(req.MCPServers) {
		ensureAnthropicExtra(out).MCPServers = cloneRawJSON(req.MCPServers)
	}
	if isNonEmptyJSON(req.ContextManagement) {
		ensureAnthropicExtra(out).ContextManagement = cloneRawJSON(req.ContextManagement)
	}
	if isNonEmptyJSON(req.Compaction) {
		extra := ensureAnthropicExtra(out)
		if extra.RawExtra == nil {
			extra.RawExtra = make(map[string]json.RawMessage)
		}
		extra.RawExtra["compaction"] = cloneRawJSON(req.Compaction)
	}
}

func translateAnthropicTool(t AnthropicTool, idx int) (openai.Tool, error) {
	toolType := strings.TrimSpace(t.Type)
	if isAnthropicServerToolType(toolType) {
		raw := cloneRawJSON(t.Raw)
		if len(raw) == 0 {
			type alias AnthropicTool
			if marshaled, err := json.Marshal(alias(t)); err == nil {
				raw = marshaled
			}
		}
		return openai.Tool{
			Type:         toolType,
			CacheControl: cloneCacheControl(t.CacheControl),
			RawAnthropic: raw,
		}, nil
	}

	name := strings.TrimSpace(t.Name)
	if name == "" {
		return openai.Tool{}, fmt.Errorf("tool[%d] name is required", idx)
	}
	fn := openai.FunctionTool{
		Name:   name,
		Strict: cloneBoolPtr(t.Strict),
	}
	if t.Description != "" {
		desc := t.Description
		fn.Description = &desc
	}
	if len(bytes.TrimSpace(t.InputSchema)) > 0 {
		params, err := unmarshalOrderedMap(t.InputSchema)
		if err != nil {
			return openai.Tool{}, fmt.Errorf("tool %q has invalid input_schema: %w", name, err)
		}
		fn.Parameters = params
	}
	var rawAnthropic json.RawMessage
	if t.DeferLoading != nil || t.EagerInputStreaming != nil {
		rawAnthropic = cloneRawJSON(t.Raw)
		if len(rawAnthropic) == 0 {
			type alias AnthropicTool
			if marshaled, err := json.Marshal(alias(t)); err == nil {
				rawAnthropic = marshaled
			}
		}
	}
	return openai.Tool{
		Type:         "function",
		Function:     fn,
		CacheControl: cloneCacheControl(t.CacheControl),
		RawAnthropic: rawAnthropic,
	}, nil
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
	hasServerBlock := false

	for i, block := range blocks {
		blockType := strings.ToLower(strings.TrimSpace(block.Type))
		switch {
		case blockType == "tool_result":
			toolUseID := strings.TrimSpace(block.ToolUseID)
			if toolUseID == "" {
				return nil, fmt.Errorf("messages[%d].content[%d] tool_result requires tool_use_id", msgIdx, i)
			}
			content, err := buildToolResultMessageContent(block.Content, msgIdx, i)
			if err != nil {
				return nil, err
			}
			idCopy := toolUseID
			toolMsg := openai.Message{
				Role:         "tool",
				ToolCallId:   &idCopy,
				Content:      content,
				CacheControl: cloneCacheControl(block.CacheControl),
			}
			if block.IsError {
				isErr := true
				toolMsg.IsError = &isErr
			}
			toolMsgs = append(toolMsgs, toolMsg)

		case blockType == "text":
			userParts = append(userParts, newTextPart(block.Text, block.CacheControl))

		case blockType == "image":
			imgURL, err := resolveAnthropicImageSource(block.Source)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content[%d] invalid image: %w", msgIdx, i, err)
			}
			userParts = append(userParts, newImagePart(imgURL, "", block.CacheControl))

		case blockType == "document":
			docPart, err := translateAnthropicDocumentBlock(block)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content[%d] invalid document: %w", msgIdx, i, err)
			}
			userParts = append(userParts, docPart)

		case blockType == "server_tool_use" || blockType == "mcp_tool_use" || blockType == "container_upload" || isAnthropicServerToolResultType(blockType):
			hasServerBlock = true

		default:
			return nil, fmt.Errorf("messages[%d].content[%d] has unsupported user block type %q", msgIdx, i, block.Type)
		}
	}

	// Emit OpenAI role:"tool" messages before any trailing user text/image/document
	// content so every tool_call_id immediately follows the preceding assistant tool_calls.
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
	} else if len(out) == 0 && hasServerBlock {
		empty := ""
		out = append(out, openai.Message{
			Role:    "user",
			Content: &openai.MessageContent{String: &empty},
		})
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("messages[%d] produced no content", msgIdx)
	}
	return out, nil
}

func buildToolResultMessageContent(content AnthropicContent, msgIdx, blockIdx int) (*openai.MessageContent, error) {
	if len(content.Blocks) == 0 {
		text := content.Text
		return &openai.MessageContent{String: &text}, nil
	}

	var parts []openai.Part
	var textOnly []string
	isMultimodalOrCached := false

	for j, inner := range content.Blocks {
		if inner.CacheControl != nil {
			isMultimodalOrCached = true
		}
		switch strings.ToLower(strings.TrimSpace(inner.Type)) {
		case "", "text":
			textOnly = append(textOnly, inner.Text)
			parts = append(parts, newTextPart(inner.Text, inner.CacheControl))
		case "image":
			imgURL, err := resolveAnthropicImageSource(inner.Source)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content[%d].content[%d] invalid image: %w", msgIdx, blockIdx, j, err)
			}
			isMultimodalOrCached = true
			parts = append(parts, newImagePart(imgURL, "", inner.CacheControl))
		case "document":
			docPart, err := translateAnthropicDocumentBlock(inner)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content[%d].content[%d] invalid document: %w", msgIdx, blockIdx, j, err)
			}
			isMultimodalOrCached = true
			parts = append(parts, docPart)
		default:
			return nil, fmt.Errorf("messages[%d].content[%d].content[%d] unsupported tool_result block type %q", msgIdx, blockIdx, j, inner.Type)
		}
	}

	if !isMultimodalOrCached {
		joined := strings.Join(textOnly, "\n")
		return &openai.MessageContent{String: &joined}, nil
	}
	return &openai.MessageContent{Parts: parts}, nil
}

func translateAnthropicDocumentBlock(block AnthropicContentBlock) (openai.Part, error) {
	src := block.Source
	if src == nil {
		return openai.Part{}, fmt.Errorf("document source is required")
	}

	srcType := strings.ToLower(strings.TrimSpace(src.Type))
	doc := &openai.DocumentPart{
		SourceType: srcType,
		MediaType:  strings.TrimSpace(src.MediaType),
		Title:      block.Title,
		Context:    block.Context,
	}

	switch srcType {
	case "base64":
		data := strings.TrimSpace(src.Data)
		if doc.MediaType == "" {
			return openai.Part{}, fmt.Errorf("base64 document requires media_type")
		}
		if data == "" {
			return openai.Part{}, fmt.Errorf("base64 document requires data")
		}
		doc.Data = data

	case "url":
		u := strings.TrimSpace(src.URL)
		if u == "" {
			return openai.Part{}, fmt.Errorf("url document requires url")
		}
		doc.URL = u

	case "text":
		textVal := src.Text
		if textVal == "" {
			textVal = src.Data
		}
		if textVal == "" {
			return openai.Part{}, fmt.Errorf("text document requires text or data")
		}
		if doc.MediaType == "" {
			doc.MediaType = "text/plain"
		}
		doc.Text = textVal
		if src.Data != "" {
			doc.Data = src.Data
		}

	case "file":
		fileID := strings.TrimSpace(src.FileID)
		if fileID == "" {
			return openai.Part{}, fmt.Errorf("file document requires file_id")
		}
		doc.FileID = fileID

	case "content":
		trimmed := bytes.TrimSpace(src.Content)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return openai.Part{}, fmt.Errorf("content document requires content")
		}
		var nested AnthropicContent
		if err := json.Unmarshal(trimmed, &nested); err != nil {
			return openai.Part{}, fmt.Errorf("invalid content document payload: %w", err)
		}
		doc.Text = nested.PlainText()
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmed); err == nil {
			doc.Data = compacted.String()
		}

	default:
		return openai.Part{}, fmt.Errorf("unsupported document source type %q", src.Type)
	}

	if isNonEmptyJSON(block.Citations) {
		var cit struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.Unmarshal(block.Citations, &cit); err == nil && cit.Enabled != nil {
			doc.CitationsEnabled = cloneBoolPtr(cit.Enabled)
		}
	}

	return openai.Part{
		Type:         "document",
		Document:     doc,
		CacheControl: cloneCacheControl(block.CacheControl),
	}, nil
}

func translateAnthropicAssistantBlocks(blocks []AnthropicContentBlock, msgIdx int) ([]openai.Message, error) {
	var thinkingParts []string
	var thinkingBlocks []openai.ThinkingBlock
	var textParts []openai.Part
	var toolCalls []openai.ToolCall
	hasServerBlock := false

	for i, block := range blocks {
		blockType := strings.ToLower(strings.TrimSpace(block.Type))
		switch {
		case blockType == "thinking":
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type:      "thinking",
				Thinking:  block.Thinking,
				Signature: block.Signature,
			})
			if block.Thinking != "" {
				thinkingParts = append(thinkingParts, block.Thinking)
			}

		case blockType == "redacted_thinking":
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type: "redacted_thinking",
				Data: block.Data,
			})

		case blockType == "text":
			textParts = append(textParts, newTextPart(block.Text, block.CacheControl))

		case blockType == "tool_use":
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

		case blockType == "server_tool_use" || blockType == "mcp_tool_use" || blockType == "container_upload" || isAnthropicServerToolResultType(blockType):
			hasServerBlock = true

		default:
			return nil, fmt.Errorf("messages[%d].content[%d] has unsupported assistant block type %q", msgIdx, i, block.Type)
		}
	}

	msg := openai.Message{
		Role:           "assistant",
		ToolCalls:      toolCalls,
		ThinkingBlocks: thinkingBlocks,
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
	} else if len(msg.ToolCalls) == 0 && msg.ReasoningContent == nil && len(msg.ThinkingBlocks) == 0 && hasServerBlock {
		empty := ""
		msg.Content = &openai.MessageContent{String: &empty}
	}

	if msg.Content == nil && len(msg.ToolCalls) == 0 && msg.ReasoningContent == nil && len(msg.ThinkingBlocks) == 0 {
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
	rawStopReason := ""
	var stopSequence *string
	hasToolUse := false

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		finishReason = choice.FinishReason
		rawStopReason = choice.RawStopReason
		stopSequence = cloneStringPtr(choice.StopSequence)
		msg := choice.Message

		if len(msg.ThinkingBlocks) > 0 {
			for _, tb := range msg.ThinkingBlocks {
				if strings.EqualFold(strings.TrimSpace(tb.Type), "redacted_thinking") {
					content = append(content, AnthropicContentBlock{
						Type: "redacted_thinking",
						Data: tb.Data,
					})
				} else {
					content = append(content, AnthropicContentBlock{
						Type:      "thinking",
						Thinking:  tb.Thinking,
						Signature: tb.Signature,
					})
				}
			}
		} else if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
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

	usage := buildAnthropicUsage(&resp.Usage)

	return &AnthropicMessagesResponse{
		ID:           normalizeAnthropicMessageID(resp.Id),
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      content,
		StopReason:   resolveAnthropicStopReason(rawStopReason, finishReason, hasToolUse),
		StopSequence: stopSequence,
		Usage:        usage,
	}
}

func buildAnthropicUsage(u *openai.Usage) AnthropicUsage {
	if u == nil {
		return AnthropicUsage{}
	}
	var cachedRead, cacheCreation, cache5m, cache1h int32
	if u.PromptTokensDetails != nil {
		if u.PromptTokensDetails.CachedTokens > 0 {
			cachedRead = u.PromptTokensDetails.CachedTokens
		}
		if u.PromptTokensDetails.CacheCreationTokens > 0 {
			cacheCreation = u.PromptTokensDetails.CacheCreationTokens
		}
		if u.PromptTokensDetails.CacheCreation5mTokens > 0 {
			cache5m = u.PromptTokensDetails.CacheCreation5mTokens
		}
		if u.PromptTokensDetails.CacheCreation1hTokens > 0 {
			cache1h = u.PromptTokensDetails.CacheCreation1hTokens
		}
		if cacheCreation == 0 && (cache5m > 0 || cache1h > 0) {
			cacheCreation = cache5m + cache1h
		}
	}
	uncached := u.PromptTokens - cachedRead - cacheCreation
	if uncached < 0 {
		uncached = 0
	}
	usage := AnthropicUsage{
		InputTokens:              uncached,
		OutputTokens:             u.CompletionTokens,
		CacheCreationInputTokens: cacheCreation,
		CacheReadInputTokens:     cachedRead,
	}
	if cache5m > 0 || cache1h > 0 {
		usage.CacheCreation = &AnthropicCacheCreation{
			Ephemeral5mInputTokens: cache5m,
			Ephemeral1hInputTokens: cache1h,
		}
	}
	return usage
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

func resolveAnthropicStopReason(rawStopReason, finishReason string, hasToolUse bool) string {
	if raw := strings.TrimSpace(rawStopReason); raw != "" {
		return raw
	}
	return mapFinishReasonToAnthropic(finishReason, hasToolUse)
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
	case "pause_turn":
		return "pause_turn"
	case "model_context_window_exceeded":
		return "model_context_window_exceeded"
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
	messageID             string
	explicitID            bool
	model                 string
	inputTokens           int32
	promptTokens          int32
	outputTokens          int32
	cacheReadTokens       int32
	cacheCreationTokens   int32
	cacheCreation5mTokens int32
	cacheCreation1hTokens int32
	usageSeen             bool

	started             bool
	finished            bool
	activeKind          anthropicBlockKind
	activeIndex         int
	nextIndex           int
	activeToolIdx       int32
	nextAutoToolIdx     int32
	hasToolUse          bool
	finishReason        string
	rawStopReason       string
	stopSequence        *string
	emittedQuarterUnits int64
}

// NewAnthropicStreamTranslator creates a stateful SSE translator for a single
// Anthropic Messages stream.
func NewAnthropicStreamTranslator(messageID, model string, inputTokens int32) *AnthropicStreamTranslator {
	id := strings.TrimSpace(messageID)
	explicitID := id != ""
	if id == "" {
		id = generateID("msg_")
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	return &AnthropicStreamTranslator{
		messageID:     id,
		explicitID:    explicitID,
		model:         model,
		inputTokens:   inputTokens,
		activeKind:    anthropicBlockNone,
		activeIndex:   -1,
		activeToolIdx: -1,
	}
}

// SetInitialMessage updates the message ID and initial usage metadata before
// message_start has been emitted. Once StartFrames has been called it is a no-op.
func (t *AnthropicStreamTranslator) SetInitialMessage(id string, usage *openai.Usage) {
	if t.started {
		return
	}
	if trimmed := strings.TrimSpace(id); trimmed != "" {
		t.messageID = normalizeAnthropicMessageID(trimmed)
		t.explicitID = true
	}
	if usage != nil {
		t.recordUsage(usage)
	}
}

func (t *AnthropicStreamTranslator) recordUsage(u *openai.Usage) {
	if u == nil {
		return
	}
	t.usageSeen = true
	if u.PromptTokens > 0 {
		t.promptTokens = u.PromptTokens
	}
	if u.CompletionTokens > 0 {
		t.outputTokens = u.CompletionTokens
	}
	if u.PromptTokensDetails != nil {
		if u.PromptTokensDetails.CachedTokens > 0 {
			t.cacheReadTokens = u.PromptTokensDetails.CachedTokens
		}
		if u.PromptTokensDetails.CacheCreationTokens > 0 {
			t.cacheCreationTokens = u.PromptTokensDetails.CacheCreationTokens
		}
		if u.PromptTokensDetails.CacheCreation5mTokens > 0 {
			t.cacheCreation5mTokens = u.PromptTokensDetails.CacheCreation5mTokens
		}
		if u.PromptTokensDetails.CacheCreation1hTokens > 0 {
			t.cacheCreation1hTokens = u.PromptTokensDetails.CacheCreation1hTokens
		}
		if t.cacheCreationTokens == 0 && (t.cacheCreation5mTokens > 0 || t.cacheCreation1hTokens > 0) {
			t.cacheCreationTokens = t.cacheCreation5mTokens + t.cacheCreation1hTokens
		}
	}
}

func (t *AnthropicStreamTranslator) uncachedInputTokens() int32 {
	if !t.usageSeen {
		return t.inputTokens
	}
	base := t.promptTokens
	if base == 0 {
		base = t.inputTokens
	}
	uncached := base - t.cacheReadTokens - t.cacheCreationTokens
	if uncached < 0 {
		return 0
	}
	return uncached
}

func (t *AnthropicStreamTranslator) cacheCreationBreakdown() *AnthropicCacheCreation {
	if t.cacheCreation5mTokens > 0 || t.cacheCreation1hTokens > 0 {
		return &AnthropicCacheCreation{
			Ephemeral5mInputTokens: t.cacheCreation5mTokens,
			Ephemeral1hInputTokens: t.cacheCreation1hTokens,
		}
	}
	return nil
}

// AppendStartFrames appends the initial Anthropic message_start SSE frame
// directly onto dst without intermediate JSON marshal or slice allocations.
// It is idempotent if called more than once.
func (t *AnthropicStreamTranslator) AppendStartFrames(dst []byte) []byte {
	if t.started {
		return dst
	}
	t.started = true

	dst = append(dst, `event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":`...)
	dst = appendJSONString(dst, t.messageID)
	dst = append(dst, `,"type":"message","role":"assistant","model":`...)
	dst = appendJSONString(dst, t.model)
	dst = append(dst, `,"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":`...)
	dst = strconv.AppendInt(dst, int64(t.uncachedInputTokens()), 10)
	dst = append(dst, `,"output_tokens":0`...)
	if t.cacheCreationTokens != 0 {
		dst = append(dst, `,"cache_creation_input_tokens":`...)
		dst = strconv.AppendInt(dst, int64(t.cacheCreationTokens), 10)
	}
	if t.cacheReadTokens != 0 {
		dst = append(dst, `,"cache_read_input_tokens":`...)
		dst = strconv.AppendInt(dst, int64(t.cacheReadTokens), 10)
	}
	if t.cacheCreation5mTokens > 0 || t.cacheCreation1hTokens > 0 {
		dst = append(dst, `,"cache_creation":{`...)
		needComma := false
		if t.cacheCreation5mTokens != 0 {
			dst = append(dst, `"ephemeral_5m_input_tokens":`...)
			dst = strconv.AppendInt(dst, int64(t.cacheCreation5mTokens), 10)
			needComma = true
		}
		if t.cacheCreation1hTokens != 0 {
			if needComma {
				dst = append(dst, ',')
			}
			dst = append(dst, `"ephemeral_1h_input_tokens":`...)
			dst = strconv.AppendInt(dst, int64(t.cacheCreation1hTokens), 10)
		}
		dst = append(dst, '}')
	}
	dst = append(dst, "}}}\n\n"...)
	return dst
}

// StartFrames emits the initial Anthropic message_start SSE frame. It is
// idempotent if called more than once.
func (t *AnthropicStreamTranslator) StartFrames() [][]byte {
	if t.started {
		return nil
	}
	frame := t.AppendStartFrames(make([]byte, 0, 256))
	if len(frame) == 0 {
		return nil
	}
	return [][]byte{frame}
}

// AppendChunkFrames appends the Anthropic SSE frame bytes for chunk directly
// onto dst, avoiding intermediate per-chunk slice and frame allocations on the
// hot streaming text-delta path.
func (t *AnthropicStreamTranslator) AppendChunkFrames(dst []byte, chunk *openai.ChatCompletionStreamResponse) []byte {
	if chunk == nil || t.finished {
		return dst
	}

	if !t.started && !t.explicitID && strings.TrimSpace(chunk.Id) != "" {
		t.messageID = normalizeAnthropicMessageID(chunk.Id)
	}

	if chunk.Usage != nil {
		t.recordUsage(chunk.Usage)
	}

	if len(chunk.Choices) == 0 {
		return dst
	}

	choice := chunk.Choices[0]
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		t.finishReason = *choice.FinishReason
	}
	if strings.TrimSpace(choice.RawStopReason) != "" {
		t.rawStopReason = strings.TrimSpace(choice.RawStopReason)
	}
	if choice.StopSequence != nil {
		t.stopSequence = cloneStringPtr(choice.StopSequence)
	}

	delta := choice.Delta

	// Zero-allocation fast path for the common streaming text chunk (including opening the first text block).
	if delta.Content != nil && *delta.Content != "" &&
		(delta.ReasoningContent == nil || *delta.ReasoningContent == "") &&
		(delta.ThoughtSignature == nil || *delta.ThoughtSignature == "") &&
		(delta.RedactedThinkingData == nil || *delta.RedactedThinkingData == "") &&
		(delta.Refusal == nil || *delta.Refusal == "") &&
		len(delta.ToolCalls) == 0 && delta.FunctionCall == nil {
		if t.activeKind != anthropicBlockText {
			dst = t.appendEnsureBlock(dst, anthropicBlockText, -1, "", "")
		}
		if !t.usageSeen {
			t.emittedQuarterUnits += AccumulateTextTokenUnits(*delta.Content)
		}
		return t.appendTextDelta(dst, *delta.Content)
	}

	// Zero-allocation fast path for pure finish/usage chunk with empty delta.
	if (delta.Content == nil || *delta.Content == "") &&
		(delta.ReasoningContent == nil || *delta.ReasoningContent == "") &&
		(delta.ThoughtSignature == nil || *delta.ThoughtSignature == "") &&
		(delta.RedactedThinkingData == nil || *delta.RedactedThinkingData == "") &&
		(delta.Refusal == nil || *delta.Refusal == "") &&
		len(delta.ToolCalls) == 0 && delta.FunctionCall == nil {
		return dst
	}

	for _, f := range t.translateDeltaLocked(delta) {
		dst = append(dst, f...)
	}
	return dst
}

// TranslateChunk converts one OpenAI stream chunk into zero or more Anthropic
// SSE frames, maintaining strict content_block_start/delta/stop ordering across
// thinking, redacted_thinking, text, and tool_use transitions.
func (t *AnthropicStreamTranslator) TranslateChunk(chunk *openai.ChatCompletionStreamResponse) [][]byte {
	if chunk == nil || t.finished {
		return nil
	}

	if !t.started && !t.explicitID && strings.TrimSpace(chunk.Id) != "" {
		t.messageID = normalizeAnthropicMessageID(chunk.Id)
	}

	if chunk.Usage != nil {
		t.recordUsage(chunk.Usage)
	}

	if len(chunk.Choices) == 0 {
		return nil
	}

	choice := chunk.Choices[0]
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		t.finishReason = *choice.FinishReason
	}
	if strings.TrimSpace(choice.RawStopReason) != "" {
		t.rawStopReason = strings.TrimSpace(choice.RawStopReason)
	}
	if choice.StopSequence != nil {
		t.stopSequence = cloneStringPtr(choice.StopSequence)
	}

	delta := choice.Delta

	// Fast path for the common streaming text chunk when a text block is already open.
	if t.activeKind == anthropicBlockText &&
		delta.Content != nil && *delta.Content != "" &&
		(delta.ReasoningContent == nil || *delta.ReasoningContent == "") &&
		(delta.ThoughtSignature == nil || *delta.ThoughtSignature == "") &&
		(delta.RedactedThinkingData == nil || *delta.RedactedThinkingData == "") &&
		(delta.Refusal == nil || *delta.Refusal == "") &&
		len(delta.ToolCalls) == 0 && delta.FunctionCall == nil {
		if !t.usageSeen {
			t.emittedQuarterUnits += AccumulateTextTokenUnits(*delta.Content)
		}
		return [][]byte{t.emitTextDelta(*delta.Content)}
	}

	return t.translateDeltaLocked(delta)
}

func (t *AnthropicStreamTranslator) translateDeltaLocked(delta openai.MessageDelta) [][]byte {
	var frames [][]byte

	if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
		frames = append(frames, t.ensureBlock(anthropicBlockThinking, -1, "", "")...)
		frames = append(frames, t.emitThinkingDelta(*delta.ReasoningContent))
		if !t.usageSeen {
			t.emittedQuarterUnits += AccumulateTextTokenUnits(*delta.ReasoningContent)
		}
	}

	if delta.ThoughtSignature != nil && *delta.ThoughtSignature != "" {
		if t.activeKind == anthropicBlockThinking {
			frames = append(frames, t.emitSignatureDelta(*delta.ThoughtSignature))
		} else if (delta.Content == nil || *delta.Content == "") && len(delta.ToolCalls) == 0 && delta.FunctionCall == nil {
			frames = append(frames, t.ensureBlock(anthropicBlockThinking, -1, "", "")...)
			frames = append(frames, t.emitSignatureDelta(*delta.ThoughtSignature))
		}
	}

	if delta.RedactedThinkingData != nil && *delta.RedactedThinkingData != "" {
		frames = append(frames, t.emitRedactedThinkingBlock(*delta.RedactedThinkingData)...)
	}

	if delta.Content != nil && *delta.Content != "" {
		frames = append(frames, t.ensureBlock(anthropicBlockText, -1, "", "")...)
		frames = append(frames, t.emitTextDelta(*delta.Content))
		if !t.usageSeen {
			t.emittedQuarterUnits += AccumulateTextTokenUnits(*delta.Content)
		}
	}

	if delta.Refusal != nil && *delta.Refusal != "" {
		frames = append(frames, t.ensureBlock(anthropicBlockText, -1, "", "")...)
		frames = append(frames, t.emitTextDelta(*delta.Refusal))
		if !t.usageSeen {
			t.emittedQuarterUnits += AccumulateTextTokenUnits(*delta.Refusal)
		}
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
			if !t.usageSeen {
				t.emittedQuarterUnits += AccumulateTextTokenUnits(toolArgs)
			}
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
			if !t.usageSeen {
				t.emittedQuarterUnits += AccumulateTextTokenUnits(delta.FunctionCall.Arguments)
			}
		}
	}

	return frames
}

// AppendFinishFrames closes any open content block and appends message_delta
// and message_stop SSE frames directly onto dst without intermediate allocations.
// Calling AppendFinishFrames multiple times is a safe no-op.
func (t *AnthropicStreamTranslator) AppendFinishFrames(dst []byte) []byte {
	if t.finished {
		return dst
	}
	t.finished = true

	dst = t.appendCloseActiveBlock(dst)

	outTokens := t.outputTokens
	if !t.usageSeen && outTokens == 0 && t.emittedQuarterUnits > 0 {
		outTokens = clampInt32(TokensFromQuarterUnits(t.emittedQuarterUnits))
	}

	dst = append(dst, `event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":`...)
	dst = appendJSONString(dst, resolveAnthropicStopReason(t.rawStopReason, t.finishReason, t.hasToolUse))
	dst = append(dst, `,"stop_sequence":`...)
	if t.stopSequence != nil {
		dst = appendJSONString(dst, *t.stopSequence)
	} else {
		dst = append(dst, "null"...)
	}
	dst = append(dst, `},"usage":{"output_tokens":`...)
	dst = strconv.AppendInt(dst, int64(outTokens), 10)
	if t.usageSeen {
		if uncached := t.uncachedInputTokens(); uncached > 0 {
			dst = append(dst, `,"input_tokens":`...)
			dst = strconv.AppendInt(dst, int64(uncached), 10)
		}
	}
	if t.cacheCreationTokens != 0 {
		dst = append(dst, `,"cache_creation_input_tokens":`...)
		dst = strconv.AppendInt(dst, int64(t.cacheCreationTokens), 10)
	}
	if t.cacheReadTokens != 0 {
		dst = append(dst, `,"cache_read_input_tokens":`...)
		dst = strconv.AppendInt(dst, int64(t.cacheReadTokens), 10)
	}
	if t.cacheCreation5mTokens > 0 || t.cacheCreation1hTokens > 0 {
		dst = append(dst, `,"cache_creation":{`...)
		needComma := false
		if t.cacheCreation5mTokens != 0 {
			dst = append(dst, `"ephemeral_5m_input_tokens":`...)
			dst = strconv.AppendInt(dst, int64(t.cacheCreation5mTokens), 10)
			needComma = true
		}
		if t.cacheCreation1hTokens != 0 {
			if needComma {
				dst = append(dst, ',')
			}
			dst = append(dst, `"ephemeral_1h_input_tokens":`...)
			dst = strconv.AppendInt(dst, int64(t.cacheCreation1hTokens), 10)
		}
		dst = append(dst, '}')
	}
	dst = append(dst, "}}\n\n"...)
	dst = append(dst, anthropicMessageStopFrame...)
	return dst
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
	if !t.usageSeen && outTokens == 0 && t.emittedQuarterUnits > 0 {
		outTokens = clampInt32(TokensFromQuarterUnits(t.emittedQuarterUnits))
	}

	type messageDeltaBody struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
	}
	type messageDeltaUsage struct {
		OutputTokens             int32                   `json:"output_tokens"`
		InputTokens              int32                   `json:"input_tokens,omitempty"`
		CacheCreationInputTokens int32                   `json:"cache_creation_input_tokens,omitempty"`
		CacheReadInputTokens     int32                   `json:"cache_read_input_tokens,omitempty"`
		CacheCreation            *AnthropicCacheCreation `json:"cache_creation,omitempty"`
	}
	type messageDeltaEvent struct {
		Type  string            `json:"type"`
		Delta messageDeltaBody  `json:"delta"`
		Usage messageDeltaUsage `json:"usage"`
	}

	usage := messageDeltaUsage{
		OutputTokens:             outTokens,
		CacheCreationInputTokens: t.cacheCreationTokens,
		CacheReadInputTokens:     t.cacheReadTokens,
		CacheCreation:            t.cacheCreationBreakdown(),
	}
	if t.usageSeen {
		if uncached := t.uncachedInputTokens(); uncached > 0 {
			usage.InputTokens = uncached
		}
	}

	if deltaFrame := formatSSEFrame("message_delta", messageDeltaEvent{
		Type: "message_delta",
		Delta: messageDeltaBody{
			StopReason:   resolveAnthropicStopReason(t.rawStopReason, t.finishReason, t.hasToolUse),
			StopSequence: cloneStringPtr(t.stopSequence),
		},
		Usage: usage,
	}); deltaFrame != nil {
		frames = append(frames, deltaFrame)
	}

	frames = append(frames, anthropicMessageStopFrame)

	return frames
}

var anthropicMessageStopFrame = []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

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

func (t *AnthropicStreamTranslator) appendCloseActiveBlock(dst []byte) []byte {
	if t.activeKind == anthropicBlockNone {
		return dst
	}
	idx := t.activeIndex
	t.activeKind = anthropicBlockNone
	t.activeIndex = -1
	t.activeToolIdx = -1

	dst = append(dst, `event: content_block_stop`+"\n"+`data: {"type":"content_block_stop","index":`...)
	dst = strconv.AppendInt(dst, int64(idx), 10)
	dst = append(dst, "}\n\n"...)
	return dst
}

func (t *AnthropicStreamTranslator) appendEnsureBlock(dst []byte, kind anthropicBlockKind, toolIdx int32, toolID, toolName string) []byte {
	if t.activeKind == kind && (kind != anthropicBlockToolUse || t.activeToolIdx == toolIdx) {
		return dst
	}
	dst = t.appendCloseActiveBlock(dst)

	idx := t.nextIndex
	t.nextIndex++
	t.activeKind = kind
	t.activeIndex = idx

	dst = append(dst, `event: content_block_start`+"\n"+`data: {"type":"content_block_start","index":`...)
	dst = strconv.AppendInt(dst, int64(idx), 10)
	switch kind {
	case anthropicBlockThinking:
		t.activeToolIdx = -1
		dst = append(dst, `,"content_block":{"type":"thinking","thinking":"","signature":""}}`+"\n\n"...)
	case anthropicBlockText:
		t.activeToolIdx = -1
		dst = append(dst, `,"content_block":{"type":"text","text":""}}`+"\n\n"...)
	case anthropicBlockToolUse:
		t.activeToolIdx = toolIdx
		t.hasToolUse = true
		if toolID == "" {
			toolID = generateID("toolu_")
		}
		dst = append(dst, `,"content_block":{"type":"tool_use","id":`...)
		dst = appendJSONString(dst, toolID)
		dst = append(dst, `,"name":`...)
		dst = appendJSONString(dst, toolName)
		dst = append(dst, `,"input":{}}}`+"\n\n"...)
	}
	return dst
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

	var block any
	switch kind {
	case anthropicBlockThinking:
		t.activeToolIdx = -1
		type thinkingStartBlock struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		}
		block = thinkingStartBlock{Type: "thinking", Thinking: "", Signature: ""}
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
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock any    `json:"content_block"`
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

func (t *AnthropicStreamTranslator) emitRedactedThinkingBlock(data string) [][]byte {
	var frames [][]byte
	if stopFrame := t.closeActiveBlock(); stopFrame != nil {
		frames = append(frames, stopFrame)
	}
	idx := t.nextIndex
	t.nextIndex++

	type contentBlockStartEvent struct {
		Type         string                `json:"type"`
		Index        int                   `json:"index"`
		ContentBlock AnthropicContentBlock `json:"content_block"`
	}
	if startFrame := formatSSEFrame("content_block_start", contentBlockStartEvent{
		Type:  "content_block_start",
		Index: idx,
		ContentBlock: AnthropicContentBlock{
			Type: "redacted_thinking",
			Data: data,
		},
	}); startFrame != nil {
		frames = append(frames, startFrame)
	}

	type contentBlockStopEvent struct {
		Type  string `json:"type"`
		Index int    `json:"index"`
	}
	if stopFrame := formatSSEFrame("content_block_stop", contentBlockStopEvent{
		Type:  "content_block_stop",
		Index: idx,
	}); stopFrame != nil {
		frames = append(frames, stopFrame)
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
	out := make([]byte, 0, len(thinking)+128)
	out = append(out, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	out = strconv.AppendInt(out, int64(t.activeIndex), 10)
	out = append(out, ",\"delta\":{\"type\":\"thinking_delta\",\"thinking\":"...)
	out = appendJSONString(out, thinking)
	out = append(out, "}}\n\n"...)
	return out
}

func (t *AnthropicStreamTranslator) emitSignatureDelta(signature string) []byte {
	out := make([]byte, 0, len(signature)+128)
	out = append(out, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	out = strconv.AppendInt(out, int64(t.activeIndex), 10)
	out = append(out, ",\"delta\":{\"type\":\"signature_delta\",\"signature\":"...)
	out = appendJSONString(out, signature)
	out = append(out, "}}\n\n"...)
	return out
}

func (t *AnthropicStreamTranslator) appendTextDelta(dst []byte, text string) []byte {
	dst = append(dst, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	dst = strconv.AppendInt(dst, int64(t.activeIndex), 10)
	dst = append(dst, ",\"delta\":{\"type\":\"text_delta\",\"text\":"...)
	dst = appendJSONString(dst, text)
	dst = append(dst, "}}\n\n"...)
	return dst
}

func (t *AnthropicStreamTranslator) emitTextDelta(text string) []byte {
	return t.appendTextDelta(make([]byte, 0, len(text)+112), text)
}

func (t *AnthropicStreamTranslator) emitInputJSONDelta(partialJSON string) []byte {
	out := make([]byte, 0, len(partialJSON)+128)
	out = append(out, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	out = strconv.AppendInt(out, int64(t.activeIndex), 10)
	out = append(out, ",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":"...)
	out = appendJSONString(out, partialJSON)
	out = append(out, "}}\n\n"...)
	return out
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
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout_error"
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
		Model:             req.Model,
		Messages:          req.Messages,
		System:            req.System,
		Tools:             req.Tools,
		ToolChoice:        req.ToolChoice,
		Thinking:          req.Thinking,
		OutputConfig:      req.OutputConfig,
		CacheControl:      req.CacheControl,
		ServiceTier:       req.ServiceTier,
		Speed:             req.Speed,
		InferenceGeo:      req.InferenceGeo,
		Container:         req.Container,
		MCPServers:        req.MCPServers,
		ContextManagement: req.ContextManagement,
		Compaction:        req.Compaction,
	})
	if err != nil {
		return nil, err
	}
	return &AnthropicCountTokensResponse{
		InputTokens: EstimateChatTokens(chatReq),
	}, nil
}
