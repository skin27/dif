package impl

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// headerScope decides, for a step that sends message headers to a wire, which
// headers that came in over a wire (message.Inbound) it sends on. In a flow
// whose headers are open (the default) it sends all of them. In a flow with
// scoped headers it withholds a header whose value still equals the value it
// came in with, unless forwardHeaders names it: what the flow set or changed
// goes out, what it only passed along does not. The headers that describe the
// body always travel with it.
type headerScope struct {
	scoped  bool
	forward *regexp.Regexp // the names forwardHeaders matches; nil for none
}

// bodyHeaders describe the body: they go wherever the body goes.
var bodyHeaders = map[string]bool{"Content-Type": true, "Content-Encoding": true, "Content-Language": true}

// newHeaderScope returns the scope of a step: scoped when the flow it is in
// (bound by the loader) has scoped headers, with the glob patterns of the
// option forwardHeaders.
func newHeaderScope(p stepdef.Params) (headerScope, error) {
	f, _ := p[FlowRuntimeKey].(*flowdef.Flow)
	s := headerScope{scoped: f != nil && f.ScopedHeaders}
	re, err := compileHeaderGlobs(optString(p, "forwardHeaders"))
	if err != nil {
		return s, fmt.Errorf("option forwardHeaders: %w", err)
	}
	s.forward = re
	return s, nil
}

// compileHeaderGlobs compiles comma-separated header name patterns, in which
// * stands for any text and ? for one character, not case sensitive; nil for
// none.
func compileHeaderGlobs(list string) (*regexp.Regexp, error) {
	var alts []string
	for _, g := range strings.Split(list, ",") {
		if g = strings.TrimSpace(g); g == "" {
			continue
		}
		if strings.ContainsAny(g, " \t\r\n:") {
			return nil, fmt.Errorf("a pattern is no header name")
		}
		q := regexp.QuoteMeta(g)
		q = strings.ReplaceAll(q, `\*`, `.*`)
		q = strings.ReplaceAll(q, `\?`, `.`)
		alts = append(alts, q)
	}
	if len(alts) == 0 {
		return nil, nil
	}
	return regexp.Compile("(?i)^(?:" + strings.Join(alts, "|") + ")$")
}

// withholds reports whether the step does not send header name, whose value
// in m is value.
func (s headerScope) withholds(m message.Message, name, value string) bool {
	if !s.scoped || bodyHeaders[http.CanonicalHeaderKey(name)] {
		return false
	}
	in, ok := m.InboundValue(name)
	if !ok {
		return false // the flow set it
	}
	if v, _ := in.(string); v != value {
		return false // the flow changed it
	}
	return s.forward == nil || !s.forward.MatchString(name)
}
