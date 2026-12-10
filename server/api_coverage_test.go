package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/azure"
	"github.com/yanolja/ogem/provider/openrouter"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
)

// a3MegaEndpoint implements all extended capability interfaces needed to test
// every Wave A1/A2/A3 server endpoint and routing feature in isolation.
type a3MegaEndpoint struct {
	providerName string
	regionName   string
	zdr          bool

	mu               sync.Mutex
	lastChatReq      *openai.ChatCompletionRequest
	lastEmbedReq     *openai.EmbeddingRequest
	lastImageReq     *openai.ImageGenerationRequest
	lastImageEditReq *openai.ImageEditRequest
	lastAudioTrans   *openai.AudioTranscriptionRequest
	lastAudioTransl  *openai.AudioTranslationRequest
	lastSpeechReq    *openai.TextToSpeechRequest
	lastModReq       *openai.ModerationRequest
	lastAttr         openrouter.AttributionHeaders
	lastBetaHeader   string
	lastDeletedModel string

	chatFn            func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn          func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	embedFn           func(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error)
	imageFn           func(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error)
	imageEditFn       func(ctx context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error)
	transcribeFn      func(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error)
	translateFn       func(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error)
	speechFn          func(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error)
	moderateFn        func(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error)
	completionFn      func(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error)
	completionStrmFn  func(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error)
	createRespFn      func(ctx context.Context, rawBody []byte) ([]byte, error)
	createRespStrmFn  func(ctx context.Context, rawBody []byte) (io.ReadCloser, string, error)
	compactRespFn     func(ctx context.Context, rawBody []byte) ([]byte, error)
	deleteModelFn     func(ctx context.Context, modelID string) error
	countAnthropicFn  func(ctx context.Context, rawBody []byte, betaHeader string) (int32, error)
	realtimeRESTFn    func(ctx context.Context, subpath, contentType string, body []byte) ([]byte, string, int, error)
	ftEventsFn        func(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobEventList, error)
	ftCheckpointsFn   func(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobCheckpointList, error)
	ftPauseFn         func(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
	ftResumeFn        func(ctx context.Context, jobID string) (*openai.FineTuningJob, error)
	anthBatchCreateFn func(ctx context.Context, rawBody []byte, betaHeader string) ([]byte, error)
	anthBatchListFn   func(ctx context.Context, query, betaHeader string) ([]byte, error)
	anthBatchGetFn    func(ctx context.Context, batchID, betaHeader string) ([]byte, error)
	anthBatchDelFn    func(ctx context.Context, batchID, betaHeader string) ([]byte, error)
	anthBatchCancelFn func(ctx context.Context, batchID, betaHeader string) ([]byte, error)
	anthBatchResFn    func(ctx context.Context, batchID, betaHeader string) (io.ReadCloser, error)
}

func (m *a3MegaEndpoint) Provider() string                            { return m.providerName }
func (m *a3MegaEndpoint) Region() string                              { return m.regionName }
func (m *a3MegaEndpoint) ZeroDataRetention() bool                     { return m.zdr }
func (m *a3MegaEndpoint) Ping(context.Context) (time.Duration, error) { return time.Millisecond, nil }
func (m *a3MegaEndpoint) Shutdown() error                             { return nil }

func (m *a3MegaEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastChatReq = &cp
	m.lastAttr, _ = openrouter.AttributionHeadersFromContext(ctx)
	m.mu.Unlock()
	if m.chatFn != nil {
		return m.chatFn(ctx, req)
	}
	reply := "ok:" + req.Model
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-a3-1",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}},
			FinishReason: "stop",
		}},
		Usage: openai.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
	}, nil
}

func (m *a3MegaEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	m.mu.Lock()
	cp := *req
	m.lastChatReq = &cp
	m.lastAttr, _ = openrouter.AttributionHeadersFromContext(ctx)
	m.mu.Unlock()
	if m.streamFn != nil {
		return m.streamFn(ctx, req)
	}
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	p1, p2, fin := "hello ", "world", "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-a3-stream",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p1}}},
	}
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-a3-stream",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p2}, FinishReason: &fin}},
		Usage:   &openai.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (m *a3MegaEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastEmbedReq = &cp
	m.lastAttr, _ = openrouter.AttributionHeadersFromContext(ctx)
	m.mu.Unlock()
	if m.embedFn != nil {
		return m.embedFn(ctx, req)
	}
	data := make([]openai.EmbeddingObject, len(req.Input))
	for i := range req.Input {
		data[i] = openai.EmbeddingObject{Object: "embedding", Index: int32(i), Embedding: []float32{0.1, 0.2, 0.3}}
	}
	return &openai.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data:   data,
		Usage:  openai.EmbeddingUsage{PromptTokens: 10, TotalTokens: 10},
	}, nil
}

func (m *a3MegaEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastImageReq = &cp
	m.mu.Unlock()
	if m.imageFn != nil {
		return m.imageFn(ctx, req)
	}
	b64 := "aW1hZ2U="
	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    []openai.ImageData{{B64JSON: &b64}},
	}, nil
}

func (m *a3MegaEndpoint) EditImage(ctx context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastImageEditReq = &cp
	m.mu.Unlock()
	if m.imageEditFn != nil {
		return m.imageEditFn(ctx, req)
	}
	urlStr := "https://example.com/edited.png"
	return &openai.ImageGenerationResponse{Created: time.Now().Unix(), Data: []openai.ImageData{{URL: &urlStr}}}, nil
}

func (m *a3MegaEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastAudioTrans = &cp
	m.mu.Unlock()
	if m.transcribeFn != nil {
		return m.transcribeFn(ctx, req)
	}
	return &openai.AudioTranscriptionResponse{Text: "hello audio"}, nil
}

func (m *a3MegaEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastAudioTransl = &cp
	m.mu.Unlock()
	if m.translateFn != nil {
		return m.translateFn(ctx, req)
	}
	return &openai.AudioTranslationResponse{Text: "translated audio"}, nil
}

func (m *a3MegaEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastSpeechReq = &cp
	m.mu.Unlock()
	if m.speechFn != nil {
		return m.speechFn(ctx, req)
	}
	return &openai.TextToSpeechResponse{Data: []byte("data: {\"type\":\"speech.audio.delta\"}\n\n")}, nil
}

func (m *a3MegaEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	m.mu.Lock()
	cp := *req
	m.lastModReq = &cp
	m.mu.Unlock()
	if m.moderateFn != nil {
		return m.moderateFn(ctx, req)
	}
	return &openai.ModerationResponse{
		ID:      "modr-a3",
		Model:   "omni-moderation-latest",
		Results: []openai.ModerationResult{{Flagged: false}},
	}, nil
}

func (m *a3MegaEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *a3MegaEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}
func (m *a3MegaEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("not implemented")
}
func (m *a3MegaEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("not implemented")
}

func (m *a3MegaEndpoint) ListFineTuningJobEvents(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobEventList, error) {
	if m.ftEventsFn != nil {
		return m.ftEventsFn(ctx, jobID, after, limit)
	}
	return &openai.FineTuningJobEventList{Object: "list", Data: []openai.FineTuningJobEvent{{ID: "ftevent-1", Message: "started"}}}, nil
}

func (m *a3MegaEndpoint) ListFineTuningJobCheckpoints(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobCheckpointList, error) {
	if m.ftCheckpointsFn != nil {
		return m.ftCheckpointsFn(ctx, jobID, after, limit)
	}
	return &openai.FineTuningJobCheckpointList{Object: "list", Data: []openai.FineTuningJobCheckpoint{{ID: "ftckpt-1", StepNumber: 10}}}, nil
}

func (m *a3MegaEndpoint) PauseFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if m.ftPauseFn != nil {
		return m.ftPauseFn(ctx, jobID)
	}
	return &openai.FineTuningJob{ID: jobID, Status: "paused"}, nil
}

func (m *a3MegaEndpoint) ResumeFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if m.ftResumeFn != nil {
		return m.ftResumeFn(ctx, jobID)
	}
	return &openai.FineTuningJob{ID: jobID, Status: "running"}, nil
}

func (m *a3MegaEndpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if m.completionFn != nil {
		return m.completionFn(ctx, req)
	}
	fin := "stop"
	return &openai.LegacyCompletionResponse{
		ID:      "cmpl-native-1",
		Object:  "text_completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "native completion", FinishReason: &fin}},
		Usage:   openai.Usage{PromptTokens: 5, CompletionTokens: 4, TotalTokens: 9},
	}, nil
}

func (m *a3MegaEndpoint) GenerateCompletionStream(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
	if m.completionStrmFn != nil {
		return m.completionStrmFn(ctx, req)
	}
	ch := make(chan *openai.LegacyCompletionResponse, 2)
	errCh := make(chan error, 1)
	fin := "stop"
	ch <- &openai.LegacyCompletionResponse{
		ID:      "cmpl-stream-1",
		Object:  "text_completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "part1 "}},
	}
	ch <- &openai.LegacyCompletionResponse{
		ID:      "cmpl-stream-1",
		Object:  "text_completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "part2", FinishReason: &fin}},
		Usage:   openai.Usage{PromptTokens: 5, CompletionTokens: 6, TotalTokens: 11},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (m *a3MegaEndpoint) CreateResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	if m.createRespFn != nil {
		return m.createRespFn(ctx, rawBody)
	}
	return []byte(`{"id":"resp_native_1","object":"response","status":"completed","model":"gpt-4o","output_text":"done","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`), nil
}

func (m *a3MegaEndpoint) CreateResponseStream(ctx context.Context, rawBody []byte) (io.ReadCloser, string, error) {
	if m.createRespStrmFn != nil {
		return m.createRespStrmFn(ctx, rawBody)
	}
	body := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_native_stream\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-4o\",\"output_text\":\"streamed\",\"usage\":{\"input_tokens\":8,\"output_tokens\":4,\"total_tokens\":12}}}\n\n"
	return io.NopCloser(strings.NewReader(body)), "text/event-stream", nil
}

func (m *a3MegaEndpoint) CompactResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	if m.compactRespFn != nil {
		return m.compactRespFn(ctx, rawBody)
	}
	return []byte(`{"id":"resp_compact_native","object":"response.compaction","output":[]}`), nil
}

func (m *a3MegaEndpoint) DeleteModel(ctx context.Context, modelID string) error {
	m.mu.Lock()
	m.lastDeletedModel = modelID
	m.mu.Unlock()
	if m.deleteModelFn != nil {
		return m.deleteModelFn(ctx, modelID)
	}
	return nil
}

func (m *a3MegaEndpoint) CountAnthropicTokens(ctx context.Context, rawBody []byte, betaHeader string) (int32, error) {
	m.mu.Lock()
	m.lastBetaHeader = betaHeader
	m.mu.Unlock()
	if m.countAnthropicFn != nil {
		return m.countAnthropicFn(ctx, rawBody, betaHeader)
	}
	return 42, nil
}

func (m *a3MegaEndpoint) ProxyRealtimeREST(ctx context.Context, subpath, contentType string, body []byte) ([]byte, string, int, error) {
	if m.realtimeRESTFn != nil {
		return m.realtimeRESTFn(ctx, subpath, contentType, body)
	}
	return []byte(`{"client_secret":{"value":"ek_test"},"subpath":"` + subpath + `"}`), "application/json", http.StatusOK, nil
}

func (m *a3MegaEndpoint) CreateMessageBatch(ctx context.Context, rawBody []byte, betaHeader string) ([]byte, error) {
	m.mu.Lock()
	m.lastBetaHeader = betaHeader
	m.mu.Unlock()
	if m.anthBatchCreateFn != nil {
		return m.anthBatchCreateFn(ctx, rawBody, betaHeader)
	}
	return []byte(`{"id":"msgbatch_1","type":"message_batch","processing_status":"in_progress"}`), nil
}

func (m *a3MegaEndpoint) ListMessageBatches(ctx context.Context, query, betaHeader string) ([]byte, error) {
	if m.anthBatchListFn != nil {
		return m.anthBatchListFn(ctx, query, betaHeader)
	}
	return []byte(`{"data":[{"id":"msgbatch_1"},{"id":"msgbatch_other"}],"first_id":"msgbatch_1","last_id":"msgbatch_other","has_more":false}`), nil
}

func (m *a3MegaEndpoint) GetMessageBatch(ctx context.Context, batchID, betaHeader string) ([]byte, error) {
	if m.anthBatchGetFn != nil {
		return m.anthBatchGetFn(ctx, batchID, betaHeader)
	}
	return []byte(`{"id":"` + batchID + `","type":"message_batch","processing_status":"ended"}`), nil
}

func (m *a3MegaEndpoint) DeleteMessageBatch(ctx context.Context, batchID, betaHeader string) ([]byte, error) {
	if m.anthBatchDelFn != nil {
		return m.anthBatchDelFn(ctx, batchID, betaHeader)
	}
	return []byte(`{"id":"` + batchID + `","type":"message_batch_deleted"}`), nil
}

func (m *a3MegaEndpoint) CancelMessageBatch(ctx context.Context, batchID, betaHeader string) ([]byte, error) {
	if m.anthBatchCancelFn != nil {
		return m.anthBatchCancelFn(ctx, batchID, betaHeader)
	}
	return []byte(`{"id":"` + batchID + `","type":"message_batch","processing_status":"canceling"}`), nil
}

func (m *a3MegaEndpoint) GetMessageBatchResults(ctx context.Context, batchID, betaHeader string) (io.ReadCloser, error) {
	if m.anthBatchResFn != nil {
		return m.anthBatchResFn(ctx, batchID, betaHeader)
	}
	return io.NopCloser(strings.NewReader("{\"custom_id\":\"req-1\",\"result\":{\"type\":\"succeeded\"}}\n")), nil
}

// a3ChatOnlyEndpoint implements ONLY provider.AiEndpoint (no extended interfaces)
// for testing fallback branches (chat-adapter completion streaming, local compaction,
// local Anthropic count_tokens, 503 unavailable branches, etc.).
type a3ChatOnlyEndpoint struct {
	providerName string
	regionName   string
	chatFn       func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFn     func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	lastChatReq  *openai.ChatCompletionRequest
	mu           sync.Mutex
}

func (c *a3ChatOnlyEndpoint) Provider() string { return c.providerName }
func (c *a3ChatOnlyEndpoint) Region() string   { return c.regionName }
func (c *a3ChatOnlyEndpoint) Ping(context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (c *a3ChatOnlyEndpoint) Shutdown() error { return nil }
func (c *a3ChatOnlyEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	c.mu.Lock()
	cp := *req
	c.lastChatReq = &cp
	c.mu.Unlock()
	if c.chatFn != nil {
		return c.chatFn(ctx, req)
	}
	reply := "chatonly:" + req.Model
	return &openai.ChatCompletionResponse{
		Id:      "chatcmpl-co-1",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.Choice{{
			Index:        0,
			Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}},
			FinishReason: "stop",
		}},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}, nil
}
func (c *a3ChatOnlyEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	c.mu.Lock()
	cp := *req
	c.lastChatReq = &cp
	c.mu.Unlock()
	if c.streamFn != nil {
		return c.streamFn(ctx, req)
	}
	ch := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	p1, fin := "adapted text", "stop"
	ch <- &openai.ChatCompletionStreamResponse{
		Id:      "chatcmpl-co-stream",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &p1}, FinishReason: &fin}},
		Usage:   &openai.Usage{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}
func (c *a3ChatOnlyEndpoint) GenerateEmbedding(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) GenerateImage(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) TranscribeAudio(context.Context, *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) TranslateAudio(context.Context, *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) GenerateSpeech(context.Context, *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) ModerateContent(context.Context, *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) CreateFineTuningJob(context.Context, *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) GetFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) ListFineTuningJobs(context.Context, *string, *int32) (*openai.FineTuningJobList, error) {
	return nil, errors.New("unsupported")
}
func (c *a3ChatOnlyEndpoint) CancelFineTuningJob(context.Context, string) (*openai.FineTuningJob, error) {
	return nil, errors.New("unsupported")
}

