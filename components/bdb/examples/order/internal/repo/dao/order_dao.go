package dao

import (
	"context"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao/model"
	"github.com/apus-run/gala/components/bdb/examples/order/internal/repo/dao/sqlcgen"
	"github.com/apus-run/gala/components/bdb/page"
	"github.com/google/uuid"
)

type OrderDAO struct {
	db bdb.Provider
}

func NewOrderDAO(db bdb.Provider) *OrderDAO {
	return &OrderDAO{db: db}
}

func (d *OrderDAO) queries(ctx context.Context) *sqlcgen.Queries {
	return sqlcgen.New(d.db.SQL(ctx))
}

func (d *OrderDAO) InsertOrder(ctx context.Context, order *model.Order) error {
	_, err := d.db.DB(ctx).NewInsert().Model(order).Exec(ctx)
	return err
}

func (d *OrderDAO) InsertItems(ctx context.Context, items []model.OrderItem) error {
	if len(items) == 0 {
		return nil
	}
	_, err := d.db.DB(ctx).NewInsert().Model(&items).Exec(ctx)
	return err
}

func (d *OrderDAO) DeductStock(ctx context.Context, skuID uuid.UUID, quantity int32) (int64, error) {
	return d.queries(ctx).DeductSKUStock(ctx, sqlcgen.DeductSKUStockParams{
		Qty:   quantity,
		SkuID: skuID,
	})
}

func (d *OrderDAO) AddUserPoints(ctx context.Context, userID uuid.UUID, points int64) (sqlcgen.AddUserPointsAndRecalcTierRow, error) {
	return d.queries(ctx).AddUserPointsAndRecalcTier(ctx, sqlcgen.AddUserPointsAndRecalcTierParams{
		DeltaPoints: points,
		UserID:      userID,
	})
}

func (d *OrderDAO) GetOrder(ctx context.Context, id uuid.UUID) (*model.Order, error) {
	var order model.Order
	err := d.db.DB(ctx).NewSelect().
		Model(&order).
		Relation("Items").
		Where("o.id = ?", id).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return &order, nil
}

func (d *OrderDAO) ListOrders(ctx context.Context, req page.Request) (*page.Result[model.Order], error) {
	// Each call owns its scan destination. Keep filter values separate from it.
	var orders []model.Order
	q := d.db.DB(ctx).NewSelect().Model(&orders).Relation("Items")
	return page.Paginate[model.Order](ctx, q, req, page.SortWhitelist{
		Allowed: map[string]string{
			"id":         "id",
			"order_no":   "order_no",
			"created_at": "created_at",
		},
		Default: "created_at DESC, id DESC",
	})
}
