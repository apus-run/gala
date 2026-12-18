package gala

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server"
)

var _ server.Server = (*fakeServer)(nil)

// eventLog records lifecycle events in append order | eventLog 按追加顺序记录生命周期事件.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) index(event string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, e := range l.events {
		if e == event {
			return i
		}
	}
	return -1
}

// fakeServer is a minimal server.Server that blocks in Start until Stop is
// called, so lifecycle ordering can be observed without opening a port.
// fakeServer 是极简的 server.Server：Start 阻塞至 Stop 被调用，无需监听端口
// 即可观察生命周期顺序。
type fakeServer struct {
	events   *eventLog
	started  chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once
}

func newFakeServer(events *eventLog) *fakeServer {
	return &fakeServer{
		events:  events,
		started: make(chan struct{}),
		stopCh:  make(chan struct{}),
	}
}

func (s *fakeServer) Start(context.Context) error {
	s.events.add("server:start")
	close(s.started)
	<-s.stopCh
	return nil
}

func (s *fakeServer) Stop(context.Context) error {
	s.events.add("server:stop")
	s.stopOnce.Do(func() { close(s.stopCh) })
	return nil
}

func (s *fakeServer) Health() bool { return true }

// fakeTask records Start/Stop calls, can fail either step, and can signal when
// its Start has been invoked.
// fakeTask 记录 Start/Stop 调用，可使任一步骤失败，并可发出 Start 已调用的信号。
type fakeTask struct {
	name      string
	events    *eventLog
	startErr  error
	stopErr   error
	started   chan struct{}
	startOnce sync.Once
	stopCalls atomic.Int32
}

func (t *fakeTask) Start(context.Context) error {
	t.events.add("task:" + t.name + ":start")
	t.startOnce.Do(func() {
		if t.started != nil {
			close(t.started)
		}
	})
	return t.startErr
}

func (t *fakeTask) Stop(context.Context) error {
	t.stopCalls.Add(1)
	t.events.add("task:" + t.name + ":stop")
	return t.stopErr
}

// lifecycleTask records Start/Stop entry and detects a Start that happens
// after the task has already been stopped.
// lifecycleTask 记录 Start/Stop 的进入，并检测任务被停止后才发生的 Start。
type lifecycleTask struct {
	name      string
	events    *eventLog
	startGate chan struct{} // when non-nil, Start blocks until it is closed
	startedCh chan struct{} // closed when Start is entered
	stopDone  chan struct{} // closed when Stop is entered

	startedOnce sync.Once
	stopOnce    sync.Once

	mu             sync.Mutex
	started        bool
	stopped        bool
	startAfterStop bool
}

func newLifecycleTask(name string, events *eventLog, startGate chan struct{}) *lifecycleTask {
	return &lifecycleTask{
		name:      name,
		events:    events,
		startGate: startGate,
		startedCh: make(chan struct{}),
		stopDone:  make(chan struct{}),
	}
}

func (t *lifecycleTask) Start(context.Context) error {
	t.events.add(t.name + ":start")
	t.mu.Lock()
	if t.stopped {
		t.startAfterStop = true
	}
	t.started = true
	t.mu.Unlock()
	t.startedOnce.Do(func() { close(t.startedCh) })

	if t.startGate != nil {
		<-t.startGate
	}

	return nil
}

func (t *lifecycleTask) Stop(context.Context) error {
	t.events.add(t.name + ":stop")
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
	t.stopOnce.Do(func() { close(t.stopDone) })

	return nil
}

func (t *lifecycleTask) state() (started, stopped, startAfterStop bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.started, t.stopped, t.startAfterStop
}

// stopObservation is the context state a stopProbeTask saw when its Stop was
// entered.
// stopObservation 是 stopProbeTask 进入 Stop 时观察到的 context 状态.
type stopObservation struct {
	ctxErr         error
	hadDeadline    bool
	deadlineRemain time.Duration
	hadService     bool
}

// stopProbeTask is a Task whose Stop can block until its context expires,
// record the context state it observed, and return a configured error. The
// shutdown tests use it to assert per-task budgets and cleanup-context
// semantics.
// stopProbeTask 的 Stop 可阻塞至其 context 过期、记录观察到的 context 状态并返回
// 预设错误。停机测试用它断言每个任务的预算与清理 context 的语义。
type stopProbeTask struct {
	name      string
	events    *eventLog
	started   chan struct{}
	blockStop bool
	stopErr   error

	startOnce sync.Once
	stopCalls atomic.Int32

	mu  sync.Mutex
	obs stopObservation
}

func newStopProbeTask(name string, events *eventLog) *stopProbeTask {
	return &stopProbeTask{
		name:    name,
		events:  events,
		started: make(chan struct{}),
	}
}

func (t *stopProbeTask) Start(context.Context) error {
	t.events.add("task:" + t.name + ":start")
	t.startOnce.Do(func() { close(t.started) })

	return nil
}

func (t *stopProbeTask) Stop(ctx context.Context) error {
	t.stopCalls.Add(1)
	t.events.add("task:" + t.name + ":stop")

	deadline, hasDeadline := ctx.Deadline()
	_, hasService := ServiceContextKey.FromContext(ctx)
	obs := stopObservation{
		ctxErr:      ctx.Err(),
		hadDeadline: hasDeadline,
		hadService:  hasService,
	}
	if hasDeadline {
		obs.deadlineRemain = time.Until(deadline)
	}
	t.mu.Lock()
	t.obs = obs
	t.mu.Unlock()

	if t.blockStop {
		<-ctx.Done()
		return ctx.Err()
	}

	return t.stopErr
}

func (t *stopProbeTask) observed() stopObservation {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.obs
}

func waitForSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitRun(t *testing.T, runErr <-chan error) error {
	t.Helper()
	select {
	case err := <-runErr:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func assertEventOrder(t *testing.T, events *eventLog, want ...string) {
	t.Helper()
	prev := -1
	for _, event := range want {
		idx := events.index(event)
		if idx < 0 {
			t.Fatalf("event %q not recorded, got %v", event, events.snapshot())
		}
		if idx <= prev {
			t.Fatalf("event %q out of order, got %v", event, events.snapshot())
		}
		prev = idx
	}
}

// TestTask_LifecycleOrder verifies that tasks start after the transport server
// and afterStart hooks, and stop before the transport server.
// TestTask_LifecycleOrder 验证任务在传输服务器与 afterStart 钩子之后启动，并在
// 传输服务器之前停止。
func TestTask_LifecycleOrder(t *testing.T) {
	events := &eventLog{}
	srv := newFakeServer(events)
	first := &fakeTask{name: "first", events: events, started: make(chan struct{})}
	second := &fakeTask{name: "second", events: events, started: make(chan struct{})}

	app := New(
		WithServers(srv),
		AfterStart(func(_ context.Context) error {
			select {
			case <-srv.started:
			case <-time.After(5 * time.Second):
				return errors.New("server did not start before afterStart hook")
			}
			events.add("afterStart")
			return nil
		}),
		WithTasks(first, second),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, second.started, "second task to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	assertEventOrder(t, events,
		"server:start",
		"afterStart",
		"task:first:start",
		"task:second:start",
		"task:first:stop",
		"task:second:stop",
		"server:stop",
	)
}

// TestTask_StopOrder verifies that multiple tasks stop sequentially in option
// order.
// TestTask_StopOrder 验证多个任务按选项顺序依次停止。
func TestTask_StopOrder(t *testing.T) {
	events := &eventLog{}
	tasks := []*fakeTask{
		{name: "one", events: events, started: make(chan struct{})},
		{name: "two", events: events, started: make(chan struct{})},
		{name: "three", events: events, started: make(chan struct{})},
	}

	app := New(WithTasks(tasks[0], tasks[1], tasks[2]))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, tasks[2].started, "third task to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	assertEventOrder(t, events,
		"task:one:start",
		"task:two:start",
		"task:three:start",
		"task:one:stop",
		"task:two:stop",
		"task:three:stop",
	)
}

// TestTask_StartError verifies that a Task.Start error is returned by Run and
// still triggers shutdown of the remaining tasks and servers.
// TestTask_StartError 验证 Task.Start 的错误由 Run 返回，且仍会触发其余任务与
// 服务器的停机。
func TestTask_StartError(t *testing.T) {
	events := &eventLog{}
	srv := newFakeServer(events)
	wantErr := errors.New("task start failed")
	okTask := &fakeTask{name: "ok", events: events}
	badTask := &fakeTask{name: "bad", events: events, startErr: wantErr}

	app := New(WithServers(srv), WithTasks(okTask, badTask))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	if err := waitRun(t, runErr); !errors.Is(err, wantErr) {
		t.Fatalf("Run() error = %v, want %v", err, wantErr)
	}
	if got := okTask.stopCalls.Load(); got != 1 {
		t.Fatalf("ok task Stop calls = %d, want 1", got)
	}
	if got := badTask.stopCalls.Load(); got != 1 {
		t.Fatalf("bad task Stop calls = %d, want 1", got)
	}
	if events.index("server:stop") < 0 {
		t.Fatalf("server not stopped after task start failure, got %v", events.snapshot())
	}
}

// TestTask_StopError verifies that a Task.Stop error is returned by Run.
// TestTask_StopError 验证 Task.Stop 的错误由 Run 返回。
func TestTask_StopError(t *testing.T) {
	events := &eventLog{}
	wantErr := errors.New("task stop failed")
	task := &fakeTask{
		name:    "failing",
		events:  events,
		started: make(chan struct{}),
		stopErr: wantErr,
	}

	app := New(WithTasks(task))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, task.started, "task to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); !errors.Is(err, wantErr) {
		t.Fatalf("Run() error = %v, want %v", err, wantErr)
	}
}

// TestTask_StopDuringStart verifies that a shutdown requested while a task is
// still starting cannot produce a Stop-before-Start pair or a start that lands
// after a stop: every task Start is followed by exactly one Stop.
// TestTask_StopDuringStart 验证在任务仍在启动时请求停机，不会产生
// Stop 先于 Start，或 Stop 之后又启动的情况：每个任务的 Start 之后都恰好有一次 Stop。
func TestTask_StopDuringStart(t *testing.T) {
	events := &eventLog{}
	gate := make(chan struct{})
	blocked := newLifecycleTask("blocked", events, gate)
	second := newLifecycleTask("second", events, nil)

	app := New(WithTasks(blocked, second))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, blocked.startedCh, "first task to enter Start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	// Give an implementation that stops tasks independently of the start pass
	// the chance to stop the second task while the first Start is still
	// blocked. The corrected implementation cannot: Start and Stop share one
	// goroutine, so this select waits out the grace period.
	// 给"启动与停止由不同 goroutine 执行"的实现一个机会：在第一个 Start 仍阻塞时
	// 先停止第二个任务。修正后的实现不会如此——Start 与 Stop 共用一个 goroutine，
	// 因此这里会等满宽限期。
	select {
	case <-second.stopDone:
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)

	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	started, stopped, startAfterStop := blocked.state()
	if !started || !stopped {
		t.Fatalf("blocked task started=%v stopped=%v, want both true", started, stopped)
	}
	if startAfterStop {
		t.Fatal("blocked task was started after it had been stopped")
	}

	secondStarted, secondStopped, secondStartAfterStop := second.state()
	if !secondStopped || secondStartAfterStop {
		t.Fatalf("second task started=%v stopped=%v startAfterStop=%v, want stopped without start-after-stop; events = %v",
			secondStarted, secondStopped, secondStartAfterStop, events.snapshot())
	}
	if idxStart, idxStop := events.index("second:start"), events.index("second:stop"); idxStart >= 0 && idxStart > idxStop {
		t.Fatalf("second task events out of order, got %v", events.snapshot())
	}
}

// TestTask_NoTasks verifies that an app without tasks keeps the plain
// server-only lifecycle.
// TestTask_NoTasks 验证未配置任务的应用保持纯服务器生命周期。
func TestTask_NoTasks(t *testing.T) {
	events := &eventLog{}
	srv := newFakeServer(events)

	app := New(WithServers(srv))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, srv.started, "server to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	assertEventOrder(t, events, "server:start", "server:stop")
}

// TestTask_ServiceStopStopsOnce verifies that Service.Stop triggers each task's
// Stop exactly once, even when Stop is called repeatedly.
// TestTask_ServiceStopStopsOnce 验证 Service.Stop 恰好触发每个任务的 Stop 一次，
// 重复调用 Stop 亦然。
func TestTask_ServiceStopStopsOnce(t *testing.T) {
	events := &eventLog{}
	task := &fakeTask{name: "once", events: events, started: make(chan struct{})}

	app := New(WithTasks(task))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, task.started, "task to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("first Stop() error = %v", err)
	}
	if err := app.Stop(); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if got := task.stopCalls.Load(); got != 1 {
		t.Fatalf("task Stop calls = %d, want 1", got)
	}
}

