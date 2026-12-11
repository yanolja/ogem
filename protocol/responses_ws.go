package protocol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/yanolja/ogem/openai"
)

const (
	defaultResponsesWSMaxMessageBytes  int64 = 4 << 20 // 4 MiB
	defaultResponsesWSHandshakeTimeout       = 15 * time.Second
	defaultResponsesWSPingInterval           = 30 * time.Second
	defaultResponsesWSWriteTimeout           = 15 * time.Second
)

var (
	// ErrResponsesWSModelNotFound may be returned by a ResponsesWSTargetResolver
	// when the requested model is unknown, causing ResponsesWSProxy to respond
	// with HTTP 404 prior to WebSocket upgrade.
	ErrResponsesWSModelNotFound = errors.New("responses websocket model not found")

	// ErrResponsesWSBlockedURL indicates an upstream WebSocket URL violated
	// scheme, credential, or SSRF private-network policy.
	ErrResponsesWSBlockedURL = errors.New("responses websocket upstream URL blocked by SSRF policy")
)

var wsBlockedPrefixes = mustParseWSPrefixes(
	"100.64.0.0/10",   // CGNAT (RFC 6598)
	"169.254.0.0/16",  // Link-local & cloud metadata (AWS/GCP/Azure IMDS)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // Benchmarking
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // Reserved IPv4
	"64:ff9b::/96",    // NAT64 well-known prefix
	"64:ff9b:1::/48",  // NAT64 local-use prefix
	"100::/64",        // Discard-only IPv6
	"2001:db8::/32",   // Documentation IPv6
)

func mustParseWSPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// ResponsesWSMode selects whether a resolved candidate relays natively over an
// upstream WebSocket or bridges client WebSocket events to HTTP/SSE execution.
type ResponsesWSMode string

const (
	// ResponsesWSModeDirect relays JSON frames bidirectionally to a native
	// upstream WebSocket Responses endpoint (e.g. OpenAI / Codex WS).
	ResponsesWSModeDirect ResponsesWSMode = "direct"
	// ResponsesWSModeHTTPBridge bridges client WS response.create events through
	// HTTPResponseExecutor and streams Responses API JSON events back over WS.
	ResponsesWSModeHTTPBridge ResponsesWSMode = "http_bridge"
)

// ResponsesWSUsage reports token usage extracted from "response.completed" or
// "response.incomplete" server events on a Responses WebSocket session.
type ResponsesWSUsage struct {
	ResponseID      string `json:"response_id,omitempty"`
	Model           string `json:"model,omitempty"`
	Provider        string `json:"provider,omitempty"`
	InputTokens     int32  `json:"input_tokens"`
	OutputTokens    int32  `json:"output_tokens"`
	TotalTokens     int32  `json:"total_tokens"`
	CachedTokens    int32  `json:"cached_tokens,omitempty"`
	ReasoningTokens int32  `json:"reasoning_tokens,omitempty"`
}

// ResponsesWSUpstream describes one candidate target for a Responses WS session.
// Returning multiple candidates from ResponsesWSTargetResolver enables automatic
// failover on dial errors or initial bootstrap overload errors.
type ResponsesWSUpstream struct {
	Mode     ResponsesWSMode
	URL      string
	Headers  http.Header
	Provider string
}

// ResponsesWSTargetResolver resolves ordered candidate upstream targets for a
// WebSocket Responses request (/v1/responses or /backend-api/codex/responses).
type ResponsesWSTargetResolver func(ctx context.Context, r *http.Request, model string) ([]ResponsesWSUpstream, error)

// HTTPResponseStream carries streaming or completed output from an
// HTTPResponseExecutor back to the WS-to-HTTP/SSE bridge. Exactly one of
// SSEStream, ChatChunks, or Response should be populated.
type HTTPResponseStream struct {
	// SSEStream is an upstream Responses API text/event-stream body emitting
	// response.created / response.output_text.delta / response.completed frames.
	SSEStream io.ReadCloser
	// ChatChunks and ChatErrs carry canonical OpenAI chat completion stream chunks,
	// translated automatically to Responses API JSON events via ResponsesStreamTranslator.
	ChatChunks <-chan *openai.ChatCompletionStreamResponse
	ChatErrs   <-chan error
	// Response is an optional completed ResponsesResponse synthesized into
	// Responses API lifecycle + delta + completed WS events.
	Response *ResponsesResponse
	// Provider optionally tags usage telemetry with the executing provider name.
	Provider string
}

// HTTPResponseExecutor executes one response.create turn when operating in
// WS-to-HTTP/SSE bridge mode (or after direct WS upstreams fail over).
type HTTPResponseExecutor func(ctx context.Context, req *ResponsesRequest, headers http.Header) (*HTTPResponseStream, error)

// ResponsesWSConfig configures ResponsesWSProxy behavior. Zero values fall back
// to safe production defaults.
type ResponsesWSConfig struct {
	// MaxMessageBytes bounds individual WebSocket frame payloads from either peer
	// (default 4 MiB).
	MaxMessageBytes int64
	// HandshakeTimeout bounds WebSocket dial and upgrade handshakes (default 15s).
	HandshakeTimeout time.Duration
	// PingInterval controls idle WebSocket ping/pong keepalives (default 30s).
	PingInterval time.Duration
	// WriteTimeout bounds individual WebSocket frame writes (default 15s).
	WriteTimeout time.Duration
	// AllowedOrigins enforces an exact browser Origin allowlist. When empty,
	// absent Origin headers are permitted (CLI/SDK) and present Origin headers
	// must match r.Host (same-origin, fail-closed).
	AllowedOrigins []string
	// AllowPrivateNetworks permits dialing loopback/private/link-local upstream
	// WebSocket endpoints. Defaults to false (SSRF-safe socket dial control).
	AllowPrivateNetworks bool
	// Bootstrap configures StreamBootstrapBuffering limits and overload patterns
	// for initial upstream WS error detection and failover.
	Bootstrap BootstrapBufferConfig
	// HTTPExecutor handles WS-to-HTTP/SSE bridge turns when a provider does not
	// natively support WebSocket Responses or when direct WS upstreams fail over.
	HTTPExecutor HTTPResponseExecutor
	// DisableAutoChain disables automatic propagation of the socket's previous
	// completed response ID when follow-up response.create events omit
	// previous_response_id. Explicit previous_response_id is always preserved.
	DisableAutoChain bool
	// UsageHook, when non-nil, is called asynchronously with panic recovery
	// whenever a response.completed or response.incomplete event carries usage.
	UsageHook func(ctx context.Context, usage ResponsesWSUsage)
}

