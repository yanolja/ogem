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
	"github.com/yanolja/ogem/utils/orderedmap"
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
	invokeFunc    func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error)
	streamFunc    func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error)
	guardrailFunc func(ctx context.Context, params *bedrockruntime.ApplyGuardrailInput) (*bedrockruntime.ApplyGuardrailOutput, error)
}

func (m *mockBedrockClient) InvokeModel(ctx context.Context, params *bedrockruntime.InvokeModelInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.InvokeModelOutput, error) {
	return m.invokeFunc(ctx, params)
}

func (m *mockBedrockClient) InvokeModelStream(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput, optFns ...func(*bedrockruntime.Options)) (bedrockEventStream, error) {
	return m.streamFunc(ctx, params)
}

func (m *mockBedrockClient) ApplyGuardrail(ctx context.Context, params *bedrockruntime.ApplyGuardrailInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ApplyGuardrailOutput, error) {
	if m.guardrailFunc == nil {
		return nil, errors.New("unexpected ApplyGuardrail call")
	}
	return m.guardrailFunc(ctx, params)
}

func TestBedrockModelMapping(t *testing.T) {
	assert.Equal(t, "us.anthropic.claude-opus-5-5", mapModelName("claude-opus-5-5"))
	assert.Equal(t, "us.anthropic.claude-sonnet-5-5", mapModelName("claude-sonnet-5-5"))
	assert.Equal(t, "us.anthropic.claude-haiku-5-5", mapModelName("claude-haiku-5-5"))
	assert.Equal(t, "us.anthropic.claude-opus-4-6", mapModelName("claude-opus-4-6"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("claude-sonnet-4-6"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("us.anthropic.claude-sonnet-4-6"))
	assert.Equal(t, "us.amazon.nova-pro-v1:0", mapModelName("nova-pro"))
	assert.Equal(t, "us.anthropic.claude-sonnet-4-6", mapModelName("unknown-model"))

	// Region-aware inference profile prefixes.
	assert.Equal(t, "eu.anthropic.claude-sonnet-5-5", mapModelNameForRegion("claude-sonnet-5-5", "eu-west-1"))
	assert.Equal(t, "eu.anthropic.claude-sonnet-4-6", mapModelNameForRegion("claude-sonnet-4-6", "eu-central-1"))
	assert.Equal(t, "eu.amazon.nova-pro-v1:0", mapModelNameForRegion("nova-pro", "eu-west-1"))
	assert.Equal(t, "apac.anthropic.claude-haiku-5-5", mapModelNameForRegion("claude-haiku-5-5", "ap-northeast-2"))
	assert.Equal(t, "apac.meta.llama3-3-70b-instruct-v1:0", mapModelNameForRegion("llama-3.3-70b", "ap-southeast-1"))
	assert.Equal(t, "global.anthropic.claude-opus-5-5", mapModelNameForRegion("claude-opus-5-5", "ca-central-1"))
	assert.Equal(t, "global.anthropic.claude-haiku-5-5", pingModelIDForRegion("sa-east-1"))
	assert.Equal(t, "eu.anthropic.claude-haiku-5-5", pingModelIDForRegion("eu-west-1"))
	assert.Equal(t, "apac.anthropic.claude-haiku-5-5", pingModelIDForRegion("ap-northeast-1"))
	assert.Equal(t, "us.anthropic.claude-haiku-5-5", pingModelIDForRegion("us-east-1"))
	assert.Equal(t, "arn:aws:bedrock:us-east-1:123456789012:inference-profile/custom", mapModelNameForRegion("arn:aws:bedrock:us-east-1:123456789012:inference-profile/custom", "eu-west-1"))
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
	assert.Equal(t, "us.anthropic.claude-haiku-5-5", invokedModels[1])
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
	t.Setenv("BEDROCK_GUARDRAIL_ID", "")
	t.Setenv("BEDROCK_GUARDRAIL_VERSION", "")
	_, err = epStatic.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"test"}})
	assert.ErrorContains(t, err, "BEDROCK_GUARDRAIL_ID")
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
		"claude-opus-5.5":                 "us.anthropic.claude-opus-5-5",
		"claude-sonnet-5.5":               "us.anthropic.claude-sonnet-5-5",
		"claude-haiku-5.5":                "us.anthropic.claude-haiku-5-5",
		"claude-opus-4.6":                 "us.anthropic.claude-opus-4-6",
		"claude-sonnet-4.6":               "us.anthropic.claude-sonnet-4-6",
		"claude-haiku-4-5":                "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"claude-haiku-4.5":                "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"claude-custom":                   defaultModelID,
		"nova-lite":                       "us.amazon.nova-lite-v1:0",
		"nova-micro":                      "us.amazon.nova-micro-v1:0",
		"nova-pro":                        "us.amazon.nova-pro-v1:0",
		"llama-3.3-70b":                   "us.meta.llama3-3-70b-instruct-v1:0",
		"titan-text":                      "amazon.titan-text-express-v1",
		"mistral-large":                   "mistral.mistral-large-2407-v1:0",
		"command-r-plus":                  "cohere.command-r-plus-v1:0",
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
			Model:    "arn:aws:bedrock:us-east-1:123456789012:custom-model/unsupported",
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
		// Extended thinking omits top_p and non-1.0 temperature.
		assert.NotContains(t, captured, "top_p")
		assert.NotContains(t, captured, "temperature")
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
			Model:               "llama-3.3",
			MaxTokens:           utils.ToPtr(int32(300)),
			MaxCompletionTokens: utils.ToPtr(int32(450)),
			Temperature:         utils.ToPtr(float32(0.2)),
			TopP:                utils.ToPtr(float32(0.85)),
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("be concise")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hello llama")}},
				{Role: "", Content: &openai.MessageContent{String: utils.ToPtr("empty role")}},
			},
		})
		require.NoError(t, err)
		wantPrompt := "<|begin_of_text|>" +
			"<|start_header_id|>system<|end_header_id|>\n\nbe concise<|eot_id|>" +
			"<|start_header_id|>user<|end_header_id|>\n\nhello llama<|eot_id|>" +
			"<|start_header_id|>user<|end_header_id|>\n\nempty role<|eot_id|>" +
			"<|start_header_id|>assistant<|end_header_id|>\n\n"
		assert.Equal(t, wantPrompt, captured["prompt"])
		assert.Equal(t, float64(450), captured["max_gen_len"])
		assert.InDelta(t, 0.85, captured["top_p"], 1e-4)
		assert.Equal(t, "llama reply", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(24), resp.Usage.TotalTokens)
	})

	t.Run("titan payload and response parsing including empty results", func(t *testing.T) {
		var callCount int
		var captured map[string]any
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					callCount++
					require.NoError(t, json.Unmarshal(params.Body, &captured))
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
			Model:               "titan-express",
			MaxTokens:           utils.ToPtr(int32(200)),
			MaxCompletionTokens: utils.ToPtr(int32(320)),
			Temperature:         utils.ToPtr(float32(0.3)),
			TopP:                utils.ToPtr(float32(0.75)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			Messages:            []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi titan")}}},
		}
		resp, err := ep.GenerateChatCompletion(ctx, req)
		require.NoError(t, err)
		genCfg := captured["textGenerationConfig"].(map[string]any)
		assert.Equal(t, float64(320), genCfg["maxTokenCount"])
		assert.InDelta(t, 0.75, genCfg["topP"], 1e-4)
		assert.Equal(t, []any{"END"}, genCfg["stopSequences"])
		assert.Equal(t, "titan reply", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(17), resp.Usage.TotalTokens)

		_, err = ep.GenerateChatCompletion(ctx, req)
		require.ErrorContains(t, err, "no results in Titan response")
	})

	t.Run("parse error branches across all families", func(t *testing.T) {
		_, err := parseBedrockResponse([]byte("{bad"), "us.anthropic.claude-sonnet-5-5", "claude-sonnet-5-5")
		require.ErrorContains(t, err, "failed to parse Claude response")

		_, err = parseBedrockResponse([]byte("{bad"), "us.amazon.nova-pro-v1:0", "nova-pro")
		require.ErrorContains(t, err, "failed to parse Nova response")

		_, err = parseBedrockResponse([]byte("{bad"), "us.meta.llama3-3-70b-instruct-v1:0", "llama")
		require.ErrorContains(t, err, "failed to parse Llama response")

		_, err = parseBedrockResponse([]byte("{bad"), "amazon.titan-text-express-v1", "titan")
		require.ErrorContains(t, err, "failed to parse Titan response")

		_, err = parseBedrockResponse([]byte("{bad"), "mistral.mistral-large-2407-v1:0", "mistral")
		require.ErrorContains(t, err, "failed to parse Mistral response")

		_, err = parseBedrockResponse([]byte(`{"outputs":[]}`), "mistral.mistral-large-2407-v1:0", "mistral")
		require.ErrorContains(t, err, "no outputs in Mistral response")

		_, err = parseBedrockResponse([]byte("{bad"), "cohere.command-r-plus-v1:0", "cohere")
		require.ErrorContains(t, err, "failed to parse Cohere response")

		_, err = parseBedrockResponse([]byte("{}"), "ai21.jamba-unsupported-v1:0", "jamba")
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
			Model:    "arn:aws:bedrock:us-east-1:123456789012:custom-model/unsupported",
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

		_, err = parseBedrockStreamChunk([]byte(`{}`), "ai21.jamba-unsupported-v1:0", "jamba", "id-4", 100)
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

		for _, model := range []string{"arn:aws:bedrock:us-east-1:123456789012:custom/ai21", "stability.sd3-5-large-v1:0"} {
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

func TestBedrockClaudeToolsVisionThinkingAndStreamingUsage(t *testing.T) {
	ctx := context.Background()

	t.Run("claude tools, tool_choice, tool_use, tool_result, vision, and sync tool_calls parse", func(t *testing.T) {
		var captured map[string]any
		ep := &Endpoint{
			region: "eu-west-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					assert.Equal(t, "eu.anthropic.claude-sonnet-4-6", *params.ModelId)
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{
							"content": [
								{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Paris"}}
							],
							"stop_reason": "tool_use",
							"usage": {"input_tokens": 55, "output_tokens": 18, "cache_creation_input_tokens": 12}
						}`),
					}, nil
				},
			},
		}

		schema := orderedmap.New()
		schema.Set("type", "object")
		parallelFalse := false
		isErr := true
		tcID1 := "toolu_prev_1"
		tcID2 := "toolu_prev_2"
		choiceRequired := openai.ToolChoiceRequired
		resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:             "claude-sonnet-4-6",
			Temperature:       utils.ToPtr(float32(0.5)),
			TopP:              utils.ToPtr(float32(0.9)),
			ParallelToolCalls: &parallelFalse,
			ToolChoice:        &openai.ToolChoice{Value: &choiceRequired},
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.FunctionTool{
						Name:        "get_weather",
						Description: utils.ToPtr("Fetch weather"),
						Parameters:  schema,
					},
				},
				{
					Type:     "function",
					Function: openai.FunctionTool{Name: "no_schema_tool"},
				},
			},
			Messages: []openai.Message{
				{Role: "developer", Content: &openai.MessageContent{String: utils.ToPtr("dev rule")}},
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "text", Text: utils.ToPtr("describe this")},
							{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64,iVBORw0KGgo="}},
							{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.invalid/pic.jpg"}},
						},
					},
				},
				{
					Role:    "assistant",
					Content: &openai.MessageContent{String: utils.ToPtr("calling tools")},
					ToolCalls: []openai.ToolCall{
						{Id: "toolu_prev_1", Type: "function", Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`}},
						{Id: "toolu_prev_2", Type: "function", Function: &openai.FunctionCall{Name: "no_schema_tool", Arguments: ``}},
					},
				},
				{Role: "tool", ToolCallId: &tcID1, Content: &openai.MessageContent{String: utils.ToPtr(`{"temp":20}`)}},
				{Role: "tool", ToolCallId: &tcID2, IsError: &isErr, Content: &openai.MessageContent{String: utils.ToPtr("failed")}},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "dev rule", captured["system"])
		assert.InDelta(t, 0.5, captured["temperature"], 1e-4)
		assert.InDelta(t, 0.9, captured["top_p"], 1e-4)

		tc := captured["tool_choice"].(map[string]any)
		assert.Equal(t, "any", tc["type"])
		assert.Equal(t, true, tc["disable_parallel_tool_use"])

		tools := captured["tools"].([]any)
		require.Len(t, tools, 2)

		msgs := captured["messages"].([]any)
		require.Len(t, msgs, 3) // user(vision), assistant(tool_use), user(merged tool_results)
		userBlocks := msgs[0].(map[string]any)["content"].([]any)
		require.Len(t, userBlocks, 3)
		img1 := userBlocks[1].(map[string]any)["source"].(map[string]any)
		assert.Equal(t, "base64", img1["type"])
		assert.Equal(t, "image/png", img1["media_type"])
		assert.Equal(t, "iVBORw0KGgo=", img1["data"])
		img2 := userBlocks[2].(map[string]any)["source"].(map[string]any)
		assert.Equal(t, "url", img2["type"])

		trBlocks := msgs[2].(map[string]any)["content"].([]any)
		require.Len(t, trBlocks, 2)
		assert.Equal(t, "tool_result", trBlocks[0].(map[string]any)["type"])
		assert.Equal(t, true, trBlocks[1].(map[string]any)["is_error"])

		assert.Equal(t, "tool_calls", resp.Choices[0].FinishReason)
		assert.Nil(t, resp.Choices[0].Message.Content)
		require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
		assert.Equal(t, "toolu_1", resp.Choices[0].Message.ToolCalls[0].Id)
		assert.Equal(t, "get_weather", resp.Choices[0].Message.ToolCalls[0].Function.Name)
		assert.JSONEq(t, `{"city":"Paris"}`, resp.Choices[0].Message.ToolCalls[0].Function.Arguments)
		require.NotNil(t, resp.Usage.PromptTokensDetails)
		assert.Equal(t, int32(12), resp.Usage.PromptTokensDetails.CacheCreationTokens)
	})

	t.Run("claude thinking allows temperature=1.0 and tool_choice variants and image validation errors", func(t *testing.T) {
		choiceAuto := openai.ToolChoiceAuto
		choiceNone := openai.ToolChoiceNone
		payloadBytes, err := createClaudePayload(&openai.ChatCompletionRequest{
			Model:       "claude-sonnet-4-6",
			Temperature: utils.ToPtr(float32(1.0)),
			TopP:        utils.ToPtr(float32(0.9)),
			Thinking:    &openai.ThinkingConfig{Type: "enabled"},
			ToolChoice:  &openai.ToolChoice{Value: &choiceAuto},
			Messages:    []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(payloadBytes, &m))
		assert.Equal(t, float64(1), m["temperature"])
		assert.NotContains(t, m, "top_p")
		assert.Equal(t, "auto", m["tool_choice"].(map[string]any)["type"])

		payloadBytes, err = createClaudePayload(&openai.ChatCompletionRequest{
			Model:      "claude-sonnet-4-6",
			ToolChoice: &openai.ToolChoice{Value: &choiceNone},
			Messages:   []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(payloadBytes, &m))
		assert.Equal(t, "none", m["tool_choice"].(map[string]any)["type"])

		payloadBytes, err = createClaudePayload(&openai.ChatCompletionRequest{
			Model:      "claude-sonnet-4-6",
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "my_fn"}}},
			Messages:   []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(payloadBytes, &m))
		assert.Equal(t, "tool", m["tool_choice"].(map[string]any)["type"])
		assert.Equal(t, "my_fn", m["tool_choice"].(map[string]any)["name"])

		// Invalid image data URI / scheme fail closed.
		_, err = createClaudePayload(&openai.ChatCompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []openai.Message{{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;no-comma"}}},
				},
			}},
		})
		require.ErrorContains(t, err, "missing comma")

		_, err = createClaudePayload(&openai.ChatCompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []openai.Message{{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png,"}}},
				},
			}},
		})
		require.ErrorContains(t, err, "base64")

		_, err = createClaudePayload(&openai.ChatCompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []openai.Message{{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "ftp://bad.example/img.png"}}},
				},
			}},
		})
		require.ErrorContains(t, err, "unsupported image URL scheme")
	})

	t.Run("claude streaming message_start prompt tokens and tool_use deltas", func(t *testing.T) {
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 6)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":42,"cache_read_input_tokens":10}}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_s1","name":"search"}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"go\"}"}}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "ap-northeast-2",
			client: &mockBedrockClient{
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					assert.Equal(t, "apac.anthropic.claude-sonnet-5-5", *params.ModelId)
					return ms, nil
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("search go")}}},
		})

		var toolID, toolName, finishReason string
		var toolArgs strings.Builder
		var toolIndices []int32
		var finalUsage *openai.Usage
		for chunk := range respCh {
			if len(chunk.Choices) > 0 {
				d := chunk.Choices[0].Delta
				for _, tc := range d.ToolCalls {
					if tc.Index != nil {
						toolIndices = append(toolIndices, *tc.Index)
					}
					if tc.Id != nil {
						toolID = *tc.Id
					}
					if tc.Function != nil {
						if tc.Function.Name != "" {
							toolName = tc.Function.Name
						}
						toolArgs.WriteString(tc.Function.Arguments)
					}
				}
				if chunk.Choices[0].FinishReason != nil {
					finishReason = *chunk.Choices[0].FinishReason
				}
			}
			if chunk.Usage != nil {
				finalUsage = chunk.Usage
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "toolu_s1", toolID)
		assert.Equal(t, "search", toolName)
		assert.Equal(t, `{"q":"go"}`, toolArgs.String())
		assert.Equal(t, []int32{0, 0, 0}, toolIndices)
		assert.Equal(t, "tool_calls", finishReason)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(42), finalUsage.PromptTokens)
		assert.Equal(t, int32(15), finalUsage.CompletionTokens)
		assert.Equal(t, int32(57), finalUsage.TotalTokens)
		require.NotNil(t, finalUsage.PromptTokensDetails)
		assert.Equal(t, int32(10), finalUsage.PromptTokensDetails.CachedTokens)
	})
}

