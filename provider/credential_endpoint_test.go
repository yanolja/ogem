package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

// minimalMockEndpoint implements only AiEndpoint and HTTPClientConfigurable (no optional capabilities).
type minimalMockEndpoint struct {
	providerName string
	region       string
	httpClient   *http.Client
	streamClient *http.Client
	setCalls     atomic.Int32
	shutdowns    atomic.Int32
	shutdownErr  error
}

func (m *minimalMockEndpoint) SetHTTPClients(client, streamClient *http.Client) {
	m.setCalls.Add(1)
	if client != nil {
		m.httpClient = client
	}
	if streamClient != nil {
		m.streamClient = streamClient
	}
}

func (m *minimalMockEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return &openai.ChatCompletionResponse{Model: req.Model}, nil
}
func (m *minimalMockEndpoint) GenerateChatCompletionStream(_ context.Context, _ *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	ch := make(chan *openai.ChatCompletionStreamResponse)
	ech := make(chan error)
	close(ch)
	close(ech)
	return ch, ech
}
func (m *minimalMockEndpoint) GenerateEmbedding(_ context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return &openai.EmbeddingResponse{Model: req.Model}, nil
}
func (m *minimalMockEndpoint) GenerateImage(_ context.Context, _ *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return &openai.ImageGenerationResponse{}, nil
}
func (m *minimalMockEndpoint) TranscribeAudio(_ context.Context, _ *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return &openai.AudioTranscriptionResponse{}, nil
}
func (m *minimalMockEndpoint) TranslateAudio(_ context.Context, _ *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return &openai.AudioTranslationResponse{}, nil
}
func (m *minimalMockEndpoint) GenerateSpeech(_ context.Context, _ *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return &openai.TextToSpeechResponse{}, nil
}
func (m *minimalMockEndpoint) ModerateContent(_ context.Context, _ *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return &openai.ModerationResponse{}, nil
}
func (m *minimalMockEndpoint) CreateFineTuningJob(_ context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return &openai.FineTuningJob{Model: req.Model}, nil
}
func (m *minimalMockEndpoint) GetFineTuningJob(_ context.Context, id string) (*openai.FineTuningJob, error) {
	return &openai.FineTuningJob{ID: id}, nil
}
func (m *minimalMockEndpoint) ListFineTuningJobs(_ context.Context, _ *string, _ *int32) (*openai.FineTuningJobList, error) {
	return &openai.FineTuningJobList{}, nil
}
func (m *minimalMockEndpoint) CancelFineTuningJob(_ context.Context, id string) (*openai.FineTuningJob, error) {
	return &openai.FineTuningJob{ID: id}, nil
}
func (m *minimalMockEndpoint) Ping(_ context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *minimalMockEndpoint) Provider() string { return m.providerName }
func (m *minimalMockEndpoint) Region() string   { return m.region }
func (m *minimalMockEndpoint) Shutdown() error {
	m.shutdowns.Add(1)
	return m.shutdownErr
}

// fullCapabilityMockEndpoint implements AiEndpoint, HTTPClientConfigurable, and every optional capability interface.
type fullCapabilityMockEndpoint struct {
	id           string
	providerName string
	region       string
	httpClient   *http.Client
	streamClient *http.Client
	shutdowns    atomic.Int32

	mu           sync.Mutex
	seenModels   []string
	nextErr      error
	streamFn     func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	compStreamFn func(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error)
}

func (f *fullCapabilityMockEndpoint) SetHTTPClients(client, streamClient *http.Client) {
	if client != nil {
		f.httpClient = client
	}
	if streamClient != nil {
		f.streamClient = streamClient
	}
}

func (f *fullCapabilityMockEndpoint) recordModel(m string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seenModels = append(f.seenModels, m)
	return f.nextErr
}

func (f *fullCapabilityMockEndpoint) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextErr = err
}

func (f *fullCapabilityMockEndpoint) modelsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]string, len(f.seenModels))
	copy(cp, f.seenModels)
	return cp
}

func (f *fullCapabilityMockEndpoint) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.ChatCompletionResponse{Id: f.id, Model: req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if f.streamFn != nil {
		return f.streamFn(ctx, req)
	}
	respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
	errCh := make(chan error, 1)
	go func() {
		defer close(respCh)
		defer close(errCh)
		if err := f.recordModel(req.Model); err != nil {
			errCh <- err
			return
		}
		respCh <- &openai.ChatCompletionStreamResponse{Id: f.id, Model: req.Model}
	}()
	return respCh, errCh
}

