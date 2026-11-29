package camel

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"dif/api"
	flowdef "dif/flows/definition"
	stepdef "dif/steps/definition"
)

// ExportProgram transpiles a prepared DIF program into Apache Camel YAML or XML.
// It performs read-only graph export without decrypting secrets or constructing
// live processors.
func ExportProgram(prog *api.PreparedProgram, opts Options) (Result, error) {
	if prog == nil {
		return Result{}, fmt.Errorf("prepared program is nil")
	}
	flows, err := prog.ExportFlows()
	if err != nil {
		return Result{}, err
	}
	return exportWithViews(flows, prog.Views(), opts)
}

// Export transpiles validated DIF flow graphs into Apache Camel YAML or XML.
func Export(flows []*flowdef.Flow, opts Options) (Result, error) {
	return exportWithViews(flows, nil, opts)
}

func exportWithViews(flows []*flowdef.Flow, views []api.ViewSpec, opts Options) (Result, error) {
	format := opts.Format
	if format == "" {
		format = FormatYAML
	}
	if format != FormatYAML && format != FormatXML {
		return Result{}, fmt.Errorf("export format must be %s or %s, got %q", FormatYAML, FormatXML, format)
	}
	queueScheme := opts.QueueScheme
	if queueScheme == "" {
		queueScheme = QueueSchemeSEDA
	}
	if queueScheme != QueueSchemeSEDA && queueScheme != QueueSchemeJMS && queueScheme != QueueSchemeActiveMQ {
		return Result{}, fmt.Errorf("queue scheme must be %s, %s or %s, got %q", QueueSchemeSEDA, QueueSchemeJMS, QueueSchemeActiveMQ, queueScheme)
	}
	if len(flows) == 0 {
		return Result{}, fmt.Errorf("program contains no flows")
	}

	selected := make([]*flowdef.Flow, 0, len(flows))
	known := make([]string, 0, len(flows))
	for _, f := range flows {
		if f == nil {
			continue
		}
		known = append(known, f.ID)
		if opts.Flow == "" || f.ID == opts.Flow {
			selected = append(selected, f)
		}
	}
	if len(selected) == 0 {
		return Result{}, fmt.Errorf("flow %q not found; the flows are: %s", opts.Flow, strings.Join(known, ", "))
	}

	tr := &translator{
		queueScheme:    queueScheme,
		format:         format,
		secretWarned:   map[string]bool{},
		usedHelperURIs: map[string]bool{},
	}
	doc := tr.translateProgram(selected)
	for _, v := range views {
		if opts.Flow != "" && v.Flow != opts.Flow {
			continue
		}
		msg := fmt.Sprintf("DIF materialized view %q (from %s) has no Apache Camel equivalent; implement a stateful projection (such as a database table or Kafka Streams) in Camel", v.Name, v.Node())
		tr.warn(v.Flow, "view:"+v.Name, CodeUnsupportedStep, msg)
		doc.Comments = append(doc.Comments, fmt.Sprintf("UNSUPPORTED DIF view %q (from %s): %s", v.Name, v.Node(), msg))
	}

	if opts.Strict {
		var unsupported []string
		for _, w := range tr.warnings {
			if w.Code == CodeUnsupportedStep {
				label := w.Step
				if w.Flow != "" && w.Step != "" {
					label = w.Flow + "/" + w.Step
				}
				unsupported = append(unsupported, fmt.Sprintf("%s: %s", label, w.Message))
			}
		}
		if len(unsupported) > 0 {
			return Result{Warnings: tr.warnings}, fmt.Errorf("strict export failed due to %d unsupported step(s): %s", len(unsupported), strings.Join(unsupported, "; "))
		}
	}

	var (
		text string
		err  error
	)
	switch format {
	case FormatYAML:
		text, err = emitYAML(doc)
	case FormatXML:
		text, err = emitXML(doc)
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Warnings: tr.warnings}, nil
}

type translator struct {
	queueScheme    string
	format         string
	warnings       []Warning
	secretWarned   map[string]bool // flow\x00step\x00opt
	usedHelperURIs map[string]bool
	helperRoutes   []Route
}

func (t *translator) warn(flowID, stepID, code, msg string) {
	t.warnings = append(t.warnings, Warning{
		Flow:    flowID,
		Step:    stepID,
		Code:    code,
		Message: msg,
	})
}

func (t *translator) translateProgram(flows []*flowdef.Flow) Document {
	doc := Document{}
	flowsWithTopLevelErr := 0
	for _, f := range flows {
		beforeErr := len(doc.OnExceptions)
		t.translateFlow(&doc, f)
		if len(doc.OnExceptions) > beforeErr {
			flowsWithTopLevelErr++
		}
	}
	if t.format == FormatYAML && len(flows) > 1 && flowsWithTopLevelErr > 1 {
		t.warn("", "", CodePartialMapping, "multiple flows define flow-level on error handlers; top-level onException blocks in Camel YAML are context-scoped across routes in the same file (use --flow to export each route separately if isolation is required)")
	}
	return doc
}

func (t *translator) translateFlow(doc *Document, f *flowdef.Flow) {
	if f == nil || f.Source == nil {
		return
	}
	t.helperRoutes = nil

	// Flag flow-level DIF-only semantics.
	if f.ScopedHeaders {
		t.warn(f.ID, "", CodeDIFOnlyFeature, `flow uses headers: "scoped", which has no direct Camel equivalent; configure a Camel HeaderFilterStrategy as needed`)
	}
	if f.PartitionExpr != "" {
		t.warn(f.ID, "", CodeDIFOnlyFeature, "flow uses partitionBy concurrency partitioning, which has no direct Camel equivalent")
	}
	if f.Concurrency > 1 {
		t.warn(f.ID, "", CodePartialMapping, fmt.Sprintf("flow sets concurrency=%d; configure concurrentConsumers or threads() on the Camel route", f.Concurrency))
	}
	if f.Contract != nil {
		t.warn(f.ID, "", CodeDIFOnlyFeature, fmt.Sprintf("flow binds DIF service contract %q, which has no direct Camel equivalent", f.Contract.Name))
	}
	if f.Rollback != "" {
		msg := fmt.Sprintf("flow sets rollback=%q; DIF compensating graph rollback has no direct Camel equivalent (configure Camel Saga EIP manually)", f.Rollback)
		t.warn(f.ID, "", CodeUnsupportedStep, msg)
		doc.Comments = append(doc.Comments, fmt.Sprintf("UNSUPPORTED DIF flow %q rollback=%q: %s", f.ID, f.Rollback, msg))
	}

	// Partition error handlers into step-level catches vs flow-level onException.
	tree := treeSteps(f.Source)
	inlineCatches := map[string][]*flowdef.ErrorHandler{}
	var routeScopedErrs []OnException
	var flowLevelErrs []OnException

	for _, h := range f.ErrorHandlers() {
		stepTarget := h.Patterns["errorStep"]
		isStepCatch := stepTarget != "" && !strings.ContainsAny(stepTarget, "*?") && tree[stepTarget]
		if isStepCatch {
			if canMapToDoTry(h) {
				inlineCatches[stepTarget] = append(inlineCatches[stepTarget], h)
				continue
			}
			t.warn(f.ID, stepTarget, CodePartialMapping, fmt.Sprintf("catch %q on step %q uses redeliveries or advanced match/handled options unsupported by Camel doTry/doCatch; mapped to route-scoped onException instead", h.ID, stepTarget))
			routeScopedErrs = append(routeScopedErrs, t.translateOnException(f.ID, h, inlineCatches))
			continue
		}
		flowLevelErrs = append(flowLevelErrs, t.translateOnException(f.ID, h, inlineCatches))
	}
	doc.OnExceptions = append(doc.OnExceptions, flowLevelErrs...)

	from, sourceNote := t.translateSource(f, f.Source)
	t.checkStepExtras(f.ID, f.Source)
	t.scanRemainingSecrets(f.ID, f.Source)

	var steps []Step
	if sourceNote != "" {
		steps = append(steps, CommentStep{Text: sourceNote})
	}
	if len(f.Source.Next) > 0 {
		steps = append(steps, t.translateChain(f.ID, f.Source.Next[0], inlineCatches)...)
	}

	route := Route{
		ID:           f.ID,
		Description:  f.Name,
		From:         from,
		OnExceptions: routeScopedErrs,
		Steps:        steps,
	}
	doc.Routes = append(doc.Routes, route)
	doc.Routes = append(doc.Routes, t.helperRoutes...)
	t.helperRoutes = nil
}

