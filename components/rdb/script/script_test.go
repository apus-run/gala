package script_test

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

// This signature excludes pipelines, cluster clients and Cmdable-only wrappers.
var _ func(*script.Set, context.Context, *rdb.Client, []string) error = (*script.Set).Preload

func newTestClient(t *testing.T) *rdb.Client {
	t.Helper()
	return connect(t, &rdb.Options{Addr: miniredis.RunT(t).Addr()})
}

func files() fstest.MapFS {
	return fstest.MapFS{push: {Data: []byte("return 1")}, pop: {Data: []byte("return 2")}}
}

func load(t *testing.T, src map[string]string) *script.Set {
	t.Helper()
	s, err := script.LoadMap(src)
	require.NoError(t, err)
	return s
}

// Metadata is readable, but opening the file fails after Lstat.
type unreadableFS struct{ fstest.MapFS }

func (unreadableFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
}

func TestPaths(t *testing.T) {
	var missing fstest.MapFS
	for _, src := range []fs.FS{nil, missing} {
		_, err := script.LoadFS(src, push)
		require.ErrorIs(t, err, fs.ErrInvalid)
	}
	const name = "pay[1].lua"
	src := fstest.MapFS{
		name:        {Data: []byte("return 1")},
		"blank.lua": {Data: []byte(" \n\t")},
		"link.lua":  {Mode: fs.ModeSymlink, Data: []byte(name)},
		"dir":       {Mode: fs.ModeSymlink, Data: []byte("lua")},
	}
	exact, err := script.LoadFS(src, name)
	require.NoError(t, err)
	require.Equal(t, []string{name}, exact.Names())
	for _, names := range [][]string{nil, {name, name}, {"link.lua"}, {"dir/a.lua"}, {"../a.lua"}, {"a\\b.lua"}, {"a.txt"}} {
		_, err := script.LoadFS(src, names...)
		require.ErrorIs(t, err, fs.ErrInvalid)
	}
	_, err = script.LoadFS(src, "missing.lua")
	require.ErrorIs(t, err, fs.ErrNotExist)
	partial, err := script.LoadFS(src, name, "blank.lua")
	require.ErrorIs(t, err, fs.ErrInvalid)
	require.Nil(t, partial)
	_, err = script.LoadFS(unreadableFS{src}, name)
	require.ErrorIs(t, err, fs.ErrPermission)
	require.ErrorContains(t, err, name)
}

func TestReadFS(t *testing.T) {
	src := files()
	raw, err := script.ReadFS(src, push, pop)
	require.NoError(t, err)
	src[push].Data[0] = 'X'
	require.Equal(t, map[string]string{push: "return 1", pop: "return 2"}, raw)
	partial, err := script.ReadFS(src, push, "missing.lua")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Nil(t, partial)
	_, err = script.ReadFS(files(), push, push)
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = script.ReadFS(fstest.MapFS{push: {Data: []byte("  ")}}, push)
	require.ErrorIs(t, err, fs.ErrInvalid)
}

func TestLoadMapValidatesInNameOrder(t *testing.T) {
	limits := script.Limits{MaxScriptBytes: 8}
	input := map[string]string{"../invalid.lua": "return 1", "large.lua": "return 22"}
	for range 32 {
		set, err := limits.LoadMap(input)
		require.ErrorIs(t, err, fs.ErrInvalid)
		require.Nil(t, set)
	}
	// A different invalid name sorts after the oversized file.
	delete(input, "../invalid.lua")
	input["z.txt"] = "return 1"
	_, err := limits.LoadMap(input)
	require.ErrorIs(t, err, script.ErrLimit)
}

func TestLimits(t *testing.T) {
	for _, l := range []script.Limits{
		{MaxScripts: -1}, {MaxScriptBytes: -1}, {MaxTotalBytes: -1}, {MaxScriptBytes: math.MaxInt64},
	} {
		_, err := l.LoadFS(files(), push)
		require.ErrorIs(t, err, fs.ErrInvalid)
	}
	_, err := (script.Limits{MaxScripts: 1}).LoadFS(files(), push, pop)
	require.ErrorIs(t, err, script.ErrLimit)
	for _, l := range []script.Limits{{MaxScriptBytes: 7}, {MaxTotalBytes: 7}} {
		_, err := l.LoadFS(files(), push)
		require.ErrorIs(t, err, script.ErrLimit)
		_, err = l.LoadMap(map[string]string{push: "return 1"})
		require.ErrorIs(t, err, script.ErrLimit)
	}

	// Repeated bodies still count once per name.
	body := strings.Repeat("x", 256<<10)
	src := make(map[string]string)
	for i := range 16 {
		src[fmt.Sprintf("%d.lua", i)] = body
	}
	_, err = script.LoadMap(src)
	require.NoError(t, err)
	src[push] = "x"
	_, err = script.LoadMap(src)
	require.ErrorIs(t, err, script.ErrLimit)
	_, err = script.LoadMap(map[string]string{push: body + "x"})
	require.ErrorIs(t, err, script.ErrLimit)
}

func TestSnapshot(t *testing.T) {
	src := map[string]string{push: "return 1", pop: "return 2"}
	base := load(t, src)
	clear(src)
	names := base.Names()
	names[0] = "changed.lua"
	require.Equal(t, []string{pop, push}, base.Names())
	missing, ok := base.Lookup("changed.lua")
	require.False(t, ok)
	require.Nil(t, missing)

	next, err := base.Override(load(t, map[string]string{push: "return 3"}))
	require.NoError(t, err)
	old, _ := base.Lookup(push)
	updated, _ := next.Lookup(push)
	untouched, _ := next.Lookup(pop)
	require.Equal(t, rdb.NewScript("return 1").Hash(), old.Hash())
	require.Equal(t, rdb.NewScript("return 3").Hash(), updated.Hash())
	require.Equal(t, rdb.NewScript("return 2").Hash(), untouched.Hash())
	again, _ := base.Lookup(push)
	require.NotSame(t, old, again)
}

