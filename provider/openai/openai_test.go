package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func TestNewEndpoint(t *testing.T) {
	tests := []struct {
		name         string
		providerName string
		region       string
		baseUrl      string
		apiKey       string
		wantErr      bool
	}{
		{
			name:         "valid endpoint",
			providerName: "openai",
			region:       "us",
			baseUrl:      "https://api.openai.com/v1",
			apiKey:       "test-key",
			wantErr:      false,
		},
		{
			name:         "invalid url",
			providerName: "openai",
			region:       "us",
			baseUrl:      "://invalid-url",
			apiKey:       "test-key",
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, err := NewEndpoint(tt.providerName, tt.region, tt.baseUrl, tt.apiKey)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, endpoint)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, endpoint)
				assert.Equal(t, tt.providerName, endpoint.Provider())
				assert.Equal(t, tt.region, endpoint.Region())
				assert.NoError(t, endpoint.Shutdown())
			}
		})
	}
}

func TestGenerateChatCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)

		var req openai.ChatCompletionRequest
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)

		resp := openai.ChatCompletionResponse{
			Id:      "test-id",
			Object:  "chat.completion",
			Created: time.Now().Unix(),
			Model:   req.Model,
			Choices: []openai.Choice{
				{
					Message: openai.Message{
						Role: "assistant",
						Content: &openai.MessageContent{
							String: stringPtr("Test response"),
						},
					},
					FinishReason: "stop",
				},
			},
		}
		assert.NoError(t, json.NewEncoder(w).Encode(resp))
	}))
	defer server.Close()

	endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = endpoint.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-astra",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello"),
				},
			},
		},
	}

	resp, err := endpoint.GenerateChatCompletion(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "Test response", *resp.Choices[0].Message.Content.String)
}

func TestGenerateChatCompletion_VisionWireFormat(t *testing.T) {
	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		capturedBody, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "vis-1",
			Object: "chat.completion",
			Model:  "gpt-6.2-astra",
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("a cat")}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = endpoint.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-astra",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: stringPtr("describe")},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png", Detail: "auto"}},
						{Type: "image", Content: openai.Content{ImageContent: &openai.ImageContent{Url: "https://example.com/b.png", Detail: "high"}}},
					},
				},
			},
		},
	}

	_, err = endpoint.GenerateChatCompletion(context.Background(), req)
	require.NoError(t, err)

	var wire map[string]any
	require.NoError(t, json.Unmarshal(capturedBody, &wire))
	msgs := wire["messages"].([]any)
	parts := msgs[0].(map[string]any)["content"].([]any)
	require.Len(t, parts, 3)

	p1 := parts[1].(map[string]any)
	assert.Equal(t, "image_url", p1["type"])
	assert.Equal(t, "https://example.com/a.png", p1["image_url"].(map[string]any)["url"])

	p2 := parts[2].(map[string]any)
	assert.Equal(t, "image_url", p2["type"])
	assert.Equal(t, "https://example.com/b.png", p2["image_url"].(map[string]any)["url"])
}

func TestGenerateChatCompletionStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"id\":\"cmpl-s1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello \"}}]}\n\n" +
				"data: {\"id\":\"cmpl-s1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"}}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer server.Close()

	endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = endpoint.Shutdown() }()

	respCh, errCh := endpoint.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("Hi")}},
		},
	})

	var content strings.Builder
	for chunk := range respCh {
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
			content.WriteString(*chunk.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "Hello world", content.String())
}

