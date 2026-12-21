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
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/svc"
	"github.com/apus-run/gala/components/bdb/examples/ledger/migrations"
	"github.com/apus-run/gala/components/bdb/migrate"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

//nolint:tagliatelle // Match the existing snake_case HTTP payload.
type transferHTTPRequest struct {
	IdempotencyKey string    `json:"idempotency_key"`
	FromAccountID  uuid.UUID `json:"from_account_id"`
	ToAccountID    uuid.UUID `json:"to_account_id"`
	AmountCents    int64     `json:"amount_cents"`
	Currency       string    `json:"currency"`
	Memo           string    `json:"memo"`
}

const (
	defaultSlowThreshold = 100 * time.Millisecond
	readHeaderTimeout    = 5 * time.Second
	shutdownTimeout      = 5 * time.Second
	demoAmountCents      = 3500
)

func setupDB(ctx context.Context, dsn string, slowThreshold time.Duration, logger *slog.Logger) (provider bdb.Provider, aliceID, bobID uuid.UUID, err error) {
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

	aliceID, bobID = uuid.New(), uuid.New()
	now := time.Now().UTC()
	for _, acc := range []struct {
		id      uuid.UUID
		owner   string
		balance int64
	}{
		{aliceID, "Alice", 10000},
		{bobID, "Bob", 2500},
	} {
		if _, err := provider.SQL(ctx).ExecContext(ctx,
			`INSERT INTO accounts (account_id, owner_name, currency, balance_cents, version, updated_at) VALUES (?, ?, 'USD', ?, 1, ?)`,
			acc.id, acc.owner, acc.balance, now,
		); err != nil {
			_ = provider.Close()
			return nil, uuid.Nil, uuid.Nil, err
		}
	}
	return provider, aliceID, bobID, nil
}

func newServerMux(ledgerSvc *svc.LedgerService, provider bdb.Provider, logger *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := bdb.Ping(r.Context(), provider); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("POST /transfers", func(w http.ResponseWriter, r *http.Request) {
		var req transferHTTPRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Message: "invalid json payload"})
			return
		}
		res, err := ledgerSvc.Transfer(r.Context(), domain.TransferRequest{
			IdempotencyKey: req.IdempotencyKey,
			FromAccountID:  req.FromAccountID,
			ToAccountID:    req.ToAccountID,
			AmountCents:    req.AmountCents,
			Currency:       req.Currency,
			Memo:           req.Memo,
		}, func(_ context.Context, entryID uuid.UUID) error {
			logger.Info("ledger entry committed", "entry_id", entryID)
			return nil
		})
		if err != nil {
			writeLedgerError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	})

	mux.HandleFunc("GET /entries", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pageNum, _ := strconv.Atoi(q.Get("page"))
		pageSize, _ := strconv.Atoi(q.Get("page_size"))
		result, err := ledgerSvc.ListEntries(r.Context(), page.Request{
			Page:     pageNum,
			PageSize: pageSize,
			SortBy:   q.Get("sort_by"),
			SortDir:  q.Get("sort_dir"),
		})
		if err != nil {
			writeLedgerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("GET /entries/{key}", func(w http.ResponseWriter, r *http.Request) {
		entry, err := ledgerSvc.GetEntry(r.Context(), r.PathValue("key"))
		if err != nil {
			writeLedgerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entry)
	})

	mux.HandleFunc("GET /accounts/{id}/summary", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Message: "invalid account id"})
			return
		}
		summary, err := ledgerSvc.GetAccountSummary(r.Context(), id)
		if err != nil {
			writeLedgerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, summary)
	})

	return mux
}

func writeLedgerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, page.ErrOffsetOverflow), errors.Is(err, domain.ErrMissingIdempotencyKey),
		errors.Is(err, domain.ErrInvalidAmount), errors.Is(err, domain.ErrSameAccount):
		writeJSON(w, http.StatusBadRequest, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrDuplicateTransfer):
		writeJSON(w, http.StatusConflict, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrInsufficientBalance):
		writeJSON(w, http.StatusUnprocessableEntity, errorResponse{Message: err.Error()})
	case errors.Is(err, domain.ErrAccountNotFound), bdb.IsNotFound(err):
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

func runDemo(ctx context.Context, mux http.Handler, aliceID, bobID uuid.UUID) error {
	payload, err := json.Marshal(transferHTTPRequest{
		IdempotencyKey: "TXN-20261221-001",
		FromAccountID:  aliceID,
		ToAccountID:    bobID,
		AmountCents:    demoAmountCents,
		Currency:       "USD",
		Memo:           "invoice #42 settlement",
	})
	if err != nil {
		return fmt.Errorf("encode demo request: %w", err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/transfers", bytes.NewReader(payload)))
	fmt.Printf("[ledger/cmd/server] POST /transfers           -> %d %s", rec.Code, rec.Body.String())

	if rec.Code != http.StatusCreated {
		return fmt.Errorf("demo write returned HTTP %d", rec.Code)
	}

	sumRec := httptest.NewRecorder()
	mux.ServeHTTP(sumRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/accounts/"+aliceID.String()+"/summary", http.NoBody))
	fmt.Printf("[ledger/cmd/server] GET  /accounts/id/summary -> %d %s", sumRec.Code, sumRec.Body.String())
	if sumRec.Code != http.StatusOK {
		return fmt.Errorf("demo read returned HTTP %d", sumRec.Code)
	}
	return nil
}

func main() {
	dsn := flag.String("dsn", "", "sqlite DSN (defaults to a temporary file)")
	addr := flag.String("addr", ":8082", "HTTP listen address when -demo=false")
	slowThreshold := flag.Duration("slow-threshold", defaultSlowThreshold, "slow SQL log threshold")
	demo := flag.Bool("demo", true, "run in-process HTTP demo and exit")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	dbDSN := *dsn
	if dbDSN == "" {
		tmpDir, err := os.MkdirTemp("", "bdb-ledger-server-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(tmpDir)
		dbDSN = "file:" + filepath.Join(tmpDir, "ledger.db")
	}

	provider, aliceID, bobID, err := setupDB(ctx, dbDSN, *slowThreshold, logger)
	if err != nil {
		panic(err)
	}
	defer provider.Close()

	ledgerDAO := dao.NewLedgerDAO(provider)
	ledgerRepo := repo.NewLedgerRepo(ledgerDAO)
	ledgerSvc := svc.NewLedgerService(provider, ledgerRepo)
	mux := newServerMux(ledgerSvc, provider, logger)

	if *demo {
		if err := runDemo(ctx, mux, aliceID, bobID); err != nil {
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

	fmt.Printf("[ledger/cmd/server] listening on %s (seed alice=%s bob=%s)\n", *addr, aliceID, bobID)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}
