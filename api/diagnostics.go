package api

import (
	"errors"
	"slices"
	"strings"

	flowdef "dif/flows/definition"
	flowimpl "dif/flows/impl"
	"dif/internal/dilsyntax"
	"dif/internal/flowcheck"
	names "dif/internal/suggest"
	"dif/steps/registry"
)

// Codes of the diagnostics of the validation of a program, besides those of
// the static checks (flowcheck) and CodeNotPermitted.
const (
	CodeSyntaxError   = "syntax-error"   // DIL text that cannot be parsed
	CodeUnknownStep   = "unknown-step"   // no step is registered under the name for the step's type
	CodeUnknownOption = "unknown-option" // an option the step's schema does not have
	CodeOptionType    = "option-type"    // an option value of the wrong type
	CodeOptionEnum    = "option-enum"    // an option value that is not one of the allowed values
	CodeOptionRange   = "option-range"   // an option value below the option's minimum
	CodeMissingOption = "missing-option" // a required option that is not set
)

// optionCodes are the codes of the kinds of registry.OptionProblem.
var optionCodes = map[string]string{
	registry.OptionUnknown: CodeUnknownOption,
	registry.OptionType:    CodeOptionType,
	registry.OptionEnum:    CodeOptionEnum,
	registry.OptionRange:   CodeOptionRange,
	registry.OptionMissing: CodeMissingOption,
}

// DiagnosticsError is the error of a program whose steps have problems that
// validation can report all at once: unknown steps and options that do not
// match their schemas. Diagnostics are all of them, in the order of the flows
// and their steps, each with the document it is in and, for DIL text, where.
// The error itself is that of the first problem, as when validation stops at
// it, so it reads as it always did.
type DiagnosticsError struct {
	Diagnostics []Diagnostic
	err         error
}

func (e *DiagnosticsError) Error() string { return e.err.Error() }
func (e *DiagnosticsError) Unwrap() error { return e.err }

// ErrorDiagnostics returns the diagnostics an error of PrepareProgram (and of
// what uses it) carries: those of a *DiagnosticsError, or a syntax-error
// diagnostic for an error in DIL text. It returns nil for any other error.
func ErrorDiagnostics(err error) []Diagnostic {
	var de *DiagnosticsError
	if errors.As(err, &de) {
		return append([]Diagnostic(nil), de.Diagnostics...)
	}
	var se *dilsyntax.Error
	if errors.As(err, &se) {
		return []Diagnostic{{Severity: SeverityError, Code: CodeSyntaxError, Message: se.Msg,
			File: se.Name, Line: se.Pos.Line, Col: se.Pos.Col, Length: 1}}
	}
	return nil
}

// stepDiagnostics turns the error the registry gives for the step of node n of
// flow into diagnostics: one for an unknown step, one per problem of its
// options. It returns nil for any other error. Messages name steps and
// options, never values.
func stepDiagnostics(flow string, n *flowdef.Node, err error) []Diagnostic {
	if err == nil {
		return nil
	}
	var unknown *registry.UnknownStepError
	if errors.As(err, &unknown) {
		return []Diagnostic{{Flow: flow, Step: n.ID, Severity: SeverityError, Code: CodeUnknownStep,
			Message: unknown.Problem(), Hint: names.Phrase(unknown.Suggestions)}}
	}
	var options *registry.OptionErrors
	if !errors.As(err, &options) {
		return nil
	}
	name, _, _ := strings.Cut(n.URI, ":")
	ds := make([]Diagnostic, 0, len(options.Problems))
	for _, p := range options.Problems {
		ds = append(ds, Diagnostic{Flow: flow, Step: n.ID, Severity: SeverityError, Code: optionCodes[p.Kind],
			Message: name + ": " + p.Message, Option: p.Option, Hint: names.Phrase(p.Suggestions)})
	}
	return ds
}

// flowOptionDiagnostic turns the error of a flow option with a value it does
// not allow, such as headers, into a diagnostic about that option of flow;
// false for any other error. The message names the option, never its value.
func flowOptionDiagnostic(flow string, err error) (Diagnostic, bool) {
	var oe *flowimpl.OptionError
	if !errors.As(err, &oe) {
		return Diagnostic{}, false
	}
	return Diagnostic{Flow: flow, Severity: SeverityError, Code: CodeOptionEnum, Option: oe.Option,
		Message: "flow option " + strings.TrimPrefix(oe.Error(), "options.")}, true
}

// locate gives the diagnostics of the flows of the document origin their file
// and, with the document's source map (DIL text), their position: that of the
// option they are about, else of their step (for a step of a block, its call),
// else of their flow.
func locate(ds []Diagnostic, origin string, sm *dilsyntax.SourceMap) {
	for i := range ds {
		d := &ds[i]
		if d.File == "" {
			d.File = origin
		}
		if sm == nil || d.Line > 0 {
			continue
		}
		var at dilsyntax.Span
		ok := false
		if d.Code == flowcheck.CodeLinkFormatMismatch && d.Step != "" {
			at, ok = linkFormatSpan(sm, d.Flow, d.Step, d.LinkIndex)
		}
		if !ok && d.Option != "" {
			at, ok = sm.Option(d.Flow, d.Step, d.Option)
		}
		if !ok && d.Step != "" {
			at, ok = stepSpan(sm, d.Flow, d.Step)
		}
		if !ok {
			at, ok = sm.Flow(d.Flow)
		}
		if ok {
			d.Line, d.Col, d.Length = at.Line, at.Col, at.Len
		}
	}
}

