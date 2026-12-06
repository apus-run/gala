package gormstore_test

import (
	"context"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestWorkflowResumesFromSQLiteAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "persistent.db")
	ref := workflows.NewRef[string, string](definition)
	token := workflows.Token[string]("expense/receipt")
	var loads int
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, expense string) (string, error) {
		loaded, err := run.Step("load", func(context.Context) (string, error) {
			loads++
			return expense, nil
		})
		if err != nil {
			return "", err
		}
		read := func(scope *workflows.Run) (string, error) {
			return scope.Inbox("receipts", token).Next("read", workflows.WithWaitDeadline(scope.CreatedAt().Add(24*time.Hour)))
		}
		var approval string
		err = run.Parallel("review", workflows.Branch{Name: "approval", Handle: func(child *workflows.Run) error {
			value, err := read(child.Scope("delivery"))
			approval = value
			return err
		}})
		if err != nil {
			return "", err
		}
		receipt, err := read(run.Scope("delivery"))
		return loaded + ": " + approval + "/" + receipt, err
	}))
	var id workflows.RunID
	var deadline time.Time
	t.Run("start and suspend", func(t *testing.T) {
		s := migrate(t, openSQLiteFile(t, path))
		client, err := workflows.NewClient(s)
		check(t, err)
		started, err := client.StartOnce(t.Context(), ref, workflows.UniqueKey{Value: "invoice-47"}, "invoice-47",
			workflows.WithClaim(token))
		check(t, err)
		id = started.Run.ID()
		worker, err := workflows.NewWorker(s, registry)
		check(t, err)
		result, err := worker.Advance(t.Context(), id)
		check(t, err)
		if result.Status != workflows.StatusWaiting || result.WakeAt.IsZero() {
			t.Fatalf("first Advance = %+v", result)
		}
		deadline = result.WakeAt
	})
	t.Run("persist duplicate callbacks", func(t *testing.T) {
		db := openSQLiteFile(t, path)
		s, err := gormstore.New(db)
		check(t, err)
		client, err := workflows.NewClient(s)
		check(t, err)
		req := workflows.Signal[string]{RunID: id, Token: token, MessageID: "receipt-47", Value: "approved"}
		res, err := client.Signal(t.Context(), req)
		check(t, err)
		if res.Kind != workflows.SignalStored || !res.Ready {
			t.Fatalf("first delivery = %+v", res)
		}
		req.Value = "duplicate"
		res, err = client.Signal(t.Context(), req)
		check(t, err)
		if res.Kind != workflows.SignalDuplicate || res.Sequence != 1 {
			t.Fatalf("duplicate delivery = %+v", res)
		}
		assertCount(t, db, "workflow_signals", 1)
	})
	t.Run("switch readers after replay", func(t *testing.T) {
		s, err := gormstore.New(openSQLiteFile(t, path))
		check(t, err)
		restarted, err := workflows.NewWorker(s, registry)
		check(t, err)
		res, err := restarted.Advance(t.Context(), id)
		check(t, err)
		if res.Status != workflows.StatusWaiting {
			t.Fatalf("restarted worker Advance = %+v", res)
		}
		wait, found, err := s.WaitingFor(t.Context(), string(token))
		check(t, err)
		if !found || wait.Sequence != 2 || !wait.Deadline.Equal(deadline) {
			t.Fatalf("follow-up wait = %+v, found = %v", wait, found)
		}
	})
	t.Run("resume without a notification", func(t *testing.T) {
		s, err := gormstore.New(openSQLiteFile(t, path))
		check(t, err)
		client, err := workflows.NewClient(s)
		check(t, err)
		delivered, err := client.Signal(t.Context(), workflows.Signal[string]{
			RunID: id, Token: token, MessageID: "receipt-48", Value: "received",
		})
		check(t, err)
		if delivered.Kind != workflows.SignalStored || !delivered.Ready || delivered.Sequence != 2 {
			t.Fatalf("follow-up delivery = %+v", delivered)
		}
		restarted, err := workflows.NewWorker(s, registry)
		check(t, err)
		res, err := restarted.Advance(t.Context(), id)
		check(t, err)
		if res.Status != workflows.StatusCompleted {
			t.Fatalf("restarted worker Advance = %+v", res)
		}
		result, err := client.Attach(ref, id).Result(t.Context())
		check(t, err)
		if loads != 1 || result != "invoice-47: approved/received" {
			t.Fatalf("reloaded result = %q, load executions = %d", result, loads)
		}
	})
}