func TestGenerateBatchChatCompletion(t *testing.T) {
	var (
		mu          sync.Mutex
		uploadedIDs []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)

		// Verify no double /v1/v1 prefix ever happens!
		assert.False(t, strings.Contains(r.URL.Path, "/v1/v1/"), "unexpected double /v1/v1 path: %s", r.URL.Path)

		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "Incorrect API key provided"},
			})
			return
		}

		if r.URL.Path == "/v1/files" && r.Method == http.MethodPost {
			ids := handleBatchFileUpload(w, r)
			mu.Lock()
			uploadedIDs = append(uploadedIDs, ids...)
			mu.Unlock()
			return
		}

		if r.URL.Path == "/v1/batches" && r.Method == http.MethodPost {
			var requestBody map[string]any
			err := json.NewDecoder(r.Body).Decode(&requestBody)
			assert.NoError(t, err)
			assert.Equal(t, "test-file-id", requestBody["input_file_id"])
			assert.Equal(t, "/v1/chat/completions", requestBody["endpoint"])
			assert.Equal(t, "24h", requestBody["completion_window"])

			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "test-batch-id"})
			return
		}

		if r.URL.Path == "/v1/batches/test-batch-id" && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "test-batch-id",
				"status":         "completed",
				"output_file_id": "test-output-file-id",
			})
			return
		}

		if r.URL.Path == "/v1/files/test-output-file-id/content" && r.Method == http.MethodGet {
			mu.Lock()
			ids := append([]string(nil), uploadedIDs...)
			mu.Unlock()

			var buf bytes.Buffer
			for _, id := range ids {
				envelope := map[string]any{
					"custom_id": id,
					"response": map[string]any{
						"status_code": http.StatusOK,
						"body": openai.ChatCompletionResponse{
							Id:      "test-batch-response-id",
							Object:  "chat.completion",
							Created: time.Now().Unix(),
							Model:   "gpt-5.4-mini",
							Choices: []openai.Choice{
								{
									Message: openai.Message{
										Role: "assistant",
										Content: &openai.MessageContent{
											String: stringPtr("Batch response"),
										},
									},
									FinishReason: "stop",
								},
							},
						},
					},
				}
				if err := json.NewEncoder(&buf).Encode(envelope); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buf.Bytes())
			return
		}

		t.Errorf("Unexpected path: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	// Test with trailing slash too to verify URL normalization avoids /v1/v1.
	endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1/", "test-key")
	require.NoError(t, err)
	endpoint.batchFlushInterval = 20 * time.Millisecond
	endpoint.batchPollInterval = 20 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req := &openai.ChatCompletionRequest{
		Model: "gpt-5.4-mini@batch",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello"),
				},
			},
		},
	}

	resp, err := endpoint.GenerateChatCompletion(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.NotEmpty(t, resp.Choices)
	require.NotNil(t, resp.Choices[0].Message.Content)
	require.NotNil(t, resp.Choices[0].Message.Content.String)
	assert.Equal(t, "Batch response", *resp.Choices[0].Message.Content.String)
	// Ensure caller's request model was not mutated in place.
	assert.Equal(t, "gpt-5.4-mini@batch", req.Model)

	// Completed entry must be removed from batchJobs map immediately (no memory leak).
	endpoint.batchJobMutex.RLock()
	remainingJobs := len(endpoint.batchJobs)
	endpoint.batchJobMutex.RUnlock()
	assert.Zero(t, remainingJobs)

	assert.NoError(t, endpoint.Shutdown())
}

func TestBatchMonitorStopsOnCancelledAndExpired(t *testing.T) {
	for _, terminalStatus := range []string{"cancelled", "expired"} {
		t.Run(terminalStatus, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/files" && r.Method == http.MethodPost:
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-1"})
				case r.URL.Path == "/v1/batches" && r.Method == http.MethodPost:
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-1"})
				case r.URL.Path == "/v1/batches/batch-1" && r.Method == http.MethodGet:
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-1", "status": terminalStatus})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
			require.NoError(t, err)
			endpoint.batchFlushInterval = 10 * time.Millisecond
			endpoint.batchPollInterval = 10 * time.Millisecond
			defer func() { _ = endpoint.Shutdown() }()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			_, err = endpoint.GenerateBatchChatCompletion(ctx, &openai.ChatCompletionRequest{
				Model: "gpt-5.4-mini",
				Messages: []openai.Message{
					{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}},
				},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), terminalStatus)
		})
	}
}

func TestShutdownIdempotentAndRaceFree(t *testing.T) {
	endpoint, err := NewEndpoint("openai", "us", "https://api.openai.com/v1", "test-key")
	require.NoError(t, err)

	// Concurrently submit batch jobs while shutting down: must never panic or deadlock.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_, _ = endpoint.GenerateBatchChatCompletion(ctx, &openai.ChatCompletionRequest{
				Model: "gpt-5.4-mini",
				Messages: []openai.Message{
					{Role: "user", Content: &openai.MessageContent{String: stringPtr(strings.Repeat("x", idx+1))}},
				},
			})
		}(i)
	}

	assert.NoError(t, endpoint.Shutdown())
	assert.NoError(t, endpoint.Shutdown()) // Idempotent second call.
	wg.Wait()
}

