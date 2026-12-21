package svc

import (
	"context"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

//nolint:tagliatelle // Keep the public snake_case response fields.
type CreateOrderResult struct {
	OrderID   uuid.UUID `json:"order_id"`
	NewPoints int64     `json:"new_points"`
	NewTier   string    `json:"new_tier"`
}

type OrderService struct {
	provider bdb.Provider
	repo     *repo.OrderRepo
}

func NewOrderService(provider bdb.Provider, repository *repo.OrderRepo) *OrderService {
	return &OrderService{provider: provider, repo: repository}
}

func (s *OrderService) CreateOrder(
	ctx context.Context,
	order *domain.Order,
	rewardPoints int64,
	onCommitted func(context.Context, uuid.UUID) error,
) (CreateOrderResult, error) {
	if order == nil || len(order.Items) == 0 {
		return CreateOrderResult{}, domain.ErrEmptyOrder
	}
	for _, item := range order.Items {
		if item.Quantity <= 0 {
			return CreateOrderResult{}, domain.ErrInvalidQuantity
		}
	}

	return bdb.TxValue(ctx, s.provider, func(txCtx context.Context) (CreateOrderResult, error) {
		if err := s.repo.CreateOrder(txCtx, order); err != nil {
			return CreateOrderResult{}, err
		}
		for _, item := range order.Items {
			if err := s.repo.DeductStock(txCtx, item.SKUID, item.Quantity); err != nil {
				return CreateOrderResult{}, err
			}
		}
		account, err := s.repo.AddUserPoints(txCtx, order.UserID, rewardPoints)
		if err != nil {
			return CreateOrderResult{}, err
		}

		result := CreateOrderResult{OrderID: order.ID, NewPoints: account.Points, NewTier: account.Tier}
		if onCommitted != nil {
			if err := bdb.AfterCommit(txCtx, func(outCtx context.Context) error {
				return onCommitted(outCtx, result.OrderID)
			}); err != nil {
				return CreateOrderResult{}, err
			}
		}
		return result, nil
	})
}

func (s *OrderService) GetOrder(ctx context.Context, id uuid.UUID) (*domain.Order, error) {
	return s.repo.GetOrder(ctx, id)
}

func (s *OrderService) ListOrders(ctx context.Context, req page.Request) (*page.Result[domain.Order], error) {
	return s.repo.ListOrders(ctx, req)
}
