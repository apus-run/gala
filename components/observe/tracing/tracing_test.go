package tracing_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/gala/components/observe/tracing"
)

var earlyTracer = tracing.GetTracer("test") // 装配之前创建

func TestGlobalLateBinding(t *testing.T) {
	ctx := context.Background()
	_, s := earlyTracer.Start(ctx, "before")
	s.End() // noop

	rec := newTraceRecorder()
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
	first, second := newTraceRecorder(), newTraceRecorder()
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
	app, components := newTraceRecorder(), newTraceRecorder()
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
	rec := newTraceRecorder()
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
	rec := newTraceRecorder()
	runTraceContract(t, rec, rec)
}

func TestNoopConformance(t *testing.T) {
	runTraceContract(t, tracing.NoopTracerProvider(), tracing.NoopPropagator())
}

func TestDoRecordsPanic(t *testing.T) {
	rec := newTraceRecorder()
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
	rec := newTraceRecorder()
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
	_, s := newTraceRecorder().Tracer("s").Start(context.Background(), "x")
	if !s.IsRecording() {
		t.Fatal("live span should be recording")
	}
	s.End()
	if s.IsRecording() {
		t.Fatal("ended span should not be recording")
	}
}

func TestRecorderOwnsEndedSpans(t *testing.T) {
	r := newTraceRecorder()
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

type fakeBridge struct{ *traceRecorder }

func (fakeBridge) SpanFromContext(ctx context.Context) (tracing.Span, bool) {
	s, ok := ctx.Value(nativeKey{}).(tracing.Span)
	return s, ok
}

func TestContextBridge(t *testing.T) {
	rec := newTraceRecorder()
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
	bridge := writableBridge{fakeBridge{newTraceRecorder()}}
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
	rec := newTraceRecorder()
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
	ctx, s := newTraceRecorder().Tracer("api").Start(t.Context(), "handle")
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
	rec := newTraceRecorder()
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

func TestRecorderStartSampling(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "00f067aa0ba902b7"
	const prefix = "00-" + traceID + "-" + parentID + "-"
	rec := newTraceRecorder()
	tracer := rec.Tracer("test")
	sampled := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + "01"})
	unsampled := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + "00"})
	local, localParent := tracer.Start(unsampled, "local parent")
	defer localParent.End()
	for _, tc := range []struct {
		name         string
		parent       context.Context
		opts         []tracing.SpanOption
		wantSampled  bool
		wantParentID string
	}{
		{"root", t.Context(), nil, true, ""},
		{"sampled child", sampled, nil, true, parentID},
		{"unsampled child", unsampled, nil, false, parentID},
		{"local descendant", local, nil, false, localParent.SpanContext().SpanID},
		{"new root", unsampled, []tracing.SpanOption{tracing.WithNewRoot()}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, span := tracer.Start(tc.parent, tc.name, tc.opts...)
			if !span.IsRecording() {
				t.Error("traceRecorder should record the local span")
			}
			span.End()
			if sc := span.SpanContext(); !sc.IsValid() || sc.Sampled != tc.wantSampled {
				t.Errorf("SpanContext = %+v, want sampled=%t", sc, tc.wantSampled)
			}
			if got, ok := rec.SpanByName(tc.name); !ok || got.ParentID != tc.wantParentID {
				t.Errorf("recorded=%t, ParentID=%q, want %q", ok, got.ParentID, tc.wantParentID)
			}
		})
	}
}

func TestRecorderExtractTraceFlags(t *testing.T) {
	const prefix = "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"
	rec := newTraceRecorder()
	for _, tc := range []struct {
		suffix  string
		valid   bool
		sampled bool
	}{
		{"02", true, false},
		{"03", true, true},
		{"03-future-data", true, true},
		{"1", false, false},
		{"gg", false, false},
	} {
		ctx := rec.Extract(t.Context(), tracing.MapCarrier{header: prefix + tc.suffix})
		if got := tracing.SpanFromContext(ctx).SpanContext(); got.IsValid() != tc.valid || got.Sampled != tc.sampled {
			t.Errorf("traceparent suffix %q: valid=%t sampled=%t, want %t and %t", tc.suffix, got.IsValid(), got.Sampled, tc.valid, tc.sampled)
		}
	}
}

