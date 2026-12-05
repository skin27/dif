package impl

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

// TestMalformedBodyIsPermanent: a step that needs a JSON or XML body fails
// permanently when the body is not one, or does not validate; a failure of the
// step's own expression or stylesheet on a good body stays transient.
func TestMalformedBodyIsPermanent(t *testing.T) {
	const stop = `<xsl:stylesheet version="2.0" xmlns:xsl="http://www.w3.org/1999/XSL/Transform"><xsl:template match="/"><xsl:message terminate="yes">no way</xsl:message></xsl:template></xsl:stylesheet>`
	const brokenSchematron = `<schema xmlns="http://purl.oclc.org/dsdl/schematron"><pattern><rule context="a"><assert test="nofunction(1)">x</assert></rule></pattern></schema>`
	tests := []struct {
		name      string
		uri       string
		opts      map[string]any
		body      string
		permanent bool
	}{
		{"validate: not JSON", "validate", map[string]any{"schema": orderSchema}, "not json", true},
		{"validate: not valid", "validate", map[string]any{"schema": orderSchema}, `{"id": 0}`, true},
		{"jolt: not JSON", "jolt", map[string]any{"template": `[{"operation":"shift","spec":{"a":"b"}}]`}, "not json", true},
		{"jslt: not JSON", "jslt", map[string]any{"stylesheet": ".a"}, "not json", true},
		{"jslt: expression fails", "jslt", map[string]any{"stylesheet": "1 / 0"}, "{}", false},
		{"jsonata: not JSON", "jsonata", map[string]any{"query": "a"}, "not json", true},
		{"jsontoxml: not JSON", "jsontoxml", nil, "not json", true},
		{"jsontoxmlsimple: not JSON", "jsontoxmlsimple", nil, "not json", true},
		{"xmltojson: not XML", "xmltojson", nil, "not xml <", true},
		{"xmltojsonsimple: not XML", "xmltojsonsimple", nil, "not xml <", true},
		{"xslt: not XML", "xslt", map[string]any{"resource": xsltProducts}, "not xml <", true},
		{"xslt: stylesheet terminates", "xslt", map[string]any{"resource": stop}, "<a/>", false},
		{"schematron: not XML", "schematron", map[string]any{"resource": sectionSchema}, "not xml <", true},
		{"schematron: test fails to evaluate", "schematron", map[string]any{"resource": brokenSchematron}, "<a/>", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := mustProcessor(t, stepdef.Action, tt.uri, tt.opts).(stepdef.ActionProcessor)
			_, err := p.Process(context.Background(), message.New(tt.body))
			if err == nil {
				t.Fatal("want an error")
			}
			if got := stepdef.IsPermanent(err); got != tt.permanent {
				t.Errorf("IsPermanent(%v) = %v, want %v", err, got, tt.permanent)
			}
		})
	}

	t.Run("split: not JSON", func(t *testing.T) {
		r, err := newRouter(t, stepdef.Router, "split", map[string]any{"language": "jsonpath", "expression": "$.items"}, stepdef.Link{Rule: "split"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Route(context.Background(), message.New("not json"))
		if err == nil || !stepdef.IsPermanent(err) {
			t.Errorf("err = %v, want a permanent error", err)
		}
	})
}

// TestRefusedTargetIsPermanent: a target the policy refuses fails
// permanently; a granted target that does not answer fails transiently.
func TestRefusedTargetIsPermanent(t *testing.T) {
	granted := testServer(t, func(w http.ResponseWriter, _ *http.Request) {})
	grantedURL := granted.URL
	granted.Close() // nothing listens there now
	other := testServer(t, func(w http.ResponseWriter, _ *http.Request) {})
	ctx := guarded(t, map[string][]string{stepdef.NetConnect: {granted.Listener.Addr().String()}})
	a := newHTTPSActionT(t, "https:${header.url}", nil)

	tests := []struct {
		name      string
		url       string
		permanent bool
	}{
		{"refused", other.URL + "/x", true},
		{"granted, not answering", grantedURL + "/x", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := message.New("")
			m["url"] = tt.url
			_, err := a.Process(ctx, m)
			if err == nil {
				t.Fatal("want an error")
			}
			var ce *stepdef.CapabilityError
			if errors.As(err, &ce) != tt.permanent || stepdef.IsPermanent(err) != tt.permanent {
				t.Errorf("err = %v; want permanent and a *CapabilityError: %v", err, tt.permanent)
			}
		})
	}
}
