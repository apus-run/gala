package webhooks_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
)

func TestServiceLifecycle(t *testing.T) {
	for _, forced := range []bool{false, true} {
		name := "Drain"
		if forced {
			name = "Timeout"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := engineStore(t, "a")
				started, finish := make(chan struct{}), make(chan struct{})
				e := newEngine(t, s, func(ctx context.Context, _ *w.Delivery) w.Attempt {
					close(started)
					select {
					case <-ctx.Done():
						return w.Attempt{Failure: w.FailureCanceled}
					case <-finish:
						return w.Attempt{StatusCode: 204}
					}
				}, w.EngineConfig{PollInterval: time.Hour})
				if e.Health() {
					t.Fatal("healthy before Start")
				}
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- e.Start(parent) }()
				<-e.Ready()
				if !e.Health() || !errors.Is(e.Start(parent), w.ErrRunning) || !errors.Is(e.RunOnce(parent), w.ErrRunning) {
					t.Fatal("expected a single live scheduler")
				}
				id := publish(t, s, "a", "first")
				synctest.Wait()
				select {
				case <-started:
				default:
					t.Fatal("no immediate local wake")
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("parent cancellation interrupted worker")
				default:
				}
				stop, expire := context.WithTimeout(t.Context(), time.Second)
				defer expire()
				stopped := make(chan error, 1)
				go func() { stopped <- e.Stop(stop) }()
				synctest.Wait()
				if e.Health() || len(stopped) > 0 {
					t.Fatal("stop did not drain")
				}
				if forced {
					time.Sleep(time.Second)
					if err := <-stopped; !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("stop: %v", err)
					}
				} else {
					close(finish)
					if err := <-stopped; err != nil {
						t.Fatal(err)
					}
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if !errors.Is(e.Start(t.Context()), w.ErrStopped) || e.Stop(t.Context()) != nil {
					t.Fatal("service restarted or Stop is not idempotent")
				}
				h, err := s.History(t.Context(), "a", id)
				if err != nil {
					t.Fatal(err)
				}
				if forced {
					ds, err := s.ClaimDue(t.Context(), w.ClaimRequest{Limit: 1, Lease: time.Minute})
					if err != nil || len(ds) != 1 || len(h) != 0 {
						t.Fatal("forced shutdown did not release work", err)
					}
				} else if len(h) != 1 || h[0].Outcome.Action != w.Succeed {
					t.Fatal("shutdown lost completed response", h)
				}
			})
		})
	}
}

type panicProvider struct{ wakeup }

func (*panicProvider) Push(context.Context, string, time.Time) error { panic("private details") }

type panicBackoff struct{}

func (panicBackoff) NextWithRetries(int32) (time.Duration, bool) { panic("private details") }

func TestServiceIsolatesCallbacksAndReportsCommittedFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		var reports, notices atomic.Int32
		e := newEngine(t, s, func(ctx context.Context, d *w.Delivery) w.Attempt {
			if d.Attempts == 0 {
				return w.Attempt{StatusCode: 503}
			}
			return w.Attempt{StatusCode: 410}
		}, w.EngineConfig{Provider: &panicProvider{}, Backoff: panicBackoff{}, PollInterval: time.Hour,
			OnError: func(err error) {
				if strings.Contains(err.Error(), "private") {
					t.Error("panic value disclosed")
				}
				reports.Add(1)
			},
			OnNotice: func(ctx context.Context, n w.Notice) {
				h, err := s.History(ctx, n.Tenant, n.DeliveryID)
				if n.Kind != w.NoticeEndpointDisabled || n.EventID != "e" || n.EndpointID != "ep-a" || err != nil || len(h) != 2 {
					t.Error("premature or incorrect notice", n, err)
				}
				notices.Add(1)
				panic("private details")
			},
		})
		done := make(chan error, 1)
		go func() { done <- e.Start(t.Context()) }()
		<-e.Ready()
		id := publish(t, s, "a", "e")
		synctest.Wait()
		h, err := s.History(t.Context(), "a", id)
		if err != nil || len(h) != 1 || h[0].Outcome.Delay != time.Minute || notices.Load() != 0 || reports.Load() != 3 {
			t.Fatal(h, err, notices.Load(), reports.Load())
		}
		time.Sleep(time.Minute)
		e.Wake()
		synctest.Wait()
		if notices.Load() != 1 || reports.Load() != 4 {
			t.Fatal("notice or push failure lost", notices.Load(), reports.Load())
		}
		if err := e.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSchedule(t *testing.T) {
	s := w.DefaultSchedule()
	if len(s) != 9 {
		t.Fatal(s)
	}
	for i, d := range s {
		if got, ok := s.NextWithRetries(int32(i + 1)); !ok || got != d {
			t.Fatal(i, got, ok)
		}
	}
	for _, i := range []int32{-1, 0, 10} {
		if _, ok := s.NextWithRetries(i); ok {
			t.Fatal("invalid retry", i)
		}
	}
	s[0] = 0
	if w.DefaultSchedule()[0] != 5*time.Second {
		t.Fatal("shared schedule")
	}
}

