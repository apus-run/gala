package asynq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibiken/asynq"
)

type fakeSchedulerRunner struct {
	startErr      error
	startDelay    time.Duration
	shutdownBlock chan struct{}
	startCalls    atomic.Int32
	shutdownCalls atomic.Int32

	mu      sync.Mutex
	seq     int
	entries map[string]*asynq.Task
}

func newFakeSchedulerRunner() *fakeSchedulerRunner {
	return &fakeSchedulerRunner{entries: make(map[string]*asynq.Task)}
}

func (f *fakeSchedulerRunner) Start(context.Context, []string) error {
	f.startCalls.Add(1)
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	return f.startErr
}

func (f *fakeSchedulerRunner) Shutdown() {
	f.shutdownCalls.Add(1)
	if f.shutdownBlock != nil {
		<-f.shutdownBlock
	}
}

func (f *fakeSchedulerRunner) Register(_ string, task *asynq.Task, _ ...asynq.Option) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("entry-%d", f.seq)
	f.entries[id] = task
	return id, nil
}

func (f *fakeSchedulerRunner) Unregister(entryID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, entryID)
	return nil
}

func TestSchedulerLifecycleRegisterAndRestart(t *testing.T) {
	real := defaultSchedulerFactory(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}, &asynq.SchedulerOpts{Location: time.UTC})
	real.Shutdown()

	r := newFakeSchedulerRunner()
	s := NewScheduler(
		nil,
		WithSchedulerRedisConnOpt(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}),
		WithSchedulerRedisURI("redis://127.0.0.1:6379/0"),
		WithSchedulerRedisAddr("127.0.0.1:6379"),
		WithSchedulerOpts(nil),
		WithSchedulerOpts(&asynq.SchedulerOpts{Location: time.UTC}),
		WithSchedulerCodec(nil),
		WithSchedulerCodecName("json"),
	)
	s.factory = func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner { return r }

	// Register before Start + Unregister.
	id, err := RegisterPeriodicTask(s, "@every 1m", "email:digest", emailPayload{To: "ops@example.com"})
	if err != nil || id == "" {
		t.Fatalf("RegisterPeriodicTask failed: id=%q err=%v", id, err)
	}
	if err := s.Unregister(id); err != nil {
		t.Fatalf("Unregister failed: %v", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.Start(nil) }()
	select {
	case <-s.Ready():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for Scheduler Ready()")
	}
	if !s.Health() {
		t.Fatal("expected Health() == true")
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("duplicate Start = %v, want nil", err)
	}

	if err := s.Stop(nil); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if s.Health() {
		t.Fatal("expected Health() == false after Stop")
	}

	// Restart + ctx cancel.
	runCtx, cancel := context.WithCancel(context.Background())
	go func() { errCh <- s.Start(runCtx) }()
	<-s.Ready()
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start on ctx cancel = %v, want context.Canceled", err)
	}

	// Restart + Close.
	go func() { errCh <- s.Start(context.Background()) }()
	<-s.Ready()
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("restarted Start error: %v", err)
	}
	if r.startCalls.Load() != 3 || r.shutdownCalls.Load() != 3 {
		t.Fatalf("calls: start=%d shutdown=%d, want 3/3", r.startCalls.Load(), r.shutdownCalls.Load())
	}
}

