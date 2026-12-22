package humantask

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Open creates tasks atomically and returns them in request order. Reopening
// the same run and task keys with identical inputs returns the original tasks.
func (s *Service) Open(ctx context.Context, req OpenRequest) ([]Task, error) {
	if !validID(req.TenantID, 128) || !validID(string(req.RunID), 36) ||
		!validID(string(req.Token), 1024) || len(req.Tasks) == 0 {
		return nil, fmt.Errorf("%w: tenant, run, token and tasks are required", ErrInvalid)
	}
	order := make([]int, len(req.Tasks))
	for i, spec := range req.Tasks {
		if !validID(spec.TaskKey, 191) || !validID(spec.AssigneeID, 128) {
			return nil, fmt.Errorf("%w: invalid task key or assignee at index %d", ErrInvalid, i)
		}
		order[i] = i
	}
	// Use the same lock order for overlapping batches.
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(req.Tasks[a].TaskKey, req.Tasks[b].TaskKey) })
	for i := 1; i < len(order); i++ {
		if req.Tasks[order[i-1]].TaskKey == req.Tasks[order[i]].TaskKey {
			return nil, fmt.Errorf("%w: duplicate task key %q", ErrInvalid, req.Tasks[order[i]].TaskKey)
		}
	}

	result := make([]Task, len(req.Tasks))
	err := gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		now := taskTime(s.now())
		var deadline *time.Time
		if !req.DeadlineAt.IsZero() {
			at := taskTime(req.DeadlineAt)
			deadline = &at
		}
		created := false
		for _, i := range order {
			spec := req.Tasks[i]
			row := taskRow{
				ID: rand.Text(), TenantID: req.TenantID, RunID: req.RunID, TaskKey: spec.TaskKey,
				AssigneeID: spec.AssigneeID, Token: req.Token, Title: spec.Title, SubjectRef: spec.SubjectRef,
				FormRef: spec.FormRef, Status: Open, CreatedAt: now, DeadlineAt: deadline,
			}
			insert := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "run_id"}, {Name: "task_key"}}, DoNothing: true,
			}).Create(&row)
			if insert.Error != nil {
				return insert.Error
			}
			var stored taskRow
			if err := tx.Where("run_id = ? AND task_key = ?", req.RunID, spec.TaskKey).Take(&stored).Error; err != nil {
				return err
			}
			if !sameTask(stored, row) {
				return fmt.Errorf("%w: task key %q was opened with different inputs", ErrConflict, row.TaskKey)
			}
			created = created || stored.ID == row.ID
			result[i] = stored.task()
		}
		if created {
			bound, err := s.client.WithStore(s.store.WithTx(tx))
			if err != nil {
				return err
			}
			run, found, err := bound.Find(txCtx, req.RunID)
			if err != nil {
				return err
			}
			if !found {
				return ErrNotFound
			}
			if run.Status.Ended() {
				return ErrClosed
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func sameTask(a, b taskRow) bool {
	sameDeadline := a.DeadlineAt == nil && b.DeadlineAt == nil ||
		a.DeadlineAt != nil && b.DeadlineAt != nil && a.DeadlineAt.Equal(*b.DeadlineAt)
	return a.TenantID == b.TenantID && a.RunID == b.RunID && a.TaskKey == b.TaskKey &&
		a.AssigneeID == b.AssigneeID && a.Token == b.Token &&
		a.Title == b.Title && a.SubjectRef == b.SubjectRef && a.FormRef == b.FormRef && sameDeadline
}

// Submit records one decision and enqueues it using the workflow transaction.
// A repeated request returns the original decision even after the run ends.
func (s *Service) Submit(ctx context.Context, actor Actor, req SubmitRequest) (Decision, error) {
	if !actor.valid() || !validID(req.TaskID, 40) || !validID(req.RequestID, 191) || !validID(req.Action, 128) {
		return Decision{}, fmt.Errorf("%w: actor, task, request ID and action are required", ErrInvalid)
	}
	data, err := normalizeDecisionData(req.Data)
	if err != nil {
		return Decision{}, err
	}
	var result Decision
	err = gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		now := taskTime(s.now())
		// Claim the open task with a conditional write. This also avoids
		// upgrading a SQLite read transaction under competing submissions.
		claimed := tx.Model(&taskRow{}).
			Where("id = ? AND tenant_id = ? AND assignee_id = ? AND status = ?", req.TaskID, actor.TenantID, actor.UserID, Open).
			Where("(deadline_at IS NULL OR deadline_at >= ?)", now).
			Updates(map[string]any{"status": Submitted, "closed_at": now})
		if claimed.Error != nil {
			return claimed.Error
		}
		task, err := findTask(tx, actor, req.TaskID)
		if err != nil {
			return err
		}
		row := decisionRow{
			TaskID: task.ID, RequestID: req.RequestID, ActorID: actor.UserID,
			Action: req.Action, Comment: req.Comment, Data: data, SubmittedAt: now,
		}
		if claimed.RowsAffected == 0 {
			switch {
			case task.Status == Submitted:
				var prior decisionRow
				if err := tx.Where("task_id = ?", task.ID).Take(&prior).Error; err != nil {
					return err
				}
				if prior.RequestID != row.RequestID || prior.ActorID != row.ActorID || prior.Action != row.Action ||
					prior.Comment != row.Comment || !bytes.Equal(prior.Data, row.Data) {
					return ErrConflict
				}
				result = prior.decision()
				return nil
			case task.Status == Closed:
				return ErrClosed
			default:
				return ErrExpired
			}
		}

		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		bound, err := s.client.WithStore(taskSignalStore{Store: s.store.WithTx(tx), deadline: task.DeadlineAt})
		if err != nil {
			return err
		}
		decision := row.decision()
		delivery, err := bound.Signal(txCtx, workflows.Signal[Decision]{
			RunID: task.RunID, Token: task.Token, MessageID: "humantask/" + task.ID, Value: decision,
		})
		if err != nil {
			return err
		}
		switch delivery.Kind {
		case workflows.SignalStored:
			result = decision
			return nil
		case workflows.SignalNoOwner:
			run, found, err := bound.Find(txCtx, task.RunID)
			if err != nil {
				return err
			}
			if !found || run.Status.Ended() {
				return ErrClosed
			}
			return ErrNotReady
		default:
			// A local retry is handled above. A duplicate on the first local
			// submission indicates someone else used the reserved message ID.
			return fmt.Errorf("%w: unexpected signal result %q", ErrConflict, delivery.Kind)
		}
	})
	if err != nil {
		return Decision{}, err
	}
	return result, nil
}

