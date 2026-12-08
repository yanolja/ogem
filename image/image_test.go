package image

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Minimal valid 1x1 PNG bytes.
var validPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestIsBlockedAddr(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.10",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"100.64.0.1",
		"100.100.100.200",
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"fe80::1",
		"fc00::1",
		"fd00:ec2::254",
		"224.0.0.1",
		"ff02::1",
		"64:ff9b::169.254.169.254",
		"203.0.113.5",
	}
	for _, s := range blocked {
		addr := netip.MustParseAddr(s)
		assert.True(t, isBlockedAddr(addr), "expected %s to be blocked", s)
	}

	allowed := []string{
		"8.8.8.8",
		"1.1.1.1",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, s := range allowed {
		addr := netip.MustParseAddr(s)
		assert.False(t, isBlockedAddr(addr), "expected %s to be allowed", s)
	}
}

func TestDownloader_DefaultPolicyBlocksSSRF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer srv.Close()

	d := NewDownloader(nil)

	blockedURLs := []string{
		srv.URL,
		"http://127.0.0.1/secret",
		"https://127.0.0.1/secret",
		"https://[::1]/secret",
		"https://169.254.169.254/latest/meta-data/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://localhost/admin/api/keys",
		"https://10.0.0.1/internal",
		"https://192.168.1.1/router",
		"http://example.com/image.png", // non-HTTPS blocked by default
		"file:///etc/passwd",
		"https://user:pass@example.com/image.png",
	}

	for _, u := range blockedURLs {
		_, err := d.ProcessImageURL(context.Background(), u)
		require.Error(t, err, "URL %q must be rejected", u)
		assert.ErrorIs(t, err, ErrBlockedURL, "URL %q should fail with ErrBlockedURL", u)
	}
}

func TestDownloader_BlocksLoopbackEvenWithHTTPSAndDialControl(t *testing.T) {
	// Even with HTTPS TLS test server on 127.0.0.1, default policy blocks loopback both at URL and dialer layer.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer tlsSrv.Close()

	d := NewDownloader(nil)
	_, err := d.ProcessImageURL(context.Background(), tlsSrv.URL)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedURL)
}

func TestDownloader_EnforcesContentTypeAndSniffing(t *testing.T) {
	testPolicy := Policy{
		Scheme:   SchemeHTTPAndHTTPS,
		Network:  NetworkAllowPrivate,
		MaxBytes: 1024,
	}

	t.Run("accepts valid raster image", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png; charset=binary")
			_, _ = w.Write(validPNG)
		}))
		defer srv.Close()

		d := NewDownloaderWithPolicy(nil, testPolicy)
		img, err := d.ProcessImageURL(context.Background(), srv.URL)
		require.NoError(t, err)
		assert.Equal(t, "image/png", img.MimeType)
		assert.Equal(t, validPNG, img.Data)
	})

	t.Run("rejects non-image Content-Type and SVG", func(t *testing.T) {
		for _, ct := range []string{"application/json", "text/html", "text/plain", "image/svg+xml", ""} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				_, _ = w.Write([]byte(`{"secret":"token"}`))
			}))

			d := NewDownloaderWithPolicy(nil, testPolicy)
			_, err := d.ProcessImageURL(context.Background(), srv.URL)
			srv.Close()
			require.Error(t, err, "Content-Type %q must be rejected", ct)
			assert.ErrorIs(t, err, ErrUnsupportedMediaType)
		}
	})

	t.Run("rejects HTML/JSON/arbitrary binary body spoofed with image/png header", func(t *testing.T) {
		bodies := [][]byte{
			[]byte("<html><body>internal dashboard</body></html>"),
			{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}, // ELF binary
		}
		for _, body := range bodies {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(body)
			}))

			d := NewDownloaderWithPolicy(nil, testPolicy)
			_, err := d.ProcessImageURL(context.Background(), srv.URL)
			srv.Close()
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUnsupportedMediaType)
		}
	})
}

