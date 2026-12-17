package db

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	w "github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/pkg/sqljson"
)

// ClaimDue reserves the batch in the same transaction that checked capacity.
func (s *Store) ClaimDue(ctx context.Context, req w.ClaimRequest) ([]*w.Delivery, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.DeliveryIDs != nil {
		if slices.ContainsFunc(req.DeliveryIDs, invalidHint) {
			req.DeliveryIDs = slices.DeleteFunc(slices.Clone(req.DeliveryIDs), invalidHint)
		}
		if len(req.DeliveryIDs) == 0 {
			return nil, ctx.Err()
		}
	}
	var got []*w.Delivery
	err := s.workerTX(ctx, func(tx *gorm.DB) error {
		clock, err := s.now(tx)
		if err != nil {
			return err
		}
		now := clock.UnixNano()
		if tx.Dialector.Name() == "postgres" {
			got, err = s.claimPostgres(tx, req, now)
			return err
		}
		batch, err := s.dueSQLite(tx, req, now)
		if err != nil || len(batch) == 0 {
			return err
		}
		expiry, err := s.leaseExpiry(tx, req.Lease, now)
		if err != nil {
			return err
		}
		if err := grantSQLite(tx, batch, now, expiry); err != nil {
			return err
		}
		got = batch
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

func (s *Store) leaseExpiry(tx *gorm.DB, lease time.Duration, snapshot int64) (int64, error) {
	clock, err := s.now(tx)
	if err != nil {
		return 0, err
	}
	if clock.UnixNano() < snapshot {
		clock = time.Unix(0, snapshot)
	}
	expiry := nanos(clock.Add(lease))
	if expiry <= clock.UnixNano() {
		return 0, w.ErrInvalidClaim
	}
	return expiry, nil
}

func grantSQLite(tx *gorm.DB, batch []*w.Delivery, now, expiry int64) error {
	until := time.Unix(0, expiry).UTC()
	for _, d := range batch {
		d.LeaseUntil = until
		d.Lease = rand.Text()
		result := tx.Model(&deliveryRow{}).Where("id = ? AND NOT done AND expiry <= ?", d.ID, now).
			Select("token", "expiry", "stale").Updates(deliveryRow{Token: d.Lease, Expiry: expiry})
		if err := changed(result, w.ErrLeaseLost); err != nil {
			return err
		}
	}
	return nil
}

// Bind a single parameter even for lists above SQLite's variable limit.
func idList(tx *gorm.DB, ids []string) *gorm.DB {
	if tx.Dialector.Name() == "postgres" {
		return tx.Table("jsonb_array_elements_text(?::jsonb) AS ids(value)", sqljson.Array[string](ids)).Select("value")
	}
	return tx.Table("json_each(?)", sqljson.Array[string](ids)).Select("value")
}

// Filter full endpoints before touching event payloads. A hint only narrows
// the outer query, never the predecessor or active lease checks.
func (s *Store) dueQuery(tx *gorm.DB, hints []string, now int64) *gorm.DB {
	capacity := s.cfg.Capacity()
	pending := tx.Table(deliveryRow{}.TableName() + " AS other").
		Where("other.endpoint_id = wh_deliveries.endpoint_id AND NOT other.done").Session(&gorm.Session{})
	live := pending.Select("count(*)").Where("other.expiry > ?", now)
	due := tx.Model(&deliveryRow{}).Select("*, (?) AS busy", live).
		Where("NOT done AND due <= ? AND expiry <= ?", now, now)
	if s.cfg.Ordered {
		due = due.Where("seq = (?)", pending.Select("min(other.seq)"))
	}
	if len(hints) == 1 {
		due = due.Where("id = ?", hints[0])
	} else if len(hints) > 0 {
		due = due.Where("id IN (?)", idList(tx, hints))
	}

	return tx.Model(&deliveryRow{}).Table("(?) AS d", due).
		Where("d.busy < ?", capacity).Order("d.seq").Session(&gorm.Session{})
}

func invalidHint(id string) bool {
	return id == "" || !utf8.ValidString(id) || strings.ContainsRune(id, 0)
}

func duePage(tx, page *gorm.DB, now int64) ([]deliveryRow, error) {
	var rows []deliveryRow
	err := page.Select("d.seq", "d.id", "d.endpoint_id", "d.attempts", "d.busy").
		InnerJoins("Endpoint", tx.Select("credentials")).InnerJoins("Event").
		Where(`"Endpoint".tenant = d.tenant AND NOT "Endpoint".disabled AND NOT "Endpoint".paused AND "Endpoint".throttle <= ?`, now).
		Find(&rows).Error
	return rows, err
}

// Fill the remaining slots from later pages when one endpoint dominates the queue.
func (s *Store) dueSQLite(tx *gorm.DB, req w.ClaimRequest, now int64) ([]*w.Delivery, error) {
	q := s.dueQuery(tx, req.DeliveryIDs, now)
	capacity := s.cfg.Capacity()
	var got []*w.Delivery
	var unavailable error
	var after int64
	var full []string
	granted := make(map[string]int)
	for len(got) < req.Limit {
		remaining := req.Limit - len(got)
		page := q.Limit(remaining)
		if after > 0 {
			page = page.Where("d.seq > ? AND d.endpoint_id NOT IN (?)", after, idList(tx, full))
		}
		batch, err := duePage(tx, page, now)
		if err != nil {
			return nil, err
		}
		for _, row := range batch {
			id := row.EndpointID
			if row.Busy+granted[id] >= capacity {
				continue
			}
			ep, _, err := s.endpoint(row.Event.Tenant, id, row.Endpoint.Credentials)
			if err != nil {
				unavailable = fmt.Errorf("endpoint %q: %w", id, err)
				granted[id] = capacity
			} else {
				got = append(got, row.delivery(ep))
				granted[id]++
			}
			if row.Busy+granted[id] >= capacity {
				full = append(full, id)
			}
		}
		if len(batch) < remaining {
			break
		}
		after = batch[len(batch)-1].Seq
	}
	if len(got) == 0 {
		return nil, unavailable
	}
	return got, nil
}

// Release consumes only an unexpired lease, without charging an attempt.
func (s *Store) Release(ctx context.Context, d *w.Delivery, delay time.Duration) error {
	return s.settle(ctx, d, delay, nil)
}

// Complete settles the lease, receipt, delay and endpoint health atomically.
func (s *Store) Complete(ctx context.Context, d *w.Delivery, a w.Attempt, out w.Outcome) error {
	return s.settle(ctx, d, out.Delay, &w.AttemptRecord{Attempt: a, Outcome: out})
}

type lockedDelivery struct {
	Endpoint    endpointRow `gorm:"embedded"`
	Expiry      int64
	Stale       bool
	Attempts    int
	AttemptBase int
}

// Lock the endpoint before the delivery, as in administrative updates. The
// worker only supplies ID and token. All other state comes from the locked row.
func (s *Store) settle(ctx context.Context, d *w.Delivery, delay time.Duration, receipt *w.AttemptRecord) error {
	if d == nil || d.Lease == "" {
		return w.ErrLeaseLost
	}
	return s.workerTX(ctx, func(tx *gorm.DB) error {
		var row lockedDelivery
		res := lockRow(tx).Table("wh_endpoints AS ep").
			Select(`ep.id, ep.disabled, ep.throttle, ep.failures, ep.first_failure,
				ep.failure_limit, ep.failure_age, d.expiry, d.stale, d.attempts, d.attempt_base`).
			Joins("JOIN wh_deliveries d ON ep.id = d.endpoint_id AND ep.tenant = d.tenant").
			Where("d.id = ? AND d.token = ? AND NOT d.done", d.ID, d.Lease).Find(&row)
		if err := changed(res, w.ErrLeaseLost); err != nil {
			return err
		}

		// Read the clock only after acquisition, including time spent waiting
		// for another settlement or an administrator to release the endpoint.
		now, err := s.now(tx)
		if err != nil {
			return err
		}
		if row.Expiry <= now.UnixNano() {
			return w.ErrLeaseLost
		}
		if delay < 0 {
			return w.ErrInvalidOutcome
		}
		update := deliveryRow{Due: nanos(now.Add(delay))}
		fields := []string{"token", "expiry", "due"}
		if receipt != nil {
			if err := row.record(tx, d.ID, now, *receipt); err != nil {
				return err
			}
			update.Attempts = row.Attempts + 1
			update.Done = receipt.Outcome.Action != w.Retry
			update.Failed = update.Done && receipt.Outcome.Action != w.Succeed
			update.UpdatedNS = now.UnixNano()
			fields = append(fields, "attempts", "done", "failed", "updated_ns")
			now, err = s.now(tx)
			if err != nil {
				return err
			}
		}
		// A lease lost during receipt insertion rolls back the entire transaction.
		res = tx.Model(&deliveryRow{}).Where("id = ? AND token = ? AND NOT done AND expiry > ?", d.ID, d.Lease, now.UnixNano()).
			Select(fields).Updates(update)
		return changed(res, w.ErrLeaseLost)
	})
}

func (r *lockedDelivery) record(tx *gorm.DB, id string, now time.Time, receipt w.AttemptRecord) error {
	health := r.Endpoint.health()
	next, err := health.Record(receipt.Attempt, receipt.Outcome, now)
	if err != nil {
		return err
	}
	row := newAttemptRow(id, r.AttemptBase+r.Attempts+1, now, receipt.Attempt, receipt.Outcome)
	if err := tx.Create(&row).Error; err != nil {
		return err
	}
	if !r.Stale && next != health {
		return r.Endpoint.saveHealth(tx, next)
	}
	return nil
}
