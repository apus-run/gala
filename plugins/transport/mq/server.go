// Package mq adapts components/mq.Consumer instances to the Gala transport
// server contracts | mq 包将 components/mq.Consumer 适配为 Gala 传输服务器契约.
//
// # Notes | 说明
//
// Server manages one or more mq.Consumer subscriptions behind a four-state
// lifecycle machine (stopped / starting / running / stopping). Subscriptions
// registered before Start are buffered and launched together during Start
// (with reverse-order rollback on failure or cancellation); runtime
// subscriptions execute outside the lock and re-check state/generation on
// return to self-clean against concurrent Stop calls or replace stale
// consumers without leaks. Start blocks until Stop or Close is invoked,
// matching gala.Service's transport server contract.
// Server 通过四态状态机（stopped / starting / running / stopping）统一托管一个或
// 多个 mq.Consumer 订阅。Start 前注册的订阅会先缓冲并在 Start 期间统一拉起（失败
// 或取消时逆序回滚）；运行期订阅在锁外创建并启动，回锁复查状态与代际，遭遇并发
// Stop 时立即自清理，同键替换时释放旧消费者。Start 就绪后阻塞直到 Stop 或 Close
// 被调用，与 gala.Service 的传输服务契约完全一致。
//
// # Example | 示例
//
//	srv := galamq.NewServer(galamq.WithFactory(factory))
//	_ = galamq.RegisterSubscriber[OrderCreated](srv, cfg, handleOrder)
//	app := gala.New(gala.WithServers(srv))
//	_ = app.Run()
package mq

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/apus-run/gala/components/mq"
	"github.com/apus-run/gala/server"
)

var (
	_ server.Server  = (*Server)(nil)
	_ server.Readier = (*Server)(nil)
	_ io.Closer      = (*Server)(nil)
)

// Sentinel errors returned by the MQ transport server.
// MQ 传输服务器返回的哨兵错误。
var (
	ErrNilServer         = errors.New("mq transport: server is nil")
	ErrMissingFactory    = errors.New("mq transport: consumer factory is required")
	ErrNilConsumer       = errors.New("mq transport: consumer is nil")
	ErrNilHandler        = errors.New("mq transport: handler is nil")
	ErrEmptySubscription = errors.New("mq transport: subscription key is empty")
	ErrNilCodec          = errors.New("mq transport: codec is nil")
	ErrNilMessage        = errors.New("mq transport: message is nil")
	ErrServerStopping    = errors.New("mq transport: server is stopping")
)

type lifecycleState uint8

const (
	stateStopped lifecycleState = iota
	stateStarting
	stateRunning
	stateStopping
)

type subSpec struct {
	key      string
	seq      uint64
	cfg      mq.ConsumerConfig
	prebuilt mq.Consumer
	handler  mq.ConsumerHandler
}

type activeSub struct {
	consumer mq.Consumer
	spec     subSpec
}

// Server adapts components/mq consumers to Gala's server.Server lifecycle.
// Server 将 components/mq 消费者适配为 Gala 的 server.Server 生命周期。
type Server struct {
	opts       *ServerOptions
	headerKeys []server.HeaderKey

	mu            sync.Mutex
	state         lifecycleState
	gen           uint64
	nextSeq       uint64
	stopRequested bool

	readyCh      chan struct{}
	stopCh       chan struct{}
	startingDone chan struct{}
	stoppingDone chan struct{}
	lastStopErr  error

	healthy atomic.Bool

	pending map[string]subSpec
	order   []string // registration order of pending and active subscriptions
	active  map[string]activeSub
	keySeq  map[string]uint64 // latest registration/unsubscription seq per key
}

// NewServer constructs an MQ transport server from the supplied options.
// NewServer 根据传入选项构造 MQ 传输服务器。
func NewServer(opts ...ServerOption) *Server {
	o := NewOptions(opts...)
	return &Server{
		opts:       o,
		headerKeys: server.CompileHeaderKeys(o.metadataHeaders, nil),
		state:      stateStopped,
		readyCh:    make(chan struct{}),
		pending:    make(map[string]subSpec),
		active:     make(map[string]activeSub),
		keySeq:     make(map[string]uint64),
	}
}

