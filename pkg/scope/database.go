// 请求入口为每个逻辑库登记一次写入跟踪，仓储沿用返回的 ctx 和同一个键查询。
// 跨请求的 session 读写共用稳定的“命名空间:名字”。共用主库连接池的仓储也可
// 在当前工作单元中按 *sql.DB 跟踪。

package scope

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
)

// databaseWritesTableKey identifies the work unit's map of database identifiers to trackers.
type databaseWritesTableKey struct{}

// DatabaseKey identifies a database when registering or looking up a tracker.
// Repositories tracking the same logical database share a stable "namespace:name"
// string such as "commerce:orders". A *sql.DB identifies one pool within a work unit.
type DatabaseKey interface {
	string | *sql.DB
}

// DatabaseWrites holds the entry-time read preference and the committed-write
// flag for one logical database in one work unit. Its methods are safe to call
// concurrently and on a nil receiver.
type DatabaseWrites struct {
	readFromWriter bool
	written        atomic.Bool
}

// WatchDatabaseWrites enables tracking for database, creating a work unit if
// needed. Use a stable "namespace:name" key such as "commerce:orders"
// across independent pools for the same logical database, or pass the same
// *sql.DB to track by pool identity. The first call per key sets its read
// preference. A nil *sql.DB skips tracking and returns the original context.
func WatchDatabaseWrites[K DatabaseKey](ctx context.Context, database K, readFromWriter bool) (context.Context, *DatabaseWrites) {
	if any(database) == (*sql.DB)(nil) {
		return ctx, nil
	}
	ctx = Ensure(ctx)
	databases, _ := unitFrom(ctx).cache.LoadOrStore(databaseWritesTableKey{}, new(sync.Map))
	writes, _ := databases.(*sync.Map).LoadOrStore(database, &DatabaseWrites{readFromWriter: readFromWriter})
	return ctx, writes.(*DatabaseWrites)
}

// DatabaseWritesFor returns the current unit's tracker for database, or nil if
// tracking has not been enabled for that exact "namespace:name" key or pool.
func DatabaseWritesFor[K DatabaseKey](ctx context.Context, database K) *DatabaseWrites {
	databases, ok := Load[*sync.Map](ctx, databaseWritesTableKey{})
	if !ok {
		return nil
	}
	writes, ok := databases.Load(database)
	if !ok {
		return nil
	}
	return writes.(*DatabaseWrites)
}

// ReadFromWriter reports whether the request started with a primary-read preference.
func (w *DatabaseWrites) ReadFromWriter() bool {
	return w != nil && w.readFromWriter
}

// Written reports whether a caller marked a committed write in this work unit.
func (w *DatabaseWrites) Written() bool {
	return w != nil && w.written.Load()
}

// MarkWritten records a successful autocommit write or a write committed by
// the outermost transaction. Repeated calls have the same effect.
func (w *DatabaseWrites) MarkWritten() {
	if w != nil {
		w.written.Store(true)
	}
}
