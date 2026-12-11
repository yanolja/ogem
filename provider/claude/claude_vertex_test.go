package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
