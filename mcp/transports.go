package mcp

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// TransportHTTP selects the Streamable-HTTP upstream MCP transport (default).
	TransportHTTP = "http"

	// TransportStdio selects the local subprocess newline-delimited JSON-RPC stdio transport.
	TransportStdio = "stdio"

	defaultLegacyMessagesPath = "/v1/mcp/messages"
	legacySSEQueueCapacity    = 64
	legacySSESendTimeout      = 5 * time.Second
	stdioCloseGraceTimeout    = 500 * time.Millisecond
)

type legacySSESession struct {
	id              string
	ownerKey        string
	protocolVersion string
	messages        chan []byte
	closed          chan struct{}
	closeOnce       sync.Once
	lastUsed        time.Time
	elem            *list.Element
}

func (s *legacySSESession) close() {
	if s != nil {
		s.closeOnce.Do(func() {
			close(s.closed)
		})
	}
}

// SetLegacyMessagesPath overrides the message endpoint path advertised by HandleLegacySSE's
// initial "event: endpoint" frame (defaults to "/v1/mcp/messages").
func (g *Gateway) SetLegacyMessagesPath(path string) {
	if g == nil {
		return
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = defaultLegacyMessagesPath
	}
	g.legacyMu.Lock()
	g.legacyMessagesPath = trimmed
	g.legacyMu.Unlock()
}

func (g *Gateway) getLegacyMessagesPath() string {
	g.legacyMu.Lock()
	p := g.legacyMessagesPath
	g.legacyMu.Unlock()
	if p == "" {
		return defaultLegacyMessagesPath
	}
	return p
}

func (g *Gateway) createLegacySSESession(ownerKey string) (*legacySSESession, error) {
	sid, err := newInboundSessionID()
	if err != nil {
		return nil, err
	}
	now := g.now()
	ttl := g.sessionTTL()
	maxSess := g.maxSessions()

	g.legacyMu.Lock()
	defer g.legacyMu.Unlock()

	if g.legacySessions == nil {
		g.legacySessions = make(map[string]*legacySSESession)
	}
	if g.legacySessionOrder == nil {
		g.legacySessionOrder = list.New()
	}

	g.pruneExpiredLegacySessionsLocked(now, ttl)

	for len(g.legacySessions) >= maxSess {
		back := g.legacySessionOrder.Back()
		if back == nil {
			break
		}
		evicted, _ := back.Value.(*legacySSESession)
		g.legacySessionOrder.Remove(back)
		if evicted != nil {
			delete(g.legacySessions, evicted.id)
			evicted.close()
		}
	}

	sess := &legacySSESession{
		id:              sid,
		ownerKey:        ownerKey,
		protocolVersion: ProtocolVersion,
		messages:        make(chan []byte, legacySSEQueueCapacity),
		closed:          make(chan struct{}),
		lastUsed:        now,
	}
	sess.elem = g.legacySessionOrder.PushFront(sess)
	g.legacySessions[sid] = sess
	return sess, nil
}

func (g *Gateway) pruneExpiredLegacySessionsLocked(now time.Time, ttl time.Duration) {
	for {
		back := g.legacySessionOrder.Back()
		if back == nil {
			return
		}
		oldest, _ := back.Value.(*legacySSESession)
		if oldest == nil {
			g.legacySessionOrder.Remove(back)
			continue
		}
		if now.Sub(oldest.lastUsed) <= ttl {
			return
		}
		g.legacySessionOrder.Remove(back)
		delete(g.legacySessions, oldest.id)
		oldest.close()
	}
}

func (g *Gateway) lookupLegacySSESession(sessionID, ownerKey string) (*legacySSESession, bool) {
	now := g.now()
	ttl := g.sessionTTL()

	g.legacyMu.Lock()
	defer g.legacyMu.Unlock()

	sess, ok := g.legacySessions[sessionID]
	if !ok {
		return nil, false
	}
	if now.Sub(sess.lastUsed) > ttl {
		if sess.elem != nil {
			g.legacySessionOrder.Remove(sess.elem)
		}
		delete(g.legacySessions, sessionID)
		sess.close()
		return nil, false
	}
	if sess.ownerKey != ownerKey {
		return nil, false
	}
	sess.lastUsed = now
	if sess.elem != nil {
		g.legacySessionOrder.MoveToFront(sess.elem)
	}
	return sess, true
}

