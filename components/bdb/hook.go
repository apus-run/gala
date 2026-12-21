package bdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// QueryEvent carries metadata for a single executed SQL or transaction operation.
type QueryEvent struct {
	Dialect   Dialect
	Role      string // "master" | "replica-N"
	Operation string // "EXEC" | "QUERY" | "STMT.EXEC" | "STMT.QUERY" | "TX.BEGIN" | "TX.COMMIT" | "TX.ROLLBACK"
	Query     string
	Args      []driver.NamedValue
	StartTime time.Time
	Duration  time.Duration
	Err       error
	// Skipped is true when the underlying driver returned driver.ErrSkip and
	// database/sql will fall back to Prepare + Stmt execution. BeforeQuery and
	// AfterQuery remain strictly 1:1 paired; hooks should release any BeforeQuery
	// resources and skip logging/recording when Skipped is true.
	Skipped bool
}

// QueryHook observes driver-level SQL and transaction executions for both Bun and sqlc.
// BeforeQuery and AfterQuery are strictly 1:1 paired (including when ev.Skipped is true).
type QueryHook interface {
	BeforeQuery(ctx context.Context, ev *QueryEvent) context.Context
	AfterQuery(ctx context.Context, ev *QueryEvent)
}

// LogHookOptions configures the built-in structured query logger hook.
type LogHookOptions struct {
	SlowThreshold time.Duration
	LogAllQueries bool
	LogSQL        bool // Bun may already have expanded values into this text.
	LogArgs       bool // Bound arguments supplied separately by database/sql.
	LogErrorText  bool // Driver messages may contain values or SQL fragments.
	MaxQueryLen   int  // zero defaults to 4096; negative disables truncation
}

type logHook struct {
	logger Logger
	opts   LogHookOptions
}

// NewLogHook returns a QueryHook that logs SQL errors, slow queries, and optional debug queries.
func NewLogHook(logger Logger, opts LogHookOptions) QueryHook {
	if opts.MaxQueryLen == 0 {
		opts.MaxQueryLen = 4096
	}
	return &logHook{logger: logger, opts: opts}
}

func (h *logHook) BeforeQuery(ctx context.Context, _ *QueryEvent) context.Context { return ctx }

func (h *logHook) AfterQuery(ctx context.Context, ev *QueryEvent) {
	if h.logger == nil || ev.Skipped {
		return
	}
	isErr := ev.Err != nil && !errors.Is(ev.Err, sql.ErrNoRows)
	isSlow := h.opts.SlowThreshold > 0 && ev.Duration >= h.opts.SlowThreshold
	if !isErr && !isSlow && !h.opts.LogAllQueries {
		return
	}

	attrs := []any{
		slog.String("db.dialect", string(ev.Dialect)),
		slog.String("db.role", ev.Role),
		slog.String("db.op", ev.Operation),
		slog.Duration("duration", ev.Duration),
	}
	if h.opts.LogSQL && ev.Query != "" {
		q := ev.Query
		if h.opts.MaxQueryLen > 0 && len(q) > h.opts.MaxQueryLen {
			q = q[:h.opts.MaxQueryLen] + "...(truncated)"
		}
		attrs = append(attrs, slog.String("sql", q))
	}
	if h.opts.LogArgs && len(ev.Args) > 0 {
		attrs = append(attrs, slog.Any("args", ev.Args))
	}
	if isErr {
		attrs = append(attrs, slog.String("error.type", fmt.Sprintf("%T", ev.Err)))
		if h.opts.LogErrorText {
			attrs = append(attrs, slog.Any("error", ev.Err))
		}
		h.logger.Log(ctx, slog.LevelError, "sql operation failed", attrs...)
		return
	}
	if isSlow {
		h.logger.Log(ctx, slog.LevelWarn, "slow sql operation", attrs...)
		return
	}
	h.logger.Log(ctx, slog.LevelDebug, "sql operation", attrs...)
}

type hookRunner struct {
	owner      *provider
	dialect    Dialect
	role       string
	hooks      []QueryHook
	rolledBack *atomic.Bool
}

func (r hookRunner) run(ctx context.Context, op, query string, args []driver.NamedValue, fn func(context.Context) error) error {
	if r.rolledBack != nil && r.rolledBack.Load() {
		return ErrTransactionEnded
	}
	// A handle obtained before a savepoint expired can still share its parent's connection.
	if tx := r.owner.findTx(ctx); tx != nil && tx.isEnded() {
		return ErrTransactionEnded
	}
	var err error
	if len(r.hooks) > 0 {
		err = r.observe(ctx, op, query, args, fn)
	} else {
		err = fn(ctx)
	}
	if query != "" && !errors.Is(err, driver.ErrSkip) {
		r.recordWrite(ctx, query, err)
	}
	return err
}

func (r hookRunner) observe(ctx context.Context, op, query string, args []driver.NamedValue, fn func(context.Context) error) error {
	ev := &QueryEvent{
		Dialect:   r.dialect,
		Role:      r.role,
		Operation: op,
		Query:     query,
		Args:      args,
		StartTime: time.Now(),
	}
	for _, h := range r.hooks {
		ctx = h.BeforeQuery(ctx, ev)
	}
	err := fn(ctx)
	ev.Duration = time.Since(ev.StartTime)
	ev.Err = err
	ev.Skipped = errors.Is(err, driver.ErrSkip)
	for i := len(r.hooks) - 1; i >= 0; i-- {
		r.hooks[i].AfterQuery(ctx, ev)
	}
	return err
}

