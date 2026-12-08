package huggingface

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION            = "huggingface"
	defaultBaseURL    = "https://router.huggingface.co/hf-inference"
	defaultImageModel = "black-forest-labs/FLUX.1-dev"
	defaultAudioModel = "openai/whisper-large-v3-turbo"
	defaultTTSModel   = "suno/bark"
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	client       *http.Client
	streamClient *http.Client
	region       string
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
		region:       region,
		apiKey:       apiKey,
		baseUrl:      parsedBaseUrl,
		client:       provider.NewHTTPClient(),
		streamClient: provider.NewStreamHTTPClient(),
	}, nil
}

func escapeModelPath(model string) (string, error) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return "", fmt.Errorf("model is required")
	}
	if strings.ContainsAny(trimmed, "\\\r\n") {
		return "", fmt.Errorf("invalid model name")
	}
	segments := strings.Split(trimmed, "/")
	escaped := make([]string, 0, len(segments))
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid model name")
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	return strings.Join(escaped, "/"), nil
}

func (p *Endpoint) modelURL(model string, suffix ...string) (string, error) {
	escapedModel, err := escapeModelPath(model)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(p.baseUrl.String(), "/")
	if len(suffix) == 0 {
		return fmt.Sprintf("%s/models/%s", base, escapedModel), nil
	}
	return fmt.Sprintf("%s/models/%s/%s", base, escapedModel, strings.Join(suffix, "/")), nil
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	reqCopy := *openaiRequest
	streamingDisabled := false
	reqCopy.Stream = &streamingDisabled

	jsonData, err := json.Marshal(reqCopy)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.modelURL(openaiRequest.Model, "v1", "chat", "completions")
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	var openaiResponse openai.ChatCompletionResponse
	if err := json.Unmarshal(body, &openaiResponse); err != nil {
		return nil, fmt.Errorf("failed to decode HuggingFace response: %w", err)
	}
	return &openaiResponse, nil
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

		streamRequest := *openaiRequest
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.modelURL(openaiRequest.Model, "v1", "chat", "completions")
		if err != nil {
			errorCh <- err
			return
		}

		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
		if err != nil {
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream")
		httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

		provider.StreamOpenAICompatibleSSE(ctx, httpResponse.Body, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	payload := map[string]any{
		"inputs": embeddingRequest.Input,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	escapedModel, err := escapeModelPath(embeddingRequest.Model)
	if err != nil {
		return nil, err
	}
	endpointPath := fmt.Sprintf("%s/pipeline/feature-extraction/%s", strings.TrimRight(p.baseUrl.String(), "/"), escapedModel)

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	var hfEmbeddings [][]float32
	if err := json.Unmarshal(body, &hfEmbeddings); err != nil {
		return nil, fmt.Errorf("failed to decode embeddings: %w", err)
	}

	embeddingObjects := make([]openai.EmbeddingObject, len(hfEmbeddings))
	for i, embedding := range hfEmbeddings {
		embeddingObjects[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: embedding,
			Index:     int32(i),
		}
	}

	estimatedTokens := clampEstimatedTokens(len(embeddingRequest.Input))

	return &openai.EmbeddingResponse{
		Object: "list",
		Data:   embeddingObjects,
		Model:  embeddingRequest.Model,
		Usage: openai.EmbeddingUsage{
			PromptTokens: estimatedTokens,
			TotalTokens:  estimatedTokens,
		},
	}, nil
}

func clampEstimatedTokens(inputLen int) int32 {
	if inputLen <= 0 {
		return 0
	}
	if inputLen > math.MaxInt32/10 {
		return math.MaxInt32
	}
	return int32(inputLen * 10)
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	payload := map[string]any{
		"inputs": imageRequest.Prompt,
	}
	if imageRequest.N != nil && *imageRequest.N > 1 {
		payload["num_inference_steps"] = 50
		payload["guidance_scale"] = 7.5
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	modelName := defaultImageModel
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		modelName = *imageRequest.Model
	}
	endpointPath, err := p.modelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	imageData, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}

	b64Image := base64.StdEncoding.EncodeToString(imageData)

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data: []openai.ImageData{
			{
				B64JSON: &b64Image,
			},
		},
	}, nil
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelName := defaultAudioModel
	if strings.TrimSpace(request.Model) != "" {
		modelName = request.Model
	}

	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)

	if err := provider.WriteAudioFormFile(writer, "inputs", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.modelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, &payload)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	var hfResponse struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &hfResponse); err != nil {
		hfResponse.Text = string(body)
	}

	return &openai.AudioTranscriptionResponse{
		Text: hfResponse.Text,
	}, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelName := defaultAudioModel
	if strings.TrimSpace(request.Model) != "" {
		modelName = request.Model
	}

	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)

	if err := provider.WriteAudioFormFile(writer, "inputs", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}
	if err := writer.WriteField("task", "translate"); err != nil {
		return nil, fmt.Errorf("failed to write task field: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.modelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, &payload)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	var hfResponse struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &hfResponse); err != nil {
		hfResponse.Text = string(body)
	}

	return &openai.AudioTranslationResponse{
		Text: hfResponse.Text,
	}, nil
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelName := defaultTTSModel
	if strings.TrimSpace(request.Model) != "" {
		modelName = request.Model
	}

	payload := map[string]any{
		"inputs": request.Input,
	}
	if request.Voice != "" {
		payload["voice"] = request.Voice
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.modelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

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

	audioData, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read audio data: %w", err)
	}

	return &openai.TextToSpeechResponse{
		Data: audioData,
	}, nil
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not yet implemented for HuggingFace provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by HuggingFace provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by HuggingFace provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by HuggingFace provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by HuggingFace provider")
}

func (p *Endpoint) Provider() string {
	return "huggingface"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseUrl.String(), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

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
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	if p.streamClient != nil {
		p.streamClient.CloseIdleConnections()
	}
	return nil
}
