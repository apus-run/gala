package store

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type RunID string

type DefinitionKey struct {
	Name    string
	Version uint32
}

func (k DefinitionKey) Valid() bool {
	return strings.TrimSpace(k.Name) != "" && k.Version > 0
}

func (k DefinitionKey) String() string {
	return k.Name + "@" + strconv.FormatUint(uint64(k.Version), 10)
}

type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusWaiting   Status = "waiting"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

func (s Status) Ended() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

type UniqueKey struct {
	Value           string
	KeepAfterFinish bool
}

type CreateRequest struct {
	RunID      RunID
	Definition DefinitionKey
	Queue      string
	CodecID    string
	Input      []byte
	Metadata   map[string]string
	Attributes map[string]string
	Tokens     []string
	Unique     UniqueKey
	PurgeData  bool
	CreatedAt  time.Time
	WakeAt     time.Time
}

type CreateResult struct {
	Run     DueRun
	Created bool
}

type RunRecord struct {
	ID          RunID
	Definition  DefinitionKey
	Queue       string
	Status      Status
	CodecID     string
	Input       []byte
	Output      []byte
	Error       string
	Metadata    map[string]string
	Attributes  map[string]string
	Unique      UniqueKey
	PurgeData   bool
	Purged      bool
	ContinuedTo RunID
	CreatedAt   time.Time
	WakeAt      time.Time
	RetryAt     time.Time // Infrastructure backoff applies to timer and signal wakeups.
	FinishedAt  time.Time
}

type WorkerFilter struct {
	Queues      []string
	Definitions []DefinitionKey
}

func (f WorkerFilter) Matches(key DefinitionKey, queue string) bool {
	return slices.Contains(f.Definitions, key) && (len(f.Queues) == 0 || slices.Contains(f.Queues, queue))
}

type ClaimRequest struct {
	RunID      RunID
	Filter     WorkerFilter
	LogicalNow time.Time
	TTL        time.Duration
}

type DueRequest struct {
	Filter     WorkerFilter
	LogicalNow time.Time
	Limit      int
}

type DueRun struct {
	ID         RunID
	Definition DefinitionKey
	Queue      string
	WakeAt     time.Time
}

func (r RunRecord) Target() DueRun {
	return DueRun{ID: r.ID, Definition: r.Definition, Queue: r.Queue, WakeAt: r.WakeAt}
}

type Lease struct {
	RunID     RunID
	Token     string
	Epoch     uint64
	ExpiresAt time.Time
}

func (l Lease) ValidFor(current Lease, now time.Time) bool {
	return l.RunID == current.RunID && l.Token != "" && l.Token == current.Token &&
		l.Epoch == current.Epoch && current.ExpiresAt.After(now)
}

type ClaimState uint8

const (
	ClaimUnknown ClaimState = iota
	ClaimAcquired
	ClaimNotDue
	ClaimHeld
	ClaimEnded
	ClaimUnsupported
)

type Claim struct {
	State   ClaimState
	Run     RunRecord
	Lease   Lease
	Entries []Entry
}

// Eligibility applies the same rules to a scan and to a locked claim.
func Eligibility(run RunRecord, lease Lease, ready bool, filter WorkerFilter, logicalNow, systemNow time.Time) ClaimState {
	switch {
	case run.Status.Ended():
		return ClaimEnded
	case !filter.Matches(run.Definition, run.Queue):
		return ClaimUnsupported
	case run.Status == StatusRunning:
		if lease.ExpiresAt.After(systemNow) {
			return ClaimHeld
		}
		return ClaimAcquired
	case run.Status == StatusWaiting && run.RetryAt.After(logicalNow):
		return ClaimNotDue
	case run.Status == StatusWaiting && ready:
		return ClaimAcquired
	case run.Status == StatusPending && !run.WakeAt.After(logicalNow):
		return ClaimAcquired
	case run.Status == StatusWaiting && !run.WakeAt.IsZero() && !run.WakeAt.After(logicalNow):
		return ClaimAcquired
	default:
		return ClaimNotDue
	}
}

type OperationKind string

const (
	OperationStep     OperationKind = "step"
	OperationSleep    OperationKind = "sleep"
	OperationClock    OperationKind = "clock"
	OperationID       OperationKind = "id"
	OperationWait     OperationKind = "wait"
	OperationInbox    OperationKind = "inbox"
	OperationParallel OperationKind = "parallel"
)

type OperationKey struct {
	Path string
	Kind OperationKind
	ID   string
}

