package cohere

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestCohereEndpointValidationAndHelpers(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("ca-central", "", "test-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, "https://api.cohere.com/v2", ep.baseUrl.String())
		assert.Equal(t, "cohere", ep.Provider())
		assert.Equal(t, "ca-central", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("cohere", "://bad", "test-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("cohere", "ftp://api.cohere.com/v2", "test-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})

	t.Run("buildCohereV2ChatRequest maps all fields", func(t *testing.T) {
		maxTok := int32(100)
		maxComplTok := int32(256)
		desc := "Look up weather"
		part1 := "Hello "
		part2 := "world"
		toolCallID := "call_1"

		params := orderedmap.New()
		params.Set("type", "object")
		req := &openai.ChatCompletionRequest{
			Model:               "command-a-03-2025",
			MaxTokens:           &maxTok,
			MaxCompletionTokens: &maxComplTok,
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			ResponseFormat:      &openai.ResponseFormat{Type: "json_object"},
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "text", Text: &part1},
							{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.invalid/a.png"}},
							{Type: "text", Text: &part2},
						},
					},
				},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: "skip", Type: "function", Function: nil},
						{Id: "call_1", Type: "function", Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`}},
					},
				},
				{
					Role:       "tool",
					ToolCallId: &toolCallID,
					Content:    &openai.MessageContent{String: ptr(`{"temp":20}`)},
				},
			},
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.FunctionTool{
						Name:        "get_weather",
						Description: &desc,
						Parameters:  params,
					},
				},
			},
		}

		built := buildCohereV2ChatRequest(req, true)
		assert.True(t, built.Stream)
		require.NotNil(t, built.MaxTokens)
		assert.Equal(t, int32(256), *built.MaxTokens)
		assert.Equal(t, []string{"END"}, built.StopSequences)
		require.NotNil(t, built.ResponseFormat)
		assert.Equal(t, "json_object", built.ResponseFormat.Type)
		require.Len(t, built.Messages, 3)
		parts, ok := built.Messages[0].Content.([]map[string]any)
		require.True(t, ok, "vision message should preserve multimodal content blocks")
		require.Len(t, parts, 3)
		assert.Equal(t, "text", parts[0]["type"])
		assert.Equal(t, "Hello ", parts[0]["text"])
		assert.Equal(t, "image_url", parts[1]["type"])
		assert.Equal(t, "https://example.invalid/a.png", parts[1]["image_url"].(map[string]any)["url"])
		assert.Equal(t, "text", parts[2]["type"])
		assert.Equal(t, "world", parts[2]["text"])
		require.Len(t, built.Messages[1].ToolCalls, 1)
		assert.Equal(t, "get_weather", built.Messages[1].ToolCalls[0].Function.Name)
		require.NotNil(t, built.Messages[2].ToolCallID)
		assert.Equal(t, "call_1", *built.Messages[2].ToolCallID)
		require.Len(t, built.Tools, 1)
		assert.Equal(t, "get_weather", built.Tools[0].Function.Name)
	})

	t.Run("cohereUsageToOpenAI falls back to BilledUnits", func(t *testing.T) {
		u := cohereUsageToOpenAI(cohereV2Usage{
			BilledUnits: cohereV2UsageTokens{InputTokens: 11, OutputTokens: 7},
		})
		assert.Equal(t, int32(11), u.PromptTokens)
		assert.Equal(t, int32(7), u.CompletionTokens)
		assert.Equal(t, int32(18), u.TotalTokens)
	})

	t.Run("convertCohereFinishReason all cases", func(t *testing.T) {
		assert.Equal(t, "stop", convertCohereFinishReason("COMPLETE"))
		assert.Equal(t, "stop", convertCohereFinishReason("complete"))
		assert.Equal(t, "length", convertCohereFinishReason("MAX_TOKENS"))
		assert.Equal(t, "tool_calls", convertCohereFinishReason("TOOL_CALL"))
		assert.Equal(t, "content_filter", convertCohereFinishReason("ERROR"))
		assert.Equal(t, "content_filter", convertCohereFinishReason("ERROR_TOXIC"))
		assert.Equal(t, "stop", convertCohereFinishReason("UNKNOWN"))
	})

	t.Run("parseCohereEmbeddings v2, v1 fallback, and error", func(t *testing.T) {
		v2, err := parseCohereEmbeddings(json.RawMessage(`{"float":[[0.1,0.2]]}`))
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{0.1, 0.2}}, v2)

		v1, err := parseCohereEmbeddings(json.RawMessage(`[[0.3,0.4]]`))
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{0.3, 0.4}}, v1)

		_, err = parseCohereEmbeddings(json.RawMessage(`"not-embeddings"`))
		require.Error(t, err)
	})
}

func TestCohereV2ChatStreamEmbedRerankPing(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""
	embedMode := "v2"
	chatMode := "text"
	var lastEmbedReq cohereV2EmbedRequest
	var lastRerankReq cohereV2RerankRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer cohere-key", r.Header.Get("Authorization"))
		assert.Equal(t, "ogem", r.Header.Get("X-Client-Name"))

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
		case "/v2/chat":
			var req cohereV2ChatRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					": keep-alive\r\n" +
						"event: message-start\r\n" +
						"data: {\"type\":\"message-start\",\"id\":\"coh-1\",\"delta\":{\"message\":{\"role\":\"assistant\"}}}\r\n\r\n" +
						"data:   \n" +
						"data: {malformed-json}\n" +
						"event: content-delta\n" +
						"data: {\"type\":\"content-delta\",\"index\":0,\"delta\":{}}\n" +
						"data: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{}}}}\n" +
						"data:{\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"thinking\":\"pondering\"}}}}\n\n" +
						"data: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"text\":\"Hello Cohere\"}}}}\n\n" +
						"data: {\"type\":\"tool-call-start\",\"index\":0,\"delta\":{}}\n" +
						"data: {\"type\":\"tool-call-start\",\"index\":0,\"delta\":{\"message\":{\"tool_calls\":{\"id\":\"tc-1\",\"function\":{\"name\":\"search\",\"arguments\":\"{\\\"q\\\":\"}}}}}\n" +
						"data: {\"type\":\"tool-call-delta\",\"index\":0,\"delta\":{}}\n" +
						"data: {\"type\":\"tool-call-delta\",\"index\":0,\"delta\":{\"message\":{\"tool_calls\":{\"function\":{\"arguments\":\"\\\"go\\\"}\"}}}}}\n" +
						"event: message-end\n" +
						"data: {\"type\":\"message-end\",\"delta\":{\"finish_reason\":\"TOOL_CALL\",\"usage\":{\"tokens\":{\"input_tokens\":5,\"output_tokens\":3}}}}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			if req.Model == "command-a-03-2025" && req.MaxTokens != nil && *req.MaxTokens == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":"ping-1","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}`))
				return
			}
			if chatMode == "tool_and_thinking" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":            "coh-chat-tool",
					"finish_reason": "TOOL_CALL",
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{
							{"type": "thinking", "thinking": "deep thought"},
						},
						"tool_calls": []map[string]any{
							{
								"id":       "tc-99",
								"type":     "function",
								"function": map[string]any{"name": "lookup", "arguments": `{"id":1}`},
							},
						},
					},
					"usage": map[string]any{
						"billed_units": map[string]any{"input_tokens": 9, "output_tokens": 4},
					},
				})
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
			lastEmbedReq = cohereV2EmbedRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastEmbedReq))
			switch embedMode {
			case "v1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         "emb-v1",
					"embeddings": [][]float32{{0.7, 0.8}},
					"meta":       map[string]any{"billed_units": map[string]any{"input_tokens": 9}},
				})
			case "bad_embeddings":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         "emb-bad",
					"embeddings": "unexpected-string",
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         "emb-1",
					"embeddings": map[string]any{"float": [][]float32{{0.1, 0.2}}},
					"meta":       map[string]any{"tokens": map[string]any{"input_tokens": 4}},
				})
			}
		case "/v2/rerank":
			lastRerankReq = cohereV2RerankRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastRerankReq))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rr-1",
				"results": []map[string]any{
					{"index": 1, "relevance_score": 0.95},
					{"index": 0, "relevance_score": 0.12},
				},
				"meta": map[string]any{
					"billed_units": map[string]any{"search_units": 3},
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

	t.Run("chat completion text, thinking+tools, and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		msg := "Hello"
		chatResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "command-a-03-2025",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "Command A response", *chatResp.Choices[0].Message.Content.String)
		assert.Equal(t, int32(18), chatResp.Usage.TotalTokens)

		chatMode = "tool_and_thinking"
		toolResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "command-a-03-2025",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		chatMode = "text"
		require.NoError(t, err)
		assert.Nil(t, toolResp.Choices[0].Message.Content)
		require.NotNil(t, toolResp.Choices[0].Message.ReasoningContent)
		assert.Equal(t, "deep thought", *toolResp.Choices[0].Message.ReasoningContent)
		require.Len(t, toolResp.Choices[0].Message.ToolCalls, 1)
		assert.Equal(t, "lookup", toolResp.Choices[0].Message.ToolCalls[0].Function.Name)
		assert.Equal(t, "tool_calls", toolResp.Choices[0].FinishReason)
		assert.Equal(t, int32(13), toolResp.Usage.TotalTokens)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"message":"trial key rate limit"}`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "command-a-03-2025"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "command-a-03-2025"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "command-a-03-2025"})
		require.Error(t, err)
	})

	t.Run("chat stream full SSE lifecycle and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		msg := "Hello"
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "command-a-03-2025",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		var text, reasoning, toolArgs strings.Builder
		var toolName string
		var finalFinish string
		var finalUsage *openai.Usage
		for chunk := range respCh {
			if len(chunk.Choices) > 0 {
				d := chunk.Choices[0].Delta
				if d.Content != nil {
					text.WriteString(*d.Content)
				}
				if d.ReasoningContent != nil {
					reasoning.WriteString(*d.ReasoningContent)
				}
				for _, tc := range d.ToolCalls {
					if tc.Function != nil {
						if tc.Function.Name != "" {
							toolName = tc.Function.Name
						}
						toolArgs.WriteString(tc.Function.Arguments)
					}
				}
				if chunk.Choices[0].FinishReason != nil {
					finalFinish = *chunk.Choices[0].FinishReason
				}
			}
			if chunk.Usage != nil {
				finalUsage = chunk.Usage
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "Hello Cohere", text.String())
		assert.Equal(t, "pondering", reasoning.String())
		assert.Equal(t, "search", toolName)
		assert.Equal(t, `{"q":"go"}`, toolArgs.String())
		assert.Equal(t, "tool_calls", finalFinish)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(8), finalUsage.TotalTokens)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"message":"stream error"}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "command-a-03-2025"})
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "command-a-03-2025"})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
	})

	t.Run("embeddings v2, v1 fallback, default model, and errors", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		dim := int32(512)
		embResp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:      "",
			Input:      []string{"hello"},
			Dimensions: &dim,
		})
		require.NoError(t, err)
		assert.Equal(t, defaultEmbed, lastEmbedReq.Model)
		assert.Equal(t, []float32{0.1, 0.2}, embResp.Data[0].Embedding)
		assert.Equal(t, int32(4), embResp.Usage.TotalTokens)

		embedMode = "v1"
		embResp, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "embed-v4.0",
			Input: []string{"fallback"},
		})
		require.NoError(t, err)
		assert.Equal(t, []float32{0.7, 0.8}, embResp.Data[0].Embedding)
		assert.Equal(t, int32(9), embResp.Usage.TotalTokens)

		embedMode = "bad_embeddings"
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "embed-v4.0", Input: []string{"x"}})
		embedMode = "v2"
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode embeddings")

		statusCode = http.StatusBadRequest
		bodyOverride = `{"message":"bad embed"}`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "embed-v4.0", Input: []string{"x"}})
		require.Error(t, err)

		statusCode = http.StatusOK
		bodyOverride = `{not-json`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "embed-v4.0", Input: []string{"x"}})
		bodyOverride = ""
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "embed-v4.0", Input: []string{"x"}})
		require.Error(t, err)
	})

	t.Run("rerank default model, return documents, and errors", func(t *testing.T) {
		var reranker provider.RerankEndpoint = ep

		_, err := reranker.Rerank(context.Background(), nil)
		require.Error(t, err)

		// Default model and ReturnDocuments omitted
		rrResp, err := reranker.Rerank(context.Background(), &openai.RerankRequest{
			Query:     "best doc",
			Documents: []openai.RerankDocument{{Text: "doc A"}, {Text: "doc B"}},
		})
		require.NoError(t, err)
		assert.Equal(t, defaultRerank, lastRerankReq.Model)
		assert.Nil(t, rrResp.Results[0].Document)

		// Explicit model with ReturnDocuments = true
		retDocs := true
		topN := int32(2)
		rrResp, err = reranker.Rerank(context.Background(), &openai.RerankRequest{
			Model:           "rerank-v4.0-pro",
			Query:           "best doc",
			Documents:       []openai.RerankDocument{{Text: "doc A"}, {Text: "doc B"}},
			TopN:            &topN,
			ReturnDocuments: &retDocs,
		})
		require.NoError(t, err)
		assert.Equal(t, "rerank-v4.0-pro", lastRerankReq.Model)
		require.Len(t, rrResp.Results, 2)
		assert.Equal(t, int32(1), rrResp.Results[0].Index)
		require.NotNil(t, rrResp.Results[0].Document)
		assert.Equal(t, "doc B", rrResp.Results[0].Document.Text)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"message":"rerank fail"}`
		_, err = reranker.Rerank(context.Background(), &openai.RerankRequest{Query: "q", Documents: []openai.RerankDocument{{Text: "a"}}})
		require.Error(t, err)

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = reranker.Rerank(context.Background(), &openai.RerankRequest{Query: "q", Documents: []openai.RerankDocument{{Text: "a"}}})
		bodyOverride = ""
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = reranker.Rerank(ctx, &openai.RerankRequest{Query: "q", Documents: []openai.RerankDocument{{Text: "a"}}})
		require.Error(t, err)
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		bodyOverride = `{"message":"invalid token"}`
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

func TestStreamCohereV2SSEEdgeCases(t *testing.T) {
	ep, err := NewEndpoint("cohere", "", "cohere-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("scanner read error reported on errorCh", func(t *testing.T) {
		resp := &http.Response{
			Body: io.NopCloser(iotest.ErrReader(errors.New("stream reset"))),
		}
		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), resp, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error reading stream")
		assert.Contains(t, err.Error(), "stream reset")
	})

	t.Run("pre-cancelled context exits immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		sse := "data: {\"type\":\"message-start\",\"id\":\"coh-cancel\"}\n"
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(sse))}
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		ep.streamCohereV2SSE(ctx, resp, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		assert.Empty(t, errCh)
	})

	t.Run("context cancelled while blocked sending each event type", func(t *testing.T) {
		events := []string{
			`{"type":"message-start","id":"id-1"}`,
			`{"type":"content-delta","delta":{"message":{"content":{"text":"hi"}}}}`,
			`{"type":"tool-call-start","index":0,"delta":{"message":{"tool_calls":{"id":"tc","function":{"name":"f","arguments":"{"}}}}}`,
			`{"type":"tool-call-delta","index":0,"delta":{"message":{"tool_calls":{"function":{"arguments":"}"}}}}}`,
			`{"type":"message-end","delta":{"finish_reason":"COMPLETE"}}`,
		}

		for _, ev := range events {
			ctx, cancel := context.WithCancel(context.Background())
			resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: " + ev + "\n"))}
			respCh := make(chan *openai.ChatCompletionStreamResponse) // unbuffered -> blocks on send
			errCh := make(chan error, 1)

			done := make(chan struct{})
			go func() {
				defer close(done)
				ep.streamCohereV2SSE(ctx, resp, "command-a-03-2025", respCh, errCh)
			}()
			time.Sleep(10 * time.Millisecond)
			cancel()
			<-done
			assert.Empty(t, errCh)
		}
	})
}

