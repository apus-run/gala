package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval/internal/testdatabase"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
)

const (
	rolloutOld        = "v1"
	rolloutCompatible = "v1-v2"
	rolloutNew        = "v2"
)

func TestT10MultiProcessRollingUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	db, connection := testdatabase.OpenPersistent(t)
	a, err := newApp(ctx, db)
	check(t, err)
	graphV1, graphV2 := upgradeGraphs(t)

	// V1 is the only deployed Worker. Leave three pre-upgrade instances at
	// their first human wait, then start the replacement processes.
	old := startRolloutWorker(t, ctx, connection, rolloutOld)
	legacy, err := a.client.Start(ctx, originalReviewRef, originalReview{Document: "legacy"})
	check(t, err)
	rollbackLegacy, err := a.client.Start(ctx, originalReviewRef, originalReview{Document: "pre-rollback"})
	check(t, err)
	drain, err := a.client.Start(ctx, originalReviewRef, originalReview{Document: "drain", Handoff: true})
	check(t, err)
	for _, id := range []workflows.RunID{legacy.ID(), rollbackLegacy.ID(), drain.ID()} {
		waitRolloutStatus(t, ctx, a.client, id, workflows.StatusWaiting)
	}
	legacyWait := projectWait(t, a.client, legacy.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryWaiting)
	compatible := startRolloutWorker(t, ctx, connection, rolloutCompatible)
	newOnly := startRolloutWorker(t, ctx, connection, rolloutNew)
	canary, err := a.client.Start(ctx, upgradedReviewRef, upgradedReview{Document: "canary"})
	check(t, err)
	waitRolloutStatus(t, ctx, a.client, canary.ID(), workflows.StatusWaiting)
	projectWait(t, a.client, canary.ID(), graphV2, graphV1, "wait-v2", upgradedWait, store.EntryWaiting)
	assertWaitingToken(t, a.client, upgradedToken(canary.ID(), ""), canary.ID())

	old.stop(t)
	assertRolloutSnapshot(t, old, legacy.ID(), false)
	submitUpgradeVote(t, a.tasks, legacy.ID(), "approve-original")
	waitRolloutStatus(t, ctx, a.client, legacy.ID(), workflows.StatusCompleted)
	legacyResult, err := legacy.Result(ctx)
	check(t, err)
	if legacyResult != "v1:legacy/snapshot:approve-original" {
		t.Fatalf("legacy result = %q", legacyResult)
	}
	replayed := projectWait(t, a.client, legacy.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryComplete)
	if replayed.Path != legacyWait.Path || replayed.Ordinal != legacyWait.Ordinal {
		t.Fatalf("legacy wait changed across processes: before=%+v after=%+v", legacyWait, replayed)
	}

	// Roll back admissions to V1 and withdraw the V2-only process. The
	// compatible process stays deployed so the existing V2 canary can finish.
	newOnly.stop(t)
	reverted := startRolloutWorker(t, ctx, connection, rolloutOld)
	fallback, err := a.client.Start(ctx, originalReviewRef, originalReview{Document: "fallback"})
	check(t, err)
	waitRolloutStatus(t, ctx, a.client, fallback.ID(), workflows.StatusWaiting)
	submitUpgradeVote(t, a.tasks, rollbackLegacy.ID(), "rollback-existing")
	submitUpgradeVote(t, a.tasks, fallback.ID(), "rollback-new")
	submitUpgradeVote(t, a.tasks, canary.ID(), "rollback-v2")
	waitRolloutStatus(t, ctx, a.client, rollbackLegacy.ID(), workflows.StatusCompleted)
	waitRolloutStatus(t, ctx, a.client, fallback.ID(), workflows.StatusCompleted)
	waitRolloutStatus(t, ctx, a.client, canary.ID(), workflows.StatusCompleted)
	rollbackResult, err := rollbackLegacy.Result(ctx)
	check(t, err)
	fallbackResult, err := fallback.Result(ctx)
	check(t, err)
	canaryResult, err := canary.Result(ctx)
	check(t, err)
	if rollbackResult != "v1:pre-rollback/snapshot:rollback-existing" || fallbackResult != "v1:fallback/snapshot:rollback-new" ||
		canaryResult != (upgradedReviewResult{Document: "canary", NewVote: "rollback-v2"}) {
		t.Fatalf("rollback results: existing V1=%q new V1=%q existing V2=%+v", rollbackResult, fallbackResult, canaryResult)
	}

	// Resume the rollout. V1 admissions have stopped, but the database
	// still reports a waiting V1. It must finish before removing V1 support.
	newOnly = startRolloutWorker(t, ctx, connection, rolloutNew)
	if pending := rolloutUndrainedV1(t, a.client); !slices.Equal(pending, []workflows.RunID{drain.ID()}) {
		t.Fatalf("V1 retirement should be blocked by %s, got %v", drain.ID(), pending)
	}
	submitUpgradeVote(t, a.tasks, drain.ID(), "handoff-v1")
	waitRolloutStatus(t, ctx, a.client, drain.ID(), workflows.StatusCompleted)
	_, err = drain.Result(ctx)
	var continued *workflows.ContinuedError
	if !errors.As(err, &continued) || continued.NextRunID == "" || continued.NextRunID == drain.ID() {
		t.Fatalf("drained V1 did not continue as a separate run: %v", err)
	}
	next := a.client.Attach(upgradedReviewRef, continued.NextRunID)
	waitRolloutStatus(t, ctx, a.client, next.ID(), workflows.StatusWaiting)
	projectWait(t, a.client, drain.ID(), graphV1, graphV2, "handoff", handoffStep, store.EntryComplete)
	projectWait(t, a.client, next.ID(), graphV2, graphV1, "wait-v2", upgradedWait, store.EntryWaiting)
	assertWaitingToken(t, a.client, upgradedToken(next.ID(), drain.ID()), next.ID())
	if pending := rolloutUndrainedV1(t, a.client); len(pending) != 0 {
		t.Fatalf("V1 is not drained: %v", pending)
	}
	tasks, err := a.tasks.ListOpen(ctx, asTaskActor(auditor), humantask.PageRequest{})
	check(t, err)
	if tasks.Next != nil || len(tasks.Tasks) != 1 || tasks.Tasks[0].RunID != next.ID() {
		t.Fatalf("only the continued V2 task should be open at retirement: %+v", tasks)
	}
	reverted.stop(t)
	compatible.stop(t)
	assertRolloutSnapshot(t, compatible, legacy.ID(), true)

	// Only the V2 process remains. It can finish the continuation and a
	// new instance, while the historical V1 journal stays readable.
	submitUpgradeVote(t, a.tasks, next.ID(), "handoff-v2")
	waitRolloutStatus(t, ctx, a.client, next.ID(), workflows.StatusCompleted)
	nextResult, err := next.Result(ctx)
	check(t, err)
	if nextResult != (upgradedReviewResult{Document: "drain/snapshot", Source: drain.ID(), PriorVote: "handoff-v1", NewVote: "handoff-v2"}) {
		t.Fatalf("continued result after V1 retirement = %+v", nextResult)
	}
	fresh, err := a.client.Start(ctx, upgradedReviewRef, upgradedReview{Document: "after-retirement"})
	check(t, err)
	waitRolloutStatus(t, ctx, a.client, fresh.ID(), workflows.StatusWaiting)
	submitUpgradeVote(t, a.tasks, fresh.ID(), "finish-current")
	waitRolloutStatus(t, ctx, a.client, fresh.ID(), workflows.StatusCompleted)
	freshResult, err := fresh.Result(ctx)
	check(t, err)
	if freshResult != (upgradedReviewResult{Document: "after-retirement", NewVote: "finish-current"}) {
		t.Fatalf("new V2 result after V1 retirement = %+v", freshResult)
	}
	projectWait(t, a.client, legacy.ID(), graphV1, graphV2, "wait-v1", originalWait, store.EntryComplete)
	projectWait(t, a.client, fresh.ID(), graphV2, graphV1, "wait-v2", upgradedWait, store.EntryComplete)
	newOnly.stop(t)
}

