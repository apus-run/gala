package script_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
	"github.com/apus-run/gala/components/rdb/script"
)

// This example belongs to the application. Only the script collection is reusable.
const push, pop = "lua/enqueue.lua", "lua/dequeue.lua"

var errBusy = errors.New("release in progress")

type bundle struct{ enqueue, dequeue *rdb.Script }

type publisher struct {
	validatorID string        // Pinned independently by deployment for this Redis process.
	nodes       []*rdb.Client // Fixed for the lifetime of this publisher. Order is irrelevant.
	mu          sync.Mutex
	active      atomic.Pointer[bundle]
}

// Use separate credentials and connections for deployment and execution.
func scriptOptions(addr string) *rdb.Options {
	return &rdb.Options{
		Addr: addr, MaxRetries: -1, DialerRetries: 1, ContextTimeoutEnabled: true,
		DialTimeout: 500 * time.Millisecond, PoolTimeout: 500 * time.Millisecond,
		ReadTimeout: 2 * time.Second, WriteTimeout: time.Second,
	}
}

// Check every node before the first SCRIPT LOAD.
func (p *publisher) validator(ctx context.Context) (*rdb.Client, error) {
	if len(p.nodes) < 2 || p.validatorID == "" {
		return nil, fs.ErrInvalid
	}
	var validator *rdb.Client
	seen := make(map[string]bool)
	for i, c := range p.nodes {
		if c == nil {
			return nil, rdb.ErrNilClient
		}
		info, err := c.InfoMap(ctx, "server").Result()
		if err != nil {
			return nil, fmt.Errorf("inspect node %d: %w", i, err)
		}
		id := info["Server"]["run_id"]
		if id == "" || seen[id] {
			return nil, fs.ErrInvalid
		}
		seen[id] = true
		if id == p.validatorID {
			validator = c
		}
	}
	if validator == nil {
		return nil, errors.New("validator not found")
	}
	return validator, nil
}

