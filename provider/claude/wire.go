package claude

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const claudeChunkSlabSize = 8

var (
	headerDefaultAnthropicVer      = []string{defaultAnthropicVersion}
	claudeConstChunkObj            = "chat.completion.chunk"
	claudeConstRoleAssistant       = "assistant"
	claudeConstFinishStop          = "stop"
	claudeConstFinishLength        = "length"
	claudeConstFinishToolCalls     = "tool_calls"
	claudeConstFinishContentFilter = "content_filter"
)

func claudeFinishReasonPtr(fr string) *string {
	switch fr {
	case "stop":
		return &claudeConstFinishStop
	case "length":
		return &claudeConstFinishLength
	case "tool_calls":
		return &claudeConstFinishToolCalls
	case "content_filter":
		return &claudeConstFinishContentFilter
	default:
		v := fr
		return &v
	}
}

type claudeChunkSlot struct {
	resp   openai.ChatCompletionStreamResponse
	choice [1]openai.ChoiceDelta
	text   string
}

type claudeChunkSlab struct {
	slots [claudeChunkSlabSize]claudeChunkSlot
	used  int
}

func nextClaudeChunkSlot(slab **claudeChunkSlab) *claudeChunkSlot {
	s := *slab
	if s == nil || s.used >= claudeChunkSlabSize {
		s = &claudeChunkSlab{}
		*slab = s
	}
	slot := &s.slots[s.used]
	s.used++
	return slot
}

// fastParseAnthropicDelta parses the hot-path content_block_delta SSE frame
// (text_delta, thinking_delta, signature_delta) directly from raw JSON bytes without
// reflection. Any other event type (message_start, content_block_start, input_json_delta,
// message_delta, message_stop, error), \u escape, or unexpected syntax returns handled=false
// so the caller falls back cleanly to goccy/go-json.
func fastParseAnthropicDelta(raw []byte, unescapeBuf *[]byte) (deltaType, text string, handled bool) {
	n := len(raw)
	i := 0
	for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\n') {
		i++
	}
	if i >= n || raw[i] != '{' {
		return "", "", false
	}
	i++

	var (
		isContentBlockDelta bool
		hasDelta            bool
		foundDeltaType      string
		foundText           string
	)

	skipWS := func() {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\n') {
			i++
		}
	}

	skipWS()
	if i >= n || raw[i] == '}' {
		return "", "", false
	}

	for {
		key, nextI, ok := provider.ScanJSONStringBytes(raw, i, unescapeBuf)
		if !ok {
			return "", "", false
		}
		i = nextI
		skipWS()
		if i >= n || raw[i] != ':' {
			return "", "", false
		}
		i++
		skipWS()
		if i >= n {
			return "", "", false
		}

		switch string(key) {
		case "type":
			val, next, ok := provider.ScanJSONStringBytes(raw, i, unescapeBuf)
			if !ok || string(val) != anthropicSSEContentDeltaType {
				return "", "", false
			}
			isContentBlockDelta = true
			i = next
		case "index":
			if raw[i] == '-' {
				i++
			}
			start := i
			for i < n && raw[i] >= '0' && raw[i] <= '9' {
				i++
			}
			if i == start {
				return "", "", false
			}
		case "delta":
			if raw[i] != '{' {
				return "", "", false
			}
			i++
			skipWS()
			if i >= n || raw[i] == '}' {
				return "", "", false
			}
			hasDelta = true
			for {
				dk, dnext, dok := provider.ScanJSONStringBytes(raw, i, unescapeBuf)
				if !dok {
					return "", "", false
				}
				i = dnext
				skipWS()
				if i >= n || raw[i] != ':' {
					return "", "", false
				}
				i++
				skipWS()
				if i >= n {
					return "", "", false
				}
				switch string(dk) {
				case "type":
					dv, next, ok := provider.ScanJSONStringBytes(raw, i, unescapeBuf)
					if !ok {
						return "", "", false
					}
					switch string(dv) {
					case "text_delta":
						foundDeltaType = "text_delta"
					case "thinking_delta":
						foundDeltaType = "thinking_delta"
					case "signature_delta":
						foundDeltaType = "signature_delta"
					default:
						return "", "", false
					}
					i = next
				case "text", "thinking", "signature":
					dv, next, ok := provider.ScanJSONStringBytes(raw, i, unescapeBuf)
					if !ok {
						return "", "", false
					}
					if len(dv) > 0 {
						foundText = provider.InternTokenBytes(dv)
					}
					i = next
				default:
					return "", "", false
				}
				skipWS()
				if i >= n {
					return "", "", false
				}
				if raw[i] == ',' {
					i++
					skipWS()
					continue
				}
				if raw[i] == '}' {
					i++
					break
				}
				return "", "", false
			}
		default:
			return "", "", false
		}

		skipWS()
		if i >= n {
			return "", "", false
		}
		if raw[i] == ',' {
			i++
			skipWS()
			continue
		}
		if raw[i] == '}' {
			i++
			break
		}
		return "", "", false
	}

	skipWS()
	if i != n || !isContentBlockDelta || !hasDelta || foundDeltaType == "" {
		return "", "", false
	}
	return foundDeltaType, foundText, true
}

// --- Direct goccy/go-json Anthropic Messages API wire request types ---

type wireCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type wireImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type wireDocumentSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	FileID    string `json:"file_id,omitempty"`
}

type wireDocumentCitations struct {
	Enabled bool `json:"enabled"`
}

