package provider_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/compat"
	provideropenai "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/utils"
)

func TestStreamRawOpenAICompatibleSSE(t *testing.T) {
	t.Run("forwards exact raw JSON frames and extracts ID, Model, Usage, FinishReason", func(t *testing.T) {
		f1 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"hello "},"finish_reason":null}]}`
		f2 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"mentioned \"finish_reason\":\"fake\" and \"usage\":{}"},"finish_reason":null}]}`
		f3 := `{"id":"chatcmpl-raw-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":8,"total_tokens":23}}`
		sse := ": keep-alive comment\n\n" +
			"data: " + f1 + "\n\n" +
			"data: " + f2 + "\n\n" +
			"data: " + f3 + "\n\n" +
			"data: [DONE]\n\n"

		var got []string
		summary, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error {
				got = append(got, string(data))
				return nil
			},
		)
		require.NoError(t, err)
		require.Equal(t, []string{f1, f2, f3}, got)
		assert.Equal(t, "chatcmpl-raw-1", summary.ID)
		assert.Equal(t, "gpt-4o", summary.Model)
		assert.Equal(t, "stop", summary.FinishReason)
		assert.Equal(t, 3, summary.ChunkCount)
		require.NotNil(t, summary.Usage)
		assert.Equal(t, int32(15), summary.Usage.PromptTokens)
		assert.Equal(t, int32(8), summary.Usage.CompletionTokens)
		assert.Equal(t, int32(23), summary.Usage.TotalTokens)
	})

	t.Run("estimates output tokens when upstream omits usage", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"chatcmpl-est","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"12345678"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-est","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"reasoning_content":"abcdefgh"},"finish_reason":"length"}]}`,
			`data: [DONE]`,
		}, "\n")

		summary, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error { return nil },
		)
		require.NoError(t, err)
		assert.Nil(t, summary.Usage)
		assert.Equal(t, "length", summary.FinishReason)
		assert.Equal(t, 2, summary.ChunkCount)
		assert.Equal(t, 4, summary.EstimatedOutput)
	})

	t.Run("stops cleanly when onFrame callback returns error", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"chatcmpl-cb","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-cb","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"b"},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}, "\n")

		cbErr := errors.New("client disconnected")
		calls := 0
		summary, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error {
				calls++
				return cbErr
			},
		)
		require.ErrorIs(t, err, cbErr)
		assert.Equal(t, 1, calls)
		assert.Equal(t, 1, summary.ChunkCount)
	})

	t.Run("returns typed HTTPStatusError on inline SSE error frame", func(t *testing.T) {
		sse := "data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"type\":\"rate_limit_error\",\"message\":\"slow down\"}}\n\n"
		called := 0
		_, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error {
				called++
				return nil
			},
		)
		require.Error(t, err)
		assert.Zero(t, called)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.True(t, statusErr.IsRateLimit())
	})

	t.Run("returns ErrStreamTruncated on premature EOF without DONE or finish_reason", func(t *testing.T) {
		sse := "data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"
		_, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error { return nil },
		)
		require.ErrorIs(t, err, provider.ErrStreamTruncated)
	})

	t.Run("fails closed with ErrStreamIdleTimeout when upstream stalls", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()

		start := time.Now()
		_, err := provider.StreamRawOpenAICompatibleSSEWithIdleTimeout(
			context.Background(),
			pr,
			35*time.Millisecond,
			func(data []byte) error { return nil },
		)
		require.ErrorIs(t, err, provider.ErrStreamIdleTimeout)
		assert.Less(t, time.Since(start), time.Second)
	})
}