// ResponsesWSStats captures point-in-time atomic telemetry for ResponsesWSProxy.
type ResponsesWSStats struct {
	ActiveSessions   int64 `json:"active_sessions"`
	TotalSessions    int64 `json:"total_sessions"`
	DirectSessions   int64 `json:"direct_sessions"`
	BridgeSessions   int64 `json:"bridge_sessions"`
	FailoverCount    int64 `json:"failover_count"`
	ClientMessages   int64 `json:"client_messages"`
	UpstreamMessages int64 `json:"upstream_messages"`
	BytesRelayed     int64 `json:"bytes_relayed"`
	Errors           int64 `json:"errors"`
}

// ResponsesWSProxy serves OpenAI WebSocket Responses API sessions on
// GET /v1/responses (when Upgrade: websocket) and /backend-api/codex/responses,
// supporting both native bidirectional upstream WS relay (with initial overload
// bootstrap detection and failover) and WS-to-HTTP/SSE bridge fallback.
type ResponsesWSProxy struct {
	resolver       ResponsesWSTargetResolver
	cfg            ResponsesWSConfig
	allowedOrigins map[string]struct{}

	activeSessions   atomic.Int64
	totalSessions    atomic.Int64
	directSessions   atomic.Int64
	bridgeSessions   atomic.Int64
	failoverCount    atomic.Int64
	clientMessages   atomic.Int64
	upstreamMessages atomic.Int64
	bytesRelayed     atomic.Int64
	errors           atomic.Int64
}

// NewResponsesWSProxy creates a ResponsesWSProxy with safe defaults applied.
func NewResponsesWSProxy(resolver ResponsesWSTargetResolver, cfg ResponsesWSConfig) *ResponsesWSProxy {
	normalized := cfg
	if normalized.MaxMessageBytes <= 0 {
		normalized.MaxMessageBytes = defaultResponsesWSMaxMessageBytes
	}
	if normalized.HandshakeTimeout <= 0 {
		normalized.HandshakeTimeout = defaultResponsesWSHandshakeTimeout
	}
	if normalized.PingInterval <= 0 {
		normalized.PingInterval = defaultResponsesWSPingInterval
	}
	if normalized.WriteTimeout <= 0 {
		normalized.WriteTimeout = defaultResponsesWSWriteTimeout
	}

	var origins map[string]struct{}
	if len(cfg.AllowedOrigins) > 0 {
		origins = make(map[string]struct{}, len(cfg.AllowedOrigins))
		for _, raw := range cfg.AllowedOrigins {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				origins[trimmed] = struct{}{}
			}
		}
	}

	return &ResponsesWSProxy{
		resolver:       resolver,
		cfg:            normalized,
		allowedOrigins: origins,
	}
}

// IsResponsesWSPath reports whether path is one of the WebSocket Responses API
// endpoints (/v1/responses or /backend-api/codex/responses).
func IsResponsesWSPath(path string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(path), "/")
	return trimmed == "/v1/responses" || trimmed == "/backend-api/codex/responses"
}

// IsWebSocketUpgrade reports whether r is an HTTP GET WebSocket upgrade request.
func IsWebSocketUpgrade(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	return headerHasToken(r.Header, "Upgrade", "websocket") &&
		headerHasToken(r.Header, "Connection", "upgrade")
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// Stats returns an atomic snapshot of ResponsesWSProxy telemetry.
func (p *ResponsesWSProxy) Stats() ResponsesWSStats {
	return ResponsesWSStats{
		ActiveSessions:   p.activeSessions.Load(),
		TotalSessions:    p.totalSessions.Load(),
		DirectSessions:   p.directSessions.Load(),
		BridgeSessions:   p.bridgeSessions.Load(),
		FailoverCount:    p.failoverCount.Load(),
		ClientMessages:   p.clientMessages.Load(),
		UpstreamMessages: p.upstreamMessages.Load(),
		BytesRelayed:     p.bytesRelayed.Load(),
		Errors:           p.errors.Load(),
	}
}

// ServeHTTP handles WebSocket upgrade requests for /v1/responses and
// /backend-api/codex/responses.
func (p *ResponsesWSProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	if !IsWebSocketUpgrade(r) {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "websocket_upgrade_required", "WebSocket Upgrade header is required")
		return
	}

	if !p.isOriginAllowed(r) {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusForbidden, "permission_error", "origin_not_allowed", "Origin not allowed")
		return
	}

	queryModel := strings.TrimSpace(r.URL.Query().Get("model"))

	var candidates []ResponsesWSUpstream
	if p.resolver != nil {
		resolved, err := p.resolver(r.Context(), r, queryModel)
		if err != nil {
			p.errors.Add(1)
			if errors.Is(err, ErrResponsesWSModelNotFound) {
				WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "model_not_found", "Requested responses model was not found")
				return
			}
			WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_resolution_failed", "Failed to resolve responses websocket upstream")
			return
		}
		candidates = resolved
	}

	if len(candidates) == 0 {
		if p.cfg.HTTPExecutor == nil {
			p.errors.Add(1)
			WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "responses_ws_not_configured", "Responses WebSocket proxy has no upstream or HTTP executor configured")
			return
		}
		p.upgradeAndRunBridge(w, r, queryModel)
		return
	}

	// Attempt candidates in order until either a direct upstream connects or
	// we hit an explicit HTTP bridge candidate.
	var (
		upstreamConn *websocket.Conn
		activeTarget ResponsesWSUpstream
		remaining    []ResponsesWSUpstream
		lastDialErr  error
		wantBridge   bool
	)

	clientSubprotocols := websocket.Subprotocols(r)
	for i, cand := range candidates {
		mode := cand.effectiveMode()
		if mode == ResponsesWSModeHTTPBridge {
			if p.cfg.HTTPExecutor == nil {
				lastDialErr = errors.New("http bridge candidate configured without HTTPExecutor")
				continue
			}
			wantBridge = true
			break
		}

		conn, err := p.dialUpstream(r.Context(), cand, queryModel, clientSubprotocols)
		if err != nil {
			lastDialErr = err
			p.errors.Add(1)
			if i+1 < len(candidates) || p.cfg.HTTPExecutor != nil {
				p.failoverCount.Add(1)
			}
			continue
		}
		upstreamConn = conn
		activeTarget = cand
		if i+1 < len(candidates) {
			remaining = candidates[i+1:]
		}
		break
	}

	if upstreamConn == nil {
		if wantBridge || p.cfg.HTTPExecutor != nil {
			p.upgradeAndRunBridge(w, r, queryModel)
			return
		}
		if errors.Is(lastDialErr, ErrResponsesWSBlockedURL) {
			WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_blocked", "Upstream WebSocket endpoint blocked by network policy")
			return
		}
		WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_unavailable", "Failed to connect to responses WebSocket upstream")
		return
	}

	upgrader := p.newUpgrader(clientSubprotocols)
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = upstreamConn.Close()
		p.errors.Add(1)
		return
	}
	defer func() { _ = clientConn.Close() }()

	p.runDirectSession(r.Context(), r, queryModel, clientConn, upstreamConn, activeTarget, remaining)
}

