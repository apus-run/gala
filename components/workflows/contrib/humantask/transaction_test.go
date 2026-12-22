package humantask_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

func TestOuterTransactionRollbackAndRetry(t *testing.T) {
	var wakeups []workflows.Wakeup
	f := setup(t, workflows.WithNotifier(workflows.NotifierFunc(func(_ context.Context, wakeup workflows.Wakeup) error {
		wakeups = append(wakeups, wakeup)
		return nil
	})))
	ctx := t.Context()
	f.advance(workflows.StatusWaiting)
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	issued, err := f.tasks.Open(ctx, f.request(humantask.TaskSpec{TaskKey: "review/1/expert", AssigneeID: actor.UserID}))
	check(t, err)
	taskID, runID := issued[0].ID, f.handle.ID()
	req := humantask.SubmitRequest{
		TaskID: taskID, RequestID: "review-42", Action: "approve", Comment: "review complete",
	}
	signals := f.persistence.TableNames().Signals
	assertSignals := func(db *gorm.DB, want int64) {
		t.Helper()
		var got int64
		check(t, db.Table(signals).Where("run_id = ?", runID).Count(&got).Error)
		if got != want {
			t.Fatalf("signal rows = %d, want %d", got, want)
		}
	}
	assertWakeups := func(want int) {
		t.Helper()
		if len(wakeups) != want {
			t.Fatalf("wakeup count = %d, want %d", len(wakeups), want)
		}
	}

	// Start may send a wakeup. Observe only notifications from here onward.
	wakeups = nil
	submit := func(outerErr error) (humantask.Decision, error) {
		t.Helper()
		var decision humantask.Decision
		err := gormstore.Transaction(ctx, f.db, func(txCtx context.Context, tx *gorm.DB) error {
			tasks, err := humantask.New(tx, f.persistence.WithTx(tx), f.client, humantask.WithClock(func() time.Time { return f.now }))
			check(t, err)
			decision, err = tasks.Submit(txCtx, actor, req)
			check(t, err)
			staged, err := tasks.GetTask(txCtx, actor, taskID)
			check(t, err)
			pending, err := tasks.ListDecisions(txCtx, actor.TenantID, runID, humantask.PageRequest{})
			check(t, err)
			if staged.Status != humantask.Submitted || len(pending.Decisions) != 1 {
				t.Fatalf("inside transaction: task status = %s, decisions = %d", staged.Status, len(pending.Decisions))
			}
			assertSignals(tx.WithContext(txCtx), 1)
			assertWakeups(0)
			return outerErr
		})
		return decision, err
	}

	rollback := errors.New("abort outer business transaction")
	aborted, err := submit(rollback)
	wantError(t, err, rollback)
	assertSignals(f.db.WithContext(ctx), 0)
	assertWakeups(0)
	open, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{})
	check(t, err)
	history, err := f.tasks.ListDecisions(ctx, actor.TenantID, runID, humantask.PageRequest{})
	check(t, err)
	if len(open.Tasks) != 1 || open.Tasks[0].ID != taskID || open.Tasks[0].Status != humantask.Open || len(history.Decisions) != 0 {
		t.Fatalf("after rollback: open tasks = %+v, decisions = %+v", open.Tasks, history.Decisions)
	}
	advanced, err := f.worker.Advance(ctx, runID)
	check(t, err)
	if advanced.State != workflows.AdvanceNotDue {
		t.Fatalf("rolled back vote left the run ready: %+v", advanced)
	}
	_, err = f.handle.Result(ctx)
	wantError(t, err, workflows.ErrNotReady)

	// Move the clock to distinguish a freshly committed decision from a stale receipt.
	f.now = f.now.Add(time.Second)
	committed, err := submit(nil)
	check(t, err)
	if committed.RequestID != aborted.RequestID || !committed.SubmittedAt.After(aborted.SubmittedAt) {
		t.Fatalf("retry returned an unexpected receipt: %+v", committed)
	}
	assertSignals(f.db.WithContext(ctx), 1)
	assertWakeups(1)
	if wakeups[0].RunID != runID {
		t.Fatalf("wakeup targets %s, want %s", wakeups[0].RunID, runID)
	}

	f.advance(workflows.StatusCompleted)
	result, err := f.handle.Result(ctx)
	check(t, err)
	history, err = f.tasks.ListDecisions(ctx, actor.TenantID, runID, humantask.PageRequest{})
	check(t, err)
	if result.TaskID != taskID || result.RequestID != req.RequestID || result.ActorID != actor.UserID ||
		result.Action != req.Action || result.Comment != req.Comment || !result.SubmittedAt.Equal(committed.SubmittedAt) ||
		len(history.Decisions) != 1 || history.Decisions[0].RequestID != req.RequestID {
		t.Fatalf("committed result = %+v, decisions = %+v", result, history.Decisions)
	}
	assertWakeups(1)
}