func (g *Gateway) removeLegacySSESession(sessionID string) {
	g.legacyMu.Lock()
	defer g.legacyMu.Unlock()
	if sess, ok := g.legacySessions[sessionID]; ok {
		if sess.elem != nil {
			g.legacySessionOrder.Remove(sess.elem)
		}
		delete(g.legacySessions, sessionID)
		sess.close()
	}
}

func (g *Gateway) closeAllLegacySessions() {
	g.legacyMu.Lock()
	for _, sess := range g.legacySessions {
		sess.close()
	}
	clear(g.legacySessions)
	if g.legacySessionOrder != nil {
		g.legacySessionOrder.Init()
	}
	g.legacyMu.Unlock()
}

// HandleLegacySSE serves the legacy MCP HTTP+SSE transport stream (GET /v1/mcp/sse).
// It immediately emits an "endpoint" SSE event pointing to "/v1/mcp/messages?sessionId=<id>"
// and streams JSON-RPC 2.0 responses pushed by HandleLegacyMessages.
func (g *Gateway) HandleLegacySSE(w http.ResponseWriter, r *http.Request) {
	if g == nil || g.isClosed() {
		writeJSONRPCError(w, http.StatusServiceUnavailable, nil, ErrCodeInternalError, "mcp gateway unavailable")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONRPCError(w, http.StatusMethodNotAllowed, nil, ErrCodeInvalidRequest, "method must be GET")
		return
	}
	if !g.validateOrigin(r) {
		writeJSONRPCError(w, http.StatusForbidden, nil, ErrCodeInvalidRequest, "origin not allowed")
		return
	}

	sess, err := g.createLegacySSESession(callerSessionKey(r.Context()))
	if err != nil {
		writeJSONRPCError(w, http.StatusInternalServerError, nil, ErrCodeInternalError, "failed to create SSE session")
		return
	}
	defer g.removeLegacySSESession(sess.id)

	endpointURL := g.getLegacyMessagesPath() + "?sessionId=" + url.QueryEscape(sess.id)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	flusher, hasFlusher := w.(http.Flusher)
	if _, err := fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpointURL); err != nil {
		return
	}
	if hasFlusher {
		flusher.Flush()
	}

	interval := g.sseKeepaliveInterval
	if interval <= 0 {
		interval = defaultSSEKeepalive
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-g.closeCh:
			return
		case <-sess.closed:
			return
		case payload := <-sess.messages:
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload); err != nil {
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		}
	}
}

