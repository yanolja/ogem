package protocol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func parseGeminiSSEFrames(t *testing.T, frames [][]byte) []GeminiGenerateContentResponse {
	t.Helper()
	parsed := make([]GeminiGenerateContentResponse, 0, len(frames))
	for i, raw := range frames {
		s := string(raw)
		require.Truef(t, strings.HasSuffix(s, "\n\n"), "frame %d missing SSE terminator: %q", i, s)
		body := strings.TrimSuffix(s, "\n\n")
		require.NotContainsf(t, body, "\n", "frame %d expected single data line without event prefix, got %q", i, s)
		require.Truef(t, strings.HasPrefix(body, "data: "), "frame %d missing data prefix: %q", i, body)

		dataJSON := strings.TrimPrefix(body, "data: ")
		require.Truef(t, json.Valid([]byte(dataJSON)), "frame %d invalid JSON: %s", i, dataJSON)

		var resp GeminiGenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(dataJSON), &resp))
		parsed = append(parsed, resp)
	}
	return parsed
}

func TestParseGeminiModelAction(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantModel  string
		wantAction string
		wantOK     bool
	}{
		{
			name:       "standard generateContent",
			path:       "/v1beta/models/gemini-3.8-flash:generateContent",
			wantModel:  "gemini-3.8-flash",
			wantAction: "generateContent",
			wantOK:     true,
		},
		{
			name:       "standard streamGenerateContent",
			path:       "/v1beta/models/gemini-4-carbon:streamGenerateContent",
			wantModel:  "gemini-4-carbon",
			wantAction: "streamGenerateContent",
			wantOK:     true,
		},
		{
			name:       "standard countTokens",
			path:       "/v1beta/models/claude-sonnet-5-5:countTokens",
			wantModel:  "claude-sonnet-5-5",
			wantAction: "countTokens",
			wantOK:     true,
		},
		{
			name:       "slash-qualified openai model generateContent",
			path:       "/v1beta/models/openai/gpt-6.2-sol:generateContent",
			wantModel:  "openai/gpt-6.2-sol",
			wantAction: "generateContent",
			wantOK:     true,
		},
		{
			name:       "slash-qualified openai model streamGenerateContent",
			path:       "/v1beta/models/openai/gpt-6.2-sol:streamGenerateContent",
			wantModel:  "openai/gpt-6.2-sol",
			wantAction: "streamGenerateContent",
			wantOK:     true,
		},
		{
			name:       "multi-slash model with colon tag",
			path:       "/v1beta/models/openrouter/anthropic/claude-sonnet-5-5:free:generateContent",
			wantModel:  "openrouter/anthropic/claude-sonnet-5-5:free",
			wantAction: "generateContent",
			wantOK:     true,
		},
		{
			name:   "wrong prefix v1",
			path:   "/v1/models/gemini-3.8-flash:generateContent",
			wantOK: false,
		},
		{
			name:   "empty path",
			path:   "",
			wantOK: false,
		},
		{
			name:   "prefix only",
			path:   "/v1beta/models/",
			wantOK: false,
		},
		{
			name:   "empty model",
			path:   "/v1beta/models/:generateContent",
			wantOK: false,
		},
		{
			name:   "empty action",
			path:   "/v1beta/models/gemini-3.8-flash:",
			wantOK: false,
		},
		{
			name:   "missing colon action",
			path:   "/v1beta/models/gemini-3.8-flash",
			wantOK: false,
		},
		{
			name:   "colon tag without valid action",
			path:   "/v1beta/models/ollama/gpt-6.2-sol:8b",
			wantOK: false,
		},
		{
			name:       "standard embedContent",
			path:       "/v1beta/models/gemini-embedding-001:embedContent",
			wantModel:  "gemini-embedding-001",
			wantAction: "embedContent",
			wantOK:     true,
		},
		{
			name:       "standard batchEmbedContents",
			path:       "/v1beta/models/gemini-embedding-001:batchEmbedContents",
			wantModel:  "gemini-embedding-001",
			wantAction: "batchEmbedContents",
			wantOK:     true,
		},
		{
			name:       "standard predict",
			path:       "/v1beta/models/imagen-4.0-generate-001:predict",
			wantModel:  "imagen-4.0-generate-001",
			wantAction: "predict",
			wantOK:     true,
		},
		{
			name:   "unsupported action",
			path:   "/v1beta/models/gemini-3.8-flash:unknownAction",
			wantOK: false,
		},
		{
			name:   "path traversal parent dir",
			path:   "/v1beta/models/../secret:generateContent",
			wantOK: false,
		},
		{
			name:   "path traversal nested",
			path:   "/v1beta/models/openai/../secret:generateContent",
			wantOK: false,
		},
		{
			name:   "path traversal double dots in model",
			path:   "/v1beta/models/gemini..flash:generateContent",
			wantOK: false,
		},
		{
			name:   "dot segment",
			path:   "/v1beta/models/./gemini-3.8-flash:generateContent",
			wantOK: false,
		},
		{
			name:   "nested dot segment",
			path:   "/v1beta/models/openai/./gpt-6.2-sol:generateContent",
			wantOK: false,
		},
		{
			name:   "leading slash in model",
			path:   "/v1beta/models//gemini-3.8-flash:generateContent",
			wantOK: false,
		},
		{
			name:   "trailing slash in model",
			path:   "/v1beta/models/openai/:generateContent",
			wantOK: false,
		},
		{
			name:   "double slash inside model",
			path:   "/v1beta/models/openai//gpt-6.2-sol:generateContent",
			wantOK: false,
		},
		{
			name:   "query string rejected in raw path",
			path:   "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
			wantOK: false,
		},
		{
			name:   "percent encoded traversal rejected",
			path:   "/v1beta/models/%2e%2e/secret:generateContent",
			wantOK: false,
		},
		{
			name:   "backslash rejected",
			path:   `/v1beta/models/openai\gpt-6.2-sol:generateContent`,
			wantOK: false,
		},
		{
			name:   "whitespace rejected",
			path:   "/v1beta/models/gemini 3.8:generateContent",
			wantOK: false,
		},
		{
			name:   "control byte rejected",
			path:   "/v1beta/models/gemini-3.8-flash\x00:generateContent",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, action, ok := ParseGeminiModelAction(tc.path)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantModel, model)
			assert.Equal(t, tc.wantAction, action)
		})
	}
}

func TestGeminiJSONWireCompatibility(t *testing.T) {
	rawReq := `{
		"systemInstruction": {
			"parts": [{"text": "You are a precise engineer."}]
		},
		"contents": [
			{
				"role": "user",
				"parts": [
					{"text": "Analyze this image"},
					{"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}},
					{"fileData": {"mimeType": "image/webp", "fileUri": "https://example.com/photo.webp"}}
				]
			}
		],
		"generationConfig": {
			"temperature": 0.4,
			"topP": 0.9,
			"topK": 40,
			"candidateCount": 1,
			"maxOutputTokens": 2048,
			"stopSequences": ["END"],
			"responseMimeType": "application/json",
			"responseSchema": {"type": "OBJECT", "properties": {"summary": {"type": "STRING"}}},
			"thinkingConfig": {"thinkingBudget": 4096, "includeThoughts": true}
		},
		"tools": [
			{
				"functionDeclarations": [
					{
						"name": "lookup_docs",
						"description": "Search API documentation",
						"parameters": {"type": "OBJECT", "properties": {"query": {"type": "STRING"}}}
					}
				]
			}
		],
		"toolConfig": {
			"functionCallingConfig": {
				"mode": "AUTO"
			}
		}
	}`

	var req GeminiGenerateContentRequest
	require.NoError(t, json.Unmarshal([]byte(rawReq), &req))
	require.NotNil(t, req.SystemInstruction)
	require.Len(t, req.Contents, 1)
	require.Len(t, req.Contents[0].Parts, 3)
	require.NotNil(t, req.Contents[0].Parts[1].InlineData)
	assert.Equal(t, "image/png", req.Contents[0].Parts[1].InlineData.MimeType)
	require.NotNil(t, req.Contents[0].Parts[2].FileData)
	assert.Equal(t, "https://example.com/photo.webp", req.Contents[0].Parts[2].FileData.FileURI)
	require.NotNil(t, req.GenerationConfig)
	require.NotNil(t, req.GenerationConfig.ThinkingConfig)
	require.NotNil(t, req.GenerationConfig.ThinkingConfig.IncludeThoughts)
	assert.True(t, *req.GenerationConfig.ThinkingConfig.IncludeThoughts)
	require.NotNil(t, req.GenerationConfig.ThinkingConfig.ThinkingBudget)
	assert.Equal(t, int32(4096), *req.GenerationConfig.ThinkingConfig.ThinkingBudget)

	modelList := GeminiModelListResponse{
		Models: []GeminiModelInfo{
			{
				Name:                       "models/gemini-3.8-flash",
				Version:                    "3.8",
				DisplayName:                "Gemini 3.8 Flash",
				Description:                "Fast multimodal frontier model",
				InputTokenLimit:            1048576,
				OutputTokenLimit:           65536,
				SupportedGenerationMethods: []string{"generateContent", "countTokens"},
			},
		},
	}
	encodedModels, err := json.Marshal(modelList)
	require.NoError(t, err)
	assert.Contains(t, string(encodedModels), `"name":"models/gemini-3.8-flash"`)
	assert.Contains(t, string(encodedModels), `"supportedGenerationMethods":["generateContent","countTokens"]`)
}

