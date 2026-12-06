package workflows_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestParallelReplayWithBranchesReordered(t *testing.T) {
	persistence := memory.New()
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "approval", Version: 1})
	token := workflows.Token[string]("approval")
	var reverse bool
	var calls atomic.Int32
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input string) (string, error) {
		var decision, expense string
		branches := []workflows.Branch{
			{Name: "approval", Handle: func(child *workflows.Run) error {
				value, err := child.WaitFor("decision", token)
				if err != nil {
					return err
				}
				decision = value
				return child.SetAttribute("decision", value)
			}},
			{Name: "expense", Handle: func(child *workflows.Run) error {
				value, err := child.Step("load", func(context.Context) (string, error) {
					calls.Add(1)
					return input, nil
				})
				if err != nil {
					return err
				}
				expense = value
				return child.SetAttribute("expense", value)
			}},
		}
		if reverse {
			slices.Reverse(branches)
		}
		if err := run.Parallel("checks", branches...); err != nil {
			return "", err
		}
		return expense + ":" + decision, nil
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, "trip", workflows.WithClaim(token))
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	if calls.Load() != 1 {
		t.Fatalf("other parallel branch executions = %d", calls.Load())
	}
	reverse = true
	req := workflows.Signal[string]{RunID: handle.ID(), Token: token, MessageID: "callback", Value: "approved"}
	res, err := client.Signal(t.Context(), req)
	check(t, err)
	if res.Kind != workflows.SignalStored || !res.Ready {
		t.Fatalf("Signal = %+v", res)
	}
	req.Value = "unexpected duplicate"
	res, err = client.Signal(t.Context(), req)
	check(t, err)
	if res.Kind != workflows.SignalDuplicate {
		t.Fatalf("duplicate Signal = %+v", res)
	}
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	result, err := handle.Result(t.Context())
	check(t, err)
	record, found, err := client.Find(t.Context(), handle.ID())
	check(t, err)
	if result != "trip:approved" || calls.Load() != 1 || !found || record.Attributes["expense"] != "trip" ||
		record.Attributes["decision"] != "approved" {
		t.Fatalf("replayed result = %q, calls = %d, attributes = %v", result, calls.Load(), record.Attributes)
	}
}

func TestWaitForSharesFIFOAcrossSequentialScopes(t *testing.T) {
	persistence := memory.New()
	token := workflows.Token[string]("sequential")
	ref := workflows.NewRef[struct{}, string](workflows.DefinitionKey{Name: "sequential-token", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) (string, error) {
		var first string
		err := run.Parallel("group", workflows.Branch{Name: "read", Handle: func(child *workflows.Run) error {
			value, err := child.WaitFor("message", token)
			first = value
			return err
		}})
		if err != nil {
			return "", err
		}
		second, err := run.WaitFor("message", token)
		return first + "/" + second, err
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, struct{}{}, workflows.WithClaim(token))
	for _, msg := range []string{"first", "second"} {
		_, err := client.Signal(t.Context(), workflows.Signal[string]{
			RunID: handle.ID(), Token: token, MessageID: msg, Value: msg,
		})
		check(t, err)
	}
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	value, err := handle.Result(t.Context())
	check(t, err)
	if value != "first/second" {
		t.Fatalf("sequential wait result = %q", value)
	}
}

func TestScopedStepsKeepSeparateIdentitiesOnReplay(t *testing.T) {
	persistence := memory.New()
	registry := workflows.NewRegistry()
	ref := workflows.NewRef[struct{}, []string](workflows.DefinitionKey{Name: "scoped-steps", Version: 1})
	token := workflows.Token[string]("release")
	var calls int
	prepare := func(run *workflows.Run) (string, error) {
		return run.Step("prepare", func(ctx context.Context) (string, error) {
			calls++
			attempt, ok := workflows.CurrentAttempt(ctx)
			if !ok {
				return "", errors.New("missing step attempt")
			}
			return attempt.IdempotencyKey, nil
		})
	}
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) ([]string, error) {
		var keys []string
		for _, scope := range []*workflows.Run{run.Scope("a/b"), run.Scope("a").Scope("b")} {
			key, err := prepare(scope)
			if err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		_, err := run.Scope("gate").WaitFor("release", token)
		if workflows.IsSuspended(err) {
			// Even if the caller drops the suspension, this branch must stay paused.
			return nil, run.SetAttribute("past_gate", "yes")
		}
		return keys, err
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, struct{}{})
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	info, found, err := client.Find(t.Context(), handle.ID())
	check(t, err)
	if !found || info.Attributes["past_gate"] != "" {
		t.Fatalf("side effect after nested suspension: %+v", info)
	}
	_, err = client.Signal(t.Context(), workflows.Signal[string]{RunID: handle.ID(), Token: token, MessageID: "go"})
	check(t, err)
	// Resume with the function adapter. Both scopes must use their existing journal entries.
	adapted := workflows.Step("prepare", func(context.Context, struct{}) (string, error) {
		return "", errors.New("completed step executed again")
	})
	prepare = func(run *workflows.Run) (string, error) { return adapted(run, struct{}{}) }
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	keys, err := handle.Result(t.Context())
	check(t, err)
	if calls != 2 || len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Fatalf("scoped attempts = %v, business calls = %d", keys, calls)
	}
}