// HandleLegacyMessages serves POST /v1/mcp/messages?sessionId=<id> for the legacy MCP HTTP+SSE
// transport. Requests are dispatched through the Gateway's standard JSON-RPC 2.0 pipeline and
// their responses are pushed onto the matching SSE session stream, returning 202 Accepted.
func (g *Gateway) HandleLegacyMessages(w http.ResponseWriter, r *http.Request) {
	if g == nil || g.isClosed() {
		writeJSONRPCError(w, http.StatusServiceUnavailable, nil, ErrCodeInternalError, "mcp gateway unavailable")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONRPCError(w, http.StatusMethodNotAllowed, nil, ErrCodeInvalidRequest, "method must be POST")
		return
	}
	if !g.validateOrigin(r) {
		writeJSONRPCError(w, http.StatusForbidden, nil, ErrCodeInvalidRequest, "origin not allowed")
		return
	}
	if !validatePostContentType(r) {
		writeJSONRPCError(w, http.StatusUnsupportedMediaType, nil, ErrCodeInvalidRequest, "Content-Type must be application/json")
		return
	}

	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "sessionId query parameter is required")
		return
	}

	sess, ok := g.lookupLegacySSESession(sessionID, callerSessionKey(r.Context()))
	if !ok {
		writeJSONRPCError(w, http.StatusNotFound, nil, ErrCodeInvalidRequest, "unknown or expired SSE session")
		return
	}

	rawBody, err := readBoundedBody(r.Body, MaxRequestBodyBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, ErrCodeInvalidRequest, "request body exceeds maximum allowed size")
			return
		}
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "failed to read request body")
		return
	}

	var msg inboundJSONRPCMessage
	if err := json.Unmarshal(rawBody, &msg); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "malformed JSON-RPC payload")
		return
	}
	if msg.JSONRPC != JSONRPCVersion {
		writeJSONRPCError(w, http.StatusBadRequest, msg.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	method := strings.TrimSpace(msg.Method)
	hasMethod := method != ""
	hasResultOrError := len(bytes.TrimSpace(msg.Result)) > 0 || msg.Error != nil
	trimmedID := bytes.TrimSpace(msg.ID)
	hasID := len(trimmedID) > 0 && !bytes.Equal(trimmedID, []byte("null"))

	if (hasMethod && hasResultOrError) || (!hasMethod && !hasResultOrError) {
		writeJSONRPCError(w, http.StatusBadRequest, msg.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 message")
		return
	}

	// Notifications and client responses are acknowledged with 202 Accepted without emitting SSE output.
	if !hasMethod || !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	req := JSONRPCRequest{
		JSONRPC: msg.JSONRPC,
		ID:      msg.ID,
		Method:  method,
		Params:  msg.Params,
	}

	ctx := enrichRequestContext(r)
	rpcResp := g.dispatchJSONRPC(ctx, req)

	encoded, err := json.Marshal(rpcResp)
	if err != nil {
		writeJSONRPCError(w, http.StatusInternalServerError, req.ID, ErrCodeInternalError, "failed to serialize JSON-RPC response")
		return
	}

	sendTimer := time.NewTimer(legacySSESendTimeout)
	defer sendTimer.Stop()

	select {
	case sess.messages <- encoded:
		w.WriteHeader(http.StatusAccepted)
	case <-sess.closed:
		writeJSONRPCError(w, http.StatusGone, req.ID, ErrCodeInternalError, "SSE session closed")
	case <-g.closeCh:
		writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "mcp gateway closed")
	case <-r.Context().Done():
		writeJSONRPCError(w, http.StatusRequestTimeout, req.ID, ErrCodeInternalError, "request canceled")
	case <-sendTimer.C:
		writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "SSE session queue full")
	}
}

