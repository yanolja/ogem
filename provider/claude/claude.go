package claude

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

// A unique identifier for the Claude provider
const (
	REGION                = "claude"
	pingModel             = "claude-haiku-5-5"
	minThinkingBudget     = int64(1024)
	defaultThinkingBudget = int64(4096)
	defaultOutputHeadroom = int64(4096)
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

type anthropicClient interface {
	New(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error)
	NewStreaming(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion]
}

type Endpoint struct {
	client          anthropicClient
	imageDownloader *image.Downloader
}

func NewEndpoint(apiKey string) (*Endpoint, error) {
	client := anthropic.NewClient(
		option.WithAPIKey(apiKey),
		option.WithHTTPClient(provider.NewHTTPClient()),
	)
	return &Endpoint{client: &client.Messages}, nil
}

func (ep *Endpoint) SetImageDownloader(downloader *image.Downloader) {
	ep.imageDownloader = downloader
}

func (ep *Endpoint) withImageBudget(ctx context.Context) context.Context {
	if ep.imageDownloader != nil && image.BudgetFromContext(ctx) == nil {
		return image.WithBudget(ctx, ep.imageDownloader.NewRequestBudget())
	}
	return ctx
}

func toAnthropicRole(role string) (anthropic.MessageParamRole, error) {
	switch strings.ToLower(role) {
	case "user", "tool", "function":
		return anthropic.MessageParamRoleUser, nil
	case "assistant":
		return anthropic.MessageParamRoleAssistant, nil
	default:
		return "", fmt.Errorf("unsupported message role for Claude: %s", role)
	}
}

func (ep *Endpoint) processImageURL(ctx context.Context, imageURL *openai.ImageURL, cacheControl *openai.CacheControl) (anthropic.ContentBlockParamUnion, error) {
	if ep.imageDownloader == nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image downloader is not configured")
	}
	if imageURL == nil || strings.TrimSpace(imageURL.URL) == "" {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image url is required")
	}

	imageData, err := ep.imageDownloader.Download(ctx, imageURL.URL)
	if err != nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("failed to process image: %w", err)
	}
	if !image.IsImageMimeType(imageData.MimeType) {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("invalid image format: %s", imageData.MimeType)
	}

	base64Data := base64.StdEncoding.EncodeToString(imageData.Data)
	block := anthropic.NewImageBlockBase64(imageData.MimeType, base64Data)
	if isEphemeralCacheControl(cacheControl) && block.OfImage != nil {
		block.OfImage.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	return block, nil
}

func isEphemeralCacheControl(cc *openai.CacheControl) bool {
	return cc != nil && strings.EqualFold(cc.Type, "ephemeral")
}

