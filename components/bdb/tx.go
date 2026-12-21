package bdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func (p *provider) TX(ctx context.Context, fn func(context.Context) error, opts ...TxOption) error {
	ctx = nonNilContext(ctx)
	var settings sql.TxOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&settings)
		}
	}
	if parent := p.findTx(ctx); parent != nil {
		if parent.isEnded() || parent.aborted() {
			return ErrTransactionEnded
		}
		if parent.readOnly && !settings.ReadOnly {
			return ErrReadOnlyTx
		}
		return parent.savepoint(ctx, fn, settings.ReadOnly)
	}

	target := p.master
	if settings.ReadOnly {
		target = p.reader(ctx)
	}
	scope := &txNode{
		owner:    p,
		lifetime: ctx,
		readOnly: settings.ReadOnly,
		prev:     topTxNode(ctx),
		effects:  &txEffects{},
	}
	scope.root = scope
	beginCtx := context.WithValue(ctx, rollbackKey{}, &scope.rolledBack)
	tx, err := target.db.BeginTx(beginCtx, &settings)
	if err != nil {
		return fmt.Errorf("bdb: begin tx: %w", err)
	}
	scope.bunTx = tx
	defer func() {
		if !scope.isEnded() {
			scope.end()
			_ = tx.Rollback()
		}
	}()
	err = fn(context.WithValue(ctx, txCtxKey{}, scope))
	effects := scope.end()
	if effects.rollbackErr != nil {
		// Failed savepoint cleanup already rolled back the root.
		if errors.Is(err, effects.rollbackErr) {
			return err
		}
		return errors.Join(err, effects.rollbackErr)
	}
	if err == nil && scope.rolledBack.Load() {
		err = ErrTransactionEnded
	}
	if err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			return errors.Join(err, fmt.Errorf("bdb: rollback tx: %w", rollbackErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("bdb: commit tx: %w", err)
	}
	return effects.publish(p)
}

func (parent *txNode) savepoint(ctx context.Context, fn func(context.Context) error, readOnly bool) (err error) {
	name := fmt.Sprintf("sp_bdb_%d", parent.root.spSeq.Add(1))
	tx := parent.bunTx.Tx
	if _, createErr := tx.ExecContext(ctx, "SAVEPOINT "+name); createErr != nil {
		return fmt.Errorf("bdb: create savepoint %s: %w", name, createErr)
	}
	child := &txNode{
		owner:    parent.owner,
		bunTx:    parent.bunTx,
		readOnly: readOnly,
		prev:     topTxNode(ctx),
		root:     parent.root,
		effects:  &txEffects{},
	}

	// A failed callback, panic or failed RELEASE must discard local effects.
	released := false
	defer func() {
		if released {
			return
		}
		child.end()
		cleanup := context.WithoutCancel(ctx)
		_, cleanupErr := tx.ExecContext(cleanup, "ROLLBACK TO SAVEPOINT "+name)
		if cleanupErr == nil {
			_, cleanupErr = tx.ExecContext(cleanup, "RELEASE SAVEPOINT "+name)
		}
		if cleanupErr != nil {
			failure := fmt.Errorf("bdb: clean up savepoint %s: %w", name, cleanupErr)
			root := parent.root
			// The database may already have returned to autocommit. Invalidate
			// even cached *sql.Tx handles before control returns to the caller.
			if rbErr := root.bunTx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				failure = errors.Join(failure, fmt.Errorf("bdb: rollback tx: %w", rbErr))
			}
			root.rolledBack.Store(true)
			root.mu.Lock()
			if root.effects != nil && root.effects.rollbackErr == nil {
				root.effects.rollbackErr = failure
			}
			root.mu.Unlock()
			err = errors.Join(err, failure)
		}
	}()
	err = fn(context.WithValue(ctx, txCtxKey{}, child))
	effects := child.end()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return fmt.Errorf("bdb: release savepoint %s: %w", name, err)
	}
	released = true
	parent.mu.Lock()
	defer parent.mu.Unlock()
	if parent.effects == nil {
		return ErrTransactionEnded
	}
	parent.effects.merge(effects)
	return nil
}

// TxValue returns the value on success, or the zero value on any TX error.
// An AfterCommitError identifies the provider that already committed.
func TxValue[T any](ctx context.Context, p Provider, fn func(context.Context) (T, error), opts ...TxOption) (T, error) {
	var value T
	err := p.TX(ctx, func(txCtx context.Context) error {
		var err error
		value, err = fn(txCtx)
		return err
	}, opts...)
	if err != nil {
		var zero T
		return zero, err
	}
	return value, nil
}