func (f *fullCapabilityMockEndpoint) GenerateEmbedding(_ context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.EmbeddingResponse{Model: req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) GenerateImage(_ context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	m := ""
	if req.Model != nil {
		m = *req.Model
	}
	if err := f.recordModel(m); err != nil {
		return nil, err
	}
	u := f.id + ":" + m
	return &openai.ImageGenerationResponse{Created: 1, Data: []openai.ImageData{{URL: &u}}}, nil
}

func (f *fullCapabilityMockEndpoint) TranscribeAudio(_ context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.AudioTranscriptionResponse{Text: f.id + ":" + req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) TranslateAudio(_ context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.AudioTranslationResponse{Text: f.id + ":" + req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) GenerateSpeech(_ context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.TextToSpeechResponse{Data: []byte(f.id + ":" + req.Model)}, nil
}

func (f *fullCapabilityMockEndpoint) ModerateContent(_ context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	m := ""
	if req.Model != nil {
		m = *req.Model
	}
	if err := f.recordModel(m); err != nil {
		return nil, err
	}
	return &openai.ModerationResponse{ID: f.id, Model: m}, nil
}

func (f *fullCapabilityMockEndpoint) CreateFineTuningJob(_ context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.FineTuningJob{ID: f.id, Model: req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) GetFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := f.recordModel("get-ft:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJob{ID: jobID}, nil
}

func (f *fullCapabilityMockEndpoint) ListFineTuningJobs(_ context.Context, _ *string, _ *int32) (*openai.FineTuningJobList, error) {
	if err := f.recordModel("list-ft"); err != nil {
		return nil, err
	}
	return &openai.FineTuningJobList{Object: f.id}, nil
}

func (f *fullCapabilityMockEndpoint) CancelFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := f.recordModel("cancel-ft:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJob{ID: jobID}, nil
}

func (f *fullCapabilityMockEndpoint) Ping(_ context.Context) (time.Duration, error) {
	if err := f.recordModel("ping"); err != nil {
		return 0, err
	}
	return 5 * time.Millisecond, nil
}

func (f *fullCapabilityMockEndpoint) Provider() string { return f.providerName }
func (f *fullCapabilityMockEndpoint) Region() string   { return f.region }
func (f *fullCapabilityMockEndpoint) Shutdown() error {
	f.shutdowns.Add(1)
	return nil
}

// Optional capabilities
func (f *fullCapabilityMockEndpoint) CreateResponse(_ context.Context, rawBody []byte) ([]byte, error) {
	m := extractJSONModel(rawBody)
	if err := f.recordModel(m); err != nil {
		return nil, err
	}
	return rawBody, nil
}

func (f *fullCapabilityMockEndpoint) CreateResponseStream(_ context.Context, rawBody []byte) (io.ReadCloser, string, error) {
	m := extractJSONModel(rawBody)
	if err := f.recordModel(m); err != nil {
		return nil, "", err
	}
	return io.NopCloser(strings.NewReader(string(rawBody))), "text/event-stream", nil
}

func (f *fullCapabilityMockEndpoint) CompactResponse(_ context.Context, rawBody []byte) ([]byte, error) {
	m := extractJSONModel(rawBody)
	if err := f.recordModel(m); err != nil {
		return nil, err
	}
	return rawBody, nil
}

func (f *fullCapabilityMockEndpoint) GenerateCompletion(_ context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.LegacyCompletionResponse{ID: f.id, Model: req.Model}, nil
}

func (f *fullCapabilityMockEndpoint) GenerateCompletionStream(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
	if f.compStreamFn != nil {
		return f.compStreamFn(ctx, req)
	}
	respCh := make(chan *openai.LegacyCompletionResponse, 2)
	errCh := make(chan error, 1)
	go func() {
		defer close(respCh)
		defer close(errCh)
		if err := f.recordModel(req.Model); err != nil {
			errCh <- err
			return
		}
		respCh <- &openai.LegacyCompletionResponse{ID: f.id, Model: req.Model}
	}()
	return respCh, errCh
}

func (f *fullCapabilityMockEndpoint) CountAnthropicTokens(_ context.Context, rawBody []byte, _ string) (int32, error) {
	m := extractJSONModel(rawBody)
	if err := f.recordModel(m); err != nil {
		return 0, err
	}
	return 42, nil
}

func (f *fullCapabilityMockEndpoint) CreateMessageBatch(_ context.Context, rawBody []byte, _ string) ([]byte, error) {
	if err := f.recordModel(extractAnthropicBatchModel(rawBody)); err != nil {
		return nil, err
	}
	return []byte(`{"id":"msgbatch_1"}`), nil
}

func (f *fullCapabilityMockEndpoint) GetMessageBatch(_ context.Context, batchID string, _ string) ([]byte, error) {
	if err := f.recordModel("get-ab:" + batchID); err != nil {
		return nil, err
	}
	return []byte(`{"id":"` + batchID + `"}`), nil
}

func (f *fullCapabilityMockEndpoint) ListMessageBatches(_ context.Context, _ string, _ string) ([]byte, error) {
	if err := f.recordModel("list-ab"); err != nil {
		return nil, err
	}
	return []byte(`{"data":[]}`), nil
}

func (f *fullCapabilityMockEndpoint) CancelMessageBatch(_ context.Context, batchID string, _ string) ([]byte, error) {
	if err := f.recordModel("cancel-ab:" + batchID); err != nil {
		return nil, err
	}
	return []byte(`{"id":"` + batchID + `"}`), nil
}

func (f *fullCapabilityMockEndpoint) DeleteMessageBatch(_ context.Context, batchID string, _ string) ([]byte, error) {
	if err := f.recordModel("del-ab:" + batchID); err != nil {
		return nil, err
	}
	return []byte(`{"id":"` + batchID + `"}`), nil
}

func (f *fullCapabilityMockEndpoint) GetMessageBatchResults(_ context.Context, batchID string, _ string) (io.ReadCloser, error) {
	if err := f.recordModel("res-ab:" + batchID); err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader("jsonl")), nil
}

func (f *fullCapabilityMockEndpoint) EditImage(_ context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	u := f.id + ":" + req.Model
	return &openai.ImageGenerationResponse{Data: []openai.ImageData{{URL: &u}}}, nil
}

func (f *fullCapabilityMockEndpoint) ListFineTuningJobEvents(_ context.Context, jobID string, _ *string, _ *int32) (*openai.FineTuningJobEventList, error) {
	if err := f.recordModel("events:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJobEventList{Object: f.id}, nil
}

func (f *fullCapabilityMockEndpoint) ListFineTuningJobCheckpoints(_ context.Context, jobID string, _ *string, _ *int32) (*openai.FineTuningJobCheckpointList, error) {
	if err := f.recordModel("checkpoints:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJobCheckpointList{Object: f.id}, nil
}

func (f *fullCapabilityMockEndpoint) PauseFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := f.recordModel("pause:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJob{ID: jobID}, nil
}

func (f *fullCapabilityMockEndpoint) ResumeFineTuningJob(_ context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := f.recordModel("resume:" + jobID); err != nil {
		return nil, err
	}
	return &openai.FineTuningJob{ID: jobID}, nil
}

func (f *fullCapabilityMockEndpoint) DeleteModel(_ context.Context, modelID string) error {
	return f.recordModel(modelID)
}

func (f *fullCapabilityMockEndpoint) CreateBatch(_ context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	if err := f.recordModel("create-batch"); err != nil {
		return nil, err
	}
	return &openai.BatchObject{ID: f.id, InputFileID: req.InputFileID}, nil
}

func (f *fullCapabilityMockEndpoint) GetBatch(_ context.Context, batchID string) (*openai.BatchObject, error) {
	if err := f.recordModel("get-batch:" + batchID); err != nil {
		return nil, err
	}
	return &openai.BatchObject{ID: batchID}, nil
}

func (f *fullCapabilityMockEndpoint) ListBatches(_ context.Context, _ *string, _ *int32) (*openai.BatchListResponse, error) {
	if err := f.recordModel("list-batches"); err != nil {
		return nil, err
	}
	return &openai.BatchListResponse{Object: f.id}, nil
}

func (f *fullCapabilityMockEndpoint) CancelBatch(_ context.Context, batchID string) (*openai.BatchObject, error) {
	if err := f.recordModel("cancel-batch:" + batchID); err != nil {
		return nil, err
	}
	return &openai.BatchObject{ID: batchID}, nil
}

func (f *fullCapabilityMockEndpoint) UploadUpstreamFile(_ context.Context, filename, _ string, _ []byte) (string, error) {
	if err := f.recordModel("upload:" + filename); err != nil {
		return "", err
	}
	return "file-" + f.id, nil
}

func (f *fullCapabilityMockEndpoint) DownloadUpstreamFileContent(_ context.Context, id string) ([]byte, error) {
	if err := f.recordModel("download:" + id); err != nil {
		return nil, err
	}
	return []byte("content-" + id), nil
}

func (f *fullCapabilityMockEndpoint) ProxyRealtimeREST(_ context.Context, subpath, contentType string, body []byte) ([]byte, string, int, error) {
	if err := f.recordModel(extractJSONModel(body)); err != nil {
		return nil, "", 0, err
	}
	return body, contentType, http.StatusOK, nil
}

func (f *fullCapabilityMockEndpoint) Rerank(_ context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error) {
	if err := f.recordModel(req.Model); err != nil {
		return nil, err
	}
	return &openai.RerankResponse{ID: f.id, Model: req.Model}, nil
}

func TestCredentialPoolEndpoint_ConstructionValidationAndCleanup(t *testing.T) {
	disabled := false

	_, err := NewCredentialPoolEndpoint("openai", "us", nil, CredentialStrategyFillFirst, nil)
	require.Error(t, err)

	_, err = NewCredentialPoolEndpoint("openai", "us", nil, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		return &minimalMockEndpoint{}, nil
	})
	require.Error(t, err)

	_, err = NewCredentialPoolEndpoint("openai", "us", []CredentialConfig{
		{ID: "off", APIKey: "sk-off-11111111", Enabled: &disabled},
	}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		return &minimalMockEndpoint{}, nil
	})
	require.ErrorIs(t, err, ErrNoAvailableCredential)

	// Factory failure on second credential cleans up first child endpoint cleanly.
	firstChild := &minimalMockEndpoint{providerName: "openai", region: "us"}
	calls := 0
	_, err = NewCredentialPoolEndpoint("openai", "us", []CredentialConfig{
		{ID: "c1", APIKey: "sk-11111111"},
		{ID: "c2", APIKey: "sk-22222222"},
	}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		calls++
		if calls == 1 {
			return firstChild, nil
		}
		return nil, errors.New("boom")
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
	assert.Equal(t, int32(1), firstChild.shutdowns.Load(), "previously constructed endpoints must be shut down on partial failure")

	// Factory returning nil endpoint is rejected cleanly.
	_, err = NewCredentialPoolEndpoint("openai", "us", []CredentialConfig{
		{ID: "c1", APIKey: "sk-11111111"},
	}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		return nil, nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil endpoint")
}

func TestCredentialPoolEndpoint_AutoAppliesClientsHeadersAndProxy(t *testing.T) {
	var seenHeaders sync.Map
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders.Store(r.Header.Get("X-Cred-Tag"), r.URL.String())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer proxySrv.Close()

	children := map[string]*minimalMockEndpoint{}
	// #nosec G101 -- synthetic test API key fixtures
	poolEP, err := NewCredentialPoolEndpoint("", "", []CredentialConfig{
		{
			ID:       "acct-a",
			APIKey:   "sk-acct-a-11111111",
			ProxyURL: proxySrv.URL,
			Headers:  map[string]string{"X-Cred-Tag": "alpha"},
		},
		{
			ID:       "acct-b",
			APIKey:   "sk-acct-b-22222222",
			ProxyURL: proxySrv.URL,
			Headers:  map[string]string{"X-Cred-Tag": "beta"},
		},
	}, CredentialStrategyRoundRobin, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		// Deliberately ignore client args to verify NewCredentialPoolEndpoint invokes SetHTTPClients automatically.
		child := &minimalMockEndpoint{providerName: "custom", region: "eu-west-1"}
		children[cred.ID] = child
		return child, nil
	})
	require.NoError(t, err)
	defer func() { _ = poolEP.Shutdown() }()

	assert.Equal(t, "custom", poolEP.Provider())
	assert.Equal(t, "eu-west-1", poolEP.Region())
	assert.NotNil(t, poolEP.Pool())

	for _, id := range []string{"acct-a", "acct-b"} {
		child := children[id]
		require.NotNil(t, child.httpClient)
		require.NotNil(t, child.streamClient)
		assert.Equal(t, int32(1), child.setCalls.Load())

		resp, reqErr := child.httpClient.Get("http://upstream.example.com/v1/" + id)
		require.NoError(t, reqErr)
		DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}
	assert.NotSame(t, children["acct-a"].httpClient, children["acct-b"].httpClient)

	valA, okA := seenHeaders.Load("alpha")
	require.True(t, okA)
	assert.Equal(t, "http://upstream.example.com/v1/acct-a", valA)
	valB, okB := seenHeaders.Load("beta")
	require.True(t, okB)
	assert.Equal(t, "http://upstream.example.com/v1/acct-b", valB)

	// Shutdown propagates child shutdown error and is idempotent via sync.Once.
	children["acct-b"].shutdownErr = errors.New("close err")
	assert.ErrorContains(t, poolEP.Shutdown(), "close err")
	assert.ErrorContains(t, poolEP.Shutdown(), "close err")
	assert.Equal(t, int32(1), children["acct-a"].shutdowns.Load())
	assert.Equal(t, int32(1), children["acct-b"].shutdowns.Load())
}

func TestCredentialPoolEndpoint_PrefixStrippingExclusionsAndFailover(t *testing.T) {
	mocks := map[string]*fullCapabilityMockEndpoint{}
	poolEP, err := NewCredentialPoolEndpoint("openai", "us-east", []CredentialConfig{
		{
			ID:             "primary",
			APIKey:         "sk-primary-11112222",
			Priority:       1,
			Prefix:         "pro/",
			ExcludedModels: []string{"*legacy*"},
		},
		{
			ID:       "secondary",
			APIKey:   "sk-secondary-33334444",
			Priority: 2,
			Prefix:   "pro/",
		},
		// #nosec G101 -- synthetic test API key fixture
		{
			ID:       "tertiary",
			APIKey:   "sk-tertiary-55556666",
			Priority: 3,
			Prefix:   "pro/",
		},
	}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		m := &fullCapabilityMockEndpoint{id: cred.ID, providerName: "openai", region: "us-east"}
		mocks[cred.ID] = m
		return m, nil
	})
	require.NoError(t, err)
	defer func() { _ = poolEP.Shutdown() }()

	ctx := context.Background()

	// 1. Prefix stripped on shallow copy; caller's request Model is NEVER mutated.
	chatReq := &openai.ChatCompletionRequest{Model: "pro/gpt-5.4"}
	resp, err := poolEP.GenerateChatCompletion(ctx, chatReq)
	require.NoError(t, err)
	assert.Equal(t, "primary", resp.Id)
	assert.Equal(t, "gpt-5.4", resp.Model)
	assert.Equal(t, "pro/gpt-5.4", chatReq.Model, "caller request must never be mutated")

	// 2. Excluded model skips primary and routes directly to secondary.
	legacyReq := &openai.ChatCompletionRequest{Model: "pro/gpt-legacy-1"}
	resp, err = poolEP.GenerateChatCompletion(ctx, legacyReq)
	require.NoError(t, err)
	assert.Equal(t, "secondary", resp.Id)
	assert.Equal(t, "gpt-legacy-1", resp.Model)

	// 3. Missing prefix fails closed with ErrNoAvailableCredential.
	_, err = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "gpt-5.4"})
	require.ErrorIs(t, err, ErrNoAvailableCredential)

	// 4. 429 on primary triggers model-scoped cooldown and transparent failover to secondary;
	//    meanwhile a DIFFERENT model STILL hits primary!
	mocks["primary"].setErr(&HTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "rpm limit", RetryAfter: 30 * time.Second})
	resp, err = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "pro/gpt-5.4"})
	require.NoError(t, err)
	assert.Equal(t, "secondary", resp.Id)
	assert.Equal(t, "gpt-5.4", resp.Model)

	mocks["primary"].setErr(nil)
	otherResp, err := poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "pro/gpt-5.4-mini"})
	require.NoError(t, err)
	assert.Equal(t, "primary", otherResp.Id, "model-scoped cooldown must not block other models on primary")

	// 5. 502/503/529 also trigger model-scoped cooldown + failover.
	mocks["secondary"].setErr(&HTTPStatusError{StatusCode: 529, Message: "overloaded"})
	resp, err = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "pro/gpt-5.4"})
	require.NoError(t, err)
	assert.Equal(t, "tertiary", resp.Id)

	// 6. 401/403 triggers account-level cooldown affecting ALL models on that credential.
	mocks["primary"].setErr(&HTTPStatusError{StatusCode: http.StatusUnauthorized, Message: "revoked"})
	mocks["secondary"].setErr(nil)
	resp, err = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "pro/gpt-5.4-mini"})
	require.NoError(t, err)
	assert.Equal(t, "secondary", resp.Id)

	snaps := poolEP.Snapshot()
	require.Len(t, snaps, 3)
	assert.True(t, snaps[0].AccountCooledDown, "401 must put primary into account-level cooldown")
	assert.NotContains(t, snaps[0].MaskedAPIKey, "primary")

	// 7. Non-retryable 400 error returns immediately without failover or cooldown.
	mocks["secondary"].setErr(&HTTPStatusError{StatusCode: http.StatusBadRequest, Message: "bad param"})
	_, err = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "pro/gpt-5.4-mini"})
	var se *HTTPStatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusBadRequest, se.StatusCode)
	avail, _ := poolEP.Pool().IsCredentialAvailable("secondary", "pro/gpt-5.4-mini")
	assert.True(t, avail, "400 client error must not cool down credential")

	// 8. Ping still works via model-less fallback even when all credentials have prefixes!
	mocks["secondary"].setErr(nil)
	lat, err := poolEP.Ping(ctx)
	require.NoError(t, err)
	assert.Greater(t, lat, time.Duration(0))
	assert.Contains(t, mocks["primary"].modelsSeen(), "gpt-5.4")
	assert.Contains(t, mocks["secondary"].modelsSeen(), "gpt-legacy-1")
}