func TestGeminiToOpenAI_ValidConversions(t *testing.T) {
	temp := float32(0.25)
	topP := float32(0.95)
	topK := int32(32)
	candCount := int32(2)
	maxOut := int32(4096)
	thinkBudget := int32(8192)
	zeroBudget := int32(0)
	dynamicBudget := int32(-1)
	trueVal := true
	falseVal := false

	t.Run("system instruction, multimodal images, schema normalization, thinking, tools", func(t *testing.T) {
		req := &GeminiGenerateContentRequest{
			SystemInstruction: &GeminiContent{
				Parts: []GeminiPart{
					{Text: "Line 1"},
					{Text: "Line 2"},
				},
			},
			Contents: []GeminiContent{
				{
					Role: "user",
					Parts: []GeminiPart{
						{Text: "Compare both diagrams"},
						{InlineData: &GeminiBlob{MimeType: "image/jpeg", Data: "AAAA"}},
						{FileData: &GeminiFileData{MimeType: "image/png", FileURI: "https://cdn.example.com/chart.png"}},
					},
				},
			},
			GenerationConfig: &GeminiGenerationConfig{
				Temperature:      &temp,
				TopP:             &topP,
				TopK:             &topK,
				CandidateCount:   &candCount,
				MaxOutputTokens:  &maxOut,
				StopSequences:    []string{"STOP", "DONE"},
				ResponseMimeType: "application/json",
				ResponseSchema: json.RawMessage(`{
					"type": "OBJECT",
					"properties": {
						"title": {"type": "STRING"},
						"score": {"type": "NUMBER"},
						"count": {"type": "INTEGER"},
						"ok": {"type": "BOOLEAN"},
						"nullable": {"anyOf": [{"type": "OBJECT", "properties": {"inner": {"type": "STRING"}}, "nested": [{"type": "NUMBER"}]}, {"type": "NULL"}]},
						"items": {"type": "ARRAY", "items": {"type": "STRING"}},
						"matrix": {"type": "ARRAY", "items": [[{"type": "INTEGER"}]]},
						"type": {"type": "STRING"},
						"custom": {"type": "custom_kind"}
					}
				}`),
				ThinkingConfig: &GeminiThinkingConfig{
					ThinkingBudget:  &thinkBudget,
					IncludeThoughts: &trueVal,
				},
			},
			Tools: []GeminiTool{
				{},
				{
					FunctionDeclarations: []GeminiFunctionDeclaration{
						{
							Name:        "get_weather",
							Description: "Get weather forecast",
							Parameters:  json.RawMessage(`{"type":"OBJECT","properties":{"city":{"type":"STRING"}}}`),
						},
						{
							Name:                 "get_time",
							ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"tz": map[string]any{"type": "string"}}},
						},
					},
				},
			},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{
					Mode: "AUTO",
				},
			},
		}

		got, err := GeminiToOpenAI("models/gemini-3.8-flash", req)
		require.NoError(t, err)

		assert.Equal(t, "gemini-3.8-flash", got.Model)
		require.Len(t, got.Messages, 2)

		assert.Equal(t, "system", got.Messages[0].Role)
		require.NotNil(t, got.Messages[0].Content.String)
		assert.Equal(t, "Line 1\nLine 2", *got.Messages[0].Content.String)

		assert.Equal(t, "user", got.Messages[1].Role)
		require.Len(t, got.Messages[1].Content.Parts, 3)
		assert.Equal(t, "text", got.Messages[1].Content.Parts[0].Type)
		assert.Equal(t, "Compare both diagrams", got.Messages[1].Content.Parts[0].GetText())
		assert.Equal(t, "image_url", got.Messages[1].Content.Parts[1].Type)
		assert.Equal(t, "data:image/jpeg;base64,AAAA", got.Messages[1].Content.Parts[1].GetImageURL().URL)
		assert.Equal(t, "image_url", got.Messages[1].Content.Parts[2].Type)
		assert.Equal(t, "https://cdn.example.com/chart.png", got.Messages[1].Content.Parts[2].GetImageURL().URL)

		require.NotNil(t, got.Temperature)
		assert.InDelta(t, 0.25, *got.Temperature, 1e-6)
		require.NotNil(t, got.TopP)
		assert.InDelta(t, 0.95, *got.TopP, 1e-6)
		require.NotNil(t, got.CandidateCount)
		assert.Equal(t, int32(2), *got.CandidateCount)
		require.NotNil(t, got.MaxTokens)
		assert.Equal(t, int32(4096), *got.MaxTokens)
		require.NotNil(t, got.StopSequences)
		assert.Equal(t, []string{"STOP", "DONE"}, got.StopSequences.Sequences)

		require.NotNil(t, got.ResponseFormat)
		assert.Equal(t, "json_schema", got.ResponseFormat.Type)
		require.NotNil(t, got.ResponseFormat.JsonSchema)
		schemaJSON, err := json.Marshal(got.ResponseFormat.JsonSchema.Schema)
		require.NoError(t, err)
		assert.Contains(t, string(schemaJSON), `"type":"object"`)
		assert.Contains(t, string(schemaJSON), `"title":{"type":"string"}`)
		assert.Contains(t, string(schemaJSON), `"score":{"type":"number"}`)
		assert.Contains(t, string(schemaJSON), `"count":{"type":"integer"}`)
		assert.Contains(t, string(schemaJSON), `"ok":{"type":"boolean"}`)
		assert.Contains(t, string(schemaJSON), `"type":"null"`)
		assert.Contains(t, string(schemaJSON), `"type":"array"`)
		assert.Contains(t, string(schemaJSON), `"type":{"type":"string"}`)

		require.NotNil(t, got.Thinking)
		assert.Equal(t, "enabled", got.Thinking.Type)
		require.NotNil(t, got.Thinking.BudgetTokens)
		assert.Equal(t, int32(8192), *got.Thinking.BudgetTokens)

		require.Len(t, got.Tools, 2)
		assert.Equal(t, "get_weather", got.Tools[0].Function.Name)
		assert.Equal(t, "get_time", got.Tools[1].Function.Name)
		toolSchema, err := json.Marshal(got.Tools[0].Function.Parameters)
		require.NoError(t, err)
		assert.Contains(t, string(toolSchema), `"type":"object"`)

		require.NotNil(t, got.ToolChoice)
		require.NotNil(t, got.ToolChoice.Value)
		assert.Equal(t, openai.ToolChoiceAuto, *got.ToolChoice.Value)
	})

	t.Run("multi-turn parallel functionCall and functionResponse correlation", func(t *testing.T) {
		req := &GeminiGenerateContentRequest{
			Contents: []GeminiContent{
				{
					Parts: []GeminiPart{{Text: "Check weather in Seoul and Tokyo, and current KST time."}},
				},
				{
					Role: "model",
					Parts: []GeminiPart{
						{Text: "Need to check two cities and one timezone.", Thought: true},
						{Text: "Calling tools now."},
						{FunctionCall: &GeminiFunctionCall{Name: "get_weather", Args: json.RawMessage(`{ "city": "Seoul" }`)}},
						{FunctionCall: &GeminiFunctionCall{Name: "get_weather", Args: json.RawMessage(`{"city":"Tokyo"}`)}},
						{FunctionCall: &GeminiFunctionCall{Name: "get_time"}},
					},
				},
				{
					Role: "user",
					Parts: []GeminiPart{
						{FunctionResponse: &GeminiFunctionResponse{Name: "get_time", Response: json.RawMessage(`{"time":"12:00"}`)}},
						{FunctionResponse: &GeminiFunctionResponse{Name: "get_weather", Response: json.RawMessage(`{"temp":18}`)}},
						{FunctionResponse: &GeminiFunctionResponse{Name: "get_weather", Response: json.RawMessage(`{"temp":21}`)}},
						{Text: "Summarize briefly."},
					},
				},
				{
					Role: "function",
					Parts: []GeminiPart{
						{FunctionResponse: &GeminiFunctionResponse{Name: "orphan_fn", Response: nil}},
					},
				},
			},
		}

		got, err := GeminiToOpenAI("openai/gpt-6.2-sol", req)
		require.NoError(t, err)

		assert.Equal(t, "openai/gpt-6.2-sol", got.Model)
		require.Len(t, got.Messages, 7)

		// Turn 0: default user role
		assert.Equal(t, "user", got.Messages[0].Role)
		assert.Equal(t, "Check weather in Seoul and Tokyo, and current KST time.", *got.Messages[0].Content.String)

		// Turn 1: assistant with thought, text, and 3 deterministic tool calls
		assistant := got.Messages[1]
		assert.Equal(t, "assistant", assistant.Role)
		require.NotNil(t, assistant.ReasoningContent)
		assert.Equal(t, "Need to check two cities and one timezone.", *assistant.ReasoningContent)
		require.NotNil(t, assistant.Content.String)
		assert.Equal(t, "Calling tools now.", *assistant.Content.String)
		require.Len(t, assistant.ToolCalls, 3)
		assert.Equal(t, "call_get_weather_0", assistant.ToolCalls[0].Id)
		assert.Equal(t, `{"city":"Seoul"}`, assistant.ToolCalls[0].Function.Arguments)
		assert.Equal(t, "call_get_weather_1", assistant.ToolCalls[1].Id)
		assert.Equal(t, `{"city":"Tokyo"}`, assistant.ToolCalls[1].Function.Arguments)
		assert.Equal(t, "call_get_time_2", assistant.ToolCalls[2].Id)
		assert.Equal(t, `{}`, assistant.ToolCalls[2].Function.Arguments)

		// Turn 2: tool messages emitted before trailing user text, matched by name/FIFO
		assert.Equal(t, "tool", got.Messages[2].Role)
		assert.Equal(t, "call_get_time_2", *got.Messages[2].ToolCallId)
		assert.Equal(t, `{"time":"12:00"}`, *got.Messages[2].Content.String)

		assert.Equal(t, "tool", got.Messages[3].Role)
		assert.Equal(t, "call_get_weather_0", *got.Messages[3].ToolCallId)
		assert.Equal(t, `{"temp":18}`, *got.Messages[3].Content.String)

		assert.Equal(t, "tool", got.Messages[4].Role)
		assert.Equal(t, "call_get_weather_1", *got.Messages[4].ToolCallId)
		assert.Equal(t, `{"temp":21}`, *got.Messages[4].Content.String)

		assert.Equal(t, "user", got.Messages[5].Role)
		assert.Equal(t, "Summarize briefly.", *got.Messages[5].Content.String)

		// Turn 3: function role with orphan fallback ID and null response -> "{}"
		assert.Equal(t, "tool", got.Messages[6].Role)
		assert.Equal(t, "call_orphan_fn_3", *got.Messages[6].ToolCallId)
		assert.Equal(t, "{}", *got.Messages[6].Content.String)
	})

	t.Run("responseFormat, thinkingConfig, and toolConfig variants", func(t *testing.T) {
		// 1. json_object without schema + disabled thinking budget 0 + ToolConfig NONE
		got1, err := GeminiToOpenAI("gemini-4-carbon", &GeminiGenerateContentRequest{
			SystemInstruction: &GeminiContent{Parts: []GeminiPart{{Text: ""}}},
			Contents: []GeminiContent{
				{Role: "model", Parts: []GeminiPart{{Text: "a"}, {Text: "b"}}},
			},
			GenerationConfig: &GeminiGenerationConfig{
				ResponseMimeType: "application/json",
				ThinkingConfig:   &GeminiThinkingConfig{ThinkingBudget: &zeroBudget},
			},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{Mode: "NONE"},
			},
		})
		require.NoError(t, err)
		require.Len(t, got1.Messages, 1)
		require.Len(t, got1.Messages[0].Content.Parts, 2)
		assert.Equal(t, "json_object", got1.ResponseFormat.Type)
		assert.Equal(t, "disabled", got1.Thinking.Type)
		require.NotNil(t, got1.Thinking.BudgetTokens)
		assert.Equal(t, int32(0), *got1.Thinking.BudgetTokens)
		assert.Equal(t, openai.ToolChoiceNone, *got1.ToolChoice.Value)

		// 2. responseSchema without mimeType + dynamic budget -1 + ToolConfig ANY single function
		got2, err := GeminiToOpenAI("claude-sonnet-5-5", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{
				ResponseSchema: json.RawMessage(`{"type":"OBJECT"}`),
				ThinkingConfig: &GeminiThinkingConfig{ThinkingBudget: &dynamicBudget},
			},
			Tools: []GeminiTool{{
				FunctionDeclarations: []GeminiFunctionDeclaration{{Name: "search"}},
			}},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{
					Mode:                 "ANY",
					AllowedFunctionNames: []string{"search"},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "json_schema", got2.ResponseFormat.Type)
		assert.Equal(t, "enabled", got2.Thinking.Type)
		assert.Nil(t, got2.Thinking.BudgetTokens)
		require.NotNil(t, got2.ToolChoice.Struct)
		assert.Equal(t, "search", got2.ToolChoice.Struct.Function.Name)

		// 3. text/plain + IncludeThoughts true (nil budget) + ToolConfig ANY multiple allowed names filters tools
		got3, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{
				ResponseMimeType: "text/plain",
				ThinkingConfig:   &GeminiThinkingConfig{IncludeThoughts: &trueVal},
			},
			Tools: []GeminiTool{{
				FunctionDeclarations: []GeminiFunctionDeclaration{
					{Name: "alpha"},
					{Name: "beta"},
					{Name: "gamma"},
				},
			}},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{
					Mode:                 "ANY",
					AllowedFunctionNames: []string{"alpha", "gamma"},
				},
			},
		})
		require.NoError(t, err)
		assert.Nil(t, got3.ResponseFormat)
		assert.Equal(t, "enabled", got3.Thinking.Type)
		assert.Equal(t, openai.ToolChoiceRequired, *got3.ToolChoice.Value)
		require.Len(t, got3.Tools, 2)
		assert.Equal(t, "alpha", got3.Tools[0].Function.Name)
		assert.Equal(t, "gamma", got3.Tools[1].Function.Name)

		// 4. IncludeThoughts false (nil budget) does NOT disable thinking + ToolConfig MODE_UNSPECIFIED + ANY empty list
		got4, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{
				ThinkingConfig: &GeminiThinkingConfig{IncludeThoughts: &falseVal},
			},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{Mode: "MODE_UNSPECIFIED"},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, got4.Thinking)
		assert.Empty(t, got4.Thinking.Type)
		require.NotNil(t, got4.Thinking.IncludeThoughts)
		assert.False(t, *got4.Thinking.IncludeThoughts)
		assert.Nil(t, got4.ToolChoice)

		got5, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			ToolConfig: &GeminiToolConfig{
				FunctionCallingConfig: &GeminiFunctionCallingConfig{Mode: "ANY"},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, openai.ToolChoiceRequired, *got5.ToolChoice.Value)
	})
}

