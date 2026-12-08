package server

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/apus-run/gala/internal/requestmetadata"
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
	values []string
	header bool
}

type metadataEntries map[string]metadataEntry

type requestMetadataState struct {
	entries metadataEntries
	legacy  requestmetadata.RequestMetadata
}

var requestMetadataKey = ctxkey.NewContextKey[requestMetadataState]()

func requestEntries(ctx context.Context) (metadataEntries, bool) {
	state, hasState := requestMetadataKey.FromContext(ctx)
	legacy, hasLegacy := requestmetadata.LegacyKey.FromContext(ctx)
	if !hasLegacy {
		return state.entries, hasState
	}
	// A new map written directly through the legacy key replaces the snapshot,
	// even if its values equal the previous first values.
	if hasState && reflect.ValueOf(legacy).Pointer() == reflect.ValueOf(state.legacy).Pointer() {
		return state.entries, true
	}
	if legacy == nil {
		return nil, true
	}
	entries := make(metadataEntries, len(legacy))
	for key, value := range legacy {
		entries[key] = metadataEntry{values: []string{value}}
	}
	return entries, true
}

func withRequestEntries(ctx context.Context, entries metadataEntries) context.Context {
	legacy := make(requestmetadata.RequestMetadata, len(entries))
	for key, entry := range entries {
		if len(entry.values) > 0 {
			legacy[key] = entry.values[0]
		}
	}
	ctx = requestmetadata.LegacyKey.NewContext(ctx, legacy)
	return requestMetadataKey.NewContext(ctx, requestMetadataState{entries: entries, legacy: legacy})
}

// lookupKey prefers exact application keys and resolves extracted headers by lowercase name.
// lookupKey 优先精确匹配应用键，并按小写名称查找已提取的请求头。
func (m metadataEntries) lookupKey(key string) string {
	if _, ok := m[key]; ok {
		return key
	}
	lower := strings.ToLower(key)
	if m[lower].header {
		return lower
	}
	return key
}

// editableEntries copies the index. Immutable value slices can be shared by derived contexts.
// editableEntries 复制索引；派生上下文可共享不可变的值切片。
func editableEntries(ctx context.Context, extra int) metadataEntries {
	old, _ := requestEntries(ctx)
	entries := make(metadataEntries, len(old)+extra)
	maps.Copy(entries, old)
	return entries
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

// ExtractRequestHeaders stores selected headers in ctx and reports whether any were present.
// ExtractRequestHeaders 将指定请求头存入上下文，并报告是否有匹配的请求头。
func ExtractRequestHeaders(ctx context.Context, names []string, values func(string) []string) (context.Context, bool) {
	headers := SelectRequestHeaders(names, values)
	if len(headers) == 0 {
		return ctx, false
	}
	next := editableEntries(ctx, len(headers))
	for key, vs := range headers {
		next[key] = metadataEntry{values: vs, header: true}
	}
	return withRequestEntries(ctx, next), true
}

// RequestMetadataFromContext returns an independent snapshot of incoming request metadata.
// The boolean reports whether metadata was attached.
// RequestMetadataFromContext 返回入站元数据的独立快照，并报告是否设置过入站元数据。
func RequestMetadataFromContext(ctx context.Context) (RequestMetadata, bool) {
	entries, ok := requestEntries(ctx)
	if !ok {
		return nil, false
	}
	md := make(RequestMetadata, len(entries))
	for key, entry := range entries {
		md[key] = slices.Clone(entry.values)
	}
	return md, true
}

// GetRequestMetadata returns the first value or an empty string if none exists.
// GetRequestMetadata 返回首个值，无值时返回空串。
func GetRequestMetadata(ctx context.Context, key string) string {
	entries, _ := requestEntries(ctx)
	if vs := entries[entries.lookupKey(key)].values; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// GetRequestMetadataValues returns a copy of all values in order. Extracted headers
// match case-insensitively, while application keys are matched exactly.
// GetRequestMetadataValues 按顺序返回所有值的副本，请求头忽略大小写，应用键精确匹配。
func GetRequestMetadataValues(ctx context.Context, key string) []string {
	entries, _ := requestEntries(ctx)
	return slices.Clone(entries[entries.lookupKey(key)].values)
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
	next := editableEntries(ctx, 1)
	key = next.lookupKey(key)
	entry := next[key]
	entry.values = slices.Concat(entry.values, values)
	next[key] = entry
	return withRequestEntries(ctx, next)
}

// WithRequestMetadata replaces the value lists for the supplied exact keys.
// Input slices are copied, and an empty map leaves ctx unchanged.
// WithRequestMetadata 按精确键名替换各项的值列表，复制传入的切片；空映射返回原上下文。
func WithRequestMetadata(ctx context.Context, md RequestMetadata) context.Context {
	if len(md) == 0 {
		return ctx
	}
	next := editableEntries(ctx, len(md))
	for key, vs := range md {
		next[key] = metadataEntry{values: slices.Clone(vs)}
	}
	return withRequestEntries(ctx, next)
}

// WithoutRequestMetadata removes all values of each matching key from a derived context.
// WithoutRequestMetadata 在派生上下文中删除各匹配键及其全部值。
func WithoutRequestMetadata(ctx context.Context, keys ...string) context.Context {
	entries, _ := requestEntries(ctx)
	if len(entries) == 0 || len(keys) == 0 {
		return ctx
	}
	next := maps.Clone(entries)
	for _, key := range keys {
		delete(next, entries.lookupKey(key))
	}
	return withRequestEntries(ctx, next)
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
	incoming, _ := requestEntries(ctx)
	selected := SelectRequestHeaders(keys, func(key string) []string {
		return incoming[incoming.lookupKey(key)].values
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