func (ep *Endpoint) toClaudeMessageBlocks(ctx context.Context, message openai.Message, toolMap map[string]string) ([]anthropic.ContentBlockParamUnion, error) {
	if message.Role == "tool" {
		if message.Content == nil || message.Content.String == nil {
			return nil, fmt.Errorf("tool message must contain a string content")
		}
		if message.ToolCallId == nil {
			return nil, fmt.Errorf("tool message must contain the corresponding tool call ID")
		}
		return []anthropic.ContentBlockParamUnion{
			anthropic.NewToolResultBlock(*message.ToolCallId, *message.Content.String, false),
		}, nil
	}
	if message.Role == "function" {
		if message.Content == nil || message.Content.String == nil {
			return nil, fmt.Errorf("function message must contain a string content")
		}
		if message.Name == nil {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		toolId, exists := toolMap[*message.Name]
		if !exists {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		return []anthropic.ContentBlockParamUnion{
			anthropic.NewToolResultBlock(toolId, *message.Content.String, false),
		}, nil
	}

	var blocks []anthropic.ContentBlockParamUnion
	if message.Content != nil {
		if message.Content.String != nil {
			blocks = append(blocks, anthropic.NewTextBlock(*message.Content.String))
		} else if len(message.Content.Parts) > 0 {
			for _, part := range message.Content.Parts {
				if part.HasText() {
					tb := anthropic.NewTextBlock(part.GetText())
					if isEphemeralCacheControl(part.CacheControl) && tb.OfText != nil {
						tb.OfText.CacheControl = anthropic.NewCacheControlEphemeralParam()
					}
					blocks = append(blocks, tb)
				} else if imgURL := part.GetImageURL(); imgURL != nil {
					imgBlock, err := ep.processImageURL(ctx, imgURL, part.CacheControl)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, imgBlock)
				} else {
					return nil, fmt.Errorf("unsupported content part type: %s", part.Type)
				}
			}
		}
	}

	if len(message.ToolCalls) > 0 {
		for _, toolCall := range message.ToolCalls {
			if toolCall.Function == nil {
				return nil, fmt.Errorf("tool call %s missing function definition", toolCall.Id)
			}
			arguments, err := utils.JsonToMap(toolCall.Function.Arguments)
			if err != nil {
				return nil, fmt.Errorf("failed to parse tool call arguments: %w", err)
			}
			blocks = append(blocks, anthropic.NewToolUseBlock(toolCall.Id, arguments, toolCall.Function.Name))
		}
	}

	if message.FunctionCall != nil {
		arguments, err := utils.JsonToMap(message.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("failed to parse function call arguments: %w", err)
		}
		toolID := toolMap[message.FunctionCall.Name]
		blocks = append(blocks, anthropic.NewToolUseBlock(toolID, arguments, message.FunctionCall.Name))
	}

	if len(blocks) == 0 && message.Refusal != nil {
		blocks = append(blocks, anthropic.NewTextBlock(*message.Refusal))
	}

	if len(blocks) == 0 {
		return nil, fmt.Errorf("message must contain content, tool_calls, function_call, or refusal")
	}
	return blocks, nil
}

func (ep *Endpoint) toClaudeParams(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*anthropic.MessageNewParams, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	ctx = ep.withImageBudget(ctx)

	messages, err := ep.toClaudeMessages(ctx, openaiRequest.Messages)
	if err != nil {
		return nil, err
	}

	stdModel := standardizeModelName(openaiRequest.Model)
	params := &anthropic.MessageNewParams{
		Model:    stdModel,
		Messages: messages,
	}

	hasExplicitCap := false
	if openaiRequest.MaxTokens != nil {
		params.MaxTokens = int64(*openaiRequest.MaxTokens)
		hasExplicitCap = true
	}
	if openaiRequest.MaxCompletionTokens != nil {
		params.MaxTokens = int64(*openaiRequest.MaxCompletionTokens)
		hasExplicitCap = true
	}
	if hasExplicitCap && params.MaxTokens <= 0 {
		return nil, fmt.Errorf("max_tokens must be positive, got %d", params.MaxTokens)
	}
	if !hasExplicitCap {
		params.MaxTokens = defaultMaxTokensForModel(stdModel)
	}

	if openaiRequest.StopSequences != nil {
		params.StopSequences = openaiRequest.StopSequences.Sequences
	}
	if openaiRequest.Temperature != nil {
		params.Temperature = anthropic.Float(float64(*openaiRequest.Temperature))
	}
	if openaiRequest.TopP != nil {
		params.TopP = anthropic.Float(float64(*openaiRequest.TopP))
	}

	// Forward extended thinking / reasoning effort configuration.
	if err := applyThinkingConfig(params, openaiRequest, stdModel, hasExplicitCap); err != nil {
		return nil, err
	}

	systemMessage, err := ep.toClaudeSystemMessage(ctx, openaiRequest)
	if err != nil {
		return nil, err
	}
	if len(systemMessage) > 0 {
		params.System = systemMessage
	}

	// Apply request-level prompt cache control breakpoint if requested.
	if isEphemeralCacheControl(openaiRequest.CacheControl) {
		if len(params.System) > 0 {
			params.System[len(params.System)-1].CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		if len(params.Messages) > 0 {
			lastMsg := &params.Messages[len(params.Messages)-1]
			if len(lastMsg.Content) > 0 {
				lastBlock := &lastMsg.Content[len(lastMsg.Content)-1]
				if lastBlock.OfText != nil {
					lastBlock.OfText.CacheControl = anthropic.NewCacheControlEphemeralParam()
				} else if lastBlock.OfImage != nil {
					lastBlock.OfImage.CacheControl = anthropic.NewCacheControlEphemeralParam()
				}
			}
		}
	}

	if openaiRequest.Tools != nil {
		tools, err := toClaudeToolParams(openaiRequest.Tools)
		if err != nil {
			return nil, err
		}
		params.Tools = tools
	}
	if openaiRequest.Functions != nil {
		tools, err := toClaudeToolParamsFromFunctions(openaiRequest.Functions)
		if err != nil {
			return nil, err
		}
		params.Tools = tools
	}
	if openaiRequest.ToolChoice != nil {
		toolChoice, err := toClaudeToolChoice(openaiRequest.ToolChoice)
		if err != nil {
			return nil, err
		}
		params.ToolChoice = toolChoice
	}

	return params, nil
}

func defaultMaxTokensForModel(model string) int64 {
	if strings.Contains(model, "claude-3-") && !strings.Contains(model, "3-5") && !strings.Contains(model, "3.5") {
		return 4096
	}
	return 8192
}

func maxOutputTokensForModel(model string) int64 {
	lower := strings.ToLower(model)
	switch {
	case strings.Contains(lower, "claude-fable-5-2"), strings.Contains(lower, "claude-opus-5-5"):
		return 128000
	case strings.Contains(lower, "claude-3-") && !strings.Contains(lower, "3-5") && !strings.Contains(lower, "3.5") && !strings.Contains(lower, "3-7") && !strings.Contains(lower, "3.7"):
		return 4096
	case strings.Contains(lower, "claude-3-5"), strings.Contains(lower, "claude-3.5"):
		return 8192
	default:
		return 64000
	}
}

func applyThinkingConfig(params *anthropic.MessageNewParams, req *openai.ChatCompletionRequest, model string, hasExplicitCap bool) error {
	if req.Thinking != nil {
		switch strings.ToLower(req.Thinking.Type) {
		case "enabled":
			return applyEnabledThinking(params, req.Thinking.BudgetTokens, model, hasExplicitCap)
		case "disabled":
			params.Thinking = anthropic.ThinkingConfigParamUnion{
				OfDisabled: &anthropic.ThinkingConfigDisabledParam{},
			}
		}
		return nil
	}

	if req.ReasoningEffort != nil {
		var desiredBudget int64
		switch strings.ToLower(strings.TrimSpace(*req.ReasoningEffort)) {
		case "low":
			desiredBudget = 2048
		case "medium":
			desiredBudget = 8192
		case "high":
			desiredBudget = 16384
		default:
			return nil
		}
		return applyClampedThinkingBudget(params, desiredBudget, model, hasExplicitCap)
	}

	return nil
}

func applyEnabledThinking(params *anthropic.MessageNewParams, explicitBudget *int32, model string, hasExplicitCap bool) error {
	if explicitBudget == nil {
		return applyClampedThinkingBudget(params, defaultThinkingBudget, model, hasExplicitCap)
	}

	budget := int64(*explicitBudget)
	if budget < minThinkingBudget {
		return fmt.Errorf("thinking.budget_tokens must be at least %d, got %d", minThinkingBudget, budget)
	}
	if hasExplicitCap {
		if budget >= params.MaxTokens {
			return fmt.Errorf("thinking.budget_tokens (%d) must be less than max_tokens (%d)", budget, params.MaxTokens)
		}
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
		return nil
	}

	modelMax := maxOutputTokensForModel(model)
	if budget >= modelMax {
		return fmt.Errorf("thinking.budget_tokens (%d) must be less than model max output tokens (%d)", budget, modelMax)
	}
	params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
	if params.MaxTokens <= budget {
		params.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
	}
	return nil
}

func applyClampedThinkingBudget(params *anthropic.MessageNewParams, desiredBudget int64, model string, hasExplicitCap bool) error {
	if hasExplicitCap {
		if params.MaxTokens <= minThinkingBudget {
			return fmt.Errorf("max_tokens must exceed minimum thinking budget (%d)", minThinkingBudget)
		}
		budget := min(desiredBudget, params.MaxTokens-1)
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
		return nil
	}

	modelMax := maxOutputTokensForModel(model)
	budget := min(desiredBudget, modelMax-1)
	params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
	if params.MaxTokens <= budget {
		params.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
	}
	return nil
}

func (ep *Endpoint) toClaudeMessages(ctx context.Context, messages []openai.Message) ([]anthropic.MessageParam, error) {
	ctx = ep.withImageBudget(ctx)
	claudeMessages := make([]anthropic.MessageParam, 0, len(messages))
	toolMap := make(map[string]string)

	for index, message := range messages {
		if message.Role == "system" {
			continue
		}

		if message.FunctionCall != nil {
			toolMap[message.FunctionCall.Name] = fmt.Sprintf("call-%s-%d", message.FunctionCall.Name, index)
		}

		claudeMessage, err := ep.toClaudeMessage(ctx, message, toolMap)
		if err != nil {
			return nil, err
		}
		if claudeMessage != nil {
			claudeMessages = append(claudeMessages, *claudeMessage)
		}
	}

	return claudeMessages, nil
}

func (ep *Endpoint) toClaudeMessage(ctx context.Context, openaiMessage openai.Message, toolMap map[string]string) (*anthropic.MessageParam, error) {
	role, err := toAnthropicRole(openaiMessage.Role)
	if err != nil {
		return nil, err
	}

	blocks, err := ep.toClaudeMessageBlocks(ctx, openaiMessage, toolMap)
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, nil
	}

	return &anthropic.MessageParam{
		Role:    role,
		Content: blocks,
	}, nil
}

func (ep *Endpoint) toClaudeSystemMessage(ctx context.Context, openAiRequest *openai.ChatCompletionRequest) ([]anthropic.TextBlockParam, error) {
	var textBlocks []anthropic.TextBlockParam
	for _, message := range openAiRequest.Messages {
		if message.Role != "system" {
			continue
		}
		blocks, err := ep.toClaudeMessageBlocks(ctx, message, nil)
		if err != nil {
			return nil, err
		}
		for _, block := range blocks {
			if block.OfText != nil {
				textBlocks = append(textBlocks, *block.OfText)
			}
		}
	}
	if len(textBlocks) == 0 {
		return nil, nil
	}
	return textBlocks, nil
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	claudeParams, err := ep.toClaudeParams(ctx, openaiRequest)
	if err != nil {
		return nil, err
	}

	claudeResponse, err := ep.client.New(ctx, *claudeParams)
	if err != nil {
		return nil, err
	}

	openaiResponse, err := toOpenAiResponse(claudeResponse)
	if err != nil {
		return nil, err
	}

	return openai.FinalizeResponse(ep.Provider(), ep.Region(), openaiRequest.Model, openaiResponse), nil
}

func (ep *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		claudeParams, err := ep.toClaudeParams(ctx, openaiRequest)
		if err != nil {
			errorCh <- err
			return
		}

		stream := ep.client.NewStreaming(ctx, *claudeParams)
		if stream == nil {
			errorCh <- fmt.Errorf("failed to initialize Claude stream")
			return
		}
		defer func() { _ = stream.Close() }()

		streamID := ""
		created := time.Now().Unix()
		var inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int64
		toolBlockToCallIdx := make(map[int64]int32)
		var nextToolIdx int32

		emit := func(chunk *openai.ChatCompletionStreamResponse) bool {
			if streamID != "" {
				chunk.Id = streamID
			}
			chunk.Created = created
			finalized := openai.FinalizeStreamResponse(ep.Provider(), ep.Region(), openaiRequest.Model, chunk)
			if streamID == "" {
				streamID = finalized.Id
			}
			select {
			case responseCh <- finalized:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for stream.Next() {
			if ctx.Err() != nil {
				return
			}
			ev := stream.Current()
			switch variant := ev.AsAny().(type) {
			case anthropic.MessageStartEvent:
				if variant.Message.ID != "" {
					streamID = variant.Message.ID
				}
				inputTokens = variant.Message.Usage.InputTokens
				cacheReadTokens = variant.Message.Usage.CacheReadInputTokens
				cacheCreationTokens = variant.Message.Usage.CacheCreationInputTokens
				role := "assistant"
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{
						{
							Index: 0,
							Delta: openai.MessageDelta{Role: &role},
						},
					},
				}) {
					return
				}

			case anthropic.ContentBlockStartEvent:
				if variant.ContentBlock.Type == "tool_use" {
					callIdx := nextToolIdx
					nextToolIdx++
					toolBlockToCallIdx[variant.Index] = callIdx
					id := variant.ContentBlock.ID
					fnType := "function"
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index: 0,
								Delta: openai.MessageDelta{
									ToolCalls: []openai.ToolCallDelta{
										{
											Index: &callIdx,
											Id:    &id,
											Type:  &fnType,
											Function: &openai.FunctionCall{
												Name: variant.ContentBlock.Name,
											},
										},
									},
								},
							},
						},
					}) {
						return
					}
				}

			case anthropic.ContentBlockDeltaEvent:
				switch delta := variant.Delta.AsAny().(type) {
				case anthropic.TextDelta:
					if delta.Text == "" {
						continue
					}
					text := delta.Text
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index: 0,
								Delta: openai.MessageDelta{Content: &text},
							},
						},
					}) {
						return
					}

				case anthropic.ThinkingDelta:
					if delta.Thinking == "" {
						continue
					}
					thinking := delta.Thinking
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index: 0,
								Delta: openai.MessageDelta{ReasoningContent: &thinking},
							},
						},
					}) {
						return
					}

				case anthropic.InputJSONDelta:
					if delta.PartialJSON == "" {
						continue
					}
					callIdx, ok := toolBlockToCallIdx[variant.Index]
					if !ok {
						callIdx = nextToolIdx
						nextToolIdx++
						toolBlockToCallIdx[variant.Index] = callIdx
					}
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index: 0,
								Delta: openai.MessageDelta{
									ToolCalls: []openai.ToolCallDelta{
										{
											Index: &callIdx,
											Function: &openai.FunctionCall{
												Arguments: delta.PartialJSON,
											},
										},
									},
								},
							},
						},
					}) {
						return
					}
				}

			case anthropic.MessageDeltaEvent:
				if variant.Usage.InputTokens > 0 {
					inputTokens = variant.Usage.InputTokens
				}
				if variant.Usage.CacheReadInputTokens > 0 {
					cacheReadTokens = variant.Usage.CacheReadInputTokens
				}
				if variant.Usage.CacheCreationInputTokens > 0 {
					cacheCreationTokens = variant.Usage.CacheCreationInputTokens
				}
				outputTokens = variant.Usage.OutputTokens

				finishReason := toOpenAiFinishReason(variant.Delta.StopReason)
				usage := buildOpenAIUsage(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens)
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{
						{
							Index:        0,
							Delta:        openai.MessageDelta{},
							FinishReason: &finishReason,
						},
					},
					Usage: &usage,
				}) {
					return
				}
			}
		}

		if err := stream.Err(); err != nil && ctx.Err() == nil {
			errorCh <- err
		}
	}()

	return responseCh, errorCh
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("embeddings not supported by Claude provider")
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by Claude provider")
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by Claude provider")
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Claude provider")
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Claude provider")
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by Claude provider")
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Claude provider")
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Claude provider")
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Claude provider")
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Claude provider")
}

