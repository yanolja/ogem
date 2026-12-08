package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

type parsedSSEFrame struct {
	Event string
	Data  map[string]any
	Raw   string
}

func parseSSEFrames(t *testing.T, frames [][]byte) []parsedSSEFrame {
	t.Helper()
	parsed := make([]parsedSSEFrame, 0, len(frames))
	for i, raw := range frames {
		s := string(raw)
		require.Truef(t, strings.HasSuffix(s, "\n\n"), "frame %d missing SSE terminator: %q", i, s)
		lines := strings.Split(strings.TrimSuffix(s, "\n\n"), "\n")
		require.Lenf(t, lines, 2, "frame %d expected event + data lines, got %q", i, s)
		require.Truef(t, strings.HasPrefix(lines[0], "event: "), "frame %d missing event prefix: %q", i, lines[0])
		require.Truef(t, strings.HasPrefix(lines[1], "data: "), "frame %d missing data prefix: %q", i, lines[1])

		eventName := strings.TrimPrefix(lines[0], "event: ")
		dataJSON := strings.TrimPrefix(lines[1], "data: ")
		require.Truef(t, json.Valid([]byte(dataJSON)), "frame %d invalid JSON: %s", i, dataJSON)

		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(dataJSON), &obj))
		parsed = append(parsed, parsedSSEFrame{
			Event: eventName,
			Data:  obj,
			Raw:   dataJSON,
		})
	}
	return parsed
}

