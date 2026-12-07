package db

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"
)

var (
	// ErrAfterCommit indicates that the database transaction committed, but one
	// or more callbacks registered with [AfterCommit] returned an error.
	// The commit belongs to the provider in [AfterCommitError]. If this error
	// escapes another provider's TX callback, that outer transaction rolls back.
	// ErrAfterCommit 表示数据库事务已提交，但一个或多个 [AfterCommit] 回调失败。
	// 可通过 [AfterCommitError] 确认已提交的 Provider。若错误传出另一个库的事务回调，外层事务仍会回滚。
	ErrAfterCommit = errors.New("db: after-commit callback failed")

	// ErrTransactionEnded indicates that the fn passed to [Provider.TX] has
	// returned and its transaction context can no longer be used.
	// 传给 TX 的 fn 返回后，该层事务上下文即失效。继续使用它查询、开启同库事务
	// 或登记回调会得到 ErrTransactionEnded。
	ErrTransactionEnded = errors.New("db: transaction has already ended")

	// ErrUnmanagedTransaction means that the caller owns the commit, so
	// AfterCommit cannot observe it. 外部事务的提交由调用方负责。
	ErrUnmanagedTransaction = errors.New("db: cannot observe commit of external transaction")
)

// AfterCommitError identifies the provider whose commit succeeded before its
// hooks failed. An enclosing transaction on another provider may still roll back.
// 使用 [errors.As] 取得此错误。Prov 标识已提交的 Provider，Err 汇总回调错误，
// 可用 [errors.Is] 匹配其中任意一个。
//
// 在处理 TX 返回的 err 时，如果登记的是一个通知回调，可单独处理它的错误：
//
//	var committed *db.AfterCommitError
//	if errors.As(err, &committed) && committed.Prov == p {
//		log.Printf("用户已提交，通知失败: %v", committed.Err)
//	}
type AfterCommitError struct {
	Prov Provider
	Err  error
}

func (e *AfterCommitError) Error() string        { return fmt.Sprintf("%v: %v", ErrAfterCommit, e.Err) }
func (e *AfterCommitError) Is(target error) bool { return target == ErrAfterCommit }
func (e *AfterCommitError) Unwrap() error        { return e.Err }

type txStackKey struct{}

// prev links contexts across providers. root is shared only by scopes in the
// same managed transaction, so their hooks can share one registration order.
// prev 用于按 Provider 查找上下文中的事务，root 用于给同一事务内的回调统一编号。
type txNode struct {
	p          *provider
	tx         *gorm.DB
	prev       *txNode
	managed    bool
	root       *txNode
	sequence   atomic.Uint64
	mu         sync.Mutex
	effects    *txEffects // nil once the transaction callback has returned
	savepoints []effectSavepoint
}

type txEffects struct {
	hooks  []commitHook
	writes []*writeTracker
}

type commitHook struct {
	order uint64
	run   func() error
}

func (e *txEffects) merge(child *txEffects) {
	e.hooks = append(e.hooks, child.hooks...)
	for _, tracker := range child.writes {
		e.markWrite(tracker)
	}
}

func (e *txEffects) markWrite(tracker *writeTracker) {
	if !slices.Contains(e.writes, tracker) {
		e.writes = append(e.writes, tracker)
	}
}

func (e *txEffects) publish(p *provider) error {
	// 提交后的回调可能立即查询刚写入的数据，因此先设置读主标记。
	for _, tracker := range e.writes {
		tracker.mark(p)
	}
	// A child's hooks merge when its scope succeeds. Registrations on the
	// parent can interleave with them, so restore order before dispatch.
	slices.SortFunc(e.hooks, func(a, b commitHook) int { return cmp.Compare(a.order, b.order) })
	var failures []error
	for _, hook := range e.hooks {
		if err := hook.run(); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return &AfterCommitError{Prov: p, Err: errors.Join(failures...)}
	}
	return nil
}

func (n *txNode) end() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.effects = nil
	n.savepoints = nil
}

func (n *txNode) done() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.effects == nil
}

func transactionPool(q *gorm.DB) gorm.TxCommitter {
	pool, _ := q.Statement.ConnPool.(gorm.TxCommitter)
	for {
		prepared, ok := pool.(*gorm.PreparedStmtTX)
		if !ok {
			return pool
		}
		pool = prepared.Tx
	}
}

