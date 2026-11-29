# DIL text: the `.dil` language

DIL JSON is a serialization: it is converted from XML, and connects steps by
link ids that are matched by hand (`testdata/hello.json` takes 80 lines for a
source, an action and a sink). DIL text is a language with a grammar of its own
for the same model. A `.dil` file is parsed to an AST, and the AST is *lowered*
to DIL JSON; from there DIF validates, describes, builds and runs it exactly as
it does DIL JSON. The engine and the flow model know nothing of the text.

```text
# hello.json as DIL text
message hello {
  body: "HELLO WORLD"
  header greeting: "hello"
}

flow hello(name: "hello") {
  message:hello as hello-source
    -> passthrough as hello-action
    -> passthrough as hello-sink

  on error as hello-error
}
```

`dif convert` turns one representation into the other (see [Tools](#tools)).
The examples are [`testdata/hello.dil`](../testdata/hello.dil) and the program
in [`api/testdata/dil/`](../api/testdata/dil/README.md), the service contracts
example written as text.

## Files and loading

- A file whose name ends in `.dil` is DIL text, `.yaml`/`.yml` is DIL YAML, and
  `.xml` is DIL XML, wherever DIF reads a document: the shell (`load`, `run`,
  `validate`, `describe`), `dif run` and `dif validate` (`--file`, `--dir`,
  positional files), the Go API (`api.Load`, `api.Inspect`, `Runtime.Load`,
  `api.LoadProgram`, `api.InspectProgram`, `api.PrepareProgram`), MCP tools,
  and imports.
- Any other document, such as bytes that come without a file name
  (`api.LoadBytes`, `api.InspectBytes`, `--url`, a `ProgramSource` without a
  `Path`, or inline MCP `source`), is recognised from its content: `{` is JSON,
  `<` is XML, `---`/`%YAML`/`dil:` (after optional `#` comments) is YAML, and
  other `#`/word-prefixed non-JSON input is DIL text.
- A file name without an extension still means `.json` (`run hello` runs
  `hello.json`); write `.dil`, `.yaml`, `.yml`, or `.xml` for the other
  representations. `--dir` takes the visible `*.json`, `*.dil`, `*.yaml`,
  `*.yml`, and `*.xml` files of a directory.
- Imports may name `.dil`, `.json`, `.yaml`, `.yml`, or `.xml` files; one
  program can mix them freely.
- In JSON, YAML, and XML, linear flows without routers may omit explicit
  `links` on all non-error steps (and optionally omit step `id` and `type`);
  DIF wires them sequentially (`source -> action* -> sink`). XML also supports
  a standalone `<flow>...</flow>` root shorthand (with `<steps>` or direct
  `<step>` children) and attributes on `<integration>`, `<flow>`, `<step>`,
  `<link>`, `<header>`, `<import>`, `<message>`, and `<resource>`.
- The limits of a program (4 MiB a document, 64 MiB in all by default) apply to
  the source document as read.

## Lexical structure

| Element | Form |
|---|---|
| Comment | `#` to the end of the line, anywhere but in a string |
| Word | Letters, digits and `_ - . : / @ + * ? = & % ~ ! $`. A word never ends with `:` (in `name: value` the colon separates, so `name:value` is a single word) and stops before `->` and `-[`. URIs such as `service:orders:PlaceOrder`, `timer:tick` and `https://host:9002/path?a=1` are words. |
| String | `"..."` or `'...'`, on one line, with the escapes of JSON (`\" \\ \/ \b \f \n \r \t \uXXXX`) and `\'`. `${...}` is plain text. |
| Raw string | `` `...` `` spans lines and has no escapes; carriage returns are dropped, so CRLF files read the same. It cannot contain a backquote: use a quoted string. |
| Number | A word with the syntax of a JSON number, in a value position: `5`, `-1.5e3` |
| Punctuation | `->` `-[` `(` `)` `{` `}` `[` `]` `,` `:` |

Whitespace and line breaks only separate tokens. Commas between options, fields
and list elements are optional.

Keywords are words with a meaning in one position only: `import`, `as`,
`integration`, `flow`, `on error`, the declaration kinds, `header` (in a
message), `source`/`action`/`router`/`sink` (before a step), `catch` (right
after a step) and `_` (a branch without a rule). Anywhere else they are
ordinary words. A name that is not a word, or that would be taken for a
keyword, is written as a string: `"my flow"`, `"https://host/path#part"`,
`-> "sink"`.

## Grammar

In EBNF; `word` and `string` are the tokens above (a raw string is a string).

```ebnf
File         = { Import | Declaration | Integration | Flow } .
Import       = "import" Name "as" Name .
Declaration  = Kind [ Name ] "{" { ( Field | Header ) [ "," ] } "}" .
Kind         = "function" | "processor" | "interceptor" | "format" | "map"
             | "service" | "message" | "resource" | "connection" | "store"
             | "test" .
Header       = "header" Name ":" [ word ] string .        (* in a message only *)
Integration  = "integration" [ Name ] [ Params ] "{" { Flow } "}" .
Flow         = "flow" [ Name ] [ Params ] "{" { Chain | Handler } "}" .
                                                          (* at most one Chain *)
Handler      = "on" "error" [ Params ] [ "as" Name ] [ "{" Chain "}" ] .
Chain        = Step { Link Step } .            (* a Step with a Block ends it *)
Link         = "->" | "-[" Name "]" "->" .
Step         = [ StepType ] Name [ Params ] [ "as" Name ] { Catch | Compensate } [ Block ] .
StepType     = "source" | "action" | "router" | "sink" .
                                   (* only when a word or string follows *)
Catch        = "catch" [ Params ] [ "as" Name ] [ "{" [ Chain ] "}" ] .
                 (* not on a step of an error or compensate route; Params without errorStep;
                    the first "{" after catch is its route, "{}" none *)
Compensate   = "compensate" [ Params ] [ "as" Name ] "{" Chain "}" .
                 (* not on a step of an error or compensate route; Params: retry options only *)
Block        = "{" { Branch } "}" .
Branch       = ( "_" | Name ) [ [ word ] string ] Link Chain .
Params       = "(" { Field [ "," ] } ")" .
Field        = Name ":" Value .
Value        = string | number | "true" | "false" | "null" | List | Object .
List         = "[" { Value [ "," ] } "]" .
Object       = "{" { Field [ "," ] } "}" .
Name         = word | string .
```

Values are those of JSON; text is always quoted (`method: "post"`, not
`method: post`), so `1`, `"1"`, `true` and `"true"` stay apart.

## Lowering: what each construct becomes

The lowering writes `dil.imports`, `dil.core` and `dil.integrations`, every
collection as an array.

| Text | DIL JSON |
|---|---|
| `import "x.dil" as ns` | `dil.imports.import[]`: `{"path": "x.dil", "namespace": "ns"}` |
| `<kind> N { f: v ... }` | an object `{"name": "N", "f": v, ...}` in `dil.core.<kind>s.<kind>[]`, such as `dil.core.maps.map[]`; for a `connection`, `N` is its `"id"`. Without `N`, the fields alone (a `name` or `id` field then names it). |
| `header Name: "v"` in a message | `{"name": "Name", "value": "v"}` in the message's `headers.header[]`; `header Name: simple "${...}"` adds `"language": "simple"` |
| `integration I(f: v ...) { ... }` | `{"id": "I", "f": v, ..., "flows": {"flow": [...]}}` in `dil.integrations.integration[]`; its field `headers` is the default of its flows' `headers` option |
| `flow F(...)` outside an integration | a flow of one integration without fields, placed where the first such flow is written |
| `flow F(name: n, o: v ...)` | `{"id": "F", "name": n, "options": {"o": v, ...}, "steps": {"step": [...]}}`: `name` (and `id`) are the flow's own fields, every other parameter one of its `options` (`inputMessage`, `service`, `tenant`, `environment`, `version`, `concurrency`, `partitionBy`, `headers`, `history`, `resume`, `rollback`) |
| `uri(o: v ...) as S` | a step `{"id": "S", "type": ..., "uri": "uri", "options": {"o": v, ...}}` |
| `A -> B` | a link from `A` to `B`: an outbound link on `A` and an inbound link with the same generated id on `B` (`l1`, `l2`, ... per flow) |
| `A -[F]-> B` | the same link, with `"format": "F"` on the outbound link |
| `R { rule lang "expr" -> C ... }` | `R` gets one outbound link per branch, in the order written, with `rule`, `language`, `expression` and optional `format` (`-[F]->`) when not empty; each leads to the first step of its chain `C` |
| `on error(o: v ...) as E { C }` | a step `{"id": "E", "type": "error", "uri": "failedexchange", "options": {...}}` whose outbound link leads to the first step of the error route `C` |
| `S catch(o: v ...) as E { C }` | the same error step, with `"errorStep": "S"` (the id of the step, generated or not) before the options `o` |
| `S compensate(o: v ...) as K { C }` | a `"compensate": {"id": "K", "options": {...}, "link": "lN"}` object on step `S`, where `lN` is the inbound link of the first step of compensation chain `C` |

Steps are written in the order of the text: the chain from the source, each
step before the routes that follow it, then the catches of the steps in the
order of their steps, then each error handler of the flow; every handler comes
before its route. The order of error handlers is kept (the first that takes an
error is used), and catches come first.

### Step types

A step's type is inferred from where it stands:

1. the first step of a flow's chain is its **source**;
2. a step with a block of branches is a **router**;
3. the last step of a chain is a **sink**;
4. any other step is an **action**.

The first step of an error route is not a source: it is an action, router or
sink by rules 2 to 4. Write the type before the URI where the inference would
give another one, as the README's [Processors](../README.md#processors) allows:
a router processor in an action position (`-> action split as s { split xpath
"//item" -> ... }`), or a sink in the middle of a chain (`-> sink file(...) ->
log`). The printer writes the type whenever the inference would not give the
type of the JSON.

### Step ids

`as <id>` names a step. Without it, the lowering generates an id from the scheme
of the URI and a counter per flow: `setbody-1`, `setbody-2`, `service-1`,
`error-1` for an error handler, `catch-1` for a catch, skipping ids written in
the flow. Generated ids
are deterministic, but they change when steps are added before them: give an
id with `as` to every step that something refers to (error handlers with
`errorStep`, interceptors with `pointcut.steps`, flowlinks, logs you search,
and the steps another flow [subscribes](#subscriptions) to: there the id is
the interface of the flow).
`dif convert` always writes the ids.

A step that calls a processor with `steps` (`processor:<name>`) stands for
several steps. They get the id of the call, a slash and their own id in the
processor: the call `intake` becomes `intake/check`, `intake/stamp` and
`intake/shape`, or `intake/1`, `intake/2`, ... for steps without an id. Those
are the ids in the trail, in `trace`, `describe` and the error registry.
`errorStep: "intake"`, and a `catch` at the call, take a failure of any of them;
a diagnostic about one of them points at the call. A slash is still an ordinary
character of an id: a step you name `a/b` is not part of a step `a`. See
[A step of several steps](functions-language.md#a-step-of-several-steps).

### Routers and branches

```text
rest(method: "post", path: "/orders") as in
  -> content as by-type {
       when simple "${header.type} == 'rush'" -> queue:rush as rush
       otherwise -> queue:standard as standard
     }
```

A branch is the outbound link of a router and the chain it leads to. Its head
is the link's `rule`, then optionally its condition: a `language` word and an
`expression` string. `_` stands for no rule; it is how the continuation of a
`wiretap`, `enrich` or `split` and each route of a `recipient` list are
written:

| Branch head | rule | language | expression |
|---|---|---|---|
| `when simple "${x} > 1"` | `when` | `simple` | `${x} > 1` |
| `otherwise` | `otherwise` | | |
| `split "//item"` | `split` | | `//item` |
| `split xpath ""` | `split` | `xpath` | |
| `_ jsonpath "$.a"` | | `jsonpath` | `$.a` |
| `_` | | | |

The routes run in the order they are written, as in JSON. A router's block
ends its chain: what follows it is one of its branches, never `-> step` after
the closing brace. Flows are trees (every step has one inbound link and
branches never join), so nesting expresses every flow DIF builds.

### Typed link formats

Any link in a chain or router branch may declare the format of the body that
crosses it with `-[<format>]->`:

```text
flow orders {
  rest(method: "post", path: "/orders") as in
    -[OrderIn]-> content as by-type {
      when simple "${header.type} == 'rush'" -[json]-> queue:rush as rush
      otherwise -[common:OrderIn]-> queue:standard as standard
    }
}
```

`<format>` is either a built-in body family (`json`, `xml`, `csv`, `yaml`,
`text`, `binary`, case-insensitive) or a named `format` declared in
`dil.core.formats` (local, or qualified by a direct import namespace such as
`common:OrderIn`). In DIL JSON the field is `"format"` on the outbound link (or
the matching inbound link; if set on both, they must agree).

- **Static checks (`dif validate`):** when the body leaving a step is known to
  contradict the link's declared format, `validate` reports a
  `link-format-mismatch` error pointing at the format name. Along the link, the
  downstream message type is narrowed to the declared format, so steps after an
  opaque step still benefit from static checking.
- **Runtime enforcement:** before the message enters the next step, the engine
  validates the body against the built-in family or compiled `dil.core.formats`
  contract (including JSON Schema). A failure raises `*definition.ContractError`
  (`Kind: "link"`), which `catch` and `on error(errorClass: "*ContractError")`
  can handle.
- **Visibility:** `dif describe` and `dif diagram` display the declared format
  name on links without exposing option values or expressions, and `dif convert`
  round-trips `-[<format>]->` losslessly.

### Error handlers

```text
on error(errorClass: "*FaultError") as catch-fault {
  setbody(expression: "${header.error.body}", language: "simple")
    -> passthrough
}
on error(maximumRedeliveries: 3, redeliveryDelay: 500) as retry
```

A flow may have several; see the README's [Error handlers by
error](../README.md#error-handlers-by-error).

The handler of one step is written at the step, with `catch`, instead of
elsewhere in the flow with an `errorStep` to keep in step with its id:

```text
flow orders {
  rest(method: "post", path: "/orders") as in
    -> https:/charge(connection: "payments") as charge
         catch(maximumRedeliveries: 3, redeliveryDelay: 500) { queue:failed-charges }
    -> queue:orders

  on error as fallback { deadletter }
}
```

When `charge` fails it is tried again 3 times, and then the message goes to
`queue:failed-charges`; when any other step fails, `fallback` takes it. One
rule decides: **the catch at the step first, then the flow's handlers in the
order written.**

- A catch is syntax only. It is lowered to the error step of `on error`, with
  `errorStep` set to the id of its step (a generated one too) and placed before
  every handler of the flow; the example is the same JSON as
  `on error(errorStep: "charge", maximumRedeliveries: 3, redeliveryDelay: 500)`
  written first. Its id is given with `as`, or generated: `catch-1`, ...
- It takes the options of `on error` (`maximumRedeliveries`, `redeliveryDelay`,
  `backoffMultiplier`, `maximumRedeliveryDelay`, `handled`, and the match
  options `errorClass`, `errorUri` and `errorMessage`, which narrow it further),
  but not `errorStep`: setting it is a syntax error at the option.
- A step has at most one catch, written after its options and id. A router's
  catch comes before its branches and takes the failures of the router step
  itself, not of its branches: `content as r catch { log } { when ... }`. As
  the first `{` after `catch` is its route, a router whose catch has no route
  writes an empty one: `content as r catch(maximumRedeliveries: 2) {} { ... }`.
- A catch may stand on any step of the flow's tree, the source and the steps
  of branches included (a failure in a branch goes to the error route as any
  failure does). It may not stand on a step of an error route, of `on error` or
  of a catch: a failure in an error route fails the message and is never
  routed again, so such a catch would never run. A step id with `*` or `?`,
  which `errorStep` reads as a pattern, cannot have a catch: give the step
  another id with `as`.
- `catch` is a keyword only right after a step. Where a step starts it is a
  name, so a step named catch is written as before: `-> catch`, `-> sink catch`
  or `-> "catch"` (`-> catch catch { log }` is a step named catch with a
  catch). A branch rule named catch that follows a step is quoted, as the
  printer does: `"catch" -> ...`.
- The static checks see the error step: two catches never shadow each other,
  as they match different steps; an `on error` with the same `errorStep` after
  a catch is reported as `handler-shadowed`.

`dif convert` prints an error step of DIL JSON as the catch of its step when it
can be read back the same: its `errorStep` is exactly the id of one step of the
flow's tree (not of an error route, without `*` or `?`), and it is one of the
handlers at the start of the flow's list whose steps come in the order of the
text. Every other handler is printed as `on error`.

### Scoped headers

```text
integration shop(headers: "scoped") {
  flow relay {
    rest(method: "post", path: "/orders") as in
      -> https:/orders(connection: "erp", forwardHeaders: ["X-Request-Id"]) as erp
  }
}
```

The flow parameter `headers` is `"open"` (the default) or `"scoped"`; an
integration's `headers` field is the default of its flows, and a flow's own
parameter wins. In a scoped flow the `https` and `rest` actions do not send the
headers a wire source brought in unchanged (the caller's `Authorization`,
`Cookie`, ...), except those their `forwardHeaders` names, a list of header
names with `*` and `?` as wildcards (lowered as written; the step gets it as
comma-separated text). Any other value of `headers` is an `option-enum` error at
the parameter, or at the integration's field it comes from. See the README's
[Headers at the endpoint boundary](../README.md#headers-at-the-endpoint-boundary).

### Message history

```text
flow payments(history: true) { ... }
flow audit-log(history: false) { ... }
```

The flow parameter `history` is `true` or `false`: whether the messages of the
flow are recorded in the message history of the service that runs it. Without
it the service decides: with `"record": "all"` (the default) every flow is
recorded, with `"record": "marked"` only the flows that say `history: true`. A
service without a history records nothing, whatever a flow says. Any other
value is an `option-enum` error at the parameter. DIL XML has the value as
text (`<history>false</history>`). See the README's
[Message history](../README.md#message-history).

### Resume

```text
flow orders(resume: true) {
  queue:orders as in -> ... as charge -> ... as approve -> log as archive
}
```

The flow parameter `resume` is `true` or `false` (the default). A flow that
resumes does not start a message again at its first step when its source
delivers it a second time, as a durable queue does after a failure or a crash:
the message continues after the last step that completed in the delivery
before, with the message as that step left it. Only the steps before the
first router can be passed over.

The checkpoints are the message history, so the flow has to be recorded: a
service without a history, or one that keeps the flow out of it (`history:
false`, or `"record": "marked"` without `history: true`), refuses to load a
flow with `resume: true`. Loaded without a service (`dif test`, `dif trace`,
the shell) the option does nothing. Any other value is an `option-enum` error
at the parameter; DIL XML has the value as text (`<resume>true</resume>`). See
the README's [Replay and resume](../README.md#replay-and-resume) for what
resume guarantees and what it does not.

### Subscriptions

```text
flow watch         { subscribe:orders/enrich as in -> log(showBody: true) }
flow charge-alerts { subscribe:orders/charge(status: "failed") as in -> log }
flow totals        { subscribe:orders/charge(name: "totals", from: "beginning") as in -> ... }
```

A flow whose source is `subscribe:<flow>/<step>` gets every message that
leaves that step of the other flow, which is not written for it: the path of
the URI is the id of the flow, a slash, and the id of the step, cut at the
first slash, so the step may be one of a block (`subscribe:orders/intake/check`).
A flow id that holds a slash is given with the options instead:
`subscribe(flow: "a/b", step: "check")`. The id of the flow's source stands
for every message the flow receives.

`status` is `completed` (the default), `failed` or `any`. Without `name` and
`from` the subscription is live; `name: "..."` (letters, digits, `_`, `.`,
`-`) gives it a durable position in the message history, and `from:
"beginning"` starts it at the oldest message the history retains. Validation
reports `subscribe-invalid` for a target that names no step of another flow,
`subscribe-unknown-step` for a step the flow does not have (with the ids that
were probably meant), `subscribe-unknown-flow`, a warning, for a flow that is
not in the program, and, when it is given the service configuration,
`subscribe-no-history` for a subscription with a position in a service that
keeps no history for that flow. See the README's
[Subscriptions](../README.md#subscriptions).

### Materialized views

```text
view customer-totals {
  from: "orders/charge"
  durable: true
  key: "${header.customerId}"
  where: "${header.amount} > 0"
  fields: {
    orders:    { op: "count" }
    total:     { op: "sum",  value: "${header.amount}" }
    avgOrder:  { op: "avg",  value: "${header.amount}" }
    maxOrder:  { op: "max",  value: "${header.amount}" }
    lastOrder: { op: "last", value: "${header.orderId}" }
  }
}
```

A `view` declaration in `dil.core.views` turns any step of a flow into an
continuously updated, queryable table without modifying the source flow. `from`
names `<flow>/<step>` cut at the first slash (or set `flow` and `step`
separately when the flow id contains a slash). `status` is `completed` (the
default), `failed` or `any`; `start` is `beginning` (the default) or `latest`;
`durable` (`false` by default) persists rows and the history cursor atomically
in the channel journal so restarts never double-count. `key` is a required
Simple expression, `where` is an optional Simple boolean filter, `maxKeys`
bounds distinct keys (default `100000`), and `fields` maps field names (not
`key`) to reducers (`count`, `sum`, `avg`, `min`, `max`, `first`, `last`, `set`,
`latest`).

Flows read a view with the `view:<name>` action (`operation`: `get`, `list`, or
`query` with `where`, `sort`, `limit`), or directly inside Simple expressions as
`${view:<name>:<key>}` and `${view:<name>:<key>.<field>}` (or
`<namespace>:<name>` for an imported view). Validation reports `view-invalid`,
`view-unknown-step`, `view-unknown-flow` (warning), and `view-no-history`. See
the README's [Materialized views](../README.md#materialized-views).

### The exchange of an endpoint

```text
flow intake {
  rest(method: "post", path: "/orders", exchange: "one-way") as in
    -> queue:orders
}
```

Whether a sender waits for the reply is a parameter of the endpoint that has
the choice, `exchange: "one-way"` or `"request-reply"`, on the `https`, `rest`
and `flowlink` sources and the `flowlink` and `queue` steps. It is lowered as
written, as any option; the designer's `exchangePattern: "InOnly"` (or
`"InOut"`) means the same, and the two set to different exchanges are an
`option-enum` error at `exchange`. `dif catalog <step>` shows the exchanges a
step supports. The steps `setoneway` and `setrequestreply`, which change the
exchange in the middle of a flow, still work; `validate` notes them
(`exchange-step`), warns about a `return` whose reply nobody receives
(`reply-unused`) and about a request-reply `flowlink` into a flow whose source is
one-way (`exchange-mismatch`). See the README's [Exchange
patterns](../README.md#exchange-patterns).

### Declarations

Every `dil.core` kind has one generic form, `kind name { field: value ... }`,
which is lowered field by field: whatever a kind accepts in JSON can be written,
and DIF checks the fields as it checks JSON. Raw strings hold the multi-line
texts: JSON Schemas and templates in resources, `difmap/1` expressions in maps
([mapping language](mapping-language.md)) and function bodies ([functions
language](functions-language.md)). Embedded languages (simple, difmap/1,
xpath, jsonpath) are strings to the text syntax.

```text
resource OrderInSchema {
  content: `{
  "type": "object",
  "required": ["sku", "quantity"]
}`
}

format OrderIn { mediaType: "application/json", schemaRef: "OrderInSchema" }

map ConfirmOrder {
  input: "OrderIn"
  output: "OrderOut"
  language: "difmap/1"
  expression: `{
  orderId: "ORD-" ++ payload.sku,
  sku: payload.sku
}`
}

connection partnerSftp {
  type: "sftp"
  host: "sftp.partner.example"
  authentication: {username: "dif", password: "ENC(...)"}
}

store rates { durable: true, ttl: 3600000 }

processor text {
  parameters: [{name: "value", type: "string", default: "Hello"}]
  action: {uri: "setbody", options: {language: "constant", expression: {$param: "value"}}}
}

# A step of several steps: a flow calls it as one, processor:intake-order.
processor intake-order {
  parameters: [{name: "channel", type: "string", default: "web"}]
  steps: [
    {id: "check", uri: "jsonvalidator:ref:OrderInSchema"}
    {id: "stamp", uri: "setheader", options: {name: "X-Channel", value: {$param: "channel"}}}
    {id: "shape", uri: "mapper:ConfirmOrder"}
  ]
}

message ValidOrder {
  body: '{"sku":"BOOK-1","quantity":2}'
  header Idempotency-Key: "idem-100"
  header Sent: simple "${date:now:yyyy-MM-dd}"
}
```

A `store` is lowered to `dil.core.stores.store[]`: a named key-value store with
`durable` (default `false`), `ttl` (milliseconds an entry lives after it was
last put; `0`, the default, keeps it) and `maxKeys` (`0`: 100,000). Steps use it
as `store:rates` and expressions as `${store:rates:<key>}`; see the README's
[Stores](../README.md#stores).

A `processor` has one `action` or a list of `steps`. A flow uses either as one
step, `-> processor:intake-order(arguments: {channel: "web"}) as intake`; the
steps of a processor with `steps` become the steps `intake/check`,
`intake/stamp` and `intake/shape` of the flow. Neither form needs syntax of its
own. See [Reusable actions](functions-language.md#reusable-actions).

The only sugar is the `header` line of a message, for `headers.header[]`; a
message may instead have a `headers` field, not both.

## Errors

A syntax error names the file, line and column, and what was expected:

```text
orders.dil:12:5: expected '->' before the next step, 'on error' or '}' to end the flow, found a word
```

Errors never show the text of a string or a word, which may be a credential.

Errors found later, by DIF's validation of the lowered JSON, point into the
text too. The lowering keeps a source map (`CompileWithMap`): where each flow,
step and option was written, generated step ids and error handlers included.
`validate` reports every unknown step and every option that does not match its
step's schema, not only the first, and the static checks; each diagnostic has a
code, the file, line and column of what it is about (the option, else the name
of the step, its URI's scheme, else the flow) and, when there is one, a hint:

```text
$ dif validate --file orders.dil
orders.dil:2:8: error unknown-option: flow orders, step in: rest: unknown option methd
    2 |   rest(methd: "…", path: "…") as in
      |        ^^^^^
   hint: did you mean method?
orders.dil:3:8: error unknown-step: flow orders, step charge: no step named htps
    3 |     -> htps:/charge(connection: "…") as charge
      |        ^^^^
   hint: did you mean https?
orders.dil: invalid: 2 errors
Error: validation found 2 errors
```

The line under a diagnostic is masked: the contents of every string (quoted or
raw, on every line of a raw string), every word with `@` and every comment are
shown as `…`. A syntax error is shown the same way, with the code
`syntax-error`. `--output json` has the same diagnostics with `file`, `line`,
`col`, `length`, `option` and `hint`. Messages name steps and options as they
are written, never values. `dif explain <code>` says what a code means and what
to do; the codes are those of the README's [Static flow
checking](../README.md#static-flow-checking) and [Diagnostics that point into
the source](../README.md#diagnostics-that-point-into-the-source).

DIL JSON has no source map: its diagnostics have the same codes and hints, but
no positions.

## Tools

`dif convert <file> [--to dil|json|yaml|xml] [--output path]` (also in the shell and `dif_convert` in MCP):

- converts a `.dil` file to DIL JSON by default, and `.json`/`.yaml`/`.yml`/`.xml`
  files to DIL text by default; `--to` selects any target (`dil`, `json`,
  `yaml`, or `xml`), and a document is not converted to its own form;
- preserves typed link formats across all four representations;
- writes to the screen, or to a new file with `--output`: it never overwrites a
  file.

Converting JSON to text writes what DIF reads and leaves out what it ignores:
the fields DIL exports but DIF does not read (`transport` and `pattern` of a
link, `type` of a flow, extra fields of a header) and the link ids. An error
step for one step is written as that step's `catch` (see [Error
handlers](#error-handlers)). Comments in text are not kept in JSON. `init <name>.dil` creates a starter flow as text.

`dif catalog <step> --example [n]` prints a complete `.dil` document that uses
the step, with its own `test` declarations; the core steps of the catalog all
have one ([docs/steps](steps/index.md)). Save it and run `dif test` on it.

`dif diagram <file|dir>... [--level step|flow] [--flow id] [--format
mermaid|markdown] [--output path]` (also in the shell) draws what the text
says as a Mermaid flowchart: at the step level the chain of a flow, with a
shape per step type, the `when` and `otherwise` of a router on its links, a
dashed link from a step to the route of its `catch` and a node per `on error`;
at the flow level the flows, in a box per `integration`, with the flowlinks,
service calls, event sources, subscriptions, queues and topics between them. It shows ids and names only,
never an option value, an expression, a URI path or a channel name; see
[Diagrams](../README.md#diagrams).

From Go, `internal/dilsyntax` has `Compile` (text to JSON), `Print` (JSON to
text), `Parse` and `Lower`; `CompileWithMap` and `LowerWithMap` also return the
source map (`SourceMap`: `Flow`, `Step`, `Option` and `Declaration` give a
`Span` of line, column and length), and `MaskedLine` a line of text with what
may be a credential masked.

## Design decisions

- **One model, two representations.** The text is lowered to DIL JSON bytes;
  nothing after that knows the text. Converting a JSON document to text and
  back gives a document that DIF reads the same (every fixture of the
  repository is checked: `go test ./internal/dilsyntax`).
- **Values are JSON.** Option values keep their JSON types, so text is quoted.
- **Inference with an override.** The common case needs no step types; the
  rare case is still expressible, so every JSON flow can be written.
- **`#` comments only**, since `//` would be ambiguous in URIs.
- **No formatter.** A formatter through the JSON model would drop comments;
  `convert` refuses to convert text to text.