func (ep *Endpoint) Provider() string {
	return "claude"
}

func (ep *Endpoint) Region() string {
	return REGION
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	_, err := ep.client.New(ctx, anthropic.MessageNewParams{
		Model:     pingModel,
		MaxTokens: int64(1),
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock("Ping")),
		},
	})
	if err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (ep *Endpoint) Shutdown() error {
	return nil
}

func isRootJSONSchema(params *orderedmap.Map) bool {
	for _, entry := range params.Entries() {
		switch entry.Key {
		case "properties", "$defs", "definitions", "additionalProperties", "anyOf", "oneOf", "allOf":
			return true
		case "$schema":
			if _, ok := entry.Value.(string); ok {
				return true
			}
		case "type":
			if _, ok := entry.Value.(string); ok {
				return true
			}
		case "required":
			switch entry.Value.(type) {
			case []any, []string:
				return true
			}
		}
	}
	return false
}

func extractRequiredFields(val any) ([]string, error) {
	switch req := val.(type) {
	case nil:
		return nil, nil
	case []string:
		out := make([]string, len(req))
		copy(out, req)
		return out, nil
	case []any:
		out := make([]string, len(req))
		for i, item := range req {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("tool input schema required[%d] must be a string", i)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("tool input schema required field must be an array of strings")
	}
}

func toClaudeToolInputSchema(params *orderedmap.Map) (anthropic.ToolInputSchemaParam, error) {
	if params == nil || len(params.Entries()) == 0 {
		return anthropic.ToolInputSchemaParam{}, nil
	}
	if !isRootJSONSchema(params) {
		return anthropic.ToolInputSchemaParam{
			Properties: params,
		}, nil
	}

	var schema anthropic.ToolInputSchemaParam
	var extraFields map[string]any

	for _, entry := range params.Entries() {
		switch entry.Key {
		case "type":
			typeStr, ok := entry.Value.(string)
			if !ok {
				return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema type must be a string")
			}
			if typeStr != "" && !strings.EqualFold(typeStr, "object") {
				return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema root type must be \"object\", got %q", typeStr)
			}
		case "properties":
			if entry.Value != nil {
				switch entry.Value.(type) {
				case *orderedmap.Map, map[string]any:
					schema.Properties = entry.Value
				default:
					return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema properties must be an object")
				}
			}
		case "required":
			req, err := extractRequiredFields(entry.Value)
			if err != nil {
				return anthropic.ToolInputSchemaParam{}, err
			}
			schema.Required = req
		default:
			if extraFields == nil {
				extraFields = make(map[string]any)
			}
			extraFields[entry.Key] = entry.Value
		}
	}
	if len(extraFields) > 0 {
		schema.ExtraFields = extraFields
	}
	return schema, nil
}

