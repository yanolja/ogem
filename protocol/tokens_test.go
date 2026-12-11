package protocol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestEstimateTextTokens(t *testing.T) {
	assert.Equal(t, 0, EstimateTextTokens(""))
	assert.Equal(t, 1, EstimateTextTokens("a"))

	// Determinism check.
	sample := "The quick brown fox jumps over the lazy dog."
	assert.Equal(t, EstimateTextTokens(sample), EstimateTextTokens(sample))

	// Monotonicity check.
	short := EstimateTextTokens("Hello")
	longer := EstimateTextTokens("Hello, world! How are you doing today?")
	assert.Less(t, short, longer)

	// Script density checks: CJK, Hangul, and emoji produce more tokens per rune than ASCII.
	ascii10 := EstimateTextTokens("abcdefghij")
	cjk10 := EstimateTextTokens("你好世界测试中文字符")
	korean10 := EstimateTextTokens("안녕하세요반갑습니다")
	emoji4 := EstimateTextTokens("🚀🎉🔥✨")

	assert.Greater(t, cjk10, ascii10*2)
	assert.Greater(t, korean10, ascii10*2)
	assert.GreaterOrEqual(t, emoji4, 8)

	// JSON / code punctuation should count higher than plain letters.
	plain := EstimateTextTokens("keyvalue")
	jsonText := EstimateTextTokens(`{"k":"v"}`)
	assert.Greater(t, jsonText, plain)

	// Digits, newlines, Latin-extended, and Cyrillic/Arabic scripts all count positively.
	assert.Greater(t, EstimateTextTokens("12345678\ncafé Привет مرحبا"), 10)
}

func TestEstimateChatTokens(t *testing.T) {
	assert.Equal(t, 0, EstimateChatTokens(nil))
	assert.Equal(t, 0, EstimateChatTokens(&openai.ChatCompletionRequest{Model: "gpt-6.2-sol"}))

	userText := "Describe this image."
	lowImgReq := &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						newTextPart(userText, nil),
						newImagePart("https://example.com/a.png", "low", nil),
					},
				},
			},
		},
	}
	defaultImgReq := &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						newTextPart(userText, nil),
						newImagePart("https://example.com/a.png", "", nil),
					},
				},
			},
		},
	}
	highImgReq := &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						newTextPart(userText, nil),
						newImagePart("https://example.com/a.png", "high", nil),
					},
				},
			},
		},
	}

	lowTokens := EstimateChatTokens(lowImgReq)
	defaultTokens := EstimateChatTokens(defaultImgReq)
	highTokens := EstimateChatTokens(highImgReq)
	assert.Less(t, lowTokens, defaultTokens)
	assert.Less(t, defaultTokens, highTokens)
	assert.Equal(t, imageTokensHigh-imageTokensLow, highTokens-lowTokens)

	// Tools, tool calls, reasoning, and response format schema all increase token counts.
	params := orderedmap.New()
	params.Set("type", "object")
	desc := "Search documents"
	reasoning := "Checking tools."
	toolID := "call_1"
	toolOut := `{"hits":3}`
	baseReq := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &userText}},
		},
	}
	richReq := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &userText}},
			{
				Role:             "assistant",
				ReasoningContent: &reasoning,
				ToolCalls: []openai.ToolCall{{
					Id:       toolID,
					Type:     "function",
					Function: &openai.FunctionCall{Name: "search", Arguments: `{"q":"go"}`},
				}},
			},
			{
				Role:       "tool",
				ToolCallId: &toolID,
				Content:    &openai.MessageContent{String: &toolOut},
			},
		},
		Tools: []openai.Tool{{
			Type: "function",
			Function: openai.FunctionTool{
				Name:        "search",
				Description: &desc,
				Parameters:  params,
			},
		}},
		ResponseFormat: &openai.ResponseFormat{
			Type: "json_schema",
			JsonSchema: &openai.JsonSchema{
				Name:   "search_summary",
				Schema: params,
			},
		},
	}
	assert.Greater(t, EstimateChatTokens(richReq), EstimateChatTokens(baseReq))
}

func TestCountTokens(t *testing.T) {
	text := "Hello from ogem gateway!"
	resp, err := CountTokens(&openai.TokenCountRequest{
		Model: "gpt-6.2-sol",
		Text:  &text,
	})
	require.NoError(t, err)
	assert.Equal(t, "gpt-6.2-sol", resp.Model)
	assert.Equal(t, resp.InputTokens, resp.TotalTokens)
	assert.True(t, resp.Estimated)
	assert.Greater(t, resp.InputTokens, int32(0))

	msgResp, err := CountTokens(&openai.TokenCountRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &text}},
		},
	})
	require.NoError(t, err)
	assert.Greater(t, msgResp.InputTokens, resp.InputTokens)

	// Fail-closed validation cases.
	for _, tc := range []struct {
		name string
		req  *openai.TokenCountRequest
	}{
		{"nil request", nil},
		{"missing model", &openai.TokenCountRequest{Text: &text}},
		{"missing text and messages", &openai.TokenCountRequest{Model: "gemini-3.8-flash"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CountTokens(tc.req)
			assert.Nil(t, got)
			assert.Error(t, err)
		})
	}
}

