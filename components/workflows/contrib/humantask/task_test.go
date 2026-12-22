package humantask_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var ref = workflows.NewRef[string, humantask.Decision](workflows.DefinitionKey{Name: "task-test", Version: 1})
var token = workflows.Token[humantask.Decision]("task-test/decision")

type fixture struct {
	t            *testing.T
	now          time.Time
	signalOffset time.Duration
	db           *gorm.DB
	persistence  *gormstore.Store
	client       *workflows.Client
	worker       *workflows.Worker
	tasks        *humantask.Service
	handle       workflows.Handle[humantask.Decision]
}

func setup(t *testing.T, opts ...workflows.ClientOption) *fixture {
	t.Helper()
	db := testDatabase(t)
	f := &fixture{t: t, db: db, now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return f.now }
	persistence, err := gormstore.New(db)
	check(t, err)
	check(t, persistence.Migrate(t.Context()))
	f.persistence = persistence
	clockOpt := workflows.WithClock(func() time.Time { return clock().Add(f.signalOffset) })
	f.client, err = workflows.NewClient(persistence, append([]workflows.ClientOption{clockOpt}, opts...)...)
	check(t, err)
	f.tasks, err = humantask.New(db, persistence, f.client, humantask.WithClock(clock))
	check(t, err)
	check(t, f.tasks.Migrate(t.Context()))
	for _, table := range []string{"workflow_tasks", "workflow_decisions"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("missing table %s", table)
		}
	}
	f.worker, err = f.client.NewWorker(ref.Bind(func(run *workflows.Run, _ string) (humantask.Decision, error) {
		return run.WaitFor("decision", token)
	}))
	check(t, err)
	if !db.Migrator().HasConstraint("workflow_decisions", "fk_workflow_decisions_task") {
		t.Fatal("missing workflow_decisions foreign key")
	}
	f.handle, err = f.client.Start(t.Context(), ref, "review")
	check(t, err)
	return f
}

func testDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	config := func() *gorm.Config { return &gorm.Config{Logger: logger.Discard} }
	dsn := os.Getenv("WORKFLOWS_HUMANTASK_POSTGRES_DSN")
	if dsn == "" {
		db, err := gorm.Open(sqlite.Open("file::memory:?_pragma=foreign_keys(1)"), config())
		check(t, err)
		sql, err := db.DB()
		check(t, err)
		sql.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sql.Close() })
		return db
	}

	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		t.Fatal("WORKFLOWS_HUMANTASK_POSTGRES_DSN must be a PostgreSQL URL")
	}
	admin, err := gorm.Open(postgres.Open(dsn), config())
	check(t, err)
	adminPool, err := admin.DB()
	check(t, err)
	t.Cleanup(func() { _ = adminPool.Close() })
	schema := "humantask_test_" + strings.ToLower(rand.Text())
	check(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { check(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })

	params := parsed.Query()
	params.Set("search_path", schema)
	parsed.RawQuery = params.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), config())
	check(t, err)
	sql, err := db.DB()
	check(t, err)
	t.Cleanup(func() { _ = sql.Close() })
	return db
}

func (f *fixture) advance(status workflows.Status) {
	f.t.Helper()
	result, err := f.worker.Advance(f.t.Context(), f.handle.ID())
	check(f.t, err)
	if result.Status != status {
		f.t.Fatalf("Advance status = %s, want %s", result.Status, status)
	}
}

