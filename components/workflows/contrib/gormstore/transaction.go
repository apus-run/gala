package gormstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
	"gorm.io/gorm"
)

// WithTx binds commands and queries to the caller's database transaction.
// Use Transaction to deliver wakeups only after the outermost commit.
func (s *Store) WithTx(tx *gorm.DB) *Store {
	if tx == nil {
		return s
	}
	bound := *s
	bound.session = func(context.Context) *gorm.DB { return tx }
	return &bound
}

type hooksKey struct{}

type transactionConnection interface {
	gorm.ConnPool
	gorm.TxCommitter
}

type commitHooks struct {
	pool    transactionConnection
	parent  *commitHooks
	gate    transactionGate
	managed bool
	mu      sync.Mutex
	closed  bool
	fns     []func(context.Context) error
}

func (h *commitHooks) append(fns ...func(context.Context) error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.fns = append(h.fns, fns...)
	return true
}

func (h *commitHooks) take() []func(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	fns := h.fns
	h.fns = nil
	h.closed = true
	return fns
}

func contextHooks(ctx context.Context) *commitHooks {
	if ctx == nil {
		return nil
	}
	hooks, _ := ctx.Value(hooksKey{}).(*commitHooks)
	return hooks
}

func (h *commitHooks) contains(parent *commitHooks) bool {
	for ; h != nil; h = h.parent {
		if h == parent {
			return true
		}
	}
	return false
}

func hooksFor(ctx context.Context, db *gorm.DB, pool transactionConnection) *commitHooks {
	if pool == nil || !reflect.ValueOf(pool).Comparable() {
		return nil
	}
	find := func(head *commitHooks) *commitHooks {
		for hooks := head; hooks != nil; hooks = hooks.parent {
			if hooks.pool == pool {
				return hooks
			}
		}
		return nil
	}
	requestHooks := find(contextHooks(ctx))
	dbHooks := find(contextHooks(db.Statement.Context))
	if requestHooks == nil {
		return dbHooks
	}
	if dbHooks.contains(requestHooks) {
		return dbHooks
	}
	return requestHooks
}

func transactionPool(db *gorm.DB) transactionConnection {
	pool := db.Statement.ConnPool
	for {
		prepared, ok := pool.(*gorm.PreparedStmtTX)
		if !ok {
			break
		}
		pool = prepared.Tx
	}
	tx, _ := pool.(transactionConnection)
	return tx
}

type transactionGate chan struct{}

func (g transactionGate) lock(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case g <- struct{}{}:
		return func() { <-g }, nil
	}
}

type gateUsers struct {
	gate transactionGate
	refs int
}

var boundGates = struct {
	sync.Mutex
	byConnection map[transactionConnection]*gateUsers
}{byConnection: make(map[transactionConnection]*gateUsers)}

func lockTransaction(ctx context.Context, pool transactionConnection, hooks *commitHooks) (func(), error) {
	if !reflect.ValueOf(pool).Comparable() {
		return nil, fmt.Errorf("%w: bound transaction has no comparable connection", store.ErrInvalid)
	}
	if hooks != nil && hooks.gate != nil {
		return hooks.gate.lock(ctx)
	}

	boundGates.Lock()
	users := boundGates.byConnection[pool]
	if users == nil {
		users = &gateUsers{gate: make(transactionGate, 1)}
		boundGates.byConnection[pool] = users
	}
	users.refs++
	boundGates.Unlock()
	release := func() {
		boundGates.Lock()
		defer boundGates.Unlock()
		users.refs--
		if users.refs == 0 {
			delete(boundGates.byConnection, pool)
		}
	}
	unlock, err := users.gate.lock(ctx)
	if err != nil {
		release()
		return nil, err
	}
	return func() {
		unlock()
		release()
	}, nil
}

var savepointID atomic.Uint64

// savepoint runs inside an owned transaction or while holding its gate.
func savepoint(db *gorm.DB, fn func(*gorm.DB) error) (err error) {
	tx := transactionPool(db)
	ctx := db.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	name := fmt.Sprintf("workflow_sp_%x", savepointID.Add(1))
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("workflows: create savepoint: %w", err)
	}
	completed := false
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if !completed {
			if _, rollbackErr := tx.ExecContext(cleanupCtx, "ROLLBACK TO SAVEPOINT "+name); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("workflows: roll back savepoint: %w", rollbackErr), abortTransaction(tx))
				return
			}
		}
		if _, releaseErr := tx.ExecContext(cleanupCtx, "RELEASE SAVEPOINT "+name); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("workflows: release savepoint: %w", releaseErr), abortTransaction(tx))
		}
	}()

	if err = fn(db); err != nil {
		return err
	}
	err = ctx.Err()
	completed = err == nil
	return err
}

func abortTransaction(tx transactionConnection) error {
	// Invalidate the underlying transaction even if its caller handles the command error.
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("workflows: abort transaction after savepoint failure: %w", err)
	}
	return nil
}

// Transaction runs fn in a GORM transaction and dispatches callbacks after
// commit using the caller's context. Nested calls publish through the enclosing
// Transaction.
func Transaction(ctx context.Context, db *gorm.DB, fn func(context.Context, *gorm.DB) error) error {
	if db == nil || fn == nil {
		return fmt.Errorf("%w: database and transaction function are required", store.ErrInvalid)
	}
	pool := transactionPool(db)
	parent := hooksFor(ctx, db, pool)
	local := &commitHooks{
		pool: pool, parent: contextHooks(ctx), managed: pool == nil || (parent != nil && parent.managed),
	}
	defer local.take()
	if pool != nil {
		unlock, err := lockTransaction(ctx, pool, parent)
		if err != nil {
			return err
		}
		defer unlock()
		// Calls in this scope can take their own gate while the parent is held.
		local.gate = make(transactionGate, 1)
		if parent != nil && !local.parent.contains(parent) {
			local.parent = parent
		}
		txCtx := context.WithValue(ctx, hooksKey{}, local)
		err = savepoint(db.WithContext(txCtx), func(tx *gorm.DB) error {
			return fn(txCtx, tx)
		})
		if err == nil && parent != nil {
			parent.append(local.take()...)
		}
		return err
	}

	txCtx := context.WithValue(ctx, hooksKey{}, local)
	err := db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		local.pool = transactionPool(tx)
		return fn(txCtx, tx)
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, fn := range local.take() {
		if err := fn(ctx); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%w: %w", ErrAfterCommit, errors.Join(failures...))
	}
	return nil
}

func (s *Store) AfterCommit(ctx context.Context, notify func(context.Context)) {
	if notify == nil {
		return
	}
	raw, err := s.rawDB(ctx)
	if err != nil {
		return
	}
	pool := transactionPool(raw)
	if pool == nil {
		notify(ctx)
	} else if hooks := hooksFor(ctx, raw, pool); hooks != nil && hooks.managed {
		hooks.append(func(ctx context.Context) error {
			notify(ctx)
			return nil
		})
	}
	// An external transaction with unknown commit status relies on the due scan.
}
