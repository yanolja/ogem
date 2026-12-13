package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"
	"golang.org/x/net/proxy"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/openai"
)

const (
	// MaxResponseBodyBytes is the default upper bound for non-streaming HTTP response bodies (32 MiB).
	MaxResponseBodyBytes int64 = 32 << 20

	// MaxErrorBodyBytes bounds how much of an upstream error body is read for diagnostics (16 KiB).
	MaxErrorBodyBytes int64 = 16 << 10

	// MaxErrorSnippetBytes bounds how much of an upstream error message is included in returned errors.
	MaxErrorSnippetBytes = 512

	// InitialSSEScannerBytes is the initial buffer size for SSE scanning (64 KiB).
	InitialSSEScannerBytes = 64 << 10

	// MaxSSEScannerBytes is the maximum single SSE line size (4 MiB) so large tool calls never trigger bufio.ErrTooLong.
	MaxSSEScannerBytes = 4 << 20

	// DefaultStreamIdleTimeout bounds how long an upstream SSE stream may stay silent before failing closed.
	DefaultStreamIdleTimeout = 90 * time.Second

	// MaxRetryAfter caps parsed Retry-After header durations to prevent excessive cooldowns or overflow.
	MaxRetryAfter = 24 * time.Hour

	maxRedirects = 5
)

var (
	// ErrCrossOriginRedirect is returned when a provider HTTP client refuses a redirect to a different origin.
	ErrCrossOriginRedirect = errors.New("cross-origin redirect rejected")

	// ErrStreamIdleTimeout is returned when an upstream SSE stream produces no bytes before the idle deadline.
	ErrStreamIdleTimeout = errors.New("upstream stream idle timeout")

	// ErrStreamTruncated is returned when an upstream SSE stream reaches EOF without [DONE] or a finish_reason.
	ErrStreamTruncated = errors.New("upstream stream terminated prematurely")

	// ErrInvalidProxyURL is returned when a configured outbound proxy URL is malformed or uses an unsupported scheme.
	ErrInvalidProxyURL = errors.New("invalid proxy URL")
)

// SameOrigin reports whether a and b share the same HTTP(S) scheme, lowercase hostname,
// and effective port (defaulting to 80 for http and 443 for https).
// It fails closed (returns false) for nil URLs, invalid ports, empty hosts, or non-HTTP(S) schemes.
func SameOrigin(a, b *url.URL) bool {
	schemeA, hostA, portA, okA := normalizeHTTPOrigin(a)
	schemeB, hostB, portB, okB := normalizeHTTPOrigin(b)
	if !okA || !okB {
		return false
	}
	return schemeA == schemeB && hostA == hostB && portA == portB
}

func normalizeHTTPOrigin(u *url.URL) (scheme, host, port string, ok bool) {
	if u == nil {
		return "", "", "", false
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", "", false
	}
	host = strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", "", "", false
	}
	port = u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		return "", "", "", false
	}
	return scheme, host, port, true
}

// RejectCrossOriginRedirects caps redirect chains at 5 hops and fails closed on any origin
// change relative to via[0].URL so credentials and POST bodies cannot leak via 307/308 redirects.
func RejectCrossOriginRedirects(req *http.Request, via []*http.Request) error {
	if req == nil || req.URL == nil {
		return fmt.Errorf("%w: redirect target URL is nil", ErrCrossOriginRedirect)
	}
	if len(via) == 0 || via[0] == nil || via[0].URL == nil {
		return fmt.Errorf("%w: origin request URL is missing", ErrCrossOriginRedirect)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if !SameOrigin(via[0].URL, req.URL) {
		return fmt.Errorf(
			"%w: %s://%s -> %s://%s",
			ErrCrossOriginRedirect,
			via[0].URL.Scheme,
			via[0].URL.Host,
			req.URL.Scheme,
			req.URL.Host,
		)
	}
	return nil
}

var (
	sharedDefaultTransportOnce sync.Once
	sharedDefaultTransport     atomic.Pointer[http.Transport]
)

// SharedDefaultTransport returns the process-wide lazy-initialized direct
// *http.Transport shared by all direct (non-proxied) provider HTTP clients so
// connections and HTTP/2 streams are pooled instead of creating isolated
// connection pools per provider or credential.
func SharedDefaultTransport() *http.Transport {
	if tr := sharedDefaultTransport.Load(); tr != nil {
		return tr
	}
	sharedDefaultTransportOnce.Do(func() {
		sharedDefaultTransport.Store(&http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          1024,
			MaxIdleConnsPerHost:   256,
			MaxConnsPerHost:       0,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 120 * time.Second,
			WriteBufferSize:       64 << 10,
			ReadBufferSize:        64 << 10,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		})
	})
	return sharedDefaultTransport.Load()
}

func isSharedDefaultTransport(rt http.RoundTripper) bool {
	if rt == nil {
		return false
	}
	shared := sharedDefaultTransport.Load()
	if shared == nil {
		return false
	}
	for {
		if rt == shared {
			return true
		}
		switch wrapped := rt.(type) {
		case *headerInjectingRoundTripper:
			if wrapped == nil {
				return false
			}
			rt = wrapped.base
		case *oauth2.Transport:
			if wrapped == nil {
				return false
			}
			rt = wrapped.Base
		default:
			return false
		}
	}
}

// CloseIdleConnectionsIfDedicated closes idle connections on client only when
// its underlying transport is a dedicated (non-shared) transport, preventing
// individual endpoint or pool cleanups from tearing down SharedDefaultTransport.
func CloseIdleConnectionsIfDedicated(client *http.Client) {
	if client == nil || isSharedDefaultTransport(client.Transport) {
		return
	}
	client.CloseIdleConnections()
}

// NewTransport creates a tuned HTTP transport suitable for high-concurrency LLM provider calls.
func NewTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1024,
		MaxIdleConnsPerHost:   256,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		WriteBufferSize:       64 << 10,
		ReadBufferSize:        64 << 10,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

// NewHTTPClient returns a tuned *http.Client backed by SharedDefaultTransport(),
// without a flat total timeout and with fail-closed cross-origin redirect protection.
// Callers should enforce request deadlines via context.Context.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport:     SharedDefaultTransport(),
		CheckRedirect: RejectCrossOriginRedirects,
	}
}

// ProxyConfig describes a parsed and validated outbound proxy configuration
// supporting http://, https://, socks5://, and socks5h:// URLs.
type ProxyConfig struct {
	URL    string `yaml:"proxy_url,omitempty" json:"proxy_url,omitempty"`
	Scheme string `yaml:"-" json:"-"`
	Host   string `yaml:"-" json:"-"`
}

// ParseProxyConfig validates proxyURL and returns a normalized ProxyConfig and parsed *url.URL.
// Empty proxyURL returns a zero ProxyConfig and nil *url.URL (meaning direct / environment proxy).
// Error messages never include embedded proxy credentials.
func ParseProxyConfig(proxyURL string) (ProxyConfig, *url.URL, error) {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return ProxyConfig{}, nil, nil
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return ProxyConfig{}, nil, fmt.Errorf("%w: proxy URL contains control characters", ErrInvalidProxyURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ProxyConfig{}, nil, fmt.Errorf("%w: malformed URL", ErrInvalidProxyURL)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ProxyConfig{}, nil, fmt.Errorf("%w: unsupported scheme %q (expected http, https, socks5, or socks5h)", ErrInvalidProxyURL, parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Hostname()) == "" {
		return ProxyConfig{}, nil, fmt.Errorf("%w: missing host", ErrInvalidProxyURL)
	}
	if port := parsed.Port(); port != "" {
		if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
			return ProxyConfig{}, nil, fmt.Errorf("%w: invalid port %q", ErrInvalidProxyURL, port)
		}
	}

	return ProxyConfig{
		URL:    trimmed,
		Scheme: scheme,
		Host:   parsed.Host,
	}, parsed, nil
}

