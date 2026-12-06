package tracing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

var earlyTracer = tracing.GetTracer("test") // 装配之前创建

func TestGlobalLateBinding(t *testing.T) {
	ctx := context.Background()
	_, s := earlyTracer.Start(ctx, "before")
	s.End() // noop

	rec := tracingtest.New()
	tracing.SetTracerProvider(rec)
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	_, s = earlyTracer.Start(ctx, "after")
	s.End()
	if _, ok := rec.SpanByName("after"); !ok {
		t.Fatal("tracer did not rebind")
	}
	if _, ok := rec.SpanByName("before"); ok {
		t.Fatal("span before binding should not be recorded")
	}
}

func TestStartFollowsGlobalProvider(t *testing.T) {
	first, second := tracingtest.New(), tracingtest.New()
	tracing.SetTracerProvider(first)
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	ctx, active := tracing.Start(t.Context(), "first")
	tracing.SetTracerProvider(second)
	_, next := tracing.Start(t.Context(), "second")
	next.End()
	if active.SpanContext().TraceID == next.SpanContext().TraceID {
		t.Error("independent roots from different recorders reused a trace ID")
	}

	tracing.SetTracerProvider(nil)
	unchanged, disabled := tracing.Start(ctx, "disabled", "user.id", 42)
	if unchanged != ctx || disabled.IsRecording() || disabled.SpanContext().IsValid() {
		t.Fatal("disabled Start should return the original context and a no-op span")
	}
	disabled.End()
	if !active.IsRecording() {
		t.Fatal("ending the no-op span ended its parent")
	}
	active.End()

	if got := first.Spans(); len(got) != 1 || got[0].Name != "first" {
		t.Errorf("first provider recorded %+v", got)
	}
	if got := second.Spans(); len(got) != 1 || got[0].Name != "second" {
		t.Errorf("second provider recorded %+v", got)
	}
}

func TestStartConnectsComponentSpans(t *testing.T) {
	app, components := tracingtest.New(), tracingtest.New()
	tracing.SetTracerProvider(app)
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	ctx, request := components.Tracer("http").Start(t.Context(), "request")
	ctx, posts := tracing.Start(ctx, "PopularPosts", "user.id", 42)
	_, query := components.Tracer("db").Start(ctx, "query")
	query.End()
	posts.End()
	request.End()

	parent := request.SpanContext()
	business, ok := app.SpanByName("PopularPosts")
	if !ok || business.Scope != "github.com/apus-run/gala/components/observe/tracing" ||
		business.TraceID != parent.TraceID || business.ParentID != parent.SpanID {
		t.Fatalf("business span = %+v, request = %+v", business, parent)
	}
	child, ok := components.SpanByName("query")
	if !ok || child.TraceID != business.TraceID || child.ParentID != business.SpanID {
		t.Fatalf("query span = %+v, business = %+v", child, business)
	}
	if parent.SpanID == business.SpanID || business.SpanID == child.SpanID || parent.SpanID == child.SpanID {
		t.Errorf("span IDs must be distinct: request=%s, business=%s, query=%s", parent.SpanID, business.SpanID, child.SpanID)
	}
}

// startAttrsProbe 记录后端在创建 span、决定是否采样时能看到的属性。
type startAttrsProbe struct{ attrs []slog.Attr }

func (p *startAttrsProbe) Tracer(string) tracing.Tracer { return p }

func (p *startAttrsProbe) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	p.attrs = tracing.NewSpanConfig(opts...).Attrs
	return tracing.NoopTracerProvider().Tracer("probe").Start(ctx, name)
}

func TestStartPassesMixedAttrsAtCreation(t *testing.T) {
	probe := new(startAttrsProbe)
	tracing.SetTracerProvider(probe)
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	_, span := tracing.Start(t.Context(), "PopularPosts",
		"user.id", uint64(42), slog.Bool("cached", false), "limit", 5,
		slog.Group("filter", "votes", 100), 17, "missing")
	span.End()

	want := []slog.Attr{
		slog.Uint64("user.id", 42), slog.Bool("cached", false), slog.Int("limit", 5),
		slog.Group("filter", "votes", 100), slog.Int("!BADKEY", 17), slog.String("!BADKEY", "missing"),
	}
	if !slices.EqualFunc(probe.attrs, want, slog.Attr.Equal) {
		t.Errorf("attributes at Start = %v, want %v", probe.attrs, want)
	}
}