func TestGeminiToOpenAI_FailClosedValidation(t *testing.T) {
	negTopK := int32(-1)
	zeroCand := int32(0)
	negMaxOut := int32(-10)
	badBudget := int32(-2)

	validContents := []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hello"}}}}

	tests := []struct {
		name    string
		model   string
		req     *GeminiGenerateContentRequest
		wantErr string
	}{
		{
			name:    "nil request",
			model:   "gemini-3.8-flash",
			req:     nil,
			wantErr: "gemini request is required",
		},
		{
			name:    "empty model",
			model:   "   ",
			req:     &GeminiGenerateContentRequest{Contents: validContents},
			wantErr: "model is required",
		},
		{
			name:    "models prefix with empty name",
			model:   "models/",
			req:     &GeminiGenerateContentRequest{Contents: validContents},
			wantErr: "model is required",
		},
		{
			name:    "empty contents",
			model:   "gemini-3.8-flash",
			req:     &GeminiGenerateContentRequest{},
			wantErr: "contents must not be empty",
		},
		{
			name:  "systemInstruction non-text part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				SystemInstruction: &GeminiContent{
					Parts: []GeminiPart{{InlineData: &GeminiBlob{MimeType: "image/png", Data: "AA=="}}},
				},
				Contents: validContents,
			},
			wantErr: "only supports text parts",
		},
		{
			name:  "empty content parts",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "user", Parts: nil}},
			},
			wantErr: "parts must not be empty",
		},
		{
			name:  "unsupported role",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "system", Parts: []GeminiPart{{Text: "hi"}}}},
			},
			wantErr: "unsupported role",
		},
		{
			name:  "empty user part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{}}}},
			},
			wantErr: "has no content",
		},
		{
			name:  "ambiguous multi-field user part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role: "user",
					Parts: []GeminiPart{{
						Text:       "hello",
						InlineData: &GeminiBlob{MimeType: "image/png", Data: "AA=="},
					}},
				}},
			},
			wantErr: "must set exactly one content field",
		},
		{
			name:  "thought part in user content",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hmm", Thought: true}}}},
			},
			wantErr: "thought part is only valid in model content",
		},
		{
			name:  "functionCall in user content",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{FunctionCall: &GeminiFunctionCall{Name: "fn"}}},
				}},
			},
			wantErr: "functionCall is only valid in model content",
		},
		{
			name:  "function role with text part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "function", Parts: []GeminiPart{{Text: "bad"}}}},
			},
			wantErr: "function role only supports functionResponse parts",
		},
		{
			name:  "functionResponse missing name",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{FunctionResponse: &GeminiFunctionResponse{Response: json.RawMessage(`{}`)}}},
				}},
			},
			wantErr: "functionResponse requires name",
		},
		{
			name:  "functionResponse invalid JSON",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{FunctionResponse: &GeminiFunctionResponse{Name: "fn", Response: json.RawMessage(`{bad`)}}},
				}},
			},
			wantErr: "invalid JSON response",
		},
		{
			name:  "inlineData missing mimeType",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{InlineData: &GeminiBlob{Data: "AA=="}}},
				}},
			},
			wantErr: "inlineData requires mimeType",
		},
		{
			name:  "inlineData missing data",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{InlineData: &GeminiBlob{MimeType: "image/png"}}},
				}},
			},
			wantErr: "inlineData requires data",
		},
		{
			name:  "fileData missing fileUri",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "user",
					Parts: []GeminiPart{{FileData: &GeminiFileData{MimeType: "image/png"}}},
				}},
			},
			wantErr: "fileData requires fileUri",
		},
		{
			name:  "empty model part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "model", Parts: []GeminiPart{{}}}},
			},
			wantErr: "has no content",
		},
		{
			name:  "ambiguous multi-field model part",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role: "model",
					Parts: []GeminiPart{{
						Text:         "hi",
						FunctionCall: &GeminiFunctionCall{Name: "fn"},
					}},
				}},
			},
			wantErr: "must set exactly one content field",
		},
		{
			name:  "model functionCall missing name",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "model",
					Parts: []GeminiPart{{FunctionCall: &GeminiFunctionCall{Args: json.RawMessage(`{}`)}}},
				}},
			},
			wantErr: "functionCall requires name",
		},
		{
			name:  "model functionCall invalid JSON args",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "model",
					Parts: []GeminiPart{{FunctionCall: &GeminiFunctionCall{Name: "fn", Args: json.RawMessage(`not-json`)}}},
				}},
			},
			wantErr: "invalid JSON args",
		},
		{
			name:  "model functionCall non-object JSON args",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "model",
					Parts: []GeminiPart{{FunctionCall: &GeminiFunctionCall{Name: "fn", Args: json.RawMessage(`[1,2]`)}}},
				}},
			},
			wantErr: "expected JSON object",
		},
		{
			name:  "functionResponse in model content",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "model",
					Parts: []GeminiPart{{FunctionResponse: &GeminiFunctionResponse{Name: "fn", Response: json.RawMessage(`{}`)}}},
				}},
			},
			wantErr: "functionResponse is not valid in model content",
		},
		{
			name:  "fileData media part in model content",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{
					Role:  "model",
					Parts: []GeminiPart{{FileData: &GeminiFileData{MimeType: "image/png", FileURI: "https://example.com/a.png"}}},
				}},
			},
			wantErr: "unsupported media part in model content",
		},
		{
			name:  "negative topK",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents:         validContents,
				GenerationConfig: &GeminiGenerationConfig{TopK: &negTopK},
			},
			wantErr: "topK must be non-negative",
		},
		{
			name:  "non-positive candidateCount",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents:         validContents,
				GenerationConfig: &GeminiGenerationConfig{CandidateCount: &zeroCand},
			},
			wantErr: "candidateCount must be positive",
		},
		{
			name:  "negative maxOutputTokens",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents:         validContents,
				GenerationConfig: &GeminiGenerationConfig{MaxOutputTokens: &negMaxOut},
			},
			wantErr: "maxOutputTokens must be non-negative",
		},
		{
			name:  "text/plain with responseSchema",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				GenerationConfig: &GeminiGenerationConfig{
					ResponseMimeType: "text/plain",
					ResponseSchema:   json.RawMessage(`{"type":"OBJECT"}`),
				},
			},
			wantErr: "responseSchema requires responseMimeType application/json",
		},
		{
			name:  "unsupported responseMimeType",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				GenerationConfig: &GeminiGenerationConfig{
					ResponseMimeType: "application/xml",
				},
			},
			wantErr: "unsupported responseMimeType",
		},
		{
			name:  "invalid responseSchema with application/json",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				GenerationConfig: &GeminiGenerationConfig{
					ResponseMimeType: "application/json",
					ResponseSchema:   json.RawMessage(`[1,2]`),
				},
			},
			wantErr: "invalid responseSchema",
		},
		{
			name:  "invalid responseSchema with empty mimeType",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				GenerationConfig: &GeminiGenerationConfig{
					ResponseSchema: json.RawMessage(`{invalid`),
				},
			},
			wantErr: "invalid responseSchema",
		},
		{
			name:  "thinkingBudget below -1",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				GenerationConfig: &GeminiGenerationConfig{
					ThinkingConfig: &GeminiThinkingConfig{ThinkingBudget: &badBudget},
				},
			},
			wantErr: "thinkingBudget must be >= -1",
		},
		{
			name:  "tool declaration missing name",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				Tools: []GeminiTool{{
					FunctionDeclarations: []GeminiFunctionDeclaration{{Description: "no name"}},
				}},
			},
			wantErr: "name is required",
		},
		{
			name:  "tool declaration invalid schema",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				Tools: []GeminiTool{{
					FunctionDeclarations: []GeminiFunctionDeclaration{
						{Name: "bad_tool", Parameters: json.RawMessage(`"not-an-object"`)},
					},
				}},
			},
			wantErr: "invalid parameters schema",
		},
		{
			name:  "unsupported functionCallingConfig mode",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				ToolConfig: &GeminiToolConfig{
					FunctionCallingConfig: &GeminiFunctionCallingConfig{Mode: "BOGUS"},
				},
			},
			wantErr: "unsupported functionCallingConfig mode",
		},
		{
			name:  "ANY mode single empty allowed function name",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				ToolConfig: &GeminiToolConfig{
					FunctionCallingConfig: &GeminiFunctionCallingConfig{
						Mode:                 "ANY",
						AllowedFunctionNames: []string{"   "},
					},
				},
			},
			wantErr: "allowedFunctionNames must not contain empty names",
		},
		{
			name:  "ANY mode multiple allowed names with empty entry",
			model: "gemini-3.8-flash",
			req: &GeminiGenerateContentRequest{
				Contents: validContents,
				ToolConfig: &GeminiToolConfig{
					FunctionCallingConfig: &GeminiFunctionCallingConfig{
						Mode:                 "ANY",
						AllowedFunctionNames: []string{"valid_fn", ""},
					},
				},
			},
			wantErr: "allowedFunctionNames must not contain empty names",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GeminiToOpenAI(tc.model, tc.req)
			require.Error(t, err)
			assert.Nil(t, got)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestOpenAIToGemini(t *testing.T) {
	t.Run("nil response returns safe empty envelope", func(t *testing.T) {
		got := OpenAIToGemini(nil, "gemini-3.8-flash")
		require.NotNil(t, got)
		assert.Empty(t, got.Candidates)
		assert.Equal(t, "gemini-3.8-flash", got.ModelVersion)
		assert.Nil(t, got.UsageMetadata)
	})

	t.Run("reasoning, text, tool calls, cached and thoughts usage", func(t *testing.T) {
		reasoning := "First check the temperature."
		content := "Looking up the forecast."
		resp := &openai.ChatCompletionResponse{
			Id:    "chatcmpl-123",
			Model: "gpt-6.2-sol",
			Choices: []openai.Choice{
				{
					Index:        0,
					FinishReason: "tool_calls",
					Message: openai.Message{
						Role:             "assistant",
						ReasoningContent: &reasoning,
						Content:          &openai.MessageContent{String: &content},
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
									Name:      "ping",
									Arguments: "not-json",
								},
							},
						},
					},
				},
			},
			Usage: openai.Usage{
				PromptTokens:     120,
				CompletionTokens: 45,
				TotalTokens:      0, // tests auto-sum fallback
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens: 80,
				},
				CompletionTokensDetails: &openai.CompletionTokensDetails{
					ReasoningTokens: 18,
				},
			},
		}

		got := OpenAIToGemini(resp, "")
		require.NotNil(t, got)
		assert.Equal(t, "gpt-6.2-sol", got.ModelVersion)
		require.Len(t, got.Candidates, 1)

		cand := got.Candidates[0]
		assert.Equal(t, int32(0), cand.Index)
		assert.Equal(t, "STOP", cand.FinishReason)
		require.NotNil(t, cand.Content)
		assert.Equal(t, "model", cand.Content.Role)
		require.Len(t, cand.Content.Parts, 4)

		assert.True(t, cand.Content.Parts[0].Thought)
		assert.Equal(t, "First check the temperature.", cand.Content.Parts[0].Text)

		assert.False(t, cand.Content.Parts[1].Thought)
		assert.Equal(t, "Looking up the forecast.", cand.Content.Parts[1].Text)

		require.NotNil(t, cand.Content.Parts[2].FunctionCall)
		assert.Equal(t, "get_weather", cand.Content.Parts[2].FunctionCall.Name)
		assert.JSONEq(t, `{"city":"Seoul"}`, string(cand.Content.Parts[2].FunctionCall.Args))

		require.NotNil(t, cand.Content.Parts[3].FunctionCall)
		assert.Equal(t, "ping", cand.Content.Parts[3].FunctionCall.Name)
		assert.JSONEq(t, `{}`, string(cand.Content.Parts[3].FunctionCall.Args))

		require.NotNil(t, got.UsageMetadata)
		assert.Equal(t, int32(120), got.UsageMetadata.PromptTokenCount)
		assert.Equal(t, int32(45), got.UsageMetadata.CandidatesTokenCount)
		assert.Equal(t, int32(165), got.UsageMetadata.TotalTokenCount)
		assert.Equal(t, int32(80), got.UsageMetadata.CachedContentTokenCount)
		assert.Equal(t, int32(18), got.UsageMetadata.ThoughtsTokenCount)
	})

	t.Run("legacy function_call and finish reason mapping", func(t *testing.T) {
		finishCases := []struct {
			openaiReason string
			geminiReason string
		}{
			{"stop", "STOP"},
			{"length", "MAX_TOKENS"},
			{"content_filter", "SAFETY"},
			{"tool_calls", "STOP"},
			{"function_call", "STOP"},
			{"recitation", "RECITATION"},
			{"", "STOP"},
			{"unexpected_reason", "OTHER"},
		}

		for _, fc := range finishCases {
			resp := &openai.ChatCompletionResponse{
				Model: "gemini-4-carbon",
				Choices: []openai.Choice{
					{
						Index:        0,
						FinishReason: fc.openaiReason,
						Message: openai.Message{
							Role: "assistant",
							FunctionCall: &openai.FunctionCall{
								Name:      "legacy_fn",
								Arguments: `{"k":"v"}`,
							},
						},
					},
				},
			}
			got := OpenAIToGemini(resp, "gemini-4-carbon")
			require.Len(t, got.Candidates, 1)
			assert.Equal(t, fc.geminiReason, got.Candidates[0].FinishReason)
			require.Len(t, got.Candidates[0].Content.Parts, 1)
			require.NotNil(t, got.Candidates[0].Content.Parts[0].FunctionCall)
			assert.Equal(t, "legacy_fn", got.Candidates[0].Content.Parts[0].FunctionCall.Name)
		}
	})
}

