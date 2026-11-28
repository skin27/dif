package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dif/api"
	"dif/internal/catalogdocs"
)

type mcpClient struct {
	t      *testing.T
	enc    *json.Encoder
	scan   *bufio.Scanner
	inW    *io.PipeWriter
	done   chan error
	errBuf *bytes.Buffer
	nextID int
}

func startPipeServer(t *testing.T, cfg Config) *mcpClient {
	t.Helper()
	errBuf := &bytes.Buffer{}
	if cfg.ErrLog == nil {
		cfg.ErrLog = errBuf
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	done := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
		done <- err
	}()

	scan := bufio.NewScanner(outR)
	scan.Buffer(make([]byte, 64*1024), maxScannerTokenBytes)

	c := &mcpClient{
		t:      t,
		enc:    json.NewEncoder(inW),
		scan:   scan,
		inW:    inW,
		done:   done,
		errBuf: errBuf,
	}
	t.Cleanup(func() {
		_ = inW.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve returned error: %v", err)
		}
	})
	return c
}

func (c *mcpClient) call(method string, params any) Response {
	c.t.Helper()
	c.nextID++
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID,
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	if err := c.enc.Encode(req); err != nil {
		c.t.Fatalf("encode %s: %v", method, err)
	}
	if !c.scan.Scan() {
		c.t.Fatalf("expected response for %s, got EOF (err=%v)", method, c.scan.Err())
	}
	var resp Response
	if err := json.Unmarshal(c.scan.Bytes(), &resp); err != nil {
		c.t.Fatalf("unmarshal response for %s: %v (raw=%s)", method, err, c.scan.Text())
	}
	if resp.JSONRPC != "2.0" {
		c.t.Fatalf("response jsonrpc = %q, want 2.0", resp.JSONRPC)
	}
	return resp
}

func (c *mcpClient) notify(method string, params any) {
	c.t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	if err := c.enc.Encode(req); err != nil {
		c.t.Fatalf("encode notification %s: %v", method, err)
	}
}

func (c *mcpClient) callTool(name string, args any) ToolCallResult {
	c.t.Helper()
	resp := c.call("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if resp.Error != nil {
		c.t.Fatalf("tools/call %s returned RPC error %d: %s", name, resp.Error.Code, resp.Error.Message)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		c.t.Fatalf("marshal result: %v", err)
	}
	var out ToolCallResult
	if err := json.Unmarshal(raw, &out); err != nil {
		c.t.Fatalf("unmarshal ToolCallResult: %v", err)
	}
	if len(out.Content) == 0 {
		c.t.Fatalf("tools/call %s returned empty content", name)
	}
	return out
}

func decodeToolJSON[T any](t *testing.T, res ToolCallResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Content[0].Text)
	}
	var v T
	if err := json.Unmarshal([]byte(res.Content[0].Text), &v); err != nil {
		t.Fatalf("unmarshal tool JSON %q: %v", res.Content[0].Text, err)
	}
	return v
}

