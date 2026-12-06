package gormstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) Create(ctx context.Context, req store.CreateRequest) (store.CreateResult, error) {
	if err := req.Validate(); err != nil {
		return store.CreateResult{}, err
	}
	row, payload, err := newRun(req)
	if err != nil {
		return store.CreateResult{}, err
	}
	var result store.CreateResult
	err = s.write(ctx, func(tx *gorm.DB) error {
		err := s.insertRun(tx, &row)
		if err != nil {
			owner, found, lookupErr := s.uniqueOwner(tx, row.UniqueHash)
			if lookupErr != nil {
				return lookupErr
			}
			if !found {
				return err
			}
			if owner.definition() != req.Definition {
				return &store.UniqueConflictError{RunID: owner.ID, Definition: owner.definition()}
			}
			result.Run = owner.target()
			return nil
		}
		if err := s.createRelated(tx, req, payload); err != nil {
			return err
		}
		result = store.CreateResult{Run: row.target(), Created: true}
		return nil
	})
	if err != nil {
		return store.CreateResult{}, err
	}
	return result, nil
}

func (s *Store) insertRun(tx *gorm.DB, row *runRow) error {
	insert := func(db *gorm.DB) error { return s.runs(db).Create(row).Error }
	if row.UniqueHash == nil {
		return insert(tx)
	}
	// Isolate a unique-key collision so PostgreSQL can still read the owner.
	return savepoint(tx, insert)
}

func (s *Store) uniqueOwner(tx *gorm.DB, hash *string) (runRow, bool, error) {
	if hash == nil {
		return runRow{}, false, nil
	}
	var r runRow
	q := s.runs(tx).Where("unique_hash = ?", *hash)
	if tx.Dialector.Name() != "sqlite" {
		// MySQL needs a current read even inside a business transaction that
		// already read an older snapshot. Share locks allow concurrent lookups.
		q = q.Clauses(clause.Locking{Strength: "SHARE"})
	}
	found, err := take(q, &r)
	return r, found, err
}

func (s *Store) createRelated(tx *gorm.DB, req store.CreateRequest, payload runPayloadRow) error {
	if err := s.payloads(tx).Create(&payload).Error; err != nil {
		return err
	}
	if len(req.Attributes) > 0 {
		attrs := make([]attributeRow, 0, len(req.Attributes))
		for name, value := range req.Attributes {
			attrs = append(attrs, newAttribute(req.RunID, name, value))
		}
		if err := s.attributes(tx).CreateInBatches(&attrs, 100).Error; err != nil {
			return err
		}
	}
	return s.claimTokens(tx, req.RunID, req.Tokens)
}

func (s *Store) claimTokens(tx *gorm.DB, id store.RunID, tokens []string) error {
	ordered := slices.Clone(tokens)
	slices.Sort(ordered)
	for _, name := range slices.Compact(ordered) {
		if _, err := s.takeToken(tx, id, name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) takeToken(tx *gorm.DB, id store.RunID, name string) (tokenRow, error) {
	hash := identifier.Hash(name)
	proposed := tokenRow{Hash: hash, Token: name, RunID: id}
	q := s.tokens(tx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "hash"}}, DoNothing: true,
	})
	if err := q.Create(&proposed).Error; err != nil {
		return tokenRow{}, err
	}
	var token tokenRow
	if err := forUpdate(s.tokens(tx)).Where("hash = ?", hash).Take(&token).Error; err != nil {
		return tokenRow{}, err
	}
	if token.RunID != id {
		return tokenRow{}, &store.TokenOwnedError{Token: name, Owner: token.RunID}
	}
	return token, nil
}

func (s *Store) Signal(ctx context.Context, req store.SignalRequest) (store.SignalResult, error) {
	if err := req.Validate(); err != nil {
		return store.SignalResult{}, err
	}
	result := store.SignalResult{Kind: store.SignalNoOwner}
	err := s.write(ctx, func(tx *gorm.DB) error {
		run, exists, err := s.lockRun(tx, req.RunID)
		if err != nil || run.Status.Ended() {
			return err
		}
		if !exists {
			return s.checkSignalSnapshot(ctx, tx)
		}
		var token tokenRow
		found, err := take(forUpdate(s.tokens(tx)).
			Where("hash = ? AND run_id = ?", identifier.Hash(req.Token), req.RunID), &token)
		if err != nil || !found {
			return err
		}
		row, kind, err := s.appendSignal(tx, req, token.Hash)
		if err != nil {
			return err
		}
		if token.Sequence == row.Sequence && !token.Ready &&
			(token.Deadline == nil || !row.ReceivedAt.After(token.Deadline.Time)) {
			if err := s.tokens(tx).Where("hash = ?", token.Hash).UpdateColumn("ready", true).Error; err != nil {
				return err
			}
			token.Ready = true
		}
		result = store.SignalResult{
			Kind: kind, Run: run.target(), Sequence: row.Sequence,
			Ready: token.Ready && !fromTime(run.RetryAt).After(req.ReceivedAt),
		}
		return nil
	})
	if err != nil {
		return store.SignalResult{}, err
	}
	return result, nil
}

func (s *Store) signalRows(tx *gorm.DB, id store.RunID, tokenHash string) *gorm.DB {
	return forUpdate(s.signals(tx)).Where("run_id = ? AND token_hash = ?", id, tokenHash)
}

