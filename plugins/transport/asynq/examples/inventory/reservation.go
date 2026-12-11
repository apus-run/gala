// Package inventory implements an idempotent inventory reservation task.
package inventory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/apus-run/gala/plugins/transport/asynq"
	worker "github.com/hibiken/asynq"
)

const TaskType = "inventory:reserve"

var (
	ErrInvalidReservation = errors.New("inventory: invalid reservation")
	ErrOrderConflict      = errors.New("inventory: order already has a different reservation")
	ErrUnavailable        = errors.New("inventory: requested stock is unavailable")
)

type Reservation struct {
	OrderID  string `json:"order_id"`
	SKU      string `json:"sku"`
	Quantity int32  `json:"quantity"`
}

// Register binds the reservation handler to a Gala Asynq worker.
func Register(server *asynq.Server, db *sql.DB) error {
	if db == nil {
		return errors.New("inventory: database is required")
	}
	return asynq.RegisterHandler(server, TaskType, func(ctx context.Context, _ *worker.Task, request *Reservation) error {
		return Reserve(ctx, db, *request)
	})
}

// Reserve saves the order's reservation and deducts stock in one transaction.
// It returns a permanent task error when the request cannot be fulfilled.
func Reserve(ctx context.Context, db *sql.DB, request Reservation) error {
	if !validKey(request.OrderID) || !validKey(request.SKU) || request.Quantity <= 0 {
		return errors.Join(worker.SkipRetry, ErrInvalidReservation)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("inventory: begin reservation: %w", err)
	}
	defer tx.Rollback()

	var orderID string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO inventory_reservations (order_id, sku, quantity)
		VALUES ($1, $2, $3)
		ON CONFLICT (order_id) DO NOTHING
		RETURNING order_id`, request.OrderID, request.SKU, request.Quantity).Scan(&orderID)
	if errors.Is(err, sql.ErrNoRows) {
		var sku string
		var quantity int32
		err := tx.QueryRowContext(ctx, `
			SELECT sku, quantity FROM inventory_reservations WHERE order_id = $1`, request.OrderID).
			Scan(&sku, &quantity)
		if err != nil {
			return fmt.Errorf("inventory: read prior reservation: %w", err)
		}
		if sku != request.SKU || quantity != request.Quantity {
			return errors.Join(worker.SkipRetry, ErrOrderConflict)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inventory: insert reservation: %w", err)
	}

	var remaining int64
	err = tx.QueryRowContext(ctx, `
		UPDATE inventory_stock SET available = available - $2
		WHERE sku = $1 AND available >= $2
		RETURNING available`, request.SKU, request.Quantity).Scan(&remaining)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.Join(worker.SkipRetry, ErrUnavailable)
	}
	if err != nil {
		return fmt.Errorf("inventory: deduct stock: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("inventory: commit reservation: %w", err)
	}
	return nil
}

func validKey(key string) bool {
	return len(key) > 0 && len(key) <= 128 && strings.TrimSpace(key) == key && !strings.ContainsRune(key, '\x00')
}
