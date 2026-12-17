package db

import (
	"context"

	"gorm.io/gorm"

	w "github.com/apus-run/gala/components/webhooks"
)

// Models lists the queue tables in dependency order for external schema tools.
func Models() []any {
	return []any{&endpointRow{}, &eventRow{}, &deliveryRow{}, &attemptRow{}, &inboxRow{}}
}

// Migrate installs the queue and upgrades existing SQLite queues in place.
// Run before accepting publications or starting workers.
func (s *Store) Migrate(ctx context.Context) error {
	return s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		m := tx.Migrator()
		for _, model := range Models() {
			if !m.HasTable(model) {
				if err := m.CreateTable(model); err != nil {
					return err
				}
			}
		}
		if tx.Dialector.Name() == "sqlite" {
			if err := s.upgradeSQLite(tx); err != nil {
				return err
			}
		}
		// Upgrade the indexes on existing queues without rebuilding tables.
		for _, idx := range []struct {
			model any
			name  string
		}{
			{&eventRow{}, "wh_event_created"},
			{&deliveryRow{}, "wh_due"},
			{&deliveryRow{}, "wh_finished"},
		} {
			if !m.HasIndex(idx.model, idx.name) {
				if err := m.CreateIndex(idx.model, idx.name); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Never rebuild tables holding live leases. For rows without a creation time,
// start the retention window on upgrade so a purge cannot remove them early.
func (s *Store) upgradeSQLite(tx *gorm.DB) error {
	m := tx.Migrator()
	for _, item := range []struct {
		model  any
		fields []string
	}{
		{&endpointRow{}, []string{"Paused", "CreatedNS"}},
		{&eventRow{}, []string{"CreatedNS"}},
		{&deliveryRow{}, []string{"Stale", "CreatedNS", "UpdatedNS", "AttemptBase", "Failed"}},
	} {
		for _, field := range item.fields {
			if m.HasColumn(item.model, field) {
				continue
			}
			if err := m.AddColumn(item.model, field); err != nil {
				return err
			}
			switch field {
			case "CreatedNS", "UpdatedNS":
				if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Model(item.model).
					UpdateColumn(field, s.cfg.Now().UnixNano()).Error; err != nil {
					return err
				}
			case "Failed":
				if err := tx.Exec(`UPDATE wh_deliveries SET failed = TRUE WHERE done AND EXISTS (
					SELECT 1 FROM wh_attempts WHERE delivery_id = wh_deliveries.id
					AND number = wh_deliveries.attempts AND action IN ?)`, []w.Action{w.Exhaust, w.DisableEndpoint}).Error; err != nil {
					return err
				}
			}
		}
	}
	return nil
}