func canMapToDoTry(h *flowdef.ErrorHandler) bool {
	if h == nil {
		return false
	}
	if h.Redeliveries > 0 || h.Unhandled || h.UseOriginalMessage {
		return false
	}
	if h.Patterns["errorUri"] != "" || h.Patterns["errorMessage"] != "" {
		return false
	}
	return true
}

func (t *translator) translateOnException(flowID string, h *flowdef.ErrorHandler, inlineCatches map[string][]*flowdef.ErrorHandler) OnException {
	exceptions := t.exceptionsForHandler(flowID, h)
	handled := !h.Unhandled
	oe := OnException{
		ID:                 h.ID,
		RouteID:            flowID,
		Exceptions:         exceptions,
		Handled:            &handled,
		UseOriginalMessage: h.UseOriginalMessage,
	}
	if h.Redeliveries > 0 {
		oe.Redelivery = &RedeliveryPolicy{
			MaximumRedeliveries:    h.Redeliveries,
			RedeliveryDelay:        h.RedeliveryDelay.Milliseconds(),
			BackOffMultiplier:      h.Backoff,
			MaximumRedeliveryDelay: h.MaxDelay.Milliseconds(),
		}
	}
	for _, key := range []string{"errorStep", "errorUri", "errorMessage"} {
		if pat := h.Patterns[key]; pat != "" {
			t.warn(flowID, h.ID, CodePartialMapping, fmt.Sprintf("error handler %q matches on %s, which Camel onException cannot filter directly; review route scoping or onWhen predicates", h.ID, key))
		}
	}
	if h.Route != nil {
		oe.Steps = t.translateChain(flowID, h.Route, inlineCatches)
	}
	return oe
}

func (t *translator) exceptionsForHandler(flowID string, h *flowdef.ErrorHandler) []string {
	cls := strings.TrimSpace(h.Patterns["errorClass"])
	if cls == "" {
		return []string{"java.lang.Exception"}
	}
	// If it looks like a clean JVM exception class name (no glob wildcards, no Go pointer prefix), preserve it.
	if !strings.ContainsAny(cls, "*? ") && !strings.HasPrefix(cls, "*") && strings.Contains(cls, ".") {
		return []string{cls}
	}
	t.warn(flowID, h.ID, CodePartialMapping, fmt.Sprintf("errorClass pattern %q is DIF/Go-specific; mapped to java.lang.Exception in Camel", cls))
	return []string{"java.lang.Exception"}
}

