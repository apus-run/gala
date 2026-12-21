CREATE TABLE accounts (
    account_id    TEXT PRIMARY KEY,
    owner_name    TEXT NOT NULL,
    currency      TEXT NOT NULL,
    balance_cents INTEGER NOT NULL CHECK (balance_cents >= 0),
    version       INTEGER NOT NULL DEFAULT 1,
    updated_at    DATETIME NOT NULL
);

CREATE TABLE journal_entries (
    id              TEXT PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE,
    currency        TEXT NOT NULL,
    memo            TEXT NOT NULL,
    created_at      DATETIME NOT NULL
);

CREATE TABLE journal_lines (
    id           TEXT PRIMARY KEY,
    entry_id     TEXT NOT NULL REFERENCES journal_entries(id),
    account_id   TEXT NOT NULL REFERENCES accounts(account_id),
    direction    TEXT NOT NULL CHECK (direction IN ('debit', 'credit')),
    amount_cents INTEGER NOT NULL CHECK (amount_cents > 0)
);

CREATE INDEX idx_journal_lines_account ON journal_lines(account_id);
CREATE INDEX idx_journal_lines_entry ON journal_lines(entry_id);
