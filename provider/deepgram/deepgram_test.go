package deepgram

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
	"github.com/yanolja/ogem/provider"
)

func strPtr(s string) *string { return &s }
func i32Ptr(v int32) *int32   { return &v }

func TestNewEndpoint(t *testing.T) {
	t.Run("fails closed on empty api key", func(t *testing.T) {
		_, err := NewEndpoint("us", "https://api.deepgram.com/v1", "  ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api key")
	})

	t.Run("fails closed on invalid base URL", func(t *testing.T) {
		for _, raw := range []string{
			"://bad-url",
			"ws://api.deepgram.com/v1",
			"https://",
		} {
			_, err := NewEndpoint("us", raw, "dg-key")
			require.Error(t, err, "url=%q", raw)
		}
	})

	t.Run("defaults region and base URL", func(t *testing.T) {
		ep, err := NewEndpoint("", "", "dg-key")
		require.NoError(t, err)
		assert.Equal(t, "deepgram", ep.Provider())
		assert.Equal(t, REGION, ep.Region())
		assert.Equal(t, defaultBaseURL, ep.baseURL.String())
		require.NoError(t, ep.Shutdown())
	})
}

func TestTranscribeAudio(t *testing.T) {
	var (
		gotPath        string
		gotModel       string
		gotSmartFormat string
		gotLanguage    string
		gotKeyterms    []string
		gotAuth        string
		gotContentType string
		gotBody        []byte
		respPayload    string
	)

	respPayload = `{"results":{"channels":[{"alternatives":[{"transcript":"hello from deepgram nova-3"}]}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotModel = r.URL.Query().Get("model")
		gotSmartFormat = r.URL.Query().Get("smart_format")
		gotLanguage = r.URL.Query().Get("language")
		gotKeyterms = append([]string(nil), r.URL.Query()["keyterm"]...)
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respPayload))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "dg-secret-token")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("transcribes with default nova-3 and optional language", func(t *testing.T) {
		rawAudio := []byte("raw-wav-audio-bytes")
		resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData: rawAudio,
			Filename:  "meeting.wav",
			Language:  strPtr("ko"),
		})
		require.NoError(t, err)
		assert.Equal(t, "hello from deepgram nova-3", resp.Text)
		assert.Equal(t, "/v1/listen", gotPath)
		assert.Equal(t, "nova-3", gotModel)
		assert.Equal(t, "true", gotSmartFormat)
		assert.Equal(t, "ko", gotLanguage)
		assert.Equal(t, "Token dg-secret-token", gotAuth)
		assert.Equal(t, "audio/wav", gotContentType)
		assert.Equal(t, rawAudio, gotBody)
		assert.Empty(t, gotKeyterms)
	})

	t.Run("maps OpenAI STT aliases to nova-3, forwards keyterms, and honors response_format", func(t *testing.T) {
		for _, alias := range []string{"whisper-1", "gpt-4o-transcribe", "GPT-4O-MINI-TRANSCRIBE"} {
			respPayload = `{"results":{"channels":[{"alternatives":[{"transcript":"  aliased transcript  "}]}]}}`
			resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
				AudioData:      []byte("wav"),
				Model:          alias,
				Prompt:         strPtr("Ogem,\nDeepgram\x00Nova-3,  , " + strings.Repeat("x", 150)),
				ResponseFormat: strPtr("text"),
			})
			require.NoError(t, err, "alias=%q", alias)
			assert.Equal(t, "nova-3", gotModel)
			assert.Equal(t, "aliased transcript", resp.Text)
			require.Len(t, gotKeyterms, 3)
			assert.Equal(t, "Ogem", gotKeyterms[0])
			assert.Equal(t, "Deepgram Nova-3", gotKeyterms[1])
			assert.Len(t, gotKeyterms[2], maxKeytermLength)
		}

		// Non-nova-3 models do not receive keyterm query params.
		respPayload = `{"results":{"channels":[{"alternatives":[{"transcript":"nova-2 ok"}]}]}}`
		_, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData:      []byte("wav"),
			Model:          "nova-2",
			Prompt:         strPtr("Ogem, Deepgram"),
			ResponseFormat: strPtr("verbose_json"),
		})
		require.NoError(t, err)
		assert.Equal(t, "nova-2", gotModel)
		assert.Empty(t, gotKeyterms)

		// Bounding many keyterms caps total count and total characters cleanly.
		many := make([]string, 100)
		for i := range many {
			many[i] = "term1234567890"
		}
		terms := extractKeyterms(strings.Join(many, ", "))
		assert.LessOrEqual(t, len(terms), maxKeytermCount)
		total := 0
		for _, term := range terms {
			total += len([]rune(term))
		}
		assert.LessOrEqual(t, total, maxKeytermTotalChars)

		// Unsupported transcription response_format fails closed with 400.
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData:      []byte("wav"),
			ResponseFormat: strPtr("srt"),
		})
		require.Error(t, err)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
	})

	t.Run("infers content type across extensions and explicit override", func(t *testing.T) {
		cases := []struct {
			explicit string
			filename string
			fallback string
			wantCT   string
		}{
			{"audio/x-custom", "a.wav", "", "audio/x-custom"},
			{"", "clip.mp3", "", "audio/mpeg"},
			{"", "clip.ogg", "", "audio/ogg"},
			{"", "clip.opus", "", "audio/ogg"},
			{"", "clip.flac", "", "audio/flac"},
			{"", "clip.webm", "", "audio/webm"},
			{"", "clip.m4a", "", "audio/mp4"},
			{"", "clip.mp4", "", "audio/mp4"},
			{"", "clip.aac", "", "audio/aac"},
			{"", "", "fallback.wav", "audio/wav"},
			{"", "unknown.bin", "", "application/octet-stream"},
		}
		for _, tc := range cases {
			_, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
				AudioData:   []byte("abc"),
				Model:       "nova-2",
				ContentType: tc.explicit,
				Filename:    tc.filename,
				File:        tc.fallback,
			})
			require.NoError(t, err)
			assert.Equal(t, "nova-2", gotModel)
			assert.Equal(t, tc.wantCT, gotContentType)
		}
	})

	t.Run("handles empty channels gracefully", func(t *testing.T) {
		respPayload = `{"results":{"channels":[]}}`
		resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData: []byte("silence"),
		})
		require.NoError(t, err)
		assert.Equal(t, "", resp.Text)
	})

	t.Run("fails closed on validation and upstream errors", func(t *testing.T) {
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "nova-3"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audio data")

		respPayload = `{bad-json`
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("abc")})
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: []byte("abc")})
		require.Error(t, err)
	})

	t.Run("returns typed HTTPStatusError on 401", func(t *testing.T) {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"err_code":"INVALID_AUTH","message":"Invalid credentials"}`))
		}))
		defer errSrv.Close()

		epErr, err := NewEndpoint("us", errSrv.URL, "bad-dg-key")
		require.NoError(t, err)
		_, err = epErr.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("abc")})
		require.Error(t, err)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusUnauthorized, statusErr.StatusCode)
		assert.NotContains(t, err.Error(), "bad-dg-key")
	})
}