// TestTask_StopPerTaskBudget verifies that every task Stop gets its own fresh
// deadline-bounded context: a task that blocks until its budget expires does
// not starve the tasks stopped after it, and its timeout error is returned.
// TestTask_StopPerTaskBudget 验证每个任务的 Stop 获得独立的、带截止时间的新鲜
// context：阻塞至预算耗尽的任务不会饿死其后停止的任务，其超时错误会被返回。
func TestTask_StopPerTaskBudget(t *testing.T) {
	events := &eventLog{}
	first := newStopProbeTask("first", events)
	first.blockStop = true
	second := newStopProbeTask("second", events)

	const budget = 50 * time.Millisecond
	app := New(WithTasks(first, second), WithTaskStopTimeout(budget))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, second.started, "second task to start")
	begin := time.Now()
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	err := waitRun(t, runErr)
	elapsed := time.Since(begin)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run() error = %v, want context.DeadlineExceeded from the exhausted first task", err)
	}
	if elapsed < budget {
		t.Fatalf("Run() returned after %v, want at least one %v task budget", elapsed, budget)
	}
	if got := first.stopCalls.Load(); got != 1 {
		t.Fatalf("first task Stop calls = %d, want 1", got)
	}
	if got := second.stopCalls.Load(); got != 1 {
		t.Fatalf("second task Stop calls = %d, want 1", got)
	}

	obs := second.observed()
	if obs.ctxErr != nil {
		t.Fatalf("second task Stop context error = %v, want a fresh live context", obs.ctxErr)
	}
	if !obs.hadDeadline || obs.deadlineRemain <= 0 {
		t.Fatalf("second task Stop deadline remaining = %v (deadline set = %v), want a fresh future deadline",
			obs.deadlineRemain, obs.hadDeadline)
	}
	if !obs.hadService {
		t.Fatal("second task Stop context is missing the application service value")
	}
	assertEventOrder(t, events, "task:first:stop", "task:second:stop")
}

// TestTask_StopSurvivesCanceledAppContext verifies that externally canceling the
// application context does not pre-cancel task cleanup: Stop still sees a live
// context carrying the app values, and its error (even context.Canceled) is
// surfaced by Run instead of filtered.
// TestTask_StopSurvivesCanceledAppContext 验证外部取消应用 context 不会提前取消
// 任务清理：Stop 仍看到携带应用值的可用 context，其错误（即使是
// context.Canceled）也会由 Run 返回而不是被过滤。
func TestTask_StopSurvivesCanceledAppContext(t *testing.T) {
	events := &eventLog{}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	task := newStopProbeTask("cleanup", events)
	task.stopErr = context.Canceled

	app := New(WithContext(appCtx), WithTasks(task))

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, task.started, "task to start")
	cancelApp()

	err := waitRun(t, runErr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want the task stop error context.Canceled to be surfaced", err)
	}
	if got := task.stopCalls.Load(); got != 1 {
		t.Fatalf("task Stop calls = %d, want 1", got)
	}

	obs := task.observed()
	if obs.ctxErr != nil {
		t.Fatalf("task Stop context error = %v, want a cleanup context detached from app cancellation", obs.ctxErr)
	}
	if !obs.hadDeadline || obs.deadlineRemain <= 0 {
		t.Fatalf("task Stop deadline remaining = %v (deadline set = %v), want the default task budget",
			obs.deadlineRemain, obs.hadDeadline)
	}
	if !obs.hadService {
		t.Fatal("task Stop context is missing the application service value")
	}
}

