package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/apus-run/gala/components/bdb/driver/sqlite"
	"github.com/uptrace/bun"
)

func TestInterleavedAfterCommit(t *testing.T) {
	t.Parallel()
	p := openMemory(t)
	type labelKey struct{}
	var called []string
	register := func(ctx context.Context, label string) error {
		return bdb.AfterCommit(context.WithValue(ctx, labelKey{}, label), func(out context.Context) error {
			value, ok := out.Value(labelKey{}).(string)
			if !ok {
				return errors.New("callback lost its registration context")
			}
			called = append(called, value)
			return nil
		})
	}
	err := p.TX(t.Context(), func(outer context.Context) error {
		return p.TX(outer, func(inner context.Context) error {
			if err := register(inner, "first"); err != nil {
				return err
			}
			if err := register(outer, "second"); err != nil {
				return err
			}
			return register(inner, "third")
		})
	})
	if err != nil || !slices.Equal(called, []string{"first", "second", "third"}) {
		t.Fatalf("hook order = %v, err = %v", called, err)
	}
}

//nolint:contextcheck // This regression deliberately executes statements with an escaped savepoint context.
func TestExpiredTransactionContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p, openErr := bdb.NewDB(ctx, sqlite.New(), "file:"+filepath.Join(t.TempDir(), "scope.db"))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer p.Close()
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE stock (qty INTEGER); INSERT INTO stock VALUES (5)"); err != nil {
		t.Fatal(err)
	}

	assertEnded := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, bdb.ErrTransactionEnded) {
			t.Errorf("%s: got %v, want ErrTransactionEnded", name, err)
		}
	}
	check := func(stale context.Context) {
		t.Helper()
		_, err := p.SQL(stale).ExecContext(stale, "UPDATE stock SET qty=qty-1")
		assertEnded("SQL exec", err)
		_, err = p.DB(stale).NewUpdate().Table("stock").Set("qty=qty-1").Where("1=1").Exec(stale)
		assertEnded("Bun update", err)
		var qty int
		assertEnded("SQL row", p.SQL(stale).QueryRowContext(stale, "SELECT qty FROM stock").Scan(&qty))
		assertEnded("Bun select", p.DB(stale).NewSelect().Table("stock").Column("qty").Scan(stale, &qty))
		stmt, err := p.SQL(stale).PrepareContext(stale, "SELECT qty FROM stock")
		if stmt != nil {
			defer stmt.Close()
		}
		assertEnded("prepare", err)
		never := func(context.Context) error {
			t.Error("expired callback ran")
			return nil
		}
		assertEnded("TX", p.TX(stale, never))
		assertEnded("AfterCommit", bdb.AfterCommit(stale, never))
	}

	rollback := errors.New("rollback")
	var outer context.Context
	err := p.TX(ctx, func(txCtx context.Context) error {
		outer = txCtx
		stmt, prepareErr := p.SQL(txCtx).PrepareContext(txCtx, "UPDATE stock SET qty=qty-1")
		if prepareErr != nil {
			return prepareErr
		}
		defer stmt.Close()
		for _, outcome := range []error{rollback, nil} {
			var inner context.Context
			var executor bdb.DBTX
			var builder *bun.UpdateQuery

			err := p.TX(txCtx, func(spCtx context.Context) error {
				inner = spCtx
				executor = p.SQL(spCtx)
				builder = p.DB(spCtx).NewUpdate().Table("stock").Set("qty=qty-1").Where("1=1")
				return outcome
			})
			if !errors.Is(err, outcome) {
				t.Fatalf("savepoint got %v, want %v", err, outcome)
			}
			check(inner)
			_, err = executor.ExecContext(inner, "UPDATE stock SET qty=qty-1")
			assertEnded("cached SQL executor", err)
			_, err = builder.Exec(inner)
			assertEnded("cached Bun query", err)
			_, err = stmt.ExecContext(inner)
			assertEnded("prepared statement", err)
		}
		_, err := p.SQL(txCtx).ExecContext(txCtx, "UPDATE stock SET qty=qty+1")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	check(outer)
	err = p.TX(ctx, func(txCtx context.Context) error {
		outer = txCtx
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("outer rollback: %v", err)
	}
	check(outer)
	var qty int
	if err := p.SQL(bdb.Outside(outer)).QueryRowContext(ctx, "SELECT qty FROM stock").Scan(&qty); err != nil {
		t.Fatal(err)
	}
	if qty != 6 {
		t.Fatalf("stock after valid outer update = %d, want 6", qty)
	}
}

func TestSavepointPanicDiscardsEffects(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p, openErr := bdb.NewDB(ctx, sqlite.New(), ":memory:")
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer p.Close()
	if _, err := p.SQL(ctx).ExecContext(ctx, "CREATE TABLE events (id INTEGER)"); err != nil {
		t.Fatal(err)
	}

	var stale context.Context
	err := p.TX(ctx, func(outer context.Context) error {
		func() {
			defer func() {
				if got := recover(); got != "abort" {
					t.Fatalf("unexpected panic: %v", got)
				}
			}()
			err := p.TX(outer, func(inner context.Context) error {
				stale = inner
				if _, err := p.SQL(inner).ExecContext(inner, "INSERT INTO events VALUES (1)"); err != nil {
					return err
				}
				if err := bdb.AfterCommit(inner, func(context.Context) error {
					return errors.New("hook from panicked savepoint ran")
				}); err != nil {
					return err
				}
				panic("abort")
			})
			t.Fatalf("expected panic, got %v", err)
		}()
		if _, err := p.SQL(stale).ExecContext(stale, "INSERT INTO events VALUES (2)"); !errors.Is(err, bdb.ErrTransactionEnded) {
			t.Fatalf("write after panic: %v", err)
		}
		_, err := p.SQL(outer).ExecContext(outer, "INSERT INTO events VALUES (3)")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := p.SQL(ctx).QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("committed rows = %d, want 1", count)
	}
}