func (f *fixture) request(specs ...humantask.TaskSpec) humantask.OpenRequest {
	return humantask.OpenRequest{
		TenantID: "org", RunID: f.handle.ID(), Token: token,
		DeadlineAt: f.now.Add(time.Hour), Tasks: specs,
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err, expected error) {
	t.Helper()
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
}

func TestSubmitRollbackWhenTokenIsNotReady(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	spec := f.request(humantask.TaskSpec{TaskKey: "review/1/expert", AssigneeID: actor.UserID})
	tasks, err := f.tasks.Open(ctx, spec)
	check(t, err)
	req := humantask.SubmitRequest{TaskID: tasks[0].ID, RequestID: "request-1", Action: "approve", Data: []byte(`{"score": 7, "note": "ok"}`)}
	_, err = f.tasks.Submit(ctx, humantask.Actor{TenantID: "other", UserID: actor.UserID}, req)
	wantError(t, err, humantask.ErrNotFound)
	_, err = f.tasks.Submit(ctx, humantask.Actor{TenantID: actor.TenantID, UserID: "another"}, req)
	wantError(t, err, humantask.ErrForbidden)
	_, err = f.tasks.Submit(ctx, actor, req)
	wantError(t, err, humantask.ErrNotReady)
	task, err := f.tasks.GetTask(ctx, actor, req.TaskID)
	check(t, err)
	history, err := f.tasks.ListDecisions(ctx, actor.TenantID, f.handle.ID(), humantask.PageRequest{})
	check(t, err)
	if task.Status != humantask.Open || len(history.Decisions) != 0 {
		t.Fatalf("unaccepted submission changed task to %q and wrote %d decisions", task.Status, len(history.Decisions))
	}

	f.advance(workflows.StatusWaiting)
	decision, err := f.tasks.Submit(ctx, actor, req)
	check(t, err)
	f.advance(workflows.StatusCompleted)
	received, err := f.handle.Result(ctx)
	check(t, err)
	if received.TaskID != task.ID || received.ActorID != actor.UserID || !json.Valid(received.Data) {
		t.Fatalf("workflow received %+v", received)
	}
	req.Data = []byte(`{"note":"ok","score":7}`)
	retry, err := f.tasks.Submit(ctx, actor, req)
	check(t, err)
	if !retry.SubmittedAt.Equal(decision.SubmittedAt) {
		t.Fatalf("retry wrote another decision: %v", retry.SubmittedAt)
	}
	req.Action = "reject"
	_, err = f.tasks.Submit(ctx, actor, req)
	wantError(t, err, humantask.ErrConflict)
	reopened, err := f.tasks.Open(ctx, spec)
	check(t, err)
	if reopened[0].ID != task.ID || reopened[0].Status != humantask.Submitted {
		t.Fatalf("reopen changed the original task: %+v", reopened[0])
	}
}

func TestOpenBatchConflictRollsBackAndListHonorsDeadline(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	req := f.request(
		humantask.TaskSpec{TaskKey: "review/1/b", AssigneeID: actor.UserID},
		humantask.TaskSpec{TaskKey: "review/1/c", AssigneeID: actor.UserID},
	)
	tasks, err := f.tasks.Open(ctx, req)
	check(t, err)
	conflict := req
	conflict.Tasks = []humantask.TaskSpec{
		{TaskKey: "review/1/a", AssigneeID: actor.UserID},
		{TaskKey: "review/1/b", AssigneeID: "different"},
	}
	_, err = f.tasks.Open(ctx, conflict)
	wantError(t, err, humantask.ErrConflict)
	first, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{Limit: 1})
	check(t, err)
	if len(first.Tasks) != 1 || first.Next == nil {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{After: *first.Next, Limit: 1})
	check(t, err)
	if len(second.Tasks) != 1 || second.Next != nil || first.Tasks[0].ID == second.Tasks[0].ID {
		t.Fatalf("unexpected second page: %+v", second)
	}
	close := humantask.CloseRequest{TenantID: actor.TenantID, RunID: f.handle.ID(), TaskIDs: []string{tasks[0].ID}, Reason: "round ended"}
	check(t, f.tasks.CloseOpen(ctx, close))
	check(t, f.tasks.CloseOpen(ctx, close))
	_, err = f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: tasks[0].ID, RequestID: "closed", Action: "approve"})
	wantError(t, err, humantask.ErrClosed)
	f.now = f.now.Add(2 * time.Hour)
	expired, err := f.tasks.ListOpen(ctx, actor, humantask.PageRequest{})
	check(t, err)
	if len(expired.Tasks) != 0 {
		t.Fatalf("expired tasks in inbox: %+v", expired.Tasks)
	}
	_, err = f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: tasks[1].ID, RequestID: "expired", Action: "approve"})
	wantError(t, err, humantask.ErrExpired)
}

func TestConcurrentDecisionsAcceptOne(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.advance(workflows.StatusWaiting)
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	tasks, err := f.tasks.Open(ctx, f.request(humantask.TaskSpec{TaskKey: "review", AssigneeID: actor.UserID}))
	check(t, err)
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for _, action := range []string{"approve", "reject"} {
		group.Go(func() {
			<-start
			_, err := f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: tasks[0].ID, RequestID: action, Action: action})
			results <- err
		})
	}
	close(start)
	group.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else {
			wantError(t, err, humantask.ErrConflict)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d decisions, want one", accepted)
	}
	f.advance(workflows.StatusCompleted)
	history, err := f.tasks.ListDecisions(ctx, actor.TenantID, f.handle.ID(), humantask.PageRequest{})
	check(t, err)
	decision, err := f.handle.Result(ctx)
	check(t, err)
	if len(history.Decisions) != 1 || history.Decisions[0].Action != decision.Action {
		t.Fatalf("workflow chose %q with history %+v", decision.Action, history.Decisions)
	}
}

func TestSubmitRollsBackIfSignalTimestampIsPastDeadline(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.advance(workflows.StatusWaiting)
	actor := humantask.Actor{TenantID: "org", UserID: "expert"}
	tasks, err := f.tasks.Open(ctx, f.request(humantask.TaskSpec{TaskKey: "review", AssigneeID: actor.UserID}))
	check(t, err)
	// The task timestamp passes the initial check, but by enqueue time the
	// workflow clock has advanced past the deadline.
	f.now = f.now.Add(time.Hour - time.Millisecond)
	f.signalOffset = 2 * time.Millisecond
	_, err = f.tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: tasks[0].ID, RequestID: "late", Action: "approve"})
	wantError(t, err, humantask.ErrExpired)
	task, err := f.tasks.GetTask(ctx, actor, tasks[0].ID)
	check(t, err)
	history, err := f.tasks.ListDecisions(ctx, actor.TenantID, f.handle.ID(), humantask.PageRequest{})
	check(t, err)
	if task.Status != humantask.Open || len(history.Decisions) != 0 {
		t.Fatalf("late submission changed task to %q and wrote %d decisions", task.Status, len(history.Decisions))
	}
}