func TestAnthropicSystemAndContentJSON(t *testing.T) {
	t.Run("system plain string roundtrip", func(t *testing.T) {
		var req AnthropicMessagesRequest
		err := json.Unmarshal([]byte(`{
			"model": "claude-sonnet-5-5",
			"max_tokens": 1024,
			"system": "You are a precise assistant.",
			"messages": [{"role": "user", "content": "Hello"}]
		}`), &req)
		require.NoError(t, err)
		assert.Equal(t, "You are a precise assistant.", req.System.Text)
		assert.Empty(t, req.System.Blocks)
		assert.Equal(t, "Hello", req.Messages[0].Content.Text)
		assert.True(t, req.Messages[0].Content.IsText)

		encoded, err := json.Marshal(req)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, "You are a precise assistant.", decoded["system"])
	})

	t.Run("system block array with cache_control roundtrip", func(t *testing.T) {
		var req AnthropicMessagesRequest
		err := json.Unmarshal([]byte(`{
			"model": "claude-sonnet-5-5",
			"max_tokens": 2048,
			"system": [
				{"type": "text", "text": "System instructions", "cache_control": {"type": "ephemeral", "ttl": "5m"}}
			],
			"messages": [
				{"role": "user", "content": [{"type": "text", "text": "Hi"}]}
			]
		}`), &req)
		require.NoError(t, err)
		require.Len(t, req.System.Blocks, 1)
		assert.Equal(t, "System instructions", req.System.Blocks[0].Text)
		require.NotNil(t, req.System.Blocks[0].CacheControl)
		assert.Equal(t, "ephemeral", req.System.Blocks[0].CacheControl.Type)
		require.NotNil(t, req.System.Blocks[0].CacheControl.TTL)
		assert.Equal(t, "5m", *req.System.Blocks[0].CacheControl.TTL)

		encoded, err := json.Marshal(req)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"cache_control":{"type":"ephemeral","ttl":"5m"}`)
		assert.NotContains(t, string(encoded), `"content":null`)
	})

	t.Run("invalid system and content JSON fail closed", func(t *testing.T) {
		var sys AnthropicSystem
		assert.Error(t, json.Unmarshal([]byte(`123`), &sys))

		var content AnthropicContent
		assert.Error(t, json.Unmarshal([]byte(`{"not":"allowed"}`), &content))
	})

	t.Run("empty text and tool_use blocks serialize required keys", func(t *testing.T) {
		textRaw, err := json.Marshal(AnthropicContentBlock{Type: "text", Text: ""})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"text","text":""}`, string(textRaw))

		thinkRaw, err := json.Marshal(AnthropicContentBlock{Type: "thinking", Thinking: ""})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"thinking","thinking":""}`, string(thinkRaw))

		toolUseRaw, err := json.Marshal(AnthropicContentBlock{Type: "tool_use", ID: "toolu_1", Name: "ping"})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"tool_use","id":"toolu_1","name":"ping","input":{}}`, string(toolUseRaw))

		toolResultRaw, err := json.Marshal(AnthropicContentBlock{Type: "tool_result", ToolUseID: "toolu_1", IsError: true})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"tool_result","tool_use_id":"toolu_1","is_error":true}`, string(toolResultRaw))

		imgRaw, err := json.Marshal(AnthropicContentBlock{
			Type:   "image",
			Source: &AnthropicImageSource{Type: "url", URL: "https://example.com/x.png"},
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"image","source":{"type":"url","url":"https://example.com/x.png"}}`, string(imgRaw))

		customRaw, err := json.Marshal(AnthropicContentBlock{
			Type:    "document",
			Content: AnthropicTextContent("hello"),
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"document","content":"hello"}`, string(customRaw))
	})

	t.Run("null unmarshal and PlainText extraction", func(t *testing.T) {
		var sys AnthropicSystem
		require.NoError(t, json.Unmarshal([]byte(`null`), &sys))
		assert.True(t, sys.IsZero())
		rawSys, err := json.Marshal(sys)
		require.NoError(t, err)
		assert.Equal(t, "null", string(rawSys))

		var content AnthropicContent
		require.NoError(t, json.Unmarshal([]byte(`null`), &content))
		assert.True(t, content.IsZero())
		rawContent, err := json.Marshal(content)
		require.NoError(t, err)
		assert.Equal(t, "null", string(rawContent))

		assert.Equal(t, "hello", AnthropicTextContent("hello").PlainText())
		assert.Equal(t, "line1\nline2", AnthropicBlockContent(
			AnthropicContentBlock{Type: "text", Text: "line1"},
			AnthropicContentBlock{Type: "image"},
			AnthropicContentBlock{Type: "text", Text: "line2"},
		).PlainText())
	})
}

func TestAnthropicToOpenAI_ValidConversions(t *testing.T) {
	temp := float32(0.3)
	topP := float32(0.9)
	budget := int32(4096)
	disableParallel := true

	t.Run("system blocks, multimodal images, tools, thinking, streaming", func(t *testing.T) {
		req := &AnthropicMessagesRequest{
			Model:     "claude-sonnet-5-5",
			MaxTokens: 2048,
			System: AnthropicSystemBlocks(
				AnthropicContentBlock{
					Type:         "text",
					Text:         "You are a vision analyst.",
					CacheControl: &openai.CacheControl{Type: "ephemeral"},
				},
			),
			Messages: []AnthropicMessage{
				{
					Role: "user",
					Content: AnthropicBlockContent(
						AnthropicContentBlock{Type: "text", Text: "Compare these two charts:"},
						AnthropicContentBlock{
							Type: "image",
							Source: &AnthropicImageSource{
								Type:      "base64",
								MediaType: "image/png",
								Data:      "iVBORw0KGgo=",
							},
						},
						AnthropicContentBlock{
							Type: "image",
							Source: &AnthropicImageSource{
								Type: "url",
								URL:  "https://example.com/chart.webp",
							},
							CacheControl: &openai.CacheControl{Type: "ephemeral"},
						},
					),
				},
			},
			Temperature:   &temp,
			TopP:          &topP,
			StopSequences: []string{"</answer>", "STOP"},
			Stream:        true,
			Tools: []AnthropicTool{
				{
					Name:        "query_metrics",
					Description: "Fetch live metrics",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"metric":{"type":"string"}},"required":["metric"]}`),
				},
			},
			ToolChoice: &AnthropicToolChoice{
				Type:                   "tool",
				Name:                   "query_metrics",
				DisableParallelToolUse: &disableParallel,
			},
			Thinking: &AnthropicThinking{
				Type:         "enabled",
				BudgetTokens: &budget,
			},
			Metadata: map[string]any{
				"user_id": "usr_42",
				"trace":   "tr_99",
			},
		}

		got, err := AnthropicToOpenAI(req)
		require.NoError(t, err)
		assert.Equal(t, "claude-sonnet-5-5", got.Model)
		require.NotNil(t, got.MaxTokens)
		assert.Equal(t, int32(2048), *got.MaxTokens)
		require.NotNil(t, got.Temperature)
		assert.InDelta(t, 0.3, float64(*got.Temperature), 1e-6)
		require.NotNil(t, got.TopP)
		assert.InDelta(t, 0.9, float64(*got.TopP), 1e-6)
		require.NotNil(t, got.StopSequences)
		assert.Equal(t, []string{"</answer>", "STOP"}, got.StopSequences.Sequences)
		require.NotNil(t, got.Stream)
		assert.True(t, *got.Stream)
		require.NotNil(t, got.StreamOptions)
		require.NotNil(t, got.StreamOptions.IncludeUsage)
		assert.True(t, *got.StreamOptions.IncludeUsage)
		require.NotNil(t, got.Thinking)
		assert.Equal(t, "enabled", got.Thinking.Type)
		require.NotNil(t, got.Thinking.BudgetTokens)
		assert.Equal(t, int32(4096), *got.Thinking.BudgetTokens)
		require.NotNil(t, got.User)
		assert.Equal(t, "usr_42", *got.User)
		require.NotNil(t, got.ParallelToolCalls)
		assert.False(t, *got.ParallelToolCalls)

		require.Len(t, got.Messages, 2)
		assert.Equal(t, "system", got.Messages[0].Role)
		require.Len(t, got.Messages[0].Content.Parts, 1)
		assert.Equal(t, "You are a vision analyst.", got.Messages[0].Content.Parts[0].GetText())
		require.NotNil(t, got.Messages[0].Content.Parts[0].CacheControl)
		assert.Equal(t, "ephemeral", got.Messages[0].Content.Parts[0].CacheControl.Type)

		assert.Equal(t, "user", got.Messages[1].Role)
		require.Len(t, got.Messages[1].Content.Parts, 3)
		assert.Equal(t, "Compare these two charts:", got.Messages[1].Content.Parts[0].GetText())
		assert.Equal(t, "data:image/png;base64,iVBORw0KGgo=", got.Messages[1].Content.Parts[1].GetImageURL().URL)
		assert.Equal(t, "https://example.com/chart.webp", got.Messages[1].Content.Parts[2].GetImageURL().URL)
		require.NotNil(t, got.Messages[1].Content.Parts[2].CacheControl)

		require.Len(t, got.Tools, 1)
		assert.Equal(t, "function", got.Tools[0].Type)
		assert.Equal(t, "query_metrics", got.Tools[0].Function.Name)
		require.NotNil(t, got.Tools[0].Function.Parameters)
		typ, exists := got.Tools[0].Function.Parameters.Get("type")
		assert.True(t, exists)
		assert.Equal(t, "object", typ)

		require.NotNil(t, got.ToolChoice)
		require.NotNil(t, got.ToolChoice.Struct)
		assert.Equal(t, "function", got.ToolChoice.Struct.Type)
		assert.Equal(t, "query_metrics", got.ToolChoice.Struct.Function.Name)
	})

	t.Run("tool_use and mixed tool_result plus user text ordering", func(t *testing.T) {
		req := &AnthropicMessagesRequest{
			Model:     "gpt-6.2-sol",
			MaxTokens: 512,
			System:    AnthropicSystemText("Use tools when needed."),
			Messages: []AnthropicMessage{
				{Role: "user", Content: AnthropicTextContent("Weather in Seoul and Tokyo?")},
				{
					Role: "assistant",
					Content: AnthropicBlockContent(
						AnthropicContentBlock{Type: "thinking", Thinking: "Need two weather calls."},
						AnthropicContentBlock{Type: "text", Text: "Checking both cities."},
						AnthropicContentBlock{
							Type:  "tool_use",
							ID:    "toolu_seoul",
							Name:  "get_weather",
							Input: json.RawMessage(`{"city": "Seoul"}`),
						},
						AnthropicContentBlock{
							Type:  "tool_use",
							ID:    "toolu_tokyo",
							Name:  "get_weather",
							Input: json.RawMessage(`{"city": "Tokyo"}`),
						},
					),
				},
				{
					Role: "user",
					Content: AnthropicBlockContent(
						AnthropicContentBlock{
							Type:      "tool_result",
							ToolUseID: "toolu_seoul",
							Content:   AnthropicTextContent(`{"temp_c":18}`),
						},
						AnthropicContentBlock{
							Type:      "tool_result",
							ToolUseID: "toolu_tokyo",
							Content: AnthropicBlockContent(
								AnthropicContentBlock{Type: "text", Text: "21C sunny"},
							),
						},
						AnthropicContentBlock{
							Type: "text",
							Text: "Summarize both in one sentence.",
						},
					),
				},
			},
		}

		got, err := AnthropicToOpenAI(req)
		require.NoError(t, err)

		// Expected order: system, user, assistant(tool_calls), tool(seoul), tool(tokyo), user(follow-up)
		require.Len(t, got.Messages, 6)
		assert.Equal(t, "system", got.Messages[0].Role)
		assert.Equal(t, "user", got.Messages[1].Role)

		asst := got.Messages[2]
		assert.Equal(t, "assistant", asst.Role)
		require.NotNil(t, asst.ReasoningContent)
		assert.Equal(t, "Need two weather calls.", *asst.ReasoningContent)
		require.NotNil(t, asst.Content)
		require.NotNil(t, asst.Content.String)
		assert.Equal(t, "Checking both cities.", *asst.Content.String)
		require.Len(t, asst.ToolCalls, 2)
		assert.Equal(t, "toolu_seoul", asst.ToolCalls[0].Id)
		assert.Equal(t, `{"city":"Seoul"}`, asst.ToolCalls[0].Function.Arguments)
		assert.Equal(t, "toolu_tokyo", asst.ToolCalls[1].Id)
		assert.Equal(t, `{"city":"Tokyo"}`, asst.ToolCalls[1].Function.Arguments)

		assert.Equal(t, "tool", got.Messages[3].Role)
		assert.Equal(t, "toolu_seoul", *got.Messages[3].ToolCallId)
		assert.Equal(t, `{"temp_c":18}`, *got.Messages[3].Content.String)

		assert.Equal(t, "tool", got.Messages[4].Role)
		assert.Equal(t, "toolu_tokyo", *got.Messages[4].ToolCallId)
		assert.Equal(t, "21C sunny", *got.Messages[4].Content.String)

		assert.Equal(t, "user", got.Messages[5].Role)
		assert.Equal(t, "Summarize both in one sentence.", *got.Messages[5].Content.String)
	})

	t.Run("tool_choice auto, any, none mappings", func(t *testing.T) {
		cases := []struct {
			in   string
			want openai.ToolChoiceValue
		}{
			{"auto", openai.ToolChoiceAuto},
			{"any", openai.ToolChoiceRequired},
			{"none", openai.ToolChoiceNone},
		}
		for _, tc := range cases {
			got, err := AnthropicToOpenAI(&AnthropicMessagesRequest{
				Model:      "gemini-3.8-flash",
				Messages:   []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				ToolChoice: &AnthropicToolChoice{Type: tc.in},
			})
			require.NoError(t, err)
			require.NotNil(t, got.ToolChoice)
			require.NotNil(t, got.ToolChoice.Value)
			assert.Equal(t, tc.want, *got.ToolChoice.Value)
		}
	})
}

