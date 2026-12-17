package script_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

func TestNoRetryArguments(t *testing.T) {
	ctx := t.Context()
	client := newTestClient(t)
	protected := script.NoRetry(client)
	sc := rdb.NewScript("return {KEYS,ARGV}")
	require.NoError(t, sc.Load(ctx, protected).Err())
	exists, err := sc.Exists(ctx, protected).Result()
	require.NoError(t, err)
	require.Equal(t, []bool{true}, exists)
	type fields struct {
		A string `redis:"a"`
		B int    `redis:"b,omitempty"`
	}
	for _, tc := range []struct {
		name string
		args []any
	}{
		{"none", nil},
		{"nil", []any{nil}},
		{"strings", []any{[]string{"a", "b"}}},
		{"values", []any{[]any{"a", 1}}},
		{"stringMap", []any{map[string]string{"a": "b"}}},
		{"valueMap", []any{map[string]any{"x": 3}}},
		{"struct", []any{fields{A: "one"}}},
		{"nilPointer", []any{(*fields)(nil)}},
		{"binary", []any{[]byte{0, 1, 255}}},
		{"positional", []any{"a", nil, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []string{"{jobs}:queue", "{jobs}:ready"}
			for _, run := range []func(context.Context, redis.Scripter, []string, ...any) *redis.Cmd{sc.Eval, sc.EvalSha, sc.EvalRO, sc.EvalShaRO} {
				want, err := run(ctx, client, keys, tc.args...).Result()
				require.NoError(t, err)
				got, err := run(ctx, protected, keys, tc.args...).Result()
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
}

// Observe commands after the driver's normal processing.
type replyHook func(redis.Cmder, error) error

func (replyHook) DialHook(n redis.DialHook) redis.DialHook { return n }
func (replyHook) ProcessPipelineHook(n redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return n
}
func (h replyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return h(cmd, next(ctx, cmd))
	}
}

func evalHook(h func(error) error) replyHook {
	return func(cmd redis.Cmder, err error) error {
		write := cmd.Name() == "eval" || cmd.Name() == "evalsha"
		if cmd.NoRetry() != write || cmd.Clone().NoRetry() != write {
			return fmt.Errorf("unexpected retry policy on %s", cmd.Name())
		}
		if write {
			return h(err)
		}
		return err
	}
}

func TestNoRetryColdCache(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	sc := redis.NewScript("return redis.call('INCR', KEYS[1])")
	err := sc.Run(ctx, script.NoRetry(c), []string{"cold"}).Err()
	require.ErrorIs(t, err, script.ErrNoScript)
	require.Same(t, script.ErrNoScript, err)
	require.ErrorContains(t, err, "outcome unknown")
	require.NotContains(t, err.Error(), "use EVAL")
	require.NotErrorIs(t, err, redis.ErrNoScript)
	require.False(t, redis.HasErrorPrefix(err, "NOSCRIPT"))
	require.Zero(t, c.Exists(ctx, "cold").Val())
}

func TestNoRetry(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	c.AddHook(evalHook(func(err error) error {
		if err != nil {
			return fmt.Errorf("trace: %w", errors.Join(err, nil))
		}
		return nil
	}))
	client := script.NoRetry(script.NoRetry(c))
	sc := rdb.NewScript("return redis.call('INCR',KEYS[1])")
	miss := sc.Run(ctx, client, []string{"writes"}).Err()
	require.ErrorIs(t, miss, script.ErrNoScript)
	require.NotSame(t, script.ErrNoScript, miss)
	require.NotErrorIs(t, miss, redis.ErrNoScript)
	require.EqualError(t, miss, "trace: "+script.ErrNoScript.Error())
	require.False(t, redis.HasErrorPrefix(miss, "NOSCRIPT"))
	require.Zero(t, c.Exists(ctx, "writes").Val())
	require.NoError(t, sc.Load(ctx, c).Err())
	for _, want := range []int{1, 2} {
		got, err := sc.Run(ctx, client, []string{"writes"}).Int()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	// Read-only execution and script cache commands keep the native policy.
	read := redis.NewScript("return 1")
	require.NoError(t, read.Load(ctx, client).Err())
	require.NoError(t, read.Exists(ctx, client).Err())
	require.NoError(t, read.EvalRO(ctx, client, nil).Err())
	require.NoError(t, read.EvalShaRO(ctx, client, nil).Err())
}

// A policy error carries its own classification in addition to its cause.
type denied struct{ cause error }

func (e *denied) Error() string      { return "permission denied: " + e.cause.Error() }
func (e *denied) Unwrap() error      { return e.cause }
func (*denied) Is(target error) bool { return target == fs.ErrPermission }

// A Redis error may be non-comparable and carry independent causes.
type redisReply []error

func (redisReply) Error() string     { return "NOSCRIPTED business error" }
func (redisReply) RedisError()       {}
func (e redisReply) Unwrap() []error { return e }

// A hook may report multiple causes after a write. Neither order proves a miss.
func TestNoRetryAmbiguousReply(t *testing.T) {
	op := &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}
	timeout := &net.DNSError{Err: "lookup timed out", IsTimeout: true}
	outerTimeout := &net.DNSError{Err: "lookup timed out", IsTimeout: true, UnwrapErr: errors.Join(redis.ErrNoScript, io.EOF)}
	nested := &net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("trace: %w", outerTimeout)}
	policy := &denied{errors.Join(redis.ErrNoScript, context.DeadlineExceeded)}
	network := &net.OpError{Op: "read", Net: "tcp", Err: errors.Join(redis.ErrNoScript, io.EOF)}
	networkMiss := &net.OpError{Op: "read", Net: "tcp", Err: redis.ErrNoScript}
	for _, tc := range []struct {
		name  string
		reply error
		want  error
	}{
		{"policy outside join", fmt.Errorf("trace: %w", policy), fs.ErrPermission},
		{"policy inside join", errors.Join(context.Canceled, &denied{redis.ErrNoScript}), fs.ErrPermission},
		{"policy over miss", &denied{redis.ErrNoScript}, fs.ErrPermission},
		{"network over miss", networkMiss, networkMiss},
		{"network outside join", network, io.EOF},
		{"redis prefix with cause", redisReply{op}, io.EOF},
		{"redis prefix over miss", redisReply{&denied{redis.ErrNoScript}}, fs.ErrPermission},
		{"timeout outside join", outerTimeout, outerTimeout},
		{"timeout below non-timeout", nested, outerTimeout},
		{"timeout branch", errors.Join(redis.ErrNoScript, timeout), timeout},
		{"deadline", errors.Join(redis.ErrNoScript, context.DeadlineExceeded), context.DeadlineExceeded},
		{"canceled", errors.Join(context.Canceled, redis.ErrNoScript), context.Canceled},
		{"redis", fmt.Errorf("trace: %w", errors.Join(redis.Nil, redis.ErrNoScript)), redis.Nil},
		{"nested", errors.Join(errors.Join(redis.ErrNoScript, op), nil), io.EOF},
		{"multiple", fmt.Errorf("trace: %w", errors.Join(op, redis.ErrNoScript, context.Canceled)), context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, c := t.Context(), newTestClient(t)
			// Server SHA checks the NOSCRIPT prefix before Run checks the sentinel.
			sc := redis.NewScriptServerSHA("return redis.call('INCR',KEYS[1])")
			require.NoError(t, sc.Load(ctx, c).Err())
			c.AddHook(evalHook(func(error) error { return tc.reply }))
			err := sc.Run(ctx, script.NoRetry(c), []string{"writes"}).Err()
			if strings.Contains(tc.reply.Error(), redis.ErrNoScript.Error()) {
				require.ErrorContains(t, err, script.ErrNoScript.Error())
				require.NotContains(t, err.Error(), "Please use EVAL")
			} else {
				require.EqualError(t, err, tc.reply.Error())
			}
			require.True(t, errors.Is(tc.reply, redis.ErrNoScript) || redis.HasErrorPrefix(tc.reply, "NOSCRIPT"), "hook error was modified")
			require.NotErrorIs(t, err, redis.ErrNoScript)
			require.False(t, redis.HasErrorPrefix(err, "NOSCRIPT"))
			require.ErrorIs(t, err, tc.want)
			if want, ok := errors.AsType[*net.OpError](tc.reply); ok {
				got, _ := errors.AsType[*net.OpError](err)
				require.Same(t, want, got)
			}
			if want, ok := errors.AsType[*denied](tc.reply); ok {
				got, _ := errors.AsType[*denied](err)
				require.Same(t, want, got)
			}
			if want, ok := errors.AsType[*net.DNSError](tc.reply); ok {
				got, _ := errors.AsType[*net.DNSError](err)
				require.Same(t, want, got)
			}
			before, hadTimeout := tc.reply.(interface{ Timeout() bool })
			after, hasTimeout := err.(interface{ Timeout() bool })
			require.Equal(t, hadTimeout, hasTimeout)
			if hadTimeout {
				require.Equal(t, before.Timeout(), after.Timeout())
			}
			require.Equal(t, containsTimeout(tc.reply), containsTimeout(err))
			if tc.want != redis.Nil {
				var marker interface {
					error
					RedisError()
				}
				require.False(t, errors.As(err, &marker))
				concrete := redis.Nil
				require.False(t, errors.As(err, &concrete))
			}
			n, err := c.Get(ctx, "writes").Int()
			require.NoError(t, err)
			require.Equal(t, 1, n)
		})
	}
}

// Like Gala's error classifier, inspect every branch, including under a
// wrapper with Timeout() == false.
func containsTimeout(err error) bool {
	if t, ok := err.(interface{ Timeout() bool }); ok && t.Timeout() {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		return containsTimeout(e.Unwrap())
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(e.Unwrap(), containsTimeout)
	}
	return false
}

type countedError struct{ is, as int }

func (*countedError) Error() string   { return "other cause" }
func (e *countedError) Is(error) bool { e.is++; return false }
func (e *countedError) As(any) bool   { e.as++; return false }

func TestNoRetryVisitsCauseOnce(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	leaf := new(countedError)
	var result error = leaf
	c.AddHook(evalHook(func(error) error { return errors.Join(redis.ErrNoScript, result) }))
	guard := script.NoRetry(c)
	for range 8 {
		result = guard.Eval(ctx, "return 1", nil).Err()
	}
	leaf.is, leaf.as = 0, 0
	require.False(t, errors.Is(result, io.EOF))
	_, ok := errors.AsType[*net.OpError](result)
	require.False(t, ok)
	require.Equal(t, 1, leaf.is)
	require.Equal(t, 1, leaf.as)
}

// Options returns a constructor copy whose zero value enables retries.
type originalOptions struct {
	*redis.Client
	input *redis.Options
}

func (c originalOptions) Options() *redis.Options { return c.input }

func TestNoRetryRejectsBeforeDispatch(t *testing.T) {
	ctx, m := t.Context(), miniredis.RunT(t)
	opt := &redis.Options{Addr: m.Addr()}
	c := redis.NewClient(opt)
	defer c.Close()
	require.Zero(t, opt.MaxRetries)
	require.Positive(t, c.Options().MaxRetries)
	pipe := c.Pipeline()
	auto, err := c.AsyncAutoPipeline()
	require.NoError(t, err)
	cluster := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{m.Addr()}, MaxRetries: -1})
	defer cluster.Close()
	require.Positive(t, cluster.Options().MaxRedirects)
	check := func(guard redis.Scripter) {
		t.Helper()
		require.ErrorIs(t, guard.Eval(ctx, "return 1", nil).Err(), errors.ErrUnsupported)
		require.ErrorIs(t, guard.EvalSha(ctx, "hash", nil).Err(), errors.ErrUnsupported)
		require.ErrorIs(t, guard.EvalRO(ctx, "return 1", nil).Err(), errors.ErrUnsupported)
		require.ErrorIs(t, guard.EvalShaRO(ctx, "hash", nil).Err(), errors.ErrUnsupported)
		require.ErrorIs(t, guard.ScriptExists(ctx, "hash").Err(), errors.ErrUnsupported)
		require.ErrorIs(t, guard.ScriptLoad(ctx, "return 1").Err(), errors.ErrUnsupported)
		serverSHA := redis.NewScriptServerSHA("return 1")
		require.ErrorIs(t, serverSHA.Run(ctx, guard, nil).Err(), errors.ErrUnsupported)
		require.Empty(t, serverSHA.Hash())
		require.Zero(t, pipe.Len())
		require.Zero(t, m.CommandCount())
	}
	for _, unsupported := range []redis.Scripter{
		nil, (*redis.Client)(nil), (*redis.ClusterClient)(nil), pipe, auto, cluster,
		originalOptions{c, opt}, struct{ *redis.Client }{}, struct{ redis.Scripter }{c},
		struct{ originalOptions }{originalOptions{c, opt}}, struct{ redis.Scripter }{script.NoRetry(c)},
	} {
		check(script.NoRetry(unsupported))
	}

	// go-redis normalizes -1 to 0 in place. Reusing the options in a second
	// constructor turns that 0 into the default redirect budget on both clients.
	opts := &redis.ClusterOptions{Addrs: []string{m.Addr()}, MaxRedirects: -1}
	first := redis.NewClusterClient(opts)
	defer first.Close()
	held := script.NoRetry(first)
	require.Zero(t, first.Options().MaxRedirects)
	second := redis.NewClusterClient(opts)
	defer second.Close()
	require.Positive(t, first.Options().MaxRedirects)
	check(held)

	// Sentinel cluster mode derives its redirect budget from MaxRetries.
	sentinel := redis.NewUniversalClient(&redis.UniversalOptions{
		Addrs: []string{m.Addr()}, MasterName: "primary", IsClusterMode: true, MaxRedirects: -1,
	})
	defer sentinel.Close()
	check(script.NoRetry(sentinel))
}