func TestParallelRejectsSharingTokenAcrossNestedBranches(t *testing.T) {
	persistence := memory.New()
	token := workflows.Token[string]("contested")
	ref := workflows.NewRef[struct{}, struct{}](workflows.DefinitionKey{Name: "contested-token", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) (struct{}, error) {
		read := func(branch *workflows.Run) error {
			_, err := branch.Scope("receive").Inbox("messages", token).Next("read")
			return err
		}
		err := run.Parallel("outer",
			workflows.Branch{Name: "nested", Handle: func(child *workflows.Run) error {
				return child.Parallel("inner", workflows.Branch{Name: "read", Handle: read})
			}},
			workflows.Branch{Name: "direct", Handle: read},
		)
		return struct{}{}, err
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, struct{}{}, workflows.WithClaim(token))
	for _, msg := range []string{"one", "two"} {
		_, err := client.Signal(t.Context(), workflows.Signal[string]{
			RunID: handle.ID(), Token: token, MessageID: msg, Value: msg,
		})
		check(t, err)
	}
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	_, err := handle.Result(t.Context())
	if !errors.Is(err, workflows.ErrRunFailed) || !strings.Contains(err.Error(), workflows.ErrReplay.Error()) {
		t.Fatalf("parallel token sharing error = %v", err)
	}
}

func TestParallelBusinessFailureTakesPrecedence(t *testing.T) {
	persistence := memory.New()
	registry := workflows.NewRegistry()
	ref := workflows.NewRef[struct{}, struct{}](workflows.DefinitionKey{Name: "mixed", Version: 1})
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) (struct{}, error) {
		err := run.Parallel("join",
			workflows.Branch{Name: "waiting", Handle: func(branch *workflows.Run) error {
				return errors.Join(branch.Sleep("long sleep", time.Hour), errors.New("rejected"))
			}},
			workflows.Branch{Name: "complete", Handle: func(branch *workflows.Run) error {
				return branch.SetAttribute("finished", "true")
			}},
		)
		return struct{}{}, err
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, struct{}{})
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	_, err := handle.Result(t.Context())
	var failure *workflows.RunError
	if !errors.As(err, &failure) || !errors.Is(err, workflows.ErrRunFailed) || !strings.Contains(failure.Message, "rejected") {
		t.Fatalf("failure = %v", err)
	}
	run, _, err := client.Find(t.Context(), handle.ID())
	check(t, err)
	if run.Attributes["finished"] != "true" {
		t.Fatal("parallel completion was discarded")
	}
}

