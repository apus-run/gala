package workflows

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

type Worker struct {
	store  store.WorkerStore
	defs   map[DefinitionKey]definition
	filter store.WorkerFilter
	slots  chan struct{}
	workerOptions
}

type workerOptions struct {
	env             Options
	queues          []string
	leaseTTL        time.Duration
	sweepInterval   time.Duration
	sweepBatch      int
	concurrency     int
	runMiddlewares  []RunMiddleware
	stepMiddlewares []StepMiddleware
}

// WorkerOption configures a [Worker] at construction time.
type WorkerOption interface {
	applyWorker(*workerOptions) error
}

type workerOptionFunc func(*workerOptions)

func (f workerOptionFunc) applyWorker(o *workerOptions) error {
	f(o)
	return nil
}

func WithQueues(queues ...string) WorkerOption {
	queues = slices.Clone(queues)
	return workerOptionFunc(func(o *workerOptions) { o.queues = append(o.queues, queues...) })
}

func WithLeaseTTL(ttl time.Duration) WorkerOption {
	return workerOptionFunc(func(o *workerOptions) { o.leaseTTL = ttl })
}

func WithConcurrency(n int) WorkerOption {
	return workerOptionFunc(func(o *workerOptions) { o.concurrency = n })
}

func WithSweepInterval(interval time.Duration) WorkerOption {
	return workerOptionFunc(func(o *workerOptions) { o.sweepInterval = interval })
}

func WithSweepBatchSize(n int) WorkerOption {
	return workerOptionFunc(func(o *workerOptions) { o.sweepBatch = n })
}

func WithRunMiddleware(mws ...RunMiddleware) WorkerOption {
	mws = slices.Clone(mws)
	return workerOptionFunc(func(o *workerOptions) { o.runMiddlewares = append(o.runMiddlewares, mws...) })
}

func WithStepMiddleware(mws ...StepMiddleware) WorkerOption {
	mws = slices.Clone(mws)
	return workerOptionFunc(func(o *workerOptions) { o.stepMiddlewares = append(o.stepMiddlewares, mws...) })
}

// NewWorker constructs an independent worker using a snapshot of r.
func NewWorker(s store.WorkerStore, r *Registry, opts ...WorkerOption) (*Worker, error) {
	if isNil(s) || r == nil {
		return nil, fmt.Errorf("%w: worker store and registry are required", store.ErrInvalid)
	}
	return newWorker(s, r, *DefaultOptions(), opts)
}

// NewWorker builds a worker on the client's store and inherits its shared [Option]
// settings. Overrides passed here apply only to the new worker.
// The store must implement store.WorkerStore. Register definitions in register
// or pass ref.Bind(handler) for a single definition.
func (c *Client) NewWorker(register func(*Registry) error, opts ...WorkerOption) (*Worker, error) {
	if c == nil || register == nil {
		return nil, fmt.Errorf("%w: client and worker registration function are required", store.ErrInvalid)
	}
	s, ok := c.store.(store.WorkerStore)
	if !ok {
		return nil, fmt.Errorf("%w: client store does not support worker execution", store.ErrInvalid)
	}
	var registry Registry
	if err := register(&registry); err != nil {
		return nil, err
	}
	return newWorker(s, &registry, c.env, opts)
}

func newWorker(s store.WorkerStore, r *Registry, env Options, opts []WorkerOption) (*Worker, error) {
	defs := r.snapshot()
	o := workerOptions{
		env:           env,
		leaseTTL:      30 * time.Second,
		sweepInterval: 2 * time.Second,
		sweepBatch:    100,
		concurrency:   16,
	}
	for _, opt := range opts {
		if isNil(opt) {
			continue
		}
		if err := opt.applyWorker(&o); err != nil {
			return nil, err
		}
	}
	if o.leaseTTL <= 0 || o.sweepInterval <= 0 || o.sweepBatch <= 0 || o.concurrency <= 0 {
		return nil, fmt.Errorf("%w: worker lease, sweep interval, batch and concurrency must be positive", store.ErrInvalid)
	}
	for _, queue := range o.queues {
		if strings.TrimSpace(queue) == "" {
			return nil, fmt.Errorf("%w: worker queue is empty", store.ErrInvalid)
		}
	}
	if err := o.env.Validate(); err != nil {
		return nil, err
	}
	slices.Sort(o.queues)
	keys := slices.SortedFunc(maps.Keys(defs), func(a, b DefinitionKey) int {
		if order := cmp.Compare(a.Name, b.Name); order != 0 {
			return order
		}
		return cmp.Compare(a.Version, b.Version)
	})
	return &Worker{
		store:         s,
		defs:          defs,
		workerOptions: o,
		filter:        store.WorkerFilter{Queues: slices.Compact(o.queues), Definitions: keys},
		slots:         make(chan struct{}, o.concurrency),
	}, nil
}

type AdvanceState uint8

const (
	AdvanceUnknown AdvanceState = iota
	AdvanceApplied
	AdvanceNotDue
	AdvanceHeld
	AdvanceEnded
	AdvanceUnsupported
	AdvanceLeaseLost
)

