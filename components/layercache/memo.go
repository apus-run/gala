package layercache

import (
	"context"
	"sync"
	"time"
)

type memoScopeKey struct{}

// WithMemoScope starts a fresh scope for Get, Once and MGet calls on ctx and its
// descendants. Set, Delete and InvalidateLocal through the same context fence
// cached reads. Explicit skip-local reads bypass the scope.
func WithMemoScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, memoScopeKey{}, &memoScope{entries: make(map[memoKey]memoEntry)})
}

type memoScope struct {
	mu      sync.Mutex
	entries map[memoKey]memoEntry
}

type memoKey struct {
	cache *Cache
	key   string
}

type memoEntry struct {
	Entry
	cacheMiss bool // only cache levels were checked; a loader may still resolve the key
	version   uint64
}

func memoFrom(ctx context.Context) *memoScope {
	scope, _ := ctx.Value(memoScopeKey{}).(*memoScope)
	return scope
}

func (s *memoScope) lookup(k memoKey) (memoEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[k]
	return e, e.cacheMiss || time.Now().Before(e.ExpiresAt)
}

func (s *memoScope) publish(ctx context.Context, k memoKey, version uint64, e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.entries[k]
	matches := current.version == version
	if err := k.cache.contextError(ctx); err != nil {
		return err
	}
	if !matches {
		return nil
	}
	// A cache-only miss may race a loader that has already published a value.
	if e.Data == nil && time.Now().Before(current.ExpiresAt) {
		return nil
	}
	s.entries[k] = memoEntry{Entry: e, cacheMiss: e.Data == nil, version: version}
	return nil
}

func (s *memoScope) invalidate(k memoKey) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Keep the new version until the scope ends so older reads cannot republish.
	s.entries[k] = memoEntry{version: s.entries[k].version + 1}
}

// The observation belongs to the waiting caller, even when the bytes come
// from a flight shared with another scope.
type memoRead struct {
	scope    *memoScope
	key      memoKey
	observed memoEntry
}

func (c *Cache) observe(scope *memoScope, key string, loading bool) (memoRead, bool) {
	r := memoRead{scope: scope, key: memoKey{c, key}}
	if scope == nil {
		return r, false
	}
	var hit bool
	r.observed, hit = scope.lookup(r.key)
	return r, hit && !(loading && r.observed.cacheMiss)
}

func (r memoRead) decode(ctx context.Context, e Entry, dst any) error {
	if err := r.key.cache.contextError(ctx); err != nil {
		return err
	}
	if e.Data == nil && e.ExpiresAt.IsZero() {
		return ErrMiss
	}
	return r.key.cache.decodeResult(r.key.cache.prefix+r.key.key, e.Data, dst)
}

func (r memoRead) finish(ctx context.Context, e Entry, dst any) error {
	err := r.decode(ctx, e, dst)
	// Only a validated envelope with a live storage receipt (or a definite
	// cache-only miss) can be reused by subsequent reads.
	cacheMiss := e.Data == nil && err == ErrMiss
	validEntry := !e.ExpiresAt.IsZero() && (err == nil || isNegative(e.Data))
	if r.scope != nil && (cacheMiss || validEntry) {
		if stop := r.scope.publish(ctx, r.key, r.observed.version, e); stop != nil {
			return stop
		}
	}
	return err
}
