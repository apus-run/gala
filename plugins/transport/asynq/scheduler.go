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
	Start() error
	Shutdown()
	Register(cronspec string, task *asynq.Task, opts ...asynq.Option) (string, error)
	Unregister(entryID string) error
}

type schedulerFactory func(asynq.RedisConnOpt, *asynq.SchedulerOpts) schedulerRunner

func defaultSchedulerFactory(opt asynq.RedisConnOpt, opts *asynq.SchedulerOpts) schedulerRunner {
	return asynq.NewScheduler(opt, opts)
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
	healthy       bool
	runner        schedulerRunner
	stopCh        chan struct{}
	startDone     chan struct{}
	stoppingDone  chan struct{}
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
	s.runner = s.factory(s.opts.redisConnOpt, s.opts.schedulerOpts)
	return s.runner, nil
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
	if s.state == stateStopping {
		s.mu.Unlock()
		return "", ErrServerStopping
	}
	runner, err := s.ensureRunnerLocked()
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	return runner.Register(cronspec, task, opts...)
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
	runner := s.runner
	s.mu.Unlock()
	if runner == nil {
		return nil
	}
	return runner.Unregister(entryID)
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
	s.mu.Unlock()

	err = runner.Start()

	s.mu.Lock()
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
		return s.Stop(context.Background())
	}

	s.healthy = true
	close(s.ready)
	s.mu.Unlock()

	base := server.RequestBaseContext(ctx)
	select {
	case <-stopCh:
		return nil
	case <-base.Done():
		_ = s.Stop(context.Background())
		return base.Err()
	}
}

// Stop 优雅停止调度器并释放底层 *asynq.Scheduler（重启后需重新注册周期任务）。
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		s.mu.Lock()
		switch s.state {
		case stateStopped:
			s.mu.Unlock()
			return nil

		case stateStarting:
			s.stopRequested = true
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

		case stateRunning:
			s.state = stateStopping
			s.healthy = false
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
				s.ready = make(chan struct{})
				s.mu.Unlock()
				close(done)
			}()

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
	return s.healthy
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
// 默认 Retention=0 下任务完成后会从 Redis 删除，此时返回 (nil, nil)；
// 若需读取 info.Result，请在入队时配置 asynq.Retention(...)。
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

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		info, err := inspector.GetTaskInfo(queue, taskID)
		if err != nil {
			if errors.Is(err, asynq.ErrTaskNotFound) {
				return nil, nil
			}
			return nil, err
		}
		if info == nil {
			return nil, nil
		}

		switch info.State {
		case asynq.TaskStateCompleted:
			return info, nil
		case asynq.TaskStateArchived:
			return info, fmt.Errorf("%w: %s", ErrTaskArchived, info.LastErr)
		}

		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-ticker.C:
		}
	}
}
