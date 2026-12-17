package layercache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Typed is a thin value adapter; all types share the same serialized Cache.
// Use distinct namespaces/key domains for incompatible schemas.
// Typed 是薄薄的值适配层；所有类型共享同一个序列化 Cache。
// 不兼容的 schema 请使用不同的 namespace/key 域。
type Typed[V any] struct{ *Cache }

// NewTyped wraps c with a typed view | NewTyped 为 c 包一层泛型视图。
func NewTyped[V any](c *Cache) *Typed[V] {
	if c == nil {
		panic("layercache: nil cache")
	}
	return &Typed[V]{c}
}

// Get reads and decodes into V | Get 读取并解码为 V。
func (c *Typed[V]) Get(ctx context.Context, key string) (V, error) {
	var v V
	err := c.Cache.Get(ctx, key, &v)
	return v, err
}

// Lookup returns the decoded value and true on a hit, including a stored zero value.
// A miss or negative-cache entry returns the zero value, false, and nil.
// Read and decode failures return the zero value, false, and the error.
// Lookup 命中时返回解码值和 true，缓存的零值也算命中。
// 未命中或命中负缓存时返回零值、false 和 nil；读取或解码失败时返回零值、false 和错误。
func (c *Typed[V]) Lookup(ctx context.Context, key string) (V, bool, error) {
	v, err := c.Get(ctx, key)
	if err == nil {
		return v, true, nil
	}
	var zero V
	if confirmedCacheMiss(err) || c.IsNotFound(err) {
		return zero, false, nil
	}
	return zero, false, err
}

// GetSkippingLocal reads L2 only | GetSkippingLocal 仅读远端层。
func (c *Typed[V]) GetSkippingLocal(ctx context.Context, key string) (V, error) {
	var v V
	err := c.Cache.GetSkippingLocal(ctx, key, &v)
	return v, err
}

// Explicit typed arguments take precedence over Value/Do item options. Clip
// prevents append from modifying a caller-owned backing array with spare capacity.
// 显式的泛型参数优先于 Value/Do 条目选项。Clip 防止 append 修改调用方
// 拥有的、还有富余容量的底层数组。
func (c *Typed[V]) Set(ctx context.Context, key string, value V, opts ...ItemOption) error {
	return c.Cache.Set(ctx, key, append(slices.Clip(opts), Value(value), Do(nil))...)
}

// SetMany writes values with one base TTL and returns the sorted logical keys
// whose writes were acknowledged. A partial result may accompany an error.
// A missing receipt is ambiguous and is never retried by the coordinator.
func (c *Typed[V]) SetMany(ctx context.Context, values map[string]V, ttl time.Duration) ([]string, error) {
	done, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if _, err := c.item([]ItemOption{TTL(ttl)}); err != nil {
		return nil, err
	}
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	writes := make(map[string][]byte, len(values))
	tickets := make([]*ticket, 0, len(values))
	defer func() {
		for _, t := range tickets {
			c.release(t)
		}
	}()
	var errs error
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if err := c.contextError(ctx); err != nil {
			return nil, errors.Join(errs, err)
		}
		physical := c.prefix + key
		data, err := c.encode(values[key], false)
		if err != nil {
			errs = errors.Join(errs, &OpError{"encode", physical, err})
			continue
		}
		tickets = append(tickets, c.retain(physical))
		writes[physical] = data
	}
	keys, err := c.commitBatch(ctx, tickets, writes, ttl, true, nil)
	return keys, errors.Join(errs, err)
}

