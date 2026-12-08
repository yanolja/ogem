package vertex

import (
	"context"
	"encoding/base64"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const (
	pingModel             = "gemini-3.8-flash"
	defaultEmbeddingModel = "gemini-embedding-2"
	defaultImageModel     = "imagen-4.0-generate-001"
	maxSchemaDepth        = 32
	maxSchemaNodes        = 2048
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

type geminiModels interface {
	GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error)
}

type Endpoint struct {
	client          *genai.Client
	models          geminiModels
	region          string
	imageDownloader *image.Downloader
}

func NewEndpoint(projectId string, region string) (*Endpoint, error) {
	if strings.TrimSpace(projectId) == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	if strings.TrimSpace(region) == "" {
		return nil, fmt.Errorf("vertex region is required")
	}

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		Project:  projectId,
		Location: region,
		Backend:  genai.BackendVertexAI,
	})
	if err != nil {
		return nil, err
	}
	return &Endpoint{
		client: client,
		models: client.Models,
		region: region,
	}, nil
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

func (ep *Endpoint) getModels() (geminiModels, error) {
	if ep.models != nil {
		return ep.models, nil
	}
	if ep.client != nil && ep.client.Models != nil {
		return ep.client.Models, nil
	}
	return nil, fmt.Errorf("vertex client is not initialized")
}

func (ep *Endpoint) processImageURL(ctx context.Context, imageURL *openai.ImageURL) (*genai.Part, error) {
	if ep.imageDownloader == nil {
		return nil, fmt.Errorf("image downloader is not configured")
	}
	if imageURL == nil || strings.TrimSpace(imageURL.URL) == "" {
		return nil, fmt.Errorf("image url is required")
	}

	imageData, err := ep.imageDownloader.Download(ctx, imageURL.URL)
	if err != nil {
		return nil, fmt.Errorf("failed to process image: %w", err)
	}
	if !image.IsImageMimeType(imageData.MimeType) {
		return nil, fmt.Errorf("invalid image format: %s", imageData.MimeType)
	}

	return &genai.Part{
		InlineData: &genai.Blob{
			MIMEType: imageData.MimeType,
			Data:     imageData.Data,
		},
	}, nil
}

