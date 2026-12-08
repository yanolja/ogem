package vclaude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	assert.Equal(t, int32(50), usage.PromptTokens)
	assert.Equal(t, int32(60), usage.TotalTokens)
	require.NotNil(t, usage.PromptTokensDetails)
	assert.Equal(t, int32(20), usage.PromptTokensDetails.CachedTokens)

	_, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, anthropic.Model("claude-haiku-5-5"), pingedModel)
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
		{"latest versioned alias sonnet 4.6", "claude-sonnet-4-6-latest", "claude-sonnet-4-6"},
		{"preserves vertex at-date suffix", "claude-sonnet-5-5@20261015", "claude-sonnet-5-5@20261015"},
		{"normalizes anthropic hyphen-date to vertex at-date", "claude-sonnet-5-5-20261015", "claude-sonnet-5-5@20261015"},
		{"normalizes dot and hyphen-date", "claude-haiku-4.5-20251001", "claude-haiku-4-5@20251001"},
		{"normalizes future claude hyphen-date", "claude-sonnet-6-0-20270101", "claude-sonnet-6-0@20270101"},
		{"passes through unknown model", "custom-model", "custom-model"},
		{"passes through empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, standardizeModelName(tt.input))
		})
	}
}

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

func TestVClaudeNewEndpointLifecycleAndUnsupportedMethods(t *testing.T) {
	_, err := NewEndpoint("", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewEndpoint("   ", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewEndpoint("my-project", "")
	require.ErrorContains(t, err, "region")
	_, err = NewEndpoint("my-project", "   ")
	require.ErrorContains(t, err, "region")

	ep := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			newFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				return nil, errors.New("ping fail")
			},
		},
	}
	assert.Equal(t, "vclaude", ep.Provider())
	assert.Equal(t, "us-east5", ep.Region())
	assert.NoError(t, ep.Shutdown())

	ctx := context.Background()
	_, err = ep.Ping(ctx)
	require.ErrorContains(t, err, "ping fail")

	_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{})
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

func TestVClaudeMultimodalCacheAndSystemValidation(t *testing.T) {
	ctx := context.Background()
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(samplePNGBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer imgSrv.Close()

	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:  image.SchemeHTTPAndHTTPS,
		Network: image.NetworkAllowPrivate,
	}))

	// Valid text + image with ephemeral cache control and request-level cache control on image tail
	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:        "claude-sonnet-5-5",
		CacheControl: &openai.CacheControl{Type: "ephemeral"},
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("sys prompt")}},
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: utils.ToPtr("look"), CacheControl: &openai.CacheControl{Type: "ephemeral"}},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/ok.png"}, CacheControl: &openai.CacheControl{Type: "ephemeral"}},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, params.System, 1)
	assert.NotEmpty(t, params.System[0].CacheControl.Type)
	require.Len(t, params.Messages, 1)
	require.NotNil(t, params.Messages[0].Content[1].OfImage)
	assert.NotEmpty(t, params.Messages[0].Content[1].OfImage.CacheControl.Type)

	// Request-level cache control when tail is text block
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)
	paramsTextTail, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:        "claude-sonnet-5-5",
		CacheControl: &openai.CacheControl{Type: "ephemeral"},
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
						{Type: "text", Text: utils.ToPtr("caption")},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, paramsTextTail.Messages[0].Content[1].OfText)
	assert.NotEmpty(t, paramsTextTail.Messages[0].Content[1].OfText.CacheControl.Type)

	// Download failure
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/missing.png"}}}}},
		},
	})
	require.ErrorContains(t, err, "failed to process image")

	// System message with image fails
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}}}}},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
		},
	})
	require.ErrorContains(t, err, "system message must contain only text blocks")

	// System message with empty content fails
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "system"},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
		},
	})
	require.ErrorContains(t, err, "message must have content")
}