// TestTask_EffectiveStopTimeout verifies the task stop budget precedence:
// WithTaskStopTimeout overrides WithStopTimeout, which overrides the default;
// non-positive task values are ignored.
// TestTask_EffectiveStopTimeout 验证任务停止预算的优先级：WithTaskStopTimeout
// 覆盖 WithStopTimeout，后者覆盖默认值；任务预算的非正值被忽略。
func TestTask_EffectiveStopTimeout(t *testing.T) {
	if defaultTaskStopTimeout != 30*time.Second {
		t.Fatalf("defaultTaskStopTimeout = %v, want 30s", defaultTaskStopTimeout)
	}

	tests := []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{
			name: "default",
			want: defaultTaskStopTimeout,
		},
		{
			name: "stop timeout fallback",
			opts: []Option{WithStopTimeout(75 * time.Millisecond)},
			want: 75 * time.Millisecond,
		},
		{
			name: "task timeout wins",
			opts: []Option{WithStopTimeout(75 * time.Millisecond), WithTaskStopTimeout(50 * time.Millisecond)},
			want: 50 * time.Millisecond,
		},
		{
			name: "non-positive task timeouts ignored",
			opts: []Option{WithStopTimeout(75 * time.Millisecond), WithTaskStopTimeout(0), WithTaskStopTimeout(-time.Second)},
			want: 75 * time.Millisecond,
		},
		{
			name: "non-positive task timeout keeps default",
			opts: []Option{WithTaskStopTimeout(-time.Second)},
			want: defaultTaskStopTimeout,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewOptions(tt.opts...).effectiveTaskStopTimeout(); got != tt.want {
				t.Fatalf("effectiveTaskStopTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestTask_NilTask verifies that nil tasks are skipped at option time and
// defensively by Run, so a nil Task cannot panic the lifecycle and the app
// behaves as if no tasks were configured.
// TestTask_NilTask 验证 nil 任务在选项阶段被跳过、Run 也会防御性跳过，nil Task
// 不会让生命周期 panic，应用的行为与未配置任务一致。
func TestTask_NilTask(t *testing.T) {
	events := &eventLog{}
	srv := newFakeServer(events)

	app := New(WithServers(srv), WithTasks(nil))
	if got := len(app.opts.tasks); got != 0 {
		t.Fatalf("WithTasks(nil) recorded %d tasks, want 0", got)
	}
	// Bypass WithTasks to prove that Run also tolerates a nil entry that reached
	// the options directly.
	// 绕过 WithTasks，验证 Run 同样容忍直接进入选项的 nil 条目。
	app.opts.tasks = append(app.opts.tasks, nil)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, srv.started, "server to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	assertEventOrder(t, events, "server:start", "server:stop")
}

// deadlineServer records the deadline of the context passed to Stop.
// deadlineServer 记录传给 Stop 的 context 的截止时间。
type deadlineServer struct {
	started  chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once
	deadline atomic.Value
}

func (s *deadlineServer) Start(context.Context) error {
	close(s.started)
	<-s.stopCh
	return nil
}

func (s *deadlineServer) Stop(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		s.deadline.Store(d)
	}
	s.stopOnce.Do(func() { close(s.stopCh) })
	return nil
}

func (s *deadlineServer) Health() bool { return true }

func TestTask_StopErrorStillRunsAfterStop(t *testing.T) {
	t.Parallel()

	events := &eventLog{}
	srv := newFakeServer(events)
	task := &fakeTask{
		name:    "bad",
		events:  events,
		started: make(chan struct{}),
		stopErr: errors.New("stop failed"),
	}
	var afterRan atomic.Bool
	app := New(
		WithServers(srv),
		WithTasks(task),
		AfterStop(func(context.Context) error {
			afterRan.Store(true)
			return nil
		}),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, task.started, "task to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err == nil || !strings.Contains(err.Error(), "stop failed") {
		t.Fatalf("Run() error = %v, want the task stop error", err)
	}
	if !afterRan.Load() {
		t.Fatal("AfterStop hook was skipped after a task stop error")
	}
}

func TestTask_ServerStopContextKeepsCallerDeadline(t *testing.T) {
	t.Parallel()

	deadline := time.Now().Add(time.Minute)
	base, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	events := &eventLog{}
	srv := &deadlineServer{started: make(chan struct{}), stopCh: make(chan struct{})}
	task := &fakeTask{name: "ok", events: events}

	app := New(
		WithContext(base),
		WithServers(srv),
		WithTasks(task),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, srv.started, "server to start")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	got, ok := srv.deadline.Load().(time.Time)
	if !ok || got.IsZero() {
		t.Fatal("server Stop context lost the caller deadline")
	}
	if !got.Equal(deadline) {
		t.Fatalf("server Stop deadline = %v, want %v", got, deadline)
	}
}

type countingRegistry struct {
	registerCalls   atomic.Int32
	deregisterCalls atomic.Int32
	closeCalls      atomic.Int32
}

func (r *countingRegistry) Register(context.Context, *registry.ServiceInstance) error {
	r.registerCalls.Add(1)
	return nil
}

func (r *countingRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deregisterCalls.Add(1)
	return nil
}

func (r *countingRegistry) Close() error {
	r.closeCalls.Add(1)
	return nil
}

type ctxWatchServer struct {
	started          chan struct{}
	startCtxCanceled atomic.Bool
	stopCh           chan struct{}
	stopOnce         sync.Once
}

func (s *ctxWatchServer) Start(ctx context.Context) error {
	close(s.started)
	<-s.stopCh
	s.startCtxCanceled.Store(ctx.Err() == context.Canceled)
	return nil
}

func (s *ctxWatchServer) Stop(context.Context) error {
	s.stopOnce.Do(func() { close(s.stopCh) })
	return nil
}

func (s *ctxWatchServer) Health() bool { return true }

func TestService_ConcurrentStopDeregistersOnce(t *testing.T) {
	t.Parallel()

	reg := &countingRegistry{}
	var beforeStopCalls atomic.Int32
	var afterStopCtxErr error
	var afterStopHadDeadline bool
	started := make(chan struct{})

	srv := &ctxWatchServer{started: make(chan struct{}), stopCh: make(chan struct{})}
	app := New(
		WithName("stop-idempotent-test"),
		WithServers(srv),
		WithRegistry(reg),
		WithStopTimeout(time.Second),
		AfterStart(func(context.Context) error {
			close(started)
			return nil
		}),
		BeforeStop(func(context.Context) error {
			beforeStopCalls.Add(1)
			return nil
		}),
		AfterStop(func(ctx context.Context) error {
			afterStopCtxErr = ctx.Err()
			_, afterStopHadDeadline = ctx.Deadline()
			return nil
		}),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, started, "afterStart")

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := app.Stop(); err != nil {
				t.Errorf("Stop() error = %v", err)
			}
		}()
	}
	wg.Wait()

	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !srv.startCtxCanceled.Load() {
		t.Fatal("server Start context was not canceled on Stop()")
	}
	if got := beforeStopCalls.Load(); got != 1 {
		t.Fatalf("beforeStop calls = %d, want 1", got)
	}
	if got := reg.deregisterCalls.Load(); got != 1 {
		t.Fatalf("Deregister calls = %d, want 1", got)
	}
	if got := reg.closeCalls.Load(); got != 0 {
		t.Fatalf("Registry.Close calls = %d, want 0", got)
	}
	if afterStopCtxErr != nil || !afterStopHadDeadline {
		t.Fatalf("AfterStop ctx err=%v hadDeadline=%v, want live context with stopTimeout deadline", afterStopCtxErr, afterStopHadDeadline)
	}
}

func TestService_DefensiveCopies(t *testing.T) {
	t.Parallel()

	md := map[string]string{"env": "prod"}
	ep, _ := url.Parse("http://127.0.0.1:8080")
	app := New(WithMetadata(md), WithEndpoint(ep))
	md["env"] = "mutated"

	gotMD := app.Metadata()
	if gotMD["env"] != "prod" {
		t.Fatalf("WithMetadata did not clone input map: got %v", gotMD)
	}
	gotMD["env"] = "mutated-again"
	if app.Metadata()["env"] != "prod" {
		t.Fatal("Metadata() did not return a defensive copy")
	}

	inst, err := app.registryService()
	if err != nil {
		t.Fatalf("registryService() error = %v", err)
	}
	app.instance = inst
	gotEP := app.Endpoint()
	gotEP[0] = "http://evil"
	if app.Endpoint()[0] != "http://127.0.0.1:8080" {
		t.Fatal("Endpoint() did not return a defensive copy")
	}
}

type failingServer struct {
	startErr  error
	started   chan struct{}
	failAfter <-chan struct{}
}

func (s *failingServer) Start(context.Context) error {
	if s.started != nil {
		close(s.started)
	}
	if s.failAfter != nil {
		<-s.failAfter
	}
	return s.startErr
}

func (s *failingServer) Stop(context.Context) error { return nil }
func (s *failingServer) Health() bool               { return false }

func TestService_DrainDelay(t *testing.T) {
	t.Parallel()

	events := &eventLog{}
	reg := &countingRegistry{}
	srv := newFakeServer(events)
	const delay = 60 * time.Millisecond
	registered := make(chan struct{})

	app := New(
		WithName("drain-delay-test"),
		AfterStart(func(context.Context) error { close(registered); return nil }),
		WithServers(srv),
		WithRegistry(reg),
		WithDrainDelay(delay),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	waitForSignal(t, registered, "registration")
	begin := time.Now()
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	elapsed := time.Since(begin)
	if elapsed < delay {
		t.Fatalf("Stop() returned in %v, want at least drainDelay %v", elapsed, delay)
	}
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if reg.closeCalls.Load() != 0 {
		t.Fatal("service closed a borrowed registry")
	}
	if got := reg.deregisterCalls.Load(); got != 1 {
		t.Fatalf("Deregister calls = %d, want 1", got)
	}
}

func TestService_CrashStillRunsAllBeforeStopAndDeregister(t *testing.T) {
	t.Parallel()

	reg := &countingRegistry{}
	registered := make(chan struct{})
	boom := errors.New("server crashed")
	hookErr1 := errors.New("beforeStop 1 failed")
	var hook2Ran atomic.Bool

	app := New(
		WithName("crash-cleanup-test"),
		WithServers(&failingServer{startErr: boom, failAfter: registered}),
		AfterStart(func(context.Context) error { close(registered); return nil }),
		WithRegistry(reg),
		WithDrainDelay(2*time.Second), // Must be skipped on crash.
		BeforeStop(func(context.Context) error {
			return hookErr1
		}),
		BeforeStop(func(context.Context) error {
			hook2Ran.Store(true)
			return nil
		}),
	)

	begin := time.Now()
	err := app.Run()
	if elapsed := time.Since(begin); elapsed >= time.Second {
		t.Fatalf("crash shutdown waited %v, expected drainDelay to be skipped", elapsed)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("Run() error = %v, want %v", err, boom)
	}
	if !errors.Is(err, hookErr1) {
		t.Fatalf("Run() error = %v, want %v", err, hookErr1)
	}
	if !hook2Ran.Load() {
		t.Fatal("second BeforeStop hook was skipped after first hook errored")
	}
	if got := reg.deregisterCalls.Load(); got != 1 {
		t.Fatalf("Deregister calls = %d, want 1", got)
	}
}

func TestService_ServerEarlyNilExitTriggersShutdown(t *testing.T) {
	t.Parallel()

	events := &eventLog{}
	peer := newFakeServer(events)
	early := &failingServer{startErr: nil}

	app := New(
		WithName("early-exit-test"),
		WithServers(peer, early),
	)

	runErr := make(chan error, 1)
	go func() { runErr <- app.Run() }()

	err := waitRun(t, runErr)
	if err == nil || !strings.Contains(err.Error(), "exited unexpectedly") {
		t.Fatalf("Run() error = %v, want unexpected exit error", err)
	}
	if events.index("server:stop") < 0 {
		t.Fatalf("peer server was not stopped after early nil exit, events = %v", events.snapshot())
	}
}

// readyFailure never becomes ready and fails when released by the test.
// readyFailure 在测试放行后返回启动错误，始终不报告就绪。
type readyFailure struct {
	failingServer
	ready   chan struct{}
	stopErr error
}

func (r *readyFailure) Ready() <-chan struct{}     { return r.ready }
func (r *readyFailure) Stop(context.Context) error { return r.stopErr }

// TestReadinessRollback checks that startup and cleanup failures all survive rollback.
// TestReadinessRollback 验证等待就绪失败时执行清理并保留各阶段的错误。
func TestReadinessRollback(t *testing.T) {
	startErr, stopErr := errors.New("start"), errors.New("transport stop")
	before, after := errors.New("before"), errors.New("after")
	reg := &countingRegistry{}
	srv := &readyFailure{failingServer: failingServer{startErr: startErr}, ready: make(chan struct{}), stopErr: stopErr}
	app := New(WithServers(srv), WithRegistry(reg), BeforeStop(func(context.Context) error { return before }), AfterStop(func(context.Context) error { return after }))
	err := app.Run()
	for _, want := range []error{before, after, startErr, stopErr} {
		if !errors.Is(err, want) {
			t.Errorf("Run = %v, missing %v", err, want)
		}
	}
	if reg.registerCalls.Load() != 0 || reg.deregisterCalls.Load() != 0 || reg.closeCalls.Load() != 0 {
		t.Fatal("rollback touched an unregistered borrowed registry")
	}
}

// TestBeforeStopBudget checks both a configured budget and an earlier parent deadline.
// TestBeforeStopBudget 验证停机钩子受清理预算与更早的调用方截止时间约束。
func TestBeforeStopBudget(t *testing.T) {
	for _, tc := range []struct {
		name           string
		parent, budget time.Duration
	}{
		{"parent", 20 * time.Millisecond, time.Minute}, {"budget", time.Minute, 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, cancel := context.WithTimeout(t.Context(), tc.parent)
			defer cancel()
			app := New(WithContext(base), WithStopTimeout(tc.budget), BeforeStop(func(ctx context.Context) error {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > min(tc.parent, tc.budget) {
					return errors.New("incorrect hook deadline")
				}
				<-ctx.Done()
				return ctx.Err()
			}))
			if err := app.Stop(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Stop = %v", err)
			}
		})
	}
}

// TestReadyAfterTaskStart requires all tasks to finish startup before reporting ready.
// TestReadyAfterTaskStart 验证所有任务启动成功后服务才进入就绪状态。
func TestReadyAfterTaskStart(t *testing.T) {
	gate := make(chan struct{})
	task := newLifecycleTask("pending", &eventLog{}, gate)
	app := New(WithTasks(task))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	waitForSignal(t, task.startedCh, "task startup")
	if app.Ready() {
		t.Error("ready during task startup")
	}
	close(gate)
	for deadline := time.Now().Add(time.Second); !app.Ready() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if !app.Ready() {
		t.Error("never ready after task startup")
	}
	_ = app.Stop()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
}

type stopErrorServer struct {
	*fakeServer
	err error
}

func (s stopErrorServer) Stop(ctx context.Context) error { _ = s.fakeServer.Stop(ctx); return s.err }

// TestRunReportsTransportErrors preserves errors from each concurrent transport drain.
// TestRunReportsTransportErrors 验证多个传输服务并发排空时的错误均由 Run 返回。
func TestRunReportsTransportErrors(t *testing.T) {
	a, b := errors.New("http drain"), errors.New("grpc drain")
	started := make(chan struct{})
	app := New(WithServers(stopErrorServer{newFakeServer(&eventLog{}), a}, stopErrorServer{newFakeServer(&eventLog{}), b}), AfterStart(func(context.Context) error { close(started); return nil }))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	waitForSignal(t, started, "after start")
	_ = app.Stop()
	if err := waitRun(t, done); !errors.Is(err, a) || !errors.Is(err, b) {
		t.Fatalf("Run = %v", err)
	}
}

// pendingRegistration models a registry that observes cancellation but may already have committed.
// pendingRegistration 模拟能响应取消的注册中心；取消到达时，注册也可能已提交。
type pendingRegistration struct {
	countingRegistry
	entered   chan struct{}
	release   chan struct{}
	committed bool
}

func (r *pendingRegistration) Register(ctx context.Context, _ *registry.ServiceInstance) error {
	close(r.entered)
	<-ctx.Done()
	<-r.release
	if r.committed {
		return nil
	}
	return fmt.Errorf("register: %w", ctx.Err())
}

// TestStopCancelsRegistration covers both outcomes without waiting for the registration timeout.
// TestStopCancelsRegistration 验证主动停机立即取消在途注册，且只注销成功提交的实例。
func TestStopCancelsRegistration(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprint(committed), func(t *testing.T) {
			r := &pendingRegistration{entered: make(chan struct{}), release: make(chan struct{}), committed: committed}
			release := sync.OnceFunc(func() { close(r.release) })
			defer release()
			app := New(WithRegistry(r), WithRegistryTimeout(10*time.Second))
			run, stop := make(chan error, 1), make(chan error, 1)
			go func() { run <- app.Run() }()
			waitForSignal(t, r.entered, "registration")
			go func() { stop <- app.Stop() }()
			if err := waitRun(t, stop); err != nil {
				t.Fatal(err)
			}
			if n := r.deregisterCalls.Load(); n != 0 {
				t.Fatalf("deregister calls before Register returned = %d, want 0", n)
			}
			release()
			if err := waitRun(t, run); err != nil {
				t.Fatal(err)
			}
			var want int32
			if committed {
				want = 1
			}
			if n := r.deregisterCalls.Load(); n != want {
				t.Fatalf("deregister calls = %d, want %d", n, want)
			}
		})
	}
}

