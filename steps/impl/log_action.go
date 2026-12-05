package impl

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// logAction writes the message to the flow's logger, as one INFO record, and
// passes it on. Its ids are always logged (message_id, trace_id); headers
// (the group headers) and body on request. The values of credential headers
// (see credentialHeaders) are masked, and the record of the inbound headers,
// which repeats them, is left out.
type logAction struct {
	stepID      string
	showHeaders bool
	showBody    bool
}

func newLogAction(stepID string, p stepdef.Params) (stepdef.Processor, error) {
	return logAction{stepID: stepID, showHeaders: p["showHeaders"].(bool), showBody: p["showBody"].(bool)}, nil
}

func (l logAction) Process(ctx context.Context, m message.Message) (message.Message, error) {
	attrs := append([]any{stepdef.LogStep, l.stepID}, stepdef.MessageAttrs(m)...)
	if l.showHeaders {
		keys := make([]string, 0, len(m))
		for k := range m {
			// The original body repeats a body, the inbound record headers.
			if k != message.Body && k != message.TraceID && k != message.OriginalBody && k != message.Inbound {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		headers := make([]any, 0, len(keys))
		for _, k := range keys {
			v := "***"
			if !credentialHeaders[strings.ToLower(k)] {
				v = text(m[k])
			}
			headers = append(headers, slog.String(k, v))
		}
		attrs = append(attrs, slog.Group("headers", headers...))
	}
	if l.showBody {
		attrs = append(attrs, "body", text(m[message.Body]))
	}
	stepdef.Logger(ctx).Info("message", attrs...)
	return m, nil
}

// credentialHeaders are the headers, in lower case, whose values the log step
// masks: they carry credentials.
var credentialHeaders = map[string]bool{
	"authorization": true, "proxy-authorization": true, "cookie": true, "set-cookie": true,
	"x-api-key": true, "api-key": true, "x-auth-token": true, "x-access-token": true,
	"x-csrf-token": true, "x-xsrf-token": true,
}
