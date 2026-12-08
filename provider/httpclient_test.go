package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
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
	t.Run("within limit", func(t *testing.T) {
		data, err := ReadBoundedBody(strings.NewReader("hello"), 10)
		require.NoError(t, err)
		assert.Equal(t, "hello", string(data))
	})

	t.Run("exact boundary", func(t *testing.T) {
		data, err := ReadBoundedBody(strings.NewReader("0123456789"), 10)
		require.NoError(t, err)
		assert.Equal(t, "0123456789", string(data))
	})

	t.Run("exceeds limit", func(t *testing.T) {
		_, err := ReadBoundedBody(strings.NewReader("01234567890"), 10)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded limit")
	})

	t.Run("nil reader", func(t *testing.T) {
		_, err := ReadBoundedBody(nil, 10)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "response reader is nil")
	})

	t.Run("non-positive maxBytes uses default", func(t *testing.T) {
		data, err := ReadBoundedBody(strings.NewReader("default-limit"), 0)
		require.NoError(t, err)
		assert.Equal(t, "default-limit", string(data))

		data, err = ReadBoundedBody(strings.NewReader("negative-limit"), -5)
		require.NoError(t, err)
		assert.Equal(t, "negative-limit", string(data))
	})

	t.Run("underlying reader error", func(t *testing.T) {
		_, err := ReadBoundedBody(iotest.ErrReader(errors.New("disk read failed")), 1024)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "disk read failed")
	})
}

type trackingReadCloser struct {
	r      io.Reader
	read   int
	closed bool
}

func (tr *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := tr.r.Read(p)
	tr.read += n
	return n, err
}

func (tr *trackingReadCloser) Close() error {
	tr.closed = true
	return nil
}

func TestDrainAndClose(t *testing.T) {
	t.Run("nil body is safe", func(t *testing.T) {
		assert.NotPanics(t, func() {
			DrainAndClose(nil)
		})
	})

	t.Run("drains small body and closes", func(t *testing.T) {
		rc := &trackingReadCloser{r: strings.NewReader("remaining bytes")}
		DrainAndClose(rc)
		assert.True(t, rc.closed)
		assert.Equal(t, len("remaining bytes"), rc.read)
	})

	t.Run("drains bounded bytes for oversized body and closes", func(t *testing.T) {
		large := strings.Repeat("x", int(MaxErrorBodyBytes)+4096)
		rc := &trackingReadCloser{r: strings.NewReader(large)}
		DrainAndClose(rc)
		assert.True(t, rc.closed)
		assert.Equal(t, int(MaxErrorBodyBytes), rc.read)
	})
}

func TestCheckHTTPStatus(t *testing.T) {
	t.Run("nil response", func(t *testing.T) {
		err := CheckHTTPStatus(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil HTTP response")
	})

	t.Run("2xx responses succeed", func(t *testing.T) {
		for _, code := range []int{http.StatusOK, http.StatusCreated, http.StatusNoContent} {
			resp := &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("ok"))}
			assert.NoError(t, CheckHTTPStatus(resp))
		}
	})

	t.Run("429 with JSON object error", func(t *testing.T) {
		rateResp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit reached"}}`)),
		}
		err := CheckHTTPStatus(rateResp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")
		assert.Contains(t, err.Error(), "rate limit reached")
	})

	t.Run("429 with empty body", func(t *testing.T) {
		rateResp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader("   ")),
		}
		err := CheckHTTPStatus(rateResp)
		require.Error(t, err)
		assert.Equal(t, "quota exceeded (status 429)", err.Error())
	})

	t.Run("401 with JSON error object", func(t *testing.T) {
		unauthResp := &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid api key"}}`)),
		}
		err := CheckHTTPStatus(unauthResp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")
		assert.Contains(t, err.Error(), "invalid api key")
	})

	t.Run("500 with empty body", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader("")),
		}
		err := CheckHTTPStatus(resp)
		require.Error(t, err)
		assert.Equal(t, "unexpected status code: 500", err.Error())
	})

	t.Run("error envelope formats and snippet truncation", func(t *testing.T) {
		cases := []struct {
			name     string
			body     string
			expected string
		}{
			{
				name:     "string error field",
				body:     `{"error":"model is currently loading"}`,
				expected: "model is currently loading",
			},
			{
				name:     "top-level message field",
				body:     `{"message":"bad gateway upstream"}`,
				expected: "bad gateway upstream",
			},
			{
				name:     "detail field",
				body:     `{"detail":"validation failed"}`,
				expected: "validation failed",
			},
			{
				name:     "plain text with CRLF",
				body:     "line1\r\nline2",
				expected: "line1  line2",
			},
			{
				name:     "long snippet truncated to MaxErrorSnippetBytes",
				body:     strings.Repeat("z", MaxErrorSnippetBytes+50),
				expected: strings.Repeat("z", MaxErrorSnippetBytes) + "...",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resp := &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}
				err := CheckHTTPStatus(resp)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expected)
			})
		}
	})
}