func TestHandshakePingAndFraming(t *testing.T) {
	c := startPipeServer(t, Config{Version: "1.2.3"})

	// Initialize with 2025-03-26 (echoed back).
	resp := c.call("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"clientInfo":      map[string]any{"name": "test-client", "version": "0.1"},
	})
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	raw, _ := json.Marshal(resp.Result)
	var initRes InitializeResult
	if err := json.Unmarshal(raw, &initRes); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initRes.ProtocolVersion != "2025-03-26" {
		t.Errorf("protocolVersion = %q, want 2025-03-26", initRes.ProtocolVersion)
	}
	if initRes.ServerInfo.Name != "dif" || initRes.ServerInfo.Version != "1.2.3" {
		t.Errorf("serverInfo = %+v, want dif/1.2.3", initRes.ServerInfo)
	}
	if initRes.Capabilities.Tools == nil || initRes.Capabilities.Resources == nil {
		t.Errorf("capabilities = %+v, want tools and resources", initRes.Capabilities)
	}

	// Unsupported protocol version falls back to DefaultProtocolVersion.
	respFallback := c.call("initialize", map[string]any{"protocolVersion": "1999-01-01"})
	rawFB, _ := json.Marshal(respFallback.Result)
	var fbRes InitializeResult
	_ = json.Unmarshal(rawFB, &fbRes)
	if fbRes.ProtocolVersion != DefaultProtocolVersion {
		t.Errorf("fallback protocolVersion = %q, want %q", fbRes.ProtocolVersion, DefaultProtocolVersion)
	}

	// Notification must produce NO response; next ping response must carry ping's ID.
	c.notify("notifications/initialized", nil)
	pingResp := c.call("ping", nil)
	if pingResp.Error != nil {
		t.Fatalf("ping error: %+v", pingResp.Error)
	}
	if string(pingResp.ID) != "3" {
		t.Errorf("ping response ID = %s, want 3 (notification should not emit a response)", string(pingResp.ID))
	}
	if pingRaw, _ := json.Marshal(pingResp.Result); string(pingRaw) != "{}" {
		t.Errorf("ping result = %s, want {}", string(pingRaw))
	}

	// Unknown method returns JSON-RPC -32601.
	unknown := c.call("does/not/exist", nil)
	if unknown.Error == nil || unknown.Error.Code != CodeMethodNotFound {
		t.Errorf("unknown method error = %+v, want code %d", unknown.Error, CodeMethodNotFound)
	}

	// Malformed JSON produces -32700 parse error and logs to ErrLog without crashing.
	if _, err := io.WriteString(c.inW, "{bad json\n"); err != nil {
		t.Fatal(err)
	}
	if !c.scan.Scan() {
		t.Fatal("expected parse error response")
	}
	var parseResp Response
	if err := json.Unmarshal(c.scan.Bytes(), &parseResp); err != nil {
		t.Fatalf("parse error response not valid JSON: %v", err)
	}
	if parseResp.Error == nil || parseResp.Error.Code != CodeParseError {
		t.Errorf("parse error = %+v, want code %d", parseResp.Error, CodeParseError)
	}
	if !strings.Contains(c.errBuf.String(), "parse error") {
		t.Errorf("expected parse error logged to stderr, got %q", c.errBuf.String())
	}

	// Server remains healthy after parse error.
	ping2 := c.call("ping", nil)
	if ping2.Error != nil {
		t.Fatalf("ping after parse error failed: %+v", ping2.Error)
	}
}

func TestToolsListAndResources(t *testing.T) {
	c := startPipeServer(t, Config{Version: "0.1.0"})

	// tools/list must return all 10 tools.
	resp := c.call("tools/list", nil)
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	raw, _ := json.Marshal(resp.Result)
	var tl ToolsListResult
	if err := json.Unmarshal(raw, &tl); err != nil {
		t.Fatal(err)
	}
	wantTools := []string{
		"dif_catalog_list",
		"dif_catalog_get",
		"dif_validate",
		"dif_explain",
		"dif_describe",
		"dif_diagram",
		"dif_test",
		"dif_trace",
		"dif_convert",
		"dif_export",
	}
	if len(tl.Tools) != len(wantTools) {
		t.Fatalf("got %d tools, want %d", len(tl.Tools), len(wantTools))
	}
	gotNames := map[string]bool{}
	for _, tool := range tl.Tools {
		gotNames[tool.Name] = true
		if tool.Description == "" || tool.InputSchema == nil {
			t.Errorf("tool %s missing description or inputSchema", tool.Name)
		}
	}
	for _, want := range wantTools {
		if !gotNames[want] {
			t.Errorf("missing tool %q in tools/list", want)
		}
	}

	// resources/list
	rResp := c.call("resources/list", nil)
	if rResp.Error != nil {
		t.Fatalf("resources/list error: %+v", rResp.Error)
	}
	rRaw, _ := json.Marshal(rResp.Result)
	var rl ResourcesListResult
	if err := json.Unmarshal(rRaw, &rl); err != nil {
		t.Fatal(err)
	}
	uris := map[string]bool{}
	for _, r := range rl.Resources {
		uris[r.URI] = true
	}
	for _, want := range []string{"dif://language/dil", "dif://catalog/core", "dif://step/content"} {
		if !uris[want] {
			t.Errorf("missing resource %q in resources/list", want)
		}
	}

	// resources/read dif://language/dil
	readResource := func(uri string) string {
		t.Helper()
		res := c.call("resources/read", map[string]any{"uri": uri})
		if res.Error != nil {
			t.Fatalf("resources/read %s failed: %+v", uri, res.Error)
		}
		b, _ := json.Marshal(res.Result)
		var rr ResourceReadResult
		if err := json.Unmarshal(b, &rr); err != nil {
			t.Fatal(err)
		}
		if len(rr.Contents) != 1 || rr.Contents[0].URI != uri || rr.Contents[0].MimeType != "text/markdown" {
			t.Fatalf("unexpected resource contents for %s: %+v", uri, rr.Contents)
		}
		return rr.Contents[0].Text
	}

	langDoc := readResource("dif://language/dil")
	for _, want := range []string{"flow ", "on error", "catch", "test ", `headers: "scoped"`} {
		if !strings.Contains(langDoc, want) {
			t.Errorf("dif://language/dil missing %q", want)
		}
	}

	coreDoc := readResource("dif://catalog/core")
	for _, want := range []string{"# DIF Core Step Catalog", "[content](dif://step/content)", "[rest](dif://step/rest)"} {
		if !strings.Contains(coreDoc, want) {
			t.Errorf("dif://catalog/core missing %q", want)
		}
	}

	contentDoc := readResource("dif://step/content")
	wantContentDoc, ok := catalogdocs.StepPageByName(api.StepCatalog(), "content")
	if !ok {
		t.Fatal("catalogdocs.StepPageByName(content) failed")
	}
	if contentDoc != wantContentDoc {
		t.Errorf("dif://step/content does not match shared catalogdocs renderer")
	}
	if !strings.Contains(contentDoc, "## content router") || !strings.Contains(contentDoc, "## Examples") {
		t.Errorf("dif://step/content missing expected sections")
	}

	// Alias resolution on dif://step/flowlink-async
	aliasDoc := readResource("dif://step/flowlink-async")
	if !strings.Contains(aliasDoc, "# flowlink\n") {
		t.Errorf("dif://step/flowlink-async did not resolve to canonical flowlink page")
	}

	// Unknown resource returns CodeResourceNotFound.
	for _, badURI := range []string{"dif://unknown/thing", "dif://step/not-a-step", "dif://step/"} {
		badResp := c.call("resources/read", map[string]any{"uri": badURI})
		if badResp.Error == nil || badResp.Error.Code != CodeResourceNotFound {
			t.Errorf("resources/read %s = %+v, want error code %d", badURI, badResp.Error, CodeResourceNotFound)
		}
	}
}

