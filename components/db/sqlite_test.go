package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type sqliteCode int

func (e sqliteCode) Error() string { return "SQLite result" }
func (e sqliteCode) Code() int     { return int(e) }

// Fail exactly one BEGIN, then allow the real transaction to proceed.
type blockedOnce struct {
	gorm.ConnPool
	attempts int
	err      error
}

func (b *blockedOnce) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	b.attempts++
	if b.attempts == 1 {
		return nil, b.err
	}
	return b.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
}

func TestSQLiteRetryBeginOnly(t *testing.T) {
	p := openTxDB(t)
	g := p.DB(t.Context())
	busy := fmt.Errorf("begin: %w", sqliteCode(5|1<<8))
	pool := &blockedOnce{ConnPool: g.Statement.ConnPool, err: busy}
	g.Statement.ConnPool = pool
	var calls, hooks int
	err := p.TX(t.Context(), func(ctx context.Context) error {
		calls++
		return AfterCommit(ctx, func(context.Context) error {
			hooks++
			return busy
		})
	}, WithTransaction(g))
	require.ErrorIs(t, err, ErrAfterCommit)
	require.ErrorIs(t, err, busy)
	require.Equal(t, 2, pool.attempts)
	require.Equal(t, 1, calls)
	require.Equal(t, 1, hooks)
}

func TestSQLiteBusyClassification(t *testing.T) {
	require.True(t, sqliteBusy(sqliteCode(5)))
	require.False(t, sqliteBusy(sqliteCode(6)))
	require.False(t, sqliteBusy(errors.New("database is locked")))
}

// A reader in rollback-journal mode lets a writer start and write, but
// prevents it from completing COMMIT. Retrying would replay the callback.
func TestSQLiteBusyCommit(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "commit.db") + "?_journal_mode=DELETE&_busy_timeout=0"
	p, err := NewDB(sqlite.Open(dsn))
	require.NoError(t, err)
	defer p.Close()
	ctx := t.Context()
	require.NoError(t, p.DB(ctx).AutoMigrate(&txItem{}))

	reader := p.DB(ctx).Begin()
	require.NoError(t, reader.Error)
	defer reader.Rollback()
	var count int64
	require.NoError(t, reader.Model(&txItem{}).Count(&count).Error)
	calls := 0
	err = p.TX(ctx, func(txCtx context.Context) error {
		calls++
		require.Equal(t, 1, calls)
		require.NoError(t, p.DB(txCtx).Create(&txItem{Name: "once"}).Error)
		return AfterCommit(txCtx, func(context.Context) error {
			t.Error("published a rolled-back write")
			return nil
		})
	})
	require.True(t, sqliteBusy(err), "COMMIT returned %v", err)
	require.Equal(t, 1, calls)
}

type busySavepoint struct {
	savepointDriver
	attempts int
}

func (d *busySavepoint) SavePoint(*gorm.DB, string) error {
	d.attempts++
	return sqliteCode(5)
}

func TestSQLiteBusySavepoint(t *testing.T) {
	d := &busySavepoint{savepointDriver: &sqlite.Dialector{DSN: ":memory:"}}
	p, err := NewDB(d)
	require.NoError(t, err)
	defer p.Close()
	err = p.TX(t.Context(), func(outer context.Context) error {
		return p.TX(outer, func(context.Context) error {
			t.Fatal("callback ran without a savepoint")
			return nil
		})
	})
	require.ErrorIs(t, err, sqliteCode(5))
	require.Equal(t, 1, d.attempts)
}

type otherDialect struct{ gorm.Dialector }

func (otherDialect) Name() string { return "other" }

func TestBusyCodeOutsideSQLite(t *testing.T) {
	p := openTxDB(t)
	g := p.DB(t.Context())
	g.Dialector = otherDialect{g.Dialector}
	pool := &blockedOnce{ConnPool: g.Statement.ConnPool, err: sqliteCode(5)}
	g.Statement.ConnPool = pool
	err := p.TX(t.Context(), func(context.Context) error {
		t.Fatal("unexpected retry on a non-SQLite connection")
		return nil
	}, WithTransaction(g))
	require.ErrorIs(t, err, pool.err)
	require.Equal(t, 1, pool.attempts)
}
