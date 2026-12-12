package asynq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/apus-run/gala/pkg/encoding"
	"github.com/apus-run/gala/server"
)

var (
	_ server.Server  = (*Scheduler)(nil)
	_ server.Readier = (*Scheduler)(nil)
	_ io.Closer      = (*Scheduler)(nil)
)

// Scheduler 与 WaitResult 相关哨兵错误。
var (
	ErrNilScheduler  = errors.New("asynq transport: scheduler is nil")
	ErrEmptyCronSpec = errors.New("asynq transport: cron spec is empty")
	ErrEmptyEntryID  = errors.New("asynq transport: entry id is empty")
	ErrNilInspector  = errors.New("asynq transport: inspector is nil")
	ErrTaskArchived  = errors.New("asynq transport: task archived")
)

const defaultWaitPollInterval = 500 * time.Millisecond

type schedulerRunner interface {
	Start(context.Context, []string) error
	Shutdown()
	Register(cronspec string, task *asynq.Task, opts ...asynq.Option) (string, error)
	Unregister(entryID string) error
}

type schedulerFactory func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner

func defaultSchedulerFactory(opt asynq.RedisConnOpt, opts *asynq.SchedulerOpts) schedulerRunner {
	runner := &redisScheduler{client: opt.MakeRedisClient().(redis.UniversalClient)}
	runner.Scheduler = asynq.NewScheduler(runner, opts)
	return runner
}

type redisScheduler struct {
	*asynq.Scheduler
	client  redis.UniversalClient
	started bool
}

// Let Asynq own the same pool that passed the startup probe.
func (s *redisScheduler) MakeRedisClient() any { return s.client }

func (s *redisScheduler) Start(ctx context.Context, keys []string) error {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Some Redis clients use socket timeouts independent of the caller's budget.
	checked := make(chan error, 1)
	go func() {
		checked <- probeQueueWrites(probe, s.client, keys)
	}()
	select {
	case err := <-checked:
		if err != nil {
			return err
		}
	case <-probe.Done():
		return probe.Err()
	}
	if err := probe.Err(); err != nil {
		return err
	}
	if err := s.Scheduler.Start(); err != nil {
		return err
	}
	s.started = true
	return nil
}

func (s *redisScheduler) Shutdown() {
	if !s.started {
		// Native Shutdown is a no-op before Start.
		_ = s.client.Close()
		return
	}
	s.Scheduler.Shutdown()
}

// SchedulerOption 配置 Asynq 周期任务调度器。
type SchedulerOption func(*SchedulerOptions)

// SchedulerOptions 保存 Scheduler 配置。
type SchedulerOptions struct {
	redisConnOpt  asynq.RedisConnOpt
	redisErr      error
	schedulerOpts *asynq.SchedulerOpts
	codec         encoding.Codec
	codecName     string
}

func defaultSchedulerOptions() SchedulerOptions {
	return SchedulerOptions{
		codecName: "json",
	}
}

// WithSchedulerRedisConnOpt 直接注入 asynq.RedisConnOpt（支持单机 / Cluster / Sentinel / Failover）。
func WithSchedulerRedisConnOpt(opt asynq.RedisConnOpt) SchedulerOption {
	return func(o *SchedulerOptions) {
		o.redisConnOpt = normalizeRedisConnOpt(opt)
		o.redisErr = nil
	}
}

// WithSchedulerRedisAddr 快捷设置单机 Redis 地址。
func WithSchedulerRedisAddr(addr string) SchedulerOption {
	return func(o *SchedulerOptions) {
		o.redisConnOpt = asynq.RedisClientOpt{Addr: addr}
		o.redisErr = nil
	}
}

// WithSchedulerRedisURI 通过 Redis URI 解析连接配置，解析错误延迟到 Register/Start 返回。
func WithSchedulerRedisURI(uri string) SchedulerOption {
	return func(o *SchedulerOptions) {
		opt, err := asynq.ParseRedisURI(uri)
		if err != nil {
			o.redisConnOpt = nil
			o.redisErr = err
			return
		}
		o.redisConnOpt = opt
		o.redisErr = nil
	}
}

// WithSchedulerOpts 透传原生 *asynq.SchedulerOpts（浅拷贝防外部修改）。
func WithSchedulerOpts(opts *asynq.SchedulerOpts) SchedulerOption {
	return func(o *SchedulerOptions) {
		if opts == nil {
			o.schedulerOpts = nil
			return
		}
		cp := *opts
		o.schedulerOpts = &cp
	}
}

// WithSchedulerCodec 设置周期任务默认编解码器（nil 忽略）。
func WithSchedulerCodec(c encoding.Codec) SchedulerOption {
	return func(o *SchedulerOptions) {
		if c == nil {
			return
		}
		o.codec = c
		o.codecName = ""
	}
}

// WithSchedulerCodecName 按注册名设置周期任务编解码器（默认 "json"）。
func WithSchedulerCodecName(name string) SchedulerOption {
	return func(o *SchedulerOptions) {
		o.codec = nil
		o.codecName = strings.ToLower(strings.TrimSpace(name))
	}
}

