package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestResponsesInputJSON(t *testing.T) {
	t.Run("plain string input", func(t *testing.T) {
		var req ResponsesRequest
		err := json.Unmarshal([]byte(`{
			"model": "gpt-6.2-sol",
			"input": "Write a haiku about Go.",
			"instructions": "Keep it crisp."
		}`), &req)
		require.NoError(t, err)
		assert.Equal(t, "Write a haiku about Go.", req.Input.Text)
		assert.True(t, req.Input.IsText)
		assert.Empty(t, req.Input.Items)

		encoded, err := json.Marshal(req)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, "Write a haiku about Go.", decoded["input"])
	})

	t.Run("array input with string and object image_url forms", func(t *testing.T) {
		var req ResponsesRequest
		err := json.Unmarshal([]byte(`{
			"model": "gpt-6.2-sol",
			"input": [
				{
					"type": "message",
					"role": "user",
					"content": [
						{"type": "input_text", "text": "Inspect both images."},
						{"type": "input_image", "image_url": "https://example.com/a.png", "detail": "high"},
						{"type": "image_url", "image_url": {"url": "https://example.com/b.png", "detail": "low"}}
					]
				}
			]
		}`), &req)
		require.NoError(t, err)
		require.Len(t, req.Input.Items, 1)
		parts := req.Input.Items[0].Content.Parts
		require.Len(t, parts, 3)
		assert.Equal(t, "Inspect both images.", parts[0].Text)
		assert.Equal(t, "https://example.com/a.png", parts[1].ImageURL)
		assert.Equal(t, "high", parts[1].Detail)
		assert.Equal(t, "https://example.com/b.png", parts[2].ImageURL)
		assert.Equal(t, "low", parts[2].Detail)
	})

	t.Run("invalid input JSON fails closed", func(t *testing.T) {
		var input ResponsesInput
		assert.Error(t, json.Unmarshal([]byte(`{"bad":true}`), &input))

		var content ResponseInputContent
		assert.Error(t, json.Unmarshal([]byte(`123`), &content))
		require.NoError(t, json.Unmarshal([]byte(`null`), &content))
		assert.True(t, content.IsZero())
		rawNull, err := json.Marshal(content)
		require.NoError(t, err)
		assert.Equal(t, "null", string(rawNull))

		require.NoError(t, json.Unmarshal([]byte(`"plain text"`), &content))
		assert.Equal(t, "plain text", content.Text)
		rawStr, err := json.Marshal(content)
		require.NoError(t, err)
		assert.Equal(t, `"plain text"`, string(rawStr))

		rawParts, err := json.Marshal(ResponseInputPartsContent(ResponseInputContentPart{Type: "input_text", Text: "hi"}))
		require.NoError(t, err)
		assert.Contains(t, string(rawParts), `"input_text"`)

		var part ResponseInputContentPart
		assert.Error(t, json.Unmarshal([]byte(`{"type":"input_image","image_url":123}`), &part))
	})
}