func (ep *Endpoint) buildContents(ctx context.Context, messages []openai.Message) ([]*genai.Content, error) {
	history, messageToSend, err := ep.toGeminiMessages(ctx, messages)
	if err != nil {
		return nil, err
	}
	if messageToSend == nil {
		return nil, fmt.Errorf("at least one non-system message is required")
	}
	contents := make([]*genai.Content, 0, len(history)+1)
	contents = append(contents, history...)
	contents = append(contents, messageToSend)
	return contents, nil
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	config, err := toGeminiConfig(openaiRequest)
	if err != nil {
		return nil, err
	}

	contents, err := ep.buildContents(ctx, openaiRequest.Messages)
	if err != nil {
		return nil, err
	}

	geminiResponse, err := models.GenerateContent(ctx, openaiRequest.Model, contents, config)
	if err != nil {
		return nil, err
	}

	openaiResponse, err := toOpenAiResponse(geminiResponse)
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

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}
		models, err := ep.getModels()
		if err != nil {
			errorCh <- err
			return
		}

		config, err := toGeminiConfig(openaiRequest)
		if err != nil {
			errorCh <- err
			return
		}

		contents, err := ep.buildContents(ctx, openaiRequest.Messages)
		if err != nil {
			errorCh <- err
			return
		}

		streamID := ""
		created := time.Now().Unix()
		sentRole := false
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

		for resp, err := range models.GenerateContentStream(ctx, openaiRequest.Model, contents, config) {
			if err != nil {
				if ctx.Err() == nil {
					errorCh <- err
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			if resp == nil {
				continue
			}

			var usage *openai.Usage
			if resp.UsageMetadata != nil {
				u := toOpenAiUsage(resp.UsageMetadata)
				usage = &u
			}

			if !sentRole {
				role := "assistant"
				sentRole = true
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
			}

			emittedChoice := false
			for _, candidate := range resp.Candidates {
				if candidate == nil {
					continue
				}
				var finishReason *string
				if candidate.FinishReason != "" && candidate.FinishReason != genai.FinishReasonUnspecified {
					fr := toOpenAiFinishReason(candidate.FinishReason)
					finishReason = &fr
				}

				if candidate.Content != nil {
					for partIdx, part := range candidate.Content.Parts {
						if part == nil {
							continue
						}
						delta := openai.MessageDelta{}
						encodedSig := encodeThoughtSignature(part.ThoughtSignature)
						switch {
						case part.Thought && part.Text != "":
							thinking := part.Text
							delta.ReasoningContent = &thinking
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.Text != "":
							text := part.Text
							delta.Content = &text
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.FunctionCall != nil:
							argsJSON, err := utils.MapToJson(part.FunctionCall.Args)
							if err != nil {
								errorCh <- err
								return
							}
							toolIdx := nextToolIdx
							nextToolIdx++
							id := fmt.Sprintf("tool-%s-%d-%d", part.FunctionCall.Name, candidate.Index, partIdx)
							fnType := "function"
							delta.ToolCalls = []openai.ToolCallDelta{
								{
									Index: &toolIdx,
									Id:    &id,
									Type:  &fnType,
									Function: &openai.FunctionCall{
										Name:      part.FunctionCall.Name,
										Arguments: argsJSON,
									},
									ThoughtSignature: encodedSig,
								},
							}
						case encodedSig != "":
							sig := encodedSig
							delta.ThoughtSignature = &sig
						default:
							continue
						}

						emittedChoice = true
						if !emit(&openai.ChatCompletionStreamResponse{
							Choices: []openai.ChoiceDelta{
								{
									Index: candidate.Index,
									Delta: delta,
								},
							},
						}) {
							return
						}
					}
				}

				if finishReason != nil {
					emittedChoice = true
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index:        candidate.Index,
								Delta:        openai.MessageDelta{},
								FinishReason: finishReason,
							},
						},
						Usage: usage,
					}) {
						return
					}
					usage = nil
				}
			}

			if usage != nil && !emittedChoice {
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{},
					Usage:   usage,
				}) {
					return
				}
			}
		}
	}()

	return responseCh, errorCh
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if len(embeddingRequest.Input) == 0 {
		return nil, fmt.Errorf("embedding input is required")
	}

	contents := make([]*genai.Content, len(embeddingRequest.Input))
	for i, text := range embeddingRequest.Input {
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("embedding input at index %d is empty", i)
		}
		contents[i] = genai.NewContentFromText(text, genai.RoleUser)
	}

	model := strings.TrimSpace(embeddingRequest.Model)
	if model == "" {
		model = defaultEmbeddingModel
	}

	var config *genai.EmbedContentConfig
	if embeddingRequest.Dimensions != nil {
		if *embeddingRequest.Dimensions <= 0 {
			return nil, fmt.Errorf("dimensions must be positive, got %d", *embeddingRequest.Dimensions)
		}
		dim := *embeddingRequest.Dimensions
		config = &genai.EmbedContentConfig{
			OutputDimensionality: &dim,
		}
	}

	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	resp, err := models.EmbedContent(ctx, model, contents, config)
	if err != nil {
		return nil, err
	}
	if resp == nil || len(resp.Embeddings) == 0 {
		return nil, fmt.Errorf("empty embedding response from Vertex AI provider")
	}

	data := make([]openai.EmbeddingObject, len(resp.Embeddings))
	for i, emb := range resp.Embeddings {
		if emb == nil {
			return nil, fmt.Errorf("embedding at index %d is empty", i)
		}
		data[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: emb.Values,
			Index:     clampIntToInt32(i),
		}
	}

	return &openai.EmbeddingResponse{
		Object: "list",
		Data:   data,
		Model:  model,
		Usage:  toOpenAIEmbeddingUsage(resp, embeddingRequest.Input),
	}, nil
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	prompt := strings.TrimSpace(imageRequest.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	model := defaultImageModel
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		model = strings.TrimSpace(*imageRequest.Model)
	}

	numImages := int32(1)
	if imageRequest.N != nil {
		if *imageRequest.N <= 0 {
			return nil, fmt.Errorf("n must be positive, got %d", *imageRequest.N)
		}
		numImages = *imageRequest.N
	}

	aspectRatio, err := mapSizeToAspectRatio(imageRequest.Size)
	if err != nil {
		return nil, err
	}

	if imageRequest.ResponseFormat != nil {
		rf := strings.ToLower(strings.TrimSpace(*imageRequest.ResponseFormat))
		if rf != "" && rf != "b64_json" && rf != "url" {
			return nil, fmt.Errorf("unsupported response_format: %s", *imageRequest.ResponseFormat)
		}
	}

	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	if isGeminiMultimodalImageModel(model) {
		return generateMultimodalImages(ctx, models, model, prompt, numImages, aspectRatio)
	}

	imgConfig := &genai.GenerateImagesConfig{
		NumberOfImages: numImages,
		AspectRatio:    aspectRatio,
		OutputMIMEType: "image/png",
	}
	resp, err := models.GenerateImages(ctx, model, prompt, imgConfig)
	if err != nil {
		return nil, err
	}
	if resp == nil || len(resp.GeneratedImages) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	data := make([]openai.ImageData, 0, len(resp.GeneratedImages))
	for _, generated := range resp.GeneratedImages {
		if generated == nil || generated.Image == nil {
			continue
		}
		var item openai.ImageData
		switch {
		case len(generated.Image.ImageBytes) > 0:
			b64 := base64.StdEncoding.EncodeToString(generated.Image.ImageBytes)
			item.B64JSON = &b64
		case generated.Image.GCSURI != "":
			uri := generated.Image.GCSURI
			item.URL = &uri
		default:
			continue
		}
		if generated.EnhancedPrompt != "" {
			revised := generated.EnhancedPrompt
			item.RevisedPrompt = &revised
		}
		data = append(data, item)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    data,
	}, nil
}