func TestSafeDialControl(t *testing.T) {
	assert.ErrorIs(t, safeDialControl("tcp4", "169.254.169.254:80", nil), ErrBlockedURL)
	assert.ErrorIs(t, safeDialControl("tcp4", "127.0.0.1:8080", nil), ErrBlockedURL)
	assert.ErrorIs(t, safeDialControl("tcp6", "[::ffff:127.0.0.1]:443", nil), ErrBlockedURL)
	assert.ErrorIs(t, safeDialControl("tcp4", "10.0.0.5:443", nil), ErrBlockedURL)
	assert.NoError(t, safeDialControl("tcp4", "93.184.216.34:443", nil))
}

func TestDownloader_EnforcesSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		// Stream more than MaxBytes without setting Content-Length (chunked)
		payload := append(append([]byte{}, validPNG...), bytes.Repeat([]byte{0x00}, 2048)...)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	d := NewDownloaderWithPolicy(nil, Policy{
		Scheme:   SchemeHTTPAndHTTPS,
		Network:  NetworkAllowPrivate,
		MaxBytes: 512,
	})

	_, err := d.ProcessImageURL(context.Background(), srv.URL)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrImageTooLarge)
}

func TestDownloader_EnforcesRedirectPolicy(t *testing.T) {
	// Redirect target on forbidden scheme/host must be blocked by CheckRedirect.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	// Allow HTTP + private on first hop? Even better: test redirect loop limit & scheme downgrade!
	d := NewDownloaderWithPolicy(nil, Policy{
		Scheme:       SchemeHTTPAndHTTPS,
		Network:      NetworkAllowPrivate,
		MaxRedirects: 2,
	})

	var hopCount int
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hopCount++
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer loopSrv.Close()

	_, err := d.ProcessImageURL(context.Background(), loopSrv.URL)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedURL)
	assert.LessOrEqual(t, hopCount, 3)

	// Redirect to non-HTTP scheme (file://) rejected
	fileRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer fileRedirSrv.Close()

	_, err = d.ProcessImageURL(context.Background(), fileRedirSrv.URL)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedURL)
}

func TestDownloader_DataURLValidationAndBounds(t *testing.T) {
	d := NewDownloaderWithPolicy(nil, Policy{MaxBytes: 128})

	t.Run("accepts valid raster data URL within limit", func(t *testing.T) {
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(validPNG)
		img, err := d.ProcessImageURL(context.Background(), dataURL)
		require.NoError(t, err)
		assert.Equal(t, "image/png", img.MimeType)
		assert.Equal(t, validPNG, img.Data)
	})

	t.Run("rejects non-image data URL", func(t *testing.T) {
		_, err := d.ProcessImageURL(context.Background(), "data:text/html;base64,PGgxPmhpPC9oMT4=")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUnsupportedMediaType)
	})

	t.Run("rejects oversized data URL", func(t *testing.T) {
		big := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x41}, 256))
		_, err := d.ProcessImageURL(context.Background(), "data:image/png;base64,"+big)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrImageTooLarge)
	})
}

type ttlCacheEntry struct {
	data      []byte
	expiresAt time.Time
}

type ttlMemoryCache struct {
	mu      sync.Mutex
	entries map[string]ttlCacheEntry
	lastTTL time.Duration
	nowFunc func() time.Time
}

func newTTLMemoryCache(nowFunc func() time.Time) *ttlMemoryCache {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &ttlMemoryCache{
		entries: make(map[string]ttlCacheEntry),
		nowFunc: nowFunc,
	}
}

func (c *ttlMemoryCache) Get(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, errors.New("cache miss")
	}
	if !c.nowFunc().Before(entry.expiresAt) {
		delete(c.entries, key)
		return nil, errors.New("cache expired")
	}
	return append([]byte(nil), entry.data...), nil
}

func (c *ttlMemoryCache) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastTTL = ttl
	c.entries[key] = ttlCacheEntry{
		data:      append([]byte(nil), value...),
		expiresAt: c.nowFunc().Add(ttl),
	}
	return nil
}

