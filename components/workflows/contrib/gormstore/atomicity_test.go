package gormstore_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

var (
	now        = time.Date(2026, 12, 4, 10, 0, 0, 123456789, time.UTC)
	definition = store.DefinitionKey{Name: "expense.approval", Version: 1}
)

func request(id store.RunID) store.CreateRequest {
	return store.CreateRequest{RunID: id, Definition: definition, Queue: "expenses.v2", CodecID: "json.v1", CreatedAt: now, WakeAt: now}
}

func TestStartRollback(t *testing.T) {
	db := openSQLite(t).Session(&gorm.Session{DisableNestedTransaction: true})
	s := migrate(t, db)
	check(t, db.Exec(`CREATE TRIGGER reject_token BEFORE INSERT ON workflow_tokens
		WHEN NEW.token = 'b-broken' BEGIN SELECT RAISE(ABORT, 'injected token failure'); END`).Error)
	r := request("initial")
	r.Unique, r.Attributes, r.Tokens = store.UniqueKey{Value: "same"}, map[string]string{"count": "1"}, []string{"a-ok", "b-broken"}
	check(t, gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		_, err := s.WithTx(tx).Create(ctx, r)
		if err == nil {
			t.Error("Create unexpectedly committed with a broken token")
		}
		return nil
	}))
	assertMissing(t, s, r.RunID)
	assertCount(t, db, "workflow_attributes", 0)
	assertCount(t, db, "workflow_tokens", 0)
	r.RunID, r.Tokens = "replacement", []string{"a-ok"}
	create(t, s, r)
}

