package memory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/provider/memory"
)

func TestSnapshotsAndRotation(t *testing.T) {
	ctx := t.Context()
	s := memory.New(webhooks.StoreConfig{})
	sub := webhooks.Subscription{Tenant: "tenant", Types: []string{"paid"}, Endpoint: webhooks.Endpoint{ID: "ep", URL: "https://example.org", Scheme: webhooks.SchemeV1, Secrets: []webhooks.Secret{webhooks.NewSecret("old")}}}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(s.PutEndpoint(ctx, sub))
	sub.Endpoint.Secrets[0] = webhooks.NewSecret("new")
	sub.Types[0] = "wrong"
	e := webhooks.Event{Tenant: "tenant", ID: "msg", Type: "paid", Payload: []byte("original")}
	check(s.Publish(ctx, e))
	e.Payload[0] = '!'
	take := func() *webhooks.Delivery {
		got, err := s.ClaimDue(ctx, webhooks.ClaimRequest{Limit: 1, Lease: time.Minute})
		check(err)
		if len(got) != 1 {
			t.Fatalf("got %d deliveries", len(got))
		}
		return got[0]
	}
	d := take()
	if d.Endpoint.Secrets[0].Value() != "old" || string(d.Event.Payload) != "original" {
		t.Fatal("aliased input")
	}
	d.Event.Payload[0] = '?'
	d.Endpoint.Secrets[0] = webhooks.NewSecret("changed")
	check(s.Release(ctx, d, 0))
	check(s.PutEndpoint(ctx, sub))
	sub.Tenant = "other"
	if !errors.Is(s.PutEndpoint(ctx, sub), webhooks.ErrNotFound) {
		t.Fatal("endpoint transferred")
	}
	d = take()
	if d.Endpoint.Secrets[0].Value() != "new" || string(d.Event.Payload) != "original" {
		t.Fatal("stale key or payload")
	}
	check(s.Complete(ctx, d, webhooks.Attempt{StatusCode: 204}, webhooks.Outcome{Action: webhooks.Succeed}))
	log, err := s.History(ctx, e.Tenant, d.ID)
	check(err)
	if len(log) != 1 || log[0].Attempt.StatusCode != 204 {
		t.Fatal("missing receipt")
	}
	if _, err := s.History(ctx, "other", d.ID); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatal("cross tenant history")
	}
}

func TestTransactionConflict(t *testing.T) {
	ctx := t.Context()
	s := memory.New(webhooks.StoreConfig{})
	e := webhooks.Event{Tenant: "a", ID: "one"}
	if err := s.Publish(ctx, e); err != nil {
		t.Fatal(err)
	}
	second := webhooks.Event{Tenant: "a", ID: "two"}
	err := s.Transaction(ctx, func(tx context.Context) error {
		if err := s.Publish(tx, second); err != nil {
			return err
		}
		e.Type = "different"
		return s.Publish(tx, e)
	})
	if !errors.Is(err, webhooks.ErrEventConflict) {
		t.Fatal(err)
	}
	if _, err = s.DeliveryIDs(ctx, second.Key()); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatal("partial commit")
	}
}
