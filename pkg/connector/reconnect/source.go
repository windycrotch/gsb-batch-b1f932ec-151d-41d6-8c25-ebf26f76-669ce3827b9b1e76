package reconnect

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
)

// Message is one simulated Facebook/Messenger history message. ID is globally
// unique and stable across redeliveries; Order is the global stream order
// (analogous to timestamp milliseconds / FB stream order); Seq is the
// per-thread monotonic sequence used for pull-progress assertions.
type Message struct {
	ID       string
	ThreadID string
	Seq      int64
	Order    int64
	Body     string
}

// Batch is a page/sync result from the simulated message source.
type Batch struct {
	Messages    []*Message
	StartCursor int64
	EndCursor   int64
	// Replayed is true when the source intentionally re-sent messages at or
	// before the resume cursor (server-side redelivery / re-handled table).
	Replayed bool
}

// MessageSource is the local, deterministic stand-in for the Meta message
// source (initial messages page + MQTT table sync + backfill). It generates a
// fixed pool of messages per session so repeated reconnects exercise exactly
// the same historical set.
type MessageSource struct {
	mu sync.Mutex

	sessionID   string
	threads     []string
	messages    []*Message // sorted by Order
	byOrder     map[int64]*Message
	replayLastN int // number of trailing messages re-included on every sync
	replayEvery int // if >0, replay on calls whose 1-based call index % every == 0
	fetchCalls  int
	fetchHook   func(ctx context.Context, call int, cursor int64) error
	rand        *rand.Rand
}

// SourceConfig configures a deterministic message source.
type SourceConfig struct {
	SessionID         string
	ThreadCount       int
	MessagesPerThread int
	// ReplayLastN forces every FetchSince to re-include the last N messages of
	// the whole stream (models the server replaying the recent batch).
	ReplayLastN int
	// ReplayEvery, when >0, makes every Nth fetch replay ReplayLastN trailing
	// messages even when resuming past them.
	ReplayEvery int
	// Seed makes generation deterministic; 0 uses a fixed default seed.
	Seed uint64
}

// NewMessageSource builds a source with ThreadCount threads and
// MessagesPerThread messages each.
func NewMessageSource(cfg SourceConfig) *MessageSource {
	if cfg.ThreadCount <= 0 {
		cfg.ThreadCount = 1
	}
	if cfg.MessagesPerThread <= 0 {
		cfg.MessagesPerThread = 10
	}
	seed := cfg.Seed
	if seed == 0 {
		seed = 80619
	}
	r := rand.New(rand.NewPCG(seed, 0x5eed))
	s := &MessageSource{
		sessionID:   cfg.SessionID,
		replayLastN: cfg.ReplayLastN,
		replayEvery: cfg.ReplayEvery,
		rand:        r,
		byOrder:     make(map[int64]*Message),
	}
	for t := 0; t < cfg.ThreadCount; t++ {
		threadID := fmt.Sprintf("thread-%s-%d", cfg.SessionID, t)
		s.threads = append(s.threads, threadID)
		// Orders are globally increasing but interleaved per thread with small
		// deterministic jitter so cursors behave like real stream timestamps.
		for i := 1; i <= cfg.MessagesPerThread; i++ {
			order := int64(t*cfg.MessagesPerThread+i)*1000 + int64(r.IntN(900))
			msg := &Message{
				ID:       fmt.Sprintf("msg-%s-t%d-%03d", cfg.SessionID, t, i),
				ThreadID: threadID,
				Seq:      int64(i),
				Order:    order,
				Body:     fmt.Sprintf("message %d in thread %d of %s", i, t, cfg.SessionID),
			}
			s.messages = append(s.messages, msg)
			s.byOrder[order] = msg
		}
	}
	sort.Slice(s.messages, func(i, j int) bool { return s.messages[i].Order < s.messages[j].Order })
	return s
}

// Threads returns the source thread IDs.
func (s *MessageSource) Threads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.threads))
	copy(out, s.threads)
	return out
}

// TotalMessages returns the size of the fixed message pool.
func (s *MessageSource) TotalMessages() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

// SetFetchHook installs a function invoked at the start of each FetchSince; it
// may block or return an error to simulate a slow/failing message pull.
func (s *MessageSource) SetFetchHook(hook func(ctx context.Context, call int, cursor int64) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchHook = hook
}

// FetchSince returns messages with Order > cursor (the normal sync window).
// When replay policy triggers, the trailing ReplayLastN messages are included
// even if their Order <= cursor, marking the batch Replayed.
func (s *MessageSource) FetchSince(ctx context.Context, cursor int64) (*Batch, error) {
	s.mu.Lock()
	s.fetchCalls++
	call := s.fetchCalls
	hook := s.fetchHook
	msgs := make([]*Message, 0)
	for _, m := range s.messages {
		if m.Order > cursor {
			msgs = append(msgs, m)
		}
	}
	replay := false
	if s.replayLastN > 0 && (s.replayEvery == 0 || call%s.replayEvery == 0) {
		replay = true
		start := len(s.messages) - s.replayLastN
		if start < 0 {
			start = 0
		}
		// Merge trailing messages that are at/before the cursor (redelivery).
		existing := make(map[string]struct{}, len(msgs))
		for _, m := range msgs {
			existing[m.ID] = struct{}{}
		}
		for _, m := range s.messages[start:] {
			if _, ok := existing[m.ID]; !ok {
				msgs = append(msgs, m)
				existing[m.ID] = struct{}{}
			}
		}
		// Keep a stable delivery order by global order.
		sort.Slice(msgs, func(i, j int) bool { return msgs[i].Order < msgs[j].Order })
	}
	s.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, call, cursor); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	batch := &Batch{Messages: msgs, StartCursor: cursor, Replayed: replay}
	if len(msgs) > 0 {
		batch.EndCursor = msgs[len(msgs)-1].Order
		// End cursor must represent the furthest stream position in the pool
		// window; a replay batch ending on an old message must not move the
		// cursor backwards, so callers combine with the source head.
		if head := s.HeadCursor(); batch.EndCursor < head && !replay {
			batch.EndCursor = head
		}
	} else {
		batch.EndCursor = cursor
	}
	return batch, nil
}

// HeadCursor returns the highest Order in the pool.
func (s *MessageSource) HeadCursor() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		return 0
	}
	return s.messages[len(s.messages)-1].Order
}

// FetchCalls returns the number of fetches performed.
func (s *MessageSource) FetchCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetchCalls
}
