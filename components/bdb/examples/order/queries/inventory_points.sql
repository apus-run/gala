-- name: DeductSKUStock :execrows
UPDATE sku_inventory
SET stock = stock - ?,
    updated_at = CURRENT_TIMESTAMP
WHERE sku_id = ?
  AND stock >= ?;

-- name: AddUserPointsAndRecalcTier :one
UPDATE user_accounts
SET points = points + ?,
    tier = CASE
        WHEN points + ? >= 10000 THEN 'platinum'
        WHEN points + ? >= 3000  THEN 'gold'
        ELSE tier
    END,
    updated_at = CURRENT_TIMESTAMP
WHERE user_id = ?
RETURNING user_id, points, tier;