// Scheduler 将 *asynq.Scheduler 适配为 gala server.Server。
// 注意：底层 *asynq.Scheduler 不自带多副本选主，生产环境建议单实例运行或配合外部选主。
type Scheduler struct {
	opts    SchedulerOptions
	factory schedulerFactory

	mu            sync.Mutex
	state         serverState
	entries       map[string]string // entry ID -> queue
	failed        map[string]bool   // queues with a failed delivery
	runner        schedulerRunner
	stopCh        chan struct{}
	startDone     chan struct{}
	stoppingDone  chan struct{}
	cancelStartup context.CancelFunc
	stopRequested bool
	ready         chan struct{}
}

// NewScheduler 创建 Asynq 周期任务调度器。
func NewScheduler(opts ...SchedulerOption) *Scheduler {
	o := defaultSchedulerOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Scheduler{
		opts:    o,
		factory: defaultSchedulerFactory,
		state:   stateStopped,
		ready:   make(chan struct{}),
	}
}

func (s *Scheduler) ensureRunnerLocked() (schedulerRunner, error) {
	if s.runner != nil {
		return s.runner, nil
	}
	if s.opts.redisErr != nil {
		return nil, s.opts.redisErr
	}
	if s.opts.redisConnOpt == nil {
		return nil, ErrMissingRedisConn
	}
	s.entries = make(map[string]string)
	s.failed = make(map[string]bool)
	opts := asynq.SchedulerOpts{}
	if s.opts.schedulerOpts != nil {
		opts = *s.opts.schedulerOpts
	}
	// On failure PostEnqueueFunc has no TaskInfo. Asynq supplies the
	// registration options to EnqueueErrorHandler immediately afterwards.
	post, onError := opts.PostEnqueueFunc, opts.EnqueueErrorHandler
	opts.PostEnqueueFunc = func(info *asynq.TaskInfo, err error) {
		if err != nil {
			return
		}
		s.mu.Lock()
		delete(s.failed, info.Queue)
		s.mu.Unlock()
		if post != nil {
			post(info, nil)
		}
	}
	opts.EnqueueErrorHandler = func(task *asynq.Task, options []asynq.Option, err error) {
		queue := schedulerQueue(options)
		s.mu.Lock()
		if errors.Is(err, asynq.ErrDuplicateTask) || errors.Is(err, asynq.ErrTaskIDConflict) {
			delete(s.failed, queue)
		} else if s.hasQueueLocked(queue) {
			s.failed[queue] = true
		}
		s.mu.Unlock()
		if post != nil {
			post(nil, err)
		}
		if onError != nil {
			onError(task, options, err)
		}
	}
	s.runner = s.factory(s.opts.redisConnOpt, &opts)
	return s.runner, nil
}

func schedulerQueue(opts []asynq.Option) string {
	queue := "default"
	for _, opt := range opts {
		if opt == nil || opt.Type() != asynq.QueueOpt {
			continue
		}
		if name, ok := opt.Value().(string); ok {
			queue = name
		}
	}
	return queue
}

