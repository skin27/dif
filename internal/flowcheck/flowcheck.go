// Package flowcheck checks a flow statically: it walks the flow's graph,
// infers what is known about the message on every link from what each step is
// known to do to it (its Effect), and reports what cannot work before anything
// runs.
//
// Typing is gradual and never wrong. A step without an effect makes the
// message unknown, and unknown produces no diagnostic. An Error means that
// every message reaching the step fails there; anything less certain is a
// Warning. The package works on the DSL-independent flow model; the caller
// supplies the effects.
package flowcheck

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	flowdef "dif/flows/definition"
	names "dif/internal/suggest"
	stepdef "dif/steps/definition"
)

// Effect is what a step does to a message; see stepdef.Effect.
type Effect = stepdef.Effect

// Severities.
const (
	Error   = "error"   // every message that reaches the step fails there
	Warning = "warning" // the flow probably does not do what it means to
	Info    = "info"    // worth knowing
)

// Diagnostic codes.
const (
	CodeBodyMismatch        = "body-mismatch"           // the step needs a body of another family
	CodeContentTypeMismatch = "content-type-mismatch"   // the step checks Content-Type, which is set to another media type
	CodeFormatMismatch      = "format-mismatch"         // the step expects another named format of the same family
	CodeLinkFormatMismatch  = "link-format-mismatch"    // the body leaving a step contradicts the format declared on its outbound link
	CodeHeaderNotSet        = "header-not-set"          // an expression reads a header that no step before it sets
	CodeVarNotSet           = "var-not-set"             // an expression reads a flow variable that no step before it sets
	CodeNoOtherwise         = "no-otherwise"            // a content router whose links all have a condition
	CodeUnreachable         = "unreachable"             // steps after a step that stops every message
	CodeHandlerMatchesNone  = "handler-matches-nothing" // an error handler whose errorStep or errorUri matches no step
	CodeHandlerShadowed     = "handler-shadowed"        // an error handler with the same match options as one before it
	CodeReplyMismatch       = "reply-mismatch"          // the reply of a contracted flow breaks the contract's output format
	CodeConcurrencyHazard   = "concurrency-hazard"      // an unkeyed stateful step (such as aggregate) in a concurrent unpartitioned flow
	CodeHeaderLeak          = "header-leak"             // an open flow sends the headers a wire source took in on to another wire
	CodeExchangeStep        = "exchange-step"           // setoneway or setrequestreply sets the exchange in the middle of the flow
	CodeReplyUnused         = "reply-unused"            // a return in a flow whose source is one-way, so nothing receives the reply
	CodeExchangeMismatch    = "exchange-mismatch"       // a request-reply call into a flow whose source is one-way
)

// Diagnostic is a finding of the check of a flow, or of the validation of its
// steps. File, Line and Col point into the DIL text the flow was written in;
// they are empty for a DIL JSON document, which has codes and hints but no
// positions.
type Diagnostic struct {
	Flow     string `json:"flow"`
	Step     string `json:"step,omitempty"` // the step or error handler it is about; "" for the flow
	Severity string `json:"severity"`       // Error, Warning or Info
	Code     string `json:"code"`           // a stable short id, such as body-mismatch
	Message  string `json:"message"`
	// File is the document the flow comes from, as it was named.
	File string `json:"file,omitempty"`
	// Line and Col are where in File (DIL text) it is, both from 1; Col counts
	// characters. Length is how many characters it spans on that line.
	Line   int `json:"line,omitempty"`
	Col    int `json:"col,omitempty"`
	Length int `json:"length,omitempty"`
	// Option is the step option it is about, if any.
	Option string `json:"option,omitempty"`
	// Hint says what probably fixes it, such as "did you mean method?".
	Hint string `json:"hint,omitempty"`
	// LinkIndex is the 0-based outbound link index on Step for link diagnostics;
	// used by source-map location and omitted from JSON output.
	LinkIndex int `json:"-"`
}

