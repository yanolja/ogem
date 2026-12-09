package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPart_UnmarshalJSON(t *testing.T) {
	t.Run("valid text content", func(t *testing.T) {
		input := `{"type": "text", "content": {"text": "hello world"}}`
		want := Part{
			Type: "text",
			Content: Content{
				TextContent: &TextContent{Text: "hello world"},
			},
		}

		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Type, got.Type)
		assert.NotNil(t, got.Content.TextContent)
		assert.Equal(t, want.Content.TextContent.Text, got.Content.TextContent.Text)
		assert.Nil(t, got.Content.ImageContent)
	})

	t.Run("valid image content", func(t *testing.T) {
		input := `{"type": "image", "content": {"url": "http://example.com/image.jpg", "detail": "high"}}`
		want := Part{
			Type: "image",
			Content: Content{
				ImageContent: &ImageContent{Url: "http://example.com/image.jpg", Detail: "high"},
			},
		}

		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Type, got.Type)
		assert.NotNil(t, got.Content.ImageContent)
		assert.Equal(t, want.Content.ImageContent.Url, got.Content.ImageContent.Url)
		assert.Equal(t, want.Content.ImageContent.Detail, got.Content.ImageContent.Detail)
		assert.Nil(t, got.Content.TextContent)
	})

	t.Run("valid text content with extra unknown field", func(t *testing.T) {
		input := `{"type": "text", "content": {"text": "hello world", "url": "http://example.com/image.jpg", "unknown": "unknown"}}`
		want := Part{
			Type: "text",
			Content: Content{
				TextContent: &TextContent{Text: "hello world"},
			},
		}

		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Type, got.Type)
		assert.NotNil(t, got.Content.TextContent)
		assert.Equal(t, want.Content.TextContent.Text, got.Content.TextContent.Text)
		assert.Nil(t, got.Content.ImageContent)
	})

	t.Run("valid image content with extra unknown field", func(t *testing.T) {
		input := `{"type": "image", "content": {"url": "http://example.com/image.jpg", "detail": "high", "text": "this is a test", "unknown": "unknown"}}`
		want := Part{
			Type: "image",
			Content: Content{
				ImageContent: &ImageContent{Url: "http://example.com/image.jpg", Detail: "high"},
			},
		}

		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Type, got.Type)
		assert.NotNil(t, got.Content.ImageContent)
		assert.Equal(t, want.Content.ImageContent.Url, got.Content.ImageContent.Url)
		assert.Equal(t, want.Content.ImageContent.Detail, got.Content.ImageContent.Detail)
		assert.Nil(t, got.Content.TextContent)
	})

	t.Run("invalid type", func(t *testing.T) {
		input := `{"type": "unknown", "content": {}}`
		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})

	t.Run("invalid json", func(t *testing.T) {
		input := `{"type": "text", "content": }`
		var got Part
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})
}

func TestTextContent_UnmarshalJSON(t *testing.T) {
	t.Run("valid text content", func(t *testing.T) {
		input := `{"text": "hello world"}`
		want := TextContent{Text: "hello world"}

		var got TextContent
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Text, got.Text)
	})

	t.Run("valid text content with extra unknown field", func(t *testing.T) {
		input := `{"text": "hello world", "url": "http://example.com/image.jpg", "unknown": "unknown"}`
		want := TextContent{Text: "hello world"}

		var got TextContent
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Text, got.Text)
	})

	t.Run("empty text", func(t *testing.T) {
		input := `{"text": ""}`
		var got TextContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})

	t.Run("missing text field", func(t *testing.T) {
		input := `{}`
		var got TextContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})

	t.Run("invalid json", func(t *testing.T) {
		input := `{"text": }`
		var got TextContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})
}

func TestImageContent_UnmarshalJSON(t *testing.T) {
	t.Run("valid image content", func(t *testing.T) {
		input := `{"url": "http://example.com/image.jpg", "detail": "high"}`
		want := ImageContent{Url: "http://example.com/image.jpg", Detail: "high"}

		var got ImageContent
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Url, got.Url)
		assert.Equal(t, want.Detail, got.Detail)
	})

	t.Run("valid image content with extra unknown field", func(t *testing.T) {
		input := `{"url": "http://example.com/image.jpg", "detail": "high", "text": "this is a test", "unknown": "unknown"}`
		want := ImageContent{Url: "http://example.com/image.jpg", Detail: "high"}

		var got ImageContent
		err := json.Unmarshal([]byte(input), &got)

		assert.NoError(t, err)
		assert.Equal(t, want.Url, got.Url)
		assert.Equal(t, want.Detail, got.Detail)
	})

	t.Run("empty url", func(t *testing.T) {
		input := `{"url": "", "detail": "high"}`
		var got ImageContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})

	t.Run("missing url field", func(t *testing.T) {
		input := `{"detail": "high"}`
		var got ImageContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})

	t.Run("invalid json", func(t *testing.T) {
		input := `{"url": "http://example.com/image.jpg", "detail": }`
		var got ImageContent
		err := json.Unmarshal([]byte(input), &got)

		assert.Error(t, err)
	})
}

