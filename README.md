# DIF — Data Integration Framework

A minimal Go prototype of an integration framework (the standard library only,
apart from the few libraries that AGENTS.md lists) built on
Flow-Based Programming, Enterprise Integration Patterns and DIL
(Data Integration Language). Background: [Integration Language Design](https://raymondmeester.medium.com/integration-language-design-da4cf51a05c0).

This MVP proves one architecture:

```text
DIL JSON  →  flow model  →  engine  →  steps  →  result Message
```

## Install

DIF is one static binary with no runtime dependencies. Download it from the
[latest release](https://github.com/skin27/dif/releases/latest); the archives
are named `dif_<os>_<arch>`, for `windows`, `linux` and `darwin` (macOS) on
`amd64` and `arm64`, with `checksums.txt` beside them. Each archive also
holds the examples of the book *Integration Language Design*, under
`testdata/book`.

Windows (PowerShell):

```powershell
Invoke-WebRequest https://github.com/skin27/dif/releases/latest/download/dif_windows_amd64.zip -OutFile dif.zip
Expand-Archive dif.zip -DestinationPath dif
cd dif
.\dif.exe version
```

The binary is not signed: if SmartScreen stops it, choose *More info* and *Run anyway*.

macOS and Linux (pick your platform; on Apple silicon, `darwin_arm64`):

```sh
mkdir dif && cd dif
curl -L https://github.com/skin27/dif/releases/latest/download/dif_linux_amd64.tar.gz | tar xz
./dif version
```

On macOS a downloaded binary is quarantined; `xattr -d com.apple.quarantine dif` lifts that.

Container (linux/amd64 and linux/arm64):

```sh
docker run --rm ghcr.io/skin27/dif version
docker run --rm -v "$PWD/flows:/data/flows" -p 127.0.0.1:9090:9090 \
  ghcr.io/skin27/dif run --dir flows --monitor-address 0.0.0.0:9090
```

The second command runs the flows in the folder `flows` (it needs at least
one) and serves `/status` and the probes on <http://127.0.0.1:9090>. The image
is `scratch` with the binary as entrypoint, user 65532 and working
directory `/data`; tags are the release versions (`0.1.0`, `0.1`) and `latest`.

Then try a first flow, in the shell that `dif` without arguments opens:

```text
> init hello.dil
> run hello.dil
> request hello
> exit
```

From source, with Go 1.26 or newer: `go build -o dif ./cmd/dif` (`dif.exe` on
Windows). Such a build reports version `dev`; a release build, made by
[GoReleaser](.goreleaser.yaml) from a tag `v*`, reports the tag.

## Run

A flow is a long-running task: once started, it runs in the background until
you stop it (or `dif` exits). Flows run concurrently, each registered under its
DIL `flow.id`. Messages are sent to a running flow separately.

- `dif` opens the CLI without flows; add them with `run <flow.json>` (load and
  start), or `load <flow.json>` and later `start <flow>`.

Start the shell by running `dif.exe` without arguments (`.\dif.exe` in
PowerShell). `dif help`, `dif --help` and `dif -h` show startup instructions.
Interactive lifecycle commands are entered at the `>` prompt. For containers,
use the foreground service command described below.

Flow filenames default to `.json` in `load`, `run`, `init`, `validate` and
`describe`: for example, `load test88` loads `test88.json`, and `init hello`
creates `hello.json`. Explicit extensions are preserved. This also works for
directory paths and multiple filenames; quote paths containing spaces.

```text
PS> .\dif.exe
> init hello.json
> validate hello.json
> describe hello.json
> run hello.json
> request hello
> exit
```

### Foreground service

```sh
dif run --file=/etc/dif/orders.json
dif run --dir=/etc/dif/flows --monitor-address=0.0.0.0:9090
dif run --dir=flows --watch
dif run --url=https://gist.githubusercontent.com/USER/ID/raw/REVISION/flow.json
dif run --config=/etc/dif/service.json
dif validate --dir=/etc/dif/flows --output=json
dif explain unknown-option
dif describe /etc/dif/orders.json
dif test api/testdata/testing/orders_test.dil
dif trace api/testdata/testing/orders.dil --flow normalize --body "hello dif"
dif catalog --tier core
dif catalog content --example 1 > route-orders.dil
dif version --output=json
```

`run` requires no stdin or TTY. It loads, validates and builds the complete
flow group, initializes internal consumers before producers, and activates
message processing only after all sources have started successfully. It runs
until SIGINT/SIGTERM (Ctrl+C on Windows) or fatal source, monitor, gateway, MCP or STOMP listener failure.
Starting a flow activates its source; it does not inject a configured message.
A `message` source therefore remains idle, and a finite timer completing does
not terminate the service. Batch/job completion is not implemented.

`--file`, `--dir` and `--url` are repeatable and may be combined. Directories
load visible `*.json`, `*.dil`, `*.yaml`, `*.yml` and `*.xml` files in sorted
order, without recursion; projected
ConfigMap file symlinks are supported. Missing/empty inputs, duplicate flow IDs,
invalid definitions and missing local channel consumers fail startup. Local
producer targets include queues, flow links, topics and dead-letter queues.
An initialization failure cancels already-started sources before exit. Loading
is not a transaction over external resources: constructors may read keystores,
and a file source may create its configured directory.

URLs must identify raw JSON over HTTPS, without userinfo or fragments. Fetches
have a 10s default timeout, a 4 MiB document limit and at most five requests in
a redirect chain; redirects must stay on the same HTTPS host. Optional
`--sha256=<hex>` verifies a single remote input. Definitions are fetched once;
a URL is never fetched again, also not with `--watch`. Prefer mounted, versioned
files for production.
All relative paths retain their existing working-directory semantics.

With `--watch` the directories of `--dir` and the files of `--file` are a deploy
folder: the service keeps looking at them (and at the documents they import)
every `--watch-interval` (default `1s`), and reloads the program in the same
process when a flow file is added, changed or deleted. Without `--watch`
nothing changes: files are read once. `--watch` needs at least one `--file` or
`--dir`; an empty directory is then a valid start with no flows, and deleting
the last file stops the last flow. A missing `--file` still fails startup.

```text
$ dif run --dir flows --watch --monitor-address 127.0.0.1:9090 --log-format text
level=INFO msg="service ready" flows=1 generation=1
# save flows/invoices.dil
level=INFO msg="reload started"
level=INFO msg="reload completed" generation=2 flows=2 added=1 removed=0 kept=1 duration_ms=45
# save a typo in flows/orders.dil: generation 2 keeps running
level=INFO msg="reload started"
level=WARN msg="reload rejected" error="static validation failed: flows/orders.dil: integration \"\": flow orders: step out: no processor for \"lgo\" (sink)"
# delete flows/invoices.dil
level=INFO msg="reload started"
level=INFO msg="reload completed" generation=3 flows=1 added=0 removed=1 kept=1 duration_ms=10
```

A change is loaded when two looks in a row see the same files (name, size,
modification time and, for a symlink, its target), so a file that is still
being written is not read half. Where you can, save by writing a hidden
temporary file (`.orders.dil.tmp`) and renaming it. The whole new program is
resolved, validated, checked against the policy and built before the running
one is touched. A program that fails any of that is **rejected**: the running
flows are not stopped, `/readyz` stays 200, the log has `reload rejected` with
the error, and the same files are tried again every ten intervals without
logging the same rejection twice (a document they import from outside the
watched files may have been fixed). A valid program replaces the running one:
readiness goes false, the running flows drain as on shutdown (within
`--shutdown-timeout`; at the deadline the rest is cancelled and the log has
`reload drain forced`), the new flows start, and readiness returns. Queues,
topics, stores and the monitoring and STOMP listeners live across reloads, so
a message that waits in a queue is processed by the new flows. When the new
flows do not start (a port in use, a source that fails), the previous flows
are started again (`reload rolled back`); if those do not start either, the
service exits with 1. SIGINT/SIGTERM during a reload shuts down as usual.

With `--watch`, `/status` has a `reload` object: `generation` (1 at the start,
one more for every completed reload) and the `time`, `result` (`ok`,
`rejected` or `rolled-back`) and `error` of the last load. The error names a
diagnostic code, flow, step, option and `file:line`
(`flows/orders.dil:3: unknown-step: flow orders, step out`) or the stage that
failed (`static validation failed`, `start failed`), never a value of a
document; the log has the full text.

Limits of `--watch`: all flows restart on a reload, also the unchanged ones,
so state inside processors (aggregation groups, counters, the `repeatCount`
of a timer) starts again; listening ports of sources are closed for the moment
of the swap, and the swap waits for accepted work, also for deliveries a STOMP
client has not acknowledged; an edit that keeps size and modification time is
not seen; a store keeps the settings it was first declared with, so changed
store settings are rejected until a restart, and the service configuration
(channels, permissions) is read once; the constructors of a rejected program
have run, so a file source may have created its directory; a rejected program
is only in memory: restarted with the same broken file, the service fails at
startup.

Gateway mode (`--gateway-address`, `DIF_GATEWAY_ADDRESS` or `gatewayAddress`
in the configuration; `run` only) starts the service without flows: every flow
it runs is installed, replaced, started, stopped, paused, resumed or
uninstalled on its own over HTTP, through a management API compatible with
the one of the Assimbly gateway, so that DIF can run the flows of the
Fluxygen app. It excludes `--file`, `--dir`, `--url`, `--sha256` and
`--watch`. An installed flow that is stopped or paused does not make the
service unready, and a failed source stops only its own flow.

```sh
dif run --gateway-address 127.0.0.1:8088 --install-dir ./installed --gateway-users ./users.json   --gateway-public "GET /api/integration/stats/flows" --gateway-public "GET /api/integration/list/flows"   --gateway-public "POST /api/integration/collectors/add" --gateway-public "DELETE /api/integration/collectors/remove"
```

The essentials: every call under `/api/` needs a token (raw or after
`Bearer `) from one of two logins, the app's `GET /api/db/authenticate`
against the users file of `--gateway-users`, or `POST /api/authenticate`
against `DIF_GATEWAY_USERNAME` (default `admin`) and `DIF_GATEWAY_PASSWORD`
(no default); `--gateway-public` opens single calls to requests without a
token, and the app needs exactly the four above. Tokens are signed with
`DIF_GATEWAY_SECRET`, or a random key per process, so that they die with a
restart. Installed flows live in memory unless `--install-dir` keeps them,
and then come back started at the next start. The listener is plain HTTP:
keep it on loopback or a private network, or behind a TLS proxy, and limit
installed flows with `--sandbox` and the `--allow-*` flags. The listener
serves an OpenAPI description of the API at `/openapi.json` and a Swagger UI
page to try its calls out at `/docs`. The endpoints,
answer shapes, what the app can and cannot do with DIF, the differences from
Assimbly and a walkthrough are in [docs/gateway.md](docs/gateway.md); an
example configuration is [deploy/gateway.json](deploy/gateway.json).

An AI agent can work with DIF through the Model Context Protocol: `dif mcp`
serves the authoring tools (catalog, validate, test, trace, diagram, export)
over stdio on a developer machine, and `--mcp-address` (`DIF_MCP_ADDRESS`,
`mcpAddress`; `run` only, in every mode) serves them at `/mcp` of a running
service over Streamable HTTP, with tools that read the service's flows,
errors and message history and, in gateway mode, tools that install,
start, stop, restart, pause, resume and uninstall flows, on the same core as
the gateway's REST calls; `--mcp-read-only` leaves those out. The endpoint
needs a bearer token of at least 32 bytes in `DIF_MCP_TOKEN` (or
`DIF_MCP_TOKEN_FILE`); without one the service does not start. Configuration,
tools, what they never return and a walkthrough are in
[docs/mcp.md](docs/mcp.md).

Service configuration is strict JSON, separate from DIL; see
[deploy/service.json](deploy/service.json). Precedence is flags, environment,
configuration, defaults. `DIF_FILES`, `DIF_DIRS`, and `DIF_URLS` are JSON string
arrays. Repeated input flags replace the corresponding environment/config list
on their first occurrence. Scalar overrides are `DIF_MONITOR_ADDRESS`,
`DIF_STARTUP_TIMEOUT`, `DIF_SHUTDOWN_TIMEOUT`, `DIF_FETCH_TIMEOUT`,
`DIF_MAX_BYTES`, `DIF_LOG_FORMAT`, and `DIF_SHA256`; `DIF_CONFIG` selects a
configuration file. `DIF_WATCH` (`true` or `false`) and `DIF_WATCH_INTERVAL`,
and `watch` and `watchInterval` in the configuration, set `--watch` and
`--watch-interval` for `run`. `dif run --help` lists defaults. Config files are limited
to 4 MiB; flow document limits can be configured up to 64 MiB. `permissions` in
the configuration, `--sandbox` and the `--allow-*` flags give a policy that
limits what the program may touch outside the process; see
[Capabilities and permissions](#capabilities-and-permissions).

Service logs go to stdout as JSON by default (`--log-format=text` is available).
No automatic result payload logging or local log files are enabled. Explicit
`log`/`logger` steps still log what their flow options request. Runtime failures
are logged per flow; individual message failures do not terminate the service.
Every record is one object (or line) with a constant `msg` and fields: `flow`
(the flow id) on everything about a flow, its own lines and those of its steps
alike, `step`, `message_id`, `trace_id`, `error` (the error's text) and
durations in milliseconds (`duration_ms`, `delay_ms`, `timeout_ms`). A redelivery
is a WARN record `step failed, redelivering` with `flow`, `step`, `message_id`,
`trace_id`, `error`, `redelivery`, `redeliveries` and `delay_ms`; a source that
stops with an error is an ERROR record `source stopped`. Records hold no body,
header value or secret. The flow field was `flow_id`, and the step field of
`message failed` was `step_id`, before this version.
Exit codes are 0 for orderly termination, 1 for startup/runtime/drain failure,
and 2 for invalid arguments or service configuration.

The optional monitoring listener provides `/livez`, `/readyz`, `/startupz`,
`/status`, `/metrics`, `/errors` (the last failures as JSON, oldest first;
`?flow=<id>` and `?last=<n>` narrow it, see [Error registry](#error-registry))
and, with a message history, `/history` (the transitions of messages, without
what they held) and `/analytics` (operational counts, latency percentiles,
error classes, hourly volume, and modified field names, never values; see
[Message history](#message-history)).
It is unauthenticated, and no route without a token returns a value of a
message or changes anything (the text of an error in `/errors` and
`/history` may quote one, as the failing step wrote it); restrict network
access all the same. Only a service started with `DIF_REPLAY_TOKEN` set also
has `POST /replay`, `POST /rollback` and `GET /views` there, behind that
token: the routes that change messages, and the rows of materialized views,
projected from message values (see [Replay and resume](#replay-and-resume)).
Only one started with `DIF_INSPECT_TOKEN` set has `GET /inspect/timeline`
and `GET /inspect/states/{id}`, the transitions of a message and the headers
and body of recorded messages, behind that token (see "Reading
messages over HTTP" there). Readiness becomes false during shutdown, external producers stop, and
internal consumers stay running until accepted work drains. The default 25s
shutdown budget includes source cleanup and HTTP draining. At the deadline,
remaining work is cancelled and the executable exits nonzero. Queues are
in-memory and cannot promise delivery across crashes or forced termination.

`validate` performs static structure/schema validation with the same input
resolver, without constructing processors, reading keystores or binding ports.
`run` additionally checks processor semantics, local channel consumers and
source startup. It reports every unknown step and option problem of the
documents at once and, for DIL text, where each is; `dif explain <code>` says
what a diagnostic code means. Top-level `describe`, `diagram`, `catalog`,
`init`, `explain`, `version` and `--version` are also available; existing shell
commands retain their behavior.

See [container and Kubernetes deployment](deploy/README.md) for the image,
probes, secrets, termination budgets and replica-safety limitations.
Existing password environment variables also support `_FILE` companions for
mounted secrets; no credential values need to be placed in command arguments.

### Interactive commands

You type commands after the `> ` prompt; the answers follow below them, tables
between blank lines. `<flow>` is a flow id. `help` lists the commands by group
and `help <command>` explains one. Mistakes are reported as `Error: ...` with
a hint, such as the usage of the command or `Did you mean: timer?` for a
mistyped flow id. On a terminal that supports it, flow states are colored
(started green, paused yellow, stopped gray); set `NO_COLOR` to turn that off.

| Command                  | Effect                                                                  |
|--------------------------|-------------------------------------------------------------------------|
| `load <flow.json>...`    | Register the flows in the files; they stay stopped until started        |
| `run <flow.json>...`     | Load the flows and start them, in one go; `dif run` with a policy (`--sandbox`, `--allow-*` or `permissions`) refuses a program whose capabilities it does not grant (see [Capabilities and permissions](#capabilities-and-permissions)) |
| `send <flow>`            | Send the flow's configured message (`dil.core.messages`) into the flow  |
| `send <flow> <body>`     | Send the configured message with `<body>` as body                       |
| `request <flow> [body]`  | Send as `send` does and show the reply at once: the message the flow ends with (or has at a `setoneway` step, or the reply a `return` step chose), as JSON; waits at most 30 s |
| `start <flow>`           | Start the flow (again, after `stop`), or continue it after `pause`      |
| `pause <flow>`           | Pause: the flow takes no new messages until it is started or resumed    |
| `resume <flow>`          | Resume a paused flow                                                    |
| `stop <flow>`            | Stop the flow once the message it is processing is done; you stay in the CLI |
| `stop <flow> --force`    | Stop the flow at once; the message it is processing may be lost         |
| `log <flow>`             | Follow the flow's log live, starting with its last 10 lines (like `tail -f`); press Enter to stop |
| `log <flow> --lines <n>` | Show the last `n` lines of the flow's log                               |
| `list [state]`           | Table of the flows: id, state, completed and failed messages, and uptime of the current run; filter on `started`, `paused` or `stopped` |
| `ps [state]`             | Same as `list`                                                          |
| `stats`                  | Completed, failed and total messages per flow, with a total row         |
| `stats <flow>`           | State, message counts, startup time and uptime of one flow              |
| `status`                 | Show the number of flows and the message counts on one line             |
| `errors [flow] [--last n] [--output text\|json]` | Table of the last failures, oldest first: time, flow, step, error class, the error handler that took it, how often the step was tried, the outcome (`handled` or `failed`) and the message id; `--output json` adds the error text and the full ids (see [Error registry](#error-registry)) |
| `history [message-id] [--dir path \| --config file] [--at step \| --state id \| --blame path \| --lineage id] [filters] [--output text\|json]` | Read the message history a service recorded: what happened to a message step by step and what each step changed, the message as it left a step or was in a state, field-level blame provenance (`--blame`), cross-flow execution lineage (`--lineage`), or transitions matching `--flow`, `--step`, `--status`, `--correlation`, `--since` and `--where key=value` (also top-level `dif history`, see [Message history](#message-history)); flows loaded in the shell are not recorded |
| `analytics [--dir path \| --config file \| --address host:port] [--flow id] [--since t] [--until t] [--by flow\|step\|hour\|field] [--output text\|json]` | Summarize flow outcomes, step latency percentiles, error rates, hourly volume, and field mutation counts from message history — offline from a channels directory or live via `GET /analytics` — never exposing message bodies or header values (also top-level `dif analytics`) |
| `replay` | Says how to replay messages: `dif replay` is a top-level command that asks a running service (`dif run`) to continue failed messages from its message history, see [Replay and resume](#replay-and-resume); the shell keeps no history |
| `rollback` | Says how to roll back messages: `dif rollback` is a top-level command that asks a running service (`dif run`) to walk a message's durable history backward and run `compensate` routes in reverse order (`POST /rollback`, authenticated with `DIF_REPLAY_TOKEN`), see [Compensating rollback](#compensating-rollback) |
| `catalog [--tier core\|extended]` | List the steps flows can use: name, type (source, action, router, sink), tier, the Enterprise Integration Pattern it implements and description; `--tier core` lists the steps to learn first (see [Step catalog](#step-catalog)) |
| `catalog <step>`         | Describe a step: its pattern, tier, the exchanges it supports as an endpoint (see [Exchange patterns](#exchange-patterns)), its capabilities, the connections it takes, what the static checks know of its effect, its options (type, default, required, allowed values) and the titles of its examples |
| `catalog <step> --example [n]` | Print example `n` (default 1) of the step as DIL text and nothing else: a complete flow with its own `test`, to save and run with `test` |
| `catalog --docs <dir>`   | Write one Markdown page per step and an `index.md` to the directory ([docs/steps](docs/steps/index.md)); overwrites only pages it generated |
| `init <flow.json> [--template hello\|timer\|file\|http] [--id name]` | Create a starter flow; never overwrite an existing file |
| `validate <flow.json>... [--output text\|json] [--strict]` | Check structure, graph, references and step option schemas; reject duplicate flow ids across input files. Then check every flow statically (see [Static flow checking](#static-flow-checking)): errors fail validation, warnings only with `--strict` (also `dif validate --strict`). `dif validate` with a policy (`--sandbox`, `--allow-*` or `permissions`) also reports each capability it does not grant as a `not-permitted` error (see [Capabilities and permissions](#capabilities-and-permissions)). Every unknown step and option problem is reported, not only the first; for a `.dil` file each diagnostic shows `file:line:col`, the line (strings masked) with a caret, and a hint such as `did you mean method?` (see [Diagnostics that point into the source](#diagnostics-that-point-into-the-source)) |
| `explain [code]` | Say what a diagnostic code of `validate` (such as `unknown-option` or `body-mismatch`) means and what to do; without a code, list the codes (also top-level `dif explain`) |
| `describe <flow.json> [--output text\|json]` | Show steps, links, error handling and configuration requirements, with values omitted, and the capabilities of the steps: the addresses, files and environment variables they can touch |
| `diagram <file\|dir>... [--level step\|flow] [--flow id] [--format mermaid\|markdown] [--output path]` | Draw the steps of each flow, or with `--level flow` the flows of the program and the links between them, as a Mermaid flowchart, to the screen or to a new file; values, paths and channel names are never shown (also top-level `dif diagram`, see [Diagrams](#diagrams)) |
| `convert <file> [--to dil\|json\|yaml\|xml] [--output path]` | Convert a flow between DIL text (`.dil`), JSON, YAML and XML, to the screen or to a new file; never overwrite an existing file |
| `export <file\|dir>... [--to camel-yaml\|camel-xml] [--flow id] [--queue-scheme seda\|jms\|activemq] [--strict] [--output path]` | Transpile validated flows into portable Apache Camel 4 YAML DSL or Camel XML DSL without constructing processors or decrypting `ENC(...)` secrets; sensitive options are emitted as `{{...}}` placeholders with warnings on stderr (also top-level `dif export`, see [Exporting to Apache Camel](#exporting-to-apache-camel)) |
| `test <file\|dir>... [--output text\|json]` | Run declarative `test` blocks hermetically under an empty capability sandbox: live sources are bypassed, mocked steps never construct real processors, and unmocked external steps fail fast (also top-level `dif test`, see [api/testdata/testing](api/testdata/testing/README.md)) |
| `trace <flow> [body]` | Trace a loaded flow and show per-step body and header diffs; from the command line, `dif trace <file> [--flow id] [--body text] [--header k=v]... [--output text\|json]` traces a flow file once while bypassing its live source |
| `msg [body] [--header k=v]... [--clear]` | Inspect or edit the REPL scratch message used by `eval` and `exec` |
| `eval <simple\|map\|xpath\|jsonpath> <expression>` | Evaluate an expression against the scratch message without mutating it, printing the value and its type |
| `exec <dil-chain>` | Compile and run an inline `.dil` step chain against the scratch message and display the resulting message and step-by-step trace |
| `version [--output text\|json]` | Show DIF version, revision, Go version and platform |
| `completion [command line]` | Suggest commands, flags, template names, output formats, catalog steps or file paths; for example `completion val` or `completion init --template t` |
| `help [command]`         | List all commands, or explain one                                       |
| `exit`                   | Stop all flows and exit `dif` (Ctrl+C does the same)                    |

`init` defaults to the `hello` template and uses the filename without its
extension as the flow id unless `--id` is given. The `file` template watches
`inbox` and moves consumed files to `inbox/.done`. The `http` template serves
HTTPS at `https://127.0.0.1:9002/hello` and needs a server identity in
`security/server-identity.p12` and `DIF_SERVER_IDENTITY_PASSWORD` at runtime.

`validate`, `describe`, `catalog` and `version` accept `--output json` inside
the shell. Options may precede or follow filenames; quote paths containing
spaces. Validation and description do not construct processors, read keystores
or start sources. They check structure and option schemas; processor-specific
semantics, expression syntax, resource availability and external connectivity
are checked when loading or running the flow. Description omits option values,
URI paths and expressions. Its configuration list identifies required schema
options and documented environment fallbacks.

`completion` displays suggestions without executing a command. Use `help
completion` for examples. It does not install operating-system completion
scripts or change shell profiles.

### Flow logs

Flows work in the background and never write to the console. Each flow logs
to its own file, `logs/<flow id>.log` in the working directory (appended to
across runs):

- lifecycle events: loaded, started, paused, stopped (forced, or because `dif` exits)
- every message: its content and trail (and the error the error route handled, if any), or why it failed
- redeliveries of failing steps
- the lines of the flow's `log` steps

A line is the time, the level unless it is INFO, a constant message and then
the fields as `key=value` (`flow`, `step`, `message_id`, `trace_id`, `error`,
…; the keys of a group such as the `log` step's `headers` prefixed with its
name); a value with a space, a quote or `=` is quoted. Read it with
`log <flow>` or any other tool.

```text
$ go run ./cmd/dif
DIF - Data Integration Framework
Version: 0.1.0

No flows loaded.
Use 'help' for available commands.

> run testdata/timer.json testdata/hello.json
flow timer started (loaded from testdata/timer.json)
flow hello started (loaded from testdata/hello.json)
> send hello
message sent to flow hello; its result is in the flow's log
> list

FLOWS

ID      STATUS      COMPLETED   FAILED   UPTIME
───────────────────────────────────────────────
hello   ● STARTED           1        0   10s
timer   ● STARTED           2        0   10s

2 flows

> stats

DIF MESSAGE STATISTICS

FLOW    COMPLETED   FAILED   TOTAL
──────────────────────────────────
hello           1        0       1
timer           2        0       2
──────────────────────────────────
TOTAL           3        0       3

> log timer
following logs/timer.log; press Enter to stop
2026/10/02 13:37:40.104371 flow loaded flow=timer from=testdata/timer.json
2026/10/02 13:37:40.105789 flow state changed flow=timer state=started from=testdata/timer.json
2026/10/02 13:37:45.106427 message flow=timer step=timer-log message_id=5b1e… trace_id=c98d… headers.metadata.step=timer-log headers.metadata.timestamp=… headers.metadata.trail="flow:timer source:timer-source action:timer-setbody action:timer-setheader sink:timer-log" headers.source=timer body="tick 1"
2026/10/02 13:37:45.106427 message processed flow=timer seq=1 message="{\"body\":\"tick 1\",…}" trail="source:timer-source -> action:timer-setbody -> action:timer-setheader -> sink:timer-log" duration_ms=0
2026/10/02 13:37:50.107112 message flow=timer step=timer-log message_id=0a7d… trace_id=84cf… headers.metadata.step=timer-log … headers.source=timer body="tick 2"
2026/10/02 13:37:50.109383 message processed flow=timer seq=2 message="{\"body\":\"tick 2\",…}" trail="…" duration_ms=1

stopped following logs/timer.log
> log hello --lines 1
2026/10/02 13:37:40.106536 message processed flow=hello seq=1 message="{\"body\":\"HELLO WORLD\",\"greeting\":\"hello\",…}" trail="source:hello-source -> action:hello-action -> sink:hello-sink" duration_ms=0
> stop timer --force
flow timer stopped (forced)
> pause helo
Error: flow 'helo' not found

Did you mean: hello?
Use 'list' to see loaded flows.
> catalog timer

STEP: timer
TYPE: SOURCE
TIER: core
EXCHANGE: one-way
CAPABILITIES: none (it touches nothing outside the process)

Produces a message on every tick. The body is the tick counter (1, 2, 3, ...).

Options:
  NAME          TYPE      DEFAULT   REQUIRED   VALUES   DESCRIPTION
  ────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  path          string    -         no         -        Name of the timer, from the URI (timer:<name>); informational only
  period        integer   1000      no         >= 1     Milliseconds between two ticks
  repeatCount   integer   0         no         -        Number of messages to produce; 0 or less (as -1) means unlimited

Examples:
  1. Report a heartbeat every ten seconds
  Print one as a flow with its test: catalog timer --example 1

> load testdata/examples/scheduler.json
Error: flow 68b70775aaa512000600033b: step 8943a4b2-…: no processor for "quartz" (source)
> exit
exit: 3 messages processed, 0 failed
```

`testdata/timer.json` runs timer → setbody → setheader → log: the timer
produces a message every 5 seconds by itself; `pause` holds it and `start` or
`resume` continues it.

A flow is only loaded when every step has a processor and valid options (see
[Steps](#steps)); otherwise `load` or `run` reports why and the
flow is not registered.

When stdin ends, `dif` keeps
running until Ctrl+C.

The exit code is 0 when every message succeeded, 1 when a message or a flow
failed during execution or shutdown,
and 2 for bad usage.

```bash
go vet ./...
go test ./...
go test -race ./...   # needs cgo and a C compiler
```

## Lifecycle

```text
Stopped --Start--> Started --Pause--> Paused --Start|Resume--> Started
Started | Paused --Stop|ForceStop--> Stopped
```

- `Start` runs the flow in the background. It processes messages one at a time,
  from its source or from `Send`, until `Stop` is called. A source that runs
  out of messages does not stop the flow.
- `Pause` stops the flow from taking new messages: `Send` is refused and the
  source waits. A message already in a step completes.
- `Start` or `Resume` continues a paused flow; `Stop` ends it and waits until it has finished.
  A message the flow has already taken completes; it is never stopped halfway.
- `ForceStop` (`stop <flow> --force`) does not wait for that message: the context
  it runs with is cancelled, so the engine abandons it before its next step
  (and processors that honour the context stop at once). The message is reported
  as failed (`aborted by forced stop`) and may be lost.
- The flow and its processors log to the flow's `*slog.Logger`
  (`Runner.SetLogger`, without one `slog.Default()`), which processors get from
  their context; every record has the field `flow`, the flow id. The service
  passes its own logger, the CLI one that writes the flow's log file.
- A failing message is reported and the flow continues with the next one; see
  [Error handling](#error-handling) for retries and error routes.
- A stopped flow can be started again. Starting a started flow, pausing a paused
  flow and so on are refused with an error such as `cannot start: flow is started`.

## Concurrency

The engine keeps a registry of flows by flow id (`engine.Engine`, a map guarded
by a `sync.RWMutex`). Every flow runs independently:

```text
Engine ── flow id → Runner
           ├── hello: 1 goroutine executing messages (default, one at a time)
           ├── orders (concurrency: 8): 8 worker goroutines consuming the inbox
           ├── accounts (concurrency: 8, partitionBy: "${header.accountId}"):
           │            dispatcher + 8 FIFO lanes hashed by key (FNV-1a)
           └── timer: 1 goroutine executing messages + 1 for its timer source
```

- **Default sequential execution**: by default (`concurrency` omitted or `1`), a
  flow executes one message at a time on a single goroutine.
- **Flow-level concurrency (`options.concurrency`)**: set `concurrency` (`1..1024`)
  on a flow's `options` (in DIL text: `flow orders(concurrency: 8) { ... }`) to
  run up to `N` messages concurrently in a bounded worker pool.
- **Key-partitioned FIFO concurrency (`options.partitionBy`)**: combine
  `concurrency` with `partitionBy` (a Simple expression such as
  `"${header.customerId}"`) to evaluate a partition key per message and dispatch
  it deterministically (FNV-1a 64-bit hash modulo `N`) to one of `N` single-worker
  lanes. Messages with the same key always execute in strict FIFO order, while
  different keys run in parallel. Static checks (`dif validate`) warn on
  `concurrency-hazard` if a concurrent unpartitioned flow uses `aggregate`
  without `correlationKey`, and check header references in `partitionBy`.
- **Structured parallel routing**: the `split`, `splitwithnamespace`,
  `splitandaggregate`, `splitandaggregatewithnamespace`, `recipient`, and `enrich`
  routers accept `parallelProcessing` (default `false`), `maxConcurrency`
  (default `0`, engine default `max(2, GOMAXPROCS*2)`), `branchTimeout` in ms
  (default `0`, none), and `failFast` (default `true`, cancels sibling branches
  on the first non-detached failure). All launched branch goroutines are joined
  before the router returns (structured concurrency), trails and gathered
  outcomes (such as `splitandaggregate`) preserve deterministic input route
  order, and a parallel `split`'s main continuation link runs after all parts
  complete.
- A flow has at most one run: `Start` begins one only when the flow is
  stopped, so a flow never gets two runs.
- Each message is a standalone execution; it carries no lifecycle state.
- Lifecycle calls on one flow never block another: the registry lock is held
  only to find a flow, and each flow guards its own state. `Pause` stops new
  intake while in-flight messages finish; `Stop` drains accepted messages and
  joins all workers before stopping; `ForceStop` cancels in-flight message
  contexts immediately.
- `Shutdown` stops every flow and waits until all have finished, however long
  that takes. `ShutdownContext(ctx)` stops them all at once and returns when
  ctx is done, naming the flows that did not stop in time; the shell exits
  that way after at most 25 seconds.
- The startup time is when the current run began: pausing and starting again
  keeps it, stopping clears it (`-` in `list`).
- Every flow counts its completed and failed messages (a message the error
  route handled counts as completed); stopping and starting keeps the counts.
  `list`, `stats` and `status` show them.

```go
e := api.NewEngine()
f, err := api.Load("testdata/hello.json", func(res *api.Result, err error) { /* per message */ })
e.Add(f.Runner)                       // registered as "hello"
e.StartFlow("hello")
f.Send(f.NewMessage())                // one-way: the result goes to the callback
reply, err := f.Request(ctx, f.NewMessage()) // request-reply: call the flow like a function
e.PauseFlow("hello")
e.StartFlow("hello")                  // continues the paused flow
e.ListFlows(api.Started)              // [{hello started <startup time> 1 0}]: id, state, start, completed, failed
e.Shutdown()
```

## DIL documents and local imports

A DIL file can contain multiple integrations and multiple flows. Keep using
`dil.integrations.integration`, `flows.flow`, and the shared `dil.core` collections;
each collection accepts an object or an array. All flows in a document share its
messages, resources, and connections. Integration metadata does not change flow IDs.

Import another local DIL file with:

```json
"imports": {
  "import": {"path": "./common.json", "namespace": "common"}
}
```

Place `imports` directly under `dil`. A reusable file may contain only `dil.core`,
integrations, or both. Imported flows join the group once, even when several files
import the same dependency. Paths are relative to the declaring document;
processor paths keep their existing working-directory semantics.

| Reference | Definition |
|---|---|
| `jsonvalidator:ref:common:customerSchema` | Resource in the direct `common` import |
| `setheaders:message:common:defaults` | Message headers in that import |
| SQL2 `dataSource: "common:mainDatabase"` | Connection in that import |
| Step option `connection: "common:partnerSftp"` | Typed connection in that import, see [Typed connections](#typed-connections) |
| Flow `options.inputMessage: "common:sample"` | Input message selected from that import |
| `service:common:PlaceOrder` | Service contract in that import, see [First-class service contracts](#first-class-service-contracts) |
| Flow `options.service: "common:PlaceOrder"` | External transport flow bound to that service contract |

Exact local names take precedence, including names containing colons. Each imported
flow uses its own document's core and direct imports; imports do not re-export their
dependencies. Namespaces qualify core references only. Flowlink targets, queues,
topics, and runtime flow IDs retain their exact names.

Without `options.inputMessage`, each flow uses its own document's first core message
as its input default. Imported messages never become that default. Selection controls
`NewMessage` and shell send/request defaults; it does not emit messages at startup.

The shell `load`/`run`, foreground `run`, `validate`, and `describe` resolve groups.
Duplicate core declarations of the same kind, import aliases, nonempty integration
IDs within a document, and flow IDs across the group are rejected. Missing core
references and missing or incompatible flowlink targets also fail static validation.
The shell may link to compatible already-registered flows. Each positional shell
file and its imports is loaded atomically; separate positional files are processed
in order. Group startup readies consumers before activating sources and stops the
attempted group if startup fails.

See the runnable [composition example](api/testdata/program/README.md):

```sh
dif validate api/testdata/program/orders.json
dif describe api/testdata/program/orders.json --output=json
dif run --file=api/testdata/program/orders.json
```

Imports are local files only. HTTPS and anonymous byte inputs must be self-contained;
byte callers can supply a trusted local `ProgramSource.Path` to enable imports.
The default limits are 4 MiB per document, 64 MiB total, 256 files, and 32 import edges
in a path. Import cycles fail with their chain. Files are snapshotted for both
validation and construction. `--dir` includes imported files only once. Core-only
documents can be validated and described, but a runnable group needs flows.

For Go callers, `api.LoadProgram`, `(*api.Runtime).LoadProgram`,
`api.InspectProgram`, and `api.ValidateProgram` operate on a local entrypoint.
`api.PrepareProgram(ctx, sources, limits)` supports multiple inputs and immutable
byte snapshots. Its `Info` method returns metadata without configured values;
`CheckFlowLinks` accepts existing host bindings; `Load` constructs independent stopped
flows from the validated snapshots. Register their runners together with
`Engine.AddAll` and start them with `engine.StartGroup`. Validation does not initialize
processors; processor-specific initialization may still fail during loading.

Existing `Load`, `LoadBytes`, `Inspect`, and `InspectBytes` remain single-flow APIs:
they reject multiple flows and imports, and preserve historical duplicate-core
handling. Group validation intentionally rejects those ambiguous duplicates.
Single-flow `describe` output retains its existing shape; group output adds document,
import, integration, and reference metadata, and in JSON the `links` between the
flows of the group: each flowlink, service call and event source that goes from
one of its flows to another, and each queue or topic one flow writes to and
another reads from, by kind and without its name.

## DIL text (`.dil` files)

DIL JSON can also be written as DIL text, a small language with its own grammar
for the same model: steps are chained with `->` instead of matched link ids,
routers hold their routes in braces, and comments and multi-line raw strings
are allowed. DIF compiles a `.dil` file to DIL JSON when it reads it, so
everything else (validation, `describe`, imports, running) is the same, and a
program may mix `.json` and `.dil` files.

```text
message hello {
  body: "HELLO WORLD"
  header greeting: "hello"
}

flow hello(name: "hello") {
  message:hello as hello-source
    -> passthrough as hello-action
    -> passthrough as hello-sink

  on error as hello-error
}
```

A file ending in `.dil` is DIL text, `.yaml`/`.yml` is DIL YAML, `.xml` is DIL
XML, and a name without an extension still means `.json`. `dif convert <file>
[--to dil|json|yaml|xml]` converts between all four representations (preserving
typed link formats across round-trips), and a program may freely mix formats
across `--dir` and `import`. In JSON, YAML, and XML, linear flows without
routers may omit explicit `links` (and even step `id` and `type`): DIF wires
their non-error steps sequentially (`source -> action* -> sink`), and XML also
accepts a concise standalone `<flow>...</flow>` root element. Links may also
declare a body format contract (`stepA -[json]-> stepB` or `stepA -[OrderIn]->
stepB`, backed by `"format"` on a link in DIL JSON/YAML/XML): `dif validate`
checks them statically (`link-format-mismatch`) and narrows downstream types,
the engine enforces them at runtime (raising `*definition.ContractError` on
breach), and `dif describe` and `dif diagram` display them. The language
reference, with its grammar and how each construct becomes DIL JSON, is
[docs/dil-language.md](docs/dil-language.md); the examples are
`testdata/hello.dil`, `testdata/examples/orders-catch.dil` (a `catch` at a
step, see [Error handlers by error](#error-handlers-by-error)) and
[`api/testdata/dil/`](api/testdata/dil/README.md).

## Core formats and mappings

Define reusable mappings in `dil.core.maps.map`, with named input/output contracts
in `dil.core.formats.format`. A flow invokes a map through the normal action URI
`mapper:NormalizeOrder`, or `mapper:orders:NormalizeOrder` for an imported map.
The map's dependencies resolve in its defining document.

`difmap/1` constructs output from expressions, for example:

```text
{
  id: string(payload.orderId),
  customer: trim(payload.customer.name),
  country: payload.customer.country default "NL",
  lines: payload.lines map (line) -> {
    sku: upper(line.sku),
    quantity: number(line.qty)
  }
}
```

Maps support JSON, XML, and CSV contracts, optional JSON Schema validation, exact
decimal arithmetic, immutable local bindings, filtering, conditions, and explicit
conversions. `identity` and resource-backed `xslt` mappings reuse named contracts
without a DIF expression. Existing transformation steps retain their behavior.
Mapping source is an `expression` string or a core resource selected by `sourceRef`.

Plans are compiled during validation, before processors are constructed. A mapping
publishes its new body and Content-Type only after output validation and serialization
succeed. Failures use existing error routes. See the
[language reference](docs/mapping-language.md) and
[runnable mapping example](api/testdata/mapping/README.md).

## Core formats and mappings

Define reusable mappings in `dil.core.maps.map`, with named input/output contracts
in `dil.core.formats.format`. A flow invokes a map through the normal action URI
`mapper:NormalizeOrder`, or `mapper:orders:NormalizeOrder` for an imported map.
The map's dependencies resolve in its defining document.

`difmap/1` constructs output from expressions, for example:

```text
{
  id: string(payload.orderId),
  customer: trim(payload.customer.name),
  country: payload.customer.country default "NL",
  lines: payload.lines map (line) -> {
    sku: upper(line.sku),
    quantity: number(line.qty)
  }
}
```

Maps support JSON, XML, and CSV contracts, optional JSON Schema validation, exact
decimal arithmetic, immutable local bindings, filtering, conditions, and explicit
conversions. `identity` and resource-backed `xslt` mappings reuse named contracts
without a DIF expression. Existing transformation steps retain their behavior.
Mapping source is an `expression` string or a core resource selected by `sourceRef`.

Plans are compiled during validation, before processors are constructed. A mapping
publishes its new body and Content-Type only after output validation and serialization
succeed. Failures use existing error routes. See the
[language reference](docs/mapping-language.md) and
[runnable mapping example](api/testdata/mapping/README.md).

## Message

A message is one mutable map (`message.Message`, a `map[string]any`) holding:

- the body under the fixed key `body`
- user headers under any other key; values are strings, booleans, ints,
  `[]byte`, decoded JSON (maps, slices) or XML (as a string). `Content-Type`
  holds the media type of the body: the converters, the file source, `zip`,
  `unzip` and https set it, https sends it, and `setheader` can change it
- metadata headers, prefixed `metadata.`. Metadata is internal and `setheader`
  cannot set it. HTTPS/REST explicitly maps the trace ID to `DIF-Trace-Id`;
  other metadata is not exported (the file sink writes the body only).

### Message identity

| Header | Meaning |
|--------|---------|
| `Message-Id` | Identity of the logical message; generated as 32 random hex characters |
| `Correlation-Id` | Conversation or business-process identity; defaults to the root message's ID |
| `Causation-Id` | Immediate parent message's ID; absent on a new root message |

These are ordinary, case-sensitive message headers, available through
`message.MessageID`, `message.CorrelationID`, and `message.CausationID`.
For example, `setheader` can set `Correlation-Id` to an order number.
The independent `metadata.traceid` connects execution for diagnostics.

`message.New` creates fresh message and trace IDs. Engine entry initializes
missing, empty or non-string message, correlation and trace IDs, preserving
existing non-empty strings. `Copy`, routing, retries, dead-letter queues and
flow links preserve identity. Transformations and enrichment also retain the
current identity. These IDs do not by themselves provide deduplication.

Split and split-and-aggregate create children with new message IDs and
timestamps, the parent's ID as causation, and inherited correlation and trace
IDs. Nested splits reference their immediate parent. Custom processors can
use `m.Child(body)`; like `Copy`, it shares nested values, which must not be
mutated in place. Split-and-aggregate resumes the original message after
gathering; standalone aggregation releases a child of the group's last message.

HTTPS/REST requests and successful replies carry the three identity headers
and `DIF-Trace-Id`. Sources preserve supplied IDs and initialize missing ones;
HTTP header names are canonicalized to the spellings above. The trace header
is imported into `metadata.traceid`, not kept as a separate ordinary header.
Outbound trace identity comes from that metadata, overriding a stale ordinary
`DIF-Trace-Id` header. This is a DIF mapping, not W3C `traceparent` support.
HTTP actions retain their current message identity when updating the body
from a response; response identity headers do not replace it. Invalid HTTP
header values are not exported. Generated HTTP error responses have no message
identity headers. Other transports keep their existing serialization behavior.

| Metadata header | Set by | Value |
|-----------------|--------|-------|
| `metadata.traceid` | a new message, engine entry or HTTP import | generated as 32 hex characters; supplied IDs are preserved; copies and children keep it |
| `metadata.timestamp` | a new message | when it was created (RFC 3339) |
| `metadata.trail` | the engine | the steps the message entered, as `kind:id` separated by spaces, across flows: entering a flow adds `flow:id` (e.g. `flow:orders source:in action:check error:h sink:dlq flow:retry source:q`) |
| `metadata.step` | the engine | the id of the step the message is in, or was last in |
| `metadata.exchangepattern` | `setoneway` (`InOnly`), `setrequestreply` (`InOut`) | the exchange pattern of the message in its current flow; see [Exchange patterns](#exchange-patterns). Reset when the message enters a flow |
| `metadata.inbound` | a wire source: `https`, `rest`, a STOMP `SEND` to a served channel | the headers of the request (query parameters that became headers included) as they came in, name to value; it travels with the message, also through channels to other flows, until another wire source receives it. A flow with `headers: "scoped"` does not send them on unchanged, see [Headers at the endpoint boundary](#headers-at-the-endpoint-boundary). The log step leaves it out |
| `metadata.state` | the engine, only when the flow is recorded in the [message history](#message-history) | the id of the state of the message in the history: of the last transition recorded for it. It travels with the message, also through durable channels, and the next transition follows it |
| `metadata.redelivery` | the source of a durable queue, on a delivery after the first | the number of the delivery (2 or more), for a flow that [resumes](#replay-and-resume). The engine reads it when the message enters the flow and removes it: steps never see it and it is never stored |
| `metadata.originalbody` | the engine | the body as the message entered its current flow; `setbody` with simple `${header.metadata.originalbody}` restores it. The log step and the CLI leave it out |

So a message carries where it has been: one taken from a dead letter queue
still shows the flow and step it failed in. Its trail is its own path; the
trail of a run (below) lists the steps of all branches.

Keys are case-sensitive. A message is a plain map. Persistence is opt-in:
durable queues, idempotency keys and stores keep what they hold in the journal
of the channels (see [Durable channels and backpressure](#durable-channels-and-backpressure)),
and the [message history](#message-history) records every state of every
message. Without them nothing is written to disk.

## Processors

Every step is executed by a processor (`steps/definition`). The DIL step type
decides which contract it needs:

```text
Processor
    ├── SourceProcessor  Run(ctx, emit)        produces messages and injects them into the flow
    ├── ActionProcessor  Process(ctx, m) (m)   modifies or inspects a message, passes it on
    ├── RouterProcessor  Route(ctx, m) routes  picks the outbound links that get the message (or copies)
    └── SinkProcessor    Consume(ctx, m)       consumes a message, normally ending its path
```

- A source is not executed per message: it runs for the whole run of the flow
  and emits a message per tick, file, request, … A request-reply source (https)
  passes a reply callback to `emit`; the flow calls it with the final message or
  the error once the message has been processed.
- Processors return errors to the engine and never retry; error handling
  (redelivery, error routes) is the engine's job. They honour `ctx`. A message the flow has taken completes even
  when the flow is stopped meanwhile, unless the stop is forced.
- A processor logs with `stepdef.Logger(ctx)`, the flow's `*slog.Logger`
  (`slog.Default()` when the context has none), a constant message with
  attributes, never a message built with `fmt`:
  `stepdef.Logger(ctx).Warn("poll failed", stepdef.LogStep, id, "host", host, stepdef.ErrorAttr(err))`.
  The keys are fixed (constants in `steps/definition/log.go`): `flow` (the
  runner adds it), `step`, `message_id` and `trace_id` (`stepdef.MessageAttrs(m)`
  gives both), `error` (`stepdef.ErrorAttr(err)`, the error's text) and
  durations in whole milliseconds under a key ending in `_ms`, such as
  `duration_ms` (`stepdef.Millis`). WARN is a failure the runtime handles or
  retries, ERROR one an operator has to act on (a source that stopped), INFO
  normal progress. A body, a header value or a secret never goes into a log
  record, nor into the text of an error a processor builds; only the steps
  whose purpose is to log them (`log`, `logger`, `xsl:message`) write them, as
  their flow asks. Attributes are built at the log call only, so nothing is
  added per message when nothing is logged.
- An error is transient unless the processor marks it with
  `stepdef.Permanent(err)`: the same message will fail the same way, so the
  engine does not redeliver it (`stepdef.IsPermanent` finds the mark through
  `%w` and `errors.Join`; the text and the class of the error stay). Mark only
  what the code guarantees: the message breaks the step's contract (a body that
  is not well-formed JSON or XML for a step that needs it, a document that does
  not validate) or a policy refuses the action (`stepdef.Permit` marks its
  refusals itself). Leave I/O errors, timeouts and remote failures and answers
  transient. A wrongly permanent error silently takes away a redelivery a flow
  relies on.
- Processor instances are shared by all messages of a flow and are safe for
  concurrent use (today a flow still processes one message at a time).
- A processor that keeps something between messages (a connection, a pool, a
  timer, a goroutine) implements `stepdef.Stopper`, `Stop(ctx) error`. Each
  time a run of the flow ends (`Stop`, `ForceStop`, cancellation), the engine
  calls it once, after the last message, the source and the releasers have
  finished and before the flow reports `stopped`, and waits for it at most 10
  seconds; an error is logged with the step's id. `Stop` releases what the
  processor holds but leaves it usable, as the flow can be started again. A
  one-shot run (`engine.Run`, a trace, a debug session) has no stop, so such a
  processor still closes what stays idle by itself.
- An action position may use a sink processor (the message passes on unchanged
  after it is consumed, like Camel's `file-action`) or a router processor (one
  that passes the message on or stops it, such as `filter`), preferring the
  router when a step has both (`wastebin`); a sink position may use an action
  processor.

### Routing

A router returns routes: each sends a message to one of its outbound links. The
engine runs them in order, each path to its end, one after another (no
goroutines). Then:

- The message that comes out of the **last route** is the router's outcome, and
  so the flow's: what a request-reply source replies with.
- A **detached** route (the wire tap) never changes or fails the message; if it
  fails, the error goes to the flow's log.
- **No routes** ends the message at the router (a filter that does not pass);
  the outcome is the message as it entered the router.
- An error on any other route fails the message, and later routes do not run.
- A router that sends a message along several links sends copies
  (`Message.Copy`), so branches never see each other's changes.
- A router that is also a **gatherer** (`stepdef.Gatherer`, scatter-gather,
  such as `enrich`) gets the outcomes of its routes instead: the message or
  the error of each route that is not detached. It combines them and returns
  the routes to run next, which run as above. A failed route does not stop the
  message; the gatherer decides (returning the route's error keeps its step
  and message for the error route).
- A **releaser** (`stepdef.Releaser`, such as `aggregate` with a timer) holds
  messages and passes them on by itself. The engine runs its `Release` in a
  goroutine of its own while the flow runs, as it runs a source, and gives it
  `send`: a message sent enters the flow after the releaser's step, as a message
  of its own that nobody waits for. It is processed like any other (one at a
  time, not while the flow is paused, with the flow's error route), and counts
  in the flow's status. `Release` returns when the flow stops; what the
  processor still holds then is lost.
- A **looper** (`stepdef.Looper`, such as `loop` and `dowhile`) runs its
  routes in rounds: it has `Round` instead of `Route`, which the engine calls
  with the message that entered the router and the one the round before
  produced, until `Round` says the round is the last. The outcome of that
  round is the router's outcome.

The trail of a run (in the CLI's log) lists the steps in the order they ran,
branch after branch: `source:a -> router:r -> sink:tap -> sink:main`. The
`metadata.trail` of each copy holds only its own branch.

### Error handling

A flow may have an error handler (in DIL, its `error` step, `failedexchange`).
It works like Camel's dead letter channel:

1. **Redelivery.** A step that fails is tried again, up to
   `maximumRedeliveries` times (default 0), `redeliveryDelay` ms apart
   (default 1000). Each try is logged:
   `step x: redelivery 1 of 2 in 200ms after: <error>`. Only the failing step
   runs again, with the message as it got it (and any change it made before
   failing). A forced stop ends the wait.
2. **Error route.** If the step keeps failing and the error step has an
   outbound link, the message goes along that route, with the headers
   `error.message` (what went wrong), `error.step` (the step's id),
   `error.class` (the Go type of the error at the bottom of the chain) and
   `error.stacktrace` (the error with every step and cause it wraps). They
   are what `${exception.message}`, `${exception.class}`,
   `${exception.stacktrace}` and `${exception}` (class and message) read in a
   simple expression; on any other message there is no exception. The https
   source does not return them. The error is then handled: the message counts as processed, the error route's
   outcome is what an https source replies (200), and the trail shows
   `error:<id>` before the error route's steps. The flow log adds
   `(error route handled: <error>)`.
3. Without an error route, or when the error route fails too, the message
   fails (`step x: …; error route: step y: …`).

A permanent failure is not redelivered: trying the same message again cannot
cure it. These are a refusal of the [policy](#policy) (`*definition.CapabilityError`),
a body that a step needs as JSON or XML but is not (`validate`, `schematron`,
`xslt`, `jolt`, `jslt`, `jsonata`, the converters `jsontoxml`, `xmltojson`,
`jsontoxmlsimple`, `xmltojsonsimple`, and `split` by jsonpath), and a body that
does not validate (`validate`). The error handler is chosen and its error route
runs at once, with the same headers as after the last redelivery, and the log
says `step x: failed permanently, not redelivered: <error>`. Every other
failure, such as a timeout, a connection that fails or an error status, is
redelivered as the handler says. A durable queue does not deliver a message
that failed permanently again either; see
[Durable channels and backpressure](#durable-channels-and-backpressure).

A failure on a branch of a router goes to the error route with that branch's
message; a detached route (wire tap) never does. A forced stop never takes the
error route.

#### Error handlers by error

A flow may have several `error` steps, as Camel has several `onException`
clauses. One without match options takes every error (the default); the others
take only the failures that satisfy all their match options, which are
written like the other options of the step:

| Option | Takes a failure when |
|---|---|
| `errorClass` | `${exception.class}` matches the pattern (`*` is any text, `?` one character), such as `*fs.PathError` or `*net.*` |
| `errorStep` | the id of the failing step matches the pattern |
| `errorUri` | the scheme of the failing step's URI (`https`, `sql2`, …) matches the pattern |
| `errorMessage` | the regular expression matches somewhere in the error text |

For a failure, the first error step (in the order of the file) that takes it is
used, else the default one, else none: the message fails at once, with no
retries. The handler decides the retries as well as the route, so a flow can
retry a timeout and not a validation failure: after every failed try the handler
is chosen again. Besides `maximumRedeliveries` and `redeliveryDelay`, a handler
has:

- `backoffMultiplier` (1 or more): the delay of every new try is this many
  times that of the one before, up to `maximumRedeliveryDelay` ms if set.
- `handled` (default true). With `false` the error route still runs, but the
  message fails afterwards: the sender gets the failure (an https source
  answers 500), the flow counts the message as failed, and the result carries
  both the route's outcome and the failure. A `return` in that route does not
  turn the failure into a reply.

`testdata/examples/errorHandlers.json` refuses an order without a numeric
`orderId` (unhandled, logged) and answers `payload refused` for a poisoned
body (handled). `describe` lists every handler and what it matches on, never
the patterns. In JSON a handler that takes the failures of exactly one step or
block, as a `catch` does, names it in `step`; a handler with a pattern has none.

In DIL text, the handler of one step is written at that step, with `catch`
(see [Error handlers](docs/dil-language.md#error-handlers)):

```text
flow orders {
  rest(method: "post", path: "/orders") as in
    -> https:/charge(connection: "payments") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 500) { queue:failed-charges }
    -> queue:orders

  on error as fallback { deadletter }
}
```

`charge` is tried 4 times in all, then the message goes to
`queue:failed-charges`; a failure of any other step goes to `fallback`. A catch
is an error step with `errorStep` set to its step's id, placed before the flow's
handlers, so it wins: the catch at the step first, then the flow's handlers in
the order written. `testdata/examples/orders-catch.dil` is this flow.

#### Error registry

Counters and events say that messages fail; the error registry says which. It
keeps the last 1,000 failed and handled exchanges of the flows of a process
(of an `api.Runtime`, for `dif run`), in memory, and drops the oldest. Each
record has the time, flow, failing step, error class, error text (at most 500
characters), the id of the error handler that took the failure (empty if none),
how often the step was tried, the outcome (`handled`: an error route took it;
`failed`: the message failed) and the message and correlation ids. It never
holds the body or headers of the message. The error text comes from the step,
so it may quote the failing system or an option of the step; the shell's table
leaves it out.

```text
> errors orders --last 2

TIME       FLOW     STEP     CLASS                       HANDLER    TRIES   OUTCOME   MESSAGE-ID
────────────────────────────────────────────────────────────────────────────────────────────────
09:14:02   orders   charge   *net.OpError                catch-1        4   handled   0f3a9c…
09:15:40   orders   in       *definition.ContractError   fallback       1   handled   77b1d2…

2 errors; use --output json for the error text and the full ids
```

The shell has `errors [flow] [--last n] [--output json]`, `dif run` serves the
same records as JSON at `/errors` on its monitoring address (`?flow=` and
`?last=`), and Go code calls `api.Errors(flow, last)` (flows loaded without a
runtime) or `Runtime.Errors(flow, last)`. The registry is an `engine.Observer`
(`engine.ErrorRegistry`); `engine.Observers` combines it with the observer of
the [event](#events) sources. Messages that handle an event are not recorded,
as they make no events.

An error route can end in a **dead letter queue**: the `deadletter` step puts
the message, with its `error.*` headers, on an in-memory queue, and another
flow can read it with the source `queue:<name>`. `testdata/examples/deadletter.json` fails
every message (`${bodyAs(BlaBla)}`), retries 3 times 10 seconds apart, then
sends it to the queue `DLQ:68c7aed81e33920007000002`; the caller gets 200 with
the message as it failed. A flow of your own with the source
`queue:DLQ:68c7aed81e33920007000002` and a `log` sink shows what arrives there.

## Steps

The scheme of a step's `uri` selects its processor in the registry
(`steps/registry`): `file:/data/in` is the step `file` with `path` `/data/in`.
Each step has a JSON Schema for its `options` (`steps/impl/schemas/<name>-<kind>.json`,
modelled on the Kamelet properties). When a flow is loaded, every step is
checked:

- a step without a registered processor rejects the flow:
  `no processor for "sftp" (source)`
- options are validated against the schema; defaults are applied and, because
  DIL converted from XML stores numbers and booleans as strings, `"5"` and
  `"true"` are accepted for integers and booleans. Unknown options are errors.
  All problems are reported at once: `step t1: timer: option period: want integer, got "x"; unknown option numbers`
- an option with a fixed set of values (`enum`) accepts them in any case, as the
  Java platform does: `original` is `ORIGINAL`. The step gets the spelling of
  the schema.

The schema validator supports a small JSON Schema subset (`type`, `properties`,
`required`, `additionalProperties`, `enum`, `default`, `minimum`), and DIF's own
key `tier`; a schema using anything else fails registration.

### Step catalog

The catalog is the reference of the steps, one page per step:
**[docs/steps/index.md](docs/steps/index.md)**. Those pages are generated from
the registry (`go run ./cmd/dif catalog --docs docs/steps`), so they always hold
every option with its type, default, allowed values and description, and a test
fails when they drift from the steps. The table below adds notes on behavior that
the generated pages do not have.

- **Tiers.** About 25 steps are the **core** tier: what a newcomer needs first
  (sources such as `message`, `timer`, `file`, `rest`, `https` and `queue`; the
  actions `setbody`, `setheader`, `log`, `mapper`, `validate`, `return`; the
  routers `content`, `filter`, `split`, `aggregate`, `wiretap`, `recipient`; the
  sink `deadletter`, ...). Every other step is **extended**. `catalog --tier core`
  lists them. A step's schema says its tier (`"tier": "core"`; without it,
  extended), per kind: the `rest` source is core, the `rest` action extended.
- **Examples that run.** Every core step has examples, each a complete DIL text
  document with its own `test` declarations, and `go test ./...` runs them all:
  each compiles, validates without errors or warnings, and its tests pass. Print
  one and run it:

  ```text
  $ dif catalog content --example 1 > route-orders.dil
  $ dif test route-orders.dil
  PASS  a rush order goes to the rush queue (flow: route-orders, 0ms)
  PASS  any other order goes to the standard queue (flow: route-orders, 0ms)

  2/2 passed, 0 failed (0ms)
  ```

  Examples are numbered over the kinds of a step in the order of the catalog
  (`catalog file`: the sink's first, then the source's). The built-in ones are
  files, `steps/impl/examples/<name>-<kind>/<n>-<slug>.dil`, whose first line is
  `# <title>`; they are embedded in the binary as the schemas are.
- **Capabilities and effect.** `catalog <step>` and the pages say what a step
  touches outside the process (`net.connect`, `fs.read`, ...; `none` for
  nothing) and what the static checks know of its effect (the body it needs and
  makes, whether it keeps the headers, may choose the reply or drops the
  message). Both are the step's declarations evaluated with the defaults of its
  schema: options can add capabilities (a key file, a trust store) or take some
  away, and an effect that depends on options may differ; `dif describe` lists
  the capabilities of a real flow. A step whose effect needs the options of a
  flow shows none.
- **JSON for tools.** `dif catalog --output json` carries everything: per step
  and kind `name`, `kind`, `pattern`, `title`, `description`, `tier`,
  `aliasOf`/`aliases`, `options` (`name`, `type`, `title`, `description`,
  `default`, `required`, `enum`, `minimum`), `exchanges`, `capabilities` (`[]`
  for none, `null` for a step that declares nothing), `connections`, `effect`
  and `examples` (`title`, `dil`). **The keys are lower case since this
  version; they were capitalised (`Name`, `Options`, ...) before**, so a tool
  that read the old keys must change.
- **Custom steps** registered with `api.RegisterStep` take part as the built-in
  ones do: `"tier": "core"` in their schema, and `Examples` in their
  `stepdef.Definition`.

| Step | Kind | Options (default) | Behavior |
|---|---|---|---|
| `timer:<name>` | source | `period` ms (1000), `repeatCount` (0 or less = unlimited) | Emits the counter 1, 2, 3… as body every period |
| `file:<dir>` | source | `fileName` (all files), `charset` utf-8, `autoCreate` (true), `recursive` (false), `delete` (false), `initialDelay` ms (1000), `delay` ms (500) | Polls the directory; body is the file content, header `file.name` its path relative to the directory, `Content-Type` by its extension (`.json`, `.xml`, `.csv`, `.txt`, `.zip`). Consumed files are deleted or moved to `<dir>/.done`. Names starting with a dot are skipped |
| `file:<dir>` | sink | `fileName` (header `file.name`, else the trace id), `charset` utf-8, `autoCreate` (true), `fileExist` Override\|Append\|Fail\|Ignore (Override) | Writes the body to the file |
| `log` | action | `showHeaders` (false), `showBody` (false), `showException` (no effect yet) | Writes one INFO record `message` to the flow's log with `step`, `message_id` and `trace_id`, the group `headers` with `showHeaders` and `body` with `showBody`. The values of credential headers (`Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, `Api-Key`, `X-Auth-Token`, `X-Access-Token`, `X-Csrf-Token`, `X-Xsrf-Token`, in any case) are shown as `***`; their names stay |
| `setbody` | action | `language` constant\|simple (constant), `expression` ("") | Sets the body |
| `setheader` | action | `name` (required), `language` constant\|simple (simple), `value` ("") | Sets one header; not `body` or `metadata.*` |
| `passthrough` | action | – | Passes the message on unchanged |
| `message:<name>` | source | – | Produces nothing; messages are sent to the flow (`send`) |
| `queue[:<name>]` | source | `transport` (activemq, no effect) | Emits the messages of the in-memory queue `<name>`, by default the one named after its flow id, as they arrive (headers and trace id kept); see [Queues](#queues) |
| `deadletter` | sink | `deadLetterQueue` (DLQ), `connectionFactory` (no effect) | Puts a copy of the message on the in-memory queue `deadLetterQueue`; for error routes |
| `flowlink` | source | `flowId` (the parser fills in the flow's id), `transport` (no effect), `exchange` request-reply\|one-way (request-reply: a sender that waits gets the outcome; one-way: it gets its message back at once) | Emits the messages other flows send to this flow (also called `flowlink-async`); see [Flow links](#flow-links) |
| `flowlink` | action | `targetFlowId` (required), `transport` sync\|direct\|vm\|async\|seda\|activemq (sync; the last two act as async), `exchange` request-reply\|one-way (request-reply; also written `exchangePattern` InOut\|InOnly), `requestTimeout` ms (20000; also written `requestTimout`) | Sends a copy of the message to the flow `targetFlowId`; the step is also called `flowlink-async`, see [Flow links](#flow-links) |
| `service:<name>` | source | – | Implements the named `dil.core.services` capability (at most one provider per canonical service across a program/runtime); see [First-class service contracts](#first-class-service-contracts) |
| `service:<name>` | action or sink | `delivery` processed\|enqueue (processed; `InOnly` only), `requestTimeout` ms (20000), `overflow` fail\|block (fail), `enqueueTimeout` ms (0) | Invokes the named service capability (`InOut` requires `action` and `processed`; `InOnly` supports `action` or `sink`); pre-validates input before channel admission |
| `queue[:<name>]` | action | `targetQueueId` (alternative to URI name), `delivery` processed\|enqueue (processed), `exchange` one-way\|request-reply (one-way; also written `exchangePattern` InOnly\|InOut), `requestTimeout` ms (20000; the designer writes `requestTimout`, which wins), `transport` (activemq, no effect) | Sends a copy to a logical queue; processed waits for the consumer, enqueue returns after buffering; see [Queues](#queues) |
| `topic:<name>` | source | — | Creates an independent subscription while running; paused subscriptions buffer messages; see [Topics](#topics) |
| `topic:<name>` | action | — | Publishes a copy to every active subscription without waiting for processing; see [Topics](#topics) |
| `event:<type>` | source | `flowId` ("": every flow) | Receives the events of the flows of the process: `flow.started`, `flow.paused`, `flow.resumed`, `flow.stopped`, `source.failed`, `exchange.completed`, `exchange.handled`, `exchange.failed`, `step.completed`, `step.failed`, or `*` for all; see [Events](#events) |
| `subscribe:<flow>/<step>` | source | `status` completed\|failed\|any (completed), `from` latest\|beginning (latest), `name`; `flow` and `step` instead of the URI | Receives every message that leaves a step of another flow (or fails there), without that flow knowing. Live without `name` and `from`: at most once, no history needed. With a `name` or `from: "beginning"` it reads the message history from a position of its own: at least once, in order, one at a time; see [Subscriptions](#subscriptions) |
| `https://<host>:<port>/<path>` | source | `matchPrefix` or `matchOnUriPrefix` (false), `exchange` request-reply\|one-way (request-reply; also written `exchangePattern` InOut\|InOnly), `preserveHttpHeaders` (false), `exposeErrors` (false: a failed flow is answered with 500 and only its `Message-Id`), `authenticationPreemptive` (no effect), `serverIdentityFile` (`security/server-identity.p12`), `serverIdentityPassword` | Receives HTTPS requests and replies with the flow's outcome, see [HTTPS](#https) |
| `https://<host>[:<port>]/<path>` | action | `httpMethod` GET\|POST\|PUT\|PATCH\|DELETE\|HEAD\|OPTIONS\|TRACE (GET), `authMethod` None\|Basic (None) with `authUsername` and `authPassword`, `trustStoreFile` (`security/outbound-truststore.p12`), `trustStorePassword`, `connectTimeout` ms (30000), `socketTimeout` ms (30000), `retryRequests` (false) with `retryAttempts` (5) and `retryInterval` ms (30000), `excludeHeaders` (regular expression), `forwardHeaders` ("": with `headers: "scoped"`, the request headers to send on unchanged, see [Headers at the endpoint boundary](#headers-at-the-endpoint-boundary)), `throwExceptionOnFailure` or `useErrorRoute` (false); no effect: `authenticationPreemptive`, `maxTotalConnections`, `connectionsPerRoute`, `useCustomDateHeader`, `sslContextParameters` | Calls the endpoint, written `https://host/path` or, as DIL has it, `https:https://host/path`; the address may hold `${…}` parts, which are evaluated for each message. The response becomes the message, see [HTTPS](#https) |
| `rest` | action | `method` (post), `host` (`https://localhost:9002`), `path` (required), `produces` ("": Content-Type of the request when the message sets none), `consumes` ("": its Accept header), `forwardHeaders` (""), `trustStoreFile`, `trustStorePassword`, `socketTimeout` ms (30000), `throwExceptionOnFailure` (true) | Calls `host`/`path` as the https action does |
| `graphql` | action | `url` (or `graphql:<url>`), `query` ("": the body), `variables` (a JSON object), `accessToken` (bearer), `trustStoreFile` ("": the system's roots), `socketTimeout` ms (30000) | Posts the query as JSON and replaces the body with the response; an error status fails the message |
| `smtp:<host>:<port>`, `smtps:<host>:<port>` | action | `to` (required; commas or semicolons), `from` (username), `replyTo`, `subject` (the header `subject` overrides it), `exchangeBodyAs` body or attachment (body), `emailBody`, `contentType`, `username`, `password` (else `DIF_SMTP_PASSWORD`), `accessToken`, `trustStoreFile` ("": the system's roots), `timeout` ms (30000) | Sends the message as an email and passes it on unchanged: the body is the text, or, with `emailBody` or `exchangeBodyAs` attachment, attached (named after `file.name`) to the text `emailBody`. smtp requires STARTTLS, smtps uses TLS from the start; it logs in with PLAIN (password) or XOAUTH2 (accessToken), else not at all |
| `setheaders:message:<name>` | action | `expression`, `writeAsString` (false) | Sets all headers of the core message `<name>` (`dil.core.messages`); each header's `language` is constant, simple (default), xpath or jsonpath. A jsonpath header is the value the path selects in the body (several values: a list `[a, b]`); with `writeAsString` it is written as JSON, so a text has its quotes |
| `base64totext` | action | – | Decodes a base64 body to text (whitespace ignored, padding optional) |
| `texttobase64`, `binarytobase64` | action | – | Encodes the body as base64, without line breaks |
| `base64tobinary` | action | – | Decodes a base64 body like `base64totext`, but the body becomes the bytes, not text, so a binary file stays exact for the steps after it |
| `setbodyasstring` | action | – | Makes the body a string: bytes become their text, a decoded JSON body its JSON |
| `repeater[:<name>]` | source | `period` ms (10000), `repeatCount` (0 or less = unlimited) | The timer source with Camel's repeater defaults |
| `quartz:<name>` | source | `cron` (required), `timeZone` (local) | Emits a message without a body, with header `quartz.firetime` (RFC 3339), at every time the Quartz cron expression matches: `seconds minutes hours day-of-month month day-of-week [year]`, e.g. `0 0 3 * * ?` (03:00 daily). Supports `*`, `?`, values, ranges, steps, lists and names (`JAN`, `MON`; day-of-week 1–7 is SUN–SAT); not `L`, `W`, `#` or a year other than `*`. Times missed while the flow is busy or paused are skipped. Daylight saving time: a time that does not exist that day is skipped (as in Quartz), and a fixed time fires once when the clocks go back |
| `rest` | source | `method` get, post, put, delete, patch, head, … (get), `path` (required), `produces` (""), `consumes` (no effect), `exchange` request-reply or one-way (request-reply; also written `exchangePattern` InOut or InOnly), `address` (0.0.0.0:9002), `exposeErrors` (false), `serverIdentityFile`, `serverIdentityPassword` | Receives HTTPS requests with one method on a path of the REST address and replies with the flow's outcome; `produces` is the reply's Content-Type when the message sets none. See [HTTPS](#https) |
| `counter[:<name>]` | source | `start` (1), `numbers` (1; 0 or less = unlimited), `period` ms (10000) | Emits `start`, `start`+1, … as body every period, with `Content-Type` text/plain |
| `setoneway`, `setfireandforget` | action | – | Kept for compatibility: makes the exchange one-way, a waiting sender gets its reply now. Set `exchange: "one-way"` on the source, or use `return(detach: true)`; see [Exchange patterns](#exchange-patterns) |
| `setrequestreply`, `settwoways`, `setrequestandreply` | action | – | Kept for compatibility: keeps the exchange request-reply, the default, so it can be removed |
| `return` | action | `language` simple\|constant (simple), `expression` ("": the message as it is), `status` success\|error (success), `detach` (false) | Chooses the reply of the exchange: the message, or with the body of `expression`. The message itself passes on unchanged. By default the reply is fixed here and the sender gets it when the flow is done; with `detach` the sender gets it now and the flow goes on without it. With `status` error the reply is a failure whose text is the reply's body (an https source answers 500). See [Exchange patterns](#exchange-patterns) |
| `removeheaders` | action | `pattern` (required), `excludePattern` ("") | Removes the headers matching `pattern` but not `excludePattern`: an exact name, a prefix ending with `*` or a regular expression, case-insensitive. Never removes the body or `metadata.*` |
| `replace` | action | `regex` (required), `replaceWith` (""), `flags` (`i`, `m`, `s`, comma-separated), `group` (0) | Replaces every match in the body; `$1` in `replaceWith` inserts a group. With `group` > 0 only that group of each match is replaced |
| `simplereplace` | action | – | Evaluates the body as a simple expression: `${header.<name>}` in the body becomes the header's value |
| `zip` | action | – | Zips the body as one file named after `file.name` (else the trace id); sets `file.name` to `<name>.zip` and `Content-Type: application/zip` |
| `unzip` | action | – | Extracts the one file of a zip body; `file.name` becomes its name and `Content-Type` is set by its extension (as the file source does) or removed. An archive with several files fails the message (that needs a splitter) |
| `validate` | action | `schema` (inline JSON Schema) or `schemaFile` (path) | Validates a JSON body against the schema; an invalid message fails with every problem, e.g. `body is not valid: /id: want integer, got string; /: missing required property lines`. Supports `type`, `properties`, `required`, `additionalProperties`, `items`, `enum`, `const`, `minimum`, `maximum`, `exclusiveMinimum`, `exclusiveMaximum`, `minLength`, `maxLength`, `pattern` and `minItems`/`maxItems`; a schema with any other keyword (`$ref`, `oneOf`, `format`, …) is rejected when the flow is loaded |
| `throttle` | action | `maxRequests` (required), `timePeriod` ms (1000) | Lets at most `maxRequests` messages pass per `timePeriod` (sliding window); the others wait |
| `encoder` | action | `originCharset` (UTF-8), `targetCharset` (UTF-8) | Converts the body between UTF-8, ISO-8859-1 (also `ISO8859_1`), US-ASCII and windows-1252 (`CP1252`); names are not case sensitive. Characters the target cannot hold become `?`; the five bytes windows-1252 leaves undefined (0x81, 0x8D, 0x8F, 0x90, 0x9D) decode to U+FFFD |
| `setuuid` | action | `headerName` (UUID), `generator` (no effect) | Sets the header to a new random UUID (version 4) |
| `setbodybyheader` | action | `headerName` (required) | Replaces the body with the header's value, as it is (empty if not set) |
| `setheaderbybody` | action | `headerName` (required; not `body` or `metadata.*`) | Sets the header to the body, as it is |
| `delay` | action | `milliseconds` (5000) | Holds the message, then passes it on; a forced stop does not wait |
| `logger` | action | `loggingLevel` TRACE\|DEBUG\|INFO\|WARN\|ERROR\|OFF (INFO), `language` constant\|simple (simple), `expression` (`${body}`) | Writes a record `logger` with `step`, `text` (the expression's value), `message_id` and `trace_id` to the flow's log at the level (TRACE is below DEBUG; a log that leaves out the level leaves out the record; nothing with OFF) and passes the message on |
| `simplevalidator` | action | `expression` (required: a simple condition) | Passes the message on when the condition holds, else fails it with `validation failed: <condition>` |
| `guard` | action | `language` simple\|xpath\|jsonpath (simple), `expression` (required), `message` (""), `interceptor` (""), `targetStep` ("") | Passes the message on when the condition holds, else fails with `*definition.GuardError` |
| `wastebin` | action or sink | – | Drops the message: the steps after it never get it |
| `jsonvalidator:ref:<resource>` | action | – (the schema is the DIL resource) | Validates a JSON body against the JSON Schema in `dil.core.resources`, as `validate` does |
| `xslt:ref:<resource>` | action | – (the stylesheet is the DIL resource), `path` (a stylesheet file instead, read when the flow is built) | Transforms an XML body with an XSLT 2.0/3.0 stylesheet (1.0 stylesheets run too, as a literal `html xsl:version="1.0"` stylesheet does), by `github.com/knroy/go-xml`. The headers of the message that are text, numbers or booleans are the values of the top-level `xsl:param` of the same name, as in Camel. `xsl:include`, `xsl:import`, `document()` and `unparsed-text()` are closed. The output follows Saxon where go-xml follows the specification: indented by three spaces, and `<!DOCTYPE HTML>` before an `html` result without `version` or `html-version`. A stylesheet that does not compile fails the build; a body that is no XML, or `xsl:message terminate="yes"`, fails the message; `xsl:message` goes to the flow's log, as an INFO record `xsl:message` with `step` and `text` |
| `velocity:ref:<resource>` | action | – (the template is the DIL resource), `path` (a template file instead, read when the flow is built) | Replaces the body with the result of a Velocity template, as Camel's velocity component does. DIF has its own interpreter for a subset of the language: `##`, `#* *#` and `#[[ ]]#`; the references `$x`, `${x}`, `$!x` with `.property`, `[index]` and the methods `length size isEmpty trim toUpperCase toLowerCase toString equals equalsIgnoreCase startsWith endsWith indexOf replace substring contains get containsKey keySet values`; `#set($x = expression)`; `#if`, `#elseif`, `#else`; `#foreach($x in list)` with `$foreach.index\|count\|hasNext\|first\|last` and `$velocityCount`; expressions with strings (`"..."` expand references, `'...'` do not), numbers, lists `[a, b]`, ranges `[1..3]`, `! * / % + - < <= > >= == != && \|\|`. `#macro`, `#parse`, `#include`, `#define`, `#evaluate`, `#break`, `#stop` and any other method fail the build, naming the line. Variables: `$body` (text), `$headers` (the headers; names are not told apart by case, as in Camel), `$in` and `$request` (both `body` and `headers`). A reference without a value is written as it stands, as in Velocity; a line with only a directive leaves no line behind; the result is limited to 64 MB |
| `schematron:ref:<resource>` | action | – (the schema is the DIL resource), `path` (a schema file instead, read when the flow is built) | Checks an XML body against ISO Schematron rules, as Camel's schematron component does. The body goes on unchanged; the header `CamelSchematronValidationStatus` is `SUCCESS`, or `FAILED` when an assert does not hold, and `CamelSchematronValidationReport` holds the report in SVRL (failed asserts and successful reports with their location and text). A body that is not XML fails the message. The tests and contexts are XPath 2.0 (`xs:` is predeclared, `ns` declares other prefixes). Supported: `ns`, `let` (schema, pattern and rule), `pattern`, `rule` (a node fires only the first matching rule of a pattern), `assert`, `report`, `value-of` and `name` in the text. A report that holds is no failure. Abstract patterns and rules (`is-a`, `extends`), `include` and phases fail the build |
| `xmlvalidator:ref:<resource>` | action | – (the schema is the DIL resource), `path` (a schema file instead, read when the flow is built) | Validates an XML body against an XML Schema (1.0 and 1.1, by `github.com/knroy/go-xml`). A valid message passes on unchanged. As on the platform an invalid one does not fail: its body becomes `org.apache.camel.processor.validation.SchemaValidationException: Validation failed with N errors:` and one line per problem (code, path, line and column), so that a router after the step can test the body for `SchemaValidationException`. A body that is no XML is invalid too. `xs:import` and `xs:include` are closed. A schema that does not load fails the build (a type written without a prefix that names nothing is only found when a message is validated) |
| `soap:http(s)://<host>[:<port>]/<path>` | action | `action` (the operation; default the first element of the body), `extract` (false), `smart` (true), `params` (`wsdl` in any case, the query that fetches the WSDL; else a query added to every call), `headers` (JSON array `[{name, value, attrs: [{name, value}]}]`: SOAP header elements; an attribute without a value is left out), `httpHeaders` (JSON array `[{name, value}]`), `auth` (base64 of `user:password`, sent as Basic), `token` (Bearer, unless `auth`), `trustStoreFile`, `trustStorePassword`, `socketTimeout`, `connectTimeout` | Calls a SOAP 1.1 service. The body is the payload of the operation, such as `<GetPhoneTypes/>`; it goes in an envelope (with the `headers`) in a POST with `Content-Type: text/xml`, a `SOAPAction` and the `httpHeaders`. A body that already is an Envelope is sent as it is. With `smart` the WSDL (the address with `?wsdl`, read once and kept; a failure fails the message and is tried again with the next) gives the namespace of the operation, which a payload without one gets as its default namespace, and the SOAPAction of the operation; without `smart` the `action` is the SOAPAction. The answer replaces the body as it came; with `extract` it is the first element of the SOAP body after an XML declaration, with the namespace declarations it uses. `http.status` and `Content-Type` are set. A status of 300 or more, and with `extract` a SOAP fault, fail the message, with the `faultstring`. The headers of the message are not sent. The platform's component is not open: this follows its flows and their expected answers, and no flow could be compared with the real services (they are on the internet) |
| `as2` | source | `serverPortNumber` (9002), `address` (all), `requestUriPattern` (`*`; a path, or a prefix that ends in `*`), `as2MessageStructure` (what a message must have: `SIGNED`, `ENCRYPTED`, … require a valid signature or encryption), `decryptingPrivateKey`, `signingPrivateKey`, `signingCertificateChain`, `validateSigningCertificateChain` (PEM text, an `http(s)://` address of PEM, or a PEM or PKCS#12 file), `password` (of a PKCS#12 file), `serverFqdn`, `serverIdentityFile` and `serverIdentityPassword` (TLS; plain HTTP without), `as2From`, `as2To`, `alias`, `keyAlias`, `flowNameAsEndpoint`, `messageStructure` (accepted, no effect), and the timeout and trust store options | Receives documents by AS2 (RFC 4130), as the platform's as2 source does with Camel's AS2 server: an HTTP server that decrypts, verifies the signature, decompresses and makes a message of each document (body: the document, text if it is UTF-8, else bytes; `Content-Type`, `file.name`, `AS2-From`, `AS2-To`, `AS2-Message-Id`, `Subject`, `AS2-Signed`, `AS2-Encrypted`, `AS2-Compressed`, `AS2-Signer`). The receipt (MDN) answers in the same exchange once the flow has processed the message: `processed`, or `processed/Error: …` (`decryption-failed`, `authentication-failed`, `insufficient-message-security`, `decompression-failed`, `unexpected-processing-error`); it is signed when the sender asks and `signingPrivateKey` is set. Without `validateSigningCertificateChain` any valid signature passes, which proves the message whole, not who sent it. Keys are read when the first message comes, so an address of the platform's key service is not needed to build a flow. Not supported: asynchronous receipts (the receipt is in the response whatever the sender asked), RSA-OAEP, ciphers other than AES-CBC and 3DES-CBC. No CMS library is used: DIF's own (`cms.go`, standard library) is checked against `openssl cms` and `openssl smime` in both directions, in DER and BER, in the tests |
| `as2` | action | `hostName` (required), `targetPortNumber` or `port`, `requestUri` or `uri`, `as2From` and `as2To` (required), `subject`, `ediMessageContentType` (else `messageContentType`, else `application/edifact`), `as2MessageStructure` (PLAIN; SIGNED, ENCRYPTED, SIGNED_ENCRYPTED, PLAIN_COMPRESSED, SIGNED_COMPRESSED, ENCRYPTED_COMPRESSED, ENCRYPTED_COMPRESSED_SIGNED), `signingAlgorithm` (SHA256WITHRSA; also SHA1, SHA384, SHA512), `encryptingAlgorithm` (AES128_CBC; also AES192_CBC, AES256_CBC, DES_EDE3_CBC), `certificateForSigning` (private key and certificate), `certificateForEncrypt` (the partner's certificate), `password`, `mdn` sync\|none (sync), `dispositionNotificationTo`, `sslContext`, `keyAlias` (accepted, no effect), and the timeout and trust store options | Sends the body to a partner by AS2: compressed, then signed, then encrypted as the structure says, in a POST (https for port 443 or 8443 and with `sslContext`, else http). The body goes on; the headers `AS2-Message-Id`, `AS2-MDN-Disposition`, `AS2-MDN-Signed` and `http.status` are set. The receipt is required, has to say `processed`, has to have the integrity check (MIC) of what was sent, and when `certificateForEncrypt` is set has to be signed by that certificate if it is signed. A `subject` header of the message overrides the option. The headers of the message are not sent |
| `imaps:<host>[:<port>]` | source | `username` (required), `password` (env `DIF_IMAPS_PASSWORD`), `authenticationType` basic\|oauth (basic), `accessToken` (with oauth; `@{name}` is the tenant variable `name`, looked up for every poll, as an oauth2token step keeps it), `tenantDbName` (default), `content` body\|both (body), `folderName` (INBOX), `unseen` (true), `fetchSize` (10; 0 or -1 for all), `searchSubject`, `searchBody`, `searchFrom`, `searchTo`, `delay` (60000), `initialDelay` (1000), `socketTimeout`, `trustStoreFile`, `trustStorePassword` | Polls a mailbox of an IMAP server over TLS (port 993), with `github.com/emersion/go-imap/v2`, and makes a message of every unseen email that matches the search options, the oldest first. The body is the text of the email (the first `text/plain` part, else `text/html`, in UTF-8); the headers are `Subject`, `From`, `To`, `Cc`, `Date` (decoded), `mail.messageId` and `mail.uid`; the email's own Message-ID and Reply-To are not headers, as they would overwrite DIF's identity. With `content` `both` the attachments (and attached emails) are headers too, `attachment.<file name>` as bytes, and `attachments`, the names. An email is marked as seen once the flow has processed it; one the flow failed on stays unseen and comes again. A login is `LOGIN`, or with `oauth` XOAUTH2, as Gmail wants it. Not done: the platform's `bridgeErrorHandler`, which sends a failure to connect to the flow's error route (here a failed poll is logged and tried again), and attachments as a Camel concept (DIF has none). Tested against an in-process IMAP server over TLS, not against Gmail |
| `sql` | action | `query` (required; a simple template, usually `${body}`), `connectionType` (required: `postgres`, `mysql8` (also `mysql`, `mysql5`, `mariadb`), `sql_server`, `oracle`), `host` (required), `port` (the default of the database), `database` (for oracle the service name), `username`, `password` (env `DIF_SQL_PASSWORD`), `useSSL` (false), `tlsVersion` (the one version to use, such as `TLSv1.2`; empty: 1.2 or later), `trustStoreFile`, `trustStorePassword`, `socketTimeout`, `connectTimeout`, `escapeChars` (no effect) | Runs an SQL statement. `query`, `host`, `port`, `database`, `username` and `password` are simple templates evaluated for each message, so a flow can take them from the headers (`${header.DB_Host}`); the handles are kept per connection (at most 32), and closed after a minute without use. A final `;` is left out. A statement that returns rows (it starts with `SELECT`, `WITH`, `SHOW`, `DESCRIBE`, `EXPLAIN`, `VALUES` or `TABLE`, or has `RETURNING`) makes the body `<ResultSet><ResultSize>n</ResultSize><Results><Result><column>value</column>…</Result>…</Results></ResultSet>` (`<Results/>` for none), as the platform's expected answers show: an element for each column, a NULL as an empty element, characters of a column name that an XML name cannot hold left out (`version()` is `version`), dates as `2023-03-21`, moments as `2023-03-21 10:30:05.12`, binary data that is no text in base64. Another statement leaves the body. Either way the headers `numberOfRecords` (rows, or rows changed) and `hasErrors` (`false`: a statement that fails fails the message) are set. Drivers: pgx, go-sql-driver/mysql, go-mssqldb, go-ora (pure Go), each in a file of its own (`steps/impl/sql_<database>.go`). Not verified against real servers; the tests use a fake `database/sql` driver. `escapeChars` is accepted but ignored: the platform escapes characters in a way the flows' answers do not explain. A flow whose connection comes from platform flow properties (no `host`) does not build |
| `sql2` | action | `query` (required), `dataSource` (the id of a connection in `dil.core.connections`, legacy or a typed `sql` one), `connection` (the keys of that connection as JSON: `dbtype` `postgres`\|`mysql`\|`sqlserver`\|`oracle`, `dbname`, `host`, `port`, `username`, `password`; the DIL parser fills it from `dataSource`), `useSSL`, `tlsVersion`, `trustStoreFile`, `trustStorePassword`, `socketTimeout`, `connectTimeout` | Runs an SQL statement with parameters, as Camel's SQL component does: `:#name` is the header `name` (any case; a header that is missing fails the message) and `:#${expression}` a simple expression. They are sent as parameters, never written into the statement; text in quotes has none. The body and headers are as with `sql` |
| `fileenrich:<dir>` | action | `fileName`, `include`, `exclude` (regular expressions on the name), `recursive` (false), `binary` (false), `charset` UTF-8, ISO-8859-1 or US-ASCII (utf-8), `delete` (false) | Replaces the body with the content of the first file (by name) the options select, and sets `file.name` and Content-Type; without one the message passes on unchanged. The file stays unless `delete` |
| `ftp:<host>[:<port>]/<dir>` | source | `recursive`, `fileName`, `include`, `exclude` (regular expressions on the whole name), `binary`, `charset` (utf-8), `sortBy` (name; `file:name`, `reverse:file:name`, `file:modified`, `reverse:file:modified`), `delete`, `move` (.archive), `moveFailed` (.error), `readLock` none\|changed, `delay`, `initialDelay` (60000), `maxMessagesPerPoll` (1; 0 or -1 for all), `autoCreate` (true), `userName`, `password` (env `DIF_FTP_PASSWORD`/`DIF_SFTP_PASSWORD`), `disconnect` (true), `socketTimeout` (30000), `passiveMode` (true; false is rejected) | Polls an FTP directory and produces a message per file; see [FTP, FTPS and SFTP](#ftp-ftps-and-sftp) |
| `ftp:<host>[:<port>]/<dir>` | sink | `fileName`, `binary`, `charset`, `autoCreate` (true), `fileExist` Override\|Append\|Fail\|Ignore (Override), `implicit` (false; true is rejected, use `ftps`), `passiveMode`, `userName`, `password` (env `DIF_FTP_PASSWORD`/`DIF_SFTP_PASSWORD`), `disconnect` (true), `socketTimeout` (30000) | Writes the body to a file in the directory |
| `ftpenrich:<host>[:<port>]/<dir>` | action | `recursive`, `fileName`, `include`, `exclude` (regular expressions on the whole name), `binary`, `charset` (utf-8), `sortBy` (name; `file:name`, `reverse:file:name`, `file:modified`, `reverse:file:modified`), `delete`, `move` (.archive), `moveFailed` (.error), `readLock` none\|changed, `abortMode` (false), `autoCreate`, `maxMessagesPerPoll` (no effect), `passiveMode`, `userName`, `password` (env `DIF_FTP_PASSWORD`/`DIF_SFTP_PASSWORD`), `disconnect` (true), `socketTimeout` (30000) | Replaces the body with the content of the first file; moves or deletes it afterwards |
| `ftps:<host>[:<port>]/<dir>` | source | as the `ftp` source, and `implicit` (false), `trustStoreFile`, `trustStorePassword` | The `ftp` source over TLS; env `DIF_FTPS_PASSWORD` |
| `ftps:<host>[:<port>]/<dir>` | sink | as the `ftp` sink with `implicit`, and `trustStoreFile`, `trustStorePassword` | The `ftp` sink over TLS |
| `ftpsenrich:<host>[:<port>]/<dir>` | action | as `ftpenrich`, and `implicit`, `trustStoreFile`, `trustStorePassword` | `ftpenrich` over TLS |
| `smb://[<user>@]<host>[:<port>]/<share>[/<dir>]` | source | as the `sftp` source without the key and host key options (`passiveMode` too); and `domain`, `userName` (or `DOMAIN\user`, or the user of the URI), `password` (env `DIF_SMB_PASSWORD`) | The `sftp` source on a share of a Windows (SMB 2/3) file server, by `github.com/hirochachacha/go-smb2` (pure Go): the first part of the path is the share, a backslash is a slash. Login is NTLM. `readLock` `changed` only takes a file that has not changed since the last poll. An address with `${...}` in it, such as `smb://${header.User}@${header.Host}/…`, is not supported: the address is fixed when the flow is built |
| `smb://[<user>@]<host>[:<port>]/<share>[/<dir>]` | action or sink | as the `sftp` sink without the key and host key options; and `domain` | Writes the body to a file, as the `sftp` sink does; as an action (the platform's flows have it so) it passes the message on unchanged. The go-smb2 wire code is not tested against a server (none exists in Go); the steps' logic is tested through a fake share on the local disk, with the same tests as ftp and sftp |
| `smbenrich://[<user>@]<host>[:<port>]/<share>[/<dir>]` | action | as `sftpenrich` without the key and host key options; and `domain` | `sftpenrich` on an SMB share |
| `sftp:<host>[:<port>]/<dir>` | source | as `ftp`, and `privateKey` (a file), `privateKeyPassphrase` (env `DIF_SFTP_PRIVATE_KEY_PASSPHRASE`), `knownHostsFile`, `strictHostKeyChecking` (true); `passiveMode` has no effect | Polls an SFTP directory |
| `sftp:<host>[:<port>]/<dir>` | sink | as the `ftp` sink, with the `sftp` connection options | Writes the body to a file |
| `sftpenrich:<host>[:<port>]/<dir>` | action | as `ftpenrich`, with the `sftp` connection options | Replaces the body with the content of the first file |
| `settenantvariable:<name>` | action | `language` simple, constant, xpath or jsonpath (simple), `value`, `tenantDbName` (default); `encrypt`, `protectedValue`, `groupName`, `flowName` (no effect) | Sets the tenant variable to the value. DIL carries the value in base64 (`dGVzdA==` is `test`); the DIL parser decodes it, and takes a value that is no base64 text as it is. Tenant variables are kept in the store `tenant.<tenantDbName>` of the runtime the flow is loaded in, in memory unless a program declares that store; see [Stores](#stores) |
| `gettenantvariable:<name>` | action | `headerName` (required), `tenantDbName` (default) | Sets the header to the tenant variable ("" if not set) |
| `removetenantvariable:<name>` | action | `tenantDbName` (default) | Removes the tenant variable |
| `store:<name>` | action | `operation` get\|put\|remove (required), `key` (required; a simple expression, such as `${header.orderId}`), `value` (put; a simple expression, `${body}`), `headerName` (get), `default` (get; a simple expression) | Works on an entry of a store that `dil.core.stores` declares; see [Stores](#stores). `put` keeps the value with its type; a new key in a full store fails. `get` sets `headerName`, or else the body, to the value; a key that is not set changes nothing, unless `default` gives the value. `remove` removes the entry. A name that no declaration the flow sees has fails when the flow loads |
| `oauth2token:<id>` | sink | `tokenName` (required: tenant variables, separated by commas), `tenantDbName` (default), `expiryDelay` (60 seconds), `tokenUrl` and `clientId` (both needed to create the step), `grantType` client_credentials\|refresh_token (refresh_token if a refresh token is set, else client_credentials), `clientSecret`, `refreshToken`, `scope`, `clientAuthentication` basic\|post (basic), `trustStoreFile`, `trustStorePassword`, `socketTimeout` | Fetches an OAuth2 access token and sets it in each variable of `tokenName` and in the same name with the suffix `_Temp`. A message that reaches the sink renews the token only if it expires within `expiryDelay`, so a repeater in front of it is a token service. The Java platform keeps the endpoint and credentials in the tenant's OAuth configuration, and the flows name only the token. DIF takes `tokenUrl`, `clientId`, `clientSecret`, `refreshToken` and `scope` from the option, else from the environment variable `DIF_OAUTH2_<TOKEN>_<SETTING>`, where `<TOKEN>` is a name in `tokenName` in capitals (other characters as `_`; the names are tried in turn) and `<SETTING>` is `TOKEN_URL`, `CLIENT_ID`, `CLIENT_SECRET`, `REFRESH_TOKEN` or `SCOPE`, else from `DIF_OAUTH2_<SETTING>` for all tokens. Each variable has a `_FILE` companion for a mounted secret. For `OauthTokenGoogleDrive`: `DIF_OAUTH2_OAUTHTOKENGOOGLEDRIVE_TOKEN_URL`, `..._CLIENT_ID`, `..._CLIENT_SECRET` and `..._REFRESH_TOKEN`. A flow without them does not load, and the error names the variables |
| `googledrive:<folderId>` | source | `accessToken` (required; `@{name}` is replaced by the tenant variable `name` at each call), `filterFiles` (a file name), `moveTo` (.done), `gSuiteFiles` Ignore, `initialDelay` (1000), `delay` (5000), `tenant` (default), `flowId` (no effect), `trustStoreFile`, `trustStorePassword`, `socketTimeout` | Polls a Google Drive folder with the Drive v3 API and produces a message per file: the body is the content, the headers are `file.name` and `googledrive.id`. Subfolders and Google's own formats (Docs, Sheets, ...) are skipped. A consumed file is moved to the subfolder `moveTo`, which is created if needed. A failed poll, such as one before the token exists, is logged and tried again |
| `googledrive:<folderId>` | action | `accessToken` (required), `fileName`, `fileExist` Override\|Fail\|Ignore (Override), `tenant` (default), `flowId` (no effect), `trustStoreFile`, `trustStorePassword`, `socketTimeout` | Writes the body to a file in the folder and sets `googledrive.id`. The name is `fileName`, else the header `file.name`, else `CamelFileName`; the file's Content-Type is the message's. Override replaces the content of a file with that name |
| `setcookie` | action | `name`, `domain` (both required), `value`, `path` (/), `isSecure` (false) | Adds a cookie to the cookie store, which the https and rest actions send to its domain (and subdomains) and path |
| `removecookie` | action | `name` (required), `domain` | Removes the cookies with the name and domain from the cookie store |
| `multipart` | action | `fname` (required), `formFields` (a JSON object of text fields); `contentType` (no effect) | Makes the body a multipart/form-data body: a part `fname` with the body (a file named after `file.name`, with its Content-Type), then the form fields |
| `editoxml` | action | `segment` (LB: a line break), `field` (~), `component` (^), `subComponent` (!) | Converts delimited EDI into XML: `<edi-message>` with `<delimiters>` and an element per segment, named after its first field, holding `<field.N>`, `<component.N>` and `<sub-component.N>` |
| `xmltoedi` | action | – | Converts that XML back into EDI, with its `<delimiters>` |
| `wiretap` | router | – | Sends a copy to the link with rule `wiretap` (detached), then the message along the other link |
| `recipient` | router | `parallelProcessing` (false), `maxConcurrency` (0), `branchTimeout` ms (0), `failFast` (true) | Sends a copy to every link, in order (or concurrently when `parallelProcessing` is true, joining all branches before returning); the outcome is the last one's |
| `content` | router | `expression`, `namespace` (no effect; the conditions are on the links) | Sends the message along the first link whose condition (`language`, `expression`) holds, else along the link without a condition; with none, the message stops |
| `filter` | action | `language` simple\|xpath\|jsonpath (simple), `expression` (required) | Passes the message on when the condition holds, else stops it |
| `split` | router or action | `language` xpath\|jsonpath\|tokenize\|xtokenize\|simple (xpath), `expression` (required), `parallelProcessing` (false), `maxConcurrency` (0), `branchTimeout` ms (0), `failFast` (true); `streaming`, `exchangePattern` (no effect yet) | Sends each part of the body along the link with rule `split`, with headers `split.index`, `split.size` and `split.complete` (concurrently when `parallelProcessing` is true, joining all parts first); then the message itself along the other link, if any. The parts: for xpath the selected nodes (an element as XML), for jsonpath the selected values as JSON (strings as is; one selected array is split), for tokenize what lies between the occurrences of the text, trimmed and not empty, for xtokenize the elements of an XML path (`//product`, or just a name), for simple the elements of the list the expression gives (`${body.split(',')}`) or the parts of a text between commas. An xpath or jsonpath with `${...}`, such as `${header.expression}`, is evaluated for every message |
| `enrich` | router | `enrichType` override\|xml\|json (xml; the designer also writes it as `enrichMethod` or `enrichFileType`, which win), `useErrorRoute` (true), `parallelProcessing` (false), `maxConcurrency` (0), `branchTimeout` ms (0), `failFast` (true), `attachmentName` (no effect) | Content enricher: sends a copy along the link with rule `enrich`, merges what comes out into the message and sends that along the other link. `override`: the enrichment (body and headers) replaces the message; `xml`: its root element is appended inside the body's root element; `json`: its members are set in the body's object (the message keeps its headers). When the enrichment fails (including a `branchTimeout` when `parallelProcessing` is true), the message fails with that error (so the flow's error route can take it), or with `useErrorRoute` false continues without it and the error is logged |
| `aggregate` | action | `aggregateType` xml\|text/xml\|application/xml\|json\|application/json (xml), `completionSize` (0), `completionTimeout` (0), `completionInterval` (0), the last two in milliseconds, `correlationKey` (a simple expression), `store` (a store's name) | Collects messages. A group is complete with the last part of a split (`split.complete`), with `completionSize` messages, when `completionTimeout` has passed since its last message came, and every `completionInterval`. The complete group is released as a message of its own, made from the group's last message (a new message ID, caused by it, without the split headers), with the aggregate as body; it goes on along the link and what comes of it is ignored (a failure is logged, or, when a timer completed the group, handled by the flow's error route). The message that came in carries on as it came, so a request gets its reply at once. A body that is not XML or JSON fails when it comes in. Without `correlationKey` there is one group at a time (the Kamelet correlates all messages); with it, the messages whose key has the same value make a group, and each group completes on its own (`completionInterval` completes all of them). Without a timer a new split (`split.index` 0) starts its group anew. A group that is not complete when the flow stops is lost, unless `store` names a store that keeps the groups; see [Stores](#stores). Inside the `split` route of a `splitandaggregate`, the aggregate's type decides how that aggregates the parts |
| `splitandaggregate` | router | as `split` (`expression` may be on the split link instead), and `aggregateType` | Splits the body, sends each part along the link with rule `split` (concurrently when `parallelProcessing` is true), aggregates what comes out in input part order (a gatherer) and sends the message with the aggregate along the other link; with nothing to split the message goes on as it is. A failed part fails the message (cancelling sibling parts when `parallelProcessing` and `failFast` are true) |
| `splitwithnamespace` | router or action | as `split` with `language` xpath only, and `nsprefix` and `namespace` (given together) | `split` whose xpath may use the prefix `nsprefix`, which stands for `namespace` (`/root/h:table`); an element is written with the declarations its names need |
| `splitandaggregatewithnamespace` | router | as `splitandaggregate` with `language` xpath only, and `nsprefix` and `namespace` | `splitandaggregate` whose xpath may use the prefix `nsprefix` |
| `if` | router or action | – (the condition is on the link with rule `if`) | Sends the message along the `if` link when its condition holds, else along the link without a condition; as an action the message stops there |
| `loop` | router or action | `language` simple\|constant (simple), `expression` (1), `copy` (false); the link with rule `loop` may set both | Sends the message along the `loop` link the given number of times, each round with the message the round before produced (with `copy`: a copy of the message as it entered) and headers `loop.index` (from 0) and `loop.size`; then along the other link, if any. As an action the rest of the flow runs once per round |
| `dowhile` | router or action | `language` simple\|xpath\|jsonpath (simple), `expression`, `maxLoops` (1000), `copy` (no effect); the link with rule `dowhile` may set the condition | Sends the message along the `dowhile` link as long as the condition holds for it (checked before every round, at most `maxLoops` times), with header `loop.index`; then along the other link, if any |

Aggregates are, for XML, the parts' root elements in `<Aggregated>…</Aggregated>`
after an XML declaration and, for JSON, an array of the parts.

Camel keeps the round of a loop in the exchange property `CamelLoopIndex`, so
`${header.CamelLoopIndex}` in `testdata/examples/experimental/loop.json` is empty there
and in DIF alike; DIF has no exchange properties and sets the headers
`loop.index` and `loop.size` instead, as `split` sets `split.index`.

Language `constant` is the literal text. Language `simple` is the simple
language of Camel (camel-core-languages 4.x), built on the standard library: text
with `${...}` references in it, which may be nested, as in
`${uppercase('Hello ${body}')}`. The expression of a flow is trimmed first, as
Camel's DSL does; the body of a message that `simplereplace` evaluates is not.

| Reference | Value |
|---|---|
| `${body}`, `${bodyAs(String)}`, `${in.body}` | the body; `${bodyAs(<type>)}` with another type loads but fails the message when evaluated, as the conversion does in Camel (`deadletter.json` relies on it) |
| `${header.<name>}`, `${headers.<name>}`, `${header:<name>}`, `${header[<name>]}` | the header. Names are not told apart by case (the https source writes a request header `condition` as `Condition`). A name with dots, such as `file.name`, is a name as a whole |
| after a value: `.trim()`, `.length`, `.substring(2)`, `.replaceAll(re,repl)`, `.toUpperCase()`, `.split(',')[1]`, ... | the methods of Java's String, List and Map that flows use (OGNL); `?.` stops at nothing |
| `${random(<max>)}`, `${random(<min>,<max>)}` | an integer from min (default 0) up to max |
| `${date:now:<format>}`, `${date-with-timezone:now:<zone>:<format>}` | the current time; `<format>` is a Java date format such as `yyyy-MM-dd HH:mm:ss`, `<zone>` an IANA zone such as `Europe/Amsterdam` |
| `${capitalize(x)}`, `${uppercase(x)}`, `${lowercase(x)}`, `${trim(x)}`, `${normalizeWhitespace(x)}`, `${quote(x)}`, `${safeQuote(x)}`, `${unquote(x)}`, `${length(x)}`, `${size(x)}`, `${val(x)}` | text functions; without `x` they work on the body |
| `${concat(a,b,sep)}`, `${pad(x,width,sep)}`, `${replace(from,to,x)}`, `${substring(head,tail,x)}`, `${substringBefore(x,t)}`, `${substringAfter(x,t)}`, `${substringBetween(x,after,before)}`, `${contains(x,t)}` | text functions with arguments, in Camel's order |
| `${sum(...)}`, `${min(...)}`, `${max(...)}`, `${average(...)}`, `${abs(x)}`, `${ceil(x)}`, `${floor(x)}` | whole numbers; an argument may be a list or comma separated text |
| `${join(sep,prefix,x)}`, `${split(x,regex)}`, `${distinct(...)}`, `${reverse(...)}`, `${sort(x,reverse)}`, `${range(min,max)}` | lists; a list is written `[a, b]`, as Java does |
| `${hash(x,alg)}` | lower case hexadecimal digest; MD5, SHA-1, SHA-224/256/384/512 (default SHA-256), SHA3-224/256/384/512 |
| `${jsonpath(path)}`, `${jsonpath(path,Integer)}` | on the body: the value, or a list for a path with `*` |
| `${xpath(expression)}` | on the body: the text of the first item the XPath 2.0 expression selects |
| `${jq(program)}`, `${jq(program,Integer)}` | the [jq](https://jqlang.github.io/jq/) program ([gojq](https://github.com/itchyny/gojq)) on the body (JSON): nothing is empty, one result is that value (a text as it is, an object or array as JSON), several are a list. The program has `$headers`, `$body`, `header("name")` and `body`, and is stopped after 10 seconds. Write a `}` in it as `\}`, as in any block |
| `${file:name}`, `${file:name.ext}`, `${file:name.ext.single}`, `${file:name.noext}`, `${file:onlyname}`, `${file:parent}`, `${file:path}`, `${file:length}`, ... | the file headers `CamelFileName` (else `file.name`), `CamelFileNameOnly`, `CamelFileParent`, `CamelFilePath`, `CamelFileAbsolute`, `CamelFileAbsolutePath`, `CamelFileLength`, `CamelFileLastModified`; `.ext` is after the first dot of the name, `.single` after the last |
| `${flowId}`, `${flowName}`, `${flowVersion}`, `${tenant}`, `${environment}`, and `${variable:group:<id>:MetaData.FlowID}` (also `FlowName`, `FlowVersion`, `TenantName`, `EnvironmentName`) | the flow's own properties; a DIL flow has them in its `options` (`tenant`, `environment`, `version`) |
| `${exception}`, `${exception.message}`, `${exception.class}`, `${exception.stacktrace}` | the error on a message that goes along the error route |
| `${headers}`, `${variable.<name>}`, `${variables}` | all headers, written `{a=1, b=2}`; variables, which an `$init` block sets and which stay on the message |
| `${empty(String)}`, `${iif(cond,a,b)}`, `${not(cond)}`, `${isEmpty(x)}`, `${isNumeric(x)}`, `${uuid}`, `${null}` | |
| `${int:...}`, `${long:...}`, `${boolean:...}`, `${string:...}` | the value as that type |

Operators, as in Camel: between values `?:` (the right side when the left is
nothing, false, empty or 0) and `~>` and `?~>` (the left value is the body for the
function on the right); after a value `++` and `--`; in a function
`${header.n > 10 ? 'big' : 'small'}`. Conditions (`content`, `filter`, `iif`) use
`==`, `!=`, `=~`, `!=~`, `>`, `>=`, `<`, `<=`, `contains`, `!contains`, `~~`,
`!~~`, `regex`, `!regex`, `in`, `!in`, `is`, `!is`, `range`, `!range`,
`startsWith`, `endsWith`, `!startsWith`, `!endsWith`, joined by `&&` and `||`;
the operators have a space on both sides, and numbers are compared as numbers.
An expression may start with an init block that sets variables, as in Camel:
`$init{ $limit := 18; $who := ${uppercase(${body})}; }init$` and then
`$who is over $limit`. Not supported: the functions that need the Camel exchange (`${exchangeId}`, `${routeId}`,
`exchangeProperty`, ...).
Other `${...}` expressions are rejected when the flow is loaded.

### Exchange patterns

How a sender and a flow communicate:

| Pattern | In DIF |
|---|---|
| One-way (fire and forget) | `send`, `Flow.Send`, timer, file and quartz sources, the https and rest sources with `exchange: "one-way"` (they reply at once with the request), `deadletter`, `flowlink` and `queue` with `exchange: "one-way"` |
| Request-reply | `request`, `Flow.Request`, the https and rest sources, `flowlink` and `queue` with `exchange: "request-reply"`: the sender gets the message the flow ends with, or the error |
| Scatter-gather | `enrich`, `splitandaggregate` |

**The exchange belongs to the endpoint.** It is written once, as the option
`exchange` (`one-way` or `request-reply`), on the endpoint that has a choice,
and nowhere else:

```text
flow intake {
  rest(method: "post", path: "/orders", exchange: "one-way") as in
    -> queue:orders
}
```

(`testdata/examples/exchange-one-way.dil`.) The client gets its request back at
once, and the flow goes on without it. The designer's spelling,
`exchangePattern` `InOnly` or `InOut`, means the same and stays accepted; a step
may have both when they agree, and both with different exchanges is an
`option-enum` error at `exchange`. `dif catalog <step>` says which exchanges an
endpoint supports, its default first:

```text
> catalog rest
STEP: rest
TYPE: SOURCE
PATTERN: Request-Reply
EXCHANGE: request-reply (default), one-way; option exchange
...
> catalog timer
STEP: timer
TYPE: SOURCE
EXCHANGE: one-way
```

With `--output json` a step has `Exchanges`, its default first.

| Endpoint | Exchanges |
|---|---|
| `https`, `rest`, `flowlink` sources | request-reply (default) or one-way, by the option `exchange` |
| `flowlink` action | request-reply (default) or one-way, by the option `exchange` |
| `queue` action | one-way (default) or request-reply, by the option `exchange` |
| `queue` and `message` sources | the sender's choice: a sender that waits (`request`, a request-reply `queue` action) gets the reply |
| `as2` source | request-reply: the MDN follows the flow |
| `timer`, `repeater`, `quartz`, `counter`, `file`, `ftp`, `ftps`, `sftp`, `smb`, `googledrive`, `imaps`, `topic`, `event`, `reply` sources | one-way: nobody waits for the flow |
| `service` source and steps | their service contract's `exchangePattern` (or `exchange`) |

A custom step registered with `api.RegisterStep` declares its exchanges in
`StepDefinition.Exchanges` (`stepdef.OneWay`, `stepdef.RequestReply`, the
default first); with a choice, its schema has the option `exchange`.
`validate` uses the declarations: see `exchange-step`, `reply-unused` and
`exchange-mismatch` in [Static flow checking](#static-flow-checking).

`setoneway` and `setrequestreply` are kept for compatibility; they work as
before, and `validate` notes them (`exchange-step`). A flow can make its
exchange one-way part way. When a message reaches
`setoneway` (or `setfireandforget`), a sender that waits for a reply gets the
message as it is then. The flow goes on without the sender. A step that fails
after that no longer reaches the sender; it goes to the error route and the
log. `setrequestreply` (or `settwoways`, `setrequestandreply`) keeps the
default, InOut. It cannot take back a reply that `setoneway` already sent, so
it never changes the reply and can be removed. In
`testdata/examples/setOneWay.json` the https caller gets `1234`, the body at
`setoneway`; in `setRequestReply.json` it gets `last step`. Instead of
`setoneway` right after the source, set `exchange: "one-way"` on the source;
further on, `return(detach: true)` replies at that point the same way.

The `return` step chooses what the sender gets, instead of the message as it is
at that point. Its reply is a copy of the message, with the body of its
`expression` if it has one, taken when the step runs, so the steps after it
cannot change it. The message itself passes on unchanged.

- By default the reply is **fixed** at the step and given when the flow has
  processed the message, as the function value of a flow that goes on cleaning
  up after it. A failure after the step replaces it: the sender gets the
  failure, or the outcome of the error route.
- With `detach` the sender gets the reply **now**, as with `setoneway`, and the
  flow goes on without it; a failure after that goes to the error route and the
  log. Durable queue sources still acknowledge only when the flow is done.
- With `status` error the reply is a failure whose text is the reply's body,
  so a caller (an https source answers 500 with it) learns that its message was
  refused, although the flow ran as it should. Put it at the end of the error
  route to refuse a message that failed: the error route's `return` is the
  reply, and `Result.Err` still says what was handled. Without it a handled
  error is a success for the sender, as before.
- The first reply wins, whether it comes from `return` or `setoneway`. A
  `setoneway` after a fixed reply gives the sender that reply now; a
  `return(detach: true)` after it does nothing, as the first `return` won.
  That, and the metadata `metadata.exchangepattern` that `setoneway` leaves on
  the message, are the only differences between `setoneway` and
  `return(detach: true)` without an expression on the main path of a flow. Where nobody
  waits for a reply (a timer, `send`) the step does nothing. A `return` in a
  branch of a router, or in an `enrich` or `splitandaggregate` route, answers
  for the whole exchange, as `setoneway` does there.

`testdata/examples/return.json` answers an order with an acceptance at once and
works on it for three seconds more; `returnError.json` refuses an order whose
`orderId` is no number with a 500 from its error route.

### Asynchronous request/reply

Use three steps when the submitter needs an acceptance now and a result later:

```text
submit:  message -> request:jobs (replyTo=results)
worker:  queue:jobs -> process -> reply
result:  reply:results -> handle response
```

`request:<queue>` creates a child message and registers its request before
enqueueing. It returns the original payload with a `Request-Id` receipt after
admission, without waiting for a worker. `replyTo` is a required local queue name;
it must differ from the request queue. `requestTimeout` defaults to 20000 ms and
sets an absolute deadline from submission, including any admission wait.
`overflow` and `enqueueTimeout` work as on queue actions. Failed admission removes
the pending registration. Cancelling the caller after admission does not cancel
the job. Existing synchronous queue modes and `Flow.Request` are unchanged.

The request carries `Reply-To`, `Request-Id`, and `Reply-Deadline`. `Request-Id`
equals the child request's `Message-Id`; `Correlation-Id` still identifies the
whole conversation, which can contain several requests. The `reply` sink creates
a new child response, retains the request ID, and clears reply-routing headers.
Its `status` option is `success` (default) or `error`; an error route can use
`reply` with `status=error` to return the existing `error.*` headers. Each logical
request accepts one response. A worker that never replies produces a timeout.

`reply:<queue>` matches responses by request ID and expected destination, emitting
messages with `Reply-Status` set to `success`, `error`, or `timeout`. Timeout
messages retain request/correlation/trace identity and have a nil body. A response
observed by the reply source at or after the deadline is late. Expiration does
not stop queued or running worker operations. Start the reply source before
submitting requests when timely response matching matters.

Only one reply source may run for a destination. Ordinary queue consumers cannot
share it. Reply intake continues while the result flow processes an earlier
outcome. Terminal completion, including a handled error route, acknowledges the
outcome; `setoneway` does not. Unhandled result-processing failures retry the same
outcome, with a 25 ms polling interval, until success or shutdown. Use an error
route for permanent failures and idempotent handling for external side effects.
Result delivery order is unspecified. Stopping and restarting the source in the
same runtime preserves undelivered outcomes.

Late, duplicate, malformed, unknown, and wrongly addressed responses go to
`unmatchedQueue` (default `<reply queue>.unmatched`) with `Reply-Reason` set to
`late`, `duplicate`, `malformed`, `unknown`, or `wrong-destination`. If that queue
is full, the source fails and returns the response to its input queue for a later
restart. Service deployments must include the unmatched queue's consumer.

Pending requests, undelivered outcomes, and retained terminal records share a
bounded capacity. Set `channels.requests` in a service configuration, or
`api.ChannelConfig.Requests` for embedded use:

```json
{"requests": {"capacity": 10000, "retention": 86400000}}
```

These are the defaults; retention is milliseconds after successful result-flow
completion. It retains enough information to distinguish duplicate and late
responses; later responses are classified as unknown. Capacity exhaustion rejects
new requests. Payload values follow the existing shallow-copy contract.

This first implementation is **process-local and in-memory**. Request and reply
queues must use memory storage; pending conversations do not survive process
restarts. Durable conversations require a separate atomic journal extension.

Run the four-flow demonstration with:

```sh
go run ./cmd/dif run --dir testdata/examples/request-reply
```

The timer submits a document every five seconds, the worker processes it after a
short delay, and the result flow logs the later response. The fourth flow logs
unmatched responses.

### Queues

Queues are named, in-memory FIFO queues shared by all flows and engines of one
runtime: those loaded with one `api.Runtime`, or all those loaded without one.
A `queue:orders.received` action sends to the logical name; any flow with a
`queue:orders.received` source can consume it. Multiple consumers compete:
each message is handed to one flow, with no fairness guarantee. Dequeue order
is FIFO, but competing flows can finish in a different order.

The action's `delivery` option selects the handoff:

- `processed` (default) preserves existing behavior: wait for consumer
  processing, up to `requestTimeout` milliseconds. With `exchange`
  `request-reply` (`exchangePattern` `InOut`), the consumer's response replaces
  the message; with `one-way` (`InOnly`, the default), the original continues. A consumer using `setoneway` can reply early. A timed-out
  message is discarded if it has not been taken yet, as with synchronous flow links.
- `enqueue` copies the message into the queue and immediately continues with
  the original. It works without a running consumer. Only `one-way` is supported;
  success means buffered, not processed. `requestTimeout` has no effect in this mode.

The legacy `targetQueueId` option remains an alternative to the URI name;
specifying both with different names is rejected. A bare `queue` source still
defaults to its flow ID. In `testdata/examples/queueOutbound.json` the HTTPS caller gets
the reply of `queueInbound.json`. `transport` remains informational: it does
not connect to ActiveMQ or any other broker.

A buffer defaults to 10,000 waiting messages, in addition to messages already handed
off to a source or flow. Sending to a full buffer fails immediately by default. Stopping
consumers preserves queued messages; a source returns a message the flow refused
during shutdown. No channel redelivery happens after a flow takes a message:
use the flow's step retries and error route, optionally ending in `deadletter`.
Forced stops can lose in-flight messages. With the default memory storage, all
queued messages disappear on process exit. For persistent queues and channel
redelivery, see [Durable channels and backpressure](#durable-channels-and-backpressure).
These are not exactly-once delivery guarantees.

### Topics

A `topic:orders.received` action publishes to every active source subscribed to
that topic. Each source owns an independent FIFO buffer of 10,000 messages and
gets a separate message map. Subscription capacity can be configured per topic.
Queue and topic names occupy separate namespaces.
Message, correlation and trace IDs are preserved. Payload values follow DIF's
existing shallow-copy contract: processors must replace values rather than
mutating shared maps, slices or byte arrays.

Publication is enqueue-only and does not support request/reply. If any active
subscription buffer is full, the action fails without enqueueing to any
subscriber by default. A slow subscriber therefore does not make the publisher wait for
processing, but can cause subsequent publications to fail. Concurrent publications
have the same enqueue order at every subscriber. With no subscriptions, publication
succeeds with no deliveries and no retained history.

A subscription is registered before its flow's `Start()` returns. Loading a flow
does not subscribe. Pause retains the subscription and buffers new messages;
resume consumes the backlog. Stop unregisters the subscription and discards its
pending messages; an already accepted message completes on graceful stop. Restart
creates a fresh subscription without replay. Publication racing with stop may be
accepted before the subscription is removed and then discarded. Successful
publication guarantees buffer admission, not completion in every flow.

Consumer errors use each flow's existing retries and error routes. They do not
propagate back to the publisher. No acknowledgement, automatic channel redelivery,
persistence, or durable subscription is provided.

### Durable channels and backpressure

`api.NewRuntime(api.ChannelConfig{...})` creates an isolated channel runtime.
Load its flows with `runtime.Load` or `runtime.LoadBytes`, stop them before
`runtime.Close`, and monitor `runtime.Failed()` for storage failures. Runtimes
share nothing but the steps (`api.RegisterStep` adds a step to every runtime):
each has its own channels, stores, views, cookie store and https listeners.
Existing package-level `api.Load` calls continue sharing the default runtime,
in memory, which the first of them makes.
Services own a runtime and accept its configuration under `channels` in their
`--config` JSON. Channel declarations are centralized: steps refer to channel
names and cannot override storage or capacity. Undeclared channels use memory
and the existing capacity. No external broker or dependency is required.

```json
{
  "files": ["testdata/reliable/producer.json", "testdata/reliable/consumer.json"],
  "channels": {
    "directory": "data/channels",
    "maxDiskBytes": 268435456,
    "maxMessageBytes": 4194304,
    "queues": {
      "orders": {
        "durable": true,
        "capacity": 1000,
        "maxDeliveries": 5,
        "retryDelay": 1000,
        "deadLetter": "orders.DLQ"
      }
    },
    "topics": {"audit": {"capacity": 2000, "served": true}},
    "idempotency": {
      "orders": {"durable": true, "retention": 86400000, "maxKeys": 100000}
    },
    "stomp": {"address": "127.0.0.1:61613", "login": "orders-app"}
  }
}
```

Paths are relative to the working directory. Queue retry delay and idempotency
retention are milliseconds. Omitted/zero configuration values select defaults:
capacity 10,000, five delivery attempts, 1,000 ms retry delay, 24-hour retention,
100,000 keys, 4 MiB encoded messages and a 256 MiB disk budget. `served` and
`stomp` make channels reachable by STOMP clients; see
[Served channels (STOMP)](#served-channels-stomp).

Queue, flowlink, topic actions and dead-letter sinks accept `overflow: "fail"`
(default) or `overflow: "block"`. Blocking requires a positive `enqueueTimeout`
in milliseconds and ends on cancellation. Request/reply also retains its overall
`requestTimeout` deadline. Waiting never holds channel locks. Topic publications
wait until every active subscription has space, then enqueue to all atomically;
membership is checked again after each wakeup. There are no discard policies.
Use finite timeouts even when flows form cycles. Reserved deliveries are outside
the waiting limit; returning/retrying them can temporarily exceed that limit,
which prevents new admission until space becomes available.

Durable queues accept only `delivery: "enqueue"` with `exchange: "one-way"` (`exchangePattern: "InOnly"`).
Acceptance means the message is journaled and synced, not processed. Their sources
acknowledge only after processing and the error route finish; `setoneway` does
not acknowledge early. A successful error route is terminal success. Unhandled
errors redeliver the original stored message after the retry delay, preserving
identity. Each delivery also gets the flow's existing step retries. Exhausted
deliveries move atomically to the durable dead-letter queue, preserving the body
and adding `error.message` and `error.queue`. A [permanent failure](#error-handling)
is not delivered again: it moves to the dead-letter queue (or is parked) at its
first failure, as if its deliveries were used up. An unspecified dead-letter queue
defaults to `<queue>.DLQ` and is created automatically. An automatically created
DLQ parks messages if its own consumer exhausts five attempts, preventing endless
dead-letter chains. Parked records remain stored and visible in monitoring. With a
[message history](#message-history), `dif replay` continues a message whose
deliveries are exhausted from the step it failed at, and a flow with
`resume: true` continues a redelivery after the last step that completed,
instead of at its first step; see [Replay and resume](#replay-and-resume). A
replay does not take a dead letter out of its queue. A full DLQ or failed
settlement retains the original delivery and reports a source failure.

After a process restart, unacknowledged messages are available again. Queue
reservation is FIFO among currently available deliveries; retries can change
completion order. Durable queues without a consumer can retain work for a later
run and do not prevent graceful service shutdown. Active consumers register
recovered work before startup completes so draining includes their backlog.
Forced shutdown preserves unfinished disk deliveries. Topics and flowlinks remain
in memory; durable subscriptions and persistent request/reply are not supported.

Storage uses a versioned, checksummed journal with synced writes and compaction.
One process exclusively owns a storage directory. Use local durable storage,
not a shared broker filesystem; mount it on a persistent volume in containers.
The disk budget reserves room for compaction and settlement records, so admission
can stop below the total budget. Unsupported payload types are rejected before
admission: supported values are nil, strings, booleans, built-in integers and
finite floats, `json.Number`, byte slices, string slices, `[]any`, string-keyed
`map[string]any`, and `message.Message`, recursively up to 100 levels. Their types
survive recovery. A torn final record is truncated; checksum corruption fails
startup. Storage I/O failures stop the runtime and wake blocked operations.
Process-crash recovery depends on filesystem/device flush guarantees for power
failure durability. `/status` includes channel backlog, in-flight/parked records,
blocked producers, retries and storage failures; `/metrics` exposes these counts.

The `idempotent` router (also usable as an action) guards its single downstream
branch. Set `namespace` to a configured namespace and `key` to a Simple expression,
for example `${header.orderId}`. The default is `${header.Message-Id}`. Concurrent
duplicates wait up to `claimTimeout` (default 20,000 ms). Only branch success
records completion; failures and cancelled branches release the key. Completed
duplicates stop at the guard, without executing the branch or replaying a cached
response. Durable completion keys survive restarts; unfinished reservations do
not. Completed keys expire after retention, after which the operation may execute
again. Namespace capacity fails admission instead of evicting live keys.

These features provide **at-least-once delivery**, not exactly-once external
effects. A crash between an external side effect and local completion can repeat
the effect. Pass a stable business idempotency key to external systems that
support it, and use separate namespaces for separate business operations.
Runnable examples are in [testdata/reliable](testdata/reliable/README.md).

### Stores

A store is a named key-value store of the channel runtime, declared in
`dil.core.stores` like the other core declarations, as one object or a list:

```json
{"dil": {"core": {"stores": {"store": [
  {"name": "rates", "durable": true, "ttl": 3600000, "maxKeys": 1000}
]}}}}
```

or in DIL text, `store rates { durable: true, ttl: 3600000 }`. `name` is
required: letters, digits, `_`, `.` and `-`. `durable` (default false) keeps the
entries in the journal of the runtime's storage directory. `ttl` is the
milliseconds an entry lives after it was last put (0, the default, for ever):
an expired entry is not returned and is dropped when the store needs room and
when the journal is compacted. `maxKeys` bounds the entries (0: 100,000); a put
of a new key into a full store fails, and nothing is evicted. Numbers and
booleans may be text, as in DIL converted from XML.

Steps refer to a store by its name, or, for a store of an imported document,
as `<namespace>:<name>`, as with connections. Every name refers to the one store
the runtime has by the declared name, so documents that declare the same store
share it. Declaring it again with the same settings is fine; with other
settings the program does not load, and the error names the store. A loaded
program opens all the stores it declares before it builds its flows.

- The step `store:<name>` gets, puts and removes an entry (see the step table).
  Its `key` is a simple expression, evaluated for every message.
- The simple language reads an entry with `${store:<name>:<key>}`. It is read
  only; a key that is not set gives the empty value of a header that is not
  set (`${store:rates:USD} ?: 1` gives `1`). The key is the rest of the block:
  constant text, or a nested expression such as
  `${store:rates:${header.currency}}`; no method may follow it. The store's
  name is written as it is. A flow loaded by a program knows its stores, so a
  name it does not declare fails when the flow loads; an expression compiled
  without a loader looks the store up when it runs.

Values keep their type: those of a durable queue's messages (strings, numbers,
booleans, bytes, lists and maps, decoded JSON); a value of another type fails
the put. An encoded value may hold at most `maxMessageBytes` (4 MiB), in memory
too. A put or remove on a durable store returns once its journal record is
synced, as queue admission does, and counts in the disk budget as a put to a
durable queue does. A durable store needs a runtime with a directory: a
service with `channels.directory`, or `api.NewRuntime` with `Directory`;
without one, the program does not load and the error says to configure
`channels.directory`. The package-level `api.Load` functions use the default
runtime, which is in memory only. The journal keeps the entries of a durable
store that the program running now does not declare, for a later one; a store
declared in memory starts empty. Entries keep the expiry they were put with
across a restart.

`/status` lists the stores of the service's runtime under `channels.stores`,
with `name`, `durable` and `keys` (the entries that have not expired);
`/metrics` has `dif_store_keys{store="..."}`. `dif describe` lists the stores
of each document (`STORE:` lines, `stores` in JSON) and the steps that refer
to one.

**Tenant variables** live in the store `tenant.<tenantDbName>` of the runtime
the flow is loaded in, `tenant.default` by default: `settenantvariable`,
`gettenantvariable`, `removetenantvariable`, `oauth2token` and the `@{name}`
values of `imaps` and `googledrive` use it. Without a declaration it is in
memory, shared by the flows of the runtime, as before. A program that declares
it, such as `store "tenant.default" { durable: true }`, gives it its settings:
durable, the variables survive a restart. Tenant variables hold access tokens:
in a durable tenant store they are written to the journal as they are, not
encrypted, so the token is then on disk in `channels.directory`.
`${store:tenant.default:<name>}` reads a variable when the program declares
that store.

**Aggregation by correlation key**: the `aggregate` router's `correlationKey`
groups the messages by the value of a simple expression, and each group
completes on its own. With `store`, the groups are also kept in that store, as
`<flow>/<step>/<key>`, and the router takes them back when its flow loads: with a
durable store, a group that was not complete when dif stopped is still there
after a restart and completes by the same rules. Its `completionTimeout` runs
from its last message by the clock, so a group whose timeout passed while dif
was stopped completes as soon as the flow starts; `completionInterval` starts
when the flow starts. A group must fit in one value (`maxMessageBytes`), and
its messages must have values a store keeps; `maxKeys` bounds the groups. A
group leaves the store when it completes, before the aggregate goes on: a crash
in between loses that aggregate, and a message that came again after a crash
(from a durable queue) is aggregated again. Without `store` the groups are in
memory.

Runnable examples: [testdata/examples/stores](testdata/examples/stores/README.md)
(in memory) and [testdata/reliable](testdata/reliable/README.md#durable-stores)
(durable).

### Message history

A runtime with a `history` block in its channel configuration records what
happens to every message: each step is a durable **state transition**, with
what the step changed in the message, and every state knows the state before
it. What happened to a message last Tuesday is then a lookup, not a search
through logs, and the message as it was at any step can be put together again.
Nothing else is needed: no database, no tracing system.

```json
{
  "files": ["testdata/reliable/history.dil"],
  "channels": {
    "directory": "data/channels/orders",
    "history": {"retention": 604800000}
  }
}
```

The block turns history on; every field has a default. It needs
`channels.directory`: the history is the directory `history` in it, and the
lock of that directory makes the service its only writer.

| Field | Default | Meaning |
|-------|---------|---------|
| `record` | `"all"` | `"all"` records every flow that does not say `history: false`; `"marked"` only the flows that say `history: true` |
| `maxBytes` | 1 GiB | The size of the history (at least 8 MiB). The oldest part is dropped first |
| `retention` | 0 | Milliseconds after which history is dropped; 0 keeps it until `maxBytes` |
| `snapshotEvery` | 32 | A whole copy of a message is stored at least every this many transitions (1 to 1024) |
| `maxValueBytes` | 1 MiB | A larger body or header is recorded as omitted, with its size (at most 64 MiB) |
| `sync` | `"interval"` | When the history is fsynced: about once a second, or with `"exchange"` when an exchange ends |
| `indexKeys` | `[]` | Up to 64 message keys (or dotted paths such as `"body.orderId"`) indexed in companion `.dhi` segment indexes for fast `--where` lookups |

A flow says for itself whether it is recorded, with the flow option `history`:

```
flow audit-log(history: false) { ... }    # never recorded
flow payments(history: true) { ... }      # recorded, also with "record": "marked"
```

`dif validate --config` checks the block without touching the disk. `dif
describe` shows the option of a flow as `HISTORY:`.

**What is recorded.** One transition per step of a message: `received` at the
source, `completed` or `failed` at a step (redeliveries are counted in one
transition, not repeated), `routed` for every message a router sends along a
link, `gathered` when a router combines the outcomes of its routes, `caught`
when an error handler takes a failure, `released` for a message a step passes
on later (an `aggregate` on a timeout), `replayed` or `resumed` where a
[replay or a resumed redelivery](#replay-and-resume) lets a message continue,
and `exchange.completed`, `exchange.handled` or `exchange.failed` at the end. Each has the ids of the
message, the flow and its version, the step, the time and duration, and the
state it follows. A copy for a branch, a part of a `split`, an error route and
an `after` chain follow the state they come from, and a message that goes to
another flow through a queue, a topic or a flowlink continues there from the
state in which it was sent: the history of a message is a graph across flows.
[docs/message-history.md](docs/message-history.md) has the details, the format on
disk and what the reader guarantees.

**`dif history`** reads the history from the directory of the channels,
beside the running service or after it stopped. `--dir` names that directory;
`--config` (by default the file `DIF_CONFIG` names) the service configuration
that has it.

```text
$ dif history --dir data/channels/orders
TIME                  MESSAGE-ID                         FLOW             STEP     STATUS               DETAIL
2026-11-29 02:34:20   b49e03a66bfe79bcb42b301ca89a20c7   history-orders            exchange.completed   1ms
2026-11-29 02:34:20   bc563f3103428c332602495dde2f0f9b   history-orders            exchange.completed   under 1ms
2026-11-29 02:34:20   e2f56c1755bc9b1e5e78bcdbcd435d0e   history-orders   charge   exchange.failed      validation failed: ${header.orderId} != 'order-3'
2026-11-29 02:34:20   54e1175bbcbaa20f7a212c68fc156ca9   history-orders            exchange.completed   2ms

$ dif history e2f56c1755bc9b1e5e78bcdbcd435d0e --dir data/channels/orders
message e2f56c1755bc9b1e5e78bcdbcd435d0e   flow history-orders v1   FAILED at charge   2026-11-29
02:34:20.408   received          in         snapshot (body 1 B, 2 headers)
02:34:20.408   completed         key        set orderId = "order-3"
02:34:20.408   completed         validate   set status = "validated"
02:34:20.408   completed         enrich     set body (1 B -> 28 B)
02:34:20.408   failed            charge     validation failed: ${header.orderId} != 'order-3'
02:34:20.408   exchange.failed   charge     in under 1ms

$ dif history e2f56c1755bc9b1e5e78bcdbcd435d0e --at enrich --dir data/channels/orders
state 1.2305.3   flow history-orders v1   completed enrich   2026-11-29 02:34:20.408
message e2f56c1755bc9b1e5e78bcdbcd435d0e

HEADERS
  Correlation-Id   "e2f56c1755bc9b1e5e78bcdbcd435d0e"
  Message-Id       "e2f56c1755bc9b1e5e78bcdbcd435d0e"
  orderId          "order-3"
  status           "validated"

BODY
order 3 for customer order-3
```

| Command | Shows |
|---------|-------|
| `dif history` | The last 20 exchanges (`--last n` for more or fewer) |
| `dif history <message-id>` | What happened to the message: per execution (a message a queue delivered twice has two) its transitions and what each changed; `--all` shows the changes to `metadata.*` too |
| `dif history <message-id> --at <step>` | The message as it last left that step |
| `dif history <message-id> --blame <field-path>` | Trace which steps created, modified, or deleted a top-level header or nested JSON/map field (e.g. `status` or `body.customer.segment`) |
| `dif history --lineage <id> [--format tree\|mermaid\|json]` | Reconstruct the cross-flow execution DAG (queues, topics, splits, replays, resumes, compensations, subscriptions) for a message or correlation id |
| `dif history --state <id>` | The message as it was in a state; `--output json` shows the ids of the states of a timeline |
| `dif history --flow orders --status failed --since 24h` | The last transitions that match. Filters: `--flow`, `--step`, `--status` (a status as above, repeatable), `--correlation`, `--since` (`15m`, `24h` or an RFC 3339 time) |
| `dif history --where customerId=123` | The transitions that set a header or patched field to a value (accelerated by `.dhi` companion indexes when listed in `indexKeys`) |
| `dif analytics [--dir path \| --config file \| --address host:port]` | Operational analytics from message history: per-flow outcomes, per-step latency percentiles, hourly volume, and field mutation counts (`--flow`, `--since`, `--until`, `--by flow\|step\|hour\|field`, `--output text\|json`) |

`--output json` prints the transitions (with their changes, for a timeline) or
the message. In text, credential headers such as `Authorization` are shown as
`***`; JSON has them as they are stored. The command is also in the shell
(`history ...`), but flows loaded in the shell use in-memory channels and are
not recorded: a history is recorded by `dif run` with a configuration, or by a
program that makes an `api.NewRuntime` with `History`. `dif trace`, `dif test`
and `dif debug` never record.

The monitoring listener has `/history` (the last transitions as JSON, oldest
first, narrowed with `?message=`, `?correlation=`, `?flow=`, `?step=`,
`?status=` (comma-separated), `?since=` and `?last=`, 100 by default and at
most 1000) and `/analytics` (operational summaries per flow, per step with
latency percentiles, hourly volume, and field mutation counts, narrowed with
`?flow=`, `?since=`, `?until=`, and `?by=flow|step|hour|field`). No route
without a token returns a value (the text of an error may quote one): for
the messages there is `dif history`, which needs the files, or
`GET /inspect/states/{id}` behind its own token (see
[Replay and resume](#replay-and-resume), "Reading messages over HTTP").
`/status` has a `history` object
(`segments`, `bytes`, `records`, `dropped`, `failed`, `oldest`) and `/metrics`
has `dif_history_bytes`, `dif_history_segments`, `dif_history_records_total`
and `dif_history_dropped_total`.

To tail the history, `/history?after=<cursor>` answers a page forward from a
cursor instead: `{"transitions": [...], "next": "<cursor>", "more": true}`,
with the same filters and `?limit=` (100 by default, at most 1000; `?last=`
with `after` is refused). `after` is the `next` of the page before, `start`
(the oldest retained record) or `end` (only what is written from now on).
Ask again at `next` at once while `more` is true, and wait a little when it
is false: every transition is seen once, in log order, and a page that
matched nothing still moves `next` on. Cursors are opaque. Errors are JSON,
`{"error": "<code>", "detail": "<text>"}`: 400 `invalid`; 400
`unknown-cursor` for a cursor that is not a position of this history (start
again at `start` or `end`); 404 `no-history`; 410 `expired` for a cursor older
than the retained history, with `"oldest"`, the cursor to continue at after
the gap; 504 `timeout`; 500 `read`. A page holds transitions only, never what
a step changed.

In Go, `runtime.History()` returns a reader of the history of an
`api.Runtime`, and `api.OpenHistory(directory)` one of a directory:
`Timeline`, `Message(stateID)`, `Blame`, `Lineage`, `Scan` with a cursor,
`Last`, and `Outputs`, which delivers every message that left a step, in order.
`runtime.Analytics(ctx, f)` and `api.ComputeAnalytics(ctx, reader, f)` project
operational analytics from the history. Structural JSON and map changes are
stored as field-level `patch` diffs, and companion `.dhi` segment indexes
accelerate queries automatically.

**How durable it is.** History is written through a buffer, so that a step
does not wait for the disk:

- `"sync": "interval"` (the default): a transition is handed to the operating
  system when its exchange ends, when its step fails, or within 200 ms, and is
  on stable storage within about a second. If the process crashes, at most the
  steps of exchanges still in flight that were not yet written are lost; a
  power failure loses about the last second.
- `"sync": "exchange"`: the transitions of an exchange are fsynced when it
  ends; exchanges that end together share an fsync.

In both, history is **not transactional with the channel journal**. After a
crash a message that a durable queue already acknowledged can lack its last
transitions, and a message that is delivered again shows two executions.
History records what happened; the queues stay what guarantees delivery. A
failing disk stops the recording, with one line in the log, and never a
message: the flows go on without history and `/status` counts what was not
recorded.

**Payloads at rest.** The history holds the headers and bodies of the
messages as they are, including an inbound `Authorization` header and
`metadata.inbound`, in files only their owner can read (`0600`; on Windows the
permissions of the directory apply) in `channels.directory`. Treat that directory as you treat the data itself. There
is no list of headers to leave out yet. To limit what is stored: record only
the flows that need it (`"record": "marked"`, or `history: false` on a flow),
lower `maxValueBytes` so that large bodies are recorded as omitted, and set
`retention`.

**What it costs.** A flow that is not recorded pays nothing: no copy and no
allocation. A recorded step costs a shallow copy of the message, the encoding
of what changed and an append to a buffer: some microseconds, and one write to
the operating system when the exchange ends (`BenchmarkRequestHistoryOn` and
`Off` in `api` measure an exchange of six steps with and without history). A
step that changes a map or list of the message in place instead of replacing
it is not seen to change it.

Runnable example: [testdata/reliable](testdata/reliable/README.md#message-history).

### Replay and resume

With a [message history](#message-history) a message that failed does not have
to be sent again from where it came from. A **replay** puts the message
together as it was in one of its recorded states and lets it continue from
there: at the step that failed, with the message as it was before that step,
or at or after any step it went through. The steps before that point do not
run again. **Resume** is the same thing done by a flow itself, for a message
that a durable queue delivers a second time.

A replay is a new execution of the same message. Its first transition
(`replayed`, or `resumed`) has the state the message was put together from as
its parent, so the history of a message is a tree: the execution that failed
stays as it was recorded, and the replay branches off it. Nothing in the
history is rewritten. The message keeps its `Message-Id` and correlation, so
`dif history <message-id>` shows the failure and the replay under one id.

**`dif replay`** asks a running service (`dif run`) to replay messages. It
talks to the monitoring listener of the service; nothing is replayed by
reading files, because a replay runs steps, and those live in the service.

```text
$ dif replay --address 127.0.0.1:9090 --flow replay-orders --status failed --step approve --set approved=yes --dry-run
MESSAGE-ID                         FAILED-AT   TIME                  ENTERS       NOTE
──────────────────────────────────────────────────────────────────────────────────────
0c2b6bf32dc47888481dd3771680b698   approve     2026-11-29 03:58:00   at approve
87fbb2da6e3f5dd3de4ddc6f69047a68   approve     2026-11-29 03:58:00   at approve
1d5f3abb0058092a88939d2489b8a0c6   approve     2026-11-29 03:58:00   at approve
3 messages would be replayed (dry run)

$ dif replay --address 127.0.0.1:9090 --flow replay-orders --status failed --step approve --set approved=yes
3 replayed: 3 completed

$ dif history 0c2b6bf32dc47888481dd3771680b698 --dir data/channels/replay-example
...
message 0c2b6bf32dc47888481dd3771680b698   flow replay-orders v1   FAILED at approve   2026-11-29
03:58:00.145   resumed           charge    after the step, from state 1.fde.3; delivery 2; snapshot (body 1 B, 4 headers)
03:58:00.145   failed            approve   validation failed: ${header.approved} == 'yes'
03:58:00.120   exchange.failed   approve   in 26ms

message 0c2b6bf32dc47888481dd3771680b698   flow replay-orders v1   COMPLETED   2026-11-29
03:58:14.925   replayed             approve   from state 1.3eaf.0; replay of execution 1.3eaf.0 (exchange.failed at approve); set approved; snapshot (body 1 B, 5 headers)
03:58:14.925   completed            approve
03:58:14.925   completed            archive
03:58:14.925   exchange.completed             in under 1ms
```

| Command | Replays |
|---------|---------|
| `dif replay <message-id>` | One message, at the step that failed, with the message as it was before that step |
| `dif replay <message-id> --from <step>` | At that step, with the message as it was before the step ran, the last time the message went through it (in its last execution, or in one that a replay or a resumed delivery continued); with `--after`, after that step, with the message as the step left it (after the step that failed: that step is passed over) |
| `dif replay --state <id>` | From that state (`dif history <message-id> --output json` shows the ids), also a state of an earlier execution: after the step that made it, or at the step when it failed there; `--from <step>` says another step |
| `dif replay --flow <id> --status failed` | Every message of the flow whose last execution failed; `--status handled` those whose failure an error route handled |
| `dif replay --flow <id> --incomplete` | Those whose last execution has no end and started before the service did: it was interrupted by a crash or a forced stop. They continue after the last step that was recorded |

A set is narrowed with `--step` (the step that failed), `--since` and `--until`
(`15m`, `24h` or an RFC 3339 time: when it failed) and `--limit` (100 by
default, at most 1000; the command says when more messages match). `--flow`
with a message id says in which flow, when the message failed in several.
`--dry-run` shows what would be replayed and where each message would enter,
and replays nothing. `--output json` prints the report of the service, with
per message the state it was put together from and the state it ended in.
The exit code is 1 when a message failed again or could not be replayed, or
when the service refused the request.

**Corrections.** `--set key=value` and `--unset key` (repeatable) change
headers of the message before it continues, and `--body text` replaces its
body: fix what made it fail, then replay. The body, `Message-Id` and
`metadata.*` cannot be set as headers. The `replayed` transition notes the
names of what was changed, never the values (the changed values are in the
snapshot that transition stores, as every other value of the message is).

**What a replay does and does not do.**

- The message goes through the inbox of its flow as any other message: it
  waits its turn, counts in the flow's statistics, is logged, observed
  ([events](#events), the [error registry](#error-registry)) and recorded, and
  a forced stop aborts it. A flow that is paused or stopped takes no replay.
  One replay request runs at a time, and its messages one after the other.
- What a flow does when it receives a message is not done again: the flow
  variables and `metadata.originalbody` are those of the recorded state, the
  trail goes on (with `replay:<step>`), and the input contract of a service
  flow is not checked. The format of the link that leads to the first step and
  the output contract are checked. A message replayed at the source step
  itself is received as any other, contract included.
- Error handling works as always: redeliveries, the error route, and an error
  handler with `useOriginalMessage` gets the message as the flow first
  received it.
- Nobody waits for the outcome: a `return` step replies to no one, and the
  sender of the original message, if it waited, has long had its failure.
- A step in a **branch of a router** continues to the end of that branch only.
  A router ends the path it is on and runs its branches itself, so a message
  that enters inside a branch is not gathered (`enrich`, `splitandaggregate`),
  its sibling branches do not run, and nothing after the router runs for it.
  The dry run warns. To run the whole router again, enter at the router
  (`--from <router>`). In an error route or an observer chain a failure is the
  outcome; no error handler takes it.
- When the flow has another `version` than the one that was recorded, the
  message enters the flow as it is now; the report says `flow version 6 -> 7`.
  A step that no longer exists cannot be entered.
- `--timeout` (30 s; at most 10 m) is how long the outcome of one message is
  waited for. A replay that takes longer goes on in the service and is
  reported as `pending`.

**What is skipped.** A message is not replayed, and the report says why, when

- its last execution completed, as after an earlier replay: replaying a set
  twice replays nothing the second time (`--force` replays one message anyway,
  from where its last execution started, or from `--from` or `--state`);
- its execution is still in progress, or was interrupted and `--incomplete`
  was not given;
- a durable queue still holds it and will deliver it again: the queue is what
  retries it. Once the queue gave it up (its deliveries are exhausted and it
  is in the dead letter queue) it can be replayed. The replay does not take
  the dead letter out of its queue;
- its flow is not loaded or not started;
- the state it would continue from is older than the history that is kept.

A state that the history stored without one of its values (a body larger than
`maxValueBytes`, a value of a type it cannot store) is refused: the message
cannot be put together whole. Executions whose first transition is no longer
kept are not seen at all. Every request reads the retained history once, to
find the last execution of each message: there is no index, so on a large
history a replay takes as long as a search of it does.

Two things a replay cannot know. A step whose outbound link refused the
message (a typed link format) is recorded as failed although its processor
ran: the replay enters at that step and runs it again; enter after it with
`--from <step> --after` when that is not wanted. And the copy of a message
that a wiretap, a split or a topic sent elsewhere before the failure was sent
then; a replay from before that step sends it again.

`--incomplete` deserves care. The history is not transactional with the steps
or with the queues: an execution without an end may have done more than was
recorded when the process died (up to the last 200 ms of steps, and the end of
an exchange that a queue had already acknowledged). Replaying it runs those
steps again. Use the dry run, and replay interrupted messages into steps that
are safe to repeat.

**The endpoint and its token.** No route of the monitoring listener without
a token returns a value or changes anything (the text of an error in
`/errors` and `/history` may quote a value, as the failing step wrote it).
Only a service started with `DIF_REPLAY_TOKEN` (or `DIF_REPLAY_TOKEN_FILE`, a
file with the token) in its environment has `POST /replay`, and with it
`POST /rollback` and `GET /views` (rows projected from message values), all
behind that token; without the variable the routes do not exist (404). A
variable that is set but empty stops the service at startup. The request
carries the token as `Authorization: Bearer <token>` (compared in constant
time; 401 otherwise) and a JSON body of at most 1 MiB:

```json
{"flow": "replay-orders", "status": "failed", "step": "approve",
 "set": {"approved": "yes"}, "dryRun": true}
```

with the fields `messageId`, `flow`, `status`, `step`, `from`, `state`,
`incomplete`, `after`, `dryRun`, `force`, `since`, `until` (RFC 3339), `set`,
`unset`, `body`, `limit` and `timeoutMs`; an unknown field is refused. The
answer is the report: `{"dryRun": ..., "items": [...], "more": ...}`, per
message `messageId`, `flow`, `failedAt`, `step`, `after`, `state`, `warnings`,
and `skipped`, or `error`, or the `outcome` (`completed`, `handled`, `failed`
or `pending`) with `newState` and `steps`. Status 400 is a request that
cannot be (or a service without a history), 503 a service that is stopping or
replacing its flows (`--watch`), and a request as a whole gets ten minutes.
Every request is logged at INFO with what it selected, the names of the
headers it set and the counts of its outcomes; never a value, and never the
token.

`dif replay` reads the token from the same variable in its own environment;
it is never a command argument, so that it does not end up in a shell history.
`--address` (by default `DIF_MONITOR_ADDRESS`) is the monitoring address of
the service. The listener speaks plain HTTP, so the token crosses the network
as it is: keep the listener on the loopback interface or a private network, or
put a TLS proxy in front of it and give its `https://` URL as the address. In
the interactive shell `replay` only says how to run the command: the shell
keeps no history.

**Reading messages over HTTP.** A service started with `DIF_INSPECT_TOKEN`
(or `DIF_INSPECT_TOKEN_FILE`) in its environment also has
`GET /inspect/timeline` and `GET /inspect/states/{id}` on the monitoring
listener: the transitions of an execution or of a message, and the message as
it was in a state of its history, headers and body, which a control plane
shows as the input and output of a step before it replays. Without the
variable the routes do not exist (404); a variable that is set but empty, or
shorter than 32 bytes, stops the service at startup. It is a token of its own:
reading payloads and changing messages are different permissions, so the
replay token does not open the routes, nor the other way around (a deployment
may give both the same value). The request carries it as
`Authorization: Bearer <token>` (compared in constant time; 401 with
`WWW-Authenticate` otherwise, before anything is read).

`/inspect/timeline` takes exactly one of `?exec=` (the id of the first state
of an execution, its `exec` in `/history`) or `?message=` (a `Message-Id`:
every execution of the message, across the flows it went through by queues,
topics and flow links, with its parts, branches, error routes and detached
chains; `?flow=` narrows it to one flow). It answers
`{"transitions": [...], "truncated": false}`: every transition of those
executions in log order, as `/history` has them, never with what a step
changed. `?limit=` bounds it, 1000 transitions by default and at most 10000;
`truncated` is true when it cut the list, which is then the first `limit`
transitions, so that the end of an execution may be missing. An execution
whose first states were dropped starts at the oldest retained record. An
`exec` that is not a state id is 400 `invalid`; an execution or message the
history does not hold is an empty list. The search has the deadline of
`/history` (5 s; 504 `timeout` after it), and when retention drops a segment
while the timeline is read the answer is 410 `expired`, not a list with a
hole: ask again.

The state ids of `/inspect/states/{id}` come from `/history` or the timeline
(`id`, `parent`, `exec`).

```json
{"state": "1.4180.3",
 "transition": {"id": "1.4180.3", "parent": "1.40a8.2", "step": "enrich", "status": "completed", "...": "as in /history"},
 "message": {"headers": {"Authorization": "***", "orderId": "order-3", "status": "validated"},
             "body": "order 3 for customer order-3", "bodyType": "string",
             "masked": ["Authorization"], "incomplete": [], "truncated": []},
 "parent": {"state": "1.40a8.2", "transition": {"...": "..."}, "message": {"...": "..."}}}
```

`?parent=true` adds `parent`, the message in the parent state. For a
`completed` or `caught` state that is the input of the step and `message` its
output; for `failed`, `message` is the message as the step failed and
`parent` its input; for `routed` and `gathered` the parent is the router's
`completed` state; for `received` the state in which another flow sent the
message, and `null` for a message that came over a wire; for `replayed` and
`resumed` a state of the execution the replay continues; an `exchange.*`
state holds the message of its parent. A parent that cannot be read is
`{"state": "<id>", "error": "expired"}` (or `"not-found"`, or `"read"` for a
read error of the history files) in an answer that is still 200.

What leaves is the user headers and the body: never `metadata.*` (not even
`metadata.inbound`, which keeps an inbound `Authorization` after a flow removed
the header), and never what the transition changed. `bodyType` is `string`,
`bytes` (bytes that are UTF-8, sent as text), `base64` (other bytes), `json`
(a map, list, number or boolean) or `none`. Headers follow the same rule, and
so do bytes inside a map- or list-valued header; what is sent as base64 is
listed in `base64`, a header by its name, a value inside one by its dotted
path (`parts.list.0`). Credential headers (`Authorization`, `Cookie`,
`X-Api-Key` and the others `dif history` masks) are `***`, also as keys at
any depth of a map- or list-valued header, and listed in `masked`, so that a
client does not send `***` back as a correction in a replay's `set`. Masking
goes by name, and only into decoded maps and lists: a header that holds JSON
as text (a string such as `{"x-api-key": "..."}`) leaves as it is, although
`dif history` masks such keys in the changes it prints. The body is not
masked either, and neither is a credential in a header whose name is not on
the list: the token reads every recorded message, so treat it as you treat
`channels.directory`. `incomplete` lists the keys the history did not store
(larger than `maxValueBytes`); a state with one cannot be replayed. Metadata
keys are never named there: when any is incomplete, the list holds
`"metadata"` once. Text and bytes are cut to `?valueBytes=` (256 KiB by
default, 1 KiB to 4 MiB), on a UTF-8 boundary, other values whose JSON is
larger are left out, and one answer carries at most 8 MiB of values, the
state's before its parent's, the body before the headers by name; once a
value does not fit, it and every value after it are left out. Each cut is
listed in `truncated` as `{"key", "size", "kept"}`, with `kept: 0` for a value
left out (and `size: 0` for a value other than text or bytes that was left
out after the budget was spent: it is not measured).

Errors are JSON, `{"error": "<code>", "detail": "<text>"}`: 400 `invalid` (a
malformed parameter, or `exec` and `message` both or neither), 404 `not-found`
or `no-history` (a service without `channels.history`), 410 `expired` (the
state, or the snapshot it is built from, was dropped; for a timeline, a
segment dropped while it was read), 500 `read`, 504 `timeout` (a timeline),
and 503 `busy` with `Retry-After: 1` above 4 inspect requests at a time,
which is what bounds the memory the reads hold.
Every request is logged at INFO (`route`, `state`, or `exec` or `message_id`
of a timeline, `remote`, `status`, `bytes`, `duration_ms`) and a refused token
at WARN with the remote address; never a value, and never the token. As for
replay, the listener speaks plain HTTP: keep it on the loopback interface or a
private network, or put a TLS proxy in front of it. There are no CORS headers: a browser reaches the routes
only through a proxy, such as a control plane.

**Resume.** A flow that reads from a durable queue runs a message again from
its first step every time the queue delivers it again: after a failure, and
after a crash. With the flow option `resume: true` it continues instead after
the last step that completed in the delivery before, with the message as that
step left it:

```
flow replay-orders(resume: true) {
  queue:orders as in -> ... as charge -> ... as approve -> log as archive
}
```

```text
level=INFO msg="delivery resumes after a step" flow=replay-orders message_id=0c2b6bf32dc47888481dd3771680b698 trace_id=5f0e8c1d9a7b4e2f8c3d6a1b0e9f7c2d delivery=2 step=charge
```

The checkpoint is the message history: the flow has to be recorded (a service
without `channels.history`, or a flow kept out of it, is refused when it
loads), and the redelivery starts with a `resumed` transition. Without a
runtime (`dif test`, `dif trace`, the shell) the option is accepted and does
nothing: nothing is delivered again there. What can be passed over are the
steps from the source up to the first router, looping router or step that
releases messages by itself (`aggregate`); beyond that a message is not on one
path, and it continues from the last step before it. A redelivery is only
continued when it is the same message that got that far: the same
`Message-Id`, the same state it came from, the same body and headers as the
flow received then, and the same `version` of the flow. Otherwise it starts at
the first step, as without the option.

What this guarantees, and what not:

- A step whose `completed` transition is in the history file does not run
  again when the message is delivered again. A flow that resumes writes that
  transition to the file before the next step starts (other flows write
  within 200 ms), so after a crash of the process the redelivery continues
  after the last step that finished.
- The history is **not transactional with what a step does**. When the process
  dies after a step did its work and before its transition was written, that
  step runs again on the redelivery, exactly as without resume. A step still
  has to be safe to repeat: delivery stays at least once per step. What resume
  removes is the repetition of every step before it.
- With `"sync": "interval"` a transition is written to the file at once but
  fsynced about once a second: a power failure or a crash of the operating
  system can lose that second, and those steps run again. `"sync": "exchange"`
  fsyncs every completed step of a flow that resumes (and the end of every
  exchange): nothing recorded is lost, at the price of a disk flush per step.
  Without it the extra cost is one write per step instead of one per exchange,
  which `BenchmarkRequestHistoryResume` in `api` does not tell apart from a
  recorded flow without resume (both about 135 µs for an exchange of six
  steps on a laptop).
- Finding the checkpoint reads the newest part of the history, where the
  delivery before normally is; a redelivered message that the history does
  not have at all costs a search of everything that is retained.

In Go: `runtime.Replay(ctx, flows, api.ReplayRequest{...})` plans and runs a
replay against the flows of an `api.Runtime` (`flows` returns the runner of a
flow id), and `Runner.Replay` and `engine.RunFrom` let one message enter a
flow at an `engine.EntryPoint`. A flow resumes through an
`engine.Checkpointer`; the runtime sets the one that reads its history.

Runnable example: [testdata/reliable](testdata/reliable/README.md#replay-and-resume).

### Served channels (STOMP)

A service can serve some of its queues and topics to programs outside the
process with a STOMP 1.2 listener. Flows and STOMP clients then share the same
channels: a client can feed a flow, a flow can feed a client, and STOMP
subscribers compete with flow sources on a queue exactly as two flows do. The
listener uses only the standard library; DIF acts as a small broker for its own
channels, not as a client of another broker.

Exposure is opt-in per channel: set `served` on a queue or topic and add a
`stomp` block under `channels`.

```json
"channels": {
  "directory": "data/channels",
  "stomp": {
    "address": "127.0.0.1:61613",
    "login": "orders-app",
    "tls": {"identity": "security/server-identity.p12"},
    "maxConnections": 100
  },
  "queues": {"orders": {"durable": true, "served": true}},
  "topics": {"audit": {"served": true}}
}
```

A `stomp` block without a served channel, or a served channel without a `stomp`
block, is a configuration error, and so is an address that is not loopback
(`127.0.0.1`, `::1`, `localhost`) without `tls`. `dif validate --config` checks
all of this without opening the listener or reading the passcode. The listener
starts once the flows have started, before the service reports ready; a
listener that fails stops the service like a failed monitoring listener.

Destinations are `/queue/<name>` and `/topic/<name>`. A destination that is not
declared and served gets the ERROR `unknown destination`, whether the channel
exists or not; a client never creates a channel. A dead-letter queue is served
only when it is declared with `served` itself. Name such a queue as its own
`deadLetter`, so that it parks what its consumers keep rejecting, as an
automatically created dead-letter queue does; otherwise it gets a dead-letter
queue of its own.

- `CONNECT` (or `STOMP`) must accept version 1.2 and carry `login` and
  `passcode`. `CONNECTED` answers with `version:1.2`, `server:dif`, a `session`
  and the server's `heart-beat`. Heart-beats are negotiated as the specification
  says: the server sends an EOL when it has been idle, and closes a connection
  whose client stays silent for twice the agreed interval.
- `SEND` builds a message as the `https` source does: the body (as text),
  `content-type` as `Content-Type`, `DIF-Trace-Id` as the trace id and the other
  headers as user headers. Protocol headers (`destination`, `content-length`,
  `receipt`, `transaction`) are not copied, and a client cannot set a
  `metadata.*` header. `Message-Id`, `Correlation-Id` and `Causation-Id` are
  kept when given and created otherwise. A queue admits the message with the
  default policy (a full queue fails); a topic publishes it. The `RECEIPT`
  follows admission, which for a durable queue means journaled and synced.
- `SUBSCRIBE` takes `id`, `destination`, `ack` (`auto`, the default, `client`
  or `client-individual`) and an optional `prefetch-count` (1 to 1000, default
  10): in the client modes a subscription holds at most that many
  unacknowledged messages. A queue subscription is a competing consumer.
  `MESSAGE` frames carry `subscription`, `message-id` (DIF's `Message-Id`),
  `destination`, `ack` in the client modes, `content-type`, `content-length`,
  `DIF-Trace-Id`, and the message's string, boolean and integer headers; other
  metadata and other header values stay inside. A body that is not text or
  bytes is sent as JSON with `content-type: application/json` unless one is set.
- `ACK` and `NACK` take the `ack` value of a message as `id`. In `client` mode
  both are cumulative: they settle that message and every earlier unsettled
  message of the subscription. In `auto` mode a message is settled once its
  frame is written.
- `UNSUBSCRIBE`, `DISCONNECT` and `receipt` on any frame work as specified.

How a delivery ends:

| Event | Durable queue | Memory queue | Topic |
|---|---|---|---|
| `ACK`, or `auto` delivery written | acknowledged | done; a waiting sender gets the message as its reply | done |
| `NACK` | failed attempt: retry delay, `maxDeliveries`, dead-letter queue | back to the head of the queue | done |
| client disconnects, unsubscribes or is lost while unacknowledged | failed attempt | back to the head of the queue | dropped |
| service shuts down | back unchanged, no attempt counted | back to the head of the queue | dropped |

A client that crashes on a poison message therefore uses up its attempts and
the message ends in the dead-letter queue instead of looping. The other side of
this rule: everything a client has received but not acknowledged when it
disconnects counts as an attempt, so a client that disconnects often should
use a small `prefetch-count`. A memory queue has no attempts: a message that
clients keep rejecting comes back each time. A memory-queue message that a flow
sent with `delivery: processed` is answered exactly once, by the subscriber
that acknowledges it; a message put back is not answered, and its sender keeps
waiting until another consumer acknowledges it or its `requestTimeout` ends.

Messages that clients send count as queued work during a graceful drain when a
flow consumes their queue or topic, as messages from flows do. On shutdown the
service closes the STOMP listener and its connections first, putting
unacknowledged deliveries back, and then drains the flows. A flow may publish
to a served topic without a flow subscribing to it; a flow that sends to a
served memory queue still needs a flow consuming it.

Security: the login is in the configuration; its passcode comes from
`DIF_STOMP_PASSWORD` or `DIF_STOMP_PASSWORD_FILE`, read when the service
starts, and the service does not start without one. Passcodes are compared in
constant time. TLS uses the server identity keystore as the `https` source
does, with `DIF_SERVER_IDENTITY_PASSWORD`. Logs record opened and closed
connections and failed logins with the remote address, never credentials,
headers or bodies.

Limits: `maxConnections` (default 100; a connection over the limit gets an
ERROR), 10 seconds for the `CONNECT` frame, 100 headers of at most 8 KiB per
line, and a body of at most `maxMessageBytes` (8 KiB before login). Exceeding one, as any protocol
error, gets an ERROR frame and closes the connection, as the specification
requires. `/status` reports `stomp.connections` and `stomp.subscriptions`, and
`/metrics` the gauge `dif_stomp_connections`.

Not supported: STOMP versions before 1.2, transactions (`BEGIN`, `COMMIT` and
`ABORT` get an ERROR), STOMP over WebSocket, durable topic subscriptions and
replay, and more than one login. An example is in
[testdata/reliable](testdata/reliable/README.md#served-channels).

### Queued wire taps

For timing independence, end a wire tap's detached branch with
`queue:orders.audit` and `delivery: "enqueue"`, then perform the slow work in a
separate flow with a `queue:orders.audit` source. Only enqueueing precedes the
main path; the audit work runs independently. A topic action can similarly fan
out a tap to several active consumers.

Detached taps retain their error isolation: a full buffer logs an enqueue error
and the main path continues, losing that tap copy. Work elsewhere on the tap
branch still runs sequentially. See [channel examples](testdata/examples/channels/README.md)
for competing consumers, fan-out and a slow audit consumer.

### Interceptors

Work that belongs to many steps — auditing, header enrichment, guards, timing,
or error observation — can be declared once instead of repeated in every flow.
In the `dil.core` of a document:

```json
{"dil": {"core": {"interceptors": {"interceptor": [
  {"name": "audit",
   "pointcut": {"flows": ["orders*"], "uris": ["https", "sql*"], "kinds": ["action"]},
   "action": {"uri": "topic:audit"}},
  {"name": "arrival", "at": "entry", "mode": "transform", "scope": "program",
   "action": {"uri": "setheader", "options": {"name": "X-Tenant", "value": "acme"}}},
  {"name": "auth", "at": "entry", "mode": "guard",
   "condition": {"language": "simple", "expression": "${header.Authorization} != null"},
   "onDeny": {"message": "missing Authorization header"}},
  {"name": "timing", "at": "after", "pointcut": {"kinds": ["action"]},
   "action": {"uri": "logger", "options": {"expression": "${header.metadata.step.target} took ${header.metadata.step.duration}ms"}}},
  {"name": "err-audit", "at": "onError",
   "action": {"uri": "logger", "options": {"expression": "${header.metadata.step.target} failed: ${header.error.message}"}}}
]}}}}
```

- `at` chooses when the interceptor runs:
  - `before` (the default): in front of every step the pointcut selects.
  - `entry`: in front of the first step after the source, as Camel's
    `interceptFrom` (selects flows only, not steps/uris/kinds).
  - `after`: immediately after a matched `action` or `sink` step succeeds
    (`router` is rejected in `pointcut.kinds`, and omitted `kinds` matches
    `action` and `sink`). Populates `metadata.step.duration` (`int64`
    milliseconds) and `metadata.step.target` (the step's id) on the message.
  - `onError`: observes a matched step's failure after retries exhaust and
    before flow-level `on error` routing, on a detached copy populated with
    `error.message`, `error.step`, `error.class`, `error.stacktrace`,
    `metadata.step.target`, and `metadata.step.duration`. Only `observe` mode
    is permitted.
- `mode` chooses how the interceptor affects the message:
  - `observe` (the default): detached wire-tap semantics. The interceptor runs
    on a copy of the message; mutations do not reach the main message, and
    failures are logged without failing the message.
  - `transform`: runs inline (`before`, `entry`, or `after`), allowing header
    or body mutation or throttling; failures fail the message and route to
    `on error`. Static checks (`dif validate`) propagate its `Effect` into
    downstream steps.
  - `guard`: runs inline (`before` or `entry`). Supports a declarative
    `condition` (`language`: `simple`|`xpath`|`jsonpath`, `expression`) with
    optional `onDeny` (`message`), a guarding `action`, or both. When
    `condition` evaluates to false, the step fails with `*definition.GuardError`
    (matching `errorClass: "*GuardError"` in `on error`). Static checks inspect
    headers read by `condition`, while `describe` never exposes expressions or
    `onDeny` messages.
- `scope` is `document` (the default, flows of this document only; an imported
  document's `document`-scoped interceptors never reach importing flows) or
  `program` (woven across all flows in a resolved program).
- The pointcut is made of patterns (`*` any text, `?` one character), and a
  step must satisfy every list that is given: `flows` (the flow's id or name),
  `steps` (the step's id), `uris` (the scheme of the step's URI) and `kinds`
  (`action`, `router` or `sink`).
- The action is one action with a `uri` and `options`, such as `logger`, `log`,
  `setheader`, `topic`, `queue` or a [reusable processor](docs/functions-language.md#reusable-actions)
  (`processor:name`, its `arguments` among the options). Slow observation work
  belongs behind an enqueueing action (see [Queued wire taps](#queued-wire-taps)).
- Several interceptors on a step run in the order they are declared. An
  interceptor does not intercept the steps another one added, nor the steps of
  an error route.
- A step that calls a processor with `steps` is selected as one step, by the id
  and the scheme (`processor`) of the call: advice `before` runs before its first
  step, advice `after` after its last, with the duration of the whole block and
  the call's id as `metadata.step.target`; `onError` runs for the step of the
  block that fails (see [A step of several steps](docs/functions-language.md#a-step-of-several-steps)).
- The steps it adds have ids that start with `intercept:` (`intercept:<name>:<step>`),
  show in the trail of a message and in `describe`, are marked as added by an
  interceptor in its JSON output, and have their capabilities enforced by any
  configured policy.

`testdata/examples/interceptor.json` logs before each action of its flow.

### Events

What happens to a flow, its steps, and how its messages end, can start another
flow: a flow whose source is `event:<type>` receives the events of the flows
loaded in the same process (or the same `api.Runtime`), as Camel's `camelevent:`
does.

| Type | When |
|---|---|
| `flow.started`, `flow.paused`, `flow.resumed`, `flow.stopped` | the flow changes state; a stop event comes when the run has ended |
| `source.failed` | the source of the flow failed |
| `exchange.completed` | a message was processed to its end |
| `exchange.handled` | a step failed and an error route took the message (the [error registry](#error-registry) records these and `exchange.failed`) |
| `exchange.failed` | a message failed (no error route, or the handler is unhandled) |
| `step.completed` | a step succeeded |
| `step.failed` | a step failed (after retries exhaust) |

The event is a message of its own: headers `event.type`, `event.time`,
`event.flow.id`, `event.flow.name` and, as they apply, `event.step`,
`event.uri` (the step's URI scheme), `event.duration` (milliseconds) and the
`error.*` headers of an error route, so `${exception.message}` works. An
exchange or step event has the `Correlation-Id` and trace of the message it is
about and names that message as its cause (`Causation-Id`). The body is a JSON
summary of the same facts; **an event never carries the payload** of the
message.

- Events cost nothing unless a flow listens: the engine asks first, and
  nothing is made for a type nobody subscribed to.
- An event source subscribes like a topic source: while the flow runs, with a
  buffer of its own and no replay. Publishing never makes a flow wait. When a
  buffer is full the event is dropped for every subscriber of that type (a
  topic admits a message to all subscriptions or to none) and counted
  (`Runtime.DroppedEvents`).
- A message that comes from an event source gives no `exchange.*` or `step.*`
  events itself, and neither do the messages that carry its `event.type` header
  on to other flows, so a flow that reacts to events cannot trigger itself.
  Events of state changes are not suppressed.
- In a service, event sources stop last, so they still see the last events of
  the other flows.

`testdata/examples/events/` logs a failure of another flow.

### Subscriptions

Every step of a flow is a stream: a place where a message is processed, and a
place where other flows can pick it up. A flow whose source is
`subscribe:<flow>/<step>` gets every message that leaves that step, and the
flow that is subscribed to is not changed for it: it has no wire tap, no topic
and no knowledge of its subscribers. A view, an audit trail or an alert is a
flow that is added beside it, or taken away again.

```
flow orders {                      # not changed in any way
  queue:orders as in
    -> setheader(name: "status", value: "validated") as validate
    -> ... as enrich
    -> ... as charge
    -> ... as archive
}

store totals { durable: true }

# deployed later: a total per customer of everything charge ever let through
flow customer-totals {
  subscribe:orders/charge(name: "customer-totals", from: "beginning") as in
    -> store:totals(operation: "get", key: "${header.customerId}", headerName: "total", default: "0")
    -> setheader(name: "total", value: "${sum(${header.total},${header.amount})}")
    -> store:totals(operation: "put", key: "${header.customerId}", value: "${header.total}")
}

flow charge-alerts { subscribe:orders/charge(status: "failed") as in -> log(showHeaders: true) }
flow watch         { subscribe:orders/enrich as in -> log(showBody: true) }
```

The step is named in the URI, cut at the first slash (so `subscribe:orders/pay/charge`
is the step `pay/charge`, a step of a block), or with the options `flow` and
`step` (for a flow id that holds a slash); not both. The id of the flow's
source gives every message the flow receives.

| Option | Default | Meaning |
|---|---|---|
| `status` | `completed` | `completed`: the messages that left the step. `failed`: the messages as they were when the step failed, after its redeliveries. `any`: both |
| `from` | `latest` | Where a subscription without a saved position starts: `latest`, what leaves the step from now on, or `beginning`, the oldest message the history retains |
| `name` | – | Makes the position durable: letters, digits, `_`, `.` and `-` (as a store). A name is one position in one stream |

**What "left the step" means** is the same in both modes, and the same as
`Transition.Output()` of the [message history](#message-history):

| Step | A subscriber gets |
|---|---|
| the source | the message as the flow received it, before any step |
| an action or a sink | the message as the step left it, once it completed |
| a router | one message per route it takes, as it is sent along that link, with the header `subscription.link` (the index of the link); a router that takes no route (a filter that drops) gives nothing. A loop gives one per round |
| a step that releases messages by itself (`aggregate`) | each message it releases |
| any step, with `status: "failed"` | the message as it was when the step failed, with `error.message` (at most 500 characters), `error.step` and `error.class` |

Steps in a branch of a router, in a parallel branch, in an error route and in
an `after` or `onError` chain are steps like any other. A message that a
[replay or a resume](#replay-and-resume) puts back is not an output; the steps
that then run are, so a step that a replay really runs again is delivered
again, as a new state. Not delivered: a failure that an error handler took
(`caught`, subscribe to the failed step instead), what a router gathered, and
the end of an exchange.

**The message** a subscriber gets is a child of the one that left the step: a
`Message-Id` of its own, the other message as its `Causation-Id`, the same
`Correlation-Id` and trace. It has the body and the headers as they were at
that step, and not the flow variables of the other flow, nor its exchange: a
subscriber is never whom that flow answers. Added are `subscription.flow`,
`subscription.step`, `subscription.status` (`completed` or `failed`) and
`subscription.time` (RFC 3339, when it left the step). With a history the
message keeps its state (`metadata.state`), so the first state of the
subscriber's execution has the state subscribed to as its parent: the
subscription is an edge in the history, as a queue between two flows is, and
`dif history --correlation <id>` shows an order and what its subscribers made
of it.

#### Two modes

The options alone choose the mode; a subscription is never quietly given the
other one.

| | Live | With a position (replay) |
|---|---|---|
| Chosen by | no `name`, and `from: "latest"` | a `name`, `from: "beginning"`, or both |
| Needs | nothing: works without a history, and for flows loaded without a runtime | the message history: a service with `channels.history`, and the flow recorded in it |
| Delivery | at most once | at least once, over what the history retains |
| Order | per subscriber, the order in which messages left the step | the order of the history, one message at a time: the next comes when the flow is done with the one before |
| While the subscriber is stopped | missed | kept (with a `name`): it continues where it was |
| Slow subscriber | a buffer of 10,000 messages; when it is full, messages are dropped for that subscriber and counted (`droppedTaps`) | it falls behind; the history does not wait for it |
| `Message-Id` | new | the same every time a state is delivered |

**Live.** The engine asks at every step whether anybody listens there, which
costs one atomic load while no live subscription runs at all; a flow that is
subscribed to copies the message once per subscriber, at that step only. The
flow never waits for a subscriber and never fails because of one. A
subscription exists from the start of its flow to its stop, so a subscriber
that is loaded later, or again after a `--watch` reload, listens to the flows
that run then. A paused subscriber keeps buffering.

**With a position.** The subscription reads the history from its own
position:

- `name` and `from: "latest"`: the first start begins at the end of the
  history; every later start continues from the saved position, so what left
  the step while the subscriber was stopped comes then.
- `name` and `from: "beginning"`: the first start begins at the oldest record
  the history retains; later starts continue from the saved position.
- `from: "beginning"` without a name: every start reads everything again.
  Nothing is saved. This fits a view in memory that is built again at start.

The position of a named subscription is kept in the durable store
`dif.subscriptions` of the runtime (it shows in `/status` with the other
stores), by name, with the step it belongs to: the same name for another
step, and the same name in two flows that run at once, are refused at start.
It is written at most once a second, and when the subscription stops. After a crash the messages since the
last write come again, with the same `Message-Id` as before: the id is made
from the name (without one: the flow and the id of its source) and the state.
An `idempotent` step, whose key is the `Message-Id` by default, then lets each
through once.

A message is done when the subscriber's flow is done with it, **whether it
failed or not**: the position moves on. A message that keeps failing does not
hold up the ones after it; it is the business of the flow's error route (or a
dead letter queue), and as the subscriber is recorded too, `dif replay` can
run it again.

The history is not kept for a slow subscriber. When a position is older than
what is retained, the subscription logs how far, continues at the oldest
record, and marks the next message with `subscription.gap: "true"`; `/status`
counts it (`gaps`). The same mark follows an output whose record is still
there while the snapshot it builds on was dropped (`skipped`). A gap never
stops the service. A value the history did not keep (larger than
`maxValueBytes`) is missing in the message, and `subscription.incomplete`
lists the keys. Further headers in this mode: `subscription.name` and
`subscription.state` (the id of the state, as `dif history --state` takes it).

#### Diagnostics and monitoring

`dif validate` checks the subscriptions of a program; unlike the findings of
the [static checks](#static-flow-checking), the errors also keep the program
from loading.

| Code | Severity | When |
|---|---|---|
| `subscribe-invalid` | error | no step is named, both forms are used, the name has other characters, or the flow subscribes to a step of its own (every message it took would give it another) |
| `subscribe-unknown-step` | error | the flow is in the program and has no such step; the hint has the ids that were probably meant |
| `subscribe-unknown-flow` | warning | the flow is not in the program. It may be loaded beside it; if not, the subscription gets nothing |
| `subscribe-no-history` | error | the subscription has a position, and the service configuration is known (`dif validate --config`, `dif run`) and has no `channels.history`, or the flow says `history: false`, or `record` is `"marked"` and the flow does not say `history: true` |

Without a configuration nothing is known of the history, so plain
`dif validate` does not report `subscribe-no-history`; the subscription then
fails when its flow starts, with the same reason. A program has a `subscribe`
link from the step to the subscriber (`dif describe --output json`), which
[`dif diagram`](#diagrams) draws dashed. Camel has no equivalent: `dif export`
leaves a comment, and refuses with `--strict`.

`/status` has a `subscriptions` block when a subscription runs or missed
something: `live` (per subscription: `flow`, `node`, `status`, `waiting`,
`delivered`, `dropped`) and `droppedTaps`; `replay` (`name`, `flow`, `node`,
`position`, `caughtUp`, `delivered`, `gaps`, `skipped`) and `gaps`.
`/metrics` has `dif_subscriptions{mode="live"|"replay"}`,
`dif_subscription_dropped_taps_total` and `dif_subscription_gaps_total`.
`Runtime.Subscriptions()` returns the same.

#### Limits, and what else there is

- Retention does not know the subscribers: it drops by size and age, also
  what a subscriber has not read yet.
- There is no index: a subscription with a position reads the history
  sequentially from where it is, passing over the records of other steps and
  flows (cheaply: they are not decoded). Every write to the history wakes it.
- A router delivers per route, and a subscriber cannot ask for one route; it
  can filter on `subscription.link`.
- A subscriber of a flow that is not recorded (`history: false`) can only be
  live. A flow that is loaded with `api.Load`, without a runtime, likewise.
- Two flows that subscribe to each other's steps feed each other for ever;
  only a subscription to the flow itself is refused.
- When a service stops, a live subscriber stops after the flows it listens
  to, and what it has buffered is processed first. A live subscriber that is
  stopped on its own discards what it has buffered. A subscriber with a
  position stops with the sources of the service: its flow finishes the
  message it has, and what it has not read yet it reads at the next start,
  so a long backlog does not hold up a shutdown. A message that fails while
  its flow is stopping, as one that a forced stop cut off, comes again.

An [`event`](#events) source tells that something happened, without the
message: use it to react to a failure or a stop. A [`topic`](#topics) is
published to on purpose, by a step of the publishing flow, and has no
history. A subscription needs neither a step nor a decision in the flow it
listens to, and can start in the past.

Runnable example: [testdata/reliable/subscriptions](testdata/reliable/subscriptions/README.md),
a view that is deployed after the orders it covers.

### Materialized views

A `view` declaration turns any step of a flow into a continuously maintained,
queryable table declared directly in DIL (`dil.core.views`), without changing
the source flow. Runnable example: [testdata/reliable/views](testdata/reliable/views/README.md).

```dil
view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  where: "${header.amount} > 0"
  fields: {
    orders:    { op: "count" }
    total:     { op: "sum",  value: "${header.amount}" }
    avgOrder:  { op: "avg",  value: "${header.amount}" }
    maxOrder:  { op: "max",  value: "${header.amount}" }
    lastOrder: { op: "last", value: "${header.orderId}" }
  }
}
```

- **Target & mode:** `from: "<flow>/<step>"` (or separate `flow` and `step`
  options for flow ids with slashes), `status: "completed" | "failed" | "any"`
  (default `"completed"`), `start: "beginning" | "latest"` (default
  `"beginning"`), `durable: true | false` (default `false`), `maxKeys` (default
  `100000`). Durable views and `start: "beginning"` views project from the
  message history (`channels.history`), committing row updates together with
  the history cursor and last processed `stateId` atomically in one channel
  journal write so restarts never double-count. In-memory views with
  `start: "latest"` project live via the engine tap and need no history.
- **Reducers:** `count`, `sum`, `avg`, `min`, `max`, `first`, `last`, `set`
  (bounded distinct values), and `latest` (optional `value`, defaults to
  message body).
- **Querying inside flows:** Use the `view:<name>` action (`operation: "get" |
  "list" | "query"`, `key`, `where`, `sort`, `limit`, `headerName`, `default`)
  or Simple expressions `${view:<name>:<key>}` and
  `${view:<name>:<key>.<field>}` (supporting imported `<namespace>:<name>` and
  nested keys like `${view:customer-totals:${header.customerId}.total}`).
- **Querying from the CLI:** `dif view [name]` lists or queries views offline
  from a channels directory (`--dir` or `--config`), materializes a `.dil` view
  on the fly against recorded history (`--dir ... --file views.dil`), or
  queries a live service (`--address host:port` authenticated with
  `DIF_REPLAY_TOKEN`).
- **Diagnostics, monitoring & tooling:** `dif validate` reports `view-invalid`,
  `view-unknown-step`, `view-unknown-flow` (warning), and `view-no-history`.
  `/status` includes view metadata (never row data), `/metrics` exposes
  `dif_view_keys` and `dif_view_events_total`, and `/views` + `/views/<name>`
  are served behind `DIF_REPLAY_TOKEN`. `dif diagram` renders views as cylinder
  nodes linked from their source steps/flows, and `dif export` emits Camel
  comments and refuses with `--strict`.

### Compensating rollback

Steps can declare a `compensate` route (alongside or instead of `catch`) and
`store` steps can set `compensate: true` to turn a flow's versioned state graph
into a transactional Saga. Runnable example:
[testdata/reliable/rollback](testdata/reliable/rollback/README.md).

```dil
flow checkout(history: true, rollback: "auto") {
  rest(method: "post", path: "/checkout") as in
    -> store:inventory(operation: "put", key: "${header.sku}", value: "${header.newQty}", compensate: true) as reserve-local
    -> https:/reserve(connection: "warehouse") as reserve
         compensate(maximumRedeliveries: 2, redeliveryDelay: 250) as undo-reserve {
           https:/release(connection: "warehouse") as release-warehouse
         }
    -> https:/charge(connection: "payments") as charge
         compensate as undo-charge {
           https:/refund(connection: "payments") as refund-payment
         }
    -> https:/ship(connection: "shipping") as ship
    -> log as complete
}
```

- **Flow option `rollback`:** `"auto"` (default whenever any step has
  `compensate`) automatically unwinds completed compensable steps in strict
  reverse order (LIFO) when a step fails without a matching `catch` or
  `on error` route. `"manual"` skips automatic rollback so operators trigger it
  explicitly with `dif rollback`.
- **Exact historical state & headers:** Each compensation route receives the
  exact message state as it left the compensated step, plus `rollback.step`,
  `rollback.failedStep`, `rollback.error`, `rollback.targetState`, and
  `rollback.mode` (`"auto"` or `"manual"`). Compensation routes support retry
  options (`maximumRedeliveries`, `redeliveryDelay`, `backoffMultiplier`,
  `maximumRedeliveryDelay`), which do not retry a permanent failure, and
  perform best-effort unwind even if one compensation fails.
- **Automatic `store` undo:** `store:<name>(operation: "put" | "remove", ...,
  compensate: true)` captures the prior key value (or absence) before mutating
  the store and restores/removes it automatically on rollback.
- **Immutable history & manual/post-crash `dif rollback`:** Rollback records
  `compensating`, `compensated`, `compensation.failed`, `exchange.rolled_back`,
  and `exchange.rollback_failed` transitions linking `joins` to the compensated
  step's state id. `dif rollback <message-id> [--to <step>] [--flow <id>]
  [--incomplete] [--force] [--dry-run] --address host:port` invokes
  `POST /rollback` (behind `DIF_REPLAY_TOKEN`), reconstructing each step's
  output state from durable history and skipping any step already recorded as
  `compensated` for idempotent crash recovery.

### Flow links

A flow with a `flowlink` source can be called by other flows of the same `dif`
process: its endpoint is an in-memory queue named after its flow id, so a
message sent before it starts waits until it does. The `flowlink` step sends a
copy of the message to it:

| `transport` | `exchange` (`exchangePattern`) | The sender |
|---|---|---|
| async, seda | one-way (InOnly) | does not wait: the message goes on at once |
| sync, direct, vm | one-way (InOnly) | waits until the target flow has processed the copy; the message goes on unchanged, or fails if the target failed |
| any | request-reply (InOut, the default) | waits for the target flow's outcome, which replaces the message |

The `flowlink` source takes `exchange` too. With `one-way` a sender that waits
gets its own message back as soon as the flow has taken it, and the flow goes on
without it, as an https source with `exchange: "one-way"` does. A request-reply
`flowlink` into such a flow gets nothing of the target's outcome: `validate`
warns `exchange-mismatch` at the step.

Waiting ends after `requestTimeout` (`flow x did not reply within 20s`); a copy
the target has not taken by then is dropped, so it is never processed late.
`flowLinkOutbound.json` and `flowLinkInbound.json` show it: run both, and a
request to the outbound flow is logged by the inbound one.

Conditions (`content`, `filter`) and split expressions are written in these languages; anything
else is rejected when the flow is loaded:

| Language | Supported | Condition holds when |
|---|---|---|
| `simple` | the conditions of Camel's simple language: `==`, `!=`, `>`, `contains`, `regex`, `in`, `range`, `startsWith`, ... joined by `&&` and `\|\|` (see above). Without an operator, the expression must be `true` | the condition holds |
| `xpath` | XPath 2.0 (also functions such as `count()`, `max()`, `distinct-values()`, `year-from-dateTime()`, `if … then … else`, `for … return`): `//person[@id = 1]/name/text()`, `//*:film`, `count(//a) > 2`. Names are namespace aware, as in XPath: `*:name` is a name in any namespace, and the content router binds the prefix `ns` to its option `namespace`. A plain path of element names (`/persons/person`) is found by scanning the document, without a tree | the expression selects a node, or its value is true, a number other than 0 or a text that is not empty |
| `jsonpath` | as Jayway (Camel): `$.store.book[0].author`, `$..author` (deep scan), `[*]`, unions `['a','b']` and `[0,1]`, slices `[:2]`, filters `[?(@.price < 10 && @.isbn)]` with `==` `!=` `<` `<=` `>` `>=` `=~` `in` `nin` `subsetof` `anyof` `noneof` `size` `empty` `contains` and `!`, and the functions `.length()` `.size()` `.min()` `.max()` `.avg()` `.sum()` `.first()` `.last()` `.keys()` `.index(n)`. `@` is the root, in a filter the element tested. Members are visited in key order, not in document order | the path selects a value other than `null` or `false` |

A body that is not XML or JSON matches no xpath or jsonpath condition; a split
of such a body fails the message. An xpath that is not valid, or calls a function that does not exist,
is rejected when the flow is loaded. The XPath 2.0 processor is
[github.com/knroy/go-xml](https://github.com/knroy/go-xml) (pure Go), which also
reads the document into a tree of about 35 times its size; a DOCTYPE in the body is refused.
The text of a selected element is its XML with the namespace declarations it uses;
of an attribute, a text node or a value, the value. The `xpath` language of
`setheaders` and `settenantvariable` sets the text of the first item the expression selects.
`${xpath(expression)}` in a simple expression does the same on the body.

### Converters

The converters turn the body from one format into another; the result is text,
and `Content-Type` is set to the new format (`application/json`,
`application/xml` or `text/csv`). A body that is not the input format fails
the message. They follow the
libraries the DIL components were built on:

| Step | Options (default) | Mapping |
|---|---|---|
| `xmltojson` | `forceTopLevelObject`, `skipWhitespace`, `trimSpaces`, `skipNamespaces`, `removeNamespacePrefixes`, `typeHints` (all false) | json-lib (Camel's xmljson, version 2.4): the root is left out unless `forceTopLevelObject`; attributes are `"@name"`, namespace declarations `"@xmlns:p"` (not with `skipNamespaces`), text beside attributes or children `"#text"`; repeated elements make an array, and so does an element that holds only elements with one name (and whitespace), as json-lib decides; an empty element is an empty array. Values stay strings. With `typeHints`, the attributes `type` (`number`, `integer`, `float`, `boolean`, `string`, `function`), `class` (`object`, `array`) and `null="true"` set the type and are left out; without it they are attributes like any other. Numbers are written as Java does (`1.0` is `1`); text that is no number, with a number `type`, is null. Text that looks like a JSON array or object is parsed as such, as json-lib does |
| `jsontoxml` | `rootName` (o), `arrayName` (a), `elementName` (e), `typeHints` (false), `namespaceLenient` (no effect) | The reverse: members as elements, `"@name"` as attributes, `"#text"` as text, array items as `elementName` elements; starts with an XML declaration. `typeHints` adds `class="object"`, `class="array"`, `type="string"`, `type="number"` or `type="boolean"` to every element (null is `class="object" null="true"`), so `xmltojson` with `typeHints` can restore the JSON |
| `xmltojsonsimple` | `keepStrings`, `removeNamespaces`, `removeRoot`, `hasTypes` (false), `typeValueMismatch` NULL\|ORIGINAL\|ERROR (ORIGINAL) | `{"root": …}` unless `removeRoot`; attributes as `"@name"`, children by name, text beside them as `"jsonContent"`, repeated elements as an array, trimmed text. Numbers, `true`, `false` and `null` become JSON values unless `keepStrings`. With `hasTypes` a `type` attribute (`string`, `number`, `integer`, `double`, `boolean`, `null`) sets the type; text that does not fit becomes `null`, stays a string or, with `ERROR`, fails the conversion |
| `jsontoxmlsimple` | `addRoot` (false), `rootTag` (root), `changeArrayElements` (false), `arrayElementName` (element), `checkJsonKeys` (false) | The reverse: members as elements, `"content"` as text, an array as one element per item named after its key (with `changeArrayElements`: one element holding `arrayElementName` items), `null` as the text `null`, no declaration. A key that is not an XML name fails the message with `checkJsonKeys`, else its invalid characters become `_` |
| `csvtoxml` | `delimiter` (,), `useHeader` or `useHeaders` (false), `encoding` (UTF-8) | `<rows><row><name>value</name>…</row>…</rows>`; with `useHeader` the first record names the fields (invalid characters become `_`), else `field1`, `field2`, … `encoding` only sets the XML declaration; the `encoder` step converts the bytes |
| `xmltocsv` | `includeHeader`, `includeIndexColumn` (false), `indexColumnName` (line), `delimiter` (,), `lineSeparator` linefeed\|carriage_return\|carriage_return_linefeed\|endofline (the system's), `orderHeaders` unordered\|ordered\|ascending\|descending, `quoteFields` all_fields\|non_empty_fields\|non_integer_fields\|no_fields (no_fields), `xPathExpression` | Every child of the root, or every element `xPathExpression` selects, is a record, every child of a record a field (trimmed text); a record without children is one field. Columns in order of appearance, or alphabetical (`ordered` or `ascending`; `descending` from Z). `non_integer_fields` quotes all but whole numbers. A field holding the delimiter, a quote or a line break is always quoted |
| `formtoxml` | – | `a=1&b=2` (form-urlencoded, percent-decoded) becomes `<form><a>1</a><b>2</b></form>`: an element per field in the order of the body, repeated fields repeated; characters a name cannot hold become `_` |
| `flv` | `rules` (the DIL list, passed as JSON text), or an option per rule | Fixed-length values to XML, in the shape of the Java platform. Every non-empty line is matched with the rules: the first whose `matchOn` the line starts with cuts it into its fields, `name[length]` after each other from the start of the line (so `matchOn` is part of the first field), in characters, trimmed; a line no rule matches is left out. `<flv-message>` holds a `<rule matchOn="HDR" fields="header[3]body[5]" />` for each rule, then a `<segment>` for each line with an element per field. A line of a group rule (`group` true) opens a `<group>`, which holds its segment and those of the following lines of other rules, up to the next line of a group rule. Instead of `rules`, every other option is a rule: its name is `matchOn`, or `_group_` and `matchOn` for a group rule, its value the fields, such as `header[3]body[5]`. The rules of the list are tried in its order, the options after them with the longest `matchOn` first, then in reverse alphabetical order, as a flow cannot tell the order of its options |
| `exceltoxml` | `rules` (required; as for `flv`) | xlsx (not xls) to XML: `<workbook>` holds an element per rule, named after its `name`, else its `worksheet`, with a `<row>` per row of the rule's cells and an element per cell (`field1`, `field2`, … or the header names). A rule has `worksheet` (the first if empty), `cellRange` (`A2:C4`; the whole used range if empty), `transpose`, `headerRow` (the first row names the fields) and `discardEmpty` (leave out empty cells and rows). Values only: strings and numbers; dates are Excel's serial numbers |
| `xmltoexcel` | `includeHeader`, `includeIndexColumn` (false), `indexColumnName` (line), `orderHeaders` unordered\|ordered\|ascending\|descending, `excelFormat` xlsx, `useCustomWorksheets` (false), `worksheets` | XML to xlsx with `xmltocsv`'s mapping: each child of the root is a row, each of its children a cell. Numbers are numeric cells, all else text. With `useCustomWorksheets`, `worksheets` (a JSON list of `{name, xPathExpression}`, also as `RAW(<base64>)`) makes a worksheet per entry whose rows are the elements the path selects (the root's children if it is empty) |
| `xmltoedifact` | `edifactType` (no effect) | The XML form of an EDIFACT interchange, as Smooks writes it (`env:UNB`, `iftmin:BGM`, composites such as `c:C002`), to EDIFACT with the default delimiters, one line without breaks. An element named by three upper-case characters is a segment, its children are its elements and a child with children a composite; the elements above (interchange, message, segment groups) are walked through. It is structural: DIF has no message definitions, so an element the XML omits is not restored as an empty position (`BGM+340+347605` where `BGM+340++347605` was meant). Keep a position by leaving the element in the XML, empty |
| `docconverter` | `convert` xmltojson\|csvtoxml\|… (any of csv, xml, json, yaml to another; xmltojson) | Converts the body between CSV, XML, JSON and YAML through one tree of ordered objects. CSV is the table the platform writes, `rows`, a `row` per record, an `item` per cell, all text (`{"rows":{"row":[{"item":["a","b"]}]}}`); to CSV only such a table converts (cells quoted where CSV needs it), anything else fails the message. XML is read as `xmltojsonsimple` reads it and written as `jsontoxmlsimple` writes it; CSV to XML starts with `<?xml version='1.0' encoding='UTF-8'?>`. JSON and YAML keep their types; XML and CSV have none, so they stay text in JSON and a number, `true`, `false` or `null` is that value in YAML. YAML is written as Jackson writes it: `---`, strings in double quotes; from XML its members come in the order of a Java HashMap, as the platform's output does. A YAML document is read with the first of several, aliases resolved |

The Kamelets only pass these options on to Assimbly's components, so where a
detail is not defined by json-lib or org.json (the CSV element names, the
`hasTypes` type names, `checkJsonKeys`), DIF's choice is the one above. That
goes for the XML shapes of `formtoxml`, `exceltoxml` and `xmltoedifact`
too: their Java code is not in this repository. The shapes of `flv`,
`xmltojson` and `xmltojsonsimple` follow the answers of the platform in the
regression tests.

New steps plug in without touching the engine:

```go
api.RegisterStep(api.StepDefinition{
	Name:   "upper",
	Kind:   "action",
	Schema: []byte(`{"type": "object", "additionalProperties": false}`),
	New:    func(stepID string, p stepdef.Params) (stepdef.Processor, error) { return upper{}, nil },
})
```

### HTTPS

The `https` source makes a flow an HTTPS endpoint, request-reply: a request
becomes a message (body = request body; request headers = message headers; query
parameters = message headers too, so `?config=A` sets the header `config`, unless a
request header has that name, and `body` and `metadata.*` are never set from the
query; plus `http.method`, `http.path`, `http.query` and `http.uri` with
`preserveHttpHeaders`), and the caller gets the final message body back, with
its `Content-Type` header (default `text/plain; charset=utf-8`) and the other
headers of the message, as Camel's HTTP consumers return them. Not returned
are `body`, `metadata.*`, `http.*` and `error.*`, the headers of one HTTP hop
(`Connection`, `Content-Length`, `Host`, `Transfer-Encoding`, ...), the
credentials `Authorization`, `Proxy-Authorization` and `Cookie`, and `Date`;
neither are values that have no text form (maps, lists, bytes). Line breaks in a
value become spaces. A flow that wants a header out of the reply
sets it; one that wants to keep the request's headers private starts with
`removeheaders`, or has `headers: "scoped"` so that its calls onward do not
send them (see [Headers at the endpoint
boundary](#headers-at-the-endpoint-boundary)).

| Outcome | Response |
|---|---|
| message processed | 200 with the final body |
| message failed, handled by the error route | 200 with the error route's final body |
| message failed | 500 with `internal error (Message-Id <id>)`, the id of the message to quote; with `exposeErrors: true` the error's text. The full error is in the flow's log and the error registry (`errors`) either way |
| input breaks the service contract | 400 with the reason |
| contracted fault (`return` with status error) | 500 with the fault message |
| flow stopping or stopped | 503 |
| no flow serves the path | 404 |

A paused flow holds requests until it is resumed. Flows of one runtime on the
same host:port share one listener, each on its own path (`matchPrefix` also
serves the paths below it); a second flow on a path already served fails to start, and its log
says why (`source stopped: path … is already served by another flow`).

The `https` action calls an endpoint with the message: the body (with POST,
PUT, PATCH and DELETE) and its string headers, except those that `excludeHeaders`
matches and, in a flow with `headers: "scoped"`, the request headers it passes
on unchanged that `forwardHeaders` does not name. It maps the trace ID to `DIF-Trace-Id` and never
sends other `metadata.*` or `http.*` headers. The response sets
the body, `http.status` and `Content-Type`. An error status fails the message
only with `throwExceptionOnFailure` (or `useErrorRoute`, the designer's name for
it). With `authMethod` Basic the credentials go with every request. With
`retryRequests` a call that cannot connect, or that the server answers with 503,
is tried again `retryAttempts` times, `retryInterval` apart. Mutual TLS
(`authMethod` MutualSSL, `mutualTls`) is not supported yet, and a flow that asks for it
does not load.
Cookies in the cookie store (see `setcookie`) for the host and path go along,
and cookies the server sets are kept, for all flows of the runtime. An empty
`trustStoreFile` trusts the system's root certificates instead of a trust store.

The `rest` source is the https source for one method on a path of the REST
address (`0.0.0.0:9002` by default, as Camel's rest configuration in the Java
platform); all rest sources share it, and other methods get 405. The `rest`
action calls `host` + `path` (by default this dif's REST address).

#### Headers at the endpoint boundary

A request's headers become message headers, and the https action sends a
message's headers on: by default, a flow that relays a request passes the
caller's `Authorization`, `Cookie`, `User-Agent` and every other header on to
the system it calls (Camel's "header scope pollution"). The reply to the caller
never carries `Authorization` or `Cookie`, but the call onward does. A flow
parameter decides it: nothing crosses an endpoint boundary unless declared.

```text
flow relay(headers: "scoped") {
  rest(method: "post", path: "/orders") as in
    -> setheader(name: "X-Tenant", language: "constant", value: "acme") as tenant
    -> https:/orders(connection: "erp", forwardHeaders: ["X-Request-Id"]) as erp
}
```

A client calls it with `Authorization`, `Cookie`, `User-Agent` and
`X-Request-Id`. The ERP system gets:

| Header | `headers: "open"` (the default) | `headers: "scoped"` |
|---|---|---|
| `Authorization` (from the client) | sent on | not sent |
| `Cookie` (from the client) | sent on | not sent |
| `User-Agent` (from the client) | sent on | not sent (DIF's own goes) |
| `X-Request-Id` (from the client) | sent on | sent, because the step names it |
| `X-Tenant` (set by the flow) | sent | sent |
| `Content-Type` (describes the body) | sent | sent |

- `headers` is `open` (the default, the behaviour of earlier versions) or
  `scoped`, in any case; anything else is a validation error (`option-enum`)
  at the parameter. An integration's field is the default of its flows, and a
  flow's own value wins: `integration shop(headers: "scoped") { flow relay { ... } }`.
- Wire sources record the headers they bring in, query parameters that became
  headers included, as `metadata.inbound`: the `https` and `rest` sources, and
  a STOMP `SEND` to a served channel. The record travels with the message,
  through queues, topics and flow links to other flows too, until another wire
  source receives it: a scoped flow behind a channel does not send the
  caller's credentials on either.
- In a scoped flow, a step that sends headers out does not send a header whose
  value still equals the value it came in with, unless the step's
  `forwardHeaders` names it. A header the flow set or changed goes out (set to
  the very value it came in with, it counts as unchanged). `Content-Type`,
  `Content-Encoding` and `Content-Language` describe the body and always go
  with it. The identity headers and `DIF-Trace-Id`, the step's own
  credentials (`authMethod` Basic), the cookie store and the rest action's
  `Accept` (`consumes`) are the step's own and always go.
- `forwardHeaders` is a list of header names (`["X-Request-Id"]`) or the same
  as comma-separated text (`"X-Request-Id, X-Trace-*"`); `*` stands for any
  text and `?` for one character, not case sensitive. It has no effect in an
  open flow.
- The hop-by-hop exclusions (`Connection`, `Host`, `Proxy-Authorization`, ...)
  and `excludeHeaders` apply in both modes.
- Covered are the `https` and `rest` actions, the steps that send message
  headers out. The other outbound steps (`graphql`, `soap`, `smtp`, `as2`,
  `sftp`, ...) send only the headers their options name. Not covered are the
  reply to the caller (it goes back to whoever sent the headers) and a served
  channel's STOMP `MESSAGE` frames, which carry a message's headers to the
  subscribers the service configuration admits, outside any flow.

`dif validate` warns `header-leak` at an outbound step of an open flow that the
headers of a wire source reach with no `removeheaders` step on the way. The
message names the source and says that credentials go along; the hint is to
add `headers: "scoped"` to the flow or a `removeheaders` step. The example
`testdata/examples/relay-scoped.dil` is the relay above.

Security notes:

- A failed flow answers its caller with 500 and `internal error (Message-Id
  <id>)`; the error's text, which may name hosts, paths or queries inside, only
  with `exposeErrors: true` on the source. The id is the one the flow log and
  `errors` show. Contract input errors (400) and contracted faults keep their
  detail: they are part of the declared contract. A request that cannot be read
  is answered with 400 and why (such as `request body too large`), which is
  about the caller's own request.
- `log(showHeaders: true)` masks the values of credential headers as `***`.

TLS uses PKCS#12 keystores (`.p12`), read by DIF's own reader in `keystore`
(no dependencies). It supports what Java keytool (JDK 18+) and OpenSSL 3 write
by default: PBES2 with PBKDF2 and AES; legacy 3DES/RC2 keystores are rejected.

| Keystore | Used by | Default file | Password |
|---|---|---|---|
| server identity: private key + certificate | https source, STOMP listener (`channels.stomp.tls.identity`) | `security/server-identity.p12` | option `serverIdentityPassword`, else `DIF_SERVER_IDENTITY_PASSWORD` |
| trust store: certificates to trust | https action | `security/outbound-truststore.p12` | option `trustStorePassword`, else `DIF_TRUSTSTORE_PASSWORD` |

Paths are relative to the working directory. Keystores are read when the flow
is loaded, so a missing file or a wrong password rejects the flow. The action
trusts only the trust store's certificates.

```text
$ DIF_SERVER_IDENTITY_PASSWORD=… DIF_TRUSTSTORE_PASSWORD=… go run ./cmd/dif
> run testdata/examples/httpsInbound.json
$ curl -k -d hello https://localhost:9001/_new2/httpsInbound
12345
```

### Encrypted values

Any option can hold a password, token or API key as an encrypted value,
`ENC(salt|iv|cipher)`, in the format of the Java `EncryptionUtil` of the
platform: each part in base64, AES-256-CBC with PKCS#5 padding, and a key
derived from the password and the salt with PBKDF2WithHmacSHA1 (10000
iterations). Flows made for the Java platform work as they are.

```json
"options": { "password": "ENC(MUIgE3IHqgPmUQ9qyyOdtw==|3v7+OIgbaGdiodkVvrY4XQ==|jjpsKDsxY7aaQYFZU5yz8A==)" }
```

(That value is `hunter22`, encrypted with the password `vector-password-1`; the
Java platform made it, and the tests decrypt it.)

The password is `DIF_ENCRYPTION_PASSWORD`, or the file that
`DIF_ENCRYPTION_PASSWORD_FILE` names (a mounted secret; one trailing line feed is
removed). Values are decrypted when the flow is loaded, in the options that a
step is built with; a value may also be part of a longer text, such as a URI
(`...?password=ENC(...)`). Validation and `describe` do not decrypt, need no
password, and show no option values. Text that only looks like `ENC(...)` is
left as it is. A flow with an encrypted value is rejected when there is no
password or when it is wrong (the error names the option and never shows the
value). The format has no integrity check: about one wrong password in 256 does
not fail but gives garbage, so a wrong password may only show when the remote
system refuses the login.

Encrypted values in `core.connections` are decrypted in the same way, in the options of
the steps that use the connection.

### FTP, FTPS and SFTP

The `ftp`, `ftps` and `sftp` steps work on a directory of a remote server as the `file`
steps do on a local one, and are the same apart from the connection:

- The URI is `ftp:[//][user@]host[:port]/directory`. The directory is below the
  login directory; `ftp:host//a/b` is the absolute `/a/b`. Ports default to 21
  (`ftps`: 990 with `implicit`) and 22. `RAW(...)` around a value (as DIL writes passwords and folder names) is
  removed.
- The **source** polls every `delay` ms, reads up to `maxMessagesPerPoll` files
  and emits a message each: the body is the content, `file.name` the path below
  the directory. Once the flow has processed a file, it is deleted (`delete`) or
  moved to the folder `move` below the directory, keeping its place in it; if
  processing failed, it is moved to `moveFailed` (empty leaves it, so it is
  consumed again). Entries starting with a dot are skipped, and so are the move
  folders in a recursive search. A failed poll (a server that is down, a login
  that fails) is logged and tried again. A file that could not be moved is not
  consumed again until it changes, which avoids a loop of duplicates. With
  `readLock` changed, a file is taken only if it is unchanged since the last poll.
- The **sink** writes the body to the file named by `fileName`, else the header
  `file.name`, else `CamelFileName`, else the trace id. A name must stay below the
  directory (no `..`). `Append` adds to the file, `Fail` and `Ignore` check for it first.
- **`ftpenrich`** and **`sftpenrich`** replace the body with the content of the
  first file the options select, then delete it or move it to `move` (not if
  `move` is empty). Without a file the message passes on unchanged, or fails with
  `abortMode`.
- `disconnect` false keeps the connection open between uses, and closes it
  after 30 seconds idle; a failed use opens a new one.
- Not supported, and rejected: `implicit` on `ftp` (use `ftps`), active FTP
  (`passiveMode` false). Other options of the Java platform (`stopIfNoFileFound`,
  `maxMessagesPerPoll` of an enricher, `hostName` and `port`, which the URI
  gives) have no effect or are not offered.
- **`ftps`** (source, sink and `ftpsenrich`) is FTP over TLS (RFC 4217), as Camel's
  `ftps` component: explicitly, `AUTH TLS` before the login, or with `implicit`
  true TLS from the first byte; then `PBSZ 0` and `PROT P`, so the data
  connections are TLS too. They resume the TLS session of the control connection,
  which servers often require, and their handshake follows the transfer command.
  The server's certificate is checked against `trustStoreFile` (a PKCS#12 trust
  store, `security/outbound-truststore.p12` by default, as for the https steps;
  `trustStorePassword`, env `DIF_TRUSTSTORE_PASSWORD`), or the system's roots if
  it is empty. The password comes from `DIF_FTPS_PASSWORD` if the option is not
  given. A server that does not do TLS fails the connection.
- FTP is plain text: the password and the files cross the network unencrypted.
  It is written with the standard library: passive mode (EPSV, then PASV, always
  to the address it connected to), and MLSD or, if the server has no MLSD, `LIST`
  in the Unix or DOS format. Symbolic links are left out.
- SFTP logs in with the password and/or the private key. **The server's key is
  checked** against `knownHostsFile` (default `~/.ssh/known_hosts`), and a
  missing file or an unknown server fails the connection with a hint; the Java
  platform does not check. `strictHostKeyChecking` false turns the check off,
  which leaves the connection open to impersonation. SFTP uses
  `github.com/pkg/sftp` and `golang.org/x/crypto/ssh`.
  `socketTimeout` bounds connecting and logging in; an operation on an open SFTP
  connection ends when the flow stops.

### Example flows

`testdata/examples/` holds the example flows and `testdata/regression/` the flows
of real use cases, grouped as in the designer. Every flow in them builds, which
`go test ./test/dil` checks (given the keystores that test sets up); flows that
need a step DIF does not have yet (rabbitmq, groovy, ...) are not kept.
`setoauth2-CustomForBVG` and `setoauth2-GoogleDrive` need an endpoint and a
client, in the options or the environment (see `oauth2token`). The flows
`testdata/hello.json` and `testdata/timer.json` are DIF's own, used by the tests
and the examples in this README.

## Diagrams

`dif diagram <file|dir>... [--level step|flow] [--flow id] [--format mermaid|markdown] [--output path]`
draws a program as a [Mermaid](https://mermaid.js.org) flowchart: text that
GitHub, GitLab and most Markdown viewers render. It is the visual form of the
model `describe` lists, at two of DIL's levels:

- `--level step` (the default) draws the steps of a flow. The shape tells the
  kind of a step: a source is rounded, an action a rectangle, a router a
  diamond and a sink a rectangle with double sides. A link carries its rule
  (`when`, `otherwise`, `wiretap`) and the language of its condition. A `catch`
  is a dashed link from its step to its error route, with the number of
  redeliveries; any other error handler is a hexagon with a dashed link to its
  route. The steps of a [block](#typed-functions-and-reusable-actions) are in a
  box named after the call and its processor, and the steps an
  [interceptor](#interceptors) added have a dashed border. A program of several
  flows is one chart with a box per flow; `--flow id` draws one of them.
- `--level flow` draws the flows of a program: a box per integration, a node
  per flow, and a link per `flowlink`, `service` call (with the name of the
  service) or `event` source between two flows, and from a flow that writes to
  a queue or topic to each flow that reads from it. A
  [subscription](#subscriptions) is a dashed link from the flow that is
  subscribed to, with the step (`subscribe enrich`, `subscribe charge (failed)`);
  at the step level, in a chart of several flows, it starts at that step and
  ends at the source that subscribes. Such a link says the kind
  of the channel and never its name: `queue`, `topic`, `deadletter`, `request`
  (the queue a `request` step sends to) or `reply` (the flow that gets the
  replies to those requests). A flow that only calls others is `inbound`, one
  that is only called is `outbound`, one that does both is `mediation`.

```text
$ dif diagram testdata/examples/orders-catch.dil
```

```mermaid
flowchart LR
  s_in(["in<br/>rest"])
  s_charge["charge<br/>https"]
  s_queue_1[["queue-1<br/>queue"]]
  s_queue_2[["queue-2<br/>queue"]]
  s_deadletter_1[["deadletter-1<br/>deadletter"]]
  e_fallback{{"on error<br/>fallback"}}
  s_in --> s_charge
  s_charge --> s_queue_1
  s_charge -.->|"catch: 3 redeliveries"| s_queue_2
  e_fallback -.-> s_deadletter_1
```

`--format mermaid` writes one chart. `--format markdown` writes a `##` heading
and a `mermaid` code block per flow (one block at the flow level), a page to
keep beside the flows: `dif diagram flows/ --format markdown --output
docs/flows.md`. `--output` writes a new file and never overwrites one. Several
files and directories are read as one program, as `dif test` reads them, and
the program must be valid, as for `describe`.

A chart shows names only: the ids of steps, flows, integrations and error
handlers, the names of steps, processors, maps and services, the rule and
language of a link, the number of redeliveries and the names of the options
that restrict a handler. It never shows an option value, an expression or
condition, a URI path, the address of a connection, the name of a queue or
topic, or a file path. A label is always quoted and escaped, and node ids are
made from the ids of the flow with a prefix (`s_` step, `e_` error handler,
`b_` block, `f_` flow, `g_` integration), so no id of a flow can break a chart.
Mermaid draws at most 500 links and 50,000 characters by default; above that
`diagram` still writes the whole chart and warns on the error output.

The MCP server has the same as the tool `dif_diagram`.

## Exporting to Apache Camel

`dif export <file|dir>... [--to camel-yaml|camel-xml] [--flow id] [--queue-scheme seda|jms|activemq] [--strict] [--output path]`
transpiles validated DIF flows (in `.dil`, `.json`, `.yaml`/`.yml` or `.xml`) into portable Apache Camel 4 YAML DSL (`--to camel-yaml`, the default) or Camel XML DSL (`--to camel-xml`).

Export runs purely read-only after schema validation, flow-link checking, and static `flowcheck` analysis: it never constructs live processors, opens sockets, reads keystores, creates directories, or decrypts `ENC(...)` values. Sensitive options (`password`, `authPassword`, `accessToken`, `clientSecret`, `refreshToken`, `privateKeyPassphrase`, `trustStorePassword`, `serverIdentityPassword`, `token`, `auth`, URI userinfo, typed connection passwords, and any `ENC(...)` value) are emitted as Camel property placeholders (such as `{{dif.<step>.<option>}}`) with a structured `secret-placeholder` warning on `stderr`, keeping `stdout` clean valid YAML or XML for piping:

```text
$ dif export testdata/examples/orders-catch.dil > orders.camel.yaml
$ dif export testdata/examples/orders-catch.dil --to camel-xml --queue-scheme jms --output orders.camel.xml
```

```yaml
- onException:
    id: fallback
    exception:
      - java.lang.Exception
    handled:
      constant: "true"
    steps:
      - to:
          id: deadletter-1
          uri: seda:DLQ
- route:
    id: orders
    from:
      id: in
      uri: rest:post:/orders
      steps:
        - onException:
            id: catch-1
            exception:
              - java.lang.Exception
            handled:
              constant: "true"
            redeliveryPolicy:
              maximumRedeliveries: 3
              redeliveryDelay: 500
            steps:
              - to:
                  id: queue-2
                  uri: seda:failed-charges
        - to:
            id: charge
            uri: https://payments.example/v1/charge?httpMethod=GET&throwExceptionOnFailure=false
        - to:
            id: queue-1
            uri: seda:orders
```

- `--queue-scheme` chooses `seda` (default), `jms` or `activemq` for `queue`, `topic` and `deadletter` steps.
- `--flow` exports a single flow from a multi-flow program.
- `--strict` fails instead of emitting partial output when any step has no direct Camel mapping (`unsupported-step`, such as `mapper`, `store`, `event`, `subscribe`, `service`, or `guard`). In non-strict mode, unsupported steps emit a structured warning on `stderr` and a comment at the corresponding point in the generated route.
- `--output` writes a new file and never overwrites an existing file.

The MCP server exposes the same transpiler as the `dif_export` tool.

## Packages

| Package            | Role                                                                     |
|--------------------|--------------------------------------------------------------------------|
| `message`          | `Message`: one map with the body, headers and `metadata.*` headers        |
| `steps/definition` | Processor contracts (`SourceProcessor`, `ActionProcessor`, `RouterProcessor` with `Route` and `Link`, `Gatherer` with `Outcome`, `Releaser`, `Looper`, `SinkProcessor`), the optional stop hook `Stopper`, the mark of a permanent error (`Permanent`, `IsPermanent`) and `Definition` (with the optional `Channels`: the queues and topics a step reads from and writes to, known from its options); `NodeLog`, the log of what left the steps as a subscription reads it |
| `steps/registry`   | Processor registry by URI scheme and kind; JSON Schema validation of step options; gives routers their links; the step catalog (`Steps`: tiers, options, capabilities, effects, examples) |
| `steps/impl`       | Built-in steps (timer, repeater, counter, file, https, log, setbody, setheader, setheaders, removeheaders, replace, simplereplace, base64totext, base64tobinary, texttobase64, binarytobase64, setbodyasstring, zip, unzip, throttle, encoder, passthrough, message, queue, deadletter, flowlink, setuuid, setbodybyheader, setheaderbybody, delay, logger, simplevalidator, wastebin, rest, graphql, smtp, smtps, jsonvalidator, xmlvalidator, schematron, xslt, velocity, fileenrich, settenantvariable, gettenantvariable, removetenantvariable, store, oauth2token, googledrive, setcookie, removecookie, multipart, the converters xmltojson, jsontoxml, xmltojsonsimple, jsontoxmlsimple, csvtoxml, xmltocsv, docconverter, editoxml, xmltoedi, xmltoedifact, formtoxml, flv, exceltoxml, xmltoexcel, and the routers wiretap, recipient, content, if, loop, dowhile, filter, split, enrich, aggregate, splitandaggregate), their schemas and their catalog examples (`examples/`); the simple language, XPath 2.0 and the jsonpath subset |
| `keystore`         | Reads PKCS#12 keystores: server identity and trust store                 |
| `internal/gateway` | What the management API of gateway mode needs without knowing flows: HMAC-signed tokens (HS256, HS512), the users file of the database login, the answer envelope, flow report, flow info and statistics of the Assimbly gateway, and the OpenAPI description of the API with its Swagger UI page; see [docs/gateway.md](docs/gateway.md) |
| `internal/stomp`   | STOMP 1.2 frame codec and listener that serves the channels marked served to outside clients; see [Served channels (STOMP)](#served-channels-stomp) |
| `flows/definition` | Internal flow model (`Flow`, `Node`, `ErrorHandler`), independent of any DSL |
| `flows/impl`       | Parses DIL JSON, validates links, builds the flow model                  |
| `internal/dilsyntax` | DIL text (`.dil`): lexer, parser, lowering to DIL JSON and the printer back to text; see [docs/dil-language.md](docs/dil-language.md) |
| `internal/dilformat` | Multi-format DIL codec and detector across `.dil`, `.json`, `.yaml`/`.yml`, and `.xml`, lowering all representations to canonical DIL JSON |
| `internal/flowcheck` | Static checks of a flow: infers the message type on every link from the effects of the steps and reports diagnostics; see [Static flow checking](#static-flow-checking) |
| `internal/diagram` | Draws the inspected model of a program (`api.ProgramInfo`) as a Mermaid flowchart, at the step or the flow level; see [Diagrams](#diagrams) |
| `internal/transpile/camel` | Transpiles validated DIF flow graphs into portable Apache Camel 4 YAML DSL and Camel XML DSL without decrypting secrets or constructing processors; see [Exporting to Apache Camel](#exporting-to-apache-camel) |
| `internal/policy`  | Grants of capabilities: parses them, matches a capability against them and checks a program's capability manifest; see [Capabilities and permissions](#capabilities-and-permissions) |
| `internal/history` | The message history: an append-only, segmented log of the state transitions of messages (changes per message key, snapshots, retention by size and age) and its lock-free reader with cursors; knows messages, not the engine; see [Message history](#message-history) and [docs/message-history.md](docs/message-history.md) |
| `engine`           | `Run` takes one message through a flow, with redelivery and the error route; `RunFrom` lets it enter at or after a step (`replay.go`); `Runner` holds the lifecycle, takes replays (`Replay`), reports every step as a transition to an optional `Recorder`, hands what leaves a step to an optional `Tap` (`tap.go`: what subscriptions listen to) and continues a redelivery from an optional `Checkpointer` (`resume.go`); `Engine` is the registry of flows by id |
| `api`              | Public entry point: `api.Load(path, onResult)` returns a `Flow` with lifecycle methods and `Send`; `api.NewEngine()` manages several flows; `api.RegisterStep` adds steps; a `Runtime` owns channels, stores and the message history, replays messages from it (`Runtime.Replay`) and connects the [subscriptions](#subscriptions) of its flows (`subscriptions.go`) |
| `internal/service` | The foreground service of `dif run`: loads and supervises a group of flows, reloads it with `--watch`, and serves the monitoring listener, with `POST /replay` when a replay token is set, and in gateway mode the management API |
| `test/gateway`     | The contract test of gateway mode: a client that mirrors the Fluxygen app's `GatewayClient` replays what the app sends against a real service |
| `cli`, `cmd/dif`   | `dif` opens the interactive shell with `load`, `run`, `send`, `log`, `list`/`ps`, `stats`, `catalog` and lifecycle commands on stdin; one log file per flow |

The engine depends only on the flow model and the processor interfaces. New
steps plug in through the registry without touching the engine.

## How DIL maps to the model

- Steps are connected by link ids: a step's `bound: "out"` link id matches the
  `bound: "in"` link id of the next step.
- Because DIL JSON is converted from XML, a single child (`flow`, `link`, …)
  may be an object instead of an array; both are accepted.
- A step's `uri` scheme selects its processor and its `options` are validated
  against the processor's schema.
- A step URI `<step>:message:<name>` (such as `setheaders`) refers to the core
  message `<name>`; the parser passes its headers to the step as the option `headers`.
- A step URI `<step>:ref:<name>` (such as `jsonvalidator`) refers to the core
  resource `<name>` (`dil.core.resources`); the parser passes its content to
  the step as the option `resource`, and the URI becomes `<step>`.
- A `queue` source without a queue name gets its flow's id as `path`.
- A flow's `options.headers` (`open`, the default, or `scoped`; the
  integration's `headers` field when the flow has none) becomes
  `Flow.ScopedHeaders`; see [Headers at the endpoint
  boundary](#headers-at-the-endpoint-boundary). A step option
  `forwardHeaders` written as a list of names is given to the step as
  comma-separated text, since step options are scalar.
- A `router` step has one or more outbound links. The attributes of an
  outbound link, `rule` (its role, such as `wiretap` or `split`), `language`
  and `expression` (its condition), are kept in the flow model (`Node.Links`)
  and given to the router; `pattern` is ignored.
- An `error` step (`failedexchange`) becomes an error handler of the flow, at
  most one that takes every error but any number that take particular ones (see
  [Error handlers by error](#error-handlers-by-error)): its options
  `maximumRedeliveries` and `redeliveryDelay` (or `redeliveryAttempts` and
  `redeliveryInterval`, used when the first are absent) set the redelivery,
  and its outbound link, if any, starts the error route. It has no inbound link.
- DIL exports some steps with the URI `unknown`; the parser names them by an
  option only that step has: `deadLetterQueue` makes it `deadletter`,
  `targetFlowId` a `flowlink` step, and `transport` on a source a `flowlink`
  source, which also gets the option `flowId` (the flow's id). A `rules` list
  whose rules have `subcollection` makes the step `flv`, one whose rules have
  `worksheet` `exceltoxml`; both get the list as JSON text, since step options
  are scalar. An `unknown` action with no options at all is `formtoxml`. Other
  `unknown` steps stay unknown and are rejected.

## Static flow checking

`validate` (in the shell, and `dif validate`) also checks every flow statically,
before anything runs (`internal/flowcheck`). It walks the flow's graph from the
source and works out, for every link, what is known about the message there: the
family of its body (JSON, XML, CSV, text or binary), its named format
(`dil.core.formats`), the media type of its `Content-Type` header, and which
headers are set or may be set (names are not told apart by case, as in the
simple language). It then checks that against what each step needs.

Typing is gradual and never wrong. A step whose effect is not known makes the
message unknown from there on, and unknown produces nothing. An **error** means
that every message that reaches the step fails there; anything less certain is a
**warning**. A flow with errors fails validation (exit code 1); warnings fail it
only with `--strict`. Loading and running a flow are never blocked by them
(the errors of a [subscription](#subscriptions) are: they are not findings
about the message, but a source that would never get one).

| Code | Severity | Reported when |
|---|---|---|
| `body-mismatch` | error | A step needs a JSON body and gets one known to be XML or binary, or needs XML and gets JSON or binary: `xmltojson` then `xslt`, `jsontoxml` then `jsonvalidator`, a mapper or `service:` call whose input format is JSON after a step that makes XML. The converters, `validate`, `jsonvalidator`, `xslt`, `schematron`, `mapper` and `service` calls are checked |
| `body-mismatch` | warning | The same, where the step may still work (a CSV body where JSON is needed), or where it does not fail but cannot do anything useful (`xmlvalidator` reports a body that is no XML as invalid) |
| `content-type-mismatch` | error | A mapper or `service:` call checks `Content-Type`, and a step before it set it to another media type (`xmltocsv` sets `text/csv`, the map needs `text/plain`) |
| `format-mismatch` | warning | A mapper or `service:` call expects a named format and the body has another of the same family; they may be compatible |
| `link-format-mismatch` | error | The body leaving a step contradicts the `format` declared on its outbound link (`-[format]->`), either a different body family or a different named format |
| `header-not-set` | warning | A simple expression (in a step's options or a router's link condition) reads `${header.x}` (`headers.x`, `header:x`, `header[x]` alike), the flow's source makes its messages itself or is bound to a service contract, and no step on the way there sets `x`. A header a few edits away that is set is suggested: `did you mean "orderId"?` |
| `no-otherwise` | warning | Every outbound link of a `content` router has a condition, so a message none of them holds for stops there |
| `unreachable` | warning | Steps follow a `wastebin`, which stops every message |
| `handler-matches-nothing` | warning | The `errorStep` of an error handler matches no step id of its flow, or its `errorUri` the scheme of no step |
| `handler-shadowed` | warning | An error handler has the same match options as one before it, which is always chosen first |
| `reply-mismatch` | error or warning | A flow bound to an `InOut` service contract with an `output` format is one chain of steps to its end (no router, no `return` or `setoneway`), and its body there is known to be of another family or `Content-Type` than the output format |
| `concurrency-hazard` | warning | An `aggregate` without `correlationKey` in a flow with `concurrency` above 1 and no `partitionBy` |
| `exchange-step` | info | A `setoneway` or `setrequestreply` step (or an alias) sets the exchange in the middle of the flow. The hint depends on the source: a source that is always one-way (timer, file, ...) makes the step pointless (remove it); for a source with a choice, set `exchange: "one-way"` on it when the step comes right after it, or reply at the step with `return(detach: true)`; `setrequestreply` never changes the reply (remove it) |
| `reply-unused` | warning | A `return` in a flow whose source is one-way: one that never has a waiting sender (`timer`, `repeater`, `quartz`, `counter`, `file`, `ftp`, `ftps`, `sftp`, `smb`, `googledrive`, `imaps`, `topic`, `event`, `reply`), or one set to `exchange: "one-way"`, which has replied already. Sources a sender may wait on are never reported: those with a choice left at request-reply, `flowlink` (the target of request-reply flowlinks), `queue` and `message` (the sender's choice), `service` (its contract), unknown ones. A `request` by hand from the shell or `Flow.Request` can wait on any flow; that is a test and does not count |
| `exchange-mismatch` | warning | A request-reply `flowlink` step (the default) with a literal `targetFlowId` whose flow, in the same program, has a source set to `exchange: "one-way"`: the step gets its own message back, not the flow's outcome. Reported at the step, by the program's validation (it crosses flows). `service:` calls are not reported: caller and provider take their exchange from one contract, which `validate` already checks against a bound source |
| `header-leak` | warning | A flow whose headers are open (the default) has a source that takes headers from the wire (`https`, `rest`) and an outbound step that sends message headers (`https`, `rest` action), and the message gets there over steps known to keep its headers with no `removeheaders` step on the way: the caller's credentials go on. Add `headers: "scoped"` to the flow, or a `removeheaders` step; see [Headers at the endpoint boundary](#headers-at-the-endpoint-boundary) |

```text
$ dif validate --file nightly.dil
nightly.dil:3:8: info exchange-step: flow nightly, step setoneway-1: the exchange is set in the middle of the flow
    3 |     -> setoneway
      |        ^^^^^^^^^
   hint: a timer source is always one-way; remove this step
nightly.dil:5:8: warning reply-unused: flow nightly, step return-1: the timer source is one-way, so nothing receives this reply
    5 |     -> return(expression: "…")
      |        ^^^^^^
   hint: remove this step: nobody waits for the reply of a timer source
nightly.dil: valid (structure and option schemas); the static checks found 1 warning, 1 note
```

for

```text
flow nightly {
  timer:nightly(period: 86400000) as tick
    -> setoneway
    -> https:/report(connection: "erp") as send
    -> return(expression: "done")
}
```

What the checks know about a flow's messages:

- Sources that make the message themselves (`timer`, `repeater`, `counter`,
  `quartz`, `file`, `ftp`, `ftps`, `sftp`, `smb`, `googledrive`) set only the
  headers they document. A message sent to the flow by hand (`send`) may also
  carry the headers of the flow's configured message. Sources whose sender
  decides the message (`https`, `rest`, `queue`, `flowlink`, `topic`, `message`,
  ...) are open: nothing is known about their headers, so `header-not-set` is
  not reported there.
- A flow bound to a service contract gets messages of the contract's input
  format, with the declared input headers (required or with a default: set;
  others: may be set). The contract lets other headers pass; the checks take the
  contract as the flow's interface and treat them as absent, which is why
  reading one is a warning, never an error.
- Headers the engine provides are never reported: `Message-Id`,
  `Correlation-Id`, `Causation-Id`, the request headers (`Reply-To`, ...),
  `metadata.*` and `error.*`. An error route starts from an unknown message.
- `split` sets `split.index`, `split.size` and `split.complete` only on its
  `split` link; a loop's link has `loop.index` (and `loop.size`), and nothing
  else is known on it, since a round gets what the round before made.

```text
> validate orders.json
  error body-mismatch: flow orders, step check: validate needs a JSON body, but the body is XML here (from step to-xml)
  warning header-not-set: flow orders, step route: content reads header "ordrId", which no step before it sets; did you mean "orderId"?
  warning no-otherwise: flow orders, step route: every outbound link has a condition, so a message none of them holds for stops here; add a link without a condition
orders.json: invalid: the static checks found 1 error, 2 warnings
Error: the static checks found errors
```

With `--output json` every input has its `diagnostics` (`flow`, `step`,
`severity`, `code`, `message`, and when known `file`, `line`, `col`, `length`,
`option` and `hint`); `api.Inspect` and `api.InspectProgram` return them in
`FlowInfo.Diagnostics` and `ProgramInfo.Diagnostics`, and `describe --output
json` shows them too.

### Diagnostics that point into the source

Before the static checks, validation checks every step against the registry:
the step must exist for its type, and its options must match its schema. It
reports every such problem of every step of the documents, not only the first,
each as a diagnostic with a code:

| Code | Reported when |
|---|---|
| `syntax-error` | DIL text cannot be parsed |
| `unknown-step` | No step is registered under the URI's scheme for the step's type; a step a few edits away is suggested |
| `unknown-option` | The step's schema has no such option; an option a few edits away is suggested |
| `option-type` | An option's value has the wrong type |
| `option-enum` | An option's value is not one of its allowed values |
| `option-range` | An option's number is below its minimum |
| `missing-option` | A required option is not set |

For a `.dil` file, every diagnostic (these, the static checks' and
`not-permitted`) has the file, line and column of what it is about: the option,
else the step's name, else the flow. Validation then prints it as a compiler
does, with the line of text and a caret under it, and a hint when there is one:

```text
$ dif validate --file orders.dil
orders.dil:2:8: error unknown-option: flow orders, step in: rest: unknown option methd
    2 |   rest(methd: "…", path: "…") as in
      |        ^^^^^
   hint: did you mean method?
orders.dil:3:8: error unknown-step: flow orders, step charge: no step named htps
    3 |     -> htps:/charge(connection: "…") as charge
      |        ^^^^
   hint: did you mean https?
orders.dil: invalid: 2 errors
Error: validation found 2 errors
```

The line of text never shows a credential: the contents of every string
(quoted or raw), every word with `@` (such as `user:password@host` in a URI) and
comments are masked as `…`, and messages name steps and options, never values.
A DIL JSON flow gets the same codes and hints, without positions. A reference
of an unknown step (such as its `connection`) is not checked: the step is
reported. Any other error (a missing map, a broken link) still stops validation
at once, as before.

`dif explain <code>` (and `explain <code>` in the shell) says what a code means
and what to do; without a code it lists them:

```text
$ dif explain unknown-option
unknown-option: a step was given a parameter its schema does not have.
Run `dif catalog <step>` to list the parameters the step accepts.
```

From Go, `api.ErrorDiagnostics(err)` returns the diagnostics an error of
`api.PrepareProgram` carries (a `*api.DiagnosticsError`, whose `Error()` is still
the text of the first problem, or a syntax error), and `api.ExplainDiagnostic`
the explanation of a code.

What a step does to a message is data next to its registration
(`steps/impl/effects.go`): the `Effect` of its `stepdef.Definition`, a function
of its validated options that returns a `stepdef.Effect` (the body it needs and
makes, the headers it reads, sets or may set, its effect per outbound link,
whether it stops the message, fixes the reply (`Returns`, as `return`) or sets
the exchange in the middle of the flow (`Exchange`, as `setoneway`)). The
exchanges an endpoint supports are its definition's `Exchanges`. A step declares only what its implementation
guarantees. A custom step registered with `api.RegisterStep` without an `Effect`
is unknown to the checks; to take part, it sets one:

```go
api.RegisterStep(api.StepDefinition{
	Name: "upper", Kind: "action", Schema: schema, New: newUpper,
	Effect: func(p stepdef.Params) *stepdef.Effect {
		// Changes the body, keeps the headers and sets one.
		return &stepdef.Effect{Headers: stepdef.HeadersKeep, Sets: []string{"upper.done"}}
	},
})
```

Mappers and `service:` steps take their effect from the core map or service they
are bound to.

## Capabilities and permissions

DIF has no general scripting language: everything a program does outside its
own process happens in a step. So what a program can touch outside the process
can be listed before it runs. Every built-in step declares, from its validated
options, the outside resources it can touch: its **capabilities**. Those of all
steps of a program, per flow and step, are its **manifest**. A **policy** grants
capabilities: given one, `dif validate` reports what it does not grant, `dif run`
refuses to start such a program, and a target that is known only per message is
checked when the step is about to touch it.

| Kind | Target | Declared by |
|---|---|---|
| `net.connect` | `host:port` | `https`, `rest`, `graphql`, `soap`, `as2` (and the addresses of its keys), `smtp`, `smtps`, `imaps`, `ftp`, `ftps`, `sftp`, `smb` (sources, sinks and enrichers), `sql`, `sql2`, `googledrive`, `oauth2token` |
| `net.listen` | `address:port`; `0.0.0.0` for all interfaces | the `https`, `rest` and `as2` sources |
| `fs.read` | a path | the `file` source, `fileenrich`, the file of `xslt`, `velocity`, `xmlvalidator`, `schematron` (`path`) and `validate` (`schemaFile`), keystores (`trustStoreFile`, `serverIdentityFile`), the private key and known hosts of `sftp`, the key files of `as2` |
| `fs.write` | a path | the `file` source (it moves or deletes what it consumed), the `file` sink, `fileenrich` with `delete` |
| `env` | a variable name | the password fallbacks: `DIF_SMTP_PASSWORD`, `DIF_IMAPS_PASSWORD`, `DIF_SQL_PASSWORD`, `DIF_FTP_PASSWORD` (and `FTPS`, `SFTP`, `SMB`), `DIF_SFTP_PRIVATE_KEY_PASSPHRASE`, `DIF_TRUSTSTORE_PASSWORD`, `DIF_SERVER_IDENTITY_PASSWORD`, and the `DIF_OAUTH2_*` settings of `oauth2token` |

The other steps (converters, routers, `log`, `queue`, `topic`, `flowlink`,
`service`, tenant variables, ...) touch nothing outside the process and declare
none. A step declares what its code can do, not what it usually does: it
declares a variable when it reads it for want of the option, and a trust store
when one is set (`trustStoreFile` defaults to `security/outbound-truststore.p12`;
`""` uses the system's roots). Default ports are filled in: 443 for https, 80 for
http, 21 for ftp and ftps (990 implicit), 22 for sftp, 445 for smb, 993 for
imaps, 587 for smtp and 465 for smtps when the address has none, and 5432, 3306,
1433 and 1521 for postgres, mysql, sql server and oracle. A step that takes its
server from a typed connection (`dil.core.connections`) declares the
connection's host. Flows of imported documents are part of the manifest.

A target that is known only when a message arrives is **dynamic**: the address
of an `https` action with `${...}` in its host, the `host` and `port` of `sql`,
which are templates, the token endpoint of `oauth2token` when it comes from the
environment, and any encrypted address or path (`ENC(...)`). It is shown with
its placeholders, or as `*` when nothing of it is known, and marked `(dynamic)`.

`describe` shows the manifest, one line per capability (in JSON on each step, as
`capabilities` with `kind`, `target` and `dynamic`):

```text
> describe testdata/examples/permissions.json
...
CAPABILITIES (outside the process):
  in: fs.read inbox
  in: fs.write inbox
  post: net.connect api.example.com:443
  out: fs.write outbox
```

The manifest names hosts, ports, paths and variable names; never userinfo,
queries or other option values.

### Policy

A policy is given to `dif run` and `dif validate` in the service configuration,
as `permissions`, a list of grants per kind, and with flags:

```json
"permissions": {
  "net.connect": ["api.example.com:443", "*.internal.example:5432"],
  "net.listen": ["127.0.0.1:9002"],
  "fs.read": ["inbox"],
  "fs.write": ["outbox"],
  "env": ["DIF_SMTP_PASSWORD"]
}
```

| Flag | Grants |
|---|---|
| `--sandbox` | nothing: everything not granted is denied (an empty `permissions`) |
| `--allow-net host:port` | `net.connect` |
| `--allow-listen address:port` | `net.listen` |
| `--allow-fs-read path` | `fs.read` |
| `--allow-fs-write path` | `fs.write` |
| `--allow-env NAME` | `env` |

The `--allow-*` flags are repeatable, imply `--sandbox` and add to the grants of
the configuration. `permissions` (even `{}`) or one of the flags denies
everything not granted; without them nothing is enforced and DIF behaves as it
did before. An unknown kind or a malformed grant is an error of the options.

How a grant matches:

- `net.connect`, `net.listen`: `host:port`. `*` as the port is any port, a host
  `*.example.com` covers its subdomains (not `example.com` itself), and `*`
  alone covers everything. Host names compare without regard to case and are
  never resolved: an IP address must be granted as it is written, and a grant of
  a name says nothing about where DNS points it.
- `fs.read`, `fs.write`: a file or directory, which covers itself and everything
  under it. Both sides are made absolute (relative to the working directory) and
  cleaned, lexically, so `outbox/../secret` is not under `outbox`; symbolic links
  are not followed. On Windows case does not count. `fs.write` does not imply
  `fs.read`.
- `env`: a variable name; it also covers its `_FILE` companion, which names the
  file a secret is read from (that file is the operator's). `*` grants every
  variable, as `*` alone grants everything of any kind.

### Enforcement

When the program loads, each capability is checked: `dif validate` reports one
that is not granted as an error with the code `not-permitted`, naming the flow,
the step, the kind and the target, in text and JSON, and `dif run` refuses to
start with the same messages. A step that declares no capabilities (a custom
step without them) is refused too. A dynamic target passes this check when its
kind has at least one grant; it is checked when the step runs.

```text
$ dif validate testdata/examples/permissions.json --allow-net api.example.com:443 --allow-fs-read inbox
  error not-permitted: flow permissions, step in: fs.write inbox is not granted
  error not-permitted: flow permissions, step out: fs.write outbox is not granted
testdata/examples/permissions.json: invalid: the static checks found 2 errors
Error: the static checks found errors
$ dif validate --config testdata/reliable/permissions.json
testdata/examples/permissions.json: valid (structure and option schemas)
```

When the flows run, a guard (the policy, which the service puts in the context
the flows are started with) is asked right before a step touches a target, with
the target it resolved: the HTTP steps for each request and each redirect they
follow, `ftp`, `ftps`, `sftp`, `smb`, `smtp`, `imaps` and `sql` when they
connect, the `https`, `rest` and `as2` sources before they listen, the `file`
source and `fileenrich` on their directory, and the `file` sink for each file it
writes, whose name comes from a header and may lead out of its directory. A
refusal is an ordinary step error, `net.connect evil.example:443 is not
permitted by the policy`, of the class `*definition.CapabilityError`: it goes
down the flow's error route like any other, but at once: it is permanent and not
redelivered. An error handler can take it with `errorClass`. Without a policy
the guard is one context lookup and changes nothing.

In Go: `api.NewPolicy(grants)` makes a policy, `Runtime.SetPolicy` makes
`PreparedProgram.Load` (and `Runtime.LoadBytes`) refuse what it does not grant,
`api.WithPolicy(ctx, p)` is the context to start the flows with, and
`ProgramInfo.CheckPolicy` adds the `not-permitted` diagnostics to a program's
description. The manifest is in `NodeInfo.Capabilities`. A custom step declares
its capabilities in its definition; without `Capabilities` it is refused under a
policy, and a function that returns none declares that it touches nothing:

```go
api.RegisterStep(api.StepDefinition{
	Name: "archive", Kind: "sink", Schema: schema, New: newArchive,
	Capabilities: func(p stepdef.Params) []stepdef.Capability {
		dir, _ := p["path"].(string)
		return []stepdef.Capability{{Kind: stepdef.FSWrite, Target: dir}}
	},
})
```

### Limits

This is a model of declared capabilities, not an operating-system sandbox. It
holds as long as the steps do what they declare: the built-in steps are written
to, and a custom step is trusted to its declaration. Nothing in it stops Go code
from opening a file it did not declare; for that, run DIF in a container or
under an account with only the access it needs.

What the service's operator configures is not part of a program's manifest and
is not checked: the monitoring listener, the channel directory (durable queues
and stores, and idempotency keys), the STOMP listener with its passcode and identity, the
`--url` inputs, `DIF_ENCRYPTION_PASSWORD` (which decrypts `ENC(...)` values), the
flow logs of the shell, and the file a `_FILE` variable names. The passive data
connections of `ftp` and `ftps` go to the server's host on a port the server
chooses; the grant of the server covers them. A file a step reads when it is
built (a keystore, a stylesheet, a schema, a key) from an encrypted path is
checked against its kind only, since its path is known only then. The policy
applies to programs loaded by `dif run` and through `Runtime`; the interactive
shell does not take one.

## Tests

`go test ./...` runs everything. Unit tests sit beside the code they test
(`*_test.go`), since Go compiles a package's tests with the package and they can
reach what it does not export. Tests that use only the exported API of a package
are in `test/<package>`, and `test/dil` builds every DIL flow in `testdata/` and
checks that the fixtures hold no credentials. The fixtures are in `testdata/`.
`test/api` runs every example of the [step catalog](#step-catalog) (compile,
validate, its `test` declarations), and `cli` regenerates `docs/steps` and fails
when the checked-in pages differ. See [test/README.md](test/README.md).

## Future work

- More steps (`pdftotext`, `headerstopdf`, `edifacttoxml`, the AI and `jolt`/`jslt`/`jsonata` family, `awss3`, `restopenapi`); multiple flows per file
- Message definitions for `xmltoedifact` (EDIFACT directories such as d96a),
  to restore the positions of omitted elements, and a matching EDIFACT to XML
- Persisted cookies
- For [subscriptions](#subscriptions): retention that waits for a named subscriber, one route of a router, a `tail` command, and subscribing from another process
- For the history: a list of headers to leave out, an index, compression
- For [replay](#replay-and-resume): a branch of a router that is gathered again, the parts
  of a split as a whole, resuming beyond the first router, and taking a replayed
  dead letter out of its queue
- A CLI command to inspect durable queues and parked dead letters
- More expression languages and simple-language functions (`${exchangeId}`, …)
- More error handling: keeping the original message, and error routes shared by several flows
- Concurrent message execution within a flow (processors are already safe for it)
- A separate engine process with a network API for clients
- Persistence for other processor state beyond durable queues, idempotency keys and stores

## Typed functions and reusable actions

DIL core supports scoped typed functions in `functions.function`, callable from
Simple and difmap/1, and parameterized reusable steps in `processors.processor`:
one `action`, or `steps`, several actions in a row. Functions retain exact numbers
and imported private scopes; processor arguments bind before action construction.
See the [language reference](docs/functions-language.md) and
[runnable examples](api/testdata/functions/README.md).

A processor with `steps` is a step assembled from blocks: a specialist writes the
chain once and every flow uses it as one step, with one id and one `catch`.

```text
# library.dil
processor intake-order {
  parameters: [{name: "channel", type: "string", default: "web"}]
  steps: [
    {id: "check", uri: "jsonvalidator:ref:OrderInSchema"}
    {id: "stamp", uri: "setheader", options: {name: "X-Channel", language: "constant", value: {$param: "channel"}}}
    {id: "shape", uri: "mapper:ConfirmOrder"}
  ]
}

# orders.dil
import "library.dil" as lib

flow web-orders {
  rest(method: "post", path: "/orders") as in
    -> processor:lib:intake-order(arguments: {channel: "web"}) as intake
         catch(maximumRedeliveries: 2) { deadletter }
    -> queue:orders
}
```

DIF expands the call into the steps `intake/check`, `intake/stamp` and
`intake/shape`, which the trail, `trace`, `describe`, the error registry and the
capability manifest show; a policy checks each of them. The `catch` of `intake`
takes a failure of any of them and retries only the step that failed; the steps
before it are not run again and not undone. In a `test`, a mock of `intake` mocks
the whole block and a mock of `intake/shape` one step; `dif debug --break intake`
pauses before each. See [A step of several
steps](docs/functions-language.md#a-step-of-several-steps) and the
[runnable example](api/testdata/blocks/README.md).

## Typed connections

A typed connection in `dil.core.connections` describes a server once, with its address,
`authentication` and `tls`, and steps refer to it with the option `connection`
(`"partnerSftp"`, or `"common:partnerSftp"` from an import). The types are `https`, `sftp`,
`ftps`, `smb`, `smtp`, `imaps`, `sql` and `as2`. Their fields are checked when the document
loads. Options the step sets itself win, and the step's `path` is relative to the
connection's address. Connections with `keys`, as the Java platform exports them, are read as
before. See the [language reference](docs/connections.md) and the
[example](api/testdata/connections/README.md).

## First-class service contracts

Declare named capabilities in `dil.core.services.service` with `exchangePattern` (`InOut` or
`InOnly`; or `exchange`, `request-reply` or `one-way`, which means the same), `dil.core.formats` contracts for `input`, `output`, and structured `error` faults
(including `text/plain` alongside JSON, XML, and CSV), and typed `inputHeaders` and
`outputHeaders` (`string`, `number`, `boolean`, `array`, `object`, `any`, nullable `?`,
`required`, and `default`).

Implement and invoke internal capabilities with `service:<name>` (or `service:<namespace>:<name>`
across `dil.imports`, resolved by canonical defining document so a single provider serves all
import aliases), or bind external transport flows (`https`, `rest`, `queue`, `message`) with
`flow.options.service`. Runtime gates validate inputs, normal replies, and explicit
`return(status=error)` fault payloads (`*ContractError` and `*FaultError`), mapping input
contract breaches to HTTP `400` and structured faults to HTTP `500` on `https`/`rest` and
exposing `error.body` and `error.contentType` to internal callers' error routes. See the
[language reference](docs/service-contracts.md) and
[runnable example](api/testdata/services/README.md).

