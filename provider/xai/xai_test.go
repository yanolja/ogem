package xai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func TestXAIEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("us-west", "", "xai-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "xai", ep.Provider())
		assert.Equal(t, "us-west", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("xai", "://invalid", "xai-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("xai", "ftp://api.x.ai/v1", "xai-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})
}

func TestXAIChatStreamPingAndErrors(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer xai-key", r.Header.Get("Authorization"))
		assert.Equal(t, "/chat/completions", r.URL.Path)

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.Stream != nil && *req.Stream {
			assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"xai-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.7\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"thinking\",\"content\":\"grok\"}}]}\n\n" +
					"data: {\"id\":\"xai-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.7\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"search\",\"arguments\":\"{}\"}}]}}]}\n\n" +
					"data: {\"id\":\"xai-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.7\",\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":6,\"total_tokens\":10}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		reply := "pong"
		if req.Model == "grok-4.7" {
			assert.NotNil(t, req.Stream)
			assert.False(t, *req.Stream)
			reply = "hello from grok-4.7"
		} else {
			assert.Equal(t, "grok-4.20-non-reasoning", req.Model)
		}
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "xai-resp-1",
			Object: "chat.completion",
			Model:  req.Model,
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("xai", server.URL, "xai-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	req := &openai.ChatCompletionRequest{
		Model:    "grok-4.7",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")

		resp, err := ep.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, "hello from grok-4.7", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":{"message":"rate limit"}}`
		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{invalid-json`
		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat completion stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
		var sb, reasoning strings.Builder
		var sawToolCall bool
		var totalTokens int32
		for c := range respCh {
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.Content != nil {
					sb.WriteString(*c.Choices[0].Delta.Content)
				}
				if c.Choices[0].Delta.ReasoningContent != nil {
					reasoning.WriteString(*c.Choices[0].Delta.ReasoningContent)
				}
				if len(c.Choices[0].Delta.ToolCalls) > 0 {
					sawToolCall = true
				}
			}
			if c.Usage != nil {
				totalTokens = c.Usage.TotalTokens
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "grok", sb.String())
		assert.Equal(t, "thinking", reasoning.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(10), totalTokens)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"error":{"message":"server fail"}}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, req)
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		bodyOverride = `{"error":{"message":"bad key"}}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{})
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{})
		require.Error(t, err)

		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{})
		require.Error(t, err)

		_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.Error(t, err)

		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)
	})
}

