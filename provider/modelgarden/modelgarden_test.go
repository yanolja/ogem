package modelgarden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/openai"
)

type rotatingTokenSource struct {
	mu      sync.Mutex
	counter int
	err     error
	empty   bool
}

func (r *rotatingTokenSource) Token() (*oauth2.Token, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	if r.empty {
		return &oauth2.Token{AccessToken: ""}, nil
	}
	r.counter++
	return &oauth2.Token{
		AccessToken: fmt.Sprintf("gcp-token-%d", r.counter),
		TokenType:   "Bearer",
		Expiry:      time.Now().Add(time.Hour),
	}, nil
}

func TestDefaultBaseURL(t *testing.T) {
	t.Run("regional endpoint", func(t *testing.T) {
		u, err := DefaultBaseURL("my-gcp-project", "us-central1")
		require.NoError(t, err)
		assert.Equal(t,
			"https://us-central1-aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/us-central1/endpoints/openapi",
			u,
		)
	})

	t.Run("global endpoint", func(t *testing.T) {
		u, err := DefaultBaseURL("my-gcp-project", "global")
		require.NoError(t, err)
		assert.Equal(t,
			"https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global/endpoints/openapi",
			u,
		)
	})

	t.Run("rejects invalid project or region", func(t *testing.T) {
		_, err := DefaultBaseURL("", "us-central1")
		require.ErrorContains(t, err, "project ID")

		_, err = DefaultBaseURL("../evil", "us-central1")
		require.Error(t, err)

		_, err = DefaultBaseURL("proj?x=1", "us-central1")
		require.Error(t, err)

		_, err = DefaultBaseURL("my-proj", "")
		require.ErrorContains(t, err, "region")

		_, err = DefaultBaseURL("my-proj", "us-central1.evil.com")
		require.Error(t, err)

		_, err = DefaultBaseURL("my-proj", "-us-central1")
		require.Error(t, err)
	})

	t.Run("api version overrides for preview MaaS models", func(t *testing.T) {
		u, err := DefaultBaseURLWithAPIVersion("my-gcp-project", "us-central1", "v1beta1")
		require.NoError(t, err)
		assert.Equal(t,
			"https://us-central1-aiplatform.googleapis.com/v1beta1/projects/my-gcp-project/locations/us-central1/endpoints/openapi",
			u,
		)

		uGlobal, err := DefaultBaseURLWithAPIVersion("my-gcp-project", "global", "v1beta1")
		require.NoError(t, err)
		assert.Equal(t,
			"https://aiplatform.googleapis.com/v1beta1/projects/my-gcp-project/locations/global/endpoints/openapi",
			uGlobal,
		)

		uDefault, err := DefaultBaseURLWithAPIVersion("my-gcp-project", "us-central1", "")
		require.NoError(t, err)
		assert.Equal(t,
			"https://us-central1-aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/us-central1/endpoints/openapi",
			uDefault,
		)

		_, err = DefaultBaseURLWithAPIVersion("my-gcp-project", "us-central1", "v2")
		require.ErrorContains(t, err, "unsupported model garden API version")
	})
}