// String writes the diagnostic on one line: severity, code, flow, step and
// message, after file:line:col when it has a position. The hint is left out.
func (d Diagnostic) String() string {
	s := ""
	if d.Line > 0 {
		if d.File != "" {
			s = d.File + ":"
		}
		s += fmt.Sprintf("%d:%d: ", d.Line, d.Col)
	}
	s += d.Severity + " " + d.Code + ": "
	if d.Flow != "" {
		s += "flow " + d.Flow
		if d.Step != "" {
			s += ", step " + d.Step
		}
		s += ": "
	}
	return s + d.Message
}

// maxVisits bounds how often the type on the inbound link of a step may grow
// before it is taken as unknown, for a graph with a cycle.
const maxVisits = 8

// Steps tells the checks what is known about the steps of a flow. Either
// function may be nil, and either may return nil for a step that is unknown.
type Steps struct {
	Effect   func(*flowdef.Node) *Effect           // what the step does to a message
	Endpoint func(*flowdef.Node) *stepdef.Endpoint // the exchange of the step
}

type checker struct {
	flow     *flowdef.Flow
	effectOf func(*flowdef.Node) *Effect
	endpoint func(*flowdef.Node) *stepdef.Endpoint
	effects  map[*flowdef.Node]*Effect
	in       map[*flowdef.Node]Type   // the type of the message a step gets
	out      map[*flowdef.Node][]Type // the type leaving a step per outbound link, before link narrowing
	visits   map[*flowdef.Node]int
	nodes    []*flowdef.Node // in the order they were first reached
	diags    []Diagnostic
}

// Check checks flow f, with effectOf telling what each step does (nil: it is
// unknown), and returns its diagnostics in a deterministic order: by the order
// of the steps in the flow, then by code and message.
func Check(f *flowdef.Flow, effectOf func(*flowdef.Node) *Effect) []Diagnostic {
	return CheckSteps(f, Steps{Effect: effectOf})
}

// CheckSteps checks flow f as Check does, with s telling what each step does
// and what its exchange is.
func CheckSteps(f *flowdef.Flow, s Steps) []Diagnostic {
	if f == nil || f.Source == nil {
		return nil
	}
	c := &checker{flow: f, effectOf: s.Effect, endpoint: s.Endpoint, effects: map[*flowdef.Node]*Effect{}, in: map[*flowdef.Node]Type{}, out: map[*flowdef.Node][]Type{}, visits: map[*flowdef.Node]int{}}

	// A source makes the message: before it there is nothing, and flow-scoped
	// variables always start empty on flow entry.
	src := c.effect(f.Source)
	entry := Type{Closed: true, VarsClosed: true}
	c.reach(f.Source, entry)
	out := apply(src, entry, f.Source.ID)
	if src == nil {
		out.VarsClosed = true
	} else {
		// A message sent to the flow by hand carries the headers of its configured message.
		for k := range f.Input {
			if k != "body" && !strings.HasPrefix(k, "metadata.") {
				if p, _ := out.presence(k); p == 0 {
					out.set(k, Maybe)
				}
			}
		}
	}
	c.checkPartition(out)
	c.follow(f.Source, src, out)
	for _, h := range f.ErrorHandlers() {
		if h.Route != nil {
			c.reach(h.Route, Type{}) // a failure can come from anywhere
		}
	}

	for _, n := range c.nodes {
		c.checkStep(n)
	}
	c.checkConcurrency()
	c.checkHeaderLeak()
	c.checkHandlers()
	c.checkReply()
	c.checkExchange()

	order := map[string]int{"": 0}
	for i, n := range c.nodes {
		if _, ok := order[n.ID]; !ok {
			order[n.ID] = i + 1
		}
	}
	for i, h := range f.ErrorHandlers() {
		if _, ok := order[h.ID]; !ok {
			order[h.ID] = len(c.nodes) + i + 1
		}
	}
	slices.SortStableFunc(c.diags, func(a, b Diagnostic) int {
		if a.Step != b.Step {
			return order[a.Step] - order[b.Step]
		}
		if a.Code != b.Code {
			return strings.Compare(a.Code, b.Code)
		}
		return strings.Compare(a.Message, b.Message)
	})
	return slices.CompactFunc(c.diags, func(a, b Diagnostic) bool { return a == b })
}

func (c *checker) effect(n *flowdef.Node) *Effect {
	e, ok := c.effects[n]
	if !ok {
		if c.effectOf != nil {
			e = c.effectOf(n)
		}
		c.effects[n] = e
	}
	return e
}

