package db_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/mocks"
	"github.com/apus-run/gala/components/db/store"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

func pluckNames(t *testing.T, p db.Provider, ctx context.Context) []string {
	t.Helper()
	var names []string
	require.NoError(t, p.DB(ctx).Order("id").Model(&TxItem{}).Pluck("name", &names).Error)
	return names
}

func TestTrackWrites_StickyMasterAfterWrite(t *testing.T) {
	p := splitProvider(t)

	// Request 1: before any write, reads hit replica.
	reqCtx := db.TrackWrites(t.Context())
	require.Equal(t, []string{"replica"}, pluckNames(t, p, reqCtx))

	// Write via Create -> subsequent reads in the same request automatically hit primary.
	require.NoError(t, p.DB(reqCtx).Create(&TxItem{Name: "written"}).Error)
	require.Equal(t, []string{"primary", "written"}, pluckNames(t, p, reqCtx))

	// A separate request without writes still reads from replica.
	otherCtx := db.TrackWrites(t.Context())
	require.Equal(t, []string{"replica"}, pluckNames(t, p, otherCtx))
}

func TestTrackWrites_IsolatedPerProvider(t *testing.T) {
	p1 := splitProvider(t)
	p2 := splitProvider(t)

	ctx := db.TrackWrites(t.Context())
	require.NoError(t, p1.DB(ctx).Create(&TxItem{Name: "p1-write"}).Error)

	// p1 sticks to primary, while p2 still reads from its replica.
	require.Equal(t, []string{"primary", "p1-write"}, pluckNames(t, p1, ctx))
	require.Equal(t, []string{"replica"}, pluckNames(t, p2, ctx))
}

func TestTrackWrites_TXCommitVsRollback(t *testing.T) {
	p := splitProvider(t, &gorm.Config{DisableNestedTransaction: true})

	// Rolled-back TX must NOT stick subsequent reads to primary.
	ctx := db.TrackWrites(t.Context())
	err := p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, p.DB(txCtx).Create(&TxItem{Name: "rolled-back"}).Error)
		return errors.New("rollback")
	})
	require.Error(t, err)
	require.Equal(t, []string{"replica"}, pluckNames(t, p, ctx))

	// Read-only TX (including a rolled-back write savepoint) must NOT stick subsequent reads to primary.
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		var count int64
		require.NoError(t, p.DB(txCtx).Model(&TxItem{}).Count(&count).Error)
		rollback := errors.New("rollback savepoint")
		err := p.TX(txCtx, func(innerCtx context.Context) error {
			require.NoError(t, p.DB(innerCtx).Create(&TxItem{Name: "savepoint-rolled-back"}).Error)
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		return nil
	}))
	require.Equal(t, []string{"replica"}, pluckNames(t, p, ctx))

	// Committed TX with an actual write sticks subsequent reads to primary.
	require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
		require.NoError(t, db.AfterCommit(txCtx, func(ctx context.Context) error {
			assertRoute(t, ctx, p, "primary")
			return nil
		}))
		return p.TX(txCtx, func(inner context.Context) error {
			return p.DB(inner).Create(&TxItem{Name: "committed"}).Error
		})
	}))
	require.Equal(t, []string{"primary", "committed"}, pluckNames(t, p, ctx))
}

func TestTrackWrites_RawSQL(t *testing.T) {
	p := splitProvider(t)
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
	p1 := splitProvider(t)
	p2 := splitProvider(t)

	ctx := db.ReadFromWriter(t.Context())
	require.Equal(t, []string{"primary"}, pluckNames(t, p1, ctx))
	require.Equal(t, []string{"primary"}, pluckNames(t, p2, ctx))
}

func TestTrackWrites_ReusedSession(t *testing.T) {
	p := splitProvider(t)
	ctx := db.TrackWrites(t.Context())
	g := p.DB(ctx)
	require.NoError(t, g.Create(&TxItem{Name: "created"}).Error)
	var row TxItem
	require.NoError(t, g.First(&row, 1).Error)
	require.Equal(t, "primary", row.Name)
	row, err := gorm.G[TxItem](g).Where("id = ?", 1).First(ctx)
	require.NoError(t, err)
	require.Equal(t, "primary", row.Name)
	assertRoute(t, db.TrackWrites(ctx), p, "primary")
}