// RedactProxyURL returns proxyURL with any embedded password masked for safe logging/diagnostics.
func RedactProxyURL(proxyURL string) string {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "<invalid-proxy-url>"
	}
	return parsed.Redacted()
}

// NewTransportWithProxy creates a fresh, isolated *http.Transport configured to route
// traffic through proxyURL (supporting http://, https://, socks5://, and socks5h://).
// When proxyURL is empty, it returns NewTransport(responseHeaderTimeout).
// Every call returns an independent transport with its own connection pool so accounts
// using different proxies never share TCP/TLS connections.
func NewTransportWithProxy(responseHeaderTimeout time.Duration, proxyURL string) (*http.Transport, error) {
	cfg, parsed, err := ParseProxyConfig(proxyURL)
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return NewTransport(responseHeaderTimeout), nil
	}

	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		DialContext:           baseDialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		WriteBufferSize:       64 << 10,
		ReadBufferSize:        64 << 10,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}

	switch cfg.Scheme {
	case "http", "https":
		proxyTarget := *parsed
		tr.Proxy = http.ProxyURL(&proxyTarget)
		return tr, nil

	case "socks5", "socks5h":
		var auth *proxy.Auth
		if parsed.User != nil {
			pw, _ := parsed.User.Password()
			auth = &proxy.Auth{
				User:     parsed.User.Username(),
				Password: pw,
			}
		}
		hostPort := parsed.Host
		if parsed.Port() == "" {
			hostPort = net.JoinHostPort(parsed.Hostname(), "1080")
		}
		socksDialer, err := proxy.SOCKS5("tcp", hostPort, auth, baseDialer)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to initialize SOCKS5 dialer for %s: %w", ErrInvalidProxyURL, hostPort, err)
		}
		// Never combine HTTP ProxyFromEnvironment with a SOCKS5 dialer.
		tr.Proxy = nil
		if ctxDialer, ok := socksDialer.(proxy.ContextDialer); ok {
			tr.DialContext = ctxDialer.DialContext
		} else {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return socksDialer.Dial(network, addr)
			}
		}
		return tr, nil

	default:
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidProxyURL, cfg.Scheme)
	}
}

// HTTPClientConfigurable is an optional interface implemented by provider endpoints
// that support replacing their standard and streaming HTTP clients (for example,
// to attach per-credential outbound proxies and custom headers).
type HTTPClientConfigurable interface {
	SetHTTPClients(client, streamClient *http.Client)
}

// Pre-allocated read-only HTTP header value slices to avoid per-request slice allocations
// and textproto.CanonicalMIMEHeaderKey calls on hot provider paths.
var (
	HeaderContentTypeJSON = []string{"application/json"}
	HeaderAcceptJSON      = []string{"application/json"}
	HeaderAcceptSSE       = []string{"text/event-stream"}
)

type fastReqBody struct {
	u   url.URL
	r   bytes.Reader
	raw []byte
}

func (f *fastReqBody) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *fastReqBody) Close() error               { return nil }
func (f *fastReqBody) getBody() (io.ReadCloser, error) {
	return &fastReqBody{r: *bytes.NewReader(f.raw), raw: f.raw}, nil
}

func isValidHTTPMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodGet, http.MethodDelete, http.MethodPut, http.MethodPatch, http.MethodHead, http.MethodOptions:
		return true
	}
	if len(method) == 0 {
		return false
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if isAlpha || isDigit {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

// NewHTTPRequestWithURL constructs an *http.Request directly from a pre-parsed *url.URL
// without calling url.Parse on every request. Callers must pass a fresh headers map with
// pre-canonicalized keys (or nil) and must not mutate body bytes while the request is in flight.
func NewHTTPRequestWithURL(ctx context.Context, method string, parsedURL *url.URL, body []byte, headers http.Header) (*http.Request, error) {
	return newFastHTTPRequestWithURL(ctx, method, parsedURL, body, headers, true)
}

// NewDirectHTTPRequestWithURL constructs an *http.Request directly from a pre-parsed *url.URL
// without allocating a GetBody closure, intended for use with DoHTTPRequest (which supplies
// replay bytes if a 307/308 redirect occurs).
func NewDirectHTTPRequestWithURL(ctx context.Context, method string, parsedURL *url.URL, body []byte, headers http.Header) (*http.Request, error) {
	return newFastHTTPRequestWithURL(ctx, method, parsedURL, body, headers, false)
}

func newFastHTTPRequestWithURL(
	ctx context.Context,
	method string,
	parsedURL *url.URL,
	body []byte,
	headers http.Header,
	withGetBody bool,
) (*http.Request, error) {
	if ctx == nil {
		return nil, errors.New("net/http: nil Context")
	}
	if method == "" {
		method = http.MethodGet
	}
	if !isValidHTTPMethod(method) {
		return nil, fmt.Errorf("net/http: invalid method %q", method)
	}
	if parsedURL == nil {
		return nil, errors.New("nil request URL")
	}
	if headers == nil {
		headers = make(http.Header)
	}
	var req http.Request
	if len(body) > 0 {
		fb := &fastReqBody{u: *parsedURL, raw: body}
		fb.r.Reset(body)
		req = http.Request{
			Method:        method,
			URL:           &fb.u,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        headers,
			Body:          fb,
			ContentLength: int64(len(body)),
			Host:          fb.u.Host,
		}
		if withGetBody {
			req.GetBody = fb.getBody
		}
	} else {
		u := *parsedURL
		req = http.Request{
			Method:     method,
			URL:        &u,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     headers,
			Host:       u.Host,
		}
	}
	return req.WithContext(ctx), nil
}

func isHTTPRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// DoHTTPRequest executes req using client. When client uses no cookie jar and no flat
// Timeout (the standard configuration for provider HTTP clients, which enforce deadlines
// via ctx), it invokes client.Transport.RoundTrip directly to avoid http.Client.Do's
// unconditional req.Header.Clone and makeHeadersCopier allocations while still enforcing
// redirect policies (including RejectCrossOriginRedirects) if a 3xx Location response arrives.
func DoHTTPRequest(client *http.Client, req *http.Request, replayBody []byte) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("nil HTTP request")
	}
	if client == nil {
		client = http.DefaultClient
	}
	if client.Jar != nil || client.Timeout > 0 {
		if client.Jar != nil && req.Header != nil {
			// Clone shared read-only headers before http.Client.Do attaches Cookie headers.
			req.Header = req.Header.Clone()
		}
		if len(replayBody) > 0 && req.GetBody == nil {
			if fb, ok := req.Body.(*fastReqBody); ok && fb != nil {
				req.GetBody = fb.getBody
			}
		}
		// #nosec G704 -- Callers construct req from validated provider endpoint URLs.
		return client.Do(req)
	}

	rt := client.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	resp, err := rt.RoundTrip(req)
	if err != nil || resp == nil || !isHTTPRedirectStatus(resp.StatusCode) {
		return resp, err
	}
	if resp.Header == nil || resp.Header.Get("Location") == "" {
		return resp, nil
	}
	return followHTTPRedirects(client, rt, req, resp, replayBody)
}

