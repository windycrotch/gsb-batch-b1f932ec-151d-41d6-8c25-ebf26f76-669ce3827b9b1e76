package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/IBM/sarama"
	"github.com/rasadov/EcommerceAPI/order/config"
	"github.com/rasadov/EcommerceAPI/order/internal"
	"github.com/rasadov/EcommerceAPI/pkg/kafka"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"github.com/tinrab/retry"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// unavailableSink is used when Kafka brokers are not configured. Every
// publish fails and the outbox retries with backoff; events remain durable
// in reliability_outbox until a broker/sink becomes available.
type unavailableSink struct{}

func (unavailableSink) Publish(context.Context, *reliability.Event) error {
	return errors.New("kafka bootstrap servers not configured; event remains in outbox")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var db *gorm.DB
	var repository internal.Repository

	retry.ForeverSleep(2*time.Second, func(_ int) (err error) {
		db, err = gorm.Open(postgres.Open(config.DatabaseUrl), &gorm.Config{})
		if err != nil {
			log.Println(err)
			return err
		}
		repository, err = internal.NewPostgresRepository(db)
		if err != nil {
			log.Println(err)
		}
		return err
	})
	defer repository.Close()

	// The async producer remains part of the service interface for backward
	// compatibility; purchase events are now delivered by the outbox relay
	// below, not by a fire-and-forget send on the request goroutine.
	var asyncProducer sarama.AsyncProducer
	if config.BootstrapServers != "" {
		producer, err := sarama.NewAsyncProducer([]string{config.BootstrapServers}, nil)
		if err != nil {
			log.Printf("Kafka async producer unavailable (outbox relay will retry): %v", err)
		} else {
			asyncProducer = producer
			defer func() {
				if err := asyncProducer.Close(); err != nil {
					log.Println("close async producer:", err)
				}
			}()
		}
	}

	service := internal.NewOrderService(repository, asyncProducer)

	// Durable outbox relay: reliability_outbox -> Kafka interaction_events.
	store := reliability.NewStore(db)
	var sink reliability.Sink = unavailableSink{}
	var kafkaSink *kafka.OutboxSink
	if config.BootstrapServers != "" {
		kafkaSink = kafka.NewOutboxSink([]string{config.BootstrapServers})
		defer func() { _ = kafkaSink.Close() }()
		sink = kafkaSink
	}
	metrics := reliability.NewMetrics()
	dispatcher := reliability.NewOutboxDispatcher(store, sink, metrics,
		reliability.WithOutboxPollInterval(100*time.Millisecond),
		reliability.WithOutboxConcurrency(4),
	)
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { dispatcher.Run(lc) })

	grpcErr := make(chan error, 1)
	go func() {
		log.Println("Order gRPC listening on port 8080...")
		grpcErr <- internal.ListenGRPC(service, config.AccountUrl, config.ProductUrl, 8080)
	}()

	select {
	case err := <-grpcErr:
		log.Fatalf("order gRPC server exited: %v", err)
	case <-ctx.Done():
		log.Println("shutdown signal received; draining outbox within 5s...")
		report := lc.Shutdown(context.Background(), 5*time.Second)
		log.Printf("outbox shutdown complete: drained=%v elapsed=%s timedOut=%v active=%d published=%d",
			report.Drained, report.Elapsed, report.TimedOut, report.ActiveAtReturn, metrics.Snapshot().Published)
	}
}
