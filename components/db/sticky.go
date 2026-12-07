package db

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

type writeTrackerKey struct{}

type writeTracker struct {
	mu    sync.Mutex
	pools map[*provider]bool
}

// A nil provider marks all providers for ReadFromWriter.
func (w *writeTracker) mark(p *provider) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pools[p] = true
}

func (w *writeTracker) useWriter(p *provider) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pools[nil] || w.pools[p]
}

func writeTrackerFrom(ctx context.Context) *writeTracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(writeTrackerKey{}).(*writeTracker)
	return t
}

// TrackWrites returns a copy of ctx that tracks which [Provider] instances have
// committed writes during the current unit of work (such as an HTTP request).
// Subsequent reads on those providers automatically route to the primary via
// dbresolver.Write, avoiding read-replica lag without calling [WithMaster] on
// every query. Repeated calls on the same context share a tracker.
// Writes inside [Provider.TX] become visible to the tracker after the outer
// commit. For an externally managed transaction, call [ReadFromWriter] after commit.
// Raw queries that return rows may switch to the writer before the caller
// consumes the rows, since a driver can report an error only during Scan.
// TrackWrites 返回携带写追踪器的 ctx，记录当前工作单元（如一次 HTTP 请求）内发生过
// 成功写入的 [Provider]，后续同一请求对该库的读自动路由到主库（dbresolver.Write）。
// 同一上下文重复调用会复用追踪器。[Provider.TX] 内的写入在最外层提交后才触发读主。
// 外部事务由其所有者在成功提交后调用 [ReadFromWriter]。
// 返回行的原生 SQL 可能在 Scan 时才报错，此时追踪器可能已选择主库。
//
// 在返回 (*User, error) 的请求处理函数中，将同一个 ctx 传给后续读写：
//
//	ctx := db.TrackWrites(r.Context())
//	if err := users.Create(ctx, &user); err != nil {
//		return nil, err
//	}
//	return users.Get(ctx, where.F("tenant_id", user.TenantID, "id", user.ID))
func TrackWrites(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if writeTrackerFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, writeTrackerKey{}, &writeTracker{pools: make(map[*provider]bool)})
}

// ReadFromWriter forces all subsequent reads on every [Provider] using the
// returned context to route to the primary writer instead of read replicas.
// If ctx already carries a tracker from [TrackWrites], it marks it in place.
// ReadFromWriter 强制当前工作单元后续所有 [Provider] 的读都走主库。
// 若 ctx 已由 [TrackWrites] 开启追踪，则原地标记；否则创建新追踪器并返回。
//
// 例如，在一次请求内从主库读取用户：
//
//	ctx := db.ReadFromWriter(r.Context())
//	return users.Get(ctx, where.F("tenant_id", tenantID, "id", id))
func ReadFromWriter(ctx context.Context) context.Context {
	ctx = TrackWrites(ctx)
	writeTrackerFrom(ctx).mark(nil)
	return ctx
}

func (p *provider) registerWriteCallbacks() error {
	cb := p.db.Callback()
	const name = "gala:track_writes"
	return errors.Join(
		cb.Create().After("gorm:commit_or_rollback_transaction").Register(name, p.afterWrite),
		cb.Update().After("gorm:commit_or_rollback_transaction").Register(name, p.afterWrite),
		cb.Delete().After("gorm:commit_or_rollback_transaction").Register(name, p.afterWrite),
		cb.Raw().Before("gorm:raw").Register("gala:read_from_writer", p.routeRead),
		cb.Row().Before("gorm:row").Register("gala:read_from_writer", p.routeRead),
		cb.Query().Before("gorm:query").Register("gala:read_from_writer", p.routeRead),
		cb.Raw().After("gorm:raw").Register(name, p.afterSQL),
		cb.Row().After("gorm:row").Register(name, p.afterSQL),
		cb.Query().After("gorm:query").Register(name, p.afterSQL),
	)
}

// GORM can reuse a session or build a fresh statement for a generic query.
// Resolve the request's preference on the statement that will actually run.
func (p *provider) routeRead(tx *gorm.DB) {
	tracker := writeTrackerFrom(tx.Statement.Context)
	if tracker == nil {
		return
	}
	raw := tx.Statement.SQL.String()
	if tracker.useWriter(p) || (raw != "" && !isReadOnlySQL(raw)) {
		dbresolver.Write.ModifyStatement(tx.Statement)
	}
}

// Treat unrecognized SQL conservatively. Savepoint commands are emitted by
// GORM itself and must not promote a read-only transaction to the writer.
var readSQL = regexp.MustCompile(`(?i)^[[:space:](]*(?:select\b|savepoint\b|release\b|rollback\b)`)
var writerSQL = regexp.MustCompile(`(?i)\b(?:into|for\s+(?:(?:no\s+)?key\s+)?(?:update|share)|lock\s+in\s+share\s+mode)\b`)

func isReadOnlySQL(sql string) bool {
	sql = strings.TrimRight(sql, "; \t\r\n")
	return readSQL.MatchString(sql) && !strings.Contains(sql, ";") && !writerSQL.MatchString(sql)
}

func (p *provider) afterSQL(tx *gorm.DB) {
	if writeTrackerFrom(tx.Statement.Context) == nil {
		return
	}
	statement := tx.Statement.SQL.String()
	if statement == "" || isReadOnlySQL(statement) {
		return
	}
	if row, ok := tx.Statement.Dest.(*sql.Row); ok && row.Err() != nil {
		return
	}
	p.afterWrite(tx)
}

func (p *provider) afterWrite(tx *gorm.DB) {
	tracker := writeTrackerFrom(tx.Statement.Context)
	if tracker == nil || tx.DryRun {
		return
	}
	// Scanning RETURNING rows or running an after-hook can fail after SQL
	// changed rows. GORM rolls those changes back if it started a transaction.
	if tx.Error != nil {
		_, rolledBack := tx.InstanceGet("gorm:started_transaction")
		if rolledBack || tx.RowsAffected <= 0 {
			return
		}
	}
	if pool := transactionPool(tx); pool != nil {
		node := p.findTx(tx.Statement.Context)
		if node == nil || !node.managed || !sameTransaction(pool, node.tx) {
			return // Only the transaction owner can observe the commit.
		}
		node.mu.Lock()
		defer node.mu.Unlock()
		if node.effects != nil {
			node.effects.markWrite(tracker)
		}
		return
	}
	tracker.mark(p)
}