func followHTTPRedirects(
	client *http.Client,
	rt http.RoundTripper,
	origReq *http.Request,
	resp *http.Response,
	replayBody []byte,
) (*http.Response, error) {
	via := []*http.Request{origReq}
	curReq := origReq
	ctx := origReq.Context()

	for {
		loc := ""
		if resp.Header != nil {
			loc = resp.Header.Get("Location")
		}
		if loc == "" {
			return resp, nil
		}
		nextURL, err := curReq.URL.Parse(loc)
		if err != nil {
			DrainAndClose(resp.Body)
			return nil, err
		}

		nextMethod := curReq.Method
		var nextBody []byte
		switch resp.StatusCode {
		case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			nextBody = replayBody
		case http.StatusSeeOther:
			if nextMethod != http.MethodHead {
				nextMethod = http.MethodGet
			}
		default: // 301, 302
			if nextMethod != http.MethodGet && nextMethod != http.MethodHead {
				nextMethod = http.MethodGet
			}
		}

		nextHeaders := origReq.Header.Clone()
		if !SameOrigin(origReq.URL, nextURL) {
			nextHeaders.Del("Authorization")
			nextHeaders.Del("Www-Authenticate")
			nextHeaders.Del("Cookie")
			nextHeaders.Del("Cookie2")
			nextHeaders.Del("Proxy-Authorization")
			nextHeaders.Del("Api-Key")
			nextHeaders.Del("X-Api-Key")
		}
		nextReq, err := newFastHTTPRequestWithURL(ctx, nextMethod, nextURL, nextBody, nextHeaders, false)
		if err != nil {
			DrainAndClose(resp.Body)
			return nil, err
		}

		if client.CheckRedirect != nil {
			if checkErr := client.CheckRedirect(nextReq, via); checkErr != nil {
				if errors.Is(checkErr, http.ErrUseLastResponse) {
					return resp, nil
				}
				DrainAndClose(resp.Body)
				return nil, checkErr
			}
		} else if len(via) >= 10 {
			DrainAndClose(resp.Body)
			return nil, errors.New("stopped after 10 redirects")
		}

		DrainAndClose(resp.Body)
		via = append(via, nextReq)
		curReq = nextReq

		resp, err = rt.RoundTrip(nextReq)
		if err != nil || resp == nil || !isHTTPRedirectStatus(resp.StatusCode) {
			return resp, err
		}
	}
}

type headerInjectingRoundTripper struct {
	base    http.RoundTripper
	headers map[string][]string
}

// NewHeaderInjectingRoundTripper wraps base so every outbound request receives a
// sanitized set of extra headers without mutating the caller's *http.Request or
// clobbering existing non-empty request-specific headers.
// If base is nil, http.DefaultTransport is used. If headers contains no valid
// entries, base is returned unchanged. The returned RoundTripper is safe for
// concurrent use and delegates CloseIdleConnections to base when supported.
func NewHeaderInjectingRoundTripper(base http.RoundTripper, headers map[string]string) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if len(headers) == 0 {
		return base
	}
	sanitized := make(map[string][]string, len(headers))
	for k, v := range headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || strings.ContainsAny(trimmedKey, "\r\n: \t") {
			continue
		}
		canonicalKey := http.CanonicalHeaderKey(trimmedKey)
		cleanVal := strings.TrimSpace(headerValueSanitizer.Replace(v))
		if cleanVal == "" {
			continue
		}
		sanitized[canonicalKey] = []string{cleanVal}
	}
	if len(sanitized) == 0 {
		return base
	}
	return &headerInjectingRoundTripper{
		base:    base,
		headers: sanitized,
	}
}

func (rt *headerInjectingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("nil HTTP request")
	}
	if len(rt.headers) == 0 {
		return rt.base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header, len(rt.headers))
	}
	for k, vals := range rt.headers {
		if existing := clone.Header[k]; len(existing) == 0 || existing[0] == "" {
			clone.Header[k] = vals
		}
	}
	return rt.base.RoundTrip(clone)
}

// CloseIdleConnections delegates idle connection cleanup to the wrapped RoundTripper
// when supported, skipping the process-wide SharedDefaultTransport so closing one
// direct client never tears down shared pooled connections.
func (rt *headerInjectingRoundTripper) CloseIdleConnections() {
	if isSharedDefaultTransport(rt.base) {
		return
	}
	type closeIdler interface {
		CloseIdleConnections()
	}
	if ci, ok := rt.base.(closeIdler); ok {
		ci.CloseIdleConnections()
	}
}

// NewHTTPClientWithOptions returns a tuned *http.Client configured for proxyURL
// (http://, https://, socks5://, socks5h://), optional custom outbound headers
// injected safely without clobbering existing request headers, strict fail-closed
// cross-origin redirect protection, and no flat total request timeout.
// When proxyURL is empty, SharedDefaultTransport() is reused; when proxyURL is
// non-empty, an isolated *http.Transport is allocated for per-account isolation.
func NewHTTPClientWithOptions(proxyURL string, extraHeaders map[string]string) (*http.Client, error) {
	var base http.RoundTripper
	if strings.TrimSpace(proxyURL) == "" {
		base = SharedDefaultTransport()
	} else {
		tr, err := NewTransportWithProxy(60*time.Second, proxyURL)
		if err != nil {
			return nil, err
		}
		base = tr
	}
	return &http.Client{
		Transport:     NewHeaderInjectingRoundTripper(base, extraHeaders),
		CheckRedirect: RejectCrossOriginRedirects,
	}, nil
}

// NewStreamHTTPClientWithOptions returns a tuned *http.Client for long-lived streaming
// responses configured for proxyURL, optional custom outbound headers, a generous
// response header timeout, fail-closed cross-origin redirect protection, and no flat
// total request timeout.
// When proxyURL is empty, SharedDefaultTransport() is reused; when proxyURL is
// non-empty, an isolated *http.Transport is allocated for per-account isolation.
func NewStreamHTTPClientWithOptions(proxyURL string, extraHeaders map[string]string) (*http.Client, error) {
	var base http.RoundTripper
	if strings.TrimSpace(proxyURL) == "" {
		base = SharedDefaultTransport()
	} else {
		tr, err := NewTransportWithProxy(120*time.Second, proxyURL)
		if err != nil {
			return nil, err
		}
		base = tr
	}
	return &http.Client{
		Transport:     NewHeaderInjectingRoundTripper(base, extraHeaders),
		CheckRedirect: RejectCrossOriginRedirects,
	}, nil
}

// NewHTTPClientWithProxy returns a tuned *http.Client configured for proxyURL
// (http://, https://, socks5://, socks5h://) with strict fail-closed cross-origin
// redirect protection and no flat total request timeout.
func NewHTTPClientWithProxy(proxyURL string) (*http.Client, error) {
	return NewHTTPClientWithOptions(proxyURL, nil)
}