type wireContentBlock struct {
	Type string `json:"type"`

	// text
	Text string `json:"text,omitempty"`

	// thinking / redacted_thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`

	// image / document
	Source    any                    `json:"source,omitempty"`
	Title     string                 `json:"title,omitempty"`
	Context   string                 `json:"context,omitempty"`
	Citations *wireDocumentCitations `json:"citations,omitempty"`

	// tool_use
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Input any    `json:"input,omitempty"`

	// tool_result
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   any    `json:"content,omitempty"`
	IsError   *bool  `json:"is_error,omitempty"`

	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireSystemBlock struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireMessage struct {
	Role    string             `json:"role"`
	Content []wireContentBlock `json:"content"`
}

type wireThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int64  `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

type wireOutputFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

type wireOutputConfig struct {
	Effort string            `json:"effort,omitempty"`
	Format *wireOutputFormat `json:"format,omitempty"`
}

type wireMetadata struct {
	UserID string `json:"user_id,omitempty"`
}

type wireToolInputSchema struct {
	Type       string   `json:"type"`
	Properties any      `json:"properties,omitempty"`
	Required   []string `json:"required,omitempty"`
}

type wireTool struct {
	Name         string            `json:"name"`
	Description  *string           `json:"description,omitempty"`
	InputSchema  any               `json:"input_schema"`
	Strict       *bool             `json:"strict,omitempty"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

type wireMessagesRequest struct {
	AnthropicVersion  string              `json:"anthropic_version,omitempty"`
	Model             string              `json:"model,omitempty"`
	MaxTokens         int64               `json:"max_tokens"`
	Messages          []wireMessage       `json:"messages"`
	System            []wireSystemBlock   `json:"system,omitempty"`
	StopSequences     []string            `json:"stop_sequences,omitempty"`
	Temperature       *float64            `json:"temperature,omitempty"`
	TopK              *int64              `json:"top_k,omitempty"`
	TopP              *float64            `json:"top_p,omitempty"`
	Metadata          *wireMetadata       `json:"metadata,omitempty"`
	ServiceTier       string              `json:"service_tier,omitempty"`
	CacheControl      *wireCacheControl   `json:"cache_control,omitempty"`
	Thinking          *wireThinkingConfig `json:"thinking,omitempty"`
	OutputConfig      *wireOutputConfig   `json:"output_config,omitempty"`
	InferenceGeo      string              `json:"inference_geo,omitempty"`
	Speed             string              `json:"speed,omitempty"`
	Tools             []any               `json:"tools,omitempty"`
	ToolChoice        *wireToolChoice     `json:"tool_choice,omitempty"`
	Stream            bool                `json:"stream,omitempty"`
	Container         json.RawMessage     `json:"container,omitempty"`
	ContextManagement json.RawMessage     `json:"context_management,omitempty"`
	MCPServers        json.RawMessage     `json:"mcp_servers,omitempty"`
}

func toWireCacheControl(cc *openai.CacheControl) *wireCacheControl {
	if cc == nil || !strings.EqualFold(strings.TrimSpace(cc.Type), "ephemeral") {
		return nil
	}
	w := &wireCacheControl{Type: "ephemeral"}
	if cc.TTL != nil {
		switch strings.ToLower(strings.TrimSpace(*cc.TTL)) {
		case "5m":
			w.TTL = "5m"
		case "1h":
			w.TTL = "1h"
		}
	}
	return w
}

func toWireRole(role string) (string, error) {
	switch strings.ToLower(role) {
	case "user", "tool", "function":
		return "user", nil
	case "assistant":
		return "assistant", nil
	default:
		return "", fmt.Errorf("unsupported message role for Claude: %s", role)
	}
}

func (ep *Endpoint) processWireImageURL(ctx context.Context, imageURL *openai.ImageURL, cc *openai.CacheControl) (wireContentBlock, error) {
	if imageURL == nil || strings.TrimSpace(imageURL.URL) == "" {
		return wireContentBlock{}, fmt.Errorf("image url is required")
	}
	rawURL := strings.TrimSpace(imageURL.URL)
	var (
		imageData *image.ImageData
		err       error
	)
	if ep.imageDownloader != nil {
		imageData, err = ep.imageDownloader.Download(ctx, rawURL)
		if err != nil {
			return wireContentBlock{}, fmt.Errorf("failed to process image: %w", err)
		}
	} else if strings.HasPrefix(strings.ToLower(rawURL), "data:") {
		imageData, err = decodeInlineDataImage(ctx, rawURL)
		if err != nil {
			return wireContentBlock{}, fmt.Errorf("failed to process image: %w", err)
		}
	} else {
		return wireContentBlock{}, fmt.Errorf("image downloader is not configured")
	}

	if !image.IsImageMimeType(imageData.MimeType) {
		return wireContentBlock{}, fmt.Errorf("invalid image format: %s", imageData.MimeType)
	}

	return wireContentBlock{
		Type: "image",
		Source: &wireImageSource{
			Type:      "base64",
			MediaType: imageData.MimeType,
			Data:      base64.StdEncoding.EncodeToString(imageData.Data),
		},
		CacheControl: toWireCacheControl(cc),
	}, nil
}

func toWireDocumentBlock(doc *openai.DocumentPart, cc *openai.CacheControl) (wireContentBlock, error) {
	if doc == nil {
		return wireContentBlock{}, fmt.Errorf("document part is required")
	}
	sourceType := strings.ToLower(strings.TrimSpace(doc.SourceType))
	if sourceType == "" {
		switch {
		case strings.TrimSpace(doc.Data) != "":
			sourceType = "base64"
		case strings.TrimSpace(doc.URL) != "":
			sourceType = "url"
		case strings.TrimSpace(doc.Text) != "":
			sourceType = "text"
		case strings.TrimSpace(doc.FileID) != "":
			sourceType = "file"
		}
	}

	src := &wireDocumentSource{}
	switch sourceType {
	case "base64":
		if strings.TrimSpace(doc.Data) == "" {
			return wireContentBlock{}, fmt.Errorf("base64 document requires data")
		}
		src.Type = "base64"
		src.MediaType = "application/pdf"
		src.Data = doc.Data
	case "url":
		if strings.TrimSpace(doc.URL) == "" {
			return wireContentBlock{}, fmt.Errorf("url document requires url")
		}
		src.Type = "url"
		src.URL = doc.URL
	case "text":
		if doc.Text == "" {
			return wireContentBlock{}, fmt.Errorf("text document requires text")
		}
		src.Type = "text"
		src.MediaType = "text/plain"
		src.Data = doc.Text
	case "file":
		if strings.TrimSpace(doc.FileID) == "" {
			return wireContentBlock{}, fmt.Errorf("file document requires file_id")
		}
		src.Type = "file"
		src.FileID = doc.FileID
	default:
		return wireContentBlock{}, fmt.Errorf("unsupported document source type: %s", doc.SourceType)
	}

	blk := wireContentBlock{
		Type:         "document",
		Source:       src,
		Title:        doc.Title,
		Context:      doc.Context,
		CacheControl: toWireCacheControl(cc),
	}
	if doc.CitationsEnabled != nil {
		blk.Citations = &wireDocumentCitations{Enabled: *doc.CitationsEnabled}
	}
	return blk, nil
}

func (ep *Endpoint) buildWireToolResultBlock(ctx context.Context, toolUseID string, message openai.Message) (wireContentBlock, error) {
	blk := wireContentBlock{
		Type:         "tool_result",
		ToolUseID:    toolUseID,
		IsError:      message.IsError,
		CacheControl: toWireCacheControl(message.CacheControl),
	}
	if message.Content.String != nil {
		blk.Content = []wireContentBlock{{Type: "text", Text: *message.Content.String}}
		return blk, nil
	}
	content := make([]wireContentBlock, 0, len(message.Content.Parts))
	for _, part := range message.Content.Parts {
		switch {
		case part.HasText():
			content = append(content, wireContentBlock{
				Type:         "text",
				Text:         part.GetText(),
				CacheControl: toWireCacheControl(part.CacheControl),
			})
		case part.GetImageURL() != nil:
			imgBlk, err := ep.processWireImageURL(ctx, part.GetImageURL(), part.CacheControl)
			if err != nil {
				return wireContentBlock{}, err
			}
			content = append(content, imgBlk)
		case part.Document != nil:
			docBlk, err := toWireDocumentBlock(part.Document, part.CacheControl)
			if err != nil {
				return wireContentBlock{}, err
			}
			content = append(content, docBlk)
		default:
			return wireContentBlock{}, fmt.Errorf("unsupported tool_result content part type: %s", part.Type)
		}
	}
	blk.Content = content
	return blk, nil
}

func (ep *Endpoint) toWireMessageBlocks(ctx context.Context, message openai.Message, toolMap map[string]string) ([]wireContentBlock, error) {
	if message.Role == "tool" {
		if message.Content == nil || (message.Content.String == nil && len(message.Content.Parts) == 0) {
			return nil, fmt.Errorf("tool message must contain a string content or content parts")
		}
		if message.ToolCallId == nil {
			return nil, fmt.Errorf("tool message must contain the corresponding tool call ID")
		}
		blk, err := ep.buildWireToolResultBlock(ctx, *message.ToolCallId, message)
		if err != nil {
			return nil, err
		}
		return []wireContentBlock{blk}, nil
	}
	if message.Role == "function" {
		if message.Content == nil || (message.Content.String == nil && len(message.Content.Parts) == 0) {
			return nil, fmt.Errorf("function message must contain a string content or content parts")
		}
		if message.Name == nil {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		toolID, exists := toolMap[*message.Name]
		if !exists {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		blk, err := ep.buildWireToolResultBlock(ctx, toolID, message)
		if err != nil {
			return nil, err
		}
		return []wireContentBlock{blk}, nil
	}

	if len(message.ThinkingBlocks) == 0 && len(message.ToolCalls) == 0 && message.FunctionCall == nil &&
		message.Content != nil && message.Content.String != nil {
		return []wireContentBlock{{
			Type:         "text",
			Text:         *message.Content.String,
			CacheControl: toWireCacheControl(message.CacheControl),
		}}, nil
	}

	var blocks []wireContentBlock
	for _, tb := range message.ThinkingBlocks {
		switch strings.ToLower(strings.TrimSpace(tb.Type)) {
		case "redacted_thinking":
			if tb.Data != "" {
				blocks = append(blocks, wireContentBlock{Type: "redacted_thinking", Data: tb.Data})
			}
		case "thinking", "":
			if tb.Thinking != "" || tb.Signature != "" {
				blocks = append(blocks, wireContentBlock{Type: "thinking", Thinking: tb.Thinking, Signature: tb.Signature})
			}
		}
	}

	if message.Content != nil {
		if message.Content.String != nil {
			if *message.Content.String != "" || (len(message.ToolCalls) == 0 && message.FunctionCall == nil && len(blocks) == 0) {
				blocks = append(blocks, wireContentBlock{
					Type:         "text",
					Text:         *message.Content.String,
					CacheControl: toWireCacheControl(message.CacheControl),
				})
			}
		} else if len(message.Content.Parts) > 0 {
			for _, part := range message.Content.Parts {
				if part.HasText() {
					blocks = append(blocks, wireContentBlock{
						Type:         "text",
						Text:         part.GetText(),
						CacheControl: toWireCacheControl(part.CacheControl),
					})
				} else if imgURL := part.GetImageURL(); imgURL != nil {
					imgBlk, err := ep.processWireImageURL(ctx, imgURL, part.CacheControl)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, imgBlk)
				} else if part.Document != nil {
					docBlk, err := toWireDocumentBlock(part.Document, part.CacheControl)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, docBlk)
				} else {
					return nil, fmt.Errorf("unsupported content part type: %s", part.Type)
				}
			}
		}
	}

	for _, toolCall := range message.ToolCalls {
		if toolCall.Type != "" && toolCall.Type != "function" {
			return nil, fmt.Errorf("unsupported tool call type: %s", toolCall.Type)
		}
		if toolCall.Function == nil {
			return nil, fmt.Errorf("tool call %s missing function definition", toolCall.Id)
		}
		args, err := parseToolArguments(toolCall.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("failed to parse tool call arguments: %w", err)
		}
		blocks = append(blocks, wireContentBlock{
			Type:  "tool_use",
			ID:    toolCall.Id,
			Name:  toolCall.Function.Name,
			Input: args,
		})
	}

	if message.FunctionCall != nil {
		args, err := parseToolArguments(message.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("failed to parse function call arguments: %w", err)
		}
		toolID, exists := toolMap[message.FunctionCall.Name]
		if !exists {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		blocks = append(blocks, wireContentBlock{
			Type:  "tool_use",
			ID:    toolID,
			Name:  message.FunctionCall.Name,
			Input: args,
		})
	}

	if len(blocks) == 0 && message.Refusal != nil {
		blocks = append(blocks, wireContentBlock{Type: "text", Text: *message.Refusal})
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("message must contain content, tool_calls, function_call, or refusal")
	}
	return blocks, nil
}

func coalesceWireMessages(messages []wireMessage) []wireMessage {
	if len(messages) <= 1 {
		return messages
	}
	needsCoalesce := false
	for i := 1; i < len(messages); i++ {
		if messages[i].Role == messages[i-1].Role {
			needsCoalesce = true
			break
		}
	}
	if !needsCoalesce {
		return messages
	}
	merged := make([]wireMessage, 0, len(messages))
	for _, msg := range messages {
		if len(merged) == 0 || merged[len(merged)-1].Role != msg.Role {
			merged = append(merged, msg)
			continue
		}
		last := &merged[len(merged)-1]
		combined := make([]wireContentBlock, 0, len(last.Content)+len(msg.Content))
		combined = append(combined, last.Content...)
		combined = append(combined, msg.Content...)
		if last.Role == "user" {
			last.Content = orderWireUserBlocks(combined)
		} else {
			last.Content = orderWireAssistantBlocks(combined)
		}
	}
	return merged
}

func orderWireUserBlocks(blocks []wireContentBlock) []wireContentBlock {
	toolResults := make([]wireContentBlock, 0, len(blocks))
	other := make([]wireContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "tool_result" {
			toolResults = append(toolResults, b)
		} else {
			other = append(other, b)
		}
	}
	return append(toolResults, other...)
}

func orderWireAssistantBlocks(blocks []wireContentBlock) []wireContentBlock {
	thinking := make([]wireContentBlock, 0, len(blocks))
	other := make([]wireContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "thinking" || b.Type == "redacted_thinking" {
			thinking = append(thinking, b)
		} else {
			other = append(other, b)
		}
	}
	return append(thinking, other...)
}

const maxPooledWireScratchSliceCap = 64

type wireRequestScratch struct {
	req          wireMessagesRequest
	messages     []wireMessage
	systemBlocks []wireSystemBlock
	simpleBlocks []wireContentBlock
	tools        []any
	wireTools    []wireTool
	schemas      []wireToolInputSchema
	toolChoice   wireToolChoice
	tempVal      float64
	topPVal      float64
	topKVal      int64
	disablePar   bool
}

var wireRequestScratchPool = sync.Pool{
	New: func() any {
		return &wireRequestScratch{
			messages:     make([]wireMessage, 0, 8),
			systemBlocks: make([]wireSystemBlock, 0, 2),
			simpleBlocks: make([]wireContentBlock, 0, 8),
			tools:        make([]any, 0, 4),
			wireTools:    make([]wireTool, 0, 4),
			schemas:      make([]wireToolInputSchema, 0, 4),
		}
	},
}

func acquireWireRequestScratch() *wireRequestScratch {
	if sc, ok := wireRequestScratchPool.Get().(*wireRequestScratch); ok && sc != nil {
		sc.req = wireMessagesRequest{}
		sc.messages = sc.messages[:0]
		sc.systemBlocks = sc.systemBlocks[:0]
		sc.simpleBlocks = sc.simpleBlocks[:0]
		sc.tools = sc.tools[:0]
		sc.wireTools = sc.wireTools[:0]
		sc.schemas = sc.schemas[:0]
		sc.toolChoice = wireToolChoice{}
		return sc
	}
	return &wireRequestScratch{}
}

func releaseWireRequestScratch(sc *wireRequestScratch) {
	if sc == nil {
		return
	}
	clear(sc.messages)
	clear(sc.systemBlocks)
	clear(sc.simpleBlocks)
	clear(sc.tools)
	clear(sc.wireTools)
	clear(sc.schemas)
	sc.req = wireMessagesRequest{}
	sc.toolChoice = wireToolChoice{}
	if cap(sc.messages) > maxPooledWireScratchSliceCap {
		sc.messages = nil
	} else {
		sc.messages = sc.messages[:0]
	}
	if cap(sc.systemBlocks) > maxPooledWireScratchSliceCap {
		sc.systemBlocks = nil
	} else {
		sc.systemBlocks = sc.systemBlocks[:0]
	}
	if cap(sc.simpleBlocks) > maxPooledWireScratchSliceCap {
		sc.simpleBlocks = nil
	} else {
		sc.simpleBlocks = sc.simpleBlocks[:0]
	}
	if cap(sc.tools) > maxPooledWireScratchSliceCap {
		sc.tools = nil
		sc.wireTools = nil
		sc.schemas = nil
	} else {
		sc.tools = sc.tools[:0]
		sc.wireTools = sc.wireTools[:0]
		sc.schemas = sc.schemas[:0]
	}
	wireRequestScratchPool.Put(sc)
}

func extractRequiredFieldsReadOnly(val any) ([]string, error) {
	if s, ok := val.([]string); ok {
		return s, nil
	}
	return extractRequiredFields(val)
}

func toWireToolInputSchemaInto(params *orderedmap.Map, dst *wireToolInputSchema) (any, error) {
	if params == nil || len(params.Keys()) == 0 {
		*dst = wireToolInputSchema{Type: "object"}
		return dst, nil
	}
	if !isRootJSONSchema(params) {
		*dst = wireToolInputSchema{Type: "object", Properties: params}
		return dst, nil
	}

	var (
		props       any
		required    []string
		extraFields map[string]any
	)
	for _, key := range params.Keys() {
		val, _ := params.Get(key)
		switch key {
		case "type":
			typeStr, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("tool input schema type must be a string")
			}
			if typeStr != "" && !strings.EqualFold(typeStr, "object") {
				return nil, fmt.Errorf("tool input schema root type must be \"object\", got %q", typeStr)
			}
		case "properties":
			if val != nil {
				switch val.(type) {
				case *orderedmap.Map, map[string]any:
					props = val
				default:
					return nil, fmt.Errorf("tool input schema properties must be an object")
				}
			}
		case "required":
			req, err := extractRequiredFieldsReadOnly(val)
			if err != nil {
				return nil, err
			}
			required = req
		default:
			if extraFields == nil {
				extraFields = make(map[string]any)
			}
			extraFields[key] = val
		}
	}
	if len(extraFields) == 0 {
		*dst = wireToolInputSchema{
			Type:       "object",
			Properties: props,
			Required:   required,
		}
		return dst, nil
	}
	extraFields["type"] = "object"
	if props != nil {
		extraFields["properties"] = props
	}
	if len(required) > 0 {
		extraFields["required"] = required
	}
	return extraFields, nil
}

func toWireToolsInto(openaiTools []openai.Tool, sc *wireRequestScratch) ([]any, error) {
	n := len(openaiTools)
	if cap(sc.tools) < n {
		sc.tools = make([]any, n)
	} else {
		sc.tools = sc.tools[:n]
	}
	if cap(sc.wireTools) < n {
		sc.wireTools = make([]wireTool, n)
	} else {
		sc.wireTools = sc.wireTools[:n]
	}
	if cap(sc.schemas) < n {
		sc.schemas = make([]wireToolInputSchema, n)
	} else {
		sc.schemas = sc.schemas[:n]
	}
	for i, tool := range openaiTools {
		if len(bytes.TrimSpace(tool.RawAnthropic)) > 0 {
			if !json.Valid(tool.RawAnthropic) {
				return nil, fmt.Errorf("invalid raw anthropic tool: malformed JSON")
			}
			sc.tools[i] = tool.RawAnthropic
			continue
		}
		if tool.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type: %s", tool.Type)
		}
		schema, err := toWireToolInputSchemaInto(tool.Function.Parameters, &sc.schemas[i])
		if err != nil {
			return nil, fmt.Errorf("invalid schema for tool %s: %w", tool.Function.Name, err)
		}
		sc.wireTools[i] = wireTool{
			Name:         tool.Function.Name,
			Description:  tool.Function.Description,
			InputSchema:  schema,
			Strict:       tool.Function.Strict,
			CacheControl: toWireCacheControl(tool.CacheControl),
		}
		sc.tools[i] = &sc.wireTools[i]
	}
	return sc.tools, nil
}

