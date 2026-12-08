package ogem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// chunkedReader yields fixed-size slices of its payload on every Read call so tests
// deterministically exercise SSE frames split across multiple network reads.
type chunkedReader struct {
	data      []byte
	chunkSize int
	offset    int
	closed    bool
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := r.chunkSize
	if n > len(p) {
		n = len(p)
	}
	remaining := len(r.data) - r.offset
	if n > remaining {
		n = remaining
	}
	copy(p[:n], r.data[r.offset:r.offset+n])
	r.offset += n
	return n, nil
}

func (r *chunkedReader) Close() error {
	r.closed = true
	return nil
}

func buildSSEChunk(id, model, content string) string {
	chunk := ChatCompletionStreamResponse{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: 1796720000,
		Model:   model,
		Choices: []Choice{
			{
				Index: 0,
				Delta: &Message{
					Role:    RoleAssistant,
					Content: content,
				},
			},
		},
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("data: %s\n\n", string(raw))
}

func TestChatCompletionStreamRecv_MultipleEventsInSingleRead(t *testing.T) {
	payload := ": keep-alive\n\n" +
		"event: message\n" +
		buildSSEChunk("chunk-1", ModelGPT62Astra, "Hello") +
		buildSSEChunk("chunk-2", ModelGPT62Astra, ", ") +
		buildSSEChunk("chunk-3", ModelGPT62Astra, "world!") +
		"data: [DONE]\n\n"

	// Deliver the entire stream in one Read call; the old 4 KiB buffer discarded
	// every event after the first.
	rc := &chunkedReader{data: []byte(payload), chunkSize: len(payload)}
	stream := newChatCompletionStream(rc)
	defer func() { _ = stream.Close() }()

	var got strings.Builder
	var ids []string
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected Recv error: %v", err)
		}
		ids = append(ids, chunk.ID)
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta != nil {
			if s, ok := chunk.Choices[0].Delta.Content.(string); ok {
				got.WriteString(s)
			}
		}
	}

	if got.String() != "Hello, world!" {
		t.Fatalf("assembled stream content = %q, want %q", got.String(), "Hello, world!")
	}
	if len(ids) != 3 || ids[0] != "chunk-1" || ids[1] != "chunk-2" || ids[2] != "chunk-3" {
		t.Fatalf("chunk IDs = %v, want [chunk-1 chunk-2 chunk-3]", ids)
	}

	// Subsequent Recv calls after [DONE] must keep returning io.EOF.
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("second Recv after EOF = %v, want io.EOF", err)
	}
}

func TestChatCompletionStreamRecv_SplitAcrossSmallReadsAndCRLF(t *testing.T) {
	payload := strings.ReplaceAll(
		buildSSEChunk("c1", ModelClaudeSonnet55, "fragmented ")+
			"data:"+strings.TrimPrefix(buildSSEChunk("c2", ModelClaudeSonnet55, "frames"), "data: ")+
			"data: [DONE]\n\n",
		"\n", "\r\n",
	)

	// Force tiny 7-byte reads so every JSON line spans many Read calls.
	rc := &chunkedReader{data: []byte(payload), chunkSize: 7}
	stream := newChatCompletionStream(rc)
	defer func() { _ = stream.Close() }()

	var got strings.Builder
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected Recv error: %v", err)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta != nil {
			if s, ok := chunk.Choices[0].Delta.Content.(string); ok {
				got.WriteString(s)
			}
		}
	}

	if got.String() != "fragmented frames" {
		t.Fatalf("assembled content = %q, want %q", got.String(), "fragmented frames")
	}
}

func TestChatCompletionStreamRecv_LargePayload(t *testing.T) {
	// 256 KiB single SSE frame exceeds bufio.MaxScanTokenSize (64 KiB) and verifies
	// the configured 4 MiB scanner buffer.
	largeText := strings.Repeat("x", 256*1024)
	payload := buildSSEChunk("large-1", ModelGemini4Carbon, largeText) +
		buildSSEChunk("large-2", ModelGemini4Carbon, "tail") +
		"data: [DONE]\n\n"

	rc := &chunkedReader{data: []byte(payload), chunkSize: 1024}
	stream := newChatCompletionStream(rc)
	defer func() { _ = stream.Close() }()

	first, err := stream.Recv()
	if err != nil {
		t.Fatalf("first Recv failed: %v", err)
	}
	if first.Choices[0].Delta.Content != largeText {
		t.Fatalf("large chunk length = %d, want %d", len(first.Choices[0].Delta.Content.(string)), len(largeText))
	}

	second, err := stream.Recv()
	if err != nil {
		t.Fatalf("second Recv failed: %v", err)
	}
	if second.Choices[0].Delta.Content != "tail" {
		t.Fatalf("second chunk = %v, want %q", second.Choices[0].Delta.Content, "tail")
	}

	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("final Recv = %v, want io.EOF", err)
	}
}

