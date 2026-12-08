package gala

import (
	"context"

	"github.com/apus-run/gala/internal/requestmetadata"
	"github.com/apus-run/gala/pkg/ctxkey"
	"github.com/apus-run/gala/server"
)

// ServiceContextKey carries the current *Service in a context | ServiceContextKey 在 context 中携带当前 *Service.
var ServiceContextKey = ctxkey.NewContextKey[Gala]()

// Standard header keys used to propagate request metadata across
// service boundaries. Callers may use these keys or define their own.
// 跨服务边界传递请求元数据的标准 header key。调用方可用这些 key，也可自定义.
const (
	// HeaderTraceID carries the trace id | 传递 trace id 的 header.
	HeaderTraceID = server.HeaderTraceID
	// HeaderUserID carries the user id | 传递用户 id 的 header.
	HeaderUserID = server.HeaderUserID
	// HeaderColorTag carries the color tag | 传递 color tag 的 header.
	HeaderColorTag = server.HeaderColorTag
)

// RequestMetadata holds one value per key for the legacy API.
// RequestMetadata 是旧版 API 使用的单值元数据。
type RequestMetadata = requestmetadata.RequestMetadata

// RequestMetadataKey reads and writes legacy request metadata. It exposes the
// first value of each key when reading metadata added through the multi-value API.
// RequestMetadataKey 读写旧版单值元数据，读取多值元数据时每个键只提供首值。
var RequestMetadataKey = requestmetadata.LegacyKey

// RequestMetadataLists holds all values for each key in arrival order.
// RequestMetadataLists 按接收顺序保存每个键的全部值。
type RequestMetadataLists = server.RequestMetadata

// RequestMetadataFromContext returns an independent snapshot of incoming request metadata.
// The boolean reports whether metadata was attached.
// RequestMetadataFromContext 返回入站元数据的独立快照，并报告是否设置过入站元数据。
func RequestMetadataFromContext(ctx context.Context) (RequestMetadataLists, bool) {
	return server.RequestMetadataFromContext(ctx)
}

// GetRequestMetadata returns the first value or an empty string if none exists.
// GetRequestMetadata 返回首个值，无值时返回空串。
func GetRequestMetadata(ctx context.Context, key string) string {
	return server.GetRequestMetadata(ctx, key)
}

// GetRequestMetadataValues returns a copy of all values in order. Extracted headers
// match case-insensitively, while application keys are matched exactly.
// GetRequestMetadataValues 按顺序返回所有值的副本，请求头忽略大小写，应用键精确匹配。
func GetRequestMetadataValues(ctx context.Context, key string) []string {
	return server.GetRequestMetadataValues(ctx, key)
}

// WithRequestMetadataValue sets one value for a request metadata key.
// WithRequestMetadataValue 为请求元数据键设置一个值。
func WithRequestMetadataValue(ctx context.Context, key, value string) context.Context {
	return WithRequestMetadataValues(ctx, key, value)
}

// WithRequestMetadataValues replaces all values of an exact application key.
// WithRequestMetadataValues 按精确键名替换应用属性的所有值。
func WithRequestMetadataValues(ctx context.Context, key string, values ...string) context.Context {
	return server.WithRequestMetadataValues(ctx, key, values...)
}

// AppendRequestMetadata appends values to the matching entry in a derived context.
// A missing key becomes an application key. Passing no values returns ctx.
// AppendRequestMetadata 在派生上下文中向匹配项追加值，键不存在时创建应用属性，无值时返回原上下文。
func AppendRequestMetadata(ctx context.Context, key string, values ...string) context.Context {
	return server.AppendRequestMetadata(ctx, key, values...)
}

// WithRequestMetadata sets one value for each supplied key.
// WithRequestMetadata 为传入的每个键设置一个值。
func WithRequestMetadata(ctx context.Context, md RequestMetadata) context.Context {
	if len(md) == 0 {
		return ctx
	}
	values := make(RequestMetadataLists, len(md))
	for key, value := range md {
		values[key] = []string{value}
	}
	return WithRequestMetadataLists(ctx, values)
}

