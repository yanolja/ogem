package protocol

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	defaultRealtimeMaxMessageBytes  int64 = 4 << 20 // 4 MiB
	defaultRealtimeHandshakeTimeout       = 15 * time.Second
	defaultRealtimePingInterval           = 30 * time.Second
	defaultRealtimeWriteTimeout           = 15 * time.Second

	realtimeCloseGracePeriod  = 250 * time.Millisecond
	realtimeCloseWriteTimeout = 2 * time.Second
	maxCloseReasonBytes       = 123 // RFC 6455 control frame max 125 bytes minus 2-byte status code
	usageHookQueueSize        = 64
)

// ErrRealtimeModelNotFound may be returned by a RealtimeTargetResolver to
// indicate that the requested model is unknown or unsupported for Realtime
// sessions, causing RealtimeProxy to respond with HTTP 404.
var ErrRealtimeModelNotFound = errors.New("realtime model not found")

// RealtimeUsage reports token usage extracted from upstream OpenAI Realtime
// "response.done" server events.
type RealtimeUsage struct {
	InputTokens       int32 `json:"input_tokens"`
	OutputTokens      int32 `json:"output_tokens"`
	TotalTokens       int32 `json:"total_tokens"`
	CachedTokens      int32 `json:"cached_tokens,omitempty"`
	AudioInputTokens  int32 `json:"audio_input_tokens,omitempty"`
	AudioOutputTokens int32 `json:"audio_output_tokens,omitempty"`
}

// RealtimeUpstream describes the resolved upstream WebSocket endpoint and
// handshake headers for a Realtime API session.
type RealtimeUpstream struct {
	// URL is the upstream WebSocket endpoint (must use ws:// or wss://), e.g.
	// "wss://api.openai.com/v1/realtime".
	URL string
	// Headers contains explicitly configured upstream handshake headers such as
	// Authorization. GA Realtime handshake is used by default (no implicit
	// OpenAI-Beta header is assumed or forwarded from untrusted clients).
	// The caller's map is never mutated.
	Headers http.Header
}

// RealtimeTargetResolver resolves a requested model name to its upstream
// Realtime WebSocket target before the client connection is upgraded.
type RealtimeTargetResolver func(ctx context.Context, model string) (RealtimeUpstream, error)

// RealtimeConfig configures RealtimeProxy behavior. All zero values fall back
// to safe production defaults.
type RealtimeConfig struct {
	// MaxMessageBytes bounds the maximum WebSocket message size accepted from
	// either peer (default 4 MiB).
	MaxMessageBytes int64
	// HandshakeTimeout bounds the WebSocket dial and upgrade handshakes
	// (default 15s).
	HandshakeTimeout time.Duration
	// PingInterval controls how frequently keepalive WebSocket pings are sent
	// to both peers (default 30s).
	PingInterval time.Duration
	// WriteTimeout bounds individual WebSocket frame writes (default 15s).
	WriteTimeout time.Duration
	// AllowedOrigins specifies exact allowed browser Origin header values.
	// When empty, non-browser clients (absent Origin header) are permitted and
	// browser Origin headers must match the request Host (same-origin).
	// When non-empty, any request bearing an Origin header must strictly
	// exact-match one of the configured values (fail-closed).
	AllowedOrigins []string
	// UsageHook, when non-nil, is invoked asynchronously and safely (without
	// blocking frame relay or logging payload content) whenever an upstream
	// text frame carries a "response.done" event with token usage metadata.
	UsageHook func(ctx context.Context, model string, usage RealtimeUsage)
}

// RealtimeStats captures point-in-time atomic telemetry for a RealtimeProxy.
type RealtimeStats struct {
	ActiveSessions   int64 `json:"active_sessions"`
	TotalSessions    int64 `json:"total_sessions"`
	ClientMessages   int64 `json:"client_messages"`
	UpstreamMessages int64 `json:"upstream_messages"`
	BytesRelayed     int64 `json:"bytes_relayed"`
	Errors           int64 `json:"errors"`
}