func generateMultimodalImages(
	ctx context.Context,
	models geminiModels,
	model string,
	prompt string,
	numImages int32,
	aspectRatio string,
) (*openai.ImageGenerationResponse, error) {
	cfg := &genai.GenerateContentConfig{
		ResponseModalities: []string{string(genai.ModalityImage)},
	}
	if aspectRatio != "" {
		cfg.ImageConfig = &genai.ImageConfig{AspectRatio: aspectRatio}
	}
	if numImages > 1 {
		cfg.CandidateCount = numImages
	}

	resp, err := models.GenerateContent(ctx, model, genai.Text(prompt), cfg)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("empty image generation response")
	}

	var data []openai.ImageData
	for _, candidate := range resp.Candidates {
		if candidate == nil || candidate.Content == nil {
			continue
		}
		for _, part := range candidate.Content.Parts {
			if part == nil || part.InlineData == nil || len(part.InlineData.Data) == 0 {
				continue
			}
			b64 := base64.StdEncoding.EncodeToString(part.InlineData.Data)
			data = append(data, openai.ImageData{
				B64JSON: &b64,
			})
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

func isGeminiMultimodalImageModel(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	normalized = strings.TrimPrefix(normalized, "models/")
	return strings.HasPrefix(normalized, "gemini-")
}

func mapSizeToAspectRatio(size *string) (string, error) {
	if size == nil {
		return "", nil
	}
	trimmed := strings.ToLower(strings.TrimSpace(*size))
	if trimmed == "" {
		return "", nil
	}
	switch trimmed {
	case "1:1", "3:4", "4:3", "9:16", "16:9":
		return trimmed, nil
	}

	parts := strings.Split(trimmed, "x")
	if len(parts) != 2 {
		return "", fmt.Errorf("unsupported image size: %q", *size)
	}
	width, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return "", fmt.Errorf("unsupported image size: %q", *size)
	}

	ratio := float64(width) / float64(height)
	type candidate struct {
		label string
		ratio float64
	}
	supported := []candidate{
		{label: "1:1", ratio: 1.0},
		{label: "4:3", ratio: 4.0 / 3.0},
		{label: "3:4", ratio: 3.0 / 4.0},
		{label: "16:9", ratio: 16.0 / 9.0},
		{label: "9:16", ratio: 9.0 / 16.0},
	}
	best := supported[0]
	bestDiff := math.Abs(ratio - best.ratio)
	for _, c := range supported[1:] {
		if diff := math.Abs(ratio - c.ratio); diff < bestDiff {
			best = c
			bestDiff = diff
		}
	}
	return best.label, nil
}

func toOpenAIEmbeddingUsage(resp *genai.EmbedContentResponse, inputs []string) openai.EmbeddingUsage {
	if resp != nil && resp.UsageMetadata != nil {
		prompt := resp.UsageMetadata.PromptTokenCount
		total := resp.UsageMetadata.TotalTokenCount
		if prompt > 0 || total > 0 {
			if total == 0 {
				total = prompt
			}
			if prompt == 0 {
				prompt = total
			}
			return openai.EmbeddingUsage{
				PromptTokens: prompt,
				TotalTokens:  total,
			}
		}
	}

	if resp != nil {
		var tokenSum float64
		for _, emb := range resp.Embeddings {
			if emb != nil && emb.Statistics != nil && emb.Statistics.TokenCount > 0 {
				tokenSum += float64(emb.Statistics.TokenCount)
			}
		}
		if tokenSum > 0 {
			tokens := clampInt64ToInt32(int64(math.Round(tokenSum)))
			return openai.EmbeddingUsage{
				PromptTokens: tokens,
				TotalTokens:  tokens,
			}
		}
		if resp.Metadata != nil && resp.Metadata.BillableCharacterCount > 0 {
			est := (int64(resp.Metadata.BillableCharacterCount) + 3) / 4
			tokens := clampInt64ToInt32(est)
			return openai.EmbeddingUsage{
				PromptTokens: tokens,
				TotalTokens:  tokens,
			}
		}
	}

	var est int64
	for _, text := range inputs {
		chars := int64(len(text))
		if chars > 0 {
			est += (chars + 3) / 4
		}
	}
	tokens := clampInt64ToInt32(est)
	return openai.EmbeddingUsage{
		PromptTokens: tokens,
		TotalTokens:  tokens,
	}
}

func clampIntToInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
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

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by Vertex AI provider")
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Vertex AI provider")
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Vertex AI provider")
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by Vertex AI provider")
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) Provider() string {
	return "vertex"
}

