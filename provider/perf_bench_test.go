package provider_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/provider/internal/gemini"
	provideropenai "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func benchStringPtr(s string) *string { return &s }
func benchInt32Ptr(v int32) *int32    { return &v }
func benchFloat32Ptr(v float32) *float32 {
	return &v
}

func buildBenchOpenAISSEPayload(chunks int) []byte {
	var b strings.Builder
	b.Grow(chunks * 180)
	b.WriteString("data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
	for i := 0; i < chunks-1; i++ {
		fmt.Fprintf(&b, "data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"token-%d \"}}]}\n\n", i)
	}
	b.WriteString("data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"gpt-6.2-sol\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":50,\"total_tokens\":170}}\n\n")
	b.WriteString("data: [DONE]\n\n")
	return []byte(b.String())
}

func buildBenchAnthropicSSEPayload(chunks int) []byte {
	var b strings.Builder
	b.Grow(chunks * 160)
	b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_bench_01\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":120,\"output_tokens\":0,\"cache_read_input_tokens\":40,\"cache_creation_input_tokens\":10}}}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for i := 0; i < chunks; i++ {
		fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"chunk-%d \"}}\n\n", i)
	}
	b.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	b.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":50}}\n\n")
	b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	return []byte(b.String())
}

func buildBenchChatRequest(model string) *openai.ChatCompletionRequest {
	schema := orderedmap.New()
	schema.Set("type", "object")
	props := orderedmap.New()
	city := orderedmap.New()
	city.Set("type", "string")
	city.Set("description", "City name")
	units := orderedmap.New()
	units.Set("type", "string")
	props.Set("city", city)
	props.Set("units", units)
	schema.Set("properties", props)
	schema.Set("required", []any{"city"})

	return &openai.ChatCompletionRequest{
		Model:       model,
		Temperature: benchFloat32Ptr(0.7),
		MaxTokens:   benchInt32Ptr(512),
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: benchStringPtr("You are a helpful engineering assistant.")}},
			{Role: "user", Content: &openai.MessageContent{String: benchStringPtr("Explain connection pooling and SSE parsing optimizations.")}},
			{Role: "assistant", Content: &openai.MessageContent{String: benchStringPtr("Sure, let me break down the key bottlenecks.")}},
			{Role: "user", Content: &openai.MessageContent{String: benchStringPtr("Give a concise 50-token summary.")}},
		},
		Tools: []openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:        "get_weather",
					Description: benchStringPtr("Look up current weather"),
					Parameters:  schema,
				},
			},
		},
	}
}

func BenchmarkProviderSSEParser50Chunks(b *testing.B) {
	payload := buildBenchOpenAISSEPayload(50)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		respCh := make(chan *openai.ChatCompletionStreamResponse, 64)
		errCh := make(chan error, 1)
		provider.StreamOpenAICompatibleSSE(ctx, io.NopCloser(bytes.NewReader(payload)), respCh, errCh)
		close(respCh)
		close(errCh)
		if err := <-errCh; err != nil {
			b.Fatalf("unexpected stream error: %v", err)
		}
		count := 0
		for range respCh {
			count++
		}
		if count != 51 {
			b.Fatalf("expected 51 chunks, got %d", count)
		}
	}
}

func BenchmarkProviderOpenAISync(b *testing.B) {
	respBody := []byte(`{"id":"chatcmpl-sync-1","object":"chat.completion","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"message":{"role":"assistant","content":"Connection pooling reuses TCP and TLS handshakes across concurrent requests."},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":18,"total_tokens":138}}`)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}, nil
		}),
	}

	ep, err := provideropenai.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-bench-key")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("gpt-6.2-sol")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := ep.GenerateChatCompletion(ctx, req)
		if err != nil {
			b.Fatalf("sync completion failed: %v", err)
		}
		if len(resp.Choices) != 1 {
			b.Fatalf("expected 1 choice, got %d", len(resp.Choices))
		}
	}
}