// RealtimeProxy is a fail-closed bidirectional WebSocket proxy for OpenAI
// Realtime / voice-agent sessions (/v1/realtime).
type RealtimeProxy struct {
	resolver       RealtimeTargetResolver
	cfg            RealtimeConfig
	allowedOrigins map[string]struct{}

	activeSessions   atomic.Int64
	totalSessions    atomic.Int64
	clientMessages   atomic.Int64
	upstreamMessages atomic.Int64
	bytesRelayed     atomic.Int64
	errors           atomic.Int64
}

// NewRealtimeProxy constructs a RealtimeProxy with safe defaults applied for
// any zero-valued configuration fields.
func NewRealtimeProxy(resolver RealtimeTargetResolver, cfg RealtimeConfig) *RealtimeProxy {
	normalized := RealtimeConfig{
		MaxMessageBytes:  cfg.MaxMessageBytes,
		HandshakeTimeout: cfg.HandshakeTimeout,
		PingInterval:     cfg.PingInterval,
		WriteTimeout:     cfg.WriteTimeout,
		UsageHook:        cfg.UsageHook,
	}
	if normalized.MaxMessageBytes <= 0 {
		normalized.MaxMessageBytes = defaultRealtimeMaxMessageBytes
	}
	if normalized.HandshakeTimeout <= 0 {
		normalized.HandshakeTimeout = defaultRealtimeHandshakeTimeout
	}
	if normalized.PingInterval <= 0 {
		normalized.PingInterval = defaultRealtimePingInterval
	}
	if normalized.WriteTimeout <= 0 {
		normalized.WriteTimeout = defaultRealtimeWriteTimeout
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

	return &RealtimeProxy{
		resolver:       resolver,
		cfg:            normalized,
		allowedOrigins: origins,
	}
}

// Stats returns a consistent snapshot of proxy session and relay counters.
func (p *RealtimeProxy) Stats() RealtimeStats {
	return RealtimeStats{
		ActiveSessions:   p.activeSessions.Load(),
		TotalSessions:    p.totalSessions.Load(),
		ClientMessages:   p.clientMessages.Load(),
		UpstreamMessages: p.upstreamMessages.Load(),
		BytesRelayed:     p.bytesRelayed.Load(),
		Errors:           p.errors.Load(),
	}
}

// ServeHTTP validates the Realtime upgrade request, dials the resolved
// upstream WebSocket endpoint first, upgrades the client connection, and pumps
// frames bidirectionally until either side closes or the context is canceled.
func (p *RealtimeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	if !p.isOriginAllowed(r) {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusForbidden, "permission_error", "origin_not_allowed", "Origin not allowed")
		return
	}

	query := r.URL.Query()
	model := strings.TrimSpace(query.Get("model"))
	callID := strings.TrimSpace(query.Get("call_id"))
	intent := strings.TrimSpace(query.Get("intent"))
	if model == "" && callID == "" && !strings.EqualFold(intent, "transcription") {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "Query parameter 'model', 'call_id', or 'intent=transcription' is required")
		return
	}

	if p.resolver == nil {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "realtime_not_configured", "Realtime proxy upstream resolver is not configured")
		return
	}

	upstream, err := p.resolver(r.Context(), model)
	if err != nil {
		p.errors.Add(1)
		if errors.Is(err, ErrRealtimeModelNotFound) {
			WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "model_not_found", "Requested realtime model was not found")
			return
		}
		WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_resolution_failed", "Failed to resolve realtime upstream")
		return
	}

	upstreamURL, err := buildRealtimeUpstreamURL(upstream.URL, model, callID, intent)
	if err != nil {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusBadGateway, "server_error", "invalid_upstream_url", "Invalid realtime upstream endpoint")
		return
	}

	wantsRealtimeSubprotocol := false
	for _, sp := range websocket.Subprotocols(r) {
		if sp == "realtime" {
			wantsRealtimeSubprotocol = true
			break
		}
	}

	dialHeaders := buildUpstreamDialHeaders(upstream.Headers)
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: p.cfg.HandshakeTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	if wantsRealtimeSubprotocol {
		dialer.Subprotocols = []string{"realtime"}
	}

	upstreamConn, upstreamResp, err := dialer.DialContext(r.Context(), upstreamURL, dialHeaders)
	if upstreamResp != nil && upstreamResp.Body != nil {
		_ = upstreamResp.Body.Close()
	}
	if err != nil {
		p.errors.Add(1)
		WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_unavailable", "Failed to connect to realtime upstream")
		return
	}
	defer func() { _ = upstreamConn.Close() }()

	upgrader := websocket.Upgrader{
		HandshakeTimeout: p.cfg.HandshakeTimeout,
		CheckOrigin:      p.isOriginAllowed,
	}
	if wantsRealtimeSubprotocol {
		upgrader.Subprotocols = []string{"realtime"}
	}
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		// upgrader.Upgrade already writes the HTTP error response.
		p.errors.Add(1)
		return
	}
	defer func() { _ = clientConn.Close() }()

	p.proxySession(r.Context(), model, clientConn, upstreamConn)
}

