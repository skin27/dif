# Durable orders with backpressure

From the repository root:

```text
go run ./cmd/dif validate --config testdata/reliable/service.json
go run ./cmd/dif run --config testdata/reliable/service.json
```

The timer sends five orders into a durable queue with space for two waiting
messages. The slower consumer forces the producer to wait for admission, up to
five seconds. Each order's processing is guarded by its `orderId`.

After the five messages finish, stop the service with Ctrl+C. Run it again:
the timer generates the same five business identifiers, and the persisted
idempotency keys suppress the logging branch for 24 hours. The service stays
running until stopped, even after its timer completes.

State lives in `data/channels/reliable-example`, which is ignored by Git. Only
one process can use that directory. Use a different `channels.directory` for a
fresh demonstration. Unacknowledged messages recover after a process crash;
external effects may repeat if the process fails before local completion.

`orders.DLQ` is created as a durable queue automatically. The example does not
consume dead letters; they remain stored. Add a queue-source flow for that name
when ready to process them. Topics remain in memory but can use the same
`overflow` and `enqueueTimeout` producer options and per-topic capacity.

To inspect channel counts, add `--monitor-address 127.0.0.1:9090` and read
`/status` or `/metrics`. Monitoring never includes message bodies or idempotency
keys. Use a private monitoring endpoint in deployments.

## Served channels

`stomp-service.json` serves the durable queue `incoming`, its dead-letter
queue and the topic `audit` to STOMP 1.2 clients on `127.0.0.1:61613`. The
flow `stomp-relay.json` takes each message from `incoming`, adds the header
`relayedBy: dif` and publishes it on `audit`. The passcode of the login
`orders-app` comes from the environment; choose your own:

```text
export DIF_STOMP_PASSWORD=choose-a-passcode
go run ./cmd/dif validate --config testdata/reliable/stomp-service.json
go run ./cmd/dif run --config testdata/reliable/stomp-service.json
```

Any STOMP 1.2 client over TCP works. Without one, frames can be typed with a
raw TCP tool such as `ncat`; every frame ends with a NUL byte (`\0` below).
Subscribe to the topic in one terminal:

```sh
(printf 'CONNECT\naccept-version:1.2\nhost:dif\nlogin:orders-app\npasscode:%s\n\n\0' "$DIF_STOMP_PASSWORD"
 printf 'SUBSCRIBE\nid:audit\ndestination:/topic/audit\n\n\0'; sleep 60) | ncat 127.0.0.1 61613
```

and send to the queue in another:

```sh
(printf 'CONNECT\naccept-version:1.2\nhost:dif\nlogin:orders-app\npasscode:%s\n\n\0' "$DIF_STOMP_PASSWORD"
 printf 'SEND\ndestination:/queue/incoming\ncontent-type:text/plain\norderId:42\nreceipt:sent\n\nhello\0'
 printf 'DISCONNECT\nreceipt:bye\n\n\0'; sleep 1) | ncat 127.0.0.1 61613
```

The sender gets a `RECEIPT` once the message is journaled; the subscriber gets
a `MESSAGE` with the body `hello` and the headers `orderId:42` and
`relayedBy:dif`. Subscribing to `/queue/incoming.DLQ` with `ack:client` shows
messages the flow failed three times. The listener only accepts loopback
connections here; to listen on other addresses add
`"tls": {"identity": "security/server-identity.p12"}` to the `stomp` block and
set `DIF_SERVER_IDENTITY_PASSWORD`.

## Durable stores

`stores-service.json` runs `visits.dil`, which declares two durable stores:
`visits`, with a counter, and `tenant.default`, the store of the default
tenant's variables.

```text
go run ./cmd/dif validate --config testdata/reliable/stores-service.json
go run ./cmd/dif run --config testdata/reliable/stores-service.json
```