func TestRecorderExtractWithExistingParent(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const spanID = "00f067aa0ba902b7"
	const ids = "-" + traceID + "-" + spanID + "-"
	rec := newTraceRecorder()
	ctx, parent := rec.Tracer("test").Start(t.Context(), "local")
	defer parent.End()

	for _, tc := range []struct{ name, value string }{
		{"empty", ""},
		{"missing flags", "00-" + traceID + "-" + spanID},
		{"short version", "0" + ids + "01"},
		{"reserved version", "ff" + ids + "01"},
		{"invalid version", "gz" + ids + "01"},
		{"uppercase version", "0A" + ids + "01"},
		{"short trace ID", "00-aaaa-" + spanID + "-01"},
		{"short span ID", "00-" + traceID + "-bbbb-01"},
		{"zero trace ID", "00-00000000000000000000000000000000-" + spanID + "-01"},
		{"zero span ID", "00-" + traceID + "-0000000000000000-01"},
		{"invalid trace ID", "00-g" + traceID[1:] + "-" + spanID + "-01"},
		{"invalid span ID", "00-" + traceID + "-g" + spanID[1:] + "-01"},
		{"uppercase trace ID", "00-A" + traceID[1:] + "-" + spanID + "-01"},
		{"uppercase span ID", "00-" + traceID + "-A" + spanID[1:] + "-01"},
		{"short flags", "00" + ids + "1"},
		{"invalid flags", "00" + ids + "gg"},
		{"uppercase flags", "01" + ids + "0F"},
		{"unsupported version 00 flags", "00" + ids + "04"},
		{"unsupported version 00 flags with a trailing dash", "00" + ids + "04-"},
		{"extra version 00 field", "00" + ids + "01-extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := rec.Extract(ctx, tracing.MapCarrier{header: tc.value})
			if s := tracing.SpanFromContext(got); s != parent {
				t.Errorf("Extract(%q) replaced the local parent with %+v", tc.value, s.SpanContext())
			}
		})
	}

	for _, tc := range []struct {
		flags           string
		sampled, random bool
	}{{"00", false, false}, {"03", true, true}, {"03-", true, true}} {
		t.Run("valid remote parent "+tc.flags, func(t *testing.T) {
			got := rec.Extract(ctx, tracing.MapCarrier{header: "00" + ids + tc.flags})
			want := tracing.SpanContext{TraceID: traceID, SpanID: spanID, Sampled: tc.sampled, RandomTraceID: tc.random}
			if s := tracing.SpanFromContext(got); s.SpanContext() != want || s.IsRecording() {
				t.Errorf("current span = %+v, recording = %t, want remote %+v", s.SpanContext(), s.IsRecording(), want)
			}
		})
	}
}

func TestRecorderSkipsParentSpanID(t *testing.T) {
	const rollover = "gala-tracing-rollover"
	args := recorderSubprocessArgs(t)
	if len(args) != 1 || args[0] != rollover {
		runRecorderSubprocess(t, rollover)
		return
	}

	// 在子进程中让首个候选 ID 撞上父级，再取一次时序列恰好回绕。
	idSequence.Store(math.MaxUint64 - 1)

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "ffffffffffffffff"
	rec := newTraceRecorder()
	ctx := rec.Extract(t.Context(), tracing.MapCarrier{header: "00-" + traceID + "-" + parentID + "-01"})
	_, child := rec.Tracer("downstream").Start(ctx, "receive")
	child.End()

	got, ok := rec.SpanByName("receive")
	if !ok || got.TraceID != traceID || got.ParentID != parentID {
		t.Fatalf("recorded child = %+v, want trace %s and parent %s", got, traceID, parentID)
	}
	if got.SpanID != "0000000000000001" {
		t.Errorf("child SpanID = %q, want 0000000000000001 after skipping the parent and zero", got.SpanID)
	}
}

