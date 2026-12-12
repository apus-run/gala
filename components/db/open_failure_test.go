package db_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db"
)

type conflictingReadOrder struct{}

func (conflictingReadOrder) Apply(*gorm.Config) error { return nil }

func (conflictingReadOrder) AfterInitialize(g *gorm.DB) error {
	// The provider must route reads before gorm:query. Simulate a plugin
	// requiring the opposite order on an otherwise functional connection.
	return g.Callback().Query().After("gorm:query").Before("gala:read_from_writer").
		Register("test:after_query", func(*gorm.DB) {})
}

func TestOpenClosesPoolOnCallbackConflict(t *testing.T) {
	pool, err := sql.Open(sqlite.DriverName, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, pool.PingContext(t.Context()))
	p, err := db.NewDB(sqlite.Dialector{Conn: pool}, &gorm.Config{Logger: logger.Discard}, conflictingReadOrder{})
	require.ErrorContains(t, err, "conflicting callback")
	require.Nil(t, p)
	require.Error(t, pool.PingContext(t.Context()), "provider must close its pool on startup failure")
}