func TestSchedulerValidationAndStoppingPaths(t *testing.T) {
	var nilSched *Scheduler
	if _, err := nilSched.Register("@daily", asynq.NewTask("t", nil)); !errors.Is(err, ErrNilScheduler) {
		t.Fatalf("nil Register = %v, want ErrNilScheduler", err)
	}
	if err := nilSched.Unregister("e1"); !errors.Is(err, ErrNilScheduler) {
		t.Fatalf("nil Unregister = %v, want ErrNilScheduler", err)
	}
	if _, err := RegisterPeriodicTask(nilSched, "@daily", "t", emailPayload{}); !errors.Is(err, ErrNilScheduler) {
		t.Fatalf("nil RegisterPeriodicTask = %v, want ErrNilScheduler", err)
	}

	noRedis := NewScheduler()
	if err := noRedis.Unregister(""); !errors.Is(err, ErrEmptyEntryID) {
		t.Fatalf("empty entryID = %v, want ErrEmptyEntryID", err)
	}
	if err := noRedis.Unregister("missing"); err != nil {
		t.Fatalf("Unregister before runner = %v, want nil", err)
	}
	if _, err := noRedis.Register("", asynq.NewTask("t", nil)); !errors.Is(err, ErrEmptyCronSpec) {
		t.Fatalf("empty spec = %v, want ErrEmptyCronSpec", err)
	}
	if _, err := noRedis.Register("@daily", nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("nil task = %v, want ErrNilTask", err)
	}
	if _, err := noRedis.Register("@daily", asynq.NewTask("t", nil)); !errors.Is(err, ErrMissingRedisConn) {
		t.Fatalf("missing redis Register = %v, want ErrMissingRedisConn", err)
	}
	if err := noRedis.Start(context.Background()); !errors.Is(err, ErrMissingRedisConn) {
		t.Fatalf("missing redis Start = %v, want ErrMissingRedisConn", err)
	}
	if err := noRedis.Stop(context.Background()); err != nil {
		t.Fatalf("Stop on stopped = %v, want nil", err)
	}

	badURI := NewScheduler(WithSchedulerRedisURI("://bad"))
	if err := badURI.Start(context.Background()); err == nil {
		t.Fatal("expected invalid URI error")
	}

	badCodec := NewScheduler(WithSchedulerRedisAddr("127.0.0.1:6379"), WithSchedulerCodecName("unknown"))
	if _, err := RegisterPeriodicTask(badCodec, "@daily", "t", emailPayload{}); !errors.Is(err, ErrNilCodec) {
		t.Fatalf("unknown codec = %v, want ErrNilCodec", err)
	}
	customCodec := NewScheduler(WithSchedulerRedisAddr("127.0.0.1:6379"), WithSchedulerCodec(stubCodec{name: "s", val: "v"}))
	if _, err := RegisterPeriodicTask(customCodec, "@daily", "", emailPayload{}); !errors.Is(err, ErrEmptyPattern) {
		t.Fatalf("empty typename = %v, want ErrEmptyPattern", err)
	}

	// Pre-canceled Start & start error.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := customCodec.Start(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Start = %v, want context.Canceled", err)
	}
	boom := errors.New("scheduler start boom")
	failSched := NewScheduler(WithSchedulerRedisAddr("127.0.0.1:6379"))
	failSched.factory = func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner {
		r := newFakeSchedulerRunner()
		r.startErr = boom
		return r
	}
	if err := failSched.Start(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("start error = %v, want boom", err)
	}

	// Stop while stopping + Register/Start while stopping.
	block := make(chan struct{})
	r := newFakeSchedulerRunner()
	r.shutdownBlock = block
	s := NewScheduler(WithSchedulerRedisAddr("127.0.0.1:6379"))
	s.factory = func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner { return r }
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	<-s.Ready()

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer shortCancel()
	if err := s.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop timeout = %v, want DeadlineExceeded", err)
	}
	if err := s.Start(context.Background()); !errors.Is(err, ErrServerStopping) {
		t.Fatalf("Start while stopping = %v, want ErrServerStopping", err)
	}
	if _, err := s.Register("@daily", asynq.NewTask("t", nil)); !errors.Is(err, ErrServerStopping) {
		t.Fatalf("Register while stopping = %v, want ErrServerStopping", err)
	}
	shortCtx2, shortCancel2 := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer shortCancel2()
	if err := s.Stop(shortCtx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent Stop timeout = %v, want DeadlineExceeded", err)
	}
	waitStop := make(chan error, 1)
	go func() { waitStop <- s.Stop(context.Background()) }()
	close(block)
	if err := <-waitStop; err != nil {
		t.Fatalf("waiting Stop = %v, want nil", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	// Stop while stateStarting (timeout + wait).
	slow := newFakeSchedulerRunner()
	slow.startDelay = 70 * time.Millisecond
	s2 := NewScheduler(WithSchedulerRedisAddr("127.0.0.1:6379"))
	s2.factory = func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner { return slow }
	ch2 := make(chan error, 1)
	go func() { ch2 <- s2.Start(context.Background()) }()
	time.Sleep(15 * time.Millisecond)
	if err := s2.Start(context.Background()); err != nil {
		t.Fatalf("Start while starting = %v, want nil", err)
	}
	sc, scCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer scCancel()
	if err := s2.Stop(sc); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop while starting timeout = %v, want DeadlineExceeded", err)
	}
	if err := s2.Stop(context.Background()); err != nil {
		t.Fatalf("Stop waiting after starting = %v, want nil", err)
	}
	if err := <-ch2; err != nil {
		t.Fatalf("Start interrupted by stopRequested = %v, want nil", err)
	}
}

type fakeInspector struct {
	steps []struct {
		info *asynq.TaskInfo
		err  error
	}
	idx atomic.Int32
}

func (f *fakeInspector) GetTaskInfo(_, _ string) (*asynq.TaskInfo, error) {
	i := int(f.idx.Add(1)) - 1
	if i >= len(f.steps) {
		i = len(f.steps) - 1
	}
	return f.steps[i].info, f.steps[i].err
}

