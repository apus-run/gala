package layercache

import (
	"context"
	"encoding/binary"
	"errors"
	"time"
)

// Flexible returns a cached value while its age is below stale. At age fresh
// it also starts a background refresh. A cold or expired read waits for the
// load. Both ages are measured from the last successful fill; use
// 0 <= fresh <= stale and stale > 0. Use the same windows and loader for a key.
// Concurrent loads for that key share a task within this Cache instance.
// Flexible 在 fresh 内直接返回，从 fresh 起返回旧值并后台刷新；达到 stale
// 或首次读取时等待回源。两个期限都从上次成功回填起算，同实例同键共享回源。
func (c *Typed[V]) Flexible(ctx context.Context, key string, fresh, stale time.Duration, load Loader[V]) (V, error) {
	var value V
	done, err := c.begin(ctx)
	if err != nil {
		return value, err
	}
	defer done()
	if fresh < 0 || stale <= 0 || fresh > stale {
		return value, ErrInvalidTTL
	}
	if load == nil {
		return value, ErrInvalidOptions
	}
	if c.remote != nil {
		if _, ok := c.remote.(CompareAndSwapStore); !ok {
			return value, ErrUnsupported
		}
	}
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	item := ItemOptions{ttl: stale, do: func(task context.Context) (any, error) {
		return load(task, key)
	}}
	for {
		f, err := c.readFlexible(ctx, key, fresh, item, &value)
		// A concurrent fill can finish between the probe and task admission.
		// Re-read the new generation; never retry a loader that already ran.
		if err == ErrInvalidated && !c.IsNotFound(err) {
			continue
		}
		if err != nil || f == nil {
			return value, err
		}
		raw, err := c.wait(ctx, f)
		memoFrom(ctx).invalidate(memoKey{c.Cache, key})
		if err != nil {
			return value, err
		}
		err = c.decodeResult(c.prefix+key, raw.([]byte), &value)
		return value, err
	}
}

// readFlexible decodes a usable hit into dst. Only a caller that must wait for
// the origin receives a flight.
func (c *Cache) readFlexible(ctx context.Context, key string, fresh time.Duration, item ItemOptions, dst any) (*flight, error) {
	t := c.retain(c.prefix + key)
	defer c.release(t)
	entry, err := c.readCache(ctx, t, false)
	background := false
	if err == nil {
		kind, _, err := envelope(entry.Data)
		if err != nil {
			return nil, &OpError{"decode", t.key, err}
		}
		if kind == 1 {
			return nil, c.notFound()
		}
		// Older and ordinary Set entries have no age. Load once to establish it.
		if hasFlexibleStamp(entry.Data) {
			age := time.Since(flexibleStoredAt(entry.Data))
			if age < item.ttl {
				if err := c.decodeResult(t.key, entry.Data, dst); err != nil || age < fresh {
					return nil, err
				}
				background = true
			}
		}
	} else if !confirmedCacheMiss(err) {
		return nil, err
	}
	item.flexible = &entry
	var after func(error)
	if background {
		after = func(err error) {
			if err != nil && !c.IsNotFound(err) && !errors.Is(err, ErrInvalidated) && !errors.Is(err, ErrClosed) {
				c.incr(statRefreshError)
				c.backgroundError(err)
			}
		}
	}
	f, err := c.startTask(ctx, "flexible", []*ticket{t}, func(task context.Context) (any, error) {
		if background {
			c.incr(statRefresh)
		}
		return c.loadOrigin(task, key, t, item, background)
	}, after)
	if background {
		if err != nil {
			if stop := c.contextError(ctx); stop != nil {
				return nil, stop
			}
			after(err)
		}
		return nil, nil
	}
	return f, err
}

// swapFlexible runs under the key gate. Even a known mismatch proves our L1
// snapshot is obsolete; fence older local reads before releasing the gate.
func (c *Cache) swapFlexible(ctx context.Context, t *ticket, item ItemOptions, data []byte) (bool, error) {
	ttl := item.ttl
	switch {
	case data == nil:
		ttl = 0
	case isNegative(data):
		ttl = c.ttl(ttl, true)
	}
	limit := time.Now().Add(ttl)
	op, cancel := context.WithTimeout(ctx, c.opts.remoteTimeout)
	defer cancel()
	deadline, swapped, err := c.remote.(CompareAndSwapStore).CompareAndSwap(op, t.key, item.flexible.Data, data, ttl)
	if err == nil && swapped && data != nil && deadline.IsZero() {
		err = ErrInvalidTTL
	}
	committed := err == nil && swapped && (data != nil || item.flexible.Data != nil)
	c.invalidate(t, false)
	c.removeLocal(t.key)
	if x := c.contextError(op); x != nil {
		err = x
	}
	if err != nil {
		return committed, &OpError{"compare-and-swap", t.key, err}
	}
	if !swapped {
		return false, ErrNotStored
	}
	if data != nil {
		if deadline.After(limit) {
			deadline = limit
		}
		c.setLocal(t.key, Entry{Data: data}, deadline)
	}
	return committed, nil
}

// A rejected CAS establishes that the local snapshot is obsolete. Read the
// winner from L2 once, respecting the waiting caller's hard age limit.
func (c *Cache) flexibleWinner(ctx context.Context, t *ticket, stale time.Duration) ([]byte, error) {
	winner, err := c.readCache(ctx, t, true)
	if confirmedCacheMiss(err) {
		return nil, ErrInvalidated
	}
	if err != nil {
		return nil, err
	}
	if hasFlexibleStamp(winner.Data) && time.Since(flexibleStoredAt(winner.Data)) >= stale {
		return nil, ErrInvalidated
	}
	return winner.Data, nil
}

// Version 3 adds the write time after the existing kind byte. Keeping it in
// the same record makes L2 reads atomic and preserves age across L1 refills.
const flexibleVersion = 3
const flexibleHeaderSize = 4 + 8

func stampFlexible(data []byte, now time.Time) []byte {
	stamped := make([]byte, flexibleHeaderSize+len(data)-4)
	copy(stamped, data[:4])
	stamped[2] = flexibleVersion
	binary.BigEndian.PutUint64(stamped[4:], uint64(now.UnixNano()))
	copy(stamped[flexibleHeaderSize:], data[4:])
	return stamped
}

func hasFlexibleStamp(data []byte) bool {
	data = originalPacket(data)
	return len(data) >= flexibleHeaderSize && data[2] == flexibleVersion
}

func flexibleStoredAt(data []byte) time.Time {
	return time.Unix(0, int64(binary.BigEndian.Uint64(originalPacket(data)[4:])))
}
