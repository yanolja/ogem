package claude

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

func TestClaudeThinkingRoundTripAdaptiveAndOutputConfig(t *testing.T) {
	ctx := context.Background()
	ep := newMockEndpoint(&mockAnthropicClient{})

	schema := orderedmap.New()
	schema.Set("type", "object")
	props := orderedmap.New()
	props.Set("answer", map[string]any{"type": "string"})
	schema.Set("properties", props)

	ttl1h := "1h"
	strictTrue := true
	temp := float32(0.3)
	topK := float32(40)
	parallelFalse := false
	isErr := true
	citesTrue := true

	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:             "claude-opus-5-5",
		Temperature:       &temp,
		TopK:              &topK,
		ParallelToolCalls: &parallelFalse,
		User:              utils.ToPtr("user-123"),
		ServiceTier:       utils.ToPtr("standard_only"),
		CacheControl:      &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
		Thinking:          &openai.ThinkingConfig{Type: "adaptive", Display: "summarized"},
		ResponseFormat: &openai.ResponseFormat{
			Type: "json_schema",
			JsonSchema: &openai.JsonSchema{
				Name:   "reply",
				Schema: schema,
			},
		},
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Effort:       "xhigh",
			InferenceGeo: "us",
			Speed:        "fast",
		},
		Messages: []openai.Message{
			{
				Role:         "system",
				CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
				Content:      &openai.MessageContent{String: utils.ToPtr("Be precise")},
			},
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: utils.ToPtr("Analyze this doc")},
						{
							Type: "document",
							Document: &openai.DocumentPart{
								SourceType:       "base64",
								MediaType:        "application/pdf",
								Data:             "JVBERi0=",
								Title:            "Spec",
								Context:          "Internal",
								CitationsEnabled: &citesTrue,
							},
							CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
						},
					},
				},
			},
			{
				Role: "assistant",
				ThinkingBlocks: []openai.ThinkingBlock{
					{Type: "thinking", Thinking: "step 1", Signature: "sig_abc"},
					{Type: "redacted_thinking", Data: "enc_xyz"},
				},
				Content: &openai.MessageContent{String: utils.ToPtr("")},
				ToolCalls: []openai.ToolCall{
					{Id: "toolu_1", Type: "function", Function: &openai.FunctionCall{Name: "lookup", Arguments: ""}},
				},
			},
			{
				Role:         "tool",
				ToolCallId:   utils.ToPtr("toolu_1"),
				IsError:      &isErr,
				CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: utils.ToPtr("err detail")},
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)}},
						{Type: "document", Document: &openai.DocumentPart{Text: "plain doc"}},
					},
				},
			},
			{
				Role:    "user",
				Content: &openai.MessageContent{String: utils.ToPtr("Continue")},
			},
		},
		Tools: []openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:   "lookup",
					Strict: &strictTrue,
				},
				CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: &ttl1h},
			},
			{
				RawAnthropic: json.RawMessage(`{"type":"web_search_20250305","name":"web_search","max_uses":3}`),
			},
		},
	})
	require.NoError(t, err)

	// Adaptive thinking + omitted Temperature/TopK.
	require.NotNil(t, params.Thinking.OfAdaptive)
	assert.Equal(t, anthropic.ThinkingConfigAdaptiveDisplaySummarized, params.Thinking.OfAdaptive.Display)
	assert.False(t, params.Temperature.Valid(), "temperature must be omitted when thinking is active")
	assert.False(t, params.TopK.Valid(), "top_k must be omitted when thinking is active")

	// OutputConfig effort + format + extras.
	assert.Equal(t, anthropic.OutputConfigEffortXhigh, params.OutputConfig.Effort)
	assert.Equal(t, "object", params.OutputConfig.Format.Schema["type"])
	assert.Equal(t, "us", params.InferenceGeo.Value)
	assert.Equal(t, anthropic.MessageNewParamsSpeedFast, params.Speed)
	assert.Equal(t, "user-123", params.Metadata.UserID.Value)
	assert.Equal(t, anthropic.MessageNewParamsServiceTierStandardOnly, params.ServiceTier)

	// Top-level & 1h TTL cache control.
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, params.CacheControl.TTL)

	// Tools: no synthesized "Tool " description, strict=true, cache_control=1h, RawAnthropic server tool.
	require.Len(t, params.Tools, 2)
	require.NotNil(t, params.Tools[0].OfTool)
	assert.False(t, params.Tools[0].OfTool.Description.Valid(), "omitted description must not be synthesized")
	assert.True(t, params.Tools[0].OfTool.Strict.Value)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, params.Tools[0].OfTool.CacheControl.TTL)
	require.NotNil(t, params.Tools[1].OfWebSearchTool20250305)
	assert.Equal(t, int64(3), params.Tools[1].OfWebSearchTool20250305.MaxUses.Value)

	// ParallelToolCalls=false -> DisableParallelToolUse=true on auto tool choice.
	require.NotNil(t, params.ToolChoice.OfAuto)
	assert.True(t, params.ToolChoice.OfAuto.DisableParallelToolUse.Value)

	// Messages: 3 coalesced turns (user, assistant, merged tool_result+user).
	require.Len(t, params.Messages, 3)

	// Turn 0: user text + document block.
	require.Len(t, params.Messages[0].Content, 2)
	require.NotNil(t, params.Messages[0].Content[1].OfDocument)
	assert.Equal(t, "Spec", params.Messages[0].Content[1].OfDocument.Title.Value)
	assert.Equal(t, "Internal", params.Messages[0].Content[1].OfDocument.Context.Value)
	assert.True(t, params.Messages[0].Content[1].OfDocument.Citations.Enabled.Value)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, params.Messages[0].Content[1].OfDocument.CacheControl.TTL)

	// Turn 1: thinking + redacted_thinking FIRST, empty string skipped, tool_use with {} map.
	require.Len(t, params.Messages[1].Content, 3)
	require.NotNil(t, params.Messages[1].Content[0].OfThinking)
	assert.Equal(t, "sig_abc", params.Messages[1].Content[0].OfThinking.Signature)
	assert.Equal(t, "step 1", params.Messages[1].Content[0].OfThinking.Thinking)
	require.NotNil(t, params.Messages[1].Content[1].OfRedactedThinking)
	assert.Equal(t, "enc_xyz", params.Messages[1].Content[1].OfRedactedThinking.Data)
	require.NotNil(t, params.Messages[1].Content[2].OfToolUse)
	assert.Equal(t, map[string]any{}, params.Messages[1].Content[2].OfToolUse.Input)

	// Turn 2: coalesced user turn with rich tool_result FIRST, then text "Continue".
	require.Len(t, params.Messages[2].Content, 2)
	require.NotNil(t, params.Messages[2].Content[0].OfToolResult)
	tr := params.Messages[2].Content[0].OfToolResult
	assert.Equal(t, "toolu_1", tr.ToolUseID)
	assert.True(t, tr.IsError.Value)
	assert.Equal(t, anthropic.CacheControlEphemeralTTLTTL1h, tr.CacheControl.TTL)
	require.Len(t, tr.Content, 3)
	require.NotNil(t, tr.Content[0].OfText)
	require.NotNil(t, tr.Content[1].OfImage)
	require.NotNil(t, tr.Content[2].OfDocument)
	require.NotNil(t, params.Messages[2].Content[1].OfText)
	assert.Equal(t, "Continue", params.Messages[2].Content[1].OfText.Text)
}

