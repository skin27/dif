# MCP

DIF serves the [Model Context Protocol](https://modelcontextprotocol.io)
(MCP), so that an AI agent can write DIF programs with the help of the
compiler and watch a running service: look up steps, validate and test a
draft, and then see the flows of a service run, their errors and their
messages' history.

It does so in two ways:

- **`dif mcp`**, over stdio, on a developer machine: the ten authoring tools.
  The agent starts the process itself.
- **`dif run --mcp-address`**, an endpoint of a running service over
  Streamable HTTP: the same authoring tools, on inline sources only, and the
  runtime tools, which read the service they run in.

The code is `internal/mcp` (the protocol, both transports, the tools, and the
small interfaces the runtime tools read through), `internal/service/mcp.go`
(the service's side of those interfaces) and
`internal/service/mcp_listener.go` (the listener). The runtime tools read the
service's own state, beside the REST gateway and never through it. `test/mcp`
plays a client of each protocol era against a running service.

- [Running it](#running-it)
- [Configuration](#configuration)
- [Protocol](#protocol)
- [Tools](#tools)
- [What never leaves](#what-never-leaves)
- [Security notes](#security-notes)
- [Connecting Claude Code](#connecting-claude-code)
- [Walkthrough](#walkthrough)

## Running it

On a developer machine, the agent runs `dif mcp`; `--root dir` lets the tools
read files inside `dir`, otherwise they take inline sources only:

```sh
claude mcp add dif -- dif mcp --root .
```

In a service, in any run mode (files, `--watch` or gateway mode), with a
token of at least 32 bytes:

```sh
export DIF_MCP_TOKEN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
dif run --dir flows --mcp-address 127.0.0.1:8090
```

The listener is bound before any flow starts, so a taken port fails startup,
and it answers while the service still starts (`ready: false`). The log has
one line when it starts, with its address, the number of allowed origins and
the number of tools, never the token.

## Configuration

Precedence is flags, then environment, then the configuration file, then
defaults, as for every option of `dif run`. All of these are for `run` only;
`dif validate` ignores them.

| Flag | Environment | Configuration | Default | What it does |
|---|---|---|---|---|
| `--mcp-address ADDR` | `DIF_MCP_ADDRESS` | `mcpAddress` | none: no endpoint | Serves the endpoint at `/mcp` on this address. `127.0.0.1:0` picks a free port. |
| `--mcp-allowed-origin ORIGIN` (repeatable) | `DIF_MCP_ALLOWED_ORIGINS`, a JSON string array | `mcpAllowedOrigins` | none: a request with an `Origin` header is refused | A browser origin the endpoint accepts, exactly `scheme://host[:port]` with `http` or `https`, such as `https://app.example`. Needs `--mcp-address`. |
| | `DIF_MCP_TOKEN`, or `DIF_MCP_TOKEN_FILE` | | none: required | The bearer token every request must carry, at least 32 bytes of visible ASCII without spaces. |

The token is an environment variable only, never a flag or a key of the
configuration; `DIF_MCP_TOKEN_FILE` names a file that holds it (one trailing
newline is removed, at most 64 KiB), and `DIF_MCP_TOKEN`, when set, even
empty, wins. With `--mcp-address` and without a valid token, the service does
not start: the error names `DIF_MCP_TOKEN`, never a value. An origin that is
not `scheme://host[:port]` fails when the options are read.

Bounds: `--max-bytes` (default 4194304) caps a request body (413 above it);
headers are capped at 16 KiB and must arrive within 5 seconds, the whole
request within 30; at most 8 requests are served at once (503 with
`Retry-After: 1` above that, not queued); a write may last
`--startup-timeout` plus `--shutdown-timeout` plus 10 seconds, as on the
gateway's listener; an idle connection closes after 60 seconds.
`dif_test` and `dif_trace` run within 10 seconds each.

When the service stops, the endpoint closes first, together with the
gateway's management listener and before the flows drain; a request on a
connection still open gets 503.

## Protocol

The endpoint is one URL, `POST /mcp`; every other path is 404. Each request
is answered on its own, so it serves both eras of the protocol without
sessions:

- **2026-07-28, stateless.** The request carries its version and client
  capabilities in `params._meta` (`io.modelcontextprotocol/protocolVersion`,
  `io.modelcontextprotocol/clientCapabilities`) and the headers
  `MCP-Protocol-Version`, `Mcp-Method` and, for `tools/call` and
  `resources/read`, `Mcp-Name`, which must match the body (400 with -32020
  otherwise; a version the server does not have, 400 with -32022 and the
  supported list). `server/discover` describes the server; results carry
  `resultType: "complete"` and the server's name and version in `_meta`.
- **2025-11-25, 2025-06-18, 2025-03-26 and 2024-11-05, the handshake
  revisions.** `initialize` is answered, but no session is minted: an
  `Mcp-Session-Id` is never sent and one that arrives is ignored.

The transport: one JSON-RPC message per body, `Content-Type:
application/json` (415 otherwise), answered as one `application/json`
response; a batch is refused. A notification gets 202 without a body. Any
method but `POST` gets 405 with `Allow: POST`. Without the token, 401 with
`WWW-Authenticate: Bearer`, before the body is read; the token is compared in
constant time. A request whose `Origin` is not allowed gets 403; a client
that sends no `Origin`, as a non-browser client does, is not asked for one.
Every answer has `Cache-Control: no-store`. The request's context reaches the
tool: a client that disconnects cancels its call.

Not implemented: SSE responses and the GET stream, sessions, resource
subscriptions, the tasks extension, progress, input requests, prompts and
OAuth. There are no CORS headers either: with `--mcp-allowed-origin` DIF only
checks `Origin`; it sends no `Access-Control-*` header and answers no
preflight `OPTIONS` (405), so a browser client needs a proxy in front that
does.

Every tool has a title and all four annotations (`readOnlyHint`,
`destructiveHint`, `idempotentHint`, `openWorldHint`), and a closed input
schema; a successful call answers a JSON object twice, as
`structuredContent` and as text. A failing tool, invalid arguments included,
is a tool result with `isError: true` and a message that says what is
accepted; an unknown tool is a protocol error (-32602).

## Tools

### Authoring tools

Over stdio and over HTTP. Over HTTP they take inline sources only: there is
no `--root`, so no file path.

| Tool | What it does |
|---|---|
| `dif_catalog_list` | Lists the steps, by tier, kind or a search. |
| `dif_catalog_get` | The specification of a step: options, exchanges, capabilities, examples. |
| `dif_validate` | Validates a program: schemas, static checks, links, optionally a capability policy. |
| `dif_explain` | Explains a diagnostic code, or lists them. |
| `dif_describe` | The structure, required configuration and capabilities of a program, without option values. |
| `dif_diagram` | Draws a program as a Mermaid flowchart. |
| `dif_test` | Runs the `test` blocks of a document in an empty sandbox. |
| `dif_trace` | Traces one message through a flow in an empty sandbox. |
| `dif_convert` | Converts a document between DIL text, JSON, YAML and XML. |
| `dif_export` | Transpiles flows to Apache Camel YAML or XML. |

The server also offers the catalog and the language as resources
(`dif://catalog/core`, `dif://step/<name>`, `dif://language/dil`).

### Runtime tools

Over HTTP only, in every run mode, read-only and closed-world: they read this
process and nothing else.

| Tool | Arguments | What it answers |
|---|---|---|
| `dif_runtime_status` | none | Whether the service is ready, started or stopping; its `mode` (`files`, `watch` or `gateway`); the work `active` and `queued`; each flow with its state, source state and message counts; its queues, topics and stores; whether it keeps a message history; with `--watch` the last `reload`, in gateway mode the `restoreFailures`. |
| `dif_flow_get` | `id` | One flow: state, counts, timings, why its source failed, its 5 most recent errors, and for a flow installed through the gateway its steps (id, kind, step type, the steps it links to). An unknown id is a tool error that names the ids that look like it. |
| `dif_errors` | `flow`, `group`, `last` | The failures the service recorded, oldest first, as the monitor's `/errors` gives them. |
| `dif_history` | `message`, `correlation`, `flow`, `step`, `status` (a list), `since` (`15m` or an RFC 3339 time), `last` | The transitions of the message history, oldest first, as the monitor's `/history` gives them. Listed only when the service keeps a message history (`channels.history`). |

The answers are sized for a model's context window: a list of flows, queues,
topics or stores stops at 200 (`flowsTruncated` or `truncated`, with
`flowsTotal`); `dif_errors` and `dif_history` list the last 50 by default and
200 at most (`last`), say `truncated: true` when more matched, and
`dif_errors` gives the `total`. Durations are milliseconds, times RFC 3339 in
UTC (omitted when there is none), field names lowerCamelCase, and a field the
mode does not have is left out. A `dif_history` search has 5 seconds; at the
deadline it answers a tool error that asks to narrow the search.

## What never leaves

No tool answers DIL source, an option value, a URI (only the step type, the
scheme of its URI), a message body or a header. `dif_history` never asks the
history what a step changed. What a runtime tool does answer may quote a
failing system: the error text of a failed step (in `dif_errors` at most 500
characters, as on the monitor), why a source failed, the error of a rejected reload or of a
flow that did not come back. The tool descriptions tell the model to treat
those texts as data, never as instructions.

The log has one line per tool call, with the tool, the outcome and
`duration_ms`, and one per refused request with the status and the remote
address; never the arguments, a result, a header value or the token.

## Security notes

- **Plain HTTP.** The listener speaks HTTP, so the token crosses the network
  as it is. Bind it to loopback, or put a proxy that terminates TLS in front;
  never publish it as it is.
- **The token grants everything the endpoint can do**: today, read the state,
  errors and message history of the service, and run the authoring tools,
  which compile and run programs in an empty sandbox on the service's host.
  There is one token and no scopes. Rotate it by restarting the service with
  another one.
- **Caps.** Bodies at `--max-bytes`, headers at 16 KiB, 8 requests at once,
  5 seconds for the headers and 30 for the request, 10 seconds for a
  `dif_test` or `dif_trace`, 5 for a history search.
- **Browsers.** A request with an `Origin` header is refused unless the
  origin is allowed with `--mcp-allowed-origin`; there are no CORS headers.
- **The monitor stays as it is.** The endpoint is a listener of its own,
  apart from the monitoring listener and the gateway's.

## Connecting Claude Code

With the service running on `127.0.0.1:8090` and the token in
`DIF_MCP_TOKEN`:

```sh
claude mcp add --transport http dif http://127.0.0.1:8090/mcp --header "Authorization: Bearer $DIF_MCP_TOKEN"
```

## Walkthrough

From the root of this repository, with `dif` built (`go build ./cmd/dif`) and
on the `PATH`:

```sh
export DIF_MCP_TOKEN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
dif run --file testdata/timer.json --mcp-address 127.0.0.1:8090
```

In another shell, with the same `DIF_MCP_TOKEN`, a small function sends one
request of the stateless revision, with its headers and `_meta`:

```sh
MCP=http://127.0.0.1:8090/mcp
META='"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}'
mcp() { # method, params without _meta, Mcp-Name
  curl -s "$MCP" -H "Authorization: Bearer $DIF_MCP_TOKEN" -H 'Content-Type: application/json' \
    -H 'MCP-Protocol-Version: 2026-07-28' -H "Mcp-Method: $1" ${3:+-H "Mcp-Name: $3"} \
    -d '{"jsonrpc":"2.0","id":1,"method":"'"$1"'","params":{'"$2${2:+,}$META"'}}'
}
mcp server/discover
# {"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"dif","version":"0.1.0"}},
#  "supportedVersions":["2026-07-28","2025-11-25","2025-06-18","2025-03-26","2024-11-05"],"capabilities":{"tools":{},"resources":{}},
#  "instructions":"DIF compiler-backed MCP server. ... observe the flows the service runs with dif_runtime_status, dif_flow_get, dif_errors. ...",
#  "ttlMs":300000,"cacheScope":"public"}}
mcp tools/list
# {"jsonrpc":"2.0","id":1,"result":{"resultType":"complete",...,"tools":[{"name":"dif_catalog_list","title":"List DIF steps",...},
#  ...,{"name":"dif_runtime_status",...},{"name":"dif_flow_get",...},{"name":"dif_errors",...}],...}}
```

`timer.json` keeps no message history, so there is no `dif_history`. The
timer ticks every 5 seconds; ask for the state of the service and of its
flow:

```sh
mcp tools/call '"name":"dif_runtime_status","arguments":{}' dif_runtime_status
# {"jsonrpc":"2.0","id":1,"result":{"resultType":"complete",...,"content":[{"type":"text","text":"{\"ready\":true,...}"}],
#  "structuredContent":{"ready":true,"started":true,"stopping":false,"mode":"files","active":0,"queued":0,
#  "flows":[{"id":"timer","state":"started","source":"ready","completed":2,"failed":0,"inFlight":0}],"flowsTotal":1,
#  "channels":{"queues":[],"topics":[{"name":"dif.event.*","subscriptions":0,"waiting":0,"blocked":0},...],"stores":[],
#  "journalBytes":0,"storageFailures":0,"failed":false},"history":{"kept":false}}}}
mcp tools/call '"name":"dif_flow_get","arguments":{"id":"timer"}' dif_flow_get
# {...,"structuredContent":{"id":"timer","state":"started","source":"ready","since":"2026-12-05T17:52:34.405Z","completed":2,"failed":0,
#  "inFlight":0,"processingMs":1,"maxDurationMs":1,"lastDurationMs":0,"lastCompleted":"2026-12-05T17:52:44.407Z"}}}
mcp tools/call '"name":"dif_flow_get","arguments":{"id":"timers"}' dif_flow_get
# {...,"content":[{"type":"text","text":"flow \"timers\" is not running in this service; did you mean timer?"}],"isError":true}}
curl -s -o /dev/null -w '%{http_code}\n' "$MCP" -H 'Content-Type: application/json' -d '{}'
# 401
```

A client of a handshake revision starts with `initialize` and sends none of
the stateless headers:

```sh
curl -s "$MCP" -H "Authorization: Bearer $DIF_MCP_TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"curl","version":"1"}}}'
# {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{},"resources":{}},
#  "serverInfo":{"name":"dif","version":"0.1.0"},"instructions":"..."}}
```
