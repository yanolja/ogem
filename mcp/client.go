package mcp

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yanolja/ogem/auth"
)

const (
	maxDrainBytes       int64 = 16 << 10
	initialSSEScanBytes       = 64 << 10
	maxSSEScanBytes           = 4 << 20

	defaultMaxCachedSessions = 1024

	headerMCPProtocolVersion = "MCP-Protocol-Version"
	headerMCPSessionID       = "Mcp-Session-Id"
	acceptStreamableHTTP     = "application/json, text/event-stream"
)

type mcpSessionEntry struct {
	ownerKey  string
	sessionID string
	elem      *list.Element
}

type sessionInitFlight struct {
	done      chan struct{}
	sessionID string
	err       error
}

// Client communicates with a single upstream Streamable-HTTP MCP server
// implementing the MCP 2025-06-18 session lifecycle, per-caller isolated
// session caching, SSE response ID matching, and strict same-origin redirects.
// Custom headers and raw tool arguments are never logged.
type Client struct {
	name             string
	endpoint         string
	headers          map[string]string
	timeout          time.Duration
	allowPrivate     bool
	maxResponseBytes int64
	transport        *http.Transport
	httpClient       *http.Client
	reqSeq           atomic.Uint64

	sessionMu    sync.Mutex
	closed       bool
	maxSessions  int
	sessions     map[string]*mcpSessionEntry
	sessionOrder *list.List
	initInflight map[string]*sessionInitFlight
}

type rpcWireResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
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

// NewClient validates cfg and builds an SSRF-hardened Streamable-HTTP MCP client.
func NewClient(cfg ServerConfig) (*Client, error) {
	if err := ValidateServerName(cfg.Name); err != nil {
		return nil, err
	}
	parsedURL, err := ValidateServerURL(cfg.URL, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, err
	}

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: header contains invalid control characters", ErrInvalidServerConfig)
		}
		headers[key] = v
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultServerTimeout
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
			if _, err := ValidateServerURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			if len(via) == 0 || !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: cross-origin redirect is not permitted", ErrBlockedURL)
			}
			return nil
		},
	}

	return &Client{
		name:             cfg.Name,
		endpoint:         parsedURL.String(),
		headers:          headers,
		timeout:          timeout,
		allowPrivate:     allowPrivate,
		maxResponseBytes: MaxUpstreamResponseBytes,
		transport:        transport,
		httpClient:       httpClient,
		maxSessions:      defaultMaxCachedSessions,
		sessions:         make(map[string]*mcpSessionEntry),
		sessionOrder:     list.New(),
		initInflight:     make(map[string]*sessionInitFlight),
	}, nil
}

// Name returns the configured server name.
func (c *Client) Name() string {
	if c == nil {
		return ""
	}
	return c.name
}

// ListTools fetches the tool catalog from the upstream MCP server via tools/list.
func (c *Client) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	var result ToolsListResult
	if err := c.call(ctx, "tools/list", map[string]any{}, &result); err != nil {
		return nil, err
	}
	if result.Tools == nil {
		return []ToolDefinition{}, nil
	}
	return result.Tools, nil
}

// CallTool invokes toolName with JSON arguments on the upstream MCP server via tools/call.
func (c *Client) CallTool(ctx context.Context, toolName string, args json.RawMessage) (*ToolCallResult, error) {
	if strings.TrimSpace(toolName) == "" {
		return nil, fmt.Errorf("%w: tool name is required", ErrToolNotFound)
	}
	normalizedArgs := args
	if len(bytes.TrimSpace(normalizedArgs)) == 0 {
		normalizedArgs = json.RawMessage("{}")
	} else if !json.Valid(normalizedArgs) {
		return nil, fmt.Errorf("invalid tool arguments JSON")
	}

	params := ToolCallParams{
		Name:      toolName,
		Arguments: normalizedArgs,
	}

	var result ToolCallResult
	if err := c.call(ctx, "tools/call", params, &result); err != nil {
		return nil, err
	}
	if result.Content == nil {
		result.Content = []ContentItem{}
	}
	return &result, nil
}