func (p *publisher) install(ctx context.Context, final *script.Set) error {
	if ctx == nil || final == nil {
		return fs.ErrInvalid
	}
	if !p.mu.TryLock() {
		return errBusy
	}
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	enqueue, ok1 := final.Lookup(push)
	dequeue, ok2 := final.Lookup(pop)
	if !ok1 || !ok2 {
		return fs.ErrNotExist
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	v, err := p.validator(ctx)
	if err != nil {
		return err
	}
	if err := final.Preload(ctx, v, final.Names()); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	for i, c := range p.nodes {
		if c == v {
			continue
		}
		if err := final.Preload(ctx, c, []string{push, pop}); err != nil {
			return fmt.Errorf("load node %d: %w", i, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.active.Store(&bundle{enqueue, dequeue})
	return nil
}

func node(t *testing.T, index int) *rdb.Client {
	t.Helper()
	dir := os.Getenv("GALA_SCRIPT_TEST_DIR")
	if dir == "" {
		t.Skip("requires three isolated Redis instances")
	}
	opt := scriptOptions(filepath.Join(dir, fmt.Sprintf("%d.sock", index)))
	opt.Network = "unix"
	return connect(t, opt)
}

func connect(t *testing.T, opt *rdb.Options) *rdb.Client {
	t.Helper()
	p, err := rdb.Connect(t.Context(), opt)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	c, ok := rdb.Unwrap(p)
	require.True(t, ok)
	return c
}

func TestPublish(t *testing.T) {
	ctx, v, a, b := t.Context(), node(t, 0), node(t, 1), node(t, 2)
	info, err := v.InfoMap(ctx, "server").Result()
	require.NoError(t, err)
	id := info["Server"]["run_id"] // The fixture owns socket 0 independently of node order.
	require.NotEmpty(t, id)
	p := &publisher{validatorID: id, nodes: []*rdb.Client{a, v, b}}
	marker := fmt.Sprintf("return 9 -- %d", time.Now().UnixNano())
	base := load(t, map[string]string{push: "return 1", pop: "return 2", "cold.lua": marker})
	for _, invalid := range []*script.Set{nil, {}, load(t, map[string]string{push: "return 1"})} {
		require.Error(t, p.install(ctx, invalid))
	}
	fresh, err := base.Override(load(t, map[string]string{push: "return 3", pop: "return 4"}))
	require.NoError(t, err)
	cold, _ := base.Lookup("cold.lua")
	for _, nodes := range [][]*rdb.Client{{v}, {a, b}, {v, a, nil}, {v, a, node(t, 1)}} {
		invalid := &publisher{validatorID: id, nodes: nodes}
		require.Error(t, invalid.install(ctx, base))
	}
	for _, c := range p.nodes {
		require.Equal(t, []bool{false}, cold.Exists(ctx, c).Val())
	}
	// If validation runs too late, the marker leaks to an execution node.
	bad, err := base.Override(load(t, map[string]string{push: marker, "cold.lua": "return ("}))
	require.NoError(t, err)
	require.ErrorContains(t, p.install(ctx, bad), "validate")
	require.Nil(t, p.active.Load())
	require.NoError(t, p.install(ctx, base)) // Immediate correction.
	for _, c := range p.nodes {
		require.Equal(t, []bool{c == v}, cold.Exists(ctx, c).Val())
	}
	old := p.active.Load()

	// Hold the last target until cancellation, then report a bad digest too.
	entered := make(chan struct{})
	attempt, abort := context.WithCancel(ctx)
	defer abort()
	var paused atomic.Bool
	b.AddHook(afterLoad(func(warm context.Context, cmd *redis.StringCmd) {
		if paused.CompareAndSwap(false, true) {
			close(entered)
			<-warm.Done()
			cmd.SetVal("")
		}
	}))
	done := make(chan error, 1)
	go func() { done <- p.install(attempt, fresh) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("publish ended before second target: %v", err)
	}
	require.Same(t, old, p.active.Load())
	require.ErrorIs(t, p.install(ctx, base), errBusy)
	abort()
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, script.ErrDigest)
	require.Same(t, old, p.active.Load())
	require.NoError(t, p.install(ctx, fresh))
	held := p.active.Load()
	require.Error(t, p.install(ctx, nil))
	require.Same(t, held, p.active.Load())
	require.NoError(t, p.install(ctx, base)) // Immediate rollback.
	current := p.active.Load()
	for _, c := range []*rdb.Client{a, b} {
		require.Equal(t, int64(3), held.enqueue.EvalSha(ctx, c, nil).Val())
		require.Equal(t, int64(4), held.dequeue.EvalSha(ctx, c, nil).Val())
		require.Equal(t, int64(1), current.enqueue.EvalSha(ctx, c, nil).Val())
		require.Equal(t, int64(2), current.dequeue.EvalSha(ctx, c, nil).Val())
	}
}

// Lose one integer reply after the server has applied the write.
type lostReply struct {
	net.Conn
	armed *atomic.Bool
}

func (c *lostReply) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if n > 0 && buf[0] == ':' && c.armed.Swap(false) {
		_ = c.Close()
		return 0, io.EOF
	}
	return n, err
}

func TestNoReplay(t *testing.T) {
	for _, mode := range []string{"Run", "Pipeline", "NoRetryEval", "NoRetryEvalSha"} {
		t.Run(mode, func(t *testing.T) {
			ctx, m := t.Context(), miniredis.RunT(t)
			var armed atomic.Bool
			opt := scriptOptions(m.Addr())
			opt.Protocol = 2
			shared := mode == "NoRetryEval" || mode == "NoRetryEvalSha"
			if shared {
				opt.MaxRetries = 0 // Keep go-redis's normal retries for unrelated commands.
			}
			opt.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := new(net.Dialer).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &lostReply{c, &armed}, nil
			}
			c := connect(t, opt)
			s := load(t, map[string]string{push: "return redis.call('INCR',KEYS[1])"})
			if mode != "NoRetryEval" {
				require.NoError(t, s.Preload(ctx, c, s.Names()))
			}
			sc, _ := s.Lookup(push)
			armed.Store(true)
			var err error
			const key = "writes"
			switch {
			case mode == "Pipeline":
				pipe := c.Pipeline()
				sc.Eval(ctx, pipe, []string{key})
				pipe.Ping(ctx)
				_, err = pipe.Exec(ctx)
			case mode == "NoRetryEval":
				err = sc.Eval(ctx, script.NoRetry(c), []string{key}).Err()
			case mode == "NoRetryEvalSha":
				err = sc.EvalSha(ctx, script.NoRetry(c), []string{key}).Err()
			default:
				err = sc.Run(ctx, c, []string{key}).Err()
			}
			if shared {
				require.Positive(t, c.Options().MaxRetries)
			}
			n, getErr := m.Get(key)
			require.NoError(t, getErr)
			require.Equal(t, "1", n)
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestDeadline(t *testing.T) {
	m := miniredis.RunT(t)
	c := connect(t, scriptOptions(m.Addr()))
	release := make(chan struct{})
	defer close(release)
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "SCRIPT") {
			<-release
		}
		return false
	})
	set := load(t, map[string]string{push: "return 1"})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := set.Preload(ctx, c, set.Names())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var op *net.OpError
	require.ErrorAs(t, err, &op)
}
