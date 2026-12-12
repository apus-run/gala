package cron

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/task"
	"github.com/apus-run/gala/components/task/cron"
	"github.com/apus-run/gala/server/middleware"
)

type fakeEngine struct {
	startCalls    atomic.Int32
	shutdownCalls atomic.Int32
	shutdownBlock chan struct{}
	shutdownErr   error

	mu   sync.Mutex
	jobs map[string]func()
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{jobs: make(map[string]func())}
}

func (f *fakeEngine) Start() { f.startCalls.Add(1) }

func (f *fakeEngine) Shutdown(context.Context) error {
	f.shutdownCalls.Add(1)
	if f.shutdownBlock != nil {
		<-f.shutdownBlock
	}
	return f.shutdownErr
}

func (f *fakeEngine) Add(jobID, _ string, run func(), _ ...cron.JobOption) error {
	f.mu.Lock()
	f.jobs[jobID] = run
	f.mu.Unlock()
	return nil
}

func (f *fakeEngine) Remove(jobID string) {
	f.mu.Lock()
	delete(f.jobs, jobID)
	f.mu.Unlock()
}

func (f *fakeEngine) RemoveAll() {
	f.mu.Lock()
	clear(f.jobs)
	f.mu.Unlock()
}

func (f *fakeEngine) Jobs() []cron.JobInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cron.JobInfo, 0, len(f.jobs))
	for id := range f.jobs {
		out = append(out, cron.JobInfo{ID: id})
	}
	return out
}

func (f *fakeEngine) Total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.jobs)
}

func (f *fakeEngine) trigger(jobID string) {
	f.mu.Lock()
	fn := f.jobs[jobID]
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func TestServerLifecycleAndRestart(t *testing.T) {
	existing := cron.New(cron.WithLocation(time.UTC))
	srv := NewServer(
		nil,
		WithCron(nil),
		WithCron(existing),
		WithCronOptions(nil, cron.WithInterval(time.Minute)),
	)
	if srv.Cron() != existing {
		t.Fatal("expected injected Cron instance")
	}

	if err := srv.Add("daily", "@daily", func(context.Context) error { return nil }, nil, WithCronJobOptions(nil, cron.SkipIfRunning())); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if srv.Total() != 1 || len(srv.Jobs()) != 1 || srv.Jobs()[0].ID != "daily" {
		t.Fatalf("unexpected jobs snapshot: total=%d jobs=%+v", srv.Total(), srv.Jobs())
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(nil) }()
	select {
	case <-srv.Ready():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for Ready()")
	}
	if !srv.Health() {
		t.Fatal("expected Health() == true")
	}
	// Idempotent Start while running.
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("duplicate Start = %v, want nil", err)
	}

	if err := srv.Stop(nil); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if srv.Health() {
		t.Fatal("expected Health() == false after Stop")
	}
	// Ready() must be reset after Stop.
	select {
	case <-srv.Ready():
		t.Fatal("expected Ready() open after Stop")
	default:
	}

	// Restart + ctx cancel.
	runCtx, cancel := context.WithCancel(context.Background())
	go func() { errCh <- srv.Start(runCtx) }()
	<-srv.Ready()
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start on ctx cancel = %v, want context.Canceled", err)
	}

	// Restart + Close.
	go func() { errCh <- srv.Start(context.Background()) }()
	<-srv.Ready()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("restarted Start error: %v", err)
	}

	srv.Remove("daily")
	if srv.Total() != 0 {
		t.Fatalf("expected 0 jobs after Remove, got %d", srv.Total())
	}
	_ = srv.Add("a", "@hourly", func(context.Context) error { return nil })
	_ = srv.Add("b", "@hourly", func(context.Context) error { return nil })
	srv.RemoveAll()
	if srv.Total() != 0 {
		t.Fatalf("expected 0 jobs after RemoveAll, got %d", srv.Total())
	}
}

