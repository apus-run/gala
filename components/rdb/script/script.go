// Package script loads immutable sets of trusted Redis Lua scripts.
// LoadFS and LoadMap work offline. Preload uses a caller-owned connection.
// Applications choose when to publish sets and which execution policy to use.
//
// Nothing in this package verifies the origin or behavior of a script.
// In strict FIPS mode, LoadFS and LoadMap return [errors.ErrUnsupported].
// ReadFS is available for applications that send source directly via EVAL.
// 脚本集合在本地构建，可供并发读取。调用方验证来源、管理连接并控制发布。
package script

import (
	"cmp"
	"context"
	"crypto/fips140"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/apus-run/gala/components/rdb"
)

var (
	// ErrLimit reports a script count or source size above the configured limit.
	ErrLimit = errors.New("script: load limit exceeded")
	// ErrDigest reports a missing or unexpected SCRIPT LOAD digest.
	ErrDigest = errors.New("script: invalid SCRIPT LOAD reply")
)

// Limits bounds one set of scripts. Zero fields use the defaults.
// Negative values and a MaxScriptBytes of [math.MaxInt64] are invalid.
type Limits struct {
	MaxScripts     int   // Maximum names in a set or preload request. Default 128.
	MaxScriptBytes int64 // Maximum bytes per source. Default 256 KiB.
	MaxTotalBytes  int64 // Maximum source bytes across all names. Default 4 MiB.
}

type entry struct{ source, hash string }

// Set is an immutable snapshot safe for concurrent use. Its zero value is empty.
type Set struct {
	limits Limits
	items  map[string]*entry
}

// Format prints the number of scripts without exposing names or source.
func (s Set) Format(f fmt.State, _ rune) { fmt.Fprintf(f, "script.Set(%d)", len(s.items)) }

// LogValue records only the number of scripts.
func (s Set) LogValue() slog.Value { return slog.IntValue(len(s.items)) }

// LoadFS calls [Limits.LoadFS] with the default limits.
func LoadFS(src fs.FS, names ...string) (*Set, error) { return Limits{}.LoadFS(src, names...) }

// LoadMap calls [Limits.LoadMap] with the default limits.
func LoadMap(src map[string]string) (*Set, error) { return Limits{}.LoadMap(src) }

func (l Limits) defaults() Limits {
	l.MaxScripts = cmp.Or(l.MaxScripts, 128)
	l.MaxScriptBytes = cmp.Or(l.MaxScriptBytes, 256<<10)
	l.MaxTotalBytes = cmp.Or(l.MaxTotalBytes, 4<<20)
	return l
}

func (l Limits) check(n int) error {
	if n == 0 || l.MaxScripts < 0 || l.MaxTotalBytes < 0 ||
		l.MaxScriptBytes < 0 || l.MaxScriptBytes == math.MaxInt64 {
		return fs.ErrInvalid
	}
	if n > l.MaxScripts {
		return ErrLimit
	}
	return nil
}

func validName(name string) bool {
	return fs.ValidPath(name) && !strings.Contains(name, "\\") && path.Ext(name) == ".lua"
}

// Call reserve on a local copy. The snapshot keeps the original limits.
func (l *Limits) reserve(n int) bool {
	if int64(n) > min(l.MaxScriptBytes, l.MaxTotalBytes) {
		return false
	}
	l.MaxTotalBytes -= int64(n)
	return true
}

func newEntry(body string) *entry {
	return &entry{source: body, hash: rdb.NewScript(body).Hash()}
}

// LoadMap copies a nonempty map of relative .lua paths to source strings.
// Names are checked in lexical order. Do not modify src during the call.
func (l Limits) LoadMap(src map[string]string) (*Set, error) {
	if fips140.Enforced() {
		return nil, errors.ErrUnsupported
	}
	l = l.defaults()
	if err := l.check(len(src)); err != nil {
		return nil, err
	}
	s := &Set{limits: l, items: make(map[string]*entry, len(src))}
	for _, name := range slices.Sorted(maps.Keys(src)) {
		if !validName(name) {
			return nil, fs.ErrInvalid
		}
		body := src[name]
		if !l.reserve(len(body)) {
			return nil, ErrLimit
		}
		if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("script: %q: %w", name, fs.ErrInvalid)
		}
		s.items[strings.Clone(name)] = newEntry(strings.Clone(body))
	}
	return s, nil
}

func isNil(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return !v.IsValid()
}

// LoadFS reads one or more distinct, literal .lua paths from a trusted,
// read-only filesystem. It rejects visible symlinks in any path component.
// On filesystems without [fs.ReadLinkFS], [fs.Lstat] falls back to [fs.Stat].
func (l Limits) LoadFS(src fs.FS, names ...string) (*Set, error) {
	if fips140.Enforced() {
		return nil, errors.ErrUnsupported
	}
	l = l.defaults()
	items, err := readFiles(src, names, l, newEntry)
	if err != nil {
		return nil, err
	}
	return &Set{limits: l, items: items}, nil
}

