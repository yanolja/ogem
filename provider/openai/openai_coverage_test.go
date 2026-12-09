package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) {
	return 0, e.err
}

func (e errReader) Close() error {
	return nil
}

func failingBodyClient(readErr error) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       errReader{err: readErr},
			}, nil
		}),
	}
}

func newBareTestEndpoint(t *testing.T, baseURL string) *Endpoint {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Endpoint{
		providerName:       "openai",
		region:             "us",
		apiKey:             "test-key",
		baseUrl:            parsed,
		client:             &http.Client{},
		streamClient:       &http.Client{},
		batchJobs:          make(map[string]*BatchJob),
		batchChan:          make(chan *BatchJob),
		stopBatchSignal:    make(chan struct{}),
		batchCtx:           ctx,
		batchCancel:        cancel,
		batchFlushInterval: 10 * time.Millisecond,
		batchPollInterval:  5 * time.Millisecond,
	}
}

func TestNewEndpoint_InvalidScheme(t *testing.T) {
	for _, raw := range []string{"ftp://api.openai.com/v1", "ws://api.openai.com/v1", "api.openai.com/v1"} {
		ep, err := NewEndpoint("openai", "us", raw, "key")
		require.Error(t, err)
		assert.Nil(t, ep)
		assert.Contains(t, err.Error(), "http or https")
	}
}

func TestDoJSONRequest_ErrorPaths(t *testing.T) {
	t.Run("marshal error", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1")
		err := ep.doJSONRequest(context.Background(), http.MethodPost, "http://127.0.0.1/test", make(chan int), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to marshal request")
	})

	t.Run("invalid http method", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1")
		err := ep.doJSONRequest(context.Background(), "BAD METHOD", "http://127.0.0.1/test", nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create request")
	})

	t.Run("transport error", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1")
		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial failure")
			}),
		}
		err := ep.doJSONRequest(context.Background(), http.MethodGet, "http://127.0.0.1/test", nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("non-2xx status and nil out on 200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fail" {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"bad gateway"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL)
		err := ep.doJSONRequest(context.Background(), http.MethodGet, srv.URL+"/fail", nil, nil)
		require.Error(t, err)

		err = ep.doJSONRequest(context.Background(), http.MethodGet, srv.URL+"/ok", nil, nil)
		require.NoError(t, err)
	})

	t.Run("read body error", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1")
		ep.client = failingBodyClient(errors.New("broken stream"))
		var out map[string]any
		err := ep.doJSONRequest(context.Background(), http.MethodGet, "http://127.0.0.1/test", nil, &out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read response body")
	})

	t.Run("invalid JSON decode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL)
		var out map[string]any
		err := ep.doJSONRequest(context.Background(), http.MethodGet, srv.URL, nil, &out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
	})
}

func TestGenerateChatCompletion_AndStream_Errors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.GenerateChatCompletion(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request is required")

	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
	require.Error(t, err)

	// Stream nil request
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
	for range respCh {
		t.Fatal("unexpected chunk on nil request")
	}
	err = <-errCh
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request is required")

	// Stream HTTP error
	respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
	for range respCh {
		t.Fatal("unexpected chunk on 429")
	}
	err = <-errCh
	require.Error(t, err)
	assert.Contains(t, err.Error(), "429")

	// Stream transport error
	epTransportErr := newBareTestEndpoint(t, srv.URL+"/v1")
	epTransportErr.streamClient = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("stream dial failed")
		}),
	}
	respCh, errCh = epTransportErr.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "gpt-6.2-sol"})
	for range respCh {
		t.Fatal("unexpected chunk on transport error")
	}
	err = <-errCh
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send request")
}

func TestGenerateCompletion(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/completions", r.URL.Path)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		var req openai.LegacyCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "gpt-3.5-turbo-instruct", req.Model)
		assert.Equal(t, "Say hi", req.Prompt)

		stop := "stop"
		_ = json.NewEncoder(w).Encode(openai.LegacyCompletionResponse{
			ID:     "cmpl-1",
			Object: "text_completion",
			Model:  req.Model,
			Choices: []openai.LegacyCompletionChoice{
				{Text: "Hello!", Index: 0, FinishReason: &stop},
			},
		})
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.GenerateCompletion(context.Background(), nil)
	require.Error(t, err)

	resp, err := ep.GenerateCompletion(context.Background(), &openai.LegacyCompletionRequest{
		Model:  "gpt-3.5-turbo-instruct",
		Prompt: "Say hi",
	})
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "Hello!", resp.Choices[0].Text)

	failNext.Store(true)
	_, err = ep.GenerateCompletion(context.Background(), &openai.LegacyCompletionRequest{
		Model:  "gpt-3.5-turbo-instruct",
		Prompt: "Say hi",
	})
	require.Error(t, err)
}

func TestGenerateEmbedding(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/embeddings", r.URL.Path)
		if failNext.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad input"}`))
			return
		}
		var req openai.EmbeddingRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, []string{"hello world"}, req.Input)

		_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
			Object: "list",
			Model:  req.Model,
			Data: []openai.EmbeddingObject{
				{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2, 0.3}},
			},
			Usage: openai.EmbeddingUsage{PromptTokens: 2, TotalTokens: 2},
		})
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.GenerateEmbedding(context.Background(), nil)
	require.Error(t, err)

	resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "text-embedding-3-small",
		Input: []string{"hello world"},
	})
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, []float32{0.1, 0.2, 0.3}, resp.Data[0].Embedding)
	assert.Equal(t, int32(2), resp.Usage.TotalTokens)

	failNext.Store(true)
	_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "text-embedding-3-small",
		Input: []string{"hello"},
	})
	require.Error(t, err)
}

