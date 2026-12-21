package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/uptrace/bun"
)

func TestTrackPartiallySuccessfulBatch(t *testing.T) {
	t.Parallel()
	p := openMemory(t, bdb.WithReplicas(":memory:"))
	ctx := t.Context()
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE events (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	primary := p.SQL(ctx)
	const batch = "INSERT INTO events VALUES (1); INSERT INTO missing VALUES (2)"
	rolledBack := bdb.TrackWrites(ctx)
	err := p.TX(rolledBack, func(txCtx context.Context) error {
		_, err := p.SQL(txCtx).ExecContext(txCtx, batch)
		return err
	})
	if err == nil || p.SQL(rolledBack, bdb.WithReplica()) == primary {
		t.Fatalf("rolled back batch pinned reads, err = %v", err)
	}
	tracked := bdb.TrackWrites(ctx)
	if _, err := p.SQL(tracked).ExecContext(tracked, "INSERT INTO missing VALUES (1);"); err == nil || p.SQL(tracked, bdb.WithReplica()) == primary {
		t.Fatal("single failed statement pinned reads")
	}
	if _, err := p.SQL(tracked).ExecContext(tracked, batch); err == nil {
		t.Fatal("expected second statement to fail")
	}
	var count int
	if err := p.DB(tracked, bdb.WithReplica()).NewRaw("SELECT count(*) FROM events").Scan(tracked, &count); err != nil || count != 1 {
		t.Fatalf("partial batch: count=%d err=%v", count, err)
	}
}

func TestTrackPartialConstraintFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := openMemory(t, bdb.WithReplicas(":memory:"))
	if _, err := p.SQL(ctx).ExecContext(ctx, `
		CREATE TABLE items (id INTEGER PRIMARY KEY, n INTEGER UNIQUE ON CONFLICT FAIL);
		INSERT INTO items VALUES (1, 2), (2, 3), (3, 4)`); err != nil {
		t.Fatal(err)
	}
	update := func(tx context.Context) error {
		_, err := p.SQL(tx).ExecContext(tx, "UPDATE items SET n = CASE WHEN id=1 THEN n+10 ELSE 4 END")
		if !bdb.IsDuplicateKey(err) {
			t.Fatalf("expected constraint failure, got %v", err)
		}
		return err
	}
	rolledBack := bdb.TrackWrites(ctx)
	if err := p.TX(rolledBack, update); !bdb.IsDuplicateKey(err) || p.SQL(rolledBack, bdb.WithReplica()) == p.SQL(ctx) {
		t.Fatalf("rolled-back write pinned reads: %v", err)
	}
	for _, inTx := range []bool{false, true} {
		tracked := bdb.TrackWrites(ctx)
		if inTx {
			err := p.TX(tracked, func(tx context.Context) error {
				_ = update(tx) // Accept the partial update.
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			_ = update(tracked)
		}
		var n int
		want := 12
		if inTx {
			want = 22
		}
		err := p.SQL(tracked, bdb.WithReplica()).QueryRowContext(tracked, "SELECT n FROM items WHERE id=1").Scan(&n)
		if err != nil || n != want {
			t.Errorf("inTx=%t: n=%d, want %d, err=%v", inTx, n, want, err)
		}
	}
}

func TestTrackWritesAcrossSavepoints(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	p, openErr := bdb.NewDB(ctx, sqlite.New(), "file:"+filepath.Join(dir, "primary.db"),
		bdb.WithReplicas("file:"+filepath.Join(dir, "replica.db")))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer p.Close()
	root, ok := bdb.Unwrap(p)
	if !ok || root.DB != p.SQL(ctx) || root != p.DB(ctx) {
		t.Fatal("Unwrap must return the primary pool")
	}
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	checkRoute := func(ctx context.Context, primary bool) {
		t.Helper()
		if (p.SQL(ctx, bdb.WithReplica()) == root.DB) != primary || (p.DB(ctx, bdb.WithReplica()) == root) != primary {
			t.Errorf("unexpected read route, want primary=%t", primary)
		}
	}
	tracked := bdb.TrackWrites(ctx)
	checkRoute(tracked, false)
	earlySQL := p.SQL(tracked, bdb.WithReplica())
	earlyBun := p.DB(tracked, bdb.WithReplica())
	var value int
	if err := p.SQL(tracked).QueryRowContext(tracked, "-- name: Read :one\nSELECT 1").Scan(&value); err != nil {
		t.Fatal(err)
	}
	checkRoute(tracked, false)

	rollback := errors.New("rollback")
	write := func(txCtx context.Context) error {
		tx, ok := p.DB(txCtx, bdb.WithReplica()).(bun.Tx)
		if !ok {
			return errors.New("expected an active Bun transaction")
		}
		if tx.Tx != p.SQL(txCtx, bdb.WithReplica()) {
			return errors.New("Bun and SQL must share a single transaction")
		}
		_, err := p.SQL(txCtx).ExecContext(txCtx, "INSERT INTO items VALUES (1)")
		return err
	}
	txErr := p.TX(tracked, func(outer context.Context) error {
		err := p.TX(outer, func(inner context.Context) error {
			if err := write(inner); err != nil {
				return err
			}
			if err := bdb.AfterCommit(inner, func(context.Context) error {
				return errors.New("rolled-back hook was published")
			}); err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			return fmt.Errorf("inner rollback: %w", err)
		}
		return nil
	})
	if txErr != nil {
		t.Fatal(txErr)
	}
	checkRoute(tracked, false)

	txErr = p.TX(tracked, func(outer context.Context) error {
		if err := p.TX(outer, write); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(txErr, rollback) {
		t.Fatalf("outer rollback: %v", txErr)
	}
	checkRoute(tracked, false)

	called := false
	txErr = p.TX(tracked, func(outer context.Context) error {
		if err := p.TX(outer, write); err != nil {
			return err
		}
		checkRoute(bdb.Outside(outer), false)
		return bdb.AfterCommit(outer, func(out context.Context) error {
			called = true
			checkRoute(out, true)
			return nil
		})
	})
	if txErr != nil || !called {
		t.Fatalf("commit: err=%v called=%v", txErr, called)
	}
	checkRoute(tracked, true)
	checkRoute(ctx, false)
	if earlySQL != p.SQL(ctx, bdb.WithReplica()) || earlyBun != p.DB(ctx, bdb.WithReplica()) {
		t.Fatal("existing handles should remain bound to the replica selected at lookup")
	}
	if err := earlySQL.QueryRowContext(tracked, "SELECT count(*) FROM sqlite_master WHERE name='items'").Scan(&value); err != nil || value != 0 {
		t.Fatalf("previously selected replica: items table count=%d, err=%v", value, err)
	}
	if err := p.SQL(tracked, bdb.WithReplica()).QueryRowContext(tracked, "SELECT count(*) FROM items").Scan(&value); err != nil || value != 1 {
		t.Fatalf("fresh executor after commit: rows=%d, err=%v", value, err)
	}

	fresh := bdb.TrackWrites(ctx)
	if _, err := p.DB(fresh).NewRaw("DELETE FROM items").Exec(fresh); err != nil {
		t.Fatal(err)
	}
	checkRoute(fresh, true)
	checkRoute(bdb.ReadFromWriter(ctx), true)

	// Only the primary has the items table.
	for _, tc := range []struct {
		ctx  context.Context
		want int
	}{{ctx, 0}, {tracked, 1}} {
		err := p.TX(tc.ctx, func(txCtx context.Context) error {
			err := p.TX(txCtx, func(context.Context) error { return nil })
			if !errors.Is(err, bdb.ErrReadOnlyTx) {
				return fmt.Errorf("nested write transaction: %w", err)
			}
			return p.SQL(txCtx).QueryRowContext(txCtx, "SELECT count(*) FROM sqlite_master WHERE name='items'").Scan(&value)
		}, bdb.WithTxOptions(&sql.TxOptions{ReadOnly: true}))
		if err != nil || value != tc.want {
			t.Fatalf("read-only TX: got %d, want %d, err=%v", value, tc.want, err)
		}
	}
}