// ReadFS reads validated sources for callers that send EVAL directly.
// It applies the default limits without computing SHA-1 or contacting Redis.
// The caller owns the returned map, which contains the full script text.
func ReadFS(src fs.FS, names ...string) (map[string]string, error) {
	return readFiles(src, names, Limits{}.defaults(), func(body string) string { return body })
}

// Build the requested representation directly so EVAL users never allocate entries.
func readFiles[T any](src fs.FS, names []string, l Limits, makeValue func(string) T) (map[string]T, error) {
	if isNil(src) {
		return nil, fs.ErrInvalid
	}
	if err := l.check(len(names)); err != nil {
		return nil, err
	}
	out := make(map[string]T, len(names))
	for _, name := range names {
		if _, seen := out[name]; seen || !validName(name) {
			return nil, fs.ErrInvalid
		}
		data, err := read(src, name, min(l.MaxScriptBytes, l.MaxTotalBytes))
		if err != nil {
			return nil, fmt.Errorf("script: %q: %w", name, err)
		}
		if !l.reserve(len(data)) {
			return nil, ErrLimit
		}
		body := string(data)
		if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("script: %q: %w", name, fs.ErrInvalid)
		}
		out[strings.Clone(name)] = makeValue(body)
	}
	return out, nil
}

func read(src fs.FS, name string, limit int64) ([]byte, error) {
	var p string
	for part := range strings.SplitSeq(name, "/") {
		p = path.Join(p, part)
		info, err := fs.Lstat(src, p)
		if err != nil {
			return nil, err
		}
		if (p == name && !info.Mode().IsRegular()) || (p != name && !info.IsDir()) {
			return nil, fs.ErrInvalid
		}
	}
	f, err := src.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Read one extra byte so the caller can distinguish an exact fit from overflow.
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func (s *Set) empty() bool { return s == nil || len(s.items) == 0 }

// Names returns a sorted copy of the names in s.
func (s *Set) Names() []string {
	if s.empty() {
		return nil
	}
	return slices.Sorted(maps.Keys(s.items))
}

// Lookup returns a fresh handle for use across requests. It returns nil, false
// for unknown names and while strict FIPS enforcement is active.
func (s *Set) Lookup(name string) (*rdb.Script, bool) {
	if s == nil || fips140.Enforced() {
		return nil, false
	}
	e, ok := s.items[name]
	if !ok {
		return nil, false
	}
	return rdb.NewScript(e.source), true
}

// Override replaces existing names in a new snapshot subject to s's limits.
// An empty input returns [fs.ErrInvalid]. Unknown names return [fs.ErrNotExist].
func (s *Set) Override(other *Set) (*Set, error) {
	if s.empty() || other.empty() {
		return nil, fs.ErrInvalid
	}
	for name := range other.items {
		if s.items[name] == nil {
			return nil, fs.ErrNotExist
		}
	}
	if fips140.Enforced() {
		return nil, errors.ErrUnsupported
	}
	remaining := s.limits
	next := &Set{limits: s.limits, items: make(map[string]*entry, len(s.items))}
	for name, e := range s.items {
		item := cmp.Or(other.items[name], e)
		if !remaining.reserve(len(item.source)) {
			return nil, ErrLimit
		}
		next.items[name] = item
	}
	return next, nil
}

// A socket deadline can fire before the context timer reports its error.
func budgetErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= 0 {
		return context.DeadlineExceeded
	}
	return nil
}

// Preload validates a nonempty selection before sending SCRIPT LOAD commands
// in name order to one node. Pass s.Names() to load the entire set.
// It checks every reply and stops on the first failure. Successfully loaded
// scripts remain cached. Preload never changes the caller's retry policy.
func (s *Set) Preload(ctx context.Context, c *rdb.Client, names []string) error {
	if ctx == nil || s.empty() || len(names) == 0 {
		return fs.ErrInvalid
	}
	if c == nil {
		return rdb.ErrNilClient
	}
	if fips140.Enforced() {
		return errors.ErrUnsupported
	}
	if len(names) > s.limits.MaxScripts {
		return ErrLimit
	}
	selected := slices.Clone(names)
	slices.Sort(selected)
	for i, name := range selected {
		if i > 0 && selected[i-1] == name {
			return fs.ErrInvalid
		}
		if s.items[name] == nil {
			return fs.ErrNotExist
		}
	}
	for _, name := range selected {
		if err := budgetErr(ctx); err != nil {
			return err
		}
		e := s.items[name]
		cmd := c.ScriptLoad(ctx, e.source)
		checkReply(cmd)
		got, err := cmd.Result()
		if err == nil && got != e.hash {
			err = ErrDigest
		}
		if err != nil {
			return fmt.Errorf("script: preload %q: %w", name, errors.Join(err, budgetErr(ctx)))
		}
	}
	return budgetErr(ctx)
}