func TestGenerateImage(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/images/generations", r.URL.Path)
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req openai.ImageGenerationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "a red fox", req.Prompt)

		imgURL := "https://example.com/fox.png"
		_ = json.NewEncoder(w).Encode(openai.ImageGenerationResponse{
			Created: 1700000001,
			Data:    []openai.ImageData{{URL: &imgURL}},
		})
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.GenerateImage(context.Background(), nil)
	require.Error(t, err)

	model := "gpt-image-1.5"
	resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
		Prompt: "a red fox",
		Model:  &model,
	})
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)
	require.NotNil(t, resp.Data[0].URL)
	assert.Equal(t, "https://example.com/fox.png", *resp.Data[0].URL)

	failNext.Store(true)
	_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "a red fox"})
	require.Error(t, err)
}

func TestEditImage_DefaultsAndErrorPaths(t *testing.T) {
	t.Run("default model without mask", func(t *testing.T) {
		var gotModel, gotFilename string
		var hasMask bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
			// #nosec G120 -- request body bounded by http.MaxBytesReader above
			require.NoError(t, r.ParseMultipartForm(4<<20))
			gotModel = r.FormValue("model")
			f, hdr, err := r.FormFile("image")
			require.NoError(t, err)
			gotFilename = hdr.Filename
			_ = f.Close()
			_, _, maskErr := r.FormFile("mask")
			hasMask = maskErr == nil
			_ = json.NewEncoder(w).Encode(openai.ImageGenerationResponse{Created: 123})
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		resp, err := ep.EditImage(context.Background(), &openai.ImageEditRequest{
			Prompt:        "brighten",
			ImageData:     []byte("pngdata"),
			ImageFilename: "..",
		})
		require.NoError(t, err)
		assert.Equal(t, int64(123), resp.Created)
		assert.Equal(t, "gpt-image-1.5", gotModel)
		assert.Equal(t, "image.png", gotFilename)
		assert.False(t, hasMask)
	})

	t.Run("HTTP error, bad JSON, transport error, and read body error", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid image"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		req := &openai.ImageEditRequest{Prompt: "edit", ImageData: []byte("png")}

		_, err := ep.EditImage(context.Background(), req)
		require.Error(t, err)

		mode.Store(1)
		_, err = ep.EditImage(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")

		ep.client = failingBodyClient(errors.New("read failed"))
		_, err = ep.EditImage(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read response body")

		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("network down")
			}),
		}
		_, err = ep.EditImage(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("sanitizeMultipartFilename edge cases", func(t *testing.T) {
		assert.Equal(t, "fallback.png", sanitizeMultipartFilename("", "fallback.png"))
		assert.Equal(t, "fallback.png", sanitizeMultipartFilename("   ", "fallback.png"))
		assert.Equal(t, "fallback.png", sanitizeMultipartFilename(".", "fallback.png"))
		assert.Equal(t, "fallback.png", sanitizeMultipartFilename("..", "fallback.png"))
		assert.Equal(t, "fallback.png", sanitizeMultipartFilename("/", "fallback.png"))
		assert.Equal(t, "a_b_cd.png", sanitizeMultipartFilename("dir/a\\b\"c\r\nd.png", "fallback.png"))
	})
}

func TestAudioEndpoints_FullOptionsAndErrors(t *testing.T) {
	audioBytes := []byte{0x52, 0x49, 0x46, 0x46, 0x00, 0x01}

	t.Run("TranscribeAudio optional fields and default model", func(t *testing.T) {
		fields := make(map[string]string)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/audio/transcriptions", r.URL.Path)
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				b, err := io.ReadAll(p)
				require.NoError(t, err)
				fields[p.FormName()] = string(b)
			}
			_ = json.NewEncoder(w).Encode(openai.AudioTranscriptionResponse{Text: "transcribed"})
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		_, err := ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)

		temp := float32(0.25)
		resp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ContentType:    "audio/wav",
			Language:       stringPtr("en"),
			Prompt:         stringPtr("medical terms"),
			ResponseFormat: stringPtr("json"),
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "transcribed", resp.Text)
		assert.Equal(t, "gpt-4o-transcribe", fields["model"])
		assert.Equal(t, "en", fields["language"])
		assert.Equal(t, "medical terms", fields["prompt"])
		assert.Equal(t, "json", fields["response_format"])
		assert.Equal(t, "0.25", fields["temperature"])
	})

	t.Run("TranscribeAudio error paths", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{bad`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		req := &openai.AudioTranscriptionRequest{Filename: "a.wav", AudioData: audioBytes}

		_, err := ep.TranscribeAudio(context.Background(), req)
		require.Error(t, err)

		mode.Store(1)
		_, err = ep.TranscribeAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")

		ep.client = failingBodyClient(errors.New("eof"))
		_, err = ep.TranscribeAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read response body")

		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("conn reset")
			}),
		}
		_, err = ep.TranscribeAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("TranslateAudio optional fields, default model, and errors", func(t *testing.T) {
		fields := make(map[string]string)
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/audio/translations", r.URL.Path)
			switch mode.Load() {
			case 0:
				mr, err := r.MultipartReader()
				require.NoError(t, err)
				for {
					p, err := mr.NextPart()
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
					b, err := io.ReadAll(p)
					require.NoError(t, err)
					fields[p.FormName()] = string(b)
				}
				_ = json.NewEncoder(w).Encode(openai.AudioTranslationResponse{Text: "translated"})
			case 1:
				w.WriteHeader(http.StatusBadRequest)
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`not-json`))
			}
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		_, err := ep.TranslateAudio(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{File: "empty.wav"})
		require.Error(t, err)

		temp := float32(0.5)
		resp, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ContentType:    "audio/wav",
			Prompt:         stringPtr("keep names"),
			ResponseFormat: stringPtr("json"),
			Temperature:    &temp,
		})
		require.NoError(t, err)
		assert.Equal(t, "translated", resp.Text)
		assert.Equal(t, "gpt-4o-transcribe", fields["model"])
		assert.Equal(t, "keep names", fields["prompt"])
		assert.Equal(t, "json", fields["response_format"])
		assert.Equal(t, "0.50", fields["temperature"])

		req := &openai.AudioTranslationRequest{Filename: "a.wav", AudioData: audioBytes}
		mode.Store(1)
		_, err = ep.TranslateAudio(context.Background(), req)
		require.Error(t, err)

		mode.Store(2)
		_, err = ep.TranslateAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")

		ep.client = failingBodyClient(errors.New("read err"))
		_, err = ep.TranslateAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read response body")

		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial err")
			}),
		}
		_, err = ep.TranslateAudio(context.Background(), req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})
}

func TestGenerateSpeech(t *testing.T) {
	expectedAudio := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x00}
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/audio/speech", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		if failNext.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad voice"}`))
			return
		}
		var req openai.TextToSpeechRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "tts-1", req.Model)
		assert.Equal(t, "alloy", req.Voice)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(expectedAudio)
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")

	_, err := ep.GenerateSpeech(context.Background(), nil)
	require.Error(t, err)

	resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "tts-1",
		Input: "Hello there",
		Voice: "alloy",
	})
	require.NoError(t, err)
	assert.Equal(t, expectedAudio, resp.Data)

	failNext.Store(true)
	_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "tts-1",
		Input: "Hello",
		Voice: "unknown",
	})
	require.Error(t, err)

	ep.client = failingBodyClient(errors.New("audio read fail"))
	_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "tts-1",
		Input: "Hello",
		Voice: "alloy",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read audio data")

	ep.client = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("network error")
		}),
	}
	_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model: "tts-1",
		Input: "Hello",
		Voice: "alloy",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send request")
}