The timer runs once: it reads the counter (0 the first time), adds one, puts
it back, sets the tenant variable `lastVisit` and logs `visit 1`. Stop the
service with Ctrl+C and run it again: it logs `visit 2`. The entries are in the
journal in `data/channels/stores-example`, which is ignored by Git; delete that
directory to start from 0. With `--monitor-address 127.0.0.1:9090`, `/status`
lists both stores with their key counts and `/metrics` has
`dif_store_keys{store="visits"}`.

Tenant variables in a durable store are written to the journal as they are: an
access token that an `oauth2token` step keeps there is on disk in that
directory.

## Message history

`history-service.json` runs `history.dil` with a `history` block in its
channel configuration: every step of every message is recorded as a state
transition in `data/channels/history-example/history`. Four orders arrive; the
third is refused by the step `charge` and fails.

```text
go run ./cmd/dif validate --config testdata/reliable/history-service.json
go run ./cmd/dif run --config testdata/reliable/history-service.json
```

Stop the service with Ctrl+C when the four orders are through (or leave it
running: `dif history` reads beside it). Then look at what happened:

```text
go run ./cmd/dif history --config testdata/reliable/history-service.json
go run ./cmd/dif history --config testdata/reliable/history-service.json --status failed
go run ./cmd/dif history <message-id> --config testdata/reliable/history-service.json
go run ./cmd/dif history <message-id> --config testdata/reliable/history-service.json --at enrich
go run ./cmd/dif history --config testdata/reliable/history-service.json --where orderId=order-2
```

The first lists the four exchanges, the second finds the order that failed.
With its message id, the third shows its steps and what each changed, and the
fourth the order as it left the step `enrich`:

```text
message e2f56c1755bc9b1e5e78bcdbcd435d0e   flow history-orders v1   FAILED at charge   2026-11-29
02:34:20.408   received          in         snapshot (body 1 B, 2 headers)
02:34:20.408   completed         key        set orderId = "order-3"
02:34:20.408   completed         validate   set status = "validated"
02:34:20.408   completed         enrich     set body (1 B -> 28 B)
02:34:20.408   failed            charge     validation failed: ${header.orderId} != 'order-3'
02:34:20.408   exchange.failed   charge     in under 1ms
```

Every run adds four orders to the history; it is kept for a week
(`"retention": 604800000`) or until it is 1 GiB. The history holds the bodies
and headers of the messages: see "Message history" in the main README for what
that means, and for `/history` on the monitoring address.

## Replay and resume

`replay-service.json` runs `replay-orders.dil`: three orders go through a
durable queue into the flow `replay-orders`, which charges an order (it counts
the charges per order in the durable store `charges`), approves it and
archives it. No order carries the header `approved`, so every order fails at
`approve`, after it was charged. The service has a message history and takes
replays, with a token you choose:

```text
export DIF_REPLAY_TOKEN=choose-a-token        # PowerShell: $env:DIF_REPLAY_TOKEN = "choose-a-token"
go run ./cmd/dif validate --config testdata/reliable/replay-service.json
go run ./cmd/dif run --config testdata/reliable/replay-service.json --log-format text
```

The queue delivers a failed order twice (`"maxDeliveries": 2`) and then moves
it to `orders.DLQ`. The flow says `resume: true`, so the second delivery does
not start at the first step again: it continues after `charge`, and fails at
`approve` once more.

```text
level=INFO msg="replay enabled on the monitoring listener"
level=INFO msg="service ready" flows=2
level=ERROR msg="message failed" flow_id=replay-orders step_id=approve trace_id=5ae36752837dd226b4aa0a3c31a6657b
level=INFO msg="message 0c2b6bf32dc47888481dd3771680b698: delivery 2 resumes after step charge" flow_id=replay-orders
level=ERROR msg="message failed" flow_id=replay-orders step_id=approve trace_id=5ae36752837dd226b4aa0a3c31a6657b
```

In a second terminal, with the same token in the environment, look at what a
replay would do, with the header that was missing set:

```text
export DIF_REPLAY_TOKEN=choose-a-token        # PowerShell: $env:DIF_REPLAY_TOKEN = "choose-a-token"
go run ./cmd/dif replay --address 127.0.0.1:9090 --flow replay-orders --status failed --step approve --set approved=yes --dry-run
```