// dispatchJSONRPC executes a parsed MCP JSON-RPC 2.0 request through the Gateway pipeline
// (initialize, ping, tools/*, resources/*, prompts/*) and returns the JSON-RPC response frame.
func (g *Gateway) dispatchJSONRPC(ctx context.Context, req JSONRPCRequest) JSONRPCResponse {
	id := normalizeJSONRPCID(req.ID)
	errResp := func(code int, msg string) JSONRPCResponse {
		return JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      id,
			Error:   &JSONRPCError{Code: code, Message: msg},
		}
	}
	okResp := func(result any) JSONRPCResponse {
		return JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      id,
			Result:  result,
		}
	}

	switch req.Method {
	case "initialize":
		var params InitializeParams
		trimmedParams := bytes.TrimSpace(req.Params)
		if len(trimmedParams) > 0 && !bytes.Equal(trimmedParams, []byte("null")) {
			if err := json.Unmarshal(trimmedParams, &params); err != nil {
				return errResp(ErrCodeInvalidParams, "invalid initialize params")
			}
		}
		negotiatedVersion := ProtocolVersion
		if requested := strings.TrimSpace(params.ProtocolVersion); IsSupportedProtocolVersion(requested) {
			negotiatedVersion = requested
		}
		return okResp(InitializeResult{
			ProtocolVersion: negotiatedVersion,
			ServerInfo: ServerInfo{
				Name:    GatewayServerName,
				Version: GatewayServerVersion,
			},
			Capabilities: ServerCapabilities{
				Tools:     &ToolsCapability{},
				Resources: &ResourcesCapability{},
				Prompts:   &PromptsCapability{},
			},
		})
	case "notifications/initialized", "ping":
		return okResp(map[string]any{})
	case "tools/list":
		tools, err := g.ListTools(ctx)
		if err != nil {
			return errResp(ErrCodeInternalError, "failed to list MCP tools")
		}
		return okResp(ToolsListResult{Tools: tools})
	case "tools/call":
		if len(bytes.TrimSpace(req.Params)) == 0 {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "missing tools/call params")
		}
		var params ToolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "invalid tools/call params")
		}
		result, err := g.CallTool(ctx, params.Name, params.Arguments)
		if err != nil {
			switch {
			case errors.Is(err, ErrGuardrailBlocked):
				return errResp(ErrCodeForbidden, sanitizeErrorMessage(err.Error()))
			case errors.Is(err, ErrToolForbidden):
				return errResp(ErrCodeForbidden, "tool access denied")
			case errors.Is(err, ErrToolNotFound):
				return errResp(ErrCodeInvalidParams, "invalid or unknown tool")
			case errors.Is(err, ErrGatewayClosed):
				return errResp(ErrCodeInternalError, "mcp gateway unavailable")
			default:
				var rpcErr *JSONRPCError
				if errors.As(err, &rpcErr) {
					return errResp(rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				}
				return errResp(ErrCodeServerError, "upstream tool execution failed")
			}
		}
		return okResp(result)
	case "resources/list":
		resources, err := g.ListResources(ctx)
		if err != nil {
			return errResp(ErrCodeInternalError, "failed to list MCP resources")
		}
		return okResp(ResourcesListResult{Resources: resources})
	case "resources/templates/list":
		templates, err := g.ListResourceTemplates(ctx)
		if err != nil {
			return errResp(ErrCodeInternalError, "failed to list MCP resource templates")
		}
		return okResp(ResourceTemplatesListResult{ResourceTemplates: templates})
	case "resources/read":
		if len(bytes.TrimSpace(req.Params)) == 0 {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "missing resources/read params")
		}
		var params ResourceReadParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "invalid resources/read params")
		}
		if strings.TrimSpace(params.URI) == "" {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "resource uri is required")
		}
		result, err := g.ReadResource(ctx, params.URI)
		if err != nil {
			switch {
			case errors.Is(err, ErrToolForbidden):
				return errResp(ErrCodeForbidden, "resource access denied")
			case errors.Is(err, ErrResourceNotFound):
				return errResp(ErrCodeResourceNotFound, "resource not found")
			case errors.Is(err, ErrGatewayClosed):
				return errResp(ErrCodeInternalError, "mcp gateway unavailable")
			default:
				var rpcErr *JSONRPCError
				if errors.As(err, &rpcErr) {
					return errResp(rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				}
				return errResp(ErrCodeServerError, "upstream resource read failed")
			}
		}
		return okResp(result)
	case "prompts/list":
		prompts, err := g.ListPrompts(ctx)
		if err != nil {
			return errResp(ErrCodeInternalError, "failed to list MCP prompts")
		}
		return okResp(PromptsListResult{Prompts: prompts})
	case "prompts/get":
		if len(bytes.TrimSpace(req.Params)) == 0 {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "missing prompts/get params")
		}
		var params PromptGetParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			g.totalCalls.Add(1)
			g.errorCalls.Add(1)
			return errResp(ErrCodeInvalidParams, "invalid prompts/get params")
		}
		result, err := g.GetPrompt(ctx, params.Name, params.Arguments)
		if err != nil {
			switch {
			case errors.Is(err, ErrToolForbidden):
				return errResp(ErrCodeForbidden, "prompt access denied")
			case errors.Is(err, ErrPromptNotFound):
				return errResp(ErrCodeInvalidParams, "invalid or unknown prompt")
			case errors.Is(err, ErrGatewayClosed):
				return errResp(ErrCodeInternalError, "mcp gateway unavailable")
			default:
				var rpcErr *JSONRPCError
				if errors.As(err, &rpcErr) {
					return errResp(rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				}
				return errResp(ErrCodeServerError, "upstream prompt retrieval failed")
			}
		}
		return okResp(result)
	default:
		return errResp(ErrCodeMethodNotFound, "method not found")
	}
}

