package watsonx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	// REGION is the default IBM Cloud region identifier for watsonx.ai endpoints.
	REGION = "us-south"

	defaultBaseURL     = "https://us-south.ml.cloud.ibm.com"
	defaultIAMURL      = "https://iam.cloud.ibm.com/identity/token"
	defaultAPIVersion  = "2024-05-31"
	tokenRefreshMargin = 60 * time.Second
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

// Config configures a native IBM watsonx.ai endpoint.
type Config struct {
	Region       string
	BaseURL      string
	IAMURL       string
	APIKey       string
	ProjectID    string
	APIVersion   string
	HTTPClient   *http.Client
	StreamClient *http.Client
}

// Endpoint implements provider.AiEndpoint for IBM watsonx.ai with built-in IBM Cloud IAM token caching.
type Endpoint struct {
	region           string
	baseURL          *url.URL
	iamURL           *url.URL
	apiKey           string
	projectID        string
	apiVersion       string
	httpClient       *http.Client
	streamClient     *http.Client
	ownsHTTPClient   bool
	ownsStreamClient bool

	mu          sync.Mutex
	cachedToken string
	tokenExpiry time.Time
	now         func() time.Time
}

type iamTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	Expiration  int64  `json:"expiration"`
}

type chatRequest struct {
	ProjectID        string                 `json:"project_id"`
	ModelID          string                 `json:"model_id"`
	Messages         []openai.Message       `json:"messages"`
	Tools            []openai.Tool          `json:"tools,omitempty"`
	ToolChoice       *openai.ToolChoice     `json:"tool_choice,omitempty"`
	ResponseFormat   *openai.ResponseFormat `json:"response_format,omitempty"`
	Temperature      *float32               `json:"temperature,omitempty"`
	TopP             *float32               `json:"top_p,omitempty"`
	MaxTokens        *int32                 `json:"max_tokens,omitempty"`
	CandidateCount   *int32                 `json:"n,omitempty"`
	Seed             *int32                 `json:"seed,omitempty"`
	FrequencyPenalty *float32               `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float32               `json:"presence_penalty,omitempty"`
	Stop             []string               `json:"stop,omitempty"`
	Logprobs         *bool                  `json:"logprobs,omitempty"`
	TopLogprobs      *int32                 `json:"top_logprobs,omitempty"`
}

type chatResponse struct {
	openai.ChatCompletionResponse
	ModelID string `json:"model_id"`
}

type embeddingRequest struct {
	ModelID   string   `json:"model_id"`
	ProjectID string   `json:"project_id"`
	Inputs    []string `json:"inputs"`
}

type embeddingResponse struct {
	ModelID string `json:"model_id"`
	Results []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"results"`
	InputTokenCount int32 `json:"input_token_count"`
}

// NewEndpoint creates a watsonx.ai endpoint using the default IBM Cloud IAM token URL and API version.
func NewEndpoint(region, baseURL, apiKey, projectID string) (*Endpoint, error) {
	return NewEndpointWithConfig(Config{
		Region:    region,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		ProjectID: projectID,
	})
}

// NewEndpointWithConfig creates a watsonx.ai endpoint from explicit configuration.
// It fails closed if APIKey or ProjectID is empty, or if BaseURL or IAMURL is invalid.
func NewEndpointWithConfig(cfg Config) (*Endpoint, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("watsonx api key is required")
	}

	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" {
		return nil, fmt.Errorf("watsonx project_id is required")
	}

	parsedBase, err := parseURL(cfg.BaseURL, defaultBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid watsonx base URL: %w", err)
	}

	parsedIAM, err := parseURL(cfg.IAMURL, defaultIAMURL)
	if err != nil {
		return nil, fmt.Errorf("invalid watsonx IAM URL: %w", err)
	}

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = REGION
	}

	apiVersion := strings.TrimSpace(cfg.APIVersion)
	if apiVersion == "" {
		apiVersion = defaultAPIVersion
	}

	httpClient := cfg.HTTPClient
	ownsHTTP := false
	if httpClient == nil {
		httpClient = provider.NewHTTPClient()
		ownsHTTP = true
	}

	streamClient := cfg.StreamClient
	ownsStream := false
	if streamClient == nil {
		streamClient = provider.NewStreamHTTPClient()
		ownsStream = true
	}

	return &Endpoint{
		region:           region,
		baseURL:          parsedBase,
		iamURL:           parsedIAM,
		apiKey:           apiKey,
		projectID:        projectID,
		apiVersion:       apiVersion,
		httpClient:       httpClient,
		streamClient:     streamClient,
		ownsHTTPClient:   ownsHTTP,
		ownsStreamClient: ownsStream,
		now:              time.Now,
	}, nil
}

