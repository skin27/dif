package mcp

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"time"
)

// era is the protocol family one request is served under. It is decided per
// request, never remembered between requests.
type era int

const (
	// eraHandshake covers the revisions negotiated through `initialize`.
	// Results carry no resultType; resource not found is CodeResourceNotFound.
	eraHandshake era = iota
	// eraStateless is the 2026-07-28 revision. Results carry resultType and the
	// server's identity; resource not found is CodeInvalidParams.
	eraStateless
)

const (
	// serverName is reported as the name of this server.
	serverName = "dif"

	// cacheTTL is how long a client may keep a discover, list or read result.
	// They change only when the server restarts with another configuration.
	cacheTTL = 5 * time.Minute

	// resultTypeComplete marks an ordinary, final result.
	resultTypeComplete = "complete"
)

// RequestInfo carries what a transport knows about one request beyond its
// JSON-RPC body. The zero value describes a request read from stdio.
type RequestInfo struct {
	// ProtocolVersion is the revision the transport declared outside the body,
	// such as the MCP-Protocol-Version header of Streamable HTTP; empty when
	// the transport declares none. It decides the era of a request whose _meta
	// names no version. A request whose _meta names another version is refused
	// with CodeHeaderMismatch.
	ProtocolVersion string
}

// requestMeta holds the per-request fields of the stateless revision.
type requestMeta struct {
	ProtocolVersion    string          `json:"io.modelcontextprotocol/protocolVersion"`
	ClientCapabilities json.RawMessage `json:"io.modelcontextprotocol/clientCapabilities"`
}

// resolveEra decides the era of one request, other than `initialize`, from
// the _meta of its params and the version its transport declared:
//
//   - a stateless version needs both required _meta fields;
//   - a handshake version, or no version and no stateless _meta at all (a
//     client that has run `initialize`), is served in the handshake era;
//   - an unknown version is refused with CodeUnsupportedProtocolVersion.
func resolveEra(req *Request, info RequestInfo) (era, *RPCError) {
	var params struct {
		Meta *requestMeta `json:"_meta"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return 0, invalidParams(fmt.Sprintf("invalid %s params: %v", req.Method, err))
		}
	}
	var bodyVersion string
	var hasCapabilities bool
	if m := params.Meta; m != nil {
		bodyVersion = m.ProtocolVersion
		caps := bytes.TrimSpace(m.ClientCapabilities)
		hasCapabilities = len(caps) > 0 && !bytes.Equal(caps, []byte("null"))
	}
	if info.ProtocolVersion != "" && bodyVersion != "" && info.ProtocolVersion != bodyVersion {
		return 0, &RPCError{
			Code:    CodeHeaderMismatch,
			Message: fmt.Sprintf("header mismatch: the transport declares protocol version %q, _meta %s is %q", info.ProtocolVersion, metaProtocolVersion, bodyVersion),
		}
	}

	version := cmp.Or(bodyVersion, info.ProtocolVersion)
	switch {
	case version == "":
		if hasCapabilities || req.Method == methodDiscover {
			return 0, invalidParams("missing _meta " + metaProtocolVersion)
		}
		return eraHandshake, nil
	case version == StatelessProtocolVersion:
		if bodyVersion == "" {
			return 0, invalidParams("missing _meta " + metaProtocolVersion)
		}
		if !hasCapabilities {
			return 0, invalidParams("missing _meta " + metaClientCapabilities)
		}
		return eraStateless, nil
	case isHandshakeVersion(version):
		return eraHandshake, nil
	default:
		return 0, &RPCError{
			Code:    CodeUnsupportedProtocolVersion,
			Message: "unsupported protocol version",
			Data:    UnsupportedVersionData{Supported: SupportedProtocolVersions(), Requested: version},
		}
	}
}

// resourceNotFoundCode is the error code for a resource that does not exist.
func (e era) resourceNotFoundCode() int {
	if e == eraStateless {
		return CodeInvalidParams
	}
	return CodeResourceNotFound
}

// resultBase returns the fields every result of era e carries.
func (s *Server) resultBase(e era) ResultBase {
	if e != eraStateless {
		return ResultBase{}
	}
	return ResultBase{
		ResultType: resultTypeComplete,
		Meta:       &ResultMeta{ServerInfo: &Implementation{Name: serverName, Version: s.version}},
	}
}

// cacheHints returns the caching fields of a discover, list or read result.
func cacheHints(e era) CacheHints {
	if e != eraStateless {
		return CacheHints{}
	}
	ttl := cacheTTL.Milliseconds()
	return CacheHints{TTLMs: &ttl, CacheScope: "public"}
}

func invalidParams(msg string) *RPCError {
	return &RPCError{Code: CodeInvalidParams, Message: msg}
}
