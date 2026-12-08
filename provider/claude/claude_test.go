package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
)

type mockAnthropicClient struct {
	resultFunc func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error)
	streamFunc func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion]
}

func (m *mockAnthropicClient) New(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
	return m.resultFunc(ctx, params, opts...)
}

func (m *mockAnthropicClient) NewStreaming(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
	return m.streamFunc(ctx, params, opts...)
}

func mockNewRequestReturnsValidResponse(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
	var block anthropic.ContentBlockUnion
	utils.Must0(json.Unmarshal([]byte(`{
		"type": "text",
		"text": "Pong"
	}`), &block))
	return &anthropic.Message{
		ID:      "msg_abc123",
		Content: []anthropic.ContentBlockUnion{block},
		Model:   "claude-haiku-5-5",
		Role:    "assistant",
		Usage: anthropic.Usage{
			InputTokens:          100,
			OutputTokens:         20,
			CacheReadInputTokens: 60,
		},
	}, nil
}

func mockNewRequestReturnsError(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
	return nil, fmt.Errorf("claude api call error")
}

func newMockEndpoint(client anthropicClient) *Endpoint {
	return &Endpoint{client: client}
}

func TestEndpoint(t *testing.T) {
	t.Run("new endpoint should succeed", func(t *testing.T) {
		endpoint, err := NewEndpoint("test-api-key")
		assert.NoError(t, err)
		assert.NotNil(t, endpoint)
	})

	t.Run("assistant role maps to assistant not model and caches tokens", func(t *testing.T) {
		ctx := context.Background()
		var capturedParams anthropic.MessageNewParams
		client := &mockAnthropicClient{
			resultFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				capturedParams = params
				return mockNewRequestReturnsValidResponse(ctx, params, opts...)
			},
		}
		endpoint := newMockEndpoint(client)
		openaiRequest := &openai.ChatCompletionRequest{
			Model: "claude-sonnet-5-5",
			Messages: []openai.Message{
				{
					Role:    "user",
					Content: &openai.MessageContent{String: utils.ToPtr("Hi")},
				},
				{
					Role:    "assistant",
					Content: &openai.MessageContent{String: utils.ToPtr("Hello")},
				},
				{
					Role:    "user",
					Content: &openai.MessageContent{String: utils.ToPtr("Ping")},
				},
			},
		}

		resp, err := endpoint.GenerateChatCompletion(ctx, openaiRequest)
		require.NoError(t, err)
		require.NotNil(t, resp)

		// Verify CRITICAL bug fix: assistant role MUST be "assistant", NEVER "model".
		require.Len(t, capturedParams.Messages, 3)
		assert.Equal(t, anthropic.MessageParamRoleUser, capturedParams.Messages[0].Role)
		assert.Equal(t, anthropic.MessageParamRoleAssistant, capturedParams.Messages[1].Role)
		assert.Equal(t, anthropic.MessageParamRoleUser, capturedParams.Messages[2].Role)

		assert.Equal(t, "claude-sonnet-5-5", resp.Model)
		assert.Len(t, resp.Choices, 1)
		assert.Equal(t, "assistant", resp.Choices[0].Message.Role)
		assert.Equal(t, "Pong", *resp.Choices[0].Message.Content.String)
		require.NotNil(t, resp.Usage.PromptTokensDetails)
		assert.Equal(t, int32(60), resp.Usage.PromptTokensDetails.CachedTokens)
	})

	t.Run("thinking and cache_control forwarded to Anthropic params", func(t *testing.T) {
		ctx := context.Background()
		var capturedParams anthropic.MessageNewParams
		client := &mockAnthropicClient{
			resultFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				capturedParams = params
				return mockNewRequestReturnsValidResponse(ctx, params, opts...)
			},
		}
		endpoint := newMockEndpoint(client)
		budget := int32(2048)
		req := &openai.ChatCompletionRequest{
			Model:        "claude-opus-5-5",
			Thinking:     &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			CacheControl: &openai.CacheControl{Type: "ephemeral"},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("You are concise.")}},
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "text", Text: utils.ToPtr("Solve this"), CacheControl: &openai.CacheControl{Type: "ephemeral"}},
						},
					},
				},
			},
		}

		_, err := endpoint.GenerateChatCompletion(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, capturedParams.Thinking.OfEnabled)
		assert.Equal(t, int64(2048), capturedParams.Thinking.OfEnabled.BudgetTokens)
		assert.Greater(t, capturedParams.MaxTokens, int64(2048))
		require.Len(t, capturedParams.System, 1)
		assert.NotEmpty(t, capturedParams.System[0].CacheControl.Type)
		require.Len(t, capturedParams.Messages, 1)
		require.NotNil(t, capturedParams.Messages[0].Content[0].OfText)
		assert.NotEmpty(t, capturedParams.Messages[0].Content[0].OfText.CacheControl.Type)
	})

	t.Run("real SSE streaming with thinking, text, tool_use, and cached usage", func(t *testing.T) {
		ssePayload := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"msg_stream_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-5","usage":{"input_tokens":50,"output_tokens":0,"cache_read_input_tokens":40,"cache_creation_input_tokens":0}}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me think"}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"42"}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Seoul\"}"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"output_tokens":15}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")

		client := &mockAnthropicClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				httpResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
			},
		}
		endpoint := newMockEndpoint(client)

		respCh, errCh := endpoint.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model: "claude-sonnet-5-5",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Weather?")}},
			},
		})

		var text, thinking, toolName, toolArgs, finishReason string
		var finalUsage *openai.Usage
		for chunk := range respCh {
			assert.Equal(t, "msg_stream_1", chunk.Id)
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					text += *ch.Delta.Content
				}
				if ch.Delta.ReasoningContent != nil {
					thinking += *ch.Delta.ReasoningContent
				}
				for _, tc := range ch.Delta.ToolCalls {
					if tc.Function != nil {
						if tc.Function.Name != "" {
							toolName = tc.Function.Name
						}
						toolArgs += tc.Function.Arguments
					}
				}
				if ch.FinishReason != nil {
					finishReason = *ch.FinishReason
				}
			}
			if chunk.Usage != nil {
				finalUsage = chunk.Usage
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "let me think", thinking)
		assert.Equal(t, "42", text)
		assert.Equal(t, "get_weather", toolName)
		assert.Equal(t, `{"city":"Seoul"}`, toolArgs)
		assert.Equal(t, "tool_calls", finishReason)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(50), finalUsage.PromptTokens)
		assert.Equal(t, int32(15), finalUsage.CompletionTokens)
		require.NotNil(t, finalUsage.PromptTokensDetails)
		assert.Equal(t, int32(40), finalUsage.PromptTokensDetails.CachedTokens)
	})

	t.Run("evaluate handling empty messages", func(t *testing.T) {
		ctx := context.Background()
		client := &mockAnthropicClient{resultFunc: mockNewRequestReturnsValidResponse}
		endpoint := newMockEndpoint(client)
		openaiRequest := &openai.ChatCompletionRequest{
			Model:    "claude-haiku-5-5",
			Messages: []openai.Message{},
		}

		resp, err := endpoint.GenerateChatCompletion(ctx, openaiRequest)
		assert.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("evaluate handling error from claude api call", func(t *testing.T) {
		ctx := context.Background()
		client := &mockAnthropicClient{resultFunc: mockNewRequestReturnsError}
		endpoint := newMockEndpoint(client)
		openaiRequest := &openai.ChatCompletionRequest{
			Model: "claude-haiku-5-5",
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						String: utils.ToPtr("Ping"),
					},
				},
			},
		}

		resp, err := endpoint.GenerateChatCompletion(ctx, openaiRequest)
		assert.Error(t, err)
		assert.Nil(t, resp)
		assert.Equal(t, "claude api call error", err.Error())
	})

	t.Run("ping uses claude-haiku-5-5", func(t *testing.T) {
		ctx := context.Background()
		var pingedModel anthropic.Model
		client := &mockAnthropicClient{
			resultFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				pingedModel = params.Model
				return mockNewRequestReturnsValidResponse(ctx, params, opts...)
			},
		}
		endpoint := newMockEndpoint(client)

		duration, err := endpoint.Ping(ctx)
		assert.NoError(t, err)
		assert.Greater(t, duration, time.Duration(0))
		assert.Equal(t, anthropic.Model("claude-haiku-5-5"), pingedModel)
	})

	t.Run("ping fails on api error", func(t *testing.T) {
		ctx := context.Background()
		client := &mockAnthropicClient{resultFunc: mockNewRequestReturnsError}
		endpoint := newMockEndpoint(client)

		duration, err := endpoint.Ping(ctx)
		assert.Error(t, err)
		assert.Equal(t, "claude api call error", err.Error())
		assert.Equal(t, time.Duration(0), duration)
	})

	t.Run("provider region shutdown", func(t *testing.T) {
		endpoint := newMockEndpoint(&mockAnthropicClient{})
		assert.Equal(t, "claude", endpoint.Provider())
		assert.Equal(t, REGION, endpoint.Region())
		assert.NoError(t, endpoint.Shutdown())
	})
}