func TestInboxTimeoutLeavesLateMessageAtTheSameSequence(t *testing.T) {
	persistence := memory.New()
	logical := testClock{base: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
	token := workflows.Token[string]("late")
	ref := workflows.NewRef[struct{}, string](workflows.DefinitionKey{Name: "late-inbox", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) (string, error) {
		inbox := run.Inbox("messages", token)
		if _, err := inbox.Next("timed", workflows.WithWaitTimeout(time.Second)); !errors.Is(err, workflows.ErrWaitTimeout) {
			if err == nil {
				return "", errors.New("late message satisfied the first wait")
			}
			return "", err
		}
		value, err := run.Inbox("fallback", token).Next("after-timeout")
		if err != nil {
			return "", err
		}
		final, err := run.WaitFor("last", token)
		return value + "/" + final, err
	}))
	client := newClient(t, persistence, workflows.WithClock(logical.now))
	worker := newWorker(t, persistence, registry, workflows.WithClock(logical.now))
	handle := start(t, client, ref, struct{}{}, workflows.WithClaim(token))
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	logical.move(2 * time.Second)
	delivered, err := client.Signal(t.Context(), workflows.Signal[string]{
		RunID: handle.ID(), Token: token, MessageID: "arrived-late", Value: "received",
	})
	check(t, err)
	if delivered.Kind != workflows.SignalStored || delivered.Ready {
		t.Fatalf("late Signal = %+v", delivered)
	}
	res, err := worker.Advance(t.Context(), handle.ID())
	check(t, err)
	if res.State != workflows.AdvanceApplied || res.Status != workflows.StatusWaiting {
		_, err = handle.Result(t.Context())
		t.Fatalf("Advance after timeout = %+v, result error = %v", res, err)
	}
	delivered, err = client.Signal(t.Context(), workflows.Signal[string]{
		RunID: handle.ID(), Token: token, MessageID: "next", Value: "finished",
	})
	check(t, err)
	if delivered.Kind != workflows.SignalStored || !delivered.Ready || delivered.Sequence != 2 {
		t.Fatalf("next Signal = %+v", delivered)
	}
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	result, err := handle.Result(t.Context())
	check(t, err)
	if result != "received/finished" {
		t.Fatalf("Inbox received %q after timeout", result)
	}
}

func TestInboxUsesEarlierOfPerReadTimeoutAndSharedDeadline(t *testing.T) {
	logical := testClock{base: time.Date(2026, 12, 4, 10, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))}
	persistence := memory.New()
	registry := workflows.NewRegistry()
	ref := workflows.NewRef[struct{}, []string](workflows.DefinitionKey{Name: "window", Version: 1})
	token := workflows.Token[string]("receipts")
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) ([]string, error) {
		inbox := run.Inbox("receipts", token)
		cutoff := workflows.WithWaitDeadline(run.CreatedAt().Add(10 * time.Hour))
		var values []string
		for i := 0; ; i++ {
			value, err := inbox.Next(fmt.Sprint(i), cutoff, workflows.WithWaitTimeout(6*time.Hour))
			if errors.Is(err, workflows.ErrWaitTimeout) {
				return values, nil
			}
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
	}))
	client := newClient(t, persistence, workflows.WithClock(logical.now))
	handle := start(t, client, ref, struct{}{}, workflows.WithDelay(2*time.Hour))
	worker := func() *workflows.Worker { return newWorker(t, persistence, registry, workflows.WithClock(logical.now)) }
	checkDeadline := func(afterCreation time.Duration) {
		t.Helper()
		result, err := worker().Advance(t.Context(), handle.ID())
		check(t, err)
		if result.Status != workflows.StatusWaiting || !result.WakeAt.Equal(logical.base.Add(afterCreation)) {
			t.Fatalf("Advance = %+v, want deadline %v", result, logical.base.Add(afterCreation))
		}
	}
	send := func(value string) {
		t.Helper()
		sent, err := client.Signal(t.Context(), workflows.Signal[string]{
			RunID: handle.ID(), Token: token, MessageID: value, Value: value,
		})
		check(t, err)
		if sent.Kind != workflows.SignalStored {
			t.Fatalf("Signal(%q) = %+v", value, sent)
		}
	}
	logical.move(2 * time.Hour)
	checkDeadline(8 * time.Hour)
	logical.move(4 * time.Hour)
	send("first")
	checkDeadline(10 * time.Hour)
	logical.move(4 * time.Hour)
	send("at cutoff")
	logical.move(time.Nanosecond)
	send("late")
	advance(t, worker(), handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	values, err := handle.Result(t.Context())
	check(t, err)
	if !slices.Equal(values, []string{"first", "at cutoff"}) {
		t.Fatalf("values in the window = %q", values)
	}
}