func TestClaudeCoalescingOrderDocumentSourcesAndValidation(t *testing.T) {
	ctx := context.Background()
	ep := newMockEndpoint(&mockAnthropicClient{})

	// TopK forwarded when thinking is NOT active, ServiceTier=auto, ReasoningEffort->OutputConfig.Effort.
	topK := float32(32)
	temp := float32(0.7)
	params, err := ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:       "claude-sonnet-5-5",
		Temperature: &temp,
		TopK:        &topK,
		ServiceTier: utils.ToPtr("auto"),
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("text before tool result")}},
			{Role: "tool", ToolCallId: utils.ToPtr("tc_1"), Content: &openai.MessageContent{String: utils.ToPtr("result")}},
			{Role: "assistant", Content: &openai.MessageContent{String: utils.ToPtr("answer part")}},
			{Role: "assistant", ThinkingBlocks: []openai.ThinkingBlock{{Type: "thinking", Thinking: "late thought", Signature: "s"}}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(32), params.TopK.Value)
	assert.InDelta(t, 0.7, params.Temperature.Value, 1e-6)
	assert.Equal(t, anthropic.MessageNewParamsServiceTierAuto, params.ServiceTier)
	require.Len(t, params.Messages, 2)
	// Merged user turn places tool_result ahead of text.
	require.NotNil(t, params.Messages[0].Content[0].OfToolResult)
	require.NotNil(t, params.Messages[0].Content[1].OfText)
	// Merged assistant turn places thinking ahead of text.
	require.NotNil(t, params.Messages[1].Content[0].OfThinking)
	require.NotNil(t, params.Messages[1].Content[1].OfText)

	// All document source types: url, text, file, base64, and errors.
	docURL, err := toAnthropicDocumentBlock(&openai.DocumentPart{URL: "https://example.com/a.pdf"}, nil)
	require.NoError(t, err)
	require.NotNil(t, docURL.Source.OfURL)

	docFile, err := toAnthropicDocumentBlock(&openai.DocumentPart{FileID: "file_123"}, nil)
	require.NoError(t, err)
	require.NotNil(t, docFile.Source.OfFile)

	docText, err := toAnthropicDocumentBlock(&openai.DocumentPart{Text: "hello doc"}, nil)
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

	// Missing json_schema error & invalid output_config JSON.
	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		ResponseFormat: &openai.ResponseFormat{Type: "json_schema"},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "missing json_schema")

	_, err = ep.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		AnthropicExtra: &openai.AnthropicRequestExtras{OutputConfig: json.RawMessage(`{bad`)},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "invalid output_config")

	// Inline data URL validation without imageDownloader.
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:text/plain;base64,aGk="}, nil)
	require.ErrorContains(t, err, "invalid image format")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:image/png;base64,!!!not-base64!!!"}, nil)
	require.Error(t, err)
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:no-comma"}, nil)
	require.Error(t, err)
	// Budget enforcement on inline data URL without downloader.
	b := image.NewBudget(1, 1024)
	require.NoError(t, b.Consume(100))
	tightBudgetCtx := image.WithBudget(ctx, b)
	_, err = ep.processImageURL(tightBudgetCtx, &openai.ImageURL{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)}, nil)
	require.ErrorIs(t, err, image.ErrImageBudgetExceeded)

	// Non-base64 inline data image & oversized image rejection.
	rawImg, err := decodeInlineDataImage(ctx, "data:image/png,raw-bytes")
	require.NoError(t, err)
	assert.Equal(t, []byte("raw-bytes"), rawImg.Data)
	_, err = decodeInlineDataImage(ctx, "data:image/png;base64,"+strings.Repeat("A", int(image.DefaultMaxImageBytes*2)))
	require.ErrorIs(t, err, image.ErrImageTooLarge)

	// Parallel tool choice variants (OfAny, OfTool, OfNone) and cache TTL 5m.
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

	// buildOpenAIUsage negative clamping + 5m/1h sum fallback.
	u := buildOpenAIUsage(-1, -2, -3, 0, 10, 20)
	assert.Equal(t, int32(30), u.PromptTokens)
	require.NotNil(t, u.PromptTokensDetails)
	assert.Equal(t, int32(30), u.PromptTokensDetails.CacheCreationTokens)
	assert.Equal(t, int32(10), u.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(20), u.PromptTokensDetails.CacheCreation1hTokens)

	// wrapAnthropicError edge cases: nil, already HTTPStatusError, plain error, raw non-JSON error.
	assert.Nil(t, wrapAnthropicError(nil))
	existing := &provider.HTTPStatusError{StatusCode: 400, Message: "x"}
	assert.Equal(t, existing, wrapAnthropicError(existing))
	rawErr := &anthropic.Error{StatusCode: 503}
	_ = rawErr.UnmarshalJSON([]byte("plain upstream outage"))
	wrapped := wrapAnthropicError(rawErr)
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, wrapped, &statusErr)
	assert.Equal(t, 503, statusErr.StatusCode)
	assert.Equal(t, "plain upstream outage", statusErr.Message)

	// effectiveBaseURL & effectiveHTTPClient defaults.
	bare := &Endpoint{}
	assert.Equal(t, defaultAnthropicBaseURL, bare.effectiveBaseURL())
	assert.NotNil(t, bare.effectiveHTTPClient(false))
	assert.NotNil(t, bare.effectiveHTTPClient(true))
	bare.httpClient = provider.NewHTTPClient()
	assert.Equal(t, bare.httpClient, bare.effectiveHTTPClient(true))

	// Invalid raw anthropic tool & invalid list query.
	_, err = toClaudeToolParams([]openai.Tool{{RawAnthropic: json.RawMessage(`{bad`)}})
	require.Error(t, err)
	_, err = bare.ListMessageBatches(ctx, "%zz", "")
	require.Error(t, err)
}

