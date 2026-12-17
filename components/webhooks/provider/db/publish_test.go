package db_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/db"
	w "github.com/apus-run/gala/components/webhooks"
)

func TestBusinessCommitAndFailedSettlement(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "data.db")
	s, p := open(t, path, 1)
	register(t, s)
	abort := errors.New("abort")
	if err := p.DB(ctx).Exec("CREATE TABLE payments(id TEXT PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	for _, rollback := range []bool{true, false} {
		err := p.TX(ctx, func(c context.Context) error {
			if err := p.DB(c).Exec("INSERT INTO payments VALUES ('order')").Error; err != nil {
				return err
			}
			if err := s.Publish(c, testEvent()); err != nil {
				return err
			}
			if rollback {
				return abort
			}
			return p.DB(c).Exec("CREATE TRIGGER fail BEFORE UPDATE OF done ON wh_deliveries BEGIN SELECT RAISE(ABORT,'fail settlement'); END").Error
		})
		if (rollback && !errors.Is(err, abort)) || (!rollback && err != nil) {
			t.Fatal(err)
		}
		if rollback {
			if _, err = s.DeliveryIDs(ctx, testEvent().Key()); !errors.Is(err, w.ErrNotFound) {
				t.Fatal("published despite rollback")
			}
		}
	}
	rows, err := s.ClaimDue(ctx, one())
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	d := rows[0]
	if err = s.Complete(ctx, d, w.Attempt{StatusCode: 410}, w.Outcome{Action: w.DisableEndpoint}); err == nil || !strings.Contains(err.Error(), "fail settlement") {
		t.Fatalf("expected injected database failure, got %v", err)
	}
	if hist, err := s.History(ctx, "a", d.ID); err != nil || len(hist) != 0 {
		t.Fatalf("partial receipt %v", err)
	}
	if err = s.Release(ctx, d, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ClaimDue(ctx, one()); err != nil || len(got) != 1 || got[0].Attempts != 0 {
		t.Fatal("partial endpoint update")
	}
}

// Publishing joins the application's transaction, including its savepoints.
func TestPublishAfterOuterCommit(t *testing.T) {
	ctx := t.Context()
	s, p := open(t, filepath.Join(t.TempDir(), "orders.db"), 1)
	register(t, s)
	keep, drop := testEvent(), testEvent()
	drop.ID = "rolled-back"
	var notified []string
	s.OnPublish(func(ids []string) { notified = append(notified, ids...) })

	var txCtx context.Context
	err := p.TX(ctx, func(outer context.Context) error {
		txCtx = outer
		if err := s.Publish(outer, keep); err != nil {
			return err
		}
		if ids, err := s.DeliveryIDs(outer, keep.Key()); err != nil || len(ids) != 1 {
			t.Fatalf("publication missing inside business transaction: %v %v", ids, err)
		}
		abort := errors.New("discard savepoint")
		err := p.TX(outer, func(inner context.Context) error {
			if err := s.Publish(inner, drop); err != nil {
				return err
			}
			return abort
		})
		if !errors.Is(err, abort) {
			t.Fatalf("savepoint rollback: %v", err)
		}
		if len(notified) != 0 {
			t.Fatalf("notified before commit: %v", notified)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := s.DeliveryIDs(ctx, keep.Key())
	if err != nil || len(ids) != 1 || !slices.Equal(notified, ids) {
		t.Fatalf("committed %v, notified %v: %v", ids, notified, err)
	}
	if _, err := s.DeliveryIDs(ctx, drop.Key()); !errors.Is(err, w.ErrNotFound) {
		t.Fatalf("rolled-back event: %v", err)
	}
	if err := s.Publish(txCtx, drop); !errors.Is(err, db.ErrTransactionEnded) {
		t.Fatalf("reused an ended transaction: %v", err)
	}
}

func TestNoDeliveriesAndNoHistory(t *testing.T) {
	ctx := t.Context()
	s, _ := open(t, ":memory:", 1)
	ev := testEvent()
	if err := s.Publish(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.DeliveryIDs(ctx, ev.Key()); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	ev.Tenant = ""
	if _, err := s.DeliveryIDs(ctx, ev.Key()); !errors.Is(err, w.ErrNotFound) {
		t.Fatalf("blank tenant: %v", err)
	}
	register(t, s)
	ev = testEvent()
	ev.ID = "new"
	if err := s.Publish(ctx, ev); err != nil {
		t.Fatal(err)
	}
	ids, err := s.DeliveryIDs(ctx, ev.Key())
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	if logs, err := s.History(ctx, ev.Tenant, ids[0]); err != nil || len(logs) != 0 {
		t.Fatal(logs, err)
	}
	if _, err := s.History(ctx, "b", ids[0]); !errors.Is(err, w.ErrNotFound) {
		t.Fatalf("cross-tenant history: %v", err)
	}
}
