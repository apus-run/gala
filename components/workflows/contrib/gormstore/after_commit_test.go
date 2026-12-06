package gormstore_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

func TestAfterCommitAggregatesErrorsAfterCommit(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	rejected := errors.New("cancel savepoint")
	firstFailure, secondFailure := errors.New("first callback failure"), errors.New("second callback failure")
	var order []int
	var usedContext context.Context
	run := request("committed-with-hooks")
	callback := func(n int, result error) func(context.Context) error {
		return func(ctx context.Context) error {
			order = append(order, n)
			if _, found, err := s.Find(ctx, run.RunID); err != nil || !found {
				t.Errorf("callback ran before commit: found=%v, error=%v", found, err)
			}
			return result
		}
	}
	err := gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		usedContext = ctx
		if _, err := s.WithTx(tx).Create(ctx, run); err != nil {
			return err
		}
		if err := gormstore.AfterCommit(ctx, callback(1, firstFailure)); err != nil {
			return err
		}
		err := gormstore.Transaction(ctx, tx, func(ctx context.Context, _ *gorm.DB) error {
			if err := gormstore.AfterCommit(ctx, callback(99, nil)); err != nil {
				return err
			}
			return rejected
		})
		if !errors.Is(err, rejected) {
			return err
		}
		if err := gormstore.Transaction(ctx, tx, func(ctx context.Context, _ *gorm.DB) error {
			return gormstore.AfterCommit(ctx, callback(2, secondFailure))
		}); err != nil {
			return err
		}
		return gormstore.AfterCommit(ctx, callback(3, nil))
	})
	if !errors.Is(err, gormstore.ErrAfterCommit) || !errors.Is(err, firstFailure) || !errors.Is(err, secondFailure) {
		t.Fatalf("Transaction error = %v", err)
	}
	if !slices.Equal(order, []int{1, 2, 3}) {
		t.Fatalf("callback order = %v", order)
	}
	lookup(t, s, run.RunID)
	if err := gormstore.AfterCommit(usedContext, callback(100, nil)); !errors.Is(err, gormstore.ErrAfterCommitUnavailable) {
		t.Fatalf("closed transaction accepted callback: %v", err)
	}
}

func TestAfterCommitPreservesCallerCancellationAndDeadline(t *testing.T) {
	business, target := openSQLite(t), openSQLite(t)
	s := migrate(t, target)
	client, err := workflows.NewClient(s)
	check(t, err)
	ref := workflows.NewRef[string, string](definition)
	token := workflows.Token[string]("receipt")
	run, err := client.Start(t.Context(), ref, "existing", workflows.WithClaim(token))
	check(t, err)
	check(t, business.Exec("CREATE TABLE approvals (id integer PRIMARY KEY)").Error)

	type contextKey struct{}
	deadlineCtx, stop := context.WithTimeout(context.WithValue(t.Context(), contextKey{}, "request"), 5*time.Second)
	defer stop()
	deadline, _ := deadlineCtx.Deadline()
	ctx, cancel := context.WithCancelCause(deadlineCtx)
	cancelled := errors.New("request ended after commit")
	defer cancel(nil)

	err = gormstore.Transaction(ctx, business, func(txCtx context.Context, tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO approvals VALUES (1)").Error; err != nil {
			return err
		}
		if err := gormstore.Transaction(txCtx, tx, func(nestedCtx context.Context, _ *gorm.DB) error {
			return gormstore.AfterCommit(nestedCtx, func(commitCtx context.Context) error {
				assertCount(t, business, "approvals", 1)
				if got, ok := commitCtx.Deadline(); !ok || !got.Equal(deadline) {
					t.Errorf("commit deadline = %v (%v), want %v", got, ok, deadline)
				}
				if got := commitCtx.Value(contextKey{}); got != "request" {
					t.Errorf("commit context value = %v", got)
				}
				cancel(cancelled)
				if !errors.Is(context.Cause(commitCtx), cancelled) {
					t.Errorf("commit context cause = %v, want %v", context.Cause(commitCtx), cancelled)
				}
				return nil
			})
		}); err != nil {
			return err
		}
		if err := gormstore.StartAfterCommit(txCtx, client, ref, "fresh"); err != nil {
			return err
		}
		if err := gormstore.StartOnceAfterCommit(txCtx, client, ref, workflows.UniqueKey{Value: "unique"}, "fresh"); err != nil {
			return err
		}
		return gormstore.SignalAfterCommit(txCtx, client, workflows.Signal[string]{
			RunID: run.ID(), Token: token, MessageID: "event", Value: "approval",
		})
	})
	if !errors.Is(err, gormstore.ErrAfterCommit) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Transaction error = %v, want a post-commit cancellation", err)
	}
	assertCount(t, business, "approvals", 1)
	assertCount(t, target, "workflow_runs", 1)
	assertCount(t, target, "workflow_signals", 0)
}

