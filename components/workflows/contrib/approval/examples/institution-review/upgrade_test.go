package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval/internal/testdatabase"
	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
)

type originalReview struct {
	Document string
	Handoff  bool
}

type upgradedReview struct {
	Document  string
	Source    workflows.RunID
	PriorVote string
}

type upgradedReviewResult struct {
	Document  string
	Source    workflows.RunID
	PriorVote string
	NewVote   string
}

var originalReviewRef = workflows.NewRef[originalReview, string](workflows.DefinitionKey{
	Name: "example.review-upgrade", Version: 1,
})
var upgradedReviewRef = workflows.NewRef[upgradedReview, upgradedReviewResult](workflows.DefinitionKey{
	Name: originalReviewRef.Key().Name, Version: 2,
})

const (
	originalWait = "original-opinion"
	upgradedWait = "follow-up-opinion"
	handoffStep  = "record-handoff"
)

func TestT10DefinitionUpgradeAndExplicitContinuation(t *testing.T) {
	ctx := t.Context()
	db, connection := testdatabase.OpenPersistent(t)
	before, err := newApp(ctx, db)
	check(t, err)
	var versionOneWrites, snapshotReplays atomic.Int32
	// Give each Worker its own registration snapshot. V1 is compiled once
	// as a handler shape and re-registered unchanged during the rollout.
	legacy := registerOriginalReview(before, &versionOneWrites)
	oldOnly, err := before.client.NewWorker(legacy)
	check(t, err)
	old, err := before.client.Start(ctx, originalReviewRef, originalReview{Document: "legacy"})
	check(t, err)
	handoff, err := before.client.Start(ctx, originalReviewRef, originalReview{Document: "handoff", Handoff: true})
	check(t, err)
	advanceVersion(t, oldOnly, old.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	advanceVersion(t, oldOnly, handoff.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	graphV1, graphV2 := upgradeGraphs(t)
	waitBeforeUpgrade := projectWait(t, before.client, old.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryWaiting)
	projectWait(t, before.client, handoff.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryWaiting)
	assertWaitingToken(t, before.client, originalToken(old.ID()), old.ID())

	// A separate connection and new Client/Worker instances see the existing
	// state, while the original Worker still has its V1-only registrations.
	upgradedDB, err := connection.Open()
	check(t, err)
	after := connectRecoveryApp(t, upgradedDB)
	v2 := registerUpgradedReview(after)
	newOnly, err := after.client.NewWorker(v2)
	check(t, err)
	mixed, err := after.client.NewWorker(func(reg *workflows.Registry) error {
		if err := registerOriginalReview(after, &versionOneWrites)(reg); err != nil {
			return err
		}
		return v2(reg)
	}, workflows.WithStepMiddleware(func(next workflows.StepFunc) workflows.StepFunc {
		return func(ctx context.Context, info workflows.StepInfo) (any, error) {
			if info.Replayed && info.Definition == originalReviewRef.Key() && strings.HasSuffix(info.StepKey, `/step/"snapshot-v1"`) {
				snapshotReplays.Add(1)
			}
			return next(ctx, info)
		}
	}))
	check(t, err)
	fresh, err := after.client.Start(ctx, upgradedReviewRef, upgradedReview{Document: "fresh"})
	check(t, err)
	advanceVersion(t, oldOnly, fresh.ID(), workflows.AdvanceUnsupported, "")
	advanceVersion(t, newOnly, fresh.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	freshWait := projectWait(t, after.client, fresh.ID(), graphV2, graphV1, "wait-v2", upgradedWait, store.EntryWaiting)
	assertWaitingToken(t, after.client, upgradedToken(fresh.ID(), ""), fresh.ID())
	if freshWait.Path == waitBeforeUpgrade.Path {
		t.Fatal("new version did not use a separate wait scope")
	}

	// A due V1 run cannot be claimed by a V2-only Worker. A mixed Worker
	// continues it from the original Step record and the original WaitFor.
	submitUpgradeVote(t, after.tasks, old.ID(), "approve-v1")
	advanceVersion(t, newOnly, old.ID(), workflows.AdvanceUnsupported, "")
	advanceVersion(t, mixed, old.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	result, err := after.client.Attach(originalReviewRef, old.ID()).Result(ctx)
	check(t, err)
	if result != "v1:legacy/snapshot:approve-v1" {
		t.Fatalf("old run returned %q", result)
	}
	replayed := projectWait(t, after.client, old.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryComplete)
	if replayed.Path != waitBeforeUpgrade.Path || replayed.Ordinal != waitBeforeUpgrade.Ordinal {
		t.Fatalf("old wait changed across the rollout: before=%+v after=%+v", waitBeforeUpgrade, replayed)
	}

	submitUpgradeVote(t, after.tasks, handoff.ID(), "handoff-v1")
	advanceVersion(t, newOnly, handoff.ID(), workflows.AdvanceUnsupported, "")
	advanceVersion(t, mixed, handoff.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	_, err = after.client.Attach(originalReviewRef, handoff.ID()).Result(ctx)
	var continued *workflows.ContinuedError
	if !errors.As(err, &continued) || continued.NextRunID == "" || continued.NextRunID == handoff.ID() {
		t.Fatalf("old handle after explicit continuation: %v", err)
	}
	next := continued.NextRunID
	source, sourcePage := upgradeJournal(t, after.client, handoff.ID())
	if source.ContinuedTo != next || source.Definition != originalReviewRef.Key() {
		t.Fatalf("source run was relabeled or unlinked: %+v", source)
	}
	sourceProjection, err := graphV1.Project(source, sourcePage)
	check(t, err)
	requireActivity(t, sourceProjection, "handoff", handoffStep, store.EntryComplete)
	requireActivity(t, sourceProjection, "wait-v1", originalWait, store.EntryComplete)
	if got, found, err := after.client.WaitingFor(ctx, originalToken(handoff.ID())); err != nil || found {
		t.Fatalf("original wait was not retired: %+v, found=%t, err=%v", got, found, err)
	}

	// The next run is a separate V2 journal with its own wait and token.
	advanceVersion(t, oldOnly, next, workflows.AdvanceUnsupported, "")
	advanceVersion(t, newOnly, next, workflows.AdvanceApplied, workflows.StatusWaiting)
	nextWait := projectWait(t, after.client, next, graphV2, graphV1, "wait-v2", upgradedWait, store.EntryWaiting)
	if nextWait.Path != freshWait.Path {
		t.Fatalf("fresh V2 and continued V2 used different waits: %+v, %+v", freshWait, nextWait)
	}
	_, newJournal := upgradeJournal(t, after.client, next)
	for _, entry := range newJournal.Entries {
		switch entry.Key.ID {
		case "snapshot-v1", originalWait, handoffStep:
			t.Fatalf("continued run inherited a source journal entry: %+v", entry)
		}
	}
	assertWaitingToken(t, after.client, upgradedToken(next, handoff.ID()), next)
	assertWaitingToken(t, after.client, upgradedToken(fresh.ID(), ""), fresh.ID())
	misdirected, err := after.client.Signal(ctx, workflows.Signal[humantask.Decision]{
		RunID: next, Token: originalToken(handoff.ID()), MessageID: "late-v1-opinion",
		Value: humantask.Decision{Action: "approve-v1"},
	})
	check(t, err)
	if misdirected.Kind != workflows.SignalNoOwner {
		t.Fatalf("old token was accepted by continued run: %+v", misdirected)
	}
	advanceVersion(t, newOnly, next, workflows.AdvanceNotDue, "")

	submitUpgradeVote(t, after.tasks, next, "confirm-v2")
	advanceVersion(t, newOnly, next, workflows.AdvanceApplied, workflows.StatusCompleted)
	upgraded, err := after.client.Attach(upgradedReviewRef, next).Result(ctx)
	check(t, err)
	want := upgradedReviewResult{Document: "handoff/snapshot", Source: handoff.ID(), PriorVote: "handoff-v1", NewVote: "confirm-v2"}
	if upgraded != want {
		t.Fatalf("explicit continuation result = %+v, want %+v", upgraded, want)
	}
	projectWait(t, after.client, next, graphV2, graphV1, "wait-v2", upgradedWait, store.EntryComplete)
	submitUpgradeVote(t, after.tasks, fresh.ID(), "fresh-v2")
	advanceVersion(t, newOnly, fresh.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	freshResult, err := after.client.Attach(upgradedReviewRef, fresh.ID()).Result(ctx)
	check(t, err)
	if freshResult != (upgradedReviewResult{Document: "fresh", NewVote: "fresh-v2"}) {
		t.Fatalf("fresh V2 result = %+v", freshResult)
	}
	projectWait(t, after.client, fresh.ID(), graphV2, graphV1, "wait-v2", upgradedWait, store.EntryComplete)

	if writes, replays := versionOneWrites.Load(), snapshotReplays.Load(); writes != 2 || replays != 2 {
		t.Fatalf("V1 snapshot executions = %d, replays = %d, want 2 and 2", writes, replays)
	}
}

func registerOriginalReview(a *app, executions *atomic.Int32) func(*workflows.Registry) error {
	return originalReviewRef.Bind(func(run *workflows.Run, input originalReview) (string, error) {
		scope := run.Scope("original-review")
		document, err := scope.Step("snapshot-v1", func(context.Context) (string, error) {
			executions.Add(1)
			return input.Document + "/snapshot", nil
		})
		if err != nil {
			return "", err
		}
		vote, err := waitUpgradeTask(scope, a.tasks, originalToken(run.ID()), originalWait, document)
		if err != nil {
			return "", err
		}
		if input.Handoff {
			if err := scope.Do(handoffStep, func(context.Context) error { return nil }); err != nil {
				return "", err
			}
			return "", run.ContinueAsNew(upgradedReviewRef,
				upgradedReview{Document: document, Source: run.ID(), PriorVote: vote.Action},
				workflows.WithClaim(upgradedToken("", run.ID())))
		}
		err = scope.Do("finish-v1", func(context.Context) error { return nil })
		return "v1:" + document + ":" + vote.Action, err
	})
}

func registerUpgradedReview(a *app) func(*workflows.Registry) error {
	return upgradedReviewRef.Bind(func(run *workflows.Run, input upgradedReview) (upgradedReviewResult, error) {
		scope := run.Scope("follow-up-review")
		vote, err := waitUpgradeTask(scope, a.tasks, upgradedToken(run.ID(), input.Source), upgradedWait, input.Document)
		if err != nil {
			return upgradedReviewResult{}, err
		}
		err = scope.Do("finish-v2", func(context.Context) error { return nil })
		return upgradedReviewResult{Document: input.Document, Source: input.Source, PriorVote: input.PriorVote, NewVote: vote.Action}, err
	})
}

func originalToken(id workflows.RunID) workflows.Token[humantask.Decision] {
	return workflows.Token[humantask.Decision]("review-upgrade/" + string(id) + "/v1")
}

func upgradedToken(id, source workflows.RunID) workflows.Token[humantask.Decision] {
	if source != "" {
		return workflows.Token[humantask.Decision]("review-upgrade/" + string(source) + "/v2-handoff")
	}
	return workflows.Token[humantask.Decision]("review-upgrade/" + string(id) + "/v2-fresh")
}

func waitUpgradeTask(run *workflows.Run, tasks *humantask.Service, token workflows.Token[humantask.Decision], operation, document string) (humantask.Decision, error) {
	id, err := run.Step("dispatch-review", func(ctx context.Context) (string, error) {
		issued, err := tasks.Open(ctx, humantask.OpenRequest{
			TenantID: auditor.TenantID, RunID: run.ID(), Token: token,
			Tasks: []humantask.TaskSpec{{
				TaskKey: operation, AssigneeID: auditor.UserID, Title: "升级验收复核", SubjectRef: document,
			}},
		})
		if err != nil {
			return "", err
		}
		return issued[0].ID, nil
	})
	if err != nil {
		return humantask.Decision{}, err
	}
	decision, err := run.WaitFor(operation, token)
	if err != nil {
		return humantask.Decision{}, err
	}
	if decision.TaskID != id || decision.ActorID != auditor.UserID {
		return humantask.Decision{}, fmt.Errorf("opinion arrived for unexpected task %q", decision.TaskID)
	}
	return decision, nil
}

func advanceVersion(t *testing.T, worker *workflows.Worker, id workflows.RunID, want workflows.AdvanceState, status workflows.Status) {
	t.Helper()
	result, err := worker.Advance(t.Context(), id)
	check(t, err)
	if result.State != want || (status != "" && result.Status != status) {
		t.Fatalf("advance %s = %+v, want %v/%s", id, result, want, status)
	}
}

func submitUpgradeVote(t *testing.T, tasks *humantask.Service, runID workflows.RunID, action string) {
	t.Helper()
	ctx := t.Context()
	actor := asTaskActor(auditor)
	page, err := tasks.ListOpen(ctx, actor, humantask.PageRequest{})
	check(t, err)
	var id string
	for _, task := range page.Tasks {
		if task.RunID == runID {
			if id != "" {
				t.Fatalf("run %s has multiple open upgrade tasks", runID)
			}
			id = task.ID
		}
	}
	if id == "" {
		t.Fatalf("run %s has no open upgrade task", runID)
	}
	_, err = tasks.Submit(ctx, actor, humantask.SubmitRequest{TaskID: id, RequestID: "upgrade-vote/" + id, Action: action})
	check(t, err)
}

func assertWaitingToken(t *testing.T, client *workflows.Client, token workflows.Token[humantask.Decision], id workflows.RunID) {
	t.Helper()
	wait, found, err := client.WaitingFor(t.Context(), token)
	check(t, err)
	if !found || wait.RunID != id || wait.Token != string(token) || wait.Sequence != 1 {
		t.Fatalf("wait ownership for %q = %+v, found=%t", token, wait, found)
	}
}

func upgradeGraphs(t *testing.T) (*flowgraph.Graph, *flowgraph.Graph) {
	t.Helper()
	node := func(id string, kind flowgraph.Kind, operation string, operationKind store.OperationKind) flowgraph.Node {
		return flowgraph.Node{ID: id, Label: id, Kind: kind, Operations: []flowgraph.Operation{
			{ID: operation, Kind: operationKind, AnyPath: true},
		}}
	}
	old, err := flowgraph.New(flowgraph.Definition{
		Key: originalReviewRef.Key(),
		Nodes: []flowgraph.Node{
			{ID: "start", Kind: flowgraph.Start},
			node("wait-v1", flowgraph.Human, originalWait, store.OperationWait),
			node("end-v1", flowgraph.End, "finish-v1", store.OperationStep),
			node("handoff", flowgraph.End, handoffStep, store.OperationStep),
		},
		Edges: []flowgraph.Edge{
			{ID: "review", From: "start", To: "wait-v1"},
			{ID: "finish", From: "wait-v1", To: "end-v1"},
			{ID: "continue", From: "wait-v1", To: "handoff"},
		},
	})
	check(t, err)
	next, err := flowgraph.New(flowgraph.Definition{
		Key: upgradedReviewRef.Key(),
		Nodes: []flowgraph.Node{
			{ID: "start", Kind: flowgraph.Start},
			node("wait-v2", flowgraph.Human, upgradedWait, store.OperationWait),
			node("end-v2", flowgraph.End, "finish-v2", store.OperationStep),
		},
		Edges: []flowgraph.Edge{
			{ID: "review", From: "start", To: "wait-v2"},
			{ID: "finish", From: "wait-v2", To: "end-v2"},
		},
	})
	check(t, err)
	return old, next
}

func projectWait(t *testing.T, client *workflows.Client, id workflows.RunID, graph, wrong *flowgraph.Graph,
	node, operation string, status store.EntryStatus,
) flowgraph.Activity {
	t.Helper()
	run, page := upgradeJournal(t, client, id)
	view, err := graph.Project(run, page)
	check(t, err)
	if view.RunID != id || view.Definition != graph.Definition().Key {
		t.Fatalf("unexpected graph projection: %+v", view)
	}
	if _, err := wrong.Project(run, page); err == nil {
		t.Fatalf("graph from another definition accepted run %s", id)
	}
	return requireActivity(t, view, node, operation, status)
}

func upgradeJournal(t *testing.T, client *workflows.Client, id workflows.RunID) (workflows.RunInfo, workflows.JournalPage) {
	t.Helper()
	ctx := t.Context()
	run, found, err := client.Find(ctx, id)
	check(t, err)
	if !found {
		t.Fatalf("run %s not found", id)
	}
	page, err := client.Journal(ctx, id, workflows.PageRequest{Limit: 50})
	check(t, err)
	if page.NextAfter != 0 {
		t.Fatal("upgrade fixture unexpectedly paginated its journal")
	}
	return run, page
}

func requireActivity(t *testing.T, view flowgraph.Projection, node, operation string, status store.EntryStatus) flowgraph.Activity {
	t.Helper()
	for _, entry := range view.Activity {
		if entry.NodeID == node && entry.Operation == operation && entry.Status == status {
			return entry
		}
	}
	t.Fatalf("missing %s/%s activity %s: %+v", node, operation, status, view.Activity)
	return flowgraph.Activity{}
}