func (t *translator) translateSource(f *flowdef.Flow, n *flowdef.Node) (From, string) {
	name := stepName(n.URI)
	opts := n.Options
	switch name {
	case "timer", "repeater":
		timerName := optString(opts, "path")
		if timerName == "" {
			timerName = n.ID
		}
		timerName = t.sanitizeValue(f.ID, n.ID, "path", timerName)
		period := optInt(opts, "period", 1000)
		repeat := optInt(opts, "repeatCount", 0)
		var q []kv
		if period > 0 {
			q = append(q, kv{"period", strconv.Itoa(period)})
		}
		if repeat > 0 {
			q = append(q, kv{"repeatCount", strconv.Itoa(repeat)})
		}
		return From{ID: n.ID, URI: buildURI("timer:"+timerName, q)}, ""

	case "quartz":
		qName := optString(opts, "path")
		if qName == "" {
			qName = n.ID
		}
		qName = t.sanitizeValue(f.ID, n.ID, "path", qName)
		cron := t.sanitizeValue(f.ID, n.ID, "cron", optString(opts, "cron"))
		q := []kv{{"cron", cron}}
		if tz := t.sanitizeValue(f.ID, n.ID, "timeZone", optString(opts, "timeZone")); tz != "" {
			q = append(q, kv{"trigger.timeZone", tz})
		}
		return From{ID: n.ID, URI: buildURI("quartz:"+qName, q)}, ""

	case "file":
		dir := t.sanitizeValue(f.ID, n.ID, "path", optString(opts, "path"))
		var q []kv
		if fn := t.sanitizeValue(f.ID, n.ID, "fileName", optString(opts, "fileName")); fn != "" {
			q = append(q, kv{"fileName", fn})
		}
		if cs := optString(opts, "charset"); cs != "" && !strings.EqualFold(cs, "utf-8") {
			q = append(q, kv{"charset", cs})
		}
		if !optBoolDefault(opts, "autoCreate", true) {
			q = append(q, kv{"autoCreate", "false"})
		}
		if optBool(opts, "recursive") {
			q = append(q, kv{"recursive", "true"})
		}
		if optBool(opts, "delete") {
			q = append(q, kv{"delete", "true"})
		}
		if initDelay := optInt(opts, "initialDelay", 1000); initDelay != 1000 {
			q = append(q, kv{"initialDelay", strconv.Itoa(initDelay)})
		}
		if delay := optInt(opts, "delay", 500); delay != 500 {
			q = append(q, kv{"delay", strconv.Itoa(delay)})
		}
		return From{ID: n.ID, URI: buildURI("file:"+dir, q)}, ""

	case "rest":
		method := strings.ToLower(optString(opts, "method"))
		if method == "" {
			method = "get"
		}
		path := t.sanitizeValue(f.ID, n.ID, "path", optString(opts, "path"))
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		var q []kv
		if consumes := optString(opts, "consumes"); consumes != "" {
			q = append(q, kv{"consumes", consumes})
		}
		if produces := optString(opts, "produces"); produces != "" {
			q = append(q, kv{"produces", produces})
		}
		if explicitOpt(n, "serverIdentityFile") || optString(opts, "serverIdentityPassword") != "" {
			t.warn(f.ID, n.ID, CodePartialMapping, "REST TLS keystore configuration (serverIdentityFile/serverIdentityPassword) must be configured on the Camel HTTP runtime")
		}
		return From{ID: n.ID, URI: buildURI("rest:"+method+":"+path, q)}, ""

	case "https":
		rawPath := t.sanitizeURI(f.ID, n.ID, "path", optString(opts, "path"))
		httpPath := extractHTTPPath(rawPath)
		var q []kv
		if optBool(opts, "matchPrefix") || optBool(opts, "matchOnUriPrefix") {
			q = append(q, kv{"matchOnUriPrefix", "true"})
		}
		t.warn(f.ID, n.ID, CodePartialMapping, fmt.Sprintf("DIF https source mapped to Camel 4 platform-http:%s; configure TLS keystore and listener port in the Camel HTTP runtime", httpPath))
		return From{ID: n.ID, URI: buildURI("platform-http:"+httpPath, q)}, ""

	case "queue":
		qName := optString(opts, "path")
		if qName == "" {
			qName = f.ID
		}
		qName = t.sanitizeValue(f.ID, n.ID, "path", qName)
		return From{ID: n.ID, URI: t.queueScheme + ":" + qName}, ""

	case "topic":
		tName := optString(opts, "path")
		if tName == "" {
			tName = f.ID
		}
		tName = t.sanitizeValue(f.ID, n.ID, "path", tName)
		return From{ID: n.ID, URI: t.topicURI(tName)}, ""

	case "flowlink", "flowlink-async":
		fid := optString(opts, "flowId")
		if fid == "" {
			fid = f.ID
		}
		fid = t.sanitizeValue(f.ID, n.ID, "flowId", fid)
		return From{ID: n.ID, URI: t.flowlinkURI(name, opts, fid)}, ""

	case "ftp", "ftps", "sftp":
		uri := t.buildRemoteURI(f.ID, n, name, true)
		return From{ID: n.ID, URI: uri}, ""

	case "message":
		t.warn(f.ID, n.ID, CodePartialMapping, fmt.Sprintf("DIF in-memory message source mapped to Camel direct:%s", f.ID))
		return From{ID: n.ID, URI: "direct:" + f.ID}, ""

	case "subscribe":
		// Camel has no stream of what leaves a step of another route: the
		// nearest are a wireTap in that route, which changes it, or its events.
		msg := "DIF subscribe source (a subscription to a step of another flow, live or from the message history) has no Apache Camel equivalent; add a wireTap to a seda or jms endpoint after that step in the other route and consume it here"
		t.warn(f.ID, n.ID, CodeUnsupportedStep, msg)
		return From{ID: n.ID, URI: "direct:" + f.ID}, fmt.Sprintf("UNSUPPORTED DIF source %q (%s): %s", n.ID, name, msg)

	default:
		msg := fmt.Sprintf("DIF source %q has no direct Apache Camel mapping", name)
		t.warn(f.ID, n.ID, CodeUnsupportedStep, msg)
		return From{ID: n.ID, URI: "direct:" + f.ID}, fmt.Sprintf("UNSUPPORTED DIF source %q (%s): %s", n.ID, name, msg)
	}
}

func (t *translator) translateChain(flowID string, start *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) []Step {
	var out []Step
	cur := start
	for cur != nil {
		// Check if cur begins a processor block that has an inline step-level catch.
		if cur.Block != "" && len(inlineCatches[cur.Block]) > 0 {
			blockID := cur.Block
			catches := inlineCatches[blockID]
			var trySteps []Step
			var after *flowdef.Node
			for cur != nil && cur.Block == blockID {
				stepOut, next := t.translateNode(flowID, cur, inlineCatches)
				trySteps = append(trySteps, stepOut...)
				after = next
				cur = next
			}
			out = append(out, t.wrapDoTry(flowID, blockID, trySteps, catches, inlineCatches))
			cur = after
			continue
		}

		stepOut, next := t.translateNode(flowID, cur, inlineCatches)
		if cur.Compensate != nil {
			msg := fmt.Sprintf("step %q declares a DIF compensate route (%s), which has no direct Apache Camel equivalent; implement Camel Saga EIP compensation manually", cur.ID, cur.Compensate.ID)
			t.warn(flowID, cur.ID, CodeUnsupportedStep, msg)
			stepOut = append(stepOut, CommentStep{Text: fmt.Sprintf("UNSUPPORTED DIF compensate %q on step %q: %s", cur.Compensate.ID, cur.ID, msg)})
		}
		if len(inlineCatches[cur.ID]) > 0 {
			out = append(out, t.wrapDoTry(flowID, cur.ID, stepOut, inlineCatches[cur.ID], inlineCatches))
		} else {
			out = append(out, stepOut...)
		}
		cur = next
	}
	return out
}

func (t *translator) wrapDoTry(flowID, targetID string, trySteps []Step, handlers []*flowdef.ErrorHandler, inlineCatches map[string][]*flowdef.ErrorHandler) DoTryStep {
	catches := make([]DoCatch, 0, len(handlers))
	for _, h := range handlers {
		var catchSteps []Step
		if h.Route != nil {
			catchSteps = t.translateChain(flowID, h.Route, inlineCatches)
		}
		catches = append(catches, DoCatch{
			Exceptions: t.exceptionsForHandler(flowID, h),
			Steps:      catchSteps,
		})
	}
	return DoTryStep{
		ID:      "try-" + targetID,
		Steps:   trySteps,
		Catches: catches,
	}
}

