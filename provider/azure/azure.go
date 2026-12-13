package azure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const REGION = "azure"

var (
	_ provider.AiEndpoint                 = (*Endpoint)(nil)
	_ provider.BatchEndpoint              = (*Endpoint)(nil)
	_ provider.FileStagingEndpoint        = (*Endpoint)(nil)
	_ provider.TextCompletionEndpoint     = (*Endpoint)(nil)
	_ provider.ImageEditEndpoint          = (*Endpoint)(nil)
	_ provider.FineTuningExtendedEndpoint = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable     = (*Endpoint)(nil)

	multipartFilenameSanitizer = strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "")
)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	apiVersion   string
	v1Mode       bool
	client       *http.Client
	streamClient *http.Client
	region       string
}

func NewEndpoint(region string, baseUrl string, apiKey string, apiVersion string) (*Endpoint, error) {
	parsedBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}
	if parsedBaseUrl.Scheme != "http" && parsedBaseUrl.Scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}

	trimmedBase := strings.TrimRight(parsedBaseUrl.String(), "/")
	trimmedVersion := strings.TrimSpace(apiVersion)
	v1Mode := strings.EqualFold(trimmedVersion, "v1") || strings.HasSuffix(strings.ToLower(trimmedBase), "/openai/v1")

	if !v1Mode && trimmedVersion == "" {
		trimmedVersion = "2024-10-21"
	}

	return &Endpoint{
		region:       region,
		apiKey:       apiKey,
		baseUrl:      parsedBaseUrl,
		apiVersion:   trimmedVersion,
		v1Mode:       v1Mode,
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
		provider.CloseIdleConnectionsIfDedicated(p.client)
		p.client = client
	}
	if streamClient != nil && p.streamClient != streamClient {
		provider.CloseIdleConnectionsIfDedicated(p.streamClient)
		p.streamClient = streamClient
	}
}

func (p *Endpoint) setAuthHeader(req *http.Request) {
	if len(p.apiKey) > 7 && strings.EqualFold(p.apiKey[:7], "Bearer ") {
		token := strings.TrimSpace(p.apiKey[7:])
		req.Header.Set("Authorization", "Bearer "+token)
		return
	}
	if p.apiKey != "" {
		req.Header.Set("api-key", p.apiKey)
	}
}

func (p *Endpoint) v1URL(suffix string) string {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	if !strings.HasSuffix(strings.ToLower(base), "/openai/v1") {
		base += "/openai/v1"
	}
	return fmt.Sprintf("%s/%s", base, strings.TrimLeft(suffix, "/"))
}

func (p *Endpoint) deploymentURL(deploymentName string, suffix string) (string, error) {
	if p.v1Mode {
		return p.v1URL(suffix), nil
	}
	if strings.TrimSpace(deploymentName) == "" {
		return "", fmt.Errorf("azure deployment name is required")
	}
	base := strings.TrimRight(p.baseUrl.String(), "/")
	escapedDeployment := url.PathEscape(deploymentName)
	return fmt.Sprintf("%s/openai/deployments/%s/%s?api-version=%s",
		base, escapedDeployment, strings.TrimLeft(suffix, "/"), url.QueryEscape(p.apiVersion)), nil
}

func (p *Endpoint) openaiURL(suffix string) string {
	if p.v1Mode {
		return p.v1URL(suffix)
	}
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return fmt.Sprintf("%s/openai/%s?api-version=%s",
		base, strings.TrimLeft(suffix, "/"), url.QueryEscape(p.apiVersion))
}

func appendPaginationQuery(endpointPath string, after *string, limit *int32) (string, error) {
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return "", fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()
	return parsedURL.String(), nil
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
	p.setAuthHeader(httpRequest)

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
	sanitized := openaiRequest.StripOpenAIIncompatibleFields()
	endpointPath, err := p.deploymentURL(sanitized.Model, "chat/completions")
	if err != nil {
		return nil, err
	}

	var openAiResponse openai.ChatCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, sanitized, &openAiResponse); err != nil {
		return nil, err
	}
	return &openAiResponse, nil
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

		streamRequest := *openaiRequest.StripOpenAIIncompatibleFields()
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.deploymentURL(streamRequest.Model, "chat/completions")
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
		p.setAuthHeader(httpRequest)
		httpRequest.Header.Set("Accept", "text/event-stream")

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