func TestGeminiStreamTranslator(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	i32Ptr := func(v int32) *int32 { return &v }

	t.Run("full SSE stream with thoughts, text, refusal, buffered tool calls, finish, usage", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-3.8-flash")

		var allFrames [][]byte
		// Nil chunk and role-only chunk produce nothing
		assert.Nil(t, tr.TranslateChunk(nil))
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Model:   "gemini-3.8-flash",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Role: strPtr("assistant")}}},
		}))

		// Reasoning thought delta
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{ReasoningContent: strPtr("Step 1. ")}}},
		})...)

		// Text delta + refusal delta
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr("Hello ")}}},
		})...)
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Refusal: strPtr("note")}}},
		})...)

		// Buffered tool call 0 across 3 chunks: must stay buffered until complete JSON object
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Id:       strPtr("call_0"),
						Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":`},
					}},
				},
			}},
		}))
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Function: &openai.FunctionCall{Arguments: ` "Seo`},
					}},
				},
			}},
		}))
		// Final closing brace completes JSON -> emits immediately
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Function: &openai.FunctionCall{Arguments: `ul"}`},
					}},
				},
			}},
		})...)
		// Trailing empty delta for already-emitted index 0 is ignored
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Function: &openai.FunctionCall{Arguments: ""},
					}},
				},
			}},
		}))

		// Finish reason chunk
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index:        0,
				FinishReason: strPtr("tool_calls"),
			}},
		})...)

		// Trailing OpenAI include_usage chunk (empty Choices)
		allFrames = append(allFrames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Usage: &openai.Usage{
				PromptTokens:     50,
				CompletionTokens: 25,
				TotalTokens:      75,
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens: 10,
				},
				CompletionTokensDetails: &openai.CompletionTokensDetails{
					ReasoningTokens: 7,
				},
			},
		})...)

		// FinishFrames should emit nothing extra since finish + usage were already sent
		assert.Nil(t, tr.FinishFrames())
		// Idempotent second call
		assert.Nil(t, tr.FinishFrames())
		// Subsequent chunks after FinishFrames are ignored
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr("late")}}},
		}))

		parsed := parseGeminiSSEFrames(t, allFrames)
		require.Len(t, parsed, 6)

		// Frame 0: thought
		assert.Equal(t, "gemini-3.8-flash", parsed[0].ModelVersion)
		require.Len(t, parsed[0].Candidates, 1)
		assert.True(t, parsed[0].Candidates[0].Content.Parts[0].Thought)
		assert.Equal(t, "Step 1. ", parsed[0].Candidates[0].Content.Parts[0].Text)

		// Frame 1: text
		assert.False(t, parsed[1].Candidates[0].Content.Parts[0].Thought)
		assert.Equal(t, "Hello ", parsed[1].Candidates[0].Content.Parts[0].Text)

		// Frame 2: refusal text
		assert.Equal(t, "note", parsed[2].Candidates[0].Content.Parts[0].Text)

		// Frame 3: completed tool call
		require.NotNil(t, parsed[3].Candidates[0].Content.Parts[0].FunctionCall)
		assert.Equal(t, "get_weather", parsed[3].Candidates[0].Content.Parts[0].FunctionCall.Name)
		assert.JSONEq(t, `{"city":"Seoul"}`, string(parsed[3].Candidates[0].Content.Parts[0].FunctionCall.Args))

		// Frame 4: finish reason
		assert.Equal(t, "STOP", parsed[4].Candidates[0].FinishReason)

		// Frame 5: usage metadata
		require.NotNil(t, parsed[5].UsageMetadata)
		assert.Equal(t, int32(50), parsed[5].UsageMetadata.PromptTokenCount)
		assert.Equal(t, int32(25), parsed[5].UsageMetadata.CandidatesTokenCount)
		assert.Equal(t, int32(75), parsed[5].UsageMetadata.TotalTokenCount)
		assert.Equal(t, int32(10), parsed[5].UsageMetadata.CachedContentTokenCount)
		assert.Equal(t, int32(7), parsed[5].UsageMetadata.ThoughtsTokenCount)
	})

	t.Run("zero-arg and incomplete tool calls flushed on FinishFrames idempotently", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("")

		// Model captured from chunk when constructor got empty string; index omitted
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Model: "claude-sonnet-5-5",
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Id:       strPtr("call_a"),
						Function: &openai.FunctionCall{Name: "get_time", Arguments: ""},
					}},
				},
			}},
		}))
		// Follow-up delta with nil index and no name attaches to activeToolIdx
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Function: &openai.FunctionCall{Arguments: `{"tz":`},
					}},
				},
			}},
		}))

		// FinishFrames flushes the incomplete tool call with normalized "{}" + STOP
		finishFrames := tr.FinishFrames()
		require.Len(t, finishFrames, 1)
		assert.Nil(t, tr.FinishFrames())

		parsed := parseGeminiSSEFrames(t, finishFrames)
		require.Len(t, parsed, 1)
		assert.Equal(t, "claude-sonnet-5-5", parsed[0].ModelVersion)
		require.Len(t, parsed[0].Candidates, 1)
		assert.Equal(t, "STOP", parsed[0].Candidates[0].FinishReason)
		require.Len(t, parsed[0].Candidates[0].Content.Parts, 1)
		fc := parsed[0].Candidates[0].Content.Parts[0].FunctionCall
		require.NotNil(t, fc)
		assert.Equal(t, "get_time", fc.Name)
		assert.JSONEq(t, `{}`, string(fc.Args))
	})

	t.Run("legacy delta.FunctionCall and finish with inline usage", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-4-carbon")

		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					FunctionCall: &openai.FunctionCall{Name: "legacy_tool", Arguments: `{"x":`},
				},
			}},
		}))

		frames := tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					FunctionCall: &openai.FunctionCall{Arguments: `42}`},
				},
				FinishReason: strPtr("length"),
			}},
			Usage: &openai.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		})
		require.Len(t, frames, 1)
		assert.Nil(t, tr.FinishFrames())

		parsed := parseGeminiSSEFrames(t, frames)
		require.Len(t, parsed, 1)
		assert.Equal(t, "MAX_TOKENS", parsed[0].Candidates[0].FinishReason)
		require.NotNil(t, parsed[0].Candidates[0].Content.Parts[0].FunctionCall)
		assert.Equal(t, "legacy_tool", parsed[0].Candidates[0].Content.Parts[0].FunctionCall.Name)
		assert.JSONEq(t, `{"x":42}`, string(parsed[0].Candidates[0].Content.Parts[0].FunctionCall.Args))
		require.NotNil(t, parsed[0].UsageMetadata)
		assert.Equal(t, int32(15), parsed[0].UsageMetadata.TotalTokenCount)
	})

	t.Run("empty stream FinishFrames emits single STOP", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-3.8-flash")
		// Empty choices without usage produces nothing
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{}))
		frames := tr.FinishFrames()
		require.Len(t, frames, 1)
		assert.Nil(t, tr.FinishFrames())

		parsed := parseGeminiSSEFrames(t, frames)
		require.Len(t, parsed, 1)
		require.Len(t, parsed[0].Candidates, 1)
		assert.Equal(t, "STOP", parsed[0].Candidates[0].FinishReason)
		assert.Nil(t, parsed[0].Candidates[0].Content)
	})

	t.Run("args arriving before function name and invalid brace fragment stay buffered", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-3.8-flash")

		// Args arrive before name is populated -> stays buffered
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Function: &openai.FunctionCall{Arguments: `{"a":1}`},
					}},
				},
			}},
		}))
		// Name arrives on next chunk -> now complete and emitted
		frames := tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(0),
						Function: &openai.FunctionCall{Name: "late_named_fn"},
					}},
				},
			}},
		})
		require.Len(t, frames, 1)
		parsed := parseGeminiSSEFrames(t, frames)
		require.NotNil(t, parsed[0].Candidates[0].Content.Parts[0].FunctionCall)
		assert.Equal(t, "late_named_fn", parsed[0].Candidates[0].Content.Parts[0].FunctionCall.Name)
		assert.JSONEq(t, `{"a":1}`, string(parsed[0].Candidates[0].Content.Parts[0].FunctionCall.Args))

		// Second tool call has invalid JSON inside braces -> stays buffered until FinishFrames normalizes to {}
		assert.Nil(t, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    i32Ptr(1),
						Function: &openai.FunctionCall{Name: "broken_json_fn", Arguments: `{bad}`},
					}},
				},
			}},
		}))
		fin := tr.FinishFrames()
		require.Len(t, fin, 1)
		finParsed := parseGeminiSSEFrames(t, fin)
		require.Len(t, finParsed[0].Candidates[0].Content.Parts, 1)
		assert.Equal(t, "broken_json_fn", finParsed[0].Candidates[0].Content.Parts[0].FunctionCall.Name)
		assert.JSONEq(t, `{}`, string(finParsed[0].Candidates[0].Content.Parts[0].FunctionCall.Args))
	})
}