func TestPart_StandardOpenAIVisionAndText(t *testing.T) {
	t.Run("unmarshal and marshal standard image_url payload", func(t *testing.T) {
		input := `{"type":"image_url","image_url":{"url":"https://example.com/photo.png","detail":"auto"}}`
		var got Part
		err := json.Unmarshal([]byte(input), &got)
		assert.NoError(t, err)
		assert.Equal(t, "image_url", got.Type)
		assert.NotNil(t, got.ImageURL)
		assert.Equal(t, "https://example.com/photo.png", got.ImageURL.URL)
		assert.Equal(t, "auto", got.ImageURL.Detail)
		// Backward-compatible legacy accessor is also populated.
		assert.NotNil(t, got.Content.ImageContent)
		assert.Equal(t, "https://example.com/photo.png", got.Content.ImageContent.Url)

		marshaled, err := json.Marshal(got)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(marshaled))
	})

	t.Run("unmarshal and marshal standard text payload with cache_control", func(t *testing.T) {
		input := `{"type":"text","text":"Describe this image","cache_control":{"type":"ephemeral"}}`
		var got Part
		err := json.Unmarshal([]byte(input), &got)
		assert.NoError(t, err)
		assert.Equal(t, "text", got.Type)
		assert.True(t, got.HasText())
		assert.Equal(t, "Describe this image", got.GetText())
		assert.NotNil(t, got.CacheControl)
		assert.Equal(t, "ephemeral", got.CacheControl.Type)

		marshaled, err := json.Marshal(got)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(marshaled))
	})

	t.Run("full chat completion vision request round-trip", func(t *testing.T) {
		input := `{
			"model": "gpt-6.2-astra",
			"messages": [{
				"role": "user",
				"content": [
					{"type": "text", "text": "What is shown here?"},
					{"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo=", "detail": "high"}}
				]
			}]
		}`
		var req ChatCompletionRequest
		err := json.Unmarshal([]byte(input), &req)
		assert.NoError(t, err)
		assert.Len(t, req.Messages, 1)
		assert.NotNil(t, req.Messages[0].Content)
		assert.Len(t, req.Messages[0].Content.Parts, 2)
		assert.Equal(t, "What is shown here?", req.Messages[0].Content.Parts[0].GetText())
		img := req.Messages[0].Content.Parts[1].GetImageURL()
		assert.NotNil(t, img)
		assert.Equal(t, "data:image/png;base64,iVBORw0KGgo=", img.URL)
		assert.Equal(t, "high", img.Detail)

		out, err := json.Marshal(&req)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(out))
	})

	t.Run("legacy image part marshals to standard image_url", func(t *testing.T) {
		legacy := Part{
			Type: "image",
			Content: Content{
				ImageContent: &ImageContent{Url: "https://example.com/legacy.jpg", Detail: "low"},
			},
		}
		out, err := json.Marshal(legacy)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"type":"image_url","image_url":{"url":"https://example.com/legacy.jpg","detail":"low"}}`, string(out))
	})

	t.Run("invalid image_url missing url", func(t *testing.T) {
		var got Part
		err := json.Unmarshal([]byte(`{"type":"image_url","image_url":{"detail":"auto"}}`), &got)
		assert.Error(t, err)
	})
}

func TestModernFieldsAndExtensions(t *testing.T) {
	t.Run("usage details and reasoning fields", func(t *testing.T) {
		reasoning := "step by step"
		effort := "high"
		budget := int32(4096)
		includeUsage := true
		req := ChatCompletionRequest{
			Model:           "gpt-6.2-sol",
			ReasoningEffort: &effort,
			CacheControl:    &CacheControl{Type: "ephemeral"},
			Thinking:        &ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			StreamOptions:   &StreamOptions{IncludeUsage: &includeUsage},
			Messages: []Message{
				{
					Role:             "assistant",
					ReasoningContent: &reasoning,
				},
			},
		}
		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		var decoded ChatCompletionRequest
		assert.NoError(t, json.Unmarshal(raw, &decoded))
		assert.Equal(t, "high", *decoded.ReasoningEffort)
		assert.Equal(t, "ephemeral", decoded.CacheControl.Type)
		assert.Equal(t, int32(4096), *decoded.Thinking.BudgetTokens)
		assert.True(t, *decoded.StreamOptions.IncludeUsage)
		assert.Equal(t, "step by step", *decoded.Messages[0].ReasoningContent)

		usage := Usage{
			PromptTokens:     100,
			CompletionTokens: 50,
			TotalTokens:      150,
			PromptTokensDetails: &PromptTokensDetails{
				CachedTokens: 80,
				AudioTokens:  5,
			},
			CompletionTokensDetails: &CompletionTokensDetails{
				ReasoningTokens: 30,
				AudioTokens:     2,
			},
		}
		uRaw, err := json.Marshal(usage)
		assert.NoError(t, err)
		var uDec Usage
		assert.NoError(t, json.Unmarshal(uRaw, &uDec))
		assert.Equal(t, int32(80), uDec.PromptTokensDetails.CachedTokens)
		assert.Equal(t, int32(30), uDec.CompletionTokensDetails.ReasoningTokens)
	})

	t.Run("audio binary fields excluded from JSON", func(t *testing.T) {
		req := AudioTranscriptionRequest{
			File:        "clip.wav",
			AudioData:   []byte("RIFF...."),
			Filename:    "clip.wav",
			ContentType: "audio/wav",
			Model:       "gpt-4o-transcribe",
		}
		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.NotContains(t, string(raw), "RIFF")
		assert.NotContains(t, string(raw), "AudioData")
	})

	t.Run("rerank documents accept strings and objects", func(t *testing.T) {
		input := `{
			"model": "rerank-v4.0-pro",
			"query": "go concurrency",
			"documents": ["channels and goroutines", {"text": "mutexes and atomics"}],
			"top_n": 2
		}`
		var req RerankRequest
		assert.NoError(t, json.Unmarshal([]byte(input), &req))
		assert.Len(t, req.Documents, 2)
		assert.Equal(t, "channels and goroutines", req.Documents[0].Text)
		assert.Equal(t, "mutexes and atomics", req.Documents[1].Text)
	})

	t.Run("legacy completion prompt text helper", func(t *testing.T) {
		req1 := LegacyCompletionRequest{Model: "gpt-5.4-mini", Prompt: "hello"}
		text, err := req1.PromptText()
		assert.NoError(t, err)
		assert.Equal(t, "hello", text)

		var req2 LegacyCompletionRequest
		assert.NoError(t, json.Unmarshal([]byte(`{"model":"gpt-5.4-mini","prompt":["a","b"]}`), &req2))
		text, err = req2.PromptText()
		assert.NoError(t, err)
		assert.Equal(t, "a\nb", text)

		// []string directly
		req3 := LegacyCompletionRequest{Model: "gpt-5.4-mini", Prompt: []string{"line1", "line2"}}
		text, err = req3.PromptText()
		assert.NoError(t, err)
		assert.Equal(t, "line1\nline2", text)

		// nil receiver and nil prompt
		var nilReq *LegacyCompletionRequest
		_, err = nilReq.PromptText()
		assert.Error(t, err)

		reqNilPrompt := LegacyCompletionRequest{Model: "gpt-5.4-mini"}
		_, err = reqNilPrompt.PromptText()
		assert.Error(t, err)

		// []any with non-string element
		reqBadElem := LegacyCompletionRequest{Model: "gpt-5.4-mini", Prompt: []any{"ok", 42}}
		_, err = reqBadElem.PromptText()
		assert.Error(t, err)

		// unsupported prompt type
		reqBadType := LegacyCompletionRequest{Model: "gpt-5.4-mini", Prompt: 12345}
		_, err = reqBadType.PromptText()
		assert.Error(t, err)
	})

	t.Run("rerank document invalid json type", func(t *testing.T) {
		var doc RerankDocument
		assert.Error(t, json.Unmarshal([]byte(`123`), &doc))
	})
}

func TestStopSequencesJSON(t *testing.T) {
	ss := StopSequences{Sequences: []string{"\n", "END"}}
	data, err := json.Marshal(&ss)
	assert.NoError(t, err)
	assert.JSONEq(t, `["\n","END"]`, string(data))

	var fromArray StopSequences
	assert.NoError(t, json.Unmarshal([]byte(`["stop1","stop2"]`), &fromArray))
	assert.Equal(t, []string{"stop1", "stop2"}, fromArray.Sequences)

	var fromSingle StopSequences
	assert.NoError(t, json.Unmarshal([]byte(`"STOP"`), &fromSingle))
	assert.Equal(t, []string{"STOP"}, fromSingle.Sequences)

	var invalid StopSequences
	assert.Error(t, json.Unmarshal([]byte(`123`), &invalid))
}

func TestToolChoiceJSON(t *testing.T) {
	val := ToolChoiceAuto
	tcVal := ToolChoice{Value: &val}
	raw, err := json.Marshal(&tcVal)
	assert.NoError(t, err)
	assert.Equal(t, `"auto"`, string(raw))

	var decodedVal ToolChoice
	assert.NoError(t, json.Unmarshal(raw, &decodedVal))
	assert.NotNil(t, decodedVal.Value)
	assert.Equal(t, ToolChoiceAuto, *decodedVal.Value)

	tcStruct := ToolChoice{
		Struct: &ToolChoiceStruct{
			Type:     "function",
			Function: &Function{Name: "get_weather"},
		},
	}
	rawStruct, err := json.Marshal(&tcStruct)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"function","function":{"name":"get_weather"}}`, string(rawStruct))

	var decodedStruct ToolChoice
	assert.NoError(t, json.Unmarshal(rawStruct, &decodedStruct))
	assert.NotNil(t, decodedStruct.Struct)
	assert.Equal(t, "function", decodedStruct.Struct.Type)
	assert.NotNil(t, decodedStruct.Struct.Function)
	assert.Equal(t, "get_weather", decodedStruct.Struct.Function.Name)

	// Empty ToolChoice MarshalJSON returns valid JSON null.
	empty := &ToolChoice{}
	emptyBytes, err := empty.MarshalJSON()
	assert.NoError(t, err)
	assert.Equal(t, []byte("null"), emptyBytes)
	marshaledEmpty, err := json.Marshal(empty)
	assert.NoError(t, err)
	assert.Equal(t, "null", string(marshaledEmpty))

	var nilTC *ToolChoice
	nilBytes, err := nilTC.MarshalJSON()
	assert.NoError(t, err)
	assert.Equal(t, []byte("null"), nilBytes)

	var nullTC ToolChoice
	assert.NoError(t, json.Unmarshal([]byte("null"), &nullTC))
	assert.Nil(t, nullTC.Value)
	assert.Nil(t, nullTC.Struct)

	// ToolChoiceStruct supports allowed_tools and custom fields.
	tcAllowed := ToolChoice{
		Struct: &ToolChoiceStruct{
			Type:         "allowed_tools",
			AllowedTools: json.RawMessage(`{"mode":"auto","tools":[{"type":"function","function":{"name":"lookup"}}]}`),
		},
	}
	rawAllowed, err := json.Marshal(&tcAllowed)
	assert.NoError(t, err)
	var decAllowed ToolChoice
	assert.NoError(t, json.Unmarshal(rawAllowed, &decAllowed))
	assert.NotNil(t, decAllowed.Struct)
	assert.Equal(t, "allowed_tools", decAllowed.Struct.Type)
	assert.JSONEq(t, `{"mode":"auto","tools":[{"type":"function","function":{"name":"lookup"}}]}`, string(decAllowed.Struct.AllowedTools))

	tcCustom := ToolChoice{
		Struct: &ToolChoiceStruct{
			Type:   "custom",
			Custom: json.RawMessage(`{"name":"sql_runner"}`),
		},
	}
	rawCustom, err := json.Marshal(&tcCustom)
	assert.NoError(t, err)
	var decCustom ToolChoice
	assert.NoError(t, json.Unmarshal(rawCustom, &decCustom))
	assert.NotNil(t, decCustom.Struct)
	assert.Equal(t, "custom", decCustom.Struct.Type)
	assert.JSONEq(t, `{"name":"sql_runner"}`, string(decCustom.Struct.Custom))

	var invalid ToolChoice
	assert.Error(t, json.Unmarshal([]byte(`123`), &invalid))
}

func TestLegacyFunctionChoiceJSON(t *testing.T) {
	auto := "auto"
	fcVal := LegacyFunctionChoice{Value: &auto}
	raw, err := json.Marshal(&fcVal)
	assert.NoError(t, err)
	assert.Equal(t, `"auto"`, string(raw))

	var decodedVal LegacyFunctionChoice
	assert.NoError(t, json.Unmarshal(raw, &decodedVal))
	assert.NotNil(t, decodedVal.Value)
	assert.Equal(t, "auto", *decodedVal.Value)

	fcObj := LegacyFunctionChoice{Function: &Function{Name: "lookup"}}
	rawObj, err := json.Marshal(&fcObj)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"name":"lookup"}`, string(rawObj))

	var decodedObj LegacyFunctionChoice
	assert.NoError(t, json.Unmarshal(rawObj, &decodedObj))
	assert.NotNil(t, decodedObj.Function)
	assert.Equal(t, "lookup", decodedObj.Function.Name)

	empty := &LegacyFunctionChoice{}
	emptyBytes, err := empty.MarshalJSON()
	assert.NoError(t, err)
	assert.Equal(t, []byte("null"), emptyBytes)
	marshaledEmpty, err := json.Marshal(empty)
	assert.NoError(t, err)
	assert.Equal(t, "null", string(marshaledEmpty))

	var nilFC *LegacyFunctionChoice
	nilBytes, err := nilFC.MarshalJSON()
	assert.NoError(t, err)
	assert.Equal(t, []byte("null"), nilBytes)

	var nullFC LegacyFunctionChoice
	assert.NoError(t, json.Unmarshal([]byte("null"), &nullFC))
	assert.Nil(t, nullFC.Value)
	assert.Nil(t, nullFC.Function)

	var invalid LegacyFunctionChoice
	assert.Error(t, json.Unmarshal([]byte(`123`), &invalid))
}

func TestMessageContentAndPartEdgeCases(t *testing.T) {
	// MessageContent string marshal/unmarshal
	s := "hello"
	mcStr := MessageContent{String: &s}
	rawStr, err := json.Marshal(&mcStr)
	assert.NoError(t, err)
	assert.Equal(t, `"hello"`, string(rawStr))

	var decStr MessageContent
	assert.NoError(t, json.Unmarshal(rawStr, &decStr))
	assert.NotNil(t, decStr.String)
	assert.Equal(t, "hello", *decStr.String)

	// MessageContent invalid JSON type
	var badMC MessageContent
	assert.Error(t, json.Unmarshal([]byte(`42`), &badMC))

	// Part helpers with legacy Content, standard fields, and empty fields
	legacyTextPart := Part{
		Type:    "text",
		Content: Content{TextContent: &TextContent{Text: "legacy text"}},
	}
	assert.True(t, legacyTextPart.HasText())
	assert.Equal(t, "legacy text", legacyTextPart.GetText())
	assert.Nil(t, legacyTextPart.GetImageURL())

	emptyPart := Part{Type: "custom"}
	assert.False(t, emptyPart.HasText())
	assert.Equal(t, "", emptyPart.GetText())
	assert.Nil(t, emptyPart.GetImageURL())

	// Marshal generic / unknown part type
	genericBytes, err := json.Marshal(emptyPart)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"custom"}`, string(genericBytes))

	// Marshal image part without image_url returns error
	_, err = json.Marshal(Part{Type: "image_url"})
	assert.Error(t, err)

	// Unmarshal Part error branches
	var p Part
	assert.Error(t, p.UnmarshalJSON([]byte(`123`)))
	assert.Error(t, json.Unmarshal([]byte(`{"type":"text"}`), &p))
	assert.Error(t, json.Unmarshal([]byte(`{"type":"text","content":{"text":""}}`), &p))
	assert.Error(t, json.Unmarshal([]byte(`{"type":"image_url"}`), &p))
	assert.Error(t, json.Unmarshal([]byte(`{"type":"image","image_url":{"url":"   "}}`), &p))
	assert.Error(t, json.Unmarshal([]byte(`{"type":"image","content":{"url":""}}`), &p))

	// Unmarshal legacy "image" type with standard image_url field
	var imgPart Part
	assert.NoError(t, json.Unmarshal([]byte(`{"type":"image","image_url":{"url":"https://example.com/a.png","detail":"low"}}`), &imgPart))
	assert.NotNil(t, imgPart.ImageURL)
	assert.Equal(t, "https://example.com/a.png", imgPart.ImageURL.URL)
	assert.NotNil(t, imgPart.Content.ImageContent)
	assert.Equal(t, "low", imgPart.Content.ImageContent.Detail)

	// Content.MarshalJSON both TextContent and ImageContent branches
	textContent := Content{TextContent: &TextContent{Text: "hi"}}
	tcBytes, err := json.Marshal(&textContent)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"text":"hi"}`, string(tcBytes))

	imgContent := Content{ImageContent: &ImageContent{Url: "https://example.com/i.png", Detail: "high"}}
	icBytes, err := json.Marshal(&imgContent)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"url":"https://example.com/i.png","detail":"high"}`, string(icBytes))

	// TextContent & ImageContent UnmarshalJSON type mismatch errors
	var tc TextContent
	assert.Error(t, tc.UnmarshalJSON([]byte(`123`)))
	var ic ImageContent
	assert.Error(t, ic.UnmarshalJSON([]byte(`123`)))
}