func TestCohereV2ParityRerankAndStreamHardening(t *testing.T) {
	t.Run("endpointURL normalizes baseURL with and without /v2", func(t *testing.T) {
		for _, tc := range []struct {
			base string
			want string
		}{
			{"https://api.cohere.com", "https://api.cohere.com/v2/chat"},
			{"https://api.cohere.com/", "https://api.cohere.com/v2/chat"},
			{"https://api.cohere.com/v2", "https://api.cohere.com/v2/chat"},
			{"https://api.cohere.com/v2/", "https://api.cohere.com/v2/chat"},
			{"https://proxy.example.com/cohere", "https://proxy.example.com/cohere/v2/chat"},
		} {
			ep, err := NewEndpoint("cohere", tc.base, "k")
			require.NoError(t, err)
			got, err := ep.endpointURL("chat")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "base=%s", tc.base)
		}
	})

	t.Run("request parity: thinking, tool_choice, json_schema, text-only parts, empty tool type", func(t *testing.T) {
		budget := int32(2048)
		choiceReq := openai.ToolChoiceRequired
		choiceNone := openai.ToolChoiceNone
		schema := orderedmap.New()
		schema.Set("type", "object")
		p1, p2 := "hello ", "cohere"

		built := buildCohereV2ChatRequest(&openai.ChatCompletionRequest{
			Model:      "command-a-reasoning-08-2025",
			Thinking:   &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			ToolChoice: &openai.ToolChoice{Value: &choiceReq},
			ResponseFormat: &openai.ResponseFormat{
				Type:       "json_schema",
				JsonSchema: &openai.JsonSchema{Name: "out", Schema: schema},
			},
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{{Type: "text", Text: &p1}, {Type: "text", Text: &p2}},
					},
				},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: "tc_1", Type: "", Function: &openai.FunctionCall{Name: "fn", Arguments: "{}"}},
					},
				},
			},
			Tools: []openai.Tool{
				{Type: "", Function: openai.FunctionTool{Name: "fn"}},
			},
		}, false)

		require.NotNil(t, built.Thinking)
		assert.Equal(t, "enabled", built.Thinking.Type)
		require.NotNil(t, built.Thinking.TokenBudget)
		assert.Equal(t, int32(2048), *built.Thinking.TokenBudget)
		assert.Equal(t, "REQUIRED", built.ToolChoice)
		require.NotNil(t, built.ResponseFormat)
		assert.Equal(t, "json_object", built.ResponseFormat.Type)
		assert.Equal(t, schema, built.ResponseFormat.Schema)
		assert.Equal(t, "hello cohere", built.Messages[0].Content)
		assert.Equal(t, "function", built.Messages[1].ToolCalls[0].Type)
		assert.Equal(t, "function", built.Tools[0].Type)

		// Thinking disabled + ToolChoice NONE + named function -> REQUIRED.
		built2 := buildCohereV2ChatRequest(&openai.ChatCompletionRequest{
			Model:      "command-a-03-2025",
			Thinking:   &openai.ThinkingConfig{Type: "disabled"},
			ToolChoice: &openai.ToolChoice{Value: &choiceNone},
		}, false)
		require.NotNil(t, built2.Thinking)
		assert.Equal(t, "disabled", built2.Thinking.Type)
		assert.Nil(t, built2.Thinking.TokenBudget)
		assert.Equal(t, "NONE", built2.ToolChoice)

		built3 := buildCohereV2ChatRequest(&openai.ChatCompletionRequest{
			Model:      "command-a-03-2025",
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "specific"}}},
		}, false)
		assert.Equal(t, "REQUIRED", built3.ToolChoice)
	})

	t.Run("rerank uses MaxTokensPerDoc not MaxChunksPerDoc and populates Usage from SearchUnits", func(t *testing.T) {
		var seenBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v2/rerank", r.URL.Path)
			assert.Equal(t, "ogem", r.Header.Get("X-Client-Name"))
			seenBody = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenBody))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rr-usage",
				"results": []map[string]any{
					{"index": 0, "relevance_score": 0.99},
				},
				"meta": map[string]any{
					"billed_units": map[string]any{"search_units": 5},
				},
			})
		}))
		defer srv.Close()

		// Base URL WITHOUT /v2 must still route to /v2/rerank.
		ep, err := NewEndpoint("cohere", srv.URL, "cohere-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		chunks := int32(10)
		resp, err := ep.Rerank(context.Background(), &openai.RerankRequest{
			Query:           "q",
			Documents:       []openai.RerankDocument{{Text: "doc"}},
			MaxChunksPerDoc: &chunks,
		})
		require.NoError(t, err)
		assert.NotContains(t, seenBody, "max_tokens_per_doc", "MaxChunksPerDoc must NEVER be sent as max_tokens_per_doc")
		require.NotNil(t, resp.Usage)
		assert.Equal(t, int32(5), resp.Usage.PromptTokens)
		assert.Equal(t, int32(5), resp.Usage.TotalTokens)

		maxTok := int32(4096)
		_, err = ep.Rerank(context.Background(), &openai.RerankRequest{
			Query:           "q",
			Documents:       []openai.RerankDocument{{Text: "doc"}},
			MaxChunksPerDoc: &chunks,
			MaxTokensPerDoc: &maxTok,
		})
		require.NoError(t, err)
		assert.Equal(t, float64(4096), seenBody["max_tokens_per_doc"])
	})

	t.Run("embeddings base64 encoding format", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v2/embed", r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "emb-b64",
				"embeddings": map[string]any{"float": [][]float32{{0.25, 0.75}}},
				"meta":       map[string]any{"tokens": map[string]any{"input_tokens": 2}},
			})
		}))
		defer srv.Close()

		ep, err := NewEndpoint("cohere", srv.URL, "cohere-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		fmtB64 := "base64"
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "embed-v4.0",
			Input:          []string{"hello"},
			EncodingFormat: &fmtB64,
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "base64", resp.Data[0].EncodingFormat)
		assert.NotEmpty(t, resp.Data[0].RawBase64)
	})

	t.Run("stream 0-based tool call indices independent of Cohere content block index", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"type":"message-start","id":"coh-idx"}`,
			`data: {"type":"content-delta","index":0,"delta":{"message":{"content":{"thinking":"think"}}}}`,
			`data: {"type":"content-delta","index":1,"delta":{"message":{"content":{"text":"hi"}}}}`,
			`data: {"type":"tool-call-start","index":2,"delta":{"message":{"tool_calls":{"id":"tc_a","function":{"name":"f1","arguments":"{"}}}}}`,
			`data: {"type":"tool-call-delta","index":2,"delta":{"message":{"tool_calls":{"function":{"arguments":"}"}}}}}`,
			`data: {"type":"tool-call-start","index":3,"delta":{"message":{"tool_calls":{"id":"tc_b","function":{"name":"f2","arguments":"{}"}}}}}`,
			`data: {"type":"message-end","delta":{"finish_reason":"TOOL_CALL"}}`,
			"",
		}, "\n")

		ep, err := NewEndpoint("cohere", "", "k")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		resp := &http.Response{Body: io.NopCloser(strings.NewReader(sse))}
		respCh := make(chan *openai.ChatCompletionStreamResponse, 16)
		errCh := make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), resp, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)

		require.NoError(t, <-errCh)
		var gotIndices []int32
		for ch := range respCh {
			if len(ch.Choices) > 0 {
				for _, tc := range ch.Choices[0].Delta.ToolCalls {
					require.NotNil(t, tc.Index)
					gotIndices = append(gotIndices, *tc.Index)
				}
			}
		}
		assert.Equal(t, []int32{0, 0, 1}, gotIndices)
	})

	t.Run("stream truncation without message-end, inline errors, and idle timeout", func(t *testing.T) {
		ep, err := NewEndpoint("cohere", "", "k")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		// Premature EOF without message-end -> ErrStreamTruncated.
		sseTrunc := "data: {\"type\":\"message-start\",\"id\":\"t1\"}\ndata: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"text\":\"partial\"}}}}\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh := make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), &http.Response{Body: io.NopCloser(strings.NewReader(sseTrunc))}, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		err = <-errCh
		require.Error(t, err)
		assert.ErrorIs(t, err, provider.ErrStreamTruncated)

		// Inline JSON error event.
		sseErr := "event: error\ndata: {\"type\":\"error\",\"message\":\"rate limit exceeded\"}\n"
		respCh = make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh = make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), &http.Response{Body: io.NopCloser(strings.NewReader(sseErr))}, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rate limit exceeded")

		// Inline error object field.
		sseErrObj := "data: {\"error\":{\"message\":\"overloaded\"}}\n"
		respCh = make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh = make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), &http.Response{Body: io.NopCloser(strings.NewReader(sseErrObj))}, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "overloaded")

		// Non-JSON payload on event: error.
		sseErrRaw := "event: error\ndata: plain error text\n"
		respCh = make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh = make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), &http.Response{Body: io.NopCloser(strings.NewReader(sseErrRaw))}, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "plain error text")

		// Per-read idle timeout emits ErrStreamIdleTimeout.
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		ep.streamIdleTimeout = 40 * time.Millisecond
		respCh = make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh = make(chan error, 1)
		ep.streamCohereV2SSE(context.Background(), &http.Response{Body: pr}, "command-a-03-2025", respCh, errCh)
		close(respCh)
		close(errCh)
		err = <-errCh
		require.Error(t, err)
		assert.ErrorIs(t, err, provider.ErrStreamIdleTimeout)
	})
}

func ptr(s string) *string { return &s }