func TestGeminiCountTokens(t *testing.T) {
	t.Run("top-level contents, systemInstruction, and tools", func(t *testing.T) {
		shortResp, err := GeminiCountTokens("gemini-3.8-flash", &GeminiCountTokensRequest{
			Contents: []GeminiContent{
				{Role: "user", Parts: []GeminiPart{{Text: "Hello"}}},
			},
		})
		require.NoError(t, err)
		assert.Greater(t, shortResp.TotalTokens, 0)

		longResp, err := GeminiCountTokens("gemini-3.8-flash", &GeminiCountTokensRequest{
			SystemInstruction: &GeminiContent{
				Parts: []GeminiPart{{Text: "You are a helpful architecture reviewer."}},
			},
			Contents: []GeminiContent{
				{Role: "user", Parts: []GeminiPart{{Text: "Please review this distributed proxy gateway design in detail."}}},
			},
			Tools: []GeminiTool{{
				FunctionDeclarations: []GeminiFunctionDeclaration{
					{
						Name:        "fetch_spec",
						Description: "Fetch system design specification",
						Parameters:  json.RawMessage(`{"type":"OBJECT","properties":{"doc_id":{"type":"STRING"}}}`),
					},
				},
			}},
		})
		require.NoError(t, err)
		assert.Greater(t, longResp.TotalTokens, shortResp.TotalTokens)
	})

	t.Run("nested generateContentRequest with model fallback", func(t *testing.T) {
		resp, err := GeminiCountTokens("", &GeminiCountTokensRequest{
			GenerateContentRequest: &GeminiGenerateContentRequest{
				Model: "models/gemini-4-carbon",
				Contents: []GeminiContent{
					{Role: "user", Parts: []GeminiPart{{Text: "Count tokens via nested generateContentRequest."}}},
				},
			},
		})
		require.NoError(t, err)
		assert.Greater(t, resp.TotalTokens, 0)
	})

	t.Run("fail-closed validation", func(t *testing.T) {
		_, err := GeminiCountTokens("gemini-3.8-flash", nil)
		require.Error(t, err)

		_, err = GeminiCountTokens("", &GeminiCountTokensRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
		})
		require.Error(t, err)

		_, err = GeminiCountTokens("gemini-3.8-flash", &GeminiCountTokensRequest{})
		require.Error(t, err)
	})
}

func TestWriteGeminiError(t *testing.T) {
	tests := []struct {
		name           string
		statusCode     int
		status         string
		message        string
		wantHTTPStatus int
		wantRPCStatus  string
	}{
		{
			name:           "explicit status preserved",
			statusCode:     http.StatusBadRequest,
			status:         "FAILED_PRECONDITION",
			message:        "Quota billing not enabled",
			wantHTTPStatus: http.StatusBadRequest,
			wantRPCStatus:  "FAILED_PRECONDITION",
		},
		{
			name:           "default 400",
			statusCode:     http.StatusBadRequest,
			message:        "bad input",
			wantHTTPStatus: http.StatusBadRequest,
			wantRPCStatus:  "INVALID_ARGUMENT",
		},
		{
			name:           "default 401",
			statusCode:     http.StatusUnauthorized,
			message:        "invalid api key",
			wantHTTPStatus: http.StatusUnauthorized,
			wantRPCStatus:  "UNAUTHENTICATED",
		},
		{
			name:           "default 403",
			statusCode:     http.StatusForbidden,
			message:        "access denied",
			wantHTTPStatus: http.StatusForbidden,
			wantRPCStatus:  "PERMISSION_DENIED",
		},
		{
			name:           "default 404",
			statusCode:     http.StatusNotFound,
			message:        "model not found",
			wantHTTPStatus: http.StatusNotFound,
			wantRPCStatus:  "NOT_FOUND",
		},
		{
			name:           "default 408",
			statusCode:     http.StatusRequestTimeout,
			message:        "timeout",
			wantHTTPStatus: http.StatusRequestTimeout,
			wantRPCStatus:  "DEADLINE_EXCEEDED",
		},
		{
			name:           "default 409",
			statusCode:     http.StatusConflict,
			message:        "conflict",
			wantHTTPStatus: http.StatusConflict,
			wantRPCStatus:  "ABORTED",
		},
		{
			name:           "default 429",
			statusCode:     http.StatusTooManyRequests,
			message:        "rate limited",
			wantHTTPStatus: http.StatusTooManyRequests,
			wantRPCStatus:  "RESOURCE_EXHAUSTED",
		},
		{
			name:           "default 501",
			statusCode:     http.StatusNotImplemented,
			message:        "not implemented",
			wantHTTPStatus: http.StatusNotImplemented,
			wantRPCStatus:  "UNIMPLEMENTED",
		},
		{
			name:           "default 503",
			statusCode:     http.StatusServiceUnavailable,
			message:        "upstream unavailable",
			wantHTTPStatus: http.StatusServiceUnavailable,
			wantRPCStatus:  "UNAVAILABLE",
		},
		{
			name:           "default 504",
			statusCode:     http.StatusGatewayTimeout,
			message:        "gateway timeout",
			wantHTTPStatus: http.StatusGatewayTimeout,
			wantRPCStatus:  "DEADLINE_EXCEEDED",
		},
		{
			name:           "default 500",
			statusCode:     http.StatusInternalServerError,
			message:        "internal error",
			wantHTTPStatus: http.StatusInternalServerError,
			wantRPCStatus:  "INTERNAL",
		},
		{
			name:           "fallback 4xx",
			statusCode:     http.StatusTeapot,
			message:        "client error",
			wantHTTPStatus: http.StatusTeapot,
			wantRPCStatus:  "INVALID_ARGUMENT",
		},
		{
			name:           "non-positive status defaults to 500",
			statusCode:     0,
			message:        "unknown error",
			wantHTTPStatus: http.StatusInternalServerError,
			wantRPCStatus:  "INTERNAL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteGeminiError(rec, tc.statusCode, tc.status, tc.message)

			assert.Equal(t, tc.wantHTTPStatus, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

			var env GeminiErrorEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, tc.wantHTTPStatus, env.Error.Code)
			assert.Equal(t, tc.wantRPCStatus, env.Error.Status)
			assert.Equal(t, tc.message, env.Error.Message)
		})
	}
}

