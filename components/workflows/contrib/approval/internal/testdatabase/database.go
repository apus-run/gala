// Package testdatabase opens a disposable database for approval integration tests.
package testdatabase

import (
	"crypto/rand"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open uses a private PostgreSQL schema when WORKFLOWS_APPROVAL_POSTGRES_DSN
// is set. The SQLite concurrent variant uses a temporary WAL database so
// two real transactions can coexist.
func Open(t *testing.T, concurrent bool) *gorm.DB {
	t.Helper()
	db, _ := open(t, concurrent)
	return db
}

// Connection identifies the same disposable database to a child process.
type Connection struct {
	Dialect string
	DSN     string
}

func (c Connection) Open() (*gorm.DB, error) {
	if c.Dialect == "postgres" {
		return gorm.Open(postgres.Open(c.DSN), config())
	}
	return gorm.Open(sqlite.Open(c.DSN), config())
}

// OpenPersistent always uses a database that survives the worker process.
func OpenPersistent(t *testing.T) (*gorm.DB, Connection) {
	t.Helper()
	return open(t, true)
}

func open(t *testing.T, concurrent bool) (*gorm.DB, Connection) {
	t.Helper()
	if dsn := os.Getenv("WORKFLOWS_APPROVAL_POSTGRES_DSN"); dsn != "" {
		return postgresDB(t, dsn)
	}
	dsn := "file::memory:?_pragma=foreign_keys(1)"
	if concurrent {
		query := url.Values{"_pragma": {"foreign_keys(1)", "busy_timeout(5000)"}}
		dsn = (&url.URL{Scheme: "file", Path: filepath.Join(t.TempDir(), "approval.db"), RawQuery: query.Encode()}).String()
	}
	conn := Connection{Dialect: "sqlite", DSN: dsn}
	db, err := conn.Open()
	check(t, err)
	pool, err := db.DB()
	check(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	if concurrent {
		check(t, db.Exec("PRAGMA journal_mode = WAL").Error)
		pool.SetMaxOpenConns(3)
	} else {
		pool.SetMaxOpenConns(1)
	}
	return db, conn
}

func postgresDB(t *testing.T, dsn string) (*gorm.DB, Connection) {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("WORKFLOWS_APPROVAL_POSTGRES_DSN must be a PostgreSQL URL")
	}
	admin, err := gorm.Open(postgres.Open(dsn), config())
	check(t, err)
	adminPool, err := admin.DB()
	check(t, err)
	t.Cleanup(func() { _ = adminPool.Close() })
	schema := "approval_test_" + strings.ToLower(rand.Text())
	check(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { check(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
	params := parsed.Query()
	params.Set("search_path", schema)
	parsed.RawQuery = params.Encode()
	conn := Connection{Dialect: "postgres", DSN: parsed.String()}
	db, err := conn.Open()
	check(t, err)
	pool, err := db.DB()
	check(t, err)
	pool.SetMaxOpenConns(3)
	t.Cleanup(func() { _ = pool.Close() })
	return db, conn
}

func config() *gorm.Config { return &gorm.Config{Logger: logger.Discard} }

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
