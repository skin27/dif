package engine

import (
	"context"
	"fmt"
	"reflect"

	flowdef "dif/flows/definition"
	"dif/message"
	stepdef "dif/steps/definition"
)

// A flow that says so (flowdef.Flow.Resume) does not start a message again
// at its first step when its source delivers it a second time, as a durable
// queue does after a failure or a crash. It asks a Checkpointer how far the
// delivery before got, and continues after the last step that completed
// then, with the message as that step left it. What the engine knows of that
// is what the Checkpointer says; it does not know where checkpoints are kept.

// Checkpoint is how far an earlier delivery of a message got in a flow.
type Checkpoint struct {
	// Next is the index, in the path the Checkpointer was asked about, of the
	// step to run next: the steps before it completed.
	Next int
	// Message is the message as the last of those steps left it.
	Message message.Message
	// Entry is the message as the flow received it then, and Parent the state
	// it arrived with ("" if it had none). A delivery is only continued when
	// what arrives now is that same message: the same state it comes from,
	// the same body, the same headers.
	Entry  message.Message
	Parent string
	// Finished: that delivery ran to its end and completed. Nothing is left
	// to do but to acknowledge this one.
	Finished bool
}

// Checkpointer knows how far the last execution of a message in a flow got.
// The api package has one that reads the message history.
type Checkpointer interface {
	// Checkpoint returns the checkpoint of message messageID in flow flowID
	// on path, the ids of the steps that can be passed over, in order; false
	// when it has none: the message then runs from the start. It is called on
	// the goroutine of the flow, for redelivered messages only.
	Checkpoint(flowID, messageID string, path []string) (Checkpoint, bool, error)
}

// checkpointerRef lets a Runner hold a Checkpointer in an atomic pointer.
type checkpointerRef struct{ Checkpointer }

// SetCheckpointer makes a flow with Resume continue redelivered messages from
// the checkpoints of c; nil (the default) makes it start them again.
func (r *Runner) SetCheckpointer(c Checkpointer) {
	if c == nil {
		r.checkpointer.Store(nil)
		return
	}
	r.checkpointer.Store(&checkpointerRef{c})
}

// mainPath returns the ids of the steps a redelivered message can be passed
// over: those that follow the source one after the other, each an action or a
// sink. It ends before the first router, looping router or step that
// releases messages by itself: from there a message is not on one path.
func mainPath(f *flowdef.Flow) []string {
	var path []string
	seen := map[*flowdef.Node]bool{}
	for n := f.Source; n != nil && len(n.Next) == 1; {
		n = n.Next[0]
		if seen[n] {
			break
		}
		seen[n] = true
		if _, releases := n.Processor.(stepdef.Releaser); releases {
			break
		}
		switch n.Processor.(type) {
		case stepdef.ActionProcessor, stepdef.SinkProcessor:
			path = append(path, n.ID)
			continue
		}
		break
	}
	return path
}

// sameUserContent reports whether a and b have the same body and headers,
// their metadata aside.
func sameUserContent(a, b message.Message) bool {
	n := 0
	for k, v := range a {
		if message.IsMetadata(k) {
			continue
		}
		n++
		if w, ok := b[k]; !ok || !reflect.DeepEqual(v, w) {
			return false
		}
	}
	for k := range b {
		if !message.IsMetadata(k) {
			n--
		}
	}
	return n == 0
}

// resumeDelivery continues the redelivered message of e where an earlier
// delivery of it got to, if the flow resumes and has a checkpoint of it; ok is
// false when the message is to run from the start, as any other.
func (r *Runner) resumeDelivery(ctx context.Context, e envelope, stepObs *stepObserver, hist *recording, tap *tapRef) (res *Result, err error, ok bool) {
	if !r.flow.Resume || e.msg == nil || e.reply != nil { // a sender that waits gets its reply from the start of the flow
		return nil, nil, false
	}
	delivery, again := e.msg[message.Redelivery]
	if !again {
		return nil, nil, false
	}
	ref := r.checkpointer.Load()
	e.msg.EnsureIdentity() // as the flow does before it records what it received
	id, _ := e.msg[message.MessageID].(string)
	path := mainPath(r.flow)
	if ref == nil || id == "" || len(path) == 0 {
		return nil, nil, false
	}
	cp, found, cerr := ref.Checkpoint(r.flow.ID, id, path)
	if cerr != nil {
		stepdef.Logger(ctx).Warn("checkpoint not read, the delivery starts again", append(stepdef.MessageAttrs(e.msg), "delivery", delivery, stepdef.ErrorAttr(cerr))...)
		return nil, nil, false
	}
	if !found || cp.Message == nil || cp.Next < 0 || cp.Next > len(path) || (cp.Next == 0 && !cp.Finished) {
		return nil, nil, false
	}
	// Another message under the same id is not the one that got that far.
	if cp.Parent != stateOf(e.msg) || !sameUserContent(e.msg, cp.Entry) {
		return nil, nil, false
	}
	cause := fmt.Sprintf("delivery %v", delivery)
	if cp.Finished {
		// It completed before; only the acknowledgement of the delivery was lost.
		at := r.flow.Source
		if cp.Next > 0 {
			if pos, lerr := Locate(r.flow, path[cp.Next-1]); lerr == nil {
				at = pos.Node
			}
		}
		stepdef.Logger(ctx).Info("delivery completed before, it runs no step", append(stepdef.MessageAttrs(e.msg), "delivery", delivery)...)
		msg := cp.Message
		delete(msg, message.Redelivery)
		addTrail(msg, "resume:"+at.ID)
		hist.beginAt(at, StatusResumed, 0, cause+"; completed before", msg)
		res = &Result{Message: msg, Trail: []string{"resume:" + at.ID}}
		hist.settle(res, nil)
		return res, nil, true
	}
	entry, rerr := resolveEntry(r.flow, EntryPoint{Step: path[cp.Next-1], After: true})
	if rerr != nil {
		return nil, nil, false
	}
	entry.opts = ReplayOptions{Original: cp.Entry, Cause: cause, Resumed: true}
	stepdef.Logger(ctx).Info("delivery resumes after a step", append(stepdef.MessageAttrs(e.msg), "delivery", delivery, stepdef.LogStep, path[cp.Next-1])...)
	res, err = runFrom(ctx, r.flow, entry, cp.Message, stepObs, hist, tap)
	return res, err, true
}