// GetOrLoad runs the read-through path with a typed loader
// | GetOrLoad 用泛型加载器执行读穿透路径。
func (c *Typed[V]) GetOrLoad(ctx context.Context, key string, load Loader[V], opts ...ItemOption) (V, error) {
	var v V
	if load == nil {
		return v, ErrInvalidOptions
	}
	options := append(slices.Clip(opts), Value(&v), Do(func(task context.Context) (any, error) { return load(task, key) }))
	err := c.Once(ctx, key, options...)
	return v, err
}
func (c *Typed[V]) MGet(ctx context.Context, keys []string, load BatchLoader[V]) (map[string]V, error) {
	done, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	var do func(context.Context, []string) (map[string]any, error)
	if load != nil {
		do = func(task context.Context, missing []string) (map[string]any, error) {
			v, err := load(task, missing)
			out := make(map[string]any, len(missing))
			for _, key := range missing {
				if stop := c.contextError(task); stop != nil {
					return out, errors.Join(err, stop)
				}
				if value, ok := v[key]; ok {
					out[key] = value
				}
			}
			return out, err
		}
	}
	var reads map[string]memoRead
	scope := memoFrom(ctx)
	if scope != nil {
		reads = make(map[string]memoRead, len(keys))
	}
	raw, errs := c.mget(ctx, keys, do, scope, reads)
	// A slow batch can outlive earlier hits. Recheck only expired keys
	// once, without invoking the loader again: L2 may still be live.
	var expired []string
	now := time.Now()
	for key, e := range raw {
		if !e.ExpiresAt.IsZero() && !now.Before(e.ExpiresAt) {
			expired = append(expired, key)
		}
	}
	if len(expired) != 0 && errs == nil {
		fresh, err := c.mget(ctx, expired, nil, scope, reads)
		maps.Copy(raw, fresh)
		errs = err
	}
	out := make(map[string]V, len(raw))
	for key, e := range raw {
		if err := c.contextError(ctx); err != nil {
			return out, errors.Join(errs, err)
		}
		if !e.ExpiresAt.IsZero() && !time.Now().Before(e.ExpiresAt) {
			continue
		}
		r := memoRead{key: memoKey{c.Cache, key}}
		if read, pending := reads[key]; pending {
			r = read
		}
		var v V
		err := r.finish(ctx, e, &v)
		if err == nil {
			out[key] = v
		} else if !(e.Data == nil && err == ErrMiss) && !(isNegative(e.Data) && c.IsNotFound(err)) {
			errs = errors.Join(errs, err)
		}
	}
	return out, errs
}

// T mirrors JetCache's ordered-ID facade. Prefix/id concatenation is explicit;
// applications must choose non-colliding key domains and separators. Raw-key
// operations and coordinator lifecycle are available explicitly through Typed.
// T 对应 JetCache 的有序 ID 门面。前缀/id 拼接是显式的；应用必须自选不冲突
// 的 key 域与分隔符。裸 key 操作与协调器生命周期请显式通过 Typed 使用。
type T[K cmp.Ordered, V any] struct{ Typed *Typed[V] }

// NewT wraps c with an ordered-ID view | NewT 为 c 包一层有序 ID 视图。
func NewT[K cmp.Ordered, V any](c *Cache) *T[K, V] { return &T[K, V]{NewTyped[V](c)} }
func (c *T[K, V]) key(prefix string, id K) string {
	return prefix + c.Typed.opts.separator + fmt.Sprint(id)
}
func (c *T[K, V]) Set(ctx context.Context, prefix string, id K, v V, opts ...ItemOption) error {
	return c.Typed.Set(ctx, c.key(prefix, id), v, opts...)
}

// SetMany delegates to [Typed.SetMany] and returns the confirmed IDs in ascending
// order, including when some writes fail.
func (c *T[K, V]) SetMany(ctx context.Context, prefix string, values map[K]V, ttl time.Duration) ([]K, error) {
	byKey := make(map[string]V, len(values))
	ids := make(map[string]K, len(values))
	for id, value := range values {
		key := c.key(prefix, id)
		if _, exists := ids[key]; exists {
			return nil, fmt.Errorf("%w: multiple IDs map to key %q", ErrInvalidOptions, key)
		}
		byKey[key] = value
		ids[key] = id
	}
	keys, err := c.Typed.SetMany(ctx, byKey, ttl)
	confirmed := make([]K, len(keys))
	for i, key := range keys {
		confirmed[i] = ids[key]
	}
	slices.Sort(confirmed)
	return confirmed, err
}

func (c *T[K, V]) Get(ctx context.Context, prefix string, id K, load func(context.Context, K) (V, error)) (V, error) {
	if load == nil {
		return c.Typed.Get(ctx, c.key(prefix, id))
	}
	return c.GetOrLoad(ctx, prefix, id, load)
}

// Lookup applies [Typed.Lookup] to the key formed from prefix and id.
func (c *T[K, V]) Lookup(ctx context.Context, prefix string, id K) (V, bool, error) {
	return c.Typed.Lookup(ctx, c.key(prefix, id))
}

