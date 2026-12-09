package vclaude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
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

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestVClaudeAssistantWithContentAndToolCallsDoesNotDropToolCalls(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}

	// P0-1 regression test: assistant message with BOTH text Content AND ToolCalls
	// AND ThinkingBlocks must emit thinking, text, AND tool_use blocks in one turn!
	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-opus-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("check weather")}},
			{
				Role: "assistant",
				ThinkingBlocks: []openai.ThinkingBlock{
					{Type: "thinking", Thinking: "need to call tool", Signature: "sig_v1"},
					{Type: "redacted_thinking", Data: "redacted_v1"},
				},
				Content: &openai.MessageContent{String: utils.ToPtr("Let me check the weather for you.")},
				ToolCalls: []openai.ToolCall{
					{
						Id:       "toolu_weather_1",
						Type:     "function",
						Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`},
					},
					{
						Id:       "toolu_empty_args",
						Type:     "function",
						Function: &openai.FunctionCall{Name: "ping_sensor", Arguments: ""},
					},
				},
			},
			{
				Role:       "tool",
				ToolCallId: utils.ToPtr("toolu_weather_1"),
				Content:    &openai.MessageContent{String: utils.ToPtr(`{"temp":21}`)},
			},
			{
				Role:       "tool",
				ToolCallId: utils.ToPtr("toolu_empty_args"),
				IsError:    utils.ToPtr(true),
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: utils.ToPtr("sensor offline")},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)}},
						{Type: "document", Document: &openai.DocumentPart{Text: "error log"}},
					},
				},
			},
			{
				Role:    "user",
				Content: &openai.MessageContent{String: utils.ToPtr("Thanks!")},
			},
		},
	})
	require.NoError(t, err)
	// Consecutive tool + tool + user messages coalesce into 1 user turn!
	require.Len(t, params.Messages, 3)

	assistantTurn := params.Messages[1]
	require.Len(t, assistantTurn.Content, 5)
	require.NotNil(t, assistantTurn.Content[0].OfThinking)
	assert.Equal(t, "sig_v1", assistantTurn.Content[0].OfThinking.Signature)
	require.NotNil(t, assistantTurn.Content[1].OfRedactedThinking)
	assert.Equal(t, "redacted_v1", assistantTurn.Content[1].OfRedactedThinking.Data)
	require.NotNil(t, assistantTurn.Content[2].OfText)
	assert.Equal(t, "Let me check the weather for you.", assistantTurn.Content[2].OfText.Text)
	require.NotNil(t, assistantTurn.Content[3].OfToolUse)
	assert.Equal(t, "toolu_weather_1", assistantTurn.Content[3].OfToolUse.ID)
	require.NotNil(t, assistantTurn.Content[4].OfToolUse)
	assert.Equal(t, "toolu_empty_args", assistantTurn.Content[4].OfToolUse.ID)
	assert.Equal(t, map[string]any{}, assistantTurn.Content[4].OfToolUse.Input)

	// Coalesced user turn has both tool_result blocks BEFORE text block.
	userTurn := params.Messages[2]
	require.Len(t, userTurn.Content, 3)
	require.NotNil(t, userTurn.Content[0].OfToolResult)
	assert.Equal(t, "toolu_weather_1", userTurn.Content[0].OfToolResult.ToolUseID)
	require.NotNil(t, userTurn.Content[1].OfToolResult)
	assert.True(t, userTurn.Content[1].OfToolResult.IsError.Value)
	require.Len(t, userTurn.Content[1].OfToolResult.Content, 3)
	require.NotNil(t, userTurn.Content[2].OfText)
	assert.Equal(t, "Thanks!", userTurn.Content[2].OfText.Text)
}

func TestVClaudeAdaptiveThinkingOutputConfigSchemaDocsAndCaching(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-east5", client: &mockVClaudeClient{}}

	schema := orderedmap.New()
	schema.Set("type", "object")
	props := orderedmap.New()
	props.Set("ok", map[string]any{"type": "boolean"})
	schema.Set("properties", props)

	ttl1h := "1h"
	strictTrue := true
	temp := float32(0.5)
	topK := float32(25)
	parallelFalse := false
	citesTrue := true

	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:             "claude-opus-5-5",
		Temperature:       &temp,
		TopK:              &topK,
		ParallelToolCalls: &parallelFalse,
		User:              utils.ToPtr("vuser-1"),
		ServiceTier:       utils.ToPtr("auto"),
		CacheControl:      &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
		Thinking:          &openai.ThinkingConfig{Type: "adaptive", Display: "omitted"},
		ResponseFormat: &openai.ResponseFormat{
			Type: "json_schema",
			JsonSchema: &openai.JsonSchema{
				Name:   "status",
				Schema: schema,
			},
		},
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Effort:       "max",
			InferenceGeo: "us",
			Speed:        "standard",
		},
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{
							Type: "document",
							Document: &openai.DocumentPart{
								SourceType:       "url",
								URL:              "https://example.com/report.pdf",
								Title:            "Q4",
								Context:          "Finance",
								CitationsEnabled: &citesTrue,
							},
							CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
						},
					},
				},
			},
		},
		Tools: []openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:   "check",
					Strict: &strictTrue,
				},
				CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
			},
			{
				RawAnthropic: json.RawMessage(`{"type":"web_search_20250305","name":"web_search","max_uses":2}`),
			},
		},
	})
	require.NoError(t, err)

	require.NotNil(t, params.Thinking.OfAdaptive)
	assert.Equal(t, anthropic.ThinkingConfigAdaptiveDisplayOmitted, params.Thinking.OfAdaptive.Display)
	assert.False(t, params.Temperature.Valid())
	assert.False(t, params.TopK.Valid())
	assert.Equal(t, anthropic.OutputConfigEffortMax, params.OutputConfig.Effort)
	assert.Equal(t, "object", params.OutputConfig.Format.Schema["type"])
	assert.Equal(t, "vuser-1", params.Metadata.UserID.Value)
	assert.Equal(t, anthropic.MessageNewParamsServiceTierAuto, params.ServiceTier)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, params.CacheControl.TTL)
	require.Len(t, params.Tools, 2)
	require.NotNil(t, params.Tools[0].OfTool)
	assert.False(t, params.Tools[0].OfTool.Description.Valid())
	assert.True(t, params.Tools[0].OfTool.Strict.Value)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, params.Tools[0].OfTool.CacheControl.TTL)
	require.NotNil(t, params.Tools[1].OfWebSearchTool20250305)
	require.NotNil(t, params.ToolChoice.OfAuto)
	assert.True(t, params.ToolChoice.OfAuto.DisableParallelToolUse.Value)

	// Text response_format allowed; json_schema missing schema errors; TopK applied without thinking.
	params2, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		TopK:           &topK,
		Temperature:    &temp,
		ServiceTier:    utils.ToPtr("standard_only"),
		ResponseFormat: &openai.ResponseFormat{Type: "text"},
		Functions:      []openai.LegacyFunction{{Name: "fn_no_desc"}},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(25), params2.TopK.Value)
	assert.True(t, params2.Temperature.Valid())
	assert.Equal(t, anthropic.MessageNewParamsServiceTierStandardOnly, params2.ServiceTier)
	require.Len(t, params2.Tools, 1)
	assert.False(t, params2.Tools[0].OfTool.Description.Valid())

	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		ResponseFormat: &openai.ResponseFormat{Type: "json_schema"},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "missing json_schema")

	// Inline data URL validation without imageDownloader.
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:text/plain;base64,aGk="}, nil)
	require.ErrorContains(t, err, "invalid image format")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:image/png;base64,!!!bad!!!"}, nil)
	require.Error(t, err)
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:no-comma"}, nil)
	require.Error(t, err)
	rawImg, err := decodeInlineDataImage(ctx, "data:image/png,raw-bytes")
	require.NoError(t, err)
	assert.Equal(t, []byte("raw-bytes"), rawImg.Data)
	_, err = decodeInlineDataImage(ctx, "data:image/png;base64,"+strings.Repeat("A", int(image.DefaultMaxImageBytes*2)))
	require.ErrorIs(t, err, image.ErrImageTooLarge)

	b := image.NewBudget(1, 1024)
	require.NoError(t, b.Consume(100))
	tightCtx := image.WithBudget(ctx, b)
	_, err = ep.processImageURL(tightCtx, &openai.ImageURL{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)}, nil)
	require.ErrorIs(t, err, image.ErrImageBudgetExceeded)

	// All document sources & error cases.
	docB64, err := toAnthropicDocumentBlock(&openai.DocumentPart{Data: "JVBERi0="}, nil)
	require.NoError(t, err)
	require.NotNil(t, docB64.Source.OfBase64)
	docFile, err := toAnthropicDocumentBlock(&openai.DocumentPart{FileID: "file_1"}, nil)
	require.NoError(t, err)
	require.NotNil(t, docFile.Source.OfFile)
	docText, err := toAnthropicDocumentBlock(&openai.DocumentPart{Text: "hello"}, nil)
	require.NoError(t, err)
	require.NotNil(t, docText.Source.OfText)
	_, err = toAnthropicDocumentBlock(nil, nil)
	require.Error(t, err)
	_, err = toAnthropicDocumentBlock(&openai.DocumentPart{SourceType: "base64"}, nil)
	require.Error(t, err)
	_, err = toAnthropicDocumentBlock(&openai.DocumentPart{SourceType: "url"}, nil)
	require.Error(t, err)
	_, err = toAnthropicDocumentBlock(&openai.DocumentPart{SourceType: "text"}, nil)
	require.Error(t, err)
	_, err = toAnthropicDocumentBlock(&openai.DocumentPart{SourceType: "file"}, nil)
	require.Error(t, err)
	_, err = toAnthropicDocumentBlock(&openai.DocumentPart{SourceType: "unknown"}, nil)
	require.Error(t, err)

	// Consecutive assistant coalescing places thinking ahead of text.
	pCoal, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-opus-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
			{Role: "assistant", Content: &openai.MessageContent{String: utils.ToPtr("part1")}},
			{Role: "assistant", ThinkingBlocks: []openai.ThinkingBlock{{Type: "thinking", Thinking: "t", Signature: "s"}}},
		},
	})
	require.NoError(t, err)
	require.Len(t, pCoal.Messages, 2)
	require.NotNil(t, pCoal.Messages[1].Content[0].OfThinking)
	require.NotNil(t, pCoal.Messages[1].Content[1].OfText)

	// Parallel tool choice variants, cache TTL 5m, buildOpenAIUsage, wrapAnthropicError, RawAnthropic error.
	ttl5m := "5m"
	cc5m, ok := toAnthropicCacheControl(&openai.CacheControl{Type: "ephemeral", TTL: &ttl5m})
	require.True(t, ok)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL5m, cc5m.TTL)

	pAny := &anthropic.MessageNewParams{ToolChoice: anthropic.ToolChoiceUnionParam{OfAny: &anthropic.ToolChoiceAnyParam{}}}
	applyParallelToolCalls(pAny, utils.ToPtr(false))
	assert.True(t, pAny.ToolChoice.OfAny.DisableParallelToolUse.Value)
	pTool := &anthropic.MessageNewParams{ToolChoice: anthropic.ToolChoiceUnionParam{OfTool: &anthropic.ToolChoiceToolParam{Name: "f"}}}
	applyParallelToolCalls(pTool, utils.ToPtr(false))
	assert.True(t, pTool.ToolChoice.OfTool.DisableParallelToolUse.Value)
	pNone := &anthropic.MessageNewParams{ToolChoice: anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}}
	applyParallelToolCalls(pNone, utils.ToPtr(false))
	assert.NotNil(t, pNone.ToolChoice.OfNone)

	// applyEnabledThinking bounds + model max output helpers.
	smallBudget := int32(512)
	require.Error(t, applyEnabledThinking(&anthropic.MessageNewParams{MaxTokens: 4096}, &smallBudget, "claude-opus-5-5", true))
	hugeBudget := int32(200000)
	require.Error(t, applyEnabledThinking(&anthropic.MessageNewParams{MaxTokens: 8192}, &hugeBudget, "claude-opus-5-5", false))
	okBudget := int32(10000)
	pGrow := &anthropic.MessageNewParams{MaxTokens: 4096}
	require.NoError(t, applyEnabledThinking(pGrow, &okBudget, "claude-opus-5-5", false))
	assert.Equal(t, int64(14096), pGrow.MaxTokens)
	assert.Equal(t, int64(4096), maxOutputTokensForModel("claude-3-opus"))
	assert.Equal(t, int64(8192), maxOutputTokensForModel("claude-3-5-sonnet"))
	assert.Equal(t, int64(128000), maxOutputTokensForModel("claude-opus-5-5"))

	u := buildOpenAIUsage(-1, -2, -3, 0, 10, 20)
	assert.Equal(t, int32(30), u.PromptTokens)
	assert.Equal(t, int32(30), u.PromptTokensDetails.CacheCreationTokens)

	assert.Nil(t, wrapAnthropicError(nil))
	existing := &provider.HTTPStatusError{StatusCode: 400, Message: "x"}
	assert.Equal(t, existing, wrapAnthropicError(existing))
	rawErr := &anthropic.Error{StatusCode: 503}
	_ = rawErr.UnmarshalJSON([]byte("vertex unavailable"))
	var se *provider.HTTPStatusError
	require.ErrorAs(t, wrapAnthropicError(rawErr), &se)
	assert.Equal(t, 503, se.StatusCode)

	_, err = toClaudeToolParams([]openai.Tool{{RawAnthropic: json.RawMessage(`{bad`)}})
	require.Error(t, err)
	_, err = ep.toClaudeMessageBlocks(ctx, openai.Message{
		Role:       "tool",
		ToolCallId: utils.ToPtr("tc1"),
		Content:    &openai.MessageContent{Parts: []openai.Part{{Type: "audio"}}},
	}, nil)
	require.ErrorContains(t, err, "unsupported tool_result content part type")
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		AnthropicExtra: &openai.AnthropicRequestExtras{OutputConfig: json.RawMessage(`{bad`)},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "invalid output_config")
}

func TestVClaudeBetaFilteringErrorWrappingResponseAndStreamHardening(t *testing.T) {
	// Vertex-safe beta filter drops Anthropic-only betas and preserves Vertex-safe betas.
	filtered := filterVertexSafeBetas("prompt-caching-2024-07-31, files-api-2025-04-14, mcp-client-2025-04-04, extended-cache-ttl-2025-04-11, message-batches-2024-09-24, skills-2025-10-02")
	assert.Equal(t, "prompt-caching-2024-07-31,extended-cache-ttl-2025-04-11", filtered)
	assert.Equal(t, "", filterVertexSafeBetas("files-api-2025-04-14"))

	// Wire test: headers + *anthropic.Error -> *provider.HTTPStatusError mapping.
	var (
		gotBeta    string
		gotVersion string
		errStatus  int
		errBody    string
		retryHdr   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta = r.Header.Get("anthropic-beta")
		gotVersion = r.Header.Get("anthropic-version")
		if errStatus != 0 {
			if retryHdr != "" {
				w.Header().Set("Retry-After", retryHdr)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(errStatus)
			_, _ = w.Write([]byte(errBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "vmsg_real_42",
			"type": "message",
			"role": "assistant",
			"model": "claude-opus-5-5",
			"stop_reason": "model_context_window_exceeded",
			"stop_sequence": "STOP_SEQ",
			"content": [
				{"type": "thinking", "thinking": "plan", "signature": "vsig_1"},
				{"type": "redacted_thinking", "data": "vred_1"},
				{"type": "text", "text": "result"}
			],
			"usage": {
				"input_tokens": 50,
				"output_tokens": 20,
				"cache_read_input_tokens": 10,
				"cache_creation_input_tokens": 90,
				"cache_creation": {
					"ephemeral_5m_input_tokens": 30,
					"ephemeral_1h_input_tokens": 60
				}
			}
		}`))
	}))
	defer srv.Close()

	httpClient := provider.NewHTTPClient()
	streamHTTP := provider.NewStreamHTTPClient()
	sdkClient := anthropic.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(0),
	)
	ep := &Endpoint{
		client:       &sdkClient.Messages,
		streamClient: &sdkClient.Messages,
		httpClient:   httpClient,
		streamHTTP:   streamHTTP,
		region:       "us-east5",
	}
	defer func() { _ = ep.Shutdown() }()

	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:            "claude-opus-5-5",
		AnthropicBeta:    "interleaved-thinking-2025-05-14,files-api-2025-04-14",
		AnthropicVersion: "vertex-2023-10-16",
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Container:         json.RawMessage(`"c1"`),
			ContextManagement: json.RawMessage(`{"edits":[]}`),
			RawExtra:          map[string]json.RawMessage{"extra_k": json.RawMessage(`1`)},
		},
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "interleaved-thinking-2025-05-14", gotBeta)
	assert.Equal(t, "vertex-2023-10-16", gotVersion)
	assert.Equal(t, "vmsg_real_42", resp.Id)
	assert.Equal(t, "length", resp.Choices[0].FinishReason)
	assert.Equal(t, "model_context_window_exceeded", resp.Choices[0].RawStopReason)
	require.NotNil(t, resp.Choices[0].StopSequence)
	assert.Equal(t, "STOP_SEQ", *resp.Choices[0].StopSequence)
	require.Len(t, resp.Choices[0].Message.ThinkingBlocks, 2)
	assert.Equal(t, "vsig_1", resp.Choices[0].Message.ThinkingBlocks[0].Signature)
	assert.Equal(t, "vred_1", resp.Choices[0].Message.ThinkingBlocks[1].Data)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, int32(30), resp.Usage.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(60), resp.Usage.PromptTokensDetails.CacheCreation1hTokens)

	// 429 with Retry-After wrapped as *provider.HTTPStatusError.
	errStatus = http.StatusTooManyRequests
	retryHdr = "30"
	errBody = `{"type":"error","error":{"type":"rate_limit_error","message":"vertex quota"}}`
	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.True(t, statusErr.IsRateLimit())
	assert.Equal(t, 30*time.Second, statusErr.RetryAfter)

	// 400 client error on Ping wrapped as *provider.HTTPStatusError.
	errStatus = http.StatusBadRequest
	retryHdr = ""
	errBody = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid"}}`
	_, err = ep.Ping(context.Background())
	require.ErrorAs(t, err, &statusErr)
	assert.True(t, statusErr.IsClientError())

	// Stream signature_delta, redacted_thinking, stop_sequence, and premature EOF.
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"vmsg_s_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","usage":{"input_tokens":40,"output_tokens":0,"cache_creation_input_tokens":75,"cache_creation":{"ephemeral_5m_input_tokens":25,"ephemeral_1h_input_tokens":50}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"v_redacted"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"v_sig"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"stop_sequence","stop_sequence":"END"},"usage":{"output_tokens":7}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	epMock := &Endpoint{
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
	respCh, errCh := epMock.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var chunks []*openai.ChatCompletionStreamResponse
	for c := range respCh {
		chunks = append(chunks, c)
	}
	require.NoError(t, <-errCh)
	require.NotNil(t, chunks[0].Usage)
	assert.Equal(t, int32(25), chunks[0].Usage.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(50), chunks[0].Usage.PromptTokensDetails.CacheCreation1hTokens)

	var gotSig, gotRedacted, gotRawStop, gotStopSeq string
	for _, c := range chunks {
		for _, ch := range c.Choices {
			if ch.Delta.ThoughtSignature != nil {
				gotSig = *ch.Delta.ThoughtSignature
			}
			if ch.Delta.RedactedThinkingData != nil {
				gotRedacted = *ch.Delta.RedactedThinkingData
			}
			if ch.RawStopReason != "" {
				gotRawStop = ch.RawStopReason
			}
			if ch.StopSequence != nil {
				gotStopSeq = *ch.StopSequence
			}
		}
	}
	assert.Equal(t, "v_sig", gotSig)
	assert.Equal(t, "v_redacted", gotRedacted)
	assert.Equal(t, "stop_sequence", gotRawStop)
	assert.Equal(t, "END", gotStopSeq)

	// Premature EOF returns ErrStreamTruncated.
	epTrunc := &Endpoint{
		region: "us-east5",
		client: &mockVClaudeClient{
			streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
				httpResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"v_cut\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")),
				}
				return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
			},
		},
	}
	respCh, errCh = epTrunc.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorIs(t, <-errCh, provider.ErrStreamTruncated)
}
