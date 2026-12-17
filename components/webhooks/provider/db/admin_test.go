package db_test

import (
	"testing"

	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
)

func TestCombinedEditDetachesOnce(t *testing.T) {
	s, p := open(t, ":memory:", 1)
	ctx := t.Context()
	register(t, s)
	if err := s.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	ds, err := s.ClaimDue(ctx, one())
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	for _, stmt := range []string{
		"CREATE TABLE detaches(n INTEGER)",
		"CREATE TRIGGER count_detach AFTER UPDATE OF stale ON wh_deliveries BEGIN INSERT INTO detaches VALUES(1); END",
	} {
		if err := p.DB(ctx).Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	admin := s.Tenant("a")
	edit := whdb.EndpointUpdate{URL: new("https://other.example.org"), Status: new(whdb.EndpointPaused)}
	for range 2 {
		if _, err := admin.UpdateEndpoint(ctx, "ep", edit); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	if err := p.DB(ctx).Table("detaches").Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("in-flight row updated %d times, err=%v", n, err)
	}
	if err := s.Complete(ctx, ds[0], w.Attempt{StatusCode: 410}, w.Outcome{Action: w.DisableEndpoint}); err != nil {
		t.Fatal(err)
	}
	ep, err := admin.Endpoint(ctx, "ep")
	if err != nil || ep.Status != whdb.EndpointPaused || ep.URL != *edit.URL {
		t.Fatalf("stale 410 changed edited endpoint: %v", err)
	}
}