func TestResponsesToChat_ValidConversions(t *testing.T) {
	maxOut := int32(1024)
	temp := float32(0.2)
	topP := float32(0.95)
	strict := true
	store := false

	t.Run("string input with instructions, reasoning, flat tool, metadata, stream", func(t *testing.T) {
		req := &ResponsesRequest{
			Model:           "gpt-6.2-sol",
			Input:           ResponsesTextInput("Solve x^2 = 9"),
			Instructions:    "Show brief steps.",
			MaxOutputTokens: &maxOut,
			Temperature:     &temp,
			TopP:            &topP,
			Reasoning:       &ResponseReasoning{Effort: "high"},
			Tools: []ResponseTool{
				{
					Type:        "function",
					Name:        "eval_math",
					Description: "Evaluate expression",
					Parameters:  json.RawMessage(`{"type":"object","properties":{"expr":{"type":"string"}}}`),
					Strict:      &strict,
				},
				{
					Type: "web_search_preview",
				},
			},
			ToolChoice: &ResponseToolChoice{Mode: "auto"},
			Stream:     true,
			Metadata:   map[string]string{"tenant": "acme", "env": "prod"},
			Store:      &store,
		}

		got, err := ResponsesToChat(req)
		require.NoError(t, err)
		assert.Equal(t, "gpt-6.2-sol", got.Model)
		require.Len(t, got.Messages, 2)
		assert.Equal(t, "system", got.Messages[0].Role)
		assert.Equal(t, "Show brief steps.", *got.Messages[0].Content.String)
		assert.Equal(t, "user", got.Messages[1].Role)
		assert.Equal(t, "Solve x^2 = 9", *got.Messages[1].Content.String)

		require.NotNil(t, got.MaxCompletionTokens)
		assert.Equal(t, int32(1024), *got.MaxCompletionTokens)
		require.NotNil(t, got.ReasoningEffort)
		assert.Equal(t, "high", *got.ReasoningEffort)
		require.NotNil(t, got.Stream)
		assert.True(t, *got.Stream)
		require.NotNil(t, got.StreamOptions)
		assert.True(t, *got.StreamOptions.IncludeUsage)
		require.NotNil(t, got.Store)
		assert.False(t, *got.Store)
		require.NotNil(t, got.WebSearchOptions)

		require.Len(t, got.Tools, 1)
		assert.Equal(t, "eval_math", got.Tools[0].Function.Name)
		require.NotNil(t, got.Tools[0].Function.Strict)
		assert.True(t, *got.Tools[0].Function.Strict)
		require.NotNil(t, got.Tools[0].Function.Parameters)

		require.NotNil(t, got.Metadata)
		assert.Equal(t, []string{"env", "tenant"}, got.Metadata.Keys())
	})

	t.Run("array input with developer role, multimodal parts, function_call and function_call_output", func(t *testing.T) {
		req := &ResponsesRequest{
			Model: "claude-sonnet-5-5",
			Input: ResponsesItemsInput(
				ResponseInputItem{
					Role:    "developer",
					Content: ResponseInputTextContent("Be terse."),
				},
				ResponseInputItem{
					Role: "user",
					Content: ResponseInputPartsContent(
						ResponseInputContentPart{Type: "input_text", Text: "What is in this diagram?"},
						ResponseInputContentPart{Type: "input_image", ImageURL: "https://example.com/diagram.png", Detail: "high"},
					),
				},
				ResponseInputItem{
					Type:      "function_call",
					CallID:    "call_lookup",
					Name:      "lookup_doc",
					Arguments: `{"id":"doc_1"}`,
				},
				ResponseInputItem{
					Type:   "function_call_output",
					CallID: "call_lookup",
					Output: `{"title":"Architecture"}`,
				},
			),
		}

		got, err := ResponsesToChat(req)
		require.NoError(t, err)
		require.Len(t, got.Messages, 4)

		assert.Equal(t, "system", got.Messages[0].Role)
		assert.Equal(t, "Be terse.", *got.Messages[0].Content.String)

		assert.Equal(t, "user", got.Messages[1].Role)
		require.Len(t, got.Messages[1].Content.Parts, 2)
		assert.Equal(t, "What is in this diagram?", got.Messages[1].Content.Parts[0].GetText())
		assert.Equal(t, "https://example.com/diagram.png", got.Messages[1].Content.Parts[1].GetImageURL().URL)
		assert.Equal(t, "high", got.Messages[1].Content.Parts[1].GetImageURL().Detail)

		assert.Equal(t, "assistant", got.Messages[2].Role)
		require.Len(t, got.Messages[2].ToolCalls, 1)
		assert.Equal(t, "call_lookup", got.Messages[2].ToolCalls[0].Id)
		assert.Equal(t, "lookup_doc", got.Messages[2].ToolCalls[0].Function.Name)

		assert.Equal(t, "tool", got.Messages[3].Role)
		assert.Equal(t, "call_lookup", *got.Messages[3].ToolCallId)
		assert.Equal(t, `{"title":"Architecture"}`, *got.Messages[3].Content.String)
	})
}

