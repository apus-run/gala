package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/postgres"
	"github.com/jackc/pgx/v5"
)

func TestPostgresOpenConnector(t *testing.T) {
	t.Parallel()

	drv := postgres.New(postgres.WithQueryExecMode(pgx.QueryExecModeSimpleProtocol))
	if drv.Dialect() != bdb.DialectPostgres {
		t.Fatalf("unexpected dialect: %s", drv.Dialect())
	}
	if _, err := drv.OpenConnector("postgres://user:pass@127.0.0.1:5432/app?sslmode=disable"); err != nil {
		t.Fatalf("OpenConnector valid DSN: %v", err)
	}
	if _, err := drv.OpenConnector("://invalid-dsn"); err == nil {
		t.Fatal("expected error for invalid DSN")
	}
}

func TestPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("BDB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set BDB_TEST_POSTGRES_DSN to run live PostgreSQL integration tests")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	provider, openErr := bdb.NewDB(ctx, postgres.New(), dsn, bdb.WithMaxOpenConns(1))
	if openErr != nil {
		t.Fatalf("bdb.NewDB: %v", openErr)
	}
	defer provider.Close()

	if err := bdb.Ping(ctx, provider); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	t.Run("ReadOnly", func(t *testing.T) {
		var mode, isolation string
		err := provider.TX(ctx, func(txCtx context.Context) error {
			return provider.SQL(txCtx).QueryRowContext(txCtx,
				"SELECT current_setting('transaction_read_only'), current_setting('transaction_isolation')",
			).Scan(&mode, &isolation)
		}, bdb.WithReadOnly(), bdb.WithIsolation(sql.LevelSerializable))
		if err != nil || mode != "on" || isolation != "serializable" {
			t.Fatalf("read-only = %q, isolation = %q, err = %v", mode, isolation, err)
		}
	})
	t.Run("PreparedArray", func(t *testing.T) {
		stmt, err := provider.SQL(ctx).PrepareContext(ctx, "SELECT cardinality($1::int4[])")
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		var size int
		if err := stmt.QueryRowContext(ctx, []int32{2, 4, 6}).Scan(&size); err != nil || size != 3 {
			t.Fatalf("array size = %d, err = %v", size, err)
		}
	})
	t.Run("Transactions", func(t *testing.T) {
		if _, err := provider.SQL(ctx).ExecContext(ctx, "CREATE TEMP TABLE bdb_entries (id INT PRIMARY KEY)"); err != nil {
			t.Fatal(err)
		}
		hooks := 0
		insert := func(tx context.Context, id int) error {
			if err := bdb.AfterCommit(tx, func(out context.Context) error {
				hooks++
				var saved int
				return provider.SQL(out).QueryRowContext(out, "SELECT id FROM bdb_entries WHERE id=$1", id).Scan(&saved)
			}); err != nil {
				return err
			}
			_, err := provider.SQL(tx).ExecContext(tx, "INSERT INTO bdb_entries VALUES ($1)", id)
			return err
		}
		commitErr := provider.TX(ctx, func(tx context.Context) error {
			if err := insert(tx, 1); err != nil {
				return err
			}
			// PostgreSQL rejects further statements until the failing savepoint is rolled back.
			if err := provider.TX(tx, func(inner context.Context) error {
				return insert(inner, 1)
			}); !bdb.IsDuplicateKey(err) {
				return fmt.Errorf("expected duplicate: %w", err)
			}
			_, err := provider.DB(tx).ExecContext(tx, "INSERT INTO bdb_entries VALUES (?)", 2)
			return err
		})
		if commitErr != nil || hooks != 1 {
			t.Fatalf("commit: %v, callbacks=%d", commitErr, hooks)
		}
		abort := errors.New("abort")
		rollbackErr := provider.TX(ctx, func(tx context.Context) error {
			if err := insert(tx, 3); err != nil {
				return err
			}
			return abort
		})
		if !errors.Is(rollbackErr, abort) || hooks != 1 {
			t.Fatalf("rollback: %v, callbacks=%d", rollbackErr, hooks)
		}
		var rows int
		if err := provider.SQL(ctx).QueryRowContext(ctx, "SELECT count(*) FROM bdb_entries").Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("rows after rollback=%d, err=%v", rows, err)
		}
	})
	t.Run("QueryTimeout", func(t *testing.T) {
		queryCtx, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stop()
		_, err := provider.SQL(queryCtx).ExecContext(queryCtx, "SELECT pg_sleep(5)")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected query deadline, got %v", err)
		}
		if pingErr := bdb.Ping(ctx, provider); pingErr != nil {
			t.Fatalf("pool after cancellation: %v", pingErr)
		}
	})
	t.Run("Disconnect", func(t *testing.T) {
		called := false
		var failedPID int
		txErr := provider.TX(ctx, func(tx context.Context) error {
			if err := provider.SQL(tx).QueryRowContext(tx, "SELECT pg_backend_pid()").Scan(&failedPID); err != nil {
				return err
			}
			if err := bdb.AfterCommit(tx, func(context.Context) error {
				called = true
				return nil
			}); err != nil {
				return err
			}
			// Terminate this test connection only.
			_, err := provider.SQL(tx).ExecContext(tx, "SELECT pg_terminate_backend(pg_backend_pid())")
			return err
		})
		if txErr == nil || called || failedPID == 0 {
			t.Fatalf("disconnect: err=%v, callback=%t", txErr, called)
		}
		var nextPID int
		if err := provider.SQL(ctx).QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&nextPID); err != nil || nextPID == failedPID {
			t.Fatalf("reconnect: old=%d new=%d err=%v", failedPID, nextPID, err)
		}
	})
}
