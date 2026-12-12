# Foreground service deployment

Every release publishes the image `ghcr.io/skin27/dif` (linux/amd64 and
linux/arm64). It contains a static binary, CA roots and embedded timezone
data, and runs as UID 65532 without a shell. To run your own build instead,
build it from the repository root with `docker build -t dif:local .`
(`GO_VERSION` selects the build toolchain) and use `dif:local` below. Pin
deployment images by digest in your release pipeline.

```sh
docker run --rm --name dif \
  --read-only --cap-drop=ALL --security-opt=no-new-privileges \
  --mount type=bind,src="$PWD/testdata",dst=/etc/dif/flows,readonly \
  -p 127.0.0.1:9090:9090 \
  ghcr.io/skin27/dif:0.1.1 run --file=/etc/dif/flows/timer.json \
  --monitor-address=0.0.0.0:9090 --shutdown-timeout=25s

docker stop --time=40 dif
```

Use `--file` for the example above: `testdata/` contains unrelated test flows,
not a deployable flow group. Production directories should contain only the
flows belonging to that service. The example timer explicitly logs its body;
service result logging itself never includes payloads.

`service.json` is an alternative to command flags; mount it read-only and run
`dif run --config=/etc/dif/service.json`. Flow input paths, directory paths,
keystores and all other relative paths are resolved against the process working
directory (`/data` in the container), not the configuration file or URL.
Use absolute mount paths in production. Remote definitions do not download
their referenced resources.

Each DIL input may contain multiple integrations and flows. Use
`dil.imports.import` entries with `path` and `namespace` to share local core
definitions and include dependency flows. Import paths are relative to the
declaring document (after resolving symlinks); other paths retain the semantics
above. Mount the complete dependency tree, including core-only files. Dependencies
found by `--dir` are loaded once. HTTPS inputs must remain self-contained.
The entire resolved group is statically validated before processor construction,
then started behind one activation barrier. See the
[composition example](../api/testdata/program/README.md).

For named core mappings, optional service configuration `mappingLimits` controls
source size, depth, evaluation operations, nodes, input/output bytes, and numeric
precision. For example, `"mappingLimits":{"bytes":8388608,"operations":500000}`
reduces the default per-invocation limits. Zero/omitted fields select defaults.
See [mapping contracts and limits](../docs/mapping-language.md).

`gateway.json` is the configuration of a gateway: a service without flows
that takes them from installs over the management API that the Fluxygen app
talks to, keeps them in `installDir`, logs the app's users in against
`gatewayUsers` and opens the app's four token-less calls. Mount the users
file and the install directory (writable, owned by UID 65532) privately, give
`DIF_GATEWAY_SECRET` and `DIF_GATEWAY_PASSWORD` from a Secret if you need
them, and publish port 8088 only on a private network or behind a proxy that
terminates TLS. See [docs/gateway.md](../docs/gateway.md).

An MCP endpoint lets an AI agent read the state, errors and message history
of a service (any of the above) and, on a gateway, install, control and
uninstall its flows: add `"mcpAddress": "0.0.0.0:8090"` to the configuration
(or `--mcp-address`), with `"mcpReadOnly": true` for an agent that should
only observe a gateway, and give its bearer token, at least 32 bytes, as
`DIF_MCP_TOKEN` or a mounted secret file named by `DIF_MCP_TOKEN_FILE`, never
in the configuration file. Without the token the service does not start,
which is why the example configurations leave the endpoint out. Publish its port only on loopback or behind a proxy that
terminates TLS. See [docs/mcp.md](../docs/mcp.md).

## Kubernetes

Adapt the image in `kubernetes.yaml`, then apply it to your target namespace.
The manifest provides a singleton timer worker, immutable flow ConfigMap,
probes, restricted security context, resource budgets, and private monitoring
Service. It grants no Kubernetes API credentials. The NetworkPolicy requires
a CNI implementation that enforces policies; adapt its monitoring pod selector.
Business HTTP ports need their own Service and ingress policy when applicable.

Create a new versioned ConfigMap and update the Deployment reference when
changing flows. `--dir` follows Kubernetes' visible projected file symlinks,
skips hidden entries and subdirectories, and takes one snapshot at startup.
Without `--watch` it never watches or reloads files: restart/roll out the
service to load changes.

