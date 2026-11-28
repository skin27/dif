package impl

import (
	"testing"

	flowdef "dif/flows/definition"
	"dif/message"
)

// TestSourceServiceExchange checks that a rest or https source bound to a
// service contract is one-way with exchange one-way as with exchangePattern
// InOnly, and must agree with the contract either way.
func TestSourceServiceExchange(t *testing.T) {
	for _, tc := range []struct {
		opts map[string]any
		mep  string
		ok   bool
	}{
		{map[string]any{"exchange": "one-way"}, message.InOnly, true},
		{map[string]any{"exchangePattern": "InOnly"}, message.InOnly, true},
		{map[string]any{"exchange": "one-way"}, message.InOut, false},
		{map[string]any{"exchange": "request-reply"}, message.InOut, true},
		{map[string]any{"exchange": "request-reply"}, message.InOnly, false},
		{nil, message.InOut, true},
		{nil, message.InOnly, false},
	} {
		err := checkSourceServiceMEP(&flowdef.Node{ID: "in", URI: "rest", Options: tc.opts}, tc.mep)
		if (err == nil) != tc.ok {
			t.Errorf("%v with %s: %v", tc.opts, tc.mep, err)
		}
	}
}