// NewStreamHTTPClientWithProxy returns a tuned *http.Client for long-lived streaming
// responses configured for proxyURL, with a generous response header timeout,
// fail-closed cross-origin redirect protection, and no flat total request timeout.
func NewStreamHTTPClientWithProxy(proxyURL string) (*http.Client, error) {
	return NewStreamHTTPClientWithOptions(proxyURL, nil)
}

// NewStreamHTTPClient returns a tuned *http.Client backed by SharedDefaultTransport()
// for long-lived streaming responses with a generous response header timeout,
// fail-closed cross-origin redirect protection, and no flat total request timeout.
func NewStreamHTTPClient() *http.Client {
	return &http.Client{
		Transport:     SharedDefaultTransport(),
		CheckRedirect: RejectCrossOriginRedirects,
	}
}

const (
	defaultPooledBufferCap = 4 << 10
	maxPooledBufferCap     = 256 << 10
)

var (
	headerValueSanitizer = strings.NewReplacer("\r", "", "\n", "")
	headerParamSanitizer = strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "")

	sharedBufferPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, defaultPooledBufferCap))
		},
	}

	sharedJSONBufferPool = sync.Pool{
		New: func() any {
			jb := &JSONBuffer{}
			jb.buf.Grow(defaultPooledBufferCap)
			jb.enc = json.NewEncoder(&jb.buf)
			jb.enc.SetEscapeHTML(false)
			return jb
		},
	}

	drainScratchPool = sync.Pool{
		New: func() any {
			return new([512]byte)
		},
	}
)

// JSONBuffer pairs a pooled bytes.Buffer with a pre-bound goccy/go-json Encoder
// (with HTML escaping disabled) so hot JSON request marshaling avoids allocating
// a new *json.Encoder on every call.
type JSONBuffer struct {
	buf bytes.Buffer
	enc *json.Encoder
}

// AcquireJSONBuffer returns a reset *JSONBuffer from the process-wide pool.
func AcquireJSONBuffer() *JSONBuffer {
	if jb, ok := sharedJSONBufferPool.Get().(*JSONBuffer); ok && jb != nil {
		jb.buf.Reset()
		return jb
	}
	jb := &JSONBuffer{}
	jb.buf.Grow(defaultPooledBufferCap)
	jb.enc = json.NewEncoder(&jb.buf)
	jb.enc.SetEscapeHTML(false)
	return jb
}

// Encode marshals v into jb without HTML escaping, strips the trailing newline,
// and returns the encoded byte slice aliased to jb's internal buffer.
func (jb *JSONBuffer) Encode(v any) ([]byte, error) {
	jb.buf.Reset()
	if err := jb.enc.Encode(v); err != nil {
		return nil, err
	}
	b := jb.buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		jb.buf.Truncate(len(b) - 1)
		b = jb.buf.Bytes()
	}
	return b, nil
}

// Buffer returns the underlying *bytes.Buffer for callers that append extra JSON fields.
func (jb *JSONBuffer) Buffer() *bytes.Buffer {
	return &jb.buf
}

// Bytes returns the current encoded bytes stored in jb.
func (jb *JSONBuffer) Bytes() []byte {
	return jb.buf.Bytes()
}

// Release resets jb and returns it to the pool unless its backing array exceeds maxPooledBufferCap.
func (jb *JSONBuffer) Release() {
	if jb == nil {
		return
	}
	if jb.buf.Cap() > maxPooledBufferCap {
		return
	}
	jb.buf.Reset()
	sharedJSONBufferPool.Put(jb)
}

// AcquireBuffer returns a reset *bytes.Buffer from a process-wide pool.
func AcquireBuffer() *bytes.Buffer {
	if buf, ok := sharedBufferPool.Get().(*bytes.Buffer); ok && buf != nil {
		buf.Reset()
		return buf
	}
	return bytes.NewBuffer(make([]byte, 0, defaultPooledBufferCap))
}

// ReleaseBuffer returns buf to the process-wide pool unless its backing array exceeds maxPooledBufferCap.
func ReleaseBuffer(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	if buf.Cap() > maxPooledBufferCap {
		return
	}
	buf.Reset()
	sharedBufferPool.Put(buf)
}

func readBoundedIntoBuffer(buf *bytes.Buffer, r io.Reader, maxBytes int64) error {
	emptyReads := 0
	for {
		if buf.Cap()-buf.Len() < 512 {
			buf.Grow(512)
		}
		avail := buf.AvailableBuffer()
		remaining := maxBytes + 1 - int64(buf.Len())
		if remaining <= 0 {
			return fmt.Errorf("response body exceeded limit of %d bytes", maxBytes)
		}
		if int64(cap(avail)) > remaining {
			avail = avail[:remaining]
		} else {
			avail = avail[:cap(avail)]
		}
		n, err := r.Read(avail)
		if n > 0 {
			emptyReads = 0
			_, _ = buf.Write(avail[:n])
			if int64(buf.Len()) > maxBytes {
				return fmt.Errorf("response body exceeded limit of %d bytes", maxBytes)
			}
		} else if err == nil {
			emptyReads++
			if emptyReads >= 100 {
				return io.ErrNoProgress
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// ReadBoundedBody reads at most maxBytes from r. If maxBytes <= 0, MaxResponseBodyBytes is used.
// If the stream exceeds maxBytes, an error is returned (fail-closed).
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response reader is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxResponseBodyBytes
	}
	buf := AcquireBuffer()
	defer ReleaseBuffer(buf)

	if err := readBoundedIntoBuffer(buf, r, maxBytes); err != nil {
		return nil, err
	}
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out, nil
}

// DecodeBoundedJSON reads at most maxBytes from r into a pooled buffer and unmarshals JSON
// directly into dst using goccy/go-json, avoiding intermediate slice copies on sync responses.
func DecodeBoundedJSON(r io.Reader, maxBytes int64, dst any) error {
	if r == nil {
		return fmt.Errorf("response reader is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxResponseBodyBytes
	}
	buf := AcquireBuffer()
	defer ReleaseBuffer(buf)

	if err := readBoundedIntoBuffer(buf, r, maxBytes); err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}
	if err := json.Unmarshal(buf.Bytes(), dst); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// DrainAndClose drains a bounded remainder of body and closes it so HTTP keep-alive connections can be reused.
func DrainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	scratchPtr, _ := drainScratchPool.Get().(*[512]byte)
	if scratchPtr == nil {
		scratchPtr = new([512]byte)
	}
	var drained int64
	for drained < MaxErrorBodyBytes {
		chunk := scratchPtr[:]
		if rem := MaxErrorBodyBytes - drained; int64(len(chunk)) > rem {
			chunk = chunk[:rem]
		}
		n, err := body.Read(chunk)
		drained += int64(n)
		if err != nil || n == 0 {
			break
		}
	}
	drainScratchPool.Put(scratchPtr)
	_ = body.Close()
}

// HTTPStatusError represents a structured non-2xx HTTP response from an upstream provider.
type HTTPStatusError struct {
	StatusCode int
	Code       string
	Type       string
	Message    string
	RetryAfter time.Duration
}

// Error formats HTTPStatusError concisely without leaking raw payloads.
// HTTP 429 responses preserve the "quota" keyword for backwards-compatible log/breaker checks.
func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	detail := e.Message
	if detail == "" {
		detail = e.Code
	}
	if detail == "" {
		detail = e.Type
	}
	if e.StatusCode == 0 {
		if e.Code != "" && e.Message != "" && e.Code != e.Message {
			return fmt.Sprintf("%s: %s", e.Code, e.Message)
		}
		if detail != "" {
			return detail
		}
		return "upstream error"
	}
	if e.StatusCode == http.StatusTooManyRequests {
		if detail != "" {
			return fmt.Sprintf("quota exceeded (status %d): %s", e.StatusCode, detail)
		}
		return fmt.Sprintf("quota exceeded (status %d)", e.StatusCode)
	}
	if detail != "" {
		return fmt.Sprintf("unexpected status code: %d: %s", e.StatusCode, detail)
	}
	return fmt.Sprintf("unexpected status code: %d", e.StatusCode)
}

// IsRateLimit returns true ONLY for HTTP 429 or verified upstream throttling codes
// (rate_limit_exceeded, RESOURCE_EXHAUSTED, overloaded_error, throttling_exception).
func (e *HTTPStatusError) IsRateLimit() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusTooManyRequests {
		return true
	}
	return isVerifiedThrottlingCode(e.Code) || isVerifiedThrottlingCode(e.Type)
}

