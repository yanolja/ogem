package protocol

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultKeepaliveComment is an OpenAI/Anthropic/Gemini-safe SSE comment frame
// ignored by standard EventSource and SDK SSE parsers while keeping intermediate
// proxies and load balancers alive during long reasoning stalls.
const DefaultKeepaliveComment = ": ogem-keepalive\n\n"

// KeepaliveConfig configures periodic SSE comment keepalives and non-streaming
// chunked JSON whitespace keepalives.
type KeepaliveConfig struct {
	// Interval controls how long an SSE stream may remain idle before a comment
	// keepalive frame is emitted. Zero or negative disables SSE keepalives.
	Interval time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	// NonStreamInterval controls how long a non-streaming JSON request may wait
	// before leading RFC 8259 whitespace keepalive bytes ("\n") are flushed on a
	// chunked HTTP 200 response. Zero or negative disables non-stream keepalives.
	NonStreamInterval time.Duration `yaml:"non_stream_interval,omitempty" json:"non_stream_interval,omitempty"`
	// Comment overrides the SSE keepalive comment line (default DefaultKeepaliveComment).
	Comment string `yaml:"comment,omitempty" json:"comment,omitempty"`
}

// KeepaliveWriter wraps an http.ResponseWriter and http.Flusher with a
// background keepalive ticker that emits SSE comment frames whenever no real
// payload has been written for the configured interval.
//
// Activity timestamps are tracked lock-free via atomic.Int64 so streaming
// tokens incur zero channel sends or goroutine wakeups, while all writes and
// flushes remain serialized under a single mutex so keepalive comments are
// never interleaved mid-frame. Call Close() when the stream ends to stop the
// background goroutine cleanly.
type KeepaliveWriter struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	interval time.Duration
	comment  []byte

	mu       sync.Mutex
	closed   bool
	writeErr error

	lastActivity atomic.Int64 // UnixNano timestamp of last write/flush/keepalive

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	keepalivesSent atomic.Int64
}

// NewKeepaliveWriter creates a thread-safe KeepaliveWriter using
// DefaultKeepaliveComment. If interval <= 0, no background goroutine is started
// and writes pass straight through safely under the mutex.
func NewKeepaliveWriter(w http.ResponseWriter, flusher http.Flusher, interval time.Duration) *KeepaliveWriter {
	return NewKeepaliveWriterWithConfig(w, flusher, KeepaliveConfig{
		Interval: interval,
		Comment:  DefaultKeepaliveComment,
	})
}

// NewKeepaliveWriterWithConfig creates a thread-safe KeepaliveWriter using cfg.
func NewKeepaliveWriterWithConfig(w http.ResponseWriter, flusher http.Flusher, cfg KeepaliveConfig) *KeepaliveWriter {
	if flusher == nil && w != nil {
		flusher, _ = w.(http.Flusher)
	}
	comment := normalizeSSEComment(cfg.Comment)

	kw := &KeepaliveWriter{
		w:        w,
		flusher:  flusher,
		interval: cfg.Interval,
		comment:  []byte(comment),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	kw.lastActivity.Store(time.Now().UnixNano())

	if kw.interval > 0 && kw.w != nil {
		go kw.loop()
	} else {
		close(kw.doneCh)
	}

	return kw
}

func normalizeSSEComment(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultKeepaliveComment
	}
	if !strings.HasPrefix(trimmed, ":") {
		trimmed = ": " + trimmed
	}
	// Strip internal newlines so a single SSE comment frame cannot break framing.
	trimmed = strings.ReplaceAll(trimmed, "\r", "")
	trimmed = strings.ReplaceAll(trimmed, "\n", " ")
	return trimmed + "\n\n"
}

