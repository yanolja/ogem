package xai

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

func TestXAIStreamAndPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer xai-key", r.Header.Get("Authorization"))
		assert.Equal(t, "/chat/completions", r.URL.Path)

		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.Stream != nil && *req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"xai-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.7\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"thinking\",\"content\":\"grok\"}}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		assert.Equal(t, "grok-4.20-non-reasoning", req.Model)
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{Id: "ping-1", Object: "chat.completion", Model: req.Model})
	}))
	defer server.Close()

	ep, err := NewEndpoint("xai", server.URL, "xai-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "grok-4.7",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	var sb, reasoning strings.Builder
	for c := range respCh {
		if len(c.Choices) > 0 {
			if c.Choices[0].Delta.Content != nil {
				sb.WriteString(*c.Choices[0].Delta.Content)
			}
			if c.Choices[0].Delta.ReasoningContent != nil {
				reasoning.WriteString(*c.Choices[0].Delta.ReasoningContent)
			}
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "grok", sb.String())
	assert.Equal(t, "thinking", reasoning.String())

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
