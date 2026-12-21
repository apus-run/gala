package bdb

import (
	"database/sql/driver"

	"github.com/uptrace/bun/schema"
)

// Dialect identifies the SQL database engine.
type Dialect string

const (
	DialectPostgres Dialect = "postgres"
	DialectMySQL    Dialect = "mysql"
	DialectSQLite   Dialect = "sqlite"
)

// Driver decouples the core bdb module from concrete SQL drivers
// (pgx, go-sql-driver/mysql, modernc.org/sqlite) and bun dialects.
//
// Dialect-specific knobs (e.g., SQLite WAL/busy_timeout, pgx query exec mode,
// MySQL DSN flags) belong inside each driver sub-module's constructor rather
// than leaking into the core pool configuration.
type Driver interface {
	// Dialect returns the dialect identifier.
	Dialect() Dialect
	// BunDialect returns the corresponding uptrace/bun schema.Dialect.
	BunDialect() schema.Dialect
	// OpenConnector creates a driver.Connector for dsn.
	// Any per-connection setup (such as SQLite PRAGMAs) should happen inside
	// the returned connector's Connect method so every pooled connection receives it.
	OpenConnector(dsn string) (driver.Connector, error)
}