func TestPolicyDefaultsAndZeroValue(t *testing.T) {
	zero := (Policy{}).normalized()
	def := DefaultPolicy()

	assert.Equal(t, SchemeHTTPSOnly, zero.Scheme)
	assert.Equal(t, NetworkPublicOnly, zero.Network)
	assert.Equal(t, DefaultMaxImageBytes, zero.MaxBytes)
	assert.Equal(t, DefaultMaxRedirects, zero.MaxRedirects)
	assert.Equal(t, DefaultFetchTimeout, zero.Timeout)
	assert.Equal(t, DefaultCacheTTL, zero.CacheTTL)
	assert.Equal(t, def, zero)

	neg := (Policy{Timeout: -5 * time.Second, CacheTTL: -1 * time.Minute}).normalized()
	assert.Equal(t, DefaultFetchTimeout, neg.Timeout)
	assert.Equal(t, DefaultCacheTTL, neg.CacheTTL)
}

func TestDownloader_CustomShortTimeoutAbortsSlowServer(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	d := NewDownloaderWithPolicy(nil, Policy{
		Scheme:  SchemeHTTPAndHTTPS,
		Network: NetworkAllowPrivate,
		Timeout: 50 * time.Millisecond,
	})

	start := time.Now()
	_, err := d.ProcessImageURL(context.Background(), srv.URL)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to download image")
	assert.Less(t, elapsed, 2*time.Second)
}

func TestDownloader_CustomCacheTTLAndDefaultCacheTTL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer srv.Close()

	t.Run("custom short CacheTTL expires cached entries cleanly", func(t *testing.T) {
		hits.Store(0)
		now := time.Unix(1_700_000_000, 0)
		cache := newTTLMemoryCache(func() time.Time { return now })

		d := NewDownloaderWithPolicy(cache, Policy{
			Scheme:   SchemeHTTPAndHTTPS,
			Network:  NetworkAllowPrivate,
			CacheTTL: 5 * time.Second,
		})

		// First fetch populates cache.
		img1, err := d.ProcessImageURL(context.Background(), srv.URL)
		require.NoError(t, err)
		assert.Equal(t, validPNG, img1.Data)
		assert.Equal(t, int32(1), hits.Load())
		assert.Equal(t, 5*time.Second, cache.lastTTL)

		// Second fetch within TTL serves from cache without hitting upstream.
		now = now.Add(3 * time.Second)
		img2, err := d.ProcessImageURL(context.Background(), srv.URL)
		require.NoError(t, err)
		assert.Equal(t, validPNG, img2.Data)
		assert.Equal(t, int32(1), hits.Load())

		// Third fetch after TTL expires re-fetches from upstream.
		now = now.Add(3 * time.Second)
		img3, err := d.ProcessImageURL(context.Background(), srv.URL)
		require.NoError(t, err)
		assert.Equal(t, validPNG, img3.Data)
		assert.Equal(t, int32(2), hits.Load())
	})

	t.Run("zero CacheTTL falls back to DefaultCacheTTL", func(t *testing.T) {
		hits.Store(0)
		cache := newTTLMemoryCache(nil)

		d := NewDownloaderWithPolicy(cache, Policy{
			Scheme:  SchemeHTTPAndHTTPS,
			Network: NetworkAllowPrivate,
		})

		_, err := d.ProcessImageURL(context.Background(), srv.URL)
		require.NoError(t, err)
		assert.Equal(t, DefaultCacheTTL, cache.lastTTL)
	})
}

func TestConvertToBase64DataURL(t *testing.T) {
	got := ConvertToBase64DataURL(&ImageData{
		Data:     validPNG,
		MimeType: "image/png",
		Size:     int64(len(validPNG)),
	})
	assert.Equal(t, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(validPNG), got)
}

