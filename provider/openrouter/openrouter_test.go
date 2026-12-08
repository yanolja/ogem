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

func TestOpenRouterStreamAndPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer or-key", r.Header.Get("Authorization"))
		assert.Equal(t, "Ogem-Proxy", r.Header.Get("X-Title"))
		assert.NotEmpty(t, r.Header.Get("HTTP-Referer"))
		assert.Equal(t, "/chat/completions", r.URL.Path)

		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.Stream != nil && *req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"routed\"}}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		assert.Equal(t, "openai/gpt-6-luna", req.Model)
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{Id: "ping-1", Object: "chat.completion", Model: req.Model})
	}))
	defer server.Close()

	ep, err := NewEndpoint("openrouter", server.URL, "or-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "openai/gpt-6-luna",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	var sb strings.Builder
	for c := range respCh {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			sb.WriteString(*c.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "routed", sb.String())

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
