package cohere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION         = "cohere"
	defaultBaseURL = "https://api.cohere.com/v2"
	pingModel      = "command-a-03-2025"
	defaultRerank  = "rerank-v4.0-fast"
	defaultEmbed   = "embed-v4.0"
	clientName     = "ogem"
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.RerankEndpoint         = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

type Endpoint struct {
	apiKey            string
	baseUrl           *url.URL
	client            *http.Client
	streamClient      *http.Client
	streamIdleTimeout time.Duration
	region            string
}

// Cohere v2 Chat API structures.
type cohereV2ChatRequest struct {
	Model            string              `json:"model"`
	Messages         []cohereV2Message   `json:"messages"`
	Tools            []cohereV2Tool      `json:"tools,omitempty"`
	ToolChoice       string              `json:"tool_choice,omitempty"`
	Thinking         *cohereV2Thinking   `json:"thinking,omitempty"`
	Stream           bool                `json:"stream,omitempty"`
	Temperature      *float32            `json:"temperature,omitempty"`
	MaxTokens        *int32              `json:"max_tokens,omitempty"`
	P                *float32            `json:"p,omitempty"`
	Seed             *int32              `json:"seed,omitempty"`
	StopSequences    []string            `json:"stop_sequences,omitempty"`
	FrequencyPenalty *float32            `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float32            `json:"presence_penalty,omitempty"`
	ResponseFormat   *cohereV2RespFormat `json:"response_format,omitempty"`
}

type cohereV2Thinking struct {
	Type        string `json:"type"`
	TokenBudget *int32 `json:"token_budget,omitempty"`
}

type cohereV2RespFormat struct {
	Type   string `json:"type"`
	Schema any    `json:"schema,omitempty"`
}

type cohereV2Message struct {
	Role       string             `json:"role"`
	Content    any                `json:"content,omitempty"`
	ToolCalls  []cohereV2ToolCall `json:"tool_calls,omitempty"`
	ToolCallID *string            `json:"tool_call_id,omitempty"`
}

type cohereV2Tool struct {
	Type     string              `json:"type"`
	Function cohereV2FunctionDef `json:"function"`
}

type cohereV2FunctionDef struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Parameters  any     `json:"parameters,omitempty"`
}

type cohereV2ToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function cohereV2FunctionCall `json:"function"`
}

type cohereV2FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type cohereV2ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`
}

type cohereV2UsageTokens struct {
	InputTokens  int32 `json:"input_tokens"`
	OutputTokens int32 `json:"output_tokens"`
}

type cohereV2Usage struct {
	BilledUnits cohereV2UsageTokens `json:"billed_units"`
	Tokens      cohereV2UsageTokens `json:"tokens"`
}

type cohereV2ChatResponse struct {
	ID           string `json:"id"`
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Role      string                `json:"role"`
		Content   []cohereV2ContentItem `json:"content"`
		ToolCalls []cohereV2ToolCall    `json:"tool_calls,omitempty"`
	} `json:"message"`
	Usage cohereV2Usage `json:"usage"`
}