// RegisterHandler registers a raw mq.ConsumerHandler backed by the configured
// mq.Factory / ConsumerBuilder.
// RegisterHandler 使用配置的 mq.Factory / ConsumerBuilder 注册原始 mq.ConsumerHandler。
func (s *Server) RegisterHandler(cfg mq.ConsumerConfig, handler mq.ConsumerHandler, opts ...SubOption) error {
	return s.registerHandler(cfg, handler, applySubOptions(opts...))
}

func (s *Server) registerHandler(cfg mq.ConsumerConfig, handler mq.ConsumerHandler, subOpts subOptions) error {
	if s == nil {
		return ErrNilServer
	}
	if handler == nil {
		return ErrNilHandler
	}
	if s.opts.builder == nil {
		return ErrMissingFactory
	}

	merged := mergeConsumerConfig(s.opts.defaultCfg, cfg)
	key := deriveSubKey(subOpts.key, merged.Topic, merged.ConsumerGroup)
	if key == "" {
		return ErrEmptySubscription
	}

	return s.register(subSpec{
		key:     key,
		cfg:     merged,
		handler: s.wrapHandler(handler, subOpts.middlewares),
	})
}

// RegisterConsumer registers a pre-built mq.Consumer directly under key for a
// single start attempt. Use RegisterHandler to build a fresh consumer on restart.
// RegisterConsumer 在 key 下托管一个只尝试启动一次的预构建消费者。可使用
// RegisterHandler 在每次启动时创建新的消费者。
func (s *Server) RegisterConsumer(key string, consumer mq.Consumer, handler mq.ConsumerHandler, opts ...SubOption) error {
	return s.registerConsumer(key, consumer, handler, applySubOptions(opts...))
}

func (s *Server) registerConsumer(key string, consumer mq.Consumer, handler mq.ConsumerHandler, subOpts subOptions) error {
	if s == nil {
		return ErrNilServer
	}
	if key == "" {
		return ErrEmptySubscription
	}
	if consumer == nil {
		return ErrNilConsumer
	}
	if handler == nil {
		return ErrNilHandler
	}

	return s.register(subSpec{
		key:      key,
		prebuilt: consumer,
		handler:  s.wrapHandler(handler, subOpts.middlewares),
	})
}

// Unsubscribe removes a subscription by key. When stopped, it removes the
// buffered spec; when running, it detaches and closes the active consumer
// outside the lock.
// Unsubscribe 按 key 退订：未启动时移除缓冲配置，运行期摘除并在锁外关闭活跃消费者。
func (s *Server) Unsubscribe(key string) error {
	if s == nil {
		return ErrNilServer
	}
	if key == "" {
		return ErrEmptySubscription
	}

	s.mu.Lock()
	s.nextSeq++
	s.keySeq[key] = s.nextSeq
	delete(s.pending, key)
	s.order = slices.DeleteFunc(s.order, func(k string) bool { return k == key })
	act, hasActive := s.active[key]
	if hasActive {
		delete(s.active, key)
	}
	s.mu.Unlock()

	if hasActive {
		return act.consumer.Close()
	}
	return nil
}