func (t *translator) translateNode(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) ([]Step, *flowdef.Node) {
	t.checkStepExtras(flowID, n)
	name := stepName(n.URI)
	opts := n.Options
	defer t.scanRemainingSecrets(flowID, n)

	// Routers own their subtrees and return nil (or their continuation node) as next.
	switch name {
	case "content", "if":
		return []Step{t.translateChoice(flowID, n, inlineCatches)}, nil
	case "filter":
		return []Step{t.translateFilter(flowID, n, inlineCatches)}, nil
	case "split", "splitwithnamespace":
		return t.translateSplit(flowID, n, name, inlineCatches)
	case "aggregate":
		return []Step{t.translateAggregate(flowID, n, inlineCatches)}, nil
	case "wiretap":
		return t.translateWireTap(flowID, n, inlineCatches)
	case "recipient":
		return []Step{t.translateRecipient(flowID, n, inlineCatches)}, nil
	case "wastebin":
		return []Step{StopStep{ID: n.ID}}, nil
	}

	var next *flowdef.Node
	if len(n.Next) > 0 {
		next = n.Next[0]
	}

	switch name {
	case "passthrough":
		return nil, next

	case "setbody":
		lang := optString(opts, "language")
		if lang == "" {
			lang = "constant"
		}
		expr := t.sanitizeValue(flowID, n.ID, "expression", optString(opts, "expression"))
		return []Step{SetBodyStep{ID: n.ID, Expression: t.mapExpression(flowID, n.ID, lang, expr)}}, next

	case "setbodyasstring":
		return []Step{SetBodyStep{ID: n.ID, Expression: Expression{Language: "simple", Value: "${bodyAs(String)}"}}}, next

	case "setbodybyheader":
		hdr := t.sanitizeValue(flowID, n.ID, "headerName", optString(opts, "headerName"))
		return []Step{SetBodyStep{ID: n.ID, Expression: Expression{Language: "simple", Value: fmt.Sprintf("${header.%s}", hdr)}}}, next

	case "setheader":
		hName := optString(opts, "name")
		lang := optString(opts, "language")
		if lang == "" {
			lang = "simple"
		}
		val := optString(opts, "value")
		if strings.Contains(val, "ENC(") || isSensitiveHeaderName(hName) && lang == "constant" && val != "" && !strings.HasPrefix(val, "{{") {
			if strings.Contains(val, "ENC(") {
				val = t.replaceSecret(flowID, n.ID, "value")
			}
		}
		return []Step{SetHeaderStep{ID: n.ID, Name: hName, Expression: t.mapExpression(flowID, n.ID, lang, val)}}, next

	case "setheaderbybody":
		hName := optString(opts, "headerName")
		return []Step{SetHeaderStep{ID: n.ID, Name: hName, Expression: Expression{Language: "simple", Value: "${body}"}}}, next

	case "setheaders":
		raw := optString(opts, "headers")
		if raw != "" {
			var entries []struct {
				Name     string `json:"name"`
				Value    string `json:"value"`
				Language string `json:"language"`
			}
			if err := json.Unmarshal([]byte(raw), &entries); err == nil && len(entries) > 0 {
				var out []Step
				for i, e := range entries {
					lang := e.Language
					if lang == "" {
						lang = "constant"
					}
					val := e.Value
					if strings.Contains(val, "ENC(") {
						val = t.replaceSecret(flowID, n.ID, fmt.Sprintf("header_%s", safeIdent(e.Name)))
					}
					stepID := n.ID
					if len(entries) > 1 {
						stepID = fmt.Sprintf("%s-%d", n.ID, i+1)
					}
					out = append(out, SetHeaderStep{ID: stepID, Name: e.Name, Expression: t.mapExpression(flowID, n.ID, lang, val)})
				}
				return out, next
			}
		}
		msg := "setheaders without static message headers has no direct Camel mapping"
		t.warn(flowID, n.ID, CodePartialMapping, msg)
		return []Step{CommentStep{Text: fmt.Sprintf("PARTIAL DIF step %q (setheaders): %s", n.ID, msg)}}, next

	case "removeheaders":
		return []Step{RemoveHeadersStep{
			ID:             n.ID,
			Pattern:        optString(opts, "pattern"),
			ExcludePattern: optString(opts, "excludePattern"),
		}}, next

	case "log":
		var parts []string
		if optBool(opts, "showHeaders") {
			parts = append(parts, "headers=${headers}")
		}
		if optBool(opts, "showBody") {
			parts = append(parts, "body=${body}")
		}
		if optBool(opts, "showException") {
			parts = append(parts, "exception=${exception.message}")
		}
		msg := strings.Join(parts, " ")
		if msg == "" {
			msg = "${body}"
		}
		return []Step{LogStep{ID: n.ID, Message: msg, LoggingLevel: "INFO"}}, next

	case "logger":
		level := strings.ToUpper(optString(opts, "loggingLevel"))
		if level == "" {
			level = "INFO"
		}
		expr := t.sanitizeValue(flowID, n.ID, "expression", optString(opts, "expression"))
		if expr == "" {
			expr = "${body}"
		}
		return []Step{LogStep{ID: n.ID, Message: expr, LoggingLevel: level}}, next

	case "delay":
		ms := optInt(opts, "milliseconds", 5000)
		return []Step{DelayStep{ID: n.ID, Expression: Expression{Language: "constant", Value: strconv.Itoa(ms)}}}, next

	case "throttle":
		maxReq := optInt(opts, "maxRequests", 1)
		period := int64(optInt(opts, "timePeriod", 1000))
		return []Step{ThrottleStep{
			ID:               n.ID,
			Expression:       Expression{Language: "constant", Value: strconv.Itoa(maxReq)},
			TimePeriodMillis: period,
		}}, next

	case "https":
		return []Step{ToStep{ID: n.ID, URI: t.buildHTTPSActionURI(flowID, n)}}, next

	case "rest":
		return []Step{ToStep{ID: n.ID, URI: t.buildRESTActionURI(flowID, n)}}, next

	case "xslt":
		return []Step{ToStep{ID: n.ID, URI: t.buildResourceURI(flowID, n, "xslt", ".xsl")}}, next

	case "velocity":
		return []Step{ToStep{ID: n.ID, URI: t.buildResourceURI(flowID, n, "velocity", ".vm")}}, next

	case "sql", "sql2":
		return []Step{ToStep{ID: n.ID, URI: t.buildSQLURI(flowID, n, name)}}, next

	case "queue":
		qName := optString(opts, "targetQueueId")
		if qName == "" {
			qName = optString(opts, "path")
		}
		if qName == "" {
			qName = flowID
		}
		qName = t.sanitizeValue(flowID, n.ID, "path", qName)
		return []Step{ToStep{ID: n.ID, URI: t.queueScheme + ":" + qName}}, next

	case "topic":
		tName := optString(opts, "path")
		if tName == "" {
			tName = flowID
		}
		tName = t.sanitizeValue(flowID, n.ID, "path", tName)
		return []Step{ToStep{ID: n.ID, URI: t.topicURI(tName)}}, next

	case "flowlink", "flowlink-async":
		target := optString(opts, "targetFlowId")
		if target == "" {
			target = optString(opts, "path")
		}
		target = t.sanitizeValue(flowID, n.ID, "targetFlowId", target)
		return []Step{ToStep{ID: n.ID, URI: t.flowlinkURI(name, opts, target)}}, next

	case "file":
		dir := t.sanitizeValue(flowID, n.ID, "path", optString(opts, "path"))
		var q []kv
		if fn := t.sanitizeValue(flowID, n.ID, "fileName", optString(opts, "fileName")); fn != "" {
			q = append(q, kv{"fileName", fn})
		}
		if fe := optString(opts, "fileExist"); fe != "" && fe != "Override" {
			q = append(q, kv{"fileExist", fe})
		}
		if cs := optString(opts, "charset"); cs != "" && !strings.EqualFold(cs, "utf-8") {
			q = append(q, kv{"charset", cs})
		}
		if !optBoolDefault(opts, "autoCreate", true) {
			q = append(q, kv{"autoCreate", "false"})
		}
		return []Step{ToStep{ID: n.ID, URI: buildURI("file:"+dir, q)}}, next

	case "ftp", "ftps", "sftp":
		return []Step{ToStep{ID: n.ID, URI: t.buildRemoteURI(flowID, n, name, false)}}, next

	case "deadletter":
		dlq := optString(opts, "deadLetterQueue")
		if dlq == "" {
			dlq = "DLQ"
		}
		dlq = t.sanitizeValue(flowID, n.ID, "deadLetterQueue", dlq)
		return []Step{ToStep{ID: n.ID, URI: t.queueScheme + ":" + dlq}}, next

	case "view":
		msg := fmt.Sprintf("DIF view step (%s) has no Apache Camel equivalent; query an external database or state store in Camel", n.URI)
		t.warn(flowID, n.ID, CodeUnsupportedStep, msg)
		return []Step{CommentStep{Text: fmt.Sprintf("UNSUPPORTED DIF step %q (%s): %s", n.ID, name, msg)}}, next

	default:
		msg := fmt.Sprintf("DIF step %q (%s) has no direct Apache Camel mapping", name, n.Kind)
		t.warn(flowID, n.ID, CodeUnsupportedStep, msg)
		return []Step{CommentStep{Text: fmt.Sprintf("UNSUPPORTED DIF step %q (%s): %s", n.ID, name, msg)}}, next
	}
}