// Drivers can provide non-comparable transaction values. Only merge effects
// when we can establish that both sessions use the same transaction.
func sameTransaction(pool gorm.TxCommitter, q *gorm.DB) bool {
	return pool != nil && reflect.ValueOf(pool).Comparable() && pool == transactionPool(q)
}

func topTxNode(ctx context.Context) *txNode {
	if ctx == nil {
		return nil
	}
	node, _ := ctx.Value(txStackKey{}).(*txNode)
	return node
}

func (p *provider) findTx(ctx context.Context) *txNode {
	for node := topTxNode(ctx); node != nil; node = node.prev {
		if node.p == p {
			return node
		}
	}
	return nil
}

// Outside returns a copy of ctx with all active [Provider.TX] transactions
// stripped while preserving all other context values and cancellation.
// Use it for work that outlives a transaction or needs to query outside it.
// Outside 返回剥离了所有活跃 [Provider.TX] 事务的新 ctx，保留其余值与取消信号。
// 适用于需要脱离当前事务边界执行的查询或异步任务。
//
// 在事务期间需要用独立会话读取已提交的数据时，传入返回的上下文。
// WithMaster 可在读写分离时选择主库，数据库自身的隔离级别和锁仍然适用。
//
//	readCtx := db.Outside(txCtx)
//	err := p.DB(readCtx, db.WithMaster()).First(&saved, id).Error
func Outside(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if topTxNode(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, txStackKey{}, (*txNode)(nil))
}

// AfterCommit registers fn on the transaction at the top of ctx. Nested
// scopes on the same connection wait for that connection's outermost commit.
// Rollback discards pending hooks for that scope. After commit, hooks run in
// registration order with [Outside] applied to each registration context.
// Outside a transaction, AfterCommit calls fn immediately and returns its error.
//
// Registration in a TX backed by a caller-owned transaction returns
// [ErrUnmanagedTransaction]. Transactions on different providers commit independently.
// If ctx references a transaction that has already ended, AfterCommit returns
// [ErrTransactionEnded].
//
// AfterCommit 把 fn 登记到 ctx 当前的事务。同一连接上的嵌套事务等待最外层提交。
// 事务外调用会立即执行 fn 并返回其错误。
// GORM 回滚保存点（包括 CreateInBatches 创建的保存点）时，同时丢弃该保存点之后的回调和写入标记。
// 回调按注册顺序执行，接收注册时的 [Outside](ctx)。事务结束后注册返回 [ErrTransactionEnded]。
// 调用方自行管理提交的事务返回 [ErrUnmanagedTransaction]，不同 Provider 的事务独立提交。
//
// 在 TX 的回调中登记通知，并将登记错误返回给 TX：
//
//	return db.AfterCommit(txCtx, func(readCtx context.Context) error {
//		return notify(readCtx, user.ID)
//	})
func AfterCommit(ctx context.Context, fn func(ctx context.Context) error) error {
	if fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	node := topTxNode(ctx)
	if node == nil {
		return fn(ctx)
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if node.effects == nil {
		return ErrTransactionEnded
	}
	if !node.managed {
		return ErrUnmanagedTransaction
	}
	ctx = Outside(ctx)
	node.effects.hooks = append(node.effects.hooks, commitHook{
		order: node.root.sequence.Add(1),
		run:   func() error { return fn(ctx) },
	})
	return nil
}

// AsCommitted returns a [Provider] backed by an existing transaction tx,
// intended for rollback-isolated tests. Its outermost successful [Provider.TX]
// runs pending hooks while tx is still open. Queries through this provider
// with [Outside] can therefore see the test rows. The caller owns tx and its pool.
//
// AsCommitted 用于测试。该 Provider 的最外层 TX 成功后就执行回调，测试事务 tx
// 仍然打开。回调通过此 Provider 能读到测试数据，测试结束时可由调用方回滚 tx。
// 此 Provider 的 Close 是空操作。
//
// 在测试中，p 是已完成建表的 Provider。将 testDB 传给会自行开启 TX 的业务函数。
//
//	tx := p.DB(t.Context()).Begin()
//	if tx.Error != nil {
//		t.Fatal(tx.Error)
//	}
//	t.Cleanup(func() { tx.Rollback() })
//	testDB := db.AsCommitted(tx)
//	if err := registerUser(t.Context(), testDB, user); err != nil {
//		t.Fatal(err)
//	}
func AsCommitted(tx *gorm.DB) Provider {
	return &provider{db: tx}
}
