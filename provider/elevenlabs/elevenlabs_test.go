package elevenlabs

import (
	"context"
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
	"github.com/yanolja/ogem/provider"
)

func strPtr(s string) *string   { return &s }
func f32Ptr(v float32) *float32 { return &v }
func i32Ptr(v int32) *int32     { return &v }

func TestNewEndpoint(t *testing.T) {
	t.Run("fails closed on empty api key", func(t *testing.T) {
		_, err := NewEndpoint("us", "https://api.elevenlabs.io/v1", "   ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api key")
	})

	t.Run("fails closed on invalid base URL", func(t *testing.T) {
		for _, raw := range []string{
			"://bad-url",
			"ftp://api.elevenlabs.io/v1",
			"https://",
		} {
			_, err := NewEndpoint("us", raw, "xi-test-key")
			require.Error(t, err, "url=%q", raw)
		}
	})

	t.Run("defaults region and base URL", func(t *testing.T) {
		ep, err := NewEndpoint("", "", "xi-test-key")
		require.NoError(t, err)
		assert.Equal(t, "elevenlabs", ep.Provider())
		assert.Equal(t, REGION, ep.Region())
		assert.Equal(t, defaultBaseURL, ep.baseURL.String())
		require.NoError(t, ep.Shutdown())
	})

	t.Run("normalizes trailing slash and custom region", func(t *testing.T) {
		ep, err := NewEndpoint("eu-west", "https://example.com/v1///", "xi-test-key")
		require.NoError(t, err)
		assert.Equal(t, "eu-west", ep.Region())
		assert.Equal(t, "https://example.com/v1", ep.baseURL.String())
	})
}

