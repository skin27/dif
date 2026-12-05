package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Request headers of the Streamable HTTP transport, in canonical form.
const (
	headerProtocolVersion = "Mcp-Protocol-Version"
	headerMethod          = "Mcp-Method"
	headerName            = "Mcp-Name"
)

// Markers of a base64-encoded Mcp-Name value.
const (
	base64Prefix = "=?base64?"
	base64Suffix = "?="
)

// httpStatus is the HTTP status of a JSON-RPC error answered in era e.
//
// Refusals of the message itself are 400 in both eras: a parse error, an
// invalid request, a header mismatch, a missing client capability and an
// unsupported version. In the stateless era an unknown method is 404, invalid
// params (a missing _meta field among them) 400 and an internal error 500,
// as the 2026-07-28 transport asks. In the handshake era every other error is
// 200: the transport of those revisions names no status for it, and its
// clients read a JSON-RPC error from a 200 response, not from a failed one.
func httpStatus(e era, code int) int {
	switch code {
	case CodeParseError, CodeInvalidRequest, CodeHeaderMismatch,
		CodeMissingRequiredClientCapability, CodeUnsupportedProtocolVersion:
		return http.StatusBadRequest
	}
	if e != eraStateless {
		return http.StatusOK
	}
	switch code {
	case CodeMethodNotFound:
		return http.StatusNotFound
	case CodeInvalidParams:
		return http.StatusBadRequest
	case CodeInternalError:
		return http.StatusInternalServerError
	}
	return http.StatusOK
}

// httpRequestEra decides the era of one message as Server.Handle will. A
// notification and `initialize` are served in the handshake era; a protocol
// version header they carry must still be one the server supports.
func httpRequestEra(req *Request, info RequestInfo) (era, *RPCError) {
	if req.isNotification() || req.Method == methodInitialize {
		v := info.ProtocolVersion
		if v != "" && !slices.Contains(SupportedProtocolVersions(), v) {
			return 0, &RPCError{
				Code:    CodeUnsupportedProtocolVersion,
				Message: "unsupported protocol version",
				Data:    UnsupportedVersionData{Supported: SupportedProtocolVersions(), Requested: v},
			}
		}
		return eraHandshake, nil
	}
	return resolveEra(req, info)
}

// checkHeaders validates the request headers against the body. In the
// stateless era a request must carry MCP-Protocol-Version, Mcp-Method and,
// for the methods that name a target, Mcp-Name. In either era a header that
// is present must match the body. The error never quotes a header value.
func checkHeaders(h http.Header, req *Request, e era) *RPCError {
	required := e == eraStateless && !req.isNotification()
	for _, name := range []string{headerProtocolVersion, headerMethod, headerName} {
		if len(h.Values(name)) > 1 {
			return headerMismatch("the %s header is repeated", name)
		}
	}
	if required && h.Get(headerProtocolVersion) == "" {
		return headerMismatch("missing the MCP-Protocol-Version header")
	}

	switch method := h.Get(headerMethod); {
	case method == "" && required:
		return headerMismatch("missing the Mcp-Method header")
	case method != "" && method != req.Method:
		return headerMismatch("the Mcp-Method header does not match the method of the body")
	}

	field := nameField(req.Method)
	if field == "" {
		return nil
	}
	raw := h.Get(headerName)
	if raw == "" {
		if required {
			return headerMismatch("missing the Mcp-Name header")
		}
		return nil
	}
	name, ok := decodeHeaderValue(raw)
	if !ok {
		return headerMismatch("the Mcp-Name header is malformed")
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return nil // Handle answers the malformed params.
	}
	var bodyName string
	if err := json.Unmarshal(params[field], &bodyName); err != nil || bodyName != name {
		return headerMismatch("the Mcp-Name header does not match params.%s", field)
	}
	return nil
}

// nameField is the params field Mcp-Name mirrors for method, or "".
func nameField(method string) string {
	switch method {
	case methodToolsCall, "prompts/get":
		return "name"
	case methodResourcesRead:
		return "uri"
	}
	return ""
}

// decodeHeaderValue returns the value an Mcp-Name header carries: plain
// visible ASCII, or UTF-8 in the `=?base64?...?=` form.
func decodeHeaderValue(v string) (string, bool) {
	if strings.HasPrefix(v, base64Prefix) && strings.HasSuffix(v, base64Suffix) && len(v) >= len(base64Prefix)+len(base64Suffix) {
		b, err := base64.StdEncoding.DecodeString(v[len(base64Prefix) : len(v)-len(base64Suffix)])
		if err != nil || !utf8.Valid(b) {
			return "", false
		}
		return string(b), true
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < 0x20 || c > 0x7e) && c != '\t' {
			return "", false
		}
	}
	return v, true
}

