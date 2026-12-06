package workflows

import (
	"fmt"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/replay"
	"github.com/apus-run/gala/components/workflows/store"
)

type waitOptions struct {
	timeout  time.Duration
	deadline time.Time
}

type WaitOption func(*waitOptions)

func WithWaitTimeout(timeout time.Duration) WaitOption {
	return func(o *waitOptions) { o.timeout = timeout }
}

// WithWaitDeadline sets an absolute cutoff for a WaitFor or Inbox.Next read.
// A zero time sets no absolute cutoff. When a timeout also applies, the earlier limit wins.
func WithWaitDeadline(deadline time.Time) WaitOption {
	return func(o *waitOptions) { o.deadline = deadline.UTC() }
}

func (r *Run) WaitFor[T any](id string, token Token[T], opts ...WaitOption) (T, error) {
	key := r.key(store.OperationWait, id)
	return wait[T](r, key, key, string(token), opts)
}

type Inbox[T any] struct {
	run    *Run
	reader store.OperationKey
	token  Token[T]
	err    error
	mu     sync.Mutex
}

func (r *Run) Inbox[T any](id string, token Token[T]) *Inbox[T] {
	reader := r.key(store.OperationInbox, id)
	_, _, err := r.reach(reader)
	return &Inbox[T]{run: r, reader: reader, token: token, err: err}
}

func (i *Inbox[T]) Next(id string, opts ...WaitOption) (T, error) {
	if i.err != nil {
		var zero T
		return zero, i.err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	key := store.OperationKey{Path: replay.Child(i.reader.Path, "inbox", i.reader.ID), Kind: store.OperationInbox, ID: id}
	return wait[T](i.run, key, i.reader, string(i.token), opts)
}

func wait[T any](r *Run, key, reader store.OperationKey, token string, opts []WaitOption) (T, error) {
	var value T
	entry, found, err := r.reach(key)
	if err != nil {
		return value, err
	}
	options := waitOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.timeout < 0 {
		return value, r.replayError(fmt.Errorf("%w: wait timeout is negative", store.ErrInvalid))
	}
	sequence, err := r.state.log.BeginWait(key, reader, token, r.ancestry)
	if err != nil {
		return value, r.replayError(err)
	}
	var resolved store.WaitState
	defer func() { r.state.log.FinishWait(key, token, resolved) }()
	now := r.now()
	req := store.WaitRequest{
		Key: key, Token: token, Reader: reader, Sequence: sequence, LogicalNow: now,
		Deadline: options.deadline,
	}
	if options.timeout > 0 {
		if at := now.Add(options.timeout); req.Deadline.IsZero() || at.Before(req.Deadline) {
			req.Deadline = at
		}
	}
	if err := req.Validate(); err != nil {
		return value, r.replayError(err)
	}
	if found && !req.Matches(entry) {
		return value, r.replayError(fmt.Errorf("%w: wait %s changed its token or sequence", store.ErrReplay, key))
	}
	if !found || entry.Status == store.EntryWaiting {
		result, err := r.state.worker.store.Wait(r.ctx, r.lease(), req)
		if err != nil {
			return value, r.storeError(err)
		}
		entry = result.Entry
	}
	switch store.WaitStateOf(entry) {
	case store.WaitPending:
		return value, r.suspend(entry.WakeAt)
	case store.WaitTimedOut:
		resolved = store.WaitTimedOut
		return value, ErrWaitTimeout
	case store.WaitReady:
		if err := r.state.codec.Unmarshal(r.ctx, entry.Output, &value); err != nil {
			return value, r.codecError(fmt.Errorf("decode signal for %s: %w", key, err), true)
		}
		resolved = store.WaitReady
		return value, nil
	default:
		return value, r.replayError(fmt.Errorf("%w: invalid wait state for %s", store.ErrReplay, key))
	}
}