func (k OperationKey) String() string {
	return strconv.Quote(k.Path) + "/" + string(k.Kind) + "/" + strconv.Quote(k.ID)
}

type EntryStatus string

const (
	EntryWaiting  EntryStatus = "waiting"
	EntryComplete EntryStatus = "completed"
	EntryFailed   EntryStatus = "failed"
	EntryTimedOut EntryStatus = "timed_out"
)

type Entry struct {
	Key        OperationKey
	Ordinal    uint64
	Status     EntryStatus
	Attempts   int
	Output     []byte
	Error      string
	WakeAt     time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	Token      string
	Reader     OperationKey
	Sequence   uint64
}

// ResolveWait applies a message or a timeout to a pending entry using its persisted deadline.
// A nil receivedAt means the requested sequence has no message yet.
func (e *Entry) ResolveWait(now time.Time, receivedAt *time.Time, payload []byte) {
	switch {
	case receivedAt != nil && (e.WakeAt.IsZero() || !receivedAt.After(e.WakeAt)):
		e.Status, e.Output, e.FinishedAt = EntryComplete, payload, now
	case !e.WakeAt.IsZero() && !now.Before(e.WakeAt):
		e.Status, e.FinishedAt = EntryTimedOut, now
	}
}

type WaitRequest struct {
	Key        OperationKey
	Token      string
	Reader     OperationKey
	Sequence   uint64
	LogicalNow time.Time
	Deadline   time.Time
}

type WaitState uint8

const (
	WaitUnknown WaitState = iota
	WaitPending
	WaitReady
	WaitTimedOut
)

type WaitResult struct {
	State WaitState
	Entry Entry
}

func WaitStateOf(e Entry) WaitState {
	switch e.Status {
	case EntryWaiting:
		return WaitPending
	case EntryComplete:
		return WaitReady
	case EntryTimedOut:
		return WaitTimedOut
	default:
		return WaitUnknown
	}
}

type WaitRecord struct {
	RunID    RunID
	Token    string
	Sequence uint64
	Deadline time.Time
}

type SignalRequest struct {
	RunID      RunID
	Token      string
	MessageID  string
	Payload    []byte
	ReceivedAt time.Time
}

type SignalKind uint8

const (
	SignalUnknown SignalKind = iota
	SignalStored
	SignalDuplicate
	SignalNoOwner
)

type SignalResult struct {
	Kind     SignalKind
	Run      DueRun
	Sequence uint64
	Ready    bool
}

type CancelRequest struct {
	RunID  RunID
	Reason string
	Now    time.Time
}

type RetryRequest struct {
	RunID RunID
	Now   time.Time
}

type OutcomeKind uint8

const (
	OutcomeUnknown OutcomeKind = iota
	OutcomeWaiting
	OutcomeCompleted
	OutcomeFailed
	OutcomeContinued
)

type Outcome struct {
	Kind         OutcomeKind
	Now          time.Time
	WakeAt       time.Time
	RetryBackoff bool // Delay all wakeups until WakeAt for a recoverable infrastructure error.
	Output       []byte
	Error        string
	Next         *CreateRequest
}

func (o Outcome) RetryAt() time.Time {
	if o.RetryBackoff {
		return o.WakeAt
	}
	return time.Time{}
}

type FinishResult struct {
	Status Status
	Wakeup *DueRun
}

type Filter struct {
	Definition DefinitionKey
	Queue      string
	Status     Status
	Attributes map[string]string
	AfterID    RunID
	Limit      int
}

type RunPage struct {
	Runs   []RunRecord
	NextID RunID
}

type PageRequest struct {
	After uint64
	Limit int
}

type JournalPage struct {
	Entries   []Entry
	NextAfter uint64
}

type PruneRequest struct {
	Before time.Time
	Limit  int
}

var (
	ErrLeaseLost = errors.New("workflows: execution lease lost")
	ErrInvalid   = errors.New("workflows: invalid store request")
	ErrReplay    = errors.New("workflows: invalid replay")
)

type UniqueConflictError struct {
	RunID      RunID
	Definition DefinitionKey
}

func (e *UniqueConflictError) Error() string {
	return fmt.Sprintf("workflows: unique key held by run %s (%s)", e.RunID, e.Definition)
}

type TokenOwnedError struct {
	Token string
	Owner RunID
}

func (e *TokenOwnedError) Error() string {
	return fmt.Sprintf("workflows: token %q held by run %s", e.Token, e.Owner)
}
