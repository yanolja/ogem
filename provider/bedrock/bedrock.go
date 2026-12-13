package bedrock

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION               = "bedrock"
	pingModelSuffix      = "anthropic.claude-haiku-5-5"
	defaultModelSuffix   = "anthropic.claude-sonnet-4-6"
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
	ApplyGuardrail(ctx context.Context, params *bedrockruntime.ApplyGuardrailInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ApplyGuardrailOutput, error)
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

func (a *awsBedrockClientAdapter) ApplyGuardrail(ctx context.Context, params *bedrockruntime.ApplyGuardrailInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ApplyGuardrailOutput, error) {
	return a.client.ApplyGuardrail(ctx, params, optFns...)
}

type Endpoint struct {
	region           string
	client           bedrockRuntimeClient
	httpClient       *http.Client
	guardrailMu      sync.RWMutex
	guardrailID      string
	guardrailVersion string
}

type bedrockStreamState struct {
	nextToolCallIdx  int32
	blockToToolIdx   map[int32]int32
	seenPromptTokens int32
	seenPromptDetail *openai.PromptTokensDetails
}

func NewEndpoint(region string, accessKey string, secretKey string, sessionToken string) (*Endpoint, error) {
	if region == "" {
		region = "us-east-1"
	}

	httpClient := provider.NewStreamHTTPClient()
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		config.WithHTTPClient(httpClient),
	)
	if err != nil {
		provider.CloseIdleConnectionsIfDedicated(httpClient)
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	if accessKey != "" && secretKey != "" {
		cfg.Credentials = credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken)
	}

	guardrailID := strings.TrimSpace(os.Getenv("BEDROCK_GUARDRAIL_ID"))
	guardrailVersion := strings.TrimSpace(os.Getenv("BEDROCK_GUARDRAIL_VERSION"))
	if guardrailID != "" && guardrailVersion == "" {
		guardrailVersion = "DRAFT"
	}

	client := bedrockruntime.NewFromConfig(cfg)
	return &Endpoint{
		region:           region,
		client:           &awsBedrockClientAdapter{client: client},
		httpClient:       httpClient,
		guardrailID:      guardrailID,
		guardrailVersion: guardrailVersion,
	}, nil
}