// IsClientError reports whether the status code represents a non-retryable 4xx client error
// (excluding 408 Request Timeout and 429 Too Many Requests).
func (e *HTTPStatusError) IsClientError() bool {
	if e == nil {
		return false
	}
	return e.StatusCode >= http.StatusBadRequest &&
		e.StatusCode < http.StatusInternalServerError &&
		e.StatusCode != http.StatusTooManyRequests &&
		e.StatusCode != http.StatusRequestTimeout
}

// IsRetryable reports whether the status code represents a transient upstream condition
// (429 Too Many Requests, 408 Request Timeout, or 5xx Server Error).
func (e *HTTPStatusError) IsRetryable() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode >= http.StatusInternalServerError
}

func isVerifiedThrottlingCode(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "rate_limit_exceeded", "resource_exhausted", "overloaded_error", "throttling_exception":
		return true
	default:
		return false
	}
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date) relative to now.
// Non-positive or unparseable values return 0; values exceeding MaxRetryAfter are capped at MaxRetryAfter.
func ParseRetryAfter(header string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}

	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		maxSecs := int64(MaxRetryAfter / time.Second)
		if secs >= maxSecs {
			return MaxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}

	if parsedTime, err := http.ParseTime(trimmed); err == nil {
		d := parsedTime.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > MaxRetryAfter {
			return MaxRetryAfter
		}
		return d
	}

	return 0
}

// IsRateLimitError inspects err (including wrapped errors) and reports whether it is a verified
// upstream rate-limit or throttling error, along with any parsed Retry-After duration.
func IsRateLimitError(err error) (retryAfter time.Duration, ok bool) {
	if err == nil {
		return 0, false
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr != nil && statusErr.IsRateLimit() {
		return statusErr.RetryAfter, true
	}
	return 0, false
}

// CheckHTTPStatus verifies a 2xx HTTP status code. For non-2xx responses it reads a bounded
// error body (without logging raw payloads), parses Retry-After and structured JSON error fields,
// and returns a typed *HTTPStatusError.
func CheckHTTPStatus(resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("nil HTTP response")
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	var raw []byte
	if resp.Body != nil {
		raw, _ = ReadBoundedBody(resp.Body, MaxErrorBodyBytes)
	}
	code, errType, msg := extractStructuredError(raw)

	var retryAfter time.Duration
	if resp.Header != nil {
		retryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}

	return &HTTPStatusError{
		StatusCode: resp.StatusCode,
		Code:       code,
		Type:       errType,
		Message:    msg,
		RetryAfter: retryAfter,
	}
}

func extractStructuredError(raw []byte) (code, errType, message string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "", ""
	}

	// Prefer structured error fields from common JSON error envelopes.
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Code    any             `json:"code"`
		Type    string          `json:"type"`
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		if len(envelope.Error) > 0 && !bytes.Equal(bytes.TrimSpace(envelope.Error), []byte("null")) {
			var errObj struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Status  string `json:"status"`
			}
			if err := json.Unmarshal(envelope.Error, &errObj); err == nil {
				code = extractErrorCode(errObj.Code, errObj.Status)
				errType = sanitizeSnippet(errObj.Type)
				message = sanitizeSnippet(errObj.Message)
				if code == "" {
					code = extractErrorCode(envelope.Code, envelope.Status)
				}
				if errType == "" && !strings.EqualFold(strings.TrimSpace(envelope.Type), "error") {
					errType = sanitizeSnippet(envelope.Type)
				}
				if message == "" {
					if envelope.Message != "" {
						message = sanitizeSnippet(envelope.Message)
					} else if envelope.Detail != "" {
						message = sanitizeSnippet(envelope.Detail)
					}
				}
				return code, errType, message
			}

			var errStr string
			if err := json.Unmarshal(envelope.Error, &errStr); err == nil && errStr != "" {
				code = extractErrorCode(envelope.Code, envelope.Status)
				if !strings.EqualFold(strings.TrimSpace(envelope.Type), "error") {
					errType = sanitizeSnippet(envelope.Type)
				}
				return code, errType, sanitizeSnippet(errStr)
			}
		}

		code = extractErrorCode(envelope.Code, envelope.Status)
		if !strings.EqualFold(strings.TrimSpace(envelope.Type), "error") {
			errType = sanitizeSnippet(envelope.Type)
		}
		if envelope.Message != "" {
			return code, errType, sanitizeSnippet(envelope.Message)
		}
		if envelope.Detail != "" {
			return code, errType, sanitizeSnippet(envelope.Detail)
		}
		if code != "" || errType != "" {
			return code, errType, ""
		}
	}

	return "", "", sanitizeSnippet(trimmed)
}

func extractErrorCode(codeVal any, status string) string {
	switch v := codeVal.(type) {
	case string:
		if s := sanitizeSnippet(v); s != "" {
			return s
		}
	case float64:
		// Prefer symbolic status (e.g., Google's "RESOURCE_EXHAUSTED") over numeric codes when present.
		if s := sanitizeSnippet(status); s != "" {
			return s
		}
		return strconv.FormatInt(int64(v), 10)
	}
	return sanitizeSnippet(status)
}

func sanitizeSnippet(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) > MaxErrorSnippetBytes {
		return s[:MaxErrorSnippetBytes] + "..."
	}
	return s
}

var (
	sseScannerBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, InitialSSEScannerBytes)
			return &buf
		},
	}

	sseReaderPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, InitialSSEScannerBytes)
		},
	}

	sseDataPrefixSpace = []byte("data: ")
	sseDataPrefix      = []byte("data:")
	sseDoneMarker      = []byte("[DONE]")
	sseNullLiteral     = []byte("null")
	sseErrorKeyNeedle  = []byte(`"error"`)
)

func acquireSSEReader(r io.Reader) *bufio.Reader {
	br, ok := sseReaderPool.Get().(*bufio.Reader)
	if !ok || br == nil {
		return bufio.NewReaderSize(r, InitialSSEScannerBytes)
	}
	br.Reset(r)
	return br
}

func releaseSSEReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(nil)
	sseReaderPool.Put(br)
}

// AcquireSSEReader returns a pooled 64 KiB *bufio.Reader bound to r and an idempotent release func.
func AcquireSSEReader(r io.Reader) (*bufio.Reader, func()) {
	br := acquireSSEReader(r)
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			releaseSSEReader(br)
		})
	}
	return br, release
}

