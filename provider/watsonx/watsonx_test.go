package watsonx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

func strPtr(s string) *string   { return &s }
func f32Ptr(v float32) *float32 { return &v }
func i32Ptr(v int32) *int32     { return &v }

func TestNewEndpoint(t *testing.T) {
	t.Run("fails closed on missing api key or project_id", func(t *testing.T) {
		_, err := NewEndpoint("us-south", "", "", "proj-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api key")

		_, err = NewEndpoint("us-south", "", "ibm-api-key", "  ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project_id")
	})

	t.Run("fails closed on invalid BaseURL or IAMURL", func(t *testing.T) {
		for _, bad := range []string{"://bad", "ftp://example.com", "https://"} {
			_, err := NewEndpointWithConfig(Config{
				BaseURL:   bad,
				APIKey:    "ibm-key",
				ProjectID: "proj-1",
			})
			require.Error(t, err)

			_, err = NewEndpointWithConfig(Config{
				IAMURL:    bad,
				APIKey:    "ibm-key",
				ProjectID: "proj-1",
			})
			require.Error(t, err)
		}
	})

	t.Run("defaults region, URLs, and API version", func(t *testing.T) {
		ep, err := NewEndpoint("", "", "ibm-key", "proj-1")
		require.NoError(t, err)
		assert.Equal(t, "watsonx", ep.Provider())
		assert.Equal(t, REGION, ep.Region())
		assert.Equal(t, defaultBaseURL, ep.baseURL.String())
		assert.Equal(t, defaultIAMURL, ep.iamURL.String())
		assert.Equal(t, defaultAPIVersion, ep.apiVersion)
		assert.True(t, ep.ownsHTTPClient)
		assert.True(t, ep.ownsStreamClient)
		require.NoError(t, ep.Shutdown())
	})

	t.Run("honors custom HTTP clients without taking ownership", func(t *testing.T) {
		customHTTP := provider.NewHTTPClient()
		customStream := provider.NewStreamHTTPClient()
		ep, err := NewEndpointWithConfig(Config{
			Region:       "eu-de",
			BaseURL:      "https://eu-de.ml.cloud.ibm.com/",
			IAMURL:       "https://iam.cloud.ibm.com/identity/token",
			APIKey:       "ibm-key",
			ProjectID:    "proj-eu",
			APIVersion:   "2025-02-01",
			HTTPClient:   customHTTP,
			StreamClient: customStream,
		})
		require.NoError(t, err)
		assert.Equal(t, "eu-de", ep.Region())
		assert.Equal(t, "2025-02-01", ep.apiVersion)
		assert.False(t, ep.ownsHTTPClient)
		assert.False(t, ep.ownsStreamClient)
		require.NoError(t, ep.Shutdown())
		customHTTP.CloseIdleConnections()
		customStream.CloseIdleConnections()
	})
}

func TestIAMTokenExchangeAndCaching(t *testing.T) {
	var (
		iamCalls     atomic.Int32
		tokenVersion atomic.Int32
		clockMu      sync.Mutex
		currentTime  = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	)

	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		currentTime = currentTime.Add(d)
		clockMu.Unlock()
	}

	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		raw, _ := io.ReadAll(r.Body)
		vals, err := url.ParseQuery(string(raw))
		require.NoError(t, err)
		assert.Equal(t, "urn:ibm:params:oauth:grant-type:apikey", vals.Get("grant_type"))
		assert.Equal(t, "ibm-super-secret-key", vals.Get("apikey"))

		iamCalls.Add(1)
		ver := tokenVersion.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if ver == 1 {
			// Test Expiration unix timestamp path.
			exp := getNow().Add(3600 * time.Second).Unix()
			_, _ = fmt.Fprintf(w, `{"access_token":"iam-token-%d","expiration":%d}`, ver, exp)
			return
		}
		// Test ExpiresIn duration path.
		_, _ = fmt.Fprintf(w, `{"access_token":"iam-token-%d","expires_in":300}`, ver)
	}))
	defer iamSrv.Close()

	ep, err := NewEndpointWithConfig(Config{
		IAMURL:    iamSrv.URL,
		APIKey:    "ibm-super-secret-key",
		ProjectID: "proj-1",
	})
	require.NoError(t, err)
	ep.now = getNow

	// Concurrent initial requests should share the cached token safely under -race.
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, tokErr := ep.getAccessToken(context.Background())
			require.NoError(t, tokErr)
			tokens[idx] = tok
		}(i)
	}
	wg.Wait()
	assert.Equal(t, int32(1), iamCalls.Load())
	for _, tok := range tokens {
		assert.Equal(t, "iam-token-1", tok)
	}

	// Still outside 60s refresh window -> cached.
	advance(3500 * time.Second)
	tok, err := ep.getAccessToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "iam-token-1", tok)
	assert.Equal(t, int32(1), iamCalls.Load())

	// Inside 60s safety margin (40s remaining) -> refreshes automatically.
	advance(60 * time.Second)
	tok, err = ep.getAccessToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "iam-token-2", tok)
	assert.Equal(t, int32(2), iamCalls.Load())
}

func TestIAMTokenErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"http 401", http.StatusUnauthorized, `{"errorMessage":"API key could not be found"}`},
		{"bad json", http.StatusOK, `{not-json`},
		{"missing access_token", http.StatusOK, `{"expires_in":3600}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer iamSrv.Close()

			ep, err := NewEndpointWithConfig(Config{
				IAMURL:    iamSrv.URL,
				APIKey:    "never-leak-this-secret",
				ProjectID: "proj-1",
			})
			require.NoError(t, err)

			_, err = ep.getAccessToken(context.Background())
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "never-leak-this-secret")
		})
	}

	t.Run("zero expiry returns token without caching forever", func(t *testing.T) {
		var calls atomic.Int32
		iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"ephemeral-%d"}`, n)
		}))
		defer iamSrv.Close()

		ep, err := NewEndpointWithConfig(Config{
			IAMURL:    iamSrv.URL,
			APIKey:    "ibm-key",
			ProjectID: "proj-1",
		})
		require.NoError(t, err)

		tok1, err := ep.getAccessToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "ephemeral-1", tok1)

		tok2, err := ep.getAccessToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "ephemeral-2", tok2)
	})

	t.Run("cancelled context during IAM exchange", func(t *testing.T) {
		iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer iamSrv.Close()

		ep, err := NewEndpointWithConfig(Config{
			IAMURL:    iamSrv.URL,
			APIKey:    "ibm-key",
			ProjectID: "proj-1",
		})
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.getAccessToken(ctx)
		require.Error(t, err)
	})
}

func newMockIAMServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, token)
	}))
}