func TestXAISanitizationImagesEditAndEmbeddings(t *testing.T) {
	t.Run("strips unsupported fields on chat and stream without mutating request", func(t *testing.T) {
		var seenBodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var raw map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&raw))
			seenBodies = append(seenBodies, raw)
			if s, _ := raw["stream"].(bool); s {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"id\":\"x1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte(`{"id":"x0","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("xai", srv.URL, "xai-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		hi := "hello"
		pp := float32(0.5)
		fp := float32(0.4)
		topK := float32(20)
		ctxSize := "medium"
		req := &openai.ChatCompletionRequest{
			Model:            "grok-4",
			Messages:         []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
			PresencePenalty:  &pp,
			FrequencyPenalty: &fp,
			Thinking:         &openai.ThinkingConfig{Type: "enabled"},
			CacheControl:     &openai.CacheControl{Type: "ephemeral"},
			WebSearchOptions: &openai.WebSearchOptions{SearchContextSize: &ctxSize},
			TopK:             &topK,
			SafetySettings:   []openai.SafetySetting{{Category: "HARM", Threshold: "BLOCK_NONE"}},
		}

		_, err = ep.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)

		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		require.NoError(t, <-errCh)

		require.Len(t, seenBodies, 2)
		for _, body := range seenBodies {
			for _, forbidden := range []string{
				"presence_penalty", "frequency_penalty", "thinking",
				"cache_control", "web_search_options", "top_k", "safety_settings",
			} {
				assert.NotContains(t, body, forbidden, "must strip %s", forbidden)
			}
		}

		// Original request untouched.
		assert.NotNil(t, req.PresencePenalty)
		assert.NotNil(t, req.FrequencyPenalty)
		assert.NotNil(t, req.Thinking)
		assert.NotNil(t, req.SafetySettings)
	})

	t.Run("GenerateImage, EditImage, and GenerateEmbedding endpoints", func(t *testing.T) {
		var lastPath string
		var lastBody map[string]any
		status := http.StatusOK
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer xai-key", r.Header.Get("Authorization"))
			lastPath = r.URL.Path
			lastBody = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastBody))
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream err"}}`))
				return
			}
			switch r.URL.Path {
			case "/images/generations", "/images/edits":
				_, _ = w.Write([]byte(`{"created":1700000000,"data":[{"url":"https://img.x.ai/1.png"}]}`))
			case "/embeddings":
				_, _ = w.Write([]byte(`{"object":"list","model":"v1","data":[{"object":"embedding","index":0,"embedding":[0.25,0.75]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep, err := NewEndpoint("xai", srv.URL, "xai-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		// Ensure compile-time and runtime provider.ImageEditEndpoint compliance.
		var editEP provider.ImageEditEndpoint = ep

		// GenerateImage validation and happy paths.
		_, err = ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "  "})
		require.Error(t, err)

		sz := "1792x1024"
		n := int32(2)
		q := "medium"
		imgResp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt:  "red mars rover",
			Size:    &sz,
			N:       &n,
			Quality: &q,
		})
		require.NoError(t, err)
		assert.Equal(t, "/images/generations", lastPath)
		assert.Equal(t, defaultImageModel, lastBody["model"])
		assert.Equal(t, "16:9", lastBody["aspect_ratio"])
		assert.Equal(t, float64(2), lastBody["n"])
		require.Len(t, imgResp.Data, 1)
		assert.Equal(t, "https://img.x.ai/1.png", *imgResp.Data[0].URL)

		customImgModel := "grok-imagine-image-2.0"
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  &customImgModel,
			Prompt: "nebula",
		})
		require.NoError(t, err)
		assert.Equal(t, customImgModel, lastBody["model"])

		// EditImage validation and single / multi image happy paths.
		_, err = editEP.EditImage(context.Background(), nil)
		require.Error(t, err)
		_, err = editEP.EditImage(context.Background(), &openai.ImageEditRequest{Prompt: "fix"})
		require.Error(t, err)
		_, err = editEP.EditImage(context.Background(), &openai.ImageEditRequest{ImageData: []byte("img"), Prompt: "  "})
		require.Error(t, err)

		pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
		editResp, err := editEP.EditImage(context.Background(), &openai.ImageEditRequest{
			Prompt:        "make sky sunset",
			ImageData:     pngHeader,
			ImageFilename: "photo.png",
		})
		require.NoError(t, err)
		assert.Equal(t, "/images/edits", lastPath)
		assert.Equal(t, defaultImageModel, lastBody["model"])
		imgObj := lastBody["image"].(map[string]any)
		assert.True(t, strings.HasPrefix(imgObj["url"].(string), "data:image/png;base64,"))
		assert.NotContains(t, lastBody, "images")
		require.Len(t, editResp.Data, 1)

		// Multiple reference images + extension fallback MIME detection.
		_, err = editEP.EditImage(context.Background(), &openai.ImageEditRequest{
			Model:                "grok-imagine-image-2.0",
			Prompt:               "blend images",
			ImageData:            []byte("raw-jpg-bytes"),
			ImageFilename:        "a.jpg",
			AdditionalImages:     [][]byte{[]byte("raw-webp"), []byte("raw-gif"), []byte("raw-unknown"), {}},
			AdditionalImageNames: []string{"b.webp", "c.gif", "d.bin"},
		})
		require.NoError(t, err)
		imgs := lastBody["images"].([]any)
		require.Len(t, imgs, 4)
		assert.True(t, strings.HasPrefix(imgs[0].(map[string]any)["url"].(string), "data:image/jpeg;base64,"))
		assert.True(t, strings.HasPrefix(imgs[1].(map[string]any)["url"].(string), "data:image/webp;base64,"))
		assert.True(t, strings.HasPrefix(imgs[2].(map[string]any)["url"].(string), "data:image/gif;base64,"))
		assert.True(t, strings.HasPrefix(imgs[3].(map[string]any)["url"].(string), "data:image/png;base64,"))

		// GenerateEmbedding validation, base64 encoding format, and errors.
		_, err = ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "v1"})
		require.Error(t, err)

		b64 := "base64"
		embResp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "v1",
			Input:          []string{"hello"},
			EncodingFormat: &b64,
		})
		require.NoError(t, err)
		assert.Equal(t, "/embeddings", lastPath)
		require.Len(t, embResp.Data, 1)
		assert.Equal(t, "base64", embResp.Data[0].EncodingFormat)
		assert.NotEmpty(t, embResp.Data[0].RawBase64)

		// Aspect ratio helper coverage.
		for s, want := range map[string]string{
			"1024x1024": "1:1",
			"1792x1024": "16:9",
			"1024x1792": "9:16",
			"1536x1024": "3:2",
			"1024x1536": "2:3",
			"custom":    "",
		} {
			sv := s
			assert.Equal(t, want, sizeToAspectRatio(&sv), s)
		}

		// Upstream error propagation.
		status = http.StatusBadRequest
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "fail"})
		require.Error(t, err)
		_, err = editEP.EditImage(context.Background(), &openai.ImageEditRequest{ImageData: pngHeader, Prompt: "fail"})
		require.Error(t, err)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "v1", Input: []string{"x"}})
		require.Error(t, err)
	})
}