func parseURL(raw, fallback string) (*url.URL, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		target = fallback
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("URL must use http or https scheme")
	}
	if parsed.Hostname() == "" {
		return nil, fmt.Errorf("URL host is required")
	}
	parsed.Scheme = scheme
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed, nil
}

func (e *Endpoint) buildURL(relPath string, extraQuery url.Values) string {
	u := *e.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + relPath
	u.RawPath = ""
	q := u.Query()
	q.Set("version", e.apiVersion)
	for k, vals := range extraQuery {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (e *Endpoint) getAccessToken(ctx context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now()
	if e.cachedToken != "" && now.Add(tokenRefreshMargin).Before(e.tokenExpiry) {
		return e.cachedToken, nil
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ibm:params:oauth:grant-type:apikey")
	form.Set("apikey", e.apiKey)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.iamURL.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to create IAM token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- IAM URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to exchange IAM token: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return "", fmt.Errorf("IAM token exchange failed: %w", err)
	}

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read IAM token response: %w", err)
	}

	var parsed iamTokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode IAM token response: %w", err)
	}

	token := strings.TrimSpace(parsed.AccessToken)
	if token == "" {
		return "", fmt.Errorf("IAM token response missing access_token")
	}

	var expiry time.Time
	switch {
	case parsed.Expiration > 0:
		expiry = time.Unix(parsed.Expiration, 0)
	case parsed.ExpiresIn > 0:
		expiry = now.Add(time.Duration(parsed.ExpiresIn) * time.Second)
	default:
		expiry = now
	}

	e.cachedToken = token
	e.tokenExpiry = expiry
	return token, nil
}

func (e *Endpoint) buildChatRequest(request *openai.ChatCompletionRequest) chatRequest {
	maxTokens := request.MaxTokens
	if request.MaxCompletionTokens != nil {
		maxTokens = request.MaxCompletionTokens
	}
	var stop []string
	if request.StopSequences != nil {
		stop = request.StopSequences.Sequences
	}

	return chatRequest{
		ProjectID:        e.projectID,
		ModelID:          strings.TrimSpace(request.Model),
		Messages:         request.Messages,
		Tools:            request.Tools,
		ToolChoice:       request.ToolChoice,
		ResponseFormat:   request.ResponseFormat,
		Temperature:      request.Temperature,
		TopP:             request.TopP,
		MaxTokens:        maxTokens,
		CandidateCount:   request.CandidateCount,
		Seed:             request.Seed,
		FrequencyPenalty: request.FrequencyPenalty,
		PresencePenalty:  request.PresencePenalty,
		Stop:             stop,
		Logprobs:         request.Logprobs,
		TopLogprobs:      request.TopLogprobs,
	}
}

// GenerateChatCompletion calls POST /ml/v1/text/chat?version={apiVersion}.
func (e *Endpoint) GenerateChatCompletion(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("chat completion request is required")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, fmt.Errorf("chat completion model is required")
	}

	token, err := e.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	jsonData, err := json.Marshal(e.buildChatRequest(request))
	if err != nil {
		return nil, fmt.Errorf("failed to marshal chat request: %w", err)
	}

	targetURL := e.buildURL("/ml/v1/text/chat", nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create chat request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send chat request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read chat response: %w", err)
	}

	var parsed chatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode chat response: %w", err)
	}

	out := parsed.ChatCompletionResponse
	if out.Object == "" {
		out.Object = "chat.completion"
	}
	if out.Model == "" {
		if parsed.ModelID != "" {
			out.Model = parsed.ModelID
		} else {
			out.Model = request.Model
		}
	}
	return &out, nil
}

