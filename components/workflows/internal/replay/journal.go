package replay

import (
	"fmt"
	"strconv"
	"sync"

	"github.com/apus-run/gala/components/workflows/store"
)

type Journal struct {
	mu           sync.Mutex
	entries      map[store.OperationKey]store.Entry
	reached      map[store.OperationKey]struct{}
	readerTokens map[store.OperationKey]string
	branchOwners map[branchToken]string
	signals      map[string]*signalProgress
}

type ParallelBranch struct {
	Parent *ParallelBranch
	Group  store.OperationKey
	Name   string
}

type branchToken struct {
	group store.OperationKey
	token string
}

type signalProgress struct {
	received uint64
	active   bool
	waits    map[uint64]store.OperationKey
}

func New(entries []store.Entry) *Journal {
	j := &Journal{
		entries:      make(map[store.OperationKey]store.Entry, len(entries)),
		reached:      make(map[store.OperationKey]struct{}),
		readerTokens: make(map[store.OperationKey]string),
		branchOwners: make(map[branchToken]string),
		signals:      make(map[string]*signalProgress),
	}
	for _, entry := range entries {
		j.entries[entry.Key] = entry
		if entry.Token == "" {
			continue
		}
		j.readerTokens[entry.Reader] = entry.Token
		if entry.Status == store.EntryComplete || entry.Status == store.EntryWaiting {
			progress := j.signalProgress(entry.Token)
			if progress.waits == nil {
				progress.waits = make(map[uint64]store.OperationKey)
			}
			progress.waits[entry.Sequence] = entry.Key
		}
	}
	return j
}

func Child(path string, names ...string) string {
	for _, name := range names {
		path += "/" + strconv.Quote(name)
	}
	return path
}

func (j *Journal) Reach(key store.OperationKey) (store.Entry, bool, error) {
	if key.ID == "" {
		return store.Entry{}, false, fmt.Errorf("%w: operation ID is empty", store.ErrReplay)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, reached := j.reached[key]; reached {
		return store.Entry{}, false, fmt.Errorf("%w: operation %s was reached twice", store.ErrReplay, key)
	}
	j.reached[key] = struct{}{}
	entry, found := j.entries[key]
	return entry, found, nil
}

func (j *Journal) BeginWait(key, reader store.OperationKey, token string, branch *ParallelBranch) (uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if old, found := j.readerTokens[reader]; found && old != token {
		return 0, fmt.Errorf("%w: reader %s changed its token", store.ErrReplay, reader)
	}
	progress := j.signalProgress(token)
	if progress.active {
		return 0, fmt.Errorf("%w: token %q already has an active wait", store.ErrReplay, token)
	}
	sequence := progress.received + 1
	// A timed-out attempt can precede the wait that ultimately receives this sequence.
	if old, found := progress.waits[sequence]; found && old != key && j.entries[key].Status != store.EntryTimedOut {
		return 0, fmt.Errorf("%w: token %q sequence %d already belongs to wait %s", store.ErrReplay, token, sequence, old)
	}
	for b := branch; b != nil; b = b.Parent {
		scope := branchToken{group: b.Group, token: token}
		if owner, found := j.branchOwners[scope]; found && owner != b.Name {
			return 0, fmt.Errorf("%w: token %q is shared by parallel branches of %s", store.ErrReplay, token, b.Group)
		}
		j.branchOwners[scope] = b.Name
	}
	j.readerTokens[reader] = token
	progress.active = true
	return sequence, nil
}

func (j *Journal) FinishWait(key store.OperationKey, token string, result store.WaitState) {
	j.mu.Lock()
	defer j.mu.Unlock()
	progress := j.signals[token]
	switch result {
	case store.WaitReady:
		progress.received++
	case store.WaitTimedOut:
		sequence := progress.received + 1
		if progress.waits[sequence] == key {
			delete(progress.waits, sequence)
		}
	}
	progress.active = false
}

func (j *Journal) signalProgress(token string) *signalProgress {
	progress := j.signals[token]
	if progress == nil {
		progress = &signalProgress{}
		j.signals[token] = progress
	}
	return progress
}
