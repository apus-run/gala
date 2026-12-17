package webhooks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/apus-run/gala/components/retry/strategy"
	"github.com/apus-run/gala/pkg/lang/value"
	"github.com/apus-run/gala/pkg/safego"
	"github.com/apus-run/gala/pkg/scope"
)

// ErrRunning means another invocation already owns this engine's worker slots.
var ErrRunning = errors.New("webhooks: engine already running")

// EngineConfig controls one scheduler. Zero values select bounded defaults.
// OnError receives background store/provider errors and must be concurrency-safe.
type EngineConfig struct {
	Concurrency    int
	PollInterval   time.Duration
	ClaimTimeout   time.Duration // One store call, default 10s.
	PushTimeout    time.Duration // One best-effort hint, default 1s.
	Lease          time.Duration
	AttemptTimeout time.Duration
	SettleTimeout  time.Duration
	Backoff        Backoff
	RetryJitter    bool // Add up to 20% to the local backoff before applying Retry-After and MaxDelay.
	MaxDelay       time.Duration
	Provider       Provider
	OnError        func(error)
	// OnNotice runs synchronously after a committed terminal failure. It
	// must be concurrency-safe, return promptly and honor its context.
	OnNotice func(context.Context, Notice)
}

type hint struct {
	id string
	at time.Time
}

// Engine shares one concurrency budget between polls and optional hints.
// Run and RunOnce return only after their workers have exited.
type Engine struct {
	store    Store
	sender   Sender
	cfg      EngineConfig
	life     lifecycle
	wake     chan struct{}
	hints    chan string
	outgoing chan hint
}

func (c *EngineConfig) defaults() error {
	c.Concurrency = cmp.Or(c.Concurrency, 10)
	c.PollInterval = cmp.Or(c.PollInterval, time.Second)
	c.ClaimTimeout = cmp.Or(c.ClaimTimeout, 10*time.Second)
	c.PushTimeout = cmp.Or(c.PushTimeout, time.Second)
	c.Lease = cmp.Or(c.Lease, 30*time.Second)
	c.AttemptTimeout = cmp.Or(c.AttemptTimeout, 10*time.Second)
	c.SettleTimeout = cmp.Or(c.SettleTimeout, 3*time.Second)
	c.MaxDelay = cmp.Or(c.MaxDelay, time.Hour)
	if c.Concurrency < 1 || c.PollInterval < 0 || c.ClaimTimeout < 0 || c.PushTimeout < 0 ||
		c.Lease < 0 || c.AttemptTimeout < 0 ||
		c.SettleTimeout < 0 || c.MaxDelay < 0 || c.Lease-c.SettleTimeout <= c.AttemptTimeout {
		return errors.New("webhooks: invalid limits or insufficient lease for attempt and settlement")
	}
	if c.Backoff == nil {
		c.Backoff = strategy.NewExponentialBackoffRetryStrategy(time.Second, c.MaxDelay, defaultRetries)
	} else {
		var err error
		c.Backoff, err = snapshotBackoff(c.Backoff)
		if err != nil {
			return err
		}
	}
	if c.RetryJitter {
		c.Backoff = jitterBackoff{c.Backoff}
	}
	return nil
}

// NewEngine registers the provider before consumption starts. The provider
// owner controls its lifecycle. Construction starts no goroutines.
func NewEngine(store Store, sender Sender, cfg EngineConfig) (*Engine, error) {
	if value.IsNil(store) || value.IsNil(sender) || cfg.Provider != nil && value.IsNil(cfg.Provider) ||
		cfg.Backoff != nil && value.IsNil(cfg.Backoff) {
		return nil, errors.New("webhooks: nil engine dependency")
	}
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	e := &Engine{store: store, sender: sender, cfg: cfg, wake: make(chan struct{}, 1)}
	e.life.ready = make(chan struct{})
	if cfg.Provider != nil {
		const capacity = 256
		e.hints = make(chan string, capacity)
		e.outgoing = make(chan hint, capacity)
		if err := cfg.Provider.Subscribe(e.receive); err != nil {
			return nil, err
		}
		if n, ok := store.(PublishNotifier); ok {
			n.OnPublish(e.publishHints)
		}
	}
	return e, nil
}