// TestStopClosesStartupAdmission holds shutdown open after an AfterStart hook begins.
// TestStopClosesStartupAdmission 在 AfterStart 执行期间触发并暂停停机，验证不会启动后续步骤。
func TestStopClosesStartupAdmission(t *testing.T) {
	entered, startReleased := make(chan struct{}), make(chan struct{})
	stopping, stopReleased := make(chan struct{}), make(chan struct{})
	task := &fakeTask{name: "pending", events: &eventLog{}, started: make(chan struct{})}
	laterHook := make(chan struct{})
	app := New(WithTasks(task), AfterStart(func(context.Context) error { close(entered); <-startReleased; return nil }),
		AfterStart(func(context.Context) error { close(laterHook); return nil }),
		BeforeStop(func(context.Context) error { close(stopping); <-stopReleased; return nil }))
	run, stop := make(chan error, 1), make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, entered, "first hook")
	go func() { stop <- app.Stop() }()
	waitForSignal(t, stopping, "shutdown hook")
	close(startReleased)
	select {
	case <-laterHook:
		t.Error("started a hook while stopping")
	case <-time.After(30 * time.Millisecond):
	}
	close(stopReleased)
	if err := waitRun(t, stop); err != nil {
		t.Fatal(err)
	}
	if err := waitRun(t, run); err != nil {
		t.Fatal(err)
	}
	select {
	case <-task.started:
		t.Fatal("started a task while stopping")
	default:
	}
}