func BenchmarkProviderOpenAIStream50Chunks(b *testing.B) {
	ssePayload := buildBenchOpenAISSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := provideropenai.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-bench-key")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("gpt-6.2-sol")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		count := 0
		for range respCh {
			count++
		}
		if err := <-errCh; err != nil {
			b.Fatalf("stream failed: %v", err)
		}
		if count != 51 {
			b.Fatalf("expected 51 chunks, got %d", count)
		}
	}
}

func BenchmarkProviderOpenAIRawStream50Chunks(b *testing.B) {
	ssePayload := buildBenchOpenAISSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := provideropenai.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-bench-key")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("gpt-6.2-sol")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count := 0
		summary, err := ep.GenerateRawOpenAIStream(ctx, req, func(data []byte) error {
			count++
			return nil
		})
		if err != nil {
			b.Fatalf("raw stream failed: %v", err)
		}
		if count != 51 || summary.ChunkCount != 51 {
			b.Fatalf("expected 51 chunks, got count=%d summary=%d", count, summary.ChunkCount)
		}
	}
}

func BenchmarkProviderCompatStream50Chunks(b *testing.B) {
	ssePayload := buildBenchOpenAISSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := compat.NewEndpoint(compat.Config{
		ProviderName:     "deepseek",
		Region:           "default",
		BaseURL:          "https://api.deepseek.com/v1",
		APIKeys:          []string{"sk-key-1", "sk-key-2", "sk-key-3"},
		HTTPClient:       mockClient,
		StreamHTTPClient: mockClient,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("deepseek-chat")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		count := 0
		for range respCh {
			count++
		}
		if err := <-errCh; err != nil {
			b.Fatalf("compat stream failed: %v", err)
		}
		if count != 51 {
			b.Fatalf("expected 51 chunks, got %d", count)
		}
	}
}

func BenchmarkProviderCompatRawStream50Chunks(b *testing.B) {
	ssePayload := buildBenchOpenAISSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := compat.NewEndpoint(compat.Config{
		ProviderName:     "deepseek",
		Region:           "default",
		BaseURL:          "https://api.deepseek.com/v1",
		APIKeys:          []string{"sk-key-1", "sk-key-2", "sk-key-3"},
		HTTPClient:       mockClient,
		StreamHTTPClient: mockClient,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("deepseek-chat")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count := 0
		summary, err := ep.GenerateRawOpenAIStream(ctx, req, func(data []byte) error {
			count++
			return nil
		})
		if err != nil {
			b.Fatalf("compat raw stream failed: %v", err)
		}
		if count != 51 || summary.ChunkCount != 51 {
			b.Fatalf("expected 51 chunks, got count=%d summary=%d", count, summary.ChunkCount)
		}
	}
}

func BenchmarkProviderCompatSync(b *testing.B) {
	respBody := []byte(`{"id":"chatcmpl-compat-1","object":"chat.completion","created":1760000000,"model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"Pooled transports eliminate repeated TLS handshakes."},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":14,"total_tokens":134}}`)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}, nil
		}),
	}

	ep, err := compat.NewEndpoint(compat.Config{
		ProviderName:     "deepseek",
		Region:           "default",
		BaseURL:          "https://api.deepseek.com/v1",
		APIKeys:          []string{"sk-key-1", "sk-key-2", "sk-key-3"},
		HTTPClient:       mockClient,
		StreamHTTPClient: mockClient,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("deepseek-chat")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := ep.GenerateChatCompletion(ctx, req)
		if err != nil {
			b.Fatalf("compat sync failed: %v", err)
		}
		if len(resp.Choices) != 1 {
			b.Fatalf("expected 1 choice, got %d", len(resp.Choices))
		}
	}
}

type benchGeminiModels struct {
	syncResp     *genai.GenerateContentResponse
	streamChunks []*genai.GenerateContentResponse
}

func (m *benchGeminiModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.syncResp, nil
}

func (m *benchGeminiModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		for _, chunk := range m.streamChunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

func (m *benchGeminiModels) EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	return nil, nil
}

func (m *benchGeminiModels) GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
	return nil, nil
}

