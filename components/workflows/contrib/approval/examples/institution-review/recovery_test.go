package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/approval/internal/testdatabase"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

const (
	crashApply         = "application-committed-before-journal"
	crashNotify        = "revision-committed-before-notification"
	crashApplyCode     = 86
	crashNotifyCode    = 87
	notificationMarker = "T08 notifier entered"
)

func TestT08CrashAfterApplicationBeforeJournal(t *testing.T) {
	f := prepareRevision(t)
	ctx := t.Context()
	check(t, f.app.submitRevision(ctx, f.revision.ID, "v2"))
	check(t, f.advance(ctx))
	check(t, f.vote(ctx, auditor, approval.Approve, approval.OpenState))
	check(t, f.vote(ctx, expert, approval.Approve, approval.Approved))
	expected := grantsForVersion(t, f.app.db, "v2")
	assertApplicationCount(t, f.app.db, 0)

	f.crash(t, crashApply, crashApplyCode)
	assertApplication(t, f.app.db, expected[0].RoundID)
	if journalContainsApply(t, f.app.client, f.handle.ID()) {
		t.Fatal("crashed worker recorded apply after the business commit")
	}

	recovered := reopenForRecovery(t, f.connection)
	var reapplies atomic.Int32
	observeAttempt := func(next workflows.StepFunc) workflows.StepFunc {
		return func(ctx context.Context, info workflows.StepInfo) (any, error) {
			if attempt, ok := workflows.CurrentAttempt(ctx); ok && attempt.Step.ID == "apply" && !info.Replayed {
				reapplies.Add(1)
			}
			return next(ctx, info)
		}
	}
	runRecoveryScan(t, recovered, f.handle.ID(), workflows.StatusCompleted, nil, workflows.WithStepMiddleware(observeAttempt))
	if got := reapplies.Load(); got != 1 {
		t.Fatalf("business Step executions after restart = %d, want 1", got)
	}
	if !journalContainsApply(t, recovered.client, f.handle.ID()) {
		t.Fatal("restart did not record the completed Step")
	}
	assertApplication(t, recovered.db, expected[0].RoundID)
	handle := recovered.client.Attach(review, f.handle.ID())
	result, err := handle.Result(ctx)
	check(t, err)
	if result != "v2" {
		t.Fatalf("recovered result = %q", result)
	}
	if actual := grantsForVersion(t, recovered.db, "v2"); !sameTasks(expected, actual) {
		t.Fatalf("replaying the apply Step changed task IDs: before %v, after %v", taskIDs(expected), taskIDs(actual))
	}
}