func TestDeclaringSameInboxTwiceFailsReplay(t *testing.T) {
	persistence := memory.New()
	token := workflows.Token[string]("one-token")
	ref := workflows.NewRef[struct{}, string](workflows.DefinitionKey{Name: "duplicated-inbox", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, _ struct{}) (string, error) {
		if _, err := run.Inbox("messages", token).Next("first"); err != nil {
			return "", err
		}
		return run.Inbox("messages", token).Next("second")
	}))
	client := newClient(t, persistence)
	handle := start(t, client, ref, struct{}{}, workflows.WithClaim(token))
	_, err := client.Signal(t.Context(), workflows.Signal[string]{RunID: handle.ID(), Token: token, MessageID: "one", Value: "message"})
	check(t, err)
	advance(t, newWorker(t, persistence, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	_, err = handle.Result(t.Context())
	if !errors.Is(err, workflows.ErrRunFailed) || !strings.Contains(err.Error(), workflows.ErrReplay.Error()) {
		t.Fatalf("second declaration error = %v", err)
	}
}

func TestBackoffAndStableAttemptKey(t *testing.T) {
	persistence := memory.New()
	logical := testClock{base: time.Date(2026, 12, 4, 10, 0, 0, 1, time.UTC)}
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "retry.example", Version: 1})
	var attempts []workflows.Attempt
	request := func(ctx context.Context, input string) (string, error) {
		attempt, ok := workflows.CurrentAttempt(ctx)
		if !ok {
			return "", errors.New("missing attempt context")
		}
		attempts = append(attempts, attempt)
		switch attempt.Number {
		case 1:
			return "", errors.New("soft failure")
		case 2:
			<-ctx.Done()
			return "", ctx.Err()
		default:
			return input, nil
		}
	}
	handler := workflows.Step("request", request, workflows.WithStepRetry(workflows.RetryPolicy{
		MaxAttempts: 3, Backoff: func(attempt int) time.Duration { return time.Duration(attempt) * time.Second },
	}), workflows.WithStepTimeout(150*time.Millisecond))
	client := newClient(t, persistence, workflows.WithClock(logical.now))
	worker, err := client.NewWorker(ref.Bind(handler))
	check(t, err)
	handle := start(t, client, ref, "ok", workflows.WithDelay(time.Second))
	advance(t, worker, handle.ID(), workflows.AdvanceNotDue, "")
	logical.move(time.Second)
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	advance(t, worker, handle.ID(), workflows.AdvanceNotDue, "")
	logical.move(time.Second)
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
	logical.move(time.Second)
	advance(t, worker, handle.ID(), workflows.AdvanceNotDue, "")
	logical.move(time.Second)
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	result, err := handle.Result(t.Context())
	check(t, err)
	if result != "ok" || len(attempts) != 3 {
		t.Fatalf("result = %q, attempts = %+v", result, attempts)
	}
	for i, attempt := range attempts {
		if attempt.Number != i+1 || attempt.RunID != handle.ID() ||
			attempt.Step.ID != "request" || attempt.IdempotencyKey == "" || attempt.IdempotencyKey != attempts[0].IdempotencyKey {
			t.Fatalf("attempt %d = %+v", i, attempt)
		}
	}
}

func TestStoreFailureReplaysWithoutExhaustingStepAttempts(t *testing.T) {
	logical := testClock{base: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
	persistence := &recordFault{Store: memory.New()}
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "storage-fault", Version: 1})
	var attempts []workflows.Attempt
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input string) (string, error) {
		return run.Step("side-effect", func(ctx context.Context) (string, error) {
			attempt, _ := workflows.CurrentAttempt(ctx)
			attempts = append(attempts, attempt)
			return input, nil
		}, workflows.WithStepRetry(workflows.RetryPolicy{MaxAttempts: 1}))
	}))
	client := newClient(t, persistence, workflows.WithClock(logical.now))
	worker := newWorker(t, persistence, registry, workflows.WithClock(logical.now))
	handle := start(t, client, ref, "data")
	first, err := worker.Advance(t.Context(), handle.ID())
	if first.Status != workflows.StatusWaiting || !errors.Is(err, injectedRecordError) {
		t.Fatalf("recoverable storage error = %+v, %v", first, err)
	}
	advance(t, worker, handle.ID(), workflows.AdvanceNotDue, "")
	logical.move(time.Second)
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	if len(attempts) != 2 || attempts[0] != attempts[1] || attempts[0].Number != 1 {
		t.Fatalf("uncommitted attempt was counted: %+v", attempts)
	}
}

var injectedRecordError = errors.New("journal unavailable")

type recordFault struct {
	*memory.Store
	calls atomic.Int32
}

func (s *recordFault) Record(ctx context.Context, lease store.Lease, entry store.Entry) error {
	if s.calls.Add(1) == 1 {
		return injectedRecordError
	}
	return s.Store.Record(ctx, lease, entry)
}