func TestFinalizeResponses(t *testing.T) {
	tier := "default"
	resp := &ChatCompletionResponse{ServiceTier: &tier}
	got := FinalizeResponse("openai", "us-east", "gpt-5.4", resp)
	assert.Same(t, resp, got)
	assert.Contains(t, got.Id, "chatcmpl-")
	assert.NotZero(t, got.Created)
	assert.Equal(t, "gpt-5.4", got.Model)
	assert.Nil(t, got.ServiceTier)
	assert.Equal(t, "open-gemini/openai/us-east/gpt-5.4", got.SystemFingerprint)
	assert.Equal(t, "chat.completion", got.Object)

	// Stream response with empty Id and zero Created
	stream1 := &ChatCompletionStreamResponse{ServiceTier: &tier}
	got1 := FinalizeStreamResponse("claude", "global", "claude-sonnet-5-5", stream1)
	assert.Same(t, stream1, got1)
	assert.Contains(t, got1.Id, "chatcmpl-")
	assert.NotZero(t, got1.Created)
	assert.Equal(t, "claude-sonnet-5-5", got1.Model)
	assert.Nil(t, got1.ServiceTier)
	assert.Equal(t, "open-gemini/claude/global/claude-sonnet-5-5", got1.SystemFingerprint)
	assert.Equal(t, "chat.completion.chunk", got1.Object)

	// Stream response with pre-existing Id and Created preserved
	stream2 := &ChatCompletionStreamResponse{Id: "chatcmpl-fixed", Created: 1700000000}
	got2 := FinalizeStreamResponse("vertex", "us-central1", "gemini-4-carbon", stream2)
	assert.Equal(t, "chatcmpl-fixed", got2.Id)
	assert.Equal(t, int64(1700000000), got2.Created)
	assert.Equal(t, "chat.completion.chunk", got2.Object)
}

func TestChatCompletionRequest_StripGatewayExtensions(t *testing.T) {
	var nilReq *ChatCompletionRequest
	assert.Nil(t, nilReq.StripGatewayExtensions())

	allowFallbacks := false
	orig := &ChatCompletionRequest{
		Model: "ogem/auto",
		Messages: []Message{
			{Role: "user", Content: &MessageContent{String: stringPtrForTest("hi")}},
		},
		Models: []string{"gpt-6.2-sol", "claude-sonnet-5-5"},
		Provider: &ProviderRoutingPrefs{
			Order:          []string{"openai", "claude"},
			Only:           []string{"openai"},
			Ignore:         []string{"novita"},
			AllowFallbacks: &allowFallbacks,
			Sort:           "price",
			ZDR:            true,
			DataCollection: "deny",
			MaxPrice:       &ProviderMaxPrice{Prompt: 2.5, Completion: 12.0},
		},
		Transforms: []string{"middle-out"},
	}

	stripped := orig.StripGatewayExtensions()
	assert.NotSame(t, orig, stripped)
	assert.Nil(t, stripped.Models)
	assert.Nil(t, stripped.Provider)
	assert.Nil(t, stripped.Transforms)
	assert.Equal(t, orig.Model, stripped.Model)

	// Original request must not be mutated.
	assert.Len(t, orig.Models, 2)
	assert.NotNil(t, orig.Provider)
	assert.Equal(t, []string{"middle-out"}, orig.Transforms)

	// Wire JSON of stripped request must omit all gateway-only fields.
	raw, err := json.Marshal(stripped)
	assert.NoError(t, err)
	assert.NotContains(t, string(raw), `"models"`)
	assert.NotContains(t, string(raw), `"provider"`)
	assert.NotContains(t, string(raw), `"transforms"`)
	assert.NotContains(t, string(raw), `"safety_settings"`)
}

func TestPart_SetTextAndThoughtSignature(t *testing.T) {
	// SetText on nil receiver is safe no-op.
	var nilPart *Part
	nilPart.SetText("ignored")

	// SetText updates both Text and Content.TextContent so masking/JSON never diverge.
	legacyPart := Part{
		Type: "text",
		Content: Content{
			TextContent: &TextContent{Text: "secret-pii@example.com"},
		},
	}
	legacyPart.SetText("[REDACTED]")
	assert.NotNil(t, legacyPart.Text)
	assert.Equal(t, "[REDACTED]", *legacyPart.Text)
	assert.NotNil(t, legacyPart.Content.TextContent)
	assert.Equal(t, "[REDACTED]", legacyPart.Content.TextContent.Text)
	assert.Equal(t, "[REDACTED]", legacyPart.GetText())

	raw, err := json.Marshal(legacyPart)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"text","text":"[REDACTED]"}`, string(raw))

	// ThoughtSignature round-trip on Part, ToolCall, ToolCallDelta, MessageDelta.
	sigPart := Part{
		Type:             "text",
		ThoughtSignature: "sig_opaque_abc123",
	}
	sigPart.SetText("final answer")
	rawPart, err := json.Marshal(sigPart)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"text","text":"final answer","thought_signature":"sig_opaque_abc123"}`, string(rawPart))

	var decPart Part
	assert.NoError(t, json.Unmarshal(rawPart, &decPart))
	assert.Equal(t, "sig_opaque_abc123", decPart.ThoughtSignature)
	assert.Equal(t, "final answer", decPart.GetText())

	tc := ToolCall{
		Id:               "call_1",
		Type:             "function",
		Function:         &FunctionCall{Name: "lookup", Arguments: `{"k":"v"}`},
		ThoughtSignature: "sig_tc_xyz",
	}
	rawTC, err := json.Marshal(tc)
	assert.NoError(t, err)
	var decTC ToolCall
	assert.NoError(t, json.Unmarshal(rawTC, &decTC))
	assert.Equal(t, "sig_tc_xyz", decTC.ThoughtSignature)

	sigStr := "sig_delta"
	delta := MessageDelta{
		ThoughtSignature: &sigStr,
		ToolCalls:        []ToolCallDelta{{ThoughtSignature: "sig_tcd"}},
	}
	rawDelta, err := json.Marshal(delta)
	assert.NoError(t, err)
	var decDelta MessageDelta
	assert.NoError(t, json.Unmarshal(rawDelta, &decDelta))
	assert.NotNil(t, decDelta.ThoughtSignature)
	assert.Equal(t, "sig_delta", *decDelta.ThoughtSignature)
	assert.Len(t, decDelta.ToolCalls, 1)
	assert.Equal(t, "sig_tcd", decDelta.ToolCalls[0].ThoughtSignature)
}

func TestUnmarshalErrorsNeverLeakRawPayload(t *testing.T) {
	const secret = "TOP_SECRET_PROMPT_TOKEN_98765"

	var mc MessageContent
	err := json.Unmarshal([]byte(`{"leak":"`+secret+`"}`), &mc)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	assert.Contains(t, err.Error(), "expected string or array of parts")

	var p Part
	err = json.Unmarshal([]byte(`{"type":"`+secret+`"}`), &p)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var ss StopSequences
	err = json.Unmarshal([]byte(`{"secret":"`+secret+`"}`), &ss)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var tc ToolChoice
	err = json.Unmarshal([]byte(`["`+secret+`"]`), &tc)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var fc LegacyFunctionChoice
	err = json.Unmarshal([]byte(`["`+secret+`"]`), &fc)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var rd RerankDocument
	err = json.Unmarshal([]byte(`["`+secret+`"]`), &rd)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var er EmbeddingRequest
	err = json.Unmarshal([]byte(`{"model":"m","input":{"secret":"`+secret+`"}}`), &er)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var eo EmbeddingObject
	err = json.Unmarshal([]byte(`{"object":"embedding","embedding":{"secret":"`+secret+`"}}`), &eo)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var mod ModerationRequest
	err = json.Unmarshal([]byte(`{"input":{"secret":"`+secret+`"}}`), &mod)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var hp HyperparameterValue
	err = json.Unmarshal([]byte(`{"secret":"`+secret+`"}`), &hp)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var pred Prediction
	err = json.Unmarshal([]byte(`{"type":"content","content":{"secret":"`+secret+`"}}`), &pred)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var ul UserLocation
	err = json.Unmarshal([]byte(`["`+secret+`"]`), &ul)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var pr ProviderRoutingPrefs
	err = json.Unmarshal([]byte(`{"sort":["`+secret+`"]}`), &pr)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var mp ProviderMaxPrice
	err = json.Unmarshal([]byte(`{"prompt":"`+secret+`"}`), &mp)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	var pt PercentileThreshold
	err = json.Unmarshal([]byte(`"`+secret+`"`), &pt)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
}

