package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/approval/internal/testdatabase"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"gorm.io/gorm"
)

func TestT09SameUserAcrossInstitutions(t *testing.T) {
	f := setupIsolation(t)
	ctx := t.Context()
	other := approval.Actor{TenantID: lawyer.TenantID, MemberRef: "C-auditor-1", UserID: auditor.UserID}
	check(t, f.app.joinMembership(ctx, owner, other))
	b := f.openTask(auditor, "institution-b", "v1")
	c := f.openTask(other, "institution-c", "v1")
	if b.Title != c.Title {
		t.Fatalf("expected same-named tasks, got %q and %q", b.Title, c.Title)
	}
	f.assertInbox(auditor, b.ID)
	f.assertInbox(other, c.ID)
	f.assertRead(auditor, b.ID, "ledger/v1")
	f.assertRead(other, c.ID, "redacted-contract/v1")
	f.deny(auditor, c.ID)
	f.deny(other, b.ID)
	mixed := other
	mixed.MemberRef = auditor.MemberRef
	f.assertInactive(mixed, b.ID)
	f.deny(mixed, c.ID)
}

func TestT09DepartureAndRejoin(t *testing.T) {
	f := setupIsolation(t)
	ctx := t.Context()
	old := f.openTask(auditor, "before-departure", "v1")
	f.assertInbox(auditor, old.ID)
	f.assertRead(auditor, old.ID, "ledger/v1")

	check(t, f.app.leaveMembership(ctx, owner, auditor))
	f.assertInactive(auditor, old.ID)
	if err := f.app.joinMembership(ctx, owner, auditor); !errors.Is(err, approval.ErrConflict) {
		t.Fatalf("reusing a departed member ID: %v", err)
	}
	rejoined := auditor
	rejoined.MemberRef = "B-audit-2"
	check(t, f.app.joinMembership(ctx, owner, rejoined))
	f.assertStaleRows(old)
	f.assertInactive(auditor, old.ID)
	f.assertInbox(rejoined)
	f.deny(rejoined, old.ID)

	current := f.openTask(rejoined, "after-rejoin", "v1")
	f.assertInbox(rejoined, current.ID)
	f.assertRead(rejoined, current.ID, "ledger/v1")
	f.assertInactive(auditor, current.ID)
}

func TestT09MaterialReplacementFiltersBeforeDisclosure(t *testing.T) {
	f := setupIsolation(t)
	ctx := t.Context()
	old := f.openTask(auditor, "old-material", "v1")
	f.assertInbox(auditor, old.ID)
	f.assertRead(auditor, old.ID, "ledger/v1")

	// Only change the authoritative material version. Leave the old task
	// and its grant untouched, as they may still exist before reconciliation.
	f.replaceMaterial("v2")
	f.assertStaleRows(old)
	f.assertInbox(auditor)
	f.deny(auditor, old.ID)

	// Fill the first raw page with rows that the application must not expose.
	var specs []humantask.TaskSpec
	for i := range 50 {
		specs = append(specs, humantask.TaskSpec{
			TaskKey: fmt.Sprintf("approval/ungranted/%02d", i), AssigneeID: auditor.UserID, Title: "文书复核",
		})
	}
	_, err := f.app.tasks.Open(ctx, humantask.OpenRequest{
		TenantID: auditor.TenantID, RunID: f.runID, Token: workflows.Token[humantask.Decision]("t09/ungranted"), Tasks: specs,
	})
	check(t, err)
	current := f.openTask(auditor, "current-material", "v2")
	raw, err := f.app.tasks.ListOpen(ctx, asTaskActor(auditor), humantask.PageRequest{})
	check(t, err)
	if raw.Next == nil {
		t.Fatal("fixture did not produce a second raw page")
	}
	for _, task := range raw.Tasks {
		if task.ID == current.ID {
			t.Fatal("fixture put authorized task on the first raw page")
		}
	}
	f.assertInbox(auditor, current.ID)
	f.assertRead(auditor, current.ID, "ledger/v2")
}

