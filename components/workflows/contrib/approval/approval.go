// Package approval decides fixed-seat review rounds on top of humantask.
package approval

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

var (
	ErrInvalid   = humantask.ErrInvalid
	ErrForbidden = humantask.ErrForbidden
	ErrNotFound  = humantask.ErrNotFound
	ErrConflict  = humantask.ErrConflict
	ErrClosed    = humantask.ErrClosed
	ErrExpired   = humantask.ErrExpired
	ErrNotReady  = humantask.ErrNotReady
)

type Mode string
type FinishPolicy string
type Vote string
type State string

const (
	All    Mode = "all"
	Any    Mode = "any"
	Quorum Mode = "quorum"

	Early      FinishPolicy = "early"
	CollectAll FinishPolicy = "collect_all"

	Approve Vote = "approve"
	Return  Vote = "return"

	OpenState State = "open"
	Approved  State = "approved"
	Returned  State = "returned"
	Withdrawn State = "withdrawn"
	Expired   State = "expired"
	Cancelled State = "cancelled"
)

// Actor is a trusted, currently authorized membership. UserID must identify the
// same natural person across tenants; MemberRef distinguishes memberships.
type Actor struct {
	TenantID  string
	MemberRef string
	UserID    string
}

type Seat struct {
	Key   string
	Actor Actor
}

type OpenRequest struct {
	RequestID, OwnerTenantID, NodeKey string
	RunID                             workflows.RunID
	RoundNo                           int
	SubjectRef, SubjectVersion        string
	Mode                              Mode
	Required                          int
	Finish                            FinishPolicy
	Seats                             []Seat
	Deadline                          time.Time
}

type CastRequest struct {
	RequestID, RoundID, TaskID, SubjectVersion string
	Vote                                       Vote
	Comment                                    string
}

type EndRequest struct {
	RequestID, RoundID string
	ExpectedRevision   int64
	Reason             State
}

// Receipt describes the original result of a command, including on retries.
// OpenedTaskIDs follow the lexicographic order of seat keys.
type Receipt struct {
	RoundID       string   `json:"round_id"`
	State         State    `json:"state"`
	Revision      int64    `json:"revision"`
	OpenedTaskIDs []string `json:"opened_task_ids,omitempty"`
	ClosedTaskIDs []string `json:"closed_task_ids,omitempty"`
}

type Service struct {
	db          *gorm.DB
	persistence *gormstore.Store
	client      *workflows.Client
	clock       func() time.Time
}

type Option func(*Service)

func WithClock(clock func() time.Time) Option {
	return func(s *Service) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// New accepts the same database, Store and Client used by the workflow.
// Keeping these handles allows every command to build a transaction-scoped
// humantask.Service using its existing constructor.
func New(db *gorm.DB, persistence *gormstore.Store, client *workflows.Client, opts ...Option) (*Service, error) {
	if db == nil || persistence == nil || client == nil {
		return nil, fmt.Errorf("%w: database, workflow store and client are required", ErrInvalid)
	}
	s := &Service{db: db, persistence: persistence, client: client, clock: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// WithTx joins a caller's managed gormstore.Transaction on the same database.
// Pass the transaction callback's context to all commands.
func (s *Service) WithTx(tx *gorm.DB) (*Service, error) {
	if tx == nil || tx.Statement == nil {
		return nil, fmt.Errorf("%w: transaction is required", ErrInvalid)
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return nil, fmt.Errorf("%w: database handle is not a transaction", ErrInvalid)
	}
	bound := *s
	bound.db = tx
	return &bound, nil
}

// Token identifies the one Inbox for a run, logical node and round. nodeKey
// must include the caller's logical scope when the same node is reused.
func Token(runID workflows.RunID, nodeKey string, roundNo int) workflows.Token[humantask.Decision] {
	encoded, _ := json.Marshal([]any{runID, nodeKey, roundNo})
	return workflows.Token[humantask.Decision](fmt.Sprintf("approval/%x", sha256.Sum256(encoded)))
}

func (s *Service) now() time.Time { return s.clock().UTC().Truncate(time.Microsecond) }

func validID(s string, limit int) bool {
	return s != "" && len(s) <= limit && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}

func (a Actor) valid() bool {
	return validID(a.TenantID, 128) && validID(a.MemberRef, 128) && validID(a.UserID, 128)
}

func (a Actor) taskActor() humantask.Actor {
	return humantask.Actor{TenantID: a.TenantID, UserID: a.UserID}
}

func (s *Service) taskService(tx *gorm.DB) (*humantask.Service, error) {
	return humantask.New(tx, s.persistence.WithTx(tx), s.client, humantask.WithClock(s.clock))
}

func (s *Service) Get(ctx context.Context, ownerTenantID, roundID string) (Receipt, error) {
	if !validID(ownerTenantID, 128) || !validID(roundID, 40) {
		return Receipt{}, ErrInvalid
	}
	var row roundRow
	err := s.db.WithContext(ctx).Where("id = ? AND owner_tenant_id = ?", roundID, ownerTenantID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Receipt{}, ErrNotFound
	}
	if err != nil {
		return Receipt{}, err
	}
	return row.receipt(), nil
}
