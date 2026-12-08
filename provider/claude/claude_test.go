package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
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
		assert.Equal(t, int32(90), finalUsage.PromptTokens)
		assert.Equal(t, int32(15), finalUsage.CompletionTokens)
		assert.Equal(t, int32(105), finalUsage.TotalTokens)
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

// 1x1 valid PNG pixel
var samplePNGBytes = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestClaudeUnsupportedMethods(t *testing.T) {
	ep := newMockEndpoint(&mockAnthropicClient{})
	ctx := context.Background()

	_, err := ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GetFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ListFineTuningJobs(ctx, nil, nil)
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CancelFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
}

func TestClaudeImageDownloadAndMultimodal(t *testing.T) {
	ctx := context.Background()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(samplePNGBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer imgSrv.Close()

	ep := newMockEndpoint(&mockAnthropicClient{})

	// Without imageDownloader
	_, err := ep.processImageURL(ctx, &openai.ImageURL{URL: imgSrv.URL + "/ok.png"}, nil)
	require.ErrorContains(t, err, "image downloader is not configured")

	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:  image.SchemeHTTPAndHTTPS,
		Network: image.NetworkAllowPrivate,
	}))

	// Nil / blank URL
	_, err = ep.processImageURL(ctx, nil, nil)
	require.ErrorContains(t, err, "image url is required")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "   "}, nil)
	require.ErrorContains(t, err, "image url is required")

	// Failed download
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: imgSrv.URL + "/missing.png"}, nil)
	require.ErrorContains(t, err, "failed to process image")

	// Valid HTTP image with ephemeral cache control + request-level cache control on image tail
	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:        "claude-sonnet-5-5",
		CacheControl: &openai.CacheControl{Type: "ephemeral"},
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: utils.ToPtr("describe")},
						{
							Type:         "image_url",
							ImageURL:     &openai.ImageURL{URL: imgSrv.URL + "/ok.png"},
							CacheControl: &openai.CacheControl{Type: "ephemeral"},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, params.Messages, 1)
	require.Len(t, params.Messages[0].Content, 2)
	require.NotNil(t, params.Messages[0].Content[1].OfImage)
	assert.NotEmpty(t, params.Messages[0].Content[1].OfImage.CacheControl.Type)

	// Data URI image
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)
	blk, err := ep.processImageURL(ctx, &openai.ImageURL{URL: dataURI}, nil)
	require.NoError(t, err)
	require.NotNil(t, blk.OfImage)
}

