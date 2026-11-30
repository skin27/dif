package history

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestRecordJSONIsWhatEncodingJSONReads: the JSON a record is written as by
// hand is read back by encoding/json as the same meta and the same changes.
func TestRecordJSONIsWhatEncodingJSONReads(t *testing.T) {
	link := 0
	texts := []string{"", "plain", `quote " and \ back`, "tab\tline\nreturn\r", "control \x00\x1f", "<tag> & é ☃ \U0001F600", "bad \xff utf8", "sep    "}
	metas := []meta{
		{Status: statusSegment, Number: 1<<64 - 1, Time: 1764380060123456789, Format: formatVersion},
		{Status: StatusReceived, Message: "m", Corr: "c", Cause: "ca", Trace: "tr", Flow: "f", Version: "7", Step: "s", Kind: "source", Scheme: "queue", Time: 1, Full: true},
		{Status: StatusRouted, Link: &link, Exec: "1.14.0", Parent: "1.80.2", Joins: []string{"1.90.1", "2.14.0"}, Duration: 1500, Depth: 3, Detached: true},
		{Status: StatusFailed, Error: "boom", Class: "*errors.errorString", Handler: "h", Attempts: 3, Duration: -1},
		{Status: StatusReplayed, Link: &link, Parent: "1.80.2", Note: "replay; set approved", Full: true},
	}
	for _, s := range texts {
		metas = append(metas, meta{Status: s, Message: s, Flow: s, Step: s, Error: s, Joins: []string{s, "x"}})
	}
	for _, m := range metas {
		var got, want meta
		if err := json.Unmarshal(m.appendJSON(nil), &got); err != nil {
			t.Errorf("%s is not JSON: %v", m.appendJSON(nil), err)
			continue
		}
		std, _ := json.Marshal(m)
		json.Unmarshal(std, &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("meta %s\n reads as %+v\n want %+v", m.appendJSON(nil), got, want)
		}
	}

	var changes []change
	for _, s := range texts {
		val, _ := json.Marshal(map[string]any{"t": "string", "v": s})
		changes = append(changes,
			encodeChange(s, OpSet, s, 1<<20),
			encodeChange(s, OpAppend, []byte(s), 1<<20),
			change{Key: s, Op: OpDelete},
			change{Key: s, Op: OpSet, Omitted: OmittedSize, Size: 1 << 40},
			encodeChange(s, OpSet, map[string]any{s: []any{s, 1, nil}}, 1<<20),
			change{Key: "body", Op: OpPatch, Format: PatchFormatJSON, Patch: []patchOp{
				{Path: "customer.segment", Op: OpSet, Value: val},
				{Path: "legacy", Op: OpDelete},
			}})
	}
	var got, want []change
	if err := json.Unmarshal(appendChanges(nil, changes), &got); err != nil {
		t.Fatalf("the changes are not JSON: %v", err)
	}
	std, _ := json.Marshal(changes)
	json.Unmarshal(std, &want)
	if !reflect.DeepEqual(got, want) || len(got) != len(changes) {
		t.Errorf("changes read as\n%+v\nwant\n%+v", got, want)
	}
	if string(appendChanges(nil, nil)) != "[]" {
		t.Error("no changes are not an empty list")
	}
	for _, s := range texts {
		var back string
		std, _ := json.Marshal(s)
		var want string
		json.Unmarshal(std, &want)
		if err := json.Unmarshal(appendJSONString(nil, s), &back); err != nil || back != want {
			t.Errorf("appendJSONString(%q) = %s, read as %q (%v), want %q", s, appendJSONString(nil, s), back, err, want)
		}
	}
}