func (t *translator) translateChoice(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) ChoiceStep {
	c := ChoiceStep{ID: n.ID}
	if ns := optString(n.Options, "namespace"); ns != "" {
		t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("content router declares XML namespace %q (prefix ns); configure namespace bindings on Camel XPath predicates", ns))
	}
	for i, child := range n.Next {
		var link stepdef.Link
		if i < len(n.Links) {
			link = n.Links[i]
		}
		branchSteps := t.translateChain(flowID, child, inlineCatches)
		if link.Expression == "" {
			c.Otherwise = branchSteps
			continue
		}
		lang := link.Language
		if lang == "" {
			lang = "simple"
		}
		expr := t.sanitizeValue(flowID, n.ID, fmt.Sprintf("when[%d]", i), link.Expression)
		c.When = append(c.When, WhenBranch{
			Expression: t.mapExpression(flowID, n.ID, lang, expr),
			Steps:      branchSteps,
		})
	}
	return c
}

func (t *translator) translateFilter(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) FilterStep {
	lang := optString(n.Options, "language")
	if lang == "" {
		lang = "simple"
	}
	expr := t.sanitizeValue(flowID, n.ID, "expression", optString(n.Options, "expression"))
	var steps []Step
	if len(n.Next) > 0 {
		steps = t.translateChain(flowID, n.Next[0], inlineCatches)
	}
	return FilterStep{
		ID:         n.ID,
		Expression: t.mapExpression(flowID, n.ID, lang, expr),
		Steps:      steps,
	}
}

func (t *translator) translateSplit(flowID string, n *flowdef.Node, name string, inlineCatches map[string][]*flowdef.ErrorHandler) ([]Step, *flowdef.Node) {
	lang := optString(n.Options, "language")
	if lang == "" {
		lang = "xpath"
	}
	expr := t.sanitizeValue(flowID, n.ID, "expression", optString(n.Options, "expression"))
	if name == "splitwithnamespace" {
		prefix := optString(n.Options, "nsprefix")
		ns := optString(n.Options, "namespace")
		if prefix != "" || ns != "" {
			t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("splitwithnamespace binds XML prefix %q=%q; configure Camel XML namespace bindings on the split expression", prefix, ns))
		}
	}

	var splitChild, mainChild *flowdef.Node
	for i, child := range n.Next {
		rule := ""
		if i < len(n.Links) {
			rule = n.Links[i].Rule
		}
		if rule == "split" || len(n.Next) == 1 {
			splitChild = child
		} else {
			mainChild = child
		}
	}

	split := SplitStep{
		ID:                 n.ID,
		Expression:         t.mapExpression(flowID, n.ID, lang, expr),
		ParallelProcessing: optBool(n.Options, "parallelProcessing"),
		Streaming:          optBool(n.Options, "streaming"),
	}
	if splitChild != nil {
		split.Steps = t.translateChain(flowID, splitChild, inlineCatches)
	}
	return []Step{split}, mainChild
}

func (t *translator) translateAggregate(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) AggregateStep {
	corrKey := t.sanitizeValue(flowID, n.ID, "correlationKey", optString(n.Options, "correlationKey"))
	corr := Expression{Language: "constant", Value: "true"}
	if corrKey != "" {
		corr = t.mapExpression(flowID, n.ID, "simple", corrKey)
	}
	aggType := optString(n.Options, "aggregateType")
	if aggType == "" {
		aggType = "xml"
	}
	t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("Camel aggregate requires an aggregationStrategy bean matching DIF aggregateType=%q", aggType))
	if store := optString(n.Options, "store"); store != "" {
		t.warn(flowID, n.ID, CodeDIFOnlyFeature, fmt.Sprintf("DIF aggregate durable store %q has no direct Camel mapping; configure a Camel AggregationRepository", store))
	}
	var steps []Step
	if len(n.Next) > 0 {
		steps = t.translateChain(flowID, n.Next[0], inlineCatches)
	}
	return AggregateStep{
		ID:                 n.ID,
		Correlation:        corr,
		CompletionSize:     optInt(n.Options, "completionSize", 0),
		CompletionTimeout:  int64(optInt(n.Options, "completionTimeout", 0)),
		CompletionInterval: int64(optInt(n.Options, "completionInterval", 0)),
		Steps:              steps,
	}
}

func (t *translator) translateWireTap(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) ([]Step, *flowdef.Node) {
	var tapChild, mainChild *flowdef.Node
	for i, child := range n.Next {
		rule := ""
		if i < len(n.Links) {
			rule = n.Links[i].Rule
		}
		if rule == "wiretap" {
			tapChild = child
		} else {
			mainChild = child
		}
	}

	var tapSteps []Step
	if tapChild != nil {
		tapSteps = t.translateChain(flowID, tapChild, inlineCatches)
	}
	uri := ""
	if len(tapSteps) == 1 {
		if to, ok := tapSteps[0].(ToStep); ok {
			uri = to.URI
		}
	}
	if uri == "" {
		uri = t.allocHelperDirectURI("wiretap-" + safeIdent(n.ID))
		t.helperRoutes = append(t.helperRoutes, Route{
			ID:    fmt.Sprintf("%s-wiretap-%s", flowID, n.ID),
			From:  From{URI: uri},
			Steps: tapSteps,
		})
	}
	return []Step{WireTapStep{ID: n.ID, URI: uri}}, mainChild
}

