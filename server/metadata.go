package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/apus-run/gala/pkg/ctxkey"
)

// Standard header keys used to propagate request metadata across
// service boundaries. Callers may use these keys or define their own.
// 跨服务边界传递请求元数据的标准 header key。调用方可用这些 key，也可自定义.
const (
	// HeaderTraceID carries the trace id | 传递 trace id 的 header.
	HeaderTraceID = "x-app-trace-id"
	// HeaderUserID carries the user id | 传递用户 id 的 header.
	HeaderUserID = "x-app-user-id"
	// HeaderColorTag carries the color tag | 传递 color tag 的 header.
	HeaderColorTag = "x-app-color-tag"
)

// DefaultMetadataHeaders are the standard header keys extracted into
// [RequestMetadata] by HTTP and gRPC servers.
// DefaultMetadataHeaders 是 HTTP 与 gRPC 服务器默认提取到
// [RequestMetadata] 的标准请求头列表.
var DefaultMetadataHeaders = []string{
	HeaderTraceID,
	HeaderUserID,
	HeaderColorTag,
}

// RequestMetadata maps each request attribute to its values in arrival order.
// RequestMetadata 将每个请求属性映射到按接收顺序排列的值。
type RequestMetadata map[string][]string

// Clone copies the map and every value slice, preserving nil.
// Clone 复制映射及每个值切片，并保留 nil。
func (m RequestMetadata) Clone() RequestMetadata {
	if m == nil {
		return nil
	}
	next := make(RequestMetadata, len(m))
	for k, vs := range m {
		next[k] = slices.Clone(vs)
	}
	return next
}

// metadataEntry holds immutable values. Only transport headers support case folding.
// metadataEntry 保存不可变的值列表，仅传输层请求头支持忽略大小写匹配。
type metadataEntry struct {
	key    string
	values []string
	header bool
}

// metadataStore stores request metadata entries with inline storage for the
// common small-header path to minimize per-request heap allocations.
// metadataStore 保存请求元数据条目，并对常见的小规模请求头提供内联存储以减少堆分配。
type metadataStore struct {
	entries []metadataEntry
	inline  [4]metadataEntry
	valBuf  [4]string
}

var requestMetadataKey = ctxkey.NewContextKey[*metadataStore]()

// find prefers exact application keys and resolves extracted headers case-insensitively.
// find 优先精确匹配应用键，并对已提取的请求头忽略大小写查找。
func (s *metadataStore) find(key string) (int, bool) {
	if s == nil || len(s.entries) == 0 {
		return -1, false
	}
	for i := range s.entries {
		if s.entries[i].key == key {
			return i, true
		}
	}
	for i := range s.entries {
		if s.entries[i].header && strings.EqualFold(s.entries[i].key, key) {
			return i, true
		}
	}
	return -1, false
}

func (s *metadataStore) values(key string) []string {
	if idx, ok := s.find(key); ok {
		return s.entries[idx].values
	}
	return nil
}

func (s *metadataStore) set(key string, values []string, header bool) {
	for i := range s.entries {
		if s.entries[i].key == key {
			s.entries[i] = metadataEntry{key: key, values: values, header: header}
			return
		}
	}
	s.entries = append(s.entries, metadataEntry{key: key, values: values, header: header})
}

// HeaderKey pairs a transport-specific lookup key (such as a canonical MIME
// header for HTTP or a lowercase key for gRPC) with its lowercase metadata key.
// HeaderKey 将传输层查找键（如 HTTP 规范头或 gRPC 小写键）与其规范小写元数据键配对。
type HeaderKey struct {
	Lookup string
	Lower  string
}

// CompileHeaderKeys precomputes lookup/lowercase key pairs once at server construction.
// CompileHeaderKeys 在服务器构造时预编译传输层查找键与小写键配对。
func CompileHeaderKeys(names []string, lookup func(string) string) []HeaderKey {
	keys := make([]HeaderKey, 0, len(names))
	for _, h := range names {
		if h == "" {
			continue
		}
		lower := strings.ToLower(h)
		key := lower
		if lookup != nil {
			key = lookup(h)
		}
		keys = append(keys, HeaderKey{Lookup: key, Lower: lower})
	}
	return keys
}

