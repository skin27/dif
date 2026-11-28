package suggest

import (
	"slices"
	"testing"
)

func TestClosest(t *testing.T) {
	options := []string{"method", "path", "consumes", "produces", "exchangePattern", "address"}
	for _, tc := range []struct {
		name string
		max  int
		want []string
	}{
		{"methd", 3, []string{"method"}},
		{"METHOD", 3, []string{"method"}}, // case does not count
		{"pth", 3, []string{"path"}},
		{"xyz", 3, nil},
		{"", 3, nil},
		{"exchangepatern", 3, []string{"exchangePattern"}}, // longer names allow more edits
		{"produce", 3, []string{"produces"}},
	} {
		if got := Closest(tc.name, options, tc.max); !slices.Equal(got, tc.want) {
			t.Errorf("Closest(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
	// Ties are alphabetical, duplicates count once, and max limits.
	if got := Closest("ab", []string{"ac", "ab", "aa", "ab", "zz"}, 2); !slices.Equal(got, []string{"ab", "aa"}) {
		t.Errorf("ties: %q", got)
	}
	if got := Closest("ab", []string{"ac", "aa", "ad"}, 0); !slices.Equal(got, []string{"aa", "ac", "ad"}) {
		t.Errorf("max 0: %q", got)
	}
}

func TestMatching(t *testing.T) {
	ids := []string{"flow1", "flow2", "flow3", "flow4", "other"}
	// Prefixes of at least 3 characters match, as the engine's flow ids do.
	if got := Matching("flow", ids, 3); !slices.Equal(got, []string{"flow1", "flow2", "flow3"}) {
		t.Errorf("Matching = %q", got)
	}
	if got := Closest("flow", ids, 3); !slices.Equal(got, []string{"flow1", "flow2", "flow3"}) {
		t.Errorf("Closest = %q", got) // one edit away as well
	}
	if got := Matching("fl", []string{"flowing"}, 3); got != nil {
		t.Errorf("short prefix: %q", got)
	}
}

func TestDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"", "", 0}, {"a", "", 1}, {"kitten", "sitting", 3}, {"htps", "https", 1}, {"same", "same", 0}} {
		if got := Distance(tc.a, tc.b); got != tc.want {
			t.Errorf("Distance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestPhrase(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"a"}, "did you mean a?"},
		{[]string{"a", "b"}, "did you mean a or b?"},
		{[]string{"a", "b", "c"}, "did you mean a, b or c?"},
	} {
		if got := Phrase(tc.in); got != tc.want {
			t.Errorf("Phrase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