func TestAnthropicToOpenAI_FailClosedValidation(t *testing.T) {
	negBudget := int32(-10)
	tests := []struct {
		name    string
		req     *AnthropicMessagesRequest
		wantErr string
	}{
		{
			name:    "nil request",
			req:     nil,
			wantErr: "anthropic request is required",
		},
		{
			name:    "empty model",
			req:     &AnthropicMessagesRequest{Messages: []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}}},
			wantErr: "model is required",
		},
		{
			name:    "empty messages",
			req:     &AnthropicMessagesRequest{Model: "claude-sonnet-5-5"},
			wantErr: "messages must not be empty",
		},
		{
			name: "negative max_tokens",
			req: &AnthropicMessagesRequest{
				Model:     "claude-sonnet-5-5",
				MaxTokens: -1,
				Messages:  []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
			},
			wantErr: "max_tokens must be non-negative",
		},
		{
			name: "unsupported role",
			req: &AnthropicMessagesRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{Role: "system", Content: AnthropicTextContent("hi")}},
			},
			wantErr: "unsupported role",
		},
		{
			name: "empty message content",
			req: &AnthropicMessagesRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{Role: "user"}},
			},
			wantErr: "content is required",
		},
		{
			name: "invalid image source missing media_type",
			req: &AnthropicMessagesRequest{
				Model: "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{
					Role: "user",
					Content: AnthropicBlockContent(AnthropicContentBlock{
						Type:   "image",
						Source: &AnthropicImageSource{Type: "base64", Data: "abc"},
					}),
				}},
			},
			wantErr: "media_type",
		},
		{
			name: "invalid image source unknown type",
			req: &AnthropicMessagesRequest{
				Model: "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{
					Role: "user",
					Content: AnthropicBlockContent(AnthropicContentBlock{
						Type:   "image",
						Source: &AnthropicImageSource{Type: "file"},
					}),
				}},
			},
			wantErr: "unsupported image source type",
		},
		{
			name: "tool_result missing tool_use_id",
			req: &AnthropicMessagesRequest{
				Model: "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{
					Role: "user",
					Content: AnthropicBlockContent(AnthropicContentBlock{
						Type:    "tool_result",
						Content: AnthropicTextContent("ok"),
					}),
				}},
			},
			wantErr: "tool_use_id",
		},
		{
			name: "tool_use invalid json input",
			req: &AnthropicMessagesRequest{
				Model: "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{
					Role: "assistant",
					Content: AnthropicBlockContent(AnthropicContentBlock{
						Type:  "tool_use",
						ID:    "toolu_1",
						Name:  "run",
						Input: json.RawMessage(`{invalid`),
					}),
				}},
			},
			wantErr: "invalid JSON",
		},
		{
			name: "tool with non-object input_schema",
			req: &AnthropicMessagesRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				Tools: []AnthropicTool{{
					Name:        "bad_tool",
					InputSchema: json.RawMessage(`[1,2,3]`),
				}},
			},
			wantErr: "expected JSON object",
		},
		{
			name: "tool_choice tool without name",
			req: &AnthropicMessagesRequest{
				Model:      "claude-sonnet-5-5",
				Messages:   []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				ToolChoice: &AnthropicToolChoice{Type: "tool"},
			},
			wantErr: "requires name",
		},
		{
			name: "unknown tool_choice type",
			req: &AnthropicMessagesRequest{
				Model:      "claude-sonnet-5-5",
				Messages:   []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				ToolChoice: &AnthropicToolChoice{Type: "bogus"},
			},
			wantErr: "unsupported tool_choice type",
		},
		{
			name: "unsupported thinking type",
			req: &AnthropicMessagesRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				Thinking: &AnthropicThinking{Type: "magic"},
			},
			wantErr: "unsupported thinking type",
		},
		{
			name: "negative thinking budget",
			req: &AnthropicMessagesRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []AnthropicMessage{{Role: "user", Content: AnthropicTextContent("hi")}},
				Thinking: &AnthropicThinking{Type: "enabled", BudgetTokens: &negBudget},
			},
			wantErr: "budget_tokens must be non-negative",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AnthropicToOpenAI(tc.req)
			assert.Nil(t, got)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestOpenAIToAnthropic(t *testing.T) {
	reasoning := "Step 1: check city."
	answer := "Calling weather tool."
	resp := &openai.ChatCompletionResponse{
		Id:    "chatcmpl-abc123",
		Model: "gpt-6.2-sol",
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:             "assistant",
					ReasoningContent: &reasoning,
					Content:          &openai.MessageContent{String: &answer},
					ToolCalls: []openai.ToolCall{
						{
							Id:   "call_1",
							Type: "function",
							Function: &openai.FunctionCall{
								Name:      "get_weather",
								Arguments: `{"city": "Seoul"}`,
							},
						},
						{
							Id:   "call_2",
							Type: "function",
							Function: &openai.FunctionCall{
								Name:      "no_args",
								Arguments: "not-json",
							},
						},
					},
				},
				FinishReason: "tool_calls",
			},
		},
		Usage: openai.Usage{
			PromptTokens:     250,
			CompletionTokens: 80,
			TotalTokens:      330,
			PromptTokensDetails: &openai.PromptTokensDetails{
				CachedTokens: 120,
			},
		},
	}

	got := OpenAIToAnthropic(resp, "claude-sonnet-5-5")
	require.NotNil(t, got)
	assert.Equal(t, "msg_abc123", got.ID)
	assert.Equal(t, "message", got.Type)
	assert.Equal(t, "assistant", got.Role)
	assert.Equal(t, "claude-sonnet-5-5", got.Model)
	assert.Equal(t, "tool_use", got.StopReason)
	assert.Nil(t, got.StopSequence)
	assert.Equal(t, int32(250), got.Usage.InputTokens)
	assert.Equal(t, int32(80), got.Usage.OutputTokens)
	assert.Equal(t, int32(120), got.Usage.CacheReadInputTokens)

	require.Len(t, got.Content, 4)
	assert.Equal(t, "thinking", got.Content[0].Type)
	assert.Equal(t, "Step 1: check city.", got.Content[0].Thinking)
	assert.Equal(t, "text", got.Content[1].Type)
	assert.Equal(t, "Calling weather tool.", got.Content[1].Text)
	assert.Equal(t, "tool_use", got.Content[2].Type)
	assert.Equal(t, "call_1", got.Content[2].ID)
	assert.JSONEq(t, `{"city":"Seoul"}`, string(got.Content[2].Input))
	assert.Equal(t, "tool_use", got.Content[3].Type)
	assert.JSONEq(t, `{}`, string(got.Content[3].Input))

	t.Run("finish reason mappings", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"stop", "end_turn"},
			{"length", "max_tokens"},
			{"tool_calls", "tool_use"},
			{"function_call", "tool_use"},
			{"content_filter", "refusal"},
			{"stop_sequence", "stop_sequence"},
		}
		for _, tc := range cases {
			txt := "ok"
			out := OpenAIToAnthropic(&openai.ChatCompletionResponse{
				Model: "gemini-3.8-flash",
				Choices: []openai.Choice{{
					Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &txt}},
					FinishReason: tc.in,
				}},
			}, "")
			assert.Equal(t, tc.want, out.StopReason)
		}
	})

	t.Run("nil response returns valid empty envelope", func(t *testing.T) {
		out := OpenAIToAnthropic(nil, "claude-sonnet-5-5")
		assert.True(t, strings.HasPrefix(out.ID, "msg_"))
		assert.Equal(t, "message", out.Type)
		assert.Equal(t, "end_turn", out.StopReason)
		assert.NotNil(t, out.Content)
	})
}

