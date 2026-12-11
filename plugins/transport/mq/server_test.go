package mq_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala"
	"github.com/apus-run/gala/components/mq"
	galamq "github.com/apus-run/gala/plugins/transport/mq"
)

type fakeConsumer struct {
	name string
	cfg  mq.ConsumerConfig

	mu      sync.Mutex
	handler mq.ConsumerHandler

	starts atomic.Int32
	closes atomic.Int32

	onStart func(*fakeConsumer) error
	onClose func(*fakeConsumer) error
}

func (c *fakeConsumer) RegisterHandler(h mq.ConsumerHandler) {
	c.mu.Lock()
	c.handler = h
	c.mu.Unlock()
}

func (c *fakeConsumer) Start() error {
	c.starts.Add(1)
	if c.onStart != nil {
		return c.onStart(c)
	}
	return nil
}

func (c *fakeConsumer) Close() error {
	c.closes.Add(1)
	if c.onClose != nil {
		return c.onClose(c)
	}
	return nil
}

func (c *fakeConsumer) deliver(ctx context.Context, msg *mq.MessageExt) error {
	c.mu.Lock()
	h := c.handler
	c.mu.Unlock()
	if h == nil {
		return errors.New("fakeConsumer: handler not registered")
	}
	return h.HandleMessage(ctx, msg)
}

type fakeFactory struct {
	mu         sync.Mutex
	consumers  []*fakeConsumer
	closeOrder []string
	onNew      func(cfg mq.ConsumerConfig, c *fakeConsumer) error
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{}
}

func (f *fakeFactory) NewProducer(mq.ProducerConfig) (mq.Producer, error) {
	return nil, mq.ErrUnsupported
}

func (f *fakeFactory) NewConsumer(cfg mq.ConsumerConfig) (mq.Consumer, error) {
	c := &fakeConsumer{
		name: cfg.Topic,
		cfg:  cfg,
	}
	c.onClose = func(fc *fakeConsumer) error {
		f.mu.Lock()
		f.closeOrder = append(f.closeOrder, fc.name)
		f.mu.Unlock()
		return nil
	}
	if f.onNew != nil {
		if err := f.onNew(cfg, c); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	f.consumers = append(f.consumers, c)
	f.mu.Unlock()
	return c, nil
}

func (f *fakeFactory) lastConsumer() *fakeConsumer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.consumers[len(f.consumers)-1]
}

func (f *fakeFactory) byTopic(topic string) *fakeConsumer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.consumers) - 1; i >= 0; i-- {
		if f.consumers[i].cfg.Topic == topic {
			return f.consumers[i]
		}
	}
	return nil
}

func (f *fakeFactory) closedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.closeOrder)
}

func (f *fakeFactory) allConsumers() []*fakeConsumer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.consumers)
}

func startServerAsync(t *testing.T, srv *galamq.Server) func() {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(context.Background())
	}()
	select {
	case <-srv.Ready():
	case err := <-errCh:
		t.Fatalf("Start() exited before Ready(): %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ready()")
	}
	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Stop(stopCtx); err != nil {
			t.Fatalf("Stop() error = %v", err)
		}
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("Start() returned error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Start() did not return after Stop()")
		}
	}
}

func TestServerLifecyclePreStartBufferAndReverseClose(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(galamq.WithFactory(factory))

	if srv.Health() {
		t.Fatal("Health() = true before Start")
	}
	select {
	case <-srv.Ready():
		t.Fatal("Ready() closed before Start")
	default:
	}

	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t1", ConsumerGroup: "g1"}, noop); err != nil {
		t.Fatal(err)
	}
	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t2", ConsumerGroup: "g2"}, noop); err != nil {
		t.Fatal(err)
	}

	var prebuiltClosed atomic.Bool
	prebuilt := &fakeConsumer{
		name: "prebuilt",
		onClose: func(*fakeConsumer) error {
			prebuiltClosed.Store(true)
			factory.mu.Lock()
			factory.closeOrder = append(factory.closeOrder, "prebuilt")
			factory.mu.Unlock()
			return nil
		},
	}
	if err := srv.RegisterConsumer("prebuilt", prebuilt, mq.ConsumerHandler(mq.OperationHandler{})); err != nil {
		t.Fatal(err)
	}

	if len(factory.allConsumers()) != 0 || prebuilt.starts.Load() != 0 {
		t.Fatal("consumers should not start before Server.Start")
	}

	stop := startServerAsync(t, srv)
	if !srv.Health() {
		t.Fatal("Health() = false while running")
	}
	if len(factory.allConsumers()) != 2 || prebuilt.starts.Load() != 1 {
		t.Fatalf("unexpected started count: factory=%d prebuilt=%d", len(factory.allConsumers()), prebuilt.starts.Load())
	}

	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("duplicate Start() error = %v", err)
	}

	stop()

	if srv.Health() {
		t.Fatal("Health() = true after Stop")
	}
	if !prebuiltClosed.Load() {
		t.Fatal("prebuilt consumer was not closed")
	}
	wantClose := []string{"prebuilt", "t2", "t1"}
	if got := factory.closedNames(); !slices.Equal(got, wantClose) {
		t.Fatalf("close order = %v, want %v", got, wantClose)
	}
}

