//go:build !windows

package history

// beingDropped reports whether opening a segment failed because the writer
// is deleting it at this moment, which only Windows has an error for.
func beingDropped(error) bool { return false }