func TestGenerateSpeech(t *testing.T) {
	var (
		gotPath         string
		gotOutputFormat string
		gotAPIKey       string
		gotAccept       string
		gotBody         ttsRequest
	)

	audioResp := []byte("ID3-fake-mp3-audio-payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotOutputFormat = r.URL.Query().Get("output_format")
		gotAPIKey = r.Header.Get("xi-api-key")
		gotAccept = r.Header.Get("Accept")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotBody = ttsRequest{}
		if err := json.Unmarshal(body, &gotBody); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audioResp)
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "secret-xi-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("defaults voice, model, and mp3 format", func(t *testing.T) {
		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "Hello world",
		})
		require.NoError(t, err)
		assert.Equal(t, audioResp, resp.Data)
		assert.Equal(t, "/v1/text-to-speech/21m00Tcm4TlvDq8ikWAM", gotPath)
		assert.Equal(t, "mp3_44100_128", gotOutputFormat)
		assert.Equal(t, "secret-xi-key", gotAPIKey)
		assert.Equal(t, "audio/mpeg", gotAccept)
		assert.Equal(t, "Hello world", gotBody.Text)
		assert.Equal(t, "eleven_multilingual_v2", gotBody.ModelID)
		assert.Nil(t, gotBody.VoiceSettings)
	})

	t.Run("maps voice aliases, direct IDs, models, formats, and speed", func(t *testing.T) {
		voiceCases := []struct {
			voice      string
			expectedID string
		}{
			{"alloy", "21m00Tcm4TlvDq8ikWAM"},
			{"rachel", "21m00Tcm4TlvDq8ikWAM"},
			{"adam", "pNInz6obpgDQGcFmaJgB"},
			{"onyx", "pNInz6obpgDQGcFmaJgB"},
			{"aria", "9BWtsMINqrJLrRacOk9x"},
			{"nova", "9BWtsMINqrJLrRacOk9x"},
			{"domi", "AZnzlk1XvdvUeBnXmlld"},
			{"shimmer", "AZnzlk1XvdvUeBnXmlld"},
			{"bella", "EXAVITQu4vr4xnSDxMaL"},
			{"fable", "EXAVITQu4vr4xnSDxMaL"},
			{"sarah", "EXAVITQu4vr4xnSDxMaL"},
			{"antoni", "ErXwobaYiN019PkySvjV"},
			{"echo", "ErXwobaYiN019PkySvjV"},
			{"josh", "TxGEqnHWrfWFTfGW9XjX"},
			{"customVoiceID999", "customVoiceID999"},
		}
		for _, tc := range voiceCases {
			_, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input: "hi",
				Voice: tc.voice,
			})
			require.NoError(t, err, "voice=%s", tc.voice)
			assert.Equal(t, "/v1/text-to-speech/"+tc.expectedID, gotPath)
		}

		formatCases := []struct {
			format     string
			wantQuery  string
			wantAccept string
			model      string
			wantModel  string
		}{
			{"mp3", "mp3_44100_128", "audio/mpeg", "tts-1", "eleven_flash_v2_5"},
			{"pcm", "pcm_24000", "audio/pcm", "tts-1-hd", "eleven_multilingual_v2"},
			{"opus", "opus_48000_128", "audio/opus", "eleven_flash_v2_5", "eleven_flash_v2_5"},
			{"wav", "wav_24000", "audio/wav", "eleven_turbo_v2_5", "eleven_turbo_v2_5"},
			{"mp3_44100_192", "mp3_44100_192", "application/octet-stream", "", "eleven_multilingual_v2"},
		}
		for _, tc := range formatCases {
			_, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input:          "format test",
				Model:          tc.model,
				ResponseFormat: strPtr(tc.format),
				Speed:          f32Ptr(1.15),
			})
			require.NoError(t, err, "format=%s", tc.format)
			assert.Equal(t, tc.wantQuery, gotOutputFormat)
			assert.Equal(t, tc.wantAccept, gotAccept)
			assert.Equal(t, tc.wantModel, gotBody.ModelID)
			require.NotNil(t, gotBody.VoiceSettings)
			require.NotNil(t, gotBody.VoiceSettings.Speed)
			assert.InDelta(t, 1.15, float64(*gotBody.VoiceSettings.Speed), 1e-5)
		}
		// Boundary speed values 0.7 and 1.2 must succeed.
		for _, okSpeed := range []float32{0.7, 1.0, 1.2} {
			_, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input: "speed boundary",
				Speed: f32Ptr(okSpeed),
			})
			require.NoError(t, err, "speed=%v", okSpeed)
		}
	})

	t.Run("validation errors fail closed", func(t *testing.T) {
		_, err := ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "   "})
		require.Error(t, err)

		for _, badVoice := range []string{"../admin", "voice/sub", "..", "bad\nid"} {
			_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input: "hi",
				Voice: badVoice,
			})
			require.Error(t, err, "voice=%q", badVoice)
		}

		for _, badFormat := range []string{"flac", "aac", "midi"} {
			_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input:          "hi",
				ResponseFormat: strPtr(badFormat),
			})
			require.Error(t, err, "format=%q", badFormat)
			var statusErr *provider.HTTPStatusError
			require.ErrorAs(t, err, &statusErr, "format=%q must return typed 400", badFormat)
			assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
		}

		for _, badSpeed := range []float32{0, -0.5, 0.69, 1.21, 2.0, float32(math.NaN()), float32(math.Inf(1))} {
			_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input: "hi",
				Speed: f32Ptr(badSpeed),
			})
			require.Error(t, err, "speed=%v", badSpeed)
			var statusErr *provider.HTTPStatusError
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
		}
	})
}

func TestGenerateSpeechUpstreamErrorsAndRedirects(t *testing.T) {
	t.Run("upstream 429 returns typed rate limit error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"rate limit exceeded"}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("us", srv.URL, "secret-key")
		require.NoError(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "hello"})
		require.Error(t, err)
		retryAfter, isRL := provider.IsRateLimitError(err)
		assert.True(t, isRL)
		assert.EqualValues(t, 12, int(retryAfter.Seconds()))
		assert.NotContains(t, err.Error(), "secret-key")
	})

	t.Run("rejects cross-origin redirect", func(t *testing.T) {
		foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("foreign origin should not be called")
			w.WriteHeader(http.StatusOK)
		}))
		defer foreign.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, foreign.URL+"/steal", http.StatusTemporaryRedirect)
		}))
		defer srv.Close()

		ep, err := NewEndpoint("us", srv.URL, "secret-key")
		require.NoError(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "hello"})
		require.Error(t, err)
		assert.True(t, errors.Is(err, provider.ErrCrossOriginRedirect))
	})

	t.Run("cancelled context fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ep, err := NewEndpoint("us", srv.URL, "secret-key")
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Input: "hello"})
		require.Error(t, err)
	})
}

