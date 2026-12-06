package tracing

import (
	"context"
	"log/slog"
)

// 日志关联用的属性名，与 OpenTelemetry 日志数据模型一致。
const (
	LogKeyTraceID = "trace_id"
	LogKeySpanID  = "span_id"
)

// NewLogHandler 包装一个 slog.Handler，给带 ctx 的日志自动加上 trace_id / span_id：
//
//	slog.SetDefault(slog.New(tracing.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil))))
//	slog.InfoContext(ctx, "order created") // {"msg":"order created","trace_id":"…","span_id":"…"}
//
// 没有有效 span 时原样输出。只依赖标准库，与具体 tracing 后端无关。
func NewLogHandler(next slog.Handler) slog.Handler {
	if h, ok := next.(logHandler); ok {
		return h // 避免重复包装
	}
	return logHandler{next}
}

type logHandler struct{ next slog.Handler }

func (h logHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx != nil {
		if sc := SpanFromContext(ctx).SpanContext(); sc.IsValid() {
			r = r.Clone() // Record 可能被其他 Handler 共享，修改前先复制
			r.AddAttrs(slog.String(LogKeyTraceID, sc.TraceID), slog.String(LogKeySpanID, sc.SpanID))
		}
	}
	return h.next.Handle(ctx, r)
}

func (h logHandler) WithAttrs(a []slog.Attr) slog.Handler { return logHandler{h.next.WithAttrs(a)} }
func (h logHandler) WithGroup(n string) slog.Handler      { return logHandler{h.next.WithGroup(n)} }
