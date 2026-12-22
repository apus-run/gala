package main

import (
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestReviewRoundTrip(t *testing.T) {
	result, err := demo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Result != "material-v2" || len(result.Decisions) != 7 || len(result.Snapshots) != 4 {
		t.Fatalf("unexpected outcome: approved=%q, decisions=%d, snapshots=%d", result.Result, len(result.Decisions), len(result.Snapshots))
	}
	wantWaiting := []string{"panel", "revision", "panel"}
	for i, want := range wantWaiting {
		view := result.Snapshots[i].View
		if view.Status != workflows.StatusWaiting {
			t.Fatalf("snapshot %d: status %s", i, view.Status)
		}
		var waiting []string
		for _, entry := range view.Activity {
			if entry.Status == store.EntryWaiting {
				waiting = append(waiting, entry.NodeID)
			}
		}
		if len(waiting) != 1 || waiting[0] != want {
			t.Fatalf("snapshot %d: waiting nodes %v, want %s", i, waiting, want)
		}
	}
	final := result.Snapshots[3].View
	if final.Status != workflows.StatusCompleted || len(final.Activity) != 7 {
		t.Fatalf("completed projection: %+v", final)
	}
	if final.Activity[0].Path == final.Activity[4].Path {
		t.Fatal("distinct review rounds share a journal path")
	}
}

func TestExpiredReviewClosesOutstandingTasks(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client, worker, tasks, db, err := setupReview(ctx, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handle, err := client.Start(ctx, review, "material-v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Advance(ctx, handle.ID()); err != nil {
		t.Fatal(err)
	}
	actor := humantask.Actor{TenantID: tenant, UserID: panel[0]}
	inbox, err := tasks.ListOpen(ctx, actor, humantask.PageRequest{})
	if err != nil || len(inbox.Tasks) != 1 {
		t.Fatalf("initial inbox = %+v, %v", inbox, err)
	}
	now = now.Add(73 * time.Hour)
	advanced, err := worker.Advance(ctx, handle.ID())
	if err != nil || advanced.Status != workflows.StatusFailed {
		t.Fatalf("advance after deadline = %+v, %v", advanced, err)
	}
	task, err := tasks.GetTask(ctx, actor, inbox.Tasks[0].ID)
	if err != nil || task.Status != humantask.Closed || task.CloseReason != "review expired" {
		t.Fatalf("expired task = %+v, %v", task, err)
	}
}