// cancelWorker can act as a task or transport which wraps cancellation on exit.
// cancelWorker 可模拟启动退出时包装取消错误的任务或传输服务。
type cancelWorker struct {
	entered chan struct{}
	extra   error
}

func (w cancelWorker) Start(ctx context.Context) error {
	close(w.entered)
	<-ctx.Done()
	return fmt.Errorf("startup: %w", errors.Join(ctx.Err(), w.extra))
}
func (cancelWorker) Stop(context.Context) error { return nil }
func (cancelWorker) Health() bool               { return true }

// TestWrappedCancellation distinguishes a normal stop from a joined independent failure.
// TestWrappedCancellation 区分正常取消和与取消同时发生的独立错误。
func TestWrappedCancellation(t *testing.T) {
	for _, transport := range []bool{false, true} {
		for _, extra := range []error{nil, errors.New("independent failure")} {
			w := cancelWorker{make(chan struct{}), extra}
			opt := WithTasks(w)
			if transport {
				opt = WithServers(w)
			}
			app := New(opt)
			run := make(chan error, 1)
			go func() { run <- app.Run() }()
			waitForSignal(t, w.entered, "startup")
			if err := app.Stop(); err != nil {
				t.Fatal(err)
			}
			if err := waitRun(t, run); !errors.Is(err, extra) {
				t.Fatalf("transport=%t: Run = %v, want %v", transport, err, extra)
			}
		}
	}
}