// reach records that a message of type t reaches step n, and follows it on.
func (c *checker) reach(n *flowdef.Node, t Type) {
	if n == nil {
		return
	}
	if old, seen := c.in[n]; seen {
		joined := join(old, t)
		if equal(joined, old) {
			return
		}
		c.visits[n]++
		if c.visits[n] > maxVisits {
			joined = Type{}
		}
		t = joined
	} else {
		c.nodes = append(c.nodes, n)
	}
	c.in[n] = t
	if n == c.flow.Source {
		return // the source's outbound links are followed by Check
	}
	for _, onErr := range n.OnError {
		c.reach(onErr, t)
	}
	e := c.effect(n)
	if e != nil && e.Stops {
		return
	}
	out := apply(e, t, n.ID)
	for _, after := range n.After {
		c.reach(after, out)
	}
	if n.Compensate != nil && n.Compensate.Route != nil {
		compIn := out
		compIn.Headers = maps.Clone(out.Headers)
		compIn.Vars = maps.Clone(out.Vars)
		for _, hdr := range []string{"rollback.step", "rollback.failedStep", "rollback.error", "rollback.targetState", "rollback.mode"} {
			compIn.set(hdr, Set)
		}
		c.reach(n.Compensate.Route, compIn)
	}
	c.follow(n, e, out)
}

// follow sends the message that comes out of step n along its links. For a
// router with link effects, out is recomputed per link. A link that declares a
// format narrows the message type downstream along that link.
func (c *checker) follow(n *flowdef.Node, e *Effect, out Type) {
	if len(n.Next) > 0 && len(c.out[n]) != len(n.Next) {
		c.out[n] = make([]Type, len(n.Next))
	}
	for i, next := range n.Next {
		t := out
		if e != nil && i < len(e.Links) && e.Links[i] != nil {
			t = apply(e.Links[i], c.in[n], n.ID)
		}
		c.out[n][i] = t
		if i < len(n.Links) && n.Links[i].Format != "" {
			t = narrowLink(t, n.Links[i], n.ID)
		}
		c.reach(next, t)
	}
}

func (c *checker) report(step, severity, code, format string, args ...any) {
	c.reportOption(step, "", severity, code, format, args...)
}

// reportOption reports a finding about an option of a step (or, for step "",
// of the flow).
func (c *checker) reportOption(step, option, severity, code, format string, args ...any) {
	c.diags = append(c.diags, Diagnostic{Flow: c.flow.ID, Step: step, Severity: severity, Code: code, Message: fmt.Sprintf(format, args...), Option: option})
}

// stepName is the name of the step of n, as its URI starts with it.
func stepName(n *flowdef.Node) string {
	name, _, _ := strings.Cut(n.URI, ":")
	return name
}

func (c *checker) checkStep(n *flowdef.Node) {
	c.checkLinks(n)
	e := c.effect(n)
	if e == nil {
		return
	}
	t := c.in[n]
	if n != c.flow.Source {
		c.checkBody(n, e.Requires, e.Tolerant, t)
		c.checkReads(n, e.Reads, t)
		c.checkVarReads(n, e.ReadsVars, t)
	}
	if e.Stops && len(n.Next) > 0 {
		var ids []string
		for _, next := range n.Next {
			ids = append(ids, next.ID)
		}
		c.report(n.ID, Warning, CodeUnreachable, "%s stops every message, so the steps after it never run: %s", stepName(n), strings.Join(ids, ", "))
	}
	if e.Otherwise && len(n.Links) == len(n.Next) && len(n.Next) > 0 {
		otherwise := false
		for _, l := range n.Links {
			otherwise = otherwise || l.Expression == ""
		}
		if !otherwise {
			c.report(n.ID, Warning, CodeNoOtherwise, "every outbound link has a condition, so a message none of them holds for stops here; add a link without a condition")
		}
	}
}

// from says which step made something known, for a message.
func from(step string) string {
	if step == "" {
		return ""
	}
	return " (from step " + step + ")"
}

