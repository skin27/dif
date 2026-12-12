# Integration Language Design 6.1: the running example

The example of chapter 6.1 of [Integration Language
Design](https://raymondmeester.medium.com/integration-language-design-da4cf51a05c0),
*Message-oriented programming in DIF*: one `orders` flow that grows in four
stages, each a complete program. Compare two stages to see what the next
concept adds.

| Stage | File | Concept (book chapter) |
|---|---|---|
| 1 | `orders-1.dil` | The message: body, headers, identity, mutation (1.1) |
| 2 | `orders-2.dil` | Decoupling with a topic; one-way and request-reply (1.1, 1.2) |
| 3 | `orders-3.dil` | A processor (`validate`) and a pattern (Content-Based Router) (1.2) |
| 4 | `orders-4/` | Language constructs: format, function, mapper, processor, service, imports (1.3) |

From the repository root, with `dif` built (`go build -o dif.exe ./cmd/dif`):

```text
dif trace testdata/book/6.1/orders-1.dil
dif test testdata/book/6.1/orders-3.dil
dif diagram testdata/book/6.1/orders-4/orders.dil --level flow
dif
> run testdata/book/6.1/orders-2.dil
> request orders
> log crm
> exit
```

Every stage defines the flow `orders`, so load one stage at a time. The files
with a `test` declaration are run by `go test ./test/api` (`TestBookExamples`).