With `--watch` (see the [README](../README.md#foreground-service)) the service
reloads the flows in the same process when the files of `--dir` and `--file`
change, so an updated ConfigMap rolls out without a restart. For that:

- the ConfigMap must be mutable: the example manifest has `immutable: true`,
  which fits the versioned ConfigMaps above and has to go for this;
- mount it as a directory, not with `subPath`: Kubernetes updates a directory
  mount by pointing its symlinks at the new files, which the watcher sees, and
  never updates a `subPath` mount;
- add `--watch` to the arguments (`--watch-interval`, default `1s`; the kubelet
  itself takes up to a minute or so to project a changed ConfigMap);
- every replica reloads on its own, when its kubelet has projected the change:
  for a while replicas run different versions, and readiness is false in each
  for the moment of its swap;
- a change that is not valid is rejected and the pod keeps running the flows
  it has (`reload.result` is `rejected` in `/status`, `reload rejected` in the
  log, `/readyz` stays 200). That state is in memory only: a pod that restarts
  with the broken file fails at startup. Run `dif validate --dir` on the files
  before applying the ConfigMap, and alert on `reload.result`.

All flows restart on a reload, also unchanged ones; queues, topics and stores
are kept. A rollout of versioned, immutable ConfigMaps remains the choice when
every replica must run the same reviewed version.

The timer uses `Recreate` to avoid normal rolling-update overlap. A timer, cron
or shared-directory poller is not automatically safe with multiple replicas;
strict singleton ownership needs external coordination even with one replica.
HTTP workers may use rolling updates and multiple replicas when their side
effects and state support them. DIF defaults to process-local memory channels.
Configure `channels` in the service JSON to opt queues and dead letters into
durable storage; topics and flowlinks remain volatile. A storage directory has
one owning process and is not a shared broker. Mount a writable persistent volume
at `channels.directory`, owned by UID 65532, even when the root filesystem is
read-only. Use one replica per storage directory. See the runnable
[reliable-channel example](../testdata/reliable/README.md).

In-memory producer targets need consumers in the service group. Durable queues
can retain messages without a live consumer. Drain is bounded; cycles or blocked
processing can exhaust the budget. Durable unacknowledged deliveries recover on
restart; memory-only work can be lost. Channel depths, blocked producers,
redeliveries and storage failures appear in `/status` and `/metrics`.

The current file source moves/deletes files on message admission, not confirmed
processing success. Use an appropriate durable ingestion mechanism if retries
across crashes are required.

## Secrets and operational endpoints

Keep credentials out of ConfigMaps and images. Mount keystore files from a
Secret and supply passwords with Secret `secretKeyRef` entries using
`DIF_SERVER_IDENTITY_PASSWORD`, `DIF_TRUSTSTORE_PASSWORD`, `DIF_SMTP_PASSWORD`, `DIF_STOMP_PASSWORD` (the passcode of the STOMP listener's login), `DIF_REPLAY_TOKEN` (the token of `POST /replay`, `POST /rollback` and `GET /views` on the monitoring port; unset, there are no such routes), `DIF_INSPECT_TOKEN` (the token of `GET /inspect/timeline` and `GET /inspect/states/{id}` on the monitoring port, at least 32 bytes; unset, there are no such routes), and `DIF_ENCRYPTION_PASSWORD` (the password of the `ENC(...)` values in flows).
Alternatively set their `_FILE` companions to mounted password-file paths.
Precedence is explicit step option, direct environment variable, then mounted
file (`DIF_ENCRYPTION_PASSWORD` has no step option). One trailing LF/CRLF is removed; files are limited to 64 KiB. An explicitly
empty environment value overrides its file companion. SMTP retains its existing
behavior of falling back to the environment when its password option is empty.
Do not put credentials in command arguments or remote URLs. HTTPS URL query
strings are excluded from loader diagnostics; URLs with userinfo are rejected.

The monitoring port is opt-in and without authentication: no route without a
token returns a value of a message or changes anything (the text of an error
in `/errors` and `/history` may quote a value, as the failing step wrote it).
Never publish it through a public Ingress. With `DIF_REPLAY_TOKEN` (or
`DIF_REPLAY_TOKEN_FILE`) set it also takes `POST /replay`, which makes failed
messages continue in their flows, `POST /rollback`, and `GET /views`, the rows
of materialized views projected from message values, all with that token as a
bearer token. With
`DIF_INSPECT_TOKEN` (or `DIF_INSPECT_TOKEN_FILE`), at least 32 bytes, set it
also answers `GET /inspect/timeline`, the transitions of an execution or a
message, and `GET /inspect/states/{id}`, the headers and body of a recorded
message (credential headers masked), behind that token: whoever has it reads
every recorded message, so treat it as the data. The port speaks plain HTTP:
the tokens cross the network as they are, so reach it through a port-forward
or a TLS-terminating proxy inside the cluster, mount the tokens from a Secret,
and leave each variable unset where nobody replays or inspects. `/livez` checks supervisor availability;
it does not probe external dependencies or prove the absence of every deadlock.
`/readyz` checks required flow/source state; it is false during startup and
draining. `/startupz` records successful initial startup. `/status` reports
sanitized lifecycle state and counts. `/metrics` exposes Prometheus text
counters and gauges; flow IDs are the only per-flow labels, never message IDs.

Use a termination grace period longer than `--shutdown-timeout` (the example
uses 40s versus 25s). SIGTERM stops intake and drains work automatically; no
shell-based preStop hook is required. Probes do not stop cron/polling sources;
DIF does that during shutdown. Container termination bounds processors that
ignore cancellation. Exit codes: 0 orderly termination, 1 startup/runtime/drain
failure, 2 invalid arguments/configuration. Individual message failures do not
make an otherwise orderly service shutdown fail.

## Verification and custom processors

Run `go test ./...`, `go vet ./...`, and `go test -race ./...` on a Linux host
with Go 1.24+ and a C compiler. The Linux CLI test starts a real child process
without stdin and verifies clean SIGTERM termination. Build the Docker image,
probe `/readyz`, and use `docker stop --time=40` to verify the actual runtime
image before publishing it. Building a Linux binary on Windows alone does not
verify Linux signal handling or the container runtime.

Custom sources should implement `ReadySourceProcessor` and report readiness
before their first emit. Sources without that optional contract are assumed
initialized when their goroutine starts. A background listener can call
`ReportSourceFailure` before slow cleanup so supervision detects failure
immediately. A source must release resources before returning.

Internal consumers implement `InternalSourceProcessor`; producers identify
their destinations with `LocalProducer`. Asynchronous buffers use
`TrackWork(ctx, true)` when admitting work and release that token only after
the runner accepts it (or it is discarded). The runner tracks execution
separately, so there is no unaccounted interval during a hand-off. Context
cancellation must be honored by custom sources and processors. Construction
and forced shutdown waits are bounded, but Go cannot kill an uncooperative
goroutine; the executable's process exit is the final enforcement boundary.