func TestContinueAcrossTypedVersions(t *testing.T) {
	persistence := memory.New()
	logical := testClock{base: time.Now()}
	old := workflows.NewRef[int, int](workflows.DefinitionKey{Name: "continuing", Version: 1})
	next := workflows.NewRef[string, string](workflows.DefinitionKey{Name: old.Key().Name, Version: 2})
	token := workflows.Token[string]("next-generation-approval")
	registry := workflows.NewRegistry()
	check(t, registry.Register(old, func(run *workflows.Run, input int) (int, error) {
		return 0, run.ContinueAsNew(next, fmt.Sprintf("%d", input+1), workflows.WithQueue("next"),
			workflows.WithDelay(time.Minute), workflows.WithClaim(token),
			workflows.WithAttributes(map[string]string{"stage": "follow-up"}))
	}))
	firstWorker := newWorker(t, persistence, registry, workflows.WithClock(logical.now))
	check(t, registry.Register(next, func(run *workflows.Run, input string) (string, error) {
		decision, err := run.WaitFor("decision", token)
		return "next:" + input + ":" + decision, err
	}))
	secondWorker := newWorker(t, persistence, registry, workflows.WithClock(logical.now), workflows.WithQueues("next"))
	definitions := firstWorker.RegisteredDefinitions()
	if !slices.Equal(definitions, []workflows.DefinitionKey{old.Key()}) ||
		!slices.Equal(secondWorker.RegisteredDefinitions(), []workflows.DefinitionKey{old.Key(), next.Key()}) {
		t.Fatalf("unexpected registered versions: %v, %v", definitions, secondWorker.RegisteredDefinitions())
	}
	definitions[0] = next.Key()
	client := newClient(t, persistence, workflows.WithClock(logical.now))
	started, err := client.StartOnce(t.Context(), old, workflows.UniqueKey{Value: "customer"}, 41,
		workflows.WithAttributes(map[string]string{"tenant": "gala", "stage": "initial"}))
	check(t, err)
	advance(t, firstWorker, started.Run.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	_, err = started.Run.Result(t.Context())
	var continued *workflows.ContinuedError
	if !errors.As(err, &continued) || continued.NextRunID == "" {
		t.Fatalf("old handle after continuation = %v", err)
	}
	advance(t, firstWorker, continued.NextRunID, workflows.AdvanceUnsupported, "")
	run, found, err := client.Find(t.Context(), continued.NextRunID)
	check(t, err)
	if !found || run.Attributes["tenant"] != "gala" || run.Attributes["stage"] != "follow-up" {
		t.Fatalf("next generation attributes: %+v", run)
	}
	delivered, err := client.Signal(t.Context(), workflows.Signal[string]{
		RunID: continued.NextRunID, Token: token, MessageID: "callback", Value: "approved",
	})
	check(t, err)
	if delivered.Kind != workflows.SignalStored {
		t.Fatalf("preclaimed next generation token: %+v", delivered)
	}
	advance(t, secondWorker, continued.NextRunID, workflows.AdvanceNotDue, "")
	logical.move(time.Minute)
	advance(t, secondWorker, continued.NextRunID, workflows.AdvanceApplied, workflows.StatusCompleted)
	result, err := client.Attach(next, continued.NextRunID).Result(t.Context())
	check(t, err)
	if result != "next:42:approved" {
		t.Fatalf("new handle result = %q", result)
	}
	_, err = client.Attach(old, continued.NextRunID).Result(t.Context())
	if !errors.Is(err, workflows.ErrDefinition) {
		t.Fatalf("typed Attach accepted the wrong version: %v", err)
	}
}

func TestContinueAsNewCanEnablePayloadPurging(t *testing.T) {
	persistence := memory.New()
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "next-purge", Version: 1})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input string) (string, error) {
		if input == "first" {
			return "", run.ContinueAsNew(ref, "sensitive", workflows.WithPurgeData())
		}
		return input, nil
	}))
	client := newClient(t, persistence)
	worker := newWorker(t, persistence, registry)
	handle := start(t, client, ref, "first")
	advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	prior, found, err := persistence.Find(t.Context(), handle.ID())
	check(t, err)
	if !found || prior.Purged || len(prior.Input) == 0 || prior.ContinuedTo == "" {
		t.Fatalf("original generation = %+v", prior)
	}
	advance(t, worker, prior.ContinuedTo, workflows.AdvanceApplied, workflows.StatusCompleted)
	_, err = client.Attach(ref, prior.ContinuedTo).Result(t.Context())
	if !errors.Is(err, workflows.ErrPurged) {
		t.Fatalf("next result error = %v, want ErrPurged", err)
	}
	next, found, err := persistence.Find(t.Context(), prior.ContinuedTo)
	check(t, err)
	if !found || len(next.Input) != 0 || len(next.Output) != 0 {
		t.Fatalf("next generation retained payloads: %+v", next)
	}
}