type hookConnector struct {
	base   driver.Connector
	runner hookRunner
}

func (c *hookConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	wrapped := &hookConn{Conn: conn, runner: c.runner}
	if watcher, ok := c.base.(interface {
		WatchRollback(driver.Conn, func()) error
	}); ok {
		// database/sql serializes calls on this physical connection. Only
		// the flag itself is shared with the business transaction's context.
		if err := watcher.WatchRollback(conn, func() {
			if flag := wrapped.runner.rolledBack; flag != nil {
				flag.Store(true)
			}
		}); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return wrapped, nil
}

func (c *hookConnector) Driver() driver.Driver { return c.base.Driver() }

type hookConn struct {
	driver.Conn
	runner hookRunner
}

// Unwrap lets native connection utilities such as modernc.org/sqlite.Limit
// reach the physical driver connection through sql.Conn.Raw.
func (c *hookConn) Unwrap() driver.Conn { return c.Conn }

func (c *hookConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	var res driver.Result
	err := c.runner.run(ctx, "EXEC", query, args, func(callCtx context.Context) error {
		var err error
		res, err = execer.ExecContext(callCtx, query, args)
		return err
	})
	return res, err
}

func (c *hookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	var rows driver.Rows
	err := c.runner.run(ctx, "QUERY", query, args, func(callCtx context.Context) error {
		var err error
		rows, err = queryer.QueryContext(callCtx, query, args)
		return err
	})
	return rows, err
}

func (c *hookConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *hookConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if flag := c.runner.rolledBack; flag != nil && flag.Load() {
		return nil, ErrTransactionEnded
	}
	if tx := c.runner.owner.findTx(ctx); tx != nil && tx.isEnded() {
		return nil, ErrTransactionEnded
	}
	var (
		stmt driver.Stmt
		err  error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, query)
	} else {
		stmt, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &hookStmt{Stmt: stmt, query: query, conn: c}, nil
}

func (c *hookConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *hookConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	var tx driver.Tx
	err := c.runner.run(ctx, "TX.BEGIN", "", nil, func(callCtx context.Context) error {
		var err error
		if b, ok := c.Conn.(driver.ConnBeginTx); ok {
			tx, err = b.BeginTx(callCtx, opts)
		} else {
			if opts.Isolation != 0 || opts.ReadOnly {
				return errors.New("bdb: driver does not support transaction options")
			}
			tx, err = c.Conn.Begin() //nolint:staticcheck // Fallback for drivers without ConnBeginTx.
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	c.runner.rolledBack, _ = ctx.Value(rollbackKey{}).(*atomic.Bool)
	return &hookTx{Tx: tx, ctx: ctx, conn: c}, nil
}

func (c *hookConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *hookConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *hookConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *hookConn) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type hookStmt struct {
	driver.Stmt
	query string
	conn  *hookConn
}

func (s *hookStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *hookStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *hookStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	var res driver.Result
	err := s.conn.runner.run(ctx, "STMT.EXEC", s.query, args, func(callCtx context.Context) error {
		if execer, ok := s.Stmt.(driver.StmtExecContext); ok {
			var err error
			res, err = execer.ExecContext(callCtx, args)
			return err
		}
		if err := callCtx.Err(); err != nil {
			return err
		}
		dargs, err := namedValuesToValues(args)
		if err != nil {
			return err
		}
		res, err = s.Stmt.Exec(dargs) //nolint:staticcheck // Required by legacy drivers without StmtExecContext.
		return err
	})
	return res, err
}

func (s *hookStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	var rows driver.Rows
	err := s.conn.runner.run(ctx, "STMT.QUERY", s.query, args, func(callCtx context.Context) error {
		if queryer, ok := s.Stmt.(driver.StmtQueryContext); ok {
			var err error
			rows, err = queryer.QueryContext(callCtx, args)
			return err
		}
		if err := callCtx.Err(); err != nil {
			return err
		}
		dargs, err := namedValuesToValues(args)
		if err != nil {
			return err
		}
		rows, err = s.Stmt.Query(dargs) //nolint:staticcheck // Required by legacy drivers without StmtQueryContext.
		return err
	})
	return rows, err
}

func namedValuesToValues(args []driver.NamedValue) ([]driver.Value, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]driver.Value, len(args))
	for i, nv := range args {
		if nv.Name != "" {
			return nil, errors.New("bdb: driver does not support named parameters")
		}
		out[i] = nv.Value
	}
	return out, nil
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	if len(args) == 0 {
		return nil
	}
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func (s *hookStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	// Match database/sql's lookup order for native driver values such as pgx arrays.
	return s.conn.CheckNamedValue(nv)
}

type hookTx struct {
	driver.Tx
	ctx  context.Context
	conn *hookConn
}

func (t *hookTx) Commit() error {
	defer func() { t.conn.runner.rolledBack = nil }()
	return t.conn.runner.run(t.ctx, "TX.COMMIT", "", nil, func(context.Context) error {
		return t.Tx.Commit()
	})
}

func (t *hookTx) Rollback() error {
	defer func() { t.conn.runner.rolledBack = nil }()
	if flag := t.conn.runner.rolledBack; flag != nil && flag.Load() {
		// SQLite has already ended the transaction. Let database/sql release it.
		return nil
	}
	return t.conn.runner.run(t.ctx, "TX.ROLLBACK", "", nil, func(context.Context) error {
		return t.Tx.Rollback()
	})
}
