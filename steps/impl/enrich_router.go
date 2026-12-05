package impl

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// enrichRouter enriches the message (content enricher): a copy goes along
// the link with rule "enrich", what comes out is merged into the message, and
// the message continues along the other link. enrichType decides the merge:
//
//   - override: the enrich route's outcome (body and headers) replaces the message
//   - xml: the outcome's root element is appended to the message's root element
//   - json: the members of the outcome's object are set in the message's object
//   - zip: the outcome's body is added as a new entry in the message's ZIP archive
//   - attachment: the outcome's body is attached as attachment.<name> and listed in attachments
//
// For xml, json, zip and attachment the message keeps its own headers. When the
// enrich route fails, the message fails with that error (useErrorRoute, so the
// flow's error route can take it); otherwise it continues unenriched and the
// error is logged.
type enrichRouter struct {
	id                 string
	enrich, main       int
	merge              func(ctx context.Context, m, enrichment message.Message) (message.Message, error)
	failOnEnrichError  bool
	policy             stepdef.ParallelPolicy
	attachmentName     string
	attachmentNameExpr *expression
	fileName           string
	fileNameExpr       *expression
}

func (r enrichRouter) ParallelPolicy() stepdef.ParallelPolicy { return r.policy }

func newEnrichRouter(id string, p stepdef.Params) (stepdef.Processor, error) {
	r := enrichRouter{
		id:                id,
		enrich:            -1,
		main:              -1,
		failOnEnrichError: p["useErrorRoute"].(bool),
		policy:            parallelPolicy(p),
		attachmentName:    optString(p, "attachmentName"),
		fileName:          optString(p, "fileName"),
	}
	if strings.Contains(r.attachmentName, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", r.attachmentName)
		if err != nil {
			return nil, fmt.Errorf("option attachmentName: %w", err)
		}
		r.attachmentNameExpr = &x
	}
	if strings.Contains(r.fileName, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", r.fileName)
		if err != nil {
			return nil, fmt.Errorf("option fileName: %w", err)
		}
		r.fileNameExpr = &x
	}
	for i, l := range p[stepdef.Links].([]stepdef.Link) {
		target := &r.main
		if l.Rule == "enrich" {
			target = &r.enrich
		}
		if *target >= 0 {
			return nil, fmt.Errorf("needs one outbound link with rule enrich and one without, has more")
		}
		*target = i
	}
	if r.enrich < 0 || r.main < 0 {
		return nil, fmt.Errorf("needs one outbound link with rule enrich and one without")
	}
	kind := p["enrichType"]
	for _, older := range []string{"enrichFileType", "enrichMethod"} { // the last one set wins
		if v, ok := p[older]; ok {
			kind = v
		}
	}
	switch kind {
	case "override":
		r.merge = func(_ context.Context, _, e message.Message) (message.Message, error) { return e, nil }
	case "xml":
		r.merge = mergeBody(appendXMLRoot)
	case "json":
		r.merge = mergeBody(mergeJSONObjects)
	case "zip":
		r.merge = r.mergeZip
	case "attachment":
		r.merge = r.mergeAttachment
	}
	return r, nil
}

func (r enrichRouter) Route(_ context.Context, m message.Message) ([]stepdef.Route, error) {
	return []stepdef.Route{{Next: r.enrich, Message: m.Copy()}}, nil
}

func (r enrichRouter) Gather(ctx context.Context, m message.Message, outcomes []stepdef.Outcome) ([]stepdef.Route, error) {
	o := outcomes[0]
	if o.Err != nil {
		if r.failOnEnrichError {
			return nil, o.Err
		}
		stepdef.Logger(ctx).Warn("enrichment failed, the message continues without it", append([]any{stepdef.LogStep, r.id, stepdef.ErrorAttr(o.Err)}, stepdef.MessageAttrs(m)...)...)
		return []stepdef.Route{{Next: r.main, Message: m}}, nil
	}
	merged, err := r.merge(ctx, m, o.Message)
	if err != nil {
		return nil, fmt.Errorf("enrichment: %w", err)
	}
	return []stepdef.Route{{Next: r.main, Message: merged}}, nil
}

// mergeBody returns a merge that sets the message's body to merge of its body
// and the enrichment's.
func mergeBody(merge func(body, enrichment []byte) (string, error)) func(ctx context.Context, m, e message.Message) (message.Message, error) {
	return func(_ context.Context, m, e message.Message) (message.Message, error) {
		body, err := merge(bytesOf(m[message.Body]), bytesOf(e[message.Body]))
		if err != nil {
			return nil, err
		}
		m[message.Body] = body
		return m, nil
	}
}

func (r enrichRouter) evalName(ctx context.Context, e message.Message, static string, expr *expression) (string, error) {
	if expr != nil {
		return expr.eval(e, ctx)
	}
	return static, nil
}