func TestDoRecordsErrorAndParent(t *testing.T) {
	rec := tracingtest.New()
	tr := rec.Tracer("s")
	boom := errors.New("boom")

	err := tracing.Do(context.Background(), tr, "outer", func(ctx context.Context) error {
		if tracing.TraceID(ctx) == "" {
			t.Error("TraceID should be available inside span")
		}
		if _, ok := tracing.SampledTraceID(ctx); !ok {
			t.Error("SampledTraceID should report sampled")
		}
		return tracing.Do(ctx, tr, "inner", func(context.Context) error { return boom })
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	inner, _ := rec.SpanByName("inner")
	outer, _ := rec.SpanByName("outer")
	if inner.ParentID != outer.SpanID || inner.TraceID != outer.TraceID {
		t.Fatal("parent/child relation broken")
	}
	if inner.Status != tracing.StatusError {
		t.Fatal("error status not set")
	}
}

func TestNoopIsSafe(t *testing.T) {
	ctx := context.Background()
	ctx2, s := tracing.NoopTracerProvider().Tracer("x").Start(ctx, "y")
	s.RecordError(errors.New("e"))
	s.End()
	if ctx2 != ctx || tracing.TraceID(ctx2) != "" {
		t.Fatal("noop tracer should not touch ctx")
	}
	if _, ok := tracing.SampledTraceID(ctx); ok {
		t.Fatal("no span means not sampled")
	}
}

func TestStartNoopAllocations(t *testing.T) {
	tracing.SetTracerProvider(nil)
	ctx := t.Context()
	args := []any{"user.id", 42, slog.Int("limit", 5)}
	allocs := testing.AllocsPerRun(100, func() {
		_, pair := tracing.Start(ctx, "PopularPosts", "user.id", 42)
		pair.End()
		_, mixed := tracing.Start(ctx, "PopularPosts", args...)
		mixed.End()
	})
	if allocs != 0 {
		t.Errorf("noop Start with a fixed pair and prebuilt attributes allocated %v times, want 0", allocs)
	}
}

func BenchmarkStartNoop(b *testing.B) {
	tracing.SetTracerProvider(nil)
	ctx := b.Context()
	b.Run("NoAttrs", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, span := tracing.Start(ctx, "PopularPosts")
			span.End()
		}
	})
	b.Run("KeyValue", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, span := tracing.Start(ctx, "PopularPosts", "user.id", 42)
			span.End()
		}
	})
	b.Run("Mixed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, span := tracing.Start(ctx, "PopularPosts", "user.id", 42, slog.Int("limit", 5))
			span.End()
		}
	})
	b.Run("PrebuiltMixed", func(b *testing.B) {
		args := []any{"user.id", 42, slog.Int("limit", 5)}
		b.ReportAllocs()
		for b.Loop() {
			_, span := tracing.Start(ctx, "PopularPosts", args...)
			span.End()
		}
	})
}

func BenchmarkGlobalSpanNoop(b *testing.B) {
	tr := tracing.GetTracer("bench")
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, s := tr.Start(ctx, "op")
		s.End()
	}
}

func TestRecorderConformance(t *testing.T) {
	rec := tracingtest.New()
	tracingtest.Run(t, rec, rec)
}

func TestNoopConformance(t *testing.T) {
	tracingtest.Run(t, tracing.NoopTracerProvider(), tracing.NoopPropagator())
}

func TestDoRecordsPanic(t *testing.T) {
	rec := tracingtest.New()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic was swallowed")
			}
		}()
		_ = tracing.Do(context.Background(), rec.Tracer("s"), "boom", func(context.Context) error { panic("x") })
	}()
	s, ok := rec.SpanByName("boom")
	if !ok || !s.Ended || s.Status != tracing.StatusError {
		t.Fatalf("panic span = %+v", s)
	}
}

func TestLinksAndNewRoot(t *testing.T) {
	rec := tracingtest.New()
	tr := rec.Tracer("s")
	upstream, up := tr.Start(context.Background(), "upstream")
	up.End()

	_, s := tr.Start(upstream, "public", tracing.WithNewRoot(),
		tracing.WithLinks(tracing.LinkFromContext(upstream), tracing.Link{})) // 零值 Link 被忽略
	s.End()
	got, _ := rec.SpanByName("public")
	if got.ParentID != "" || got.TraceID == up.SpanContext().TraceID {
		t.Fatal("WithNewRoot should start a new trace")
	}
	if len(got.Links) != 1 || got.Links[0].SpanContext != up.SpanContext() {
		t.Fatalf("links = %+v", got.Links)
	}
}

func TestIsRecording(t *testing.T) {
	if tracing.SpanFromContext(context.Background()).IsRecording() {
		t.Fatal("noop span must not be recording")
	}
	_, s := tracingtest.New().Tracer("s").Start(context.Background(), "x")
	if !s.IsRecording() {
		t.Fatal("live span should be recording")
	}
	s.End()
	if s.IsRecording() {
		t.Fatal("ended span should not be recording")
	}
}