// ListResources fetches readable resources from the upstream MCP server via resources/list.
func (c *Client) ListResources(ctx context.Context) ([]ResourceDefinition, error) {
	var result ResourcesListResult
	if err := c.call(ctx, "resources/list", map[string]any{}, &result); err != nil {
		return nil, err
	}
	if result.Resources == nil {
		return []ResourceDefinition{}, nil
	}
	return result.Resources, nil
}

// ListPrompts fetches prompt templates from the upstream MCP server via prompts/list.
func (c *Client) ListPrompts(ctx context.Context) ([]PromptDefinition, error) {
	var result PromptsListResult
	if err := c.call(ctx, "prompts/list", map[string]any{}, &result); err != nil {
		return nil, err
	}
	if result.Prompts == nil {
		return []PromptDefinition{}, nil
	}
	return result.Prompts, nil
}

// Close clears all cached per-caller MCP session state and releases idle HTTP
// connections held by the upstream client.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.sessionMu.Lock()
	c.closed = true
	clear(c.sessions)
	if c.sessionOrder != nil {
		c.sessionOrder.Init()
	}
	c.sessionMu.Unlock()

	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	return nil
}

func callerSessionKey(ctx context.Context) string {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return "master"
	case auth.RoleVirtualKey:
		if keyID := strings.TrimSpace(id.KeyID()); keyID != "" {
			return "vk:" + keyID
		}
		return "vk:unknown"
	default:
		return "anonymous"
	}
}

