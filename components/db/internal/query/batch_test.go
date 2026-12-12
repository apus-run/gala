package query_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/dbtest"
	"github.com/apus-run/gala/components/db/internal/query"
)

func batchProvider(t *testing.T) db.Provider {
	t.Helper()
	p, err := db.NewDB(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	require.NoError(t, p.DB(t.Context()).AutoMigrate(&dialectRow{}))
	return p
}

func TestCreateBatchBoundaries(t *testing.T) {
	for _, size := range []int{1, 100, 101, 205} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			p := batchProvider(t)
			ctx := t.Context()
			rows := make([]dialectRow, size)
			for i := range rows {
				rows[i].Name = fmt.Sprintf("invoice-%d", i)
			}
			require.NoError(t, query.CreateBatch(ctx, p, p.DB(ctx), rows))
			var stored []dialectRow
			require.NoError(t, p.DB(ctx).Order("id").Find(&stored).Error)
			require.Len(t, stored, size)
			for i, row := range stored {
				require.NotZero(t, rows[i].ID)
				require.Equal(t, rows[i], row)
			}
		})
	}
}

func TestCreateBatchLateFailureRollsBackOnlyBatch(t *testing.T) {
	p := batchProvider(t)
	ctx := t.Context()
	require.NoError(t, p.TX(ctx, func(tx context.Context) error {
		session := p.DB(tx)
		require.NoError(t, session.Create(&dialectRow{ID: 500, Name: "outer"}).Error)
		rows := make([]*dialectRow, 101)
		for i := range rows {
			rows[i] = &dialectRow{ID: i + 1, Name: "batch"}
		}
		rows[100].ID = 500
		require.ErrorIs(t, query.CreateBatch(tx, p, session, rows), gorm.ErrDuplicatedKey)
		return session.Create(&dialectRow{ID: 501, Name: "after"}).Error
	}))
	var names []string
	require.NoError(t, p.DB(ctx).Model(&dialectRow{}).Order("id").Pluck("name", &names).Error)
	require.Equal(t, []string{"outer", "after"}, names)
}

func TestPatchExistingChecksPhysicalRowsOnWriter(t *testing.T) {
	ctx := t.Context()
	p := dbtest.SplitProvider(t)
	missing := errors.New("item not found")
	keyed := func(id int) *gorm.DB { return query.ByID(p.DB(ctx), &dbtest.TxItem{}, gorm.ErrInvalidData, id) }
	// Empty struct patches change no columns. Only the writer has the second row.
	require.NoError(t, p.DB(ctx).Create(&dbtest.TxItem{ID: 2, Name: "new"}).Error)
	require.NoError(t, query.PatchExisting(keyed(2), &dbtest.TxItem{}, missing))
	require.ErrorIs(t, query.PatchExisting(keyed(3), &dbtest.TxItem{}, missing), missing)
	require.NoError(t, query.PatchExisting(keyed(1), &dbtest.TxItem{Name: "applied"}, missing))
	dbtest.AssertRoute(t, ctx, p, "applied", db.WithMaster())
	dbtest.AssertRoute(t, ctx, p, "replica")

	for _, tc := range []struct {
		id   int
		want bool
	}{{1, true}, {3, false}} {
		exists, err := query.KeyExists[dbtest.TxItem](keyed(tc.id).Group("name").Having("COUNT(*) >= ?", 1))
		require.NoError(t, err)
		require.Equal(t, tc.want, exists)
	}
	failure := errors.New("writer unavailable")
	root, _ := db.Unwrap(p)
	require.NoError(t, root.Callback().Query().Before("gorm:query").Register("test:refuse_probe", func(tx *gorm.DB) { tx.AddError(failure) }))
	require.ErrorIs(t, query.PatchExisting(keyed(2), &dbtest.TxItem{}, missing), failure)
}

func TestInvalidKeyAndPatch(t *testing.T) {
	type composite struct {
		Tenant int `gorm:"primaryKey"`
		Number int `gorm:"primaryKey"`
	}
	p := batchProvider(t)
	g := p.DB(t.Context())
	invalid := errors.New("invalid scalar ID")
	bad := query.ByID(g, &composite{}, invalid, 1)
	require.ErrorIs(t, bad.Error, invalid)
	require.ErrorIs(t, query.PatchExisting(bad, &composite{}, gorm.ErrRecordNotFound), invalid)
	row := query.ByID(g, &dialectRow{}, invalid, 1)
	require.ErrorIs(t, query.PatchExisting[dialectRow](row, nil, gorm.ErrRecordNotFound), gorm.ErrInvalidValue)
	var absent *dialectRow
	require.ErrorIs(t, query.PatchExisting(row, &absent, gorm.ErrRecordNotFound), gorm.ErrInvalidValue)
}
