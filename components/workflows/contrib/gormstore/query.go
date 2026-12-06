package gormstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

// ErrSignalSnapshot means the enclosing PostgreSQL transaction must be retried
// with a fresh snapshot before resolving a signal for an invisible run.
var ErrSignalSnapshot = errors.New("workflows: transaction snapshot cannot confirm signal ownership")

func (s *Store) Find(ctx context.Context, id store.RunID) (store.RunRecord, bool, error) {
	db, err := s.sessionDB(ctx)
	if err != nil {
		return store.RunRecord{}, false, err
	}
	var row runRow
	found, err := take(s.runs(db).Where("id = ?", id), &row)
	if err != nil || !found || row.ID != id {
		return store.RunRecord{}, false, err
	}
	records, err := s.hydrate(db, []runRow{row}, false)
	if err != nil {
		return store.RunRecord{}, false, err
	}
	return records[0], true, nil
}

func (s *Store) SignalCodecID(ctx context.Context, id store.RunID) (string, bool, error) {
	read := func(db *gorm.DB, lock bool) (runRow, bool, error) {
		q := s.runs(db).Select("id", "codec_id", "status").Where("id = ?", id)
		if lock {
			q = forUpdate(q)
		}
		var row runRow
		found, err := take(q, &row)
		return row, found && row.ID == id, err
	}
	raw, err := s.rawDB(ctx)
	if err != nil {
		return "", false, err
	}
	row, found, err := read(raw.WithContext(ctx), false)
	if err != nil || (found && !row.Status.Ended()) || transactionPool(raw) == nil {
		return row.CodecID, found && !row.Status.Ended(), err
	}

	// An active run has an immutable codec ID. A negative read inside a business
	// transaction needs a current read or an error the caller can retry.
	err = s.write(ctx, func(tx *gorm.DB) error {
		var err error
		row, found, err = read(tx, true)
		if err == nil && !found {
			return s.checkSignalSnapshot(ctx, tx)
		}
		return err
	})
	return row.CodecID, found && !row.Status.Ended(), err
}

func (s *Store) checkSignalSnapshot(ctx context.Context, tx *gorm.DB) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	raw, err := s.rawDB(ctx)
	if err != nil {
		return err
	}
	if transactionPool(raw) == nil {
		return nil
	}
	var isolation string
	if err := tx.Raw("SHOW transaction_isolation").Scan(&isolation).Error; err != nil {
		return err
	}
	// A PostgreSQL locking read can report a serialization error for a
	// changed row, but it cannot see rows inserted after a fixed snapshot.
	if isolation == "repeatable read" || isolation == "serializable" {
		return ErrSignalSnapshot
	}
	return nil
}

func (s *Store) List(ctx context.Context, filter store.Filter) (store.RunPage, error) {
	db, err := s.sessionDB(ctx)
	if err != nil {
		return store.RunPage{}, err
	}
	q := s.runs(db)
	if filter.Definition.Name != "" {
		q = q.Where("name_hash = ?", identifier.Hash(filter.Definition.Name))
	}
	if filter.Definition.Version > 0 {
		q = q.Where("version = ?", filter.Definition.Version)
	}
	if filter.Queue != "" {
		q = q.Where("queue_hash = ?", identifier.Hash(filter.Queue))
	}
	if filter.Status != "" {
		q = q.Where("status = ?", filter.Status)
	}
	if filter.AfterID != "" {
		q = q.Where("id < ?", filter.AfterID)
	}
	for key, value := range filter.Attributes {
		matching := s.attributes(db).Select("run_id").
			Where("name_hash = ? AND value_hash = ?", identifier.Hash(key), identifier.Hash(value))
		q = q.Where("id IN (?)", matching)
	}
	limit := pageLimit(filter.Limit)
	var rows []runRow
	if err := q.Order("id DESC").Limit(extraRow(limit)).Find(&rows).Error; err != nil {
		return store.RunPage{}, err
	}
	var page store.RunPage
	if len(rows) > limit {
		rows, page.NextID = rows[:limit], rows[limit-1].ID
	}
	runs, err := s.hydrate(db, rows, false)
	page.Runs = runs
	return page, err
}

