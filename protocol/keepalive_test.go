package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncRecorder struct {
	mu           sync.Mutex
	header       http.Header
	statusCode   int
	buf          bytes.Buffer
	writes       []string
	flushCount   int
	writeErr     error
	writeDelay   time.Duration
	onWriteStart func()
}

func newSyncRecorder() *syncRecorder {
	return &syncRecorder{
		header: make(http.Header),
	}
}

func (r *syncRecorder) Header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.header
}

func (r *syncRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.statusCode == 0 {
		r.statusCode = code
	}
}

func (r *syncRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	cb := r.onWriteStart
	delay := r.writeDelay
	r.mu.Unlock()

	if cb != nil {
		cb()
	}
	if delay > 0 {
		time.Sleep(delay)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return 0, r.writeErr
	}
	if r.statusCode == 0 {
		r.statusCode = http.StatusOK
	}
	r.buf.Write(p)
	r.writes = append(r.writes, string(p))
	return len(p), nil
}

func (r *syncRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushCount++
}

func (r *syncRecorder) snapshot() (string, []string, int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]string, len(r.writes))
	copy(cp, r.writes)
	return r.buf.String(), cp, r.flushCount, r.statusCode
}

func TestKeepaliveWriterEmitsOnIdleAndResetsOnWrite(t *testing.T) {
	rec := newSyncRecorder()
	kw := NewKeepaliveWriter(rec, rec, 25*time.Millisecond)

	// Wait long enough for at least 2 idle keepalives.
	require.Eventually(t, func() bool {
		return kw.KeepalivesSent() >= 2
	}, time.Second, 10*time.Millisecond)

	// Write a real SSE frame and flush.
	frame := "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
	n, err := kw.WriteFrame([]byte(frame))
	require.NoError(t, err)
	assert.Equal(t, len(frame), n)

	require.NoError(t, kw.Close())
	// Close must be idempotent.
	require.NoError(t, kw.Close())

	body, writes, flushes, _ := rec.snapshot()
	assert.GreaterOrEqual(t, flushes, 3)
	assert.Contains(t, body, DefaultKeepaliveComment)
	assert.Contains(t, body, frame)

	// Verify no keepalive frame was ever interleaved inside the real SSE frame.
	foundRealFrame := false
	for _, w := range writes {
		if w == frame {
			foundRealFrame = true
		} else {
			assert.Equal(t, DefaultKeepaliveComment, w)
		}
	}
	assert.True(t, foundRealFrame)
}

func TestKeepaliveWriterActiveTrafficSuppressesKeepalives(t *testing.T) {
	rec := newSyncRecorder()
	kw := NewKeepaliveWriter(rec, rec, 80*time.Millisecond)
	defer func() { _ = kw.Close() }()

	// Write every 15ms for 150ms -- timer should keep resetting so 0 keepalives fire.
	for i := 0; i < 10; i++ {
		_, err := kw.WriteFrame([]byte("data: chunk\n\n"))
		require.NoError(t, err)
		time.Sleep(15 * time.Millisecond)
	}
	require.NoError(t, kw.Close())
	assert.Equal(t, int64(0), kw.KeepalivesSent())
}

func TestKeepaliveWriterNeverInterleavesUnderConcurrency(t *testing.T) {
	rec := newSyncRecorder()
	rec.writeDelay = 2 * time.Millisecond

	kw := NewKeepaliveWriterWithConfig(rec, rec, KeepaliveConfig{
		Interval: 5 * time.Millisecond,
		Comment:  "ping",
	})

	var wg sync.WaitGroup
	const numFrames = 30
	frame := "event: delta\ndata: {\"text\":\"complete-atomic-frame\"}\n\n"
	for i := 0; i < numFrames; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := kw.WriteFrame([]byte(frame))
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	require.NoError(t, kw.Close())

	_, writes, flushes, _ := rec.snapshot()
	assert.GreaterOrEqual(t, flushes, numFrames)
	realCount := 0
	for _, w := range writes {
		if w == frame {
			realCount++
		} else {
			assert.Equal(t, ": ping\n\n", w)
		}
	}
	assert.Equal(t, numFrames, realCount)
}