func (e *Engine) publishHints(ids []string) {
	// A large fan-out must not tie up the publisher after commit.
	for _, id := range ids[:min(len(ids), cap(e.outgoing))] {
		if !e.offer(id, time.Time{}) {
			break
		}
	}
}

func (e *Engine) receive(ctx context.Context, id string) {
	if id == "" || ctx.Err() != nil || !e.life.receiving.Load() {
		return
	}
	select {
	case e.hints <- id:
	default:
	}
}

// Only the scheduling loop consumes hints. Drain at most the already queued
// burst without waiting, leaving distinct IDs beyond the current slot budget.
func (e *Engine) hintBatch(first string, free int) []string {
	queued := len(e.hints)
	if queued == 0 || free == 1 {
		return []string{first}
	}
	ids := make([]string, 1, min(free, queued+1))
	ids[0] = first
	seen := map[string]bool{first: true}
	for range queued {
		id := <-e.hints
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
			if len(ids) == free {
				break
			}
		}
	}
	return ids
}

func (e *Engine) offer(id string, at time.Time) bool {
	select {
	case e.outgoing <- hint{id, at}:
		return true
	default:
		return false
	}
}

func (e *Engine) report(err error) {
	if e.cfg.OnError != nil {
		if safego.Run(func() { e.cfg.OnError(err) }) != nil {
			slog.Error("webhooks: error callback panic")
		}
		return
	}
	slog.Error("webhooks: background operation failed", "error", err)
}

func (e *Engine) forward(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case h := <-e.outgoing:
			push, cancel := context.WithTimeout(ctx, e.cfg.PushTimeout)
			var err error
			if safego.Run(func() { err = e.cfg.Provider.Push(push, h.id, h.at) }) != nil {
				err = errors.New("provider panic")
			}
			cancel()
			if err != nil && ctx.Err() == nil {
				e.report(fmt.Errorf("webhooks: push: %w", err))
			}
		}
	}
}

// RunOnce dispatches one bounded polling batch. Suitable for gala.Tick.Run.
// A provider's continuous wake-up path is consumed by Run or Start.
func (e *Engine) RunOnce(ctx context.Context) (err error) {
	r, err := e.begin(ctx, false)
	if err != nil {
		return err
	}
	defer r.finish(&err)
	err = r.dispatch(nil)
	for range cap(r.results) - r.free {
		if workerErr := <-r.results; workerErr != nil {
			err = errors.Join(err, workerErr)
		}
	}
	return errors.Join(err, r.poll.Err())
}

// Run polls immediately, fills free slots after completions and sweeps lost
// hints periodically. Cancel ctx to stop dispatch and wait for workers.
func (e *Engine) Run(ctx context.Context) (err error) {
	r, err := e.begin(ctx, false)
	if err != nil {
		return err
	}
	defer r.finish(&err)
	if err := r.loop(); err != nil {
		return err
	}
	return r.poll.Err()
}

func (r *engineRun) loop() error {
	e := r.engine
	if e.cfg.Provider != nil {
		e.life.receiving.Store(true)
		r.workers.Go(func() { e.forward(r.poll) })
	}
	ticker := time.NewTicker(e.cfg.PollInterval)
	defer ticker.Stop()

	var ids []string
	dispatch := true
	for {
		if dispatch {
			err := r.dispatch(ids)
			e.life.healthy.Store(err == nil)
			e.life.readyOnce.Do(func() { close(e.life.ready) })
			// Retrying with the same transaction context can never succeed.
			if errors.Is(err, ErrInTransaction) {
				return err
			}
			if err != nil && r.poll.Err() == nil {
				e.report(err)
			}
		}
		// Disable all new input while the worker pool is full.
		var polls <-chan time.Time
		var hints <-chan string
		var wake <-chan struct{}
		if r.free > 0 {
			polls, hints, wake = ticker.C, e.hints, e.wake
		}
		dispatch, ids = true, nil
		select {
		case <-r.poll.Done():
			return nil
		case <-wake:
		case <-polls:
		case id := <-hints:
			ids = e.hintBatch(id, r.free)
		case err := <-r.results:
			dispatch = r.collect(err)
		}
	}
}