func TestSafetySettingsAndCacheCreationTokens(t *testing.T) {
	req := &ChatCompletionRequest{
		Model: "gemini-3.8-flash",
		Messages: []Message{
			{Role: "user", Content: &MessageContent{String: stringPtrForTest("hi")}},
		},
		SafetySettings: []SafetySetting{
			{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_MEDIUM_AND_ABOVE"},
		},
	}
	raw, err := json.Marshal(req)
	assert.NoError(t, err)
	assert.Contains(t, string(raw), `"safety_settings"`)

	var dec ChatCompletionRequest
	assert.NoError(t, json.Unmarshal(raw, &dec))
	assert.Len(t, dec.SafetySettings, 1)
	assert.Equal(t, "HARM_CATEGORY_HATE_SPEECH", dec.SafetySettings[0].Category)
	assert.Equal(t, "BLOCK_MEDIUM_AND_ABOVE", dec.SafetySettings[0].Threshold)

	stripped := req.StripGatewayExtensions()
	assert.Nil(t, stripped.SafetySettings)
	assert.Len(t, req.SafetySettings, 1)

	usage := Usage{
		PromptTokens: 200,
		PromptTokensDetails: &PromptTokensDetails{
			CachedTokens:        50,
			CacheCreationTokens: 120,
		},
	}
	uRaw, err := json.Marshal(usage)
	assert.NoError(t, err)
	assert.Contains(t, string(uRaw), `"cache_creation_tokens":120`)
	var uDec Usage
	assert.NoError(t, json.Unmarshal(uRaw, &uDec))
	assert.Equal(t, int32(120), uDec.PromptTokensDetails.CacheCreationTokens)
}

func TestEmbeddingWireUnions(t *testing.T) {
	t.Run("scalar string input", func(t *testing.T) {
		var req EmbeddingRequest
		err := json.Unmarshal([]byte(`{"model":"text-embedding-3-small","input":"hello"}`), &req)
		assert.NoError(t, err)
		assert.Equal(t, []string{"hello"}, req.Input)
		assert.Equal(t, []string{"hello"}, req.InputStrings())
		assert.Empty(t, req.InputTokens)
		assert.True(t, req.HasInput())
		assert.Equal(t, 0, req.TokenInputCount())
	})

	t.Run("string array input", func(t *testing.T) {
		var req EmbeddingRequest
		err := json.Unmarshal([]byte(`{"model":"text-embedding-3-small","input":["a","b"]}`), &req)
		assert.NoError(t, err)
		assert.Equal(t, []string{"a", "b"}, req.Input)
		assert.Empty(t, req.InputTokens)
		assert.True(t, req.HasInput())

		out, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"model":"text-embedding-3-small","input":["a","b"]}`, string(out))
	})

	t.Run("single token array input round-trips", func(t *testing.T) {
		var req EmbeddingRequest
		err := json.Unmarshal([]byte(`{"model":"text-embedding-3-small","input":[1,2,3]}`), &req)
		assert.NoError(t, err)
		assert.Nil(t, req.Input)
		assert.Equal(t, [][]int{{1, 2, 3}}, req.InputTokens)
		assert.True(t, req.HasInput())
		assert.Equal(t, 3, req.TokenInputCount())

		out, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"model":"text-embedding-3-small","input":[1,2,3]}`, string(out))
	})

	t.Run("nested token arrays input round-trips", func(t *testing.T) {
		var req EmbeddingRequest
		err := json.Unmarshal([]byte(`{"model":"text-embedding-3-small","input":[[1,2],[3,4]]}`), &req)
		assert.NoError(t, err)
		assert.Nil(t, req.Input)
		assert.Equal(t, [][]int{{1, 2}, {3, 4}}, req.InputTokens)
		assert.True(t, req.HasInput())
		assert.Equal(t, 4, req.TokenInputCount())

		out, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"model":"text-embedding-3-small","input":[[1,2],[3,4]]}`, string(out))
	})

	t.Run("invalid embedding inputs rejected", func(t *testing.T) {
		for _, payload := range []string{
			`{"model":"m","input":123}`,
			`{"model":"m","input":{"a":1}}`,
			`{"model":"m","input":["a",2]}`,
			`{"model":"m","input":[1.5,2.5]}`,
			`{"model":"m","input":[-1,2]}`,
			`{"model":"m","input":[[-1]]}`,
		} {
			var req EmbeddingRequest
			assert.Error(t, json.Unmarshal([]byte(payload), &req), "payload=%s", payload)
		}
		var nilReq *EmbeddingRequest
		assert.False(t, nilReq.HasInput())
		assert.Nil(t, nilReq.InputStrings())
		assert.Equal(t, 0, nilReq.TokenInputCount())
	})

	t.Run("embedding object float and IEEE-754 little-endian base64", func(t *testing.T) {
		wantVec := []float32{0.5, -1.25, 3.0}
		encoded := EncodeBase64Embedding(wantVec)

		// Decode upstream base64 embedding string into []float32 + RawBase64.
		rawResp := `{"object":"list","model":"text-embedding-3-small","data":[{"object":"embedding","index":0,"embedding":"` + encoded + `"}],"usage":{"prompt_tokens":5,"total_tokens":5}}`
		var resp EmbeddingResponse
		assert.NoError(t, json.Unmarshal([]byte(rawResp), &resp))
		assert.Len(t, resp.Data, 1)
		assert.Equal(t, wantVec, resp.Data[0].Embedding)
		assert.Equal(t, encoded, resp.Data[0].RawBase64)
		assert.Equal(t, encoded, resp.Data[0].EncodeBase64())

		// Marshaling back preserves base64 format on the wire.
		marshaledB64, err := json.Marshal(resp)
		assert.NoError(t, err)
		assert.Contains(t, string(marshaledB64), `"`+encoded+`"`)

		// Transcoding to float format marshals JSON float array.
		resp.ApplyEncodingFormat("float")
		marshaledFloat, err := json.Marshal(resp)
		assert.NoError(t, err)
		assert.Contains(t, string(marshaledFloat), `[0.5,-1.25,3]`)

		// Transcoding back to base64 marshals base64 string.
		resp.ApplyEncodingFormat("base64")
		marshaledB64Again, err := json.Marshal(resp)
		assert.NoError(t, err)
		assert.Contains(t, string(marshaledB64Again), `"`+encoded+`"`)
	})

	t.Run("invalid base64 embeddings rejected fail-closed", func(t *testing.T) {
		// Invalid base64
		_, err := DecodeBase64Embedding("%%%not-base64%%%")
		assert.Error(t, err)
		// Misaligned byte length (3 bytes, not multiple of 4)
		_, err = DecodeBase64Embedding("YWJj")
		assert.Error(t, err)
		// NaN and +Inf IEEE-754 float32 values rejected fail-closed.
		var obj EmbeddingObject
		assert.Error(t, json.Unmarshal([]byte(`{"object":"embedding","index":0,"embedding":"YWJj"}`), &obj))
		// 0x7f800000 (+Inf) LE bytes: 00 00 80 7f -> "AACAfw=="
		_, err = DecodeBase64Embedding("AACAfw==")
		assert.Error(t, err)
		// 0x7fc00000 (qNaN) LE bytes: 00 00 c0 7f -> "AADAfw=="
		_, err = DecodeBase64Embedding("AADAfw==")
		assert.Error(t, err)
		assert.Error(t, json.Unmarshal([]byte(`{"object":"embedding","index":0,"embedding":"AADAfw=="}`), &obj))
	})
}

func stringPtrForTest(s string) *string { return &s }

func boolPtrForTest(b bool) *bool { return &b }

func int32PtrForTest(v int32) *int32 { return &v }

func int64PtrForTest(v int64) *int64 { return &v }

func float32PtrForTest(v float32) *float32 { return &v }

func float64PtrForTest(v float64) *float64 { return &v }

func TestLogprobBytesIntegerArray(t *testing.T) {
	lp := Logprob{
		Token:   "He",
		Logprob: -0.1,
		Bytes:   []int{72, 101},
		TopLogprobs: []TopLogprob{
			{Token: "Hi", Logprob: -0.5, Bytes: []int{72, 105}},
		},
	}
	raw, err := json.Marshal(lp)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"token":"He","logprob":-0.1,"bytes":[72,101],"top_logprobs":[{"token":"Hi","logprob":-0.5,"bytes":[72,105]}]}`, string(raw))

	var dec Logprob
	assert.NoError(t, json.Unmarshal(raw, &dec))
	assert.Equal(t, []int{72, 101}, dec.Bytes)
	assert.Len(t, dec.TopLogprobs, 1)
	assert.Equal(t, []int{72, 105}, dec.TopLogprobs[0].Bytes)
}

func TestWebSearchOptionsAndUserLocation(t *testing.T) {
	t.Run("structured approximate user_location round-trip", func(t *testing.T) {
		input := `{
			"search_context_size": "high",
			"user_location": {
				"type": "approximate",
				"approximate": {
					"city": "Seoul",
					"country": "KR",
					"region": "Seoul",
					"timezone": "Asia/Seoul"
				}
			}
		}`
		var opts WebSearchOptions
		assert.NoError(t, json.Unmarshal([]byte(input), &opts))
		assert.NotNil(t, opts.SearchContextSize)
		assert.Equal(t, "high", *opts.SearchContextSize)
		assert.NotNil(t, opts.UserLocation)
		assert.Equal(t, "approximate", opts.UserLocation.Type)
		assert.NotNil(t, opts.UserLocation.Approximate)
		assert.Equal(t, "Seoul", *opts.UserLocation.Approximate.City)
		assert.Equal(t, "KR", *opts.UserLocation.Approximate.Country)
		assert.Equal(t, "Asia/Seoul", *opts.UserLocation.Approximate.Timezone)

		raw, err := json.Marshal(opts)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))
	})

	t.Run("legacy string user_location fallback and null", func(t *testing.T) {
		var opts WebSearchOptions
		assert.NoError(t, json.Unmarshal([]byte(`{"user_location":"US"}`), &opts))
		assert.NotNil(t, opts.UserLocation)
		assert.Equal(t, "approximate", opts.UserLocation.Type)
		assert.NotNil(t, opts.UserLocation.Approximate)
		assert.Equal(t, "US", *opts.UserLocation.Approximate.Country)

		var ul UserLocation
		assert.NoError(t, json.Unmarshal([]byte(`null`), &ul))
		assert.Equal(t, "", ul.Type)
		assert.Nil(t, ul.Approximate)

		assert.NoError(t, json.Unmarshal([]byte(`""`), &ul))
		assert.Equal(t, "", ul.Type)
		assert.Nil(t, ul.Approximate)

		assert.Error(t, json.Unmarshal([]byte(`123`), &ul))
	})
}