func newA3TestProxy(t *testing.T, cfg *config.Config, eps map[provider.AiEndpoint][]string) *ModelProxy {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{
			AllowUnauthenticated: true,
			RetryInterval:        "1m",
			PingInterval:         "0",
			FileStorageDir:       t.TempDir(),
		}
	}
	if cfg.FileStorageDir == "" {
		cfg.FileStorageDir = t.TempDir()
	}
	sm, cleanup := state.NewMemoryManager(32 * 1024 * 1024)
	authMgr := auth.NewMemoryManager()

	p, err := NewProxyServer(sm, cleanup, cfg, authMgr, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { p.Shutdown() })

	for ep, models := range eps {
		require.NoError(t, p.RegisterEndpoint(ep, models...))
	}
	return p
}

func mustCreateVK(t *testing.T, p *ModelProxy, name string, models []string) *auth.VirtualKey {
	t.Helper()
	vk, err := p.authManager.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   name,
		Models: models,
	})
	require.NoError(t, err)
	return vk
}

type captureStreamSink struct {
	chunks []*openai.ChatCompletionStreamResponse
}

func (c *captureStreamSink) WriteStart(executionMeta) error { return nil }
func (c *captureStreamSink) WriteChunk(ch *openai.ChatCompletionStreamResponse) error {
	c.chunks = append(c.chunks, ch)
	return nil
}
func (c *captureStreamSink) WriteFinish() error        { return nil }
func (c *captureStreamSink) WriteMidStreamError(error) {}

func ctxWithVK(ctx context.Context, vk *auth.VirtualKey) context.Context {
	return auth.WithIdentity(ctx, auth.VirtualKeyIdentity(vk))
}

func ctxWithMaster(ctx context.Context) context.Context {
	return auth.WithIdentity(ctx, auth.MasterIdentity())
}

func a3StrPtr(s string) *string { return &s }

func TestA3_CoreExecutionStreamingAndErrors(t *testing.T) {
	t.Run("GeminiSafetySettingsPreservedOnGeminiStrippedOnOpenAI", func(t *testing.T) {
		studioEP := &a3MegaEndpoint{providerName: "studio", regionName: "studio"}
		openaiEP := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		p := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{
			studioEP: {"gemini-2.5-flash"},
			openaiEP: {"gpt-4o"},
		})

		safety := []openai.SafetySetting{{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_LOW_AND_ABOVE"}}
		msg := "hi"

		// Sync -> studio preserves safetySettings
		_, _, err := p.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:          "gemini-2.5-flash",
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
			SafetySettings: safety,
		}, "/v1/chat/completions")
		require.NoError(t, err)
		require.Len(t, studioEP.lastChatReq.SafetySettings, 1)
		assert.Equal(t, "BLOCK_LOW_AND_ABOVE", studioEP.lastChatReq.SafetySettings[0].Threshold)

		// Stream -> studio preserves safetySettings
		studioEP.lastChatReq = nil
		rec := httptest.NewRecorder()
		sink := &openAIChatStreamSink{w: rec, flusher: rec}
		streamTrue := true
		_, err = p.executeChatStream(context.Background(), &openai.ChatCompletionRequest{
			Model:          "gemini-2.5-flash",
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
			SafetySettings: safety,
			Stream:         &streamTrue,
		}, "/v1/chat/completions", sink)
		require.NoError(t, err)
		require.Len(t, studioEP.lastChatReq.SafetySettings, 1)

		// Non-Gemini endpoint fails closed on explicit safetySettings AND cloneChatRequestForEndpoint strips it
		_, _, err = p.executeChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:          "gpt-4o",
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
			SafetySettings: safety,
		}, "/v1/chat/completions")
		require.Error(t, err)
		clonedOAI := cloneChatRequestForEndpoint(&openai.ChatCompletionRequest{Model: "gpt-4o", SafetySettings: safety}, &endpointStatus{endpoint: openaiEP}, "gpt-4o")
		assert.Empty(t, clonedOAI.SafetySettings)
		clonedGem := cloneChatRequestForEndpoint(&openai.ChatCompletionRequest{Model: "gemini-2.5-flash", SafetySettings: safety}, &endpointStatus{endpoint: studioEP}, "gemini-2.5-flash")
		require.Len(t, clonedGem.SafetySettings, 1)
	})

	t.Run("StreamingMetadataAndPIILookaheadPreservation", func(t *testing.T) {
		tier := "priority"
		sig := "sig-abc123"
		redacted := "redacted-blob"
		stopSeq := "\nEND"
		fin := "stop"
		c1 := "Hello "
		ep := &a3MegaEndpoint{
			providerName: "openai",
			regionName:   "openai",
			streamFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
				ch := make(chan *openai.ChatCompletionStreamResponse, 4)
				errCh := make(chan error, 1)
				ch <- &openai.ChatCompletionStreamResponse{
					Id:                "chatcmpl-meta",
					ServiceTier:       &tier,
					SystemFingerprint: "fp_upstream_99",
					Choices: []openai.ChoiceDelta{{
						Index: 0,
						Delta: openai.MessageDelta{
							Content:              &c1,
							ThoughtSignature:     &sig,
							RedactedThinkingData: &redacted,
							Audio:                &openai.AudioResponse{Id: a3StrPtr("aud-1"), Transcript: a3StrPtr("hi")},
						},
					}},
				}
				ch <- &openai.ChatCompletionStreamResponse{
					Id:                "chatcmpl-meta",
					ServiceTier:       &tier,
					SystemFingerprint: "fp_upstream_99",
					Choices: []openai.ChoiceDelta{{
						Index:         0,
						FinishReason:  &fin,
						RawStopReason: "stop_sequence",
						StopSequence:  &stopSeq,
					}},
					Usage: &openai.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
				}
				close(ch)
				close(errCh)
				return ch, errCh
			},
		}
		cfg := &config.Config{
			AllowUnauthenticated:     true,
			EnablePIIMasking:         true,
			EnableStreamPIIRedaction: true,
			RetryInterval:            "1m",
			PingInterval:             "0",
		}
		p := newA3TestProxy(t, cfg, map[provider.AiEndpoint][]string{ep: {"gpt-4o"}})

		body := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		p.HandleChatCompletions(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		out := rec.Body.String()
		assert.Contains(t, out, `"service_tier":"priority"`)
		assert.Contains(t, out, `"system_fingerprint":"fp_upstream_99"`)
		assert.Contains(t, out, `"thought_signature":"sig-abc123"`)
		assert.Contains(t, out, `"transcript":"hi"`)
		assert.Contains(t, out, `"cost":`)
		assert.False(t, choiceDeltaHasNonContentPayload(nil))

		// Verify Go-level internal fields (RedactedThinkingData, RawStopReason, StopSequence) survive PII lookahead
		capSink := &captureStreamSink{}
		msgText := "hi"
		stTrue := true
		_, err := p.executeChatStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "gpt-4o",
			Stream:   &stTrue,
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msgText}}},
		}, "/v1/chat/completions", capSink)
		require.NoError(t, err)
		var sawRedacted, sawStopSeq bool
		for _, ch := range capSink.chunks {
			for _, cd := range ch.Choices {
				if cd.Delta.RedactedThinkingData != nil && *cd.Delta.RedactedThinkingData == "redacted-blob" {
					sawRedacted = true
				}
				if cd.RawStopReason == "stop_sequence" && cd.StopSequence != nil && *cd.StopSequence == "\nEND" {
					sawStopSeq = true
				}
			}
		}
		assert.True(t, sawRedacted, "RedactedThinkingData must survive streaming PII lookahead")
		assert.True(t, sawStopSeq, "RawStopReason and StopSequence must survive streaming PII lookahead")
	})

	t.Run("UpstreamHTTPStatusErrorPreservation", func(t *testing.T) {
		cases := []struct {
			status       int
			code         string
			errType      string
			wantStatus   int
			wantCode     string
			wantAnthType string
		}{
			{http.StatusBadRequest, "context_length_exceeded", "invalid_request_error", http.StatusBadRequest, "context_length_exceeded", "invalid_request_error"},
			{http.StatusUnauthorized, "invalid_api_key", "authentication_error", http.StatusUnauthorized, "invalid_api_key", "authentication_error"},
			{http.StatusPaymentRequired, "", "", http.StatusPaymentRequired, "billing_error", "billing_error"},
			{http.StatusForbidden, "forbidden_model", "permission_error", http.StatusForbidden, "forbidden_model", "permission_error"},
			{http.StatusNotFound, "model_not_found", "not_found_error", http.StatusNotFound, "model_not_found", "not_found_error"},
			{http.StatusRequestTimeout, "", "", http.StatusRequestTimeout, "timeout_error", "timeout_error"},
			{http.StatusConflict, "", "", http.StatusConflict, "conflict", "invalid_request_error"},
			{http.StatusRequestEntityTooLarge, "", "", http.StatusRequestEntityTooLarge, "request_too_large", "request_too_large"},
			{http.StatusUnprocessableEntity, "", "", http.StatusUnprocessableEntity, "unprocessable_entity", "invalid_request_error"},
			{http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_error", http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_error"},
			{529, "", "", 529, "overloaded_error", "overloaded_error"},
			{http.StatusGatewayTimeout, "", "", http.StatusGatewayTimeout, "timeout_error", "timeout_error"},
			{http.StatusBadGateway, "", "", http.StatusInternalServerError, "internal_error", "api_error"},
		}
		for _, tc := range cases {
			upErr := &provider.HTTPStatusError{
				StatusCode: tc.status,
				Code:       tc.code,
				Type:       tc.errType,
				Message:    "upstream detail",
			}
			mapped := mapUpstreamStatusError(upErr, InternalServerError{errors.New("fallback")})
			ce := classifyError(mapped)
			assert.Equal(t, tc.wantStatus, ce.status, "status %d", tc.status)
			assert.Equal(t, tc.wantCode, ce.openAICode, "status %d", tc.status)
			assert.Equal(t, tc.wantAnthType, ce.anthropicType, "status %d", tc.status)
		}
		// Existing assert.IsType contract preserved
		assert.IsType(t, BadRequestError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 400, Code: "context_length_exceeded", Message: "too long"}))
		assert.IsType(t, ForbiddenError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 403, Message: "denied"}))
		assert.IsType(t, NotFoundError{}, mapUpstreamClientError(&provider.HTTPStatusError{StatusCode: 404, Message: "missing"}))
		assert.NotNil(t, mapUpstreamRateLimitError(&provider.HTTPStatusError{StatusCode: 429, Message: "slow"}))
		assert.Nil(t, sanitizeUpstreamHTTPStatusError(nil))
	})

	t.Run("ConfigWiringAndAzureDeploymentEndpoint", func(t *testing.T) {
		epOAI, err := newEndpoint("openai", "openai", &config.Config{
			OpenAiApiKey:       "sk-test",
			OpenAiOrganization: "org-123",
			OpenAiProject:      "proj-456",
		})
		require.NoError(t, err)
		require.NotNil(t, epOAI)

		adcPath := filepath.Join(t.TempDir(), "adc.json")
		require.NoError(t, os.WriteFile(adcPath, []byte(`{"type":"authorized_user","client_id":"test-client","client_secret":"test-secret","refresh_token":"test-refresh"}`), 0o600))
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)

		_, err = newEndpoint("modelgarden", "us-central1", &config.Config{
			GoogleCloudProject: "proj-1",
		})
		require.Error(t, err, "modelgarden must not silently fall back to GoogleCloudProject")

		epMG, err := newEndpoint("modelgarden", "us-central1", &config.Config{
			ModelGardenProject:    "proj-1",
			ModelGardenAPIVersion: "v1beta1",
		})
		require.NoError(t, err)
		require.NotNil(t, epMG)

		epWX, err := newEndpoint("watsonx", "us-south", &config.Config{
			WatsonxApiKey:    "wx-key",
			WatsonxProjectID: "wx-proj",
			WatsonxSpaceID:   "wx-space",
		})
		require.NoError(t, err)
		require.NotNil(t, epWX)

		// Azure deployment endpoint forwards GenerateCompletion & EditImage with deployment mapping
		var seenPath string
		azSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "completions") {
				_, _ = w.Write([]byte(`{"id":"cmpl-az","object":"text_completion","choices":[{"index":0,"text":"ok"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://example.com/az.png"}]}`))
		}))
		defer azSrv.Close()

		azEP, err := azure.NewEndpoint("eastus", azSrv.URL, "az-key", "2024-10-21")
		require.NoError(t, err)
		wrapped := &azureDeploymentEndpoint{
			Endpoint:    azEP,
			deployments: map[string]string{"gpt-4o": "dep-gpt4o", "gpt-image-1": "dep-img"},
		}
		cmplResp, err := wrapped.GenerateCompletion(context.Background(), &openai.LegacyCompletionRequest{
			Model:  "gpt-4o",
			Prompt: "hi",
		})
		require.NoError(t, err)
		assert.Equal(t, "cmpl-az", cmplResp.ID)
		assert.Contains(t, seenPath, "/deployments/dep-gpt4o/completions")

		_, err = wrapped.GenerateCompletion(context.Background(), nil)
		assert.Error(t, err)

		imgResp, err := wrapped.EditImage(context.Background(), &openai.ImageEditRequest{
			Model:         "gpt-image-1",
			Prompt:        "add hat",
			ImageData:     []byte("png"),
			ImageFilename: "a.png",
		})
		require.NoError(t, err)
		assert.Len(t, imgResp.Data, 1)
		assert.Contains(t, seenPath, "/deployments/dep-img/images/edits")

		_, err = wrapped.EditImage(context.Background(), nil)
		assert.Error(t, err)

		// MCP gateway receives cfg.AllowedOrigins
		mcpProxy := newA3TestProxy(t, &config.Config{
			AllowUnauthenticated: true,
			MCPServers:           []config.MCPServerConfig{{Name: "test", URL: "https://mcp.example.com"}},
			AllowedOrigins:       []string{"https://app.example.com"},
			RetryInterval:        "1m",
			PingInterval:         "0",
		}, nil)
		require.NotNil(t, mcpProxy.getMCPGateway())
	})

	t.Run("ProvidersCatalogSlugCapabilitiesAndCustomCategory", func(t *testing.T) {
		customEP := &a3MegaEndpoint{providerName: "mycustomcorp", regionName: "local", zdr: true}
		p := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{customEP: {"custom-1"}})

		rec := httptest.NewRecorder()
		p.HandleListProviders(rec, httptest.NewRequest(http.MethodGet, "/v1/providers?category=native", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var nativeList ProviderListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &nativeList))
		assert.Equal(t, 17, nativeList.NativeCount)
		bySlug := map[string]ProviderCatalogEntry{}
		for _, e := range nativeList.Data {
			assert.Equal(t, e.Name, e.Slug)
			bySlug[e.Slug] = e
		}
		assert.True(t, bySlug["openrouter"].Capabilities.Embeddings && bySlug["openrouter"].Capabilities.Images && bySlug["openrouter"].Capabilities.Audio)
		assert.True(t, bySlug["xai"].Capabilities.Embeddings && bySlug["xai"].Capabilities.Images)
		assert.True(t, bySlug["mistral"].Capabilities.Embeddings && bySlug["mistral"].Capabilities.Audio)
		assert.True(t, bySlug["groq"].Capabilities.Audio)
		assert.True(t, bySlug["bfl"].Capabilities.Images)

		recCustom := httptest.NewRecorder()
		p.HandleListProviders(recCustom, httptest.NewRequest(http.MethodGet, "/v1/providers?category=custom", nil))
		require.Equal(t, http.StatusOK, recCustom.Code)
		var customList ProviderListResponse
		require.NoError(t, json.Unmarshal(recCustom.Body.Bytes(), &customList))
		require.Len(t, customList.Data, 1)
		assert.Equal(t, "mycustomcorp", customList.Data[0].Slug)
		assert.Equal(t, "custom", customList.Data[0].Type)
	})
}