func (s *Store) hydrate(db *gorm.DB, rows []runRow, locked bool) ([]store.RunRecord, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	records := make([]store.RunRecord, len(rows))
	index := make(map[store.RunID]int, len(rows))
	for i, row := range rows {
		index[row.ID] = i
	}
	// Bound each query's placeholder count even when the requested page is large.
	const batch = 500
	for start := 0; start < len(rows); start += batch {
		end := min(start+batch, len(rows))
		chunk := rows[start:end]
		ids := make([]store.RunID, len(chunk))
		for i, row := range chunk {
			ids[i] = row.ID
		}

		pq := s.payloads(db).Where("run_id IN ?", ids)
		if locked {
			pq = forUpdate(pq)
		}
		var payloads []runPayloadRow
		if err := pq.Find(&payloads).Error; err != nil {
			return nil, err
		}
		byID := make(map[store.RunID]*runPayloadRow, len(payloads))
		for i := range payloads {
			byID[payloads[i].RunID] = &payloads[i]
		}
		for i, row := range chunk {
			record, err := row.record(byID[row.ID])
			if err != nil {
				return nil, err
			}
			records[start+i] = record
		}

		aq := s.attributes(db).Where("run_id IN ?", ids)
		if locked {
			aq = forUpdate(aq)
		}
		var attrs []attributeRow
		if err := aq.Find(&attrs).Error; err != nil {
			return nil, err
		}
		for _, row := range attrs {
			i, found := index[row.RunID]
			if !found {
				continue
			}
			if records[i].Attributes == nil {
				records[i].Attributes = make(map[string]string)
			}
			records[i].Attributes[row.Name] = row.Value
		}
	}
	return records, nil
}

func (s *Store) Journal(ctx context.Context, id store.RunID, req store.PageRequest) (store.JournalPage, error) {
	db, err := s.sessionDB(ctx)
	if err != nil {
		return store.JournalPage{}, err
	}
	limit := pageLimit(req.Limit)
	var rows []entryRow
	err = s.entries(db).
		Where("run_id = ? AND ordinal > ?", id, req.After).Order("ordinal").Limit(extraRow(limit)).Find(&rows).Error
	if err != nil {
		return store.JournalPage{}, err
	}
	var page store.JournalPage
	if len(rows) > limit {
		rows, page.NextAfter = rows[:limit], rows[limit-1].Ordinal
	}
	page.Entries = entriesOf(rows)
	return page, nil
}

func entriesOf(rows []entryRow) []store.Entry {
	var entries []store.Entry
	for _, row := range rows {
		entries = append(entries, row.entry())
	}
	return entries
}

func (s *Store) WaitingFor(ctx context.Context, token string) (store.WaitRecord, bool, error) {
	db, err := s.sessionDB(ctx)
	if err != nil {
		return store.WaitRecord{}, false, err
	}
	var row tokenRow
	found, err := take(s.tokens(db).
		Where("hash = ? AND sequence > 0", identifier.Hash(token)), &row)
	return row.wait(), found, err
}