// Start launches all buffered subscriptions, signals Ready, and blocks until
// Stop or Close is called, or ctx is canceled. Concurrent or repeated Start
// calls while starting or running are idempotent no-ops returning nil.
// Start 拉起所有缓冲订阅、发出 Ready 信号并阻塞直到 Stop、Close 被调用或 ctx 取消；
// 启动中或运行中的重复 Start 幂等返回 nil。
func (s *Server) Start(ctx context.Context) error {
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

	s.state = stateStarting
	s.gen++
	s.stopRequested = false
	startingDone := make(chan struct{})
	stopCh := make(chan struct{})
	s.startingDone = startingDone
	s.stopCh = stopCh
	s.mu.Unlock()

	started := make([]activeSub, 0)
	startedSeq := make(map[string]uint64)

	rollback := func(cause error) error {
		errs := []error{cause}
		for i := len(started) - 1; i >= 0; i-- {
			if err := started[i].consumer.Close(); err != nil {
				errs = append(errs, err)
			}
		}

		s.mu.Lock()
		for _, sub := range started {
			s.removeAttemptedPrebuiltLocked(sub.spec)
		}
		s.keepPendingOrderLocked()
		s.state = stateStopped
		s.stopRequested = false
		s.startingDone = nil
		s.stopCh = nil
		close(startingDone)
		s.mu.Unlock()

		return errors.Join(errs...)
	}

	for {
		s.mu.Lock()
		if s.stopRequested {
			s.mu.Unlock()
			return rollback(nil)
		}
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return rollback(err)
		}

		// A subscription may have changed while its consumer, or a later one,
		// was starting outside the lock. Close stale consumers before Ready.
		stale := slices.IndexFunc(started, func(sub activeSub) bool {
			return s.pending[sub.spec.key].seq != sub.spec.seq
		})
		if stale >= 0 {
			sub := started[stale]
			started = slices.Delete(started, stale, stale+1)
			delete(startedSeq, sub.spec.key)
			s.mu.Unlock()
			if err := sub.consumer.Close(); err != nil {
				return rollback(err)
			}
			continue
		}

		var (
			next  subSpec
			found bool
		)
		for _, k := range s.order {
			spec := s.pending[k]
			if prevSeq, already := startedSeq[k]; already && prevSeq == spec.seq {
				continue
			}
			next = spec
			found = true
			break
		}

		if !found {
			for _, sub := range started {
				s.active[sub.spec.key] = sub
				s.removeAttemptedPrebuiltLocked(sub.spec)
			}
			s.state = stateRunning
			s.healthy.Store(true)
			s.startingDone = nil
			close(startingDone)
			close(s.readyCh)
			s.mu.Unlock()

			select {
			case <-stopCh:
				return nil
			case <-ctx.Done():
				_ = s.Stop(context.Background())
				return ctx.Err()
			}
		}
		s.mu.Unlock()

		consumer, err := s.startConsumer(next)
		if err != nil {
			s.mu.Lock()
			s.removeAttemptedPrebuiltLocked(next)
			s.mu.Unlock()
			return rollback(err)
		}

		started = append(started, activeSub{consumer: consumer, spec: next})
		startedSeq[next.key] = next.seq
	}
}

func (s *Server) removeAttemptedPrebuiltLocked(spec subSpec) {
	if spec.prebuilt != nil && s.pending[spec.key].seq == spec.seq {
		delete(s.pending, spec.key)
	}
}

func (s *Server) keepPendingOrderLocked() {
	s.order = slices.DeleteFunc(s.order, func(key string) bool {
		_, pending := s.pending[key]
		return !pending
	})
}

