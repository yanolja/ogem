package modelgarden

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	// DefaultScope is the GCP OAuth2 scope used to authenticate with Vertex AI Model Garden MaaS endpoints.
	DefaultScope = "https://www.googleapis.com/auth/cloud-platform"

	// GlobalRegion identifies the global Vertex AI Model Garden endpoint.
	GlobalRegion = "global"

	// DefaultAPIVersion is the default Vertex AI Model Garden API version.
	DefaultAPIVersion = "v1"

	defaultPingModel = "meta/llama-4-scout-17b-16e-instruct-maas"
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

// Config configures a Vertex AI Model Garden MaaS OpenAI-compatible endpoint.
type Config struct {
	ProjectID    string
	Region       string
	APIVersion   string
	BaseURL      string
	TokenSource  oauth2.TokenSource
	HTTPClient   *http.Client
	StreamClient *http.Client
	PingModel    string
}

// Endpoint implements provider.AiEndpoint for Vertex AI Model Garden MaaS models
// (e.g., Llama, DeepSeek, Qwen, and Mistral models served via the Vertex OpenAI-compatible endpoint).
type Endpoint struct {
	projectID    string
	region       string
	baseURL      *url.URL
	tokenSource  oauth2.TokenSource
	client       *http.Client
	streamClient *http.Client
	pingModel    string
}

// DefaultBaseURL returns the Vertex AI Model Garden OpenAI-compatible base URL for projectID and region
// using the default "v1" API version.
// When region is "global", the global aiplatform host is used; otherwise the regional host is used.
func DefaultBaseURL(projectID, region string) (string, error) {
	return DefaultBaseURLWithAPIVersion(projectID, region, DefaultAPIVersion)
}

// DefaultBaseURLWithAPIVersion returns the Vertex AI Model Garden OpenAI-compatible base URL
// for projectID, region, and apiVersion (defaulting to "v1" when empty; "v1beta1" is supported
// for preview MaaS models).
func DefaultBaseURLWithAPIVersion(projectID, region, apiVersion string) (string, error) {
	project := strings.TrimSpace(projectID)
	if err := validateProjectID(project); err != nil {
		return "", err
	}
	loc := strings.ToLower(strings.TrimSpace(region))
	if err := validateRegion(loc); err != nil {
		return "", err
	}
	ver, err := normalizeAPIVersion(apiVersion)
	if err != nil {
		return "", err
	}
	if loc == GlobalRegion {
		return fmt.Sprintf(
			"https://aiplatform.googleapis.com/%s/projects/%s/locations/global/endpoints/openapi",
			ver,
			url.PathEscape(project),
		), nil
	}
	return fmt.Sprintf(
		"https://%s-aiplatform.googleapis.com/%s/projects/%s/locations/%s/endpoints/openapi",
		loc,
		ver,
		url.PathEscape(project),
		url.PathEscape(loc),
	), nil
}

func normalizeAPIVersion(apiVersion string) (string, error) {
	ver := strings.ToLower(strings.TrimSpace(apiVersion))
	if ver == "" {
		return DefaultAPIVersion, nil
	}
	switch ver {
	case "v1", "v1beta1":
		return ver, nil
	default:
		return "", fmt.Errorf("unsupported model garden API version: %q", apiVersion)
	}
}

// NewEndpoint creates a Vertex AI Model Garden MaaS endpoint using Application Default Credentials
// and the default "v1" API version.
func NewEndpoint(projectID, region string) (*Endpoint, error) {
	return NewEndpointWithAPIVersion(projectID, region, DefaultAPIVersion)
}

// NewEndpointWithAPIVersion creates a Vertex AI Model Garden MaaS endpoint using Application Default
// Credentials and an explicit API version (e.g., "v1" or "v1beta1" for preview MaaS models).
// An empty apiVersion defaults to "v1".
func NewEndpointWithAPIVersion(projectID, region, apiVersion string) (*Endpoint, error) {
	return NewEndpointWithConfig(Config{
		ProjectID:  projectID,
		Region:     region,
		APIVersion: apiVersion,
	})
}

// NewEndpointWithConfig creates a Vertex AI Model Garden MaaS endpoint with explicit overrides
// (such as a custom VPC/private BaseURL, TokenSource, or HTTPClient).
func NewEndpointWithConfig(cfg Config) (*Endpoint, error) {
	project := strings.TrimSpace(cfg.ProjectID)
	region := strings.ToLower(strings.TrimSpace(cfg.Region))
	rawBaseURL := strings.TrimSpace(cfg.BaseURL)

	if rawBaseURL == "" {
		var err error
		rawBaseURL, err = DefaultBaseURLWithAPIVersion(project, region, cfg.APIVersion)
		if err != nil {
			return nil, err
		}
	} else if region == "" {
		region = GlobalRegion
	}

	parsedBaseURL, err := url.Parse(rawBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid model garden base URL: %w", err)
	}
	if (parsedBaseURL.Scheme != "http" && parsedBaseURL.Scheme != "https") || parsedBaseURL.Host == "" {
		return nil, fmt.Errorf("invalid model garden base URL: must use http or https with non-empty host")
	}

	tokenSource := cfg.TokenSource
	if tokenSource == nil {
		ts, err := google.DefaultTokenSource(context.Background(), DefaultScope)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Google default token source: %w", err)
		}
		tokenSource = ts
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = provider.NewHTTPClient()
	}
	streamClient := cfg.StreamClient
	if streamClient == nil {
		if cfg.HTTPClient != nil {
			streamClient = cfg.HTTPClient
		} else {
			streamClient = provider.NewStreamHTTPClient()
		}
	}

	pingModel := strings.TrimSpace(cfg.PingModel)
	if pingModel == "" {
		pingModel = defaultPingModel
	}

	return &Endpoint{
		projectID:    project,
		region:       region,
		baseURL:      parsedBaseURL,
		tokenSource:  tokenSource,
		client:       httpClient,
		streamClient: streamClient,
		pingModel:    pingModel,
	}, nil
}

