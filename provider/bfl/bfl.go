package bfl

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	// REGION is the default region identifier for Black Forest Labs endpoints.
	REGION = "bfl"

	defaultBaseURL      = "https://api.bfl.ai/v1"
	defaultImageModel   = "flux-pro-1.1"
	defaultEditModel    = "flux-kontext-pro"
	defaultFillModel    = "flux-pro-1.0-fill"
	defaultPollInterval = 500 * time.Millisecond
	maxNotFoundPolls    = 5
	defaultWidth        = 1024
	defaultHeight       = 1024
	minDimension        = 256
	maxDimensionLegacy  = 1440
	maxDimensionFlux2   = 2048
	dimensionStep       = 32
)

var (
	_ provider.AiEndpoint        = (*Endpoint)(nil)
	_ provider.ImageEditEndpoint = (*Endpoint)(nil)
)

// Endpoint implements provider.AiEndpoint and provider.ImageEditEndpoint for Black Forest Labs (FLUX) native image APIs.
type Endpoint struct {
	region       string
	baseURL      *url.URL
	apiKey       string
	client       *http.Client
	pollInterval atomic.Int64
}

type generateRequest struct {
	Prompt      string `json:"prompt"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	AspectRatio string `json:"aspect_ratio,omitempty"`
}

type editRequest struct {
	Prompt      string `json:"prompt"`
	InputImage  string `json:"input_image,omitempty"`
	Image       string `json:"image,omitempty"`
	Mask        string `json:"mask,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	AspectRatio string `json:"aspect_ratio,omitempty"`
}

type submitResponse struct {
	ID         string `json:"id"`
	PollingURL string `json:"polling_url"`
}

type pollResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Result *struct {
		Sample string `json:"sample"`
	} `json:"result,omitempty"`
}

// NewEndpoint creates a Black Forest Labs provider endpoint.
// It fails closed if apiKey is blank or baseURL is not a valid HTTP(S) URL.
func NewEndpoint(region, baseURL, apiKey string) (*Endpoint, error) {
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return nil, fmt.Errorf("bfl api key is required")
	}

	parsedBase, err := parseBaseURL(baseURL, defaultBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid bfl base URL: %w", err)
	}

	trimmedRegion := strings.TrimSpace(region)
	if trimmedRegion == "" {
		trimmedRegion = REGION
	}

	ep := &Endpoint{
		region:  trimmedRegion,
		baseURL: parsedBase,
		apiKey:  trimmedKey,
		client:  provider.NewHTTPClient(),
	}
	ep.pollInterval.Store(int64(defaultPollInterval))
	return ep, nil
}

// WithPollInterval overrides the interval between asynchronous result polls.
// Non-positive durations are ignored.
func (e *Endpoint) WithPollInterval(d time.Duration) *Endpoint {
	if d > 0 {
		e.pollInterval.Store(int64(d))
	}
	return e
}

