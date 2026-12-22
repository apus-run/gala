package approval_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

var replacement = approval.Actor{TenantID: "E", MemberRef: "E-1", UserID: "replacement"}

func TestTransferPreservesSeatAndExistingVotes(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	opened, err := f.svc.Open(ctx, owner, f.request())
	check(t, err)
	firstVote, err := f.svc.Cast(ctx, roles[1].Actor, ballot(opened, 1, approval.Approve))
	check(t, err)
	req := approval.TransferRequest{
		RequestID: "transfer-b", RoundID: opened.RoundID, TaskID: opened.OpenedTaskIDs[0],
		To: replacement, ExpectedRevision: firstVote.Revision, Reason: "institution changed reviewer",
	}
	wrongOwner := owner
	wrongOwner.TenantID = roles[0].Actor.TenantID
	_, err = f.svc.Transfer(ctx, wrongOwner, req)
	want(t, err, approval.ErrNotFound)
	stale := req
	stale.ExpectedRevision = opened.Revision
	_, err = f.svc.Transfer(ctx, owner, stale)
	want(t, err, approval.ErrConflict)
	alreadyVoted := req
	alreadyVoted.TaskID = opened.OpenedTaskIDs[1]
	_, err = f.svc.Transfer(ctx, owner, alreadyVoted)
	want(t, err, approval.ErrConflict)

	transferred, err := f.svc.Transfer(ctx, owner, req)
	check(t, err)
	if transferred.State != approval.OpenState || transferred.Revision != firstVote.Revision+1 ||
		!reflect.DeepEqual(transferred.ClosedTaskIDs, []string{req.TaskID}) ||
		len(transferred.OpenedTaskIDs) != 1 || transferred.OpenedTaskIDs[0] == req.TaskID {
		t.Fatalf("transfer receipt = %+v", transferred)
	}
	again, err := f.svc.Transfer(ctx, owner, req)
	check(t, err)
	if !reflect.DeepEqual(again, transferred) {
		t.Fatalf("transfer retry = %+v, want %+v", again, transferred)
	}
	old, err := f.tasks.GetTask(ctx, taskActor(roles[0].Actor), req.TaskID)
	check(t, err)
	if old.Status != humantask.Closed {
		t.Fatalf("previous generation is still active: %+v", old)
	}
	_, err = f.svc.Cast(ctx, roles[0].Actor, ballot(opened, 0, approval.Approve))
	want(t, err, approval.ErrConflict)

	for _, actor := range []approval.Actor{roles[0].Actor, replacement} {
		history, err := f.tasks.ListDecisions(ctx, actor.TenantID, f.runID, humantask.PageRequest{})
		check(t, err)
		if len(history.Decisions) != 0 {
			t.Fatalf("transfer manufactured a vote: %+v", history.Decisions)
		}
	}
	lastOld, err := f.svc.Cast(ctx, roles[2].Actor, ballot(opened, 2, approval.Approve))
	check(t, err)
	if lastOld.State != approval.OpenState {
		t.Fatalf("All resolved without the replacement vote: %+v", lastOld)
	}
	replacementVote := ballot(opened, 0, approval.Approve)
	replacementVote.TaskID, replacementVote.RequestID = transferred.OpenedTaskIDs[0], "vote-replacement"
	resolved, err := f.svc.Cast(ctx, replacement, replacementVote)
	check(t, err)
	if resolved.State != approval.Approved || len(resolved.ClosedTaskIDs) != 0 {
		t.Fatalf("three approvals no longer satisfy the fixed three-seat round: %+v", resolved)
	}
}

func TestTransferOuterRollbackRestoresOldTask(t *testing.T) {
	f := setup(t, true)
	ctx := t.Context()
	opened, err := f.svc.Open(ctx, owner, f.request())
	check(t, err)
	request := approval.TransferRequest{
		RequestID: "transfer", RoundID: opened.RoundID, TaskID: opened.OpenedTaskIDs[0],
		To: replacement, ExpectedRevision: opened.Revision, Reason: "replacement authorized",
	}
	conflict := request
	conflict.To.UserID = roles[1].Actor.UserID
	_, err = f.svc.Transfer(ctx, owner, conflict)
	want(t, err, approval.ErrConflict)
	sentinel := errors.New("cannot persist replacement grant")
	var tentative approval.Receipt
	err = gormstore.Transaction(ctx, f.db, func(txCtx context.Context, tx *gorm.DB) error {
		bound, err := f.svc.WithTx(tx)
		check(t, err)
		tentative, err = bound.Transfer(txCtx, owner, request)
		check(t, err)
		return sentinel
	})
	want(t, err, sentinel)
	old, err := f.tasks.ListOpen(ctx, taskActor(roles[0].Actor), humantask.PageRequest{})
	check(t, err)
	newInbox, err := f.tasks.ListOpen(ctx, taskActor(replacement), humantask.PageRequest{})
	check(t, err)
	if len(old.Tasks) != 1 || old.Tasks[0].ID != request.TaskID || len(newInbox.Tasks) != 0 {
		t.Fatalf("transfer rollback left partial agenda: old=%+v new=%+v", old, newInbox)
	}
	state, err := f.svc.Get(ctx, owner.TenantID, opened.RoundID)
	check(t, err)
	if state.Revision != opened.Revision {
		t.Fatalf("rollback advanced round revision: %+v", state)
	}
	retry, err := f.svc.Transfer(ctx, owner, request)
	check(t, err)
	if len(retry.OpenedTaskIDs) != 1 || retry.OpenedTaskIDs[0] == tentative.OpenedTaskIDs[0] {
		t.Fatalf("retry reused a rolled-back receipt: %+v", retry)
	}
}
