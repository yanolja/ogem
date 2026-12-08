package mcp

import (
	"encoding/json"
	"fmt"
)

const (
	// JSONRPCVersion is the wire protocol version required by MCP.
	JSONRPCVersion = "2.0"

	// ProtocolVersion is the MCP Streamable HTTP specification version advertised during initialize.
	ProtocolVersion = "2025-06-18"

	// GatewayServerName identifies the Ogem MCP gateway in initialize responses.
	GatewayServerName = "ogem-mcp-gateway"

	// GatewayServerVersion identifies the gateway protocol implementation version.
	GatewayServerVersion = "1.0.0"

	// Standard JSON-RPC 2.0 and MCP gateway error codes.
	ErrCodeParseError     = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternalError  = -32603
	ErrCodeServerError    = -32000
	ErrCodeForbidden      = -32003
)

// JSONRPCRequest represents an inbound or outbound JSON-RPC 2.0 request frame.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse represents a JSON-RPC 2.0 response frame.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError represents a JSON-RPC 2.0 structured error object.
type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Error satisfies the error interface without leaking raw payload data.
func (e *JSONRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// ToolDefinition describes an MCP tool exposed by an upstream server or namespaced by the gateway.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Server      string          `json:"server,omitempty"`
}

// ToolsListResult is the payload for MCP tools/list responses and GET /v1/mcp/tools.
type ToolsListResult struct {
	Tools []ToolDefinition `json:"tools"`
}

// ToolCallParams carries arguments for an MCP tools/call invocation.
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ContentItem represents a single content block returned by an MCP tool invocation.
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ToolCallResult is the response payload for an MCP tools/call invocation.
type ToolCallResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ResourceDefinition describes a readable resource advertised by an upstream MCP server.
type ResourceDefinition struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Server      string `json:"server,omitempty"`
}

// ResourcesListResult is the response payload for MCP resources/list.
type ResourcesListResult struct {
	Resources []ResourceDefinition `json:"resources"`
}

// PromptArgument describes a named argument accepted by an MCP prompt template.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptDefinition describes a prompt template advertised by an upstream MCP server.
type PromptDefinition struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
	Server      string           `json:"server,omitempty"`
}

// PromptsListResult is the response payload for MCP prompts/list.
type PromptsListResult struct {
	Prompts []PromptDefinition `json:"prompts"`
}

// ServerInfo advertises the gateway identity in MCP initialize handshakes.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolsCapability declares MCP tool discovery and invocation support.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// ServerCapabilities declares the MCP capabilities supported by the gateway.
type ServerCapabilities struct {
	Tools *ToolsCapability `json:"tools,omitempty"`
}

// InitializeParams is sent by the MCP client during the Streamable HTTP initialize handshake.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      ServerInfo     `json:"clientInfo"`
}

// InitializeResult is returned for MCP initialize requests.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	ServerInfo      ServerInfo         `json:"serverInfo"`
	Capabilities    ServerCapabilities `json:"capabilities"`
}

// GatewayStats reports atomic operational counters for the MCP gateway.
type GatewayStats struct {
	TotalCalls  int64 `json:"total_calls"`
	DeniedCalls int64 `json:"denied_calls"`
	ErrorCalls  int64 `json:"error_calls"`
	ServerCount int   `json:"server_count"`
}
