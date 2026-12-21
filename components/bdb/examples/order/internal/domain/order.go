package domain

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

var (
	ErrEmptyOrder        = errors.New("order: at least one item is required")
	ErrInvalidQuantity   = errors.New("order: quantity must be positive")
	ErrDuplicateOrder    = errors.New("order: duplicate order number")
	ErrInsufficientStock = errors.New("order: insufficient sku stock")
	ErrUserNotFound      = errors.New("order: user account not found")
)

type Order struct {
	ID          uuid.UUID
	OrderNo     string
	UserID      uuid.UUID
	TotalAmount string
	Meta        json.RawMessage
	CreatedAt   time.Time
	Items       []OrderItem
}

type OrderItem struct {
	ID        uuid.UUID
	OrderID   uuid.UUID
	SKUID     uuid.UUID
	Quantity  int32
	UnitPrice string
}

type AccountSummary struct {
	UserID uuid.UUID
	Points int64
	Tier   string
}
