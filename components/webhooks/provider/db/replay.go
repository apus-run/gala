package db

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	w "github.com/apus-run/gala/components/webhooks"
)

// DeliveryStatus describes the current dispatch cycle.
type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliverySucceeded DeliveryStatus = "succeeded"
	DeliveryFailed    DeliveryStatus = "failed"
)

// DeliveryInfo omits endpoint credentials, lease tokens and event bodies.
type DeliveryInfo struct {
	ID            string
	EventID       string
	EndpointID    string
	Status        DeliveryStatus
	Attempts      int
	NextAttemptAt time.Time
	CreatedAt     time.Time
}

// DeliveryFilter selects the newest deliveries. Limit defaults to 100, capped at 1000.
type DeliveryFilter struct {
	EndpointID string
	Status     DeliveryStatus
	Limit      int
}

// Deliveries lists the tenant's deliveries, newest first.
func (t TenantAdmin) Deliveries(ctx context.Context, f DeliveryFilter) ([]DeliveryInfo, error) {
	tx, err := t.conn(ctx)
	if err != nil {
		return nil, err
	}
	q := tx.Where("tenant = ?", t.tenant)
	if f.EndpointID != "" {
		q = q.Where("endpoint_id = ?", f.EndpointID)
	}
	switch f.Status {
	case "":
	case DeliveryPending:
		q = q.Where("NOT done")
	case DeliverySucceeded:
		q = q.Where("done AND NOT failed")
	case DeliveryFailed:
		q = q.Where("done AND failed")
	default:
		return nil, errors.New("webhooks: invalid delivery status")
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	var rows []deliveryRow
	if err := q.Select("id", "event_id", "endpoint_id", "attempts", "created_ns", "due", "done", "failed").
		Order("seq DESC").Limit(min(f.Limit, 1000)).Find(&rows).Error; err != nil {
		return nil, err
	}
	list := make([]DeliveryInfo, len(rows))
	for i, row := range rows {
		d := DeliveryInfo{ID: row.ID, EventID: row.EventID, EndpointID: row.EndpointID,
			Attempts: row.Attempts, CreatedAt: time.Unix(0, row.CreatedNS).UTC()}
		switch {
		case !row.Done:
			d.Status = DeliveryPending
			d.NextAttemptAt = time.Unix(0, max(row.Due, row.CreatedNS)).UTC()
		case row.Failed:
			d.Status = DeliveryFailed
		default:
			d.Status = DeliverySucceeded
		}
		list[i] = d
	}
	return list, nil
}

// Attempts returns the complete receipt history, including previous replays.
func (t TenantAdmin) Attempts(ctx context.Context, id string) ([]w.AttemptRecord, error) {
	if _, err := t.conn(ctx); err != nil {
		return nil, err
	}
	return t.store.History(ctx, t.tenant, id)
}

// Replay opens a fresh retry budget for one finished delivery, retaining
// its webhook-id, delivery ID, original bytes and all previous receipts.
func (t TenantAdmin) Replay(ctx context.Context, id string) error {
	n, err := t.replay(ctx, "id = ?", id)
	if err == nil && n == 0 {
		return w.ErrNotFound
	}
	return err
}

// ReplayFailed requeues failed deliveries created at or after since. The
// zero time selects all failures. Other cutoffs must fit in Unix nanoseconds.
func (t TenantAdmin) ReplayFailed(ctx context.Context, endpointID string, since time.Time) (int64, error) {
	if since.IsZero() {
		return t.replay(ctx, "endpoint_id = ? AND failed", endpointID)
	}
	cutoff, err := cutoffNS(since)
	if err != nil {
		return 0, err
	}
	return t.replay(ctx, "endpoint_id = ? AND failed AND created_ns >= ?", endpointID, cutoff)
}

func (t TenantAdmin) replay(ctx context.Context, where string, args ...any) (int64, error) {
	if _, err := t.conn(ctx); err != nil {
		return 0, err
	}
	var rows []struct{ ID string }
	err := t.store.Transaction(ctx, func(ctx context.Context) error {
		tx := t.store.db.DB(ctx)
		now, err := t.store.now(tx)
		if err != nil {
			return err
		}
		// Keep the primary key (delivery_id, number) monotonically increasing.
		res := tx.Model(&rows).Table(deliveryRow{}.TableName()).
			Where("tenant = ? AND done", t.tenant).Where(where, args...).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).
			Updates(map[string]any{
				"done": false, "failed": false, "stale": false,
				"attempt_base": gorm.Expr("attempt_base + attempts"), "attempts": 0,
				"due": now.UnixNano(), "updated_ns": now.UnixNano(),
			})
		if res.Error != nil {
			return res.Error
		}
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		return t.store.afterCommit(ctx, ids)
	})
	if err != nil {
		return 0, err
	}
	return int64(len(rows)), nil
}

// User-supplied cutoffs must round-trip. Saturating or wrapping one would
// replay or delete a different set of deliveries.
func cutoffNS(t time.Time) (int64, error) {
	ns := t.UnixNano()
	if !time.Unix(0, ns).Equal(t) {
		return 0, errors.New("webhooks: cutoff outside timestamp range")
	}
	return ns, nil
}

// Purge removes old terminal deliveries, their receipts, unreferenced events
// and inbox markers across all tenants. Deleting a marker permits a duplicate
// to run again. Keep the cutoff beyond the entire retry and replay window.
func (s *Store) Purge(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return nil
	}
	cutoff, err := cutoffNS(before)
	if err != nil {
		return err
	}
	return s.Transaction(ctx, func(ctx context.Context) error {
		tx := s.db.DB(ctx)
		if tx.Dialector.Name() == "postgres" {
			if err := purgePostgresDeliveries(tx, cutoff); err != nil {
				return err
			}
		} else {
			// SQLite serializes writers. Use the same predicate for both
			// deletes, removing receipts before their parent deliveries.
			done := tx.Model(&deliveryRow{}).Where("done AND updated_ns < ?", cutoff).Session(&gorm.Session{})
			if err := tx.Where("delivery_id IN (?)", done.Select("id")).Delete(&attemptRow{}).Error; err != nil {
				return err
			}
			if err := done.Delete(&deliveryRow{}).Error; err != nil {
				return err
			}
		}
		if err := tx.Where(`created_ns < ? AND NOT EXISTS (
			SELECT 1 FROM wh_deliveries d WHERE d.tenant = wh_events.tenant AND d.event_id = wh_events.id)`, cutoff).
			Delete(&eventRow{}).Error; err != nil {
			return err
		}
		return tx.Where("created_ns < ?", cutoff).Delete(&inboxRow{}).Error
	})
}