func (s *Store) appendSignal(tx *gorm.DB, req store.SignalRequest, tokenHash string) (signalRow, store.SignalKind, error) {
	msgID := identifier.Hash(req.MessageID)
	var existing signalRow
	found, err := take(s.signalRows(tx, req.RunID, tokenHash).Where("message_id = ?", msgID), &existing)
	if err != nil {
		return signalRow{}, store.SignalUnknown, err
	}
	if found {
		return existing, store.SignalDuplicate, nil
	}
	var last signalRow
	if _, err := take(s.signalRows(tx, req.RunID, tokenHash).Select("sequence").Order("sequence DESC"), &last); err != nil {
		return signalRow{}, store.SignalUnknown, err
	}
	row := signalRow{
		RunID: req.RunID, TokenHash: tokenHash, MessageID: msgID, Sequence: last.Sequence + 1,
		Payload: req.Payload, ReceivedAt: timestamp{req.ReceivedAt},
	}
	err = s.signals(tx).Create(&row).Error
	return row, store.SignalStored, err
}

func (s *Store) Cancel(ctx context.Context, req store.CancelRequest) (bool, error) {
	var changed bool
	err := s.write(ctx, func(tx *gorm.DB) error {
		r, found, err := s.lockRun(tx, req.RunID)
		if err != nil || !found || r.Status.Ended() {
			return err
		}
		changed = true
		return s.end(tx, r, store.StatusCancelled, nil, req.Reason, "", req.Now)
	})
	return changed && err == nil, err
}

func (s *Store) Retry(ctx context.Context, req store.RetryRequest) (bool, error) {
	var changed bool
	err := s.write(ctx, func(tx *gorm.DB) error {
		r, found, err := s.lockRun(tx, req.RunID)
		if err != nil || !found || r.Status != store.StatusFailed || r.Purged {
			return err
		}
		var payload runPayloadRow
		hasPayload, err := take(forUpdate(s.payloads(tx)).Where("run_id = ?", r.ID), &payload)
		if err != nil {
			return err
		}
		var tokens []string
		if hasPayload && len(payload.Claims) > 0 {
			if err := json.Unmarshal(payload.Claims, &tokens); err != nil {
				return err
			}
		}
		hash := uniqueHash(r.DefinitionName, r.UniqueValue)
		err = savepoint(tx, func(sp *gorm.DB) error {
			return s.updateRun(sp, r.ID, map[string]any{
				"unique_hash": hash, "status": store.StatusPending, "wake_at": nullable(req.Now),
				"finished_at": nil,
			})
		})
		if err != nil {
			owner, found, lookupErr := s.uniqueOwner(tx, hash)
			if lookupErr != nil {
				return lookupErr
			}
			if found && owner.ID != r.ID {
				return &store.UniqueConflictError{RunID: owner.ID, Definition: owner.definition()}
			}
			return err
		}
		if hasPayload {
			if err := s.payloads(tx).Where("run_id = ?", r.ID).UpdateColumn("failure", "").Error; err != nil {
				return err
			}
		}
		if err := s.claimTokens(tx, r.ID, tokens); err != nil {
			return err
		}
		changed = true
		return s.entries(tx).Where("run_id = ? AND status = ?", r.ID, store.EntryFailed).Delete(&entryRow{}).Error
	})
	return changed && err == nil, err
}

func (s *Store) end(tx *gorm.DB, r runRow, status store.Status, output []byte, failure string, next store.RunID, now time.Time) error {
	fields := map[string]any{
		"status": status, "continued_to": next,
		"wake_at": nil, "retry_at": nil, "finished_at": nullable(now), "lease_token": "", "lease_expires_at": nil,
	}
	if !r.KeepAfterFinish || next != "" {
		fields["unique_hash"] = nil
	}
	if r.PurgeData {
		fields["purged"] = true
		if !r.KeepAfterFinish {
			fields["unique_value"] = ""
		}
		if err := s.payloads(tx).Where("run_id = ?", r.ID).Delete(&runPayloadRow{}).Error; err != nil {
			return err
		}
		if err := s.entries(tx).Where("run_id = ?", r.ID).
			UpdateColumns(map[string]any{"output": nil, "failure": "", "token": ""}).Error; err != nil {
			return err
		}
	} else {
		if err := s.payloads(tx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "run_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"output", "failure"}),
		}).Create(&runPayloadRow{RunID: r.ID, Output: output, Failure: failure}).Error; err != nil {
			return err
		}
	}
	if err := s.tokens(tx).Where("run_id = ?", r.ID).Delete(&tokenRow{}).Error; err != nil {
		return err
	}
	if status != store.StatusFailed || r.PurgeData {
		if err := s.signals(tx).Where("run_id = ?", r.ID).Delete(&signalRow{}).Error; err != nil {
			return err
		}
	}
	return s.updateRun(tx, r.ID, fields)
}

func (s *Store) updateRun(tx *gorm.DB, id store.RunID, fields map[string]any) error {
	return s.runs(tx).Where("id = ?", id).UpdateColumns(fields).Error
}

func take[T any](query *gorm.DB, row *T) (bool, error) {
	err := query.Take(row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func continuation(old runRow, next store.CreateRequest) (store.CreateRequest, error) {
	if next.RunID == old.ID || next.Definition.Name != old.DefinitionName {
		return store.CreateRequest{}, fmt.Errorf("%w: continuation requires a new run of the same definition name", store.ErrInvalid)
	}
	next.Unique = store.UniqueKey{Value: old.UniqueValue, KeepAfterFinish: old.KeepAfterFinish}
	next.PurgeData = next.PurgeData || old.PurgeData
	return next, nil
}
