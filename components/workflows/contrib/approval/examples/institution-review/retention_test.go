package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

// The application-owned fixture tables deliberately have no foreign key to
// workflow_runs. Their lifetimes are based on the case and material version.
type retentionFile struct {
	ID          string `gorm:"primaryKey"`
	CaseID      string
	RunID       workflows.RunID
	Material    string
	Resource    string
	RetainUntil time.Time
}

type retentionAudit struct {
	ID          string `gorm:"primaryKey"`
	CaseID      string
	RunID       workflows.RunID
	Material    string
	Event       string
	RetainUntil time.Time
}

func TestT11WorkflowPurgeAndIndependentRetention(t *testing.T) {
	ctx := t.Context()
	f := prepareRevision(t, workflows.WithPurgeData(), workflows.WithAttributes(map[string]string{"retention_scope": "test-case"}))
	id := f.handle.ID()
	a, db := f.app, f.app.db
	check(t, a.submitRevision(ctx, f.revision.ID, "v2"))
	check(t, f.advance(ctx))
	check(t, f.vote(ctx, auditor, approval.Approve, approval.OpenState))
	check(t, f.vote(ctx, expert, approval.Approve, approval.Approved))

	names := a.persistence.TableNames()
	count := func(table, column string, runID workflows.RunID, want int64) {
		t.Helper()
		var got int64
		// Table names come from the store's resolved table contract. The
		// column is selected by this fixture, never by a request.
		check(t, db.WithContext(ctx).Table(table).Where(column+" = ?", runID).Count(&got).Error)
		if got != want {
			t.Fatalf("%s rows for %s = %d, want %d", table, runID, got, want)
		}
	}

	count(names.Payloads, "run_id", id, 1)
	before, err := a.persistence.Journal(ctx, id, store.PageRequest{Limit: 100})
	check(t, err)
	var completedEntry store.Entry
	for _, entry := range before.Entries {
		if entry.Status == store.EntryComplete && len(entry.Output) > 0 {
			completedEntry = entry
			break
		}
	}
	if completedEntry.Ordinal == 0 || before.NextAfter != 0 {
		t.Fatal("fixture must contain a completed Journal entry with a payload")
	}

	grants := grantsForVersion(t, db, "v2")
	if len(grants) != len(stages[2].Seats) {
		t.Fatalf("V2 grants = %+v", grants)
	}
	roundID := grants[0].RoundID
	var proposal string
	for _, grant := range grants {
		if grant.UserID == expert.UserID {
			proposal = grant.Resource
		}
	}
	if proposal != "proposal/v2" {
		t.Fatalf("expected the reviewed file reference, got %q", proposal)
	}

	// A physical file and an audit event have separate business retention
	// dates. Both exist before the Worker reaches its terminal commit.
	filePath := filepath.Join(t.TempDir(), "proposal-v2.txt")
	const fileContent = "test-only proposal V2"
	check(t, os.WriteFile(filePath, []byte(fileContent), 0o600))
	now := time.Now().UTC().Truncate(time.Second)
	file := retentionFile{
		ID: "proposal", CaseID: caseID, RunID: id, Material: "v2", Resource: proposal,
		RetainUntil: now.Add(24 * time.Hour),
	}
	audit := retentionAudit{
		ID: "approved", CaseID: caseID, RunID: id, Material: "v2", Event: "round-approved",
		RetainUntil: now.Add(30 * 24 * time.Hour),
	}
	check(t, db.WithContext(ctx).AutoMigrate(&retentionFile{}, &retentionAudit{}))
	check(t, db.WithContext(ctx).Create(&file).Error)
	check(t, db.WithContext(ctx).Create(&audit).Error)

	retained := readRetainedHistory(t, a, id, grants)
	if len(retained.Tasks) != 3 || len(retained.Decisions) == 0 {
		t.Fatalf("fixture has no task/decision history: %+v", retained)
	}
	assertRetained := func() {
		t.Helper()
		if got := readRetainedHistory(t, a, id, grants); !reflect.DeepEqual(got, retained) {
			t.Fatalf("engine cleanup changed task/decision history: before=%+v after=%+v", retained, got)
		}
		round, err := a.approvals.Get(ctx, owner.TenantID, roundID)
		check(t, err)
		if round.State != approval.Approved {
			t.Fatalf("independent approval round changed: %+v", round)
		}
		if got := grantsForVersion(t, db, "v2"); !reflect.DeepEqual(got, grants) {
			t.Fatalf("engine cleanup changed application grants: before=%+v after=%+v", grants, got)
		}
		assertApplication(t, db, roundID)
	}
	assertFileAndAudit := func() {
		t.Helper()
		contents, err := os.ReadFile(filePath)
		check(t, err)
		if string(contents) != fileContent {
			t.Fatalf("engine cleanup changed the file: %q", contents)
		}
		var storedFile retentionFile
		check(t, db.WithContext(ctx).Where("id = ?", file.ID).Take(&storedFile).Error)
		if storedFile.Resource != proposal || storedFile.RunID != id || !storedFile.RetainUntil.Equal(file.RetainUntil) {
			t.Fatalf("file retention record changed: %+v", storedFile)
		}
		assertAuditRetained(t, db, audit)
	}

	check(t, f.advance(ctx))
	run, found, err := a.client.Find(ctx, id)
	check(t, err)
	if !found || run.Status != workflows.StatusCompleted || !run.Purged ||
		run.Attributes["retention_scope"] != "test-case" || run.FinishedAt.IsZero() {
		t.Fatalf("terminal purge removed the run envelope: %+v, found=%t", run, found)
	}
	_, err = f.handle.Result(ctx)
	if !errors.Is(err, workflows.ErrPurged) {
		t.Fatalf("Result after terminal purge = %v, want ErrPurged", err)
	}
	count(names.Runs, "id", id, 1)
	count(names.Payloads, "run_id", id, 0)
	count(names.Attributes, "run_id", id, 1)
	count(names.Tokens, "run_id", id, 0)
	count(names.Signals, "run_id", id, 0)

	purgedJournal, err := a.persistence.Journal(ctx, id, store.PageRequest{Limit: 100})
	check(t, err)
	foundMetadata := false
	for _, entry := range purgedJournal.Entries {
		if len(entry.Output) != 0 || entry.Error != "" || entry.Token != "" {
			t.Fatalf("terminal purge kept a raw Journal value for %s", entry.Key)
		}
		if entry.Key == completedEntry.Key && entry.Ordinal == completedEntry.Ordinal &&
			entry.Status == completedEntry.Status && entry.StartedAt.Equal(completedEntry.StartedAt) {
			foundMetadata = true
		}
	}
	if !foundMetadata {
		t.Fatal("terminal purge removed the Journal identity and timing metadata")
	}
	assertFileAndAudit()
	assertRetained()

	// Prune is a separate action with a strict finished-at cutoff. A live
	// run must survive, even when its creation time is earlier than cutoff.
	live, err := a.client.Start(ctx, review, "v2", workflows.WithDelay(time.Hour))
	check(t, err)
	n, err := a.persistence.Prune(ctx, store.PruneRequest{Before: run.FinishedAt, Limit: 1})
	check(t, err)
	if n != 0 {
		t.Fatalf("prune removed a run at the cutoff boundary: %d", n)
	}
	cutoff := time.Now().Add(time.Second)
	n, err = a.persistence.Prune(ctx, store.PruneRequest{Before: cutoff, Limit: 1})
	check(t, err)
	if n != 1 {
		t.Fatalf("prune removed %d runs, want 1", n)
	}
	n, err = a.persistence.Prune(ctx, store.PruneRequest{Before: cutoff, Limit: 1})
	check(t, err)
	if n != 0 {
		t.Fatalf("repeated prune removed %d runs", n)
	}

	_, found, err = a.client.Find(ctx, id)
	check(t, err)
	if found {
		t.Fatal("pruned run remained visible")
	}
	_, err = f.handle.Result(ctx)
	if !errors.Is(err, workflows.ErrNotFound) {
		t.Fatalf("Result after prune = %v, want ErrNotFound", err)
	}
	page, err := a.client.Journal(ctx, id, workflows.PageRequest{})
	check(t, err)
	if len(page.Entries) != 0 || page.NextAfter != 0 {
		t.Fatalf("pruned run retained a Journal page: %+v", page)
	}
	for _, table := range names.All() {
		column := "run_id"
		if table == names.Runs {
			column = "id"
		}
		count(table, column, id, 0)
	}
	active, found, err := a.client.Find(ctx, live.ID())
	check(t, err)
	if !found || active.Status != workflows.StatusPending {
		t.Fatalf("prune affected a nonterminal run: %+v, found=%t", active, found)
	}
	count(names.Payloads, "run_id", live.ID(), 1)
	assertRetained()
	assertFileAndAudit()

	// An engine prune does not relax the independent task references.
	// Verify that a business-side delete cannot erase a task out from
	// under retained decisions and approval assignments.
	taskWithDecision := retained.Decisions[0].TaskID
	if err := db.WithContext(ctx).Exec("DELETE FROM workflow_tasks WHERE id = ?", taskWithDecision).Error; err == nil {
		t.Fatal("removed a task with a retained decision after pruning its run")
	}
	assertRetained()

	// Exercise the fixture's independent expiry dates. This is not a
	// production retention job or a workflow-side file delete.
	deleteFile := func(cutoff time.Time) bool {
		t.Helper()
		result := db.WithContext(ctx).Where("id = ? AND retain_until <= ?", file.ID, cutoff).Delete(&retentionFile{})
		check(t, result.Error)
		if result.RowsAffected == 0 {
			return false
		}
		check(t, os.Remove(filePath))
		return true
	}
	if deleteFile(file.RetainUntil.Add(-time.Second)) {
		t.Fatal("application removed file before its retention date")
	}
	assertFileAndAudit()
	if !deleteFile(file.RetainUntil) {
		t.Fatal("application file expiry did not select the due file")
	}
	if _, err := os.Stat(filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired fixture file still exists: %v", err)
	}
	assertAuditRetained(t, db, audit)
	assertRetained()

	deleteAudit := func(cutoff time.Time) int64 {
		t.Helper()
		result := db.WithContext(ctx).Where("id = ? AND retain_until <= ?", audit.ID, cutoff).Delete(&retentionAudit{})
		check(t, result.Error)
		return result.RowsAffected
	}
	if deleteAudit(audit.RetainUntil.Add(-time.Second)) != 0 || deleteAudit(audit.RetainUntil) != 1 {
		t.Fatal("audit expiry did not follow its separate retention date")
	}
	assertRetained()
}