// editableStore copies the index. Immutable value slices can be shared by derived contexts.
// editableStore 复制索引；派生上下文可共享不可变的值切片。
func editableStore(ctx context.Context, extra int) *metadataStore {
	old, _ := requestMetadataKey.FromContext(ctx)
	need := extra
	if old != nil {
		need += len(old.entries)
	}
	next := &metadataStore{}
	if need <= len(next.inline) {
		next.entries = next.inline[:0]
	} else {
		next.entries = make([]metadataEntry, 0, need)
	}
	if old != nil {
		next.entries = append(next.entries, old.entries...)
	}
	return next
}

// SelectRequestHeaders copies all values of configured headers under lowercase names.
// Present empty values are preserved. Missing headers are omitted.
// SelectRequestHeaders 以小写键复制指定请求头的所有值，保留显式空值，跳过缺失的请求头。
func SelectRequestHeaders(names []string, values func(string) []string) RequestMetadata {
	var selected RequestMetadata
	for _, name := range names {
		if name == "" {
			continue
		}
		vs := values(name)
		if len(vs) == 0 {
			continue
		}
		if selected == nil {
			selected = make(RequestMetadata, len(names))
		}
		selected[strings.ToLower(name)] = slices.Clone(vs)
	}
	return selected
}

// ExtractHeaderMap extracts configured headers directly from src without
// intermediate maps or per-request key normalization. Returns (ctx, false)
// with zero allocations when no header matches.
// ExtractHeaderMap 直接从 src 中提取配置的请求头，避免中间映射和每次请求的键名规范化；
// 无匹配请求头时零分配返回 (ctx, false)。
func ExtractHeaderMap(ctx context.Context, keys []HeaderKey, src map[string][]string) (context.Context, bool) {
	if len(keys) == 0 || len(src) == 0 {
		return ctx, false
	}
	matched := 0
	totalVals := 0
	for _, k := range keys {
		if k.Lookup == "" {
			continue
		}
		if vs := src[k.Lookup]; len(vs) > 0 {
			matched++
			totalVals += len(vs)
		}
	}
	if matched == 0 {
		return ctx, false
	}
	next := editableStore(ctx, matched)
	var buf []string
	if totalVals <= len(next.valBuf) {
		buf = next.valBuf[:totalVals]
	} else {
		buf = make([]string, totalVals)
	}
	off := 0
	for _, k := range keys {
		if k.Lookup == "" {
			continue
		}
		vs := src[k.Lookup]
		if len(vs) == 0 {
			continue
		}
		lower := k.Lower
		if lower == "" {
			lower = strings.ToLower(k.Lookup)
		}
		n := copy(buf[off:], vs)
		next.set(lower, buf[off:off+n:off+n], true)
		off += n
	}
	return requestMetadataKey.NewContext(ctx, next), true
}

// ExtractRequestHeaders stores selected headers in ctx and reports whether any were present.
// ExtractRequestHeaders 将指定请求头存入上下文，并报告是否有匹配的请求头。
func ExtractRequestHeaders(ctx context.Context, names []string, values func(string) []string) (context.Context, bool) {
	var next *metadataStore
	for _, name := range names {
		if name == "" {
			continue
		}
		vs := values(name)
		if len(vs) == 0 {
			continue
		}
		if next == nil {
			next = editableStore(ctx, len(names))
		}
		next.set(strings.ToLower(name), slices.Clone(vs), true)
	}
	if next == nil {
		return ctx, false
	}
	return requestMetadataKey.NewContext(ctx, next), true
}

// RequestMetadataFromContext returns an independent snapshot of incoming request metadata.
// The boolean reports whether metadata was attached.
// RequestMetadataFromContext 返回入站元数据的独立快照，并报告是否设置过入站元数据。
func RequestMetadataFromContext(ctx context.Context) (RequestMetadata, bool) {
	store, ok := requestMetadataKey.FromContext(ctx)
	if !ok {
		return nil, false
	}
	md := make(RequestMetadata, len(store.entries))
	for _, entry := range store.entries {
		md[entry.key] = slices.Clone(entry.values)
	}
	return md, true
}

