package cohere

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
	"github.com/yanolja/ogem/provider"
)

func TestCohereDefaultBaseURL(t *testing.T) {
	ep, err := NewEndpoint("cohere", "", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()
	assert.Equal(t, "https://api.cohere.com/v2", ep.baseUrl.String())
}

func TestCohereV2ChatStreamEmbedRerankPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer cohere-key", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v2/chat":
			var req cohereV2ChatRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"event: message-start\n" +
						"data: {\"type\":\"message-start\",\"id\":\"coh-1\",\"delta\":{\"message\":{\"role\":\"assistant\"}}}\n\n" +
						"event: content-delta\n" +
						"data: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"thinking\":\"pondering\"}}}}\n\n" +
						"event: content-delta\n" +
						"data: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"text\":\"Hello Cohere\"}}}}\n\n" +
						"event: message-end\n" +
						"data: {\"type\":\"message-end\",\"delta\":{\"finish_reason\":\"COMPLETE\",\"usage\":{\"tokens\":{\"input_tokens\":5,\"output_tokens\":3}}}}\n\n",
				))
				return
			}
			if req.Model == "command-a-03-2025" && req.MaxTokens != nil && *req.MaxTokens == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":"ping-1","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "coh-chat-1",
				"finish_reason": "COMPLETE",
				"message": map[string]any{
					"role": "assistant",
					"content": []map[string]any{
						{"type": "text", "text": "Command A response"},
					},
				},
				"usage": map[string]any{
					"tokens": map[string]any{"input_tokens": 12, "output_tokens": 6},
				},
			})
		case "/v2/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "emb-1",
				"embeddings": map[string]any{"float": [][]float32{{0.1, 0.2}}},
				"meta":       map[string]any{"tokens": map[string]any{"input_tokens": 4}},
			})
		case "/v2/rerank":
			var req cohereV2RerankRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "rerank-v4.0-pro", req.Model)
			assert.Equal(t, []string{"doc A", "doc B"}, req.Documents)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rr-1",
				"results": []map[string]any{
					{"index": 1, "relevance_score": 0.95},
					{"index": 0, "relevance_score": 0.12},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("cohere", server.URL+"/v2", "cohere-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Chat completion
	msg := "Hello"
	chatResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "command-a-plus-05-2026",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "Command A response", *chatResp.Choices[0].Message.Content.String)
	assert.Equal(t, int32(18), chatResp.Usage.TotalTokens)

	// Streaming
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "command-a-plus-05-2026",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})
	var text, reasoning strings.Builder
	var finalUsage *openai.Usage
	for chunk := range respCh {
		if len(chunk.Choices) > 0 {
			if chunk.Choices[0].Delta.Content != nil {
				text.WriteString(*chunk.Choices[0].Delta.Content)
			}
			if chunk.Choices[0].Delta.ReasoningContent != nil {
				reasoning.WriteString(*chunk.Choices[0].Delta.ReasoningContent)
			}
		}
		if chunk.Usage != nil {
			finalUsage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "Hello Cohere", text.String())
	assert.Equal(t, "pondering", reasoning.String())
	require.NotNil(t, finalUsage)
	assert.Equal(t, int32(8), finalUsage.TotalTokens)

	// Embeddings v2
	embResp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "embed-v4.0",
		Input: []string{"hello"},
	})
	require.NoError(t, err)
	require.Len(t, embResp.Data, 1)
	assert.Equal(t, []float32{0.1, 0.2}, embResp.Data[0].Embedding)

	// RerankEndpoint
	var reranker provider.RerankEndpoint = ep
	retDocs := true
	topN := int32(2)
	rrResp, err := reranker.Rerank(context.Background(), &openai.RerankRequest{
		Model:           "rerank-v4.0-pro",
		Query:           "best doc",
		Documents:       []openai.RerankDocument{{Text: "doc A"}, {Text: "doc B"}},
		TopN:            &topN,
		ReturnDocuments: &retDocs,
	})
	require.NoError(t, err)
	require.Len(t, rrResp.Results, 2)
	assert.Equal(t, int32(1), rrResp.Results[0].Index)
	require.NotNil(t, rrResp.Results[0].Document)
	assert.Equal(t, "doc B", rrResp.Results[0].Document.Text)

	// Ping with command-a-03-2025
	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