func TestVClaudeParamsMessagesToolsThinkingAndErrors(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}

	t.Run("full message roles, tools, tool_choice, thinking, params", func(t *testing.T) {
		budget := int32(2048)
		params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:               "claude-3-opus",
			MaxTokens:           utils.ToPtr(int32(128)),
			MaxCompletionTokens: utils.ToPtr(int32(4096)),
			Temperature:         utils.ToPtr(float32(0.4)),
			TopP:                utils.ToPtr(float32(0.85)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"DONE"}},
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("check weather")}},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: "tc-1", Type: "function", Function: &openai.FunctionCall{Name: "weather", Arguments: `{"city":"Tokyo"}`}},
					},
				},
				{Role: "tool", ToolCallId: utils.ToPtr("tc-1"), Content: &openai.MessageContent{String: utils.ToPtr(`{"c":22}`)}},
				{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "legacy", Arguments: `{"n":1}`}},
				{Role: "function", Name: utils.ToPtr("legacy"), Content: &openai.MessageContent{String: utils.ToPtr(`{"ok":true}`)}},
				{Role: "assistant", Refusal: utils.ToPtr("refused")},
			},
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "weather", Description: utils.ToPtr("Weather lookup")}},
				{Type: "function", Function: openai.FunctionTool{Name: "plain_tool"}},
			},
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "weather"}}},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(4096), params.MaxTokens)
		assert.Equal(t, []string{"DONE"}, params.StopSequences)
		assert.Len(t, params.Messages, 6)
		assert.Len(t, params.Tools, 2)
		require.NotNil(t, params.ToolChoice.OfTool)
		assert.Equal(t, "weather", params.ToolChoice.OfTool.Name)
		assert.Equal(t, int64(4096), defaultMaxTokensForModel("claude-3-opus"))
		assert.Equal(t, int64(8192), defaultMaxTokensForModel("claude-sonnet-5-5"))
	})

	t.Run("thinking disabled and reasoning effort levels without explicit cap", func(t *testing.T) {
		pDis := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(pDis, &openai.ChatCompletionRequest{Thinking: &openai.ThinkingConfig{Type: "disabled"}}, "claude-sonnet-5-5", false))
		assert.NotNil(t, pDis.Thinking.OfDisabled)

		pDef := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(pDef, &openai.ChatCompletionRequest{Thinking: &openai.ThinkingConfig{Type: "enabled"}}, "claude-sonnet-5-5", false))
		require.NotNil(t, pDef.Thinking.OfEnabled)
		assert.Equal(t, int64(4096), pDef.Thinking.OfEnabled.BudgetTokens)
		assert.Equal(t, int64(8192), pDef.MaxTokens)

		for eff, want := range map[string]int64{"low": 2048, "medium": 8192, "high": 16384} {
			e := eff
			pe := &anthropic.MessageNewParams{MaxTokens: 1000}
			require.NoError(t, applyThinkingConfig(pe, &openai.ChatCompletionRequest{ReasoningEffort: &e}, "claude-sonnet-5-5", false))
			require.NotNil(t, pe.Thinking.OfEnabled)
			assert.Equal(t, want, pe.Thinking.OfEnabled.BudgetTokens)
			assert.Equal(t, want+4096, pe.MaxTokens)
		}

		unknown := "max"
		pu := &anthropic.MessageNewParams{MaxTokens: 1000}
		require.NoError(t, applyThinkingConfig(pu, &openai.ChatCompletionRequest{ReasoningEffort: &unknown}, "claude-sonnet-5-5", false))
		assert.Nil(t, pu.Thinking.OfEnabled)
	})

	t.Run("tool_choice variants and errors", func(t *testing.T) {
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
		require.ErrorContains(t, err, "tool field must be set")

		_, err = toClaudeToolChoice(&openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "other", Function: &openai.Function{Name: "f"}}})
		require.ErrorContains(t, err, "unsupported tool type")
	})

	t.Run("validation errors", func(t *testing.T) {
		_, err := ep.toClaudeParams(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{Model: "claude-sonnet-5-5"})
		require.ErrorContains(t, err, "at least one message is required")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("only sys")}}},
		})
		require.ErrorContains(t, err, "at least one non-system message is required")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "developer", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "unsupported message role")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:          "claude-sonnet-5-5",
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			ResponseFormat: &openai.ResponseFormat{Type: "json_object"},
		})
		require.ErrorContains(t, err, "response_format is not supported")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			Tools:    []openai.Tool{{Type: "retrieval"}},
		})
		require.ErrorContains(t, err, "unsupported tool type")

		_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
			Model:      "claude-sonnet-5-5",
			Messages:   []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
			ToolChoice: &openai.ToolChoice{},
		})
		require.ErrorContains(t, err, "tool field must be set")

		// Tool / function / part / toolcall block errors
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "tool"}, nil)
		require.ErrorContains(t, err, "string content")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "tool", Content: &openai.MessageContent{String: utils.ToPtr("x")}}, nil)
		require.ErrorContains(t, err, "tool call ID")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function"}, nil)
		require.ErrorContains(t, err, "string content")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function", Content: &openai.MessageContent{String: utils.ToPtr("x")}}, nil)
		require.ErrorContains(t, err, "function name")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "function", Name: utils.ToPtr("missing"), Content: &openai.MessageContent{String: utils.ToPtr("x")}}, map[string]string{})
		require.ErrorContains(t, err, "function name")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "audio"}}}}, nil)
		require.ErrorContains(t, err, "unsupported content part type")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "f", Arguments: "{bad"}}, map[string]string{"f": "id"})
		require.ErrorContains(t, err, "failed to parse function arguments")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "f", Arguments: `{}`}}, map[string]string{})
		require.ErrorContains(t, err, "function name")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "bad"}}}, nil)
		require.ErrorContains(t, err, "unsupported tool call type")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: nil}}}, nil)
		require.ErrorContains(t, err, "missing function definition")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: &openai.FunctionCall{Name: "f", Arguments: "{bad"}}}}, nil)
		require.ErrorContains(t, err, "failed to parse tool arguments")
		_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{Role: "user"}, nil)
		require.ErrorContains(t, err, "message must have content")
	})
}