func (p *RealtimeProxy) isOriginAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		// Non-browser CLI/SDK clients typically omit the Origin header.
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

	// Default policy when AllowedOrigins is empty: strict same-origin check.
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

func buildRealtimeUpstreamURL(rawURL, model, callID, intent string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("empty upstream URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return "", errors.New("upstream URL scheme must be ws or wss")
	}
	if u.Host == "" {
		return "", errors.New("upstream URL host is required")
	}
	u.Scheme = scheme

	q := u.Query()
	// Always enforce the authorized requested model when provided,
	// overwriting any mismatched model query parameter already present.
	if model != "" {
		q.Set("model", model)
	}
	if callID != "" {
		q.Set("call_id", callID)
	}
	if intent != "" {
		q.Set("intent", intent)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildUpstreamDialHeaders(upstreamHeaders http.Header) http.Header {
	out := make(http.Header)
	for k, vals := range upstreamHeaders {
		if isWebSocketHopHeader(k) {
			continue
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[http.CanonicalHeaderKey(k)] = copied
	}
	return out
}

func isWebSocketHopHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Connection", "Upgrade", "Host",
		"Sec-Websocket-Key", "Sec-Websocket-Version",
		"Sec-Websocket-Extensions", "Sec-Websocket-Accept":
		return true
	default:
		return false
	}
}

type lockedWSConn struct {
	conn         *websocket.Conn
	writeMu      sync.Mutex
	writeTimeout time.Duration
}

func (c *lockedWSConn) writeMessage(msgType int, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
		return err
	}
	return c.conn.WriteMessage(msgType, payload)
}

func (c *lockedWSConn) writeControl(msgType int, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	timeout := c.writeTimeout
	if msgType == websocket.CloseMessage && timeout > realtimeCloseWriteTimeout {
		timeout = realtimeCloseWriteTimeout
	}
	return c.conn.WriteControl(msgType, payload, time.Now().Add(timeout))
}

