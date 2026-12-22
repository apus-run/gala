// Package humantask provides durable work queues for people in a Gala workflow.
package humantask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"gorm.io/gorm"
)

var (
	ErrInvalid   = errors.New("humantask: invalid request")
	ErrNotFound  = errors.New("humantask: task not found")
	ErrForbidden = errors.New("humantask: actor is not the assignee")
	ErrConflict  = errors.New("humantask: conflicting request")
	ErrClosed    = errors.New("humantask: task is closed")
	ErrExpired   = errors.New("humantask: deadline has passed")
	ErrNotReady  = errors.New("humantask: workflow is not accepting the task signal")
)

// Actor comes from an authenticated application identity.
type Actor struct {
	TenantID string
	UserID   string
}

type Status string

const (
	Open      Status = "open"
	Submitted Status = "submitted"
	Closed    Status = "closed"
)

type Task struct {
	ID          string          `json:"id"`
	TenantID    string          `json:"tenant_id"`
	RunID       workflows.RunID `json:"run_id"`
	TaskKey     string          `json:"task_key"`
	AssigneeID  string          `json:"assignee_id"`
	Title       string          `json:"title,omitempty"`
	SubjectRef  string          `json:"subject_ref,omitempty"`
	FormRef     string          `json:"form_ref,omitempty"`
	Status      Status          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	DeadlineAt  *time.Time      `json:"deadline_at,omitempty"`
	ClosedAt    *time.Time      `json:"closed_at,omitempty"`
	CloseReason string          `json:"close_reason,omitempty"`
}

// Decision is the persisted submission and the payload sent to the workflow.
type Decision struct {
	TaskID      string          `json:"task_id"`
	RequestID   string          `json:"request_id"`
	ActorID     string          `json:"actor_id"`
	Action      string          `json:"action"`
	Comment     string          `json:"comment,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
	SubmittedAt time.Time       `json:"submitted_at"`
}

type TaskSpec struct {
	TaskKey    string
	AssigneeID string
	Title      string
	SubjectRef string
	FormRef    string
}

type OpenRequest struct {
	TenantID   string
	RunID      workflows.RunID
	Token      workflows.Token[Decision]
	DeadlineAt time.Time // Zero permits submission without a deadline.
	Tasks      []TaskSpec
}

type SubmitRequest struct {
	TaskID    string
	RequestID string
	Action    string
	Comment   string
	Data      json.RawMessage
}

type CloseRequest struct {
	TenantID string
	RunID    workflows.RunID
	TaskIDs  []string
	Reason   string
}

// Cursor identifies the last item returned by a list. Use the cursor from the
// corresponding TaskPage or DecisionPage for subsequent requests.
type Cursor struct {
	Time time.Time `json:"time"`
	ID   string    `json:"id"`
}

type PageRequest struct {
	After Cursor
	Limit int
}

type TaskPage struct {
	Tasks []Task  `json:"tasks"`
	Next  *Cursor `json:"next,omitempty"`
}

type DecisionPage struct {
	Decisions []Decision `json:"decisions"`
	Next      *Cursor    `json:"next,omitempty"`
}

type Service struct {
	db     *gorm.DB
	store  *gormstore.Store
	client *workflows.Client
	now    func() time.Time
}

type Option func(*Service)

// WithClock sets the logical clock. Use the same clock as the workflow Client.
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// New creates a task service. The GORM store must use the same database as db.
func New(db *gorm.DB, store *gormstore.Store, client *workflows.Client, opts ...Option) (*Service, error) {
	if db == nil || store == nil || client == nil {
		return nil, fmt.Errorf("%w: database, workflow store and client are required", ErrInvalid)
	}
	s := &Service{db: db, store: store, client: client, now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

func (s *Service) Migrate(ctx context.Context) error {
	return s.db.WithContext(ctx).AutoMigrate(&taskRow{}, &decisionRow{})
}

func (a Actor) valid() bool {
	return validID(a.TenantID, 128) && validID(a.UserID, 128)
}

func validID(value string, size int) bool {
	return value != "" && len(value) <= size && strings.TrimSpace(value) == value && !strings.ContainsRune(value, 0)
}