func (t *translator) translateRecipient(flowID string, n *flowdef.Node, inlineCatches map[string][]*flowdef.ErrorHandler) MulticastStep {
	mc := MulticastStep{
		ID:                 n.ID,
		ParallelProcessing: optBool(n.Options, "parallelProcessing"),
	}
	for i, child := range n.Next {
		branchSteps := t.translateChain(flowID, child, inlineCatches)
		if len(branchSteps) == 1 {
			if to, ok := branchSteps[0].(ToStep); ok {
				mc.Steps = append(mc.Steps, to)
				continue
			}
		}
		uri := t.allocHelperDirectURI(fmt.Sprintf("%s-branch-%d", safeIdent(n.ID), i+1))
		t.helperRoutes = append(t.helperRoutes, Route{
			ID:    fmt.Sprintf("%s-%s-branch-%d", flowID, n.ID, i+1),
			From:  From{URI: uri},
			Steps: branchSteps,
		})
		mc.Steps = append(mc.Steps, ToStep{URI: uri})
	}
	return mc
}

func (t *translator) allocHelperDirectURI(base string) string {
	cand := "direct:" + base
	for i := 2; t.usedHelperURIs[cand]; i++ {
		cand = fmt.Sprintf("direct:%s-%d", base, i)
	}
	t.usedHelperURIs[cand] = true
	return cand
}

func (t *translator) buildHTTPSActionURI(flowID string, n *flowdef.Node) string {
	opts := n.Options
	rawURL := optString(opts, "path")
	if rawURL != "" && !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		rawURL = "https://" + strings.TrimLeft(rawURL, "/")
	}
	sanitized, extraQ := t.sanitizeURLWithQuery(flowID, n.ID, "path", rawURL, "authPassword")
	var q []kv
	q = append(q, extraQ...)
	if method := strings.ToUpper(optString(opts, "httpMethod")); method != "" {
		q = append(q, kv{"httpMethod", method})
	}
	if authMethod := optString(opts, "authMethod"); authMethod != "" && authMethod != "None" {
		q = append(q, kv{"authMethod", authMethod})
	}
	if user := t.sanitizeValue(flowID, n.ID, "authUsername", optString(opts, "authUsername")); user != "" {
		q = append(q, kv{"authUsername", user})
	}
	if pass := optString(opts, "authPassword"); pass != "" {
		ph := t.replaceSecret(flowID, n.ID, "authPassword")
		q = append(q, kv{"authPassword", ph})
	}
	if optBool(opts, "authenticationPreemptive") {
		q = append(q, kv{"authenticationPreemptive", "true"})
	}
	if !optBool(opts, "throwExceptionOnFailure") {
		q = append(q, kv{"throwExceptionOnFailure", "false"})
	}
	if explicitOpt(n, "connectTimeout") {
		if ct := optInt(opts, "connectTimeout", 30000); ct != 30000 {
			q = append(q, kv{"connectTimeout", strconv.Itoa(ct)})
		}
	}
	if explicitOpt(n, "socketTimeout") {
		if st := optInt(opts, "socketTimeout", 30000); st != 30000 {
			q = append(q, kv{"socketTimeout", strconv.Itoa(st)})
		}
	}
	if optBool(opts, "mutualTls") || explicitOpt(n, "trustStoreFile") {
		t.warn(flowID, n.ID, CodePartialMapping, "HTTPS TLS truststore/mutualTls must be configured via a Camel sslContextParameters bean")
	}
	return appendURIQuery(sanitized, q)
}

func (t *translator) buildRESTActionURI(flowID string, n *flowdef.Node) string {
	opts := n.Options
	host := strings.TrimRight(optString(opts, "host"), "/")
	path := optString(opts, "path")
	rawURL := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		if host == "" {
			host = "https://localhost:9002"
		}
		if path != "" {
			rawURL = host + "/" + strings.TrimLeft(path, "/")
		} else {
			rawURL = host
		}
	}
	sanitized, extraQ := t.sanitizeURLWithQuery(flowID, n.ID, "path", rawURL, "authPassword")
	var q []kv
	q = append(q, extraQ...)
	if method := strings.ToUpper(optString(opts, "method")); method != "" {
		q = append(q, kv{"httpMethod", method})
	}
	if !optBoolDefault(opts, "throwExceptionOnFailure", true) {
		q = append(q, kv{"throwExceptionOnFailure", "false"})
	}
	if explicitOpt(n, "trustStoreFile") {
		t.warn(flowID, n.ID, CodePartialMapping, "REST client TLS truststore must be configured via a Camel sslContextParameters bean")
	}
	return appendURIQuery(sanitized, q)
}

func (t *translator) buildResourceURI(flowID string, n *flowdef.Node, scheme, ext string) string {
	opts := n.Options
	if p := t.sanitizeValue(flowID, n.ID, "path", optString(opts, "path")); p != "" {
		return scheme + ":" + p
	}
	resName := ""
	if v, ok := n.Bindings[api.ExportResourceNameBindingKey].(string); ok && v != "" {
		resName = safeIdent(v)
	} else {
		resName = safeIdent(n.ID)
	}
	if !strings.HasSuffix(resName, ext) {
		resName += ext
	}
	t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("inline DIL ref: resource on %s step %q must be externalized to %q on the Camel classpath", scheme, n.ID, resName))
	return scheme + ":" + resName
}

func (t *translator) buildSQLURI(flowID string, n *flowdef.Node, stepKind string) string {
	opts := n.Options
	query := strings.Join(strings.Fields(t.sanitizeValue(flowID, n.ID, "query", optString(opts, "query"))), " ")
	dsName := "dataSource"
	if stepKind == "sql" {
		if ct := safeIdent(optString(opts, "connectionType")); ct != "" {
			dsName = ct + "DataSource"
		}
		if pass := optString(opts, "password"); pass != "" {
			_ = t.replaceSecret(flowID, n.ID, "password")
		}
		t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("configure Camel JDBC DataSource bean #%s externally (using property placeholders for credentials)", dsName))
	} else {
		if ds := safeIdent(optString(opts, "dataSource")); ds != "" {
			dsName = ds
		}
		if rawConn := optString(opts, "connection"); rawConn != "" {
			var connMap map[string]any
			if err := json.Unmarshal([]byte(rawConn), &connMap); err == nil {
				for _, k := range sortedKeys(connMap) {
					val := fmt.Sprint(connMap[k])
					if val == "" || connMap[k] == nil {
						continue
					}
					if isSensitiveOption(k) || strings.Contains(val, "ENC(") {
						_ = t.replaceSecret(flowID, n.ID, k)
					}
				}
			} else if strings.Contains(rawConn, "ENC(") {
				_ = t.replaceSecret(flowID, n.ID, "connection")
			}
		}
		t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("configure Camel JDBC DataSource bean #%s externally (using property placeholders for credentials)", dsName))
	}
	return fmt.Sprintf("sql:%s?dataSource=#%s", query, dsName)
}

