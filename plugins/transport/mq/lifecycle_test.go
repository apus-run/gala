package mq_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/mq"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
	"github.com/apus-run/gala/server"
)

type supervisedConsumer struct {
	fakeConsumer
	done chan struct{}
	err  error
}

func (c *supervisedConsumer) Done() <-chan struct{} { return c.done }
func (c *supervisedConsumer) Err() error            { return c.err }

type waitingConsumer struct {
	fakeConsumer
	ready <-chan struct{}
}

func (c *waitingConsumer) WaitReady(ctx context.Context) error {
	select {
	case <-c.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestServerWaitsForBrokerReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := galamq.NewServer()
		ready := make(chan struct{})
		if err := srv.RegisterConsumer("topic", &waitingConsumer{ready: ready}, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		started := make(chan error, 1)
		go func() { started <- srv.Start(t.Context()) }()
		synctest.Wait()
		select {
		case <-srv.Ready():
			t.Fatal("server signaled Ready before the consumer was ready")
		default:
		}
		if srv.Health() {
			t.Fatal("server reported healthy before the consumer was ready")
		}
		close(ready)
		<-srv.Ready()
		if !srv.Health() {
			t.Fatal("server did not become healthy after the consumer was ready")
		}
		if err := srv.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		select {
		case <-srv.Ready():
			t.Fatal("next run reused a closed readiness channel")
		default:
		}
	})
}

func TestServerStopsOnConsumerExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := galamq.NewServer()
		terminalErr := errors.New("consumer poll failed")
		failing := &supervisedConsumer{done: make(chan struct{}), err: terminalErr}
		other := &supervisedConsumer{done: make(chan struct{})}
		other.onClose = func(*fakeConsumer) error { close(other.done); return nil }
		if err := srv.RegisterConsumer("failing", failing, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		if err := srv.RegisterConsumer("other", other, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		started := make(chan error, 1)
		go func() { started <- srv.Start(t.Context()) }()
		<-srv.Ready()
		close(failing.done)
		if err := <-started; !errors.Is(err, galamq.ErrConsumerExited) || !errors.Is(err, terminalErr) {
			t.Fatalf("Start() = %v, want terminal consumer failure", err)
		}
		if err := srv.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if srv.Health() || failing.closes.Load() != 1 || other.closes.Load() != 1 {
			t.Fatal("terminal failure left the server healthy or consumers open")
		}
	})
}

func TestServerRollsBackWhenConsumerExitsDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := galamq.NewServer()
		terminalErr := errors.New("consumer exited while other subscriptions were starting")
		failing := &supervisedConsumer{done: make(chan struct{}), err: terminalErr}
		entered, release := make(chan struct{}), make(chan struct{})
		other := &fakeConsumer{onStart: func(*fakeConsumer) error {
			close(entered)
			<-release
			return nil
		}}
		if err := srv.RegisterConsumer("failing", failing, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		if err := srv.RegisterConsumer("other", other, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		started := make(chan error, 1)
		go func() { started <- srv.Start(t.Context()) }()
		<-entered
		close(failing.done)
		close(release)
		if err := <-started; !errors.Is(err, terminalErr) {
			t.Fatalf("Start() = %v, want terminal consumer failure", err)
		}
		select {
		case <-srv.Ready():
			t.Fatal("server reported ready after a consumer exited during startup")
		default:
		}
		if failing.closes.Load() != 1 || other.closes.Load() != 1 {
			t.Fatal("startup failure left consumers open")
		}
	})
}