func TestResponsesToChat_FailClosedValidation(t *testing.T) {
	negOut := int32(-5)
	tests := []struct {
		name    string
		req     *ResponsesRequest
		wantErr string
	}{
		{
			name:    "nil request",
			req:     nil,
			wantErr: "responses request is required",
		},
		{
			name:    "empty model",
			req:     &ResponsesRequest{Input: ResponsesTextInput("hi")},
			wantErr: "model is required",
		},
		{
			name:    "empty input",
			req:     &ResponsesRequest{Model: "gpt-6.2-sol"},
			wantErr: "input is required",
		},
		{
			name:    "empty string input",
			req:     &ResponsesRequest{Model: "gpt-6.2-sol", Input: ResponsesTextInput("")},
			wantErr: "input is required",
		},
		{
			name: "negative max_output_tokens",
			req: &ResponsesRequest{
				Model:           "gpt-6.2-sol",
				Input:           ResponsesTextInput("hi"),
				MaxOutputTokens: &negOut,
			},
			wantErr: "max_output_tokens must be non-negative",
		},
		{
			name: "invalid reasoning effort",
			req: &ResponsesRequest{
				Model:     "gpt-6.2-sol",
				Input:     ResponsesTextInput("hi"),
				Reasoning: &ResponseReasoning{Effort: "turbo"},
			},
			wantErr: "unsupported reasoning effort",
		},
		{
			name: "unsupported input item type",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesItemsInput(ResponseInputItem{Type: "audio_clip"}),
			},
			wantErr: "unsupported item type",
		},
		{
			name: "unsupported role",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesItemsInput(ResponseInputItem{Role: "moderator", Content: ResponseInputTextContent("hi")}),
			},
			wantErr: "unsupported role",
		},
		{
			name: "missing image url",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesItemsInput(ResponseInputItem{
					Role:    "user",
					Content: ResponseInputPartsContent(ResponseInputContentPart{Type: "input_image"}),
				}),
			},
			wantErr: "requires image_url",
		},
		{
			name: "function_call missing call_id",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesItemsInput(ResponseInputItem{Type: "function_call", Name: "fn"}),
			},
			wantErr: "requires call_id",
		},
		{
			name: "invalid tool parameters JSON",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesTextInput("hi"),
				Tools: []ResponseTool{{
					Type:       "function",
					Name:       "bad",
					Parameters: json.RawMessage(`"not-an-object"`),
				}},
			},
			wantErr: "expected JSON object",
		},
		{
			name: "unsupported tool type",
			req: &ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesTextInput("hi"),
				Tools: []ResponseTool{{Type: "code_interpreter_v99"}},
			},
			wantErr: "unsupported type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResponsesToChat(tc.req)
			assert.Nil(t, got)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestChatToResponses(t *testing.T) {
	reasoning := "Consider edge cases."
	text := "The answer is 42."
	chatResp := &openai.ChatCompletionResponse{
		Id:      "chatcmpl-xyz789",
		Created: 1796720000,
		Model:   "gpt-6.2-sol",
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:             "assistant",
					ReasoningContent: &reasoning,
					Content:          &openai.MessageContent{String: &text},
					ToolCalls: []openai.ToolCall{
						{
							Id:   "call_calc",
							Type: "function",
							Function: &openai.FunctionCall{
								Name:      "record_answer",
								Arguments: `{"value":42}`,
							},
						},
					},
				},
				FinishReason: "stop",
			},
		},
		Usage: openai.Usage{
			PromptTokens:     100,
			CompletionTokens: 50,
			TotalTokens:      150,
			PromptTokensDetails: &openai.PromptTokensDetails{
				CachedTokens: 40,
			},
			CompletionTokensDetails: &openai.CompletionTokensDetails{
				ReasoningTokens: 20,
			},
		},
	}

	req := &ResponsesRequest{
		Model:    "gpt-6.2-sol",
		Metadata: map[string]string{"req_id": "r1"},
	}

	got := ChatToResponses(chatResp, req)
	require.NotNil(t, got)
	assert.Equal(t, "resp_xyz789", got.ID)
	assert.Equal(t, "response", got.Object)
	assert.Equal(t, int64(1796720000), got.CreatedAt)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, "gpt-6.2-sol", got.Model)
	assert.Equal(t, "The answer is 42.", got.OutputText)
	assert.Equal(t, map[string]string{"req_id": "r1"}, got.Metadata)

	require.Len(t, got.Output, 3)
	assert.Equal(t, "reasoning", got.Output[0].Type)
	require.Len(t, got.Output[0].Summary, 1)
	assert.Equal(t, "Consider edge cases.", got.Output[0].Summary[0].Text)

	assert.Equal(t, "message", got.Output[1].Type)
	assert.Equal(t, "assistant", got.Output[1].Role)
	require.Len(t, got.Output[1].Content, 1)
	assert.Equal(t, "output_text", got.Output[1].Content[0].Type)
	assert.Equal(t, "The answer is 42.", got.Output[1].Content[0].Text)

	assert.Equal(t, "function_call", got.Output[2].Type)
	assert.Equal(t, "call_calc", got.Output[2].CallID)
	assert.Equal(t, "record_answer", got.Output[2].Name)
	assert.Equal(t, `{"value":42}`, got.Output[2].Arguments)

	require.NotNil(t, got.Usage)
	assert.Equal(t, int32(100), got.Usage.InputTokens)
	assert.Equal(t, int32(50), got.Usage.OutputTokens)
	assert.Equal(t, int32(150), got.Usage.TotalTokens)
	require.NotNil(t, got.Usage.InputTokensDetails)
	assert.Equal(t, int32(40), got.Usage.InputTokensDetails.CachedTokens)
	require.NotNil(t, got.Usage.OutputTokensDetails)
	assert.Equal(t, int32(20), got.Usage.OutputTokensDetails.ReasoningTokens)

	t.Run("length finish reason maps to incomplete and nil maps to failed", func(t *testing.T) {
		partial := "truncated"
		inc := ChatToResponses(&openai.ChatCompletionResponse{
			Model: "gemini-3.8-flash",
			Choices: []openai.Choice{{
				Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &partial}},
				FinishReason: "length",
			}},
		}, nil)
		assert.Equal(t, "incomplete", inc.Status)

		failed := ChatToResponses(nil, &ResponsesRequest{Model: "gpt-6.2-sol"})
		assert.Equal(t, "failed", failed.Status)
		assert.True(t, strings.HasPrefix(failed.ID, "resp_"))
	})
}

