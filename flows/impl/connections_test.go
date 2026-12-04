package impl

import (
	"encoding/json"
	"strings"
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// connectionDoc is a flow whose action b has the URI and options, with the
// connections as dil.core.connections.
func connectionDoc(uri, options, connections string) string {
	steps := `{"id":"a","type":"source","links":{"link":{"id":"b","bound":"out"}}},` +
		`{"id":"b","type":"action","uri":"` + uri + `","options":` + options + `,"links":{"link":[{"id":"b","bound":"in"},{"id":"c","bound":"out"}]}},` +
		`{"id":"c","type":"sink","uri":"log","links":{"link":{"id":"c","bound":"in"}}}`
	return `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` + steps + `]}}}}},"core":{"connections":` + connections + `}}}`
}

const partnerSftp = `{"connection":{"id":"partner","name":"Partner","type":"sftp","host":"sftp.example","port":22,
	"authentication":{"username":"dif","password":"ENC(AA|BB|CC)"},"hostKeys":{"strict":true},"socketTimeout":"5000"}}`

func parseNodes(t *testing.T, doc string) (map[string]*flowdef.Node, error) {
	t.Helper()
	nodes := map[string]*flowdef.Node{}
	_, err := Parse([]byte(doc), Options{}, func(n *flowdef.Node) (stepdef.Processor, error) {
		nodes[n.ID] = n
		return noop{}, nil
	})
	return nodes, err
}

func TestTypedConnectionIsBound(t *testing.T) {
	nodes, err := parseNodes(t, connectionDoc("sftp:/in", `{"connection":"partner","fileName":"a.txt"}`, partnerSftp))
	if err != nil {
		t.Fatal(err)
	}
	b := nodes["b"]
	if _, has := b.Options["connection"]; has || b.Options["fileName"] != "a.txt" {
		t.Errorf("options = %v, want connection removed and the others kept", b.Options)
	}
	c, _ := b.Bindings[stepdef.ConnectionBinding].(*stepdef.Connection)
	if c == nil {
		t.Fatalf("bindings = %v, want the connection", b.Bindings)
	}
	want := map[string]any{
		"host": "sftp.example", "port": "22", "socketTimeout": "5000",
		"authentication.username": "dif", "authentication.password": "ENC(AA|BB|CC)", "hostKeys.strict": true,
	}
	if c.Name != "partner" || c.Kind != "sftp" || len(c.Fields) != len(want) {
		t.Errorf("connection = %+v", c)
	}
	for k, v := range want {
		if c.Fields[k] != v {
			t.Errorf("%s = %#v, want %#v", k, c.Fields[k], v)
		}
	}
	if _, has := nodes["c"].Bindings[stepdef.ConnectionBinding]; has {
		t.Error("a step without the option connection got one")
	}
}

func TestTypedConnectionIsChecked(t *testing.T) {
	for connection, want := range map[string]string{
		`{"id":"x","type":"ftp","host":"h"}`:                           `connection "x": type must be one of https, sftp`,
		`{"id":"x","type":"sftp","url":"https://h"}`:                   `connection "x": a sftp connection has no field url`,
		`{"id":"x","type":"sftp","tls":{"trustStoreFile":"t.p12"}}`:    `connection "x": a sftp connection has no field tls.trustStoreFile`,
		`{"id":"x","type":"sftp","authentication":{"user":"u"}}`:       `connection "x": a sftp connection has no field authentication.user`,
		`{"id":"x","type":"sftp","authentication":"u"}`:                `connection "x": authentication must be an object`,
		`{"id":"x","type":"sftp","port":"twenty-two"}`:                 `connection "x": field port must be a number`,
		`{"id":"x","type":"sftp","hostKeys":{"strict":"yes"}}`:         `connection "x": field hostKeys.strict must be a boolean`,
		`{"id":"x","type":"sftp","authentication":{"password":12345}}`: `connection "x": field authentication.password must be a string`,
		`{"id":"x","type":"sql","tls":{"implicit":true}}`:              `connection "x": a sql connection has no field tls.implicit`,
	} {
		doc := connectionDoc("log", `{}`, `{"connection":`+connection+`}`)
		_, err := parseNodes(t, doc)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %s", connection, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "12345") {
			t.Errorf("the error shows a value: %v", err)
		}
	}
}