func toClaudeToolParams(openaiTools []openai.Tool) ([]anthropic.ToolUnionParam, error) {
	claudeTools := make([]anthropic.ToolUnionParam, len(openaiTools))
	for i, tool := range openaiTools {
		if tool.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type: %s", tool.Type)
		}
		var description string
		if tool.Function.Description == nil {
			description = strings.TrimSpace(fmt.Sprintf("Tool %s", tool.Function.Name))
		} else {
			description = *tool.Function.Description
		}
		inputSchema, err := toClaudeToolInputSchema(tool.Function.Parameters)
		if err != nil {
			return nil, fmt.Errorf("invalid schema for tool %s: %w", tool.Function.Name, err)
		}
		claudeTools[i] = anthropic.ToolUnionParam{
			OfTool: &anthropic.ToolParam{
				Name:        tool.Function.Name,
				Description: anthropic.String(description),
				InputSchema: inputSchema,
			},
		}
	}
	return claudeTools, nil
}

func toClaudeToolParamsFromFunctions(openaiFunctions []openai.LegacyFunction) ([]anthropic.ToolUnionParam, error) {
	claudeTools := make([]anthropic.ToolUnionParam, len(openaiFunctions))
	for i, function := range openaiFunctions {
		var description string
		if function.Description == nil {
			description = strings.TrimSpace(fmt.Sprintf("Function %s", function.Name))
		} else {
			description = *function.Description
		}
		inputSchema, err := toClaudeToolInputSchema(function.Parameters)
		if err != nil {
			return nil, fmt.Errorf("invalid schema for function %s: %w", function.Name, err)
		}
		tool := anthropic.ToolParam{
			Name:        function.Name,
			Description: anthropic.String(description),
			InputSchema: inputSchema,
		}
		claudeTools[i] = anthropic.ToolUnionParam{OfTool: &tool}
	}
	return claudeTools, nil
}

