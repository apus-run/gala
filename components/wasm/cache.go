package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/tetratelabs/wazero"
)

// A slot is reserved during compilation. Only idle, ready slots can be evicted,
// so the bound covers in-flight compiles and concurrent instantiations too.
type moduleCache struct {
	mu        sync.Mutex
	entries   map[[sha256.Size]byte]*compiled
	capacity  int
	clock     uint64
	available chan struct{}
	stop      context.Context
	compiling sync.WaitGroup
}

type compiled struct {
	ready   chan struct{}
	module  wazero.CompiledModule
	err     error
	users   int
	touched uint64
}

func newModuleCache(n int, stop context.Context) moduleCache {
	if stop == nil {
		stop = context.Background()
	}
	return moduleCache{
		capacity:  n,
		entries:   make(map[[sha256.Size]byte]*compiled),
		available: make(chan struct{}),
		stop:      stop,
	}
}

func (c *moduleCache) acquire(ctx context.Context, engine wazero.Runtime, code []byte) (*compiled, error) {
	hash := sha256.Sum256(code)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.clock++
		if e := c.entries[hash]; e != nil {
			e.users++
			e.touched = c.clock
			c.mu.Unlock()
			return c.wait(ctx, e)
		}
		if len(c.entries) == c.capacity && !c.evict(ctx) {
			available := c.available
			c.mu.Unlock()
			select {
			case <-available:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		e := &compiled{ready: make(chan struct{}), users: 1, touched: c.clock}
		c.entries[hash] = e
		c.compiling.Add(1)
		c.mu.Unlock()

		// Evaluate Clone in the caller, only on a miss. Compilation can
		// outlive this call, which may immediately recycle its input.
		go c.compile(engine, hash, bytes.Clone(code), e)
		return c.wait(ctx, e)
	}
}

func (c *moduleCache) compile(engine wazero.Runtime, hash [sha256.Size]byte, code []byte, e *compiled) {
	defer c.compiling.Done()
	module, err := compileCommand(c.stop, engine, code)
	c.mu.Lock()
	if err != nil {
		if c.stop.Err() != nil {
			e.err = ErrClosed
		} else {
			e.err = ErrModule
		}
		delete(c.entries, hash)
		c.notify()
	} else {
		e.module = module
		if e.users == 0 {
			c.notify()
		}
	}
	close(e.ready)
	c.mu.Unlock()
}

// Isolate compiler failures in this goroutine. Keep cache bookkeeping
// outside the recovery boundary so errors and panics wake the same waiters.
func compileCommand(ctx context.Context, engine wazero.Runtime, code []byte) (result wazero.CompiledModule, err error) {
	defer func() {
		if recover() != nil {
			result, err = nil, ErrModule
		}
	}()
	module, err := engine.CompileModule(ctx, code)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result == nil {
			_ = module.Close(context.WithoutCancel(ctx))
		}
	}()
	start := module.ExportedFunctions()["_start"]
	if start == nil || len(start.ParamTypes()) != 0 || len(start.ResultTypes()) != 0 {
		return nil, ErrModule
	}
	return module, nil
}

func (c *moduleCache) wait(ctx context.Context, e *compiled) (*compiled, error) {
	select {
	case <-e.ready:
		if e.err != nil {
			c.release(e)
			return nil, e.err
		}
		return e, nil
	case <-ctx.Done():
		c.release(e)
		return nil, ctx.Err()
	}
}

func (c *moduleCache) release(e *compiled) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.users--
	if e.users == 0 && e.module != nil {
		c.notify()
	}
}

// evict runs under the cache lock to avoid recompiling the same hash while
// wazero is still dropping the previous compiled image.
func (c *moduleCache) evict(ctx context.Context) bool {
	var victim [sha256.Size]byte
	var oldest *compiled
	for key, e := range c.entries {
		if e.users == 0 && e.module != nil && (oldest == nil || e.touched < oldest.touched) {
			oldest = e
			victim = key
		}
	}
	if oldest == nil {
		return false
	}
	delete(c.entries, victim)
	oldest.module.Close(context.WithoutCancel(ctx))
	return true
}

func (c *moduleCache) notify() {
	close(c.available)
	c.available = make(chan struct{})
}

func (c *moduleCache) close(ctx context.Context) error {
	c.compiling.Wait()
	var err error
	for _, e := range c.entries {
		if e.module != nil {
			err = errors.Join(err, e.module.Close(ctx))
		}
	}
	clear(c.entries)
	return err
}