func TestGenerateChatCompletion(t *testing.T) {
	iamSrv := newMockIAMServer(t, "bearer-wx-token")
	defer iamSrv.Close()

	var (
		gotPath    string
		gotVersion string
		gotAuth    string
		gotPayload chatRequest
		respBody   string
		respStatus = http.StatusOK
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotVersion = r.URL.Query().Get("version")
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotPayload = chatRequest{}
		_ = json.Unmarshal(raw, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(respStatus)
		_, _ = w.Write([]byte(respBody))
	}))
	defer apiSrv.Close()

	ep, err := NewEndpointWithConfig(Config{
		Region:     "us-south",
		BaseURL:    apiSrv.URL,
		IAMURL:     iamSrv.URL,
		APIKey:     "ibm-key",
		ProjectID:  "proj-chat-123",
		APIVersion: "2024-05-31",
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("sends project_id, model_id, tools, and params and decodes model_id", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `{
			"id": "chatcmpl-wx-1",
			"model_id": "ibm/granite-3-8b-instruct",
			"created": 1700000000,
			"choices": [{"index":0,"message":{"role":"assistant","content":"Hello from watsonx"},"finish_reason":"stop"}],
			"usage": {"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
		}`

		choiceAuto := openai.ToolChoiceAuto
		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model: "ibm/granite-3-8b-instruct",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: strPtr("Hello")}},
			},
			Tools: []openai.Tool{
				{
					Type:     "function",
					Function: openai.FunctionTool{Name: "get_weather", Description: strPtr("Get weather")},
				},
			},
			ToolChoice:          &openai.ToolChoice{Value: &choiceAuto},
			Temperature:         f32Ptr(0.2),
			MaxTokens:           i32Ptr(100),
			MaxCompletionTokens: i32Ptr(256),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "/ml/v1/text/chat", gotPath)
		assert.Equal(t, "2024-05-31", gotVersion)
		assert.Equal(t, "Bearer bearer-wx-token", gotAuth)
		assert.Equal(t, "proj-chat-123", gotPayload.ProjectID)
		assert.Equal(t, "ibm/granite-3-8b-instruct", gotPayload.ModelID)
		require.NotNil(t, gotPayload.MaxTokens)
		assert.Equal(t, int32(256), *gotPayload.MaxTokens)
		assert.Equal(t, []string{"END"}, gotPayload.Stop)
		assert.Len(t, gotPayload.Tools, 1)

		assert.Equal(t, "chat.completion", resp.Object)
		assert.Equal(t, "ibm/granite-3-8b-instruct", resp.Model)
		require.Len(t, resp.Choices, 1)
		require.NotNil(t, resp.Choices[0].Message.Content)
		require.NotNil(t, resp.Choices[0].Message.Content.String)
		assert.Equal(t, "Hello from watsonx", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, int32(15), resp.Usage.TotalTokens)
	})

	t.Run("falls back to request model when response omits model and model_id", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `{"id":"chatcmpl-wx-2","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "meta-llama/llama-3-3-70b-instruct",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("hi")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "meta-llama/llama-3-3-70b-instruct", resp.Model)
	})

	t.Run("fails closed on validation, upstream status, bad JSON, and network error", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "  "})
		require.Error(t, err)

		respStatus = http.StatusBadRequest
		respBody = `{"errors":[{"code":"invalid_request","message":"bad prompt"}]}`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "ibm/granite"})
		require.Error(t, err)

		respStatus = http.StatusOK
		respBody = `{bad-json`
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{Model: "ibm/granite"})
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{Model: "ibm/granite"})
		require.Error(t, err)
	})
}

func TestGenerateChatCompletionStream(t *testing.T) {
	iamSrv := newMockIAMServer(t, "stream-wx-token")
	defer iamSrv.Close()

	var (
		gotPath    string
		gotVersion string
		gotAuth    string
		gotAccept  string
		mode       string
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotVersion = r.URL.Query().Get("version")
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")

		switch mode {
		case "error":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"expired token"}`))
		case "truncated":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"ibm/granite\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello \"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"ibm/granite\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"watsonx\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer apiSrv.Close()

	ep, err := NewEndpointWithConfig(Config{
		BaseURL:   apiSrv.URL,
		IAMURL:    iamSrv.URL,
		APIKey:    "ibm-key",
		ProjectID: "proj-stream",
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	t.Run("streams SSE chunks cleanly", func(t *testing.T) {
		mode = "ok"
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "ibm/granite",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: strPtr("hi")}}},
		})

		var content string
		for chunk := range respCh {
			if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
				content += *chunk.Choices[0].Delta.Content
			}
		}
		streamErr := <-errCh
		require.NoError(t, streamErr)
		assert.Equal(t, "Hello watsonx", content)
		assert.Equal(t, "/ml/v1/text/chat_stream", gotPath)
		assert.Equal(t, defaultAPIVersion, gotVersion)
		assert.Equal(t, "Bearer stream-wx-token", gotAuth)
		assert.Equal(t, "text/event-stream", gotAccept)
	})

	t.Run("fails closed on validation, HTTP status, truncated stream, and IAM error", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		_, ok := <-respCh
		assert.False(t, ok)
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: ""})
		_, ok = <-respCh
		assert.False(t, ok)
		require.Error(t, <-errCh)

		mode = "error"
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "ibm/granite"})
		for range respCh {
		}
		require.Error(t, <-errCh)

		mode = "truncated"
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "ibm/granite"})
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.ErrorIs(t, err, provider.ErrStreamTruncated)

		badIAM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer badIAM.Close()

		epBadIAM, err := NewEndpointWithConfig(Config{
			BaseURL:   apiSrv.URL,
			IAMURL:    badIAM.URL,
			APIKey:    "ibm-key",
			ProjectID: "proj-stream",
		})
		require.NoError(t, err)
		respCh, errCh = epBadIAM.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{Model: "ibm/granite"})
		for range respCh {
		}
		require.Error(t, <-errCh)
	})
}

