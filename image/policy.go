package image

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultMaxImageBytes caps downloaded or data-URL image payloads to prevent OOM DoS.
	DefaultMaxImageBytes int64 = 20 << 20 // 20 MiB

	// DefaultMaxRedirects limits HTTP redirect hops while re-validating every hop.
	DefaultMaxRedirects = 3

	// DefaultFetchTimeout bounds total image download duration.
	DefaultFetchTimeout = 30 * time.Second

	// DefaultCacheTTL bounds how long downloaded images are retained in cache.
	DefaultCacheTTL = 1 * time.Hour
)

// SchemePolicy is the closed set of permitted URL schemes (2 states).
// Zero value is SchemeHTTPSOnly (strictest default).
type SchemePolicy uint8

const (
	SchemeHTTPSOnly SchemePolicy = iota
	SchemeHTTPAndHTTPS
)

// NetworkPolicy is the closed set of permitted network destinations (2 states).
// Zero value is NetworkPublicOnly (blocks loopback, private, link-local, metadata, and reserved IPs).
type NetworkPolicy uint8

const (
	NetworkPublicOnly NetworkPolicy = iota
	NetworkAllowPrivate
)

// Policy configures SSRF and resource bounds for Downloader.
// The zero value is safe by default (HTTPS-only, public IPs only, 20 MiB cap,
// 16 images / 40 MiB per-request budget defaults, 3 redirects, 30s timeout, 1h cache TTL).
type Policy struct {
	Scheme              SchemePolicy
	Network             NetworkPolicy
	MaxBytes            int64
	MaxImagesPerRequest int
	MaxTotalBytes       int64
	MaxRedirects        int
	Timeout             time.Duration
	CacheTTL            time.Duration
}

// DefaultPolicy returns the fail-safe production Policy.
func DefaultPolicy() Policy {
	return Policy{
		Scheme:              SchemeHTTPSOnly,
		Network:             NetworkPublicOnly,
		MaxBytes:            DefaultMaxImageBytes,
		MaxImagesPerRequest: DefaultMaxImagesPerRequest,
		MaxTotalBytes:       DefaultMaxTotalImageBytes,
		MaxRedirects:        DefaultMaxRedirects,
		Timeout:             DefaultFetchTimeout,
		CacheTTL:            DefaultCacheTTL,
	}
}

func (p Policy) effectiveTimeout() time.Duration {
	if p.Timeout <= 0 {
		return DefaultFetchTimeout
	}
	return p.Timeout
}

func (p Policy) effectiveCacheTTL() time.Duration {
	if p.CacheTTL <= 0 {
		return DefaultCacheTTL
	}
	return p.CacheTTL
}

func (p Policy) normalized() Policy {
	if p.MaxBytes <= 0 {
		p.MaxBytes = DefaultMaxImageBytes
	}
	if p.MaxImagesPerRequest <= 0 {
		p.MaxImagesPerRequest = DefaultMaxImagesPerRequest
	}
	if p.MaxTotalBytes <= 0 {
		p.MaxTotalBytes = DefaultMaxTotalImageBytes
	}
	if p.MaxRedirects == 0 {
		p.MaxRedirects = DefaultMaxRedirects
	}
	p.Timeout = p.effectiveTimeout()
	p.CacheTTL = p.effectiveCacheTTL()
	return p
}

var (
	// ErrBlockedURL indicates an image URL violated scheme, host, or network SSRF policy.
	ErrBlockedURL = errors.New("image URL blocked by security policy")

	// ErrImageTooLarge indicates an image payload exceeded the configured byte limit.
	ErrImageTooLarge = errors.New("image exceeds maximum allowed size")

	// ErrUnsupportedMediaType indicates the response or data URL is not an allowed image MIME type.
	ErrUnsupportedMediaType = errors.New("unsupported image media type")
)

var blockedPrefixes = mustParsePrefixes(
	"0.0.0.0/8",       // RFC 1122 "this network"
	"100.64.0.0/10",   // RFC 6598 shared/CGNAT (also cloud/cluster internal ranges)
	"169.254.0.0/16",  // Link-local & cloud IMDS (169.254.169.254)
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

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// isBlockedAddr returns true iff addr is non-public or unsafe to dial (2-state pure predicate).
func isBlockedAddr(addr netip.Addr) bool {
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
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isBlockedHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" || strings.HasSuffix(h, ".internal") {
		return true
	}
	return false
}

// validateURL enforces scheme, userinfo, and fast host/IP checks before dialing or following a redirect.
func validateURL(rawURL string, policy Policy) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL", ErrBlockedURL)
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch policy.Scheme {
	case SchemeHTTPAndHTTPS:
		if scheme != "https" && scheme != "http" {
			return nil, fmt.Errorf("%w: unsupported scheme %q", ErrBlockedURL, parsed.Scheme)
		}
	default: // SchemeHTTPSOnly
		if scheme != "https" {
			return nil, fmt.Errorf("%w: only https URLs are permitted", ErrBlockedURL)
		}
	}

	if parsed.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are not permitted", ErrBlockedURL)
	}

	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBlockedURL)
	}

	if policy.Network == NetworkPublicOnly {
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedAddr(ip) {
				return nil, fmt.Errorf("%w: target address is not permitted", ErrBlockedURL)
			}
		} else if isBlockedHostname(host) {
			return nil, fmt.Errorf("%w: target host is not permitted", ErrBlockedURL)
		}
	}

	return parsed, nil
}

// safeDialControl validates the resolved socket address immediately before connect(2),
// preventing DNS rebinding and redirect-to-private-IP SSRF.
func safeDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrBlockedURL)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dial IP", ErrBlockedURL)
	}
	if isBlockedAddr(addr) {
		return fmt.Errorf("%w: dial to non-public IP denied", ErrBlockedURL)
	}
	return nil
}

func newHTTPClient(policy Policy) *http.Client {
	p := policy.normalized()
	timeout := p.effectiveTimeout()
	dialer := &net.Dialer{
		Timeout:   min(10*time.Second, timeout),
		KeepAlive: 30 * time.Second,
	}
	if p.Network == NetworkPublicOnly {
		dialer.Control = safeDialControl
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil, // Do not let ambient proxies bypass dial-time IP checks
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   min(10*time.Second, timeout),
		ResponseHeaderTimeout: min(15*time.Second, timeout),
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
	}

	maxRedirects := p.MaxRedirects
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if maxRedirects < 0 || len(via) > maxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrBlockedURL)
			}
			if _, err := validateURL(req.URL.String(), p); err != nil {
				return err
			}
			return nil
		},
	}
}
