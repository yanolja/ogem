package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

const (
	maxListConcurrency = 8
	maxErrorMessageLen = 256
)

// Gateway aggregates upstream Streamable-HTTP MCP servers behind a single namespaced,
// per-caller authorized JSON-RPC 2.0 endpoint (/v1/mcp) and REST catalog endpoint (/v1/mcp/tools).
type Gateway struct {
	mu          sync.RWMutex
	closed      bool
	clients     map[string]*Client
	serverOrder []string
	authz       ToolAuthorizer
	logger      *zap.SugaredLogger

	totalCalls  atomic.Int64
	deniedCalls atomic.Int64
	errorCalls  atomic.Int64
}

// NewGateway creates an MCP Gateway from enabled upstream ServerConfigs.
// If authz is nil, a fail-closed default ToolPolicy (Master-only unless VirtualKey metadata grants tools) is applied.
func NewGateway(servers []ServerConfig, authz ToolAuthorizer, logger *zap.SugaredLogger) (*Gateway, error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if authz == nil {
		authz = NewToolPolicy(ToolPolicyConfig{})
	}

	clients := make(map[string]*Client, len(servers))
	order := make([]string, 0, len(servers))

	closeCreated := func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}

	for _, cfg := range servers {
		if !cfg.Enabled {
			continue
		}
		if _, exists := clients[cfg.Name]; exists {
			closeCreated()
			return nil, fmt.Errorf("%w: duplicate MCP server name %q", ErrInvalidServerConfig, cfg.Name)
		}
		client, err := NewClient(cfg)
		if err != nil {
			closeCreated()
			return nil, err
		}
		clients[cfg.Name] = client
		order = append(order, cfg.Name)
	}

	return &Gateway{
		clients:     clients,
		serverOrder: order,
		authz:       authz,
		logger:      logger,
	}, nil
}

// ListTools aggregates tools across all enabled upstream servers in parallel (bounded concurrency),
// namespaces them as "<server>.<tool>", and filters strictly through the caller's ToolAuthorizer.
func (g *Gateway) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		return nil, ErrGatewayClosed
	}
	snapshot := make([]*Client, 0, len(g.serverOrder))
	for _, name := range g.serverOrder {
		if client, ok := g.clients[name]; ok {
			snapshot = append(snapshot, client)
		}
	}
	g.mu.RUnlock()

	if len(snapshot) == 0 {
		return []ToolDefinition{}, nil
	}

	type serverResult struct {
		server string
		tools  []ToolDefinition
	}

	results := make([]serverResult, len(snapshot))
	sem := make(chan struct{}, maxListConcurrency)
	var wg sync.WaitGroup

	for i, client := range snapshot {
		wg.Add(1)
		go func(idx int, c *Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			tools, err := c.ListTools(ctx)
			if err != nil {
				g.errorCalls.Add(1)
				// Log only server name and error kind; never log auth headers or raw payloads.
				g.logger.Warnw("mcp upstream tools/list failed", "server", c.Name(), "error", sanitizeErrorMessage(err.Error()))
				return
			}
			results[idx] = serverResult{server: c.Name(), tools: tools}
		}(i, client)
	}
	wg.Wait()

	filtered := make([]ToolDefinition, 0)
	for _, res := range results {
		for _, tool := range res.tools {
			if strings.TrimSpace(tool.Name) == "" {
				continue
			}
			namespaced := NamespaceTool(res.server, tool.Name)
			if g.authz.AuthorizeTool(ctx, namespaced) != ToolAllowed {
				continue
			}
			filtered = append(filtered, ToolDefinition{
				Name:        namespaced,
				Description: tool.Description,
				InputSchema: cloneRawMessage(tool.InputSchema),
				Server:      res.server,
			})
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Server != filtered[j].Server {
			return filtered[i].Server < filtered[j].Server
		}
		return filtered[i].Name < filtered[j].Name
	})

	return filtered, nil
}

// CallTool validates "<server>.<tool>", enforces ToolAuthorizer, and dispatches the unprefixed tool
// call to the owning upstream MCP server while updating atomic telemetry counters.
func (g *Gateway) CallTool(ctx context.Context, namespacedTool string, args json.RawMessage) (*ToolCallResult, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.totalCalls.Add(1)

	serverName, toolName, ok := SplitNamespacedTool(namespacedTool)
	if !ok {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: expected <server>.<tool> format", ErrToolNotFound)
	}

	// Enforce authorization before server lookup so unauthorized callers cannot probe configured server names.
	if g.authz.AuthorizeTool(ctx, namespacedTool) != ToolAllowed {
		g.deniedCalls.Add(1)
		return nil, ErrToolForbidden
	}

	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		g.errorCalls.Add(1)
		return nil, ErrGatewayClosed
	}
	client, exists := g.clients[serverName]
	g.mu.RUnlock()

	if !exists {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: unknown server %q", ErrToolNotFound, serverName)
	}

	res, err := client.CallTool(ctx, toolName, args)
	if err != nil {
		g.errorCalls.Add(1)
		// Never log raw tool arguments or custom upstream headers.
		g.logger.Warnw("mcp upstream tools/call failed", "server", serverName, "tool", toolName)
		return nil, err
	}
	return res, nil
}

