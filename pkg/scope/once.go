// Once / OnceFor 在一个工作单元内复用计算结果。例如中间件和 handler 都要查同一用户时，
// 可在包级用 OnceFor 包装查询函数，两处再用同一个 ctx 和用户 ID 调用它。
// 每个包装函数有自己的缓存。在 handler 里反复创建包装函数会触发重复查询。
// 键应覆盖影响结果的输入，例如同一单元可查询多个租户时，键应包含租户和用户 ID。
//
// 调用包装函数前需要已有工作单元。嵌套查询要传递回调收到的 ctx，以便检测循环依赖。
// 并发等待者可以各自取消。普通错误会和结果一起缓存。计算发生 panic，或计算方因自身
// context 取消、超时而返回相应错误时，后续调用可以重试。跨投递的业务幂等需要单独处理。

package scope

import (
	"context"
	"errors"
	"sync"
)

// computingKey carries the values that the calls that led to ctx are
// computing, innermost first.
type computingKey struct{}

// A computing is one value being computed, and the value whose computation
// called it.
type computing struct {
	table  *memoTable
	memo   *memo
	parent *computing
}

// A memoTable coordinates in-flight calls and remembers their results.
type memoTable struct {
	mu     sync.Mutex
	values map[any]*memo
	// waits counts, for each value being computed, the waits of its calls
	// for other values, so a wait that would close a cycle panics instead
	// of hanging.
	waits map[*memo]map[*memo]int
}

// A memo is one remembered value. done closes once value and err are set,
// or once forgotten is, when the call that computed them stopped without a
// result to keep.
type memo struct {
	done      chan struct{}
	value     any
	err       error
	forgotten bool
}

// Once wraps fn so concurrent callers share its result within one work unit.
// Construct the wrapper once and pass fn's context through nested calls.
func Once[T any](fn func(context.Context) (T, error)) func(context.Context) (T, error) {
	run := OnceFor(func(ctx context.Context, _ struct{}) (T, error) { return fn(ctx) })
	return func(ctx context.Context) (T, error) { return run(ctx, struct{}{}) }
}

type memoKey[K comparable] struct {
	owner *byte
	key   K
}

// OnceFor memoizes fn per key and work unit. Pass fn's context to nested
// computations. Callers with a canceled context return its error immediately.
// Waiters may cancel independently.
// Ordinary errors are cached. Panics and failures caused by the computing
// caller's cancellation allow retry. Cyclic calls using fn's context panic.
func OnceFor[K comparable, T any](fn func(context.Context, K) (T, error)) func(context.Context, K) (T, error) {
	owner := new(byte)
	return func(ctx context.Context, key K) (T, error) {
		u := unitFrom(ctx)
		if u == nil {
			panic("scope: OnceFor requires a work unit")
		}
		value, err := u.memos.once(ctx, memoKey[K]{owner, key}, func(ctx context.Context) (any, error) {
			return fn(ctx, key)
		})
		result, _ := value.(T) // A nil interface result is the zero T.
		return result, err
	}
}

func (table *memoTable) once(ctx context.Context, key any, compute func(context.Context) (any, error)) (any, error) {
	chain, _ := ctx.Value(computingKey{}).(*computing)
	if chain != nil && chain.table != table {
		chain = nil // A nested New starts an independent call chain.
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m, found, counted := table.acquire(key, chain)
		if !found {
			current := &computing{table: table, memo: m, parent: chain}
			table.compute(context.WithValue(ctx, computingKey{}, current), key, m, compute)

			return m.value, m.err
		}

		ended := false
		select {
		case <-m.done:
		case <-ctx.Done():
			ended = true
		}
		if counted {
			table.mu.Lock()
			table.count(chain, m, -1)
			table.mu.Unlock()
		}
		switch {
		case ended:
			return nil, ctx.Err()
		case !m.forgotten:
			return m.value, m.err
		}
	}
}

// acquire either reserves a new computation or joins an existing one. The
// caller removes the dependency after waking only if it was counted here.
func (table *memoTable) acquire(key any, chain *computing) (entry *memo, found, counted bool) {
	table.mu.Lock()
	defer table.mu.Unlock()
	m, found := table.values[key]
	switch {
	case !found:
		m = &memo{done: make(chan struct{})}
		if table.values == nil {
			table.values = map[any]*memo{}
		}
		table.values[key] = m
	case isDone(m):
		return m, true, false
	case chain != nil && table.cycles(m, chain, make(map[*memo]bool)):
		panic("scope: cyclic dependency in Once or OnceFor")
	default:
		table.count(chain, m, 1)
	}
	return m, found, found && chain != nil
}

func isDone(m *memo) bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// cycles reports whether waiting for m from a call that computes chain's
// values would wait forever: m is one of them, or m's computation waits,
// through other values, for one of them. table.mu is held.
func (table *memoTable) cycles(m *memo, chain *computing, seen map[*memo]bool) bool {
	if seen[m] || isDone(m) {
		return false
	}
	seen[m] = true
	for c := chain; c != nil; c = c.parent {
		if c.memo == m {
			return true
		}
	}
	for waited := range table.waits[m] {
		if table.cycles(waited, chain, seen) {
			return true
		}
	}

	return false
}

// count adds delta to the waits for m of each value that chain computes,
// since each of them waits for m too. table.mu is held.
func (table *memoTable) count(chain *computing, m *memo, delta int) {
	for c := chain; c != nil; c = c.parent {
		waits := table.waits[c.memo]
		if waits == nil {
			waits = map[*memo]int{}
			if table.waits == nil {
				table.waits = map[*memo]map[*memo]int{}
			}
			table.waits[c.memo] = waits
		}
		if waits[m] += delta; waits[m] == 0 {
			delete(waits, m)
		}
		if len(waits) == 0 {
			delete(table.waits, c.memo)
		}
	}
}

func (table *memoTable) compute(ctx context.Context, key any, m *memo, compute func(ctx context.Context) (any, error)) {
	finished := false
	defer func() {
		stopped := ctx.Err() != nil && (errors.Is(m.err, context.Canceled) || errors.Is(m.err, context.DeadlineExceeded))
		if !finished || stopped {
			table.mu.Lock()
			delete(table.values, key)
			m.forgotten = true
			table.mu.Unlock()
		}
		close(m.done)
	}()

	m.value, m.err = compute(ctx)
	finished = true
}