func TestNoRetryRejectsLookalikeCacheMiss(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	for _, msg := range []string{"NOSCRIPTED business error", "NOSCRIPT custom error"} {
		sc := redis.NewScript("redis.call('INCR',KEYS[1]); return redis.error_reply(ARGV[1])")
		require.NoError(t, sc.Load(ctx, c).Err())
		err := sc.Run(ctx, script.NoRetry(c), []string{msg}, msg).Err()
		require.ErrorContains(t, err, msg)
		require.NotErrorIs(t, err, redis.ErrNoScript)
		n, err := c.Get(ctx, msg).Int()
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
}

func TestNoRetryRouting(t *testing.T) {
	ctx := t.Context()
	a, b := miniredis.RunT(t).Addr(), miniredis.RunT(t).Addr()
	client := redis.NewClient(&redis.Options{Addr: a})
	defer client.Close()
	conn := client.Conn()
	defer conn.Close()
	ring := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"a": a, "b": b}})
	defer ring.Close()
	cluster := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: []string{a, b}, MaxRedirects: -1,
		ClusterSlots: func(context.Context) ([]redis.ClusterSlot, error) {
			return []redis.ClusterSlot{
				{Start: 0, End: 8191, Nodes: []redis.ClusterNode{{Addr: a}}},
				{Start: 8192, End: 16383, Nodes: []redis.ClusterNode{{Addr: b}}},
			}, nil
		},
	})
	defer cluster.Close()

	// The script and an ordinary GET must select the same shard.
	sc := redis.NewScript("return redis.call('SET',KEYS[1],ARGV[1])")
	check := func(c redis.Cmdable, prefix string) {
		t.Helper()
		guard := script.NoRetry(c)
		for _, tag := range []string{"foo", "bar"} {
			key := prefix + ":{" + tag + "}"
			require.NoError(t, sc.Eval(ctx, guard, []string{key}, []string{tag}).Err())
			require.NoError(t, sc.EvalSha(ctx, guard, []string{key}, []string{tag}).Err())
			got, err := c.Get(ctx, key).Result()
			require.NoError(t, err)
			require.Equal(t, tag, got)
		}
	}
	check(conn, "conn")
	check(ring, "ring")
	check(cluster, "cluster")

	// go-redis handles READONLY before consulting Cmder.NoRetry.
	write := redis.NewScript("redis.call('INCR',KEYS[1]); return redis.error_reply('READONLY account frozen')")
	require.NoError(t, write.Load(ctx, cluster).Err())
	for _, want := range []int{1, 2} {
		err := write.Run(ctx, script.NoRetry(cluster), []string{"frozen"}).Err()
		require.ErrorContains(t, err, "READONLY account frozen")
		got, err := cluster.Get(ctx, "frozen").Int()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.NoError(t, client.Watch(ctx, func(tx *redis.Tx) error {
		check(tx, "tx")
		return nil
	}))
}