func TestKeepaliveWriterDisabledAndZeroGoroutineLeak(t *testing.T) {
	rec := newSyncRecorder()
	kw := NewKeepaliveWriter(rec, rec, 0)
	_, err := kw.Write([]byte("data: ok\n\n"))
	require.NoError(t, err)
	kw.Flush()
	require.NoError(t, kw.Close())
	assert.Equal(t, int64(0), kw.KeepalivesSent())

	// After closing writes must fail cleanly.
	_, err = kw.Write([]byte("after-close"))
	assert.Error(t, err)

	// Spawn & close many active keepalive writers and ensure goroutine count settles.
	base := runtime.NumGoroutine()
	for i := 0; i < 40; i++ {
		w := NewKeepaliveWriter(newSyncRecorder(), nil, 10*time.Millisecond)
		require.NoError(t, w.Close())
	}
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= base+5
	}, time.Second, 10*time.Millisecond)
}

func TestKeepaliveWriterStopsOnWriteError(t *testing.T) {
	rec := newSyncRecorder()
	rec.writeErr = errors.New("broken pipe")
	var attempts atomic.Int32
	rec.onWriteStart = func() { attempts.Add(1) }

	kw := NewKeepaliveWriter(rec, rec, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return attempts.Load() >= 1
	}, time.Second, 5*time.Millisecond)
	// Give extra intervals to prove goroutine exited after first write failure.
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(1), attempts.Load())
	require.NoError(t, kw.Close())
}

func TestWriteNonStreamKeepaliveValidJSONAfterWhitespace(t *testing.T) {
	rec := newSyncRecorder()
	committed, err := WriteNonStreamKeepalive(context.Background(), rec, rec, 15*time.Millisecond, func(_ context.Context) ([]byte, error) {
		time.Sleep(60 * time.Millisecond)
		return []byte(`{"id":"chatcmpl-123","object":"chat.completion","choices":[{"message":{"content":"done"}}]}`), nil
	})
	require.NoError(t, err)
	assert.True(t, committed)

	body, writes, flushes, status := rec.snapshot()
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.GreaterOrEqual(t, flushes, 2)
	assert.GreaterOrEqual(t, len(writes), 2)
	assert.True(t, strings.HasPrefix(body, "\n"), "expected leading RFC 8259 whitespace keepalive")

	// Crucially, the combined wire body MUST parse as valid JSON!
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &parsed))
	assert.Equal(t, "chatcmpl-123", parsed["id"])
}

func TestWriteNonStreamKeepaliveFastErrorDoesNotCommitHeaders(t *testing.T) {
	rec := newSyncRecorder()
	sentinel := errors.New("upstream 503")
	committed, err := WriteNonStreamKeepalive(context.Background(), rec, rec, 200*time.Millisecond, func(_ context.Context) ([]byte, error) {
		return nil, sentinel
	})
	assert.ErrorIs(t, err, sentinel)
	assert.False(t, committed)

	body, _, _, status := rec.snapshot()
	assert.Equal(t, 0, status)
	assert.Empty(t, body)
}

func TestWriteNonStreamKeepaliveSlowErrorReportsCommitted(t *testing.T) {
	rec := newSyncRecorder()
	sentinel := errors.New("mid-turn failure")
	committed, err := WriteNonStreamKeepalive(context.Background(), rec, rec, 10*time.Millisecond, func(_ context.Context) ([]byte, error) {
		time.Sleep(45 * time.Millisecond)
		return nil, sentinel
	})
	assert.ErrorIs(t, err, sentinel)
	assert.True(t, committed)

	body, _, _, status := rec.snapshot()
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, "\n")
}
