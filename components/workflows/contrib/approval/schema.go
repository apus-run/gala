package approval

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"gorm.io/gorm"
)

type roundRow struct {
	ID             string `gorm:"primaryKey"`
	OwnerTenantID  string
	RunID          workflows.RunID
	NodeKey        string
	RoundNo        int
	SubjectRef     string
	SubjectVersion string
	Mode           Mode
	Required       int
	FinishPolicy   FinishPolicy
	State          State
	Revision       int64
	DeadlineAt     *time.Time
	CreatedAt      time.Time
	ClosedAt       *time.Time
}

func (roundRow) TableName() string { return "approval_rounds" }
func (r roundRow) receipt() Receipt {
	return Receipt{RoundID: r.ID, State: r.State, Revision: r.Revision}
}

type assignmentRow struct {
	RoundID        string `gorm:"primaryKey"`
	SeatKey        string `gorm:"primaryKey"`
	Generation     int    `gorm:"primaryKey;autoIncrement:false"`
	TargetTenantID string
	MemberRef      string
	ActorID        string
	TaskID         string
	State          string
}

func (assignmentRow) TableName() string { return "approval_assignments" }

type commandRow struct {
	OwnerTenantID string `gorm:"primaryKey"`
	RequestID     string `gorm:"primaryKey"`
	RoundID       string
	Revision      int64
	Kind          string
	ActorRef      string
	Fingerprint   string
	Receipt       string
	CreatedAt     time.Time
}

func (commandRow) TableName() string { return "approval_commands" }

// Migrate adds only the approval tables. Run the workflow and humantask
// migrations first so the task foreign key can be created.
func (s *Service) Migrate(ctx context.Context) error {
	var timestamp, jsonType string
	switch s.db.Dialector.Name() {
	case "postgres":
		timestamp, jsonType = "TIMESTAMPTZ", "JSONB"
	case "sqlite":
		timestamp, jsonType = "DATETIME", "TEXT"
	default:
		return fmt.Errorf("%w: approval requires PostgreSQL or SQLite", ErrInvalid)
	}
	rewrite := strings.NewReplacer("$TIME", timestamp, "$JSON", jsonType)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, ddl := range schema {
			if err := tx.Exec(rewrite.Replace(ddl)).Error; err != nil {
				return fmt.Errorf("approval: migrate: %w", err)
			}
		}
		return nil
	})
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS approval_rounds (
		id varchar(40) PRIMARY KEY,
		owner_tenant_id varchar(128) NOT NULL,
		run_id varchar(36) NOT NULL,
		node_key varchar(191) NOT NULL,
		round_no integer NOT NULL CHECK (round_no > 0),
		subject_ref text NOT NULL,
		subject_version text NOT NULL,
		mode text NOT NULL CHECK (mode IN ('all','any','quorum')),
		required integer NOT NULL CHECK (required > 0),
		finish_policy text NOT NULL CHECK (finish_policy IN ('early','collect_all')),
		state text NOT NULL CHECK (state IN ('open','approved','returned','withdrawn','expired','cancelled')),
		revision bigint NOT NULL CHECK (revision > 0),
		deadline_at $TIME,
		created_at $TIME NOT NULL,
		closed_at $TIME,
		UNIQUE (run_id,node_key,round_no),
		CHECK ((state='open') = (closed_at IS NULL)),
		CHECK (deadline_at IS NULL OR deadline_at > created_at)
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS approval_one_open ON approval_rounds(run_id,node_key) WHERE state='open'`,
	`CREATE INDEX IF NOT EXISTS approval_due ON approval_rounds(deadline_at,id) WHERE state='open'`,
	`CREATE TABLE IF NOT EXISTS approval_assignments (
		round_id varchar(40) NOT NULL REFERENCES approval_rounds(id),
		seat_key varchar(96) NOT NULL,
		generation integer NOT NULL CHECK (generation > 0),
		target_tenant_id varchar(128) NOT NULL,
		member_ref varchar(128) NOT NULL,
		actor_id varchar(128) NOT NULL,
		task_id varchar(40) NOT NULL UNIQUE REFERENCES workflow_tasks(id),
		state text NOT NULL CHECK (state IN ('active','voted','closed')),
		PRIMARY KEY (round_id,seat_key,generation)
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS approval_live_seat ON approval_assignments(round_id,seat_key) WHERE state IN ('active','voted')`,
	`CREATE UNIQUE INDEX IF NOT EXISTS approval_one_actor ON approval_assignments(round_id,actor_id) WHERE state IN ('active','voted')`,
	`CREATE INDEX IF NOT EXISTS approval_actor ON approval_assignments(target_tenant_id,member_ref,round_id) WHERE state='active'`,
	`CREATE TABLE IF NOT EXISTS approval_commands (
		owner_tenant_id varchar(128) NOT NULL,
		request_id varchar(191) NOT NULL,
		round_id varchar(40) NOT NULL REFERENCES approval_rounds(id),
		revision bigint NOT NULL,
		kind text NOT NULL,
		actor_ref text NOT NULL,
		fingerprint text NOT NULL,
		receipt $JSON NOT NULL,
		created_at $TIME NOT NULL,
		PRIMARY KEY (owner_tenant_id,request_id),
		UNIQUE (round_id,revision)
	)`,
}