func TestT08CrashAfterCommitBeforeNotification(t *testing.T) {
	f := prepareRevision(t)
	ctx := t.Context()
	runID := f.handle.ID()
	assertApplicationCount(t, f.app.db, 0)
	signalsBefore := signalCount(t, f.app, runID)
	f.crash(t, crashNotify, crashNotifyCode)

	task, err := f.app.tasks.GetTask(ctx, asTaskActor(owner), f.revision.ID)
	check(t, err)
	var material caseVersion
	check(t, f.app.db.WithContext(ctx).Where("id = ?", caseID).Take(&material).Error)
	history, err := f.app.tasks.ListDecisions(ctx, owner.TenantID, runID, humantask.PageRequest{})
	check(t, err)
	if material.Version != "v2" || task.Status != humantask.Submitted || len(history.Decisions) != 1 ||
		history.Decisions[0].TaskID != task.ID || history.Decisions[0].Action != "resubmit" {
		t.Fatalf("crash left an incomplete commit: material=%q task=%s decisions=%+v", material.Version, task.Status, history.Decisions)
	}
	if got := signalCount(t, f.app, runID); got != signalsBefore+1 {
		t.Fatalf("committed signals = %d, want %d", got, signalsBefore+1)
	}
	if rows := grantsForVersion(t, f.app.db, "v2"); len(rows) != 0 {
		t.Fatalf("new review tasks existed before recovery: %+v", rows)
	}

	recovered := reopenForRecovery(t, f.connection)
	token := approval.Token(runID, "proposal", 2)
	runRecoveryScan(t, recovered, runID, workflows.StatusWaiting, inboxAt(recovered, token, 1))
	rows := grantsForVersion(t, recovered.db, "v2")
	if len(rows) != 3 {
		t.Fatalf("recovery dispatched %d seats, want 3", len(rows))
	}
	wait, found, err := recovered.client.WaitingFor(ctx, token)
	check(t, err)
	if !found || wait.RunID != runID || wait.Sequence != 1 {
		t.Fatalf("new round did not wait for its first opinion: %+v, found=%t", wait, found)
	}
	for _, seat := range stages[2].Seats {
		page, err := recovered.tasks.ListOpen(ctx, asTaskActor(seat.Actor), humantask.PageRequest{})
		check(t, err)
		if len(page.Tasks) != 1 || page.Tasks[0].RunID != runID {
			t.Fatalf("seat %q did not recover exactly one task: %+v", seat.Key, page)
		}
		matched := false
		for _, row := range rows {
			if row.TaskID == page.Tasks[0].ID && row.TenantID == seat.Actor.TenantID && row.UserID == seat.Actor.UserID &&
				row.MemberRef == seat.Actor.MemberRef && !row.Revoked && !row.AccessRevoked {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("seat %q has no matching V2 grant for %s", seat.Key, page.Tasks[0].ID)
		}
	}
	// Drive the handler through replay once more. Later opinions are a
	// normal replay trigger, so dispatch must retain all recovered task IDs.
	d := demonstration{app: recovered, handle: f.handle, out: io.Discard}
	check(t, d.vote(ctx, auditor, approval.Approve, approval.OpenState))
	runRecoveryScan(t, recovered, runID, workflows.StatusWaiting, inboxAt(recovered, token, 2))
	current := grantsForVersion(t, recovered.db, "v2")
	if !sameTasks(rows, current) {
		t.Fatalf("replay duplicated or lost tasks: before %v, after %v", taskIDs(rows), taskIDs(current))
	}
	assertApplicationCount(t, recovered.db, 0)
}

type recoveryFixture struct {
	demonstration
	connection testdatabase.Connection
	revision   humantask.Task
}

func prepareRevision(t *testing.T, opts ...workflows.StartOption) recoveryFixture {
	t.Helper()
	ctx := t.Context()
	db, connection := testdatabase.OpenPersistent(t)
	app, err := newApp(ctx, db)
	check(t, err)
	worker, err := app.client.NewWorker(review.Bind(app.review))
	check(t, err)
	handle, err := app.client.Start(ctx, review, "v1", opts...)
	check(t, err)
	d := demonstration{app: app, worker: worker, handle: handle, out: io.Discard}
	check(t, d.advance(ctx))
	check(t, d.vote(ctx, auditor, approval.Approve, approval.OpenState))
	check(t, d.vote(ctx, lawyer, approval.Approve, approval.Approved))
	check(t, d.advance(ctx))
	check(t, d.vote(ctx, expert, approval.Approve, approval.Approved))
	check(t, d.advance(ctx))
	check(t, d.vote(ctx, auditor, approval.Return, approval.OpenState))
	check(t, d.vote(ctx, expert, approval.Return, approval.Returned))
	check(t, d.advance(ctx))
	revision, err := d.pending(ctx, owner)
	check(t, err)
	return recoveryFixture{demonstration: d, connection: connection, revision: revision}
}

func (f recoveryFixture) crash(t *testing.T, window string, exitCode int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	binary, err := os.Executable()
	check(t, err)
	child := exec.CommandContext(ctx, binary, "-test.run=^TestT08CrashHelper$")
	child.Env = append(os.Environ(),
		"GALA_T08_WINDOW="+window,
		"GALA_T08_DIALECT="+f.connection.Dialect,
		"GALA_T08_DSN="+f.connection.DSN,
		"GALA_T08_RUN="+string(f.handle.ID()),
		"GALA_T08_TASK="+f.revision.ID,
	)
	out, err := child.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != exitCode || !strings.Contains(string(out), window) {
		t.Fatalf("child did not exit at %s (want code %d): %v\n%s", window, exitCode, err, out)
	}
	if strings.Contains(string(out), notificationMarker) {
		t.Fatalf("notifier ran before the injected exit:\n%s", out)
	}
}

func TestT08CrashHelper(t *testing.T) {
	window := os.Getenv("GALA_T08_WINDOW")
	if window == "" {
		t.Skip("subprocess only")
	}
	if window != crashApply && window != crashNotify {
		t.Fatal("unknown T08 crash window")
	}
	ctx := t.Context()
	db, err := (testdatabase.Connection{Dialect: os.Getenv("GALA_T08_DIALECT"), DSN: os.Getenv("GALA_T08_DSN")}).Open()
	check(t, err)
	a := connectRecoveryApp(t, db, workflows.WithNotifier(workflows.NotifierFunc(func(context.Context, workflows.Wakeup) error {
		fmt.Fprintln(os.Stdout, notificationMarker)
		return nil
	})))
	switch window {
	case crashApply:
		killAfterApply := func(next workflows.StepFunc) workflows.StepFunc {
			return func(ctx context.Context, info workflows.StepInfo) (any, error) {
				value, err := next(ctx, info)
				attempt, live := workflows.CurrentAttempt(ctx)
				applied, _ := value.(bool)
				if err == nil && applied && live && attempt.Step.ID == "apply" && !info.Replayed {
					fmt.Fprintln(os.Stdout, crashApply)
					os.Exit(crashApplyCode)
				}
				return value, err
			}
		}
		worker, err := a.client.NewWorker(review.Bind(a.review),
			workflows.WithLeaseTTL(2*time.Second), workflows.WithStepMiddleware(killAfterApply))
		check(t, err)
		_, err = worker.Advance(ctx, workflows.RunID(os.Getenv("GALA_T08_RUN")))
		check(t, err)
	case crashNotify:
		err := gormstore.Transaction(ctx, db, func(txCtx context.Context, tx *gorm.DB) error {
			// Register before the nested submission's wakeup. This runs
			// after the real commit and before the notifier callback.
			if err := gormstore.AfterCommit(txCtx, func(context.Context) error {
				fmt.Fprintln(os.Stdout, crashNotify)
				os.Exit(crashNotifyCode)
				return nil
			}); err != nil {
				return err
			}
			bound := *a
			bound.db = tx
			return bound.submitRevision(txCtx, os.Getenv("GALA_T08_TASK"), "v2")
		})
		check(t, err)
	}
	t.Fatal("crash hook was not reached")
}

func connectRecoveryApp(t *testing.T, db *gorm.DB, opts ...workflows.ClientOption) *app {
	t.Helper()
	pool, err := db.DB()
	check(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetMaxOpenConns(2)
	persistence, err := gormstore.New(db)
	check(t, err)
	client, err := workflows.NewClient(persistence, opts...)
	check(t, err)
	tasks, err := humantask.New(db, persistence, client)
	check(t, err)
	approvals, err := approval.New(db, persistence, client)
	check(t, err)
	return &app{db: db, persistence: persistence, client: client, tasks: tasks, approvals: approvals}
}

func reopenForRecovery(t *testing.T, connection testdatabase.Connection) *app {
	t.Helper()
	db, err := connection.Open()
	check(t, err)
	return connectRecoveryApp(t, db)
}

func inboxAt(a *app, token workflows.Token[humantask.Decision], sequence uint64) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		wait, found, err := a.client.WaitingFor(ctx, token)
		return found && wait.Sequence == sequence, err
	}
}

