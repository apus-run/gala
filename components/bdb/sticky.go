package bdb

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
)

type trackerKey struct{}

type writeTracker struct {
	mu      sync.Mutex
	writers map[*provider]bool
}

func trackerFrom(ctx context.Context) *writeTracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(trackerKey{}).(*writeTracker)
	return t
}

// TrackWrites shares a per-provider read preference across a unit of work.
// Pass this context to both session lookup and statement execution.
func TrackWrites(ctx context.Context) context.Context {
	ctx = nonNilContext(ctx)
	if trackerFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, trackerKey{}, &writeTracker{writers: make(map[*provider]bool)})
}

// ReadFromWriter forces primary reads on all providers sharing the tracker.
func ReadFromWriter(ctx context.Context) context.Context {
	ctx = TrackWrites(ctx)
	trackerFrom(ctx).mark(nil)
	return ctx
}

func (t *writeTracker) mark(p *provider) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writers[p] = true
}

func (t *writeTracker) useWriter(p *provider) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writers[nil] || t.writers[p]
}

// Allow sqlc's leading line comments. Treat ambiguous SQL conservatively.
var (
	readSQL   = regexp.MustCompile(`(?i)^(?:\s|--[^\n]*\n)*(?:select\b|savepoint\b|release\b|rollback\b)`)
	writerSQL = regexp.MustCompile(`(?i)\b(?:into|for\s+(?:(?:no\s+)?key\s+)?(?:update|share)|lock\s+in\s+share\s+mode)\b`)
)

func (r hookRunner) recordWrite(ctx context.Context, query string, err error) {
	tracker := trackerFrom(ctx)
	if tracker == nil {
		return
	}
	query = strings.TrimRight(query, "; \t\r\n")
	// A batch can fail after earlier statements have already written rows.
	// A managed transaction still publishes the mark only on commit.
	if !strings.Contains(query, ";") {
		if readSQL.MatchString(query) && !writerSQL.MatchString(query) {
			return
		}
		if err != nil {
			// SQLite's FAIL policy may be part of the schema. An earlier row
			// can survive a constraint error even in a single statement.
			var sqliteErr interface{ Code() int }
			if r.dialect != DialectSQLite || !errors.As(err, &sqliteErr) || sqliteErr.Code()&sqlitePrimaryMask != sqliteConstraint {
				return
			}
		}
	}
	if n := r.owner.findTx(ctx); n != nil {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.effects != nil {
			n.effects.mark(tracker)
		}
		return
	}
	tracker.mark(r.owner)
}