func TestLostLeaseCancelsStepAndAllowsTakeover(t *testing.T) {
	system := testClock{base: time.Now()}
	persistence := &lostRenewal{Store: memory.New(memory.WithSystemClock(system.now))}
	ref := workflows.NewRef[bool, bool](workflows.DefinitionKey{Name: "lease", Version: 1})
	causes := make(chan error, 1)
	var calls atomic.Int32
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input bool) (bool, error) {
		return run.Step("work", func(ctx context.Context) (bool, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				causes <- context.Cause(ctx)
				return false, ctx.Err()
			}
			return input, nil
		})
	}))
	old := newWorker(t, persistence, registry, workflows.WithLeaseTTL(300*time.Millisecond), workflows.WithConcurrency(1))
	client := newClient(t, persistence)
	handle := start(t, client, ref, true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	res, err := old.Advance(ctx, handle.ID())
	check(t, err)
	if res.State != workflows.AdvanceLeaseLost || !errors.Is(receive(t, causes), store.ErrLeaseLost) {
		t.Fatalf("Advance after renewal lost = %+v", res)
	}
	journal, err := client.Journal(t.Context(), handle.ID(), workflows.PageRequest{})
	check(t, err)
	if len(journal.Entries) != 0 {
		t.Fatalf("expired worker recorded data: %+v", journal)
	}
	system.move(time.Second)
	advance(t, newWorker(t, persistence.Store, registry), handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
}

type lostRenewal struct{ *memory.Store }

func (*lostRenewal) Renew(context.Context, store.Lease, time.Duration) (store.Lease, error) {
	return store.Lease{}, store.ErrLeaseLost
}

func TestManualAdvanceAndScannerShareConcurrency(t *testing.T) {
	persistence := &observedScan{Store: memory.New(), scanned: make(chan struct{})}
	ref := workflows.NewRef[int, int](workflows.DefinitionKey{Name: "budget", Version: 1})
	started := make(chan int, 2)
	release := make(chan struct{})
	registry := workflows.NewRegistry()
	check(t, registry.Register(ref, func(run *workflows.Run, input int) (int, error) {
		started <- input
		select {
		case <-release:
			return input, nil
		case <-run.Context().Done():
			return 0, run.Context().Err()
		}
	}))
	client := newClient(t, persistence)
	worker := newWorker(t, persistence, registry, workflows.WithConcurrency(1), workflows.WithSweepInterval(time.Millisecond))
	first := start(t, client, ref, 1)
	second := start(t, client, ref, 2)
	manual, scan := make(chan error, 1), make(chan error, 1)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() {
		_, err := worker.Advance(ctx, first.ID())
		manual <- err
	}()
	if got := receive(t, started); got != 1 {
		t.Fatalf("manual wakeup started %d", got)
	}
	go func() { scan <- worker.Run(ctx) }()
	receive(t, persistence.scanned)
	select {
	case got := <-started:
		t.Fatalf("scan exceeded Worker concurrency by starting %d", got)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	check(t, receive(t, manual))
	if got := receive(t, started); got != 2 {
		t.Fatalf("scan started %d", got)
	}
	deadline := time.After(2 * time.Second)
	for {
		result, err := second.Result(t.Context())
		if result == 2 && err == nil {
			break
		}
		if !errors.Is(err, workflows.ErrNotReady) {
			t.Fatalf("scan execution = %d, %v", result, err)
		}
		select {
		case <-deadline:
			t.Fatal("scanner did not finish run")
		case <-time.After(time.Millisecond):
		}
	}
	stop()
	if err := receive(t, scan); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run shutdown = %v", err)
	}
}

type observedScan struct {
	*memory.Store
	once    sync.Once
	scanned chan struct{}
}

func (s *observedScan) Due(ctx context.Context, req store.DueRequest) ([]store.DueRun, error) {
	due, err := s.Store.Due(ctx, req)
	s.once.Do(func() { close(s.scanned) })
	return due, err
}

type testClock struct {
	base    time.Time
	elapsed atomic.Int64
}

func (c *testClock) now() time.Time       { return c.base.Add(time.Duration(c.elapsed.Load())) }
func (c *testClock) move(d time.Duration) { c.elapsed.Add(int64(d)) }

func start[In, Out any](t *testing.T, client *workflows.Client, ref workflows.Ref[In, Out], input In,
	opts ...workflows.StartOption,
) workflows.Handle[Out] {
	t.Helper()
	handle, err := client.Start(t.Context(), ref, input, opts...)
	check(t, err)
	return handle
}

func newClient(t *testing.T, s store.ClientStore, opts ...workflows.ClientOption) *workflows.Client {
	t.Helper()
	client, err := workflows.NewClient(s, opts...)
	check(t, err)
	return client
}

func newWorker(t *testing.T, s store.WorkerStore, registry *workflows.Registry, opts ...workflows.WorkerOption) *workflows.Worker {
	t.Helper()
	worker, err := workflows.NewWorker(s, registry, opts...)
	check(t, err)
	return worker
}

func advance(t *testing.T, worker *workflows.Worker, id workflows.RunID, state workflows.AdvanceState, status workflows.Status) {
	t.Helper()
	res, err := worker.Advance(t.Context(), id)
	check(t, err)
	if res.State != state || res.Status != status {
		t.Fatalf("Advance %s = %+v, want state %d status %q", id, res, state, status)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out awaiting workflow execution")
	}
	var zero T
	return zero
}

func TestContinueAsNewTokenConflictFailsRun(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	client := newClient(t, mem)

	holderRef := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "holder", Version: 1})
	contRef := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "continuer", Version: 1})
	token := workflows.Token[string]("shared-token")

	var failedCalled atomic.Bool
	worker, err := client.NewWorker(func(r *workflows.Registry) error {
		if err := r.Register(holderRef, func(run *workflows.Run, _ string) (string, error) {
			return run.WaitFor("wait", token)
		}); err != nil {
			return err
		}
		return r.Register(contRef, func(run *workflows.Run, in string) (string, error) {
			return "", run.ContinueAsNew(contRef, in+"-next", workflows.WithClaim(token))
		}, workflows.WithOnFailed(func(_ context.Context, _ string, cause error) error {
			var owned *store.TokenOwnedError
			if errors.As(cause, &owned) {
				failedCalled.Store(true)
			}
			return nil
		}))
	})
	check(t, err)

	holder := start(t, client, holderRef, "hold", workflows.WithClaim(token))
	advance(t, worker, holder.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)

	cont := start(t, client, contRef, "gen1")
	advance(t, worker, cont.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	if !failedCalled.Load() {
		t.Fatal("expected WithOnFailed callback to receive TokenOwnedError")
	}

	info, found, err := client.Find(ctx, cont.ID())
	check(t, err)
	if !found || info.Status != workflows.StatusFailed {
		t.Fatalf("continuer info = (%+v, %v), want failed", info, found)
	}
}

