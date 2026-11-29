package impl

import stepdef "dif/steps/definition"

// stepChannels says which channels of the process the built-in channel steps
// read from and write to, by name/kind as they are registered (see
// stepdef.Definition.Channels). Each entry says, from the options alone, what
// the constructed processor reports through LocalChannel and LocalTargets: a
// test holds the two together. A name that the constructor refuses is no
// channel. The flowlink, service, event and subscribe steps are not here:
// their flows are linked by flow id, service, event type and step.
var stepChannels = map[string]func(stepdef.Params) (string, []string){
	"queue/source": func(p stepdef.Params) (string, []string) {
		return channelKey("queue:", p["path"]), nil
	},
	// As newQueueAction: the queue of the URI, else targetQueueId.
	"queue/action": func(p stepdef.Params) (string, []string) {
		id := p["targetQueueId"]
		if path, named := p["path"].(string); named {
			id = path
		}
		return "", channelKeys(channelKey("queue:", id))
	},
	"topic/source": func(p stepdef.Params) (string, []string) {
		return channelKey("topic:", p["path"]), nil
	},
	"topic/action": func(p stepdef.Params) (string, []string) {
		return "", channelKeys(channelKey("topic:", p["path"]))
	},
	// The queue of the requests and the queue their replies come back on.
	"request/action": func(p stepdef.Params) (string, []string) {
		request, reply := channelKey("queue:", p["path"]), channelKey("queue:", p["replyTo"])
		if request == "" || reply == "" || request == reply {
			return "", nil
		}
		return "", []string{request, reply}
	},
	// The queue of the replies, and that of the replies no request waits for.
	"reply/source": func(p stepdef.Params) (string, []string) {
		name, _ := p["path"].(string)
		unmatched, _ := p["unmatchedQueue"].(string)
		if unmatched == "" {
			unmatched = name + ".unmatched"
		}
		if name == "" || unmatched == name {
			return "", nil
		}
		return "queue:" + name, []string{"queue:" + unmatched}
	},
	"deadletter/sink": func(p stepdef.Params) (string, []string) {
		return "", channelKeys(channelKey("queue:", p["deadLetterQueue"]))
	},
}

// channelKey returns the key of the channel named by an option; "" if the
// option names none.
func channelKey(prefix string, name any) string {
	if s, _ := name.(string); s != "" {
		return prefix + s
	}
	return ""
}

func channelKeys(key string) []string {
	if key == "" {
		return nil
	}
	return []string{key}
}
