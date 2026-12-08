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

	// Empty ToolChoice MarshalJSON returns nil, nil.
	empty := &ToolChoice{}
	emptyBytes, err := empty.MarshalJSON()
	assert.NoError(t, err)
	assert.Nil(t, emptyBytes)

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
	assert.Nil(t, emptyBytes)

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
