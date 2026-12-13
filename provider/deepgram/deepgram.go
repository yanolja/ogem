package deepgram

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	// REGION is the default region identifier for Deepgram endpoints.
	REGION = "deepgram"

	defaultBaseURL  = "https://api.deepgram.com/v1"
	defaultSTTModel = "nova-3"
	defaultTTSModel = "aura-2-thalia-en"

	maxKeytermCount      = 50
	maxKeytermLength     = 100
	maxKeytermTotalChars = 500
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

// Endpoint implements provider.AiEndpoint for the native Deepgram STT (Nova-3) and TTS (Aura-2) APIs.
type Endpoint struct {
	region  string
	baseURL *url.URL
	apiKey  string
	client  *http.Client
}

type listenResponse struct {
	Results struct {
		Channels []struct {
			Alternatives []struct {
				Transcript string `json:"transcript"`
			} `json:"alternatives"`
		} `json:"channels"`
	} `json:"results"`
}

type speakRequest struct {
	Text string `json:"text"`
}

// NewEndpoint creates a Deepgram provider endpoint.
// It fails closed if apiKey is blank or baseURL is not a valid HTTP(S) URL.
func NewEndpoint(region, baseURL, apiKey string) (*Endpoint, error) {
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return nil, fmt.Errorf("deepgram api key is required")
	}

	parsedBase, err := parseBaseURL(baseURL, defaultBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid deepgram base URL: %w", err)
	}

	trimmedRegion := strings.TrimSpace(region)
	if trimmedRegion == "" {
		trimmedRegion = REGION
	}

	return &Endpoint{
		region:  trimmedRegion,
		baseURL: parsedBase,
		apiKey:  trimmedKey,
		client:  provider.NewHTTPClient(),
	}, nil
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

func inferAudioContentType(explicitContentType, filename, fallbackFile string) string {
	if ct := strings.TrimSpace(explicitContentType); ct != "" {
		return ct
	}
	name := strings.TrimSpace(filename)
	if name == "" {
		name = strings.TrimSpace(fallbackFile)
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".wav":
		return "audio/wav"
	case ".mp3":
		return "audio/mpeg"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	case ".webm":
		return "audio/webm"
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	default:
		return "application/octet-stream"
	}
}

func resolveTTSModel(model, voice string) string {
	trimmedVoice := strings.TrimSpace(voice)
	if strings.HasPrefix(strings.ToLower(trimmedVoice), "aura-") {
		return trimmedVoice
	}
	trimmedModel := strings.TrimSpace(model)
	if strings.HasPrefix(strings.ToLower(trimmedModel), "aura-") {
		return trimmedModel
	}
	switch strings.ToLower(trimmedVoice) {
	case "thalia", "alloy":
		return "aura-2-thalia-en"
	case "asteria", "nova":
		return "aura-2-asteria-en"
	case "orion", "onyx":
		return "aura-2-orion-en"
	case "arcas", "echo":
		return "aura-2-arcas-en"
	case "luna", "shimmer":
		return "aura-2-luna-en"
	case "zeus", "fable":
		return "aura-2-zeus-en"
	}
	if trimmedModel != "" && !strings.EqualFold(trimmedModel, "tts-1") && !strings.EqualFold(trimmedModel, "tts-1-hd") {
		return trimmedModel
	}
	return defaultTTSModel
}

func resolveSpeakFormat(format *string) (encoding, container, accept string, err error) {
	if format == nil || strings.TrimSpace(*format) == "" {
		return "mp3", "", "audio/mpeg", nil
	}
	switch strings.ToLower(strings.TrimSpace(*format)) {
	case "mp3":
		return "mp3", "", "audio/mpeg", nil
	case "wav":
		return "linear16", "wav", "audio/wav", nil
	case "opus":
		return "opus", "ogg", "audio/ogg", nil
	case "flac":
		return "flac", "", "audio/flac", nil
	case "pcm":
		return "linear16", "none", "audio/pcm", nil
	case "aac":
		return "aac", "", "audio/aac", nil
	default:
		return "", "", "", fmt.Errorf("unsupported response_format %q for deepgram", strings.TrimSpace(*format))
	}
}

func resolveSTTModel(model string) string {
	trimmed := strings.TrimSpace(model)
	switch strings.ToLower(trimmed) {
	case "", "whisper-1", "gpt-4o-transcribe", "gpt-4o-mini-transcribe":
		return defaultSTTModel
	default:
		return trimmed
	}
}

func extractKeyterms(prompt string) []string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ','
		}
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, prompt)

	parts := strings.Split(cleaned, ",")
	terms := make([]string, 0, len(parts))
	totalChars := 0
	for _, raw := range parts {
		term := strings.Join(strings.Fields(raw), " ")
		if term == "" {
			continue
		}
		runes := []rune(term)
		if len(runes) > maxKeytermLength {
			term = string(runes[:maxKeytermLength])
			runes = runes[:maxKeytermLength]
		}
		if len(terms) >= maxKeytermCount || totalChars+len(runes) > maxKeytermTotalChars {
			break
		}
		terms = append(terms, term)
		totalChars += len(runes)
	}
	return terms
}

