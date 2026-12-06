// Package store defines the persistence contract for workflows.
package store

import (
	"context"
	"time"
)

// CommandStore applies each command atomically, including its related rows.
type CommandStore interface {
	Create(ctx context.Context, req CreateRequest) (CreateResult, error)
	Signal(ctx context.Context, req SignalRequest) (SignalResult, error)
	Cancel(ctx context.Context, req CancelRequest) (bool, error)
	Retry(ctx context.Context, req RetryRequest) (bool, error)
}

type QueryStore interface {
	Find(ctx context.Context, id RunID) (RunRecord, bool, error)
	List(ctx context.Context, filter Filter) (RunPage, error)
	Journal(ctx context.Context, id RunID, page PageRequest) (JournalPage, error)
	WaitingFor(ctx context.Context, token string) (WaitRecord, bool, error)
}

// ExecutionStore fences every execution write with the current, unexpired lease.
// Claim returns the lease and replay snapshot atomically.
type ExecutionStore interface {
	Claim(ctx context.Context, req ClaimRequest) (Claim, error)
	Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error)
	Record(ctx context.Context, lease Lease, entry Entry) error
	// Wait records the wait, receipt, or timeout in the same transaction as token ownership.
	Wait(ctx context.Context, lease Lease, req WaitRequest) (WaitResult, error)
	SetAttribute(ctx context.Context, lease Lease, key, value string) error
	Finish(ctx context.Context, lease Lease, outcome Outcome) (FinishResult, error)
}

type DueScanner interface {
	// Due applies the filter and eligibility predicates before the positive batch limit.
	Due(ctx context.Context, req DueRequest) ([]DueRun, error)
}

type Pruner interface {
	// Prune removes one bounded batch by rechecking eligibility and deleting related data atomically.
	Prune(ctx context.Context, req PruneRequest) (int64, error)
}

type ClientStore interface {
	CommandStore
	QueryStore
}

// SignalTargetStore lets a transactional store resolve the codec for a live run
// without declaring it absent based on an older read snapshot. Signal still
// checks ownership and run state in the write transaction.
type SignalTargetStore interface {
	SignalCodecID(ctx context.Context, id RunID) (codecID string, active bool, err error)
}

type WorkerStore interface {
	ExecutionStore
	DueScanner
}

// CommitScheduler schedules a best-effort callback after an enclosing transaction,
// or invokes it immediately when the command already committed.
type CommitScheduler interface {
	AfterCommit(ctx context.Context, notify func(context.Context))
}
