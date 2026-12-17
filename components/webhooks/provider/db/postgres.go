package db

import (
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	w "github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/pkg/sqljson"
)

// Bound the first scan and the number of endpoint locks per page.
// This is not a claim limit: large requests are filled over multiple pages.
const pgWindow = 128

type candidateEndpoint struct {
	ID, Tenant, Credentials string
	Seq                     int64
}

// Lock parents before touching any delivery locks. Otherwise rival workers
// can each lock thousands of deliveries of the same saturated endpoint.
func (s *Store) lockEndpoints(tx *gorm.DB, hints, visited []string, now int64, limit int, wide bool) ([]candidateEndpoint, error) {
	q := tx.Table("wh_endpoints AS ep").Select("ep.id, ep.tenant, ep.credentials, head.seq").
		Where("NOT ep.disabled AND NOT ep.paused AND ep.throttle <= ?", now)
	if len(visited) > 0 {
		q = q.Where("ep.id NOT IN (?)", idList(tx, visited))
	}
	if wide {
		// Many siblings may occupy the entire window. Seek the head of
		// each remaining endpoint via wh_head. In ordered mode pick the
		// predecessor BEFORE applying the deadline and lease checks.
		head := tx.Table("wh_deliveries").Select("seq, due, expiry").
			Where("endpoint_id = ep.id AND tenant = ep.tenant AND NOT done").Order("seq").Limit(1)
		if !s.cfg.Ordered {
			head = head.Where("due <= ? AND expiry <= ?", now, now)
		}
		q = q.Joins("CROSS JOIN LATERAL (?) head", head).
			Where("head.due <= ? AND head.expiry <= ?", now, now).
			Where(`(SELECT count(*) FROM wh_deliveries live
				WHERE live.endpoint_id = ep.id AND NOT live.done AND live.expiry > ?) < ?`, now, s.cfg.Capacity()).
			// An idle poll must not probe every registered endpoint.
			Where("EXISTS (SELECT 1 FROM wh_deliveries WHERE NOT done AND due <= ? AND expiry <= ?)", now, now)
	} else {
		// Deduplicate *before* SKIP LOCKED. An explicit list of IDs already
		// bounds this lookup and must never fall back to a global scan.
		ready := tx.Table("wh_deliveries").Select("endpoint_id, seq").
			Where("NOT done AND due <= ? AND expiry <= ?", now, now)
		switch len(hints) {
		case 0:
			ready = ready.Order("seq").Limit(pgWindow)
		case 1:
			ready = ready.Where("id = ?", hints[0])
		default:
			ready = ready.Where("id IN (?)", idList(tx, hints))
		}
		q = q.Joins(`JOIN (SELECT endpoint_id, min(seq) AS seq FROM (?) candidates
			GROUP BY endpoint_id) head ON head.endpoint_id = ep.id`, ready)
	}
	var eps []candidateEndpoint
	err := q.Order("head.seq").Limit(limit).Clauses(clause.Locking{
		Strength: "NO KEY UPDATE", Table: clause.Table{Name: "ep"}, Options: "SKIP LOCKED",
	}).Find(&eps).Error
	return eps, err
}