func TestNewEndpointWithConfig_Validation(t *testing.T) {
	staticTS := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"})

	t.Run("regional default URL construction", func(t *testing.T) {
		ep, err := NewEndpointWithConfig(Config{
			ProjectID:   "demo-proj",
			Region:      "europe-west4",
			TokenSource: staticTS,
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, "modelgarden", ep.Provider())
		assert.Equal(t, "europe-west4", ep.Region())
		assert.Equal(t,
			"https://europe-west4-aiplatform.googleapis.com/v1/projects/demo-proj/locations/europe-west4/endpoints/openapi",
			ep.baseURL.String(),
		)
	})

	t.Run("global default URL construction", func(t *testing.T) {
		ep, err := NewEndpointWithConfig(Config{
			ProjectID:   "demo-proj",
			Region:      "GLOBAL",
			TokenSource: staticTS,
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, GlobalRegion, ep.Region())
		assert.Equal(t,
			"https://aiplatform.googleapis.com/v1/projects/demo-proj/locations/global/endpoints/openapi",
			ep.baseURL.String(),
		)
	})

	t.Run("rejects invalid BaseURL scheme or missing host", func(t *testing.T) {
		_, err := NewEndpointWithConfig(Config{
			BaseURL:     "ftp://example.com/v1",
			TokenSource: staticTS,
		})
		require.Error(t, err)

		_, err = NewEndpointWithConfig(Config{
			BaseURL:     "https:///missing-host",
			TokenSource: staticTS,
		})
		require.Error(t, err)
	})

	t.Run("NewEndpoint and NewEndpointWithAPIVersion validate inputs before ADC lookup", func(t *testing.T) {
		_, err := NewEndpoint("", "us-central1")
		require.ErrorContains(t, err, "project ID")

		_, err = NewEndpoint("demo-proj", "")
		require.ErrorContains(t, err, "region")

		_, err = NewEndpointWithAPIVersion("demo-proj", "us-central1", "v99")
		require.ErrorContains(t, err, "unsupported model garden API version")

		epBeta, err := NewEndpointWithConfig(Config{
			ProjectID:   "demo-proj",
			Region:      "us-central1",
			APIVersion:  "v1beta1",
			TokenSource: staticTS,
		})
		require.NoError(t, err)
		defer func() { _ = epBeta.Shutdown() }()
		assert.Equal(t,
			"https://us-central1-aiplatform.googleapis.com/v1beta1/projects/demo-proj/locations/us-central1/endpoints/openapi",
			epBeta.baseURL.String(),
		)
	})
}

func TestModelGardenChatStreamEmbeddingAndPing(t *testing.T) {
	var authCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		assert.True(t, strings.HasPrefix(authHeader, "Bearer gcp-token-"), "unexpected auth header")
		authCount.Add(1)

		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

			if req.Stream != nil && *req.Stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				assert.Equal(t, "deepseek-ai/deepseek-r1-0528-maas", req.Model)
				require.NotNil(t, req.StreamOptions)
				require.NotNil(t, req.StreamOptions.IncludeUsage)
				assert.True(t, *req.StreamOptions.IncludeUsage)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"mg-stream-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"deepseek-ai/deepseek-r1-0528-maas\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"step 1\"}}]}\n\n" +
						"data: {\"id\":\"mg-stream-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"deepseek-ai/deepseek-r1-0528-maas\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}

			answer := "hello from " + req.Model
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id:      "mg-chat-1",
				Object:  "chat.completion",
				Created: 123,
				Model:   req.Model,
				Choices: []openai.Choice{
					{
						Index:        0,
						FinishReason: "stop",
						Message: openai.Message{
							Role:    "assistant",
							Content: &openai.MessageContent{String: &answer},
						},
					},
				},
				Usage: openai.Usage{PromptTokens: 8, CompletionTokens: 4, TotalTokens: 12},
			})

		case "/embeddings":
			var req openai.EmbeddingRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "qwen/qwen3-embedding-8b-maas", req.Model)
			assert.Equal(t, []string{"alpha", "beta"}, req.Input)

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  req.Model,
				Data: []openai.EmbeddingObject{
					{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2}},
					{Object: "embedding", Index: 1, Embedding: []float32{0.3, 0.4}},
				},
				Usage: openai.EmbeddingUsage{PromptTokens: 6, TotalTokens: 6},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewEndpointWithConfig(Config{
		ProjectID:   "demo-proj",
		Region:      "us-central1",
		BaseURL:     srv.URL,
		TokenSource: &rotatingTokenSource{},
		HTTPClient:  srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Non-streaming chat completion
	prompt := "hello"
	chatResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "meta/llama-4-scout-17b-16e-instruct-maas",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	require.NoError(t, err)
	require.Len(t, chatResp.Choices, 1)
	assert.Equal(t, "hello from meta/llama-4-scout-17b-16e-instruct-maas", *chatResp.Choices[0].Message.Content.String)
	assert.Equal(t, int32(12), chatResp.Usage.TotalTokens)

	// Streaming chat completion (SSE with reasoning_content + usage)
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "deepseek-ai/deepseek-r1-0528-maas",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	})
	var text, reasoning strings.Builder
	var streamUsage *openai.Usage
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				text.WriteString(*ch.Delta.Content)
			}
			if ch.Delta.ReasoningContent != nil {
				reasoning.WriteString(*ch.Delta.ReasoningContent)
			}
		}
		if chunk.Usage != nil {
			streamUsage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "step 1", reasoning.String())
	assert.Equal(t, "answer", text.String())
	require.NotNil(t, streamUsage)
	assert.Equal(t, int32(15), streamUsage.TotalTokens)

	// Embeddings
	embResp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
		Model: "qwen/qwen3-embedding-8b-maas",
		Input: []string{"alpha", "beta"},
	})
	require.NoError(t, err)
	require.Len(t, embResp.Data, 2)
	assert.Equal(t, []float32{0.3, 0.4}, embResp.Data[1].Embedding)
	assert.Equal(t, int32(6), embResp.Usage.TotalTokens)

	// Ping
	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, time.Duration(0))

	// All 4 operations refreshed/fetched OAuth2 token cleanly.
	assert.Equal(t, int32(4), authCount.Load())
}