func TestModerateContent(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/moderations", r.URL.Path)
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req openai.ModerationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, []string{"safe text"}, req.Input)

		_ = json.NewEncoder(w).Encode(openai.ModerationResponse{
			ID:      "modr-1",
			Model:   "omni-moderation-latest",
			Results: []openai.ModerationResult{{Flagged: false}},
		})
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")

	_, err := ep.ModerateContent(context.Background(), nil)
	require.Error(t, err)

	model := "omni-moderation-latest"
	resp, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{
		Input: []string{"safe text"},
		Model: &model,
	})
	require.NoError(t, err)
	assert.Equal(t, "modr-1", resp.ID)
	require.Len(t, resp.Results, 1)
	assert.False(t, resp.Results[0].Flagged)

	failNext.Store(true)
	_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"safe"}})
	require.Error(t, err)
}

func TestFineTuningCRUD_Full(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/fine_tuning/jobs":
			var req openai.FineTuningJobRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "file-train-1", req.TrainingFile)
			_ = json.NewEncoder(w).Encode(openai.FineTuningJob{ID: "ftjob-new", Status: "queued", Model: req.Model})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/fine_tuning/jobs":
			assert.Equal(t, "ftjob-0", r.URL.Query().Get("after"))
			assert.Equal(t, "5", r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(openai.FineTuningJobList{
				Object: "list",
				Data:   []openai.FineTuningJob{{ID: "ftjob-new", Status: "running"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")

	_, err := ep.CreateFineTuningJob(context.Background(), nil)
	require.Error(t, err)

	created, err := ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{
		TrainingFile: "file-train-1",
		Model:        "gpt-5.4-mini",
	})
	require.NoError(t, err)
	assert.Equal(t, "ftjob-new", created.ID)

	after := "ftjob-0"
	limit := int32(5)
	list, err := ep.ListFineTuningJobs(context.Background(), &after, &limit)
	require.NoError(t, err)
	require.Len(t, list.Data, 1)
	assert.Equal(t, "ftjob-new", list.Data[0].ID)

	failNext.Store(true)
	_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{TrainingFile: "f", Model: "m"})
	require.Error(t, err)
	_, err = ep.GetFineTuningJob(context.Background(), "ftjob-new")
	require.Error(t, err)
	_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
	require.Error(t, err)
	_, err = ep.CancelFineTuningJob(context.Background(), "ftjob-new")
	require.Error(t, err)
}

func TestBatchEndpointCRUD_ErrorsAndParams(t *testing.T) {
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/batches" {
			assert.Equal(t, "batch_prev", r.URL.Query().Get("after"))
			assert.Equal(t, "20", r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(openai.BatchListResponse{Object: "list"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")

	_, err := ep.CreateBatch(context.Background(), nil)
	require.Error(t, err)

	after := "batch_prev"
	limit := int32(20)
	list, err := ep.ListBatches(context.Background(), &after, &limit)
	require.NoError(t, err)
	assert.Equal(t, "list", list.Object)

	_, err = ep.CancelBatch(context.Background(), "../escape")
	require.Error(t, err)

	failNext.Store(true)
	_, err = ep.CreateBatch(context.Background(), &openai.CreateBatchRequest{InputFileID: "f", Endpoint: "/v1/chat/completions", CompletionWindow: "24h"})
	require.Error(t, err)
	_, err = ep.GetBatch(context.Background(), "batch_1")
	require.Error(t, err)
	_, err = ep.ListBatches(context.Background(), nil, nil)
	require.Error(t, err)
	_, err = ep.CancelBatch(context.Background(), "batch_1")
	require.Error(t, err)
}

func TestBatchPipeline_CreateWaitAndManagerBranches(t *testing.T) {
	t.Run("createOrGetBatchJob deduplication, shutdown, and ctx cancel", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1/v1")
		ep.batchChan = make(chan *BatchJob, 1)

		req := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("same")}}},
		}
		id1, err := ep.createOrGetBatchJob(context.Background(), req)
		require.NoError(t, err)
		// Duplicate returns existing ID without blocking on full channel.
		id2, err := ep.createOrGetBatchJob(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, id1, id2)

		// Channel is now full; a new job with canceled ctx hits <-ctx.Done().
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		req2 := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("second")}}},
		}
		_, err = ep.createOrGetBatchJob(canceledCtx, req2)
		require.ErrorIs(t, err, context.Canceled)

		// Channel is still full; closing stopBatchSignal once job3 is registered
		// deterministically hits <-p.stopBatchSignal in the second select.
		req3 := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("third")}}},
		}
		job3ID := generateJobId(req3)
		doneCh := make(chan error, 1)
		go func() {
			_, sendErr := ep.createOrGetBatchJob(context.Background(), req3)
			doneCh <- sendErr
		}()
		for {
			ep.batchJobMutex.RLock()
			_, registered := ep.batchJobs[job3ID]
			ep.batchJobMutex.RUnlock()
			if registered {
				break
			}
			runtime.Gosched()
		}
		close(ep.stopBatchSignal)
		err = <-doneCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shutting down")

		// Subsequent call hits early stopBatchSignal check.
		_, err = ep.createOrGetBatchJob(context.Background(), req3)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shutting down")
	})

	t.Run("waitForBatchJob not found, already finished, ctx canceled, and shutdown", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1/v1")

		_, err := ep.waitForBatchJob(context.Background(), "missing-id")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "batch job not found")

		ep.batchJobs["done"] = &BatchJob{
			Id:     "done",
			Status: BatchJobStatusCompleted,
			Result: &openai.ChatCompletionResponse{Id: "res-1"},
		}
		got, err := ep.waitForBatchJob(context.Background(), "done")
		require.NoError(t, err)
		assert.Equal(t, "res-1", got.Result.Id)

		sentinel := errors.New("upstream failed")
		ep.batchJobs["failed"] = &BatchJob{
			Id:     "failed",
			Status: BatchJobStatusFailed,
			Error:  sentinel,
		}
		_, err = ep.waitForBatchJob(context.Background(), "failed")
		require.ErrorIs(t, err, sentinel)

		ep.batchJobs["pending"] = &BatchJob{Id: "pending", Status: BatchJobStatusPending}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.waitForBatchJob(ctx, "pending")
		require.ErrorIs(t, err, context.Canceled)

		close(ep.stopBatchSignal)
		_, err = ep.waitForBatchJob(context.Background(), "pending")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shutting down")
	})

	t.Run("batchManager ignores nil, resets timer for multiple jobs, and uses envelope matching", func(t *testing.T) {
		var pollCount atomic.Int32
		var capturedBatchIDs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
				mr, err := r.MultipartReader()
				require.NoError(t, err)
				for {
					p, err := mr.NextPart()
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
					if p.FormName() == "file" {
						data, err := io.ReadAll(p)
						require.NoError(t, err)
						for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
							var job BatchJob
							require.NoError(t, json.Unmarshal([]byte(line), &job))
							capturedBatchIDs = append(capturedBatchIDs, job.Id)
						}
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-multi"})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/batches":
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-multi"})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/batches/batch-multi":
				if pollCount.Add(1) == 1 {
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-multi", "status": "in_progress"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{
					"id":             "batch-multi",
					"status":         "completed",
					"output_file_id": "out-multi",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/files/out-multi/content":
				// Return envelopes in reverse order to verify custom_id matching!
				var buf bytes.Buffer
				for i := len(capturedBatchIDs) - 1; i >= 0; i-- {
					env := map[string]any{
						"custom_id": capturedBatchIDs[i],
						"response": map[string]any{
							"status_code": 200,
							"body": openai.ChatCompletionResponse{
								Id: "resp-" + capturedBatchIDs[i],
								Choices: []openai.Choice{
									{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("ok-" + capturedBatchIDs[i])}}},
								},
							},
						},
					}
					_ = json.NewEncoder(&buf).Encode(env)
				}
				_, _ = w.Write(buf.Bytes())
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
		require.NoError(t, err)
		ep.batchFlushInterval = 25 * time.Millisecond
		ep.batchPollInterval = 5 * time.Millisecond
		defer func() { _ = ep.Shutdown() }()

		// Send nil job to exercise nil skip in batchManager.
		ep.batchChan <- nil

		reqA := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("alpha")}}},
		}
		reqB := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("beta")}}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		type res struct {
			resp *openai.ChatCompletionResponse
			err  error
		}
		chA := make(chan res, 1)
		chB := make(chan res, 1)
		go func() {
			r, e := ep.GenerateBatchChatCompletion(ctx, reqA)
			chA <- res{r, e}
		}()
		go func() {
			r, e := ep.GenerateBatchChatCompletion(ctx, reqB)
			chB <- res{r, e}
		}()

		resA := <-chA
		resB := <-chB
		require.NoError(t, resA.err)
		require.NoError(t, resB.err)
		assert.Equal(t, "resp-"+generateJobId(reqA), resA.resp.Id)
		assert.Equal(t, "resp-"+generateJobId(reqB), resB.resp.Id)
		assert.GreaterOrEqual(t, pollCount.Load(), int32(2))

		ep.batchJobMutex.RLock()
		assert.Empty(t, ep.batchJobs, "completed batch jobs must be evicted from deduplication map")
		ep.batchJobMutex.RUnlock()
	})

	t.Run("batchManager fails buffered batch on shutdown", func(t *testing.T) {
		ep, err := NewEndpoint("openai", "us", "http://127.0.0.1/v1", "test-key")
		require.NoError(t, err)
		ep.batchFlushInterval = time.Hour // will not fire before shutdown

		job := &BatchJob{Id: "buffered-1", Status: BatchJobStatusPending, Waiters: []chan struct{}{make(chan struct{})}}
		ep.batchChan <- job

		require.NoError(t, ep.Shutdown())
		assert.Equal(t, BatchJobStatusFailed, job.Status)
		require.Error(t, job.Error)
		assert.Contains(t, job.Error.Error(), "shutting down")
	})
}

