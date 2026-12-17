package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

// All storage backends must obey the same queue contract.
func TestStore(t *testing.T) {
	for _, kind := range []string{"memory", "sqlite", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "postgres" {
				postgresDSN(t)
			}
			testStore(t, kind)
		})
	}
}

func testStore(t *testing.T, kind string) {
	t.Helper()
	for _, mode := range []string{"Ordered", "Unordered"} {
		t.Run(mode, func(t *testing.T) {
			runStore(t, mode == "Ordered", kind)
		})
	}
	t.Run("TwoSlots", func(t *testing.T) {
		f := newFixture(t, webhooks.StoreConfig{MaxInFlight: 2}, kind)
		ids := []string{f.publish(event("a", "first")), f.publish(event("a", "second")), f.publish(event("a", "third"))}
		batch := webhooks.ClaimRequest{Limit: 3, Lease: lease}
		got, err := f.store.ClaimDue(f.ctx, batch)
		f.check(err)
		if len(got) != 2 || got[0].ID == got[1].ID {
			t.Fatalf("expected two distinct active deliveries, got %d", len(got))
		}
		f.blocked(batch, ids...)
		f.succeed(got[0])
		batch.DeliveryIDs = ids
		last, err := f.store.ClaimDue(f.ctx, batch)
		f.check(err)
		if len(last) != 1 || last[0].ID == got[0].ID || last[0].ID == got[1].ID {
			t.Fatal("a freed slot must only admit the remaining delivery")
		}
		f.succeed(got[1])
		f.succeed(last[0])
		f.blocked(request())
	})
}

func runStore(t *testing.T, ordered bool, kind string) {
	t.Helper()
	for _, tc := range []struct {
		name string
		run  func(*fixture)
	}{
		{"TenantAndReplay", testPublication},
		{"Fanout", testFanout},
		{"Filters", testFilters},
		{"Rollback", testRollback},
		{"PublishNotifications", testNotifications},
		{"LeaseTakeover", testLease},
		{"InterruptedWriteback", testInterruptedWriteback},
		{"EndpointLimits", testLimits},
		{"EndpointCompetition", testCompetition},
		{"EndpointBreaker", testBreaker},
		{"EndpointReplacement", testReplacement},
		{"EndpointRefresh", testEndpointRefresh},
		{"RepeatEnable", testRepeatEnable},
		{"HintScope", testHintScope},
		{"RetryDeadline", testRetryDeadline},
		{"RetryAndThrottle", testRetry},
		{"OrderedHead", testOrder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(newFixture(t, webhooks.StoreConfig{Ordered: ordered}, kind))
		})
	}
}

type fixture struct {
	store   outbox
	t       *testing.T
	ctx     context.Context
	ordered bool
	elapsed atomic.Int64
	reopen  func()
	drain   func()
}

func newFixture(t *testing.T, cfg webhooks.StoreConfig, kind string) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: t.Context(), ordered: cfg.Ordered}
	if cfg.Now == nil {
		cfg.Now = f.now
	}
	var path string
	if kind == "sqlite" {
		path = filepath.Join(t.TempDir(), "queue.db")
	}
	key := bytes.Repeat([]byte{1}, 32)
	var closeStore func() error
	var open func()
	if kind == "postgres" {
		newDB := postgresFixture(t)
		open = func() {
			s, p := newDB(cfg)
			f.store, closeStore = s, p.Close
		}
	} else {
		open = func() {
			var err error
			f.store, closeStore, err = openStore(f.ctx, path, key, cfg)
			f.check(err)
		}
	}
	open()
	t.Cleanup(func() {
		if err := closeStore(); err != nil {
			t.Error(err)
		}
	})
	f.reopen = func() {
		if kind != "memory" {
			f.check(closeStore())
			open()
		}
	}
	f.put("a", "ep-a", 0, 0)
	f.put("b", "ep-b", 0, 0)
	return f
}

func (f *fixture) now() time.Time          { return time.Unix(1800000000, f.elapsed.Load()).UTC() }
func (f *fixture) advance(d time.Duration) { f.elapsed.Add(int64(d)) }

func event(tenant, id string) webhooks.Event {
	return webhooks.Event{Tenant: tenant, ID: id, Type: "invoice.paid", Payload: []byte("{ \"v\": 1 }\n")}
}