func TestCredentialPoolEndpoint_StreamingFailoverAndNoMidStreamRestart(t *testing.T) {
	mocks := map[string]*fullCapabilityMockEndpoint{}
	poolEP, err := NewCredentialPoolEndpoint("openai", "us", []CredentialConfig{
		{ID: "c1", APIKey: "sk-11111111", Priority: 1, Prefix: "p/"},
		{ID: "c2", APIKey: "sk-22222222", Priority: 2, Prefix: "p/"},
	}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		m := &fullCapabilityMockEndpoint{id: cred.ID, providerName: "openai", region: "us"}
		mocks[cred.ID] = m
		return m, nil
	})
	require.NoError(t, err)
	defer func() { _ = poolEP.Shutdown() }()

	ctx := context.Background()

	// Pre-first-chunk 429 on c1 fails over seamlessly to c2.
	mocks["c1"].setErr(&HTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "limit"})
	req := &openai.ChatCompletionRequest{Model: "p/gpt-5.4"}
	respCh, errCh := poolEP.GenerateChatCompletionStream(ctx, req)
	var got []*openai.ChatCompletionStreamResponse
	for c := range respCh {
		got = append(got, c)
	}
	assert.NoError(t, <-errCh)
	require.Len(t, got, 1)
	assert.Equal(t, "c2", got[0].Id)
	assert.Equal(t, "gpt-5.4", got[0].Model)
	assert.Equal(t, "p/gpt-5.4", req.Model)

	// Mid-stream 503 after chunk 1 must NOT restart stream on another credential.
	mocks["c2"].streamFn = func(_ context.Context, r *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		rch := make(chan *openai.ChatCompletionStreamResponse, 1)
		ech := make(chan error, 1)
		go func() {
			defer close(rch)
			defer close(ech)
			rch <- &openai.ChatCompletionStreamResponse{Id: "c2-partial", Model: r.Model}
			ech <- &HTTPStatusError{StatusCode: http.StatusServiceUnavailable, Message: "mid-stream reset"}
		}()
		return rch, ech
	}
	// Reset c1 so it would be eligible if retry were attempted.
	poolEP.Pool().RecordSuccess("c1", "p/gpt-5.4")
	mocks["c1"].setErr(nil)
	mocks["c1"].streamFn = func(streamCtx context.Context, r *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		return mocks["c2"].streamFn(streamCtx, r)
	}
	respCh, errCh = poolEP.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "p/gpt-5.4"})
	got = nil
	for c := range respCh {
		got = append(got, c)
	}
	streamErr := <-errCh
	require.Error(t, streamErr)
	assert.Len(t, got, 1, "mid-stream error must not retry and duplicate chunks")
	assert.Equal(t, "c2-partial", got[0].Id)

	// Legacy TextCompletionStream failover as well.
	mocks["c1"].compStreamFn = func(_ context.Context, _ *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
		rch := make(chan *openai.LegacyCompletionResponse)
		ech := make(chan error, 1)
		ech <- &HTTPStatusError{StatusCode: http.StatusBadGateway, Message: "bad gateway"}
		close(rch)
		close(ech)
		return rch, ech
	}
	poolEP.Pool().RecordSuccess("c1", "p/davinci")
	poolEP.Pool().RecordSuccess("c2", "p/davinci")
	compCh, compErrCh := poolEP.GenerateCompletionStream(ctx, &openai.LegacyCompletionRequest{Model: "p/davinci"})
	var compGot []*openai.LegacyCompletionResponse
	for c := range compCh {
		compGot = append(compGot, c)
	}
	assert.NoError(t, <-compErrCh)
	require.Len(t, compGot, 1)
	assert.Equal(t, "c2", compGot[0].ID)
	assert.Equal(t, "davinci", compGot[0].Model)
}

