package camel

import (
	"bytes"
	"encoding/xml"
	"strconv"
	"strings"
)

const camelSpringNamespace = "http://camel.apache.org/schema/spring"

func emitXML(doc Document) (string, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)

	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")

	routesStart := xml.StartElement{
		Name: xml.Name{Local: "routes"},
		Attr: []xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: camelSpringNamespace}},
	}
	if err := enc.EncodeToken(routesStart); err != nil {
		return "", err
	}
	for _, comment := range doc.Comments {
		safe := strings.ReplaceAll(comment, "--", "- -")
		if err := enc.EncodeToken(xml.Comment(" " + safe + " ")); err != nil {
			return "", err
		}
	}

	// Group flow-level OnExceptions by owning RouteID so each <onException> is
	// emitted inside its <route> (Camel Spring XML requires <onException> inside
	// <route> or <camelContext>, never directly under <routes>).
	flowErrsByRoute := map[string][]OnException{}
	for _, oe := range doc.OnExceptions {
		flowErrsByRoute[oe.RouteID] = append(flowErrsByRoute[oe.RouteID], oe)
	}

	for _, r := range doc.Routes {
		if err := encodeXMLRoute(enc, r, flowErrsByRoute[r.ID]); err != nil {
			return "", err
		}
	}

	if err := enc.EncodeToken(routesStart.End()); err != nil {
		return "", err
	}
	if err := enc.Flush(); err != nil {
		return "", err
	}
	buf.WriteByte('\n')
	return buf.String(), nil
}

func encodeXMLRoute(enc *xml.Encoder, r Route, flowErrs []OnException) error {
	attrs := []xml.Attr{}
	if r.ID != "" {
		attrs = append(attrs, xmlAttr("id", r.ID))
	}
	start := xmlStart("route", attrs...)
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if r.Description != "" && r.Description != r.ID {
		if err := encodeXMLTextElem(enc, "description", r.Description); err != nil {
			return err
		}
	}
	fromAttrs := []xml.Attr{}
	if r.From.ID != "" {
		fromAttrs = append(fromAttrs, xmlAttr("id", r.From.ID))
	}
	fromAttrs = append(fromAttrs, xmlAttr("uri", r.From.URI))
	if err := encodeXMLEmptyElem(enc, "from", fromAttrs...); err != nil {
		return err
	}
	for _, oe := range flowErrs {
		if err := encodeXMLOnException(enc, oe); err != nil {
			return err
		}
	}
	for _, oe := range r.OnExceptions {
		if err := encodeXMLOnException(enc, oe); err != nil {
			return err
		}
	}
	for _, s := range r.Steps {
		if err := encodeXMLStep(enc, s); err != nil {
			return err
		}
	}
	return enc.EncodeToken(start.End())
}

func encodeXMLOnException(enc *xml.Encoder, oe OnException) error {
	var attrs []xml.Attr
	if oe.ID != "" {
		attrs = append(attrs, xmlAttr("id", oe.ID))
	}
	if oe.UseOriginalMessage {
		attrs = append(attrs, xmlAttr("useOriginalMessage", "true"))
	}
	start := xmlStart("onException", attrs...)
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	for _, ex := range oe.Exceptions {
		if err := encodeXMLTextElem(enc, "exception", ex); err != nil {
			return err
		}
	}
	if oe.Redelivery != nil {
		rpAttrs := []xml.Attr{xmlAttr("maximumRedeliveries", strconv.Itoa(oe.Redelivery.MaximumRedeliveries))}
		if oe.Redelivery.RedeliveryDelay > 0 {
			rpAttrs = append(rpAttrs, xmlAttr("redeliveryDelay", strconv.FormatInt(oe.Redelivery.RedeliveryDelay, 10)))
		}
		if oe.Redelivery.BackOffMultiplier > 1 {
			rpAttrs = append(rpAttrs, xmlAttr("backOffMultiplier", strconv.FormatFloat(oe.Redelivery.BackOffMultiplier, 'f', -1, 64)))
		}
		if oe.Redelivery.MaximumRedeliveryDelay > 0 {
			rpAttrs = append(rpAttrs, xmlAttr("maximumRedeliveryDelay", strconv.FormatInt(oe.Redelivery.MaximumRedeliveryDelay, 10)))
		}
		if err := encodeXMLEmptyElem(enc, "redeliveryPolicy", rpAttrs...); err != nil {
			return err
		}
	}
	if oe.Handled != nil {
		hStart := xmlStart("handled")
		if err := enc.EncodeToken(hStart); err != nil {
			return err
		}
		if err := encodeXMLTextElem(enc, "constant", strconv.FormatBool(*oe.Handled)); err != nil {
			return err
		}
		if err := enc.EncodeToken(hStart.End()); err != nil {
			return err
		}
	}
	for _, s := range oe.Steps {
		if err := encodeXMLStep(enc, s); err != nil {
			return err
		}
	}
	return enc.EncodeToken(start.End())
}

