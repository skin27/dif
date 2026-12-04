package impl

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/ledongthuc/pdf"

	"dif/message"
	stepdef "dif/steps/definition"
)

// pdfToTextAction extracts plain text from a PDF document in the message body
// (github.com/ledongthuc/pdf), including both page content streams and
// populated AcroForm field values.
type pdfToTextAction struct{}

func newPDFToTextAction(_ string, _ stepdef.Params) (stepdef.Processor, error) {
	return pdfToTextAction{}, nil
}

func (pdfToTextAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	body := bytesOf(m[message.Body])
	if len(body) == 0 {
		return nil, fmt.Errorf("pdftotext: body is empty")
	}
	text, err := extractPDFText(body)
	if err != nil {
		return nil, fmt.Errorf("pdftotext: %w", err)
	}
	m[message.Body] = text
	m[message.ContentType] = "text/plain"
	return m, nil
}

func extractPDFText(data []byte) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("invalid PDF: %v", r)
		}
	}()

	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("body is not a valid PDF: %w", err)
	}

	var parts []string
	numPages := reader.NumPage()
	fonts := make(map[string]*pdf.Font)
	for i := 1; i <= numPages; i++ {
		p := reader.Page(i)
		if p.V.IsNull() {
			continue
		}
		if p.V.Key("Contents").Kind() != pdf.Null {
			txt, err := p.GetPlainText(fonts)
			if err != nil {
				return "", fmt.Errorf("page %d: %w", i, err)
			}
			if trimmed := strings.TrimSpace(txt); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}

	// Also extract populated AcroForm field values (such as those written by
	// headerstopdf) when they are not already present in the page content text.
	pageText := strings.Join(parts, "\n")
	var formVals []string
	seen := map[string]bool{}
	collectFormValues(reader.Trailer().Key("Root").Key("AcroForm").Key("Fields"), &formVals, seen)
	for i := 1; i <= numPages; i++ {
		p := reader.Page(i)
		if !p.V.IsNull() {
			collectFormValues(p.V.Key("Annots"), &formVals, seen)
		}
	}
	for _, v := range formVals {
		if !strings.Contains(pageText, v) {
			parts = append(parts, v)
		}
	}

	return strings.Join(parts, "\n"), nil
}

func collectFormValues(arr pdf.Value, out *[]string, seen map[string]bool) {
	if arr.Kind() != pdf.Array {
		return
	}
	for i := 0; i < arr.Len(); i++ {
		collectFieldValue(arr.Index(i), "", out, seen, 0)
	}
}

func collectFieldValue(field pdf.Value, parentName string, out *[]string, seen map[string]bool, depth int) {
	if depth > 32 || field.Kind() != pdf.Dict {
		return
	}
	name := parentName
	if t := field.Key("T"); t.Kind() == pdf.String {
		if s := strings.TrimSpace(t.Text()); s != "" {
			if name != "" {
				name += "." + s
			} else {
				name = s
			}
		}
	}
	if v := field.Key("V"); !v.IsNull() {
		var val string
		switch v.Kind() {
		case pdf.String:
			val = strings.TrimSpace(v.Text())
		case pdf.Name:
			if n := v.Name(); n != "" && !strings.EqualFold(n, "Off") {
				val = n
			}
		}
		if val != "" {
			dedupKey := name + "\x00" + val
			if !seen[dedupKey] {
				seen[dedupKey] = true
				*out = append(*out, val)
			}
		}
	}
	if kids := field.Key("Kids"); kids.Kind() == pdf.Array {
		for i := 0; i < kids.Len(); i++ {
			collectFieldValue(kids.Index(i), name, out, seen, depth+1)
		}
	}
}
