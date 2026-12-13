package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils"
)

func TestVertexEndpointValidationAndLifecycle(t *testing.T) {
	_, err := NewVertexEndpoint("", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewVertexEndpoint("   ", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewVertexEndpoint("my-project", "")
	require.ErrorContains(t, err, "region")
	_, err = NewVertexEndpoint("my-project", "   ")
	require.ErrorContains(t, err, "region")

	ep := NewVertexEndpointWithClient("us-east5", &mockAnthropicClient{
		resultFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
			return nil, errors.New("ping fail")
		},
	}, nil, nil, nil)
	assert.Equal(t, "vertex", ep.Provider())
	assert.Equal(t, "us-east5", ep.Region())
	assert.NoError(t, ep.Shutdown())

	ctx := context.Background()
	_, err = ep.Ping(ctx)
	require.ErrorContains(t, err, "ping fail")

	// Direct-Anthropic-only token counting & batch endpoints fail cleanly on Vertex mode.
	_, err = ep.CountAnthropicTokens(ctx, []byte(`{"model":"claude-sonnet-5-5","messages":[]}`), "")
	require.ErrorContains(t, err, "not supported")
	_, err = ep.CreateMessageBatch(ctx, []byte(`{"requests":[]}`), "")
	require.ErrorContains(t, err, "not supported")
	_, err = ep.GetMessageBatchResults(ctx, "msgbatch_123", "")
	require.ErrorContains(t, err, "not supported")

	// Standard unsupported AiEndpoint methods report vClaude provider cleanly.
	_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GetFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ListFineTuningJobs(ctx, nil, nil)
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CancelFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")

	// Uninitialized Vertex client returns clean errors instead of panicking.
	uninit := NewVertexEndpointWithClient("us-east5", nil, nil, nil, nil)
	_, err = uninit.Ping(ctx)
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "not initialized")
	respCh, errCh := uninit.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "not initialized")
}

func TestStandardizeVertexModelName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"canonical fable 5.2", "claude-fable-5-2", "claude-fable-5-2"},
		{"canonical opus 5.5", "claude-opus-5-5", "claude-opus-5-5"},
		{"canonical sonnet 5.5", "claude-sonnet-5-5", "claude-sonnet-5-5"},
		{"canonical haiku 5.5", "claude-haiku-5-5", "claude-haiku-5-5"},
		{"canonical opus 4.8", "claude-opus-4-8", "claude-opus-4-8"},
		{"canonical sonnet 4.6", "claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"canonical haiku 4.5", "claude-haiku-4-5", "claude-haiku-4-5"},
		{"dot alias fable", "claude-fable-5.2", "claude-fable-5-2"},
		{"dot alias opus 5.5", "claude-opus-5.5", "claude-opus-5-5"},
		{"dot alias sonnet 5.5", "claude-sonnet-5.5", "claude-sonnet-5-5"},
		{"dot alias haiku 5.5", "claude-haiku-5.5", "claude-haiku-5-5"},
		{"dot alias opus 4.8", "claude-opus-4.8", "claude-opus-4-8"},
		{"dot alias sonnet 4.6", "claude-sonnet-4.6", "claude-sonnet-4-6"},
		{"dot alias haiku 4.5", "claude-haiku-4.5", "claude-haiku-4-5"},
		{"reversed alias sonnet 5.5", "claude-5-5-sonnet", "claude-sonnet-5-5"},
		{"reversed alias opus 4.8", "claude-4.8-opus", "claude-opus-4-8"},
		{"family default fable", "claude-fable", "claude-fable-5-2"},
		{"family default opus", "claude-opus", "claude-opus-5-5"},
		{"family default sonnet", "claude-sonnet", "claude-sonnet-5-5"},
		{"family default haiku", "claude-haiku", "claude-haiku-5-5"},
		{"latest alias sonnet", "claude-sonnet-latest", "claude-sonnet-5-5"},
		{"latest versioned alias sonnet 4.6", "claude-sonnet-4-6-latest", "claude-sonnet-4-6"},
		{"preserves vertex at-date suffix", "claude-sonnet-5-5@20261015", "claude-sonnet-5-5@20261015"},
		{"normalizes anthropic hyphen-date to vertex at-date", "claude-sonnet-5-5-20261015", "claude-sonnet-5-5@20261015"},
		{"normalizes dot and hyphen-date", "claude-haiku-4.5-20251001", "claude-haiku-4-5@20251001"},
		{"normalizes future claude hyphen-date", "claude-sonnet-6-0-20270101", "claude-sonnet-6-0@20270101"},
		{"passes through unknown model", "custom-model", "custom-model"},
		{"passes through empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, StandardizeVertexModelName(tt.input))
		})
	}
}