// GenerateChatCompletionStream calls POST /ml/v1/text/chat_stream?version={apiVersion} over SSE.
func (e *Endpoint) GenerateChatCompletionStream(ctx context.Context, request *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	respCh := make(chan *openai.ChatCompletionStreamResponse, 16)
	errCh := make(chan error, 1)

	if request == nil {
		errCh <- fmt.Errorf("chat completion request is required")
		close(respCh)
		close(errCh)
		return respCh, errCh
	}
	if strings.TrimSpace(request.Model) == "" {
		errCh <- fmt.Errorf("chat completion model is required")
		close(respCh)
		close(errCh)
		return respCh, errCh
	}

	jsonData, err := json.Marshal(e.buildChatRequest(request))
	if err != nil {
		errCh <- fmt.Errorf("failed to marshal streaming chat request: %w", err)
		close(respCh)
		close(errCh)
		return respCh, errCh
	}

	targetURL := e.buildURL("/ml/v1/text/chat_stream", nil)

	go func() {
		defer close(respCh)
		defer close(errCh)

		token, err := e.getAccessToken(ctx)
		if err != nil {
			errCh <- err
			return
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
		if err != nil {
			errCh <- fmt.Errorf("failed to create streaming chat request: %w", err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")

		// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
		resp, err := e.streamClient.Do(req)
		if err != nil {
			errCh <- fmt.Errorf("failed to send streaming chat request: %w", err)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if err := provider.CheckHTTPStatus(resp); err != nil {
			provider.DrainAndClose(resp.Body)
			errCh <- err
			return
		}

		provider.StreamOpenAICompatibleSSE(ctx, resp.Body, respCh, errCh)
	}()

	return respCh, errCh
}

// GenerateEmbedding calls POST /ml/v1/text/embeddings?version={apiVersion}.
func (e *Endpoint) GenerateEmbedding(ctx context.Context, request *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("embedding request is required")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, fmt.Errorf("embedding model is required")
	}
	if len(request.Input) == 0 {
		return nil, fmt.Errorf("embedding input is required")
	}

	token, err := e.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	payload := embeddingRequest{
		ModelID:   strings.TrimSpace(request.Model),
		ProjectID: e.projectID,
		Inputs:    request.Input,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal embedding request: %w", err)
	}

	targetURL := e.buildURL("/ml/v1/text/embeddings", nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create embedding request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send embedding request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read embedding response: %w", err)
	}

	var parsed embeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode embedding response: %w", err)
	}

	objects := make([]openai.EmbeddingObject, len(parsed.Results))
	var outIdx int32
	for idx, item := range parsed.Results {
		objects[idx] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: item.Embedding,
			Index:     outIdx,
		}
		outIdx++
	}

	model := parsed.ModelID
	if model == "" {
		model = request.Model
	}

	out := &openai.EmbeddingResponse{
		Object: "list",
		Data:   objects,
		Model:  model,
		Usage: openai.EmbeddingUsage{
			PromptTokens: parsed.InputTokenCount,
			TotalTokens:  parsed.InputTokenCount,
		},
	}
	if request.EncodingFormat != nil && strings.TrimSpace(*request.EncodingFormat) != "" {
		out.ApplyEncodingFormat(*request.EncodingFormat)
	}
	return out, nil
}

// Ping verifies IAM token acquisition and watsonx.ai reachability via GET /ml/v1/foundation_model_specs.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	token, err := e.getAccessToken(ctx)
	if err != nil {
		return 0, err
	}

	query := url.Values{}
	query.Set("limit", "1")
	targetURL := e.buildURL("/ml/v1/foundation_model_specs", query)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create ping request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to send ping request: %w", err)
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

// Provider returns "watsonx".
func (e *Endpoint) Provider() string {
	return "watsonx"
}

// Region returns the configured endpoint region.
func (e *Endpoint) Region() string {
	return e.region
}

// Shutdown releases idle connections on HTTP clients owned by this endpoint.
func (e *Endpoint) Shutdown() error {
	if e.ownsHTTPClient && e.httpClient != nil {
		e.httpClient.CloseIdleConnections()
	}
	if e.ownsStreamClient && e.streamClient != nil {
		e.streamClient.CloseIdleConnections()
	}
	return nil
}

func (e *Endpoint) GenerateImage(ctx context.Context, request *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation is not supported by watsonx provider")
}

func (e *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription is not supported by watsonx provider")
}

func (e *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation is not supported by watsonx provider")
}

func (e *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation is not supported by watsonx provider")
}

func (e *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation is not supported by watsonx provider")
}

func (e *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by watsonx provider")
}

func (e *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by watsonx provider")
}

func (e *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by watsonx provider")
}

func (e *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by watsonx provider")
}