// StdioClient communicates with a local subprocess MCP server using newline-delimited
// JSON-RPC 2.0 over stdin/stdout with concurrent request-ID correlation, per-request
// timeouts, and guaranteed process cleanup on Close().
type StdioClient struct {
	name    string
	timeout time.Duration
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reqSeq  atomic.Uint64

	writeMu sync.Mutex

	initMu      sync.Mutex
	initialized bool

	pendingMu sync.Mutex
	closed    bool
	pending   map[string]chan *rpcWireResponse
	readErr   error
	doneCh    chan struct{}

	closeOnce sync.Once
	wg        sync.WaitGroup
}

// Compile-time assertions that both HTTP Client and StdioClient satisfy UpstreamClient.
var (
	_ UpstreamClient = (*Client)(nil)
	_ UpstreamClient = (*StdioClient)(nil)
)

// NewStdioClient validates cfg, spawns the configured MCP subprocess, and starts
// background stdout/stderr readers for concurrent JSON-RPC 2.0 correlation.
func NewStdioClient(cfg ServerConfig) (*StdioClient, error) {
	if err := ValidateServerName(cfg.Name); err != nil {
		return nil, err
	}
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		return nil, fmt.Errorf("%w: stdio transport requires command", ErrInvalidServerConfig)
	}
	if strings.ContainsAny(command, "\r\n\x00") {
		return nil, fmt.Errorf("%w: stdio command contains invalid control characters", ErrInvalidServerConfig)
	}
	for _, arg := range cfg.Args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, fmt.Errorf("%w: stdio arg contains NUL byte", ErrInvalidServerConfig)
		}
	}
	for _, envVar := range cfg.Env {
		if strings.ContainsRune(envVar, '\x00') || !strings.Contains(envVar, "=") {
			return nil, fmt.Errorf("%w: stdio env entries must be KEY=VALUE without NUL bytes", ErrInvalidServerConfig)
		}
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultServerTimeout
	}

	// #nosec G204 -- executes administrator-configured local MCP stdio server binary
	cmd := exec.Command(command, cfg.Args...)
	if len(cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), cfg.Env...)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to attach stdin pipe for stdio MCP server %q: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("failed to attach stdout pipe for stdio MCP server %q: %w", cfg.Name, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("failed to attach stderr pipe for stdio MCP server %q: %w", cfg.Name, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("failed to start stdio MCP server %q: %w", cfg.Name, err)
	}

	c := &StdioClient{
		name:    cfg.Name,
		timeout: timeout,
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[string]chan *rpcWireResponse),
		doneCh:  make(chan struct{}),
	}

	c.wg.Add(2)
	go c.drainStderr(stderr)
	go c.readLoop(stdout)

	return c, nil
}

func (c *StdioClient) drainStderr(r io.Reader) {
	defer c.wg.Done()
	_, _ = io.Copy(io.Discard, r)
}

func (c *StdioClient) readLoop(r io.Reader) {
	defer c.wg.Done()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, initialSSEScanBytes), maxSSEScanBytes)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var wire rpcWireResponse
		if err := json.Unmarshal(line, &wire); err != nil {
			continue
		}
		// Ignore server-initiated notifications or requests.
		if wire.Method != "" {
			continue
		}
		idKey := canonicalJSONRPCID(wire.ID)
		if idKey == "" {
			continue
		}

		c.pendingMu.Lock()
		ch, ok := c.pending[idKey]
		if ok {
			delete(c.pending, idKey)
		}
		c.pendingMu.Unlock()

		if ok {
			wireCopy := wire
			ch <- &wireCopy
		}
	}

	err := scanner.Err()
	if err == nil {
		err = io.EOF
	}
	c.pendingMu.Lock()
	c.readErr = err
	close(c.doneCh)
	c.pendingMu.Unlock()
}

// Name returns the configured server name.
func (c *StdioClient) Name() string {
	if c == nil {
		return ""
	}
	return c.name
}

func fetchStdioPaginated[T any, R any](
	c *StdioClient,
	ctx context.Context,
	method string,
	extract func(*R) ([]T, string),
) ([]T, error) {
	all := make([]T, 0)
	seenCursors := make(map[string]struct{})
	var cursor string

	for page := 0; page < maxPaginationPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var result R
		if err := c.call(ctx, method, params, &result); err != nil {
			return nil, err
		}
		items, nextCursor := extract(&result)
		all = append(all, items...)
		next := strings.TrimSpace(nextCursor)
		if next == "" {
			break
		}
		if _, seen := seenCursors[next]; seen {
			break
		}
		seenCursors[next] = struct{}{}
		cursor = next
	}
	return all, nil
}

