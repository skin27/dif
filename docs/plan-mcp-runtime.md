# Plan: runtime MCP endpoint over Streamable HTTP

Status: done 2026-12-05. All four slices are merged; the reference is
[mcp.md](mcp.md). The sections on the endpoint and the revisions are
corrected for what slices 1 and 2 found in the specification. What slice 4
decided differently from the tools table below: `dif_flow_install` and
`dif_flow_control` are not idempotent (a re-install or a restart interrupts
the flow again), and `dif_flow_control` is marked destructive, because a stop
or restart cancels what the flow still does after the timeout and one tool
carries the hints of its worst action.

Live check, 2026-12-05: Claude Code 2.1.314 (`claude mcp add --transport
http`) connects to a gateway-mode service with the bearer token. It speaks
the stateless 2026-07-28 revision: `server/discover`, then `tools/list`, each
with matching `MCP-Protocol-Version` and `Mcp-Method` headers and no session
id; both answered 200. A tool call from a real client is still open; the
handshake revisions are covered by tests and curl only.

## Goal

Let an AI agent operate a running DIF service through the Model Context
Protocol: look up steps, validate and test a draft, install it, and watch it
run, through one connector at one URL (`/mcp`).

DIF already has an MCP server: `internal/mcp`, pure standard library, ten
authoring tools over stdio (`dif mcp`). This plan extends it with a second
transport and a set of runtime tools. It adds no dependency.

## Decisions (answered 2026-12-05)

| Question | Decision |
|---|---|
| Protocol code | Extend the stdlib server in `internal/mcp`; no SDK |
| Authentication | One static bearer token, `DIF_MCP_TOKEN` (or `_FILE`); no token, no listener |
| Tool scope | Observe everywhere; operate (install, control, uninstall) in gateway mode; `--mcp-read-only` leaves the operate tools out |
| Authoring tools on HTTP | Yes, inline source only (no `--root`, so no file paths) |

## Architecture: on the core, beside REST

The MCP tools call the same core the REST gateway calls. They never go
through a gateway route, a gateway answer shape or an HTTP round trip.

```
 REST gateway                     MCP server
 internal/service/gateway*.go     internal/mcp  (protocol, transports, tools)
 internal/gateway (shapes)             │ small interfaces it defines itself
        │                              ▼
        │                    internal/service/mcp.go  (adapter)
        ▼                              ▼
   internal/service: flows (install, lifecycle), Service.snapshot,
   api.Runtime (errors, history, channels)             <- the core API
```

- `internal/mcp` defines what it needs as consumer-side interfaces of one to
  three methods and its own bounded answer structs. It imports `api` and
  `engine` as today, never `internal/service` or `internal/gateway`. A test
  guards that.
- `internal/service` implements those interfaces in one new file and owns the
  listener. Nothing in `engine` changes.
- No global state: the server gets its tools, runtime, logger and limits
  through `mcp.Config`; tools live in a registry built in `mcp.New`, which
  replaces today's `switch`.

```go
// internal/mcp/runtime.go (sketch)
type FlowReader interface {
    Status(ctx context.Context) RuntimeStatus
    Flow(ctx context.Context, id string) (FlowDetail, bool)
}
type Diagnostics interface {
    Errors(ctx context.Context, flow, group string, last int) []api.ErrorRecord
    History(ctx context.Context, f api.HistoryFilter, last int) ([]api.HistoryTransition, error)
}
type FlowOperator interface { // nil: no operate tools are registered
    Install(ctx context.Context, id string, dil []byte, stopTimeout time.Duration) InstallResult
    Control(ctx context.Context, id string, action Action, stopTimeout time.Duration) error
    Uninstall(ctx context.Context, id string, stopTimeout time.Duration) error
}
```

## Endpoint

One endpoint, `POST /mcp`, on a listener of its own. It is separate from the
gateway listener (Assimbly-compatible, its own logins) and from the monitor
(read-only, private network), and works in every run mode.

| Flag | Environment | Configuration | Meaning |
|---|---|---|---|
| `--mcp-address ADDR` | `DIF_MCP_ADDRESS` | `mcpAddress` | Enables the endpoint; off by default |
| | `DIF_MCP_TOKEN`, `DIF_MCP_TOKEN_FILE` | | Required with the address, at least 32 bytes; startup fails without it |
| `--mcp-read-only` | `DIF_MCP_READ_ONLY` | `mcpReadOnly` | Registers no operate tools |
| `--mcp-allowed-origin ORIGIN` | | `mcpAllowedOrigins` | Browser origins to accept; default none |

Transport rules, from the 2026-07-28 Streamable HTTP page:

- `POST` only, one JSON-RPC message per body, answered as one
  `application/json` response. No SSE, no sessions, no GET stream: `GET` and
  `DELETE` get 405 with `Allow: POST`.
