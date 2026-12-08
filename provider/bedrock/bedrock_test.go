package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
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

func TestBedrockNewEndpointLifecycleAndUnsupportedMethods(t *testing.T) {
	epDefault, err := NewEndpoint("", "", "", "")
	require.NoError(t, err)
	assert.Equal(t, "bedrock", epDefault.Provider())
	assert.Equal(t, "us-east-1", epDefault.Region())
	assert.NoError(t, epDefault.Shutdown())

	epStatic, err := NewEndpoint("us-west-2", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "session-token")
	require.NoError(t, err)
	assert.Equal(t, "us-west-2", epStatic.Region())

	ctx := context.Background()
	_, err = epStatic.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.ModerateContent(ctx, &openai.ModerationRequest{})
	assert.ErrorContains(t, err, "not yet implemented")
	_, err = epStatic.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.GetFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.ListFineTuningJobs(ctx, nil, nil)
	assert.ErrorContains(t, err, "not supported")
	_, err = epStatic.CancelFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
}

func TestBedrockAWSAdapterRoundTripWithHTTPTest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "invoke-with-response-stream") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"stream rejected"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"via aws sdk"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`))
	}))
	defer srv.Close()

	sdkClient := bedrockruntime.New(bedrockruntime.Options{
		Region:           "us-east-1",
		BaseEndpoint:     aws.String(srv.URL),
		HTTPClient:       srv.Client(),
		Credentials:      credentials.NewStaticCredentialsProvider("test-ak", "test-sk", ""),
		RetryMaxAttempts: 1,
	})
	ep := &Endpoint{
		region: "us-east-1",
		client: &awsBedrockClientAdapter{client: sdkClient},
	}

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("ping")}}},
	})
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "via aws sdk", *resp.Choices[0].Message.Content.String)

	// InvokeModelStream error path through awsBedrockClientAdapter
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("stream")}}},
	})
	for range respCh {
	}
	err = <-errCh
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to invoke bedrock streaming")
}

func TestBedrockModelMappingAllFamilies(t *testing.T) {
	cases := map[string]string{
		"claude-opus-5.5":                 "anthropic.claude-opus-5-5-v1:0",
		"claude-sonnet-5.5":               "anthropic.claude-sonnet-5-5-v1:0",
		"claude-haiku-5.5":                "anthropic.claude-haiku-5-5-v1:0",
		"claude-sonnet-4.6":               "us.anthropic.claude-sonnet-4-6",
		"claude-haiku-4-5":                "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"claude-haiku-4.5":                "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"claude-custom":                   defaultModelID,
		"nova-lite":                       "us.amazon.nova-lite-v1:0",
		"nova-micro":                      "us.amazon.nova-micro-v1:0",
		"nova-pro":                        "us.amazon.nova-pro-v1:0",
		"llama-3.3-70b":                   "us.meta.llama3-3-70b-instruct-v1:0",
		"titan-text":                      "amazon.titan-text-express-v1",
		"eu.anthropic.claude-sonnet-5-5":  "eu.anthropic.claude-sonnet-5-5",
		"cohere.command-r-plus-v1:0":      "cohere.command-r-plus-v1:0",
		"mistral.mistral-large-2407-v1:0": "mistral.mistral-large-2407-v1:0",
		"unrecognized":                    defaultModelID,
	}
	for input, want := range cases {
		assert.Equal(t, want, mapModelName(input), "input=%s", input)
	}
}

func TestBedrockChatCompletionAllModelFamiliesAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("nil request and unsupported model and invoke error", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					return nil, errors.New("throttled")
				},
			},
		}

		_, err := ep.GenerateChatCompletion(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "cohere.command-r-plus-v1:0",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "unsupported model")

		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "failed to invoke bedrock model")

		_, err = ep.Ping(ctx)
		require.ErrorContains(t, err, "bedrock ping failed")
	})

	t.Run("claude payload with thinking, cache tokens, multipart, max_tokens finish", func(t *testing.T) {
		var captured map[string]any
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{
							"content":[
								{"type":"thinking","thinking":"step-by-step"},
								{"type":"text","text":"answer text"}
							],
							"stop_reason":"max_tokens",
							"usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":40}
						}`),
					}, nil
				},
			},
		}

		budget := int32(2048)
		resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxTokens:           utils.ToPtr(int32(512)),
			MaxCompletionTokens: utils.ToPtr(int32(1024)),
			Temperature:         utils.ToPtr(float32(0.4)),
			TopP:                utils.ToPtr(float32(0.8)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("sys1")}},
				{Role: "system", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: utils.ToPtr("sys2")}}}},
				{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: utils.ToPtr("question")}}}},
				{Role: "assistant", Content: nil},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "sys1\nsys2", captured["system"])
		// maxTokens <= budget (1024 <= 2048) => bumped to budget + 4096 = 6144
		assert.Equal(t, float64(6144), captured["max_tokens"])
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, "answer text", *resp.Choices[0].Message.Content.String)
		require.NotNil(t, resp.Choices[0].Message.ReasoningContent)
		assert.Equal(t, "step-by-step", *resp.Choices[0].Message.ReasoningContent)
		require.NotNil(t, resp.Usage.PromptTokensDetails)
		assert.Equal(t, int32(40), resp.Usage.PromptTokensDetails.CachedTokens)
	})

	t.Run("nova payload with all params and max_tokens finish and totalTokens fallback", func(t *testing.T) {
		var captured map[string]any
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{
							"output":{"message":{"role":"assistant","content":[{"text":"part1 "},{"text":"part2"}]}},
							"stopReason":"max_tokens",
							"usage":{"inputTokens":12,"outputTokens":8,"totalTokens":0}
						}`),
					}, nil
				},
			},
		}

		resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:               "nova-lite",
			MaxTokens:           utils.ToPtr(int32(100)),
			MaxCompletionTokens: utils.ToPtr(int32(256)),
			Temperature:         utils.ToPtr(float32(0.5)),
			TopP:                utils.ToPtr(float32(0.9)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"STOP"}},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("be helpful")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
				{Role: "assistant", Content: &openai.MessageContent{String: utils.ToPtr("hello")}},
			},
		})
		require.NoError(t, err)
		assert.Contains(t, captured, "system")
		assert.Equal(t, "part1 part2", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(20), resp.Usage.TotalTokens)
	})

	t.Run("llama payload and response parsing", func(t *testing.T) {
		var captured map[string]any
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{"generation":"llama reply","prompt_token_count":15,"generation_token_count":9,"stop_reason":"length"}`),
					}, nil
				},
			},
		}

		resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:       "llama-3.3",
			MaxTokens:   utils.ToPtr(int32(300)),
			Temperature: utils.ToPtr(float32(0.2)),
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hello llama")}},
				{Role: "", Content: &openai.MessageContent{String: utils.ToPtr("empty role")}},
			},
		})
		require.NoError(t, err)
		assert.Contains(t, captured["prompt"], "<User>hello llama</User>")
		assert.Equal(t, "llama reply", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(24), resp.Usage.TotalTokens)
	})

	t.Run("titan payload and response parsing including empty results", func(t *testing.T) {
		var callCount int
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					callCount++
					if callCount == 1 {
						return &bedrockruntime.InvokeModelOutput{
							Body: []byte(`{"inputTextTokenCount":11,"results":[{"outputText":"titan reply","tokenCount":6,"completionReason":"LENGTH"}]}`),
						}, nil
					}
					return &bedrockruntime.InvokeModelOutput{Body: []byte(`{"inputTextTokenCount":5,"results":[]}`)}, nil
				},
			},
		}

		req := &openai.ChatCompletionRequest{
			Model:       "titan-express",
			MaxTokens:   utils.ToPtr(int32(200)),
			Temperature: utils.ToPtr(float32(0.3)),
			Messages:    []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi titan")}}},
		}
		resp, err := ep.GenerateChatCompletion(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "titan reply", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(17), resp.Usage.TotalTokens)

		_, err = ep.GenerateChatCompletion(ctx, req)
		require.ErrorContains(t, err, "no results in Titan response")
	})

	t.Run("parse error branches across all families", func(t *testing.T) {
		_, err := parseBedrockResponse([]byte("{bad"), "anthropic.claude-sonnet-5-5-v1:0", "claude-sonnet-5-5")
		require.ErrorContains(t, err, "failed to parse Claude response")

		_, err = parseBedrockResponse([]byte("{bad"), "us.amazon.nova-pro-v1:0", "nova-pro")
		require.ErrorContains(t, err, "failed to parse Nova response")

		_, err = parseBedrockResponse([]byte("{bad"), "us.meta.llama3-3-70b-instruct-v1:0", "llama")
		require.ErrorContains(t, err, "failed to parse Llama response")

		_, err = parseBedrockResponse([]byte("{bad"), "amazon.titan-text-express-v1", "titan")
		require.ErrorContains(t, err, "failed to parse Titan response")

		_, err = parseBedrockResponse([]byte("{}"), "cohere.command-r-v1:0", "cohere")
		require.ErrorContains(t, err, "unsupported model")
	})
}