func TestA3_OpenAICompletionsAndResponses(t *testing.T) {
	t.Run("CompletionsNativeStreamChatAdapterStreamAndRecordGeneration", func(t *testing.T) {
		nativeEP := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		chatOnlyEP := &a3ChatOnlyEndpoint{providerName: "claude", regionName: "claude"}
		cfg := &config.Config{
			AllowUnauthenticated:     true,
			EnablePIIMasking:         true,
			EnableStreamPIIRedaction: true,
			RetryInterval:            "1m",
			PingInterval:             "0",
		}
		p := newA3TestProxy(t, cfg, map[provider.AiEndpoint][]string{
			nativeEP:   {"gpt-3.5-turbo-instruct"},
			chatOnlyEP: {"claude-3-5-sonnet"},
		})

		// Non-streaming /v1/completions records generation
		recSync := httptest.NewRecorder()
		p.HandleCompletions(recSync, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-3.5-turbo-instruct","prompt":"hi"}`)))
		require.Equal(t, http.StatusOK, recSync.Code)
		recGen := httptest.NewRecorder()
		p.HandleGetGeneration(recGen, httptest.NewRequest(http.MethodGet, "/v1/generation?id=cmpl-native-1", nil))
		assert.Equal(t, http.StatusOK, recGen.Code)

		// Native streaming /v1/completions
		recNative := httptest.NewRecorder()
		p.HandleCompletions(recNative, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`)))
		require.Equal(t, http.StatusOK, recNative.Code)
		assert.Contains(t, recNative.Header().Get("Content-Type"), "text/event-stream")
		assert.Contains(t, recNative.Body.String(), `"object":"text_completion"`)
		assert.Contains(t, recNative.Body.String(), "data: [DONE]")
		recGenNative := httptest.NewRecorder()
		p.HandleGetGeneration(recGenNative, httptest.NewRequest(http.MethodGet, "/v1/generation?id=cmpl-stream-1", nil))
		assert.Equal(t, http.StatusOK, recGenNative.Code)

		// Native streaming virtual-key denial
		vkDenied := mustCreateVK(t, p, "vk-deny", []string{"other-model"})
		reqDenied := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`))
		reqDenied = reqDenied.WithContext(ctxWithVK(reqDenied.Context(), vkDenied))
		recDenied := httptest.NewRecorder()
		p.HandleCompletions(recDenied, reqDenied)
		assert.Equal(t, http.StatusForbidden, recDenied.Code)

		// Native streaming error (pre-commit and mid-stream)
		nativeEP.completionStrmFn = func(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
			ch := make(chan *openai.LegacyCompletionResponse)
			errCh := make(chan error, 1)
			errCh <- &provider.HTTPStatusError{StatusCode: 429, Message: "rate limited"}
			close(ch)
			close(errCh)
			return ch, errCh
		}
		recErr := httptest.NewRecorder()
		p.HandleCompletions(recErr, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`)))
		assert.Equal(t, http.StatusTooManyRequests, recErr.Code)

		// Native streaming mid-stream error (deterministic unbuffered handoff so chunk commits 200 before error)
		nativeEP.completionStrmFn = func(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
			ch := make(chan *openai.LegacyCompletionResponse)
			errCh := make(chan error, 1)
			go func() {
				ch <- &openai.LegacyCompletionResponse{ID: "cmpl-mid", Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "started"}}}
				close(ch)
				errCh <- errors.New("stream broke")
				close(errCh)
			}()
			return ch, errCh
		}
		recMid := httptest.NewRecorder()
		p.HandleCompletions(recMid, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`)))
		assert.Equal(t, http.StatusOK, recMid.Code)
		assert.Contains(t, recMid.Body.String(), `"error"`)

		// Chat-adapter fallback streaming /v1/completions
		recAdapt := httptest.NewRecorder()
		p.HandleCompletions(recAdapt, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"claude-3-5-sonnet","prompt":"hi","stream":true}`)))
		require.Equal(t, http.StatusOK, recAdapt.Code)
		assert.Contains(t, recAdapt.Body.String(), `"id":"cmpl-co-stream"`)
		assert.Contains(t, recAdapt.Body.String(), `"object":"text_completion"`)
		assert.Contains(t, recAdapt.Body.String(), "data: [DONE]")
		recGenAdapt := httptest.NewRecorder()
		p.HandleGetGeneration(recGenAdapt, httptest.NewRequest(http.MethodGet, "/v1/generation?id=cmpl-co-stream", nil))
		assert.Equal(t, http.StatusOK, recGenAdapt.Code)

		// Non-flusher Writer returns 500
		nf := newNonFlusherRW()
		p.HandleCompletions(nf, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"claude-3-5-sonnet","prompt":"hi","stream":true}`)))
		assert.Equal(t, http.StatusInternalServerError, nf.code)

		// Helper unit checks
		assert.True(t, strings.HasPrefix(normalizeCompletionChunkID(""), "cmpl-"))
		assert.Equal(t, "cmpl-xyz", normalizeCompletionChunkID("chatcmpl-xyz"))
		assert.Equal(t, "custom-id", normalizeCompletionChunkID("custom-id"))
		recSink := httptest.NewRecorder()
		sink := &legacyCompletionStreamSink{w: recSink, flusher: recSink, model: "m"}
		assert.NoError(t, sink.WriteChunk(nil))
		sink.WriteMidStreamError(errors.New("boom"))
		assert.Contains(t, recSink.Body.String(), `"error"`)
	})

	t.Run("ResponsesSubEndpointsCancelInputItemsCompactAndNativePassthrough", func(t *testing.T) {
		nativeEP := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		chatOnlyEP := &a3ChatOnlyEndpoint{providerName: "claude", regionName: "claude"}
		p := newA3TestProxy(t, &config.Config{
			AllowUnauthenticated: true,
			ModelAliases:         map[string]string{"fast": "gpt-4o"},
			RetryInterval:        "1m",
			PingInterval:         "0",
		}, map[provider.AiEndpoint][]string{
			nativeEP:   {"gpt-4o"},
			chatOnlyEP: {"claude-3-5-sonnet"},
		})

		vkA := mustCreateVK(t, p, "vk-a", []string{"gpt-4o", "claude-3-5-sonnet", "fast"})
		vkB := mustCreateVK(t, p, "vk-b", []string{"claude-3-5-sonnet"})

		// 1. Sync Responses creation saves RawInputItems -> GET /v1/responses/{id}/input_items
		reqCreate := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude-3-5-sonnet","input":[{"type":"message","role":"user","content":"remember me"}]}`))
		reqCreate = reqCreate.WithContext(ctxWithVK(reqCreate.Context(), vkA))
		recCreate := httptest.NewRecorder()
		p.HandleResponses(recCreate, reqCreate)
		require.Equal(t, http.StatusOK, recCreate.Code)
		var createdResp protocol.ResponsesResponse
		require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &createdResp))
		require.NotEmpty(t, createdResp.ID)

		// Owner fetches input_items
		reqItems := httptest.NewRequest(http.MethodGet, "/v1/responses/"+createdResp.ID+"/input_items", nil)
		reqItems = reqItems.WithContext(ctxWithVK(reqItems.Context(), vkA))
		recItems := httptest.NewRecorder()
		p.HandleGetResponseInputItems(recItems, reqItems)
		require.Equal(t, http.StatusOK, recItems.Code)
		assert.Contains(t, recItems.Body.String(), `"object":"list"`)
		assert.Contains(t, recItems.Body.String(), `"first_id":"item_1"`)
		assert.Contains(t, recItems.Body.String(), "remember me")

		// Cross-tenant input_items denied (404)
		reqItemsB := httptest.NewRequest(http.MethodGet, "/v1/responses/"+createdResp.ID+"/input_items", nil)
		reqItemsB = reqItemsB.WithContext(ctxWithVK(reqItemsB.Context(), vkB))
		recItemsB := httptest.NewRecorder()
		p.HandleGetResponseInputItems(recItemsB, reqItemsB)
		assert.Equal(t, http.StatusNotFound, recItemsB.Code)

		// Invalid method / path on input_items
		recItems405 := httptest.NewRecorder()
		p.HandleGetResponseInputItems(recItems405, httptest.NewRequest(http.MethodPost, "/v1/responses/"+createdResp.ID+"/input_items", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recItems405.Code)
		recItems400 := httptest.NewRecorder()
		p.HandleGetResponseInputItems(recItems400, httptest.NewRequest(http.MethodGet, "/v1/responses//input_items", nil))
		assert.Equal(t, http.StatusBadRequest, recItems400.Code)
		recItems404 := httptest.NewRecorder()
		p.HandleGetResponseInputItems(recItems404, httptest.NewRequest(http.MethodGet, "/v1/responses/x/other", nil))
		assert.Equal(t, http.StatusNotFound, recItems404.Code)

		// 2. POST /v1/responses/input_tokens (with previous_response_id + VK allowlist)
		reqTok := httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"model":"claude-3-5-sonnet","previous_response_id":"`+createdResp.ID+`","input":"follow up"}`))
		reqTok = reqTok.WithContext(ctxWithVK(reqTok.Context(), vkA))
		recTok := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recTok, reqTok)
		require.Equal(t, http.StatusOK, recTok.Code)
		assert.Contains(t, recTok.Body.String(), `"object":"response.input_tokens"`)

		// VK B disallowed model on input_tokens
		reqTokDeny := httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
		reqTokDeny = reqTokDeny.WithContext(ctxWithVK(reqTokDeny.Context(), vkB))
		recTokDeny := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recTokDeny, reqTokDeny)
		assert.Equal(t, http.StatusForbidden, recTokDeny.Code)

		// Missing prev_id, missing model, bad JSON, 405
		recTokMissingPrev := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recTokMissingPrev, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"model":"claude-3-5-sonnet","previous_response_id":"resp_nope","input":"hi"}`)))
		assert.Equal(t, http.StatusNotFound, recTokMissingPrev.Code)
		recTok405 := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recTok405, httptest.NewRequest(http.MethodGet, "/v1/responses/input_tokens", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recTok405.Code)
		recTok400 := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recTok400, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"input":"hi"}`)))
		assert.Equal(t, http.StatusBadRequest, recTok400.Code)

		// 3. POST /v1/responses/compact (native ResponsesEndpoint + local fallback)
		reqCompactNative := httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"fast","input":"hello"}`))
		reqCompactNative = reqCompactNative.WithContext(ctxWithVK(reqCompactNative.Context(), vkA))
		recCompactNative := httptest.NewRecorder()
		p.HandleResponsesCompact(recCompactNative, reqCompactNative)
		require.Equal(t, http.StatusOK, recCompactNative.Code)
		assert.Contains(t, recCompactNative.Body.String(), `"resp_compact_native"`)

		// Local middle-out compaction fallback on chat-only provider
		reqCompactLocal := httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"claude-3-5-sonnet","previous_response_id":"`+createdResp.ID+`","max_output_tokens":64,"input":"turn 2"}`))
		reqCompactLocal = reqCompactLocal.WithContext(ctxWithVK(reqCompactLocal.Context(), vkA))
		recCompactLocal := httptest.NewRecorder()
		p.HandleResponsesCompact(recCompactLocal, reqCompactLocal)
		require.Equal(t, http.StatusOK, recCompactLocal.Code)
		assert.Contains(t, recCompactLocal.Body.String(), `"object":"response.compaction"`)
		assert.Contains(t, recCompactLocal.Body.String(), `"output_text"`)

		// Compact errors: 405, bad JSON, missing model, VK forbidden
		recComp405 := httptest.NewRecorder()
		p.HandleResponsesCompact(recComp405, httptest.NewRequest(http.MethodGet, "/v1/responses/compact", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recComp405.Code)
		recCompBad := httptest.NewRecorder()
		p.HandleResponsesCompact(recCompBad, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, recCompBad.Code)
		reqCompDeny := httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
		reqCompDeny = reqCompDeny.WithContext(ctxWithVK(reqCompDeny.Context(), vkB))
		recCompDeny := httptest.NewRecorder()
		p.HandleResponsesCompact(recCompDeny, reqCompDeny)
		assert.Equal(t, http.StatusForbidden, recCompDeny.Code)

		// 4. POST /v1/responses/{id}/cancel (in-flight cancellation + stored cancellation)
		canceled := false
		p.registerInflightResponse("resp_live_1", "vk:"+vkA.ID, "gpt-4o", func() { canceled = true })
		// Cross-tenant cannot cancel vk-a's in-flight response
		reqCancelB := httptest.NewRequest(http.MethodPost, "/v1/responses/resp_live_1/cancel", nil)
		reqCancelB = reqCancelB.WithContext(ctxWithVK(reqCancelB.Context(), vkB))
		recCancelB := httptest.NewRecorder()
		p.HandleCancelResponse(recCancelB, reqCancelB)
		assert.Equal(t, http.StatusNotFound, recCancelB.Code)
		assert.False(t, canceled)

		// Owner cancels live in-flight response
		reqCancelA := httptest.NewRequest(http.MethodPost, "/v1/responses/resp_live_1/cancel", nil)
		reqCancelA = reqCancelA.WithContext(ctxWithVK(reqCancelA.Context(), vkA))
		recCancelA := httptest.NewRecorder()
		p.HandleCancelResponse(recCancelA, reqCancelA)
		require.Equal(t, http.StatusOK, recCancelA.Code)
		assert.True(t, canceled)
		assert.Contains(t, recCancelA.Body.String(), `"status":"cancelled"`)

		// Cancel stored response marks it cancelled
		reqCancelStored := httptest.NewRequest(http.MethodPost, "/v1/responses/"+createdResp.ID+"/cancel", nil)
		reqCancelStored = reqCancelStored.WithContext(ctxWithVK(reqCancelStored.Context(), vkA))
		recCancelStored := httptest.NewRecorder()
		p.HandleCancelResponse(recCancelStored, reqCancelStored)
		require.Equal(t, http.StatusOK, recCancelStored.Code)
		assert.Contains(t, recCancelStored.Body.String(), `"status":"cancelled"`)

		// Cancel error paths: 405, 404 bad suffix, 400 empty ID
		recCan405 := httptest.NewRecorder()
		p.HandleCancelResponse(recCan405, httptest.NewRequest(http.MethodGet, "/v1/responses/x/cancel", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recCan405.Code)
		recCan404 := httptest.NewRecorder()
		p.HandleCancelResponse(recCan404, httptest.NewRequest(http.MethodPost, "/v1/responses/x/other", nil))
		assert.Equal(t, http.StatusNotFound, recCan404.Code)
		recCan400 := httptest.NewRecorder()
		p.HandleCancelResponse(recCan400, httptest.NewRequest(http.MethodPost, "/v1/responses//cancel", nil))
		assert.Equal(t, http.StatusBadRequest, recCan400.Code)

		// 5. Native Responses passthrough (sync + stream + guardrail + VK deny)
		reqPassSync := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fast","input":"run python","tools":[{"type":"code_interpreter"}]}`))
		reqPassSync = reqPassSync.WithContext(ctxWithVK(reqPassSync.Context(), vkA))
		recPassSync := httptest.NewRecorder()
		p.HandleResponses(recPassSync, reqPassSync)
		require.Equal(t, http.StatusOK, recPassSync.Code)
		assert.Contains(t, recPassSync.Body.String(), `"resp_native_1"`)
		// Stored + generation recorded
		recGetNative := httptest.NewRecorder()
		reqGetNative := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_native_1", nil)
		reqGetNative = reqGetNative.WithContext(ctxWithVK(reqGetNative.Context(), vkA))
		p.HandleGetResponse(recGetNative, reqGetNative)
		assert.Equal(t, http.StatusOK, recGetNative.Code)

		// Native Responses streaming passthrough (background: true)
		reqPassStream := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"bg stream","background":true,"stream":true}`))
		reqPassStream = reqPassStream.WithContext(ctxWithVK(reqPassStream.Context(), vkA))
		recPassStream := httptest.NewRecorder()
		p.HandleResponses(recPassStream, reqPassStream)
		require.Equal(t, http.StatusOK, recPassStream.Code)
		assert.Contains(t, recPassStream.Body.String(), "resp_native_stream")

		// Native passthrough enforces VK allowlist
		reqPassDeny := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi","tools":[{"type":"shell"}]}`))
		reqPassDeny = reqPassDeny.WithContext(ctxWithVK(reqPassDeny.Context(), vkB))
		recPassDeny := httptest.NewRecorder()
		p.HandleResponses(recPassDeny, reqPassDeny)
		assert.Equal(t, http.StatusForbidden, recPassDeny.Code)

		// Native passthrough enforces pre-call guardrails
		kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
			Name:     "block-bad",
			Keywords: []string{"FORBIDDEN_WORD"},
			Action:   guardrails.ActionBlock,
		})
		require.NoError(t, err)
		p.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail))
		reqPassGuard := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","instructions":"sys","input":"contains FORBIDDEN_WORD","tools":[{"type":"file_search"}]}`))
		reqPassGuard = reqPassGuard.WithContext(ctxWithVK(reqPassGuard.Context(), vkA))
		recPassGuard := httptest.NewRecorder()
		p.HandleResponses(recPassGuard, reqPassGuard)
		assert.Equal(t, http.StatusBadRequest, recPassGuard.Code)
		p.SetGuardrails(nil)

		// 6. Streamed Responses records generation + flat mid-stream error frame
		reqRespStream := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude-3-5-sonnet","input":"hello stream","stream":true}`))
		reqRespStream = reqRespStream.WithContext(ctxWithVK(reqRespStream.Context(), vkA))
		recRespStream := httptest.NewRecorder()
		p.HandleResponses(recRespStream, reqRespStream)
		require.Equal(t, http.StatusOK, recRespStream.Code)
		assert.Contains(t, recRespStream.Body.String(), "event: response.completed")

		// Flat error frame with real translator
		recFlatErr := httptest.NewRecorder()
		rSink := &responsesStreamSink{
			w:          recFlatErr,
			flusher:    recFlatErr,
			translator: protocol.NewResponsesStreamTranslator("resp_e1", "gpt-4o"),
		}
		rSink.WriteMidStreamError(&provider.HTTPStatusError{StatusCode: 400, Code: "context_length_exceeded", Message: "too many tokens"})
		assert.Contains(t, recFlatErr.Body.String(), `"type":"error"`)
		assert.Contains(t, recFlatErr.Body.String(), `"code":"context_length_exceeded"`)
	})
}