- A notification gets 202 without a body.
- `MCP-Protocol-Version`, `Mcp-Method` and (for `tools/call`,
  `resources/read`) `Mcp-Name` are required for the stateless revision and
  must match the body: 400 with `-32020` otherwise; a version the server does
  not have, 400 with `-32022` and the supported list.
- A JSON-RPC error has an HTTP status in the stateless revision: 400 for a
  malformed message, a header mismatch, an unsupported version and invalid
  params, 404 for an unknown method, 500 for an internal error. The handshake
  revisions name none, so there such an error travels in a 200 response.
- A request with an `Origin` that is not allowed gets 403. Non-browser
  clients send none. DIF only validates `Origin`: it sends no CORS headers
  and answers no preflight, so a browser client needs a proxy that does.
- 401 with `WWW-Authenticate: Bearer` before the body is read; the token is
  compared in constant time.
- Bounds: body capped at `--max-bytes`, header and write timeouts as the
  gateway listener has them, a cap on concurrent tool calls (503 with
  `Retry-After` above it), 503 while the service stops. The request context
  cancels the tool.
- No TLS in the process, as for the gateway and the monitor: bind to
  localhost, or put a TLS proxy in front.

## Protocol revisions

The server answers each request on its own, so it can serve both eras
without state:

- **2026-07-28 (stateless).** The version travels in `_meta` of every
  request, with the client capabilities (`-32602` when either is missing);
  `server/discover` describes the server; results carry
  `resultType: "complete"` and the server's identity; discover, list and
  read results carry cache hints (`ttlMs`, `cacheScope`), which the revision
  requires; error codes `-32020`, `-32021`, `-32022`.
- **2025-11-25, 2025-06-18, 2025-03-26, 2024-11-05 (handshake).**
  `initialize` is still answered, without a session id, so clients that have
  not moved keep working, as does today's `dif mcp` configuration. For a
  version it cannot serve, `initialize` answers 2025-11-25, the latest
  handshake revision.

In every revision an unknown tool is a protocol error (`-32602`), as the
specification's own example has it; invalid arguments and failing tools are
tool errors (`isError`) the model can read.

Declared absent: SSE responses, `subscriptions/listen`, the tasks extension,
input requests (`input_required`), progress, prompts. Every tool call is
synchronous and bounded; the longest, an install, is bounded by the startup
timeout plus the stop timeout.

Every tool gets a `title` and annotations (`readOnlyHint`, `destructiveHint`,
`idempotentHint`, `openWorldHint`), and answers with `structuredContent` plus
the same JSON as text.

## Tools

The ten authoring tools stay as they are (`dif_catalog_list`,
`dif_catalog_get`, `dif_validate`, `dif_explain`, `dif_describe`,
`dif_diagram`, `dif_test`, `dif_trace`, `dif_convert`, `dif_export`), all
read-only. New, coarse-grained runtime tools:

| Tool | Where | Kind | Built on |
|---|---|---|---|
| `dif_runtime_status` | every mode | read-only | `Service.snapshot`, work counts, channel, history and reload status, restore failures |
| `dif_flow_get` | every mode | read-only | flow status and counters, its failure, its last errors; for an installed flow also its steps (`api.FlowInfo`: no option values) |
| `dif_errors` | every mode | read-only | `Runtime.Errors`, `ErrorsByGroup` |
| `dif_history` | with a message history | read-only | `HistoryReader.Last`: transitions, never bodies or headers |
| `dif_flow_install` | gateway, not read-only | replaces a flow; idempotent | `flows.Install`: stage, diagnostics, warnings |
| `dif_flow_control` | gateway, not read-only | `start`, `stop`, `restart`, `pause`, `resume`; idempotent | `flows.Start`, `Stop`, `Pause`, `Resume` |
| `dif_flow_uninstall` | gateway, not read-only | destructive; idempotent | `flows.Uninstall` |

Answers are sized for a context window: lists are capped (flows 200, errors
and history 50 by default and 200 at most) and say `truncated` when they
are; durations are milliseconds; nothing returns DIL source, option values,
message bodies or headers. Error texts may quote the failing system, as
`/errors` on the monitor does; the tool description says so.

Every tool call is logged with `slog` (`tool`, `flow`, `outcome`,
`duration_ms`), never its arguments or the token.

## Slices

Each slice is one branch, built by an Opus subagent in a worktree cut from
local `main`, then reviewed, merged with `--no-ff` and retested on `main`
before the next starts. Each ends with `gofmt -l .`, `go vet ./...` and
`go test -count=1 ./...` clean, and the race detector in WSL.

### 1. `mcp/1-protocol`: tool registry and the stateless revision

Transport-independent; `dif mcp` behaves as before for existing clients.