// checkBody reports a body that step n cannot take.
func (c *checker) checkBody(n *flowdef.Node, need stepdef.BodyType, tolerant bool, t Type) {
	what := stepName(n)
	if need.Media != "" && t.Body.Media != "" && normalMedia(need.Media) != t.Body.Media {
		c.report(n.ID, Error, CodeContentTypeMismatch, "%s needs Content-Type %s, but Content-Type is %s here%s",
			what, normalMedia(need.Media), t.Body.Media, from(t.mediaFrom))
		return
	}
	switch severity := conflict(t.Body.Family, need.Family); {
	case severity == "":
	case severity == Error && tolerant:
		c.report(n.ID, Warning, CodeBodyMismatch, "%s expects %s body, but the body is %s here%s, so the step cannot do anything useful with it",
			what, aLabel(need.Family), label(t.Body.Family), from(t.familyFrom))
		return
	default:
		c.report(n.ID, severity, CodeBodyMismatch, "%s needs %s body, but the body is %s here%s",
			what, aLabel(need.Family), label(t.Body.Family), from(t.familyFrom))
		return
	}
	if need.Format != "" && t.Body.Format != "" && need.Format != t.Body.Format {
		c.report(n.ID, Warning, CodeFormatMismatch, "%s expects format %s, but the body has format %s here%s; they may not be compatible",
			what, need.Format, t.Body.Format, from(t.familyFrom))
	}
}

// conflict returns the severity of a body of family have at a step that needs
// family need: Error when the step always fails on it (a JSON parser on XML,
// an XML parser on JSON, either on binary data), Warning when it may. Plain
// text may be anything, and anything is text, so text never conflicts.
func conflict(have, need string) string {
	switch {
	case have == "" || need == "" || have == need || need == stepdef.FamilyText || have == stepdef.FamilyText:
		return ""
	case (need == stepdef.FamilyJSON || need == stepdef.FamilyXML) &&
		(have == stepdef.FamilyJSON || have == stepdef.FamilyXML || have == stepdef.FamilyBinary):
		return Error
	}
	return Warning
}

// aLabel is label with its article: "a JSON", "an XML".
func aLabel(family string) string {
	if family == stepdef.FamilyXML {
		return "an " + label(family)
	}
	return "a " + label(family)
}

func label(family string) string {
	switch family {
	case stepdef.FamilyJSON, stepdef.FamilyXML, stepdef.FamilyCSV, stepdef.FamilyYAML:
		return strings.ToUpper(family)
	case stepdef.FamilyBinary:
		return "binary"
	}
	return family
}

// linkSpec returns the body family and canonical named-format identity for an
// outbound link with Format set. Built-in families have an empty formatID.
func linkSpec(l stepdef.Link) (family, formatID string) {
	family = l.FormatFamily
	if family == "" {
		switch strings.ToLower(l.Format) {
		case stepdef.FamilyJSON, stepdef.FamilyXML, stepdef.FamilyCSV, stepdef.FamilyYAML, stepdef.FamilyText, stepdef.FamilyBinary:
			family = strings.ToLower(l.Format)
		}
	}
	if l.FormatIdentity != "" {
		formatID = l.FormatIdentity
	} else if l.Format != "" && strings.ToLower(l.Format) != family {
		formatID = l.Format
	}
	return family, formatID
}

// linkFamilyConflict reports whether a message of body family have statically
// contradicts a link declaring family need.
func linkFamilyConflict(have, need string) bool {
	switch {
	case have == "" || need == "" || have == need:
		return false
	case need == stepdef.FamilyBinary:
		return false // bytes or string satisfies binary
	case have == stepdef.FamilyText:
		return false // plain text may be JSON, XML, CSV, or YAML
	case need == stepdef.FamilyText:
		return have == stepdef.FamilyBinary
	default:
		return true
	}
}

// narrowLink narrows t to the format declared on outbound link l of step.
func narrowLink(t Type, l stepdef.Link, step string) Type {
	needFamily, needFormat := linkSpec(l)
	if needFamily != "" {
		if t.Body.Family != needFamily {
			t.Body.Family = needFamily
			t.Body.Format = ""
			t.familyFrom = step
		} else if t.familyFrom == "" {
			t.familyFrom = step
		}
	}
	if needFormat != "" {
		t.Body.Format = needFormat
		if t.familyFrom == "" {
			t.familyFrom = step
		}
	}
	return t
}