func TestConnectionReferenceErrors(t *testing.T) {
	legacy := `{"connection":{"id":"old","type":"imaps","keys":{"host":"h"}}}`
	for _, tc := range []struct{ uri, options, connections, want string }{
		{"sftp:/in", `{"connection":"missing"}`, partnerSftp, `step b: connection "missing" not found in dil.core.connections`},
		{"imaps:", `{"connection":"old"}`, legacy, `step b: connection "old" has keys, the legacy form`},
		{"sftp:/in", `{"connection":7}`, partnerSftp, `step b: option connection must be the id of a connection`},
		{"sql2", `{"dataSource":"partner"}`, partnerSftp, `step b: connection "partner" is sftp; the step takes sql`},
	} {
		_, err := parseNodes(t, connectionDoc(tc.uri, tc.options, tc.connections))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: err = %v, want %s", tc.uri, tc.options, err, tc.want)
		}
	}
}

// A sql2 step gets the address and authentication of a typed sql connection
// as its option connection, as for a legacy one, and the rest as a binding.
func TestTypedSQLConnection(t *testing.T) {
	db := `{"connection":{"id":"db","type":"sql","dialect":"postgres","host":"h","port":5432,"database":"orders",
		"authentication":{"username":"u","password":"p"},"tls":{"enabled":true,"version":"TLSv1.3"},"connectTimeout":1000}}`
	for _, options := range []string{`{"dataSource":"db","query":"select 1"}`, `{"connection":"db","query":"select 1"}`} {
		nodes, err := parseNodes(t, connectionDoc("sql2", options, db))
		if err != nil {
			t.Fatal(err)
		}
		b := nodes["b"]
		var keys map[string]any
		if err := json.Unmarshal([]byte(b.Options["connection"].(string)), &keys); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"dbtype": "postgres", "dbname": "orders", "host": "h", "port": "5432", "username": "u", "password": "p"}
		if len(keys) != len(want) {
			t.Errorf("%s: keys = %v", options, keys)
		}
		for k, v := range want {
			if keys[k] != v {
				t.Errorf("%s: key %s = %v, want %v", options, k, keys[k], v)
			}
		}
		c, _ := b.Bindings[stepdef.ConnectionBinding].(*stepdef.Connection)
		if c == nil || len(c.Fields) != 3 || c.Fields["tls.enabled"] != true || c.Fields["tls.version"] != "TLSv1.3" || c.Fields["connectTimeout"] != "1000" {
			t.Errorf("%s: binding = %+v, want tls and timeouts only", options, c)
		}
	}
}

