// Package storetest verifies the workflow persistence contract against a store implementation.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

type Store interface {
	store.ClientStore
	store.WorkerStore
	store.Pruner
}

// Run executes the shared contract. Each factory call must return an empty
// store configured to use the supplied clock for its leases.
func Run(t *testing.T, open func(*testing.T, func() time.Time) Store) {
	cases := []struct {
		name string
		run  func(*fixture)
	}{
		{"due routing and time precision", testDue},
		{"concurrent claim and lease fencing", testLease},
		{"concurrent deduplicated commands", testDuplicateCommands},
		{"unrelated executions write concurrently", testIndependentExecutions},
		{"signal deduplication and deadline", testSignal},
		{"signal waits for infrastructure backoff", testSignalRetryBackoff},
		{"retry restores ownership", testRetry},
		{"continuation transfers ownership", testContinuation},
		{"terminal race and prune", testTerminalRace},
		{"query cursors and attributes", testQuery},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{t: t, ctx: t.Context(), now: time.Date(2026, 12, 4, 10, 0, 0, 123456780, time.UTC)}
			f.s = open(t, func() time.Time { return f.now.Add(time.Duration(f.systemElapsed.Load())) })
			tc.run(f)
		})
	}
}

type fixture struct {
	t             *testing.T
	ctx           context.Context
	s             Store
	now           time.Time
	systemElapsed atomic.Int64
}

var (
	def1 = store.DefinitionKey{Name: "approval", Version: 1}
	def2 = store.DefinitionKey{Name: "approval", Version: 2}
)

func testDue(f *fixture) {
	delayed := f.request("03-delayed", def1)
	delayed.WakeAt = f.now.Add(time.Nanosecond)
	otherQueue := f.request("02-other-queue", def1)
	otherQueue.Queue = "other"
	f.create(f.request("01-other-version", def2))
	f.create(otherQueue)
	f.create(delayed)
	ready := f.request("04-ready", def1)
	ready.WakeAt = time.Time{}
	f.create(ready)

	filter := store.WorkerFilter{Queues: []string{"main"}, Definitions: []store.DefinitionKey{def1}}
	req := store.DueRequest{Filter: filter, LogicalNow: f.now, Limit: 1}
	due, err := f.s.Due(f.ctx, req)
	f.check(err)
	if len(due) != 1 || due[0].ID != ready.RunID {
		f.t.Fatalf("Due with version, queue and time filter = %+v", due)
	}
	f.claim(delayed.RunID, filter, f.now, store.ClaimNotDue)
	f.claim(otherQueue.RunID, filter, f.now, store.ClaimUnsupported)
	f.claim("01-other-version", filter, f.now, store.ClaimUnsupported)
	f.claim(delayed.RunID, filter, delayed.WakeAt, store.ClaimAcquired)
	req.Filter.Definitions = nil
	due, err = f.s.Due(f.ctx, req)
	f.check(err)
	if len(due) != 0 {
		f.t.Fatalf("Due with no definitions = %+v", due)
	}
	req.Limit = 0
	if _, err := f.s.Due(f.ctx, req); !errors.Is(err, store.ErrInvalid) {
		f.t.Fatalf("Due with no limit error = %v", err)
	}
}