func (k *KeepaliveWriter) loop() {
	defer close(k.doneCh)

	ticker := time.NewTicker(k.interval)
	defer ticker.Stop()

	intervalNanos := k.interval.Nanoseconds()

	for {
		select {
		case <-k.stopCh:
			return
		case <-ticker.C:
			// Lock-free fast check: skip mutex acquisition while streaming is active.
			if time.Now().UnixNano()-k.lastActivity.Load() < intervalNanos {
				continue
			}

			k.mu.Lock()
			if k.closed || k.writeErr != nil {
				k.mu.Unlock()
				return
			}
			// Re-check inside lock so a concurrent Write/WriteFrame/Flush suppresses
			// the keepalive and frames are never interleaved.
			nowNanos := time.Now().UnixNano()
			if nowNanos-k.lastActivity.Load() < intervalNanos {
				k.mu.Unlock()
				continue
			}
			if _, err := k.w.Write(k.comment); err != nil {
				k.writeErr = err
				k.mu.Unlock()
				return
			}
			if k.flusher != nil {
				k.flusher.Flush()
			}
			k.lastActivity.Store(nowNanos)
			k.keepalivesSent.Add(1)
			k.mu.Unlock()
		}
	}
}

// Header delegates to the underlying http.ResponseWriter.
func (k *KeepaliveWriter) Header() http.Header {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.w == nil {
		return http.Header{}
	}
	return k.w.Header()
}

// WriteHeader delegates to the underlying http.ResponseWriter under the write mutex.
func (k *KeepaliveWriter) WriteHeader(statusCode int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.w != nil && !k.closed {
		k.w.WriteHeader(statusCode)
		k.lastActivity.Store(time.Now().UnixNano())
	}
}

// Write writes p atomically to the underlying http.ResponseWriter without
// interleaving with keepalive comments, updating the lock-free activity timestamp.
func (k *KeepaliveWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return 0, errors.New("keepalive writer is closed")
	}
	if k.w == nil {
		return 0, errors.New("keepalive writer has nil response writer")
	}
	n, err := k.w.Write(p)
	if err != nil {
		k.writeErr = err
		return n, err
	}
	k.lastActivity.Store(time.Now().UnixNano())
	return n, nil
}

// WriteFrame writes p and immediately flushes under the same mutex acquisition
// so a complete SSE frame is never split by a keepalive comment.
func (k *KeepaliveWriter) WriteFrame(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return 0, errors.New("keepalive writer is closed")
	}
	if k.w == nil {
		return 0, errors.New("keepalive writer has nil response writer")
	}
	n, err := k.w.Write(p)
	if err != nil {
		k.writeErr = err
		return n, err
	}
	if k.flusher != nil {
		k.flusher.Flush()
	}
	k.lastActivity.Store(time.Now().UnixNano())
	return n, nil
}

// Flush flushes the underlying http.Flusher under the write mutex and updates
// the lock-free activity timestamp.
func (k *KeepaliveWriter) Flush() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	if k.flusher != nil {
		k.flusher.Flush()
	}
	k.lastActivity.Store(time.Now().UnixNano())
}

// Close stops the keepalive goroutine and waits for it to exit completely.
// Close is safe to call multiple times.
func (k *KeepaliveWriter) Close() error {
	k.mu.Lock()
	k.closed = true
	k.stopOnce.Do(func() {
		close(k.stopCh)
	})
	k.mu.Unlock()

	<-k.doneCh
	return nil
}

// KeepalivesSent returns the number of SSE keepalive comment frames emitted.
func (k *KeepaliveWriter) KeepalivesSent() int64 {
	return k.keepalivesSent.Load()
}

var nonStreamKeepaliveWhitespace = []byte("\n")

// NonStreamKeepalive periodically flushes RFC 8259 leading JSON whitespace
// ("\n") on a chunked HTTP 200 response while a slow non-streaming reasoning
// turn is still running, preventing reverse-proxy idle timeouts.
type NonStreamKeepalive struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	interval time.Duration

	mu               sync.Mutex
	stopped          bool
	headersCommitted bool
	writeErr         error

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	keepalivesSent atomic.Int64
}