func TestServerRuntimeSubscribeLockFreeAndReplace(t *testing.T) {
	factory := newFakeFactory()
	inStart := make(chan struct{})
	releaseStart := make(chan struct{})

	factory.onNew = func(cfg mq.ConsumerConfig, c *fakeConsumer) error {
		if cfg.Topic == "slow-topic" {
			c.onStart = func(*fakeConsumer) error {
				close(inStart)
				<-releaseStart
				return nil
			}
		}
		return nil
	}

	srv := galamq.NewServer(galamq.WithFactory(factory))
	stop := startServerAsync(t, srv)
	defer stop()

	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "slow-topic"}, noop)
	}()

	select {
	case <-inStart:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-topic did not enter Start")
	}

	if !srv.Health() {
		t.Fatal("Health() = false during runtime subscribe")
	}
	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "fast-topic"}, noop, galamq.WithSubKey("shared-key")); err != nil {
		t.Fatalf("fast-topic runtime subscribe error = %v", err)
	}
	firstFast := factory.byTopic("fast-topic")

	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "fast-topic"}, noop, galamq.WithSubKey("shared-key")); err != nil {
		t.Fatalf("replace runtime subscribe error = %v", err)
	}
	if firstFast.closes.Load() != 1 {
		t.Fatalf("replaced consumer closes = %d, want 1", firstFast.closes.Load())
	}

	close(releaseStart)
	if err := <-slowDone; err != nil {
		t.Fatalf("slow-topic subscribe error = %v", err)
	}
}

func TestServerRuntimeSubscribeRaceWithStopSelfClean(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		factory := newFakeFactory()
		inStart := make(chan struct{})
		releaseStart := make(chan struct{})
		var racedConsumer *fakeConsumer

		factory.onNew = func(cfg mq.ConsumerConfig, c *fakeConsumer) error {
			if cfg.Topic == "raced" {
				racedConsumer = c
				c.onStart = func(*fakeConsumer) error {
					close(inStart)
					<-releaseStart
					return nil
				}
			}
			return nil
		}

		srv := galamq.NewServer(galamq.WithFactory(factory))
		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- srv.Start(context.Background())
		}()
		<-srv.Ready()

		noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
		regErrCh := make(chan error, 1)
		go func() {
			regErrCh <- galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "raced"}, noop)
		}()

		<-inStart
		stopErrCh := make(chan error, 1)
		go func() { stopErrCh <- srv.Stop(context.Background()) }()
		<-startErrCh
		synctest.Wait()
		var stopReturned bool
		select {
		case err := <-stopErrCh:
			stopReturned = true
			t.Errorf("Stop returned before the in-flight consumer was released: %v", err)
		default:
		}

		close(releaseStart)
		if err := <-regErrCh; !errors.Is(err, galamq.ErrServerStopping) {
			t.Fatalf("raced RegisterSubscriber err = %v, want ErrServerStopping", err)
		}
		if racedConsumer == nil || racedConsumer.closes.Load() != 1 {
			t.Fatalf("raced consumer was not self-cleaned: closes=%d", racedConsumer.closes.Load())
		}
		if !stopReturned {
			if err := <-stopErrCh; err != nil {
				t.Fatalf("Stop() error = %v", err)
			}
		}
	})
}

func TestServerStartFailureReverseRollback(t *testing.T) {
	factory := newFakeFactory()
	errBoom := errors.New("broker unavailable")
	failSecond := true

	factory.onNew = func(cfg mq.ConsumerConfig, c *fakeConsumer) error {
		if cfg.Topic == "t2" && failSecond {
			c.onStart = func(*fakeConsumer) error {
				return errBoom
			}
		}
		return nil
	}

	srv := galamq.NewServer(galamq.WithFactory(factory))
	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t1"}, noop)
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t2"}, noop)
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t3"}, noop)

	err := srv.Start(context.Background())
	if !errors.Is(err, errBoom) {
		t.Fatalf("Start() err = %v, want errBoom", err)
	}
	if srv.Health() {
		t.Fatal("Health() = true after failed Start")
	}

	if got := factory.closedNames(); !slices.Equal(got, []string{"t2", "t1"}) {
		t.Fatalf("rollback close order = %v, want [t2 t1]", got)
	}

	failSecond = false
	stop := startServerAsync(t, srv)
	defer stop()
	if !srv.Health() {
		t.Fatal("Health() = false after retry Start")
	}
}

