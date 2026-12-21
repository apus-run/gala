package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb/examples/order/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/svc"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

func TestOrderServerAndServiceEndToEnd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := "file:" + filepath.Join(t.TempDir(), "order.db")

	provider, userID, skuID, setupErr := setupDB(ctx, dsn, 100*time.Millisecond, logger)
	if setupErr != nil {
		t.Fatalf("setupDB: %v", setupErr)
	}
	defer provider.Close()

	orderDAO := dao.NewOrderDAO(provider)
	orderRepo := repo.NewOrderRepo(orderDAO)
	orderSvc := svc.NewOrderService(provider, orderRepo)
	mux := newServerMux(orderSvc, provider, logger)

	// 1. Health check
	hRec := httptest.NewRecorder()
	mux.ServeHTTP(hRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/healthz", http.NoBody))
	if hRec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", hRec.Code)
	}

	overflow := httptest.NewRecorder()
	mux.ServeHTTP(overflow, httptest.NewRequestWithContext(ctx, http.MethodGet, "/orders?page="+strconv.Itoa(math.MaxInt)+"&page_size=2", http.NoBody))
	if overflow.Code != http.StatusBadRequest {
		t.Fatalf("overflowing page: status = %d, want 400", overflow.Code)
	}

	for _, items := range []string{`[]`, `[{"quantity":0}]`, `[{"quantity":-1}]`} {
		payload := fmt.Sprintf(`{"order_no":"ORD-001","user_id":%q,"reward_points":500,"items":%s}`, userID.String(), items)
		invalid := httptest.NewRecorder()
		mux.ServeHTTP(invalid, httptest.NewRequestWithContext(ctx, http.MethodPost, "/orders", bytes.NewBufferString(payload)))
		if invalid.Code != http.StatusBadRequest {
			t.Errorf("items %s: got %d, want 400", items, invalid.Code)
		}
	}

	// 2. HTTP 下单成功 (201)
	body, _ := json.Marshal(map[string]any{
		"order_no":      "ORD-001",
		"user_id":       userID,
		"total_amount":  "399.00",
		"meta":          map[string]string{"channel": "app"},
		"reward_points": 500,
		"items": []map[string]any{{
			"sku_id":     skuID,
			"quantity":   2,
			"unit_price": "199.50",
		}},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/orders", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /orders = %d body=%s", rec.Code, rec.Body.String())
	}

	var created svc.CreateOrderResult
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.NewPoints != 3300 || created.NewTier != "gold" {
		t.Fatalf("unexpected created result: %+v", created)
	}

	// 3. 关联加载查询 (200)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/orders/"+created.OrderID.String(), http.NoBody))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /orders/{id} = %d", getRec.Code)
	}

	// 4. 重复订单号 -> 409 Conflict
	dupRec := httptest.NewRecorder()
	mux.ServeHTTP(dupRec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/orders", bytes.NewReader(body)))
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", dupRec.Code)
	}

	// 5. 库存不足 -> Service 返回 ErrInsufficientStock 且回滚 Bun 写入
	badID := uuid.New()
	_, err := orderSvc.CreateOrder(ctx, &domain.Order{
		ID:          badID,
		OrderNo:     "ORD-ROLLBACK",
		UserID:      userID,
		TotalAmount: "9999.00",
		CreatedAt:   time.Now().UTC(),
		Items: []domain.OrderItem{{
			ID:        uuid.New(),
			OrderID:   badID,
			SKUID:     skuID,
			Quantity:  10,
			UnitPrice: "999.90",
		}},
	}, 100, nil)
	if !errors.Is(err, domain.ErrInsufficientStock) {
		t.Fatalf("expected ErrInsufficientStock, got %v", err)
	}

	result, err := orderSvc.ListOrders(ctx, page.Request{
		Page:     1,
		PageSize: 10,
		SortBy:   "created_at; DROP TABLE orders;--",
		SortDir:  "desc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != 1 {
		t.Fatalf("expected rollback to keep total=1, got %d", result.Total)
	}
	if len(result.Items) != 1 || len(result.Items[0].Items) != 1 || result.Items[0].Items[0].SKUID != skuID {
		t.Fatalf("unexpected order details: %+v", result.Items)
	}
}
