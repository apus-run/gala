package db_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	w "github.com/apus-run/gala/components/webhooks"
)

func TestMigrateDeliveryConstraints(t *testing.T) {
	ctx := t.Context()
	s, p := open(t, ":memory:", 1)
	register(t, s)
	ev := testEvent()
	if err := s.Publish(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// Exercise the database constraints independently of Publish's replay check.
	const insert = "INSERT INTO wh_deliveries(id,tenant,event_id,endpoint_id) VALUES(?,?,?,?)"
	tx := p.DB(ctx)
	if err := tx.Exec(insert, "duplicate", ev.Tenant, ev.ID, "ep").Error; !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Fatalf("duplicate delivery: %v", err)
	}
	if err := tx.Exec(insert, "orphan", "another-tenant", ev.ID, "ep").Error; !errors.Is(err, gorm.ErrForeignKeyViolated) {
		t.Fatalf("missing tenant event: %v", err)
	}
}

func TestMigrateExistingQueue(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, p := open(t, path, 1)
	register(t, s)
	if err := s.Publish(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ClaimDue(ctx, one())
	if err != nil || len(rows) != 1 {
		t.Fatalf("claim: %v, %v", rows, err)
	}
	d := rows[0]
	if err := p.DB(ctx).Exec("ALTER TABLE wh_deliveries DROP COLUMN stale").Error; err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	s, _ = open(t, path, 1)
	if err := s.Publish(ctx, testEvent()); err != nil {
		t.Fatalf("replay after upgrade: %v", err)
	}
	if err := s.Complete(ctx, d, w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
		t.Fatalf("existing lease: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	history, err := s.History(ctx, d.Event.Tenant, d.ID)
	if err != nil || len(history) != 1 || history[0].Attempt.StatusCode != 204 {
		t.Fatalf("receipt after repeated migration: %v, %v", history, err)
	}
}

func TestMigrateRollsBackOnFailure(t *testing.T) {
	ctx := t.Context()
	s, p := newStore(t, ":memory:", 1)
	// A conflicting view blocks the third table after the first two were created.
	if err := p.DB(ctx).Exec("CREATE VIEW wh_deliveries AS SELECT 1 AS id").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err == nil {
		t.Fatal("expected a name conflict")
	}
	m := p.DB(ctx).Migrator()
	if m.HasTable("wh_endpoints") || m.HasTable("wh_events") {
		t.Fatal("migration left partially created tables")
	}
}

func TestMigrateLegacyReceipts(t *testing.T) {
	ctx := t.Context()
	s, p := open(t, ":memory:", 1)
	register(t, s)
	ev := testEvent()
	if err := s.Publish(ctx, ev); err != nil {
		t.Fatal(err)
	}
	ds, err := s.ClaimDue(ctx, one())
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	if err := s.Complete(ctx, ds[0], w.Attempt{StatusCode: 503}, w.Outcome{Action: w.Exhaust}); err != nil {
		t.Fatal(err)
	}

	// Simulate the pre-administration schema, including a retained receipt.
	for _, stmt := range []string{
		"DROP TABLE wh_inbox",
		"DROP INDEX wh_event_created",
		"DROP INDEX wh_finished",
		"DROP INDEX wh_due",
		"ALTER TABLE wh_endpoints DROP COLUMN paused",
		"ALTER TABLE wh_endpoints DROP COLUMN created_ns",
		"ALTER TABLE wh_events DROP COLUMN created_ns",
		"ALTER TABLE wh_deliveries DROP COLUMN created_ns",
		"ALTER TABLE wh_deliveries DROP COLUMN updated_ns",
		"ALTER TABLE wh_deliveries DROP COLUMN failed",
		"ALTER TABLE wh_deliveries DROP COLUMN attempt_base",
	} {
		if err := p.DB(ctx).Exec(stmt).Error; err != nil {
			t.Fatal(stmt, err)
		}
	}
	before := time.Now()
	for range 2 {
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	m := p.DB(ctx).Migrator()
	if !m.HasIndex("wh_events", "wh_event_created") || !m.HasIndex("wh_deliveries", "wh_finished") || !m.HasIndex("wh_deliveries", "wh_due") {
		t.Fatal("missing queue indexes after upgrade")
	}
	if err := s.Purge(ctx, before); err != nil {
		t.Fatal(err)
	}
	n, err := s.Tenant(ev.Tenant).ReplayFailed(ctx, "ep", before)
	if err != nil || n != 1 {
		t.Fatal("failed delivery lost during migration", n, err)
	}
	replay, err := s.ClaimDue(ctx, one())
	if err != nil || len(replay) != 1 || replay[0].ID != ds[0].ID || replay[0].Attempts != 0 {
		t.Fatal(replay, err)
	}
	if err := s.Complete(ctx, replay[0], w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}); err != nil {
		t.Fatal(err)
	}
	h, err := s.History(ctx, ev.Tenant, ds[0].ID)
	if err != nil || len(h) != 2 || h[0].Outcome.Action != w.Exhaust || h[1].Outcome.Action != w.Succeed {
		t.Fatal("legacy history lost", h, err)
	}
}
