package impl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/form"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"dif/message"
	stepdef "dif/steps/definition"
)

// headersToPdfAction loads a PDF AcroForm template (from an HTTP/HTTPS URL,
// a local file path, or an inline DIL resource), fills form fields whose names
// match message headers, and replaces the message body with the filled PDF.
type headersToPdfAction struct {
	templateBytes []byte
	target        string
	dynamicTarget *expression
	client        *http.Client
	lockFields    bool
}

func newHeadersToPdfAction(_ string, p stepdef.Params) (stepdef.Processor, error) {
	inline := strings.TrimSpace(p["resource"].(string))
	target := strings.TrimSpace(p["path"].(string))
	if inline == "" && target == "" {
		return nil, fmt.Errorf("set one of the options path (URL or file) and resource (headerstopdf:ref:<name>)")
	}

	a := headersToPdfAction{
		target:     target,
		lockFields: p["lockFields"].(bool),
	}

	if inline != "" {
		data, err := decodePDFResource(inline)
		if err != nil {
			return nil, fmt.Errorf("option resource: %w", err)
		}
		a.templateBytes = data
		return a, nil
	}

	if strings.Contains(target, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", target)
		if err != nil {
			return nil, fmt.Errorf("option path: %w", err)
		}
		a.dynamicTarget = &x
	}

	client, err := httpsClient(p)
	if err != nil {
		return nil, err
	}
	a.client = client
	return a, nil
}

func decodePDFResource(s string) ([]byte, error) {
	if strings.HasPrefix(s, "%PDF-") {
		return []byte(s), nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("resource is neither raw PDF nor base64: %w", err)
	}
	if !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return nil, fmt.Errorf("decoded resource is not a PDF")
	}
	return raw, nil
}

// Stop closes the idle connections of the step's client, when its flow stops.
func (a headersToPdfAction) Stop(context.Context) error { return closeIdle(a.client) }

func (a headersToPdfAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	tpl, err := a.loadTemplate(ctx, m)
	if err != nil {
		return nil, fmt.Errorf("headerstopdf: %w", err)
	}
	filled, err := fillPDFFormFromHeaders(ctx, tpl, m, a.lockFields)
	if err != nil {
		return nil, fmt.Errorf("headerstopdf: %w", err)
	}
	m[message.Body] = filled
	m[message.ContentType] = "application/pdf"
	return m, nil
}

func (a headersToPdfAction) loadTemplate(ctx context.Context, m message.Message) ([]byte, error) {
	if len(a.templateBytes) > 0 {
		return a.templateBytes, nil
	}
	target := a.target
	if a.dynamicTarget != nil {
		v, err := a.dynamicTarget.eval(m, ctx)
		if err != nil {
			return nil, err
		}
		target = strings.TrimSpace(v)
		if target == "" {
			return nil, fmt.Errorf("template path resolved to empty")
		}
	}
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		resp, err := a.client.Do(req)
		if timedOut(ctx, err) {
			return nil, fmt.Errorf("template %s: %w", target, clientTimeout(ctx, err, a.client, "socketTimeout", false))
		}
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("template %s returned HTTP %d", target, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
		if timedOut(ctx, err) {
			return nil, fmt.Errorf("template %s: %w", target, clientTimeout(ctx, err, a.client, "socketTimeout", true))
		}
		if err != nil {
			return nil, err
		}
		if len(data) > maxBodySize {
			return nil, fmt.Errorf("template exceeds %d bytes", maxBodySize)
		}
		return data, nil
	}

	if err := stepdef.Permit(ctx, stepdef.FSRead, target); err != nil {
		return nil, err
	}
	return readFileBounded(target, maxFileSize)
}

func fillPDFFormFromHeaders(ctx context.Context, tpl []byte, m message.Message, lock bool) ([]byte, error) {
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true

	formGroup, err := api.ExportForm(ctx, bytes.NewReader(tpl), "template.pdf", conf)
	if err != nil {
		if errors.Is(err, api.ErrNoFormFieldsAffected) {
			return append([]byte(nil), tpl...), nil
		}
		return nil, err
	}
	if len(formGroup.Forms) == 0 {
		return append([]byte(nil), tpl...), nil
	}

	headers := map[string]string{}
	for k, v := range m {
		if k == message.Body || message.IsMetadata(k) || v == nil {
			continue
		}
		headers[k] = fmt.Sprint(v)
	}

	lookup := func(name, id string) (string, bool) {
		if name != "" {
			if v, ok := headers[name]; ok {
				return v, true
			}
			if idx := strings.LastIndex(name, "."); idx >= 0 {
				if v, ok := headers[name[idx+1:]]; ok {
					return v, true
				}
			}
		}
		if id != "" {
			if v, ok := headers[id]; ok {
				return v, true
			}
		}
		return "", false
	}

	f := &formGroup.Forms[0]
	for _, tf := range f.TextFields {
		if tf == nil {
			continue
		}
		if v, ok := lookup(tf.Name, tf.ID); ok {
			tf.Value = v
			if lock {
				tf.Locked = true
			}
		}
	}
	for _, df := range f.DateFields {
		if df == nil {
			continue
		}
		if v, ok := lookup(df.Name, df.ID); ok {
			df.Value = v
			if lock {
				df.Locked = true
			}
		}
	}
	for _, cb := range f.CheckBoxes {
		if cb == nil {
			continue
		}
		if v, ok := lookup(cb.Name, cb.ID); ok {
			cb.Value = parseCheckboxBool(v)
			if lock {
				cb.Locked = true
			}
		}
	}
	for _, rbg := range f.RadioButtonGroups {
		if rbg == nil {
			continue
		}
		if v, ok := lookup(rbg.Name, rbg.ID); ok {
			rbg.Value = v
			if lock {
				rbg.Locked = true
			}
		}
	}
	for _, cb := range f.ComboBoxes {
		if cb == nil {
			continue
		}
		if v, ok := lookup(cb.Name, cb.ID); ok {
			cb.Value = v
			if lock {
				cb.Locked = true
			}
		}
	}
	for _, lb := range f.ListBoxes {
		if lb == nil {
			continue
		}
		if v, ok := lookup(lb.Name, lb.ID); ok {
			lb.Values = []string{v}
			if lock {
				lb.Locked = true
			}
		}
	}

	data, err := json.Marshal(formGroup)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	fillConf := model.NewStatelessConfiguration()
	fillConf.ValidationMode = model.ValidationRelaxed
	fillConf.Offline = true
	if err := api.FillForm(ctx, bytes.NewReader(tpl), bytes.NewReader(data), &out, fillConf); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func parseCheckboxBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes", "on", "checked":
		return true
	default:
		return false
	}
}

// Compile-time check that form.FormGroup stays referenced for form export/fill.
var _ *form.FormGroup
