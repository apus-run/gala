package mysql_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/mysql"
	mysqldrv "github.com/go-sql-driver/mysql"
)

func TestMySQLOpenConnector(t *testing.T) {
	t.Parallel()

	drv := mysql.New(mysql.WithInterpolateParams(true))
	if drv.Dialect() != bdb.DialectMySQL {
		t.Fatalf("unexpected dialect: %s", drv.Dialect())
	}
	if _, err := drv.OpenConnector("root:pass@tcp(127.0.0.1:3306)/app?charset=utf8mb4"); err != nil {
		t.Fatalf("OpenConnector valid DSN: %v", err)
	}
	if _, err := drv.OpenConnector("invalid/dsn/format?bad=%zz"); err == nil {
		t.Fatal("expected error for invalid DSN")
	}
}

func TestMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("BDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set BDB_TEST_MYSQL_DSN to run live MySQL integration tests")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// Temporary tables belong to a single server session.
	provider, openErr := bdb.NewDB(ctx, mysql.New(), dsn, bdb.WithMaxOpenConns(1))
	if openErr != nil {
		t.Fatalf("bdb.NewDB: %v", openErr)
	}
	defer provider.Close()

	if err := bdb.Ping(ctx, provider); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	t.Run("Transactions", func(t *testing.T) {
		if _, err := provider.SQL(ctx).ExecContext(ctx, "CREATE TEMPORARY TABLE bdb_stock (qty INT) ENGINE=InnoDB"); err != nil {
			t.Fatal(err)
		}
		abort := errors.New("abort")
		hooks := 0
		notify := func(out context.Context) error {
			hooks++
			var qty int
			if err := provider.SQL(out).QueryRowContext(out, "SELECT qty FROM bdb_stock").Scan(&qty); err != nil {
				return err
			}
			if qty != 7 {
				return fmt.Errorf("committed stock = %d, want 7", qty)
			}
			return nil
		}
		revert := func(tx context.Context) error {
			if _, err := provider.DB(tx).ExecContext(tx, "UPDATE bdb_stock SET qty=0"); err != nil {
				return err
			}
			if err := bdb.AfterCommit(tx, notify); err != nil {
				return err
			}
			return abort
		}
		commitErr := provider.TX(ctx, func(tx context.Context) error {
			if _, err := provider.SQL(tx).ExecContext(tx, "INSERT INTO bdb_stock VALUES (?)", 7); err != nil {
				return err
			}
			if err := provider.TX(tx, revert); !errors.Is(err, abort) {
				return fmt.Errorf("savepoint rollback: %w", err)
			}
			return bdb.AfterCommit(tx, notify)
		})
		if commitErr != nil || hooks != 1 {
			t.Fatalf("commit: %v, callbacks=%d", commitErr, hooks)
		}
		if err := provider.TX(ctx, revert); !errors.Is(err, abort) || hooks != 1 {
			t.Fatalf("rollback: %v, callbacks=%d", err, hooks)
		}
		var qty int
		if err := provider.SQL(ctx).QueryRowContext(ctx, "SELECT qty FROM bdb_stock").Scan(&qty); err != nil || qty != 7 {
			t.Fatalf("stock after rollback = %d, err=%v", qty, err)
		}
	})
	t.Run("ReadOnly", func(t *testing.T) {
		err := provider.TX(ctx, func(txCtx context.Context) error {
			_, err := provider.SQL(txCtx).ExecContext(txCtx, "CREATE TEMPORARY TABLE bdb_read_only_probe (id INT)")
			return err
		}, bdb.WithReadOnly())
		var mysqlErr *mysqldrv.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1792 {
			t.Fatalf("expected read-only transaction error, got %v", err)
		}
	})
}