func toClaudeToolChoice(toolChoice *openai.ToolChoice) (anthropic.ToolChoiceUnionParam, error) {
	if toolChoice == nil {
		return anthropic.ToolChoiceUnionParam{}, nil
	}
	if toolChoice.Value != nil {
		switch *toolChoice.Value {
		case openai.ToolChoiceAuto:
			return anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{},
			}, nil
		case openai.ToolChoiceRequired:
			return anthropic.ToolChoiceUnionParam{
				OfAny: &anthropic.ToolChoiceAnyParam{},
			}, nil
		case openai.ToolChoiceNone:
			return anthropic.ToolChoiceUnionParam{
				OfNone: &anthropic.ToolChoiceNoneParam{},
			}, nil
		}
	}
	if toolChoice.Struct == nil || toolChoice.Struct.Function == nil {
		return anthropic.ToolChoiceUnionParam{}, fmt.Errorf("tool_choice must be 'auto', 'required', 'none', or a function object")
	}
	if toolChoice.Struct.Type != "function" {
		return anthropic.ToolChoiceUnionParam{}, fmt.Errorf("unsupported tool type: %s", toolChoice.Struct.Type)
	}
	return anthropic.ToolChoiceUnionParam{
		OfTool: &anthropic.ToolChoiceToolParam{
			Name: toolChoice.Struct.Function.Name,
		},
	}, nil
}

