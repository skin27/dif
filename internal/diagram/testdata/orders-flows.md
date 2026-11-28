```mermaid
flowchart LR
  subgraph g_order_client["order-client"]
    f_submit_order(["submit-order<br/>Submit Valid Order<br/>inbound"])
    f_submit_out_of_stock(["submit-out-of-stock<br/>Submit Out-Of-Stock Order<br/>inbound"])
  end
  subgraph g_order_service_provider["order-service-provider"]
    f_place_order_provider["place-order-provider<br/>PlaceOrder Provider<br/>mediation"]
    f_record_audit_provider[["record-audit-provider<br/>RecordAudit Provider<br/>outbound"]]
  end
  f_submit_order -->|"service PlaceOrder"| f_place_order_provider
  f_submit_out_of_stock -->|"service PlaceOrder"| f_place_order_provider
  f_place_order_provider -->|"service RecordAudit"| f_record_audit_provider
```
