package provider

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

type AiEndpoint interface {
	GenerateChatCompletion(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	GenerateChatCompletionStream(ctx context.Context, request *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	GenerateEmbedding(ctx context.Context, request *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error)
	GenerateImage(ctx context.Context, request *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error)
	TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error)
	TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error)
	GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error)
	ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error)
	CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error)
	GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
	ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error)
	CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
	Ping(ctx context.Context) (time.Duration, error)
	Provider() string
	Region() string
	Shutdown() error
}

// FineTuningExtendedEndpoint is an optional capability interface implemented by
// providers supporting fine-tuning job events, checkpoints, pause, and resume.
type FineTuningExtendedEndpoint interface {
	ListFineTuningJobEvents(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobEventList, error)
	ListFineTuningJobCheckpoints(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobCheckpointList, error)
	PauseFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
	ResumeFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
}

// ModelDeleteEndpoint is an optional capability interface implemented by
// providers that support deleting fine-tuned or custom models (DELETE /v1/models/{model}).
type ModelDeleteEndpoint interface {
	DeleteModel(ctx context.Context, modelID string) error
}

// TextCompletionStreamEndpoint is an optional capability interface implemented by
// providers that natively support SSE streaming for legacy text completions (/v1/completions).
type TextCompletionStreamEndpoint interface {
	GenerateCompletionStream(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error)
}

// AnthropicTokenCounter is an optional capability interface implemented by
// Anthropic-native providers supporting POST /v1/messages/count_tokens.
type AnthropicTokenCounter interface {
	CountAnthropicTokens(ctx context.Context, rawBody []byte, betaHeader string) (int32, error)
}

// AnthropicBatchEndpoint is an optional capability interface implemented by
// Anthropic-native providers supporting /v1/messages/batches.
type AnthropicBatchEndpoint interface {
	CreateMessageBatch(ctx context.Context, rawBody []byte, betaHeader string) ([]byte, error)
	GetMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error)
	ListMessageBatches(ctx context.Context, rawQuery string, betaHeader string) ([]byte, error)
	CancelMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error)
	DeleteMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error)
	GetMessageBatchResults(ctx context.Context, batchID string, betaHeader string) (io.ReadCloser, error)
}

// ResponsesEndpoint is an optional capability interface implemented by
// providers that natively support the OpenAI Responses API (/v1/responses).
type ResponsesEndpoint interface {
	CreateResponse(ctx context.Context, rawBody []byte) ([]byte, error)
	CreateResponseStream(ctx context.Context, rawBody []byte) (io.ReadCloser, string, error)
	CompactResponse(ctx context.Context, rawBody []byte) ([]byte, error)
}

// RealtimeRESTEndpoint is an optional capability interface implemented by
// providers supporting OpenAI Realtime REST endpoints (/v1/realtime/*).
type RealtimeRESTEndpoint interface {
	ProxyRealtimeREST(ctx context.Context, subpath string, contentType string, body []byte) ([]byte, string, int, error)
}

func ToGeminiRole(role string) string {
	lowered := strings.ToLower(role)
	switch lowered {
	case "assistant":
		return "model"
	case "tool":
		return "function"
	}
	return lowered
}

func ToGeminiResponseMimeType(openAiRequest *openai.ChatCompletionRequest) (string, *orderedmap.Map, error) {
	if openAiRequest == nil || openAiRequest.ResponseFormat == nil {
		return "", nil, nil
	}
	format := openAiRequest.ResponseFormat
	switch format.Type {
	case "json_schema":
		if format.JsonSchema == nil {
			return "", nil, fmt.Errorf("missing json_schema in response_format")
		}
		return "application/json", format.JsonSchema.Schema, nil
	case "json_object":
		return "application/json", nil, nil
	case "text", "plain_text":
		return "text/plain", nil, nil
	}
	return "", nil, fmt.Errorf("unsupported response format: %s", format.Type)
}
