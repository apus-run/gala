package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/authn/store"
	"github.com/stretchr/testify/require"
)

func TestInvalidTablePrefix(t *testing.T) {
	for _, prefix := range []string{"Bad_", "1bad", "bad-prefix", strings.Repeat("a", 25)} {
		_, err := NewStore(nil, prefix)
		require.Error(t, err, prefix)
	}
	_, err := NewStore(nil, "")
	require.NoError(t, err)
}

type insertDB struct {
	DB
	result sql.Result
}

func (db *insertDB) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return db.result, nil
}

func TestCreateSessionAffectedRows(t *testing.T) {
	db := &insertDB{}
	s, err := NewStore(db, "")
	require.NoError(t, err)
	ctx := t.Context()
	_, err = s.CreateSession(ctx, "sid", "g", 0)
	require.ErrorIs(t, err, store.ErrInvalidTTL)

	// ON DUPLICATE KEY UPDATE distinguishes a live row from an expired one.
	for _, tc := range []struct {
		rows    driver.RowsAffected
		created bool
	}{{0, false}, {1, true}, {2, true}} {
		db.result = tc.rows
		created, err := s.CreateSession(ctx, "sid", "g", time.Minute)
		require.NoError(t, err)
		require.Equal(t, tc.created, created, "affected rows = %d", tc.rows)
	}
	db.result = driver.ResultNoRows
	created, err := s.CreateSession(ctx, "sid", "g", time.Minute)
	require.Error(t, err)
	require.False(t, created)
}
