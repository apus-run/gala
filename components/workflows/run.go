package workflows

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/replay"
	"github.com/apus-run/gala/components/workflows/store"
)

// Run exposes durable operations in the current replay scope.
type Run struct {
	*runBranch
	path string
}

// Named scopes share their branch's suspension. Parallel creates a branch per handler.
type runBranch struct {
	state     *runState
	ctx       context.Context
	ancestry  *replay.ParallelBranch
	mu        sync.Mutex
	suspended bool
	wakeAt    time.Time
}

type runState struct {
	ctx    context.Context
	worker *Worker
	claim  store.Claim
	lease  *leaseHolder
	codec  Codec
	cancel context.CancelCauseFunc
	log    *replay.Journal

	mu      sync.Mutex
	fault   error
	storage error
	next    *store.CreateRequest

	attrsMu sync.Mutex
	attrs   map[string]string
}

func newRun(ctx context.Context, w *Worker, claim store.Claim, lease *leaseHolder, codec Codec, cancel context.CancelCauseFunc) *Run {
	state := &runState{
		ctx: ctx, worker: w, claim: claim, lease: lease, codec: codec, cancel: cancel,
		log: replay.New(claim.Entries), attrs: maps.Clone(claim.Run.Attributes),
	}
	return &Run{runBranch: &runBranch{state: state, ctx: ctx}}
}

func (r *Run) lease() store.Lease { return r.state.lease.current() }

func (r *Run) Context() context.Context { return r.ctx }
func (r *Run) ID() RunID                { return r.state.claim.Run.ID }
func (r *Run) now() time.Time           { return r.state.worker.env.now() }

// CreatedAt returns the persisted creation time of this run in UTC, including on replay.
func (r *Run) CreatedAt() time.Time { return r.state.claim.Run.CreatedAt.UTC() }

// Scope qualifies durable operation IDs within this branch. Use a stable name
// for each invocation of a reusable workflow function. An empty name returns r.
func (r *Run) Scope(name string) *Run {
	if name == "" {
		return r
	}
	return &Run{runBranch: r.runBranch, path: replay.Child(r.path, "scope", name)}
}

func (r *Run) currentError() error {
	if err := context.Cause(r.state.ctx); err != nil {
		return err
	}
	if err := context.Cause(r.ctx); err != nil {
		return err
	}
	r.state.mu.Lock()
	fault, storage := r.state.fault, r.state.storage
	r.state.mu.Unlock()
	if fault != nil {
		return fault
	}
	if storage != nil {
		return storage
	}
	if paused, _ := r.suspension(); paused {
		return errSuspended
	}
	return nil
}

func (r *Run) reach(key store.OperationKey) (store.Entry, bool, error) {
	if err := r.currentError(); err != nil {
		return store.Entry{}, false, err
	}
	entry, found, err := r.state.log.Reach(key)
	if err != nil {
		r.replayError(err)
	}
	return entry, found, err
}

func (r *Run) key(kind store.OperationKind, id string) store.OperationKey {
	return store.OperationKey{Path: r.path, Kind: kind, ID: id}
}

func (r *Run) replayError(err error) error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.fault == nil {
		r.state.fault = err
	}
	return err
}

func (r *Run) storeError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, store.ErrLeaseLost):
		r.state.cancel(store.ErrLeaseLost)
	case errors.Is(err, store.ErrReplay):
		return r.replayError(err)
	case errors.Is(err, store.ErrInvalid):
		return r.replayError(err)
	default:
		if _, conflict := errors.AsType[*store.TokenOwnedError](err); conflict {
			return r.replayError(err)
		}
		return r.retryAdvance(err)
	}
	return err
}

func (r *Run) retryAdvance(err error) error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.storage == nil {
		r.state.storage = err
	}
	return err
}

func (r *Run) codecError(err error, replay bool) error {
	switch {
	case errors.Is(err, store.ErrLeaseLost):
		return r.storeError(err)
	case isRetryableCodecError(err):
		return r.retryAdvance(err)
	case replay:
		return r.replayError(fmt.Errorf("%w: %w", store.ErrReplay, err))
	default:
		return err
	}
}

func (r *Run) record(entry store.Entry) error {
	return r.storeError(r.state.worker.store.Record(r.ctx, r.lease(), entry))
}

func (r *runBranch) suspension() (bool, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.suspended, r.wakeAt
}

func (r *runBranch) suspend(at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspended = true
	if !at.IsZero() && (r.wakeAt.IsZero() || at.Before(r.wakeAt)) {
		r.wakeAt = at
	}
	return errSuspended
}

