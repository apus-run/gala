package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openGuardDB(t *testing.T) *gorm.DB {
	t.Helper()
	g, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := g.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return g
}

func TestGuardOnlyForwardsApprovedSelect(t *testing.T) {
	g := openGuardDB(t)
	ctx := t.Context()
	const query = "SELECT ?"
	guarded := func() *gorm.DB {
		tx := g.WithContext(ctx)
		approve := protectModelQuery(tx.Statement, ErrRawPagination)
		tx.Statement.SQL.WriteString(query)
		tx.Statement.Vars = []any{42}
		approve()
		return tx
	}

	tx := guarded()
	pool := tx.Statement.ConnPool
	var value int
	require.NoError(t, pool.QueryRowContext(ctx, query, 42).Scan(&value))
	require.Equal(t, 42, value)
	rows, err := pool.QueryContext(ctx, query)
	require.ErrorIs(t, err, ErrRawPagination)
	require.Nil(t, rows)
	err = pool.QueryRowContext(ctx, query, 43).Scan(&value)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, tx.Error, ErrRawPagination)

	tx = guarded()
	_, err = tx.Statement.ConnPool.PrepareContext(ctx, query)
	require.ErrorIs(t, err, ErrRawPagination)
	require.ErrorIs(t, tx.Error, ErrRawPagination)
	tx = guarded()
	_, err = tx.Statement.ConnPool.ExecContext(ctx, "CREATE TABLE unexpected (id INTEGER)")
	require.ErrorIs(t, err, ErrRawPagination)
	require.ErrorIs(t, tx.Error, ErrRawPagination)
	require.False(t, g.Migrator().HasTable("unexpected"))
}

func TestListSimplePluginRejectsConflictingCallbackOrder(t *testing.T) {
	for _, tc := range []struct{ after, before string }{
		{"gorm:row", queryGuardBefore},
		{"gorm:preload", "gala:restore_model_pool"},
		{"gorm:query", queryGuardBefore},
	} {
		t.Run(tc.after, func(t *testing.T) {
			g := openGuardDB(t)
			callbacks := g.Callback().Query()
			if tc.after == "gorm:row" {
				callbacks = g.Callback().Row()
			}
			require.NoError(t, callbacks.After(tc.after).Before(tc.before).Register("test:late", func(*gorm.DB) {}))
			require.ErrorContains(t, g.Use(ListSimplePlugin{}), "conflicting callback")
		})
	}
}
