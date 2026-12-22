package humantask

import (
	"time"

	"github.com/apus-run/gala/components/workflows"
)

const (
	tasksTable     = "workflow_tasks"
	decisionsTable = "workflow_decisions"
)

type taskRow struct {
	ID          string                    `gorm:"size:40;primaryKey;index:workflow_tasks_inbox,priority:5;index:workflow_tasks_reconcile,priority:4"`
	TenantID    string                    `gorm:"size:128;not null;index:workflow_tasks_inbox,priority:1;index:workflow_tasks_reconcile,priority:1"`
	RunID       workflows.RunID           `gorm:"size:36;not null;uniqueIndex:workflow_tasks_run_key,priority:1"`
	TaskKey     string                    `gorm:"size:191;not null;uniqueIndex:workflow_tasks_run_key,priority:2"`
	AssigneeID  string                    `gorm:"size:128;not null;index:workflow_tasks_inbox,priority:2"`
	Token       workflows.Token[Decision] `gorm:"type:text;not null"`
	Title       string                    `gorm:"type:text"`
	SubjectRef  string                    `gorm:"type:text"`
	FormRef     string                    `gorm:"type:text"`
	Status      Status                    `gorm:"size:16;not null;index:workflow_tasks_inbox,priority:3;index:workflow_tasks_reconcile,priority:2"`
	CreatedAt   time.Time                 `gorm:"not null;autoCreateTime:false;precision:6;index:workflow_tasks_inbox,priority:4;index:workflow_tasks_reconcile,priority:3"`
	DeadlineAt  *time.Time                `gorm:"precision:6"`
	ClosedAt    *time.Time                `gorm:"precision:6"`
	CloseReason string                    `gorm:"type:text"`
}

func (taskRow) TableName() string { return tasksTable }

func (r taskRow) task() Task {
	return Task{
		ID: r.ID, TenantID: r.TenantID, RunID: r.RunID, TaskKey: r.TaskKey, AssigneeID: r.AssigneeID,
		Title: r.Title, SubjectRef: r.SubjectRef, FormRef: r.FormRef, Status: r.Status,
		CreatedAt: r.CreatedAt, DeadlineAt: r.DeadlineAt, ClosedAt: r.ClosedAt, CloseReason: r.CloseReason,
	}
}

type decisionRow struct {
	TaskID      string `gorm:"size:40;primaryKey"`
	RequestID   string `gorm:"size:191;not null"`
	ActorID     string `gorm:"size:128;not null"`
	Action      string `gorm:"size:128;not null"`
	Comment     string `gorm:"type:text"`
	Data        []byte
	SubmittedAt time.Time `gorm:"not null;precision:6"`
	Task        taskRow   `gorm:"foreignKey:TaskID;references:ID;constraint:OnDelete:RESTRICT"`
}

func (decisionRow) TableName() string { return decisionsTable }

func (r decisionRow) decision() Decision {
	return Decision{
		TaskID: r.TaskID, RequestID: r.RequestID, ActorID: r.ActorID,
		Action: r.Action, Comment: r.Comment, Data: r.Data, SubmittedAt: r.SubmittedAt,
	}
}

func taskTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