func toWireToolsFromFunctionsInto(openaiFunctions []openai.LegacyFunction, sc *wireRequestScratch) ([]any, error) {
	n := len(openaiFunctions)
	if cap(sc.tools) < n {
		sc.tools = make([]any, n)
	} else {
		sc.tools = sc.tools[:n]
	}
	if cap(sc.wireTools) < n {
		sc.wireTools = make([]wireTool, n)
	} else {
		sc.wireTools = sc.wireTools[:n]
	}
	if cap(sc.schemas) < n {
		sc.schemas = make([]wireToolInputSchema, n)
	} else {
		sc.schemas = sc.schemas[:n]
	}
	for i, fn := range openaiFunctions {
		schema, err := toWireToolInputSchemaInto(fn.Parameters, &sc.schemas[i])
		if err != nil {
			return nil, fmt.Errorf("invalid schema for function %s: %w", fn.Name, err)
		}
		sc.wireTools[i] = wireTool{
			Name:        fn.Name,
			Description: fn.Description,
			InputSchema: schema,
		}
		sc.tools[i] = &sc.wireTools[i]
	}
	return sc.tools, nil
}

func toWireToolChoiceInto(tc *openai.ToolChoice, dst *wireToolChoice) (*wireToolChoice, error) {
	if tc == nil {
		return nil, nil
	}
	if tc.Value != nil {
		switch *tc.Value {
		case openai.ToolChoiceAuto:
			*dst = wireToolChoice{Type: "auto"}
			return dst, nil
		case openai.ToolChoiceRequired:
			*dst = wireToolChoice{Type: "any"}
			return dst, nil
		case openai.ToolChoiceNone:
			*dst = wireToolChoice{Type: "none"}
			return dst, nil
		}
	}
	if tc.Struct == nil || tc.Struct.Function == nil {
		return nil, fmt.Errorf("tool_choice must be 'auto', 'required', 'none', or a function object")
	}
	if tc.Struct.Type != "function" {
		return nil, fmt.Errorf("unsupported tool type: %s", tc.Struct.Type)
	}
	*dst = wireToolChoice{Type: "tool", Name: tc.Struct.Function.Name}
	return dst, nil
}