func TestBatchPipeline_SendMonitorRetrieveAndDownloadErrors(t *testing.T) {
	t.Run("sendBatch empty, upload failure, and createBatch failure", func(t *testing.T) {
		var stage atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/files" {
				if stage.Load() == 0 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-1"})
				return
			}
			if r.URL.Path == "/v1/batches" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")

		// Empty batch is a no-op.
		ep.sendBatch(nil)

		// Upload failure marks job failed.
		j1 := &BatchJob{Id: "j1", Method: ChatCompletionMethod, Url: "/v1/chat/completions"}
		ep.sendBatch([]*BatchJob{j1})
		assert.Equal(t, BatchJobStatusFailed, j1.Status)
		require.Error(t, j1.Error)

		// CreateBatch failure marks job failed.
		stage.Store(1)
		j2 := &BatchJob{Id: "j2", Method: ChatCompletionMethod, Url: "/v1/chat/completions"}
		ep.sendBatch([]*BatchJob{j2})
		assert.Equal(t, BatchJobStatusFailed, j2.Status)
		require.Error(t, j2.Error)
	})

	t.Run("uploadFileFromBuffer decode, read body, and transport errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		_, err := ep.uploadFileFromBuffer(context.Background(), bytes.NewBufferString("{}"), "b.jsonl", "batch")
		require.Error(t, err)

		ep.client = failingBodyClient(errors.New("read failed"))
		_, err = ep.uploadFileFromBuffer(context.Background(), bytes.NewBufferString("{}"), "b.jsonl", "batch")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read file upload response")

		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial err")
			}),
		}
		_, err = ep.uploadFileFromBuffer(context.Background(), bytes.NewBufferString("{}"), "b.jsonl", "batch")
		require.Error(t, err)
	})

	t.Run("monitorBatchJob default poll interval with ctx cancel, check error, failed status, and retrieve error", func(t *testing.T) {
		epCancel := newBareTestEndpoint(t, "http://127.0.0.1/v1")
		epCancel.batchPollInterval = 0 // exercises default fallback
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		jCancel := &BatchJob{Id: "jc", Status: BatchJobStatusPending}
		epCancel.monitorBatchJob(canceledCtx, "batch-x", []*BatchJob{jCancel})
		assert.Equal(t, BatchJobStatusFailed, jCancel.Status)
		assert.ErrorIs(t, jCancel.Error, context.Canceled)

		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/batches/b1" {
				switch mode.Load() {
				case 0:
					w.WriteHeader(http.StatusInternalServerError)
				case 1:
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "b1", "status": "failed"})
				case 2:
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "b1", "status": "completed", "output_file_id": "missing-file"})
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		ep.batchPollInterval = time.Millisecond

		// Mode 0: checkBatchStatus fails
		j0 := &BatchJob{Id: "j0"}
		ep.monitorBatchJob(context.Background(), "b1", []*BatchJob{j0})
		assert.Equal(t, BatchJobStatusFailed, j0.Status)
		require.Error(t, j0.Error)

		// Mode 1: failed status
		mode.Store(1)
		j1 := &BatchJob{Id: "j1"}
		ep.monitorBatchJob(context.Background(), "b1", []*BatchJob{j1})
		assert.Equal(t, BatchJobStatusFailed, j1.Status)
		assert.Contains(t, j1.Error.Error(), "failed")

		// Mode 2: completed but retrieveBatchResults fails (404 on file content)
		mode.Store(2)
		j2 := &BatchJob{Id: "j2"}
		ep.monitorBatchJob(context.Background(), "b1", []*BatchJob{j2})
		assert.Equal(t, BatchJobStatusFailed, j2.Status)
		require.Error(t, j2.Error)
	})

	t.Run("retrieveBatchResults strict custom_id, malformed lines, and downloadFileContent errors", func(t *testing.T) {
		var payload atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(payload.Load().(string)))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")

		// Strictly correlates by custom_id, ignoring lines without custom_id or unknown custom_id.
		payload.Store(strings.Join([]string{
			`{"id":"raw-without-custom-id"}`,
			`{"custom_id":"unknown","response":{"status_code":200,"body":{"id":"r-unknown"}}}`,
			`{"custom_id":"j1","response":{"status_code":200,"body":{"id":"r1"}}}`,
		}, "\n") + "\n")
		j1 := &BatchJob{Id: "j1", Status: BatchJobStatusPending}
		jUnmatched := &BatchJob{Id: "j-unmatched", Status: BatchJobStatusPending}
		err := ep.retrieveBatchResults(context.Background(), []*BatchJob{nil, jUnmatched, j1}, "out-1", "")
		require.NoError(t, err)
		require.NotNil(t, j1.Result)
		assert.Equal(t, "r1", j1.Result.Id)
		assert.Equal(t, BatchJobStatusCompleted, j1.Status)
		// jUnmatched must NOT receive the raw-without-custom-id or unknown line via slice position!
		assert.Equal(t, BatchJobStatusPending, jUnmatched.Status)
		assert.Nil(t, jUnmatched.Result)

		// Invalid JSON syntax fails decoder.Decode(&rawLine)
		payload.Store("{invalid")
		jBadSyntax := &BatchJob{Id: "j-bad-syntax", Status: BatchJobStatusPending}
		err = ep.retrieveBatchResults(context.Background(), []*BatchJob{jBadSyntax}, "out-1", "")
		require.Error(t, err)

		// Valid JSON scalar fails unmarshal into batch envelope
		payload.Store("123\n")
		jScalar := &BatchJob{Id: "j-scalar", Status: BatchJobStatusPending}
		err = ep.retrieveBatchResults(context.Background(), []*BatchJob{jScalar}, "out-1", "")
		require.Error(t, err)

		// handleBatchError safely skips nil entries and does not overwrite already settled jobs.
		jFresh := &BatchJob{Id: "j-fresh", Status: BatchJobStatusPending}
		ep.handleBatchError([]*BatchJob{nil, j1, jFresh}, errors.New("boom"))
		assert.Equal(t, BatchJobStatusCompleted, j1.Status, "already settled job must never be overwritten")
		assert.Equal(t, BatchJobStatusFailed, jFresh.Status)

		// downloadFileContent invalid ID & transport error
		_, err = ep.downloadFileContent(context.Background(), "../bad")
		require.Error(t, err)

		ep.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("transport err")
			}),
		}
		_, err = ep.downloadFileContent(context.Background(), "file-ok")
		require.Error(t, err)
	})
}