func TestOpenAIAndCompatGenerateRawOpenAIStream(t *testing.T) {
	ssePayload := buildBenchOpenAISSEPayload(5)

	t.Run("openai endpoint forwards raw frames and preserves HTTPStatusError before first frame", func(t *testing.T) {
		var return429 atomic.Bool
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, "Bearer sk-raw-openai", req.Header.Get("Authorization"))
				assert.Equal(t, "text/event-stream", req.Header.Get("Accept"))
				if return429.Load() {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header: http.Header{
							"Content-Type": []string{"application/json"},
							"Retry-After":  []string{"7"},
						},
						Body: io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error","message":"busy"}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(bytes.NewReader(ssePayload)),
				}, nil
			}),
		}

		ep, err := provideropenai.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-raw-openai")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		var rawEP provider.RawOpenAIStreamEndpoint = ep
		req := &openai.ChatCompletionRequest{
			Model:    "gpt-4o",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		}

		// 1. 429 before first frame must return *provider.HTTPStatusError with zero callbacks.
		return429.Store(true)
		cbCount := 0
		_, err = rawEP.GenerateRawOpenAIStream(context.Background(), req, func(data []byte) error {
			cbCount++
			return nil
		})
		require.Error(t, err)
		assert.Zero(t, cbCount)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
		assert.Equal(t, 7*time.Second, statusErr.RetryAfter)

		// 2. Normal 200 raw passthrough.
		return429.Store(false)
		frames := 0
		summary, err := rawEP.GenerateRawOpenAIStream(context.Background(), req, func(data []byte) error {
			frames++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 6, frames)
		assert.Equal(t, 6, summary.ChunkCount)
		assert.Equal(t, "chatcmpl-bench", summary.ID)
		assert.Equal(t, "gpt-6.2-sol", summary.Model)
		assert.Equal(t, "stop", summary.FinishReason)
		require.NotNil(t, summary.Usage)
		assert.Equal(t, int32(170), summary.Usage.TotalTokens)
	})

	t.Run("compat endpoint fails over across keys on 429 before first frame", func(t *testing.T) {
		var attempts atomic.Int32
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := attempts.Add(1)
				if n == 1 {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit on key 1"}}`)),
					}, nil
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
			APIKeys:          []string{"sk-k1", "sk-k2"},
			HTTPClient:       mockClient,
			StreamHTTPClient: mockClient,
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		var rawEP provider.RawOpenAIStreamEndpoint = ep
		frames := 0
		summary, err := rawEP.GenerateRawOpenAIStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "deepseek-chat",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		}, func(data []byte) error {
			frames++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, int32(2), attempts.Load())
		assert.Equal(t, 6, frames)
		assert.Equal(t, "stop", summary.FinishReason)
	})
}

func TestSharedImmutableStaticHeadersRaceSafety(t *testing.T) {
	syncOpenAIBody := []byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	ssePayload := buildBenchOpenAISSEPayload(3)
	syncClaudeBody := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)

	makeHeaderInjectedClient := func(body []byte, ct string) *http.Client {
		base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			// Read headers concurrently to exercise -race against any accidental mutation.
			_ = req.Header.Get("Authorization")
			_ = req.Header.Get("Content-Type")
			_ = req.Header.Get("Accept")
			_ = req.Header.Get("X-Extra-Header")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		})
		return &http.Client{
			Transport: provider.NewHeaderInjectingRoundTripper(base, map[string]string{
				"X-Extra-Header": "extra-value",
			}),
		}
	}

	req := &openai.ChatCompletionRequest{
		Model:    "gpt-4o",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	}

	// 1. OpenAI endpoint concurrent sync + raw stream + SetOrganization/SetProject updates.
	oaiEP, err := provideropenai.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-race-oai")
	require.NoError(t, err)
	oaiEP.SetHTTPClients(
		makeHeaderInjectedClient(syncOpenAIBody, "application/json"),
		makeHeaderInjectedClient(ssePayload, "text/event-stream"),
	)
	defer func() { _ = oaiEP.Shutdown() }()

	// 2. Compat endpoint concurrent sync + raw stream across multi-key pool.
	compatEP, err := compat.NewEndpoint(compat.Config{
		ProviderName:     "deepseek",
		Region:           "default",
		BaseURL:          "https://api.deepseek.com/v1",
		APIKeys:          []string{"sk-c1", "sk-c2"},
		Headers:          map[string]string{"X-Custom": "v1"},
		HTTPClient:       makeHeaderInjectedClient(syncOpenAIBody, "application/json"),
		StreamHTTPClient: makeHeaderInjectedClient(ssePayload, "text/event-stream"),
	})
	require.NoError(t, err)
	defer func() { _ = compatEP.Shutdown() }()

	// 3. Claude Vertex endpoint with oauth2.Transport + headerInjectingRoundTripper.
	raceTestHeaderVal := "unit-test-race-value"
	fakeCreds := &google.Credentials{
		ProjectID:   "proj-race",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: raceTestHeaderVal}),
	}
	vClaudeEP, err := claude.NewVertexEndpointWithCredentials("proj-race", "global", fakeCreds)
	require.NoError(t, err)
	vClaudeEP.SetHTTPClients(
		makeHeaderInjectedClient(syncClaudeBody, "application/json"),
		makeHeaderInjectedClient(syncClaudeBody, "application/json"),
	)
	defer func() { _ = vClaudeEP.Shutdown() }()

	claudeReq := &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				switch (id + i) % 5 {
				case 0:
					_, callErr := oaiEP.GenerateChatCompletion(context.Background(), req)
					assert.NoError(t, callErr)
				case 1:
					_, callErr := oaiEP.GenerateRawOpenAIStream(context.Background(), req, func(data []byte) error { return nil })
					assert.NoError(t, callErr)
				case 2:
					oaiEP.SetOrganization("org-race")
					oaiEP.SetProject("proj-race")
				case 3:
					_, callErr := compatEP.GenerateChatCompletion(context.Background(), req)
					assert.NoError(t, callErr)
					_, callErr = compatEP.GenerateRawOpenAIStream(context.Background(), req, func(data []byte) error { return nil })
					assert.NoError(t, callErr)
				case 4:
					_, callErr := vClaudeEP.GenerateChatCompletion(context.Background(), claudeReq)
					assert.NoError(t, callErr)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStreamRawOpenAICompatibleSSE_PrefixCacheAndEdgeCases(t *testing.T) {
	t.Run("handles logprobs null, usage null, obfuscation, reasoning, escaped quotes, and usage-only final chunk", func(t *testing.T) {
		frames := []string{
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}],"usage":null}`,
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"content":"hello "},"logprobs":null,"finish_reason":null}],"usage":null}`,
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"content":"quoted \"finish_reason\":\"stop\" and \"error\":{}"},"logprobs":null,"finish_reason":null}],"obfuscation":"xY12z"}`,
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"reasoning_content":"thinking step"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{},"logprobs":null,"finish_reason":"stop"}],"usage":null}`,
			`{"id":"chatcmpl-edge-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-6.2-sol","choices":[],"usage":{"prompt_tokens":42,"completion_tokens":19,"total_tokens":61}}`,
		}
		var b strings.Builder
		for _, f := range frames {
			b.WriteString("data: ")
			b.WriteString(f)
			b.WriteString("\n\n")
		}
		b.WriteString("data: [DONE]\n\n")

		var got []string
		summary, err := provider.StreamRawOpenAICompatibleSSEWithModel(
			context.Background(),
			io.NopCloser(strings.NewReader(b.String())),
			"gpt-6.2-sol",
			func(data []byte) error {
				got = append(got, string(data))
				return nil
			},
		)
		require.NoError(t, err)
		require.Equal(t, frames, got)
		assert.Equal(t, "chatcmpl-edge-1", summary.ID)
		assert.Equal(t, "gpt-6.2-sol", summary.Model)
		assert.Equal(t, "stop", summary.FinishReason)
		assert.Equal(t, len(frames), summary.ChunkCount)
		require.NotNil(t, summary.Usage)
		assert.Equal(t, int32(42), summary.Usage.PromptTokens)
		assert.Equal(t, int32(19), summary.Usage.CompletionTokens)
		assert.Equal(t, int32(61), summary.Usage.TotalTokens)
	})

	t.Run("detects mid-stream inline error even after cached prefix is established", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"chatcmpl-miderr","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-miderr","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"more"},"finish_reason":null}],"error":{"code":"rate_limit_exceeded","type":"rate_limit_error","message":"mid-stream abort"}}`,
			`data: [DONE]`,
		}, "\n")

		forwarded := 0
		_, err := provider.StreamRawOpenAICompatibleSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(data []byte) error {
				forwarded++
				return nil
			},
		)
		require.Error(t, err)
		assert.Equal(t, 1, forwarded)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.True(t, statusErr.IsRateLimit())
	})
}

