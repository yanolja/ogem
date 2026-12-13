// Package vclaude provides a Google Vertex AI endpoint for Anthropic Claude models.
//
// Deprecated: Use provider/vertex ("vertex"), which natively routes claude-* models on Vertex AI.
package vclaude

import (
	"context"
	"time"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
)

var (
	_ provider.AiEndpoint                 = (*Endpoint)(nil)
	_ provider.RawAnthropicStreamEndpoint = (*Endpoint)(nil)
)

// Endpoint is a backwards-compatible wrapper around provider/claude's Vertex AI
// backend. New code should use provider/vertex instead.
//
// Deprecated: Use provider/vertex.Endpoint instead.
type Endpoint struct {
	inner *claude.Endpoint
}

// NewEndpoint constructs a Google Vertex AI Claude endpoint for projectId and region.
//
// Deprecated: Use provider/vertex.NewEndpoint or provider/claude.NewVertexEndpoint instead.
func NewEndpoint(projectId string, region string) (*Endpoint, error) {
	inner, err := claude.NewVertexEndpoint(projectId, region)
	if err != nil {
		return nil, err
	}
	return &Endpoint{inner: inner}, nil
}

func (ep *Endpoint) delegate() *claude.Endpoint {
	if ep != nil && ep.inner != nil {
		return ep.inner
	}
	return claude.NewVertexEndpointWithClient("", nil, nil, nil, nil)
}

func (ep *Endpoint) SetImageDownloader(downloader *image.Downloader) {
	if ep == nil {
		return
	}
	if ep.inner == nil {
		ep.inner = claude.NewVertexEndpointWithClient("", nil, nil, nil, nil)
	}
	ep.inner.SetImageDownloader(downloader)
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return ep.delegate().GenerateChatCompletion(ctx, openaiRequest)
}

func (ep *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return ep.delegate().GenerateChatCompletionStream(ctx, openaiRequest)
}

func (ep *Endpoint) GenerateRawAnthropicStream(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	onEvent func(eventType, data []byte) error,
) (provider.RawAnthropicStreamSummary, error) {
	return ep.delegate().GenerateRawAnthropicStream(ctx, openaiRequest, onEvent)
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return ep.delegate().GenerateEmbedding(ctx, embeddingRequest)
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return ep.delegate().GenerateImage(ctx, imageRequest)
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return ep.delegate().TranscribeAudio(ctx, request)
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return ep.delegate().TranslateAudio(ctx, request)
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return ep.delegate().GenerateSpeech(ctx, request)
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return ep.delegate().ModerateContent(ctx, request)
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return ep.delegate().CreateFineTuningJob(ctx, request)
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return ep.delegate().GetFineTuningJob(ctx, jobID)
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return ep.delegate().ListFineTuningJobs(ctx, after, limit)
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return ep.delegate().CancelFineTuningJob(ctx, jobID)
}

func (ep *Endpoint) Provider() string {
	return "vclaude"
}

func (ep *Endpoint) Region() string {
	return ep.delegate().Region()
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	return ep.delegate().Ping(ctx)
}

func (ep *Endpoint) Shutdown() error {
	if ep == nil || ep.inner == nil {
		return nil
	}
	return ep.inner.Shutdown()
}
