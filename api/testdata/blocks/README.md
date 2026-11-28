# A step assembled from blocks

A processor can be more than one action. `library.dil` declares the processor
`intake-order` with `steps`: three actions in a row that check an order, stamp
the channel it came in on and shape it into a confirmation. `orders.dil` imports
the library and calls the processor as **one** step, `intake`, with one `catch`.
`orders_test.dil` tests the flow.

- `library.dil`: the resources, formats, the map and the processor. What the
  steps of the processor refer to (`ref:OrderInSchema`, `mapper:ConfirmOrder`) is
  that of this file, whoever calls the processor.
- `orders.dil`: the flow `web-orders`, which calls `processor:lib:intake-order`.
- `orders_test.dil`: five tests, among them a mock of the whole block and a mock
  of one of its steps.

DIF expands the call into the steps of the processor. Their ids are the id of
the call, a slash and the id of the step: `intake/check`, `intake/stamp` and
`intake/shape`. The trail, the trace, the error registry and the logs show those.

From the repository root:

```sh
go run ./cmd/dif validate api/testdata/blocks/orders.dil
go run ./cmd/dif describe api/testdata/blocks/orders.dil
go run ./cmd/dif test api/testdata/blocks
go run ./cmd/dif trace api/testdata/blocks/orders.dil
go run ./cmd/dif trace api/testdata/blocks/orders.dil --body '{"sku":"BOOK-1"}'
go run ./cmd/dif debug api/testdata/blocks/orders.dil --break intake
```

The first trace shows the three steps of the block and the step after it:

```text
#   STEP           KIND     URI             TIME   DIFF
1   intake/check   action   jsonvalidator    0ms   (no changes)
2   intake/stamp   action   setheader        0ms   +X-Channel="web"
3   intake/shape   action   mapper           0ms   body: ...
4   enqueue        sink     queue:orders     0ms   (no changes)
```

The second sends an order without a quantity. `intake/check` fails; the `catch`
of `intake` tries that step twice more and then parks the order (`park`). Only
the failing step is tried again: a step of the block that already ran is not
run again, and what it did is not undone.

In a test, a mock of `intake` stands for the whole block and a mock of
`intake/shape` for that step alone; `trailContains: ["intake"]` is met by any
step of the block. In the debugger, a breakpoint at `intake` pauses before each
of its steps.

See [Reusable actions](../../../docs/functions-language.md#reusable-actions).
