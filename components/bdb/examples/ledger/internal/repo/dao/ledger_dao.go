package dao

import (
	"context"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao/model"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo/dao/sqlcgen"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

type LedgerDAO struct {
	db bdb.Provider
}

func NewLedgerDAO(db bdb.Provider) *LedgerDAO {
	return &LedgerDAO{db: db}
}

func (d *LedgerDAO) queries(ctx context.Context, opts ...bdb.Option) *sqlcgen.Queries {
	return sqlcgen.New(d.db.SQL(ctx, opts...))
}

func (d *LedgerDAO) InsertEntry(ctx context.Context, entry *model.JournalEntry) error {
	_, err := d.db.DB(ctx).NewInsert().Model(entry).Exec(ctx)
	return err
}

func (d *LedgerDAO) InsertLines(ctx context.Context, lines []model.JournalLine) error {
	_, err := d.db.DB(ctx).NewInsert().Model(&lines).Exec(ctx)
	return err
}

func (d *LedgerDAO) DebitAccount(ctx context.Context, accountID uuid.UUID, currency string, amountCents int64) (int64, error) {
	return d.queries(ctx).DebitAccount(ctx, sqlcgen.DebitAccountParams{
		AccountID:   accountID,
		Currency:    currency,
		AmountCents: amountCents,
	})
}

func (d *LedgerDAO) CreditAccount(ctx context.Context, accountID uuid.UUID, currency string, amountCents int64) (int64, error) {
	return d.queries(ctx).CreditAccount(ctx, sqlcgen.CreditAccountParams{
		AccountID:   accountID,
		Currency:    currency,
		AmountCents: amountCents,
	})
}

func (d *LedgerDAO) AccountExists(ctx context.Context, accountID uuid.UUID, currency string) (bool, error) {
	return d.db.DB(ctx).NewSelect().
		Table("accounts").
		Where("account_id = ?", accountID).
		Where("currency = ?", currency).
		Exists(ctx)
}

func (d *LedgerDAO) GetAccountSummary(ctx context.Context, accountID uuid.UUID) (sqlcgen.GetAccountSummaryRow, error) {
	return d.queries(ctx, bdb.WithReplica()).GetAccountSummary(ctx, accountID)
}

func (d *LedgerDAO) GetEntry(ctx context.Context, key string) (*model.JournalEntry, error) {
	var entry model.JournalEntry
	err := d.db.DB(ctx, bdb.WithReplica()).NewSelect().
		Model(&entry).
		Relation("Lines").
		Where("je.idempotency_key = ?", key).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

func (d *LedgerDAO) ListEntries(ctx context.Context, req page.Request) (*page.Result[model.JournalEntry], error) {
	var entries []model.JournalEntry
	q := d.db.DB(ctx, bdb.WithReplica()).NewSelect().Model(&entries).Relation("Lines")
	return page.Paginate[model.JournalEntry](ctx, q, req, page.SortWhitelist{
		Allowed: map[string]string{
			"id":              "id",
			"idempotency_key": "idempotency_key",
			"created_at":      "created_at",
		},
		Default: "created_at DESC, id DESC",
	})
}