func (c *lockedWSConn) installControlHandlers() {
	c.conn.SetPingHandler(func(appData string) error {
		err := c.writeControl(websocket.PongMessage, []byte(appData))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	c.conn.SetCloseHandler(func(code int, _ string) error {
		var payload []byte
		if isForwardableCloseCode(code) {
			payload = websocket.FormatCloseMessage(code, "")
		}
		_ = c.writeControl(websocket.CloseMessage, payload)
		return nil
	})
}

func (p *RealtimeProxy) proxySession(ctx context.Context, model string, clientConn, upstreamConn *websocket.Conn) {
	p.totalSessions.Add(1)
	p.activeSessions.Add(1)
	defer p.activeSessions.Add(-1)

	clientConn.SetReadLimit(p.cfg.MaxMessageBytes)
	upstreamConn.SetReadLimit(p.cfg.MaxMessageBytes)

	client := &lockedWSConn{conn: clientConn, writeTimeout: p.cfg.WriteTimeout}
	upstream := &lockedWSConn{conn: upstreamConn, writeTimeout: p.cfg.WriteTimeout}
	client.installControlHandlers()
	upstream.installControlHandlers()

	var (
		usageCh chan RealtimeUsage
		hookWG  sync.WaitGroup
	)
	if p.cfg.UsageHook != nil {
		usageCh = make(chan RealtimeUsage, usageHookQueueSize)
		hookFn := p.cfg.UsageHook
		hookWG.Add(1)
		go func() {
			defer hookWG.Done()
			for usage := range usageCh {
				func(u RealtimeUsage) {
					defer func() { _ = recover() }()
					hookFn(ctx, model, u)
				}(usage)
			}
		}()
	}

	var closing atomic.Bool
	pumpStopping := make(chan struct{})
	var stopOnce sync.Once
	signalStop := func() {
		stopOnce.Do(func() { close(pumpStopping) })
	}

	var wg sync.WaitGroup

	// Keepalive ping & parent context cancellation watcher.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(p.cfg.PingInterval)
		defer ticker.Stop()

		for {
			select {
			case <-pumpStopping:
				return
			case <-ctx.Done():
				if closing.CompareAndSwap(false, true) {
					closeMsg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "session canceled")
					_ = client.writeControl(websocket.CloseMessage, closeMsg)
					_ = upstream.writeControl(websocket.CloseMessage, closeMsg)
					_ = clientConn.Close()
					_ = upstreamConn.Close()
				}
				return
			case <-ticker.C:
				if err := client.writeControl(websocket.PingMessage, nil); err != nil {
					if closing.CompareAndSwap(false, true) {
						p.errors.Add(1)
						_ = clientConn.Close()
						_ = upstreamConn.Close()
					}
					return
				}
				if err := upstream.writeControl(websocket.PingMessage, nil); err != nil {
					if closing.CompareAndSwap(false, true) {
						p.errors.Add(1)
						_ = clientConn.Close()
						_ = upstreamConn.Close()
					}
					return
				}
			}
		}
	}()

	relay := func(src, dst *lockedWSConn, msgCounter *atomic.Int64, inspectUsage bool) {
		defer wg.Done()
		for {
			msgType, payload, err := src.conn.ReadMessage()
			if err != nil {
				if closing.CompareAndSwap(false, true) {
					if !isNormalClose(err) {
						p.errors.Add(1)
					}
					_ = dst.writeControl(websocket.CloseMessage, closeFrameForError(err))
					signalStop()
					_ = dst.conn.SetReadDeadline(time.Now().Add(realtimeCloseGracePeriod))
					_ = src.conn.Close()
				}
				return
			}

			msgCounter.Add(1)
			p.bytesRelayed.Add(int64(len(payload)))

			if inspectUsage && usageCh != nil && msgType == websocket.TextMessage {
				if usage, ok := extractRealtimeResponseDoneUsage(payload); ok {
					select {
					case usageCh <- usage:
					default:
						// Never block frame relay if hook consumer is saturated.
					}
				}
			}

			if err := dst.writeMessage(msgType, payload); err != nil {
				if closing.CompareAndSwap(false, true) {
					if !isNormalClose(err) {
						p.errors.Add(1)
					}
					_ = src.writeControl(websocket.CloseMessage, closeFrameForError(err))
					signalStop()
					_ = src.conn.SetReadDeadline(time.Now().Add(realtimeCloseGracePeriod))
					_ = dst.conn.Close()
				}
				return
			}
		}
	}

	wg.Add(2)
	go relay(client, upstream, &p.clientMessages, false)
	go relay(upstream, client, &p.upstreamMessages, true)

	wg.Wait()
	signalStop()
	if usageCh != nil {
		close(usageCh)
		hookWG.Wait()
	}
}

var realtimeResponseDoneNeedle = []byte("response.done")

