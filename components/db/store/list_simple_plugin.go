package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db/internal/query"
)

const queryGuardBefore = "gala:guard_model_io"

// ErrListSimplePluginRequired is returned when the GORM handle used by ListSimple
// has not registered [ListSimplePlugin].
var ErrListSimplePluginRequired = errors.New("store: call g.Use(store.ListSimplePlugin{}) before using ListSimple")

type queryGuardKey struct{}

type queryGuard struct {
	stmt *gorm.Statement
	err  error
}

// The pool only forwards its owner's built SELECT and bindings. Its fields
// stay immutable when GORM copies the pool to an independent session.
type guardedPool struct {
	gorm.ConnPool
	owner *queryGuard
	sql   string
	args  []any
}

type guardedTx struct {
	*guardedPool
	gorm.TxCommitter
}

func wrapped(pool gorm.ConnPool) *guardedPool {
	switch p := pool.(type) {
	case *guardedPool:
		return p
	case *guardedTx:
		return p.guardedPool
	}
	return nil
}

func equalArgs(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (p *guardedPool) matches(query string, args []any) bool {
	return p.sql != "" && p.sql == query && equalArgs(p.args, args)
}

func (p *guardedPool) PrepareContext(_ context.Context, _ string) (*sql.Stmt, error) {
	p.owner.reject()
	return nil, p.owner.err
}

func (p *guardedPool) ExecContext(_ context.Context, _ string, _ ...any) (sql.Result, error) {
	p.owner.reject()
	return nil, p.owner.err
}

func (p *guardedPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if !p.matches(query, args) {
		return nil, p.owner.err
	}
	return p.ConnPool.QueryContext(ctx, query, p.args...)
}

func (p *guardedPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if !p.matches(query, args) {
		p.owner.reject()
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return p.ConnPool.QueryRowContext(canceled, "")
	}
	return p.ConnPool.QueryRowContext(ctx, query, p.args...)
}

func (g *queryGuard) bind(query string, args []any) {
	pool := g.stmt.ConnPool
	if p := wrapped(pool); p != nil {
		pool = p.ConnPool
	}
	p := &guardedPool{ConnPool: pool, owner: g, sql: query, args: args}
	if tx, ok := pool.(gorm.TxCommitter); ok {
		g.stmt.ConnPool = &guardedTx{p, tx}
		return
	}
	g.stmt.ConnPool = p
}

func (g *queryGuard) reject() {
	g.stmt.SQL.Reset()
	g.stmt.Vars = nil
	if g.stmt.Error == nil {
		g.stmt.AddError(g.err)
	}
}

func (g *queryGuard) block() {
	p := wrapped(g.stmt.ConnPool)
	if query := g.stmt.SQL.String(); query != "" {
		if p == nil || p.owner != g || !p.matches(query, g.stmt.Vars) {
			g.reject()
		}
	} else if p == nil || p.owner != g {
		g.bind("", nil)
	}
}

func detachInherited(tx *gorm.DB) {
	stmt := tx.Statement
	if p := wrapped(stmt.ConnPool); p != nil && p.owner.stmt != stmt {
		stmt.ConnPool = p.ConnPool
	}
}

func restoreModelPool(tx *gorm.DB) {
	stmt := tx.Statement
	p := wrapped(stmt.ConnPool)
	if p == nil {
		return
	}
	// A replacement handler can return without calling the driver.
	if p.owner.stmt == stmt && stmt.SQL.Len() > 0 && !p.matches(stmt.SQL.String(), stmt.Vars) {
		p.owner.reject()
	}
	stmt.ConnPool = p.ConnPool
	stmt.Settings.Delete(queryGuardKey{})
}

func queryGuardInstalled(db *gorm.DB) bool {
	return db.Callback().Query().Get(queryGuardBefore) != nil
}

// registerQueryGuard guards the current query handler at startup, after routing and before driver I/O.
func registerQueryGuard(db *gorm.DB) error {
	callbacks := db.Callback().Query()
	next := callbacks.Get("gorm:query")
	if next == nil {
		return errors.New("store: missing GORM query handler")
	}
	// Keep a guard even when a later plugin replaces gorm:query outright.
	if !queryGuardInstalled(db) {
		if err := db.Callback().Row().Before("gorm:row").Register(queryGuardBefore, detachInherited); err != nil {
			return err
		}
		if err := callbacks.After("gorm:query").Before("gorm:preload").Register("gala:restore_model_pool", restoreModelPool); err != nil {
			return err
		}
		if err := callbacks.Before("gorm:query").Register(queryGuardBefore, func(tx *gorm.DB) {
			detachInherited(tx)
			value, _ := tx.Statement.Settings.Load(queryGuardKey{})
			if g, ok := value.(*queryGuard); ok && g.stmt == tx.Statement && tx.Error == nil {
				g.block()
			}
		}); err != nil {
			return err
		}
	}
	return callbacks.Replace("gorm:query", func(tx *gorm.DB) {
		stmt := tx.Statement
		value, _ := stmt.Settings.LoadAndDelete(queryGuardKey{})
		g, _ := value.(*queryGuard)
		if g == nil || g.stmt != stmt || tx.Error != nil {
			next(tx)
			return
		}
		// Guard the final routed pool while the handler and model clauses run.
		g.block()
		if tx.Error != nil {
			return
		}
		next(tx)
		if p := wrapped(stmt.ConnPool); p != nil && p.owner == g && p.sql == "" {
			g.reject()
		}
	})
}

// protectModelQuery returns the function the model SELECT builder calls after rendering
// the final SQL and bindings, on the pool chosen for this statement.
func protectModelQuery(stmt *gorm.Statement, err error) func() {
	g := &queryGuard{stmt: stmt, err: err}
	stmt.Settings.Store(queryGuardKey{}, g)
	return func() {
		if stmt.Error == nil {
			g.bind(stmt.SQL.String(), slices.Clone(stmt.Vars))
		}
	}
}

// ListSimplePlugin guards [Store.ListSimple] and [Store.Sole] against callback-generated raw SQL.
// Register it once per GORM instance at startup with g.Use(store.ListSimplePlugin{}).
type ListSimplePlugin struct{}

func (ListSimplePlugin) Name() string { return "gala:query_guard" }

func (ListSimplePlugin) Initialize(db *gorm.DB) error {
	return registerQueryGuard(db)
}

// Approve the final page or probe SELECT on its resolved pool.
func buildPageSelect(stmt *gorm.Statement, build func([]string)) {
	if stmt.Error != nil {
		return
	}
	if !queryGuardInstalled(stmt.DB) {
		stmt.AddError(ErrListSimplePluginRequired)
		return
	}
	approve := protectModelQuery(stmt, ErrRawPagination)
	query.SetSelectBuilder(stmt, func(clauses []string) {
		build(clauses)
		approve()
	})
}
