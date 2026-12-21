package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/svc"
	"github.com/google/uuid"
)

func TestConcurrentOrdersRespectStock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, userID, skuID, setupErr := setupDB(ctx, "file:"+filepath.Join(t.TempDir(), "stock.db"), time.Second, logger)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	defer p.Close()
	service := svc.NewOrderService(p, repo.NewOrderRepo(dao.NewOrderDAO(p)))
	const requests = 32
	start := make(chan struct{})
	results := make(chan error, requests)
	var callbacks atomic.Int32
	for i := range requests {
		go func() {
			<-start
			id := uuid.New()
			_, err := service.CreateOrder(ctx, &domain.Order{
				ID: id, OrderNo: fmt.Sprintf("stock-%d", i), UserID: userID,
				TotalAmount: "1.00", CreatedAt: time.Now().UTC(),
				Items: []domain.OrderItem{{
					ID: uuid.New(), OrderID: id, SKUID: skuID, Quantity: 1, UnitPrice: "1.00",
				}},
			}, 1, func(_ context.Context, committed uuid.UUID) error {
				if committed != id {
					return fmt.Errorf("callback ID = %s, want %s", committed, id)
				}
				callbacks.Add(1)
				return nil
			})
			results <- err
		}()
	}
	close(start)
	var created int
	for range requests {
		err := <-results
		if err == nil {
			created++
		} else if !errors.Is(err, domain.ErrInsufficientStock) {
			t.Errorf("unexpected order failure: %v", err)
		}
	}
	var stock, points, orders, items int
	err := p.SQL(ctx).QueryRowContext(ctx, `SELECT
		(SELECT stock FROM sku_inventory WHERE sku_id = ?),
		(SELECT points FROM user_accounts WHERE user_id = ?),
		(SELECT COUNT(*) FROM orders), (SELECT COUNT(*) FROM order_items)`, skuID, userID).
		Scan(&stock, &points, &orders, &items)
	if err != nil {
		t.Fatal(err)
	}
	if created != initialStock || callbacks.Load() != initialStock || stock != 0 ||
		points != initialPoints+initialStock || orders != initialStock || items != initialStock {
		t.Fatalf("created=%d callbacks=%d stock=%d points=%d orders=%d items=%d",
			created, callbacks.Load(), stock, points, orders, items)
	}
}

func TestCreateOrderRollbackRetryAndAfterCommit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := "file:" + filepath.Join(t.TempDir(), "order.db")
	provider, userID, skuID, setupErr := setupDB(ctx, dsn, 100*time.Millisecond, logger)
	if setupErr != nil {
		t.Fatalf("setupDB: %v", setupErr)
	}
	defer provider.Close()
	orderDAO := dao.NewOrderDAO(provider)
	orderRepo := repo.NewOrderRepo(orderDAO)
	service := svc.NewOrderService(provider, orderRepo)

	orderID := uuid.New()
	item := domain.OrderItem{
		ID:        uuid.New(),
		OrderID:   orderID,
		SKUID:     skuID,
		Quantity:  5,
		UnitPrice: "1.00",
	}
	order := &domain.Order{
		ID:          orderID,
		OrderNo:     "ORD-RETRY",
		UserID:      uuid.New(),
		TotalAmount: "5.00",
		CreatedAt:   time.Now().UTC(),
		Items:       []domain.OrderItem{item},
	}
	callbacks := 0
	onCommitted := func(ctx context.Context, id uuid.UUID) error {
		callbacks++
		if id != orderID {
			return fmt.Errorf("callback order ID = %s, want %s", id, orderID)
		}
		saved, err := service.GetOrder(ctx, id)
		if err != nil {
			return fmt.Errorf("read committed order: %w", err)
		}
		if saved.UserID != userID || len(saved.Items) != 1 || saved.Items[0] != item {
			return fmt.Errorf("unexpected committed order: %+v", saved)
		}
		return nil
	}

	if _, err := service.CreateOrder(ctx, order, 500, onCommitted); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("create order with missing user: got %v, want ErrUserNotFound", err)
	}
	if _, err := service.GetOrder(ctx, orderID); !bdb.IsNotFound(err) {
		t.Fatalf("read rolled-back order: got %v, want not found", err)
	}
	if callbacks != 0 {
		t.Fatalf("callback ran %d times after rollback", callbacks)
	}

	// Retrying with the same item requires the full seeded stock and the original IDs.
	order.UserID = userID
	err := provider.TX(ctx, func(txCtx context.Context) error {
		result, err := service.CreateOrder(txCtx, order, 500, onCommitted)
		if err != nil {
			return err
		}
		if result.OrderID != orderID || result.NewPoints != 3300 || result.NewTier != "gold" {
			return fmt.Errorf("unexpected order result: %+v", result)
		}
		if callbacks != 0 {
			return fmt.Errorf("callback ran %d times before outer commit", callbacks)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retry order: %v", err)
	}
	if callbacks != 1 {
		t.Fatalf("after commit callback count = %d, want 1", callbacks)
	}
}