func TestPredictionJSON(t *testing.T) {
	t.Run("string content and default type on marshal", func(t *testing.T) {
		pred := Prediction{
			Content: &MessageContent{String: stringPtrForTest("static code")},
		}
		raw, err := json.Marshal(pred)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"type":"content","content":"static code"}`, string(raw))

		var dec Prediction
		assert.NoError(t, json.Unmarshal(raw, &dec))
		assert.Equal(t, "content", dec.Type)
		assert.NotNil(t, dec.Content)
		assert.NotNil(t, dec.Content.String)
		assert.Equal(t, "static code", *dec.Content.String)
	})

	t.Run("parts array content round-trip", func(t *testing.T) {
		input := `{"type":"content","content":[{"type":"text","text":"part 1"},{"type":"text","text":"part 2"}]}`
		var dec Prediction
		assert.NoError(t, json.Unmarshal([]byte(input), &dec))
		assert.Equal(t, "content", dec.Type)
		assert.NotNil(t, dec.Content)
		assert.Len(t, dec.Content.Parts, 2)
		assert.Equal(t, "part 1", dec.Content.Parts[0].GetText())

		raw, err := json.Marshal(dec)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))
	})

	t.Run("null content and invalid payloads", func(t *testing.T) {
		var dec Prediction
		assert.NoError(t, json.Unmarshal([]byte(`{"type":"content","content":null}`), &dec))
		assert.Nil(t, dec.Content)

		assert.Error(t, json.Unmarshal([]byte(`123`), &dec))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"content","content":42}`), &dec))
	})
}

func TestModerationRequestAndResponsePolymorphic(t *testing.T) {
	t.Run("single string input round-trips and populates Input", func(t *testing.T) {
		var req ModerationRequest
		assert.NoError(t, json.Unmarshal([]byte(`{"model":"omni-moderation-latest","input":"hello"}`), &req))
		assert.True(t, req.HasInput())
		assert.Equal(t, []string{"hello"}, req.Input)
		assert.Empty(t, req.MultiModalInput)

		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"model":"omni-moderation-latest","input":"hello"}`, string(raw))
	})

	t.Run("string array input round-trips", func(t *testing.T) {
		var req ModerationRequest
		assert.NoError(t, json.Unmarshal([]byte(`{"input":["one","two"]}`), &req))
		assert.True(t, req.HasInput())
		assert.Equal(t, []string{"one", "two"}, req.Input)

		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"input":["one","two"]}`, string(raw))
	})

	t.Run("multimodal omni-moderation input round-trips", func(t *testing.T) {
		input := `{
			"model": "omni-moderation-latest",
			"input": [
				{"type": "text", "text": "check this"},
				{"type": "image_url", "image_url": {"url": "https://example.com/pic.png"}}
			]
		}`
		var req ModerationRequest
		assert.NoError(t, json.Unmarshal([]byte(input), &req))
		assert.True(t, req.HasInput())
		assert.Empty(t, req.Input)
		assert.Len(t, req.MultiModalInput, 2)
		assert.Equal(t, "text", req.MultiModalInput[0].Type)
		assert.Equal(t, "check this", *req.MultiModalInput[0].Text)
		assert.Equal(t, "image_url", req.MultiModalInput[1].Type)
		assert.Equal(t, "https://example.com/pic.png", req.MultiModalInput[1].ImageURL.URL)

		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))
	})

	t.Run("null, empty, nil receiver, and invalid moderation inputs", func(t *testing.T) {
		var nilReq *ModerationRequest
		assert.False(t, nilReq.HasInput())

		var req ModerationRequest
		assert.NoError(t, json.Unmarshal([]byte(`{"input":null}`), &req))
		assert.False(t, req.HasInput())

		assert.NoError(t, json.Unmarshal([]byte(`{"input":[]}`), &req))
		assert.False(t, req.HasInput())

		for _, payload := range []string{
			`123`,
			`{"input":123}`,
			`{"input":[123]}`,
			`{"input":["a",1]}`,
			`{"input":[{"type":"text"}]}`,
			`{"input":[{"type":"image_url","image_url":{"url":"  "}}]}`,
			`{"input":[{"type":"audio"}]}`,
		} {
			var bad ModerationRequest
			assert.Error(t, json.Unmarshal([]byte(payload), &bad), "payload=%s", payload)
		}
	})

	t.Run("moderation response illicit categories and applied input types", func(t *testing.T) {
		input := `{
			"id": "modr-123",
			"model": "omni-moderation-latest",
			"results": [{
				"flagged": true,
				"categories": {
					"sexual": false,
					"hate": false,
					"harassment": false,
					"self-harm": false,
					"sexual/minors": false,
					"hate/threatening": false,
					"violence/graphic": false,
					"self-harm/intent": false,
					"self-harm/instructions": false,
					"harassment/threatening": false,
					"violence": false,
					"illicit": true,
					"illicit/violent": true
				},
				"category_scores": {
					"sexual": 0,
					"hate": 0,
					"harassment": 0,
					"self-harm": 0,
					"sexual/minors": 0,
					"hate/threatening": 0,
					"violence/graphic": 0,
					"self-harm/intent": 0,
					"self-harm/instructions": 0,
					"harassment/threatening": 0,
					"violence": 0,
					"illicit": 0.91,
					"illicit/violent": 0.85
				},
				"category_applied_input_types": {
					"illicit": ["text"],
					"illicit/violent": ["text", "image"]
				}
			}]
		}`
		var resp ModerationResponse
		assert.NoError(t, json.Unmarshal([]byte(input), &resp))
		assert.Len(t, resp.Results, 1)
		assert.True(t, resp.Results[0].Categories.Illicit)
		assert.True(t, resp.Results[0].Categories.IllicitViolent)
		assert.InDelta(t, 0.91, float64(resp.Results[0].CategoryScores.Illicit), 1e-4)
		assert.InDelta(t, 0.85, float64(resp.Results[0].CategoryScores.IllicitViolent), 1e-4)
		assert.Equal(t, []string{"text", "image"}, resp.Results[0].CategoryAppliedInputTypes["illicit/violent"])
	})
}

func TestFineTuningHyperparametersAndCheckpoint(t *testing.T) {
	t.Run("hyperparameters union string, int, float, and null", func(t *testing.T) {
		input := `{
			"training_file": "file-123",
			"model": "gpt-4.1-mini",
			"hyperparameters": {
				"batch_size": "auto",
				"n_epochs": 3,
				"learning_rate_multiplier": 1.5
			},
			"method": {"type": "dpo", "dpo": {"hyperparameters": {"beta": 0.1}}},
			"metadata": {"env": "staging"}
		}`
		var req FineTuningJobRequest
		assert.NoError(t, json.Unmarshal([]byte(input), &req))
		assert.NotNil(t, req.Hyperparameters)
		assert.NotNil(t, req.Hyperparameters.BatchSize.String)
		assert.Equal(t, "auto", *req.Hyperparameters.BatchSize.String)
		assert.NotNil(t, req.Hyperparameters.NEpochs.Int)
		assert.Equal(t, int64(3), *req.Hyperparameters.NEpochs.Int)
		assert.NotNil(t, req.Hyperparameters.LearningRateMultiplier.Float)
		assert.InDelta(t, 1.5, *req.Hyperparameters.LearningRateMultiplier.Float, 1e-9)
		assert.Equal(t, "staging", req.Metadata["env"])
		assert.JSONEq(t, `{"type":"dpo","dpo":{"hyperparameters":{"beta":0.1}}}`, string(req.Method))

		raw, err := json.Marshal(req)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		// Zero HyperparameterValue marshals to null; scientific notation decodes to Float.
		zeroRaw, err := json.Marshal(HyperparameterValue{})
		assert.NoError(t, err)
		assert.Equal(t, "null", string(zeroRaw))

		var sci HyperparameterValue
		assert.NoError(t, json.Unmarshal([]byte(`1e-4`), &sci))
		assert.NotNil(t, sci.Float)
		assert.InDelta(t, 1e-4, *sci.Float, 1e-12)

		var nullVal HyperparameterValue
		assert.NoError(t, json.Unmarshal([]byte(`null`), &nullVal))
		assert.Nil(t, nullVal.String)
		assert.Nil(t, nullVal.Int)
		assert.Nil(t, nullVal.Float)

		for _, bad := range []string{`true`, `{}`, `[]`, `1 2`} {
			var hp HyperparameterValue
			assert.Error(t, hp.UnmarshalJSON([]byte(bad)), "input=%s", bad)
		}
	})

	t.Run("checkpoint uses fine_tuned_model_checkpoint tag and job supports method/metadata", func(t *testing.T) {
		ckptJSON := `{
			"id": "ftckpt-1",
			"object": "fine_tuning.job.checkpoint",
			"created_at": 1700000000,
			"fine_tuned_model_checkpoint": "ft:gpt-4.1-mini:org::abc:ckpt-step-100",
			"fine_tuning_job_id": "ftjob-1",
			"metrics": {"step": 100},
			"step_number": 100
		}`
		var ckpt FineTuningJobCheckpoint
		assert.NoError(t, json.Unmarshal([]byte(ckptJSON), &ckpt))
		assert.Equal(t, "ft:gpt-4.1-mini:org::abc:ckpt-step-100", ckpt.FineTunedModel)

		rawCkpt, err := json.Marshal(ckpt)
		assert.NoError(t, err)
		assert.Contains(t, string(rawCkpt), `"fine_tuned_model_checkpoint"`)
		assert.NotContains(t, string(rawCkpt), `"fine_tuned_model":`)

		job := FineTuningJob{
			ID:       "ftjob-1",
			Method:   json.RawMessage(`{"type":"supervised"}`),
			Metadata: map[string]string{"owner": "ml"},
		}
		rawJob, err := json.Marshal(job)
		assert.NoError(t, err)
		var decJob FineTuningJob
		assert.NoError(t, json.Unmarshal(rawJob, &decJob))
		assert.JSONEq(t, `{"type":"supervised"}`, string(decJob.Method))
		assert.Equal(t, "ml", decJob.Metadata["owner"])
	})
}

