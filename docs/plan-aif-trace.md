# Plan: messages over HTTP and a cursor on `/history`

Status: approved by the owner, 2026-12-06; slices 1 to 3 built, reviewed and
merged into local `main` (2026-12-06), not pushed. Asked for by AIF (the Agentic Integration
Factory, `../aif`, `docs/plan-aif.md` section 3.4, changes R1 and R2) for its
slice 5, Trace mode and replay. The owner approved making the changes in DIF,
with this plan first.

## Goal

Let a control plane show the provenance of a message from a running service,
over the monitoring listener it already polls:

- **R2.** Tail the message history: `/history?after=<cursor>` answers a page
  of transitions and the cursor to continue at, so that a client sees every
  transition once, in log order, without missing or repeating one.
- **R1.** Read a message as it was: the timeline of an execution with its
  state ids, and the headers and body of the message at a state and at its
  parent state (a step's input and output), behind a bearer token of its own,
  `DIF_INSPECT_TOKEN`. Without the token the routes do not exist.

Both are built on what `internal/history` already does (`Reader.Scan`,
`Reader.Timeline`, `Reader.Message`); the format on disk does not change, and
no dependency is added.

## What the code already gives

Read before deciding; every decision below rests on it.

- `history.Transition` (`internal/history/reader.go`) is what `/history`
  returns today (`internal/service/monitor.go`, `serveHistory`, built on
  `Reader.Last`). Its JSON already has `position` and `next` per transition:
  `history.Position` marshals as text, `"<segment>.<offset>"` in hexadecimal
  (`Position.MarshalText`, `internal/history/format.go`). A client can resume
  after the last transition of a page today; what is missing is a scan
  *forward* from a cursor, the position of a page that matched nothing, and
  the handling of expiry.
- `Reader.Scan(ctx, from, f, fn)` returns the position after the last record
  it examined, matching or not. When `fn` returns false the position is right
  after the record `fn` was given (`scanSegment` and the indexed path of
  `scanSegmentFiltered` both return `nextOff`). A `from` older than the oldest
  segment is `ErrExpired`; so is a segment that is dropped while it is read
  (`scanFiltered`). A `from` whose segment is newer than the newest one is
  "ahead of the log: nothing yet": `Scan` returns `from` without an error.
- On a deadline `Scan` returns `ctx.Err()` with a position: in `scanSegment`
  the offset after the last record it read; in the indexed path of
  `scanSegmentFiltered` the offset the segment was entered at, so records it
  already delivered in that segment would be delivered again from that
  position.
- `Reader.Message(id)` reads the record of the state, follows `Parent` back to
  the nearest snapshot (always in the same execution, at most
  `snapshotEvery - 1` records away, `maxChain` 4096 as a guard), and applies
  the changes forward. It takes no context: its work is bounded by that chain.
  It returns `State{Transition, Message, Incomplete}`; `State.Transition` has
  its `Changes` filled, with the values as stored. `ErrExpired` when the
  segment of the state or of its snapshot was dropped (`segmentFiles.readAt`);
  `ErrNotFound` for an id that does not parse, a record that cannot be read,
  or a chain without a snapshot.
- `Reader.Timeline(ctx, f)` scans all of the retained history for the
  transitions that match `f` (with the `.dhi` indexes), collects their
  executions, and returns every transition of those executions in log order,
  from the oldest retained position on when their first state was dropped. It
  has no bound: the whole list is built in memory.
- A value larger than `maxValueBytes` (default 1 MiB, at most 64 MiB), or of a
  type the channel encoding does not carry, is stored as omitted
  (`encodeChange`, `internal/history/diff.go`). `apply` then deletes the key
  and `Message` lists it in `State.Incomplete`, as a key name only; the reason
  and size are in the record that omitted it, which may be an earlier record
  of the chain.
- `dif history` masks credential headers in text: `isCredentialHeader`
  (`cli/debug.go`), a list that "mirrors" `credentialHeaders` in
  `steps/impl/log_action.go` (`authorization`, `proxy-authorization`,
  `cookie`, `set-cookie`, `x-api-key`, `api-key`, `x-auth-token`,
  `x-access-token`, `x-csrf-token`, `x-xsrf-token`, case-insensitive), and
  `isSensitiveFieldPath` for nested patch paths. Text output leaves metadata
  out unless `--all`, and even then shows `metadata.inbound` as a placeholder.
  `--output json` shows everything as stored, credentials included
  (`historyView.state`, which also drops `Transition.Changes`).
- The monitoring listener (`Service.Handler`, `internal/service/monitor.go`)
  already has routes behind a token: `POST /replay`, `/rollback`, `GET /views`
  and `GET /views/{name}`, all behind `DIF_REPLAY_TOKEN` (`replayToken` in
  `internal/service/replay.go`, `authorizeMonitorToken` in
  `internal/service/views.go`). Without the token they are not registered. The
  rows `/views` returns are projected from message values: the "never a body"
  in the comment of `Handler` holds for the routes without a token, not for
  the monitor as a whole. The server has `ReadHeaderTimeout` 5 s,
  `WriteTimeout` 10 s, `MaxHeaderBytes` 16 KiB (`Service.Run`,
  `internal/service/service.go`).

## Decisions

| Question | Decision |
|---|---|
| Listener | The monitoring listener, beside `/replay`; no new listener |
| Token | `DIF_INSPECT_TOKEN` or `DIF_INSPECT_TOKEN_FILE`; no token, no routes; set but empty, or shorter than 32 bytes, stops the service at startup |
| Routes | `GET /inspect/timeline`, `GET /inspect/states/{id}`; `/history` gains a cursor mode |
| Shape of a message | Headers and body, never metadata; credential headers masked by name; values cut to a cap, with what was cut listed |
| Input and output | The answer names states, not roles: `message` (the state) and, on request, `parent` (its parent state). A step's input is `parent`, its output `message`, with the exceptions listed below |
| One call for everything | Not offered. One call returns a timeline; one call returns both sides of a step |
| `/history` without `after` | Unchanged: the JSON array of the last transitions |

### The listener: the monitor, with reasons

AIF's plan notes that R1 reverses the monitor's stance ("never a body") and
offers a listener of its own. The monitor it is, because:

1. **The stance is already per route, not per port.** The monitor serves
   values derived from messages today: `/views` rows, behind the replay token.
   What stays true, and is tested, is that no route *without a token* returns
   a value: `/history` (both modes), `/analytics`, `/errors`, `/status`,
   `/metrics`. The inspect routes join the token-gated set.
2. **A second listener isolates nothing here.** What protects a payload is the
   token and the network the port is on. A second port on the same pod reaches
   the same network principals unless a deployment writes a separate network
   rule for it, and costs a flag, an environment variable, a configuration key,
   bind-before-flows and drain-order code (as `--mcp-address` needed,
   `internal/service/mcp_listener.go`), a container port and a NetworkPolicy
   rule in every AIF Deployment.
3. **Inspect and replay are one workflow.** An operator reads the input of a
   failed step, edits a header, and replays: the same client, the same
   address, the same private network as `POST /replay`.

When a deployment needs metrics more widely reachable than payloads (a shared
Prometheus scraping the monitor port), mounting the same handler on its own
`--inspect-address` is a small change later: the inspect routes are one
`http.Handler` (`Service.inspectHandler`) mounted on the monitor's mux, never
spread over it. Until then the advice is the one the README gives for the
replay token: keep the monitor on loopback or a private network, or put a TLS
proxy in front of it.

### Token

- `InspectTokenEnv = "DIF_INSPECT_TOKEN"` in a new
  `internal/service/inspect.go`; read with `secret.Env`, as `replayToken`
  does, in `Service.Run` next to it. Not set: the routes are not registered
  and answer 404 like any unknown path. Set but empty after trimming, or
  shorter than 32 bytes (`mcp.MinHTTPTokenBytes`, the rule of
  `DIF_MCP_TOKEN`): startup fails with a message that names the variable and
  never the value. 32 bytes is stricter than the replay token, which has no
  minimum: this token reads credentials.
- Its own token, not the replay token: reading payloads and changing messages
  are different permissions, and AIF audits payload views as a permission of
  their own. The replay token does not open the inspect routes, nor the other
  way around. Nothing stops a deployment from setting both to one value.
- `Authorization: Bearer <token>`, compared with
  `subtle.ConstantTimeCompare`; otherwise 401 with
  `WWW-Authenticate: Bearer realm="dif inspect"`, before any history is read.
- Startup logs, as for replay: a warning when the token is set without a
  monitoring address or without a history, otherwise one INFO line "inspect
  enabled on the monitoring listener".

### Routes and query parameters

| Route | Parameters | Answers |
|---|---|---|
| `GET /history` | as today: `message`, `correlation`, `flow`, `step`, `status`, `since`, `last` | the JSON array of the last `last` transitions, unchanged |
| `GET /history?after=<cursor>` | the same filters; `after`: a cursor, `start` (the oldest retained record) or `end` (only what is written from now on); `limit`: 1 to 1000, 100 by default. `last` with `after` is 400 | a page forward from the cursor, with `next` and `more` |
| `GET /inspect/timeline` | exactly one of `exec` (a state id: the first state of an execution) or `message` (a `Message-Id`); `flow` narrows a `message`; `limit`: 1 to 10,000 transitions, 1,000 by default | every transition of the executions, in log order, without changes |
| `GET /inspect/states/{id}` | `parent=true` adds the message at the parent state; `valueBytes`: 1 KiB to 4 MiB, 256 KiB by default | the message at the state, masked and capped |

`/history` keeps no token: a page of transitions holds identities, steps,
times, statuses and error texts, as today, never what a step changed. The
cursor mode does not set `Filter.Changes`.

`/inspect/timeline?message=` is `Reader.Timeline` with `MessageID`: every
execution of the message, across the flows it went through by queues, topics
and flow links (the `Message-Id` travels), with the parts, branches, error
routes and observer chains that belong to them. `exec` is one execution.
Correlation is left out: one correlation can span thousands of messages.

### Answer shapes

A page of the cursor mode:

```json
{
  "transitions": [
    {"id": "1.3f20.0", "exec": "1.3f20.0", "messageId": "e2f56c1755bc9b1e5e78bcdbcd435d0e",
     "correlationId": "e2f56c1755bc9b1e5e78bcdbcd435d0e", "flow": "orders", "version": "1",
     "step": "in", "kind": "source", "scheme": "queue", "link": -1, "status": "received",
     "time": "2026-12-06T10:15:02.408Z", "durationNanos": 0, "snapshot": true,
     "position": "1.3f20", "next": "1.40a8"},
    {"id": "1.40a8.1", "parent": "1.3f20.0", "exec": "1.3f20.0", "messageId": "e2f56c1755bc9b1e5e78bcdbcd435d0e",
     "flow": "orders", "version": "1", "step": "charge", "kind": "action", "scheme": "simplevalidator",
     "link": -1, "status": "failed", "time": "2026-12-06T10:15:02.409Z", "durationNanos": 312000,
     "error": "validation failed: ${header.orderId} != 'order-3'", "errorClass": "*errors.errorString",
     "position": "1.40a8", "next": "1.4180"}
  ],
  "next": "1.4410",
  "more": true
}
```

`next` is the cursor for the next call; `more` is true when the page is cut by
`limit` or by the deadline, so the client asks again at once, and false when
the scan reached the end of the log, so the client waits before it asks
again. A page that matched nothing still advances `next` past the records it
examined. Cursors are opaque to a client, as state ids are.

A timeline:

```json
{
  "transitions": [ "... transitions as in /history, without changes ..." ],
  "truncated": false
}
```

`truncated` is true when `limit` cut it: the list is then the first `limit`
transitions in log order, and the end of an execution may be missing.
(Decided in slice 3: `flow` with `exec` is 400 `invalid`, and so is an
`exec` that is not a state id; a well-formed `exec`, or a `message`, the
history does not hold is an empty list, not 404; the search collects at most
`limit + 1` executions, which keeps the list an exact prefix for `exec`, and
for `message` when the `Message-Id` does not change in the middle of an
execution (the writer takes it from each step's output, so a flow that sets
it to an id other executions used breaks this), since each execution is then
found at its first retained transition; a deadline is 504 `timeout` whether
or not part was read, since a timeline has no cursor to continue at; when the
oldest retained segment has moved past where the read began, a segment may
have been dropped before it was read, and the answer is 410 `expired` rather
than a list with a hole: ask again.)

A state, with `parent=true`:

```json
{
  "state": "1.4180.3",
  "transition": {"id": "1.4180.3", "parent": "1.40a8.2", "exec": "1.3f20.0", "step": "enrich",
                 "status": "completed", "durationNanos": 95000, "...": "as in /history"},
  "message": {
    "headers": {"Authorization": "***", "Correlation-Id": "e2f56c1755bc9b1e5e78bcdbcd435d0e",
                "Message-Id": "e2f56c1755bc9b1e5e78bcdbcd435d0e", "orderId": "order-3",
                "status": "validated"},
    "body": "order 3 for customer order-3",
    "bodyType": "string",
    "masked": ["Authorization"],
    "incomplete": [],
    "truncated": []
  },
  "parent": {
    "state": "1.40a8.2",
    "transition": {"id": "1.40a8.2", "step": "validate", "status": "completed", "...": "..."},
    "message": {"headers": {"...": "..."}, "body": "order 3", "bodyType": "string",
                "masked": ["Authorization"], "incomplete": [], "truncated": []}
  }
}
```

- `transition` never has `changes`: `State.Transition.Changes` holds the
  values as stored, unmasked, and is cleared before the answer is written, as
  `historyView.state` does for `dif history --state --output json`.
- `headers` are the user headers (`userHeadersOf` in `cli/workbench.go`: not
  `body`, not `metadata.*`), with their decoded types: a string as a string, a
  number as a number, a map or list as JSON.
- `bodyType`: `string`; `bytes` for bytes that are valid UTF-8, sent as text;
  `base64` for other bytes, sent as base64; `json` for a map, list, number or
  boolean, sent as JSON; `none` when the message has no body. A header that
  holds bytes follows the same rule and is listed in `base64` when sent as
  base64. (Decided in slice 2: so do bytes inside a map- or list-valued
  header, listed in `base64` by their dotted path, such as `parts.list.0`.)
- `masked` lists the headers whose value is `***`, so that a client never
  sends `***` back as a correction in a replay's `set`.
- `incomplete` is `State.Incomplete`: keys the history did not store. They are
  absent from `headers` and `body`. (Decided in slice 2: a metadata key is
  never named; when any is incomplete the list holds `"metadata"` once, so
  that a client still sees that the message is not whole.)
- `truncated` lists what was cut: `{"key": "body", "size": 5242880, "kept": 262144}`;
  `kept: 0` for a value left out because the answer budget was spent.
- `parent` is `null` when the transition has no parent (a message that came
  over a wire). When the parent cannot be read, `parent` is
  `{"state": "<id>", "error": "expired"}` or `"not-found"`, and the answer is
  still 200: the state itself was read. (Decided in slice 2: `"read"` for a
  read error of the history files, also in a 200.)

### Input and output of a step, from the code

The rule "input is the parent, output is the state" holds for `completed`,
`caught` and the steps of a detached chain. Where the code differs:

| Status | `message` (the state) | `parent` |
|---|---|---|
| `received` | the message as the flow received it | the state in which it entered the sending step of another flow (queue, topic, flowlink, service); none over a wire |
| `routed` | the copy the router sent along `link` | the router's `completed` state, not the router's input |
| `failed` | the message as it was when the step failed: there is no output | the state before the step: the input |
| `gathered` | the combined message | the router's `completed` state; the branch outcomes are in `joins`, each a state a client can read |
| `replayed`, `resumed` | the snapshot the replay started from, with its corrections | a state of another execution |
| `exchange.*` | the message of its parent (`Message` says so) | the last state of the execution |

The duration of a step is `durationNanos` of its `completed` or `failed`
transition; `routed` and `gathered` have none of their own.

### Size caps

- **How large a message can be.** Each value is at most `maxValueBytes` as
  stored (default 1 MiB, at most 64 MiB by `channels.history.maxValueBytes`),
  else omitted. The number of keys is not bounded by the history; a record's
  data may be up to 2 GiB by the frame format (`parseHeader`), its meta 1 MiB
  (`maxMetaBytes`). `Message` holds the snapshot and up to `snapshotEvery - 1`
  records in memory while it applies them: roughly the message as the flow
  had it, twice with `parent=true`.
- **Per value:** text and bytes are cut to `valueBytes` (256 KiB by default,
  4 MiB at most), text on a UTF-8 boundary. Any other value whose JSON is
  larger is left out. Both are listed in `truncated`.
- **Per answer:** 8 MiB of values for the state and its parent together.
  Values are taken body first, then headers by name; once the budget is spent
  the rest is left out and listed with `kept: 0`.
- **Per timeline:** `limit` transitions, at most 10,000 (a transition is about
  400 bytes of JSON: 4 MiB at most).
- **Concurrency:** at most 4 inspect requests at a time; above that 503 with
  `Retry-After: 1`. The answer caps bound what is written, not what the reader
  holds while it reads, so the cap on concurrent reads is what bounds memory.
- **Time:** timeline and cursor scans get `historyDeadline` (5 s), as
  `/history` has. `Message` has no context; its work is bounded by its chain.
  Answers fit the monitor's 10 s write timeout.

### Masking

- The credential list moves to one place: a new `internal/redact` with
  `IsCredentialHeader(name string) bool`, used by `cli/debug.go`,
  `steps/impl/log_action.go` and the inspect view. Today the list exists
  twice; a third copy would drift.
- A header whose name is on the list is `***`. A header whose value is a map
  has the values of keys on the list masked at any depth, by the rule of
  `isSensitiveFieldPath`. Masked keys are listed in `masked`.
- Metadata never leaves: not `metadata.inbound` (it keeps the inbound
  `Authorization` even after a flow removed the header), not `metadata.vars`,
  not `metadata.originalbody`. This is stricter than `dif history --all`.
- The body is not masked. It is the payload; a credential inside it leaves
  with it. That is the point of the route, and the reason it has a token.

### Errors and status codes

The inspect routes and the cursor mode of `/history` answer errors as JSON,
`{"error": "<code>", "detail": "<text>"}`; `/history` without `after` keeps its
text errors.

| Status | Code | When |
|---|---|---|
| 400 | `invalid` | a parameter that is malformed or out of range; `exec` and `message` both or neither; `last` with `after` |
| 400 | `unknown-cursor` | a cursor that is not a position of this history (see the cursor below); start again at `start` or `end` |
| 401 | | no or a wrong bearer token (inspect routes) |
| 404 | (none) | the inspect routes without a token: they do not exist |
| 404 | `no-history` | the service keeps no message history (`channels.history`), as `/history` answers today |
| 404 | `not-found` | a state that is not in the history, or cannot be read (`ErrNotFound`) |
| 405 | | another method than GET (the mux's method patterns, with `Allow`) |
| 410 | `expired` | the state, or the snapshot it is built from, was dropped; a cursor older than the retained history. The cursor answer carries `"oldest": "<cursor>"` |
| 503 | `busy` | more than 4 inspect requests at once; `Retry-After: 1` |
| 504 | `timeout` | the deadline passed before the scan made any progress |
| 500 | `read` | a read error of the history files |

### The cursor across expiry and stale cursors

- **Expiry.** A cursor in a segment that was dropped is `ErrExpired` from
  `Scan`: 410 with `oldest` from `Reader.Oldest()`. The client continues at
  `oldest` and knows that the transitions between were dropped unseen; it
  shows a gap, not an error.
- **Stale cursors.** `Scan` treats a cursor beyond the newest segment as
  "nothing yet", and a cursor that is not on a record boundary as a torn frame
  (the end of the segment, or of the log). A cursor from another history (a
  pod whose `emptyDir` was replaced) would then hide transitions without an
  error. A new `Reader.CheckPosition(p Position) error` (after `sync`, as
  every reader method) accepts the zero position, the start of a retained
  segment, the end of a segment file, and an offset at which a frame header
  checks out (one 20-byte read, `parseHeader`); it returns `ErrExpired` for an
  older segment and `ErrNotFound` otherwise. The cursor mode calls it first;
  `ErrNotFound` is 400 `unknown-cursor`. `Scan` itself is not changed: views
  and subscriptions keep their behaviour. A cursor of another history that
  happens to land on a frame header of a segment with the same number is not
  detected; AIF keys its cursors per pod and starts over when the pod changes.
- **Deadline.** On a deadline with progress the page is answered with
  `more: true`. `next` is the later of the position `Scan` returned and the
  `next` of the last transition delivered, so that the indexed path, which
  returns the position it entered a segment at, does not deliver a transition
  twice.
- **`after=end`** uses `Reader.End()`, which reads the newest segment (at
  most 64 MiB) once; a client keeps the cursor after that.

## Answers to the questions AIF asked

- **A step's input and output with as few calls as possible.** Two calls: the
  timeline of the execution (`/inspect/timeline?exec=`, or `?message=` for all
  executions of a message), then, per step a user opens,
  `/inspect/states/{id}?parent=true`, which returns both sides in one answer.
  The `exec` and state ids come from `/history`.
- **One call with every state's message, bounded?** It can be done: within an
  execution the message at a state is the message at its parent plus the
  changes of its record, the invariant `Message` itself relies on, so one
  forward pass over `Timeline` with `Changes` rebuilds every state. It is not
  offered: the answer is the number of states times the message, a budget
  would cut most of it for any body worth looking at, and AIF fetches a
  payload only when someone opens a node (its plan, section 4.3).
- **Omitted values.** The key is absent and listed in `incomplete`. A state
  with an omitted value cannot be replayed (`api/replay.go` refuses it); a
  client can tell from `incomplete` before it offers an edit and replay.
- **Expired segments.** A state whose segment, or whose snapshot's segment,
  was dropped is 410. A timeline whose first states were dropped starts at
  the oldest retained record (`Timeline` does this); its transitions up to the
  next snapshot are 410 when read. A parent that expired is reported inside a
  200 answer.
- **States of a detached chain.** Ordinary states: in the timeline under the
  same `exec`, with `detached: true`. The first is a snapshot whose parent is
  the `completed` or `failed` state of the step it advises, so its input is
  that step's state. A client draws them as a side branch.
- **The cursor across expiry.** 410 with `oldest`; see above.
- **A runtime without a history.** `/history` (both modes) and the inspect
  routes, when they exist, answer 404 `no-history`. Without the token the
  inspect routes are 404 because they do not exist; `/status` has no `history`
  object in both cases.

## What never leaves

- Metadata: `metadata.inbound`, `metadata.vars`, `metadata.originalbody`,
  `metadata.trail` and the rest. The state id is given as `state`.
- The values of credential headers, also inside map-valued headers.
- `Transition.Changes` in any answer of these routes.
- A step's URI (the history keeps only its scheme), DIL, option values.
- Any value beyond the caps.
- The token, in logs and errors.
- Values in the log. Each inspect request is logged at INFO: route, the state
  id, `exec` or message id asked for, remote address, status, bytes written,
  `duration_ms`. A refused token is logged at WARN with the remote address.
  This is the audit trail on the runtime's side; AIF keeps its own.

## Security notes

- The listener speaks plain HTTP: the token crosses the network as it is.
  Keep the monitor on loopback or a private network (AIF: a NetworkPolicy that
  admits the Factory), or put a TLS proxy in front of it.
- The token is equivalent to read access to `channels.directory`: whoever has
  it reads every recorded message, bodies included. Treat it as the data.
- Masking is by header name only. A credential in a body, or in a header whose
  name is not on the list (`X-Vendor-Secret`), leaves. So does one in a header
  that holds JSON as text rather than a decoded map (`{"x-api-key": "..."}` as
  a string): masking goes into decoded maps and lists only, although
  `dif history` masks such keys in the patches it prints. Record policy (R4,
  keys left out at rest) is the real fix and is not in this plan.
- 401 is answered before anything is read, and the comparison is constant
  time. That 404 and 401 tell whether inspect is enabled is accepted, as for
  `/replay`.
- No CORS headers: a browser cannot call the routes directly; AIF proxies
  them.
- The unauthenticated routes stay value-free; slice 1 and 2 tests assert it
  for `/history` in both modes.

## Slices

Each slice is one branch, built by one agent in a worktree cut from local
`main`, then reviewed, merged with `--no-ff` and retested on `main` before the
next starts. Each ends with `gofmt -l .`, `go vet ./...` and
`go test -count=1 ./...` clean, and the race detector in WSL. Slice 1 touches
no file of slices 2 and 3 except the README and can be built beside slice 2;
it merges first.

### 1. `trace/1-cursor`: R2

- `internal/history/reader.go`: `CheckPosition`. Tests beside it: the zero
  position, a segment start, a record boundary, the end of a segment, an
  offset inside a frame, past the file size, a newer segment, a dropped
  segment.
- `internal/service/history_cursor.go` (new): the cursor mode, dispatched
  from `serveHistory` when the query has `after`. `start`, `end` or
  `history.ParsePosition`; `limit`; the filters as `serveHistory` reads them,
  moved into one helper both modes use; the page function takes a
  `*history.Reader`, so it is tested without a service.
- Tests: paging from `start` in pages of 2 yields the whole log once, in order;
  an empty page advances `next`; `end` sees only what follows; a filter with a
  cursor; expiry with a writer of tiny segments (`history.Options.SegmentBytes`)
  gives 410 and a usable `oldest`; an unknown cursor is 400; `last` with
  `after` is 400; no history is 404; no page holds `changes` or a value; the
  legacy array is unchanged.
- Docs: README "Message history" (the monitoring paragraph), a short "Over
  HTTP" note in the reader section of `docs/message-history.md`.

### 2. `trace/2-inspect-state`: the token and `/inspect/states/{id}`

- `internal/redact` (new): the credential list, moved from `cli/debug.go` and
  `steps/impl/log_action.go` in a commit of its own (pure move, no behaviour
  change).
- `internal/service/inspect.go` (new): `InspectTokenEnv`, `inspectToken`,
  the auth check, the concurrency cap, the log line, `inspectHandler(token)`
  mounted in `Handler` under `/inspect/` when the token is set. `Handler`'s
  comment says what the token-gated routes return.
- `internal/service/inspect_view.go` (new): `State` to the answer: headers,
  body and its type, masking, caps, budget, `incomplete`, `truncated`, and
  `Changes` cleared. A pure function, table-tested.
- `internal/service/service.go`: the token read in `Run` beside the replay
  token, the field on `Service`, the startup warnings.
- `internal/service/options.go` (usage text), `deploy/README.md` and
  `AGENTS.md` (the environment variables), README: a subsection "Reading
  messages over HTTP" after "The endpoint and its token".
- Tests: without the token 404; wrong and missing token 401 with
  `WWW-Authenticate`; empty and short tokens stop startup; the failing order of
  `testdata/reliable/history-service.json` read at `enrich` with
  `parent=true`; a flow (inline in the test, dummy value) that sets
  `Authorization` and a map header with a token key shows `***` and lists
  them; no `metadata.` key and no `changes` in any answer; bytes as text and
  as base64; a body over `valueBytes`; a budget spent by many headers; an
  omitted value in `incomplete` (small `maxValueBytes`); an expired state and
  an expired parent; a parentless state; an `exchange.*` state; a detached
  chain state; 503 above the cap; the log line holds no value and no token;
  no history is 404 `no-history`.

### 3. `trace/3-inspect-timeline`: a bounded timeline, and the contract test

- `internal/history/reader.go`: `TimelineLimit(ctx, f, limit) ([]Transition,
  bool, error)`; `Timeline` becomes `TimelineLimit` with no limit. It also
  bounds the executions it collects (by `limit`), and for a filter of only
  `Exec` it skips the search and starts at `Get(exec).Position` (or
  `Oldest()` when that is expired). Tests: the same lists as `Timeline` with
  and without `.dhi` indexes (the pattern of `index_test.go`), truncation is a
  prefix in log order, an execution whose first segment was dropped.
- `internal/service/inspect.go`: `GET /inspect/timeline`.
- `internal/service/service.go`: `MonitorAddr()`, as `MCPAddr()` and
  `GatewayAddr()` exist, so a test can bind port 0.
- `test/trace/contract_test.go` (new) plays AIF against a service over real
  HTTP with a history and both tokens: a message fails; a tail of
  `/history?after=` sees its transitions to `exchange.failed`; the timeline by
  `exec`; the failed step with `parent=true`; a replay of that state with a
  corrected header (dry run, then for real); the tail shows the `replayed`
  execution; the timeline by `message` shows both executions. `test/README.md`
  lists it.
- Docs: the README subsection gets the timeline; this plan's status.

## Not in this plan

- R3 (`until` on a replay) and R4 (record policy, keys left out at rest).
- One call that returns every state's message (see the answers above).
- Metadata over HTTP; masking inside bodies; configurable masking rules.
- Reason and size of an omitted value that an earlier record of the chain
  omitted (`State.Incomplete` holds names only).
- Blame and lineage over HTTP; MCP tools for payloads (AIF's agent sees no
  payload unless a user shares one).
- A listener of its own (`--inspect-address`): later if needed, see the
  listener decision.
- A long poll (`wait=`) on the cursor mode, which `Runtime.HistoryChanged`
  could serve; AIF polls every 2 seconds.
- TLS in the process, scopes per token, CORS.

## Risks

- **Memory per request.** The caps bound the answer; `Message` still holds
  whole records while it applies them. With a large `maxValueBytes` and many
  headers four concurrent reads can hold a lot. The concurrency cap is the
  bound; the reviewer of slice 2 checks it under the race detector with
  concurrent reads.
- **Credentials outside the list.** Header names not on the list, and bodies,
  leave as recorded. Documented, with R4 as the remedy.
- **Log order is not time order.** A transition's `time` is when its step
  started; a slow step's `completed` is later in the log than transitions
  that started after it. Within a pod a client follows log order; across pods
  AIF merges by time.
- **Cursors per history.** A replaced history directory restarts segment
  numbers at 1. `CheckPosition` catches most foreign cursors, not all; AIF
  resets cursors when the pod changes.
- **Searches on a large history.** `?message=` and `after=end` read across or
  into the retained history (indexed where `.dhi` files exist); both are under
  the 5 s deadline and answer 504 when they cannot finish.
- **Changing a stated stance.** The comment of `Handler` says the monitor
  exposes "never DIL, option values or message bodies", the README says of
  `/history` and `/analytics` that neither "ever returns message bodies or
  header values", and `deploy/README.md` calls the port read-only and lists
  what the replay token adds. Slice 2 rewrites each to "no route without a
  token returns a value" and adds the inspect token beside the replay token;
  the reviewer greps for the old wording.