func TestClaudeMessageConversionToolsThinkingAndErrors(t *testing.T) {
	ctx := context.Background()
	ep := newMockEndpoint(&mockAnthropicClient{})

	t.Run("toAnthropicRole covers all roles", func(t *testing.T) {
		for _, r := range []string{"user", "tool", "function"} {
			role, err := toAnthropicRole(r)
			require.NoError(t, err)
			assert.Equal(t, anthropic.MessageParamRoleUser, role)
		}
		role, err := toAnthropicRole("assistant")
		require.NoError(t, err)
		assert.Equal(t, anthropic.MessageParamRoleAssistant, role)

		_, err = toAnthropicRole("developer")
		require.ErrorContains(t, err, "unsupported message role")
	})

	t.Run("tool calls, tool results, legacy function_call/function, refusal", func(t *testing.T) {
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-3-opus",
			MaxTokens:           utils.ToPtr(int32(100)),
			MaxCompletionTokens: utils.ToPtr(int32(200)),
			Temperature:         utils.ToPtr(float32(0.5)),
			TopP:                utils.ToPtr(float32(0.9)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"STOP"}},
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("weather?")}},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: "tc-1", Type: "function", Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`}},
					},
				},
				{Role: "tool", ToolCallId: utils.ToPtr("tc-1"), Content: &openai.MessageContent{String: utils.ToPtr(`{"temp":20}`)}},
				{
					Role:         "assistant",
					FunctionCall: &openai.FunctionCall{Name: "legacy_fn", Arguments: `{"x":1}`},
				},
				{Role: "function", Name: utils.ToPtr("legacy_fn"), Content: &openai.MessageContent{String: utils.ToPtr(`{"y":2}`)}},
				{Role: "assistant", Refusal: utils.ToPtr("cannot comply")},
			},
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "get_weather", Description: utils.ToPtr("Gets weather")}},
				{Type: "function", Function: openai.FunctionTool{Name: "no_desc"}},
			},
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "get_weather"}}},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(200), params.MaxTokens)
		assert.Equal(t, []string{"STOP"}, params.StopSequences)
		assert.Len(t, params.Messages, 6)
		assert.Len(t, params.Tools, 2)
		require.NotNil(t, params.ToolChoice.OfTool)
		assert.Equal(t, "get_weather", params.ToolChoice.OfTool.Name)
		assert.Equal(t, int64(4096), defaultMaxTokensForModel("claude-3-opus"))
		assert.Equal(t, int64(8192), defaultMaxTokensForModel("claude-sonnet-5-5"))
	})

	t.Run("legacy functions parameter conversion", func(t *testing.T) {
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model: "claude-sonnet-5-5",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
			},
			Functions: []openai.LegacyFunction{
				{Name: "f1", Description: utils.ToPtr("desc1")},
				{Name: "f2"},
			},
		})
		require.NoError(t, err)
		assert.Len(t, params.Tools, 2)
	})

	t.Run("thinking disabled and reasoning effort levels without explicit cap", func(t *testing.T) {
		p := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(p, &openai.ChatCompletionRequest{Thinking: &openai.ThinkingConfig{Type: "disabled"}}, "claude-sonnet-5-5", false))
		assert.NotNil(t, p.Thinking.OfDisabled)

		pDef := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(pDef, &openai.ChatCompletionRequest{Thinking: &openai.ThinkingConfig{Type: "enabled"}}, "claude-sonnet-5-5", false))
		require.NotNil(t, pDef.Thinking.OfEnabled)
		assert.Equal(t, int64(4096), pDef.Thinking.OfEnabled.BudgetTokens)
		assert.Equal(t, int64(8192), pDef.MaxTokens)

		for effort, wantBudget := range map[string]int64{"low": 2048, "medium": 8192, "high": 16384} {
			e := effort
			pe := &anthropic.MessageNewParams{MaxTokens: 1000}
			require.NoError(t, applyThinkingConfig(pe, &openai.ChatCompletionRequest{ReasoningEffort: &e}, "claude-sonnet-5-5", false))
			require.NotNil(t, pe.Thinking.OfEnabled)
			assert.Equal(t, wantBudget, pe.Thinking.OfEnabled.BudgetTokens)
			assert.Equal(t, wantBudget+4096, pe.MaxTokens)
		}

		unknown := "ultra"
		pu := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(pu, &openai.ChatCompletionRequest{ReasoningEffort: &unknown}, "claude-sonnet-5-5", false))
		assert.Nil(t, pu.Thinking.OfEnabled)
	})

	t.Run("tool_choice variants and error cases", func(t *testing.T) {
		tc, err := toClaudeToolChoice(nil)
		require.NoError(t, err)
		assert.Nil(t, tc.OfAuto)

		auto := openai.ToolChoiceAuto
		tc, err = toClaudeToolChoice(&openai.ToolChoice{Value: &auto})
		require.NoError(t, err)
		assert.NotNil(t, tc.OfAuto)

		req := openai.ToolChoiceRequired
		tc, err = toClaudeToolChoice(&openai.ToolChoice{Value: &req})
		require.NoError(t, err)
		assert.NotNil(t, tc.OfAny)

		none := openai.ToolChoiceNone
		tc, err = toClaudeToolChoice(&openai.ToolChoice{Value: &none})
		require.NoError(t, err)
		assert.NotNil(t, tc.OfNone)

		_, err = toClaudeToolChoice(&openai.ToolChoice{})
		require.ErrorContains(t, err, "tool_choice must be")

		_, err = toClaudeToolChoice(&openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "code_interpreter", Function: &openai.Function{Name: "x"}}})
		require.ErrorContains(t, err, "unsupported tool type")
	})

	t.Run("validation errors in params and message blocks", func(t *testing.T) {
		_, err := ep.toClaudeParams(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		// Bad role
		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "unknown", Content: &openai.MessageContent{String: utils.ToPtr("x")}}},
		})
		require.ErrorContains(t, err, "unsupported message role")

		// Tool message errors
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "tool"}, nil)
		require.ErrorContains(t, err, "string content")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "tool", Content: &openai.MessageContent{String: utils.ToPtr("ok")}}, nil)
		require.ErrorContains(t, err, "tool call ID")

		// Function message errors
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function"}, nil)
		require.ErrorContains(t, err, "string content")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function", Content: &openai.MessageContent{String: utils.ToPtr("ok")}}, nil)
		require.ErrorContains(t, err, "function name")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function", Name: utils.ToPtr("missing"), Content: &openai.MessageContent{String: utils.ToPtr("ok")}}, map[string]string{})
		require.ErrorContains(t, err, "function name")

		// Unsupported part type
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{
			Role:    "user",
			Content: &openai.MessageContent{Parts: []openai.Part{{Type: "input_audio"}}},
		}, nil)
		require.ErrorContains(t, err, "unsupported content part type")

		// Bad tool call
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{
			Role:      "assistant",
			ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: nil}},
		}, nil)
		require.ErrorContains(t, err, "missing function definition")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{
			Role:      "assistant",
			ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: &openai.FunctionCall{Name: "f", Arguments: "{bad"}}},
		}, nil)
		require.ErrorContains(t, err, "failed to parse tool call arguments")

		// Bad function call args
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{
			Role:         "assistant",
			FunctionCall: &openai.FunctionCall{Name: "f", Arguments: "{bad"},
		}, map[string]string{"f": "call-f-0"})
		require.ErrorContains(t, err, "failed to parse function call arguments")

		// Empty message
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "user"}, nil)
		require.ErrorContains(t, err, "must contain content")

		// Bad system message propagates
		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model: "claude-sonnet-5-5",
			Messages: []openai.Message{
				{Role: "system"},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
			},
		})
		require.ErrorContains(t, err, "must contain content")

		// Unsupported tool type in tools
		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			Tools:    []openai.Tool{{Type: "retrieval"}},
		})
		require.ErrorContains(t, err, "unsupported tool type")

		// Invalid tool_choice propagates
		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:      "claude-sonnet-5-5",
			Messages:   []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			ToolChoice: &openai.ToolChoice{},
		})
		require.ErrorContains(t, err, "tool_choice")
	})
}

func TestClaudeResponseConversionAndStreamingErrors(t *testing.T) {
	// Nil response error
	_, err := toOpenAiResponse(nil)
	require.ErrorContains(t, err, "nil Claude response")

	// Response with thinking + text + tool_use
	var msg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "msg_full",
		"type": "message",
		"role": "assistant",
		"model": "claude-sonnet-5-5",
		"stop_reason": "tool_use",
		"content": [
			{"type": "thinking", "thinking": "hmm"},
			{"type": "text", "text": "calling tool"},
			{"type": "tool_use", "id": "tu_1", "name": "lookup", "input": {"k": "v"}}
		],
		"usage": {"input_tokens": 10, "output_tokens": 5}
	}`), &msg))

	resp, err := toOpenAiResponse(&msg)
	require.NoError(t, err)
	assert.Equal(t, "tool_calls", resp.Choices[0].FinishReason)
	assert.Equal(t, "calling tool", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, "hmm", *resp.Choices[0].Message.ReasoningContent)
	require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
	assert.Equal(t, "lookup", resp.Choices[0].Message.ToolCalls[0].Function.Name)

	// Finish reasons
	assert.Equal(t, "length", toOpenAiFinishReason(anthropic.StopReasonMaxTokens))
	assert.Equal(t, "length", toOpenAiFinishReason(anthropic.StopReasonModelContextWindowExceeded))
	assert.Equal(t, "tool_calls", toOpenAiFinishReason(anthropic.StopReasonToolUse))
	assert.Equal(t, "content_filter", toOpenAiFinishReason(anthropic.StopReasonRefusal))
	assert.Equal(t, "stop", toOpenAiFinishReason(anthropic.StopReasonEndTurn))
	assert.Equal(t, "stop", toOpenAiFinishReason(anthropic.StopReasonStopSequence))
	assert.Equal(t, "stop", toOpenAiFinishReason("other"))

	// Clamping bounds
	assert.Equal(t, int32(math.MaxInt32), clampInt64ToInt32(int64(math.MaxInt32)+100))
	assert.Equal(t, int32(math.MinInt32), clampInt64ToInt32(int64(math.MinInt32)-100))

	// splitDateSuffix edge cases
	b, d := splitDateSuffix("short")
	assert.Equal(t, "short", b)
	assert.Empty(t, d)
	b, d = splitDateSuffix("claude-sonnet_20261015")
	assert.Equal(t, "claude-sonnet_20261015", b)
	assert.Empty(t, d)
	b, d = splitDateSuffix("claude-sonnet-202610ab")
	assert.Equal(t, "claude-sonnet-202610ab", b)
	assert.Empty(t, d)

	// Streaming error cases: invalid request, nil stream, stream with orphan input_json_delta, empty deltas, usage updates, and stream.Err
	ep := newMockEndpoint(&mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			return nil
		},
	})
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "request is required")

	respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "failed to initialize Claude stream")

	// Stream with empty deltas, orphan input_json_delta, updated input/cache usage in message_delta, and initial stream error
	ssePayload := strings.Join([]string{
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"input_tokens":70,"cache_read_input_tokens":30,"output_tokens":9}}`,
		"",
	}, "\n") + "\n"

	epStream := newMockEndpoint(&mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			httpResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(ssePayload)),
			}
			return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
		},
	})
	respCh, errCh = epStream.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var gotArgs string
	var gotUsage *openai.Usage
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Function != nil {
					gotArgs += tc.Function.Arguments
				}
			}
		}
		if chunk.Usage != nil {
			gotUsage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, `{"a":1}`, gotArgs)
	require.NotNil(t, gotUsage)
	assert.Equal(t, int32(100), gotUsage.PromptTokens)
	assert.Equal(t, int32(109), gotUsage.TotalTokens)
	require.NotNil(t, gotUsage.PromptTokensDetails)
	assert.Equal(t, int32(30), gotUsage.PromptTokensDetails.CachedTokens)

	// Stream error propagation from ssestream
	epStreamErr := newMockEndpoint(&mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			return ssestream.NewStream[anthropic.MessageStreamEventUnion](nil, errors.New("upstream stream failure"))
		},
	})
	respCh, errCh = epStreamErr.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "upstream stream failure")
}

func TestClaudeHTTPTestWireRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/messages", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "msg_wire_1",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5",
			"stop_reason": "end_turn",
			"content": [{"type": "text", "text": "hello over wire"}],
			"usage": {"input_tokens": 11, "output_tokens": 4}
		}`))
	}))
	defer srv.Close()

	sdkClient := anthropic.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(srv.Client()),
	)
	ep := &Endpoint{client: &sdkClient.Messages}

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("wire")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "hello over wire", *resp.Choices[0].Message.Content.String)
}