// Decrypt once per locked endpoint. Bad keys leave work unleased and must
// not prevent filling the rest of the batch with other tenants' deliveries.
func (s *Store) claimPostgres(tx *gorm.DB, req w.ClaimRequest, now int64) ([]*w.Delivery, error) {
	var picked []int64
	targets := make(map[string]w.Endpoint)
	var visited []string
	var unavailable error
	wide := false
	for len(picked) < req.Limit {
		remaining := req.Limit - len(picked)
		limit := min(pgWindow, remaining)
		// A missing old key can affect many adjacent endpoints. Avoid
		// rescanning every endpoint for each individual decryption failure.
		if unavailable != nil {
			limit = pgWindow
		}
		eps, err := s.lockEndpoints(tx, req.DeliveryIDs, visited, now, limit, wide)
		if err != nil {
			return nil, err
		}
		allowed := eps[:0]
		for _, row := range eps {
			visited = append(visited, row.ID)
			ep, _, err := s.endpoint(row.Tenant, row.ID, row.Credentials)
			if err != nil {
				// A stale hint or a full endpoint is not a decryption failure.
				// Probe just this candidate, never the whole backlog.
				if unavailable == nil {
					var seqs []int64
					probe := s.dueQuery(tx, nil, now).Where("d.seq = ?", row.Seq)
					if qerr := probe.Pluck("d.seq", &seqs).Error; qerr != nil {
						return nil, qerr
					}
					if len(seqs) > 0 {
						unavailable = fmt.Errorf("endpoint %q: %w", row.ID, err)
					}
				}
				continue
			}
			allowed = append(allowed, row)
			targets[row.ID] = ep
		}
		if len(allowed) > 0 {
			batch, err := s.claimLocked(tx, req, allowed, remaining, now)
			if err != nil {
				return nil, err
			}
			picked = append(picked, batch...)
		}
		if !wide && req.DeliveryIDs == nil {
			wide = true
		} else if len(eps) < limit {
			break
		}
	}
	if len(picked) == 0 {
		return nil, unavailable
	}
	return s.grantPostgres(tx, picked, targets, req.Lease, now)
}

// The selection statement gets a fresh READ COMMITTED snapshot after locking
// the parents. Never restrict the capacity or FIFO checks to the hint list.
func (s *Store) claimLocked(tx *gorm.DB, req w.ClaimRequest, allowed []candidateEndpoint, remaining int, now int64) ([]int64, error) {
	var batch []int64
	if s.cfg.Capacity() == 1 {
		// Under a single-slot policy the earliest candidate is sufficient.
		// Fetch by primary key even if many earlier deliveries are delayed.
		seqs := make([]int64, len(allowed))
		for i, ep := range allowed {
			seqs[i] = ep.Seq
		}
		head := gorm.Expr("TRUE")
		if s.cfg.Ordered {
			head = gorm.Expr(`NOT EXISTS (SELECT 1 FROM wh_deliveries prior
				WHERE prior.endpoint_id = d.endpoint_id AND NOT prior.done AND prior.seq < d.seq)`)
		}
		rows, err := tx.Raw(`SELECT d.seq FROM wh_deliveries d
			JOIN wh_endpoints ep ON ep.id = d.endpoint_id AND ep.tenant = d.tenant
			WHERE d.seq IN ? AND NOT d.done AND d.due <= ? AND d.expiry <= ? AND (?)
				AND NOT EXISTS (SELECT 1 FROM wh_deliveries live
					WHERE live.endpoint_id = d.endpoint_id AND NOT live.done AND live.expiry > ?)
			ORDER BY d.seq LIMIT ? FOR NO KEY UPDATE OF d SKIP LOCKED`, seqs, now, now, head, now, remaining).Rows()
		if err != nil {
			return nil, err
		}
		batch = make([]int64, 0, len(seqs))
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				rows.Close()
				return nil, err
			}
			batch = append(batch, seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if s.cfg.Ordered || len(req.DeliveryIDs) == 1 || len(batch) == len(allowed) || len(batch) == remaining {
			return batch, nil
		}
		// A single locked delivery must not block an unordered sibling.
		// Exclude successful endpoints explicitly: their locks are ours
		// and SKIP LOCKED does not skip our own rows.
		allowed = slices.DeleteFunc(allowed, func(ep candidateEndpoint) bool {
			_, found := slices.BinarySearch(batch, ep.Seq)
			return found
		})
		remaining -= len(batch)
	}

	ids := make([]string, len(allowed))
	for i, ep := range allowed {
		ids[i] = ep.ID
	}
	scope := gorm.Expr("TRUE")
	if len(req.DeliveryIDs) > 0 {
		scope = gorm.Expr("d.id IN (?)", idList(tx, req.DeliveryIDs))
	}
	// A global sort above a locking LATERAL scan would force every
	// endpoint to lock a full batch. Stream until the shared limit instead.
	var more []int64
	err := tx.Raw(`SELECT slot.seq FROM wh_endpoints ep CROSS JOIN LATERAL (
		SELECT d.seq FROM wh_deliveries d
		WHERE d.endpoint_id = ep.id AND d.tenant = ep.tenant AND NOT d.done
			AND d.due <= ? AND d.expiry <= ? AND (?)
		ORDER BY d.seq LIMIT LEAST(?, GREATEST(0, ?::bigint - (
			SELECT count(*) FROM wh_deliveries live
			WHERE live.endpoint_id = ep.id AND NOT live.done AND live.expiry > ?)))
		FOR NO KEY UPDATE OF d SKIP LOCKED
	) slot
	WHERE ep.id IN ? LIMIT ?`, now, now, scope, remaining, s.cfg.Capacity(), now, ids, remaining).Scan(&more).Error
	return append(batch, more...), err
}