func TestServerStartCanceledAndStopDuringStarting(t *testing.T) {
	t.Run("pre-canceled context", func(t *testing.T) {
		srv := galamq.NewServer(galamq.WithFactory(newFakeFactory()))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := srv.Start(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("concurrent Stop during stateStarting rolls back cleanly", func(t *testing.T) {
		factory := newFakeFactory()
		inStart := make(chan struct{})
		releaseStart := make(chan struct{})
		factory.onNew = func(cfg mq.ConsumerConfig, c *fakeConsumer) error {
			if cfg.Topic == "t1" {
				c.onStart = func(*fakeConsumer) error {
					close(inStart)
					<-releaseStart
					return nil
				}
			}
			return nil
		}

		srv := galamq.NewServer(galamq.WithFactory(factory))
		noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
		_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t1"}, noop)
		_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "t2"}, noop)

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- srv.Start(context.Background())
		}()

		<-inStart
		if err := srv.Start(context.Background()); err != nil {
			t.Fatalf("Start during starting = %v, want nil", err)
		}

		stopErrCh := make(chan error, 1)
		go func() {
			stopErrCh <- srv.Stop(context.Background())
		}()
		time.Sleep(20 * time.Millisecond)
		close(releaseStart)

		if err := <-startErrCh; err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		if err := <-stopErrCh; err != nil {
			t.Fatalf("Stop() error = %v", err)
		}
		if got := factory.closedNames(); !slices.Equal(got, []string{"t1"}) {
			t.Fatalf("expected t1 rolled back, got %v", got)
		}
	})
}

func TestServerStopTimeoutAndStoppingStateGuards(t *testing.T) {
	factory := newFakeFactory()
	inClose := make(chan struct{})
	releaseClose := make(chan struct{})
	factory.onNew = func(cfg mq.ConsumerConfig, c *fakeConsumer) error {
		c.onClose = func(*fakeConsumer) error {
			close(inClose)
			<-releaseClose
			return nil
		}
		return nil
	}

	srv := galamq.NewServer(galamq.WithFactory(factory))
	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "slow-close"}, noop)

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(context.Background())
	}()
	<-srv.Ready()

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := srv.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(shortCtx) = %v, want DeadlineExceeded", err)
	}
	<-startErrCh
	<-inClose

	if err := srv.Start(context.Background()); !errors.Is(err, galamq.ErrServerStopping) {
		t.Fatalf("Start during stopping = %v, want ErrServerStopping", err)
	}
	if err := galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "x"}, noop); !errors.Is(err, galamq.ErrServerStopping) {
		t.Fatalf("Register during stopping = %v, want ErrServerStopping", err)
	}

	waitStopCh := make(chan error, 1)
	go func() {
		waitStopCh <- srv.Stop(context.Background())
	}()
	close(releaseClose)
	if err := <-waitStopCh; err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
}

