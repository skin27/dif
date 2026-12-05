# Gateway mode

In gateway mode `dif run` starts without flows and takes every flow it runs
from an install over HTTP, one flow at a time, through a management API that
is compatible with the one of the Assimbly gateway (its headless build). Each
installed flow is installed, replaced, started, stopped, paused, resumed and
uninstalled on its own while the others keep running.

Use it where a program manages the flows instead of a person editing files:
in particular behind the Fluxygen app, whose backend talks to "the gateway" of
each environment. Where the flows are files you deploy, use `dif run --file`
or `--dir` (with `--watch` to reload them) instead; the two cannot be mixed.

The code is `internal/service/gateway*.go` (the listener, the logins and the
routes), `internal/service/flows.go` (the installed flows),
`internal/service/installstore.go` (the install directory) and
`internal/gateway` (tokens, the users file, the answer shapes and the OpenAPI
description, without knowing flows). `test/gateway` replays the app's client
against it.

- [Running it](#running-it)
- [Trying it out](#trying-it-out)
- [Configuration](#configuration)
- [Logins and tokens](#logins-and-tokens)
- [Endpoints](#endpoints)
- [Answer shapes](#answer-shapes)
- [GatewayClient methods](#gatewayclient-methods)
- [Using it behind the Fluxygen app](#using-it-behind-the-fluxygen-app)
- [Differences from Assimbly](#differences-from-assimbly)
- [Security notes](#security-notes)
- [Walkthrough](#walkthrough)

## Running it

```sh
export DIF_GATEWAY_PASSWORD=...   # only for the headless login; leave it unset otherwise
dif run --gateway-address 127.0.0.1:8088 --install-dir ./installed --gateway-users ./users.json \
  --gateway-public "GET /api/integration/stats/flows" --gateway-public "GET /api/integration/list/flows" \
  --gateway-public "POST /api/integration/collectors/add" --gateway-public "DELETE /api/integration/collectors/remove"
```

The same as a configuration file is [deploy/gateway.json](../deploy/gateway.json)
(`dif run --config deploy/gateway.json`). The service is ready (`/readyz` on
the monitoring listener) once the flows of the install directory are back.

## Trying it out

The listener serves an OpenAPI 3.0 description of the API at `/openapi.json`
and a Swagger UI page on it at `/docs`, both without a token:

```sh
export DIF_GATEWAY_PASSWORD=...
dif run --gateway-address 127.0.0.1:8088
# then open http://127.0.0.1:8088/docs
```

On the page, open `POST /api/authenticate`, choose **Try it out**, fill in
the password and **Execute**: the page keeps the token of the answer (in its
memory only, until it is reloaded) and sends it with every call after that.
`POST /api/integration/flow/{flowId}/install` comes with a timer flow to
install as it is. A token you already have goes under **Authorize**, as
`token`; for the app login, `appLogin` there takes the base64 of
`email:passwordDigest`. The calls that answer text or an envelope answer the
one chosen as the media type of their 200 answer.

The page loads Swagger UI (one pinned version, checked against its hashes)
from unpkg.com, so the browser needs the internet for it; DIF itself fetches
nothing, and the page may call only the gateway that served it. Without the
internet, give `/openapi.json` to any OpenAPI tool. The description is
`internal/gateway/openapi.json`, written by hand: a call that changes, changes
there too.

## Configuration

Precedence is flags, then environment, then the configuration file, then
defaults, as for every option of `dif run`. All of these are for `run` only;
`dif validate` ignores them.

| Flag | Environment | Configuration | Default | What it does |
|---|---|---|---|---|
| `--gateway-address ADDR` | `DIF_GATEWAY_ADDRESS` | `gatewayAddress` | none: no gateway mode | Switches gateway mode on and listens there. Excludes `--file`, `--dir`, `--url`, `--sha256` and `--watch`. `127.0.0.1:0` picks a free port. |
| `--install-dir PATH` | `DIF_INSTALL_DIR` | `installDir` | none: installs live in memory only | Keeps the installed flows in this directory, one file per flow, and installs them again at startup. |
| `--gateway-users PATH` | `DIF_GATEWAY_USERS` | `gatewayUsers` | none: the app login always fails | The users file of the app login, `GET /api/db/authenticate`. |
| `--gateway-public "METHOD /api/path"` (repeatable) | `DIF_GATEWAY_PUBLIC`, a JSON string array | `gatewayPublic` | none: every call needs a token | A call that needs no token, as a Go `http.ServeMux` pattern such as `GET /api/integration/flow/{flowId}/info`. |
| | `DIF_GATEWAY_USERNAME`, or `DIF_GATEWAY_USERNAME_FILE` | | `admin` | The user name of the headless login, `POST /api/authenticate`. |
| | `DIF_GATEWAY_PASSWORD`, or `DIF_GATEWAY_PASSWORD_FILE` | | none: the headless login always fails | Its password. There is no default password. |
| | `DIF_GATEWAY_SECRET`, or `DIF_GATEWAY_SECRET_FILE` | | a random key per process | The key tokens are signed with, at least 32 bytes. |

The three secrets are environment variables only, never flags or keys of the
configuration; a `_FILE` variant names a file that holds the value (one
trailing newline is removed, at most 64 KiB), and a variable that is set, even
empty, wins over its `_FILE`.

Other options of `dif run` that matter here: `--max-bytes` (default 4194304)
caps the body of an install and of the other calls (413 above it; a login
body is capped at 64 KiB); `--startup-timeout` (30s) and `--shutdown-timeout`
(25s) bound the build and start of each flow restored at startup, and with 10
seconds more how long the listener may take to write an answer, which covers
the slowest install; `--sandbox` and the `--allow-*` flags limit what
installed flows may do (see [Security notes](#security-notes));
`--monitor-address` adds the read-only monitoring listener, whose `/status`
lists the installed flows and the stored ones that did not come back
(`restoreFailures`); `--mcp-address` adds an MCP endpoint for AI agents on a
listener of its own, see [docs/mcp.md](mcp.md). Through it an agent has the
same lifecycle as these calls (install, start, stop, restart, pause, resume,
uninstall), on the same core, unless `--mcp-read-only`.

### The install directory

A flow is installed only once its file is written; an uninstall, or an install
whose flow does not start, deletes it (a shutdown never does). At startup,
before the service is ready, every stored flow is installed again and comes
back started, also one that was stopped before the restart: the directory
keeps what is installed, not whether it runs. A stored flow that no longer
builds or starts is logged and listed under `restoreFailures` in `/status`,
and its file is kept; the other flows start. The files hold the complete flow
documents as installed, option values included, so keep the directory
private: it is created with mode 0700, its files 0600.

## Logins and tokens

Every request under `/api/` needs a token in `Authorization`, raw (as the
Fluxygen app sends it) or after `Bearer `, except the two logins and the
calls listed in `--gateway-public`. Without a valid token the answer is
`401 authentication required` with `WWW-Authenticate: Bearer`, before the
body is read and before the path is looked up, so an unknown path also
answers 401. Outside `/api/` only `/docs` and `/openapi.json` are served
(see [Trying it out](#trying-it-out)), without a token: they say nothing the
documentation does not.

**The app login**, `GET /api/db/authenticate`, is the one the Fluxygen
backend uses. It takes the header `db: mongo` and `Authorization` holding
base64 of `email:passwordDigest`, without `Basic `; the digest is the bcrypt
digest of the user's password as the app stores it, which DIF compares
verbatim with the users file instead of with MongoDB. It answers the token as
plain text (valid 24 hours), or `401 Invalid authentication` for anything
else, without saying what was wrong.

The users file is strict JSON, at most 4 MiB:

```json
{"users":[
  {"email":"ops@example.com","passwordDigest":"$2a$12$...","disabled":false}
]}
```

`email` and `passwordDigest` are required, an email appears once, unknown
keys are an error, and a `disabled` user cannot log in. The file is read at
startup (a file that does not read stops the start) and again at a login
after its modification time or size changed; a changed file that does not
read is logged and leaves the previous users in place. The digests are what
a client sends to log in, so treat the file as a password file.

**The headless login**, `POST /api/authenticate`, takes
`{"username","password","rememberMe"}` and checks them against
`DIF_GATEWAY_USERNAME` and `DIF_GATEWAY_PASSWORD`. It answers
`{"id_token":"..."}` (and the token in an `Authorization: Bearer` header),
valid 24 hours, 30 days with `rememberMe`; wrong credentials are a 401
`Bad credentials` problem, and so is every attempt while no password is set.
It is for scripts and operators; the app does not use it.

`GET /api/authenticate` answers the name a token is for (as text) and
`GET /api/account` `{"login","authorities","activated"}`; a token of the app
login has the authority `ROLE_USER`, one of the headless login `ROLE_ADMIN`
and `ROLE_USER`. DIF checks only that a token is valid: every valid token may
make every call.

**The signing secret.** Tokens are HMAC-signed (HS256 for the app login,
HS512 for the headless one) with `DIF_GATEWAY_SECRET`. Without it the key is
random per process, so a restart invalidates every token: the app's next call
answers 401, and the app logs in again and repeats the call once, which it
does by itself. Set the secret (and keep it the same) only when tokens must
outlive a restart or be accepted by several processes; anyone who has it can
make tokens.

## Endpoints

`{flowId}` is one path segment, escaped as a path segment is (`%20`, `%2F`).
Every answer carries `Cache-Control: no-store`. While the service stops every
call answers `503 the service is stopping`. A path that is not served answers
404, a known path with another method 405 (with a token; without one, 401).

### Logins

| Call | Headers and body | Answer |
|---|---|---|
| `GET /api/db/authenticate` | `db: mongo`; `Authorization: base64(email:passwordDigest)` | 200 the token as text; 401 `Invalid authentication` |
| `POST /api/authenticate` | `{"username","password","rememberMe"}` | 200 `{"id_token"}`; 400 or 401 problem `{"title","status","detail"}` |
| `GET /api/authenticate` | token | 200 the user name as text |
| `GET /api/account` | token | 200 `{"login","authorities","activated"}` |

### Lifecycle

| Call | What it does | Answer |
|---|---|---|
| `POST /api/integration/flow/{flowId}/install` | installs the body, a DIL document (JSON, XML, YAML or DIL text, told apart by what it holds) with one flow whose id is `{flowId}`, in place of the flow installed under it | flow report, event `start`, with the steps |
| `DELETE /api/integration/flow/{flowId}/uninstall` | stops the flow and forgets it | flow report, event `stop` |
| `GET /api/integration/flow/{flowId}/start` | starts the flow, or resumes it when paused; a started flow stays as it is | flow report, event `start` |
| `GET /api/integration/flow/{flowId}/stop` | stops the flow; it stays installed | flow report, event `stop` |
| `GET /api/integration/flow/{flowId}/restart` | stops and starts the flow | flow report, event `start` |
| `GET /api/integration/flow/{flowId}/pause` | the started flow takes no new messages | flow report, event `pause` |
| `GET /api/integration/flow/{flowId}/resume` | the paused flow takes messages again | flow report, event `resume` |
| `GET /api/integration/flow/{flowId}/info` | the state of the flow | flow info, always 200 |
| `GET /api/integration/flow/{flowId}/status` | the status word of the flow | envelope with the word |
| `GET /api/integration/flow/{flowId}/isstarted` | whether the flow is started | envelope with `true` or `false` |
| `GET /api/integration/list/flows` | the installed flows, sorted by id; `?filterByStatus=<word>` keeps those with that status word | `[{"id":"..."}]` |
| `GET /api/integration/list/flows/details` | the same, with the info of each | `[{"flow":{...}}]` |

The status words are `started`, `suspended` (paused), `stopped` and
`unconfigured` (nothing installed under the id). A report's `status` is
`success` (HTTP 200) or `failed` (HTTP 400; 503 while the service stops).
Install, uninstall, stop and restart take a `timeout` header: how long in
milliseconds the flow gets to stop gracefully before what it still does is
cancelled (default 3000, at least 100, at most 24 hours); one that is not a
whole number is a 400. An install that fails installs nothing and leaves a
flow already installed under the id as it was, unless the failure came after
the old flow was stopped (the new flow did not start), in which case nothing
is installed under the id any more. An uninstall, or a call on an id nothing
is installed under, is a 400 `Flow is not installed`.

### Statistics

| Call | Headers and body | Answer |
|---|---|---|
| `GET /api/integration/flow/{flowId}/stats` | `FullStats` (default `false`), `IncludeMetaData` (default `false`); `IncludeSteps` and `filter` are accepted and ignored | flow stats, always 200, also for an id nothing is installed under (zero counts, status `unconfigured`) |
| `GET /api/integration/stats/flows` | `FullStats` (default `true`) | `[{"flow":{...}}]`: every installed flow, whatever its state, sorted by id; `[]` when none |
| `POST /api/integration/statsbyflowids` | body: flow ids separated by commas | the full stats of those flows, in the order of the body, once each |
| `POST /api/integration/flow/{flowId}/stats/reset` | any body or none | envelope `success`, also for an id nothing is installed under |
| `POST /api/integration/stats/reset` | | resets every installed flow; envelope `success` |
| `GET /api/integration/stats` | | the stats of the gateway itself |

Boolean headers are `true` or `false` in any case; anything else is the
default. A reset sets the counts and times of a flow to zero, but not its
messages in flight, and leaves it running.

### Collectors (no-op shim)

| Call | Body | Answer |
|---|---|---|
| `POST /api/integration/collectors/add` | any, read and ignored | 200 envelope `collectors are not supported; ignored` |
| `DELETE /api/integration/collectors/remove` | any, read and ignored | the same |

The Assimbly gateway ships the events of a flow (its logs, route and step
events) to Elasticsearch with "collectors" that the app registers around an
install, and the app's install fails when they are refused. DIF has no
collectors: these two routes exist only so that the app's install does not
fail. They do nothing, log one line per call (the call and the user, never
the body), and like every call need a token unless listed in
`--gateway-public` (the app sends them without one).

## Answer shapes

**Flow report**, the answer of every lifecycle call, always JSON. An install
adds `installed` and `steps` (each with a `message` when its `status` is
`error`) and `warnings`, what the install tolerated, such as a flowlink target
that is not installed yet; `version` is there when the flow sets one:

```json
{"flow":{"id":"timer","name":"timer","event":"start","time":"20 milliseconds","message":"Started flow successfully","status":"success",
 "installed":{"total":5,"success":5,"failed":0},
 "steps":[{"id":"timer-source","uri":"timer:tick","type":"source","status":"success"},{"id":"timer-setbody","uri":"setbody","type":"action","status":"success"},...]}}
```

A failed install installs nothing (`success` is 0), lists only the steps
known to have failed, and has a failure of no step in particular (a wrong
flow id, two flows, a syntax error) only in `message`. `testdata/timer.json`
with an unknown step:

```json
{"flow":{"id":"broken","name":"broken","event":"start","time":"2 milliseconds",
 "message":"static validation failed: flow broken: integration \"\": flow broken: step timer-setheader: no processor for \"nosuchstep\" (action)",
 "status":"failed","installed":{"total":5,"success":0,"failed":1},
 "steps":[{"id":"timer-setheader","uri":"nosuchstep","type":"action","status":"error","message":"no step named nosuchstep"}]}}
```

**Flow info**, always JSON; `version`, `environment` and `tenant` only when
the flow sets them (in its options, or its integration's), `failure` when its
source failed. Only `id`, `isRunning` and `status` when nothing is installed:

```json
{"flow":{"id":"timer","name":"timer","isRunning":true,"status":"started","uptime":"12s"}}
{"flow":{"id":"timer","isRunning":false,"status":"unconfigured"}}
```

**Flow stats** always have `id`, `exchangesTotal`, `exchangesCompleted`,
`exchangesFailed`, `exchangesPending` and the same four `transactions*`.
`FullStats` adds the fields below, all numbers except `status` and `uptime`;
`IncludeMetaData` adds the `environment`, `name`, `tenant` and `version` the
flow sets:

```json
{"flow":{"id":"timer","exchangesTotal":1,"exchangesCompleted":1,"exchangesFailed":0,"exchangesPending":0,
 "transactionsTotal":1,"transactionsCompleted":1,"transactionsFailed":0,"transactionsPending":0,
 "status":"started","timeout":3000,"uptime":"7s","uptimeMillis":6650,"lastFailed":0,"lastCompleted":1796399138945,
 "meanProcessingTime":1,"maxProcessingTime":1,"lastProcessingTime":1}}
```

| Field | Value |
|---|---|
| `*Completed` | messages processed to the end, also those an error route handled |
| `*Failed` | messages that failed |
| `*Pending` | messages in flight |
| `*Total` | completed plus failed |
| `status` | a status word |
| `timeout` | 3000: the default stop timeout of the gateway, in milliseconds |
| `uptime`, `uptimeMillis` | how long the flow has run since its last start, also while paused; `0` when stopped |
| `lastCompleted`, `lastFailed` | when the last message completed or failed, in epoch milliseconds; `0` for never |
| `meanProcessingTime`, `maxProcessingTime`, `lastProcessingTime` | the mean, longest and most recent time a message took, in whole milliseconds |

**Gateway stats**, `GET /api/integration/stats`: `status` (`started`),
`uptime` and `uptimeMillis` (since the service became ready), `startedFlows`,
`startedSteps` (the steps of the started flows as written, without those an
interceptor adds), the sums of the counts of every installed flow,
`cpuLoadLastMinute`, `cpuLoadLast5Minutes`, `cpuLoadLast15Minutes`,
`memoryUsage` and `totalThreads`:

```json
{"status":"started","uptime":"32s","uptimeMillis":31504,"startedFlows":1,"startedSteps":4,"exchangesTotal":0,...,
 "cpuLoadLastMinute":0,"cpuLoadLast5Minutes":0,"cpuLoadLast15Minutes":0,"memoryUsage":28.38,"totalThreads":10}
```

**Envelope**, the answer of `status`, `isstarted`, the resets and the
collectors shim. Only when `Accept` is exactly `application/json` is it the
JSON below; otherwise it is the bare `message` as `text/plain`. `id` is always
`"1"`, `details` is `successful` below 400:

```json
{"id":"1","timestamp":"2026-12-04 16:45:34.348","status":200,"details":"successful","path":"/integration/flow/{flowId}/status","message":"started"}
```

## GatewayClient methods

Every method of `GatewayClient.java` of the Fluxygen backend, what it calls
and whether DIF serves it. `test/gateway` replays each of them.

| Method | Call | Token | DIF |
|---|---|---|---|
| `authenticate` | `GET /api/db/authenticate` | login | served |
| `install` | `POST /api/integration/flow/{id}/install` | yes | served |
| `uninstall` | `DELETE /api/integration/flow/{id}/uninstall` | yes | served |
| `flowInfo` | `GET /api/integration/flow/{id}/info` | yes | served |
| `flowStats` | `GET /api/integration/flow/{id}/stats` | yes | served |
| `suspend` | `GET /api/integration/flow/{id}/pause` | yes | served |
| `resume` | `GET /api/integration/flow/{id}/resume` | yes | served |
| `resetStats` | `POST /api/integration/flow/{id}/stats/reset` | yes | served |
| `resources` | `GET /api/integration/stats` | yes | served |
| `flowsStats` | `GET /api/integration/stats/flows` | no | served; needs `--gateway-public` |
| `installedFlows` | `GET /api/integration/list/flows` | no | served; needs `--gateway-public` |
| `addCollectors` | `POST /api/integration/collectors/add` | no | no-op shim; needs `--gateway-public` |
| `removeCollectors` | `DELETE /api/integration/collectors/remove` | no | no-op shim; needs `--gateway-public` |
| `validateTwoFactorCode` | `POST /api/authentication/validate` | no | not served (401) |
| `registerAuthenticator` | `GET /api/authentication/register` | yes | not served (404) |
| `removeAuthenticator` | `DELETE /api/authentication/remove` | yes | not served (404) |
| `sendEmail` | `POST /api/email/send` | no | not served (401) |
| `installedFlowsByEndpoint` | `GET /api/integration/list/flows/endpoint` | yes | not served (404) |
| `cachedInstalledFlows` | `GET /api/cache/installed-flows` | yes | not served (404) |
| `invalidateCache` | `DELETE /api/cache/invalidate` | yes | not served (404) |
| `errors` | `GET /api/integration/list/errors` | yes | not served (404) |
| `flowErrors` | `GET /api/integration/flow/{id}/errors` | yes | not served (404) |
| `errorDetails` | `GET /api/integration/flow/{id}/step/{step}/error` | yes | not served (404) |
| `validateXslt`, `validateFtp`, `validateRegex`, `validateExpressions`, `evaluateScript` | `POST /api/validation/{xslt,ftp,regex,expression,script}` | yes | not served (404) |
| `validateUrl`, `validateCertificate`, `validateCron`, `validateJdbc` | `GET /api/validation/{url,certificate,cron,jdbc}` | yes | not served (404) |
| `soapActions` | `POST /api/integration/list/soap/action` | yes | not served (404) |
| `catalogSchema` | `GET /api/integration/catalog/schema/{kind}/{name}` | yes | not served (404) |
| `oauth2TokenInfo` | `GET /api/oauth2token/info` | yes | not served (404) |

The two token-less calls that are not served answer 401 because no token
came, and 404 if someone lists them in `--gateway-public`; either way the app
treats them as failed. The app's `BrokerClient` (queues and message counts)
talks to the broker of `fluxygen.broker.hosts`, not to the gateway: DIF has
no broker API, so leave that setting pointing at a broker.

## Using it behind the Fluxygen app

1. **Point the app at DIF.** The backend reads the gateway of each
   environment from `fluxygen.gateway.hosts.<env>` (for example
   `fluxygen.gateway.hosts.test: http://dif-test:8088`). Every environment
   can have its own DIF, or a DIF and an Assimbly gateway can serve different
   environments.
2. **Open the app's four token-less calls.** The backend calls
   `stats/flows` (the flow overview, every minute), `list/flows` (the
   production flow limit) and the two collectors calls (around every install
   and uninstall) without a token, because the Assimbly gateway does not ask
   for one there. DIF closes them by default, since anyone who can reach the
   port could then list the flows and their counts. Without them the install
   fails (the app requires `collectors/remove` to answer 2xx or 404 before it
   installs), the flow overview shows the runtime as unavailable, and the
   production flow limit of a tenant is never reached. List exactly these
   four:

   ```sh
   --gateway-public "GET /api/integration/stats/flows" --gateway-public "GET /api/integration/list/flows" \
   --gateway-public "POST /api/integration/collectors/add" --gateway-public "DELETE /api/integration/collectors/remove"
   ```

3. **Give it the app's users.** The app logs in for each user with the
   user's email and the bcrypt digest of their password from `base.users`
   (`email`, `password_digest`). Export them into the users file, and again
   whenever users or passwords change (DIF picks up a changed file at the next
   login), for example with mongosh:

   ```sh
   mongosh "$MONGODB_URI/base" --quiet --eval 'print(EJSON.stringify({users: db.users.find(
     {}, {_id: 0, email: 1, passwordDigest: "$password_digest"}).toArray()}))' > users.json
   chmod 600 users.json
   ```

   Add `"disabled": true` to a user who must not reach the runtime. Use the
   field names of your own `base.users`; the result must be the strict shape
   of [the users file](#logins-and-tokens).

4. **Install, start, pause, resume, stop and read statistics** work as with
   the Assimbly gateway: the app starts a flow by installing it and stops it by
   uninstalling it, and `test/gateway` replays exactly what the backend sends
   for that and checks every field it reads.

### What does not work

What the app calls that DIF does not serve, most important first. With a DIF
gateway for an environment:

1. **Users with two-factor authentication cannot log in to the app** when the
   *last* environment of `fluxygen.gateway.hosts` is DIF: the app checks the
   code with the gateway (`validateTwoFactorCode`), gets no `true` and refuses
   the login as an invalid code. Turning two-factor off in the profile fails
   when the *first* environment is DIF (`removeAuthenticator`), and registering
   an authenticator fails for an environment on DIF.
2. **No activation or password-reset mails** when the *first* environment is
   DIF: the app sends mail through the gateway (`sendEmail`), which answers
   401, and the app only logs a warning.
3. **No flow logs and no tracing** for flows on DIF: the collectors are a
   no-op, so nothing reaches Elasticsearch, and the log and transaction views
   of those flows stay empty. DIF's own logs go to its stdout, one JSON
   object per record (see the README's service section): everything about a
   flow, the gateway's lines (`gateway flow call`, `install failed`, …) and
   those of the flow's steps alike, has the field `flow`, the flow id (it was
   `flow_id` before), and a record about a step the field `step`.
4. **The uniqueness check of inbound HTTP and AS2 endpoints** in the designer
   answers 404 (`installedFlowsByEndpoint`, relayed as it is).
5. **Disabling a tenant** (super admin) asks every environment for the
   tenant's installed flows (`installedFlowsByEndpoint`) and reads the 404
   body as JSON, so it either fails or does not see the tenant's flows on DIF.
6. **The runtime error pages** (`errors`, `flowErrors`, `errorDetails`)
   answer 404; failures are in DIF's log and on its monitoring listener
   (`/errors`).
7. **The designer's validators and lookups**: XSLT, FTP, regex, expression,
   script, URL, certificate, cron and JDBC validation, the component catalog
   schema, SOAP actions and OAuth2 token info answer 404.
8. **The gateway cache page** (super admin) answers 503.

## Differences from Assimbly

What a user of the API notices against the Assimbly gateway; each is
deliberate.

- **Reports.** A failed lifecycle call has `flow.status` `failed` and its
  failed steps `status` `error`. A restart reports event `start`. Flow reports,
  info, lists and stats are always JSON, whatever `Accept` asks; only the
  envelope follows `Accept`. There are no XML answers. A failed install
  installs nothing, so it lists only the steps known to have failed. Step ids
  are reported as written, not as their last part. `stepsLoaded` is not sent
  (Assimbly sends only `installed` too).
- **Install bodies** are read as JSON, XML, YAML or DIL text by what they
  hold, not by `Content-Type`.
- **Statistics.** DIF counts a message once per flow, not once per step, so
  `exchanges*` equal `transactions*`, and there are no per-step statistics
  (`IncludeSteps` adds nothing). A message an error route handled counts as
  completed, where Assimbly counts it as failed. A stopped flow keeps its
  counts and reads `stopped` (an Assimbly flow forgets them when it stops and
  reads `unconfigured`). `uptime` is `0` when a flow does not run, not
  `null`. `timeout` is the gateway's default stop timeout, 3000. The counts
  start at zero again when a flow is installed again and when the process
  restarts. `cpuLoad*` are always 0 (the Go standard library has no portable
  load average); `memoryUsage` is the heap in use as a percentage of the
  memory the Go runtime obtained from the operating system (Assimbly: used
  against maximum JVM heap); `totalThreads` is the number of goroutines.
  `camelId` and `camelVersion` are not sent.
- **Logins.** There is no `admin`/`admin` default: without
  `DIF_GATEWAY_PASSWORD` the headless login fails. The app login checks a
  users file, not MongoDB. Tokens die with the process unless
  `DIF_GATEWAY_SECRET` is set. No two-factor authentication.
- **Closed by default.** The four calls the app makes without a token need a
  token unless listed in `--gateway-public`.
- **Not served:** two-factor, e-mail, validation, catalog, runtime errors,
  cache, broker, SOAP action and OAuth2 token endpoints, the endpoint list of
  `list/flows/endpoint`, and collectors beyond the no-op shim (see
  [GatewayClient methods](#gatewayclient-methods)).
- **No TLS and no CORS** on the listener: put a proxy in front.
- **Flows of separate installs** are separate programs: a flowlink to a flow
  installed later waits on its queue until it is installed (a warning of the
  install), but a `service` call cannot reach a provider installed from
  another document: provider and caller must be installed in one document.
- **Stores.** A store whose configuration changes between two installs fails
  the install until the process restarts.

## Security notes

- **Plain HTTP.** The listener speaks HTTP, so tokens, the app's digests and
  flow documents (with the option values of their steps) cross the network as
  they are. Bind it to loopback or a private network, or put a proxy that
  terminates TLS in front; never publish it as it is.
- **A token is full control.** Every valid token may install any flow, and a
  flow can do whatever its steps can: call any host, read and write files,
  read environment variables. Run a gateway with `--sandbox` and grant what
  the flows need with `--allow-net`, `--allow-listen`, `--allow-fs-read`,
  `--allow-fs-write` and `--allow-env` (or `permissions` in the
  configuration): each install is checked against that policy before it is
  built and refused with a 400 report when it asks for more, and targets
  known only per message are checked when they are used. See
  [Capabilities and permissions](../README.md#capabilities-and-permissions).
- **Public calls** need no token: list only the four the app needs.
- **Bodies are capped** by `--max-bytes` (logins at 64 KiB), headers at
  16 KiB; a client gets 5 seconds to send its headers.
- **No default password**, and the secrets come only from the environment or
  `_FILE`s, never from flags or the configuration file. A random signing key
  per process is the default.
- **The log** has the user and the outcome of every login and lifecycle call,
  never a token, password, digest, `Authorization` header, request body or
  step uri.
- **Files.** The users file and the install directory hold secrets (digests;
  flow options); keep them private. The install directory is created 0700.

## Walkthrough

From the root of this repository, with `dif` built (`go build ./cmd/dif`)
and on the `PATH`. The users file has one user; use the email and digest of
a real app user, or the made-up ones below (the digest is not a real bcrypt
digest; DIF only compares it).

```sh
mkdir -p /tmp/dif-gateway
cat > /tmp/dif-gateway/users.json <<'EOF'
{"users":[{"email":"ops@example.com","passwordDigest":"$2a$12$exampleDigestOfTheAppUserxxxxxxxxxxxxxxxxxxxxxxxxxxxxx","disabled":false}]}
EOF
chmod 600 /tmp/dif-gateway/users.json
read -rs DIF_GATEWAY_PASSWORD && export DIF_GATEWAY_PASSWORD   # for the headless login
dif run --gateway-address 127.0.0.1:8088 --install-dir /tmp/dif-gateway/installed --gateway-users /tmp/dif-gateway/users.json \
  --gateway-public "GET /api/integration/stats/flows" --gateway-public "GET /api/integration/list/flows" \
  --gateway-public "POST /api/integration/collectors/add" --gateway-public "DELETE /api/integration/collectors/remove"
```

In another shell, log in as the app does and keep the token:

```sh
GW=http://127.0.0.1:8088
EMAIL=ops@example.com DIGEST='$2a$12$exampleDigestOfTheAppUserxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'
TOKEN=$(curl -s "$GW/api/db/authenticate" -H 'db: mongo' -H "Authorization: $(printf '%s' "$EMAIL:$DIGEST" | base64 -w0)")
curl -s "$GW/api/account" -H "Authorization: $TOKEN"
# {"login":"ops@example.com","authorities":["ROLE_USER"],"activated":true}
curl -s "$GW/api/db/authenticate" -H 'db: mongo' -H "Authorization: $(printf '%s' "$EMAIL:wrong" | base64 -w0)"
# Invalid authentication                                  (401)
```

Install the timer flow as the app does: collectors first, then the install
with `Accept: application/json` and a `timeout`:

```sh
curl -s -X POST "$GW/api/integration/collectors/add" -H 'Content-Type: application/json' -d '[]'
# collectors are not supported; ignored
curl -s -X POST "$GW/api/integration/flow/timer/install" -H "Authorization: $TOKEN" \
  -H 'Content-Type: application/json' -H 'Accept: application/json' -H 'timeout: 5000' --data-binary @testdata/timer.json
# {"flow":{"id":"timer","name":"timer","event":"start","time":"20 milliseconds","message":"Started flow successfully",
#  "status":"success","installed":{"total":5,"success":5,"failed":0},"steps":[{"id":"timer-source","uri":"timer:tick",...}]}}
curl -s "$GW/api/integration/flow/timer/info" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","name":"timer","isRunning":true,"status":"started","uptime":"0s"}}
curl -s "$GW/api/integration/flow/timer/status" -H "Authorization: $TOKEN"
# started
curl -s "$GW/api/integration/flow/timer/status" -H "Authorization: $TOKEN" -H 'Accept: application/json'
# {"id":"1","timestamp":"2026-12-04 16:45:34.348","status":200,"details":"successful","path":"/integration/flow/{flowId}/status","message":"started"}
```

The timer ticks every 5 seconds. Read its statistics as the app does, pause
and resume it, and reset its counts:

```sh
curl -s "$GW/api/integration/flow/timer/stats" -H "Authorization: $TOKEN" -H 'FullStats: true' -H 'filter: _throttling'
# {"flow":{"id":"timer","exchangesTotal":1,"exchangesCompleted":1,...,"status":"started","timeout":3000,"uptime":"7s",...}}
curl -s "$GW/api/integration/flow/timer/pause" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","name":"timer","event":"pause","time":"0 milliseconds","message":"Paused flow successfully","status":"success"}}
curl -s "$GW/api/integration/flow/timer/info" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","name":"timer","isRunning":false,"status":"suspended","uptime":"7s"}}
curl -s "$GW/api/integration/flow/timer/resume" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","name":"timer","event":"resume","time":"0 milliseconds","message":"Resumed flow successfully","status":"success"}}
curl -s -X POST "$GW/api/integration/flow/timer/stats/reset" -H "Authorization: $TOKEN" -H 'Content-Type: application/json' -d '{}'
# success
curl -s "$GW/api/integration/stats" -H "Authorization: $TOKEN"
# {"status":"started","uptime":"32s",...,"startedFlows":1,"startedSteps":4,...,"memoryUsage":28.38,"totalThreads":10}
```

The flow overview and the flow list without a token, as the app reads them;
any other call without one is refused:

```sh
curl -s "$GW/api/integration/stats/flows"
# [{"flow":{"id":"timer","exchangesTotal":0,...,"status":"started","timeout":3000,"uptime":"7s",...}}]
curl -s "$GW/api/integration/list/flows"
# [{"id":"timer"}]
curl -s "$GW/api/integration/stats"
# authentication required                                 (401)
```

Stop the service (Ctrl+C) and start it again with the same command. The
flow is back, started, and the old token is refused, so log in again:

```sh
curl -s "$GW/api/integration/list/flows"
# [{"id":"timer"}]
curl -s "$GW/api/integration/flow/timer/info" -H "Authorization: $TOKEN"
# authentication required                                 (401)
TOKEN=$(curl -s "$GW/api/db/authenticate" -H 'db: mongo' -H "Authorization: $(printf '%s' "$EMAIL:$DIGEST" | base64 -w0)")
curl -s "$GW/api/integration/flow/timer/info" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","name":"timer","isRunning":true,"status":"started","uptime":"15s"}}
```

Uninstall it as the app does (`timeout: 1` is the app's forced shutdown) and
remove its collectors:

```sh
curl -s -X DELETE "$GW/api/integration/flow/timer/uninstall" -H "Authorization: $TOKEN" -H 'timeout: 1'
# {"flow":{"id":"timer","name":"timer","event":"stop","time":"2 milliseconds","message":"Stopped flow successfully","status":"success"}}
curl -s -X DELETE "$GW/api/integration/collectors/remove" -H 'Content-Type: application/json' -d '[]'
# collectors are not supported; ignored
curl -s "$GW/api/integration/flow/timer/info" -H "Authorization: $TOKEN"
# {"flow":{"id":"timer","isRunning":false,"status":"unconfigured"}}
curl -s "$GW/api/integration/list/flows"
# []
```

The headless login, for scripts, takes the password of `DIF_GATEWAY_PASSWORD`
and answers a token that can be sent with `Bearer `:

```sh
curl -s -X POST "$GW/api/authenticate" -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"...","rememberMe":false}'
# {"id_token":"eyJ..."}
```