func TestRecorderOwnsEndedSpans(t *testing.T) {
	r := tracingtest.New()
	ctx, parent := r.Tracer("test").Start(t.Context(), "parent")
	defer parent.End()
	attrs := []slog.Attr{slog.String("topic", "orders")}
	_, s := r.Tracer("test").Start(ctx, "consume",
		tracing.WithAttrs(slog.String("tenant", "one")), tracing.WithLinks(tracing.LinkFromContext(ctx, attrs...)))
	attrs[0] = slog.String("topic", "other")
	err := errors.New("failed")
	s.AddEvent("read")
	s.RecordError(err)
	s.End()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			s.SetName("late")
			s.SetAttributes(slog.String("tenant", "late"))
			s.AddEvent("late")
			s.RecordError(errors.New("late"))
			s.SetStatus(tracing.StatusOK, "")
		}
	})
	for range 20 {
		d, ok := r.SpanByName("consume")
		if !ok || d.Attrs["tenant"] != "one" || len(d.Events) != 1 || d.Events[0] != "read" ||
			len(d.Errors) != 1 || d.Errors[0] != err || d.Status != tracing.StatusError ||
			len(d.Links) != 1 || d.Links[0].Attrs[0].Value.String() != "orders" {
			t.Errorf("snapshot changed: %+v", d)
			break
		}
		d.Attrs["tenant"], d.Events[0], d.Errors[0] = "caller", "caller", nil
		d.Links[0].Attrs[0] = slog.String("topic", "caller")
		d.Links[0] = tracing.Link{}
	}
	wg.Wait()
}

// fakeBridge 模拟 oteltrace：后端原生库创建的 span 只存在于后端自己的 ctx 里。
type nativeKey struct{}

type fakeBridge struct{ *tracingtest.Recorder }

func (fakeBridge) SpanFromContext(ctx context.Context) (tracing.Span, bool) {
	s, ok := ctx.Value(nativeKey{}).(tracing.Span)
	return s, ok
}

func TestContextBridge(t *testing.T) {
	rec := tracingtest.New()
	tracing.SetTracerProvider(fakeBridge{rec})
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	ctx, outer := rec.Tracer("s").Start(context.Background(), "ours")
	_, native := rec.Tracer("s").Start(ctx, "native")
	ctx = context.WithValue(ctx, nativeKey{}, native) // 模拟 otelsql 等原生库只写自己的 ctx

	if got := tracing.SpanFromContext(ctx).SpanContext(); got != native.SpanContext() {
		t.Fatalf("bridge not consulted: got %+v", got)
	}
	tracing.SetTracerProvider(rec) // 没有 bridge 时回退到 ctx key
	if got := tracing.SpanFromContext(ctx).SpanContext(); got != outer.SpanContext() {
		t.Fatalf("fallback broken: got %+v", got)
	}
}

type writableBridge struct{ fakeBridge }

func (writableBridge) ContextWithSpan(ctx context.Context, s tracing.Span) context.Context {
	return context.WithValue(ctx, nativeKey{}, s)
}

func TestBridgeKeepsInnermostParent(t *testing.T) {
	bridge := writableBridge{fakeBridge{tracingtest.New()}}
	tracing.SetTracerProvider(bridge)
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })
	tracer := bridge.Tracer("orders")
	ctx, parent := tracer.Start(t.Context(), "order")
	defer parent.End()
	if got, ok := bridge.SpanFromContext(ctx); !ok || got != parent {
		t.Fatal("native instrumentation cannot see the explicit parent")
	}
	_, child := tracer.Start(ctx, "db")
	defer child.End()
	nested := context.WithValue(ctx, nativeKey{}, child)
	if got := tracing.SpanFromContext(nested); got != child {
		t.Fatalf("current span = %+v, want the inner native span %+v", got.SpanContext(), child.SpanContext())
	}
}

func TestConcurrentProviderAndContextBridge(t *testing.T) {
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })
	rec := tracingtest.New()
	_, native := rec.Tracer("native").Start(t.Context(), "parent")
	defer native.End()
	ctx := context.WithValue(t.Context(), nativeKey{}, native)
	tr := tracing.GetTracer("test")
	for range 2000 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, p := range []tracing.TracerProvider{fakeBridge{rec}, tracing.NoopTracerProvider()} {
			wg.Go(func() {
				<-start
				tracing.SetTracerProvider(p)
			})
		}
		close(start)
		wg.Wait()
		_, span := tr.Start(ctx, "child")
		recording := span.IsRecording()
		span.End()
		if bridged := tracing.SpanFromContext(ctx) == native; bridged != recording {
			t.Fatalf("after both setters returned: recording=%t, native bridge=%t", recording, bridged)
		}
	}
}