func testLease(f *fixture) {
	id := store.RunID("raced")
	f.create(f.request(id, def1))
	type claimed struct {
		value store.Claim
		err   error
	}
	req := store.ClaimRequest{RunID: id, Filter: defs(def1), LogicalNow: f.now, TTL: time.Second}
	results := make(chan claimed, 2)
	var wg sync.WaitGroup
	for range cap(results) {
		wg.Go(func() {
			c, err := f.s.Claim(f.ctx, req)
			results <- claimed{c, err}
		})
	}
	wg.Wait()
	close(results)
	var lease store.Lease
	var acquired, held int
	for c := range results {
		f.check(c.err)
		switch c.value.State {
		case store.ClaimAcquired:
			lease = c.value.Lease
			acquired++
		case store.ClaimHeld:
			held++
		}
	}
	if acquired != 1 || held != 1 || lease.Token == "" || lease.Epoch == 0 {
		f.t.Fatalf("concurrent claims acquired = %d, held = %d, lease = %+v", acquired, held, lease)
	}
	f.claim(id, defs(def1), f.now.Add(24*time.Hour), store.ClaimHeld)
	f.systemElapsed.Store(int64(500 * time.Millisecond))
	renewed, err := f.s.Renew(f.ctx, lease, time.Second)
	f.check(err)
	if renewed.Token != lease.Token || renewed.Epoch != lease.Epoch || !renewed.ExpiresAt.Equal(f.now.Add(1500*time.Millisecond)) {
		f.t.Fatalf("Renew = %+v", renewed)
	}
	f.systemElapsed.Store(int64(1500 * time.Millisecond))
	newClaim := f.claim(id, defs(def1), f.now, store.ClaimAcquired)
	if newClaim.Lease.Token == lease.Token || newClaim.Lease.Epoch != lease.Epoch+1 {
		f.t.Fatalf("takeover lease = %+v, old = %+v", newClaim.Lease, lease)
	}
	_, renewErr := f.s.Renew(f.ctx, lease, time.Second)
	recordErr := f.s.Record(f.ctx, lease, f.entry("stale", store.EntryComplete))
	attrErr := f.s.SetAttribute(f.ctx, lease, "stale", "true")
	_, waitErr := f.s.Wait(f.ctx, lease, f.wait("stale", 1, time.Time{}))
	_, finishErr := f.s.Finish(f.ctx, lease, store.Outcome{Kind: store.OutcomeCompleted, Now: f.now})
	for _, err := range []error{renewErr, recordErr, attrErr, waitErr, finishErr} {
		if !errors.Is(err, store.ErrLeaseLost) {
			f.t.Fatalf("stale write error = %v", err)
		}
	}
	f.check(f.s.Record(f.ctx, newClaim.Lease, f.entry("current", store.EntryComplete)))
	f.finish(newClaim.Lease, store.Outcome{Kind: store.OutcomeCompleted, Now: f.now})
	f.claim(id, defs(def1), f.now, store.ClaimEnded)
}

func testDuplicateCommands(f *fixture) {
	const parallel = 6
	type started struct {
		result store.CreateResult
		err    error
	}
	results := make(chan started, parallel)
	var wg sync.WaitGroup
	for i := range parallel {
		wg.Go(func() {
			r := f.request(store.RunID(fmt.Sprintf("concurrent-%d", i)), def1)
			r.Unique, r.Tokens = store.UniqueKey{Value: "singleton"}, []string{"token"}
			got, err := f.s.Create(f.ctx, r)
			results <- started{got, err}
		})
	}
	wg.Wait()
	close(results)
	var owner store.RunID
	var created int
	for got := range results {
		f.check(got.err)
		if owner == "" {
			owner = got.result.Run.ID
		}
		if got.result.Run.ID != owner {
			f.t.Fatalf("concurrent Create returned different owner: %s and %s", owner, got.result.Run.ID)
		}
		if got.result.Created {
			created++
		}
	}
	if owner == "" || created != 1 {
		f.t.Fatalf("concurrent Create committed %d runs, owner = %s", created, owner)
	}

	type sent struct {
		result store.SignalResult
		err    error
	}
	deliveries := make(chan sent, parallel)
	for range parallel {
		wg.Go(func() {
			got, err := f.s.Signal(f.ctx, store.SignalRequest{RunID: owner, Token: "token", MessageID: "same", ReceivedAt: f.now})
			deliveries <- sent{got, err}
		})
	}
	wg.Wait()
	close(deliveries)
	var stored int
	for got := range deliveries {
		f.check(got.err)
		if got.result.Sequence != 1 {
			f.t.Fatalf("deduplicated Signal = %+v", got.result)
		}
		switch got.result.Kind {
		case store.SignalStored:
			stored++
		case store.SignalDuplicate:
		default:
			f.t.Fatalf("unexpected Signal outcome = %+v", got.result)
		}
	}
	if stored != 1 {
		f.t.Fatalf("concurrent Signal committed %d messages", stored)
	}
}

