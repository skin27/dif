# MCP

DIF serves the [Model Context Protocol](https://modelcontextprotocol.io)
(MCP), so that an AI agent can write DIF programs with the help of the
compiler and operate a running service: look up steps, validate and test a
draft, install it in a gateway, and then see the flows of a service run,
their errors and their messages' history, and pause, stop, restart or
uninstall them.

It does so in two ways:

- **`dif mcp`**, over stdio, on a developer machine: the ten authoring tools.
  The agent starts the process itself.
- **`dif run --mcp-address`**, an endpoint of a running service over
  Streamable HTTP: the same authoring tools, on inline sources only; the
  runtime tools, which read the service they run in; and in gateway mode the
  operate tools, which install, control and uninstall its flows.

The code is `internal/mcp` (the protocol, both transports, the tools, and the
small interfaces the runtime and operate tools go through),
`internal/service/mcp.go` and `internal/service/mcp_operate.go` (the
service's side of those interfaces) and `internal/service/mcp_listener.go`
(the listener). The runtime and operate tools call the service's own core,
the same the REST gateway calls, beside the gateway and never through it.
`test/mcp` plays a client of each protocol era against a running service.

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

In gateway mode the endpoint also installs, controls and uninstalls flows,
unless `--mcp-read-only`:

```sh
dif run --gateway-address 127.0.0.1:8088 --install-dir installed --mcp-address 127.0.0.1:8090
```

The listener is bound before any flow starts, so a taken port fails startup,
and it answers while the service still starts (`ready: false`). The log has
one line when it starts, with its address, the number of allowed origins and
the number of tools, never the token, and one that says whether the endpoint
operates flows or is read-only, and why (`--mcp-read-only`, or not a
gateway).

## Configuration

Precedence is flags, then environment, then the configuration file, then
defaults, as for every option of `dif run`. All of these are for `run` only;
`dif validate` ignores them.

| Flag | Environment | Configuration | Default | What it does |
|---|---|---|---|---|
| `--mcp-address ADDR` | `DIF_MCP_ADDRESS` | `mcpAddress` | none: no endpoint | Serves the endpoint at `/mcp` on this address. `127.0.0.1:0` picks a free port. |
| `--mcp-allowed-origin ORIGIN` (repeatable) | `DIF_MCP_ALLOWED_ORIGINS`, a JSON string array | `mcpAllowedOrigins` | none: a request with an `Origin` header is refused | A browser origin the endpoint accepts, exactly `scheme://host[:port]` with `http` or `https`, such as `https://app.example`. Needs `--mcp-address`. |
| `--mcp-read-only` | `DIF_MCP_READ_ONLY` (`true` or `false`) | `mcpReadOnly` | `false` | Leaves the operate tools out, so that the endpoint only reads, also in gateway mode. Needs `--mcp-address`. In file and `--watch` mode the endpoint is read-only anyway. |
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
`Retry-After: 1` above that, not queued); a write may last as long as the
slowest install, twice `--startup-timeout` plus 75 seconds (the longest
`stopTimeoutMs`, the wait for a stop and a margin); an idle connection closes
after 60 seconds.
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
accepted; an unknown tool is a protocol error (-32602), and so is a call of
an operate tool on an endpoint that does not have it. One failure carries a
JSON answer too, as `structuredContent` and as text: an install that did not
pass, whose answer the model needs to fix its document.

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

### Operate tools

Over HTTP, in gateway mode only, and not with `--mcp-read-only`. In file and
`--watch` mode there are none: a flow of a file program changes by changing
its file. They call the same core as the gateway's REST calls
(`POST .../install`, `GET .../start`, `.../stop`, `.../restart`, `.../pause`,
`.../resume`, `DELETE .../uninstall`), so an install through MCP is the same
install, with the same guarantees, the same capability policy and the same
install directory.

| Tool | Arguments | What it changes | Answer |
|---|---|---|---|
| `dif_flow_install` | `id`; `source`, one DIL document (`.dil` text, DIL JSON, YAML or XML, inline) with exactly one flow, whose id is `id`; `stopTimeoutMs` | Builds the flow, stops the version installed under `id` and starts the new one; with `--install-dir` it is kept and comes back at a restart. | `id`, `name`, `state` and `steps` (id, kind, step type, the steps it links to, as `dif_flow_get` gives them), and `warnings`, such as a flowlink target not installed yet. |
| `dif_flow_control` | `id`; `action`: `start`, `stop`, `restart`, `pause` or `resume`; `stopTimeoutMs` (for `stop` and `restart`) | `start` starts a stopped flow and resumes a paused one; `stop` stops it and it stays installed; `restart` is a stop and then a start; `pause` takes no new messages and lets those in progress complete; `resume` takes them again. | `id`, `action` and the flow's `state` afterwards: `started`, `paused` or `stopped`. |
| `dif_flow_uninstall` | `id`; `stopTimeoutMs` | Stops the flow and forgets it, also in the install directory. | `id`, `uninstalled: true`, and `warnings` when something did not go to plan after it was uninstalled: its views did not stop, or the install directory still holds it, so that it returns at the next restart. |

`stopTimeoutMs` is how long a flow gets to stop gracefully before what it
still does is cancelled: 3000 by default, 0 to 60000 (a flow always gets at
least 100 milliseconds); outside that range the call is a tool error that
says so. The stop of the installed version by an install, a `stop`, a
`restart` and an uninstall all interrupt what the flow is doing once the
timeout has passed.

An install keeps the installed version running until the new one is built:
when the document does not resolve (parse, validate, hold the one flow of the
id), is not permitted by the service's capability policy (`--sandbox`,
`--allow-*`, `permissions`) or cannot be built, nothing changes. Once built,
the installed version is stopped; when the new one then does not start, or the
install directory cannot keep it, nothing is installed under the id any more.
A failed install is a tool error (`isError: true`) whose answer says so, here
for a `log` step with an option it does not have:

