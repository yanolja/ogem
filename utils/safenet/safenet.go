// Package safenet provides canonical SSRF-hardened URL validation, socket-level
// dial control, and HTTP client/transport constructors with zero internal
// package dependencies.
package safenet

import (
	"crypto/tls"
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
	// DefaultMaxRedirects is the default upper bound on HTTP redirect hops.
	DefaultMaxRedirects = 5

	// DefaultTimeout is the default timeout applied by SafeHTTPClient when timeout <= 0.
	DefaultTimeout = 30 * time.Second
)

var (
	// ErrBlockedURL is returned when a URL violates scheme, credential, host,
	// redirect, or network SSRF policy.
	ErrBlockedURL = errors.New("safenet: URL blocked by SSRF policy")

	// ErrBlockedIP is returned when an IP address falls within a blocked
	// private, loopback, link-local, metadata, multicast, or reserved range.
	ErrBlockedIP = errors.New("safenet: IP address blocked by SSRF policy")
)

// blockedPrefixes supplements netip.Addr's built-in loopback, private,
// link-local, multicast, and unspecified predicates with additional
// non-public, CGNAT, IMDS, benchmarking, documentation, and NAT64 CIDRs.
var blockedPrefixes = mustParsePrefixes(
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

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// URLOptions configures URL validation in ValidateURL.
type URLOptions struct {
	// AllowedSchemes lists permitted lowercase URL schemes (e.g. "http", "https", "ws", "wss").
	// When empty, defaults to ["http", "https"].
	AllowedSchemes []string
	// AllowPrivate permits loopback, RFC1918/ULA private, link-local, and local hostnames.
	AllowPrivate bool
	// AllowUserInfo permits embedded credentials (user:pass@) in URLs.
	AllowUserInfo bool
}

// IsBlockedAddr returns true iff addr is invalid, non-public, or unsafe to dial.
// IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1) and zoned IPv6 addresses
// are unwrapped before classification.
func IsBlockedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	if addr.Zone() != "" {
		addr = addr.WithZone("")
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

// IsBlockedHostname returns true iff host refers to a local, internal, or cloud
// metadata hostname (case-insensitive, ignoring trailing DNS root dots).
func IsBlockedHostname(host string) bool {
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if h == "local" || strings.HasSuffix(h, ".local") {
		return true
	}
	if h == "internal" || strings.HasSuffix(h, ".internal") {
		return true
	}
	if h == "metadata" || h == "metadata.google.internal" || h == "metadata.goog" || strings.HasSuffix(h, ".metadata.google.internal") {
		return true
	}
	return false
}

// ValidateHTTPURL validates an http or https URL against SSRF policy,
// rejecting embedded credentials and (unless allowPrivate is true) non-public
// IPs and local/internal/metadata hostnames.
func ValidateHTTPURL(raw string, allowPrivate bool) (*url.URL, error) {
	return ValidateURL(raw, URLOptions{
		AllowedSchemes: []string{"http", "https"},
		AllowPrivate:   allowPrivate,
		AllowUserInfo:  false,
	})
}

// ValidateURL validates raw against opts (scheme allowlist, embedded userinfo,
// and SSRF IP/hostname checks). Supports http, https, ws, wss, or any caller-specified schemes.
func ValidateURL(raw string, opts URLOptions) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: URL is required", ErrBlockedURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL: %w", ErrBlockedURL, err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if !schemeAllowed(scheme, opts.AllowedSchemes) {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrBlockedURL, parsed.Scheme)
	}

	if !opts.AllowUserInfo && parsed.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are not permitted", ErrBlockedURL)
	}

	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBlockedURL)
	}

	if !opts.AllowPrivate {
		if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
			if IsBlockedAddr(addr) {
				return nil, fmt.Errorf("%w: %w: target address is not permitted", ErrBlockedURL, ErrBlockedIP)
			}
		} else if IsBlockedHostname(host) {
			return nil, fmt.Errorf("%w: target host is not permitted", ErrBlockedURL)
		}
	}

	parsed.Scheme = scheme
	return parsed, nil
}

func schemeAllowed(scheme string, allowed []string) bool {
	if scheme == "" {
		return false
	}
	if len(allowed) == 0 {
		return scheme == "http" || scheme == "https"
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), scheme) {
			return true
		}
	}
	return false
}

func safeDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %w: invalid dial address", ErrBlockedIP, ErrBlockedURL)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: %w: invalid dial IP", ErrBlockedIP, ErrBlockedURL)
	}
	if IsBlockedAddr(addr) {
		return fmt.Errorf("%w: %w: dial to non-public IP denied", ErrBlockedIP, ErrBlockedURL)
	}
	return nil
}

// DialControl returns a net.Dialer Control callback that validates the resolved
// destination IP immediately before connect(2), blocking DNS rebinding and
// redirect-to-private-IP SSRF attacks. When allowPrivate is true, returns a
// non-nil no-op callback.
func DialControl(allowPrivate bool) func(network, address string, c syscall.RawConn) error {
	if allowPrivate {
		return func(string, string, syscall.RawConn) error { return nil }
	}
	return safeDialControl
}

// SafeTransport returns a hardened *http.Transport with TLS >= 1.2, Proxy: nil
// (preventing ambient HTTP_PROXY/HTTPS_PROXY bypass), tuned keep-alive settings,
// and socket-level SSRF DialControl unless allowPrivate is true.
func SafeTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !allowPrivate {
		dialer.Control = safeDialControl
	}
	return &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil, // Never allow ambient proxies to bypass dial-time SSRF controls
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

type clientConfig struct {
	maxRedirects               int
	maxRedirectsSet            bool
	rejectCrossOriginRedirects bool
	allowedSchemes             []string
	allowUserInfo              bool
	transport                  http.RoundTripper
}

// ClientOption customizes SafeHTTPClient.
type ClientOption func(*clientConfig)

// WithMaxRedirects sets the maximum number of HTTP redirects allowed.
// Passing 0 rejects all redirects. When not specified, DefaultMaxRedirects (5) is used.
func WithMaxRedirects(n int) ClientOption {
	return func(c *clientConfig) {
		if n < 0 {
			n = 0
		}
		c.maxRedirects = n
		c.maxRedirectsSet = true
	}
}

// WithRejectCrossOriginRedirects rejects redirects whose scheme, host, or effective port
// differ from the initial request origin.
func WithRejectCrossOriginRedirects(reject bool) ClientOption {
	return func(c *clientConfig) {
		c.rejectCrossOriginRedirects = reject
	}
}

// WithAllowedSchemes restricts permitted redirect URL schemes (default: http and https).
func WithAllowedSchemes(schemes ...string) ClientOption {
	return func(c *clientConfig) {
		c.allowedSchemes = append([]string(nil), schemes...)
	}
}

// WithAllowUserInfo configures whether redirect URLs may include embedded userinfo.
func WithAllowUserInfo(allow bool) ClientOption {
	return func(c *clientConfig) {
		c.allowUserInfo = allow
	}
}

// WithTransport overrides the http.RoundTripper used by SafeHTTPClient.
func WithTransport(rt http.RoundTripper) ClientOption {
	return func(c *clientConfig) {
		c.transport = rt
	}
}

// SafeHTTPClient returns an SSRF-hardened *http.Client backed by SafeTransport
// with per-hop redirect validation (re-checking every hop with ValidateURL,
// capped at 5 redirects by default, and optional cross-origin redirect rejection).
func SafeHTTPClient(timeout time.Duration, allowPrivate bool, opts ...ClientOption) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	cfg := clientConfig{
		maxRedirects:   DefaultMaxRedirects,
		allowedSchemes: []string{"http", "https"},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	rt := cfg.transport
	if rt == nil {
		tr := SafeTransport(allowPrivate)
		tr.TLSHandshakeTimeout = min(tr.TLSHandshakeTimeout, timeout)
		tr.ResponseHeaderTimeout = timeout
		rt = tr
	}

	urlOpts := URLOptions{
		AllowedSchemes: cfg.allowedSchemes,
		AllowPrivate:   allowPrivate,
		AllowUserInfo:  cfg.allowUserInfo,
	}
	maxRedirects := cfg.maxRedirects
	if !cfg.maxRedirectsSet {
		maxRedirects = DefaultMaxRedirects
	}
	rejectCrossOrigin := cfg.rejectCrossOriginRedirects

	return &http.Client{
		Timeout:   timeout,
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("%w: stopped after %d redirects", ErrBlockedURL, maxRedirects)
			}
			if _, err := ValidateURL(req.URL.String(), urlOpts); err != nil {
				return err
			}
			if rejectCrossOrigin && len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: cross-origin redirect from %s to %s is not permitted", ErrBlockedURL, via[0].URL.Host, req.URL.Host)
			}
			return nil
		},
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		return "80"
	case "https", "wss":
		return "443"
	default:
		return ""
	}
}
