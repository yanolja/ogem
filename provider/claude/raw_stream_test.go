package claude

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/yanolja/ogem/utils"
)

type rawStreamRoundTripFunc func(*http.Request) (*http.Response, error)

func (f rawStreamRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestClaudeGenerateRawAnthropicStream_DirectAnthropic(t *testing.T) {
	events := [][2]string{
		{"message_start", `{"type":"message_start","message":{"id":"msg_direct_01","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":120,"output_tokens":0,"cache_read_input_tokens":40,"cache_creation_input_tokens":15}}}`},
		{"ping", `{"type":"ping"}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello "}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world!"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":55}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}

	var sseBuilder strings.Builder
	for _, ev := range events {
		sseBuilder.WriteString("event: ")
		sseBuilder.WriteString(ev[0])
		sseBuilder.WriteString("\ndata: ")
		sseBuilder.WriteString(ev[1])
		sseBuilder.WriteString("\n\n")
	}
	sseBytes := []byte(sseBuilder.String())

	var (
		capturedURL     string
		capturedHeaders http.Header
		capturedBody    map[string]any
	)
	mockClient := &http.Client{
		Transport: rawStreamRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			capturedURL = req.URL.String()
			capturedHeaders = req.Header.Clone()
			rawBody, readErr := io.ReadAll(req.Body)
			_ = req.Body.Close()
			require.NoError(t, readErr)
			require.NoError(t, json.Unmarshal(rawBody, &capturedBody))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewReader(sseBytes)),
			}, nil
		}),
	}

	ep, err := NewEndpoint("unit-direct-value")
	require.NoError(t, err)
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	var rawEP provider.RawAnthropicStreamEndpoint = ep
	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Say hi")}},
		},
	}

	var got [][2]string
	summary, err := rawEP.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
		got = append(got, [2]string{string(eventType), string(data)})
		return nil
	})
	require.NoError(t, err)

	assert.Equal(t, "https://api.anthropic.com/v1/messages", capturedURL)
	assert.Equal(t, "text/event-stream", capturedHeaders.Get("Accept"))
	assert.Equal(t, "application/json", capturedHeaders.Get("Content-Type"))
	assert.Equal(t, defaultAnthropicVersion, capturedHeaders.Get("Anthropic-Version"))
	assert.Equal(t, "unit-direct-value", capturedHeaders.Get("X-Api-Key"))
	assert.Equal(t, true, capturedBody["stream"])
	assert.Equal(t, "claude-sonnet-5-5", capturedBody["model"])

	require.Equal(t, events, got)
	assert.Equal(t, "msg_direct_01", summary.ID)
	assert.Equal(t, "claude-sonnet-5-5", summary.Model)
	assert.Equal(t, 120, summary.InputTokens)
	assert.Equal(t, 55, summary.OutputTokens)
	assert.Equal(t, 40, summary.CachedInputTokens)
	assert.Equal(t, 15, summary.CacheCreationTokens)
	assert.Equal(t, "end_turn", summary.StopReason)
	assert.Equal(t, len(events), summary.EventCount)
}

func TestClaudeGenerateRawAnthropicStream_VertexGlobalStreamRawPredict(t *testing.T) {
	ssePayload := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_vtx_01","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":80,"output_tokens":0,"cache_read_input_tokens":12,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":30}}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Seoul\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":25}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var (
		capturedURL     string
		capturedHeaders http.Header
		capturedBody    map[string]any
	)
	mockClient := &http.Client{
		Transport: rawStreamRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			capturedURL = req.URL.String()
			capturedHeaders = req.Header.Clone()
			rawBody, readErr := io.ReadAll(req.Body)
			_ = req.Body.Close()
			require.NoError(t, readErr)
			require.NoError(t, json.Unmarshal(rawBody, &capturedBody))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(ssePayload)),
			}, nil
		}),
	}

	vertexTestAuthVal := "unit-vertex-auth-val"
	fakeCreds := &google.Credentials{
		ProjectID:   "proj-global-raw",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: vertexTestAuthVal}),
	}
	ep, err := NewVertexEndpointWithCredentials("proj-global-raw", "global", fakeCreds)
	require.NoError(t, err)
	ep.SetHTTPClients(mockClient, mockClient)
	defer func() { _ = ep.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Weather in Seoul")}},
		},
	}

	var eventTypes []string
	summary, err := ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
		eventTypes = append(eventTypes, string(eventType))
		return nil
	})
	require.NoError(t, err)

	assert.Equal(t,
		"https://aiplatform.googleapis.com/v1/projects/proj-global-raw/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		capturedURL,
	)
	assert.Equal(t, "Bearer "+vertexTestAuthVal, capturedHeaders.Get("Authorization"))
	assert.Equal(t, "text/event-stream", capturedHeaders.Get("Accept"))
	assert.Equal(t, defaultVertexAnthropicVersion, capturedBody["anthropic_version"])
	assert.Equal(t, true, capturedBody["stream"])
	_, hasModel := capturedBody["model"]
	assert.False(t, hasModel, "Vertex rawPredict body must omit top-level model")

	assert.Equal(t, []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, eventTypes)
	assert.Equal(t, "msg_vtx_01", summary.ID)
	assert.Equal(t, "claude-sonnet-5-5", summary.Model)
	assert.Equal(t, 80, summary.InputTokens)
	assert.Equal(t, 25, summary.OutputTokens)
	assert.Equal(t, 12, summary.CachedInputTokens)
	assert.Equal(t, 50, summary.CacheCreationTokens)
	assert.Equal(t, "tool_use", summary.StopReason)
	assert.Equal(t, 6, summary.EventCount)
}

func TestClaudeGenerateRawAnthropicStream_PreFirstEventFailoverErrors(t *testing.T) {
	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hello")}},
		},
	}

	t.Run("HTTP 429 fails fast with 1 attempt and zero callbacks", func(t *testing.T) {
		var attempts atomic.Int32
		mockClient := &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header: http.Header{
						"Content-Type": []string{"application/json"},
						"Retry-After":  []string{"9"},
					},
					Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)),
				}, nil
			}),
		}

		ep, err := NewEndpoint("unit-429-val")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		callbacks := 0
		_, err = ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			callbacks++
			return nil
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), attempts.Load())
		assert.Zero(t, callbacks)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
		assert.Equal(t, 9*time.Second, statusErr.RetryAfter)
		assert.True(t, statusErr.IsRateLimit())
	})

	t.Run("HTTP 529 overloaded fails fast with zero callbacks", func(t *testing.T) {
		mockClient := &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 529,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)),
				}, nil
			}),
		}

		ep, err := NewEndpoint("unit-529-val")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		callbacks := 0
		_, err = ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			callbacks++
			return nil
		})
		require.Error(t, err)
		assert.Zero(t, callbacks)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, 529, statusErr.StatusCode)
		assert.True(t, statusErr.IsRateLimit())
		assert.True(t, statusErr.IsRetryable())
	})

	t.Run("inline SSE error before first event returns HTTPStatusError with zero callbacks", func(t *testing.T) {
		ssePayload := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"upstream busy\"}}\n\n"
		mockClient := &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}, nil
			}),
		}

		ep, err := NewEndpoint("unit-inline-err-val")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		callbacks := 0
		_, err = ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			callbacks++
			return nil
		})
		require.Error(t, err)
		assert.Zero(t, callbacks)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, 529, statusErr.StatusCode)
		assert.Equal(t, "overloaded_error", statusErr.Type)
		assert.True(t, statusErr.IsRateLimit())
		assert.True(t, statusErr.IsRetryable())
	})

	t.Run("mid-stream SSE error forwards error event and returns HTTPStatusError", func(t *testing.T) {
		ssePayload := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_mid","model":"claude-sonnet-5-5","usage":{"input_tokens":10,"output_tokens":0}}}`,
			``,
			`event: error`,
			`data: {"type":"error","error":{"type":"rate_limit_error","message":"mid-stream limit"}}`,
			``,
		}, "\n")
		mockClient := &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}, nil
			}),
		}

		ep, err := NewEndpoint("unit-mid-err-val")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		var seen []string
		summary, err := ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			seen = append(seen, string(eventType))
			return nil
		})
		require.Error(t, err)
		assert.Equal(t, []string{"message_start", "error"}, seen)
		assert.Equal(t, 2, summary.EventCount)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
		assert.Equal(t, "rate_limit_error", statusErr.Type)
	})
}