func (u ResponsesWSUpstream) effectiveMode() ResponsesWSMode {
	switch ResponsesWSMode(strings.ToLower(strings.TrimSpace(string(u.Mode)))) {
	case ResponsesWSModeDirect:
		return ResponsesWSModeDirect
	case ResponsesWSModeHTTPBridge:
		return ResponsesWSModeHTTPBridge
	default:
		if strings.TrimSpace(u.URL) != "" {
			return ResponsesWSModeDirect
		}
		return ResponsesWSModeHTTPBridge
	}
}

func (p *ResponsesWSProxy) newUpgrader(clientSubprotocols []string) websocket.Upgrader {
	upgrader := websocket.Upgrader{
		HandshakeTimeout: p.cfg.HandshakeTimeout,
		CheckOrigin:      p.isOriginAllowed,
	}
	if len(clientSubprotocols) > 0 {
		// Echo requested responses/openai subprotocol cleanly when present.
		for _, sp := range clientSubprotocols {
			if sp == "responses" || sp == "openai-responses" {
				upgrader.Subprotocols = []string{sp}
				break
			}
		}
	}
	return upgrader
}

func (p *ResponsesWSProxy) upgradeAndRunBridge(w http.ResponseWriter, r *http.Request, queryModel string) {
	upgrader := p.newUpgrader(websocket.Subprotocols(r))
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		p.errors.Add(1)
		return
	}
	defer func() { _ = clientConn.Close() }()

	p.totalSessions.Add(1)
	p.activeSessions.Add(1)
	p.bridgeSessions.Add(1)
	defer p.activeSessions.Add(-1)

	clientConn.SetReadLimit(p.cfg.MaxMessageBytes)
	client := &lockedWSConn{conn: clientConn, writeTimeout: p.cfg.WriteTimeout}
	client.installControlHandlers()

	usageCh, stopUsage := p.startUsageDispatcher(r.Context())
	defer stopUsage()

	sessionCtx, cancelSession := context.WithCancel(r.Context())
	defer cancelSession()

	stopPing := p.startClientPingLoop(sessionCtx, client)
	defer stopPing()

	clientFrames := startWSFrameReader(clientConn, sessionCtx.Done())
	p.runHTTPBridgeLoop(sessionCtx, r, queryModel, client, clientFrames, nil, usageCh)
}

func (p *ResponsesWSProxy) isOriginAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	origin := origins[0]
	if origin == "" || strings.EqualFold(origin, "null") {
		return false
	}
	if len(p.allowedOrigins) > 0 {
		_, ok := p.allowedOrigins[origin]
		return ok
	}
	if r.Host == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func validateWSUpstreamURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty upstream URL", ErrResponsesWSBlockedURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid upstream URL", ErrResponsesWSBlockedURL)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrResponsesWSBlockedURL, parsed.Scheme)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are not permitted", ErrResponsesWSBlockedURL)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing upstream host", ErrResponsesWSBlockedURL)
	}
	parsed.Scheme = scheme

	if !allowPrivate {
		if addr, err := netip.ParseAddr(host); err == nil {
			if isBlockedWSAddr(addr) {
				return nil, fmt.Errorf("%w: target address is not permitted", ErrResponsesWSBlockedURL)
			}
		} else if isBlockedWSHostname(host) {
			return nil, fmt.Errorf("%w: target host is not permitted", ErrResponsesWSBlockedURL)
		}
	}
	return parsed, nil
}

func isBlockedWSAddr(addr netip.Addr) bool {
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
	for _, prefix := range wsBlockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isBlockedWSHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	return h == "metadata.google.internal" || h == "metadata.goog" || strings.HasSuffix(h, ".internal")
}

func safeWSDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrResponsesWSBlockedURL)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dial IP", ErrResponsesWSBlockedURL)
	}
	if isBlockedWSAddr(addr) {
		return fmt.Errorf("%w: dial to non-public IP denied", ErrResponsesWSBlockedURL)
	}
	return nil
}

