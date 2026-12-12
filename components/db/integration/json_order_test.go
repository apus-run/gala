package integration

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/jsonexpr"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
	"github.com/apus-run/gala/pkg/numeric"
	"github.com/apus-run/gala/pkg/sqljson"
)

type orderLine struct {
	SKU   string              `json:"sku"`
	Price numeric.Decimal     `json:"price"`
	Attrs sqljson.Map[string] `json:"attrs"`
}

type orderSnapshot struct {
	State string                   `json:"state"`
	Lines sqljson.Array[orderLine] `json:"lines"`
	Extra jsontext.Value           `json:",embed"`
}

type jsonOrder struct {
	ID       uint
	Tenant   string                       `gorm:"size:32;uniqueIndex:order_ref"`
	Ref      string                       `gorm:"size:32;uniqueIndex:order_ref"`
	Snapshot sqljson.Value[orderSnapshot] `gorm:"type:json;not null"`
}

type orderReceipt struct {
	OrderID uint        `gorm:"primaryKey;autoIncrement:false"`
	Body    sqljson.Raw `gorm:"type:text;not null"`
}

func TestJSONOrders(t *testing.T) {
	forEachJSONDB(t, func(t *testing.T, p db.Provider) {
		g := p.DB(t.Context())
		require.NoError(t, g.Use(store.ListSimplePlugin{}))
		require.NoError(t, g.AutoMigrate(&jsonOrder{}, &orderReceipt{}))
		defer func() { require.NoError(t, g.Migrator().DropTable(&orderReceipt{}, &jsonOrder{})) }()
		t.Run("snapshot_upgrade", func(t *testing.T) { checkSnapshotUpgrade(t, p) })
		t.Run("tenant_batch", func(t *testing.T) { checkTenantBatch(t, p) })
		t.Run("payment_replay", func(t *testing.T) { checkPaymentReplay(t, p) })
	})
}

func checkSnapshotUpgrade(t *testing.T, p db.Provider) {
	ctx := t.Context()
	orders := store.NewStore[jsonOrder](p)
	// A newer producer added shipping data unknown to this service.
	const snapshot = `{"state":"new","lines":[{"sku":"茶🍵","price":"1234567890123456.7890","attrs":{"color.name":"蓝"}}],"shipping":{"id":9007199254740993}}`
	require.NoError(t, p.DB(ctx).Exec("INSERT INTO json_orders (tenant, ref, snapshot) VALUES (?, ?, ?)", "shop", "import", snapshot).Error)
	filter := where.F("tenant", "shop", "ref", "import")
	row, err := orders.Get(ctx, filter)
	require.NoError(t, err)
	require.Len(t, row.Snapshot.V.Lines, 1)
	line := row.Snapshot.V.Lines[0]
	require.Equal(t, "1234567890123456.7890", line.Price.String())
	require.Equal(t, "蓝", line.Attrs["color.name"])
	line.Attrs["warehouse"] = "上海"
	row.Snapshot.V.Lines = append(row.Snapshot.V.Lines, orderLine{SKU: "gift"})
	require.NoError(t, orders.Update(ctx, row))

	key := "门店.备注"
	note := "O'Reilly ? \n上海"
	path := jsonexpr.At("snapshot", "lines", 0, "attrs", key)
	require.NoError(t, orders.UpdateFields(ctx, filter, map[string]any{"snapshot": path.Set(note)}))
	got, err := orders.Get(ctx, filter.C(path.Equal(note), jsonexpr.At("snapshot", "shipping", "id").Equal(int64(9007199254740993))))
	require.NoError(t, err)
	require.Len(t, got.Snapshot.V.Lines, 2)
	require.Equal(t, "gift", got.Snapshot.V.Lines[1].SKU)
	require.Equal(t, "茶🍵", got.Snapshot.V.Lines[0].SKU)
	require.Equal(t, "上海", got.Snapshot.V.Lines[0].Attrs["warehouse"])
	require.Equal(t, note, got.Snapshot.V.Lines[0].Attrs[key])
	require.Equal(t, "1234567890123456.7890", got.Snapshot.V.Lines[0].Price.String())
	var extra struct {
		Shipping struct {
			ID int64 `json:"id"`
		} `json:"shipping"`
	}
	require.NoError(t, json.Unmarshal(got.Snapshot.V.Extra, &extra))
	require.Equal(t, int64(9007199254740993), extra.Shipping.ID)
}