func (ep *Endpoint) Region() string {
	return ep.region
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	models, err := ep.getModels()
	if err != nil {
		return 0, err
	}
	config := &genai.GenerateContentConfig{MaxOutputTokens: 1}
	content := []*genai.Content{
		{
			Parts: []*genai.Part{{Text: "Ping"}},
			Role:  "user",
		},
	}

	start := time.Now()
	if _, err := models.GenerateContent(ctx, pingModel, content, config); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (ep *Endpoint) Shutdown() error {
	return nil
}

func toGeminiConfig(openaiRequest *openai.ChatCompletionRequest) (*genai.GenerateContentConfig, error) {
	config := &genai.GenerateContentConfig{}
	config.SystemInstruction = toGeminiSystemInstruction(openaiRequest)
	config.Temperature = openaiRequest.Temperature
	config.TopP = openaiRequest.TopP

	if openaiRequest.MaxTokens != nil {
		config.MaxOutputTokens = *openaiRequest.MaxTokens
	} else if openaiRequest.MaxCompletionTokens != nil {
		config.MaxOutputTokens = *openaiRequest.MaxCompletionTokens
	}

	if openaiRequest.CandidateCount != nil && *openaiRequest.CandidateCount != 1 {
		return nil, fmt.Errorf("unsupported candidate count: %d, only 1 is supported", *openaiRequest.CandidateCount)
	} else if openaiRequest.CandidateCount != nil {
		config.CandidateCount = *openaiRequest.CandidateCount
	}

	if openaiRequest.StopSequences != nil {
		config.StopSequences = openaiRequest.StopSequences.Sequences
	}

	applyGeminiThinkingConfig(config, openaiRequest)

	safetySettings, err := toGeminiSafetySettings(openaiRequest.SafetySettings)
	if err != nil {
		return nil, err
	}
	config.SafetySettings = safetySettings

	if err := setToolsAndFunctions(config, openaiRequest); err != nil {
		return nil, err
	}

	if err := setResponseFormat(config, openaiRequest); err != nil {
		return nil, err
	}

	return config, nil
}

func toGeminiSafetySettings(settings []openai.SafetySetting) ([]*genai.SafetySetting, error) {
	if len(settings) == 0 {
		return []*genai.SafetySetting{
			{Category: genai.HarmCategoryHarassment, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategoryHateSpeech, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategorySexuallyExplicit, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategoryDangerousContent, Threshold: genai.HarmBlockThresholdBlockNone},
		}, nil
	}

	result := make([]*genai.SafetySetting, len(settings))
	for i, s := range settings {
		category := strings.TrimSpace(s.Category)
		threshold := strings.TrimSpace(s.Threshold)
		if category == "" {
			return nil, fmt.Errorf("safety_settings[%d].category is required", i)
		}
		if threshold == "" {
			return nil, fmt.Errorf("safety_settings[%d].threshold is required", i)
		}
		result[i] = &genai.SafetySetting{
			Category:  genai.HarmCategory(category),
			Threshold: genai.HarmBlockThreshold(threshold),
		}
	}
	return result, nil
}

func decodeThoughtSignature(encoded string) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 thought_signature: %w", err)
	}
	return decoded, nil
}

func encodeThoughtSignature(sig []byte) string {
	if len(sig) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func applyGeminiThinkingConfig(config *genai.GenerateContentConfig, req *openai.ChatCompletionRequest) {
	if req.Thinking != nil {
		switch strings.ToLower(req.Thinking.Type) {
		case "enabled":
			config.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: true,
				ThinkingBudget:  req.Thinking.BudgetTokens,
			}
		case "disabled":
			zero := int32(0)
			config.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: false,
				ThinkingBudget:  &zero,
			}
		}
		return
	}
	if req.ReasoningEffort != nil {
		var budget int32
		switch strings.ToLower(strings.TrimSpace(*req.ReasoningEffort)) {
		case "low":
			budget = 1024
		case "medium":
			budget = 8192
		case "high":
			budget = 24576
		default:
			return
		}
		config.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: true,
			ThinkingBudget:  &budget,
		}
	}
}

func setToolsAndFunctions(config *genai.GenerateContentConfig, openaiRequest *openai.ChatCompletionRequest) error {
	hasFunctions := len(openaiRequest.Functions) > 0
	hasTools := len(openaiRequest.Tools) > 0

	if hasFunctions && hasTools {
		return fmt.Errorf("functions and tools are mutually exclusive")
	}

	if hasFunctions {
		tools, err := toGeminiToolsFromFunctions(openaiRequest.Functions)
		if err != nil {
			return err
		}
		config.Tools = tools

		toolConfig, err := toGeminiToolConfigFromFunctions(openaiRequest.FunctionCall)
		if err != nil {
			return err
		}
		config.ToolConfig = toolConfig
	} else if hasTools {
		tools, err := toGeminiTools(openaiRequest.Tools)
		if err != nil {
			return err
		}
		config.Tools = tools

		toolConfig, err := toGeminiToolConfig(openaiRequest.ToolChoice)
		if err != nil {
			return err
		}
		config.ToolConfig = toolConfig
	}

	return nil
}

func setResponseFormat(config *genai.GenerateContentConfig, openaiRequest *openai.ChatCompletionRequest) error {
	mimeType, jsonSchema, err := provider.ToGeminiResponseMimeType(openaiRequest)
	if err != nil {
		return err
	}
	config.ResponseMIMEType = mimeType
	config.ResponseSchema, err = toGeminiSchema(jsonSchema)
	return err
}

