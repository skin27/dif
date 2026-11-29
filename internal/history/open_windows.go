package history

import (
	"errors"
	"syscall"
)

// beingDropped reports whether opening a segment failed because the writer
// is deleting it at this moment: on Windows a file that is open for deletion
// cannot be opened by a reader that does not share deletion, as Go's do not.
func beingDropped(err error) bool {
	const sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
	return errors.Is(err, sharingViolation)
}
