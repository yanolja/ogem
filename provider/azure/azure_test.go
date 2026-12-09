package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func TestNewEndpointValidation(t *testing.T) {
	t.Run("invalid URL parse error", func(t *testing.T) {
		_, err := NewEndpoint("eastus", "://bad-url", "test-key", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")
	})

	t.Run("non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("eastus", "ftp://my-resource.openai.azure.com", "test-key", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")

		_, err = NewEndpoint("eastus", "", "test-key", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})

	t.Run("default api version and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("westus3", "https://example.openai.azure.com/", "test-key", "")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, "azure", ep.Provider())
		assert.Equal(t, "westus3", ep.Region())
		assert.Equal(t, "2024-10-21", ep.apiVersion)
	})
}

func TestAzureDeploymentEscapingAndStream(t *testing.T) {
	var capturedRawPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-azure-key", r.Header.Get("api-key"))
		capturedRawPath = r.URL.EscapedPath()

		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"az-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}\n\n" +
					"data: {\"id\":\"az-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"az\\\"}\"}}]}}]}\n\n" +
					"data: {\"id\":\"az-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-sol\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "az-chat",
			Object: "chat.completion",
			Model:  "gpt-6.2-sol",
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: ptr("ok")}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "test-azure-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Deployment name with slash / spaces must be safely path-escaped.
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model: "my/deploy name",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", *resp.Choices[0].Message.Content.String)
	assert.Contains(t, capturedRawPath, "/openai/deployments/my%2Fdeploy%20name/chat/completions")

	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}},
		},
	})
	var out strings.Builder
	var sawToolCall bool
	var usage *openai.Usage
	for chunk := range respCh {
		if len(chunk.Choices) > 0 {
			if chunk.Choices[0].Delta.Content != nil {
				out.WriteString(*chunk.Choices[0].Delta.Content)
			}
			if len(chunk.Choices[0].Delta.ToolCalls) > 0 {
				sawToolCall = true
				assert.Equal(t, "lookup", chunk.Choices[0].Delta.ToolCalls[0].Function.Name)
			}
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "hello ", out.String())
	assert.True(t, sawToolCall)
	require.NotNil(t, usage)
	assert.Equal(t, int32(15), usage.TotalTokens)
}

func TestAzureChatAndStreamErrors(t *testing.T) {
	statusCode := http.StatusTooManyRequests
	responseBody := `{"error":{"message":"rate limit exceeded"}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "test-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("chat nil and empty model", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")

		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "   "})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deployment name is required")
	})

	t.Run("chat 429 and 500 and invalid JSON", func(t *testing.T) {
		statusCode = http.StatusTooManyRequests
		responseBody = `{"error":{"message":"quota hit"}}`
		_, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusInternalServerError
		responseBody = `{"error":{"message":"boom"}}`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")

		statusCode = http.StatusOK
		responseBody = `{not-json`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
	})

	t.Run("stream nil, empty model, HTTP error, and cancelled context", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: ""})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deployment name is required")

		statusCode = http.StatusTooManyRequests
		responseBody = `{"error":{"message":"stream throttled"}}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("doJSONRequest nil out and network error", func(t *testing.T) {
		statusCode = http.StatusNoContent
		responseBody = ""
		err := ep.doJSONRequest(context.Background(), http.MethodDelete, server.URL+"/ok", nil, nil)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})
}

func TestAzureEmbeddingsImagesModerationAndSpeech(t *testing.T) {
	speechBytes := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x01, 0x02}
	var lastPath string
	var lastQuery string
	failNext := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-key", r.Header.Get("api-key"))
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery

		if failNext {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream failure"}}`))
			return
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  "text-embedding-3-large",
				Data: []openai.EmbeddingObject{
					{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2, 0.3}},
				},
				Usage: openai.EmbeddingUsage{PromptTokens: 4, TotalTokens: 4},
			})
		case strings.HasSuffix(r.URL.Path, "/images/generations"):
			_ = json.NewEncoder(w).Encode(openai.ImageGenerationResponse{
				Created: 1733700000,
				Data:    []openai.ImageData{{URL: ptr("https://example.invalid/img.png")}},
			})
		case strings.HasSuffix(r.URL.Path, "/audio/speech"):
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(speechBytes)
		case strings.HasSuffix(r.URL.Path, "/moderations"):
			_ = json.NewEncoder(w).Encode(openai.ModerationResponse{
				ID:    "modr-1",
				Model: "omni-moderation-latest",
				Results: []openai.ModerationResult{
					{Flagged: false},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "test-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("embeddings", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "", Input: []string{"hi"}})
		require.Error(t, err)

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "text-embedding-3-large",
			Input: []string{"hello azure"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/deployments/text-embedding-3-large/embeddings", lastPath)
		assert.Equal(t, "api-version=2024-10-21", lastQuery)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []float32{0.1, 0.2, 0.3}, resp.Data[0].Embedding)

		failNext = true
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "text-embedding-3-large", Input: []string{"hi"}})
		failNext = false
		require.Error(t, err)
		assert.Contains(t, err.Error(), "502")
	})

	t.Run("images", func(t *testing.T) {
		_, err := ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		// Default model fallback when Model is nil.
		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "a serene mountain lake",
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/deployments/gpt-image-1.5/images/generations", lastPath)
		require.Len(t, resp.Data, 1)

		// Explicit custom deployment model.
		resp, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  ptr("custom-img-deploy"),
			Prompt: "a lighthouse",
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/deployments/custom-img-deploy/images/generations", lastPath)
		require.Len(t, resp.Data, 1)

		failNext = true
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "fail"})
		failNext = false
		require.Error(t, err)
	})

	t.Run("speech", func(t *testing.T) {
		_, err := ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)

		// Default deployment when Model is empty.
		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "hello world",
			Voice: "alloy",
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/deployments/gpt-4o-mini-tts/audio/speech", lastPath)
		assert.Equal(t, speechBytes, resp.Data)

		// Explicit deployment.
		resp, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model: "tts-hd-deploy",
			Input: "hello world",
			Voice: "nova",
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/deployments/tts-hd-deploy/audio/speech", lastPath)
		assert.Equal(t, speechBytes, resp.Data)

		failNext = true
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Model: "tts-hd-deploy", Input: "x", Voice: "nova"})
		failNext = false
		require.Error(t, err)
		assert.Contains(t, err.Error(), "502")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Model: "tts-hd-deploy", Input: "x", Voice: "nova"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("moderation", func(t *testing.T) {
		_, err := ep.ModerateContent(context.Background(), nil)
		require.Error(t, err)

		// Default model routes to Azure OpenAI v1 /openai/v1/moderations.
		resp, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{
			Input: []string{"completely safe text"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/v1/moderations", lastPath)
		require.Len(t, resp.Results, 1)
		assert.False(t, resp.Results[0].Flagged)

		// Explicit model also routes to /openai/v1/moderations (not /deployments/).
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{
			Model: ptr("custom-mod-deploy"),
			Input: []string{"check"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/openai/v1/moderations", lastPath)

		failNext = true
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"check"}})
		failNext = false
		require.Error(t, err)
	})
}

