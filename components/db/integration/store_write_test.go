package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/page"
	"github.com/apus-run/gala/components/db/store"
	"github.com/apus-run/gala/components/db/where"
)

func TestStoreWritesAndRepositoryPagination(t *testing.T) {
	forEach(t, func(t *testing.T, p db.Provider, _ backend) {
		ctx := t.Context()
		s := store.NewStore[Account](p)
		r := mustRepository[Account](t, p)
		rows := []Account{{Name: "first", Balance: 10}, {Name: "second", Balance: 20}, {Name: "third", Balance: 30}}
		require.NoError(t, s.CreateBatch(ctx, rows))

		// A unique-key failure in the second insert batch must roll back the first 100 rows.
		duplicates := make([]Account, 101)
		for i := range duplicates {
			duplicates[i].Name = fmt.Sprintf("batch-%03d", i)
		}
		duplicates[100].Name = "first"
		require.ErrorIs(t, s.CreateBatch(ctx, duplicates), gorm.ErrDuplicatedKey)

		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			err := s.PatchBatchByID(txCtx, []store.Patch[Account]{
				{ID: rows[0].ID, Values: Account{Balance: 99}},
				{ID: rows[2].ID + 1, Values: Account{Balance: 1}},
			})
			require.ErrorIs(t, err, gorm.ErrRecordNotFound)
			return s.UpdateFields(txCtx, where.F("id", rows[1].ID), map[string]any{"balance": 0})
		}))
		first, err := r.FindByID(ctx, rows[0].ID)
		require.NoError(t, err)
		require.Equal(t, 10, first.Balance)

		params := page.Params{Page: 2, Size: 1}
		cols, err := (where.Sortable{"id": "id"}).Parse("id")
		require.NoError(t, err)
		total, selected, err := s.List(ctx, where.P(params.Page, params.Size).S(cols...))
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, selected, 1)
		require.Equal(t, rows[1].ID, selected[0].ID)
		require.Zero(t, selected[0].Balance)

		meta, legacy, err := r.OrderBy("id", "asc").Paginate(params.Page, params.Size).Execute(ctx)
		require.NoError(t, err)
		require.Equal(t, page.NewMeta(params, total), *meta)
		require.Equal(t, []Account{*selected[0]}, legacy)
	})
}
