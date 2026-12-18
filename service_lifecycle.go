package gala

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/signal"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server"
)

// serviceRun owns the coordination state for one invocation of Service.Run.
// It is strictly scoped to a single Run call and must not escape it.
// serviceRun 持有单次 Service.Run 调用的生命周期协调状态，仅在单次 Run 内使用，不得向外暴露。
type serviceRun struct {
	service    *Service
	appCtx     context.Context
	workerCtx  context.Context
	cleanupCtx context.Context
	workers    *errgroup.Group

	startedServers int
	serverStopErrs []error

	tasks            []Task
	tasksStarted     bool
	tasksStopped     chan struct{} // task cleanup has finished
	tasksStoppedOnce sync.Once
	taskStopErr      error

	beforeStopDone     chan struct{} // beforeStop hooks and deregistration have finished
	beforeStopDoneOnce sync.Once
}

func newServiceRun(s *Service) (*serviceRun, context.CancelFunc) {
	appCtx := ServiceContextKey.NewContext(s.ctx, s)
	workers, workerCtx := errgroup.WithContext(appCtx)
	tasks := make([]Task, 0, len(s.opts.tasks))
	for _, task := range s.opts.tasks {
		if task != nil {
			tasks = append(tasks, task)
		}
	}

	// Preserve the caller's deadline but detach cancellation for cleanup.
	// 清理上下文保留调用方截止时间，同时解除取消信号的关联。
	detached := context.WithoutCancel(s.opts.context)
	cancel := context.CancelFunc(func() {})
	if deadline, ok := s.opts.context.Deadline(); ok {
		detached, cancel = context.WithDeadline(detached, deadline)
	}
	run := &serviceRun{
		service:        s,
		appCtx:         appCtx,
		workerCtx:      workerCtx,
		cleanupCtx:     ServiceContextKey.NewContext(detached, s),
		workers:        workers,
		serverStopErrs: make([]error, len(s.opts.servers)),
		tasks:          tasks,
		tasksStopped:   make(chan struct{}),
		beforeStopDone: make(chan struct{}),
	}
	if len(tasks) == 0 {
		run.closeTasksStopped()
	}
	return run, cancel
}

func (r *serviceRun) stopping() bool {
	return r.service.readyState.Load() >= serviceStopping || r.workerCtx.Err() != nil
}

func (r *serviceRun) ignoreStopCancel(err error) error {
	if r.stopping() && onlyCanceled(err) {
		return nil
	}
	return err
}

// runBeforeStart runs the hooks before launching any server. On failure it closes
// prebound servers and returns the final startup and cleanup errors.
// runBeforeStart 在启动传输服务前执行钩子；失败时关闭预绑定的服务并返回最终错误。
func (r *serviceRun) runBeforeStart() (bool, error) {
	s := r.service
	for _, fn := range s.opts.beforeStart {
		if fn == nil {
			continue
		}
		if r.stopping() {
			cleanupErr := s.stop(true)
			return false, errors.Join(r.ignoreStopCancel(s.ctx.Err()), cleanupErr, r.closeUnstartedServers())
		}
		if err := fn(r.appCtx); err != nil {
			cause := r.ignoreStopCancel(err)
			cleanupErr := s.stop(true)
			if cause == nil {
				cause = r.ignoreStopCancel(s.ctx.Err())
			}
			return false, errors.Join(cause, cleanupErr, r.closeUnstartedServers())
		}
	}
	return true, nil
}

func (r *serviceRun) runAfterStart() (bool, error) {
	for _, fn := range r.service.opts.afterStart {
		if fn == nil {
			continue
		}
		if r.stopping() {
			return false, r.rollbackStartup(nil)
		}
		if err := fn(r.workerCtx); err != nil {
			return false, r.rollbackStartup(r.ignoreStopCancel(err))
		}
	}
	if r.stopping() {
		return false, r.rollbackStartup(nil)
	}
	return true, nil
}

func (r *serviceRun) runAfterStop(runErr error) error {
	ctx := r.cleanupCtx
	if timeout := r.service.opts.stopTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for _, fn := range r.service.opts.afterStop {
		if fn != nil {
			runErr = errors.Join(runErr, fn(ctx))
		}
	}
	return runErr
}

// startServers launches transports and arranges their shutdown after both
// deregistration and task cleanup have finished.
// startServers 启动传输服务，并在注销和任务清理均结束后停止传输服务。
func (r *serviceRun) startServers(transportCtx context.Context) {
	s := r.service
	var wg sync.WaitGroup
	for i, srv := range s.opts.servers {
		if r.stopping() {
			break
		}
		r.startedServers++
		if srv == nil {
			continue
		}
		r.workers.Go(func() error { //nolint:contextcheck // Transport cleanup uses the detached cleanup context.
			<-r.workerCtx.Done()
			<-r.beforeStopDone
			<-r.tasksStopped

			stopCtx := r.cleanupCtx
			if s.opts.stopTimeout > 0 {
				var cancel context.CancelFunc
				stopCtx, cancel = context.WithTimeout(stopCtx, s.opts.stopTimeout)
				defer cancel()
			}
			r.serverStopErrs[i] = srv.Stop(stopCtx)
			return nil
		})
		wg.Add(1)
		r.workers.Go(func() error {
			wg.Done()
			err := srv.Start(transportCtx)
			if err == nil && !r.stopping() {
				return errors.New("gala: server exited unexpectedly")
			}
			return r.ignoreStopCancel(err)
		})
	}
	wg.Wait()
}