func TestRedaction(t *testing.T) {
	const secret = "SENSITIVE"
	s := load(t, map[string]string{push: "return 1 -- " + secret})
	var out strings.Builder
	fmt.Fprintf(&out, "%v %+v %#v %#v", s, s, s, *s)
	slog.New(slog.NewTextHandler(&out, nil)).Info("loaded", "scripts", s)
	require.NotContains(t, out.String(), secret)
	require.NotContains(t, out.String(), push)
}

func TestOverride(t *testing.T) {
	var empty *script.Set
	require.Nil(t, empty.Names())
	_, ok := empty.Lookup(push)
	require.False(t, ok)
	for _, m := range []map[string]string{nil, {"../a.lua": "return 1"}, {push: "  "}} {
		_, err := script.LoadMap(m)
		require.ErrorIs(t, err, fs.ErrInvalid)
	}
	patch := load(t, map[string]string{push: "return 12345"})
	for _, invalid := range []*script.Set{nil, {}} {
		_, err := patch.Override(invalid)
		require.ErrorIs(t, err, fs.ErrInvalid)
	}
	for _, l := range []script.Limits{
		{MaxScriptBytes: 12, MaxTotalBytes: 16},
		{MaxScriptBytes: 8, MaxTotalBytes: 64},
	} {
		base, err := l.LoadFS(files(), push, pop)
		require.NoError(t, err)
		require.Equal(t, []string{pop, push}, base.Names())
		next, err := base.Override(load(t, map[string]string{push: "return 3"}))
		require.NoError(t, err)
		for _, s := range []*script.Set{base, next} {
			merged, err := s.Override(patch)
			require.Nil(t, merged)
			require.ErrorIs(t, err, script.ErrLimit)
		}
		_, err = base.Override(load(t, map[string]string{"unknown.lua": "return 4"}))
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
}

type afterLoad func(context.Context, *redis.StringCmd)

func (afterLoad) DialHook(n redis.DialHook) redis.DialHook                                  { return n }
func (afterLoad) ProcessPipelineHook(n redis.ProcessPipelineHook) redis.ProcessPipelineHook { return n }
func (h afterLoad) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "script" && cmd.Args()[1] == "load" {
			h(ctx, cmd.(*redis.StringCmd))
		}
		return err
	}
}

// Model the instant after a deadline expires but before Err reports it.
type expiredDeadline struct{ context.Context }

func (expiredDeadline) Deadline() (time.Time, bool) { return time.Unix(0, 0), true }

func TestPreload(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	s := load(t, map[string]string{push: "return 1", pop: "return 2"})
	for _, empty := range []*script.Set{nil, {}} {
		require.ErrorIs(t, empty.Preload(ctx, c, []string{push}), fs.ErrInvalid)
	}
	require.ErrorIs(t, s.Preload(nil, c, s.Names()), fs.ErrInvalid)
	require.ErrorIs(t, s.Preload(ctx, nil, s.Names()), rdb.ErrNilClient)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.Preload(canceled, c, s.Names()), context.Canceled)
	require.ErrorIs(t, s.Preload(expiredDeadline{ctx}, c, s.Names()), context.DeadlineExceeded)
	require.ErrorIs(t, s.Preload(ctx, c, make([]string, 129)), script.ErrLimit)
	for _, names := range [][]string{nil, {}, {push, push}} {
		require.ErrorIs(t, s.Preload(ctx, c, names), fs.ErrInvalid)
	}
	require.ErrorIs(t, s.Preload(ctx, c, []string{push, "z.lua"}), fs.ErrNotExist)
	enqueue, _ := s.Lookup(push)
	dequeue, _ := s.Lookup(pop)
	require.Equal(t, []bool{false, false}, c.ScriptExists(ctx, enqueue.Hash(), dequeue.Hash()).Val())
	require.NoError(t, s.Preload(ctx, c, []string{push}))
	require.Equal(t, []bool{true, false}, c.ScriptExists(ctx, enqueue.Hash(), dequeue.Hash()).Val())

	require.NoError(t, s.Preload(ctx, c, s.Names()))
	orig := dequeue.Hash()
	for _, sha := range []string{"", enqueue.Hash()} {
		bad := newTestClient(t)
		var loaded []string
		bad.AddHook(afterLoad(func(_ context.Context, cmd *redis.StringCmd) {
			loaded = append(loaded, cmd.Val())
			cmd.SetVal(sha)
		}))
		names := []string{push, pop}
		require.ErrorIs(t, s.Preload(ctx, bad, names), script.ErrDigest)
		require.Equal(t, []string{push, pop}, names)
		require.Equal(t, []string{orig}, loaded)
		require.Equal(t, orig, dequeue.Hash())
		require.Equal(t, int64(2), dequeue.EvalSha(ctx, c, nil).Val())
	}
}

func TestConcurrentUse(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	set := load(t, map[string]string{push: "return 1"})
	sc, _ := set.Lookup(push)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := set.Preload(ctx, c, set.Names()); err != nil {
				t.Error(err)
				return
			}
			if n, err := sc.Run(ctx, c, nil).Int(); err != nil || n != 1 {
				t.Error(n, err)
				return
			}
		})
	}
	wg.Wait()
}
