package repo

import (
	"context"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/domain"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao/model"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

type OrderRepo struct {
	dao *dao.OrderDAO
}

func NewOrderRepo(store *dao.OrderDAO) *OrderRepo {
	return &OrderRepo{dao: store}
}

func (r *OrderRepo) CreateOrder(ctx context.Context, order *domain.Order) error {
	err := r.dao.InsertOrder(ctx, &model.Order{
		ID:          order.ID,
		OrderNo:     order.OrderNo,
		UserID:      order.UserID,
		TotalAmount: order.TotalAmount,
		Meta:        order.Meta,
		CreatedAt:   order.CreatedAt,
	})
	if bdb.IsDuplicateKey(err) {
		return domain.ErrDuplicateOrder
	}
	if err != nil {
		return err
	}

	items := make([]model.OrderItem, 0, len(order.Items))
	for _, item := range order.Items {
		items = append(items, model.OrderItem{
			ID:        item.ID,
			OrderID:   order.ID,
			SKUID:     item.SKUID,
			Quantity:  item.Quantity,
			UnitPrice: item.UnitPrice,
		})
	}
	return r.dao.InsertItems(ctx, items)
}

func (r *OrderRepo) DeductStock(ctx context.Context, skuID uuid.UUID, quantity int32) error {
	affected, err := r.dao.DeductStock(ctx, skuID, quantity)
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.ErrInsufficientStock
	}
	return nil
}

func (r *OrderRepo) AddUserPoints(ctx context.Context, userID uuid.UUID, points int64) (domain.AccountSummary, error) {
	row, err := r.dao.AddUserPoints(ctx, userID, points)
	if bdb.IsNotFound(err) {
		return domain.AccountSummary{}, domain.ErrUserNotFound
	}
	if err != nil {
		return domain.AccountSummary{}, err
	}
	return domain.AccountSummary{UserID: row.UserID, Points: row.Points, Tier: row.Tier}, nil
}

func (r *OrderRepo) GetOrder(ctx context.Context, id uuid.UUID) (*domain.Order, error) {
	row, err := r.dao.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	order := toOrder(*row)
	return &order, nil
}

func (r *OrderRepo) ListOrders(ctx context.Context, req page.Request) (*page.Result[domain.Order], error) {
	result, err := r.dao.ListOrders(ctx, req)
	if err != nil {
		return nil, err
	}
	return result.Map(toOrder), nil
}

func toOrder(row model.Order) domain.Order {
	order := domain.Order{
		ID:          row.ID,
		OrderNo:     row.OrderNo,
		UserID:      row.UserID,
		TotalAmount: row.TotalAmount,
		Meta:        row.Meta,
		CreatedAt:   row.CreatedAt,
	}
	for _, item := range row.Items {
		order.Items = append(order.Items, domain.OrderItem{
			ID:        item.ID,
			OrderID:   item.OrderID,
			SKUID:     item.SKUID,
			Quantity:  item.Quantity,
			UnitPrice: item.UnitPrice,
		})
	}
	return order
}
