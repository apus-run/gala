package model

import (
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type JournalEntry struct {
	bun.BaseModel `bun:"table:journal_entries,alias:je"`

	ID             uuid.UUID `bun:"id,pk"`
	IdempotencyKey string    `bun:"idempotency_key,notnull,unique"`
	Currency       string    `bun:"currency,notnull"`
	Memo           string    `bun:"memo,notnull"`
	CreatedAt      time.Time `bun:"created_at,notnull"`

	Lines []*JournalLine `bun:"rel:has-many,join:id=entry_id"`
}

type JournalLine struct {
	bun.BaseModel `bun:"table:journal_lines,alias:jl"`

	ID          uuid.UUID `bun:"id,pk"`
	EntryID     uuid.UUID `bun:"entry_id,notnull"`
	AccountID   uuid.UUID `bun:"account_id,notnull"`
	Direction   string    `bun:"direction,notnull"`
	AmountCents int64     `bun:"amount_cents,notnull"`
}
