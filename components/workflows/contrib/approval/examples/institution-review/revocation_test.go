package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/approval/internal/testdatabase"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

func TestConcurrentRevocationAndVote(t *testing.T) {
	for _, revokeFirst := range []bool{true, false} {
		name := "vote first preserves the historical decision"
		if revokeFirst {
			name = "revoke first rejects the pending vote"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			db := testdatabase.Open(t, true)
			a, err := newApp(ctx, db)
			check(t, err)
			worker, err := a.client.NewWorker(review.Bind(a.review))
			check(t, err)
			handle, err := a.client.Start(ctx, review, "v1")
			check(t, err)
			advanced, err := worker.Advance(ctx, handle.ID())
			check(t, err)
			if advanced.Status != workflows.StatusWaiting {
				t.Fatalf("workflow not waiting for reviews: %+v", advanced)
			}
			inbox, err := a.tasks.ListOpen(ctx, asTaskActor(auditor), humantask.PageRequest{})
			check(t, err)
			if len(inbox.Tasks) != 1 {
				t.Fatalf("auditor inbox = %+v", inbox)
			}
			taskID := inbox.Tasks[0].ID
			access, err := a.readMaterial(ctx, auditor, taskID)
			check(t, err)
			if access.Resource != "ledger/v1" {
				t.Fatalf("unexpected disclosure: %+v", access)
			}

			do := func(txCtx context.Context, tx *gorm.DB, revoke bool) error {
				scoped := *a
				scoped.db = tx
				if revoke {
					return scoped.revoke(txCtx, owner, taskID)
				}
				_, err := scoped.cast(txCtx, auditor, taskID, approval.Approve)
				return err
			}

			firstWritten := make(chan struct{})
			releaseFirst := make(chan struct{})
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- gormstore.Transaction(ctx, db, func(txCtx context.Context, tx *gorm.DB) error {
					if err := do(txCtx, tx, revokeFirst); err != nil {
						return err
					}
					close(firstWritten)
					select {
					case <-releaseFirst:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-firstWritten:
			case err := <-firstDone:
				t.Fatalf("first operation did not reach the commit barrier: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			secondBegan := make(chan int, 1)
			secondDone := make(chan error, 1)
			go func() {
				secondDone <- gormstore.Transaction(ctx, db, func(txCtx context.Context, tx *gorm.DB) error {
					var pid int
					if tx.Dialector.Name() == "postgres" {
						if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
							return err
						}
					}
					secondBegan <- pid
					return do(txCtx, tx, !revokeFirst)
				})
			}()
			select {
			case pid := <-secondBegan:
				if pid != 0 {
					waitForDatabaseLock(t, ctx, db, pid)
				}
			case err := <-secondDone:
				t.Fatalf("second operation finished before the commit barrier: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(releaseFirst)
			check(t, <-firstDone)
			secondErr := <-secondDone
			var wantCount int64
			if revokeFirst {
				if !errors.Is(secondErr, approval.ErrForbidden) {
					t.Fatalf("voting after revocation = %v, want forbidden", secondErr)
				}
			} else {
				check(t, secondErr)
				wantCount = 1
			}

			history, err := a.tasks.ListDecisions(ctx, auditor.TenantID, handle.ID(), humantask.PageRequest{})
			check(t, err)
			if int64(len(history.Decisions)) != wantCount || (wantCount == 1 && history.Decisions[0].TaskID != taskID) {
				t.Fatalf("decision history = %+v, want %d", history.Decisions, wantCount)
			}
			var signals int64
			check(t, db.WithContext(ctx).Table(a.persistence.TableNames().Signals).
				Where("run_id = ?", handle.ID()).Count(&signals).Error)
			if signals != wantCount {
				t.Fatalf("signal count = %d, want %d", signals, wantCount)
			}
			if _, err := a.readMaterial(ctx, auditor, taskID); !errors.Is(err, approval.ErrForbidden) {
				t.Fatalf("revoked material access = %v, want forbidden", err)
			}
			if _, err := a.cast(ctx, auditor, taskID, approval.Approve); !errors.Is(err, approval.ErrForbidden) {
				t.Fatalf("revoked receipt or new vote = %v, want forbidden", err)
			}
		})
	}
}

// The second PostgreSQL connection really waits for the first to commit;
// the test does not infer ordering from a sleep or goroutine launch.
func waitForDatabaseLock(t *testing.T, ctx context.Context, db *gorm.DB, pid int) {
	t.Helper()
	ticks := time.NewTicker(5 * time.Millisecond)
	defer ticks.Stop()
	for {
		var waiting bool
		check(t, db.WithContext(ctx).Raw(
			"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = ? AND wait_event_type = 'Lock')",
			pid,
		).Scan(&waiting).Error)
		if waiting {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("backend %d did not wait for the first transaction: %v", pid, ctx.Err())
		case <-ticks.C:
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