func trimSSELineEnding(b []byte) []byte {
	n := len(b)
	if n > 0 && b[n-1] == '\n' {
		n--
	}
	if n > 0 && b[n-1] == '\r' {
		n--
	}
	return b[:n]
}

func trimASCIIWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}

// ReadSSELine reads a single CR/LF-terminated line from br without allocating when the line
// fits within br's 64 KiB buffer. Lines longer than 64 KiB spill into overflow up to MaxSSEScannerBytes.
// The returned slice aliases br's internal buffer or overflow and is valid until the next ReadSSELine call.
func ReadSSELine(br *bufio.Reader, overflow *bytes.Buffer) (line []byte, hasLine bool, err error) {
	frag, readErr := br.ReadSlice('\n')
	if readErr == nil {
		return trimSSELineEnding(frag), true, nil
	}
	if errors.Is(readErr, io.EOF) {
		if len(frag) == 0 {
			return nil, false, io.EOF
		}
		return trimSSELineEnding(frag), true, io.EOF
	}
	if !errors.Is(readErr, bufio.ErrBufferFull) {
		return nil, false, readErr
	}

	overflow.Reset()
	if len(frag) > MaxSSEScannerBytes {
		return nil, false, bufio.ErrTooLong
	}
	_, _ = overflow.Write(frag)
	for errors.Is(readErr, bufio.ErrBufferFull) {
		frag, readErr = br.ReadSlice('\n')
		if overflow.Len()+len(frag) > MaxSSEScannerBytes {
			return nil, false, bufio.ErrTooLong
		}
		_, _ = overflow.Write(frag)
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, false, readErr
	}
	return trimSSELineEnding(overflow.Bytes()), true, readErr
}

// NewSSEScanner returns a *bufio.Scanner configured with a 4 MiB maximum token size
// so large JSON or tool-call SSE events do not fail with bufio.ErrTooLong.
func NewSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, InitialSSEScannerBytes), MaxSSEScannerBytes)
	return scanner
}

// NewPooledSSEScanner returns a *bufio.Scanner backed by a pooled 64 KiB initial
// buffer (with a 4 MiB maximum token size) and an idempotent release function
// that clears and returns the buffer to the pool once scanning finishes.
func NewPooledSSEScanner(r io.Reader) (*bufio.Scanner, func()) {
	bufPtr, ok := sseScannerBufPool.Get().(*[]byte)
	if !ok || bufPtr == nil || cap(*bufPtr) < InitialSSEScannerBytes {
		buf := make([]byte, InitialSSEScannerBytes)
		bufPtr = &buf
	}
	buf := (*bufPtr)[:InitialSSEScannerBytes]
	scanner := bufio.NewScanner(r)
	scanner.Buffer(buf, MaxSSEScannerBytes)
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if cap(*bufPtr) == InitialSSEScannerBytes {
				clear((*bufPtr)[:cap(*bufPtr)])
				sseScannerBufPool.Put(bufPtr)
			}
		})
	}
	return scanner, release
}

type idleTimeoutReadCloser struct {
	ctx              context.Context
	rc               io.ReadCloser
	timeout          time.Duration
	closeMu          sync.Mutex
	underlyingClosed bool
	closeErr         error
	timedOut         atomic.Bool
	closed           atomic.Bool
	inRead           atomic.Bool
	activity         atomic.Uint64

	mu      sync.Mutex
	lastSeq uint64
	timer   *time.Timer
	stopCtx func() bool
}

var idleReaderPool = sync.Pool{}

// NewIdleTimeoutReadCloser wraps rc so silently stalled reads fail closed with
// ErrStreamIdleTimeout after timeout while actively streaming reads avoid per-read
// mutex locks, time.Now syscalls, and timer heap resets.
func NewIdleTimeoutReadCloser(ctx context.Context, rc io.ReadCloser, timeout time.Duration) io.ReadCloser {
	return newIdleTimeoutReadCloser(ctx, rc, timeout)
}

// AcquireIdleTimeoutReadCloser returns a pooled idle-timeout reader wrapping rc along with
// an idempotent release function that closes rc and recycles the reader and timer when safe.
func AcquireIdleTimeoutReadCloser(ctx context.Context, rc io.ReadCloser, timeout time.Duration) (io.ReadCloser, func()) {
	r := acquireIdleTimeoutReadCloser(ctx, rc, timeout)
	var once sync.Once
	release := func() {
		once.Do(func() {
			r.closeAndRecycle()
		})
	}
	return r, release
}

func acquireIdleTimeoutReadCloser(ctx context.Context, rc io.ReadCloser, timeout time.Duration) *idleTimeoutReadCloser {
	if ctx == nil {
		ctx = context.Background()
	}
	if pooled, ok := idleReaderPool.Get().(*idleTimeoutReadCloser); ok && pooled != nil {
		pooled.ctx = ctx
		pooled.rc = rc
		pooled.timeout = timeout
		pooled.underlyingClosed = false
		pooled.closeErr = nil
		pooled.timedOut.Store(false)
		pooled.closed.Store(false)
		pooled.inRead.Store(false)
		pooled.activity.Store(0)
		pooled.lastSeq = 0
		pooled.stopCtx = nil
		pooled.timer.Reset(timeout)
		if ctx.Done() != nil && ctx.Err() == nil {
			pooled.stopCtx = context.AfterFunc(ctx, pooled.onContextDone)
		}
		return pooled
	}
	return newIdleTimeoutReadCloser(ctx, rc, timeout)
}

func newIdleTimeoutReadCloser(ctx context.Context, rc io.ReadCloser, timeout time.Duration) *idleTimeoutReadCloser {
	if ctx == nil {
		ctx = context.Background()
	}
	r := &idleTimeoutReadCloser{
		ctx:     ctx,
		rc:      rc,
		timeout: timeout,
	}
	r.timer = time.AfterFunc(timeout, r.onIdleTimeout)
	if ctx.Done() != nil && ctx.Err() == nil {
		r.stopCtx = context.AfterFunc(ctx, r.onContextDone)
	}
	return r
}

func (r *idleTimeoutReadCloser) onIdleTimeout() {
	r.mu.Lock()
	if r.closed.Load() || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	cur := r.activity.Load()
	if cur != r.lastSeq || !r.inRead.Load() {
		r.lastSeq = cur
		r.timer.Reset(r.timeout)
		r.mu.Unlock()
		return
	}
	r.timedOut.Store(true)
	r.mu.Unlock()
	_ = r.closeUnderlying()
}

func (r *idleTimeoutReadCloser) onContextDone() {
	_ = r.closeUnderlying()
}

func (r *idleTimeoutReadCloser) closeUnderlying() error {
	r.closeMu.Lock()
	if !r.underlyingClosed {
		r.underlyingClosed = true
		if r.rc != nil {
			r.closeErr = r.rc.Close()
		}
	}
	err := r.closeErr
	r.closeMu.Unlock()
	return err
}

func (r *idleTimeoutReadCloser) closeInternal() (timerStopped bool, ctxStopped bool, err error) {
	r.closed.Store(true)
	r.mu.Lock()
	if r.timer != nil {
		timerStopped = r.timer.Stop()
	}
	stopCtx := r.stopCtx
	r.stopCtx = nil
	r.mu.Unlock()

	ctxStopped = true
	if stopCtx != nil {
		ctxStopped = stopCtx()
	}
	err = r.closeUnderlying()
	return timerStopped, ctxStopped, err
}