func TestPartExtendedTypes(t *testing.T) {
	t.Run("thought part with text, legacy content, and signature-only", func(t *testing.T) {
		input := `{"type":"thought","text":"step 1","thought_signature":"sig-1"}`
		var p Part
		assert.NoError(t, json.Unmarshal([]byte(input), &p))
		assert.Equal(t, "thought", p.Type)
		assert.Equal(t, "step 1", p.GetText())
		assert.Equal(t, "sig-1", p.ThoughtSignature)
		raw, err := json.Marshal(p)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		// Legacy content fallback for thought.
		var pLegacy Part
		assert.NoError(t, json.Unmarshal([]byte(`{"type":"thought","content":{"text":"legacy thought"}}`), &pLegacy))
		assert.Equal(t, "legacy thought", pLegacy.GetText())

		// Thought built with Content.TextContent only marshals text cleanly.
		pContentOnly := Part{Type: "thought", Content: Content{TextContent: &TextContent{Text: "inner"}}}
		rawContentOnly, err := json.Marshal(pContentOnly)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"type":"thought","text":"inner"}`, string(rawContentOnly))

		// Signature-only thought.
		var pSig Part
		assert.NoError(t, json.Unmarshal([]byte(`{"type":"thought","thought_signature":"sig-only"}`), &pSig))
		assert.Nil(t, pSig.Text)
		assert.Equal(t, "sig-only", pSig.ThoughtSignature)

		// Missing both text and signature rejected.
		assert.Error(t, json.Unmarshal([]byte(`{"type":"thought"}`), &p))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"thought","content":{"text":""}}`), &p))
	})

	t.Run("input_audio part", func(t *testing.T) {
		input := `{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}`
		var p Part
		assert.NoError(t, json.Unmarshal([]byte(input), &p))
		assert.NotNil(t, p.InputAudio)
		assert.Equal(t, "UklGRg==", p.InputAudio.Data)
		assert.Equal(t, "wav", p.InputAudio.Format)
		raw, err := json.Marshal(p)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		assert.Error(t, json.Unmarshal([]byte(`{"type":"input_audio"}`), &p))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"input_audio","input_audio":{"data":"","format":"wav"}}`), &p))
		_, err = json.Marshal(Part{Type: "input_audio"})
		assert.Error(t, err)
	})

	t.Run("file part", func(t *testing.T) {
		input := `{"type":"file","file":{"file_id":"file-abc","filename":"doc.pdf"}}`
		var p Part
		assert.NoError(t, json.Unmarshal([]byte(input), &p))
		assert.NotNil(t, p.File)
		assert.Equal(t, "file-abc", p.File.FileID)
		assert.Equal(t, "doc.pdf", p.File.Filename)
		raw, err := json.Marshal(p)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		var pData Part
		assert.NoError(t, json.Unmarshal([]byte(`{"type":"file","file":{"file_data":"JVBERi0="}}`), &pData))
		assert.Equal(t, "JVBERi0=", pData.File.FileData)

		assert.Error(t, json.Unmarshal([]byte(`{"type":"file"}`), &p))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"file","file":{"filename":"only-name.pdf"}}`), &p))
		_, err = json.Marshal(Part{Type: "file"})
		assert.Error(t, err)
	})

	t.Run("refusal part", func(t *testing.T) {
		input := `{"type":"refusal","refusal":"cannot comply"}`
		var p Part
		assert.NoError(t, json.Unmarshal([]byte(input), &p))
		assert.NotNil(t, p.Refusal)
		assert.Equal(t, "cannot comply", *p.Refusal)
		raw, err := json.Marshal(p)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		assert.Error(t, json.Unmarshal([]byte(`{"type":"refusal"}`), &p))
		_, err = json.Marshal(Part{Type: "refusal"})
		assert.Error(t, err)
	})

	t.Run("document part canonical and Anthropic inline source", func(t *testing.T) {
		input := `{"type":"document","document":{"source_type":"base64","media_type":"application/pdf","data":"JVBERi0=","title":"Report","context":"Q4","citations_enabled":true}}`
		var p Part
		assert.NoError(t, json.Unmarshal([]byte(input), &p))
		assert.NotNil(t, p.Document)
		assert.Equal(t, "base64", p.Document.SourceType)
		assert.Equal(t, "application/pdf", p.Document.MediaType)
		assert.Equal(t, "JVBERi0=", p.Document.Data)
		assert.Equal(t, "Report", p.Document.Title)
		assert.Equal(t, "Q4", p.Document.Context)
		assert.NotNil(t, p.Document.CitationsEnabled)
		assert.True(t, *p.Document.CitationsEnabled)

		raw, err := json.Marshal(p)
		assert.NoError(t, err)
		assert.JSONEq(t, input, string(raw))

		// Anthropic inline source fallback.
		anthInput := `{"type":"document","source":{"type":"url","url":"https://example.com/spec.pdf"},"title":"Spec","citations":{"enabled":true}}`
		var pAnth Part
		assert.NoError(t, json.Unmarshal([]byte(anthInput), &pAnth))
		assert.NotNil(t, pAnth.Document)
		assert.Equal(t, "url", pAnth.Document.SourceType)
		assert.Equal(t, "https://example.com/spec.pdf", pAnth.Document.URL)
		assert.Equal(t, "Spec", pAnth.Document.Title)
		assert.NotNil(t, pAnth.Document.CitationsEnabled)
		assert.True(t, *pAnth.Document.CitationsEnabled)

		assert.Error(t, json.Unmarshal([]byte(`{"type":"document"}`), &p))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"document","document":{"title":"empty"}}`), &p))
		assert.Error(t, json.Unmarshal([]byte(`{"type":"document","source":{"type":"base64"}}`), &p))
		_, err = json.Marshal(Part{Type: "document"})
		assert.Error(t, err)
	})
}

func TestMessageAndDeltaReasoningFallbackAndExtras(t *testing.T) {
	// Groq/OpenRouter "reasoning" falls back into ReasoningContent.
	var msg Message
	assert.NoError(t, json.Unmarshal([]byte(`{"role":"assistant","content":"42","reasoning":"thinking out loud","cache_control":{"type":"ephemeral"}}`), &msg))
	assert.NotNil(t, msg.ReasoningContent)
	assert.Equal(t, "thinking out loud", *msg.ReasoningContent)
	assert.NotNil(t, msg.CacheControl)
	assert.Equal(t, "ephemeral", msg.CacheControl.Type)

	// Explicit non-empty reasoning_content takes precedence over reasoning.
	var msgBoth Message
	assert.NoError(t, json.Unmarshal([]byte(`{"role":"assistant","reasoning_content":"primary","reasoning":"fallback"}`), &msgBoth))
	assert.Equal(t, "primary", *msgBoth.ReasoningContent)

	// Empty reasoning_content falls back to non-empty reasoning.
	var msgEmptyRC Message
	assert.NoError(t, json.Unmarshal([]byte(`{"role":"assistant","reasoning_content":"","reasoning":"fallback"}`), &msgEmptyRC))
	assert.Equal(t, "fallback", *msgEmptyRC.ReasoningContent)

	// Invalid Message JSON returns error.
	assert.Error(t, json.Unmarshal([]byte(`123`), &msg))

	// Internal Message fields excluded from wire JSON.
	msg.ThinkingBlocks = []ThinkingBlock{{Type: "thinking", Thinking: "secret", Signature: "sig"}}
	msg.IsError = boolPtrForTest(true)
	rawMsg, err := json.Marshal(msg)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawMsg), "ThinkingBlocks")
	assert.NotContains(t, string(rawMsg), "IsError")

	// MessageDelta reasoning fallback + audio + RedactedThinkingData excluded.
	var delta MessageDelta
	assert.NoError(t, json.Unmarshal([]byte(`{"content":"hi","reasoning":"delta thought","audio":{"id":"aud-1","transcript":"hi"}}`), &delta))
	assert.NotNil(t, delta.ReasoningContent)
	assert.Equal(t, "delta thought", *delta.ReasoningContent)
	assert.NotNil(t, delta.Audio)
	assert.Equal(t, "aud-1", *delta.Audio.Id)

	var deltaBoth MessageDelta
	assert.NoError(t, json.Unmarshal([]byte(`{"reasoning_content":"primary","reasoning":"secondary"}`), &deltaBoth))
	assert.Equal(t, "primary", *deltaBoth.ReasoningContent)

	var deltaEmptyRC MessageDelta
	assert.NoError(t, json.Unmarshal([]byte(`{"reasoning_content":"","reasoning":"secondary"}`), &deltaEmptyRC))
	assert.Equal(t, "secondary", *deltaEmptyRC.ReasoningContent)

	assert.Error(t, json.Unmarshal([]byte(`123`), &delta))

	delta.RedactedThinkingData = stringPtrForTest("opaque-redacted")
	rawDelta, err := json.Marshal(delta)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawDelta), "opaque-redacted")
}

func TestToolCustomAndCacheControl(t *testing.T) {
	fnTool := Tool{
		Type:         "function",
		Function:     FunctionTool{Name: "get_weather"},
		CacheControl: &CacheControl{Type: "ephemeral"},
		RawAnthropic: json.RawMessage(`{"type":"web_search_20250305"}`),
	}
	rawFn, err := json.Marshal(fnTool)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"function","function":{"name":"get_weather"},"cache_control":{"type":"ephemeral"}}`, string(rawFn))
	assert.NotContains(t, string(rawFn), "web_search_20250305")

	customTool := Tool{
		Type:         "custom",
		Custom:       json.RawMessage(`{"name":"sql_exec","description":"Run SQL"}`),
		CacheControl: &CacheControl{Type: "ephemeral"},
	}
	rawCustom, err := json.Marshal(customTool)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"type":"custom","custom":{"name":"sql_exec","description":"Run SQL"},"cache_control":{"type":"ephemeral"}}`, string(rawCustom))
}

func TestProviderRoutingPrefsExtensions(t *testing.T) {
	t.Run("sort object form, thresholds, quantizations, and string/numeric max_price", func(t *testing.T) {
		input := `{
			"order": ["openai", "anthropic"],
			"require_parameters": true,
			"sort": {"by": "throughput", "partition": "none"},
			"quantizations": ["fp8", "bf16"],
			"max_price": {"prompt": "2.5", "completion": 10.0, "image": "0.04", "request": 0.001},
			"preferred_min_throughput": {"p50": 50, "p90": 30},
			"preferred_max_latency": 1.25
		}`
		var prefs ProviderRoutingPrefs
		assert.NoError(t, json.Unmarshal([]byte(input), &prefs))
		assert.Equal(t, []string{"openai", "anthropic"}, prefs.Order)
		assert.True(t, prefs.RequireParameters)
		assert.Equal(t, "throughput", prefs.Sort)
		assert.Equal(t, "none", prefs.SortPartition)
		assert.Equal(t, []string{"fp8", "bf16"}, prefs.Quantizations)
		assert.NotNil(t, prefs.MaxPrice)
		assert.InDelta(t, 2.5, prefs.MaxPrice.Prompt, 1e-9)
		assert.InDelta(t, 10.0, prefs.MaxPrice.Completion, 1e-9)
		assert.InDelta(t, 0.04, prefs.MaxPrice.Image, 1e-9)
		assert.InDelta(t, 0.001, prefs.MaxPrice.Request, 1e-9)
		assert.NotNil(t, prefs.PreferredMinThroughput)
		assert.InDelta(t, 50, *prefs.PreferredMinThroughput.P50, 1e-9)
		assert.InDelta(t, 30, *prefs.PreferredMinThroughput.P90, 1e-9)
		assert.NotNil(t, prefs.PreferredMaxLatency)
		assert.NotNil(t, prefs.PreferredMaxLatency.Value)
		assert.InDelta(t, 1.25, *prefs.PreferredMaxLatency.Value, 1e-9)

		raw, err := json.Marshal(prefs)
		assert.NoError(t, err)
		var roundTrip ProviderRoutingPrefs
		assert.NoError(t, json.Unmarshal(raw, &roundTrip))
		assert.Equal(t, "throughput", roundTrip.Sort)
		assert.Equal(t, "none", roundTrip.SortPartition)
		assert.InDelta(t, 50, *roundTrip.PreferredMinThroughput.P50, 1e-9)
		assert.InDelta(t, 1.25, *roundTrip.PreferredMaxLatency.Value, 1e-9)
	})

	t.Run("sort string form, null, and error cases", func(t *testing.T) {
		var prefs ProviderRoutingPrefs
		assert.NoError(t, json.Unmarshal([]byte(`{"sort":"price"}`), &prefs))
		assert.Equal(t, "price", prefs.Sort)
		assert.Equal(t, "", prefs.SortPartition)
		raw, err := json.Marshal(prefs)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"sort":"price"}`, string(raw))

		assert.NoError(t, json.Unmarshal([]byte(`{"sort":null}`), &prefs))
		assert.Equal(t, "", prefs.Sort)

		assert.Error(t, json.Unmarshal([]byte(`123`), &prefs))
		assert.Error(t, json.Unmarshal([]byte(`{"sort":123}`), &prefs))
		assert.Error(t, json.Unmarshal([]byte(`{"sort":{"by":123}}`), &prefs))

		// ProviderMaxPrice error branches & nulls
		var mp ProviderMaxPrice
		assert.NoError(t, json.Unmarshal([]byte(`{"prompt":null,"completion":1.5}`), &mp))
		assert.InDelta(t, 0, mp.Prompt, 1e-9)
		assert.InDelta(t, 1.5, mp.Completion, 1e-9)
		assert.Error(t, json.Unmarshal([]byte(`123`), &mp))
		assert.Error(t, json.Unmarshal([]byte(`{"prompt":"NaN"}`), &mp))
		assert.Error(t, json.Unmarshal([]byte(`{"completion":"abc"}`), &mp))
		assert.Error(t, json.Unmarshal([]byte(`{"image":{}}`), &mp))
		assert.Error(t, json.Unmarshal([]byte(`{"request":"Inf"}`), &mp))

		// PercentileThreshold null and error branches
		var pt PercentileThreshold
		assert.NoError(t, json.Unmarshal([]byte(`null`), &pt))
		assert.Nil(t, pt.Value)
		assert.Nil(t, pt.P50)
		assert.Error(t, json.Unmarshal([]byte(`{"p50":"bad"}`), &pt))
		assert.Error(t, json.Unmarshal([]byte(`"not-a-num"`), &pt))
	})
}