func TestStandardizeModelName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"canonical fable 5.2", "claude-fable-5-2", "claude-fable-5-2"},
		{"canonical opus 5.5", "claude-opus-5-5", "claude-opus-5-5"},
		{"canonical sonnet 5.5", "claude-sonnet-5-5", "claude-sonnet-5-5"},
		{"canonical haiku 5.5", "claude-haiku-5-5", "claude-haiku-5-5"},
		{"canonical opus 4.8", "claude-opus-4-8", "claude-opus-4-8"},
		{"canonical sonnet 4.6", "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"canonical haiku 4.5", "claude-haiku-4-5", "claude-haiku-4-5"},
		{"dot alias fable", "claude-fable-5.2", "claude-fable-5-2"},
		{"dot alias opus 5.5", "claude-opus-5.5", "claude-opus-5-5"},
		{"dot alias sonnet 5.5", "claude-sonnet-5.5", "claude-sonnet-5-5"},
		{"dot alias haiku 5.5", "claude-haiku-5.5", "claude-haiku-5-5"},
		{"dot alias opus 4.8", "claude-opus-4.8", "claude-opus-4-8"},
		{"dot alias sonnet 4.6", "claude-sonnet-4.6", "claude-sonnet-4-6"},
		{"dot alias haiku 4.5", "claude-haiku-4.5", "claude-haiku-4-5"},
		{"reversed alias sonnet 5.5", "claude-5-5-sonnet", "claude-sonnet-5-5"},
		{"reversed alias opus 4.8", "claude-4.8-opus", "claude-opus-4-8"},
		{"family default fable", "claude-fable", "claude-fable-5-2"},
		{"family default opus", "claude-opus", "claude-opus-5-5"},
		{"family default sonnet", "claude-sonnet", "claude-sonnet-5-5"},
		{"family default haiku", "claude-haiku", "claude-haiku-5-5"},
		{"latest alias sonnet", "claude-sonnet-latest", "claude-sonnet-5-5"},
		{"latest versioned alias opus 4.8", "claude-opus-4-8-latest", "claude-opus-4-8"},
		{"preserves hyphen date suffix", "claude-sonnet-5-5-20261015", "claude-sonnet-5-5-20261015"},
		{"normalizes vertex at-date to hyphen", "claude-sonnet-5-5@20261015", "claude-sonnet-5-5-20261015"},
		{"normalizes dot and vertex at-date", "claude-haiku-4.5@20251001", "claude-haiku-4-5-20251001"},
		{"normalizes future claude vertex at-date", "claude-sonnet-6-0@20270101", "claude-sonnet-6-0-20270101"},
		{"passes through unknown model", "custom-model", "custom-model"},
		{"passes through empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, standardizeModelName(tt.input))
		})
	}
}