func (r *Run) outcome(now time.Time, output []byte, handled error) (store.Outcome, error, error) {
	paused, wake := r.suspension()
	r.state.mu.Lock()
	storage, fault, next := r.state.storage, r.state.fault, r.state.next
	r.state.mu.Unlock()
	if storage != nil {
		return retryOutcome(now), storage, nil
	}
	if fault != nil {
		handled = fault
	}
	switch {
	case handled != nil && !IsSuspended(handled):
		return store.Outcome{Kind: store.OutcomeFailed, Now: now, Error: handled.Error()}, nil, handled
	case next != nil:
		request := *next
		if attrs := r.Attributes(); attrs != nil {
			maps.Copy(attrs, request.Attributes)
			request.Attributes = attrs
		}
		return store.Outcome{Kind: store.OutcomeContinued, Now: now, Next: &request}, nil, nil
	case paused || IsSuspended(handled):
		return store.Outcome{Kind: store.OutcomeWaiting, Now: now, WakeAt: wake}, nil, nil
	default:
		return store.Outcome{Kind: store.OutcomeCompleted, Now: now, Output: output}, nil, nil
	}
}

func (r *Run) Attributes() map[string]string {
	r.state.attrsMu.Lock()
	defer r.state.attrsMu.Unlock()
	return maps.Clone(r.state.attrs)
}

func (r *Run) SetAttribute(key, value string) error {
	if err := r.currentError(); err != nil {
		return err
	}
	r.state.attrsMu.Lock()
	defer r.state.attrsMu.Unlock()
	if err := r.state.worker.store.SetAttribute(r.ctx, r.lease(), key, value); err != nil {
		return r.storeError(err)
	}
	if r.state.attrs == nil {
		r.state.attrs = make(map[string]string)
	}
	r.state.attrs[key] = value
	return nil
}

type Branch struct {
	Name   string
	Handle func(*Run) error
}

func (r *Run) Parallel(id string, branches ...Branch) error {
	group := r.key(store.OperationParallel, id)
	if _, _, err := r.reach(group); err != nil {
		return err
	}
	labels := make(map[string]struct{}, len(branches))
	for _, b := range branches {
		if b.Name == "" || b.Handle == nil {
			return r.replayError(fmt.Errorf("%w: parallel branch requires a name and handler", store.ErrReplay))
		}
		if _, exists := labels[b.Name]; exists {
			return r.replayError(fmt.Errorf("%w: parallel branch %q appears twice", store.ErrReplay, b.Name))
		}
		labels[b.Name] = struct{}{}
	}
	children := make([]*Run, len(branches))
	errs := make([]error, len(branches))
	var wg sync.WaitGroup
	for i, b := range branches {
		child := &Run{
			path: replay.Child(r.path, "parallel", id, b.Name),
			runBranch: &runBranch{
				state: r.state, ctx: r.ctx,
				ancestry: &replay.ParallelBranch{Parent: r.ancestry, Group: group, Name: b.Name},
			},
		}
		children[i] = child
		wg.Go(func() {
			_, errs[i] = recoverResult(func() (struct{}, error) { return struct{}{}, b.Handle(child) })
		})
	}
	wg.Wait()

	var failures []error
	var paused bool
	for i, child := range children {
		suspended, wake := child.suspension()
		returnedPause := IsSuspended(errs[i])
		if errs[i] != nil && !returnedPause {
			failures = append(failures, errs[i])
		}
		if suspended || returnedPause {
			paused = true
			_ = r.suspend(wake)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	if paused {
		return errSuspended
	}
	return nil
}

// ContinueAsNew requests a new generation of the same workflow with the given input
// and start options. Return its error from the handler to end the current generation.
func (r *Run) ContinueAsNew[In, Out any](ref Ref[In, Out], input In, opts ...StartOption) error {
	if err := r.currentError(); err != nil {
		return err
	}
	if r.ancestry != nil {
		return r.replayError(fmt.Errorf("%w: continuation is not allowed inside parallel branches", store.ErrReplay))
	}
	current := r.state.claim.Run
	if !ref.key.Valid() || ref.key.Name != current.Definition.Name {
		return r.replayError(fmt.Errorf("%w: continuation must use the same definition name", store.ErrReplay))
	}
	options := startOptions{queue: current.Queue, purgeData: current.PurgeData}
	options.apply(opts)
	if options.delay < 0 {
		return r.replayError(fmt.Errorf("%w: next run delay is negative", store.ErrInvalid))
	}
	payload, err := r.state.codec.Marshal(r.ctx, input)
	if err != nil {
		return r.codecError(fmt.Errorf("workflows: encode continuation: %w", err), false)
	}
	next := options.createRequest(ref.key, current.CodecID, current.Unique, r.now())
	next.Input, next.Metadata = payload, current.Metadata
	if err := next.Validate(); err != nil {
		return r.replayError(err)
	}
	r.state.mu.Lock()
	duplicate := r.state.next != nil
	if !duplicate {
		r.state.next = &next
	}
	r.state.mu.Unlock()
	if duplicate {
		return r.replayError(fmt.Errorf("%w: multiple continuations in one advance", store.ErrReplay))
	}
	return r.suspend(time.Time{})
}
