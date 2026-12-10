package pubsub

import (
	"encoding/json"
	"fmt"
	"github.com/lib/pq"
	"github.com/olebedev/emitter"
	"log"
	"time"
)

type TopicCategory string
type Topic string

const (
	TopicCategoryMatchmakeRequests TopicCategory = "matchmake_requests"
)

type PubSub interface {
	Publish(topic TopicCategory, payload Event) error
	Subscribe(topic Topic) <-chan Event
}

type DbPubSub struct {
	connString string
	e          *emitter.Emitter
}

type Event struct {
	Subject string                 `json:"subject"`
	Event   string                 `json:"event"`
	Payload map[string]interface{} `json:"payload"`
}

func MkTopic(category TopicCategory, subject string) Topic {
	return Topic(string(category) + ":" + subject)
}

func NewDbPubSub(connString string) *DbPubSub {
	return &DbPubSub{
		connString: connString,
		e:          emitter.New(256),
	}
}

func (d *DbPubSub) Start() {
	go d.listen()
}

// Subscribe returns a buffered channel of events for the topic. The bridge
// from the internal emitter uses non-blocking sends: a slow consumer can
// never stall the single Postgres listener goroutine for every other
// subscriber. The durable pairing-result table (matchmake_outcomes) is the
// safety net for the extremely unlikely case where an event is dropped here,
// because a re-subscribing client replays its latest outcome from the
// database.
func (d *DbPubSub) Subscribe(topic Topic) <-chan Event {
	raw := d.e.On(string(topic))
	log.Printf("listening on %s", string(topic))
	rv := make(chan Event, 256)

	go func() {
		defer close(rv)
		for rawEvent := range raw {
			log.Printf("pubsub: got event %+v", rawEvent)
			if len(rawEvent.Args) == 0 {
				log.Printf("received empty event: %+v", rawEvent)
				continue
			}
			event, ok := rawEvent.Args[0].(Event)
			if !ok {
				log.Printf("error casting event payload: %+v", rawEvent)
				continue
			}
			select {
			case rv <- event:
			default:
				// Never block the shared listener; the outcome table covers
				// recovery for a dropped live event.
				log.Printf("pubsub: subscriber buffer full for %s, event recoverable from durable outcome store", string(topic))
			}
		}
	}()

	return rv
}

func (d *DbPubSub) listen() {
	eventChannel := func(ev pq.ListenerEventType, err error) {
		if err != nil {
			log.Printf("pubsub: error on listener channel: %s", err)
		}
	}

	// pq.Listener reconnects automatically (with the given retry backoff)
	// when the database connection drops, which keeps subscriptions alive
	// across database restarts.
	listener := pq.NewListener(d.connString, 10*time.Millisecond, 1*time.Second, eventChannel)

	err := listener.Listen(string(TopicCategoryMatchmakeRequests))
	if err != nil {
		panic(fmt.Sprintf("pubsub: could not listen: %s", err))
	}
	log.Println("pubsub: listening for notifications")

	for {
		select {
		case msg, ok := <-listener.Notify:
			if !ok {
				log.Printf("pubsub: notify channel closed, terminating listener")
				return
			}
			if msg == nil {
				// A nil notification is pq's signal that the connection was
				// re-established; nothing to dispatch.
				continue
			}
			d.dispatch(msg.Channel, msg.Extra)
		case <-time.After(time.Minute):
			// Periodic ping keeps idle connections alive and lets the
			// listener surface a dead connection promptly.
			go func() {
				if pingErr := listener.Ping(); pingErr != nil {
					log.Printf("pubsub: listener ping failed: %s", pingErr)
				}
			}()
		}
	}
}

func (d *DbPubSub) dispatch(topic string, payload string) {
	var event Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		log.Printf("pubsub: unable to unmarshal db event: %s", payload)
		return
	}

	scoped := topic + ":" + event.Subject
	log.Printf("emitting: %s, %+v", scoped, event)
	d.e.Emit(scoped, event)
}
