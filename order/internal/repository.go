package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/rasadov/EcommerceAPI/order/models"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"gorm.io/gorm"
)

type Repository interface {
	Close()
	PutOrder(ctx context.Context, order *models.Order) error
	GetOrdersForAccount(ctx context.Context, accountId uint64) ([]*models.Order, error)
	UpdateOrderPaymentStatus(ctx context.Context, orderId uint64, status string) error
}

type postgresRepository struct {
	db *gorm.DB
}

func NewPostgresRepository(db *gorm.DB) (Repository, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}

	err = sqlDB.Ping()
	if err != nil {
		return nil, err
	}

	err = db.AutoMigrate(&models.Order{}, &models.ProductsInfo{})
	if err != nil {
		return nil, err
	}

	// Durable transactional outbox table (purchase events are written in the
	// same transaction as the order; see PutOrder).
	if err = reliability.Migrate(db); err != nil {
		return nil, err
	}

	return &postgresRepository{db}, nil
}

func (repository *postgresRepository) Close() {
	sqlDB, err := repository.db.DB()
	if err == nil {
		err = sqlDB.Close()
		if err != nil {
			log.Println("Error closing postgres repository")
			log.Println(err)
		}
	}
}

func (repository *postgresRepository) PutOrder(ctx context.Context, order *models.Order) error {
	tx := repository.db.WithContext(ctx).Begin()

	err := tx.WithContext(ctx).Create(&order).Error
	if err != nil {
		tx.Rollback()
		return err
	}

	now := time.Now().UTC()
	for _, product := range order.Products {
		orderedProduct := models.ProductsInfo{
			OrderID:   order.ID,
			ProductID: product.ID,
			Quantity:  int(product.Quantity),
		}
		err = tx.Create(&orderedProduct).Error
		if err != nil {
			tx.Rollback()
			return err
		}

		// Transactional outbox: the purchase event is committed atomically
		// with the order. A background relay (pkg/reliability.OutboxDispatcher)
		// publishes it to Kafka with retries; the order request never touches
		// the event channel and an event can never be lost after a committed
		// order. The payload keeps the historical wire format consumed by
		// the recommender.
		eventPayload, marshalErr := json.Marshal(models.Event{
			Type: "purchase",
			EventData: models.EventData{
				AccountId: int(order.AccountID),
				ProductId: product.ID,
			},
		})
		if marshalErr != nil {
			tx.Rollback()
			return marshalErr
		}
		outboxEvent := reliability.OutboxRecord{
			AggregateType: "order",
			AggregateID:   fmt.Sprintf("%d", order.ID),
			Topic:         "interaction_events",
			Key:           fmt.Sprintf("%d:%s", order.ID, product.ID),
			Payload:       eventPayload,
			Status:        reliability.OutboxPending,
			AvailableAt:   now,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err = tx.Create(&outboxEvent).Error; err != nil {
			tx.Rollback()
			return err
		}
	}
	if err = tx.Commit().Error; err != nil {
		return err
	}

	return nil
}

func (repository *postgresRepository) GetOrdersForAccount(ctx context.Context, accountId uint64) ([]*models.Order, error) {
	var orders []*models.Order
	err := repository.db.WithContext(ctx).
		Table("orders o").
		Select("o.id, o.created_at, o.account_id, o.total_price::money::numeric::float8, op.product_id, op.quantity").
		Joins("JOIN order_products op on o.id = op.order_id").
		Where("o.account_id = ?", accountId).
		Order("o.id").
		Scan(&orders).Error

	if err != nil {
		return nil, err
	}
	return orders, nil
}

// UpdateOrderPaymentStatus performs the guarded one-way state transition.
// An order may leave the pending/unset state exactly once; once payment_status
// is a terminal value (PAID/Success/paid/FAILED/Failed/...), later callbacks
// (including conflicting ones) match zero rows and leave the state untouched.
// A missing order also yields no error, preserving the historical behaviour.
func (repository *postgresRepository) UpdateOrderPaymentStatus(ctx context.Context, orderId uint64, status string) error {
	res := repository.db.WithContext(ctx).Model(&models.Order{}).
		Where("id = ? AND (payment_status = '' OR payment_status IN ?)",
			orderId, []string{reliability.StatusPending, "pending"}).
		Update("payment_status", status)
	if res.Error != nil {
		return res.Error
	}
	return nil
}