func TestWaitResult(t *testing.T) {
	if _, err := WaitResult(context.Background(), nil, "default", "id", 0); !errors.Is(err, ErrNilInspector) {
		t.Fatalf("nil inspector = %v, want ErrNilInspector", err)
	}

	// Retry -> Completed.
	ins1 := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{info: &asynq.TaskInfo{State: asynq.TaskStateRetry}},
			{info: &asynq.TaskInfo{State: asynq.TaskStateCompleted, Result: []byte("ok")}},
		},
	}
	info, err := WaitResult(nil, ins1, "default", "id-1", 5*time.Millisecond)
	if err != nil || info == nil || string(info.Result) != "ok" {
		t.Fatalf("WaitResult completed: info=%+v err=%v", info, err)
	}

	// Missing records cannot establish completion, even with Retention=0.
	ins2 := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{err: asynq.ErrTaskNotFound},
		},
	}
	if info, err := WaitResult(context.Background(), ins2, "default", "id-2", 0); !errors.Is(err, asynq.ErrTaskNotFound) || info != nil {
		t.Fatalf("WaitResult ErrTaskNotFound: info=%+v err=%v", info, err)
	}

	// Nil TaskInfo with nil error returns cleanly without panicking.
	insNil := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{info: nil, err: nil},
		},
	}
	if info, err := WaitResult(context.Background(), insNil, "default", "id-nil", time.Millisecond); !errors.Is(err, asynq.ErrTaskNotFound) || info != nil {
		t.Fatalf("WaitResult nil info: info=%+v err=%v", info, err)
	}

	// Archived returns ErrTaskArchived.
	ins3 := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{info: &asynq.TaskInfo{State: asynq.TaskStateArchived, LastErr: "bad payload"}},
		},
	}
	if _, err := WaitResult(context.Background(), ins3, "default", "id-3", time.Millisecond); !errors.Is(err, ErrTaskArchived) {
		t.Fatalf("WaitResult archived = %v, want ErrTaskArchived", err)
	}

	// Unexpected inspector error propagated.
	boom := errors.New("redis down")
	ins4 := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{err: boom},
		},
	}
	if _, err := WaitResult(context.Background(), ins4, "default", "id-4", time.Millisecond); !errors.Is(err, boom) {
		t.Fatalf("WaitResult err = %v, want boom", err)
	}

	// Context timeout while active.
	ins5 := &fakeInspector{
		steps: []struct {
			info *asynq.TaskInfo
			err  error
		}{
			{info: &asynq.TaskInfo{State: asynq.TaskStateActive}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if _, err := WaitResult(ctx, ins5, "default", "id-5", 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitResult timeout = %v, want DeadlineExceeded", err)
	}
}

type blockingInspector struct {
	entered chan struct{}
	release chan struct{}
}

func (i blockingInspector) GetTaskInfo(string, string) (*asynq.TaskInfo, error) {
	close(i.entered)
	<-i.release
	return &asynq.TaskInfo{State: asynq.TaskStateCompleted}, nil
}

func TestWaitResultCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	unused := &fakeInspector{}
	if _, err := WaitResult(canceled, unused, "q", "id", 0); !errors.Is(err, context.Canceled) || unused.idx.Load() != 0 {
		t.Fatalf("canceled wait queried inspector or returned %v", err)
	}
	inspector := blockingInspector{make(chan struct{}), make(chan struct{})}
	defer close(inspector.release)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := WaitResult(ctx, inspector, "q", "task", time.Second)
		done <- err
	}()
	select {
	case <-inspector.entered:
	case <-time.After(time.Second):
		t.Fatal("lookup did not start")
	}
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitResult returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation waited for blocked inspector")
	}
}

func TestSchedulerHealthTracksQueues(t *testing.T) {
	var postCalls, errorCalls atomic.Int32
	s := NewScheduler(WithSchedulerRedisAddr("unused"), WithSchedulerOpts(&asynq.SchedulerOpts{
		PostEnqueueFunc:     func(*asynq.TaskInfo, error) { postCalls.Add(1) },
		EnqueueErrorHandler: func(*asynq.Task, []asynq.Option, error) { errorCalls.Add(1) },
	}))
	var callbacks *asynq.SchedulerOpts
	s.factory = func(_ asynq.RedisConnOpt, opts *asynq.SchedulerOpts) schedulerRunner {
		callbacks = opts
		return newFakeSchedulerRunner()
	}
	task := asynq.NewTask("test", nil)
	options := []asynq.Option{asynq.Queue("other"), asynq.Queue("events")}
	id, err := s.Register("@daily", task, options...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register("@daily", task, asynq.Queue("orders")); err != nil {
		t.Fatal(err)
	}
	ready := s.Ready()
	go func() { _ = s.Start(t.Context()) }()
	defer s.Close()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("not ready")
	}
	failed := errors.New("write rejected")
	fail := func() {
		callbacks.PostEnqueueFunc(nil, failed)
		callbacks.EnqueueErrorHandler(task, options, failed)
	}
	fail()
	callbacks.PostEnqueueFunc(&asynq.TaskInfo{Queue: "orders"}, nil)
	if s.Health() {
		t.Fatal("healthy shard masked failing queue")
	}
	callbacks.PostEnqueueFunc(&asynq.TaskInfo{Queue: "events"}, nil)
	if !s.Health() {
		t.Fatal("recovered queue still unhealthy")
	}
	fail()
	if err := s.Unregister(id); err != nil {
		t.Fatal(err)
	}
	if !s.Health() {
		t.Fatal("removed queue still affects health")
	}
	if postCalls.Load() != 4 || errorCalls.Load() != 2 {
		t.Fatal("original enqueue callbacks were lost or duplicated")
	}
}
