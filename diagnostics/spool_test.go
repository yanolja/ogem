package diagnostics

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestSpoolRedactionPermissionsAndPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	spool, err := NewRequestSpool(SpoolConfig{
		Enabled: true,
		Dir:     dir,
	})
	require.NoError(t, err)
	assert.True(t, spool.Enabled())

	// Error-only default skips 200 OK without error.
	assert.False(t, spool.ShouldCapture(http.StatusOK, nil))
	assert.True(t, spool.ShouldCapture(http.StatusTooManyRequests, nil))
	require.NoError(t, spool.RecordError(&WireRecord{
		RequestID:  "ok-ignored",
		Method:     http.MethodPost,
		Path:       "/v1/chat/completions",
		StatusCode: http.StatusOK,
	}))
	_, err = spool.Get("ok-ignored")
	assert.ErrorIs(t, err, ErrRecordNotFound)

	origHeaders := http.Header{
		"Authorization":       []string{"Bearer sk-proj-supersecret1234567890"},
		"X-Api-Key":           []string{"ant-key-secret"},
		"Api-Key":             []string{"azure-secret"},
		"Cookie":              []string{"session=secretcookie"},
		"Set-Cookie":          []string{"sid=respsecret"},
		"Proxy-Authorization": []string{"Basic dXNlcjpwYXNzMTIzNA=="},
		"X-Goog-Api-Key":      []string{"AIzaSyDummySecretKey1234567890abcdef"},
		"X-Trace-Note":        []string{"auth used Bearer my-inline-token-xyz"},
		"Content-Type":        []string{"application/json"},
	}

	rec := &WireRecord{
		RequestID:       "req-err-1",
		Method:          http.MethodPost,
		Path:            "/v1beta/models/gemini:generateContent?key=AIzaSyDummySecretKey1234567890abcdef&alt=sse",
		Provider:        "vertex",
		Model:           "gemini-2.5-pro",
		StatusCode:      http.StatusServiceUnavailable,
		LatencyMs:       412,
		RequestHeaders:  origHeaders,
		RequestBody:     `{"api_key":"secret-in-json","prompt":"leak sk-ant-api03-abcdef1234567890 and Bearer tok12345"}`,
		ResponseHeaders: http.Header{"Set-Cookie": []string{"s=1"}, "X-Request-Id": []string{"up_99"}},
		ResponseBody:    `{"error":"overloaded with key sk-1234567890abcdefghij"}`,
		Error:           "upstream failed: Authorization Bearer verysecrettoken99",
	}

	require.NoError(t, spool.RecordError(rec))

	// Original caller headers must NEVER be mutated.
	assert.Equal(t, "Bearer sk-proj-supersecret1234567890", origHeaders.Get("Authorization"))

	// Check raw file on disk: 0600 permissions & ZERO leaked secret substrings!
	diskFile := filepath.Join(dir, safeSpoolFilename("req-err-1"))
	info, err := os.Stat(diskFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	//nolint:gosec // G304: reading test temp spool file
	rawDisk, err := os.ReadFile(diskFile)
	require.NoError(t, err)
	diskStr := string(rawDisk)
	for _, secret := range []string{
		"sk-proj-supersecret1234567890",
		"ant-key-secret",
		"azure-secret",
		"secretcookie",
		"respsecret",
		"dXNlcjpwYXNzMTIzNA==",
		"AIzaSyDummySecretKey1234567890abcdef",
		"my-inline-token-xyz",
		"secret-in-json",
		"sk-ant-api03-abcdef1234567890",
		"tok12345",
		"sk-1234567890abcdefghij",
		"verysecrettoken99",
	} {
		assert.NotContains(t, diskStr, secret, "secret %q must never touch disk", secret)
	}

	// Verify Get returns sanitized record cleanly.
	got, err := spool.Get("req-err-1")
	require.NoError(t, err)
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("Authorization"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("X-Api-Key"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("Api-Key"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("Cookie"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("Set-Cookie"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("Proxy-Authorization"))
	assert.Equal(t, RedactedValue, got.RequestHeaders.Get("X-Goog-Api-Key"))
	assert.Equal(t, "application/json", got.RequestHeaders.Get("Content-Type"))
	assert.Equal(t, RedactedValue, got.ResponseHeaders.Get("Set-Cookie"))
	assert.Equal(t, "up_99", got.ResponseHeaders.Get("X-Request-Id"))
	assert.Contains(t, got.Path, "key=[REDACTED]&alt=sse")

	// Restart recovery: a new RequestSpool pointed at the same Dir recovers the index!
	reloaded, err := NewRequestSpool(SpoolConfig{Enabled: true, Dir: dir})
	require.NoError(t, err)
	assert.Equal(t, 1, reloaded.Stats().Entries)
	got2, err := reloaded.Get("req-err-1")
	require.NoError(t, err)
	assert.Equal(t, "gemini-2.5-pro", got2.Model)
}

func TestRequestSpoolPathTraversalProofAndTruncation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	spool, err := NewRequestSpool(SpoolConfig{
		Enabled:      true,
		Dir:          dir,
		MaxBodyBytes: 128,
		CaptureAll:   true,
	})
	require.NoError(t, err)

	// Path-traversal attempt in RequestID must safely stay confined to Dir.
	maliciousID := "../../etc/passwd"
	hugeBody := strings.Repeat("A", 500) + " Bearer secret_token_tail"
	require.NoError(t, spool.RecordError(&WireRecord{
		RequestID:   maliciousID,
		StatusCode:  http.StatusBadGateway,
		RequestBody: hugeBody,
	}))

	got, err := spool.Get(maliciousID)
	require.NoError(t, err)
	assert.Equal(t, maliciousID, got.RequestID)
	assert.True(t, got.Truncated)
	assert.LessOrEqual(t, len(got.RequestBody), 128)
	assert.True(t, strings.HasSuffix(got.RequestBody, truncatedSuffix))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestRequestSpoolLRUEvictionDiskQuotaAndTTL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	spool, err := NewRequestSpool(SpoolConfig{
		Enabled:    true,
		Dir:        dir,
		MaxEntries: 3,
		Retention:  1 * time.Hour,
	})
	require.NoError(t, err)
	spool.nowFunc = func() time.Time { return now }

	// Record 3 entries: r1, r2, r3
	for i := 1; i <= 3; i++ {
		require.NoError(t, spool.RecordError(&WireRecord{
			RequestID:  fmt.Sprintf("r%d", i),
			Timestamp:  now.Add(time.Duration(i) * time.Second),
			StatusCode: 500 + i,
			Error:      "err",
		}))
	}

	// Touch r1 via Get so r2 becomes the least-recently-used entry!
	_, err = spool.Get("r1")
	require.NoError(t, err)

	// Insert r4 -> r2 should be evicted, while r1, r3, r4 remain!
	require.NoError(t, spool.RecordError(&WireRecord{
		RequestID:  "r4",
		Timestamp:  now.Add(4 * time.Second),
		StatusCode: 504,
		Error:      "err",
	}))

	_, err = spool.Get("r2")
	assert.ErrorIs(t, err, ErrRecordNotFound)
	_, err = spool.Get("r1")
	require.NoError(t, err)
	_, err = spool.Get("r3")
	require.NoError(t, err)
	_, err = spool.Get("r4")
	require.NoError(t, err)

	// List newest-first + statusFilter + limit
	all := spool.List(0, 0)
	require.Len(t, all, 3)
	assert.Equal(t, "r4", all[0].RequestID)
	assert.Equal(t, "r3", all[1].RequestID)
	assert.Equal(t, "r1", all[2].RequestID)

	filtered := spool.List(10, 503)
	require.Len(t, filtered, 1)
	assert.Equal(t, "r3", filtered[0].RequestID)

	limited := spool.List(2, 0)
	require.Len(t, limited, 2)

	// Delete & Clear
	require.NoError(t, spool.Delete("r3"))
	assert.ErrorIs(t, spool.Delete("r3"), ErrRecordNotFound)
	assert.Len(t, spool.List(0, 0), 2)

	// Advance clock past TTL -> Prune removes remaining entries from index and disk.
	now = now.Add(2 * time.Hour)
	pruned := spool.Prune()
	assert.Equal(t, 2, pruned)
	assert.Empty(t, spool.List(0, 0))

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, files)

	// Disk byte quota eviction test
	quotaDir := filepath.Join(t.TempDir(), "quota")
	quotaSpool, err := NewRequestSpool(SpoolConfig{
		Enabled:      true,
		Dir:          quotaDir,
		MaxEntries:   100,
		MaxDiskBytes: 1500, // holds ~2 small records
	})
	require.NoError(t, err)
	for i := 0; i < 6; i++ {
		require.NoError(t, quotaSpool.RecordError(&WireRecord{
			RequestID:   fmt.Sprintf("q-%d", i),
			StatusCode:  500,
			RequestBody: strings.Repeat("x", 500),
		}))
	}
	assert.LessOrEqual(t, quotaSpool.Stats().DiskBytes, int64(1500))
	assert.Less(t, quotaSpool.Stats().Entries, 6)

	require.NoError(t, quotaSpool.Clear())
	assert.Equal(t, 0, quotaSpool.Stats().Entries)
	assert.Equal(t, int64(0), quotaSpool.Stats().DiskBytes)
}

func TestRequestSpoolConcurrentRaceSafety(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "race")
	spool, err := NewRequestSpool(SpoolConfig{
		Enabled:    true,
		Dir:        dir,
		MaxEntries: 25,
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				id := fmt.Sprintf("w%d-r%d", worker, i)
				_ = spool.RecordError(&WireRecord{
					RequestID:   id,
					StatusCode:  502,
					RequestBody: `{"msg":"hello"}`,
				})
				_, _ = spool.Get(id)
				_ = spool.List(5, 502)
			}
		}(g)
	}
	wg.Wait()
	assert.LessOrEqual(t, spool.Stats().Entries, 25)
}

func TestRequestSpoolDisabledAndInvalidConfig(t *testing.T) {
	disabled, err := NewRequestSpool(SpoolConfig{Enabled: false})
	require.NoError(t, err)
	assert.False(t, disabled.Enabled())
	assert.NoError(t, disabled.RecordError(&WireRecord{RequestID: "x", StatusCode: 500}))
	assert.Nil(t, disabled.List(10, 0))
	_, err = disabled.Get("x")
	assert.ErrorIs(t, err, ErrRecordNotFound)

	_, err = NewRequestSpool(SpoolConfig{Enabled: true, Dir: ""})
	assert.ErrorIs(t, err, ErrInvalidSpoolConfig)
}