func TestAnthropicStreamTranslator_FullSequenceAndIdempotency(t *testing.T) {
	tr := NewAnthropicStreamTranslator("msg_stream_1", "claude-sonnet-5-5", 42)

	var allFrames [][]byte
	allFrames = append(allFrames, tr.StartFrames()...)
	// StartFrames must be idempotent.
	assert.Nil(t, tr.StartFrames())

	think1 := "Analyzing "
	think2 := "request with \"quotes\"\nline2"
	text1 := "Let me check."
	callIdx0 := int32(0)
	callIdx1 := int32(1)
	callID0 := "toolu_01"
	callID1 := "toolu_02"
	finish := "tool_calls"

	chunks := []*openai.ChatCompletionStreamResponse{
		nil,
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{ReasoningContent: &think1}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{ReasoningContent: &think2}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &text1}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Index:    &callIdx0,
				Id:       &callID0,
				Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":`},
			}},
		}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Index:    &callIdx0,
				Function: &openai.FunctionCall{Arguments: `"Seoul"}`},
			}},
		}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Index:    &callIdx1,
				Id:       &callID1,
				Function: &openai.FunctionCall{Name: "get_time", Arguments: `{}`},
			}},
		}}}},
		{
			Choices: []openai.ChoiceDelta{{FinishReason: &finish}},
			Usage: &openai.Usage{
				PromptTokens:     42,
				CompletionTokens: 99,
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens: 15,
				},
			},
		},
	}

	for _, ch := range chunks {
		allFrames = append(allFrames, tr.TranslateChunk(ch)...)
	}
	allFrames = append(allFrames, tr.FinishFrames()...)

	// FinishFrames must be idempotent and subsequent TranslateChunk calls must be ignored.
	assert.Nil(t, tr.FinishFrames())
	assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &text1}}},
	}))

	parsed := parseSSEFrames(t, allFrames)
	gotEvents := make([]string, 0, len(parsed))
	for _, p := range parsed {
		gotEvents = append(gotEvents, p.Event)
	}

	wantEvents := []string{
		"message_start",
		"content_block_start", // 0: thinking
		"content_block_delta", // thinking_delta
		"content_block_delta", // thinking_delta
		"content_block_stop",  // 0
		"content_block_start", // 1: text
		"content_block_delta", // text_delta
		"content_block_stop",  // 1
		"content_block_start", // 2: tool_use (0)
		"content_block_delta", // input_json_delta part 1
		"content_block_delta", // input_json_delta part 2
		"content_block_stop",  // 2
		"content_block_start", // 3: tool_use (1)
		"content_block_delta", // input_json_delta
		"content_block_stop",  // 3
		"message_delta",
		"message_stop",
	}
	assert.Equal(t, wantEvents, gotEvents)

	// Verify message_start payload fields.
	msgStart := parsed[0].Data["message"].(map[string]any)
	assert.Equal(t, "msg_stream_1", msgStart["id"])
	assert.Equal(t, "claude-sonnet-5-5", msgStart["model"])
	assert.Nil(t, msgStart["stop_reason"])

	// Verify quotes/newlines survived JSON encoding without breaking SSE framing.
	delta2 := parsed[3].Data["delta"].(map[string]any)
	assert.Equal(t, "thinking_delta", delta2["type"])
	assert.Equal(t, think2, delta2["thinking"])

	// Verify tool_use start & json deltas.
	toolStart := parsed[8].Data["content_block"].(map[string]any)
	assert.Equal(t, "tool_use", toolStart["type"])
	assert.Equal(t, "toolu_01", toolStart["id"])
	assert.Equal(t, "get_weather", toolStart["name"])

	// Verify final message_delta stop_reason and usage.
	msgDelta := parsed[len(parsed)-2].Data
	deltaObj := msgDelta["delta"].(map[string]any)
	assert.Equal(t, "tool_use", deltaObj["stop_reason"])
	usageObj := msgDelta["usage"].(map[string]any)
	assert.Equal(t, float64(99), usageObj["output_tokens"])
	assert.Equal(t, float64(15), usageObj["cache_read_input_tokens"])
}

