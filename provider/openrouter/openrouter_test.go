package openrouter

import (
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

func strPtr(s string) *string { return &s }

func TestOpenRouterEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("or-global", "", "or-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "openrouter", ep.Provider())
		assert.Equal(t, "or-global", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("openrouter", "://invalid", "or-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("openrouter", "ftp://openrouter.ai/api/v1", "or-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})

	t.Run("AttributionHeadersFromContext handles nil context", func(t *testing.T) {
		_, ok := AttributionHeadersFromContext(nil) //nolint:staticcheck // intentional nil-context guard test
		assert.False(t, ok)
	})
}

func TestOpenRouterChatStreamPingAndErrors(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer or-key", r.Header.Get("Authorization"))
		assert.Equal(t, "Ogem-Proxy", r.Header.Get("X-Title"))
		assert.Equal(t, "Ogem-Proxy", r.Header.Get("X-OpenRouter-Title"))
		assert.Equal(t, "https://github.com/yanolja/ogem", r.Header.Get("HTTP-Referer"))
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
				"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"routed\"}}]}\n\n" +
					"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_or\",\"type\":\"function\",\"function\":{\"name\":\"fetch\",\"arguments\":\"{}\"}}]}}]}\n\n" +
					"data: {\"id\":\"or-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-6-luna\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		assert.Equal(t, "openai/gpt-6-luna", req.Model)
		reply := "routed-response"
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "or-resp-1",
			Object: "chat.completion",
			Model:  req.Model,
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("openrouter", server.URL, "or-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "hi"
	req := &openai.ChatCompletionRequest{
		Model:    "openai/gpt-6-luna",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")

		resp, err := ep.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, "routed-response", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"error":{"message":"credit limit"}}`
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

	t.Run("chat stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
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
		assert.Equal(t, "routed", sb.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(5), totalTokens)

		statusCode = http.StatusBadGateway
		bodyOverride = `{"error":{"message":"upstream provider down"}}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), req)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "502")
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

		statusCode = http.StatusForbidden
		bodyOverride = `{"error":{"message":"forbidden"}}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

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

func TestOpenRouterAttributionHeadersAndMultimodalEndpoints(t *testing.T) {
	var (
		gotReferer    string
		gotTitle      string
		gotORTitle    string
		gotCategories string
		gotAccept     string
		audioMode     string
		failNext      bool
		audioFields   map[string]string
		audioArrays   map[string][]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Header.Get("HTTP-Referer")
		gotTitle = r.Header.Get("X-Title")
		gotORTitle = r.Header.Get("X-OpenRouter-Title")
		gotCategories = r.Header.Get("X-OpenRouter-Categories")
		gotAccept = r.Header.Get("Accept")

		if failNext {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
			return
		}

		switch r.URL.Path {
		case "/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","model":"openai/text-embedding-3-small","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
		case "/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"aW1n"}]}`))
		case "/audio/transcriptions":
			audioFields = make(map[string]string)
			audioArrays = make(map[string][]string)
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				name := p.FormName()
				if strings.HasSuffix(name, "[]") {
					audioArrays[name] = append(audioArrays[name], string(data))
				} else {
					audioFields[name] = string(data)
				}
			}
			switch audioMode {
			case "vtt":
				w.Header().Set("Content-Type", "")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("WEBVTT\n\nHi\n"))
			case "srt":
				w.Header().Set("Content-Type", "")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:01,000\nHi\n"))
			case "text-ct":
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("raw text"))
			case "bad-json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{bad`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"text":"hello openrouter","language":"en"}`))
			}
		case "/audio/speech":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("MP3DATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openrouter", srv.URL, "or-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Configurable endpoint attribution.
	ep.SetAttribution(AttributionHeaders{
		Referer:    "https://configured.example.com\r\n",
		Title:      "ConfiguredApp",
		Categories: "cli-agent,general-chat",
	})

	// Embeddings with configured attribution.
	_, err = ep.GenerateEmbedding(context.Background(), nil)
	require.Error(t, err)
	emb, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "openai/text-embedding-3-small",
		Input: []string{"hello"},
	})
	require.NoError(t, err)
	require.Len(t, emb.Data, 1)
	assert.Equal(t, "https://configured.example.com", gotReferer)
	assert.Equal(t, "ConfiguredApp", gotTitle)
	assert.Equal(t, "ConfiguredApp", gotORTitle)
	assert.Equal(t, "cli-agent,general-chat", gotCategories)

	// Per-request context attribution override on Image generation.
	ctxAttr := WithAttributionHeaders(context.Background(), AttributionHeaders{
		Referer:    "https://caller.example.com",
		Title:      "CallerApp",
		Categories: "design",
	})
	_, err = ep.GenerateImage(ctxAttr, nil)
	require.Error(t, err)
	img, err := ep.GenerateImage(ctxAttr, &openai.ImageGenerationRequest{
		Model:  strPtr("openai/gpt-image-1.5"),
		Prompt: "sunset",
	})
	require.NoError(t, err)
	require.Len(t, img.Data, 1)
	assert.Equal(t, "https://caller.example.com", gotReferer)
	assert.Equal(t, "CallerApp", gotTitle)
	assert.Equal(t, "CallerApp", gotORTitle)
	assert.Equal(t, "design", gotCategories)

	// TranscribeAudio happy path + all optional fields + text/srt/vtt/error paths.
	_, err = ep.TranscribeAudio(context.Background(), nil)
	require.Error(t, err)
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "m"})
	require.Error(t, err)

	temp := float32(0.2)
	tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:               "clip.wav",
		AudioData:              []byte("WAV"),
		Language:               strPtr("en"),
		Prompt:                 strPtr("terms"),
		ResponseFormat:         strPtr("verbose_json"),
		Temperature:            &temp,
		TimestampGranularities: []string{"word"},
		Include:                []string{"logprobs"},
		ChunkingStrategy:       "auto",
	})
	require.NoError(t, err)
	assert.Equal(t, "hello openrouter", tr.Text)
	assert.Equal(t, "application/json", tr.ContentType)
	assert.Equal(t, "openai/gpt-4o-transcribe", audioFields["model"])
	assert.Equal(t, "en", audioFields["language"])
	assert.Equal(t, "terms", audioFields["prompt"])
	assert.Equal(t, "0.20", audioFields["temperature"])
	assert.Equal(t, "auto", audioFields["chunking_strategy"])
	assert.Equal(t, []string{"word"}, audioArrays["timestamp_granularities[]"])
	assert.Equal(t, []string{"logprobs"}, audioArrays["include[]"])

	audioMode = "vtt"
	tr, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:       "clip.wav",
		AudioData:      []byte("WAV"),
		ResponseFormat: strPtr("vtt"),
	})
	require.NoError(t, err)
	assert.Contains(t, tr.Text, "WEBVTT")
	assert.Equal(t, "text/vtt; charset=utf-8", tr.ContentType)

	audioMode = "srt"
	tr, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:       "clip.wav",
		AudioData:      []byte("WAV"),
		ResponseFormat: strPtr("srt"),
	})
	require.NoError(t, err)
	assert.Equal(t, "text/plain; charset=utf-8", tr.ContentType)

	audioMode = "text-ct"
	tr, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:  "clip.wav",
		AudioData: []byte("WAV"),
	})
	require.NoError(t, err)
	assert.Equal(t, "raw text", tr.Text)
	assert.Equal(t, "text/plain", tr.ContentType)

	audioMode = "bad-json"
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Filename:  "clip.wav",
		AudioData: []byte("WAV"),
	})
	require.ErrorContains(t, err, "failed to decode response")
	audioMode = ""

	// GenerateSpeech normal + SSE + nil/error paths.
	_, err = ep.GenerateSpeech(context.Background(), nil)
	require.Error(t, err)

	speech, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "openai/gpt-4o-mini-tts",
		Input: "hello",
		Voice: "alloy",
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("MP3DATA"), speech.Data)
	assert.Empty(t, gotAccept)

	speechSSE, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model:        "openai/gpt-4o-mini-tts",
		Input:        "hello",
		Voice:        "alloy",
		StreamFormat: strPtr("sse"),
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("MP3DATA"), speechSSE.Data)
	assert.Equal(t, "text/event-stream", gotAccept)

	// Upstream error paths.
	failNext = true
	_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "m", Input: []string{"x"}})
	require.Error(t, err)
	_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "x"})
	require.Error(t, err)
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Filename: "a.wav", AudioData: []byte("W")})
	require.Error(t, err)
	_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Model: "m", Input: "x", Voice: "v"})
	require.Error(t, err)

	// Transport / cancelled context error paths for TranscribeAudio and GenerateSpeech.
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ep.TranscribeAudio(ctxCancel, &openai.AudioTranscriptionRequest{Filename: "a.wav", AudioData: []byte("W")})
	require.ErrorContains(t, err, "failed to send request")
	_, err = ep.GenerateSpeech(ctxCancel, &openai.TextToSpeechRequest{Model: "m", Input: "x", Voice: "v"})
	require.ErrorContains(t, err, "failed to send request")
	_, err = ep.GenerateSpeech(ctxCancel, &openai.TextToSpeechRequest{Model: "m", Input: "x", Voice: "v", StreamFormat: strPtr("sse")})
	require.ErrorContains(t, err, "failed to send request")
}