// Failed V1 runs that can still be retried also block retirement.
func rolloutUndrainedV1(t *testing.T, client *workflows.Client) []workflows.RunID {
	t.Helper()
	var ids []workflows.RunID
	filter := workflows.Filter{Definition: originalReviewRef.Key(), Limit: 2}
	for {
		page, err := client.List(t.Context(), filter)
		check(t, err)
		for _, run := range page.Runs {
			if !run.Status.Ended() || (run.Status == workflows.StatusFailed && !run.Purged) {
				ids = append(ids, run.ID)
			}
		}
		if page.NextID == "" {
			return ids
		}
		filter.AfterID = page.NextID
	}
}

type rolloutWorkerProcess struct {
	role    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	logPath string
	stopped bool
}

func startRolloutWorker(t *testing.T, ctx context.Context, connection testdatabase.Connection, role string) *rolloutWorkerProcess {
	t.Helper()
	binary, err := os.Executable()
	check(t, err)
	log, err := os.Create(filepath.Join(t.TempDir(), role+".log"))
	check(t, err)
	defer log.Close()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestT10RolloutWorkerProcess$")
	cmd.Env = append(os.Environ(),
		"GALA_T10_ROLE="+role,
		"GALA_T10_DIALECT="+connection.Dialect,
		"GALA_T10_DSN="+connection.DSN,
	)
	cmd.Stdout, cmd.Stderr = log, log
	stdin, err := cmd.StdinPipe()
	check(t, err)
	check(t, cmd.Start())
	p := &rolloutWorkerProcess{role: role, cmd: cmd, stdin: stdin, logPath: log.Name()}
	t.Cleanup(func() { p.stop(t) })
	waitRollout(t, ctx, "Worker "+role+" ready", func() bool {
		return strings.Contains(p.log(t), "T10 ready "+role+"\n")
	})
	return p
}

