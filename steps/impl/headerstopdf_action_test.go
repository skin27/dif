package impl

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"dif/message"
	stepdef "dif/steps/definition"
)

// buildTestAcroFormPDF builds a minimal valid PDF 1.4 with AcroForm text fields
// suitable for pdfcpu FillForm / ExportForm.
func buildTestAcroFormPDF(fieldNames ...string) []byte {
	// Obj 1: Catalog, Obj 2: Pages, Obj 3: Page, Obj 4: Helvetica Font, Obj 5: Empty Content Stream
	// Obj 6..: Field widget annotations
	var fieldRefs []string
	var fieldObjs []string
	startID := 6
	for i, name := range fieldNames {
		id := startID + i
		fieldRefs = append(fieldRefs, fmt.Sprintf("%d 0 R", id))
		y1 := 700 - i*30
		y2 := y1 + 20
		fieldObjs = append(fieldObjs, fmt.Sprintf(
			"<< /Type /Annot /Subtype /Widget /FT /Tx /T (%s) /V () /Rect [72 %d 300 %d] /P 3 0 R /DA (/Helv 12 Tf 0 g) >>",
			name, y1, y2,
		))
	}
	refs := strings.Join(fieldRefs, " ")
	objs := []string{
		fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [%s] /NeedAppearances true /DR << /Font << /Helv 4 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>", refs),
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /Helv 4 0 R >> >> /Contents 5 0 R /Annots [%s] >>", refs),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		"<< /Length 36 >>\nstream\nBT /Helv 12 Tf 72 750 Td (Form) Tj ET\nendstream",
	}
	objs = append(objs, fieldObjs...)
	return assemblePDF(objs, 1)
}

func TestHeadersToPdfAndPDFToTextRoundTrip(t *testing.T) {
	tpl := buildTestAcroFormPDF("invoice", "date", "company", "city")

	// Serve template over a local HTTP server (matching CB_HeadersToPdfForm.json flow shape).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tenant") != "regressiontests" {
			http.Error(w, "missing tenant", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(tpl)
	}))
	defer srv.Close()

	uri := "headerstopdf:" + srv.URL + "/pdfs/6a9ec5e08bd12900110000e6?tenant=regressiontests&uuid=2a9fcaac"
	msg := message.New("")
	msg["invoice"] = "1234567890"
	msg["date"] = "1-1-1970"
	msg["company"] = "International Business Machines"
	msg["city"] = "San Francisco"
	msg["ignoredHeader"] = "not-a-field"

	out := process(t, uri, nil, msg)
	if out[message.ContentType] != "application/pdf" {
		t.Errorf("Content-Type = %v, want application/pdf", out[message.ContentType])
	}
	filledPDF, ok := out[message.Body].([]byte)
	if !ok || !bytes.HasPrefix(filledPDF, []byte("%PDF-")) {
		t.Fatalf("expected PDF bytes, got %T len=%d", out[message.Body], len(filledPDF))
	}

	// Verify fields via pdfcpu ExportForm.
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true
	fg, err := api.ExportForm(t.Context(), bytes.NewReader(filledPDF), "filled.pdf", conf)
	if err != nil {
		t.Fatalf("ExportForm on filled PDF: %v", err)
	}
	gotFields := map[string]string{}
	for _, tf := range fg.Forms[0].TextFields {
		gotFields[tf.Name] = tf.Value
	}
	for _, df := range fg.Forms[0].DateFields {
		gotFields[df.Name] = df.Value
	}
	for k, want := range map[string]string{
		"invoice": "1234567890",
		"date":    "1-1-1970",
		"company": "International Business Machines",
		"city":    "San Francisco",
	} {
		if gotFields[k] != want {
			t.Errorf("field %q = %q, want %q", k, gotFields[k], want)
		}
	}

	// Verify round-trip through pdftotext (matching CB_HeadersToPdfForm.json!).
	txtMsg := process(t, "pdftotext", nil, message.New(filledPDF))
	if txtMsg[message.ContentType] != "text/plain" {
		t.Errorf("pdftotext Content-Type = %v", txtMsg[message.ContentType])
	}
	txt := txtMsg[message.Body].(string)
	for _, want := range []string{"Form", "1234567890", "1-1-1970", "International Business Machines", "San Francisco"} {
		if !strings.Contains(txt, want) {
			t.Errorf("pdftotext output %q missing %q", txt, want)
		}
	}
}

