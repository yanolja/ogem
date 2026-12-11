package protocol

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func strPtr(s string) *string { return &s }

func TestBootstrapStreamReplaysBufferedPreambleAndLiveTail(t *testing.T) {
	rawSSE := strings.Join([]string{
		": keepalive\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"}}]}\n\n",
		"data: [DONE]\n\n",
	}, "")

	bs, err := BootstrapStream(context.Background(), strings.NewReader(rawSSE), BootstrapBufferConfig{})
	require.NoError(t, err)
	assert.False(t, bs.CommittedByLimit())
	assert.Equal(t, 3, bs.BufferedFrames())
	assert.Greater(t, bs.BufferedBytes(), 0)

	replayed, err := io.ReadAll(bs)
	require.NoError(t, err)
	assert.Equal(t, rawSSE, string(replayed), "BootstrappedStream must replay byte-for-byte identical SSE")
	require.NoError(t, bs.Close())
}

func TestBootstrapStreamDetectsRetryableInStreamOverloadErrors(t *testing.T) {
	cases := []struct {
		name       string
		sse        string
		extraPats  []string
		expectCode string
		expectType string
	}{
		{
			name: "Anthropic overloaded_error after message_start",
			sse: "event: message_start\n" +
				"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\"}}\n\n" +
				"event: ping\n" +
				"data: {\"type\":\"ping\"}\n\n" +
				"event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			expectType: "overloaded_error",
		},
		{
			name: "OpenAI Responses response.failed server_is_overloaded",
			sse: "event: response.created\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.failed\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"The server is overloaded\"}}}\n\n",
			expectCode: "server_is_overloaded",
		},
		{
			name:       "OpenAI insufficient_quota error frame",
			sse:        "data: {\"error\":{\"type\":\"insufficient_quota\",\"code\":\"insufficient_quota\",\"message\":\"You exceeded your current quota\"}}\n\n",
			expectCode: "insufficient_quota",
			expectType: "insufficient_quota",
		},
		{
			name:       "Gemini RESOURCE_EXHAUSTED 429 frame",
			sse:        "data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"Quota exceeded\"}}\n\n",
			expectCode: "429",
		},
		{
			name:       "rate_limit_exceeded and capacity_exceeded",
			sse:        "event: error\ndata: {\"type\":\"error\",\"code\":\"capacity_exceeded\",\"message\":\"cluster busy\"}\n\n",
			expectCode: "capacity_exceeded",
		},
		{
			name:       "custom overload pattern",
			sse:        "event: error\ndata: {\"type\":\"error\",\"code\":\"gpu_pool_saturated\",\"message\":\"retry later\"}\n\n",
			extraPats:  []string{"gpu_pool_saturated"},
			expectCode: "gpu_pool_saturated",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bs, err := BootstrapStream(context.Background(), strings.NewReader(tc.sse), BootstrapBufferConfig{
				OverloadPatterns: tc.extraPats,
			})
			assert.Nil(t, bs)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrBootstrapRetryable)

			var retryErr *BootstrapRetryableError
			require.ErrorAs(t, err, &retryErr)
			if tc.expectCode != "" {
				assert.Equal(t, tc.expectCode, retryErr.Code)
			}
			if tc.expectType != "" {
				assert.Equal(t, tc.expectType, retryErr.Type)
			}
		})
	}
}

func TestBootstrapStreamNonRetryableErrorCommitsCleanly(t *testing.T) {
	sse := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"context_length_exceeded\",\"message\":\"Prompt too long\"}}\n\n"
	bs, err := BootstrapStream(context.Background(), strings.NewReader(sse), BootstrapBufferConfig{})
	require.NoError(t, err)
	out, err := io.ReadAll(bs)
	require.NoError(t, err)
	assert.Equal(t, sse, string(out))
}

func TestBootstrapStreamCommitsAtMaxFramesAndMaxBytes(t *testing.T) {
	// MaxFrames limit
	comments := strings.Repeat(": keepalive\n\n", 10) + "data: [DONE]\n\n"
	bs, err := BootstrapStream(context.Background(), strings.NewReader(comments), BootstrapBufferConfig{
		MaxFrames: 3,
	})
	require.NoError(t, err)
	assert.True(t, bs.CommittedByLimit())
	assert.Equal(t, 3, bs.BufferedFrames())
	all, err := io.ReadAll(bs)
	require.NoError(t, err)
	assert.Equal(t, comments, string(all))

	// MaxBytes limit on a long line without newlines (prevents unbounded OOM)
	giant := ":" + strings.Repeat("x", 2000) + "\n\ndata: [DONE]\n\n"
	bs2, err := BootstrapStream(context.Background(), strings.NewReader(giant), BootstrapBufferConfig{
		MaxBytes: 512,
	})
	require.NoError(t, err)
	assert.True(t, bs2.CommittedByLimit())
	all2, err := io.ReadAll(bs2)
	require.NoError(t, err)
	assert.Equal(t, giant, string(all2))
}