func BenchmarkProviderGeminiRequestResponse(b *testing.B) {
	models := &benchGeminiModels{
		syncResp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index: 0,
					Content: &genai.Content{
						Role:  "model",
						Parts: []*genai.Part{{Text: "Here is the summary of streaming optimizations."}},
					},
					FinishReason: genai.FinishReasonStop,
				},
			},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     120,
				CandidatesTokenCount: 24,
				TotalTokenCount:      144,
			},
		},
	}
	ep := gemini.New(gemini.Config{
		ProviderName: "vertex",
		DisplayName:  "Vertex AI",
		Region:       "global",
		Models:       models,
	})
	req := buildBenchChatRequest("gemini-3.8-flash")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := ep.GenerateChatCompletion(ctx, req)
		if err != nil {
			b.Fatalf("gemini sync failed: %v", err)
		}
		if len(resp.Choices) != 1 {
			b.Fatalf("expected 1 choice, got %d", len(resp.Choices))
		}
	}
}

func BenchmarkProviderGeminiStream50Chunks(b *testing.B) {
	chunks := make([]*genai.GenerateContentResponse, 50)
	for i := 0; i < 49; i++ {
		chunks[i] = &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index: 0,
					Content: &genai.Content{
						Role:  "model",
						Parts: []*genai.Part{{Text: fmt.Sprintf("token-%d ", i)}},
					},
				},
			},
		}
	}
	chunks[49] = &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Index: 0,
				Content: &genai.Content{
					Role:  "model",
					Parts: []*genai.Part{{Text: "done."}},
				},
				FinishReason: genai.FinishReasonStop,
			},
		},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     120,
			CandidatesTokenCount: 50,
			TotalTokenCount:      170,
		},
	}

	models := &benchGeminiModels{streamChunks: chunks}
	ep := gemini.New(gemini.Config{
		ProviderName: "vertex",
		DisplayName:  "Vertex AI",
		Region:       "global",
		Models:       models,
	})
	req := buildBenchChatRequest("gemini-3.8-flash")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		count := 0
		for range respCh {
			count++
		}
		if err := <-errCh; err != nil {
			b.Fatalf("gemini stream failed: %v", err)
		}
		if count < 50 {
			b.Fatalf("expected at least 50 chunks, got %d", count)
		}
	}
}

func BenchmarkProviderClaudeRequestResponse(b *testing.B) {
	respBody := []byte(`{"id":"msg_bench_sync","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"Pooled HTTP transports and zero SDK retries prevent tail latency spikes."}],"usage":{"input_tokens":120,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":10}}`)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}, nil
		}),
	}

	ep, err := claude.NewEndpoint("sk-ant-bench")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("claude-sonnet-5-5")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := ep.GenerateChatCompletion(ctx, req)
		if err != nil {
			b.Fatalf("claude sync failed: %v", err)
		}
		if len(resp.Choices) != 1 {
			b.Fatalf("expected 1 choice, got %d", len(resp.Choices))
		}
	}
}

func BenchmarkProviderClaudeStream50Chunks(b *testing.B) {
	ssePayload := buildBenchAnthropicSSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := claude.NewEndpoint("sk-ant-bench")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("claude-sonnet-5-5")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		count := 0
		for range respCh {
			count++
		}
		if err := <-errCh; err != nil {
			b.Fatalf("claude stream failed: %v", err)
		}
		if count < 50 {
			b.Fatalf("expected at least 50 chunks, got %d", count)
		}
	}
}

func BenchmarkProviderClaudeRawStream50Chunks(b *testing.B) {
	ssePayload := buildBenchAnthropicSSEPayload(50)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(ssePayload)),
			}, nil
		}),
	}

	ep, err := claude.NewEndpoint("sk-ant-bench")
	if err != nil {
		b.Fatal(err)
	}
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := buildBenchChatRequest("claude-sonnet-5-5")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count := 0
		summary, err := ep.GenerateRawAnthropicStream(ctx, req, func(eventType, data []byte) error {
			count++
			return nil
		})
		if err != nil {
			b.Fatalf("claude raw stream failed: %v", err)
		}
		if count != 55 || summary.EventCount != 55 {
			b.Fatalf("expected 55 events, got count=%d summary=%d", count, summary.EventCount)
		}
	}
}
