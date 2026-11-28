## submit-order

```mermaid
flowchart LR
  s_in(["in<br/>message"])
  s_place_order["place-order<br/>service PlaceOrder"]
  s_out[["out<br/>passthrough"]]
  s_in --> s_place_order
  s_place_order --> s_out
```

## submit-out-of-stock

```mermaid
flowchart LR
  s_in(["in<br/>message"])
  s_place_order["place-order<br/>service PlaceOrder"]
  s_out[["out<br/>passthrough"]]
  s_setbody_1["setbody-1<br/>setbody"]
  s_passthrough_1[["passthrough-1<br/>passthrough"]]
  e_catch_fault{{"on error<br/>catch-fault"}}
  s_in --> s_place_order
  s_place_order --> s_out
  s_setbody_1 --> s_passthrough_1
  e_catch_fault -.-> s_setbody_1
```

## place-order-provider

```mermaid
flowchart LR
  s_in(["in<br/>service PlaceOrder"])
  s_check_stock{"check-stock<br/>content"}
  s_build_fault["build-fault<br/>mapper OutOfStockProblem"]
  s_return_fault["return-fault<br/>return"]
  s_fault_end[["fault-end<br/>wastebin"]]
  s_confirm["confirm<br/>mapper ConfirmOrder"]
  s_set_status["set-status<br/>setheader"]
  s_tap_audit{"tap-audit<br/>wiretap"}
  s_format_audit["format-audit<br/>mapper FormatAudit"]
  s_send_audit[["send-audit<br/>service RecordAudit"]]
  s_done[["done<br/>passthrough"]]
  s_in --> s_check_stock
  s_check_stock -->|"when simple"| s_build_fault
  s_check_stock -->|"otherwise"| s_confirm
  s_build_fault --> s_return_fault
  s_return_fault --> s_fault_end
  s_confirm --> s_set_status
  s_set_status --> s_tap_audit
  s_tap_audit -->|"wiretap"| s_format_audit
  s_tap_audit --> s_done
  s_format_audit --> s_send_audit
```

## record-audit-provider

```mermaid
flowchart LR
  s_audit_in(["audit-in<br/>service RecordAudit"])
  s_audit_sink[["audit-sink<br/>passthrough"]]
  s_audit_in --> s_audit_sink
```