// linkFormatSpan returns where the format on outbound link index of step is
// written in the DIL text of sm, falling back to a block call's outbound link.
func linkFormatSpan(sm *dilsyntax.SourceMap, flow, step string, index int) (dilsyntax.Span, bool) {
	if at, ok := sm.LinkFormat(flow, step, index); ok {
		return at, true
	}
	if i := strings.LastIndex(step, "/"); i > 0 {
		return sm.LinkFormat(flow, step[:i], index)
	}
	return dilsyntax.Span{}, false
}

// stepSpan returns where step of flow is written in the DIL text of sm. A step
// that is not written itself is a step of a block (<call>/<inner id>): it is
// located at its call, the part of its id before the last slash.
func stepSpan(sm *dilsyntax.SourceMap, flow, step string) (dilsyntax.Span, bool) {
	if at, ok := sm.Step(flow, step); ok {
		return at, true
	}
	if i := strings.LastIndex(step, "/"); i > 0 {
		return sm.Step(flow, step[:i])
	}
	return dilsyntax.Span{}, false
}

// explanations explain the diagnostic codes, for dif explain.
var explanations = map[string]string{
	CodeSyntaxError: "the DIL text cannot be parsed: a token is missing or out of place where the position points.\n" +
		"Compare the line with the grammar in docs/dil-language.md; a string must close on its line (use `...` for several lines).",
	CodeUnknownStep: "no step is registered under this name for the step's type (source, action, router or sink).\n" +
		"Check the spelling of the URI's scheme; run `dif catalog` to list the steps and their types.",
	CodeUnknownOption: "a step was given a parameter its schema does not have.\n" +
		"Run `dif catalog <step>` to list the parameters the step accepts.",
	CodeOptionType: "an option has a value of the wrong type, such as text where the schema wants an integer.\n" +
		"Run `dif catalog <step>` to see the type of each option; write numbers and booleans without quotes.",
	CodeOptionEnum: "an option has a value that is not one of the values its schema allows.\n" +
		"The message lists the allowed values (case does not matter); `dif catalog <step>` describes them.",
	CodeOptionRange: "an option has a number below the minimum its schema allows.\n" +
		"Run `dif catalog <step>` to see the option; use a larger value.",
	CodeMissingOption: "a step lacks an option its schema requires.\n" +
		"Add the option to the step (for a URI step, the part after the scheme can be its path); `dif catalog <step>` lists the required ones.",
	flowcheck.CodeBodyMismatch: "the step needs a body of another kind (JSON, XML, CSV, text or binary) than the steps before it make.\n" +
		"Convert the body before the step (such as xmltojson or jsontoxml), or move the step to where the body fits.",
	flowcheck.CodeContentTypeMismatch: "the step checks Content-Type, which a step before it set to another media type.\n" +
		"Set the Content-Type the step expects, or convert the body first.",
	flowcheck.CodeFormatMismatch: "the step expects a named format (of a map or service) that differs from the format of the body here.\n" +
		"Map the body to the format the step expects, or check that both formats describe the same data.",
	flowcheck.CodeLinkFormatMismatch: "the body leaving a step contradicts the format declared on its outbound link (a different body family or a different named format).\n" +
		"Convert or map the body before the link, or update the link's format annotation to match.",
	flowcheck.CodeHeaderNotSet: "an expression reads a header that no step before it sets, so it is empty when the step runs.\n" +
		"Set the header before the step (setheader), check its spelling, or send it with the message.",
	flowcheck.CodeVarNotSet: "an expression reads a flow variable that no step before it sets, so it is empty when the step runs.\n" +
		"Set the variable before the step (setvar), or check its spelling; flow variables are cleared when a message enters a flow.",
	flowcheck.CodeNoOtherwise: "every outbound link of a content router has a condition, so a message that matches none stops there.\n" +
		"Add a link without a condition (otherwise) to take the other messages.",
	flowcheck.CodeUnreachable: "a step stops every message, so the steps after it never run.\n" +
		"Remove the steps after it, or move them to a branch the message takes.",
	flowcheck.CodeHandlerMatchesNone: "an error handler's errorStep or errorUri matches no step of the flow, so it never takes a failure.\n" +
		"Fix the pattern to match a step id (errorStep) or a step's URI scheme (errorUri).",
	flowcheck.CodeHandlerShadowed: "an error handler has the same match options as one before it, which is tried first, so it is never chosen.\n" +
		"Give it other match options, or remove it.",
	flowcheck.CodeReplyMismatch: "the reply a flow ends with cannot have the output format of its service contract.\n" +
		"Map or convert the body before the end of the flow to the contract's output format.",
	flowcheck.CodeConcurrencyHazard: "a stateful step without a key (such as aggregate) in a concurrent flow without partitionBy races messages into one group.\n" +
		"Set the step's correlationKey, or partition the flow with partitionBy.",
	flowcheck.CodeHeaderLeak: "a flow whose headers are open (the default) sends the headers a source took from the wire, such as an HTTPS request's, on to another system: the caller's Authorization, Cookie and every other header go along.\n" +
		"Add headers: \"scoped\" to the flow (or its integration), so that only what the flow sets or changes, what forwardHeaders names and Content-Type go on; or put a removeheaders step before the call.",
	flowcheck.CodeExchangeStep: "setoneway or setrequestreply (or an alias) sets the exchange in the middle of the flow; the exchange belongs to the endpoint.\n" +
		"Set exchange: \"one-way\" on a source that has the choice (https, rest, flowlink), or reply early with return(detach: true); remove the step where the source decides it anyway. `dif catalog <step>` shows the exchanges of a step.",
	flowcheck.CodeReplyUnused: "a return step fixes a reply in a flow whose source is one-way (a timer, file or mailbox, or a source set to exchange: \"one-way\"), so nobody receives it.\n" +
		"Remove the step, or make the source request-reply where it has the choice. A `request` by hand from the shell still gets it.",
	flowcheck.CodeExchangeMismatch: "a flowlink step waits for the reply (exchange request-reply, the default) of a flow whose source is one-way, so it gets its own message back at once instead of that flow's outcome.\n" +
		"Set exchange: \"one-way\" on the flowlink step, or set the target flow's flowlink source to request-reply.",
	CodeSubscribeInvalid: "a subscribe source does not name a step of another flow: write subscribe:<flow>/<step> (or the options flow and step, not both forms), a name of letters, digits, _, . and -, and never a step of the flow itself.\n" +
		"Name the flow and the step to subscribe to; a flow cannot subscribe to its own steps, as every message it took would give it another.",
	CodeSubscribeUnknownStep: "a subscribe source names a step that the flow it subscribes to does not have, so it would never get a message.\n" +
		"Check the spelling of the step id (the hint has the closest ones); `dif describe` lists the steps of a flow. The id of the flow's source gives every message the flow receives.",
	CodeSubscribeUnknownFlow: "a subscribe source names a flow that is not in this program. That is fine when the flow is loaded beside it, and a mistake otherwise: the subscription then gets nothing.\n" +
		"Check the spelling of the flow id, or validate the flow that is subscribed to together with this one.",
	CodeSubscribeNoHistory: "a subscribe source with a name or from: \"beginning\" reads the message history, and the service configuration keeps none for the flow it subscribes to: there is no channels.history, the flow says history: false, or the history records only marked flows and the flow is not marked.\n" +
		"Add channels.history to the service configuration and record the flow, or leave out name and from for a live subscription, which needs no history.",
	CodeViewInvalid: "a materialized view declaration is invalid: check its name (letters, digits, _, . and -), target (from: \"<flow>/<step>\" or flow and step), status (completed, failed, any), start (beginning, latest), key expression, where predicate, and field reducers (count, sum, avg, min, max, first, last, set, latest).\n" +
		"Fix the invalid field or Simple expression in the view declaration.",
	CodeViewUnknownStep: "a materialized view names a step that its target flow does not have, so it would never project an event.\n" +
		"Check the spelling of the step id (the hint has the closest ones); `dif describe` lists the steps of a flow.",
	CodeViewUnknownFlow: "a materialized view names a flow that is not in this program. That is fine when the flow is loaded beside it, and a mistake otherwise: the view then stays empty.\n" +
		"Check the spelling of the flow id, or validate the source flow together with this file.",
	CodeViewNoHistory: "a durable view or a view with start: \"beginning\" reads the message history, and the service configuration keeps none for its target flow.\n" +
		"Add channels.history to the service configuration and record the target flow, or set durable: false and start: \"latest\" for a live in-memory view.",
	CodeNotPermitted: "a step can touch something outside the process (an address, file or variable) that the policy does not grant.\n" +
		"Grant it with an --allow-... option or in the policy file, or remove the step; `dif describe` lists each step's capabilities.",
}

// ExplainDiagnostic returns what a diagnostic code means and what to do about
// it, in one or two lines; false for an unknown code.
func ExplainDiagnostic(code string) (string, bool) {
	e, ok := explanations[code]
	return e, ok
}

// DiagnosticCodes returns the codes ExplainDiagnostic explains, sorted.
func DiagnosticCodes() []string {
	codes := make([]string, 0, len(explanations))
	for c := range explanations {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	return codes
}

// SuggestDiagnosticCodes returns the codes that code probably meant.
func SuggestDiagnosticCodes(code string) []string {
	return names.Matching(code, DiagnosticCodes(), 3)
}
