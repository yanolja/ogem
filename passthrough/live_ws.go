package passthrough

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultLiveMaxMessageBytes  int64 = 4 << 20 // 4 MiB
	defaultLiveHandshakeTimeout       = 15 * time.Second
	defaultLiveWriteTimeout           = 15 * time.Second
	defaultLivePingInterval           = 30 * time.Second
	liveCloseWriteTimeout             = 2 * time.Second
	liveCloseGracePeriod              = 200 * time.Millisecond
	maxWSCloseReasonBytes             = 123
)

// LiveSessionEvent contains telemetry emitted when a Gemini / Vertex Live
// WebSocket session terminates.
type LiveSessionEvent struct {
	Provider          string        `json:"provider"`
	Path              string        `json:"path"`
	Model             string        `json:"model,omitempty"`
	ClientMessages    int64         `json:"client_messages"`
	UpstreamMessages  int64         `json:"upstream_messages"`
	BytesFromClient   int64         `json:"bytes_from_client"`
	BytesFromUpstream int64         `json:"bytes_from_upstream"`
	InputTokens       int           `json:"input_tokens,omitempty"`
	OutputTokens      int           `json:"output_tokens,omitempty"`
	CachedInputTokens int           `json:"cached_input_tokens,omitempty"`
	CostUSD           float64       `json:"cost_usd,omitempty"`
	Duration          time.Duration `json:"duration"`
	CloseCode         int           `json:"close_code,omitempty"`
	Error             string        `json:"error,omitempty"`
}

// LiveSessionCallback receives session telemetry after a Live WebSocket session finishes.
type LiveSessionCallback func(ctx context.Context, ev LiveSessionEvent)

