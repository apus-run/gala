package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/apus-run/gala/components/mq/rds"
	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/webhooks"
)

func testWakeup(t *testing.T, kind string) wakeup {
	t.Helper()
	if kind == "immediate" {
		p := new(immediate)
		return wakeup{p, p.start}
	}
	opts := &rdb.Options{ContextTimeoutEnabled: true, MaxRetries: -1, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}
	if socket := os.Getenv("WEBHOOK_REDIS_SOCKET"); socket != "" {
		opts.Network, opts.Addr = "unix", socket
	} else if addr := os.Getenv("WEBHOOK_REDIS_ADDR"); addr != "" {
		opts.Addr = addr
	} else {
		opts.Addr = miniredis.RunT(t).Addr()
	}
	cache, err := rdb.Connect(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	topic := "wh_" + rand.Text()
	t.Cleanup(func() {
		ctx := context.Background()
		_ = cache.DB(ctx).Del(ctx, topic, rds.StreamKey(topic), rds.DelayKey(topic), rds.DeadLetterKey(topic, "demo")).Err()
		_ = cache.Close()
	})
	p, err := newWakeup(cache, topic, kind)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Each case gets a new consumer and an isolated queue. Both Redis and
// the example MQ driver support delayed delivery.
func TestProvider(t *testing.T) {
	for _, kind := range []string{"redis", "mq", "immediate"} {
		t.Run(kind, func(t *testing.T) {
			for _, tc := range providerCases {
				t.Run(tc.name, func(t *testing.T) {
					if err := tc.check(newProbe(t, kind)); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

var providerCases = []struct {
	name  string
	check func(*probe) error
}{
	{"ImmediateDelivery", func(p *probe) error { return p.send("immediate") }},
	{"DuplicatesAreHarmless", func(p *probe) error { return p.send("dup", "dup", "dup") }},
	{"IDsRoundTrip", func(p *probe) error {
		return p.send(strings.Repeat("a", 64), "tenant:7:evt:42", "事件-投递-№1", "with space and /slash")
	}},
	{"FutureTimeIsNotRequired", func(p *probe) error {
		p.start()
		return p.pushWithin(p.ctx, "future", time.Now().Add(2*time.Second))
	}},
	{"StrictDelay", func(p *probe) error {
		if !p.nativeDelay {
			p.t.Skip("backend has no native delay")
		}
		p.start()
		at := time.Now().Add(1500 * time.Millisecond)
		if err := p.Push(p.ctx, "scheduled", at); err != nil {
			return err
		}
		return p.wait(at, "scheduled")
	}},
	{"PushWithoutConsumerDoesNotBlock", func(p *probe) error {
		return p.pushWithin(p.ctx, "no-consumer", time.Now())
	}},
	{"SubscribeTwiceFails", func(p *probe) error {
		err := p.Subscribe(func(context.Context, string) {})
		if err == nil {
			return errors.New("second Subscribe succeeded")
		}
		if !errors.Is(err, webhooks.ErrAlreadySubscribed) {
			return fmt.Errorf("second Subscribe: %w", err)
		}
		return p.send("first-handler")
	}},
	{"PanicIsolation", func(p *probe) error {
		if err := p.send("panic"); err != nil {
			return err
		}
		return p.send("after-panic")
	}},
	{"Concurrency", concurrentPush},
	{"NoCallsAfterStop", func(p *probe) error {
		if err := p.send("before-stop"); err != nil {
			return err
		}
		for i := range 20 {
			if err := p.Push(p.ctx, fmt.Sprintf("queued-%d", i), time.Now()); err != nil {
				return err
			}
		}
		p.stop()
		select {
		case <-p.late:
			return errors.New("handler called after stop")
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}},
	{"CanceledContext", func(p *probe) error {
		p.start()
		ctx, cancel := context.WithCancel(p.ctx)
		cancel()
		return p.pushWithin(ctx, "canceled", time.Now())
	}},
}

type arrival struct {
	id string
	at time.Time
}

type probe struct {
	t *testing.T
	wakeup
	nativeDelay bool
	ctx         context.Context
	seen        sync.Map
	in          chan arrival
	late        chan struct{}
	stopped     atomic.Bool
	stop        func()
}

func newProbe(t *testing.T, kind string) *probe {
	t.Helper()
	p := &probe{
		t: t, ctx: t.Context(), wakeup: testWakeup(t, kind), nativeDelay: kind != "immediate",
		in: make(chan arrival, 128), late: make(chan struct{}, 1),
	}
	if err := p.Subscribe(p.handle); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *probe) start() {
	p.t.Helper()
	if p.stop != nil {
		return
	}
	stop, err := p.wakeup.start(p.ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	p.stop = sync.OnceFunc(func() {
		if err := stop(); err != nil {
			p.t.Error(err)
		}
		p.stopped.Store(true)
	})
	p.t.Cleanup(p.stop)
}

func (p *probe) handle(_ context.Context, id string) {
	at := time.Now()
	if p.stopped.Load() {
		select {
		case p.late <- struct{}{}:
		default:
		}
		return
	}
	if _, duplicate := p.seen.LoadOrStore(id, struct{}{}); !duplicate {
		select {
		case p.in <- arrival{id, at}:
		default:
		}
	}
	if id == "panic" {
		panic("deliberate handler panic")
	}
}

func (p *probe) send(ids ...string) error {
	p.start()
	for _, id := range ids {
		if err := p.Push(p.ctx, id, time.Now()); err != nil {
			return err
		}
	}
	return p.wait(time.Time{}, ids...)
}

// The timeout also checks providers that ignore cancellation. Only the test
// goroutine reports errors, even if a broken Push outlives the deadline.
func (p *probe) pushWithin(ctx context.Context, id string, at time.Time) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Push(ctx, id, at) }()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			if err != nil && !errors.Is(err, ctx.Err()) {
				return fmt.Errorf("Push returned %v, want nil or %v", err, ctx.Err())
			}
			return nil
		}
		return err
	case <-time.After(time.Second):
		return errors.New("Push blocked")
	}
}

func (p *probe) wait(at time.Time, ids ...string) error {
	pending := make(map[string]bool, len(ids))
	for _, id := range ids {
		pending[id] = true
	}
	timeout := time.NewTimer(5*time.Second + max(0, time.Until(at)))
	defer timeout.Stop()
	for len(pending) > 0 {
		select {
		case e := <-p.in:
			if e.at.Before(at) {
				return fmt.Errorf("scheduled hint arrived %s early", at.Sub(e.at))
			}
			if !pending[e.id] {
				return fmt.Errorf("unrequested id %q", e.id)
			}
			delete(pending, e.id)
		case <-timeout.C:
			return fmt.Errorf("%d hint(s) not delivered", len(pending))
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
	}
	return nil
}

func concurrentPush(p *probe) error {
	p.start()
	ids := make([]string, 50)
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i := range ids {
		ids[i] = fmt.Sprintf("concurrent-%d", i)
		wg.Go(func() { errs[i] = p.Push(p.ctx, ids[i], time.Now()) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return p.wait(time.Time{}, ids...)
}

// This immediate-only transport drops future hints, just as a broker without
// delayed delivery may do. Every case receives its own subscription.
type immediate struct {
	handler webhooks.Handler
	active  atomic.Bool
}

func (p *immediate) Subscribe(h webhooks.Handler) error {
	if p.handler != nil {
		return webhooks.ErrAlreadySubscribed
	}
	p.handler = h
	return nil
}

func (p *immediate) Push(ctx context.Context, id string, at time.Time) error {
	if ctx.Err() != nil || !p.active.Load() || at.After(time.Now()) {
		return nil
	}
	defer func() { _ = recover() }()
	p.handler(ctx, id)
	return nil
}

func (p *immediate) start(context.Context) (func() error, error) {
	if p.handler == nil {
		return nil, errors.New("consumer started before subscription")
	}
	p.active.Store(true)
	return func() error {
		p.active.Store(false)
		return nil
	}, nil
}
