package cost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeLiteLLMPayload(t *testing.T, modelCount int, pricePerToken float64) []byte {
	t.Helper()
	m := make(map[string]map[string]any, modelCount+1)
	m["sample_spec"] = map[string]any{
		"max_tokens": "integer",
	}
	for i := 0; i < modelCount; i++ {
		name := fmt.Sprintf("remote-sync-model-%03d", i)
		m[name] = map[string]any{
			"litellm_provider":      "openai",
			"input_cost_per_token":  pricePerToken,
			"output_cost_per_token": pricePerToken * 2,
			"max_input_tokens":      256000,
			"max_output_tokens":     16384,
		}
	}
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	return raw
}

func TestRemotePricingSyncer_SSRFBlocking(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)

	blockedURLs := []string{
		"http://127.0.0.1:8080/prices.json",
		"http://localhost/prices.json",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/prices.json",
		"http://192.168.1.10/prices.json",
		"http://[::1]/prices.json",
		"http://metadata.google.internal/computeMetadata/v1/",
		"file:///etc/passwd",
		"https://user:pass@example.com/prices.json",
	}

	for _, u := range blockedURLs {
		t.Run(u, func(t *testing.T) {
			syncer, err := NewRemotePricingSyncer(RemoteSyncConfig{
				Enabled:              true,
				URL:                  u,
				AllowPrivateNetworks: false,
			})
			assert.ErrorIs(t, err, ErrBlockedRemoteURL)
			assert.Nil(t, syncer)
		})
	}
}

func TestRemotePricingSyncer_ConditionalGETAtomicSwapAndDiskSnapshot(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)

	var (
		mu          sync.Mutex
		etag        = `"v1-abc"`
		lastMod     = "Wed, 11 Dec 2026 08:00:00 GMT"
		payload     = makeLiteLLMPayload(t, 10, 0.000003) // $3 / 1M input
		seenIfNone  string
		seenIfSince string
		hitCount    atomic.Int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		mu.Lock()
		curETag := etag
		curLastMod := lastMod
		curPayload := payload
		seenIfNone = r.Header.Get("If-None-Match")
		seenIfSince = r.Header.Get("If-Modified-Since")
		mu.Unlock()

		if r.Header.Get("If-None-Match") == curETag || r.Header.Get("If-Modified-Since") == curLastMod {
			w.Header().Set("ETag", curETag)
			w.Header().Set("Last-Modified", curLastMod)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", curETag)
		w.Header().Set("Last-Modified", curLastMod)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(curPayload)
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "nested", "pricing-cache.json")
	syncer, err := NewRemotePricingSyncer(RemoteSyncConfig{
		Enabled:              true,
		URL:                  srv.URL,
		Timeout:              5 * time.Second,
		MinModels:            5,
		MaxShrinkRatio:       0.50,
		AllowPrivateNetworks: true,
		CachePath:            cachePath,
	})
	require.NoError(t, err)

	// 1. Initial sync succeeds, swaps catalog, persists atomic disk snapshot.
	require.NoError(t, syncer.SyncNow(context.Background()))

	p, err := GetModelPricing("remote-sync-model-000")
	require.NoError(t, err)
	assert.InDelta(t, 3.0, p.InputTokenPrice, 1e-6)
	assert.InDelta(t, 6.0, p.OutputTokenPrice, 1e-6)
	assert.Equal(t, 256000, p.ContextWindow)

	st := syncer.Status()
	assert.Equal(t, `"v1-abc"`, st.ETag)
	assert.Equal(t, "Wed, 11 Dec 2026 08:00:00 GMT", st.LastModified)
	assert.Equal(t, 10, st.ModelCount)
	assert.Equal(t, int64(1), st.SyncCount)
	assert.Equal(t, int64(0), st.NotModifiedCount)
	assert.Empty(t, st.LastError)
	assert.False(t, st.LastSyncTime.IsZero())

	// Disk snapshot written cleanly with no leftover temp files.
	//nolint:gosec // G304: reading test temp snapshot file
	savedBytes, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	assert.Equal(t, payload, savedBytes)
	dirEntries, err := os.ReadDir(filepath.Dir(cachePath))
	require.NoError(t, err)
	assert.Len(t, dirEntries, 1)

	// 2. Second sync sends conditional GET headers and receives 304 Not Modified.
	require.NoError(t, syncer.SyncNow(context.Background()))
	mu.Lock()
	assert.Equal(t, `"v1-abc"`, seenIfNone)
	assert.Equal(t, "Wed, 11 Dec 2026 08:00:00 GMT", seenIfSince)
	mu.Unlock()

	st2 := syncer.Status()
	assert.Equal(t, int64(1), st2.SyncCount)
	assert.Equal(t, int64(1), st2.NotModifiedCount)
	assert.Empty(t, st2.LastError)

	// 3. Reset default catalog and verify LoadCachedSnapshot restores verified snapshot.
	ResetDefaultCatalog()
	_, err = GetModelPricing("remote-sync-model-000")
	assert.Error(t, err)

	syncerFromDisk, err := NewRemotePricingSyncer(RemoteSyncConfig{
		URL:                  srv.URL,
		MinModels:            5,
		AllowPrivateNetworks: true,
		CachePath:            cachePath,
	})
	require.NoError(t, err)
	require.NoError(t, syncerFromDisk.LoadCachedSnapshot())

	pDisk, err := GetModelPricing("remote-sync-model-000")
	require.NoError(t, err)
	assert.InDelta(t, 3.0, pDisk.InputTokenPrice, 1e-6)
}

