package impl

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"dif/message"
	stepdef "dif/steps/definition"
)

// buildTestTextPDF constructs a minimal valid PDF 1.4 containing one page per
// entry in pages, each drawing its string with standard Helvetica font.
func buildTestTextPDF(pages ...string) []byte {
	var objs []string
	// Obj 1: Catalog, Obj 2: Pages, Obj 3: Helvetica Font
	var kids []string
	nextObj := 4
	var pageObjs []string
	for _, text := range pages {
		pageID := nextObj
		contentID := nextObj + 1
		nextObj += 2
		kids = append(kids, fmt.Sprintf("%d 0 R", pageID))
		esc := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(text)
		stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", esc)
		pageObjs = append(pageObjs,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", contentID),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		)
	}
	objs = append(objs,
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	)
	objs = append(objs, pageObjs...)
	return assemblePDF(objs, 1)
}

func assemblePDF(objs []string, rootID int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, rootID, xrefOff)
	return buf.Bytes()
}

func TestPDFToText(t *testing.T) {
	pdfBytes := buildTestTextPDF("Hello DIF PDF World", "Second Page Text")
	m := process(t, "pdftotext", nil, message.New(pdfBytes))
	if m[message.ContentType] != "text/plain" {
		t.Errorf("Content-Type = %v, want text/plain", m[message.ContentType])
	}
	got, ok := m[message.Body].(string)
	if !ok {
		t.Fatalf("body = %T, want string", m[message.Body])
	}
	if !strings.Contains(got, "Hello DIF PDF World") || !strings.Contains(got, "Second Page Text") {
		t.Errorf("extracted text = %q, want both pages", got)
	}
}

func TestPDFToTextErrors(t *testing.T) {
	p := mustProcessor(t, stepdef.Action, "pdftotext", nil).(stepdef.ActionProcessor)
	if _, err := p.Process(t.Context(), message.New("")); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty body: err = %v", err)
	}
	if _, err := p.Process(t.Context(), message.New("not a pdf document")); err == nil {
		t.Errorf("non-PDF body: expected error")
	}
	wantInvalid(t, stepdef.Action, "pdftotext", map[string]any{"unknown": true}, "unknown")
}
