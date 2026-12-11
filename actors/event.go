package actors

type event struct {
	actorIdentifier string
	name            string
	params          map[string]interface{}
	resCh           chan Response
	cascade         bool
}

func makeEvent(actorIdentifier string, eventName string, params map[string]interface{}, resCh chan Response, cascade bool) *event {
	event := &event{
		actorIdentifier: actorIdentifier,
		name:            eventName,
		params:          params,
		resCh:           resCh,
		cascade:         cascade,
	}

	return event
}

// dispatch used to send event to channel without blocking. if channel's
// buffer is full, error response will be returned.
//
// Deprecated: prefer Actor.sendEvent which is lifecycle aware and rejects
// events after the actor has started shutting down.
func (event *event) dispatch(ch chan event) {
	select {
	case ch <- *event:
	default:
		event.nak("server is busy")
	}
}

func (event *event) ack(result interface{}) {
	event.reply(makeResponse(0, "success", result))
}

func (event *event) nak(message string) {
	event.reply(makeResponse(1, message, nil))
}

// reply delivers exactly one response. Request channels are created with a
// buffer of one, so the send never blocks the serial actor loop; the select
// fallback additionally guarantees a misconfigured/uncollected reply can
// never stall event processing.
func (event *event) reply(response *Response) {
	if event.resCh == nil {
		return
	}

	select {
	case event.resCh <- *response:
	default:
	}
}
