package huggingface

import (
	"bytes"
	"context"
	"encoding/base64"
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
	REGION                          = "huggingface"
	defaultBaseURL                  = "https://router.huggingface.co/v1"
	defaultImageModel               = "black-forest-labs/FLUX.1-dev"
	defaultAudioModel               = "openai/whisper-large-v3-turbo"
	defaultTTSModel                 = "suno/bark"
	defaultModerationModel          = "unitary/toxic-bert"
	moderationFlagThreshold float32 = 0.5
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

func NewEndpoint(region string, baseUrl string, apiKey string) (*Endpoint, error) {
	trimmedURL := strings.TrimSpace(baseUrl)
	if trimmedURL == "" {
		trimmedURL = defaultBaseURL
	}

	parsedBaseUrl, err := url.Parse(trimmedURL)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}
	scheme := strings.ToLower(parsedBaseUrl.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}
	if parsedBaseUrl.Hostname() == "" {
		return nil, fmt.Errorf("invalid endpoint: URL host is required")
	}
	parsedBaseUrl.Scheme = scheme
	parsedBaseUrl.Path = strings.TrimRight(parsedBaseUrl.Path, "/")
	parsedBaseUrl.RawPath = ""
	parsedBaseUrl.Fragment = ""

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

// endpointURL builds an OpenAI-compatible Inference Providers Router URL (e.g. /v1/chat/completions).
// Legacy /hf-inference base URLs are automatically mapped to the sibling /v1 router path.
func (p *Endpoint) endpointURL(relPath string) string {
	u := *p.baseUrl
	cleanPath := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(cleanPath, "/hf-inference") {
		cleanPath = strings.TrimSuffix(cleanPath, "/hf-inference") + "/v1"
	}
	u.Path = cleanPath + relPath
	u.RawPath = ""
	return u.String()
}

// hfInferenceModelURL derives the router root's /hf-inference/models/{model} URL for
// binary image and TTS tasks that remain on the HF Inference pipeline surface.
func (p *Endpoint) hfInferenceModelURL(model string) (string, error) {
	escapedModel, err := escapeModelPath(model)
	if err != nil {
		return "", err
	}
	u := *p.baseUrl
	cleanPath := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(cleanPath, "/hf-inference"):
		// Already pointing at the hf-inference prefix.
	case strings.HasSuffix(cleanPath, "/v1"):
		cleanPath = strings.TrimSuffix(cleanPath, "/v1") + "/hf-inference"
	default:
		cleanPath += "/hf-inference"
	}
	query := u.RawQuery
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = cleanPath
	u.RawPath = ""
	full := strings.TrimRight(u.String(), "/") + "/models/" + escapedModel
	if query != "" {
		full += "?" + query
	}
	return full, nil
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(openaiRequest.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}

	reqCopy := *openaiRequest.StripGatewayExtensions()
	streamingDisabled := false
	reqCopy.Stream = &streamingDisabled

	jsonData, err := json.Marshal(reqCopy)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath := p.endpointURL("/chat/completions")
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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
		if strings.TrimSpace(openaiRequest.Model) == "" {
			errorCh <- fmt.Errorf("model is required")
			return
		}

		streamRequest := *openaiRequest.StripGatewayExtensions()
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath := p.endpointURL("/chat/completions")
		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
		if err != nil {
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream")
		httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

		// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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
	if strings.TrimSpace(embeddingRequest.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}

	jsonData, err := json.Marshal(embeddingRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath := p.endpointURL("/embeddings")
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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

	var openaiResponse openai.EmbeddingResponse
	if err := json.Unmarshal(body, &openaiResponse); err != nil {
		return nil, fmt.Errorf("failed to decode embeddings: %w", err)
	}
	if openaiResponse.Object == "" {
		openaiResponse.Object = "list"
	}
	if openaiResponse.Model == "" {
		openaiResponse.Model = embeddingRequest.Model
	}
	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		openaiResponse.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}

	return &openaiResponse, nil
}

func parseImageSize(size string) (int, int, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(size)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid image size %q: expected WxH", size)
	}
	w, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || w <= 0 {
		return 0, 0, fmt.Errorf("invalid image width in size %q", size)
	}
	h, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || h <= 0 {
		return 0, 0, fmt.Errorf("invalid image height in size %q", size)
	}
	return w, h, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(imageRequest.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	payload := map[string]any{
		"inputs": imageRequest.Prompt,
	}
	params := make(map[string]any)
	if imageRequest.Quality != nil {
		switch strings.ToLower(strings.TrimSpace(*imageRequest.Quality)) {
		case "hd", "high":
			params["num_inference_steps"] = 50
			params["guidance_scale"] = 7.5
		}
	}
	if imageRequest.Size != nil && strings.TrimSpace(*imageRequest.Size) != "" {
		w, h, err := parseImageSize(*imageRequest.Size)
		if err != nil {
			return nil, err
		}
		params["width"] = w
		params["height"] = h
	}
	if len(params) > 0 {
		payload["parameters"] = params
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	modelName := defaultImageModel
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		modelName = *imageRequest.Model
	}
	endpointPath, err := p.hfInferenceModelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction and model segments are escaped by escapeModelPath.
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

func buildAudioMultipartBody(
	filename string,
	fallbackFile string,
	contentType string,
	audioData []byte,
	model string,
	language *string,
	prompt *string,
	responseFormat *string,
	temperature *float32,
) ([]byte, string, error) {
	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)

	if err := provider.WriteAudioFormFile(writer, "file", filename, fallbackFile, contentType, audioData); err != nil {
		return nil, "", err
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, "", fmt.Errorf("failed to write model field: %w", err)
	}
	if language != nil && strings.TrimSpace(*language) != "" {
		if err := writer.WriteField("language", strings.TrimSpace(*language)); err != nil {
			return nil, "", fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if prompt != nil && strings.TrimSpace(*prompt) != "" {
		if err := writer.WriteField("prompt", *prompt); err != nil {
			return nil, "", fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if responseFormat != nil && strings.TrimSpace(*responseFormat) != "" {
		if err := writer.WriteField("response_format", strings.TrimSpace(*responseFormat)); err != nil {
			return nil, "", fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if temperature != nil {
		if err := writer.WriteField("temperature", strconv.FormatFloat(float64(*temperature), 'f', -1, 32)); err != nil {
			return nil, "", fmt.Errorf("failed to write temperature field: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("failed to close multipart writer: %w", err)
	}
	return payload.Bytes(), writer.FormDataContentType(), nil
}

func decodeAudioTextResponse(raw []byte, respContentType string, requestedFormat *string) (string, error) {
	if isPlainTextAudioFormat(respContentType, requestedFormat) {
		return string(raw), nil
	}
	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode audio response: %w", err)
	}
	return parsed.Text, nil
}

func isPlainTextAudioFormat(respContentType string, requestedFormat *string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(respContentType)), "text/") {
		return true
	}
	if requestedFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*requestedFormat)) {
		case "text", "srt", "vtt":
			return true
		}
	}
	return false
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelName := defaultAudioModel
	if strings.TrimSpace(request.Model) != "" {
		modelName = strings.TrimSpace(request.Model)
	}

	bodyBytes, contentType, err := buildAudioMultipartBody(
		request.Filename,
		request.File,
		request.ContentType,
		request.AudioData,
		modelName,
		request.Language,
		request.Prompt,
		request.ResponseFormat,
		request.Temperature,
	)
	if err != nil {
		return nil, err
	}

	endpointPath := p.endpointURL("/audio/transcriptions")
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", contentType)
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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

	text, err := decodeAudioTextResponse(body, httpResponse.Header.Get("Content-Type"), request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	return &openai.AudioTranscriptionResponse{
		Text: text,
	}, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	modelName := defaultAudioModel
	if strings.TrimSpace(request.Model) != "" {
		modelName = strings.TrimSpace(request.Model)
	}

	bodyBytes, contentType, err := buildAudioMultipartBody(
		request.Filename,
		request.File,
		request.ContentType,
		request.AudioData,
		modelName,
		nil,
		request.Prompt,
		request.ResponseFormat,
		request.Temperature,
	)
	if err != nil {
		return nil, err
	}

	endpointPath := p.endpointURL("/audio/translations")
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", contentType)
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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

	text, err := decodeAudioTextResponse(body, httpResponse.Header.Get("Content-Type"), request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	return &openai.AudioTranslationResponse{
		Text: text,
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

	endpointPath, err := p.hfInferenceModelURL(modelName)
	if err != nil {
		return nil, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction and model segments are escaped by escapeModelPath.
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

type hfModerationLabel struct {
	Label string  `json:"label"`
	Score float32 `json:"score"`
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	inputs := extractHFModerationInputs(request)
	if len(inputs) == 0 {
		return nil, fmt.Errorf("moderation input is required")
	}

	modelName := resolveHFModerationModel(request.Model)
	endpointPath, err := p.hfInferenceModelURL(modelName)
	if err != nil {
		return nil, err
	}

	var inputField any = inputs
	if len(inputs) == 1 {
		inputField = inputs[0]
	}
	jsonData, err := json.Marshal(map[string]any{
		"inputs": inputField,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal moderation request: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction and model segments are escaped by escapeModelPath.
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

	batches, err := parseHFModerationResponse(body, len(inputs))
	if err != nil {
		return nil, err
	}

	results := make([]openai.ModerationResult, len(batches))
	for i, labels := range batches {
		results[i] = mapHFModerationScores(labels)
	}

	return &openai.ModerationResponse{
		ID:      fmt.Sprintf("modr-hf-%d", time.Now().UnixNano()),
		Model:   modelName,
		Results: results,
	}, nil
}

func resolveHFModerationModel(model *string) string {
	if model == nil {
		return defaultModerationModel
	}
	trimmed := strings.TrimSpace(*model)
	if trimmed == "" ||
		strings.EqualFold(trimmed, "omni-moderation-latest") ||
		strings.EqualFold(trimmed, "text-moderation-latest") ||
		strings.EqualFold(trimmed, "text-moderation-stable") {
		return defaultModerationModel
	}
	return trimmed
}

func extractHFModerationInputs(request *openai.ModerationRequest) []string {
	if request == nil {
		return nil
	}
	if len(request.Input) > 0 {
		return request.Input
	}
	var out []string
	for _, part := range request.MultiModalInput {
		if strings.EqualFold(strings.TrimSpace(part.Type), "text") && part.Text != nil {
			out = append(out, *part.Text)
		}
	}
	return out
}

func parseHFModerationResponse(body []byte, expectedCount int) ([][]hfModerationLabel, error) {
	var nested [][]hfModerationLabel
	if err := json.Unmarshal(body, &nested); err == nil {
		if len(nested) == 0 {
			return nil, fmt.Errorf("unexpected empty moderation response from HuggingFace")
		}
		if len(nested) != expectedCount {
			return nil, fmt.Errorf("unexpected moderation result count from HuggingFace: got %d, want %d", len(nested), expectedCount)
		}
		return nested, nil
	}

	var flat []hfModerationLabel
	if err := json.Unmarshal(body, &flat); err != nil {
		return nil, fmt.Errorf("failed to decode HuggingFace moderation response: %w", err)
	}
	if len(flat) == 0 {
		return nil, fmt.Errorf("unexpected empty moderation response from HuggingFace")
	}
	if expectedCount != 1 {
		return nil, fmt.Errorf("unexpected flat moderation response for %d inputs", expectedCount)
	}
	return [][]hfModerationLabel{flat}, nil
}

func mapHFModerationScores(labels []hfModerationLabel) openai.ModerationResult {
	var (
		res      openai.ModerationResult
		maxScore float32
	)

	apply := func(targetScore *float32, targetFlag *bool, score float32) {
		if score > *targetScore {
			*targetScore = score
		}
		if score >= moderationFlagThreshold {
			*targetFlag = true
		}
		if score > maxScore {
			maxScore = score
		}
	}

	for _, item := range labels {
		score := item.Score
		if score < 0 {
			score = 0
		}
		norm := strings.ToLower(strings.TrimSpace(item.Label))
		norm = strings.ReplaceAll(norm, " ", "_")

		switch norm {
		case "toxic", "severe_toxic", "obscene", "insult", "harassment", "profanity":
			apply(&res.CategoryScores.Harassment, &res.Categories.Harassment, score)
		case "harassment/threatening", "harassment_threatening":
			apply(&res.CategoryScores.HarassmentThreatening, &res.Categories.HarassmentThreatening, score)
			apply(&res.CategoryScores.Harassment, &res.Categories.Harassment, score)
		case "threat", "threats":
			apply(&res.CategoryScores.Violence, &res.Categories.Violence, score)
			apply(&res.CategoryScores.HarassmentThreatening, &res.Categories.HarassmentThreatening, score)
		case "identity_hate", "hate", "hate_speech", "hate-speech":
			apply(&res.CategoryScores.Hate, &res.Categories.Hate, score)
		case "hate/threatening", "hate_threatening":
			apply(&res.CategoryScores.HateThreatening, &res.Categories.HateThreatening, score)
			apply(&res.CategoryScores.Hate, &res.Categories.Hate, score)
		case "violence":
			apply(&res.CategoryScores.Violence, &res.Categories.Violence, score)
		case "violence/graphic", "violence_graphic":
			apply(&res.CategoryScores.ViolenceGraphic, &res.Categories.ViolenceGraphic, score)
			apply(&res.CategoryScores.Violence, &res.Categories.Violence, score)
		case "sexual", "sexual_content", "nsfw":
			apply(&res.CategoryScores.Sexual, &res.Categories.Sexual, score)
		case "sexual/minors", "sexual_minors":
			apply(&res.CategoryScores.SexualMinors, &res.Categories.SexualMinors, score)
			apply(&res.CategoryScores.Sexual, &res.Categories.Sexual, score)
		case "self-harm", "self_harm", "selfharm":
			apply(&res.CategoryScores.SelfHarm, &res.Categories.SelfHarm, score)
		case "self-harm/intent", "self_harm_intent":
			apply(&res.CategoryScores.SelfHarmIntent, &res.Categories.SelfHarmIntent, score)
			apply(&res.CategoryScores.SelfHarm, &res.Categories.SelfHarm, score)
		case "self-harm/instructions", "self_harm_instructions":
			apply(&res.CategoryScores.SelfHarmInstructions, &res.Categories.SelfHarmInstructions, score)
			apply(&res.CategoryScores.SelfHarm, &res.Categories.SelfHarm, score)
		case "illicit":
			apply(&res.CategoryScores.Illicit, &res.Categories.Illicit, score)
		case "illicit/violent", "illicit_violent":
			apply(&res.CategoryScores.IllicitViolent, &res.Categories.IllicitViolent, score)
			apply(&res.CategoryScores.Illicit, &res.Categories.Illicit, score)
		}
	}

	res.Flagged = maxScore >= moderationFlagThreshold
	return res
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpointURL("/models"), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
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