// mergeZip adds the enrichment's body as a new entry in the message's ZIP
// archive (packaging the original body as the first entry if it is not yet a
// ZIP archive).
func (r enrichRouter) mergeZip(ctx context.Context, m, e message.Message) (message.Message, error) {
	orig := bytesOf(m[message.Body])
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	if zr, err := zip.NewReader(bytes.NewReader(orig), int64(len(orig))); err == nil {
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			w, err := zw.Create(f.Name)
			if err != nil {
				rc.Close()
				return nil, err
			}
			// As unzip, an entry may expand to at most maxBodySize.
			n, copyErr := io.Copy(w, io.LimitReader(rc, maxBodySize+1))
			rc.Close()
			if copyErr == nil && n > maxBodySize {
				copyErr = tooLarge("zip entry "+f.Name, maxBodySize)
			}
			if copyErr != nil {
				return nil, copyErr
			}
		}
	} else {
		firstName := firstNonEmpty(m[FileName], m["CamelFileName"], m[message.TraceID])
		if firstName == "" {
			firstName = "original"
		}
		w, err := zw.Create(firstName)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(orig); err != nil {
			return nil, err
		}
	}

	attOpt, err := r.evalName(ctx, e, r.attachmentName, r.attachmentNameExpr)
	if err != nil {
		return nil, fmt.Errorf("option attachmentName: %w", err)
	}
	fileOpt, err := r.evalName(ctx, e, r.fileName, r.fileNameExpr)
	if err != nil {
		return nil, fmt.Errorf("option fileName: %w", err)
	}
	// Prefer a file name the enrich branch explicitly set (changed from m).
	entryName := ""
	if fn, _ := e[FileName].(string); fn != "" && fn != m[FileName] {
		entryName = fn
	} else if cfn, _ := e["CamelFileName"].(string); cfn != "" && cfn != m["CamelFileName"] {
		entryName = cfn
	} else {
		entryName = firstNonEmpty(e[FileName], e["CamelFileName"], attOpt, fileOpt)
	}
	if entryName == "" {
		entryName = "enrichment"
	}
	w, err := zw.Create(entryName)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(bytesOf(e[message.Body])); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	m[message.Body] = buf.Bytes()
	m[message.ContentType] = "application/zip"
	return m, nil
}

// mergeAttachment stores the enrichment's body as an attachment on m using
// DIF's mail convention (attachment.<name> and comma-separated attachments).
func (r enrichRouter) mergeAttachment(ctx context.Context, m, e message.Message) (message.Message, error) {
	attOpt, err := r.evalName(ctx, e, r.attachmentName, r.attachmentNameExpr)
	if err != nil {
		return nil, fmt.Errorf("option attachmentName: %w", err)
	}
	fileOpt, err := r.evalName(ctx, e, r.fileName, r.fileNameExpr)
	if err != nil {
		return nil, fmt.Errorf("option fileName: %w", err)
	}
	name := firstNonEmpty(attOpt, fileOpt, e[FileName], e["CamelFileName"])
	if name == "" {
		name = "attachment"
	}
	m["attachment."+name] = bytesOf(e[message.Body])
	var list []string
	if existing, _ := m["attachments"].(string); existing != "" {
		for _, item := range strings.Split(existing, ",") {
			if item = strings.TrimSpace(item); item != "" {
				list = append(list, item)
			}
		}
	}
	if !slices.Contains(list, name) {
		list = append(list, name)
	}
	m["attachments"] = strings.Join(list, ",")
	return m, nil
}

func firstNonEmpty(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// appendXMLRoot returns the XML document doc with the root element of the
// XML document child appended to its root element's content. Both documents
// stay as written; only child's declaration and surroundings are left out.
func appendXMLRoot(doc, child []byte) (string, error) {
	if _, err := parseXMLTree(doc); err != nil { // checks well-formedness; rootSpan does not
		return "", err
	}
	if _, err := parseXMLTree(child); err != nil {
		return "", fmt.Errorf("enrichment %w", err)
	}
	start, end, contentEnd, name := rootSpan(doc)
	cStart, cEnd, _, _ := rootSpan(child)
	element := child[cStart:cEnd]

	var b bytes.Buffer
	if contentEnd < 0 { // <root/>: open it up as <root>element</root>
		b.Write(doc[:start])
		b.Write(bytes.TrimRight(doc[start:end-2], " \t\r\n")) // the tag without its />
		b.WriteString(">")
		b.Write(element)
		b.WriteString("</" + name + ">")
		b.Write(doc[end:])
		return b.String(), nil
	}
	b.Write(doc[:contentEnd])
	b.Write(element)
	b.Write(doc[contentEnd:])
	return b.String(), nil
}

// rootSpan returns the byte offsets of the root element of the well-formed
// XML document data: where it starts and ends, where its content ends (the
// start of its end tag; -1 if it is empty, as in <root/>), and its name as
// written.
func rootSpan(data []byte) (start, end, contentEnd int, name string) {
	d := xml.NewDecoder(bytes.NewReader(data))
	depth := 0
	for {
		before := int(d.InputOffset())
		tok, err := d.RawToken()
		if err == io.EOF || err != nil {
			return start, end, contentEnd, name
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				start, name = before, qualifiedName(t.Name)
			}
			depth++
		case xml.EndElement:
			depth--
			if depth == 0 {
				end, contentEnd = int(d.InputOffset()), before
				if end == before { // <root/>: start and end come from one tag
					contentEnd = -1
				}
				return start, end, contentEnd, name
			}
		}
	}
}

// mergeJSONObjects returns the JSON object doc with the members of the JSON
// object enrichment set in it: a member doc has already gets the
// enrichment's value in place, a new one is added at the end.
func mergeJSONObjects(doc, enrichment []byte) (string, error) {
	d, err := readJSON(doc)
	if err != nil {
		return "", err
	}
	e, err := readJSON(enrichment)
	if err != nil {
		return "", fmt.Errorf("enrichment %w", err)
	}
	obj, ok1 := d.(jsonObject)
	add, ok2 := e.(jsonObject)
	if !ok1 || !ok2 {
		return "", fmt.Errorf("json enrichment needs a JSON object in the body and in the enrichment")
	}
next:
	for _, m := range add {
		for i := range obj {
			if obj[i].key == m.key {
				obj[i].value = m.value
				continue next
			}
		}
		obj = append(obj, m)
	}
	var b bytes.Buffer
	writeJSON(&b, obj)
	return b.String(), nil
}
