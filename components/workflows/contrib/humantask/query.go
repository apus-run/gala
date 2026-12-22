package humantask

import (
	"context"
	"errors"
	"fmt"

	"github.com/apus-run/gala/components/workflows"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GetTask returns a task scoped to its assignee and tenant.
func (s *Service) GetTask(ctx context.Context, actor Actor, id string) (Task, error) {
	if !actor.valid() || !validID(id, 40) {
		return Task{}, ErrInvalid
	}
	row, err := findTask(s.db.WithContext(ctx), actor, id)
	return row.task(), err
}

// GetOpenTask returns a non-expired open task whose run is active.
// GetTask is also available for authorized receipt and history reads.
func (s *Service) GetOpenTask(ctx context.Context, actor Actor, id string) (Task, error) {
	if !actor.valid() || !validID(id, 40) {
		return Task{}, ErrInvalid
	}
	var row taskRow
	err := s.actionableTasks(ctx, actor).Scopes(exactIdentity("", "id", id)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Task{}, ErrNotFound
	}
	if err != nil {
		return Task{}, err
	}
	return row.task(), nil
}

func (s *Service) actionableTasks(ctx context.Context, actor Actor) *gorm.DB {
	liveRun := s.db.WithContext(ctx).Table(s.store.TableNames().Runs).Select("1").
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: clause.Column{Table: tasksTable, Name: "run_id"}}).
		Where("status IN ?", []workflows.Status{workflows.StatusPending, workflows.StatusRunning, workflows.StatusWaiting})
	return s.db.WithContext(ctx).Model(&taskRow{}).Where("status = ?", Open).
		Scopes(exactIdentity("", "tenant_id", actor.TenantID), exactIdentity("", "assignee_id", actor.UserID)).
		Where("(deadline_at IS NULL OR deadline_at >= ?)", taskTime(s.now())).
		Where("EXISTS (?)", liveRun)
}

// ListOpen lists actionable work for an authenticated actor.
func (s *Service) ListOpen(ctx context.Context, actor Actor, req PageRequest) (TaskPage, error) {
	limit, err := pageLimit(req)
	if err != nil || !actor.valid() {
		return TaskPage{}, ErrInvalid
	}
	q := taskCursor(s.actionableTasks(ctx, actor), req.After)
	var rows []taskRow
	if err := q.Order("created_at ASC, id ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return TaskPage{}, err
	}
	page := TaskPage{Tasks: make([]Task, 0, min(len(rows), limit))}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.Next = &Cursor{Time: last.CreatedAt, ID: last.ID}
	}
	for _, row := range rows {
		page.Tasks = append(page.Tasks, row.task())
	}
	return page, nil
}

// ListDecisions returns the submitted decisions for a run. The application
// must authorize access to that run before calling this tenant-scoped query.
func (s *Service) ListDecisions(ctx context.Context, tenantID string, runID workflows.RunID, req PageRequest) (DecisionPage, error) {
	limit, err := pageLimit(req)
	if err != nil || !validID(tenantID, 128) || !validID(string(runID), 36) {
		return DecisionPage{}, ErrInvalid
	}
	q := s.db.WithContext(ctx).Table(decisionsTable+" AS d").
		Select("d.*").Joins("JOIN "+tasksTable+" AS t ON t.id = d.task_id").
		Scopes(exactIdentity("t", "tenant_id", tenantID), exactIdentity("t", "run_id", string(runID)))
	if req.After.ID != "" {
		q = q.Where("(d.submitted_at > ? OR (d.submitted_at = ? AND d.task_id > ?))", req.After.Time.UTC(), req.After.Time.UTC(), req.After.ID)
	}
	var rows []decisionRow
	if err := q.Order("d.submitted_at ASC, d.task_id ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return DecisionPage{}, err
	}
	page := DecisionPage{Decisions: make([]Decision, 0, min(len(rows), limit))}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.Next = &Cursor{Time: last.SubmittedAt, ID: last.TaskID}
	}
	for _, row := range rows {
		page.Decisions = append(page.Decisions, row.decision())
	}
	return page, nil
}

func taskCursor(q *gorm.DB, after Cursor) *gorm.DB {
	if after.ID == "" {
		return q
	}
	at := after.Time.UTC()
	return q.Where("(created_at > ? OR (created_at = ? AND id > ?))", at, at, after.ID)
}

func pageLimit(req PageRequest) (int, error) {
	if (req.After.ID == "") != req.After.Time.IsZero() || (req.After.ID != "" && !validID(req.After.ID, 40)) || req.Limit < 0 {
		return 0, fmt.Errorf("%w: invalid page cursor or limit", ErrInvalid)
	}
	if req.Limit == 0 {
		return 50, nil
	}
	return min(req.Limit, 200), nil
}

// MySQL deployments can use case-insensitive collations. Keep an indexed
// predicate and verify the exact identifier before exposing scoped results.
func exactIdentity(table, name, value string) func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		column := clause.Column{Table: table, Name: name}
		db = db.Where(clause.Eq{Column: column, Value: value})
		if db.Dialector.Name() == "mysql" {
			return db.Where("CAST(? AS BINARY) = CAST(? AS BINARY)", column, value)
		}
		return db
	}
}