func TestCatalogAndExplainTools(t *testing.T) {
	c := startPipeServer(t, Config{Version: "0.1.0"})

	// dif_catalog_list with tier=core
	listRes := decodeToolJSON[catalogListResponse](t, c.callTool("dif_catalog_list", map[string]any{"tier": "core"}))
	if len(listRes.Steps) == 0 {
		t.Fatal("expected core steps")
	}
	for _, s := range listRes.Steps {
		if s.Tier != api.TierCore {
			t.Errorf("got non-core step %s (%s)", s.Name, s.Tier)
		}
	}

	// dif_catalog_list with tier + kind + query
	qRes := decodeToolJSON[catalogListResponse](t, c.callTool("dif_catalog_list", map[string]any{"tier": "core", "kind": "router", "query": "content"}))
	if len(qRes.Steps) != 1 || qRes.Steps[0].Name != "content" || qRes.Steps[0].ExampleCount == 0 {
		t.Errorf("unexpected query result: %+v", qRes.Steps)
	}

	// dif_catalog_list invalid tier -> tool error
	badList := c.callTool("dif_catalog_list", map[string]any{"tier": "gold"})
	if !badList.IsError {
		t.Errorf("expected isError=true for invalid tier")
	}

	// dif_catalog_get happy path
	getRes := decodeToolJSON[catalogGetResponse](t, c.callTool("dif_catalog_get", map[string]any{"name": "content"}))
	if getRes.Name != "content" || len(getRes.Steps) == 0 || len(getRes.Steps[0].Examples) == 0 {
		t.Fatalf("unexpected dif_catalog_get response: %+v", getRes)
	}
	if !strings.Contains(getRes.Steps[0].Examples[0].DIL, "test ") {
		t.Errorf("expected embedded runnable .dil example with test block")
	}

	// dif_catalog_get typo -> suggestion
	typoRes := c.callTool("dif_catalog_get", map[string]any{"name": "contnet"})
	if !typoRes.IsError || !strings.Contains(typoRes.Content[0].Text, "did you mean content") {
		t.Errorf("expected typo suggestion, got %+v", typoRes)
	}

	// dif_explain single code
	expOne := decodeToolJSON[explainEntry](t, c.callTool("dif_explain", map[string]any{"code": "body-mismatch"}))
	if expOne.Code != "body-mismatch" || expOne.Explanation == "" {
		t.Errorf("unexpected explain result: %+v", expOne)
	}

	// dif_explain all codes
	expAll := decodeToolJSON[explainListResponse](t, c.callTool("dif_explain", map[string]any{}))
	if len(expAll.Codes) != len(api.DiagnosticCodes()) {
		t.Errorf("got %d codes, want %d", len(expAll.Codes), len(api.DiagnosticCodes()))
	}

	// dif_explain unknown code
	expBad := c.callTool("dif_explain", map[string]any{"code": "body-mismtch"})
	if !expBad.IsError || !strings.Contains(expBad.Content[0].Text, "did you mean") {
		t.Errorf("expected suggestion for unknown diagnostic code, got %+v", expBad)
	}
}

