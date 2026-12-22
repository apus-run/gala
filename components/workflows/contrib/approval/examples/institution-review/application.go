package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	owner   = approval.Actor{TenantID: "A", MemberRef: "A-owner-1", UserID: "manager"}
	auditor = approval.Actor{TenantID: "B", MemberRef: "B-audit-1", UserID: "auditor"}
	lawyer  = approval.Actor{TenantID: "C", MemberRef: "C-law-1", UserID: "lawyer"}
	expert  = approval.Actor{TenantID: "D", MemberRef: "D-expert-1", UserID: "expert"}
	backup  = approval.Actor{TenantID: "C", MemberRef: "C-backup-1", UserID: "backup"}
)

const caseID = "case-42"

type stage struct {
	Node     string
	Mode     approval.Mode
	Finish   approval.FinishPolicy
	Required int
	Seats    []approval.Seat
}

var stages = []stage{
	{Node: "materials", Mode: approval.All, Finish: approval.CollectAll, Seats: []approval.Seat{
		{Key: "b", Actor: auditor}, {Key: "c", Actor: lawyer},
	}},
	{Node: "dispatch", Mode: approval.Any, Seats: []approval.Seat{
		{Key: "b", Actor: auditor}, {Key: "d", Actor: expert},
	}},
	{Node: "proposal", Mode: approval.Quorum, Required: 2, Seats: []approval.Seat{
		{Key: "b", Actor: auditor}, {Key: "c", Actor: lawyer}, {Key: "d", Actor: expert},
	}},
}

// These are application-owned records. The reusable approval module never
// reads them. The example represents memberships with trusted demo Actors.
type caseVersion struct {
	ID      string `gorm:"primaryKey"`
	Version string
}
type grant struct {
	TaskID        string `gorm:"primaryKey"`
	CaseID        string
	RoundID       string
	TenantID      string
	MemberRef     string
	UserID        string
	Version       string
	Resource      string
	Revoked       bool
	AccessRevoked bool
}
type materialVersion struct {
	CaseID  string `gorm:"primaryKey"`
	Version string `gorm:"primaryKey"`
}
type appliedReview struct {
	CaseID  string `gorm:"primaryKey"`
	RoundID string `gorm:"primaryKey"`
	Version string `gorm:"primaryKey"`
}

type app struct {
	db          *gorm.DB
	persistence *gormstore.Store
	client      *workflows.Client
	tasks       *humantask.Service
	approvals   *approval.Service
}

func newApp(ctx context.Context, db *gorm.DB) (*app, error) {
	persistence, err := gormstore.New(db)
	if err != nil {
		return nil, err
	}
	if err := persistence.Migrate(ctx); err != nil {
		return nil, err
	}
	client, err := workflows.NewClient(persistence)
	if err != nil {
		return nil, err
	}
	tasks, err := humantask.New(db, persistence, client)
	if err != nil {
		return nil, err
	}
	if err := tasks.Migrate(ctx); err != nil {
		return nil, err
	}
	approvals, err := approval.New(db, persistence, client)
	if err != nil {
		return nil, err
	}
	if err := approvals.Migrate(ctx); err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).AutoMigrate(&caseVersion{}, &grant{}, &materialVersion{}, &appliedReview{}, &membership{}); err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Create(&caseVersion{ID: caseID, Version: "v1"}).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Create(&materialVersion{CaseID: caseID, Version: "v1"}).Error; err != nil {
		return nil, err
	}
	for _, actor := range []approval.Actor{owner, auditor, lawyer, expert, backup} {
		if err := db.WithContext(ctx).Create(&membership{
			TenantID: actor.TenantID, MemberRef: actor.MemberRef, UserID: actor.UserID, Active: true,
		}).Error; err != nil {
			return nil, err
		}
	}
	return &app{db: db, persistence: persistence, client: client, tasks: tasks, approvals: approvals}, nil
}

func lockedCase(tx *gorm.DB) (caseVersion, error) {
	// Serialize local grant checks and version changes before the round lock.
	if err := tx.Model(&caseVersion{}).Where("id = ?", caseID).UpdateColumn("version", gorm.Expr("version")).Error; err != nil {
		return caseVersion{}, err
	}
	var current caseVersion
	err := tx.Where("id = ?", caseID).Take(&current).Error
	return current, err
}

func disclosure(actor approval.Actor, version string) string {
	switch actor.TenantID {
	case "B":
		return "ledger/" + version
	case "C":
		return "redacted-contract/" + version
	default:
		return "proposal/" + version
	}
}