func testIndependentExecutions(f *fixture) {
	const parallel = 8
	var wg sync.WaitGroup
	results := make(chan error, parallel)
	for i := range parallel {
		wg.Go(func() {
			id := store.RunID(fmt.Sprintf("independent-%d", i))
			results <- f.advanceIndependent(id)
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		f.check(err)
	}
}

func (f *fixture) advanceIndependent(id store.RunID) error {
	if _, err := f.s.Create(f.ctx, f.request(id, def1)); err != nil {
		return err
	}
	claim, err := f.s.Claim(f.ctx, store.ClaimRequest{RunID: id, Filter: defs(def1), LogicalNow: f.now, TTL: time.Second})
	if err != nil {
		return err
	}
	if claim.State != store.ClaimAcquired {
		return fmt.Errorf("Claim %s = %d", id, claim.State)
	}
	if err := f.s.Record(f.ctx, claim.Lease, f.entry("same-operation", store.EntryComplete)); err != nil {
		return err
	}
	wait := f.wait("same-wait", 1, time.Time{})
	wait.Token = string(id)
	pending, err := f.s.Wait(f.ctx, claim.Lease, wait)
	if err != nil {
		return err
	}
	if pending.State != store.WaitPending {
		return fmt.Errorf("Wait %s = %d", id, pending.State)
	}
	_, err = f.s.Signal(f.ctx, store.SignalRequest{RunID: id, Token: wait.Token, MessageID: "same", ReceivedAt: f.now})
	return err
}

func testSignal(f *fixture) {
	r := f.request("signals", def1)
	r.Tokens = []string{"token"}
	f.create(r)
	claim := f.claim(r.RunID, defs(def1), f.now, store.ClaimAcquired)

	deadline := f.now.Add(time.Second)
	wait := f.wait("first", 1, deadline)
	pending := f.waitResult(claim.Lease, wait, store.WaitPending)
	changedDeadline := wait
	changedDeadline.Deadline = deadline.Add(time.Hour)
	waiting := f.waitResult(claim.Lease, changedDeadline, store.WaitPending)
	if pending.Entry.Ordinal == 0 || waiting.Entry.Ordinal != pending.Entry.Ordinal || !waiting.Entry.WakeAt.Equal(deadline) {
		f.t.Fatalf("wait registered twice = %+v, %+v", pending, waiting)
	}
	result := f.signal(r.RunID, "A", "first", deadline, store.SignalStored, 1)
	if !result.Ready {
		f.t.Fatal("signal received exactly at the deadline did not mark the wait ready")
	}
	f.signal(r.RunID, "A", "different payload", deadline, store.SignalDuplicate, 1)
	f.signal(r.RunID, "B", "second", deadline, store.SignalStored, 2)
	waitingRun := f.finish(claim.Lease, store.Outcome{Kind: store.OutcomeWaiting, Now: deadline, WakeAt: deadline.Add(time.Minute)})
	if waitingRun.Wakeup == nil || !waitingRun.Wakeup.WakeAt.Equal(deadline) {
		f.t.Fatal("Finish lost the signal delivered before suspension")
	}
	due, err := f.s.Due(f.ctx, store.DueRequest{Filter: defs(def1), LogicalNow: deadline, Limit: 1})
	f.check(err)
	if len(due) != 1 || due[0].ID != r.RunID {
		f.t.Fatalf("Due after signal = %+v", due)
	}
	claim = f.claim(r.RunID, defs(def1), deadline, store.ClaimAcquired)
	wait.LogicalNow = deadline.Add(time.Second)
	received := f.waitResult(claim.Lease, wait, store.WaitReady)
	if string(received.Entry.Output) != "first" || received.Entry.Ordinal != pending.Entry.Ordinal {
		f.t.Fatalf("first wait = %+v", received)
	}
	secondWait := f.wait("second", 2, time.Time{})
	secondWait.Reader.ID = "follow-up-inbox"
	second := f.waitResult(claim.Lease, secondWait, store.WaitReady)
	if string(second.Entry.Output) != "second" {
		f.t.Fatalf("second wait = %+v", second)
	}
	third := f.wait("third", 3, deadline)
	f.waitResult(claim.Lease, third, store.WaitPending)
	competing := f.wait("competing", 3, deadline)
	competing.Reader.ID = "competing-inbox"
	if _, err := f.s.Wait(f.ctx, claim.Lease, competing); !errors.Is(err, store.ErrReplay) {
		f.t.Fatalf("another reader replaced a pending wait: %v", err)
	}
	late := f.signal(r.RunID, "C", "late", deadline.Add(time.Nanosecond), store.SignalStored, 3)
	if late.Ready {
		f.t.Fatal("late signal marked an expired wait ready")
	}
	third.LogicalNow = deadline
	f.waitResult(claim.Lease, third, store.WaitTimedOut)
	next := f.waitResult(claim.Lease, f.wait("after-timeout", 3, time.Time{}), store.WaitReady)
	if string(next.Entry.Output) != "late" {
		f.t.Fatalf("Inbox cursor advanced on timeout: %+v", next)
	}
	if _, found, err := f.s.WaitingFor(f.ctx, "token"); err != nil || found {
		f.t.Fatalf("WaitingFor after receipt = %v, %v", found, err)
	}
	f.finish(claim.Lease, store.Outcome{Kind: store.OutcomeCompleted, Now: deadline})
	f.signal(r.RunID, "new", "late", deadline, store.SignalNoOwner, 0)
}

func testSignalRetryBackoff(f *fixture) {
	r := f.request("retry-ready", def1)
	r.Tokens = []string{"token"}
	f.create(r)
	claim := f.claim(r.RunID, defs(def1), f.now, store.ClaimAcquired)
	wait := f.wait("receipt", 1, time.Time{})
	f.waitResult(claim.Lease, wait, store.WaitPending)
	f.signal(r.RunID, "callback", "original receipt", f.now, store.SignalStored, 1)

	retryAt := f.now.Add(time.Second)
	finished := f.finish(claim.Lease, store.Outcome{
		Kind: store.OutcomeWaiting, Now: f.now, WakeAt: retryAt, RetryBackoff: true,
	})
	if finished.Wakeup == nil || !finished.Wakeup.WakeAt.Equal(retryAt) || !f.find(r.RunID).RetryAt.Equal(retryAt) {
		f.t.Fatalf("infrastructure fault wakeup = %+v, want %s", finished.Wakeup, retryAt)
	}
	duplicate := f.signal(r.RunID, "callback", "duplicate", f.now, store.SignalDuplicate, 1)
	if duplicate.Ready {
		f.t.Fatal("duplicate signal bypassed the backoff")
	}
	f.claim(r.RunID, defs(def1), f.now, store.ClaimNotDue)
	req := store.DueRequest{Filter: defs(def1), LogicalNow: retryAt.Add(-time.Nanosecond), Limit: 1}
	due, err := f.s.Due(f.ctx, req)
	f.check(err)
	if len(due) != 0 {
		f.t.Fatalf("Due bypassed the backoff: %+v", due)
	}
	req.LogicalNow = retryAt
	due, err = f.s.Due(f.ctx, req)
	f.check(err)
	if len(due) != 1 || due[0].ID != r.RunID {
		f.t.Fatalf("Due at retry boundary = %+v", due)
	}
	claim = f.claim(r.RunID, defs(def1), retryAt, store.ClaimAcquired)
	if !claim.Run.RetryAt.IsZero() {
		f.t.Fatalf("claimed run still has retry gate %s", claim.Run.RetryAt)
	}
	wait.LogicalNow = retryAt
	if got := f.waitResult(claim.Lease, wait, store.WaitReady); string(got.Entry.Output) != "original receipt" {
		f.t.Fatalf("retry discarded the signal: %+v", got)
	}
}

func testRetry(f *fixture) {
	r := f.request("failed", def1)
	r.Unique = store.UniqueKey{Value: "corporate-card"}
	r.Tokens = []string{"token"}
	f.create(r)
	duplicate := f.request("deduplicated", def1)
	duplicate.Unique = r.Unique
	res, err := f.s.Create(f.ctx, duplicate)
	f.check(err)
	if res.Created || res.Run.ID != r.RunID {
		f.t.Fatalf("same version Create result = %+v", res)
	}
	lease := f.claim(r.RunID, defs(def1), f.now, store.ClaimAcquired).Lease
	f.signal(r.RunID, "A", "recorded", f.now, store.SignalStored, 1)
	f.check(f.s.Record(f.ctx, lease, f.entry("success", store.EntryComplete)))
	f.check(f.s.Record(f.ctx, lease, f.entry("failure", store.EntryFailed)))
	f.finish(lease, store.Outcome{Kind: store.OutcomeFailed, Now: f.now, Error: "temporary failure"})
	conflict := f.request("another-version", def2)
	conflict.Unique = r.Unique
	f.create(conflict)
	retry := store.RetryRequest{RunID: r.RunID, Now: f.now.Add(time.Minute)}
	changed, err := f.s.Retry(f.ctx, retry)
	if key, ok := errors.AsType[*store.UniqueConflictError](err); !ok || key.RunID != conflict.RunID || changed {
		f.t.Fatalf("Retry with newer holder = %v, %v", changed, err)
	}
	if f.find(r.RunID).Status != store.StatusFailed {
		f.t.Fatal("conflicting retry changed terminal state")
	}
	changed, err = f.s.Cancel(f.ctx, store.CancelRequest{RunID: conflict.RunID, Now: f.now})
	f.check(err)
	if !changed {
		f.t.Fatal("cancel did not release the conflicting version")
	}
	changed, err = f.s.Retry(f.ctx, retry)
	f.check(err)
	if !changed {
		f.t.Fatal("Retry did not restore pending state")
	}
	claim := f.claim(r.RunID, defs(def1), retry.Now, store.ClaimAcquired)
	if len(claim.Entries) != 1 || claim.Entries[0].Key.ID != "success" || claim.Lease.Epoch != lease.Epoch+1 {
		f.t.Fatalf("Retry snapshot = %+v", claim)
	}
	f.signal(r.RunID, "A", "replacement", f.now, store.SignalDuplicate, 1)
	received := f.waitResult(claim.Lease, f.wait("read", 1, time.Time{}), store.WaitReady)
	if string(received.Entry.Output) != "recorded" {
		f.t.Fatalf("Retry lost inbox history: %+v", received)
	}
}

func testContinuation(f *fixture) {
	r := f.request("generation-1", def1)
	r.Unique = store.UniqueKey{Value: "chain", KeepAfterFinish: true}
	r.Tokens = []string{"token"}
	f.create(r)
	f.signal(r.RunID, "A", "old inbox", f.now, store.SignalStored, 1)
	lease := f.claim(r.RunID, defs(def1), f.now, store.ClaimAcquired).Lease
	f.check(f.s.Record(f.ctx, lease, f.entry("history", store.EntryComplete)))
	next := f.request("generation-2", def2)
	next.Queue, next.Tokens, next.PurgeData = "new-route", r.Tokens, true

	holder := f.request("token-holder", def2)
	holder.Tokens = []string{"reserved"}
	f.create(holder)
	blocked := next
	blocked.Tokens = append(slices.Clone(next.Tokens), "reserved")
	_, err := f.s.Finish(f.ctx, lease, store.Outcome{Kind: store.OutcomeContinued, Now: f.now, Next: &blocked})
	if conflict, ok := errors.AsType[*store.TokenOwnedError](err); !ok || conflict.Owner != holder.RunID || conflict.Token != "reserved" {
		f.t.Fatalf("continuation token conflict = %v", err)
	}
	if prior := f.find(r.RunID); prior.Status != store.StatusRunning || prior.ContinuedTo != "" {
		f.t.Fatalf("token conflict partially finished the old generation: %+v", prior)
	}
	_, found, err := f.s.Find(f.ctx, next.RunID)
	f.check(err)
	if found {
		f.t.Fatal("token conflict left a partial next generation")
	}
	f.signal(r.RunID, "A", "duplicate after rollback", f.now, store.SignalDuplicate, 1)

	out := f.finish(lease, store.Outcome{Kind: store.OutcomeContinued, Now: f.now, Next: &next})
	if out.Wakeup == nil || out.Wakeup.ID != next.RunID || f.find(r.RunID).ContinuedTo != next.RunID {
		f.t.Fatalf("continuation = %+v", out)
	}
	f.signal(r.RunID, "A", "stale callback", f.now, store.SignalNoOwner, 0)
	f.signal(next.RunID, "A", "new inbox", f.now, store.SignalStored, 1)
	claim := f.claim(next.RunID, defs(def2), f.now, store.ClaimAcquired)
	if len(claim.Entries) != 0 || claim.Run.Unique != r.Unique || claim.Run.Queue != next.Queue || !claim.Run.PurgeData {
		f.t.Fatalf("new generation = %+v", claim)
	}
	r.RunID = "conflicting-version"
	if _, err := f.s.Create(f.ctx, r); err == nil {
		f.t.Fatal("an older version took the chain key")
	} else if conflict, ok := errors.AsType[*store.UniqueConflictError](err); !ok || conflict.RunID != next.RunID {
		f.t.Fatalf("key transfer conflict = %v", err)
	}
	last := f.request("generation-3", def2)
	f.finish(claim.Lease, store.Outcome{Kind: store.OutcomeContinued, Now: f.now, Next: &last})
	lastClaim := f.claim(last.RunID, defs(def2), f.now, store.ClaimAcquired)
	f.finish(lastClaim.Lease, store.Outcome{Kind: store.OutcomeCompleted, Now: f.now, Output: []byte("sensitive")})
	if run := f.find(last.RunID); !run.Purged || len(run.Input) != 0 || len(run.Output) != 0 {
		f.t.Fatalf("next generation did not inherit payload purging: %+v", run)
	}
}

func testTerminalRace(f *fixture) {
	id := store.RunID("terminal-race")
	f.create(f.request(id, def1))
	lease := f.claim(id, defs(def1), f.now, store.ClaimAcquired).Lease
	var cancelled bool
	var finishErr, cancelErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		cancelled, cancelErr = f.s.Cancel(f.ctx, store.CancelRequest{RunID: id, Now: f.now})
	})
	wg.Go(func() {
		_, finishErr = f.s.Finish(f.ctx, lease, store.Outcome{Kind: store.OutcomeCompleted, Now: f.now})
	})
	wg.Wait()
	f.check(cancelErr)
	record := f.find(id)
	if cancelled {
		if record.Status != store.StatusCancelled || !errors.Is(finishErr, store.ErrLeaseLost) {
			f.t.Fatalf("Cancel won but status = %s and Finish error = %v", record.Status, finishErr)
		}
	} else if record.Status != store.StatusCompleted || finishErr != nil {
		f.t.Fatalf("Finish won but status = %s and Finish error = %v", record.Status, finishErr)
	}

	failed := f.request("retry-race", def1)
	f.create(failed)
	f.finish(f.claim(failed.RunID, defs(def1), f.now, store.ClaimAcquired).Lease,
		store.Outcome{Kind: store.OutcomeFailed, Now: f.now.Add(-time.Minute)})
	var retried bool
	var removed int64
	var retryErr, pruneErr error
	wg.Go(func() {
		retried, retryErr = f.s.Retry(f.ctx, store.RetryRequest{RunID: failed.RunID, Now: f.now})
	})
	wg.Go(func() {
		removed, pruneErr = f.s.Prune(f.ctx, store.PruneRequest{Before: f.now.Add(time.Second), Limit: 1})
	})
	wg.Wait()
	f.check(retryErr)
	f.check(pruneErr)
	if removed > 1 || (!retried && removed != 1) {
		f.t.Fatalf("bounded Prune removed %d runs", removed)
	}
	remaining, found, err := f.s.Find(f.ctx, failed.RunID)
	f.check(err)
	if found != retried || (retried && remaining.Status != store.StatusPending) {
		f.t.Fatalf("Retry vs Prune = retried %v, remaining %+v", retried, remaining)
	}
	if err := f.s.Record(f.ctx, lease, f.entry("orphan", store.EntryComplete)); !errors.Is(err, store.ErrLeaseLost) {
		f.t.Fatalf("old lease write after terminal race = %v", err)
	}
}

