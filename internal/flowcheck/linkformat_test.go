package flowcheck

import (
	"testing"

	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

func TestLinkFormatMismatchAndNarrowing(t *testing.T) {
	t.Run("family mismatch on chain link", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("tojson", "xmltojson", toJSON)
		g.step("out", "log", keep)
		g.link("in", "tojson")
		g.link("tojson", "out", stepdef.Link{Format: "xml", FormatFamily: stepdef.FamilyXML})
		got := g.check(&flowdef.Flow{})
		if got != "error link-format-mismatch tojson" {
			t.Fatalf("got %q, want %q", got, "error link-format-mismatch tojson")
		}
	})

	t.Run("named format conflict on same family", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("map1", "mapper", mapper(stepdef.FamilyJSON, "application/json", "OrderIn", stepdef.FamilyJSON, "application/json", "OrderOut"))
		g.step("out", "log", keep)
		g.link("in", "map1")
		g.link("map1", "out", stepdef.Link{Format: "OrderIn", FormatFamily: stepdef.FamilyJSON, FormatIdentity: "OrderIn"})
		got := g.check(&flowdef.Flow{})
		if got != "error link-format-mismatch map1" {
			t.Fatalf("got %q, want %q", got, "error link-format-mismatch map1")
		}
	})

	t.Run("matching named format and compatible built-in links", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("map1", "mapper", mapper(stepdef.FamilyJSON, "application/json", "OrderIn", stepdef.FamilyJSON, "application/json", "OrderOut"))
		g.step("a", "passthrough", keep)
		g.step("b", "passthrough", keep)
		g.step("out", "log", keep)
		g.link("in", "map1", stepdef.Link{Format: "OrderIn", FormatFamily: stepdef.FamilyJSON, FormatIdentity: "OrderIn"})
		g.link("map1", "a", stepdef.Link{Format: "OrderOut", FormatFamily: stepdef.FamilyJSON, FormatIdentity: "OrderOut"})
		g.link("a", "b", stepdef.Link{Format: "json", FormatFamily: stepdef.FamilyJSON})
		g.link("b", "out", stepdef.Link{Format: "text", FormatFamily: stepdef.FamilyText})
		if got := g.check(&flowdef.Flow{}); got != "" {
			t.Fatalf("expected no diagnostics, got %q", got)
		}
	})

	t.Run("narrowing after opaque step catches downstream mismatch", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("opaque", "custom", nil)
		g.step("needxml", "xslt", needsXML)
		g.link("in", "opaque")
		g.link("opaque", "needxml", stepdef.Link{Format: "json", FormatFamily: stepdef.FamilyJSON})
		got := g.check(&flowdef.Flow{})
		if got != "error body-mismatch needxml" {
			t.Fatalf("got %q, want %q", got, "error body-mismatch needxml")
		}
	})

	t.Run("narrowing named format after opaque step catches downstream format-mismatch", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("opaque", "custom", nil)
		g.step("m", "mapper", mapper(stepdef.FamilyJSON, "application/json", "OrderB", stepdef.FamilyJSON, "application/json", "OrderC"))
		g.link("in", "opaque")
		g.link("opaque", "m", stepdef.Link{Format: "OrderA", FormatFamily: stepdef.FamilyJSON, FormatIdentity: "OrderA"})
		got := g.check(&flowdef.Flow{})
		if got != "warning format-mismatch m" {
			t.Fatalf("got %q, want %q", got, "warning format-mismatch m")
		}
	})

	t.Run("router branch reports LinkIndex", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("tojson", "xmltojson", toJSON)
		g.step("r", "content", keep)
		g.step("a", "log", keep)
		g.step("b", "log", keep)
		g.link("in", "tojson")
		g.link("tojson", "r")
		g.link("r", "a", stepdef.Link{Rule: "when", Expression: "true", Format: "json", FormatFamily: stepdef.FamilyJSON})
		g.link("r", "b", stepdef.Link{Rule: "otherwise", Format: "xml", FormatFamily: stepdef.FamilyXML})
		ds := Check(&flowdef.Flow{ID: "f", Source: g.nodes["in"]}, func(n *flowdef.Node) *Effect { return g.effects[n.ID] })
		if len(ds) != 1 || ds[0].Code != CodeLinkFormatMismatch || ds[0].Step != "r" || ds[0].LinkIndex != 1 {
			t.Fatalf("got diagnostics %+v, want link-format-mismatch on r link 1", ds)
		}
	})

	t.Run("binary contradicts text link", func(t *testing.T) {
		g := newGraph()
		g.step("in", "timer:t", closedSource)
		g.step("zip", "zip", &Effect{Headers: stepdef.HeadersKeep, Body: stepdef.BodyType{Family: stepdef.FamilyBinary}})
		g.step("out", "log", keep)
		g.link("in", "zip")
		g.link("zip", "out", stepdef.Link{Format: "text", FormatFamily: stepdef.FamilyText})
		got := g.check(&flowdef.Flow{})
		if got != "error link-format-mismatch zip" {
			t.Fatalf("got %q, want %q", got, "error link-format-mismatch zip")
		}
	})
}