func (ep *Endpoint) toGeminiMessages(ctx context.Context, openAiMessages []openai.Message) ([]*genai.Content, *genai.Content, error) {
	messageCount := len(openAiMessages)
	if messageCount == 0 {
		return nil, nil, nil
	}

	ctx = ep.withImageBudget(ctx)

	toolMap := make(map[string]string)
	geminiMessages := make([]*genai.Content, 0, messageCount)
	for _, message := range openAiMessages {
		if strings.EqualFold(message.Role, "system") {
			continue
		}

		for _, toolCall := range message.ToolCalls {
			if toolCall.Function != nil {
				toolMap[toolCall.Id] = toolCall.Function.Name
			}
		}
		parts, err := ep.toGeminiParts(ctx, message, toolMap)
		if err != nil {
			return nil, nil, err
		}
		geminiMessages = append(geminiMessages, &genai.Content{
			Role:  provider.ToGeminiRole(message.Role),
			Parts: parts,
		})
	}
	if len(geminiMessages) == 0 {
		return nil, nil, fmt.Errorf("at least one non-system message is required")
	}
	lastIndex := len(geminiMessages) - 1
	history, last := geminiMessages[:lastIndex], geminiMessages[lastIndex]
	return history, last, nil
}

func toGeminiSystemInstruction(openAiRequest *openai.ChatCompletionRequest) *genai.Content {
	var parts []*genai.Part
	for _, message := range openAiRequest.Messages {
		if provider.ToGeminiRole(message.Role) != "system" {
			continue
		}
		if message.Content == nil {
			continue
		}
		if message.Content.String != nil {
			parts = append(parts, &genai.Part{Text: *message.Content.String})
			continue
		}
		for _, part := range message.Content.Parts {
			if part.HasText() {
				parts = append(parts, &genai.Part{Text: part.GetText()})
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return &genai.Content{Parts: parts}
}

func (ep *Endpoint) toGeminiParts(ctx context.Context, message openai.Message, toolMap map[string]string) ([]*genai.Part, error) {
	if message.Role == "tool" {
		if message.Content == nil || message.Content.String == nil {
			return nil, fmt.Errorf("tool message must contain string content")
		}
		if message.ToolCallId == nil {
			return nil, fmt.Errorf("tool message must contain tool_call_id")
		}
		response, err := utils.JsonToMap(*message.Content.String)
		if err != nil {
			return nil, fmt.Errorf("tool response must be a valid JSON object: %w", err)
		}
		functionName, exists := toolMap[*message.ToolCallId]
		if !exists {
			return nil, fmt.Errorf("tool call ID %s not found in the previous messages", *message.ToolCallId)
		}
		return []*genai.Part{
			{
				FunctionResponse: &genai.FunctionResponse{
					Name:     functionName,
					Response: response,
				},
			},
		}, nil
	}
	if message.Role == "function" {
		if message.Content == nil || message.Content.String == nil {
			return nil, fmt.Errorf("function message must contain string content")
		}
		if message.Name == nil {
			return nil, fmt.Errorf("function message must contain name")
		}
		response, err := utils.JsonToMap(*message.Content.String)
		if err != nil {
			return nil, fmt.Errorf("function response must be a valid JSON object: %w", err)
		}
		return []*genai.Part{
			{
				FunctionResponse: &genai.FunctionResponse{
					Name:     *message.Name,
					Response: response,
				},
			},
		}, nil
	}

	var parts []*genai.Part
	if message.Content != nil {
		if message.Content.String != nil {
			parts = append(parts, &genai.Part{Text: *message.Content.String})
		} else if len(message.Content.Parts) > 0 {
			for _, part := range message.Content.Parts {
				sig, err := decodeThoughtSignature(part.ThoughtSignature)
				if err != nil {
					return nil, err
				}
				switch {
				case strings.EqualFold(part.Type, "thought"):
					parts = append(parts, &genai.Part{
						Text:             part.GetText(),
						Thought:          true,
						ThoughtSignature: sig,
					})
				case part.HasText():
					parts = append(parts, &genai.Part{
						Text:             part.GetText(),
						ThoughtSignature: sig,
					})
				case part.GetImageURL() != nil:
					imagePart, err := ep.processImageURL(ctx, part.GetImageURL())
					if err != nil {
						return nil, fmt.Errorf("failed to process image: %w", err)
					}
					imagePart.ThoughtSignature = sig
					parts = append(parts, imagePart)
				case (part.Type == "" || strings.EqualFold(part.Type, "text")) && len(sig) > 0:
					parts = append(parts, &genai.Part{
						ThoughtSignature: sig,
					})
				default:
					return nil, fmt.Errorf("unsupported content part type: %s", part.Type)
				}
			}
		}
	}

	if message.FunctionCall != nil {
		arguments, err := utils.JsonToMap(message.FunctionCall.Arguments)
		if err != nil {
			return nil, err
		}
		parts = append(parts, &genai.Part{
			FunctionCall: &genai.FunctionCall{
				Name: message.FunctionCall.Name,
				Args: arguments,
			},
		})
	}

	if len(message.ToolCalls) > 0 {
		for _, toolCall := range message.ToolCalls {
			if toolCall.Type != "function" {
				return nil, fmt.Errorf("unsupported tool call type: %s", toolCall.Type)
			}
			if toolCall.Function == nil {
				return nil, fmt.Errorf("tool call %s missing function definition", toolCall.Id)
			}
			arguments, err := utils.JsonToMap(toolCall.Function.Arguments)
			if err != nil {
				return nil, err
			}
			sig, err := decodeThoughtSignature(toolCall.ThoughtSignature)
			if err != nil {
				return nil, err
			}
			parts = append(parts, &genai.Part{
				FunctionCall: &genai.FunctionCall{
					Name: toolCall.Function.Name,
					Args: arguments,
				},
				ThoughtSignature: sig,
			})
		}
	}

	if len(parts) == 0 && message.Refusal != nil {
		parts = append(parts, &genai.Part{Text: *message.Refusal})
	}

	if len(parts) == 0 {
		return nil, fmt.Errorf("message must have content, refusal, function_call, or tool_calls")
	}
	return parts, nil
}

func toGeminiTools(tools []openai.Tool) ([]*genai.Tool, error) {
	geminiFunctions := make([]*genai.FunctionDeclaration, len(tools))
	for i, tool := range tools {
		if tool.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type: %s", tool.Type)
		}
		var description string
		if tool.Function.Description == nil {
			description = strings.TrimSpace(fmt.Sprintf("Tool %s", tool.Function.Name))
		} else {
			description = *tool.Function.Description
		}
		schema, err := toGeminiSchema(tool.Function.Parameters)
		if err != nil {
			return nil, err
		}
		geminiFunctions[i] = &genai.FunctionDeclaration{
			Name:        tool.Function.Name,
			Description: description,
			Parameters:  schema,
		}
	}
	return []*genai.Tool{{FunctionDeclarations: geminiFunctions}}, nil
}

func toGeminiToolConfig(toolChoice *openai.ToolChoice) (*genai.ToolConfig, error) {
	if toolChoice == nil {
		return nil, nil
	}
	if toolChoice.Value != nil {
		switch *toolChoice.Value {
		case "auto":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAuto,
				},
			}, nil
		case "required":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAny,
				},
			}, nil
		case "none":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeNone,
				},
			}, nil
		}
	}
	if toolChoice.Struct == nil || toolChoice.Struct.Function == nil {
		return nil, fmt.Errorf("tool field must be set to either 'auto', 'required', 'none', or an object with a function name")
	}
	if toolChoice.Struct.Type != "function" {
		return nil, fmt.Errorf("unsupported tool type: %s", toolChoice.Struct.Type)
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode:                 genai.FunctionCallingConfigModeAny,
			AllowedFunctionNames: []string{toolChoice.Struct.Function.Name},
		},
	}, nil
}