func testQuery(f *fixture) {
	for _, id := range []store.RunID{"older", "newer"} {
		r := f.request(id, def2)
		r.Attributes = map[string]string{"tenant": "A"}
		f.create(r)
	}
	lease := f.claim("older", defs(def2), f.now, store.ClaimAcquired).Lease
	f.check(f.s.SetAttribute(f.ctx, lease, "state", "pending"))
	f.check(f.s.SetAttribute(f.ctx, lease, "state", "done"))
	entries := []store.Entry{f.entry("one", store.EntryComplete), f.entry("two", store.EntryComplete)}
	for _, entry := range entries {
		f.check(f.s.Record(f.ctx, lease, entry))
	}
	entries[0].Output = []byte("updated")
	f.check(f.s.Record(f.ctx, lease, entries[0]))

	filter := store.Filter{Definition: def2, Attributes: map[string]string{"tenant": "A"}, Limit: 1}
	page, err := f.s.List(f.ctx, filter)
	f.check(err)
	if len(page.Runs) != 1 || page.NextID != page.Runs[0].ID || page.Runs[0].Attributes["state"] != "done" {
		f.t.Fatalf("first List page = %+v", page)
	}
	filter.AfterID = page.NextID
	page, err = f.s.List(f.ctx, filter)
	f.check(err)
	if len(page.Runs) != 1 || page.Runs[0].ID != "newer" || page.NextID != "" {
		f.t.Fatalf("last List page = %+v", page)
	}
	filter.AfterID, filter.Attributes["tenant"] = "", "a"
	page, err = f.s.List(f.ctx, filter)
	f.check(err)
	if len(page.Runs) != 0 {
		f.t.Fatalf("attribute filter must match exactly: %+v", page)
	}
	journal, err := f.s.Journal(f.ctx, "older", store.PageRequest{Limit: 1})
	f.check(err)
	if len(journal.Entries) != 1 || journal.NextAfter == 0 || journal.Entries[0].Key.ID != "one" ||
		string(journal.Entries[0].Output) != "updated" {
		f.t.Fatalf("first Journal page = %+v", journal)
	}
	page2, err := f.s.Journal(f.ctx, "older", store.PageRequest{After: journal.NextAfter, Limit: 1})
	f.check(err)
	if !slices.EqualFunc(page2.Entries, entries[1:], func(a, b store.Entry) bool { return a.Key == b.Key }) || page2.NextAfter != 0 {
		f.t.Fatalf("last Journal page = %+v", page2)
	}
	rec := f.find("older")
	if !reflect.DeepEqual(rec.Attributes, map[string]string{"tenant": "A", "state": "done"}) {
		f.t.Fatalf("Find attributes = %#v", rec.Attributes)
	}
}