```text
MESSAGE-ID                         FAILED-AT   TIME                  ENTERS       NOTE
──────────────────────────────────────────────────────────────────────────────────────
0c2b6bf32dc47888481dd3771680b698   approve     2026-11-29 03:58:00   at approve
87fbb2da6e3f5dd3de4ddc6f69047a68   approve     2026-11-29 03:58:00   at approve
1d5f3abb0058092a88939d2489b8a0c6   approve     2026-11-29 03:58:00   at approve
3 messages would be replayed (dry run)
```

Each order would enter the flow at `approve`, with the message as it was
before that step. Run the same command without `--dry-run`:

```text
3 replayed: 3 completed
```

The service log has the three orders as `archive` logged them, each with
`approved=yes` and `charges=1`: an order was charged once, in its first
delivery, although the queue delivered it twice and it was replayed after
that. Its history shows the three executions under one message id:

```text
go run ./cmd/dif history <message-id> --config testdata/reliable/replay-service.json
```

```text
message 0c2b6bf32dc47888481dd3771680b698   flow replay-orders v1   FAILED at approve   2026-11-29
03:57:59.617   received          in        snapshot (body 1 B, 3 headers)
03:57:59.617   completed         charged   set charges = "0"
03:57:59.617   completed         count     set charges = "1"
03:57:59.617   completed         charge
03:57:59.618   failed            approve   validation failed: ${header.approved} == 'yes'
03:57:59.617   exchange.failed   approve   in 2ms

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

(Before those it shows the execution of the flow `replay-intake`, which put
the order in the queue.) Replaying again finds nothing left to do: `No
messages to replay.`, and `dif replay <message-id> --address 127.0.0.1:9090`
says that the message was replayed already. To replay one order from another
step, name the step:

```text
go run ./cmd/dif replay <message-id> --address 127.0.0.1:9090 --flow replay-orders --from charged --force --set approved=yes
```

That order enters at `charged`, with the message as it was before that step in
its first delivery, and is charged a second time: `archive` logs it with
`charges=2`. `--force` is needed because its last execution completed,
`--flow` because the message was in two flows, and `--set` because the message
of that early state does not have the header yet.

Without `DIF_REPLAY_TOKEN` the service has no `/replay` at all (the command
says so), and the monitoring listener is read-only. The three dead letters
stay in `orders.DLQ`: a replay continues a message from the history and does
not take it out of a queue. State lives in `data/channels/replay-example`;
every run of the service adds three orders, so delete that directory for a
fresh demonstration.

## Subscriptions

[subscriptions/](subscriptions/README.md) has a flow of orders and three
flows that subscribe to its steps, without the orders flow knowing: an audit
trail with a position of its own in the message history, live alerts for the
orders that fail, and a view of the totals per customer that is deployed in a
second run and still covers the orders of the first; see
[Subscriptions](../../README.md#subscriptions).

```text
go run ./cmd/dif run --config testdata/reliable/subscriptions/service.json
go run ./cmd/dif run --config testdata/reliable/subscriptions/service-with-view.json
```

## Permissions

`permissions.json` runs the example flow `testdata/examples/permissions.json`
(a file source on `inbox`, an https call to `api.example.com` and a file sink on
`outbox`) under a policy that grants exactly what it can touch; see
[Capabilities and permissions](../../README.md#capabilities-and-permissions):

```text
go run ./cmd/dif describe testdata/examples/permissions.json
go run ./cmd/dif validate testdata/examples/permissions.json --sandbox
go run ./cmd/dif validate testdata/examples/permissions.json --allow-net api.example.com:443 --allow-fs-read inbox
go run ./cmd/dif validate --config testdata/reliable/permissions.json
```

The first validation reports four `not-permitted` errors, the second the two
writes it does not grant, the third none. `run` instead of `validate` refuses to
start with the same messages, or starts.