func toGeminiToolsFromFunctions(functions []openai.LegacyFunction) ([]*genai.Tool, error) {
	geminiFunctions := make([]*genai.FunctionDeclaration, len(functions))
	for i, function := range functions {
		var description string
		if function.Description == nil {
			description = strings.TrimSpace(fmt.Sprintf("Function %s", function.Name))
		} else {
			description = *function.Description
		}
		schema, err := toGeminiSchema(function.Parameters)
		if err != nil {
			return nil, err
		}
		geminiFunctions[i] = &genai.FunctionDeclaration{
			Name:        function.Name,
			Description: description,
			Parameters:  schema,
		}
	}
	return []*genai.Tool{{FunctionDeclarations: geminiFunctions}}, nil
}

func toGeminiToolConfigFromFunctions(functionCall *openai.LegacyFunctionChoice) (*genai.ToolConfig, error) {
	if functionCall == nil {
		return nil, nil
	}
	if functionCall.Value != nil {
		switch *functionCall.Value {
		case "auto":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAuto,
				},
			}, nil
		case "any":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAny,
				},
			}, nil
		case "none":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeNone,
				},
			}, nil
		}
	}
	if functionCall.Function == nil {
		return nil, fmt.Errorf("function_call field must be set to either 'auto', 'any', 'none', or an object with a function name")
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode:                 genai.FunctionCallingConfigModeAny,
			AllowedFunctionNames: []string{functionCall.Function.Name},
		},
	}, nil
}

type schemaConversionState struct {
	definitions map[string]*orderedmap.Map
	visiting    map[string]bool
	nodes       int
	depth       int
}

func toGeminiSchema(schema *orderedmap.Map) (*genai.Schema, error) {
	if schema == nil {
		return nil, nil
	}
	definitions := extractDefinitions(schema)
	return toGeminiSchemaObject(schema, definitions)
}

func toGeminiSchemaObject(schema *orderedmap.Map, definitions map[string]*orderedmap.Map) (*genai.Schema, error) {
	state := &schemaConversionState{
		definitions: definitions,
		visiting:    make(map[string]bool),
	}
	return state.convert(schema)
}

