package vclaude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/utils"
)

type mockVClaudeClient struct {
	newFunc    func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error)
	streamFunc func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion]
}

func (m *mockVClaudeClient) New(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
	return m.newFunc(ctx, params, opts...)
}

func (m *mockVClaudeClient) NewStreaming(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
	return m.streamFunc(ctx, params, opts...)
}

func newTestEndpoint(region string, client claude.MessageClient) *Endpoint {
	return &Endpoint{
		inner: claude.NewVertexEndpointWithClient(region, client, client, nil, nil),
	}
}

func TestVClaudeNewEndpointValidationAndLifecycle(t *testing.T) {
	_, err := NewEndpoint("", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewEndpoint("   ", "us-east5")
	require.ErrorContains(t, err, "project ID")
	_, err = NewEndpoint("my-project", "")
	require.ErrorContains(t, err, "region")
	_, err = NewEndpoint("my-project", "   ")
	require.ErrorContains(t, err, "region")

	// Verify deprecated shim implements provider.AiEndpoint and does NOT claim direct-Anthropic-only interfaces.
	var epIface provider.AiEndpoint = newTestEndpoint("us-east5", &mockVClaudeClient{})
	_, isTokenCounter := epIface.(provider.AnthropicTokenCounter)
	assert.False(t, isTokenCounter)
	_, isBatch := epIface.(provider.AnthropicBatchEndpoint)
	assert.False(t, isBatch)

	ep := newTestEndpoint("us-east5", &mockVClaudeClient{
		newFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
			return nil, errors.New("ping fail")
		},
	})
	assert.Equal(t, "vclaude", ep.Provider())
	assert.Equal(t, "us-east5", ep.Region())
	assert.NoError(t, ep.Shutdown())

	ctx := context.Background()
	_, err = ep.Ping(ctx)
	require.ErrorContains(t, err, "ping fail")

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

	// Nil and zero-value safety.
	var nilEp *Endpoint
	assert.NotPanics(t, func() { nilEp.SetImageDownloader(&image.Downloader{}) })
	assert.NoError(t, nilEp.Shutdown())
	zeroEp := &Endpoint{}
	zeroEp.SetImageDownloader(&image.Downloader{})
	assert.Equal(t, "vclaude", zeroEp.Provider())
	assert.Equal(t, "", zeroEp.Region())
	assert.NoError(t, zeroEp.Shutdown())
}

func TestVClaudeChatStreamPingAndWireDelegation(t *testing.T) {
	ctx := context.Background()

	// Wire round-trip verifies Vertex beta filtering and @date model normalization through the shim.
	var gotBeta string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta = r.Header.Get("anthropic-beta")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "vmsg_wire_shim",
			"type": "message",
			"role": "assistant",
			"model": "claude-sonnet-5-5@20261015",
			"stop_reason": "end_turn",
			"content": [{"type": "text", "text": "vertex shim ok"}],
			"usage": {"input_tokens": 9, "output_tokens": 3}
		}`))
	}))
	defer srv.Close()

	sdkClient := anthropic.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
		option.WithHTTPClient(srv.Client()),
	)
	wireEp := &Endpoint{
		inner: claude.NewVertexEndpointWithClient("us-east5", &sdkClient.Messages, &sdkClient.Messages, nil, nil),
	}
	resp, err := wireEp.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:         "claude-sonnet-5.5-20261015",
		AnthropicBeta: "interleaved-thinking-2025-05-14,files-api-2025-04-14",
		Messages:      []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "vmsg_wire_shim", resp.Id)
	assert.Equal(t, "vertex shim ok", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, "interleaved-thinking-2025-05-14", gotBeta)
	assert.Equal(t, "claude-sonnet-5-5@20261015", gotBody["model"])

	// Streaming + Ping via mock client.
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"vmsg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-5","usage":{"input_tokens":30,"output_tokens":0,"cache_read_input_tokens":20}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"output_tokens":10}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"

	var pingedModel anthropic.Model
	mockEp := newTestEndpoint("us-east5", &mockVClaudeClient{
		newFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error) {
			pingedModel = params.Model
			var blk anthropic.ContentBlockUnion
			utils.Must0(json.Unmarshal([]byte(`{"type":"text","text":"pong"}`), &blk))
			return &anthropic.Message{ID: "p1", Content: []anthropic.ContentBlockUnion{blk}, Role: "assistant"}, nil
		},
		streamFunc: func(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion] {
			httpResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(ssePayload)),
			}
			return ssestream.NewStream[anthropic.MessageStreamEventUnion](ssestream.NewDecoder(httpResp), nil)
		},
	})

	effort := "low"
	respCh, errCh := mockEp.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:           "claude-sonnet-5-5",
		ReasoningEffort: &effort,
		Messages:        []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var text, thinking string
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				text += *ch.Delta.Content
			}
			if ch.Delta.ReasoningContent != nil {
				thinking += *ch.Delta.ReasoningContent
			}
		}
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, "plan", thinking)
	assert.Equal(t, "done", text)

	_, err = mockEp.Ping(ctx)
	require.NoError(t, err)
	assert.Equal(t, anthropic.Model("claude-haiku-5-5"), pingedModel)
}
