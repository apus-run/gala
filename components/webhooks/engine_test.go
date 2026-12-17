package webhooks_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
	"github.com/apus-run/gala/components/webhooks/provider/memory"
	"github.com/apus-run/gala/pkg/scope"
)

type sendFunc func(context.Context, *w.Delivery) w.Attempt

func (fn sendFunc) Send(ctx context.Context, d *w.Delivery) w.Attempt { return fn(ctx, d) }

func engineStore(t *testing.T, tenants ...string) *memory.Store {
	t.Helper()
	s := memory.New(w.StoreConfig{Ordered: true})
	for _, tenant := range tenants {
		err := s.PutEndpoint(t.Context(), w.Subscription{Tenant: tenant, Endpoint: w.Endpoint{ID: "ep-" + tenant, URL: "https://example.org", Scheme: w.SchemeV1}})
		if err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func publish(t *testing.T, s *memory.Store, tenant, id string) string {
	t.Helper()
	e := w.Event{Tenant: tenant, ID: id, Payload: []byte(id)}
	if err := s.Publish(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	ids, err := s.DeliveryIDs(t.Context(), e.Key())
	if err != nil || len(ids) != 1 {
		t.Fatalf("publish %s: ids=%v err=%v", id, ids, err)
	}
	return ids[0]
}

func newEngine(t *testing.T, s w.Store, send sendFunc, c w.EngineConfig) *w.Engine {
	t.Helper()
	e, err := w.NewEngine(s, send, c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRunOnceRetryAndOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a", "b")
		first := publish(t, s, "a", "first")
		second := publish(t, s, "a", "second")
		other := publish(t, s, "b", "other")
		send := func(_ context.Context, d *w.Delivery) w.Attempt {
			if d.ID == first && d.Attempts == 0 {
				return w.Attempt{StatusCode: 429, RetryAfter: time.Minute}
			}
			return w.Attempt{StatusCode: 204}
		}
		run := func() {
			// Recreate the engine to rule out relying on local retry timers.
			if err := newEngine(t, s, send, w.EngineConfig{MaxDelay: 5 * time.Second}).RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		expect := func(tenant, id string, n int, action w.Action) {
			t.Helper()
			log, err := s.History(t.Context(), tenant, id)
			if err != nil || len(log) != n || n > 0 && log[n-1].Outcome.Action != action {
				t.Fatalf("history: %v %v", log, err)
			}
		}
		run()
		expect("a", first, 1, w.Retry)
		expect("b", other, 1, w.Succeed)
		time.Sleep(5*time.Second - time.Nanosecond)
		run()
		expect("a", first, 1, w.Retry)
		expect("a", second, 0, w.InvalidAction)
		time.Sleep(time.Nanosecond)
		run()
		expect("a", first, 2, w.Succeed)
		run()
		expect("a", second, 1, w.Succeed)
	})
}

type wakeup struct {
	h      w.Handler
	drop   bool
	pushes atomic.Int32
}

func (p *wakeup) Subscribe(h w.Handler) error {
	if p.h != nil {
		return w.ErrAlreadySubscribed
	}
	p.h = h
	return nil
}

func (p *wakeup) Push(ctx context.Context, id string, _ time.Time) error {
	p.pushes.Add(1)
	if !p.drop {
		p.h(ctx, id)
	}
	return nil
}

func TestBackpressureAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a", "b", "c")
		p := new(wakeup)
		var active, started atomic.Int32
		e := newEngine(t, s, func(ctx context.Context, d *w.Delivery) w.Attempt {
			started.Add(1)
			if active.Add(1) > 2 {
				t.Error("exceeded capacity")
			}
			defer active.Add(-1)
			<-ctx.Done()
			return w.Attempt{Failure: w.FailureCanceled}
		}, w.EngineConfig{Concurrency: 2, Provider: p, PollInterval: time.Hour})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- e.Run(ctx) }()
		synctest.Wait()
		for _, id := range []string{"a", "b"} {
			publish(t, s, id, id)
			synctest.Wait()
		}
		if active.Load() != 2 {
			t.Fatalf("active: %d", active.Load())
		}
		if !errors.Is(e.RunOnce(ctx), w.ErrRunning) || !errors.Is(e.Run(ctx), w.ErrRunning) {
			t.Fatal("reentrant run")
		}
		id := publish(t, s, "c", "waiting")
		for range 1000 {
			p.h(ctx, id)
		}
		synctest.Wait()
		// A second consumer can still acquire the work while this engine is full.
		got, err := s.ClaimDue(ctx, w.ClaimRequest{DeliveryIDs: []string{id}, Limit: 1, Lease: time.Minute})
		if err != nil || len(got) != 1 {
			t.Fatalf("claimed ahead of capacity: %v", err)
		}
		if err = s.Release(ctx, got[0], 0); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err = <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if active.Load() != 0 || started.Load() != 2 {
			t.Fatal("run did not drain")
		}
		got, err = s.ClaimDue(t.Context(), w.ClaimRequest{Limit: 3, Lease: time.Minute})
		if err != nil || len(got) != 3 {
			t.Fatalf("leaked leases: %d %v", len(got), err)
		}
		for _, d := range got {
			if d.Attempts != 0 {
				t.Fatal("cancellation consumed attempt")
			}
		}
	})
}

func TestLostHintsAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		p := &wakeup{drop: true}
		var sends atomic.Int32
		e := newEngine(t, s, func(_ context.Context, d *w.Delivery) w.Attempt {
			if sends.Add(1) == 1 {
				return w.Attempt{Failure: w.FailureNetwork}
			}
			return w.Attempt{StatusCode: 200}
		}, w.EngineConfig{Provider: p, PollInterval: time.Second})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- e.Run(ctx) }()
		synctest.Wait()
		id := publish(t, s, "a", "dropped")
		synctest.Wait()
		if sends.Load() != 0 {
			t.Error("unexpected poll")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		for range 3 {
			p.h(ctx, id)
		}
		synctest.Wait()
		if sends.Load() != 1 || p.pushes.Load() != 2 {
			t.Fatalf("early retry or missing schedule: %d, %d", sends.Load(), p.pushes.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		<-done
		if sends.Load() != 2 {
			t.Fatal("missed delivery")
		}
	})
}

func TestAttemptTimeoutAndPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a", "b", "c")
		ids := map[string]string{}
		for _, k := range []string{"a", "b", "c"} {
			ids[k] = publish(t, s, k, k)
		}
		e := newEngine(t, s, func(ctx context.Context, d *w.Delivery) w.Attempt {
			switch d.Event.ID {
			case "a":
				<-ctx.Done()
				return w.Attempt{Failure: w.FailureNetwork}
			case "b":
				panic("hidden diagnostic")
			default:
				return w.Attempt{StatusCode: 410}
			}
		}, w.EngineConfig{})
		if err := e.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		for tenant, action := range map[string]w.Action{"a": w.Retry, "b": w.Exhaust, "c": w.DisableEndpoint} {
			log, err := s.History(t.Context(), tenant, ids[tenant])
			if err != nil || len(log) != 1 || log[0].Outcome.Action != action {
				t.Fatalf("%s %+v %v", tenant, log, err)
			}
		}
	})
}

type writeBlock struct {
	*memory.Store
	entered chan struct{}
}

func (s writeBlock) Complete(ctx context.Context, _ *w.Delivery, _ w.Attempt, _ w.Outcome) error {
	close(s.entered)
	<-ctx.Done()
	return ctx.Err()
}

func TestCancellationDuringWriteback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := writeBlock{engineStore(t, "a"), make(chan struct{})}
		publish(t, s.Store, "a", "id")
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} }, w.EngineConfig{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- e.RunOnce(ctx) }()
		<-s.entered
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("shutdown: %v", err)
		}
		claim := func(want int) {
			got, err := s.ClaimDue(t.Context(), w.ClaimRequest{Limit: 1, Lease: time.Minute})
			if err != nil || len(got) != want {
				t.Fatalf("got %d: %v", len(got), err)
			}
		}
		claim(0)
		time.Sleep(30 * time.Second)
		claim(1)
	})
}

func TestEngineExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		id := publish(t, s, "a", "id")
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 503} }, w.EngineConfig{})
		for i := range 9 {
			if err := e.RunOnce(t.Context()); err != nil {
				t.Fatal(fmt.Errorf("round %d: %w", i, err))
			}
			time.Sleep(time.Hour)
		}
		h, err := s.History(t.Context(), "a", id)
		if err != nil || len(h) != 8 || h[7].Outcome.Action != w.Exhaust {
			t.Fatalf("%v %v", h, err)
		}
	})
}

func TestEngineRefusesShortLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := memory.New(w.StoreConfig{Now: func() time.Time { return time.Now().Add(-20 * time.Second) }})
		sub := w.Subscription{Tenant: "a", Endpoint: w.Endpoint{ID: "ep", URL: "https://example.org", Scheme: w.SchemeV1}}
		if err := s.PutEndpoint(t.Context(), sub); err != nil {
			t.Fatal(err)
		}
		publish(t, s, "a", "old")
		send := func(context.Context, *w.Delivery) w.Attempt {
			t.Error("sent with insufficient remaining lease")
			return w.Attempt{StatusCode: 200}
		}
		if _, err := w.NewEngine(s, sendFunc(send), w.EngineConfig{Lease: 13 * time.Second}); err == nil {
			t.Fatal("accepted short lease")
		}
		err := newEngine(t, s, send, w.EngineConfig{}).RunOnce(t.Context())
		if !errors.Is(err, w.ErrLeaseLost) {
			t.Fatal(err)
		}
		if got, err := s.ClaimDue(t.Context(), w.ClaimRequest{Limit: 1, Lease: time.Minute}); err != nil || len(got) != 1 || got[0].Attempts != 0 {
			t.Fatal("did not release unstarted work")
		}
	})
}

func TestCanceledSenderDoesNotSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		publish(t, s, "a", "pending")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var n atomic.Int32
		reported := make(chan error, 1)
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt {
			if n.Add(1) > 1 {
				cancel()
			}
			return w.Attempt{Failure: w.FailureCanceled}
		}, w.EngineConfig{PollInterval: time.Hour, OnError: func(err error) { reported <- err }})
		done := make(chan error, 1)
		go func() { done <- e.Run(ctx) }()
		synctest.Wait()
		cancel()
		<-done
		if n.Load() != 1 || len(reported) != 1 || !errors.Is(<-reported, context.Canceled) {
			t.Fatal("independent cancellation retried without a poll")
		}
	})
}

func TestNilDependencies(t *testing.T) {
	s := engineStore(t, "a")
	var store *memory.Store
	var sender *w.HTTPSender
	var provider *wakeup
	if _, err := w.NewEngine(s, sender, w.EngineConfig{}); err == nil {
		t.Fatal("accepted nil HTTP sender")
	}
	send := sendFunc(func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} })
	if _, err := w.NewEngine(store, send, w.EngineConfig{}); err == nil {
		t.Fatal("accepted nil store")
	}
	if _, err := w.NewEngine(s, send, w.EngineConfig{Provider: provider}); err == nil {
		t.Fatal("accepted nil provider")
	}
}

func TestSignerDeadlineDoesNotTripBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := memory.New(w.StoreConfig{})
		sub := w.Subscription{Tenant: "a", FailureLimit: 1, Endpoint: w.Endpoint{ID: "ep", URL: "https://example.org", Scheme: w.SchemeV2a}}
		if err := s.PutEndpoint(t.Context(), sub); err != nil {
			t.Fatal(err)
		}
		client, err := w.NewHTTPSender(w.HTTPConfig{SignDigest: func(ctx context.Context, _ [32]byte) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		if err != nil {
			t.Fatal(err)
		}
		e, err := w.NewEngine(s, client, w.EngineConfig{})
		if err != nil {
			t.Fatal(err)
		}
		id := publish(t, s, "a", "one")
		if err = e.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		log, err := s.History(t.Context(), "a", id)
		if err != nil || len(log) != 1 || log[0].Attempt.Failure != w.FailureSigning || log[0].Outcome.Action != w.Exhaust {
			t.Fatalf("signer timeout: %v %v", log, err)
		}
		publish(t, s, "a", "two")
	})
}

// A long-lived service context can contain application capabilities and
// cached values. Only the capabilities should cross delivery boundaries.
func TestAttemptScope(t *testing.T) {
	s := engineStore(t, "a", "b")
	type key struct{}
	parent := scope.With(t.Context(), "app")
	scope.Store(parent, key{}, "parent")
	publish(t, s, "a", "first")
	publish(t, s, "b", "second")
	var observed atomic.Int32
	e := newEngine(t, s, func(ctx context.Context, d *w.Delivery) w.Attempt {
		if app, ok := scope.Find[string](ctx); !ok || app != "app" {
			t.Error("lost app")
		}
		if _, found := scope.Load[string](ctx, key{}); found {
			t.Error("shared attempt state")
		}
		scope.Store(ctx, key{}, d.Event.ID)
		return w.Attempt{StatusCode: 400}
	}, w.EngineConfig{OnNotice: func(ctx context.Context, n w.Notice) {
		if got, ok := scope.Load[string](ctx, key{}); !ok || got != n.EventID {
			t.Error("wrong notice scope")
		}
		observed.Add(1)
	}})
	if err := e.RunOnce(parent); err != nil {
		t.Fatal(err)
	}
	if got, _ := scope.Load[string](parent, key{}); got != "parent" || observed.Load() != 2 {
		t.Fatalf("parent scope=%q, notices=%d", got, observed.Load())
	}
}