func TestTrackWrites_RawReturning(t *testing.T) {
	p := splitProvider(t)
	for _, read := range []func(*gorm.DB, *int64) *gorm.DB{
		func(q *gorm.DB, id *int64) *gorm.DB { return q.Scan(id) },
		func(q *gorm.DB, id *int64) *gorm.DB { return q.Find(id) },
	} {
		ctx := db.TrackWrites(t.Context())
		var id int64
		require.NoError(t, read(p.DB(ctx).Raw("INSERT INTO tx_items(name) VALUES (?) RETURNING id", "raw"), &id).Error)
		require.Positive(t, id)
		assertRoute(t, ctx, p, "primary")
	}
}

func TestTrackWrites_SkipsUncommittedWrites(t *testing.T) {
	p := splitProvider(t)
	ctx := db.TrackWrites(t.Context())
	require.NoError(t, p.DB(ctx).Session(&gorm.Session{DryRun: true}).Create(&TxItem{}).Error)
	assertRoute(t, ctx, p, "replica")
	require.Error(t, p.DB(ctx).Create(&TxItem{ID: 1}).Error)
	assertRoute(t, ctx, p, "replica")
	external := p.DB(ctx).Begin()
	require.NoError(t, external.Error)
	defer external.Rollback()
	require.NoError(t, p.DB(ctx, db.WithTransaction(external)).Create(&TxItem{Name: "uncommitted"}).Error)
	assertRoute(t, ctx, p, "replica")
}

type failingAfterCreate struct{ TxItem }

func (failingAfterCreate) TableName() string { return "tx_items" }

func (failingAfterCreate) AfterCreate(*gorm.DB) error { return errors.New("after create failed") }

func TestTrackWrites_AfterHookFailure(t *testing.T) {
	for _, skip := range []bool{false, true} {
		p := splitProvider(t, &gorm.Config{SkipDefaultTransaction: skip})
		ctx := db.TrackWrites(t.Context())
		require.Error(t, p.DB(ctx).Create(&failingAfterCreate{}).Error)
		if skip {
			assertRoute(t, ctx, p, "primary")
		} else {
			assertRoute(t, ctx, p, "replica")
		}
		ctx = db.TrackWrites(t.Context())
		require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
			require.Error(t, p.DB(txCtx).Create(&failingAfterCreate{}).Error)
			return nil // The caller accepts the model hook error and commits the row.
		}))
		assertRoute(t, ctx, p, "primary")
	}
}