func TestGeminiSafetySettingsAndThoughtSignatures(t *testing.T) {
	t.Run("safetySettings forwarded and validated fail-closed", func(t *testing.T) {
		var req GeminiGenerateContentRequest
		err := json.Unmarshal([]byte(`{
			"contents": [{"role": "user", "parts": [{"text": "Hello"}]}],
			"safetySettings": [
				{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_ONLY_HIGH"},
				{"category": "HARM_CATEGORY_DANGEROUS_CONTENT", "threshold": "BLOCK_MEDIUM_AND_ABOVE"}
			]
		}`), &req)
		require.NoError(t, err)

		chatReq, err := GeminiToOpenAI("gemini-3.8-flash", &req)
		require.NoError(t, err)
		require.Len(t, chatReq.SafetySettings, 2)
		assert.Equal(t, "HARM_CATEGORY_HATE_SPEECH", chatReq.SafetySettings[0].Category)
		assert.Equal(t, "BLOCK_ONLY_HIGH", chatReq.SafetySettings[0].Threshold)
		assert.Equal(t, "HARM_CATEGORY_DANGEROUS_CONTENT", chatReq.SafetySettings[1].Category)
		assert.Equal(t, "BLOCK_MEDIUM_AND_ABOVE", chatReq.SafetySettings[1].Threshold)

		// Missing category or threshold fails closed.
		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents:       []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			SafetySettings: []GeminiSafetySetting{{Category: "", Threshold: "BLOCK_NONE"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "category is required")

		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents:       []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			SafetySettings: []GeminiSafetySetting{{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "   "}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "threshold is required")
	})

	t.Run("thoughtSignature preserved through GeminiToOpenAI and OpenAIToGemini", func(t *testing.T) {
		var req GeminiGenerateContentRequest
		err := json.Unmarshal([]byte(`{
			"contents": [
				{"role": "user", "parts": [{"text": "Check weather in Seoul"}]},
				{"role": "model", "parts": [
					{"text": "Let me look that up.", "thought": true},
					{"text": "Checking now.", "thoughtSignature": "sig_text_part_1"},
					{"functionCall": {"name": "get_weather", "args": {"city": "Seoul"}}, "thoughtSignature": "sig_fc_part_2"}
				]},
				{"role": "function", "parts": [
					{"functionResponse": {"name": "get_weather", "response": {"temp_c": 22}}}
				]}
			]
		}`), &req)
		require.NoError(t, err)

		chatReq, err := GeminiToOpenAI("gemini-3.8-flash", &req)
		require.NoError(t, err)
		require.Len(t, chatReq.Messages, 3)

		modelMsg := chatReq.Messages[1]
		require.NotNil(t, modelMsg.Content)
		require.Len(t, modelMsg.Content.Parts, 1)
		assert.Equal(t, "Checking now.", modelMsg.Content.Parts[0].GetText())
		assert.Equal(t, "sig_text_part_1", modelMsg.Content.Parts[0].ThoughtSignature)

		require.Len(t, modelMsg.ToolCalls, 1)
		assert.Equal(t, "get_weather", modelMsg.ToolCalls[0].Function.Name)
		assert.Equal(t, "sig_fc_part_2", modelMsg.ToolCalls[0].ThoughtSignature)

		// Round-trip back via OpenAIToGemini preserves both signatures.
		gemResp := OpenAIToGemini(&openai.ChatCompletionResponse{
			Model: "gemini-3.8-flash",
			Choices: []openai.Choice{{
				Index:        0,
				Message:      modelMsg,
				FinishReason: "tool_calls",
			}},
		}, "gemini-3.8-flash")
		require.Len(t, gemResp.Candidates, 1)
		parts := gemResp.Candidates[0].Content.Parts
		require.Len(t, parts, 3)
		assert.True(t, parts[0].Thought)
		assert.Equal(t, "Checking now.", parts[1].Text)
		assert.Equal(t, "sig_text_part_1", parts[1].ThoughtSignature)
		require.NotNil(t, parts[2].FunctionCall)
		assert.Equal(t, "sig_fc_part_2", parts[2].ThoughtSignature)
	})

	t.Run("thoughtSignature preserved through GeminiStreamTranslator", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-3.8-flash")
		textDelta := "Answer"
		textSig := "sig_stream_text"
		tcIdx := int32(0)
		finish := "tool_calls"

		var frames [][]byte
		frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					Content:          &textDelta,
					ThoughtSignature: &textSig,
				},
			}},
		})...)
		frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:            &tcIdx,
						Function:         &openai.FunctionCall{Name: "lookup", Arguments: `{"id":`},
						ThoughtSignature: "sig_stream_tool",
					}},
				},
			}},
		})...)
		frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{{
				Index: 0,
				Delta: openai.MessageDelta{
					ToolCalls: []openai.ToolCallDelta{{
						Index:    &tcIdx,
						Function: &openai.FunctionCall{Arguments: `42}`},
					}},
				},
				FinishReason: &finish,
			}},
		})...)
		frames = append(frames, tr.FinishFrames()...)

		parsed := parseGeminiSSEFrames(t, frames)
		require.Len(t, parsed, 2)
		assert.Equal(t, "Answer", parsed[0].Candidates[0].Content.Parts[0].Text)
		assert.Equal(t, "sig_stream_text", parsed[0].Candidates[0].Content.Parts[0].ThoughtSignature)

		require.NotNil(t, parsed[1].Candidates[0].Content.Parts[0].FunctionCall)
		assert.Equal(t, "lookup", parsed[1].Candidates[0].Content.Parts[0].FunctionCall.Name)
		assert.Equal(t, "sig_stream_tool", parsed[1].Candidates[0].Content.Parts[0].ThoughtSignature)
	})
}

