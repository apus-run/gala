package humantask_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

func TestListOpenFiltersCancelledRunsBeforePaging(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	old := openLifecycleTask(f, actor, f.handle.ID(), "old")
	cancelled, err := f.client.Cancel(ctx, f.handle.ID(), "withdrawn")
	check(t, err)
	if !cancelled {
		t.Fatal("run was not cancelled")
	}
	f.now = f.now.Add(time.Second)
	newRun, err := f.client.Start(ctx, ref, "new")
	check(t, err)
	current := openLifecycleTask(f, actor, newRun.ID(), "current")

	page, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{Limit: 1})
	check(t, err)
	if len(page.Tasks) != 1 || page.Tasks[0].ID != current.ID || page.Next != nil {
		t.Fatalf("cancelled task occupied the inbox page: %+v", page)
	}
	_, err = f.tasks.GetOpenTask(ctx, actor, old.ID)
	wantError(t, err, humantask.ErrNotFound)
	_, err = f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: old.ID, RequestID: "old-vote", Action: "approve"})
	wantError(t, err, humantask.ErrClosed)
}

func openLifecycleTask(f *fixture, actor humantask.Actor, runID workflows.RunID, key string) humantask.Task {
	f.t.Helper()
	req := f.request(humantask.TaskSpec{TaskKey: key, AssigneeID: actor.UserID})
	req.RunID, req.TenantID = runID, actor.TenantID
	issued, err := f.tasks.Open(f.t.Context(), req)
	check(f.t, err)
	return issued[0]
}

func TestCancelRunClosesOnlyListedOpenTasks(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.advance(workflows.StatusWaiting)
	owner := humantask.Actor{TenantID: "org", UserID: "expert"}
	remote := humantask.Actor{TenantID: "partner", UserID: "expert"}
	runID := f.handle.ID()
	voted := openLifecycleTask(f, owner, runID, "voted")
	pending := openLifecycleTask(f, owner, runID, "pending")
	partner := openLifecycleTask(f, remote, runID, "partner")
	otherRun, err := f.client.Start(ctx, ref, "other run")
	check(t, err)
	unrelated := openLifecycleTask(f, owner, otherRun.ID(), "unrelated")
	request := humantask.SubmitRequest{TaskID: voted.ID, RequestID: "cast-1", Action: "approve"}
	_, err = f.tasks.Submit(ctx, owner, request)
	check(t, err)

	req := humantask.CancelRunRequest{RunID: runID, Reason: "withdrawn", Tasks: []humantask.CancellationTasks{
		{TenantID: owner.TenantID, TaskIDs: []string{voted.ID, pending.ID, partner.ID, unrelated.ID}},
	}}
	changed, err := f.tasks.CancelRun(ctx, req)
	check(t, err)
	if !changed {
		t.Fatal("first cancellation did not change run")
	}
	run, found, err := f.client.Find(ctx, runID)
	check(t, err)
	if !found || run.Status != workflows.StatusCancelled {
		t.Fatalf("cancelled run = %+v", run)
	}
	assertTaskState(f, owner, pending.ID, humantask.Closed, "run_cancelled")
	assertTaskState(f, owner, voted.ID, humantask.Submitted, "")
	assertTaskState(f, remote, partner.ID, humantask.Open, "")
	assertTaskState(f, owner, unrelated.ID, humantask.Open, "")
	_, err = f.tasks.GetOpenTask(ctx, remote, partner.ID)
	wantError(t, err, humantask.ErrNotFound)

	req.Tasks = []humantask.CancellationTasks{{TenantID: remote.TenantID, TaskIDs: []string{partner.ID}}}
	changed, err = f.tasks.CancelRun(ctx, req)
	check(t, err)
	if changed {
		t.Fatal("repeat cancellation reported a new state transition")
	}
	assertTaskState(f, remote, partner.ID, humantask.Closed, "run_cancelled")
	receipt, err := f.tasks.Submit(ctx, owner, request)
	check(t, err)
	history, err := f.tasks.ListDecisions(ctx, owner.TenantID, runID, humantask.PageRequest{})
	check(t, err)
	if len(history.Decisions) != 1 || receipt.TaskID != voted.ID {
		t.Fatalf("cancellation changed the submitted decision: %+v, %+v", receipt, history)
	}
}

