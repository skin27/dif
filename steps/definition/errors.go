package definition

import "errors"

// A step's error is transient unless the step marks it permanent. The engine
// redelivers a transient failure as often as the flow's error handler allows;
// a permanent one it does not redeliver: the handler's error route takes it at
// once, as it takes a failure whose redeliveries are used up.
//
// A step marks an error permanent with Permanent only when its own code
// guarantees that the same message fails the same way every time:
//
//   - the message breaks the step's contract: a body that is not well-formed
//     JSON or XML for a step that needs it, a document that does not validate
//     against the step's schema;
//   - a policy denies the action (Permit marks its refusals itself).
//
// It leaves transient whatever may pass on another try: I/O errors, timeouts,
// remote failures and answers, a schema or a file it cannot read at run time.
// When in doubt, leave the error transient: a wrongly permanent error
// silently disables a redelivery that a flow relies on.

// permanentError marks the error it wraps as permanent. It adds nothing to
// the text, and unwraps to its cause, so errors.Is and errors.As see through
// it and the class of the error (the type at the bottom of the chain) stays.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks err permanent: trying the same input again cannot cure it,
// so the engine does not redeliver it. It returns nil for nil and err itself
// when err is permanent already.
func Permanent(err error) error {
	if err == nil || IsPermanent(err) {
		return err
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err, or an error it wraps (with %w or inside
// errors.Join), was marked with Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}
