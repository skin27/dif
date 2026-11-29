package camel

import (
	"bytes"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func emitYAML(doc Document) (string, error) {
	root := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}

	for _, oe := range doc.OnExceptions {
		root.Content = append(root.Content, wrapMap("onException", yamlOnException(oe)))
	}
	for _, r := range doc.Routes {
		root.Content = append(root.Content, wrapMap("route", yamlRoute(r)))
	}

	var buf bytes.Buffer
	for _, comment := range doc.Comments {
		buf.WriteString("# ")
		buf.WriteString(strings.ReplaceAll(comment, "\n", " "))
		buf.WriteByte('\n')
	}
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func yamlRoute(r Route) *yaml.Node {
	m := newMap()
	addStr(m, "id", r.ID)
	if r.Description != "" && r.Description != r.ID {
		addStr(m, "description", r.Description)
	}
	fromMap := newMap()
	if r.From.ID != "" {
		addStr(fromMap, "id", r.From.ID)
	}
	addStr(fromMap, "uri", r.From.URI)

	stepsSeq, trailingComment := yamlSteps(r.OnExceptions, r.Steps)
	if len(stepsSeq.Content) > 0 {
		addNode(fromMap, "steps", stepsSeq)
	} else if trailingComment != "" {
		fromMap.FootComment = trailingComment
	}
	addNode(m, "from", fromMap)
	return m
}

func yamlOnException(oe OnException) *yaml.Node {
	m := newMap()
	if oe.ID != "" {
		addStr(m, "id", oe.ID)
	}
	if len(oe.Exceptions) > 0 {
		seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, ex := range oe.Exceptions {
			seq.Content = append(seq.Content, strNode(ex))
		}
		addNode(m, "exception", seq)
	}
	if oe.Handled != nil {
		handledMap := newMap()
		addStr(handledMap, "constant", strconv.FormatBool(*oe.Handled))
		addNode(m, "handled", handledMap)
	}
	if oe.Redelivery != nil {
		rp := newMap()
		addInt(rp, "maximumRedeliveries", int64(oe.Redelivery.MaximumRedeliveries))
		if oe.Redelivery.RedeliveryDelay > 0 {
			addInt(rp, "redeliveryDelay", oe.Redelivery.RedeliveryDelay)
		}
		if oe.Redelivery.BackOffMultiplier > 1 {
			addFloat(rp, "backOffMultiplier", oe.Redelivery.BackOffMultiplier)
		}
		if oe.Redelivery.MaximumRedeliveryDelay > 0 {
			addInt(rp, "maximumRedeliveryDelay", oe.Redelivery.MaximumRedeliveryDelay)
		}
		addNode(m, "redeliveryPolicy", rp)
	}
	if oe.UseOriginalMessage {
		addBool(m, "useOriginalMessage", true)
	}
	stepsSeq, trailingComment := yamlSteps(nil, oe.Steps)
	if len(stepsSeq.Content) > 0 {
		addNode(m, "steps", stepsSeq)
	} else if trailingComment != "" {
		m.FootComment = trailingComment
	}
	return m
}

func yamlSteps(routeErrs []OnException, steps []Step) (*yaml.Node, string) {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, oe := range routeErrs {
		seq.Content = append(seq.Content, wrapMap("onException", yamlOnException(oe)))
	}
	var pendingComments []string
	flushPending := func(target *yaml.Node) {
		if len(pendingComments) == 0 {
			return
		}
		comment := strings.Join(pendingComments, "\n")
		if target.HeadComment != "" {
			target.HeadComment = comment + "\n" + target.HeadComment
		} else {
			target.HeadComment = comment
		}
		pendingComments = nil
	}

	for _, s := range steps {
		if cs, ok := s.(CommentStep); ok {
			pendingComments = append(pendingComments, "# "+sanitizeYAMLComment(cs.Text))
			continue
		}
		node := yamlStep(s)
		if node == nil {
			continue
		}
		flushPending(node)
		seq.Content = append(seq.Content, node)
	}

	trailing := ""
	if len(pendingComments) > 0 {
		trailing = strings.Join(pendingComments, "\n")
		if len(seq.Content) > 0 {
			last := seq.Content[len(seq.Content)-1]
			if last.FootComment != "" {
				last.FootComment += "\n" + trailing
			} else {
				last.FootComment = trailing
			}
			trailing = ""
		}
	}
	return seq, trailing
}

func yamlStep(s Step) *yaml.Node {
	switch st := s.(type) {
	case ToStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addStr(m, "uri", st.URI)
		return wrapMap("to", m)

	case SetBodyStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addExprInline(m, st.Expression)
		return wrapMap("setBody", m)

	case SetHeaderStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addStr(m, "name", st.Name)
		addExprInline(m, st.Expression)
		return wrapMap("setHeader", m)

	case RemoveHeadersStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addStr(m, "pattern", st.Pattern)
		if st.ExcludePattern != "" {
			addStr(m, "excludePattern", st.ExcludePattern)
		}
		return wrapMap("removeHeaders", m)

	case LogStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addStr(m, "message", st.Message)
		if st.LoggingLevel != "" {
			addStr(m, "loggingLevel", st.LoggingLevel)
		}
		return wrapMap("log", m)

	case DelayStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addNode(m, "expression", exprMap(st.Expression))
		return wrapMap("delay", m)

	case ThrottleStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addNode(m, "expression", exprMap(st.Expression))
		if st.TimePeriodMillis > 0 {
			addInt(m, "timePeriodMillis", st.TimePeriodMillis)
		}
		return wrapMap("throttle", m)

	case ChoiceStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		if len(st.When) > 0 {
			whenSeq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			for _, w := range st.When {
				wm := newMap()
				addExprInline(wm, w.Expression)
				stepsSeq, trailing := yamlSteps(nil, w.Steps)
				if len(stepsSeq.Content) > 0 {
					addNode(wm, "steps", stepsSeq)
				} else if trailing != "" {
					wm.FootComment = trailing
				}
				whenSeq.Content = append(whenSeq.Content, wm)
			}
			addNode(m, "when", whenSeq)
		}
		if len(st.Otherwise) > 0 {
			om := newMap()
			stepsSeq, trailing := yamlSteps(nil, st.Otherwise)
			if len(stepsSeq.Content) > 0 {
				addNode(om, "steps", stepsSeq)
			} else if trailing != "" {
				om.FootComment = trailing
			}
			addNode(m, "otherwise", om)
		}
		return wrapMap("choice", m)

	case FilterStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addExprInline(m, st.Expression)
		stepsSeq, trailing := yamlSteps(nil, st.Steps)
		if len(stepsSeq.Content) > 0 {
			addNode(m, "steps", stepsSeq)
		} else if trailing != "" {
			m.FootComment = trailing
		}
		return wrapMap("filter", m)

	case SplitStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addExprInline(m, st.Expression)
		if st.ParallelProcessing {
			addBool(m, "parallelProcessing", true)
		}
		if st.Streaming {
			addBool(m, "streaming", true)
		}
		stepsSeq, trailing := yamlSteps(nil, st.Steps)
		if len(stepsSeq.Content) > 0 {
			addNode(m, "steps", stepsSeq)
		} else if trailing != "" {
			m.FootComment = trailing
		}
		return wrapMap("split", m)

	case AggregateStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addNode(m, "correlationExpression", exprMap(st.Correlation))
		if st.CompletionSize > 0 {
			addInt(m, "completionSize", int64(st.CompletionSize))
		}
		if st.CompletionTimeout > 0 {
			addInt(m, "completionTimeout", st.CompletionTimeout)
		}
		if st.CompletionInterval > 0 {
			addInt(m, "completionInterval", st.CompletionInterval)
		}
		stepsSeq, trailing := yamlSteps(nil, st.Steps)
		if len(stepsSeq.Content) > 0 {
			addNode(m, "steps", stepsSeq)
		} else if trailing != "" {
			m.FootComment = trailing
		}
		return wrapMap("aggregate", m)

	case WireTapStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addStr(m, "uri", st.URI)
		return wrapMap("wireTap", m)

	case MulticastStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		if st.ParallelProcessing {
			addBool(m, "parallelProcessing", true)
		}
		stepsSeq, trailing := yamlSteps(nil, st.Steps)
		if len(stepsSeq.Content) > 0 {
			addNode(m, "steps", stepsSeq)
		} else if trailing != "" {
			m.FootComment = trailing
		}
		return wrapMap("multicast", m)

	case RecipientListStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		addExprInline(m, st.Expression)
		if st.ParallelProcessing {
			addBool(m, "parallelProcessing", true)
		}
		return wrapMap("recipientList", m)

	case DoTryStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		stepsSeq, trailing := yamlSteps(nil, st.Steps)
		if len(stepsSeq.Content) > 0 {
			addNode(m, "steps", stepsSeq)
		} else if trailing != "" {
			m.FootComment = trailing
		}
		if len(st.Catches) > 0 {
			catchSeq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			for _, c := range st.Catches {
				cm := newMap()
				exSeq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
				for _, ex := range c.Exceptions {
					exSeq.Content = append(exSeq.Content, strNode(ex))
				}
				addNode(cm, "exception", exSeq)
				cSteps, cTrailing := yamlSteps(nil, c.Steps)
				if len(cSteps.Content) > 0 {
					addNode(cm, "steps", cSteps)
				} else if cTrailing != "" {
					cm.FootComment = cTrailing
				}
				catchSeq.Content = append(catchSeq.Content, cm)
			}
			addNode(m, "doCatch", catchSeq)
		}
		return wrapMap("doTry", m)

	case StopStep:
		m := newMap()
		if st.ID != "" {
			addStr(m, "id", st.ID)
		}
		return wrapMap("stop", m)
	}
	return nil
}

func newMap() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
}

func wrapMap(key string, val *yaml.Node) *yaml.Node {
	m := newMap()
	addNode(m, key, val)
	return m
}

func strNode(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

func addNode(m *yaml.Node, key string, val *yaml.Node) {
	m.Content = append(m.Content, strNode(key), val)
}

func addStr(m *yaml.Node, key, val string) {
	addNode(m, key, strNode(val))
}

func addInt(m *yaml.Node, key string, val int64) {
	addNode(m, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(val, 10)})
}

func addFloat(m *yaml.Node, key string, val float64) {
	if val == float64(int64(val)) {
		addInt(m, key, int64(val))
		return
	}
	addNode(m, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(val, 'f', -1, 64)})
}

func addBool(m *yaml.Node, key string, val bool) {
	addNode(m, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(val)})
}

func addExprInline(m *yaml.Node, expr Expression) {
	lang := expr.Language
	if lang == "" {
		lang = "constant"
	}
	addStr(m, lang, expr.Value)
}

func exprMap(expr Expression) *yaml.Node {
	m := newMap()
	addExprInline(m, expr)
	return m
}

func sanitizeYAMLComment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
}