func TestStartMergesAttributesForQueries(t *testing.T) {
	client, err := workflows.NewClient(migrate(t, openSQLite(t)))
	check(t, err)
	ref := workflows.NewRef[string, string](definition)
	attrs := map[string]string{"tenant_id": "acme", "stage": "draft"}
	tenant := workflows.WithAttributes(attrs)
	attrs["tenant_id"] = "other"
	handle, err := client.Start(t.Context(), ref, "invoice", tenant,
		workflows.WithAttributes(map[string]string{"order_id": "47", "stage": "submitted"}),
		workflows.WithAttributes(nil))
	check(t, err)
	run, found, err := client.Find(t.Context(), handle.ID())
	check(t, err)
	want := map[string]string{"tenant_id": "acme", "order_id": "47", "stage": "submitted"}
	if !found || !maps.Equal(run.Attributes, want) {
		t.Fatalf("started attributes = %v, want %v", run.Attributes, want)
	}
	page, err := client.List(t.Context(), workflows.Filter{Attributes: map[string]string{"tenant_id": "acme"}})
	check(t, err)
	if len(page.Runs) != 1 || page.Runs[0].ID != handle.ID() {
		t.Fatalf("tenant query = %+v", page)
	}
}

func TestWorkflowBackoffAfterReadySignalCannotBeRecorded(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	logical := now
	clock := func() time.Time { return logical }
	ref := workflows.NewRef[string, string](definition)
	token := workflows.Token[string]("token")
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, _ string) (string, error) {
		return run.WaitFor("approval", token)
	}))
	client, err := workflows.NewClient(s, workflows.WithClock(clock))
	check(t, err)
	worker, err := workflows.NewWorker(s, registry, workflows.WithClock(clock))
	check(t, err)
	handle, err := client.Start(t.Context(), ref, "invoice", workflows.WithClaim(token))
	check(t, err)
	res, err := worker.Advance(t.Context(), handle.ID())
	check(t, err)
	if res.Status != workflows.StatusWaiting {
		t.Fatalf("initial Advance = %+v", res)
	}
	sent, err := client.Signal(t.Context(), workflows.Signal[string]{
		RunID: handle.ID(), Token: token, MessageID: "approval", Value: "approved",
	})
	check(t, err)
	if !sent.Ready {
		t.Fatalf("initial delivery = %+v", sent)
	}
	check(t, db.Exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE OF status ON workflow_entries
		WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected receipt failure'); END`).Error)
	res, err = worker.Advance(t.Context(), handle.ID())
	if err == nil || res.Status != workflows.StatusWaiting || !res.WakeAt.Equal(now.Add(time.Second)) {
		t.Fatalf("Advance during receipt write failure = %+v, %v", res, err)
	}
	due, err := s.Due(t.Context(), store.DueRequest{
		Filter: store.WorkerFilter{Definitions: []store.DefinitionKey{definition}}, LogicalNow: logical, Limit: 1,
	})
	check(t, err)
	if len(due) != 0 {
		t.Fatalf("Due bypassed the retry delay: %+v", due)
	}
	res, err = worker.Advance(t.Context(), handle.ID())
	check(t, err)
	if res.State != workflows.AdvanceNotDue {
		t.Fatalf("early Advance = %+v", res)
	}
	check(t, db.Exec("DROP TRIGGER reject_receipt").Error)
	logical = logical.Add(time.Second)
	res, err = worker.Advance(t.Context(), handle.ID())
	check(t, err)
	decision, err := handle.Result(t.Context())
	check(t, err)
	if res.Status != workflows.StatusCompleted || decision != "approved" {
		t.Fatalf("retry result = %+v, %q", res, decision)
	}
}

func TestMigrateAddsRetryGateToExistingRuns(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	record := request("from-old-schema")
	create(t, s, record)
	check(t, db.Exec("ALTER TABLE workflow_runs DROP COLUMN retry_at").Error)
	check(t, s.Migrate(t.Context()))
	lease := acquire(t, s, record.RunID)
	if !lookup(t, s, record.RunID).RetryAt.IsZero() || lease.Token == "" {
		t.Fatal("migration changed the eligibility of an existing run")
	}
}
