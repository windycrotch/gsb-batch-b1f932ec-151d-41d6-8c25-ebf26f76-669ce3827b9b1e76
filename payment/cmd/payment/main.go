package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/IBM/sarama"
	"github.com/rasadov/EcommerceAPI/payment/config"
	"github.com/rasadov/EcommerceAPI/payment/internal"
	"github.com/tinrab/retry"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var db *gorm.DB
	var repository internal.Repository

	retry.ForeverSleep(2*time.Second, func(_ int) (err error) {
		db, err = gorm.Open(postgres.Open(config.DatabaseURL), &gorm.Config{})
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

	dodoClient := internal.NewDodoClient(config.DodoAPIKEY, config.DodoTestMode)
	service := internal.NewPaymentService(dodoClient, repository)

	// Reliable chains: idempotent webhook ledger + order-status outbox relay
	// to the order gRPC service, and durable/replayable product compensation.
	stack, err := internal.NewReliableStack(ctx, db, dodoClient, repository, config.OrderServiceURL)
	if err != nil {
		log.Fatalf("failed to build reliable payment stack: %v", err)
	}
	stack.Start()
	defer func() {
		report := stack.Shutdown(5 * time.Second)
		log.Printf("payment reliability shutdown: drained=%v elapsed=%s timedOut=%v active=%d",
			report.Drained, report.Elapsed, report.TimedOut, report.ActiveAtReturn)
	}()

	// Durable Kafka product-event consumer (optional; the compensation table
	// keeps events replayable even if Kafka is temporarily unavailable).
	var consumer sarama.Consumer
	if config.KafkaBrokers != "" {
		retry.ForeverSleep(2*time.Second, func(_ int) (err error) {
			kafkaConfig := sarama.NewConfig()
			kafkaConfig.Consumer.Return.Errors = true
			consumer, err = sarama.NewConsumer([]string{config.KafkaBrokers}, kafkaConfig)
			if err != nil {
				log.Printf("Failed to create Kafka consumer: %v", err)
			}
			return err
		})
		defer func() {
			if consumer != nil {
				if err := consumer.Close(); err != nil {
					log.Println("close kafka consumer:", err)
				}
			}
		}()

		eventConsumer := internal.NewEventConsumer(consumer, service)
		go func() {
			if err := eventConsumer.StartDurableProductEventsConsumer(
				ctx, config.ProductEventsTopic, stack.Compensator); err != nil {
				log.Printf("durable product consumer stopped: %v", err)
			}
		}()
	}

	// gRPC server (checkout sessions, customer portal).
	go func() {
		log.Printf("Payment gRPC listening on port %d", config.GrpcPort)
		if err := internal.ListenGRPC(service, config.OrderServiceURL, config.GrpcPort); err != nil {
			log.Printf("payment gRPC server error: %v", err)
			stop()
		}
	}()

	// HTTP webhook server with the durable idempotent handler.
	mux := http.NewServeMux()
	mux.Handle("/webhook/payment", stack.WebhookHandler())
	webhookServer := &http.Server{
		Addr:              ":" + strconv.Itoa(config.WebhookPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("Payment webhook server listening on port %d", config.WebhookPort)
		if err := webhookServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("payment webhook server error: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Println("payment shutdown signal received; stopping HTTP server and draining...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := webhookServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("webhook HTTP shutdown: %v", err)
	}
}