// Collect the completed batch and refill once. A batch consisting only of
// failures waits for the next wake-up instead of retrying in a tight loop.
func (r *engineRun) collect(err error) bool {
	refill := false
	for {
		r.free++
		if err == nil {
			refill = true
		} else {
			r.workerError(err)
		}
		select {
		case err = <-r.results:
		default:
			return refill
		}
	}
}

// Poll cancellation stops admission, not error reporting. Preserve joined
// errors (for example cancellation plus a failed lease release).
func (r *engineRun) workerError(err error) {
	if r.poll.Err() != nil {
		if err == r.work.Err() {
			return
		}
		r.drainErr = errors.Join(r.drainErr, err)
	}
	r.engine.report(err)
}

// Both polling and hints reserve only the slots immediately available.
func (r *engineRun) dispatch(ids []string) error {
	if err := r.poll.Err(); err != nil {
		return err
	}
	e := r.engine
	req := ClaimRequest{Limit: r.free, Lease: e.cfg.Lease, DeliveryIDs: ids}
	claim, cancel := context.WithTimeout(r.poll, e.cfg.ClaimTimeout)
	got, err := e.store.ClaimDue(claim, req)
	cancel()
	if err != nil {
		return err
	}
	if len(got) > r.free {
		return errors.New("webhooks: store exceeded claim limit")
	}
	r.free -= len(got)
	work := r.work
	if r.poll.Err() != nil {
		work = r.poll // Release a claim that returned after shutdown.
	}
	for _, d := range got {
		r.workers.Go(func() { r.results <- e.deliver(scope.New(work), d) })
	}
	return nil
}

func (e *Engine) deliver(ctx context.Context, d *Delivery) error {
	if d == nil {
		return errors.New("webhooks: nil delivery")
	}
	if ctx.Err() != nil {
		return e.release(ctx, d)
	}
	if !d.CanStart(time.Now(), e.cfg.AttemptTimeout+e.cfg.SettleTimeout) {
		return errors.Join(ErrLeaseLost, e.release(ctx, d))
	}
	send, cancel := context.WithTimeout(ctx, e.cfg.AttemptTimeout)
	a := e.send(send, d)
	cancel()
	if a.StatusCode == 0 && ctx.Err() != nil {
		return e.release(ctx, d)
	}
	if a.Failure == FailureCanceled {
		// Only the sender knows whether an expired attempt reached the network.
		return errors.Join(context.Canceled, e.release(ctx, d))
	}
	out := e.decide(d.Attempts, a)
	deadline := time.Now().Add(e.cfg.SettleTimeout)
	if d.LeaseUntil.Before(deadline) {
		deadline = d.LeaseUntil
	}
	// A response may arrive just as shutdown cancels the sender. Starting
	// Complete with an already canceled context would lose a known receipt.
	// As with Release, allow bounded cleanup, never past the lease deadline.
	if a.StatusCode != 0 && ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	write, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	if err := e.store.Complete(write, d, a, out); err != nil {
		if errors.Is(err, ErrInvalidOutcome) {
			return errors.Join(err, e.release(ctx, d))
		}
		return err
	}
	if out.Action == Retry && e.cfg.Provider != nil {
		e.offer(d.ID, time.Now().Add(max(out.Delay, out.ThrottleFor)))
	}
	e.notify(write, d, out.Action)
	return nil
}

func (e *Engine) send(ctx context.Context, d *Delivery) (a Attempt) {
	defer func() {
		if recover() != nil {
			a = Attempt{Failure: FailureInternal, Error: "sender panic"}
		}
	}()
	return e.sender.Send(ctx, d)
}

func (e *Engine) release(ctx context.Context, d *Delivery) error {
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), e.cfg.SettleTimeout)
	defer stop()
	return e.store.Release(cleanup, d, 0)
}