func TestBatchEndpointCRUD(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/batches":
			_ = json.NewEncoder(w).Encode(openai.BatchObject{ID: "batch_123", Object: "batch", Status: "validating"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/batches/batch_123":
			_ = json.NewEncoder(w).Encode(openai.BatchObject{ID: "batch_123", Object: "batch", Status: "in_progress"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/batches":
			assert.Equal(t, "10", r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(openai.BatchListResponse{Object: "list", Data: []openai.BatchObject{{ID: "batch_123"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/batches/batch_123/cancel":
			_ = json.NewEncoder(w).Encode(openai.BatchObject{ID: "batch_123", Object: "batch", Status: "cancelling"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	var batchEp provider.BatchEndpoint = ep
	created, err := batchEp.CreateBatch(context.Background(), &openai.CreateBatchRequest{
		InputFileID:      "file-abc",
		Endpoint:         "/v1/chat/completions",
		CompletionWindow: "24h",
	})
	require.NoError(t, err)
	assert.Equal(t, "batch_123", created.ID)

	got, err := batchEp.GetBatch(context.Background(), "batch_123")
	require.NoError(t, err)
	assert.Equal(t, "in_progress", got.Status)

	limit := int32(10)
	list, err := batchEp.ListBatches(context.Background(), nil, &limit)
	require.NoError(t, err)
	require.Len(t, list.Data, 1)

	cancelled, err := batchEp.CancelBatch(context.Background(), "batch_123")
	require.NoError(t, err)
	assert.Equal(t, "cancelling", cancelled.Status)

	_, err = batchEp.GetBatch(context.Background(), "../bad")
	assert.Error(t, err)
}

func TestAudioTranscriptionAndTranslation(t *testing.T) {
	expectedBytes := []byte{0x52, 0x49, 0x46, 0x46, 0x24, 0x00, 0x01, 0x02}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		require.NoError(t, err)
		var gotBytes []byte
		var gotFilename string
		var gotModel string
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			data, err := io.ReadAll(part)
			require.NoError(t, err)
			if part.FormName() == "file" {
				gotBytes = data
				gotFilename = part.FileName()
			} else if part.FormName() == "model" {
				gotModel = string(data)
			}
		}
		assert.True(t, bytes.Equal(expectedBytes, gotBytes), "must transmit real binary audio bytes")
		assert.Equal(t, "voice.wav", gotFilename)
		assert.Equal(t, "gpt-4o-transcribe", gotModel)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "hello audio"})
	}))
	defer server.Close()

	ep, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Empty AudioData must fail closed.
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		File:  "voice.wav",
		Model: "gpt-4o-transcribe",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audio data is required")

	trResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:    "voice.wav",
		AudioData:   expectedBytes,
		ContentType: "audio/wav",
		Model:       "gpt-4o-transcribe",
	})
	require.NoError(t, err)
	assert.Equal(t, "hello audio", trResp.Text)

	tlResp, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Filename:    "voice.wav",
		AudioData:   expectedBytes,
		ContentType: "audio/wav",
		Model:       "gpt-4o-transcribe",
	})
	require.NoError(t, err)
	assert.Equal(t, "hello audio", tlResp.Text)
}

func handleBatchFileUpload(w http.ResponseWriter, r *http.Request) []string {
	contentType := r.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "multipart/form-data") {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "request Content-Type isn't multipart/form-data"})
		return nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return nil
	}

	var purpose string
	var content []byte
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return nil
		}
		data, err := io.ReadAll(io.LimitReader(part, 10<<20))
		_ = part.Close()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return nil
		}
		switch part.FormName() {
		case "purpose":
			purpose = string(data)
		case "file":
			content = data
		}
	}

	if purpose != "batch" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid purpose"})
		return nil
	}
	if len(content) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing file"})
		return nil
	}

	var ids []string
	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		var job BatchJob
		err = json.NewDecoder(strings.NewReader(line)).Decode(&job)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return nil
		}
		if job.Id == "" || job.Method != "POST" || job.Url != "/v1/chat/completions" || job.Body == nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid job fields"})
			return nil
		}
		ids = append(ids, job.Id)
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": "test-file-id"})
	return ids
}

func TestPing(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
			time.Sleep(5 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		}))
		defer server.Close()

		endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "test-key")
		require.NoError(t, err)
		defer func() { _ = endpoint.Shutdown() }()

		duration, err := endpoint.Ping(context.Background())
		assert.NoError(t, err)
		assert.True(t, duration > 0)
	})

	t.Run("non-2xx fails ping", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
		}))
		defer server.Close()

		endpoint, err := NewEndpoint("openai", "us", server.URL+"/v1", "bad-key")
		require.NoError(t, err)
		defer func() { _ = endpoint.Shutdown() }()

		_, err = endpoint.Ping(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")
	})
}