type claimProbe struct {
	*memory.Store
	claim func(context.Context, w.ClaimRequest) ([]*w.Delivery, error)
}

func (s claimProbe) ClaimDue(ctx context.Context, req w.ClaimRequest) ([]*w.Delivery, error) {
	return s.claim(ctx, req)
}

func TestClaimTimeoutAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		timeout := 150 * time.Millisecond
		first := true
		spy := claimProbe{s, func(ctx context.Context, req w.ClaimRequest) ([]*w.Delivery, error) {
			if first {
				first = false
				d, ok := ctx.Deadline()
				if !ok || time.Until(d) != timeout {
					t.Error("missing claim deadline")
					return nil, errors.New("deadline")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return s.ClaimDue(ctx, req)
		}}
		report := make(chan error, 1)
		e := newEngine(t, spy, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} },
			w.EngineConfig{ClaimTimeout: timeout, PollInterval: time.Hour, OnError: func(err error) { report <- err }})
		done := make(chan error, 1)
		go func() { done <- e.Start(t.Context()) }()
		<-e.Ready()
		if !errors.Is(<-report, context.DeadlineExceeded) || e.Health() {
			t.Fatal("claim timeout did not affect health")
		}
		id := publish(t, s, "a", "after")
		synctest.Wait()
		h, err := s.History(t.Context(), "a", id)
		if err != nil || len(h) != 1 || !e.Health() {
			t.Fatal("scheduler failed to recover", err)
		}
		if err := e.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestHintBatchHonorsFreeSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		p := new(wakeup)
		var requests []w.ClaimRequest
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		// Hold the initial poll while provider callbacks queue a burst.
		gate := make(chan struct{})
		started := make(chan struct{})
		spy := claimProbe{s, func(ctx context.Context, req w.ClaimRequest) ([]*w.Delivery, error) {
			if req.DeliveryIDs == nil {
				close(started)
				<-gate
			} else {
				requests = append(requests, req)
			}
			return nil, nil
		}}
		e := newEngine(t, spy, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} }, w.EngineConfig{Concurrency: 2, Provider: p, PollInterval: time.Hour})
		go func() { done <- e.Run(ctx) }()
		<-started
		for _, id := range []string{"a", "a", "b", "c"} {
			p.h(ctx, id)
		}
		close(gate)
		synctest.Wait()
		cancel()
		<-done
		if len(requests) != 2 || !slices.Equal(requests[0].DeliveryIDs, []string{"a", "b"}) || !slices.Equal(requests[1].DeliveryIDs, []string{"c"}) || requests[0].Limit != 2 {
			t.Fatal("unexpected batches", requests)
		}
	})
}

type blockedPush struct {
	wakeup
}

func (p *blockedPush) Push(ctx context.Context, _ string, _ time.Time) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestProviderTimeoutIndependentOfSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		p := new(blockedPush)
		report := make(chan error, 1)
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} },
			w.EngineConfig{Provider: p, PushTimeout: time.Second, SettleTimeout: 5 * time.Second, PollInterval: time.Hour, OnError: func(err error) { report <- err }})
		done := make(chan error, 1)
		go func() { done <- e.Start(t.Context()) }()
		<-e.Ready()
		now := time.Now()
		id := publish(t, s, "a", "one")
		synctest.Wait()
		h, err := s.History(t.Context(), "a", id)
		if err != nil || len(h) != 1 || time.Since(now) != 0 {
			t.Fatal("provider blocked local delivery", err)
		}
		if err := <-report; !errors.Is(err, context.DeadlineExceeded) || time.Since(now) != time.Second {
			t.Fatal("unexpected push budget", err)
		}
		if err := e.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestCanceledAfterAcknowledgment(t *testing.T) {
	// If the response wins the race with shutdown, persist it instead of
	// waiting for the lease to expire and sending the same POST again.
	s := engineStore(t, "a")
	id := publish(t, s, "a", "ack")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt {
		cancel()
		return w.Attempt{StatusCode: 202}
	}, w.EngineConfig{})
	if err := e.RunOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	log, err := s.History(t.Context(), "a", id)
	if err != nil || len(log) != 1 || log[0].Outcome.Action != w.Succeed {
		t.Fatal("shutdown lost receiver acknowledgment", log, err)
	}
}