// TestRunExpiredParent verifies that Run reports context.DeadlineExceeded
// without running BeforeStart hooks when the parent context is already expired.
// TestRunExpiredParent 验证父 context 在 Run() 前已超时时，无论是否配置 BeforeStart
// 钩子，Run() 都返回 context.DeadlineExceeded 且不执行启动钩子。
func TestRunExpiredParent(t *testing.T) {
	for _, name := range []string{"without_hook", "with_hook"} {
		t.Run(name, func(t *testing.T) {
			parent, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
			defer cancel()
			opts := []Option{WithContext(parent)}
			if name == "with_hook" {
				opts = append(opts, BeforeStart(func(context.Context) error {
					t.Error("BeforeStart ran after the parent deadline")
					return nil
				}))
			}
			if err := New(opts...).Run(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run() = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

// TestStartupHooksCanceledByStop verifies that BeforeStart and AfterStart hooks
// returning wrapped context.Canceled during Stop exit cleanly, while an
// independent error joined with cancellation is still surfaced.
// TestStartupHooksCanceledByStop 验证停机打断 BeforeStart 与 AfterStart 钩子时，
// 仅返回包装的 context.Canceled 会干净退出，而合并的独立错误仍会被返回。
func TestStartupHooksCanceledByStop(t *testing.T) {
	for _, stage := range []string{"before_start", "after_start"} {
		for _, extra := range []error{nil, errors.New("independent hook failure")} {
			name := stage + "/clean"
			if extra != nil {
				name = stage + "/with_extra"
			}
			t.Run(name, func(t *testing.T) {
				entered := make(chan struct{})
				hook := func(ctx context.Context) error {
					close(entered)
					<-ctx.Done()
					return fmt.Errorf("%s: %w", stage, errors.Join(ctx.Err(), extra))
				}
				var opt Option
				if stage == "before_start" {
					opt = BeforeStart(hook)
				} else {
					opt = AfterStart(hook)
				}
				app := New(opt)
				run := make(chan error, 1)
				go func() { run <- app.Run() }()
				waitForSignal(t, entered, stage+" hook")
				if err := app.Stop(); err != nil {
					t.Fatalf("Stop() = %v", err)
				}
				err := waitRun(t, run)
				if extra == nil {
					if err != nil {
						t.Fatalf("Run() = %v, want nil", err)
					}
					return
				}
				if !errors.Is(err, extra) {
					t.Fatalf("Run() = %v, want %v", err, extra)
				}
			})
		}
	}
}

// TestRegisterCompletesDuringBeforeStop verifies that Stop cancels an in-flight
// registration before BeforeStop finishes, and when no drainDelay is configured
// a registration that commits during BeforeStop is deregistered once after
// BeforeStop with its error returned by Run rather than Stop.
// TestRegisterCompletesDuringBeforeStop 验证 Stop 在 BeforeStop 返回前立即取消在途
// 注册；无排空延迟时，若注册在 BeforeStop 期间提交成功，会在 BeforeStop 结束后由 Run
// 补注销一次并返回补注销错误，而不是由 Stop 返回。
func TestRegisterCompletesDuringBeforeStop(t *testing.T) {
	regEntered, regCanceled := make(chan struct{}), make(chan struct{})
	stopEntered, stopRelease := make(chan struct{}), make(chan struct{})
	deregErr := errors.New("late deregister failed")
	events := &eventLog{}
	reg := &callbackRegistry{
		register: func(ctx context.Context, _ *registry.ServiceInstance) error {
			close(regEntered)
			<-ctx.Done()
			close(regCanceled)
			events.add("register:done")
			return nil
		},
		deregister: func(context.Context, *registry.ServiceInstance) error {
			events.add("deregister")
			return deregErr
		},
	}
	app := New(
		WithRegistry(reg),
		BeforeStop(func(context.Context) error {
			events.add("beforeStop:start")
			close(stopEntered)
			<-stopRelease
			events.add("beforeStop:end")
			return nil
		}),
	)
	run, stop := make(chan error, 1), make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, regEntered, "registration")
	go func() { stop <- app.Stop() }()
	waitForSignal(t, stopEntered, "beforeStop")
	waitForSignal(t, regCanceled, "registration canceled during beforeStop")
	close(stopRelease)
	if err := waitRun(t, stop); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}
	if err := waitRun(t, run); !errors.Is(err, deregErr) {
		t.Fatalf("Run() = %v, want %v", err, deregErr)
	}
	if n := reg.deregisterCalls.Load(); n != 1 {
		t.Fatalf("deregister calls = %d, want 1", n)
	}
	assertEventOrder(t, events, "beforeStop:start", "beforeStop:end", "deregister")
}

type observedCancelError struct {
	err     error
	checked chan struct{}
	once    sync.Once
}

func (e *observedCancelError) Error() string { return "register: " + e.err.Error() }

func (e *observedCancelError) Unwrap() error {
	e.once.Do(func() { close(e.checked) })
	return e.err
}

// TestStopCancelsRegistrationDuringBeforeStop verifies that when Stop cancels
// an in-flight registration while BeforeStop is still running and Register
// returns wrapped context.Canceled, Run evaluates and filters the cancellation
// before BeforeStop finishes and exits cleanly with nil error.
// TestStopCancelsRegistrationDuringBeforeStop 验证 Stop 在 BeforeStop 仍在运行
// 时取消在途注册且 Register 返回包装的 context.Canceled 时，Run 在 BeforeStop 结束前
// 即完成取消判定并正常返回 nil。
func TestStopCancelsRegistrationDuringBeforeStop(t *testing.T) {
	regEntered, errChecked := make(chan struct{}), make(chan struct{})
	stopEntered, stopRelease := make(chan struct{}), make(chan struct{})
	reg := &callbackRegistry{
		register: func(ctx context.Context, _ *registry.ServiceInstance) error {
			close(regEntered)
			<-ctx.Done()
			return &observedCancelError{err: ctx.Err(), checked: errChecked}
		},
	}
	app := New(
		WithRegistry(reg),
		BeforeStop(func(context.Context) error {
			close(stopEntered)
			<-stopRelease
			return nil
		}),
	)
	run, stop := make(chan error, 1), make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, regEntered, "registration")
	go func() { stop <- app.Stop() }()
	waitForSignal(t, stopEntered, "beforeStop")
	waitForSignal(t, errChecked, "Run evaluating registration cancel error during beforeStop")
	close(stopRelease)
	if err := waitRun(t, stop); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}
	if err := waitRun(t, run); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if n := reg.deregisterCalls.Load(); n != 0 {
		t.Fatalf("deregister calls = %d, want 0", n)
	}
}

// TestLateRegistrationGetsFullDrain verifies that Stop with drainDelay cancels
// an in-flight registration, waits for it to settle, deregisters if it
// committed, and then waits the full drainDelay from actual deregistration.
// TestLateRegistrationGetsFullDrain 验证配置排空延迟的 Stop 会取消并等待在途注册，
// 成功时先注销，再从实际注销时刻起等待完整排空延迟。
func TestLateRegistrationGetsFullDrain(t *testing.T) {
	const delay = 60 * time.Millisecond
	srvStarted := make(chan struct{})
	regEntered := make(chan struct{})
	var deregAt atomic.Int64
	var transportAliveDuringDereg atomic.Bool
	var transportCtx atomic.Value

	srv := &callbackServer{
		start: func(ctx context.Context) error {
			transportCtx.Store(ctx)
			close(srvStarted)
			<-ctx.Done()
			return nil
		},
	}
	reg := &callbackRegistry{
		register: func(ctx context.Context, _ *registry.ServiceInstance) error {
			close(regEntered)
			<-ctx.Done()
			time.Sleep(25 * time.Millisecond)
			return nil
		},
		deregister: func(context.Context, *registry.ServiceInstance) error {
			if ctx, ok := transportCtx.Load().(context.Context); ok && ctx.Err() == nil {
				transportAliveDuringDereg.Store(true)
			}
			deregAt.Store(time.Now().UnixNano())
			return nil
		},
	}

	app := New(
		WithServers(srv),
		WithRegistry(reg),
		WithDrainDelay(delay),
	)
	run, stop := make(chan error, 1), make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, srvStarted, "server start")
	waitForSignal(t, regEntered, "registration")
	go func() { stop <- app.Stop() }()
	if err := waitRun(t, stop); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	stopFinished := time.Now()
	if err := waitRun(t, run); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if n := reg.deregisterCalls.Load(); n != 1 {
		t.Fatalf("deregister calls = %d, want 1", n)
	}
	if !transportAliveDuringDereg.Load() {
		t.Fatal("transport lifecycle context was canceled before deregistration/drain")
	}
	drained := stopFinished.Sub(time.Unix(0, deregAt.Load()))
	if drained < delay {
		t.Fatalf("drained for %v after deregister, want at least %v", drained, delay)
	}
}

// TestSIGTERMDuringStartup verifies that SIGTERM received while waiting for
// server readiness runs BeforeStop, server Stop, and AfterStop hooks.
// TestSIGTERMDuringStartup 验证等待服务就绪期间收到 SIGTERM 时仍执行停机钩子与清理。
func TestSIGTERMDuringStartup(t *testing.T) {
	started := make(chan struct{})
	events := &eventLog{}
	srv := &unreadyServer{
		ready:   make(chan struct{}),
		started: started,
		events:  events,
	}
	app := New(
		WithServers(srv),
		WithSignal(syscall.SIGTERM),
		BeforeStop(func(context.Context) error {
			events.add("beforeStop")
			return nil
		}),
		AfterStop(func(context.Context) error {
			events.add("afterStop")
			return nil
		}),
	)
	run := make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, started, "server start")
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := waitRun(t, run); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	assertEventOrder(t, events, "beforeStop", "server:stop", "afterStop")
}