func (p *rolloutWorkerProcess) stop(t *testing.T) {
	t.Helper()
	if p.stopped {
		return
	}
	p.stopped = true
	_ = p.stdin.Close()
	if err := p.cmd.Wait(); err != nil {
		t.Errorf("Worker %s did not stop cleanly: %v\n%s", p.role, err, p.log(t))
	}
}

func (p *rolloutWorkerProcess) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(p.logPath)
	check(t, err)
	return string(data)
}

func assertRolloutSnapshot(t *testing.T, worker *rolloutWorkerProcess, id workflows.RunID, replayed bool) {
	t.Helper()
	log := worker.log(t)
	want := fmt.Sprintf("T10 snapshot %s replayed=%t\n", id, replayed)
	wrong := fmt.Sprintf("T10 snapshot %s replayed=%t\n", id, !replayed)
	if strings.Count(log, want) != 1 || strings.Contains(log, wrong) {
		t.Fatalf("Worker %s should report %q exactly once:\n%s", worker.role, want, log)
	}
}

func waitRollout(t *testing.T, ctx context.Context, description string, reached func() bool) {
	t.Helper()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for !reached() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitRolloutStatus(t *testing.T, ctx context.Context, client *workflows.Client, id workflows.RunID, want workflows.Status) {
	t.Helper()
	waitRollout(t, ctx, fmt.Sprintf("run %s to reach %s", id, want), func() bool {
		run, found, err := client.Find(ctx, id)
		check(t, err)
		if found && run.Status.Ended() && run.Status != want {
			t.Fatalf("run %s reached %s while waiting for %s: %s", id, run.Status, want, run.Error)
		}
		return found && run.Status == want
	})
}

func TestT10RolloutWorkerProcess(t *testing.T) {
	role := os.Getenv("GALA_T10_ROLE")
	if role == "" {
		t.Skip("subprocess only")
	}
	db, err := (testdatabase.Connection{Dialect: os.Getenv("GALA_T10_DIALECT"), DSN: os.Getenv("GALA_T10_DSN")}).Open()
	check(t, err)
	a := connectRecoveryApp(t, db)
	var executions atomic.Int32
	old := registerOriginalReview(a, &executions)
	newVersion := registerUpgradedReview(a)
	register := func(reg *workflows.Registry) error {
		switch role {
		case rolloutOld:
			return old(reg)
		case rolloutCompatible:
			if err := old(reg); err != nil {
				return err
			}
			return newVersion(reg)
		case rolloutNew:
			return newVersion(reg)
		default:
			return fmt.Errorf("unknown rollout Worker %q", role)
		}
	}
	trace := func(next workflows.StepFunc) workflows.StepFunc {
		return func(ctx context.Context, info workflows.StepInfo) (any, error) {
			if info.Definition == originalReviewRef.Key() && strings.HasSuffix(info.StepKey, `/step/"snapshot-v1"`) {
				fmt.Fprintf(os.Stdout, "T10 snapshot %s replayed=%t\n", info.RunID, info.Replayed)
			}
			return next(ctx, info)
		}
	}
	worker, err := a.client.NewWorker(register,
		workflows.WithSweepInterval(25*time.Millisecond),
		workflows.WithConcurrency(1),
		workflows.WithStepMiddleware(trace))
	check(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	fmt.Fprintln(os.Stdout, "T10 ready "+role)
	if err := worker.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Worker %s stopped unexpectedly: %v", role, err)
	}
}