func (c *T[K, V]) GetOrLoad(ctx context.Context, prefix string, id K, load func(context.Context, K) (V, error), opts ...ItemOption) (V, error) {
	return c.Typed.GetOrLoad(ctx, c.key(prefix, id), loaderForID(id, load), opts...)
}

// Flexible applies [Typed.Flexible] to the prefix and ID, passing the ID to load.
func (c *T[K, V]) Flexible(ctx context.Context, prefix string, id K, fresh, stale time.Duration, load func(context.Context, K) (V, error)) (V, error) {
	return c.Typed.Flexible(ctx, c.key(prefix, id), fresh, stale, loaderForID(id, load))
}

func loaderForID[K, V any](id K, load func(context.Context, K) (V, error)) Loader[V] {
	if load == nil {
		return nil
	}
	return func(task context.Context, _ string) (V, error) { return load(task, id) }
}

func (c *T[K, V]) GetSkippingLocal(ctx context.Context, prefix string, id K) (V, error) {
	return c.Typed.GetSkippingLocal(ctx, c.key(prefix, id))
}
func (c *T[K, V]) InvalidateLocal(ctx context.Context, prefix string, id K) error {
	return c.Typed.InvalidateLocal(ctx, c.key(prefix, id))
}
func (c *T[K, V]) Delete(ctx context.Context, prefix string, id K) error {
	return c.Typed.Delete(ctx, c.key(prefix, id))
}
func (c *T[K, V]) Exists(ctx context.Context, prefix string, id K) (bool, error) {
	return c.Typed.Exists(ctx, c.key(prefix, id))
}

// MGet deduplicates repeated IDs and returns [ErrInvalidOptions] before reading
// the cache if distinct IDs map to the same key. Batch errors can accompany partial results.
// MGet 对重复 ID 去重，不同 ID 映射到同一键时在读取前返回 ErrInvalidOptions。
// 批量读取可以同时返回部分成功结果和错误。
func (c *T[K, V]) MGet(ctx context.Context, prefix string, ids []K, load func(context.Context, []K) (map[K]V, error)) (map[K]V, error) {
	reverse := make(map[string]K, len(ids))
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		k := c.key(prefix, id)
		if previous, seen := reverse[k]; seen {
			if previous != id {
				return nil, fmt.Errorf("%w: multiple IDs map to key %q", ErrInvalidOptions, k)
			}
			continue
		}
		reverse[k] = id
		keys = append(keys, k)
	}
	var fn BatchLoader[V]
	if load != nil {
		fn = func(task context.Context, missing []string) (map[string]V, error) {
			m := make([]K, 0, len(missing))
			for _, k := range missing {
				m = append(m, reverse[k])
			}
			slices.Sort(m)
			values, err := load(task, m)
			out := make(map[string]V, len(values))
			for _, k := range missing {
				if v, ok := values[reverse[k]]; ok {
					out[k] = v
				}
			}
			return out, err
		}
	}
	values, err := c.Typed.MGet(ctx, keys, fn)
	out := make(map[K]V, len(values))
	for key, v := range values {
		out[reverse[key]] = v
	}
	return out, err
}