func TestTrackWrites_RawMultiStatementAndScanError(t *testing.T) {
	p := splitProvider(t)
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
	TxItem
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
			p := splitProvider(t, &gorm.Config{CreateBatchSize: 1, PrepareStmt: true})
			ctx := db.TrackWrites(t.Context())
			var calls []string
			hook := func(name string) func(context.Context) error {
				return func(context.Context) error { calls = append(calls, name); return nil }
			}
			require.NoError(t, p.TX(ctx, func(txCtx context.Context) error {
				q := p.DB(txCtx)
				require.NoError(t, db.AfterCommit(txCtx, hook("before")))
				if tc.prior {
					require.NoError(t, q.Create(&TxItem{Name: "keep"}).Error)
				}
				// The first batch writes and registers a hook. The second hits the seeded ID.
				rows := []batchHookItem{
					{TxItem: TxItem{Name: "discard"}, notify: hook("discard")},
					{TxItem: TxItem{ID: 1}, notify: hook("duplicate")},
				}
				require.ErrorIs(t, q.Create(&rows).Error, gorm.ErrDuplicatedKey)
				require.Empty(t, calls)
				return db.AfterCommit(txCtx, hook("after"))
			}))
			require.Equal(t, []string{"before", "after"}, calls)
			assertRoute(t, ctx, p, tc.route)
			var n int64
			require.NoError(t, p.DB(ctx, db.WithMaster()).Model(&TxItem{}).Where("name = ?", "discard").Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestTrackWrites_RejectedReturningQueryKeepsReplica(t *testing.T) {
	p := splitProvider(t)
	ctx := db.TrackWrites(t.Context())
	row := p.DB(ctx).Raw("INSERT INTO missing_table (name) VALUES (?) RETURNING id", "missing").Row()
	require.Error(t, row.Err())
	assertRoute(t, ctx, p, "replica")
}

func TestSplitProviderIsolatesPrimaryAndReplica(t *testing.T) {
	p := splitProvider(t)
	ctx := t.Context()
	assertRoute(t, ctx, p, "replica")
	assertRoute(t, ctx, p, "primary", db.WithMaster())

	tracked := db.TrackWrites(ctx)
	require.NoError(t, p.TX(tracked, func(tx context.Context) error {
		assertRoute(t, tx, p, "primary")
		return p.DB(tx).Model(&TxItem{}).Where("id = ?", 1).Update("name", "committed").Error
	}))
	assertRoute(t, tracked, p, "committed")
	assertRoute(t, ctx, p, "replica")
	assertRoute(t, ctx, p, "committed", db.WithMaster())
}

func TestStoreUpdateRollsBackWhenProviderRejectsTransaction(t *testing.T) {
	ctx := t.Context()
	backend := splitProvider(t)
	mock := mocks.NewMockProvider(gomock.NewController(t))
	mock.EXPECT().DB(gomock.Any(), gomock.Any()).DoAndReturn(backend.DB).AnyTimes()
	rejected := errors.New("transaction rejected")
	mock.EXPECT().TX(ctx, gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, update func(context.Context) error, opts ...db.Option) error {
			return backend.TX(ctx, func(txCtx context.Context) error {
				assertRoute(t, txCtx, backend, "primary")
				if err := update(txCtx); err != nil {
					return err
				}
				assertRoute(t, txCtx, backend, "updated")
				return rejected
			}, opts...)
		},
	)
	mock.EXPECT().Close().DoAndReturn(backend.Close)
	t.Cleanup(func() { require.NoError(t, mock.Close()) })

	items := store.NewStore[TxItem](mock)
	require.ErrorIs(t, items.Update(ctx, &TxItem{ID: 1, Name: "updated"}), rejected)

	assertRoute(t, ctx, mock, "primary", db.WithMaster())
	assertRoute(t, ctx, backend, "replica")
}

// TxItem must be exported so GORM maps its fields when embedded in a hook model.
type TxItem struct {
	ID   uint
	Name string
}

// splitProvider opens a provider with an independently seeded replica.
// Reading ID 1 identifies the pool selected by DBResolver.
func splitProvider(t *testing.T, opts ...gorm.Option) db.Provider {
	t.Helper()
	dir := t.TempDir()
	p, err := db.NewDB(sqlite.Open(filepath.Join(dir, "primary.db")+"?_foreign_keys=on"), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	primary, ok := db.Unwrap(p)
	require.True(t, ok)
	replica, err := gorm.Open(sqlite.Open(filepath.Join(dir, "replica.db")))
	require.NoError(t, err)
	pool, err := replica.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	for name, conn := range map[string]*gorm.DB{"primary": primary, "replica": replica} {
		require.NoError(t, conn.AutoMigrate(&TxItem{}))
		require.NoError(t, conn.Create(&TxItem{ID: 1, Name: name}).Error)
	}
	require.NoError(t, primary.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Dialector{Conn: pool}},
	})))
	return p
}

// assertRoute reads ID 1 from the selected pool and checks its name.
func assertRoute(t *testing.T, ctx context.Context, p db.Provider, want string, opts ...db.Option) {
	t.Helper()
	var row TxItem
	require.NoError(t, p.DB(ctx, opts...).First(&row, 1).Error)
	require.Equal(t, want, row.Name)
}