func TestGeminiWaveA2_ProtoJSONThinkingEndpointsAndStreaming(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	i32Ptr := func(v int32) *int32 { return &v }
	strPtr := func(s string) *string { return &s }

	t.Run("ProtoJSON snake_case unmarshaling preserves user map keys untouched", func(t *testing.T) {
		raw := `{
			"system_instruction": {"parts": [{"text": "Be precise."}]},
			"contents": [
				{
					"role": "user",
					"parts": [
						{"text": "Analyze this image"},
						{"inline_data": {"mime_type": "image/png", "data": "iVBORw0KGgo="}},
						{"file_data": {"mime_type": "image/jpeg", "file_uri": "https://example.com/pic.jpg"}}
					]
				},
				{
					"role": "model",
					"parts": [
						{"thought": true, "text": "Checking.", "thought_signature": "sig_snake_1"},
						{"function_call": {"id": "fc_1", "name": "lookup_user", "args": {"user_id": "u_42", "snake_arg": true}}, "thought_signature": "sig_snake_2"}
					]
				},
				{
					"role": "function",
					"parts": [
						{"function_response": {"id": "fc_1", "name": "lookup_user", "response": {"account_status": "active", "nested_key": 1}}}
					]
				}
			],
			"generation_config": {
				"temperature": 0.4,
				"top_p": 0.9,
				"top_k": 32,
				"max_output_tokens": 512,
				"stop_sequences": ["END"],
				"candidate_count": 2,
				"seed": 77,
				"presence_penalty": 0.1,
				"frequency_penalty": 0.2,
				"response_modalities": ["TEXT", "IMAGE"],
				"response_mime_type": "application/json",
				"response_json_schema": {"type": "object", "properties": {"user_name": {"type": "string"}}},
				"thinking_config": {
					"thinking_level": "HIGH",
					"include_thoughts": true
				}
			},
			"safety_settings": [
				{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_LOW_AND_ABOVE", "method": "SEVERITY"}
			],
			"tools": [
				{
					"function_declarations": [{
						"name": "lookup_user",
						"description": "Lookup user",
						"parameters_json_schema": {"type": "object", "properties": {"user_id": {"type": "string"}}}
					}],
					"google_search": {},
					"code_execution": {},
					"url_context": {}
				}
			],
			"tool_config": {
				"function_calling_config": {
					"mode": "VALIDATED",
					"allowed_function_names": ["lookup_user"]
				}
			}
		}`

		var req GeminiGenerateContentRequest
		require.NoError(t, json.Unmarshal([]byte(raw), &req))

		// User keys inside args, response, and JSON schemas MUST remain snake_case.
		require.NotNil(t, req.Contents[1].Parts[1].FunctionCall)
		assert.JSONEq(t, `{"user_id":"u_42","snake_arg":true}`, string(req.Contents[1].Parts[1].FunctionCall.Args))
		require.NotNil(t, req.Contents[2].Parts[0].FunctionResponse)
		assert.JSONEq(t, `{"account_status":"active","nested_key":1}`, string(req.Contents[2].Parts[0].FunctionResponse.Response))
		props, ok := req.GenerationConfig.ResponseJsonSchema["properties"].(map[string]any)
		require.True(t, ok)
		assert.Contains(t, props, "user_name")
		toolProps, ok := req.Tools[0].FunctionDeclarations[0].ParametersJsonSchema["properties"].(map[string]any)
		require.True(t, ok)
		assert.Contains(t, toolProps, "user_id")

		chatReq, err := GeminiToOpenAI("gemini-3.8-flash", &req)
		require.NoError(t, err)
		require.NotNil(t, chatReq.TopK)
		assert.Equal(t, float32(32), *chatReq.TopK)
		require.NotNil(t, chatReq.Seed)
		assert.Equal(t, int32(77), *chatReq.Seed)
		require.NotNil(t, chatReq.PresencePenalty)
		assert.InDelta(t, 0.1, float64(*chatReq.PresencePenalty), 1e-6)
		require.NotNil(t, chatReq.FrequencyPenalty)
		assert.InDelta(t, 0.2, float64(*chatReq.FrequencyPenalty), 1e-6)
		assert.Equal(t, []string{"TEXT", "IMAGE"}, chatReq.ResponseModalities)
		require.NotNil(t, chatReq.WebSearchOptions)
		require.Len(t, chatReq.SafetySettings, 1)
		assert.Equal(t, "SEVERITY", chatReq.SafetySettings[0].Method)
		require.NotNil(t, chatReq.Thinking)
		assert.Equal(t, "enabled", chatReq.Thinking.Type)
		assert.Equal(t, "HIGH", chatReq.Thinking.ThinkingLevel)
		require.NotNil(t, chatReq.Thinking.IncludeThoughts)
		assert.True(t, *chatReq.Thinking.IncludeThoughts)
		require.NotNil(t, chatReq.ReasoningEffort)
		assert.Equal(t, "high", *chatReq.ReasoningEffort)
		require.NotNil(t, chatReq.ResponseFormat)
		assert.Equal(t, "json_schema", chatReq.ResponseFormat.Type)
		require.NotNil(t, chatReq.ToolChoice)
		require.NotNil(t, chatReq.ToolChoice.Value)
		assert.Equal(t, openai.ToolChoiceAuto, *chatReq.ToolChoice.Value)
		require.Len(t, chatReq.Tools, 1)
		assert.Equal(t, "lookup_user", chatReq.Tools[0].Function.Name)

		// FunctionCall ID and FunctionResponse ID are preserved and correlated!
		require.Len(t, chatReq.Messages, 4) // system + user + assistant + tool
		assert.Equal(t, "fc_1", chatReq.Messages[2].ToolCalls[0].Id)
		require.NotNil(t, chatReq.Messages[3].ToolCallId)
		assert.Equal(t, "fc_1", *chatReq.Messages[3].ToolCallId)

		// Signed thought part stays as Part{Type:"thought"} and does NOT duplicate ReasoningContent on round-trip.
		require.NotNil(t, chatReq.Messages[2].Content)
		require.Len(t, chatReq.Messages[2].Content.Parts, 1)
		assert.Equal(t, "thought", chatReq.Messages[2].Content.Parts[0].Type)
		assert.Equal(t, "Checking.", chatReq.Messages[2].Content.Parts[0].GetText())
		assert.Equal(t, "sig_snake_1", chatReq.Messages[2].Content.Parts[0].ThoughtSignature)

		roundTripped := OpenAIToGemini(&openai.ChatCompletionResponse{
			Id:    "resp_gem_99",
			Model: "gemini-3.8-flash",
			Choices: []openai.Choice{{
				Index:        0,
				FinishReason: "tool_calls",
				Message:      chatReq.Messages[2],
			}},
		}, "gemini-3.8-flash")
		assert.Equal(t, "resp_gem_99", roundTripped.ResponseID)
		require.Len(t, roundTripped.Candidates, 1)
		rtParts := roundTripped.Candidates[0].Content.Parts
		require.Len(t, rtParts, 2)
		assert.True(t, rtParts[0].Thought)
		assert.Equal(t, "Checking.", rtParts[0].Text)
		assert.Equal(t, "sig_snake_1", rtParts[0].ThoughtSignature)
		require.NotNil(t, rtParts[1].FunctionCall)
		assert.Equal(t, "fc_1", rtParts[1].FunctionCall.ID)
		assert.Equal(t, "sig_snake_2", rtParts[1].ThoughtSignature)

		// camelCase takes precedence over snake_case when both appear, and null/invalid JSON handled.
		var bothReq GeminiGenerateContentRequest
		require.NoError(t, json.Unmarshal([]byte(`{"generationConfig":{"topK":10,"top_k":99},"generation_config":{"top_k":55}}`), &bothReq))
		require.NotNil(t, bothReq.GenerationConfig)
		require.NotNil(t, bothReq.GenerationConfig.TopK)
		assert.Equal(t, int32(10), *bothReq.GenerationConfig.TopK)

		var nullReq GeminiGenerateContentRequest
		require.NoError(t, json.Unmarshal([]byte(`null`), &nullReq))
		require.Error(t, json.Unmarshal([]byte(`[]`), &nullReq))
		require.Error(t, json.Unmarshal([]byte(`{bad`), &nullReq))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiGenerationConfig{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiThinkingConfig{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiTool{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiFunctionDeclaration{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiToolConfig{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiFunctionCallingConfig{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiPart{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiBlob{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiFileData{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiCountTokensRequest{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiEmbedContentRequest{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiPredictParameters{}))
		require.Error(t, json.Unmarshal([]byte(`[]`), &GeminiPredictOutputOptions{}))
	})

	t.Run("thinkingConfig thinkingLevel, mutual exclusion, and includeThoughts false", func(t *testing.T) {
		for _, tc := range []struct {
			level      string
			wantEffort string
		}{
			{"MINIMAL", "minimal"},
			{"LOW", "low"},
			{"MEDIUM", "medium"},
			{"HIGH", "high"},
			{"XHIGH", "xhigh"},
			{"THINKING_LEVEL_UNSPECIFIED", ""},
		} {
			chatReq, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
				GenerationConfig: &GeminiGenerationConfig{
					ThinkingConfig: &GeminiThinkingConfig{
						ThinkingLevel:   tc.level,
						IncludeThoughts: boolPtr(false),
					},
				},
			})
			require.NoError(t, err, "level=%s", tc.level)
			require.NotNil(t, chatReq.Thinking)
			assert.NotEqual(t, "disabled", chatReq.Thinking.Type)
			assert.Equal(t, tc.level, chatReq.Thinking.ThinkingLevel)
			if tc.wantEffort == "" {
				assert.Nil(t, chatReq.ReasoningEffort)
			} else {
				require.NotNil(t, chatReq.ReasoningEffort)
				assert.Equal(t, tc.wantEffort, *chatReq.ReasoningEffort)
			}
		}

		// Setting both thinkingBudget and thinkingLevel fails closed.
		_, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{
				ThinkingConfig: &GeminiThinkingConfig{
					ThinkingBudget: i32Ptr(1024),
					ThinkingLevel:  "HIGH",
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot both be set")

		// Invalid thinkingLevel fails closed.
		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{
				ThinkingConfig: &GeminiThinkingConfig{ThinkingLevel: "ULTRA"},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported thinkingLevel")
	})

	t.Run("model inlineData preservation, enum mimeType, undeclared allowedFunctionNames", func(t *testing.T) {
		chatReq, err := GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{
				{Role: "user", Parts: []GeminiPart{{Text: "Draw a cat"}}},
				{Role: "model", Parts: []GeminiPart{
					{Thought: true, ThoughtSignature: "sig_empty_thought"},
					{InlineData: &GeminiBlob{MimeType: "image/png", Data: "iVBORw=="}, ThoughtSignature: "sig_img"},
				}},
				{Role: "user", Parts: []GeminiPart{{Text: "Classify"}}},
			},
			GenerationConfig: &GeminiGenerationConfig{
				ResponseMimeType: "text/x.enum",
				ResponseSchema:   json.RawMessage(`{"type":"STRING","enum":["A","B"]}`),
			},
		})
		require.NoError(t, err)
		require.Len(t, chatReq.Messages, 3)
		modelParts := chatReq.Messages[1].Content.Parts
		require.Len(t, modelParts, 2)
		assert.Equal(t, "thought", modelParts[0].Type)
		assert.Equal(t, "sig_empty_thought", modelParts[0].ThoughtSignature)
		assert.Equal(t, "image_url", modelParts[1].Type)
		assert.Equal(t, "data:image/png;base64,iVBORw==", modelParts[1].ImageURL.URL)
		assert.Equal(t, "sig_img", modelParts[1].ThoughtSignature)

		// Round-trip back via OpenAIToGemini converts data URI to InlineData and HTTP URL to FileData.
		remoteURL := "https://example.com/generated.png"
		msgWithBoth := openai.Message{
			Role: "assistant",
			Content: &openai.MessageContent{
				Parts: []openai.Part{
					modelParts[0],
					modelParts[1],
					{Type: "image_url", ImageURL: &openai.ImageURL{URL: remoteURL}, ThoughtSignature: "sig_remote"},
				},
			},
		}
		gemResp := OpenAIToGemini(&openai.ChatCompletionResponse{
			Choices: []openai.Choice{{Index: 0, Message: msgWithBoth, FinishReason: "stop"}},
		}, "gemini-3.8-flash")
		require.Len(t, gemResp.Candidates[0].Content.Parts, 3)
		assert.True(t, gemResp.Candidates[0].Content.Parts[0].Thought)
		assert.Equal(t, "sig_empty_thought", gemResp.Candidates[0].Content.Parts[0].ThoughtSignature)
		require.NotNil(t, gemResp.Candidates[0].Content.Parts[1].InlineData)
		assert.Equal(t, "image/png", gemResp.Candidates[0].Content.Parts[1].InlineData.MimeType)
		assert.Equal(t, "iVBORw==", gemResp.Candidates[0].Content.Parts[1].InlineData.Data)
		require.NotNil(t, gemResp.Candidates[0].Content.Parts[2].FileData)
		assert.Equal(t, remoteURL, gemResp.Candidates[0].Content.Parts[2].FileData.FileURI)
		assert.Equal(t, "sig_remote", gemResp.Candidates[0].Content.Parts[2].ThoughtSignature)

		// text/x.enum without schema also succeeds.
		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents:         []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
			GenerationConfig: &GeminiGenerationConfig{ResponseMimeType: "text/x.enum"},
		})
		require.NoError(t, err)

		// Model inlineData missing mimeType or data fails closed.
		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "model", Parts: []GeminiPart{{InlineData: &GeminiBlob{Data: "AA=="}}}}},
		})
		require.Error(t, err)
		_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
			Contents: []GeminiContent{{Role: "model", Parts: []GeminiPart{{InlineData: &GeminiBlob{MimeType: "image/png"}}}}},
		})
		require.Error(t, err)

		// Undeclared allowedFunctionNames fails closed for BOTH ANY and VALIDATED.
		for _, mode := range []string{"ANY", "VALIDATED"} {
			_, err = GeminiToOpenAI("gemini-3.8-flash", &GeminiGenerateContentRequest{
				Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
				Tools: []GeminiTool{{
					FunctionDeclarations: []GeminiFunctionDeclaration{{Name: "real_fn"}},
				}},
				ToolConfig: &GeminiToolConfig{
					FunctionCallingConfig: &GeminiFunctionCallingConfig{
						Mode:                 mode,
						AllowedFunctionNames: []string{"undeclared_fn"},
					},
				},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "undeclared function")
		}
	})

	t.Run("multi-candidate streaming with independent indices and responseId", func(t *testing.T) {
		tr := NewGeminiStreamTranslator("gemini-3.8-flash")
		var frames [][]byte

		frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Id: "chatcmpl_multi_1",
			Choices: []openai.ChoiceDelta{
				{Index: 0, Delta: openai.MessageDelta{Content: strPtr("Cand0 ")}},
				{Index: 1, Delta: openai.MessageDelta{Content: strPtr("Cand1 ")}},
			},
		})...)
		frames = append(frames, tr.TranslateChunk(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{
						ToolCalls: []openai.ToolCallDelta{{
							Index:    i32Ptr(0),
							Id:       strPtr("fc_c0"),
							Function: &openai.FunctionCall{Name: "fn0", Arguments: `{"x":1}`},
						}},
					},
					FinishReason: strPtr("tool_calls"),
				},
				{
					Index: 1,
					Delta: openai.MessageDelta{
						ToolCalls: []openai.ToolCallDelta{{
							Index:    i32Ptr(0),
							Id:       strPtr("fc_c1"),
							Function: &openai.FunctionCall{Name: "fn1", Arguments: `{"y":`},
						}},
					},
				},
			},
		})...)
		frames = append(frames, tr.FinishFrames()...)

		parsed := parseGeminiSSEFrames(t, frames)
		require.Len(t, parsed, 3)
		assert.Equal(t, "chatcmpl_multi_1", parsed[0].ResponseID)
		require.Len(t, parsed[0].Candidates, 2)
		assert.Equal(t, int32(0), parsed[0].Candidates[0].Index)
		assert.Equal(t, "Cand0 ", parsed[0].Candidates[0].Content.Parts[0].Text)
		assert.Equal(t, int32(1), parsed[0].Candidates[1].Index)
		assert.Equal(t, "Cand1 ", parsed[0].Candidates[1].Content.Parts[0].Text)

		// Frame 1 has completed candidate 0 with ID preserved.
		require.Len(t, parsed[1].Candidates, 1)
		assert.Equal(t, int32(0), parsed[1].Candidates[0].Index)
		assert.Equal(t, "fc_c0", parsed[1].Candidates[0].Content.Parts[0].FunctionCall.ID)

		// Frame 2 (FinishFrames) flushes only candidate 1's pending tool call.
		require.Len(t, parsed[2].Candidates, 1)
		assert.Equal(t, int32(1), parsed[2].Candidates[0].Index)
		assert.Equal(t, "fc_c1", parsed[2].Candidates[0].Content.Parts[0].FunctionCall.ID)
		assert.Equal(t, "fn1", parsed[2].Candidates[0].Content.Parts[0].FunctionCall.Name)
	})

	t.Run("embedContent, batchEmbedContents, predict, and DefaultGeminiErrorStatus", func(t *testing.T) {
		for _, path := range []struct {
			raw    string
			model  string
			action string
		}{
			{"/v1beta/models/text-embedding-004:embedContent", "text-embedding-004", "embedContent"},
			{"/v1beta/models/text-embedding-004:batchEmbedContents", "text-embedding-004", "batchEmbedContents"},
			{"/v1beta/models/imagen-4.0-generate-001:predict", "imagen-4.0-generate-001", "predict"},
		} {
			m, a, ok := ParseGeminiModelAction(path.raw)
			require.True(t, ok)
			assert.Equal(t, path.model, m)
			assert.Equal(t, path.action, a)
		}

		// embedContent (snake_case)
		var embedReq GeminiEmbedContentRequest
		require.NoError(t, json.Unmarshal([]byte(`{
			"model": "models/text-embedding-004",
			"content": {"parts": [{"text": "Hello"}, {"text": "World"}]},
			"task_type": "RETRIEVAL_DOCUMENT",
			"output_dimensionality": 256
		}`), &embedReq))
		oaEmbed, err := GeminiEmbedContentToOpenAI("", &embedReq)
		require.NoError(t, err)
		assert.Equal(t, "text-embedding-004", oaEmbed.Model)
		assert.Equal(t, []string{"Hello\nWorld"}, oaEmbed.Input)
		require.NotNil(t, oaEmbed.Dimensions)
		assert.Equal(t, int32(256), *oaEmbed.Dimensions)

		gemSingle := OpenAIEmbeddingToGeminiSingle(&openai.EmbeddingResponse{
			Data: []openai.EmbeddingObject{{Index: 0, Embedding: []float32{0.1, 0.2, 0.3}}},
		})
		require.NotNil(t, gemSingle.Embedding)
		assert.Equal(t, []float32{0.1, 0.2, 0.3}, gemSingle.Embedding.Values)
		assert.Empty(t, OpenAIEmbeddingToGeminiSingle(nil).Embedding.Values)

		// embedContent fail-closed cases
		_, err = GeminiEmbedContentToOpenAI("m", nil)
		require.Error(t, err)
		_, err = GeminiEmbedContentToOpenAI("", &GeminiEmbedContentRequest{Content: &GeminiContent{Parts: []GeminiPart{{Text: "a"}}}})
		require.Error(t, err)
		_, err = GeminiEmbedContentToOpenAI("m", &GeminiEmbedContentRequest{Content: &GeminiContent{}})
		require.Error(t, err)
		_, err = GeminiEmbedContentToOpenAI("m", &GeminiEmbedContentRequest{Content: &GeminiContent{Parts: []GeminiPart{{Text: ""}}}})
		require.Error(t, err)
		_, err = GeminiEmbedContentToOpenAI("m", &GeminiEmbedContentRequest{Content: &GeminiContent{Parts: []GeminiPart{{InlineData: &GeminiBlob{MimeType: "image/png", Data: "AA=="}}}}})
		require.Error(t, err)
		_, err = GeminiEmbedContentToOpenAI("m", &GeminiEmbedContentRequest{
			Content:              &GeminiContent{Parts: []GeminiPart{{Text: "a"}}},
			OutputDimensionality: i32Ptr(0),
		})
		require.Error(t, err)

		// batchEmbedContents
		batchOA, err := GeminiBatchEmbedContentsToOpenAI("models/text-embedding-004", &GeminiBatchEmbedContentsRequest{
			Requests: []GeminiEmbedContentRequest{
				{Content: &GeminiContent{Parts: []GeminiPart{{Text: "doc1"}}}, OutputDimensionality: i32Ptr(128)},
				{Content: &GeminiContent{Parts: []GeminiPart{{Text: "doc2"}}}, OutputDimensionality: i32Ptr(128)},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"doc1", "doc2"}, batchOA.Input)
		require.NotNil(t, batchOA.Dimensions)
		assert.Equal(t, int32(128), *batchOA.Dimensions)

		// Out-of-order EmbeddingResponse sorted by Index.
		gemBatch := OpenAIEmbeddingToGeminiBatch(&openai.EmbeddingResponse{
			Data: []openai.EmbeddingObject{
				{Index: 1, Embedding: []float32{2.0}},
				{Index: 0, Embedding: []float32{1.0}},
			},
		})
		require.Len(t, gemBatch.Embeddings, 2)
		assert.Equal(t, []float32{1.0}, gemBatch.Embeddings[0].Values)
		assert.Equal(t, []float32{2.0}, gemBatch.Embeddings[1].Values)
		assert.Empty(t, OpenAIEmbeddingToGeminiBatch(nil).Embeddings)

		// batchEmbedContents fail-closed cases
		_, err = GeminiBatchEmbedContentsToOpenAI("m", nil)
		require.Error(t, err)
		_, err = GeminiBatchEmbedContentsToOpenAI("m", &GeminiBatchEmbedContentsRequest{})
		require.Error(t, err)
		_, err = GeminiBatchEmbedContentsToOpenAI("", &GeminiBatchEmbedContentsRequest{
			Requests: []GeminiEmbedContentRequest{{Content: &GeminiContent{Parts: []GeminiPart{{Text: "a"}}}}},
		})
		require.Error(t, err)
		_, err = GeminiBatchEmbedContentsToOpenAI("m", &GeminiBatchEmbedContentsRequest{
			Requests: []GeminiEmbedContentRequest{{Content: &GeminiContent{Parts: []GeminiPart{{Text: "a"}}}}, {Content: nil}},
		})
		require.Error(t, err)
		_, err = GeminiBatchEmbedContentsToOpenAI("m", &GeminiBatchEmbedContentsRequest{
			Requests: []GeminiEmbedContentRequest{{Content: &GeminiContent{Parts: []GeminiPart{{Text: "a"}}}, OutputDimensionality: i32Ptr(0)}},
		})
		require.Error(t, err)
		_, err = GeminiBatchEmbedContentsToOpenAI("m", &GeminiBatchEmbedContentsRequest{
			Requests: []GeminiEmbedContentRequest{
				{Content: &GeminiContent{Parts: []GeminiPart{{Text: "a"}}}, OutputDimensionality: i32Ptr(128)},
				{Content: &GeminiContent{Parts: []GeminiPart{{Text: "b"}}}, OutputDimensionality: i32Ptr(256)},
			},
		})
		require.Error(t, err)

		// Imagen :predict (snake_case parameters)
		var predReq GeminiPredictRequest
		require.NoError(t, json.Unmarshal([]byte(`{
			"instances": [{"prompt": "A serene alpine lake"}],
			"parameters": {
				"sample_count": 2,
				"aspect_ratio": "16:9",
				"output_options": {"mime_type": "image/jpeg", "compression_quality": 85}
			}
		}`), &predReq))
		imgReq, err := GeminiPredictToOpenAI("models/imagen-4.0-generate-001", &predReq)
		require.NoError(t, err)
		assert.Equal(t, "A serene alpine lake", imgReq.Prompt)
		require.NotNil(t, imgReq.Model)
		assert.Equal(t, "imagen-4.0-generate-001", *imgReq.Model)
		require.NotNil(t, imgReq.N)
		assert.Equal(t, int32(2), *imgReq.N)
		require.NotNil(t, imgReq.Size)
		assert.Equal(t, "1792x1024", *imgReq.Size)
		require.NotNil(t, imgReq.OutputFormat)
		assert.Equal(t, "jpeg", *imgReq.OutputFormat)
		require.NotNil(t, imgReq.OutputCompression)
		assert.Equal(t, int32(85), *imgReq.OutputCompression)

		for _, ar := range []struct{ in, want string }{
			{"1:1", "1024x1024"},
			{"9:16", "1024x1792"},
			{"4:3", "1536x1024"},
			{"3:4", "1024x1536"},
			{"512x512", "512x512"},
		} {
			assert.Equal(t, ar.want, mapGeminiAspectRatioToSize(ar.in))
		}

		// Output formats png & webp
		for _, tc := range []struct{ mime, wantFmt, wantOutMime string }{
			{"image/png", "png", "image/png"},
			{"image/webp", "webp", "image/webp"},
		} {
			r, err := GeminiPredictToOpenAI("imagen-4", &GeminiPredictRequest{
				Instances:  []GeminiPredictInstance{{Prompt: "sky"}},
				Parameters: &GeminiPredictParameters{OutputOptions: &GeminiPredictOutputOptions{MimeType: tc.mime}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantFmt, *r.OutputFormat)
			b64 := "QUJD"
			predResp := OpenAIImageToGeminiPredict(&openai.ImageGenerationResponse{
				OutputFormat: tc.wantFmt,
				Data:         []openai.ImageData{{B64JSON: &b64}},
			})
			require.Len(t, predResp.Predictions, 1)
			assert.Equal(t, "QUJD", predResp.Predictions[0].BytesBase64Encoded)
			assert.Equal(t, tc.wantOutMime, predResp.Predictions[0].MimeType)
		}
		assert.Equal(t, "image/jpeg", OpenAIImageToGeminiPredict(&openai.ImageGenerationResponse{
			OutputFormat: "jpeg",
			Data:         []openai.ImageData{{B64JSON: strPtr("AA==")}},
		}).Predictions[0].MimeType)
		assert.Empty(t, OpenAIImageToGeminiPredict(nil).Predictions)

		// Predict fail-closed cases
		_, err = GeminiPredictToOpenAI("m", nil)
		require.Error(t, err)
		_, err = GeminiPredictToOpenAI("", &GeminiPredictRequest{Instances: []GeminiPredictInstance{{Prompt: "hi"}}})
		require.Error(t, err)
		_, err = GeminiPredictToOpenAI("m", &GeminiPredictRequest{})
		require.Error(t, err)
		_, err = GeminiPredictToOpenAI("m", &GeminiPredictRequest{Instances: []GeminiPredictInstance{{Prompt: "   "}}})
		require.Error(t, err)
		_, err = GeminiPredictToOpenAI("m", &GeminiPredictRequest{
			Instances:  []GeminiPredictInstance{{Prompt: "hi"}},
			Parameters: &GeminiPredictParameters{SampleCount: i32Ptr(0)},
		})
		require.Error(t, err)
		_, err = GeminiPredictToOpenAI("m", &GeminiPredictRequest{
			Instances:  []GeminiPredictInstance{{Prompt: "hi"}},
			Parameters: &GeminiPredictParameters{OutputOptions: &GeminiPredictOutputOptions{MimeType: "image/bmp"}},
		})
		require.Error(t, err)

		// Exported DefaultGeminiErrorStatus
		assert.Equal(t, "RESOURCE_EXHAUSTED", DefaultGeminiErrorStatus(http.StatusTooManyRequests))
		assert.Equal(t, "DEADLINE_EXCEEDED", DefaultGeminiErrorStatus(http.StatusGatewayTimeout))
		assert.Equal(t, "INTERNAL", DefaultGeminiErrorStatus(http.StatusBadGateway))
	})
}