func (f *fixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) put(tenant, id string, limit int, age time.Duration) {
	f.t.Helper()
	f.check(f.store.PutEndpoint(f.ctx, webhooks.Subscription{
		Tenant: tenant, FailureLimit: limit, FailureAge: age,
		Endpoint: webhooks.Endpoint{ID: id, URL: "https://example.org/" + id, Scheme: webhooks.SchemeV2a},
	}))
}

func (f *fixture) publish(e webhooks.Event) string {
	f.t.Helper()
	f.check(f.store.Publish(f.ctx, e))
	ids, err := f.store.DeliveryIDs(f.ctx, e.Key())
	f.check(err)
	if len(ids) != 1 || ids[0] == "" {
		f.t.Fatalf("no delivery ID for %v", e.Key())
	}
	return ids[0]
}

const lease = time.Minute

func request(ids ...string) webhooks.ClaimRequest {
	return webhooks.ClaimRequest{DeliveryIDs: ids, Limit: 1, Lease: lease}
}

func (f *fixture) take() *webhooks.Delivery {
	f.t.Helper()
	got, err := f.store.ClaimDue(f.ctx, request())
	f.check(err)
	if len(got) != 1 || got[0] == nil || got[0].ID == "" || got[0].Lease == "" || !got[0].LeaseUntil.Equal(f.now().Add(lease)) {
		f.t.Fatal("expected one delivery with a fresh lease")
	}
	return got[0]
}

// Both paths must leave the same work ineligible.
func (f *fixture) blocked(req webhooks.ClaimRequest, ids ...string) {
	f.t.Helper()
	got, err := f.store.ClaimDue(f.ctx, req)
	f.check(err)
	if len(got) != 0 {
		f.t.Fatal("poll claimed ineligible work")
	}
	if len(ids) == 0 {
		return
	}
	req.DeliveryIDs = ids
	got, err = f.store.ClaimDue(f.ctx, req)
	f.check(err)
	if len(got) != 0 {
		f.t.Fatal("hint claimed ineligible work")
	}
}

func (f *fixture) succeed(d *webhooks.Delivery) {
	f.t.Helper()
	f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{StatusCode: 204}, webhooks.Outcome{Action: webhooks.Succeed}))
}

func testFilters(f *fixture) {
	sub := webhooks.Subscription{
		Tenant: "a", Types: []string{"order.paid", "order.refunded"},
		Endpoint: webhooks.Endpoint{ID: "ep-a", URL: "https://example.org", Scheme: webhooks.SchemeV2a},
	}
	f.check(f.store.PutEndpoint(f.ctx, sub))
	f.check(f.store.Publish(f.ctx, event("a", "ignored")))
	f.blocked(request())
	e := event("a", "included")
	e.Type = "order.refunded"
	f.publish(e)
	d := f.take()
	if !d.Event.Equal(e) {
		f.t.Fatal("wrong event type")
	}
	f.succeed(d)
}

func testPublication(f *fixture) {
	a := event("a", "same")
	b := event("b", "same")
	b.Payload = []byte("{}")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := f.store.Publish(f.ctx, a); err != nil {
				f.t.Errorf("republish: %v", err)
			}
		})
	}
	wg.Wait()
	f.publish(b)
	a.Payload[0] = '!'
	for _, conflict := range []webhooks.Event{
		a, {Tenant: a.Tenant, ID: a.ID, Payload: event("a", "same").Payload, Type: "void"},
	} {
		if err := f.store.Publish(f.ctx, conflict); !errors.Is(err, webhooks.ErrEventConflict) {
			f.t.Fatalf("conflicting replay: %v", err)
		}
	}
	if err := f.store.Publish(f.ctx, event("a", "")); !errors.Is(err, webhooks.ErrInvalidEvent) {
		f.t.Fatalf("empty event ID: %v", err)
	}
	want := map[string]webhooks.Event{"ep-a": event("a", "same"), "ep-b": b}
	for range 2 {
		d := f.take()
		e, ok := want[d.Endpoint.ID]
		if !ok || d.Event.Key() != e.Key() || d.Event.Type != e.Type || !bytes.Equal(d.Event.Payload, e.Payload) {
			f.t.Fatal("wrong tenant, altered payload or duplicate delivery")
		}
		delete(want, d.Endpoint.ID)
		f.succeed(d)
	}
	f.check(f.store.Publish(f.ctx, event("a", "same")))
	f.blocked(request())
}