// HandleMCP serves POST /v1/mcp JSON-RPC 2.0 Streamable HTTP requests.
func (g *Gateway) HandleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONRPCError(w, http.StatusMethodNotAllowed, nil, ErrCodeInvalidRequest, "method must be POST")
		return
	}

	if g == nil || g.isClosed() {
		writeJSONRPCError(w, http.StatusServiceUnavailable, nil, ErrCodeInternalError, "mcp gateway unavailable")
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

	var req JSONRPCRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "malformed JSON-RPC payload")
		return
	}

	if req.JSONRPC != JSONRPCVersion || strings.TrimSpace(req.Method) == "" {
		writeJSONRPCError(w, http.StatusBadRequest, req.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	switch req.Method {
	case "initialize":
		w.Header().Set(headerMCPProtocolVersion, ProtocolVersion)
		writeJSONRPCResult(w, req.ID, InitializeResult{
			ProtocolVersion: ProtocolVersion,
			ServerInfo: ServerInfo{
				Name:    GatewayServerName,
				Version: GatewayServerVersion,
			},
			Capabilities: ServerCapabilities{
				Tools: &ToolsCapability{},
			},
		})
	case "notifications/initialized":
		if len(bytes.TrimSpace(req.ID)) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null")) {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSONRPCResult(w, req.ID, map[string]any{})
	case "ping":
		writeJSONRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		tools, err := g.ListTools(r.Context())
		if err != nil {
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "failed to list MCP tools")
			return
		}
		writeJSONRPCResult(w, req.ID, ToolsListResult{Tools: tools})
	case "tools/call":
		g.handleToolsCall(w, r, req)
	default:
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeMethodNotFound, "method not found")
	}
}

func (g *Gateway) handleToolsCall(w http.ResponseWriter, r *http.Request, req JSONRPCRequest) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "missing tools/call params")
		return
	}

	var params ToolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid tools/call params")
		return
	}

	result, err := g.CallTool(r.Context(), params.Name, params.Arguments)
	if err != nil {
		switch {
		case errors.Is(err, ErrToolForbidden):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeForbidden, "tool access denied")
		case errors.Is(err, ErrToolNotFound):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid or unknown tool")
		case errors.Is(err, ErrGatewayClosed):
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "mcp gateway unavailable")
		default:
			var rpcErr *JSONRPCError
			if errors.As(err, &rpcErr) {
				writeJSONRPCError(w, http.StatusOK, req.ID, rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				return
			}
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeServerError, "upstream tool execution failed")
		}
		return
	}

	writeJSONRPCResult(w, req.ID, result)
}

// HandleListTools serves GET /v1/mcp/tools as a REST convenience endpoint returning the caller's authorized tool catalog.
func (g *Gateway) HandleListTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeRESTError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method must be GET")
		return
	}
	if g == nil || g.isClosed() {
		writeRESTError(w, http.StatusServiceUnavailable, "service_unavailable", "mcp gateway unavailable")
		return
	}

	tools, err := g.ListTools(r.Context())
	if err != nil {
		writeRESTError(w, http.StatusServiceUnavailable, "service_unavailable", "failed to list MCP tools")
		return
	}

	writeJSON(w, http.StatusOK, ToolsListResult{Tools: tools})
}

// Stats returns a point-in-time snapshot of atomic gateway telemetry counters.
func (g *Gateway) Stats() GatewayStats {
	if g == nil {
		return GatewayStats{}
	}
	g.mu.RLock()
	serverCount := len(g.clients)
	g.mu.RUnlock()

	return GatewayStats{
		TotalCalls:  g.totalCalls.Load(),
		DeniedCalls: g.deniedCalls.Load(),
		ErrorCalls:  g.errorCalls.Load(),
		ServerCount: serverCount,
	}
}

// Close closes all upstream clients and marks the gateway closed. Safe to call multiple times.
func (g *Gateway) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	clients := make([]*Client, 0, len(g.clients))
	for _, c := range g.clients {
		clients = append(clients, c)
	}
	g.mu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (g *Gateway) isClosed() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.closed
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, statusCode int, id json.RawMessage, code int, message string) {
	writeJSON(w, statusCode, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func writeRESTError(w http.ResponseWriter, statusCode int, errType, message string) {
	writeJSON(w, statusCode, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    errType,
		},
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal serialization error"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_, _ = w.Write(append(encoded, '\n'))
}

func normalizeJSONRPCID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return cloneRawMessage(id)
}

func cloneRawMessage(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make(json.RawMessage, len(src))
	copy(dst, src)
	return dst
}

var errorSanitizer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func sanitizeErrorMessage(msg string) string {
	cleaned := strings.TrimSpace(errorSanitizer.Replace(msg))
	if cleaned == "" {
		return "upstream error"
	}
	if len(cleaned) > maxErrorMessageLen {
		return cleaned[:maxErrorMessageLen] + "..."
	}
	return cleaned
}