func TestTranscribeAudio(t *testing.T) {
	var (
		gotAPIKey      string
		gotModelID     string
		gotLang        string
		gotFilename    string
		gotFileContent []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/speech-to-text" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAPIKey = r.Header.Get("xi-api-key")
		gotModelID = ""
		gotLang = ""
		gotFilename = ""
		gotFileContent = nil

		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			switch part.FormName() {
			case "file":
				gotFilename = part.FileName()
				gotFileContent = data
			case "model_id":
				gotModelID = string(data)
			case "language_code":
				gotLang = string(data)
			}
			_ = part.Close()
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello from elevenlabs scribe"}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "xi-stt-key")
	require.NoError(t, err)

	t.Run("transcribes audio with default model and optional language", func(t *testing.T) {
		payload := []byte("RIFF-fake-wav-bytes")
		resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData:   payload,
			Filename:    "sample.wav",
			ContentType: "audio/wav",
			Language:    strPtr("en"),
		})
		require.NoError(t, err)
		assert.Equal(t, "hello from elevenlabs scribe", resp.Text)
		assert.Equal(t, "xi-stt-key", gotAPIKey)
		assert.Equal(t, "scribe_v2", gotModelID)
		assert.Equal(t, "en", gotLang)
		assert.Equal(t, "sample.wav", gotFilename)
		assert.Equal(t, payload, gotFileContent)
	})

	t.Run("maps OpenAI STT aliases to scribe_v2 and preserves native models", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"whisper-1", "scribe_v2"},
			{"gpt-4o-transcribe", "scribe_v2"},
			{"GPT-4O-MINI-TRANSCRIBE", "scribe_v2"},
			{"scribe_v1", "scribe_v1"},
			{"scribe_v2_realtime", "scribe_v2_realtime"},
		} {
			resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
				AudioData: []byte("audio-data"),
				Model:     tc.in,
			})
			require.NoError(t, err, "model=%q", tc.in)
			assert.Equal(t, "hello from elevenlabs scribe", resp.Text)
			assert.Equal(t, tc.want, gotModelID)
			assert.Equal(t, "", gotLang)
		}
	})

	t.Run("fails closed on nil request and empty audio", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Model: "scribe_v1",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audio data")
	})

	t.Run("upstream HTTP error and bad JSON fail closed", func(t *testing.T) {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("xi-api-key"), "badjson") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{invalid-json`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"upstream down"}`))
		}))
		defer errSrv.Close()

		epErr, err := NewEndpoint("us", errSrv.URL, "err-key")
		require.NoError(t, err)
		_, err = epErr.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("x")})
		require.Error(t, err)

		epBadJSON, err := NewEndpoint("us", errSrv.URL, "badjson-key")
		require.NoError(t, err)
		_, err = epBadJSON.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("x")})
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = epErr.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: []byte("x")})
		require.Error(t, err)
	})
}

func TestPing(t *testing.T) {
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/models", r.URL.Path)
		assert.Equal(t, "ping-key", r.Header.Get("xi-api-key"))
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(`[{"model_id":"eleven_multilingual_v2"}]`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "ping-key")
	require.NoError(t, err)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	// 403 Forbidden from a TTS/STT-scoped key lacking models_read is treated as reachable.
	statusCode = http.StatusForbidden
	lat, err = ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	statusCode = http.StatusUnauthorized
	_, err = ep.Ping(context.Background())
	require.Error(t, err)
	var httpErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusUnauthorized, httpErr.StatusCode)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ep.Ping(ctx)
	require.Error(t, err)
}

func TestUnsupportedMethods(t *testing.T) {
	ep, err := NewEndpoint("us", "https://api.elevenlabs.io/v1", "key")
	require.NoError(t, err)
	ctx := context.Background()

	_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{})
	require.Error(t, err)

	respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{})
	_, ok := <-respCh
	assert.False(t, ok)
	streamErr := <-errCh
	require.Error(t, streamErr)

	_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{})
	require.Error(t, err)
	_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{})
	require.Error(t, err)
	_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	require.Error(t, err)
	_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
	require.Error(t, err)
	_, err = ep.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	require.Error(t, err)
	_, err = ep.GetFineTuningJob(ctx, "job-1")
	require.Error(t, err)
	_, err = ep.ListFineTuningJobs(ctx, nil, i32Ptr(10))
	require.Error(t, err)
	_, err = ep.CancelFineTuningJob(ctx, "job-1")
	require.Error(t, err)
}
