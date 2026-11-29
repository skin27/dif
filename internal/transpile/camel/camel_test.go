package camel_test

import (
	"context"
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"dif/api"
	"dif/internal/dilformat"
	"dif/internal/transpile/camel"

	"gopkg.in/yaml.v3"
)

func prepareAndExport(t *testing.T, name, src string, opts camel.Options) (camel.Result, error) {
	t.Helper()
	prog, err := api.PrepareProgram(context.Background(), []api.ProgramSource{{Name: name, Data: []byte(src)}}, api.ProgramLimits{})
	if err != nil {
		return camel.Result{}, err
	}
	return camel.ExportProgram(prog, opts)
}

func assertValidYAML(t *testing.T, text string) []map[string]any {
	t.Helper()
	var parsed []map[string]any
	if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("generated YAML failed to parse: %v\n---\n%s", err, text)
	}
	if len(parsed) == 0 {
		t.Fatalf("generated YAML parsed to empty list:\n%s", text)
	}
	return parsed
}

func assertValidXML(t *testing.T, text string) {
	t.Helper()
	if !strings.HasPrefix(text, xml.Header) {
		t.Fatalf("XML missing header:\n%s", text)
	}
	dec := xml.NewDecoder(strings.NewReader(text))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("generated XML failed to parse: %v\n---\n%s", err, text)
		}
	}
	if !strings.Contains(text, `<routes xmlns="http://camel.apache.org/schema/spring">`) {
		t.Fatalf("XML missing Camel spring namespace:\n%s", text)
	}
}