// TranscribeAudio sends raw audio bytes to POST /listen and extracts the top transcript.
func (e *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio transcription request is required")
	}
	if len(request.AudioData) == 0 {
		return nil, fmt.Errorf("audio data is required")
	}

	responseFormat := ""
	if request.ResponseFormat != nil && strings.TrimSpace(*request.ResponseFormat) != "" {
		responseFormat = strings.ToLower(strings.TrimSpace(*request.ResponseFormat))
		switch responseFormat {
		case "json", "text", "verbose_json":
			// Supported via Deepgram JSON transcript extraction.
		default:
			return nil, &provider.HTTPStatusError{
				StatusCode: http.StatusBadRequest,
				Code:       "invalid_request_error",
				Message:    fmt.Sprintf("unsupported transcription response_format %q for deepgram", strings.TrimSpace(*request.ResponseFormat)),
			}
		}
	}

	model := resolveSTTModel(request.Model)

	query := url.Values{}
	query.Set("model", model)
	query.Set("smart_format", "true")
	if request.Language != nil && strings.TrimSpace(*request.Language) != "" {
		query.Set("language", strings.TrimSpace(*request.Language))
	}
	if request.Prompt != nil && strings.HasPrefix(strings.ToLower(model), "nova-3") {
		for _, term := range extractKeyterms(*request.Prompt) {
			query.Add("keyterm", term)
		}
	}

	targetURL := e.buildURL("/listen", query)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(request.AudioData))
	if err != nil {
		return nil, fmt.Errorf("failed to create transcription request: %w", err)
	}
	req.Header.Set("Authorization", "Token "+e.apiKey)
	req.Header.Set("Content-Type", inferAudioContentType(request.ContentType, request.Filename, request.File))
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send transcription request: %w", err)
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
		return nil, fmt.Errorf("failed to read transcription response: %w", err)
	}

	var parsed listenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode transcription response: %w", err)
	}

	transcript := ""
	if len(parsed.Results.Channels) > 0 && len(parsed.Results.Channels[0].Alternatives) > 0 {
		transcript = parsed.Results.Channels[0].Alternatives[0].Transcript
	}
	if responseFormat == "text" {
		transcript = strings.TrimSpace(transcript)
	}
	return &openai.AudioTranscriptionResponse{Text: transcript}, nil
}

// GenerateSpeech synthesizes speech via POST /speak and returns raw audio bytes.
func (e *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("text-to-speech request is required")
	}
	if strings.TrimSpace(request.Input) == "" {
		return nil, fmt.Errorf("text-to-speech input is required")
	}

	encoding, container, accept, err := resolveSpeakFormat(request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	query := url.Values{}
	query.Set("model", resolveTTSModel(request.Model, request.Voice))
	query.Set("encoding", encoding)
	if container != "" {
		query.Set("container", container)
	}

	jsonData, err := json.Marshal(speakRequest{Text: request.Input})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal speech request: %w", err)
	}

	targetURL := e.buildURL("/speak", query)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create speech request: %w", err)
	}
	req.Header.Set("Authorization", "Token "+e.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)

	// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host).
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send speech request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}

	audioBytes, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read speech response: %w", err)
	}

	return &openai.TextToSpeechResponse{
		Data: audioBytes,
	}, nil
}

// Ping checks upstream Deepgram connectivity via GET /projects.
// A 403 Forbidden response indicates a valid key with usage:write-only scope (not 401 Unauthorized)
// and is treated as reachable; 401, 429, and 5xx fail closed.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	targetURL := e.buildURL("/projects", nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create ping request: %w", err)
	}
	req.Header.Set("Authorization", "Token "+e.apiKey)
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

	if resp.StatusCode == http.StatusForbidden {
		return time.Since(start), nil
	}
	if err := provider.CheckHTTPStatus(resp); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// Provider returns "deepgram".
func (e *Endpoint) Provider() string {
	return "deepgram"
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
	return nil, fmt.Errorf("chat completion is not supported by deepgram provider")
}

func (e *Endpoint) GenerateChatCompletionStream(ctx context.Context, request *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	respCh := make(chan *openai.ChatCompletionStreamResponse)
	errCh := make(chan error, 1)
	errCh <- fmt.Errorf("chat completion streaming is not supported by deepgram provider")
	close(respCh)
	close(errCh)
	return respCh, errCh
}

func (e *Endpoint) GenerateEmbedding(ctx context.Context, request *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("embeddings are not supported by deepgram provider")
}

func (e *Endpoint) GenerateImage(ctx context.Context, request *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation is not supported by deepgram provider")
}

func (e *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation is not supported by deepgram provider")
}

func (e *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation is not supported by deepgram provider")
}

func (e *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by deepgram provider")
}

func (e *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by deepgram provider")
}

func (e *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by deepgram provider")
}

func (e *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by deepgram provider")
}