func TestA3_OpenAIExtendedEndpoints(t *testing.T) {
	t.Run("DeleteModelAuthorizationAndDelegation", func(t *testing.T) {
		ep := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		p := newA3TestProxy(t, &config.Config{
			OgemApiKey:           "master-key",
			EnableVirtualKeys:    true,
			AllowUnauthenticated: false,
			RetryInterval:        "1m",
			PingInterval:         "0",
		}, map[provider.AiEndpoint][]string{ep: {"ft:gpt-4o:acme:1"}})

		// Anon denied when auth enabled
		recAnon := httptest.NewRecorder()
		p.HandleDeleteModel(recAnon, httptest.NewRequest(http.MethodDelete, "/v1/models/ft:gpt-4o:acme:1", nil))
		assert.Equal(t, http.StatusForbidden, recAnon.Code)

		// VK denied for disallowed model
		vk := &auth.VirtualKey{ID: "vk-1", IsActive: true, Models: []string{"ft:gpt-4o:acme:1"}}
		reqDeny := httptest.NewRequest(http.MethodDelete, "/v1/models/ft:other", nil)
		reqDeny = reqDeny.WithContext(ctxWithVK(reqDeny.Context(), vk))
		recDeny := httptest.NewRecorder()
		p.HandleDeleteModel(recDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, recDeny.Code)

		// VK allowed
		reqOK := httptest.NewRequest(http.MethodDelete, "/v1/models/openai/ft:gpt-4o:acme:1", nil)
		reqOK = reqOK.WithContext(ctxWithMaster(reqOK.Context()))
		recOK := httptest.NewRecorder()
		p.HandleDeleteModel(recOK, reqOK)
		require.Equal(t, http.StatusOK, recOK.Code)
		assert.Contains(t, recOK.Body.String(), `"deleted":true`)
		assert.Equal(t, "ft:gpt-4o:acme:1", ep.lastDeletedModel)

		// 405 & 400
		rec405 := httptest.NewRecorder()
		p.HandleDeleteModel(rec405, httptest.NewRequest(http.MethodGet, "/v1/models/x", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec405.Code)
		rec400 := httptest.NewRecorder()
		p.HandleDeleteModel(rec400, httptest.NewRequest(http.MethodDelete, "/v1/models/", nil))
		assert.Equal(t, http.StatusBadRequest, rec400.Code)

		// Upstream error & 503 when no ModelDeleteEndpoint
		ep.deleteModelFn = func(context.Context, string) error {
			return &provider.HTTPStatusError{StatusCode: 404, Message: "not found"}
		}
		req404 := httptest.NewRequest(http.MethodDelete, "/v1/models/ft:missing", nil)
		req404 = req404.WithContext(ctxWithMaster(req404.Context()))
		rec404 := httptest.NewRecorder()
		p.HandleDeleteModel(rec404, req404)
		assert.Equal(t, http.StatusNotFound, rec404.Code)

		pNoDel := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{
			&a3ChatOnlyEndpoint{providerName: "claude", regionName: "claude"}: {"claude-3-5-sonnet"},
		})
		rec503 := httptest.NewRecorder()
		pNoDel.HandleDeleteModel(rec503, httptest.NewRequest(http.MethodDelete, "/v1/models/x", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec503.Code)
	})

	t.Run("FilesListQueryParamsAndFineTuningExtendedSubEndpoints", func(t *testing.T) {
		ep := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		p := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{ep: {"gpt-4o"}})

		// Upload two files with distinct purposes and query with ?purpose=&limit=&order=&after=
		for _, spec := range []struct{ name, purpose string }{
			{"a.jsonl", "fine-tune"},
			{"b.jsonl", "fine-tune"},
			{"c.jsonl", "batch"},
		} {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("purpose", spec.purpose)
			fw, _ := mw.CreateFormFile("file", spec.name)
			_, _ = fw.Write([]byte(`{"messages":[]}` + "\n"))
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/v1/files", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req = req.WithContext(ctxWithMaster(req.Context()))
			rec := httptest.NewRecorder()
			p.HandleFilesUpload(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
		}

		reqList := httptest.NewRequest(http.MethodGet, "/v1/files?purpose=fine-tune&limit=1&order=asc", nil)
		reqList = reqList.WithContext(ctxWithMaster(reqList.Context()))
		recList := httptest.NewRecorder()
		p.HandleFilesList(recList, reqList)
		require.Equal(t, http.StatusOK, recList.Code)
		var fileList struct {
			Data []openai.File `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &fileList))
		require.Len(t, fileList.Data, 1)
		assert.Equal(t, "fine-tune", fileList.Data[0].Purpose)

		// Bad limit / order returns 400
		recBadLim := httptest.NewRecorder()
		p.HandleFilesList(recBadLim, httptest.NewRequest(http.MethodGet, "/v1/files?limit=0", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusBadRequest, recBadLim.Code)
		recBadOrd := httptest.NewRecorder()
		p.HandleFilesList(recBadOrd, httptest.NewRequest(http.MethodGet, "/v1/files?order=sideways", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusBadRequest, recBadOrd.Code)

		// Exact segment 404 rejection on files / batches / fine_tuning
		recFileStray := httptest.NewRecorder()
		p.HandleFilesRetrieve(recFileStray, httptest.NewRequest(http.MethodGet, "/v1/files/file-1/stray", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusNotFound, recFileStray.Code)
		recBatchStray := httptest.NewRecorder()
		p.HandleBatchesGet(recBatchStray, httptest.NewRequest(http.MethodGet, "/v1/batches/batch-1/stray", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusNotFound, recBatchStray.Code)

		// Fine-tuning extended sub-endpoints with tenant ownership
		vkA := &auth.VirtualKey{ID: "vk-ft-a", IsActive: true}
		vkB := &auth.VirtualKey{ID: "vk-ft-b", IsActive: true}
		scopeA, ownerA := p.fileScopeAndOwner(ctxWithVK(context.Background(), vkA))
		p.getJobOwners().RecordWithOwner("ftjob-1", scopeA, ownerA)

		// Events, checkpoints, pause, resume by owner vkA
		recEv := httptest.NewRecorder()
		p.HandleFineTuningJobEvents(recEv, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/ftjob-1/events?after=e0&limit=5", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recEv.Code)
		assert.Contains(t, recEv.Body.String(), "ftevent-1")

		recCk := httptest.NewRecorder()
		p.HandleFineTuningJobCheckpoints(recCk, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/ftjob-1/checkpoints?limit=2", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recCk.Code)
		assert.Contains(t, recCk.Body.String(), "ftckpt-1")

		recPause := httptest.NewRecorder()
		p.HandleFineTuningJobPause(recPause, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/ftjob-1/pause", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recPause.Code)
		assert.Contains(t, recPause.Body.String(), `"paused"`)

		recResume := httptest.NewRecorder()
		p.HandleFineTuningJobResume(recResume, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/ftjob-1/resume", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recResume.Code)
		assert.Contains(t, recResume.Body.String(), `"running"`)

		// Cross-tenant vkB gets 404
		recCross := httptest.NewRecorder()
		p.HandleFineTuningJobEvents(recCross, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/ftjob-1/events", nil).WithContext(ctxWithVK(context.Background(), vkB)))
		assert.Equal(t, http.StatusNotFound, recCross.Code)

		// 405, stray path 404, empty ID 400, upstream error
		recFT405 := httptest.NewRecorder()
		p.HandleFineTuningJobEvents(recFT405, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/ftjob-1/events", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		assert.Equal(t, http.StatusMethodNotAllowed, recFT405.Code)
		recFT404 := httptest.NewRecorder()
		p.HandleFineTuningJobEvents(recFT404, httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/ftjob-1/events/extra", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		assert.Equal(t, http.StatusNotFound, recFT404.Code)

		ep.ftPauseFn = func(context.Context, string) (*openai.FineTuningJob, error) {
			return nil, context.DeadlineExceeded
		}
		recFTTO := httptest.NewRecorder()
		p.HandleFineTuningJobPause(recFTTO, httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/ftjob-1/pause", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		assert.Equal(t, http.StatusRequestTimeout, recFTTO.Code)
	})

	t.Run("RealtimeRESTAndSubprotocolAuth", func(t *testing.T) {
		ep := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		p := newA3TestProxy(t, &config.Config{
			OgemApiKey:           "secret-rt-key",
			AllowUnauthenticated: false,
			RetryInterval:        "1m",
			PingInterval:         "0",
		}, map[provider.AiEndpoint][]string{ep: {"gpt-4o-realtime-preview"}})

		for _, sub := range []string{"client_secrets", "sessions", "transcription_sessions", "calls"} {
			body := `{"session":{"model":"gpt-4o-realtime-preview"}}`
			req := httptest.NewRequest(http.MethodPost, "/v1/realtime/"+sub, strings.NewReader(body))
			req = req.WithContext(ctxWithMaster(req.Context()))
			rec := httptest.NewRecorder()
			p.HandleRealtimeREST(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, sub)
			assert.Contains(t, rec.Body.String(), sub)
		}

		// VK disallowed model on Realtime REST
		vk := mustCreateVK(t, p, "vk-rt", []string{"other"})
		reqDeny := httptest.NewRequest(http.MethodPost, "/v1/realtime/sessions", strings.NewReader(`{"model":"gpt-4o-realtime-preview"}`))
		reqDeny = reqDeny.WithContext(ctxWithVK(reqDeny.Context(), vk))
		recDeny := httptest.NewRecorder()
		p.HandleRealtimeREST(recDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, recDeny.Code)

		// Invalid subpath 404 & 405
		rec404 := httptest.NewRecorder()
		p.HandleRealtimeREST(rec404, httptest.NewRequest(http.MethodPost, "/v1/realtime/unknown", nil))
		assert.Equal(t, http.StatusNotFound, rec404.Code)
		rec405 := httptest.NewRecorder()
		p.HandleRealtimeREST(rec405, httptest.NewRequest(http.MethodGet, "/v1/realtime/sessions", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec405.Code)

		// Browser WS Sec-WebSocket-Protocol: openai-insecure-api-key.<token> authentication
		var forwardedProto string
		called := false
		wrapped := p.HandleRealtimeAuthentication(func(w http.ResponseWriter, r *http.Request) {
			called = true
			forwardedProto = r.Header.Get("Sec-WebSocket-Protocol")
			w.WriteHeader(http.StatusOK)
		})
		reqWS := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-4o-realtime-preview", nil)
		reqWS.Header.Set("Sec-WebSocket-Protocol", "realtime, openai-insecure-api-key.secret-rt-key, openai-beta.realtime-v1")
		recWS := httptest.NewRecorder()
		wrapped(recWS, reqWS)
		require.Equal(t, http.StatusOK, recWS.Code)
		assert.True(t, called)
		assert.NotContains(t, forwardedProto, "openai-insecure-api-key")
		assert.Contains(t, forwardedProto, "realtime")

		// Invalid key in subprotocol rejected with 401
		reqWSBad := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		reqWSBad.Header.Set("Sec-WebSocket-Protocol", "openai-insecure-api-key.wrong-key")
		recWSBad := httptest.NewRecorder()
		wrapped(recWSBad, reqWSBad)
		assert.Equal(t, http.StatusUnauthorized, recWSBad.Code)
	})

	t.Run("ImageEditsArrayAudioRawBodySpeechSSEModerationsMultimodalAnd405s", func(t *testing.T) {
		ep := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		p := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{
			ep: {"gpt-image-1", "whisper-1", "gpt-4o-mini-tts", "omni-moderation-latest"},
		})

		// Images edits with image[] (2 images) + extended fields
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", "gpt-image-1")
		_ = mw.WriteField("prompt", "merge both")
		_ = mw.WriteField("background", "transparent")
		_ = mw.WriteField("quality", "high")
		_ = mw.WriteField("input_fidelity", "high")
		_ = mw.WriteField("output_format", "webp")
		_ = mw.WriteField("output_compression", "85")
		f1, _ := mw.CreateFormFile("image[]", "one.png")
		_, _ = f1.Write([]byte("img1-bytes"))
		f2, _ := mw.CreateFormFile("image[]", "two.png")
		_, _ = f2.Write([]byte("img2-bytes"))
		_ = mw.Close()

		reqEdit := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
		reqEdit.Header.Set("Content-Type", mw.FormDataContentType())
		recEdit := httptest.NewRecorder()
		p.HandleImageEdits(recEdit, reqEdit)
		require.Equal(t, http.StatusOK, recEdit.Code)
		require.NotNil(t, ep.lastImageEditReq)
		assert.Equal(t, "one.png", ep.lastImageEditReq.ImageFilename)
		require.Len(t, ep.lastImageEditReq.AdditionalImages, 1)
		assert.Equal(t, "two.png", ep.lastImageEditReq.AdditionalImageNames[0])
		require.NotNil(t, ep.lastImageEditReq.Background)
		assert.Equal(t, "transparent", *ep.lastImageEditReq.Background)
		require.NotNil(t, ep.lastImageEditReq.OutputCompression)
		assert.Equal(t, int32(85), *ep.lastImageEditReq.OutputCompression)

		// Audio transcriptions with RawBody (srt) + timestamp_granularities[] + include[] + chunking_strategy
		ep.transcribeFn = func(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
			return &openai.AudioTranscriptionResponse{
				RawBody:     []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"),
				ContentType: "",
			}, nil
		}
		var abuf bytes.Buffer
		amw := multipart.NewWriter(&abuf)
		_ = amw.WriteField("model", "whisper-1")
		_ = amw.WriteField("response_format", "srt")
		_ = amw.WriteField("timestamp_granularities[]", "word")
		_ = amw.WriteField("include[]", "logprobs")
		_ = amw.WriteField("chunking_strategy", `"auto"`)
		af, _ := amw.CreateFormFile("file", "clip.mp3")
		_, _ = af.Write([]byte("mp3"))
		_ = amw.Close()
		reqTr := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &abuf)
		reqTr.Header.Set("Content-Type", amw.FormDataContentType())
		recTr := httptest.NewRecorder()
		p.HandleAudioTranscriptions(recTr, reqTr)
		require.Equal(t, http.StatusOK, recTr.Code)
		assert.Contains(t, recTr.Header().Get("Content-Type"), "text/plain")
		assert.Contains(t, recTr.Body.String(), "00:00:00,000")
		assert.Equal(t, []string{"word"}, ep.lastAudioTrans.TimestampGranularities)
		assert.Equal(t, []string{"logprobs"}, ep.lastAudioTrans.Include)
		assert.Equal(t, `"auto"`, ep.lastAudioTrans.ChunkingStrategy)

		// Audio translations omits model -> defaults to whisper-1 & writes RawBody for vtt
		ep.translateFn = func(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
			return &openai.AudioTranslationResponse{RawBody: []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nHi\n")}, nil
		}
		var tbuf bytes.Buffer
		tmw := multipart.NewWriter(&tbuf)
		_ = tmw.WriteField("response_format", "vtt")
		tf, _ := tmw.CreateFormFile("file", "clip.mp3")
		_, _ = tf.Write([]byte("mp3"))
		_ = tmw.Close()
		reqTl := httptest.NewRequest(http.MethodPost, "/v1/audio/translations", &tbuf)
		reqTl.Header.Set("Content-Type", tmw.FormDataContentType())
		recTl := httptest.NewRecorder()
		p.HandleAudioTranslations(recTl, reqTl)
		require.Equal(t, http.StatusOK, recTl.Code)
		assert.Equal(t, "whisper-1", ep.lastAudioTransl.Model)
		assert.Contains(t, recTl.Header().Get("Content-Type"), "text/vtt")
		assert.Contains(t, recTl.Body.String(), "WEBVTT")

		// Audio speech stream_format: sse -> Content-Type: text/event-stream
		recSp := httptest.NewRecorder()
		p.HandleAudioSpeech(recSp, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"gpt-4o-mini-tts","input":"hi","voice":"alloy","stream_format":"sse"}`)))
		require.Equal(t, http.StatusOK, recSp.Code)
		assert.Equal(t, "text/event-stream", recSp.Header().Get("Content-Type"))

		// Moderations multimodal input
		recMod := httptest.NewRecorder()
		p.HandleModerations(recMod, httptest.NewRequest(http.MethodPost, "/v1/moderations", strings.NewReader(`{"model":"omni-moderation-latest","input":[{"type":"text","text":"safe text"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}`)))
		require.Equal(t, http.StatusOK, recMod.Code)
		assert.Len(t, ep.lastModReq.MultiModalInput, 2)

		// 405 guards on POST-only endpoints
		for _, fn := range []http.HandlerFunc{
			p.HandleChatCompletions, p.HandleEmbeddings, p.HandleImages,
			p.HandleImageEdits, p.HandleAudioTranscriptions, p.HandleAudioTranslations,
			p.HandleAudioSpeech, p.HandleModerations, p.HandleCostEstimate,
		} {
			rec := httptest.NewRecorder()
			fn(rec, httptest.NewRequest(http.MethodGet, "/v1/test", nil))
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		}
		assert.Equal(t, "text/plain; charset=utf-8", defaultAudioResponseContentType(a3StrPtr("text")))
		assert.Equal(t, "application/json", defaultAudioResponseContentType(a3StrPtr("verbose_json")))
	})
}

