package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestFastParseOpenAISSEChunkAndFallback(t *testing.T) {
	t.Run("handles standard text, escapes, reasoning, finish_reason and interns metadata", func(t *testing.T) {
		var (
			intern      sseStringInterner
			slab        *sseChunkSlab
			unescapeBuf []byte
		)

		c1 := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","system_fingerprint":"fp_1","choices":[{"index":0,"delta":{"role":"assistant","content":"hello \"world\"\nline2"},"logprobs":null,"finish_reason":null}]}`)
		r1, hasFinish, ok := fastParseOpenAISSEChunk(c1, &intern, &slab, &unescapeBuf)
		require.True(t, ok)
		assert.False(t, hasFinish)
		require.Len(t, r1.Choices, 1)
		assert.Equal(t, "chatcmpl-1", r1.Id)
		assert.Equal(t, "chat.completion.chunk", r1.Object)
		assert.Equal(t, int64(1760000000), r1.Created)
		assert.Equal(t, "gpt-4o", r1.Model)
		assert.Equal(t, "fp_1", r1.SystemFingerprint)
		require.NotNil(t, r1.Choices[0].Delta.Role)
		assert.Equal(t, "assistant", *r1.Choices[0].Delta.Role)
		require.NotNil(t, r1.Choices[0].Delta.Content)
		assert.Equal(t, "hello \"world\"\nline2", *r1.Choices[0].Delta.Content)

		c2 := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"reasoning":"step 1"},"finish_reason":"stop"}]}`)
		r2, hasFinish, ok := fastParseOpenAISSEChunk(c2, &intern, &slab, &unescapeBuf)
		require.True(t, ok)
		assert.True(t, hasFinish)
		require.Len(t, r2.Choices, 1)
		require.NotNil(t, r2.Choices[0].Delta.ReasoningContent)
		assert.Equal(t, "step 1", *r2.Choices[0].Delta.ReasoningContent)
		require.NotNil(t, r2.Choices[0].FinishReason)
		assert.Equal(t, "stop", *r2.Choices[0].FinishReason)
	})

	t.Run("falls back cleanly for unicode escapes, tool_calls, usage, multi-choice, and malformed JSON", func(t *testing.T) {
		cases := [][]byte{
			[]byte(`{"id":"1","choices":[{"index":0,"delta":{"content":"\u0041"}}]}`),
			[]byte(`{"id":"1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1"}]}}]}`),
			[]byte(`{"id":"1","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`),
			[]byte(`{"id":"1","choices":[{"index":0,"delta":{"content":"a"}},{"index":1,"delta":{"content":"b"}}]}`),
			[]byte(`{"id":"1","choices":[`),
		}
		for _, tc := range cases {
			var intern sseStringInterner
			var slab *sseChunkSlab
			var buf []byte
			_, _, ok := fastParseOpenAISSEChunk(tc, &intern, &slab, &buf)
			assert.False(t, ok, "expected fallback for %s", string(tc))
		}
	})

	t.Run("stream end-to-end mixes fast path and fallback chunks seamlessly", func(t *testing.T) {
		payload := strings.Join([]string{
			`data: {"id":"chatcmpl-mix","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"fast "},"finish_reason":null}]}`,
			``,
			`data: {"id":"chatcmpl-mix","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"unicode \u0042"},"finish_reason":null}]}`,
			``,
			`data: {"id":"chatcmpl-mix","object":"chat.completion.chunk","created":1760000000,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")

		respCh := make(chan *openai.ChatCompletionStreamResponse, 8)
		errCh := make(chan error, 1)
		StreamOpenAICompatibleSSEWithIdleTimeout(
			context.Background(),
			io.NopCloser(bytes.NewReader([]byte(payload))),
			5*time.Second,
			respCh,
			errCh,
		)
		close(respCh)
		close(errCh)

		require.NoError(t, <-errCh)
		var out strings.Builder
		var finalUsage *openai.Usage
		for chunk := range respCh {
			if chunk.Usage != nil {
				finalUsage = chunk.Usage
			}
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					out.WriteString(*ch.Delta.Content)
				}
			}
		}
		assert.Equal(t, "fast unicode B", out.String())
		require.NotNil(t, finalUsage)
		assert.Equal(t, int32(7), finalUsage.TotalTokens)
	})
}

func TestNewHTTPRequestWithURLValidation(t *testing.T) {
	u, err := url.Parse("https://api.example.com/v1/chat/completions")
	require.NoError(t, err)

	req, err := NewHTTPRequestWithURL(context.Background(), http.MethodPost, u, []byte(`{"ok":true}`), http.Header{
		"Content-Type": HeaderContentTypeJSON,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, req.Method)
	assert.Equal(t, "https://api.example.com/v1/chat/completions", req.URL.String())
	assert.Equal(t, int64(11), req.ContentLength)
	assert.NotSame(t, u, req.URL)

	raw, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, string(raw))

	replay, err := req.GetBody()
	require.NoError(t, err)
	raw2, err := io.ReadAll(replay)
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, string(raw2))

	_, err = NewHTTPRequestWithURL(context.Background(), "BAD METHOD", u, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid method")

	_, err = NewHTTPRequestWithURL(context.Background(), http.MethodGet, nil, nil, nil)
	require.Error(t, err)
}

func TestInternTokenBytesZeroAllocCommonTokens(t *testing.T) {
	samples := [][]byte{
		[]byte(""),
		[]byte(" "),
		[]byte("\n"),
		[]byte("a"),
		[]byte("\n\n"),
		[]byte(", "),
		[]byte(" the"),
		[]byte(" and"),
		[]byte("```"),
		[]byte("done."),
		[]byte("return"),
	}
	for _, sample := range samples {
		got := InternTokenBytes(sample)
		assert.Equal(t, string(sample), got)
		allocs := testing.AllocsPerRun(20, func() {
			_ = InternTokenBytes(sample)
		})
		assert.Zero(t, allocs, "expected zero allocs for %q", string(sample))
	}

	// Non-interned and multi-byte UTF-8 tokens still copy faithfully.
	for _, s := range []string{"token-42 ", "한글", "🚀", "longer-uncommon-token"} {
		b := []byte(s)
		got := InternTokenBytes(b)
		b[0] = 'X' // mutate backing slice to prove copy isolation
		assert.Equal(t, s, got)
	}
}

func TestDoHTTPRequestFastPathAndRedirects(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			body, _ := io.ReadAll(r.Body)
			assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case "/same-origin":
			http.Redirect(w, r, "/ok", http.StatusTemporaryRedirect)
		case "/cross-origin":
			http.Redirect(w, r, evilSrv.URL+"/leak", http.StatusTemporaryRedirect)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
		}
	}))
	defer originSrv.Close()

	client := NewHTTPClient()
	payload := []byte(`{"hello":"world"}`)

	// Direct fast path
	uOK, err := url.Parse(originSrv.URL + "/ok")
	require.NoError(t, err)
	req, err := NewDirectHTTPRequestWithURL(context.Background(), http.MethodPost, uOK, payload, http.Header{
		"Authorization": []string{"Bearer secret"},
		"Content-Type":  HeaderContentTypeJSON,
	})
	require.NoError(t, err)
	resp, err := DoHTTPRequest(client, req, payload)
	require.NoError(t, err)
	body, err := ReadBoundedBody(resp.Body, 1024)
	DrainAndClose(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, string(payload), string(body))

	// Same-origin 307 replays body and auth
	uSame, err := url.Parse(originSrv.URL + "/same-origin")
	require.NoError(t, err)
	reqSame, err := NewDirectHTTPRequestWithURL(context.Background(), http.MethodPost, uSame, payload, http.Header{
		"Authorization": []string{"Bearer secret"},
		"Content-Type":  HeaderContentTypeJSON,
	})
	require.NoError(t, err)
	respSame, err := DoHTTPRequest(client, reqSame, payload)
	require.NoError(t, err)
	bodySame, err := ReadBoundedBody(respSame.Body, 1024)
	DrainAndClose(respSame.Body)
	_ = respSame.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, string(payload), string(bodySame))

	// Cross-origin 307 fails closed without leaking credentials or hitting foreign server
	uCross, err := url.Parse(originSrv.URL + "/cross-origin")
	require.NoError(t, err)
	reqCross, err := NewDirectHTTPRequestWithURL(context.Background(), http.MethodPost, uCross, payload, http.Header{
		"Authorization": []string{"Bearer secret"},
	})
	require.NoError(t, err)
	respCross, err := DoHTTPRequest(client, reqCross, payload)
	if respCross != nil {
		DrainAndClose(respCross.Body)
		_ = respCross.Body.Close()
	}
	require.ErrorIs(t, err, ErrCrossOriginRedirect)
	assert.Zero(t, evilHits.Load())

	// Redirect loop stops after 5 hops
	uLoop, err := url.Parse(originSrv.URL + "/loop")
	require.NoError(t, err)
	reqLoop, err := NewDirectHTTPRequestWithURL(context.Background(), http.MethodGet, uLoop, nil, nil)
	require.NoError(t, err)
	respLoop, err := DoHTTPRequest(client, reqLoop, nil)
	if respLoop != nil {
		DrainAndClose(respLoop.Body)
		_ = respLoop.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped after 5 redirects")
}