func (f *fixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) request(id store.RunID, def store.DefinitionKey) store.CreateRequest {
	return store.CreateRequest{RunID: id, Definition: def, Queue: "main", CodecID: "json.v1", CreatedAt: f.now, WakeAt: f.now}
}

func (f *fixture) create(r store.CreateRequest) {
	f.t.Helper()
	got, err := f.s.Create(f.ctx, r)
	f.check(err)
	if !got.Created || got.Run.ID != r.RunID {
		f.t.Fatalf("Create(%s) = %+v", r.RunID, got)
	}
}

func (f *fixture) find(id store.RunID) store.RunRecord {
	f.t.Helper()
	got, found, err := f.s.Find(f.ctx, id)
	f.check(err)
	if !found {
		f.t.Fatalf("Find(%s) missed", id)
	}
	return got
}

func (f *fixture) claim(id store.RunID, filter store.WorkerFilter, logical time.Time, state store.ClaimState) store.Claim {
	f.t.Helper()
	got, err := f.s.Claim(f.ctx, store.ClaimRequest{RunID: id, Filter: filter, LogicalNow: logical, TTL: time.Second})
	f.check(err)
	if got.State != state {
		f.t.Fatalf("Claim(%s) = %d, want %d", id, got.State, state)
	}
	return got
}

