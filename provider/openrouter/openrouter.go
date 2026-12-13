package openrouter

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION         = "openrouter"
	defaultBaseURL = "https://openrouter.ai/api/v1"
	pingModel      = "openai/gpt-6-luna"
	defaultAppName = "Ogem-Proxy"
	defaultAppURL  = "https://github.com/yanolja/ogem"
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)

	headerValueSanitizer = strings.NewReplacer("\r", "", "\n", "")
)

// AttributionHeaders carries optional OpenRouter app attribution headers
// (HTTP-Referer, X-OpenRouter-Title, X-Title, X-OpenRouter-Categories).
type AttributionHeaders struct {
	Referer    string
	Title      string
	Categories string
}

type attributionContextKey struct{}

// WithAttributionHeaders attaches per-request OpenRouter attribution headers to ctx.
func WithAttributionHeaders(ctx context.Context, headers AttributionHeaders) context.Context {
	return context.WithValue(ctx, attributionContextKey{}, headers)
}

// AttributionHeadersFromContext extracts per-request OpenRouter attribution headers from ctx.
func AttributionHeadersFromContext(ctx context.Context) (AttributionHeaders, bool) {
	if ctx == nil {
		return AttributionHeaders{}, false
	}
	h, ok := ctx.Value(attributionContextKey{}).(AttributionHeaders)
	return h, ok
}

type Endpoint struct {
	apiKey        string
	baseUrl       *url.URL
	client        *http.Client
	streamClient  *http.Client
	region        string
	attrMu        sync.RWMutex
	appName       string
	appUrl        string
	appCategories string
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
		appName:      defaultAppName,
		appUrl:       defaultAppURL,
	}, nil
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

// SetAttribution configures default attribution headers for this OpenRouter endpoint.
// Empty fields preserve the existing/default values (HTTP-Referer and X-Title/X-OpenRouter-Title).
func (p *Endpoint) SetAttribution(headers AttributionHeaders) {
	p.attrMu.Lock()
	defer p.attrMu.Unlock()
	if ref := sanitizeHeaderValue(headers.Referer); ref != "" {
		p.appUrl = ref
	}
	if title := sanitizeHeaderValue(headers.Title); title != "" {
		p.appName = title
	}
	if cats := sanitizeHeaderValue(headers.Categories); cats != "" {
		p.appCategories = cats
	}
}