type retainedHistory struct {
	Tasks     []humantask.Task
	Decisions []humantask.Decision
}

func readRetainedHistory(t *testing.T, app *app, id workflows.RunID, grants []grant) retainedHistory {
	t.Helper()
	ctx := t.Context()
	var result retainedHistory
	seen := make(map[string]bool)
	for _, grant := range grants {
		actor := humantask.Actor{TenantID: grant.TenantID, UserID: grant.UserID}
		task, err := app.tasks.GetTask(ctx, actor, grant.TaskID)
		check(t, err)
		if task.Status != humantask.Submitted && task.Status != humantask.Closed {
			t.Fatalf("expected a terminal V2 task, got %+v", task)
		}
		result.Tasks = append(result.Tasks, task)
		if !seen[grant.TenantID] {
			seen[grant.TenantID] = true
			history, err := app.tasks.ListDecisions(ctx, grant.TenantID, id, humantask.PageRequest{})
			check(t, err)
			if history.Next != nil {
				t.Fatal("retention fixture exceeded one page of decisions")
			}
			result.Decisions = append(result.Decisions, history.Decisions...)
		}
	}
	return result
}

func assertAuditRetained(t *testing.T, db *gorm.DB, expected retentionAudit) {
	t.Helper()
	var audit retentionAudit
	check(t, db.WithContext(t.Context()).Where("id = ?", expected.ID).Take(&audit).Error)
	if audit.Event != expected.Event || audit.RunID != expected.RunID || audit.Material != expected.Material ||
		audit.CaseID != expected.CaseID || !audit.RetainUntil.Equal(expected.RetainUntil) {
		t.Fatalf("audit record changed: %+v", audit)
	}
}
