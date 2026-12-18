package gala

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server"
)

func propSeed() uint64 {
	if raw := os.Getenv("GALA_PROP_SEED"); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return v
		}
	}
	return 20261208
}

func propIters(defaultN, shortN int) int {
	if raw := os.Getenv("GALA_PROP_ITERS"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	if testing.Short() {
		return shortN
	}
	return defaultN
}

type propServer struct {
	seq          *atomic.Int64
	crashErr     error
	earlyNilExit bool
	healthy      atomic.Bool
	started      atomic.Bool
	stopCalled   atomic.Bool
	stopSeq      atomic.Int64
	closeCalls   atomic.Int32
	readyCh      chan struct{}
	readyOnce    sync.Once
	blockCh      chan struct{}
	stopOnce     sync.Once
}

func newPropServer(seq *atomic.Int64) *propServer {
	s := &propServer{seq: seq, readyCh: make(chan struct{}), blockCh: make(chan struct{})}
	s.healthy.Store(true)
	return s
}

func (s *propServer) Start(ctx context.Context) error {
	s.started.Store(true)
	if s.crashErr != nil {
		return s.crashErr
	}
	if s.earlyNilExit {
		return nil
	}
	s.readyOnce.Do(func() { close(s.readyCh) })
	select {
	case <-ctx.Done():
		return nil
	case <-s.blockCh:
		return nil
	}
}

func (s *propServer) Stop(context.Context) error {
	s.stopCalled.Store(true)
	s.stopSeq.CompareAndSwap(0, s.seq.Add(1))
	s.stopOnce.Do(func() { close(s.blockCh) })
	return nil
}

func (s *propServer) Health() bool { return s.healthy.Load() }

type propReadierCloserServer struct {
	*propServer
	ep *url.URL
}

func (s *propReadierCloserServer) Ready() <-chan struct{}      { return s.readyCh }
func (s *propReadierCloserServer) Endpoint() (*url.URL, error) { return s.ep, nil }
func (s *propReadierCloserServer) Close() error {
	s.closeCalls.Add(1)
	return nil
}

var (
	_ server.Server     = (*propServer)(nil)
	_ server.Readier    = (*propReadierCloserServer)(nil)
	_ server.Endpointer = (*propReadierCloserServer)(nil)
	_ io.Closer         = (*propReadierCloserServer)(nil)
)

type propTask struct {
	seq      *atomic.Int64
	startErr error
	startSeq atomic.Int64
	stopSeq  atomic.Int64
}

func (t *propTask) Start(context.Context) error {
	t.startSeq.Store(t.seq.Add(1))
	return t.startErr
}

func (t *propTask) Stop(context.Context) error {
	t.stopSeq.Store(t.seq.Add(1))
	return nil
}

type propRegistry struct {
	failRegister bool
	asyncDelay   time.Duration
	onRegister   func()
	committed    atomic.Int32
	deregister   atomic.Int32
	closeCalls   atomic.Int32
}

func (r *propRegistry) Register(ctx context.Context, _ *registry.ServiceInstance) error {
	if r.onRegister != nil {
		r.onRegister()
	}
	if r.asyncDelay > 0 {
		timer := time.NewTimer(r.asyncDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	if r.failRegister {
		return errors.New("register failed")
	}
	r.committed.Add(1)
	return nil
}

func (r *propRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deregister.Add(1)
	return nil
}

func (r *propRegistry) Close() error {
	r.closeCalls.Add(1)
	return nil
}

func genRandomErrorTree(rng *rand.Rand, depth int) (hasNonNil, allCanceled bool, err error) {
	if depth <= 0 || rng.IntN(3) == 0 {
		switch rng.IntN(4) {
		case 0:
			return true, true, context.Canceled
		case 1:
			return true, false, context.DeadlineExceeded
		case 2:
			return true, false, errors.New("custom error")
		default:
			return false, true, nil
		}
	}
	if rng.IntN(2) == 0 {
		childNonNil, childAllCanceled, child := genRandomErrorTree(rng, depth-1)
		if child == nil {
			return true, false, fmt.Errorf("wrap: %w", child)
		}
		return childNonNil, childAllCanceled, fmt.Errorf("wrap: %w", child)
	}
	n := 1 + rng.IntN(4)
	children := make([]error, 0, n)
	hasNonNil = false
	allCanceled = true
	for range n {
		cNonNil, cAll, c := genRandomErrorTree(rng, depth-1)
		children = append(children, c)
		if cNonNil {
			hasNonNil = true
			if !cAll {
				allCanceled = false
			}
		}
	}
	return hasNonNil, allCanceled, errors.Join(children...)
}

func TestProperty_OnlyCanceledAlgebra(t *testing.T) {
	seed := propSeed()
	iters := propIters(600, 150)
	rng := rand.New(rand.NewPCG(seed+7, seed+13))

	for iter := range iters {
		depth := rng.IntN(5)
		hasNonNil, allCanceled, err := genRandomErrorTree(rng, depth)
		want := hasNonNil && allCanceled
		got := onlyCanceled(err)
		if got != want {
			t.Fatalf("seed=%d iter=%d: onlyCanceled(%v) = %v, want %v (hasNonNil=%v allCanceled=%v)",
				seed, iter, err, got, want, hasNonNil, allCanceled)
		}
	}
}

type lifecyclePropFixture struct {
	rawServers      []*propServer
	closerServers   []*propReadierCloserServer
	rawTasks        []*propTask
	reg             *propRegistry
	beforeStopCalls *atomic.Int32
	afterStopCalls  *atomic.Int32
	app             *Service
}

func assertLifecycleInvariants(t *testing.T, f lifecyclePropFixture, seed uint64, iter int) {
	t.Helper()
	if f.app.Live() || f.app.Ready() {
		t.Fatalf("seed=%d iter=%d: Live=%v Ready=%v after Run()", seed, iter, f.app.Live(), f.app.Ready())
	}
	if got := f.beforeStopCalls.Load(); got > 1 {
		t.Fatalf("seed=%d iter=%d: BeforeStop=%d, want <= 1", seed, iter, got)
	}
	if got := f.afterStopCalls.Load(); got != 1 {
		t.Fatalf("seed=%d iter=%d: AfterStop=%d, want 1", seed, iter, got)
	}
	if f.reg != nil {
		if f.reg.deregister.Load() != f.reg.committed.Load() {
			t.Fatalf("seed=%d iter=%d: Deregister=%d != committed Register=%d", seed, iter, f.reg.deregister.Load(), f.reg.committed.Load())
		}
		if f.reg.closeCalls.Load() != 0 {
			t.Fatalf("seed=%d iter=%d: Registry.Close=%d, want 0", seed, iter, f.reg.closeCalls.Load())
		}
	}
	var maxTaskStopSeq int64
	for i, pt := range f.rawTasks {
		sSeq, eSeq := pt.startSeq.Load(), pt.stopSeq.Load()
		if sSeq > 0 && eSeq <= sSeq {
			t.Fatalf("seed=%d iter=%d: task[%d] startSeq=%d stopSeq=%d", seed, iter, i, sSeq, eSeq)
		}
		if eSeq > maxTaskStopSeq {
			maxTaskStopSeq = eSeq
		}
	}
	for i, ps := range f.rawServers {
		if maxTaskStopSeq > 0 && ps.stopSeq.Load() > 0 && ps.stopSeq.Load() <= maxTaskStopSeq {
			t.Fatalf("seed=%d iter=%d: server[%d] stopSeq=%d <= maxTaskStopSeq=%d", seed, iter, i, ps.stopSeq.Load(), maxTaskStopSeq)
		}
	}
	for i, rc := range f.closerServers {
		if !rc.started.Load() {
			if rc.stopCalled.Load() {
				t.Fatalf("seed=%d iter=%d: unstarted server[%d] had Stop called", seed, iter, i)
			}
			if rc.closeCalls.Load() != 1 {
				t.Fatalf("seed=%d iter=%d: unstarted Closer server[%d] Close=%d, want 1", seed, iter, i, rc.closeCalls.Load())
			}
		}
	}
}

func runLifecyclePropCase(t *testing.T, rng *rand.Rand, seed uint64, iter int) {
	t.Helper()
	var seq atomic.Int64
	parentCtx, parentCancel := context.WithCancel(t.Context())
	defer parentCancel()

	numServers := rng.IntN(4)
	numTasks := rng.IntN(4)
	useRegistry := rng.IntN(2) == 1
	drainDelay := time.Duration(rng.IntN(3)) * time.Millisecond
	stopTimeout := time.Duration(rng.IntN(3)) * 50 * time.Millisecond
	taskStopTimeout := time.Duration(rng.IntN(3)) * 50 * time.Millisecond
	faultMode := rng.IntN(7)
	triggerMode := rng.IntN(3)

	rawServers := make([]*propServer, 0, numServers)
	closerServers := make([]*propReadierCloserServer, 0, numServers)
	srvArgs := make([]server.Server, 0, numServers)
	for i := range numServers {
		ps := newPropServer(&seq)
		rawServers = append(rawServers, ps)
		if rng.IntN(2) == 1 {
			ep := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", 18000+i)}
			rc := &propReadierCloserServer{propServer: ps, ep: ep}
			closerServers = append(closerServers, rc)
			srvArgs = append(srvArgs, rc)
		} else {
			srvArgs = append(srvArgs, ps)
		}
	}
	if numServers > 0 {
		idx := rng.IntN(numServers)
		switch faultMode {
		case 2:
			rawServers[idx].crashErr = errors.New("server crashed")
		case 6:
			rawServers[idx].earlyNilExit = true
		}
	}

	rawTasks := make([]*propTask, 0, numTasks)
	taskArgs := make([]Task, 0, numTasks+1)
	for range numTasks {
		pt := &propTask{seq: &seq}
		rawTasks = append(rawTasks, pt)
		taskArgs = append(taskArgs, pt)
	}
	if rng.IntN(2) == 1 {
		taskArgs = append(taskArgs, nil)
	}
	if faultMode == 5 && len(rawTasks) > 0 {
		rawTasks[rng.IntN(len(rawTasks))].startErr = errors.New("task start failed")
	}

	var reg *propRegistry
	if useRegistry {
		reg = &propRegistry{
			failRegister: faultMode == 3,
			asyncDelay:   time.Duration(rng.IntN(3)) * time.Millisecond,
		}
	}

	var beforeStopCalls, afterStopCalls atomic.Int32
	var app *Service
	triggerShutdown := func() {
		switch triggerMode {
		case 0:
			go func() { _ = app.Stop() }() // The property verifies lifecycle invariants, including injected failures.
		case 1:
			for range 3 {
				go func() { _ = app.Stop() }() // The property verifies lifecycle invariants, including injected failures.
			}
		case 2:
			parentCancel()
		}
	}
	if reg != nil && rng.IntN(4) == 0 {
		reg.onRegister = triggerShutdown
	}

	opts := []Option{
		WithContext(parentCtx),
		WithSignal(),
		WithServers(srvArgs...),
		WithTasks(taskArgs...),
		WithDrainDelay(drainDelay),
		WithStopTimeout(stopTimeout),
		WithTaskStopTimeout(taskStopTimeout),
		BeforeStart(func(context.Context) error {
			if faultMode == 1 {
				return errors.New("beforeStart failed")
			}
			return nil
		}),
		AfterStart(func(context.Context) error {
			if faultMode == 4 {
				return errors.New("afterStart failed")
			}
			return nil
		}),
		BeforeStop(func(context.Context) error { beforeStopCalls.Add(1); return nil }),
		AfterStop(func(context.Context) error { afterStopCalls.Add(1); return nil }),
	}
	if reg != nil {
		opts = append(opts, WithRegistry(reg))
	}

	app = New(opts...)
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run() }()

	if faultMode == 0 || (faultMode == 2 && numServers == 0) || (faultMode == 6 && numServers == 0) || (faultMode == 3 && reg == nil) || (faultMode == 5 && len(rawTasks) == 0) {
		if rng.IntN(2) == 0 {
			time.Sleep(time.Millisecond)
		}
		triggerShutdown()
	}

	select {
	case <-runDone: //nolint:errcheck // The property verifies shutdown invariants for both successful and faulty runs.
	case <-time.After(3 * time.Second):
		parentCancel()
		t.Fatalf("seed=%d iter=%d: Run() deadlocked", seed, iter)
	}

	assertLifecycleInvariants(t, lifecyclePropFixture{
		rawServers:      rawServers,
		closerServers:   closerServers,
		rawTasks:        rawTasks,
		reg:             reg,
		beforeStopCalls: &beforeStopCalls,
		afterStopCalls:  &afterStopCalls,
		app:             app,
	}, seed, iter)
}

func TestProperty_LifecycleStateMachine(t *testing.T) {
	seed := propSeed()
	iters := propIters(120, 30)
	rng := rand.New(rand.NewPCG(seed, seed+1))
	for iter := range iters {
		runLifecyclePropCase(t, rng, seed, iter)
	}
}