func TestClaudeResponseThinkingCacheTTLStopReasonAndStreamHardening(t *testing.T) {
	// 1. Sync response preserves real ID, ThinkingBlocks (signature + redacted_thinking),
	// 5m/1h cache breakdown, RawStopReason, and StopSequence.
	var msg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "msg_real_123",
		"type": "message",
		"role": "assistant",
		"model": "claude-opus-5-5",
		"stop_reason": "stop_sequence",
		"stop_sequence": "END_MARKER",
		"content": [
			{"type": "thinking", "thinking": "deep reasoning", "signature": "sig_999"},
			{"type": "redacted_thinking", "data": "opaque_blob"},
			{"type": "text", "text": "Final answer"}
		],
		"usage": {
			"input_tokens": 100,
			"output_tokens": 40,
			"cache_read_input_tokens": 50,
			"cache_creation_input_tokens": 300,
			"cache_creation": {
				"ephemeral_5m_input_tokens": 100,
				"ephemeral_1h_input_tokens": 200
			}
		}
	}`), &msg))

	ep := newMockEndpoint(&mockAnthropicClient{
		resultFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
			return &msg, nil
		},
	})
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "msg_real_123", resp.Id)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "stop", resp.Choices[0].FinishReason)
	assert.Equal(t, "stop_sequence", resp.Choices[0].RawStopReason)
	require.NotNil(t, resp.Choices[0].StopSequence)
	assert.Equal(t, "END_MARKER", *resp.Choices[0].StopSequence)
	require.NotNil(t, resp.Choices[0].Message.ReasoningContent)
	assert.Equal(t, "deep reasoning", *resp.Choices[0].Message.ReasoningContent)
	require.Len(t, resp.Choices[0].Message.ThinkingBlocks, 2)
	assert.Equal(t, "sig_999", resp.Choices[0].Message.ThinkingBlocks[0].Signature)
	assert.Equal(t, "redacted_thinking", resp.Choices[0].Message.ThinkingBlocks[1].Type)
	assert.Equal(t, "opaque_blob", resp.Choices[0].Message.ThinkingBlocks[1].Data)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, int32(50), resp.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, int32(300), resp.Usage.PromptTokensDetails.CacheCreationTokens)
	assert.Equal(t, int32(100), resp.Usage.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(200), resp.Usage.PromptTokensDetails.CacheCreation1hTokens)

	// 2. Streaming: initial Usage on first chunk, SignatureDelta, redacted_thinking start,
	// RawStopReason + StopSequence, and 5m/1h cache breakdown.
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_s_99","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","usage":{"input_tokens":80,"output_tokens":0,"cache_read_input_tokens":20,"cache_creation_input_tokens":150,"cache_creation":{"ephemeral_5m_input_tokens":50,"ephemeral_1h_input_tokens":100}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"redacted_chunk_1"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"ponder"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig_stream_1"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"hi"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"pause_turn","stop_sequence":"PAUSE"},"usage":{"output_tokens":12}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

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
	respCh, errCh := epStream.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var chunks []*openai.ChatCompletionStreamResponse
	for c := range respCh {
		chunks = append(chunks, c)
	}
	require.NoError(t, <-errCh)
	require.GreaterOrEqual(t, len(chunks), 5)

	// First chunk has real ID and initial usage with 5m/1h breakdown.
	assert.Equal(t, "msg_s_99", chunks[0].Id)
	require.NotNil(t, chunks[0].Usage)
	assert.Equal(t, int32(250), chunks[0].Usage.PromptTokens)
	require.NotNil(t, chunks[0].Usage.PromptTokensDetails)
	assert.Equal(t, int32(50), chunks[0].Usage.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(100), chunks[0].Usage.PromptTokensDetails.CacheCreation1hTokens)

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
	assert.Equal(t, "sig_stream_1", gotSig)
	assert.Equal(t, "redacted_chunk_1", gotRedacted)
	assert.Equal(t, "pause_turn", gotRawStop)
	assert.Equal(t, "PAUSE", gotStopSeq)

	// 3. Premature EOF detection -> provider.ErrStreamTruncated.
	truncPayload := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cut\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n"
	epTrunc := newMockEndpoint(&mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			httpResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(truncPayload)),
			}
			return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
		},
	})
	respCh, errCh = epTrunc.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorIs(t, <-errCh, provider.ErrStreamTruncated)
}

func TestClaudeErrorWrappingHeadersTokenCounterAndBatches(t *testing.T) {
	var (
		capturedBeta    string
		capturedVersion string
		capturedExtra   map[string]any
		errStatus       int
		errBody         string
		retryAfterHdr   string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBeta = r.Header.Get("anthropic-beta")
		capturedVersion = r.Header.Get("anthropic-version")

		if errStatus != 0 {
			if retryAfterHdr != "" {
				w.Header().Set("Retry-After", retryAfterHdr)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(errStatus)
			_, _ = w.Write([]byte(errBody))
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedExtra)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_wire_ok","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":2}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/count_tokens":
			assert.Equal(t, "test-claude-key", r.Header.Get("x-api-key"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":421}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/batches":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","processing_status":"in_progress"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/batches/msgbatch_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","processing_status":"ended"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/batches":
			assert.Equal(t, "limit=10", r.URL.RawQuery)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"msgbatch_1"}],"has_more":false}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/batches/msgbatch_1/cancel":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","processing_status":"canceling"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/messages/batches/msgbatch_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","type":"message_batch_deleted"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/batches/msgbatch_1/results":
			w.Header().Set("Content-Type", "application/x-jsonl")
			_, _ = w.Write([]byte("{\"custom_id\":\"r1\",\"result\":{\"type\":\"succeeded\"}}\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	httpClient := provider.NewHTTPClient()
	streamHTTP := provider.NewStreamHTTPClient()
	const testKey = "test-claude-key"
	sdkClient := anthropic.NewClient(
		option.WithAPIKey(testKey),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(0),
	)
	ep := &Endpoint{
		client:       &sdkClient.Messages,
		streamClient: &sdkClient.Messages,
		apiKey:       testKey,
		baseURL:      srv.URL,
		httpClient:   httpClient,
		streamHTTP:   streamHTTP,
	}
	defer func() { _ = ep.Shutdown() }()

	// 1. Headers & AnthropicExtra JSON fields forwarded over real SDK wire call.
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:            "claude-sonnet-5-5",
		AnthropicBeta:    "prompt-caching-2024-07-31,extended-cache-ttl-2025-04-11",
		AnthropicVersion: "2023-06-01",
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Container:         json.RawMessage(`"cntr_1"`),
			ContextManagement: json.RawMessage(`{"edits":[]}`),
			MCPServers:        json.RawMessage(`[{"type":"url","url":"https://mcp.example.com","name":"m"}]`),
			RawExtra:          map[string]json.RawMessage{"custom_flag": json.RawMessage(`true`)},
		},
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "msg_wire_ok", resp.Id)
	assert.Equal(t, "prompt-caching-2024-07-31,extended-cache-ttl-2025-04-11", capturedBeta)
	assert.Equal(t, "2023-06-01", capturedVersion)
	assert.Equal(t, "cntr_1", capturedExtra["container"])
	assert.Equal(t, true, capturedExtra["custom_flag"])

	// 2. Wrap *anthropic.Error as *provider.HTTPStatusError for 400 and 429+Retry-After and 529.
	errStatus = http.StatusBadRequest
	errBody = `{"type":"error","error":{"type":"invalid_request_error","message":"bad prompt"}}`
	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
	assert.Equal(t, "invalid_request_error", statusErr.Type)
	assert.Equal(t, "bad prompt", statusErr.Message)
	assert.True(t, statusErr.IsClientError())

	errStatus = http.StatusTooManyRequests
	retryAfterHdr = "15"
	errBody = `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	_, err = ep.Ping(context.Background())
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.True(t, statusErr.IsRateLimit())
	assert.Equal(t, 15*time.Second, statusErr.RetryAfter)

	errStatus = 529
	retryAfterHdr = ""
	errBody = `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`
	ch, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range ch {
	}
	require.ErrorAs(t, <-errCh, &statusErr)
	assert.Equal(t, 529, statusErr.StatusCode)
	assert.True(t, statusErr.IsRateLimit())

	errStatus = 0
	retryAfterHdr = ""

	// 3. AnthropicTokenCounter.
	_, err = ep.CountAnthropicTokens(context.Background(), nil, "")
	require.Error(t, err)
	toks, err := ep.CountAnthropicTokens(context.Background(), []byte(`{"model":"claude-sonnet-5-5","messages":[]}`), "token-counting-2024-11-01")
	require.NoError(t, err)
	assert.Equal(t, int32(421), toks)
	assert.Equal(t, "token-counting-2024-11-01", capturedBeta)

	// 4. AnthropicBatchEndpoint CRUD + results stream.
	_, err = ep.CreateMessageBatch(context.Background(), nil, "")
	require.Error(t, err)
	bBytes, err := ep.CreateMessageBatch(context.Background(), []byte(`{"requests":[]}`), "message-batches-2024-09-24")
	require.NoError(t, err)
	assert.Contains(t, string(bBytes), "msgbatch_1")

	_, err = ep.GetMessageBatch(context.Background(), "../bad", "")
	require.Error(t, err)
	bBytes, err = ep.GetMessageBatch(context.Background(), "msgbatch_1", "")
	require.NoError(t, err)
	assert.Contains(t, string(bBytes), `"ended"`)

	bBytes, err = ep.ListMessageBatches(context.Background(), "?limit=10", "")
	require.NoError(t, err)
	assert.Contains(t, string(bBytes), "msgbatch_1")

	_, err = ep.CancelMessageBatch(context.Background(), "", "")
	require.Error(t, err)
	bBytes, err = ep.CancelMessageBatch(context.Background(), "msgbatch_1", "")
	require.NoError(t, err)
	assert.Contains(t, string(bBytes), "canceling")

	_, err = ep.DeleteMessageBatch(context.Background(), "../bad", "")
	require.Error(t, err)
	bBytes, err = ep.DeleteMessageBatch(context.Background(), "msgbatch_1", "")
	require.NoError(t, err)
	assert.Contains(t, string(bBytes), "message_batch_deleted")

	_, err = ep.GetMessageBatchResults(context.Background(), "../bad", "")
	require.Error(t, err)
	rc, err := ep.GetMessageBatchResults(context.Background(), "msgbatch_1", "")
	require.NoError(t, err)
	jsonlBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Contains(t, string(jsonlBytes), `"custom_id":"r1"`)

	// Non-2xx on GetMessageBatchResults returns HTTPStatusError.
	errStatus = http.StatusNotFound
	errBody = `{"type":"error","error":{"type":"not_found_error","message":"missing batch"}}`
	_, err = ep.GetMessageBatchResults(context.Background(), "msgbatch_1", "")
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusNotFound, statusErr.StatusCode)
}
