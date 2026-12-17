package memory_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestStoreOwnsRunData(t *testing.T) {
	ctx := t.Context()
	s := memory.New()
	req := store.CreateRequest{
		RunID: "order", Definition: store.DefinitionKey{Name: "order", Version: 1},
		Queue: "main", CodecID: "json.v1", Input: []byte("123"),
		Metadata: map[string]string{"tenant": "a"}, Attributes: map[string]string{"stage": "new"},
	}
	if _, err := s.Create(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Input[0] = 'x'
	req.Metadata["tenant"] = "b"
	delete(req.Attributes, "stage")

	read := func() store.RunRecord {
		t.Helper()
		run, ok, err := s.Find(ctx, req.RunID)
		if err != nil || !ok {
			t.Fatalf("Find: found=%v err=%v", ok, err)
		}
		if string(run.Input) != "123" || run.Metadata["tenant"] != "a" || run.Attributes["stage"] != "new" {
			t.Fatalf("aliased run data: %+v", run)
		}
		return run
	}
	snapshot := read()
	snapshot.Input[0] = 'y'
	delete(snapshot.Metadata, "tenant")
	snapshot.Attributes["stage"] = "done"
	read()
}

func TestLeaseUsesSystemClock(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	s := memory.New(memory.WithSystemClock(func() time.Time { return now }))
	def := store.DefinitionKey{Name: "review", Version: 1}
	_, err := s.Create(ctx, store.CreateRequest{RunID: "r", Definition: def, Queue: "main", CodecID: "json.v1", CreatedAt: now, WakeAt: now})
	if err != nil {
		t.Fatal(err)
	}
	req := store.ClaimRequest{RunID: "r", Filter: store.WorkerFilter{Definitions: []store.DefinitionKey{def}}, LogicalNow: now, TTL: time.Second}
	var claims [2]store.Claim
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range claims {
		wg.Go(func() {
			<-start
			c, err := s.Claim(ctx, req)
			if err != nil {
				t.Errorf("Claim: %v", err)
			}
			claims[i] = c
		})
	}
	close(start)
	wg.Wait()
	winner, other := claims[0], claims[1]
	if other.State == store.ClaimAcquired {
		winner, other = other, winner
	}
	if winner.State != store.ClaimAcquired || other.State != store.ClaimHeld {
		t.Fatalf("concurrent claims: %v, %v", winner.State, other.State)
	}
	first := winner.Lease
	req.LogicalNow = now.Add(24 * time.Hour)
	if c, err := s.Claim(ctx, req); err != nil || c.State != store.ClaimHeld {
		t.Fatalf("logical clock advanced the lease: %+v, %v", c, err)
	}
	now = first.ExpiresAt
	c, err := s.Claim(ctx, req)
	if err != nil || c.State != store.ClaimAcquired {
		t.Fatalf("takeover at expiry: %+v, %v", c, err)
	}
	next := c.Lease
	if next.Epoch != first.Epoch+1 || next.Token == first.Token {
		t.Fatalf("takeover reused lease: %+v", next)
	}
	if _, err := s.Renew(ctx, first, time.Minute); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale renewal: %v", err)
	}
	done := store.Outcome{Kind: store.OutcomeCompleted, Now: now}
	if _, err := s.Finish(ctx, first, done); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale commit: %v", err)
	}
	if result, err := s.Finish(ctx, next, done); err != nil || result.Status != store.StatusCompleted {
		t.Fatalf("current owner could not commit: %+v, %v", result, err)
	}
}

func TestSignalReplayKeepsFirstPayloadAtDeadline(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	s := memory.New(memory.WithSystemClock(func() time.Time { return now }))
	def := store.DefinitionKey{Name: "review", Version: 1}
	_, err := s.Create(ctx, store.CreateRequest{RunID: "r", Definition: def, Queue: "main",
		CodecID: "json.v1", CreatedAt: now, Tokens: []string{"approval"}})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim(ctx, store.ClaimRequest{RunID: "r", Filter: store.WorkerFilter{Definitions: []store.DefinitionKey{def}}, LogicalNow: now, TTL: time.Minute})
	if err != nil || claim.State != store.ClaimAcquired {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	key := store.OperationKey{Kind: store.OperationWait, ID: "review"}
	wait := store.WaitRequest{Key: key, Reader: key, Token: "approval", Sequence: 1, LogicalNow: now, Deadline: now.Add(time.Second)}
	if got, err := s.Wait(ctx, claim.Lease, wait); err != nil || got.State != store.WaitPending {
		t.Fatalf("initial wait: %+v, %v", got, err)
	}
	msg := store.SignalRequest{RunID: "r", Token: wait.Token, MessageID: "one", ReceivedAt: wait.Deadline, Payload: []byte("yes")}
	for _, want := range []store.SignalKind{store.SignalStored, store.SignalDuplicate} {
		got, err := s.Signal(ctx, msg)
		if err != nil || got.Kind != want || got.Sequence != 1 {
			t.Fatalf("signal: %+v, %v; want %v at sequence 1", got, err, want)
		}
		msg.Payload[0] = 'x'
	}
	wait.LogicalNow = wait.Deadline.Add(time.Second)
	for range 2 {
		got, err := s.Wait(ctx, claim.Lease, wait)
		if err != nil || got.State != store.WaitReady || string(got.Entry.Output) != "yes" {
			t.Fatalf("replay: %+v, %v", got, err)
		}
		got.Entry.Output[0] = 'x'
	}
}
