package approval

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TransferRequest struct {
	RequestID, RoundID, TaskID string
	To                         Actor
	ExpectedRevision           int64
	Reason                     string
}

func assignmentTaskKey(roundID, seatKey string, generation int) string {
	return fmt.Sprintf("approval/%s/%s/%d", roundID, seatKey, generation)
}

// Transfer replaces an unvoted seat's task with a new generation. The
// application authorizes both the command and the replacement membership.
// Join its transaction with WithTx to update resource grants atomically.
func (s *Service) Transfer(ctx context.Context, actor Actor, req TransferRequest) (Receipt, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	if !actor.valid() || !req.To.valid() || !validID(req.RequestID, 191) ||
		!validID(req.RoundID, 40) || !validID(req.TaskID, 40) || req.ExpectedRevision < 1 ||
		!validID(req.Reason, 1024) {
		return Receipt{}, ErrInvalid
	}
	c, err := newCommand(req.RequestID, "transfer", actor, req)
	if err != nil {
		return Receipt{}, err
	}
	var tenant string
	var receipt Receipt
	err = gormstore.Transaction(ctx, s.db, func(txCtx context.Context, tx *gorm.DB) error {
		round, err := lockRound(tx, req.RoundID)
		if err != nil {
			return err
		}
		if actor.TenantID != round.OwnerTenantID {
			return ErrNotFound
		}
		tenant = round.OwnerTenantID
		if previous, found, err := c.replay(tx, tenant); found || err != nil {
			receipt = previous
			return err
		}
		if round.State != OpenState {
			return ErrClosed
		}
		if round.Revision != req.ExpectedRevision {
			return ErrConflict
		}
		now := s.now()
		if round.DeadlineAt != nil && now.After(*round.DeadlineAt) {
			return ErrExpired
		}
		var previous assignmentRow
		err = tx.Where("round_id = ? AND task_id = ?", round.ID, req.TaskID).Take(&previous).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if previous.State != seatActive || previous.Generation >= 1<<31-1 {
			return ErrConflict
		}
		from := Actor{TenantID: previous.TargetTenantID, MemberRef: previous.MemberRef, UserID: previous.ActorID}
		if from == req.To {
			return ErrConflict
		}
		tasks, err := s.taskService(tx)
		if err != nil {
			return err
		}
		old, err := tasks.GetTask(txCtx, from.taskActor(), previous.TaskID)
		if err != nil {
			return err
		}
		if old.Status != humantask.Open || old.RunID != round.RunID || old.SubjectRef != round.SubjectRef {
			return ErrConflict
		}
		if err := tasks.CloseOpen(txCtx, humantask.CloseRequest{
			TenantID: previous.TargetTenantID, RunID: round.RunID, TaskIDs: []string{previous.TaskID}, Reason: "approval_transferred",
		}); err != nil {
			return err
		}
		// Closed generations remain for history but do not occupy a live
		// seat or satisfy the vote threshold.
		if err := tx.Model(&assignmentRow{}).Where("task_id = ?", previous.TaskID).
			UpdateColumn("state", seatClosed).Error; err != nil {
			return err
		}
		open := humantask.OpenRequest{
			TenantID: req.To.TenantID, RunID: round.RunID, Token: Token(round.RunID, round.NodeKey, round.RoundNo),
			Tasks: []humantask.TaskSpec{{
				TaskKey:    assignmentTaskKey(round.ID, previous.SeatKey, previous.Generation+1),
				AssigneeID: req.To.UserID, Title: old.Title, SubjectRef: old.SubjectRef, FormRef: old.FormRef,
			}},
		}
		if round.DeadlineAt != nil {
			open.DeadlineAt = *round.DeadlineAt
		}
		issued, err := tasks.Open(txCtx, open)
		if err != nil {
			return err
		}
		next := assignmentRow{
			RoundID: round.ID, SeatKey: previous.SeatKey, Generation: previous.Generation + 1,
			TargetTenantID: req.To.TenantID, MemberRef: req.To.MemberRef, ActorID: req.To.UserID,
			TaskID: issued[0].ID, State: seatActive,
		}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&next)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected != 1 {
			return ErrConflict
		}
		receipt, err = recordRound(txCtx, tx, tasks, round, OpenState, now)
		if err != nil {
			return err
		}
		receipt.OpenedTaskIDs = []string{next.TaskID}
		receipt.ClosedTaskIDs = []string{previous.TaskID}
		return c.save(tx, tenant, receipt, now)
	})
	return s.finishCommand(ctx, tenant, c, receipt, err)
}