func TestGenerateEmbedding(t *testing.T) {
	iamSrv := newMockIAMServer(t, "embed-wx-token")
	defer iamSrv.Close()

	var (
		gotPath    string
		gotVersion string
		gotAuth    string
		gotPayload embeddingRequest
		respBody   string
		respStatus = http.StatusOK
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotVersion = r.URL.Query().Get("version")
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotPayload = embeddingRequest{}
		_ = json.Unmarshal(raw, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(respStatus)
		_, _ = w.Write([]byte(respBody))
	}))
	defer apiSrv.Close()

	ep, err := NewEndpointWithConfig(Config{
		BaseURL:   apiSrv.URL,
		IAMURL:    iamSrv.URL,
		APIKey:    "ibm-key",
		ProjectID: "proj-embed",
	})
	require.NoError(t, err)

	t.Run("converts watsonx embeddings into OpenAI EmbeddingResponse", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `{
			"model_id": "ibm/slate-125m-english-rtrvr",
			"results": [
				{"embedding": [0.1, 0.2, 0.3]},
				{"embedding": [0.4, 0.5, 0.6]}
			],
			"input_token_count": 9
		}`

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "ibm/slate-125m-english-rtrvr",
			Input:          []string{"first", "second"},
			EncodingFormat: strPtr("base64"),
		})
		require.NoError(t, err)
		assert.Equal(t, "/ml/v1/text/embeddings", gotPath)
		assert.Equal(t, defaultAPIVersion, gotVersion)
		assert.Equal(t, "Bearer embed-wx-token", gotAuth)
		assert.Equal(t, "proj-embed", gotPayload.ProjectID)
		assert.Equal(t, "ibm/slate-125m-english-rtrvr", gotPayload.ModelID)
		assert.Equal(t, []string{"first", "second"}, gotPayload.Inputs)

		assert.Equal(t, "list", resp.Object)
		assert.Equal(t, "ibm/slate-125m-english-rtrvr", resp.Model)
		assert.Equal(t, int32(9), resp.Usage.PromptTokens)
		assert.Equal(t, int32(9), resp.Usage.TotalTokens)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, int32(0), resp.Data[0].Index)
		assert.Equal(t, int32(1), resp.Data[1].Index)
		assert.Equal(t, []float32{0.1, 0.2, 0.3}, resp.Data[0].Embedding)
		assert.Equal(t, "base64", resp.Data[0].EncodingFormat)
		assert.NotEmpty(t, resp.Data[0].RawBase64)
	})

	t.Run("falls back to request model and rejects invalid inputs and upstream errors", func(t *testing.T) {
		respStatus = http.StatusOK
		respBody = `{"results":[{"embedding":[1.0]}],"input_token_count":2}`
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "ibm/slate",
			Input: []string{"one"},
		})
		require.NoError(t, err)
		assert.Equal(t, "ibm/slate", resp.Model)

		_, err = ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Input: []string{"x"}})
		require.Error(t, err)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "ibm/slate"})
		require.Error(t, err)

		respStatus = http.StatusInternalServerError
		respBody = `{"message":"embed error"}`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "ibm/slate", Input: []string{"x"}})
		require.Error(t, err)

		respStatus = http.StatusOK
		respBody = `{bad`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "ibm/slate", Input: []string{"x"}})
		require.Error(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "ibm/slate", Input: []string{"x"}})
		require.Error(t, err)
	})
}

func TestPing(t *testing.T) {
	iamSrv := newMockIAMServer(t, "ping-wx-token")
	defer iamSrv.Close()

	statusCode := http.StatusOK
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/ml/v1/foundation_model_specs", r.URL.Path)
		assert.Equal(t, defaultAPIVersion, r.URL.Query().Get("version"))
		assert.Equal(t, "1", r.URL.Query().Get("limit"))
		assert.Equal(t, "Bearer ping-wx-token", r.Header.Get("Authorization"))
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(`{"resources":[]}`))
	}))
	defer apiSrv.Close()

	ep, err := NewEndpointWithConfig(Config{
		BaseURL:   apiSrv.URL,
		IAMURL:    iamSrv.URL,
		APIKey:    "ibm-key",
		ProjectID: "proj-ping",
	})
	require.NoError(t, err)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	statusCode = http.StatusServiceUnavailable
	_, err = ep.Ping(context.Background())
	require.Error(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ep.Ping(ctx)
	require.Error(t, err)

	badIAM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer badIAM.Close()

	epBadIAM, err := NewEndpointWithConfig(Config{
		BaseURL:   apiSrv.URL,
		IAMURL:    badIAM.URL,
		APIKey:    "ibm-key",
		ProjectID: "proj-ping",
	})
	require.NoError(t, err)
	_, err = epBadIAM.Ping(context.Background())
	require.Error(t, err)
}

func TestUnsupportedMethods(t *testing.T) {
	ep, err := NewEndpoint("us-south", "", "ibm-key", "proj-1")
	require.NoError(t, err)
	ctx := context.Background()

	_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{})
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