func sanitizeHeaderValue(v string) string {
	if !strings.ContainsAny(v, "\r\n") {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(headerValueSanitizer.Replace(v))
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return url.JoinPath(base, elem...)
}

func (p *Endpoint) setHeaders(ctx context.Context, req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	p.attrMu.RLock()
	referer := p.appUrl
	title := p.appName
	categories := p.appCategories
	p.attrMu.RUnlock()

	if ctxAttr, ok := AttributionHeadersFromContext(ctx); ok {
		if ref := sanitizeHeaderValue(ctxAttr.Referer); ref != "" {
			referer = ref
		}
		if t := sanitizeHeaderValue(ctxAttr.Title); t != "" {
			title = t
		}
		if c := sanitizeHeaderValue(ctxAttr.Categories); c != "" {
			categories = c
		}
	}

	if referer != "" {
		req.Header.Set("HTTP-Referer", referer)
	}
	if title != "" {
		req.Header.Set("X-Title", title)
		req.Header.Set("X-OpenRouter-Title", title)
	}
	if categories != "" {
		req.Header.Set("X-OpenRouter-Categories", categories)
	}
}

func (p *Endpoint) doJSONRequest(ctx context.Context, method string, endpointPath string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		jsonData, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("failed to marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(jsonData)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, method, endpointPath, bodyReader)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	if payload != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	p.setHeaders(ctx, httpRequest)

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

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	reqCopy := *openaiRequest
	streamingDisabled := false
	reqCopy.Stream = &streamingDisabled

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var openaiResponse openai.ChatCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, reqCopy, &openaiResponse); err != nil {
		return nil, err
	}
	return &openaiResponse, nil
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

		streamRequest := *openaiRequest
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled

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
		p.setHeaders(ctx, httpRequest)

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
	endpointPath, err := p.endpointURL("embeddings")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var resp openai.EmbeddingResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, embeddingRequest, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("images", "generations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var resp openai.ImageGenerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, imageRequest, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := request.Model
	if model == "" {
		model = "openai/gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}
	if request.Language != nil {
		if err := writer.WriteField("language", *request.Language); err != nil {
			return nil, fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if request.Prompt != nil {
		if err := writer.WriteField("prompt", *request.Prompt); err != nil {
			return nil, fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if request.ResponseFormat != nil {
		if err := writer.WriteField("response_format", *request.ResponseFormat); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.Temperature != nil {
		if err := writer.WriteField("temperature", fmt.Sprintf("%.2f", *request.Temperature)); err != nil {
			return nil, fmt.Errorf("failed to write temperature field: %w", err)
		}
	}
	for _, granularity := range request.TimestampGranularities {
		if g := strings.TrimSpace(granularity); g != "" {
			if err := writer.WriteField("timestamp_granularities[]", g); err != nil {
				return nil, fmt.Errorf("failed to write timestamp_granularities field: %w", err)
			}
		}
	}
	for _, include := range request.Include {
		if inc := strings.TrimSpace(include); inc != "" {
			if err := writer.WriteField("include[]", inc); err != nil {
				return nil, fmt.Errorf("failed to write include field: %w", err)
			}
		}
	}
	if cs := strings.TrimSpace(request.ChunkingStrategy); cs != "" {
		if err := writer.WriteField("chunking_strategy", cs); err != nil {
			return nil, fmt.Errorf("failed to write chunking_strategy field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "transcriptions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setHeaders(ctx, httpRequest)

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

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	respContentType := httpResponse.Header.Get("Content-Type")
	if shouldTreatAudioAsPlainText(request.ResponseFormat, respContentType, responseBody) {
		return &openai.AudioTranscriptionResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: defaultAudioTextContentType(request.ResponseFormat, respContentType),
		}, nil
	}

	var transcriptionResponse openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &transcriptionResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	transcriptionResponse.RawBody = responseBody
	transcriptionResponse.ContentType = "application/json"
	return &transcriptionResponse, nil
}

func shouldTreatAudioAsPlainText(responseFormat *string, respContentType string, body []byte) bool {
	if responseFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
		case "text", "srt", "vtt":
			return true
		case "json", "verbose_json", "diarized_json":
			return false
		}
	}
	ct := strings.ToLower(strings.TrimSpace(respContentType))
	if strings.HasPrefix(ct, "text/") {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return true
		}
	}
	return false
}

func defaultAudioTextContentType(responseFormat *string, respContentType string) string {
	if ct := strings.TrimSpace(respContentType); ct != "" {
		return ct
	}
	if responseFormat != nil && strings.EqualFold(strings.TrimSpace(*responseFormat), "vtt") {
		return "text/vtt; charset=utf-8"
	}
	return "text/plain; charset=utf-8"
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by OpenRouter provider")
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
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
	isSSE := request.StreamFormat != nil && strings.EqualFold(strings.TrimSpace(*request.StreamFormat), "sse")
	if isSSE {
		httpRequest.Header.Set("Accept", "text/event-stream")
	}
	p.setHeaders(ctx, httpRequest)

	httpClient := p.client
	if isSSE && p.streamClient != nil {
		httpClient = p.streamClient
	}
	httpResponse, err := httpClient.Do(httpRequest)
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
	return nil, fmt.Errorf("content moderation not supported by OpenRouter provider")
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by OpenRouter provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by OpenRouter provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by OpenRouter provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by OpenRouter provider")
}

func (p *Endpoint) Provider() string {
	return "openrouter"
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

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, payload, nil); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(p.client)
	provider.CloseIdleConnectionsIfDedicated(p.streamClient)
	return nil
}