func TestVertexBetaFilteringWireAndValidation(t *testing.T) {
	filtered := FilterVertexSafeBetas("prompt-caching-2024-07-31, files-api-2025-04-14, mcp-client-2025-04-04, extended-cache-ttl-2025-04-11, message-batches-2024-09-24, skills-2025-10-02, user-profiles-2025-05-01")
	assert.Equal(t, "prompt-caching-2024-07-31,extended-cache-ttl-2025-04-11", filtered)
	assert.Equal(t, "", FilterVertexSafeBetas("files-api-2025-04-14"))

	ctx := context.Background()
	epMock := NewVertexEndpointWithClient("us-east5", &mockAnthropicClient{}, nil, nil, nil)

	// Vertex-mode validation errors
	_, err := epMock.toClaudeParams(ctx, &openai.ChatCompletionRequest{Model: "claude-sonnet-5-5"})
	require.ErrorContains(t, err, "at least one message is required")

	_, err = epMock.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("only sys")}}},
	})
	require.ErrorContains(t, err, "at least one non-system message is required")

	_, err = epMock.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model:          "claude-sonnet-5-5",
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		ResponseFormat: &openai.ResponseFormat{Type: "json_object"},
	})
	require.ErrorContains(t, err, "response_format is not supported")

	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(samplePNGBytes)
	_, err = epMock.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}}}}},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
		},
	})
	require.ErrorContains(t, err, "system message must contain only text blocks")

	_, err = epMock.toClaudeMessageBlocks(ctx, openai.Message{
		Role:      "assistant",
		ToolCalls: []openai.ToolCall{{Id: "1", Type: "bad"}},
	}, nil)
	require.ErrorContains(t, err, "unsupported tool call type")

	// Wire test: Vertex beta filtering, mcp_servers omission, @date model, error wrapping, and streaming.
	var (
		gotBeta    string
		gotVersion string
		gotBody    map[string]any
		errStatus  int
		errBody    string
		retryHdr   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta = r.Header.Get("anthropic-beta")
		gotVersion = r.Header.Get("anthropic-version")
		rawReq, _ := io.ReadAll(r.Body)
		gotBody = nil
		_ = json.Unmarshal(rawReq, &gotBody)

		if errStatus != 0 {
			if retryHdr != "" {
				w.Header().Set("Retry-After", retryHdr)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(errStatus)
			_, _ = w.Write([]byte(errBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "vmsg_real_42",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5@20261015",
			"stop_reason": "model_context_window_exceeded",
			"stop_sequence": "STOP_SEQ",
			"content": [
				{"type": "thinking", "thinking": "plan", "signature": "vsig_1"},
				{"type": "redacted_thinking", "data": "vred_1"},
				{"type": "text", "text": "result"}
			],
			"usage": {
				"input_tokens": 50,
				"output_tokens": 20,
				"cache_read_input_tokens": 10,
				"cache_creation_input_tokens": 90,
				"cache_creation": {
					"ephemeral_5m_input_tokens": 30,
					"ephemeral_1h_input_tokens": 60
				}
			}
		}`))
	}))
	defer srv.Close()

	httpClient := provider.NewHTTPClient()
	streamHTTP := provider.NewStreamHTTPClient()
	sdkClient := anthropic.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(0),
	)
	ep := NewVertexEndpointWithClient("us-east5", &sdkClient.Messages, &sdkClient.Messages, httpClient, streamHTTP)
	defer func() { _ = ep.Shutdown() }()

	resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:            "claude-sonnet-5.5-20261015",
		AnthropicBeta:    "interleaved-thinking-2025-05-14,files-api-2025-04-14,mcp-client-2025-04-04",
		AnthropicVersion: "vertex-2023-10-16",
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Container:         json.RawMessage(`"c1"`),
			ContextManagement: json.RawMessage(`{"edits":[]}`),
			MCPServers:        json.RawMessage(`[{"type":"url","url":"https://mcp.example.com","name":"m"}]`),
			RawExtra:          map[string]json.RawMessage{"extra_k": json.RawMessage(`1`)},
		},
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "interleaved-thinking-2025-05-14", gotBeta)
	assert.Equal(t, "vertex-2023-10-16", gotVersion)
	assert.Equal(t, "claude-sonnet-5-5@20261015", gotBody["model"])
	assert.NotContains(t, gotBody, "mcp_servers", "Vertex AI must not forward Anthropic-only mcp_servers")
	assert.Equal(t, "vmsg_real_42", resp.Id)
	assert.Equal(t, "length", resp.Choices[0].FinishReason)
	assert.Equal(t, "model_context_window_exceeded", resp.Choices[0].RawStopReason)
	require.NotNil(t, resp.Choices[0].StopSequence)
	assert.Equal(t, "STOP_SEQ", *resp.Choices[0].StopSequence)

	// 429 with Retry-After wrapped as *provider.HTTPStatusError.
	errStatus = http.StatusTooManyRequests
	retryHdr = "30"
	errBody = `{"type":"error","error":{"type":"rate_limit_error","message":"vertex quota"}}`
	_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.True(t, statusErr.IsRateLimit())
	assert.Equal(t, 30*time.Second, statusErr.RetryAfter)

	// 400 client error on Ping wrapped as *provider.HTTPStatusError.
	errStatus = http.StatusBadRequest
	retryHdr = ""
	errBody = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid"}}`
	_, err = ep.Ping(ctx)
	require.ErrorAs(t, err, &statusErr)
	assert.True(t, statusErr.IsClientError())

	// Streaming nil-stream and premature EOF report vClaude diagnostics.
	epNilStream := NewVertexEndpointWithClient("us-east5", &mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			return nil
		},
	}, nil, nil, nil)
	respCh, errCh := epNilStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "failed to initialize vClaude stream")

	epTrunc := NewVertexEndpointWithClient("us-east5", &mockAnthropicClient{
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			httpResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"v_cut\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")),
			}
			return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
		},
	}, nil, nil, nil)
	respCh, errCh = epTrunc.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-opus-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorIs(t, <-errCh, provider.ErrStreamTruncated)

	// Image downloader budget guard works on Vertex endpoint too.
	dl := image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 1,
		MaxTotalBytes:       int64(len(samplePNGBytes)),
	})
	epMock.SetImageDownloader(dl)
	_, err = epMock.toClaudeParams(ctx, &openai.ChatCompletionRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{{
			Role: "user",
			Content: &openai.MessageContent{Parts: []openai.Part{
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: dataURI}},
			}},
		}},
	})
	require.ErrorIs(t, err, image.ErrImageBudgetExceeded)
}

