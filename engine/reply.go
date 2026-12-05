// Replying to the sender of a message, once, and holding the reply to the flow's contract.

package engine

import (
	"context"
	"sync"

	flowdef "dif/flows/definition"
	"dif/message"
)

// returned is the reply a return step fixed.
type returned struct {
	msg message.Message
	err error
}

// replyState guards the sender's reply callback, fixed return reply, and
// output/error contract errors across concurrent router branches.
type replyState struct {
	mu          sync.Mutex
	ctx         context.Context
	contract    *flowdef.Contract
	contractErr error
	reply       func(message.Message, error)
	returned    *returned
}

// sendReply validates an InOut reply or explicit fault against the flow contract
// before handing it to the sender.
func (rs *replyState) sendReply(ctx context.Context, c *flowdef.Contract, send func(message.Message, error), out message.Message, replyErr error, explicitFault bool) {
	if c != nil && c.ExchangePattern == message.InOut {
		switch {
		case replyErr == nil:
			if c.ValidateOutput != nil {
				if out == nil {
					out = message.Message{}
				}
				if err := c.ValidateOutput(ctx, out); err != nil {
					cerr := &flowdef.ContractError{Service: c.Name, Kind: "output", Reason: err.Error()}
					rs.mu.Lock()
					rs.contractErr = cerr
					rs.mu.Unlock()
					send(nil, cerr)
					return
				}
			}
		case explicitFault:
			if c.ValidateError != nil {
				if out == nil {
					out = message.Message{}
				}
				if err := c.ValidateError(ctx, out); err != nil {
					cerr := &flowdef.ContractError{Service: c.Name, Kind: "error", Reason: err.Error()}
					rs.mu.Lock()
					rs.contractErr = cerr
					rs.mu.Unlock()
					send(nil, cerr)
					return
				}
			}
			replyErr = &flowdef.FaultError{
				Service:    c.Name,
				Reason:     replyErr.Error(),
				Message:    out.Copy(),
				Contracted: true,
			}
		}
	}
	send(out, replyErr)
}

// replyIfOneWay replies to the sender once the exchange of m is one-way: with
// the reply a return step fixed, else with m.
func (r *run) replyIfOneWay(m message.Message) {
	rs := r.replies
	if rs == nil || m[message.ExchangePattern] != message.InOnly {
		return
	}
	rs.mu.Lock()
	if rs.reply == nil {
		rs.mu.Unlock()
		return
	}
	send := rs.reply
	rs.reply = nil
	ret := rs.returned
	ctx := rs.ctx
	c := rs.contract
	rs.mu.Unlock()
	if ret != nil {
		rs.sendReply(ctx, c, send, ret.msg, ret.err, ret.err != nil)
	} else {
		rs.sendReply(ctx, c, send, m.Copy(), nil, false)
	}
}

// returnReply takes the reply of a return step (see stepdef.Return). The first
// one wins: it reports false when the sender has a reply, or will have one.
func (rs *replyState) returnReply(m message.Message, err error, detach bool) bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	if rs.reply == nil || rs.returned != nil {
		rs.mu.Unlock()
		return false
	}
	if !detach {
		rs.returned = &returned{m, err}
		rs.mu.Unlock()
		return true
	}
	send := rs.reply
	rs.reply = nil
	ctx := rs.ctx
	c := rs.contract
	rs.mu.Unlock()
	rs.sendReply(ctx, c, send, m, err, err != nil)
	return true
}

func (rs *replyState) clearReturned() {
	if rs == nil {
		return
	}
	rs.mu.Lock()
	rs.returned = nil
	rs.mu.Unlock()
}

func (rs *replyState) deliverFinal(res *Result, err error) error {
	rs.mu.Lock()
	if rs.reply != nil {
		var out message.Message
		if res != nil {
			out = res.Message
		}
		replyErr := err
		explicitFault := false
		if rs.returned != nil && err == nil && res != nil {
			out, replyErr, explicitFault = rs.returned.msg, rs.returned.err, rs.returned.err != nil
		}
		send := rs.reply
		rs.reply = nil
		ctx := rs.ctx
		c := rs.contract
		rs.mu.Unlock()
		rs.sendReply(ctx, c, send, out, replyErr, explicitFault)
		rs.mu.Lock()
	}
	cerr := rs.contractErr
	rs.mu.Unlock()
	if err == nil && cerr != nil {
		return cerr
	}
	return err
}
