package vertex

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/internal/gemini"
)

var (
	_ provider.AiEndpoint                 = (*Endpoint)(nil)
	_ provider.RawAnthropicStreamEndpoint = (*Endpoint)(nil)
	_ gemini.ClaudeDelegate               = (*claude.Endpoint)(nil)

	// Shared Gemini helpers referenced by batch.go in this package.
	isSystemRole             = gemini.IsSystemRole
	isToolResponseRole       = gemini.IsToolResponseRole
	inferMimeTypeFromURI     = gemini.InferMimeTypeFromURI
	isDataURI                = gemini.IsDataURI
	isGeminiFileURI          = gemini.IsGeminiFileURI
	parseInlineDataURI       = gemini.ParseInlineDataURI
	parseToolResponsePayload = gemini.ParseToolResponsePayload
	parseGeminiThinkingLevel = gemini.ParseGeminiThinkingLevel
	usesGeminiThinkingLevel  = gemini.UsesGeminiThinkingLevel
)

// Endpoint implements provider.AiEndpoint for Google Vertex AI, executing
// Gemini and Imagen models via the shared GenAI core and delegating Claude-on-Vertex
// models to provider/claude's Vertex backend.
type Endpoint struct {
	projectID  string
	region     string
	httpClient *http.Client
	core       *gemini.Endpoint
}

func isVertexClaudeModel(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	name = strings.TrimPrefix(name, "publishers/anthropic/models/")
	name = strings.TrimPrefix(name, "anthropic/")
	return strings.HasPrefix(name, "claude-") || strings.HasPrefix(name, "claude_") || name == "claude"
}

func newCore(region string, client *genai.Client, models gemini.Models, claudeDelegate gemini.ClaudeDelegate) *gemini.Endpoint {
	return gemini.New(gemini.Config{
		ProviderName:   "vertex",
		DisplayName:    "Vertex AI",
		Region:         region,
		Client:         client,
		Models:         models,
		ClaudeDelegate: claudeDelegate,
		IsClaudeModel:  isVertexClaudeModel,
	})
}

func (ep *Endpoint) geminiCore() *gemini.Endpoint {
	if ep != nil && ep.core != nil {
		return ep.core
	}
	region := ""
	if ep != nil {
		region = ep.region
	}
	return newCore(region, nil, nil, nil)
}

func (ep *Endpoint) ensureCore() *gemini.Endpoint {
	if ep.core == nil {
		ep.core = newCore(ep.region, nil, nil, nil)
	}
	return ep.core
}

func NewEndpoint(projectId string, region string) (*Endpoint, error) {
	trimmedProject := strings.TrimSpace(projectId)
	if trimmedProject == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	normRegion := provider.NormalizeVertexRegion(region)
	if normRegion == "" {
		return nil, fmt.Errorf("vertex region is required")
	}

	ctx := context.Background()
	creds, err := provider.SharedGoogleCredentials(ctx)
	if err != nil {
		return nil, err
	}
	return NewEndpointWithCredentials(trimmedProject, normRegion, creds, nil)
}

// NewEndpointWithCredentials constructs a Google Vertex AI endpoint backed by creds and
// an optional custom HTTP client. When httpClient is nil, both the Gemini GenAI client and
// the delegated Claude-on-Vertex backend share the process-wide cached OAuth2 transport and
// provider.SharedDefaultTransport().
func NewEndpointWithCredentials(projectId string, region string, creds *google.Credentials, httpClient *http.Client) (*Endpoint, error) {
	trimmedProject := strings.TrimSpace(projectId)
	if trimmedProject == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	normRegion := provider.NormalizeVertexRegion(region)
	if normRegion == "" {
		return nil, fmt.Errorf("vertex region is required")
	}
	if creds == nil || creds.TokenSource == nil {
		return nil, fmt.Errorf("vertex google credentials are required")
	}

	ctx := context.Background()
	authedClient := provider.WrapHTTPClientWithGoogleCredentials(httpClient, creds)
	cc := &genai.ClientConfig{
		Project:    trimmedProject,
		Location:   normRegion,
		Backend:    genai.BackendVertexAI,
		HTTPClient: authedClient,
	}
	client, err := genai.NewClient(ctx, cc)
	if err != nil {
		return nil, err
	}
	claudeEp, err := claude.NewVertexEndpointWithCredentials(trimmedProject, normRegion, creds)
	if err != nil {
		return nil, err
	}
	if httpClient != nil {
		claudeEp.SetHTTPClients(httpClient, httpClient)
	}
	return &Endpoint{
		projectID:  trimmedProject,
		region:     normRegion,
		httpClient: authedClient,
		core:       newCore(normRegion, client, client.Models, claudeEp),
	}, nil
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

// GenerateRawAnthropicStream implements provider.RawAnthropicStreamEndpoint by delegating
// Claude-on-Vertex requests to the underlying Claude backend and returning
// provider.ErrRawStreamUnsupported for non-Claude (Gemini) models.
func (ep *Endpoint) GenerateRawAnthropicStream(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	onEvent func(eventType, data []byte) error,
) (provider.RawAnthropicStreamSummary, error) {
	return ep.geminiCore().GenerateRawAnthropicStream(ctx, openaiRequest, onEvent)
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
	return "vertex"
}

func (ep *Endpoint) Region() string {
	return ep.region
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	return ep.geminiCore().Ping(ctx)
}

func (ep *Endpoint) Shutdown() error {
	if ep != nil {
		provider.CloseIdleConnectionsIfDedicated(ep.httpClient)
	}
	return ep.geminiCore().Shutdown()
}
