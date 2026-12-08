package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const REGION = "azure"

var _ provider.AiEndpoint = (*Endpoint)(nil)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	apiVersion   string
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

	if apiVersion == "" {
		apiVersion = "2024-10-21"
	}

	return &Endpoint{
		region:       region,
		apiKey:       apiKey,
		baseUrl:      parsedBaseUrl,
		apiVersion:   apiVersion,
		client:       provider.NewHTTPClient(),
		streamClient: provider.NewStreamHTTPClient(),
	}, nil
}

func (p *Endpoint) deploymentURL(deploymentName string, suffix string) (string, error) {
	if strings.TrimSpace(deploymentName) == "" {
		return "", fmt.Errorf("azure deployment name is required")
	}
	base := strings.TrimRight(p.baseUrl.String(), "/")
	escapedDeployment := url.PathEscape(deploymentName)
	return fmt.Sprintf("%s/openai/deployments/%s/%s?api-version=%s",
		base, escapedDeployment, strings.TrimLeft(suffix, "/"), url.QueryEscape(p.apiVersion)), nil
}

func (p *Endpoint) openaiURL(suffix string) string {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return fmt.Sprintf("%s/openai/%s?api-version=%s",
		base, strings.TrimLeft(suffix, "/"), url.QueryEscape(p.apiVersion))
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
	httpRequest.Header.Set("api-key", p.apiKey)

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
	endpointPath, err := p.deploymentURL(openaiRequest.Model, "chat/completions")
	if err != nil {
		return nil, err
	}

	var openAiResponse openai.ChatCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, openaiRequest, &openAiResponse); err != nil {
		return nil, err
	}
	return &openAiResponse, nil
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

		endpointPath, err := p.deploymentURL(openaiRequest.Model, "chat/completions")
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
		httpRequest.Header.Set("api-key", p.apiKey)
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
	httpRequest.Header.Set("api-key", p.apiKey)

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

	var transcriptionResponse openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &transcriptionResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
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
	httpRequest.Header.Set("api-key", p.apiKey)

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

	var translationResponse openai.AudioTranslationResponse
	if err := json.Unmarshal(responseBody, &translationResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &translationResponse, nil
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
	httpRequest.Header.Set("api-key", p.apiKey)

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
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	deploymentName := "omni-moderation-latest"
	if request.Model != nil && strings.TrimSpace(*request.Model) != "" {
		deploymentName = *request.Model
	}
	endpointPath, err := p.deploymentURL(deploymentName, "moderations")
	if err != nil {
		return nil, err
	}

	var moderationResponse openai.ModerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &moderationResponse); err != nil {
		return nil, err
	}
	return &moderationResponse, nil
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
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()

	var jobList openai.FineTuningJobList
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL.String(), nil, &jobList); err != nil {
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
	req.Header.Set("api-key", p.apiKey)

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