// checkLinks checks each outbound link of n that declares a format against the
// message type leaving n on that link.
func (c *checker) checkLinks(n *flowdef.Node) {
	outs := c.out[n]
	for i, l := range n.Links {
		if l.Format == "" || i >= len(outs) || i >= len(n.Next) {
			continue
		}
		t := outs[i]
		needFamily, needFormat := linkSpec(l)
		target := n.Next[i].ID
		if linkFamilyConflict(t.Body.Family, needFamily) {
			var msg string
			if strings.EqualFold(l.Format, needFamily) {
				msg = fmt.Sprintf("outbound link to %s declares format %s, but the body is %s here%s",
					target, l.Format, label(t.Body.Family), from(t.familyFrom))
			} else {
				msg = fmt.Sprintf("outbound link to %s declares format %s (%s), but the body is %s here%s",
					target, l.Format, label(needFamily), label(t.Body.Family), from(t.familyFrom))
			}
			c.diags = append(c.diags, Diagnostic{
				Flow:      c.flow.ID,
				Step:      n.ID,
				Severity:  Error,
				Code:      CodeLinkFormatMismatch,
				Message:   msg,
				LinkIndex: i,
			})
			continue
		}
		if needFormat != "" && t.Body.Format != "" && needFormat != t.Body.Format {
			c.diags = append(c.diags, Diagnostic{
				Flow:      c.flow.ID,
				Step:      n.ID,
				Severity:  Error,
				Code:      CodeLinkFormatMismatch,
				Message:   fmt.Sprintf("outbound link to %s declares format %s, but the body has format %s here%s", target, l.Format, t.Body.Format, from(t.familyFrom)),
				LinkIndex: i,
			})
		}
	}
}

// provided reports whether the engine or the message itself always provides
// header name: the identity and request headers, metadata and the error headers.
func provided(name string) bool {
	switch name = strings.ToLower(name); name {
	case "message-id", "correlation-id", "causation-id", "reply-to", "request-id", "reply-deadline", "reply-status", "reply-reason", "body":
		return true
	}
	return strings.HasPrefix(name, "metadata.") || strings.HasPrefix(name, "error.")
}

// checkReads reports the headers step n reads that no step before it sets.
func (c *checker) checkReads(n *flowdef.Node, reads [][]string, t Type) {
	if !t.Closed {
		return
	}
	for _, names := range reads {
		if len(names) == 0 {
			continue
		}
		unset := true
		for _, name := range names {
			if p, _ := t.presence(name); p != 0 || provided(name) || name == "" {
				unset = false
			}
		}
		if !unset {
			continue
		}
		name := names[0]
		hint := ""
		if s := suggest(name, t.Headers); s != "" {
			hint = fmt.Sprintf("; did you mean %q?", s)
		}
		c.report(n.ID, Warning, CodeHeaderNotSet, "%s reads header %q, which no step before it sets%s", stepName(n), name, hint)
	}
}

// checkVarReads reports the flow-scoped variables step n reads that no step
// before it sets.
func (c *checker) checkVarReads(n *flowdef.Node, reads [][]string, t Type) {
	if !t.VarsClosed {
		return
	}
	for _, varNames := range reads {
		if len(varNames) == 0 {
			continue
		}
		unset := true
		for _, name := range varNames {
			if p, _ := t.varPresence(name); p != 0 || name == "" {
				unset = false
			}
		}
		if !unset {
			continue
		}
		name := varNames[0]
		hint := ""
		if s := suggest(name, t.Vars); s != "" {
			hint = names.Phrase([]string{s})
		}
		c.diags = append(c.diags, Diagnostic{
			Flow:     c.flow.ID,
			Step:     n.ID,
			Severity: Warning,
			Code:     CodeVarNotSet,
			Message:  fmt.Sprintf("%s reads variable %q, which no step before it sets", stepName(n), name),
			Hint:     hint,
		})
	}
}

// suggest returns the known header closest to name, if it is a few edits away.
func suggest(name string, headers map[string]header) string {
	known := make([]string, 0, len(headers))
	for _, h := range headers {
		known = append(known, h.name)
	}
	if s := names.Closest(name, known, 1); len(s) > 0 {
		return s[0]
	}
	return ""
}