func validateProjectID(project string) error {
	if project == "" {
		return fmt.Errorf("model garden project ID is required")
	}
	if err := provider.ValidatePathSegmentID(project, "model garden project ID"); err != nil {
		return err
	}
	if strings.ContainsAny(project, " \t?#@") {
		return fmt.Errorf("invalid model garden project ID")
	}
	return nil
}

func validateRegion(region string) error {
	if region == "" {
		return fmt.Errorf("model garden region is required")
	}
	for i := 0; i < len(region); i++ {
		c := region[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return fmt.Errorf("invalid model garden region")
		}
	}
	if region[0] == '-' || region[len(region)-1] == '-' {
		return fmt.Errorf("invalid model garden region")
	}
	return nil
}

func (ep *Endpoint) endpointURL(elem ...string) (string, error) {
	if ep.baseURL == nil {
		return "", fmt.Errorf("model garden base URL is not configured")
	}
	base := strings.TrimRight(ep.baseURL.String(), "/")
	return url.JoinPath(base, elem...)
}

func (ep *Endpoint) authorizeRequest(req *http.Request) error {
	if ep.tokenSource == nil {
		return fmt.Errorf("model garden token source is not configured")
	}
	token, err := ep.tokenSource.Token()
	if err != nil {
		return fmt.Errorf("failed to obtain OAuth2 token: %w", err)
	}
	if token == nil || strings.TrimSpace(token.AccessToken) == "" {
		return fmt.Errorf("empty OAuth2 access token")
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	return nil
}

func (ep *Endpoint) doJSONRequest(ctx context.Context, method string, endpointPath string, payload any, out any) error {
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
	if err := ep.authorizeRequest(httpRequest); err != nil {
		return err
	}

	httpResponse, err := ep.client.Do(httpRequest)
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

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(openaiRequest.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}

	reqCopy := *openaiRequest
	streamingDisabled := false
	reqCopy.Stream = &streamingDisabled

	endpointPath, err := ep.endpointURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var response openai.ChatCompletionResponse
	if err := ep.doJSONRequest(ctx, http.MethodPost, endpointPath, &reqCopy, &response); err != nil {
		return nil, err
	}
	return &response, nil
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
		if strings.TrimSpace(openaiRequest.Model) == "" {
			errorCh <- fmt.Errorf("model is required")
			return
		}

		streamRequest := *openaiRequest
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled
		if streamRequest.StreamOptions == nil {
			includeUsage := true
			streamRequest.StreamOptions = &openai.StreamOptions{
				IncludeUsage: &includeUsage,
			}
		} else if streamRequest.StreamOptions.IncludeUsage == nil {
			opts := *streamRequest.StreamOptions
			includeUsage := true
			opts.IncludeUsage = &includeUsage
			streamRequest.StreamOptions = &opts
		}

		jsonData, err := json.Marshal(&streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := ep.endpointURL("chat", "completions")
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
		if err := ep.authorizeRequest(httpRequest); err != nil {
			errorCh <- err
			return
		}

		httpResponse, err := ep.streamClient.Do(httpRequest)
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

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if strings.TrimSpace(embeddingRequest.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(embeddingRequest.Input) == 0 {
		return nil, fmt.Errorf("embedding input is required")
	}

	endpointPath, err := ep.endpointURL("embeddings")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var response openai.EmbeddingResponse
	if err := ep.doJSONRequest(ctx, http.MethodPost, endpointPath, embeddingRequest, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by Model Garden provider")
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by Model Garden provider")
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Model Garden provider")
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Model Garden provider")
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by Model Garden provider")
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Model Garden provider")
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Model Garden provider")
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Model Garden provider")
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Model Garden provider")
}

func (ep *Endpoint) Provider() string {
	return "modelgarden"
}

func (ep *Endpoint) Region() string {
	return ep.region
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	maxTokens := int32(1)
	pingText := "ping"
	streamingDisabled := false
	payload := &openai.ChatCompletionRequest{
		Model:     ep.pingModel,
		MaxTokens: &maxTokens,
		Stream:    &streamingDisabled,
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &pingText}},
		},
	}

	endpointPath, err := ep.endpointURL("chat", "completions")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	if err := ep.doJSONRequest(ctx, http.MethodPost, endpointPath, payload, nil); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (ep *Endpoint) Shutdown() error {
	if ep.client != nil {
		ep.client.CloseIdleConnections()
	}
	if ep.streamClient != nil && ep.streamClient != ep.client {
		ep.streamClient.CloseIdleConnections()
	}
	return nil
}
