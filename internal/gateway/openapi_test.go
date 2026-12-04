package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenAPIDescription(t *testing.T) {
	rec := httptest.NewRecorder()
	ServeOpenAPI(rec, httptest.NewRequest("GET", "/openapi.json", nil))
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "application/json" {
		t.Fatalf("%d as %q", rec.Code, ct)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["openapi"] != "3.0.3" {
		t.Errorf("openapi %v", doc["openapi"])
	}
	// Every reference names something the description has.
	refs := 0
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if ref, ok := e.(string); ok && k == "$ref" {
					refs++
					var at any = doc
					for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
						m, _ := at.(map[string]any)
						at = m[part]
					}
					if !strings.HasPrefix(ref, "#/") || at == nil {
						t.Errorf("reference %s names nothing", ref)
					}
				}
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(doc)
	if refs == 0 {
		t.Error("no references found")
	}
}

func TestDocsPage(t *testing.T) {
	rec := httptest.NewRecorder()
	ServeDocs(rec, httptest.NewRequest("GET", "/docs", nil))
	body := rec.Body.String()
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/html; charset=utf-8" {
		t.Fatalf("%d as %q", rec.Code, ct)
	}
	for _, want := range []string{swaggerUI + "swagger-ui-bundle.js", swaggerUI + "swagger-ui.css", swaggerUIScript, swaggerUIStyle, `url: "openapi.json"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	// The policy allows the one inline script of the page, as it is served.
	_, script, _ := strings.Cut(body, "<script>")
	script, _, found := strings.Cut(script, "</script>")
	sum := sha256.Sum256([]byte(script))
	policy := rec.Header().Get("Content-Security-Policy")
	if !found || !strings.Contains(policy, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Errorf("the policy %q does not allow the script of the page", policy)
	}
	if !strings.Contains(policy, "connect-src 'self'") || strings.Contains(policy, "unsafe-eval") {
		t.Errorf("policy %q", policy)
	}
}
