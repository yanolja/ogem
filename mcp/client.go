package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxDrainBytes       int64 = 16 << 10
	initialSSEScanBytes       = 64 << 10
	maxSSEScanBytes           = 4 << 20
)

// Client communicates with a single upstream Streamable-HTTP MCP server.
// All fields except reqSeq are immutable after construction; custom headers and raw tool arguments are never logged.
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
}

type rpcWireResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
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

// Close releases idle HTTP connections held by the upstream client.
func (c *Client) Close() error {
	if c == nil || c.transport == nil {
		return nil
	}
	c.transport.CloseIdleConnections()
	return nil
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

	var paramsRaw json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("failed to encode MCP params: %w", err)
		}
		paramsRaw = encoded
	}

	idRaw := json.RawMessage(strconv.AppendUint(nil, c.reqSeq.Add(1), 10))
	reqBody, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})
	if err != nil {
		return fmt.Errorf("failed to encode MCP JSON-RPC request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return fmt.Errorf("failed to create MCP HTTP request: %w", err)
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	// Endpoint is validated via ValidateServerURL and dialed through SafeTransport socket-level SSRF dial control.
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("mcp upstream request failed for %q: %w", c.name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("mcp upstream %q returned HTTP %d", c.name, resp.StatusCode)
	}

	rawBody, err := readBoundedBody(resp.Body, c.maxResponseBytes)
	if err != nil {
		return err
	}

	wire, err := decodeRPCResponse(resp.Header.Get("Content-Type"), rawBody)
	if err != nil {
		return fmt.Errorf("mcp upstream %q returned invalid JSON-RPC response: %w", c.name, err)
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

func decodeRPCResponse(contentType string, raw []byte) (*rpcWireResponse, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream") {
		return decodeSSERPCResponse(raw)
	}
	var wire rpcWireResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	if wire.JSONRPC != JSONRPCVersion && wire.Error == nil && len(wire.Result) == 0 {
		return nil, fmt.Errorf("missing jsonrpc envelope")
	}
	return &wire, nil
}

// decodeSSERPCResponse supports MCP Streamable HTTP servers that wrap a JSON-RPC reply in an SSE frame.
func decodeSSERPCResponse(raw []byte) (*rpcWireResponse, error) {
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
		if err := json.Unmarshal([]byte(joined), &wire); err == nil &&
			(wire.JSONRPC == JSONRPCVersion || wire.Error != nil || len(wire.Result) > 0) {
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
	if wire, ok := flush(); ok {
		return wire, nil
	}
	return nil, fmt.Errorf("no JSON-RPC response frame found in event stream")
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