func TestOpenRouterPluginAndRequestExtensionsAndStripping(t *testing.T) {
	// OpenRouterPlugin with standard + extra fields round-trip.
	pluginJSON := `{"id":"web","enabled":true,"max_results":5,"search_prompt":"cite sources","engine":"exa","pdf":{"engine":"pdf-text"},"custom_flag":true}`
	var plugin OpenRouterPlugin
	assert.NoError(t, json.Unmarshal([]byte(pluginJSON), &plugin))
	assert.Equal(t, "web", plugin.ID)
	assert.True(t, *plugin.Enabled)
	assert.Equal(t, int32(5), *plugin.MaxResults)
	assert.Equal(t, "cite sources", plugin.SearchPrompt)
	assert.Equal(t, "exa", plugin.Engine)
	assert.JSONEq(t, `{"engine":"pdf-text"}`, string(plugin.PDF))
	assert.JSONEq(t, `true`, string(plugin.Extra["custom_flag"]))

	rawPlugin, err := json.Marshal(plugin)
	assert.NoError(t, err)
	assert.JSONEq(t, pluginJSON, string(rawPlugin))

	// Plugin without Extra uses fast alias path.
	simplePlugin := OpenRouterPlugin{ID: "response-healing"}
	rawSimple, err := json.Marshal(simplePlugin)
	assert.NoError(t, err)
	assert.JSONEq(t, `{"id":"response-healing"}`, string(rawSimple))

	// Plugin error branches.
	for _, bad := range []string{
		`123`,
		`{"id":123}`,
		`{"enabled":"yes"}`,
		`{"max_results":"five"}`,
		`{"search_prompt":123}`,
		`{"engine":123}`,
	} {
		var p OpenRouterPlugin
		assert.Error(t, json.Unmarshal([]byte(bad), &p), "bad=%s", bad)
	}

	// Nil receivers for Strip helpers.
	var nilReq *ChatCompletionRequest
	assert.Nil(t, nilReq.StripGatewayExtensionsPreserveSafety())
	assert.Nil(t, nilReq.StripOpenAIIncompatibleFields())

	// Full request with all new OpenAI, Gemini, OpenRouter, and Anthropic fields.
	orig := &ChatCompletionRequest{
		Model:                "gpt-5.4",
		PromptCacheKey:       stringPtrForTest("cache-key-1"),
		PromptCacheRetention: stringPtrForTest("24h"),
		SafetyIdentifier:     stringPtrForTest("user-hash-1"),
		Verbosity:            stringPtrForTest("low"),
		TopK:                 float32PtrForTest(40),
		ResponseModalities:   []string{"TEXT", "IMAGE"},
		CacheControl:         &CacheControl{Type: "ephemeral"},
		Thinking: &ThinkingConfig{
			Type:            "enabled",
			BudgetTokens:    int32PtrForTest(2048),
			ThinkingLevel:   "high",
			IncludeThoughts: boolPtrForTest(true),
			Display:         "summarized",
		},
		StreamOptions: &StreamOptions{
			IncludeUsage:       boolPtrForTest(true),
			IncludeObfuscation: boolPtrForTest(false),
		},
		SafetySettings: []SafetySetting{
			{Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Threshold: "BLOCK_ONLY_HIGH", Method: "PROBABILITY"},
		},
		Models:           []string{"gpt-5.4", "claude-sonnet-5-5"},
		Provider:         &ProviderRoutingPrefs{Sort: "price"},
		Transforms:       []string{"middle-out"},
		Reasoning:        &OpenRouterReasoning{Effort: "high", MaxTokens: int32PtrForTest(4096), Exclude: boolPtrForTest(false), Enabled: boolPtrForTest(true)},
		Plugins:          []OpenRouterPlugin{plugin},
		Route:            "fallback",
		Usage:            &OpenRouterUsageConfig{Include: true},
		AnthropicBeta:    "interleaved-thinking-2025-05-14",
		AnthropicVersion: "2023-06-01",
		AnthropicExtra:   &AnthropicRequestExtras{Speed: "fast"},
		Messages: []Message{
			{
				Role:             "assistant",
				ReasoningContent: stringPtrForTest("chain of thought"),
				CacheControl:     &CacheControl{Type: "ephemeral"},
				Content: &MessageContent{
					Parts: []Part{
						{
							Type:             "text",
							Text:             stringPtrForTest("hello"),
							CacheControl:     &CacheControl{Type: "ephemeral"},
							ThoughtSignature: "sig-part",
						},
					},
				},
				ToolCalls: []ToolCall{
					{
						Id:               "call_1",
						Type:             "function",
						Function:         &FunctionCall{Name: "search", Arguments: `{}`},
						ThoughtSignature: "sig-call",
					},
				},
			},
		},
		Tools: []Tool{
			{
				Type:         "function",
				Function:     FunctionTool{Name: "search"},
				CacheControl: &CacheControl{Type: "ephemeral"},
			},
		},
	}

	// Internal Anthropic fields are excluded from JSON.
	rawOrig, err := json.Marshal(orig)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawOrig), "interleaved-thinking")
	assert.NotContains(t, string(rawOrig), "AnthropicExtra")
	assert.Contains(t, string(rawOrig), `"prompt_cache_key":"cache-key-1"`)
	assert.Contains(t, string(rawOrig), `"include_obfuscation":false`)
	assert.Contains(t, string(rawOrig), `"thinking_level":"high"`)
	assert.Contains(t, string(rawOrig), `"method":"PROBABILITY"`)

	// StripGatewayExtensionsPreserveSafety clears OpenRouter/gateway fields but keeps SafetySettings.
	preserveSafety := orig.StripGatewayExtensionsPreserveSafety()
	assert.Nil(t, preserveSafety.Models)
	assert.Nil(t, preserveSafety.Provider)
	assert.Nil(t, preserveSafety.Transforms)
	assert.Nil(t, preserveSafety.Reasoning)
	assert.Nil(t, preserveSafety.Plugins)
	assert.Equal(t, "", preserveSafety.Route)
	assert.Nil(t, preserveSafety.Usage)
	assert.Len(t, preserveSafety.SafetySettings, 1)

	// StripGatewayExtensions clears SafetySettings too.
	strippedGW := orig.StripGatewayExtensions()
	assert.Nil(t, strippedGW.SafetySettings)
	assert.Nil(t, strippedGW.Reasoning)
	assert.Nil(t, strippedGW.Plugins)
	assert.Equal(t, "", strippedGW.Route)
	assert.Nil(t, strippedGW.Usage)

	// StripOpenAIIncompatibleFields strips top-level + nested fields without mutating orig.
	strippedOAI := orig.StripOpenAIIncompatibleFields()
	assert.Nil(t, strippedOAI.Models)
	assert.Nil(t, strippedOAI.Provider)
	assert.Nil(t, strippedOAI.Transforms)
	assert.Nil(t, strippedOAI.CacheControl)
	assert.Nil(t, strippedOAI.Thinking)
	assert.Nil(t, strippedOAI.TopK)
	assert.Nil(t, strippedOAI.ResponseModalities)
	assert.Nil(t, strippedOAI.SafetySettings)
	assert.Nil(t, strippedOAI.Reasoning)
	assert.Nil(t, strippedOAI.Plugins)
	assert.Equal(t, "", strippedOAI.Route)
	assert.Nil(t, strippedOAI.Usage)
	assert.Equal(t, "cache-key-1", *strippedOAI.PromptCacheKey)
	assert.Nil(t, strippedOAI.Messages[0].ReasoningContent)
	assert.Nil(t, strippedOAI.Messages[0].CacheControl)
	assert.Nil(t, strippedOAI.Messages[0].Content.Parts[0].CacheControl)
	assert.Equal(t, "", strippedOAI.Messages[0].Content.Parts[0].ThoughtSignature)
	assert.Equal(t, "", strippedOAI.Messages[0].ToolCalls[0].ThoughtSignature)
	assert.Nil(t, strippedOAI.Tools[0].CacheControl)

	// Original request and nested slices must remain untouched.
	assert.NotNil(t, orig.CacheControl)
	assert.NotNil(t, orig.Thinking)
	assert.NotNil(t, orig.TopK)
	assert.Len(t, orig.ResponseModalities, 2)
	assert.NotNil(t, orig.Messages[0].ReasoningContent)
	assert.NotNil(t, orig.Messages[0].CacheControl)
	assert.NotNil(t, orig.Messages[0].Content.Parts[0].CacheControl)
	assert.Equal(t, "sig-part", orig.Messages[0].Content.Parts[0].ThoughtSignature)
	assert.Equal(t, "sig-call", orig.Messages[0].ToolCalls[0].ThoughtSignature)
	assert.NotNil(t, orig.Tools[0].CacheControl)

	// Wire JSON of stripped OpenAI request contains none of the stripped keys.
	rawOAI, err := json.Marshal(strippedOAI)
	assert.NoError(t, err)
	for _, forbidden := range []string{
		`"cache_control"`, `"thinking"`, `"top_k"`, `"response_modalities"`,
		`"safety_settings"`, `"reasoning"`, `"plugins"`, `"route"`, `"usage"`,
		`"thought_signature"`, `"reasoning_content"`, `"models"`, `"provider"`, `"transforms"`,
	} {
		assert.NotContains(t, string(rawOAI), forbidden)
	}
}

