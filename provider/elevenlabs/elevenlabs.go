package elevenlabs

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	// REGION is the default region identifier for ElevenLabs endpoints.
	REGION = "elevenlabs"

	defaultBaseURL      = "https://api.elevenlabs.io/v1"
	defaultTTSModel     = "eleven_multilingual_v2"
	defaultFastTTSModel = "eleven_flash_v2_5"
	defaultSTTModel     = "scribe_v2"
	defaultVoiceID      = "21m00Tcm4TlvDq8ikWAM"

	minSpeechSpeed float32 = 0.7
	maxSpeechSpeed float32 = 1.2
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

// Endpoint implements provider.AiEndpoint for the native ElevenLabs TTS and STT APIs.
type Endpoint struct {
	region  string
	baseURL *url.URL
	apiKey  string
	client  *http.Client
}

type ttsRequest struct {
	Text          string         `json:"text"`
	ModelID       string         `json:"model_id"`
	VoiceSettings *voiceSettings `json:"voice_settings,omitempty"`
}

type voiceSettings struct {
	Speed *float32 `json:"speed,omitempty"`
}

// NewEndpoint creates an ElevenLabs provider endpoint.
// It fails closed if apiKey is blank or baseURL is not a valid HTTP(S) URL.
func NewEndpoint(region, baseURL, apiKey string) (*Endpoint, error) {
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return nil, fmt.Errorf("elevenlabs api key is required")
	}

	parsedBase, err := parseBaseURL(baseURL, defaultBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid elevenlabs base URL: %w", err)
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

func resolveVoiceID(voice string) (string, error) {
	trimmed := strings.TrimSpace(voice)
	if trimmed == "" {
		return defaultVoiceID, nil
	}
	switch strings.ToLower(trimmed) {
	case "rachel", "alloy":
		return "21m00Tcm4TlvDq8ikWAM", nil
	case "adam", "onyx":
		return "pNInz6obpgDQGcFmaJgB", nil
	case "aria", "nova":
		return "9BWtsMINqrJLrRacOk9x", nil
	case "domi", "shimmer":
		return "AZnzlk1XvdvUeBnXmlld", nil
	case "bella", "fable", "sarah":
		return "EXAVITQu4vr4xnSDxMaL", nil
	case "antoni", "echo":
		return "ErXwobaYiN019PkySvjV", nil
	case "josh":
		return "TxGEqnHWrfWFTfGW9XjX", nil
	}
	if err := provider.ValidatePathSegmentID(trimmed, "voice_id"); err != nil {
		return "", err
	}
	return trimmed, nil
}

func resolveTTSModel(model string) string {
	trimmed := strings.TrimSpace(model)
	switch strings.ToLower(trimmed) {
	case "", "tts-1-hd":
		return defaultTTSModel
	case "tts-1":
		return defaultFastTTSModel
	default:
		return trimmed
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

func resolveOutputFormat(format *string) (outputFormat string, accept string, err error) {
	if format == nil || strings.TrimSpace(*format) == "" {
		return "mp3_44100_128", "audio/mpeg", nil
	}
	normalized := strings.ToLower(strings.TrimSpace(*format))
	switch normalized {
	case "mp3":
		return "mp3_44100_128", "audio/mpeg", nil
	case "pcm":
		return "pcm_24000", "audio/pcm", nil
	case "opus":
		return "opus_48000_128", "audio/opus", nil
	case "wav":
		return "wav_24000", "audio/wav", nil
	case "flac", "aac":
		return "", "", &provider.HTTPStatusError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_request_error",
			Message:    fmt.Sprintf("unsupported response_format %q for elevenlabs: codec not natively supported", normalized),
		}
	default:
		if strings.Contains(normalized, "_") {
			return normalized, "application/octet-stream", nil
		}
		return "", "", &provider.HTTPStatusError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_request_error",
			Message:    fmt.Sprintf("unsupported response_format %q for elevenlabs", normalized),
		}
	}
}

// GenerateSpeech synthesizes speech via POST /text-to-speech/{voice_id}.
func (e *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("text-to-speech request is required")
	}
	if strings.TrimSpace(request.Input) == "" {
		return nil, fmt.Errorf("text-to-speech input is required")
	}

	voiceID, err := resolveVoiceID(request.Voice)
	if err != nil {
		return nil, err
	}

	outputFormat, acceptHeader, err := resolveOutputFormat(request.ResponseFormat)
	if err != nil {
		return nil, err
	}

	payload := ttsRequest{
		Text:    request.Input,
		ModelID: resolveTTSModel(request.Model),
	}
	if request.Speed != nil {
		speed := *request.Speed
		speedVal := float64(speed)
		if math.IsNaN(speedVal) || math.IsInf(speedVal, 0) || speed < minSpeechSpeed || speed > maxSpeechSpeed {
			return nil, &provider.HTTPStatusError{
				StatusCode: http.StatusBadRequest,
				Code:       "invalid_request_error",
				Message:    fmt.Sprintf("speech speed must be between %.1f and %.1f for elevenlabs", minSpeechSpeed, maxSpeechSpeed),
			}
		}
		payload.VoiceSettings = &voiceSettings{Speed: request.Speed}
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal speech request: %w", err)
	}

	query := url.Values{}
	query.Set("output_format", outputFormat)
	targetURL := e.buildURL("/text-to-speech/"+voiceID, query)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create speech request: %w", err)
	}
	req.Header.Set("xi-api-key", e.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", acceptHeader)

	// #nosec G704 -- Base URL is validated at endpoint construction and voiceID is validated with provider.ValidatePathSegmentID.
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

// TranscribeAudio transcribes audio via multipart POST /speech-to-text.
func (e *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio transcription request is required")
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	modelID := resolveSTTModel(request.Model)
	if err := writer.WriteField("model_id", modelID); err != nil {
		return nil, fmt.Errorf("failed to write model_id field: %w", err)
	}
	if request.Language != nil && strings.TrimSpace(*request.Language) != "" {
		if err := writer.WriteField("language_code", strings.TrimSpace(*request.Language)); err != nil {
			return nil, fmt.Errorf("failed to write language_code field: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to finalize transcription request: %w", err)
	}

	targetURL := e.buildURL("/speech-to-text", nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("failed to create transcription request: %w", err)
	}
	req.Header.Set("xi-api-key", e.apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())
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

	var parsed openai.AudioTranscriptionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode transcription response: %w", err)
	}
	return &parsed, nil
}

// Ping verifies upstream ElevenLabs connectivity via GET /models.
// A 403 Forbidden response indicates a valid key scoped without models_read permission and
// is treated as reachable; 401 Unauthorized, 429, and 5xx fail closed.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	targetURL := e.buildURL("/models", nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create ping request: %w", err)
	}
	req.Header.Set("xi-api-key", e.apiKey)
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

// Provider returns "elevenlabs".
func (e *Endpoint) Provider() string {
	return "elevenlabs"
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
	return nil, fmt.Errorf("chat completion is not supported by elevenlabs provider")
}

func (e *Endpoint) GenerateChatCompletionStream(ctx context.Context, request *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	respCh := make(chan *openai.ChatCompletionStreamResponse)
	errCh := make(chan error, 1)
	errCh <- fmt.Errorf("chat completion streaming is not supported by elevenlabs provider")
	close(respCh)
	close(errCh)
	return respCh, errCh
}

func (e *Endpoint) GenerateEmbedding(ctx context.Context, request *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("embeddings are not supported by elevenlabs provider")
}

func (e *Endpoint) GenerateImage(ctx context.Context, request *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation is not supported by elevenlabs provider")
}

func (e *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation is not supported by elevenlabs provider")
}

func (e *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation is not supported by elevenlabs provider")
}

func (e *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by elevenlabs provider")
}

func (e *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by elevenlabs provider")
}

func (e *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by elevenlabs provider")
}

func (e *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning is not supported by elevenlabs provider")
}