func TestResponsesStreamTranslator_TextAndToolSequence(t *testing.T) {
	tr := NewResponsesStreamTranslator("resp_stream_1", "gpt-6.2-sol")

	var frames [][]byte
	frames = append(frames, tr.StartFrames()...)
	assert.Nil(t, tr.StartFrames())

	reason := "Thinking..."
	part1 := "Hello, "
	part2 := "world!\n\"ok\""
	callIdx := int32(0)
	callID := "call_abc"
	finish := "tool_calls"

	chunks := []*openai.ChatCompletionStreamResponse{
		nil,
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{ReasoningContent: &reason}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &part1}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &part2}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Index:    &callIdx,
				Id:       &callID,
				Function: &openai.FunctionCall{Name: "search", Arguments: `{"q":`},
			}},
		}}}},
		{Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{
				Index:    &callIdx,
				Function: &openai.FunctionCall{Arguments: `"ogem"}`},
			}},
		}}}},
		{
			Choices: []openai.ChoiceDelta{{FinishReason: &finish}},
			Usage: &openai.Usage{
				PromptTokens:     30,
				CompletionTokens: 20,
				TotalTokens:      50,
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens: 10,
				},
			},
		},
	}

	for _, ch := range chunks {
		frames = append(frames, tr.TranslateChunk(ch)...)
	}
	frames = append(frames, tr.FinishFrames()...)
	assert.Nil(t, tr.FinishFrames())

	parsed := parseSSEFrames(t, frames)
	gotEvents := make([]string, 0, len(parsed))
	for i, p := range parsed {
		gotEvents = append(gotEvents, p.Event)
		assert.Equal(t, float64(i), p.Data["sequence_number"], "sequence_number must increment monotonically")
	}

	wantEvents := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_text.delta",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.delta",
		"response.reasoning_summary_text.done",
		"response.output_item.done",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	assert.Equal(t, wantEvents, gotEvents)

	// Inspect the final response.completed payload.
	var completed struct {
		Type     string            `json:"type"`
		Response ResponsesResponse `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(parsed[len(parsed)-1].Raw), &completed))
	assert.Equal(t, "response.completed", completed.Type)
	assert.Equal(t, "resp_stream_1", completed.Response.ID)
	assert.Equal(t, "completed", completed.Response.Status)
	assert.Equal(t, "Hello, world!\n\"ok\"", completed.Response.OutputText)
	require.Len(t, completed.Response.Output, 3)
	assert.Equal(t, "reasoning", completed.Response.Output[0].Type)
	assert.Equal(t, "message", completed.Response.Output[1].Type)
	assert.Equal(t, "function_call", completed.Response.Output[2].Type)
	assert.Equal(t, `{"q":"ogem"}`, completed.Response.Output[2].Arguments)
	require.NotNil(t, completed.Response.Usage)
	assert.Equal(t, int32(30), completed.Response.Usage.InputTokens)
	assert.Equal(t, int32(20), completed.Response.Usage.OutputTokens)
	assert.Equal(t, int32(50), completed.Response.Usage.TotalTokens)
	require.NotNil(t, completed.Response.Usage.InputTokensDetails)
	assert.Equal(t, int32(10), completed.Response.Usage.InputTokensDetails.CachedTokens)
}

func TestResponsesEdgeCases_NestedToolsLegacyFnAndUnindexedStreamTool(t *testing.T) {
	strict := true
	chatReq, err := ResponsesToChat(&ResponsesRequest{
		Model: "gpt-6.2-sol",
		Input: ResponsesItemsInput(
			ResponseInputItem{
				Role:    "tool",
				CallID:  "call_1",
				Content: ResponseInputTextContent("tool result"),
			},
		),
		Tools: []ResponseTool{
			{
				Type: "function",
				Function: &ResponseToolFunc{
					Name:        "nested_fn",
					Description: "Nested schema style",
					Parameters:  json.RawMessage(`{"type":"object"}`),
					Strict:      &strict,
				},
			},
		},
		ToolChoice: &ResponseToolChoice{
			Type: "function",
			Name: "nested_fn",
		},
	})
	require.NoError(t, err)
	require.Len(t, chatReq.Messages, 1)
	assert.Equal(t, "call_1", *chatReq.Messages[0].ToolCallId)
	require.Len(t, chatReq.Tools, 1)
	assert.Equal(t, "nested_fn", chatReq.Tools[0].Function.Name)
	require.NotNil(t, chatReq.ToolChoice.Struct)
	assert.Equal(t, "nested_fn", chatReq.ToolChoice.Struct.Function.Name)

	// ChatToResponses with legacy FunctionCall and existing resp_ prefix.
	legacyResp := ChatToResponses(&openai.ChatCompletionResponse{
		Id:    "resp_keep",
		Model: "gpt-6.2-sol",
		Choices: []openai.Choice{{
			Message: openai.Message{
				Role:         "assistant",
				FunctionCall: &openai.FunctionCall{Name: "old_fn", Arguments: `{"k":"v"}`},
			},
			FinishReason: "function_call",
		}},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 5},
	}, nil)
	assert.Equal(t, "resp_keep", legacyResp.ID)
	assert.Equal(t, int32(15), legacyResp.Usage.TotalTokens)
	require.Len(t, legacyResp.Output, 1)
	assert.Equal(t, "function_call", legacyResp.Output[0].Type)

	// ResponsesStreamTranslator with auto-generated ID, refusal delta, and unindexed tool deltas.
	tr := NewResponsesStreamTranslator("", "gpt-6.2-sol")
	var frames [][]byte
	frames = append(frames, tr.StartFrames()...)
	refusal := "refused"
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Refusal: &refusal}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{Function: &openai.FunctionCall{Name: "fn_a", Arguments: `{"a":`}}},
		}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			ToolCalls: []openai.ToolCallDelta{{Function: &openai.FunctionCall{Arguments: `1}`}}},
		}}},
	})...)
	frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{
			FunctionCall: &openai.FunctionCall{Name: "fn_legacy", Arguments: `{}`},
		}}},
	})...)
	frames = append(frames, tr.FinishFrames()...)

	parsed := parseSSEFrames(t, frames)
	var completed struct {
		Response ResponsesResponse `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(parsed[len(parsed)-1].Raw), &completed))
	assert.True(t, strings.HasPrefix(completed.Response.ID, "resp_"))
	assert.Equal(t, "refused", completed.Response.OutputText)
	require.Len(t, completed.Response.Output, 3)
}

