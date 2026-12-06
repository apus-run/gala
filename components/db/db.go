package db

import (
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"
)

var _ Provider = (*provider)(nil)

// txKey is the key TX uses to store the transaction in ctx.
// It binds to the provider instance: when one process connects to several
// databases, each retrieves only its own transaction.
// txKey 是 TX 把事务放进 ctx 时使用的键。
// 绑定 provider 实例：同一进程连多个库时，各自只取自己的事务。
type txKey struct{ p *provider }

// provider wraps gorm.db and forces ctx propagation for tracing | provider 包装 gorm.db 并强制提供 ctx 以串联 trace。
type provider struct {
	db *gorm.DB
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
	return &provider{db: db}, nil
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
	if p.db == nil {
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
	session := p.db
	if tx, ok := ctx.Value(txKey{p}).(*gorm.DB); ok {
		session = tx
	}

	opt := NewOptions(opts...)

	if opt.tx != nil {
		session = opt.tx
	}
	// An incoming transaction may already hold a chained statement.
	session = session.WithContext(ctx)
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
// carries one | TX 在事务中执行 fn；ctx 已有事务时以 savepoint 嵌套.
func (p *provider) TX(ctx context.Context, fn func(ctx context.Context) error, opts ...Option) error {
	// When ctx already holds a transaction, gorm nests it as a savepoint.
	// ctx 里已有事务时，gorm 会以 savepoint 嵌套。
	return p.DB(ctx, opts...).Transaction(func(tx *gorm.DB) error {
		return fn(context.WithValue(ctx, txKey{p}, tx))
	})
}

// TransactionValue passes opts to [Provider.TX] and calls fn with its transaction
// context. It returns fn's value on success, or the zero value of T and the error
// returned by TX. Writes in a nested transaction depend on the outer commit.
// TransactionValue 将 opts 传给 [Provider.TX]，用事务上下文调用 fn。
// TX 成功时返回 fn 的值，失败时返回 T 的零值和 TX 的错误。嵌套事务的写入由外层提交。
func TransactionValue[T any](ctx context.Context, p Provider, fn func(txCtx context.Context) (T, error), opts ...Option) (T, error) {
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
