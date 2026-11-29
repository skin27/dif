# Subscriptions: a view that is deployed later

Every step of a flow is a stream. `orders.dil` takes orders, enriches,
charges and archives them, and knows nothing of the three flows beside it:

| Flow | Subscribes to | Mode | What it does |
|---|---|---|---|
| `audit.dil` | `orders/enrich` | named, from the beginning | writes every order once to `audit.log` |
| `charge-alerts.dil` | `orders/charge`, `status: "failed"` | live | logs an alert for every order that was not charged |
| `customer-totals.dil` | `orders/charge` | named, from the beginning | keeps the total charged per customer in a durable store |

Each start of the service brings four orders: for alice (30), bob (20), carol
(990, which `charge` refuses) and alice again (50).

```mermaid
flowchart LR
  f_orders(["orders"])
  f_audit[["audit"]]
  f_charge_alerts[["charge-alerts"]]
  f_customer_totals[["customer-totals"]]
  f_orders -.->|"subscribe enrich"| f_audit
  f_orders -.->|"subscribe charge (failed)"| f_charge_alerts
  f_orders -.->|"subscribe charge"| f_customer_totals
```

(`go run ./cmd/dif diagram --level flow testdata/reliable/subscriptions/*.dil`
draws it; without `--level flow` the links start at the steps.)

## Run 1: the orders, their audit trail and the alerts

From the repository root:

```text
go run ./cmd/dif validate --config testdata/reliable/subscriptions/service.json
go run ./cmd/dif run --config testdata/reliable/subscriptions/service.json --log-format text
```

The log shows the four orders, and the alert for the one that failed:

```text
msg="step archive: ... body=order-1: alice orders for 30" flow_id=orders
msg="step archive: ... body=order-2: bob orders for 20" flow_id=orders
msg="message failed" flow_id=orders step_id=charge
msg="step alert: ... body=ALERT order-3 of carol was not charged: validation failed: ${header.amount} < 500" flow_id=charge-alerts
msg="step archive: ... body=order-4: alice orders for 50" flow_id=orders
```

`data/channels/subscriptions-example-out/audit.log` has every order as it
left `enrich`, the one that was refused later too:

```text
order-1 alice 30
order-2 bob 20
order-3 carol 990
order-4 alice 50
```

`http://127.0.0.1:9090/status` lists the subscriptions that run under
`subscriptions`: the live one with what it delivered and dropped, the named
one with its position in the history. Stop the service with Ctrl+C.

## Run 2: the view is deployed

`service-with-view.json` is the same service with one file more,
`customer-totals.dil`. Nothing else changed, `orders.dil` least of all.

```text
go run ./cmd/dif run --config testdata/reliable/subscriptions/service-with-view.json --log-format text
```

The view starts at the oldest order the message history retains, so it first
adds up the orders that were charged during run 1, when it did not exist,
and then the four of this run as they are charged:

```text
msg="step updated: ... body=alice was charged 30 in total, up to order-1" flow_id=customer-totals
msg="step updated: ... body=bob was charged 20 in total, up to order-2" flow_id=customer-totals
msg="step updated: ... body=alice was charged 80 in total, up to order-4" flow_id=customer-totals
msg="step archive: ... body=order-5: alice orders for 30" flow_id=orders
msg="step updated: ... body=alice was charged 110 in total, up to order-5" flow_id=customer-totals
...
msg="step updated: ... body=alice was charged 160 in total, up to order-8" flow_id=customer-totals
```

The totals are in the durable store `totals` (`/status` shows its two keys
under `channels.stores`), and, to look at, in a file per customer:

```text
> cat data/channels/subscriptions-example-out/total-alice.txt
alice was charged 160 in total, up to order-8
> cat data/channels/subscriptions-example-out/total-bob.txt
bob was charged 40 in total, up to order-6
```

Carol has no total: her orders never left `charge`. The audit trail has the
eight orders of both runs, each once: `audit` continued at its saved position
and did not read the first four again.

Run it a third time: the view adds only the new orders (alice 240, bob 60).

## What to take from it

- `orders.dil` is not written for its subscribers and does not change when
  one is added. The step ids `enrich` and `charge` are its interface: rename
  one and `dif validate` reports `subscribe-unknown-step` for the flows that
  subscribe to it, with the id that was probably meant.
- A subscription with a **name** has a position of its own in the message
  history (kept in the durable store `dif.subscriptions`, by name). It
  delivers at least once, in the order of the history, one message at a
  time. After a crash the orders since its last saved position come again,
  under the same `Message-Id`: that is why `audit` has an `idempotent` step,
  whose key is the `Message-Id`. `customer-totals` has none: after a crash
  it could add an order twice. Stopped with Ctrl+C, neither repeats anything.
- A subscription **without** a name and `from` is live: `charge-alerts` sees
  what fails while it runs and needs no history. What fails while it is
  stopped, it never sees.
- The view covers what the history **retains** (`channels.history` in the
  configuration: seven days here). A view that must cover more is built
  before the history drops it, and keeps its own state, as this one does.
- `dif history --dir data/channels/subscriptions-example --correlation <id>`
  shows an order and what the subscribers made of it: the first state of a
  subscriber's execution has the state the order left the step in as its
  parent.

State lives in `data/channels/subscriptions-example` and
`data/channels/subscriptions-example-out`, which Git ignores; delete both for
a fresh demonstration.
