// Package memory implements the workflow store for tests and local execution.
package memory

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows/store"
)

type Store struct {
	mu     sync.Mutex
	now    func() time.Time
	runs   map[store.RunID]*runState
	unique map[uniqueKey]store.RunID
	owners map[string]store.RunID
}

var (
	_ store.ClientStore = (*Store)(nil)
	_ store.WorkerStore = (*Store)(nil)
	_ store.Pruner      = (*Store)(nil)
)

type uniqueKey struct{ definition, value string }

type runState struct {
	record  store.RunRecord
	lease   store.Lease
	entries map[store.OperationKey]store.Entry
	ordinal uint64
	claims  []string
	tokens  map[string]store.OperationKey // Owned tokens point to their pending journal entry, or the zero key when idle.
	inbox   map[string]*mailbox
}

type mailbox struct {
	byID     map[string]uint64
	messages []message
}

type message struct {
	value      []byte
	receivedAt time.Time
}

type Option func(*Store)

func WithSystemClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

func New(opts ...Option) *Store {
	s := &Store{
		now: time.Now, runs: make(map[store.RunID]*runState),
		unique: make(map[uniqueKey]store.RunID), owners: make(map[string]store.RunID),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Store) Create(ctx context.Context, req store.CreateRequest) (store.CreateResult, error) {
	if err := req.Validate(); err != nil {
		return store.CreateResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.CreateResult{}, err
	}
	if req.Unique.Value != "" {
		key := uniqueKey{req.Definition.Name, req.Unique.Value}
		if id := s.unique[key]; id != "" {
			run := s.runs[id].record
			if run.Definition != req.Definition {
				return store.CreateResult{}, &store.UniqueConflictError{RunID: id, Definition: run.Definition}
			}
			return store.CreateResult{Run: run.Target()}, nil
		}
	}
	if _, exists := s.runs[req.RunID]; exists {
		return store.CreateResult{}, fmt.Errorf("%w: duplicate run ID %s", store.ErrInvalid, req.RunID)
	}
	if err := s.canClaimTokens(req.RunID, req.Tokens); err != nil {
		return store.CreateResult{}, err
	}
	run := s.create(req)
	return store.CreateResult{Run: run.record.Target(), Created: true}, nil
}

func (s *Store) create(req store.CreateRequest) *runState {
	r := &runState{
		record: store.RunRecord{
			ID: req.RunID, Definition: req.Definition, Queue: req.Queue, CodecID: req.CodecID,
			Status: store.StatusPending, Input: bytes.Clone(req.Input), Metadata: maps.Clone(req.Metadata),
			Attributes: maps.Clone(req.Attributes), Unique: req.Unique, PurgeData: req.PurgeData,
			CreatedAt: req.CreatedAt, WakeAt: req.WakeAt,
		},
		claims:  slices.Clone(req.Tokens),
		entries: make(map[store.OperationKey]store.Entry), tokens: make(map[string]store.OperationKey),
		inbox: make(map[string]*mailbox),
	}
	s.runs[req.RunID] = r
	s.reserveKey(r)
	s.claimTokens(r, req.Tokens)
	return r
}

func (s *Store) canClaimTokens(owner store.RunID, tokens []string) error {
	for _, token := range tokens {
		if other := s.owners[token]; other != "" && other != owner {
			return &store.TokenOwnedError{Token: token, Owner: other}
		}
	}
	return nil
}

func (s *Store) claimTokens(r *runState, tokens []string) {
	for _, token := range tokens {
		r.tokens[token] = store.OperationKey{}
		s.owners[token] = r.record.ID
	}
}

func (s *Store) reserveKey(r *runState) {
	if r.record.Unique.Value != "" {
		s.unique[uniqueKey{r.record.Definition.Name, r.record.Unique.Value}] = r.record.ID
	}
}

func (s *Store) releaseKey(r *runState) {
	key := uniqueKey{r.record.Definition.Name, r.record.Unique.Value}
	if s.unique[key] == r.record.ID {
		delete(s.unique, key)
	}
}

func (s *Store) Signal(ctx context.Context, req store.SignalRequest) (store.SignalResult, error) {
	if err := req.Validate(); err != nil {
		return store.SignalResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.SignalResult{}, err
	}
	r := s.runs[req.RunID]
	if r == nil || r.record.Status.Ended() || s.owners[req.Token] != req.RunID {
		return store.SignalResult{Kind: store.SignalNoOwner}, nil
	}
	box := r.inbox[req.Token]
	if box == nil {
		box = &mailbox{byID: make(map[string]uint64)}
		r.inbox[req.Token] = box
	}

	kind := store.SignalDuplicate
	number, found := box.byID[req.MessageID]
	if !found {
		number = uint64(len(box.messages)) + 1
		box.byID[req.MessageID] = number
		box.messages = append(box.messages, message{value: bytes.Clone(req.Payload), receivedAt: req.ReceivedAt})
		kind = store.SignalStored
	}
	return store.SignalResult{
		Kind: kind, Run: r.record.Target(), Sequence: number,
		Ready: !r.record.RetryAt.After(req.ReceivedAt) && r.ready(req.Token),
	}, nil
}

func (s *Store) Cancel(ctx context.Context, req store.CancelRequest) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r := s.runs[req.RunID]
	if r == nil || r.record.Status.Ended() {
		return false, nil
	}
	s.end(r, store.StatusCancelled, nil, req.Reason, "", req.Now)
	return true, nil
}

