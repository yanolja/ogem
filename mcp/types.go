package mcp

import (
	"encoding/json"
	"fmt"
)

const (
	// JSONRPCVersion is the wire protocol version required by MCP.
	JSONRPCVersion = "2.0"

	// Supported MCP Streamable HTTP specification versions.
	ProtocolVersion20251125 = "2025-11-25"
	ProtocolVersion20250618 = "2025-06-18"
	ProtocolVersion20250326 = "2025-03-26"

	// ProtocolVersion is the default latest MCP Streamable HTTP specification version advertised during initialize.
	ProtocolVersion = ProtocolVersion20251125

	// GatewayServerName identifies the Ogem MCP gateway in initialize responses.
	GatewayServerName = "ogem-mcp-gateway"

	// GatewayServerVersion identifies the gateway protocol implementation version.
	GatewayServerVersion = "1.0.0"

	// Standard JSON-RPC 2.0 and MCP gateway error codes.
	ErrCodeParseError       = -32700
	ErrCodeInvalidRequest   = -32600
	ErrCodeMethodNotFound   = -32601
	ErrCodeInvalidParams    = -32602
	ErrCodeInternalError    = -32603
	ErrCodeServerError      = -32000
	ErrCodeResourceNotFound = -32002
	ErrCodeForbidden        = -32003
)

// IsSupportedProtocolVersion reports whether version is a supported MCP Streamable HTTP protocol revision.
func IsSupportedProtocolVersion(version string) bool {
	switch version {
	case ProtocolVersion20251125, ProtocolVersion20250618, ProtocolVersion20250326:
		return true
	default:
		return false
	}
}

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
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
	Server       string          `json:"server,omitempty"`
}

// ToolsListResult is the payload for MCP tools/list responses and GET /v1/mcp/tools.
type ToolsListResult struct {
	Tools      []ToolDefinition `json:"tools"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

// ToolCallParams carries arguments for an MCP tools/call invocation.
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ContentItem represents a single content block returned by an MCP tool or prompt invocation.
type ContentItem struct {
	Type        string          `json:"type"`
	Text        string          `json:"text,omitempty"`
	Data        string          `json:"data,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	Resource    json.RawMessage `json:"resource,omitempty"`
	URI         string          `json:"uri,omitempty"`
	Name        string          `json:"name,omitempty"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

// ToolCallResult is the response payload for an MCP tools/call invocation.
type ToolCallResult struct {
	Content           []ContentItem   `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// ResourceDefinition describes a readable resource advertised by an upstream MCP server.
type ResourceDefinition struct {
	URI         string          `json:"uri"`
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
	Server      string          `json:"server,omitempty"`
}

// ResourcesListResult is the response payload for MCP resources/list.
type ResourcesListResult struct {
	Resources  []ResourceDefinition `json:"resources"`
	NextCursor string               `json:"nextCursor,omitempty"`
}

// ResourceTemplate describes a URI template advertised by an upstream MCP server.
type ResourceTemplate struct {
	URITemplate string          `json:"uriTemplate"`
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
	Server      string          `json:"server,omitempty"`
}

// ResourceTemplatesListResult is the response payload for MCP resources/templates/list.
type ResourceTemplatesListResult struct {
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	NextCursor        string             `json:"nextCursor,omitempty"`
}

// ResourceReadParams carries arguments for an MCP resources/read invocation.
type ResourceReadParams struct {
	URI string `json:"uri"`
}

// ResourceContent represents a single text or binary resource payload returned by resources/read.
type ResourceContent struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ResourceReadResult is the response payload for MCP resources/read.
type ResourceReadResult struct {
	Contents []ResourceContent `json:"contents"`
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
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
	Server      string           `json:"server,omitempty"`
}

// PromptsListResult is the response payload for MCP prompts/list.
type PromptsListResult struct {
	Prompts    []PromptDefinition `json:"prompts"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

// PromptGetParams carries arguments for an MCP prompts/get invocation.
type PromptGetParams struct {
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

// PromptMessage represents a single role-attributed message returned by prompts/get.
type PromptMessage struct {
	Role    string      `json:"role"`
	Content ContentItem `json:"content"`
}

// PromptGetResult is the response payload for MCP prompts/get.
type PromptGetResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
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

// ResourcesCapability declares MCP resource discovery and reading support.
type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}

// PromptsCapability declares MCP prompt template discovery and retrieval support.
type PromptsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// ServerCapabilities declares the MCP capabilities supported by the gateway.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
	Prompts   *PromptsCapability   `json:"prompts,omitempty"`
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