type cohereV2StreamEvent struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Index   int32           `json:"index,omitempty"`
	Message string          `json:"message,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
	Delta   struct {
		FinishReason string         `json:"finish_reason,omitempty"`
		Usage        *cohereV2Usage `json:"usage,omitempty"`
		Message      *struct {
			Role    string `json:"role,omitempty"`
			Content *struct {
				Text     string `json:"text,omitempty"`
				Thinking string `json:"thinking,omitempty"`
			} `json:"content,omitempty"`
			ToolCalls *struct {
				ID       string `json:"id,omitempty"`
				Type     string `json:"type,omitempty"`
				Function *struct {
					Name      string `json:"name,omitempty"`
					Arguments string `json:"arguments,omitempty"`
				} `json:"function,omitempty"`
			} `json:"tool_calls,omitempty"`
		} `json:"message,omitempty"`
	} `json:"delta"`
}

// Cohere v2 Embed API structures.
type cohereV2EmbedRequest struct {
	Texts           []string `json:"texts"`
	Model           string   `json:"model"`
	InputType       string   `json:"input_type"`
	EmbeddingTypes  []string `json:"embedding_types,omitempty"`
	OutputDimension *int32   `json:"output_dimension,omitempty"`
	Truncate        string   `json:"truncate,omitempty"`
}

type cohereV2EmbedResponse struct {
	ID         string          `json:"id"`
	Embeddings json.RawMessage `json:"embeddings"`
	Meta       struct {
		BilledUnits struct {
			InputTokens int32 `json:"input_tokens"`
		} `json:"billed_units"`
		Tokens struct {
			InputTokens int32 `json:"input_tokens"`
		} `json:"tokens"`
	} `json:"meta"`
}

// Cohere v2 Rerank API structures.
type cohereV2RerankRequest struct {
	Model           string   `json:"model"`
	Query           string   `json:"query"`
	Documents       []string `json:"documents"`
	TopN            *int32   `json:"top_n,omitempty"`
	MaxTokensPerDoc *int32   `json:"max_tokens_per_doc,omitempty"`
}

type cohereV2RerankResponse struct {
	ID      string `json:"id"`
	Results []struct {
		Index          int32   `json:"index"`
		RelevanceScore float64 `json:"relevance_score"`
	} `json:"results"`
	Meta struct {
		BilledUnits struct {
			SearchUnits int32 `json:"search_units"`
		} `json:"billed_units"`
	} `json:"meta"`
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (p *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if p == nil {
		return
	}
	if client != nil && p.client != client {
		provider.CloseIdleConnectionsIfDedicated(p.client)
		p.client = client
	}
	if streamClient != nil && p.streamClient != streamClient {
		provider.CloseIdleConnectionsIfDedicated(p.streamClient)
		p.streamClient = streamClient
	}
}

func NewEndpoint(region string, baseUrl string, apiKey string) (*Endpoint, error) {
	if baseUrl == "" {
		baseUrl = defaultBaseURL
	}

	parsedBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}
	if parsedBaseUrl.Scheme != "http" && parsedBaseUrl.Scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}

	return &Endpoint{
		region:            region,
		apiKey:            apiKey,
		baseUrl:           parsedBaseUrl,
		client:            provider.NewHTTPClient(),
		streamClient:      provider.NewStreamHTTPClient(),
		streamIdleTimeout: provider.DefaultStreamIdleTimeout,
	}, nil
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	u := *p.baseUrl
	trimmedPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(trimmedPath, "/v2") {
		trimmedPath += "/v2"
	}
	u.Path = trimmedPath
	u.RawPath = ""
	return url.JoinPath(u.String(), elem...)
}

func (p *Endpoint) setHeaders(req *http.Request, accept string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("X-Client-Name", clientName)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
}

func buildCohereV2ChatRequest(openaiRequest *openai.ChatCompletionRequest, stream bool) *cohereV2ChatRequest {
	maxTokens := openaiRequest.MaxTokens
	if openaiRequest.MaxCompletionTokens != nil {
		maxTokens = openaiRequest.MaxCompletionTokens
	}

	req := &cohereV2ChatRequest{
		Model:            openaiRequest.Model,
		Stream:           stream,
		Temperature:      openaiRequest.Temperature,
		MaxTokens:        maxTokens,
		P:                openaiRequest.TopP,
		Seed:             openaiRequest.Seed,
		FrequencyPenalty: openaiRequest.FrequencyPenalty,
		PresencePenalty:  openaiRequest.PresencePenalty,
		Messages:         make([]cohereV2Message, 0, len(openaiRequest.Messages)),
	}

	if openaiRequest.StopSequences != nil {
		req.StopSequences = openaiRequest.StopSequences.Sequences
	}

	if openaiRequest.Thinking != nil {
		switch strings.ToLower(strings.TrimSpace(openaiRequest.Thinking.Type)) {
		case "enabled", "adaptive":
			th := &cohereV2Thinking{Type: "enabled"}
			if openaiRequest.Thinking.BudgetTokens != nil && *openaiRequest.Thinking.BudgetTokens > 0 {
				budget := *openaiRequest.Thinking.BudgetTokens
				th.TokenBudget = &budget
			}
			req.Thinking = th
		case "disabled":
			req.Thinking = &cohereV2Thinking{Type: "disabled"}
		}
	}

	if openaiRequest.ToolChoice != nil {
		if openaiRequest.ToolChoice.Value != nil {
			switch strings.ToLower(strings.TrimSpace(string(*openaiRequest.ToolChoice.Value))) {
			case "required":
				req.ToolChoice = "REQUIRED"
			case "none":
				req.ToolChoice = "NONE"
			}
		} else if openaiRequest.ToolChoice.Struct != nil && openaiRequest.ToolChoice.Struct.Function != nil && strings.TrimSpace(openaiRequest.ToolChoice.Struct.Function.Name) != "" {
			req.ToolChoice = "REQUIRED"
		}
	}

	if openaiRequest.ResponseFormat != nil {
		switch openaiRequest.ResponseFormat.Type {
		case "json_object":
			req.ResponseFormat = &cohereV2RespFormat{Type: "json_object"}
		case "json_schema":
			rf := &cohereV2RespFormat{Type: "json_object"}
			if openaiRequest.ResponseFormat.JsonSchema != nil && openaiRequest.ResponseFormat.JsonSchema.Schema != nil {
				rf.Schema = openaiRequest.ResponseFormat.JsonSchema.Schema
			}
			req.ResponseFormat = rf
		}
	}

	for _, msg := range openaiRequest.Messages {
		cMsg := cohereV2Message{
			Role:       msg.Role,
			ToolCallID: msg.ToolCallId,
		}
		if msg.Content != nil {
			if msg.Content.String != nil {
				cMsg.Content = *msg.Content.String
			} else if len(msg.Content.Parts) > 0 {
				hasImage := false
				for _, part := range msg.Content.Parts {
					if (part.Type == "image_url" || part.Type == "image") && part.GetImageURL() != nil {
						hasImage = true
						break
					}
				}
				if hasImage {
					blocks := make([]map[string]any, 0, len(msg.Content.Parts))
					for _, part := range msg.Content.Parts {
						if (part.Type == "image_url" || part.Type == "image") && part.GetImageURL() != nil {
							img := part.GetImageURL()
							imgObj := map[string]any{"url": img.URL}
							if img.Detail != "" {
								imgObj["detail"] = img.Detail
							}
							blocks = append(blocks, map[string]any{
								"type":      "image_url",
								"image_url": imgObj,
							})
						} else if part.HasText() {
							blocks = append(blocks, map[string]any{
								"type": "text",
								"text": part.GetText(),
							})
						}
					}
					cMsg.Content = blocks
				} else {
					var sb strings.Builder
					for _, part := range msg.Content.Parts {
						if part.HasText() {
							sb.WriteString(part.GetText())
						}
					}
					cMsg.Content = sb.String()
				}
			}
		}
		if len(msg.ToolCalls) > 0 {
			cMsg.ToolCalls = make([]cohereV2ToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				if tc.Function == nil {
					continue
				}
				tcType := tc.Type
				if tcType == "" {
					tcType = "function"
				}
				cMsg.ToolCalls = append(cMsg.ToolCalls, cohereV2ToolCall{
					ID:   tc.Id,
					Type: tcType,
					Function: cohereV2FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
		}
		req.Messages = append(req.Messages, cMsg)
	}

	if len(openaiRequest.Tools) > 0 {
		req.Tools = make([]cohereV2Tool, len(openaiRequest.Tools))
		for i, tool := range openaiRequest.Tools {
			toolType := tool.Type
			if toolType == "" {
				toolType = "function"
			}
			req.Tools[i] = cohereV2Tool{
				Type: toolType,
				Function: cohereV2FunctionDef{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  tool.Function.Parameters,
				},
			}
		}
	}

	return req
}

func cohereUsageToOpenAI(u cohereV2Usage) openai.Usage {
	inTok := u.Tokens.InputTokens
	outTok := u.Tokens.OutputTokens
	if inTok == 0 && outTok == 0 {
		inTok = u.BilledUnits.InputTokens
		outTok = u.BilledUnits.OutputTokens
	}
	return openai.Usage{
		PromptTokens:     inTok,
		CompletionTokens: outTok,
		TotalTokens:      inTok + outTok,
	}
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	cohereRequest := buildCohereV2ChatRequest(openaiRequest, false)

	jsonData, err := json.Marshal(cohereRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	p.setHeaders(httpRequest, "")

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var cohereResponse cohereV2ChatResponse
	if err := json.Unmarshal(body, &cohereResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	var textBuilder strings.Builder
	var thinkingBuilder strings.Builder
	for _, item := range cohereResponse.Message.Content {
		switch item.Type {
		case "thinking":
			thinkingBuilder.WriteString(item.Thinking)
		default:
			textBuilder.WriteString(item.Text)
		}
	}

	msg := openai.Message{
		Role: "assistant",
	}
	if textBuilder.Len() > 0 || len(cohereResponse.Message.ToolCalls) == 0 {
		text := textBuilder.String()
		msg.Content = &openai.MessageContent{String: &text}
	}
	if thinkingBuilder.Len() > 0 {
		thinking := thinkingBuilder.String()
		msg.ReasoningContent = &thinking
	}
	if len(cohereResponse.Message.ToolCalls) > 0 {
		msg.ToolCalls = make([]openai.ToolCall, len(cohereResponse.Message.ToolCalls))
		for i, tc := range cohereResponse.Message.ToolCalls {
			tcType := tc.Type
			if tcType == "" {
				tcType = "function"
			}
			msg.ToolCalls[i] = openai.ToolCall{
				Id:   tc.ID,
				Type: tcType,
				Function: &openai.FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			}
		}
	}

	return &openai.ChatCompletionResponse{
		Id:      cohereResponse.ID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   openaiRequest.Model,
		Choices: []openai.Choice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: convertCohereFinishReason(cohereResponse.FinishReason),
			},
		},
		Usage: cohereUsageToOpenAI(cohereResponse.Usage),
	}, nil
}

func (p *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		cohereRequest := buildCohereV2ChatRequest(openaiRequest, true)
		jsonData, err := json.Marshal(cohereRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.endpointURL("chat")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
			return
		}

		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
		if err != nil {
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}
		p.setHeaders(httpRequest, "text/event-stream")

		httpResponse, err := p.streamClient.Do(httpRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to send request: %w", err)
			return
		}
		defer func() { _ = httpResponse.Body.Close() }()

		if err := provider.CheckHTTPStatus(httpResponse); err != nil {
			provider.DrainAndClose(httpResponse.Body)
			errorCh <- err
			return
		}

		p.streamCohereV2SSE(ctx, httpResponse, openaiRequest.Model, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

type cohereIdleReadCloser struct {
	ctx       context.Context
	rc        io.ReadCloser
	timeout   time.Duration
	closeOnce sync.Once
	timedOut  atomic.Bool
}

func newCohereIdleReadCloser(ctx context.Context, rc io.ReadCloser, timeout time.Duration) *cohereIdleReadCloser {
	if ctx == nil {
		ctx = context.Background()
	}
	return &cohereIdleReadCloser{
		ctx:     ctx,
		rc:      rc,
		timeout: timeout,
	}
}

func (r *cohereIdleReadCloser) Close() error {
	var err error
	r.closeOnce.Do(func() {
		err = r.rc.Close()
	})
	return err
}

func (r *cohereIdleReadCloser) Read(p []byte) (int, error) {
	if r.timedOut.Load() {
		return 0, provider.ErrStreamIdleTimeout
	}
	if err := r.ctx.Err(); err != nil {
		_ = r.Close()
		return 0, err
	}

	var (
		mu       sync.Mutex
		finished bool
		fired    = make(chan struct{})
	)
	timer := time.AfterFunc(r.timeout, func() {
		defer close(fired)
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		r.timedOut.Store(true)
		mu.Unlock()
		_ = r.Close()
	})

	var (
		ctxFired chan struct{}
		stopCtx  func() bool
	)
	if r.ctx.Done() != nil {
		ctxFired = make(chan struct{})
		stopCtx = context.AfterFunc(r.ctx, func() {
			defer close(ctxFired)
			mu.Lock()
			if finished {
				mu.Unlock()
				return
			}
			mu.Unlock()
			_ = r.Close()
		})
	}

	n, err := r.rc.Read(p)

	mu.Lock()
	finished = true
	mu.Unlock()

	if !timer.Stop() {
		<-fired
	}
	if stopCtx != nil && !stopCtx() {
		<-ctxFired
	}

	if r.timedOut.Load() && (err != nil || n == 0) {
		return n, provider.ErrStreamIdleTimeout
	}
	return n, err
}

func extractCohereInlineError(ev cohereV2StreamEvent) string {
	trimmedErr := bytes.TrimSpace(ev.Error)
	if len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, []byte("null")) {
		var errObj struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(trimmedErr, &errObj); err == nil && strings.TrimSpace(errObj.Message) != "" {
			return strings.TrimSpace(errObj.Message)
		}
		var errStr string
		if err := json.Unmarshal(trimmedErr, &errStr); err == nil && strings.TrimSpace(errStr) != "" {
			return strings.TrimSpace(errStr)
		}
		return string(trimmedErr)
	}
	if strings.TrimSpace(ev.Message) != "" {
		return strings.TrimSpace(ev.Message)
	}
	return "unknown stream error"
}

func (p *Endpoint) streamCohereV2SSE(
	ctx context.Context,
	httpResponse *http.Response,
	model string,
	responseCh chan<- *openai.ChatCompletionStreamResponse,
	errorCh chan<- error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	idleTimeout := p.streamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = provider.DefaultStreamIdleTimeout
	}
	idleReader := newCohereIdleReadCloser(ctx, httpResponse.Body, idleTimeout)
	defer func() { _ = idleReader.Close() }()

	scanner, releaseScanner := provider.NewPooledSSEScanner(idleReader)
	defer releaseScanner()
	streamID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	created := time.Now().Unix()

	var (
		currentEvent  string
		sawMessageEnd bool
		toolCallIdx   int32
		blockToTCIdx  = make(map[int32]int32)
	)

	send := func(chunk *openai.ChatCompletionStreamResponse) bool {
		select {
		case responseCh <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}

		var data string
		switch {
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimPrefix(line, "data:")
		default:
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var ev cohereV2StreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			if strings.EqualFold(currentEvent, "error") {
				errorCh <- fmt.Errorf("cohere stream error: %s", data)
				return
			}
			continue
		}

		hasErrField := len(bytes.TrimSpace(ev.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(ev.Error), []byte("null"))
		if ev.Type == "error" || strings.EqualFold(currentEvent, "error") || hasErrField {
			errorCh <- fmt.Errorf("cohere stream error: %s", extractCohereInlineError(ev))
			return
		}

		switch ev.Type {
		case "message-start":
			if ev.ID != "" {
				streamID = ev.ID
			}
			role := "assistant"
			if !send(&openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   model,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{Role: &role},
					},
				},
			}) {
				return
			}
		case "content-delta":
			if ev.Delta.Message == nil || ev.Delta.Message.Content == nil {
				continue
			}
			delta := openai.MessageDelta{}
			if ev.Delta.Message.Content.Text != "" {
				text := ev.Delta.Message.Content.Text
				delta.Content = &text
			}
			if ev.Delta.Message.Content.Thinking != "" {
				thinking := ev.Delta.Message.Content.Thinking
				delta.ReasoningContent = &thinking
			}
			if delta.Content == nil && delta.ReasoningContent == nil {
				continue
			}
			if !send(&openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   model,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: delta,
					},
				},
			}) {
				return
			}
		case "tool-call-start":
			if ev.Delta.Message == nil || ev.Delta.Message.ToolCalls == nil {
				continue
			}
			tc := ev.Delta.Message.ToolCalls
			idx := toolCallIdx
			toolCallIdx++
			blockToTCIdx[ev.Index] = idx
			tcType := tc.Type
			if tcType == "" {
				tcType = "function"
			}
			tcID := tc.ID
			var fn *openai.FunctionCall
			if tc.Function != nil {
				fn = &openai.FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				}
			}
			if !send(&openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   model,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{
								{
									Index:    &idx,
									Id:       &tcID,
									Type:     &tcType,
									Function: fn,
								},
							},
						},
					},
				},
			}) {
				return
			}
		case "tool-call-delta":
			if ev.Delta.Message == nil || ev.Delta.Message.ToolCalls == nil || ev.Delta.Message.ToolCalls.Function == nil {
				continue
			}
			idx, ok := blockToTCIdx[ev.Index]
			if !ok {
				if toolCallIdx > 0 {
					idx = toolCallIdx - 1
				} else {
					idx = 0
				}
			}
			if !send(&openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   model,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{
								{
									Index: &idx,
									Function: &openai.FunctionCall{
										Arguments: ev.Delta.Message.ToolCalls.Function.Arguments,
									},
								},
							},
						},
					},
				},
			}) {
				return
			}
		case "message-end":
			sawMessageEnd = true
			finishReason := convertCohereFinishReason(ev.Delta.FinishReason)
			var usage *openai.Usage
			if ev.Delta.Usage != nil {
				u := cohereUsageToOpenAI(*ev.Delta.Usage)
				usage = &u
			}
			if !send(&openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   model,
				Choices: []openai.ChoiceDelta{
					{
						Index:        0,
						Delta:        openai.MessageDelta{},
						FinishReason: &finishReason,
					},
				},
				Usage: usage,
			}) {
				return
			}
		}
	}

	if ctx.Err() != nil {
		return
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, provider.ErrStreamIdleTimeout) {
			errorCh <- fmt.Errorf("%w: no data received for %s", provider.ErrStreamIdleTimeout, idleTimeout)
		} else {
			errorCh <- fmt.Errorf("error reading stream: %w", err)
		}
		return
	}
	if !sawMessageEnd {
		errorCh <- fmt.Errorf("%w: Cohere stream ended without message-end", provider.ErrStreamTruncated)
	}
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	model := embeddingRequest.Model
	if model == "" {
		model = defaultEmbed
	}

	cohereRequest := &cohereV2EmbedRequest{
		Texts:           embeddingRequest.Input,
		Model:           model,
		InputType:       "search_document",
		EmbeddingTypes:  []string{"float"},
		OutputDimension: embeddingRequest.Dimensions,
		Truncate:        "END",
	}

	jsonData, err := json.Marshal(cohereRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("embed")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	p.setHeaders(httpRequest, "")

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var cohereResponse cohereV2EmbedResponse
	if err := json.Unmarshal(body, &cohereResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	vectors, err := parseCohereEmbeddings(cohereResponse.Embeddings)
	if err != nil {
		return nil, fmt.Errorf("failed to decode embeddings: %w", err)
	}

	embeddingObjects := make([]openai.EmbeddingObject, len(vectors))
	for i, embedding := range vectors {
		embeddingObjects[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: embedding,
			Index:     int32(i),
		}
	}

	inputTokens := cohereResponse.Meta.Tokens.InputTokens
	if inputTokens == 0 {
		inputTokens = cohereResponse.Meta.BilledUnits.InputTokens
	}

	out := &openai.EmbeddingResponse{
		Object: "list",
		Data:   embeddingObjects,
		Model:  model,
		Usage: openai.EmbeddingUsage{
			PromptTokens: inputTokens,
			TotalTokens:  inputTokens,
		},
	}
	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		out.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}
	return out, nil
}

func parseCohereEmbeddings(raw json.RawMessage) ([][]float32, error) {
	// Cohere v2 returns {"float": [[...], ...]}.
	var v2 struct {
		Float [][]float32 `json:"float"`
	}
	if err := json.Unmarshal(raw, &v2); err == nil && v2.Float != nil {
		return v2.Float, nil
	}
	// Fallback for v1-style [[...], ...].
	var v1 [][]float32
	if err := json.Unmarshal(raw, &v1); err != nil {
		return nil, err
	}
	return v1, nil
}

// Rerank implements provider.RerankEndpoint using Cohere's /v2/rerank endpoint.
func (p *Endpoint) Rerank(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("rerank request is required")
	}
	model := req.Model
	if model == "" {
		model = defaultRerank
	}

	docs := make([]string, len(req.Documents))
	for i, doc := range req.Documents {
		docs[i] = doc.Text
	}

	cohereReq := &cohereV2RerankRequest{
		Model:           model,
		Query:           req.Query,
		Documents:       docs,
		TopN:            req.TopN,
		MaxTokensPerDoc: req.MaxTokensPerDoc,
	}

	jsonData, err := json.Marshal(cohereReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal rerank request: %w", err)
	}

	endpointPath, err := p.endpointURL("rerank")
	if err != nil {
		return nil, fmt.Errorf("failed to build rerank endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create rerank request: %w", err)
	}
	p.setHeaders(httpRequest, "")

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send rerank request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read rerank response: %w", err)
	}

	var cohereResp cohereV2RerankResponse
	if err := json.Unmarshal(body, &cohereResp); err != nil {
		return nil, fmt.Errorf("failed to decode rerank response: %w", err)
	}

	returnDocs := req.ReturnDocuments != nil && *req.ReturnDocuments
	results := make([]openai.RerankResult, len(cohereResp.Results))
	for i, item := range cohereResp.Results {
		res := openai.RerankResult{
			Index:          item.Index,
			RelevanceScore: item.RelevanceScore,
		}
		if returnDocs && int(item.Index) >= 0 && int(item.Index) < len(req.Documents) {
			docCopy := req.Documents[item.Index]
			res.Document = &docCopy
		}
		results[i] = res
	}

	var usage *openai.Usage
	if cohereResp.Meta.BilledUnits.SearchUnits > 0 {
		su := cohereResp.Meta.BilledUnits.SearchUnits
		usage = &openai.Usage{
			PromptTokens: su,
			TotalTokens:  su,
		}
	}

	return &openai.RerankResponse{
		ID:      cohereResp.ID,
		Object:  "list",
		Model:   model,
		Results: results,
		Usage:   usage,
	}, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by Cohere provider")
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by Cohere provider")
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Cohere provider")
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Cohere provider")
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by Cohere provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Cohere provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Cohere provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Cohere provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Cohere provider")
}

func (p *Endpoint) Provider() string {
	return "cohere"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	maxTokens := int32(1)
	payload := &cohereV2ChatRequest{
		Model:     pingModel,
		MaxTokens: &maxTokens,
		Messages:  []cohereV2Message{{Role: "user", Content: "ping"}},
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal ping request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat")
	if err != nil {
		return 0, fmt.Errorf("failed to build ping path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	p.setHeaders(req, "")

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(p.client)
	provider.CloseIdleConnectionsIfDedicated(p.streamClient)
	return nil
}

func convertCohereFinishReason(cohereReason string) string {
	switch strings.ToUpper(cohereReason) {
	case "COMPLETE":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "TOOL_CALL":
		return "tool_calls"
	case "ERROR", "ERROR_TOXIC":
		return "content_filter"
	default:
		return "stop"
	}
}