type AdvanceResult struct {
	State  AdvanceState
	Status Status
	WakeAt time.Time
}

// RegisteredDefinitions returns the versioned definitions this Worker can claim.
func (w *Worker) RegisteredDefinitions() []DefinitionKey {
	return slices.Clone(w.filter.Definitions)
}

// Advance uses the same execution budget and eligibility checks as Run.
func (w *Worker) Advance(ctx context.Context, id RunID) (AdvanceResult, error) {
	select {
	case <-ctx.Done():
		return AdvanceResult{}, ctx.Err()
	case w.slots <- struct{}{}:
	}
	defer func() { <-w.slots }()
	return w.advance(ctx, id)
}

func (w *Worker) Run(ctx context.Context) error {
	ticker := time.NewTicker(w.sweepInterval)
	defer ticker.Stop()
	var running sync.WaitGroup
	defer running.Wait()

	scan := func() {
		due, err := w.store.Due(ctx, store.DueRequest{Filter: w.filter, LogicalNow: w.env.now(), Limit: w.sweepBatch})
		if err != nil {
			if ctx.Err() == nil {
				w.env.logger.ErrorContext(ctx, "scan for due workflows", "error", err)
			}
			return
		}
		for _, run := range due {
			select {
			case <-ctx.Done():
				return
			case w.slots <- struct{}{}:
			}
			running.Go(func() {
				defer func() { <-w.slots }()
				if _, err := w.advance(ctx, run.ID); err != nil && ctx.Err() == nil {
					w.env.logger.ErrorContext(ctx, "advance due workflow", "run_id", run.ID, "error", err)
				}
			})
		}
	}

	scan()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			scan()
		}
	}
}

func (w *Worker) advance(ctx context.Context, id RunID) (AdvanceResult, error) {
	claimStarted := time.Now()
	claim, err := w.store.Claim(ctx, store.ClaimRequest{
		RunID: id, Filter: w.filter, LogicalNow: w.env.now(), TTL: w.leaseTTL,
	})
	if err != nil {
		return AdvanceResult{}, fmt.Errorf("workflows: claim %s: %w", id, err)
	}
	switch claim.State {
	case store.ClaimNotDue:
		return AdvanceResult{State: AdvanceNotDue}, nil
	case store.ClaimHeld:
		return AdvanceResult{State: AdvanceHeld}, nil
	case store.ClaimEnded:
		return AdvanceResult{State: AdvanceEnded}, nil
	case store.ClaimUnsupported:
		return AdvanceResult{State: AdvanceUnsupported}, nil
	case store.ClaimAcquired:
	default:
		return AdvanceResult{}, fmt.Errorf("workflows: invalid claim state %d for %s", claim.State, id)
	}

	def, ok := w.defs[claim.Run.Definition]
	if !ok {
		return AdvanceResult{}, fmt.Errorf("workflows: store claimed unsupported definition %s", claim.Run.Definition)
	}
	if w.env.propagator != nil {
		ctx = w.env.propagator.Inject(ctx, claim.Run.Metadata)
	}
	codec, err := w.env.decoder(claim.Run.CodecID)
	if err != nil {
		return w.finish(ctx, claim, def, nil, retryOutcome(w.env.now()), err, nil)
	}

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	interval := max(time.Nanosecond, w.leaseTTL/3)
	if time.Since(claimStarted) >= interval {
		claimStarted = time.Now()
		renewCtx, stop := context.WithTimeout(runCtx, interval)
		renewed, renewErr := w.store.Renew(renewCtx, claim.Lease, w.leaseTTL)
		stop()
		if errors.Is(renewErr, store.ErrLeaseLost) {
			return AdvanceResult{State: AdvanceLeaseLost}, nil
		}
		if renewErr != nil {
			return w.finish(ctx, claim, def, codec, retryOutcome(w.env.now()), renewErr, nil)
		}
		claim.Lease = renewed
	}
	if !time.Now().Before(claimStarted.Add(w.leaseTTL)) {
		return AdvanceResult{State: AdvanceLeaseLost}, nil
	}

	lease := &leaseHolder{lease: claim.Lease}
	stop := w.heartbeat(runCtx, cancel, lease, claimStarted, interval)
	defer stop()
	run := newRun(runCtx, w, claim, lease, codec, cancel)
	handle := chainRun(w.runMiddlewares, func(execCtx context.Context, _ RunRecord) ([]byte, error) {
		run.ctx = execCtx
		return recoverResult(func() ([]byte, error) { return def.handle(run, claim.Run.Input) })
	})
	output, handled := recoverResult(func() ([]byte, error) { return handle(runCtx, claim.Run) })
	stop()
	claim.Lease = lease.current()

	if errors.Is(context.Cause(runCtx), store.ErrLeaseLost) || errors.Is(handled, store.ErrLeaseLost) {
		return AdvanceResult{State: AdvanceLeaseLost}, nil
	}
	out, infraErr, failure := run.outcome(w.env.now(), output, handled)
	return w.finish(ctx, claim, def, codec, out, infraErr, failure)
}

