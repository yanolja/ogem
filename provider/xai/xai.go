package xai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION            = "xai"
	defaultBaseURL    = "https://api.x.ai/v1"
	pingModel         = "grok-4.20-non-reasoning"
	defaultImageModel = "grok-imagine-image"
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.ImageEditEndpoint      = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	client       *http.Client
	streamClient *http.Client
	region       string
}

type xaiImageRequest struct {
	Model          string  `json:"model"`
	Prompt         string  `json:"prompt"`
	N              *int32  `json:"n,omitempty"`
	ResponseFormat *string `json:"response_format,omitempty"`
	AspectRatio    string  `json:"aspect_ratio,omitempty"`
	Quality        *string `json:"quality,omitempty"`
	User           *string `json:"user,omitempty"`
}

type xaiImageInput struct {
	URL string `json:"url"`
}

type xaiImageEditRequest struct {
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	Image          *xaiImageInput  `json:"image,omitempty"`
	Images         []xaiImageInput `json:"images,omitempty"`
	N              *int32          `json:"n,omitempty"`
	ResponseFormat *string         `json:"response_format,omitempty"`
	AspectRatio    string          `json:"aspect_ratio,omitempty"`
	Quality        *string         `json:"quality,omitempty"`
	User           *string         `json:"user,omitempty"`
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

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (p *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if p == nil {
		return
	}
	if client != nil && p.client != client {
		if p.client != nil {
			p.client.CloseIdleConnections()
		}
		p.client = client
	}
	if streamClient != nil && p.streamClient != streamClient {
		if p.streamClient != nil {
			p.streamClient.CloseIdleConnections()
		}
		p.streamClient = streamClient
	}
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return url.JoinPath(base, elem...)
}

func (p *Endpoint) doJSONPost(ctx context.Context, pathElems []string, payload any, out any) error {
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL(pathElems...)
	if err != nil {
		return fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return err
	}

	if out == nil {
		return nil
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

func sanitizeXAIChatRequest(openaiRequest *openai.ChatCompletionRequest, stream bool) *openai.ChatCompletionRequest {
	cp := openaiRequest.StripOpenAIIncompatibleFields()
	cp.PresencePenalty = nil
	cp.FrequencyPenalty = nil
	cp.Thinking = nil
	cp.CacheControl = nil
	cp.WebSearchOptions = nil
	cp.TopK = nil
	cp.SafetySettings = nil
	cp.Stream = &stream
	return cp
}

func sizeToAspectRatio(size *string) string {
	if size == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(*size)) {
	case "1024x1024", "512x512", "256x256":
		return "1:1"
	case "1792x1024":
		return "16:9"
	case "1024x1792":
		return "9:16"
	case "1536x1024":
		return "3:2"
	case "1024x1536":
		return "2:3"
	default:
		return ""
	}
}

func encodeImageDataURI(data []byte, filename string) string {
	mimeType := http.DetectContentType(data)
	if !strings.HasPrefix(mimeType, "image/") {
		switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
		case ".jpg", ".jpeg":
			mimeType = "image/jpeg"
		case ".webp":
			mimeType = "image/webp"
		case ".gif":
			mimeType = "image/gif"
		default:
			mimeType = "image/png"
		}
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	sanitized := sanitizeXAIChatRequest(openaiRequest, false)

	var openaiResponse openai.ChatCompletionResponse
	if err := p.doJSONPost(ctx, []string{"chat", "completions"}, sanitized, &openaiResponse); err != nil {
		return nil, err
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

		streamRequest := sanitizeXAIChatRequest(openaiRequest, true)

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.endpointURL("chat", "completions")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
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
	if !embeddingRequest.HasInput() {
		return nil, fmt.Errorf("embedding input is required")
	}

	var resp openai.EmbeddingResponse
	if err := p.doJSONPost(ctx, []string{"embeddings"}, embeddingRequest, &resp); err != nil {
		return nil, err
	}
	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		resp.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}
	return &resp, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(imageRequest.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	model := defaultImageModel
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		model = strings.TrimSpace(*imageRequest.Model)
	}

	payload := xaiImageRequest{
		Model:          model,
		Prompt:         imageRequest.Prompt,
		N:              imageRequest.N,
		ResponseFormat: imageRequest.ResponseFormat,
		AspectRatio:    sizeToAspectRatio(imageRequest.Size),
		Quality:        imageRequest.Quality,
		User:           imageRequest.User,
	}

	var resp openai.ImageGenerationResponse
	if err := p.doJSONPost(ctx, []string{"images", "generations"}, payload, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EditImage implements provider.ImageEditEndpoint for xAI POST /v1/images/edits.
func (p *Endpoint) EditImage(ctx context.Context, request *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	if len(request.ImageData) == 0 {
		return nil, fmt.Errorf("image data is required")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = defaultImageModel
	}

	payload := xaiImageEditRequest{
		Model:          model,
		Prompt:         request.Prompt,
		N:              request.N,
		ResponseFormat: request.ResponseFormat,
		AspectRatio:    sizeToAspectRatio(request.Size),
		Quality:        request.Quality,
		User:           request.User,
	}

	primaryURI := encodeImageDataURI(request.ImageData, request.ImageFilename)
	if len(request.AdditionalImages) > 0 {
		images := make([]xaiImageInput, 0, 1+len(request.AdditionalImages))
		images = append(images, xaiImageInput{URL: primaryURI})
		for i, extra := range request.AdditionalImages {
			if len(extra) == 0 {
				continue
			}
			extraName := ""
			if i < len(request.AdditionalImageNames) {
				extraName = request.AdditionalImageNames[i]
			}
			images = append(images, xaiImageInput{URL: encodeImageDataURI(extra, extraName)})
		}
		payload.Images = images
	} else {
		payload.Image = &xaiImageInput{URL: primaryURI}
	}

	var resp openai.ImageGenerationResponse
	if err := p.doJSONPost(ctx, []string{"images", "edits"}, payload, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by xAI provider")
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by xAI provider")
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by xAI provider")
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by xAI provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by xAI provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by xAI provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by xAI provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by xAI provider")
}

func (p *Endpoint) Provider() string {
	return "xai"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	maxTokens := int32(1)
	pingText := "ping"
	payload := &openai.ChatCompletionRequest{
		Model:     pingModel,
		MaxTokens: &maxTokens,
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &pingText}},
		},
	}

	if err := p.doJSONPost(ctx, []string{"chat", "completions"}, payload, nil); err != nil {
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
