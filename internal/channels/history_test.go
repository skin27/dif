package channels

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"dif/message"
)

func TestHistoryConfigValidation(t *testing.T) {
	tests := []struct {
		name string
		c    Config
		want string // part of the error; "" means valid
	}{
		{"defaults", Config{Directory: "d", History: &HistoryConfig{}}, ""},
		{"no directory", Config{History: &HistoryConfig{}}, "requires a directory"},
		{"marked", Config{Directory: "d", History: &HistoryConfig{Record: "marked", Sync: "exchange"}}, ""},
		{"record", Config{Directory: "d", History: &HistoryConfig{Record: "some"}}, "record must be"},
		{"sync", Config{Directory: "d", History: &HistoryConfig{Sync: "always"}}, "sync must be"},
		{"small", Config{Directory: "d", History: &HistoryConfig{MaxBytes: 1 << 20}}, "maxBytes"},
		{"retention", Config{Directory: "d", History: &HistoryConfig{RetentionMS: -1}}, "retention"},
		{"snapshot low", Config{Directory: "d", History: &HistoryConfig{SnapshotEvery: -1}}, "snapshotEvery"},
		{"snapshot high", Config{Directory: "d", History: &HistoryConfig{SnapshotEvery: 1025}}, "snapshotEvery"},
		{"value", Config{Directory: "d", History: &HistoryConfig{MaxValueBytes: 65 << 20}}, "maxValueBytes"},
		{"indexKeys valid", Config{Directory: "d", History: &HistoryConfig{IndexKeys: []string{"orderId", "customerId"}}}, ""},
		{"indexKeys empty", Config{Directory: "d", History: &HistoryConfig{IndexKeys: []string{""}}}, "indexKeys"},
		{"indexKeys too many", Config{Directory: "d", History: &HistoryConfig{IndexKeys: make([]string, 65)}}, "indexKeys"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.c) // never touches the disk
			if tt.want == "" && err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("Validate = %v, want an error with %q", err, tt.want)
			}
		})
	}
}

func TestHistoryConfigDefaults(t *testing.T) {
	in := &HistoryConfig{}
	r := openTest(t, Config{Directory: t.TempDir(), History: in})
	c, dir, ok := r.History()
	if !ok || !strings.HasSuffix(dir, HistoryDirectory) {
		t.Fatalf("History() = %v, %q, %v", c, dir, ok)
	}
	want := HistoryConfig{Record: "all", MaxBytes: 1 << 30, SnapshotEvery: 32, MaxValueBytes: 1 << 20, Sync: "interval"}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("defaults = %+v, want %+v", c, want)
	}
	if !reflect.DeepEqual(*in, HistoryConfig{}) {
		t.Errorf("the caller's configuration was changed: %+v", *in)
	}
	if _, _, ok := openTest(t, Config{}).History(); ok {
		t.Error("history is on without a history block")
	}
}

func TestEncodeValueRoundTrip(t *testing.T) {
	values := []any{
		nil, "text", true, 42, int64(-7), uint8(3), 1.5, float32(2.5), []byte("bytes"), []byte(nil),
		json.Number("12.50"), []string{"a", "b"}, []any{"a", 1, nil},
		map[string]any{"n": 1, "nested": map[string]any{"b": []byte{1, 2}}},
		message.Message{message.Body: "inner", "h": 1},
	}
	for _, v := range values {
		data, err := EncodeValue(v)
		if err != nil {
			t.Fatalf("EncodeValue(%#v): %v", v, err)
		}
		got, err := DecodeValue(data)
		if err != nil {
			t.Fatalf("DecodeValue(%s): %v", data, err)
		}
		if !reflect.DeepEqual(got, v) {
			t.Errorf("round trip of %#v (%T) = %#v (%T)", v, v, got, got)
		}
	}
	// The short way for texts and bytes writes what the long way does.
	for _, v := range []any{"", "plain", "quote \" and <tag> & \u00e9 \x00\n", "\xff bad utf8", []byte("bytes"), []byte{0, 255}} {
		w, _ := encodeValue(v, 0)
		want, _ := json.Marshal(w)
		if got, err := EncodeValue(v); err != nil || string(got) != string(want) {
			t.Errorf("EncodeValue(%q) = %s, %v; want %s", v, got, err, want)
		}
	}
	if _, err := EncodeValue(nonDurableType{}); err == nil {
		t.Error("EncodeValue accepted a type the codec does not carry")
	}
	if _, err := DecodeValue([]byte("{")); err == nil {
		t.Error("DecodeValue accepted invalid JSON")
	}
}

// TestStateTravelsWithTheMessage: the state of a message in the history
// survives a copy, a child and a durable channel, where the flow variables
// do not.
func TestStateTravelsWithTheMessage(t *testing.T) {
	m := message.New("payload")
	m[message.State] = "1.3f20.2"
	m.SetVar("local", 1)
	if got := m.Copy()[message.State]; got != "1.3f20.2" {
		t.Errorf("Copy has state %v", got)
	}
	if got := m.Child("part")[message.State]; got != "1.3f20.2" {
		t.Errorf("Child has state %v", got)
	}
	data, err := encodeMessage(m)
	if err != nil {
		t.Fatal(err)
	}
	back, err := decodeMessage(data)
	if err != nil || back[message.State] != "1.3f20.2" || back[message.Vars] != nil {
		t.Errorf("through the durable codec: %v, %v", back, err)
	}
}
