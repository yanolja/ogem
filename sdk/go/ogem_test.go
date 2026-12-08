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
	"time"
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

type failingStreamReader struct {
	err error
}

func (f *failingStreamReader) Read(_ []byte) (int, error) { return 0, f.err }
func (f *failingStreamReader) Close() error               { return nil }

func TestNewClientValidationAndConfig(t *testing.T) {
	if _, err := NewClient(Config{APIKey: "k"}); err == nil {
		t.Fatal("expected error when BaseURL is missing")
	}
	if _, err := NewClient(Config{BaseURL: "http://localhost:8080"}); err == nil {
		t.Fatal("expected error when APIKey is missing")
	}

	c, err := NewClient(Config{
		BaseURL:   "http://localhost:8080///",
		APIKey:    "sk-test",
		TenantID:  "tenant-alpha",
		Timeout:   5 * time.Second,
		UserAgent: "custom-agent/2.0",
		Debug:     true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.baseURL != "http://localhost:8080" {
		t.Fatalf("baseURL = %q, want trimmed URL", c.baseURL)
	}
	if c.httpClient.Timeout != 5*time.Second {
		t.Fatalf("timeout = %v, want 5s", c.httpClient.Timeout)
	}
	if c.userAgent != "custom-agent/2.0" {
		t.Fatalf("userAgent = %q, want custom-agent/2.0", c.userAgent)
	}

	c.SetTenantID("tenant-beta")
	if c.tenantID != "tenant-beta" {
		t.Fatalf("tenantID = %q, want tenant-beta", c.tenantID)
	}
	c.SetDebug(false)
	if c.debug {
		t.Fatal("expected debug=false after SetDebug(false)")
	}
}

func TestClient_AllEndpointsAndHeaders(t *testing.T) {
	var seenHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			var req ChatCompletionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(ChatCompletionResponse{
				ID:     "chatcmpl-1",
				Object: "chat.completion",
				Model:  req.Model,
				Choices: []Choice{
					{Index: 0, Message: NewAssistantMessage("hello back")},
				},
				Usage: Usage{PromptTokens: 12, CompletionTokens: 4, TotalTokens: 16},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/embeddings":
			_ = json.NewEncoder(w).Encode(EmbeddingsResponse{
				Object: "list",
				Model:  ModelGeminiEmbedding2,
				Data:   []Embedding{{Object: "embedding", Index: 0, Embedding: []float64{0.1, 0.2}}},
				Usage:  Usage{PromptTokens: 5, TotalTokens: 5},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models/"+ModelClaudeSonnet55:
			_ = json.NewEncoder(w).Encode(Model{
				ID:      ModelClaudeSonnet55,
				Object:  "model",
				OwnedBy: "anthropic",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:  "healthy",
				Version: "2.0.0",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/stats":
			_ = json.NewEncoder(w).Encode(StatsResponse{
				Requests: RequestStats{Total: 100, Successful: 99, Failed: 1, SuccessRate: 0.99},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/cache/stats":
			_ = json.NewEncoder(w).Encode(CacheStatsResponse{
				Hits: 42, Misses: 8, HitRate: 0.84,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tenants/"):
			tenant := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tenants/"), "/usage")
			_ = json.NewEncoder(w).Encode(TenantUsageResponse{
				TenantID:        tenant,
				RequestsThisDay: 55,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		BaseURL:   srv.URL,
		APIKey:    "sk-frontier",
		TenantID:  "acme-corp",
		UserAgent: "ogem-test/1.0",
		Debug:     true,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()

	// ChatCompletion with request builders
	req := NewChatCompletionRequest(ModelClaudeSonnet55, []Message{
		NewSystemMessage("be brief"),
		NewUserMessage("hi"),
		NewAssistantMessage("hello"),
	}).
		WithMaxTokens(128).
		WithTemperature(0.3).
		WithTopP(0.95).
		WithStream(false).
		WithUser("user-1").
		WithTools([]Tool{{Type: "function", Function: Function{Name: "get_time"}}}).
		WithResponseFormat(ResponseFormat{Type: ResponseFormatJSON})

	chatResp, err := client.ChatCompletion(ctx, req)
	if err != nil {
		t.Fatalf("ChatCompletion failed: %v", err)
	}
	if chatResp.ID != "chatcmpl-1" || chatResp.Model != ModelClaudeSonnet55 {
		t.Fatalf("unexpected chat response: %+v", chatResp)
	}
	if seenHeaders.Get("X-Tenant-ID") != "acme-corp" || seenHeaders.Get("User-Agent") != "ogem-test/1.0" || seenHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected headers: %+v", seenHeaders)
	}

	// Embeddings
	embResp, err := client.Embeddings(ctx, NewEmbeddingsRequest(ModelGeminiEmbedding2, "embed me"))
	if err != nil || len(embResp.Data) != 1 {
		t.Fatalf("Embeddings = (%+v, %v)", embResp, err)
	}

	// GetModel
	model, err := client.GetModel(ctx, ModelClaudeSonnet55)
	if err != nil || model.ID != ModelClaudeSonnet55 {
		t.Fatalf("GetModel = (%+v, %v)", model, err)
	}

	// Health
	health, err := client.Health(ctx)
	if err != nil || health.Status != "healthy" {
		t.Fatalf("Health = (%+v, %v)", health, err)
	}

	// Stats
	stats, err := client.Stats(ctx)
	if err != nil || stats.Requests.Total != 100 {
		t.Fatalf("Stats = (%+v, %v)", stats, err)
	}

	// CacheStats
	cacheStats, err := client.CacheStats(ctx)
	if err != nil || cacheStats.Hits != 42 {
		t.Fatalf("CacheStats = (%+v, %v)", cacheStats, err)
	}

	// TenantUsage with default tenantID from client
	usage, err := client.TenantUsage(ctx, "")
	if err != nil || usage.TenantID != "acme-corp" {
		t.Fatalf("TenantUsage default = (%+v, %v)", usage, err)
	}

	// TenantUsage with explicit tenantID
	usage2, err := client.TenantUsage(ctx, "explicit-tenant")
	if err != nil || usage2.TenantID != "explicit-tenant" {
		t.Fatalf("TenantUsage explicit = (%+v, %v)", usage2, err)
	}

	// TenantUsage without tenant ID configured fails cleanly
	client.SetTenantID("")
	if _, err := client.TenantUsage(ctx, ""); err == nil || !strings.Contains(err.Error(), "tenant ID is required") {
		t.Fatalf("expected missing tenant ID error, got %v", err)
	}

	// makeRequest with nil response target succeeds without decoding
	if err := client.makeRequest(ctx, http.MethodGet, "/health", nil, nil); err != nil {
		t.Fatalf("makeRequest(nil response) failed: %v", err)
	}
}

func TestClient_ErrorPathsAndAPIErrorFormatting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plain-error":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream crashed")
		case "/empty-error":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/malformed-json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{not valid json")
		case "/v1/chat/completions":
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"type":    "rate_limit_error",
					"message": "slow down",
				},
			})
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, APIKey: "sk-test"})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	ctx := context.Background()

	// Structured error without code
	_, err = client.ChatCompletion(ctx, NewChatCompletionRequest(ModelGPT62Sol, []Message{NewUserMessage("hi")}))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %v", err)
	}
	if apiErr.Error() != "ogem API error (429): rate_limit_error - slow down" {
		t.Fatalf("unexpected Error(): %q", apiErr.Error())
	}

	// Structured error with code formatting
	withCode := &APIError{StatusCode: 401, Type: "auth_error", Code: "bad_key", Message: "denied"}
	if withCode.Error() != "ogem API error (401): auth_error [bad_key] - denied" {
		t.Fatalf("unexpected Error() with code: %q", withCode.Error())
	}

	// Plain-text HTTP error body
	err = client.makeRequest(ctx, http.MethodGet, "/plain-error", nil, nil)
	if !errors.As(err, &apiErr) || apiErr.Message != "upstream crashed" || apiErr.Type != "api_error" {
		t.Fatalf("plain-text error = %v", err)
	}

	// Empty HTTP error body falls back to http.StatusText
	err = client.makeRequest(ctx, http.MethodGet, "/empty-error", nil, nil)
	if !errors.As(err, &apiErr) || apiErr.Message != http.StatusText(http.StatusServiceUnavailable) {
		t.Fatalf("empty error = %v", err)
	}

	// Malformed JSON on 200 response
	var out HealthResponse
	if err := client.makeRequest(ctx, http.MethodGet, "/malformed-json", nil, &out); err == nil {
		t.Fatal("expected JSON decode error")
	}

	// handleHTTPError when response body read fails
	badResp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Body:       &failingStreamReader{err: errors.New("read failed")},
	}
	if err := client.handleHTTPError(badResp); err == nil || !strings.Contains(err.Error(), "failed to read error response") {
		t.Fatalf("expected read error, got %v", err)
	}

	// Streaming non-200 error path
	if _, err := client.ChatCompletionStream(ctx, NewChatCompletionRequest(ModelGPT62Sol, []Message{NewUserMessage("hi")})); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 APIError from ChatCompletionStream, got %v", err)
	}

	// Streaming marshal error (unmarshalable content)
	badReq := NewChatCompletionRequest(ModelGPT62Sol, []Message{{Role: RoleUser, Content: make(chan int)}})
	if _, err := client.ChatCompletionStream(ctx, badReq); err == nil {
		t.Fatal("expected marshal error in ChatCompletionStream")
	}
	if _, err := client.ChatCompletion(ctx, badReq); err == nil {
		t.Fatal("expected marshal error in ChatCompletion")
	}

	// Invalid HTTP method error in createRequest
	if _, err := client.createRequest(ctx, "BAD\nMETHOD", "/health", nil); err == nil {
		t.Fatal("expected createRequest error on invalid method")
	}

	// Endpoint error propagation across every helper method
	if _, err := client.CreateResponse(ctx, ResponsesRequest{Model: ModelGPT62Sol, Input: "x"}); err == nil {
		t.Fatal("expected CreateResponse error")
	}
	if _, err := client.Rerank(ctx, RerankRequest{Model: ModelRerankV4Pro, Query: "q", Documents: []string{"d"}}); err == nil {
		t.Fatal("expected Rerank error")
	}
	if _, err := client.CountTokens(ctx, TokenCountRequest{Model: ModelGemini38Flash, Input: "x"}); err == nil {
		t.Fatal("expected CountTokens error")
	}
	if _, err := client.Embeddings(ctx, NewEmbeddingsRequest(ModelGeminiEmbedding2, "x")); err == nil {
		t.Fatal("expected Embeddings error")
	}
	if _, err := client.GetModel(ctx, "missing"); err == nil {
		t.Fatal("expected GetModel error")
	}
	if _, err := client.Health(ctx); err == nil {
		t.Fatal("expected Health error")
	}
	if _, err := client.Stats(ctx); err == nil {
		t.Fatal("expected Stats error")
	}
	if _, err := client.CacheStats(ctx); err == nil {
		t.Fatal("expected CacheStats error")
	}
	if _, err := client.TenantUsage(ctx, "t1"); err == nil {
		t.Fatal("expected TenantUsage error")
	}

	// Network failure path (closed server)
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	offlineClient, err := NewClient(Config{BaseURL: closedURL, APIKey: "sk-test", Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if _, err := offlineClient.Health(ctx); err == nil {
		t.Fatal("expected network error on closed server")
	}
	if _, err := offlineClient.ChatCompletionStream(ctx, NewChatCompletionRequest(ModelGPT62Sol, []Message{NewUserMessage("hi")})); err == nil {
		t.Fatal("expected network error on streaming to closed server")
	}
}

func TestChatCompletionStream_EdgeCases(t *testing.T) {
	// Lazy scanner initialization + empty data line + malformed JSON + clean EOF without [DONE]
	payload := "data:\n\ndata: {invalid-json}\n\n" + buildSSEChunk("ok-1", ModelClaudeHaiku55, "hello")
	s := &ChatCompletionStream{
		reader: io.NopCloser(strings.NewReader(payload)),
	}

	chunk, err := s.Recv()
	if err != nil || chunk.ID != "ok-1" {
		t.Fatalf("Recv = (%+v, %v), want ok-1", chunk, err)
	}

	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF at end of stream without [DONE], got %v", err)
	}

	// Closing stream twice is idempotent; Recv after Close returns error
	if err := s.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := s.Recv(); err == nil || !strings.Contains(err.Error(), "stream is closed") {
		t.Fatalf("expected closed stream error, got %v", err)
	}

	// Scanner read error propagation
	errStream := newChatCompletionStream(&failingStreamReader{err: errors.New("connection reset")})
	defer func() { _ = errStream.Close() }()
	if _, err := errStream.Recv(); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("expected scanner error, got %v", err)
	}
}