func defs(key store.DefinitionKey) store.WorkerFilter {
	return store.WorkerFilter{Definitions: []store.DefinitionKey{key}}
}

func (f *fixture) entry(name string, status store.EntryStatus) store.Entry {
	return store.Entry{Key: store.OperationKey{Kind: store.OperationStep, ID: name}, Status: status, StartedAt: f.now}
}

func (f *fixture) wait(id string, sequence uint64, deadline time.Time) store.WaitRequest {
	return store.WaitRequest{
		Key: store.OperationKey{Kind: store.OperationInbox, ID: id}, Reader: store.OperationKey{Kind: store.OperationInbox, ID: "inbox"},
		Token: "token", Sequence: sequence, Deadline: deadline, LogicalNow: f.now,
	}
}

func (f *fixture) waitResult(lease store.Lease, req store.WaitRequest, state store.WaitState) store.WaitResult {
	f.t.Helper()
	got, err := f.s.Wait(f.ctx, lease, req)
	f.check(err)
	if got.State != state {
		f.t.Fatalf("Wait(%s) = %d, want %d", req.Key, got.State, state)
	}
	return got
}

func (f *fixture) signal(id store.RunID, message, payload string, at time.Time, kind store.SignalKind, sequence uint64) store.SignalResult {
	f.t.Helper()
	got, err := f.s.Signal(f.ctx, store.SignalRequest{RunID: id, Token: "token", MessageID: message, Payload: []byte(payload), ReceivedAt: at})
	f.check(err)
	if got.Kind != kind || got.Sequence != sequence {
		f.t.Fatalf("Signal(%s, %s) = %+v, want kind %d, sequence %d", id, message, got, kind, sequence)
	}
	return got
}

func (f *fixture) finish(lease store.Lease, outcome store.Outcome) store.FinishResult {
	f.t.Helper()
	finished, err := f.s.Finish(f.ctx, lease, outcome)
	f.check(err)
	return finished
}