func retryOutcome(now time.Time) store.Outcome {
	return store.Outcome{Kind: store.OutcomeWaiting, Now: now, WakeAt: now.Add(time.Second), RetryBackoff: true}
}

func isDeterministicFinishError(err error) bool {
	if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrReplay) {
		return true
	}
	_, tokenOwned := errors.AsType[*store.TokenOwnedError](err)
	return tokenOwned
}

func (w *Worker) finish(
	ctx context.Context,
	claim store.Claim,
	def definition,
	codec Codec,
	outcome store.Outcome,
	infraErr error,
	failure error,
) (AdvanceResult, error) {
	if ctx.Err() != nil {
		return AdvanceResult{}, errors.Join(infraErr, ctx.Err())
	}
	saved, err := w.store.Finish(ctx, claim.Lease, outcome)
	if errors.Is(err, store.ErrLeaseLost) {
		return AdvanceResult{State: AdvanceLeaseLost}, nil
	}
	if err != nil && outcome.Kind == store.OutcomeContinued && isDeterministicFinishError(err) {
		failure = err
		outcome = store.Outcome{Kind: store.OutcomeFailed, Now: outcome.Now, Error: err.Error()}
		saved, err = w.store.Finish(ctx, claim.Lease, outcome)
		if errors.Is(err, store.ErrLeaseLost) {
			return AdvanceResult{State: AdvanceLeaseLost}, nil
		}
	}
	if err != nil {
		return AdvanceResult{}, fmt.Errorf("workflows: finish %s: %w", claim.Run.ID, errors.Join(infraErr, err))
	}

	result := AdvanceResult{State: AdvanceApplied, Status: saved.Status}
	if saved.Wakeup != nil {
		result.WakeAt = saved.Wakeup.WakeAt
		w.env.wake(ctx, w.store, *saved.Wakeup)
	}
	if saved.Status == StatusFailed && def.onFailed != nil {
		afterCommit(ctx, w.store, func(ctx context.Context) {
			_, hookErr := recoverResult(func() (struct{}, error) {
				return struct{}{}, def.onFailed(ctx, codec, claim.Run.Input, failure)
			})
			if hookErr != nil {
				w.env.logger.ErrorContext(ctx, "workflow failed callback", "run_id", claim.Run.ID, "error", hookErr)
			}
		})
	}
	return result, infraErr
}

type leaseHolder struct {
	mu    sync.RWMutex
	lease store.Lease
}

func (h *leaseHolder) current() store.Lease {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lease
}

func (h *leaseHolder) update(lease store.Lease) {
	h.mu.Lock()
	h.lease = lease
	h.mu.Unlock()
}

func (w *Worker) heartbeat(
	ctx context.Context,
	lose context.CancelCauseFunc,
	holder *leaseHolder,
	started time.Time,
	interval time.Duration,
) func() {
	heartbeatCtx, stop := context.WithCancel(ctx)
	initialExpiry := started.Add(w.leaseTTL)
	extensions := make(chan time.Time)
	var running sync.WaitGroup
	running.Go(func() {
		// Keep the execution deadline independent of the renewal driver's I/O.
		expires := initialExpiry
		timer := time.NewTimer(time.Until(expires))
		defer timer.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-timer.C:
				lose(store.ErrLeaseLost)
				return
			case next := <-extensions:
				if !time.Now().Before(expires) {
					lose(store.ErrLeaseLost)
					return
				}
				expires = next
				timer.Reset(time.Until(expires))
			}
		}
	})
	running.Go(func() {
		lease := holder.current()
		timer := time.NewTimer(time.Until(started.Add(interval)))
		defer timer.Stop()
		expires := initialExpiry
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-timer.C:
			}
			attempt := time.Now()
			if !attempt.Before(expires) {
				lose(store.ErrLeaseLost)
				return
			}
			renewCtx, cancel := context.WithDeadline(heartbeatCtx, minTime(expires, attempt.Add(interval)))
			renewed, err := w.store.Renew(renewCtx, lease, w.leaseTTL)
			cancel()
			if heartbeatCtx.Err() != nil {
				return
			}
			switch {
			case err == nil:
				lease = renewed
				holder.update(renewed)
				expires = attempt.Add(w.leaseTTL)
				select {
				case extensions <- expires:
				case <-heartbeatCtx.Done():
					return
				}
			case errors.Is(err, store.ErrLeaseLost):
				lose(store.ErrLeaseLost)
				return
			default:
				w.env.logger.WarnContext(ctx, "workflow lease renewal failed", "run_id", lease.RunID, "error", err)
			}
			timer.Reset(time.Until(minTime(expires, attempt.Add(interval))))
		}
	})
	return sync.OnceFunc(func() {
		stop()
		running.Wait()
	})
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func recoverResult[T any](fn func() (T, error)) (value T, err error) {
	defer func() {
		if panicValue := recover(); panicValue != nil {
			err = fmt.Errorf("workflows: panic: %v", panicValue)
		}
	}()
	return fn()
}