func testRollback(f *fixture) {
	e := event("a", "rollback")
	done := make(chan struct{}, 1)
	f.store.OnPublish(func([]string) {
		select {
		case done <- struct{}{}:
		default:
		}
	})
	abort := errors.New("force rollback")
	err := f.store.Transaction(f.ctx, func(ctx context.Context) error {
		if err := f.store.Publish(ctx, e); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		f.t.Fatalf("rollback: %v", err)
	}
	f.blocked(request())
	if f.drain != nil {
		f.drain()
	}
	select {
	case <-done:
		f.t.Fatal("notification on rollback")
	default:
	}
	f.check(f.store.Publish(f.ctx, e))
	f.succeed(f.take())
}

func testNotifications(f *fixture) {
	var mu sync.Mutex
	var calls [][]string
	f.store.OnPublish(func(ids []string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(ids))
	})
	check := func(want ...string) {
		f.t.Helper()
		if f.drain != nil {
			f.drain()
		}
		mu.Lock()
		defer mu.Unlock()
		if len(calls) != len(want) {
			f.t.Fatalf("got %d publication callbacks, want %d", len(calls), len(want))
		}
		for i, id := range want {
			if len(calls[i]) != 1 || calls[i][0] != id {
				f.t.Fatalf("callback %d did not contain exactly the new delivery ID", i)
			}
		}
	}
	e := event("a", "committed")
	f.check(f.store.Transaction(f.ctx, func(ctx context.Context) error {
		if err := f.store.Publish(ctx, e); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if len(calls) > 0 {
			return errors.New("notified inside the publishing transaction")
		}
		return nil
	}))
	first := f.take()
	check(first.ID)
	f.succeed(first)
	f.check(f.store.Publish(f.ctx, e))
	check(first.ID)
	f.check(f.store.Publish(f.ctx, event("b", "direct")))
	check(first.ID, f.take().ID)
}

func (f *fixture) raceClaims(id string) *webhooks.Delivery {
	f.t.Helper()
	results := make(chan []*webhooks.Delivery, 2)
	start := make(chan struct{})
	for i := range 2 {
		go func() {
			<-start
			req := request()
			if i == 1 {
				req.DeliveryIDs = []string{id, id}
			}
			got, err := f.store.ClaimDue(f.ctx, req)
			if err != nil {
				f.t.Errorf("claim: %v", err)
			}
			results <- got
		}()
	}
	close(start)
	all := append(<-results, <-results...)
	if len(all) != 1 || all[0] == nil {
		f.t.Fatalf("concurrent claims acquired %d leases", len(all))
	}
	return all[0]
}

func testLease(f *fixture) {
	id := f.publish(event("a", "leased"))
	old := f.raceClaims(id)
	f.blocked(request(), id)
	f.advance(lease)
	checkLost := func() {
		f.t.Helper()
		if err := f.store.Release(f.ctx, old, 0); !errors.Is(err, webhooks.ErrLeaseLost) {
			f.t.Fatalf("stale release: %v", err)
		}
		err := f.store.Complete(f.ctx, old, webhooks.Attempt{StatusCode: 204}, webhooks.Outcome{Action: webhooks.Succeed})
		if !errors.Is(err, webhooks.ErrLeaseLost) {
			f.t.Fatalf("stale completion: %v", err)
		}
	}
	checkLost()
	current := f.take()
	if old.ID != current.ID || old.Lease == current.Lease || current.Attempts != 0 {
		f.t.Fatal("takeover lost identity, reused token or consumed an attempt")
	}
	checkLost()
	for _, bad := range []struct {
		attempt webhooks.Attempt
		out     webhooks.Outcome
	}{
		{webhooks.Attempt{StatusCode: 204}, webhooks.Outcome{}},
		{webhooks.Attempt{Failure: webhooks.FailureCanceled}, webhooks.Outcome{Action: webhooks.Exhaust}},
		{webhooks.Attempt{Failure: webhooks.FailurePolicy}, webhooks.Outcome{Action: webhooks.Retry}},
	} {
		if err := f.store.Complete(f.ctx, current, bad.attempt, bad.out); !errors.Is(err, webhooks.ErrInvalidOutcome) {
			f.t.Fatalf("invalid settlement: %v", err)
		}
	}
	f.check(f.store.Release(f.ctx, current, time.Second))
	f.blocked(request(), id)
	f.advance(time.Second)
	d := f.take()
	if d.Attempts != 0 {
		f.t.Fatal("release consumed an attempt")
	}
	f.succeed(d)
	f.blocked(request(), id)
}