// LiveWSConfig configures the bidirectional Gemini / Vertex Live WebSocket proxy.
type LiveWSConfig struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// UpstreamURL overrides the upstream WebSocket URL for all routes when set.
	UpstreamURL string `yaml:"upstream_url,omitempty" json:"upstream_url,omitempty"`
	// VertexUpstreamURL optionally overrides only the /vertex_ai/live upstream URL.
	VertexUpstreamURL string `yaml:"vertex_upstream_url,omitempty" json:"vertex_upstream_url,omitempty"`
	// StudioUpstreamURL optionally overrides only the /v1beta/live upstream URL.
	StudioUpstreamURL    string              `yaml:"studio_upstream_url,omitempty" json:"studio_upstream_url,omitempty"`
	VertexProject        string              `yaml:"vertex_project,omitempty" json:"vertex_project,omitempty"`
	VertexLocation       string              `yaml:"vertex_location,omitempty" json:"vertex_location,omitempty"`
	StudioAPIKey         string              `yaml:"studio_api_key,omitempty" json:"-"`
	TokenSource          oauth2.TokenSource  `yaml:"-" json:"-"`
	AllowedOrigins       []string            `yaml:"allowed_origins,omitempty" json:"allowed_origins,omitempty"`
	AllowPrivateNetworks bool                `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	MaxMessageBytes      int64               `yaml:"max_message_bytes,omitempty" json:"max_message_bytes,omitempty"`
	HandshakeTimeout     time.Duration       `yaml:"handshake_timeout,omitempty" json:"handshake_timeout,omitempty"`
	WriteTimeout         time.Duration       `yaml:"write_timeout,omitempty" json:"write_timeout,omitempty"`
	PingInterval         time.Duration       `yaml:"ping_interval,omitempty" json:"ping_interval,omitempty"`
	SessionCallback      LiveSessionCallback `yaml:"-" json:"-"`
	Logger               *zap.Logger         `yaml:"-" json:"-"`
}

// LiveWSHandler proxies bidirectional WebSocket sessions for Vertex AI Live
// (/vertex_ai/live) and Gemini Studio Live (/v1beta/live).
type LiveWSHandler struct {
	upstreamURL       string
	vertexUpstreamURL string
	studioUpstreamURL string
	vertexProject     string
	vertexLocation    string
	studioAPIKey      string
	allowedOrigins    map[string]struct{}
	allowPrivate      bool
	maxMessageBytes   int64
	handshakeTimeout  time.Duration
	writeTimeout      time.Duration
	pingInterval      time.Duration
	sessionCallback   LiveSessionCallback
	logger            *zap.Logger

	tsMu        sync.Mutex
	tokenSource oauth2.TokenSource
}

// NewLiveWSHandler constructs a validated LiveWSHandler.
func NewLiveWSHandler(cfg LiveWSConfig) (*LiveWSHandler, error) {
	loc := strings.TrimSpace(cfg.VertexLocation)
	if loc == "" {
		loc = defaultVertexLocation
	}
	if !isValidIdentifier(loc) {
		return nil, fmt.Errorf("passthrough/live_ws: invalid vertex location %q", loc)
	}

	wsOpts := safenet.URLOptions{
		AllowedSchemes: []string{"ws", "wss"},
		AllowPrivate:   cfg.AllowPrivateNetworks,
	}
	for _, pair := range []struct {
		name string
		raw  string
	}{
		{"upstream_url", cfg.UpstreamURL},
		{"vertex_upstream_url", cfg.VertexUpstreamURL},
		{"studio_upstream_url", cfg.StudioUpstreamURL},
	} {
		if trimmed := strings.TrimSpace(pair.raw); trimmed != "" {
			if _, err := safenet.ValidateURL(trimmed, wsOpts); err != nil {
				return nil, fmt.Errorf("passthrough/live_ws: invalid %s: %w", pair.name, err)
			}
		}
	}

	maxMsg := cfg.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = defaultLiveMaxMessageBytes
	}
	handshakeTimeout := cfg.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultLiveHandshakeTimeout
	}
	writeTimeout := cfg.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultLiveWriteTimeout
	}
	pingInterval := cfg.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultLivePingInterval
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &LiveWSHandler{
		upstreamURL:       strings.TrimSpace(cfg.UpstreamURL),
		vertexUpstreamURL: strings.TrimSpace(cfg.VertexUpstreamURL),
		studioUpstreamURL: strings.TrimSpace(cfg.StudioUpstreamURL),
		vertexProject:     strings.TrimSpace(cfg.VertexProject),
		vertexLocation:    loc,
		studioAPIKey:      strings.TrimSpace(cfg.StudioAPIKey),
		allowedOrigins:    normalizeOriginAllowlist(cfg.AllowedOrigins),
		allowPrivate:      cfg.AllowPrivateNetworks,
		maxMessageBytes:   maxMsg,
		handshakeTimeout:  handshakeTimeout,
		writeTimeout:      writeTimeout,
		pingInterval:      pingInterval,
		sessionCallback:   cfg.SessionCallback,
		logger:            logger,
		tokenSource:       cfg.TokenSource,
	}, nil
}

// RegisterRoutes mounts the Live WebSocket proxy on /vertex_ai/live and /v1beta/live.
func (h *LiveWSHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/vertex_ai/live", h)
	mux.Handle("/v1beta/live", h)
}

func normalizeOriginAllowlist(origins []string) map[string]struct{} {
	if len(origins) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		norm := normalizeOriginValue(raw)
		if norm != "" {
			out[norm] = struct{}{}
		}
	}
	return out
}

func normalizeOriginValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(trimmed)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func (h *LiveWSHandler) isOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Non-browser SDK / CLI clients typically omit Origin.
		return true
	}
	if strings.EqualFold(origin, "null") {
		return false
	}
	norm := normalizeOriginValue(origin)
	if len(h.allowedOrigins) > 0 {
		_, ok := h.allowedOrigins[norm]
		return ok
	}
	// Fail-closed when Origin is present and AllowedOrigins is empty:
	// require exact same-origin host match.
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (h *LiveWSHandler) resolveMode(path string) (string, error) {
	switch {
	case strings.HasPrefix(path, "/vertex_ai/live"):
		return "vertex", nil
	case strings.HasPrefix(path, "/v1beta/live"):
		return "studio", nil
	default:
		return "", fmt.Errorf("unsupported live websocket path %q", path)
	}
}

func (h *LiveWSHandler) resolveUpstreamTarget(r *http.Request, mode string) (string, error) {
	var raw string
	switch mode {
	case "vertex":
		switch {
		case h.vertexUpstreamURL != "":
			raw = h.vertexUpstreamURL
		case h.upstreamURL != "":
			raw = h.upstreamURL
		default:
			loc := strings.TrimSpace(r.URL.Query().Get("location"))
			if loc == "" {
				loc = h.vertexLocation
			}
			if !isValidIdentifier(loc) {
				return "", fmt.Errorf("invalid vertex location")
			}
			host := fmt.Sprintf("%s-aiplatform.googleapis.com", loc)
			if strings.EqualFold(loc, "global") {
				host = "aiplatform.googleapis.com"
			}
			raw = fmt.Sprintf("wss://%s/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent", host)
		}
	case "studio":
		switch {
		case h.studioUpstreamURL != "":
			raw = h.studioUpstreamURL
		case h.upstreamURL != "":
			raw = h.upstreamURL
		default:
			raw = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
		}
	default:
		return "", fmt.Errorf("unsupported live mode %q", mode)
	}

	u, err := safenet.ValidateURL(raw, safenet.URLOptions{
		AllowedSchemes: []string{"ws", "wss"},
		AllowPrivate:   h.allowPrivate,
	})
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (h *LiveWSHandler) resolveVertexToken(ctx context.Context) (string, error) {
	h.tsMu.Lock()
	ts := h.tokenSource
	if ts == nil {
		defaultTS, err := google.DefaultTokenSource(ctx, vertexCloudPlatformAuth)
		if err != nil {
			h.tsMu.Unlock()
			return "", fmt.Errorf("initialize GCP ADC token source: %w", err)
		}
		ts = defaultTS
		h.tokenSource = ts
	}
	h.tsMu.Unlock()

	tok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("fetch GCP OAuth2 token: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return "", errors.New("GCP OAuth2 token is empty")
	}
	return tok.AccessToken, nil
}

// ServeHTTP validates Origin and SSRF policy, dials the upstream Gemini/Vertex
// Live WebSocket, upgrades the client connection, and relays frames bidirectionally.
func (h *LiveWSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed; WebSocket upgrade requires GET")
		return
	}

	if !h.isOriginAllowed(r) {
		writeJSONError(w, http.StatusForbidden, "permission_error", "origin_not_allowed", "Origin not allowed")
		return
	}

	mode, err := h.resolveMode(r.URL.Path)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", "route_not_found", err.Error())
		return
	}

	upstreamURL, err := h.resolveUpstreamTarget(r, mode)
	if err != nil {
		if errors.Is(err, safenet.ErrBlockedURL) || errors.Is(err, safenet.ErrBlockedIP) {
			writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_blocked", "Upstream WebSocket URL blocked by SSRF policy")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "server_error", "invalid_upstream_url", "Invalid upstream WebSocket endpoint")
		return
	}

	dialHeaders := http.Header{}
	switch mode {
	case "vertex":
		tok, tokErr := h.resolveVertexToken(r.Context())
		if tokErr != nil {
			h.logger.Warn("live ws vertex token error", zap.Error(tokErr))
			writeJSONError(w, http.StatusBadGateway, "server_error", "credentials_error", "Failed to obtain GCP credentials for Vertex Live WebSocket")
			return
		}
		dialHeaders.Set("Authorization", "Bearer "+tok)
	case "studio":
		if h.studioAPIKey == "" {
			writeJSONError(w, http.StatusServiceUnavailable, "server_error", "studio_not_configured", "Gemini Studio API key is not configured")
			return
		}
		dialHeaders.Set("x-goog-api-key", h.studioAPIKey)
	}

	netDialer := &net.Dialer{
		Timeout:   h.handshakeTimeout,
		KeepAlive: 30 * time.Second,
	}
	if !h.allowPrivate {
		netDialer.Control = safenet.DialControl(false)
	}

	wsDialer := websocket.Dialer{
		NetDialContext:   netDialer.DialContext,
		HandshakeTimeout: h.handshakeTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		Proxy: nil,
	}

	upstreamConn, upstreamResp, err := wsDialer.DialContext(r.Context(), upstreamURL, dialHeaders)
	if upstreamResp != nil && upstreamResp.Body != nil {
		_ = upstreamResp.Body.Close()
	}
	if err != nil {
		h.logger.Warn("live ws upstream dial failed", zap.String("mode", mode), zap.Error(err))
		if errors.Is(err, safenet.ErrBlockedURL) || errors.Is(err, safenet.ErrBlockedIP) {
			writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_blocked", "Upstream WebSocket endpoint blocked by SSRF policy")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_unavailable", "Failed to connect to Live WebSocket upstream")
		return
	}
	defer func() { _ = upstreamConn.Close() }()

	upgrader := websocket.Upgrader{
		HandshakeTimeout: h.handshakeTimeout,
		CheckOrigin:      h.isOriginAllowed,
	}
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = clientConn.Close() }()

	h.relaySession(r.Context(), mode, r.URL.Path, r.URL.Query().Get("model"), clientConn, upstreamConn)
}

type lockedWSConn struct {
	conn         *websocket.Conn
	mu           sync.Mutex
	writeTimeout time.Duration
}

func (c *lockedWSConn) writeMessage(msgType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	return c.conn.WriteMessage(msgType, data)
}

func (c *lockedWSConn) writeClose(code int, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !isWireCloseCode(code) {
		code = websocket.CloseNormalClosure
	}
	reason = truncateCloseReason(reason)
	payload := websocket.FormatCloseMessage(code, reason)
	return c.conn.WriteControl(websocket.CloseMessage, payload, time.Now().Add(liveCloseWriteTimeout))
}

func (c *lockedWSConn) writePing() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(liveCloseWriteTimeout))
}

func isWireCloseCode(code int) bool {
	if code < 1000 || code >= 5000 {
		return false
	}
	switch code {
	case websocket.CloseNoStatusReceived, websocket.CloseAbnormalClosure, websocket.CloseTLSHandshake:
		return false
	}
	if code >= 1016 && code <= 2999 {
		return false
	}
	return true
}

func truncateCloseReason(reason string) string {
	if len(reason) <= maxWSCloseReasonBytes {
		return reason
	}
	b := []byte(reason)
	cut := maxWSCloseReasonBytes
	for cut > 0 && !utf8.Valid(b[:cut]) {
		cut--
	}
	return string(b[:cut])
}

func (h *LiveWSHandler) relaySession(
	ctx context.Context,
	provider, path, initialModel string,
	clientRaw, upstreamRaw *websocket.Conn,
) {
	start := time.Now()
	clientRaw.SetReadLimit(h.maxMessageBytes)
	upstreamRaw.SetReadLimit(h.maxMessageBytes)

	client := &lockedWSConn{conn: clientRaw, writeTimeout: h.writeTimeout}
	upstream := &lockedWSConn{conn: upstreamRaw, writeTimeout: h.writeTimeout}

	var (
		clientMsgs      atomic.Int64
		upstreamMsgs    atomic.Int64
		bytesFromClient atomic.Int64
		bytesFromUp     atomic.Int64

		metaMu       sync.Mutex
		model        = strings.TrimSpace(initialModel)
		usage        vertexExtractedUsage
		closeCode    = websocket.CloseNormalClosure
		sessionErr   string
		closeCodeSet bool
	)

	recordClose := func(err error) (int, string) {
		code := websocket.CloseNormalClosure
		reason := ""
		var ce *websocket.CloseError
		if errors.As(err, &ce) {
			code = ce.Code
			reason = ce.Text
		} else if err != nil {
			code = websocket.CloseInternalServerErr
		}
		metaMu.Lock()
		if !closeCodeSet {
			closeCode = code
			closeCodeSet = true
			if err != nil && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				sessionErr = err.Error()
			}
		}
		metaMu.Unlock()
		return code, reason
	}

	relayCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Periodic ping keepalive
	var pingWG sync.WaitGroup
	pingWG.Add(1)
	go func() {
		defer pingWG.Done()
		ticker := time.NewTicker(h.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-relayCtx.Done():
				return
			case <-ticker.C:
				_ = client.writePing()
				_ = upstream.writePing()
			}
		}
	}()

	// Context cancellation monitor
	var ctxWG sync.WaitGroup
	ctxWG.Add(1)
	go func() {
		defer ctxWG.Done()
		<-relayCtx.Done()
		_ = clientRaw.SetReadDeadline(time.Now().Add(liveCloseGracePeriod))
		_ = upstreamRaw.SetReadDeadline(time.Now().Add(liveCloseGracePeriod))
	}()

	var relayWG sync.WaitGroup
	relayWG.Add(2)

	// Client -> Upstream
	go func() {
		defer relayWG.Done()
		for {
			msgType, data, err := clientRaw.ReadMessage()
			if err != nil {
				code, reason := recordClose(err)
				_ = upstream.writeClose(code, reason)
				cancel()
				return
			}
			clientMsgs.Add(1)
			bytesFromClient.Add(int64(len(data)))
			if msgType == websocket.TextMessage {
				if extractedModel := extractLiveSetupModel(data); extractedModel != "" {
					metaMu.Lock()
					if model == "" {
						model = extractedModel
					}
					metaMu.Unlock()
				}
			}
			if err := upstream.writeMessage(msgType, data); err != nil {
				code, reason := recordClose(err)
				_ = client.writeClose(code, reason)
				cancel()
				return
			}
		}
	}()

	// Upstream -> Client
	go func() {
		defer relayWG.Done()
		for {
			msgType, data, err := upstreamRaw.ReadMessage()
			if err != nil {
				code, reason := recordClose(err)
				_ = client.writeClose(code, reason)
				cancel()
				return
			}
			upstreamMsgs.Add(1)
			bytesFromUp.Add(int64(len(data)))
			if msgType == websocket.TextMessage {
				if u := extractVertexJSONUsage(data); u.inputTokens > 0 || u.outputTokens > 0 || u.cachedTokens > 0 {
					metaMu.Lock()
					usage.merge(u)
					metaMu.Unlock()
				}
			}
			if err := client.writeMessage(msgType, data); err != nil {
				code, reason := recordClose(err)
				_ = upstream.writeClose(code, reason)
				cancel()
				return
			}
		}
	}()

	relayWG.Wait()
	cancel()
	pingWG.Wait()
	ctxWG.Wait()

	metaMu.Lock()
	evModel := model
	evUsage := usage
	evClose := closeCode
	evErr := sessionErr
	metaMu.Unlock()

	var costUSD float64
	if evModel != "" && (evUsage.inputTokens > 0 || evUsage.outputTokens > 0 || evUsage.cachedTokens > 0) {
		costUSD = cost.RoundUSD(cost.CalculateDetailedCost(provider, evModel, evUsage.inputTokens, evUsage.cachedTokens, evUsage.outputTokens, evUsage.reasoningTokens))
	}

	if h.sessionCallback != nil {
		h.sessionCallback(ctx, LiveSessionEvent{
			Provider:          provider,
			Path:              path,
			Model:             evModel,
			ClientMessages:    clientMsgs.Load(),
			UpstreamMessages:  upstreamMsgs.Load(),
			BytesFromClient:   bytesFromClient.Load(),
			BytesFromUpstream: bytesFromUp.Load(),
			InputTokens:       evUsage.inputTokens,
			OutputTokens:      evUsage.outputTokens,
			CachedInputTokens: evUsage.cachedTokens,
			CostUSD:           costUSD,
			Duration:          time.Since(start),
			CloseCode:         evClose,
			Error:             evErr,
		})
	}
}

func extractLiveSetupModel(data []byte) string {
	var msg struct {
		Setup *struct {
			Model string `json:"model"`
		} `json:"setup"`
	}
	if err := json.Unmarshal(data, &msg); err != nil || msg.Setup == nil {
		return ""
	}
	return strings.TrimSpace(msg.Setup.Model)
}