func encodeXMLStep(enc *xml.Encoder, s Step) error {
	switch st := s.(type) {
	case ToStep:
		var attrs []xml.Attr
		if st.ID != "" {
			attrs = append(attrs, xmlAttr("id", st.ID))
		}
		attrs = append(attrs, xmlAttr("uri", st.URI))
		return encodeXMLEmptyElem(enc, "to", attrs...)

	case SetBodyStep:
		start := xmlStart("setBody", optionalIDAttr(st.ID)...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		return enc.EncodeToken(start.End())

	case SetHeaderStep:
		attrs := optionalIDAttr(st.ID)
		attrs = append(attrs, xmlAttr("name", st.Name))
		start := xmlStart("setHeader", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		return enc.EncodeToken(start.End())

	case RemoveHeadersStep:
		attrs := optionalIDAttr(st.ID)
		attrs = append(attrs, xmlAttr("pattern", st.Pattern))
		if st.ExcludePattern != "" {
			attrs = append(attrs, xmlAttr("excludePattern", st.ExcludePattern))
		}
		return encodeXMLEmptyElem(enc, "removeHeaders", attrs...)

	case LogStep:
		attrs := optionalIDAttr(st.ID)
		attrs = append(attrs, xmlAttr("message", st.Message))
		if st.LoggingLevel != "" {
			attrs = append(attrs, xmlAttr("loggingLevel", st.LoggingLevel))
		}
		return encodeXMLEmptyElem(enc, "log", attrs...)

	case DelayStep:
		start := xmlStart("delay", optionalIDAttr(st.ID)...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		return enc.EncodeToken(start.End())

	case ThrottleStep:
		attrs := optionalIDAttr(st.ID)
		if st.TimePeriodMillis > 0 {
			attrs = append(attrs, xmlAttr("timePeriodMillis", strconv.FormatInt(st.TimePeriodMillis, 10)))
		}
		start := xmlStart("throttle", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		return enc.EncodeToken(start.End())

	case ChoiceStep:
		start := xmlStart("choice", optionalIDAttr(st.ID)...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		for _, w := range st.When {
			wStart := xmlStart("when")
			if err := enc.EncodeToken(wStart); err != nil {
				return err
			}
			if err := encodeXMLExpr(enc, w.Expression); err != nil {
				return err
			}
			for _, child := range w.Steps {
				if err := encodeXMLStep(enc, child); err != nil {
					return err
				}
			}
			if err := enc.EncodeToken(wStart.End()); err != nil {
				return err
			}
		}
		if len(st.Otherwise) > 0 {
			oStart := xmlStart("otherwise")
			if err := enc.EncodeToken(oStart); err != nil {
				return err
			}
			for _, child := range st.Otherwise {
				if err := encodeXMLStep(enc, child); err != nil {
					return err
				}
			}
			if err := enc.EncodeToken(oStart.End()); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case FilterStep:
		start := xmlStart("filter", optionalIDAttr(st.ID)...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		for _, child := range st.Steps {
			if err := encodeXMLStep(enc, child); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case SplitStep:
		attrs := optionalIDAttr(st.ID)
		if st.ParallelProcessing {
			attrs = append(attrs, xmlAttr("parallelProcessing", "true"))
		}
		if st.Streaming {
			attrs = append(attrs, xmlAttr("streaming", "true"))
		}
		start := xmlStart("split", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		for _, child := range st.Steps {
			if err := encodeXMLStep(enc, child); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case AggregateStep:
		attrs := optionalIDAttr(st.ID)
		if st.CompletionSize > 0 {
			attrs = append(attrs, xmlAttr("completionSize", strconv.Itoa(st.CompletionSize)))
		}
		if st.CompletionTimeout > 0 {
			attrs = append(attrs, xmlAttr("completionTimeout", strconv.FormatInt(st.CompletionTimeout, 10)))
		}
		if st.CompletionInterval > 0 {
			attrs = append(attrs, xmlAttr("completionInterval", strconv.FormatInt(st.CompletionInterval, 10)))
		}
		start := xmlStart("aggregate", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		corrStart := xmlStart("correlationExpression")
		if err := enc.EncodeToken(corrStart); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Correlation); err != nil {
			return err
		}
		if err := enc.EncodeToken(corrStart.End()); err != nil {
			return err
		}
		for _, child := range st.Steps {
			if err := encodeXMLStep(enc, child); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case WireTapStep:
		attrs := optionalIDAttr(st.ID)
		attrs = append(attrs, xmlAttr("uri", st.URI))
		return encodeXMLEmptyElem(enc, "wireTap", attrs...)

	case MulticastStep:
		attrs := optionalIDAttr(st.ID)
		if st.ParallelProcessing {
			attrs = append(attrs, xmlAttr("parallelProcessing", "true"))
		}
		start := xmlStart("multicast", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		for _, child := range st.Steps {
			if err := encodeXMLStep(enc, child); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case RecipientListStep:
		attrs := optionalIDAttr(st.ID)
		if st.ParallelProcessing {
			attrs = append(attrs, xmlAttr("parallelProcessing", "true"))
		}
		start := xmlStart("recipientList", attrs...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		if err := encodeXMLExpr(enc, st.Expression); err != nil {
			return err
		}
		return enc.EncodeToken(start.End())

	case DoTryStep:
		start := xmlStart("doTry", optionalIDAttr(st.ID)...)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		for _, child := range st.Steps {
			if err := encodeXMLStep(enc, child); err != nil {
				return err
			}
		}
		for _, c := range st.Catches {
			cStart := xmlStart("doCatch")
			if err := enc.EncodeToken(cStart); err != nil {
				return err
			}
			for _, ex := range c.Exceptions {
				if err := encodeXMLTextElem(enc, "exception", ex); err != nil {
					return err
				}
			}
			for _, child := range c.Steps {
				if err := encodeXMLStep(enc, child); err != nil {
					return err
				}
			}
			if err := enc.EncodeToken(cStart.End()); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())

	case StopStep:
		return encodeXMLEmptyElem(enc, "stop", optionalIDAttr(st.ID)...)

	case CommentStep:
		// XML comments must not contain "--" or end with "-".
		text := strings.ReplaceAll(st.Text, "--", "- -")
		text = strings.TrimRight(text, "-")
		return enc.EncodeToken(xml.Comment(" " + text + " "))
	}
	return nil
}

func encodeXMLExpr(enc *xml.Encoder, expr Expression) error {
	lang := expr.Language
	if lang == "" {
		lang = "constant"
	}
	return encodeXMLTextElem(enc, lang, expr.Value)
}

func encodeXMLTextElem(enc *xml.Encoder, name, text string) error {
	start := xmlStart(name)
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := enc.EncodeToken(xml.CharData(text)); err != nil {
		return err
	}
	return enc.EncodeToken(start.End())
}

func encodeXMLEmptyElem(enc *xml.Encoder, name string, attrs ...xml.Attr) error {
	start := xmlStart(name, attrs...)
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	return enc.EncodeToken(start.End())
}

func xmlStart(name string, attrs ...xml.Attr) xml.StartElement {
	return xml.StartElement{Name: xml.Name{Local: name}, Attr: attrs}
}

func xmlAttr(name, value string) xml.Attr {
	return xml.Attr{Name: xml.Name{Local: name}, Value: value}
}

func optionalIDAttr(id string) []xml.Attr {
	if id == "" {
		return nil
	}
	return []xml.Attr{xmlAttr("id", id)}
}