type rewritingRoundTripper struct {
	target    *url.URL
	transport http.RoundTripper
	mu        sync.Mutex
	seenURLs  []string
	seenAuth  []string
}

func (rt *rewritingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.seenURLs = append(rt.seenURLs, req.URL.String())
	rt.seenAuth = append(rt.seenAuth, req.Header.Get("Authorization"))
	rt.mu.Unlock()

	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.Host = rt.target.Host
	return rt.transport.RoundTrip(cloned)
}

func TestVertexClaudeMaxRetriesZeroOn429(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer srv.Close()

	targetURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	testAuthToken := "unit-test-bearer-value"
	fakeCreds := &google.Credentials{
		ProjectID:   "test-proj",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: testAuthToken}),
	}

	t.Run("vertex endpoint sync and stream return immediately after 1 attempt on 429", func(t *testing.T) {
		rt := &rewritingRoundTripper{target: targetURL, transport: srv.Client().Transport}
		hc := &http.Client{Transport: rt}

		ep, err := NewVertexEndpointWithCredentials("test-proj", "us-east5", fakeCreds)
		require.NoError(t, err)
		ep.SetHTTPClients(hc, hc)
		defer func() { _ = ep.Shutdown() }()

		// Sync 429 must hit server exactly once and return in <50ms.
		hits.Store(0)
		start := time.Now()
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Equal(t, int32(1), hits.Load(), "SDK must NOT retry 429s internally")
		assert.Less(t, elapsed, 50*time.Millisecond, "429 must fail fast without SDK retry backoff")
		var statusErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
		assert.True(t, statusErr.IsRateLimit())
		assert.Equal(t, 5*time.Second, statusErr.RetryAfter)

		// Stream 429 must also hit server exactly once and return in <50ms.
		hits.Store(0)
		start = time.Now()
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		for range respCh {
		}
		streamErr := <-errCh
		elapsed = time.Since(start)
		require.Error(t, streamErr)
		assert.Equal(t, int32(1), hits.Load(), "streaming SDK must NOT retry 429s internally")
		assert.Less(t, elapsed, 50*time.Millisecond, "streaming 429 must fail fast without SDK retry backoff")
		require.ErrorAs(t, streamErr, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	})

	t.Run("direct NewEndpoint disables SDK retries on 429", func(t *testing.T) {
		rt := &rewritingRoundTripper{target: targetURL, transport: srv.Client().Transport}
		hc := &http.Client{Transport: rt}

		ep, err := NewEndpoint("sk-ant-test")
		require.NoError(t, err)
		ep.SetHTTPClients(hc, hc)
		defer func() { _ = ep.Shutdown() }()

		hits.Store(0)
		start := time.Now()
		_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Equal(t, int32(1), hits.Load(), "direct Claude client must NOT retry 429s internally")
		assert.Less(t, elapsed, 50*time.Millisecond)
	})
}