func TestGenerateJobId(t *testing.T) {
	req1 := &openai.ChatCompletionRequest{
		Model: "gpt-5.4-mini",
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: stringPtr("Hello")},
			},
		},
	}

	req2 := &openai.ChatCompletionRequest{
		Model: "gpt-5.4-mini",
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: stringPtr("Hello")},
			},
		},
	}

	id1 := generateJobId(req1)
	id2 := generateJobId(req2)
	assert.Equal(t, id1, id2)

	req2.Messages[0].Content.String = stringPtr("Different")
	id3 := generateJobId(req2)
	assert.NotEqual(t, id1, id3)
}

func TestFineTuningJobIDValidation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/fine_tuning/jobs/ftjob-123":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-123", Status: "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/fine_tuning/jobs/ftjob-123/cancel":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-123", Status: "cancelled"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	endpoint, err := NewEndpoint("openai", "us", server.URL, "test-key")
	require.NoError(t, err)
	defer func() { _ = endpoint.Shutdown() }()

	invalidIDs := []string{"", "   ", ".", "..", "../models", "a/b", `a\b`}
	for _, id := range invalidIDs {
		_, err := endpoint.GetFineTuningJob(context.Background(), id)
		assert.Error(t, err, "expected error for GetFineTuningJob with id %q", id)

		_, err = endpoint.CancelFineTuningJob(context.Background(), id)
		assert.Error(t, err, "expected error for CancelFineTuningJob with id %q", id)
	}

	job, err := endpoint.GetFineTuningJob(context.Background(), "ftjob-123")
	require.NoError(t, err)
	assert.Equal(t, "ftjob-123", job.ID)

	cancelled, err := endpoint.CancelFineTuningJob(context.Background(), "ftjob-123")
	require.NoError(t, err)
	assert.Equal(t, "cancelled", cancelled.Status)
}