func testCompetition(f *fixture) {
	a := f.publish(event("a", "first"))
	b := f.publish(event("a", "second"))
	first := f.raceClaims(b)
	f.blocked(request(), a, b)
	f.succeed(first)
	second := f.take()
	if first.ID == second.ID || first.Endpoint.ID != second.Endpoint.ID {
		f.t.Fatal("expected two distinct deliveries to the same endpoint")
	}
	f.succeed(second)
}

func testLimits(f *fixture) {
	a := f.publish(event("a", "first"))
	for _, invalid := range []webhooks.ClaimRequest{{Limit: 1}, {Lease: lease}} {
		if _, err := f.store.ClaimDue(f.ctx, invalid); !errors.Is(err, webhooks.ErrInvalidClaim) {
			f.t.Fatalf("invalid poll: %v", err)
		}
		invalid.DeliveryIDs = []string{a}
		if _, err := f.store.ClaimDue(f.ctx, invalid); !errors.Is(err, webhooks.ErrInvalidClaim) {
			f.t.Fatalf("invalid hint: %v", err)
		}
	}
	for _, ids := range [][]string{{}, {"unknown"}} {
		got, err := f.store.ClaimDue(f.ctx, request(ids...))
		f.check(err)
		if len(got) != 0 {
			f.t.Fatal("empty or stale hint triggered a scan")
		}
	}
	b := f.publish(event("a", "second"))
	batch := webhooks.ClaimRequest{Limit: 2, Lease: lease}
	got, err := f.store.ClaimDue(f.ctx, batch)
	f.check(err)
	if len(got) != 1 {
		f.t.Fatalf("same-endpoint batch size = %d, want 1", len(got))
	}
	f.blocked(batch, a, b)
	f.check(f.store.Complete(f.ctx, got[0], webhooks.Attempt{StatusCode: 410}, webhooks.Outcome{Action: webhooks.DisableEndpoint}))
	f.blocked(batch, a, b)
}

func testHintScope(f *fixture) {
	a := f.publish(event("a", "first"))
	b := f.publish(event("b", "second"))
	if a == b {
		f.t.Fatal("different tenants share a delivery ID")
	}
	claimOne := func(ids ...string) *webhooks.Delivery {
		f.t.Helper()
		got, err := f.store.ClaimDue(f.ctx, request(ids...))
		f.check(err)
		if len(got) != 1 || got[0] == nil {
			f.t.Fatal("expected one requested delivery within the reserved limit")
		}
		return got[0]
	}
	d := claimOne("unknown", b, b)
	if d.ID != b {
		f.t.Fatal("hint selected work outside its ID set")
	}
	f.check(f.store.Release(f.ctx, d, 0))
	d = claimOne(a, b)
	other := f.take()
	if !((d.ID == a && other.ID == b) || (d.ID == b && other.ID == a)) {
		f.t.Fatal("poll and hint did not acquire distinct deliveries")
	}
	f.succeed(d)
	f.succeed(other)
}

// Exercise the event deadline without an endpoint throttle masking an early retry.
func testRetryDeadline(f *fixture) {
	id := f.publish(event("a", "delay-only"))
	first := f.take()
	const delay = 2 * time.Second
	f.check(f.store.Complete(f.ctx, first, webhooks.Attempt{StatusCode: 503},
		webhooks.Outcome{Action: webhooks.Retry, Delay: delay}))
	f.reopen()
	f.advance(delay - time.Nanosecond)
	f.blocked(request(), id)
	f.advance(time.Nanosecond)
	got, err := f.store.ClaimDue(f.ctx, request(id))
	f.check(err)
	if len(got) != 1 || got[0].ID != first.ID || got[0].Attempts != 1 {
		f.t.Fatal("hint did not claim the retry at its deadline")
	}
	f.check(f.store.Release(f.ctx, got[0], 0))
	retry := f.take()
	if retry.ID != first.ID || retry.Attempts != 1 || retry.Lease == first.Lease {
		f.t.Fatal("poll did not acquire the retry with a new lease")
	}
	f.succeed(retry)
}

