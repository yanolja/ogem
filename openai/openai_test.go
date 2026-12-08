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
	})
}