func TestBatchPipeline_ErrorFileMissingRowAndRetryCleanup(t *testing.T) {
	t.Run("partial output + error_file_id + missing row settle every waiter once and clean map", func(t *testing.T) {
		var (
			mu          sync.Mutex
			uploadedIDs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
				mr, err := r.MultipartReader()
				require.NoError(t, err)
				for {
					p, err := mr.NextPart()
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
					if p.FormName() == "file" {
						data, err := io.ReadAll(p)
						require.NoError(t, err)
						mu.Lock()
						for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
							var job BatchJob
							require.NoError(t, json.Unmarshal([]byte(line), &job))
							uploadedIDs = append(uploadedIDs, job.Id)
						}
						mu.Unlock()
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-partial"})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/batches":
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-partial"})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/batches/batch-partial":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"id":             "batch-partial",
					"status":         "completed",
					"output_file_id": "out-partial",
					"error_file_id":  "err-partial",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/files/out-partial/content":
				// Only return reqA (out of order with a bogus unknown row and a missing-custom_id row).
				var buf bytes.Buffer
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"response": map[string]any{"status_code": 200, "body": openai.ChatCompletionResponse{Id: "must-not-match"}},
				})
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"custom_id": "unknown-id",
					"response":  map[string]any{"status_code": 200, "body": openai.ChatCompletionResponse{Id: "wrong"}},
				})
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"custom_id": r.Header.Get("X-Test-Dummy"), // empty -> ignored
				})
				reqA := &openai.ChatCompletionRequest{
					Model:    "gpt-5.4-mini",
					Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("item-ok")}}},
				}
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"custom_id": generateJobId(reqA),
					"response": map[string]any{
						"status_code": 200,
						"body": openai.ChatCompletionResponse{
							Id: "resp-ok",
							Choices: []openai.Choice{
								{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("success")}}},
							},
						},
					},
				})
				_, _ = w.Write(buf.Bytes())
			case r.Method == http.MethodGet && r.URL.Path == "/v1/files/err-partial/content":
				reqErrResp := &openai.ChatCompletionRequest{
					Model:    "gpt-5.4-mini",
					Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("item-http-err")}}},
				}
				reqErrObj := &openai.ChatCompletionRequest{
					Model:    "gpt-5.4-mini",
					Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("item-obj-err")}}},
				}
				var buf bytes.Buffer
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"custom_id": generateJobId(reqErrResp),
					"response": map[string]any{
						"status_code": 400,
						"body": map[string]any{
							"error": map[string]any{
								"code":    "context_length_exceeded",
								"type":    "invalid_request_error",
								"message": "prompt too long",
							},
						},
					},
				})
				_ = json.NewEncoder(&buf).Encode(map[string]any{
					"custom_id": generateJobId(reqErrObj),
					"error": map[string]any{
						"code":    "batch_expired",
						"message": "request expired before execution",
					},
				})
				_, _ = w.Write(buf.Bytes())
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
		require.NoError(t, err)
		ep.batchFlushInterval = 25 * time.Millisecond
		ep.batchPollInterval = 5 * time.Millisecond
		defer func() { _ = ep.Shutdown() }()

		makeReq := func(txt string) *openai.ChatCompletionRequest {
			return &openai.ChatCompletionRequest{
				Model:    "gpt-5.4-mini",
				Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr(txt)}}},
			}
		}

		reqOK := makeReq("item-ok")
		reqHTTPErr := makeReq("item-http-err")
		reqObjErr := makeReq("item-obj-err")
		reqMissing := makeReq("item-missing")

		type result struct {
			resp *openai.ChatCompletionResponse
			err  error
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		chOK := make(chan result, 1)
		chHTTPErr := make(chan result, 1)
		chObjErr := make(chan result, 1)
		chMissing := make(chan result, 1)

		go func() { r, e := ep.GenerateBatchChatCompletion(ctx, reqOK); chOK <- result{r, e} }()
		go func() { r, e := ep.GenerateBatchChatCompletion(ctx, reqHTTPErr); chHTTPErr <- result{r, e} }()
		go func() { r, e := ep.GenerateBatchChatCompletion(ctx, reqObjErr); chObjErr <- result{r, e} }()
		go func() { r, e := ep.GenerateBatchChatCompletion(ctx, reqMissing); chMissing <- result{r, e} }()

		resOK := <-chOK
		resHTTPErr := <-chHTTPErr
		resObjErr := <-chObjErr
		resMissing := <-chMissing

		require.NoError(t, resOK.err)
		require.NotNil(t, resOK.resp)
		assert.Equal(t, "resp-ok", resOK.resp.Id)

		require.Error(t, resHTTPErr.err)
		assert.Contains(t, resHTTPErr.err.Error(), "prompt too long")
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, resHTTPErr.err, &statusErr)
		assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
		assert.Equal(t, "context_length_exceeded", statusErr.Code)

		require.Error(t, resObjErr.err)
		assert.Contains(t, resObjErr.err.Error(), "request expired before execution")

		require.Error(t, resMissing.err)
		assert.Contains(t, resMissing.err.Error(), "without result or error")

		ep.batchJobMutex.RLock()
		remaining := len(ep.batchJobs)
		ep.batchJobMutex.RUnlock()
		assert.Zero(t, remaining, "all completed and failed jobs must be deleted from batchJobs")
	})

	t.Run("expired batch reads both output_file_id and error_file_id and settles remaining jobs", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/batches/b-exp":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"id":             "b-exp",
					"status":         "expired",
					"output_file_id": "out-exp",
					"error_file_id":  "err-exp",
				})
			case "/v1/files/out-exp/content":
				_, _ = w.Write([]byte(`{"custom_id":"j-done","response":{"status_code":200,"body":{"id":"resp-done"}}}` + "\n"))
			case "/v1/files/err-exp/content":
				_, _ = w.Write([]byte(`{"custom_id":"j-err","error":{"code":"batch_expired","message":"timed out in queue"}}` + "\n"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		ep.batchPollInterval = time.Millisecond

		jDone := &BatchJob{Id: "j-done", Status: BatchJobStatusPending, Waiters: []chan struct{}{make(chan struct{})}}
		jErr := &BatchJob{Id: "j-err", Status: BatchJobStatusPending, Waiters: []chan struct{}{make(chan struct{})}}
		jLeft := &BatchJob{Id: "j-left", Status: BatchJobStatusPending, Waiters: []chan struct{}{make(chan struct{})}}
		ep.batchJobs[jDone.Id] = jDone
		ep.batchJobs[jErr.Id] = jErr
		ep.batchJobs[jLeft.Id] = jLeft

		ep.monitorBatchJob(context.Background(), "b-exp", []*BatchJob{jDone, jErr, jLeft})

		assert.Equal(t, BatchJobStatusCompleted, jDone.Status)
		require.NotNil(t, jDone.Result)
		assert.Equal(t, "resp-done", jDone.Result.Id)

		assert.Equal(t, BatchJobStatusFailed, jErr.Status)
		require.ErrorContains(t, jErr.Error, "timed out in queue")

		assert.Equal(t, BatchJobStatusFailed, jLeft.Status)
		require.ErrorContains(t, jLeft.Error, "ended with status expired")

		assert.Empty(t, ep.batchJobs)
	})

	t.Run("retry after failure starts fresh and does not return stale cached failure", func(t *testing.T) {
		var batchNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-retry"})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/batches":
				n := batchNum.Add(1)
				if n == 1 {
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-fail"})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-ok"})
				}
			case r.Method == http.MethodGet && r.URL.Path == "/v1/batches/batch-fail":
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "batch-fail", "status": "failed"})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/batches/batch-ok":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"id":             "batch-ok",
					"status":         "completed",
					"output_file_id": "out-retry",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/files/out-retry/content":
				req := &openai.ChatCompletionRequest{
					Model:    "gpt-5.4-mini",
					Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("retry-me")}}},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"custom_id": generateJobId(req),
					"response": map[string]any{
						"status_code": 200,
						"body": openai.ChatCompletionResponse{
							Id: "resp-retried-ok",
							Choices: []openai.Choice{
								{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("recovered")}}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep, err := NewEndpoint("openai", "us", srv.URL+"/v1", "test-key")
		require.NoError(t, err)
		ep.batchFlushInterval = 10 * time.Millisecond
		ep.batchPollInterval = 5 * time.Millisecond
		defer func() { _ = ep.Shutdown() }()

		req := &openai.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("retry-me")}}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		// First attempt fails.
		_, err = ep.GenerateBatchChatCompletion(ctx, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed")

		ep.batchJobMutex.RLock()
		assert.Empty(t, ep.batchJobs, "failed job must be evicted from batchJobs immediately")
		ep.batchJobMutex.RUnlock()

		// Identical second attempt starts fresh and succeeds!
		resp, err := ep.GenerateBatchChatCompletion(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "resp-retried-ok", resp.Id)
		assert.Equal(t, int32(2), batchNum.Load())

		ep.batchJobMutex.RLock()
		assert.Empty(t, ep.batchJobs, "completed retried job must be evicted from batchJobs immediately")
		ep.batchJobMutex.RUnlock()
	})
}