func TestContinueAsNewRejectedInParallelBranch(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	client := newClient(t, mem)

	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "parallel-cont", Version: 1})
	worker, err := client.NewWorker(ref.Bind(func(run *workflows.Run, in string) (string, error) {
		err := run.Parallel("group",
			workflows.Branch{
				Name:   "sleeper",
				Handle: func(b *workflows.Run) error { return b.Sleep("wait", time.Hour) },
			},
			workflows.Branch{
				Name:   "continuer",
				Handle: func(b *workflows.Run) error { return b.ContinueAsNew(ref, in+"-next") },
			},
		)
		return "done", err
	}))
	check(t, err)

	h := start(t, client, ref, "v1")
	advance(t, worker, h.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	_, err = h.Result(ctx)
	if err == nil || !strings.Contains(err.Error(), "parallel") {
		t.Fatalf("result error = %v, want parallel continuation replay error", err)
	}
}

type rotatingLeaseStore struct {
	*memory.Store
	mu     sync.Mutex
	epochs map[store.RunID]uint64
}

func (s *rotatingLeaseStore) Claim(ctx context.Context, req store.ClaimRequest) (store.Claim, error) {
	claim, err := s.Store.Claim(ctx, req)
	if err != nil || claim.State != store.ClaimAcquired {
		return claim, err
	}
	s.mu.Lock()
	if s.epochs == nil {
		s.epochs = make(map[store.RunID]uint64)
	}
	s.epochs[claim.Lease.RunID] = claim.Lease.Epoch
	s.mu.Unlock()
	return claim, nil
}