func TestGenerateSpeech(t *testing.T) {
	var (
		gotPath      string
		gotModel     string
		gotEncoding  string
		gotContainer string
		gotAuth      string
		gotAccept    string
		gotBody      speakRequest
	)

	audioBytes := []byte("fake-aura-audio-stream")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotModel = r.URL.Query().Get("model")
		gotEncoding = r.URL.Query().Get("encoding")
		gotContainer = r.URL.Query().Get("container")
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		raw, _ := io.ReadAll(r.Body)
		gotBody = speakRequest{}
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audioBytes)
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "dg-tts-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("synthesizes speech with default Aura-2 model and mp3 encoding", func(t *testing.T) {
		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input: "Welcome to Deepgram Aura 2",
		})
		require.NoError(t, err)
		assert.Equal(t, audioBytes, resp.Data)
		assert.Equal(t, "/v1/speak", gotPath)
		assert.Equal(t, "aura-2-thalia-en", gotModel)
		assert.Equal(t, "mp3", gotEncoding)
		assert.Equal(t, "", gotContainer)
		assert.Equal(t, "Token dg-tts-key", gotAuth)
		assert.Equal(t, "audio/mpeg", gotAccept)
		assert.Equal(t, "Welcome to Deepgram Aura 2", gotBody.Text)
	})

	t.Run("maps models, voice aliases, and encodings", func(t *testing.T) {
		modelCases := []struct {
			model string
			voice string
			want  string
		}{
			{"", "aura-2-apollo-en", "aura-2-apollo-en"},
			{"aura-2-orion-en", "", "aura-2-orion-en"},
			{"tts-1", "alloy", "aura-2-thalia-en"},
			{"tts-1-hd", "nova", "aura-2-asteria-en"},
			{"", "orion", "aura-2-orion-en"},
			{"", "echo", "aura-2-arcas-en"},
			{"", "shimmer", "aura-2-luna-en"},
			{"", "fable", "aura-2-zeus-en"},
			{"custom-speak-model", "", "custom-speak-model"},
			{"tts-1", "", "aura-2-thalia-en"},
		}
		for _, tc := range modelCases {
			_, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input: "hi",
				Model: tc.model,
				Voice: tc.voice,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, gotModel)
		}

		formatCases := []struct {
			format        string
			wantEncoding  string
			wantContainer string
			wantAccept    string
		}{
			{"mp3", "mp3", "", "audio/mpeg"},
			{"wav", "linear16", "wav", "audio/wav"},
			{"opus", "opus", "ogg", "audio/ogg"},
			{"flac", "flac", "", "audio/flac"},
			{"pcm", "linear16", "none", "audio/pcm"},
			{"aac", "aac", "", "audio/aac"},
		}
		for _, tc := range formatCases {
			_, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
				Input:          "hello",
				ResponseFormat: strPtr(tc.format),
			})
			require.NoError(t, err, "format=%s", tc.format)
			assert.Equal(t, tc.wantEncoding, gotEncoding)
			assert.Equal(t, tc.wantContainer, gotContainer)
			assert.Equal(t, tc.wantAccept, gotAccept)
		}
	})

	t.Run("validation and transport errors fail closed", func(t *testing.T) {
		_, err := ep.GenerateSpeech(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "  "})
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Input:          "hi",
			ResponseFormat: strPtr("wma"),
		})
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Input: "hi"})
		require.Error(t, err)
	})

	t.Run("upstream 500 and cross-origin redirects fail closed", func(t *testing.T) {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"internal error"}`))
		}))
		defer errSrv.Close()

		epErr, err := NewEndpoint("us", errSrv.URL, "dg-key")
		require.NoError(t, err)
		_, err = epErr.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "hi"})
		require.Error(t, err)

		foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("foreign origin should not be reached")
		}))
		defer foreign.Close()

		redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, foreign.URL+"/leak", http.StatusTemporaryRedirect)
		}))
		defer redirSrv.Close()

		epRedir, err := NewEndpoint("us", redirSrv.URL, "dg-key")
		require.NoError(t, err)
		_, err = epRedir.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{Input: "hi"})
		require.Error(t, err)
		assert.True(t, errors.Is(err, provider.ErrCrossOriginRedirect))
	})
}

func TestPing(t *testing.T) {
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/projects", r.URL.Path)
		assert.Equal(t, "Token dg-ping-key", r.Header.Get("Authorization"))
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(`{"projects":[]}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("us", srv.URL+"/v1", "dg-ping-key")
	require.NoError(t, err)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	// 403 Forbidden from a usage:write-scoped key indicates valid auth/reachability.
	statusCode = http.StatusForbidden
	lat, err = ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	for _, failStatus := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		statusCode = failStatus
		_, err = ep.Ping(context.Background())
		require.Error(t, err)
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, failStatus, statusErr.StatusCode)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ep.Ping(ctx)
	require.Error(t, err)
}

func TestUnsupportedMethods(t *testing.T) {
	ep, err := NewEndpoint("us", "https://api.deepgram.com/v1", "key")
	require.NoError(t, err)
	ctx := context.Background()

	_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{})
	require.Error(t, err)

	respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{})
	_, ok := <-respCh
	assert.False(t, ok)
	require.Error(t, <-errCh)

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
	_, err = ep.ListFineTuningJobs(ctx, nil, i32Ptr(5))
	require.Error(t, err)
	_, err = ep.CancelFineTuningJob(ctx, "job-1")
	require.Error(t, err)
}