func applyWireThinkingConfig(req *wireMessagesRequest, openaiReq *openai.ChatCompletionRequest, model string, hasExplicitCap bool) error {
	if openaiReq.Thinking != nil {
		switch strings.ToLower(strings.TrimSpace(openaiReq.Thinking.Type)) {
		case "enabled":
			if openaiReq.Thinking.BudgetTokens == nil {
				if err := applyWireClampedThinkingBudget(req, defaultThinkingBudget, model, hasExplicitCap); err != nil {
					return err
				}
			} else {
				budget := int64(*openaiReq.Thinking.BudgetTokens)
				if budget < minThinkingBudget {
					return fmt.Errorf("thinking.budget_tokens must be at least %d, got %d", minThinkingBudget, budget)
				}
				if hasExplicitCap {
					if budget >= req.MaxTokens {
						return fmt.Errorf("thinking.budget_tokens (%d) must be less than max_tokens (%d)", budget, req.MaxTokens)
					}
					req.Thinking = &wireThinkingConfig{Type: "enabled", BudgetTokens: budget}
				} else {
					modelMax := maxOutputTokensForModel(model)
					if budget >= modelMax {
						return fmt.Errorf("thinking.budget_tokens (%d) must be less than model max output tokens (%d)", budget, modelMax)
					}
					req.Thinking = &wireThinkingConfig{Type: "enabled", BudgetTokens: budget}
					if req.MaxTokens <= budget {
						req.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
					}
				}
			}
			if d := strings.ToLower(strings.TrimSpace(openaiReq.Thinking.Display)); d != "" && req.Thinking != nil {
				req.Thinking.Display = d
			}
		case "adaptive":
			cfg := &wireThinkingConfig{Type: "adaptive"}
			if d := strings.ToLower(strings.TrimSpace(openaiReq.Thinking.Display)); d != "" {
				cfg.Display = d
			}
			req.Thinking = cfg
		case "disabled":
			req.Thinking = &wireThinkingConfig{Type: "disabled"}
		}
		return nil
	}

	if openaiReq.ReasoningEffort != nil {
		var desiredBudget int64
		switch strings.ToLower(strings.TrimSpace(*openaiReq.ReasoningEffort)) {
		case "low":
			desiredBudget = 2048
		case "medium":
			desiredBudget = 8192
		case "high":
			desiredBudget = 16384
		default:
			return nil
		}
		return applyWireClampedThinkingBudget(req, desiredBudget, model, hasExplicitCap)
	}
	return nil
}

