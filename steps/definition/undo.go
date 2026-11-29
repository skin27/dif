package definition

import "context"

type undoKey struct{}

// WithUndoRecorder returns ctx carrying fn, which receives local undo closures
// registered by steps during execution via RegisterUndo.
func WithUndoRecorder(ctx context.Context, fn func(func(context.Context) error)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, undoKey{}, fn)
}

// RegisterUndo registers fn to reverse a local side effect if the current
// execution rolls back. It reports whether an undo recorder was present on ctx.
func RegisterUndo(ctx context.Context, fn func(context.Context) error) bool {
	if ctx == nil || fn == nil {
		return false
	}
	rec, ok := ctx.Value(undoKey{}).(func(func(context.Context) error))
	if !ok || rec == nil {
		return false
	}
	rec(fn)
	return true
}
