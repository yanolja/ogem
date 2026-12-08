package guardrails

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultWebhookTimeout bounds external guardrail/LLM-judge HTTP round trips.
	DefaultWebhookTimeout = 5 * time.Second

	// MaxWebhookResponseBytes caps external webhook responses (1 MiB) to prevent OOM DoS.
	MaxWebhookResponseBytes int64 = 1 << 20

	// DefaultMaxRedirects bounds HTTP redirect hops while re-validating every hop against SSRF policy.
	DefaultMaxRedirects = 3

	maxDrainBytes int64 = 16 << 10
)

// WebhookConfig configures an external HTTP guardrail or LLM-judge webhook.
// Zero value is fail-closed: FailureMode defaults to FailureModeClosed and AllowPrivateNetworks is false.
type WebhookConfig struct {
	Name                 string            `json:"name" yaml:"name"`
	URL                  string            `json:"url" yaml:"url"`
	Headers              map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Timeout              time.Duration     `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureMode          FailureMode       `json:"failure_mode,omitempty" yaml:"failure_mode,omitempty"`
	AllowPrivateNetworks bool              `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// WebhookGuardrail delegates content evaluation to an external HTTP service or LLM-as-a-judge endpoint
// with socket-level SSRF protection, bounded responses, and strict fail-closed/fail-open error semantics.
type WebhookGuardrail struct {
	name             string
	endpoint         string
	headers          map[string]string
	timeout          time.Duration
	failureMode      FailureMode
	maxResponseBytes int64
	transport        *http.Transport
	httpClient       *http.Client
}

type webhookRequest struct {
	Phase    string `json:"phase"`
	Model    string `json:"model"`
	TenantID string `json:"tenant_id"`
	Content  string `json:"content"`
}

type webhookResponse struct {
	Action          string  `json:"action"`
	Reason          string  `json:"reason,omitempty"`
	ModifiedContent string  `json:"modified_content,omitempty"`
	Score           float64 `json:"score,omitempty"`
}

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

// ValidateWebhookURL validates scheme, absence of embedded credentials, and SSRF host rules.
func ValidateWebhookURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: URL is required", ErrBlockedURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL", ErrBlockedURL)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrBlockedURL, parsed.Scheme)
	}

	if parsed.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are not permitted", ErrBlockedURL)
	}

	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBlockedURL)
	}

	if !allowPrivate {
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

// safeDialControl blocks non-public socket destinations immediately before connect(2),
// preventing DNS rebinding and redirect-to-private-IP SSRF attacks.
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

// SafeTransport returns a hardened *http.Transport with TLS >= 1.2, Proxy: nil, and socket-level
// SSRF IP filtering unless allowPrivate is explicitly enabled.
func SafeTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !allowPrivate {
		dialer.Control = safeDialControl
	}

	return &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil, // Prevent ambient proxies from bypassing dial-time SSRF checks
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: DefaultWebhookTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

// NewWebhookGuardrail validates cfg and creates an SSRF-hardened external webhook guardrail.
func NewWebhookGuardrail(cfg WebhookConfig) (*WebhookGuardrail, error) {
	parsedURL, err := ValidateWebhookURL(cfg.URL, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "webhook"
	}

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: header contains invalid control characters", ErrInvalidConfig)
		}
		headers[key] = v
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}

	transport := SafeTransport(cfg.AllowPrivateNetworks)
	transport.ResponseHeaderTimeout = timeout

	allowPrivate := cfg.AllowPrivateNetworks
	httpClient := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > DefaultMaxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrBlockedURL)
			}
			if _, err := ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			if len(via) == 0 || !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: cross-origin redirect is not permitted", ErrBlockedURL)
			}
			return nil
		},
	}

	return &WebhookGuardrail{
		name:             name,
		endpoint:         parsedURL.String(),
		headers:          headers,
		timeout:          timeout,
		failureMode:      normalizeFailureMode(cfg.FailureMode),
		maxResponseBytes: MaxWebhookResponseBytes,
		transport:        transport,
		httpClient:       httpClient,
	}, nil
}

// Name returns the configured webhook guardrail name.
func (w *WebhookGuardrail) Name() string {
	if w == nil {
		return "webhook"
	}
	return w.name
}

// FailureMode returns the configured error handling policy for this webhook.
func (w *WebhookGuardrail) FailureMode() FailureMode {
	if w == nil {
		return FailureModeClosed
	}
	return w.failureMode
}

// Evaluate posts {phase, model, tenant_id, content} to the external webhook and enforces
// FailureModeClosed vs FailureModeOpen strictly on transport, timeout, non-2xx, or parse errors.
func (w *WebhookGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if w == nil {
		return EvaluationResult{
			Action:    ActionBlock,
			Guardrail: "webhook",
			Reason:    "webhook guardrail not initialized",
			Score:     1.0,
		}, fmt.Errorf("%w: nil webhook guardrail", ErrGuardrailFailed)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	bodyBytes, err := json.Marshal(webhookRequest{
		Phase:    input.Phase.String(),
		Model:    input.Model,
		TenantID: input.TenantID,
		Content:  input.Content,
	})
	if err != nil {
		return w.handleFailure("failed to encode guardrail request", err)
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, w.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return w.handleFailure("failed to construct guardrail request", err)
	}
	for k, v := range w.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return w.handleFailure("guardrail webhook request failed", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return w.handleFailure(
			fmt.Sprintf("guardrail webhook returned HTTP %d", resp.StatusCode),
			fmt.Errorf("webhook %q returned HTTP %d", w.name, resp.StatusCode),
		)
	}

	rawBody, err := readBoundedBody(resp.Body, w.maxResponseBytes)
	if err != nil {
		return w.handleFailure("guardrail webhook response exceeded limit", err)
	}

	var parsed webhookResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return w.handleFailure("guardrail webhook returned malformed JSON", err)
	}

	action, err := ParseAction(parsed.Action)
	if err != nil {
		return w.handleFailure("guardrail webhook returned invalid action", err)
	}

	return EvaluationResult{
		Action:          action,
		Guardrail:       w.name,
		Reason:          sanitizeReason(parsed.Reason),
		ModifiedContent: parsed.ModifiedContent,
		Score:           clampScore(parsed.Score),
	}, nil
}

// Close releases idle HTTP connections held by the webhook transport.
func (w *WebhookGuardrail) Close() error {
	if w == nil || w.transport == nil {
		return nil
	}
	w.transport.CloseIdleConnections()
	return nil
}

func (w *WebhookGuardrail) handleFailure(reason string, err error) (EvaluationResult, error) {
	if w.failureMode == FailureModeOpen {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: w.name,
			Reason:    "webhook unavailable (fail-open)",
		}, nil
	}
	return EvaluationResult{
		Action:    ActionBlock,
		Guardrail: w.name,
		Reason:    sanitizeReason(reason),
		Score:     1.0,
	}, fmt.Errorf("%w: %s: %w", ErrGuardrailFailed, w.name, err)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// sameOrigin reports whether two URLs share identical scheme, lowercase
// hostname, and effective port (defaulting 80 for http and 443 for https).
func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(a.Hostname())
	hostB := strings.ToLower(b.Hostname())
	if hostA == "" || hostA != hostB {
		return false
	}
	portA := effectivePort(a)
	portB := effectivePort(b)
	return portA != "" && portA == portB
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxWebhookResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: limit is %d bytes", ErrResponseTooLarge, maxBytes)
	}
	return data, nil
}