func TestWriteAnthropicError(t *testing.T) {
	statusCases := []struct {
		status   int
		explicit string
		wantType string
	}{
		{http.StatusBadRequest, "", "invalid_request_error"},
		{http.StatusUnauthorized, "", "authentication_error"},
		{http.StatusForbidden, "", "permission_error"},
		{http.StatusNotFound, "", "not_found_error"},
		{http.StatusRequestEntityTooLarge, "", "request_too_large"},
		{http.StatusTooManyRequests, "", "rate_limit_error"},
		{529, "", "overloaded_error"},
		{http.StatusInternalServerError, "", "api_error"},
		{http.StatusBadRequest, "custom_error", "custom_error"},
	}

	for _, tc := range statusCases {
		rec := httptest.NewRecorder()
		WriteAnthropicError(rec, tc.status, tc.explicit, `rate limit "exceeded"`+"\nretry")

		assert.Equal(t, tc.status, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var env AnthropicErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, "error", env.Type)
		assert.Equal(t, tc.wantType, env.Error.Type)
		assert.Equal(t, `rate limit "exceeded"`+"\nretry", env.Error.Message)
	}
}

func TestAnthropicEdgeCases_MultimodalToolResultAndFallbackStreamUsage(t *testing.T) {
	// Tool result containing both text and screenshot image carries image into trailing user message.
	chatReq, err := AnthropicToOpenAI(&AnthropicMessagesRequest{
		Model: "claude-sonnet-5-5",
		Messages: []AnthropicMessage{
			{
				Role: "user",
				Content: AnthropicBlockContent(
					AnthropicContentBlock{
						Type:      "tool_result",
						ToolUseID: "toolu_shot",
						Content: AnthropicBlockContent(
							AnthropicContentBlock{Type: "text", Text: "Captured viewport"},
							AnthropicContentBlock{
								Type:   "image",
								Source: &AnthropicImageSource{Type: "url", URL: "https://example.com/shot.png"},
							},
						),
					},
				),
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, chatReq.Messages, 2)
	assert.Equal(t, "tool", chatReq.Messages[0].Role)
	assert.Equal(t, "Captured viewport", *chatReq.Messages[0].Content.String)
	assert.Equal(t, "user", chatReq.Messages[1].Role)
	require.Len(t, chatReq.Messages[1].Content.Parts, 1)
	assert.Equal(t, "https://example.com/shot.png", chatReq.Messages[1].Content.Parts[0].GetImageURL().URL)

	// OpenAIToAnthropic handles refusal, legacy function_call, and stop+tool_calls normalization.
	refusal := "cannot comply"
	refusalResp := OpenAIToAnthropic(&openai.ChatCompletionResponse{
		Id:    "msg_keep",
		Model: "claude-sonnet-5-5",
		Choices: []openai.Choice{{
			Message:      openai.Message{Role: "assistant", Refusal: &refusal},
			FinishReason: "content_filter",
		}},
	}, "")
	assert.Equal(t, "msg_keep", refusalResp.ID)
	assert.Equal(t, "refusal", refusalResp.StopReason)
	require.Len(t, refusalResp.Content, 1)
	assert.Equal(t, "cannot comply", refusalResp.Content[0].Text)

	legacyFnResp := OpenAIToAnthropic(&openai.ChatCompletionResponse{
		Choices: []openai.Choice{{
			Message: openai.Message{
				Role:         "assistant",
				FunctionCall: &openai.FunctionCall{Name: "legacy_fn", Arguments: `{"x":1}`},
			},
			FinishReason: "stop",
		}},
	}, "claude-sonnet-5-5")
	assert.Equal(t, "tool_use", legacyFnResp.StopReason)
	require.Len(t, legacyFnResp.Content, 1)
	assert.Equal(t, "legacy_fn", legacyFnResp.Content[0].Name)

	// Stream translator without explicit ID, without Index on ToolCallDelta, and without Usage chunk.
	tr := NewAnthropicStreamTranslator("", "claude-sonnet-5-5", -5)
	var frames [][]byte
	frames = append(frames, tr.StartFrames()...)
	refDelta := "Refusal note. "
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Refusal: &refDelta}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Function: &openai.FunctionCall{Name: "ping", Arguments: `{"a":`},
			}},
		}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Function: &openai.FunctionCall{Arguments: `1}`},
			}},
		}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			FunctionCall: &openai.FunctionCall{Name: "legacy", Arguments: `{}`},
		}}},
	})...)
	frames = append(frames, tr.FinishFrames()...)

	parsed := parseSSEFrames(t, frames)
	msgDelta := parsed[len(parsed)-2].Data
	assert.Equal(t, "tool_use", msgDelta["delta"].(map[string]any)["stop_reason"])
	assert.Greater(t, msgDelta["usage"].(map[string]any)["output_tokens"].(float64), float64(0))
}

func TestAnthropicCountTokens(t *testing.T) {
	resp, err := AnthropicCountTokens(&AnthropicCountTokensRequest{
		Model:  "claude-sonnet-5-5",
		System: AnthropicSystemText("You are a helpful coding assistant."),
		Messages: []AnthropicMessage{
			{Role: "user", Content: AnthropicTextContent("Explain Go interfaces concisely.")},
		},
		Tools: []AnthropicTool{
			{
				Name:        "read_file",
				Description: "Read file contents",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		},
	})
	require.NoError(t, err)
	assert.Greater(t, resp.InputTokens, 20)

	_, err = AnthropicCountTokens(nil)
	assert.Error(t, err)

	_, err = AnthropicCountTokens(&AnthropicCountTokensRequest{Model: "claude-sonnet-5-5"})
	assert.Error(t, err)

	// Verify marshaled JSON matches Anthropic's schema exactly.
	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(resp))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	assert.Contains(t, raw, "input_tokens")
}