func TestJobExecutionScopeMiddlewaresAndErrorHandler(t *testing.T) {
	var order []string
	var gotErrJob string
	var gotErr error
	boom := errors.New("job failed")

	srvMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "srv:"+req.(string))
			res, err := next(ctx, req)
			order = append(order, "srv-after")
			return res, err
		}
	}
	jobMW := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			order = append(order, "job:"+req.(string))
			res, err := next(ctx, req)
			order = append(order, "job-after")
			return res, err
		}
	}

	eng := newFakeEngine()
	srv := NewServer(
		WithMiddlewares(nil, srvMW),
		WithErrorHandler(nil),
		WithErrorHandler(func(jobID string, err error) {
			gotErrJob = jobID
			gotErr = err
		}),
	)
	srv.engine = eng

	var seenCtxs []context.Context
	if err := srv.Add("sync", "@hourly", func(ctx context.Context) error {
		order = append(order, "fn")
		seenCtxs = append(seenCtxs, ctx)
		return boom
	}, WithJobMiddlewares(nil, jobMW)); err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	eng.trigger("sync")
	eng.trigger("sync")

	wantOrder := []string{
		"srv:sync", "job:sync", "fn", "job-after", "srv-after",
		"srv:sync", "job:sync", "fn", "job-after", "srv-after",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order=%v, want %v", order, wantOrder)
	}
	if gotErrJob != "sync" || !errors.Is(gotErr, boom) {
		t.Fatalf("errorHandler got (%q, %v), want (sync, boom)", gotErrJob, gotErr)
	}
	if len(seenCtxs) != 2 || seenCtxs[0] == seenCtxs[1] {
		t.Fatal("expected distinct scoped context per execution")
	}

	// Fast path (no middlewares) + WithDisableScope(true) + nil baseCtx fallback + defaultErrorHandler.
	eng2 := newFakeEngine()
	srv2 := NewServer(WithDisableScope(true))
	srv2.engine = eng2
	srv2.baseCtx = nil
	var gotCtx context.Context
	if err := srv2.Add("fast", "@hourly", func(ctx context.Context) error {
		gotCtx = ctx
		return errors.New("default logged error")
	}); err != nil {
		t.Fatal(err)
	}
	eng2.trigger("fast")
	if gotCtx == nil {
		t.Fatal("expected non-nil fallback context")
	}
}

func TestStopTimeoutStoppingGuardsAndValidation(t *testing.T) {
	var nilSrv *Server
	if nilSrv.Cron() != nil || nilSrv.Jobs() != nil || nilSrv.Total() != 0 {
		t.Fatal("expected zero values from nil server")
	}
	nilSrv.Remove("a")
	nilSrv.RemoveAll()
	if err := nilSrv.Add("a", "@hourly", func(context.Context) error { return nil }); !errors.Is(err, ErrNilServer) {
		t.Fatalf("nil Add = %v, want ErrNilServer", err)
	}

	srv := NewServer()
	if err := srv.Add("", "@hourly", func(context.Context) error { return nil }); !errors.Is(err, ErrEmptyJobID) {
		t.Fatalf("empty jobID = %v, want ErrEmptyJobID", err)
	}
	if err := srv.Add("a", "@hourly", nil); !errors.Is(err, ErrNilHandler) {
		t.Fatalf("nil handler = %v, want ErrNilHandler", err)
	}
	srv.Remove("")
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatalf("Stop on stopped server = %v, want nil", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Start(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start(canceled) = %v, want context.Canceled", err)
	}

	// Slow shutdown tests ErrServerStopping + concurrent Stop timeout & completion.
	block := make(chan struct{})
	stopErr := errors.New("lease release failed")
	eng := newFakeEngine()
	eng.shutdownBlock = block
	eng.shutdownErr = stopErr
	srv.engine = eng

	startDone := make(chan error, 1)
	go func() { startDone <- srv.Start(context.Background()) }()
	<-srv.Ready()

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer shortCancel()
	if err := srv.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(shortCtx) = %v, want DeadlineExceeded", err)
	}

	if err := srv.Start(context.Background()); !errors.Is(err, ErrServerStopping) {
		t.Fatalf("Start while stopping = %v, want ErrServerStopping", err)
	}

	shortCtx2, shortCancel2 := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer shortCancel2()
	if err := srv.Stop(shortCtx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent Stop(shortCtx2) = %v, want DeadlineExceeded", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- srv.Stop(context.Background()) }()
	time.Sleep(15 * time.Millisecond)
	close(block)

	if err := <-waitCh; !errors.Is(err, stopErr) {
		t.Fatalf("waiting Stop = %v, want stopErr", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start returned %v, want nil", err)
	}
}

type retryLocker struct {
	calls atomic.Int32
	err   error
}

func (l *retryLocker) Lock(context.Context) error    { return nil }
func (l *retryLocker) Refresh(context.Context) error { return nil }
func (l *retryLocker) Unlock(context.Context) error {
	if l.calls.Add(1) == 1 {
		return l.err
	}
	return nil
}

func TestCanceledStartReportsAndRetriesLeaseRelease(t *testing.T) {
	lease := &retryLocker{err: errors.New("lease release failed")}
	s := NewServer(WithCronOptions(cron.WithInterval(5*time.Millisecond),
		cron.WithLockerProvider(func(context.Context, string) (task.Locker, error) { return lease, nil })))
	entered := make(chan struct{}, 1)
	if err := s.Add("test", "* * * * *", func(ctx context.Context) error {
		entered <- struct{}{}
		<-ctx.Done()
		return nil
	}, WithCronJobOptions(cron.SkipIfRunning())); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no real cron tick")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !errors.Is(err, lease.err) {
			t.Fatalf("Start lost shutdown cause: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown stuck")
	}
	if s.Health() || lease.calls.Load() != 1 {
		t.Fatal("unexpected state after failed release")
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if lease.calls.Load() != 2 {
		t.Fatalf("unlock calls=%d want 2", lease.calls.Load())
	}
	ready := s.Ready()
	go func() { done <- s.Start(t.Context()) }()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("restart did not become ready")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
