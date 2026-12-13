package mcp

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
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
	maxPaginationPages       = 20
	upstreamDeleteTimeout    = 2 * time.Second
	maxDeleteConcurrency     = 8

	headerMCPProtocolVersion = "MCP-Protocol-Version"
	headerMCPSessionID       = "Mcp-Session-Id"
	acceptStreamableHTTP     = "application/json, text/event-stream"
)

type mcpSessionEntry struct {
	ownerKey        string
	sessionID       string
	protocolVersion string
	elem            *list.Element
}

type evictedSession struct {
	sessionID       string
	protocolVersion string
}

type sessionInitFlight struct {
	done            chan struct{}
	sessionID       string
	protocolVersion string
	err             error
}

// UpstreamClient is the transport-agnostic client interface implemented by both
// Streamable-HTTP (*Client) and stdio subprocess (*StdioClient) MCP clients.
type UpstreamClient interface {
	Name() string
	ListTools(ctx context.Context) ([]ToolDefinition, error)
	CallTool(ctx context.Context, toolName string, args json.RawMessage) (*ToolCallResult, error)
	ListResources(ctx context.Context) ([]ResourceDefinition, error)
	ReadResource(ctx context.Context, uri string) (*ResourceReadResult, error)
	ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error)
	ListPrompts(ctx context.Context) ([]PromptDefinition, error)
	GetPrompt(ctx context.Context, name string, args map[string]string) (*PromptGetResult, error)
	Close() error
}

// Client communicates with a single upstream Streamable-HTTP MCP server
// implementing the MCP 2025-06-18 / 2025-11-25 session lifecycle, per-caller
// isolated session caching, negotiated protocol version propagation, incremental
// ID-matched SSE response scanning, and strict same-origin redirects.
// Custom headers and raw tool arguments are never logged.
type Client struct {
	name             string
	endpoint         string
	headers          map[string]string
	authProvider     *UpstreamAuthProvider
	timeout          time.Duration
	deleteTimeout    time.Duration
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

	var authProvider *UpstreamAuthProvider
	if cfg.Auth != nil {
		authCfg := *cfg.Auth
		if !authCfg.AllowPrivateNetworks && cfg.AllowPrivateNetworks {
			authCfg.AllowPrivateNetworks = true
		}
		if authCfg.Timeout <= 0 {
			authCfg.Timeout = timeout
		}
		authProvider, err = NewUpstreamAuthProvider(cfg.Name, authCfg)
		if err != nil {
			return nil, err
		}
	}

	return &Client{
		name:             cfg.Name,
		endpoint:         parsedURL.String(),
		headers:          headers,
		authProvider:     authProvider,
		timeout:          timeout,
		deleteTimeout:    upstreamDeleteTimeout,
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

func fetchPaginated[T any, R any](
	c *Client,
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

// ListTools fetches the tool catalog from the upstream MCP server via tools/list,
// following nextCursor pagination up to maxPaginationPages.
func (c *Client) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	return fetchPaginated(c, ctx, "tools/list", func(r *ToolsListResult) ([]ToolDefinition, string) {
		return r.Tools, r.NextCursor
	})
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

// ListResources fetches readable resources from the upstream MCP server via resources/list,
// following nextCursor pagination up to maxPaginationPages.
func (c *Client) ListResources(ctx context.Context) ([]ResourceDefinition, error) {
	return fetchPaginated(c, ctx, "resources/list", func(r *ResourcesListResult) ([]ResourceDefinition, string) {
		return r.Resources, r.NextCursor
	})
}

// ReadResource fetches a single resource's contents from the upstream MCP server via resources/read.
func (c *Client) ReadResource(ctx context.Context, uri string) (*ResourceReadResult, error) {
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

// ListResourceTemplates fetches resource URI templates from the upstream MCP server via
// resources/templates/list, following nextCursor pagination up to maxPaginationPages.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	return fetchPaginated(c, ctx, "resources/templates/list", func(r *ResourceTemplatesListResult) ([]ResourceTemplate, string) {
		return r.ResourceTemplates, r.NextCursor
	})
}

// ListPrompts fetches prompt templates from the upstream MCP server via prompts/list,
// following nextCursor pagination up to maxPaginationPages.
func (c *Client) ListPrompts(ctx context.Context) ([]PromptDefinition, error) {
	return fetchPaginated(c, ctx, "prompts/list", func(r *PromptsListResult) ([]PromptDefinition, string) {
		return r.Prompts, r.NextCursor
	})
}

// GetPrompt fetches a rendered prompt from the upstream MCP server via prompts/get.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) (*PromptGetResult, error) {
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

// Close clears all cached per-caller MCP session state, issues bounded best-effort
// HTTP DELETE notifications for active upstream sessions, and releases idle HTTP
// connections held by the upstream client.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.sessionMu.Lock()
	if c.closed {
		c.sessionMu.Unlock()
		return nil
	}
	c.closed = true
	toDelete := make([]evictedSession, 0, len(c.sessions))
	for _, entry := range c.sessions {
		if entry != nil && entry.sessionID != "" {
			toDelete = append(toDelete, evictedSession{
				sessionID:       entry.sessionID,
				protocolVersion: entry.protocolVersion,
			})
		}
	}
	clear(c.sessions)
	if c.sessionOrder != nil {
		c.sessionOrder.Init()
	}
	c.sessionMu.Unlock()

	if len(toDelete) > 0 {
		c.sendUpstreamDeletes(toDelete)
	}

	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	if c.authProvider != nil {
		c.authProvider.Close()
	}
	return nil
}