func TestExplicitAfterCommitRejectsUnmanagedTransaction(t *testing.T) {
	db := openSQLite(t)
	tx := db.WithContext(t.Context()).Begin()
	check(t, tx.Error)
	defer tx.Rollback()
	called := false
	err := gormstore.Transaction(t.Context(), tx, func(ctx context.Context, _ *gorm.DB) error {
		return gormstore.AfterCommit(ctx, func(context.Context) error {
			called = true
			return nil
		})
	})
	if !errors.Is(err, gormstore.ErrAfterCommitUnavailable) || called {
		t.Fatalf("raw transaction accepted callback: called=%v, error=%v", called, err)
	}
}

func TestCrossDatabaseCommandsRunAfterCommit(t *testing.T) {
	business, target := openSQLite(t), openSQLite(t)
	s := migrate(t, target)
	client, err := workflows.NewClient(s)
	check(t, err)
	ref := workflows.NewRef[string, string](definition)
	token := workflows.Token[string]("receipt")
	run, err := client.Start(t.Context(), ref, "existing", workflows.WithClaimRaw(string(token), "second-token"))
	check(t, err)
	signal := workflows.Signal[string]{RunID: run.ID(), Token: token, MessageID: "approved-event", Value: "approved"}
	rejected := errors.New("business write rejected")
	schedule := func(ctx context.Context) error {
		if err := gormstore.StartAfterCommit(ctx, client, ref, "fresh"); err != nil {
			return err
		}
		for range 2 {
			if err := gormstore.StartOnceAfterCommit(ctx, client, ref, workflows.UniqueKey{Value: "dedupe"}, "unique"); err != nil {
				return err
			}
			if err := gormstore.SignalAfterCommit(ctx, client, signal); err != nil {
				return err
			}
		}
		return nil
	}
	err = gormstore.Transaction(t.Context(), business, func(ctx context.Context, _ *gorm.DB) error {
		check(t, schedule(ctx))
		return rejected
	})
	if !errors.Is(err, rejected) {
		t.Fatalf("source rollback error = %v", err)
	}
	assertCount(t, target, "workflow_runs", 1)
	assertCount(t, target, "workflow_signals", 0)
	check(t, gormstore.Transaction(t.Context(), business, func(ctx context.Context, _ *gorm.DB) error {
		check(t, schedule(ctx))
		assertCount(t, target, "workflow_runs", 1)
		return nil
	}))
	assertCount(t, target, "workflow_runs", 3)
	assertCount(t, target, "workflow_signals", 1)
}

func TestSharedDatabaseRollsBackBusinessAndWorkflowWritesTogether(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	check(t, db.Exec("CREATE TABLE approvals (id integer PRIMARY KEY)").Error)
	rejected := errors.New("business operation rejected")
	err := gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO approvals (id) VALUES (?)", 1).Error; err != nil {
			return err
		}
		bound := s.WithTx(tx)
		r := request("bound")
		r.Tokens = []string{"approved"}
		if _, err := bound.Create(ctx, r); err != nil {
			return err
		}
		if _, err := bound.Signal(ctx, store.SignalRequest{
			RunID: r.RunID, Token: "approved", MessageID: "event", ReceivedAt: now,
		}); err != nil {
			return err
		}
		return rejected
	})
	if !errors.Is(err, rejected) {
		t.Fatalf("business rollback error = %v", err)
	}
	assertCount(t, db, "approvals", 0)
	assertMissing(t, s, "bound")
	assertCount(t, db, "workflow_signals", 0)
}
