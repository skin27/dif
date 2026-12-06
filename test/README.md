# Tests

`go test ./...` runs everything; `go vet ./...` checks the code.

| Where | What it holds |
|---|---|
| `*_test.go` beside the code | Unit tests. They are compiled with their package and use what it does not export. Most tests are here. |
| `test/<package>/` | Tests of a package that use only its exported API (package `<name>_test`). |
| `test/dil/` | Builds every DIL flow in `testdata/`, and checks that the fixtures hold no credentials. |
| `test/api/catalog_test.go` | Runs every example of the step catalog (`steps/impl/examples/`): it compiles, validates without errors or warnings, and its `test` declarations pass; every core step has one. |
| `test/gateway/` | The contract test of gateway mode: `client_test.go` mirrors `GatewayClient.java` of the Fluxygen app's backend method for method, and `contract_test.go` replays the app's install, lifecycle, statistics and login calls against a real service, asserting what the Java callers read (see [docs/gateway.md](../docs/gateway.md)). |
| `test/mcp/` | The contract test of the MCP endpoint: a client of the stateless revision and one of each handshake revision talk to a service started with `--mcp-address` over real HTTP, asserting status codes, result fields, annotations and structured content (see [docs/mcp.md](../docs/mcp.md)). |
| `test/trace/` | The contract test of Trace mode, as AIF (the Agentic Integration Factory) uses the monitoring listener: a service with a message history and the replay and inspect tokens, over real HTTP. A message fails; a tail of `/history?after=` sees it; the timeline of its execution; the failed step with `?parent=true`; a replay of that state with a corrected header, dry run and for real; the tail and the timeline of the message show the replay. No answer holds `changes` or a `metadata.` key (see "Reading messages over HTTP" in the README and [docs/plan-aif-trace.md](../docs/plan-aif-trace.md)). |
| `cli/catalog_test.go` | The `catalog` command, and `TestStepDocsUpToDate`: regenerates `docs/steps/` and fails when the checked-in pages differ (`go run ./cmd/dif catalog --docs docs/steps` fixes it). |
| `testdata/` | The fixtures, see below. |
| `internal/sanitize/`, `cmd/sanitize/` | The tool that replaces credentials in the fixtures with dummies. |

A test moves to `test/<package>/` only if it, and the helpers it shares with other
tests, touch nothing unexported; otherwise it stays beside the code, since Go
cannot compile it from another directory.

## Fixtures

| Path | Holds |
|---|---|
| `testdata/hello.json`, `timer.json`, `test88.json`, `test89.json` | DIF's own small flows |
| `testdata/hello.dil` | `hello.json` written as DIL text (see `docs/dil-language.md`) |
| `testdata/examples/` | Example flows (`channels/`, `experimental/` and `request-reply/` are groups of them) |
| `testdata/regression/` | Flows of real use cases, grouped as in the designer |
| `testdata/reliable/` | The reliable-channel example: two flows and the service configuration that runs them (`internal/service` tests it); also `permissions.json`, the policy of `testdata/examples/permissions.json`, and `history-service.json` with `history.dil`, the message history example (run by `internal/service`) |
| `testdata/parse/` | Flows that only the parser tests (`flows/impl`) read: they use steps that DIL exports as `unknown` |
| `keystore/testdata/` | Test keystores |
| `api/testdata/program/` | Multi-integration composition with local core imports; built and executed by `test/api`, with CLI and service coverage |
| `api/testdata/mapping/` | Core maps and private format dependencies; JSON/CSV flows executed by API and CLI tests |
| `api/testdata/dil/` | The program of `api/testdata/services/` written as DIL text; run by `test/api` and CLI tests next to its JSON twin |

Every flow in `testdata/`, DIL JSON or DIL text (`.dil`), must build, except `reliable/` and `parse/`. `go test ./test/dil`
builds them as `dif run` does before it starts one, with a throwaway server identity
(`internal/sanitize/dummy-identity.p12`, password `dummy-password`) in the working directory
and in `SSL_CERT_FILE`, so that flows that call each other over HTTPS trust it. Systems such
as SFTP, SMB, SQL, mail and SOAP are not contacted: building a flow does not connect.

## Credentials

The fixtures must not hold real credentials. `go run ./cmd/sanitize` replaces them with
dummies: passwords, tokens and API keys by option, header and variable name; `ENC(...)`
values; Basic and Bearer credentials; passwords in URLs and query strings; private keys and
embedded keystores. The same original becomes the same dummy, so values that belong
together still match. `-check` lists what would change and `-report` every finding, never
the value. Run it before you commit a new flow, and review the diff. It is a safety net: it
finds credentials by name and shape. It reads DIL JSON and YAML, not DIL text (`.dil`): keep
credentials out of `.dil` fixtures yourself.

The `ENC(...)` values are one dummy, encrypted as the Java `EncryptionUtil` does (see
"Encrypted values" in the main README) under the test password `dif-regression-test-key`.
`test/dil` sets it as `DIF_ENCRYPTION_PASSWORD`, and `TestEncryptedFixturesDecrypt` checks
that every value in the fixtures decrypts. Flows with an encrypted value fail to build
without it, as they should (`TestEncryptedFlowsNeedThePassword`).

Credentials that were committed before are in the git history: rotate them.