// WithRequestMetadataLists replaces the supplied keys with copies of their value lists.
// WithRequestMetadataLists 复制传入的值列表，更新对应的键。
func WithRequestMetadataLists(ctx context.Context, md RequestMetadataLists) context.Context {
	return server.WithRequestMetadata(ctx, md)
}

// WithoutRequestMetadata removes all values of each matching key from a derived context.
// WithoutRequestMetadata 在派生上下文中删除各匹配键及其全部值。
func WithoutRequestMetadata(ctx context.Context, keys ...string) context.Context {
	return server.WithoutRequestMetadata(ctx, keys...)
}

// ForwardRequestMetadata starts a new outgoing selection from the named incoming keys.
// Missing keys are skipped. No keys clears the previous selection for this call.
// Wire names are lowercase. If selected keys collide, the last matching key wins.
// ForwardRequestMetadata 从指定入站键重新选择本次调用的出站元数据，跳过缺失键。
// 不传键会清空上次选择。出站键统一为小写，重名时最后一个匹配项优先。
func ForwardRequestMetadata(ctx context.Context, keys ...string) context.Context {
	return server.ForwardRequestMetadata(ctx, keys...)
}

// WithOutgoingMetadataValues replaces one outgoing key. No values removes that key.
// WithOutgoingMetadataValues 替换一个出站键的全部值，不传值时删除该键。
func WithOutgoingMetadataValues(ctx context.Context, key string, values ...string) context.Context {
	return server.WithOutgoingMetadataValues(ctx, key, values...)
}

// OutgoingMetadataFromContext returns an independent snapshot of this call's outgoing values.
// OutgoingMetadataFromContext 返回本次调用出站元数据的独立快照。
func OutgoingMetadataFromContext(ctx context.Context) RequestMetadataLists {
	return server.OutgoingMetadataFromContext(ctx)
}

// WithTraceID returns a new context with the given trace ID set in its
// [RequestMetadata]. It is a convenience wrapper around [WithRequestMetadataValues].
// WithTraceID 返回在 [RequestMetadata] 中设置 trace ID 的新 context，是
// [WithRequestMetadataValues] 的便捷封装.
func WithTraceID(ctx context.Context, traceID string) context.Context {
	return server.WithTraceID(ctx, traceID)
}

// GetTraceID returns the trace ID from the context's [RequestMetadata], or an
// empty string if none is set.
// GetTraceID 返回 context [RequestMetadata] 中的 trace ID，未设置时返回空串.
func GetTraceID(ctx context.Context) string {
	return server.GetTraceID(ctx)
}

// WithUserID returns a new context with the given user ID set in its
// [RequestMetadata]. It is a convenience wrapper around [WithRequestMetadataValues].
// WithUserID 返回在 [RequestMetadata] 中设置 user ID 的新 context，是
// [WithRequestMetadataValues] 的便捷封装.
func WithUserID(ctx context.Context, userID string) context.Context {
	return server.WithUserID(ctx, userID)
}

// GetUserID returns the user ID from the context's [RequestMetadata], or an
// empty string if none is set.
// GetUserID 返回 context [RequestMetadata] 中的 user ID，未设置时返回空串.
func GetUserID(ctx context.Context) string {
	return server.GetUserID(ctx)
}

// WithColorTag returns a new context with the given color tag set in its
// [RequestMetadata]. It is a convenience wrapper around [WithRequestMetadataValues].
// WithColorTag 返回在 [RequestMetadata] 中设置 color tag 的新 context，是
// [WithRequestMetadataValues] 的便捷封装.
func WithColorTag(ctx context.Context, tag string) context.Context {
	return server.WithColorTag(ctx, tag)
}

// GetColorTag returns the color tag from the context's [RequestMetadata], or an
// empty string if none is set.
// GetColorTag 返回 context [RequestMetadata] 中的 color tag，未设置时返回空串.
func GetColorTag(ctx context.Context) string {
	return server.GetColorTag(ctx)
}
