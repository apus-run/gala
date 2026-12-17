package db_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	w "github.com/apus-run/gala/components/webhooks"
	whdb "github.com/apus-run/gala/components/webhooks/provider/db"
	"github.com/apus-run/gala/pkg/crypt"
)

func newStore(t *testing.T, path string, k byte) (*whdb.Store, db.Provider) {
	t.Helper()
	dsn := path + "?_txlock=immediate&_pragma=busy_timeout(0)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	keys, err := crypt.New(bytes.Repeat([]byte{k}, 32))
	if err != nil {
		t.Fatal(err)
	}
	// The examples cover the default unprepared connection.
	p, err := db.NewDB(sqlite.Open(dsn), &gorm.Config{PrepareStmt: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	s, err := whdb.New(t.Context(), p, keys, w.StoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

func open(t *testing.T, path string, k byte) (*whdb.Store, db.Provider) {
	t.Helper()
	s, p := newStore(t, path, k)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, p
}

const secret = "whsec_private_test_marker"

func register(t *testing.T, s *whdb.Store) {
	t.Helper()
	err := s.PutEndpoint(t.Context(), w.Subscription{Tenant: "a", Endpoint: w.Endpoint{
		ID: "ep", Scheme: w.SchemeV1, URL: "https://example.org/sensitive_query", Secrets: []w.Secret{w.NewSecret(secret)},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func testEvent() w.Event {
	return w.Event{Tenant: "a", ID: "payment", Type: "paid", Payload: []byte{0, 1, 2, 255}}
}
func one() w.ClaimRequest { return w.ClaimRequest{Limit: 1, Lease: time.Minute} }

func TestNewDoesNotMigrate(t *testing.T) {
	_, p := newStore(t, ":memory:", 1)
	tables, err := p.DB(t.Context()).Migrator().GetTables()
	if err != nil || len(tables) != 0 {
		t.Fatalf("tables after New: %v, %v", tables, err)
	}
}

func TestEndpointOwnershipAndReenable(t *testing.T) {
	ctx := t.Context()
	s, _ := open(t, ":memory:", 1)
	register(t, s)
	other := w.Subscription{Tenant: "b", Endpoint: w.Endpoint{ID: "ep", URL: "https://other.example.org", Scheme: w.SchemeV2a}}
	if err := s.PutEndpoint(ctx, other); !errors.Is(err, w.ErrNotFound) {
		t.Fatalf("tenant transfer: %v", err)
	}
	for _, tenant := range []string{"", "b"} {
		if err := s.SetEnabled(ctx, tenant, "ep", false); !errors.Is(err, w.ErrNotFound) {
			t.Fatalf("disabled another tenant's endpoint: %v", err)
		}
	}
	if err := s.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled(ctx, "a", "ep", false); err != nil {
		t.Fatal(err)
	}
	if ds, err := s.ClaimDue(ctx, one()); err != nil || len(ds) != 0 {
		t.Fatalf("disabled: %v, %v", ds, err)
	}
	if err := s.SetEnabled(ctx, "a", "ep", true); err != nil {
		t.Fatal(err)
	}
	ds, err := s.ClaimDue(ctx, one())
	if err != nil || len(ds) != 1 || !ds[0].Event.Equal(testEvent()) {
		t.Fatalf("re-enabled: %v, %v", ds, err)
	}
}

func TestInvalidSubscriptionType(t *testing.T) {
	s, _ := open(t, ":memory:", 1)
	sub := w.Subscription{Tenant: "a", Types: []string{"\xff"}, Endpoint: w.Endpoint{ID: "ep", URL: "https://example.org", Scheme: w.SchemeV2a}}
	if err := s.PutEndpoint(t.Context(), sub); !errors.Is(err, w.ErrInvalidSubscription) {
		t.Fatalf("invalid event type: %v", err)
	}
}

func TestReencryptPreservesInFlightResponse(t *testing.T) {
	ctx := t.Context()
	s, p := open(t, ":memory:", 1)
	register(t, s)
	ev := testEvent()
	for _, id := range []string{"first", "second"} {
		ev.ID = id
		if err := s.Publish(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := s.ClaimDue(ctx, one())
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	rotate := func(previous ...[]byte) *whdb.Store {
		t.Helper()
		keys, err := crypt.New(bytes.Repeat([]byte{2}, 32), previous...)
		if err != nil {
			t.Fatal(err)
		}
		next, err := whdb.New(ctx, p, keys, w.StoreConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	register(t, rotate(bytes.Repeat([]byte{1}, 32)))
	if err := s.Complete(ctx, ds[0], w.Attempt{StatusCode: 410}, w.Outcome{Action: w.DisableEndpoint}); err != nil {
		t.Fatal(err)
	}
	current := rotate()
	if rows, err := current.ClaimDue(ctx, one()); err != nil || len(rows) != 0 {
		t.Fatalf("rotation lost the 410 response: %v, %v", rows, err)
	}
	if err := current.SetEnabled(ctx, "a", "ep", true); err != nil {
		t.Fatal(err)
	}
	rows, err := current.ClaimDue(ctx, one())
	if err != nil || len(rows) != 1 || len(rows[0].Endpoint.Secrets) != 1 || rows[0].Endpoint.Secrets[0].Value() != secret {
		t.Fatalf("new master key could not read the old subscription: %v", err)
	}
}
