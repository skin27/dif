# Repository Guidelines

`CLAUDE.md` is the engineering constitution of this repository: scope, package boundaries, step contracts, Go practices, testing rules, the working rules for changes, and the verification commands. This file adds only what is specific to the layout, tooling and conventions of the repository and does not repeat those rules.

## Project Structure & Module Organization

DIF is a Go integration framework that stays close to the standard library (see [Dependencies](#dependencies)). `cmd/dif/` contains the executable; `cli/` implements interactive commands; `api/` exposes the public API. `engine/` runs flows and manages lifecycle, while `message/` defines messages. `flows/definition/` holds the internal flow model and `flows/impl/` parses and builds DIL JSON flows. `internal/dilsyntax/` is DIL text (`.dil` files): it parses text and lowers it to DIL JSON, so everything after it reads one model. `internal/flowcheck/` checks flows statically from the effects steps declare (`steps/impl/effects.go`); give a new built-in step an effect only for what its code guarantees. `internal/stomp/` is the STOMP 1.2 listener that serves the channels a service configuration marks `served`; like `internal/channels/`, it depends on neither the engine, the processor contracts nor DIL. `internal/policy/` checks a program's capability manifest, what the steps declare in `steps/impl/capabilities.go` (addresses, files and environment variables they can touch), against the grants of a policy; it depends on neither the engine, the steps' implementation nor DIL.

`steps/definition/` defines processor contracts, `steps/registry/` registers and validates steps, and `steps/impl/` contains built-in processors and embedded schemas. `keystore/` handles PKCS#12 files. Unit tests live beside source files as `*_test.go`; tests that use only the exported API of a package live in `test/<package>/`, and `test/dil/` builds every DIL flow in `testdata/` (see `test/README.md`). Fixtures live in `testdata/`: `hello.json` and `timer.json`, `examples/` (example flows), `regression/` (flows of real use cases), `reliable/` (the service examples: durable channels, stores, message history, replay, subscriptions), and `parse/` (flows that only the parser tests read). `internal/sanitize/` replaces credentials in the fixtures, and `cmd/sanitize/` runs it. `steps/` also contains legacy designer assets and documentation.

## Build, Test, and Development Commands

Use Go 1.25 or newer from the repository root:

- `go build ./cmd/dif` — build the CLI executable.
- `go run ./cmd/dif` — open the interactive CLI.
- `go run ./cmd/dif start testdata/hello.json` — load and start a sample flow; use `send hello` or `request hello` at the prompt.

Formatting, vetting, testing and the race detector: see `## Verification` in `CLAUDE.md`.

## Development Workflow

Follow the working rules in section 7 of `CLAUDE.md`. Once a plan is approved, do not silently change its architecture; obtain approval before deviating.

## Coding Style & Naming Conventions

Use standard Go naming conventions. Keep package names lowercase, exported identifiers in PascalCase, and implementation files descriptive, such as `file_source.go`.

For new built-in steps, add a schema at `steps/impl/schemas/<name>-<kind>.json` and register the processor in `steps/impl/builtin.go`. A new step must declare its capabilities in `steps/impl/capabilities.go`, everything its code can touch outside the process (`none` if nothing), and ask the guard (`stepdef.Permit`) before it touches a target known only per message; `Register` refuses a step without a declaration. An endpoint declares its exchanges in `steps/impl/exchanges.go`. Give a new step a tier in its schema (`"tier": "core"` only for a step a newcomer needs first; without it, extended); a core step needs at least one example, `steps/impl/examples/<name>-<kind>/<n>-<slug>.dil` with `# <title>` as its first line and a `test` declaration, which `go test ./test/api` runs. Then regenerate the step pages: `go run ./cmd/dif catalog --docs docs/steps`. Keep option descriptions short and defaults consistent with implementation. A processor that keeps a connection, pool, timer or goroutine between messages implements `stepdef.Stopper` (see README "Processors"), and a processor that wraps another forwards its `Stop`. A step returns its errors and never retries; it marks an error `stepdef.Permanent` only when its code guarantees that the same message fails the same way (a malformed or invalid body, a refusal of the policy), and leaves I/O errors, timeouts and remote failures transient (see README "Processors"). A step logs with `stepdef.Logger(ctx)` (a `*slog.Logger`): a constant message with the attribute keys of `steps/definition/log.go` (`step`, `message_id`, `trace_id`, `error`, durations as `*_ms`), and never a body, a header value or a secret, in a record or in the text of an error it builds (see README "Processors").

## Dependencies

The dependency rules are in section 1 of `CLAUDE.md`. These dependencies are approved; add one only when the step or tool that needs it is implemented:

- `github.com/pkg/sftp` and `golang.org/x/crypto`: the SFTP client (in use).
- `gopkg.in/yaml.v3`: the `docconverter` step (in use).
- `github.com/knroy/go-xml`: the XPath 2.0 processor of the `xpath` language (in use), and the XSLT 2.0 processor of the `xslt` step. It is a young project (v1.6.0, October 2026) that needs Go 1.25; `steps/impl/xpath2.go` is the only file that imports it for XPath, so it can be replaced.
- `github.com/itchyny/gojq`: the `jq` function of the simple language (in use).
- `github.com/hirochachacha/go-smb2`: the `smb` and `smbenrich` steps.
- `github.com/emersion/go-imap/v2`: the `imaps` source (its tests use its in-memory server and `github.com/emersion/go-sasl`).
- `github.com/jackc/pgx/v5`, `github.com/go-sql-driver/mysql`, `github.com/microsoft/go-mssqldb` and `github.com/sijms/go-ora/v2`: the `database/sql` drivers of the `sql` and `sql2` steps (postgres, mysql, sql server, oracle), each in a file of its own, `steps/impl/sql_<database>.go`.
- `github.com/ProtonMail/go-crypto`: OpenPGP encryption in the `encrypt` step, isolated in `steps/impl/pgp_action.go`.
- `github.com/pdfcpu/pdfcpu`: PDF AcroForm inspection and filling in the `headerstopdf` step, isolated in `steps/impl/headerstopdf_action.go`.
- `github.com/ledongthuc/pdf`: PDF text extraction in the `pdftotext` step, isolated in `steps/impl/pdftotext_action.go`.
- `github.com/blues/jsonata-go`: JSONata expression evaluation in the `jsonata` step, isolated in `steps/impl/jsonata_action.go`.

## Testing Guidelines

The testing rules are in section 6 of `CLAUDE.md`. Use Go's `testing` package with `Test<Behavior>` functions. To fake the systems a step talks to, the repository has in-process FTP, SFTP and SMTP servers. A test that shares helpers with tests needing unexported identifiers stays beside the code, as most do. `go test ./test/dil` builds every flow in `testdata/` (except `reliable/` and `parse/`) and fails on a credential in a fixture: a flow you add to `testdata/` must build. No numeric coverage threshold is configured.

## Commit & Pull Request Guidelines

Recent commits use short imperative subjects, such as “Add the flowlink source and action.” Follow that style. In pull requests, explain the behavior change, list validation commands and results, and link relevant issues. Update schemas, examples, and README documentation when changing step options or CLI behavior.

## Security & Configuration

Keep local keystores and credentials out of commits. Before committing new fixtures, run `go run ./cmd/sanitize`, which replaces credentials with dummies (`go test ./test/dil` fails while a fixture holds one). `security/`, runtime `logs/`, and `dif.exe` are ignored. Use the documented `DIF_SERVER_IDENTITY_PASSWORD`, `DIF_TRUSTSTORE_PASSWORD`, `DIF_SMTP_PASSWORD`, `DIF_STOMP_PASSWORD`, `DIF_REPLAY_TOKEN`, `DIF_INSPECT_TOKEN`, and `DIF_ENCRYPTION_PASSWORD` environment variables for local secrets.