func (s *rotatingLeaseStore) Renew(ctx context.Context, lease store.Lease, ttl time.Duration) (store.Lease, error) {
	s.mu.Lock()
	expected := s.epochs[lease.RunID]
	s.mu.Unlock()
	if lease.Epoch != expected {
		return store.Lease{}, store.ErrLeaseLost
	}
	base := lease
	base.Epoch = 1
	renewed, err := s.Store.Renew(ctx, base, ttl)
	if err != nil {
		return store.Lease{}, err
	}
	s.mu.Lock()
	s.epochs[lease.RunID] = expected + 1
	renewed.Epoch = s.epochs[lease.RunID]
	s.mu.Unlock()
	return renewed, nil
}

func (s *rotatingLeaseStore) checkAndNormalize(lease store.Lease) (store.Lease, error) {
	s.mu.Lock()
	expected := s.epochs[lease.RunID]
	s.mu.Unlock()
	if lease.Epoch != expected {
		return store.Lease{}, store.ErrLeaseLost
	}
	lease.Epoch = 1
	return lease, nil
}

func (s *rotatingLeaseStore) Record(ctx context.Context, lease store.Lease, entry store.Entry) error {
	norm, err := s.checkAndNormalize(lease)
	if err != nil {
		return err
	}
	return s.Store.Record(ctx, norm, entry)
}

func (s *rotatingLeaseStore) Finish(ctx context.Context, lease store.Lease, outcome store.Outcome) (store.FinishResult, error) {
	norm, err := s.checkAndNormalize(lease)
	if err != nil {
		return store.FinishResult{}, err
	}
	return s.Store.Finish(ctx, norm, outcome)
}

func TestHeartbeatPropagatesRenewedLease(t *testing.T) {
	ctx := t.Context()
	rs := &rotatingLeaseStore{Store: memory.New()}
	client := newClient(t, rs)

	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "long-step", Version: 1})
	worker, err := client.NewWorker(ref.Bind(func(run *workflows.Run, in string) (string, error) {
		return run.Step("slow", func(context.Context) (string, error) {
			time.Sleep(45 * time.Millisecond)
			return in + "-ok", nil
		})
	}), workflows.WithLeaseTTL(60*time.Millisecond))
	check(t, err)

	h := start(t, client, ref, "hello")
	advance(t, worker, h.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
	out, err := h.Result(ctx)
	check(t, err)
	if out != "hello-ok" {
		t.Fatalf("result = %q, want hello-ok", out)
	}
}

func TestRunAndStepMiddlewareObservePanics(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	client := newClient(t, mem)

	var runSawErr, stepSawErr error
	ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "panicker", Version: 1})
	worker, err := client.NewWorker(
		ref.Bind(func(run *workflows.Run, mode string) (string, error) {
			if mode == "run" {
				panic("boom-run")
			}
			return run.Step("panic-step", func(context.Context) (string, error) {
				panic("boom-step")
			}, workflows.WithMaxTries(1))
		}),
		workflows.WithRunMiddleware(func(next workflows.RunFunc) workflows.RunFunc {
			return func(ctx context.Context, rec workflows.RunRecord) ([]byte, error) {
				out, err := next(ctx, rec)
				runSawErr = err
				return out, err
			}
		}),
		workflows.WithStepMiddleware(func(next workflows.StepFunc) workflows.StepFunc {
			return func(ctx context.Context, info workflows.StepInfo) (any, error) {
				val, err := next(ctx, info)
				stepSawErr = err
				return val, err
			}
		}),
	)
	check(t, err)

	h1 := start(t, client, ref, "run")
	advance(t, worker, h1.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	if runSawErr == nil || !strings.Contains(runSawErr.Error(), "boom-run") {
		t.Fatalf("run middleware saw err = %v, want boom-run", runSawErr)
	}

	h2 := start(t, client, ref, "step")
	advance(t, worker, h2.ID(), workflows.AdvanceApplied, workflows.StatusFailed)
	if stepSawErr == nil || !strings.Contains(stepSawErr.Error(), "boom-step") {
		t.Fatalf("step middleware saw err = %v, want boom-step", stepSawErr)
	}
	_ = ctx
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