func TestStreamRawAnthropicSSE(t *testing.T) {
	t.Run("infers event type from JSON type when event line is omitted", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"type":"message_start","message":{"id":"msg_noev","model":"claude-sonnet-5-5","usage":{"input_tokens":11,"output_tokens":0,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}`,
			``,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			``,
			`data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":7}}`,
			``,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")

		var gotTypes []string
		summary, err := provider.StreamRawAnthropicSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(eventType, data []byte) error {
				gotTypes = append(gotTypes, string(eventType))
				return nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"message_start", "content_block_delta", "message_delta", "message_stop"}, gotTypes)
		assert.Equal(t, "msg_noev", summary.ID)
		assert.Equal(t, "claude-sonnet-5-5", summary.Model)
		assert.Equal(t, 11, summary.InputTokens)
		assert.Equal(t, 7, summary.OutputTokens)
		assert.Equal(t, 3, summary.CachedInputTokens)
		assert.Equal(t, 2, summary.CacheCreationTokens)
		assert.Equal(t, "max_tokens", summary.StopReason)
		assert.Equal(t, 4, summary.EventCount)
	})

	t.Run("returns ErrStreamTruncated on EOF without message_stop or message_delta", func(t *testing.T) {
		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-5-5\",\"usage\":{\"input_tokens\":5}}}\n\n"
		_, err := provider.StreamRawAnthropicSSE(
			context.Background(),
			io.NopCloser(strings.NewReader(sse)),
			func(eventType, data []byte) error { return nil },
		)
		require.ErrorIs(t, err, provider.ErrStreamTruncated)
	})

	t.Run("returns ErrStreamIdleTimeout when upstream stalls", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()

		start := time.Now()
		_, err := provider.StreamRawAnthropicSSEWithIdleTimeout(
			context.Background(),
			pr,
			35*time.Millisecond,
			func(eventType, data []byte) error { return nil },
		)
		require.ErrorIs(t, err, provider.ErrStreamIdleTimeout)
		assert.Less(t, time.Since(start), time.Second)
	})
}
