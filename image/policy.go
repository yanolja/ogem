package image

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/yanolja/ogem/utils/safenet"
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

// isBlockedAddr returns true iff addr is non-public or unsafe to dial (2-state pure predicate).
func isBlockedAddr(addr netip.Addr) bool {
	return safenet.IsBlockedAddr(addr)
}

// validateURL enforces scheme, userinfo, and fast host/IP checks before dialing or following a redirect.
func validateURL(rawURL string, policy Policy) (*url.URL, error) {
	allowedSchemes := []string{"https"}
	if policy.Scheme == SchemeHTTPAndHTTPS {
		allowedSchemes = []string{"http", "https"}
	}
	parsed, err := safenet.ValidateURL(rawURL, safenet.URLOptions{
		AllowedSchemes: allowedSchemes,
		AllowPrivate:   policy.Network == NetworkAllowPrivate,
		AllowUserInfo:  false,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	return parsed, nil
}

// safeDialControl validates the resolved socket address immediately before connect(2),
// preventing DNS rebinding and redirect-to-private-IP SSRF.
func safeDialControl(network, address string, c syscall.RawConn) error {
	if err := safenet.DialControl(false)(network, address, c); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	return nil
}

func newHTTPClient(policy Policy) *http.Client {
	p := policy.normalized()
	timeout := p.effectiveTimeout()
	allowPrivate := p.Network == NetworkAllowPrivate

	transport := safenet.SafeTransport(allowPrivate)
	transport.TLSHandshakeTimeout = min(10*time.Second, timeout)
	transport.ResponseHeaderTimeout = min(15*time.Second, timeout)
	transport.MaxIdleConns = 32
	if !allowPrivate {
		dialer := &net.Dialer{
			Timeout:   min(10*time.Second, timeout),
			KeepAlive: 30 * time.Second,
			Control:   safeDialControl,
		}
		transport.DialContext = dialer.DialContext
	} else {
		dialer := &net.Dialer{
			Timeout:   min(10*time.Second, timeout),
			KeepAlive: 30 * time.Second,
		}
		transport.DialContext = dialer.DialContext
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