func TestLogHandler(t *testing.T) {
	var buf bytes.Buffer
	handler := tracing.NewLogHandler(slog.NewJSONHandler(&buf, nil))
	logger := slog.New(tracing.NewLogHandler(handler)).With("service", "orders").WithGroup("request")
	ctx, s := tracingtest.New().Tracer("api").Start(t.Context(), "handle")
	defer s.End()

	logger.InfoContext(ctx, "with span", "method", "GET")
	logger.Info("without span")
	with, without, ok := strings.Cut(strings.TrimSpace(buf.String()), "\n")
	if !ok {
		t.Fatalf("expected two log records, got %q", buf.String())
	}
	var entry struct {
		Service string
		Request map[string]string
	}
	if err := json.Unmarshal([]byte(with), &entry); err != nil {
		t.Fatal(err)
	}
	sc := s.SpanContext()
	want := map[string]string{"method": "GET", "trace_id": sc.TraceID, "span_id": sc.SpanID}
	if entry.Service != "orders" || !maps.Equal(entry.Request, want) {
		t.Errorf("unexpected grouped attributes: %s", with)
	}
	for _, key := range []string{`"trace_id":`, `"span_id":`} {
		if strings.Count(with, key) != 1 || strings.Contains(without, key) {
			t.Errorf("unexpected occurrences of %s in logs:\n%s", key, buf.String())
		}
	}
}

func TestGlobalPropagationAndReset(t *testing.T) {
	rec := tracingtest.New()
	tracing.SetTracerProvider(rec)
	tracing.SetPropagator(rec)
	t.Cleanup(func() {
		tracing.SetTracerProvider(nil)
		tracing.SetPropagator(nil)
	})
	tp, prop := tracing.GlobalTracerProvider(), tracing.GlobalPropagator()
	tracing.SetTracerProvider(tp)
	tracing.SetPropagator(prop)
	ctx, s := tp.Tracer("rpc").Start(t.Context(), "send")
	s.End()
	h := tracing.MapCarrier{}
	prop.Inject(ctx, h)
	if got := tracing.SpanFromContext(prop.Extract(t.Context(), h)).SpanContext(); !got.IsValid() || got != s.SpanContext() {
		t.Fatalf("propagated context = %+v, want %+v", got, s.SpanContext())
	}
	tracing.SetPropagator(nil)
	if got := prop.Extract(t.Context(), h); tracing.TraceID(got) != "" {
		t.Fatal("reset propagator extracted an upstream ID")
	}
	cleared := tracing.ContextWithSpan(ctx, nil)
	if span := tracing.SpanFromContext(cleared); span.IsRecording() || span.SpanContext().IsValid() {
		t.Fatal("nil span kept the previous parent")
	}
	fresh := tracing.MapCarrier{}
	rec.Inject(cleared, fresh)
	if len(fresh) != 0 {
		t.Fatalf("cleared span injected headers: %v", fresh)
	}
	rec.Reset()
	if len(rec.Spans()) != 0 {
		t.Fatal("reset retained ended spans")
	}
}

func TestSpanOptionsOwnInputSlices(t *testing.T) {
	attrs := []slog.Attr{slog.String("k", "original")}
	linkAttrs := []slog.Attr{slog.String("lk", "original")}
	links := []tracing.Link{{
		SpanContext: tracing.SpanContext{
			TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
			SpanID:  "00f067aa0ba902b7",
			Sampled: true,
		},
		Attrs: linkAttrs,
	}}
	optAttrs := tracing.WithAttrs(attrs...)
	optLinks := tracing.WithLinks(links...)

	attrs[0] = slog.String("k", "mutated")
	linkAttrs[0] = slog.String("lk", "mutated")
	links[0].SpanContext.SpanID = "1111111111111111"

	cfg := tracing.NewSpanConfig(optAttrs, optLinks)
	if len(cfg.Attrs) != 1 || cfg.Attrs[0].Value.String() != "original" {
		t.Fatalf("Attrs mutated: %+v", cfg.Attrs)
	}
	if len(cfg.Links) != 1 || cfg.Links[0].SpanContext.SpanID != "00f067aa0ba902b7" ||
		len(cfg.Links[0].Attrs) != 1 || cfg.Links[0].Attrs[0].Value.String() != "original" {
		t.Fatalf("Links mutated: %+v", cfg.Links)
	}
}
