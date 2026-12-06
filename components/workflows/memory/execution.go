package memory

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/apus-run/gala/components/workflows/internal/identifier"
	"github.com/apus-run/gala/components/workflows/store"
)

func (s *Store) Claim(ctx context.Context, req store.ClaimRequest) (store.Claim, error) {
	if req.TTL <= 0 {
		return store.Claim{}, fmt.Errorf("%w: lease TTL must be positive", store.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.Claim{}, err
	}
	r := s.runs[req.RunID]
	if r == nil {
		return store.Claim{State: store.ClaimEnded}, nil
	}
	now := s.now()
	state := store.Eligibility(r.record, r.lease, r.hasSignal(), req.Filter, req.LogicalNow, now)
	if state != store.ClaimAcquired {
		return store.Claim{State: state}, nil
	}
	r.record.Status = store.StatusRunning
	r.record.RetryAt = time.Time{}
	r.lease = store.Lease{
		RunID: r.record.ID, Token: identifier.NewLeaseToken(), Epoch: r.lease.Epoch + 1, ExpiresAt: now.Add(req.TTL),
	}
	return store.Claim{State: state, Run: cloneRun(r.record), Lease: r.lease, Entries: r.journal(0)}, nil
}

func (s *Store) held(ctx context.Context, lease store.Lease, now time.Time) (*runState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := s.runs[lease.RunID]
	if r == nil || r.record.Status != store.StatusRunning || !lease.ValidFor(r.lease, now) {
		return nil, store.ErrLeaseLost
	}
	return r, nil
}

func (s *Store) Renew(ctx context.Context, lease store.Lease, ttl time.Duration) (store.Lease, error) {
	if ttl <= 0 {
		return store.Lease{}, fmt.Errorf("%w: lease TTL must be positive", store.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	r, err := s.held(ctx, lease, now)
	if err != nil {
		return store.Lease{}, err
	}
	r.lease.ExpiresAt = now.Add(ttl)
	return r.lease, nil
}

func (s *Store) Record(ctx context.Context, lease store.Lease, entry store.Entry) error {
	if err := entry.ValidateRecord(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.held(ctx, lease, s.now())
	if err != nil {
		return err
	}
	r.save(entry)
	return nil
}

func (r *runState) save(entry store.Entry) store.Entry {
	if old, found := r.entries[entry.Key]; found {
		entry.Ordinal = old.Ordinal
	} else {
		r.ordinal++
		entry.Ordinal = r.ordinal
	}
	r.entries[entry.Key] = cloneEntry(entry)
	return entry
}

func (s *Store) Wait(ctx context.Context, lease store.Lease, req store.WaitRequest) (store.WaitResult, error) {
	if err := req.Validate(); err != nil {
		return store.WaitResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.held(ctx, lease, s.now())
	if err != nil {
		return store.WaitResult{}, err
	}

	entry, found := r.entries[req.Key]
	if found {
		if !req.Matches(entry) {
			return store.WaitResult{}, fmt.Errorf("%w: wait %s changed its token or sequence", store.ErrReplay, req.Key)
		}
		if entry.Status != store.EntryWaiting {
			return store.WaitResult{State: store.WaitStateOf(entry), Entry: cloneEntry(entry)}, nil
		}
	} else {
		entry = store.Entry{
			Key: req.Key, Status: store.EntryWaiting, Token: req.Token, Reader: req.Reader, Sequence: req.Sequence,
			StartedAt: req.LogicalNow, WakeAt: req.Deadline,
		}
	}

	if err := s.canClaimTokens(lease.RunID, []string{req.Token}); err != nil {
		return store.WaitResult{}, err
	}
	if pending := r.tokens[req.Token]; pending.ID != "" && pending != req.Key {
		return store.WaitResult{}, fmt.Errorf("%w: token %q already has a pending wait", store.ErrReplay, req.Token)
	}

	var receivedAt *time.Time
	var payload []byte
	if box := r.inbox[req.Token]; box != nil && req.Sequence <= uint64(len(box.messages)) {
		message := &box.messages[req.Sequence-1]
		receivedAt, payload = &message.receivedAt, message.value
	}
	entry.ResolveWait(req.LogicalNow, receivedAt, payload)

	s.owners[req.Token] = lease.RunID
	if entry.Status == store.EntryWaiting {
		r.tokens[req.Token] = req.Key
	} else {
		r.tokens[req.Token] = store.OperationKey{}
	}
	entry = r.save(entry)
	return store.WaitResult{State: store.WaitStateOf(entry), Entry: cloneEntry(entry)}, nil
}

func (s *Store) SetAttribute(ctx context.Context, lease store.Lease, key, value string) error {
	if key == "" {
		return fmt.Errorf("%w: attribute key is empty", store.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.held(ctx, lease, s.now())
	if err != nil {
		return err
	}
	if r.record.Attributes == nil {
		r.record.Attributes = make(map[string]string)
	}
	r.record.Attributes[key] = value
	return nil
}

func (s *Store) Finish(ctx context.Context, lease store.Lease, out store.Outcome) (store.FinishResult, error) {
	if err := out.Validate(); err != nil {
		return store.FinishResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.held(ctx, lease, s.now())
	if err != nil {
		return store.FinishResult{}, err
	}

	switch out.Kind {
	case store.OutcomeWaiting:
		r.record.Status, r.record.WakeAt = store.StatusWaiting, out.WakeAt
		r.record.RetryAt = out.RetryAt()
		r.lease = store.Lease{Epoch: r.lease.Epoch}
		result := store.FinishResult{Status: store.StatusWaiting}
		target := r.record.Target()
		ready := !r.record.RetryAt.After(out.Now) && r.hasSignal()
		if ready {
			target.WakeAt = out.Now
		}
		if ready || !target.WakeAt.IsZero() {
			result.Wakeup = &target
		}
		return result, nil
	case store.OutcomeContinued:
		next := *out.Next
		if _, exists := s.runs[next.RunID]; exists || next.Definition.Name != r.record.Definition.Name {
			return store.FinishResult{}, fmt.Errorf("%w: continuation requires a new run of the same definition name", store.ErrInvalid)
		}
		if err := s.canClaimTokens(r.record.ID, next.Tokens); err != nil {
			return store.FinishResult{}, err
		}
		next.Unique = r.record.Unique
		next.PurgeData = next.PurgeData || r.record.PurgeData
		s.end(r, store.StatusCompleted, nil, "", next.RunID, out.Now)
		target := s.create(next).record.Target()
		return store.FinishResult{Status: store.StatusCompleted, Wakeup: &target}, nil
	case store.OutcomeCompleted:
		s.end(r, store.StatusCompleted, out.Output, "", "", out.Now)
	case store.OutcomeFailed:
		s.end(r, store.StatusFailed, nil, out.Error, "", out.Now)
	}
	return store.FinishResult{Status: r.record.Status}, nil
}

func cloneRun(record store.RunRecord) store.RunRecord {
	record.Input, record.Output = bytes.Clone(record.Input), bytes.Clone(record.Output)
	record.Metadata, record.Attributes = maps.Clone(record.Metadata), maps.Clone(record.Attributes)
	return record
}

func cloneEntry(entry store.Entry) store.Entry {
	entry.Output = bytes.Clone(entry.Output)
	return entry
}