func (c *Client) effectiveDeleteTimeout() time.Duration {
	if c.deleteTimeout > 0 {
		return c.deleteTimeout
	}
	return upstreamDeleteTimeout
}

func (c *Client) sendUpstreamDeletes(sessions []evictedSession) {
	if len(sessions) == 0 || c.httpClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.effectiveDeleteTimeout())
	defer cancel()

	sem := make(chan struct{}, maxDeleteConcurrency)
	var wg sync.WaitGroup
	for _, sess := range sessions {
		if sess.sessionID == "" {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(s evictedSession) {
			defer wg.Done()
			defer func() { <-sem }()
			c.sendUpstreamDeleteWithContext(ctx, s.sessionID, s.protocolVersion)
		}(sess)
	}
	wg.Wait()
}

func (c *Client) sendUpstreamDeleteAsync(s evictedSession) {
	if s.sessionID == "" || c.httpClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), c.effectiveDeleteTimeout())
		defer cancel()
		c.sendUpstreamDeleteWithContext(ctx, s.sessionID, s.protocolVersion)
	}()
}

func (c *Client) sendUpstreamDeleteWithContext(ctx context.Context, sessionID, protocolVersion string) {
	if sessionID == "" || c.httpClient == nil {
		return
	}
	// #nosec G704 -- endpoint validated via ValidateServerURL and SafeTransport enforces dial-time SSRF control
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint, nil)
	if err != nil {
		return
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	if c.authProvider != nil {
		if authHdrs, authErr := c.authProvider.ResolveHeaders(ctx); authErr == nil {
			for k, v := range authHdrs {
				httpReq.Header.Set(k, v)
			}
		}
	}
	if strings.TrimSpace(protocolVersion) == "" {
		protocolVersion = ProtocolVersion
	}
	httpReq.Header.Set(headerMCPProtocolVersion, protocolVersion)
	httpReq.Header.Set(headerMCPSessionID, sessionID)

	// #nosec G704 -- endpoint validated via ValidateServerURL and SafeTransport enforces dial-time SSRF control
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	_ = resp.Body.Close()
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

func (c *Client) sessionOwnerKey(ctx context.Context) string {
	base := callerSessionKey(ctx)
	if c.authProvider == nil {
		return base
	}
	switch c.authProvider.Mode() {
	case UpstreamAuthCallerPassthrough, UpstreamAuthBYOK:
		if hdrs, err := c.authProvider.ResolveHeaders(ctx); err == nil {
			if authVal := hdrs["Authorization"]; authVal != "" {
				sum := sha256.Sum256([]byte(authVal))
				return base + ":auth:" + hex.EncodeToString(sum[:8])
			}
		}
	}
	return base
}

func (c *Client) ensureSession(ctx context.Context, ownerKey string) (string, string, error) {
	c.sessionMu.Lock()
	if c.closed {
		c.sessionMu.Unlock()
		return "", "", ErrGatewayClosed
	}
	if entry, ok := c.sessions[ownerKey]; ok {
		c.sessionOrder.MoveToFront(entry.elem)
		sid := entry.sessionID
		pv := entry.protocolVersion
		if pv == "" {
			pv = ProtocolVersion
		}
		c.sessionMu.Unlock()
		return sid, pv, nil
	}
	if flight, ok := c.initInflight[ownerKey]; ok {
		c.sessionMu.Unlock()
		select {
		case <-flight.done:
			return flight.sessionID, flight.protocolVersion, flight.err
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}

	flight := &sessionInitFlight{done: make(chan struct{})}
	c.initInflight[ownerKey] = flight
	c.sessionMu.Unlock()

	sid, pv, err := c.negotiateSession(ctx)

	var evicted []evictedSession
	c.sessionMu.Lock()
	delete(c.initInflight, ownerKey)
	if err == nil && !c.closed {
		evicted = c.putSessionLocked(ownerKey, sid, pv)
	}
	flight.sessionID = sid
	flight.protocolVersion = pv
	flight.err = err
	close(flight.done)
	c.sessionMu.Unlock()

	for _, ev := range evicted {
		c.sendUpstreamDeleteAsync(ev)
	}

	return sid, pv, err
}

func (c *Client) putSessionLocked(ownerKey, sessionID, protocolVersion string) []evictedSession {
	if strings.TrimSpace(protocolVersion) == "" {
		protocolVersion = ProtocolVersion
	}
	if existing, ok := c.sessions[ownerKey]; ok {
		existing.sessionID = sessionID
		existing.protocolVersion = protocolVersion
		c.sessionOrder.MoveToFront(existing.elem)
		return nil
	}
	maxSess := c.maxSessions
	if maxSess <= 0 {
		maxSess = defaultMaxCachedSessions
	}
	var evicted []evictedSession
	for len(c.sessions) >= maxSess {
		back := c.sessionOrder.Back()
		if back == nil {
			break
		}
		evictKey, _ := back.Value.(string)
		c.sessionOrder.Remove(back)
		if old, ok := c.sessions[evictKey]; ok {
			if old.sessionID != "" {
				evicted = append(evicted, evictedSession{
					sessionID:       old.sessionID,
					protocolVersion: old.protocolVersion,
				})
			}
			delete(c.sessions, evictKey)
		}
	}
	elem := c.sessionOrder.PushFront(ownerKey)
	c.sessions[ownerKey] = &mcpSessionEntry{
		ownerKey:        ownerKey,
		sessionID:       sessionID,
		protocolVersion: protocolVersion,
		elem:            elem,
	}
	return evicted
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
	wire          *rpcWireResponse
	contentType   string
	expectedID    json.RawMessage
}

func (c *Client) negotiateSession(ctx context.Context) (string, string, error) {
	params := InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: ServerInfo{
			Name:    GatewayServerName,
			Version: GatewayServerVersion,
		},
	}

	res, err := c.postJSONRPC(ctx, "initialize", params, "", ProtocolVersion, true)
	if err != nil {
		return "", "", err
	}
	if res.statusCode < http.StatusOK || res.statusCode >= http.StatusMultipleChoices {
		return "", "", fmt.Errorf("mcp upstream %q returned HTTP %d during initialize", c.name, res.statusCode)
	}

	wire := res.wire
	if wire == nil {
		trimmed := bytes.TrimSpace(res.rawBody)
		if len(trimmed) == 0 && res.respSessionID == "" {
			// Stateless/legacy upstream returned empty 2xx to initialize; proceed without a session ID.
			return "", ProtocolVersion, nil
		}

		wire, err = decodeRPCResponse(res.contentType, res.rawBody, res.expectedID)
		if err != nil {
			return "", "", fmt.Errorf("mcp upstream %q returned invalid initialize response: %w", c.name, err)
		}
	}

	if wire.Error != nil {
		if wire.Error.Code == ErrCodeMethodNotFound && res.respSessionID == "" {
			// Stateless/legacy upstream does not implement initialize; proceed without a session ID.
			return "", ProtocolVersion, nil
		}
		return "", "", wire.Error
	}

	negotiatedVersion := ProtocolVersion
	if len(bytes.TrimSpace(wire.Result)) > 0 {
		var initRes InitializeResult
		if err := json.Unmarshal(wire.Result, &initRes); err == nil {
			if v := strings.TrimSpace(initRes.ProtocolVersion); v != "" {
				negotiatedVersion = v
			}
		}
	}

	// Send Streamable HTTP notifications/initialized notification (no JSON-RPC id).
	notifRes, err := c.postJSONRPC(ctx, "notifications/initialized", nil, res.respSessionID, negotiatedVersion, false)
	if err != nil {
		return "", "", err
	}
	if notifRes.statusCode < http.StatusOK || notifRes.statusCode >= http.StatusMultipleChoices {
		return "", "", fmt.Errorf("mcp upstream %q returned HTTP %d during notifications/initialized", c.name, notifRes.statusCode)
	}

	return res.respSessionID, negotiatedVersion, nil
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

	ownerKey := c.sessionOwnerKey(callCtx)
	sessionID, protoVersion, err := c.ensureSession(callCtx, ownerKey)
	if err != nil {
		return err
	}

	statusCode, wire, err := c.executeRPC(callCtx, method, params, sessionID, protoVersion)
	if err != nil {
		return err
	}

	// Per MCP Streamable HTTP spec, HTTP 404 signals an expired or unknown
	// session; re-negotiate initialize once and retry the call once.
	if statusCode == http.StatusNotFound {
		c.invalidateSession(ownerKey, sessionID)
		newSessionID, newProtoVersion, initErr := c.ensureSession(callCtx, ownerKey)
		if initErr != nil {
			return initErr
		}
		statusCode, wire, err = c.executeRPC(callCtx, method, params, newSessionID, newProtoVersion)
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

func (c *Client) executeRPC(ctx context.Context, method string, params any, sessionID, protocolVersion string) (int, *rpcWireResponse, error) {
	res, err := c.postJSONRPC(ctx, method, params, sessionID, protocolVersion, true)
	if err != nil {
		return 0, nil, err
	}
	if res.statusCode < http.StatusOK || res.statusCode >= http.StatusMultipleChoices {
		return res.statusCode, nil, nil
	}
	if res.wire != nil {
		return res.statusCode, res.wire, nil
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
	protocolVersion string,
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

	// #nosec G704 -- endpoint validated via ValidateServerURL and SafeTransport enforces dial-time SSRF control
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return rpcHTTPResult{}, fmt.Errorf("failed to create MCP HTTP request: %w", err)
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	if c.authProvider != nil {
		authHdrs, authErr := c.authProvider.ResolveHeaders(ctx)
		if authErr != nil {
			return rpcHTTPResult{}, authErr
		}
		for k, v := range authHdrs {
			httpReq.Header.Set(k, v)
		}
	}
	if strings.TrimSpace(protocolVersion) == "" {
		protocolVersion = ProtocolVersion
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", acceptStreamableHTTP)
	httpReq.Header.Set(headerMCPProtocolVersion, protocolVersion)
	if sessionID != "" {
		httpReq.Header.Set(headerMCPSessionID, sessionID)
	}

	// Endpoint is validated via ValidateServerURL, CheckRedirect enforces same-origin,
	// and SafeTransport enforces socket-level SSRF dial control.
	// #nosec G704 -- endpoint validated via ValidateServerURL and SafeTransport enforces dial-time SSRF control
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return rpcHTTPResult{}, fmt.Errorf("mcp upstream request failed for %q: %w", c.name, err)
	}
	drainOnClose := true
	defer func() {
		if drainOnClose {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		}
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

	if isEventStream(res.contentType) {
		drainOnClose = false
		if !withID {
			return res, nil
		}
		wire, scanErr := scanSSERPCResponse(resp.Body, c.maxResponseBytes, idRaw)
		if scanErr != nil {
			return res, scanErr
		}
		res.wire = wire
		return res, nil
	}

	rawBody, err := readBoundedBody(resp.Body, c.maxResponseBytes)
	if err != nil {
		return res, err
	}
	res.rawBody = rawBody
	return res, nil
}

func isEventStream(contentType string) bool {
	trimmed := strings.TrimSpace(contentType)
	if trimmed == "" {
		return false
	}
	if mediaType, _, err := mime.ParseMediaType(trimmed); err == nil {
		return strings.EqualFold(mediaType, "text/event-stream")
	}
	return strings.HasPrefix(strings.ToLower(trimmed), "text/event-stream")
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
	if isEventStream(contentType) {
		return scanSSERPCResponse(bytes.NewReader(raw), int64(len(raw))+1, expectedID)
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

// scanSSERPCResponse incrementally scans an MCP Streamable HTTP SSE stream
// up to maxBytes, skipping server notifications (nil/omitted id or non-empty method)
// and responses with mismatched IDs, returning immediately as soon as the JSON-RPC
// response whose id matches expectedID arrives. Fails closed if the stream ends or
// exceeds maxBytes without a match.
func scanSSERPCResponse(r io.Reader, maxBytes int64, expectedID json.RawMessage) (*rpcWireResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxUpstreamResponseBytes
	}

	lr := &io.LimitedReader{R: r, N: maxBytes + 1}
	scanner := bufio.NewScanner(lr)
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
	if lr.N <= 0 {
		return nil, fmt.Errorf("%w: limit is %d bytes", ErrResponseTooLarge, maxBytes)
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