func TestClaudeGenerateRawAnthropicStream_MidStreamCallbackErrorAndMockFallback(t *testing.T) {
	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hello")}},
		},
	}

	t.Run("mid-stream callback error stops stream cleanly", func(t *testing.T) {
		ssePayload := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_cb","model":"claude-sonnet-5-5","usage":{"input_tokens":5}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")

		mockClient := &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}, nil
			}),
		}

		ep, err := NewEndpoint("unit-cb-val")
		require.NoError(t, err)
		ep.SetHTTPClients(mockClient, mockClient)
		defer func() { _ = ep.Shutdown() }()

		cbErr := errors.New("downstream client closed")
		calls := 0
		summary, err := ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			calls++
			if calls == 2 {
				return cbErr
			}
			return nil
		})
		require.ErrorIs(t, err, cbErr)
		assert.Equal(t, 2, calls)
		assert.Equal(t, 2, summary.EventCount)
	})

	t.Run("mock MessageClient returns ErrRawStreamUnsupported", func(t *testing.T) {
		mockMsgClient := &mockAnthropicClient{}
		ep := NewVertexEndpointWithClient("global", mockMsgClient, mockMsgClient, nil, nil)
		_, err := ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
			return nil
		})
		require.ErrorIs(t, err, provider.ErrRawStreamUnsupported)
	})
}

func TestClaudeGenerateRawAnthropicStream_ConcurrentRaceSafety(t *testing.T) {
	ssePayload := []byte(strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_race","model":"claude-sonnet-5-5","usage":{"input_tokens":10,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n"))

	makeClient := func() *http.Client {
		return &http.Client{
			Transport: rawStreamRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
				_ = r.Header.Get("Accept")
				_ = r.Header.Get("Content-Type")
				_ = r.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(bytes.NewReader(ssePayload)),
				}, nil
			}),
		}
	}

	directEP, err := NewEndpoint("unit-race-direct")
	require.NoError(t, err)
	directEP.SetHTTPClients(makeClient(), makeClient())
	defer func() { _ = directEP.Shutdown() }()

	raceAuthVal := "unit-race-vtx-auth"
	fakeCreds := &google.Credentials{
		ProjectID:   "proj-race-raw",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: raceAuthVal}),
	}
	vertexEP, err := NewVertexEndpointWithCredentials("proj-race-raw", "global", fakeCreds)
	require.NoError(t, err)
	vertexEP.SetHTTPClients(makeClient(), makeClient())
	defer func() { _ = vertexEP.Shutdown() }()

	req := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("ping")}},
		},
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ep := directEP
				if (id+i)%2 == 1 {
					ep = vertexEP
				}
				count := 0
				summary, callErr := ep.GenerateRawAnthropicStream(context.Background(), req, func(eventType, data []byte) error {
					count++
					return nil
				})
				assert.NoError(t, callErr)
				assert.Equal(t, 6, count)
				assert.Equal(t, 6, summary.EventCount)
				assert.Equal(t, "end_turn", summary.StopReason)
			}
		}(g)
	}
	wg.Wait()
}