- `internal/mcp/server.go`: tools in a registry built in `New` (definition
  plus handler), replacing the `switch`; request handling as a pure function
  of one request, with the era detected per request.
- `internal/mcp/protocol.go`: the five versions, `_meta` version check,
  `server/discover`, `resultType`, the new error codes (resource not found is
  `-32602` in the stateless era, `-32002` before), `title`, annotations,
  `structuredContent`.
- `internal/mcp/tools.go` (1,250 lines) split by responsibility as pure moves
  in a commit of their own: catalog, validate and describe, run (test and
  trace), convert and export, input resolution.
- Tests, table-driven per era: discover, version mismatch, legacy handshake,
  unknown method and tool, every registered tool has annotations and a closed
  input schema.

### 2. `mcp/2-http`: the Streamable HTTP handler

Still inside `internal/mcp`; nothing serves it yet, so it merges safely.

- `internal/mcp/http.go`: `NewHTTPHandler(server, HTTPConfig)` with token,
  allowed origins, body cap, concurrency cap and logger. It returns an error
  for a missing or short token and for a server built with a `Root`.
- Tests with `httptest`: every status of the transport rules above, a batch
  array refused, header and body mismatch, oversized body, wrong and missing
  token, origin, concurrent calls under the cap and over it, a client that
  disconnects cancels a blocking tool, no token or argument in the log.

### 3. `mcp/3-listener`: `--mcp-address` and the observe tools

The first slice a user can connect to.

- `internal/service/options.go`: the flags, environment, configuration keys,
  `Validate` and `Usage`.
- `internal/service/service.go`: the third listener, bound before any flow
  starts, shut down first in the drain. The listener setup moves into a
  helper so `Run` does not grow.
- `internal/mcp/runtime.go`, `tools_runtime.go`: `FlowReader`, `Diagnostics`,
  the four read tools.
- `internal/service/mcp.go`: the adapter, for file, watch and gateway mode.
- `docs/mcp.md` (both transports, configuration, tools, security notes, how
  to connect Claude Code), with pointers from the README, the CLI help and
  `docs/gateway.md`; an example in `deploy/`.
- Tests: startup fails without a token or on a taken port; the tools against
  a running flow in each mode; a history tool call without a history; 503
  while stopping; no goroutine left after shutdown. A contract test in
  `test/mcp/` plays a client of each era against the service.

### 4. `mcp/4-operate`: install, control, uninstall

- `internal/mcp/runtime.go`, `tools_operate.go`: `FlowOperator` and the three
  tools, registered only in gateway mode without `--mcp-read-only`.
- `internal/service/mcp.go`: the adapter over `flows`. `ErrNotInstalled`
  answers with the ids that look like it; `ErrStopping` says so.
- `stopTimeoutMs` argument: 3,000 by default, 60,000 at most.
- `docs/mcp.md` and the contract test extended.
- Tests: install, status, pause, resume, stop, start, uninstall in one round
  trip over HTTP; an invalid document returns diagnostics and leaves the
  installed version running; a policy refusal; read-only mode and file mode
  list and accept no operate tool; installs of different ids side by side;
  the audit log line.

After slice 4: a live check against a real client (Claude Code,
`claude mcp add --transport http dif http://127.0.0.1:PORT/mcp --header
"Authorization: Bearer ..."`).

## Not in this plan

- OAuth 2.1 resource server (RFC 9728 metadata, JWT validation). Needed for
  claude.ai custom connectors; a plan of its own.
- Replay, rollback, views and analytics as tools. They stay behind
  `DIF_REPLAY_TOKEN` on the monitor.
- SSE, progress, subscriptions, the tasks extension, prompts.
- Scopes per token, TLS in the process, lifecycle control in file mode (a
  flow of a file program changes by changing its file).

## Risks

- **Spec details.** The transport and revision rules above were read from
  modelcontextprotocol.io on 2026-12-05 through a summary. The agents of
  slices 1 and 2 read the pages themselves
  (`/specification/2026-07-28/basic/transports/streamable-http`, `/schema`,
  `/server/tools`); where the spec and this plan differ, the spec wins and
  the plan is corrected.
- **Client revision.** Which revision each client speaks today is not
  verified; serving both eras covers it, and the live check confirms it.
- **Install and cancellation.** `flows.Install` runs on the lifetime of the
  registry, not of the request, as it does for the REST gateway: a client
  that disconnects does not abort an install in flight.
- **Load from authoring tools.** `dif_test` and `dif_trace` run flows in an
  empty sandbox on the service host. They are bounded by the 10 s execution
  timeout, the body cap and the concurrency cap.
- **Size of slice 1.** Splitting `tools.go` makes the diff large; keeping the
  moves in their own commit keeps the review of the real change small.