func (c *Client) ensureSession(ctx context.Context, ownerKey string) (string, error) {
	c.sessionMu.Lock()
	if c.closed {
		c.sessionMu.Unlock()
		return "", ErrGatewayClosed
	}
	if entry, ok := c.sessions[ownerKey]; ok {
		c.sessionOrder.MoveToFront(entry.elem)
		sid := entry.sessionID
		c.sessionMu.Unlock()
		return sid, nil
	}
	if flight, ok := c.initInflight[ownerKey]; ok {
		c.sessionMu.Unlock()
		select {
		case <-flight.done:
			return flight.sessionID, flight.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	flight := &sessionInitFlight{done: make(chan struct{})}
	c.initInflight[ownerKey] = flight
	c.sessionMu.Unlock()

	sid, err := c.negotiateSession(ctx)

	c.sessionMu.Lock()
	delete(c.initInflight, ownerKey)
	if err == nil && !c.closed {
		c.putSessionLocked(ownerKey, sid)
	}
	flight.sessionID = sid
	flight.err = err
	close(flight.done)
	c.sessionMu.Unlock()

	return sid, err
}

func (c *Client) putSessionLocked(ownerKey, sessionID string) {
	if existing, ok := c.sessions[ownerKey]; ok {
		existing.sessionID = sessionID
		c.sessionOrder.MoveToFront(existing.elem)
		return
	}
	maxSess := c.maxSessions
	if maxSess <= 0 {
		maxSess = defaultMaxCachedSessions
	}
	for len(c.sessions) >= maxSess {
		back := c.sessionOrder.Back()
		if back == nil {
			break
		}
		evictKey, _ := back.Value.(string)
		c.sessionOrder.Remove(back)
		delete(c.sessions, evictKey)
	}
	elem := c.sessionOrder.PushFront(ownerKey)
	c.sessions[ownerKey] = &mcpSessionEntry{
		ownerKey:  ownerKey,
		sessionID: sessionID,
		elem:      elem,
	}
}

func (c *Client) invalidateSession(ownerKey, failedSessionID string) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if entry, ok := c.sessions[ownerKey]; ok && entry.sessionID == failedSessionID {
		c.sessionOrder.Remove(entry.elem)
		delete(c.sessions, ownerKey)
	}
}

type rpcHTTPResult struct {
	statusCode    int
	respSessionID string
	rawBody       []byte
	contentType   string
	expectedID    json.RawMessage
}

func (c *Client) negotiateSession(ctx context.Context) (string, error) {
	params := InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: ServerInfo{
			Name:    GatewayServerName,
			Version: GatewayServerVersion,
		},
	}

	res, err := c.postJSONRPC(ctx, "initialize", params, "", true)
	if err != nil {
		return "", err
	}
	if res.statusCode < http.StatusOK || res.statusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("mcp upstream %q returned HTTP %d during initialize", c.name, res.statusCode)
	}

	trimmed := bytes.TrimSpace(res.rawBody)
	if len(trimmed) == 0 && res.respSessionID == "" {
		// Stateless/legacy upstream returned empty 2xx to initialize; proceed without a session ID.
		return "", nil
	}

	wire, err := decodeRPCResponse(res.contentType, res.rawBody, res.expectedID)
	if err != nil {
		return "", fmt.Errorf("mcp upstream %q returned invalid initialize response: %w", c.name, err)
	}
	if wire.Error != nil {
		if wire.Error.Code == ErrCodeMethodNotFound && res.respSessionID == "" {
			// Stateless/legacy upstream does not implement initialize; proceed without a session ID.
			return "", nil
		}
		return "", wire.Error
	}

	// Send Streamable HTTP notifications/initialized notification (no JSON-RPC id).
	notifRes, err := c.postJSONRPC(ctx, "notifications/initialized", nil, res.respSessionID, false)
	if err != nil {
		return "", err
	}
	if notifRes.statusCode < http.StatusOK || notifRes.statusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("mcp upstream %q returned HTTP %d during notifications/initialized", c.name, notifRes.statusCode)
	}

	return res.respSessionID, nil
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	if c == nil {
		return fmt.Errorf("mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	ownerKey := callerSessionKey(callCtx)
	sessionID, err := c.ensureSession(callCtx, ownerKey)
	if err != nil {
		return err
	}

	statusCode, wire, err := c.executeRPC(callCtx, method, params, sessionID)
	if err != nil {
		return err
	}

	// Per MCP 2025-06-18 Streamable HTTP spec, HTTP 404 signals an expired or
	// unknown session; re-negotiate initialize once and retry the call once.
	if statusCode == http.StatusNotFound {
		c.invalidateSession(ownerKey, sessionID)
		newSessionID, initErr := c.ensureSession(callCtx, ownerKey)
		if initErr != nil {
			return initErr
		}
		statusCode, wire, err = c.executeRPC(callCtx, method, params, newSessionID)
		if err != nil {
			return err
		}
	}

	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("mcp upstream %q returned HTTP %d", c.name, statusCode)
	}
	if wire.Error != nil {
		return wire.Error
	}

	if out != nil && len(bytes.TrimSpace(wire.Result)) > 0 && string(bytes.TrimSpace(wire.Result)) != "null" {
		if err := json.Unmarshal(wire.Result, out); err != nil {
			return fmt.Errorf("mcp upstream %q returned malformed result payload: %w", c.name, err)
		}
	}
	return nil
}

func (c *Client) executeRPC(ctx context.Context, method string, params any, sessionID string) (int, *rpcWireResponse, error) {
	res, err := c.postJSONRPC(ctx, method, params, sessionID, true)
	if err != nil {
		return 0, nil, err
	}
	if res.statusCode < http.StatusOK || res.statusCode >= http.StatusMultipleChoices {
		return res.statusCode, nil, nil
	}
	wire, err := decodeRPCResponse(res.contentType, res.rawBody, res.expectedID)
	if err != nil {
		return res.statusCode, nil, fmt.Errorf("mcp upstream %q returned invalid JSON-RPC response: %w", c.name, err)
	}
	return res.statusCode, wire, nil
}