func (s *schemaConversionState) convert(schema *orderedmap.Map) (*genai.Schema, error) {
	if schema == nil {
		return nil, nil
	}
	if s.depth >= maxSchemaDepth {
		return nil, fmt.Errorf("schema nesting depth exceeds maximum of %d", maxSchemaDepth)
	}
	s.nodes++
	if s.nodes > maxSchemaNodes {
		return nil, fmt.Errorf("schema node count exceeds maximum of %d", maxSchemaNodes)
	}

	s.depth++
	defer func() { s.depth-- }()

	geminiSchema := &genai.Schema{}
	for _, entry := range schema.Entries() {
		switch strings.ToLower(entry.Key) {
		case "$ref":
			refStr, ok := entry.Value.(string)
			if !ok {
				return nil, fmt.Errorf("invalid $ref value")
			}
			refName, refSchema, err := resolveRef(refStr, s.definitions)
			if err != nil {
				return nil, err
			}
			if s.visiting[refName] {
				return nil, fmt.Errorf("cyclic $ref detected: %s", refStr)
			}
			s.visiting[refName] = true
			resolved, err := s.convert(refSchema)
			delete(s.visiting, refName)
			if err != nil {
				return nil, err
			}
			return resolved, nil
		case "type":
			typeStr, ok := entry.Value.(string)
			if !ok {
				return nil, fmt.Errorf("invalid schema type value")
			}
			geminiType, err := toGeminiType(typeStr)
			if err != nil {
				return nil, err
			}
			geminiSchema.Type = geminiType
		case "format":
			if strVal, ok := entry.Value.(string); ok {
				geminiSchema.Format = strVal
			}
		case "description":
			if strVal, ok := entry.Value.(string); ok {
				geminiSchema.Description = strVal
			}
		case "nullable":
			if b, ok := entry.Value.(bool); ok {
				geminiSchema.Nullable = utils.ToPtr(b)
			}
		case "enum":
			openaiEnum, ok := entry.Value.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid enum schema")
			}
			geminiSchema.Enum = make([]string, len(openaiEnum))
			for i, enumValue := range openaiEnum {
				strVal, ok := enumValue.(string)
				if !ok {
					return nil, fmt.Errorf("invalid enum element")
				}
				geminiSchema.Enum[i] = strVal
			}
		case "items":
			itemsMap, ok := entry.Value.(*orderedmap.Map)
			if !ok {
				return nil, fmt.Errorf("invalid items schema")
			}
			arraySchema, err := s.convert(itemsMap)
			if err != nil {
				return nil, err
			}
			geminiSchema.Items = arraySchema
		case "properties":
			orderedProperties, ok := entry.Value.(*orderedmap.Map)
			if !ok {
				return nil, fmt.Errorf("invalid properties schema")
			}
			properties := make(map[string]*genai.Schema)
			for _, propEntry := range orderedProperties.Entries() {
				propValue, ok := propEntry.Value.(*orderedmap.Map)
				if !ok {
					return nil, fmt.Errorf("invalid property schema for %s", propEntry.Key)
				}
				propSchema, err := s.convert(propValue)
				if err != nil {
					return nil, err
				}
				properties[propEntry.Key] = propSchema
			}
			geminiSchema.Properties = properties
		case "required":
			openaiRequired, ok := entry.Value.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid required schema")
			}
			geminiSchema.Required = make([]string, len(openaiRequired))
			for i, requiredValue := range openaiRequired {
				strVal, ok := requiredValue.(string)
				if !ok {
					return nil, fmt.Errorf("invalid required element")
				}
				geminiSchema.Required[i] = strVal
			}
		default:
			continue
		}
	}
	return geminiSchema, nil
}

func extractDefinitions(schema *orderedmap.Map) map[string]*orderedmap.Map {
	definitions := make(map[string]*orderedmap.Map)
	defs, exists := schema.Get("$defs")
	if !exists {
		return definitions
	}
	defsMap, ok := defs.(*orderedmap.Map)
	if !ok {
		return definitions
	}

	for _, entry := range defsMap.Entries() {
		if defSchema, ok := entry.Value.(*orderedmap.Map); ok {
			definitions[entry.Key] = defSchema
		}
	}
	return definitions
}

func resolveRef(ref string, definitions map[string]*orderedmap.Map) (string, *orderedmap.Map, error) {
	parts := strings.Split(strings.TrimPrefix(ref, "#/$defs/"), "/")
	if len(parts) != 1 {
		return "", nil, fmt.Errorf("invalid $ref: %s", ref)
	}
	schema, exists := definitions[parts[0]]
	if !exists {
		return "", nil, fmt.Errorf("failed to resolve $ref: %s", ref)
	}
	return parts[0], schema, nil
}