func applyWireClampedThinkingBudget(req *wireMessagesRequest, desiredBudget int64, model string, hasExplicitCap bool) error {
	if hasExplicitCap {
		if req.MaxTokens <= minThinkingBudget {
			return fmt.Errorf("max_tokens must exceed minimum thinking budget (%d)", minThinkingBudget)
		}
		budget := min(desiredBudget, req.MaxTokens-1)
		req.Thinking = &wireThinkingConfig{Type: "enabled", BudgetTokens: budget}
		return nil
	}
	modelMax := maxOutputTokensForModel(model)
	budget := min(desiredBudget, modelMax-1)
	req.Thinking = &wireThinkingConfig{Type: "enabled", BudgetTokens: budget}
	if req.MaxTokens <= budget {
		req.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
	}
	return nil
}

func applyWireOutputConfig(req *wireMessagesRequest, openaiReq *openai.ChatCompletionRequest) error {
	if openaiReq.AnthropicExtra != nil {
		if trimmed := bytes.TrimSpace(openaiReq.AnthropicExtra.OutputConfig); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var oc wireOutputConfig
			if err := json.Unmarshal(trimmed, &oc); err != nil {
				return fmt.Errorf("invalid output_config: %w", err)
			}
			req.OutputConfig = &oc
		}
		if effort := string(mapOutputEffort(openaiReq.AnthropicExtra.Effort)); effort != "" {
			if req.OutputConfig == nil {
				req.OutputConfig = &wireOutputConfig{}
			}
			req.OutputConfig.Effort = effort
		}
		if geo := strings.TrimSpace(openaiReq.AnthropicExtra.InferenceGeo); geo != "" {
			req.InferenceGeo = geo
		}
		if speed := strings.ToLower(strings.TrimSpace(openaiReq.AnthropicExtra.Speed)); speed != "" {
			req.Speed = speed
		}
	}

	if (req.OutputConfig == nil || req.OutputConfig.Effort == "") && openaiReq.ReasoningEffort != nil {
		if effort := string(mapOutputEffort(*openaiReq.ReasoningEffort)); effort != "" {
			if req.OutputConfig == nil {
				req.OutputConfig = &wireOutputConfig{}
			}
			req.OutputConfig.Effort = effort
		}
	}

	if openaiReq.ResponseFormat != nil {
		switch strings.ToLower(strings.TrimSpace(openaiReq.ResponseFormat.Type)) {
		case "json_schema":
			if openaiReq.ResponseFormat.JsonSchema == nil || openaiReq.ResponseFormat.JsonSchema.Schema == nil {
				return fmt.Errorf("missing json_schema in response_format")
			}
			schemaMap, err := orderedMapToMap(openaiReq.ResponseFormat.JsonSchema.Schema)
			if err != nil {
				return err
			}
			if req.OutputConfig == nil {
				req.OutputConfig = &wireOutputConfig{}
			}
			req.OutputConfig.Format = &wireOutputFormat{
				Type:   "json_schema",
				Schema: schemaMap,
			}
		case "text", "plain_text", "":
		default:
			return fmt.Errorf("response_format is not supported with Claude")
		}
	}
	return nil
}

