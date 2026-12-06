package gormstore

import (
	"context"
	"fmt"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) Claim(ctx context.Context, req store.ClaimRequest) (store.Claim, error) {
	if req.TTL <= 0 {
		return store.Claim{}, fmt.Errorf("%w: lease TTL must be positive", store.ErrInvalid)
	}
	var claim store.Claim
	err := s.write(ctx, func(tx *gorm.DB) error {
		r, found, err := s.lockRun(tx, req.RunID)
		if err != nil {
			return err
		}
		if !found {
			claim.State = store.ClaimEnded
			return nil
		}
		record := store.RunRecord{
			ID: r.ID, Definition: r.definition(), Queue: r.Queue, Status: r.Status,
			WakeAt: fromTime(r.WakeAt), RetryAt: fromTime(r.RetryAt),
		}
		var ready bool
		if r.Status == store.StatusWaiting && !record.RetryAt.After(req.LogicalNow) &&
			req.Filter.Matches(record.Definition, record.Queue) {
			ready, err = s.hasReady(tx, r.ID)
			if err != nil {
				return err
			}
		}
		now, err := s.systemNow(tx)
		if err != nil {
			return err
		}
		claim.State = store.Eligibility(record, r.lease(), ready, req.Filter, req.LogicalNow, now)
		if claim.State != store.ClaimAcquired {
			return nil
		}
		r.Status, r.LeaseToken, r.LeaseEpoch, r.LeaseExpiresAt =
			store.StatusRunning, identifier.NewLeaseToken(), r.LeaseEpoch+1, nullable(now.Add(req.TTL))
		r.RetryAt = nil
		if err := s.updateRun(tx, r.ID, map[string]any{
			"status": r.Status, "lease_token": r.LeaseToken, "lease_epoch": r.LeaseEpoch, "lease_expires_at": r.LeaseExpiresAt,
			"retry_at": nil,
		}); err != nil {
			return err
		}
		records, err := s.hydrate(tx, []runRow{r}, true)
		if err != nil {
			return err
		}
		claim.Run, claim.Lease = records[0], r.lease()
		var journal []entryRow
		err = forUpdate(s.entries(tx)).Where("run_id = ?", r.ID).Order("ordinal").Find(&journal).Error
		if err == nil {
			claim.Entries = entriesOf(journal)
		}
		return err
	})
	if err != nil {
		return store.Claim{}, err
	}
	return claim, nil
}

func (s *Store) hasReady(tx *gorm.DB, id store.RunID) (bool, error) {
	var token tokenRow
	return take(forUpdate(s.tokens(tx)).
		Select("hash").Where("run_id = ? AND ready = ?", id, true), &token)
}

func (s *Store) Renew(ctx context.Context, lease store.Lease, ttl time.Duration) (store.Lease, error) {
	if ttl <= 0 {
		return store.Lease{}, fmt.Errorf("%w: lease TTL must be positive", store.ErrInvalid)
	}
	var renewed store.Lease
	err := s.write(ctx, func(tx *gorm.DB) error {
		r, now, err := s.held(tx, lease)
		if err != nil {
			return err
		}
		r.LeaseExpiresAt = nullable(now.Add(ttl))
		renewed = r.lease()
		return s.updateRun(tx, r.ID, map[string]any{"lease_expires_at": r.LeaseExpiresAt})
	})
	if err != nil {
		return store.Lease{}, err
	}
	return renewed, nil
}

func (s *Store) Record(ctx context.Context, lease store.Lease, entry store.Entry) error {
	if err := entry.ValidateRecord(); err != nil {
		return err
	}
	return s.write(ctx, func(tx *gorm.DB) error {
		if _, _, err := s.held(tx, lease); err != nil {
			return err
		}
		old, _, err := s.findEntry(tx, lease.RunID, entry.Key)
		if err != nil {
			return err
		}
		_, err = s.saveEntry(tx, lease.RunID, entry, old.Ordinal)
		return err
	})
}

func (s *Store) findEntry(tx *gorm.DB, id store.RunID, key store.OperationKey) (store.Entry, bool, error) {
	var row entryRow
	found, err := take(forUpdate(s.entries(tx)).
		Where("run_id = ? AND key_hash = ?", id, identifier.Hash(key.String())), &row)
	return row.entry(), found, err
}

func (s *Store) saveEntry(tx *gorm.DB, id store.RunID, entry store.Entry, ordinal uint64) (store.Entry, error) {
	row := entryModel(id, entry)
	q := s.entries(tx)
	if ordinal != 0 {
		if err := q.Where("ordinal = ?", ordinal).Select("*").Omit("Ordinal", "RunID", "KeyHash").Updates(&row).Error; err != nil {
			return store.Entry{}, err
		}
		row.Ordinal = ordinal
	} else if err := q.Create(&row).Error; err != nil {
		return store.Entry{}, err
	}
	return row.entry(), nil
}

func (s *Store) Wait(ctx context.Context, lease store.Lease, req store.WaitRequest) (store.WaitResult, error) {
	if err := req.Validate(); err != nil {
		return store.WaitResult{}, err
	}
	var result store.WaitResult
	err := s.write(ctx, func(tx *gorm.DB) error {
		if _, _, err := s.held(tx, lease); err != nil {
			return err
		}
		entry, found, err := s.findEntry(tx, lease.RunID, req.Key)
		if err != nil {
			return err
		}
		if found {
			if !req.Matches(entry) {
				return fmt.Errorf("%w: wait %s changed its token or sequence", store.ErrReplay, req.Key)
			}
			if entry.Status != store.EntryWaiting {
				result = store.WaitResult{State: store.WaitStateOf(entry), Entry: entry}
				return nil
			}
		} else {
			entry = store.Entry{
				Key: req.Key, Status: store.EntryWaiting, Token: req.Token, Reader: req.Reader, Sequence: req.Sequence,
				StartedAt: req.LogicalNow, WakeAt: req.Deadline,
			}
		}
		token, err := s.takeToken(tx, lease.RunID, req.Token)
		if err != nil {
			return err
		}
		entry, err = s.resolveWait(tx, req, token, entry)
		if err == nil {
			result = store.WaitResult{State: store.WaitStateOf(entry), Entry: entry}
		}
		return err
	})
	if err != nil {
		return store.WaitResult{}, err
	}
	return result, nil
}

