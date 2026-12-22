package main

import (
	"context"
	"errors"

	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// readMaterial checks the current material and task grant in the same
// statement. Approval receipts never confer material access.
func (a *app) readMaterial(ctx context.Context, actor approval.Actor, taskID string) (grant, error) {
	return materialGrant(a.db.WithContext(ctx), actor, taskID)
}

func materialGrant(db *gorm.DB, actor approval.Actor, taskID string) (grant, error) {
	current := db.Session(&gorm.Session{NewDB: true}).Model(&caseVersion{}).Select("version").Where("id = ?", caseID)
	return allowedGrant(db.Where("NOT revoked AND NOT access_revoked AND version = (?)", current), actor, taskID)
}

// revoke removes application access without discarding a historical vote or
// shrinking the fixed panel. An unvoted seat remains available for transfer.
func (a *app) revoke(ctx context.Context, actor approval.Actor, taskID string) error {
	if actor != owner {
		return approval.ErrForbidden
	}
	return gormstore.Transaction(ctx, a.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		if err := requireMembership(tx, actor); err != nil {
			return err
		}
		updated := tx.Model(&grant{}).Where("case_id = ? AND task_id = ?", caseID, taskID).
			UpdateColumn("access_revoked", true)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return approval.ErrNotFound
		}
		return nil
	})
}

// transferReview demonstrates replacing a reviewer using a trusted demo
// membership. Revocation and issuance of the new grant share the task move's
// transaction and the same case lock used by cast.
func (a *app) transferReview(ctx context.Context, actor approval.Actor, request approval.TransferRequest) (approval.Receipt, error) {
	if actor != owner || request.To != backup {
		return approval.Receipt{}, approval.ErrForbidden
	}
	var receipt approval.Receipt
	err := gormstore.Transaction(ctx, a.db, func(txCtx context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		for _, member := range []approval.Actor{actor, request.To} {
			if err := requireMembership(tx, member); err != nil {
				return err
			}
		}
		var previous grant
		err = tx.Where("case_id = ? AND task_id = ?", caseID, request.TaskID).Take(&previous).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return approval.ErrNotFound
		}
		if err != nil {
			return err
		}
		if previous.Version != current.Version || previous.RoundID != request.RoundID {
			return approval.ErrConflict
		}
		scoped, err := a.approvals.WithTx(tx)
		if err != nil {
			return err
		}
		receipt, err = scoped.Transfer(txCtx, actor, request)
		if err != nil {
			return err
		}
		if err := tx.Model(&previous).UpdateColumn("access_revoked", true).Error; err != nil {
			return err
		}
		// The replacement's disclosure is derived from the replacement's
		// institution, rather than copied from the previous grant.
		next := grant{
			TaskID: receipt.OpenedTaskIDs[0], CaseID: caseID, RoundID: receipt.RoundID,
			TenantID: request.To.TenantID, MemberRef: request.To.MemberRef, UserID: request.To.UserID,
			Version: previous.Version, Resource: disclosure(request.To, previous.Version),
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&next).Error
	})
	if err != nil {
		return approval.Receipt{}, err
	}
	return receipt, nil
}