func TestBedrockStreamingEdgeCasesAndNova(t *testing.T) {
	ctx := context.Background()

	t.Run("nil request, unsupported model, nil stream, stream error", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					return nil, nil
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, nil)
		for range respCh {
		}
		require.ErrorContains(t, <-errCh, "request is required")

		respCh, errCh = ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "cohere.command-r-v1:0",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		for range respCh {
		}
		require.ErrorContains(t, <-errCh, "failed to create bedrock payload")

		respCh, errCh = ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		for range respCh {
		}
		require.ErrorContains(t, <-errCh, "nil response stream")
	})

	t.Run("nova streaming with text, max_tokens stop, ignored frames, and stream.Err", func(t *testing.T) {
		ms := &mockEventStream{
			ch:  make(chan types.ResponseStream, 5),
			err: errors.New("socket closed"),
		}
		ms.ch <- &types.UnknownUnionMember{Tag: "heartbeat"}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"contentBlockDelta":{"delta":{"text":"nova stream"}}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"messageStop":{"stopReason":"max_tokens"}}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					return ms, nil
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "nova-pro",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("go")}}},
		})
		var text, finishReason string
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					text += *ch.Delta.Content
				}
				if ch.FinishReason != nil {
					finishReason = *ch.FinishReason
				}
			}
		}
		err := <-errCh
		require.ErrorContains(t, err, "socket closed")
		assert.Equal(t, "nova stream", text)
		assert.Equal(t, "length", finishReason)
	})

	t.Run("malformed chunk returns parse error", func(t *testing.T) {
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 1)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{not-json`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					return ms, nil
				},
			},
		}
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		for range respCh {
		}
		require.ErrorContains(t, <-errCh, "failed to parse Claude stream chunk")
	})

	t.Run("direct stream chunk parser edge cases", func(t *testing.T) {
		chunk, err := parseBedrockStreamChunk([]byte(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":9}}`), "anthropic.claude-sonnet-5-5-v1:0", "claude-sonnet-5-5", "id-1", 100)
		require.NoError(t, err)
		require.NotNil(t, chunk)
		assert.Equal(t, "length", *chunk.Choices[0].FinishReason)
		require.NotNil(t, chunk.Usage)
		assert.Equal(t, int32(9), chunk.Usage.CompletionTokens)

		// Ignored Claude event
		chunk, err = parseBedrockStreamChunk([]byte(`{"type":"ping"}`), "anthropic.claude-sonnet-5-5-v1:0", "claude-sonnet-5-5", "id-1", 100)
		require.NoError(t, err)
		assert.Nil(t, chunk)

		// Nova stop reason end_turn -> stop and malformed JSON
		chunk, err = parseBedrockStreamChunk([]byte(`{"messageStop":{"stopReason":"end_turn"}}`), "us.amazon.nova-pro-v1:0", "nova-pro", "id-2", 100)
		require.NoError(t, err)
		require.NotNil(t, chunk)
		assert.Equal(t, "stop", *chunk.Choices[0].FinishReason)

		_, err = parseBedrockStreamChunk([]byte(`{bad`), "us.amazon.nova-pro-v1:0", "nova-pro", "id-2", 100)
		require.ErrorContains(t, err, "failed to parse Nova stream chunk")

		// Empty Llama chunk returns nil, nil; unsupported model family fails closed.
		chunk, err = parseBedrockStreamChunk([]byte(`{}`), "us.meta.llama3-3-70b-instruct-v1:0", "llama", "id-3", 100)
		require.NoError(t, err)
		assert.Nil(t, chunk)

		_, err = parseBedrockStreamChunk([]byte(`{}`), "cohere.command-r-v1:0", "cohere", "id-4", 100)
		require.ErrorContains(t, err, "unsupported streaming model")
	})

	t.Run("llama streaming chunks with token counts, stop reasons, and malformed JSON", func(t *testing.T) {
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 4)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"generation":"Hello ","prompt_token_count":14,"generation_token_count":1,"stop_reason":null}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"generation":"Llama","prompt_token_count":null,"generation_token_count":2,"stop_reason":null}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"generation":"","prompt_token_count":null,"generation_token_count":2,"stop_reason":"stop"}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					assert.Equal(t, "us.meta.llama3-3-70b-instruct-v1:0", *params.ModelId)
					return ms, nil
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "llama-3.3-70b",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi llama")}}},
		})

		var text strings.Builder
		var finishReason string
		var finalUsage *openai.Usage
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					text.WriteString(*ch.Delta.Content)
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
		assert.True(t, ms.closed.Load())
		assert.Equal(t, "Hello Llama", text.String())
		assert.Equal(t, "stop", finishReason)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(14), finalUsage.PromptTokens)
		assert.Equal(t, int32(2), finalUsage.CompletionTokens)
		assert.Equal(t, int32(16), finalUsage.TotalTokens)

		// Direct check for length stop_reason and malformed JSON.
		lenChunk, err := parseBedrockStreamChunk(
			[]byte(`{"generation":"cut","prompt_token_count":10,"generation_token_count":50,"stop_reason":"length"}`),
			"us.meta.llama3-3-70b-instruct-v1:0", "llama-3.3-70b", "id-l", 100,
		)
		require.NoError(t, err)
		require.NotNil(t, lenChunk)
		assert.Equal(t, "cut", *lenChunk.Choices[0].Delta.Content)
		assert.Equal(t, "length", *lenChunk.Choices[0].FinishReason)
		require.NotNil(t, lenChunk.Usage)
		assert.Equal(t, int32(60), lenChunk.Usage.TotalTokens)

		_, err = parseBedrockStreamChunk([]byte(`{bad`), "us.meta.llama3-3-70b-instruct-v1:0", "llama-3.3-70b", "id-l", 100)
		require.ErrorContains(t, err, "failed to parse Llama stream chunk")
	})

	t.Run("titan streaming chunks with token counts, completion reasons, and malformed JSON", func(t *testing.T) {
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 4)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"outputText":"Hello ","inputTextTokenCount":9,"totalOutputTextTokenCount":null,"completionReason":null}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"outputText":"Titan","inputTextTokenCount":null,"totalOutputTextTokenCount":4,"completionReason":"FINISH"}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					assert.Equal(t, "amazon.titan-text-express-v1", *params.ModelId)
					return ms, nil
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "titan-express",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi titan")}}},
		})

		var text strings.Builder
		var finishReason string
		var finalUsage *openai.Usage
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					text.WriteString(*ch.Delta.Content)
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
		assert.True(t, ms.closed.Load())
		assert.Equal(t, "Hello Titan", text.String())
		assert.Equal(t, "stop", finishReason)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(9), finalUsage.PromptTokens)
		assert.Equal(t, int32(4), finalUsage.CompletionTokens)
		assert.Equal(t, int32(13), finalUsage.TotalTokens)

		// Direct checks for LENGTH, CONTENT_FILTERED, and malformed JSON.
		lenChunk, err := parseBedrockStreamChunk(
			[]byte(`{"outputText":"","inputTextTokenCount":8,"totalOutputTextTokenCount":32,"completionReason":"LENGTH"}`),
			"amazon.titan-text-express-v1", "titan-express", "id-t", 100,
		)
		require.NoError(t, err)
		require.NotNil(t, lenChunk)
		assert.Equal(t, "length", *lenChunk.Choices[0].FinishReason)
		assert.Equal(t, int32(40), lenChunk.Usage.TotalTokens)

		cfChunk, err := parseBedrockStreamChunk(
			[]byte(`{"outputText":"","completionReason":"CONTENT_FILTERED"}`),
			"amazon.titan-text-express-v1", "titan-express", "id-t", 100,
		)
		require.NoError(t, err)
		require.NotNil(t, cfChunk)
		assert.Equal(t, "content_filter", *cfChunk.Choices[0].FinishReason)

		_, err = parseBedrockStreamChunk([]byte(`{bad`), "amazon.titan-text-express-v1", "titan-express", "id-t", 100)
		require.ErrorContains(t, err, "failed to parse Titan stream chunk")
	})

	t.Run("unsupported streaming model family fails before invoking Bedrock or emitting finish", func(t *testing.T) {
		var streamInvoked atomic.Bool
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					streamInvoked.Store(true)
					return &mockEventStream{ch: make(chan types.ResponseStream)}, nil
				},
			},
		}

		for _, model := range []string{"cohere.command-r-v1:0", "mistral.mistral-large-2407-v1:0"} {
			respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
				Model:    model,
				Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			})
			chunks := 0
			for range respCh {
				chunks++
			}
			err := <-errCh
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unsupported streaming model")
			assert.Zero(t, chunks, "must not emit any chunks for unsupported streaming model %s", model)
		}
		assert.False(t, streamInvoked.Load(), "InvokeModelStream must not be called for unsupported streaming models")
	})
}