// ListTools fetches the tool catalog from the stdio MCP subprocess via tools/list.
func (c *StdioClient) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	return fetchStdioPaginated(c, ctx, "tools/list", func(r *ToolsListResult) ([]ToolDefinition, string) {
		return r.Tools, r.NextCursor
	})
}

// CallTool invokes toolName on the stdio MCP subprocess via tools/call.
func (c *StdioClient) CallTool(ctx context.Context, toolName string, args json.RawMessage) (*ToolCallResult, error) {
	if strings.TrimSpace(toolName) == "" {
		return nil, fmt.Errorf("%w: tool name is required", ErrToolNotFound)
	}
	normalizedArgs := args
	if len(bytes.TrimSpace(normalizedArgs)) == 0 {
		normalizedArgs = json.RawMessage("{}")
	} else if !json.Valid(normalizedArgs) {
		return nil, fmt.Errorf("invalid tool arguments JSON")
	}

	var result ToolCallResult
	if err := c.call(ctx, "tools/call", ToolCallParams{Name: toolName, Arguments: normalizedArgs}, &result); err != nil {
		return nil, err
	}
	if result.Content == nil {
		result.Content = []ContentItem{}
	}
	return &result, nil
}

// ListResources fetches readable resources from the stdio MCP subprocess via resources/list.
func (c *StdioClient) ListResources(ctx context.Context) ([]ResourceDefinition, error) {
	return fetchStdioPaginated(c, ctx, "resources/list", func(r *ResourcesListResult) ([]ResourceDefinition, string) {
		return r.Resources, r.NextCursor
	})
}

// ReadResource reads a resource URI from the stdio MCP subprocess via resources/read.
func (c *StdioClient) ReadResource(ctx context.Context, uri string) (*ResourceReadResult, error) {
	trimmedURI := strings.TrimSpace(uri)
	if trimmedURI == "" {
		return nil, fmt.Errorf("%w: resource URI is required", ErrResourceNotFound)
	}
	var result ResourceReadResult
	if err := c.call(ctx, "resources/read", ResourceReadParams{URI: trimmedURI}, &result); err != nil {
		return nil, err
	}
	if result.Contents == nil {
		result.Contents = []ResourceContent{}
	}
	return &result, nil
}

// ListResourceTemplates fetches URI templates from the stdio MCP subprocess.
func (c *StdioClient) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	return fetchStdioPaginated(c, ctx, "resources/templates/list", func(r *ResourceTemplatesListResult) ([]ResourceTemplate, string) {
		return r.ResourceTemplates, r.NextCursor
	})
}

// ListPrompts fetches prompt templates from the stdio MCP subprocess via prompts/list.
func (c *StdioClient) ListPrompts(ctx context.Context) ([]PromptDefinition, error) {
	return fetchStdioPaginated(c, ctx, "prompts/list", func(r *PromptsListResult) ([]PromptDefinition, string) {
		return r.Prompts, r.NextCursor
	})
}

// GetPrompt fetches a rendered prompt from the stdio MCP subprocess via prompts/get.
func (c *StdioClient) GetPrompt(ctx context.Context, name string, args map[string]string) (*PromptGetResult, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return nil, fmt.Errorf("%w: prompt name is required", ErrPromptNotFound)
	}
	var result PromptGetResult
	if err := c.call(ctx, "prompts/get", PromptGetParams{Name: trimmedName, Arguments: args}, &result); err != nil {
		return nil, err
	}
	if result.Messages == nil {
		result.Messages = []PromptMessage{}
	}
	return &result, nil
}

// Close terminates the stdio subprocess cleanly, closes stdin, waits for background
// reader goroutines, and releases OS process resources. Safe to call multiple times.
func (c *StdioClient) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.pendingMu.Lock()
		c.closed = true
		c.pendingMu.Unlock()

		c.writeMu.Lock()
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		c.writeMu.Unlock()

		waitDone := make(chan struct{})
		go func() {
			_ = c.cmd.Wait()
			close(waitDone)
		}()

		timer := time.NewTimer(stdioCloseGraceTimeout)
		defer timer.Stop()

		select {
		case <-waitDone:
		case <-timer.C:
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
			<-waitDone
		}

		c.wg.Wait()
	})
	return nil
}

