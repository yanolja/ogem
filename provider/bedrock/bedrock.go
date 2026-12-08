package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION               = "bedrock"
	pingModelID          = "anthropic.claude-haiku-5-5-v1:0"
	defaultModelID       = "us.anthropic.claude-sonnet-4-6"
	defaultEmbedModelID  = "amazon.titan-embed-text-v2:0"
	defaultImageModelID  = "amazon.nova-canvas-v1:0"
	anthropicBedrockVers = "bedrock-2023-05-31"
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

type bedrockEventStream interface {
	Events() <-chan types.ResponseStream
	Close() error
	Err() error
}

type bedrockRuntimeClient interface {
	InvokeModel(ctx context.Context, params *bedrockruntime.InvokeModelInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error)
	InvokeModelStream(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput, optFns ...func(*bedrockruntime.Options)) (bedrockEventStream, error)
}

type awsBedrockClientAdapter struct {
	client *bedrockruntime.Client
}

func (a *awsBedrockClientAdapter) InvokeModel(ctx context.Context, params *bedrockruntime.InvokeModelInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error) {
	return a.client.InvokeModel(ctx, params, optFns...)
}

func (a *awsBedrockClientAdapter) InvokeModelStream(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput, optFns ...func(*bedrockruntime.Options)) (bedrockEventStream, error) {
	out, err := a.client.InvokeModelWithResponseStream(ctx, params, optFns...)
	if err != nil {
		return nil, err
	}
	return out.GetStream(), nil
}

type Endpoint struct {
	region string
	client bedrockRuntimeClient
}

func NewEndpoint(region string, accessKey string, secretKey string, sessionToken string) (*Endpoint, error) {
	if region == "" {
		region = "us-east-1"
	}

	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		config.WithHTTPClient(provider.NewHTTPClient()),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	if accessKey != "" && secretKey != "" {
		cfg.Credentials = credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken)
	}

	client := bedrockruntime.NewFromConfig(cfg)
	return &Endpoint{
		region: region,
		client: &awsBedrockClientAdapter{client: client},
	}, nil
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelId := mapModelName(openaiRequest.Model)
	payload, err := createBedrockPayload(openaiRequest, modelId)
	if err != nil {
		return nil, fmt.Errorf("failed to create bedrock payload: %w", err)
	}

	input := &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(modelId),
		Body:        payload,
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
	}

	response, err := p.client.InvokeModel(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to invoke bedrock model: %w", err)
	}

	openaiResponse, err := parseBedrockResponse(response.Body, modelId, openaiRequest.Model)
	if err != nil {
		return nil, fmt.Errorf("failed to parse bedrock response: %w", err)
	}

	return openaiResponse, nil
}