// buildDirectAnthropicPayload builds and marshals the Anthropic/Vertex Messages JSON payload
// directly into a pooled *provider.JSONBuffer using goccy/go-json, avoiding anthropic-sdk-go's
// reflection marshaler, Vertex middleware double-marshal, and per-request scratch allocations.
func (ep *Endpoint) buildDirectAnthropicPayload(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	stream bool,
) (jb *provider.JSONBuffer, stdModel string, err error) {
	if openaiRequest == nil {
		return nil, "", fmt.Errorf("request is required")
	}
	ctx = ep.withImageBudget(ctx)

	if ep.vertexMode && len(openaiRequest.Messages) == 0 {
		return nil, "", fmt.Errorf("at least one message is required")
	}

	sc := acquireWireRequestScratch()
	defer releaseWireRequestScratch(sc)

	nonSystemCount := 0
	systemCount := 0
	simpleBlockCount := 0
	for i := range openaiRequest.Messages {
		m := &openaiRequest.Messages[i]
		if m.Role == "system" {
			systemCount++
			continue
		}
		nonSystemCount++
		if m.Role != "tool" && m.Role != "function" &&
			len(m.ThinkingBlocks) == 0 && len(m.ToolCalls) == 0 && m.FunctionCall == nil &&
			m.Content != nil && m.Content.String != nil {
			simpleBlockCount++
		}
	}

	if cap(sc.messages) < nonSystemCount {
		sc.messages = make([]wireMessage, 0, nonSystemCount)
	} else {
		sc.messages = sc.messages[:0]
	}
	messages := sc.messages

	var systemBlocks []wireSystemBlock
	if systemCount > 0 {
		if cap(sc.systemBlocks) < systemCount {
			sc.systemBlocks = make([]wireSystemBlock, 0, systemCount)
		} else {
			sc.systemBlocks = sc.systemBlocks[:0]
		}
		systemBlocks = sc.systemBlocks
	}
	var simpleBlocks []wireContentBlock
	if simpleBlockCount > 0 {
		if cap(sc.simpleBlocks) < simpleBlockCount {
			sc.simpleBlocks = make([]wireContentBlock, simpleBlockCount)
		} else {
			sc.simpleBlocks = sc.simpleBlocks[:simpleBlockCount]
		}
		simpleBlocks = sc.simpleBlocks
	}
	simpleBlockIdx := 0
	var toolMap map[string]string
	for idx, msg := range openaiRequest.Messages {
		if msg.Role == "system" {
			if len(msg.ThinkingBlocks) == 0 && len(msg.ToolCalls) == 0 && msg.FunctionCall == nil &&
				msg.Content != nil && msg.Content.String != nil {
				systemBlocks = append(systemBlocks, wireSystemBlock{
					Type:         "text",
					Text:         *msg.Content.String,
					CacheControl: toWireCacheControl(msg.CacheControl),
				})
				continue
			}
			blocks, bErr := ep.toWireMessageBlocks(ctx, msg, nil)
			if bErr != nil {
				return nil, "", bErr
			}
			for _, b := range blocks {
				if b.Type != "text" {
					return nil, "", fmt.Errorf("system message must contain only text blocks with Claude models")
				}
				systemBlocks = append(systemBlocks, wireSystemBlock{
					Type:         "text",
					Text:         b.Text,
					CacheControl: b.CacheControl,
				})
			}
			continue
		}

		if msg.FunctionCall != nil {
			if toolMap == nil {
				toolMap = make(map[string]string)
			}
			toolMap[msg.FunctionCall.Name] = fmt.Sprintf("call-%s-%d", msg.FunctionCall.Name, idx)
		}

		role, rErr := toWireRole(msg.Role)
		if rErr != nil {
			return nil, "", rErr
		}
		if msg.Role != "tool" && msg.Role != "function" &&
			len(msg.ThinkingBlocks) == 0 && len(msg.ToolCalls) == 0 && msg.FunctionCall == nil &&
			msg.Content != nil && msg.Content.String != nil {
			simpleBlocks[simpleBlockIdx] = wireContentBlock{
				Type:         "text",
				Text:         *msg.Content.String,
				CacheControl: toWireCacheControl(msg.CacheControl),
			}
			blocks := simpleBlocks[simpleBlockIdx : simpleBlockIdx+1 : simpleBlockIdx+1]
			simpleBlockIdx++
			messages = append(messages, wireMessage{Role: role, Content: blocks})
			continue
		}
		blocks, bErr := ep.toWireMessageBlocks(ctx, msg, toolMap)
		if bErr != nil {
			return nil, "", bErr
		}
		if len(blocks) > 0 {
			messages = append(messages, wireMessage{Role: role, Content: blocks})
		}
	}
	sc.messages = messages
	if len(systemBlocks) > 0 {
		sc.systemBlocks = systemBlocks
	}

	if ep.vertexMode && len(messages) == 0 {
		return nil, "", fmt.Errorf("at least one non-system message is required")
	}
	messages = coalesceWireMessages(messages)

	stdModel = ep.standardizeModelName(openaiRequest.Model)
	wireReq := &sc.req
	wireReq.Messages = messages
	wireReq.System = systemBlocks
	wireReq.Stream = stream
	if ep.vertexMode {
		wireReq.AnthropicVersion = defaultVertexAnthropicVersion
	} else {
		wireReq.Model = stdModel
	}

	hasExplicitCap := false
	if openaiRequest.MaxTokens != nil {
		wireReq.MaxTokens = int64(*openaiRequest.MaxTokens)
		hasExplicitCap = true
	}
	if openaiRequest.MaxCompletionTokens != nil {
		wireReq.MaxTokens = int64(*openaiRequest.MaxCompletionTokens)
		hasExplicitCap = true
	}
	if hasExplicitCap && wireReq.MaxTokens <= 0 {
		return nil, "", fmt.Errorf("max_tokens must be positive, got %d", wireReq.MaxTokens)
	}
	if !hasExplicitCap {
		wireReq.MaxTokens = defaultMaxTokensForModel(stdModel)
	}

	if openaiRequest.StopSequences != nil {
		wireReq.StopSequences = openaiRequest.StopSequences.Sequences
	}

	if err := applyWireThinkingConfig(wireReq, openaiRequest, stdModel, hasExplicitCap); err != nil {
		return nil, "", err
	}
	if err := applyWireOutputConfig(wireReq, openaiRequest); err != nil {
		return nil, "", err
	}

	thinkingActive := wireReq.Thinking != nil && (wireReq.Thinking.Type == "enabled" || wireReq.Thinking.Type == "adaptive")
	if !thinkingActive {
		if openaiRequest.Temperature != nil {
			sc.tempVal = float64(*openaiRequest.Temperature)
			wireReq.Temperature = &sc.tempVal
		}
		if openaiRequest.TopK != nil && *openaiRequest.TopK > 0 {
			sc.topKVal = int64(*openaiRequest.TopK)
			wireReq.TopK = &sc.topKVal
		}
	}
	if openaiRequest.TopP != nil {
		sc.topPVal = float64(*openaiRequest.TopP)
		wireReq.TopP = &sc.topPVal
	}

	if openaiRequest.User != nil {
		if uid := strings.TrimSpace(*openaiRequest.User); uid != "" {
			wireReq.Metadata = &wireMetadata{UserID: uid}
		}
	}
	if openaiRequest.ServiceTier != nil {
		switch strings.ToLower(strings.TrimSpace(*openaiRequest.ServiceTier)) {
		case "auto":
			wireReq.ServiceTier = "auto"
		case "standard_only", "default":
			wireReq.ServiceTier = "standard_only"
		}
	}

	if cc := toWireCacheControl(openaiRequest.CacheControl); cc != nil {
		wireReq.CacheControl = cc
		if len(wireReq.System) > 0 {
			wireReq.System[len(wireReq.System)-1].CacheControl = cc
		}
		if len(wireReq.Messages) > 0 {
			lastMsg := &wireReq.Messages[len(wireReq.Messages)-1]
			if len(lastMsg.Content) > 0 {
				lastBlk := &lastMsg.Content[len(lastMsg.Content)-1]
				switch lastBlk.Type {
				case "text", "image", "document", "tool_result":
					lastBlk.CacheControl = cc
				}
			}
		}
	}

	if openaiRequest.Tools != nil {
		tools, tErr := toWireToolsInto(openaiRequest.Tools, sc)
		if tErr != nil {
			return nil, "", tErr
		}
		wireReq.Tools = tools
	}
	if openaiRequest.Functions != nil {
		tools, tErr := toWireToolsFromFunctionsInto(openaiRequest.Functions, sc)
		if tErr != nil {
			return nil, "", tErr
		}
		wireReq.Tools = tools
	}
	if openaiRequest.ToolChoice != nil {
		tc, tcErr := toWireToolChoiceInto(openaiRequest.ToolChoice, &sc.toolChoice)
		if tcErr != nil {
			return nil, "", tcErr
		}
		wireReq.ToolChoice = tc
	}
	if openaiRequest.ParallelToolCalls != nil {
		sc.disablePar = !*openaiRequest.ParallelToolCalls
		if wireReq.ToolChoice != nil {
			if wireReq.ToolChoice.Type != "none" {
				wireReq.ToolChoice.DisableParallelToolUse = &sc.disablePar
			}
		} else if sc.disablePar && len(wireReq.Tools) > 0 {
			sc.toolChoice = wireToolChoice{
				Type:                   "auto",
				DisableParallelToolUse: &sc.disablePar,
			}
			wireReq.ToolChoice = &sc.toolChoice
		}
	}

	if openaiRequest.AnthropicExtra != nil {
		if trimmed := bytes.TrimSpace(openaiRequest.AnthropicExtra.Container); len(trimmed) > 0 {
			wireReq.Container = trimmed
		}
		if trimmed := bytes.TrimSpace(openaiRequest.AnthropicExtra.ContextManagement); len(trimmed) > 0 {
			wireReq.ContextManagement = trimmed
		}
		if !ep.vertexMode {
			if trimmed := bytes.TrimSpace(openaiRequest.AnthropicExtra.MCPServers); len(trimmed) > 0 {
				wireReq.MCPServers = trimmed
			}
		}
	}

	jb = provider.AcquireJSONBuffer()
	if _, err := jb.Encode(wireReq); err != nil {
		jb.Release()
		return nil, "", fmt.Errorf("failed to marshal Claude request: %w", err)
	}

	// Splice any custom RawExtra fields directly before the closing '}' without re-marshaling.
	if openaiRequest.AnthropicExtra != nil && len(openaiRequest.AnthropicExtra.RawExtra) > 0 {
		buf := jb.Buffer()
		cur := buf.Bytes()
		if len(cur) > 0 && cur[len(cur)-1] == '}' {
			buf.Truncate(len(cur) - 1)
			for k, v := range openaiRequest.AnthropicExtra.RawExtra {
				tk := strings.TrimSpace(k)
				tv := bytes.TrimSpace(v)
				if tk == "" || len(tv) == 0 {
					continue
				}
				keyJSON, kErr := json.Marshal(tk)
				if kErr != nil {
					jb.Release()
					return nil, "", fmt.Errorf("failed to marshal extra key %q: %w", tk, kErr)
				}
				_ = buf.WriteByte(',')
				_, _ = buf.Write(keyJSON)
				_ = buf.WriteByte(':')
				_, _ = buf.Write(tv)
			}
			_ = buf.WriteByte('}')
		}
	}

	return jb, stdModel, nil
}