func (r *idleTimeoutReadCloser) closeAndRecycle() {
	timerStopped, ctxStopped, _ := r.closeInternal()
	if timerStopped && ctxStopped && !r.timedOut.Load() && r.timer != nil {
		r.ctx = nil
		r.rc = nil
		r.closeErr = nil
		idleReaderPool.Put(r)
	}
}

func (r *idleTimeoutReadCloser) Close() error {
	_, _, err := r.closeInternal()
	return err
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	if r.timedOut.Load() {
		return 0, ErrStreamIdleTimeout
	}
	if err := r.ctx.Err(); err != nil {
		_ = r.Close()
		return 0, err
	}
	if r.closed.Load() {
		if r.timedOut.Load() {
			return 0, ErrStreamIdleTimeout
		}
		return 0, io.ErrClosedPipe
	}

	r.inRead.Store(true)
	if r.closed.Load() {
		r.inRead.Store(false)
		if r.timedOut.Load() {
			return 0, ErrStreamIdleTimeout
		}
		return 0, io.ErrClosedPipe
	}

	n, err := r.rc.Read(p)
	r.inRead.Store(false)
	if n > 0 {
		r.activity.Add(1)
	}

	if r.timedOut.Load() && (err != nil || n == 0) {
		return n, ErrStreamIdleTimeout
	}
	return n, err
}

// sseStreamResponseWire mirrors openai.ChatCompletionStreamResponse without openai.MessageDelta's
// custom encoding/json UnmarshalJSON hook so goccy/go-json decodes every SSE chunk in a single pass.
type sseStreamResponseWire struct {
	Id                string                 `json:"id"`
	Object            string                 `json:"object"`
	Created           int64                  `json:"created"`
	Model             string                 `json:"model"`
	ServiceTier       *string                `json:"service_tier,omitempty"`
	SystemFingerprint string                 `json:"system_fingerprint"`
	Choices           []sseStreamChoiceDelta `json:"choices"`
	Usage             *openai.Usage          `json:"usage,omitempty"`
}

type sseStreamChoiceDelta struct {
	Index        int32                 `json:"index"`
	Delta        sseStreamMessageDelta `json:"delta"`
	Logprobs     *openai.Logprobs      `json:"logprobs,omitempty"`
	FinishReason *string               `json:"finish_reason"`
}

type sseStreamMessageDelta struct {
	Role             *string                `json:"role,omitempty"`
	Content          *string                `json:"content,omitempty"`
	ReasoningContent *string                `json:"reasoning_content,omitempty"`
	Reasoning        *string                `json:"reasoning,omitempty"`
	ThoughtSignature *string                `json:"thought_signature,omitempty"`
	Refusal          *string                `json:"refusal,omitempty"`
	ToolCalls        []openai.ToolCallDelta `json:"tool_calls,omitempty"`
	FunctionCall     *openai.FunctionCall   `json:"function_call,omitempty"`
	Audio            *openai.AudioResponse  `json:"audio,omitempty"`
}

// StreamOpenAICompatibleSSE reads an OpenAI-compatible Server-Sent Events stream from body
// using DefaultStreamIdleTimeout as the per-read idle deadline.
func StreamOpenAICompatibleSSE(
	ctx context.Context,
	body io.ReadCloser,
	respCh chan<- *openai.ChatCompletionStreamResponse,
	errCh chan<- error,
) {
	StreamOpenAICompatibleSSEWithIdleTimeout(ctx, body, DefaultStreamIdleTimeout, respCh, errCh)
}