func TestA3_AnthropicCompleteness(t *testing.T) {
	claudeEP := &a3MegaEndpoint{providerName: "claude", regionName: "claude"}
	chatOnlyEP := &a3ChatOnlyEndpoint{providerName: "openai", regionName: "openai"}
	p := newA3TestProxy(t, &config.Config{
		AllowUnauthenticated: true,
		ModelAliases:         map[string]string{"sonnet": "claude-3-5-sonnet"},
		RetryInterval:        "1m",
		PingInterval:         "0",
	}, map[provider.AiEndpoint][]string{
		claudeEP:   {"claude-3-5-sonnet", "claude-3-7-sonnet"},
		chatOnlyEP: {"gpt-4o"},
	})

	t.Run("MessagesHeadersDeferredMessageStartAndZeroChunkFinish", func(t *testing.T) {
		// Sync: anthropic-beta (multi-value) + anthropic-version forwarded + request-id header set
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Add("anthropic-beta", "prompt-caching-2024-07-31")
		req.Header.Add("anthropic-beta", "extended-thinking-2025-01-24")
		req.Header.Set("anthropic-version", "2023-06-01")
		req = req.WithContext(context.WithValue(req.Context(), requestIDContextKey{}, "req_anth_1"))
		rec := httptest.NewRecorder()
		p.HandleMessages(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "req_anth_1", rec.Header().Get("request-id"))
		assert.Equal(t, "prompt-caching-2024-07-31,extended-thinking-2025-01-24", claudeEP.lastChatReq.AnthropicBeta)
		assert.Equal(t, "2023-06-01", claudeEP.lastChatReq.AnthropicVersion)

		// Stream: deferred message_start carries real upstream ID + ping frame
		claudeEP.streamFn = func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
			ch := make(chan *openai.ChatCompletionStreamResponse, 2)
			errCh := make(chan error, 1)
			txt, fin := "Hello", "stop"
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "msg_upstream_real_99",
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &txt}}},
				Usage:   &openai.Usage{PromptTokens: 77, CompletionTokens: 1, TotalTokens: 78},
			}
			ch <- &openai.ChatCompletionStreamResponse{
				Id:      "msg_upstream_real_99",
				Model:   req.Model,
				Choices: []openai.ChoiceDelta{{Index: 0, FinishReason: &fin}},
			}
			close(ch)
			close(errCh)
			return ch, errCh
		}
		reqStr := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		recStr := httptest.NewRecorder()
		p.HandleMessages(recStr, reqStr)
		require.Equal(t, http.StatusOK, recStr.Code)
		assert.Contains(t, recStr.Body.String(), `"id":"msg_upstream_real_99"`)
		assert.Contains(t, recStr.Body.String(), "event: ping")

		// Zero-chunk stream fallback emits message_start in WriteFinish
		recZero := httptest.NewRecorder()
		zSink := &anthropicStreamSink{
			w:          recZero,
			flusher:    recZero,
			translator: protocol.NewAnthropicStreamTranslator("", "claude-3-5-sonnet", 10),
		}
		require.NoError(t, zSink.WriteStart(executionMeta{}))
		require.NoError(t, zSink.WriteFinish())
		assert.Contains(t, recZero.Body.String(), "event: message_start")
		assert.Contains(t, recZero.Body.String(), "event: message_stop")
	})

	t.Run("MessagesCountTokensAllowlistAndNativeDelegation", func(t *testing.T) {
		vk := mustCreateVK(t, p, "vk-anth", []string{"sonnet", "claude-3-5-sonnet", "gpt-4o"})

		// Native delegation with model alias rewrite & beta header
		reqNat := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"sonnet","messages":[{"role":"user","content":"hi"}]}`))
		reqNat.Header.Set("anthropic-beta", "token-counting-2024-11-01")
		reqNat = reqNat.WithContext(ctxWithVK(reqNat.Context(), vk))
		recNat := httptest.NewRecorder()
		p.HandleMessagesCountTokens(recNat, reqNat)
		require.Equal(t, http.StatusOK, recNat.Code)
		assert.Contains(t, recNat.Body.String(), `"input_tokens":42`)
		assert.Equal(t, "token-counting-2024-11-01", claudeEP.lastBetaHeader)

		// Local fallback for non-Anthropic backend
		reqLoc := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello world"}]}`))
		reqLoc = reqLoc.WithContext(ctxWithVK(reqLoc.Context(), vk))
		recLoc := httptest.NewRecorder()
		p.HandleMessagesCountTokens(recLoc, reqLoc)
		require.Equal(t, http.StatusOK, recLoc.Code)
		assert.Contains(t, recLoc.Body.String(), `"input_tokens":`)

		// VK forbidden
		reqDeny := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-3-7-sonnet","messages":[{"role":"user","content":"hi"}]}`))
		reqDeny = reqDeny.WithContext(ctxWithVK(reqDeny.Context(), vk))
		recDeny := httptest.NewRecorder()
		p.HandleMessagesCountTokens(recDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, recDeny.Code)

		// Upstream error on native token counter
		claudeEP.countAnthropicFn = func(context.Context, []byte, string) (int32, error) {
			return 0, &provider.HTTPStatusError{StatusCode: 529, Message: "overloaded"}
		}
		recErr := httptest.NewRecorder()
		p.HandleMessagesCountTokens(recErr, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"hi"}]}`)))
		assert.Equal(t, 529, recErr.Code)
		claudeEP.countAnthropicFn = nil
	})

	t.Run("AnthropicMessageBatchesLifecycleAndTenantIsolation", func(t *testing.T) {
		vkA := mustCreateVK(t, p, "vk-ba", []string{"claude-3-5-sonnet"})
		vkB := mustCreateVK(t, p, "vk-bb", []string{"claude-3-5-sonnet"})

		// Create
		reqC := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[{"custom_id":"r1","params":{"model":"claude-3-5-sonnet"}}]}`))
		reqC = reqC.WithContext(ctxWithVK(reqC.Context(), vkA))
		recC := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recC, reqC)
		require.Equal(t, http.StatusOK, recC.Code)
		assert.Contains(t, recC.Body.String(), "msgbatch_1")

		// Create with empty requests -> 400, disallowed model -> 403
		recEmpty := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recEmpty, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[]}`)).WithContext(ctxWithVK(context.Background(), vkA)))
		assert.Equal(t, http.StatusBadRequest, recEmpty.Code)
		recDis := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recDis, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[{"custom_id":"r1","params":{"model":"gpt-4o"}}]}`)).WithContext(ctxWithVK(context.Background(), vkA)))
		assert.Equal(t, http.StatusForbidden, recDis.Code)

		// List: vkA sees only msgbatch_1 (not msgbatch_other); master sees all
		recListA := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchList(recListA, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recListA.Code)
		assert.Contains(t, recListA.Body.String(), "msgbatch_1")
		assert.NotContains(t, recListA.Body.String(), "msgbatch_other")

		recListM := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchList(recListM, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil).WithContext(ctxWithMaster(context.Background())))
		require.Equal(t, http.StatusOK, recListM.Code)
		assert.Contains(t, recListM.Body.String(), "msgbatch_other")

		// Get / Cancel / Results / Delete by owner vkA
		recGet := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchGet(recGet, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/msgbatch_1", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recGet.Code)

		recCan := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCancel(recCan, httptest.NewRequest(http.MethodPost, "/v1/messages/batches/msgbatch_1/cancel", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recCan.Code)
		assert.Contains(t, recCan.Body.String(), "canceling")

		recRes := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchResults(recRes, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/msgbatch_1/results", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recRes.Code)
		assert.Equal(t, "application/x-jsonl", recRes.Header().Get("Content-Type"))
		assert.Contains(t, recRes.Body.String(), `"custom_id":"req-1"`)

		recDel := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchDelete(recDel, httptest.NewRequest(http.MethodDelete, "/v1/messages/batches/msgbatch_1", nil).WithContext(ctxWithVK(context.Background(), vkA)))
		require.Equal(t, http.StatusOK, recDel.Code)
		assert.Contains(t, recDel.Body.String(), "message_batch_deleted")

		// Cross-tenant vkB gets 404 on get & results
		recB := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchGet(recB, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/msgbatch_1", nil).WithContext(ctxWithVK(context.Background(), vkB)))
		assert.Equal(t, http.StatusNotFound, recB.Code)
		recResB := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchResults(recResB, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/msgbatch_1/results", nil).WithContext(ctxWithVK(context.Background(), vkB)))
		assert.Equal(t, http.StatusNotFound, recResB.Code)

		// Invalid method/path checks
		recM405 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recM405, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recM405.Code)
		recB404 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchGet(recB404, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/a/b", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusNotFound, recB404.Code)
		recB400 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchResults(recB400, httptest.NewRequest(http.MethodGet, "/v1/messages/batches//results", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusBadRequest, recB400.Code)
	})

	t.Run("AnthropicFormatModelsListPaginationAndGetModel", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models?limit=1", nil)
		req.Header.Set("anthropic-version", "2023-06-01")
		rec := httptest.NewRecorder()
		p.HandleListModels(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var page1 struct {
			Data    []anthropicModelInfo `json:"data"`
			FirstID *string              `json:"first_id"`
			LastID  *string              `json:"last_id"`
			HasMore bool                 `json:"has_more"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page1))
		require.Len(t, page1.Data, 1)
		assert.Equal(t, "model", page1.Data[0].Type)
		assert.True(t, page1.HasMore)
		require.NotNil(t, page1.LastID)

		// Paginate with after_id & before_id
		req2 := httptest.NewRequest(http.MethodGet, "/v1/models?after_id="+*page1.LastID+"&limit=2", nil)
		req2.Header.Set("anthropic-version", "2023-06-01")
		rec2 := httptest.NewRecorder()
		p.HandleListModels(rec2, req2)
		require.Equal(t, http.StatusOK, rec2.Code)

		req3 := httptest.NewRequest(http.MethodGet, "/v1/models?before_id=gpt-4o&limit=2", nil)
		req3.Header.Set("anthropic-version", "2023-06-01")
		rec3 := httptest.NewRecorder()
		p.HandleListModels(rec3, req3)
		require.Equal(t, http.StatusOK, rec3.Code)

		// Invalid limit returns Anthropic error envelope
		reqBad := httptest.NewRequest(http.MethodGet, "/v1/models?limit=0", nil)
		reqBad.Header.Set("anthropic-version", "2023-06-01")
		recBad := httptest.NewRecorder()
		p.HandleListModels(recBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, recBad.Code)
		assert.Contains(t, recBad.Body.String(), `"type":"error"`)

		// GET /v1/models/{id} Anthropic format + 404 Anthropic error
		reqGet := httptest.NewRequest(http.MethodGet, "/v1/models/claude-3-5-sonnet", nil)
		reqGet.Header.Set("anthropic-version", "2023-06-01")
		recGet := httptest.NewRecorder()
		p.HandleGetModel(recGet, reqGet)
		require.Equal(t, http.StatusOK, recGet.Code)
		assert.Contains(t, recGet.Body.String(), `"display_name":"claude-3-5-sonnet"`)

		req404 := httptest.NewRequest(http.MethodGet, "/v1/models/no-such-model", nil)
		req404.Header.Set("anthropic-version", "2023-06-01")
		rec404 := httptest.NewRecorder()
		p.HandleGetModel(rec404, req404)
		assert.Equal(t, http.StatusNotFound, rec404.Code)
		assert.Contains(t, rec404.Body.String(), `"type":"error"`)
	})
}

func TestA3_GeminiCompleteness(t *testing.T) {
	ep := &a3MegaEndpoint{providerName: "studio", regionName: "studio"}
	p := newA3TestProxy(t, &config.Config{
		OgemApiKey:           "gem-secret",
		AllowUnauthenticated: false,
		RetryInterval:        "1m",
		PingInterval:         "0",
	}, map[provider.AiEndpoint][]string{
		ep: {"gemini-2.5-flash", "text-embedding-004", "imagen-3.0-generate-002"},
	})

	t.Run("GetModelListPaginationAndSupportedMethods", func(t *testing.T) {
		recList := httptest.NewRecorder()
		p.HandleGeminiListModels(recList, httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2", nil))
		require.Equal(t, http.StatusOK, recList.Code)
		var list1 protocol.GeminiModelListResponse
		require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &list1))
		require.Len(t, list1.Models, 2)
		assert.Equal(t, "2", list1.NextPageToken)

		recList2 := httptest.NewRecorder()
		p.HandleGeminiListModels(recList2, httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=2&pageToken=2", nil))
		require.Equal(t, http.StatusOK, recList2.Code)
		var list2 protocol.GeminiModelListResponse
		require.NoError(t, json.Unmarshal(recList2.Body.Bytes(), &list2))
		require.Len(t, list2.Models, 1)
		assert.Empty(t, list2.NextPageToken)

		// Bad pageSize/pageToken
		recBadPS := httptest.NewRecorder()
		p.HandleGeminiListModels(recBadPS, httptest.NewRequest(http.MethodGet, "/v1beta/models?pageSize=0", nil))
		assert.Equal(t, http.StatusBadRequest, recBadPS.Code)
		recBadPT := httptest.NewRecorder()
		p.HandleGeminiListModels(recBadPT, httptest.NewRequest(http.MethodGet, "/v1beta/models?pageToken=-1", nil))
		assert.Equal(t, http.StatusBadRequest, recBadPT.Code)

		// GET /v1beta/models/{model}
		recGet := httptest.NewRecorder()
		p.HandleGeminiModelAction(recGet, httptest.NewRequest(http.MethodGet, "/v1beta/models/text-embedding-004", nil))
		require.Equal(t, http.StatusOK, recGet.Code)
		assert.Contains(t, recGet.Body.String(), `"embedContent"`)

		recGetImg := httptest.NewRecorder()
		p.HandleGeminiModelAction(recGetImg, httptest.NewRequest(http.MethodGet, "/v1beta/models/imagen-3.0-generate-002", nil))
		require.Equal(t, http.StatusOK, recGetImg.Code)
		assert.Contains(t, recGetImg.Body.String(), `"predict"`)

		// VK denied on GET model -> 404
		vk := &auth.VirtualKey{ID: "vk-g", IsActive: true, Models: []string{"gemini-2.5-flash"}}
		recVK404 := httptest.NewRecorder()
		p.HandleGeminiModelAction(recVK404, httptest.NewRequest(http.MethodGet, "/v1beta/models/imagen-3.0-generate-002", nil).WithContext(ctxWithVK(context.Background(), vk)))
		assert.Equal(t, http.StatusNotFound, recVK404.Code)

		// Invalid bare model path -> 400; GET with :action -> 405
		recBadPath := httptest.NewRecorder()
		p.HandleGeminiModelAction(recBadPath, httptest.NewRequest(http.MethodGet, "/v1beta/models/../etc", nil))
		assert.Equal(t, http.StatusBadRequest, recBadPath.Code)
		rec405 := httptest.NewRecorder()
		p.HandleGeminiModelAction(rec405, httptest.NewRequest(http.MethodGet, "/v1beta/models/gemini-2.5-flash:generateContent", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec405.Code)
	})

	t.Run("EmbedBatchEmbedPredictCountTokensAllowlistAndStableV1", func(t *testing.T) {
		// :embedContent
		recEmb := httptest.NewRecorder()
		p.HandleGeminiModelAction(recEmb, httptest.NewRequest(http.MethodPost, "/v1beta/models/text-embedding-004:embedContent", strings.NewReader(`{"content":{"parts":[{"text":"hello"}]}}`)))
		require.Equal(t, http.StatusOK, recEmb.Code)
		assert.Contains(t, recEmb.Body.String(), `"embedding"`)

		// :batchEmbedContents via stable /v1/models/... path
		recBatch := httptest.NewRecorder()
		p.HandleGeminiModelAction(recBatch, httptest.NewRequest(http.MethodPost, "/v1/models/text-embedding-004:batchEmbedContents", strings.NewReader(`{"requests":[{"model":"models/text-embedding-004","content":{"parts":[{"text":"a"}]}},{"model":"models/text-embedding-004","content":{"parts":[{"text":"b"}]}}]}`)))
		require.Equal(t, http.StatusOK, recBatch.Code)
		assert.Contains(t, recBatch.Body.String(), `"embeddings"`)

		// :predict
		recPred := httptest.NewRecorder()
		p.HandleGeminiModelAction(recPred, httptest.NewRequest(http.MethodPost, "/v1beta/models/imagen-3.0-generate-002:predict", strings.NewReader(`{"instances":[{"prompt":"a sunset"}]}`)))
		require.Equal(t, http.StatusOK, recPred.Code)
		assert.Contains(t, recPred.Body.String(), `"predictions"`)

		// :countTokens enforces virtual-key allowlist
		vk := mustCreateVK(t, p, "vk-g2", []string{"other"})
		recDeny := httptest.NewRecorder()
		p.HandleGeminiModelAction(recDeny, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)).WithContext(ctxWithVK(context.Background(), vk)))
		assert.Equal(t, http.StatusForbidden, recDeny.Code)
	})

	t.Run("StreamGenerateContentSSEvsJSONArrayAndMidStreamError", func(t *testing.T) {
		body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

		// Default (no alt) -> JSON array
		recArr := httptest.NewRecorder()
		p.HandleGeminiModelAction(recArr, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent", strings.NewReader(body)))
		require.Equal(t, http.StatusOK, recArr.Code)
		assert.Equal(t, "application/json", recArr.Header().Get("Content-Type"))
		var arrChunks []map[string]any
		require.NoError(t, json.Unmarshal(recArr.Body.Bytes(), &arrChunks))
		assert.NotEmpty(t, arrChunks)

		// ?alt=sse -> SSE
		recSSE := httptest.NewRecorder()
		p.HandleGeminiModelAction(recSSE, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", strings.NewReader(body)))
		require.Equal(t, http.StatusOK, recSSE.Code)
		assert.Equal(t, "text/event-stream", recSSE.Header().Get("Content-Type"))
		assert.Contains(t, recSSE.Body.String(), "data: ")

		// Invalid ?alt=xml -> 400 INVALID_ARGUMENT
		recBadAlt := httptest.NewRecorder()
		p.HandleGeminiModelAction(recBadAlt, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=xml", strings.NewReader(body)))
		assert.Equal(t, http.StatusBadRequest, recBadAlt.Code)
		assert.Contains(t, recBadAlt.Body.String(), "INVALID_ARGUMENT")

		// Mid-stream error uses DefaultGeminiErrorStatus (RESOURCE_EXHAUSTED for 429) in both JSON array and SSE
		recMidJSON := httptest.NewRecorder()
		gSink := &geminiStreamSink{w: recMidJSON, flusher: recMidJSON, translator: protocol.NewGeminiStreamTranslator("gemini-2.5-flash"), sse: false}
		require.NoError(t, gSink.WriteStart(executionMeta{}))
		gSink.WriteMidStreamError(&provider.HTTPStatusError{StatusCode: 429, Message: "quota hit"})
		assert.Contains(t, recMidJSON.Body.String(), `"status":"RESOURCE_EXHAUSTED"`)

		recMidSSE := httptest.NewRecorder()
		gSinkSSE := &geminiStreamSink{w: recMidSSE, flusher: recMidSSE, translator: protocol.NewGeminiStreamTranslator("gemini-2.5-flash"), sse: true}
		gSinkSSE.WriteMidStreamError(&provider.HTTPStatusError{StatusCode: 403, Message: "denied"})
		assert.Contains(t, recMidSSE.Body.String(), `"status":"PERMISSION_DENIED"`)
	})

	t.Run("GeminiAuthTrimsBlankHeaderAndStripsKeyQueryParam", func(t *testing.T) {
		var observedQuery string
		wrapped := p.HandleGeminiAuthentication(func(w http.ResponseWriter, r *http.Request) {
			observedQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse&key=gem-secret", nil)
		req.Header.Set("Authorization", "   ")
		rec := httptest.NewRecorder()
		wrapped(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "alt=sse", observedQuery)
		assert.NotContains(t, observedQuery, "gem-secret")
	})
}

func TestA3_OpenRouterAndLiteLLMDropIn(t *testing.T) {
	orEP := &a3MegaEndpoint{providerName: "openrouter", regionName: "openrouter", zdr: true}
	localEP := &a3MegaEndpoint{providerName: "ollama", regionName: "local", zdr: true}
	p := newA3TestProxy(t, &config.Config{
		OgemApiKey:           "master-or",
		MasterApiKey:         "master-or",
		EnableVirtualKeys:    true,
		AllowUnauthenticated: false,
		ModelAliases:         map[string]string{"embed-alias": "text-embedding-3-small", "fast-chat": "gpt-6.2-sol"},
		Presets: map[string]*config.PresetConfig{
			"helpful": {Model: "gpt-6.2-sol", SystemPrompt: "Be helpful"},
		},
		RetryInterval: "1m",
		PingInterval:  "0",
	}, map[provider.AiEndpoint][]string{
		orEP:    {"gpt-6.2-sol", "text-embedding-3-small", "gpt-image-1", "whisper-1"},
		localEP: {"llama3.2:free"},
	})

	t.Run("OpenRouterKeyModelsCountEndpointsZDRAndEmbeddingModels", func(t *testing.T) {
		budget := 10.0
		maxReqs := int64(60)
		vk := &auth.VirtualKey{
			ID:             "vk-or-1",
			Name:           "app-key",
			IsActive:       true,
			Budget:         &budget,
			BudgetDuration: 30 * 24 * time.Hour,
			MaxRequests:    &maxReqs,
			UsageStats:     &auth.UsageStats{TotalCost: 2.5},
			Models:         []string{"gpt-6.2-sol", "text-embedding-3-small", "llama3.2:free"},
		}

		// /v1/key -> OpenRouter {"data": {...}} envelope
		reqKey := httptest.NewRequest(http.MethodGet, "/v1/key", nil)
		reqKey = reqKey.WithContext(ctxWithVK(reqKey.Context(), vk))
		recKey := httptest.NewRecorder()
		p.HandleAuthKeyInfo(recKey, reqKey)
		require.Equal(t, http.StatusOK, recKey.Code)
		assert.Contains(t, recKey.Body.String(), `"data":{`)
		assert.Contains(t, recKey.Body.String(), `"label":"app-key"`)
		assert.Contains(t, recKey.Body.String(), `"limit_reset":"monthly"`)

		// /v1/auth/key with OpenRouter prefix -> OpenRouter envelope (master)
		reqKeyM := httptest.NewRequest(http.MethodGet, "/v1/auth/key", nil)
		reqKeyM = reqKeyM.WithContext(WithOpenRouterPrefix(ctxWithMaster(reqKeyM.Context())))
		recKeyM := httptest.NewRecorder()
		p.HandleAuthKeyInfo(recKeyM, reqKeyM)
		require.Equal(t, http.StatusOK, recKeyM.Code)
		assert.Contains(t, recKeyM.Body.String(), `"label":"master"`)

		// /api/v1/models (WithOpenRouterPrefix) -> per-token USD decimal strings + filters
		reqModels := httptest.NewRequest(http.MethodGet, "/v1/models?zdr=true&output_modalities=text&supported_parameters=reasoning", nil)
		reqModels = reqModels.WithContext(WithOpenRouterPrefix(ctxWithVK(reqModels.Context(), vk)))
		recModels := httptest.NewRecorder()
		p.HandleListModels(recModels, reqModels)
		require.Equal(t, http.StatusOK, recModels.Code)
		var orModels struct {
			Data []openRouterModelObject `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recModels.Body.Bytes(), &orModels))
		require.NotEmpty(t, orModels.Data)
		assert.NotEmpty(t, orModels.Data[0].Architecture.Modality)
		assert.NotEmpty(t, orModels.Data[0].Pricing.Prompt)

		// GET /v1/models/count
		recCount := httptest.NewRecorder()
		p.HandleModelsCount(recCount, httptest.NewRequest(http.MethodGet, "/v1/models/count?zdr=true", nil).WithContext(ctxWithVK(context.Background(), vk)))
		require.Equal(t, http.StatusOK, recCount.Code)
		assert.Contains(t, recCount.Body.String(), `"count":3`)

		// GET /v1/models/{author}/{slug}/endpoints
		recEPs := httptest.NewRecorder()
		p.HandleModelEndpoints(recEPs, httptest.NewRequest(http.MethodGet, "/v1/models/openrouter/gpt-6.2-sol/endpoints", nil).WithContext(ctxWithVK(context.Background(), vk)))
		require.Equal(t, http.StatusOK, recEPs.Code)
		assert.Contains(t, recEPs.Body.String(), `"provider_name":"openrouter"`)
		assert.Contains(t, recEPs.Body.String(), `"zdr":true`)

		// GET /v1/endpoints/zdr
		recZDR := httptest.NewRecorder()
		p.HandleZDREndpoints(recZDR, httptest.NewRequest(http.MethodGet, "/v1/endpoints/zdr", nil).WithContext(ctxWithVK(context.Background(), vk)))
		require.Equal(t, http.StatusOK, recZDR.Code)
		assert.Contains(t, recZDR.Body.String(), `"provider_name":"openrouter"`)

		// GET /v1/embeddings/models
		recEmb := httptest.NewRecorder()
		p.HandleEmbeddingModels(recEmb, httptest.NewRequest(http.MethodGet, "/v1/embeddings/models", nil).WithContext(ctxWithVK(context.Background(), vk)))
		require.Equal(t, http.StatusOK, recEmb.Code)
		assert.Contains(t, recEmb.Body.String(), "text-embedding-3-small")
		assert.NotContains(t, recEmb.Body.String(), "gpt-6.2-sol")

		// 405 & 404 guards on discovery endpoints
		for _, pair := range []struct {
			fn   http.HandlerFunc
			path string
		}{
			{p.HandleModelsCount, "/v1/models/count"},
			{p.HandleModelEndpoints, "/v1/models/gpt-4o/endpoints"},
			{p.HandleZDREndpoints, "/v1/endpoints/zdr"},
			{p.HandleEmbeddingModels, "/v1/embeddings/models"},
		} {
			rec := httptest.NewRecorder()
			pair.fn(rec, httptest.NewRequest(http.MethodPost, pair.path, nil))
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		}
		assert.Equal(t, "0", formatPerTokenUSDString(0))
		assert.Equal(t, "daily", *formatBudgetResetInterval(&auth.VirtualKey{BudgetDuration: 24 * time.Hour}))
		assert.Equal(t, "weekly", *formatBudgetResetInterval(&auth.VirtualKey{BudgetDuration: 7 * 24 * time.Hour}))
	})

	t.Run("OpenRouterModelsPromotionReasoningPluginsFreeAutoAttributionAndEmbedAlias", func(t *testing.T) {
		// 1. models[] promotion + @preset + reasoning + plugins + exclude reasoning + provider prefs + attribution
		rc := "hidden chain of thought"
		orEP.chatFn = func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			txt := "final answer"
			return &openai.ChatCompletionResponse{
				Id:    "chatcmpl-or-1",
				Model: req.Model,
				Choices: []openai.Choice{{
					Index: 0,
					Message: openai.Message{
						Role:             "assistant",
						Content:          &openai.MessageContent{String: &txt},
						ReasoningContent: &rc,
					},
					FinishReason: "stop",
				}},
				Usage: openai.Usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			}, nil
		}
		body := `{
			"models": ["@preset/helpful", "fast-chat:exacto"],
			"messages": [{"role":"user","content":"search news"}],
			"reasoning": {"effort":"high","max_tokens":2048,"exclude":true},
			"plugins": [{"id":"web","max_results":3},{"id":"context-compression"}],
			"usage": {"include": true},
			"provider": {
				"sort": {"by":"throughput","partition":"model"},
				"require_parameters": true,
				"preferred_min_throughput": {"p50": 50},
				"preferred_max_latency": {"p90": 5.0},
				"max_price": {"prompt": 100, "completion": 100, "image": 1, "request": 1}
			}
		}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("HTTP-Referer", "https://myapp.dev")
		req.Header.Set("X-OpenRouter-Title", "My App")
		req.Header.Set("X-OpenRouter-Categories", "programming")
		req = req.WithContext(ctxWithMaster(req.Context()))

		rec := httptest.NewRecorder()
		AppAttributionMiddleware(http.HandlerFunc(p.HandleChatCompletions)).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp openai.ChatCompletionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Nil(t, resp.Choices[0].Message.ReasoningContent, "exclude:true must strip reasoning_content")
		require.NotNil(t, resp.Usage.Cost)
		assert.Greater(t, *resp.Usage.Cost, 0.0)
		assert.Equal(t, "https://myapp.dev", orEP.lastAttr.Referer)
		assert.Equal(t, "My App", orEP.lastAttr.Title)
		assert.Equal(t, "programming", orEP.lastAttr.Categories)
		assert.NotNil(t, orEP.lastChatReq.WebSearchOptions)
		orEP.chatFn = nil

		// Generation record stores HTTPReferer & AppTitle
		recGen := httptest.NewRecorder()
		p.HandleGetGeneration(recGen, httptest.NewRequest(http.MethodGet, "/v1/generation?id=chatcmpl-or-1", nil).WithContext(ctxWithMaster(context.Background())))
		require.Equal(t, http.StatusOK, recGen.Code)
		assert.Contains(t, recGen.Body.String(), "My App")

		// 2. openrouter/free auto-routes to free/local model
		reqFree := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openrouter/free","messages":[{"role":"user","content":"hi"}]}`))
		reqFree = reqFree.WithContext(ctxWithMaster(reqFree.Context()))
		recFree := httptest.NewRecorder()
		p.HandleChatCompletions(recFree, reqFree)
		require.Equal(t, http.StatusOK, recFree.Code)
		assert.Equal(t, "llama3.2:free", localEP.lastChatReq.Model)

		// 3. generateEmbedding resolves model alias
		recEmb := httptest.NewRecorder()
		p.HandleEmbeddings(recEmb, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"embed-alias","input":"hello"}`)).WithContext(ctxWithMaster(context.Background())))
		require.Equal(t, http.StatusOK, recEmb.Code)
		assert.Equal(t, "text-embedding-3-small", orEP.lastEmbedReq.Model)

		// 4. requiredCapabilitiesForChat coverage
		caps := requiredCapabilitiesForChat(&openai.ChatCompletionRequest{
			Tools:          []openai.Tool{{Type: "function"}},
			ResponseFormat: &openai.ResponseFormat{Type: "json_schema"},
			Reasoning:      &openai.OpenRouterReasoning{Effort: "medium"},
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{
				Parts: []openai.Part{{Type: "image_url", Content: openai.Content{ImageContent: &openai.ImageContent{Url: "https://example.com/a.png"}}}},
			}}},
		})
		require.NotNil(t, caps)
		assert.True(t, caps.Tools && caps.StructuredOutput && caps.Reasoning && caps.Vision)
	})

	t.Run("LiteLLMDropInModelInfoKeyInfoCreateKeySpendCalculateAndTokenCounter", func(t *testing.T) {
		// 1. GET /model/info (chat, embedding, image, audio modes)
		recMI := httptest.NewRecorder()
		p.HandleLiteLLMModelInfo(recMI, httptest.NewRequest(http.MethodGet, "/model/info", nil).WithContext(ctxWithMaster(context.Background())))
		require.Equal(t, http.StatusOK, recMI.Code)
		assert.Contains(t, recMI.Body.String(), `"litellm_params"`)
		assert.Contains(t, recMI.Body.String(), `"embedding"`)
		assert.Contains(t, recMI.Body.String(), `"image_generation"`)
		assert.Contains(t, recMI.Body.String(), `"audio_transcription"`)

		// 2. POST /key/generate (master creates key) + GET /key/info (self + master lookup)
		genBody := `{"key_alias":"team-key","max_budget":25,"duration":"30d","models":["gpt-6.2-sol"],"user_id":"u1","team_id":"t1","metadata":{"env":"prod"}}`
		reqGen := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(genBody))
		reqGen.Header.Set("Authorization", "Bearer master-or")
		recGen := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recGen, reqGen)
		require.Equal(t, http.StatusOK, recGen.Code)
		var genResp struct {
			Key     string `json:"key"`
			TokenID string `json:"token_id"`
		}
		require.NoError(t, json.Unmarshal(recGen.Body.Bytes(), &genResp))
		require.NotEmpty(t, genResp.Key)

		// Non-master rejected on /key/generate
		reqGenUnauth := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(genBody))
		reqGenUnauth.Header.Set("Authorization", "Bearer "+genResp.Key)
		recGenUnauth := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recGenUnauth, reqGenUnauth)
		assert.Equal(t, http.StatusForbidden, recGenUnauth.Code)

		// Master inspects created key via GET /key/info?key=...
		reqKI := httptest.NewRequest(http.MethodGet, "/key/info?key="+genResp.Key, nil)
		reqKI = reqKI.WithContext(ctxWithMaster(reqKI.Context()))
		recKI := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKI, reqKI)
		require.Equal(t, http.StatusOK, recKI.Code)
		assert.Contains(t, recKI.Body.String(), `"key_alias":"team-key"`)

		// VK self-inspects via GET /key/info and gets 403 when querying another key
		vkObj, err := p.authManager.GetKeyByValue(context.Background(), genResp.Key)
		require.NoError(t, err)
		recKISelf := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKISelf, httptest.NewRequest(http.MethodGet, "/key/info", nil).WithContext(ctxWithVK(context.Background(), vkObj)))
		require.Equal(t, http.StatusOK, recKISelf.Code)
		assert.Contains(t, recKISelf.Body.String(), `"key_alias":"team-key"`)

		recKIOther := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKIOther, httptest.NewRequest(http.MethodGet, "/key/info?key=other-key", nil).WithContext(ctxWithVK(context.Background(), vkObj)))
		assert.Equal(t, http.StatusForbidden, recKIOther.Code)

		// Master self-inspects via GET /key/info
		recKIMaster := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKIMaster, httptest.NewRequest(http.MethodGet, "/key/info", nil).WithContext(ctxWithMaster(context.Background())))
		require.Equal(t, http.StatusOK, recKIMaster.Code)
		assert.Contains(t, recKIMaster.Body.String(), `"master"`)

		// Duration parser unit checks
		for _, d := range []string{"10s", "5m", "2h", "3d", "1mo", "1y"} {
			dur, err := parseLiteLLMDuration(d)
			require.NoError(t, err, d)
			assert.Greater(t, dur, time.Duration(0))
		}
		_, err = parseLiteLLMDuration("invalid")
		assert.Error(t, err)

		// 3. POST /spend/calculate (tokens, messages, completion_response)
		recSpend1 := httptest.NewRecorder()
		p.HandleSpendCalculate(recSpend1, httptest.NewRequest(http.MethodPost, "/spend/calculate", strings.NewReader(`{"model":"gpt-4o","prompt_tokens":1000,"completion_tokens":500}`)))
		require.Equal(t, http.StatusOK, recSpend1.Code)
		assert.Contains(t, recSpend1.Body.String(), `"response_cost":`)

		recSpend2 := httptest.NewRecorder()
		p.HandleSpendCalculate(recSpend2, httptest.NewRequest(http.MethodPost, "/spend/calculate", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`)))
		require.Equal(t, http.StatusOK, recSpend2.Code)

		recSpend3 := httptest.NewRecorder()
		p.HandleSpendCalculate(recSpend3, httptest.NewRequest(http.MethodPost, "/spend/calculate", strings.NewReader(`{"completion_response":{"model":"gpt-4o","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}}`)))
		require.Equal(t, http.StatusOK, recSpend3.Code)

		// 4. POST /utils/token_counter (prompt field)
		recTC := httptest.NewRecorder()
		p.HandleCountTokens(recTC, httptest.NewRequest(http.MethodPost, "/utils/token_counter", strings.NewReader(`{"model":"fast-chat","prompt":"hello token counter"}`)))
		require.Equal(t, http.StatusOK, recTC.Code)
		assert.Contains(t, recTC.Body.String(), `"total_tokens":`)
		assert.Contains(t, recTC.Body.String(), `"model_used":"gpt-6.2-sol"`)
		assert.Contains(t, recTC.Body.String(), `"tokenizer_type"`)

		// 5. normalizeRouteTemplate coverage for all new templates
		assert.Equal(t, "/v1/fine_tuning/jobs/{id}/events", normalizeRouteTemplate("/v1/fine_tuning/jobs/ft-1/events"))
		assert.Equal(t, "/v1/fine_tuning/jobs/{id}/checkpoints", normalizeRouteTemplate("/v1/fine_tuning/jobs/ft-1/checkpoints"))
		assert.Equal(t, "/v1/fine_tuning/jobs/{id}/pause", normalizeRouteTemplate("/v1/fine_tuning/jobs/ft-1/pause"))
		assert.Equal(t, "/v1/fine_tuning/jobs/{id}/resume", normalizeRouteTemplate("/v1/fine_tuning/jobs/ft-1/resume"))
		assert.Equal(t, "/v1/responses/input_tokens", normalizeRouteTemplate("/v1/responses/input_tokens"))
		assert.Equal(t, "/v1/responses/compact", normalizeRouteTemplate("/v1/responses/compact"))
		assert.Equal(t, "/v1/responses/{id}/cancel", normalizeRouteTemplate("/v1/responses/resp_1/cancel"))
		assert.Equal(t, "/v1/responses/{id}/input_items", normalizeRouteTemplate("/v1/responses/resp_1/input_items"))
		assert.Equal(t, "/v1/messages/batches/{id}/cancel", normalizeRouteTemplate("/v1/messages/batches/b1/cancel"))
		assert.Equal(t, "/v1/messages/batches/{id}/results", normalizeRouteTemplate("/v1/messages/batches/b1/results"))
		assert.Equal(t, "/v1/messages/batches/{id}", normalizeRouteTemplate("/v1/messages/batches/b1"))
		assert.Equal(t, "/v1/models/count", normalizeRouteTemplate("/v1/models/count"))
		assert.Equal(t, "/v1/models/{id}/endpoints", normalizeRouteTemplate("/v1/models/openai/gpt-4o/endpoints"))
		assert.Equal(t, fmt.Sprintf("/v1/models/%s", "{id}"), normalizeRouteTemplate("/v1/models/gpt-4o"))
	})
}