func (p *ResponsesWSProxy) dialUpstream(
	ctx context.Context,
	cand ResponsesWSUpstream,
	queryModel string,
	subprotocols []string,
) (*websocket.Conn, error) {
	u, err := validateWSUpstreamURL(cand.URL, p.cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, err
	}
	if queryModel != "" {
		q := u.Query()
		if q.Get("model") == "" {
			q.Set("model", queryModel)
			u.RawQuery = q.Encode()
		}
	}

	netDialer := &net.Dialer{
		Timeout:   p.cfg.HandshakeTimeout,
		KeepAlive: 30 * time.Second,
	}
	if !p.cfg.AllowPrivateNetworks {
		netDialer.Control = safeWSDialControl
	}

	wsDialer := websocket.Dialer{
		NetDialContext:   netDialer.DialContext,
		HandshakeTimeout: p.cfg.HandshakeTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	if p.cfg.AllowPrivateNetworks {
		wsDialer.Proxy = http.ProxyFromEnvironment
	}
	for _, sp := range subprotocols {
		if sp == "responses" || sp == "openai-responses" {
			wsDialer.Subprotocols = []string{sp}
			break
		}
	}

	dialHeaders := buildUpstreamDialHeaders(cand.Headers)
	conn, resp, err := wsDialer.DialContext(ctx, u.String(), dialHeaders)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(p.cfg.MaxMessageBytes)
	return conn, nil
}

type wsFrame struct {
	msgType int
	payload []byte
	err     error
}

func startWSFrameReader(conn *websocket.Conn, stop <-chan struct{}) <-chan wsFrame {
	ch := make(chan wsFrame, 16)
	go func() {
		defer close(ch)
		for {
			mt, payload, err := conn.ReadMessage()
			select {
			case ch <- wsFrame{msgType: mt, payload: payload, err: err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func (p *ResponsesWSProxy) startUsageDispatcher(ctx context.Context) (chan ResponsesWSUsage, func()) {
	if p.cfg.UsageHook == nil {
		return nil, func() {}
	}
	usageCh := make(chan ResponsesWSUsage, usageHookQueueSize)
	hookFn := p.cfg.UsageHook
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for usage := range usageCh {
			func(u ResponsesWSUsage) {
				defer func() { _ = recover() }()
				hookFn(ctx, u)
			}(usage)
		}
	}()
	var once sync.Once
	return usageCh, func() {
		once.Do(func() {
			close(usageCh)
			wg.Wait()
		})
	}
}

func (p *ResponsesWSProxy) emitUsage(usageCh chan ResponsesWSUsage, provider, defaultModel string, payload []byte) {
	if usageCh == nil {
		return
	}
	usage, ok := extractResponsesCompletedUsage(payload)
	if !ok {
		return
	}
	if usage.Model == "" {
		usage.Model = defaultModel
	}
	usage.Provider = provider
	select {
	case usageCh <- usage:
	default:
	}
}

func (p *ResponsesWSProxy) startClientPingLoop(ctx context.Context, client *lockedWSConn) func() {
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(p.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				closeMsg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "session canceled")
				_ = client.writeControl(websocket.CloseMessage, closeMsg)
				_ = client.conn.Close()
				return
			case <-ticker.C:
				if err := client.writeControl(websocket.PingMessage, nil); err != nil {
					p.errors.Add(1)
					_ = client.conn.Close()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}

// runDirectSession relays bidirectional frames to an upstream Responses WS
// server while applying StreamBootstrapBuffering-style initial error detection
// and transparent failover to remaining WS candidates or HTTP bridge mode.
func (p *ResponsesWSProxy) runDirectSession(
	ctx context.Context,
	r *http.Request,
	queryModel string,
	clientConn *websocket.Conn,
	initialUpstreamConn *websocket.Conn,
	initialTarget ResponsesWSUpstream,
	remaining []ResponsesWSUpstream,
) {
	p.totalSessions.Add(1)
	p.activeSessions.Add(1)
	p.directSessions.Add(1)
	defer p.activeSessions.Add(-1)

	clientConn.SetReadLimit(p.cfg.MaxMessageBytes)
	client := &lockedWSConn{conn: clientConn, writeTimeout: p.cfg.WriteTimeout}
	client.installControlHandlers()

	usageCh, stopUsage := p.startUsageDispatcher(ctx)
	defer stopUsage()

	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	stopClientPing := p.startClientPingLoop(sessionCtx, client)
	defer stopClientPing()

	clientFrames := startWSFrameReader(clientConn, sessionCtx.Done())

	maxFrames, maxBytes, patterns := p.cfg.Bootstrap.normalized()

	var (
		upstreamConn   = initialUpstreamConn
		upstream       = &lockedWSConn{conn: upstreamConn, writeTimeout: p.cfg.WriteTimeout}
		activeTarget   = initialTarget
		upstreamStop   = make(chan struct{})
		upstreamFrames = startWSFrameReader(upstreamConn, upstreamStop)
		nextCandidate  = 0

		sentToUpstream   []wsFrame
		sentBytes        int64
		bufferedUpstream []wsFrame
		bufferedBytes    int
		committed        bool
	)
	upstream.installControlHandlers()
	closeCurrentUpstream := func() {
		if upstreamConn != nil {
			close(upstreamStop)
			_ = upstreamConn.Close()
			for range upstreamFrames {
			}
			upstreamConn = nil
		}
	}
	defer closeCurrentUpstream()

	tryFailover := func(lastRetryErr *BootstrapRetryableError, rawErrFrame *wsFrame) (switchedToBridge bool, ok bool) {
		closeCurrentUpstream()
		bufferedUpstream = bufferedUpstream[:0]
		bufferedBytes = 0

		subprotocols := websocket.Subprotocols(r)
		for nextCandidate < len(remaining) {
			cand := remaining[nextCandidate]
			nextCandidate++
			p.failoverCount.Add(1)

			if cand.effectiveMode() == ResponsesWSModeHTTPBridge {
				if p.cfg.HTTPExecutor != nil {
					p.bridgeSessions.Add(1)
					p.runHTTPBridgeLoop(sessionCtx, r, queryModel, client, clientFrames, sentToUpstream, usageCh)
					return true, true
				}
				continue
			}

			conn, err := p.dialUpstream(sessionCtx, cand, queryModel, subprotocols)
			if err != nil {
				p.errors.Add(1)
				continue
			}

			upstreamConn = conn
			upstream = &lockedWSConn{conn: conn, writeTimeout: p.cfg.WriteTimeout}
			upstream.installControlHandlers()
			activeTarget = cand
			upstreamStop = make(chan struct{})
			upstreamFrames = startWSFrameReader(conn, upstreamStop)

			// Replay client bootstrap frames (such as response.create) to the new upstream.
			replayOK := true
			for _, sf := range sentToUpstream {
				if err := upstream.writeMessage(sf.msgType, sf.payload); err != nil {
					replayOK = false
					closeCurrentUpstream()
					break
				}
			}
			if replayOK {
				return false, true
			}
		}

		// Final fallback: if HTTPExecutor is configured, transparently hand off!
		if p.cfg.HTTPExecutor != nil {
			p.failoverCount.Add(1)
			p.bridgeSessions.Add(1)
			p.runHTTPBridgeLoop(sessionCtx, r, queryModel, client, clientFrames, sentToUpstream, usageCh)
			return true, true
		}

		// No failover targets remain: deliver the error to the client cleanly.
		if rawErrFrame != nil {
			_ = client.writeMessage(rawErrFrame.msgType, rawErrFrame.payload)
		} else if lastRetryErr != nil {
			_ = writeWSErrorEvent(client, "server_error", lastRetryErr.Code, lastRetryErr.Message)
		}
		return false, false
	}

	upstreamPingTicker := time.NewTicker(p.cfg.PingInterval)
	defer upstreamPingTicker.Stop()

	// Phase 1: Bootstrap loop -- buffer initial upstream frames until substantive
	// content commits or a retryable overload error triggers seamless failover.
	for !committed {
		select {
		case <-sessionCtx.Done():
			return

		case <-upstreamPingTicker.C:
			if upstream != nil {
				_ = upstream.writeControl(websocket.PingMessage, nil)
			}

		case cf, ok := <-clientFrames:
			if !ok {
				return
			}
			if cf.err != nil {
				if !isNormalClose(cf.err) {
					p.errors.Add(1)
				}
				if upstream != nil {
					_ = upstream.writeControl(websocket.CloseMessage, closeFrameForError(cf.err))
				}
				return
			}
			p.clientMessages.Add(1)
			p.bytesRelayed.Add(int64(len(cf.payload)))

			if sentBytes+int64(len(cf.payload)) <= p.cfg.MaxMessageBytes {
				cp := make([]byte, len(cf.payload))
				copy(cp, cf.payload)
				sentToUpstream = append(sentToUpstream, wsFrame{msgType: cf.msgType, payload: cp})
				sentBytes += int64(len(cf.payload))
			}

			if err := upstream.writeMessage(cf.msgType, cf.payload); err != nil {
				retryErr := &BootstrapRetryableError{Code: "upstream_write_failed", Message: err.Error(), Cause: err}
				switched, ok := tryFailover(retryErr, nil)
				if switched || !ok {
					return
				}
			}

		case uf, ok := <-upstreamFrames:
			if !ok || uf.err != nil {
				// Upstream disconnected before committing any substantive content: fail over!
				errMsg := "upstream closed before content"
				if uf.err != nil {
					errMsg = uf.err.Error()
				}
				retryErr := &BootstrapRetryableError{Code: "upstream_closed", Message: errMsg, Cause: uf.err}
				switched, failoverOK := tryFailover(retryErr, nil)
				if switched {
					return
				}
				if !failoverOK {
					if uf.err != nil && !isNormalClose(uf.err) {
						p.errors.Add(1)
					}
					_ = client.writeControl(websocket.CloseMessage, closeFrameForError(uf.err))
					return
				}
				continue
			}

			p.upstreamMessages.Add(1)
			p.bytesRelayed.Add(int64(len(uf.payload)))

			if uf.msgType != websocket.TextMessage {
				// Binary frame: flush any buffered frames and commit directly.
				for _, bf := range bufferedUpstream {
					if err := client.writeMessage(bf.msgType, bf.payload); err != nil {
						return
					}
				}
				if err := client.writeMessage(uf.msgType, uf.payload); err != nil {
					return
				}
				committed = true
				break
			}

			decision, retryErr := classifyBootstrapEvent("", uf.payload, patterns)
			switch decision {
			case bootstrapDecisionRetryableError:
				switched, failoverOK := tryFailover(retryErr, &uf)
				if switched || !failoverOK {
					return
				}

			case bootstrapDecisionBuffer:
				cp := make([]byte, len(uf.payload))
				copy(cp, uf.payload)
				bufferedUpstream = append(bufferedUpstream, wsFrame{msgType: uf.msgType, payload: cp})
				bufferedBytes += len(cp)
				if len(bufferedUpstream) >= maxFrames || bufferedBytes >= maxBytes {
					for _, bf := range bufferedUpstream {
						p.emitUsage(usageCh, activeTarget.Provider, queryModel, bf.payload)
						if err := client.writeMessage(bf.msgType, bf.payload); err != nil {
							return
						}
					}
					bufferedUpstream = nil
					committed = true
				}

			case bootstrapDecisionCommit:
				for _, bf := range bufferedUpstream {
					p.emitUsage(usageCh, activeTarget.Provider, queryModel, bf.payload)
					if err := client.writeMessage(bf.msgType, bf.payload); err != nil {
						return
					}
				}
				bufferedUpstream = nil
				p.emitUsage(usageCh, activeTarget.Provider, queryModel, uf.payload)
				if err := client.writeMessage(uf.msgType, uf.payload); err != nil {
					return
				}
				committed = true
			}
		}
	}

	// Phase 2: Steady-state transparent bidirectional relay.
	for {
		select {
		case <-sessionCtx.Done():
			closeMsg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "session canceled")
			_ = upstream.writeControl(websocket.CloseMessage, closeMsg)
			return

		case <-upstreamPingTicker.C:
			if err := upstream.writeControl(websocket.PingMessage, nil); err != nil {
				p.errors.Add(1)
				_ = client.writeControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "upstream ping failed"))
				return
			}

		case cf, ok := <-clientFrames:
			if !ok {
				return
			}
			if cf.err != nil {
				if !isNormalClose(cf.err) {
					p.errors.Add(1)
				}
				_ = upstream.writeControl(websocket.CloseMessage, closeFrameForError(cf.err))
				_ = upstreamConn.SetReadDeadline(time.Now().Add(realtimeCloseGracePeriod))
				return
			}
			p.clientMessages.Add(1)
			p.bytesRelayed.Add(int64(len(cf.payload)))
			if err := upstream.writeMessage(cf.msgType, cf.payload); err != nil {
				if !isNormalClose(err) {
					p.errors.Add(1)
				}
				_ = client.writeControl(websocket.CloseMessage, closeFrameForError(err))
				return
			}

		case uf, ok := <-upstreamFrames:
			if !ok {
				return
			}
			if uf.err != nil {
				if !isNormalClose(uf.err) {
					p.errors.Add(1)
				}
				_ = client.writeControl(websocket.CloseMessage, closeFrameForError(uf.err))
				_ = clientConn.SetReadDeadline(time.Now().Add(realtimeCloseGracePeriod))
				return
			}
			p.upstreamMessages.Add(1)
			p.bytesRelayed.Add(int64(len(uf.payload)))
			if uf.msgType == websocket.TextMessage {
				p.emitUsage(usageCh, activeTarget.Provider, queryModel, uf.payload)
			}
			if err := client.writeMessage(uf.msgType, uf.payload); err != nil {
				if !isNormalClose(err) {
					p.errors.Add(1)
				}
				_ = upstream.writeControl(websocket.CloseMessage, closeFrameForError(err))
				return
			}
		}
	}
}

// runHTTPBridgeLoop serves client WebSocket response.create turns by invoking
// p.cfg.HTTPExecutor and streaming Responses API JSON events back over the
// persistent WebSocket while preserving previous_response_id across turns.
func (p *ResponsesWSProxy) runHTTPBridgeLoop(
	ctx context.Context,
	r *http.Request,
	queryModel string,
	client *lockedWSConn,
	clientFrames <-chan wsFrame,
	initialFrames []wsFrame,
	usageCh chan ResponsesWSUsage,
) {
	reqHeaders := buildUpstreamDialHeaders(r.Header)

	var (
		turnMu           sync.Mutex
		activeTurnCancel context.CancelFunc
		activeTurnDone   chan struct{}
		lastResponseID   string
		turnWG           sync.WaitGroup
	)
	defer turnWG.Wait()

	cancelActiveTurn := func() {
		turnMu.Lock()
		cancel := activeTurnCancel
		turnMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	defer cancelActiveTurn()

	handleFrame := func(frame wsFrame) bool {
		if frame.err != nil {
			if !isNormalClose(frame.err) {
				p.errors.Add(1)
			}
			return false
		}
		if frame.msgType != websocket.TextMessage {
			_ = writeWSErrorEvent(client, "invalid_request_error", "unsupported_frame_type", "Responses WebSocket expects JSON text frames")
			return true
		}

		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(frame.payload, &env); err != nil {
			_ = writeWSErrorEvent(client, "invalid_request_error", "invalid_json", "Invalid JSON event payload")
			return true
		}

		switch strings.ToLower(strings.TrimSpace(env.Type)) {
		case "ping":
			_ = client.writeMessage(websocket.TextMessage, []byte(`{"type":"pong"}`))
			return true

		case "response.cancel":
			cancelActiveTurn()
			return true

		case "response.create":
			req, err := parseWSResponseCreate(frame.payload, queryModel)
			if err != nil {
				_ = writeWSErrorEvent(client, "invalid_request_error", "invalid_request", err.Error())
				return true
			}

			turnMu.Lock()
			if activeTurnDone != nil {
				select {
				case <-activeTurnDone:
					activeTurnDone = nil
					activeTurnCancel = nil
				default:
					turnMu.Unlock()
					_ = writeWSErrorEvent(client, "invalid_request_error", "conversation_already_has_active_response", "A response is already in progress on this connection")
					return true
				}
			}

			// Preserve previous_response_id across turns on the same persistent socket.
			if strings.TrimSpace(req.PreviousResponseID) == "" && !p.cfg.DisableAutoChain && lastResponseID != "" {
				req.PreviousResponseID = lastResponseID
			}
			req.Stream = true

			turnCtx, turnCancel := context.WithCancel(ctx)
			done := make(chan struct{})
			activeTurnCancel = turnCancel
			activeTurnDone = done
			turnMu.Unlock()

			turnWG.Add(1)
			go func(execReq *ResponsesRequest) {
				defer turnWG.Done()
				defer close(done)
				defer turnCancel()

				completedID := p.executeBridgeTurn(turnCtx, execReq, reqHeaders, client, usageCh)
				if completedID != "" {
					turnMu.Lock()
					lastResponseID = completedID
					turnMu.Unlock()
				}
			}(req)
			return true

		default:
			_ = writeWSErrorEvent(client, "invalid_request_error", "unsupported_event_type", fmt.Sprintf("Unsupported event type %q", env.Type))
			return true
		}
	}

	// Process any pre-queued client frames handed over from a failed direct WS bootstrap.
	for _, initFrame := range initialFrames {
		if !handleFrame(initFrame) {
			return
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case frame, ok := <-clientFrames:
			if !ok {
				return
			}
			p.clientMessages.Add(1)
			p.bytesRelayed.Add(int64(len(frame.payload)))
			if !handleFrame(frame) {
				return
			}
		}
	}
}

func (p *ResponsesWSProxy) executeBridgeTurn(
	ctx context.Context,
	req *ResponsesRequest,
	headers http.Header,
	client *lockedWSConn,
	usageCh chan ResponsesWSUsage,
) (completedResponseID string) {
	stream, err := p.cfg.HTTPExecutor(ctx, req, headers)
	if err != nil {
		if ctx.Err() != nil {
			return ""
		}
		p.errors.Add(1)
		_ = writeWSErrorEvent(client, "server_error", "execution_failed", err.Error())
		return ""
	}
	if stream == nil {
		p.errors.Add(1)
		_ = writeWSErrorEvent(client, "server_error", "empty_response", "HTTP executor returned nil stream")
		return ""
	}

	sendEvent := func(payload []byte) error {
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) == 0 {
			return nil
		}
		p.upstreamMessages.Add(1)
		p.bytesRelayed.Add(int64(len(trimmed)))
		if id := extractResponseIDFromEvent(trimmed); id != "" {
			completedResponseID = id
		}
		p.emitUsage(usageCh, stream.Provider, req.Model, trimmed)
		return client.writeMessage(websocket.TextMessage, trimmed)
	}

	switch {
	case stream.SSEStream != nil:
		defer func() { _ = stream.SSEStream.Close() }()
		bs, bsErr := BootstrapStream(ctx, stream.SSEStream, p.cfg.Bootstrap)
		if bsErr != nil {
			if ctx.Err() != nil {
				return completedResponseID
			}
			p.errors.Add(1)
			code := "upstream_error"
			var retryErr *BootstrapRetryableError
			if errors.As(bsErr, &retryErr) && retryErr.Code != "" {
				code = retryErr.Code
			}
			_ = writeWSErrorEvent(client, "server_error", code, bsErr.Error())
			return completedResponseID
		}
		if err := forwardSSEAsWSEvents(ctx, bs, sendEvent); err != nil && ctx.Err() == nil {
			p.errors.Add(1)
			_ = writeWSErrorEvent(client, "server_error", "stream_error", err.Error())
		}
		return completedResponseID

	case stream.ChatChunks != nil:
		bs, bsErr := BootstrapChatStream(ctx, stream.ChatChunks, stream.ChatErrs, p.cfg.Bootstrap.MaxFrames)
		if bsErr != nil {
			if ctx.Err() != nil {
				return completedResponseID
			}
			p.errors.Add(1)
			_ = writeWSErrorEvent(client, "server_error", "upstream_error", bsErr.Error())
			return completedResponseID
		}
		translator := NewResponsesStreamTranslator("", req.Model)
		translator.SetRequest(req)

		emitSSEFrames := func(frames [][]byte) bool {
			for _, f := range frames {
				data := extractDataFromSSEFrame(f)
				if len(data) == 0 {
					continue
				}
				if err := sendEvent(data); err != nil {
					return false
				}
			}
			return true
		}

		if !emitSSEFrames(translator.StartFrames()) {
			return completedResponseID
		}
		for _, chunk := range bs.Buffered {
			if !emitSSEFrames(translator.TranslateChunk(chunk)) {
				return completedResponseID
			}
		}

		chunks := bs.Chunks
		errs := bs.Errs
		var streamErr error
		for chunks != nil || errs != nil {
			select {
			case <-ctx.Done():
				return completedResponseID
			case chunk, ok := <-chunks:
				if !ok {
					chunks = nil
					continue
				}
				if chunk == nil {
					continue
				}
				if !emitSSEFrames(translator.TranslateChunk(chunk)) {
					return completedResponseID
				}
			case err, ok := <-errs:
				if !ok {
					errs = nil
					continue
				}
				if err != nil {
					streamErr = err
				}
			}
		}

		if streamErr != nil {
			p.errors.Add(1)
			_ = sendEvent(extractDataFromSSEFrame(translator.ErrorFrame("stream_error", streamErr.Error())))
			return completedResponseID
		}
		emitSSEFrames(translator.FinishFrames())
		return completedResponseID

	case stream.Response != nil:
		resp := *stream.Response
		if resp.ID == "" {
			resp.ID = generateID("resp_")
		}
		if resp.Object == "" {
			resp.Object = "response"
		}
		if resp.Model == "" {
			resp.Model = req.Model
		}
		if resp.CreatedAt == 0 {
			resp.CreatedAt = time.Now().Unix()
		}
		if resp.Status == "" {
			resp.Status = "completed"
		}

		inProgress := resp
		inProgress.Status = "in_progress"
		inProgress.Output = make([]ResponseOutputItem, 0)
		inProgress.OutputText = ""
		inProgress.Usage = nil

		seq := 0
		nextSeq := func() int {
			s := seq
			seq++
			return s
		}
		marshalAndSend := func(v any) bool {
			b, err := json.Marshal(v)
			if err != nil {
				return false
			}
			return sendEvent(b) == nil
		}

		type lifecycleEvt struct {
			Type           string            `json:"type"`
			SequenceNumber int               `json:"sequence_number"`
			Response       ResponsesResponse `json:"response"`
		}
		if !marshalAndSend(lifecycleEvt{Type: "response.created", SequenceNumber: nextSeq(), Response: inProgress}) {
			return completedResponseID
		}
		if !marshalAndSend(lifecycleEvt{Type: "response.in_progress", SequenceNumber: nextSeq(), Response: inProgress}) {
			return completedResponseID
		}

		text := resp.OutputText
		if text == "" {
			var sb strings.Builder
			for _, item := range resp.Output {
				for _, c := range item.Content {
					if c.Text != "" {
						sb.WriteString(c.Text)
					}
				}
			}
			text = sb.String()
		}
		if text != "" {
			msgID := generateID("msg_")
			type textDeltaEvt struct {
				Type           string `json:"type"`
				SequenceNumber int    `json:"sequence_number"`
				ItemID         string `json:"item_id"`
				OutputIndex    int    `json:"output_index"`
				ContentIndex   int    `json:"content_index"`
				Delta          string `json:"delta"`
			}
			if !marshalAndSend(textDeltaEvt{
				Type:           "response.output_text.delta",
				SequenceNumber: nextSeq(),
				ItemID:         msgID,
				OutputIndex:    0,
				ContentIndex:   0,
				Delta:          text,
			}) {
				return completedResponseID
			}
		}

		terminalType := "response.completed"
		if resp.Status == "incomplete" {
			terminalType = "response.incomplete"
		}
		marshalAndSend(lifecycleEvt{Type: terminalType, SequenceNumber: nextSeq(), Response: resp})
		return resp.ID

	default:
		p.errors.Add(1)
		_ = writeWSErrorEvent(client, "server_error", "empty_stream", "HTTPResponseStream has no SSEStream, ChatChunks, or Response")
		return ""
	}
}

func forwardSSEAsWSEvents(ctx context.Context, r io.Reader, emit func([]byte) error) error {
	br := bufio.NewReaderSize(r, bootstrapReaderBufSize)
	var dataLines []string

	flushFrame := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if joined == "" || joined == "[DONE]" {
			return nil
		}
		return emit([]byte(joined))
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if emitErr := flushFrame(); emitErr != nil {
					return emitErr
				}
			} else if !strings.HasPrefix(trimmed, ":") && strings.HasPrefix(trimmed, "data:") {
				val := strings.TrimPrefix(trimmed, "data:")
				val = strings.TrimPrefix(val, " ")
				dataLines = append(dataLines, val)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return flushFrame()
			}
			return err
		}
	}
}

