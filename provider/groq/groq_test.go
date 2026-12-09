package groq

import (
	"bytes"
	"context"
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

func TestGroqEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("us-east", "", "groq-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "groq", ep.Provider())
		assert.Equal(t, "us-east", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("groq", "://bad", "groq-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("groq", "ftp://api.groq.com/openai/v1", "groq-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})
}

func TestGroqChatStreamAudioPingAndErrors(t *testing.T) {
	audioPayload := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x01}
	statusCode := http.StatusOK
	bodyOverride := ""
	var lastAudioFields map[string]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer groq-key", r.Header.Get("Authorization"))

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream != nil && *req.Stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"grq-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"fast\"}}]}\n\n" +
						"data: {\"id\":\"grq-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_grq\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]}}]}\n\n" +
						"data: {\"id\":\"grq-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":2,\"total_tokens\":8}}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			reply := "pong"
			if req.Model == "openai/gpt-oss-120b" {
				assert.NotNil(t, req.Stream)
				assert.False(t, *req.Stream)
				reply = "groq chat ok"
			} else {
				assert.Equal(t, "llama-3.1-8b-instant", req.Model)
				assert.Nil(t, req.MaxTokens)
				require.NotNil(t, req.MaxCompletionTokens)
				assert.Equal(t, int32(1), *req.MaxCompletionTokens)
			}
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id:     "grq-chat-1",
				Object: "chat.completion",
				Model:  req.Model,
				Choices: []openai.Choice{
					{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
				},
			})
		case "/audio/transcriptions", "/audio/translations":
			assert.True(t, strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data"))
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			var got []byte
			fields := make(map[string]string)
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
					fields[p.FormName()] = string(data)
				}
			}
			lastAudioFields = fields
			assert.True(t, bytes.Equal(audioPayload, got))
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "whisper ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("groq", server.URL, "groq-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	chatReq := &openai.ChatCompletionRequest{
		Model:    "openai/gpt-oss-120b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		resp, err := ep.GenerateChatCompletion(context.Background(), chatReq)
		require.NoError(t, err)
		assert.Equal(t, "groq chat ok", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":{"message":"tokens per minute limit"}}`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		var sb strings.Builder
		var sawToolCall bool
		var totalTokens int32
		for c := range respCh {
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.Content != nil {
					sb.WriteString(*c.Choices[0].Delta.Content)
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
		assert.Equal(t, "fast", sb.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(8), totalTokens)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"error":{"message":"server fail"}}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, chatReq)
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("audio transcription default model, optional fields, and errors", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo"})
		require.Error(t, err)

		lang := "en"
		prompt := "podcast"
		rf := "json"
		temp := float32(0.1)
		tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Model:          "",
			Filename:       "clip.mp3",
			AudioData:      audioPayload,
			Language:       &lang,
			Prompt:         &prompt,
			ResponseFormat: &rf,
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "whisper ok", tr.Text)
		assert.Equal(t, "whisper-large-v3-turbo", lastAudioFields["model"])
		assert.Equal(t, "en", lastAudioFields["language"])
		assert.Equal(t, "podcast", lastAudioFields["prompt"])
		assert.Equal(t, "json", lastAudioFields["response_format"])
		assert.Equal(t, "0.1", lastAudioFields["temperature"])

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":{"message":"audio quota"}}`
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioPayload})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioPayload})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: audioPayload})
		require.Error(t, err)
	})

	t.Run("audio translation default model, optional fields, and errors", func(t *testing.T) {
		_, err := ep.TranslateAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{Model: "whisper-large-v3-turbo"})
		require.Error(t, err)

		prompt := "translate"
		rf := "json"
		temp := float32(0.2)
		tl, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Model:          "",
			Filename:       "clip.mp3",
			AudioData:      audioPayload,
			Prompt:         &prompt,
			ResponseFormat: &rf,
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "whisper ok", tl.Text)
		assert.Equal(t, "whisper-large-v3-turbo", lastAudioFields["model"])
		assert.Equal(t, "translate", lastAudioFields["prompt"])
		assert.Equal(t, "json", lastAudioFields["response_format"])
		assert.Equal(t, "0.2", lastAudioFields["temperature"])

		statusCode = http.StatusBadRequest
		bodyOverride = `{"error":{"message":"invalid audio"}}`
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: audioPayload})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "400")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{AudioData: audioPayload})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{AudioData: audioPayload})
		require.Error(t, err)
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		bodyOverride = `{"error":{"message":"invalid key"}}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{})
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

func TestGroqReasoningSanitizationPlainTextAudioAndTTS(t *testing.T) {
	audioPayload := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x01}
	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")

	t.Run("chat and stream decode Groq reasoning field and strip unsupported extensions", func(t *testing.T) {
		var capturedBodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var raw map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&raw))
			capturedBodies = append(capturedBodies, raw)
			if isStream, _ := raw["stream"].(bool); isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"grq-r1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qwen/qwen3-32b\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"step 1 \"}}]}\n\n" +
						"data: {\"id\":\"grq-r1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qwen/qwen3-32b\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"step 2\",\"content\":\"42\"},\"finish_reason\":\"stop\"}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"grq-r0",
				"object":"chat.completion",
				"model":"qwen/qwen3-32b",
				"choices":[{"index":0,"message":{"role":"assistant","content":"42","reasoning":"internal thoughts"},"finish_reason":"stop"}]
			}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("groq", srv.URL, "groq-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		hi := "6 * 7?"
		ctxSize := "medium"
		origReq := &openai.ChatCompletionRequest{
			Model:            "qwen/qwen3-32b",
			Messages:         []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
			Thinking:         &openai.ThinkingConfig{Type: "disabled"},
			CacheControl:     &openai.CacheControl{Type: "ephemeral"},
			WebSearchOptions: &openai.WebSearchOptions{SearchContextSize: &ctxSize},
		}

		resp, err := ep.GenerateChatCompletion(context.Background(), origReq)
		require.NoError(t, err)
		require.NotNil(t, resp.Choices[0].Message.ReasoningContent)
		assert.Equal(t, "internal thoughts", *resp.Choices[0].Message.ReasoningContent)
		assert.Equal(t, "42", *resp.Choices[0].Message.Content.String)

		// Original request must not be mutated.
		assert.NotNil(t, origReq.Thinking)
		assert.NotNil(t, origReq.CacheControl)
		assert.NotNil(t, origReq.WebSearchOptions)
		assert.Nil(t, origReq.ReasoningEffort)

		// Wire payload must strip non-Groq fields and map Thinking.disabled -> reasoning_effort=none.
		require.Len(t, capturedBodies, 1)
		assert.NotContains(t, capturedBodies[0], "thinking")
		assert.NotContains(t, capturedBodies[0], "cache_control")
		assert.NotContains(t, capturedBodies[0], "web_search_options")
		assert.Equal(t, "none", capturedBodies[0]["reasoning_effort"])

		// Stream reasoning fallback decode + preserve explicit ReasoningEffort.
		highEffort := "high"
		streamReq := &openai.ChatCompletionRequest{
			Model:           "qwen/qwen3-32b",
			Messages:        []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
			Thinking:        &openai.ThinkingConfig{Type: "disabled"},
			ReasoningEffort: &highEffort,
		}
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), streamReq)
		var reasoning, content strings.Builder
		for c := range respCh {
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.ReasoningContent != nil {
					reasoning.WriteString(*c.Choices[0].Delta.ReasoningContent)
				}
				if c.Choices[0].Delta.Content != nil {
					content.WriteString(*c.Choices[0].Delta.Content)
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "step 1 step 2", reasoning.String())
		assert.Equal(t, "42", content.String())
		assert.Equal(t, "high", capturedBodies[1]["reasoning_effort"])
	})

	t.Run("audio transcription and translation support text, srt, vtt, and verbose_json", func(t *testing.T) {
		var sawGranularity string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			fields := map[string]string{}
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				if p.FormName() == "timestamp_granularities[]" {
					sawGranularity = string(data)
				} else if p.FormName() != "file" {
					fields[p.FormName()] = string(data)
				}
			}

			switch fields["response_format"] {
			case "text":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("plain transcript\n"))
			case "srt":
				// Omit Content-Type to verify format-driven plain text fallback.
				w.Header()["Content-Type"] = nil
				_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:02,000\nHello SRT\n"))
			case "vtt":
				w.Header()["Content-Type"] = nil
				_, _ = w.Write([]byte("WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nHello VTT\n"))
			case "verbose_json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"task":"transcribe","language":"english","duration":2.5,"text":"hello verbose","segments":[{"id":0,"text":"hello verbose"}]}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"text":"default json"}`))
			}
		}))
		defer srv.Close()

		ep, err := NewEndpoint("groq", srv.URL, "groq-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		for _, tc := range []struct {
			format   string
			wantText string
			wantCT   string
		}{
			{"text", "plain transcript\n", "text/plain; charset=utf-8"},
			{"srt", "1\n00:00:00,000 --> 00:00:02,000\nHello SRT\n", "text/plain; charset=utf-8"},
			{"vtt", "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nHello VTT\n", "text/vtt"},
		} {
			fmtVal := tc.format
			tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
				AudioData:      audioPayload,
				ResponseFormat: &fmtVal,
			})
			require.NoError(t, err, tc.format)
			assert.Equal(t, tc.wantText, tr.Text)
			assert.Equal(t, []byte(tc.wantText), tr.RawBody)
			assert.Contains(t, tr.ContentType, strings.Split(tc.wantCT, ";")[0])

			tl, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
				AudioData:      audioPayload,
				ResponseFormat: &fmtVal,
			})
			require.NoError(t, err, tc.format)
			assert.Equal(t, tc.wantText, tl.Text)
			assert.Equal(t, []byte(tc.wantText), tl.RawBody)
		}

		vFmt := "verbose_json"
		tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData:              audioPayload,
			ResponseFormat:         &vFmt,
			TimestampGranularities: []string{"segment"},
		})
		require.NoError(t, err)
		assert.Equal(t, "segment", sawGranularity)
		assert.Equal(t, "hello verbose", tr.Text)
		assert.Equal(t, "english", tr.Language)
		require.NotNil(t, tr.Duration)
		assert.InDelta(t, 2.5, *tr.Duration, 1e-6)
		assert.NotEmpty(t, tr.Segments)

		tl, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			AudioData:      audioPayload,
			ResponseFormat: &vFmt,
		})
		require.NoError(t, err)
		assert.Equal(t, "hello verbose", tl.Text)
		assert.Equal(t, "transcribe", tl.Task)
	})

	t.Run("GenerateSpeech calls POST /audio/speech for Orpheus TTS", func(t *testing.T) {
		var seenReq groqSpeechRequest
		status := http.StatusOK
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/audio/speech", r.URL.Path)
			assert.Equal(t, "Bearer groq-key", r.Header.Get("Authorization"))
			seenReq = groqSpeechRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenReq))
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"tts quota exceeded"}}`))
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
		}))
		defer srv.Close()

		ep, err := NewEndpoint("groq", srv.URL, "groq-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		_, err = ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "   "})
		require.Error(t, err)

		// Default model and voice.
		tts, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "Hello Orpheus!",
		})
		require.NoError(t, err)
		assert.Equal(t, wavBytes, tts.Data)
		assert.Equal(t, defaultSpeechModel, seenReq.Model)
		assert.Equal(t, defaultSpeechVoice, seenReq.Voice)

		// Explicit model, voice, and response_format.
		wavFmt := "wav"
		tts, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model:          "canopylabs/orpheus-arabic-saudi",
			Input:          "مرحبا",
			Voice:          "fahad",
			ResponseFormat: &wavFmt,
		})
		require.NoError(t, err)
		assert.Equal(t, wavBytes, tts.Data)
		assert.Equal(t, "canopylabs/orpheus-arabic-saudi", seenReq.Model)
		assert.Equal(t, "fahad", seenReq.Voice)
		require.NotNil(t, seenReq.ResponseFormat)
		assert.Equal(t, "wav", *seenReq.ResponseFormat)

		status = http.StatusTooManyRequests
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "fail"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")
		status = http.StatusOK

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Input: "cancelled"})
		require.Error(t, err)
	})
}

func TestGroqTruncatedBodyReadErrors(t *testing.T) {
	audioPayload := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x01}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"par`))
	}))
	defer server.Close()

	ep, err := NewEndpoint("groq", server.URL, "groq-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "openai/gpt-oss-120b"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")

	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "whisper-large-v3-turbo",
		AudioData: audioPayload,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")

	_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:     "whisper-large-v3-turbo",
		AudioData: audioPayload,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")

	_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Input: "hello",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read audio data")
}