func TestRunRejectsTransactionInsteadOfPollingIt(t *testing.T) {
	for _, mode := range []string{"Start", "Run", "RunOnce"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := claimProbe{engineStore(t, "a"), func(context.Context, w.ClaimRequest) ([]*w.Delivery, error) { return nil, w.ErrInTransaction }}
				e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { t.Error("sent before commit"); return w.Attempt{} },
					w.EngineConfig{Provider: &wakeup{}, OnError: func(error) {}})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				run := map[string]func(context.Context) error{"Start": e.Start, "Run": e.Run, "RunOnce": e.RunOnce}[mode]
				if err := run(ctx); !errors.Is(err, w.ErrInTransaction) || ctx.Err() != nil || e.Health() {
					t.Fatalf("transaction context %v, deadline %v", err, ctx.Err())
				}
			})
		})
	}
}

func TestBackoffPanicCannotResetRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := engineStore(t, "a")
		id := publish(t, s, "a", "panic")
		var notices atomic.Int32
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 503} },
			w.EngineConfig{Backoff: panicBackoff{}, OnError: func(error) {}, OnNotice: func(ctx context.Context, n w.Notice) {
				if n.Kind == w.NoticeExhausted {
					notices.Add(1)
				}
			}})
		for range 10 {
			if err := e.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
		}
		h, err := s.History(t.Context(), "a", id)
		if err != nil || len(h) != 8 || h[7].Outcome.Action != w.Exhaust || notices.Load() != 1 {
			t.Fatalf("receipts=%d notices=%d err=%v", len(h), notices.Load(), err)
		}
	})
}

type drainFailure struct {
	w.Store
	entered, finish chan struct{}
	err             error
}

func (s *drainFailure) Complete(context.Context, *w.Delivery, w.Attempt, w.Outcome) error {
	close(s.entered)
	<-s.finish
	return s.err
}

func TestStopReportsFailedSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := engineStore(t, "a")
		publish(t, base, "a", "e")
		s := &drainFailure{base, make(chan struct{}), make(chan struct{}), errors.New("receipt failed")}
		reported := make(chan error, 2)
		e := newEngine(t, s, func(context.Context, *w.Delivery) w.Attempt { return w.Attempt{StatusCode: 204} }, w.EngineConfig{OnError: func(err error) { reported <- err }})
		start, stop := make(chan error, 1), make(chan error, 1)
		go func() { start <- e.Start(t.Context()) }()
		<-s.entered
		go func() { stop <- e.Stop(t.Context()) }()
		synctest.Wait()
		close(s.finish)
		if a, b := <-start, <-stop; !errors.Is(a, s.err) || !errors.Is(b, s.err) {
			t.Fatalf("Start=%v Stop=%v", a, b)
		}
		if len(reported) != 1 || !errors.Is(<-reported, s.err) {
			t.Fatal("missing or repeated callback")
		}
	})
}