func (c *Client) postJSONRPC(
	ctx context.Context,
	method string,
	params any,
	sessionID string,
	withID bool,
) (rpcHTTPResult, error) {
	var paramsRaw json.RawMessage
	if params != nil {
		encoded, encErr := json.Marshal(params)
		if encErr != nil {
			return rpcHTTPResult{}, fmt.Errorf("failed to encode MCP params: %w", encErr)
		}
		paramsRaw = encoded
	}

	var idRaw json.RawMessage
	if withID {
		idRaw = json.RawMessage(strconv.AppendUint(nil, c.reqSeq.Add(1), 10))
	}

	reqBody, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})
	if err != nil {
		return rpcHTTPResult{}, fmt.Errorf("failed to encode MCP JSON-RPC request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return rpcHTTPResult{}, fmt.Errorf("failed to create MCP HTTP request: %w", err)
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", acceptStreamableHTTP)
	httpReq.Header.Set(headerMCPProtocolVersion, ProtocolVersion)
	if sessionID != "" {
		httpReq.Header.Set(headerMCPSessionID, sessionID)
	}

	// Endpoint is validated via ValidateServerURL, CheckRedirect enforces same-origin,
	// and SafeTransport enforces socket-level SSRF dial control.
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return rpcHTTPResult{}, fmt.Errorf("mcp upstream request failed for %q: %w", c.name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	res := rpcHTTPResult{
		statusCode:    resp.StatusCode,
		respSessionID: strings.TrimSpace(resp.Header.Get(headerMCPSessionID)),
		contentType:   resp.Header.Get("Content-Type"),
		expectedID:    idRaw,
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return res, nil
	}

	rawBody, err := readBoundedBody(resp.Body, c.maxResponseBytes)
	if err != nil {
		return res, err
	}
	res.rawBody = rawBody
	return res, nil
}

func jsonRPCIDEqual(expected, got json.RawMessage) bool {
	expTrim := bytes.TrimSpace(expected)
	gotTrim := bytes.TrimSpace(got)
	if len(expTrim) == 0 || len(gotTrim) == 0 || bytes.Equal(gotTrim, []byte("null")) {
		return false
	}
	if bytes.Equal(expTrim, gotTrim) {
		return true
	}
	var expBuf, gotBuf bytes.Buffer
	if err := json.Compact(&expBuf, expTrim); err != nil {
		return false
	}
	if err := json.Compact(&gotBuf, gotTrim); err != nil {
		return false
	}
	return bytes.Equal(expBuf.Bytes(), gotBuf.Bytes())
}

func decodeRPCResponse(contentType string, raw []byte, expectedID json.RawMessage) (*rpcWireResponse, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream") {
		return decodeSSERPCResponse(raw, expectedID)
	}
	var wire rpcWireResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	if wire.JSONRPC != JSONRPCVersion && wire.Error == nil && len(wire.Result) == 0 {
		return nil, fmt.Errorf("missing jsonrpc envelope")
	}
	if len(bytes.TrimSpace(expectedID)) > 0 && !jsonRPCIDEqual(expectedID, wire.ID) {
		return nil, fmt.Errorf("jsonrpc response id mismatch")
	}
	return &wire, nil
}

// decodeSSERPCResponse scans all SSE events in an MCP Streamable HTTP stream,
// skipping server notifications (nil/omitted id or non-empty method) and
// responses with mismatched IDs, until a JSON-RPC response whose id matches
// expectedID arrives. Fails closed if the stream ends without a match.
func decodeSSERPCResponse(raw []byte, expectedID json.RawMessage) (*rpcWireResponse, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, initialSSEScanBytes), maxSSEScanBytes)

	var dataLines []string
	flush := func() (*rpcWireResponse, bool) {
		if len(dataLines) == 0 {
			return nil, false
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if joined == "" || joined == "[DONE]" {
			return nil, false
		}
		var wire rpcWireResponse
		if err := json.Unmarshal([]byte(joined), &wire); err != nil {
			return nil, false
		}
		// Skip JSON-RPC notifications and server-initiated requests.
		if wire.Method != "" {
			return nil, false
		}
		if len(bytes.TrimSpace(expectedID)) > 0 && !jsonRPCIDEqual(expectedID, wire.ID) {
			return nil, false
		}
		if wire.JSONRPC == JSONRPCVersion || wire.Error != nil || len(wire.Result) > 0 {
			return &wire, true
		}
		return nil, false
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if wire, ok := flush(); ok {
				return wire, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read event stream: %w", err)
	}
	if wire, ok := flush(); ok {
		return wire, nil
	}
	return nil, fmt.Errorf("no matching JSON-RPC response frame found in event stream")
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxUpstreamResponseBytes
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