func extractDataFromSSEFrame(frame []byte) []byte {
	var dataLines [][]byte
	for _, rawLine := range bytes.Split(frame, []byte("\n")) {
		line := bytes.TrimSuffix(rawLine, []byte("\r"))
		if bytes.HasPrefix(line, []byte("data:")) {
			val := bytes.TrimPrefix(line, []byte("data:"))
			val = bytes.TrimPrefix(val, []byte(" "))
			dataLines = append(dataLines, val)
		}
	}
	if len(dataLines) == 0 {
		return nil
	}
	return bytes.Join(dataLines, []byte("\n"))
}

func parseWSResponseCreate(payload []byte, defaultModel string) (*ResponsesRequest, error) {
	// Support both flat OpenAI Responses WS format:
	//   {"type":"response.create","model":"gpt-5","input":"hi","previous_response_id":"resp_1"}
	// and nested format:
	//   {"type":"response.create","response":{"model":"gpt-5","input":"hi"}}
	var wrapper struct {
		Response json.RawMessage `json:"response"`
	}
	target := payload
	if json.Unmarshal(payload, &wrapper) == nil && isNonEmptyJSON(wrapper.Response) {
		trimmed := bytes.TrimSpace(wrapper.Response)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			target = trimmed
		}
	}

	var req ResponsesRequest
	if err := json.Unmarshal(target, &req); err != nil {
		return nil, fmt.Errorf("invalid response.create payload: %w", err)
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = defaultModel
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, errors.New("model is required in response.create or query string")
	}
	return &req, nil
}