func TestClient_HTTPStreamingAndHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"type":    "authentication_error",
					"message": "Invalid API key",
					"code":    "invalid_api_key",
				},
			})
			return
		}

		switch r.URL.Path {
		case "/proxy/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, buildSSEChunk("s1", ModelGPT62Astra, "Hi "))
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, buildSSEChunk("s2", ModelGPT62Astra, "Ogem"))
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "/proxy/v1/models":
			_ = json.NewEncoder(w).Encode(ModelsResponse{
				Object: "list",
				Data: []Model{
					{ID: ModelGPT62Astra, Object: "model", OwnedBy: "openai"},
					{ID: ModelClaudeSonnet55, Object: "model", OwnedBy: "anthropic"},
				},
			})
		case "/proxy/v1/rerank":
			_ = json.NewEncoder(w).Encode(RerankResponse{
				ID:    "rr-1",
				Model: ModelRerankV4Pro,
				Results: []RerankResult{
					{Index: 1, RelevanceScore: 0.98, Document: map[string]any{"text": "Go proxy"}},
				},
			})
		case "/proxy/v1/tokens/count":
			_ = json.NewEncoder(w).Encode(TokenCountResponse{
				Model:       ModelGemini38Flash,
				InputTokens: 42,
				TotalTokens: 42,
			})
		case "/proxy/v1/responses":
			_ = json.NewEncoder(w).Encode(ResponsesResponse{
				ID:         "resp_123",
				Object:     "response",
				Status:     "completed",
				Model:      ModelGPT62Sol,
				OutputText: "42",
				Usage:      &ResponsesUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		BaseURL: srv.URL + "/proxy/",
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()

	// Streaming over HTTP with base URL prefix
	stream, err := client.ChatCompletionStream(ctx, NewChatCompletionRequest(
		ModelGPT62Astra,
		[]Message{NewUserMessage("hi")},
	))
	if err != nil {
		t.Fatalf("ChatCompletionStream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var text strings.Builder
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv error: %v", err)
		}
		text.WriteString(chunk.Choices[0].Delta.Content.(string))
	}
	if text.String() != "Hi Ogem" {
		t.Fatalf("stream text = %q, want %q", text.String(), "Hi Ogem")
	}

	// ListModels
	models, err := client.ListModels(ctx)
	if err != nil || len(models.Data) != 2 {
		t.Fatalf("ListModels = (%v, %v), want 2 models", models, err)
	}

	// Rerank
	topN := 1
	rerank, err := client.Rerank(ctx, RerankRequest{
		Model:     ModelRerankV4Pro,
		Query:     "fast AI gateway",
		Documents: []string{"unrelated", "Go proxy"},
		TopN:      &topN,
	})
	if err != nil || len(rerank.Results) != 1 || rerank.Results[0].Index != 1 {
		t.Fatalf("Rerank = (%v, %v), want index 1", rerank, err)
	}

	// CountTokens
	count, err := client.CountTokens(ctx, TokenCountRequest{
		Model:    ModelGemini38Flash,
		Messages: []Message{NewUserMessage("count these tokens")},
	})
	if err != nil || count.InputTokens != 42 {
		t.Fatalf("CountTokens = (%v, %v), want 42 input tokens", count, err)
	}

	// CreateResponse
	resp, err := client.CreateResponse(ctx, ResponsesRequest{
		Model: ModelGPT62Sol,
		Input: "What is 6 * 7?",
	})
	if err != nil || resp.OutputText != "42" {
		t.Fatalf("CreateResponse = (%v, %v), want OutputText=42", resp, err)
	}

	// OpenAI JSON error envelope parsing
	badClient, err := NewClient(Config{BaseURL: srv.URL + "/proxy", APIKey: "wrong-key"})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	_, err = badClient.ListModels(ctx)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != "invalid_api_key" {
		t.Fatalf("APIError = %+v, want status 401 code invalid_api_key", apiErr)
	}
}
