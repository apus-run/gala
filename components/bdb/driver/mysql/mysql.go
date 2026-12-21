package mysql

import (
	"database/sql/driver"

	"github.com/apus-run/gala/components/bdb"
	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun/dialect/mysqldialect"
	"github.com/uptrace/bun/schema"
)

var _ bdb.Driver = (*Driver)(nil)

// Option configures a MySQL driver.
type Option func(*Driver)

// Driver adapts go-sql-driver/mysql to bdb's MySQL dialect.
type Driver struct {
	interpolateParams *bool
}

func WithInterpolateParams(enabled bool) Option {
	return func(d *Driver) { d.interpolateParams = &enabled }
}

// New creates a MySQL driver with the supplied options.
func New(opts ...Option) *Driver {
	d := &Driver{}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

func (d *Driver) Dialect() bdb.Dialect       { return bdb.DialectMySQL }
func (d *Driver) BunDialect() schema.Dialect { return mysqldialect.New() }

func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	cfg, err := mysqldrv.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ParseTime = true
	if d.interpolateParams != nil {
		cfg.InterpolateParams = *d.interpolateParams
	}
	return mysqldrv.NewConnector(cfg)
}