func TestWaitRollback(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	r := request("run")
	create(t, s, r)
	lease := acquire(t, s, r.RunID)
	req := waitRequest()
	check(t, db.Exec(`CREATE TRIGGER reject_wait BEFORE INSERT ON workflow_entries
		BEGIN SELECT RAISE(ABORT, 'injected wait failure'); END`).Error)
	if _, err := s.Wait(t.Context(), lease, req); err == nil {
		t.Fatal("Wait unexpectedly committed without a journal entry")
	}
	assertCount(t, db, "workflow_tokens", 0)
	check(t, db.Exec("DROP TRIGGER reject_wait").Error)
	assertWait(t, s, lease, req, store.WaitPending)
	signal(t, s, r.RunID, "message")
	check(t, db.Exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE OF status ON workflow_entries
		WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected receipt failure'); END`).Error)
	if _, err := s.Wait(t.Context(), lease, req); err == nil {
		t.Fatal("receipt unexpectedly committed")
	}
	waiting, found, err := s.WaitingFor(t.Context(), req.Token)
	check(t, err)
	if !found || waiting.Sequence != 1 || waiting.RunID != r.RunID {
		t.Fatalf("Wait failure lost the waiting pointer: %+v", waiting)
	}
	check(t, db.Exec("DROP TRIGGER reject_receipt").Error)
	assertWait(t, s, lease, req, store.WaitReady)
}

func TestSignalRollback(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	r := request("run")
	create(t, s, r)
	lease := acquire(t, s, r.RunID)
	assertWait(t, s, lease, waitRequest(), store.WaitPending)
	check(t, db.Exec(`CREATE TRIGGER reject_ready BEFORE UPDATE OF ready ON workflow_tokens
		WHEN NEW.ready = true BEGIN SELECT RAISE(ABORT, 'injected readiness failure'); END`).Error)
	req := store.SignalRequest{RunID: r.RunID, Token: "token", MessageID: "message", Payload: []byte("payload"), ReceivedAt: now}
	if _, err := s.Signal(t.Context(), req); err == nil {
		t.Fatal("Signal unexpectedly committed with no readiness flag")
	}
	assertCount(t, db, "workflow_signals", 0)
	check(t, db.Exec("DROP TRIGGER reject_ready").Error)
	res, err := s.Signal(t.Context(), req)
	check(t, err)
	if res.Kind != store.SignalStored || res.Sequence != 1 || !res.Ready {
		t.Fatalf("signal after failed write = %+v", res)
	}
}

func TestRetryRollback(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	r := request("failed")
	r.Unique, r.Tokens = store.UniqueKey{Value: "unique"}, []string{"token"}
	create(t, s, r)
	lease := acquire(t, s, r.RunID)
	check(t, s.Record(t.Context(), lease, store.Entry{
		Key: store.OperationKey{Kind: store.OperationStep, ID: "fail"}, Status: store.EntryFailed, StartedAt: now,
	}))
	_, err := s.Finish(t.Context(), lease, store.Outcome{Kind: store.OutcomeFailed, Now: now, Error: "fail"})
	check(t, err)
	check(t, db.Exec(`CREATE TRIGGER reject_retry BEFORE DELETE ON workflow_entries
		BEGIN SELECT RAISE(ABORT, 'injected cleanup failure'); END`).Error)
	if changed, err := s.Retry(t.Context(), store.RetryRequest{RunID: r.RunID, Now: now}); changed || err == nil {
		t.Fatalf("Retry with broken cleanup = %v, %v", changed, err)
	}
	failed := lookup(t, s, r.RunID)
	if failed.Status != store.StatusFailed || failed.Error != "fail" {
		t.Fatalf("retry changed failed run: %+v", failed)
	}
	assertCount(t, db, "workflow_entries", 1)
	competitor := r
	competitor.RunID = "new-owner"
	create(t, s, competitor)
	_, err = s.Cancel(t.Context(), store.CancelRequest{RunID: competitor.RunID, Now: now})
	check(t, err)
	check(t, db.Exec("DROP TRIGGER reject_retry").Error)
	changed, err := s.Retry(t.Context(), store.RetryRequest{RunID: r.RunID, Now: now})
	check(t, err)
	if !changed || lookup(t, s, r.RunID).Status != store.StatusPending {
		t.Fatal("retry did not succeed after rollback")
	}
	assertCount(t, db, "workflow_entries", 0)
}

func TestContinuationRollback(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	old := request("current")
	old.Unique, old.Tokens = store.UniqueKey{Value: "retained", KeepAfterFinish: true}, []string{"token"}
	create(t, s, old)
	lease := acquire(t, s, old.RunID)
	signal(t, s, old.RunID, "before-continuation")
	next := request("next")
	next.Definition.Version, next.Tokens, next.Attributes = 2, old.Tokens, map[string]string{"reject": "once"}
	out := store.Outcome{Kind: store.OutcomeContinued, Now: now, Next: &next}
	check(t, db.Exec(`CREATE TRIGGER reject_next BEFORE INSERT ON workflow_attributes
		WHEN NEW.name = 'reject' BEGIN SELECT RAISE(ABORT, 'injected continuation failure'); END`).Error)
	if _, err := s.Finish(t.Context(), lease, out); err == nil {
		t.Fatal("continuation unexpectedly succeeded")
	}
	assertMissing(t, s, next.RunID)
	if current := lookup(t, s, old.RunID); current.Status != store.StatusRunning || current.ContinuedTo != "" {
		t.Fatalf("partial continuation changed old run: %+v", current)
	}
	assertCount(t, db, "workflow_signals", 1)
	assertCount(t, db, "workflow_tokens", 1)
	check(t, db.Exec("DROP TRIGGER reject_next").Error)
	_, err := s.Finish(t.Context(), lease, out)
	check(t, err)
	if lookup(t, s, next.RunID).Unique != old.Unique {
		t.Fatal("successful continuation did not transfer unique key")
	}
	assertCount(t, db, "workflow_signals", 0)
}

func TestAfterCommit(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	ref := workflows.NewRef[string, string](definition)
	var delivered []workflows.RunID
	notifier := workflows.NotifierFunc(func(ctx context.Context, hint workflows.Wakeup) error {
		delivered = append(delivered, hint.RunID)
		if _, found, err := s.Find(ctx, hint.RunID); err != nil || !found {
			t.Errorf("wakeup preceded the transaction commit: found = %v, err = %v", found, err)
		}
		return errors.New("notification failure")
	})
	client, err := workflows.NewClient(s, workflows.WithDefaultQueue("expenses"), workflows.WithNotifier(notifier))
	check(t, err)
	start := func(ctx context.Context, tx *gorm.DB) workflows.RunID {
		t.Helper()
		bound, err := client.WithStore(s.WithTx(tx))
		check(t, err)
		handle, err := bound.Start(ctx, ref, "expense")
		check(t, err)
		return handle.ID()
	}
	reject := errors.New("rollback business change")
	var aborted, nested, committed workflows.RunID
	err = gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		aborted = start(ctx, tx)
		return reject
	})
	if !errors.Is(err, reject) || len(delivered) != 0 {
		t.Fatalf("rolled back transaction = %v, delivered = %v", err, delivered)
	}
	assertMissing(t, s, aborted)
	err = gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		err := gormstore.Transaction(ctx, tx, func(ctx context.Context, tx *gorm.DB) error {
			aborted = start(ctx, tx)
			return reject
		})
		if !errors.Is(err, reject) {
			return err
		}
		err = gormstore.Transaction(ctx, tx, func(ctx context.Context, tx *gorm.DB) error {
			nested = start(ctx, tx)
			return nil
		})
		if err != nil {
			return err
		}
		committed = start(ctx, tx)
		if len(delivered) != 0 {
			t.Error("nested transaction published a wakeup before the outer commit")
		}
		return nil
	})
	check(t, err)
	if !reflect.DeepEqual(delivered, []workflows.RunID{nested, committed}) {
		t.Fatalf("post-commit wakeups = %v", delivered)
	}
	info, found, err := client.Find(t.Context(), committed)
	check(t, err)
	if !found || info.Queue != "expenses" {
		t.Fatalf("committed workflow = %+v, found = %t", info, found)
	}
	assertMissing(t, s, aborted)
}

