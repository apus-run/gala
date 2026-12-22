package humantask

import (
	"context"
	"fmt"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"gorm.io/gorm"
)

const (
	reasonRunCancelled = "run_cancelled"
	reasonRunCompleted = "run_completed"
)

// CancellationTasks identifies the known tasks in one receiving tenant.
type CancellationTasks struct {
	TenantID string
	TaskIDs  []string
}

type CancelRunRequest struct {
	RunID  workflows.RunID
	Reason string // Saved as the workflow cancellation reason.
	Tasks  []CancellationTasks
}

// CancelRun cancels a run and closes the explicitly identified open tasks in
// one transaction. The application must authorize the cancellation and supply
// the task IDs for each receiving tenant. Empty task lists close no tasks.
// The boolean reports whether the run changed to cancelled. Retrying an
// already cancelled run can still close remaining tasks.
func (s *Service) CancelRun(ctx context.Context, req CancelRunRequest) (bool, error) {
	if !validID(string(req.RunID), 36) {
		return false, fmt.Errorf("%w: run is required", ErrInvalid)
	}
	var changed bool
	err := gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		scoped := *s
		scoped.db = tx
		// Submit also touches tasks before the run. Keep that lock order.
		for _, group := range req.Tasks {
			if err := scoped.CloseOpen(txCtx, CloseRequest{
				TenantID: group.TenantID, RunID: req.RunID, TaskIDs: group.TaskIDs, Reason: reasonRunCancelled,
			}); err != nil {
				return err
			}
		}
		client, err := s.client.WithStore(s.store.WithTx(tx))
		if err != nil {
			return err
		}
		changed, err = client.Cancel(txCtx, req.RunID, req.Reason)
		if err != nil || changed {
			return err
		}
		run, found, err := client.Find(txCtx, req.RunID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if run.Status != workflows.StatusCancelled {
			return ErrClosed
		}
		return nil
	})
	return changed && err == nil, err
}

// ReconcilePage describes one page of raw open tasks scanned in a tenant.
// Missing and failed runs are reported for application review.
type ReconcilePage struct {
	Scanned     int
	Closed      int64
	MissingRuns []workflows.RunID
	FailedRuns  []workflows.RunID
	Next        *Cursor
}

// ReconcileOpen closes leftover open tasks for cancelled and completed runs.
// Failed runs may be retried, and missing runs require manual review, so this
// operation leaves both unchanged. Scan advances over already valid and
// reported tasks as well as tasks it repairs. On error retry the same input
// cursor; a prior successful close is safe to repeat.
func (s *Service) ReconcileOpen(ctx context.Context, tenantID string, req PageRequest) (ReconcilePage, error) {
	limit, err := pageLimit(req)
	if err != nil || !validID(tenantID, 128) {
		return ReconcilePage{}, ErrInvalid
	}

	q := s.db.WithContext(ctx).Model(&taskRow{}).Scopes(exactIdentity("", "tenant_id", tenantID)).
		Where("status = ?", Open)
	var rows []taskRow
	if err := taskCursor(q, req.After).Select("id", "run_id", "created_at").
		Order("created_at ASC, id ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return ReconcilePage{}, err
	}
	var page ReconcilePage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.Next = &Cursor{Time: last.CreatedAt, ID: last.ID}
	}
	page.Scanned = len(rows)
	if len(rows) == 0 {
		return page, nil
	}

	runIDs := make([]workflows.RunID, 0, len(rows))
	taskIDs := make(map[workflows.RunID][]string)
	for _, row := range rows {
		if _, ok := taskIDs[row.RunID]; !ok {
			runIDs = append(runIDs, row.RunID)
		}
		taskIDs[row.RunID] = append(taskIDs[row.RunID], row.ID)
	}
	var statuses []struct {
		ID     workflows.RunID
		Status workflows.Status
	}
	if err := s.db.WithContext(ctx).Table(s.store.TableNames().Runs).Select("id", "status").
		Where("id IN ?", runIDs).Find(&statuses).Error; err != nil {
		return ReconcilePage{}, err
	}
	byRun := make(map[workflows.RunID]workflows.Status, len(statuses))
	for _, row := range statuses {
		byRun[row.ID] = row.Status
	}

	for _, id := range runIDs {
		var reason string
		switch byRun[id] {
		case "":
			page.MissingRuns = append(page.MissingRuns, id)
		case workflows.StatusFailed:
			page.FailedRuns = append(page.FailedRuns, id)
		case workflows.StatusCancelled:
			reason = reasonRunCancelled
		case workflows.StatusCompleted:
			reason = reasonRunCompleted
		}
		if reason != "" {
			closed, err := s.closeOpen(ctx, CloseRequest{
				TenantID: tenantID, RunID: id, TaskIDs: taskIDs[id], Reason: reason,
			})
			if err != nil {
				return ReconcilePage{}, err
			}
			page.Closed += closed
		}
	}
	return page, nil
}