func checkTenantBatch(t *testing.T, p db.Provider) {
	ctx := t.Context()
	r := mustRepository[jsonOrder](t, p)
	pending := sqljson.New(orderSnapshot{State: "pending"})
	rows := []jsonOrder{
		{Tenant: "north", Ref: "A", Snapshot: pending},
		{Tenant: "south", Ref: "A", Snapshot: pending},
		{Tenant: "north", Ref: "B", Snapshot: pending},
	}
	require.NoError(t, r.CreateBatch(ctx, rows))
	state := jsonexpr.At("snapshot", "state")
	queue := r.Where("tenant", "north").WhereExpr(state.Equal("pending")).OrderByAsc("id")
	first := queue.Limit(1)
	selected, err := first.Find(ctx)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, rows[0].ID, selected[0].ID)
	require.NoError(t, first.Update(ctx, map[string]any{"snapshot": state.Set("processing")}))
	for i, want := range []string{"processing", "pending", "pending"} {
		got, err := r.FindByID(ctx, rows[i].ID)
		require.NoError(t, err)
		require.Equal(t, want, got.Snapshot.V.State)
	}
}

func checkPaymentReplay(t *testing.T, p db.Provider) {
	ctx := t.Context()
	orders := store.NewStore[jsonOrder](p)
	receipts := store.NewStore[orderReceipt](p)
	row := jsonOrder{Tenant: "pay", Ref: "P1", Snapshot: sqljson.New(orderSnapshot{State: "pending"})}
	require.NoError(t, orders.Create(ctx, &row))
	state := jsonexpr.At("snapshot", "state")
	// Only the transaction that transitions the order may persist a receipt.
	apply := func(body sqljson.Raw) (bool, error) {
		var applied bool
		err := p.TX(ctx, func(txCtx context.Context) error {
			tx := p.DB(txCtx).Model(&jsonOrder{}).Where("id = ?", row.ID).
				Where(state.Equal("pending")).Update("snapshot", state.Set("paid"))
			if tx.Error != nil || tx.RowsAffected == 0 {
				return tx.Error
			}
			applied = true
			return receipts.Create(txCtx, &orderReceipt{OrderID: row.ID, Body: body})
		})
		return applied && err == nil, err
	}
	applied, err := apply(sqljson.Raw(`{"broken":`))
	var failure *sqljson.Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "encode", failure.Op)
	require.ErrorContains(t, failure.Err, "invalid JSON document")
	require.NotContains(t, err.Error(), "0x7b, 0x22")
	require.False(t, applied)
	pending, err := orders.Exists(ctx, where.F("id", row.ID).C(state.Equal("pending")))
	require.NoError(t, err)
	require.True(t, pending)

	// Store the original bytes in TEXT so the provider's signature can be checked again.
	body := sqljson.Raw(`{ "event": "paid", "data": "` + strings.Repeat("x", 32<<10) + "\" }\n")
	const workers = 8
	type result struct {
		applied bool
		err     error
	}
	start := make(chan struct{})
	done := make(chan result, workers)
	for range workers {
		go func() {
			<-start
			ok, err := apply(body)
			done <- result{ok, err}
		}()
	}
	close(start)
	winners := 0
	for range workers {
		result := <-done
		if result.err != nil {
			t.Error(result.err)
		}
		if result.applied {
			winners++
		}
	}
	require.Equal(t, 1, winners)
	stored, err := receipts.Sole(ctx, where.F("order_id", row.ID))
	require.NoError(t, err)
	require.Equal(t, body, stored.Body)
	paid, err := orders.Get(ctx, where.F("id", row.ID))
	require.NoError(t, err)
	require.Equal(t, "paid", paid.Snapshot.V.State)
}