func TestNamespaces(t *testing.T) {
	db := openSQLite(t)
	first := migrate(t, db, gormstore.WithPrefix("first_"))
	second := migrate(t, db, gormstore.WithPrefix("second_"))
	r := request("same-id")
	r.Tokens = []string{"token"}
	r.Unique = store.UniqueKey{Value: "same-key"}
	create(t, first, r)
	assertMissing(t, second, r.RunID)
	create(t, second, r)
	check(t, first.Migrate(t.Context()))
	check(t, second.Migrate(t.Context()))
}

func lookup(t *testing.T, s *gormstore.Store, id store.RunID) store.RunRecord {
	t.Helper()
	run, found, err := s.Find(t.Context(), id)
	check(t, err)
	if !found {
		t.Fatalf("find %q missed", id)
	}
	return run
}

func assertMissing(t *testing.T, s *gormstore.Store, id store.RunID) {
	t.Helper()
	_, found, err := s.Find(t.Context(), id)
	check(t, err)
	if found {
		t.Fatalf("run %s should be absent after rollback", id)
	}
}

func assertCount(t *testing.T, db *gorm.DB, table string, expected int64) {
	t.Helper()
	var actual int64
	check(t, db.Table(table).Count(&actual).Error)
	if actual != expected {
		t.Fatalf("row count for %s = %d, want %d", table, actual, expected)
	}
}

func create(t *testing.T, s *gormstore.Store, req store.CreateRequest) {
	t.Helper()
	got, err := s.Create(t.Context(), req)
	check(t, err)
	if !got.Created {
		t.Fatalf("Create = %+v", got)
	}
}

func acquire(t *testing.T, s *gormstore.Store, id store.RunID) store.Lease {
	t.Helper()
	got, err := s.Claim(t.Context(), store.ClaimRequest{
		RunID: id, Filter: store.WorkerFilter{Definitions: []store.DefinitionKey{definition}},
		LogicalNow: now, TTL: time.Minute,
	})
	check(t, err)
	if got.State != store.ClaimAcquired {
		t.Fatalf("Claim state = %d", got.State)
	}
	return got.Lease
}

func waitRequest() store.WaitRequest {
	key := store.OperationKey{Kind: store.OperationWait, ID: "one"}
	return store.WaitRequest{Key: key, Reader: key, Token: "token", Sequence: 1, LogicalNow: now}
}

func assertWait(t *testing.T, s *gormstore.Store, lease store.Lease, req store.WaitRequest, state store.WaitState) {
	t.Helper()
	got, err := s.Wait(t.Context(), lease, req)
	check(t, err)
	if got.State != state {
		t.Fatalf("Wait state = %d, want %d", got.State, state)
	}
}

func signal(t *testing.T, s *gormstore.Store, id store.RunID, message string) {
	t.Helper()
	got, err := s.Signal(t.Context(), store.SignalRequest{RunID: id, Token: "token", MessageID: message, ReceivedAt: now})
	check(t, err)
	if got.Kind != store.SignalStored {
		t.Fatalf("Signal = %+v", got)
	}
}