func extractRealtimeResponseDoneUsage(payload []byte) (RealtimeUsage, bool) {
	if !bytes.Contains(payload, realtimeResponseDoneNeedle) {
		return RealtimeUsage{}, false
	}
	var env struct {
		Type     string `json:"type"`
		Response *struct {
			Usage *struct {
				InputTokens       int32 `json:"input_tokens"`
				OutputTokens      int32 `json:"output_tokens"`
				TotalTokens       int32 `json:"total_tokens"`
				CachedTokens      int32 `json:"cached_tokens"`
				AudioInputTokens  int32 `json:"audio_input_tokens"`
				AudioOutputTokens int32 `json:"audio_output_tokens"`
				InputTokenDetails *struct {
					CachedTokens int32 `json:"cached_tokens"`
					AudioTokens  int32 `json:"audio_tokens"`
				} `json:"input_token_details"`
				OutputTokenDetails *struct {
					AudioTokens int32 `json:"audio_tokens"`
				} `json:"output_token_details"`
				InputTokensDetails *struct {
					CachedTokens int32 `json:"cached_tokens"`
					AudioTokens  int32 `json:"audio_tokens"`
				} `json:"input_tokens_details"`
				OutputTokensDetails *struct {
					AudioTokens int32 `json:"audio_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return RealtimeUsage{}, false
	}
	if env.Type != "response.done" || env.Response == nil || env.Response.Usage == nil {
		return RealtimeUsage{}, false
	}
	u := env.Response.Usage
	out := RealtimeUsage{
		InputTokens:       u.InputTokens,
		OutputTokens:      u.OutputTokens,
		TotalTokens:       u.TotalTokens,
		CachedTokens:      u.CachedTokens,
		AudioInputTokens:  u.AudioInputTokens,
		AudioOutputTokens: u.AudioOutputTokens,
	}
	if u.InputTokenDetails != nil {
		if u.InputTokenDetails.CachedTokens > 0 {
			out.CachedTokens = u.InputTokenDetails.CachedTokens
		}
		if u.InputTokenDetails.AudioTokens > 0 {
			out.AudioInputTokens = u.InputTokenDetails.AudioTokens
		}
	} else if u.InputTokensDetails != nil {
		if u.InputTokensDetails.CachedTokens > 0 {
			out.CachedTokens = u.InputTokensDetails.CachedTokens
		}
		if u.InputTokensDetails.AudioTokens > 0 {
			out.AudioInputTokens = u.InputTokensDetails.AudioTokens
		}
	}
	if u.OutputTokenDetails != nil {
		if u.OutputTokenDetails.AudioTokens > 0 {
			out.AudioOutputTokens = u.OutputTokenDetails.AudioTokens
		}
	} else if u.OutputTokensDetails != nil {
		if u.OutputTokensDetails.AudioTokens > 0 {
			out.AudioOutputTokens = u.OutputTokensDetails.AudioTokens
		}
	}
	if out.TotalTokens == 0 && (out.InputTokens > 0 || out.OutputTokens > 0) {
		out.TotalTokens = out.InputTokens + out.OutputTokens
	}
	return out, true
}

func isNormalClose(err error) bool {
	return websocket.IsCloseError(
		err,
		websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseNoStatusReceived,
	)
}

func isForwardableCloseCode(code int) bool {
	if code >= 3000 && code <= 4999 {
		return true
	}
	switch code {
	case websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseProtocolError,
		websocket.CloseUnsupportedData,
		websocket.CloseInvalidFramePayloadData,
		websocket.ClosePolicyViolation,
		websocket.CloseMessageTooBig,
		websocket.CloseMandatoryExtension,
		websocket.CloseInternalServerErr,
		websocket.CloseServiceRestart,
		websocket.CloseTryAgainLater,
		1014: // RFC 6455 / IANA Bad Gateway
		return true
	default:
		return false
	}
}

func closeFrameForError(err error) []byte {
	if errors.Is(err, websocket.ErrReadLimit) {
		return websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message exceeds maximum allowed size")
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		if isForwardableCloseCode(ce.Code) {
			return websocket.FormatCloseMessage(ce.Code, truncateCloseReason(ce.Text))
		}
		if ce.Code == websocket.CloseNoStatusReceived {
			return websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		}
	}
	return websocket.FormatCloseMessage(websocket.CloseGoingAway, "peer disconnected")
}

func truncateCloseReason(reason string) string {
	if len(reason) <= maxCloseReasonBytes {
		return reason
	}
	// Truncate cleanly at a UTF-8 rune boundary.
	n := maxCloseReasonBytes
	for n > 0 && !utf8.RuneStart(reason[n]) {
		n--
	}
	return reason[:n]
}