func TestBedrockMistralAndCohereSyncAndStream(t *testing.T) {
	ctx := context.Background()

	t.Run("mistral sync and stream", func(t *testing.T) {
		var captured map[string]any
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 3)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"outputs":[]}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"outputs":[{"text":"bonjour ","stop_reason":null}]}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"outputs":[{"text":"monde","stop_reason":"length"}]}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					assert.Equal(t, "mistral.mistral-large-2407-v1:0", *params.ModelId)
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{"outputs":[{"text":"salut","stop_reason":"length"}]}`),
					}, nil
				},
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					return ms, nil
				},
			},
		}

		req := &openai.ChatCompletionRequest{
			Model:               "mistral.mistral-large-2407-v1:0",
			MaxCompletionTokens: utils.ToPtr(int32(128)),
			Temperature:         utils.ToPtr(float32(0.3)),
			TopP:                utils.ToPtr(float32(0.8)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("be french")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
				{Role: "assistant", Content: &openai.MessageContent{String: utils.ToPtr("salut")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("again")}},
			},
		}
		resp, err := ep.GenerateChatCompletion(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "salut", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Contains(t, captured["prompt"], "[INST]")
		assert.Equal(t, float64(128), captured["max_tokens"])

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		var sb strings.Builder
		var fr string
		for ch := range respCh {
			if ch.Choices[0].Delta.Content != nil {
				sb.WriteString(*ch.Choices[0].Delta.Content)
			}
			if ch.Choices[0].FinishReason != nil {
				fr = *ch.Choices[0].FinishReason
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "bonjour monde", sb.String())
		assert.Equal(t, "length", fr)

		_, err = parseBedrockStreamChunk([]byte(`{bad`), "mistral.mistral-large-2407-v1:0", "mistral", "id", 1)
		require.ErrorContains(t, err, "failed to parse Mistral stream chunk")
	})

	t.Run("cohere sync and stream", func(t *testing.T) {
		var captured map[string]any
		ms := &mockEventStream{ch: make(chan types.ResponseStream, 3)}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"event_type":"stream-start"}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"event_type":"text-generation","text":"hello cohere"}`)}}
		ms.ch <- &types.ResponseStreamMemberChunk{Value: types.PayloadPart{Bytes: []byte(`{"event_type":"stream-end","is_finished":true,"finish_reason":"MAX_TOKENS","response":{"meta":{"billed_units":{"input_tokens":7,"output_tokens":3}}}}`)}}
		close(ms.ch)

		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					assert.Equal(t, "cohere.command-r-plus-v1:0", *params.ModelId)
					require.NoError(t, json.Unmarshal(params.Body, &captured))
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{"text":"command reply","finish_reason":"ERROR_TOXIC","meta":{"billed_units":{"input_tokens":10,"output_tokens":5}}}`),
					}, nil
				},
				streamFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelWithResponseStreamInput) (bedrockEventStream, error) {
					return ms, nil
				},
			},
		}

		req := &openai.ChatCompletionRequest{
			Model:               "cohere.command-r-plus-v1:0",
			MaxCompletionTokens: utils.ToPtr(int32(200)),
			Temperature:         utils.ToPtr(float32(0.4)),
			TopP:                utils.ToPtr(float32(0.9)),
			FrequencyPenalty:    utils.ToPtr(float32(0.1)),
			PresencePenalty:     utils.ToPtr(float32(0.2)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"STOP"}},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("preamble text")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("first")}},
				{Role: "assistant", Content: &openai.MessageContent{String: utils.ToPtr("reply")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("second")}},
			},
		}
		resp, err := ep.GenerateChatCompletion(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "preamble text", captured["preamble"])
		assert.Equal(t, "second", captured["message"])
		assert.Len(t, captured["chat_history"].([]any), 2)
		assert.Equal(t, "command reply", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "content_filter", resp.Choices[0].FinishReason)
		assert.Equal(t, int32(15), resp.Usage.TotalTokens)

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		var text, fr string
		var usage *openai.Usage
		for ch := range respCh {
			if ch.Choices[0].Delta.Content != nil {
				text += *ch.Choices[0].Delta.Content
			}
			if ch.Choices[0].FinishReason != nil {
				fr = *ch.Choices[0].FinishReason
			}
			if ch.Usage != nil {
				usage = ch.Usage
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "hello cohere", text)
		assert.Equal(t, "length", fr)
		require.NotNil(t, usage)
		assert.Equal(t, int32(10), usage.TotalTokens)

		_, err = parseBedrockStreamChunk([]byte(`{bad`), "cohere.command-r-plus-v1:0", "cohere", "id", 1)
		require.ErrorContains(t, err, "failed to parse Cohere stream chunk")
	})
}

func TestBedrockCohereTitanV1EmbeddingsAndSD35Images(t *testing.T) {
	ctx := context.Background()

	t.Run("cohere.embed batch, titan-embed-text-v1 omits dimensions, and base64 encoding format", func(t *testing.T) {
		var capturedPayloads []map[string]any
		call := 0
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					call++
					var p map[string]any
					require.NoError(t, json.Unmarshal(params.Body, &p))
					capturedPayloads = append(capturedPayloads, p)
					switch {
					case strings.Contains(*params.ModelId, "cohere.embed"):
						if call == 1 {
							return &bedrockruntime.InvokeModelOutput{
								Body: []byte(`{"embeddings":[[0.1,0.2],[0.3,0.4]]}`),
							}, nil
						}
						return &bedrockruntime.InvokeModelOutput{
							Body: []byte(`{"embeddings":{"float":[[0.5,0.6]]}}`),
						}, nil
					default:
						return &bedrockruntime.InvokeModelOutput{
							Body: []byte(`{"embedding":[0.25,0.75],"inputTextTokenCount":3}`),
						}, nil
					}
				},
			},
		}

		encB64 := "base64"
		resp, err := ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model:          "cohere.embed-english-v3",
			Input:          []string{"a", "b"},
			EncodingFormat: &encB64,
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, "search_document", capturedPayloads[0]["input_type"])
		assert.Equal(t, "base64", resp.Data[0].EncodingFormat)
		assert.NotEmpty(t, resp.Data[0].RawBase64)

		// Typed float object format for Cohere v3/v4 embed.
		resp, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model: "cohere.embed-multilingual-v3",
			Input: []string{"c"},
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []float32{0.5, 0.6}, resp.Data[0].Embedding)

		// Empty cohere input does not invoke model.
		resp, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model: "cohere.embed-english-v3",
			Input: []string{},
		})
		require.NoError(t, err)
		assert.Empty(t, resp.Data)

		// Titan embed v1 MUST omit dimensions even when Dimensions is set.
		dims := int32(256)
		resp, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{
			Model:      "amazon.titan-embed-text-v1",
			Input:      []string{"hello"},
			Dimensions: &dims,
		})
		require.NoError(t, err)
		assert.NotContains(t, capturedPayloads[2], "dimensions")
		assert.Equal(t, int32(3), resp.Usage.TotalTokens)
	})

	t.Run("GenerateImage honors N, Quality, Stability SD3.5, and multiple images", func(t *testing.T) {
		var captured []map[string]any
		call := 0
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				invokeFunc: func(ctx context.Context, params *bedrockruntime.InvokeModelInput) (*bedrockruntime.InvokeModelOutput, error) {
					call++
					var p map[string]any
					require.NoError(t, json.Unmarshal(params.Body, &p))
					captured = append(captured, p)
					if call == 1 {
						return &bedrockruntime.InvokeModelOutput{
							Body: []byte(`{"images":["img1","img2"]}`),
						}, nil
					}
					return &bedrockruntime.InvokeModelOutput{
						Body: []byte(`{"images":["sd35img"]}`),
					}, nil
				},
			},
		}

		n := int32(2)
		hd := "hd"
		resp, err := ep.GenerateImage(ctx, &openai.ImageGenerationRequest{
			Prompt:  "mountain",
			N:       &n,
			Quality: &hd,
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, "img1", *resp.Data[0].B64JSON)
		assert.Equal(t, "img2", *resp.Data[1].B64JSON)
		cfg := captured[0]["imageGenerationConfig"].(map[string]any)
		assert.Equal(t, float64(2), cfg["numberOfImages"])
		assert.Equal(t, "premium", cfg["quality"])

		sdModel := "stability.sd3-5-large-v1:0"
		sz := "1792x1024"
		outFmt := "webp"
		resp, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{
			Model:        &sdModel,
			Prompt:       "cyberpunk city",
			Size:         &sz,
			OutputFormat: &outFmt,
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "sd35img", *resp.Data[0].B64JSON)
		assert.Equal(t, "cyberpunk city", captured[1]["prompt"])
		assert.Equal(t, "16:9", captured[1]["aspect_ratio"])
		assert.Equal(t, "webp", captured[1]["output_format"])

		assert.Equal(t, "9:16", sizeToAspectRatio(1024, 1792))
		assert.Equal(t, "1:1", sizeToAspectRatio(1024, 1024))
		assert.Equal(t, "3:2", sizeToAspectRatio(1500, 1000))
		assert.Equal(t, "2:3", sizeToAspectRatio(1000, 1500))
		assert.Equal(t, "standard", mapBedrockImageQuality("standard"))
	})
}

func TestBedrockModerateContent(t *testing.T) {
	ctx := context.Background()

	t.Run("missing guardrail returns clear configuration error and validates request", func(t *testing.T) {
		t.Setenv("BEDROCK_GUARDRAIL_ID", "")
		t.Setenv("BEDROCK_GUARDRAIL_VERSION", "")
		ep := &Endpoint{region: "us-east-1", client: &mockBedrockClient{}}

		_, err := ep.ModerateContent(ctx, nil)
		require.ErrorContains(t, err, "moderation request is required")

		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"hello"}})
		require.Error(t, err)
		assert.Equal(t, "bedrock content moderation requires BEDROCK_GUARDRAIL_ID or guardrail:<id>:<version> model", err.Error())

		ep.SetGuardrail("gr-empty-check", "")
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
		require.ErrorContains(t, err, "moderation input is required")
	})

	t.Run("unflagged and flagged multi-input moderation via SetGuardrail and model override", func(t *testing.T) {
		t.Setenv("BEDROCK_GUARDRAIL_ID", "")
		t.Setenv("BEDROCK_GUARDRAIL_VERSION", "")

		var seenIDs, seenVersions, seenTexts []string
		detected := true
		ep := &Endpoint{
			region: "us-east-1",
			client: &mockBedrockClient{
				guardrailFunc: func(_ context.Context, params *bedrockruntime.ApplyGuardrailInput) (*bedrockruntime.ApplyGuardrailOutput, error) {
					seenIDs = append(seenIDs, aws.ToString(params.GuardrailIdentifier))
					seenVersions = append(seenVersions, aws.ToString(params.GuardrailVersion))
					assert.Equal(t, types.GuardrailContentSourceInput, params.Source)
					require.Len(t, params.Content, 1)
					tb := params.Content[0].(*types.GuardrailContentBlockMemberText)
					txt := aws.ToString(tb.Value.Text)
					seenTexts = append(seenTexts, txt)

					switch txt {
					case "safe greeting":
						return &bedrockruntime.ApplyGuardrailOutput{
							Action: types.GuardrailActionNone,
							Assessments: []types.GuardrailAssessment{
								{
									ContentPolicy: &types.GuardrailContentPolicyAssessment{
										Filters: []types.GuardrailContentFilter{
											{
												Type:       types.GuardrailContentFilterTypeHate,
												Confidence: types.GuardrailContentFilterConfidenceNone,
												Action:     types.GuardrailContentPolicyActionNone,
											},
										},
									},
								},
							},
						}, nil
					case "hateful violent threat":
						return &bedrockruntime.ApplyGuardrailOutput{
							Action: types.GuardrailActionGuardrailIntervened,
							Assessments: []types.GuardrailAssessment{
								{
									ContentPolicy: &types.GuardrailContentPolicyAssessment{
										Filters: []types.GuardrailContentFilter{
											{
												Type:       types.GuardrailContentFilterTypeHate,
												Confidence: types.GuardrailContentFilterConfidenceHigh,
												Action:     types.GuardrailContentPolicyActionBlocked,
												Detected:   &detected,
											},
											{
												Type:       types.GuardrailContentFilterTypeViolence,
												Confidence: types.GuardrailContentFilterConfidenceMedium,
												Action:     types.GuardrailContentPolicyActionBlocked,
												Detected:   &detected,
											},
											{
												Type:       types.GuardrailContentFilterTypeInsults,
												Confidence: types.GuardrailContentFilterConfidenceLow,
												Action:     types.GuardrailContentPolicyActionNone,
											},
										},
									},
									TopicPolicy: &types.GuardrailTopicPolicyAssessment{
										Topics: []types.GuardrailTopic{
											{
												Name:     aws.String("weapons"),
												Type:     types.GuardrailTopicTypeDeny,
												Action:   types.GuardrailTopicPolicyActionBlocked,
												Detected: &detected,
											},
										},
									},
									WordPolicy: &types.GuardrailWordPolicyAssessment{
										CustomWords: []types.GuardrailCustomWord{
											{Match: aws.String("slur"), Action: types.GuardrailWordPolicyActionBlocked, Detected: &detected},
										},
									},
									SensitiveInformationPolicy: &types.GuardrailSensitiveInformationPolicyAssessment{
										PiiEntities: []types.GuardrailPiiEntityFilter{
											{Type: types.GuardrailPiiEntityTypeUsSocialSecurityNumber, Match: aws.String("123-45-6789"), Action: types.GuardrailSensitiveInformationPolicyActionAnonymized, Detected: &detected},
										},
									},
								},
							},
						}, nil
					default:
						return nil, errors.New("guardrail service error")
					}
				},
			},
		}

		// Configure via SetGuardrail (empty version defaults to DRAFT).
		ep.SetGuardrail("gr-default-123", "")
		resp, err := ep.ModerateContent(ctx, &openai.ModerationRequest{
			Input: []string{"safe greeting", "hateful violent threat"},
		})
		require.NoError(t, err)
		assert.Equal(t, "guardrail:gr-default-123:DRAFT", resp.Model)
		assert.True(t, strings.HasPrefix(resp.ID, "modr-bedrock-"))
		require.Len(t, resp.Results, 2)

		// First input: safe & unflagged.
		assert.False(t, resp.Results[0].Flagged)
		assert.False(t, resp.Results[0].Categories.Hate)
		assert.Equal(t, float32(0), resp.Results[0].CategoryScores.Hate)

		// Second input: flagged with categories & scores mapped.
		assert.True(t, resp.Results[1].Flagged)
		assert.True(t, resp.Results[1].Categories.Hate)
		assert.InDelta(t, 0.95, resp.Results[1].CategoryScores.Hate, 1e-4)
		assert.True(t, resp.Results[1].Categories.Violence)
		assert.InDelta(t, 0.65, resp.Results[1].CategoryScores.Violence, 1e-4)
		assert.True(t, resp.Results[1].Categories.Harassment)
		assert.True(t, resp.Results[1].Categories.Illicit)

		// Model override guardrail:<id>:<version> overrides configured guardrail.
		overrideModel := "guardrail:gr-override-99:3"
		resp, err = ep.ModerateContent(ctx, &openai.ModerationRequest{
			Model: &overrideModel,
			Input: []string{"safe greeting"},
		})
		require.NoError(t, err)
		assert.Equal(t, "guardrail:gr-override-99:3", resp.Model)
		assert.Equal(t, []string{"gr-default-123", "gr-default-123", "gr-override-99"}, seenIDs)
		assert.Equal(t, []string{"DRAFT", "DRAFT", "3"}, seenVersions)
		assert.Equal(t, []string{"safe greeting", "hateful violent threat", "safe greeting"}, seenTexts)

		// ARN guardrail model parsing.
		arnID, arnVer, ok := parseGuardrailModel("guardrail:arn:aws:bedrock:us-east-1:123456789012:guardrail/abc123:7")
		assert.True(t, ok)
		assert.Equal(t, "arn:aws:bedrock:us-east-1:123456789012:guardrail/abc123", arnID)
		assert.Equal(t, "7", arnVer)

		// Upstream error propagation.
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"trigger-error"}})
		require.ErrorContains(t, err, "failed to apply bedrock guardrail")
	})

	t.Run("BEDROCK_GUARDRAIL_ID and BEDROCK_GUARDRAIL_VERSION env defaults work in NewEndpoint", func(t *testing.T) {
		t.Setenv("BEDROCK_GUARDRAIL_ID", "env-guardrail-1")
		t.Setenv("BEDROCK_GUARDRAIL_VERSION", "2")
		ep, err := NewEndpoint("us-east-1", "test-ak", "test-sk", "")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()
		id, ver := ep.resolveGuardrail(nil)
		assert.Equal(t, "env-guardrail-1", id)
		assert.Equal(t, "2", ver)
	})
}