// A post-write hook can return a genuine NOSCRIPT from a different command.
// The original script may already have committed, including with a nil reply.
func TestNoRetryPostWrite(t *testing.T) {
	for _, serverSHA := range []bool{false, true} {
		for _, value := range []string{"1", "nil"} {
			t.Run(fmt.Sprintf("serverSHA=%t/value=%s", serverSHA, value), func(t *testing.T) {
				ctx, c := t.Context(), newTestClient(t)
				other := newTestClient(t)
				src := "redis.call('INCR',KEYS[1]); return " + value
				sc := redis.NewScript(src)
				if serverSHA {
					sc = redis.NewScriptServerSHA(src)
				}
				require.NoError(t, sc.Load(ctx, c).Err())
				calls := 0
				c.AddHook(evalHook(func(err error) error {
					calls++
					if err != nil && err != redis.Nil {
						return err
					}
					miss := other.EvalSha(ctx, sc.Hash(), nil).Err()
					require.ErrorIs(t, miss, redis.ErrNoScript)
					return fmt.Errorf("after write: %w", miss)
				}))
				err := sc.Run(ctx, script.NoRetry(c), []string{"writes"}).Err()
				n, readErr := c.Get(ctx, "writes").Int()
				require.NoError(t, readErr)
				require.Equal(t, 1, n)
				require.Equal(t, 1, calls)
				require.EqualError(t, err, "after write: "+script.ErrNoScript.Error())
				require.ErrorIs(t, err, script.ErrNoScript)
				require.NotErrorIs(t, err, redis.ErrNoScript)
				require.False(t, redis.HasErrorPrefix(err, "NOSCRIPT"))
			})
		}
	}
}