func TestT09MaterialReplacementDeniesOldReceipt(t *testing.T) {
	f := setupIsolation(t)
	ctx := t.Context()
	worker, err := f.app.client.NewWorker(review.Bind(f.app.review))
	check(t, err)
	result, err := worker.Advance(ctx, f.runID)
	check(t, err)
	if result.Status != workflows.StatusWaiting {
		t.Fatalf("review did not start: %+v", result)
	}
	tasks, err := f.app.listPending(ctx, auditor)
	check(t, err)
	if len(tasks) != 1 {
		t.Fatalf("expected a material review task, got %+v", tasks)
	}
	taskID := tasks[0].ID
	receipt, err := f.app.cast(ctx, auditor, taskID, approval.Approve)
	check(t, err)
	if receipt.State != approval.OpenState {
		t.Fatalf("expected one saved vote in an open round, got %+v", receipt)
	}
	f.replaceMaterial("v2")
	f.assertInbox(auditor)
	f.deny(auditor, taskID)
	history, err := f.app.tasks.ListDecisions(ctx, auditor.TenantID, f.runID, humantask.PageRequest{})
	check(t, err)
	if len(history.Decisions) != 1 || history.Decisions[0].TaskID != taskID {
		t.Fatalf("material replacement changed the saved history: %+v", history.Decisions)
	}
}

type isolationFixture struct {
	t     *testing.T
	app   *app
	runID workflows.RunID
}

func setupIsolation(t *testing.T) isolationFixture {
	t.Helper()
	a, err := newApp(t.Context(), testdatabase.Open(t, false))
	check(t, err)
	handle, err := a.client.Start(t.Context(), review, "v1")
	check(t, err)
	return isolationFixture{t, a, handle.ID()}
}

func (f isolationFixture) openTask(actor approval.Actor, node, version string) humantask.Task {
	f.t.Helper()
	ctx := f.t.Context()
	receipt, err := f.app.openRound(ctx, f.runID, stage{
		Node: node, Mode: approval.All, Seats: []approval.Seat{{Key: "reviewer", Actor: actor}},
	}, 1, version)
	check(f.t, err)
	task, err := f.app.tasks.GetTask(ctx, asTaskActor(actor), receipt.OpenedTaskIDs[0])
	check(f.t, err)
	return task
}

func (f isolationFixture) replaceMaterial(version string) {
	f.t.Helper()
	check(f.t, gormstore.Transaction(f.t.Context(), f.app.db, func(_ context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		if err := tx.Create(&materialVersion{CaseID: caseID, Version: version}).Error; err != nil {
			return err
		}
		return tx.Model(&current).UpdateColumn("version", version).Error
	}))
}

func (f isolationFixture) assertInbox(actor approval.Actor, ids ...string) {
	f.t.Helper()
	tasks, err := f.app.listPending(f.t.Context(), actor)
	check(f.t, err)
	if len(tasks) != len(ids) {
		f.t.Fatalf("inbox for %s/%s = %+v, want task IDs %v", actor.TenantID, actor.MemberRef, tasks, ids)
	}
	for i, task := range tasks {
		if task.ID != ids[i] {
			f.t.Fatalf("inbox exposed task %s, want %s", task.ID, ids[i])
		}
	}
}

func (f isolationFixture) assertRead(actor approval.Actor, id, resource string) {
	f.t.Helper()
	access, err := f.app.readMaterial(f.t.Context(), actor, id)
	check(f.t, err)
	if access.Resource != resource {
		f.t.Fatalf("material = %q, want %q", access.Resource, resource)
	}
}

func (f isolationFixture) deny(actor approval.Actor, id string) {
	f.t.Helper()
	ctx := f.t.Context()
	access, err := f.app.readMaterial(ctx, actor, id)
	if !errors.Is(err, approval.ErrForbidden) || access != (grant{}) {
		f.t.Fatalf("direct material read for %s/%s returned %+v, %v", actor.TenantID, actor.MemberRef, access, err)
	}
	if _, err := f.app.cast(ctx, actor, id, approval.Approve); !errors.Is(err, approval.ErrForbidden) {
		f.t.Fatalf("vote for a nonvisible task = %v, want forbidden", err)
	}
}

func (f isolationFixture) assertInactive(actor approval.Actor, taskID string) {
	f.t.Helper()
	tasks, err := f.app.listPending(f.t.Context(), actor)
	if !errors.Is(err, approval.ErrForbidden) || len(tasks) != 0 {
		f.t.Fatalf("inactive member inbox = %+v, %v", tasks, err)
	}
	f.deny(actor, taskID)
}

func (f isolationFixture) assertStaleRows(task humantask.Task) {
	f.t.Helper()
	ctx := f.t.Context()
	var binding grant
	check(f.t, f.app.db.WithContext(ctx).Where("task_id = ?", task.ID).Take(&binding).Error)
	raw := approval.Actor{TenantID: binding.TenantID, MemberRef: binding.MemberRef, UserID: binding.UserID}
	open, err := f.app.tasks.GetTask(ctx, asTaskActor(raw), task.ID)
	check(f.t, err)
	if open.Status != humantask.Open || binding.Revoked || binding.AccessRevoked {
		f.t.Fatalf("fixture cleaned old authorization before online checks: task=%s grant=%+v", open.Status, binding)
	}
}
