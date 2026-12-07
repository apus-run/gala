package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/internal/dbtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pluckNames(t *testing.T, p db.Provider, ctx context.Context) []string {
	t.Helper()
	var names []string
	require.NoError(t, p.DB(ctx).Order("id").Model(&dbtest.TxItem{}).Pluck("name", &names).Error)
	return names
}

func TestTrackWrites_StickyMasterAfterWrite(t *testing.T) {
	p := dbtest.SplitProvider(t)

	// Request 1: before any write, reads hit replica.
	reqCtx := db.TrackWrites(t.Context())
	require.Equal(t, []string{"replica"}, pluckNames(t, p, reqCtx))

	// Write via Create -> subsequent reads in the same request automatically hit primary.
	require.NoError(t, p.DB(reqCtx).Create(&dbtest.TxItem{Name: "written"}).Error)
	require.Equal(t, []string{"primary", "written"}, pluckNames(t, p, reqCtx))

	// A separate request without writes still reads from replica.
	otherCtx := db.TrackWrites(t.Context())
	require.Equal(t, []string{"replica"}, pluckNames(t, p, otherCtx))
}

func TestTrackWrites_IsolatedPerProvider(t *testing.T) {
	p1 := dbtest.SplitProvider(t)
	p2 := dbtest.SplitProvider(t)

	ctx := db.TrackWrites(t.Context())
	require.NoError(t, p1.DB(ctx).Create(&dbtest.TxItem{Name: "p1-write"}).Error)

	// p1 sticks to primary, while p2 still reads from its replica.
	require.Equal(t, []string{"primary", "p1-write"}, pluckNames(t, p1, ctx))
	require.Equal(t, []string{"replica"}, pluckNames(t, p2, ctx))
}

func TestTrackWrites_TXCommitVsRollback(t *testing.T) {
	p := dbtest.SplitProvider(t, &gorm.Config{DisableNestedTransaction: true})

	// Rolled-back TX must NOT stick subsequent reads to primary.
	ctx := db.TrackWrites(t.Context())
	err := p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&dbtest.TxItem{Name: "rolled-back"}).Error)
		return errors.New("rollback")
	})
	require.Error(t, err)
	require.Equal(t, []string{"replica"}, pluckNames(t, p, ctx))

	// Read-only TX (including a rolled-back write savepoint) must NOT stick subsequent reads to primary.
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		var count int64
		require.NoError(t, p.DB(txCtx).Model(&dbtest.TxItem{}).Count(&count).Error)
		rollback := errors.New("rollback savepoint")
		err := p.TX(txCtx, func(innerCtx context.Context) error {
			require.NoError(t, p.DB(innerCtx).Create(&dbtest.TxItem{Name: "savepoint-rolled-back"}).Error)
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		return nil
	}))
	require.Equal(t, []string{"replica"}, pluckNames(t, p, ctx))

	// Committed TX with an actual write sticks subsequent reads to primary.
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, db.AfterCommit(txCtx, func(ctx context.Context) error {
			dbtest.AssertRoute(t, ctx, p, "primary")
			return nil
		}))
		return p.TX(txCtx, func(inner context.Context) error {
			return p.DB(inner).Create(&dbtest.TxItem{Name: "committed"}).Error
		})
	}))
	require.Equal(t, []string{"primary", "committed"}, pluckNames(t, p, ctx))
}

func TestTrackWrites_RawSQL(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := db.TrackWrites(t.Context())

	// Raw SELECT does not mark write.
	var count int64
	require.NoError(t, p.DB(ctx).Raw("SELECT COUNT(*) FROM tx_items").Scan(&count).Error)
	require.Equal(t, []string{"replica"}, pluckNames(t, p, ctx))

	// Raw INSERT marks write -> subsequent reads hit primary.
	require.NoError(t, p.DB(ctx).Exec("INSERT INTO tx_items (name) VALUES (?)", "raw-insert").Error)
	require.Equal(t, []string{"primary", "raw-insert"}, pluckNames(t, p, ctx))
}

func TestReadFromWriter(t *testing.T) {
	p1 := dbtest.SplitProvider(t)
	p2 := dbtest.SplitProvider(t)

	ctx := db.ReadFromWriter(t.Context())
	require.Equal(t, []string{"primary"}, pluckNames(t, p1, ctx))
	require.Equal(t, []string{"primary"}, pluckNames(t, p2, ctx))
}

func TestTrackWrites_ReusedSession(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := db.TrackWrites(t.Context())
	g := p.DB(ctx)
	require.NoError(t, g.Create(&dbtest.TxItem{Name: "created"}).Error)
	var row dbtest.TxItem
	require.NoError(t, g.First(&row, 1).Error)
	require.Equal(t, "primary", row.Name)
	row, err := gorm.G[dbtest.TxItem](g).Where("id = ?", 1).First(ctx)
	require.NoError(t, err)
	require.Equal(t, "primary", row.Name)
	dbtest.AssertRoute(t, db.TrackWrites(ctx), p, "primary")
}