func TestA3_EdgeCasesAndErrorPaths(t *testing.T) {
	t.Run("ResponsesAndCompletionsErrorBranches", func(t *testing.T) {
		nativeEP := &a3MegaEndpoint{providerName: "openai", regionName: "openai"}
		chatOnlyEP := &a3ChatOnlyEndpoint{providerName: "claude", regionName: "claude"}
		p := newA3TestProxy(t, &config.Config{
			AllowUnauthenticated:     true,
			EnableRateLimiting:       true,
			RateLimitRPM:             120,
			EnablePIIMasking:         true,
			EnableStreamPIIRedaction: true,
			ModelAliases:             map[string]string{"fast": "gpt-6.2-sol"},
			RetryInterval:            "1m",
			PingInterval:             "0",
		}, map[provider.AiEndpoint][]string{
			nativeEP:   {"gpt-6.2-sol"},
			chatOnlyEP: {"claude-3-5-sonnet"},
		})

		// InputTokens error branches: bad body, bad JSON, missing input, alias VK deny
		recIB := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recIB, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", failingReader{err: errors.New("read fail")}))
		assert.Equal(t, http.StatusBadRequest, recIB.Code)

		recIJ := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recIJ, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, recIJ.Code)

		recIM := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recIM, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"model":"gpt-6.2-sol"}`)))
		assert.Equal(t, http.StatusBadRequest, recIM.Code)

		vkAliasOnly := mustCreateVK(t, p, "vk-alias-only", []string{"fast"})
		recIAD := httptest.NewRecorder()
		p.HandleResponsesInputTokens(recIAD, httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(`{"model":"fast","input":"hi"}`)).WithContext(ctxWithVK(context.Background(), vkAliasOnly)))
		assert.Equal(t, http.StatusForbidden, recIAD.Code)

		// Compact error branches: bad body, missing model, alias VK deny, native error, local missing prev_id & missing input
		recCB := httptest.NewRecorder()
		p.HandleResponsesCompact(recCB, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", failingReader{err: errors.New("read fail")}))
		assert.Equal(t, http.StatusBadRequest, recCB.Code)

		recCM := httptest.NewRecorder()
		p.HandleResponsesCompact(recCM, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"input":"hi"}`)))
		assert.Equal(t, http.StatusBadRequest, recCM.Code)

		recCAD := httptest.NewRecorder()
		p.HandleResponsesCompact(recCAD, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"fast","input":"hi"}`)).WithContext(ctxWithVK(context.Background(), vkAliasOnly)))
		assert.Equal(t, http.StatusForbidden, recCAD.Code)

		nativeEP.compactRespFn = func(context.Context, []byte) ([]byte, error) {
			return nil, &provider.HTTPStatusError{StatusCode: 502, Message: "bad gw"}
		}
		recCErr := httptest.NewRecorder()
		p.HandleResponsesCompact(recCErr, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi"}`)))
		assert.Equal(t, http.StatusInternalServerError, recCErr.Code)
		nativeEP.compactRespFn = nil

		recCPrev404 := httptest.NewRecorder()
		p.HandleResponsesCompact(recCPrev404, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"claude-3-5-sonnet","previous_response_id":"resp_none","input":"hi"}`)))
		assert.Equal(t, http.StatusNotFound, recCPrev404.Code)

		recCNoIn := httptest.NewRecorder()
		p.HandleResponsesCompact(recCNoIn, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"claude-3-5-sonnet"}`)))
		assert.Equal(t, http.StatusBadRequest, recCNoIn.Code)

		// Compact local with multi-part input text
		recCParts := httptest.NewRecorder()
		p.HandleResponsesCompact(recCParts, httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"claude-3-5-sonnet","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"part a"},{"type":"input_text","text":" part b"}]}]}`)))
		assert.Equal(t, http.StatusOK, recCParts.Code)

		// Native Responses passthrough error branches: non-flusher, stream error, sync error, zero-usage fallback, alias VK deny
		nf := newNonFlusherRW()
		p.HandleResponses(nf, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","background":true,"stream":true}`)))
		assert.Equal(t, http.StatusInternalServerError, nf.code)

		nativeEP.createRespStrmFn = func(context.Context, []byte) (io.ReadCloser, string, error) {
			return nil, "", &provider.HTTPStatusError{StatusCode: 429, Message: "rl"}
		}
		recPS429 := httptest.NewRecorder()
		p.HandleResponses(recPS429, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","background":true,"stream":true}`)))
		assert.Equal(t, http.StatusTooManyRequests, recPS429.Code)

		// Stream passthrough with zero usage falls back to estTokens
		nativeEP.createRespStrmFn = func(context.Context, []byte) (io.ReadCloser, string, error) {
			return io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_z1\",\"status\":\"completed\"}}\n\n")), "", nil
		}
		recPSZero := httptest.NewRecorder()
		p.HandleResponses(recPSZero, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","background":true,"stream":true}`)))
		assert.Equal(t, http.StatusOK, recPSZero.Code)
		nativeEP.createRespStrmFn = nil

		nativeEP.createRespFn = func(context.Context, []byte) ([]byte, error) {
			return nil, &provider.HTTPStatusError{StatusCode: 400, Code: "invalid_tool", Message: "bad tool"}
		}
		recP400 := httptest.NewRecorder()
		p.HandleResponses(recP400, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","tools":[{"type":"mcp"}]}`)))
		assert.Equal(t, http.StatusBadRequest, recP400.Code)

		nativeEP.createRespFn = func(context.Context, []byte) ([]byte, error) {
			return []byte(`{"id":"resp_z2","status":"completed"}`), nil
		}
		recPZero := httptest.NewRecorder()
		p.HandleResponses(recPZero, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","tools":[{"type":"apply_patch"}]}`)))
		assert.Equal(t, http.StatusOK, recPZero.Code)
		nativeEP.createRespFn = nil

		recPAD := httptest.NewRecorder()
		p.HandleResponses(recPAD, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fast","input":"hi","tools":[{"type":"code_interpreter"}]}`)).WithContext(ctxWithVK(context.Background(), vkAliasOnly)))
		assert.Equal(t, http.StatusForbidden, recPAD.Code)

		// Native completions stream: guardrail block, context canceled, alias VK deny
		kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
			Name:     "out-block",
			Keywords: []string{"SECRET_OUT"},
			Action:   guardrails.ActionBlock,
		})
		require.NoError(t, err)
		p.SetGuardrails(guardrails.NewPipeline(guardrails.FailureModeClosed, kwRail))
		nativeEP.completionStrmFn = func(context.Context, *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
			ch := make(chan *openai.LegacyCompletionResponse, 1)
			errCh := make(chan error, 1)
			ch <- &openai.LegacyCompletionResponse{ID: "cmpl-gb", Choices: []openai.LegacyCompletionChoice{{Index: 0, Text: "contains SECRET_OUT here and plenty of padding bytes to exceed lookahead window 123456789012345678901234567890"}}}
			close(ch)
			close(errCh)
			return ch, errCh
		}
		recCGB := httptest.NewRecorder()
		p.HandleCompletions(recCGB, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi","stream":true}`)))
		assert.Equal(t, http.StatusUnprocessableEntity, recCGB.Code)
		p.SetGuardrails(nil)

		// Context canceled during native completion stream
		ctxCan, cancelFn := context.WithCancel(context.Background())
		nativeEP.completionStrmFn = func(ctx context.Context, _ *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
			ch := make(chan *openai.LegacyCompletionResponse)
			errCh := make(chan error)
			cancelFn()
			return ch, errCh
		}
		recCC := httptest.NewRecorder()
		p.HandleCompletions(recCC, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"gpt-6.2-sol","prompt":"hi","stream":true}`)).WithContext(ctxCan))
		assert.Equal(t, http.StatusRequestTimeout, recCC.Code)
		nativeEP.completionStrmFn = nil

		// Delete model timeout
		nativeEP.deleteModelFn = func(context.Context, string) error { return context.DeadlineExceeded }
		recDelTO := httptest.NewRecorder()
		p.HandleDeleteModel(recDelTO, httptest.NewRequest(http.MethodDelete, "/v1/models/ft:1", nil))
		assert.Equal(t, http.StatusRequestTimeout, recDelTO.Code)
		nativeEP.deleteModelFn = nil
	})

	t.Run("AnthropicBatchRealtimeGeminiAuthAndLiteLLMEdgeCases", func(t *testing.T) {
		ep := &a3MegaEndpoint{providerName: "claude", regionName: "claude"}
		p := newA3TestProxy(t, &config.Config{
			OgemApiKey:           "api-k",
			MasterApiKey:         "master-k",
			EnableVirtualKeys:    true,
			AllowUnauthenticated: false,
			EnableRateLimiting:   true,
			RateLimitRPM:         60,
			ModelAliases:         map[string]string{"gem-alias": "gemini-2.5-flash"},
			RetryInterval:        "1m",
			PingInterval:         "0",
		}, map[provider.AiEndpoint][]string{
			ep: {"claude-3-5-sonnet", "gemini-2.5-flash", "text-embedding-004", "imagen-3.0-generate-002"},
		})

		// Proxy without batch/realtime capabilities -> 503 paths
		pNoCap := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{
			&a3ChatOnlyEndpoint{providerName: "openai", regionName: "openai"}: {"gpt-6.2-sol"},
		})
		recBC503 := httptest.NewRecorder()
		pNoCap.HandleAnthropicMessageBatchCreate(recBC503, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[{"custom_id":"1","params":{"model":"gpt-6.2-sol"}}]}`)))
		assert.Equal(t, http.StatusServiceUnavailable, recBC503.Code)
		recBL503 := httptest.NewRecorder()
		pNoCap.HandleAnthropicMessageBatchList(recBL503, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil))
		assert.Equal(t, http.StatusServiceUnavailable, recBL503.Code)
		recBG503 := httptest.NewRecorder()
		pNoCap.HandleAnthropicMessageBatchGet(recBG503, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/b1", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusServiceUnavailable, recBG503.Code)
		recBR503 := httptest.NewRecorder()
		pNoCap.HandleAnthropicMessageBatchResults(recBR503, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/b1/results", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusServiceUnavailable, recBR503.Code)
		recRT503 := httptest.NewRecorder()
		pNoCap.HandleRealtimeREST(recRT503, httptest.NewRequest(http.MethodPost, "/v1/realtime/sessions", strings.NewReader(`{"model":"gpt-6.2-sol"}`)))
		assert.Equal(t, http.StatusServiceUnavailable, recRT503.Code)

		// Anthropic batch auth/method/body/upstream errors
		recBCAnon := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recBCAnon, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusForbidden, recBCAnon.Code)
		recBCRead := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recBCRead, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", failingReader{err: errors.New("eof")}).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusBadRequest, recBCRead.Code)
		recBCJSON := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recBCJSON, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{bad`)).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusBadRequest, recBCJSON.Code)

		ep.anthBatchCreateFn = func(context.Context, []byte, string) ([]byte, error) {
			return nil, &provider.HTTPStatusError{StatusCode: 529, Message: "busy"}
		}
		recBCUp := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchCreate(recBCUp, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[{"custom_id":"1","params":{"model":"claude-3-5-sonnet"}}]}`)).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, 529, recBCUp.Code)
		ep.anthBatchCreateFn = nil

		recBL405 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchList(recBL405, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recBL405.Code)
		recBLAnon := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchList(recBLAnon, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil))
		assert.Equal(t, http.StatusForbidden, recBLAnon.Code)
		ep.anthBatchListFn = func(context.Context, string, string) ([]byte, error) { return nil, errors.New("fail") }
		recBLErr := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchList(recBLErr, httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusInternalServerError, recBLErr.Code)
		ep.anthBatchListFn = nil

		recBG405 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchGet(recBG405, httptest.NewRequest(http.MethodPost, "/v1/messages/batches/b1", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recBG405.Code)
		recBGAnon := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchGet(recBGAnon, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/b1", nil))
		assert.Equal(t, http.StatusForbidden, recBGAnon.Code)
		recBR405 := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchResults(recBR405, httptest.NewRequest(http.MethodPost, "/v1/messages/batches/b1/results", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recBR405.Code)
		recBRAnon := httptest.NewRecorder()
		p.HandleAnthropicMessageBatchResults(recBRAnon, httptest.NewRequest(http.MethodGet, "/v1/messages/batches/b1/results", nil))
		assert.Equal(t, http.StatusForbidden, recBRAnon.Code)

		// Realtime REST read error & upstream error
		recRTRead := httptest.NewRecorder()
		p.HandleRealtimeREST(recRTRead, httptest.NewRequest(http.MethodPost, "/v1/realtime/sessions", failingReader{err: errors.New("bad")}))
		assert.Equal(t, http.StatusBadRequest, recRTRead.Code)
		ep.realtimeRESTFn = func(context.Context, string, string, []byte) ([]byte, string, int, error) {
			return nil, "", 0, &provider.HTTPStatusError{StatusCode: 502, Message: "upstream"}
		}
		recRTUp := httptest.NewRecorder()
		p.HandleRealtimeREST(recRTUp, httptest.NewRequest(http.MethodPost, "/v1/realtime/sessions", strings.NewReader(`{"model":"claude-3-5-sonnet"}`)).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusInternalServerError, recRTUp.Code)
		ep.realtimeRESTFn = nil
		assert.Equal(t, "", extractRealtimeRESTModel([]byte("not-json")))
		assert.Equal(t, "", extractRealtimeRESTModel([]byte("{bad")))

		// Gemini error branches: PUT 405, GET unknown 404, bad JSON & invalid req & upstream err on embed/batchEmbed/predict, countTokens alias deny
		recG405 := httptest.NewRecorder()
		p.HandleGeminiModelAction(recG405, httptest.NewRequest(http.MethodPut, "/v1beta/models/gemini-2.5-flash", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recG405.Code)
		recG404 := httptest.NewRecorder()
		p.HandleGeminiModelAction(recG404, httptest.NewRequest(http.MethodGet, "/v1beta/models/no-such", nil))
		assert.Equal(t, http.StatusNotFound, recG404.Code)

		for _, action := range []string{"embedContent", "batchEmbedContents", "predict"} {
			recBadJ := httptest.NewRecorder()
			p.HandleGeminiModelAction(recBadJ, httptest.NewRequest(http.MethodPost, "/v1beta/models/text-embedding-004:"+action, strings.NewReader(`{bad`)))
			assert.Equal(t, http.StatusBadRequest, recBadJ.Code, action)
			recBadR := httptest.NewRecorder()
			p.HandleGeminiModelAction(recBadR, httptest.NewRequest(http.MethodPost, "/v1beta/models/text-embedding-004:"+action, strings.NewReader(`{}`)))
			assert.Equal(t, http.StatusBadRequest, recBadR.Code, action)
		}
		ep.embedFn = func(context.Context, *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
			return nil, &provider.HTTPStatusError{StatusCode: 400, Message: "bad embed"}
		}
		recEUp := httptest.NewRecorder()
		p.HandleGeminiModelAction(recEUp, httptest.NewRequest(http.MethodPost, "/v1beta/models/text-embedding-004:embedContent", strings.NewReader(`{"content":{"parts":[{"text":"hi"}]}}`)))
		assert.Equal(t, http.StatusBadRequest, recEUp.Code)
		recBEUp := httptest.NewRecorder()
		p.HandleGeminiModelAction(recBEUp, httptest.NewRequest(http.MethodPost, "/v1beta/models/text-embedding-004:batchEmbedContents", strings.NewReader(`{"requests":[{"model":"models/text-embedding-004","content":{"parts":[{"text":"hi"}]}}]}`)))
		assert.Equal(t, http.StatusBadRequest, recBEUp.Code)
		ep.embedFn = nil

		ep.imageFn = func(context.Context, *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
			return nil, &provider.HTTPStatusError{StatusCode: 400, Message: "bad img"}
		}
		recPUp := httptest.NewRecorder()
		p.HandleGeminiModelAction(recPUp, httptest.NewRequest(http.MethodPost, "/v1beta/models/imagen-3.0-generate-002:predict", strings.NewReader(`{"instances":[{"prompt":"cat"}]}`)))
		assert.Equal(t, http.StatusBadRequest, recPUp.Code)
		ep.imageFn = nil

		vkGemAlias := mustCreateVK(t, p, "vk-ga", []string{"gem-alias"})
		recCTAlias := httptest.NewRecorder()
		p.HandleGeminiModelAction(recCTAlias, httptest.NewRequest(http.MethodPost, "/v1beta/models/gem-alias:countTokens", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)).WithContext(ctxWithVK(context.Background(), vkGemAlias)))
		assert.Equal(t, http.StatusForbidden, recCTAlias.Code)

		// OpenRouter/LiteLLM key & discovery error branches
		resetAt := time.Now().Add(time.Hour)
		assert.NotNil(t, formatBudgetResetInterval(&auth.VirtualKey{BudgetResetAt: &resetAt}))
		assert.Equal(t, "48h0m0s", *formatBudgetResetInterval(&auth.VirtualKey{BudgetDuration: 48 * time.Hour}))
		assert.Nil(t, formatBudgetResetInterval(nil))
		assert.Nil(t, formatBudgetResetInterval(&auth.VirtualKey{}))

		recKeyAnon := httptest.NewRecorder()
		p.HandleAuthKeyInfo(recKeyAnon, httptest.NewRequest(http.MethodGet, "/v1/key", nil))
		assert.Equal(t, http.StatusOK, recKeyAnon.Code)
		assert.Contains(t, recKeyAnon.Body.String(), `"anonymous"`)

		recKI405 := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKI405, httptest.NewRequest(http.MethodPost, "/key/info", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recKI405.Code)
		recKI404 := httptest.NewRecorder()
		p.HandleLiteLLMKeyInfo(recKI404, httptest.NewRequest(http.MethodGet, "/key/info?key=missing", nil).WithContext(ctxWithMaster(context.Background())))
		assert.Equal(t, http.StatusNotFound, recKI404.Code)

		recKG405 := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recKG405, httptest.NewRequest(http.MethodGet, "/key/generate", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recKG405.Code)
		reqKGBad := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(`{bad`))
		reqKGBad.Header.Set("Authorization", "Bearer master-k")
		recKGBad := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recKGBad, reqKGBad)
		assert.Equal(t, http.StatusBadRequest, recKGBad.Code)

		reqKGDur := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(`{"duration":"nope"}`))
		reqKGDur.Header.Set("Authorization", "Bearer master-k")
		recKGDur := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recKGDur, reqKGDur)
		assert.Equal(t, http.StatusBadRequest, recKGDur.Code)

		reqKGBD := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(`{"budget_duration":"nope"}`))
		reqKGBD.Header.Set("Authorization", "Bearer master-k")
		recKGBD := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recKGBD, reqKGBD)
		assert.Equal(t, http.StatusBadRequest, recKGBD.Code)

		reqKGFull := httptest.NewRequest(http.MethodPost, "/key/generate", strings.NewReader(`{"budget_duration":"7d","max_tokens":1000,"max_requests":10}`))
		reqKGFull.Header.Set("Authorization", "Bearer master-k")
		recKGFull := httptest.NewRecorder()
		p.HandleLiteLLMCreateKey(recKGFull, reqKGFull)
		assert.Equal(t, http.StatusOK, recKGFull.Code)

		// ModelEndpoints / LiteLLMModelInfo / SpendCalculate error branches
		recME400 := httptest.NewRecorder()
		p.HandleModelEndpoints(recME400, httptest.NewRequest(http.MethodGet, "/v1/models//endpoints", nil))
		assert.Equal(t, http.StatusBadRequest, recME400.Code)
		recME404 := httptest.NewRecorder()
		p.HandleModelEndpoints(recME404, httptest.NewRequest(http.MethodGet, "/v1/models/nope/endpoints", nil))
		assert.Equal(t, http.StatusNotFound, recME404.Code)
		recMI405 := httptest.NewRecorder()
		p.HandleLiteLLMModelInfo(recMI405, httptest.NewRequest(http.MethodPost, "/model/info", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recMI405.Code)
		recSC405 := httptest.NewRecorder()
		p.HandleSpendCalculate(recSC405, httptest.NewRequest(http.MethodGet, "/spend/calculate", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, recSC405.Code)
		recSCRead := httptest.NewRecorder()
		p.HandleSpendCalculate(recSCRead, httptest.NewRequest(http.MethodPost, "/spend/calculate", failingReader{err: errors.New("eof")}))
		assert.Equal(t, http.StatusBadRequest, recSCRead.Code)
		recSCBad := httptest.NewRecorder()
		p.HandleSpendCalculate(recSCBad, httptest.NewRequest(http.MethodPost, "/spend/calculate", strings.NewReader(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, recSCBad.Code)
		recSCNoM := httptest.NewRecorder()
		p.HandleSpendCalculate(recSCNoM, httptest.NewRequest(http.MethodPost, "/spend/calculate", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusBadRequest, recSCNoM.Code)
	})

	t.Run("RoutingPreferencesAndCapabilitiesEdgeCases", func(t *testing.T) {
		bflEP := &a3MegaEndpoint{providerName: "bfl", regionName: "bfl"}
		ollamaEP := &a3MegaEndpoint{providerName: "ollama", regionName: "local"}
		p := newA3TestProxy(t, nil, map[provider.AiEndpoint][]string{
			bflEP:    {"flux-pro"},
			ollamaEP: {"llama3"},
		})

		// Non-chat provider (bfl) + local preset (ollama $0/$0) through applyProviderPreferences
		eps := []*endpointStatus{
			{endpoint: bflEP, modelStatus: &ogem.SupportedModel{Name: "flux-pro"}},
			{endpoint: ollamaEP, modelStatus: &ogem.SupportedModel{Name: "llama3"}},
		}
		ranked, err := p.applyProviderPreferences(eps, routing.ProviderPreferences{
			RequireParameters: true,
			RequiredCaps:      &routing.RequiredCapabilities{Tools: true},
		})
		require.NoError(t, err)
		require.Len(t, ranked, 1)
		assert.Equal(t, "ollama", ranked[0].endpoint.Provider())

		// Reasoning enabled:false disables thinking & effort; models[] variants resolve per candidate
		disabled := false
		msg := "hi"
		req := &openai.ChatCompletionRequest{
			Model:     "llama3:thinking",
			Models:    []string{"llama3:nitro", "llama3:floor", "llama3:free", "llama3:online", "llama3:exacto"},
			Messages:  []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
			Reasoning: &openai.OpenRouterReasoning{Enabled: &disabled},
		}
		resolved, _, err := p.resolveInboundChatRequestDetailed(req)
		require.NoError(t, err)
		require.NotNil(t, resolved.Thinking)
		assert.Equal(t, "disabled", resolved.Thinking.Type)

		// Invalid preferred_min_throughput / preferred_max_latency rejected
		neg := -1.0
		_, err = parseProviderPreferences(&openai.ProviderRoutingPrefs{
			PreferredMinThroughput: &openai.PercentileThreshold{P50: &neg},
		})
		assert.Error(t, err)
		_, err = parseProviderPreferences(&openai.ProviderRoutingPrefs{
			PreferredMaxLatency: &openai.PercentileThreshold{P99: &neg},
		})
		assert.Error(t, err)
	})
}
