package openrouter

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

func TestOpenRouterEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("or-global", "", "or-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "openrouter", ep.Provider())
		assert.Equal(t, "or-global", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("openrouter", "://invalid", "or-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("openrouter", "ftp://openrouter.ai/api/v1", "or-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})
}

func TestOpenRouterChatStreamPingAndErrors(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer or-key", r.Header.Get("Authorization"))
		assert.Equal(t, "Ogem-Proxy", r.Header.Get("X-Title"))
		assert.Equal(t, "https://github.com/yanolja/ogem", r.Header.Get("HTTP-Referer"))
		assert.Equal(t, "/chat/completions", r.URL.Path)

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.Stream != nil && *req.Stream {
			assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"routed\"}}]}\n\n" +
					"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_or\",\"type\":\"function\",\"function\":{\"name\":\"fetch\",\"arguments\":\"{}\"}}]}}]}\n\n" +
					"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		assert.Equal(t, "openai/gpt-6-luna", req.Model)
		reply := "routed-response"
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "or-resp-1",
			Object: "chat.completion",
			Model:  req.Model,
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("openrouter", server.URL, "or-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	req := &openai.ChatCompletionRequest{
		Model:    "openai/gpt-6-luna",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")

		resp, err := ep.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, "routed-response", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":{"message":"credit limit"}}`
		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{invalid-json`
		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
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
		assert.Equal(t, "routed", sb.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(5), totalTokens)

		statusCode = http.StatusBadGateway
		bodyOverride = `{"error":{"message":"upstream provider down"}}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "502")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, req)
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusForbidden
		bodyOverride = `{"error":{"message":"forbidden"}}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{})
		require.Error(t, err)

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
