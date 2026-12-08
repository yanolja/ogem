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

func TestMistralStreamEmbedAndPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer mistral-key", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream != nil && *req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"bonjour\"}}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			assert.Equal(t, "mistral-small-2603", req.Model)
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{Id: "ping-1", Object: "chat.completion", Model: req.Model})
		case "/embeddings":
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  "mistral-embed",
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
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "mistral-large-4-0",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	var sb strings.Builder
	for c := range respCh {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			sb.WriteString(*c.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "bonjour", sb.String())

	emb, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
	require.NoError(t, err)
	require.Len(t, emb.Data, 1)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