func TestServerReconcilesSubscriptionsDuringStartup(t *testing.T) {
	closeErr := errors.New("consumer close failed")
	for _, tc := range []struct {
		name    string
		replace bool
		err     error
	}{
		{name: "unsubscribe"},
		{name: "replace", replace: true},
		{name: "report close failure", err: closeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				factory := newFakeFactory()
				srv := galamq.NewServer(galamq.WithFactory(factory))
				handler := mq.OperationHandler{}
				old := &fakeConsumer{onClose: func(*fakeConsumer) error { return tc.err }}
				release := make(chan struct{})
				later := &fakeConsumer{onStart: func(*fakeConsumer) error {
					<-release
					return nil
				}}
				if err := srv.RegisterConsumer("change", old, handler); err != nil {
					t.Fatal(err)
				}
				if err := srv.RegisterConsumer("later", later, handler); err != nil {
					t.Fatal(err)
				}
				start := make(chan error, 1)
				go func() { start <- srv.Start(t.Context()) }()
				synctest.Wait()
				if later.starts.Load() != 1 {
					t.Fatalf("later consumer starts = %d, want 1", later.starts.Load())
				}
				if tc.replace {
					if err := srv.RegisterHandler(mq.ConsumerConfig{Topic: "change"}, handler); err != nil {
						t.Fatal(err)
					}
				} else if err := srv.Unsubscribe("change"); err != nil {
					t.Fatal(err)
				}
				close(release)
				synctest.Wait()
				if old.closes.Load() != 1 {
					t.Fatalf("superseded consumer closes = %d before readiness, want 1", old.closes.Load())
				}
				if tc.err != nil {
					if err := <-start; !errors.Is(err, tc.err) {
						t.Fatalf("Start() = %v, want %v", err, tc.err)
					}
					if srv.Health() || later.closes.Load() != 1 {
						t.Fatalf("failed startup still healthy = %t, later closes = %d", srv.Health(), later.closes.Load())
					}
					return
				}
				<-srv.Ready()
				if tc.replace && factory.byTopic("change").starts.Load() != 1 {
					t.Fatal("replacement consumer did not start")
				}
				if err := srv.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := <-start; err != nil {
					t.Fatal(err)
				}
				if old.closes.Load() != 1 {
					t.Fatalf("superseded consumer closes after Stop = %d, want 1", old.closes.Load())
				}
			})
		})
	}
}

func TestServerPrebuiltConsumersHaveOneStartAttempt(t *testing.T) {
	startErr := errors.New("consumer start failed")
	closeErr := errors.New("consumer close failed")
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{name: "after stop"},
		{name: "after rollback", rollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				factory := newFakeFactory()
				srv := galamq.NewServer(galamq.WithFactory(factory))
				handler := mq.OperationHandler{}
				consumer := &fakeConsumer{}
				if err := srv.RegisterConsumer("prebuilt", consumer, handler); err != nil {
					t.Fatal(err)
				}
				if err := srv.RegisterHandler(mq.ConsumerConfig{Topic: "factory"}, handler); err != nil {
					t.Fatal(err)
				}
				if tc.rollback {
					consumer.onClose = func(*fakeConsumer) error { return closeErr }
					failed := &fakeConsumer{onStart: func(*fakeConsumer) error { return startErr }}
					if err := srv.RegisterConsumer("failed", failed, handler); err != nil {
						t.Fatal(err)
					}
					err := srv.Start(nil)
					if !errors.Is(err, startErr) || !errors.Is(err, closeErr) || failed.closes.Load() != 1 {
						t.Fatalf("Start() = %v, failed consumer closes = %d", err, failed.closes.Load())
					}
				} else {
					stop := startServerAsync(t, srv)
					stop()
				}
				select {
				case <-srv.Ready():
					t.Fatal("Ready() should be reset and open after Stop/rollback")
				default:
				}
				firstFactoryConsumer := factory.byTopic("factory")
				started := make(chan error, 1)
				go func() { started <- srv.Start(t.Context()) }()
				synctest.Wait()
				<-srv.Ready()
				if !srv.Health() || factory.byTopic("factory") == firstFactoryConsumer {
					t.Fatal("restart did not create a fresh factory consumer")
				}
				if err := srv.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := <-started; err != nil {
					t.Fatal(err)
				}
				if consumer.starts.Load() != 1 || consumer.closes.Load() != 1 {
					t.Fatalf("prebuilt consumer starts = %d, closes = %d, want 1 each", consumer.starts.Load(), consumer.closes.Load())
				}
			})
		})
	}
}

