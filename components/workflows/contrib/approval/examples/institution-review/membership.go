package main

import (
	"context"
	"errors"
	"strings"

	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The demo receives a trusted actor from the caller. The membership row
// establishes whether that exact tenant assignment is still in force.
type membership struct {
	TenantID  string `gorm:"size:128;primaryKey"`
	MemberRef string `gorm:"size:128;primaryKey"`
	UserID    string `gorm:"size:128;not null"`
	Active    bool   `gorm:"not null"`
}

func activeMembership(db *gorm.DB, actor approval.Actor) *gorm.DB {
	return db.Session(&gorm.Session{NewDB: true}).Model(&membership{}).
		Where("tenant_id = ? AND member_ref = ? AND user_id = ? AND active = ?",
			actor.TenantID, actor.MemberRef, actor.UserID, true)
}

func requireMembership(db *gorm.DB, actor approval.Actor) error {
	var row membership
	err := activeMembership(db, actor).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return approval.ErrForbidden
	}
	return err
}

func (a *app) joinMembership(ctx context.Context, operator, member approval.Actor) error {
	if operator != owner {
		return approval.ErrForbidden
	}
	for _, id := range []string{member.TenantID, member.MemberRef, member.UserID} {
		if id == "" || len(id) > 128 || strings.TrimSpace(id) != id || strings.ContainsRune(id, 0) {
			return approval.ErrInvalid
		}
	}
	return gormstore.Transaction(ctx, a.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		if err := requireMembership(tx, operator); err != nil {
			return err
		}
		var active int64
		err := tx.Model(&membership{}).Where("tenant_id = ? AND user_id = ? AND active = ?",
			member.TenantID, member.UserID, true).Count(&active).Error
		if err != nil {
			return err
		}
		if active != 0 {
			return approval.ErrConflict
		}
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&membership{
			TenantID: member.TenantID, MemberRef: member.MemberRef, UserID: member.UserID, Active: true,
		})
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected != 1 {
			return approval.ErrConflict
		}
		return nil
	})
}

func (a *app) leaveMembership(ctx context.Context, operator, member approval.Actor) error {
	if operator != owner {
		return approval.ErrForbidden
	}
	return gormstore.Transaction(ctx, a.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		if err := requireMembership(tx, operator); err != nil {
			return err
		}
		// Preserve historical task/grant rows. Every access checks the
		// current membership, and a later join must use a fresh reference.
		changed := activeMembership(tx, member).UpdateColumn("active", false)
		if changed.Error != nil {
			return changed.Error
		}
		if changed.RowsAffected != 1 {
			return approval.ErrNotFound
		}
		return nil
	})
}

// listPending returns just the visible work in this demo's case. The
// underlying task cursor is internal; filtered rows do not affect the count.
func (a *app) listPending(ctx context.Context, actor approval.Actor) ([]humantask.Task, error) {
	var visible []humantask.Task
	err := gormstore.Transaction(ctx, a.db, func(txCtx context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		if err := requireMembership(tx, actor); err != nil {
			return err
		}
		tasks, err := humantask.New(tx, a.persistence.WithTx(tx), a.client)
		if err != nil {
			return err
		}
		for after := (humantask.Cursor{}); ; {
			page, err := tasks.ListOpen(txCtx, asTaskActor(actor), humantask.PageRequest{After: after})
			if err != nil {
				return err
			}
			for _, task := range page.Tasks {
				switch {
				case strings.HasPrefix(task.TaskKey, "approval/"):
					if _, err := materialGrant(tx, actor, task.ID); err != nil {
						if errors.Is(err, approval.ErrForbidden) {
							continue
						}
						return err
					}
				case strings.HasPrefix(task.TaskKey, "revision/") && actor == owner && task.SubjectRef == current.Version:
					// This is the demo's ordinary applicant task.
				default:
					continue
				}
				visible = append(visible, task)
			}
			if page.Next == nil {
				return nil
			}
			after = *page.Next
		}
	})
	if err != nil {
		return nil, err
	}
	return visible, nil
}