// StreamOpenAICompatibleSSEWithIdleTimeout reads an OpenAI-compatible Server-Sent Events stream
// from body, enforcing a per-read idleTimeout so active streams can run indefinitely while
// silently stalled upstreams fail closed with ErrStreamIdleTimeout.
// It checks top-level "error" frames first, fails closed on malformed JSON, and rejects
// premature EOF without [DONE] or a choice finish_reason with ErrStreamTruncated.
func StreamOpenAICompatibleSSEWithIdleTimeout(
	ctx context.Context,
	body io.ReadCloser,
	idleTimeout time.Duration,
	respCh chan<- *openai.ChatCompletionStreamResponse,
	errCh chan<- error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	if body == nil {
		sendStreamErr(errCh, fmt.Errorf("nil stream body"))
		return
	}
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}

	idleReader := acquireIdleTimeoutReadCloser(ctx, body, idleTimeout)
	defer idleReader.closeAndRecycle()

	br := acquireSSEReader(idleReader)
	defer releaseSSEReader(br)

	var (
		overflow       bytes.Buffer
		unescapeBuf    []byte
		intern         sseStringInterner
		slab           *sseChunkSlab
		wireChoicesBuf [4]sseStreamChoiceDelta
		wire           sseStreamResponseWire
		sawDone        bool
		sawFinish      bool
		sawAnyChunk    bool
		readErr        error
	)

	for {
		line, hasLine, err := ReadSSELine(br, &overflow)
		if hasLine {
			if ctx.Err() != nil {
				return
			}
			if len(line) > 0 && line[0] != ':' {
				var data []byte
				hasData := false
				switch {
				case bytes.HasPrefix(line, sseDataPrefixSpace):
					data = line[len(sseDataPrefixSpace):]
					hasData = true
				case bytes.HasPrefix(line, sseDataPrefix):
					data = line[len(sseDataPrefix):]
					hasData = true
				}
				if hasData {
					raw := trimASCIIWhitespace(data)
					if len(raw) > 0 {
						if bytes.Equal(raw, sseDoneMarker) {
							sawDone = true
							break
						}

						// 1. Error-first probe: emit and abort immediately on any non-null top-level "error" field,
						// even if id/choices/usage are also present (e.g., OpenRouter mid-stream errors).
						// Gated behind bytes.Contains so normal chunks decode in a single JSON pass.
						if bytes.Contains(raw, sseErrorKeyNeedle) {
							var errProbe struct {
								Error json.RawMessage `json:"error"`
							}
							if uErr := json.Unmarshal(raw, &errProbe); uErr != nil {
								sendStreamErr(errCh, fmt.Errorf("upstream stream decode error: %w", uErr))
								return
							}
							if trimmedErr := trimASCIIWhitespace(errProbe.Error); len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, sseNullLiteral) {
								sendStreamErr(errCh, buildSSEInlineError(raw, trimmedErr))
								return
							}
						} else if fastResp, fastFinish, ok := fastParseOpenAISSEChunk(raw, &intern, &slab, &unescapeBuf); ok {
							// 2a. Zero-reflection fast path for single-choice text/reasoning chunks with string interning and batch-16 slabbing.
							if fastFinish {
								sawFinish = true
							}
							sawAnyChunk = true
							select {
							case respCh <- fastResp:
							case <-ctx.Done():
								return
							}
							if err != nil {
								if !errors.Is(err, io.EOF) {
									readErr = err
								}
								break
							}
							continue
						}

						// 2b. Full goccy/go-json decode for complex chunks (usage, tool_calls, logprobs, multi-choice, \u escapes)
						// and strict fail-closed rejection of corrupt or schema-mismatched frames.
						wire = sseStreamResponseWire{Choices: wireChoicesBuf[:0]}
						if uErr := json.Unmarshal(raw, &wire); uErr != nil {
							sendStreamErr(errCh, fmt.Errorf("upstream stream decode error: %w", uErr))
							return
						}

						var streamResponse *openai.ChatCompletionStreamResponse
						if len(wire.Choices) == 1 {
							slot := nextSSEChunkSlot(&slab)
							slot.resp = openai.ChatCompletionStreamResponse{
								Id:                intern.internIDStr(wire.Id),
								Object:            intern.internObjectStr(wire.Object),
								Created:           wire.Created,
								Model:             intern.internModelStr(wire.Model),
								ServiceTier:       wire.ServiceTier,
								SystemFingerprint: intern.internFingerprintStr(wire.SystemFingerprint),
								Usage:             wire.Usage,
							}
							wc := &wire.Choices[0]
							rc := wc.Delta.ReasoningContent
							if (rc == nil || *rc == "") && wc.Delta.Reasoning != nil {
								if rc == nil || *wc.Delta.Reasoning != "" {
									rc = wc.Delta.Reasoning
								}
							}
							slot.choice[0] = openai.ChoiceDelta{
								Index: wc.Index,
								Delta: openai.MessageDelta{
									Role:             wc.Delta.Role,
									Content:          wc.Delta.Content,
									ReasoningContent: rc,
									ThoughtSignature: wc.Delta.ThoughtSignature,
									Refusal:          wc.Delta.Refusal,
									ToolCalls:        wc.Delta.ToolCalls,
									FunctionCall:     wc.Delta.FunctionCall,
									Audio:            wc.Delta.Audio,
								},
								Logprobs:     wc.Logprobs,
								FinishReason: wc.FinishReason,
							}
							if !sawFinish && wc.FinishReason != nil && strings.TrimSpace(*wc.FinishReason) != "" {
								sawFinish = true
							}
							slot.resp.Choices = slot.choice[:]
							streamResponse = &slot.resp
							wireChoicesBuf[0] = sseStreamChoiceDelta{}
						} else {
							streamResponse = &openai.ChatCompletionStreamResponse{
								Id:                intern.internIDStr(wire.Id),
								Object:            intern.internObjectStr(wire.Object),
								Created:           wire.Created,
								Model:             intern.internModelStr(wire.Model),
								ServiceTier:       wire.ServiceTier,
								SystemFingerprint: intern.internFingerprintStr(wire.SystemFingerprint),
								Usage:             wire.Usage,
							}
							if len(wire.Choices) > 0 {
								choices := make([]openai.ChoiceDelta, len(wire.Choices))
								for i := range wire.Choices {
									wc := &wire.Choices[i]
									rc := wc.Delta.ReasoningContent
									if (rc == nil || *rc == "") && wc.Delta.Reasoning != nil {
										if rc == nil || *wc.Delta.Reasoning != "" {
											rc = wc.Delta.Reasoning
										}
									}
									choices[i] = openai.ChoiceDelta{
										Index: wc.Index,
										Delta: openai.MessageDelta{
											Role:             wc.Delta.Role,
											Content:          wc.Delta.Content,
											ReasoningContent: rc,
											ThoughtSignature: wc.Delta.ThoughtSignature,
											Refusal:          wc.Delta.Refusal,
											ToolCalls:        wc.Delta.ToolCalls,
											FunctionCall:     wc.Delta.FunctionCall,
											Audio:            wc.Delta.Audio,
										},
										Logprobs:     wc.Logprobs,
										FinishReason: wc.FinishReason,
									}
									if !sawFinish && wc.FinishReason != nil && strings.TrimSpace(*wc.FinishReason) != "" {
										sawFinish = true
									}
								}
								streamResponse.Choices = choices
								clear(wireChoicesBuf[:min(len(wire.Choices), len(wireChoicesBuf))])
							}
						}

						sawAnyChunk = true
						select {
						case respCh <- streamResponse:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	if ctx.Err() != nil {
		return
	}
	if readErr != nil {
		if errors.Is(readErr, ErrStreamIdleTimeout) {
			sendStreamErr(errCh, fmt.Errorf("%w: no data received for %s", ErrStreamIdleTimeout, idleTimeout))
		} else {
			sendStreamErr(errCh, fmt.Errorf("error reading stream: %w", readErr))
		}
		return
	}
	if !sawDone && !sawFinish {
		if sawAnyChunk {
			sendStreamErr(errCh, fmt.Errorf("%w: stream ended without [DONE] or finish_reason", ErrStreamTruncated))
		} else {
			sendStreamErr(errCh, fmt.Errorf("%w: empty stream without [DONE] or finish_reason", ErrStreamTruncated))
		}
	}
}

func sendStreamErr(errCh chan<- error, err error) {
	select {
	case errCh <- err:
	default:
	}
}

func buildSSEInlineError(raw []byte, trimmedErr []byte) error {
	code, errType, msg := extractStructuredError(raw)
	if msg == "" && code == "" && errType == "" {
		msg = sanitizeSnippet(string(trimmedErr))
	}
	statusCode := 0
	if n, err := strconv.Atoi(code); err == nil && n >= http.StatusBadRequest && n < 600 {
		statusCode = n
	}
	if statusCode != 0 || code != "" || errType != "" {
		return fmt.Errorf("upstream stream error: %w", &HTTPStatusError{
			StatusCode: statusCode,
			Code:       code,
			Type:       errType,
			Message:    msg,
		})
	}
	return fmt.Errorf("upstream stream error: %s", msg)
}

// WriteAudioFormFile validates and writes real binary audio bytes to a multipart form field.
// It fails closed with a clear validation error if audioData is empty.
func WriteAudioFormFile(
	writer *multipart.Writer,
	fieldName string,
	filename string,
	fallbackFile string,
	contentType string,
	audioData []byte,
) error {
	if len(audioData) == 0 {
		return fmt.Errorf("audio data is required")
	}

	resolvedName := strings.TrimSpace(filename)
	if resolvedName == "" {
		resolvedName = strings.TrimSpace(fallbackFile)
	}
	if resolvedName != "" {
		resolvedName = filepath.Base(resolvedName)
	}
	if resolvedName == "" || resolvedName == "." || resolvedName == "/" || resolvedName == ".." {
		resolvedName = "audio.wav"
	}
	resolvedName = sanitizeHeaderParam(resolvedName)
	safeField := sanitizeHeaderParam(fieldName)

	var (
		part io.Writer
		err  error
	)
	if ct := sanitizeHeaderParam(strings.TrimSpace(contentType)); ct != "" {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, safeField, resolvedName))
		header.Set("Content-Type", ct)
		part, err = writer.CreatePart(header)
	} else {
		part, err = writer.CreateFormFile(safeField, resolvedName)
	}
	if err != nil {
		return fmt.Errorf("failed to create audio form part: %w", err)
	}
	if _, err := part.Write(audioData); err != nil {
		return fmt.Errorf("failed to write audio data: %w", err)
	}
	return nil
}

func sanitizeHeaderParam(s string) string {
	return headerParamSanitizer.Replace(s)
}

// ValidatePathSegmentID ensures an identifier used in URL paths is non-empty and safe from traversal.
func ValidatePathSegmentID(id string, label string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if id == "." || id == ".." || strings.ContainsAny(id, "/\\\r\n") {
		return fmt.Errorf("invalid %s", label)
	}
	return nil
}