func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func buildOpenAIUsage(uncachedInputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int64) openai.Usage {
	if uncachedInputTokens < 0 {
		uncachedInputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if cacheCreationTokens < 0 {
		cacheCreationTokens = 0
	}

	totalPromptTokens := saturatingAddInt64(saturatingAddInt64(uncachedInputTokens, cacheReadTokens), cacheCreationTokens)
	usage := openai.Usage{
		PromptTokens:     clampInt64ToInt32(totalPromptTokens),
		CompletionTokens: clampInt64ToInt32(outputTokens),
		TotalTokens:      clampInt64ToInt32(saturatingAddInt64(totalPromptTokens, outputTokens)),
	}
	if cacheReadTokens > 0 || cacheCreationTokens > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens:        clampInt64ToInt32(cacheReadTokens),
			CacheCreationTokens: clampInt64ToInt32(cacheCreationTokens),
		}
	}
	return usage
}

func toOpenAiResponse(claudeResponse *anthropic.Message) (*openai.ChatCompletionResponse, error) {
	if claudeResponse == nil {
		return nil, fmt.Errorf("nil Claude response")
	}
	message, err := toOpenAiMessage(claudeResponse)
	if err != nil {
		return nil, err
	}
	choices := []openai.Choice{
		{
			Index:        0,
			Message:      *message,
			FinishReason: toOpenAiFinishReason(claudeResponse.StopReason),
		},
	}

	return &openai.ChatCompletionResponse{
		Choices: choices,
		Usage: buildOpenAIUsage(
			claudeResponse.Usage.InputTokens,
			claudeResponse.Usage.OutputTokens,
			claudeResponse.Usage.CacheReadInputTokens,
			claudeResponse.Usage.CacheCreationInputTokens,
		),
	}, nil
}

