package postgres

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

type rotationDB struct {
	DB
	rows driver.RowsAffected
	args []any
}

func (db *rotationDB) ExecContext(_ context.Context, _ string, args ...any) (sql.Result, error) {
	db.args = args
	return db.rows, nil
}

func TestRotateSessionBoundary(t *testing.T) {
	db := &rotationDB{}
	s, err := NewStore(db, "")
	require.NoError(t, err)
	ctx := t.Context()
	_, err = s.RotateSession(ctx, "sid", "old", "new", time.Millisecond-time.Nanosecond)
	require.ErrorIs(t, err, store.ErrTTLTooSmall)
	require.Nil(t, db.args, "invalid TTL must not reach the database")

	ok, err := s.RotateSession(ctx, "sid", "old", "new", time.Millisecond)
	require.NoError(t, err)
	require.False(t, ok, "a conditional update matching no row lost the race")
	require.Len(t, db.args, 5)
	require.Equal(t, "new", db.args[0])
	require.Equal(t, []any{"sid", "old"}, db.args[2:4])
	require.Equal(t, time.Millisecond, db.args[1].(time.Time).Sub(db.args[4].(time.Time)))

	db.rows = 1
	ok, err = s.RotateSession(ctx, "sid", "old", "new", time.Millisecond)
	require.NoError(t, err)
	require.True(t, ok)
}
