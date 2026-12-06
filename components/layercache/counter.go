package layercache

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"
)

// CounterStore adds a signed int64 to an existing decimal integer atomically,
// retaining its absolute expiry. A missing or expired key returns 0, false, nil.
// Malformed integers and overflow leave the key unchanged.
type CounterStore interface {
	Increment(ctx context.Context, key string, by int64) (int64, bool, error)
}

var (
	// ErrNotInteger reports an invalid stored counter.
	ErrNotInteger = errors.New("layercache: counter is not an integer")
	// ErrCounterOverflow reports an addition outside signed int64.
	ErrCounterOverflow = errors.New("layercache: counter overflow")
)

const counterDomain = "\x00layercache:counter:"

// SetCounter initializes or replaces a counter and its TTL. Counters have
// their own key domain and may share a logical name with a cached value.
func (c *Cache) SetCounter(ctx context.Context, key string, value int64, ttl time.Duration) error {
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	_, _, err := c.updateCounter(ctx, key, value, ttl, true)
	return err
}

// Increment adds by to an existing counter. Use by=0 to read its current
// value. With L2 configured, all instances operate directly on that backend.
func (c *Cache) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	return c.updateCounter(ctx, key, by, 0, false)
}

// IncrementOrAdd adds by to a live counter, preserving its expiry. If the
// counter is missing or expired, it creates it with initial value by and the
// positive createTTL. With L2 enabled it requires [CounterStore] and
// [ConditionalStore]. A lost write reply may mean the count already changed.
func (c *Cache) IncrementOrAdd(ctx context.Context, key string, by int64, createTTL time.Duration) (int64, error) {
	if createTTL <= 0 {
		return 0, ErrInvalidTTL
	}
	total, _, err := c.updateCounter(ctx, key, by, createTTL, false)
	return total, err
}

func (c *Cache) updateCounter(ctx context.Context, key string, amount int64, ttl time.Duration, replace bool) (int64, bool, error) {
	done, err := c.begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer done()
	store, ok := c.remote.(CounterStore)
	if c.remote != nil && !ok {
		return 0, false, ErrUnsupported
	}
	var conditional ConditionalStore
	if store != nil && !replace && ttl > 0 {
		conditional, ok = c.remote.(ConditionalStore)
		if !ok {
			return 0, false, ErrUnsupported
		}
	}
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	t := c.retain(counterDomain + c.prefix + key)
	defer c.release(t)
	if err := c.lockKey(ctx, t); err != nil {
		return 0, false, err
	}
	defer unlockKey(t)
	if store != nil {
		if replace {
			deadline, err := c.writeRemote(ctx, t.key, []byte(strconv.FormatInt(amount, 10)), ttl, SetAlways)
			return amount, !deadline.IsZero(), err
		}
		return c.incrementRemoteCounter(ctx, store, conditional, t.key, amount, ttl)
	}
	if !replace {
		n, found, err := c.incrementLocalCounter(t.key, amount)
		if found || err != nil || ttl == 0 {
			return n, found, err
		}
	}
	entry := Entry{Data: strconv.AppendInt(nil, amount, 10), ExpiresAt: time.Now().Add(ttl)}
	c.local.Set(t.key, entry, ttl)
	return amount, true, nil
}

func (c *Cache) incrementRemoteCounter(ctx context.Context, store CounterStore, conditional ConditionalStore, key string, by int64, createTTL time.Duration) (int64, bool, error) {
	op, cancel := context.WithTimeout(ctx, c.opts.remoteTimeout)
	defer cancel()
	for {
		if err := c.contextError(op); err != nil {
			return 0, false, err
		}
		n, found, err := store.Increment(op, key, by)
		if err != nil {
			return 0, false, &OpError{"increment", key, err}
		}
		if err := c.contextError(op); err != nil || found || conditional == nil {
			return n, found, err
		}
		deadline, stored, err := conditional.SetIf(op, key, strconv.AppendInt(nil, by, 10), createTTL, SetIfAbsent)
		if err != nil {
			return 0, false, &OpError{"set-if-absent", key, err}
		}
		if stored {
			if deadline.IsZero() {
				return 0, false, &OpError{"set-if-absent", key, ErrInvalidTTL}
			}
			return by, true, c.contextError(op)
		}
		// Only a confirmed NX rejection lets us try the increment again.
	}
}

// The caller holds the counter's key gate through a possible creation on miss.
func (c *Cache) incrementLocalCounter(key string, by int64) (int64, bool, error) {
	entry, ok := c.local.Get(key)
	if !ok || entry.ExpiresAt.IsZero() || !time.Now().Before(entry.ExpiresAt) {
		return 0, false, nil
	}
	digits := string(entry.Data)
	old, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || strconv.FormatInt(old, 10) != digits {
		return 0, false, ErrNotInteger
	}
	if by > 0 && old > math.MaxInt64-by || by < 0 && old < math.MinInt64-by {
		return 0, false, ErrCounterOverflow
	}
	if remaining := time.Until(entry.ExpiresAt); remaining > 0 {
		total := old + by
		entry.Data = strconv.AppendInt(nil, total, 10)
		c.local.Set(key, entry, remaining)
		return total, true, nil
	}
	return 0, false, nil
}