// Documents are written out again when imports are merged; both forms survive.
func TestConnectionRoundTrip(t *testing.T) {
	for _, in := range []string{
		`{"id":"a","name":"","type":"jdbc","keys":{}}`,
		`{"id":"b","name":"B","type":"sftp","host":"h","authentication":{"username":"u"}}`,
	} {
		var c dilConnection
		if err := json.Unmarshal([]byte(in), &c); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var again dilConnection
		if err := json.Unmarshal(out, &again); err != nil {
			t.Fatal(err)
		}
		if again.typed() != c.typed() || again.ID != c.ID || again.Type != c.Type || string(mustJSON(t, again.Fields)) != string(mustJSON(t, c.Fields)) {
			t.Errorf("%s became %s", in, out)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A reusable processor's action resolves its connection where it is declared.
func TestProcessorConnection(t *testing.T) {
	doc := `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` +
		`{"id":"a","type":"source","links":{"link":{"id":"b","bound":"out"}}},` +
		`{"id":"b","type":"action","uri":"processor:upload","links":{"link":[{"id":"b","bound":"in"},{"id":"c","bound":"out"}]}},` +
		`{"id":"c","type":"sink","uri":"log","links":{"link":{"id":"c","bound":"in"}}}]}}}}},` +
		`"core":{"connections":` + partnerSftp + `,` +
		`"processors":{"processor":{"name":"upload","parameters":[],"action":{"uri":"sftp:/out","options":{"connection":"partner"}}}}}}}`
	nodes, err := parseNodes(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := nodes["b"].Bindings[stepdef.ConnectionBinding].(*stepdef.Connection)
	if c == nil || c.Name != "partner" || c.Fields["host"] != "sftp.example" {
		t.Errorf("binding = %+v", c)
	}
	if _, has := nodes["b"].Options["connection"]; has {
		t.Errorf("options = %v", nodes["b"].Options)
	}

	param := strings.Replace(doc, `"name":"upload","parameters":[],"action":{"uri":"sftp:/out","options":{"connection":"partner"}}`,
		`"name":"upload","parameters":[{"name":"c","type":"string"}],"action":{"uri":"sftp:/out","options":{"connection":{"$param":"c"}}}`, 1)
	d, err := DecodeDocument([]byte(param))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ProcessorChecks(); err == nil || !strings.Contains(err.Error(), `processor "upload": option connection cannot be a parameter`) {
		t.Errorf("err = %v", err)
	}
}

func TestHTTPSSourceHandlerConnections(t *testing.T) {
	doc := `{
		"dil": {
			"integrations": {"integration": {"flows": {"flow": {
				"id": "f",
				"steps": {"step": [
					{
						"id": "src",
						"type": "source",
						"uri": "https://0.0.0.0:9001/in",
						"options": {"handlers": "c_basic, c_mtls"},
						"blocks": {"block": [{"id": "c_basic", "type": "connection"}, {"id": "c_mtls", "type": "connection"}]},
						"links": {"link": {"id": "l1", "bound": "out"}}
					},
					{
						"id": "sink",
						"type": "sink",
						"uri": "log",
						"links": {"link": {"id": "l1", "bound": "in"}}
					}
				]}
			}}}},
			"core": {"connections": {"connection": [
				{"id": "c_basic", "name": "basic", "type": "basic", "keys": {"path": "/in", "username": "tester", "password": "ENC(AA|BB|CC)"}},
				{"id": "c_mtls", "name": "mutualssl", "type": "mutualssl", "keys": {"certificate": "data:application/x-pkcs12;base64,QQ==", "password": "ENC(DD|EE|FF)"}}
			]}}
		}
	}`
	nodes, err := parseNodes(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	src := nodes["src"]
	if _, has := src.Options["handlers"]; has {
		t.Errorf("handlers option should be removed after resolution, got %v", src.Options)
	}
	want := map[string]any{
		"authUsername":             "tester",
		"authPassword":             "ENC(AA|BB|CC)",
		"clientTrustStore":         "data:application/x-pkcs12;base64,QQ==",
		"clientTrustStorePassword": "ENC(DD|EE|FF)",
	}
	for k, v := range want {
		if src.Options[k] != v {
			t.Errorf("option %s = %#v, want %#v", k, src.Options[k], v)
		}
	}
}

func TestHTTPSActionMutualSSLConnection(t *testing.T) {
	conn := `{"connection":{"id":"s1_mutualssl","name":"mutualssl","type":"mutualssl","keys":{"certificate":"data:application/x-pkcs12;base64,QQ==","password":"ENC(AA|BB|CC)"}}}`
	for _, tc := range []struct {
		name    string
		stepTyp string
		opts    string
	}{
		{"action MutualSSL", "action", `{"authMethod":"MutualSSL","sslContextParameters":"#s1_mutualssl"}`},
		{"action mutualTls", "action", `{"mutualTls":true,"sslContextParameters":"#s1_mutualssl"}`},
		{"sink MutualSSL", "sink", `{"authMethod":"MutualSSL","sslContextParameters":"#s1_mutualssl"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc string
			if tc.stepTyp == "sink" {
				doc = `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` +
					`{"id":"a","type":"source","links":{"link":{"id":"b","bound":"out"}}},` +
					`{"id":"b","type":"sink","uri":"https:https://example.com/x","options":` + tc.opts + `,"blocks":{"block":{"id":"s1_mutualssl","type":"connection"}},"links":{"link":{"id":"b","bound":"in"}}}]}}}}},` +
					`"core":{"connections":` + conn + `}}}`
			} else {
				doc = connectionDoc("https:${header.url}", tc.opts, conn)
			}
			nodes, err := parseNodes(t, doc)
			if err != nil {
				t.Fatal(err)
			}
			b := nodes["b"]
			if _, has := b.Options["sslContextParameters"]; has {
				t.Errorf("sslContextParameters should be removed after resolution, got %v", b.Options)
			}
			if b.Options["clientIdentity"] != "data:application/x-pkcs12;base64,QQ==" || b.Options["clientIdentityPassword"] != "ENC(AA|BB|CC)" {
				t.Errorf("resolved options = %v", b.Options)
			}
		})
	}

	// Non-MutualSSL https action with legacy #sslContext without a core connection still parses.
	nodes, err := parseNodes(t, connectionDoc("https://example.com/x", `{"authMethod":"None","sslContextParameters":"#sslContext"}`, `{}`))
	if err != nil {
		t.Fatalf("legacy #sslContext with authMethod None failed: %v", err)
	}
	if nodes["b"].Options["sslContextParameters"] != "#sslContext" {
		t.Errorf("legacy #sslContext was modified: %v", nodes["b"].Options)
	}
}

func TestHTTPSConnectionErrors(t *testing.T) {
	sourceDoc := func(opts, conns string) string {
		return `{"dil":{"integrations":{"integration":{"flows":{"flow":{"id":"f","steps":{"step":[` +
			`{"id":"a","type":"source","uri":"https://0.0.0.0:9001/x","options":` + opts + `,"links":{"link":{"id":"b","bound":"out"}}},` +
			`{"id":"b","type":"sink","uri":"log","links":{"link":{"id":"b","bound":"in"}}}]}}}}},` +
			`"core":{"connections":` + conns + `}}}`
	}
	for _, tc := range []struct {
		name, doc, want string
	}{
		{"missing source handler", sourceDoc(`{"handlers":"missing"}`, `{}`), `connection "missing" not found`},
		{"typed conn as source handler", sourceDoc(`{"handlers":"partner"}`, partnerSftp), `https source handler takes a basic or mutualssl connection`},
		{"wrong legacy type as source handler", sourceDoc(`{"handlers":"db"}`, `{"connection":{"id":"db","type":"jdbc","keys":{}}}`), `https source handler takes basic or mutualssl`},
		{"basic without username", sourceDoc(`{"handlers":"b1"}`, `{"connection":{"id":"b1","type":"basic","keys":{"password":"pw"}}}`), `basic connection requires keys.username`},
		{"mutualssl without cert", sourceDoc(`{"handlers":"m1"}`, `{"connection":{"id":"m1","type":"mutualssl","keys":{"password":"pw"}}}`), `mutualssl connection requires keys.certificate`},
		{"missing outbound mutualssl", connectionDoc("https://example.com/x", `{"authMethod":"MutualSSL","sslContextParameters":"#missing"}`, `{}`), `connection "missing" not found`},
		{"wrong type outbound mutualssl", connectionDoc("https://example.com/x", `{"authMethod":"MutualSSL","sslContextParameters":"#b1"}`, `{"connection":{"id":"b1","type":"basic","keys":{"username":"u","password":"p"}}}`), `MutualSSL requires a mutualssl connection`},
		{"outbound mutualssl without cert", connectionDoc("https://example.com/x", `{"authMethod":"MutualSSL","sslContextParameters":"#m1"}`, `{"connection":{"id":"m1","type":"mutualssl","keys":{"password":"p"}}}`), `mutualssl connection requires keys.certificate`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseNodes(t, tc.doc); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestAIConnections(t *testing.T) {
	t.Run("langchain4jchat", func(t *testing.T) {
		conn := `{"connection":{"id":"c1","name":"langchain4jchat","type":"langchain4jchat","keys":{"apikey":"ENC(AA|BB|CC)","modelname":"gemini-3-flash-preview","timeout":"10"}}}`
		doc := connectionDoc("langchain4jchat", `{"chatModel":"c1"}`, conn)
		nodes, err := parseNodes(t, doc)
		if err != nil {
			t.Fatal(err)
		}
		b := nodes["b"]
		if _, has := b.Options["chatModel"]; has {
			t.Errorf("chatModel should be removed after resolution, got %v", b.Options)
		}
		if b.Options["apiKey"] != "ENC(AA|BB|CC)" || b.Options["model"] != "gemini-3-flash-preview" || b.Options["timeout"] != "10" {
			t.Errorf("resolved options = %v", b.Options)
		}
		d, err := DecodeDocument([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		plans, err := d.Plans(nil)
		if err != nil || len(plans) != 1 {
			t.Fatalf("plans = %v, err = %v", plans, err)
		}
		foundRef := false
		for _, ref := range plans[0].References {
			if ref.Step == "b" && ref.Kind == "connection" && ref.Name == "c1" {
				foundRef = true
			}
		}
		if !foundRef {
			t.Errorf("expected connection reference for c1 in %+v", plans[0].References)
		}
	})

	t.Run("langchain4jagent", func(t *testing.T) {
		conn := `{"connection":{"id":"a1","name":"langchain4jagent","type":"langchain4jagent","keys":{"apikey":"ENC(AA|BB|CC)","websearchapikey":"ENC(DD|EE|FF)","modelname":"gemini-3-flash-preview","timeout":"10"}}}`
		doc := connectionDoc("langchain4jagent", `{"agent":"a1","memoryId":"${header.UUID}","websearchapikey":"ENC(STEP|KEY|VAL)"}`, conn)
		nodes, err := parseNodes(t, doc)
		if err != nil {
			t.Fatal(err)
		}
		b := nodes["b"]
		if _, has := b.Options["agent"]; has {
			t.Errorf("agent should be removed after resolution, got %v", b.Options)
		}
		// Step-level websearchapikey wins over connection default; apiKey/model/timeout come from connection.
		if b.Options["apiKey"] != "ENC(AA|BB|CC)" || b.Options["websearchapikey"] != "ENC(STEP|KEY|VAL)" || b.Options["model"] != "gemini-3-flash-preview" {
			t.Errorf("resolved options = %v", b.Options)
		}
	})

	t.Run("springaichat", func(t *testing.T) {
		conn := `{"connection":{"id":"s1","name":"springai","type":"springai","keys":{"apikey":"ENC(AA|BB|CC)","modelname":"gemini-3-flash-preview","temperature":"0.7"}}}`
		doc := connectionDoc("springaichat", `{"chatModel":"s1","systemMessage":"json only"}`, conn)
		nodes, err := parseNodes(t, doc)
		if err != nil {
			t.Fatal(err)
		}
		b := nodes["b"]
		if _, has := b.Options["chatModel"]; has {
			t.Errorf("chatModel should be removed after resolution, got %v", b.Options)
		}
		if b.Options["apiKey"] != "ENC(AA|BB|CC)" || b.Options["model"] != "gemini-3-flash-preview" || b.Options["temperature"] != "0.7" || b.Options["systemMessage"] != "json only" {
			t.Errorf("resolved options = %v", b.Options)
		}
	})

	t.Run("errors", func(t *testing.T) {
		for _, tc := range []struct{ uri, opts, conns, want string }{
			{"langchain4jchat", `{"chatModel":"missing"}`, `{}`, `connection "missing" not found`},
			{"langchain4jagent", `{"agent":"wrong"}`, `{"connection":{"id":"wrong","type":"springai","keys":{}}}`, `requires a langchain4jagent connection`},
			{"springaichat", `{"chatModel":"partner"}`, partnerSftp, `requires a springai connection`},
		} {
			if _, err := parseNodes(t, connectionDoc(tc.uri, tc.opts, tc.conns)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s %s: err = %v, want containing %q", tc.uri, tc.opts, err, tc.want)
			}
		}
	})
}