```json
{"id":"ticker","error":"static validation failed: flow ticker: integration \"\": flow ticker: step out: log: unknown option level",
 "stage":"resolve",
 "diagnostics":[{"flow":"ticker","step":"out","severity":"error","code":"unknown-option","message":"log: unknown option level",
   "file":"flow ticker","line":1,"col":50,"length":5,"option":"level"}],
 "installedNow":"Nothing changed: the version installed before still runs under \"ticker\" (started)."}
```

`stage` is `resolve`, `policy`, `load`, `stop`, `start` or `store`;
`diagnostics` are those of `dif_validate`, field for field (at most 200,
`diagnosticsTruncated` when cut), and may be empty when the error names the
problem itself; `step` is the failing step when no diagnostic names it, such
as the source of a flow that did not start; `warnings` are those of the
install; `installedNow` is one sentence on what is installed under the id
now.

A call on an id nothing is installed under is a tool error that names the
installed ids that look like it; an action the flow's state does not allow is
a tool error with the engine's reason, such as `cannot pause: flow is
stopped`; while the service stops, every operate call is a tool error that
says so. An install or an uninstall runs on the lifetime of the service, as
on the REST gateway: a client that disconnects does not abort it. Operations
on one id are serialized; those on different ids run side by side.

The annotations are hints a host uses to decide what to confirm with its
user, chosen for the worst case of each tool:

| Tool | `readOnlyHint` | `destructiveHint` | `idempotentHint` | `openWorldHint` |
|---|---|---|---|---|
| `dif_flow_install` | false | true: it replaces and stops the installed version | false: installing the same document again restarts the flow | true: the flow it starts talks to the systems its steps name |
| `dif_flow_control` | false | true: a stop or restart cancels what the flow still does after the timeout | false: a restart interrupts the flow every time | true: a start, restart or resume lets the flow reach those systems again |
| `dif_flow_uninstall` | false | true: it stops and deletes the flow | true: a second call finds nothing and changes nothing | false: it reaches nothing but this process and its install directory |

When the operate tools are there, the instructions of the server describe
the loop, and otherwise they do not mention it: discover the steps, write one
flow, validate it with `dif_validate` and test it with `dif_test` (expected
before every install), install it, observe it with the runtime tools, and
control or uninstall it, confirming each change with the user.

## What never leaves

No tool answers DIL source, an option value, a URI (only the step type, the
scheme of its URI), a message body or a header; `dif_flow_install` takes a
document in and answers only the ids, kinds and types of its steps and, when
it fails, the diagnostics of the document it was given. `dif_history` never asks the
history what a step changed. What a runtime tool does answer may quote a
failing system: the error text of a failed step (in `dif_errors` at most 500
characters, as on the monitor), why a source failed, the error of a rejected reload or of a
flow that did not come back. The tool descriptions tell the model to treat
those texts as data, never as instructions.

The log has one line per tool call, with the tool, the outcome and
`duration_ms`, and one per refused request with the status and the remote
address; never the arguments, a result, a header value or the token. Every
call of an operate tool also has an audit line, `mcp flow call`, as the
gateway's calls have `gateway flow call`: `via=mcp`, the `action` (`install`,
`start`, `stop`, `restart`, `pause`, `resume` or `uninstall`), the `flow` id
(cut at 100 characters), the `outcome` (`ok`, `partial`, `failed`,
`not_installed` or `stopping`), the `stage` of a failed install and
`duration_ms`; never the document, a diagnostic, a step URI or an option.

## Security notes

- **Plain HTTP.** The listener speaks HTTP, so the token crosses the network
  as it is. Bind it to loopback, or put a proxy that terminates TLS in front;
  never publish it as it is.
- **The token grants everything the endpoint can do**: read the state,
  errors and message history of the service; run the authoring tools, which
  compile and run programs in an empty sandbox on the service's host; and in
  gateway mode install, control and uninstall flows, which then run with what
  the service's capability policy permits. There is one token and no scopes.
  For an agent that should only observe a gateway, start it with
  `--mcp-read-only`. Rotate the token by restarting the service with another
  one.
- **Limit what an install can do.** An installed flow can do what the
  service's policy grants: run a gateway with `--sandbox` and the `--allow-*`
  flags (or `permissions`), so that an agent cannot install a flow that
  reaches more than it should. A host should confirm every install, control
  action and uninstall with its user; the annotations and descriptions of the
  operate tools say so.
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

### Operating a gateway

Stop that service and start a gateway with the same token; it starts without
flows:

```sh
dif run --gateway-address 127.0.0.1:8088 --mcp-address 127.0.0.1:8090
# ... level=INFO msg="mcp endpoint installs, controls and uninstalls flows"
# ... level=INFO msg="mcp listener started" address=127.0.0.1:8090 allowed_origins=0 tools=16
```

`tools/list` now also has the three operate tools. Validate a draft, then
install it:

```sh
SRC='flow ticker { timer:t(period: 5000) as in -> log as out }'
mcp tools/call '"name":"dif_validate","arguments":{"source":"'"$SRC"'"}' dif_validate
# {...,"structuredContent":{"valid":true,"diagnostics":[],"capabilities":[]}}}
mcp tools/call '"name":"dif_flow_install","arguments":{"id":"ticker","source":"'"$SRC"'"}' dif_flow_install
# {...,"structuredContent":{"id":"ticker","state":"started","steps":[{"id":"in","kind":"source","step":"timer","links":["out"]},
#  {"id":"out","kind":"sink","step":"log"}]}}}
mcp tools/call '"name":"dif_runtime_status","arguments":{}' dif_runtime_status
# {...,"structuredContent":{"ready":true,"started":true,"stopping":false,"mode":"gateway","active":0,"queued":0,
#  "flows":[{"id":"ticker","state":"started","source":"ready","completed":0,"failed":0,"inFlight":0}],"flowsTotal":1,...}}}
```

Pause and resume it; an action its state does not allow is refused:

```sh
mcp tools/call '"name":"dif_flow_control","arguments":{"id":"ticker","action":"pause"}' dif_flow_control
# {...,"structuredContent":{"id":"ticker","action":"pause","state":"paused"}}}
mcp tools/call '"name":"dif_flow_control","arguments":{"id":"ticker","action":"pause"}' dif_flow_control
# {...,"content":[{"type":"text","text":"cannot pause: flow is paused"}],"isError":true}}
mcp tools/call '"name":"dif_flow_control","arguments":{"id":"ticker","action":"resume"}' dif_flow_control
# {...,"structuredContent":{"id":"ticker","action":"resume","state":"started"}}}
```

A version that does not pass changes nothing, and says why:

```sh
mcp tools/call '"name":"dif_flow_install","arguments":{"id":"ticker","source":"flow ticker { timer:t(period: 5000) as in -> log(level: \"loud\") as out }"}' dif_flow_install
# {...,"structuredContent":{"id":"ticker","error":"static validation failed: ... step out: log: unknown option level","stage":"resolve",
#  "diagnostics":[{"flow":"ticker","step":"out","severity":"error","code":"unknown-option","message":"log: unknown option level",
#  "file":"flow ticker","line":1,"col":50,"length":5,"option":"level"}],
#  "installedNow":"Nothing changed: the version installed before still runs under \"ticker\" (started)."},"isError":true}}
mcp tools/call '"name":"dif_flow_get","arguments":{"id":"ticker"}' dif_flow_get
# {...,"structuredContent":{"id":"ticker","state":"started","source":"ready","since":"2026-12-05T18:22:33.558Z",...}}}
```

Uninstall it:

```sh
mcp tools/call '"name":"dif_flow_uninstall","arguments":{"id":"ticker"}' dif_flow_uninstall
# {...,"structuredContent":{"id":"ticker","uninstalled":true}}}
mcp tools/call '"name":"dif_flow_uninstall","arguments":{"id":"tickr"}' dif_flow_uninstall
# {...,"content":[{"type":"text","text":"flow \"tickr\" is not installed in this service; dif_runtime_status lists the flows"}],"isError":true}}
```

The log has an audit line per call:

```
level=INFO msg="mcp flow call" via=mcp action=install flow=ticker outcome=ok duration_ms=10
level=INFO msg="mcp flow call" via=mcp action=pause flow=ticker outcome=failed duration_ms=0
level=INFO msg="mcp flow call" via=mcp action=install flow=ticker outcome=failed stage=resolve duration_ms=1
level=INFO msg="mcp flow call" via=mcp action=uninstall flow=tickr outcome=not_installed duration_ms=0
```

With `--mcp-read-only` the same gateway lists the authoring and runtime tools
only, and a call of an operate tool is the protocol error of an unknown tool:

```sh
mcp tools/call '"name":"dif_flow_install","arguments":{"id":"x","source":"y"}' dif_flow_install
# {"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown tool: dif_flow_install"}}
```
