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
			MaxIdleConns:          512,
			MaxIdleConnsPerHost:   128,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 120 * time.Second,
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
		if hrt, ok := rt.(*headerInjectingRoundTripper); ok && hrt != nil {
			rt = hrt.base
			continue
		}
		return false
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
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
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
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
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

type headerInjectingRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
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
	sanitized := make(map[string]string, len(headers))
	for k, v := range headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || strings.ContainsAny(trimmedKey, "\r\n: \t") {
			continue
		}
		canonicalKey := http.CanonicalHeaderKey(trimmedKey)
		cleanVal := strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(v))
		if cleanVal == "" {
			continue
		}
		sanitized[canonicalKey] = cleanVal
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
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header, len(rt.headers))
	}
	for k, v := range rt.headers {
		if clone.Header.Get(k) == "" {
			clone.Header.Set(k, v)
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

// ReadBoundedBody reads at most maxBytes from r. If maxBytes <= 0, MaxResponseBodyBytes is used.
// If the stream exceeds maxBytes, an error is returned (fail-closed).
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response reader is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxResponseBodyBytes
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeded limit of %d bytes", maxBytes)
	}
	return data, nil
}

// DrainAndClose drains a bounded remainder of body and closes it so HTTP keep-alive connections can be reused.
func DrainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, MaxErrorBodyBytes))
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

	sseDataPrefixSpace = []byte("data: ")
	sseDataPrefix      = []byte("data:")
	sseDoneMarker      = []byte("[DONE]")
	sseNullLiteral     = []byte("null")
	sseErrorKeyNeedle  = []byte(`"error"`)
)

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

const idleTimerDisarmedDelay = 24 * 365 * time.Hour

type idleTimeoutReadCloser struct {
	ctx       context.Context
	rc        io.ReadCloser
	timeout   time.Duration
	closeOnce sync.Once
	closeErr  error
	timedOut  atomic.Bool

	mu       sync.Mutex
	inRead   bool
	closed   bool
	deadline time.Time
	timer    *time.Timer
	stopCtx  func() bool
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
	// Pre-allocate a single disarmed timer and register context cancellation ONCE
	// at construction so each Read() performs zero heap allocations.
	r.timer = time.AfterFunc(idleTimerDisarmedDelay, r.onIdleTimeout)
	r.timer.Stop()
	if ctx.Done() != nil && ctx.Err() == nil {
		r.stopCtx = context.AfterFunc(ctx, r.onContextDone)
	}
	return r
}

func (r *idleTimeoutReadCloser) onIdleTimeout() {
	r.mu.Lock()
	if r.closed || !r.inRead || time.Now().Before(r.deadline) || r.ctx.Err() != nil {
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
	r.closeOnce.Do(func() {
		r.closeErr = r.rc.Close()
	})
	return r.closeErr
}

func (r *idleTimeoutReadCloser) Close() error {
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	stopCtx := r.stopCtx
	r.stopCtx = nil
	r.mu.Unlock()

	if stopCtx != nil {
		stopCtx()
	}
	return r.closeUnderlying()
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	if r.timedOut.Load() {
		return 0, ErrStreamIdleTimeout
	}
	if err := r.ctx.Err(); err != nil {
		_ = r.Close()
		return 0, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		if r.timedOut.Load() {
			return 0, ErrStreamIdleTimeout
		}
		return 0, io.ErrClosedPipe
	}
	r.inRead = true
	r.deadline = time.Now().Add(r.timeout)
	r.timer.Reset(r.timeout)
	r.mu.Unlock()

	n, err := r.rc.Read(p)

	r.mu.Lock()
	r.inRead = false
	r.timer.Stop()
	r.mu.Unlock()

	if r.timedOut.Load() && (err != nil || n == 0) {
		return n, ErrStreamIdleTimeout
	}
	return n, err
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

	idleReader := newIdleTimeoutReadCloser(ctx, body, idleTimeout)
	defer func() { _ = idleReader.Close() }()

	scanner, releaseScanner := NewPooledSSEScanner(idleReader)
	defer releaseScanner()
	var (
		sawDone     bool
		sawFinish   bool
		sawAnyChunk bool
	)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}

		line := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(line) == 0 || line[0] == ':' {
			continue
		}

		var data []byte
		switch {
		case bytes.HasPrefix(line, sseDataPrefixSpace):
			data = line[len(sseDataPrefixSpace):]
		case bytes.HasPrefix(line, sseDataPrefix):
			data = line[len(sseDataPrefix):]
		default:
			// Ignore SSE control fields (event:, id:, retry:).
			continue
		}

		raw := bytes.TrimSpace(data)
		if len(raw) == 0 {
			continue
		}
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
			if err := json.Unmarshal(raw, &errProbe); err != nil {
				sendStreamErr(errCh, fmt.Errorf("upstream stream decode error: %w", err))
				return
			}
			if trimmedErr := bytes.TrimSpace(errProbe.Error); len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, sseNullLiteral) {
				sendStreamErr(errCh, buildSSEInlineError(raw, trimmedErr))
				return
			}
		}

		// 2. Strict JSON decode: fail closed on corrupt or schema-mismatched frames.
		var streamResponse openai.ChatCompletionStreamResponse
		if err := json.Unmarshal(raw, &streamResponse); err != nil {
			sendStreamErr(errCh, fmt.Errorf("upstream stream decode error: %w", err))
			return
		}

		sawAnyChunk = true
		for i := range streamResponse.Choices {
			if fr := streamResponse.Choices[i].FinishReason; fr != nil && strings.TrimSpace(*fr) != "" {
				sawFinish = true
				break
			}
		}

		select {
		case respCh <- &streamResponse:
		case <-ctx.Done():
			return
		}
	}

	if ctx.Err() != nil {
		return
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, ErrStreamIdleTimeout) {
			sendStreamErr(errCh, fmt.Errorf("%w: no data received for %s", ErrStreamIdleTimeout, idleTimeout))
		} else {
			sendStreamErr(errCh, fmt.Errorf("error reading stream: %w", err))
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
	replacer := strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "")
	return replacer.Replace(s)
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
