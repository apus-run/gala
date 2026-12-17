package memory_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/provider/memory"
)

func TestRoundRobinAndCapacity(t *testing.T) {
	s := memory.New(webhooks.StoreConfig{MaxInFlight: 2})
	for _, tenant := range []string{"a", "b"} {
		if err := s.PutEndpoint(t.Context(), webhooks.Subscription{Tenant: tenant, Endpoint: webhooks.Endpoint{ID: tenant, URL: "https://example.org", Scheme: webhooks.SchemeV2a}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []struct{ tenant, id string }{{"a", "1"}, {"a", "2"}, {"a", "3"}, {"b", "4"}} {
		if err := s.Publish(t.Context(), webhooks.Event{Tenant: entry.tenant, ID: entry.id}); err != nil {
			t.Fatal(err)
		}
	}
	req := webhooks.ClaimRequest{Limit: 1, Lease: time.Minute}
	for _, want := range []string{"a", "b", "a"} {
		got, err := s.ClaimDue(t.Context(), req)
		if err != nil || len(got) != 1 || got[0].Event.Tenant != want {
			t.Fatalf("wanted tenant %s: %v %v", want, got, err)
		}
	}
	if got, err := s.ClaimDue(t.Context(), req); err != nil || len(got) != 0 {
		t.Fatal("exceeded per-endpoint limit")
	}
}

// A burst targeting one endpoint should scan the active leases once.
func BenchmarkHintBatch(b *testing.B) {
	const n = 2048
	s := memory.New(webhooks.StoreConfig{MaxInFlight: n})
	ctx := b.Context()
	if err := s.PutEndpoint(ctx, webhooks.Subscription{Tenant: "a", Endpoint: webhooks.Endpoint{
		ID: "ep", URL: "https://example.org", Scheme: webhooks.SchemeV2a,
	}}); err != nil {
		b.Fatal(err)
	}
	var ids []string
	s.OnPublish(func(batch []string) { ids = append(ids, batch...) })
	for i := range n {
		if err := s.Publish(ctx, webhooks.Event{Tenant: "a", ID: strconv.Itoa(i)}); err != nil {
			b.Fatal(err)
		}
	}
	req := webhooks.ClaimRequest{Limit: n, Lease: time.Hour, DeliveryIDs: ids}
	b.ResetTimer()
	for b.Loop() {
		ds, err := s.ClaimDue(ctx, req)
		if err != nil || len(ds) != n {
			b.Fatal(len(ds), err)
		}
		for _, d := range ds {
			if err := s.Release(ctx, d, 0); err != nil {
				b.Fatal(err)
			}
		}
	}
}