func TestClaudeToolInputSchemaNotDoubleNested(t *testing.T) {
	t.Run("standard JSON schema maps properties, required, and extra fields at root", func(t *testing.T) {
		var params orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"description": "Weather query parameters",
			"properties": {
				"city": {"type": "string", "description": "City name"},
				"unit": {"$ref": "#/$defs/Unit"}
			},
			"required": ["city"],
			"additionalProperties": false,
			"$defs": {
				"Unit": {"type": "string", "enum": ["c", "f"]}
			}
		}`), &params))

		tools, err := toClaudeToolParams([]openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:        "get_weather",
					Description: utils.ToPtr("Gets the current weather"),
					Parameters:  &params,
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, tools, 1)

		raw, err := json.Marshal(tools[0])
		require.NoError(t, err)

		var wire map[string]any
		require.NoError(t, json.Unmarshal(raw, &wire))
		inputSchema, ok := wire["input_schema"].(map[string]any)
		require.True(t, ok, "expected top-level input_schema object, got: %s", string(raw))
		assert.Equal(t, "object", inputSchema["type"])
		assert.Equal(t, []any{"city"}, inputSchema["required"])
		assert.Equal(t, false, inputSchema["additionalProperties"])
		assert.Equal(t, "Weather query parameters", inputSchema["description"])
		assert.Contains(t, inputSchema, "$defs")

		props, ok := inputSchema["properties"].(map[string]any)
		require.True(t, ok)
		assert.Contains(t, props, "city")
		assert.Contains(t, props, "unit")
		assert.NotContains(t, props, "properties", "properties must not be double-nested")
		assert.NotContains(t, props, "required", "required must not be nested inside properties")
	})

	t.Run("bare properties map without root keywords wraps cleanly under properties", func(t *testing.T) {
		var bare orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"city": {"type": "string"},
			"type": {"type": "string"}
		}`), &bare))

		tools, err := toClaudeToolParams([]openai.Tool{
			{Type: "function", Function: openai.FunctionTool{Name: "bare_tool", Parameters: &bare}},
		})
		require.NoError(t, err)

		raw, err := json.Marshal(tools[0])
		require.NoError(t, err)

		var wire map[string]any
		require.NoError(t, json.Unmarshal(raw, &wire))
		inputSchema := wire["input_schema"].(map[string]any)
		assert.Equal(t, "object", inputSchema["type"])
		props := inputSchema["properties"].(map[string]any)
		assert.Contains(t, props, "city")
		assert.Contains(t, props, "type")
	})

	t.Run("zero-argument object schema preserves root without fabricating properties", func(t *testing.T) {
		var zeroArg orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{"type":"object","additionalProperties":false}`), &zeroArg))

		tools, err := toClaudeToolParamsFromFunctions([]openai.LegacyFunction{
			{Name: "ping_fn", Parameters: &zeroArg},
		})
		require.NoError(t, err)

		raw, err := json.Marshal(tools[0])
		require.NoError(t, err)

		var wire map[string]any
		require.NoError(t, json.Unmarshal(raw, &wire))
		inputSchema := wire["input_schema"].(map[string]any)
		assert.Equal(t, "object", inputSchema["type"])
		assert.Equal(t, false, inputSchema["additionalProperties"])
		assert.NotContains(t, inputSchema, "properties")
	})

	t.Run("invalid schemas fail closed", func(t *testing.T) {
		for name, raw := range map[string]string{
			"non-object root type": `{"type":"string"}`,
			"non-array required":   `{"type":"object","required":"city"}`,
			"non-string required":  `{"type":"object","required":[123]}`,
			"non-object props":     `{"type":"object","properties":"bad"}`,
		} {
			var m orderedmap.Map
			require.NoError(t, json.Unmarshal([]byte(raw), &m), name)
			_, err := toClaudeToolParams([]openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "bad", Parameters: &m}},
			})
			require.Error(t, err, name)
		}
	})
}

func TestClaudePromptCacheUsageAccounting(t *testing.T) {
	t.Run("sync response sums uncached + cache_read + cache_creation", func(t *testing.T) {
		var msg anthropic.Message
		require.NoError(t, json.Unmarshal([]byte(`{
			"id": "msg_cache_heavy",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5",
			"stop_reason": "end_turn",
			"content": [{"type": "text", "text": "cached reply"}],
			"usage": {
				"input_tokens": 100,
				"cache_read_input_tokens": 10000,
				"cache_creation_input_tokens": 2000,
				"output_tokens": 500
			}
		}`), &msg))

		resp, err := toOpenAiResponse(&msg)
		require.NoError(t, err)
		assert.Equal(t, int32(12100), resp.Usage.PromptTokens)
		assert.Equal(t, int32(500), resp.Usage.CompletionTokens)
		assert.Equal(t, int32(12600), resp.Usage.TotalTokens)
		require.NotNil(t, resp.Usage.PromptTokensDetails)
		assert.Equal(t, int32(10000), resp.Usage.PromptTokensDetails.CachedTokens)
		assert.Equal(t, int32(2000), resp.Usage.PromptTokensDetails.CacheCreationTokens)
		// Verify end-to-end Anthropic cache-read + cache-write USD cost wiring:
		// claude-sonnet-5-5: 100*$2 + 10000*$0.10 + 2000*$2.50 + 500*$10 per 1M = $0.0112
		assert.InDelta(t, 0.0112, cost.CalculateChatCostForProvider("claude", "claude-sonnet-5-5", resp.Usage), 1e-12)
	})

	t.Run("streaming response preserves cache_read and cache_creation across start and delta", func(t *testing.T) {
		ssePayload := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"msg_cache_stream","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":10000,"cache_creation_input_tokens":2000}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"output_tokens":500}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")

		ep := newMockEndpoint(&mockAnthropicClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				httpResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(ssePayload)),
				}
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
			},
		})

		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		var finalUsage *openai.Usage
		for chunk := range respCh {
			if chunk.Usage != nil {
				finalUsage = chunk.Usage
			}
		}
		require.NoError(t, <-errCh)
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(12100), finalUsage.PromptTokens)
		assert.Equal(t, int32(500), finalUsage.CompletionTokens)
		assert.Equal(t, int32(12600), finalUsage.TotalTokens)
		require.NotNil(t, finalUsage.PromptTokensDetails)
		assert.Equal(t, int32(10000), finalUsage.PromptTokensDetails.CachedTokens)
		assert.Equal(t, int32(2000), finalUsage.PromptTokensDetails.CacheCreationTokens)
	})
}

func TestClaudeThinkingRespectsExplicitMaxTokens(t *testing.T) {
	ctx := context.Background()
	ep := newMockEndpoint(&mockAnthropicClient{})
	baseMsg := []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("think")}}}

	t.Run("explicit max_completion_tokens 2048 + reasoning_effort high clamps budget and never raises cap", func(t *testing.T) {
		effort := "high"
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxCompletionTokens: utils.ToPtr(int32(2048)),
			ReasoningEffort:     &effort,
			Messages:            baseMsg,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(2048), params.MaxTokens)
		require.NotNil(t, params.Thinking.OfEnabled)
		assert.Equal(t, int64(2047), params.Thinking.OfEnabled.BudgetTokens)
	})

	t.Run("explicit max_completion_tokens 1000 + reasoning_effort high returns validation error", func(t *testing.T) {
		effort := "high"
		_, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxCompletionTokens: utils.ToPtr(int32(1000)),
			ReasoningEffort:     &effort,
			Messages:            baseMsg,
		})
		require.ErrorContains(t, err, "max_tokens must exceed minimum thinking budget (1024)")
	})

	t.Run("explicit thinking budget must be >= 1024 and < explicit max_tokens", func(t *testing.T) {
		tooLow := int32(512)
		_, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxCompletionTokens: utils.ToPtr(int32(4096)),
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &tooLow},
			Messages:            baseMsg,
		})
		require.ErrorContains(t, err, "at least 1024")

		equalToCap := int32(2048)
		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxCompletionTokens: utils.ToPtr(int32(2048)),
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &equalToCap},
			Messages:            baseMsg,
		})
		require.ErrorContains(t, err, "must be less than max_tokens")

		validBudget := int32(1500)
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-sonnet-5-5",
			MaxCompletionTokens: utils.ToPtr(int32(2048)),
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &validBudget},
			Messages:            baseMsg,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(2048), params.MaxTokens)
		assert.Equal(t, int64(1500), params.Thinking.OfEnabled.BudgetTokens)
	})

	t.Run("without explicit cap raises default max_tokens up to model limit", func(t *testing.T) {
		effort := "high"
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:           "claude-sonnet-5-5",
			ReasoningEffort: &effort,
			Messages:        baseMsg,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(16384), params.Thinking.OfEnabled.BudgetTokens)
		assert.Equal(t, int64(20480), params.MaxTokens)

		nearLimit := int32(62000)
		paramsCapped, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Thinking: &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &nearLimit},
			Messages: baseMsg,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(64000), paramsCapped.MaxTokens)
	})
}

func TestClaudeSharedImageRequestBudgetFailsClosed(t *testing.T) {
	ctx := context.Background()
	var fetches int
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer imgSrv.Close()

	ep := newMockEndpoint(&mockAnthropicClient{})
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 2,
		MaxTotalBytes:       int64(len(samplePNGBytes) * 2),
	}))

	// 3 images in a single request must fail closed on the 3rd image via shared request budget.
	_, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/1.png"}},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/2.png"}},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/3.png"}},
					},
				},
			},
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, image.ErrImageBudgetExceeded)
	assert.LessOrEqual(t, fetches, 2, "must stop fetching before accumulating over-budget copies")

	// Byte-budget enforcement on repeated identical data URIs too.
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)
	epByteCap := newMockEndpoint(&mockAnthropicClient{})
	epByteCap.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 10,
		MaxTotalBytes:       int64(len(samplePNGBytes)*2 - 1),
	}))
	_, err = epByteCap.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
					},
				},
			},
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, image.ErrImageBudgetExceeded)
}
