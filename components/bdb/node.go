package bdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/schema"
)

// Bun owns the node's underlying database/sql pool.
type node struct {
	role string
	db   *bun.DB
}

func (p *provider) openNode(ctx context.Context, drv Driver, dsn, role string, cfg *openOptions) (*node, error) {
	connector, err := drv.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	runner := hookRunner{owner: p, dialect: drv.Dialect(), role: role, hooks: cfg.hooks}
	pool := sql.OpenDB(&hookConnector{base: connector, runner: runner})
	if drv.Dialect() == DialectSQLite && role == "master" {
		pool.SetMaxOpenConns(1)
		pool.SetMaxIdleConns(1)
	} else {
		pool.SetMaxOpenConns(cfg.maxOpenConns)
		pool.SetMaxIdleConns(cfg.maxIdleConns)
		pool.SetConnMaxLifetime(cfg.connMaxLifetime)
		pool.SetConnMaxIdleTime(cfg.connMaxIdleTime)
	}
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, err
	}
	return &node{role: role, db: bun.NewDB(pool, drv.BunDialect())}, nil
}

func (n *node) ping(ctx context.Context) error {
	if err := n.db.PingContext(ctx); err != nil {
		return fmt.Errorf("%s: %w", n.role, err)
	}
	return nil
}

func (p *provider) route(ctx context.Context, opts []Option) *node {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.replica {
		return p.reader(ctx)
	}
	return p.master
}

func (p *provider) reader(ctx context.Context) *node {
	if len(p.replicas) == 0 || trackerFrom(ctx).useWriter(p) {
		return p.master
	}
	return p.replicas[(p.rr.Add(1)-1)%uint64(len(p.replicas))]
}

// Bun builders and sql.Row defer errors until execution or Scan. A rejecting
// connector preserves those contracts without exposing a live parent transaction.
type expiredConnector struct{}

func (expiredConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, ErrTransactionEnded
}
func (expiredConnector) Driver() driver.Driver            { return expiredConnector{} }
func (expiredConnector) Open(string) (driver.Conn, error) { return nil, ErrTransactionEnded }

// Reuse the initialized dialect without probing server features again.
type initializedDialect struct{ schema.Dialect }

func (initializedDialect) Init(*sql.DB) {}

func expiredDB(dialect schema.Dialect) *bun.DB {
	return bun.NewDB(sql.OpenDB(expiredConnector{}), initializedDialect{dialect})
}