// TestAfterStartCanceledByServerFailure verifies that a server startup failure
// cancels the context passed to a blocking AfterStart hook and surfaces the
// server error.
// TestAfterStartCanceledByServerFailure 验证传输服务启动失败会取消阻塞中的
// AfterStart 钩子上下文并返回服务错误。
func TestAfterStartCanceledByServerFailure(t *testing.T) {
	boom := errors.New("server start boom")
	hookEntered := make(chan struct{})
	app := New(
		WithServers(&failingServer{startErr: boom, failAfter: hookEntered}),
		AfterStart(func(ctx context.Context) error {
			close(hookEntered)
			<-ctx.Done()
			return ctx.Err()
		}),
	)
	run := make(chan error, 1)
	go func() { run <- app.Run() }()
	if err := waitRun(t, run); !errors.Is(err, boom) {
		t.Fatalf("Run() = %v, want %v", err, boom)
	}
}

type callbackRegistry struct {
	countingRegistry
	register   func(context.Context, *registry.ServiceInstance) error
	deregister func(context.Context, *registry.ServiceInstance) error
}

func (r *callbackRegistry) Register(ctx context.Context, inst *registry.ServiceInstance) error {
	r.registerCalls.Add(1)
	if r.register != nil {
		return r.register(ctx, inst)
	}
	return nil
}

func (r *callbackRegistry) Deregister(ctx context.Context, inst *registry.ServiceInstance) error {
	r.deregisterCalls.Add(1)
	if r.deregister != nil {
		return r.deregister(ctx, inst)
	}
	return nil
}

type callbackServer struct {
	start func(context.Context) error
	stop  func(context.Context) error
}

func (s *callbackServer) Start(ctx context.Context) error { return s.start(ctx) }
func (s *callbackServer) Stop(ctx context.Context) error {
	if s.stop != nil {
		return s.stop(ctx)
	}
	return nil
}
func (s *callbackServer) Health() bool { return true }

type unreadyServer struct {
	ready   chan struct{}
	started chan struct{}
	events  *eventLog
}

func (s *unreadyServer) Start(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	return nil
}

func (s *unreadyServer) Stop(context.Context) error {
	s.events.add("server:stop")
	return nil
}
func (s *unreadyServer) Health() bool           { return false }
func (s *unreadyServer) Ready() <-chan struct{} { return s.ready }

// TestServerSelfCancelNotSwallowed verifies that a server failing on its own
// with context.Canceled while the service is not stopping is reported by Run.
// TestServerSelfCancelNotSwallowed 验证传输服务自身返回 context.Canceled 时不会被
// Run 误当成正常停机吞掉。
func TestServerSelfCancelNotSwallowed(t *testing.T) {
	app := New(WithServers(&failingServer{startErr: context.Canceled}))
	run := make(chan error, 1)
	go func() { run <- app.Run() }()
	if err := waitRun(t, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}
}

// TestExplicitEndpointAvailableInBeforeStart verifies that explicitly
// configured endpoints are already visible via Service.Endpoint in BeforeStart.
// TestExplicitEndpointAvailableInBeforeStart 验证显式配置的端点在 BeforeStart 中
// 即可通过 Service.Endpoint 读取。
func TestExplicitEndpointAvailableInBeforeStart(t *testing.T) {
	ep, err := url.Parse("http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	app := New(
		WithEndpoint(ep),
		BeforeStart(func(ctx context.Context) error {
			svc, ok := ServiceContextKey.FromContext(ctx)
			if !ok {
				return errors.New("missing service in context")
			}
			got = svc.Endpoint()
			return nil
		}),
		AfterStart(func(ctx context.Context) error {
			svc, _ := ServiceContextKey.FromContext(ctx)
			return svc.Stop()
		}),
	)
	if err := app.Run(); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if len(got) != 1 || got[0] != "http://127.0.0.1:8080" {
		t.Fatalf("Endpoint() in BeforeStart = %v, want [http://127.0.0.1:8080]", got)
	}
}

// TestBeforeStartStopClosesPreboundServer verifies that stopping during
// BeforeStart does not call Stop on never-started custom servers (which may
// block waiting for Start), while still calling Close on io.Closer servers to
// release pre-bound listeners.
// TestBeforeStartStopClosesPreboundServer 验证在 BeforeStart 期间停机时不会对
// 从未启动的自定义服务器调用 Stop（避免挂住回滚），但会调用实现 io.Closer 的服务器
// 的 Close 以释放预绑定监听器。
func TestBeforeStartStopClosesPreboundServer(t *testing.T) {
	var closeCalls atomic.Int32
	customSrv := &callbackServer{
		start: func(context.Context) error {
			t.Error("custom server Start should not run when stopped during BeforeStart")
			return nil
		},
		stop: func(context.Context) error {
			t.Error("custom server Stop should not be called when Start never ran")
			return nil
		},
	}
	closableSrv := &closableCallbackServer{
		callbackServer: callbackServer{
			start: func(context.Context) error {
				t.Error("closable server Start should not run when stopped during BeforeStart")
				return nil
			},
			stop: func(context.Context) error {
				t.Error("closable server Stop should not be called when Start never ran")
				return nil
			},
		},
		closeFn: func() error {
			closeCalls.Add(1)
			return nil
		},
	}
	entered := make(chan struct{})
	app := New(
		WithServers(customSrv, closableSrv),
		BeforeStart(func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}),
	)
	run := make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, entered, "BeforeStart")
	if err := app.Stop(); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := waitRun(t, run); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("server Close calls = %d, want 1", got)
	}
}

type closableCallbackServer struct {
	callbackServer
	closeFn func() error
}

func (s *closableCallbackServer) Close() error { return s.closeFn() }

// TestTaskStartSelfCancelSurvivesConcurrentStop verifies that a task failing
// on its own with context.Canceled is not swallowed when a concurrent Stop
// arrives during task cleanup.
// TestTaskStartSelfCancelSurvivesConcurrentStop 验证任务自身返回 context.Canceled
// 后，即使在任务清理期间收到并发 Stop，也不会被吞掉。
func TestTaskStartSelfCancelSurvivesConcurrentStop(t *testing.T) {
	stopEntered, stopRelease := make(chan struct{}), make(chan struct{})
	task := &callbackTask{
		start: func(context.Context) error {
			return context.Canceled
		},
		stop: func(context.Context) error {
			close(stopEntered)
			<-stopRelease
			return nil
		},
	}
	app := New(WithTasks(task))
	run := make(chan error, 1)
	go func() { run <- app.Run() }()
	waitForSignal(t, stopEntered, "task Stop")
	stopDone := make(chan error, 1)
	go func() { stopDone <- app.Stop() }()
	for app.readyState.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	close(stopRelease)
	if err := waitRun(t, stopDone); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := waitRun(t, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}
}

type callbackTask struct {
	start func(context.Context) error
	stop  func(context.Context) error
}

func (t *callbackTask) Start(ctx context.Context) error { return t.start(ctx) }
func (t *callbackTask) Stop(ctx context.Context) error  { return t.stop(ctx) }
