package bfl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func strPtr(s string) *string { return &s }
func i32Ptr(v int32) *int32   { return &v }

func TestNewEndpoint(t *testing.T) {
	t.Run("fails closed on empty api key", func(t *testing.T) {
		_, err := NewEndpoint("eu", "https://api.bfl.ai/v1", "  ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api key")
	})

	t.Run("fails closed on invalid base URL", func(t *testing.T) {
		for _, raw := range []string{
			"://bad-url",
			"ftp://api.bfl.ai/v1",
			"https://",
		} {
			_, err := NewEndpoint("eu", raw, "bfl-key")
			require.Error(t, err, "url=%q", raw)
		}
	})

	t.Run("defaults region, base URL, and poll interval", func(t *testing.T) {
		ep, err := NewEndpoint("", "", "bfl-key")
		require.NoError(t, err)
		assert.Equal(t, "bfl", ep.Provider())
		assert.Equal(t, REGION, ep.Region())
		assert.Equal(t, defaultBaseURL, ep.baseURL.String())
		assert.Equal(t, int64(defaultPollInterval), ep.pollInterval.Load())

		ep.WithPollInterval(0)
		assert.Equal(t, int64(defaultPollInterval), ep.pollInterval.Load())

		ep.WithPollInterval(5 * time.Millisecond)
		assert.Equal(t, int64(5*time.Millisecond), ep.pollInterval.Load())
		require.NoError(t, ep.Shutdown())
	})
}

func TestParseDimensions(t *testing.T) {
	w, h, err := parseDimensions(nil)
	require.NoError(t, err)
	assert.Equal(t, 1024, w)
	assert.Equal(t, 1024, h)

	w, h, err = parseDimensions(strPtr("1024x1792"))
	require.NoError(t, err)
	assert.Equal(t, 1024, w)
	assert.Equal(t, 1792, h)

	w, h, err = parseDimensions(strPtr("100x3000"))
	require.NoError(t, err)
	assert.Equal(t, 256, w)
	assert.Equal(t, 2048, h)

	w, h, err = parseDimensions(strPtr("500x750"))
	require.NoError(t, err)
	assert.Equal(t, 512, w)
	assert.Equal(t, 736, h)

	for _, bad := range []string{"1024", "0x1024", "1024x-1", "abcx512", "512xxyz"} {
		_, _, err = parseDimensions(strPtr(bad))
		require.Error(t, err, "size=%q", bad)
	}
}

