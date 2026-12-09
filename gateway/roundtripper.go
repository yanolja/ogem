package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultInProcessHost       = "in-process.ogem.local"
	defaultInProcessRemoteAddr = "127.0.0.1:0"
)

type inProcessRoundTripper struct {
	handler http.Handler
}

// NewInProcessRoundTripper returns an http.RoundTripper that executes requests
// directly against handler in-process with zero TCP sockets and full streaming
// SSE support.
//
// Headers are snapshotted into an immutable clone before RoundTrip returns so
// concurrent handler writes never race with caller reads. Closing the returned
// Response.Body immediately cancels the handler's request context and unblocks
// any pending writes to prevent goroutine leaks on early stream termination.
func NewInProcessRoundTripper(handler http.Handler) http.RoundTripper {
	return &inProcessRoundTripper{handler: handler}
}

func closeReqBody(req *http.Request) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
}

func (rt *inProcessRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt == nil || rt.handler == nil {
		closeReqBody(req)
		return nil, errors.New("gateway: in-process round tripper handler must not be nil")
	}
	if req == nil {
		return nil, errors.New("gateway: request must not be nil")
	}
	if req.URL == nil {
		closeReqBody(req)
		return nil, errors.New("gateway: request URL must not be nil")
	}
	if err := req.Context().Err(); err != nil {
		closeReqBody(req)
		return nil, err
	}

	reqCtx, cancel := context.WithCancel(req.Context())
	cloned := req.Clone(reqCtx)
	if cloned.Method == "" {
		cloned.Method = http.MethodGet
	}
	if cloned.Proto == "" {
		cloned.Proto = "HTTP/1.1"
		cloned.ProtoMajor = 1
		cloned.ProtoMinor = 1
	}
	if cloned.URL.Scheme == "" {
		cloned.URL.Scheme = "http"
	}
	if cloned.Host == "" {
		if cloned.URL.Host != "" {
			cloned.Host = cloned.URL.Host
		} else {
			cloned.Host = defaultInProcessHost
		}
	}
	if cloned.URL.Host == "" {
		cloned.URL.Host = cloned.Host
	}
	if cloned.RemoteAddr == "" {
		cloned.RemoteAddr = defaultInProcessRemoteAddr
	}
	cloned.RequestURI = cloned.URL.RequestURI()
	if cloned.Body == nil {
		cloned.Body = http.NoBody
	}

	pr, pw := io.Pipe()
	rw := newPipeResponseWriter(pw)

	go func() {
		defer func() {
			_ = cloned.Body.Close()
			if rec := recover(); rec != nil {
				panicErr := fmt.Errorf("gateway: in-process handler panic: %v", rec)
				rw.fail(panicErr)
				_ = pw.CloseWithError(panicErr)
				return
			}
			rw.finish()
			_ = pw.Close()
		}()
		rt.handler.ServeHTTP(rw, cloned)
	}()

	select {
	case <-rw.headerReady:
		statusCode, committedHeader, panicErr := rw.snapshot()
		if panicErr != nil {
			cancel()
			_ = pr.Close()
			return nil, panicErr
		}
		contentLength := int64(-1)
		if clRaw := strings.TrimSpace(committedHeader.Get("Content-Length")); clRaw != "" {
			if parsed, err := strconv.ParseInt(clRaw, 10, 64); err == nil && parsed >= 0 {
				contentLength = parsed
			}
		}
		return &http.Response{
			StatusCode:    statusCode,
			Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        committedHeader,
			Body:          &cancelOnCloseReadCloser{pr: pr, cancel: cancel},
			ContentLength: contentLength,
			Request:       req,
		}, nil
	case <-req.Context().Done():
		cancel()
		_ = pr.Close()
		return nil, req.Context().Err()
	}
}

type pipeResponseWriter struct {
	mu              sync.Mutex
	header          http.Header
	committedHeader http.Header
	statusCode      int
	wroteHeader     bool
	panicErr        error
	headerReady     chan struct{}
	readyOnce       sync.Once
	pw              *io.PipeWriter
}

var _ http.Flusher = (*pipeResponseWriter)(nil)

func newPipeResponseWriter(pw *io.PipeWriter) *pipeResponseWriter {
	return &pipeResponseWriter{
		header:      make(http.Header),
		headerReady: make(chan struct{}),
		pw:          pw,
	}
}

func (w *pipeResponseWriter) Header() http.Header {
	return w.header
}

func (w *pipeResponseWriter) commitHeaderLocked(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	w.committedHeader = w.header.Clone()
	w.readyOnce.Do(func() {
		close(w.headerReady)
	})
}

func (w *pipeResponseWriter) WriteHeader(code int) {
	if code < 100 || code > 999 {
		return
	}
	// Ignore interim 1xx informational headers except 101 Switching Protocols.
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		return
	}
	w.mu.Lock()
	w.commitHeaderLocked(code)
	w.mu.Unlock()
}

func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.wroteHeader {
		if w.header.Get("Content-Type") == "" && len(p) > 0 {
			w.header.Set("Content-Type", http.DetectContentType(p))
		}
		w.commitHeaderLocked(http.StatusOK)
	}
	w.mu.Unlock()
	return w.pw.Write(p)
}

func (w *pipeResponseWriter) Flush() {
	w.mu.Lock()
	if !w.wroteHeader {
		w.commitHeaderLocked(http.StatusOK)
	}
	w.mu.Unlock()
}

func (w *pipeResponseWriter) finish() {
	w.mu.Lock()
	if !w.wroteHeader {
		w.commitHeaderLocked(http.StatusOK)
	}
	w.mu.Unlock()
}

func (w *pipeResponseWriter) fail(err error) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.wroteHeader = true
		w.panicErr = err
		w.readyOnce.Do(func() {
			close(w.headerReady)
		})
	}
	w.mu.Unlock()
}

func (w *pipeResponseWriter) snapshot() (int, http.Header, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.statusCode, w.committedHeader, w.panicErr
}

type cancelOnCloseReadCloser struct {
	pr        *io.PipeReader
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func (c *cancelOnCloseReadCloser) Read(p []byte) (int, error) {
	return c.pr.Read(p)
}

func (c *cancelOnCloseReadCloser) Close() error {
	c.closeOnce.Do(func() {
		c.cancel()
		c.closeErr = c.pr.Close()
	})
	return c.closeErr
}
