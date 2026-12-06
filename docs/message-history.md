# Message history

With history on, every step of every message is a durable **state
transition**. A message is then not only what is in a flow now, but everything
it was: `M = M0 + Δ1 + Δ2 ...`, where `M0` is the message as a flow received it
and every `Δ` is what one step changed. This page describes what is recorded,
how it is stored, and what the reader of the history guarantees. Turning it on
and `dif history` are in the [README](../README.md#message-history).

The code is `internal/history` (the log, structural diffs, `.dhi` secondary
indexes, blame and lineage), `internal/analytics` (operational analytics),
`engine/history.go` (what the engine reports) and `api/history.go` (the pieces
put together). Replay and resume, which continue a message from a recorded
state, are `engine/replay.go`, `engine/resume.go`, `api/replay.go` and
`api/resume.go`; see [Replay and resume](../README.md#replay-and-resume) in the
README.

## What is recorded

A **transition** is one thing that happened to a message at a step. Every
transition makes a new **state** of the message, with an id, and knows the
state the message was in before: its **parent**. The id of its current state
travels on the message as `metadata.state`, through copies, parts and durable
channels, so the next transition, in this flow or the next, continues from it.

An **execution** is one run of a message through a flow: from the transition
that receives it (or releases, replays or resumes it) to the one that ends its
exchange. Router branches, split
parts, error routes and detached observer chains belong to the execution they
start in.

| Status | When | Step | Parent |
|---|---|---|---|
| `received` | a message entered a flow at its source: the first state of an execution, always a snapshot | the source | the state the message arrived with, such as the one in which it entered the queue step of another flow; none for a message from outside |
| `released` | a step passed a message on by itself, such as an `aggregate` that completes on a timeout: the first state of an execution, a snapshot | the step that released it | the state the message carried |
| `completed` | a step ran. For a router: it chose its routes; for a looping router: it is done | the step | the state before the step |
| `routed` | a router sent a message along one of its links (`link` is its index); one per route, also for a part of a `split` and for every round of a loop | the router | the state the router made (`completed`); for a loop the state before the router in its first round, then the outcome of the round before |
| `gathered` | a router combined the outcomes of its routes (`enrich`, `splitandaggregate`); `joins` are the states the branches ended in | the router | the state the router made |
| `failed` | a step failed, after `attempts` tries (redeliveries are not separate transitions) | the step | the state before the step |
| `caught` | an error handler took a failure: the message as it enters the error route, with the `error.*` headers | the handler (`kind` is `error`) | the failed state |
| `replayed` | a replay made a message enter the flow: the first state of an execution, a snapshot of the message as it enters, with what the replay changed in it. `link` is absent when it enters at the step, and `0` when it continues after the step. `note` says which execution is replayed and the names of what was changed | the step it enters at, or continues after | the state the message was put together from: a state of the execution that is replayed, or of an earlier one |
| `resumed` | a flow with `resume: true` continues a message that its source delivered again, after the last step that completed in the delivery before: the first state of an execution, a snapshot. `link` is `0`; `note` is the number of the delivery | the step it continues after | the state that step made, in the execution of the delivery before |
| `compensating` | compensating rollback started for a completed step: a snapshot of the step's historical output state plus `rollback.*` headers (`rollback.step`, `rollback.failedStep`, `rollback.error`, `rollback.targetState`, `rollback.mode`). `joins` points to the compensated step's state id | the step being compensated | the failed state, or the previous rollback transition |
| `compensated` | compensation (a `compensate` route or a local `store` undo) succeeded; `joins` points to the compensated step's state id. Committed immediately so crash recovery skips it | the compensated step | the state the compensation ended in |
| `compensation.failed` | compensation failed after retries; `joins` points to the compensated step's state id. Committed immediately; rollback continues best-effort on remaining steps | the compensated step | the state before compensation failed |
| `exchange.completed`, `exchange.handled`, `exchange.failed`, `exchange.rolled_back`, `exchange.rollback_failed` | the execution ended: completed, failed but handled by an error route, failed, rolled back (all compensations succeeded), or rollback failed (one or more compensations failed). It changes nothing | the failed step, if any | the state the message ended in |

An execution without an `exchange.*` transition is in flight, or was
interrupted: by a crash, or by a stop that did not wait for it.

A `replayed` or `resumed` transition is what makes the history of a message a
tree: its parent is a state of another execution, in which the message went
on (or failed) another way. The execution it starts is a branch from that
state. Nothing that was recorded is changed by it, and both executions are
found under the one `Message-Id`. Neither transition is an *output* of its
step (see `Output()` below): the message is put back where it was, and what
left the step then is an output of the execution it was in. The steps that
run after it are outputs as any other, so a step that failed and completes in
a replay has one `completed` transition, in the replay.

More about parents:

- A copy a router makes (`wiretap`, `recipient`, `content`, `filter`) is a
  `routed` transition under the router's `completed` state. A part of a `split`
  is a new message (its own `Message-Id`), so its `routed` transition is a
  snapshot.
- An action that returns another message than it got, as the reply of a
  `flowlink` or `service` call, continues its own message; the state the reply
  carried, the last one of the called flow, is in `joins`.
- An `after` or `onError` observer chain runs on a copy: its first transition
  is a snapshot under the step's `completed` or `failed` state, and its
  transitions are `detached`.
- A message that goes to another flow through a queue, a durable queue, a
  topic, a flowlink, a dead letter queue or a service is `received` there with,
  as its parent, the state in which it entered the step that sent it. A durable
  queue that delivers a message again starts a second execution with the same
  parent.
- A message that a `subscribe` source delivers is `received` in the
  subscriber with, as its parent, the state in which it left the step that is
  subscribed to (for a failure: the `failed` state). It is a new message (its
  own `Message-Id`, the other one as its `Causation-Id`), so it is found by
  its correlation, not by the id of the message it was made from.
- A message that came over a wire (HTTPS, STOMP) has no parent: metadata does
  not travel there.

Every transition has the identity of its message (`Message-Id`,
`Correlation-Id`, `Causation-Id`, the trace id), the flow and its version, the
step, its kind and the scheme of its URI (never the URI: it may hold a secret),
the time the step started and how long it took, and for a failure the error
text (at most 500 characters), its class and the handler that took it.

`dif trace`, `dif test`, `dif debug` and flows loaded without a runtime that
has a history are never recorded.

### Changes and snapshots

A record holds what the transition changed, per key of the message (`body`, a
header, a `metadata.*` key):

- `set`: the key got this value;
- `delete`: the key was removed;
- `append`: a text of at least 16 bytes grew at its end, and only what was
  added is stored. `metadata.trail` grows this way at every step;
- `patch`: nested fields of a JSON-object string (`f: "json"`) or
  `map[string]any` value were set or deleted, stored as dot-separated field
  paths when the patch is smaller than storing the whole replacement value.

Values keep their type, with the encoding of the channel journal. A value is
compared with what it was as it is, not as a deep copy: text and numbers by
value, bytes, maps and lists first by identity. A step that changes a map or a
list in place, instead of replacing it, is therefore not seen to change it
(the flow variables are the exception). Steps replace values.

A **snapshot** is a record with the whole message: every key, set. It is
written for the first state of an execution, when the message is another one
than before (its `Message-Id` differs), for the first transition of a detached
observer chain, and whenever a state would be `snapshotEvery` (32) changes away
from its snapshot. So the message at any state is one snapshot and at most 32
records after it, all of the same execution. Snapshots include
`metadata.vars` (the flow variables) and `metadata.originalbody`, which
channels do not carry: a state has everything to continue the message from.
`metadata.state` itself is never stored; it is the id of the record.

A value larger than `maxValueBytes` (1 MiB; of a text or bytes as they are, of
any other value as stored), or of a type the encoding does not carry, is stored
as **omitted**, with why (`size` or `type`) and its size. The message at such
a state lacks that key, and the reader lists it as incomplete.

## On disk

The history is the directory `history` in the directory of the channels
(`channels.directory`), mode `0700`, with segment files
`<16 hexadecimal digits>.dhl`, mode `0600`, numbered from 1 (on Windows the
permissions of the directory apply).

A segment is a sequence of frames:

```
"DIH1"                 4 bytes
length of the meta     uint32, big endian
length of the data     uint32, big endian
CRC-32 (IEEE) of meta followed by data
CRC-32 (IEEE) of the 16 bytes before it
meta                   JSON
data                   JSON; may be empty
```

The first frame of a segment has the meta
`{"st":"segment","n":<number>,"t":<started, Unix nanoseconds>,"v":1}` and no
data. Every other frame is a transition. Its meta is all of it but the
changes, so that a search decodes no values:

| Key | Holds |
|---|---|
| `st` | status |
| `m`, `c`, `ca`, `tr` | message, correlation, causation and trace id |
| `f`, `fv` | flow id and version |
| `s`, `k`, `u` | step id, kind and URI scheme |
| `l` | link index of a `routed` transition; `0` on a `replayed` or `resumed` transition that continues after its step; absent otherwise |
| `t`, `d` | start time in Unix nanoseconds, duration in nanoseconds |
| `x` | id of the first state of the execution; absent on that first state |
| `p`, `j` | parent state, joined states |
| `e`, `ec`, `h`, `a` | error text, error class, handler, attempts |
| `dt` | `true` for a detached transition |
| `nt` | the note of a `replayed` or `resumed` transition; absent otherwise |
| `full` | `true` for a snapshot |
| `dp` | how many records of changes the state is away from its snapshot |

Its data is the list of changes, in the order of the keys:

```json
[{"k":"body","o":"patch","f":"json","p":[{"p":"customer.segment","o":"set","v":{"t":"string","v":"premium"}}]},
 {"k":"draft","o":"delete"},
 {"k":"metadata.trail","o":"append","v":{"t":"string","v":" action:enrich"}},
 {"k":"scan","o":"set","x":"size","z":8388608}]
```

`v` is a value as the channel journal encodes it (`{"t": type, "v": text}`,
`m` for a map, `l` for a list); `p` is the list of nested field operations for
a `patch` change (`p` path, `o` `set` or `delete`, and `v` value); `x` and `z`
say why a value was omitted and how large it was.

**Companion secondary indexes (`.dhi`).** Each sealed `.dhl` segment gets a
companion `<16 hexadecimal digits>.dhi` index file (magic `"DHI1"`, version 1,
payload length, and IEEE CRC-32) written atomically when the segment rolls over
or closes; the active segment's index is maintained in memory. A `.dhi` file
holds the segment's record count, end offset, min/max timestamps, and sorted
byte-offset posting lists for `Message-Id`, `Correlation-Id`, `Trace-Id`,
execution (`Exec`), `Flow`, `Step`, `Flow/Step`, `Status`, modified field paths
(including nested `patch` paths), and `key=value` entries for any keys listed
in `channels.history.indexKeys` (up to 64 keys, supporting dotted paths such as
`body.orderId`). `.dhi` files are purely derived projections: if one is
missing, truncated, or fails its checksum, the reader falls back transparently
to scanning the `.dhl` segment. When a segment expires by `maxBytes` or
`retention`, its `.dhi` file is deleted alongside it.

**The id of a state** is the position of its record, with its distance to its
snapshot: `<segment>.<offset>.<depth>` in hexadecimal, such as `1.3f20.2`.
Reading a state is therefore one positioned read, its parent chain needs no
index, and the writer knows from an id alone when the next snapshot is due.
Outside `internal/history` an id is opaque.

**Writing.** One writer per directory: the runtime that holds `channels.lock`.
It appends to the newest segment through a buffer. The buffer is written to
the file when an exchange ends, when a step fails, when a step of a flow that
resumes completes, and at the latest after 200 ms; the file is fsynced about
once a second (`sync: "interval"`) or, with `sync: "exchange"`, at each of
those first three moments, where records that are written together share an
fsync.

When a record would make the segment larger than its size (a sixteenth of
`maxBytes`, between 1 MiB and 64 MiB) the segment is fsynced and closed and
the next one starts. Then, and at start, the oldest segments are deleted while
the history, with room for the newest segment, is larger than `maxBytes`, or
while they are older than `retention`. Whole segments only: what a segment
holds expires together.

A writer always starts a new segment and never changes an existing one: a
segment whose last frame was cut off by a crash stays as it is.

A write error stops recording, once, with a line in the log; the flows go on
and their messages are no longer recorded (`dropped` in `/status` counts
them). Recording never fails a message.

**On Windows** a file that is open cannot be deleted. A segment a reader has
open stays, with everything newer, until the next time the limits are applied;
a reader that keeps reading old segments can so keep the history above
`maxBytes` for as long as it does. A reader that opens a segment at the moment
the writer deletes it waits a moment and then finds it gone.

## The reader

`api.OpenHistory(channelsDirectory)` and `Runtime.History()` return a
`history.Reader` (`api.HistoryReader`). It takes no lock and keeps no file
open between calls, so it reads beside the service that writes, from the same
process or another, and after the service stopped. The reader of a runtime
sees every transition recorded before a call; another process sees what was
written to the file, at the latest 200 ms later.

```go
type Position struct{ Segment uint64; Offset int64 } // the zero value: the start of what is retained

func (r *Reader) Scan(ctx, from Position, f Filter, fn func(Transition) bool) (next Position, err error)
func (r *Reader) Last(ctx, f Filter, n int) ([]Transition, error)
func (r *Reader) Get(id string) (Transition, error)
func (r *Reader) Message(id string) (State, error)
func (r *Reader) Timeline(ctx, f Filter) ([]Transition, error)
func (r *Reader) TimelineLimit(ctx, f Filter, limit int) (list []Transition, truncated bool, err error)
func (r *Reader) Blame(ctx, idOrCorr, fieldPath string) ([]BlameEntry, error)
func (r *Reader) Lineage(ctx, f Filter) (LineageGraph, error)
func (r *Reader) Outputs(ctx, flow, step string, from Position, fn func(Transition, State) bool) (next Position, err error)
func (r *Reader) Outcomes(ctx, flow, step string, s Select, from Position, fn func(Transition, State, ok bool) bool) (next Position, err error)
func (r *Reader) Oldest() (Position, error)
func (r *Reader) End() (Position, error)
func (r *Reader) CheckPosition(p Position) error
```

What a caller can rely on:

- **Order.** The order of the log is the order in which transitions were
  recorded: one order over all flows. A parent is always at a lower position
  than its children, and every transition of an execution comes before its
  `exchange.*` transition.
- **Cursor.** `Scan` and `Outputs` return the position after the last whole
  record they looked at, whether it matched or not. Keep it, pass it as `from`
  the next time, and every transition is delivered at least once; `Transition.Next`
  is the same cursor per transition.
- **Expiry.** A `from` older than the oldest segment is `ErrExpired`; continue
  at `Oldest()`. So is the state of a dropped segment for `Get` and `Message`.
- **The end.** `End()` is the position after the last whole record: a scan
  from there sees only what is written afterwards. It reads the newest
  segment to find it.
- **A cursor from elsewhere.** `Scan` takes a position beyond the newest
  segment as "nothing yet" and one inside a frame as a torn end, so a cursor
  of another history would hide transitions without an error. A reader that
  takes cursors from outside checks them first with `CheckPosition`: it
  accepts the zero position, the start of a retained segment, the end of a
  segment file and an offset at which a frame header checks out; it returns
  `ErrExpired` for an older segment and `ErrNotFound` otherwise (segment 0
  never exists). In a segment that is not the newest it also accepts what a
  crash can leave after the last whole record, which `Scan` takes as the end
  of that segment: an offset with fewer than 20 bytes left (a frame cut off
  in its header), an offset beyond the size of the file (records that were
  read before the crash but never reached the disk), and an offset followed
  by zeros only (a tail the file system filled). The newest segment, which
  may still be written, stays strict. A cursor of another history that lands
  on a frame header of a segment with the same number, or in such a tail, is
  not detected.
- **Damage.** A frame that is cut off or does not match its checksums ends its
  segment when a later segment exists: the reader goes on there. In the newest
  segment it means that there is nothing more yet.
- **Left a step.** `Transition.Output()` says whether a transition is a
  message leaving its step: `received` and `released`, `completed` at a step
  that is not a router, and `routed`. `replayed` and `resumed` are not. `Outputs(flow, step, ...)` delivers
  exactly those, each with the message as it left. An output whose message
  cannot be put together again (its snapshot was already dropped, or a record
  is damaged) is passed over.
- **Failed at a step.** `Outcomes(flow, step, Select{Outputs, Failures}, ...)`
  is `Outputs` for the outputs of a step, its `failed` transitions (each with
  the message as it was when the step failed), or both, in log order. It does
  not pass over a transition whose message cannot be put together again: `fn`
  gets it with `ok` false and a `State` that holds the transition only, so
  that a reader with a position of its own knows that it missed one. It is
  what a [subscription](../README.md#subscriptions) with a position reads.
- **A message at a state.** `Message(id)` reads the record, follows `Parent`
  back to the nearest snapshot (in the same execution), makes the changes
  forward, and sets `metadata.state` to `id`: what is done with that message
  continues from that state. Keys whose value was omitted are in
  `State.Incomplete`. For an `exchange.*` state it is the message of its parent.
- **Search.** `Filter` matches on the identity of the message, the execution,
  flow, step, statuses, time range (`Since`/`Until`), and modified field path
  (`Field`). `Where` matches transitions that *set* a key (or patched nested
  field) to a value (compared as text): the step that set a header, and, for a
  header a message came in with, the first state of its execution (and every
  later snapshot). Searches use each segment's `.dhi` companion index (and the
  writer's in-memory index for the active segment) to prune segments outside
  the time range, intersect sorted posting lists, and seek directly to matching
  record offsets; unindexed `Where` keys or segments without a valid `.dhi`
  file fall back transparently to scanning the `.dhl` frames.
- **Timeline.** `Timeline(f)` returns every transition of the executions in
  which a transition matches `f`, in log order. `TimelineLimit(f, limit)`
  returns the first `limit` of them and whether there were more; it collects
  at most `limit+1` executions, and for a filter of only `Exec` it does not
  search but starts at that state (or at the oldest retained record when the
  state was dropped). A segment dropped while a timeline is read is
  `ErrExpired`, not a timeline with a hole.
- **Blame.** `Blame(ctx, idOrCorr, fieldPath)` traces every transition across a
  message's executions (or all executions sharing a `Correlation-Id`) that
  created, modified, or deleted `fieldPath` — a top-level key or a dot-separated
  path inside a map or JSON-object string (such as `body.customer.segment`). It
  reconstructs exact before/after values across both `patch` and `set` records
  without emitting spurious entries on periodic snapshots.
- **Lineage.** `Lineage(ctx, f)` builds the cross-flow execution DAG from
  `Parent` and `Joins` links across queues, topics, splits, replays, resumes,
  compensations, and subscriptions. `LineageGraph` renders as an indented tree
  (`FormatTree`), a Mermaid flowchart (`FormatMermaid`), or JSON.
- `Transition.Exec` is the id of the first state of the execution; on that
  first transition it is its own id. The first transition is `received`,
  `released`, `replayed` or `resumed`; the last two have a `Parent` in another
  execution, which is the only place where a parent is.

`Runtime.HistoryChanged()` is a channel that is closed the next time records
are written to the file: the signal for a reader in the same process to read
on. Ask for a new one after each.

**Over HTTP.** The monitoring listener's `/history?after=<cursor>` is `Scan`
for a client in another process: a page of at most `limit` transitions
(without changes), `next` and `more`. `after=start` is the zero position,
`after=end` is `End()`, and any other cursor is checked with `CheckPosition`
first (`ErrNotFound` is 400 `unknown-cursor`, `ErrExpired` 410 `expired` with
`Oldest()` as `oldest`). A filtered `Scan` can deliver a transition twice:
the writer's index of the active segment knows records it has not written
yet, and when the scan reaches one it reads that segment again from where it
entered it; a scan of an index stopped by the deadline also returns that
entry position. So a page passes over any transition before the furthest
`next` it delivered, and its `next` is the later of the position `Scan`
returned and that furthest `next`: every transition once, in log order. A
scan stopped by the 5 s deadline answers what it has with `more: true`. A
directory without any segment answers the zero cursor; a writer always has
a segment, so a history without records answers a cursor in it. See the
README's [Message history](../README.md#message-history) for the answer and
its errors.

## Operational analytics

`internal/analytics` projects operational summaries from the message history:
per-flow execution counts, outcomes and latency distributions; per-step volume,
error rates, top error classes and latency percentiles (`avg`, `p50`, `p95`,
`p99`, `max` via bounded reservoir sampling); UTC hourly message/error/rollback
buckets; and field mutation counts (including nested `patch` field paths).

Only counts, durations, error classes, and field names are retained — message
bodies and header values are never stored or exposed. A `Runtime` with history
enabled runs a background incremental `Projector` driven by `HistoryChanged()`,
served via `Runtime.Analytics(ctx, f)` and `GET /analytics` on the monitoring
listener (`?flow=`, `?since=`, `?until=`, `?by=flow|step|hour|field`). Offline
or filtered queries use `api.ComputeAnalytics(ctx, reader, f)` and
`dif analytics`.

## Limits

- The history is not transactional with the channel journal. After a crash a
  message that a durable queue acknowledged may lack its last transitions, and
  one that is delivered again shows a second execution.
- It is not transactional with what a step does either. A replay or a resumed
  redelivery continues from what was recorded: a step that did its work and
  whose transition was not written yet when the process died runs again. A
  flow with `resume: true` has the `received`, `resumed` and `completed`
  transitions of its messages written to the file as they are made (and
  fsynced, with `sync: "exchange"`), instead of within 200 ms.
- It holds the bodies and headers of messages as they are, credentials
  included; there is no list of keys to leave out yet. See
  [the README](../README.md#message-history).
- Segment payloads are not compressed. Companion `.dhi` indexes accelerate
  queries by identity, flow, step, status, time range, modified field path, and
  configured `indexKeys`, while unindexed `Where` values still scan matching
  records.