func TestGenerateImagePollingAndFormats(t *testing.T) {
	t.Run("polls polling_url until Ready and returns URL", func(t *testing.T) {
		var pollCount atomic.Int32
		var gotSubmit generateRequest
		var gotModelPath string

		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "bfl-secret", r.Header.Get("x-key"))
			switch {
			case r.Method == http.MethodPost:
				gotModelPath = r.URL.Path
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &gotSubmit)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(submitResponse{
					ID:         "task-123",
					PollingURL: srvURL + "/v1/poll?id=task-123",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/poll":
				n := pollCount.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					_, _ = w.Write([]byte(`{"id":"task-123","status":"Pending"}`))
					return
				}
				if n == 2 {
					_, _ = w.Write([]byte(`{"id":"task-123","status":"Queued"}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"task-123","status":"Ready","result":{"sample":"` + srvURL + `/images/out.png"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-secret")
		require.NoError(t, err)
		ep.WithPollInterval(1 * time.Millisecond)

		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "A mountain lake at sunrise",
			Model:  strPtr("flux-pro-1.1-ultra"),
			Size:   strPtr("1024x1792"),
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/flux-pro-1.1-ultra", gotModelPath)
		assert.Equal(t, "A mountain lake at sunrise", gotSubmit.Prompt)
		assert.Equal(t, 1024, gotSubmit.Width)
		assert.Equal(t, 1792, gotSubmit.Height)
		assert.Equal(t, int32(3), pollCount.Load())
		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].URL)
		assert.Equal(t, srvURL+"/images/out.png", *resp.Data[0].URL)
	})

	t.Run("falls back to get_result when polling_url is omitted and downloads b64_json without x-key", func(t *testing.T) {
		imageBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
		var gotAssetKey string

		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/flux-pro-1.1":
				assert.Equal(t, "bfl-secret", r.Header.Get("x-key"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"task-456"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/get_result":
				assert.Equal(t, "bfl-secret", r.Header.Get("x-key"))
				assert.Equal(t, "task-456", r.URL.Query().Get("id"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"task-456","status":"Ready","result":{"sample":"` + srvURL + `/cdn/result.png"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/cdn/result.png":
				gotAssetKey = r.Header.Get("x-key")
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(imageBytes)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-secret")
		require.NoError(t, err)
		ep.WithPollInterval(1 * time.Millisecond)

		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt:         "Minimalist geometric sculpture",
			ResponseFormat: strPtr("b64_json"),
		})
		require.NoError(t, err)
		assert.Empty(t, gotAssetKey, "x-key must never be forwarded to sample download URL")
		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].B64JSON)
		assert.Equal(t, base64.StdEncoding.EncodeToString(imageBytes), *resp.Data[0].B64JSON)
	})
}

func TestGenerateImageSecurityAndErrors(t *testing.T) {
	t.Run("rejects cross-origin polling_url to prevent credential exfiltration", func(t *testing.T) {
		attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("attacker origin must never be polled")
			w.WriteHeader(http.StatusOK)
		}))
		defer attacker.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(submitResponse{
				ID:         "task-evil",
				PollingURL: attacker.URL + "/steal-key",
			})
		}))
		defer srv.Close()

		ep, err := NewEndpoint("eu", srv.URL+"/v1", "top-secret-x-key")
		require.NoError(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "test"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "origin mismatch")
		assert.NotContains(t, err.Error(), "top-secret-x-key")
	})

	t.Run("cancels polling cleanly via context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"id":"slow-task"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"slow-task","status":"Pending"}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-key")
		require.NoError(t, err)
		ep.WithPollInterval(5 * time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "slow"})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("handles terminal statuses and missing sample", func(t *testing.T) {
		statuses := []struct {
			body    string
			wantErr string
		}{
			{`{"id":"t","status":"Error"}`, "Error"},
			{`{"id":"t","status":"Content Moderated"}`, "Content Moderated"},
			{`{"id":"t","status":"Request Moderated"}`, "Request Moderated"},
			{`{"id":"t","status":"Task not found"}`, "Task not found"},
			{`{"id":"t","status":"UnknownStatus"}`, "unexpected status"},
			{`{"id":"t","status":"Ready"}`, "missing sample"},
		}

		for _, tc := range statuses {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					_, _ = w.Write([]byte(`{"id":"t"}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-key")
			require.NoError(t, err)
			ep.WithPollInterval(1 * time.Millisecond)

			_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "test"})
			srv.Close()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		}
	})

	t.Run("validation errors fail closed", func(t *testing.T) {
		ep, err := NewEndpoint("eu", "https://api.bfl.ai/v1", "bfl-key")
		require.NoError(t, err)

		_, err = ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "  "})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "hi",
			Model:  strPtr("../bad"),
		})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "hi",
			Size:   strPtr("invalid"),
		})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt:         "hi",
			ResponseFormat: strPtr("svg"),
		})
		require.Error(t, err)
	})

	t.Run("submit, poll, and download failures", func(t *testing.T) {
		cases := []struct {
			name   string
			handle func(w http.ResponseWriter, r *http.Request)
			format string
		}{
			{
				name: "submit 500",
				handle: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"detail":"submit boom"}`))
				},
			},
			{
				name: "submit malformed JSON",
				handle: func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(`{bad`))
				},
			},
			{
				name: "submit missing id and polling_url",
				handle: func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(`{}`))
				},
			},
			{
				name: "submit invalid polling_url",
				handle: func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(`{"polling_url":"://bad"}`))
				},
			},
			{
				name: "poll 500",
				handle: func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = w.Write([]byte(`{"id":"t1"}`))
						return
					}
					w.WriteHeader(http.StatusInternalServerError)
				},
			},
			{
				name: "poll bad JSON",
				handle: func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = w.Write([]byte(`{"id":"t1"}`))
						return
					}
					_, _ = w.Write([]byte(`{bad`))
				},
			},
			{
				name:   "b64_json invalid sample URL scheme",
				format: "b64_json",
				handle: func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = w.Write([]byte(`{"id":"t1"}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"t1","status":"Ready","result":{"sample":"file:///etc/passwd"}}`))
				},
			},
			{
				name:   "b64_json unparseable sample URL",
				format: "b64_json",
				handle: func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = w.Write([]byte(`{"id":"t1"}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"t1","status":"Ready","result":{"sample":"://bad-sample"}}`))
				},
			},
			{
				name:   "b64_json sample download 404",
				format: "b64_json",
				handle: func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = w.Write([]byte(`{"id":"t1"}`))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var srvURL string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.name == "b64_json sample download 404" && r.Method == http.MethodGet && r.URL.Path == "/v1/get_result" {
						_, _ = w.Write([]byte(`{"id":"t1","status":"Ready","result":{"sample":"` + srvURL + `/missing.png"}}`))
						return
					}
					tc.handle(w, r)
				}))
				defer srv.Close()
				srvURL = srv.URL

				ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-key")
				require.NoError(t, err)
				ep.WithPollInterval(1 * time.Millisecond)

				req := &openai.ImageGenerationRequest{Prompt: "test"}
				if tc.format != "" {
					req.ResponseFormat = strPtr(tc.format)
				}
				_, err = ep.GenerateImage(context.Background(), req)
				require.Error(t, err)
			})
		}
	})
}

func TestPing(t *testing.T) {
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/get_result", r.URL.Path)
		assert.Equal(t, "ping-health", r.URL.Query().Get("id"))
		assert.Equal(t, "bfl-ping-key", r.Header.Get("x-key"))
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	ep, err := NewEndpoint("eu", srv.URL+"/v1", "bfl-ping-key")
	require.NoError(t, err)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	statusCode = http.StatusNotFound
	lat, err = ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	for _, failStatus := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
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
	ep, err := NewEndpoint("eu", "https://api.bfl.ai/v1", "key")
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
	_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	require.Error(t, err)
	_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	require.Error(t, err)
	_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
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
