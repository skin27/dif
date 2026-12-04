package impl

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

const sampleOpenAPIYAML = `openapi: 3.0.3
info:
  title: Items API
  version: 1.0.0
servers:
  - url: https://api.example.com/v1
paths:
  /items/{id}:
    parameters:
      - name: id
        in: path
        required: true
    get:
      operationId: getItem
      summary: Fetch an item
    put:
      operationId: updateItem
      summary: Update an item
`

const sampleOpenAPIJSON = `{
  "openapi": "3.0.3",
  "info": {"title": "Orders API", "version": "1.0.0"},
  "servers": [{"url": "https://orders.example.com/api"}],
  "paths": {
    "/orders/{orderId}/items/{itemId}": {
      "post": {
        "operationId": "addOrderItem"
      }
    }
  }
}`

func TestRestOpenAPISourceYAML(t *testing.T) {
	addr, c := freeAddr(t), trustingClient(t)
	seen := make(chan message.Message, 10)
	echo := func(m message.Message, reply func(message.Message, error)) error {
		seen <- m
		out := message.New("item=" + text(m["id"]) + " op=" + text(m["openapi.operationId"]) + " body=" + text(m[message.Body]))
		out[message.ContentType] = "application/json"
		reply(out, nil)
		return nil
	}

	serve(t, "restopenapi", map[string]any{
		"resource": sampleOpenAPIYAML,
		"address":  addr,
	}, echo)
	waitServing(t, c, "https://"+addr+"/v1/healthz")

	// GET /v1/items/42 matches getItem and extracts id=42.
	status, body, _ := call(t, c, http.MethodGet, "https://"+addr+"/v1/items/42", "")
	if status != http.StatusOK || body != "item=42 op=getItem body=" {
		t.Fatalf("GET /v1/items/42: status=%d body=%q", status, body)
	}
	in := <-seen
	if in["id"] != "42" || in["http.method"] != "GET" || in["http.path"] != "/v1/items/42" || in["openapi.operationId"] != "getItem" {
		t.Errorf("inbound headers = %v", in)
	}

	// PUT /v1/items/99 matches updateItem.
	status, body, _ = call(t, c, http.MethodPut, "https://"+addr+"/v1/items/99", `{"name":"cup"}`)
	if status != http.StatusOK || body != `item=99 op=updateItem body={"name":"cup"}` {
		t.Fatalf("PUT /v1/items/99: status=%d body=%q", status, body)
	}
	<-seen

	// DELETE /v1/items/99 -> 405 Method Not Allowed with Allow header.
	status, _, hdr := call(t, c, http.MethodDelete, "https://"+addr+"/v1/items/99", "")
	if status != http.StatusMethodNotAllowed || hdr.Get("Allow") != "GET, PUT" {
		t.Errorf("DELETE: status=%d Allow=%q, want 405 and GET, PUT", status, hdr.Get("Allow"))
	}

	// GET /v1/unknown -> 404 Not Found.
	status, _, _ = call(t, c, http.MethodGet, "https://"+addr+"/v1/unknown", "")
	if status != http.StatusNotFound {
		t.Errorf("unknown path: status=%d, want 404", status)
	}
}

func TestRestOpenAPIActionJSONAndPathParams(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		buf := make([]byte, 1024)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"created":true}`))
	})

	// Substitute host via option host while keeping spec basePath /api.
	a := mustProcessor(t, stepdef.Action, "restopenapi", map[string]any{
		"resource":           sampleOpenAPIJSON,
		"operationId":        "addOrderItem",
		"host":               srv.URL,
		"trustStoreFile":     testTrustStore,
		"trustStorePassword": testPassword,
	}).(stepdef.ActionProcessor)

	m := message.New(`{"qty":3}`)
	m["orderId"] = "ORD-10"
	m["itemId"] = "SKU-99"
	out, err := a.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if out[message.Body] != `{"created":true}` || out["http.status"] != 200 || out[message.ContentType] != "application/json" {
		t.Fatalf("out = %v", out)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/orders/ORD-10/items/SKU-99" || gotBody != `{"qty":3}` {
		t.Errorf("server saw %s %s %q", gotMethod, gotPath, gotBody)
	}

	// Missing path parameter fails cleanly.
	if _, err := a.Process(context.Background(), message.New(`{}`)); err == nil || !strings.Contains(err.Error(), `missing path parameter "orderId"`) {
		t.Errorf("missing param err = %v", err)
	}

	// Capability guard blocks disallowed target.
	ctx := guarded(t, map[string][]string{stepdef.NetConnect: {"other.example.com:443"}})
	var ce *stepdef.CapabilityError
	if _, err := a.Process(ctx, m); !errors.As(err, &ce) || ce.Kind != stepdef.NetConnect {
		t.Fatalf("guard err = %v, want *stepdef.CapabilityError", err)
	}
}

func TestRestOpenAPISpecFileAndEmptySpec(t *testing.T) {
	// Empty spec builds cleanly for both source and action (as in CB_RestOpenApi_* fixtures).
	src := mustProcessor(t, stepdef.Source, "restopenapi", map[string]any{"resource": ""}).(stepdef.SourceProcessor)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := src.Run(ctx, func(message.Message, func(message.Message, error)) error { return nil }); err != nil {
		t.Errorf("empty spec source Run = %v, want nil on ctx cancel", err)
	}

	act := mustProcessor(t, stepdef.Action, "restopenapi", map[string]any{"resource": ""}).(stepdef.ActionProcessor)
	if _, err := act.Process(context.Background(), message.New("hi")); err == nil || !strings.Contains(err.Error(), "OpenAPI specification is empty") {
		t.Errorf("empty spec action Process = %v", err)
	}

	// Load YAML from specFile option.
	specPath := filepath.Join(t.TempDir(), "api.yaml")
	if err := os.WriteFile(specPath, []byte(sampleOpenAPIYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := newProcessor(t, stepdef.Action, "restopenapi", map[string]any{"specFile": specPath, "operationId": "getItem"})
	if err != nil {
		t.Fatalf("specFile build failed: %v", err)
	}
	if ra := p.(restOpenAPIAction); ra.method != http.MethodGet || ra.baseURL != "https://api.example.com/v1" {
		t.Errorf("loaded action = %+v", ra)
	}
}

func TestRestOpenAPIInvalidSpecs(t *testing.T) {
	wantInvalid(t, stepdef.Source, "restopenapi", map[string]any{"resource": "{bad json"}, "invalid OpenAPI JSON")
	wantInvalid(t, stepdef.Action, "restopenapi", map[string]any{"resource": "title: not-openapi"}, "missing openapi or swagger version")
	wantInvalid(t, stepdef.Action, "restopenapi", map[string]any{"resource": sampleOpenAPIYAML, "operationId": "doesNotExist"}, `operation "doesNotExist" not found`)
	wantInvalid(t, stepdef.Action, "restopenapi", map[string]any{"resource": sampleOpenAPIYAML, "host": "ftp://bad"}, "option host")
	wantInvalid(t, stepdef.Action, "restopenapi", map[string]any{"specFile": "no-such-file.yaml"}, "option specFile")
	wantInvalid(t, stepdef.Action, "restopenapi", map[string]any{"unknown": 1}, "unknown option")
}