type denyKindGuard string

func (g denyKindGuard) Permit(c stepdef.Capability) error {
	if c.Kind == string(g) {
		return errors.New("policy denied " + c.Kind)
	}
	return nil
}

func TestHeadersToPdfFromFileAndResourceAndGuard(t *testing.T) {
	tpl := buildTestAcroFormPDF("invoice", "city")

	t.Run("local file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "form.pdf")
		if err := os.WriteFile(f, tpl, 0600); err != nil {
			t.Fatal(err)
		}
		m := message.New("")
		m["invoice"] = "INV-42"
		m["city"] = "Amsterdam"
		out := process(t, "headerstopdf", map[string]any{"path": f, "lockFields": true}, m)
		txt := process(t, "pdftotext", nil, out)[message.Body].(string)
		if !strings.Contains(txt, "INV-42") || !strings.Contains(txt, "Amsterdam") {
			t.Errorf("filled text = %q", txt)
		}

		// Verify FSRead guard enforcement.
		p := mustProcessor(t, stepdef.Action, "headerstopdf", map[string]any{"path": f}).(stepdef.ActionProcessor)
		denyCtx := stepdef.WithCapabilityGuard(t.Context(), denyKindGuard(stepdef.FSRead))
		if _, err := p.Process(denyCtx, message.New("")); err == nil || !strings.Contains(err.Error(), "policy denied") {
			t.Errorf("expected guard denial, got %v", err)
		}
	})

	t.Run("inline base64 resource", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString(tpl)
		m := message.New("")
		m["invoice"] = "RES-99"
		out := process(t, "headerstopdf", map[string]any{"resource": b64}, m)
		txt := process(t, "pdftotext", nil, out)[message.Body].(string)
		if !strings.Contains(txt, "RES-99") {
			t.Errorf("filled text = %q", txt)
		}
	})

	t.Run("http guard enforcement", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(tpl)
		}))
		defer srv.Close()

		p := mustProcessor(t, stepdef.Action, "headerstopdf:"+srv.URL+"/tpl.pdf", nil).(stepdef.ActionProcessor)
		denyCtx := stepdef.WithCapabilityGuard(context.Background(), denyKindGuard(stepdef.NetConnect))
		if _, err := p.Process(denyCtx, message.New("")); err == nil || !strings.Contains(err.Error(), "policy denied") {
			t.Errorf("expected net.connect guard denial, got %v", err)
		}
	})

	t.Run("errors and capabilities", func(t *testing.T) {
		wantInvalid(t, stepdef.Action, "headerstopdf", nil, "set one of the options path")
		wantInvalid(t, stepdef.Action, "headerstopdf", map[string]any{"resource": "not-valid-base64!!!"}, "option resource")

		srv404 := httptest.NewServer(http.NotFoundHandler())
		defer srv404.Close()
		p := mustProcessor(t, stepdef.Action, "headerstopdf:"+srv404.URL+"/missing.pdf", nil).(stepdef.ActionProcessor)
		if _, err := p.Process(t.Context(), message.New("")); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Errorf("404: err = %v", err)
		}

		if caps := headersToPdfCapabilities(stepdef.Params{"path": "http://nginx:8080/pdfs/1"}); len(caps) != 1 || caps[0].Kind != stepdef.NetConnect || caps[0].Target != "nginx:8080" {
			t.Errorf("http caps = %+v", caps)
		}
		if caps := headersToPdfCapabilities(stepdef.Params{"path": "/tmp/form.pdf"}); len(caps) != 1 || caps[0].Kind != stepdef.FSRead {
			t.Errorf("file caps = %+v", caps)
		}
		if caps := headersToPdfCapabilities(stepdef.Params{}); len(caps) != 0 {
			t.Errorf("inline caps = %+v", caps)
		}
	})
}