// checkHandlers reports error handlers that can never be chosen.
func (c *checker) checkHandlers() {
	var ids, schemes []string
	for _, n := range c.nodes {
		ids = append(ids, n.ID)
		if n.Block != "" {
			ids = append(ids, n.Block) // errorStep also takes the steps of a block by the id of the block
		}
		schemes = append(schemes, stepName(n))
	}
	matchesNone := func(pattern string, values []string) bool {
		re, err := glob(pattern)
		if err != nil {
			return false
		}
		return !slices.ContainsFunc(values, re.MatchString)
	}
	for i, h := range c.flow.Handlers {
		if len(h.Patterns) == 0 {
			continue
		}
		if !h.FromIntegration {
			if p, ok := h.Patterns["errorStep"]; ok && matchesNone(p, ids) {
				c.reportOption(h.ID, "errorStep", Warning, CodeHandlerMatchesNone, "its errorStep matches no step of the flow, so it never takes a failure")
			}
			if p, ok := h.Patterns["errorUri"]; ok && matchesNone(p, schemes) {
				c.reportOption(h.ID, "errorUri", Warning, CodeHandlerMatchesNone, "its errorUri matches the URI scheme of no step of the flow, so it never takes a failure")
			}
		}
		for _, before := range c.flow.Handlers[:i] {
			if h.FromIntegration && !before.FromIntegration {
				continue // the flow intentionally overrides the inherited integration default
			}
			if equalPatterns(before.Patterns, h.Patterns) {
				c.report(h.ID, Warning, CodeHandlerShadowed, "it has the same match options as error handler %s, which is tried first, so it is never chosen", before.ID)
				break
			}
		}
	}
}