func testRetry(f *fixture) {
	a := f.publish(event("a", "first"))
	d := f.take()
	f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{StatusCode: 429}, webhooks.Outcome{
		Action: webhooks.Retry, Delay: 2 * time.Second, ThrottleFor: 5 * time.Second,
	}))
	f.advance(2 * time.Second)
	b := f.publish(event("a", "second"))
	f.blocked(request(), a, b)
	f.publish(event("b", "other"))
	other := f.take()
	if other.Endpoint.ID != "ep-b" {
		f.t.Fatal("endpoint throttle affected another tenant")
	}
	f.succeed(other)
	f.advance(3*time.Second - time.Nanosecond)
	f.blocked(request(), a, b)
	f.advance(time.Nanosecond)
	got, err := f.store.ClaimDue(f.ctx, request(a, a))
	f.check(err)
	if len(got) != 1 || got[0].ID != a {
		f.t.Fatal("expected only the requested delivery")
	}
	f.check(f.store.Release(f.ctx, got[0], 0))
	seen := false
	for range 2 {
		next := f.take()
		if next.ID == d.ID {
			if seen || next.Attempts != 1 || !next.Event.Equal(event("a", "first")) {
				f.t.Fatal("retry changed the event, ID or attempt count")
			}
			seen = true
		}
		f.succeed(next)
	}
	if !seen {
		f.t.Fatal("retry lost")
	}
}

func testOrder(f *fixture) {
	if !f.ordered {
		f.t.Skip("unordered backend")
	}
	a := f.publish(event("a", "z-first"))
	b := f.publish(event("a", "a-second"))
	d := f.take()
	if d.Event.ID != "z-first" {
		f.t.Fatal("queue head must follow enqueue order")
	}
	f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{Failure: webhooks.FailureNetwork},
		webhooks.Outcome{Action: webhooks.Retry, Delay: time.Minute}))
	f.blocked(request(), a, b)
	f.advance(time.Minute)
	got, err := f.store.ClaimDue(f.ctx, request(b))
	f.check(err)
	if len(got) != 0 {
		f.t.Fatal("hint overtook the head")
	}
	d = f.take()
	if d.Event.ID != "z-first" {
		f.t.Fatal("poll overtook the head")
	}
	f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{StatusCode: 400}, webhooks.Outcome{Action: webhooks.Exhaust}))
	next := f.take()
	if next.Event.ID != "a-second" {
		f.t.Fatal("terminal result did not unblock the next event")
	}
	f.succeed(next)
}

// The downstream has acknowledged, but shutdown interrupts the local write.
func testInterruptedWriteback(f *fixture) {
	e := event("a", "interrupted")
	id := f.publish(e)
	old := f.take()
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	err := f.store.Complete(ctx, old, webhooks.Attempt{StatusCode: 204}, webhooks.Outcome{Action: webhooks.Succeed})
	if !errors.Is(err, context.Canceled) {
		f.t.Fatalf("canceled completion: %v", err)
	}
	f.reopen()
	f.advance(lease - time.Nanosecond)
	f.blocked(request(), id)
	f.advance(time.Nanosecond)
	next := f.take()
	if next.ID != old.ID || next.Lease == old.Lease || next.Attempts != 0 || !e.Equal(next.Event) {
		f.t.Fatal("interrupted settlement lost identity, changed the event or counted an attempt")
	}
	f.succeed(next)
}

func testFanout(f *fixture) {
	f.put("a", "ep-a2", 0, 0)
	e := event("a", "fanout")
	f.check(f.store.Publish(f.ctx, e))
	f.check(f.store.Publish(f.ctx, e))
	want := map[string]bool{"ep-a": true, "ep-a2": true}
	ids := make(map[string]bool)
	for range 2 {
		d := f.take()
		if !want[d.Endpoint.ID] || ids[d.ID] || !d.Event.Equal(e) {
			f.t.Fatal("fan-out crossed tenants, duplicated an endpoint or reused a delivery ID")
		}
		delete(want, d.Endpoint.ID)
		ids[d.ID] = true
		f.succeed(d)
	}
	f.blocked(request())
}

