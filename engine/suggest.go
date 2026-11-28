package engine

import names "dif/internal/suggest"

// maxSuggestions is the number of flow ids a "not found" error suggests at most.
const maxSuggestions = 3

// suggest returns the ids that closely match id, best first: ids that differ
// only in case, start with id (at least 3 characters), or are a few edits
// away (1 for short ids, more for longer ones).
func suggest(id string, ids []string) []string {
	return names.Matching(id, ids, maxSuggestions)
}

// distance is the Levenshtein edit distance between a and b, in bytes.
func distance(a, b string) int { return names.Distance(a, b) }
