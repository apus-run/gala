package db_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

func TestConcurrentConnectionsAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	ctx := t.Context()
	a, firstDB := open(t, path, 1)
	register(t, a)
	b, secondDB := open(t, path, 1)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			s := []*whdb.Store{a, b}[i%2]
			if err := s.Publish(ctx, testEvent()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got := make(chan *w.Delivery, 2)
	for _, s := range []*whdb.Store{a, b} {
		wg.Go(func() {
			ds, err := s.ClaimDue(ctx, one())
			if err != nil {
				t.Error(err)
			}
			for _, d := range ds {
				got <- d
			}
		})
	}
	wg.Wait()
	if len(got) != 1 {
		t.Fatalf("leases %d", len(got))
	}
	d := <-got
	if !d.Event.Equal(testEvent()) || len(d.Endpoint.Secrets) != 1 || d.Endpoint.Secrets[0].Value() != secret {
		t.Fatal("credential or payload mismatch")
	}
	if err := b.Complete(ctx, d, w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
		t.Fatal(err)
	}
	if err := firstDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := secondDB.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("sensitive_query")) {
		t.Fatal("plaintext credentials on disk")
	}
	c, _ := open(t, path, 1)
	history, err := c.History(ctx, "a", d.ID)
	if err != nil || len(history) != 1 || history[0].Attempt.StatusCode != 204 {
		t.Fatalf("history: %+v %v", history, err)
	}
	if _, err = c.History(ctx, "b", d.ID); !errors.Is(err, w.ErrNotFound) {
		t.Fatal("tenant leak")
	}
	if err = c.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	if rows, err := c.ClaimDue(ctx, one()); err != nil || len(rows) != 0 {
		t.Fatal("resent an already completed event")
	}
}

func TestWrongKeyCannotLease(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "keys.db")
	s, _ := open(t, path, 1)
	register(t, s)
	if err := s.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	wrong, _ := open(t, path, 2)
	if got, err := wrong.ClaimDue(ctx, one()); err == nil || len(got) != 0 {
		t.Fatal("wrong key accepted")
	}
	if got, err := s.ClaimDue(ctx, one()); err != nil || len(got) != 1 {
		t.Fatal("error consumed lease")
	}
}

func TestOneUnavailableKeyDoesNotBlockOtherTenants(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mixed.db")
	old, oldDB := open(t, path, 1)
	register(t, old)
	if err := old.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	if err := oldDB.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ := open(t, path, 2)
	sub := w.Subscription{Tenant: "b", Endpoint: w.Endpoint{ID: "other", URL: "https://other.example.org", Scheme: w.SchemeV2a}}
	if err := s.PutEndpoint(ctx, sub); err != nil {
		t.Fatal(err)
	}
	e := testEvent()
	e.Tenant = "b"
	if err := s.Publish(ctx, e); err != nil {
		t.Fatal(err)
	}
	got, err := s.ClaimDue(ctx, one())
	if err != nil || len(got) != 1 || got[0].Event.Tenant != "b" {
		t.Fatalf("healthy tenant: %v, %v", got, err)
	}
	if _, err = s.ClaimDue(ctx, one()); err == nil {
		t.Fatal("lost decryption error")
	}
}

func TestClaimPaginatesPastFullEndpoint(t *testing.T) {
	ctx := t.Context()
	s, _ := open(t, ":memory:", 1)
	register(t, s)
	for _, id := range []string{"first", "second", "third"} {
		ev := testEvent()
		ev.ID = id
		if err := s.Publish(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	sub := w.Subscription{Tenant: "b", Endpoint: w.Endpoint{ID: "ep-b", URL: "https://example.org", Scheme: w.SchemeV2a}}
	if err := s.PutEndpoint(ctx, sub); err != nil {
		t.Fatal(err)
	}
	other := testEvent()
	other.Tenant = "b"
	if err := s.Publish(ctx, other); err != nil {
		t.Fatal(err)
	}
	req := one()
	req.Limit = 2
	ds, err := s.ClaimDue(ctx, req)
	if err != nil || len(ds) != 2 || ds[0].Event.ID != "first" || !ds[1].Event.Equal(other) {
		t.Fatalf("claim across pages: %v, %v", ds, err)
	}
}

func TestLargeHintSet(t *testing.T) {
	ctx := t.Context()
	s, _ := open(t, ":memory:", 1)
	register(t, s)
	ev := testEvent()
	if err := s.Publish(ctx, ev); err != nil {
		t.Fatal(err)
	}
	ids, err := s.DeliveryIDs(ctx, ev.Key())
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	req := one()
	req.DeliveryIDs = make([]string, 40_000)
	for i := range req.DeliveryIDs {
		req.DeliveryIDs[i] = "unknown"
	}
	req.DeliveryIDs = append(req.DeliveryIDs, "\xff", ids[0], ids[0])
	ds, err := s.ClaimDue(ctx, req)
	if err != nil || len(ds) != 1 || ds[0].ID != ids[0] {
		t.Fatalf("claim from large hint set: %v, %v", ds, err)
	}
}