// GenerateCompletion implements provider.TextCompletionEndpoint for legacy /completions calls.
func (p *Endpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.deploymentURL(req.Model, "completions")
	if err != nil {
		return nil, err
	}
	var resp openai.LegacyCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.deploymentURL(embeddingRequest.Model, "embeddings")
	if err != nil {
		return nil, err
	}

	var embeddingResponse openai.EmbeddingResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, embeddingRequest, &embeddingResponse); err != nil {
		return nil, err
	}
	return &embeddingResponse, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	deploymentName := "gpt-image-1.5"
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		deploymentName = *imageRequest.Model
	}
	endpointPath, err := p.deploymentURL(deploymentName, "images/generations")
	if err != nil {
		return nil, err
	}

	var imageResponse openai.ImageGenerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, imageRequest, &imageResponse); err != nil {
		return nil, err
	}
	return &imageResponse, nil
}

// EditImage implements provider.ImageEditEndpoint for multipart image edits.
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

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	imageField := "image"
	if len(request.AdditionalImages) > 0 {
		imageField = "image[]"
	}

	imageName := sanitizeMultipartFilename(request.ImageFilename, "image.png")
	imagePart, err := writer.CreateFormFile(imageField, imageName)
	if err != nil {
		return nil, fmt.Errorf("failed to create image form part: %w", err)
	}
	if _, err := imagePart.Write(request.ImageData); err != nil {
		return nil, fmt.Errorf("failed to write image data: %w", err)
	}

	for i, extraData := range request.AdditionalImages {
		if len(extraData) == 0 {
			return nil, fmt.Errorf("additional image %d data is required", i)
		}
		fallback := fmt.Sprintf("image_%d.png", i+1)
		rawName := ""
		if i < len(request.AdditionalImageNames) {
			rawName = request.AdditionalImageNames[i]
		}
		extraName := sanitizeMultipartFilename(rawName, fallback)
		extraPart, err := writer.CreateFormFile("image[]", extraName)
		if err != nil {
			return nil, fmt.Errorf("failed to create additional image form part: %w", err)
		}
		if _, err := extraPart.Write(extraData); err != nil {
			return nil, fmt.Errorf("failed to write additional image data: %w", err)
		}
	}

	if len(request.MaskData) > 0 {
		maskName := sanitizeMultipartFilename(request.MaskFilename, "mask.png")
		maskPart, err := writer.CreateFormFile("mask", maskName)
		if err != nil {
			return nil, fmt.Errorf("failed to create mask form part: %w", err)
		}
		if _, err := maskPart.Write(request.MaskData); err != nil {
			return nil, fmt.Errorf("failed to write mask data: %w", err)
		}
	}

	if err := writer.WriteField("prompt", request.Prompt); err != nil {
		return nil, fmt.Errorf("failed to write prompt field: %w", err)
	}

	deploymentName := strings.TrimSpace(request.Model)
	if deploymentName == "" {
		deploymentName = "gpt-image-1.5"
	}
	if err := writer.WriteField("model", deploymentName); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}

	if request.N != nil && *request.N > 0 {
		if err := writer.WriteField("n", strconv.FormatInt(int64(*request.N), 10)); err != nil {
			return nil, fmt.Errorf("failed to write n field: %w", err)
		}
	}
	if request.Size != nil && strings.TrimSpace(*request.Size) != "" {
		if err := writer.WriteField("size", strings.TrimSpace(*request.Size)); err != nil {
			return nil, fmt.Errorf("failed to write size field: %w", err)
		}
	}
	if request.ResponseFormat != nil && strings.TrimSpace(*request.ResponseFormat) != "" {
		if err := writer.WriteField("response_format", strings.TrimSpace(*request.ResponseFormat)); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.User != nil && strings.TrimSpace(*request.User) != "" {
		if err := writer.WriteField("user", strings.TrimSpace(*request.User)); err != nil {
			return nil, fmt.Errorf("failed to write user field: %w", err)
		}
	}
	if request.Background != nil && strings.TrimSpace(*request.Background) != "" {
		if err := writer.WriteField("background", strings.TrimSpace(*request.Background)); err != nil {
			return nil, fmt.Errorf("failed to write background field: %w", err)
		}
	}
	if request.Quality != nil && strings.TrimSpace(*request.Quality) != "" {
		if err := writer.WriteField("quality", strings.TrimSpace(*request.Quality)); err != nil {
			return nil, fmt.Errorf("failed to write quality field: %w", err)
		}
	}
	if request.InputFidelity != nil && strings.TrimSpace(*request.InputFidelity) != "" {
		if err := writer.WriteField("input_fidelity", strings.TrimSpace(*request.InputFidelity)); err != nil {
			return nil, fmt.Errorf("failed to write input_fidelity field: %w", err)
		}
	}
	if request.OutputFormat != nil && strings.TrimSpace(*request.OutputFormat) != "" {
		if err := writer.WriteField("output_format", strings.TrimSpace(*request.OutputFormat)); err != nil {
			return nil, fmt.Errorf("failed to write output_format field: %w", err)
		}
	}
	if request.OutputCompression != nil {
		if err := writer.WriteField("output_compression", strconv.FormatInt(int64(*request.OutputCompression), 10)); err != nil {
			return nil, fmt.Errorf("failed to write output_compression field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.deploymentURL(deploymentName, "images/edits")
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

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

	var imageResponse openai.ImageGenerationResponse
	if err := json.Unmarshal(responseBody, &imageResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &imageResponse, nil
}

func sanitizeMultipartFilename(raw, fallback string) string {
	name := strings.TrimSpace(raw)
	if name != "" {
		name = filepath.Base(name)
	}
	if name == "" || name == "." || name == "/" || name == ".." {
		name = fallback
	}
	return multipartFilenameSanitizer.Replace(name)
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

	deploymentName := request.Model
	if deploymentName == "" {
		deploymentName = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", deploymentName); err != nil {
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

	endpointPath, err := p.deploymentURL(deploymentName, "audio/transcriptions")
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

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

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	deploymentName := request.Model
	if deploymentName == "" {
		deploymentName = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", deploymentName); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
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

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.deploymentURL(deploymentName, "audio/translations")
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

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
		return &openai.AudioTranslationResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: defaultAudioTextContentType(request.ResponseFormat, respContentType),
		}, nil
	}

	var translationResponse openai.AudioTranslationResponse
	if err := json.Unmarshal(responseBody, &translationResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	translationResponse.RawBody = responseBody
	translationResponse.ContentType = "application/json"
	return &translationResponse, nil
}

func isPlainTextAudioFormat(responseFormat *string) bool {
	if responseFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
	case "text", "srt", "vtt":
		return true
	default:
		return false
	}
}

func isJSONAudioFormat(responseFormat *string) bool {
	if responseFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
	case "json", "verbose_json", "diarized_json":
		return true
	default:
		return false
	}
}

func shouldTreatAudioAsPlainText(responseFormat *string, respContentType string, body []byte) bool {
	if isPlainTextAudioFormat(responseFormat) {
		return true
	}
	if isJSONAudioFormat(responseFormat) {
		return false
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

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	deploymentName := request.Model
	if deploymentName == "" {
		deploymentName = "gpt-4o-mini-tts"
	}
	endpointPath, err := p.deploymentURL(deploymentName, "audio/speech")
	if err != nil {
		return nil, err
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
	p.setAuthHeader(httpRequest)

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
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath := p.v1URL("moderations")

	var moderationResponse openai.ModerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &moderationResponse); err != nil {
		var statusErr *provider.HTTPStatusError
		if errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusNotFound || statusErr.StatusCode == http.StatusMethodNotAllowed) {
			return nil, fmt.Errorf("content moderation is not supported on legacy Azure OpenAI endpoints; configure Azure OpenAI v1 API or Azure AI Content Safety: %w", err)
		}
		return nil, err
	}
	return &moderationResponse, nil
}

// CreateBatch implements provider.BatchEndpoint.
func (p *Endpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	if req == nil {
		return nil, fmt.Errorf("batch request is required")
	}
	endpointPath := p.openaiURL("batches")
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, req, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// GetBatch implements provider.BatchEndpoint.
func (p *Endpoint) GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("batches/" + url.PathEscape(batchID))
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// ListBatches implements provider.BatchEndpoint.
func (p *Endpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	endpointPath := p.openaiURL("batches")
	fullURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}
	var list openai.BatchListResponse
	if err := p.doJSONRequest(ctx, http.MethodGet, fullURL, nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// CancelBatch implements provider.BatchEndpoint.
func (p *Endpoint) CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("batches/" + url.PathEscape(batchID) + "/cancel")
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// UploadUpstreamFile implements provider.FileStagingEndpoint via multipart POST /files.
func (p *Endpoint) UploadUpstreamFile(ctx context.Context, filename string, purpose string, content []byte) (string, error) {
	trimmedPurpose := strings.TrimSpace(purpose)
	if trimmedPurpose == "" {
		return "", fmt.Errorf("purpose is required")
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	if err := writer.WriteField("purpose", trimmedPurpose); err != nil {
		return "", fmt.Errorf("failed to write purpose field: %w", err)
	}
	safeName := sanitizeMultipartFilename(filename, "upload.jsonl")
	part, err := writer.CreateFormFile("file", safeName)
	if err != nil {
		return "", fmt.Errorf("failed to create file form part: %w", err)
	}
	if _, err := part.Write(content); err != nil {
		return "", fmt.Errorf("failed to write file content: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath := p.openaiURL("files")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return "", fmt.Errorf("file upload failed: %w", err)
	}
	raw, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read file upload response: %w", err)
	}
	var fileResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &fileResp); err != nil {
		return "", fmt.Errorf("failed to decode file upload response: %w", err)
	}
	if strings.TrimSpace(fileResp.ID) == "" {
		return "", fmt.Errorf("upstream file upload returned empty file ID")
	}
	return fileResp.ID, nil
}

// DownloadUpstreamFileContent implements provider.FileStagingEndpoint via bounded GET /files/{id}/content.
func (p *Endpoint) DownloadUpstreamFileContent(ctx context.Context, upstreamFileID string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(upstreamFileID, "file ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("files/" + url.PathEscape(upstreamFileID) + "/content")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, fmt.Errorf("file download failed: %w", err)
	}
	return provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath := p.openaiURL("fine_tuning/jobs")

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID))

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	endpointPath := p.openaiURL("fine_tuning/jobs")
	fullURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}

	var jobList openai.FineTuningJobList
	if err := p.doJSONRequest(ctx, http.MethodGet, fullURL, nil, &jobList); err != nil {
		return nil, err
	}
	return &jobList, nil
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID) + "/cancel")

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ListFineTuningJobEvents implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ListFineTuningJobEvents(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobEventList, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID) + "/events")
	fullURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}
	var events openai.FineTuningJobEventList
	if err := p.doJSONRequest(ctx, http.MethodGet, fullURL, nil, &events); err != nil {
		return nil, err
	}
	return &events, nil
}

// ListFineTuningJobCheckpoints implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ListFineTuningJobCheckpoints(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobCheckpointList, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID) + "/checkpoints")
	fullURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}
	var checkpoints openai.FineTuningJobCheckpointList
	if err := p.doJSONRequest(ctx, http.MethodGet, fullURL, nil, &checkpoints); err != nil {
		return nil, err
	}
	return &checkpoints, nil
}

// PauseFineTuningJob implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) PauseFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID) + "/pause")
	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ResumeFineTuningJob implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ResumeFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "job ID"); err != nil {
		return nil, err
	}
	endpointPath := p.openaiURL("fine_tuning/jobs/" + url.PathEscape(jobID) + "/resume")
	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) Provider() string {
	return "azure"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	endpointPath := p.openaiURL("models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	p.setAuthHeader(req)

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