func TestVertexClaudeGlobalAndRegionalURLConstruction(t *testing.T) {
	var (
		mu         sync.Mutex
		lastBody   map[string]any
		streamMode atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		lastBody = decoded
		mu.Unlock()

		if streamMode.Load() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_global_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello global\"}}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_sync_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer srv.Close()

	targetURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	globalTestBearer := "unit-test-global-bearer"
	fakeCreds := &google.Credentials{
		ProjectID:   "my-gcp-project",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: globalTestBearer}),
	}

	cases := []struct {
		name          string
		region        string
		wantRegion    string
		wantSyncURL   string
		wantStreamURL string
	}{
		{
			name:          "global region uses global aiplatform host",
			region:        "global",
			wantRegion:    "global",
			wantSyncURL:   "https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global/publishers/anthropic/models/claude-sonnet-5-5:rawPredict",
			wantStreamURL: "https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		},
		{
			name:          "uppercase GLOBAL with whitespace normalizes cleanly",
			region:        " GLOBAL ",
			wantRegion:    "global",
			wantSyncURL:   "https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global/publishers/anthropic/models/claude-sonnet-5-5:rawPredict",
			wantStreamURL: "https://aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		},
		{
			name:          "regional us-east5 uses regional aiplatform host",
			region:        "us-east5",
			wantRegion:    "us-east5",
			wantSyncURL:   "https://us-east5-aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/us-east5/publishers/anthropic/models/claude-sonnet-5-5:rawPredict",
			wantStreamURL: "https://us-east5-aiplatform.googleapis.com/v1/projects/my-gcp-project/locations/us-east5/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		},
		{
			name:          "multi-region us uses rep host",
			region:        "us",
			wantRegion:    "us",
			wantSyncURL:   "https://aiplatform.us.rep.googleapis.com/v1/projects/my-gcp-project/locations/us/publishers/anthropic/models/claude-sonnet-5-5:rawPredict",
			wantStreamURL: "https://aiplatform.us.rep.googleapis.com/v1/projects/my-gcp-project/locations/us/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		},
		{
			name:          "multi-region eu uses rep host",
			region:        "eu",
			wantRegion:    "eu",
			wantSyncURL:   "https://aiplatform.eu.rep.googleapis.com/v1/projects/my-gcp-project/locations/eu/publishers/anthropic/models/claude-sonnet-5-5:rawPredict",
			wantStreamURL: "https://aiplatform.eu.rep.googleapis.com/v1/projects/my-gcp-project/locations/eu/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &rewritingRoundTripper{target: targetURL, transport: srv.Client().Transport}
			hc := &http.Client{Transport: rt}

			ep, err := NewVertexEndpointWithCredentials("my-gcp-project", tc.region, fakeCreds)
			require.NoError(t, err)
			assert.Equal(t, tc.wantRegion, ep.Region())
			ep.SetHTTPClients(hc, hc)
			defer func() { _ = ep.Shutdown() }()

			// Sync check
			streamMode.Store(false)
			resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("ping")}}},
			})
			require.NoError(t, err)
			require.Len(t, resp.Choices, 1)
			assert.Equal(t, "ok", *resp.Choices[0].Message.Content.String)

			mu.Lock()
			assert.Equal(t, defaultVertexAnthropicVersion, lastBody["anthropic_version"])
			assert.NotContains(t, lastBody, "model")
			mu.Unlock()

			// Stream check
			streamMode.Store(true)
			respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
				Model:    "claude-sonnet-5-5",
				Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("ping")}}},
			})
			var text strings.Builder
			for chunk := range respCh {
				for _, ch := range chunk.Choices {
					if ch.Delta.Content != nil {
						text.WriteString(*ch.Delta.Content)
					}
				}
			}
			require.NoError(t, <-errCh)
			assert.Equal(t, "hello global", text.String())

			rt.mu.Lock()
			require.Len(t, rt.seenURLs, 2)
			assert.Equal(t, tc.wantSyncURL, rt.seenURLs[0])
			assert.Equal(t, tc.wantStreamURL, rt.seenURLs[1])
			assert.NotContains(t, rt.seenURLs[0], "global-aiplatform.googleapis.com")
			assert.NotContains(t, rt.seenURLs[1], "global-aiplatform.googleapis.com")
			assert.Equal(t, "Bearer "+globalTestBearer, rt.seenAuth[0])
			assert.Equal(t, "Bearer "+globalTestBearer, rt.seenAuth[1])
			rt.mu.Unlock()
		})
	}
}
