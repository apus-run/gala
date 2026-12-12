package db

import (
	"bytes"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/apus-run/gala/components/db/jsonexpr"
	"github.com/apus-run/gala/pkg/sqljson"
)

func TestParameterizedSQLLogs(t *testing.T) {
	ctx := t.Context()
	p, err := NewDB(sqlite.Open(":memory:"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	for _, session := range []*gorm.DB{p.DB(ctx), p.DB(ctx, Debug())} {
		filter, ok := session.Logger.(gorm.ParamsFilter)
		require.True(t, ok)
		query, args := filter.ParamsFilter(ctx, "SELECT ?", "private")
		require.Equal(t, "SELECT ?", query)
		require.Empty(t, args)
	}
}

func TestCustomLoggerDoesNotExpandBindings(t *testing.T) {
	for _, level := range []logger.LogLevel{logger.Info, logger.Warn, logger.Error} {
		var out bytes.Buffer
		cfg := &gorm.Config{Logger: logger.New(log.New(&out, "", 0), logger.Config{
			SlowThreshold: time.Nanosecond, LogLevel: level,
		})}
		p, err := NewDB(sqlite.Open(":memory:"), cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		g := p.DB(t.Context())
		require.NoError(t, g.Exec("CREATE TABLE docs (id INTEGER PRIMARY KEY, data JSON)").Error)
		body := sqljson.Raw(`{"token":"private-body"}`)
		insert := "INSERT INTO docs (id, data) VALUES (?, ?)"
		require.NoError(t, g.Exec(insert, 1, body).Error)
		require.ErrorIs(t, g.Exec(insert, 1, body).Error, gorm.ErrDuplicatedKey)
		require.Contains(t, out.String(), "INSERT INTO docs")
		require.NoError(t, g.Debug().Table("docs").Where("id = ?", 1).
			Update("data", jsonexpr.At("data", "token").Set("private-path")).Error)
		require.Contains(t, out.String(), "UPDATE")
		require.NotContains(t, out.String(), "private-")
		var stored string
		require.NoError(t, g.Raw("SELECT data FROM docs").Scan(&stored).Error)
		require.Contains(t, stored, "private-path")
	}
}