// mget is called inside Typed.MGet's lifetime registration, including decoding.
// mget 在 Typed.MGet 的生命周期注册内被调用，包括解码。
func (c *Cache) mget(ctx context.Context, keys []string, load func(context.Context, []string) (map[string]any, error), scope *memoScope, reads map[string]memoRead) (map[string]Entry, error) {
	result := make(map[string]Entry)
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var ts []*ticket
	defer func() {
		for _, t := range ts {
			c.release(t)
		}
	}()
	var errs error
	for _, key := range keys {
		if err := c.contextError(ctx); err != nil {
			return result, err
		}
		if scope != nil {
			r, hit := c.observe(scope, key, load != nil)
			if hit {
				result[key] = r.observed.Entry
				continue
			}
			reads[key] = r
		}
		if e, ok := c.getLocal(c.prefix + key); ok {
			_, _, err := envelope(e.Data)
			if err != nil {
				errs = errors.Join(errs, &OpError{"get", c.prefix + key, err})
			} else {
				result[key] = e
			}
			continue
		}
		ts = append(ts, c.retain(c.prefix+key))
	}

	if len(ts) == 0 {
		return result, errs
	}
	// Sorting the missing set produces a canonical, collision-free flight key.
	// Cache-only requests must not join a source-loading request (or vice versa).
	// 对缺失集合排序可生成规范、无冲突的 flight key；
	// 仅查缓存的请求不得与回源请求合并（反之亦然）。
	kind := "batch/cache"
	if load != nil {
		kind = "batch/load"
	}
	f, err := c.startReadTask(ctx, kind, ts, func(task context.Context) (any, error) { return c.loadBatch(task, ts, load) })
	if err != nil {
		return result, errors.Join(errs, err)
	}
	v, err := c.wait(ctx, f)
	if v != nil {
		for k, b := range v.(map[string]Entry) {
			result[k] = b
		}
	}
	return result, errors.Join(errs, err)
}
func (c *Cache) loadBatch(ctx context.Context, ts []*ticket, load func(context.Context, []string) (map[string]any, error)) (map[string]Entry, error) {
	result := make(map[string]Entry)
	var pending []*ticket
	var errs error
	accept := func(t *ticket, e Entry, err error) {
		if err != nil {
			errs = errors.Join(errs, err)
			return
		}
		_, _, err = envelope(e.Data)
		if err != nil {
			errs = errors.Join(errs, &OpError{"get", t.key, err})
		} else {
			result[strings.TrimPrefix(t.key, c.prefix)] = e
		}
	}
	for _, t := range ts {
		e, hit, err := c.admitRead(ctx, t, false)
		if err != nil {
			return result, err
		}
		if hit {
			accept(t, e, nil)
		} else {
			pending = append(pending, t)
		}
	}
	var missing []*ticket
	remote, batched := c.remote.(BatchStore)
	var values map[string]Entry
	var batchErr error
	if batched && len(pending) > 0 {
		keys := make([]string, len(pending))
		for n, t := range pending {
			keys[n] = t.key
		}
		op, cancel := context.WithTimeout(ctx, c.opts.remoteTimeout)
		values, batchErr = remote.GetMany(op, keys)
		if e := c.contextError(op); e != nil {
			batchErr = e
			values = nil
		}
		cancel()
		errs = errors.Join(errs, batchErr)
	}
	skipFallback := errors.Is(batchErr, context.DeadlineExceeded) || errors.Is(batchErr, context.Canceled) || errors.Is(batchErr, ErrClosed)
	for _, t := range pending {
		e, found := values[t.key]
		var err error
		if !batched || !found && batchErr != nil {
			if skipFallback {
				continue
			}
			// No batch capability, or an aggregate error left this key ambiguous.
			// Reuse the single-key path to distinguish a miss from a failure.
			// 没有批量能力，或聚合错误使该 key 结果不明时，
			// 复用单 key 路径以区分未命中与失败。
			e, err = c.readCache(ctx, t, false)
		} else {
			if !found {
				err = ErrMiss
			}
			e, err = c.acceptRemote(ctx, t, e, err, false)
		}
		if confirmedCacheMiss(err) {
			missing = append(missing, t)
		} else {
			accept(t, e, err)
		}
	}
	if load == nil && errs == nil {
		for _, t := range missing {
			result[strings.TrimPrefix(t.key, c.prefix)] = Entry{}
		}
	}
	if len(missing) == 0 || load == nil {
		return result, errs
	}
	if err := c.contextError(ctx); err != nil {
		return result, errors.Join(errs, err)
	}
	keys := make([]string, len(missing))
	for n, t := range missing {
		keys[n] = strings.TrimPrefix(t.key, c.prefix)
	}
	c.incr(statLoad)
	sourceValues, sourceErr := load(ctx, keys)
	if sourceErr != nil {
		c.incr(statLoadError)
		errs = errors.Join(errs, sourceErr)
	}
	writes := make(map[string][]byte, len(missing))
	for _, t := range missing {
		if err := c.contextError(ctx); err != nil {
			return result, errors.Join(errs, err)
		}
		key := strings.TrimPrefix(t.key, c.prefix)
		value, found := sourceValues[key]
		if !found && (sourceErr != nil || c.opts.notFoundTTL == 0) {
			continue
		}
		data, err := c.encode(value, !found)
		if err != nil {
			errs = errors.Join(errs, &OpError{"encode", c.prefix + key, err})
			continue
		}
		writes[t.key] = data
		result[key] = Entry{Data: data}
	}
	if _, err := c.commitBatch(ctx, missing, writes, c.defaultTTL(), false, result); err != nil {
		if !errors.Is(err, ErrInvalidated) && !errors.Is(err, ErrClosed) && ctx.Err() == nil {
			c.report(err)
		}
		errs = errors.Join(errs, err)
	}
	return result, errs
}