func clampInt64ToInt32(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func toOpenAiMessage(claudeMessage *anthropic.Message) (*openai.Message, error) {
	message := &openai.Message{
		Role: "assistant",
	}

	var content strings.Builder
	var thinking strings.Builder
	toolCalls := make([]openai.ToolCall, 0)

	for _, block := range claudeMessage.Content {
		switch block.Type {
		case "text":
			content.WriteString(block.Text)
		case "thinking":
			thinking.WriteString(block.Thinking)
		case "tool_use":
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   block.ID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      block.Name,
					Arguments: string(block.Input),
				},
			})
		}
	}

	if content.Len() > 0 {
		contentStr := content.String()
		message.Content = &openai.MessageContent{String: &contentStr}
	}
	if thinking.Len() > 0 {
		thinkingStr := thinking.String()
		message.ReasoningContent = &thinkingStr
	}
	if len(toolCalls) > 0 {
		message.ToolCalls = toolCalls
	}

	return message, nil
}

func toOpenAiFinishReason(claudeStopReason anthropic.StopReason) string {
	switch claudeStopReason {
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return "length"
	case anthropic.StopReasonToolUse:
		return "tool_calls"
	case anthropic.StopReasonRefusal:
		return "content_filter"
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
		return "stop"
	default:
		return "stop"
	}
}