// Register 注册原始周期任务（启动前与运行中均可调用；Stop 释放底层调度器后重启需重新注册）。
func (s *Scheduler) Register(cronspec string, task *asynq.Task, opts ...asynq.Option) (string, error) {
	if s == nil {
		return "", ErrNilScheduler
	}
	if cronspec == "" {
		return "", ErrEmptyCronSpec
	}
	if task == nil {
		return "", ErrNilTask
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == stateStopping {
		return "", ErrServerStopping
	}
	runner, err := s.ensureRunnerLocked()
	if err != nil {
		return "", err
	}
	id, err := runner.Register(cronspec, task, opts...)
	if err == nil {
		s.entries[id] = schedulerQueue(opts)
	}
	return id, err
}

// Unregister 按 entryID 取消已注册的周期任务。
func (s *Scheduler) Unregister(entryID string) error {
	if s == nil {
		return ErrNilScheduler
	}
	if entryID == "" {
		return ErrEmptyEntryID
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runner == nil {
		return nil
	}
	if err := s.runner.Unregister(entryID); err != nil {
		return err
	}
	queue := s.entries[entryID]
	delete(s.entries, entryID)
	if !s.hasQueueLocked(queue) {
		delete(s.failed, queue)
	}
	return nil
}

func (s *Scheduler) hasQueueLocked(queue string) bool {
	for _, name := range s.entries {
		if name == queue {
			return true
		}
	}
	return false
}

// RegisterPeriodicTask 编码强类型载荷并注册周期任务。
func RegisterPeriodicTask[T any](
	s *Scheduler,
	cronspec, typename string,
	payload T,
	opts ...asynq.Option,
) (string, error) {
	if s == nil {
		return "", ErrNilScheduler
	}
	codec := resolveCodec(s.opts.codec, s.opts.codecName)
	if codec == nil {
		return "", ErrNilCodec
	}
	task, err := NewTask(typename, payload, codec)
	if err != nil {
		return "", err
	}
	return s.Register(cronspec, task, opts...)
}

// Start 启动调度器并阻塞，直到 Stop、Close 被调用或 ctx 取消。
func (s *Scheduler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	switch s.state {
	case stateRunning, stateStarting:
		s.mu.Unlock()
		return nil
	case stateStopping:
		s.mu.Unlock()
		return ErrServerStopping
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	runner, err := s.ensureRunnerLocked()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	s.state = stateStarting
	s.stopRequested = false
	startDone := make(chan struct{})
	stopCh := make(chan struct{})
	s.startDone = startDone
	s.stopCh = stopCh
	queues := make(map[string]int)
	for _, queue := range s.entries {
		queues[queue] = 1
	}
	startup, cancel := context.WithCancel(ctx)
	s.cancelStartup = cancel
	s.mu.Unlock()

	err = runner.Start(startup, queueProbeKeys(queues))
	cancel()

	s.mu.Lock()
	s.cancelStartup = nil
	close(startDone)
	s.startDone = nil
	if err != nil {
		s.state = stateStopped
		s.stopCh = nil
		s.mu.Unlock()
		return err
	}

	s.state = stateRunning
	if s.stopRequested {
		s.mu.Unlock()
		return s.stop(context.Background(), stopCh)
	}

	close(s.ready)
	s.mu.Unlock()

	base := server.RequestBaseContext(ctx)
	select {
	case <-stopCh:
		return nil
	case <-base.Done():
		_ = s.stop(context.Background(), stopCh)
		return base.Err()
	}
}

// Stop 优雅停止调度器并释放底层 *asynq.Scheduler（重启后需重新注册周期任务）。
func (s *Scheduler) Stop(ctx context.Context) error {
	return s.stop(ctx, nil)
}

func (s *Scheduler) stop(ctx context.Context, run chan struct{}) error {
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		s.mu.Lock()
		if run != nil && s.stopCh != run {
			s.mu.Unlock()
			return nil
		}
		switch s.state {
		case stateStopped:
			if s.runner == nil {
				s.mu.Unlock()
				return nil
			}
			// Registration and failed startup can both own an idle Redis pool.
			fallthrough
		case stateRunning:
			s.state = stateStopping
			stopCh := s.stopCh
			s.stopCh = nil
			runner := s.runner
			s.runner = nil
			done := make(chan struct{})
			s.stoppingDone = done
			s.mu.Unlock()

			if stopCh != nil {
				close(stopCh)
			}
			go func() {
				runner.Shutdown()
				s.mu.Lock()
				s.state = stateStopped
				s.stoppingDone = nil
				s.entries, s.failed = nil, nil
				if stopCh != nil {
					s.ready = make(chan struct{})
				}
				close(done)
				s.mu.Unlock()
			}()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateStarting:
			s.stopRequested = true
			s.cancelStartup()
			ch := s.startDone
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateStopping:
			done := s.stoppingDone
			s.mu.Unlock()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// Close 实现 io.Closer。
func (s *Scheduler) Close() error {
	return s.Stop(context.Background())
}

// Health 返回调度器当前是否健康运行。
func (s *Scheduler) Health() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == stateRunning && !s.stopRequested && len(s.failed) == 0
}

// Ready 实现 server.Readier，调度器就绪后关闭返回通道。
func (s *Scheduler) Ready() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready
}

// TaskInspector 抽象 *asynq.Inspector 的单任务查询能力，便于离线测试。
type TaskInspector interface {
	GetTaskInfo(queue, id string) (*asynq.TaskInfo, error)
}

// WaitResult 轮询任务状态直到完成、归档或 ctx 结束。
// 仅 TaskStateCompleted 代表成功。请在入队时设置 Retention，记录消失时返回 asynq.ErrTaskNotFound。
func WaitResult(
	ctx context.Context,
	inspector TaskInspector,
	queue, taskID string,
	pollInterval time.Duration,
) (*asynq.TaskInfo, error) {
	if inspector == nil {
		return nil, ErrNilInspector
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if pollInterval <= 0 {
		pollInterval = defaultWaitPollInterval
	}

	// GetTaskInfo has no context parameter. Allow at most one outstanding
	// lookup, and let it return to a buffered channel after cancellation.
	type result struct {
		info *asynq.TaskInfo
		err  error
	}
	replies := make(chan result, 1)
	lookup := func() {
		info, err := inspector.GetTaskInfo(queue, taskID)
		replies <- result{info, err}
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var last *asynq.TaskInfo
	for {
		if err := ctx.Err(); err != nil {
			return last, err
		}
		go lookup()
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case reply := <-replies:
			if err := ctx.Err(); err != nil {
				return last, err
			}
			if reply.err != nil {
				return nil, reply.err
			}
			last = reply.info
		}
		if last == nil {
			return nil, asynq.ErrTaskNotFound
		}
		switch last.State {
		case asynq.TaskStateCompleted:
			return last, nil
		case asynq.TaskStateArchived:
			return last, fmt.Errorf("%w: %s", ErrTaskArchived, last.LastErr)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-ticker.C:
		}
	}
}