func TestValidateDescribeTestTraceConvertTools(t *testing.T) {
	c := startPipeServer(t, Config{Version: "0.1.0"})

	validDIL := `flow greet(headers: "scoped") {
  rest(method: "post", path: "/greet") as in
    -> setheader(name: "X-Greeted", language: "constant", value: "yes") as tag
    -> setbody(language: "simple", expression: "Hello ${body}") as fmt
    -> passthrough as out
}

test "greets caller" {
  flow: "greet"
  input: {body: "World"}
  expect: {status: "ok", body: "Hello World", headers: {"X-Greeted": "yes"}}
}
`

	// 1. dif_validate happy path + capability manifest
	valOK := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{
		"source":   validDIL,
		"filename": "greet.dil",
		"strict":   true,
	}))
	if !valOK.Valid || len(valOK.Diagnostics) != 0 {
		t.Fatalf("expected valid flow, got %+v", valOK)
	}
	foundListen := false
	for _, cap := range valOK.Capabilities {
		if cap.Flow == "greet" && cap.Step == "in" && cap.Kind == "net.listen" {
			foundListen = true
		}
	}
	if !foundListen {
		t.Errorf("expected net.listen capability for rest source, got %+v", valOK.Capabilities)
	}

	// 2. dif_validate policy sandbox rejection & explicit allowListen grant
	valSandbox := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{
		"source":   validDIL,
		"filename": "greet.dil",
		"sandbox":  true,
	}))
	if valSandbox.Valid {
		t.Fatalf("expected sandbox policy to reject rest net.listen, got %+v", valSandbox)
	}
	hasNotPermitted := false
	for _, d := range valSandbox.Diagnostics {
		if d.Code == api.CodeNotPermitted {
			hasNotPermitted = true
		}
	}
	if !hasNotPermitted {
		t.Errorf("expected not-permitted diagnostic, got %+v", valSandbox.Diagnostics)
	}

	// 3. dif_validate invalid .dil with line/col/hint
	invalidDIL := `flow broken {
  rest(methd: "post", path: "/orders") as in
    -> passthrough as out
}
`
	valBad := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{
		"source":   invalidDIL,
		"filename": "broken.dil",
	}))
	if valBad.Valid || len(valBad.Diagnostics) == 0 {
		t.Fatalf("expected invalid diagnostics, got %+v", valBad)
	}
	d := valBad.Diagnostics[0]
	if d.Code != api.CodeUnknownOption || d.Line != 2 || d.Col <= 0 || !strings.Contains(d.Hint, "method") {
		t.Errorf("expected unknown-option at line 2 with method hint, got %+v", d)
	}

	// 4. dif_validate strict mode failing on flowcheck warning
	warnDIL := `flow warn-flow {
  rest(method: "post", path: "/orders") as in
    -> content as r {
         when simple "${header.kind} == 'a'" -> passthrough as a
       }
}
`
	valNonStrict := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{"source": warnDIL}))
	valStrict := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{"source": warnDIL, "strict": true}))
	if !valNonStrict.Valid || valStrict.Valid || len(valStrict.Diagnostics) == 0 {
		t.Errorf("strict=%v nonStrict=%v diagnostics=%+v", valStrict.Valid, valNonStrict.Valid, valStrict.Diagnostics)
	}

	// 5. dif_describe never exposes option/secret values
	secretDIL := `flow secret-flow {
  rest(method: "post", path: "/secret") as in
    -> setbody(language: "constant", expression: "SUPER_SECRET_LITERAL_VALUE") as body
    -> passthrough as out
}
`
	descToolRes := c.callTool("dif_describe", map[string]any{"source": secretDIL, "filename": "secret.dil"})
	if descToolRes.IsError {
		t.Fatalf("dif_describe error: %s", descToolRes.Content[0].Text)
	}
	if strings.Contains(descToolRes.Content[0].Text, "SUPER_SECRET_LITERAL_VALUE") {
		t.Fatalf("dif_describe leaked option/expression value: %s", descToolRes.Content[0].Text)
	}
	descInfo := decodeToolJSON[api.ProgramInfo](t, descToolRes)
	if len(descInfo.Flows) != 1 || descInfo.Flows[0].Flow.ID != "secret-flow" {
		t.Errorf("unexpected describe info: %+v", descInfo)
	}

	// 6. dif_test passing and failing
	testPass := decodeToolJSON[api.TestReport](t, c.callTool("dif_test", map[string]any{"source": validDIL}))
	if testPass.Total != 1 || testPass.Passed != 1 || testPass.Failed != 0 {
		t.Errorf("expected 1/1 passing test, got %+v", testPass)
	}

	failingTestDIL := strings.ReplaceAll(validDIL, `"Hello World"`, `"Wrong Body"`)
	testFail := decodeToolJSON[api.TestReport](t, c.callTool("dif_test", map[string]any{"source": failingTestDIL}))
	if testFail.Total != 1 || testFail.Passed != 0 || testFail.Failed != 1 || len(testFail.Results[0].Failures) == 0 {
		t.Errorf("expected 1 failing test with failures, got %+v", testFail)
	}

	// 7. dif_trace happy path (pure in-memory steps)
	traceOK := decodeToolJSON[traceResponse](t, c.callTool("dif_trace", map[string]any{
		"source":  validDIL,
		"body":    "DIF",
		"headers": map[string]string{"X-Caller": "agent"},
	}))
	if traceOK.Flow != "greet" || traceOK.Status != "ok" {
		t.Fatalf("unexpected trace result: %+v", traceOK)
	}
	if traceOK.Output == nil || traceOK.Output.Body != "Hello DIF" || traceOK.Output.Headers["X-Greeted"] != "yes" {
		t.Errorf("unexpected trace output: %+v", traceOK.Output)
	}
	if len(traceOK.Steps) < 3 {
		t.Errorf("expected >= 3 traced steps, got %d", len(traceOK.Steps))
	}

	// 8. dif_trace refuses external https step under empty capability sandbox
	externalDIL := `connection rates {
  type: "https"
  url: "https://rates.example/api"
}
flow fetch(headers: "scoped") {
  rest(method: "post", path: "/quotes") as in
    -> https:/rates(connection: "rates", httpMethod: "POST") as call
}
`
	traceBlocked := c.callTool("dif_trace", map[string]any{"source": externalDIL, "body": "{}"})
	if !traceBlocked.IsError || !strings.Contains(traceBlocked.Content[0].Text, "trace refused under empty capability sandbox") {
		t.Errorf("expected trace sandbox refusal for https step, got %+v", traceBlocked)
	}

	// 9. dif_convert round-trip (.dil -> json -> .dil)
	toJSON := decodeToolJSON[convertResponse](t, c.callTool("dif_convert", map[string]any{
		"source": validDIL,
		"to":     "json",
	}))
	if toJSON.Format != "json" || !json.Valid([]byte(toJSON.Content)) {
		t.Fatalf("expected valid DIL JSON, got %+v", toJSON)
	}
	backToDIL := decodeToolJSON[convertResponse](t, c.callTool("dif_convert", map[string]any{
		"source": toJSON.Content,
		"to":     "dil",
	}))
	if backToDIL.Format != "dil" || !strings.Contains(backToDIL.Content, "flow greet") {
		t.Fatalf("expected round-tripped .dil text, got %+v", backToDIL)
	}
	// Already in target format returns tool error
	alreadyDIL := c.callTool("dif_convert", map[string]any{"source": validDIL, "to": "dil"})
	if !alreadyDIL.IsError {
		t.Errorf("expected isError when converting .dil to dil")
	}

	// 10. Multi-format YAML & XML conversion and validation/tracing
	toYAML := decodeToolJSON[convertResponse](t, c.callTool("dif_convert", map[string]any{
		"source": validDIL,
		"to":     "yaml",
	}))
	if toYAML.Format != "yaml" || !strings.Contains(toYAML.Content, "dil:") {
		t.Fatalf("expected YAML output, got %+v", toYAML)
	}
	toXML := decodeToolJSON[convertResponse](t, c.callTool("dif_convert", map[string]any{
		"source": toYAML.Content,
		"to":     "xml",
	}))
	if toXML.Format != "xml" || !strings.Contains(toXML.Content, "<dil>") {
		t.Fatalf("expected XML output, got %+v", toXML)
	}
	valYAML := decodeToolJSON[validateResponse](t, c.callTool("dif_validate", map[string]any{
		"source": toYAML.Content,
	}))
	if !valYAML.Valid {
		t.Fatalf("expected inline YAML to validate, got %+v", valYAML)
	}
	conciseXML := `<flow id="hello"><step uri="message:in"/><step uri="setbody"><options><language>simple</language><expression>Hi ${body}</expression></options></step><step uri="passthrough"/></flow>`
	trXML := decodeToolJSON[traceResponse](t, c.callTool("dif_trace", map[string]any{
		"source": conciseXML,
		"body":   "MCP",
	}))
	if trXML.Status != "ok" || trXML.Output == nil || trXML.Output.Body != "Hi MCP" {
		t.Fatalf("expected concise XML trace to succeed, got %+v", trXML)
	}
}