func TestUsageChoiceMediaBatchFileExtensions(t *testing.T) {
	// Usage cost & cache creation breakdown.
	usage := Usage{
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
		PromptTokensDetails: &PromptTokensDetails{
			CachedTokens:          20,
			CacheCreationTokens:   80,
			CacheCreation5mTokens: 50,
			CacheCreation1hTokens: 30,
		},
		Cost: float64PtrForTest(0.0042),
		CostDetails: &UsageCostDetails{
			UpstreamInferenceCost:            float64PtrForTest(0.0042),
			UpstreamInferencePromptCost:      float64PtrForTest(0.0012),
			UpstreamInferenceCompletionsCost: float64PtrForTest(0.0030),
		},
		IsBYOK: boolPtrForTest(true),
	}
	rawUsage, err := json.Marshal(usage)
	assert.NoError(t, err)
	var decUsage Usage
	assert.NoError(t, json.Unmarshal(rawUsage, &decUsage))
	assert.Equal(t, int32(50), decUsage.PromptTokensDetails.CacheCreation5mTokens)
	assert.Equal(t, int32(30), decUsage.PromptTokensDetails.CacheCreation1hTokens)
	assert.InDelta(t, 0.0042, *decUsage.Cost, 1e-9)
	assert.InDelta(t, 0.0012, *decUsage.CostDetails.UpstreamInferencePromptCost, 1e-9)
	assert.True(t, *decUsage.IsBYOK)

	// Choice & ChoiceDelta internal stop fields excluded from JSON.
	choice := Choice{
		Index:         0,
		FinishReason:  "stop",
		RawStopReason: "pause_turn",
		StopSequence:  stringPtrForTest("</done>"),
	}
	rawChoice, err := json.Marshal(choice)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawChoice), "pause_turn")
	assert.NotContains(t, string(rawChoice), "</done>")

	choiceDelta := ChoiceDelta{
		Index:         0,
		RawStopReason: "model_context_window_exceeded",
		StopSequence:  stringPtrForTest("STOP"),
	}
	rawChoiceDelta, err := json.Marshal(choiceDelta)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawChoiceDelta), "model_context_window_exceeded")

	// TokenCountRequest & RerankRequest extensions.
	tcr := TokenCountRequest{Model: "gpt-5.4", Prompt: "hello prompt"}
	rawTCR, err := json.Marshal(tcr)
	assert.NoError(t, err)
	assert.Contains(t, string(rawTCR), `"prompt":"hello prompt"`)

	rr := RerankRequest{
		Model:           "rerank-v4.0-pro",
		Query:           "go",
		Documents:       []RerankDocument{{Text: "doc"}},
		MaxTokensPerDoc: int32PtrForTest(512),
		RankFields:      []string{"title", "body"},
	}
	rawRR, err := json.Marshal(rr)
	assert.NoError(t, err)
	var decRR RerankRequest
	assert.NoError(t, json.Unmarshal(rawRR, &decRR))
	assert.Equal(t, int32(512), *decRR.MaxTokensPerDoc)
	assert.Equal(t, []string{"title", "body"}, decRR.RankFields)

	// Audio request & response extensions.
	atr := AudioTranscriptionRequest{
		File:                   "a.wav",
		Model:                  "gpt-4o-transcribe",
		TimestampGranularities: []string{"word", "segment"},
		Include:                []string{"logprobs"},
		ChunkingStrategy:       "auto",
	}
	rawATR, err := json.Marshal(atr)
	assert.NoError(t, err)
	var decATR AudioTranscriptionRequest
	assert.NoError(t, json.Unmarshal(rawATR, &decATR))
	assert.Equal(t, []string{"word", "segment"}, decATR.TimestampGranularities)
	assert.Equal(t, []string{"logprobs"}, decATR.Include)
	assert.Equal(t, "auto", decATR.ChunkingStrategy)

	atResp := AudioTranscriptionResponse{
		Text:        "hello",
		Task:        "transcribe",
		Language:    "en",
		Duration:    float64PtrForTest(2.5),
		Words:       json.RawMessage(`[{"word":"hello","start":0,"end":0.5}]`),
		Segments:    json.RawMessage(`[{"id":0,"text":"hello"}]`),
		Usage:       json.RawMessage(`{"type":"duration","seconds":3}`),
		Logprobs:    json.RawMessage(`[{"token":"hello","logprob":-0.1}]`),
		RawBody:     []byte("raw-srt"),
		ContentType: "text/plain",
	}
	rawATResp, err := json.Marshal(atResp)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawATResp), "raw-srt")
	assert.NotContains(t, string(rawATResp), "text/plain")
	var decATResp AudioTranscriptionResponse
	assert.NoError(t, json.Unmarshal(rawATResp, &decATResp))
	assert.Equal(t, "transcribe", decATResp.Task)
	assert.InDelta(t, 2.5, *decATResp.Duration, 1e-9)

	trResp := AudioTranslationResponse{
		Text:        "hello",
		Task:        "translate",
		Language:    "en",
		Duration:    float64PtrForTest(1.2),
		RawBody:     []byte("raw-vtt"),
		ContentType: "text/vtt",
	}
	rawTRResp, err := json.Marshal(trResp)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawTRResp), "raw-vtt")
	assert.Contains(t, string(rawTRResp), `"task":"translate"`)

	// TTS extensions.
	tts := TextToSpeechRequest{
		Model:        "gpt-4o-mini-tts",
		Input:        "Hello",
		Voice:        "coral",
		Instructions: stringPtrForTest("Speak calmly"),
		StreamFormat: stringPtrForTest("sse"),
	}
	rawTTS, err := json.Marshal(tts)
	assert.NoError(t, err)
	assert.Contains(t, string(rawTTS), `"instructions":"Speak calmly"`)
	assert.Contains(t, string(rawTTS), `"stream_format":"sse"`)

	// Image generation, edit, and response extensions.
	imgReq := ImageGenerationRequest{
		Prompt:            "a lighthouse",
		Background:        stringPtrForTest("transparent"),
		Moderation:        stringPtrForTest("low"),
		OutputCompression: int32PtrForTest(80),
		OutputFormat:      stringPtrForTest("webp"),
		PartialImages:     int32PtrForTest(2),
		Stream:            boolPtrForTest(true),
	}
	rawImgReq, err := json.Marshal(imgReq)
	assert.NoError(t, err)
	assert.Contains(t, string(rawImgReq), `"background":"transparent"`)
	assert.Contains(t, string(rawImgReq), `"output_compression":80`)
	assert.Contains(t, string(rawImgReq), `"partial_images":2`)

	imgEdit := ImageEditRequest{
		Prompt:               "add clouds",
		Background:           stringPtrForTest("auto"),
		Quality:              stringPtrForTest("high"),
		InputFidelity:        stringPtrForTest("high"),
		OutputFormat:         stringPtrForTest("png"),
		OutputCompression:    int32PtrForTest(90),
		AdditionalImages:     [][]byte{[]byte("img2")},
		AdditionalImageNames: []string{"img2.png"},
	}
	rawImgEdit, err := json.Marshal(imgEdit)
	assert.NoError(t, err)
	assert.NotContains(t, string(rawImgEdit), "img2")
	assert.Contains(t, string(rawImgEdit), `"input_fidelity":"high"`)

	imgResp := ImageGenerationResponse{
		Created:      1700000000,
		Background:   "transparent",
		OutputFormat: "png",
		Quality:      "high",
		Size:         "1024x1024",
		Usage:        json.RawMessage(`{"total_tokens":100}`),
	}
	rawImgResp, err := json.Marshal(imgResp)
	assert.NoError(t, err)
	assert.Contains(t, string(rawImgResp), `"output_format":"png"`)
	assert.Contains(t, string(rawImgResp), `"total_tokens":100`)

	// Batch & File extensions.
	batchReq := CreateBatchRequest{
		InputFileID:        "file-1",
		Endpoint:           "/v1/chat/completions",
		CompletionWindow:   "24h",
		OutputExpiresAfter: json.RawMessage(`{"anchor":"created_at","seconds":86400}`),
	}
	rawBatchReq, err := json.Marshal(batchReq)
	assert.NoError(t, err)
	assert.Contains(t, string(rawBatchReq), `"output_expires_after"`)

	batchObj := BatchObject{
		ID:    "batch_1",
		Usage: json.RawMessage(`{"input_tokens":10}`),
	}
	rawBatchObj, err := json.Marshal(batchObj)
	assert.NoError(t, err)
	assert.Contains(t, string(rawBatchObj), `"input_tokens":10`)

	fileObj := File{
		ID:        "file-1",
		Object:    "file",
		ExpiresAt: int64PtrForTest(1800000000),
	}
	rawFile, err := json.Marshal(fileObj)
	assert.NoError(t, err)
	assert.Contains(t, string(rawFile), `"expires_at":1800000000`)

	fileList := FileList{
		Object:  "list",
		Data:    []File{fileObj},
		FirstID: "file-1",
		LastID:  "file-1",
	}
	rawFileList, err := json.Marshal(fileList)
	assert.NoError(t, err)
	assert.Contains(t, string(rawFileList), `"first_id":"file-1"`)
	assert.Contains(t, string(rawFileList), `"last_id":"file-1"`)
}