func TestRuntimePrebuiltConsumerPreservesFactorySubscriptionOnRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		factory := newFakeFactory()
		srv := galamq.NewServer(galamq.WithFactory(factory))
		handler := mq.OperationHandler{}
		if err := srv.RegisterHandler(mq.ConsumerConfig{Topic: "topic"}, handler); err != nil {
			t.Fatal(err)
		}
		stop := startServerAsync(t, srv)
		first := factory.byTopic("topic")
		temporary := &fakeConsumer{}
		if err := srv.RegisterConsumer("topic", temporary, handler); err != nil {
			t.Fatal(err)
		}
		if first.closes.Load() != 1 || temporary.starts.Load() != 1 {
			t.Fatalf("runtime replacement: first closes = %d, temporary starts = %d", first.closes.Load(), temporary.starts.Load())
		}
		stop()
		started := make(chan error, 1)
		go func() { started <- srv.Start(t.Context()) }()
		synctest.Wait()
		if !srv.Health() || factory.byTopic("topic") == first {
			t.Fatal("restart did not restore the factory subscription")
		}
		if err := srv.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		if temporary.starts.Load() != 1 || temporary.closes.Load() != 1 {
			t.Fatalf("temporary consumer starts = %d, closes = %d, want 1 each", temporary.starts.Load(), temporary.closes.Load())
		}
	})
}

func TestServerCancellationDuringStartup(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{
		{name: "cancel start"},
		{name: "cancel stop waiter", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := galamq.NewServer()
				canStart := make(chan struct{})
				consumer := &fakeConsumer{onStart: func(*fakeConsumer) error {
					<-canStart
					return nil
				}}
				if err := srv.RegisterConsumer("topic", consumer, mq.OperationHandler{}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan error, 1)
				go func() { started <- srv.Start(ctx) }()
				synctest.Wait()
				var want error
				if tc.stop {
					stopCtx, cancelStop := context.WithCancel(t.Context())
					cancelStop()
					if err := srv.Stop(stopCtx); !errors.Is(err, context.Canceled) {
						t.Fatalf("Stop() = %v, want context.Canceled", err)
					}
				} else {
					cancel()
					want = context.Canceled
				}
				close(canStart)
				if err := <-started; !errors.Is(err, want) {
					t.Fatalf("Start() = %v, want %v", err, want)
				}
				if srv.Health() || consumer.closes.Load() != 1 {
					t.Fatalf("startup cancellation: health = %t, closes = %d", srv.Health(), consumer.closes.Load())
				}
			})
		})
	}
}

type drainingConsumer struct {
	fakeConsumer
	drain func(context.Context) error
}

func (c *drainingConsumer) Drain(ctx context.Context) error { return c.drain(ctx) }

func TestServerStopStartsAllDrainsWithinCallerBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := galamq.NewServer()
		entered := make(chan context.Context, 2)
		release := make(chan struct{})
		commitErr := errors.New("commit rejected during drain")
		for _, key := range []string{"one", "two"} {
			consumer := &drainingConsumer{drain: func(ctx context.Context) error {
				entered <- ctx
				<-release
				if key == "one" {
					return commitErr
				}
				return nil
			}}
			consumer.onClose = func(*fakeConsumer) error {
				return errors.New("Close called instead of Drain")
			}
			if err := srv.RegisterConsumer(key, consumer, mq.OperationHandler{}); err != nil {
				t.Fatal(err)
			}
		}
		started := make(chan error, 1)
		lifecycle, cancelLifecycle := context.WithCancel(t.Context())
		defer cancelLifecycle()
		go func() { started <- srv.Start(server.WithRequestBaseContext(lifecycle, t.Context())) }()
		<-srv.Ready()
		cancelLifecycle()
		synctest.Wait()
		if !srv.Health() {
			t.Fatal("lifecycle cancellation bypassed Gala's explicit drain budget")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- srv.Stop(ctx) }()
		synctest.Wait()
		if len(entered) != 2 {
			t.Errorf("started %d drains, want both before releasing either", len(entered))
		}
		for len(entered) > 0 {
			actual := <-entered
			deadline, ok := actual.Deadline()
			want, _ := ctx.Deadline()
			if !ok || !deadline.Equal(want) {
				t.Errorf("consumer deadline = %v, want %v", deadline, want)
			}
		}
		close(release)
		if err := <-stopped; !errors.Is(err, commitErr) {
			t.Fatalf("Stop() = %v, want drain commit error", err)
		}
		if err := <-started; err != nil {
			t.Fatal(err)
		}
	})
}

func TestServerStopReportsConsumerCloseErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := galamq.NewServer()
		canClose := make(chan struct{})
		closeErr := errors.New("failed to close consumer")
		consumer := &fakeConsumer{onClose: func(*fakeConsumer) error {
			<-canClose
			return closeErr
		}}
		if err := srv.RegisterConsumer("topic", consumer, mq.OperationHandler{}); err != nil {
			t.Fatal(err)
		}
		started := make(chan error, 1)
		go func() { started <- srv.Start(t.Context()) }()
		<-srv.Ready()
		stopped := make(chan error, 2)
		go func() { stopped <- srv.Stop(t.Context()) }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := srv.Stop(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("concurrent Stop() with canceled context = %v, want context.Canceled", err)
		}
		go func() { stopped <- srv.Stop(t.Context()) }()
		synctest.Wait()
		close(canClose)
		for range 2 {
			if err := <-stopped; !errors.Is(err, closeErr) {
				t.Fatalf("Stop() = %v, want %v", err, closeErr)
			}
		}
		if err := <-started; err != nil {
			t.Fatal(err)
		}
	})
}

func TestRuntimeRegistrationReportsBuilderFailures(t *testing.T) {
	buildErr := errors.New("broker unavailable")
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "builder error", err: buildErr, want: buildErr},
		{name: "nil consumer", want: galamq.ErrNilConsumer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := galamq.NewServer(galamq.WithConsumerBuilder(func(mq.ConsumerConfig) (mq.Consumer, error) {
				return nil, tc.err
			}))
			stop := startServerAsync(t, srv)
			defer stop()
			cfg := mq.ConsumerConfig{Topic: "topic"}
			if err := srv.RegisterHandler(cfg, nil); !errors.Is(err, galamq.ErrNilHandler) {
				t.Fatalf("RegisterHandler(nil) = %v, want ErrNilHandler", err)
			}
			if err := srv.RegisterHandler(cfg, mq.OperationHandler{}); !errors.Is(err, tc.want) {
				t.Fatalf("RegisterHandler() = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRuntimeUnsubscribeSupersedesInFlightRegister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		inStart := make(chan struct{})
		slow := &fakeConsumer{
			onStart: func(*fakeConsumer) error {
				close(inStart)
				<-release
				return nil
			},
		}
		srv := galamq.NewServer()
		stop := startServerAsync(t, srv)
		defer stop()

		regDone := make(chan error, 1)
		go func() {
			regDone <- srv.RegisterConsumer("orders", slow, mq.OperationHandler{})
		}()
		<-inStart

		// Unsubscribe while RegisterConsumer is still starting outside the lock.
		if err := srv.Unsubscribe("orders"); err != nil {
			t.Fatalf("Unsubscribe() = %v", err)
		}
		close(release)

		if err := <-regDone; err != nil {
			t.Fatalf("RegisterConsumer() = %v, want nil", err)
		}
		if slow.closes.Load() != 1 {
			t.Fatalf("superseded consumer closes = %d, want 1", slow.closes.Load())
		}
	})
}
