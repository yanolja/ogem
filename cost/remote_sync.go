package cost

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultRemotePricingURL is the upstream LiteLLM model pricing and context window catalog.
	DefaultRemotePricingURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	// DefaultRemoteSyncInterval is the default polling interval between remote pricing refreshes.
	DefaultRemoteSyncInterval = 6 * time.Hour

	// DefaultRemoteSyncTimeout is the default HTTP request timeout for remote pricing fetches.
	DefaultRemoteSyncTimeout = 30 * time.Second

	// DefaultRemoteSyncMaxShrinkRatio is the default anti-shrinkage guard (reject >50% model drops).
	DefaultRemoteSyncMaxShrinkRatio = 0.50

	maxRemotePricingRedirects = 5
)

var (
	// ErrBlockedRemoteURL is returned when a remote pricing URL violates SSRF network policy.
	ErrBlockedRemoteURL = errors.New("remote pricing URL blocked by network policy")

	// ErrPricingShrinkage is returned when a remote pricing update fails min-model or anti-shrinkage guards.
	ErrPricingShrinkage = errors.New("remote pricing catalog failed anti-shrinkage validation")
)

var remoteSyncBlockedPrefixes = parseBlockedPrefixes(
	"0.0.0.0/8",       // RFC 1122 "this network"
	"100.64.0.0/10",   // RFC 6598 shared/CGNAT and cloud-internal ranges
	"169.254.0.0/16",  // Link-local and cloud IMDS (169.254.169.254)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // Benchmarking
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // Reserved / broadcast
	"64:ff9b::/96",    // NAT64 well-known prefix
	"64:ff9b:1::/48",  // NAT64 local-use prefix
	"100::/64",        // Discard-only IPv6
	"2001:db8::/32",   // Documentation IPv6
)

func parseBlockedPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

func isBlockedRemoteAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, prefix := range remoteSyncBlockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isBlockedRemoteHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" || strings.HasSuffix(h, ".internal") {
		return true
	}
	return false
}

func validateRemotePricingURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: URL is required", ErrBlockedRemoteURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL", ErrBlockedRemoteURL)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrBlockedRemoteURL, parsed.Scheme)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are not permitted", ErrBlockedRemoteURL)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBlockedRemoteURL)
	}
	if !allowPrivate {
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedRemoteAddr(ip) {
				return nil, fmt.Errorf("%w: target address is not permitted", ErrBlockedRemoteURL)
			}
		} else if isBlockedRemoteHostname(host) {
			return nil, fmt.Errorf("%w: target host is not permitted", ErrBlockedRemoteURL)
		}
	}
	return parsed, nil
}

func safeRemoteDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrBlockedRemoteURL)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dial IP", ErrBlockedRemoteURL)
	}
	if isBlockedRemoteAddr(addr) {
		return fmt.Errorf("%w: dial to non-public IP denied", ErrBlockedRemoteURL)
	}
	return nil
}

func newRemoteSyncHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !allowPrivate {
		dialer.Control = safeRemoteDialControl
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil, // Never allow ambient proxies to bypass dial-time SSRF controls
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: timeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	if allowPrivate {
		transport.Proxy = http.ProxyFromEnvironment
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRemotePricingRedirects {
				return fmt.Errorf("%w: too many redirects", ErrBlockedRemoteURL)
			}
			if _, err := validateRemotePricingURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			return nil
		},
	}
}

// RemoteSyncConfig configures scheduled remote LiteLLM pricing catalog synchronization.
type RemoteSyncConfig struct {
	Enabled              bool          `yaml:"enabled" json:"enabled"`
	URL                  string        `yaml:"url,omitempty" json:"url,omitempty"`
	Interval             time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout              time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MinModels            int           `yaml:"min_models,omitempty" json:"min_models,omitempty"`
	MaxShrinkRatio       float64       `yaml:"max_shrink_ratio,omitempty" json:"max_shrink_ratio,omitempty"`
	AllowPrivateNetworks bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	CachePath            string        `yaml:"cache_path,omitempty" json:"cache_path,omitempty"`
}