func standardizeModelName(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return model
	}

	lower := strings.ToLower(trimmed)
	base, date := splitDateSuffix(lower)
	if canonical, ok := canonicalClaudeModel(base); ok {
		if date != "" {
			return canonical + "-" + date
		}
		return canonical
	}
	if date != "" && strings.HasPrefix(base, "claude-") {
		return base + "-" + date
	}
	return trimmed
}

func canonicalClaudeModel(base string) (string, bool) {
	switch strings.TrimSuffix(base, "-latest") {
	case "claude-fable", "claude-fable-5-2", "claude-fable-5.2", "claude-5-2-fable", "claude-5.2-fable":
		return "claude-fable-5-2", true
	case "claude-opus", "claude-opus-5-5", "claude-opus-5.5", "claude-5-5-opus", "claude-5.5-opus":
		return "claude-opus-5-5", true
	case "claude-sonnet", "claude-sonnet-5-5", "claude-sonnet-5.5", "claude-5-5-sonnet", "claude-5.5-sonnet":
		return "claude-sonnet-5-5", true
	case "claude-haiku", "claude-haiku-5-5", "claude-haiku-5.5", "claude-5-5-haiku", "claude-5.5-haiku":
		return "claude-haiku-5-5", true
	case "claude-opus-4-8", "claude-opus-4.8", "claude-4-8-opus", "claude-4.8-opus":
		return "claude-opus-4-8", true
	case "claude-sonnet-4-6", "claude-sonnet-4.6", "claude-4-6-sonnet", "claude-4.6-sonnet":
		return "claude-sonnet-4-6", true
	case "claude-haiku-4-5", "claude-haiku-4.5", "claude-4-5-haiku", "claude-4.5-haiku":
		return "claude-haiku-4-5", true
	default:
		return "", false
	}
}

func splitDateSuffix(model string) (string, string) {
	if len(model) < 10 {
		return model, ""
	}
	sepIdx := len(model) - 9
	if sep := model[sepIdx]; sep != '-' && sep != '@' {
		return model, ""
	}
	date := model[sepIdx+1:]
	for i := 0; i < len(date); i++ {
		if date[i] < '0' || date[i] > '9' {
			return model, ""
		}
	}
	return model[:sepIdx], date
}