func (c *StdioClient) ensureInitialized(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.initialized {
		return nil
	}

	params := InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: ServerInfo{
			Name:    GatewayServerName,
			Version: GatewayServerVersion,
		},
	}

	wire, err := c.roundTrip(ctx, "initialize", params)
	if err != nil {
		return err
	}
	if wire.Error != nil {
		if wire.Error.Code == ErrCodeMethodNotFound {
			c.initialized = true
			return nil
		}
		return wire.Error
	}

	if err := c.sendNotification("notifications/initialized", nil); err != nil {
		return err
	}
	c.initialized = true
	return nil
}

func (c *StdioClient) call(ctx context.Context, method string, params any, out any) error {
	if c == nil {
		return fmt.Errorf("mcp stdio client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	if err := c.ensureInitialized(callCtx); err != nil {
		return err
	}

	wire, err := c.roundTrip(callCtx, method, params)
	if err != nil {
		return err
	}
	if wire.Error != nil {
		return wire.Error
	}

	if out != nil && len(bytes.TrimSpace(wire.Result)) > 0 && string(bytes.TrimSpace(wire.Result)) != "null" {
		if err := json.Unmarshal(wire.Result, out); err != nil {
			return fmt.Errorf("mcp stdio upstream %q returned malformed result payload: %w", c.name, err)
		}
	}
	return nil
}

func (c *StdioClient) roundTrip(ctx context.Context, method string, params any) (*rpcWireResponse, error) {
	var paramsRaw json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("failed to encode stdio MCP params: %w", err)
		}
		paramsRaw = encoded
	}

	idStr := strconv.FormatUint(c.reqSeq.Add(1), 10)
	idRaw := json.RawMessage(idStr)

	payload, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode stdio JSON-RPC request: %w", err)
	}
	payload = append(payload, '\n')

	respCh := make(chan *rpcWireResponse, 1)

	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return nil, ErrGatewayClosed
	}
	select {
	case <-c.doneCh:
		readErr := c.readErr
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("mcp stdio upstream %q exited: %w", c.name, readErr)
	default:
	}
	c.pending[idStr] = respCh
	c.pendingMu.Unlock()

	cleanupPending := func() {
		c.pendingMu.Lock()
		delete(c.pending, idStr)
		c.pendingMu.Unlock()
	}

	c.writeMu.Lock()
	_, writeErr := c.stdin.Write(payload)
	c.writeMu.Unlock()
	if writeErr != nil {
		cleanupPending()
		return nil, fmt.Errorf("failed to write stdio MCP request for %q: %w", c.name, writeErr)
	}

	select {
	case wire := <-respCh:
		return wire, nil
	case <-ctx.Done():
		cleanupPending()
		return nil, fmt.Errorf("mcp stdio request %q timed out or canceled: %w", method, ctx.Err())
	case <-c.doneCh:
		cleanupPending()
		// Drain in case a response arrived right before EOF.
		select {
		case wire := <-respCh:
			return wire, nil
		default:
		}
		c.pendingMu.Lock()
		readErr := c.readErr
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("mcp stdio upstream %q closed stdout: %w", c.name, readErr)
	}
}

func (c *StdioClient) sendNotification(method string, params any) error {
	var paramsRaw json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return err
		}
		paramsRaw = encoded
	}
	payload, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  paramsRaw,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin == nil {
		return ErrGatewayClosed
	}
	_, err = c.stdin.Write(payload)
	return err
}

func canonicalJSONRPCID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}

func newUpstreamClient(cfg ServerConfig) (UpstreamClient, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case "", TransportHTTP, "streamable-http":
		return NewClient(cfg)
	case TransportStdio:
		return NewStdioClient(cfg)
	default:
		return nil, fmt.Errorf("%w: unsupported transport %q", ErrInvalidServerConfig, cfg.Transport)
	}
}
