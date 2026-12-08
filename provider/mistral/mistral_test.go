package mistral

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestMistralEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("eu-west", "", "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "mistral", ep.Provider())
		assert.Equal(t, "eu-west", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("mistral", "://bad", "mistral-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("mistral", "ftp://api.mistral.ai/v1", "mistral-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})
}

func TestMistralChatStreamEmbedPingAndErrors(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""
	var lastEmbedReq mistralEmbeddingRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer mistral-key", r.Header.Get("Authorization"))

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream != nil && *req.Stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"bonjour\"}}]}\n\n" +
						"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_mis\",\"type\":\"function\",\"function\":{\"name\":\"calc\",\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n" +
						"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":4,\"total_tokens\":9}}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			reply := "pong"
			if req.Model == "mistral-large-4-0" {
				assert.NotNil(t, req.Stream)
				assert.False(t, *req.Stream)
				reply = "salut mistral"
			} else {
				assert.Equal(t, "mistral-small-2603", req.Model)
			}
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id:     "mis-chat-1",
				Object: "chat.completion",
				Model:  req.Model,
				Choices: []openai.Choice{
					{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
				},
			})
		case "/embeddings":
			lastEmbedReq = mistralEmbeddingRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastEmbedReq))
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  lastEmbedReq.Model,
				Data:   []openai.EmbeddingObject{{Object: "embedding", Embedding: []float32{0.5, 0.6}, Index: 0}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("mistral", server.URL, "mistral-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "salut"
	chatReq := &openai.ChatCompletionRequest{
		Model:    "mistral-large-4-0",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		resp, err := ep.GenerateChatCompletion(context.Background(), chatReq)
		require.NoError(t, err)
		assert.Equal(t, "salut mistral", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"message":"rate limited"}`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{invalid-json`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		var sb strings.Builder
		var sawToolCall bool
		var totalTokens int32
		for c := range respCh {
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.Content != nil {
					sb.WriteString(*c.Choices[0].Delta.Content)
				}
				if len(c.Choices[0].Delta.ToolCalls) > 0 {
					sawToolCall = true
				}
			}
			if c.Usage != nil {
				totalTokens = c.Usage.TotalTokens
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "bonjour", sb.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(9), totalTokens)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"message":"internal error"}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, chatReq)
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("embeddings happy path, encoding format, and errors", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		enc := "float"
		emb, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "mistral-embed",
			Input:          []string{"test"},
			EncodingFormat: &enc,
		})
		require.NoError(t, err)
		require.Len(t, emb.Data, 1)
		assert.Equal(t, "float", lastEmbedReq.Encoding)

		statusCode = http.StatusBadRequest
		bodyOverride = `{"message":"invalid input"}`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "400")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		bodyOverride = `{"message":"unauthorized"}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{})
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{})
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{})
		require.Error(t, err)

		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{})
		require.Error(t, err)

		_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.Error(t, err)

		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)
	})
}