func TestRecorderCrossProcessPropagation(t *testing.T) {
	const inject = "gala-tracing-inject"
	const extract = "gala-tracing-extract"
	var message struct {
		Carrier       tracing.MapCarrier
		Parent        tracing.SpanContext
		SequenceStart uint64
	}

	args := recorderSubprocessArgs(t)
	if len(args) == 2 && args[0] == inject {
		message.SequenceStart = idSequence.Load()
		rec := newTraceRecorder()
		ctx, parent := rec.Tracer("upstream").Start(t.Context(), "send")
		defer parent.End()
		message.Parent = parent.SpanContext()
		message.Carrier = tracing.MapCarrier{}
		rec.Inject(ctx, message.Carrier)
		data, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(args[1], data, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}

	if len(args) == 2 && args[0] == extract {
		data, err := os.ReadFile(args[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &message); err != nil {
			t.Fatal(err)
		}
		sequenceStart := idSequence.Load()
		rec := newTraceRecorder()
		ctx := rec.Extract(t.Context(), message.Carrier)
		if got := tracing.SpanFromContext(ctx).SpanContext(); !got.IsValid() || got != message.Parent {
			t.Fatalf("extracted parent = %+v, want %+v", got, message.Parent)
		}
		_, child := rec.Tracer("downstream").Start(ctx, "receive")
		child.End()
		got, ok := rec.SpanByName("receive")
		if !ok || got.TraceID != message.Parent.TraceID || got.ParentID != message.Parent.SpanID {
			t.Fatalf("recorded child = %+v, parent = %+v", got, message.Parent)
		}
		if got.SpanID == "" || got.SpanID == "0000000000000000" {
			t.Fatalf("invalid child SpanID %q", got.SpanID)
		}
		if got.SpanID == got.ParentID {
			t.Fatalf("child reused upstream SpanID %q", got.SpanID)
		}
		if sequenceStart == message.SequenceStart {
			t.Error("independent recorder processes used the same ID sequence start")
		}
		return
	}

	// 两端都从新进程的第一个 span 开始，避免其他测试推进序列后掩盖重复 ID。
	path := filepath.Join(t.TempDir(), "message.json")
	runRecorderSubprocess(t, inject, path)
	runRecorderSubprocess(t, extract, path)
}

// 只在测试二进制单独运行当前用例时读取 -- 后的子进程参数。
func recorderSubprocessArgs(t *testing.T) []string {
	if len(os.Args) < 2 || os.Args[1] != "-test.run=^"+t.Name()+"$" {
		return nil
	}
	return flag.Args()
}

func recorderCommand(t *testing.T, role string, values ...string) *exec.Cmd {
	t.Helper()
	args := []string{"-test.run=^" + t.Name() + "$"}
	if dir := os.Getenv("GOCOVERDIR"); testing.CoverMode() != "" && dir != "" {
		// 让 go test 一起汇总在子进程中执行的断言和 ID 回绕分支。
		args = append(args, "-test.gocoverdir="+dir)
	}
	args = append(args, "--", role)
	return exec.CommandContext(t.Context(), os.Args[0], append(args, values...)...)
}

func runRecorderSubprocess(t *testing.T, role string, values ...string) {
	t.Helper()
	cmd := recorderCommand(t, role, values...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s subprocess: %v\n%s", role, err, output)
	}
}

type secretValue string

func (v secretValue) LogValue() slog.Value { return slog.StringValue("resolved:" + string(v)) }

func TestRecorderResolvesLogValuerAndSkipsEmptyKey(t *testing.T) {
	rec := newTraceRecorder()
	_, span := rec.Tracer("test").Start(t.Context(), "op",
		tracing.WithAttrs(slog.Any("k", secretValue("ok")), slog.Attr{}),
	)
	span.End()
	got, ok := rec.SpanByName("op")
	if !ok {
		t.Fatal("span not recorded")
	}
	if got.Attrs["k"] != "resolved:ok" {
		t.Fatalf("Attrs[k] = %q, want resolved:ok", got.Attrs["k"])
	}
	if _, exists := got.Attrs[""]; exists {
		t.Fatalf("empty key attr was recorded: %+v", got.Attrs)
	}
}

type tracerFunc func(context.Context, string, ...tracing.SpanOption) (context.Context, tracing.Span)

func (f tracerFunc) Tracer(string) tracing.Tracer { return f }
func (f tracerFunc) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	return f(ctx, name, opts...)
}

type alwaysRecording struct{ tracing.Span }

func (alwaysRecording) IsRecording() bool { return true }

type extractFunc struct {
	tracing.Propagator
	extract func(context.Context, tracing.Carrier) context.Context
}

func (p extractFunc) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	return p.extract(ctx, c)
}