// DefaultRemoteSyncConfig returns production defaults for remote LiteLLM pricing sync.
func DefaultRemoteSyncConfig() RemoteSyncConfig {
	return RemoteSyncConfig{
		Enabled:              false,
		URL:                  DefaultRemotePricingURL,
		Interval:             DefaultRemoteSyncInterval,
		Timeout:              DefaultRemoteSyncTimeout,
		MinModels:            1,
		MaxShrinkRatio:       DefaultRemoteSyncMaxShrinkRatio,
		AllowPrivateNetworks: false,
	}
}

// RemoteSyncStatus reports the current synchronization state for admin/health inspection.
type RemoteSyncStatus struct {
	Enabled           bool      `json:"enabled"`
	URL               string    `json:"url"`
	LastSyncTime      time.Time `json:"last_sync_time,omitempty"`
	LastAttemptTime   time.Time `json:"last_attempt_time,omitempty"`
	ETag              string    `json:"etag,omitempty"`
	LastModified      string    `json:"last_modified,omitempty"`
	ModelCount        int       `json:"model_count"`
	CatalogModelCount int       `json:"catalog_model_count"`
	LastError         string    `json:"last_error,omitempty"`
	SyncCount         int64     `json:"sync_count"`
	NotModifiedCount  int64     `json:"not_modified_count"`
	Running           bool      `json:"running"`
}