func TestPing_TransportError(t *testing.T) {
	ep := newBareTestEndpoint(t, "http://127.0.0.1/v1")
	ep.client = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}),
	}
	_, err := ep.Ping(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send request")
}

func TestMarshalAndEndpointURLBuildErrors(t *testing.T) {
	t.Run("marshal errors on NaN float fields", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1/v1")
		nan := float32(math.NaN())

		// GenerateChatCompletionStream marshal error
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:       "gpt-6.2-sol",
			Temperature: &nan,
		})
		for range respCh {
			t.Fatal("unexpected chunk on marshal error")
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to marshal request")

		// GenerateSpeech marshal error
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model: "tts-1",
			Input: "hi",
			Voice: "alloy",
			Speed: &nan,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to marshal request")

		// sendBatch -> createBatchFileInMemory marshal error
		job := &BatchJob{
			Id:     "nan-job",
			Method: ChatCompletionMethod,
			Url:    "/v1/chat/completions",
			Body: &openai.ChatCompletionRequest{
				Model:       "gpt-6.2-sol",
				Temperature: &nan,
			},
		}
		ep.sendBatch([]*BatchJob{job})
		assert.Equal(t, BatchJobStatusFailed, job.Status)
		require.Error(t, job.Error)
	})

	t.Run("endpointURL build failure across all endpoint methods", func(t *testing.T) {
		ep := newBareTestEndpoint(t, "http://127.0.0.1/v1")
		ep.baseUrl = &url.URL{Scheme: "http", Host: "bad\x7fhost"}
		ctx := context.Background()

		_, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "m"})
		require.Error(t, err)

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{Model: "m"})
		for range respCh {
		}
		require.Error(t, <-errCh)

		_, err = ep.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "m", Prompt: "p"})
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "m", Input: []string{"x"}})
		require.Error(t, err)

		_, err = ep.CreateBatch(ctx, &openai.CreateBatchRequest{InputFileID: "f"})
		require.Error(t, err)

		_, err = ep.GetBatch(ctx, "batch_1")
		require.Error(t, err)

		_, err = ep.ListBatches(ctx, nil, nil)
		require.Error(t, err)

		_, err = ep.CancelBatch(ctx, "batch_1")
		require.Error(t, err)

		_, err = ep.uploadFileFromBuffer(ctx, bytes.NewBufferString("{}"), "f.jsonl", "batch")
		require.Error(t, err)

		_, err = ep.downloadFileContent(ctx, "file_1")
		require.Error(t, err)

		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat"})
		require.Error(t, err)

		_, err = ep.EditImage(ctx, &openai.ImageEditRequest{Prompt: "cat", ImageData: []byte("png")})
		require.Error(t, err)

		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{Filename: "a.wav", AudioData: []byte("wav")})
		require.Error(t, err)

		_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{Filename: "a.wav", AudioData: []byte("wav")})
		require.Error(t, err)

		_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{Model: "tts-1", Input: "hi", Voice: "alloy"})
		require.Error(t, err)

		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"hi"}})
		require.Error(t, err)

		_, err = ep.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{TrainingFile: "f", Model: "m"})
		require.Error(t, err)

		_, err = ep.GetFineTuningJob(ctx, "ftjob_1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(ctx, nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(ctx, "ftjob_1")
		require.Error(t, err)

		_, err = ep.Ping(ctx)
		require.Error(t, err)
	})
}

