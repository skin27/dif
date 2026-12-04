# DIF — Data Integration Framework

DIF is a lightweight integration framework in Go, inspired by Apache Camel and Spring Integration. It combines Flow-Based Programming (FBP), Enterprise Integration Patterns (EIP) and the Data Integration Language (DIL).

## DIF — Architectural & Engineering Principles (Production MVP)

Use this document as the engineering constitution for DIF (Data Integration Framework). DIF applies Integration Language Design, Flow-Based Programming (FBP), and Apache Camel-style Enterprise Integration Patterns (EIPs) in Go.

Our goal is to evolve DIF from a broad prototype into a small, boring, production-grade Go MVP. Every change must reduce complexity, tighten invariants, or directly serve production reliability.

## 1. MVP Scope Discipline

- **Small core, high reliability.** Prioritize a rock-solid runtime and a small set of core EIPs and transports (HTTP/REST, File, Timer, Queue/Channel, Router, Split/Aggregate, Transform, Filter, Error Handling) over breadth.
- **One canonical way.** Avoid adding overlapping DSL formats, redundant expression languages, or duplicate steps. Simplify and consolidate before adding new features.
- **Standard library first.** Do not add third-party dependencies without explicit approval. Isolate any approved external dependency (DB drivers, SFTP, YAML, XML, etc.) behind a narrow adapter in its own file or subpackage so it never leaks into the core.
- **Defer non-MVP surface area.** Do not expand secondary features (transpilers, custom template/query engines, extra management layers) until the core engine, step contracts, and operational guarantees are hardened.

## 2. Architecture & Package Boundaries

Maintain a strict, one-way dependency graph:

```
DSL / Loaders (internal/dilsyntax, flows/impl)
        │
        ▼
  flows/definition ◄──── engine ────► steps/definition
        │                  │                 │
        └──────────────► message ◄───────────┘
```

- **DSL-independent engine.** `engine` executes `flows/definition` using `steps/definition` interfaces and `message.Message`. It must never import DIL parsers, concrete step implementations, or storage backends.
- **Storage-agnostic core.** Persistence (durable channels, stores, message history) is opt-in and injected via small interfaces. Default in-memory operation requires zero external infrastructure.
- **Pluggable steps.** Adding or removing a step must never require editing `engine`.
- **Modularize `steps/impl`.** Do not let `steps/impl` grow as a single monolithic package mixing core EIPs with heavy external connectors. Separate core built-ins from optional connector packages with explicit registration.
- **Explicit dependency injection (no global mutable state).** Avoid package-level singletons, `init()` registration side effects, and global setter hooks (e.g., global default registries or compilers). Construct and pass `*registry.Registry`, loggers, metrics, and runtime services explicitly so multiple runtimes and tests stay completely isolated.

## 3. Core Contracts & Data Model

- **Typed construction, zero parsing on the hot path.** Validate step options against JSON Schema and decode `Params` into a typed config struct inside `New(...)`. `Process`/`Route`/`Consume` must never re-parse options, compile regexes/expressions, or perform schema lookups per message.
- **Fail fast at startup.** Structural errors, invalid options, missing references, unknown steps, and policy violations must fail during `validate`/`load` before any source begins accepting traffic.
- **Message ownership & immutability.** Because `message.Message` is map-based and shallow-copied across router branches, processors must treat nested values (`map`, `slice`, `[]byte`) as immutable—replace values rather than mutating them in place.
- **Explicit resource teardown.** Any processor that owns goroutines, connections, pools, or file handles must honor `ctx.Done()` and expose clean shutdown (`io.Closer` or lifecycle hook) invoked deterministically by the engine on flow stop.
- **Single responsibility for retries & errors.** Processors return errors; they never implement their own retry loops or dead-letter routing. Retries, backoff, error routes, and compensation belong solely to the engine.

## 4. Go Best Practices (Production Readiness)

### Concurrency & Lifecycle

- **`context.Context` first.** Every blocking, I/O, or long-running function takes `ctx context.Context` as its first parameter and respects cancellation and deadlines.
- **Structured concurrency.** Never fire-and-forget a goroutine. Every goroutine must have an explicit owner, cancellation signal, and join point (`sync.WaitGroup` or `errgroup`) so `Stop` and `Shutdown` leave zero leaked goroutines.
- **Bound everything.** Every network call, channel/queue, worker pool, retry backoff, and document/payload read must have explicit timeouts and upper bounds.
- **Clean state transitions.** Flow lifecycle (`Stopped -> Started <-> Paused -> Stopped`) must guard state safely without holding global locks across I/O or user callbacks.

