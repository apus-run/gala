package layercache

import (
	"context"
	"crypto/rand"
	"time"
)

// Touch renews a live positive value's TTL and preserves its Flexible age.
// In local-only mode ttl is applied directly; with L2 configured, L1 remains capped by LocalTTL.
// It reports false for a missing, expired or negative entry.
func (c *Cache) Touch(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, ErrInvalidTTL
	}
	return c.changeExisting(ctx, key, ttl, nil)
}

// Pull atomically consumes a positive value from the authoritative cache.
// A decode failure leaves the value intact. A lost deletion reply returns an
// error and no value. A confirmed deletion can accompany a late context error.
func (c *Typed[V]) Pull(ctx context.Context, key string) (V, bool, error) {
	var v V
	ok, err := c.changeExisting(ctx, key, 0, func(data []byte) error {
		var candidate V
		err := c.decodeResult(c.prefix+key, data, &candidate)
		v = candidate
		return err
	})
	if !ok {
		var zero V
		return zero, false, err
	}
	return v, true, err
}

// Touch renews the entry identified by prefix and id.
func (c *T[K, V]) Touch(ctx context.Context, prefix string, id K, ttl time.Duration) (bool, error) {
	return c.Typed.Touch(ctx, c.key(prefix, id), ttl)
}

// Pull atomically consumes the entry identified by prefix and id.
func (c *T[K, V]) Pull(ctx context.Context, prefix string, id K) (V, bool, error) {
	return c.Typed.Pull(ctx, c.key(prefix, id))
}

// A positive ttl replaces the snapshot with a renewed revision. A zero ttl
// consumes it. Only a definite CAS mismatch authorizes another attempt.
func (c *Cache) changeExisting(ctx context.Context, key string, ttl time.Duration, decode func([]byte) error) (bool, error) {
	done, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	cas, ok := c.remote.(CompareAndSwapStore)
	if c.remote != nil && !ok {
		return false, ErrUnsupported
	}
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	t := c.retain(c.prefix + key)
	defer c.release(t)
	if err := c.lockKey(ctx, t); err != nil {
		return false, err
	}
	defer unlockKey(t)
	if c.remote != nil {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, c.opts.remoteTimeout)
		defer stop()
		c.invalidate(t, false)
		c.removeLocal(t.key)
	}
	defer memoFrom(ctx).invalidate(memoKey{c, key})
	consume := ttl == 0
	for {
		if err := c.contextError(ctx); err != nil {
			return false, err
		}
		var e Entry
		if c.remote == nil {
			var hit bool
			e, hit = c.getLocal(t.key)
			if !hit {
				return false, nil
			}
		} else {
			e, err = c.remote.Get(ctx, t.key)
		}
		if err == nil {
			err = validateSnapshot(e)
		}
		if err != nil {
			if confirmedCacheMiss(err) {
				return false, c.contextError(ctx)
			}
			return false, &OpError{"get", t.key, err}
		}
		if isNegative(e.Data) {
			return false, c.contextError(ctx)
		}
		var replacement []byte
		var deadline time.Time
		event := EventDelete
		if ttl > 0 {
			replacement = renewedPacket(e.Data)
			deadline = time.Now().Add(ttl)
			event = EventSet
		} else if err := decode(e.Data); err != nil {
			return false, err
		}
		if err := c.contextError(ctx); err != nil {
			return false, err
		}
		if cas == nil && !time.Now().Before(e.ExpiresAt) {
			return false, nil
		}
		if cas != nil {
			expiry, swapped, err := cas.CompareAndSwap(ctx, t.key, e.Data, replacement, ttl)
			if err == nil && swapped && replacement != nil && expiry.IsZero() {
				err = ErrInvalidTTL
			}
			if err != nil {
				c.invalidate(t, consume)
				return false, &OpError{"compare-and-swap", t.key, err}
			}
			if !swapped {
				continue
			}
			if expiry.Before(deadline) {
				deadline = expiry
			}
		}
		c.invalidate(t, consume)
		c.removeLocal(t.key)
		c.send(event, key)
		if err := c.contextError(ctx); err != nil {
			return true, err
		}
		if replacement != nil {
			if c.remote == nil {
				c.putLocal(t.key, Entry{Data: replacement}, deadline)
			} else {
				c.setLocal(t.key, Entry{Data: replacement}, deadline)
			}
		}
		return true, nil
	}
}

// Version 4 wraps one v1/v2/v3 packet with a unique revision. Repeated Touch
// replaces the revision, so the packet size and the original age stay constant.
const touchVersion = 4
const touchHeaderSize = 3 + 16

func renewedPacket(data []byte) []byte {
	inner := originalPacket(data)
	b := make([]byte, touchHeaderSize+len(inner))
	copy(b, "LC")
	b[2] = touchVersion
	rand.Read(b[3:touchHeaderSize])
	copy(b[touchHeaderSize:], inner)
	return b
}

func originalPacket(data []byte) []byte {
	if len(data) >= 3 && string(data[:2]) == "LC" && data[2] == touchVersion {
		if len(data) < touchHeaderSize+4 || data[touchHeaderSize+2] == touchVersion {
			return nil
		}
		return data[touchHeaderSize:]
	}
	return data
}
