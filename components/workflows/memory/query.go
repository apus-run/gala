package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/apus-run/gala/components/workflows/store"
)

func (s *Store) Find(ctx context.Context, id store.RunID) (store.RunRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.RunRecord{}, false, err
	}
	if r := s.runs[id]; r != nil {
		return cloneRun(r.record), true, nil
	}
	return store.RunRecord{}, false, nil
}

func (s *Store) List(ctx context.Context, f store.Filter) (store.RunPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.RunPage{}, err
	}
	var selected []store.RunRecord
	for _, r := range s.runs {
		if matches(r.record, f) {
			selected = append(selected, r.record)
		}
	}
	slices.SortFunc(selected, func(a, b store.RunRecord) int { return cmp.Compare(b.ID, a.ID) })
	page := store.RunPage{}
	limit := min(saneLimit(f.Limit), len(selected))
	for _, record := range selected[:limit] {
		page.Runs = append(page.Runs, cloneRun(record))
	}
	if len(selected) > limit {
		page.NextID = selected[limit-1].ID
	}
	return page, nil
}

func matches(run store.RunRecord, f store.Filter) bool {
	if (f.Definition.Name != "" && run.Definition.Name != f.Definition.Name) ||
		(f.Definition.Version != 0 && run.Definition.Version != f.Definition.Version) ||
		(f.Queue != "" && run.Queue != f.Queue) ||
		(f.Status != "" && run.Status != f.Status) ||
		(f.AfterID != "" && run.ID >= f.AfterID) {
		return false
	}
	for key, want := range f.Attributes {
		if have, ok := run.Attributes[key]; !ok || have != want {
			return false
		}
	}
	return true
}

func (s *Store) Journal(ctx context.Context, id store.RunID, p store.PageRequest) (store.JournalPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.JournalPage{}, err
	}
	r := s.runs[id]
	if r == nil {
		return store.JournalPage{}, nil
	}
	entries := r.journal(p.After)
	page := store.JournalPage{Entries: entries}
	if limit := saneLimit(p.Limit); len(entries) > limit {
		page.Entries, page.NextAfter = entries[:limit], entries[limit-1].Ordinal
	}
	return page, nil
}

func (r *runState) journal(after uint64) []store.Entry {
	var entries []store.Entry
	for _, entry := range r.entries {
		if entry.Ordinal > after {
			entries = append(entries, cloneEntry(entry))
		}
	}
	slices.SortFunc(entries, func(a, b store.Entry) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return entries
}

func (s *Store) WaitingFor(ctx context.Context, token string) (store.WaitRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.WaitRecord{}, false, err
	}
	if r := s.runs[s.owners[token]]; r != nil {
		if wait := r.entries[r.tokens[token]]; wait.Sequence > 0 {
			return store.WaitRecord{RunID: r.record.ID, Token: token, Sequence: wait.Sequence, Deadline: wait.WakeAt}, true, nil
		}
	}
	return store.WaitRecord{}, false, nil
}

func (s *Store) Due(ctx context.Context, req store.DueRequest) ([]store.DueRun, error) {
	if req.Limit <= 0 {
		return nil, fmt.Errorf("%w: due limit must be positive", store.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	systemNow := s.now()
	var targets []store.DueRun
	for _, r := range s.runs {
		if store.Eligibility(r.record, r.lease, r.hasSignal(), req.Filter, req.LogicalNow, systemNow) == store.ClaimAcquired {
			targets = append(targets, r.record.Target())
		}
	}
	slices.SortFunc(targets, func(a, b store.DueRun) int { return cmp.Compare(a.ID, b.ID) })
	return targets[:min(len(targets), req.Limit)], nil
}

func (s *Store) Prune(ctx context.Context, req store.PruneRequest) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var ended []store.RunRecord
	for _, r := range s.runs {
		if r.record.Status.Ended() && !r.record.FinishedAt.IsZero() && r.record.FinishedAt.Before(req.Before) {
			ended = append(ended, r.record)
		}
	}
	slices.SortFunc(ended, func(a, b store.RunRecord) int {
		if order := a.FinishedAt.Compare(b.FinishedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	n := min(saneLimit(req.Limit), len(ended))
	for _, r := range ended[:n] {
		s.releaseKey(s.runs[r.ID])
		delete(s.runs, r.ID)
	}
	return int64(n), nil
}

func saneLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}