func TestConcurrentCancelAndSubmit(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.advance(workflows.StatusWaiting)
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	task := openLifecycleTask(f, actor, f.handle.ID(), "review")
	start := make(chan struct{})
	cancelErr := make(chan error, 1)
	submitErr := make(chan error, 1)
	go func() {
		<-start
		_, err := f.tasks.CancelRun(ctx, humantask.CancelRunRequest{
			RunID: task.RunID, Reason: "withdrawn",
			Tasks: []humantask.CancellationTasks{{TenantID: actor.TenantID, TaskIDs: []string{task.ID}}},
		})
		cancelErr <- err
	}()
	go func() {
		<-start
		_, err := f.tasks.Submit(ctx, actor, humantask.SubmitRequest{
			TaskID: task.ID, RequestID: "cast-once", Action: "approve",
		})
		submitErr <- err
	}()
	close(start)
	err := <-submitErr
	check(t, <-cancelErr)
	history, readErr := f.tasks.ListDecisions(ctx, actor.TenantID, task.RunID, humantask.PageRequest{})
	check(t, readErr)
	if err == nil {
		assertTaskState(f, actor, task.ID, humantask.Submitted, "")
		if len(history.Decisions) != 1 || history.Decisions[0].RequestID != "cast-once" {
			t.Fatalf("successful submission lost its decision: %+v", history)
		}
	} else {
		wantError(t, err, humantask.ErrClosed)
		assertTaskState(f, actor, task.ID, humantask.Closed, "run_cancelled")
		if len(history.Decisions) != 0 {
			t.Fatalf("cancelled submission wrote a decision: %+v", history)
		}
	}
}

func TestCancelRunRollsBackWithOuterTransaction(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	task := openLifecycleTask(f, actor, f.handle.ID(), "open")
	rollback := errors.New("cancel authorization write rolled back")
	err := gormstore.Transaction(ctx, f.db, func(txCtx context.Context, tx *gorm.DB) error {
		bound, err := humantask.New(tx, f.persistence.WithTx(tx), f.client)
		check(t, err)
		changed, err := bound.CancelRun(txCtx, humantask.CancelRunRequest{
			RunID: task.RunID, Reason: "withdrawn",
			Tasks: []humantask.CancellationTasks{{TenantID: actor.TenantID, TaskIDs: []string{task.ID}}},
		})
		check(t, err)
		if !changed {
			t.Fatal("inner cancellation was not applied")
		}
		closed, err := bound.GetTask(txCtx, actor, task.ID)
		check(t, err)
		if closed.Status != humantask.Closed {
			t.Fatalf("task inside transaction = %+v", closed)
		}
		return rollback
	})
	wantError(t, err, rollback)
	active, err := f.tasks.GetOpenTask(ctx, actor, task.ID)
	check(t, err)
	if active.Status != humantask.Open {
		t.Fatalf("task after outer rollback = %+v", active)
	}
}