func hasWarning(ws []camel.Warning, code string) bool {
	for _, w := range ws {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestCoreSourcesActionsSinksYAMLAndXML(t *testing.T) {
	src := `
flow timer-demo {
  timer:tick(period: 2500, repeatCount: 5) as t1
    -> setheader(name: "X-Origin", language: "constant", value: "dif") as h1
    -> setbody(language: "simple", expression: "Hello ${header.X-Origin}") as b1
    -> removeheaders(pattern: "X-Temp-*", excludePattern: "X-Temp-Keep") as rm1
    -> logger(loggingLevel: "DEBUG", expression: "Body=${body}") as l1
    -> delay(milliseconds: 250) as d1
    -> throttle(maxRequests: 20, timePeriod: 1000) as th1
    -> passthrough as p1
    -> file:/out/data(fileName: "result.txt", fileExist: "Append") as sink1
}

flow rest-demo {
  rest:/orders(method: "POST", consumes: "application/json", produces: "application/json") as r1
    -> https:https://api.example.com/v1/orders(httpMethod: "POST", throwExceptionOnFailure: true) as call1
    -> queue:orders-out as q1
}

flow quartz-topic {
  quartz:nightly(cron: "0 0 2 * * ?", timeZone: "UTC") as qz1
    -> log(showBody: true, showHeaders: true) as lg1
    -> topic:events as tOut
}

flow file-https {
  file:/in/orders(fileName: "order.xml", recursive: true, delete: true, delay: 2000) as f1
    -> xslt:transform.xsl as x1
    -> velocity:email.vm as v1
    -> deadletter(deadLetterQueue: "ORDERS.DLQ") as dlq1
}

flow https-listener {
  https:/hooks/inbound(matchPrefix: true) as hin
    -> wastebin as drop1
}
`
	// YAML
	yamlRes, err := prepareAndExport(t, "core.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("YAML export failed: %v", err)
	}
	assertValidYAML(t, yamlRes.Text)
	for _, want := range []string{
		"uri: timer:tick?period=2500&repeatCount=5",
		"name: X-Origin",
		"constant: dif",
		"simple: Hello ${header.X-Origin}",
		"pattern: X-Temp-*",
		"excludePattern: X-Temp-Keep",
		"loggingLevel: DEBUG",
		"timePeriodMillis: 1000",
		"uri: file:/out/data?fileName=result.txt&fileExist=Append",
		"uri: rest:post:/orders?consumes=application%2Fjson&produces=application%2Fjson",
		"uri: https://api.example.com/v1/orders?httpMethod=POST",
		"uri: seda:orders-out",
		"uri: quartz:nightly?cron=0+0+2+%2A+%2A+%3F&trigger.timeZone=UTC",
		"uri: seda:events?multipleConsumers=true",
		"uri: file:/in/orders?fileName=order.xml&recursive=true&delete=true&delay=2000",
		"uri: xslt:transform.xsl",
		"uri: velocity:email.vm",
		"uri: seda:ORDERS.DLQ",
		"uri: platform-http:/hooks/inbound?matchOnUriPrefix=true",
		"- stop:",
	} {
		if !strings.Contains(yamlRes.Text, want) {
			t.Errorf("YAML missing %q:\n%s", want, yamlRes.Text)
		}
	}
	if strings.Contains(yamlRes.Text, "passthrough") || strings.Contains(yamlRes.Text, "id: p1") {
		t.Errorf("passthrough step should be omitted:\n%s", yamlRes.Text)
	}

	// XML with --queue-scheme jms
	xmlRes, err := prepareAndExport(t, "core.dil", src, camel.Options{Format: camel.FormatXML, QueueScheme: camel.QueueSchemeJMS})
	if err != nil {
		t.Fatalf("XML export failed: %v", err)
	}
	assertValidXML(t, xmlRes.Text)
	for _, want := range []string{
		`uri="jms:orders-out"`,
		`uri="jms:topic:events"`,
		`uri="jms:ORDERS.DLQ"`,
		`<setHeader id="h1" name="X-Origin">`,
		`<removeHeaders id="rm1" pattern="X-Temp-*" excludePattern="X-Temp-Keep"`,
		`<throttle id="th1" timePeriodMillis="1000">`,
		`<stop id="drop1"`,
	} {
		if !strings.Contains(xmlRes.Text, want) {
			t.Errorf("XML missing %q:\n%s", want, xmlRes.Text)
		}
	}
}

func TestRoutersAndHelperRoutes(t *testing.T) {
	src := `
flow routers {
  queue:in as qIn
    -> wiretap as tap {
      wiretap -> setheader(name: "X-Audit", language: "constant", value: "1") as audHdr
        -> queue:audit as audQ
      _ -> split(language: "xpath", expression: "//item", parallelProcessing: true) as sp {
        split -> filter(language: "simple", expression: "${body} != ''") as flt
          -> content as cbr {
            when simple "${header.tier} == 'gold'" -> queue:gold as gOut
            when xpath "/item/@urgent = 'true'" -> queue:urgent as uOut
            when jsonpath "$.vip" -> queue:vip as vOut
            otherwise -> recipient(parallelProcessing: true) as rcpt {
              _ -> queue:copy-a as copyA
              _ -> setheader(name: "X-Copy", language: "constant", value: "B") as copyBHdr
                -> queue:copy-b as copyB
            }
          }
        _ -> aggregate(correlationKey: "${header.batchId}", completionSize: 5, completionTimeout: 3000) as agg
          -> queue:done as doneQ
      }
    }
}
`
	yamlRes, err := prepareAndExport(t, "routers.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("YAML export failed: %v", err)
	}
	assertValidYAML(t, yamlRes.Text)
	for _, want := range []string{
		"- wireTap:",
		"uri: direct:wiretap-tap",
		"id: routers-wiretap-tap",
		"- split:",
		"xpath: //item",
		"parallelProcessing: true",
		"- filter:",
		"- choice:",
		"when:",
		"jsonpath: $.vip",
		"otherwise:",
		"- multicast:",
		"uri: seda:copy-a",
		"uri: direct:rcpt-branch-2",
		"id: routers-rcpt-branch-2",
		"- aggregate:",
		"correlationExpression:",
		"completionSize: 5",
		"completionTimeout: 3000",
	} {
		if !strings.Contains(yamlRes.Text, want) {
			t.Errorf("YAML missing %q:\n%s", want, yamlRes.Text)
		}
	}

	xmlRes, err := prepareAndExport(t, "routers.dil", src, camel.Options{Format: camel.FormatXML})
	if err != nil {
		t.Fatalf("XML export failed: %v", err)
	}
	assertValidXML(t, xmlRes.Text)
	for _, want := range []string{
		`<wireTap id="tap" uri="direct:wiretap-tap"`,
		`<split id="sp" parallelProcessing="true">`,
		`<filter id="flt">`,
		`<choice id="cbr">`,
		`<multicast id="rcpt" parallelProcessing="true">`,
		`<aggregate id="agg" completionSize="5" completionTimeout="3000">`,
	} {
		if !strings.Contains(xmlRes.Text, want) {
			t.Errorf("XML missing %q:\n%s", want, xmlRes.Text)
		}
	}
}

func TestErrorHandlersAndCatch(t *testing.T) {
	src := `
flow err-flow {
  queue:orders as in
    -> https:https://pay.example.com/charge(httpMethod: "POST") as charge
         catch { queue:pay-fallback as payFb }
    -> https:https://ship.example.com/ship(httpMethod: "POST") as ship
         catch(maximumRedeliveries: 2, redeliveryDelay: 500) { queue:ship-retry-dlq as shipDlq }
    -> queue:ok as done

  on error(maximumRedeliveries: 3, redeliveryDelay: 1000, backoffMultiplier: 2, maximumRedeliveryDelay: 8000, handled: false, useOriginalMessage: true) as globalErr {
    deadletter(deadLetterQueue: "GLOBAL.DLQ") as gDlq
  }
}
`
	yamlRes, err := prepareAndExport(t, "errors.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("YAML export failed: %v", err)
	}
	assertValidYAML(t, yamlRes.Text)
	for _, want := range []string{
		"- onException:",
		"id: globalErr",
		`constant: "false"`,
		"maximumRedeliveries: 3",
		"redeliveryDelay: 1000",
		"backOffMultiplier: 2",
		"maximumRedeliveryDelay: 8000",
		"useOriginalMessage: true",
		"- doTry:",
		"doCatch:",
		"uri: seda:pay-fallback",
		"maximumRedeliveries: 2",
		"uri: seda:ship-retry-dlq",
	} {
		if !strings.Contains(yamlRes.Text, want) {
			t.Errorf("YAML missing %q:\n%s", want, yamlRes.Text)
		}
	}
	if !hasWarning(yamlRes.Warnings, camel.CodePartialMapping) {
		t.Errorf("expected partial-mapping warning for catch with redeliveries, got %+v", yamlRes.Warnings)
	}

	xmlRes, err := prepareAndExport(t, "errors.dil", src, camel.Options{Format: camel.FormatXML})
	if err != nil {
		t.Fatalf("XML export failed: %v", err)
	}
	assertValidXML(t, xmlRes.Text)
	for _, want := range []string{
		`<onException id="globalErr" useOriginalMessage="true">`,
		`<redeliveryPolicy maximumRedeliveries="3" redeliveryDelay="1000" backOffMultiplier="2" maximumRedeliveryDelay="8000"`,
		`<constant>false</constant>`,
		`<doTry id="try-charge">`,
		`<doCatch>`,
	} {
		if !strings.Contains(xmlRes.Text, want) {
			t.Errorf("XML missing %q:\n%s", want, xmlRes.Text)
		}
	}
}

func TestExpandedProcessorBlocksAndFlowSelection(t *testing.T) {
	src := `
processor enrich {
  parameters: [{name: "tag", type: "string", default: "alpha"}]
  steps: [
    {id: "stamp", uri: "setheader", options: {name: "X-Tag", language: "constant", value: {$param: "tag"}}},
    {id: "trace", uri: "logger", options: {loggingLevel: "INFO", expression: "Tagged ${header.X-Tag}"}}
  ]
}

flow first {
  flowlink as in
    -> processor:enrich(arguments: {tag: "beta"}) as call1
    -> queue:out1 as q1
}

flow second {
  flowlink-async as in2
    -> flowlink(targetFlowId: "first") as callFirst
    -> queue:out2 as q2
}
`
	res, err := prepareAndExport(t, "proc.dil", src, camel.Options{Format: camel.FormatYAML, Flow: "first"})
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	assertValidYAML(t, res.Text)
	if !strings.Contains(res.Text, "id: first") || strings.Contains(res.Text, "id: second") {
		t.Fatalf("expected only flow 'first':\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "constant: beta") || !strings.Contains(res.Text, "loggingLevel: INFO") {
		t.Fatalf("expected expanded processor block steps:\n%s", res.Text)
	}

	res2, err := prepareAndExport(t, "proc.dil", src, camel.Options{Format: camel.FormatYAML, Flow: "second"})
	if err != nil {
		t.Fatalf("export second failed: %v", err)
	}
	if !strings.Contains(res2.Text, "uri: seda:second") || !strings.Contains(res2.Text, "uri: direct:first") {
		t.Fatalf("unexpected flowlink URIs:\n%s", res2.Text)
	}

	_, err = prepareAndExport(t, "proc.dil", src, camel.Options{Flow: "nope"})
	if err == nil || !strings.Contains(err.Error(), `flow "nope" not found`) || !strings.Contains(err.Error(), "first") {
		t.Fatalf("expected missing flow error, got %v", err)
	}
}

func TestMultiFormatInputs(t *testing.T) {
	dilSrc := `
flow multi {
  queue:in as src
    -> setbody(language: "constant", expression: "ok") as sb
    -> queue:out as dst
}
`
	jsonBytes, err := dilformat.ToJSON("multi.dil", "", []byte(dilSrc))
	if err != nil {
		t.Fatal(err)
	}
	yamlBytes, err := dilformat.FromJSON(jsonBytes, dilformat.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	xmlBytes, err := dilformat.FromJSON(jsonBytes, dilformat.FormatXML)
	if err != nil {
		t.Fatal(err)
	}

	base, err := prepareAndExport(t, "multi.dil", dilSrc, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data string
	}{
		{"multi.json", string(jsonBytes)},
		{"multi.yaml", string(yamlBytes)},
		{"multi.xml", string(xmlBytes)},
	} {
		got, err := prepareAndExport(t, tc.name, tc.data, camel.Options{Format: camel.FormatYAML})
		if err != nil {
			t.Fatalf("%s export failed: %v", tc.name, err)
		}
		if got.Text != base.Text {
			t.Errorf("%s produced different Camel YAML:\ngot:\n%s\nwant:\n%s", tc.name, got.Text, base.Text)
		}
	}
}

func TestStrictModeAndUnsupportedStepsAndDIFOnlyFeatures(t *testing.T) {
	src := `
store cache { durable: false }

flow unsupported-demo(headers: "scoped", partitionBy: "${header.tenant}") {
  queue:in as qIn
    -[json]-> store:cache(operation: "put", key: "k") as st1
    -> queue:out as qOut
}
`
	res, err := prepareAndExport(t, "unsup.dil", src, camel.Options{Format: camel.FormatYAML, Strict: false})
	if err != nil {
		t.Fatalf("non-strict export failed: %v", err)
	}
	assertValidYAML(t, res.Text)
	if !hasWarning(res.Warnings, camel.CodeUnsupportedStep) {
		t.Errorf("expected unsupported-step warning, got %+v", res.Warnings)
	}
	difOnlyCount := 0
	for _, w := range res.Warnings {
		if w.Code == camel.CodeDIFOnlyFeature {
			difOnlyCount++
		}
	}
	if difOnlyCount < 3 {
		t.Errorf("expected dif-only-feature warnings for scoped headers, partitionBy, and typed link format; got %+v", res.Warnings)
	}
	if !strings.Contains(res.Text, "UNSUPPORTED DIF step") {
		t.Errorf("expected unsupported comment in YAML:\n%s", res.Text)
	}

	xmlRes, err := prepareAndExport(t, "unsup.dil", src, camel.Options{Format: camel.FormatXML, Strict: false})
	if err != nil {
		t.Fatalf("non-strict XML export failed: %v", err)
	}
	assertValidXML(t, xmlRes.Text)
	if !strings.Contains(xmlRes.Text, "<!-- UNSUPPORTED DIF step") {
		t.Errorf("expected XML comment for unsupported step:\n%s", xmlRes.Text)
	}

	_, err = prepareAndExport(t, "unsup.dil", src, camel.Options{Format: camel.FormatYAML, Strict: true})
	if err == nil || !strings.Contains(err.Error(), "strict export failed") || !strings.Contains(err.Error(), "store") {
		t.Fatalf("expected strict mode error, got %v", err)
	}
}

// TestSubscribeSourceIsNotExported: Camel has nothing like a subscription to
// a step of another route; strict export says so.
func TestSubscribeSourceIsNotExported(t *testing.T) {
	src := `
flow orders {
  queue:in as in
    -> setheader(name: "status", language: "constant", value: "new") as enrich
    -> queue:out as out
}

flow watch {
  subscribe:orders/enrich(name: "watch") as in
    -> log as seen
}
`
	res, err := prepareAndExport(t, "subscribe.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("non-strict export failed: %v", err)
	}
	assertValidYAML(t, res.Text)
	if !hasWarning(res.Warnings, camel.CodeUnsupportedStep) || !strings.Contains(res.Text, `UNSUPPORTED DIF source "in" (subscribe)`) {
		t.Errorf("want an unsupported-step warning and a comment for the subscribe source:\n%+v\n%s", res.Warnings, res.Text)
	}
	_, err = prepareAndExport(t, "subscribe.dil", src, camel.Options{Format: camel.FormatYAML, Strict: true})
	if err == nil || !strings.Contains(err.Error(), "strict export failed") || !strings.Contains(err.Error(), "subscribe source") || !strings.Contains(err.Error(), "wireTap") {
		t.Fatalf("expected strict mode to refuse the subscribe source, got %v", err)
	}
}

func TestStaticValidationBlocksExport(t *testing.T) {
	// xmltojson produces JSON; declaring -[xml]-> triggers a flowcheck link-format-mismatch error.
	badFlow := `
flow mismatch {
  queue:in as in
    -> xmltojson as toJson
    -[xml]-> queue:out as out
}
`
	_, err := prepareAndExport(t, "bad.dil", badFlow, camel.Options{Format: camel.FormatYAML})
	if err == nil || !strings.Contains(err.Error(), "static validation failed") {
		t.Fatalf("expected static validation failure before export, got %v", err)
	}
}

func TestSecurityNeverEmitsSecretsOrDecryptsENC(t *testing.T) {
	// Ensure DIF_ENCRYPTION_PASSWORD is NOT set and that ENC(...) values are NEVER
	// decrypted or leaked into either YAML, XML, or warnings.
	t.Setenv("DIF_ENCRYPTION_PASSWORD", "")

	const (
		encCipher    = "ENC(c2FsdA==|aXY=|Y2lwaGVyVGV4dFNlY3JldA==)"
		sftpPass     = "SFTP_SUPER_SECRET_991"
		sftpPhrase   = "PRIVATE_KEY_PHRASE_882"
		httpsPass    = "HTTPS_BASIC_SECRET_773"
		uriPass      = "URI_EMBEDDED_PASS_664"
		queryToken   = "QUERY_SECRET_TOKEN_555"
		sqlConnPass  = "DB_CONN_SECRET_446"
		sqlStepPass  = "SQL_DIRECT_PASS_337"
		trustPass    = "TRUSTSTORE_PASS_228"
		identityPass = "IDENTITY_PASS_119"
	)

	src := `
connection partnerSftp {
  type: "sftp"
  host: "sftp.partner.example"
  port: 22
  authentication: {
    username: "svc-user"
    password: "` + sftpPass + `"
    privateKey: "/keys/id_rsa"
    passphrase: "` + sftpPhrase + `"
  }
}

connection prodSql {
  type: "sql"
  dialect: "postgres"
  host: "db.internal"
  port: 5432
  database: "orders"
  authentication: {
    username: "dbuser"
    password: "` + sqlConnPass + `"
  }
}

connection apiConn {
  type: "https"
  url: "https://api.partner.example/v2"
  authentication: {
    username: "apiuser"
    password: "` + httpsPass + `"
  }
  tls: {
    trustStoreFile: "security/trust.p12"
    trustStorePassword: "` + trustPass + `"
  }
}

flow secret-audit {
  sftp:/inbox(connection: "partnerSftp") as sftpIn
    -> https:/orders(connection: "apiConn", httpMethod: "POST") as apiCall
    -> https:https://u:` + uriPass + `@legacy.example/hook?token=` + queryToken + `(httpMethod: "GET") as legacyCall
    -> sql(connectionType: "postgres", host: "db2.internal", database: "audit", username: "u2", password: "` + sqlStepPass + `", query: "SELECT 1") as sqlDirect
    -> sql2(connection: "prodSql", query: "SELECT 2") as sqlTyped
    -> setheader(name: "X-Enc", language: "constant", value: "` + encCipher + `") as encHdr
    -> sftp:sftp.archive.example/out(userName: "arch", password: "` + encCipher + `") as sftpOut
}

flow rest-tls {
  rest:/secure(method: "POST", serverIdentityPassword: "` + identityPass + `") as rSec
    -> queue:done as rDone
}
`
	secrets := []string{
		encCipher,
		"Y2lwaGVyVGV4dFNlY3JldA==",
		sftpPass,
		sftpPhrase,
		httpsPass,
		uriPass,
		queryToken,
		sqlConnPass,
		sqlStepPass,
		trustPass,
		identityPass,
	}

	for _, format := range []string{camel.FormatYAML, camel.FormatXML} {
		res, err := prepareAndExport(t, "secrets.dil", src, camel.Options{Format: format})
		if err != nil {
			t.Fatalf("%s export failed: %v", format, err)
		}
		if format == camel.FormatYAML {
			assertValidYAML(t, res.Text)
		} else {
			assertValidXML(t, res.Text)
		}

		// No secret value or ENC(...) ciphertext may appear anywhere in output or warnings.
		for _, secret := range secrets {
			if strings.Contains(res.Text, secret) {
				t.Errorf("%s output LEAKED secret %q!\n%s", format, secret, res.Text)
			}
			for _, w := range res.Warnings {
				if strings.Contains(w.Message, secret) {
					t.Errorf("%s warning LEAKED secret %q: %+v", format, secret, w)
				}
			}
		}

		// Placeholders MUST appear in generated output.
		for _, wantPH := range []string{
			"{{dif.sftpIn.password}}",
			"{{dif.sftpIn.privateKeyPassphrase}}",
			"{{dif.apiCall.authPassword}}",
			"{{dif.legacyCall.authPassword}}",
			"{{dif.legacyCall.token}}",
			"{{dif.encHdr.value}}",
			"{{dif.sftpOut.password}}",
		} {
			if !strings.Contains(res.Text, wantPH) {
				t.Errorf("%s missing expected placeholder %q:\n%s", format, wantPH, res.Text)
			}
		}

		// Warnings MUST include secret-placeholder entries.
		secretWarnCount := 0
		for _, w := range res.Warnings {
			if w.Code == camel.CodeSecretPlaceholder {
				secretWarnCount++
			}
		}
		if secretWarnCount < 8 {
			t.Errorf("%s expected at least 8 secret-placeholder warnings, got %d: %+v", format, secretWarnCount, res.Warnings)
		}
	}
}

func TestInlineXSLTAndVelocityRefWarning(t *testing.T) {
	src := `
resource myStyle {
  content: "<xsl:stylesheet version='1.0' xmlns:xsl='http://www.w3.org/1999/XSL/Transform'/>"
}
resource myTpl {
  content: "Hello $body"
}
flow refs {
  queue:in as in
    -> xslt:ref:myStyle as x1
    -> velocity:ref:myTpl as v1
    -> queue:out as out
}
`
	res, err := prepareAndExport(t, "refs.dil", src, camel.Options{Format: camel.FormatYAML})
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	assertValidYAML(t, res.Text)
	if !strings.Contains(res.Text, "uri: xslt:myStyle.xsl") || !strings.Contains(res.Text, "uri: velocity:myTpl.vm") {
		t.Fatalf("expected externalized resource URIs:\n%s", res.Text)
	}
	if !hasWarning(res.Warnings, camel.CodePartialMapping) {
		t.Errorf("expected partial-mapping warning for inline ref: resources, got %+v", res.Warnings)
	}
}