func TestCredentialPoolEndpoint_AllMethodsAndOptionalCapabilities(t *testing.T) {
	ctx := context.Background()

	t.Run("forwards all AiEndpoint and optional capability methods with prefix rewrite", func(t *testing.T) {
		poolEP, err := NewCredentialPoolEndpoint("openai", "us", []CredentialConfig{
			{ID: "c1", APIKey: "sk-11111111", Prefix: "x/"},
		}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
			return &fullCapabilityMockEndpoint{id: cred.ID, providerName: "openai", region: "us"}, nil
		})
		require.NoError(t, err)
		defer func() { _ = poolEP.Shutdown() }()

		assert.True(t, poolEP.Supports(func(ep AiEndpoint) bool { _, ok := ep.(ResponsesEndpoint); return ok }))

		emb, err := poolEP.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "x/text-embed-3"})
		require.NoError(t, err)
		assert.Equal(t, "text-embed-3", emb.Model)

		imgModel := "x/gpt-image-1"
		img, err := poolEP.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &imgModel, Prompt: "cat"})
		require.NoError(t, err)
		assert.Equal(t, "c1:gpt-image-1", *img.Data[0].URL)
		assert.Equal(t, "x/gpt-image-1", imgModel)

		tr, err := poolEP.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{Model: "x/whisper-1"})
		require.NoError(t, err)
		assert.Equal(t, "c1:whisper-1", tr.Text)

		tl, err := poolEP.TranslateAudio(ctx, &openai.AudioTranslationRequest{Model: "x/whisper-1"})
		require.NoError(t, err)
		assert.Equal(t, "c1:whisper-1", tl.Text)

		sp, err := poolEP.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Model: "x/tts-1"})
		require.NoError(t, err)
		assert.Equal(t, "c1:tts-1", string(sp.Data))

		modModel := "x/omni-moderation-latest"
		mod, err := poolEP.ModerateContent(ctx, &openai.ModerationRequest{Model: &modModel, Input: []string{"hi"}})
		require.NoError(t, err)
		assert.Equal(t, "omni-moderation-latest", mod.Model)

		ft, err := poolEP.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{Model: "x/gpt-4o-mini"})
		require.NoError(t, err)
		assert.Equal(t, "gpt-4o-mini", ft.Model)
		_, err = poolEP.GetFineTuningJob(ctx, "ft-1")
		require.NoError(t, err)
		_, err = poolEP.ListFineTuningJobs(ctx, nil, nil)
		require.NoError(t, err)
		_, err = poolEP.CancelFineTuningJob(ctx, "ft-1")
		require.NoError(t, err)

		// ResponsesEndpoint rewrites JSON model without mutating caller bytes.
		origBody := []byte(`{"model":"x/gpt-5.4","input":"hello"}`)
		respBytes, err := poolEP.CreateResponse(ctx, origBody)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(respBytes, &decoded))
		assert.Equal(t, "gpt-5.4", decoded["model"])
		assert.Contains(t, string(origBody), "x/gpt-5.4")

		rc, ct, err := poolEP.CreateResponseStream(ctx, origBody)
		require.NoError(t, err)
		assert.Equal(t, "text/event-stream", ct)
		streamBytes, err := io.ReadAll(rc)
		_ = rc.Close()
		require.NoError(t, err)
		assert.Contains(t, string(streamBytes), `"gpt-5.4"`)

		compacted, err := poolEP.CompactResponse(ctx, origBody)
		require.NoError(t, err)
		assert.Contains(t, string(compacted), `"gpt-5.4"`)

		// TextCompletionEndpoint
		comp, err := poolEP.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "x/gpt-3.5-turbo-instruct"})
		require.NoError(t, err)
		assert.Equal(t, "gpt-3.5-turbo-instruct", comp.Model)

		// AnthropicTokenCounter
		toks, err := poolEP.CountAnthropicTokens(ctx, []byte(`{"model":"x/claude-sonnet-4-6"}`), "beta")
		require.NoError(t, err)
		assert.Equal(t, int32(42), toks)

		// AnthropicBatchEndpoint
		_, err = poolEP.CreateMessageBatch(ctx, []byte(`{"requests":[{"params":{"model":"x/claude-sonnet-4-6"}}]}`), "")
		require.NoError(t, err)
		_, err = poolEP.GetMessageBatch(ctx, "mb-1", "")
		require.NoError(t, err)
		_, err = poolEP.ListMessageBatches(ctx, "", "")
		require.NoError(t, err)
		_, err = poolEP.CancelMessageBatch(ctx, "mb-1", "")
		require.NoError(t, err)
		_, err = poolEP.DeleteMessageBatch(ctx, "mb-1", "")
		require.NoError(t, err)
		resStream, err := poolEP.GetMessageBatchResults(ctx, "mb-1", "")
		require.NoError(t, err)
		_ = resStream.Close()

		// ImageEditEndpoint
		edited, err := poolEP.EditImage(ctx, &openai.ImageEditRequest{Model: "x/gpt-image-1"})
		require.NoError(t, err)
		assert.Equal(t, "c1:gpt-image-1", *edited.Data[0].URL)

		// FineTuningExtendedEndpoint
		_, err = poolEP.ListFineTuningJobEvents(ctx, "ft-1", nil, nil)
		require.NoError(t, err)
		_, err = poolEP.ListFineTuningJobCheckpoints(ctx, "ft-1", nil, nil)
		require.NoError(t, err)
		_, err = poolEP.PauseFineTuningJob(ctx, "ft-1")
		require.NoError(t, err)
		_, err = poolEP.ResumeFineTuningJob(ctx, "ft-1")
		require.NoError(t, err)

		// ModelDeleteEndpoint
		require.NoError(t, poolEP.DeleteModel(ctx, "x/ft:custom-1"))

		// BatchEndpoint
		_, err = poolEP.CreateBatch(ctx, &openai.CreateBatchRequest{InputFileID: "file-1"})
		require.NoError(t, err)
		_, err = poolEP.GetBatch(ctx, "batch-1")
		require.NoError(t, err)
		_, err = poolEP.ListBatches(ctx, nil, nil)
		require.NoError(t, err)
		_, err = poolEP.CancelBatch(ctx, "batch-1")
		require.NoError(t, err)

		// FileStagingEndpoint
		upID, err := poolEP.UploadUpstreamFile(ctx, "data.jsonl", "batch", []byte("{}"))
		require.NoError(t, err)
		assert.Equal(t, "file-c1", upID)
		dl, err := poolEP.DownloadUpstreamFileContent(ctx, upID)
		require.NoError(t, err)
		assert.Equal(t, "content-file-c1", string(dl))

		// RealtimeRESTEndpoint
		rtBody, rtCT, rtStatus, err := poolEP.ProxyRealtimeREST(ctx, "sessions", "application/json", []byte(`{"model":"x/gpt-realtime"}`))
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rtStatus)
		assert.Equal(t, "application/json", rtCT)
		assert.Contains(t, string(rtBody), `"gpt-realtime"`)

		// RerankEndpoint
		rr, err := poolEP.Rerank(ctx, &openai.RerankRequest{Model: "x/rerank-v4"})
		require.NoError(t, err)
		assert.Equal(t, "rerank-v4", rr.Model)
	})

	t.Run("unsupported optional capabilities return ErrCapabilityNotSupported", func(t *testing.T) {
		poolEP, err := NewCredentialPoolEndpoint("minimal", "us", []CredentialConfig{
			{ID: "c1", APIKey: "sk-11111111"},
		}, CredentialStrategyFillFirst, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
			return &minimalMockEndpoint{providerName: "minimal", region: "us"}, nil
		})
		require.NoError(t, err)
		defer func() { _ = poolEP.Shutdown() }()

		assert.False(t, poolEP.Supports(func(ep AiEndpoint) bool { _, ok := ep.(ResponsesEndpoint); return ok }))

		_, err = poolEP.CreateResponse(ctx, []byte(`{"model":"m"}`))
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, _, err = poolEP.CreateResponseStream(ctx, []byte(`{"model":"m"}`))
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.CompactResponse(ctx, []byte(`{"model":"m"}`))
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "m"})
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.CountAnthropicTokens(ctx, []byte(`{"model":"m"}`), "")
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.CreateMessageBatch(ctx, []byte(`{}`), "")
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.EditImage(ctx, &openai.ImageEditRequest{Model: "m"})
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.ListFineTuningJobEvents(ctx, "ft-1", nil, nil)
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		err = poolEP.DeleteModel(ctx, "m")
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.CreateBatch(ctx, &openai.CreateBatchRequest{})
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.UploadUpstreamFile(ctx, "a.jsonl", "batch", nil)
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, _, _, err = poolEP.ProxyRealtimeREST(ctx, "sessions", "application/json", nil)
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
		_, err = poolEP.Rerank(ctx, &openai.RerankRequest{Model: "m"})
		assert.ErrorIs(t, err, ErrCapabilityNotSupported)
	})
}