func TestAzureAudioAndPing(t *testing.T) {
	audioBytes := []byte{0x00, 0x01, 0x02, 0x03, 0xFF}
	var lastFields map[string]string
	var lastPath string
	audioStatus := http.StatusOK
	audioBody := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		switch {
		case strings.Contains(r.URL.Path, "/audio/transcriptions") || strings.Contains(r.URL.Path, "/audio/translations"):
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			var got []byte
			fields := make(map[string]string)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				if p.FormName() == "file" {
					got = data
				} else {
					fields[p.FormName()] = string(data)
				}
			}
			lastFields = fields
			assert.True(t, bytes.Equal(audioBytes, got))
			if audioStatus != http.StatusOK {
				w.WriteHeader(audioStatus)
				_, _ = w.Write([]byte(audioBody))
				return
			}
			if audioBody != "" {
				_, _ = w.Write([]byte(audioBody))
				return
			}
			if strings.Contains(r.URL.Path, "/audio/translations") {
				_ = json.NewEncoder(w).Encode(map[string]string{"text": "translated"})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"text": "transcribed"})
			}
		case strings.HasSuffix(r.URL.Path, "/openai/models"):
			if r.Header.Get("api-key") != "good-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "good-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("transcribe validation, optional fields, and errors", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo"})
		require.Error(t, err)

		temp := float32(0.25)
		res, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Model:          "",
			Filename:       "sample.wav",
			AudioData:      audioBytes,
			Language:       ptr("en"),
			Prompt:         ptr("technical terms"),
			ResponseFormat: ptr("json"),
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "transcribed", res.Text)
		assert.Equal(t, "/openai/deployments/gpt-4o-transcribe/audio/transcriptions", lastPath)
		assert.Equal(t, "en", lastFields["language"])
		assert.Equal(t, "technical terms", lastFields["prompt"])
		assert.Equal(t, "json", lastFields["response_format"])
		assert.Equal(t, "0.25", lastFields["temperature"])

		audioStatus = http.StatusTooManyRequests
		audioBody = `{"error":{"message":"rate limit"}}`
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		audioStatus = http.StatusOK
		audioBody = `{bad-json`
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		audioBody = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("translate validation, optional fields, and errors", func(t *testing.T) {
		_, err := ep.TranslateAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "whisper-large-v3-turbo"})
		require.Error(t, err)

		temp := float32(0.5)
		res, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Model:          "",
			Filename:       "clip.mp3",
			AudioData:      audioBytes,
			Prompt:         ptr("translate accurately"),
			ResponseFormat: ptr("json"),
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "translated", res.Text)
		assert.Equal(t, "/openai/deployments/gpt-4o-transcribe/audio/translations", lastPath)
		assert.Equal(t, "translate accurately", lastFields["prompt"])
		assert.Equal(t, "json", lastFields["response_format"])
		assert.Equal(t, "0.50", lastFields["temperature"])

		audioStatus = http.StatusInternalServerError
		audioBody = `{"error":{"message":"server error"}}`
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")

		audioStatus = http.StatusOK
		audioBody = `{bad-json`
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		audioBody = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{Model: "whisper-large-v3-turbo", AudioData: audioBytes})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("ping success, auth error, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		badEp, err := NewEndpoint("eastus", server.URL, "bad-key", "2024-10-21")
		require.NoError(t, err)
		defer func() { _ = badEp.Shutdown() }()
		_, err = badEp.Ping(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})
}

