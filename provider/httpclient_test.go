package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestNewHTTPClients(t *testing.T) {
	shared := SharedDefaultTransport()
	require.NotNil(t, shared)
	assert.Same(t, shared, SharedDefaultTransport(), "SharedDefaultTransport must return a process-wide singleton")

	c := NewHTTPClient()
	assert.Zero(t, c.Timeout, "HTTP client must not use a flat total timeout")
	assert.NotNil(t, c.CheckRedirect, "HTTP client must enforce cross-origin redirect rejection")
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Same(t, shared, tr, "NewHTTPClient must share SharedDefaultTransport")
	assert.Equal(t, 1024, tr.MaxIdleConns)
	assert.Equal(t, 256, tr.MaxIdleConnsPerHost)
	assert.Equal(t, 0, tr.MaxConnsPerHost)
	assert.Equal(t, 64<<10, tr.WriteBufferSize)
	assert.Equal(t, 64<<10, tr.ReadBufferSize)
	assert.Equal(t, 90*time.Second, tr.IdleConnTimeout)
	assert.Equal(t, 10*time.Second, tr.TLSHandshakeTimeout)
	assert.Equal(t, 120*time.Second, tr.ResponseHeaderTimeout)
	assert.True(t, tr.ForceAttemptHTTP2)

	sc := NewStreamHTTPClient()
	assert.Zero(t, sc.Timeout, "stream HTTP client must not use a flat total timeout")
	assert.NotNil(t, sc.CheckRedirect, "stream HTTP client must enforce cross-origin redirect rejection")
	str, ok := sc.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Same(t, shared, str, "NewStreamHTTPClient must share SharedDefaultTransport")
	assert.Equal(t, 120*time.Second, str.ResponseHeaderTimeout)

	// NewHTTPClientWithOptions / NewStreamHTTPClientWithOptions with empty proxy also share SharedDefaultTransport.
	optDirect, err := NewHTTPClientWithOptions("", map[string]string{"X-Test": "1"})
	require.NoError(t, err)
	hrt, ok := optDirect.Transport.(*headerInjectingRoundTripper)
	require.True(t, ok)
	assert.Same(t, shared, hrt.base)

	optStreamDirect, err := NewStreamHTTPClientWithOptions("", map[string]string{"X-Test": "1"})
	require.NoError(t, err)
	shrt, ok := optStreamDirect.Transport.(*headerInjectingRoundTripper)
	require.True(t, ok)
	assert.Same(t, shared, shrt.base)

	// Standalone NewTransport continues to build an isolated transport with requested timeout.
	customTr := NewTransport(45 * time.Second)
	assert.NotSame(t, shared, customTr)
	assert.Equal(t, 45*time.Second, customTr.ResponseHeaderTimeout)
}