// RemotePricingSyncer periodically fetches remote LiteLLM pricing JSON with
// conditional GETs (ETag / Last-Modified), SSRF-hardened networking, anti-shrinkage
// validation, optional atomic disk snapshot persistence, and lock-free catalog swaps.
type RemotePricingSyncer struct {
	cfg        RemoteSyncConfig
	httpClient *http.Client

	syncMu sync.Mutex // serializes SyncNow executions

	mu               sync.RWMutex
	lastSyncTime     time.Time
	lastAttemptTime  time.Time
	etag             string
	lastModified     string
	modelCount       int
	catalogModelCnt  int
	lastError        string
	syncCount        int64
	notModifiedCount int64

	loopMu sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewRemotePricingSyncer validates cfg, applies safe defaults, and creates a RemotePricingSyncer.
func NewRemotePricingSyncer(cfg RemoteSyncConfig) (*RemotePricingSyncer, error) {
	norm := cfg
	if strings.TrimSpace(norm.URL) == "" {
		norm.URL = DefaultRemotePricingURL
	}
	if _, err := validateRemotePricingURL(norm.URL, norm.AllowPrivateNetworks); err != nil {
		return nil, err
	}
	if norm.Interval <= 0 {
		norm.Interval = DefaultRemoteSyncInterval
	}
	if norm.Timeout <= 0 {
		norm.Timeout = DefaultRemoteSyncTimeout
	}
	if norm.MinModels <= 0 {
		norm.MinModels = 1
	}
	if norm.MaxShrinkRatio == 0 {
		norm.MaxShrinkRatio = DefaultRemoteSyncMaxShrinkRatio
	}
	if math.IsNaN(norm.MaxShrinkRatio) || math.IsInf(norm.MaxShrinkRatio, 0) || norm.MaxShrinkRatio < 0 || norm.MaxShrinkRatio > 1 {
		return nil, fmt.Errorf("invalid max_shrink_ratio %v: must be within [0, 1]", norm.MaxShrinkRatio)
	}
	norm.CachePath = strings.TrimSpace(norm.CachePath)

	return &RemotePricingSyncer{
		cfg:        norm,
		httpClient: newRemoteSyncHTTPClient(norm.Timeout, norm.AllowPrivateNetworks),
	}, nil
}

// LoadCachedSnapshot loads a previously persisted verified snapshot from CachePath,
// builds a catalog, validates MinModels, and atomically swaps it into the active catalog.
// Returns nil if CachePath is empty or does not yet exist.
func (s *RemotePricingSyncer) LoadCachedSnapshot() error {
	if s == nil || s.cfg.CachePath == "" {
		return nil
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	cleaned := filepath.Clean(s.cfg.CachePath)
	// #nosec G304 -- CachePath is an operator-configured local snapshot path
	f, err := os.Open(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to open cached pricing snapshot %q: %w", cleaned, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxPricingFileBytes+1))
	if err != nil {
		return fmt.Errorf("failed to read cached pricing snapshot %q: %w", cleaned, err)
	}
	if int64(len(data)) > maxPricingFileBytes {
		return fmt.Errorf("cached pricing snapshot %q exceeds maximum allowed size (%d bytes)", cleaned, maxPricingFileBytes)
	}

	cat, parsedModels, err := buildCatalogFromRemoteBytes(data)
	if err != nil {
		return fmt.Errorf("invalid cached pricing snapshot %q: %w", cleaned, err)
	}
	if parsedModels < s.cfg.MinModels {
		return fmt.Errorf("%w: cached snapshot has %d models, minimum required is %d", ErrPricingShrinkage, parsedModels, s.cfg.MinModels)
	}

	SwapDefaultCatalog(cat)

	s.mu.Lock()
	s.modelCount = parsedModels
	s.catalogModelCnt = len(cat.models)
	s.mu.Unlock()
	return nil
}

// SyncNow performs one synchronous remote fetch, validation, optional atomic disk write,
// and atomic catalog swap. Conditional GET headers (If-None-Match, If-Modified-Since) are
// sent when available from prior successful syncs.
func (s *RemotePricingSyncer) SyncNow(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("remote pricing syncer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	attemptAt := time.Now().UTC()

	s.mu.RLock()
	prevETag := s.etag
	prevLastMod := s.lastModified
	prevModelCount := s.modelCount
	s.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.URL, nil)
	if err != nil {
		s.recordError(attemptAt, err)
		return fmt.Errorf("failed to build remote pricing request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if prevETag != "" {
		req.Header.Set("If-None-Match", prevETag)
	}
	if prevLastMod != "" {
		req.Header.Set("If-Modified-Since", prevLastMod)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.recordError(attemptAt, err)
		return fmt.Errorf("remote pricing fetch failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotModified {
		s.mu.Lock()
		s.lastAttemptTime = attemptAt
		s.lastSyncTime = attemptAt
		s.lastError = ""
		s.notModifiedCount++
		if et := strings.TrimSpace(resp.Header.Get("ETag")); et != "" {
			s.etag = et
		}
		if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
			s.lastModified = lm
		}
		s.mu.Unlock()
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("unexpected HTTP status %d fetching remote pricing", resp.StatusCode)
		s.recordError(attemptAt, statusErr)
		return statusErr
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPricingFileBytes+1))
	if err != nil {
		s.recordError(attemptAt, err)
		return fmt.Errorf("failed to read remote pricing body: %w", err)
	}
	if int64(len(data)) > maxPricingFileBytes {
		sizeErr := fmt.Errorf("remote pricing payload exceeds maximum allowed size of %d bytes", maxPricingFileBytes)
		s.recordError(attemptAt, sizeErr)
		return sizeErr
	}

	cat, parsedModels, err := buildCatalogFromRemoteBytes(data)
	if err != nil {
		s.recordError(attemptAt, err)
		return fmt.Errorf("failed to parse remote pricing payload: %w", err)
	}

	if parsedModels < s.cfg.MinModels {
		shrinkErr := fmt.Errorf("%w: remote catalog has %d models, below min_models=%d", ErrPricingShrinkage, parsedModels, s.cfg.MinModels)
		s.recordError(attemptAt, shrinkErr)
		return shrinkErr
	}

	if prevModelCount > 0 {
		minAllowed := int(math.Ceil(float64(prevModelCount) * (1.0 - s.cfg.MaxShrinkRatio)))
		if parsedModels < minAllowed {
			shrinkErr := fmt.Errorf(
				"%w: remote catalog shrank from %d to %d models (max_shrink_ratio=%.2f, minimum allowed=%d)",
				ErrPricingShrinkage, prevModelCount, parsedModels, s.cfg.MaxShrinkRatio, minAllowed,
			)
			s.recordError(attemptAt, shrinkErr)
			return shrinkErr
		}
	}

	if s.cfg.CachePath != "" {
		if err := writeSnapshotAtomically(s.cfg.CachePath, data); err != nil {
			s.recordError(attemptAt, err)
			return fmt.Errorf("failed to persist verified pricing snapshot: %w", err)
		}
	}

	SwapDefaultCatalog(cat)

	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	newLastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))

	s.mu.Lock()
	s.lastAttemptTime = attemptAt
	s.lastSyncTime = attemptAt
	if newETag != "" {
		s.etag = newETag
	}
	if newLastMod != "" {
		s.lastModified = newLastMod
	}
	s.modelCount = parsedModels
	s.catalogModelCnt = len(cat.models)
	s.lastError = ""
	s.syncCount++
	s.mu.Unlock()

	return nil
}

// Start launches the non-blocking background refresh loop when Enabled is true.
// It performs an immediate sync attempt and then refreshes every Interval until ctx
// is canceled or Stop is called. Safe to call multiple times (idempotent).
func (s *RemotePricingSyncer) Start(ctx context.Context) {
	if s == nil || !s.cfg.Enabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.loopMu.Lock()
	if s.cancel != nil {
		s.loopMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done
	s.loopMu.Unlock()

	go func() {
		defer close(done)
		_ = s.SyncNow(loopCtx)

		ticker := time.NewTicker(s.cfg.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				_ = s.SyncNow(loopCtx)
			}
		}
	}()
}

// Stop gracefully terminates any running background sync loop and waits for exit.
// Safe to call multiple times or when Start was never called.
func (s *RemotePricingSyncer) Stop() {
	if s == nil {
		return
	}
	s.loopMu.Lock()
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.loopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Status returns a concurrency-safe snapshot of the syncer's latest state.
func (s *RemotePricingSyncer) Status() RemoteSyncStatus {
	if s == nil {
		return RemoteSyncStatus{}
	}
	s.loopMu.Lock()
	running := s.cancel != nil
	s.loopMu.Unlock()

	s.mu.RLock()
	st := RemoteSyncStatus{
		Enabled:           s.cfg.Enabled,
		URL:               s.cfg.URL,
		LastSyncTime:      s.lastSyncTime,
		LastAttemptTime:   s.lastAttemptTime,
		ETag:              s.etag,
		LastModified:      s.lastModified,
		ModelCount:        s.modelCount,
		CatalogModelCount: s.catalogModelCnt,
		LastError:         s.lastError,
		SyncCount:         s.syncCount,
		NotModifiedCount:  s.notModifiedCount,
		Running:           running,
	}
	s.mu.RUnlock()
	return st
}

func (s *RemotePricingSyncer) recordError(at time.Time, err error) {
	s.mu.Lock()
	s.lastAttemptTime = at
	if err != nil {
		s.lastError = err.Error()
	}
	s.mu.Unlock()
}

func buildCatalogFromRemoteBytes(data []byte) (*PricingCatalog, int, error) {
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(data, &topLevel); err != nil {
		return nil, 0, fmt.Errorf("invalid pricing JSON: %w", err)
	}
	updates, err := parsePricingUpdates(topLevel)
	if err != nil {
		return nil, 0, err
	}

	distinctModels := make(map[string]struct{}, len(updates))
	cat := newDefaultCatalog()
	for _, u := range updates {
		cat.applyUpdate(u.provider, u.model, u.pricing)
		key := strings.ToLower(strings.TrimSpace(u.model))
		if key != "" {
			distinctModels[key] = struct{}{}
		}
	}
	return cat, len(distinctModels), nil
}

func writeSnapshotAtomically(cachePath string, data []byte) error {
	cleaned := filepath.Clean(cachePath)
	if cleaned == "" || cleaned == "." {
		return fmt.Errorf("invalid cache path %q", cachePath)
	}
	dir := filepath.Dir(cleaned)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".ogem-pricing-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp snapshot file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp snapshot file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp snapshot file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp snapshot file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("chmod temp snapshot file: %w", err)
	}
	if err := os.Rename(tmpPath, cleaned); err != nil {
		return fmt.Errorf("rename snapshot file: %w", err)
	}
	cleanup = false
	return nil
}
