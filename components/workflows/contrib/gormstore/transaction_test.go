package gormstore_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

type afterRunInsert struct{}

func observeRunInsert(t *testing.T, db *gorm.DB) {
	t.Helper()
	check(t, db.Callback().Create().After("gorm:create").Register("workflows:test_after_run", func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement.Table == "workflow_runs" {
			if fn, ok := tx.Statement.Context.Value(afterRunInsert{}).(func()); ok {
				fn()
			}
		}
	}))
}

func TestBoundCommandRollbackSurvivesCancellation(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	observeRunInsert(t, db)
	rejected := request("cancelled-command")
	rejected.Attributes = map[string]string{"amount": "100"}
	rejected.Tokens = []string{"approval"}

	check(t, gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		bound := s.WithTx(tx)
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		child = context.WithValue(child, afterRunInsert{}, func() { cancel() })
		if _, err := bound.Create(child, rejected); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Create = %v", err)
		}
		survivor := rejected
		survivor.RunID = "surviving-command"
		_, err := bound.Create(ctx, survivor)
		return err
	}))
	assertMissing(t, s, rejected.RunID)
	if found := lookup(t, s, "surviving-command"); found.Attributes["amount"] != "100" {
		t.Fatalf("surviving command = %+v", found)
	}
	assertCount(t, db, "workflow_tokens", 1)
}

func TestNestedCancellationDiscardsWriteAndWakeup(t *testing.T) {
	db := openSQLite(t)
	assertNestedCancellation(t, db, migrate(t, db))
}

func assertNestedCancellation(t *testing.T, db *gorm.DB, s *gormstore.Store) {
	t.Helper()
	ref := workflows.NewRef[string, string](definition)
	var notified []store.RunID
	notifier := workflows.NotifierFunc(func(_ context.Context, wakeup workflows.Wakeup) error {
		notified = append(notified, wakeup.RunID)
		return nil
	})
	var rejected, kept store.RunID
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check(t, gormstore.Transaction(ctx, db, func(ctx context.Context, tx *gorm.DB) error {
		client, err := workflows.NewClient(s.WithTx(tx), workflows.WithNotifier(notifier))
		if err != nil {
			return err
		}
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		err = gormstore.Transaction(child, tx, func(nestedCtx context.Context, _ *gorm.DB) error {
			// The callback context selects the nested scope even with an existing parent Client.
			handle, err := client.Start(nestedCtx, ref, "discard")
			rejected = handle.ID()
			cancel()
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("nested transaction returned %v after cancellation", err)
		}
		handle, err := client.Start(ctx, ref, "commit")
		kept = handle.ID()
		return err
	}))
	assertMissing(t, s, rejected)
	lookup(t, s, kept)
	if !reflect.DeepEqual(notified, []store.RunID{kept}) {
		t.Fatalf("notified runs = %v, want only %s", notified, kept)
	}
}

type brokenRollbackPool struct{ gorm.Tx }

func (p *brokenRollbackPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT") {
		return nil, errors.New("injected savepoint rollback failure")
	}
	return p.Tx.ExecContext(ctx, query, args...)
}

func TestSavepointCleanupFailureAbortsExternalTransaction(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	check(t, db.Exec(`CREATE TRIGGER reject_token BEFORE INSERT ON workflow_tokens
		BEGIN SELECT RAISE(ABORT, 'injected token failure'); END`).Error)
	tx := db.WithContext(t.Context()).Begin()
	check(t, tx.Error)
	defer tx.Rollback()
	wrapped := tx.WithContext(t.Context())
	wrapped.Statement.ConnPool = &brokenRollbackPool{Tx: tx.Statement.ConnPool.(gorm.Tx)}
	r := request("cannot-clean-up")
	r.Tokens = []string{"approval"}
	if _, err := s.WithTx(wrapped).Create(t.Context(), r); err == nil {
		t.Fatal("Create returned success after a failed savepoint rollback")
	}
	if err := tx.Commit().Error; !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("partially written external transaction remained committable: %v", err)
	}
	assertMissing(t, s, r.RunID)
}

func TestConcurrentBoundCommandsSerializeSavepoints(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	observeRunInsert(t, db)
	check(t, db.Exec(`CREATE TRIGGER reject_token BEFORE INSERT ON workflow_tokens
		BEGIN SELECT RAISE(ABORT, 'injected token failure'); END`).Error)
	first := request("first-command")
	first.Tokens = []string{"broken"}
	second := request("second-command")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check(t, gormstore.Transaction(ctx, db.Session(&gorm.Session{PrepareStmt: true}), func(ctx context.Context, tx *gorm.DB) error {
		inserted, resume := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(resume) })
		defer unblock()
		firstCtx := context.WithValue(ctx, afterRunInsert{}, func() {
			close(inserted)
			<-resume
		})
		firstBound := s.WithTx(tx.WithContext(ctx))
		secondBound := s.WithTx(tx.Session(&gorm.Session{PrepareStmt: true}))
		firstDone, secondDone := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := firstBound.Create(firstCtx, first)
			firstDone <- err
		}()
		select {
		case <-inserted:
		case err := <-firstDone:
			t.Fatalf("first command did not insert its run: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("first command did not reach the insertion")
		}
		go func() {
			_, err := secondBound.Create(ctx, second)
			secondDone <- err
		}()
		select {
		case err := <-secondDone:
			t.Fatalf("second command completed inside the first savepoint: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		unblock()
		if err := <-firstDone; err == nil {
			t.Fatal("first command missed the injected token failure")
		}
		return <-secondDone
	}))
	assertMissing(t, s, first.RunID)
	lookup(t, s, second.RunID)
}

func TestSignalWithStaleBusinessSnapshotReturnsError(t *testing.T) {
	db := openSQLite(t)
	s := migrate(t, db)
	record := request("reactivated")
	record.Tokens = []string{"token"}
	create(t, s, record)
	_, err := s.Finish(t.Context(), acquire(t, s, record.RunID),
		store.Outcome{Kind: store.OutcomeFailed, Now: now, Error: "initial failure"})
	check(t, err)

	delivery := workflows.Signal[string]{RunID: record.RunID, Token: "token", MessageID: "callback", Value: "approved"}
	err = gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		bound := s.WithTx(tx)
		snapshot, found, err := bound.Find(ctx, record.RunID)
		check(t, err)
		if !found || snapshot.Status != store.StatusFailed {
			t.Fatalf("initial snapshot = %+v", snapshot)
		}
		retried, err := s.Retry(t.Context(), store.RetryRequest{RunID: record.RunID, Now: now})
		check(t, err)
		if !retried {
			t.Fatal("concurrent retry did not reactivate the run")
		}
		client, err := workflows.NewClient(bound)
		check(t, err)
		sent, err := client.Signal(ctx, delivery)
		if err == nil || sent.Kind == workflows.SignalNoOwner {
			t.Fatalf("delivery from stale snapshot = %+v, %v", sent, err)
		}
		return err
	})
	if err == nil {
		t.Fatal("stale business transaction returned success")
	}
	check(t, gormstore.Transaction(t.Context(), db, func(ctx context.Context, tx *gorm.DB) error {
		client, err := workflows.NewClient(s.WithTx(tx))
		check(t, err)
		sent, err := client.Signal(ctx, delivery)
		check(t, err)
		if sent.Kind != workflows.SignalStored || sent.Sequence != 1 {
			t.Fatalf("delivery from fresh transaction = %+v", sent)
		}
		return nil
	}))
}
