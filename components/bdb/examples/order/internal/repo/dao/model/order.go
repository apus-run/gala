package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type Order struct {
	bun.BaseModel `bun:"table:orders,alias:o"`

	ID          uuid.UUID       `bun:"id,pk"`
	OrderNo     string          `bun:"order_no,notnull,unique"`
	UserID      uuid.UUID       `bun:"user_id,notnull"`
	TotalAmount string          `bun:"total_amount,notnull"`
	Meta        json.RawMessage `bun:"meta"`
	CreatedAt   time.Time       `bun:"created_at,notnull"`

	Items []*OrderItem `bun:"rel:has-many,join:id=order_id"`
}

type OrderItem struct {
	bun.BaseModel `bun:"table:order_items,alias:oi"`

	ID        uuid.UUID `bun:"id,pk"`
	OrderID   uuid.UUID `bun:"order_id,notnull"`
	SKUID     uuid.UUID `bun:"sku_id,notnull"`
	Quantity  int32     `bun:"quantity,notnull"`
	UnitPrice string    `bun:"unit_price,notnull"`
}
