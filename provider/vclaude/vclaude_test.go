package vclaude

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
)

type mockVClaudeClient struct {
	newFunc    func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error)
	streamFunc func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion]
}

func (m *mockVClaudeClient) New(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
	return m.newFunc(ctx, params, opts...)
}

func (m *mockVClaudeClient) NewStreaming(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
	return m.streamFunc(ctx, params, opts...)
}

func TestVClaudeNilImageDownloaderGuard(t *testing.T) {
	ep := &Endpoint{
		client: &mockVClaudeClient{},
		region: "us-east5",
	}

	// Standard OpenAI image_url with nil imageDownloader must return clear error, NOT panic!
	_, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model: "claude-sonnet-4-6",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png"}},
					},
				},
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "image downloader is not configured")
}

func TestVClaudeStreamingThinkingAndPing(t *testing.T) {
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"vmsg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-5","usage":{"input_tokens":30,"output_tokens":0,"cache_read_input_tokens":20}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"output_tokens":10}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"

	var pingedModel anthropic.Model
	ep := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			newFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				pingedModel = params.Model
				var blk anthropic.ContentBlockUnion
				utils.Must0(json.Unmarshal([]byte(`{"type":"text","text":"pong"}`), &blk))
				return &anthropic.Message{ID: "p1", Content: []anthropic.ContentBlockUnion{blk}, Role: "assistant"}, nil
			},
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				assert.NotNil(t, params.Thinking.OfEnabled)
				httpResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
			},
		},
	}

	effort := "low"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:           "claude-sonnet-5-5",
		ReasoningEffort: &effort,
		Messages:        []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})

	var text, thinking string
	var usage *openai.Usage
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				text += *ch.Delta.Content
			}
			if ch.Delta.ReasoningContent != nil {
				thinking += *ch.Delta.ReasoningContent
			}
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "plan", thinking)
	assert.Equal(t, "done", text)
	require.NotNil(t, usage)
	require.NotNil(t, usage.PromptTokensDetails)
	assert.Equal(t, int32(20), usage.PromptTokensDetails.CachedTokens)

	_, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, anthropic.Model("claude-haiku-5-5"), pingedModel)
}