func TestVClaudeCompletionResponseAndStreamingEdgeCases(t *testing.T) {
	ctx := context.Background()

	// Full GenerateChatCompletion success + error + nil response
	var fullMsg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "vmsg_full",
		"type": "message",
		"role": "assistant",
		"model": "claude-sonnet-5-5",
		"stop_reason": "tool_use",
		"content": [
			{"type": "thinking", "thinking": "deep thought"},
			{"type": "text", "text": "invoking tool"},
			{"type": "tool_use", "id": "tu_9", "name": "search", "input": {"q": "ogem"}}
		],
		"usage": {"input_tokens": 25, "output_tokens": 12, "cache_read_input_tokens": 10}
	}`), &fullMsg))

	var mode int
	ep := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			newFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
				mode++
				switch mode {
				case 1:
					return &fullMsg, nil
				case 2:
					return nil, errors.New("vertex api error")
				default:
					return nil, nil
				}
			},
		},
	}

	req := &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("search")}}},
	}

	resp, err := ep.GenerateChatCompletion(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "tool_calls", resp.Choices[0].FinishReason)
	assert.Equal(t, "invoking tool", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, "deep thought", *resp.Choices[0].Message.ReasoningContent)
	require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
	assert.Equal(t, "search", resp.Choices[0].Message.ToolCalls[0].Function.Name)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, int32(10), resp.Usage.PromptTokensDetails.CachedTokens)

	_, err = ep.GenerateChatCompletion(ctx, req)
	require.ErrorContains(t, err, "vertex api error")

	_, err = ep.GenerateChatCompletion(ctx, req)
	require.ErrorContains(t, err, "nil Claude response")

	// Finish reasons, clamp bounds, splitDateSuffix
	assert.Equal(t, "length", toOpenAiFinishReason(anthropic.StopReasonMaxTokens))
	assert.Equal(t, "length", toOpenAiFinishReason(anthropic.StopReasonModelContextWindowExceeded))
	assert.Equal(t, "tool_calls", toOpenAiFinishReason(anthropic.StopReasonToolUse))
	assert.Equal(t, "content_filter", toOpenAiFinishReason(anthropic.StopReasonRefusal))
	assert.Equal(t, "stop", toOpenAiFinishReason(anthropic.StopReasonEndTurn))
	assert.Equal(t, "stop", toOpenAiFinishReason(anthropic.StopReasonStopSequence))
	assert.Equal(t, "stop", toOpenAiFinishReason("other"))
	assert.Equal(t, int32(math.MaxInt32), clampInt64ToInt32(int64(math.MaxInt32)+10))
	assert.Equal(t, int32(math.MinInt32), clampInt64ToInt32(int64(math.MinInt32)-10))

	b, d := splitDateSuffix("tiny")
	assert.Equal(t, "tiny", b)
	assert.Empty(t, d)
	b, d = splitDateSuffix("claude-sonnet_20261015")
	assert.Equal(t, "claude-sonnet_20261015", b)
	assert.Empty(t, d)
	b, d = splitDateSuffix("claude-sonnet-2026abcd")
	assert.Equal(t, "claude-sonnet-2026abcd", b)
	assert.Empty(t, d)

	// Streaming: invalid params, nil stream, tool_use + orphan json delta + empty deltas + stream error
	epBadStream := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				return nil
			},
		},
	}
	respCh, errCh := epBadStream.GenerateChatCompletionStream(ctx, nil)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "request is required")

	respCh, errCh = epBadStream.GenerateChatCompletionStream(ctx, req)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "failed to initialize vClaude stream")

	sseTools := strings.Join([]string{
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_v1","name":"calc","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"n\":2}"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"extra\":true}"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"input_tokens":44,"cache_read_input_tokens":12,"output_tokens":8}}`,
		"",
	}, "\n") + "\n"

	epToolStream := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				httpResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sseTools)),
				}
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
			},
		},
	}
	respCh, errCh = epToolStream.GenerateChatCompletionStream(ctx, req)
	var toolNames []string
	var toolArgs strings.Builder
	var finishReason string
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Function != nil {
					if tc.Function.Name != "" {
						toolNames = append(toolNames, tc.Function.Name)
					}
					toolArgs.WriteString(tc.Function.Arguments)
				}
			}
			if ch.FinishReason != nil {
				finishReason = *ch.FinishReason
			}
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, []string{"calc"}, toolNames)
	assert.Contains(t, toolArgs.String(), `{"n":2}`)
	assert.Contains(t, toolArgs.String(), `{"extra":true}`)
	assert.Equal(t, "tool_calls", finishReason)

	// Stream error propagation
	epStreamErr := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](nil, errors.New("vclaude stream broken"))
			},
		},
	}
	respCh, errCh = epStreamErr.GenerateChatCompletionStream(ctx, req)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "vclaude stream broken")
}

func TestVClaudeHTTPTestWireRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "vmsg_wire",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5",
			"stop_reason": "end_turn",
			"content": [{"type": "text", "text": "vertex wire ok"}],
			"usage": {"input_tokens": 9, "output_tokens": 3}
		}`))
	}))
	defer srv.Close()

	sdkClient := anthropic.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(srv.Client()),
	)
	ep := &Endpoint{client: &sdkClient.Messages, region: "us-east5"}

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "vertex wire ok", *resp.Choices[0].Message.Content.String)
}

func TestVClaudeToolInputSchemaNotDoubleNested(t *testing.T) {
	t.Run("standard JSON schema maps properties, required, and extra fields at root", func(t *testing.T) {
		var params orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"properties": {
				"city": {"type": "string"}
			},
			"required": ["city"],
			"additionalProperties": false,
			"$defs": {
				"City": {"type": "string"}
			}
		}`), &params))

		tools, err := toClaudeToolParams([]openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:        "get_weather",
					Description: utils.ToPtr("Gets weather"),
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
		inputSchema := wire["input_schema"].(map[string]any)
		assert.Equal(t, "object", inputSchema["type"])
		assert.Equal(t, []any{"city"}, inputSchema["required"])
		assert.Equal(t, false, inputSchema["additionalProperties"])
		assert.Contains(t, inputSchema, "$defs")

		props := inputSchema["properties"].(map[string]any)
		assert.Contains(t, props, "city")
		assert.NotContains(t, props, "properties")
		assert.NotContains(t, props, "required")
	})

	t.Run("bare properties map wraps cleanly under properties", func(t *testing.T) {
		var bare orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{"city":{"type":"string"}}`), &bare))

		tools, err := toClaudeToolParams([]openai.Tool{
			{Type: "function", Function: openai.FunctionTool{Name: "bare", Parameters: &bare}},
		})
		require.NoError(t, err)

		raw, err := json.Marshal(tools[0])
		require.NoError(t, err)
		var wire map[string]any
		require.NoError(t, json.Unmarshal(raw, &wire))
		inputSchema := wire["input_schema"].(map[string]any)
		assert.Equal(t, "object", inputSchema["type"])
		assert.Contains(t, inputSchema["properties"].(map[string]any), "city")
	})
}

func TestVClaudePromptCacheUsageAccounting(t *testing.T) {
	t.Run("sync response sums uncached + cache_read + cache_creation", func(t *testing.T) {
		var msg anthropic.Message
		require.NoError(t, json.Unmarshal([]byte(`{
			"id": "vmsg_cache_heavy",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5",
			"stop_reason": "end_turn",
			"content": [{"type": "text", "text": "ok"}],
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
		assert.InDelta(t, 0.0112, cost.CalculateChatCostForProvider("vclaude", "claude-sonnet-5-5", resp.Usage), 1e-12)
	})

	t.Run("streaming response preserves cache_read and cache_creation", func(t *testing.T) {
		ssePayload := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"vmsg_cache_stream","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":10000,"cache_creation_input_tokens":2000}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"output_tokens":500}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")

		ep := &Endpoint{
			region: "us-east5",
			client: &mockVClaudeClient{
				streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
					httpResp := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(ssePayload)),
					}
					return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
				},
			},
		}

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

func TestVClaudeThinkingRespectsExplicitMaxTokens(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}
	baseMsg := []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("think")}}}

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

	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:               "claude-sonnet-5-5",
		MaxCompletionTokens: utils.ToPtr(int32(1000)),
		ReasoningEffort:     &effort,
		Messages:            baseMsg,
	})
	require.ErrorContains(t, err, "max_tokens must exceed minimum thinking budget (1024)")

	overBudget := int32(2048)
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:               "claude-sonnet-5-5",
		MaxCompletionTokens: utils.ToPtr(int32(2048)),
		Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &overBudget},
		Messages:            baseMsg,
	})
	require.ErrorContains(t, err, "must be less than max_tokens")
}

func TestVClaudeSharedImageRequestBudgetFailsClosed(t *testing.T) {
	ctx := context.Background()
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)

	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 2,
		MaxTotalBytes:       int64(len(samplePNGBytes) * 2),
	}))

	_, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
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