func parseBaseURL(raw, fallback string) (*url.URL, error) {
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

func (e *Endpoint) buildURL(relPath string, query url.Values) string {
	u := *e.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + relPath
	u.RawPath = ""
	if len(query) > 0 {
		q := u.Query()
		for k, vals := range query {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func isUltraModel(model string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), "-ultra")
}

func isFlux2Model(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "flux-2")
}

func isFillModel(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.HasSuffix(lower, "-fill") || strings.Contains(lower, "-fill-")
}

func maxDimensionForModel(model string) int {
	if isFlux2Model(model) {
		return maxDimensionFlux2
	}
	return maxDimensionLegacy
}

func parseRawDimensions(size *string) (int, int, error) {
	if size == nil || strings.TrimSpace(*size) == "" {
		return defaultWidth, defaultHeight, nil
	}
	parts := strings.Split(strings.ToLower(strings.TrimSpace(*size)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid image size %q: expected WxH", *size)
	}
	w, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || w <= 0 {
		return 0, 0, fmt.Errorf("invalid image width in size %q", *size)
	}
	h, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || h <= 0 {
		return 0, 0, fmt.Errorf("invalid image height in size %q", *size)
	}
	return w, h, nil
}

func parseDimensions(size *string, maxDim int) (int, int, error) {
	w, h, err := parseRawDimensions(size)
	if err != nil {
		return 0, 0, err
	}
	return clampDimension(w, maxDim), clampDimension(h, maxDim), nil
}

func clampDimension(v, maxDim int) int {
	if v < minDimension {
		return minDimension
	}
	if v > maxDim {
		return maxDim
	}
	return ((v + dimensionStep/2) / dimensionStep) * dimensionStep
}

func deriveAspectRatio(size *string) (string, error) {
	w, h, err := parseRawDimensions(size)
	if err != nil {
		return "", err
	}
	const (
		maxRatio = 21.0 / 9.0
		minRatio = 9.0 / 21.0
	)
	ratio := float64(w) / float64(h)
	if ratio >= maxRatio {
		return "21:9", nil
	}
	if ratio <= minRatio {
		return "9:21", nil
	}
	g := gcd(w, h)
	return fmt.Sprintf("%d:%d", w/g, h/g), nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func isAllowedPollingURL(baseURL, pollURL *url.URL) bool {
	if baseURL == nil || pollURL == nil {
		return false
	}
	if pollURL.User != nil {
		return false
	}
	if provider.SameOrigin(baseURL, pollURL) {
		return true
	}
	if !isBFLHTTPSHost(baseURL) || !isBFLHTTPSHost(pollURL) {
		return false
	}
	return pollURL.EscapedPath() == "/v1/get_result"
}

func isBFLHTTPSHost(u *url.URL) bool {
	if u == nil || u.User != nil {
		return false
	}
	if strings.ToLower(strings.TrimSpace(u.Scheme)) != "https" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || net.ParseIP(host) != nil {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	return host == "bfl.ai" || strings.HasSuffix(host, ".bfl.ai")
}

func resolveResponseFormat(format *string) (string, error) {
	if format == nil || strings.TrimSpace(*format) == "" {
		return "url", nil
	}
	normalized := strings.ToLower(strings.TrimSpace(*format))
	switch normalized {
	case "url", "b64_json":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported response_format %q for bfl", normalized)
	}
}

// GenerateImage submits a FLUX generation task and polls until Ready or terminal error.
func (e *Endpoint) GenerateImage(ctx context.Context, request *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("image generation request is required")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, fmt.Errorf("image generation prompt is required")
	}

	model := defaultImageModel
	if request.Model != nil && strings.TrimSpace(*request.Model) != "" {
		model = strings.TrimSpace(*request.Model)
	}
	if err := provider.ValidatePathSegmentID(model, "model"); err != nil {
		return nil, err
	}

	responseFormat, err := resolveResponseFormat(request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	payload := generateRequest{
		Prompt: request.Prompt,
	}
	if isUltraModel(model) {
		aspectRatio, err := deriveAspectRatio(request.Size)
		if err != nil {
			return nil, err
		}
		payload.AspectRatio = aspectRatio
	} else {
		width, height, err := parseDimensions(request.Size, maxDimensionForModel(model))
		if err != nil {
			return nil, err
		}
		payload.Width = width
		payload.Height = height
	}

	pollURL, err := e.submitTask(ctx, model, payload)
	if err != nil {
		return nil, err
	}
	return e.pollUntilReady(ctx, pollURL, responseFormat)
}

// EditImage implements provider.ImageEditEndpoint for Black Forest Labs FLUX editing models
// (FLUX.2, FLUX Kontext, and FLUX Pro Fill) using the same validated async polling flow.
func (e *Endpoint) EditImage(ctx context.Context, request *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("image edit request is required")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, fmt.Errorf("image edit prompt is required")
	}
	if len(request.ImageData) == 0 {
		return nil, fmt.Errorf("image edit input image is required")
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		if len(request.MaskData) > 0 {
			model = defaultFillModel
		} else {
			model = defaultEditModel
		}
	}
	if err := provider.ValidatePathSegmentID(model, "model"); err != nil {
		return nil, err
	}

	responseFormat, err := resolveResponseFormat(request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	imageB64 := base64.StdEncoding.EncodeToString(request.ImageData)
	payload := editRequest{
		Prompt: request.Prompt,
	}
	switch {
	case isFillModel(model):
		payload.Image = imageB64
		if len(request.MaskData) > 0 {
			payload.Mask = base64.StdEncoding.EncodeToString(request.MaskData)
		}
	case isFlux2Model(model):
		payload.InputImage = imageB64
		if request.Size != nil && strings.TrimSpace(*request.Size) != "" {
			width, height, err := parseDimensions(request.Size, maxDimensionForModel(model))
			if err != nil {
				return nil, err
			}
			payload.Width = width
			payload.Height = height
		}
	default:
		payload.InputImage = imageB64
		if request.Size != nil && strings.TrimSpace(*request.Size) != "" {
			aspectRatio, err := deriveAspectRatio(request.Size)
			if err != nil {
				return nil, err
			}
			payload.AspectRatio = aspectRatio
		}
	}

	pollURL, err := e.submitTask(ctx, model, payload)
	if err != nil {
		return nil, err
	}
	return e.pollUntilReady(ctx, pollURL, responseFormat)
}

func (e *Endpoint) pollUntilReady(ctx context.Context, pollURL, responseFormat string) (*openai.ImageGenerationResponse, error) {
	interval := time.Duration(e.pollInterval.Load())
	notFoundCount := 0
	for {
		result, err := e.pollOnce(ctx, pollURL)
		if err != nil {
			return nil, err
		}

		switch result.Status {
		case "Ready":
			return e.buildImageResponse(ctx, result, responseFormat)
		case "Pending", "Queued", "Processing", "Generating", "Task in queue":
			notFoundCount = 0
			if err := sleepWithContext(ctx, interval); err != nil {
				return nil, err
			}
		case "Task not found":
			notFoundCount++
			if notFoundCount >= maxNotFoundPolls {
				return nil, fmt.Errorf("bfl image generation failed: %s", result.Status)
			}
			if err := sleepWithContext(ctx, interval); err != nil {
				return nil, err
			}
		case "Error", "Failed", "Content Moderated", "Request Moderated":
			return nil, fmt.Errorf("bfl image generation failed: %s", result.Status)
		default:
			return nil, fmt.Errorf("bfl image generation returned unexpected status %q", result.Status)
		}
	}
}

func (e *Endpoint) submitTask(ctx context.Context, model string, payload any) (string, error) {
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal image request: %w", err)
	}

	targetURL := e.buildURL("/"+model, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
	if err != nil {
		return "", fmt.Errorf("failed to create image request: %w", err)
	}
	req.Header.Set("x-key", e.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction and model is validated with provider.ValidatePathSegmentID.
	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to submit image task: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return "", err
	}

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read image submission response: %w", err)
	}

	var submitted submitResponse
	if err := json.Unmarshal(body, &submitted); err != nil {
		return "", fmt.Errorf("failed to decode image submission response: %w", err)
	}

	if rawPoll := strings.TrimSpace(submitted.PollingURL); rawPoll != "" {
		parsedPoll, err := url.Parse(rawPoll)
		if err != nil {
			return "", fmt.Errorf("invalid polling_url: %w", err)
		}
		if !isAllowedPollingURL(e.baseURL, parsedPoll) {
			return "", fmt.Errorf("polling_url origin mismatch rejected")
		}
		return parsedPoll.String(), nil
	}

	taskID := strings.TrimSpace(submitted.ID)
	if taskID == "" {
		return "", fmt.Errorf("bfl submission response missing id and polling_url")
	}

	query := url.Values{}
	query.Set("id", taskID)
	return e.buildURL("/get_result", query), nil
}

func (e *Endpoint) pollOnce(ctx context.Context, pollURL string) (*pollResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create poll request: %w", err)
	}
	req.Header.Set("x-key", e.apiKey)
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- pollURL is either derived from validated baseURL or verified against baseURL with isAllowedPollingURL.
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to poll image task: %w", err)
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
		return nil, fmt.Errorf("failed to read poll response: %w", err)
	}

	var polled pollResponse
	if err := json.Unmarshal(body, &polled); err != nil {
		return nil, fmt.Errorf("failed to decode poll response: %w", err)
	}
	return &polled, nil
}

func (e *Endpoint) buildImageResponse(ctx context.Context, result *pollResponse, responseFormat string) (*openai.ImageGenerationResponse, error) {
	if result.Result == nil || strings.TrimSpace(result.Result.Sample) == "" {
		return nil, fmt.Errorf("bfl ready response missing sample URL")
	}
	sampleURL := strings.TrimSpace(result.Result.Sample)

	if responseFormat == "b64_json" {
		rawImage, err := e.downloadImage(ctx, sampleURL)
		if err != nil {
			return nil, err
		}
		encoded := base64.StdEncoding.EncodeToString(rawImage)
		return &openai.ImageGenerationResponse{
			Created: time.Now().Unix(),
			Data: []openai.ImageData{
				{B64JSON: &encoded},
			},
		}, nil
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data: []openai.ImageData{
			{URL: &sampleURL},
		},
	}, nil
}

func (e *Endpoint) downloadImage(ctx context.Context, sampleURL string) ([]byte, error) {
	parsed, err := url.Parse(sampleURL)
	if err != nil {
		return nil, fmt.Errorf("invalid image sample URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Hostname() == "" {
		return nil, fmt.Errorf("invalid image sample URL scheme or host")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create image download request: %w", err)
	}
	// Do not attach x-key when downloading sample assets.

	// #nosec G704 -- sampleURL comes from authenticated BFL result payload, scheme/host are validated, credentials are not attached, and cross-origin redirects are rejected.
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download generated image: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}

	data, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read downloaded image: %w", err)
	}
	return data, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Ping verifies upstream BFL connectivity and authentication via GET /credits.
// Only 2xx responses are treated as healthy; 401/403/404/429/5xx fail closed.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	targetURL := e.buildURL("/credits", nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create ping request: %w", err)
	}
	req.Header.Set("x-key", e.apiKey)
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.client.Do(req)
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

// Provider returns "bfl".
func (e *Endpoint) Provider() string {
	return "bfl"
}

// Region returns the configured endpoint region.
func (e *Endpoint) Region() string {
	return e.region
}

// Shutdown releases idle HTTP connections.
func (e *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(e.client)
	return nil
}

func (e *Endpoint) GenerateChatCompletion(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return nil, fmt.Errorf("chat completion is not supported by bfl provider")
}

func (e *Endpoint) GenerateChatCompletionStream(ctx context.Context, request *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	respCh := make(chan *openai.ChatCompletionStreamResponse)
	errCh := make(chan error, 1)
	errCh <- fmt.Errorf("chat completion streaming is not supported by bfl provider")
	close(respCh)
	close(errCh)
	return respCh, errCh
}

func (e *Endpoint) GenerateEmbedding(ctx context.Context, request *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("embeddings are not supported by bfl provider")
}

func (e *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription is not supported by bfl provider")
}

func (e *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation is not supported by bfl provider")
}

func (e *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation is not supported by bfl provider")
}

func (e *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation is not supported by bfl provider")
}

func (e *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by bfl provider")
}

func (e *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by bfl provider")
}

func (e *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by bfl provider")
}

func (e *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by bfl provider")
}
