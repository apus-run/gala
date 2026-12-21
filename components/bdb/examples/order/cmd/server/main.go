package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/svc"
	"github.com/apus-run/gala/components/bdb/examples/order/migrations"
	"github.com/apus-run/gala/components/bdb/migrate"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

//nolint:tagliatelle // Match the existing snake_case HTTP payload.
type createOrderHTTPRequest struct {
	OrderNo      string          `json:"order_no"`
	UserID       uuid.UUID       `json:"user_id"`
	TotalAmount  string          `json:"total_amount"`
	Meta         json.RawMessage `json:"meta"`
	RewardPoints int64           `json:"reward_points"`
	Items        []struct {
		SKUID     uuid.UUID `json:"sku_id"`
		Quantity  int32     `json:"quantity"`
		UnitPrice string    `json:"unit_price"`
	} `json:"items"`
}

const (
	defaultSlowThreshold = 100 * time.Millisecond
	readHeaderTimeout    = 5 * time.Second
	shutdownTimeout      = 5 * time.Second
	initialStock         = 5
	initialPoints        = 2800
	demoPoints           = 500
	demoQuantity         = 2
)

func setupDB(ctx context.Context, dsn string, slowThreshold time.Duration, logger *slog.Logger) (provider bdb.Provider, userID, skuID uuid.UUID, err error) {
	provider, err = bdb.NewDB(ctx, sqlite.New(), dsn,
		bdb.WithHooks(bdb.NewLogHook(logger, bdb.LogHookOptions{
			SlowThreshold: slowThreshold,
		})),
	)
	if err != nil {
		return nil, uuid.Nil, uuid.Nil, err
	}

	mg, err := migrate.New(provider, migrations.FS)
	if err != nil {
		_ = provider.Close()
		return nil, uuid.Nil, uuid.Nil, err
	}
	if _, err := mg.Up(ctx); err != nil {
		_ = provider.Close()
		return nil, uuid.Nil, uuid.Nil, err
	}

	userID, skuID = uuid.New(), uuid.New()
	now := time.Now().UTC()
	if _, err := provider.SQL(ctx).ExecContext(ctx,
		`INSERT INTO sku_inventory (sku_id, stock, updated_at) VALUES (?, ?, ?)`,
		skuID, initialStock, now,
	); err != nil {
		_ = provider.Close()
		return nil, uuid.Nil, uuid.Nil, err
	}
	if _, err := provider.SQL(ctx).ExecContext(ctx,
		`INSERT INTO user_accounts (user_id, points, tier, updated_at) VALUES (?, ?, ?, ?)`,
		userID, initialPoints, "silver", now,
	); err != nil {
		_ = provider.Close()
		return nil, uuid.Nil, uuid.Nil, err
	}
	return provider, userID, skuID, nil
}

func newServerMux(orderSvc *svc.OrderService, provider bdb.Provider, logger *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := bdb.Ping(r.Context(), provider); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		var req createOrderHTTPRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Message: "invalid json payload"})
			return
		}
		orderID := uuid.New()
		items := make([]domain.OrderItem, 0, len(req.Items))
		for _, it := range req.Items {
			items = append(items, domain.OrderItem{
				ID:        uuid.New(),
				OrderID:   orderID,
				SKUID:     it.SKUID,
				Quantity:  it.Quantity,
				UnitPrice: it.UnitPrice,
			})
		}

		res, err := orderSvc.CreateOrder(r.Context(), &domain.Order{
			ID:          orderID,
			OrderNo:     req.OrderNo,
			UserID:      req.UserID,
			TotalAmount: req.TotalAmount,
			Meta:        req.Meta,
			CreatedAt:   time.Now().UTC(),
			Items:       items,
		}, req.RewardPoints, func(_ context.Context, id uuid.UUID) error {
			logger.Info("order committed", "order_id", id)
			return nil
		})
		if err != nil {
			writeOrderError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	})

	mux.HandleFunc("GET /orders", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pageNum, _ := strconv.Atoi(q.Get("page"))
		pageSize, _ := strconv.Atoi(q.Get("page_size"))
		result, err := orderSvc.ListOrders(r.Context(), page.Request{
			Page:     pageNum,
			PageSize: pageSize,
			SortBy:   q.Get("sort_by"),
			SortDir:  q.Get("sort_dir"),
		})
		if err != nil {
			writeOrderError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Message: "invalid order id"})
			return
		}
		order, err := orderSvc.GetOrder(r.Context(), id)
		if err != nil {
			writeOrderError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, order)
	})

	return mux
}

func writeOrderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, page.ErrOffsetOverflow), errors.Is(err, domain.ErrEmptyOrder), errors.Is(err, domain.ErrInvalidQuantity):
		writeJSON(w, http.StatusBadRequest, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrDuplicateOrder):
		writeJSON(w, http.StatusConflict, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrInsufficientStock):
		writeJSON(w, http.StatusUnprocessableEntity, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrUserNotFound), bdb.IsNotFound(err):
		writeJSON(w, http.StatusNotFound, errorResponse{Message: err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, errorResponse{Message: err.Error()})
	}
}

type errorResponse struct {
	Message string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func runDemo(ctx context.Context, mux http.Handler, userID, skuID uuid.UUID) error {
	payload, err := json.Marshal(map[string]any{
		"order_no":      "ORD-20261221-001",
		"user_id":       userID,
		"total_amount":  "399.00",
		"meta":          map[string]string{"channel": "web"},
		"reward_points": demoPoints,
		"items": []map[string]any{{
			"sku_id":     skuID,
			"quantity":   demoQuantity,
			"unit_price": "199.50",
		}},
	})
	if err != nil {
		return fmt.Errorf("encode demo request: %w", err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/orders", bytes.NewReader(payload)))
	fmt.Printf("[order/cmd/server] POST /orders -> %d %s", rec.Code, rec.Body.String())

	if rec.Code != http.StatusCreated {
		return fmt.Errorf("demo write returned HTTP %d", rec.Code)
	}

	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/orders?page=1&page_size=10&sort_by=created_at;DROP+TABLE+orders;--&sort_dir=desc", http.NoBody))
	fmt.Printf("[order/cmd/server] GET  /orders -> %d %s", listRec.Code, listRec.Body.String())
	if listRec.Code != http.StatusOK {
		return fmt.Errorf("demo read returned HTTP %d", listRec.Code)
	}
	return nil
}

func main() {
	dsn := flag.String("dsn", "", "sqlite DSN (defaults to a temporary file)")
	addr := flag.String("addr", ":8081", "HTTP listen address when -demo=false")
	slowThreshold := flag.Duration("slow-threshold", defaultSlowThreshold, "slow SQL log threshold")
	demo := flag.Bool("demo", true, "run in-process HTTP demo and exit")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	dbDSN := *dsn
	if dbDSN == "" {
		tmpDir, err := os.MkdirTemp("", "bdb-order-server-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(tmpDir)
		dbDSN = "file:" + filepath.Join(tmpDir, "order.db")
	}

	provider, userID, skuID, err := setupDB(ctx, dbDSN, *slowThreshold, logger)
	if err != nil {
		panic(err)
	}
	defer provider.Close()

	orderDAO := dao.NewOrderDAO(provider)
	orderRepo := repo.NewOrderRepo(orderDAO)
	orderSvc := svc.NewOrderService(provider, orderRepo)
	mux := newServerMux(orderSvc, provider, logger)

	if *demo {
		if err := runDemo(ctx, mux, userID, skuID); err != nil {
			panic(err)
		}
		return
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	fmt.Printf("[order/cmd/server] listening on %s (seed user_id=%s sku_id=%s)\n", *addr, userID, skuID)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}