func TestRequestImageBudget_Cached20MiBAndCountLimits(t *testing.T) {
	t.Run("3 cached 20 MiB images exceed 40 MiB request budget", func(t *testing.T) {
		const twentyMiB = 20 << 20
		// Construct a valid PNG payload of exactly 20 MiB.
		bigPNG := make([]byte, twentyMiB)
		copy(bigPNG, validPNG)

		var upstreamHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bigPNG)
		}))
		defer srv.Close()

		cache := newTTLMemoryCache(nil)
		d := NewDownloaderWithPolicy(cache, Policy{
			Scheme:   SchemeHTTPAndHTTPS,
			Network:  NetworkAllowPrivate,
			MaxBytes: DefaultMaxImageBytes, // 20 MiB per image
		})

		// Warm cache with 1 fetch (no budget attached during cache warm).
		warmImg, err := d.Download(context.Background(), srv.URL+"/photo.png")
		require.NoError(t, err)
		assert.Equal(t, int64(twentyMiB), warmImg.Size)
		assert.Equal(t, int32(1), upstreamHits.Load())

		// Attach default 40 MiB / 16-image budget to a single inbound request.
		reqCtx := WithBudget(context.Background(), d.NewRequestBudget())

		// 1st cached 20 MiB image -> 20 MiB / 40 MiB used (OK, cache hit).
		img1, err := d.Download(reqCtx, srv.URL+"/photo.png")
		require.NoError(t, err)
		assert.Equal(t, int64(twentyMiB), img1.Size)

		// 2nd cached 20 MiB image -> 40 MiB / 40 MiB used (OK, cache hit).
		img2, err := d.Download(reqCtx, srv.URL+"/photo.png")
		require.NoError(t, err)
		assert.Equal(t, int64(twentyMiB), img2.Size)

		// 3rd cached 20 MiB image -> 60 MiB > 40 MiB -> MUST fail closed with ErrImageBudgetExceeded!
		_, err = d.Download(reqCtx, srv.URL+"/photo.png")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrImageBudgetExceeded)
		// Prove all 3 were served from cache without hitting upstream again.
		assert.Equal(t, int32(1), upstreamHits.Load())
	})

	t.Run("17 small images exceed default 16-image count limit", func(t *testing.T) {
		var upstreamHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		}))
		defer srv.Close()

		d := NewDownloaderWithPolicy(nil, Policy{
			Scheme:  SchemeHTTPAndHTTPS,
			Network: NetworkAllowPrivate,
		})

		reqCtx := WithBudget(context.Background(), NewBudget(0, 0)) // defaults: 16 images, 40 MiB
		for i := 0; i < DefaultMaxImagesPerRequest; i++ {
			img, err := d.Download(reqCtx, srv.URL)
			require.NoError(t, err, "image #%d should fit within 16-image budget", i+1)
			assert.Equal(t, validPNG, img.Data)
		}
		assert.Equal(t, int32(DefaultMaxImagesPerRequest), upstreamHits.Load())

		// 17th image MUST fail closed BEFORE even dialing upstream!
		_, err := d.Download(reqCtx, srv.URL)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrImageBudgetExceeded)
		assert.Equal(t, int32(DefaultMaxImagesPerRequest), upstreamHits.Load())

		// Data URL also fails closed when image count budget is exhausted.
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(validPNG)
		_, err = d.ProcessImageURL(reqCtx, dataURL)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrImageBudgetExceeded)
	})

	t.Run("fresh downloads enforce remaining cumulative byte budget and concurrent safety", func(t *testing.T) {
		payload := append(append([]byte{}, validPNG...), bytes.Repeat([]byte{0x01}, 400)...)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		d := NewDownloaderWithPolicy(nil, Policy{
			Scheme:   SchemeHTTPAndHTTPS,
			Network:  NetworkAllowPrivate,
			MaxBytes: 4096,
		})

		// Budget allows 1000 total bytes; payload is ~467 bytes -> 2 succeed, 3rd exceeds budget.
		budget := NewBudget(10, 1000)
		reqCtx := WithBudget(context.Background(), budget)
		_, err := d.Download(reqCtx, srv.URL+"/1")
		require.NoError(t, err)
		_, err = d.Download(reqCtx, srv.URL+"/2")
		require.NoError(t, err)
		_, err = d.Download(reqCtx, srv.URL+"/3")
		require.ErrorIs(t, err, ErrImageBudgetExceeded)

		// Concurrent Consume race safety.
		concBudget := NewBudget(5, 500)
		var okCount atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if concBudget.Consume(100) == nil {
					okCount.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, int32(5), okCount.Load())

		// Nil budget and negative byte safety.
		var nilBudget *Budget
		assert.NoError(t, nilBudget.Consume(1024))
		assert.Nil(t, BudgetFromContext(context.Background()))
		assert.ErrorIs(t, concBudget.Consume(-1), ErrImageBudgetExceeded)
	})
}
