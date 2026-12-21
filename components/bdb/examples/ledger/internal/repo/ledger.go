package repo

import (
	"context"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao/model"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

type LedgerRepo struct {
	dao *dao.LedgerDAO
}

func NewLedgerRepo(store *dao.LedgerDAO) *LedgerRepo {
	return &LedgerRepo{dao: store}
}

func (r *LedgerRepo) CreateEntry(ctx context.Context, entry *domain.JournalEntry) error {
	err := r.dao.InsertEntry(ctx, &model.JournalEntry{
		ID:             entry.ID,
		IdempotencyKey: entry.IdempotencyKey,
		Currency:       entry.Currency,
		Memo:           entry.Memo,
		CreatedAt:      entry.CreatedAt,
	})
	if bdb.IsDuplicateKey(err) {
		return domain.ErrDuplicateTransfer
	}
	return err
}

func (r *LedgerRepo) AddLines(ctx context.Context, lines []domain.JournalLine) error {
	items := make([]model.JournalLine, 0, len(lines))
	for _, line := range lines {
		items = append(items, model.JournalLine{
			ID:          line.ID,
			EntryID:     line.EntryID,
			AccountID:   line.AccountID,
			Direction:   string(line.Direction),
			AmountCents: line.AmountCents,
		})
	}
	return r.dao.InsertLines(ctx, items)
}

func (r *LedgerRepo) DebitAccount(ctx context.Context, accountID uuid.UUID, currency string, amountCents int64) (int64, error) {
	balance, err := r.dao.DebitAccount(ctx, accountID, currency, amountCents)
	if !bdb.IsNotFound(err) {
		return balance, err
	}

	exists, err := r.dao.AccountExists(ctx, accountID, currency)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, domain.ErrAccountNotFound
	}
	return 0, domain.ErrInsufficientBalance
}

func (r *LedgerRepo) CreditAccount(ctx context.Context, accountID uuid.UUID, currency string, amountCents int64) (int64, error) {
	balance, err := r.dao.CreditAccount(ctx, accountID, currency, amountCents)
	if bdb.IsNotFound(err) {
		return 0, domain.ErrAccountNotFound
	}
	return balance, err
}

func (r *LedgerRepo) GetAccountSummary(ctx context.Context, accountID uuid.UUID) (domain.AccountSummary, error) {
	row, err := r.dao.GetAccountSummary(ctx, accountID)
	if bdb.IsNotFound(err) {
		return domain.AccountSummary{}, domain.ErrAccountNotFound
	}
	if err != nil {
		return domain.AccountSummary{}, err
	}
	return domain.AccountSummary(row), nil
}

func (r *LedgerRepo) GetEntry(ctx context.Context, key string) (*domain.JournalEntry, error) {
	row, err := r.dao.GetEntry(ctx, key)
	if err != nil {
		return nil, err
	}
	entry := toEntry(*row)
	return &entry, nil
}

func (r *LedgerRepo) ListEntries(ctx context.Context, req page.Request) (*page.Result[domain.JournalEntry], error) {
	result, err := r.dao.ListEntries(ctx, req)
	if err != nil {
		return nil, err
	}
	return result.Map(toEntry), nil
}

func toEntry(row model.JournalEntry) domain.JournalEntry {
	entry := domain.JournalEntry{
		ID:             row.ID,
		IdempotencyKey: row.IdempotencyKey,
		Currency:       row.Currency,
		Memo:           row.Memo,
		CreatedAt:      row.CreatedAt,
	}
	for _, line := range row.Lines {
		entry.Lines = append(entry.Lines, domain.JournalLine{
			ID:          line.ID,
			EntryID:     line.EntryID,
			AccountID:   line.AccountID,
			Direction:   domain.Direction(line.Direction),
			AmountCents: line.AmountCents,
		})
	}
	return entry
}
