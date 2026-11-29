package history

import (
	"errors"
	"syscall"
)

// beingDropped reports whether opening a segment failed because the writer
// is deleting it at this moment. On Windows that shows in two ways: while the
// writer has the file open for deletion, a reader that does not share
// deletion, as Go's do not, gets a sharing violation; once the deletion is
// pending, until the last handle is closed, it gets access denied.
func beingDropped(err error) bool {
	const (
		accessDenied     = syscall.Errno(5)  // ERROR_ACCESS_DENIED
		sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
	)
	return errors.Is(err, sharingViolation) || errors.Is(err, accessDenied)
}
