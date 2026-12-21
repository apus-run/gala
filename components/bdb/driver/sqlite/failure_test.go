package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/apus-run/gala/components/bdb/migrate"
	bunmigrate "github.com/uptrace/bun/migrate"
)

func TestPoolTimeoutReleasesWaiter(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	db, ok := bdb.Unwrap(p)
	if !ok {
		t.Fatal("missing primary pool")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// SQLite has a single writer. Hold it until the second transaction times out.
	func() {
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		waitCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		defer stop()
		txErr := p.TX(waitCtx, func(context.Context) error {
			return errors.New("unexpected transaction on exhausted pool")
		})
		if !errors.Is(txErr, context.DeadlineExceeded) || db.Stats().WaitCount == 0 {
			t.Fatalf("pool wait: err=%v stats=%+v", txErr, db.Stats())
		}
	}()
	if err := bdb.Ping(ctx, p); err != nil {
		t.Fatalf("pool recovery: %v", err)
	}
}

// Cancel only the selected driver operation, leaving the outer transaction live.
type cancelSQL string

func (prefix cancelSQL) BeforeQuery(ctx context.Context, ev *bdb.QueryEvent) context.Context {
	if !strings.HasPrefix(ev.Query, string(prefix)) {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (cancelSQL) AfterQuery(context.Context, *bdb.QueryEvent) {}

func openMemory(t *testing.T, opts ...bdb.OpenOption) bdb.Provider {
	t.Helper()
	p, err := bdb.NewDB(t.Context(), sqlite.New(), ":memory:", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestSQLiteImplicitRollbackInvalidatesRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t, bdb.WithReplicas(":memory:"))
	if _, err := p.SQL(ctx).ExecContext(ctx, `
		CREATE TABLE events (id INTEGER PRIMARY KEY ON CONFLICT ROLLBACK);
		INSERT INTO events VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	tracked := bdb.TrackWrites(ctx)
	called := false
	notify := func(context.Context) error {
		called = true
		return errors.New("unexpected execution after rollback")
	}
	err := p.TX(tracked, func(tx context.Context) error {
		executor := p.SQL(tx)
		stmt, prepareErr := executor.PrepareContext(tx, "INSERT INTO events VALUES (?)")
		if prepareErr != nil {
			return prepareErr
		}
		defer stmt.Close()
		if _, err := stmt.ExecContext(tx, 2); err != nil {
			return err
		}
		if err := bdb.AfterCommit(tx, notify); err != nil {
			return err
		}
		if _, err := stmt.ExecContext(tx, 1); !bdb.IsDuplicateKey(err) {
			t.Fatalf("expected the original constraint error, got %v", err)
		}
		check := func(op string, err error) {
			t.Helper()
			if !errors.Is(err, bdb.ErrTransactionEnded) {
				t.Errorf("%s after automatic rollback: %v", op, err)
			}
		}
		_, err := executor.ExecContext(tx, "INSERT INTO events VALUES (3)")
		check("SQL", err)
		_, err = p.DB(tx).NewRaw("INSERT INTO events VALUES (4)").Exec(tx)
		check("Bun", err)
		_, err = stmt.ExecContext(bdb.Outside(tx), 5)
		check("cached statement", err)
		check("nested TX", p.TX(tx, notify))
		check("AfterCommit", bdb.AfterCommit(tx, notify))
		return nil
	})
	if !errors.Is(err, bdb.ErrTransactionEnded) || called || p.SQL(tracked, bdb.WithReplica()) == p.SQL(ctx) {
		t.Errorf("TX = %v, callback ran = %v, expected rollback without publishing effects", err, called)
	}
	// Reuse the same physical connection. Statement aborts do not end the TX.
	if err := p.TX(ctx, func(tx context.Context) error {
		if _, err := p.SQL(tx).ExecContext(tx, "INSERT OR ABORT INTO events VALUES (1)"); !bdb.IsDuplicateKey(err) {
			t.Fatalf("expected duplicate key, got %v", err)
		}
		_, err := p.SQL(tx).ExecContext(tx, "INSERT INTO events VALUES (6)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var ids string
	if err := p.SQL(ctx).QueryRowContext(ctx, "SELECT group_concat(id ORDER BY id) FROM events").Scan(&ids); err != nil || ids != "1,6" {
		t.Fatalf("persisted IDs = %s, want 1,6, err = %v", ids, err)
	}
}

func TestDatabaseRollbackStopsOuterWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t)
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE events (id INTEGER PRIMARY KEY); INSERT INTO events VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	err := p.TX(ctx, func(outer context.Context) error {
		executor := p.SQL(outer)
		if _, err := executor.ExecContext(outer, "INSERT INTO events VALUES (2)"); err != nil {
			return err
		}
		err := p.TX(outer, func(inner context.Context) error {
			// SQLite aborts the entire transaction, including the savepoint.
			_, err := p.SQL(inner).ExecContext(inner, "INSERT OR ROLLBACK INTO events VALUES (1)")
			return err
		})
		if !bdb.IsDuplicateKey(err) {
			t.Fatalf("expected duplicate key, got %v", err)
		}
		if _, err := executor.ExecContext(outer, "INSERT INTO events VALUES (3)"); !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("cached executor after rollback: %v", err)
		}
		if _, err := p.DB(outer).NewRaw("INSERT INTO events VALUES (4)").Exec(outer); !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("Bun after rollback: %v", err)
		}
		return nil
	})
	if err == nil {
		t.Fatal("outer transaction lost the savepoint failure")
	}
	var ids string
	if err := p.SQL(ctx).QueryRowContext(ctx, "SELECT group_concat(id) FROM events").Scan(&ids); err != nil || ids != "1" {
		t.Fatalf("persisted IDs = %s, want 1, err = %v", ids, err)
	}
}

func TestFailedSavepointCleanupPreventsCommit(t *testing.T) {
	t.Parallel()
	for _, command := range []cancelSQL{"ROLLBACK TO SAVEPOINT", "RELEASE SAVEPOINT"} {
		t.Run(string(command), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			p := openMemory(t, bdb.WithHooks(command))
			if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE events (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			abort := errors.New("optional write failed")
			called := false
			err := p.TX(ctx, func(outer context.Context) error {
				if _, err := p.SQL(outer).ExecContext(outer, "INSERT INTO events VALUES (1)"); err != nil {
					return err
				}
				err := p.TX(outer, func(inner context.Context) error {
					if _, err := p.SQL(inner).ExecContext(inner, "INSERT INTO events VALUES (2)"); err != nil {
						return err
					}
					return abort
				})
				if !errors.Is(err, abort) || !errors.Is(err, context.Canceled) {
					t.Fatalf("lost savepoint error: %v", err)
				}
				// Even a caller that handles the business error cannot commit this TX.
				err = bdb.AfterCommit(outer, func(context.Context) error { called = true; return nil })
				if !errors.Is(err, bdb.ErrTransactionEnded) {
					t.Errorf("registration after failed cleanup: %v", err)
				}
				return nil
			})
			if !errors.Is(err, context.Canceled) || called {
				t.Errorf("outer TX = %v, callback ran = %t", err, called)
			}
			var rows int
			if err := p.SQL(ctx).QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Fatalf("committed %d rows after failed cleanup", rows)
			}
		})
	}
}

func TestAfterCommitRejectsCanceledRoot(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := p.TX(ctx, func(tx context.Context) error {
		cancel()
		// Masking cancellation on a derived context cannot revive the root.
		err := bdb.AfterCommit(context.WithoutCancel(tx), func(context.Context) error {
			t.Error("callback ran after cancellation")
			return nil
		})
		if !errors.Is(err, bdb.ErrTransactionEnded) {
			t.Errorf("registration on canceled root: %v", err)
		}
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TX = %v, want canceled", err)
	}
}

func TestRejectDownOnlyMigration(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	files := fstest.MapFS{
		"20260101000001_items.down.sql": {Data: []byte("DROP TABLE items")},
	}
	if _, err := migrate.New(p, files); err == nil || !strings.Contains(err.Error(), "20260101000001") {
		t.Fatalf("expected missing up migration with version, got %v", err)
	}
}

func TestMigrationStatusFollowsSuccessfulSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t)
	files := fstest.MapFS{
		"20260101000001_items.up.sql":   {Data: []byte("INSERT INTO items VALUES (1);")},
		"20260101000001_items.down.sql": {Data: []byte("DROP TABLE dependency;")},
	}
	m, err := migrate.New(p, files)
	if err != nil {
		t.Fatal(err)
	}
	checkPending := func(want int) {
		t.Helper()
		status, err := m.Status(ctx)
		if err != nil || len(status.Unapplied()) != want {
			t.Fatalf("status = %v, want %d pending, err=%v", status, want, err)
		}
	}
	if _, err := m.Up(ctx); err == nil {
		t.Fatal("expected missing items table")
	}
	checkPending(1)
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE items (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if group, err := m.Up(ctx); err != nil || len(group.Migrations) != 1 {
		t.Fatalf("retry up: %v, %v", group, err)
	}
	if _, err := m.Down(ctx); err == nil {
		t.Fatal("expected missing dependency")
	}
	checkPending(0)
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE dependency (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if group, err := m.Down(ctx); err != nil || len(group.Migrations) != 1 {
		t.Fatalf("retry down: %v, %v", group, err)
	}
	checkPending(1)
}

func TestDownChecksEntireGroupBeforeRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t)
	files := fstest.MapFS{
		"20260101000001_first.up.sql":    {Data: []byte("CREATE TABLE first (id INTEGER)")},
		"20260101000002_second.up.sql":   {Data: []byte("CREATE TABLE second (id INTEGER)")},
		"20260101000002_second.down.sql": {Data: []byte("DROP TABLE second")},
	}
	m, initErr := migrate.New(p, files)
	if initErr != nil {
		t.Fatal(initErr)
	}
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Down(ctx); !errors.Is(err, migrate.ErrIrreversibleMigration) {
		t.Fatalf("expected irreversible group, got %v", err)
	}
	if status, err := m.Status(ctx); err != nil || len(status.Applied()) != 2 {
		t.Fatalf("migration records changed: %v, %v", status, err)
	}
	if _, err := p.SQL(ctx).ExecContext(ctx, "INSERT INTO second VALUES (1)"); err != nil {
		t.Fatalf("part of the group was rolled back: %v", err)
	}
	files["20260101000001_first.down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE first")}
	m, err := migrate.New(p, files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Down(ctx); err != nil {
		t.Fatal(err)
	}
	if group, err := m.Up(ctx); err != nil || len(group.Migrations) != 2 {
		t.Fatalf("reapply group: %v, %v", group, err)
	}
}

func TestMigrationUnlockAndMarkOverride(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t, bdb.WithHooks(cancelSQL("DELETE FROM bun_migration_locks")))
	files := fstest.MapFS{"20260101000001_items.up.sql": {Data: []byte("DROP TABLE missing;")}}
	m, err := migrate.New(p, files, bunmigrate.WithMarkAppliedOnSuccess(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Up(ctx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("want migration and unlock errors, got %v", err)
	}
	if status, err := m.Status(ctx); err != nil || len(status.Unapplied()) != 0 {
		t.Fatalf("mark override: %v, %v", status, err)
	}
}