func TestRootPathGuardrails(t *testing.T) {
	// Default mode (Root == ""): any path argument is rejected.
	cDefault := startPipeServer(t, Config{Version: "0.1.0"})
	resNoRoot := cDefault.callTool("dif_validate", map[string]any{"path": "hello.dil"})
	if !resNoRoot.IsError || !strings.Contains(resNoRoot.Content[0].Text, "--root") {
		t.Errorf("expected --root disabled error, got %+v", resNoRoot)
	}

	// With --root <dir>: confined files work; traversal and escapes are rejected.
	parent := t.TempDir()
	rootDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}

	flowSrc := `flow ok {
  rest(method: "get", path: "/ping") as in
    -> setbody(language: "constant", expression: "pong") as reply
}
`
	insideFile := filepath.Join(rootDir, "ok.dil")
	outsideFile := filepath.Join(parent, "secret.dil")
	if err := os.WriteFile(insideFile, []byte(flowSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte(flowSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	cRoot := startPipeServer(t, Config{Version: "0.1.0", Root: rootDir})

	// Valid relative path inside root succeeds.
	okRes := decodeToolJSON[validateResponse](t, cRoot.callTool("dif_validate", map[string]any{"path": "ok.dil"}))
	if !okRes.Valid {
		t.Fatalf("expected ok.dil under --root to validate, got %+v", okRes)
	}

	// Relative path traversal rejected.
	travRes := cRoot.callTool("dif_validate", map[string]any{"path": "../secret.dil"})
	if !travRes.IsError || !strings.Contains(travRes.Content[0].Text, "escapes") {
		t.Errorf("expected path traversal rejection, got %+v", travRes)
	}

	// Absolute path outside root rejected.
	absRes := cRoot.callTool("dif_describe", map[string]any{"path": outsideFile})
	if !absRes.IsError || !strings.Contains(absRes.Content[0].Text, "escapes") {
		t.Errorf("expected outside absolute path rejection, got %+v", absRes)
	}

	// Import escaping --root rejected.
	escapeImporter := filepath.Join(rootDir, "importer.dil")
	if err := os.WriteFile(escapeImporter, []byte("import \"../secret.dil\" as ext\n"+flowSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	impRes := cRoot.callTool("dif_validate", map[string]any{"path": "importer.dil"})
	if !impRes.IsError || !strings.Contains(impRes.Content[0].Text, "escapes") {
		t.Errorf("expected escaping import rejection, got %+v", impRes)
	}

	// Symlink escape rejected (best-effort when OS allows creating symlinks).
	linkPath := filepath.Join(rootDir, "escape-link.dil")
	if err := os.Symlink(outsideFile, linkPath); err == nil {
		symRes := cRoot.callTool("dif_validate", map[string]any{"path": "escape-link.dil"})
		if !symRes.IsError || !strings.Contains(symRes.Content[0].Text, "outside") {
			t.Errorf("expected symlink escape rejection, got %+v", symRes)
		}
	}
}

func TestStdoutStrictJSONRPCFraming(t *testing.T) {
	srv, err := New(Config{Version: "0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dif_explain","arguments":{"code":"header-leak"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"unknown_tool","arguments":{}}}`,
		"",
	}, "\n")

	var stdout bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSON-RPC response lines (none for notification), got %d:\n%s", len(lines), stdout.String())
	}
	for i, line := range lines {
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("stdout line %d is not valid JSON-RPC: %v\nline: %s", i+1, err, line)
		}
		if resp.JSONRPC != "2.0" {
			t.Errorf("line %d jsonrpc = %q, want 2.0", i+1, resp.JSONRPC)
		}
	}
}

func TestDiagramTool(t *testing.T) {
	c := startPipeServer(t, Config{Version: "0.1.0"})

	// The values of a program are in no chart: an expression, a condition, a
	// path, a pattern, the address of a connection and a queue name.
	const secretDIL = `connection payments {
  type: "https"
  url: "https://SECRET-HOST.example/SECRET_BASE"
}

flow secret-flow {
  rest(method: "post", path: "/SECRET_REST_PATH") as in
    -> setbody(language: "constant", expression: "SUPER_SECRET_LITERAL_VALUE") as body
    -> https:/SECRET_URI_PATH(connection: "payments") as charge
         catch(maximumRedeliveries: 3, errorClass: "*SECRET_CLASS") { queue:SECRET_FAILED_QUEUE }
    -> content as route {
         when simple "${header.kind} == 'SECRET_CONDITION'" -> queue:SECRET_QUEUE(delivery: "enqueue") as send
         otherwise -> passthrough as out
       }
}

flow secret-worker {
  queue:SECRET_QUEUE as in
    -> passthrough as done
}
`
	for _, args := range []map[string]any{
		{},
		{"level": "step", "format": "markdown"},
		{"level": "flow"},
		{"level": "flow", "format": "markdown"},
		{"flow": "secret-flow"},
	} {
		args["source"], args["filename"] = secretDIL, "SECRET_FILE.dil"
		res := c.callTool("dif_diagram", args)
		if res.IsError {
			t.Fatalf("dif_diagram %v error: %s", args, res.Content[0].Text)
		}
		if strings.Contains(res.Content[0].Text, "SECRET") { // the ids of the flows are in lower case
			t.Fatalf("dif_diagram %v leaked a value: %s", args, res.Content[0].Text)
		}
	}

	step := decodeToolJSON[diagramResponse](t, c.callTool("dif_diagram", map[string]any{"source": secretDIL, "flow": "secret-flow"}))
	if step.Format != "mermaid" || step.Level != "step" || step.Warnings == nil || len(step.Warnings) != 0 {
		t.Errorf("unexpected diagram response: %+v", step)
	}
	for _, want := range []string{"flowchart LR\n", `s_in(["in<br/>rest"])`, `s_route -->|"when simple"| s_send`, `s_charge -.->|"catch: 3 redeliveries (errorClass)"| s_queue_1`} {
		if !strings.Contains(step.Content, want) {
			t.Errorf("missing %q in diagram:\n%s", want, step.Content)
		}
	}

	md := decodeToolJSON[diagramResponse](t, c.callTool("dif_diagram", map[string]any{"source": secretDIL, "level": "flow", "format": "markdown"}))
	if md.Format != "markdown" || md.Level != "flow" || !strings.HasPrefix(md.Content, "```mermaid\nflowchart LR\n") || !strings.Contains(md.Content, `f_secret_flow`) {
		t.Errorf("unexpected markdown diagram: %+v", md)
	}

	// Usage and load errors are tool errors.
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"source": secretDIL, "flow": "nope"}, `flow "nope" not found; the flows are: secret-flow, secret-worker`},
		{map[string]any{"source": secretDIL, "level": "flow", "flow": "secret-flow"}, "cannot be selected at the flow level"},
		{map[string]any{"source": secretDIL, "level": "block"}, "level must be step or flow"},
		{map[string]any{"source": secretDIL, "format": "svg"}, "format must be mermaid or markdown"},
		{map[string]any{"source": secretDIL, "output": "x.md"}, "unknown field"},
		{map[string]any{"source": "flow broken {"}, "inline.dil:1:"},
		{map[string]any{"path": "hello.dil"}, "--root"},
		{map[string]any{}, "either source or path is required"},
	} {
		res := c.callTool("dif_diagram", tc.args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, tc.want) {
			t.Errorf("dif_diagram %v: expected error with %q, got %+v", tc.args, tc.want, res)
		}
	}

	// With --root, a file inside it is drawn and one outside is refused.
	parent := t.TempDir()
	rootDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const flowSrc = "flow ok {\n  message as in\n    -> passthrough as out\n}\n"
	outside := filepath.Join(parent, "outside.dil")
	for _, path := range []string{filepath.Join(rootDir, "ok.dil"), outside} {
		if err := os.WriteFile(path, []byte(flowSrc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cRoot := startPipeServer(t, Config{Version: "0.1.0", Root: rootDir})
	inside := decodeToolJSON[diagramResponse](t, cRoot.callTool("dif_diagram", map[string]any{"path": "ok.dil"}))
	if !strings.Contains(inside.Content, `s_in(["in<br/>message"])`) || strings.Contains(inside.Content, "workspace") {
		t.Errorf("unexpected diagram of a file: %+v", inside)
	}
	if res := cRoot.callTool("dif_diagram", map[string]any{"path": outside}); !res.IsError || !strings.Contains(res.Content[0].Text, "escapes") {
		t.Errorf("expected outside path rejection, got %+v", res)
	}
}

func TestExportTool(t *testing.T) {
	c := startPipeServer(t, Config{Version: "0.1.0"})

	const secretFlow = `
flow orders {
  queue:orders-in as qIn
    -> https:https://api.example.com/pay(httpMethod: "POST", authMethod: "Basic", authUsername: "u", authPassword: "TOP_SECRET_MCP_PASSWORD") as pay
    -> queue:orders-out as qOut
}
`
	// Default camel-yaml + secret placeholder redaction.
	yamlRes := decodeToolJSON[exportResponse](t, c.callTool("dif_export", map[string]any{
		"source": secretFlow,
	}))
	if yamlRes.Format != "camel-yaml" {
		t.Fatalf("format = %q, want camel-yaml", yamlRes.Format)
	}
	if !strings.Contains(yamlRes.Output, "id: orders") || !strings.Contains(yamlRes.Output, "{{dif.pay.authPassword}}") {
		t.Fatalf("unexpected YAML export:\n%s", yamlRes.Output)
	}
	if strings.Contains(yamlRes.Output, "TOP_SECRET_MCP_PASSWORD") {
		t.Fatalf("secret leaked in MCP export output:\n%s", yamlRes.Output)
	}
	foundSecretWarn := false
	for _, w := range yamlRes.Warnings {
		if strings.Contains(w.Message, "TOP_SECRET_MCP_PASSWORD") {
			t.Fatalf("secret leaked in MCP warning: %+v", w)
		}
		if w.Code == "secret-placeholder" {
			foundSecretWarn = true
		}
	}
	if !foundSecretWarn {
		t.Errorf("expected secret-placeholder warning, got %+v", yamlRes.Warnings)
	}

	// camel-xml + queueScheme=jms.
	xmlRes := decodeToolJSON[exportResponse](t, c.callTool("dif_export", map[string]any{
		"source":      secretFlow,
		"to":          "camel-xml",
		"queueScheme": "jms",
	}))
	if xmlRes.Format != "camel-xml" {
		t.Fatalf("format = %q, want camel-xml", xmlRes.Format)
	}
	if !strings.Contains(xmlRes.Output, `<routes xmlns="http://camel.apache.org/schema/spring">`) || !strings.Contains(xmlRes.Output, `uri="jms:orders-out"`) {
		t.Fatalf("unexpected XML export:\n%s", xmlRes.Output)
	}

	// Strict failure on unsupported step.
	const unsupFlow = `
store kv { durable: false }
flow u {
  queue:in as q -> store:kv(operation: "get", key: "k") as st -> queue:out as o
}
`
	strictErr := c.callTool("dif_export", map[string]any{
		"source": unsupFlow,
		"strict": true,
	})
	if !strictErr.IsError || !strings.Contains(strictErr.Content[0].Text, "strict export failed") {
		t.Fatalf("expected strict export failure, got %+v", strictErr)
	}

	// Non-strict returns warnings.
	nonStrict := decodeToolJSON[exportResponse](t, c.callTool("dif_export", map[string]any{
		"source": unsupFlow,
		"strict": false,
	}))
	if len(nonStrict.Warnings) == 0 || nonStrict.Warnings[0].Code != "unsupported-step" {
		t.Errorf("expected unsupported-step warning, got %+v", nonStrict.Warnings)
	}

	// --root path confinement.
	parent := t.TempDir()
	rootDir := filepath.Join(parent, "ws")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const okSrc = "flow ok {\n  queue:in as in -> queue:out as out\n}\n"
	outside := filepath.Join(parent, "outside.dil")
	for _, p := range []string{filepath.Join(rootDir, "ok.dil"), outside} {
		if err := os.WriteFile(p, []byte(okSrc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cRoot := startPipeServer(t, Config{Version: "0.1.0", Root: rootDir})
	inside := decodeToolJSON[exportResponse](t, cRoot.callTool("dif_export", map[string]any{"path": "ok.dil"}))
	if !strings.Contains(inside.Output, "id: ok") {
		t.Errorf("unexpected root file export: %+v", inside)
	}
	if res := cRoot.callTool("dif_export", map[string]any{"path": outside}); !res.IsError || !strings.Contains(res.Content[0].Text, "escapes") {
		t.Errorf("expected outside path rejection, got %+v", res)
	}
}