func (p *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		modelId := mapModelName(openaiRequest.Model)
		payload, err := createBedrockStreamPayload(openaiRequest, modelId)
		if err != nil {
			errorCh <- fmt.Errorf("failed to create bedrock payload: %w", err)
			return
		}

		input := &bedrockruntime.InvokeModelWithResponseStreamInput{
			ModelId:     aws.String(modelId),
			Body:        payload,
			ContentType: aws.String("application/json"),
			Accept:      aws.String("application/json"),
		}

		stream, err := p.client.InvokeModelStream(ctx, input)
		if err != nil {
			errorCh <- fmt.Errorf("failed to invoke bedrock streaming: %w", err)
			return
		}
		if stream == nil {
			errorCh <- fmt.Errorf("bedrock returned nil response stream")
			return
		}
		defer func() { _ = stream.Close() }()

		streamID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
		created := time.Now().Unix()
		var seenPromptTokens int32

		for event := range stream.Events() {
			if ctx.Err() != nil {
				return
			}
			switch e := event.(type) {
			case *types.ResponseStreamMemberChunk:
				chunk, err := parseBedrockStreamChunk(e.Value.Bytes, modelId, openaiRequest.Model, streamID, created)
				if err != nil {
					errorCh <- err
					return
				}
				if chunk != nil {
					if chunk.Usage != nil {
						if chunk.Usage.PromptTokens > 0 {
							seenPromptTokens = chunk.Usage.PromptTokens
						} else if seenPromptTokens > 0 && chunk.Usage.CompletionTokens > 0 {
							chunk.Usage.PromptTokens = seenPromptTokens
							chunk.Usage.TotalTokens = seenPromptTokens + chunk.Usage.CompletionTokens
						}
					}
					select {
					case responseCh <- chunk:
					case <-ctx.Done():
						return
					}
				}
			default:
				// Ignore non-chunk event stream frames.
			}
		}

		if err := stream.Err(); err != nil && ctx.Err() == nil {
			errorCh <- fmt.Errorf("bedrock stream error: %w", err)
		}
	}()

	return responseCh, errorCh
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelId := defaultEmbedModelID
	if strings.TrimSpace(embeddingRequest.Model) != "" {
		modelId = embeddingRequest.Model
	}

	embeddingObjects := make([]openai.EmbeddingObject, len(embeddingRequest.Input))
	totalTokens := int32(0)

	for i, input := range embeddingRequest.Input {
		payload := map[string]any{
			"inputText": input,
		}
		if embeddingRequest.Dimensions != nil {
			payload["dimensions"] = *embeddingRequest.Dimensions
		}

		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal embedding payload: %w", err)
		}

		request := &bedrockruntime.InvokeModelInput{
			ModelId:     aws.String(modelId),
			Body:        payloadBytes,
			ContentType: aws.String("application/json"),
			Accept:      aws.String("application/json"),
		}

		response, err := p.client.InvokeModel(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to invoke embedding model: %w", err)
		}

		var embeddingResponse struct {
			Embedding           []float32 `json:"embedding"`
			InputTextTokenCount int32     `json:"inputTextTokenCount"`
		}

		if err := json.Unmarshal(response.Body, &embeddingResponse); err != nil {
			return nil, fmt.Errorf("failed to parse embedding response: %w", err)
		}

		embeddingObjects[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: embeddingResponse.Embedding,
			Index:     int32(i),
		}

		totalTokens += embeddingResponse.InputTextTokenCount
	}

	return &openai.EmbeddingResponse{
		Object: "list",
		Data:   embeddingObjects,
		Model:  modelId,
		Usage: openai.EmbeddingUsage{
			PromptTokens: totalTokens,
			TotalTokens:  totalTokens,
		},
	}, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelId := defaultImageModelID
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		modelId = *imageRequest.Model
	}

	width, height := 1024, 1024
	if imageRequest.Size != nil {
		width, height = parseImageSize(*imageRequest.Size)
	}

	var payload map[string]any
	if strings.Contains(modelId, "amazon.nova-canvas") || strings.Contains(modelId, "amazon.titan-image") {
		payload = map[string]any{
			"taskType": "TEXT_IMAGE",
			"textToImageParams": map[string]any{
				"text": imageRequest.Prompt,
			},
			"imageGenerationConfig": map[string]any{
				"numberOfImages": 1,
				"width":          width,
				"height":         height,
			},
		}
	} else {
		payload = map[string]any{
			"text_prompts": []map[string]any{
				{"text": imageRequest.Prompt},
			},
			"cfg_scale": 10,
			"seed":      0,
			"steps":     50,
			"width":     width,
			"height":    height,
		}
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal image payload: %w", err)
	}

	request := &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(modelId),
		Body:        payloadBytes,
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
	}

	response, err := p.client.InvokeModel(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to invoke image model: %w", err)
	}

	var imageResponse struct {
		Images    []string `json:"images"`
		Artifacts []struct {
			Base64       string `json:"base64"`
			FinishReason string `json:"finishReason"`
		} `json:"artifacts"`
	}

	if err := json.Unmarshal(response.Body, &imageResponse); err != nil {
		return nil, fmt.Errorf("failed to parse image response: %w", err)
	}

	var b64 string
	switch {
	case len(imageResponse.Images) > 0:
		b64 = imageResponse.Images[0]
	case len(imageResponse.Artifacts) > 0:
		b64 = imageResponse.Artifacts[0].Base64
	default:
		return nil, fmt.Errorf("no images generated")
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data: []openai.ImageData{
			{
				B64JSON: &b64,
			},
		},
	}, nil
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("bedrock audio transcription not supported - use Amazon Transcribe service instead")
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("bedrock audio translation not supported - use Amazon Transcribe + Translate services instead")
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("bedrock speech generation not supported - use Amazon Polly service instead")
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not yet implemented for Bedrock provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Bedrock provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Bedrock provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Bedrock provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Bedrock provider")
}