// buildStaticClaudeHeaders constructs immutable pre-canonicalized http.Header maps
// shared read-only across concurrent Claude direct and Vertex requests when no
// per-request Anthropic-Beta or custom Anthropic-Version override is provided.
// Both oauth2.Transport and headerInjectingRoundTripper clone req before modifying
// headers, and provider.DoHTTPRequest clones req.Header when client.Jar != nil.
func buildStaticClaudeHeaders(vertexMode bool, apiKeyHeader []string) (syncHeaders, streamHeaders http.Header) {
	build := func(accept []string) http.Header {
		h := make(http.Header, 4)
		h["Content-Type"] = provider.HeaderContentTypeJSON
		h["Accept"] = accept
		h["Anthropic-Version"] = headerDefaultAnthropicVer
		if !vertexMode && len(apiKeyHeader) > 0 {
			h["X-Api-Key"] = apiKeyHeader
		}
		return h
	}
	return build(provider.HeaderAcceptJSON), build(provider.HeaderAcceptSSE)
}

type vertexURLCacheKey struct {
	model  string
	stream bool
}

func (ep *Endpoint) cachedVertexModelURL(stdModel string, stream bool) (*url.URL, error) {
	if ep.parsedVertexBaseURL == nil {
		return nil, fmt.Errorf("vertex base URL is not initialized")
	}
	key := vertexURLCacheKey{model: stdModel, stream: stream}
	if v, ok := ep.vertexURLCache.Load(key); ok {
		return v.(*url.URL), nil
	}
	u := *ep.parsedVertexBaseURL
	if stream {
		u.Path = ep.vertexModelPrefix + stdModel + ":streamRawPredict"
	} else {
		u.Path = ep.vertexModelPrefix + stdModel + ":rawPredict"
	}
	actual, _ := ep.vertexURLCache.LoadOrStore(key, &u)
	return actual.(*url.URL), nil
}

