package svc

import (
	"context"
	"strings"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/ledger/internal/repo"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

type LedgerService struct {
	provider bdb.Provider
	repo     *repo.LedgerRepo
}

func NewLedgerService(provider bdb.Provider, repository *repo.LedgerRepo) *LedgerService {
	return &LedgerService{provider: provider, repo: repository}
}

func (s *LedgerService) Transfer(
	ctx context.Context,
	req domain.TransferRequest,
	onCommitted func(context.Context, uuid.UUID) error,
) (domain.TransferResult, error) {
	if req.AmountCents <= 0 {
		return domain.TransferResult{}, domain.ErrInvalidAmount
	}
	if req.FromAccountID == req.ToAccountID {
		return domain.TransferResult{}, domain.ErrSameAccount
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return domain.TransferResult{}, domain.ErrMissingIdempotencyKey
	}

	return bdb.TxValue(ctx, s.provider, func(txCtx context.Context) (domain.TransferResult, error) {
		entryID := uuid.New()
		if err := s.repo.CreateEntry(txCtx, &domain.JournalEntry{
			ID:             entryID,
			IdempotencyKey: req.IdempotencyKey,
			Currency:       req.Currency,
			Memo:           req.Memo,
			CreatedAt:      time.Now().UTC(),
		}); err != nil {
			return domain.TransferResult{}, err
		}

		fromBalance, err := s.repo.DebitAccount(txCtx, req.FromAccountID, req.Currency, req.AmountCents)
		if err != nil {
			return domain.TransferResult{}, err
		}
		toBalance, err := s.repo.CreditAccount(txCtx, req.ToAccountID, req.Currency, req.AmountCents)
		if err != nil {
			return domain.TransferResult{}, err
		}
		if err := s.repo.AddLines(txCtx, []domain.JournalLine{
			{
				ID:          uuid.New(),
				EntryID:     entryID,
				AccountID:   req.FromAccountID,
				Direction:   domain.DirectionDebit,
				AmountCents: req.AmountCents,
			},
			{
				ID:          uuid.New(),
				EntryID:     entryID,
				AccountID:   req.ToAccountID,
				Direction:   domain.DirectionCredit,
				AmountCents: req.AmountCents,
			},
		}); err != nil {
			return domain.TransferResult{}, err
		}

		if onCommitted != nil {
			if err := bdb.AfterCommit(txCtx, func(outCtx context.Context) error {
				return onCommitted(outCtx, entryID)
			}); err != nil {
				return domain.TransferResult{}, err
			}
		}
		return domain.TransferResult{
			EntryID:          entryID,
			FromBalanceCents: fromBalance,
			ToBalanceCents:   toBalance,
		}, nil
	})
}

func (s *LedgerService) GetEntry(ctx context.Context, key string) (*domain.JournalEntry, error) {
	return s.repo.GetEntry(ctx, key)
}

func (s *LedgerService) ListEntries(ctx context.Context, req page.Request) (*page.Result[domain.JournalEntry], error) {
	return s.repo.ListEntries(ctx, req)
}

func (s *LedgerService) GetAccountSummary(ctx context.Context, accountID uuid.UUID) (domain.AccountSummary, error) {
	return s.repo.GetAccountSummary(ctx, accountID)
}
