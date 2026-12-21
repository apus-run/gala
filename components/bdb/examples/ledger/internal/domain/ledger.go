package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

var (
	ErrMissingIdempotencyKey = errors.New("ledger: idempotency key is required")
	ErrDuplicateTransfer     = errors.New("ledger: duplicate idempotency key")
	ErrInsufficientBalance   = errors.New("ledger: insufficient account balance")
	ErrAccountNotFound       = errors.New("ledger: account not found")
	ErrSameAccount           = errors.New("ledger: source and destination accounts must differ")
	ErrInvalidAmount         = errors.New("ledger: amount must be positive")
)

type Direction string

const (
	DirectionDebit  Direction = "debit"
	DirectionCredit Direction = "credit"
)

type TransferRequest struct {
	IdempotencyKey string
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	AmountCents    int64
	Currency       string
	Memo           string
}

type JournalEntry struct {
	ID             uuid.UUID
	IdempotencyKey string
	Currency       string
	Memo           string
	CreatedAt      time.Time
	Lines          []JournalLine
}

type JournalLine struct {
	ID          uuid.UUID
	EntryID     uuid.UUID
	AccountID   uuid.UUID
	Direction   Direction
	AmountCents int64
}

type TransferResult struct {
	EntryID          uuid.UUID
	FromBalanceCents int64
	ToBalanceCents   int64
}

type AccountSummary struct {
	AccountID        uuid.UUID
	Currency         string
	BalanceCents     int64
	TotalDebitCents  int64
	TotalCreditCents int64
	EntryCount       int64
}