// Start one common lease after all pages and fallback probes are locked.
// All selected rows remain locked until commit, so no competing worker can
// consume a selected slot between selection and this batched UPDATE.
func (s *Store) grantPostgres(tx *gorm.DB, picked []int64, targets map[string]w.Endpoint, lease time.Duration, now int64) ([]*w.Delivery, error) {
	// statement_timestamp is stable across the UPDATE. Compute the deadline
	// once on the server, avoiding a separate clock round trip per grant.
	expiry := gorm.Expr(`(SELECT LEAST(9223372036854775807::numeric,
		GREATEST(?::bigint, EXTRACT(EPOCH FROM statement_timestamp()) * 1000000000) + ?::bigint)::bigint)`, now, int64(lease))
	if s.cfg.Now != nil {
		ns, err := s.leaseExpiry(tx, lease, now)
		if err != nil {
			return nil, err
		}
		expiry = gorm.Expr("?::bigint", ns)
	}
	selection := gorm.Expr("d.seq IN ?", picked)
	if len(picked) > pgWindow {
		selection = gorm.Expr("d.seq IN (SELECT value::bigint FROM jsonb_array_elements_text(?::jsonb))", sqljson.Array[int64](picked))
	}
	rows, err := tx.Raw(`WITH granted AS (
		UPDATE wh_deliveries d SET token = gen_random_uuid()::text, expiry = ?, stale = FALSE
		FROM wh_events ev
		WHERE (?) AND ev.tenant = d.tenant AND ev.id = d.event_id
		RETURNING d.seq,d.id,d.tenant,d.event_id,d.endpoint_id,d.attempts,d.token,d.expiry,ev.type,ev.payload
	)
	SELECT id,tenant,event_id,endpoint_id,attempts,token,expiry,type,payload FROM granted ORDER BY seq`, expiry, selection).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	batch := make([]*w.Delivery, 0, len(picked))
	for rows.Next() {
		d := new(w.Delivery)
		var until int64
		var id string
		if err := rows.Scan(&d.ID, &d.Event.Tenant, &d.Event.ID, &id, &d.Attempts, &d.Lease, &until, &d.Event.Type, &d.Event.Payload); err != nil {
			return nil, err
		}
		d.LeaseUntil = time.Unix(0, until).UTC()
		var found bool
		d.Endpoint, found = targets[id]
		if !found {
			return nil, w.ErrLeaseLost
		}
		if s.cfg.Capacity() > 1 {
			d.Endpoint.Secrets = slices.Clone(d.Endpoint.Secrets)
		}
		batch = append(batch, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(batch) != len(picked) {
		return nil, w.ErrLeaseLost
	}
	return batch, nil
}

// Delete receipts for exactly the deliveries won by this DELETE. A racing
// Replay either reopens its delivery first or finds no delivery to reopen.
func purgePostgresDeliveries(tx *gorm.DB, cutoff int64) error {
	return tx.Exec(`WITH removed AS (
		DELETE FROM wh_deliveries WHERE done AND updated_ns < ? RETURNING id
	)
	DELETE FROM wh_attempts a USING removed r WHERE a.delivery_id = r.id`, cutoff).Error
}