func (t *translator) buildRemoteURI(flowID string, n *flowdef.Node, scheme string, isSource bool) string {
	opts := n.Options
	rawPath := optString(opts, "path")
	base := rawPath
	if !strings.HasPrefix(base, scheme+"://") {
		base = scheme + "://" + strings.TrimPrefix(base, "/")
	}
	sanitized, extraQ := t.sanitizeURLWithQuery(flowID, n.ID, "path", base, "password")

	var q []kv
	q = append(q, extraQ...)
	if user := t.sanitizeValue(flowID, n.ID, "userName", optString(opts, "userName")); user != "" {
		q = append(q, kv{"username", user})
	}
	if pass := optString(opts, "password"); pass != "" {
		q = append(q, kv{"password", t.replaceSecret(flowID, n.ID, "password")})
	}
	if pk := optString(opts, "privateKey"); pk != "" {
		if strings.Contains(pk, "BEGIN ") || strings.Contains(pk, "ENC(") || strings.Contains(pk, "\n") {
			q = append(q, kv{"privateKey", t.replaceSecret(flowID, n.ID, "privateKey")})
		} else {
			q = append(q, kv{"privateKeyFile", pk})
			t.warn(flowID, n.ID, CodePartialMapping, fmt.Sprintf("SFTP private key file %q must be provisioned on the Camel runtime", pk))
		}
	}
	if pp := optString(opts, "privateKeyPassphrase"); pp != "" {
		q = append(q, kv{"privateKeyPassphrase", t.replaceSecret(flowID, n.ID, "privateKeyPassphrase")})
	}
	if !optBoolDefault(opts, "passiveMode", true) {
		q = append(q, kv{"passiveMode", "false"})
	}
	if optBool(opts, "binary") {
		q = append(q, kv{"binary", "true"})
	}
	if fn := t.sanitizeValue(flowID, n.ID, "fileName", optString(opts, "fileName")); fn != "" {
		q = append(q, kv{"fileName", fn})
	}
	if isSource {
		if optBool(opts, "recursive") {
			q = append(q, kv{"recursive", "true"})
		}
		if optBool(opts, "delete") {
			q = append(q, kv{"delete", "true"})
		}
		if mv := optString(opts, "move"); mv != "" && (mv != ".archive" || explicitOpt(n, "move")) {
			q = append(q, kv{"move", mv})
		}
		if mvf := optString(opts, "moveFailed"); mvf != "" && (mvf != ".error" || explicitOpt(n, "moveFailed")) {
			q = append(q, kv{"moveFailed", mvf})
		}
		if inc := optString(opts, "include"); inc != "" {
			q = append(q, kv{"include", inc})
		}
		if exc := optString(opts, "exclude"); exc != "" {
			q = append(q, kv{"exclude", exc})
		}
		if delay := optInt(opts, "delay", 60000); delay != 60000 {
			q = append(q, kv{"delay", strconv.Itoa(delay)})
		}
		if initDelay := optInt(opts, "initialDelay", 60000); initDelay != 60000 {
			q = append(q, kv{"initialDelay", strconv.Itoa(initDelay)})
		}
		if maxMsg := optInt(opts, "maxMessagesPerPoll", 1); maxMsg > 1 {
			q = append(q, kv{"maxMessagesPerPoll", strconv.Itoa(maxMsg)})
		}
	} else {
		if fe := optString(opts, "fileExist"); fe != "" && fe != "Override" {
			q = append(q, kv{"fileExist", fe})
		}
	}
	if scheme == "ftps" {
		if optBool(opts, "implicit") {
			q = append(q, kv{"isImplicit", "true"})
		}
		if explicitOpt(n, "trustStoreFile") {
			t.warn(flowID, n.ID, CodePartialMapping, "FTPS truststore must be configured on the Camel FTPS endpoint")
		}
	}
	if scheme == "sftp" {
		if !optBoolDefault(opts, "strictHostKeyChecking", true) {
			q = append(q, kv{"strictHostKeyChecking", "no"})
		}
		if kh := optString(opts, "knownHostsFile"); kh != "" {
			q = append(q, kv{"knownHostsFile", kh})
		}
	}
	return appendURIQuery(sanitized, q)
}

func (t *translator) topicURI(name string) string {
	if t.queueScheme == QueueSchemeSEDA {
		return "seda:" + name + "?multipleConsumers=true"
	}
	return t.queueScheme + ":topic:" + name
}

func (t *translator) flowlinkURI(stepKind string, opts map[string]any, flowID string) string {
	if stepKind == "flowlink-async" ||
		strings.EqualFold(optString(opts, "transport"), "async") ||
		strings.EqualFold(optString(opts, "exchange"), "one-way") ||
		strings.EqualFold(optString(opts, "exchangePattern"), "InOnly") {
		return "seda:" + flowID
	}
	return "direct:" + flowID
}

func (t *translator) mapExpression(flowID, stepID, lang, value string) Expression {
	norm := strings.ToLower(strings.TrimSpace(lang))
	switch norm {
	case "", "constant":
		return Expression{Language: "constant", Value: value}
	case "simple":
		if strings.Contains(value, "${jq(") || strings.Contains(value, "${var.") {
			t.warn(flowID, stepID, CodePartialMapping, "expression uses DIF-specific simple extensions (${jq(...)} or ${var.*}); review Camel Simple compatibility")
		}
		return Expression{Language: "simple", Value: value}
	case "xpath", "jsonpath", "tokenize", "xtokenize", "header":
		return Expression{Language: norm, Value: value}
	default:
		t.warn(flowID, stepID, CodePartialMapping, fmt.Sprintf("expression language %q mapped to Camel simple", lang))
		return Expression{Language: "simple", Value: value}
	}
}

func (t *translator) checkStepExtras(flowID string, n *flowdef.Node) {
	for _, l := range n.Links {
		if l.Format != "" {
			t.warn(flowID, n.ID, CodeDIFOnlyFeature, fmt.Sprintf("typed link format %q on outbound link from step %q is a DIF-only runtime contract", l.Format, n.ID))
		}
	}
	if len(n.After) > 0 || len(n.OnError) > 0 {
		t.warn(flowID, n.ID, CodeDIFOnlyFeature, fmt.Sprintf("detached interceptor observer chain on step %q is a DIF-only feature", n.ID))
	}
}

