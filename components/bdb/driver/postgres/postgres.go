package postgres

import (
	"database/sql/driver"

	"github.com/apus-run/gala/components/bdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/schema"
)

var _ bdb.Driver = (*Driver)(nil)

// Option configures a PostgreSQL driver.
type Option func(*Driver)

// Driver adapts pgx to bdb's PostgreSQL dialect.
type Driver struct {
	queryExecMode *pgx.QueryExecMode
}

// WithQueryExecMode overrides pgx query execution mode (e.g., pgx.QueryExecModeSimpleProtocol for PgBouncer).
func WithQueryExecMode(mode pgx.QueryExecMode) Option {
	return func(d *Driver) { d.queryExecMode = &mode }
}

// New creates a PostgreSQL driver with the supplied options.
func New(opts ...Option) *Driver {
	d := &Driver{}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

func (d *Driver) Dialect() bdb.Dialect       { return bdb.DialectPostgres }
func (d *Driver) BunDialect() schema.Dialect { return pgdialect.New() }

func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if d.queryExecMode != nil {
		cfg.DefaultQueryExecMode = *d.queryExecMode
	}
	return stdlib.GetConnector(*cfg), nil
}
