# Integration Language Design 6.2: stage 5 of the order flow

The running example of chapter 6.2 (`docs/book/part6/6.2-camel-as-a-language.md`),
continuing the four stages of `testdata/book/6.1`.

- `orders-5/orders.dil`: the orders flow, scoped headers, `return(detach: true)`,
  a typed `connection`, a `catch` at the charge and an `on error` fallback; the
  subscribers `ledger`, `failed-charges` and `dead-orders`; and `audit`, which
  listens to the runtime's `exchange.handled` events.
- `orders-5/service.json`: serves the queue `orders` and the topic
  `failed-charges` over STOMP on 127.0.0.1:61613.
- `orders-5/stomp_demo.py`: a STOMP client with only Python's standard library.

```
dif test testdata/book/6.2/orders-5/orders.dil
dif validate testdata/book/6.2/orders-5/orders.dil --sandbox
dif run --config testdata/book/6.2/orders-5/service.json   # needs DIF_STOMP_PASSWORD
python testdata/book/6.2/orders-5/stomp_demo.py            # in a second terminal, same variable
```

`payments.example` does not exist, so in a run every charge fails and ends on
the topic `failed-charges`; the tests mock it.
