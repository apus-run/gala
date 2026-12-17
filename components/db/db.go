package db

import (
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/plugin/dbresolver"
)

var _ Provider = (*provider)(nil)

// provider wraps gorm.db and forces ctx propagation for tracing | provider 包装 gorm.db 并强制提供 ctx 以串联 trace。
type provider struct {
	// db is the underlying gorm.DB instance | db 是底层 gorm.DB 实例。
	db *gorm.DB

	// ownsPool indicates whether this provider is responsible for closing the underlying connection pool | ownsPool 表示该 provider 是否负责关闭底层连接池。
	ownsPool bool
}

// NewDB creates a db instance with the driver chosen by the caller,
// e.g. NewDB(mysql.Open(dsn)).
//
// It always enables TranslateError: driver errors are translated uniformly
// into gorm.ErrDuplicatedKey, gorm.ErrForeignKeyViolated and friends, so the
// caller checks them with errors.Is, independent of the driver.
// NewDB 创建一个 db 实例，驱动由调用方选择，如 NewDB(mysql.Open(dsn))。
//
// 总是开启 TranslateError：驱动错误统一翻译为 gorm.ErrDuplicatedKey、
// gorm.ErrForeignKeyViolated 等，调用方用 errors.Is 判断，与驱动无关。
func NewDB(dialer gorm.Dialector, opts ...gorm.Option) (Provider, error) {
	db, err := gorm.Open(dialer, withTranslateError(opts)...)
	if err != nil {
		return nil, err
	}
	db.TranslateError = true
	db.Logger = parameterizedLogger{db.Logger}
	p := &provider{db: db, ownsPool: true}
	if err := p.registerWriteCallbacks(); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

// Filter before Dialector.Explain calls driver.Valuer.Value, including when
// Debug changes the log level. Keep custom loggers and their SQL filtering.
type parameterizedLogger struct{ logger.Interface }

func (l parameterizedLogger) LogMode(level logger.LogLevel) logger.Interface {
	return parameterizedLogger{l.Interface.LogMode(level)}
}

func (l parameterizedLogger) ParamsFilter(ctx context.Context, query string, _ ...any) (string, []any) {
	if filter, ok := l.Interface.(gorm.ParamsFilter); ok {
		query, _ = filter.ParamsFilter(ctx, query)
	}
	return query, nil
}

// Unwrap recovers the underlying *gorm.DB | Unwrap 取回底层 *gorm.DB。
func Unwrap(db Provider) (*gorm.DB, bool) {
	if p, ok := db.(*provider); ok && p != nil && p.db != nil {
		return p.db, true
	}
	return nil, false
}

// GORM sorts opts, then installs its pool, callbacks and clause builders on the
// supplied config. Each open needs its own copy, even when providers share options.
func withTranslateError(opts []gorm.Option) []gorm.Option {
	opts = slices.Clone(opts)
	hasConfig := false
	for i, opt := range opts {
		if c, ok := opt.(*gorm.Config); ok {
			var cfg gorm.Config
			if c != nil {
				cfg = *c
				cfg.ClauseBuilders = maps.Clone(c.ClauseBuilders)
				cfg.Plugins = maps.Clone(c.Plugins)
			}
			cfg.TranslateError = true
			opts[i] = &cfg
			hasConfig = true
		}
	}
	if hasConfig {
		return opts
	}
	return append(opts, &gorm.Config{TranslateError: true})
}

// Close closes the underlying database connection pool | Close 关闭底层数据库连接池.
func (p *provider) Close() error {
	if p.db == nil || !p.ownsPool {
		return nil
	}

	sqlDB, err := p.db.DB()
	if err != nil {
		return err
	}

	// sql.DB.Close waits for queries that have already started.
	// sql.DB.Close 会等待已开始的查询结束。
	return sqlDB.Close()
}

// DB returns a session bound to ctx, applying the given options and reusing an
// ongoing transaction when present | DB 返回绑定 ctx 的会话，应用给定选项；ctx 中已有事务时复用之.
func (p *provider) DB(ctx context.Context, opts ...Option) *gorm.DB {
	opt := NewOptions(opts...)

	session := p.db
	if node := p.findTx(ctx); node != nil {
		session = node.tx
		if node.done() {
			session = session.WithContext(ctx)
			session.AddError(ErrTransactionEnded)
			return session
		}
	}

	if opt.tx != nil {
		session = opt.tx
	}
	session = session.WithContext(ctx)
	if tracker := writeTrackerFrom(ctx); tracker != nil {
		opt.withMaster = opt.withMaster || tracker.useWriter(p)
	}
	if opt.debug {
		session = session.Debug()
	}
	if !opt.withMaster && !opt.withDeleted && !opt.selectForUpdate {
		return session
	}
	if opt.withMaster {
		session = session.Clauses(dbresolver.Write)
	}
	if opt.withDeleted {
		session = session.Unscoped()
	}
	if opt.selectForUpdate {
		session = session.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return session.Session(&gorm.Session{})
}

// TX runs fn inside a transaction, nested as a savepoint when ctx already
// carries one. Callbacks registered with [AfterCommit] execute in registration
// order once the outermost transaction commits, receiving [Outside](ctx).
// TX 在事务中执行 fn；ctx 已有事务时以 savepoint 嵌套。
// 通过 [AfterCommit] 注册的回调在最外层事务提交后按注册顺序执行，接收 [Outside](ctx)。
func (p *provider) TX(ctx context.Context, fn func(ctx context.Context) error, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	session := p.DB(ctx, opts...)
	if session.Error != nil {
		return session.Error
	}
	parent := p.findTx(ctx)
	pool := transactionPool(session)
	if parent != nil && !sameTransaction(pool, parent.tx) {
		parent = nil // WithTransaction selected a different connection.
	}
	var effects txEffects
	node := &txNode{
		p: p, prev: topTxNode(ctx), effects: &effects,
		managed: pool == nil || (!p.ownsPool && sameTransaction(pool, p.db)),
	}
	node.root = node
	if parent != nil {
		node.root = parent.root
		node.managed = parent.managed
	}
	if pool != nil {
		// A nested TX must be able to roll back its own writes and hooks.
		session.DisableNestedTransaction = false
	}
	// Provider.TX already isolates its own effects; observe the savepoints
	// that GORM creates inside the callback on a private transaction session.
	if d, ok := session.Dialector.(*savepointDialector); ok {
		session.Dialector = d.savepointDriver
	}
	run := func(tx *gorm.DB) error {
		node.tx = tx
		if driver, ok := tx.Dialector.(savepointDriver); ok && node.managed {
			node.tx = tx.Session(&gorm.Session{})
			node.tx.Dialector = &savepointDialector{savepointDriver: driver, node: node}
		}
		defer node.end()
		return fn(context.WithValue(ctx, txStackKey{}, node))
	}
	var err error
	if pool == nil && session.Dialector.Name() == "sqlite" {
		err = sqliteTransaction(ctx, session, run)
	} else {
		err = session.Transaction(run)
	}
	if err != nil {
		return err
	}
	if parent != nil {
		parent.mu.Lock()
		defer parent.mu.Unlock()
		parent.effects.merge(&effects)
		return nil
	}
	return effects.publish(p)
}

// TxValue passes opts to [Provider.TX] and calls fn with its transaction
// context. It returns fn's value on success, or the zero value of T and the error
// returned by TX. This includes [AfterCommitError], where the identified
// provider has already committed. Nested writes depend on the outer commit.
// TxValue 将 opts 传给 [Provider.TX]，用事务上下文调用 fn。
// TX 成功时返回 fn 的值。TX 返回错误时，结果为 T 的零值。若错误是 [AfterCommitError]，
// 其中 Prov 对应的事务已经提交。嵌套事务的写入由外层提交。
//
// 例如，创建用户并取回主键。Go 根据回调的返回类型推断 T 为 uint。
//
//	id, err := db.TxValue(ctx, p, func(txCtx context.Context) (uint, error) {
//		if err := p.DB(txCtx).Create(&user).Error; err != nil {
//			return 0, err
//		}
//		return user.ID, nil
//	})
func TxValue[T any](ctx context.Context, p Provider, fn func(txCtx context.Context) (T, error), opts ...Option) (T, error) {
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
