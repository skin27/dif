// Package suggest finds the names that a mistyped name probably meant: flow
// ids, header names, step names and option names. It compares names, never
// values, so what it returns is safe to print.
package suggest

import (
	"slices"
	"strings"
)

// Closest returns the candidates within a few edits of name, ignoring case:
// 1 edit for a short name, one more for every 5 characters. They come best
// first, ties in alphabetical order, at most max of them (max <= 0: all).
// Duplicates count once.
func Closest(name string, candidates []string, max int) []string {
	return match(name, candidates, max, false)
}

// Matching returns what Closest returns, and also the candidates that start
// with name when name has at least 3 characters.
func Matching(name string, candidates []string, max int) []string {
	return match(name, candidates, max, true)
}

func match(name string, candidates []string, max int, prefixes bool) []string {
	if name == "" {
		return nil
	}
	type candidate struct {
		name string
		dist int
	}
	lower := strings.ToLower(name)
	limit := 1 + len(name)/5
	var found []candidate
	for _, c := range candidates {
		l := strings.ToLower(c)
		d := Distance(lower, l)
		if d <= limit || prefixes && len(name) >= 3 && strings.HasPrefix(l, lower) {
			found = append(found, candidate{c, d})
		}
	}
	slices.SortFunc(found, func(a, b candidate) int {
		if a.dist != b.dist {
			return a.dist - b.dist
		}
		return strings.Compare(a.name, b.name)
	})
	var out []string
	for _, c := range found {
		if slices.Contains(out, c.name) {
			continue
		}
		if max > 0 && len(out) == max {
			break
		}
		out = append(out, c.name)
	}
	return out
}

// Distance is the Levenshtein edit distance between a and b, in bytes.
func Distance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// Phrase writes suggestions as a hint: "did you mean a?", "did you mean a or
// b?", "did you mean a, b or c?"; "" for none.
func Phrase(suggestions []string) string {
	switch n := len(suggestions); n {
	case 0:
		return ""
	case 1:
		return "did you mean " + suggestions[0] + "?"
	default:
		return "did you mean " + strings.Join(suggestions[:n-1], ", ") + " or " + suggestions[n-1] + "?"
	}
}
