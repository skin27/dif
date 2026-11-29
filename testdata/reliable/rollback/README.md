# Graph Transactions & Compensating Rollback Example

This example demonstrates declarative `compensate` routes, automatic `store` undo (`compensate: true`), immutable rollback history transitions, and manual `dif rollback`.

## Run the service

Set a replay/rollback token and start the foreground service:

```sh
DIF_REPLAY_TOKEN=dev-token go run ./cmd/dif run --config testdata/reliable/rollback/service.json
```

## Inspect automatic rollback in message history

When a request fails at `ship` (`allowShip != "yes"`), the engine walks completed compensable steps in strict reverse order:

1. `undo-charge` runs with the exact post-`charge` state (including `chargeId`).
2. `undo-reserve` runs with the exact post-`reserve` state (including `reservationId`).
3. `reserve-local` automatically restores the prior value (or removes the key) in `store:inventory`.

Inspect the resulting timeline:

```sh
go run ./cmd/dif history --config testdata/reliable/rollback/service.json
go run ./cmd/dif history <message-id> --config testdata/reliable/rollback/service.json
```

## Trigger manual or partial rollback

To unwind a completed order back to `reserve` (compensating `charge` while leaving `reserve` intact):

```sh
DIF_REPLAY_TOKEN=dev-token go run ./cmd/dif rollback <message-id> --to reserve --force --dry-run --address 127.0.0.1:9090
DIF_REPLAY_TOKEN=dev-token go run ./cmd/dif rollback <message-id> --to reserve --force --address 127.0.0.1:9090
```
