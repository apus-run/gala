package sqlite

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/gala/components/bdb"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	"github.com/uptrace/bun/schema"
	modernsqlite "modernc.org/sqlite"
)

var _ bdb.Driver = (*Driver)(nil)

// Option configures a SQLite driver.
type Option func(*Driver)

const defaultBusyTimeout = 5 * time.Second

// Driver adapts modernc.org/sqlite to bdb's SQLite dialect.
type Driver struct {
	busyTimeout time.Duration
	wal         bool
	foreignKeys bool
}

func WithBusyTimeout(timeout time.Duration) Option {
	return func(d *Driver) { d.busyTimeout = timeout }
}

func WithWAL(enabled bool) Option {
	return func(d *Driver) { d.wal = enabled }
}

func WithForeignKeys(enabled bool) Option {
	return func(d *Driver) { d.foreignKeys = enabled }
}

// New creates a SQLite driver with the supplied options.
func New(opts ...Option) *Driver {
	d := &Driver{
		busyTimeout: defaultBusyTimeout,
		wal:         true,
		foreignKeys: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

func (d *Driver) Dialect() bdb.Dialect       { return bdb.DialectSQLite }
func (d *Driver) BunDialect() schema.Dialect { return sqlitedialect.New() }

func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	base, err := modernsqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}

	var pragmas []string
	if d.foreignKeys {
		pragmas = append(pragmas, "PRAGMA foreign_keys = ON")
	}
	if ms := d.busyTimeout.Milliseconds(); ms > 0 {
		pragmas = append(pragmas, fmt.Sprintf("PRAGMA busy_timeout = %d", ms))
	}
	isMem := strings.Contains(dsn, ":memory:")
	isRO := strings.Contains(dsn, "mode=ro")
	if !isMem && !isRO {
		if d.wal {
			pragmas = append(pragmas, "PRAGMA journal_mode = WAL")
		}
		pragmas = append(pragmas, "PRAGMA synchronous = NORMAL")
	}

	return &sqliteConnector{Connector: base, pragmas: pragmas}, nil
}

type sqliteConnector struct {
	driver.Connector
	pragmas []string
}

// SQLite can roll back a whole transaction while reporting only a statement
// error to database/sql. The callback must not re-enter the connection.
func (c *sqliteConnector) WatchRollback(conn driver.Conn, notify func()) error {
	hooks, ok := conn.(modernsqlite.HookRegisterer)
	if !ok {
		return fmt.Errorf("bdb/sqlite: %T lacks rollback hook support", conn)
	}
	hooks.RegisterRollbackHook(notify)
	return nil
}

func (c *sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if execer, ok := conn.(driver.ExecerContext); ok {
		for _, stmt := range c.pragmas {
			if _, err := execer.ExecContext(ctx, stmt, nil); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("bdb/sqlite: %s: %w", stmt, err)
			}
		}
	}
	return conn, nil
}