func TestStreamOpenAICompatibleSSE(t *testing.T) {
	t.Run("nil body sends error", func(t *testing.T) {
		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), nil, respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil stream body")
	})

	t.Run("nil body does not block when errCh is full", func(t *testing.T) {
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error) // unbuffered, no reader
		StreamOpenAICompatibleSSE(context.Background(), nil, respCh, errCh)
	})

	t.Run("large chunk, control fields, data without space, malformed line, and DONE", func(t *testing.T) {
		largeContent := strings.Repeat("a", 128*1024) // > default 64KiB bufio.Scanner limit
		sse := strings.Join([]string{
			": keep-alive comment",
			"event: message",
			"id: 42",
			"retry: 3000",
			"data:   ",
			"",
			"data: {not valid json}",
			`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"role":"assistant","content":"` + largeContent + `"}}]}`,
			`data:{"id":"cmpl-2","object":"chat.completion.chunk","created":2,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"content":"tail"}}]}`,
			"data: [DONE]",
			`data: {"id":"should-not-be-read"}`,
		}, "\r\n") + "\r\n"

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
		require.Len(t, chunks, 2)
		assert.Equal(t, "cmpl-1", chunks[0].Id)
		require.NotNil(t, chunks[0].Choices[0].Delta.Content)
		assert.Len(t, *chunks[0].Choices[0].Delta.Content, 128*1024)
		assert.Equal(t, "cmpl-2", chunks[1].Id)
		require.NotNil(t, chunks[1].Choices[0].Delta.Content)
		assert.Equal(t, "tail", *chunks[1].Choices[0].Delta.Content)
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

	t.Run("inline error with null error is not treated as error", func(t *testing.T) {
		sse := "data: {\"error\":null}\ndata: [DONE]\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Empty(t, errCh)
		assert.Len(t, respCh, 1)
	})

	t.Run("inline error does not block when errCh is full", func(t *testing.T) {
		sse := "data: {\"error\":\"overloaded\"}\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error) // unbuffered, no reader
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
	})

	t.Run("context already cancelled before scan", func(t *testing.T) {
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

	t.Run("context cancelled while blocked sending chunk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sse := `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse) // unbuffered -> blocks on send
		errCh := make(chan error, 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			StreamOpenAICompatibleSSE(ctx, io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		}()

		time.Sleep(15 * time.Millisecond)
		cancel()
		<-done
		assert.Empty(t, errCh)
	})

	t.Run("scanner read error reported on errCh", func(t *testing.T) {
		errBody := io.NopCloser(iotest.ErrReader(errors.New("connection reset")))
		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), errBody, respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error reading stream")
		assert.Contains(t, err.Error(), "connection reset")
	})

	t.Run("scanner read error does not block when errCh is full", func(t *testing.T) {
		errBody := io.NopCloser(iotest.ErrReader(errors.New("connection reset")))
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error)
		StreamOpenAICompatibleSSE(context.Background(), errBody, respCh, errCh)
	})
}

type failingWriter struct {
	failAfter int
	written   int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.written >= f.failAfter {
		return 0, errors.New("write error")
	}
	f.written += len(p)
	return len(p), nil
}

func TestWriteAudioFormFile(t *testing.T) {
	t.Run("rejects empty audio data", func(t *testing.T) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		err := WriteAudioFormFile(w, "file", "test.wav", "", "audio/wav", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audio data is required")
	})

	t.Run("writes real binary bytes with content type", func(t *testing.T) {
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

	t.Run("uses fallback filename and default CreateFormFile when contentType empty", func(t *testing.T) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		payload := []byte("ID3audio")
		err := WriteAudioFormFile(w, "file", "", "../../dir/speech.mp3", "", payload)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		assert.Contains(t, buf.String(), `filename="speech.mp3"`)
		assert.True(t, bytes.Contains(buf.Bytes(), payload))
	})

	t.Run("falls back to audio.wav for empty or dot filenames and sanitizes headers", func(t *testing.T) {
		for _, badName := range []string{"", "   ", ".", "/", ".."} {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			err := WriteAudioFormFile(w, "file", badName, "", "", []byte{1, 2, 3})
			require.NoError(t, err)
			require.NoError(t, w.Close())
			assert.Contains(t, buf.String(), `filename="audio.wav"`)
		}

		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		err := WriteAudioFormFile(w, `fi"le`, "a\"b\\c\r\n.wav", "", "audio/wav\r\n", []byte{1, 2, 3})
		require.NoError(t, err)
		require.NoError(t, w.Close())
		assert.Contains(t, buf.String(), `name="fi_le"`)
		assert.Contains(t, buf.String(), `filename="a_b_c.wav"`)
	})

	t.Run("propagates part creation error", func(t *testing.T) {
		w := multipart.NewWriter(&failingWriter{failAfter: 0})
		err := WriteAudioFormFile(w, "file", "clip.wav", "", "audio/wav", []byte{1, 2, 3})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create audio form part")
	})

	t.Run("propagates audio write error", func(t *testing.T) {
		// Allow header write (~100 bytes), fail when writing audio data.
		w := multipart.NewWriter(&failingWriter{failAfter: 1})
		err := WriteAudioFormFile(w, "file", "clip.wav", "", "audio/wav", []byte{1, 2, 3})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to write audio data")
	})
}

func TestValidatePathSegmentID(t *testing.T) {
	t.Run("valid identifiers", func(t *testing.T) {
		assert.NoError(t, ValidatePathSegmentID("ftjob-abc123", "job ID"))
		assert.NoError(t, ValidatePathSegmentID("batch_01.v2", "batch ID"))
	})

	t.Run("empty or whitespace rejected", func(t *testing.T) {
		for _, id := range []string{"", "   ", "\t\n"} {
			err := ValidatePathSegmentID(id, "job ID")
			require.Error(t, err)
			assert.Equal(t, "job ID is required", err.Error())
		}
	})

	t.Run("traversal and control chars rejected", func(t *testing.T) {
		for _, id := range []string{".", "..", "../secret", "a/b", `a\b`, "a\rb", "a\nb"} {
			err := ValidatePathSegmentID(id, "job ID")
			require.Error(t, err)
			assert.Equal(t, "invalid job ID", err.Error())
		}
	})
}
