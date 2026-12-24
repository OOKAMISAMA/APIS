package mcp

import "encoding/json"

// JSON-RPC 2.0 protocol constants and standard error codes.
const (
	JSONRPCVersion = "2.0"

	// PreferredProtocolVersion is the primary MCP Streamable HTTP protocol version.
	PreferredProtocolVersion = "2025-03-26"
	// LegacyProtocolVersion is supported for backward-compatible MCP clients.
	LegacyProtocolVersion = "2024-11-05"

	ServerName = "apis-mcp"

	ErrCodeParseError     = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternalError  = -32603
)

// Machine-readable business/policy error codes shared across MCP structured
// error payloads and Headless REST responses.
const (
	CodeReadonlyToolMutationDenied = "READONLY_TOOL_MUTATION_DENIED"
	CodeRiskCeilingExceeded        = "RISK_CEILING_EXCEEDED"
	CodeRedlineBlocked             = "REDLINE_BLOCKED"
	CodeMalformedCommandBlocked    = "MALFORMED_COMMAND_BLOCKED"
	CodeScopeForbidden             = "SCOPE_FORBIDDEN"
	CodeCapabilityForbidden        = "CAPABILITY_FORBIDDEN"
	CodeIdempotencyConflict        = "IDEMPOTENCY_CONFLICT"
	CodeNotFound                   = "NOT_FOUND"
	CodeSkillNotFound              = "SKILL_NOT_FOUND"
	CodeTriageNotFound             = "TRIAGE_NOT_FOUND"
	CodeConcurrencyLimitExceeded   = "CONCURRENCY_LIMIT_EXCEEDED"
	CodeNoDefaultLLMProvider       = "NO_DEFAULT_LLM_PROVIDER"
	CodeConflict                   = "CONFLICT"
	CodeInvalidRequest             = "INVALID_REQUEST"
	CodeServiceTokenRevoked        = "SERVICE_TOKEN_REVOKED"
	CodeServiceTokenExpired        = "SERVICE_TOKEN_EXPIRED"
	CodeDispatchFailed             = "DISPATCH_FAILED"
	CodeServiceUnavailable         = "SERVICE_UNAVAILABLE"
)

// JSONRPCRequest represents a single JSON-RPC 2.0 request or notification.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse represents a single JSON-RPC 2.0 response envelope.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError represents a JSON-RPC 2.0 protocol-level error object.
type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// InitializeParams holds the optional parameters of an MCP initialize request.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion,omitempty"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
	ClientInfo      *ClientInfo    `json:"clientInfo,omitempty"`
}

// ClientInfo describes the connecting MCP client.
type ClientInfo struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

// ServerInfo describes the APIS MCP server.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolsCapability declares MCP tools server capabilities.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

// ServerCapabilities declares supported MCP server capabilities.
type ServerCapabilities struct {
	Tools ToolsCapability `json:"tools"`
}

// InitializeResult is returned by the MCP initialize method.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      ServerInfo         `json:"serverInfo"`
}

// ToolDefinition describes one MCP tool in tools/list output.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolsListResult is returned by tools/list.
type ToolsListResult struct {
	Tools []ToolDefinition `json:"tools"`
}

// CallToolParams holds the parameters for tools/call.
type CallToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ToolContent represents a content block in tools/call responses.
type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is returned by tools/call.
type CallToolResult struct {
	Content           []ToolContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError,omitempty"`
}

// ToolErrorPayload is the sanitized structured payload returned when a tool
// invocation is rejected by policy, scope, capability, or runtime rules.
type ToolErrorPayload struct {
	ErrorCode   string `json:"error_code"`
	Message     string `json:"message"`
	Hint        string `json:"hint,omitempty"`
	ExecID      string `json:"exec_id,omitempty"`
	TriageID    string `json:"triage_id,omitempty"`
	Status      string `json:"status,omitempty"`
	RiskLevel   string `json:"risk_level,omitempty"`
	GuardRule   string `json:"guard_rule,omitempty"`
	GuardReason string `json:"guard_reason,omitempty"`
}
