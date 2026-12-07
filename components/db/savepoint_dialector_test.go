package db

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// This driver returns rollback errors directly and provides no error translator.
type rollbackErrorDriver struct {
	savepointDriver
	err error
}

func (d rollbackErrorDriver) RollbackTo(*gorm.DB, string) error { return d.err }

func TestSavepointDriverErrorsPreservePendingHooks(t *testing.T) {
	driverErr := errors.New("rollback rejected")
	driver := rollbackErrorDriver{savepointDriver: &sqlite.Dialector{DSN: ":memory:"}, err: driverErr}
	p, err := NewDB(driver)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	called := false
	require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
		// SQLite returns nil from SavePoint, leaving the SQL error on its session.
		require.Error(t, p.DB(ctx).SavePoint("").Error)
		require.NoError(t, p.DB(ctx).SavePoint("saved").Error)
		require.NoError(t, AfterCommit(ctx, func(context.Context) error {
			called = true
			return nil
		}))
		require.Same(t, driverErr, p.DB(ctx).RollbackTo("saved").Error)
		require.False(t, called)
		return nil
	}))
	require.True(t, called)
}

func TestSavepointDryRunPreservesRealCheckpoint(t *testing.T) {
	p := openTxDB(t)
	var calls []string
	require.NoError(t, p.TX(t.Context(), func(ctx context.Context) error {
		q := p.DB(ctx)
		dry := q.Session(&gorm.Session{DryRun: true})
		register := func(name string) error {
			return AfterCommit(ctx, func(context.Context) error {
				calls = append(calls, name)
				return nil
			})
		}
		require.NoError(t, register("before"))
		require.NoError(t, q.SavePoint("saved").Error)
		require.NoError(t, register("discard"))
		require.NoError(t, dry.SavePoint("saved").Error)
		require.NoError(t, q.RollbackTo("saved").Error)
		require.NoError(t, register("keep"))
		return dry.RollbackTo("saved").Error
	}))
	require.Equal(t, []string{"before", "keep"}, calls)
}