// Tickets are sorted by physical key. Explicit writes supersede prior work;
// loader writes must still match every generation observed before the load.
func (c *Cache) commitBatch(ctx context.Context, ts []*ticket, writes map[string][]byte, ttl time.Duration, explicit bool, loaded map[string]Entry) ([]string, error) {
	if len(writes) == 0 {
		return nil, c.contextError(ctx)
	}
	var locked []*ticket
	defer func() {
		for n := len(locked) - 1; n >= 0; n-- {
			unlockKey(locked[n])
		}
	}()
	for _, t := range ts {
		if _, ok := writes[t.key]; !ok {
			continue
		}
		if err := c.lockKey(ctx, t); err != nil {
			return nil, err
		}
		locked = append(locked, t)
		if !explicit {
			if err := c.checkGeneration(t); err != nil {
				return nil, err
			}
		}
	}

	var successful []string
	defer func() {
		if len(successful) > 0 {
			slices.Sort(successful)
			c.send(EventBatch, successful...)
		}
	}()
	var errs error
	remote, batched := c.remote.(BatchStore)
	// A loader fences its whole snapshot before either TTL group is written.
	// An explicit write fences the individual keys it submits.
	if !explicit {
		for _, t := range locked {
			c.invalidate(t, false)
			c.removeLocal(t.key)
		}
	}
	scope := memoFrom(ctx)
	var invalidated []string
	if explicit && scope != nil {
		defer func() {
			for _, key := range invalidated {
				scope.invalidate(memoKey{c, key})
			}
		}()
	}
	for _, negative := range []bool{false, true} {
		group := make(map[string][]byte)
		for _, t := range locked {
			data := writes[t.key]
			if isNegative(data) != negative {
				continue
			}
			if err := c.contextError(ctx); err != nil {
				return successful, errors.Join(errs, err)
			}
			key := strings.TrimPrefix(t.key, c.prefix)
			if explicit {
				c.invalidate(t, true)
				c.removeLocal(t.key)
				if scope != nil {
					invalidated = append(invalidated, key)
				}
			}
			if batched {
				group[t.key] = data
				continue
			}
			item := ItemOptions{ttl: ttl}
			e := loaded[key]
			if loaded != nil {
				item.receipt = &e.ExpiresAt
			}
			committed, err := c.writeEntry(ctx, t.key, data, item)
			if loaded != nil {
				loaded[key] = e
			}
			if committed {
				successful = append(successful, key)
			}
			errs = errors.Join(errs, err)
		}
		if len(group) > 0 {
			keys, err := c.writeRemoteBatch(ctx, remote, group, c.ttl(ttl, negative), loaded)
			successful = append(successful, keys...)
			errs = errors.Join(errs, err)
		}
	}
	return successful, errs
}

// A valid receipt confirms the write even if the operation deadline has since
// passed. In that case notify peers but withhold the late L1 fill.
func (c *Cache) writeRemoteBatch(ctx context.Context, remote BatchStore, group map[string][]byte, ttl time.Duration, loaded map[string]Entry) ([]string, error) {
	limit := time.Now().Add(ttl)
	op, cancel := context.WithTimeout(ctx, c.opts.remoteTimeout)
	defer cancel()
	receipts, batchErr := remote.SetMany(op, group, ttl)
	errs := batchErr
	var successful []string
	for key, data := range group {
		deadline := receipts[key]
		if deadline.IsZero() {
			if batchErr == nil {
				errs = errors.Join(errs, &OpError{"set", key, ErrInvalidTTL})
			}
			continue
		}
		successful = append(successful, strings.TrimPrefix(key, c.prefix))
		if c.contextError(op) == nil {
			if deadline.After(limit) {
				deadline = limit
			}
			e := Entry{Data: data, ExpiresAt: deadline}
			if loaded != nil {
				loaded[strings.TrimPrefix(key, c.prefix)] = e
			}
			c.setLocal(key, e, deadline)
		}
	}
	return successful, errors.Join(errs, c.contextError(op))
}