func TestReconcileOpenRepairsTerminalTasksAndReportsMissingRun(t *testing.T) {
	f := setup(t)
	if !f.db.Migrator().HasIndex("workflow_tasks", "workflow_tasks_reconcile") {
		t.Fatal("missing reconcile cursor index")
	}
	ctx := t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	partner := humantask.Actor{TenantID: "partner", UserID: "expert"}
	live := openLifecycleTask(f, actor, f.handle.ID(), "live")
	newRun := func() workflows.RunID {
		t.Helper()
		f.now = f.now.Add(time.Second)
		h, err := f.client.Start(ctx, ref, "review")
		check(t, err)
		return h.ID()
	}
	cancel := func(id workflows.RunID) {
		t.Helper()
		ok, err := f.client.Cancel(ctx, id, "outside humantask")
		check(t, err)
		if !ok {
			t.Fatal("cancel did not change run")
		}
	}
	missingRun := newRun()
	missing := openLifecycleTask(f, actor, missingRun, "missing")
	cancel(missingRun)
	pruned, err := f.persistence.Prune(ctx, store.PruneRequest{Before: f.now.Add(time.Second), Limit: 10})
	check(t, err)
	if pruned != 1 {
		t.Fatalf("pruned %d runs, want 1", pruned)
	}
	cancelledRun := newRun()
	stale := openLifecycleTask(f, actor, cancelledRun, "stale")
	otherTenant := openLifecycleTask(f, partner, cancelledRun, "partner")
	cancel(cancelledRun)
	completedRun := newRun()
	unused := openLifecycleTask(f, actor, completedRun, "unused")
	voted := openLifecycleTask(f, actor, completedRun, "voted")
	_, err = f.worker.Advance(ctx, completedRun)
	check(t, err)
	_, err = f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: voted.ID, RequestID: "accept", Action: "approve"})
	check(t, err)
	advanced, err := f.worker.Advance(ctx, completedRun)
	check(t, err)
	if advanced.Status != workflows.StatusCompleted {
		t.Fatalf("completion result = %+v", advanced)
	}
	changed, err := f.tasks.CancelRun(ctx, humantask.CancelRunRequest{
		RunID: completedRun, Reason: "too late",
		Tasks: []humantask.CancellationTasks{{TenantID: actor.TenantID, TaskIDs: []string{unused.ID}}},
	})
	wantError(t, err, humantask.ErrClosed)
	if changed {
		t.Fatal("completed run was marked cancelled")
	}
	assertTaskState(f, actor, unused.ID, humantask.Open, "")

	var cursor humantask.Cursor
	for i, wantClosed := range []int64{0, 0, 1, 1} {
		page, err := f.tasks.ReconcileOpen(ctx, actor.TenantID, humantask.PageRequest{After: cursor, Limit: 1})
		check(t, err)
		if page.Scanned != 1 || page.Closed != wantClosed {
			t.Fatalf("page %d = %+v", i, page)
		}
		if i == 1 {
			if len(page.MissingRuns) != 1 || page.MissingRuns[0] != missingRun {
				t.Fatalf("orphan report = %+v", page)
			}
		} else if len(page.MissingRuns) != 0 {
			t.Fatalf("unexpected missing runs on page %d: %+v", i, page)
		}
		if i < 3 {
			if page.Next == nil {
				t.Fatalf("cursor stopped at page %d", i)
			}
			cursor = *page.Next
		} else if page.Next != nil {
			t.Fatalf("last page has a cursor: %+v", page)
		}
	}
	assertTaskState(f, actor, live.ID, humantask.Open, "")
	assertTaskState(f, actor, missing.ID, humantask.Open, "")
	assertTaskState(f, partner, otherTenant.ID, humantask.Open, "")
	assertTaskState(f, actor, stale.ID, humantask.Closed, "run_cancelled")
	assertTaskState(f, actor, unused.ID, humantask.Closed, "run_completed")
	assertTaskState(f, actor, voted.ID, humantask.Submitted, "")
	repeated, err := f.tasks.ReconcileOpen(ctx, actor.TenantID, humantask.PageRequest{})
	check(t, err)
	if repeated.Closed != 0 || repeated.Scanned != 2 {
		t.Fatalf("repeat reconcile = %+v", repeated)
	}
	inbox, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{})
	check(t, err)
	if len(inbox.Tasks) != 1 || inbox.Tasks[0].ID != live.ID {
		t.Fatalf("inbox after reconcile = %+v", inbox)
	}
}

func TestReconcileOpenReportsRetryableFailedRuns(t *testing.T) {
	f := setup(t)
	ctx := f.t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	task := openLifecycleTask(f, actor, f.handle.ID(), "failed")
	worker, err := f.client.NewWorker(ref.Bind(func(*workflows.Run, string) (humantask.Decision, error) {
		return humantask.Decision{}, errors.New("review worker failed")
	}))
	check(t, err)
	advanced, err := worker.Advance(ctx, task.RunID)
	check(t, err)
	if advanced.Status != workflows.StatusFailed {
		t.Fatalf("failure result = %+v", advanced)
	}

	page, err := f.tasks.ReconcileOpen(ctx, actor.TenantID, humantask.PageRequest{})
	check(t, err)
	if page.Scanned != 1 || page.Closed != 0 || len(page.FailedRuns) != 1 || page.FailedRuns[0] != task.RunID {
		t.Fatalf("failed run report = %+v", page)
	}
	assertTaskState(f, actor, task.ID, humantask.Open, "")
	_, err = f.tasks.GetOpenTask(ctx, actor, task.ID)
	wantError(t, err, humantask.ErrNotFound)
}

func assertTaskState(f *fixture, actor humantask.Actor, taskID string, status humantask.Status, reason string) {
	f.t.Helper()
	task, err := f.tasks.GetTask(f.t.Context(), actor, taskID)
	check(f.t, err)
	if task.Status != status || task.CloseReason != reason {
		f.t.Fatalf("task %s = %s (%s), want %s (%s)", taskID, task.Status, task.CloseReason, status, reason)
	}
}