// runTraceContract 供后端作者自检。子进程允许各项约定按预期失败。
func TestRunRejectsBrokenBackends(t *testing.T) {
	const role = "nonconforming-backends"
	if args := recorderSubprocessArgs(t); len(args) == 1 && args[0] == role {
		rec := newTraceRecorder()
		base := rec.Tracer("broken")
		t.Run("lost context", func(t *testing.T) {
			runTraceContract(t, tracerFunc(func(ctx context.Context, n string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
				_, s := base.Start(ctx, n, opts...)
				return ctx, s
			}), rec)
		})
		t.Run("lost options and lifecycle", func(t *testing.T) {
			runTraceContract(t, tracerFunc(func(ctx context.Context, n string, _ ...tracing.SpanOption) (context.Context, tracing.Span) {
				ctx, s := base.Start(ctx, n)
				return ctx, alwaysRecording{s}
			}), nil)
		})
		t.Run("detached child", func(t *testing.T) {
			runTraceContract(t, tracerFunc(func(_ context.Context, n string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
				return base.Start(context.Background(), n, opts...)
			}), rec)
		})
		t.Run("ignored carrier", func(t *testing.T) {
			runTraceContract(t, rec, extractFunc{rec, func(ctx context.Context, _ tracing.Carrier) context.Context { return ctx }})
		})
		t.Run("fabricated upstream", func(t *testing.T) {
			parent, s := base.Start(t.Context(), "fallback")
			defer s.End()
			runTraceContract(t, rec, extractFunc{rec, func(ctx context.Context, c tracing.Carrier) context.Context {
				if len(c.Keys()) == 0 {
					return parent
				}
				return rec.Extract(ctx, c)
			}})
		})
		return
	}
	out, err := recorderCommand(t, role).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("suite exit = %v\n%s", err, out)
	}
	output := string(out)
	for _, check := range []string{
		"lost_context/StartPutsSpanInContext",
		"lost_context/PropagationRoundTrip",
		"lost_options_and_lifecycle/NewRoot",
		"lost_options_and_lifecycle/SafeAfterEndAndWithNil",
		"detached_child/ChildSharesTrace",
		"detached_child/PropagationRoundTrip",
		"ignored_carrier/PropagationRoundTrip",
		"fabricated_upstream/PropagationRoundTrip",
	} {
		if !strings.Contains(output, "--- FAIL: "+t.Name()+"/"+check+" ") {
			t.Errorf("suite did not report failed check %s\n%s", check, output)
		}
	}
}