// GetRequestMetadata returns the first value or an empty string if none exists.
// GetRequestMetadata 返回首个值，无值时返回空串。
func GetRequestMetadata(ctx context.Context, key string) string {
	store, _ := requestMetadataKey.FromContext(ctx)
	if vs := store.values(key); len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// GetRequestMetadataValues returns a copy of all values in order. Extracted headers
// match case-insensitively, while application keys are matched exactly.
// GetRequestMetadataValues 按顺序返回所有值的副本，请求头忽略大小写，应用键精确匹配。
func GetRequestMetadataValues(ctx context.Context, key string) []string {
	store, _ := requestMetadataKey.FromContext(ctx)
	return slices.Clone(store.values(key))
}

// WithRequestMetadataValues replaces all values of an exact application key.
// WithRequestMetadataValues 按精确键名替换应用属性的所有值。
func WithRequestMetadataValues(ctx context.Context, key string, values ...string) context.Context {
	return WithRequestMetadata(ctx, RequestMetadata{key: values})
}

// AppendRequestMetadata appends values to the matching entry in a derived context.
// A missing key becomes an application key. Passing no values returns ctx.
// AppendRequestMetadata 在派生上下文中向匹配项追加值，键不存在时创建应用属性，无值时返回原上下文。
func AppendRequestMetadata(ctx context.Context, key string, values ...string) context.Context {
	if len(values) == 0 {
		return ctx
	}
	next := editableStore(ctx, 1)
	if idx, ok := next.find(key); ok {
		next.entries[idx].values = slices.Concat(next.entries[idx].values, values)
	} else {
		next.entries = append(next.entries, metadataEntry{key: key, values: slices.Clone(values)})
	}
	return requestMetadataKey.NewContext(ctx, next)
}

// WithRequestMetadata replaces the value lists for the supplied exact keys.
// Input slices are copied, and an empty map leaves ctx unchanged.
// WithRequestMetadata 按精确键名替换各项的值列表，复制传入的切片；空映射返回原上下文。
func WithRequestMetadata(ctx context.Context, md RequestMetadata) context.Context {
	if len(md) == 0 {
		return ctx
	}
	next := editableStore(ctx, len(md))
	const linearScanLimit = 16
	if len(next.entries)+len(md) <= linearScanLimit {
		for key, vs := range md {
			next.set(key, slices.Clone(vs), false)
		}
		return requestMetadataKey.NewContext(ctx, next)
	}
	index := make(map[string]int, len(next.entries)+len(md))
	for i := range next.entries {
		index[next.entries[i].key] = i
	}
	for key, vs := range md {
		entry := metadataEntry{key: key, values: slices.Clone(vs)}
		if idx, ok := index[key]; ok {
			next.entries[idx] = entry
		} else {
			index[key] = len(next.entries)
			next.entries = append(next.entries, entry)
		}
	}
	return requestMetadataKey.NewContext(ctx, next)
}

// WithoutRequestMetadata removes all values of each matching key from a derived context.
// WithoutRequestMetadata 在派生上下文中删除各匹配键及其全部值。
func WithoutRequestMetadata(ctx context.Context, keys ...string) context.Context {
	store, _ := requestMetadataKey.FromContext(ctx)
	if store == nil || len(store.entries) == 0 || len(keys) == 0 {
		return ctx
	}
	var toDelete []int
	for _, key := range keys {
		if idx, ok := store.find(key); ok && !slices.Contains(toDelete, idx) {
			toDelete = append(toDelete, idx)
		}
	}
	if len(toDelete) == 0 {
		return ctx
	}
	next := editableStore(ctx, 0)
	slices.Sort(toDelete)
	for i := len(toDelete) - 1; i >= 0; i-- {
		next.entries = slices.Delete(next.entries, toDelete[i], toDelete[i]+1)
	}
	return requestMetadataKey.NewContext(ctx, next)
}

// WithTraceID returns a new context with the given trace ID set in its
// [RequestMetadata].
// WithTraceID 返回在 [RequestMetadata] 中设置 trace ID 的新 context.
func WithTraceID(ctx context.Context, traceID string) context.Context {
	return WithRequestMetadataValues(ctx, HeaderTraceID, traceID)
}

// GetTraceID returns the trace ID from the context's [RequestMetadata], or an
// empty string if none is set.
// GetTraceID 返回 context [RequestMetadata] 中的 trace ID，未设置时返回空串.
func GetTraceID(ctx context.Context) string {
	return GetRequestMetadata(ctx, HeaderTraceID)
}

// WithUserID returns a new context with the given user ID set in its
// [RequestMetadata].
// WithUserID 返回在 [RequestMetadata] 中设置 user ID 的新 context.
func WithUserID(ctx context.Context, userID string) context.Context {
	return WithRequestMetadataValues(ctx, HeaderUserID, userID)
}

// GetUserID returns the user ID from the context's [RequestMetadata], or an
// empty string if none is set.
// GetUserID 返回 context [RequestMetadata] 中的 user ID，未设置时返回空串.
func GetUserID(ctx context.Context) string {
	return GetRequestMetadata(ctx, HeaderUserID)
}

// WithColorTag returns a new context with the given color tag set in its
// [RequestMetadata].
// WithColorTag 返回在 [RequestMetadata] 中设置 color tag 的新 context.
func WithColorTag(ctx context.Context, tag string) context.Context {
	return WithRequestMetadataValues(ctx, HeaderColorTag, tag)
}

// GetColorTag returns the color tag from the context's [RequestMetadata], or an
// empty string if none is set.
// GetColorTag 返回 context [RequestMetadata] 中的 color tag，未设置时返回空串.
func GetColorTag(ctx context.Context) string {
	return GetRequestMetadata(ctx, HeaderColorTag)
}

// outgoingMetadataKey scopes a downstream call independently of incoming request metadata.
// outgoingMetadataKey 将一次下游调用的出站元数据与入站请求元数据分开保存。
var outgoingMetadataKey = ctxkey.NewContextKey[RequestMetadata]()

// ForwardRequestMetadata starts a new outgoing selection from the named incoming keys.
// Missing keys are skipped. No keys clears the previous selection for this call.
// Wire names are lowercase. If selected keys collide, the last matching key wins.
// ForwardRequestMetadata 从指定入站键重新选择本次调用的出站元数据，跳过缺失键。
// 不传键会清空上次选择。出站键统一为小写，重名时最后一个匹配项优先。
func ForwardRequestMetadata(ctx context.Context, keys ...string) context.Context {
	incoming, _ := requestMetadataKey.FromContext(ctx)
	selected := SelectRequestHeaders(keys, func(key string) []string {
		return incoming.values(key)
	})
	return outgoingMetadataKey.NewContext(ctx, selected)
}

// WithOutgoingMetadataValues replaces one outgoing key. No values removes that key.
// WithOutgoingMetadataValues 替换一个出站键的全部值，不传值时删除该键。
func WithOutgoingMetadataValues(ctx context.Context, key string, values ...string) context.Context {
	if key == "" {
		return ctx
	}
	current, _ := outgoingMetadataKey.FromContext(ctx)
	next := maps.Clone(current)
	key = strings.ToLower(key)
	if len(values) == 0 {
		delete(next, key)
	} else {
		if next == nil {
			next = make(RequestMetadata, 1)
		}
		next[key] = slices.Clone(values)
	}
	return outgoingMetadataKey.NewContext(ctx, next)
}

// OutgoingMetadataFromContext returns an independent snapshot of this call's outgoing values.
// OutgoingMetadataFromContext 返回本次调用出站元数据的独立快照。
func OutgoingMetadataFromContext(ctx context.Context) RequestMetadata {
	md, _ := outgoingMetadataKey.FromContext(ctx)
	return md.Clone()
}
