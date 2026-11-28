package definition

import "dif/message"

// Exchanges: how the sender of a message and its receiver communicate. An
// endpoint step declares the ones it supports in Definition.Exchanges.
const (
	OneWay       = "one-way"       // the sender does not wait for a reply (InOnly)
	RequestReply = "request-reply" // the sender waits for the reply (InOut)
)

// ExchangeOption is the option of a step that lets a flow choose its exchange,
// with the value OneWay or RequestReply. A step that also has the older option
// exchangePattern (InOnly or InOut) takes either; the registry fills in the
// other one, so a processor may read exchangePattern as it always did.
const ExchangeOption = "exchange"

// ExchangeOf returns the exchange of exchange pattern p (message.InOnly or
// message.InOut); "" for anything else.
func ExchangeOf(p string) string {
	switch p {
	case message.InOnly:
		return OneWay
	case message.InOut:
		return RequestReply
	}
	return ""
}

// PatternOf returns the exchange pattern of exchange e (OneWay or
// RequestReply); "" for anything else.
func PatternOf(e string) string {
	switch e {
	case OneWay:
		return message.InOnly
	case RequestReply:
		return message.InOut
	}
	return ""
}

// Endpoint is what is known about the exchange of a step, from its definition
// and its validated options, for the static checks of a flow.
type Endpoint struct {
	// Exchanges are those the step supports (Definition.Exchanges), its
	// default first; nil when they are not known.
	Exchanges []string
	// Exchange is the one it has: the one its options choose, else its
	// default.
	Exchange string
	// Choice: the step has the option exchange, so a flow chooses its
	// exchange. A step that supports both exchanges without it leaves the
	// choice to its sender (a queue source).
	Choice bool
	// Chosen: the options set the exchange (exchange or exchangePattern).
	Chosen bool
}

// Only reports whether the step supports exchange e and no other.
func (e *Endpoint) Only(exchange string) bool {
	return e != nil && len(e.Exchanges) == 1 && e.Exchanges[0] == exchange
}