func TestServerUnsubscribeAndValidation(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(
		galamq.WithFactory(nil),
		galamq.WithConsumerBuilder(nil),
		galamq.WithConsumerBuilder(factory.NewConsumer),
	)

	if err := srv.Stop(nil); err != nil {
		t.Fatalf("Stop before Start = %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close before Start = %v", err)
	}

	var nilSrv *galamq.Server
	if err := nilSrv.RegisterHandler(mq.ConsumerConfig{Topic: "t"}, mq.OperationHandler{}); !errors.Is(err, galamq.ErrNilServer) {
		t.Fatalf("nil RegisterHandler err = %v, want ErrNilServer", err)
	}
	if err := nilSrv.RegisterConsumer("k", &fakeConsumer{}, mq.OperationHandler{}); !errors.Is(err, galamq.ErrNilServer) {
		t.Fatalf("nil RegisterConsumer err = %v, want ErrNilServer", err)
	}
	if err := nilSrv.Unsubscribe("k"); !errors.Is(err, galamq.ErrNilServer) {
		t.Fatalf("nil Unsubscribe err = %v, want ErrNilServer", err)
	}

	// Start(ctx) exits and stops active consumers when ctx is canceled while running.
	cancelFactory := newFakeFactory()
	cancelSrv := galamq.NewServer(galamq.WithFactory(cancelFactory))
	if err := cancelSrv.RegisterHandler(mq.ConsumerConfig{Topic: "cancel-run"}, mq.OperationHandler{}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	startErrCh := make(chan error, 1)
	go func() { startErrCh <- cancelSrv.Start(runCtx) }()
	<-cancelSrv.Ready()
	cancelRun()
	if err := <-startErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start on ctx cancel = %v, want context.Canceled", err)
	}
	if cancelSrv.Health() || cancelFactory.byTopic("cancel-run").closes.Load() != 1 {
		t.Fatal("expected server stopped and consumer closed on Start ctx cancel")
	}

	if err := srv.RegisterConsumer("", &fakeConsumer{}, mq.OperationHandler{}); !errors.Is(err, galamq.ErrEmptySubscription) {
		t.Fatalf("empty key err = %v", err)
	}
	if err := srv.RegisterConsumer("k", nil, mq.OperationHandler{}); !errors.Is(err, galamq.ErrNilConsumer) {
		t.Fatalf("nil consumer err = %v", err)
	}
	if err := srv.RegisterConsumer("k", &fakeConsumer{}, nil); !errors.Is(err, galamq.ErrNilHandler) {
		t.Fatalf("nil handler err = %v", err)
	}
	if err := srv.Unsubscribe(""); !errors.Is(err, galamq.ErrEmptySubscription) {
		t.Fatalf("Unsubscribe empty err = %v", err)
	}

	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "removed-before-start"}, noop)
	if err := srv.Unsubscribe("removed-before-start"); err != nil {
		t.Fatalf("Unsubscribe before start = %v", err)
	}
	_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: "active-topic"}, noop)

	stop := startServerAsync(t, srv)
	defer stop()

	if len(factory.allConsumers()) != 1 {
		t.Fatalf("expected only 1 active consumer, got %d", len(factory.allConsumers()))
	}

	activeC := factory.byTopic("active-topic")
	if err := srv.Unsubscribe("active-topic"); err != nil {
		t.Fatalf("Unsubscribe running = %v", err)
	}
	if activeC.closes.Load() != 1 {
		t.Fatalf("Unsubscribe did not close consumer")
	}
}

func TestServerConcurrentRaceStress(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(galamq.WithFactory(factory))
	noop := func(context.Context, *mq.MessageExt, *orderEvent) error { return nil }

	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			topic := fmt.Sprintf("topic-%d", id%4)
			for range 10 {
				_ = galamq.RegisterSubscriber[orderEvent](srv, mq.ConsumerConfig{Topic: topic}, noop)
				_ = srv.Health()
				if id%3 == 0 {
					go func() { _ = srv.Start(context.Background()) }()
				}
				if id%3 == 1 {
					_ = srv.Stop(context.Background())
				}
				if id%3 == 2 {
					_ = srv.Unsubscribe(topic)
				}
			}
		}(i)
	}
	wg.Wait()

	if err := srv.Close(); err != nil {
		t.Fatalf("final Close() error = %v", err)
	}

	for _, c := range factory.allConsumers() {
		if c.starts.Load() > 0 && c.closes.Load() == 0 {
			t.Fatalf("leaked consumer %q: starts=%d closes=0", c.name, c.starts.Load())
		}
	}
}

func TestServerGalaIntegration(t *testing.T) {
	factory := newFakeFactory()
	srv := galamq.NewServer(galamq.WithFactory(factory))

	received := make(chan string, 1)
	if err := galamq.RegisterSubscriber[orderEvent](
		srv,
		mq.ConsumerConfig{Topic: "orders", ConsumerGroup: "worker"},
		func(_ context.Context, _ *mq.MessageExt, evt *orderEvent) error {
			received <- evt.OrderID
			return nil
		},
	); err != nil {
		t.Fatal(err)
	}

	app := gala.New(
		gala.WithName("mq-integration-test"),
		gala.WithServers(srv),
		gala.WithStopTimeout(2*time.Second),
	)

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- app.Run()
	}()

	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for srv.Ready() under gala.Service")
	}

	msg := &mq.MessageExt{
		Message: mq.Message{
			Topic: "orders",
			Body:  []byte(`{"order_id":"ord-777","amount":100}`),
		},
	}
	if err := factory.lastConsumer().deliver(context.Background(), msg); err != nil {
		t.Fatalf("deliver error = %v", err)
	}
	if got := <-received; got != "ord-777" {
		t.Fatalf("received = %q, want ord-777", got)
	}

	if err := app.Stop(); err != nil {
		t.Fatalf("app.Stop() error = %v", err)
	}
	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("app.Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("app.Run() did not exit after app.Stop()")
	}
}