func testBreaker(f *fixture) {
	f.put("a", "ep-a", 2, time.Minute)
	exhaust := webhooks.Outcome{Action: webhooks.Exhaust}
	remote := webhooks.Attempt{StatusCode: 503}
	fail := func(id string, a webhooks.Attempt) {
		f.t.Helper()
		f.publish(event("a", id))
		f.check(f.store.Complete(f.ctx, f.take(), a, exhaust))
	}
	fail("first", remote)
	f.advance(time.Minute)
	fail("local", webhooks.Attempt{Failure: webhooks.FailureInternal})
	f.publish(event("a", "reset"))
	f.succeed(f.take())

	// Success must have cleared the earlier streak. Two terminal failures
	// meet the count threshold now, but time alone cannot disable an endpoint.
	fail("second", remote)
	fail("third", remote)
	f.advance(time.Minute)
	fail("signing", webhooks.Attempt{Failure: webhooks.FailureSigning})
	f.publish(event("a", "last"))
	last := f.take()
	waiting := f.publish(event("a", "queued"))
	f.check(f.store.Complete(f.ctx, last, remote, exhaust))
	f.blocked(request(), waiting)
	f.publish(event("b", "unaffected"))
	other := f.take()
	if other.Endpoint.ID != "ep-b" {
		f.t.Fatal("breaker affected another endpoint")
	}
	f.succeed(other)
}

// Saving the same settings while a request is in flight must preserve the
// response's effect. Recreate the secret to exercise value equality.
func testEndpointRefresh(f *fixture) {
	sub := webhooks.Subscription{
		Tenant: "a", Types: []string{"invoice.paid"}, FailureLimit: 3,
		Endpoint: webhooks.Endpoint{ID: "ep-a", URL: "https://example.org/ep-a", Scheme: webhooks.SchemeV1},
	}
	save := func() {
		key := webhooks.NewSecret("same-secret")
		key.ExpiresAt = f.now().Add(time.Hour)
		sub.Endpoint.Secrets = []webhooks.Secret{key}
		f.check(f.store.PutEndpoint(f.ctx, sub))
	}
	save()
	f.publish(event("a", "first"))
	first := f.take()
	queued := f.publish(event("a", "pending"))
	save()
	f.check(f.store.Complete(f.ctx, first, webhooks.Attempt{StatusCode: 410}, webhooks.Outcome{Action: webhooks.DisableEndpoint}))
	f.blocked(request(), queued)
	f.check(f.store.SetEnabled(f.ctx, "a", "ep-a", true))
	f.succeed(f.take())
}

func testRepeatEnable(f *fixture) {
	f.publish(event("a", "in-flight"))
	d := f.take()
	queued := f.publish(event("a", "pending"))
	f.check(f.store.SetEnabled(f.ctx, "a", "ep-a", true))
	f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{StatusCode: 429}, webhooks.Outcome{Action: webhooks.Exhaust, ThrottleFor: time.Minute}))
	f.blocked(request(), queued)
	f.advance(time.Minute)
	f.succeed(f.take())
}

// The old request may finish after an administrator has changed the destination.
func testReplacement(f *fixture) {
	for _, code := range []int{410, 429} {
		f.publish(event("a", "old-"+strconv.Itoa(code)))
		d := f.take()
		f.check(f.store.PutEndpoint(f.ctx, webhooks.Subscription{
			Tenant: "a", Endpoint: webhooks.Endpoint{
				ID: "ep-a", URL: "https://new.example.org/" + strconv.Itoa(code), Scheme: webhooks.SchemeV2a,
			},
		}))
		out := webhooks.Outcome{Action: webhooks.DisableEndpoint}
		if code == 429 {
			out = webhooks.Outcome{Action: webhooks.Exhaust, ThrottleFor: time.Hour}
		}
		f.check(f.store.Complete(f.ctx, d, webhooks.Attempt{StatusCode: code}, out))
	}
	f.publish(event("a", "fresh"))
	f.succeed(f.take())
}

// Exercise the asynchronous callback barrier independently of the stores'
// synchronous notifications.
type asyncStore struct {
	outbox
	callbacks sync.WaitGroup
}

func (s *asyncStore) OnPublish(fn func([]string)) {
	s.outbox.OnPublish(func(ids []string) {
		ids = slices.Clone(ids)
		s.callbacks.Go(func() { fn(ids) })
	})
}

func TestAsyncNotifications(t *testing.T) {
	for _, tc := range []struct {
		name string
		test func(*fixture)
	}{
		{"Rollback", testRollback},
		{"CommitAndReplay", testNotifications},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, webhooks.StoreConfig{}, "memory")
			async := &asyncStore{outbox: f.store}
			t.Cleanup(async.callbacks.Wait)
			f.store = async
			f.drain = async.callbacks.Wait
			tc.test(f)
		})
	}
}
