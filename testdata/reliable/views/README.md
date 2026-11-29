# Declarative Materialized Views Example

This example demonstrates a crash-safe, declarative materialized view (`view customer-totals`) projecting completed orders from `orders/charge` without modifying `orders.dil`.

## Run the service

```sh
go run ./cmd/dif run --config testdata/reliable/views/service.json
```

Stop it with Ctrl+C after a second, then query the persisted durable view offline:

```sh
go run ./cmd/dif view --config testdata/reliable/views/service.json
go run ./cmd/dif view customer-totals --config testdata/reliable/views/service.json --sort -total
go run ./cmd/dif view customer-totals --config testdata/reliable/views/service.json --where "total>=50" --sort -total --limit 5
go run ./cmd/dif view customer-totals --config testdata/reliable/views/service.json --key alice
```

## Ad-hoc offline materialization from history

Materialize any `.dil` view declaration directly against a recorded history directory:

```sh
go run ./cmd/dif view customer-totals --dir data/channels/views-example --file testdata/reliable/views/views.dil --sort -total
```

## Query a live running service

Start the service with `DIF_REPLAY_TOKEN` set, then query via `--address`:

```sh
DIF_REPLAY_TOKEN=dev-token go run ./cmd/dif run --config testdata/reliable/views/service.json
DIF_REPLAY_TOKEN=dev-token go run ./cmd/dif view customer-totals --address 127.0.0.1:9090 --where "total>=50" --sort -total
```