func TestEstimateContextWindow(t *testing.T) {
	sonnet := EstimateContextWindow("", "claude-sonnet-5-5", 10000)
	assert.Equal(t, 1000000, sonnet.ContextWindow)
	assert.Equal(t, 990000, sonnet.RemainingTokens)
	assert.False(t, sonnet.ExceedsWindow)

	sol := EstimateContextWindow("", "gpt-6.2-sol", 950000)
	assert.Equal(t, 922000, sol.ContextWindow)
	assert.Equal(t, 0, sol.RemainingTokens)
	assert.True(t, sol.ExceedsWindow)

	flash := EstimateContextWindow("", "gemini-3.8-flash", -5)
	assert.Equal(t, 0, flash.InputTokens)
	assert.Equal(t, 1000000, flash.ContextWindow)
	assert.Equal(t, 1000000, flash.RemainingTokens)

	unknown := EstimateContextWindow("", "unknown-custom-model-v0", 500)
	assert.Equal(t, 0, unknown.ContextWindow)
	assert.Equal(t, 0, unknown.RemainingTokens)
	assert.False(t, unknown.ExceedsWindow)
}

func TestWriteOpenAIError(t *testing.T) {
	t.Run("explicit type and code with special characters", func(t *testing.T) {
		rec := httptest.NewRecorder()
		WriteOpenAIError(rec, http.StatusUnauthorized, "authentication_error", "invalid_api_key", `bad "key"`+"\nnewline")

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var raw map[string]map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		errObj := raw["error"]
		assert.Equal(t, `bad "key"`+"\nnewline", errObj["message"])
		assert.Equal(t, "authentication_error", errObj["type"])
		assert.Nil(t, errObj["param"])
		assert.Equal(t, "invalid_api_key", errObj["code"])
	})

	t.Run("default types across status codes and null code", func(t *testing.T) {
		cases := []struct {
			status   int
			wantType string
		}{
			{http.StatusBadRequest, "invalid_request_error"},
			{http.StatusUnauthorized, "authentication_error"},
			{http.StatusForbidden, "permission_error"},
			{http.StatusNotFound, "not_found_error"},
			{http.StatusTooManyRequests, "rate_limit_error"},
			{http.StatusInternalServerError, "server_error"},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			WriteOpenAIError(rec, tc.status, "", "", "error detail")

			assert.Equal(t, tc.status, rec.Code)
			var env OpenAIErrorEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, tc.wantType, env.Error.Type)
			assert.Nil(t, env.Error.Param)
			assert.Nil(t, env.Error.Code)
			assert.Equal(t, "error detail", env.Error.Message)
		}
	})
}

func TestEstimateChatTokensWaveA2_NewPartTypesAndTools(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	base := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Hi")}},
		},
	}

	rich := &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "input_audio", InputAudio: &openai.InputAudio{Data: "UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YQAAAAA=", Format: "wav"}},
						{Type: "file", File: &openai.FilePart{FileID: "file_123", Filename: "doc.pdf"}},
						{Type: "file", File: &openai.FilePart{FileData: "JVBERi0xLjQK" + "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="}},
						{Type: "document", Document: &openai.DocumentPart{SourceType: "text", Text: "Plain document body for token counting.", Title: "Design Doc", Context: "Context note"}},
						{Type: "document", Document: &openai.DocumentPart{SourceType: "base64", Data: "JVBERi0xLjQKQUJDREVGR0hJSktMTU5P"}},
						{Type: "document", Document: &openai.DocumentPart{SourceType: "url", URL: "https://example.com/a.pdf"}},
					},
				},
			},
			{
				Role: "assistant",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "thought", Text: strPtr("Internal reasoning trace."), ThoughtSignature: "sig_1"},
						{Type: "thought", ThoughtSignature: "sig_only_2"},
						{Type: "refusal", Refusal: strPtr("I cannot fulfill that part.")},
					},
				},
				ThinkingBlocks: []openai.ThinkingBlock{
					{Type: "thinking", Thinking: "Structured thinking block.", Signature: "sig_tb_1"},
					{Type: "redacted_thinking", Data: "cmVkYWN0ZWQ="},
				},
			},
		},
		Tools: []openai.Tool{
			{Type: "web_search_20250305", RawAnthropic: json.RawMessage(`{"type":"web_search_20250305","name":"web_search","max_uses":5}`)},
			{Type: "custom", Custom: json.RawMessage(`{"name":"run_sql","description":"Execute read-only SQL"}`)},
		},
	}

	assert.Greater(t, EstimateChatTokens(rich), EstimateChatTokens(base)+100)
}

func TestEstimateSchemaValueTokens_FastPath(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`)
	rawTokens := estimateSchemaValueTokens(raw)
	assert.Greater(t, rawTokens, 10)
	assert.Equal(t, rawTokens, estimateSchemaValueTokens([]byte(raw)))
	assert.Equal(t, 0, estimateSchemaValueTokens(json.RawMessage(nil)))
	assert.Equal(t, 0, estimateSchemaValueTokens((*orderedmap.Map)(nil)))

	// Direct RawMessage estimation must not allocate or call json.Marshal.
	allocsDirect := testing.AllocsPerRun(50, func() {
		_ = estimateRawJSONBytesTokens(raw)
	})
	assert.Zero(t, allocsDirect)

	var rawAny any = raw
	allocsAny := testing.AllocsPerRun(50, func() {
		_ = estimateSchemaValueTokens(rawAny)
	})
	assert.Zero(t, allocsAny)

	// *orderedmap.Map estimation walks entries directly without marshaling.
	om := orderedmap.New()
	props := orderedmap.New()
	qProp := orderedmap.New()
	qProp.Set("type", "string")
	props.Set("query", qProp)
	om.Set("type", "object")
	om.Set("properties", props)
	om.Set("required", []any{"query"})
	assert.Greater(t, estimateSchemaValueTokens(om), 10)
	allocsOM := testing.AllocsPerRun(50, func() {
		_ = estimateSchemaValueTokens(om)
	})
	assert.Zero(t, allocsOM)
}