### Error Handling

- **Wrap with context.** Use `fmt.Errorf("action context: %w", err)` so callers and the engine can inspect causes with `errors.Is` and `errors.As`.
- **Classify errors.** Distinguish permanent/contract/validation errors from transient/I/O failures so retry policies behave predictably.
- **Never ignore errors.** Check every returned error, including `Close()` on writable resources. Do not use `panic` for runtime or input errors (reserve `panic` only for impossible programmer invariants at startup, and prefer returning errors even there).

### Security & Observability

- **Least privilege by default.** Every step declares its external capabilities; runtime targets unknown at load time must check the capability guard (`Permit`) before I/O.
- **Secrets stay out of flows, logs, and errors.** Load credentials from environment variables or secret files. Never log or embed raw message bodies, headers, or secrets in error messages, metrics labels, or diagnostics.
- **Structured telemetry.** Use `log/slog` with consistent fields (`flow`, `step`, `message_id`, `trace_id`, `duration_ms`). Expose clear health (`/livez`, `/readyz`) and operational metrics without leaking payload data.

## 5. Simplicity, Maintainability & Consistency

- **Small, cohesive files and functions.** Avoid 1,000+ line files and deeply nested functions. Split files by clear responsibility (e.g., config parsing, execution, lifecycle) and keep functions short with early returns.
- **Small, consumer-defined interfaces.** Keep interfaces minimal (1–3 methods) and accept interfaces / return concrete structs.
- **Consistent step anatomy.** Every built-in step follows the exact same convention:
  1. Schema (`steps/impl/schemas/<name>-<kind>.json`) with concise descriptions and accurate defaults.
  2. Typed config struct parsed once in `New`.
  3. Declared capabilities, exchanges, and static effects (only for what the code guarantees).
  4. Unit tests covering happy path, invalid options, cancellation, and error paths.
- **Single source of truth.** Never duplicate documentation, schemas, or validation logic. When behavior changes, update the schema, tests, and docs in the same change.
- **Format & lint.** All Go code must pass `gofmt` and `go vet ./...` with zero warnings.

## 6. Testability

- **Hermetic by default.** Unit tests must run offline, fast, and deterministically with zero external services—use in-process fakes/servers, `t.TempDir()`, and injected clocks/registries.
- **Table-driven tests.** Use table-driven subtests (`t.Run`) for validation, routing, transformation, and edge cases.
- **Test the hard paths.** Every processor and lifecycle change must test: invalid options, context cancellation, concurrent execution, and error propagation—not just the happy path.
- **Race detector is mandatory.** `go test -race ./...` must pass cleanly. Any data race or goroutine leak is a blocking bug.
- **Public API boundary tests.** Put internal unit tests beside code (`*_test.go`) and exported contract tests in `test/<package>/` (`package <name>_test`).

## 7. Working Rules for Claude

When modifying this repository:

1. **Inspect before editing.** Read the existing code and related tests first; follow established package boundaries and naming conventions.
2. **Plan non-trivial changes first.** For changes touching multiple files or public contracts, state affected files, design trade-offs, risks, and a short plan—wait for approval before implementing.
3. **Prefer deletion and simplification.** If a feature can be built by simplifying or composing existing primitives instead of adding new abstractions, choose the simpler path.
4. **Keep diffs focused.** Do not refactor unrelated code, silently expand scope, or add dependencies without asking.
5. **Verify before finishing.** Run `gofmt`, `go vet ./...`, and `go test -race ./...` (or targeted package tests + full suite when core packages change), and report exact commands and results.

## Verification

Run from the repository root:

- `gofmt -l .` prints nothing.
- `go vet ./...` is clean.
- `go test -count=1 ./...` passes.
- The race detector needs cgo and gcc. On Linux or macOS run `go test -race -count=1 ./...`. From this Windows checkout, run it in the WSL distribution `Ubuntu` (Go in `/usr/local/go`, gcc from apt), which starts in the current directory: `wsl.exe -d Ubuntu -- bash -lc 'go test -race -count=1 ./...'`. That distribution is WSL 1, whose sockets let a second listener bind a busy port, so `TestHTTPStartContextReportsBindFailure` (`steps/impl`) and `TestGatewayListener` (`internal/service`) fail there and nowhere else.
