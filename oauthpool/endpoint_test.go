package oauthpool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yanolja/ogem/openai"
)

func strPtr(s string) *string { return &s }

func TestEndpointOpenAICompatFailoverNonStreamingAndStreaming(t *testing.T) {
	var (
		mu          sync.Mutex
		seenAuths   []string
		streamAuths []string
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		isStream, _ := reqBody["stream"].(bool)
		auth := r.Header.Get("Authorization")

		mu.Lock()
		if isStream {
			streamAuths = append(streamAuths, auth)
		} else {
			seenAuths = append(seenAuths, auth)
		}
		mu.Unlock()

		// Account 1 returns HTTP 429 on model "gpt-5" (rate limited), succeeds on "gpt-5-mini"!
		if auth == "Bearer acct-1-token" && reqBody["model"] == "gpt-5" {
			w.Header().Set("Retry-After", "120")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": "Rate limit exceeded for gpt-5",
					"type":    "rate_limit_error",
					"code":    "rate_limit_exceeded",
				},
			})
			return
		}

		// Account 1 returns HTTP 400 on model "bad-request-model" (client error -> must NOT fail over!)
		if reqBody["model"] == "bad-request-model" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "invalid parameter", "type": "invalid_request_error"},
			})
			return
		}

		if isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}]}`,
				`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1700000000,"model":"gpt-5","choices":[{"index":0,"delta":{"content":"from acct 2!"},"finish_reason":"stop"}]}`,
			}
			for _, c := range chunks {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-ok-1",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   reqBody["model"],
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "served by " + auth},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer mockUpstream.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "ep-failover-key"
	cfg.SelectionStrategy = StrategyFillFirst
	cfg.Providers[ProviderCodex] = ProviderOAuthConfig{
		APIBaseURL: mockUpstream.URL,
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	now := time.Now().UTC()
	// #nosec G101 -- synthetic test token for failover test
	_, _ = pool.AddAccount(&Account{
		ID: "codex-acct-1", Provider: ProviderCodex, AccessToken: "acct-1-token",
		ExpiresAt: now.Add(time.Hour), Priority: 1, Enabled: true, Status: StatusActive,
	})
	// #nosec G101 -- synthetic test token for failover test
	_, _ = pool.AddAccount(&Account{
		ID: "codex-acct-2", Provider: ProviderCodex, AccessToken: "acct-2-token",
		ExpiresAt: now.Add(time.Hour), Priority: 2, Enabled: true, Status: StatusActive,
	})

	ep, err := NewEndpoint(pool, ProviderCodex)
	if err != nil {
		t.Fatalf("NewEndpoint failed: %v", err)
	}
	defer func() { _ = ep.Shutdown() }()

	if ep.Provider() != "oauth-codex" {
		t.Fatalf("expected Provider()=oauth-codex, got %q", ep.Provider())
	}
	if _, err := ep.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	// 1. Non-streaming: acct-1 hits 429 on gpt-5 -> transparently fails over to acct-2!
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("hi")}}},
	})
	if err != nil {
		t.Fatalf("GenerateChatCompletion failover failed: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content == nil || *resp.Choices[0].Message.Content.String != "served by Bearer acct-2-token" {
		t.Fatalf("expected failover response from acct-2, got %+v", resp)
	}
	mu.Lock()
	if len(seenAuths) != 2 || seenAuths[0] != "Bearer acct-1-token" || seenAuths[1] != "Bearer acct-2-token" {
		t.Fatalf("expected attempt order [acct-1, acct-2], got %v", seenAuths)
	}
	mu.Unlock()

	// 2. Different model (gpt-5-mini) still uses acct-1 (model-scoped cooldown!).
	respMini, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-5-mini",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("hi mini")}}},
	})
	if err != nil {
		t.Fatalf("GenerateChatCompletion(gpt-5-mini) failed: %v", err)
	}
	if *respMini.Choices[0].Message.Content.String != "served by Bearer acct-1-token" {
		t.Fatalf("expected acct-1 used for non-cooled-down model, got %q", *respMini.Choices[0].Message.Content.String)
	}

	// 3. Streaming failover: clear cooldown on acct-1 first so streaming hits acct-1 429 and transparently fails over to acct-2!
	pool.ClearCooldown("codex-acct-1", "")
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("stream")}}},
	})
	var sb strings.Builder
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				sb.WriteString(*ch.Delta.Content)
			}
		}
	}
	if streamErr := <-errCh; streamErr != nil {
		t.Fatalf("streaming failover failed: %v", streamErr)
	}
	if sb.String() != "Hello from acct 2!" {
		t.Fatalf("unexpected streamed text: %q", sb.String())
	}
	mu.Lock()
	if len(streamAuths) != 2 || streamAuths[0] != "Bearer acct-1-token" || streamAuths[1] != "Bearer acct-2-token" {
		t.Fatalf("expected streaming failover attempts [acct-1, acct-2], got %v", streamAuths)
	}
	mu.Unlock()

	// 4. Client 400 error returns immediately without cooling down account.
	pool.ClearCooldown("codex-acct-1", "")
	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "bad-request-model",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("bad")}}},
	})
	if err == nil {
		t.Fatal("expected HTTP 400 error")
	}
	if pool.IsCoolingDown("codex-acct-1", "bad-request-model") {
		t.Fatal("400 client error must not cool down the account")
	}

	// 5. Unsupported modalities return structured errors wrapping ErrUnsupportedModality.
	if _, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{}); !errors.Is(err, ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for GenerateEmbedding, got %v", err)
	}
	if _, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{}); !errors.Is(err, ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for GenerateImage, got %v", err)
	}
	if _, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{}); !errors.Is(err, ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for TranscribeAudio, got %v", err)
	}
	if _, err := ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{}); !errors.Is(err, ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for CreateFineTuningJob, got %v", err)
	}
}

func TestEndpoint401ImmediateRefreshAndRetryBeforeFailover(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			// #nosec G101 -- synthetic OAuth test response fixture
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-post-401-token",
				"refresh_token": "rt-v2",
				"expires_in":    3600,
			})
		case "/chat/completions":
			if r.Header.Get("Authorization") == "Bearer expired-access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "token expired"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-refreshed",
				"object":  "chat.completion",
				"created": 1700000000,
				"model":   "gemini-2.5-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok with " + r.Header.Get("Authorization")},
					"finish_reason": "stop",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockServer.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "ep-401-key"
	cfg.Providers[ProviderGemini] = ProviderOAuthConfig{
		ClientID:   "gemini-client",
		TokenURL:   mockServer.URL + "/oauth/token",
		APIBaseURL: mockServer.URL,
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	_, _ = pool.AddAccount(&Account{
		ID: "gem-1", Provider: ProviderGemini,
		AccessToken: "expired-access-token", RefreshToken: "rt-v1",
		ExpiresAt: time.Now().Add(time.Hour), Priority: 1, Enabled: true, Status: StatusActive,
	})

	ep, err := NewEndpoint(pool, ProviderGemini)
	if err != nil {
		t.Fatalf("NewEndpoint failed: %v", err)
	}
	defer func() { _ = ep.Shutdown() }()

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gemini-2.5-pro",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("hello")}}},
	})
	if err != nil {
		t.Fatalf("expected 401 -> refresh -> retry success, got %v", err)
	}
	if *resp.Choices[0].Message.Content.String != "ok with Bearer fresh-post-401-token" {
		t.Fatalf("unexpected response content: %q", *resp.Choices[0].Message.Content.String)
	}
}

func TestEndpointClaudeAnthropicWireTranslationAndStreamingFailover(t *testing.T) {
	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("anthropic-version") == "" || !strings.Contains(r.Header.Get("anthropic-beta"), anthropicOAuthBetaHeader) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"missing anthropic oauth headers"}}`))
			return
		}

		// Account 1 returns 529 overloaded -> Endpoint must transparently fail over to Account 2!
		if r.Header.Get("Authorization") == "Bearer claude-tok-1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"Overloaded"}}`))
			return
		}

		var body struct {
			Model    string `json:"model"`
			System   string `json:"system"`
			Stream   bool   `json:"stream"`
			Messages []any  `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.System != "You are helpful." {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"missing system prompt"}}`))
			return
		}

		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			events := []string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_stream_1","model":"claude-sonnet-4-6","usage":{"input_tokens":12,"cache_read_input_tokens":3}}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan..."}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Claude "}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"OAuth works!"}}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}
			_, _ = w.Write([]byte(strings.Join(events, "\n")))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_123",
			"type":        "message",
			"role":        "assistant",
			"model":       body.Model,
			"stop_reason": "tool_use",
			"content": []map[string]any{
				{"type": "thinking", "thinking": "checking tool"},
				{"type": "text", "text": "Calling weather."},
				{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": map[string]any{"city": "Seoul"}},
			},
			"usage": map[string]any{
				"input_tokens":            20,
				"output_tokens":           15,
				"cache_read_input_tokens": 5,
			},
		})
	}))
	defer mockAnthropic.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "claude-ep-key"
	cfg.Providers[ProviderClaude] = ProviderOAuthConfig{
		APIBaseURL: mockAnthropic.URL,
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	_, _ = pool.AddAccount(&Account{
		ID: "claude-1", Provider: ProviderClaude, AccessToken: "claude-tok-1",
		ExpiresAt: time.Now().Add(time.Hour), Priority: 1, Enabled: true, Status: StatusActive,
	})
	_, _ = pool.AddAccount(&Account{
		ID: "claude-2", Provider: ProviderClaude, AccessToken: "claude-tok-2",
		ExpiresAt: time.Now().Add(time.Hour), Priority: 2, Enabled: true, Status: StatusActive,
	})

	ep, err := NewEndpoint(pool, ProviderClaude)
	if err != nil {
		t.Fatalf("NewEndpoint(claude) failed: %v", err)
	}
	defer func() { _ = ep.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-4-6",
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: strPtr("You are helpful.")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Weather in Seoul?")}},
		},
	}

	// Non-streaming failover (529 -> acct 2) + Anthropic response translation.
	resp, err := ep.GenerateChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("Claude non-streaming failover failed: %v", err)
	}
	if resp.Id != "msg_123" || resp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected translated Claude response: %+v", resp)
	}
	if *resp.Choices[0].Message.Content.String != "Calling weather." {
		t.Fatalf("unexpected text content: %q", *resp.Choices[0].Message.Content.String)
	}
	if resp.Choices[0].Message.ReasoningContent == nil || *resp.Choices[0].Message.ReasoningContent != "checking tool" {
		t.Fatalf("expected thinking mapped to ReasoningContent, got %+v", resp.Choices[0].Message)
	}
	if len(resp.Choices[0].Message.ToolCalls) != 1 || resp.Choices[0].Message.ToolCalls[0].Function.Name != "get_weather" {
		t.Fatalf("expected tool_use translated to ToolCalls, got %+v", resp.Choices[0].Message.ToolCalls)
	}
	if resp.Usage.PromptTokens != 25 || resp.Usage.CompletionTokens != 15 {
		t.Fatalf("expected usage prompt=25 completion=15, got %+v", resp.Usage)
	}

	// Streaming failover + Anthropic SSE translation.
	pool.ClearCooldown("claude-1", "")
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
	var textOut, thinkOut strings.Builder
	var finalUsage *openai.Usage
	var finishReason string
	for chunk := range respCh {
		if chunk.Usage != nil {
			finalUsage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				textOut.WriteString(*ch.Delta.Content)
			}
			if ch.Delta.ReasoningContent != nil {
				thinkOut.WriteString(*ch.Delta.ReasoningContent)
			}
			if ch.FinishReason != nil {
				finishReason = *ch.FinishReason
			}
		}
	}
	if streamErr := <-errCh; streamErr != nil {
		t.Fatalf("Claude streaming failed: %v", streamErr)
	}
	if textOut.String() != "Claude OAuth works!" || thinkOut.String() != "plan..." || finishReason != "stop" {
		t.Fatalf("unexpected Claude stream output text=%q think=%q finish=%q", textOut.String(), thinkOut.String(), finishReason)
	}
	if finalUsage == nil || finalUsage.PromptTokens != 15 || finalUsage.CompletionTokens != 7 {
		t.Fatalf("unexpected Claude stream usage: %+v", finalUsage)
	}
}