func (p *Endpoint) Provider() string {
	return "bedrock"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	payload, err := json.Marshal(map[string]any{
		"anthropic_version": anthropicBedrockVers,
		"max_tokens":        1,
		"messages": []map[string]any{
			{"role": "user", "content": "Ping"},
		},
	})
	if err != nil {
		return 0, fmt.Errorf("failed to marshal bedrock ping payload: %w", err)
	}

	_, err = p.client.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(pingModelID),
		Body:        payload,
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
	})
	if err != nil {
		return 0, fmt.Errorf("bedrock ping failed: %w", err)
	}

	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	return nil
}

func isExplicitBedrockID(model string) bool {
	prefixes := []string{
		"anthropic.", "us.anthropic.", "eu.anthropic.", "apac.anthropic.",
		"amazon.", "us.amazon.", "eu.amazon.", "apac.amazon.",
		"meta.", "us.meta.", "eu.meta.",
		"mistral.", "cohere.",
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

func mapModelName(openaiModel string) string {
	trimmed := strings.TrimSpace(openaiModel)
	if isExplicitBedrockID(trimmed) {
		return trimmed
	}

	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(lower, "claude"):
		switch {
		case strings.Contains(lower, "opus-5-5") || strings.Contains(lower, "opus-5.5"):
			return "anthropic.claude-opus-5-5-v1:0"
		case strings.Contains(lower, "sonnet-5-5") || strings.Contains(lower, "sonnet-5.5"):
			return "anthropic.claude-sonnet-5-5-v1:0"
		case strings.Contains(lower, "haiku-5-5") || strings.Contains(lower, "haiku-5.5"):
			return "anthropic.claude-haiku-5-5-v1:0"
		case strings.Contains(lower, "sonnet-4-6") || strings.Contains(lower, "sonnet-4.6"):
			return "us.anthropic.claude-sonnet-4-6"
		case strings.Contains(lower, "haiku-4-5") || strings.Contains(lower, "haiku-4.5"):
			return "us.anthropic.claude-haiku-4-5-20251001-v1:0"
		default:
			return defaultModelID
		}
	case strings.Contains(lower, "nova"):
		switch {
		case strings.Contains(lower, "lite"):
			return "us.amazon.nova-lite-v1:0"
		case strings.Contains(lower, "micro"):
			return "us.amazon.nova-micro-v1:0"
		default:
			return "us.amazon.nova-pro-v1:0"
		}
	case strings.Contains(lower, "llama"):
		return "us.meta.llama3-3-70b-instruct-v1:0"
	case strings.Contains(lower, "titan"):
		return "amazon.titan-text-express-v1"
	default:
		return defaultModelID
	}
}

func extractMessageText(msg openai.Message) string {
	if msg.Content == nil {
		return ""
	}
	if msg.Content.String != nil {
		return *msg.Content.String
	}
	var sb strings.Builder
	for _, part := range msg.Content.Parts {
		if part.HasText() {
			sb.WriteString(part.GetText())
		}
	}
	return sb.String()
}

func createBedrockPayload(openaiRequest *openai.ChatCompletionRequest, modelId string) ([]byte, error) {
	switch {
	case strings.Contains(modelId, "anthropic.claude"):
		return createClaudePayload(openaiRequest)
	case strings.Contains(modelId, "amazon.nova"):
		return createNovaPayload(openaiRequest)
	case strings.Contains(modelId, "meta.llama"):
		return createLlamaPayload(openaiRequest)
	case strings.Contains(modelId, "amazon.titan"):
		return createTitanPayload(openaiRequest)
	default:
		return nil, fmt.Errorf("unsupported model: %s", modelId)
	}
}

func supportsBedrockStreaming(modelId string) bool {
	return strings.Contains(modelId, "anthropic.claude") ||
		strings.Contains(modelId, "amazon.nova") ||
		strings.Contains(modelId, "meta.llama") ||
		strings.Contains(modelId, "amazon.titan")
}

func createBedrockStreamPayload(openaiRequest *openai.ChatCompletionRequest, modelId string) ([]byte, error) {
	if !supportsBedrockStreaming(modelId) {
		return nil, fmt.Errorf("unsupported streaming model: %s", modelId)
	}
	return createBedrockPayload(openaiRequest, modelId)
}

func createClaudePayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	messages := make([]map[string]any, 0, len(openaiRequest.Messages))
	var systemParts []string

	for _, msg := range openaiRequest.Messages {
		text := extractMessageText(msg)
		if msg.Role == "system" {
			if text != "" {
				systemParts = append(systemParts, text)
			}
			continue
		}

		role := "user"
		if strings.EqualFold(msg.Role, "assistant") {
			role = "assistant"
		}

		messages = append(messages, map[string]any{
			"role":    role,
			"content": text,
		})
	}

	maxTokens := int32(4096)
	if openaiRequest.MaxTokens != nil {
		maxTokens = *openaiRequest.MaxTokens
	}
	if openaiRequest.MaxCompletionTokens != nil {
		maxTokens = *openaiRequest.MaxCompletionTokens
	}

	payload := map[string]any{
		"anthropic_version": anthropicBedrockVers,
		"max_tokens":        maxTokens,
		"messages":          messages,
	}

	if len(systemParts) > 0 {
		payload["system"] = strings.Join(systemParts, "\n")
	}
	if openaiRequest.Temperature != nil {
		payload["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		payload["top_p"] = *openaiRequest.TopP
	}
	if openaiRequest.StopSequences != nil {
		payload["stop_sequences"] = openaiRequest.StopSequences.Sequences
	}
	if openaiRequest.Thinking != nil && strings.EqualFold(openaiRequest.Thinking.Type, "enabled") {
		budget := int32(4096)
		if openaiRequest.Thinking.BudgetTokens != nil && *openaiRequest.Thinking.BudgetTokens >= 1024 {
			budget = *openaiRequest.Thinking.BudgetTokens
		}
		payload["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": budget,
		}
		if maxTokens <= budget {
			payload["max_tokens"] = budget + 4096
		}
	}

	return json.Marshal(payload)
}

func createNovaPayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	messages := make([]map[string]any, 0, len(openaiRequest.Messages))
	var systemBlocks []map[string]any

	for _, msg := range openaiRequest.Messages {
		text := extractMessageText(msg)
		if msg.Role == "system" {
			if text != "" {
				systemBlocks = append(systemBlocks, map[string]any{"text": text})
			}
			continue
		}

		role := "user"
		if strings.EqualFold(msg.Role, "assistant") {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": []map[string]any{{"text": text}},
		})
	}

	infConfig := map[string]any{
		"maxTokens": 4096,
	}
	if openaiRequest.MaxTokens != nil {
		infConfig["maxTokens"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.MaxCompletionTokens != nil {
		infConfig["maxTokens"] = *openaiRequest.MaxCompletionTokens
	}
	if openaiRequest.Temperature != nil {
		infConfig["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		infConfig["topP"] = *openaiRequest.TopP
	}
	if openaiRequest.StopSequences != nil {
		infConfig["stopSequences"] = openaiRequest.StopSequences.Sequences
	}

	payload := map[string]any{
		"messages":        messages,
		"inferenceConfig": infConfig,
	}
	if len(systemBlocks) > 0 {
		payload["system"] = systemBlocks
	}
	return json.Marshal(payload)
}

func createLlamaPayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	var prompt strings.Builder
	for _, msg := range openaiRequest.Messages {
		if text := extractMessageText(msg); text != "" {
			role := capitalizeRole(msg.Role)
			fmt.Fprintf(&prompt, "<%s>%s</%s>", role, text, role)
		}
	}

	payload := map[string]any{
		"prompt":      prompt.String(),
		"max_gen_len": 512,
		"temperature": 0.7,
		"top_p":       0.9,
	}

	if openaiRequest.MaxTokens != nil {
		payload["max_gen_len"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.Temperature != nil {
		payload["temperature"] = *openaiRequest.Temperature
	}

	return json.Marshal(payload)
}

func createTitanPayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	var prompt strings.Builder
	for _, msg := range openaiRequest.Messages {
		if text := extractMessageText(msg); text != "" {
			fmt.Fprintf(&prompt, "%s: %s\n", capitalizeRole(msg.Role), text)
		}
	}

	genConfig := map[string]any{
		"maxTokenCount": 512,
		"temperature":   0.7,
		"topP":          0.9,
		"stopSequences": []string{},
	}
	if openaiRequest.MaxTokens != nil {
		genConfig["maxTokenCount"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.Temperature != nil {
		genConfig["temperature"] = *openaiRequest.Temperature
	}

	payload := map[string]any{
		"inputText":            prompt.String(),
		"textGenerationConfig": genConfig,
	}
	return json.Marshal(payload)
}

func capitalizeRole(role string) string {
	r, size := utf8.DecodeRuneInString(role)
	if r == utf8.RuneError && size == 0 {
		return ""
	}
	return string(unicode.ToTitle(r)) + role[size:]
}

func parseBedrockResponse(responseBody []byte, modelId, originalModel string) (*openai.ChatCompletionResponse, error) {
	switch {
	case strings.Contains(modelId, "anthropic.claude"):
		return parseClaudeResponse(responseBody, originalModel)
	case strings.Contains(modelId, "amazon.nova"):
		return parseNovaResponse(responseBody, originalModel)
	case strings.Contains(modelId, "meta.llama"):
		return parseLlamaResponse(responseBody, originalModel)
	case strings.Contains(modelId, "amazon.titan"):
		return parseTitanResponse(responseBody, originalModel)
	default:
		return nil, fmt.Errorf("unsupported model: %s", modelId)
	}
}

func parseClaudeResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var claudeResp struct {
		Content []struct {
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
			Type     string `json:"type"`
		} `json:"content"`
		Usage struct {
			InputTokens          int32 `json:"input_tokens"`
			OutputTokens         int32 `json:"output_tokens"`
			CacheReadInputTokens int32 `json:"cache_read_input_tokens"`
		} `json:"usage"`
		StopReason string `json:"stop_reason"`
	}

	if err := json.Unmarshal(responseBody, &claudeResp); err != nil {
		return nil, fmt.Errorf("failed to parse Claude response: %w", err)
	}

	var content strings.Builder
	var thinking strings.Builder
	for _, c := range claudeResp.Content {
		switch c.Type {
		case "text":
			content.WriteString(c.Text)
		case "thinking":
			thinking.WriteString(c.Thinking)
		}
	}

	finishReason := "stop"
	if claudeResp.StopReason == "max_tokens" {
		finishReason = "length"
	}

	contentStr := content.String()
	msg := openai.Message{
		Role:    "assistant",
		Content: &openai.MessageContent{String: &contentStr},
	}
	if thinking.Len() > 0 {
		t := thinking.String()
		msg.ReasoningContent = &t
	}

	usage := openai.Usage{
		PromptTokens:     claudeResp.Usage.InputTokens,
		CompletionTokens: claudeResp.Usage.OutputTokens,
		TotalTokens:      claudeResp.Usage.InputTokens + claudeResp.Usage.OutputTokens,
	}
	if claudeResp.Usage.CacheReadInputTokens > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens: claudeResp.Usage.CacheReadInputTokens,
		}
	}

	return &openai.ChatCompletionResponse{
		Id:      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   originalModel,
		Choices: []openai.Choice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: finishReason,
			},
		},
		Usage: usage,
	}, nil
}

func parseNovaResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var novaResp struct {
		Output struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string `json:"stopReason"`
		Usage      struct {
			InputTokens  int32 `json:"inputTokens"`
			OutputTokens int32 `json:"outputTokens"`
			TotalTokens  int32 `json:"totalTokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(responseBody, &novaResp); err != nil {
		return nil, fmt.Errorf("failed to parse Nova response: %w", err)
	}

	var sb strings.Builder
	for _, c := range novaResp.Output.Message.Content {
		sb.WriteString(c.Text)
	}
	text := sb.String()

	finishReason := "stop"
	if novaResp.StopReason == "max_tokens" {
		finishReason = "length"
	}

	total := novaResp.Usage.TotalTokens
	if total == 0 {
		total = novaResp.Usage.InputTokens + novaResp.Usage.OutputTokens
	}

	return &openai.ChatCompletionResponse{
		Id:      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   originalModel,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &text},
				},
				FinishReason: finishReason,
			},
		},
		Usage: openai.Usage{
			PromptTokens:     novaResp.Usage.InputTokens,
			CompletionTokens: novaResp.Usage.OutputTokens,
			TotalTokens:      total,
		},
	}, nil
}

func parseLlamaResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var llamaResp struct {
		Generation           string `json:"generation"`
		PromptTokenCount     int32  `json:"prompt_token_count"`
		GenerationTokenCount int32  `json:"generation_token_count"`
		StopReason           string `json:"stop_reason"`
	}

	if err := json.Unmarshal(responseBody, &llamaResp); err != nil {
		return nil, fmt.Errorf("failed to parse Llama response: %w", err)
	}

	finishReason := "stop"
	if llamaResp.StopReason == "length" {
		finishReason = "length"
	}

	return &openai.ChatCompletionResponse{
		Id:      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   originalModel,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &llamaResp.Generation},
				},
				FinishReason: finishReason,
			},
		},
		Usage: openai.Usage{
			PromptTokens:     llamaResp.PromptTokenCount,
			CompletionTokens: llamaResp.GenerationTokenCount,
			TotalTokens:      llamaResp.PromptTokenCount + llamaResp.GenerationTokenCount,
		},
	}, nil
}

func parseTitanResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var titanResp struct {
		Results []struct {
			OutputText       string `json:"outputText"`
			TokenCount       int32  `json:"tokenCount"`
			CompletionReason string `json:"completionReason"`
		} `json:"results"`
		InputTextTokenCount int32 `json:"inputTextTokenCount"`
	}

	if err := json.Unmarshal(responseBody, &titanResp); err != nil {
		return nil, fmt.Errorf("failed to parse Titan response: %w", err)
	}

	if len(titanResp.Results) == 0 {
		return nil, fmt.Errorf("no results in Titan response")
	}

	result := titanResp.Results[0]
	finishReason := "stop"
	if result.CompletionReason == "LENGTH" {
		finishReason = "length"
	}

	return &openai.ChatCompletionResponse{
		Id:      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   originalModel,
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &result.OutputText},
				},
				FinishReason: finishReason,
			},
		},
		Usage: openai.Usage{
			PromptTokens:     titanResp.InputTextTokenCount,
			CompletionTokens: result.TokenCount,
			TotalTokens:      titanResp.InputTextTokenCount + result.TokenCount,
		},
	}, nil
}

func parseBedrockStreamChunk(chunkData []byte, modelId, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	switch {
	case strings.Contains(modelId, "anthropic.claude"):
		return parseClaudeStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "amazon.nova"):
		return parseNovaStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "meta.llama"):
		return parseLlamaStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "amazon.titan"):
		return parseTitanStreamChunk(chunkData, originalModel, streamID, created)
	default:
		return nil, fmt.Errorf("unsupported streaming model: %s", modelId)
	}
}

func parseClaudeStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		Type  string `json:"type"`
		Index int32  `json:"index"`
		Delta struct {
			Type       string `json:"type"`
			Text       string `json:"text"`
			Thinking   string `json:"thinking"`
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage *struct {
			OutputTokens int32 `json:"output_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Claude stream chunk: %w", err)
	}

	switch chunk.Type {
	case "content_block_delta":
		switch chunk.Delta.Type {
		case "text_delta":
			text := chunk.Delta.Text
			return &openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   originalModel,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{Content: &text},
					},
				},
			}, nil
		case "thinking_delta":
			thinking := chunk.Delta.Thinking
			return &openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   originalModel,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{ReasoningContent: &thinking},
					},
				},
			}, nil
		}
	case "message_delta":
		if chunk.Delta.StopReason != "" {
			fr := "stop"
			if chunk.Delta.StopReason == "max_tokens" {
				fr = "length"
			}
			var usage *openai.Usage
			if chunk.Usage != nil {
				usage = &openai.Usage{CompletionTokens: chunk.Usage.OutputTokens}
			}
			return &openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   originalModel,
				Choices: []openai.ChoiceDelta{
					{
						Index:        0,
						Delta:        openai.MessageDelta{},
						FinishReason: &fr,
					},
				},
				Usage: usage,
			}, nil
		}
	}

	return nil, nil
}

func parseNovaStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		ContentBlockDelta *struct {
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		} `json:"contentBlockDelta"`
		MessageStop *struct {
			StopReason string `json:"stopReason"`
		} `json:"messageStop"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Nova stream chunk: %w", err)
	}

	if chunk.ContentBlockDelta != nil && chunk.ContentBlockDelta.Delta.Text != "" {
		text := chunk.ContentBlockDelta.Delta.Text
		return &openai.ChatCompletionStreamResponse{
			Id:      streamID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   originalModel,
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{Content: &text},
				},
			},
		}, nil
	}

	if chunk.MessageStop != nil {
		fr := "stop"
		if chunk.MessageStop.StopReason == "max_tokens" {
			fr = "length"
		}
		return &openai.ChatCompletionStreamResponse{
			Id:      streamID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   originalModel,
			Choices: []openai.ChoiceDelta{
				{
					Index:        0,
					Delta:        openai.MessageDelta{},
					FinishReason: &fr,
				},
			},
		}, nil
	}

	return nil, nil
}

func parseLlamaStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		Generation           string  `json:"generation"`
		PromptTokenCount     *int32  `json:"prompt_token_count"`
		GenerationTokenCount *int32  `json:"generation_token_count"`
		StopReason           *string `json:"stop_reason"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Llama stream chunk: %w", err)
	}

	var delta openai.MessageDelta
	hasContent := chunk.Generation != ""
	if hasContent {
		text := chunk.Generation
		delta.Content = &text
	}

	var finishReason *string
	if chunk.StopReason != nil && strings.TrimSpace(*chunk.StopReason) != "" {
		fr := "stop"
		if strings.EqualFold(strings.TrimSpace(*chunk.StopReason), "length") {
			fr = "length"
		}
		finishReason = &fr
	}

	var usage *openai.Usage
	var promptTokens, completionTokens int32
	if chunk.PromptTokenCount != nil {
		promptTokens = *chunk.PromptTokenCount
	}
	if chunk.GenerationTokenCount != nil {
		completionTokens = *chunk.GenerationTokenCount
	}
	if promptTokens > 0 || completionTokens > 0 {
		usage = &openai.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		}
	}

	if !hasContent && finishReason == nil && usage == nil {
		return nil, nil
	}

	return &openai.ChatCompletionStreamResponse{
		Id:      streamID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   originalModel,
		Choices: []openai.ChoiceDelta{
			{
				Index:        0,
				Delta:        delta,
				FinishReason: finishReason,
			},
		},
		Usage: usage,
	}, nil
}

func parseTitanStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		OutputText                string  `json:"outputText"`
		CompletionReason          *string `json:"completionReason"`
		InputTextTokenCount       *int32  `json:"inputTextTokenCount"`
		TotalOutputTextTokenCount *int32  `json:"totalOutputTextTokenCount"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Titan stream chunk: %w", err)
	}

	var delta openai.MessageDelta
	hasContent := chunk.OutputText != ""
	if hasContent {
		text := chunk.OutputText
		delta.Content = &text
	}

	var finishReason *string
	if chunk.CompletionReason != nil && strings.TrimSpace(*chunk.CompletionReason) != "" {
		var fr string
		switch strings.ToUpper(strings.TrimSpace(*chunk.CompletionReason)) {
		case "LENGTH":
			fr = "length"
		case "CONTENT_FILTERED":
			fr = "content_filter"
		default:
			fr = "stop"
		}
		finishReason = &fr
	}

	var usage *openai.Usage
	var promptTokens, completionTokens int32
	if chunk.InputTextTokenCount != nil {
		promptTokens = *chunk.InputTextTokenCount
	}
	if chunk.TotalOutputTextTokenCount != nil {
		completionTokens = *chunk.TotalOutputTextTokenCount
	}
	if promptTokens > 0 || completionTokens > 0 {
		usage = &openai.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		}
	}

	if !hasContent && finishReason == nil && usage == nil {
		return nil, nil
	}

	return &openai.ChatCompletionStreamResponse{
		Id:      streamID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   originalModel,
		Choices: []openai.ChoiceDelta{
			{
				Index:        0,
				Delta:        delta,
				FinishReason: finishReason,
			},
		},
		Usage: usage,
	}, nil
}

func parseImageSize(size string) (int, int) {
	switch size {
	case "256x256":
		return 256, 256
	case "512x512":
		return 512, 512
	case "1024x1024":
		return 1024, 1024
	case "1792x1024":
		return 1792, 1024
	case "1024x1792":
		return 1024, 1792
	default:
		return 1024, 1024
	}
}