func (s *Store) Retry(ctx context.Context, req store.RetryRequest) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r := s.runs[req.RunID]
	if r == nil || r.record.Status != store.StatusFailed || r.record.Purged {
		return false, nil
	}
	if r.record.Unique.Value != "" {
		key := uniqueKey{r.record.Definition.Name, r.record.Unique.Value}
		if id := s.unique[key]; id != "" && id != req.RunID {
			return false, &store.UniqueConflictError{RunID: id, Definition: s.runs[id].record.Definition}
		}
	}
	if err := s.canClaimTokens(req.RunID, r.claims); err != nil {
		return false, err
	}
	s.reserveKey(r)
	s.claimTokens(r, r.claims)
	r.record.Status = store.StatusPending
	r.record.Error = ""
	r.record.WakeAt = req.Now
	r.record.FinishedAt = time.Time{}
	for key, entry := range r.entries {
		if entry.Status == store.EntryFailed {
			delete(r.entries, key)
		}
	}
	return true, nil
}

func (s *Store) end(r *runState, status store.Status, output []byte, failure string, next store.RunID, now time.Time) {
	r.record.Status = status
	r.record.Output = bytes.Clone(output)
	r.record.Error = failure
	r.record.ContinuedTo = next
	r.record.WakeAt, r.record.RetryAt = time.Time{}, time.Time{}
	r.record.FinishedAt = now
	r.lease = store.Lease{Epoch: r.lease.Epoch}
	for token := range r.tokens {
		delete(s.owners, token)
	}
	clear(r.tokens)
	if !r.record.Unique.KeepAfterFinish || next != "" {
		s.releaseKey(r)
	}
	if status != store.StatusFailed || r.record.PurgeData {
		clear(r.inbox)
	}
	if r.record.PurgeData {
		r.record.Purged = true
		r.record.Input, r.record.Output, r.record.Metadata, r.record.Error = nil, nil, nil, ""
		r.claims = nil
		if !r.record.Unique.KeepAfterFinish {
			r.record.Unique = store.UniqueKey{}
		}
		for key, entry := range r.entries {
			entry.Output, entry.Error, entry.Token = nil, "", ""
			r.entries[key] = entry
		}
	}
}

func (r *runState) ready(token string) bool {
	wait := r.entries[r.tokens[token]]
	box := r.inbox[token]
	if box == nil || wait.Sequence == 0 || wait.Sequence > uint64(len(box.messages)) {
		return false
	}
	return wait.WakeAt.IsZero() || !box.messages[wait.Sequence-1].receivedAt.After(wait.WakeAt)
}

func (r *runState) hasSignal() bool {
	for token := range r.tokens {
		if r.ready(token) {
			return true
		}
	}
	return false
}
