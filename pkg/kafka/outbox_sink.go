package kafka

import (
	"context"
	"sync"
	"time"

	"github.com/IBM/sarama"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

// OutboxSink adapts a Sarama sync producer to reliability.Sink so the
// transactional outbox relay can publish durable events to Kafka. The producer
// is created lazily and reconnected after a send failure, meaning a Kafka
// outage never prevents the service from starting and the outbox keeps the
// events durable with retry/backoff until the broker recovers.
type OutboxSink struct {
	brokers []string
	cfg     *sarama.Config

	mu       sync.Mutex
	producer sarama.SyncProducer
}

// NewOutboxSink builds a sink for the given broker addresses. The initial
// producer connection is best-effort; Publish reconnects on demand.
func NewOutboxSink(brokers []string) *OutboxSink {
	cfg := sarama.NewConfig()
	cfg.Producer.RequiredAcks = sarama.WaitForAll
	cfg.Producer.Return.Successes = true
	cfg.Producer.Return.Errors = true
	cfg.Net.DialTimeout = 5 * time.Second
	cfg.Metadata.Retry.Max = 3
	cfg.Metadata.Retry.Backoff = 100 * time.Millisecond
	cfg.Producer.Timeout = 10 * time.Second

	s := &OutboxSink{brokers: brokers, cfg: cfg}
	if p, err := sarama.NewSyncProducer(brokers, cfg); err == nil {
		s.producer = p
	}
	return s
}

func (s *OutboxSink) current() (sarama.SyncProducer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.producer != nil {
		return s.producer, nil
	}
	p, err := sarama.NewSyncProducer(s.brokers, s.cfg)
	if err != nil {
		return nil, err
	}
	s.producer = p
	return p, nil
}

// Publish sends one outbox event and waits for the broker acknowledgement.
func (s *OutboxSink) Publish(ctx context.Context, ev *reliability.Event) error {
	producer, err := s.current()
	if err != nil {
		return err
	}
	msg := &sarama.ProducerMessage{
		Topic: ev.Topic,
		Key:   sarama.StringEncoder(ev.Key),
		Value: sarama.ByteEncoder(ev.Payload),
	}

	type sendResult struct{ err error }
	done := make(chan sendResult, 1)
	go func() {
		_, _, sendErr := producer.SendMessage(msg)
		done <- sendResult{err: sendErr}
	}()

	select {
	case result := <-done:
		if result.err != nil {
			// The producer may be unusable; drop it so the next Publish
			// reconnects. The outbox row stays pending and is retried.
			s.mu.Lock()
			if s.producer == producer {
				_ = producer.Close()
				s.producer = nil
			}
			s.mu.Unlock()
		}
		return result.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close releases the underlying producer.
func (s *OutboxSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.producer != nil {
		err := s.producer.Close()
		s.producer = nil
		return err
	}
	return nil
}