func TestCredentialPoolEndpoint_WeightedAndConcurrentRace(t *testing.T) {
	poolEP, err := NewCredentialPoolEndpoint("openai", "global", []CredentialConfig{
		{ID: "heavy", APIKey: "sk-heavy-11111111", Weight: 3},
		{ID: "light", APIKey: "sk-light-22222222", Weight: 1},
	}, CredentialStrategyWeighted, func(cred CredentialConfig, _, _ *http.Client) (AiEndpoint, error) {
		return &fullCapabilityMockEndpoint{id: cred.ID, providerName: "openai", region: "global"}, nil
	})
	require.NoError(t, err)
	defer func() { _ = poolEP.Shutdown() }()

	ctx := context.Background()
	counts := map[string]int{}
	for i := 0; i < 40; i++ {
		resp, err := poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "gpt-5.4"})
		require.NoError(t, err)
		counts[resp.Id]++
	}
	assert.Equal(t, 30, counts["heavy"])
	assert.Equal(t, 10, counts["light"])

	// Concurrent stress test under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _ = poolEP.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "gpt-5.4"})
				ch, ech := poolEP.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "gpt-5.4"})
				for range ch {
				}
				for range ech {
				}
				_ = poolEP.Snapshot()
			}
		}()
	}
	wg.Wait()
}