func TestOpenAIEndpoint_FileStagingEndpoint(t *testing.T) {
	var uploadedPurpose, uploadedFilename, uploadedPayload string
	var returnEmptyID bool
	var failUpload bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
			if failUpload {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			for {
				part, pErr := mr.NextPart()
				if errors.Is(pErr, io.EOF) {
					break
				}
				require.NoError(t, pErr)
				data, readErr := io.ReadAll(io.LimitReader(part, 1<<20))
				require.NoError(t, readErr)
				_ = part.Close()
				switch part.FormName() {
				case "purpose":
					uploadedPurpose = string(data)
				case "file":
					uploadedFilename = part.FileName()
					uploadedPayload = string(data)
				}
			}

			w.Header().Set("Content-Type", "application/json")
			if returnEmptyID {
				_, _ = w.Write([]byte(`{"id":""}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"file-upstream-99"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1/files/file-upstream-99/content":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(`{"result":"ok"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1/files/file-missing/content":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewEndpoint("openai", "openai", srv.URL+"/v1", "test-api-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Empty purpose fails closed
	_, err = ep.UploadUpstreamFile(context.Background(), "train.jsonl", "   ", []byte(`{}`))
	require.Error(t, err)

	// Successful upload sanitizes filename and returns upstream ID
	id, err := ep.UploadUpstreamFile(context.Background(), "../../train.jsonl", "fine-tune", []byte(`{"messages":[]}`))
	require.NoError(t, err)
	assert.Equal(t, "file-upstream-99", id)
	assert.Equal(t, "fine-tune", uploadedPurpose)
	assert.Equal(t, "train.jsonl", uploadedFilename)
	assert.Equal(t, `{"messages":[]}`, uploadedPayload)

	// Empty upstream ID fails closed
	returnEmptyID = true
	_, err = ep.UploadUpstreamFile(context.Background(), "", "batch", []byte(`{}`))
	require.Error(t, err)
	returnEmptyID = false

	// Upstream error propagates
	failUpload = true
	_, err = ep.UploadUpstreamFile(context.Background(), "b.jsonl", "batch", []byte(`{}`))
	require.Error(t, err)
	failUpload = false

	// Download content succeeds
	content, err := ep.DownloadUpstreamFileContent(context.Background(), "file-upstream-99")
	require.NoError(t, err)
	assert.Equal(t, `{"result":"ok"}`, string(content))

	// Invalid file ID (path traversal) fails closed
	_, err = ep.DownloadUpstreamFileContent(context.Background(), "../secret")
	require.Error(t, err)

	// Missing file returns error
	_, err = ep.DownloadUpstreamFileContent(context.Background(), "file-missing")
	require.Error(t, err)
}