func TestEndpointCopilotSendsCopilotTokenAndHeaders(t *testing.T) {
	mockCopilot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer short-lived-copilot-jwt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Copilot-Integration-Id") != "vscode-chat" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-copilot",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "gpt-4o",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "copilot ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer mockCopilot.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "copilot-ep-key"
	cfg.Providers[ProviderCopilot] = ProviderOAuthConfig{
		APIBaseURL: mockCopilot.URL,
	}
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	// #nosec G101 -- synthetic test token fixture
	_, _ = pool.AddAccount(&Account{
		ID:               "gh-1",
		Provider:         ProviderCopilot,
		AccessToken:      "ghu_long_lived_github_token",
		CopilotToken:     "short-lived-copilot-jwt",
		CopilotExpiresAt: time.Now().Add(30 * time.Minute),
		ExpiresAt:        time.Now().Add(30 * time.Minute),
		Enabled:          true,
		Status:           StatusActive,
	})

	endpoints, err := NewEndpoints(pool)
	if err != nil {
		t.Fatalf("NewEndpoints failed: %v", err)
	}
	if len(endpoints) != 4 {
		t.Fatalf("expected 4 endpoints, got %d", len(endpoints))
	}
	ep := endpoints["oauth-copilot"]
	defer func() {
		for _, e := range endpoints {
			_ = e.Shutdown()
		}
	}()

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gpt-4o",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("ping")}}},
	})
	if err != nil {
		t.Fatalf("Copilot GenerateChatCompletion failed: %v", err)
	}
	if *resp.Choices[0].Message.Content.String != "copilot ok" {
		t.Fatalf("unexpected Copilot response: %+v", resp)
	}
}