// runTraceContract checks the behavior required of a tracing backend.
func runTraceContract(t *testing.T, tp tracing.TracerProvider, prop tracing.Propagator) {
	t.Helper()
	tracer := tp.Tracer("github.com/apus-run/gala/components/observe/tracing/contract")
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

// SpanData 是一个已结束 span 的快照。
type SpanData struct {
	Scope      string
	Name       string
	Kind       tracing.SpanKind
	TraceID    string
	SpanID     string
	ParentID   string
	Attrs      map[string]string
	Events     []string
	Status     tracing.StatusCode
	StatusDesc string
	Errors     []error
	Links      []tracing.Link
	StartTime  time.Time
	Ended      bool
}

// traceRecorder 实现 tracing.TracerProvider 和 tracing.Propagator，在内存中记录所有创建的 span。
// 根 span 默认采样，使用序列生成的 TraceID。沿用父级 TraceID 时继承采样位和随机位。
type traceRecorder struct {
	mu    sync.Mutex
	spans []SpanData
}

var (
	_ tracing.TracerProvider = (*traceRecorder)(nil)
	_ tracing.Propagator     = (*traceRecorder)(nil)
)

func newTraceRecorder() *traceRecorder { return &traceRecorder{} }

// Spans 返回已结束的 span（按结束顺序）。
func (r *traceRecorder) Spans() []SpanData {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.spans)
	for i := range out {
		s := &out[i]
		s.Attrs = maps.Clone(s.Attrs)
		s.Events = slices.Clone(s.Events)
		s.Errors = slices.Clone(s.Errors)
		s.Links = cloneLinks(s.Links)
	}
	return out
}

func cloneLinks(links []tracing.Link) []tracing.Link {
	out := slices.Clone(links)
	for i := range out {
		out[i].Attrs = slices.Clone(out[i].Attrs)
	}
	return out
}

// Reset 清空已记录的 span。
func (r *traceRecorder) Reset() {
	r.mu.Lock()
	r.spans = nil
	r.mu.Unlock()
}

// SpanByName 返回第一个同名 span。
func (r *traceRecorder) SpanByName(name string) (SpanData, bool) {
	for _, s := range r.Spans() {
		if s.Name == name {
			return s, true
		}
	}
	return SpanData{}, false
}

// 各 traceRecorder 共享进程内的 ID 序列。随机起点降低了不同进程序列重叠的概率。
var idSequence atomic.Uint64

func init() {
	var seed [8]byte
	_, _ = rand.Read(seed[:]) // Go 1.24 起，Read 保证填满缓冲区。
	idSequence.Store(binary.BigEndian.Uint64(seed[:]))
}

func newID() string {
	id := idSequence.Add(1)
	if id == 0 { // W3C 保留全零 ID，计数器回绕时跳过。
		id = idSequence.Add(1)
	}
	return fmt.Sprintf("%016x", id)
}

func (r *traceRecorder) Tracer(scope string) tracing.Tracer { return tracer{r, scope} }

type tracer struct {
	r     *traceRecorder
	scope string
}

func (t tracer) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	cfg := tracing.NewSpanConfig(opts...)
	parent := tracing.SpanFromContext(ctx).SpanContext()
	s := &span{r: t.r, data: SpanData{
		Scope: t.scope, Name: name, Kind: cfg.Kind,
		SpanID: newID(), Attrs: map[string]string{},
		Links: cloneLinks(cfg.Links), StartTime: time.Now(),
	}}
	if parent.IsValid() && !cfg.NewRoot {
		s.data.TraceID, s.data.ParentID = parent.TraceID, parent.SpanID
		s.sampled = parent.Sampled
		s.randomTraceID = parent.RandomTraceID
		if s.data.SpanID == parent.SpanID {
			s.data.SpanID = newID()
		}
	} else {
		s.data.TraceID = newID() + newID()
		s.sampled = true
	}
	s.SetAttributes(cfg.Attrs...)
	return tracing.ContextWithSpan(ctx, s), s
}

