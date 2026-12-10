package internal

import (
	"context"
	"time"

	"github.com/IBM/sarama"
	"github.com/rasadov/EcommerceAPI/order/models"
)

type Service interface {
	PostOrder(ctx context.Context, accountID uint64, totalPrice float64, products []*models.OrderedProduct) (*models.Order, error)
	GetOrdersForAccount(ctx context.Context, accountID uint64) ([]*models.Order, error)
	UpdateOrderPaymentStatus(ctx context.Context, orderId uint64, status string) error
	GetProducer() sarama.AsyncProducer
}

type orderService struct {
	repository Repository
	producer   sarama.AsyncProducer
}

func NewOrderService(repository Repository, producer sarama.AsyncProducer) Service {
	return &orderService{repository, producer}
}

func (service orderService) GetProducer() sarama.AsyncProducer {
	return service.producer
}

// PostOrder persists the order together with its purchase events in one
// transactional outbox write (see postgresRepository.PutOrder). The event
// channel is therefore never on the request path: a congested or unavailable
// Kafka cannot slow the下单接口, and a committed order can never lose its
// purchase events — the outbox relay retries until delivered.
func (service orderService) PostOrder(ctx context.Context, accountID uint64, totalPrice float64, products []*models.OrderedProduct) (*models.Order, error) {
	order := models.Order{
		AccountID:  accountID,
		TotalPrice: totalPrice,
		Products:   products,
		CreatedAt:  time.Now().UTC(),
	}
	if err := service.repository.PutOrder(ctx, &order); err != nil {
		return nil, err
	}
	return &order, nil
}

func (service orderService) GetOrdersForAccount(ctx context.Context, accountID uint64) ([]*models.Order, error) {
	return service.repository.GetOrdersForAccount(ctx, accountID)
}

func (service orderService) UpdateOrderPaymentStatus(ctx context.Context, orderId uint64, paymnetStatus string) error {
	return service.repository.UpdateOrderPaymentStatus(ctx, orderId, paymnetStatus)
}