// waitServersReady waits for transports that advertise readiness before registering.
// waitServersReady 在注册前等待支持就绪通知的传输服务。
func (r *serviceRun) waitServersReady() bool {
	for _, srv := range r.service.opts.servers {
		if ready, ok := srv.(server.Readier); ok {
			select {
			case <-ready.Ready():
			case <-r.workerCtx.Done():
				return false
			}
		}
	}
	return !r.stopping()
}

func (r *serviceRun) closeUnstartedServers() error {
	var errs []error
	for _, srv := range r.service.opts.servers[r.startedServers:] {
		if closer, ok := srv.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *serviceRun) waitWorkers() error {
	err := r.workers.Wait()
	if err == nil {
		err = r.ignoreStopCancel(r.service.ctx.Err())
	}
	return errors.Join(err, errors.Join(r.serverStopErrs...))
}

// rollbackStartup handles startup rollback before the task worker runs.
func (r *serviceRun) rollbackStartup(cause error) error {
	cleanupErr := r.service.stop(true)
	r.closeBeforeStopDone()
	r.closeTasksStopped()
	return errors.Join(cause, cleanupErr, r.closeUnstartedServers(), r.waitWorkers())
}

// register advertises the service instance. If startup fails or Stop wins the
// race, it completes shutdown before returning the lifecycle result.
// register 注册服务实例；若启动失败或停机抢先发生，先完成清理再返回最终结果。
func (r *serviceRun) register() (bool, error) {
	s := r.service
	instance, err := s.registryService()
	if err != nil {
		return false, r.rollbackStartup(err)
	}
	s.mux.Lock()
	s.instance = instance
	s.mux.Unlock()

	if s.opts.registry == nil {
		return true, nil
	}

	s.mux.Lock()
	if r.stopping() {
		s.mux.Unlock()
		return false, r.rollbackStartup(nil)
	}
	rctx, rcancel := context.WithTimeout(r.workerCtx, s.opts.registryTimeout)
	regDone := make(chan struct{})
	s.regCancel = rcancel
	s.regDone = regDone
	s.mux.Unlock()

	err = s.opts.registry.Register(rctx, instance)
	rcancel()

	s.mux.Lock()
	lateDereg := s.regCancel == nil
	s.regCancel = nil
	s.regDone = nil
	if err != nil {
		s.mux.Unlock()
		close(regDone)
		return false, r.rollbackStartup(r.ignoreStopCancel(err))
	}
	if lateDereg {
		// Stop canceled registration without waiting for it. A successful late
		// registration must be undone here after the stop hooks finish.
		// Stop 已取消注册但未等待其完成，需在停机钩子结束后补注销成功提交的实例。
		s.mux.Unlock()
		close(regDone)
		cleanupErr := s.stop(true)
		deregErr := s.deregister(r.appCtx, instance)
		r.closeBeforeStopDone()
		r.closeTasksStopped()
		return false, errors.Join(deregErr, cleanupErr, r.waitWorkers())
	}
	s.registered = true
	s.mux.Unlock()
	close(regDone)
	return true, nil
}

// startTasks gives one worker responsibility for both starting and stopping
// tasks in option order. This prevents Stop from overtaking an in-flight Start.
// startTasks 由同一协程按配置顺序启停任务，防止 Stop 先于仍在执行的 Start 完成。
func (r *serviceRun) startTasks() {
	s := r.service
	if len(r.tasks) == 0 {
		if r.workerCtx.Err() == nil {
			s.readyState.CompareAndSwap(serviceStarting, serviceReady)
		}
		return
	}

	r.tasksStarted = true
	r.workers.Go(func() error {
		var startErr error
		for _, task := range r.tasks {
			if r.stopping() {
				break
			}
			if err := task.Start(r.appCtx); err != nil {
				startErr = r.ignoreStopCancel(err)
				break
			}
		}
		if startErr == nil && r.workerCtx.Err() == nil {
			s.readyState.CompareAndSwap(serviceStarting, serviceReady)
			<-r.workerCtx.Done()
		}

		r.taskStopErr = r.stopTasks()
		r.closeTasksStopped()
		return startErr
	})
}

// stopTasks gives every task its own cleanup budget and collects all errors,
// including cancellation. Stop also runs for tasks whose Start was skipped.
// stopTasks 为每个任务分配独立清理预算，收集所有错误，包括取消错误。
// 即使未执行 Start，也会调用该任务的 Stop。
func (r *serviceRun) stopTasks() error {
	timeout := r.service.opts.effectiveTaskStopTimeout()
	var errs []error
	for _, task := range r.tasks {
		stopCtx, cancel := context.WithTimeout(r.cleanupCtx, timeout)
		if err := task.Stop(stopCtx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	return errors.Join(errs...)
}

func (r *serviceRun) closeTasksStopped() {
	r.tasksStoppedOnce.Do(func() { close(r.tasksStopped) })
}

// On an early return, no task worker exists to close the gate.
func (r *serviceRun) closeTasksStoppedIfUnstarted() {
	if !r.tasksStarted {
		r.closeTasksStopped()
	}
}

func (r *serviceRun) closeBeforeStopDone() {
	r.beforeStopDoneOnce.Do(func() { close(r.beforeStopDone) })
}

// watchShutdown also runs the stop hooks and deregistration for worker failures
// and external cancellation, which may never invoke Service.Stop directly.
func (r *serviceRun) watchShutdown() {
	r.workers.Go(func() error {
		defer r.closeBeforeStopDone()
		<-r.workerCtx.Done()
		_ = r.service.stop(true) // Run reports the stored stop error.
		return nil
	})
}

// watchSignals returns a cleanup function that waits for the signal watcher.
func (s *Service) watchSignals() func() {
	if len(s.opts.signals) == 0 {
		return func() {}
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, s.opts.signals...)
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ch:
			_ = s.Stop() // Run reports the stored stop error.
		case <-stop:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(stop)
		<-stopped
	}
}

func (s *Service) stop(skipDrain bool) error {
	s.stopOnce.Do(func() {
		s.readyState.Store(serviceStopping)
		if s.cancel != nil {
			defer s.cancel()
		}
		drain := !skipDrain && s.opts.drainDelay > 0
		s.mux.Lock()
		rcancel := s.regCancel
		regDone := s.regDone
		if !drain && rcancel != nil {
			s.regCancel = nil
		}
		s.mux.Unlock()
		if rcancel != nil {
			rcancel()
		}

		detached := ServiceContextKey.NewContext(context.WithoutCancel(s.ctx), s)
		errs := s.runBeforeStop(detached)

		if drain && regDone != nil {
			<-regDone
		}

		s.mux.Lock()
		registered := s.registered
		s.registered = false
		instance := s.instance
		s.mux.Unlock()
		if registered {
			if err := s.deregister(detached, instance); err != nil {
				errs = append(errs, err)
			}
		}

		if drain {
			timer := time.NewTimer(s.opts.drainDelay)
			select {
			case <-timer.C:
			case <-s.ctx.Done():
				timer.Stop()
			}
		}

		s.stopErr = errors.Join(errs...)
	})
	return s.stopErr
}

// runBeforeStop executes all shutdown hooks within the shared hook budget.
func (s *Service) runBeforeStop(ctx context.Context) []error {
	const defaultHookTimeout = 30 * time.Second
	budget := s.opts.stopTimeout
	if budget <= 0 {
		budget = defaultHookTimeout
	}
	deadline := time.Now().Add(budget)
	if parent, ok := s.ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	hookCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var errs []error
	for _, fn := range s.opts.beforeStop {
		if fn == nil {
			continue
		}
		if err := fn(hookCtx); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (s *Service) deregister(ctx context.Context, instance *registry.ServiceInstance) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.opts.registryTimeout)
	defer cancel()
	return s.opts.registry.Deregister(ctx, instance)
}

func (s *Service) registryService() (*registry.ServiceInstance, error) {
	endpoints := make([]string, 0, len(s.opts.endpoints))
	for _, e := range s.opts.endpoints {
		if e == nil {
			continue
		}
		endpoints = append(endpoints, e.String())
	}
	if len(endpoints) == 0 {
		for _, srv := range s.opts.servers {
			if r, ok := srv.(server.Endpointer); ok {
				e, err := r.Endpoint()
				if err != nil {
					return nil, err
				}
				endpoints = append(endpoints, e.String())
			}
		}
	}
	return &registry.ServiceInstance{
		ID:        s.opts.id,
		Name:      s.opts.name,
		Version:   s.opts.version,
		Metadata:  maps.Clone(s.opts.metadata),
		Endpoints: endpoints,
	}, nil
}

// onlyCanceled reports whether every leaf in a wrapped or joined error is context.Canceled.
func onlyCanceled(err error) bool {
	switch e := err.(type) { //nolint:errorlint // Walk each immediate wrapper and every joined error leaf.
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		for _, child := range children {
			if !onlyCanceled(child) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return onlyCanceled(e.Unwrap())
	default:
		return errors.Is(err, context.Canceled)
	}
}