// scanRemainingSecrets guarantees that any sensitive option or ENC(...) value
// on a node that was not already replaced still emits a secret-placeholder
// warning (and is never emitted raw).
func (t *translator) scanRemainingSecrets(flowID string, n *flowdef.Node) {
	for _, k := range sortedKeys(n.Options) {
		v, ok := n.Options[k].(string)
		if !ok || v == "" {
			continue
		}
		if isSensitiveOption(k) || strings.Contains(v, "ENC(") {
			t.replaceSecret(flowID, n.ID, k)
		}
	}
}

// --- Secret Sanitization ---

func isSensitiveOption(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "password", "authpassword", "accesstoken", "clientsecret", "refreshtoken",
		"privatekey", "privatekeypassphrase", "truststorepassword", "serveridentitypassword",
		"token", "auth", "secret", "passphrase", "apikey", "api_key", "access_token",
		"client_secret", "refresh_token":
		return true
	}
	for _, sub := range []string{"password", "secret", "passphrase", "privatekey", "accesstoken", "refreshtoken"} {
		if strings.Contains(low, sub) {
			return true
		}
	}
	return false
}

func isSensitiveHeaderName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "authorization" || low == "x-api-key" || low == "api-key" || strings.Contains(low, "token") || strings.Contains(low, "secret")
}

func placeholderFor(stepID, optName string) string {
	switch optName {
	case "serverIdentityPassword":
		return "{{DIF_SERVER_IDENTITY_PASSWORD}}"
	case "trustStorePassword":
		return "{{DIF_TRUSTSTORE_PASSWORD}}"
	}
	return fmt.Sprintf("{{dif.%s.%s}}", safeIdent(stepID), safeIdent(optName))
}

func (t *translator) replaceSecret(flowID, stepID, optName string) string {
	ph := placeholderFor(stepID, optName)
	key := flowID + "\x00" + stepID + "\x00" + optName
	if !t.secretWarned[key] {
		t.secretWarned[key] = true
		t.warn(flowID, stepID, CodeSecretPlaceholder, fmt.Sprintf("sensitive option %q replaced with Camel property placeholder %s", optName, ph))
	}
	return ph
}

func (t *translator) sanitizeValue(flowID, stepID, optName, val string) string {
	if val == "" {
		return ""
	}
	if isSensitiveOption(optName) || strings.Contains(val, "ENC(") {
		return t.replaceSecret(flowID, stepID, optName)
	}
	return val
}

func (t *translator) sanitizeURI(flowID, stepID, optName, raw string) string {
	sanitized, _ := t.sanitizeURLWithQuery(flowID, stepID, optName, raw, "password")
	return sanitized
}

func (t *translator) sanitizeURLWithQuery(flowID, stepID, optName, raw, passOptName string) (string, []kv) {
	if raw == "" {
		return "", nil
	}
	if strings.Contains(raw, "ENC(") && !strings.Contains(raw, "://") {
		return t.replaceSecret(flowID, stepID, optName), nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "ENC(") || strings.Contains(raw, "@") {
			return t.replaceSecret(flowID, stepID, optName), nil
		}
		return raw, nil
	}
	var extra []kv
	if u.User != nil {
		user := u.User.Username()
		if _, hasPass := u.User.Password(); hasPass {
			ph := t.replaceSecret(flowID, stepID, passOptName)
			if passOptName == "authPassword" {
				if user != "" {
					extra = append(extra, kv{"authUsername", user})
				}
				extra = append(extra, kv{"authPassword", ph})
				u.User = nil
			} else {
				if user != "" {
					extra = append(extra, kv{"username", user})
				}
				extra = append(extra, kv{"password", ph})
				u.User = nil
			}
		} else if strings.Contains(user, "ENC(") {
			u.User = url.User(t.replaceSecret(flowID, stepID, "username"))
		}
	}
	if u.RawQuery != "" {
		vals, qerr := url.ParseQuery(u.RawQuery)
		if qerr == nil {
			var rebuilt []kv
			for _, k := range sortedKeys(toAnyMap(vals)) {
				for _, v := range vals[k] {
					if isSensitiveOption(k) || strings.Contains(v, "ENC(") {
						v = t.replaceSecret(flowID, stepID, k)
					}
					rebuilt = append(rebuilt, kv{k, v})
				}
			}
			u.RawQuery = ""
			return appendURIQuery(u.String(), rebuilt), extra
		}
	}
	res := u.String()
	if strings.Contains(res, "ENC(") {
		return t.replaceSecret(flowID, stepID, optName), extra
	}
	return res, extra
}

// --- URI & Option Helpers ---

type kv struct{ k, v string }

func buildURI(base string, params []kv) string {
	return appendURIQuery(base, params)
}

func appendURIQuery(base string, params []kv) string {
	if len(params) == 0 {
		return base
	}
	parts := make([]string, 0, len(params))
	for _, p := range params {
		parts = append(parts, formatQueryParam(p.k, p.v))
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + strings.Join(parts, "&")
}

func formatQueryParam(k, v string) string {
	// Keep Camel property placeholders {{...}} unescaped so Camel resolves them before URI parsing.
	if strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}") {
		return k + "=" + v
	}
	return url.QueryEscape(k) + "=" + url.QueryEscape(v)
}

func extractHTTPPath(raw string) string {
	if raw == "" {
		return "/"
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil && u.Path != "" {
			return u.Path
		}
	}
	if !strings.HasPrefix(raw, "/") {
		return "/" + raw
	}
	return raw
}

func stepName(uri string) string {
	name, _, _ := strings.Cut(uri, ":")
	return name
}

func safeIdent(s string) string {
	if s == "" {
		return "step"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func optString(opts map[string]any, key string) string {
	if opts == nil {
		return ""
	}
	v, ok := opts[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func optInt(opts map[string]any, key string, def int) int {
	if opts == nil {
		return def
	}
	v, ok := opts[key]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func optBool(opts map[string]any, key string) bool {
	return optBoolDefault(opts, key, false)
}

func optBoolDefault(opts map[string]any, key string, def bool) bool {
	if opts == nil {
		return def
	}
	v, ok := opts[key]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(x)); err == nil {
			return b
		}
	}
	return def
}

func explicitOpt(n *flowdef.Node, key string) bool {
	if n == nil || n.Bindings == nil {
		return false
	}
	m, _ := n.Bindings[api.ExportExplicitOptionsBindingKey].(map[string]bool)
	return m[key]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func toAnyMap(v url.Values) map[string]any {
	out := make(map[string]any, len(v))
	for k, vals := range v {
		out[k] = vals
	}
	return out
}

func treeSteps(source *flowdef.Node) map[string]bool {
	ids := map[string]bool{}
	seen := map[*flowdef.Node]bool{}
	var walk func(*flowdef.Node)
	walk = func(n *flowdef.Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		ids[n.ID] = true
		if n.Block != "" {
			ids[n.Block] = true
		}
		for _, next := range n.Next {
			walk(next)
		}
	}
	walk(source)
	delete(ids, "")
	return ids
}