func TestBedrockGenerateEmbeddingAndImage(t *testing.T) {
	ctx := context.Background()

	t.Run("embeddings success with default model, dimensions, and errors", func(t *testing.T) {
		var seenModel string
		var call int
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					seenModel = *params.ModelId
					call++
					switch call {
					case 1, 2:
						return &bedrockruntime.InvokeModelOutput{
							Body: []byte(`{"embedding":[0.25,0.75],"inputTextTokenCount":4}`),
						}, nil
					case 3:
						return nil, errors.New("embed invoke error")
					default:
						return &bedrockruntime.InvokeModelOutput{Body: []byte(`{bad-json`)}, nil
					}
				},
			},
		}

		_, err := ep.GenerateEmbedding(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		dims := int32(512)
		resp, err := ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Input:      []string{"first", "second"},
			Dimensions: &dims,
		})
		require.NoError(t, err)
		assert.Equal(t, defaultEmbedModelID, seenModel)
		assert.Len(t, resp.Data, 2)
		assert.Equal(t, int32(8), resp.Usage.TotalTokens)

		// Explicit model + invoke error
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model: "amazon.titan-embed-text-v2:0",
			Input: []string{"boom"},
		})
		require.ErrorContains(t, err, "failed to invoke embedding model")

		// Parse error
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model: "amazon.titan-embed-text-v2:0",
			Input: []string{"bad"},
		})
		require.ErrorContains(t, err, "failed to parse embedding response")
	})

	t.Run("image generation for Nova Canvas, Stability AI, all sizes, and errors", func(t *testing.T) {
		var call int
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					call++
					switch call {
					case 1:
						return &bedrockruntime.InvokeModelOutput{Body: []byte(`{"images":["YWJj"]}`)}, nil
					case 2:
						return &bedrockruntime.InvokeModelOutput{Body: []byte(`{"artifacts":[{"base64":"ZGVm","finishReason":"SUCCESS"}]}`)}, nil
					case 3:
						return &bedrockruntime.InvokeModelOutput{Body: []byte(`{"images":[]}`)}, nil
					case 4:
						return nil, errors.New("image invoke boom")
					default:
						return &bedrockruntime.InvokeModelOutput{Body: []byte(`{bad`)}, nil
					}
				},
			},
		}

		_, err := ep.GenerateImage(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		// 1. Default Nova Canvas with size
		size := "1792x1024"
		resp, err := ep.GenerateImage(ctx, &openai.ImageGenerationRequest{
			Prompt: "alpine dawn",
			Size:   &size,
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "YWJj", *resp.Data[0].B64JSON)

		// 2. Stability model returning artifacts
		stabModel := "stability.stable-diffusion-xl-v1"
		resp, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{
			Model:  &stabModel,
			Prompt: "cyberpunk skyline",
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "ZGVm", *resp.Data[0].B64JSON)

		// 3. Empty images
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "empty"})
		require.ErrorContains(t, err, "no images generated")

		// 4. Invoke error
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "err"})
		require.ErrorContains(t, err, "failed to invoke image model")

		// 5. Parse error
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "bad json"})
		require.ErrorContains(t, err, "failed to parse image response")

		// parseImageSize coverage
		for sz, want := range map[string][2]int{
			"256x256":   {256, 256},
			"512x512":   {512, 512},
			"1024x1024": {1024, 1024},
			"1792x1024": {1792, 1024},
			"1024x1792": {1024, 1792},
			"weird":     {1024, 1024},
		} {
			w, h := parseImageSize(sz)
			assert.Equal(t, want[0], w, sz)
			assert.Equal(t, want[1], h, sz)
		}
	})
}