func runRecoveryScan(t *testing.T, a *app, id workflows.RunID, want workflows.Status, reached func(context.Context) (bool, error), opts ...workflows.WorkerOption) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	worker, err := a.client.NewWorker(review.Bind(a.review),
		append([]workflows.WorkerOption{workflows.WithSweepInterval(20 * time.Millisecond), workflows.WithConcurrency(1)}, opts...)...)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("recovery scanner stopped: %v", err)
		}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("recovery scan did not reach %s: %v", want, ctx.Err())
		case <-ticker.C:
			current, found, err := a.client.Find(ctx, id)
			check(t, err)
			if found && current.Status == want {
				if reached == nil {
					return
				}
				ok, err := reached(ctx)
				check(t, err)
				if ok {
					// The wait entry is written before the new waiting state
					// commits. Do not cancel a Worker still finishing.
					latest, found, err := a.client.Find(ctx, id)
					check(t, err)
					if found && latest.Status == want {
						return
					}
				}
			}
		}
	}
}

func signalCount(t *testing.T, a *app, id workflows.RunID) int64 {
	t.Helper()
	var count int64
	check(t, a.db.WithContext(t.Context()).Table(a.persistence.TableNames().Signals).Where("run_id = ?", id).Count(&count).Error)
	return count
}

func journalContainsApply(t *testing.T, client *workflows.Client, id workflows.RunID) bool {
	t.Helper()
	for after := uint64(0); ; {
		page, err := client.Journal(t.Context(), id, workflows.PageRequest{After: after, Limit: 50})
		check(t, err)
		for _, entry := range page.Entries {
			if entry.Key.Kind == store.OperationStep && entry.Key.ID == "apply" && entry.Status == store.EntryComplete {
				return true
			}
		}
		if page.NextAfter == 0 {
			return false
		}
		after = page.NextAfter
	}
}

func assertApplicationCount(t *testing.T, db *gorm.DB, want int64) {
	t.Helper()
	var count int64
	check(t, db.WithContext(t.Context()).Model(&appliedReview{}).Count(&count).Error)
	if count != want {
		t.Fatalf("business application rows = %d, want %d", count, want)
	}
}

func assertApplication(t *testing.T, db *gorm.DB, roundID string) {
	t.Helper()
	assertApplicationCount(t, db, 1)
	var applied appliedReview
	check(t, db.WithContext(t.Context()).Take(&applied).Error)
	if applied.CaseID != caseID || applied.RoundID != roundID || applied.Version != "v2" {
		t.Fatalf("applied review = %+v", applied)
	}
}

func grantsForVersion(t *testing.T, db *gorm.DB, version string) []grant {
	t.Helper()
	var rows []grant
	check(t, db.WithContext(t.Context()).Where("case_id = ? AND version = ?", caseID, version).
		Order("task_id").Find(&rows).Error)
	return rows
}

func taskIDs(rows []grant) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.TaskID)
	}
	return ids
}

func sameTasks(a, b []grant) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].TaskID != b[i].TaskID || a[i].RoundID != b[i].RoundID {
			return false
		}
	}
	return true
}
