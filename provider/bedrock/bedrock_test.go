package bedrock

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

type mockEventStream struct {
	ch     chan types.ResponseStream
	closed atomic.Bool
	err    error
}

func (m *mockEventStream) Events() <-chan types.ResponseStream { return m.ch }
func (m *mockEventStream) Close() error {
	m.closed.Store(true)
	return nil
}
func (m *mockEventStream) Err() error { return m.err }

type mockBedrockClient struct {
	invokeFunc func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error)
	streamFunc func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error)
}

func (m *mockBedrockClient) InvokeModel(ctx context.Context, params *bedrockruntime.InvokeModelInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error) {
	return m.invokeFunc(ctx, params)
}

func (m *mockBedrockClient) InvokeModelStream(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput, optFns ...func(*bedrockruntime.Options)) (bedrockEventStream, error) {
	return m.streamFunc(ctx, params)
}

func TestBedrockModelMapping(t *testing.T) {
	assert.Equal(t, "anthropic.claude-opus-5-5-v1:0", mapModelName("claude-opus-5-5"))
	assert.Equal(t, "anthropic.claude-sonnet-5-5-v1:0", mapModelName("claude-sonnet-5-5"))
	assert.Equal(t, "anthropic.claude-haiku-5-5-v1:0", mapModelName("claude-haiku-5-5"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("claude-sonnet-4-6"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("us.anthropic.claude-sonnet-4-6"))
	assert.Equal(t, "us.amazon.nova-pro-v1:0", mapModelName("nova-pro"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("unknown-model"))
}

func TestBedrockStreamClosesStreamAndParsesChunks(t *testing.T) {
	ms := &mockEventStream{ch: make(chan types.ResponseStream, 3)}
	ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"reasoning"}}`)}}
	ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello bedrock"}}`)}}
	ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)}}
	close(ms.ch)

	ep := &Endpoint{
		region: "us-east-1",
		client: &mockBedrockClient{
			streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
				assert.Equal(t, "us.anthropic.claude-sonnet-4-6", *params.ModelId)
				return ms, nil
			},
		},
	}

	msg := "hi"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-4-6",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	})

	var text, thinking strings.Builder
	var finishReason string
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				text.WriteString(*ch.Delta.Content)
			}
			if ch.Delta.ReasoningContent != nil {
				thinking.WriteString(*ch.Delta.ReasoningContent)
			}
			if ch.FinishReason != nil {
				finishReason = *ch.FinishReason
			}
		}
	}
	assert.NoError(t, <-errCh)
	assert.True(t, ms.closed.Load(), "bedrock response stream MUST be closed to prevent resource leak")
	assert.Equal(t, "reasoning", thinking.String())
	assert.Equal(t, "hello bedrock", text.String())
	assert.Equal(t, "stop", finishReason)
}

func TestBedrockNovaAndPing(t *testing.T) {
	var invokedModels []string
	ep := &Endpoint{
		region: "us-east-1",
		client: &mockBedrockClient{
			invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
				invokedModels = append(invokedModels, *params.ModelId)
				if strings.Contains(*params.ModelId, "amazon.nova") {
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{"output":{"message":{"role":"assistant","content":[{"text":"nova ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":4,"outputTokens":2,"totalTokens":6}}`),
					}, nil
				}
				return &bedrockruntime.InvokeModelOutput{
					Body: []byte(`{"content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`),
				}, nil
			},
		},
	}

	hi := "hi"
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "nova-pro",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "nova ok", *resp.Choices[0].Message.Content.String)

	_, err = ep.Ping(context.Background())
	require.NoError(t, err)
	require.Len(t, invokedModels, 2)
	assert.Equal(t, "us.amazon.nova-pro-v1:0", invokedModels[0])
	assert.Equal(t, "anthropic.claude-haiku-5-5-v1:0", invokedModels[1])
}
