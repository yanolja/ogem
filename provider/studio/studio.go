package studio

import (
	"context"
	"net/http"
	"time"

	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/internal/gemini"
)

// REGION is the unique identifier for the Gemini Studio provider.
const REGION = "studio"

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

// Endpoint implements provider.AiEndpoint against the Google Gemini API (AI Studio).
type Endpoint struct {
	apiKey       string
	httpClient   *http.Client
	streamClient *http.Client
	core         *gemini.Endpoint
}

func newCore(client *genai.Client, models gemini.Models) *gemini.Endpoint {
	return gemini.New(gemini.Config{
		ProviderName: "studio",
		DisplayName:  "Studio",
		Region:       REGION,
		Client:       client,
		Models:       models,
	})
}

func (ep *Endpoint) geminiCore() *gemini.Endpoint {
	if ep != nil && ep.core != nil {
		return ep.core
	}
	return newCore(nil, nil)
}

func (ep *Endpoint) ensureCore() *gemini.Endpoint {
	if ep.core == nil {
		ep.core = newCore(nil, nil)
	}
	return ep.core
}

func NewEndpoint(apiKey string) (*Endpoint, error) {
	ctx := context.Background()
	httpClient := provider.NewHTTPClient()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     apiKey,
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: httpClient,
	})
	if err != nil {
		provider.CloseIdleConnectionsIfDedicated(httpClient)
		return nil, err
	}
	return &Endpoint{
		apiKey:     apiKey,
		httpClient: httpClient,
		core:       newCore(client, client.Models),
	}, nil
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients
// and rebuilds the corresponding Gemini SDK clients to route through them.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (ep *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if ep == nil {
		return
	}
	if client != nil && ep.httpClient != client {
		provider.CloseIdleConnectionsIfDedicated(ep.httpClient)
		ep.httpClient = client
		if ep.apiKey != "" {
			rebuilt, err := genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:     ep.apiKey,
				Backend:    genai.BackendGeminiAPI,
				HTTPClient: client,
			})
			if err == nil {
				ep.ensureCore().SetClient(rebuilt)
			}
		}
	}
	if streamClient != nil && ep.streamClient != streamClient {
		provider.CloseIdleConnectionsIfDedicated(ep.streamClient)
		ep.streamClient = streamClient
		if ep.apiKey != "" {
			rebuilt, err := genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:     ep.apiKey,
				Backend:    genai.BackendGeminiAPI,
				HTTPClient: streamClient,
			})
			if err == nil {
				ep.ensureCore().SetStreamClient(rebuilt)
			}
		}
	}
}

func (ep *Endpoint) SetImageDownloader(downloader *image.Downloader) {
	ep.ensureCore().SetImageDownloader(downloader)
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return ep.geminiCore().GenerateChatCompletion(ctx, openaiRequest)
}

func (ep *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return ep.geminiCore().GenerateChatCompletionStream(ctx, openaiRequest)
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return ep.geminiCore().GenerateEmbedding(ctx, embeddingRequest)
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return ep.geminiCore().GenerateImage(ctx, imageRequest)
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return ep.geminiCore().TranscribeAudio(ctx, request)
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return ep.geminiCore().TranslateAudio(ctx, request)
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return ep.geminiCore().GenerateSpeech(ctx, request)
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return ep.geminiCore().ModerateContent(ctx, request)
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return ep.geminiCore().CreateFineTuningJob(ctx, request)
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return ep.geminiCore().GetFineTuningJob(ctx, jobID)
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return ep.geminiCore().ListFineTuningJobs(ctx, after, limit)
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return ep.geminiCore().CancelFineTuningJob(ctx, jobID)
}

func (ep *Endpoint) Provider() string {
	return "studio"
}

func (ep *Endpoint) Region() string {
	return REGION
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	return ep.geminiCore().Ping(ctx)
}

func (ep *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(ep.httpClient)
	provider.CloseIdleConnectionsIfDedicated(ep.streamClient)
	return nil
}
