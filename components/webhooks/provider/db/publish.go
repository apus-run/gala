package db

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/db/jsonexpr"
	w "github.com/apus-run/gala/components/webhooks"
)

// Publish stores the original bytes once and fans out in the same transaction.
func (s *Store) Publish(ctx context.Context, e w.Event) error {
	if err := e.Validate(); err != nil {
		return err
	}
	return s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		now, err := s.now(tx)
		if err != nil {
			return err
		}
		ids, err := s.insert(tx, e, now.UnixNano())
		if err != nil {
			return err
		}
		return s.afterCommit(ctx, ids)
	})
}

func (s *Store) afterCommit(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	err := db.AfterCommit(ctx, func(context.Context) error {
		s.mu.Lock()
		notify := s.notify
		s.mu.Unlock()
		if notify != nil {
			notify(ids)
		}
		return nil
	})
	// External transaction owners cannot register a commit hook. Polling
	// still discovers these rows, and rollback must never emit a hint.
	if errors.Is(err, db.ErrUnmanagedTransaction) {
		return nil
	}
	return err
}

func (s *Store) insert(tx *gorm.DB, e w.Event, now int64) ([]string, error) {
	row := eventRow{Tenant: e.Tenant, ID: e.ID, Type: e.Type, Payload: e.Payload, CreatedNS: now}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		var old w.Event
		if err := tx.Model(&eventRow{}).Where("tenant = ? AND id = ?", e.Tenant, e.ID).Take(&old).Error; err != nil {
			return nil, err
		}
		if !e.Equal(old) {
			return nil, w.ErrEventConflict
		}
		return nil, nil
	}

	// Keep fan-out in the database. GORM has no Create-from-query operation.
	types := jsonexpr.At("types")
	targets := tx.Model(&endpointRow{}).
		Where("tenant = ? AND NOT disabled", e.Tenant).
		Where("? = 0 OR ?", types.Length(), types.Contains(e.Type))
	id := "lower(hex(randomblob(16)))"
	if tx.Dialector.Name() == "postgres" {
		id = "gen_random_uuid()::text"
		// When FIFO is enabled, allocate sequence numbers only after acquiring
		// every matching endpoint in a stable order. Later transactions cannot
		// commit a visible successor ahead of an uncommitted predecessor.
		strength := "SHARE"
		if s.cfg.Ordered {
			strength = "NO KEY UPDATE"
		}
		targets = targets.Order("id").Clauses(clause.Locking{Strength: strength})
	}
	targets = targets.Select(id+", tenant, ?, id, ?, ?", e.ID, now, now)
	var ids []string
	table := clause.Table{Name: deliveryRow{}.TableName()}
	err := tx.Raw("INSERT INTO ? (id,tenant,event_id,endpoint_id,created_ns,updated_ns) ? RETURNING id", table, targets).Scan(&ids).Error
	return ids, err
}

// DeliveryIDs lists the fan-out visible to ctx, including completed deliveries.
func (s *Store) DeliveryIDs(ctx context.Context, k w.EventKey) ([]string, error) {
	tx := s.db.DB(ctx, db.WithMaster())
	var ids []string
	err := tx.Model(&deliveryRow{}).Where("tenant = ? AND event_id = ?", k.Tenant, k.ID).Order("seq").Pluck("id", &ids).Error
	if err != nil || len(ids) > 0 {
		return ids, err
	}
	// A published event may have no subscribers.
	event := tx.Select("id").Where("tenant = ? AND id = ?", k.Tenant, k.ID).Find(&eventRow{})
	return nil, changed(event, w.ErrNotFound)
}

// History returns the immutable sequence of stored attempts.
func (s *Store) History(ctx context.Context, tenant, id string) ([]w.AttemptRecord, error) {
	tx := s.db.DB(ctx, db.WithMaster())
	delivery := tx.Model(&deliveryRow{}).Select("id").Where("tenant = ? AND id = ?", tenant, id)
	var rows []attemptRow
	if err := tx.Where("delivery_id = (?)", delivery).Order("number").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, changed(delivery.Find(&deliveryRow{}), w.ErrNotFound)
	}
	records := make([]w.AttemptRecord, len(rows))
	for i, r := range rows {
		records[i] = r.record()
	}
	return records, nil
}
