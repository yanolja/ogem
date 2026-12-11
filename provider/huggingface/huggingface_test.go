package huggingface

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestHuggingFaceEndpointValidationAndHelpers(t *testing.T) {
	t.Run("default router URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("hf-global", "", "hf-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()
		assert.Equal(t, "https://router.huggingface.co/v1", ep.baseUrl.String())
		assert.Equal(t, "huggingface", ep.Provider())
		assert.Equal(t, "hf-global", ep.Region())
		assert.Equal(t, "https://router.huggingface.co/v1/chat/completions", ep.endpointURL("/chat/completions"))
		assert.Equal(t, "https://router.huggingface.co/v1/embeddings", ep.endpointURL("/embeddings"))
		assert.Equal(t, "https://router.huggingface.co/v1/audio/transcriptions", ep.endpointURL("/audio/transcriptions"))
		assert.Equal(t, "https://router.huggingface.co/v1/models", ep.endpointURL("/models"))

		imgURL, err := ep.hfInferenceModelURL("black-forest-labs/FLUX.1-dev")
		require.NoError(t, err)
		assert.Equal(t, "https://router.huggingface.co/hf-inference/models/black-forest-labs/FLUX.1-dev", imgURL)
	})

	t.Run("legacy hf-inference base URL and custom bare base URL normalize cleanly", func(t *testing.T) {
		legacyEP, err := NewEndpoint("hf-global", "https://router.huggingface.co/hf-inference/", "hf-key")
		require.NoError(t, err)
		defer func() { _ = legacyEP.Shutdown() }()
		assert.Equal(t, "https://router.huggingface.co/v1/chat/completions", legacyEP.endpointURL("/chat/completions"))
		imgURL, err := legacyEP.hfInferenceModelURL("suno/bark")
		require.NoError(t, err)
		assert.Equal(t, "https://router.huggingface.co/hf-inference/models/suno/bark", imgURL)

		customEP, err := NewEndpoint("hf-local", "http://127.0.0.1:8080?trace=1", "hf-key")
		require.NoError(t, err)
		defer func() { _ = customEP.Shutdown() }()
		assert.Equal(t, "http://127.0.0.1:8080/chat/completions?trace=1", customEP.endpointURL("/chat/completions"))
		imgURL, err = customEP.hfInferenceModelURL("org/my model")
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:8080/hf-inference/models/org/my%20model?trace=1", imgURL)
	})

	t.Run("invalid URLs rejected", func(t *testing.T) {
		_, err := NewEndpoint("huggingface", "://bad", "hf-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("huggingface", "ftp://router.huggingface.co", "hf-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")

		_, err = NewEndpoint("huggingface", "https://", "hf-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "host is required")
	})

	t.Run("escapeModelPath validation", func(t *testing.T) {
		escaped, err := escapeModelPath("openai/gpt-oss-120b")
		require.NoError(t, err)
		assert.Equal(t, "openai/gpt-oss-120b", escaped)

		escaped, err = escapeModelPath("org/my model")
		require.NoError(t, err)
		assert.Equal(t, "org/my%20model", escaped)

		for _, bad := range []string{"", "   ", `a\b`, "a\rb", "a\nb", "/leading", "a//b", ".", "..", "org/../secret"} {
			_, err := escapeModelPath(bad)
			require.Error(t, err, "expected error for model %q", bad)
		}
	})

	t.Run("parseImageSize validation", func(t *testing.T) {
		w, h, err := parseImageSize("1024x768")
		require.NoError(t, err)
		assert.Equal(t, 1024, w)
		assert.Equal(t, 768, h)

		for _, bad := range []string{"1024", "0x512", "512x-1", "abcx512", "512xdef"} {
			_, _, err := parseImageSize(bad)
			require.Error(t, err, "size=%q", bad)
		}
	})
}

func TestHuggingFaceChatAndStream(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""
	var lastStreamFlag *bool
	var lastModel string
	var lastPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer hf-key", r.Header.Get("Authorization"))
		lastPath = r.URL.Path

		var payload openai.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&payload)
		lastStreamFlag = payload.Stream
		lastModel = payload.Model

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"hf-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b:fastest\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello hf\"}}]}\n\n" +
					"data: {\"id\":\"hf-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b:fastest\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "hf-chat-1",
			Object: "chat.completion",
			Model:  "openai/gpt-oss-120b:fastest",
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: ptr("chat ok")}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("huggingface", server.URL+"/v1", "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("chat completion happy path and error cases", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "   "})
		require.Error(t, err)

		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "openai/gpt-oss-120b:fastest",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/chat/completions", lastPath)
		assert.Equal(t, "openai/gpt-oss-120b:fastest", lastModel)
		require.NotNil(t, lastStreamFlag)
		assert.False(t, *lastStreamFlag)
		assert.Equal(t, "chat ok", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":"rate limit"}`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{invalid-json`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode HuggingFace response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat stream happy path and error cases", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: ""})
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "openai/gpt-oss-120b:fastest",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}}},
		})
		var sb strings.Builder
		var totalTokens int32
		for c := range respCh {
			if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
				sb.WriteString(*c.Choices[0].Delta.Content)
			}
			if c.Usage != nil {
				totalTokens = c.Usage.TotalTokens
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "/v1/chat/completions", lastPath)
		assert.Equal(t, "openai/gpt-oss-120b:fastest", lastModel)
		assert.Equal(t, "hello hf", sb.String())
		assert.Equal(t, int32(10), totalTokens)

		statusCode = http.StatusServiceUnavailable
		bodyOverride = `{"error":"model loading"}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "503")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})
}

func TestHuggingFaceEmbeddingsImagesAudioSpeechPingAndUnsupported(t *testing.T) {
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	audioBytes := []byte{0x52, 0x49, 0x46, 0x46, 0x11, 0x22}
	ttsBytes := []byte{0x49, 0x44, 0x33, 0x04, 0x00}

	statusCode := http.StatusOK
	invalidJSON := false
	var lastImgPayload map[string]any
	var lastTTSPayload map[string]any
	var lastEmbedReq openai.EmbeddingRequest
	var lastAudioFields map[string]string
	var lastPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer hf-key", r.Header.Get("Authorization"))
		lastPath = r.URL.Path

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(`{"error":"upstream fail"}`))
			return
		}

		switch {
		case r.URL.Path == "/v1/embeddings":
			lastEmbedReq = openai.EmbeddingRequest{}
			_ = json.NewDecoder(r.Body).Decode(&lastEmbedReq)
			if invalidJSON {
				_, _ = w.Write([]byte(`not-json`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]},{"object":"embedding","index":1,"embedding":[0.3,0.4]}],"usage":{"prompt_tokens":8,"total_tokens":8}}`))
		case strings.HasPrefix(r.URL.Path, "/hf-inference/models/") && strings.Contains(r.URL.Path, "FLUX"):
			lastImgPayload = nil
			_ = json.NewDecoder(r.Body).Decode(&lastImgPayload)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case r.URL.Path == "/v1/audio/transcriptions" || r.URL.Path == "/v1/audio/translations":
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			var got []byte
			lastAudioFields = make(map[string]string)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				if p.FormName() == "file" {
					got = data
				} else {
					lastAudioFields[p.FormName()] = string(data)
				}
			}
			assert.True(t, bytes.Equal(audioBytes, got))
			if invalidJSON {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{invalid-json`))
				return
			}
			switch lastAudioFields["response_format"] {
			case "text":
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("raw plain transcript"))
				return
			case "srt":
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:01,000\nhello srt\n"))
				return
			case "vtt":
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nhello vtt\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/audio/translations" {
				_, _ = w.Write([]byte(`{"text":"hf translated"}`))
			} else {
				_, _ = w.Write([]byte(`{"text":"hf transcribed"}`))
			}
		case strings.HasPrefix(r.URL.Path, "/hf-inference/models/") && (strings.Contains(r.URL.Path, "bark") || strings.Contains(r.URL.Path, "custom-tts")):
			lastTTSPayload = nil
			_ = json.NewDecoder(r.Body).Decode(&lastTTSPayload)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(ttsBytes)
		case r.URL.Path == "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"openai/gpt-oss-120b"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("huggingface", server.URL+"/v1", "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("embeddings via /v1/embeddings with encoding_format", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "  ", Input: []string{"hi"}})
		require.Error(t, err)

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "BAAI/bge-large-en-v1.5",
			Input:          []string{"doc1", "doc2"},
			EncodingFormat: ptr("base64"),
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/embeddings", lastPath)
		assert.Equal(t, "BAAI/bge-large-en-v1.5", lastEmbedReq.Model)
		assert.Equal(t, []string{"doc1", "doc2"}, lastEmbedReq.Input)
		assert.Equal(t, "list", resp.Object)
		assert.Equal(t, "BAAI/bge-large-en-v1.5", resp.Model)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, "base64", resp.Data[0].EncodingFormat)
		assert.NotEmpty(t, resp.Data[0].RawBase64)
		assert.Equal(t, int32(8), resp.Usage.TotalTokens)

		invalidJSON = true
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "BAAI/bge-large-en-v1.5", Input: []string{"doc1"}})
		invalidJSON = false
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode embeddings")

		statusCode = http.StatusInternalServerError
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "BAAI/bge-large-en-v1.5", Input: []string{"doc1"}})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "BAAI/bge-large-en-v1.5", Input: []string{"doc1"}})
		require.Error(t, err)
	})

	t.Run("image generation nests parameters under parameters key", func(t *testing.T) {
		_, err := ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "  "})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Model: ptr("../bad"), Prompt: "x"})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "x", Size: ptr("bad-size")})
		require.Error(t, err)

		n := int32(2)
		imgResp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:   ptr("black-forest-labs/FLUX.1-schnell"),
			Prompt:  "a mountain",
			N:       &n,
			Quality: ptr("hd"),
			Size:    ptr("1024x768"),
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/black-forest-labs/FLUX.1-schnell", lastPath)
		assert.Equal(t, "a mountain", lastImgPayload["inputs"])
		_, hasTopSteps := lastImgPayload["num_inference_steps"]
		assert.False(t, hasTopSteps, "num_inference_steps must be nested under parameters, not top-level")
		params, ok := lastImgPayload["parameters"].(map[string]any)
		require.True(t, ok, "parameters object must be present")
		assert.Equal(t, float64(50), params["num_inference_steps"])
		assert.Equal(t, 7.5, params["guidance_scale"])
		assert.Equal(t, float64(1024), params["width"])
		assert.Equal(t, float64(768), params["height"])
		require.Len(t, imgResp.Data, 1)
		require.NotNil(t, imgResp.Data[0].B64JSON)
		decoded, err := base64.StdEncoding.DecodeString(*imgResp.Data[0].B64JSON)
		require.NoError(t, err)
		assert.Equal(t, pngBytes, decoded)

		// N > 1 alone does not inject nonsensical num_inference_steps/guidance_scale.
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "default",
			N:      &n,
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/black-forest-labs/FLUX.1-dev", lastPath)
		_, hasParams := lastImgPayload["parameters"]
		assert.False(t, hasParams)

		statusCode = http.StatusBadGateway
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "fail"})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cancel"})
		require.Error(t, err)
	})

	t.Run("audio transcription via /v1/audio/transcriptions JSON and text/srt/vtt", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "openai/whisper-large-v3-turbo"})
		require.Error(t, err)

		temp := float32(0.2)
		trResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:    "speech.wav",
			AudioData:   audioBytes,
			Language:    ptr("en"),
			Prompt:      ptr("tech terms"),
			Temperature: &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/audio/transcriptions", lastPath)
		assert.Equal(t, defaultAudioModel, lastAudioFields["model"])
		assert.Equal(t, "en", lastAudioFields["language"])
		assert.Equal(t, "tech terms", lastAudioFields["prompt"])
		assert.Equal(t, "0.2", lastAudioFields["temperature"])
		assert.Equal(t, "hf transcribed", trResp.Text)

		for _, tc := range []struct {
			format string
			want   string
		}{
			{"text", "raw plain transcript"},
			{"srt", "hello srt"},
			{"vtt", "WEBVTT"},
		} {
			trResp, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
				Model:          "openai/whisper-large-v3-turbo",
				AudioData:      audioBytes,
				ResponseFormat: ptr(tc.format),
			})
			require.NoError(t, err, "format=%s", tc.format)
			assert.Contains(t, trResp.Text, tc.want)
		}

		invalidJSON = true
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		invalidJSON = false
		require.Error(t, err)

		statusCode = http.StatusInternalServerError
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		require.Error(t, err)
	})

	t.Run("audio translation via /v1/audio/translations JSON and plain text", func(t *testing.T) {
		_, err := ep.TranslateAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "openai/whisper-large-v3-turbo"})
		require.Error(t, err)

		trResp, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Filename:  "clip.wav",
			AudioData: audioBytes,
			Prompt:    ptr("translate to english"),
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/audio/translations", lastPath)
		assert.Equal(t, defaultAudioModel, lastAudioFields["model"])
		assert.Equal(t, "translate to english", lastAudioFields["prompt"])
		assert.Equal(t, "hf translated", trResp.Text)

		trResp, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Model:          "openai/whisper-large-v3-turbo",
			AudioData:      audioBytes,
			ResponseFormat: ptr("text"),
		})
		require.NoError(t, err)
		assert.Equal(t, "raw plain transcript", trResp.Text)

		invalidJSON = true
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: audioBytes})
		invalidJSON = false
		require.Error(t, err)

		statusCode = http.StatusBadRequest
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: audioBytes})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{AudioData: audioBytes})
		require.Error(t, err)
	})

	t.Run("speech synthesis via /hf-inference/models/{model}", func(t *testing.T) {
		_, err := ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Model: "../bad", Input: "hello"})
		require.Error(t, err)

		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "hello from bark",
			Voice: "v2/en_speaker_6",
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/suno/bark", lastPath)
		assert.Equal(t, "hello from bark", lastTTSPayload["inputs"])
		assert.Equal(t, "v2/en_speaker_6", lastTTSPayload["voice"])
		assert.Equal(t, ttsBytes, resp.Data)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model: "org/custom-tts",
			Input: "custom",
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/org/custom-tts", lastPath)

		statusCode = http.StatusServiceUnavailable
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "fail"})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Input: "cancel"})
		require.Error(t, err)
	})

	t.Run("unsupported fine-tuning", func(t *testing.T) {
		_, err := ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)
	})

	t.Run("ping via GET /v1/models success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "/v1/models", lastPath)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
	})
}

func ptr(s string) *string { return &s }

func TestHuggingFaceModerateContent(t *testing.T) {
	var (
		lastPath    string
		lastAuth    string
		lastPayload map[string]any
		respStatus  = http.StatusOK
		respBody    string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		lastPayload = nil
		_ = json.Unmarshal(raw, &lastPayload)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(respStatus)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("hf-test", srv.URL+"/v1", "hf-secret-token")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	ctx := context.Background()

	t.Run("validation errors", func(t *testing.T) {
		_, err := ep.ModerateContent(ctx, nil)
		require.ErrorContains(t, err, "request is required")

		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
		require.ErrorContains(t, err, "moderation input is required")

		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{
			Model: ptr("../escape"),
			Input: []string{"hello"},
		})
		require.ErrorContains(t, err, "invalid model name")
	})

	t.Run("single string safe input with nested response and OpenAI alias mapping to unitary/toxic-bert", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `[[{"label":"safe","score":0.99},{"label":"toxic","score":0.02},{"label":"insult","score":0.01},{"label":"identity_hate","score":0.005}]]`

		resp, err := ep.ModerateContent(ctx, &openai.ModerationRequest{
			Model: ptr("omni-moderation-latest"),
			Input: []string{"Have a wonderful day!"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/unitary/toxic-bert", lastPath)
		assert.Equal(t, "Bearer hf-secret-token", lastAuth)
		assert.Equal(t, "Have a wonderful day!", lastPayload["inputs"])
		assert.Equal(t, "unitary/toxic-bert", resp.Model)
		assert.True(t, strings.HasPrefix(resp.ID, "modr-hf-"))
		require.Len(t, resp.Results, 1)
		assert.False(t, resp.Results[0].Flagged)
		assert.False(t, resp.Results[0].Categories.Harassment)
		assert.InDelta(t, 0.02, resp.Results[0].CategoryScores.Harassment, 1e-4)
	})

	t.Run("single string flagged input with flat response array and custom HF model", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `[{"label":"toxic","score":0.94},{"label":"severe_toxic","score":0.71},{"label":"obscene","score":0.66},{"label":"threat","score":0.82},{"label":"identity_hate","score":0.61},{"label":"sexual","score":0.55},{"label":"self-harm","score":0.52}]`

		resp, err := ep.ModerateContent(ctx, &openai.ModerationRequest{
			Model: ptr("org/custom-moderation"),
			Input: []string{"very harmful text"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/org/custom-moderation", lastPath)
		assert.Equal(t, "org/custom-moderation", resp.Model)
		require.Len(t, resp.Results, 1)

		r := resp.Results[0]
		assert.True(t, r.Flagged)
		assert.True(t, r.Categories.Harassment)
		assert.InDelta(t, 0.94, r.CategoryScores.Harassment, 1e-4)
		assert.True(t, r.Categories.Violence)
		assert.InDelta(t, 0.82, r.CategoryScores.Violence, 1e-4)
		assert.True(t, r.Categories.HarassmentThreatening)
		assert.True(t, r.Categories.Hate)
		assert.InDelta(t, 0.61, r.CategoryScores.Hate, 1e-4)
		assert.True(t, r.Categories.Sexual)
		assert.InDelta(t, 0.55, r.CategoryScores.Sexual, 1e-4)
		assert.True(t, r.Categories.SelfHarm)
		assert.InDelta(t, 0.52, r.CategoryScores.SelfHarm, 1e-4)
	})

	t.Run("multi-string input maps each item independently", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `[
			[{"label":"toxic","score":0.01},{"label":"hate","score":0.02}],
			[{"label":"hate","score":0.88},{"label":"violence","score":0.73}]
		]`

		resp, err := ep.ModerateContent(ctx, &openai.ModerationRequest{
			Model: ptr("text-moderation-latest"),
			Input: []string{"friendly hello", "hateful threat"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/hf-inference/models/unitary/toxic-bert", lastPath)
		assert.Equal(t, []any{"friendly hello", "hateful threat"}, lastPayload["inputs"])
		require.Len(t, resp.Results, 2)
		assert.False(t, resp.Results[0].Flagged)
		assert.True(t, resp.Results[1].Flagged)
		assert.True(t, resp.Results[1].Categories.Hate)
		assert.True(t, resp.Results[1].Categories.Violence)
		assert.InDelta(t, 0.88, resp.Results[1].CategoryScores.Hate, 1e-4)
		assert.InDelta(t, 0.73, resp.Results[1].CategoryScores.Violence, 1e-4)
	})

	t.Run("upstream errors, malformed responses, and cancelled context", func(t *testing.T) {
		respStatus = http.StatusServiceUnavailable
		respBody = `{"error":"Model unitary/toxic-bert is currently loading"}`
		_, err := ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "503")

		respStatus = http.StatusOK
		respBody = `{not-an-array}`
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"test"}})
		require.ErrorContains(t, err, "failed to decode HuggingFace moderation response")

		respBody = `[]`
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"test"}})
		require.ErrorContains(t, err, "empty moderation response")

		respBody = `[[{"label":"toxic","score":0.1}]]`
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"a", "b"}})
		require.ErrorContains(t, err, "unexpected moderation result count")

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.ModerateContent(cancelCtx, &openai.ModerationRequest{Input: []string{"test"}})
		require.Error(t, err)
	})
}