func TestAzureFineTuningCRUD(t *testing.T) {
	failNext := false
	var lastMethod, lastPath string
	var lastQuery map[string][]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-key", r.Header.Get("api-key"))
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.Query()

		if failNext {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"ft error"}}`))
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/openai/fine_tuning/jobs":
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-1", Model: "gpt-6.2-sol", Status: "queued"})
		case r.Method == http.MethodGet && r.URL.Path == "/openai/fine_tuning/jobs/ftjob-1":
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-1", Model: "gpt-6.2-sol", Status: "running"})
		case r.Method == http.MethodGet && r.URL.Path == "/openai/fine_tuning/jobs":
			_ = json.NewEncoder(w).Encode(openai.FineTuningJobList{
				Object: "list",
				Data:   []openai.FineTuningJob{{ID: "ftjob-1", Model: "gpt-6.2-sol", Status: "succeeded"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/openai/fine_tuning/jobs/ftjob-1/cancel":
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-1", Model: "gpt-6.2-sol", Status: "cancelled"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "test-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Create
	_, err = ep.CreateFineTuningJob(context.Background(), nil)
	require.Error(t, err)

	job, err := ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{
		Model:        "gpt-6.2-sol",
		TrainingFile: "file-train-1",
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, "ftjob-1", job.ID)
	assert.Equal(t, "queued", job.Status)

	failNext = true
	_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{Model: "gpt-6.2-sol", TrainingFile: "file-1"})
	failNext = false
	require.Error(t, err)

	// Get
	_, err = ep.GetFineTuningJob(context.Background(), "../escape")
	require.Error(t, err)

	job, err = ep.GetFineTuningJob(context.Background(), "ftjob-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, lastMethod)
	assert.Equal(t, "/openai/fine_tuning/jobs/ftjob-1", lastPath)
	assert.Equal(t, "running", job.Status)

	failNext = true
	_, err = ep.GetFineTuningJob(context.Background(), "ftjob-1")
	failNext = false
	require.Error(t, err)

	// List
	after := "ftjob-0"
	limit := int32(10)
	list, err := ep.ListFineTuningJobs(context.Background(), &after, &limit)
	require.NoError(t, err)
	assert.Equal(t, []string{"2024-10-21"}, lastQuery["api-version"])
	assert.Equal(t, []string{"ftjob-0"}, lastQuery["after"])
	assert.Equal(t, []string{"10"}, lastQuery["limit"])
	require.Len(t, list.Data, 1)

	failNext = true
	_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
	failNext = false
	require.Error(t, err)

	// Cancel
	_, err = ep.CancelFineTuningJob(context.Background(), "")
	require.Error(t, err)

	job, err = ep.CancelFineTuningJob(context.Background(), "ftjob-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, "/openai/fine_tuning/jobs/ftjob-1/cancel", lastPath)
	assert.Equal(t, "cancelled", job.Status)

	failNext = true
	_, err = ep.CancelFineTuningJob(context.Background(), "ftjob-1")
	failNext = false
	require.Error(t, err)
}

func TestAzureRejectsCrossOriginRedirects(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	var redirectStatus atomic.Int32
	redirectStatus.Store(http.StatusTemporaryRedirect)
	azureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/capture", int(redirectStatus.Load()))
	}))
	defer azureSrv.Close()

	ep, err := NewEndpoint("eastus", azureSrv.URL, "secret-azure-api-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: ptr("confidential prompt")}},
		},
	}

	for _, status := range []int32{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redirectStatus.Store(status)

		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.ErrorIs(t, err, provider.ErrCrossOriginRedirect)

		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		require.ErrorIs(t, <-errCh, provider.ErrCrossOriginRedirect)
	}

	assert.Zero(t, evilHits.Load(), "cross-origin redirect target must never receive Azure api-key or prompt body")
}

func ptr(s string) *string { return &s }
