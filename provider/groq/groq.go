package groq

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION             = "groq"
	defaultBaseURL     = "https://api.groq.com/openai/v1"
	pingModel          = "llama-3.1-8b-instant"
	defaultAudioModel  = "whisper-large-v3-turbo"
	defaultSpeechModel = "canopylabs/orpheus-v1-english"
	defaultSpeechVoice = "troy"
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	client       *http.Client
	streamClient *http.Client
	region       string
}

type groqSpeechRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat *string `json:"response_format,omitempty"`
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

func sanitizeGroqChatRequest(openaiRequest *openai.ChatCompletionRequest, stream bool) *openai.ChatCompletionRequest {
	cp := openaiRequest.StripOpenAIIncompatibleFields()
	if openaiRequest.Thinking != nil &&
		strings.EqualFold(strings.TrimSpace(openaiRequest.Thinking.Type), "disabled") &&
		cp.ReasoningEffort == nil {
		noneEffort := "none"
		cp.ReasoningEffort = &noneEffort
	}
	cp.Thinking = nil
	cp.CacheControl = nil
	cp.WebSearchOptions = nil
	cp.Stream = &stream
	return cp
}

func isPlainTextAudioFormat(reqFormat *string) bool {
	if reqFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*reqFormat)) {
	case "text", "srt", "vtt":
		return true
	default:
		return false
	}
}

func defaultPlainTextAudioContentType(reqFormat *string) string {
	if reqFormat != nil && strings.EqualFold(strings.TrimSpace(*reqFormat), "vtt") {
		return "text/vtt; charset=utf-8"
	}
	return "text/plain; charset=utf-8"
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	sanitized := sanitizeGroqChatRequest(openaiRequest, false)

	jsonData, err := json.Marshal(sanitized)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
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
		return nil, fmt.Errorf("failed to decode response: %w", err)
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

		streamRequest := sanitizeGroqChatRequest(openaiRequest, true)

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
	return nil, fmt.Errorf("embeddings not supported by Groq provider")
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by Groq provider")
}

func (p *Endpoint) doAudioMultipart(
	ctx context.Context,
	audioEndpoint string,
	filename string,
	fallbackFile string,
	contentType string,
	audioData []byte,
	fields [][2]string,
) ([]byte, string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", filename, fallbackFile, contentType, audioData); err != nil {
		return nil, "", err
	}
	for _, kv := range fields {
		if err := writer.WriteField(kv[0], kv[1]); err != nil {
			return nil, "", fmt.Errorf("failed to write %s field: %w", kv[0], err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", audioEndpoint)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, "", fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, "", err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read response body: %w", err)
	}
	return responseBody, httpResponse.Header.Get("Content-Type"), nil
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = defaultAudioModel
	}
	fields := [][2]string{{"model", model}}
	if request.Language != nil {
		fields = append(fields, [2]string{"language", *request.Language})
	}
	if request.Prompt != nil {
		fields = append(fields, [2]string{"prompt", *request.Prompt})
	}
	if request.ResponseFormat != nil {
		fields = append(fields, [2]string{"response_format", *request.ResponseFormat})
	}
	if request.Temperature != nil {
		fields = append(fields, [2]string{"temperature", strconv.FormatFloat(float64(*request.Temperature), 'f', -1, 32)})
	}
	for _, g := range request.TimestampGranularities {
		if strings.TrimSpace(g) != "" {
			fields = append(fields, [2]string{"timestamp_granularities[]", g})
		}
	}

	responseBody, respCT, err := p.doAudioMultipart(ctx, "transcriptions", request.Filename, request.File, request.ContentType, request.AudioData, fields)
	if err != nil {
		return nil, err
	}

	if isPlainTextAudioFormat(request.ResponseFormat) {
		if respCT == "" {
			respCT = defaultPlainTextAudioContentType(request.ResponseFormat)
		}
		return &openai.AudioTranscriptionResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: respCT,
		}, nil
	}

	var resp openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	resp.ContentType = respCT
	return &resp, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = defaultAudioModel
	}
	fields := [][2]string{{"model", model}}
	if request.Prompt != nil {
		fields = append(fields, [2]string{"prompt", *request.Prompt})
	}
	if request.ResponseFormat != nil {
		fields = append(fields, [2]string{"response_format", *request.ResponseFormat})
	}
	if request.Temperature != nil {
		fields = append(fields, [2]string{"temperature", strconv.FormatFloat(float64(*request.Temperature), 'f', -1, 32)})
	}

	responseBody, respCT, err := p.doAudioMultipart(ctx, "translations", request.Filename, request.File, request.ContentType, request.AudioData, fields)
	if err != nil {
		return nil, err
	}

	if isPlainTextAudioFormat(request.ResponseFormat) {
		if respCT == "" {
			respCT = defaultPlainTextAudioContentType(request.ResponseFormat)
		}
		return &openai.AudioTranslationResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: respCT,
		}, nil
	}

	var resp openai.AudioTranslationResponse
	if err := json.Unmarshal(responseBody, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	resp.ContentType = respCT
	return &resp, nil
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(request.Input) == "" {
		return nil, fmt.Errorf("input text is required")
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = defaultSpeechModel
	}
	voice := strings.TrimSpace(request.Voice)
	if voice == "" {
		voice = defaultSpeechVoice
	}

	payload := groqSpeechRequest{
		Model:          model,
		Input:          request.Input,
		Voice:          voice,
		ResponseFormat: request.ResponseFormat,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal speech request: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "speech")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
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
	return nil, fmt.Errorf("content moderation not supported by Groq provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Groq provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Groq provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Groq provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Groq provider")
}

func (p *Endpoint) Provider() string {
	return "groq"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	maxTokens := int32(1)
	pingText := "ping"
	payload := &openai.ChatCompletionRequest{
		Model:               pingModel,
		MaxCompletionTokens: &maxTokens,
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &pingText},
			},
		},
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal ping request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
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
