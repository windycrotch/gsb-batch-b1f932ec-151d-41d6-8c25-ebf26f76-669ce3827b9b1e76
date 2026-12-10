package kafka

import (
	"context"
	"log"

	"github.com/IBM/sarama"
)

type ConsumerService interface {
	GetConsumer() sarama.Consumer
}

// StartEventsConsumer starts a simple Kafka consumer that listens to the given
// topic from OffsetNewest.
func StartEventsConsumer(ctx context.Context, service ConsumerService, topic string, OnEvent func(p int32, pc sarama.PartitionConsumer)) error {
	return StartEventsConsumerAt(ctx, service, topic, sarama.OffsetNewest, OnEvent)
}

// StartEventsConsumerAt starts partition consumers from the supplied offset.
// The payment product chain uses OffsetOldest together with durable
// offset-keyed compensation tasks so that messages which arrived while the
// service was down are replayed and deduplicated instead of skipped.
func StartEventsConsumerAt(ctx context.Context, service ConsumerService, topic string, offset int64, OnEvent func(p int32, pc sarama.PartitionConsumer)) error {
	partitions, err := service.GetConsumer().Partitions(topic)
	if err != nil {
		return err
	}

	log.Printf("Kafka consumer starting; topic=%s partitions=%v offset=%d", topic, partitions, offset)

	done := make(chan struct{})
	for _, partition := range partitions {
		pc, err := service.GetConsumer().ConsumePartition(topic, partition, offset)
		if err != nil {
			log.Printf("Error starting partition consumer p=%d: %v", partition, err)
			continue
		}

		go OnEvent(partition, pc)
	}

	<-ctx.Done()
	close(done)
	return nil
}

func CloseConsumer(service ConsumerService) {
	if err := service.GetConsumer().Close(); err != nil {
		log.Printf("Failed to close consumer: %v\n", err)
	}
}
