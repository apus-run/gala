package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/svc"
	"github.com/apus-run/gala/components/bdb/page"
)

func TestLedgerServerAndServiceEndToEnd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := "file:" + filepath.Join(t.TempDir(), "ledger.db")

	provider, aliceID, bobID, setupErr := setupDB(ctx, dsn, 100*time.Millisecond, logger)
	if setupErr != nil {
		t.Fatalf("setupDB: %v", setupErr)
	}
	defer provider.Close()

	ledgerDAO := dao.NewLedgerDAO(provider)
	ledgerRepo := repo.NewLedgerRepo(ledgerDAO)
	ledgerSvc := svc.NewLedgerService(provider, ledgerRepo)
	mux := newServerMux(ledgerSvc, provider, logger)

	// 1. Health check
	hRec := httptest.NewRecorder()
	mux.ServeHTTP(hRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/healthz", http.NoBody))
	if hRec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", hRec.Code)
	}

	overflow := httptest.NewRecorder()
	mux.ServeHTTP(overflow, httptest.NewRequestWithContext(ctx, http.MethodGet, "/entries?page="+strconv.Itoa(math.MaxInt)+"&page_size=2", http.NoBody))
	if overflow.Code != http.StatusBadRequest {
		t.Fatalf("overflowing page: status = %d, want 400", overflow.Code)
	}

	for _, key := range []string{"", " \t "} {
		payload, err := json.Marshal(transferHTTPRequest{
			IdempotencyKey: key, FromAccountID: aliceID, ToAccountID: bobID,
			AmountCents: 1, Currency: "USD",
		})
		if err != nil {
			t.Fatal(err)
		}
		invalid := httptest.NewRecorder()
		mux.ServeHTTP(invalid, httptest.NewRequestWithContext(ctx, http.MethodPost, "/transfers", bytes.NewReader(payload)))
		if invalid.Code != http.StatusBadRequest {
			t.Errorf("idempotency key %q: got %d, want 400", key, invalid.Code)
		}
	}

	// 2. HTTP 转账成功 (201)
	body, _ := json.Marshal(transferHTTPRequest{
		IdempotencyKey: "TXN-001",
		FromAccountID:  aliceID,
		ToAccountID:    bobID,
		AmountCents:    3500,
		Currency:       "USD",
		Memo:           "settlement",
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/transfers", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /transfers = %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. HTTP 查询聚合对账报表 (200)
	sumRec := httptest.NewRecorder()
	mux.ServeHTTP(sumRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/accounts/"+aliceID.String()+"/summary", http.NoBody))
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET /accounts/{id}/summary = %d", sumRec.Code)
	}
	var summary domain.AccountSummary
	if err := json.Unmarshal(sumRec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if summary.BalanceCents != 6500 || summary.TotalDebitCents != 3500 || summary.EntryCount != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	// 4. 重复幂等键 -> 409 Conflict
	dupRec := httptest.NewRecorder()
	mux.ServeHTTP(dupRec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/transfers", bytes.NewReader(body)))
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", dupRec.Code)
	}

	// 5. 余额不足 -> 422 Unprocessable Entity 且回滚 Bun 凭证写入
	overdraft, _ := json.Marshal(transferHTTPRequest{
		IdempotencyKey: "TXN-OVERDRAFT",
		FromAccountID:  aliceID,
		ToAccountID:    bobID,
		AmountCents:    99999,
		Currency:       "USD",
		Memo:           "should rollback",
	})
	odRec := httptest.NewRecorder()
	mux.ServeHTTP(odRec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/transfers", bytes.NewReader(overdraft)))
	if odRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d", odRec.Code)
	}

	result, err := ledgerSvc.ListEntries(ctx, page.Request{
		Page:     1,
		PageSize: 10,
		SortBy:   "created_at; DROP TABLE journal_entries;--",
		SortDir:  "desc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != 1 {
		t.Fatalf("expected rollback to keep total=1, got %d", result.Total)
	}
	if len(result.Items) != 1 || len(result.Items[0].Lines) != 2 {
		t.Fatalf("unexpected journal lines: %+v", result.Items)
	}

	// 6. 非法金额 -> Service 返回 ErrInvalidAmount
	_, err = ledgerSvc.Transfer(ctx, domain.TransferRequest{
		IdempotencyKey: "TXN-ZERO",
		FromAccountID:  aliceID,
		ToAccountID:    bobID,
		AmountCents:    0,
		Currency:       "USD",
	}, nil)
	if !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount, got %v", err)
	}
}
