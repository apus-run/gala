-- name: DebitAccount :one
-- 原子防透支扣款：仅当余额充足且币种一致时扣减，并返回最新余额。
UPDATE accounts
SET balance_cents = balance_cents - ?,
    version       = version + 1,
    updated_at    = CURRENT_TIMESTAMP
WHERE account_id = ?
  AND currency = ?
  AND balance_cents >= ?
RETURNING balance_cents;

-- name: CreditAccount :one
-- 原子入账并返回最新余额。
UPDATE accounts
SET balance_cents = balance_cents + ?,
    version       = version + 1,
    updated_at    = CURRENT_TIMESTAMP
WHERE account_id = ?
  AND currency = ?
RETURNING balance_cents;

-- name: GetAccountSummary :one
-- 多表聚合对账报表：汇总账户当前余额、借贷发生额与流水笔数。
SELECT
    a.account_id,
    a.currency,
    a.balance_cents,
    COALESCE(SUM(CASE WHEN jl.direction = 'debit'  THEN jl.amount_cents ELSE 0 END), 0) AS total_debit_cents,
    COALESCE(SUM(CASE WHEN jl.direction = 'credit' THEN jl.amount_cents ELSE 0 END), 0) AS total_credit_cents,
    COUNT(jl.id) AS entry_count
FROM accounts a
LEFT JOIN journal_lines jl ON jl.account_id = a.account_id
WHERE a.account_id = ?
GROUP BY a.account_id, a.currency, a.balance_cents;