func TestBootstrapStreamEmptyReturnsErrBootstrapEmpty(t *testing.T) {
	// Zero bytes
	_, err := BootstrapStream(context.Background(), strings.NewReader(""), BootstrapBufferConfig{})
	assert.ErrorIs(t, err, ErrBootstrapEmpty)

	// Comments + metadata only then EOF
	onlyPreamble := ": ping\n\nevent: message_start\ndata: {\"type\":\"message_start\"}\n\n"
	_, err = BootstrapStream(context.Background(), strings.NewReader(onlyPreamble), BootstrapBufferConfig{})
	assert.ErrorIs(t, err, ErrBootstrapEmpty)
}

func TestBootstrapStreamAnthropicToolAndGeminiContentCommit(t *testing.T) {
	anthropicTool := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"search\"}}\n\n"
	bs, err := BootstrapStream(context.Background(), strings.NewReader(anthropicTool), BootstrapBufferConfig{})
	require.NoError(t, err)
	assert.False(t, bs.CommittedByLimit())
	out, err := io.ReadAll(bs)
	require.NoError(t, err)
	assert.Equal(t, anthropicTool, string(out))

	gemini := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n"
	bs2, err := BootstrapStream(context.Background(), strings.NewReader(gemini), BootstrapBufferConfig{})
	require.NoError(t, err)
	assert.False(t, bs2.CommittedByLimit())
	out2, err := io.ReadAll(bs2)
	require.NoError(t, err)
	assert.Equal(t, gemini, string(out2))
}

func TestBootstrapChatStreamChannelsAndFailover(t *testing.T) {
	t.Run("buffers preamble and replays seamlessly", func(t *testing.T) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)

		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Role: strPtr("assistant")}}},
		}
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr("hello")}}},
		}
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr(" world")}}},
		}
		close(ch)
		close(errCh)

		bs, err := BootstrapChatStream(context.Background(), ch, errCh, 10)
		require.NoError(t, err)
		assert.False(t, bs.CommittedByLimit)
		assert.Len(t, bs.Buffered, 2)

		replayCh, replayErrCh := bs.Replay(context.Background())
		var texts []string
		for c := range replayCh {
			if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
				texts = append(texts, *c.Choices[0].Delta.Content)
			}
		}
		for e := range replayErrCh {
			require.NoError(t, e)
		}
		assert.Equal(t, []string{"hello", " world"}, texts)
	})

	t.Run("detects retryable overload error before content", func(t *testing.T) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Role: strPtr("assistant")}}},
		}
		close(ch)
		errCh <- errors.New("upstream error: server_is_overloaded")
		close(errCh)

		bs, err := BootstrapChatStream(context.Background(), ch, errCh, 10)
		assert.Nil(t, bs)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrBootstrapRetryable)
	})

	t.Run("passes non-retryable error directly", func(t *testing.T) {
		ch := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		close(ch)
		sentinel := errors.New("invalid_request_error: bad parameter")
		errCh <- sentinel
		close(errCh)

		bs, err := BootstrapChatStream(context.Background(), ch, errCh, 10)
		assert.Nil(t, bs)
		assert.ErrorIs(t, err, sentinel)
		assert.False(t, errors.Is(err, ErrBootstrapRetryable))
	})

	t.Run("empty stream returns ErrBootstrapEmpty", func(t *testing.T) {
		ch := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error)
		close(ch)
		close(errCh)

		_, err := BootstrapChatStream(context.Background(), ch, errCh, 10)
		assert.ErrorIs(t, err, ErrBootstrapEmpty)
	})

	t.Run("context cancel aborts cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ch := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error)

		_, err := BootstrapChatStream(ctx, ch, errCh, 10)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("direct zero-goroutine consumption via Buffered, Chunks, and Errs", func(t *testing.T) {
		ch := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)

		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Role: strPtr("assistant")}}},
		}
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr("first")}}},
		}
		ch <- &openai.ChatCompletionStreamResponse{
			Id:      "c1",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: strPtr(" second")}}},
		}
		close(ch)
		close(errCh)

		bs, err := BootstrapChatStream(context.Background(), ch, errCh, 10)
		require.NoError(t, err)
		require.Len(t, bs.Buffered, 2)

		var texts []string
		for _, c := range bs.Buffered {
			if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
				texts = append(texts, *c.Choices[0].Delta.Content)
			}
		}
		if bs.Chunks != nil {
			for c := range bs.Chunks {
				if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
					texts = append(texts, *c.Choices[0].Delta.Content)
				}
			}
		}
		if bs.Errs != nil {
			for e := range bs.Errs {
				require.NoError(t, e)
			}
		}
		assert.Equal(t, []string{"first", " second"}, texts)

		// Nil BootstrappedChatStream.Replay returns closed channels safely.
		var nilBS *BootstrappedChatStream
		nilChunks, nilErrs := nilBS.Replay(context.Background())
		_, okC := <-nilChunks
		_, okE := <-nilErrs
		assert.False(t, okC)
		assert.False(t, okE)
	})
}