func writeWSErrorEvent(dst *lockedWSConn, errType, code, message string) error {
	if code == "" {
		code = "error"
	}
	type wsErrBody struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	type wsErrEvent struct {
		Type  string    `json:"type"`
		Error wsErrBody `json:"error"`
	}
	b, err := json.Marshal(wsErrEvent{
		Type: "error",
		Error: wsErrBody{
			Type:    errType,
			Code:    code,
			Message: message,
		},
	})
	if err != nil {
		return err
	}
	return dst.writeMessage(websocket.TextMessage, b)
}

var (
	responsesCompletedNeedle  = []byte("response.completed")
	responsesIncompleteNeedle = []byte("response.incomplete")
)

func extractResponseIDFromEvent(payload []byte) string {
	var env struct {
		Type     string `json:"type"`
		Response *struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &env); err != nil || env.Response == nil {
		return ""
	}
	switch env.Type {
	case "response.completed", "response.incomplete", "response.created":
		return strings.TrimSpace(env.Response.ID)
	default:
		return ""
	}
}

func extractResponsesCompletedUsage(payload []byte) (ResponsesWSUsage, bool) {
	if !bytes.Contains(payload, responsesCompletedNeedle) && !bytes.Contains(payload, responsesIncompleteNeedle) {
		return ResponsesWSUsage{}, false
	}
	var env struct {
		Type     string `json:"type"`
		Response *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				InputTokens        int32 `json:"input_tokens"`
				OutputTokens       int32 `json:"output_tokens"`
				TotalTokens        int32 `json:"total_tokens"`
				InputTokensDetails *struct {
					CachedTokens int32 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
				OutputTokensDetails *struct {
					ReasoningTokens int32 `json:"reasoning_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return ResponsesWSUsage{}, false
	}
	if (env.Type != "response.completed" && env.Type != "response.incomplete") || env.Response == nil || env.Response.Usage == nil {
		return ResponsesWSUsage{}, false
	}
	u := env.Response.Usage
	out := ResponsesWSUsage{
		ResponseID:   env.Response.ID,
		Model:        env.Response.Model,
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		TotalTokens:  u.TotalTokens,
	}
	if u.InputTokensDetails != nil {
		out.CachedTokens = u.InputTokensDetails.CachedTokens
	}
	if u.OutputTokensDetails != nil {
		out.ReasoningTokens = u.OutputTokensDetails.ReasoningTokens
	}
	if out.TotalTokens == 0 && (out.InputTokens > 0 || out.OutputTokens > 0) {
		out.TotalTokens = out.InputTokens + out.OutputTokens
	}
	return out, true
}