// Use the same receipt time the workflow will compare against its wait cutoff.
// An embedded Store preserves transactional codec lookup and commit scheduling.
type taskSignalStore struct {
	*gormstore.Store
	deadline *time.Time
}

var (
	_ store.CommitScheduler   = taskSignalStore{}
	_ store.SignalTargetStore = taskSignalStore{}
)

func (s taskSignalStore) Signal(ctx context.Context, req store.SignalRequest) (store.SignalResult, error) {
	if s.deadline != nil && req.ReceivedAt.After(*s.deadline) {
		return store.SignalResult{}, ErrExpired
	}
	return s.Store.Signal(ctx, req)
}

func normalizeDecisionData(data json.RawMessage) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("%w: decision data must be JSON", ErrInvalid)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("%w: decode decision data: %v", ErrInvalid, err)
	}
	return json.Marshal(value)
}

func findTask(db *gorm.DB, actor Actor, id string) (taskRow, error) {
	var row taskRow
	err := db.Where("id = ? AND tenant_id = ?", id, actor.TenantID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return taskRow{}, ErrNotFound
	}
	if err != nil {
		return taskRow{}, err
	}
	if row.TenantID != actor.TenantID || row.ID != id {
		return taskRow{}, ErrNotFound
	}
	if row.AssigneeID != actor.UserID {
		return taskRow{}, ErrForbidden
	}
	return row, nil
}

// CloseOpen closes the selected open tasks. Already closed or submitted tasks
// retain their original status and history.
func (s *Service) CloseOpen(ctx context.Context, req CloseRequest) error {
	_, err := s.closeOpen(ctx, req)
	return err
}

func (s *Service) closeOpen(ctx context.Context, req CloseRequest) (int64, error) {
	if !validID(req.TenantID, 128) || !validID(string(req.RunID), 36) || !validID(req.Reason, 128) {
		return 0, fmt.Errorf("%w: tenant, run and close reason are required", ErrInvalid)
	}
	for _, id := range req.TaskIDs {
		if !validID(id, 40) {
			return 0, fmt.Errorf("%w: invalid task ID", ErrInvalid)
		}
	}
	if len(req.TaskIDs) == 0 {
		return 0, nil
	}
	result := s.db.WithContext(ctx).Model(&taskRow{}).
		Where("id IN ? AND status = ?", req.TaskIDs, Open).
		Scopes(exactIdentity("", "tenant_id", req.TenantID), exactIdentity("", "run_id", string(req.RunID))).
		Updates(map[string]any{"status": Closed, "closed_at": taskTime(s.now()), "close_reason": req.Reason})
	return result.RowsAffected, result.Error
}