// SetGuardrail configures the default Bedrock Guardrail identifier and version
// used by ModerateContent. When id is non-empty and version is empty, version
// defaults to "DRAFT".
func (p *Endpoint) SetGuardrail(id, version string) {
	if p == nil {
		return
	}
	trimmedID := strings.TrimSpace(id)
	trimmedVer := strings.TrimSpace(version)
	if trimmedID != "" && trimmedVer == "" {
		trimmedVer = "DRAFT"
	}
	p.guardrailMu.Lock()
	p.guardrailID = trimmedID
	p.guardrailVersion = trimmedVer
	p.guardrailMu.Unlock()
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelId := mapModelNameForRegion(openaiRequest.Model, p.region)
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
	responseCh := make(chan *openai.ChatCompletionStreamResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		modelId := mapModelNameForRegion(openaiRequest.Model, p.region)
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
		state := &bedrockStreamState{
			blockToToolIdx: make(map[int32]int32),
		}

		for event := range stream.Events() {
			if ctx.Err() != nil {
				return
			}
			switch e := event.(type) {
			case *types.ResponseStreamMemberChunk:
				chunk, err := parseBedrockStreamChunkWithState(e.Value.Bytes, modelId, openaiRequest.Model, streamID, created, state)
				if err != nil {
					errorCh <- err
					return
				}
				if chunk != nil {
					if chunk.Usage != nil {
						if chunk.Usage.PromptTokens > 0 {
							state.seenPromptTokens = chunk.Usage.PromptTokens
						}
						if chunk.Usage.PromptTokensDetails != nil {
							state.seenPromptDetail = chunk.Usage.PromptTokensDetails
						}
						if chunk.Usage.PromptTokens == 0 && state.seenPromptTokens > 0 {
							chunk.Usage.PromptTokens = state.seenPromptTokens
							chunk.Usage.TotalTokens = state.seenPromptTokens + chunk.Usage.CompletionTokens
						}
						if chunk.Usage.PromptTokensDetails == nil && state.seenPromptDetail != nil {
							chunk.Usage.PromptTokensDetails = state.seenPromptDetail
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
		modelId = strings.TrimSpace(embeddingRequest.Model)
	}

	var (
		embeddingObjects []openai.EmbeddingObject
		totalTokens      int32
	)

	if strings.Contains(modelId, "cohere.embed") {
		var err error
		embeddingObjects, totalTokens, err = p.generateCohereEmbeddings(ctx, modelId, embeddingRequest)
		if err != nil {
			return nil, err
		}
	} else {
		isTitanV1 := strings.Contains(modelId, "titan-embed-text-v1")
		embeddingObjects = make([]openai.EmbeddingObject, len(embeddingRequest.Input))

		for i, input := range embeddingRequest.Input {
			payload := map[string]any{
				"inputText": input,
			}
			if embeddingRequest.Dimensions != nil && !isTitanV1 {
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
	}

	out := &openai.EmbeddingResponse{
		Object: "list",
		Data:   embeddingObjects,
		Model:  modelId,
		Usage: openai.EmbeddingUsage{
			PromptTokens: totalTokens,
			TotalTokens:  totalTokens,
		},
	}
	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		out.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}
	return out, nil
}

func (p *Endpoint) generateCohereEmbeddings(ctx context.Context, modelId string, embeddingRequest *openai.EmbeddingRequest) ([]openai.EmbeddingObject, int32, error) {
	if len(embeddingRequest.Input) == 0 {
		return []openai.EmbeddingObject{}, 0, nil
	}

	payload := map[string]any{
		"texts":      embeddingRequest.Input,
		"input_type": "search_document",
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal cohere embedding payload: %w", err)
	}

	response, err := p.client.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(modelId),
		Body:        payloadBytes,
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to invoke embedding model: %w", err)
	}

	var cohereResp struct {
		Embeddings json.RawMessage `json:"embeddings"`
	}
	if err := json.Unmarshal(response.Body, &cohereResp); err != nil {
		return nil, 0, fmt.Errorf("failed to parse embedding response: %w", err)
	}

	vectors, err := parseBedrockCohereEmbeddings(cohereResp.Embeddings)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse embedding response: %w", err)
	}

	objects := make([]openai.EmbeddingObject, len(vectors))
	for i, vec := range vectors {
		objects[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: vec,
			Index:     int32(i),
		}
	}
	return objects, 0, nil
}

func parseBedrockCohereEmbeddings(raw json.RawMessage) ([][]float32, error) {
	var typed struct {
		Float [][]float32 `json:"float"`
	}
	if err := json.Unmarshal(raw, &typed); err == nil && typed.Float != nil {
		return typed.Float, nil
	}
	var flat [][]float32
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, err
	}
	return flat, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelId := defaultImageModelID
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		modelId = strings.TrimSpace(*imageRequest.Model)
	}

	width, height := 1024, 1024
	if imageRequest.Size != nil {
		width, height = parseImageSize(*imageRequest.Size)
	}

	numImages := int32(1)
	if imageRequest.N != nil && *imageRequest.N > 0 {
		numImages = *imageRequest.N
	}

	var payload map[string]any
	switch {
	case strings.Contains(modelId, "amazon.nova-canvas") || strings.Contains(modelId, "amazon.titan-image"):
		imgConfig := map[string]any{
			"numberOfImages": numImages,
			"width":          width,
			"height":         height,
		}
		if imageRequest.Quality != nil && strings.TrimSpace(*imageRequest.Quality) != "" {
			imgConfig["quality"] = mapBedrockImageQuality(*imageRequest.Quality)
		}
		payload = map[string]any{
			"taskType": "TEXT_IMAGE",
			"textToImageParams": map[string]any{
				"text": imageRequest.Prompt,
			},
			"imageGenerationConfig": imgConfig,
		}
	case strings.Contains(modelId, "stability.sd3") || strings.Contains(modelId, "stability.stable-image"):
		outputFormat := "png"
		if imageRequest.OutputFormat != nil {
			switch strings.ToLower(strings.TrimSpace(*imageRequest.OutputFormat)) {
			case "png", "jpeg", "webp":
				outputFormat = strings.ToLower(strings.TrimSpace(*imageRequest.OutputFormat))
			case "jpg":
				outputFormat = "jpeg"
			}
		}
		payload = map[string]any{
			"prompt":        imageRequest.Prompt,
			"aspect_ratio":  sizeToAspectRatio(width, height),
			"output_format": outputFormat,
		}
	default:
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
		if numImages > 1 {
			payload["samples"] = numImages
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

	data := make([]openai.ImageData, 0, max(len(imageResponse.Images), len(imageResponse.Artifacts)))
	for _, img := range imageResponse.Images {
		b64 := img
		data = append(data, openai.ImageData{B64JSON: &b64})
	}
	if len(data) == 0 {
		for _, art := range imageResponse.Artifacts {
			b64 := art.Base64
			data = append(data, openai.ImageData{B64JSON: &b64})
		}
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    data,
	}, nil
}

func mapBedrockImageQuality(quality string) string {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "hd", "high", "premium":
		return "premium"
	default:
		return "standard"
	}
}

func sizeToAspectRatio(width, height int) string {
	switch {
	case width == 1792 && height == 1024:
		return "16:9"
	case width == 1024 && height == 1792:
		return "9:16"
	case width > height:
		return "3:2"
	case height > width:
		return "2:3"
	default:
		return "1:1"
	}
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
	if request == nil {
		return nil, fmt.Errorf("moderation request is required")
	}

	guardrailID, guardrailVersion := p.resolveGuardrail(request.Model)
	if guardrailID == "" {
		return nil, fmt.Errorf("bedrock content moderation requires BEDROCK_GUARDRAIL_ID or guardrail:<id>:<version> model")
	}

	texts := extractModerationTexts(request)
	if len(texts) == 0 {
		return nil, fmt.Errorf("moderation input is required")
	}
	if p.client == nil {
		return nil, fmt.Errorf("bedrock client is not initialized")
	}

	results := make([]openai.ModerationResult, 0, len(texts))
	for _, text := range texts {
		textCopy := text
		output, err := p.client.ApplyGuardrail(ctx, &bedrockruntime.ApplyGuardrailInput{
			GuardrailIdentifier: aws.String(guardrailID),
			GuardrailVersion:    aws.String(guardrailVersion),
			Source:              types.GuardrailContentSourceInput,
			Content: []types.GuardrailContentBlock{
				&types.GuardrailContentBlockMemberText{
					Value: types.GuardrailTextBlock{
						Text: aws.String(textCopy),
					},
				},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to apply bedrock guardrail: %w", err)
		}
		results = append(results, mapBedrockGuardrailResult(output))
	}

	return &openai.ModerationResponse{
		ID:      fmt.Sprintf("modr-bedrock-%d", time.Now().UnixNano()),
		Model:   fmt.Sprintf("guardrail:%s:%s", guardrailID, guardrailVersion),
		Results: results,
	}, nil
}

func (p *Endpoint) resolveGuardrail(model *string) (id, version string) {
	if model != nil {
		if parsedID, parsedVer, ok := parseGuardrailModel(*model); ok {
			return parsedID, parsedVer
		}
	}

	p.guardrailMu.RLock()
	id = p.guardrailID
	version = p.guardrailVersion
	p.guardrailMu.RUnlock()

	if id == "" {
		id = strings.TrimSpace(os.Getenv("BEDROCK_GUARDRAIL_ID"))
		if id != "" {
			version = strings.TrimSpace(os.Getenv("BEDROCK_GUARDRAIL_VERSION"))
		}
	}
	if id != "" && version == "" {
		version = "DRAFT"
	}
	return id, version
}

func parseGuardrailModel(raw string) (id, version string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= len("guardrail:") || !strings.EqualFold(trimmed[:len("guardrail:")], "guardrail:") {
		return "", "", false
	}
	rest := strings.TrimSpace(trimmed[len("guardrail:"):])
	if rest == "" {
		return "", "", false
	}

	if strings.HasPrefix(strings.ToLower(rest), "arn:") {
		// ARN format has 5 colons (arn:partition:service:region:account:resource);
		// an optional 6th colon separates the guardrail version suffix.
		if strings.Count(rest, ":") >= 6 {
			lastColon := strings.LastIndex(rest, ":")
			id = strings.TrimSpace(rest[:lastColon])
			version = strings.TrimSpace(rest[lastColon+1:])
		} else {
			id = rest
		}
	} else if idPart, verPart, hasColon := strings.Cut(rest, ":"); hasColon {
		id = strings.TrimSpace(idPart)
		version = strings.TrimSpace(verPart)
	} else {
		id = rest
	}

	if id == "" {
		return "", "", false
	}
	if version == "" {
		version = "DRAFT"
	}
	return id, version, true
}

func extractModerationTexts(req *openai.ModerationRequest) []string {
	if req == nil {
		return nil
	}
	if len(req.Input) > 0 {
		return req.Input
	}
	var texts []string
	for _, part := range req.MultiModalInput {
		if strings.EqualFold(strings.TrimSpace(part.Type), "text") && part.Text != nil {
			texts = append(texts, *part.Text)
		}
	}
	return texts
}

func mapBedrockGuardrailResult(output *bedrockruntime.ApplyGuardrailOutput) openai.ModerationResult {
	var res openai.ModerationResult
	if output == nil {
		return res
	}
	if output.Action == types.GuardrailActionGuardrailIntervened {
		res.Flagged = true
	}

	for _, assessment := range output.Assessments {
		if assessment.ContentPolicy != nil {
			for _, filter := range assessment.ContentPolicy.Filters {
				score := bedrockFilterConfidenceScore(filter.Confidence)
				triggered := filter.Action == types.GuardrailContentPolicyActionBlocked ||
					(filter.Detected != nil && *filter.Detected)
				if triggered && score < 0.5 {
					score = 0.85
				}

				switch filter.Type {
				case types.GuardrailContentFilterTypeHate:
					res.CategoryScores.Hate = maxFloat32(res.CategoryScores.Hate, score)
					if triggered {
						res.Categories.Hate = true
						res.Flagged = true
					}
				case types.GuardrailContentFilterTypeViolence:
					res.CategoryScores.Violence = maxFloat32(res.CategoryScores.Violence, score)
					if triggered {
						res.Categories.Violence = true
						res.Flagged = true
					}
				case types.GuardrailContentFilterTypeSexual:
					res.CategoryScores.Sexual = maxFloat32(res.CategoryScores.Sexual, score)
					if triggered {
						res.Categories.Sexual = true
						res.Flagged = true
					}
				case types.GuardrailContentFilterTypeInsults:
					res.CategoryScores.Harassment = maxFloat32(res.CategoryScores.Harassment, score)
					if triggered {
						res.Categories.Harassment = true
						res.Flagged = true
					}
				case types.GuardrailContentFilterTypeMisconduct, types.GuardrailContentFilterTypePromptAttack:
					res.CategoryScores.Illicit = maxFloat32(res.CategoryScores.Illicit, score)
					if triggered {
						res.Categories.Illicit = true
						res.Flagged = true
					}
				}
			}
		}

		if assessment.TopicPolicy != nil {
			for _, topic := range assessment.TopicPolicy.Topics {
				if topic.Action == types.GuardrailTopicPolicyActionBlocked || (topic.Detected != nil && *topic.Detected) {
					res.Flagged = true
					res.Categories.Illicit = true
					res.CategoryScores.Illicit = maxFloat32(res.CategoryScores.Illicit, 0.9)
				}
			}
		}

		if assessment.WordPolicy != nil {
			for _, cw := range assessment.WordPolicy.CustomWords {
				if cw.Action == types.GuardrailWordPolicyActionBlocked || (cw.Detected != nil && *cw.Detected) {
					res.Flagged = true
					res.Categories.Harassment = true
					res.CategoryScores.Harassment = maxFloat32(res.CategoryScores.Harassment, 0.9)
				}
			}
			for _, mw := range assessment.WordPolicy.ManagedWordLists {
				if mw.Action == types.GuardrailWordPolicyActionBlocked || (mw.Detected != nil && *mw.Detected) {
					res.Flagged = true
					res.Categories.Harassment = true
					res.CategoryScores.Harassment = maxFloat32(res.CategoryScores.Harassment, 0.9)
				}
			}
		}

		if assessment.SensitiveInformationPolicy != nil {
			for _, pii := range assessment.SensitiveInformationPolicy.PiiEntities {
				if pii.Action == types.GuardrailSensitiveInformationPolicyActionBlocked ||
					pii.Action == types.GuardrailSensitiveInformationPolicyActionAnonymized ||
					(pii.Detected != nil && *pii.Detected) {
					res.Flagged = true
					res.Categories.Illicit = true
					res.CategoryScores.Illicit = maxFloat32(res.CategoryScores.Illicit, 0.9)
				}
			}
			for _, rx := range assessment.SensitiveInformationPolicy.Regexes {
				if rx.Action == types.GuardrailSensitiveInformationPolicyActionBlocked ||
					rx.Action == types.GuardrailSensitiveInformationPolicyActionAnonymized ||
					(rx.Detected != nil && *rx.Detected) {
					res.Flagged = true
					res.Categories.Illicit = true
					res.CategoryScores.Illicit = maxFloat32(res.CategoryScores.Illicit, 0.9)
				}
			}
		}
	}

	return res
}

func bedrockFilterConfidenceScore(conf types.GuardrailContentFilterConfidence) float32 {
	switch conf {
	case types.GuardrailContentFilterConfidenceHigh:
		return 0.95
	case types.GuardrailContentFilterConfidenceMedium:
		return 0.65
	case types.GuardrailContentFilterConfidenceLow:
		return 0.35
	default:
		return 0.0
	}
}

func maxFloat32(a, b float32) float32 {
	if b > a {
		return b
	}
	return a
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
		ModelId:     aws.String(pingModelIDForRegion(p.region)),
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
	provider.CloseIdleConnectionsIfDedicated(p.httpClient)
	return nil
}

func regionInferencePrefix(region string) string {
	r := strings.ToLower(strings.TrimSpace(region))
	switch {
	case strings.HasPrefix(r, "eu-"):
		return "eu."
	case strings.HasPrefix(r, "ap-"):
		return "apac."
	case strings.HasPrefix(r, "us-"):
		return "us."
	default:
		return "global."
	}
}

func pingModelIDForRegion(region string) string {
	return regionInferencePrefix(region) + pingModelSuffix
}

func isExplicitBedrockID(model string) bool {
	if strings.HasPrefix(model, "arn:aws:bedrock:") {
		return true
	}
	prefixes := []string{
		"anthropic.", "us.anthropic.", "eu.anthropic.", "apac.anthropic.", "global.anthropic.",
		"amazon.", "us.amazon.", "eu.amazon.", "apac.amazon.", "global.amazon.",
		"meta.", "us.meta.", "eu.meta.", "apac.meta.", "global.meta.",
		"mistral.", "us.mistral.", "eu.mistral.", "apac.mistral.", "global.mistral.",
		"cohere.", "us.cohere.", "eu.cohere.", "apac.cohere.", "global.cohere.",
		"stability.",
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

func mapModelName(openaiModel string) string {
	return mapModelNameForRegion(openaiModel, "us-east-1")
}

func mapModelNameForRegion(openaiModel, region string) string {
	trimmed := strings.TrimSpace(openaiModel)
	if isExplicitBedrockID(trimmed) {
		return trimmed
	}

	prefix := regionInferencePrefix(region)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(lower, "claude"):
		switch {
		case strings.Contains(lower, "opus-5-5") || strings.Contains(lower, "opus-5.5"):
			return prefix + "anthropic.claude-opus-5-5"
		case strings.Contains(lower, "sonnet-5-5") || strings.Contains(lower, "sonnet-5.5"):
			return prefix + "anthropic.claude-sonnet-5-5"
		case strings.Contains(lower, "haiku-5-5") || strings.Contains(lower, "haiku-5.5"):
			return prefix + "anthropic.claude-haiku-5-5"
		case strings.Contains(lower, "opus-4-6") || strings.Contains(lower, "opus-4.6"):
			return prefix + "anthropic.claude-opus-4-6"
		case strings.Contains(lower, "sonnet-4-6") || strings.Contains(lower, "sonnet-4.6"):
			return prefix + "anthropic.claude-sonnet-4-6"
		case strings.Contains(lower, "haiku-4-5") || strings.Contains(lower, "haiku-4.5"):
			return prefix + "anthropic.claude-haiku-4-5-20251001-v1:0"
		default:
			return prefix + defaultModelSuffix
		}
	case strings.Contains(lower, "nova"):
		switch {
		case strings.Contains(lower, "lite"):
			return prefix + "amazon.nova-lite-v1:0"
		case strings.Contains(lower, "micro"):
			return prefix + "amazon.nova-micro-v1:0"
		default:
			return prefix + "amazon.nova-pro-v1:0"
		}
	case strings.Contains(lower, "llama"):
		return prefix + "meta.llama3-3-70b-instruct-v1:0"
	case strings.Contains(lower, "titan"):
		return "amazon.titan-text-express-v1"
	case strings.Contains(lower, "mistral"):
		return "mistral.mistral-large-2407-v1:0"
	case strings.Contains(lower, "cohere") || strings.Contains(lower, "command"):
		return "cohere.command-r-plus-v1:0"
	default:
		return prefix + defaultModelSuffix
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
	case strings.Contains(modelId, "mistral."):
		return createMistralPayload(openaiRequest)
	case strings.Contains(modelId, "cohere."):
		return createCoherePayload(openaiRequest)
	default:
		return nil, fmt.Errorf("unsupported model: %s", modelId)
	}
}

func supportsBedrockStreaming(modelId string) bool {
	return strings.Contains(modelId, "anthropic.claude") ||
		strings.Contains(modelId, "amazon.nova") ||
		strings.Contains(modelId, "meta.llama") ||
		strings.Contains(modelId, "amazon.titan") ||
		strings.Contains(modelId, "mistral.") ||
		strings.Contains(modelId, "cohere.")
}

func createBedrockStreamPayload(openaiRequest *openai.ChatCompletionRequest, modelId string) ([]byte, error) {
	if !supportsBedrockStreaming(modelId) {
		return nil, fmt.Errorf("unsupported streaming model: %s", modelId)
	}
	return createBedrockPayload(openaiRequest, modelId)
}

func buildClaudeImageBlock(img *openai.ImageURL) (map[string]any, error) {
	if img == nil || strings.TrimSpace(img.URL) == "" {
		return nil, fmt.Errorf("image_url is required")
	}
	rawURL := strings.TrimSpace(img.URL)
	if strings.HasPrefix(rawURL, "data:") {
		commaIdx := strings.IndexByte(rawURL, ',')
		if commaIdx < 0 {
			return nil, fmt.Errorf("invalid image data URI: missing comma separator")
		}
		meta := rawURL[len("data:"):commaIdx]
		data := strings.TrimSpace(rawURL[commaIdx+1:])
		if data == "" || !strings.Contains(meta, ";base64") {
			return nil, fmt.Errorf("invalid image data URI: expected base64 encoding and non-empty data")
		}
		mediaType := strings.TrimSpace(strings.Split(meta, ";")[0])
		if mediaType == "" {
			mediaType = "image/png"
		}
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mediaType,
				"data":       data,
			},
		}, nil
	}
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type": "url",
				"url":  rawURL,
			},
		}, nil
	}
	return nil, fmt.Errorf("unsupported image URL scheme for Bedrock Claude")
}

func parseToolCallInput(rawArgs string) map[string]any {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return map[string]any{}
	}
	return obj
}

func createClaudePayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	messages := make([]map[string]any, 0, len(openaiRequest.Messages))
	var systemParts []string
	var pendingToolResults []map[string]any

	flushToolResults := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": pendingToolResults,
		})
		pendingToolResults = nil
	}

	for _, msg := range openaiRequest.Messages {
		roleLower := strings.ToLower(strings.TrimSpace(msg.Role))
		if roleLower == "system" || roleLower == "developer" {
			if text := extractMessageText(msg); text != "" {
				systemParts = append(systemParts, text)
			}
			continue
		}

		if roleLower == "tool" {
			toolUseID := ""
			if msg.ToolCallId != nil {
				toolUseID = *msg.ToolCallId
			}
			trBlock := map[string]any{
				"type":        "tool_result",
				"tool_use_id": toolUseID,
				"content":     extractMessageText(msg),
			}
			if msg.IsError != nil && *msg.IsError {
				trBlock["is_error"] = true
			}
			pendingToolResults = append(pendingToolResults, trBlock)
			continue
		}

		flushToolResults()

		if roleLower == "assistant" {
			text := extractMessageText(msg)
			if len(msg.ToolCalls) > 0 {
				blocks := make([]map[string]any, 0, len(msg.ToolCalls)+1)
				if text != "" {
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": text,
					})
				}
				for _, tc := range msg.ToolCalls {
					if tc.Function == nil {
						continue
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    tc.Id,
						"name":  tc.Function.Name,
						"input": parseToolCallInput(tc.Function.Arguments),
					})
				}
				messages = append(messages, map[string]any{
					"role":    "assistant",
					"content": blocks,
				})
				continue
			}
			messages = append(messages, map[string]any{
				"role":    "assistant",
				"content": text,
			})
			continue
		}

		// User message (check for multimodal image parts).
		hasImage := false
		if msg.Content != nil {
			for _, part := range msg.Content.Parts {
				if part.Type == "image_url" || part.Type == "image" {
					hasImage = true
					break
				}
			}
		}

		if hasImage {
			blocks := make([]map[string]any, 0, len(msg.Content.Parts))
			for _, part := range msg.Content.Parts {
				switch part.Type {
				case "image_url", "image":
					imgBlock, err := buildClaudeImageBlock(part.GetImageURL())
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, imgBlock)
				default:
					if part.HasText() {
						blocks = append(blocks, map[string]any{
							"type": "text",
							"text": part.GetText(),
						})
					}
				}
			}
			messages = append(messages, map[string]any{
				"role":    "user",
				"content": blocks,
			})
			continue
		}

		messages = append(messages, map[string]any{
			"role":    "user",
			"content": extractMessageText(msg),
		})
	}
	flushToolResults()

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

	thinkingEnabled := openaiRequest.Thinking != nil && strings.EqualFold(openaiRequest.Thinking.Type, "enabled")
	if thinkingEnabled {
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
		// Bedrock Claude with extended thinking rejects top_p and any temperature != 1.0.
		if openaiRequest.Temperature != nil && *openaiRequest.Temperature == 1.0 {
			payload["temperature"] = *openaiRequest.Temperature
		}
	} else {
		if openaiRequest.Temperature != nil {
			payload["temperature"] = *openaiRequest.Temperature
		}
		if openaiRequest.TopP != nil {
			payload["top_p"] = *openaiRequest.TopP
		}
	}

	if openaiRequest.StopSequences != nil {
		payload["stop_sequences"] = openaiRequest.StopSequences.Sequences
	}

	if len(openaiRequest.Tools) > 0 {
		claudeTools := make([]map[string]any, 0, len(openaiRequest.Tools))
		for _, tool := range openaiRequest.Tools {
			if strings.TrimSpace(tool.Function.Name) == "" {
				continue
			}
			var inputSchema any = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
			if tool.Function.Parameters != nil {
				inputSchema = tool.Function.Parameters
			}
			t := map[string]any{
				"name":         tool.Function.Name,
				"input_schema": inputSchema,
			}
			if tool.Function.Description != nil && *tool.Function.Description != "" {
				t["description"] = *tool.Function.Description
			}
			claudeTools = append(claudeTools, t)
		}
		if len(claudeTools) > 0 {
			payload["tools"] = claudeTools
		}
	}

	if openaiRequest.ToolChoice != nil {
		var tc map[string]any
		if openaiRequest.ToolChoice.Value != nil {
			switch strings.ToLower(strings.TrimSpace(string(*openaiRequest.ToolChoice.Value))) {
			case "auto":
				tc = map[string]any{"type": "auto"}
			case "required":
				tc = map[string]any{"type": "any"}
			case "none":
				tc = map[string]any{"type": "none"}
			}
		} else if openaiRequest.ToolChoice.Struct != nil && openaiRequest.ToolChoice.Struct.Function != nil && strings.TrimSpace(openaiRequest.ToolChoice.Struct.Function.Name) != "" {
			tc = map[string]any{
				"type": "tool",
				"name": openaiRequest.ToolChoice.Struct.Function.Name,
			}
		}
		if tc != nil {
			if openaiRequest.ParallelToolCalls != nil && !*openaiRequest.ParallelToolCalls && tc["type"] != "none" {
				tc["disable_parallel_tool_use"] = true
			}
			payload["tool_choice"] = tc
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
	prompt.WriteString("<|begin_of_text|>")
	for _, msg := range openaiRequest.Messages {
		if text := extractMessageText(msg); text != "" {
			role := strings.ToLower(strings.TrimSpace(msg.Role))
			if role == "" {
				role = "user"
			}
			fmt.Fprintf(&prompt, "<|start_header_id|>%s<|end_header_id|>\n\n%s<|eot_id|>", role, text)
		}
	}
	prompt.WriteString("<|start_header_id|>assistant<|end_header_id|>\n\n")

	payload := map[string]any{
		"prompt":      prompt.String(),
		"max_gen_len": 512,
		"temperature": 0.7,
		"top_p":       0.9,
	}

	if openaiRequest.MaxTokens != nil {
		payload["max_gen_len"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.MaxCompletionTokens != nil {
		payload["max_gen_len"] = *openaiRequest.MaxCompletionTokens
	}
	if openaiRequest.Temperature != nil {
		payload["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		payload["top_p"] = *openaiRequest.TopP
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
	if openaiRequest.MaxCompletionTokens != nil {
		genConfig["maxTokenCount"] = *openaiRequest.MaxCompletionTokens
	}
	if openaiRequest.Temperature != nil {
		genConfig["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		genConfig["topP"] = *openaiRequest.TopP
	}
	if openaiRequest.StopSequences != nil && len(openaiRequest.StopSequences.Sequences) > 0 {
		genConfig["stopSequences"] = openaiRequest.StopSequences.Sequences
	}

	payload := map[string]any{
		"inputText":            prompt.String(),
		"textGenerationConfig": genConfig,
	}
	return json.Marshal(payload)
}

func createMistralPayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	var systemParts []string
	var prompt strings.Builder
	prompt.WriteString("<s>")

	for _, msg := range openaiRequest.Messages {
		text := extractMessageText(msg)
		if text == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			systemParts = append(systemParts, text)
		case "assistant":
			fmt.Fprintf(&prompt, " %s</s>", text)
		default:
			userText := text
			if len(systemParts) > 0 {
				userText = strings.Join(systemParts, "\n") + "\n\n" + userText
				systemParts = nil
			}
			fmt.Fprintf(&prompt, "[INST] %s [/INST]", userText)
		}
	}
	if len(systemParts) > 0 {
		fmt.Fprintf(&prompt, "[INST] %s [/INST]", strings.Join(systemParts, "\n"))
	}

	payload := map[string]any{
		"prompt":     prompt.String(),
		"max_tokens": 512,
	}
	if openaiRequest.MaxTokens != nil {
		payload["max_tokens"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.MaxCompletionTokens != nil {
		payload["max_tokens"] = *openaiRequest.MaxCompletionTokens
	}
	if openaiRequest.Temperature != nil {
		payload["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		payload["top_p"] = *openaiRequest.TopP
	}
	if openaiRequest.StopSequences != nil && len(openaiRequest.StopSequences.Sequences) > 0 {
		payload["stop"] = openaiRequest.StopSequences.Sequences
	}

	return json.Marshal(payload)
}

func createCoherePayload(openaiRequest *openai.ChatCompletionRequest) ([]byte, error) {
	var systemParts []string
	type turn struct {
		role string
		text string
	}
	var turns []turn
	for _, msg := range openaiRequest.Messages {
		text := extractMessageText(msg)
		if text == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "system" || role == "developer" {
			systemParts = append(systemParts, text)
			continue
		}
		cRole := "USER"
		if role == "assistant" {
			cRole = "CHATBOT"
		}
		turns = append(turns, turn{role: cRole, text: text})
	}

	message := ""
	var history []map[string]any
	if len(turns) > 0 {
		message = turns[len(turns)-1].text
		if len(turns) > 1 {
			history = make([]map[string]any, 0, len(turns)-1)
			for _, t := range turns[:len(turns)-1] {
				history = append(history, map[string]any{
					"role":    t.role,
					"message": t.text,
				})
			}
		}
	}

	payload := map[string]any{
		"message": message,
	}
	if len(systemParts) > 0 {
		payload["preamble"] = strings.Join(systemParts, "\n")
	}
	if len(history) > 0 {
		payload["chat_history"] = history
	}
	if openaiRequest.MaxTokens != nil {
		payload["max_tokens"] = *openaiRequest.MaxTokens
	}
	if openaiRequest.MaxCompletionTokens != nil {
		payload["max_tokens"] = *openaiRequest.MaxCompletionTokens
	}
	if openaiRequest.Temperature != nil {
		payload["temperature"] = *openaiRequest.Temperature
	}
	if openaiRequest.TopP != nil {
		payload["p"] = *openaiRequest.TopP
	}
	if openaiRequest.StopSequences != nil && len(openaiRequest.StopSequences.Sequences) > 0 {
		payload["stop_sequences"] = openaiRequest.StopSequences.Sequences
	}
	if openaiRequest.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *openaiRequest.FrequencyPenalty
	}
	if openaiRequest.PresencePenalty != nil {
		payload["presence_penalty"] = *openaiRequest.PresencePenalty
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
	case strings.Contains(modelId, "mistral."):
		return parseMistralResponse(responseBody, originalModel)
	case strings.Contains(modelId, "cohere."):
		return parseCohereResponse(responseBody, originalModel)
	default:
		return nil, fmt.Errorf("unsupported model: %s", modelId)
	}
}

func mapClaudeStopReason(stopReason string) string {
	switch stopReason {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

func parseClaudeResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var claudeResp struct {
		Content []struct {
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Type     string          `json:"type"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens              int32 `json:"input_tokens"`
			OutputTokens             int32 `json:"output_tokens"`
			CacheReadInputTokens     int32 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int32 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
		StopReason string `json:"stop_reason"`
	}

	if err := json.Unmarshal(responseBody, &claudeResp); err != nil {
		return nil, fmt.Errorf("failed to parse Claude response: %w", err)
	}

	var content strings.Builder
	var thinking strings.Builder
	var toolCalls []openai.ToolCall
	for _, c := range claudeResp.Content {
		switch c.Type {
		case "text":
			content.WriteString(c.Text)
		case "thinking":
			thinking.WriteString(c.Thinking)
		case "tool_use":
			args := strings.TrimSpace(string(c.Input))
			if args == "" || args == "null" {
				args = "{}"
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   c.ID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      c.Name,
					Arguments: args,
				},
			})
		}
	}

	finishReason := mapClaudeStopReason(claudeResp.StopReason)

	msg := openai.Message{
		Role:      "assistant",
		ToolCalls: toolCalls,
	}
	if content.Len() > 0 || len(toolCalls) == 0 {
		contentStr := content.String()
		msg.Content = &openai.MessageContent{String: &contentStr}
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
	if claudeResp.Usage.CacheReadInputTokens > 0 || claudeResp.Usage.CacheCreationInputTokens > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens:        claudeResp.Usage.CacheReadInputTokens,
			CacheCreationTokens: claudeResp.Usage.CacheCreationInputTokens,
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

func parseMistralResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var mistralResp struct {
		Outputs []struct {
			Text       string `json:"text"`
			StopReason string `json:"stop_reason"`
		} `json:"outputs"`
	}

	if err := json.Unmarshal(responseBody, &mistralResp); err != nil {
		return nil, fmt.Errorf("failed to parse Mistral response: %w", err)
	}
	if len(mistralResp.Outputs) == 0 {
		return nil, fmt.Errorf("no outputs in Mistral response")
	}

	out := mistralResp.Outputs[0]
	finishReason := "stop"
	if strings.EqualFold(out.StopReason, "length") {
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
					Content: &openai.MessageContent{String: &out.Text},
				},
				FinishReason: finishReason,
			},
		},
	}, nil
}

func parseCohereResponse(responseBody []byte, originalModel string) (*openai.ChatCompletionResponse, error) {
	var cohereResp struct {
		Text         string `json:"text"`
		FinishReason string `json:"finish_reason"`
		Meta         struct {
			BilledUnits struct {
				InputTokens  int32 `json:"input_tokens"`
				OutputTokens int32 `json:"output_tokens"`
			} `json:"billed_units"`
		} `json:"meta"`
	}

	if err := json.Unmarshal(responseBody, &cohereResp); err != nil {
		return nil, fmt.Errorf("failed to parse Cohere response: %w", err)
	}

	finishReason := "stop"
	switch strings.ToUpper(cohereResp.FinishReason) {
	case "MAX_TOKENS":
		finishReason = "length"
	case "ERROR", "ERROR_TOXIC":
		finishReason = "content_filter"
	}

	inTok := cohereResp.Meta.BilledUnits.InputTokens
	outTok := cohereResp.Meta.BilledUnits.OutputTokens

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
					Content: &openai.MessageContent{String: &cohereResp.Text},
				},
				FinishReason: finishReason,
			},
		},
		Usage: openai.Usage{
			PromptTokens:     inTok,
			CompletionTokens: outTok,
			TotalTokens:      inTok + outTok,
		},
	}, nil
}

func parseBedrockStreamChunk(chunkData []byte, modelId, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	return parseBedrockStreamChunkWithState(chunkData, modelId, originalModel, streamID, created, nil)
}

func parseBedrockStreamChunkWithState(chunkData []byte, modelId, originalModel, streamID string, created int64, state *bedrockStreamState) (*openai.ChatCompletionStreamResponse, error) {
	switch {
	case strings.Contains(modelId, "anthropic.claude"):
		return parseClaudeStreamChunkWithState(chunkData, originalModel, streamID, created, state)
	case strings.Contains(modelId, "amazon.nova"):
		return parseNovaStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "meta.llama"):
		return parseLlamaStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "amazon.titan"):
		return parseTitanStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "mistral."):
		return parseMistralStreamChunk(chunkData, originalModel, streamID, created)
	case strings.Contains(modelId, "cohere."):
		return parseCohereStreamChunk(chunkData, originalModel, streamID, created)
	default:
		return nil, fmt.Errorf("unsupported streaming model: %s", modelId)
	}
}

func parseClaudeStreamChunkWithState(chunkData []byte, originalModel, streamID string, created int64, state *bedrockStreamState) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		Type    string `json:"type"`
		Index   int32  `json:"index"`
		Message *struct {
			Usage *struct {
				InputTokens              int32 `json:"input_tokens"`
				CacheReadInputTokens     int32 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int32 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		ContentBlock *struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *struct {
			OutputTokens int32 `json:"output_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Claude stream chunk: %w", err)
	}

	switch chunk.Type {
	case "message_start":
		role := "assistant"
		var usage *openai.Usage
		if chunk.Message != nil && chunk.Message.Usage != nil {
			u := chunk.Message.Usage
			if u.InputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
				usage = &openai.Usage{
					PromptTokens: u.InputTokens,
					TotalTokens:  u.InputTokens,
				}
				if u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
					usage.PromptTokensDetails = &openai.PromptTokensDetails{
						CachedTokens:        u.CacheReadInputTokens,
						CacheCreationTokens: u.CacheCreationInputTokens,
					}
				}
			}
		}
		return &openai.ChatCompletionStreamResponse{
			Id:      streamID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   originalModel,
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{Role: &role},
				},
			},
			Usage: usage,
		}, nil
	case "content_block_start":
		if chunk.ContentBlock != nil && chunk.ContentBlock.Type == "tool_use" {
			var tcIdx int32
			if state != nil {
				tcIdx = state.nextToolCallIdx
				state.nextToolCallIdx++
				if state.blockToToolIdx == nil {
					state.blockToToolIdx = make(map[int32]int32)
				}
				state.blockToToolIdx[chunk.Index] = tcIdx
			}
			tcID := chunk.ContentBlock.ID
			tcType := "function"
			return &openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   originalModel,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{
								{
									Index: &tcIdx,
									Id:    &tcID,
									Type:  &tcType,
									Function: &openai.FunctionCall{
										Name:      chunk.ContentBlock.Name,
										Arguments: "",
									},
								},
							},
						},
					},
				},
			}, nil
		}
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
		case "input_json_delta":
			var tcIdx int32
			if state != nil && state.blockToToolIdx != nil {
				if mapped, ok := state.blockToToolIdx[chunk.Index]; ok {
					tcIdx = mapped
				}
			}
			return &openai.ChatCompletionStreamResponse{
				Id:      streamID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   originalModel,
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{
								{
									Index: &tcIdx,
									Function: &openai.FunctionCall{
										Arguments: chunk.Delta.PartialJSON,
									},
								},
							},
						},
					},
				},
			}, nil
		}
	case "message_delta":
		if chunk.Delta.StopReason != "" || chunk.Usage != nil {
			var fr *string
			if chunk.Delta.StopReason != "" {
				mapped := mapClaudeStopReason(chunk.Delta.StopReason)
				fr = &mapped
			}
			var usage *openai.Usage
			if chunk.Usage != nil {
				usage = &openai.Usage{
					CompletionTokens: chunk.Usage.OutputTokens,
					TotalTokens:      chunk.Usage.OutputTokens,
				}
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
						FinishReason: fr,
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

func parseMistralStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		Outputs []struct {
			Text       string  `json:"text"`
			StopReason *string `json:"stop_reason"`
		} `json:"outputs"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Mistral stream chunk: %w", err)
	}
	if len(chunk.Outputs) == 0 {
		return nil, nil
	}

	out := chunk.Outputs[0]
	var delta openai.MessageDelta
	hasContent := out.Text != ""
	if hasContent {
		text := out.Text
		delta.Content = &text
	}

	var finishReason *string
	if out.StopReason != nil && strings.TrimSpace(*out.StopReason) != "" {
		fr := "stop"
		if strings.EqualFold(strings.TrimSpace(*out.StopReason), "length") {
			fr = "length"
		}
		finishReason = &fr
	}

	if !hasContent && finishReason == nil {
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
	}, nil
}

func parseCohereStreamChunk(chunkData []byte, originalModel, streamID string, created int64) (*openai.ChatCompletionStreamResponse, error) {
	var chunk struct {
		EventType    string `json:"event_type"`
		Text         string `json:"text"`
		IsFinished   bool   `json:"is_finished"`
		FinishReason string `json:"finish_reason"`
		Response     *struct {
			Meta struct {
				BilledUnits struct {
					InputTokens  int32 `json:"input_tokens"`
					OutputTokens int32 `json:"output_tokens"`
				} `json:"billed_units"`
			} `json:"meta"`
		} `json:"response"`
	}

	if err := json.Unmarshal(chunkData, &chunk); err != nil {
		return nil, fmt.Errorf("failed to parse Cohere stream chunk: %w", err)
	}

	var delta openai.MessageDelta
	hasContent := chunk.Text != ""
	if hasContent {
		text := chunk.Text
		delta.Content = &text
	}

	var finishReason *string
	if chunk.FinishReason != "" || chunk.IsFinished || chunk.EventType == "stream-end" {
		fr := "stop"
		switch strings.ToUpper(chunk.FinishReason) {
		case "MAX_TOKENS":
			fr = "length"
		case "ERROR", "ERROR_TOXIC":
			fr = "content_filter"
		}
		finishReason = &fr
	}

	var usage *openai.Usage
	if chunk.Response != nil {
		inTok := chunk.Response.Meta.BilledUnits.InputTokens
		outTok := chunk.Response.Meta.BilledUnits.OutputTokens
		if inTok > 0 || outTok > 0 {
			usage = &openai.Usage{
				PromptTokens:     inTok,
				CompletionTokens: outTok,
				TotalTokens:      inTok + outTok,
			}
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
