// Package mcp implements a pure-stdlib Model Context Protocol (MCP) server,
// exposing DIF's step catalog, compiler, static checker, capability auditor,
// hermetic test runner, and tracer to AI coding assistants.
//
// The server answers each JSON-RPC message on its own (Server.Handle), so it
// is independent of the transport: Serve reads newline-delimited messages from
// stdio, and any other transport can call Handle per message. It is dual-era:
// a request whose params._meta names the stateless revision 2026-07-28 is
// served statelessly, and the handshake revisions 2025-11-25, 2025-06-18,
// 2025-03-26 and 2024-11-05 are served through `initialize` as before. It
// never mints a session.
package mcp

import (
	"encoding/json"
	"slices"
)

const (
	// JSONRPCVersion is the JSON-RPC version spoken by MCP.
	JSONRPCVersion = "2.0"

	// StatelessProtocolVersion is the stateless MCP revision: no handshake, the
	// version and client capabilities travel in params._meta of every request.
	StatelessProtocolVersion = "2026-07-28"

	// DefaultProtocolVersion is the handshake revision `initialize` answers with
	// when the client asks for a version this server cannot serve through a
	// handshake; the specification asks for the latest such version.
	DefaultProtocolVersion = "2025-11-25"
)

// SupportedProtocolVersions returns the MCP revisions this server supports,
// newest first: the stateless revision, then the handshake revisions served
// through `initialize`. The caller owns the returned slice.
func SupportedProtocolVersions() []string {
	return []string{StatelessProtocolVersion, DefaultProtocolVersion, "2025-06-18", "2025-03-26", "2024-11-05"}
}

// isHandshakeVersion reports whether v is a revision served through
// `initialize`.
func isHandshakeVersion(v string) bool {
	return v != StatelessProtocolVersion && slices.Contains(SupportedProtocolVersions(), v)
}

// JSON-RPC 2.0 and MCP error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603

	// CodeResourceNotFound is the resource-not-found code of the handshake
	// revisions. The stateless revision answers CodeInvalidParams instead.
	CodeResourceNotFound = -32002

	// CodeHeaderMismatch: the transport's headers do not match the body.
	CodeHeaderMismatch = -32020
	// CodeMissingRequiredClientCapability: the request needs a client
	// capability its _meta does not declare.
	CodeMissingRequiredClientCapability = -32021
	// CodeUnsupportedProtocolVersion: the request names a revision this server
	// does not implement; data lists the supported ones.
	CodeUnsupportedProtocolVersion = -32022
)

// Reserved _meta keys of the stateless revision.
const (
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

// Request is a JSON-RPC 2.0 request or notification message.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// isNotification reports whether the request omits an id and therefore expects
// no JSON-RPC response.
func (r *Request) isNotification() bool {
	return len(r.ID) == 0
}

// Response is a JSON-RPC 2.0 response message.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// UnsupportedVersionData is the data of a CodeUnsupportedProtocolVersion error.
type UnsupportedVersionData struct {
	Supported []string `json:"supported"`
	Requested string   `json:"requested"`
}

// Implementation identifies an MCP client or server.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeParams are the parameters of the MCP `initialize` request.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
	ClientInfo      Implementation `json:"clientInfo,omitempty"`
}

// ToolsCapability advertises MCP tool support.
type ToolsCapability struct{}

// ResourcesCapability advertises MCP resource support.
type ResourcesCapability struct{}

// ServerCapabilities describes what capabilities the MCP server provides.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
}

// InitializeResult is the result of the MCP `initialize` request.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// ResultBase holds the fields the stateless revision adds to every result. A
// result of a handshake revision leaves them empty, so they are not sent.
type ResultBase struct {
	ResultType string      `json:"resultType,omitempty"`
	Meta       *ResultMeta `json:"_meta,omitempty"`
}

// ResultMeta is the _meta of a result in the stateless revision.
type ResultMeta struct {
	ServerInfo *Implementation `json:"io.modelcontextprotocol/serverInfo,omitempty"`
}

// CacheHints are the caching fields the stateless revision requires on
// discover, list and read results.
type CacheHints struct {
	TTLMs      *int64 `json:"ttlMs,omitempty"`
	CacheScope string `json:"cacheScope,omitempty"`
}

// DiscoverResult is the result of the stateless `server/discover` request.
type DiscoverResult struct {
	ResultBase
	SupportedVersions []string           `json:"supportedVersions"`
	Capabilities      ServerCapabilities `json:"capabilities"`
	Instructions      string             `json:"instructions,omitempty"`
	CacheHints
}

// ToolAnnotations are hints about a tool's behavior. All four hints are always
// sent, because the specification's defaults (not read-only, destructive,
// not idempotent, open world) describe none of DIF's authoring tools.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// Tool describes an MCP tool exposed via `tools/list`.
type Tool struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolsListResult is the result of `tools/list`.
type ToolsListResult struct {
	ResultBase
	Tools []Tool `json:"tools"`
	CacheHints
}

// ToolCallParams are the parameters of `tools/call`.
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ContentBlock is a single content item in a tool call result.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolCallResult is the result of `tools/call`. A successful call carries its
// JSON answer twice: as StructuredContent and, for clients that read only
// content, serialized in a text block. A failed call (IsError) carries its
// error text only, unless its answer is needed to act on the failure, as for
// an install that did not pass; then it carries that answer twice too.
type ToolCallResult struct {
	ResultBase
	Content           []ContentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// Resource describes a readable MCP resource in `resources/list`.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceTemplate describes a parameterized MCP resource URI template.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourcesListResult is the result of `resources/list`.
type ResourcesListResult struct {
	ResultBase
	Resources []Resource `json:"resources"`
	CacheHints
}

// ResourceTemplatesListResult is the result of `resources/templates/list`.
type ResourceTemplatesListResult struct {
	ResultBase
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	CacheHints
}

// ResourceReadParams are the parameters of `resources/read`.
type ResourceReadParams struct {
	URI string `json:"uri"`
}

// ResourceContents holds the text payload of a read resource.
type ResourceContents struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text"`
}

// ResourceReadResult is the result of `resources/read`.
type ResourceReadResult struct {
	ResultBase
	Contents []ResourceContents `json:"contents"`
	CacheHints
}

func negotiateProtocolVersion(requested string) string {
	if isHandshakeVersion(requested) {
		return requested
	}
	return DefaultProtocolVersion
}