func TestResponsesToChatWithHistory(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	t.Run("prepends prior turns cleanly without instructions", func(t *testing.T) {
		prior := []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: strPtr("Be concise.")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("What is 2+2?")}},
			{Role: "assistant", Content: &openai.MessageContent{String: strPtr("4")}},
		}
		req := &ResponsesRequest{
			Model:              "gpt-6.2-sol",
			PreviousResponseID: "resp_prev123",
			Input:              ResponsesTextInput("Multiply that by 3."),
		}

		chat, err := ResponsesToChatWithHistory(req, prior)
		require.NoError(t, err)
		require.Len(t, chat.Messages, 4)
		assert.Equal(t, "system", chat.Messages[0].Role)
		assert.Equal(t, "Be concise.", *chat.Messages[0].Content.String)
		assert.Equal(t, "user", chat.Messages[1].Role)
		assert.Equal(t, "What is 2+2?", *chat.Messages[1].Content.String)
		assert.Equal(t, "assistant", chat.Messages[2].Role)
		assert.Equal(t, "4", *chat.Messages[2].Content.String)
		assert.Equal(t, "user", chat.Messages[3].Role)
		assert.Equal(t, "Multiply that by 3.", *chat.Messages[3].Content.String)

		// Mutating returned chat messages must not mutate prior slice.
		*chat.Messages[1].Content.String = "mutated"
		assert.Equal(t, "What is 2+2?", *prior[1].Content.String)
	})

	t.Run("places new instructions at index 0 while preserving prior explicit system/developer messages", func(t *testing.T) {
		prior := []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: strPtr("Explicit system input message")}},
			{Role: "user", Content: &openai.MessageContent{String: strPtr("Hello")}},
			{Role: "assistant", Content: &openai.MessageContent{String: strPtr("Hi there")}},
		}
		req := &ResponsesRequest{
			Model:              "gpt-6.2-sol",
			PreviousResponseID: "resp_prev123",
			Instructions:       "Respond in French.",
			Input:              ResponsesTextInput("How are you?"),
		}

		chat, err := ResponsesToChatWithHistory(req, prior)
		require.NoError(t, err)
		require.Len(t, chat.Messages, 5)
		assert.Equal(t, "system", chat.Messages[0].Role)
		assert.Equal(t, "Respond in French.", *chat.Messages[0].Content.String)
		assert.Equal(t, "system", chat.Messages[1].Role)
		assert.Equal(t, "Explicit system input message", *chat.Messages[1].Content.String)
		assert.Equal(t, "user", chat.Messages[2].Role)
		assert.Equal(t, "Hello", *chat.Messages[2].Content.String)
		assert.Equal(t, "assistant", chat.Messages[3].Role)
		assert.Equal(t, "Hi there", *chat.Messages[3].Content.String)
		assert.Equal(t, "user", chat.Messages[4].Role)
		assert.Equal(t, "How are you?", *chat.Messages[4].Content.String)
	})

	t.Run("ResponsesInputMessages excludes top-level Instructions so turn 2 never replays turn 1 instructions", func(t *testing.T) {
		turn1Req := &ResponsesRequest{
			Model:        "gpt-6.2-sol",
			Instructions: "Turn 1 ephemeral instructions",
			Input:        ResponsesTextInput("Hi"),
		}
		turn1Durable, err := ResponsesInputMessages(turn1Req)
		require.NoError(t, err)
		require.Len(t, turn1Durable, 1)
		assert.Equal(t, "user", turn1Durable[0].Role)
		assert.Equal(t, "Hi", *turn1Durable[0].Content.String)

		// Persist durable input + assistant reply (without top-level Instructions).
		prior := append(turn1Durable, openai.Message{
			Role:    "assistant",
			Content: &openai.MessageContent{String: strPtr("Hello!")},
		})

		// Turn 2 omits Instructions -> Turn 1 instructions must NOT appear.
		turn2Req := &ResponsesRequest{
			Model:              "gpt-6.2-sol",
			PreviousResponseID: "resp_turn1",
			Input:              ResponsesTextInput("Next question"),
		}
		chat2, err := ResponsesToChatWithHistory(turn2Req, prior)
		require.NoError(t, err)
		require.Len(t, chat2.Messages, 3)
		for _, m := range chat2.Messages {
			if m.Content != nil && m.Content.String != nil {
				assert.NotContains(t, *m.Content.String, "Turn 1 ephemeral instructions")
			}
		}
	})

	t.Run("empty prior history delegates directly and invalid request fails closed", func(t *testing.T) {
		req := &ResponsesRequest{
			Model: "gpt-6.2-sol",
			Input: ResponsesTextInput("First turn"),
		}
		chat, err := ResponsesToChatWithHistory(req, nil)
		require.NoError(t, err)
		require.Len(t, chat.Messages, 1)

		_, err = ResponsesToChatWithHistory(nil, nil)
		assert.Error(t, err)
	})
}

