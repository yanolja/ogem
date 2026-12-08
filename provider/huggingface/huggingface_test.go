package huggingface

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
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
		assert.Equal(t, "https://router.huggingface.co/hf-inference", ep.baseUrl.String())
		assert.Equal(t, "huggingface", ep.Provider())
		assert.Equal(t, "hf-global", ep.Region())
	})

	t.Run("invalid URLs rejected", func(t *testing.T) {
		_, err := NewEndpoint("huggingface", "://bad", "hf-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("huggingface", "ftp://router.huggingface.co", "hf-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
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

	t.Run("clampEstimatedTokens bounds", func(t *testing.T) {
		assert.Equal(t, int32(0), clampEstimatedTokens(0))
		assert.Equal(t, int32(0), clampEstimatedTokens(-5))
		assert.Equal(t, int32(30), clampEstimatedTokens(3))
		assert.Equal(t, int32(math.MaxInt32), clampEstimatedTokens(math.MaxInt32/10+1))
	})
}

func TestHuggingFaceChatAndStream(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""
	var lastStreamFlag *bool
	var lastPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer hf-key", r.Header.Get("Authorization"))
		lastPath = r.URL.Path

		var payload openai.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&payload)
		lastStreamFlag = payload.Stream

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
				"data: {\"id\":\"hf-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello hf\"}}]}\n\n" +
					"data: {\"id\":\"hf-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "hf-chat-1",
			Object: "chat.completion",
			Model:  "openai/gpt-oss-120b",
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: ptr("chat ok")}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("huggingface", server.URL, "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("chat completion happy path and error cases", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "../bad"})
		require.Error(t, err)

		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "openai/gpt-oss-120b",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/openai/gpt-oss-120b/v1/chat/completions", lastPath)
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
			Model:    "openai/gpt-oss-120b",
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
	plainTextAudio := false
	invalidEmbedJSON := false
	var lastImgPayload map[string]any
	var lastTTSPayload map[string]any
	var lastAudioTask string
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
		case strings.Contains(r.URL.Path, "/pipeline/feature-extraction/"):
			if invalidEmbedJSON {
				_, _ = w.Write([]byte(`not-json`))
				return
			}
			_, _ = w.Write([]byte(`[[0.1, 0.2], [0.3, 0.4]]`))
		case strings.Contains(r.URL.Path, "FLUX"):
			lastImgPayload = nil
			_ = json.NewDecoder(r.Body).Decode(&lastImgPayload)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case strings.Contains(r.URL.Path, "whisper"):
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			var got []byte
			lastAudioTask = ""
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				switch p.FormName() {
				case "inputs":
					got = data
				case "task":
					lastAudioTask = string(data)
				}
			}
			assert.True(t, bytes.Equal(audioBytes, got))
			if plainTextAudio {
				_, _ = w.Write([]byte("raw plain transcript"))
				return
			}
			if lastAudioTask == "translate" {
				_, _ = w.Write([]byte(`{"text":"hf translated"}`))
			} else {
				_, _ = w.Write([]byte(`{"text":"hf transcribed"}`))
			}
		case strings.Contains(r.URL.Path, "bark") || strings.Contains(r.URL.Path, "custom-tts"):
			lastTTSPayload = nil
			_ = json.NewDecoder(r.Body).Decode(&lastTTSPayload)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(ttsBytes)
		case r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("huggingface", server.URL, "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("embeddings", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "../bad", Input: []string{"hi"}})
		require.Error(t, err)

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "BAAI/bge-large-en-v1.5",
			Input: []string{"doc1", "doc2"},
		})
		require.NoError(t, err)
		assert.Equal(t, "/pipeline/feature-extraction/BAAI/bge-large-en-v1.5", lastPath)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, []float32{0.1, 0.2}, resp.Data[0].Embedding)
		assert.Equal(t, int32(20), resp.Usage.TotalTokens)

		invalidEmbedJSON = true
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "BAAI/bge-large-en-v1.5", Input: []string{"doc1"}})
		invalidEmbedJSON = false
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

	t.Run("image generation base64 PNG and options", func(t *testing.T) {
		_, err := ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Model: ptr("../bad"), Prompt: "x"})
		require.Error(t, err)

		n := int32(2)
		imgResp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  ptr("black-forest-labs/FLUX.1-schnell"),
			Prompt: "a mountain",
			N:      &n,
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/black-forest-labs/FLUX.1-schnell", lastPath)
		assert.Equal(t, float64(50), lastImgPayload["num_inference_steps"])
		assert.Equal(t, 7.5, lastImgPayload["guidance_scale"])
		require.Len(t, imgResp.Data, 1)
		require.NotNil(t, imgResp.Data[0].B64JSON)
		decoded, err := base64.StdEncoding.DecodeString(*imgResp.Data[0].B64JSON)
		require.NoError(t, err)
		assert.Equal(t, pngBytes, decoded)

		// Default model
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "default"})
		require.NoError(t, err)
		assert.Equal(t, "/models/black-forest-labs/FLUX.1-dev", lastPath)

		statusCode = http.StatusBadGateway
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "fail"})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cancel"})
		require.Error(t, err)
	})

	t.Run("audio transcription JSON and plain text fallback", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "openai/whisper-large-v3-turbo"})
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "../bad", AudioData: audioBytes})
		require.Error(t, err)

		trResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:  "speech.wav",
			AudioData: audioBytes,
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/openai/whisper-large-v3-turbo", lastPath)
		assert.Equal(t, "hf transcribed", trResp.Text)

		plainTextAudio = true
		trResp, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Model:     "openai/whisper-large-v3-turbo",
			AudioData: audioBytes,
		})
		plainTextAudio = false
		require.NoError(t, err)
		assert.Equal(t, "raw plain transcript", trResp.Text)

		statusCode = http.StatusInternalServerError
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		require.Error(t, err)
	})

	t.Run("audio translation JSON and plain text fallback", func(t *testing.T) {
		_, err := ep.TranslateAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "openai/whisper-large-v3-turbo"})
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "../bad", AudioData: audioBytes})
		require.Error(t, err)

		trResp, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Filename:  "clip.wav",
			AudioData: audioBytes,
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/openai/whisper-large-v3-turbo", lastPath)
		assert.Equal(t, "translate", lastAudioTask)
		assert.Equal(t, "hf translated", trResp.Text)

		plainTextAudio = true
		trResp, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Model:     "openai/whisper-large-v3-turbo",
			AudioData: audioBytes,
		})
		plainTextAudio = false
		require.NoError(t, err)
		assert.Equal(t, "raw plain transcript", trResp.Text)

		statusCode = http.StatusBadRequest
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: audioBytes})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{AudioData: audioBytes})
		require.Error(t, err)
	})

	t.Run("speech synthesis", func(t *testing.T) {
		_, err := ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Model: "../bad", Input: "hello"})
		require.Error(t, err)

		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "hello from bark",
			Voice: "v2/en_speaker_6",
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/suno/bark", lastPath)
		assert.Equal(t, "hello from bark", lastTTSPayload["inputs"])
		assert.Equal(t, "v2/en_speaker_6", lastTTSPayload["voice"])
		assert.Equal(t, ttsBytes, resp.Data)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model: "org/custom-tts",
			Input: "custom",
		})
		require.NoError(t, err)
		assert.Equal(t, "/models/org/custom-tts", lastPath)

		statusCode = http.StatusServiceUnavailable
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "fail"})
		statusCode = http.StatusOK
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Input: "cancel"})
		require.Error(t, err)
	})

	t.Run("unsupported moderation and fine-tuning", func(t *testing.T) {
		_, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not yet implemented")

		_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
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