func (a *app) openRound(ctx context.Context, runID workflows.RunID, st stage, number int, version string) (approval.Receipt, error) {
	var result approval.Receipt
	err := gormstore.Transaction(ctx, a.db, func(txCtx context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		if current.Version != version {
			return approval.ErrConflict
		}
		for _, seat := range st.Seats {
			if err := requireMembership(tx, seat.Actor); err != nil {
				return err
			}
		}
		scoped, err := a.approvals.WithTx(tx)
		if err != nil {
			return err
		}
		result, err = scoped.Open(txCtx, owner, approval.OpenRequest{
			RequestID: fmt.Sprintf("%s/%s/open/%d", runID, st.Node, number), OwnerTenantID: owner.TenantID,
			RunID: runID, NodeKey: st.Node, RoundNo: number, SubjectRef: caseID + "/contract", SubjectVersion: version,
			Mode: st.Mode, Finish: st.Finish, Required: st.Required, Seats: st.Seats,
		})
		if err != nil {
			return err
		}
		// The demo stages declare seats in sorted key order, as Open returns them.
		for i, taskID := range result.OpenedTaskIDs {
			seat := st.Seats[i]
			row := grant{
				TaskID: taskID, CaseID: caseID, RoundID: result.RoundID, TenantID: seat.Actor.TenantID,
				MemberRef: seat.Actor.MemberRef, UserID: seat.Actor.UserID, Version: version, Resource: disclosure(seat.Actor, version),
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

func allowedGrant(db *gorm.DB, actor approval.Actor, taskID string) (grant, error) {
	var access grant
	err := db.Where("task_id = ? AND case_id = ? AND tenant_id = ? AND member_ref = ? AND user_id = ?",
		taskID, caseID, actor.TenantID, actor.MemberRef, actor.UserID).
		Where("EXISTS (?)", activeMembership(db, actor).Select("1")).Take(&access).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return grant{}, approval.ErrForbidden
	}
	return access, err
}

func (a *app) cast(ctx context.Context, actor approval.Actor, taskID string, vote approval.Vote) (approval.Receipt, error) {
	var result approval.Receipt
	err := gormstore.Transaction(ctx, a.db, func(txCtx context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		access, err := allowedGrant(tx, actor, taskID)
		if err != nil {
			return err
		}
		if access.AccessRevoked || access.Version != current.Version {
			return approval.ErrForbidden
		}
		if access.Revoked {
			// Closing the round can end the material grant without ending
			// the member's right to replay this version's settled receipt.
			bound, err := humantask.New(tx, a.persistence.WithTx(tx), a.client)
			if err != nil {
				return err
			}
			task, err := bound.GetTask(txCtx, asTaskActor(actor), taskID)
			if err != nil {
				return err
			}
			if task.Status != humantask.Submitted {
				return approval.ErrForbidden
			}
		}
		scoped, err := a.approvals.WithTx(tx)
		if err != nil {
			return err
		}
		result, err = scoped.Cast(txCtx, actor, approval.CastRequest{
			RequestID: "vote/" + taskID, RoundID: access.RoundID, TaskID: taskID, SubjectVersion: access.Version,
			Vote: vote, Comment: "review-reference-42",
		})
		if err != nil {
			return err
		}
		if result.State != approval.OpenState {
			return tx.Model(&grant{}).Where("round_id = ?", result.RoundID).UpdateColumn("revoked", true).Error
		}
		return nil
	})
	return result, err
}

func (a *app) submitRevision(ctx context.Context, taskID, version string) error {
	if strings.TrimSpace(version) == "" {
		return approval.ErrInvalid
	}
	return gormstore.Transaction(ctx, a.db, func(txCtx context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		if err := requireMembership(tx, owner); err != nil {
			return err
		}
		tasks, err := humantask.New(tx, a.persistence.WithTx(tx), a.client)
		if err != nil {
			return err
		}
		task, err := tasks.GetTask(txCtx, asTaskActor(owner), taskID)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(task.TaskKey, "revision/") {
			return approval.ErrForbidden
		}
		data, err := json.Marshal(version)
		if err != nil {
			return err
		}
		request := humantask.SubmitRequest{TaskID: taskID, RequestID: "revision/" + taskID, Action: "resubmit", Data: data}
		if task.Status == humantask.Submitted {
			_, err := tasks.Submit(txCtx, asTaskActor(owner), request)
			return err
		}
		if task.SubjectRef != current.Version || version == current.Version {
			return approval.ErrConflict
		}
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&materialVersion{CaseID: caseID, Version: version})
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			return approval.ErrConflict
		}
		if _, err := tasks.Submit(txCtx, asTaskActor(owner), request); err != nil {
			return err
		}
		return tx.Model(&current).UpdateColumn("version", version).Error
	})
}

func (a *app) apply(ctx context.Context, roundID, version string) error {
	return a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		if current.Version != version {
			return approval.ErrConflict
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&appliedReview{CaseID: caseID, RoundID: roundID, Version: version}).Error
	})
}

func asTaskActor(actor approval.Actor) humantask.Actor {
	return humantask.Actor{TenantID: actor.TenantID, UserID: actor.UserID}
}