func (ep *Endpoint) buildDirectHTTPRequest(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	stdModel string,
	payload []byte,
	stream bool,
) (*http.Request, error) {
	var parsedURL *url.URL
	if ep.vertexMode {
		var err error
		parsedURL, err = ep.cachedVertexModelURL(stdModel, stream)
		if err != nil {
			return nil, err
		}
	} else {
		parsedURL = ep.parsedMessagesURL
		if parsedURL == nil {
			var err error
			parsedURL, err = url.Parse(ep.effectiveBaseURL() + "/v1/messages")
			if err != nil {
				return nil, fmt.Errorf("failed to parse messages URL: %w", err)
			}
		}
	}

	var headers http.Header
	if openaiRequest.AnthropicBeta == "" && (ep.vertexMode || openaiRequest.AnthropicVersion == "" || openaiRequest.AnthropicVersion == defaultAnthropicVersion) {
		if stream {
			headers = ep.staticStreamHeaders
		} else {
			headers = ep.staticSyncHeaders
		}
	}
	if headers == nil {
		headers = make(http.Header, 5)
		headers["Content-Type"] = provider.HeaderContentTypeJSON
		if stream {
			headers["Accept"] = provider.HeaderAcceptSSE
		} else {
			headers["Accept"] = provider.HeaderAcceptJSON
		}

		if !ep.vertexMode {
			if len(ep.apiKeyHeader) > 0 {
				headers["X-Api-Key"] = ep.apiKeyHeader
			}
			if ver := sanitizeHeaderValue(openaiRequest.AnthropicVersion); ver != "" {
				headers["Anthropic-Version"] = []string{ver}
			} else {
				headers["Anthropic-Version"] = headerDefaultAnthropicVer
			}
			if beta := sanitizeHeaderValue(openaiRequest.AnthropicBeta); beta != "" {
				headers["Anthropic-Beta"] = []string{beta}
			}
		} else {
			if ver := sanitizeHeaderValue(openaiRequest.AnthropicVersion); ver != "" {
				headers["Anthropic-Version"] = []string{ver}
			} else {
				headers["Anthropic-Version"] = headerDefaultAnthropicVer
			}
			if beta := FilterVertexSafeBetas(openaiRequest.AnthropicBeta); beta != "" {
				headers["Anthropic-Beta"] = []string{beta}
			}
		}
	}

	return provider.NewDirectHTTPRequestWithURL(ctx, http.MethodPost, parsedURL, payload, headers)
}