func TestResponsesTextFormatAndToolChoice(t *testing.T) {
	t.Run("text.format translates text, json_object, and json_schema", func(t *testing.T) {
		var reqJSONSchema ResponsesRequest
		err := json.Unmarshal([]byte(`{
			"model": "gpt-6.2-sol",
			"input": "Extract user info",
			"text": {
				"format": {
					"type": "json_schema",
					"name": "user_profile",
					"schema": {"type": "object", "properties": {"name": {"type": "string"}}},
					"strict": true
				}
			}
		}`), &reqJSONSchema)
		require.NoError(t, err)
		chatReq, err := ResponsesToChat(&reqJSONSchema)
		require.NoError(t, err)
		require.NotNil(t, chatReq.ResponseFormat)
		assert.Equal(t, "json_schema", chatReq.ResponseFormat.Type)
		require.NotNil(t, chatReq.ResponseFormat.JsonSchema)
		assert.Equal(t, "user_profile", chatReq.ResponseFormat.JsonSchema.Name)
		require.NotNil(t, chatReq.ResponseFormat.JsonSchema.Strict)
		assert.True(t, *chatReq.ResponseFormat.JsonSchema.Strict)
		require.NotNil(t, chatReq.ResponseFormat.JsonSchema.Schema)

		for _, fmtType := range []string{"text", "json_object"} {
			chat, err := ResponsesToChat(&ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesTextInput("hi"),
				Text:  &ResponseTextConfig{Format: &ResponseTextFormat{Type: fmtType}},
			})
			require.NoError(t, err)
			require.NotNil(t, chat.ResponseFormat)
			assert.Equal(t, fmtType, chat.ResponseFormat.Type)
		}

		// Fail closed on unsupported text.format type or missing json_schema fields.
		for _, badFmt := range []*ResponseTextFormat{
			{Type: "xml"},
			{Type: "json_schema", Schema: json.RawMessage(`{"type":"object"}`)},
			{Type: "json_schema", Name: "missing_schema"},
			{Type: "json_schema", Name: "bad_schema", Schema: json.RawMessage(`"not-object"`)},
		} {
			_, err := ResponsesToChat(&ResponsesRequest{
				Model: "gpt-6.2-sol",
				Input: ResponsesTextInput("hi"),
				Text:  &ResponseTextConfig{Format: badFmt},
			})
			require.Error(t, err)
		}
	})

	t.Run("tool_choice accepts string modes, flat Responses object, and nested Chat object", func(t *testing.T) {
		for _, mode := range []string{"auto", "none", "required"} {
			var req ResponsesRequest
			err := json.Unmarshal([]byte(`{"model":"gpt-6.2-sol","input":"hi","tool_choice":"`+mode+`"}`), &req)
			require.NoError(t, err)
			chat, err := ResponsesToChat(&req)
			require.NoError(t, err)
			require.NotNil(t, chat.ToolChoice)
			require.NotNil(t, chat.ToolChoice.Value)
			assert.Equal(t, openai.ToolChoiceValue(mode), *chat.ToolChoice.Value)

			marshaled, err := json.Marshal(req.ToolChoice)
			require.NoError(t, err)
			assert.Equal(t, `"`+mode+`"`, string(marshaled))
		}

		// Flat Responses object: {"type":"function","name":"get_weather"}
		var flatReq ResponsesRequest
		err := json.Unmarshal([]byte(`{"model":"gpt-6.2-sol","input":"hi","tool_choice":{"type":"function","name":"get_weather"}}`), &flatReq)
		require.NoError(t, err)
		flatChat, err := ResponsesToChat(&flatReq)
		require.NoError(t, err)
		require.NotNil(t, flatChat.ToolChoice)
		require.NotNil(t, flatChat.ToolChoice.Struct)
		assert.Equal(t, "function", flatChat.ToolChoice.Struct.Type)
		assert.Equal(t, "get_weather", flatChat.ToolChoice.Struct.Function.Name)

		flatMarshaled, err := json.Marshal(flatReq.ToolChoice)
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"function","name":"get_weather"}`, string(flatMarshaled))

		// Nested Chat object: {"type":"function","function":{"name":"get_weather"}}
		var nestedReq ResponsesRequest
		err = json.Unmarshal([]byte(`{"model":"gpt-6.2-sol","input":"hi","tool_choice":{"type":"function","function":{"name":"get_weather"}}}`), &nestedReq)
		require.NoError(t, err)
		nestedChat, err := ResponsesToChat(&nestedReq)
		require.NoError(t, err)
		require.NotNil(t, nestedChat.ToolChoice.Struct)
		assert.Equal(t, "get_weather", nestedChat.ToolChoice.Struct.Function.Name)

		// Fail closed on unsupported modes/types or missing name.
		for _, badTC := range []string{
			`"bogus"`,
			`{"type":"file_search"}`,
			`{"type":"function"}`,
			`{"type":"function","function":{"name":"   "}}`,
			`123`,
		} {
			var req ResponsesRequest
			err := json.Unmarshal([]byte(`{"model":"gpt-6.2-sol","input":"hi","tool_choice":`+badTC+`}`), &req)
			require.Error(t, err, "badTC=%s", badTC)
		}
	})
}

func TestResponsesIncompleteDetailsAndStreamEvent(t *testing.T) {
	t.Run("non-streaming incomplete_details for length and content_filter", func(t *testing.T) {
		partial := "cut off"
		for _, tc := range []struct {
			finish string
			reason string
		}{
			{"length", "max_output_tokens"},
			{"content_filter", "content_filter"},
		} {
			resp := ChatToResponses(&openai.ChatCompletionResponse{
				Model: "gpt-6.2-sol",
				Choices: []openai.Choice{{
					Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &partial}},
					FinishReason: tc.finish,
				}},
			}, nil)
			assert.Equal(t, "incomplete", resp.Status)
			require.NotNil(t, resp.IncompleteDetails)
			assert.Equal(t, tc.reason, resp.IncompleteDetails.Reason)
		}
	})

	t.Run("streaming FinishFrames emits response.incomplete with incomplete_details", func(t *testing.T) {
		for _, tc := range []struct {
			finish string
			reason string
		}{
			{"length", "max_output_tokens"},
			{"content_filter", "content_filter"},
		} {
			tr := NewResponsesStreamTranslator("resp_inc_1", "gpt-6.2-sol")
			var frames [][]byte
			frames = append(frames, tr.StartFrames()...)
			part := "partial output"
			finish := tc.finish
			frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
				Choices: []openai.ChoiceDelta{{Delta: openai.MessageDelta{Content: &part}}},
			})...)
			frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
				Choices: []openai.ChoiceDelta{{FinishReason: &finish}},
			})...)
			frames = append(frames, tr.FinishFrames()...)

			parsed := parseSSEFrames(t, frames)
			last := parsed[len(parsed)-1]
			assert.Equal(t, "response.incomplete", last.Event)

			var ev struct {
				Type     string            `json:"type"`
				Response ResponsesResponse `json:"response"`
			}
			require.NoError(t, json.Unmarshal([]byte(last.Raw), &ev))
			assert.Equal(t, "response.incomplete", ev.Type)
			assert.Equal(t, "incomplete", ev.Response.Status)
			require.NotNil(t, ev.Response.IncompleteDetails)
			assert.Equal(t, tc.reason, ev.Response.IncompleteDetails.Reason)
		}
	})
}