func headerMismatch(format string, args ...any) *RPCError {
	return &RPCError{Code: CodeHeaderMismatch, Message: "header mismatch: " + fmt.Sprintf(format, args...)}
}

// serveMessage decodes one JSON-RPC message, validates its headers and
// answers it through Server.Handle.
func (h *httpHandler) serveMessage(w http.ResponseWriter, r *http.Request, body []byte) {
	req, rpcErr := decodeHTTPMessage(body)
	if rpcErr != nil {
		h.writeError(w, r, nil, rpcErr)
		return
	}
	start := time.Now()
	info := RequestInfo{ProtocolVersion: r.Header.Get(headerProtocolVersion)}
	e, rpcErr := httpRequestEra(req, info)
	if rpcErr == nil {
		rpcErr = checkHeaders(r.Header, req, e)
	}
	if rpcErr != nil {
		// The era could not be decided or the headers disagree with the body:
		// both are refusals of the transport, answered as the stateless
		// revision answers them.
		if isToolCall(req) {
			h.logToolCall(r, req, Response{Error: rpcErr}, time.Since(start))
		}
		h.writeError(w, r, req.ID, rpcErr)
		return
	}

	resp, reply := h.server.Handle(r.Context(), req, info)
	if isToolCall(req) {
		h.logToolCall(r, req, resp, time.Since(start))
	}
	if !reply {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	status := http.StatusOK
	if resp.Error != nil {
		status = httpStatus(e, resp.Error.Code)
	}
	h.writeJSON(w, r, status, resp)
}

// decodeHTTPMessage decodes a body that must hold exactly one JSON-RPC
// request or notification.
func decodeHTTPMessage(body []byte) (*Request, *RPCError) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, &RPCError{Code: CodeParseError, Message: "parse error: empty body"}
	}
	if !json.Valid(trimmed) {
		return nil, &RPCError{Code: CodeParseError, Message: "parse error: the body is not valid JSON"}
	}
	switch trimmed[0] {
	case '{':
	case '[':
		return nil, &RPCError{Code: CodeInvalidRequest, Message: "invalid request: batches are not supported; send one message per POST"}
	default:
		return nil, &RPCError{Code: CodeInvalidRequest, Message: "invalid request: the body must be a JSON-RPC object"}
	}
	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return nil, &RPCError{Code: CodeInvalidRequest, Message: "invalid request: " + err.Error()}
	}
	if req.isNotification() && (req.JSONRPC != JSONRPCVersion || req.Method == "") {
		return nil, &RPCError{Code: CodeInvalidRequest, Message: "invalid JSON-RPC 2.0 notification"}
	}
	return &req, nil
}

// writeError answers a message the handler refuses after reading it, as a
// JSON-RPC error. Every such refusal is one the stateless revision names, so
// it takes that revision's status in either era. id is nil when the message
// has none or could not be read.
func (h *httpHandler) writeError(w http.ResponseWriter, r *http.Request, id json.RawMessage, rpcErr *RPCError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	status := httpStatus(eraStateless, rpcErr.Code)
	h.log.Debug("mcp request refused",
		slog.Int("status", status), slog.Int("code", rpcErr.Code), slog.String("remote", r.RemoteAddr))
	h.writeJSON(w, r, status, Response{JSONRPC: JSONRPCVersion, ID: id, Error: rpcErr})
}

// writeJSON writes resp with status. It encodes before writing, so a failed
// encoding is answered 500 rather than as a truncated body.
func (h *httpHandler) writeJSON(w http.ResponseWriter, r *http.Request, status int, resp Response) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(resp); err != nil {
		h.log.Error("mcp encode response", slog.String("error", err.Error()))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(buf.Bytes()); err != nil {
		h.log.Debug("mcp write response", slog.String("error", err.Error()), slog.String("remote", r.RemoteAddr))
	}
}

// isToolCall reports whether req is a tools/call request (not a notification).
func isToolCall(req *Request) bool {
	return req.Method == methodToolsCall && !req.isNotification()
}

// logToolCall logs one tools/call: the tool, if it is registered, its outcome
// and duration. Never its arguments or result.
func (h *httpHandler) logToolCall(r *http.Request, req *Request, resp Response, d time.Duration) {
	tool := "unknown"
	var params struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(req.Params, &params) == nil {
		if _, ok := h.server.tools.lookup(params.Name); ok {
			tool = params.Name
		}
	}
	outcome := "ok"
	if resp.Error != nil {
		outcome = "protocol_error"
	} else if res, ok := resp.Result.(ToolCallResult); ok && res.IsError {
		outcome = "tool_error"
	}
	h.log.LogAttrs(r.Context(), slog.LevelInfo, "mcp tool call",
		slog.String("tool", tool), slog.String("outcome", outcome), slog.Int64("duration_ms", d.Milliseconds()))
}
