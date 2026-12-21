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
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/svc"
	"github.com/google/uuid"
)

func TestConcurrentTransfersPreserveBalancesAndIdempotency(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, fromID, toID, setupErr := setupDB(ctx, "file:"+filepath.Join(t.TempDir(), "funds.db"), time.Second, logger)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	defer p.Close()
	service := svc.NewLedgerService(p, repo.NewLedgerRepo(dao.NewLedgerDAO(p)))
	// 16 keys, each submitted twice. The opening balance covers only 10 keys.
	const requests = 32
	start := make(chan struct{})
	results := make(chan error, requests)
	var callbacks atomic.Int32
	for i := range requests {
		go func() {
			<-start
			_, err := service.Transfer(ctx, domain.TransferRequest{
				IdempotencyKey: fmt.Sprintf("payment-%d", i/2),
				FromAccountID:  fromID, ToAccountID: toID, AmountCents: 1000, Currency: "USD",
			}, func(_ context.Context, id uuid.UUID) error {
				if id == uuid.Nil {
					return errors.New("missing journal ID")
				}
				callbacks.Add(1)
				return nil
			})
			results <- err
		}()
	}
	close(start)
	var committed, duplicates, overdrafts int
	for range requests {
		err := <-results
		switch {
		case err == nil:
			committed++
		case errors.Is(err, domain.ErrDuplicateTransfer):
			duplicates++
		case errors.Is(err, domain.ErrInsufficientBalance):
			overdrafts++
		default:
			t.Errorf("unexpected transfer failure: %v", err)
		}
	}
	if committed != 10 || duplicates != 10 || overdrafts != 12 || callbacks.Load() != 10 {
		t.Fatalf("committed=%d duplicates=%d overdrafts=%d callbacks=%d",
			committed, duplicates, overdrafts, callbacks.Load())
	}
	from, err := service.GetAccountSummary(ctx, fromID)
	if err != nil {
		t.Fatal(err)
	}
	to, err := service.GetAccountSummary(ctx, toID)
	if err != nil {
		t.Fatal(err)
	}
	if from.BalanceCents != 0 || to.BalanceCents != 12500 || from.TotalDebitCents != 10000 ||
		to.TotalCreditCents != 10000 || from.EntryCount != 10 || to.EntryCount != 10 {
		t.Fatalf("unbalanced accounts: from=%+v to=%+v", from, to)
	}
}

func TestTransferRollbackRetryAndAfterCommit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := "file:" + filepath.Join(t.TempDir(), "ledger.db")
	provider, fromID, toID, setupErr := setupDB(ctx, dsn, 100*time.Millisecond, logger)
	if setupErr != nil {
		t.Fatalf("setupDB: %v", setupErr)
	}
	defer provider.Close()
	ledgerDAO := dao.NewLedgerDAO(provider)
	ledgerRepo := repo.NewLedgerRepo(ledgerDAO)
	service := svc.NewLedgerService(provider, ledgerRepo)

	// The callback uses the same request tracker, with fresh Bun and sqlc handles.
	ctx = bdb.TrackWrites(ctx)
	req := domain.TransferRequest{
		IdempotencyKey: "TXN-RETRY",
		FromAccountID:  fromID,
		ToAccountID:    uuid.New(),
		AmountCents:    10000,
		Currency:       "USD",
	}
	callbacks := 0
	var committedID uuid.UUID
	onCommitted := func(ctx context.Context, id uuid.UUID) error {
		callbacks++
		committedID = id
		entry, err := service.GetEntry(ctx, req.IdempotencyKey)
		if err != nil {
			return fmt.Errorf("read committed entry: %w", err)
		}
		if entry.ID != id || len(entry.Lines) != 2 {
			return fmt.Errorf("unexpected committed entry: %+v", entry)
		}
		accounts := make(map[domain.Direction]uuid.UUID, len(entry.Lines))
		for _, line := range entry.Lines {
			if line.EntryID != id || line.AmountCents != req.AmountCents {
				return fmt.Errorf("unexpected journal line: %+v", line)
			}
			accounts[line.Direction] = line.AccountID
		}
		if accounts[domain.DirectionDebit] != fromID || accounts[domain.DirectionCredit] != toID {
			return fmt.Errorf("unexpected debit and credit accounts: %+v", accounts)
		}
		summary, err := service.GetAccountSummary(ctx, toID)
		if err != nil {
			return fmt.Errorf("read committed balance: %w", err)
		}
		if summary.BalanceCents != 12500 || summary.TotalCreditCents != req.AmountCents {
			return fmt.Errorf("unexpected recipient summary: %+v", summary)
		}
		return nil
	}

	if _, err := service.Transfer(ctx, req, onCommitted); !errors.Is(err, domain.ErrAccountNotFound) {
		t.Fatalf("transfer to missing account: got %v, want ErrAccountNotFound", err)
	}
	if _, err := service.GetEntry(ctx, req.IdempotencyKey); !bdb.IsNotFound(err) {
		t.Fatalf("read rolled-back entry: got %v, want not found", err)
	}
	if callbacks != 0 {
		t.Fatalf("callback ran %d times after rollback", callbacks)
	}

	// The retry spends the full opening balance and reuses the same idempotency key.
	req.ToAccountID = toID
	var entryID uuid.UUID
	err := provider.TX(ctx, func(txCtx context.Context) error {
		result, err := service.Transfer(txCtx, req, onCommitted)
		if err != nil {
			return err
		}
		if result.EntryID == uuid.Nil || result.FromBalanceCents != 0 || result.ToBalanceCents != 12500 {
			return fmt.Errorf("unexpected transfer result: %+v", result)
		}
		entryID = result.EntryID
		if callbacks != 0 {
			return fmt.Errorf("callback ran %d times before outer commit", callbacks)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retry transfer: %v", err)
	}
	if callbacks != 1 || committedID != entryID {
		t.Fatalf("after commit callbacks = %d, ID = %s; want 1 callback with ID %s", callbacks, committedID, entryID)
	}
}