// No method of a typed nil may be called, even while formatting a join.
type nilFailure struct{ cause error }

func (e *nilFailure) Error() string { return e.cause.Error() }
func (e *nilFailure) Unwrap() error { return e.cause }

func TestNoRetryTypedNil(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply error
	}{
		{"direct", (*net.DNSError)(nil)},
		{"network", errors.Join(io.EOF, (*net.OpError)(nil))},
		{"unsafe receiver", errors.Join((*nilFailure)(nil), io.EOF)},
		{"miss", errors.Join(redis.ErrNoScript, (*net.OpError)(nil))},
		{"nested", fmt.Errorf("trace: %w", errors.Join((*net.DNSError)(nil), redis.ErrNoScript))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, c := t.Context(), newTestClient(t)
			sc := redis.NewScript("return redis.call('INCR',KEYS[1])")
			require.NoError(t, sc.Load(ctx, c).Err())
			c.AddHook(evalHook(func(error) error { return tc.reply }))
			err := sc.Run(ctx, script.NoRetry(c), []string{"writes"}).Err()
			require.Error(t, err)
			require.NotEmpty(t, err.Error())
			require.NotErrorIs(t, err, redis.ErrNoScript)
			require.False(t, redis.HasErrorPrefix(err, "NOSCRIPT"))
			if tc.name == "network" || tc.name == "unsafe receiver" {
				require.ErrorIs(t, err, io.EOF)
			}
			n, readErr := c.Get(ctx, "writes").Int()
			require.NoError(t, readErr)
			require.Equal(t, 1, n)
		})
	}
}