type span struct {
	r             *traceRecorder
	sampled       bool
	randomTraceID bool
	mu            sync.Mutex
	data          SpanData
}

func (s *span) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	s.data.Ended = true
	s.r.mu.Lock()
	s.r.spans = append(s.r.spans, s.data)
	s.r.mu.Unlock()
}

func (s *span) SetName(n string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Name = n
	}
}

func (s *span) SetAttributes(attrs ...slog.Attr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	for _, a := range attrs {
		if a.Key == "" {
			continue
		}
		s.data.Attrs[a.Key] = a.Value.Resolve().String()
	}
}

func (s *span) AddEvent(n string, _ ...slog.Attr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Events = append(s.data.Events, n)
	}
}

func (s *span) RecordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Ended {
		return
	}
	s.data.Errors = append(s.data.Errors, err)
	s.data.Status, s.data.StatusDesc = tracing.StatusError, err.Error()
}

func (s *span) SetStatus(c tracing.StatusCode, d string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Ended {
		s.data.Status, s.data.StatusDesc = c, d
	}
}

func (s *span) IsRecording() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.data.Ended
}

// 链路标识和传播位在 Start 时确定，可以并发读取。
func (s *span) SpanContext() tracing.SpanContext {
	return tracing.SpanContext{
		TraceID: s.data.TraceID, SpanID: s.data.SpanID,
		Sampled: s.sampled, RandomTraceID: s.randomTraceID,
	}
}

// ---- propagation（简化版 W3C traceparent）----

const (
	header      = "traceparent"
	sampledFlag = 0x01
	randomFlag  = 0x02
)

func (r *traceRecorder) Inject(ctx context.Context, c tracing.Carrier) {
	sc := tracing.SpanFromContext(ctx).SpanContext()
	if !sc.IsValid() {
		return
	}
	var flags byte
	if sc.Sampled {
		flags |= sampledFlag
	}
	if sc.RandomTraceID {
		flags |= randomFlag
	}
	c.Set(header, fmt.Sprintf("00-%s-%s-%02x", sc.TraceID, sc.SpanID, flags))
}

// Extract 从 traceparent 恢复父级。消息头缺失或格式无效时返回原 ctx。
func (r *traceRecorder) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	parts := strings.SplitN(c.Get(header), "-", 5)
	if len(parts) < 4 {
		return ctx
	}
	version, traceID, spanID, flags := parts[0], parts[1], parts[2], parts[3]
	if !isLowerHex(version, 2) || version == "ff" || !isLowerHex(flags, 2) {
		return ctx
	}
	if !isLowerHex(traceID, 32) || strings.Trim(traceID, "0") == "" ||
		!isLowerHex(spanID, 16) || strings.Trim(spanID, "0") == "" {
		return ctx
	}
	bits, _ := strconv.ParseUint(flags, 16, 8)
	// OTel v1.44 的 00 版接受采样位和 TraceID 随机位，也允许单个尾随连字符。
	if version == "00" && (bits > 3 || len(parts) == 5 && parts[4] != "") {
		return ctx
	}
	sc := tracing.SpanContext{
		TraceID: traceID, SpanID: spanID,
		Sampled: bits&sampledFlag != 0, RandomTraceID: bits&randomFlag != 0,
	}
	return tracing.ContextWithSpan(ctx, remote{sc})
}

func isLowerHex(s string, width int) bool {
	if len(s) != width {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// remote 表示从上游传来的 span，只携带标识。
type remote struct{ sc tracing.SpanContext }

func (remote) IsRecording() bool                    { return false }
func (remote) End()                                 {}
func (remote) SetName(string)                       {}
func (remote) SetAttributes(...slog.Attr)           {}
func (remote) AddEvent(string, ...slog.Attr)        {}
func (remote) RecordError(error)                    {}
func (remote) SetStatus(tracing.StatusCode, string) {}
func (r remote) SpanContext() tracing.SpanContext   { return r.sc }