func TestTrackWrites_RawReturning(t *testing.T) {
	p := dbtest.SplitProvider(t)
	for _, read := range []func(*gorm.DB, *int64) *gorm.DB{
		func(q *gorm.DB, id *int64) *gorm.DB { return q.Scan(id) },
		func(q *gorm.DB, id *int64) *gorm.DB { return q.Find(id) },
	} {
		ctx := db.TrackWrites(t.Context())
		var id int64
		require.NoError(t, read(p.DB(ctx).Raw("INSERT INTO tx_items(name) VALUES (?) RETURNING id", "raw"), &id).Error)
		require.Positive(t, id)
		dbtest.AssertRoute(t, ctx, p, "primary")
	}
}

func TestTrackWrites_SkipsUncommittedWrites(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := db.TrackWrites(t.Context())
	require.NoError(t, p.DB(ctx).Session(&gorm.Session{DryRun: true}).Create(&dbtest.TxItem{}).Error)
	dbtest.AssertRoute(t, ctx, p, "replica")
	require.Error(t, p.DB(ctx).Create(&dbtest.TxItem{ID: 1}).Error)
	dbtest.AssertRoute(t, ctx, p, "replica")
	external := p.DB(ctx).Begin()
	require.NoError(t, external.Error)
	defer external.Rollback()
	require.NoError(t, p.DB(ctx, db.WithTransaction(external)).Create(&dbtest.TxItem{Name: "uncommitted"}).Error)
	dbtest.AssertRoute(t, ctx, p, "replica")
}

type failingAfterCreate struct{ dbtest.TxItem }

func (failingAfterCreate) TableName() string { return "tx_items" }

func (failingAfterCreate) AfterCreate(*gorm.DB) error { return errors.New("after create failed") }

func TestTrackWrites_AfterHookFailure(t *testing.T) {
	for _, skip := range []bool{false, true} {
		p := dbtest.SplitProvider(t, &gorm.Config{SkipDefaultTransaction: skip})
		ctx := db.TrackWrites(t.Context())
		require.Error(t, p.DB(ctx).Create(&failingAfterCreate{}).Error)
		if skip {
			dbtest.AssertRoute(t, ctx, p, "primary")
		} else {
			dbtest.AssertRoute(t, ctx, p, "replica")
		}
		ctx = db.TrackWrites(t.Context())
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			require.Error(t, p.DB(txCtx).Create(&failingAfterCreate{}).Error)
			return nil // The caller accepts the model hook error and commits the row.
		}))
		dbtest.AssertRoute(t, ctx, p, "primary")
	}
}

func TestTrackWrites_RawMultiStatementAndScanError(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := db.TrackWrites(t.Context())
	require.NoError(t, p.DB(ctx).Exec("SELECT 1; INSERT INTO tx_items(name) VALUES ('multi')").Error)
	require.Equal(t, []string{"primary", "multi"}, pluckNames(t, p, ctx))

	ctx = db.TrackWrites(t.Context())
	var id int64
	err := p.DB(ctx).Raw("INSERT INTO tx_items(name) VALUES (?) RETURNING name", "scan failed").Find(&id).Error
	require.Error(t, err)
	require.Equal(t, []string{"primary", "multi", "scan failed"}, pluckNames(t, p, ctx))
}

type batchHookItem struct {
	dbtest.TxItem
	notify func(context.Context) error
}

func (batchHookItem) TableName() string { return "tx_items" }

func (row *batchHookItem) AfterCreate(tx *gorm.DB) error {
	return db.AfterCommit(tx.Statement.Context, row.notify)
}

func TestImplicitSavepointRollback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		prior bool
		route string
	}{
		{"only rolled-back writes", false, "replica"},
		{"prior write survives", true, "primary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := dbtest.SplitProvider(t, &gorm.Config{CreateBatchSize: 1, PrepareStmt: true})
			ctx := db.TrackWrites(t.Context())
			var calls []string
			hook := func(name string) func(context.Context) error {
				return func(context.Context) error { calls = append(calls, name); return nil }
			}
			require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
				q := p.DB(txCtx)
				require.NoError(t, db.AfterCommit(txCtx, hook("before")))
				if tc.prior {
					require.NoError(t, q.Create(&dbtest.TxItem{Name: "keep"}).Error)
				}
				// The first batch writes and registers a hook. The second hits the seeded ID.
				rows := []batchHookItem{
					{TxItem: dbtest.TxItem{Name: "discard"}, notify: hook("discard")},
					{TxItem: dbtest.TxItem{ID: 1}, notify: hook("duplicate")},
				}
				require.ErrorIs(t, q.Create(&rows).Error, gorm.ErrDuplicatedKey)
				require.Empty(t, calls)
				return db.AfterCommit(txCtx, hook("after"))
			}))
			require.Equal(t, []string{"before", "after"}, calls)
			dbtest.AssertRoute(t, ctx, p, tc.route)
			var n int64
			require.NoError(t, p.DB(ctx, db.WithMaster()).Model(&dbtest.TxItem{}).Where("name = ?", "discard").Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestTrackWrites_RejectedReturningQueryKeepsReplica(t *testing.T) {
	p := dbtest.SplitProvider(t)
	ctx := db.TrackWrites(t.Context())
	row := p.DB(ctx).Raw("INSERT INTO missing_table (name) VALUES (?) RETURNING id", "missing").Row()
	require.Error(t, row.Err())
	dbtest.AssertRoute(t, ctx, p, "replica")
}
