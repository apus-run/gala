package bdb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/uptrace/bun"
)

// AfterCommitError identifies the provider whose commit succeeded before hooks failed.
type AfterCommitError struct {
	Prov Provider
	Err  error
}

func (e *AfterCommitError) Error() string        { return fmt.Sprintf("%v: %v", ErrAfterCommit, e.Err) }
func (e *AfterCommitError) Is(target error) bool { return target == ErrAfterCommit }
func (e *AfterCommitError) Unwrap() error        { return e.Err }

type (
	txCtxKey    struct{}
	rollbackKey struct{}
)

type txNode struct {
	owner      *provider
	bunTx      bun.Tx
	readOnly   bool
	prev       *txNode // Includes enclosing transactions on other providers.
	root       *txNode
	spSeq      atomic.Uint64
	hookSeq    atomic.Uint64
	rolledBack atomic.Bool     // Shared with the physical connection for the duration of TX.
	lifetime   context.Context // Context used to begin the root database/sql transaction.

	mu      sync.Mutex
	effects *txEffects // nil once the callback returns
}

type commitHook struct {
	order uint64
	run   func() error
}

type txEffects struct {
	rollbackErr error // Set directly on the root when savepoint cleanup fails.
	hooks       []commitHook
	writes      map[*writeTracker]struct{}
}

func (e *txEffects) mark(t *writeTracker) {
	if e.writes == nil {
		e.writes = make(map[*writeTracker]struct{})
	}
	e.writes[t] = struct{}{}
}

func (e *txEffects) merge(child *txEffects) {
	e.hooks = append(e.hooks, child.hooks...)
	for t := range child.writes {
		e.mark(t)
	}
}

func (e *txEffects) publish(p *provider) error {
	for t := range e.writes {
		t.mark(p)
	}
	// Child hooks merge on RELEASE, possibly after later parent registrations.
	slices.SortFunc(e.hooks, func(a, b commitHook) int { return cmp.Compare(a.order, b.order) })
	var errs []error
	for _, hook := range e.hooks {
		if err := hook.run(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return &AfterCommitError{Prov: p, Err: errors.Join(errs...)}
	}
	return nil
}

func (n *txNode) end() *txEffects {
	n.mu.Lock()
	defer n.mu.Unlock()
	effects := n.effects
	n.effects = nil
	return effects
}

func (n *txNode) isEnded() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.effects == nil
}

func (n *txNode) aborted() bool {
	return n.root.rolledBack.Load() || n.root.lifetime.Err() != nil
}

func topTxNode(ctx context.Context) *txNode {
	if ctx == nil {
		return nil
	}
	node, _ := ctx.Value(txCtxKey{}).(*txNode)
	return node
}

func (p *provider) findTx(ctx context.Context) *txNode {
	for n := topTxNode(ctx); n != nil; n = n.prev {
		if n.owner == p {
			return n
		}
	}
	return nil
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Outside strips all transactions while preserving values, cancellation and deadlines.
func Outside(ctx context.Context) context.Context {
	ctx = nonNilContext(ctx)
	if topTxNode(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, txCtxKey{}, (*txNode)(nil))
}

// AfterCommit runs fn immediately outside TX. Inside TX it queues fn with
// the registration context stripped of transactions until outer commit.
func AfterCommit(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	n := topTxNode(ctx)
	if n == nil {
		return fn(Outside(ctx))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.effects == nil || n.aborted() {
		return ErrTransactionEnded
	}
	out := Outside(ctx)
	n.effects.hooks = append(n.effects.hooks, commitHook{
		order: n.root.hookSeq.Add(1),
		run:   func() error { return fn(out) },
	})
	return nil
}