func (s *Store) Due(ctx context.Context, req store.DueRequest) ([]store.DueRun, error) {
	if req.Limit <= 0 {
		return nil, fmt.Errorf("%w: due limit must be positive", store.ErrInvalid)
	}
	if len(req.Filter.Definitions) == 0 {
		return nil, ctx.Err()
	}
	db, err := s.sessionDB(ctx)
	if err != nil {
		return nil, err
	}
	definitions := make([]string, len(req.Filter.Definitions))
	for i, definition := range req.Filter.Definitions {
		definitions[i] = definitionHash(definition)
	}
	var queues []string
	if len(req.Filter.Queues) > 0 {
		queues = make([]string, len(req.Filter.Queues))
		for i, queue := range req.Filter.Queues {
			queues[i] = identifier.Hash(queue)
		}
	}
	system, err := s.systemNow(db)
	if err != nil {
		return nil, err
	}
	base := func() *gorm.DB {
		q := s.runs(db).Where("definition_hash IN ?", definitions)
		if len(queues) > 0 {
			q = q.Where("queue_hash IN ?", queues)
		}
		return q.Select("id", "definition_name", "version", "queue", "wake_at").Order("id").Limit(req.Limit)
	}

	ready := s.tokens(db).Select("run_id").Where("ready = ?", true)
	queries := []*gorm.DB{
		base().Where("status = ? AND (wake_at IS NULL OR wake_at <= ?)", store.StatusPending, timestamp{req.LogicalNow}),
		base().Where("status = ? AND (retry_at IS NULL OR retry_at <= ?) AND wake_at IS NOT NULL AND wake_at <= ?",
			store.StatusWaiting, timestamp{req.LogicalNow}, timestamp{req.LogicalNow}),
		base().Where("status = ? AND (retry_at IS NULL OR retry_at <= ?) AND id IN (?)",
			store.StatusWaiting, timestamp{req.LogicalNow}, ready),
		base().Where("status = ? AND (lease_expires_at IS NULL OR lease_expires_at <= ?)", store.StatusRunning, timestamp{system}),
	}

	capHint := min(req.Limit, 256)
	seen := make(map[store.RunID]struct{}, capHint)
	targets := make([]store.DueRun, 0, capHint)
	for _, q := range queries {
		var rows []runRow
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, ok := seen[row.ID]; ok {
				continue
			}
			seen[row.ID] = struct{}{}
			targets = append(targets, row.target())
		}
	}
	slices.SortFunc(targets, func(a, b store.DueRun) int { return cmp.Compare(a.ID, b.ID) })
	if len(targets) > req.Limit {
		targets = targets[:req.Limit]
	}
	return targets, nil
}

func (s *Store) Prune(ctx context.Context, req store.PruneRequest) (int64, error) {
	var n int64
	err := s.write(ctx, func(tx *gorm.DB) error {
		ended := []store.Status{store.StatusCompleted, store.StatusFailed, store.StatusCancelled}
		var candidates []store.RunID
		err := s.runs(tx).
			Where("status IN ? AND finished_at < ?", ended, timestamp{req.Before}).
			Order("finished_at, id").Limit(pageLimit(req.Limit)).Pluck("id", &candidates).Error
		if err != nil {
			return err
		}
		// Acquire the same primary-key lock as Retry before touching terminal
		// indexes or related data. A candidate may have become active since the scan.
		slices.Sort(candidates)
		ids := make([]store.RunID, 0, len(candidates))
		for _, id := range candidates {
			row, found, err := s.lockRun(tx, id)
			if err != nil {
				return err
			}
			if found && row.Status.Ended() && row.FinishedAt != nil && row.FinishedAt.Before(req.Before) {
				ids = append(ids, id)
			}
		}
		for batch := range slices.Chunk(ids, 500) {
			deleted, err := s.deleteRuns(tx, batch)
			if err != nil {
				return err
			}
			n += deleted
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) deleteRuns(tx *gorm.DB, ids []store.RunID) (int64, error) {
	for _, deletion := range []struct {
		query *gorm.DB
		model any
	}{
		{s.payloads(tx), &runPayloadRow{}}, {s.entries(tx), &entryRow{}}, {s.attributes(tx), &attributeRow{}},
		{s.tokens(tx), &tokenRow{}}, {s.signals(tx), &signalRow{}},
	} {
		if err := deletion.query.Where("run_id IN ?", ids).Delete(deletion.model).Error; err != nil {
			return 0, err
		}
	}
	deleted := s.runs(tx).Where("id IN ?", ids).Delete(&runRow{})
	return deleted.RowsAffected, deleted.Error
}

func pageLimit(n int) int {
	if n <= 0 {
		return 100
	}
	return n
}

func extraRow(limit int) int {
	if limit == math.MaxInt {
		return limit
	}
	return limit + 1
}
