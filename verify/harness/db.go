// Package harness contains the local, reproducible reference system used to
// verify the order/payment reliability guarantees without Docker, Kafka,
// PostgreSQL or the Dodo payments API.
//
// It wires the real pkg/reliability primitives to:
//   - a file-backed pure-Go SQLite database (durable across process restarts),
//   - an in-process fake payment channel whose state is mirrored to a JSON
//     file (standing in for the external Dodo registry),
//   - a fake event bus with congestion/failure injection (standing in for
//     Kafka + the recommender),
//   - the real guarded order state machine and transactional outbox.
//
// The same Scenarios are executed by `cmd/verify-reliability` (observable
// report) and by `verify/reliability_verify_test.go` (go test assertions).
package harness

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// OpenDB opens a durable file-backed SQLite database configured for
// concurrent-style access with a busy timeout and WAL. A single connection
// is used for the reference run so write serialization is deterministic; the
// production PostgreSQL wiring relies on the same unique indexes and
// conditional UPDATEs rather than on a single connection.
func OpenDB(path string) (*gorm.DB, error) {
	dsn := path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
		// Expected unique-constraint races are handled by the reliability
		// layer and reported via checks/metrics; keep GORM's SQL log quiet so
		// the observable report output stays readable.
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	return db, nil
}

// Harness tables (besides the reliability.* tables).

// OrderRecord is the reference order table (mirrors order/models.Order with
// the payment_status column guarded by the state machine).
type OrderRecord struct {
	ID         uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	AccountID  uint64    `gorm:"not null;index" json:"account_id"`
	TotalPrice float64   `gorm:"not null" json:"total_price"`
	Status     string    `gorm:"size:20;not null;default:PENDING" json:"status"`
	CreatedAt  time.Time `json:"created_at"`
}

func (OrderRecord) TableName() string { return "verify_orders" }

// OrderItemRecord is the order line table.
type OrderItemRecord struct {
	ID        uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	OrderID   uint64 `gorm:"not null;uniqueIndex:uk_order_item" json:"order_id"`
	ProductID string `gorm:"size:191;not null;uniqueIndex:uk_order_item" json:"product_id"`
	Quantity  uint32 `gorm:"not null" json:"quantity"`
}

func (OrderItemRecord) TableName() string { return "verify_order_items" }

// LocalProduct is the payment service's local product registry
// (mirrors payment/models.Product with a unique product_id).
type LocalProduct struct {
	ID            uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	ProductID     string    `gorm:"size:191;not null;uniqueIndex:uk_local_product_pid" json:"product_id"`
	DodoProductID string    `gorm:"size:191;not null" json:"dodo_product_id"`
	Name          string    `gorm:"size:255" json:"name"`
	Price         int64     `gorm:"not null" json:"price"`
	Currency      string    `gorm:"size:16;not null;default:USD" json:"currency"`
	Status        string    `gorm:"size:16;not null;default:active" json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (LocalProduct) TableName() string { return "verify_local_products" }

// MigrateAll creates every table used by the harness.
func MigrateAll(db *gorm.DB) error {
	if err := reliability.Migrate(db); err != nil {
		return err
	}
	return db.AutoMigrate(&OrderRecord{}, &OrderItemRecord{}, &LocalProduct{})
}

// DBPath returns the canonical database file path for a scenario directory.
func DBPath(dir, name string) string {
	return filepath.Join(dir, name+".db")
}
