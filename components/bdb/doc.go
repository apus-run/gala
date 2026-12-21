// Package bdb provides context-scoped Bun and database/sql sessions.
//
// NewDB opens a primary and optional replicas. Provider.DB returns a Bun
// session, and Provider.SQL returns an executor suitable for sqlc. WithReplica
// opts into replica reads. TrackWrites pins reads to the primary after a write.
//
// Provider.TX and TxValue share one *sql.Tx across both APIs. Nested calls on
// the same provider use savepoints. Pass the callback context to both lookup
// and execution. Reusing a completed scope returns ErrTransactionEnded.
// Use AfterCommit for actions that depend on the outermost commit.
//
// The page and migrate packages provide sorted pagination and embedded SQL
// migrations. Concrete drivers live in driver/postgres, driver/mysql and
// driver/sqlite, each with its own Go module.
package bdb