func TestNoRetryTypedNilAllCommands(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	c.AddHook(replyHook(func(_ redis.Cmder, err error) error {
		return errors.Join(err, (*net.OpError)(nil))
	}))
	guard := script.NoRetry(c)
	for _, err := range []error{
		guard.Eval(ctx, "return 1", nil).Err(),
		guard.EvalSha(ctx, "hash", nil).Err(),
		guard.EvalRO(ctx, "return 1", nil).Err(),
		guard.EvalShaRO(ctx, "hash", nil).Err(),
		guard.ScriptLoad(ctx, "return 1").Err(),
		guard.ScriptExists(ctx, "hash").Err(),
		load(t, map[string]string{push: "return 1"}).Preload(ctx, c, []string{push}),
	} {
		require.ErrorContains(t, err, "typed nil")
		require.NotErrorIs(t, err, redis.ErrNoScript)
		require.False(t, redis.HasErrorPrefix(err, "NOSCRIPT"))
	}
}

type countedWrap struct {
	cause  error
	visits int
}

func (*countedWrap) Error() string { return "wrapped" }
func (e *countedWrap) Unwrap() error {
	e.visits++
	return e.cause
}

func TestNoRetryUnwrapOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"valid", io.EOF},
		{"empty", nil},
		{"malformed", (*net.OpError)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, c := t.Context(), newTestClient(t)
			first := &countedWrap{cause: io.EOF}
			last := &countedWrap{cause: tc.cause}
			reply := errors.Join(first, last)
			c.AddHook(replyHook(func(redis.Cmder, error) error { return reply }))
			guard := script.NoRetry(c)
			for _, run := range []func() error{
				func() error { return guard.Eval(ctx, "return 1", nil).Err() },
				func() error { return guard.EvalRO(ctx, "return 1", nil).Err() },
				func() error { return guard.ScriptExists(ctx, "hash").Err() },
			} {
				first.visits, last.visits = 0, 0
				err := run()
				require.Equal(t, 1, first.visits)
				require.Equal(t, 1, last.visits)
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}

func TestNoRetryPreservesReadErrors(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	leaf := new(countedError)
	reply := fmt.Errorf("trace: %w", errors.Join(leaf, redis.ErrNoScript))
	c.AddHook(replyHook(func(redis.Cmder, error) error { return reply }))
	guard := script.NoRetry(c)
	require.Same(t, reply, guard.EvalRO(ctx, "return 1", nil).Err())
	require.Same(t, reply, guard.ScriptExists(ctx, "hash").Err())
	require.Zero(t, leaf.is)
	require.Zero(t, leaf.as)
}

func TestNoRetryRunROCold(t *testing.T) {
	ctx, c := t.Context(), newTestClient(t)
	sc := redis.NewScript("return 41")
	guard := script.NoRetry(c)
	require.ErrorIs(t, sc.EvalShaRO(ctx, guard, nil).Err(), redis.ErrNoScript)
	got, err := sc.RunRO(ctx, guard, nil).Int()
	require.NoError(t, err)
	require.Equal(t, 41, got)
}

// Connection setup and node hooks run before NoRetry can inspect their errors.
func TestNoRetryHookBoundaries(t *testing.T) {
	ctx := t.Context()
	m := miniredis.RunT(t)
	var post *net.OpError
	newClient := func(opt *redis.Options) *redis.Client {
		c := redis.NewClient(opt)
		c.AddHook(replyHook(func(cmd redis.Cmder, err error) error {
			if err != nil {
				return err
			}
			// Never convert a nil *net.OpError to an error on HELLO or EVAL.
			if cmd.Name() == "eval" && post != nil {
				return post
			}
			return nil
		}))
		return c
	}
	ring := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"one": m.Addr()}, NewClient: newClient})
	defer ring.Close()
	cluster := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: []string{m.Addr()}, MaxRedirects: -1, NewClient: newClient,
		ClusterSlots: func(context.Context) ([]redis.ClusterSlot, error) {
			return []redis.ClusterSlot{{Start: 0, End: 16383, Nodes: []redis.ClusterNode{{Addr: m.Addr()}}}}, nil
		},
	})
	defer cluster.Close()

	cold := newClient(&redis.Options{Addr: m.Addr()})
	defer cold.Close()
	for key, client := range map[string]redis.Scripter{"cold": cold, "ring": ring, "cluster": cluster} {
		t.Run(key, func(t *testing.T) {
			guard := script.NoRetry(client)
			const inc = "return redis.call('INCR',KEYS[1])"
			post = nil
			require.NoError(t, guard.Eval(ctx, inc, []string{key}).Err())
			post = &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}
			require.ErrorIs(t, guard.Eval(ctx, inc, []string{key}).Err(), io.EOF)
			got, err := m.Get(key)
			require.NoError(t, err)
			require.Equal(t, "2", got)
		})
	}
}
