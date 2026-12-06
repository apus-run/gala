package tracingtest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/observe/tracing"
)

// Run 是后端一致性测试（思路同标准库的 testing/slogtest）。
// 自己实现 tracing 后端时，用它证明行为符合接口约定：
//
//	func TestConformance(t *testing.T) {
//		tracingtest.Run(t, mybackend.New(), mybackend.Propagator()) // prop 可以为 nil
//	}
//
// 只通过接口观察行为，所以不需要知道后端怎么存储 span。请配合 -race 运行。
func Run(t *testing.T, tp tracing.TracerProvider, prop tracing.Propagator) {
	t.Helper()
	tracer := tp.Tracer("github.com/apus-run/gala/components/observe/tracing/tracingtest")
	bg := context.Background()

	t.Run("StartPutsSpanInContext", func(t *testing.T) {
		ctx, span := tracer.Start(bg, "parent")
		defer span.End()
		if got, want := tracing.SpanFromContext(ctx).SpanContext(), span.SpanContext(); got != want {
			t.Fatalf("SpanFromContext(ctx) = %+v, want %+v: Start must call tracing.ContextWithSpan", got, want)
		}
	})

	t.Run("ChildSharesTrace", func(t *testing.T) {
		ctx, parent := tracer.Start(bg, "parent")
		defer parent.End()
		_, child := tracer.Start(ctx, "child")
		defer child.End()
		p, c := parent.SpanContext(), child.SpanContext()
		if !p.IsValid() || !c.IsValid() {
			t.Skip("backend does not produce valid span contexts")
		}
		if c.TraceID != p.TraceID || c.SpanID == p.SpanID {
			t.Fatalf("child %+v is not a child of parent %+v", c, p)
		}
	})

	t.Run("NewRoot", func(t *testing.T) {
		ctx, parent := tracer.Start(bg, "parent")
		defer parent.End()
		_, root := tracer.Start(ctx, "root", tracing.WithNewRoot(), tracing.WithLinks(tracing.LinkFromContext(ctx)))
		defer root.End()
		p, r := parent.SpanContext(), root.SpanContext()
		if p.IsValid() && r.IsValid() && p.TraceID == r.TraceID {
			t.Fatalf("WithNewRoot span joined parent trace %s", p.TraceID)
		}
	})

	t.Run("AllOptionsAndAttrKinds", func(t *testing.T) {
		attrs := []slog.Attr{
			slog.String("s", "v"), slog.Int("i", 1), slog.Float64("f", 1.5), slog.Bool("b", true),
			slog.Duration("d", time.Second), slog.Time("t", time.Unix(0, 0)), slog.Any("any", []int{1}),
			slog.Uint64("u", 1), slog.Group("g", slog.String("k", "v")), slog.Any("lv", logValuer{}),
			{}, // 空属性
		}
		_, span := tracer.Start(bg, "options",
			tracing.WithSpanKind(tracing.SpanKindServer),
			tracing.WithAttrs(attrs...),
			tracing.WithLinks(tracing.Link{SpanContext: tracing.SpanContext{
				TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7", Sampled: true,
			}, Attrs: attrs}),
		)
		span.SetAttributes(attrs...)
		span.AddEvent("event", attrs...)
		span.SetName("renamed")
		span.SetStatus(tracing.StatusOK, "")
		span.End()
	})

	t.Run("SafeAfterEndAndWithNil", func(t *testing.T) {
		_, span := tracer.Start(bg, "ended")
		span.RecordError(nil)
		span.End()
		span.End()
		span.SetAttributes(slog.String("late", "x"))
		span.AddEvent("late")
		span.RecordError(errors.New("late"))
		span.SetStatus(tracing.StatusError, "late")
		span.SetName("late")
		if span.IsRecording() {
			t.Error("IsRecording() = true after End")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		ctx, span := tracer.Start(bg, "concurrent")
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				span.SetAttributes(slog.Int(fmt.Sprint("k", i), i))
				span.AddEvent("e")
				span.RecordError(errors.New("x"))
				_ = span.SpanContext()
				_ = span.IsRecording()
				_, child := tracer.Start(ctx, "child")
				child.End()
			}()
		}
		wg.Wait()
		span.End()
	})

	if prop == nil {
		return
	}
	t.Run("PropagationRoundTrip", func(t *testing.T) {
		ctx, span := tracer.Start(bg, "client")
		defer span.End()
		sc := span.SpanContext()
		if !sc.IsValid() {
			t.Skip("backend does not produce valid span contexts")
		}
		carrier := tracing.MapCarrier{}
		prop.Inject(ctx, carrier)
		if len(carrier.Keys()) == 0 {
			t.Fatal("Inject wrote nothing")
		}
		remote := prop.Extract(bg, carrier)
		if got := tracing.SpanFromContext(remote).SpanContext(); got.TraceID != sc.TraceID {
			t.Fatalf("Extract: trace id %q, want %q", got.TraceID, sc.TraceID)
		}
		_, server := tracer.Start(remote, "server")
		defer server.End()
		if got := server.SpanContext().TraceID; got != sc.TraceID {
			t.Fatalf("span started from extracted ctx has trace id %q, want %q", got, sc.TraceID)
		}
		if got := prop.Extract(bg, tracing.MapCarrier{}); tracing.SpanFromContext(got).SpanContext().IsValid() {
			t.Fatal("Extract from empty carrier produced a valid span context")
		}
	})
}

type logValuer struct{}

func (logValuer) LogValue() slog.Value { return slog.StringValue("resolved") }