func TestEditImage(t *testing.T) {
	var (
		gotPath     string
		gotAuth     string
		gotPrompt   string
		gotModel    string
		gotN        string
		gotSize     string
		gotFormat   string
		gotUser     string
		gotImgName  string
		gotImgBytes []byte
		gotMskName  string
		gotMskBytes []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		// #nosec G120 -- request body bounded by http.MaxBytesReader above
		require.NoError(t, r.ParseMultipartForm(4<<20))

		gotPrompt = r.FormValue("prompt")
		gotModel = r.FormValue("model")
		gotN = r.FormValue("n")
		gotSize = r.FormValue("size")
		gotFormat = r.FormValue("response_format")
		gotUser = r.FormValue("user")

		imgFile, imgHdr, err := r.FormFile("image")
		require.NoError(t, err)
		gotImgName = imgHdr.Filename
		gotImgBytes, err = io.ReadAll(imgFile)
		require.NoError(t, err)
		_ = imgFile.Close()

		mskFile, mskHdr, err := r.FormFile("mask")
		require.NoError(t, err)
		gotMskName = mskHdr.Filename
		gotMskBytes, err = io.ReadAll(mskFile)
		require.NoError(t, err)
		_ = mskFile.Close()

		imgURL := "https://example.com/edited.png"
		_ = json.NewEncoder(w).Encode(openai.ImageGenerationResponse{
			Created: 1700000000,
			Data:    []openai.ImageData{{URL: &imgURL}},
		})
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "openai", srv.URL+"/v1", "sk-test-edit")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Validation checks (fail closed)
	_, err = ep.EditImage(context.Background(), nil)
	assert.Error(t, err)
	_, err = ep.EditImage(context.Background(), &openai.ImageEditRequest{Prompt: "add hat"})
	assert.Error(t, err)
	_, err = ep.EditImage(context.Background(), &openai.ImageEditRequest{ImageData: []byte("png")})
	assert.Error(t, err)

	nVal := int32(2)
	resp, err := ep.EditImage(context.Background(), &openai.ImageEditRequest{
		Model:          "gpt-image-1.5",
		Prompt:         "Add a sunset sky",
		N:              &nVal,
		Size:           stringPtr("1024x1024"),
		ResponseFormat: stringPtr("url"),
		User:           stringPtr("u-1"),
		ImageData:      []byte{0x89, 'P', 'N', 'G', 1, 2, 3},
		ImageFilename:  "../../photo.png",
		MaskData:       []byte{0x89, 'P', 'N', 'G', 4, 5, 6},
		MaskFilename:   "mask.png",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Data, 1)
	require.NotNil(t, resp.Data[0].URL)
	assert.Equal(t, "https://example.com/edited.png", *resp.Data[0].URL)

	assert.Equal(t, "/v1/images/edits", gotPath)
	assert.Equal(t, "Bearer sk-test-edit", gotAuth)
	assert.Equal(t, "Add a sunset sky", gotPrompt)
	assert.Equal(t, "gpt-image-1.5", gotModel)
	assert.Equal(t, "2", gotN)
	assert.Equal(t, "1024x1024", gotSize)
	assert.Equal(t, "url", gotFormat)
	assert.Equal(t, "u-1", gotUser)
	assert.Equal(t, "photo.png", gotImgName)
	assert.Equal(t, []byte{0x89, 'P', 'N', 'G', 1, 2, 3}, gotImgBytes)
	assert.Equal(t, "mask.png", gotMskName)
	assert.Equal(t, []byte{0x89, 'P', 'N', 'G', 4, 5, 6}, gotMskBytes)
}

func stringPtr(s string) *string {
	return &s
}

func int32Ptr(v int32) *int32 {
	return &v
}

func TestGenerateChatCompletion_MaxTokensAutoRemap(t *testing.T) {
	t.Run("sync remaps max_tokens to max_completion_tokens for frontier and reasoning models without mutating caller", func(t *testing.T) {
		for _, model := range []string{"gpt-5.4", "GPT-5-mini", "gpt-6.2-sol", "openai/gpt-5.4", "o1-preview", "o3-mini", "o4-mini"} {
			t.Run(model, func(t *testing.T) {
				var wire map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal(body, &wire))
					_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
						Id:     "cmpl-remap",
						Object: "chat.completion",
						Model:  model,
						Choices: []openai.Choice{
							{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("ok")}}, FinishReason: "stop"},
						},
					})
				}))
				defer srv.Close()

				ep, err := NewEndpoint("openai", "openai", srv.URL+"/v1", "test-key")
				require.NoError(t, err)
				defer func() { _ = ep.Shutdown() }()

				req := &openai.ChatCompletionRequest{
					Model:     model,
					MaxTokens: int32Ptr(256),
					Messages: []openai.Message{
						{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}},
					},
				}

				_, err = ep.GenerateChatCompletion(context.Background(), req)
				require.NoError(t, err)

				_, hasMaxTokens := wire["max_tokens"]
				assert.False(t, hasMaxTokens, "max_tokens must be omitted on wire for %s", model)
				assert.Equal(t, float64(256), wire["max_completion_tokens"])

				// Caller request must not be mutated.
				require.NotNil(t, req.MaxTokens)
				assert.Equal(t, int32(256), *req.MaxTokens)
				assert.Nil(t, req.MaxCompletionTokens)
			})
		}
	})

	t.Run("streaming remaps max_tokens to max_completion_tokens for gpt-5.4", func(t *testing.T) {
		var wire map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &wire))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5.4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("openai", "openai", srv.URL+"/v1", "test-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		req := &openai.ChatCompletionRequest{
			Model:     "gpt-5.4",
			MaxTokens: int32Ptr(128),
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: stringPtr("stream")}},
			},
		}
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		require.NoError(t, <-errCh)

		_, hasMaxTokens := wire["max_tokens"]
		assert.False(t, hasMaxTokens)
		assert.Equal(t, float64(128), wire["max_completion_tokens"])
		assert.Equal(t, true, wire["stream"])
		require.NotNil(t, req.MaxTokens)
		assert.Nil(t, req.MaxCompletionTokens)
	})

	t.Run("preserves legacy max_tokens for gpt-4o and preserves explicit max_completion_tokens", func(t *testing.T) {
		var captured []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(body, &wire))
			captured = append(captured, wire)
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id:     "cmpl-keep",
				Object: "chat.completion",
				Choices: []openai.Choice{
					{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("ok")}}, FinishReason: "stop"},
				},
			})
		}))
		defer srv.Close()

		ep, err := NewEndpoint("openai", "openai", srv.URL+"/v1", "test-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		// Legacy model keeps max_tokens untouched.
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:     "gpt-4o",
			MaxTokens: int32Ptr(64),
			Messages:  []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.NoError(t, err)

		// Explicit max_completion_tokens is not overwritten.
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:               "gpt-5.4",
			MaxTokens:           int32Ptr(64),
			MaxCompletionTokens: int32Ptr(512),
			Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.NoError(t, err)

		require.Len(t, captured, 2)
		assert.Equal(t, float64(64), captured[0]["max_tokens"])
		_, hasMCT := captured[0]["max_completion_tokens"]
		assert.False(t, hasMCT)

		assert.Equal(t, float64(64), captured[1]["max_tokens"])
		assert.Equal(t, float64(512), captured[1]["max_completion_tokens"])
	})
}