func equalPatterns(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// glob compiles a pattern of an error handler, in which * stands for any text
// and ? for one character, as flows/impl does.
func glob(s string) (*regexp.Regexp, error) {
	q := regexp.QuoteMeta(s)
	q = strings.ReplaceAll(q, `\*`, `(?s:.*)`)
	q = strings.ReplaceAll(q, `\?`, `(?s:.)`)
	return regexp.Compile("^" + q + "$")
}

// checkReply reports the reply of a flow with a service contract that cannot
// have the contract's output format, when the reply is certain: the flow is
// one chain of steps without a router and without a step that chooses the reply.
func (c *checker) checkReply() {
	src := c.effect(c.flow.Source)
	if src == nil || src.ReplyNeeds == (stepdef.BodyType{}) {
		return
	}
	n := c.flow.Source
	for len(n.Next) == 1 {
		n = n.Next[0]
		e := c.effect(n)
		if e == nil || e.Reply || e.Stops || len(e.Links) > 0 || n.Kind == flowdef.Router {
			return
		}
	}
	if len(n.Next) != 0 {
		return
	}
	end := apply(c.effect(n), c.in[n], n.ID) // the source's in is the empty message
	need := src.ReplyNeeds
	switch {
	case need.Media != "" && end.Body.Media != "" && normalMedia(need.Media) != end.Body.Media:
		c.report(n.ID, Error, CodeReplyMismatch, "the reply of the flow ends here with Content-Type %s%s, but its service contract needs %s",
			end.Body.Media, from(end.mediaFrom), normalMedia(need.Media))
	case conflict(end.Body.Family, need.Family) != "":
		c.report(n.ID, conflict(end.Body.Family, need.Family), CodeReplyMismatch, "the reply of the flow ends here with %s body%s, but its service contract needs %s",
			aLabel(end.Body.Family), from(end.familyFrom), label(need.Family))
	}
}

// checkConcurrency warns when a concurrent unpartitioned flow contains an
// aggregate step without correlationKey, where concurrent messages race into
// a single shared aggregation bucket.
func (c *checker) checkConcurrency() {
	if c.flow.Concurrency <= 1 || c.flow.PartitionExpr != "" || c.flow.PartitionKey != nil {
		return
	}
	for _, n := range c.nodes {
		if stepName(n) != "aggregate" {
			continue
		}
		key, _ := n.Options["correlationKey"].(string)
		if strings.TrimSpace(key) == "" {
			c.report(n.ID, Warning, CodeConcurrencyHazard, "aggregate without correlationKey in a concurrent flow without partitionBy races messages into one group; set correlationKey or partitionBy")
		}
	}
}

// checkHeaderLeak warns, in a flow whose headers are open, about each step
// that sends message headers to a wire (Effect.Wire WireOut) and that the
// message of a source that takes its headers from a wire (WireIn) reaches with
// those headers: every step on the way is known to keep the headers, and none
// removes headers (removeheaders). The request's credentials, such as
// Authorization and Cookie, would go on to the other system. A step whose
// effect on the headers is unknown ends the way; error routes are not followed.
func (c *checker) checkHeaderLeak() {
	src := c.effect(c.flow.Source)
	if c.flow.ScopedHeaders || src == nil || src.Wire != stepdef.WireIn {
		return
	}
	seen := map[*flowdef.Node]bool{}
	var walk func(n *flowdef.Node)
	walk = func(n *flowdef.Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		e := c.effect(n)
		if e == nil {
			return
		}
		if n != c.flow.Source && e.Wire == stepdef.WireOut {
			c.diags = append(c.diags, Diagnostic{Flow: c.flow.ID, Step: n.ID, Severity: Warning, Code: CodeHeaderLeak,
				Message: fmt.Sprintf("%s sends on the headers that source %s took in, credentials such as Authorization and Cookie included: the flow's headers are open and no removeheaders step is on the way", stepName(n), c.flow.Source.ID),
				Hint:    `add headers: "scoped" to the flow (and forwardHeaders to this step for what must go on), or a removeheaders step before it`})
		}
		if e.Stops || !keepsHeaders(e.Headers) {
			return
		}
		for _, onErr := range n.OnError {
			walk(onErr)
		}
		for _, after := range n.After {
			walk(after)
		}
		for i, next := range n.Next {
			if i < len(e.Links) && e.Links[i] != nil && !keepsHeaders(e.Links[i].Headers) {
				continue
			}
			walk(next)
		}
	}
	walk(c.flow.Source)
}

// keepsHeaders reports whether a step with header effect h passes the
// headers it gets on: they stay, whatever else it adds.
func keepsHeaders(h string) bool { return h == stepdef.HeadersKeep || h == stepdef.HeadersAdd }

// checkPartition checks header references in flow.options.partitionBy against
// the headers produced by the flow's source (and configured input message).
func (c *checker) checkPartition(out Type) {
	reads := c.flow.PartitionReads
	if len(reads) == 0 && c.flow.PartitionExpr != "" {
		reads = partitionHeaderReads(c.flow.PartitionExpr)
	}
	if len(reads) == 0 || !out.Closed {
		return
	}
	for _, names := range reads {
		if len(names) == 0 {
			continue
		}
		unset := true
		for _, name := range names {
			if p, _ := out.presence(name); p != 0 || provided(name) || name == "" {
				unset = false
			}
		}
		if !unset {
			continue
		}
		name := names[0]
		hint := ""
		if s := suggest(name, out.Headers); s != "" {
			hint = fmt.Sprintf("; did you mean %q?", s)
		}
		c.reportOption("", "partitionBy", Warning, CodeHeaderNotSet, "partitionBy reads header %q, which the source does not set%s", name, hint)
	}
}

var partitionHeaderPattern = regexp.MustCompile(`\$(?:simple)?\{\s*(?:in\.)?headers?(?:\.([A-Za-z0-9_.-]+)|:([A-Za-z0-9_.-]+)|\[['"]?([A-Za-z0-9_.-]+)['"]?\])`)

// partitionHeaderReads extracts static header references from a simple
// partitionBy expression when the caller did not supply PartitionReads.
func partitionHeaderReads(expr string) [][]string {
	matches := partitionHeaderPattern.FindAllStringSubmatch(expr, -1)
	if len(matches) == 0 {
		return nil
	}
	reads := make([][]string, 0, len(matches))
	for _, m := range matches {
		name := m[1]
		if name == "" {
			name = m[2]
		}
		if name == "" {
			name = m[3]
		}
		if name == "" {
			continue
		}
		if i := strings.IndexByte(name, '.'); i > 0 {
			reads = append(reads, []string{name, name[:i]})
		} else {
			reads = append(reads, []string{name})
		}
	}
	return reads
}