func TestModelGardenErrorsAndUnsupportedMethods(t *testing.T) {
	t.Run("upstream 429 reports quota error for both chat and stream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit hit"}}`))
		}))
		defer srv.Close()

		ep, err := NewEndpointWithConfig(Config{
			BaseURL:     srv.URL,
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "secret-bearer-token"}),
			HTTPClient:  srv.Client(),
		})
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		msg := "hi"
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "qwen/qwen3.8-27b-maas",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")
		assert.NotContains(t, err.Error(), "secret-bearer-token")

		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "qwen/qwen3.8-27b-maas",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		for range respCh {
		}
		streamErr := <-errCh
		require.Error(t, streamErr)
		assert.Contains(t, streamErr.Error(), "quota")
		assert.NotContains(t, streamErr.Error(), "secret-bearer-token")

		_, err = ep.Ping(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")
	})

	t.Run("token source failure and empty token fail closed", func(t *testing.T) {
		epErr, err := NewEndpointWithConfig(Config{
			BaseURL:     "http://127.0.0.1:1",
			TokenSource: &rotatingTokenSource{err: errors.New("adc unavailable")},
		})
		require.NoError(t, err)
		msg := "hi"
		_, err = epErr.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "mistralai/mistral-large-4-0-maas",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.ErrorContains(t, err, "OAuth2 token")

		epEmpty, err := NewEndpointWithConfig(Config{
			BaseURL:     "http://127.0.0.1:1",
			TokenSource: &rotatingTokenSource{empty: true},
		})
		require.NoError(t, err)
		_, err = epEmpty.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "mistralai/mistral-large-4-0-maas",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
		})
		require.ErrorContains(t, err, "empty OAuth2 access token")
	})

	t.Run("input validation and unsupported operations", func(t *testing.T) {
		ep, err := NewEndpointWithConfig(Config{
			BaseURL:     "https://example.com/v1",
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}),
		})
		require.NoError(t, err)

		_, err = ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{})
		require.Error(t, err)

		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		_, err = ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "m"})
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "x"})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.ErrorContains(t, err, "not supported")
		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.ErrorContains(t, err, "not supported")
		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.ErrorContains(t, err, "not supported")
		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.ErrorContains(t, err, "not supported")
	})
}

func TestModelGardenStreamOptionsIncludeUsage(t *testing.T) {
	var seenIncludeUsage []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openai.ChatCompletionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.NotNil(t, req.StreamOptions)
		require.NotNil(t, req.StreamOptions.IncludeUsage)
		seenIncludeUsage = append(seenIncludeUsage, *req.StreamOptions.IncludeUsage)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"id\":\"mg-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ep, err := NewEndpointWithConfig(Config{
		BaseURL:     srv.URL,
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}),
		HTTPClient:  srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	prompt := "hi"
	// 1. StreamOptions == nil -> defaults IncludeUsage: true
	origReq1 := &openai.ChatCompletionRequest{
		Model:    "meta/llama-4-scout-17b-16e-instruct-maas",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
	}
	ch, errCh := ep.GenerateChatCompletionStream(context.Background(), origReq1)
	for range ch {
	}
	require.NoError(t, <-errCh)
	assert.Nil(t, origReq1.StreamOptions, "must not mutate caller request")

	// 2. StreamOptions != nil with IncludeUsage == nil -> defaults IncludeUsage: true
	obf := true
	origOpts := &openai.StreamOptions{IncludeObfuscation: &obf}
	ch, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:         "meta/llama-4-scout-17b-16e-instruct-maas",
		Messages:      []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		StreamOptions: origOpts,
	})
	for range ch {
	}
	require.NoError(t, <-errCh)
	assert.Nil(t, origOpts.IncludeUsage, "must not mutate caller StreamOptions")

	// 3. Explicit IncludeUsage: false is preserved
	incFalse := false
	ch, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:         "meta/llama-4-scout-17b-16e-instruct-maas",
		Messages:      []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
		StreamOptions: &openai.StreamOptions{IncludeUsage: &incFalse},
	})
	for range ch {
	}
	require.NoError(t, <-errCh)

	assert.Equal(t, []bool{true, true, false}, seenIncludeUsage)
}
