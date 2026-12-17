package store_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/gala/components/authn/store"
	"github.com/apus-run/gala/components/authn/store/memory"
	"github.com/apus-run/gala/components/authn/store/mysql"
	"github.com/apus-run/gala/components/authn/store/postgres"
	redistore "github.com/apus-run/gala/components/authn/store/redis"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestMemoryStoreContract(t *testing.T) {
	runSessionContract(t, func(*testing.T) (store.SessionStorer, func(time.Duration)) {
		return memory.NewStore(), time.Sleep
	})
}

func TestRedisStoreContract(t *testing.T) {
	runSessionContract(t, func(t *testing.T) (store.SessionStorer, func(time.Duration)) {
		addr, advance := os.Getenv("AUTHN_REDIS_ADDR"), time.Sleep
		if addr == "" {
			server := miniredis.RunT(t)
			addr, advance = server.Addr(), server.FastForward
		}
		client := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { _ = client.Close() })
		s := redistore.NewStore(client, "contract:"+rand.Text()+":")
		t.Cleanup(func() { require.NoError(t, s.DeleteSession(context.Background(), "sid")) })
		return s, advance
	})
}

func runSessionContract(t *testing.T, open func(*testing.T) (store.SessionStorer, func(time.Duration))) {
	t.Helper()
	ctx := t.Context()

	t.Run("create is compare-and-set", func(t *testing.T) {
		s, _ := open(t)
		ok, err := s.CreateSession(ctx, "sid", "g1", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)

		ok, err = s.CreateSession(ctx, "sid", "g2", time.Minute)
		require.NoError(t, err)
		require.False(t, ok, "a live session must not be overwritten")

		ok, err = s.MatchSession(ctx, "sid", "g1")
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = s.MatchSession(ctx, "sid", "g2")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = s.MatchSession(ctx, "missing", "g1")
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("rotate is compare-and-set", func(t *testing.T) {
		s, _ := open(t)
		_, err := s.CreateSession(ctx, "sid", "g1", time.Minute)
		require.NoError(t, err)

		ok, err := s.RotateSession(ctx, "sid", "stale", "g2", time.Minute)
		require.NoError(t, err)
		require.False(t, ok, "a stale generation must not rotate")
		ok, err = s.MatchSession(ctx, "sid", "g1")
		require.NoError(t, err)
		require.True(t, ok, "a failed rotation must leave the current generation intact")

		ok, err = s.RotateSession(ctx, "sid", "g1", "g2", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = s.MatchSession(ctx, "sid", "g1")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = s.MatchSession(ctx, "sid", "g2")
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("deleted sessions are not resurrected", func(t *testing.T) {
		s, _ := open(t)
		_, err := s.CreateSession(ctx, "sid", "g1", time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.DeleteSession(ctx, "sid"))
		require.NoError(t, s.DeleteSession(ctx, "sid"), "delete must be idempotent")

		ok, err := s.MatchSession(ctx, "sid", "g1")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = s.RotateSession(ctx, "sid", "g1", "g2", time.Minute)
		require.NoError(t, err)
		require.False(t, ok, "rotation must not recreate a deleted session")

		// A genuinely new session with the same id may be created.
		ok, err = s.CreateSession(ctx, "sid", "g3", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("expired sessions are not resurrected", func(t *testing.T) {
		s, advance := open(t)
		created, err := s.CreateSession(ctx, "sid", "g1", 20*time.Millisecond)
		require.NoError(t, err)
		require.True(t, created)
		advance(80 * time.Millisecond)

		ok, err := s.MatchSession(ctx, "sid", "g1")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = s.RotateSession(ctx, "sid", "g1", "g2", time.Minute)
		require.NoError(t, err)
		require.False(t, ok)
		created, err = s.CreateSession(ctx, "sid", "fresh", time.Minute)
		require.NoError(t, err)
		require.True(t, created)
		ok, err = s.MatchSession(ctx, "sid", "fresh")
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("invalid ttl is rejected", func(t *testing.T) {
		s, _ := open(t)
		_, err := s.CreateSession(ctx, "sid", "g1", 0)
		require.ErrorIs(t, err, store.ErrInvalidTTL)
		_, err = s.RotateSession(ctx, "sid", "g1", "g2", 0)
		require.ErrorIs(t, err, store.ErrTTLTooSmall)
	})

	t.Run("concurrent rotation has one winner", func(t *testing.T) {
		s, _ := open(t)
		created, err := s.CreateSession(ctx, "sid", "g0", time.Minute)
		require.NoError(t, err)
		require.True(t, created)

		start := make(chan struct{})
		var winners [16]bool
		var wg sync.WaitGroup
		for i := range winners {
			wg.Go(func() {
				<-start
				ok, err := s.RotateSession(ctx, "sid", "g0", fmt.Sprintf("next-%d", i), time.Minute)
				if err != nil {
					t.Errorf("rotate %d: %v", i, err)
				}
				winners[i] = ok
			})
		}
		close(start)
		wg.Wait()
		var won []int
		for i, ok := range winners {
			if ok {
				won = append(won, i)
			}
		}
		require.Len(t, won, 1)
		matched, err := s.MatchSession(ctx, "sid", fmt.Sprintf("next-%d", won[0]))
		require.NoError(t, err)
		require.True(t, matched, "winning generation was not persisted")
	})
}

type sqlStore interface {
	store.Storer
	store.SessionStorer
	Migrate(context.Context) error
	DeleteExpired(context.Context) (int64, error)
}

func TestSQLStores(t *testing.T) {
	for _, backend := range []struct {
		name, env string
		open      func(*testing.T, string, string) sqlStore
	}{
		{"mysql", "AUTHN_MYSQL_DSN", openMySQL},
		{"postgres", "AUTHN_POSTGRES_DSN", openPostgres},
	} {
		t.Run(backend.name, func(t *testing.T) {
			dsn := os.Getenv(backend.env)
			if dsn == "" {
				t.Skipf("%s is unset", backend.env)
			}
			open := func(t *testing.T, prefix string) sqlStore {
				t.Helper()
				s := backend.open(t, dsn, prefix)
				require.NoError(t, s.Migrate(t.Context()))
				return s
			}
			runSessionContract(t, func(t *testing.T) (store.SessionStorer, func(time.Duration)) {
				return open(t, "authn_"), time.Sleep
			})
			t.Run("empty prefix and repeated migration", func(t *testing.T) {
				s := open(t, "")
				ctx := t.Context()
				require.NoError(t, s.Migrate(ctx))
				created, err := s.CreateSession(ctx, "sid", "g1", time.Minute)
				require.NoError(t, err)
				require.True(t, created)
				require.NoError(t, s.DeleteSession(ctx, "sid"))
			})
			t.Run("revocation and caller-owned connection", func(t *testing.T) {
				s := open(t, "authn_")
				ctx := t.Context()
				require.NoError(t, s.Set(ctx, "tok", "1", time.Minute))
				require.NoError(t, s.Close())
				for token, want := range map[string]bool{"tok": true, "other": false} {
					found, err := s.Check(ctx, token)
					require.NoError(t, err)
					require.Equal(t, want, found)
				}
				for _, want := range []bool{true, false} {
					deleted, err := s.Delete(ctx, "tok")
					require.NoError(t, err)
					require.Equal(t, want, deleted)
				}
				found, err := s.Check(ctx, "tok")
				require.NoError(t, err)
				require.False(t, found)
			})
			t.Run("prune expired rows in both tables", func(t *testing.T) {
				s := open(t, "authn_")
				ctx := t.Context()
				require.NoError(t, s.Set(ctx, "revoked", "1", time.Millisecond))
				_, err := s.CreateSession(ctx, "sid", "g", time.Millisecond)
				require.NoError(t, err)
				time.Sleep(10 * time.Millisecond)
				n, err := s.DeleteExpired(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 2, n)
			})
		})
	}
}

// Use a fresh database for every case. MySQL reports an unchanged duplicate
// as zero affected rows only when ClientFoundRows is disabled.
func openMySQL(t *testing.T, dsn, prefix string) sqlStore {
	t.Helper()
	cfg, err := gomysql.ParseDSN(dsn)
	require.NoError(t, err)
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { admin.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg.DBName = fmt.Sprintf("authn_test_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(ctx, "CREATE DATABASE "+cfg.DBName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.DBName)
		require.NoError(t, err)
	})
	cfg.ClientFoundRows = false
	db, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	s, err := mysql.NewStore(db, prefix)
	require.NoError(t, err)
	return s
}

// Set search_path on every pooled connection so concurrent rotations can race.
func openPostgres(t *testing.T, dsn, prefix string) sqlStore {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg.Copy())
	t.Cleanup(func() { admin.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	schema := fmt.Sprintf("authn_test_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	s, err := postgres.NewStore(db, prefix)
	require.NoError(t, err)
	return s
}