func (s *Store) resolveWait(tx *gorm.DB, req store.WaitRequest, token tokenRow, entry store.Entry) (store.Entry, error) {
	reader, waitKey := identifier.Hash(req.Reader.String()), identifier.Hash(req.Key.String())
	if token.Sequence != 0 && (token.WaitKey != waitKey || token.Reader != reader || token.Sequence != req.Sequence) {
		return store.Entry{}, fmt.Errorf("%w: token %q already has a pending wait", store.ErrReplay, req.Token)
	}
	var signal signalRow
	found, err := take(s.signalRows(tx, token.RunID, token.Hash).Where("sequence = ?", req.Sequence), &signal)
	if err != nil {
		return store.Entry{}, err
	}
	var receivedAt *time.Time
	if found {
		receivedAt = &signal.ReceivedAt.Time
	}
	entry.ResolveWait(req.LogicalNow, receivedAt, signal.Payload)
	fields := map[string]any{"reader": "", "wait_key": "", "sequence": 0, "deadline": nil, "ready": false}
	if entry.Status == store.EntryWaiting {
		fields["reader"], fields["wait_key"] = reader, waitKey
		fields["sequence"], fields["deadline"] = req.Sequence, nullable(entry.WakeAt)
	}
	if err := s.tokens(tx).Where("hash = ?", token.Hash).UpdateColumns(fields).Error; err != nil {
		return store.Entry{}, err
	}
	return s.saveEntry(tx, token.RunID, entry, entry.Ordinal)
}

func (s *Store) SetAttribute(ctx context.Context, lease store.Lease, key, value string) error {
	if key == "" {
		return fmt.Errorf("%w: attribute key is empty", store.ErrInvalid)
	}
	return s.write(ctx, func(tx *gorm.DB) error {
		if _, _, err := s.held(tx, lease); err != nil {
			return err
		}
		attribute := newAttribute(lease.RunID, key, value)
		return s.attributes(tx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "run_id"}, {Name: "name_hash"}},
			DoUpdates: clause.AssignmentColumns([]string{"value", "value_hash"}),
		}).Create(&attribute).Error
	})
}

func (s *Store) Finish(ctx context.Context, lease store.Lease, out store.Outcome) (store.FinishResult, error) {
	if err := out.Validate(); err != nil {
		return store.FinishResult{}, err
	}
	var result store.FinishResult
	err := s.write(ctx, func(tx *gorm.DB) error {
		r, _, err := s.held(tx, lease)
		if err != nil {
			return err
		}
		switch out.Kind {
		case store.OutcomeWaiting:
			result, err = s.finishWaiting(tx, r, out)
			return err
		case store.OutcomeContinued:
			result, err = s.finishContinued(tx, r, out)
			return err
		case store.OutcomeCompleted:
			result.Status = store.StatusCompleted
			return s.end(tx, r, result.Status, out.Output, "", "", out.Now)
		default:
			result.Status = store.StatusFailed
			return s.end(tx, r, result.Status, nil, out.Error, "", out.Now)
		}
	})
	if err != nil {
		return store.FinishResult{}, err
	}
	return result, nil
}

func (s *Store) finishWaiting(tx *gorm.DB, r runRow, out store.Outcome) (store.FinishResult, error) {
	r.WakeAt = nullable(out.WakeAt)
	retryAt := out.RetryAt()
	if err := s.updateRun(tx, r.ID, map[string]any{
		"status": store.StatusWaiting, "wake_at": r.WakeAt, "retry_at": nullable(retryAt),
		"lease_token": "", "lease_expires_at": nil,
	}); err != nil {
		return store.FinishResult{}, err
	}
	var ready bool
	if !retryAt.After(out.Now) {
		var err error
		ready, err = s.hasReady(tx, r.ID)
		if err != nil {
			return store.FinishResult{}, err
		}
	}
	result := store.FinishResult{Status: store.StatusWaiting}
	target := r.target()
	if ready {
		target.WakeAt = out.Now
	}
	if ready || !target.WakeAt.IsZero() {
		result.Wakeup = &target
	}
	return result, nil
}

func (s *Store) finishContinued(tx *gorm.DB, r runRow, out store.Outcome) (store.FinishResult, error) {
	next, err := continuation(r, *out.Next)
	if err != nil {
		return store.FinishResult{}, err
	}
	row, payload, err := newRun(next)
	if err != nil {
		return store.FinishResult{}, err
	}
	if err := s.end(tx, r, store.StatusCompleted, nil, "", next.RunID, out.Now); err != nil {
		return store.FinishResult{}, err
	}
	if err := s.runs(tx).Create(&row).Error; err != nil {
		return store.FinishResult{}, err
	}
	if err := s.createRelated(tx, next, payload); err != nil {
		return store.FinishResult{}, err
	}
	target := row.target()
	return store.FinishResult{Status: store.StatusCompleted, Wakeup: &target}, nil
}