func TestSameOriginAndRejectCrossOriginRedirects(t *testing.T) {
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		return u
	}

	t.Run("SameOrigin normalization and fail-closed checks", func(t *testing.T) {
		assert.True(t, SameOrigin(mustURL("https://api.example.com/v1"), mustURL("https://API.EXAMPLE.COM:443/v2")))
		assert.True(t, SameOrigin(mustURL("http://example.com/a"), mustURL("http://example.com:80/b")))
		assert.True(t, SameOrigin(mustURL("http://[::1]:8080/a"), mustURL("http://[::1]:8080/b")))

		assert.False(t, SameOrigin(nil, mustURL("https://api.example.com")))
		assert.False(t, SameOrigin(mustURL("https://api.example.com"), nil))
		assert.False(t, SameOrigin(mustURL("https://api.example.com"), mustURL("http://api.example.com")))
		assert.False(t, SameOrigin(mustURL("http://api.example.com"), mustURL("https://api.example.com")))
		assert.False(t, SameOrigin(mustURL("https://api.example.com"), mustURL("https://evil.example.com")))
		assert.False(t, SameOrigin(mustURL("https://api.example.com"), mustURL("https://api.example.com:8443")))
		assert.False(t, SameOrigin(mustURL("ftp://api.example.com"), mustURL("ftp://api.example.com")))
		assert.False(t, SameOrigin(&url.URL{Scheme: "https", Host: ""}, &url.URL{Scheme: "https", Host: ""}))
		assert.False(t, SameOrigin(&url.URL{Scheme: "https", Host: "api.example.com:99999"}, mustURL("https://api.example.com")))
	})

	t.Run("RejectCrossOriginRedirects direct validation", func(t *testing.T) {
		origReq, err := http.NewRequest(http.MethodPost, "https://api.example.com/v1/chat", nil)
		require.NoError(t, err)
		sameReq, err := http.NewRequest(http.MethodPost, "https://API.EXAMPLE.COM:443/v2/chat", nil)
		require.NoError(t, err)
		crossReq, err := http.NewRequest(http.MethodPost, "https://evil.example.com/steal", nil)
		require.NoError(t, err)

		require.ErrorIs(t, RejectCrossOriginRedirects(nil, []*http.Request{origReq}), ErrCrossOriginRedirect)
		require.ErrorIs(t, RejectCrossOriginRedirects(&http.Request{}, []*http.Request{origReq}), ErrCrossOriginRedirect)
		require.ErrorIs(t, RejectCrossOriginRedirects(sameReq, nil), ErrCrossOriginRedirect)
		require.ErrorIs(t, RejectCrossOriginRedirects(sameReq, []*http.Request{{}}), ErrCrossOriginRedirect)

		assert.NoError(t, RejectCrossOriginRedirects(sameReq, []*http.Request{origReq}))
		assert.NoError(t, RejectCrossOriginRedirects(sameReq, []*http.Request{origReq, origReq, origReq, origReq}))

		err = RejectCrossOriginRedirects(sameReq, []*http.Request{origReq, origReq, origReq, origReq, origReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stopped after 5 redirects")

		err = RejectCrossOriginRedirects(crossReq, []*http.Request{origReq})
		require.ErrorIs(t, err, ErrCrossOriginRedirect)
	})

	t.Run("HTTP clients reject 307/308 cross-origin redirects without leaking credentials or body", func(t *testing.T) {
		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer evilSrv.Close()

		var redirectCode atomic.Int32
		redirectCode.Store(http.StatusTemporaryRedirect)
		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/same-origin" {
				http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
				return
			}
			if r.URL.Path == "/final" {
				assert.Equal(t, "Bearer top-secret", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
				return
			}
			if strings.HasPrefix(r.URL.Path, "/loop") {
				http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
				return
			}
			http.Redirect(w, r, evilSrv.URL+"/exfil", int(redirectCode.Load()))
		}))
		defer originSrv.Close()

		for _, tc := range []struct {
			name   string
			client *http.Client
			code   int32
		}{
			{name: "NewHTTPClient 307", client: NewHTTPClient(), code: http.StatusTemporaryRedirect},
			{name: "NewHTTPClient 308", client: NewHTTPClient(), code: http.StatusPermanentRedirect},
			{name: "NewStreamHTTPClient 307", client: NewStreamHTTPClient(), code: http.StatusTemporaryRedirect},
			{name: "NewStreamHTTPClient 308", client: NewStreamHTTPClient(), code: http.StatusPermanentRedirect},
		} {
			t.Run(tc.name, func(t *testing.T) {
				redirectCode.Store(tc.code)
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, originSrv.URL+"/chat", strings.NewReader(`{"prompt":"secret"}`))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer top-secret")
				req.Header.Set("api-key", "azure-secret")

				resp, err := tc.client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				require.ErrorIs(t, err, ErrCrossOriginRedirect)
			})
		}
		assert.Zero(t, evilHits.Load(), "cross-origin redirect target must never receive credentials or POST body")

		// Same-origin redirect still succeeds.
		client := NewHTTPClient()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, originSrv.URL+"/same-origin", strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer top-secret")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		DrainAndClose(resp.Body)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		// Redirect loop stops after 5 redirects.
		loopReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, originSrv.URL+"/loop", nil)
		require.NoError(t, err)
		loopResp, err := client.Do(loopReq)
		if loopResp != nil {
			_ = loopResp.Body.Close()
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stopped after 5 redirects")
	})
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

	t.Run("typed HTTPStatusError classification and Retry-After parsing", func(t *testing.T) {
		// 400 context_length_exceeded must NEVER be misclassified as a rate limit!
		ctxLenResp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{},
			Body: io.NopCloser(strings.NewReader(
				`{"error":{"message":"This model's maximum context length is 8192 tokens; your messages exceeded the limit.","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			)),
		}
		err := CheckHTTPStatus(ctxLenResp)
		require.Error(t, err)
		var statusErr *HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
		assert.Equal(t, "context_length_exceeded", statusErr.Code)
		assert.Equal(t, "invalid_request_error", statusErr.Type)
		assert.False(t, statusErr.IsRateLimit())
		assert.True(t, statusErr.IsClientError())
		assert.False(t, statusErr.IsRetryable())
		_, isRL := IsRateLimitError(err)
		assert.False(t, isRL)

		// 429 with Retry-After: 12 returns typed rate limit + RetryAfter == 12s.
		rateResp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": []string{"12"}},
			Body: io.NopCloser(strings.NewReader(
				`{"error":{"message":"Rate limit reached","type":"tokens","code":"rate_limit_exceeded"}}`,
			)),
		}
		err = CheckHTTPStatus(rateResp)
		require.Error(t, err)
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
		assert.Equal(t, "rate_limit_exceeded", statusErr.Code)
		assert.Equal(t, "tokens", statusErr.Type)
		assert.Equal(t, 12*time.Second, statusErr.RetryAfter)
		assert.True(t, statusErr.IsRateLimit())
		assert.False(t, statusErr.IsClientError())
		assert.True(t, statusErr.IsRetryable())

		retryAfter, ok := IsRateLimitError(fmt.Errorf("wrapped: %w", err))
		assert.True(t, ok)
		assert.Equal(t, 12*time.Second, retryAfter)

		// Verified throttling codes on non-429 status codes.
		throttleCases := []struct {
			name       string
			statusCode int
			body       string
		}{
			{
				name:       "Google RESOURCE_EXHAUSTED on 503",
				statusCode: http.StatusServiceUnavailable,
				body:       `{"error":{"code":503,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted"}}`,
			},
			{
				name:       "Anthropic overloaded_error on 529",
				statusCode: 529,
				body:       `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			},
			{
				name:       "Bedrock throttling_exception on 500",
				statusCode: http.StatusInternalServerError,
				body:       `{"code":"throttling_exception","message":"Too many tokens"}`,
			},
			{
				name:       "Explicit rate_limit_exceeded code",
				statusCode: http.StatusBadRequest,
				body:       `{"error":{"code":"rate_limit_exceeded"}}`,
			},
		}
		for _, tc := range throttleCases {
			t.Run(tc.name, func(t *testing.T) {
				resp := &http.Response{
					StatusCode: tc.statusCode,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}
				e := CheckHTTPStatus(resp)
				var se *HTTPStatusError
				require.ErrorAs(t, e, &se)
				assert.True(t, se.IsRateLimit())
				_, rlOK := IsRateLimitError(e)
				assert.True(t, rlOK)
			})
		}

		// 408 Request Timeout is retryable and not a non-retryable client error.
		timeoutErr := CheckHTTPStatus(&http.Response{
			StatusCode: http.StatusRequestTimeout,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"timed out"}}`)),
		})
		require.ErrorAs(t, timeoutErr, &statusErr)
		assert.False(t, statusErr.IsClientError())
		assert.True(t, statusErr.IsRetryable())
		assert.False(t, statusErr.IsRateLimit())

		// Nil receiver and non-HTTPStatusError safety.
		var nilErr *HTTPStatusError
		assert.Empty(t, nilErr.Error())
		assert.False(t, nilErr.IsRateLimit())
		assert.False(t, nilErr.IsClientError())
		assert.False(t, nilErr.IsRetryable())
		_, ok = IsRateLimitError(nil)
		assert.False(t, ok)
		_, ok = IsRateLimitError(errors.New("plain error"))
		assert.False(t, ok)
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, time.Duration(0), ParseRetryAfter("", now))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("   ", now))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("0", now))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("-10", now))
	assert.Equal(t, 12*time.Second, ParseRetryAfter("12", now))
	assert.Equal(t, MaxRetryAfter, ParseRetryAfter("999999999", now))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("not-a-date", now))

	future := now.Add(45 * time.Second).UTC().Format(http.TimeFormat)
	assert.Equal(t, 45*time.Second, ParseRetryAfter(future, now))

	past := now.Add(-5 * time.Second).UTC().Format(http.TimeFormat)
	assert.Equal(t, time.Duration(0), ParseRetryAfter(past, now))

	farFuture := now.Add(48 * time.Hour).UTC().Format(http.TimeFormat)
	assert.Equal(t, MaxRetryAfter, ParseRetryAfter(farFuture, now))

	// Zero now defaults to time.Now().
	assert.Equal(t, 5*time.Second, ParseRetryAfter("5", time.Time{}))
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

	t.Run("large chunk, control fields, data without space, and DONE", func(t *testing.T) {
		largeContent := strings.Repeat("a", 128*1024) // > default 64KiB bufio.Scanner limit
		sse := strings.Join([]string{
			": keep-alive comment",
			"event: message",
			"id: 42",
			"retry: 3000",
			"data:   ",
			"",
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

	t.Run("clean termination via finish_reason without DONE", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{"content":"hello"}}]}`,
			`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-6.2-sol","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		}, "\n") + "\n"

		respCh := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Empty(t, errCh)
		assert.Len(t, respCh, 2)
	})

	t.Run("OpenRouter mid-stream error with id, choices, and usage aborts immediately", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"gen-1","object":"chat.completion.chunk","created":1,"model":"anthropic/claude","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
			`data: {"id":"gen-1","object":"chat.completion.chunk","created":1,"model":"anthropic/claude","choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11},"error":{"code":502,"message":"Provider returned error"}}`,
			`data: {"id":"gen-1","object":"chat.completion.chunk","created":1,"model":"anthropic/claude","choices":[{"index":0,"delta":{"content":"must-not-emit"}}]}`,
			`data: [DONE]`,
		}, "\n") + "\n"

		respCh := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Provider returned error")
		var statusErr *HTTPStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusBadGateway, statusErr.StatusCode)
		assert.True(t, statusErr.IsRetryable())
		// Only the first valid chunk before the error frame should have been emitted.
		assert.Len(t, respCh, 1)
	})

	t.Run("malformed JSON emits protocol decode error and aborts stream", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
			`data: {not valid json}`,
			`data: {"id":"cmpl-2","choices":[{"index":0,"delta":{"content":"must-not-emit"}}]}`,
			`data: [DONE]`,
		}, "\n") + "\n"

		respCh := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode error")
		assert.Len(t, respCh, 1)
	})

	t.Run("schema-mismatched JSON frame emits decode error and aborts", func(t *testing.T) {
		sse := "data: {\"id\":12345}\ndata: [DONE]\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode error")
		assert.Empty(t, respCh)
	})

	t.Run("premature EOF after chunks without DONE or finish_reason emits ErrStreamTruncated", func(t *testing.T) {
		sse := `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n"
		respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(sse)), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.ErrorIs(t, err, ErrStreamTruncated)
		assert.Len(t, respCh, 1)
	})

	t.Run("empty stream without DONE or finish_reason emits ErrStreamTruncated", func(t *testing.T) {
		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSE(context.Background(), io.NopCloser(strings.NewReader(": only comment\n\n")), respCh, errCh)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.ErrorIs(t, err, ErrStreamTruncated)
		assert.Empty(t, respCh)
	})

	t.Run("idle timeout terminates stalling pipe cleanly with zero goroutine leak", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()

		beforeGoroutines := runtime.NumGoroutine()
		respCh := make(chan *openai.ChatCompletionStreamResponse, 2)
		errCh := make(chan error, 1)

		start := time.Now()
		StreamOpenAICompatibleSSEWithIdleTimeout(context.Background(), pr, 50*time.Millisecond, respCh, errCh)
		elapsed := time.Since(start)
		close(respCh)
		close(errCh)

		err := <-errCh
		require.ErrorIs(t, err, ErrStreamIdleTimeout)
		assert.Less(t, elapsed, 2*time.Second)

		// Give runtime scheduler a brief turn and confirm no goroutine leaked.
		runtime.Gosched()
		assert.LessOrEqual(t, runtime.NumGoroutine(), beforeGoroutines+1)
	})

	t.Run("idle timeout after partial chunk terminates cleanly", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()

		go func() {
			_, _ = pw.Write([]byte(`data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"first"}}]}` + "\n\n"))
			// Stall indefinitely without writing further bytes or closing pw.
		}()

		respCh := make(chan *openai.ChatCompletionStreamResponse, 4)
		errCh := make(chan error, 1)

		StreamOpenAICompatibleSSEWithIdleTimeout(context.Background(), pr, 50*time.Millisecond, respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Len(t, respCh, 1)
		err := <-errCh
		require.ErrorIs(t, err, ErrStreamIdleTimeout)
	})

	t.Run("actively trickling stream outlives idle timeout and completes cleanly", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			defer func() { _ = pw.Close() }()
			for i := range 5 {
				time.Sleep(20 * time.Millisecond)
				_, err := fmt.Fprintf(pw, "data: {\"id\":\"cmpl-%d\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n", i)
				if err != nil {
					return
				}
			}
			_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		}()

		respCh := make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh := make(chan error, 1)

		// Total duration ~100ms > 60ms idle timeout, but each chunk arrives within 20ms.
		StreamOpenAICompatibleSSEWithIdleTimeout(context.Background(), pr, 60*time.Millisecond, respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Empty(t, errCh)
		assert.Len(t, respCh, 5)
	})

	t.Run("context cancel unblocks stalling pipe cleanly", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()

		respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSEWithIdleTimeout(ctx, pr, 5*time.Second, respCh, errCh)
		close(respCh)
		close(errCh)

		assert.Empty(t, errCh)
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

func TestProxyClients_HTTPHTTPSAndSOCKS5(t *testing.T) {
	t.Run("empty proxy URL shares pooled default transport while non-empty proxy stays isolated", func(t *testing.T) {
		c1, err := NewHTTPClientWithProxy("")
		require.NoError(t, err)
		c2, err := NewHTTPClientWithProxy("")
		require.NoError(t, err)
		assert.Same(t, SharedDefaultTransport(), c1.Transport)
		assert.Same(t, c1.Transport, c2.Transport)
		assert.NotNil(t, c1.CheckRedirect)

		sc, err := NewStreamHTTPClientWithProxy("")
		require.NoError(t, err)
		tr := sc.Transport.(*http.Transport)
		assert.Same(t, SharedDefaultTransport(), tr)
		assert.Equal(t, 120*time.Second, tr.ResponseHeaderTimeout)

		p1, err := NewHTTPClientWithProxy("http://proxy-1.local:8080")
		require.NoError(t, err)
		p2, err := NewHTTPClientWithProxy("http://proxy-1.local:8080")
		require.NoError(t, err)
		assert.NotSame(t, SharedDefaultTransport(), p1.Transport)
		assert.NotSame(t, p1.Transport, p2.Transport)
	})

	t.Run("invalid proxy URLs fail closed without leaking credentials", func(t *testing.T) {
		for _, raw := range []string{
			"ftp://user:topsecret@proxy.local:21",
			"http://",
			"socks5://:1080",
			"http://proxy.local:99999",
			"http://proxy.local:8080\r\nX-Injected: 1",
		} {
			_, err := NewHTTPClientWithProxy(raw)
			require.ErrorIs(t, err, ErrInvalidProxyURL)
			assert.NotContains(t, err.Error(), "topsecret")
		}
	})

	t.Run("HTTP proxy routes request through configured proxy and rejects cross-origin redirect", func(t *testing.T) {
		var proxiedPath atomic.Value
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxiedPath.Store(r.URL.String())
			if strings.Contains(r.URL.Path, "/redirect") {
				http.Redirect(w, r, "http://evil.example.com/steal", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("via-http-proxy"))
		}))
		defer proxySrv.Close()

		client, err := NewHTTPClientWithProxy(proxySrv.URL)
		require.NoError(t, err)

		resp, err := client.Get("http://upstream.example.com/v1/chat/completions")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, "via-http-proxy", string(body))
		assert.Equal(t, "http://upstream.example.com/v1/chat/completions", proxiedPath.Load())

		// Cross-origin redirect through proxied client is still rejected fail-closed!
		redirResp, err := client.Get("http://upstream.example.com/redirect")
		if redirResp != nil {
			_ = redirResp.Body.Close()
		}
		require.ErrorIs(t, err, ErrCrossOriginRedirect)
	})

	t.Run("SOCKS5 / SOCKS5H transport performs real RFC1928 handshake over isolated transport", func(t *testing.T) {
		// Minimal local SOCKS5 listener that speaks RFC 1928 greeting + domain connect to a local HTTP backend.
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("via-socks5-proxy"))
		}))
		defer backend.Close()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		var sawDomainAddr atomic.Value
		go func() {
			for {
				conn, accErr := ln.Accept()
				if accErr != nil {
					return
				}
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					// 1. Read greeting: [VER=5, NMETHODS, METHODS...]
					hdr := make([]byte, 2)
					if _, err := io.ReadFull(c, hdr); err != nil {
						return
					}
					methods := make([]byte, hdr[1])
					if _, err := io.ReadFull(c, methods); err != nil {
						return
					}
					// Reply: no-auth (0x00)
					_, _ = c.Write([]byte{0x05, 0x00})

					// 2. Read CONNECT request: [VER, CMD, RSV, ATYP, ...]
					reqHdr := make([]byte, 4)
					if _, err := io.ReadFull(c, reqHdr); err != nil {
						return
					}
					var host string
					switch reqHdr[3] {
					case 0x01: // IPv4
						ip := make([]byte, 4)
						if _, err := io.ReadFull(c, ip); err != nil {
							return
						}
						host = net.IP(ip).String()
					case 0x03: // Domain (socks5h remote DNS)
						l := make([]byte, 1)
						if _, err := io.ReadFull(c, l); err != nil {
							return
						}
						dom := make([]byte, l[0])
						if _, err := io.ReadFull(c, dom); err != nil {
							return
						}
						host = string(dom)
						sawDomainAddr.Store(host)
					default:
						return
					}
					portBytes := make([]byte, 2)
					if _, err := io.ReadFull(c, portBytes); err != nil {
						return
					}
					_ = host

					// Dial actual local test backend and bridge bytes.
					up, err := net.Dial("tcp", backend.Listener.Addr().String())
					if err != nil {
						return
					}
					defer func() { _ = up.Close() }()
					// Reply success bound to 127.0.0.1:0
					_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

					done := make(chan struct{}, 2)
					go func() {
						_, _ = io.Copy(up, c)
						done <- struct{}{}
					}()
					go func() {
						_, _ = io.Copy(c, up)
						done <- struct{}{}
					}()
					<-done
				}(conn)
			}
		}()

		client, err := NewHTTPClientWithProxy("socks5h://" + ln.Addr().String())
		require.NoError(t, err)
		tr := client.Transport.(*http.Transport)
		assert.Nil(t, tr.Proxy, "SOCKS5 transport must not fall back to HTTP ProxyFromEnvironment")

		resp, err := client.Get("http://remote-host.invalid/v1/models")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, "via-socks5-proxy", string(body))
		assert.Equal(t, "remote-host.invalid", sawDomainAddr.Load(), "socks5h must send hostname to proxy for remote DNS")
	})
}

type closeIdleTrackingRT struct {
	base       http.RoundTripper
	closedIdle atomic.Bool
}

func (c *closeIdleTrackingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.base.RoundTrip(req)
}

func (c *closeIdleTrackingRT) CloseIdleConnections() {
	c.closedIdle.Store(true)
}

func TestHeaderInjectingRoundTripperAndOptionsClients(t *testing.T) {
	t.Run("nil base uses DefaultTransport and empty/invalid headers return base unchanged", func(t *testing.T) {
		assert.Equal(t, http.DefaultTransport, NewHeaderInjectingRoundTripper(nil, nil))

		base := &closeIdleTrackingRT{base: http.DefaultTransport}
		assert.Same(t, base, NewHeaderInjectingRoundTripper(base, map[string]string{
			"":               "ignored",
			"Bad Key":        "ignored",
			"Bad\r\nKey":     "ignored",
			"X-Empty-Value":  "  \r\n ",
			"Invalid:Header": "ignored",
		}))
	})

	t.Run("injects sanitized headers without mutating caller request or clobbering existing headers", func(t *testing.T) {
		var sawCustom, sawExisting, sawEmptyReplaced, sawAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawCustom.Store(r.Header.Get("X-Custom-Tenant"))
			sawExisting.Store(r.Header.Get("X-Existing"))
			sawEmptyReplaced.Store(r.Header.Get("X-Empty-Header"))
			sawAuth.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		srcHeaders := map[string]string{
			"x-custom-tenant": "tenant-1\r\nX-Injected: evil",
			"X-Existing":      "from-roundtripper",
			"X-Empty-Header":  "filled-in",
			"Authorization":   "Bearer fallback",
		}
		tracker := &closeIdleTrackingRT{base: srv.Client().Transport}
		rt := NewHeaderInjectingRoundTripper(tracker, srcHeaders)

		// Mutating caller map after construction must not affect RoundTripper.
		srcHeaders["x-custom-tenant"] = "mutated"
		srcHeaders["X-Late"] = "should-not-appear"

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/test", nil)
		require.NoError(t, err)
		req.Header.Set("X-Existing", "caller-specific")
		req.Header.Set("X-Empty-Header", "")
		req.Header.Set("Authorization", "Bearer request-token")

		client := &http.Client{Transport: rt}
		resp, err := client.Do(req)
		require.NoError(t, err)
		DrainAndClose(resp.Body)
		_ = resp.Body.Close()

		assert.Equal(t, "tenant-1X-Injected: evil", sawCustom.Load())
		assert.Equal(t, "caller-specific", sawExisting.Load(), "existing non-empty request header must not be clobbered")
		assert.Equal(t, "filled-in", sawEmptyReplaced.Load(), "empty header value should be filled by injected header")
		assert.Equal(t, "Bearer request-token", sawAuth.Load())

		// Caller's original request header map must remain untouched.
		assert.Empty(t, req.Header.Get("X-Custom-Tenant"))
		assert.Equal(t, "caller-specific", req.Header.Get("X-Existing"))

		// Nil request fails cleanly.
		nilResp, err := rt.RoundTrip(nil)
		if nilResp != nil && nilResp.Body != nil {
			_ = nilResp.Body.Close()
		}
		require.Error(t, err)

		// CloseIdleConnections delegates to wrapped transport.
		client.CloseIdleConnections()
		assert.True(t, tracker.closedIdle.Load())
	})

	t.Run("NewHTTPClientWithOptions and NewStreamHTTPClientWithOptions combine proxy, headers, and redirect protection", func(t *testing.T) {
		var sawProxyHeader atomic.Value
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/redirect") {
				http.Redirect(w, r, "http://evil.example.com/steal", http.StatusTemporaryRedirect)
				return
			}
			sawProxyHeader.Store(r.Header.Get("X-Account-Tag"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("proxied-with-headers"))
		}))
		defer proxySrv.Close()

		headers := map[string]string{"X-Account-Tag": "acct-alpha"}
		client, err := NewHTTPClientWithOptions(proxySrv.URL, headers)
		require.NoError(t, err)
		defer client.CloseIdleConnections()

		streamClient, err := NewStreamHTTPClientWithOptions(proxySrv.URL, headers)
		require.NoError(t, err)
		defer streamClient.CloseIdleConnections()

		// Concurrent requests under -race.
		var wg sync.WaitGroup
		for _, c := range []*http.Client{client, streamClient} {
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func(hc *http.Client) {
					defer wg.Done()
					resp, reqErr := hc.Get("http://upstream.example.com/v1/models")
					require.NoError(t, reqErr)
					DrainAndClose(resp.Body)
					_ = resp.Body.Close()
					assert.Equal(t, http.StatusOK, resp.StatusCode)
				}(c)
			}
		}
		wg.Wait()
		assert.Equal(t, "acct-alpha", sawProxyHeader.Load())

		// Cross-origin redirect rejected fail-closed.
		redirResp, err := client.Get("http://upstream.example.com/redirect")
		if redirResp != nil {
			DrainAndClose(redirResp.Body)
			_ = redirResp.Body.Close()
		}
		require.ErrorIs(t, err, ErrCrossOriginRedirect)

		// Invalid proxy rejected on both standard and stream constructors.
		_, err = NewHTTPClientWithOptions("ftp://bad:21", headers)
		require.ErrorIs(t, err, ErrInvalidProxyURL)
		_, err = NewStreamHTTPClientWithOptions("ftp://bad:21", headers)
		require.ErrorIs(t, err, ErrInvalidProxyURL)
	})
}

type repeatingByteReader struct {
	data []byte
}

func (r *repeatingByteReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	return n, nil
}

func (r *repeatingByteReader) Close() error { return nil }

func TestIdleTimeoutReadCloser_ZeroAllocsPerRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	src := &repeatingByteReader{data: []byte("data: {\"id\":\"c1\"}\n\n")}
	rc := newIdleTimeoutReadCloser(ctx, src, time.Second)
	defer func() { _ = rc.Close() }()

	buf := make([]byte, 64)
	// Warm up once, then verify every Read() allocates zero heap objects.
	n, err := rc.Read(buf)
	require.NoError(t, err)
	require.Greater(t, n, 0)

	allocs := testing.AllocsPerRun(100, func() {
		_, readErr := rc.Read(buf)
		if readErr != nil {
			t.Fatalf("unexpected read error: %v", readErr)
		}
	})
	assert.Zero(t, allocs, "idleTimeoutReadCloser.Read must incur 0 heap allocations per call")
}

func TestCloseIdleConnectionsIfDedicatedAndPooledSSEScanner(t *testing.T) {
	// Shared transport clients are skipped; dedicated tracker clients are closed.
	direct := NewHTTPClient()
	assert.True(t, isSharedDefaultTransport(direct.Transport))
	CloseIdleConnectionsIfDedicated(direct)

	directWithHeaders, err := NewHTTPClientWithOptions("", map[string]string{"X-Tag": "a"})
	require.NoError(t, err)
	assert.True(t, isSharedDefaultTransport(directWithHeaders.Transport))
	CloseIdleConnectionsIfDedicated(directWithHeaders)

	tracker := &closeIdleTrackingRT{base: http.DefaultTransport}
	dedicated := &http.Client{Transport: NewHeaderInjectingRoundTripper(tracker, map[string]string{"X-Tag": "b"})}
	assert.False(t, isSharedDefaultTransport(dedicated.Transport))
	CloseIdleConnectionsIfDedicated(dedicated)
	assert.True(t, tracker.closedIdle.Load())

	// NewPooledSSEScanner handles lines cleanly and release is idempotent.
	scanner, release := NewPooledSSEScanner(strings.NewReader("data: hello\n"))
	require.True(t, scanner.Scan())
	assert.Equal(t, "data: hello", string(scanner.Bytes()))
	assert.False(t, scanner.Scan())
	require.NoError(t, scanner.Err())
	release()
	release()
}