// StartNonStreamKeepalive starts a background keepalive ticker for a slow
// non-streaming JSON HTTP response. Nothing is written until the first interval
// elapses, so fast responses and fast errors retain normal HTTP status semantics.
// Always defer Stop() to prevent goroutine leaks.
func StartNonStreamKeepalive(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, interval time.Duration) *NonStreamKeepalive {
	if flusher == nil && w != nil {
		flusher, _ = w.(http.Flusher)
	}
	nk := &NonStreamKeepalive{
		w:        w,
		flusher:  flusher,
		interval: interval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	if interval <= 0 || w == nil {
		close(nk.doneCh)
		return nk
	}
	go nk.loop(ctx)
	return nk
}

func (n *NonStreamKeepalive) loop(ctx context.Context) {
	defer close(n.doneCh)

	ticker := time.NewTicker(n.interval)
	defer ticker.Stop()

	for {
		select {
		case <-n.stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.mu.Lock()
			if n.stopped || n.writeErr != nil {
				n.mu.Unlock()
				return
			}
			if !n.headersCommitted {
				if n.w.Header().Get("Content-Type") == "" {
					n.w.Header().Set("Content-Type", "application/json")
				}
				n.w.WriteHeader(http.StatusOK)
				n.headersCommitted = true
			}
			if _, err := n.w.Write(nonStreamKeepaliveWhitespace); err != nil {
				n.writeErr = err
				n.mu.Unlock()
				return
			}
			if n.flusher != nil {
				n.flusher.Flush()
			}
			n.keepalivesSent.Add(1)
			n.mu.Unlock()
		}
	}
}

// Stop terminates the background whitespace keepalive goroutine and waits for
// it to exit. It returns true if at least one leading whitespace byte was
// already flushed (meaning HTTP 200 response headers have been committed).
func (n *NonStreamKeepalive) Stop() bool {
	n.mu.Lock()
	n.stopped = true
	n.stopOnce.Do(func() {
		close(n.stopCh)
	})
	n.mu.Unlock()

	<-n.doneCh

	n.mu.Lock()
	committed := n.headersCommitted
	n.mu.Unlock()
	return committed
}

// KeepalivesSent returns the number of leading whitespace keepalive bytes sent.
func (n *NonStreamKeepalive) KeepalivesSent() int64 {
	return n.keepalivesSent.Load()
}

// WriteNonStreamKeepalive executes generate while emitting RFC 8259 leading
// whitespace ("\n") keepalives every interval when interval > 0.
//
// Once generate returns:
//   - If generate fails BEFORE any keepalive was flushed, nothing is written to w
//     and (false, err) is returned so the caller can respond with an HTTP 4xx/5xx status.
//   - If generate fails AFTER a keepalive already committed HTTP 200 headers,
//     (true, err) is returned so the caller can write an error JSON body.
//   - If generate succeeds, WriteNonStreamKeepalive writes the JSON payload to w
//     (setting Content-Type: application/json and HTTP 200 if not yet committed)
//     and flushes.
func WriteNonStreamKeepalive(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	interval time.Duration,
	generate func(context.Context) ([]byte, error),
) (headersCommitted bool, err error) {
	if flusher == nil && w != nil {
		flusher, _ = w.(http.Flusher)
	}
	if generate == nil {
		return false, errors.New("generate callback is required")
	}

	nk := StartNonStreamKeepalive(ctx, w, flusher, interval)
	body, genErr := generate(ctx)
	headersCommitted = nk.Stop()
	if genErr != nil {
		return headersCommitted, genErr
	}
	if w == nil {
		return headersCommitted, errors.New("response writer is nil")
	}
	if !headersCommitted {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(http.StatusOK)
		headersCommitted = true
	}
	if _, writeErr := w.Write(body); writeErr != nil {
		return headersCommitted, writeErr
	}
	if flusher != nil {
		flusher.Flush()
	}
	return headersCommitted, nil
}
