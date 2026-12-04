package impl

import stepdef "dif/steps/definition"

var (
	oneWayOnly        = []string{stepdef.OneWay}
	requestReplyOnly  = []string{stepdef.RequestReply}
	requestReplyFirst = []string{stepdef.RequestReply, stepdef.OneWay}
	oneWayFirst       = []string{stepdef.OneWay, stepdef.RequestReply}
)

// stepExchanges are the exchanges the built-in endpoints support, by
// name/kind as they are registered, the default first (see
// stepdef.Definition.Exchanges). Each entry says what the step's code does: a
// source that emits its messages without a reply function is one-way, as
// nobody can wait for their reply. A step with a choice has the option
// exchange (and, from the designer, exchangePattern). A step that is not here
// is unknown to the checks of the exchange; the service steps take theirs from
// the contract they are bound to.
var stepExchanges = map[string][]string{
	// Sources that make their messages themselves: nobody waits for a reply.
	"timer/source":       oneWayOnly,
	"repeater/source":    oneWayOnly,
	"quartz/source":      oneWayOnly,
	"counter/source":     oneWayOnly,
	"file/source":        oneWayOnly,
	"ftp/source":         oneWayOnly,
	"ftps/source":        oneWayOnly,
	"sftp/source":        oneWayOnly,
	"smb/source":         oneWayOnly,
	"googledrive/source": oneWayOnly,
	"imaps/source":       oneWayOnly,
	// Channels whose publisher never waits.
	"topic/source": oneWayOnly,
	"event/source": oneWayOnly,
	// A subscriber is not who the flow it listens to answers.
	"subscribe/source": oneWayOnly,
	"reply/source":     oneWayOnly, // the outcome of an asynchronous request; its requester has gone on
	// AS2 always answers with an MDN, after the flow.
	"as2/source": requestReplyOnly,
	// A choice of the flow (option exchange): request-reply by default.
	"https/source":       requestReplyFirst,
	"rest/source":        requestReplyFirst,
	"restopenapi/source": requestReplyFirst,
	"flowlink/source":    requestReplyFirst,
	// The sender's choice: a sender that waits gets the reply.
	"queue/source":   requestReplyFirst,
	"message/source": requestReplyFirst, // send or request, by hand
	// Outbound steps with a choice.
	"flowlink/action": requestReplyFirst,
	"queue/action":    oneWayFirst,
}