func toGeminiType(openAiType string) (genai.Type, error) {
	switch strings.ToLower(openAiType) {
	case "string":
		return genai.TypeString, nil
	case "number":
		return genai.TypeNumber, nil
	case "integer":
		return genai.TypeInteger, nil
	case "boolean":
		return genai.TypeBoolean, nil
	case "array":
		return genai.TypeArray, nil
	case "object":
		return genai.TypeObject, nil
	}
	return genai.TypeUnspecified, fmt.Errorf("unsupported type: %s", openAiType)
}

func toOpenAiUsage(meta *genai.GenerateContentResponseUsageMetadata) openai.Usage {
	if meta == nil {
		return openai.Usage{}
	}
	usage := openai.Usage{
		PromptTokens:     meta.PromptTokenCount,
		CompletionTokens: meta.CandidatesTokenCount,
		TotalTokens:      meta.TotalTokenCount,
	}
	if meta.CachedContentTokenCount > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens: meta.CachedContentTokenCount,
		}
	}
	if meta.ThoughtsTokenCount > 0 {
		usage.CompletionTokensDetails = &openai.CompletionTokensDetails{
			ReasoningTokens: meta.ThoughtsTokenCount,
		}
	}
	return usage
}

func toOpenAiResponse(geminiResponse *genai.GenerateContentResponse) (*openai.ChatCompletionResponse, error) {
	if geminiResponse == nil {
		return nil, fmt.Errorf("nil Gemini response")
	}
	choices := make([]openai.Choice, len(geminiResponse.Candidates))
	for i, candidate := range geminiResponse.Candidates {
		if candidate == nil || candidate.Content == nil {
			return nil, fmt.Errorf("candidate %d does not have content", i)
		}
		message, err := toOpenAiMessage(candidate.Content, candidate.Index)
		if err != nil {
			return nil, err
		}
		finishReason := toOpenAiFinishReason(candidate.FinishReason)
		if len(message.ToolCalls) > 0 && finishReason == "stop" {
			finishReason = "tool_calls"
		}
		choices[i] = openai.Choice{
			Index:        candidate.Index,
			Message:      *message,
			FinishReason: finishReason,
		}
	}
	return &openai.ChatCompletionResponse{
		Choices: choices,
		Usage:   toOpenAiUsage(geminiResponse.UsageMetadata),
	}, nil
}

func toOpenAiMessage(content *genai.Content, index int32) (*openai.Message, error) {
	message := &openai.Message{
		Role: "assistant",
	}
	parts := make([]openai.Part, 0, len(content.Parts))
	var thinking strings.Builder
	toolCalls := make([]openai.ToolCall, 0, len(content.Parts))
	for partIndex, part := range content.Parts {
		if part == nil {
			continue
		}
		encodedSig := encodeThoughtSignature(part.ThoughtSignature)
		switch {
		case part.Thought && (part.Text != "" || encodedSig != ""):
			if part.Text != "" {
				thinking.WriteString(part.Text)
			}
			if encodedSig != "" {
				tp := openai.Part{
					Type:             "thought",
					ThoughtSignature: encodedSig,
				}
				if part.Text != "" {
					t := part.Text
					tp.Text = &t
				}
				parts = append(parts, tp)
			}
		case part.Text != "":
			text := strings.TrimSpace(part.Text)
			parts = append(parts, openai.Part{
				Type: "text",
				Text: &text,
				Content: openai.Content{
					TextContent: &openai.TextContent{
						Text: text,
					},
				},
				ThoughtSignature: encodedSig,
			})
		case part.FunctionCall != nil:
			jsonString, err := utils.MapToJson(part.FunctionCall.Args)
			if err != nil {
				return nil, err
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   fmt.Sprintf("tool-%s-%d-%d", part.FunctionCall.Name, index, partIndex),
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      part.FunctionCall.Name,
					Arguments: jsonString,
				},
				ThoughtSignature: encodedSig,
			})
		case encodedSig != "":
			parts = append(parts, openai.Part{
				Type:             "text",
				ThoughtSignature: encodedSig,
			})
		default:
			return nil, fmt.Errorf("unsupported part type: %T", part)
		}
	}
	if thinking.Len() > 0 {
		thinkingStr := thinking.String()
		message.ReasoningContent = &thinkingStr
	}
	if len(parts) > 0 {
		if len(parts) == 1 && parts[0].Type == "text" && parts[0].HasText() && parts[0].ThoughtSignature == "" {
			text := parts[0].GetText()
			message.Content = &openai.MessageContent{
				String: &text,
			}
		} else {
			message.Content = &openai.MessageContent{
				Parts: parts,
			}
		}
	}
	if len(toolCalls) > 0 {
		message.ToolCalls = toolCalls
	}
	if message.Content == nil && len(message.ToolCalls) == 0 && message.ReasoningContent == nil {
		return nil, fmt.Errorf("message must have content or tool calls")
	}
	return message, nil
}

func toOpenAiFinishReason(finishReason genai.FinishReason) string {
	switch finishReason {
	case genai.FinishReasonStop:
		return "stop"
	case genai.FinishReasonMaxTokens:
		return "length"
	default:
		return "content_filter"
	}
}