func TestRemotePricingSyncer_AntiShrinkageAndMinModelsGuard(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)

	var (
		mu      sync.Mutex
		payload = makeLiteLLMPayload(t, 20, 0.000005)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		p := payload
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(p)
	}))
	defer srv.Close()

	syncer, err := NewRemotePricingSyncer(RemoteSyncConfig{
		Enabled:              true,
		URL:                  srv.URL,
		MinModels:            5,
		MaxShrinkRatio:       0.50,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	// Baseline sync with 20 models succeeds.
	require.NoError(t, syncer.SyncNow(context.Background()))
	assert.Equal(t, 20, syncer.Status().ModelCount)

	// Sudden drop to 8 models (60% shrink > 50% MaxShrinkRatio) is rejected and active catalog is preserved!
	mu.Lock()
	payload = makeLiteLLMPayload(t, 8, 0.000099)
	mu.Unlock()

	err = syncer.SyncNow(context.Background())
	require.ErrorIs(t, err, ErrPricingShrinkage)
	assert.Contains(t, syncer.Status().LastError, "shrank")
	assert.Equal(t, 20, syncer.Status().ModelCount)

	// Active catalog still has the previous verified pricing ($5/1M, NOT $99/1M).
	p, err := GetModelPricing("remote-sync-model-000")
	require.NoError(t, err)
	assert.InDelta(t, 5.0, p.InputTokenPrice, 1e-6)

	// Drop below MinModels (3 < 5) is also rejected.
	mu.Lock()
	payload = makeLiteLLMPayload(t, 3, 0.000001)
	mu.Unlock()

	err = syncer.SyncNow(context.Background())
	require.ErrorIs(t, err, ErrPricingShrinkage)

	// Acceptable refresh (12 models: 40% shrink <= 50% MaxShrinkRatio) succeeds.
	mu.Lock()
	payload = makeLiteLLMPayload(t, 12, 0.000007)
	mu.Unlock()

	require.NoError(t, syncer.SyncNow(context.Background()))
	assert.Equal(t, 12, syncer.Status().ModelCount)
	pNew, err := GetModelPricing("remote-sync-model-000")
	require.NoError(t, err)
	assert.InDelta(t, 7.0, pNew.InputTokenPrice, 1e-6)
}

func TestRemotePricingSyncer_BackgroundStartAndGracefulStop(t *testing.T) {
	t.Cleanup(ResetDefaultCatalog)

	var hits atomic.Int64
	payload := makeLiteLLMPayload(t, 6, 0.000002)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	syncer, err := NewRemotePricingSyncer(RemoteSyncConfig{
		Enabled:              true,
		URL:                  srv.URL,
		Interval:             25 * time.Millisecond,
		Timeout:              2 * time.Second,
		MinModels:            3,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	syncer.Start(ctx)
	syncer.Start(ctx) // idempotent
	assert.True(t, syncer.Status().Running)

	require.Eventually(t, func() bool {
		return hits.Load() >= 2 && syncer.Status().SyncCount >= 2
	}, 2*time.Second, 10*time.Millisecond)

	syncer.Stop()
	syncer.Stop() // idempotent
	assert.False(t, syncer.Status().Running)
}
