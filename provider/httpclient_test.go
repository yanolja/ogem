package provider

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestNewHTTPClients(t *testing.T) {
	c := NewHTTPClient()
	assert.Zero(t, c.Timeout, "HTTP client must not use a flat total timeout")
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, 256, tr.MaxIdleConns)
	assert.Equal(t, 64, tr.MaxIdleConnsPerHost)
	assert.Equal(t, 90*time.Second, tr.IdleConnTimeout)
	assert.Equal(t, 10*time.Second, tr.TLSHandshakeTimeout)
	assert.Equal(t, 60*time.Second, tr.ResponseHeaderTimeout)
	assert.True(t, tr.ForceAttemptHTTP2)

	sc := NewStreamHTTPClient()
	assert.Zero(t, sc.Timeout, "stream HTTP client must not use a flat total timeout")
	str, ok := sc.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, 120*time.Second, str.ResponseHeaderTimeout)
}

func TestReadBoundedBody(t *testing.T) {
	data, err := ReadBoundedBody(strings.NewReader("hello"), 10)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(data))

	_, err = ReadBoundedBody(strings.NewReader("01234567890"), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded limit")
}

func TestCheckHTTPStatus(t *testing.T) {
	okResp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}
	assert.NoError(t, CheckHTTPStatus(okResp))

	rateResp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit reached"}}`)),
	}
	err := CheckHTTPStatus(rateResp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quota")
	assert.Contains(t, err.Error(), "rate limit reached")

	unauthResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid api key"}}`)),
	}
	err = CheckHTTPStatus(unauthResp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Contains(t, err.Error(), "invalid api key")
}

func TestStreamOpenAICompatibleSSE(t *testing.T) {
	t.Run("large chunk and malformed line and DONE", func(t *testing.T) {
		largeContent := strings.Repeat("a", 128*1024) // > default 64KiB bufio.Scanner limit
		sse := strings.Join([]string{
			": keep-alive comment",
			"",
			"data: {not valid json}",
			`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","content":"` + largeContent + `"}}]}`,
			"data: [DONE]",
			`data: {"id":"should-not-be-read"}`,
		}, "\n") + "\n"

		respCh := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Empty(t, errCh)
		var chunks []*openai.ChatCompletionStreamResponse
		for c := range respCh {
			chunks = append(chunks, c)
		}
		require.Len(t, chunks, 1)
		assert.Equal(t, "cmpl-1", chunks[0].Id)
		require.NotNil(t, chunks[0].Choices[0].Delta.Content)
		assert.Len(t, *chunks[0].Choices[0].Delta.Content, 128*1024)
	})

	t.Run("inline error event", func(t *testing.T) {
		sse := "data: {\"error\":{\"message\":\"upstream overloaded\"}}\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upstream overloaded")
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		sse := `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(ctx, io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)
		assert.Empty(t, errCh)
	})
}

func TestWriteAudioFormFile(t *testing.T) {
	t.Run("rejects empty audio data", func(t *testing.T) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		err := WriteAudioFormFile(w, "file", "test.wav", "", "audio/wav", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audio data is required")
	})

	t.Run("writes real binary bytes", func(t *testing.T) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		payload := []byte{0x52, 0x49, 0x46, 0x46, 0x00, 0x01, 0x02}
		err := WriteAudioFormFile(w, "file", "clip.wav", "", "audio/wav", payload)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		assert.True(t, bytes.Contains(buf.Bytes(), payload))
		assert.Contains(t, buf.String(), `filename="clip.wav"`)
		assert.Contains(t, buf.String(), `Content-Type: audio/wav`)
	})
}