// Stop gracefully closes all active consumers in reverse registration order
// and wakes up a blocked Start call. Concurrent or repeated Stop calls are
// idempotent and race-safe.
// Stop 按注册逆序优雅关闭所有活跃消费者并唤醒阻塞中的 Start；并发或重复 Stop 幂等且竞态安全。
func (s *Server) Stop(ctx context.Context) error {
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
			waitCh := s.startingDone
			s.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateStopping:
			waitCh := s.stoppingDone
			s.mu.Unlock()
			select {
			case <-waitCh:
				s.mu.Lock()
				err := s.lastStopErr
				s.mu.Unlock()
				return err
			case <-ctx.Done():
				return ctx.Err()
			}

		case stateRunning:
			s.state = stateStopping
			s.healthy.Store(false)
			stopCh := s.stopCh
			s.stopCh = nil
			stoppingDone := make(chan struct{})
			s.stoppingDone = stoppingDone
			toClose := s.snapshotActiveReverseLocked()
			s.active = make(map[string]activeSub)
			s.keepPendingOrderLocked()
			s.mu.Unlock()

			if stopCh != nil {
				close(stopCh)
			}

			go func() {
				var errs []error
				for _, c := range toClose {
					if err := c.Close(); err != nil {
						errs = append(errs, err)
					}
				}
				stopErr := errors.Join(errs...)

				s.mu.Lock()
				s.lastStopErr = stopErr
				s.state = stateStopped
				s.stoppingDone = nil
				s.readyCh = make(chan struct{})
				close(stoppingDone)
				s.mu.Unlock()
			}()

			select {
			case <-stoppingDone:
				s.mu.Lock()
				err := s.lastStopErr
				s.mu.Unlock()
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// Close releases all active consumers immediately.
// Close 释放所有活跃消费者。
func (s *Server) Close() error {
	return s.Stop(context.Background())
}

// Ready returns a channel closed once Start finishes launching initial
// subscriptions and transitions to running.
// Ready 返回在 Start 完成初始订阅拉起并进入运行态时关闭的通道。
func (s *Server) Ready() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyCh
}

// Health reports whether the server is actively running.
// Health 报告服务器是否处于运行态。
func (s *Server) Health() bool {
	return s.healthy.Load()
}

func (s *Server) register(spec subSpec) error {
	s.mu.Lock()
	switch s.state {
	default:
		s.mu.Unlock()
		return ErrServerStopping

	case stateStopped, stateStarting:
		s.nextSeq++
		spec.seq = s.nextSeq
		if _, exists := s.pending[spec.key]; !exists {
			s.order = append(s.order, spec.key)
		}
		s.pending[spec.key] = spec
		s.mu.Unlock()
		return nil

	case stateRunning:
		gen := s.gen
		s.nextSeq++
		regSeq := s.nextSeq
		s.keySeq[spec.key] = regSeq
		s.mu.Unlock()
		return s.activateRuntime(spec, gen, regSeq)
	}
}

func (s *Server) activateRuntime(spec subSpec, gen, regSeq uint64) error {
	consumer, err := s.startConsumer(spec)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.state != stateRunning || s.gen != gen {
		s.mu.Unlock()
		_ = consumer.Close()
		return ErrServerStopping
	}
	if s.keySeq[spec.key] != regSeq {
		s.mu.Unlock()
		_ = consumer.Close()
		return nil
	}

	spec.seq = regSeq
	old, hadOld := s.active[spec.key]
	s.active[spec.key] = activeSub{consumer: consumer, spec: spec}
	if _, exists := s.pending[spec.key]; !exists && !slices.Contains(s.order, spec.key) {
		s.order = append(s.order, spec.key)
	}
	if spec.prebuilt == nil {
		s.pending[spec.key] = spec
	}
	s.mu.Unlock()

	if hadOld {
		_ = old.consumer.Close()
	}
	return nil
}

func (s *Server) startConsumer(spec subSpec) (mq.Consumer, error) {
	consumer := spec.prebuilt
	if consumer == nil {
		var err error
		consumer, err = s.opts.builder(spec.cfg)
		if err != nil {
			return nil, err
		}
		if consumer == nil {
			return nil, ErrNilConsumer
		}
	}

	consumer.RegisterHandler(spec.handler)
	if err := consumer.Start(); err != nil {
		closeErr := consumer.Close()
		return nil, errors.Join(err, closeErr)
	}
	return consumer, nil
}

func (s *Server) snapshotActiveReverseLocked() []mq.Consumer {
	if len(s.active) == 0 {
		return nil
	}
	out := make([]mq.Consumer, 0, len(s.active))
	for i := len(s.order) - 1; i >= 0; i-- {
		if sub, ok := s.active[s.order[i]]; ok {
			out = append(out, sub.consumer)
		}
	}
	return out
}
