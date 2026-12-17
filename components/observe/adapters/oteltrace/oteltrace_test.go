package oteltrace_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func newProvider() (*oteltrace.TracerProvider, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	return oteltrace.New(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))), rec
}

func TestConcurrentChildrenReachSDK(t *testing.T) {
	tp, rec := newProvider()
	tracer := tp.Tracer("worker")
	ctx, parent := tracer.Start(t.Context(), "parent")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, child := tracer.Start(ctx, "child")
			child.End()
		})
	}
	wg.Wait()
	parent.End()
	spans := rec.Ended()
	if len(spans) != 9 {
		t.Fatalf("exported %d spans, want 9", len(spans))
	}
	for _, s := range spans[:8] {
		if s.Parent().SpanID().String() != parent.SpanContext().SpanID || s.SpanContext().TraceID().String() != parent.SpanContext().TraceID {
			t.Fatalf("child lost SDK parent: %v", s.Parent())
		}
	}
}

func TestSpanKindsAndTypedAttributesReachSDK(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind tracing.SpanKind
		want trace.SpanKind
	}{
		{"client", tracing.SpanKindClient, trace.SpanKindClient},
		{"publish", tracing.SpanKindProducer, trace.SpanKindProducer},
		{"consume", tracing.SpanKindConsumer, trace.SpanKindConsumer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, rec := newProvider()
			_, s := p.Tracer("jobs").Start(t.Context(), tc.name, tracing.WithSpanKind(tc.kind),
				tracing.WithLinks(tracing.Link{SpanContext: tracing.SpanContext{TraceID: "malformed", SpanID: "link"}}),
				tracing.WithAttrs(slog.Group("job", slog.Uint64("id", math.MaxUint64),
					slog.Any("queue", []string{"a", "b"}), slog.Any("ids", []int64{1, 2}),
					slog.Any("weights", []float64{0.5, 1}), slog.Any("ready", []bool{true, false}),
					slog.Any("reason", errors.New("paused")))))
			s.End()
			ended := rec.Ended()
			if len(ended) != 1 {
				t.Fatalf("ended spans = %d, want one", len(ended))
			}
			got := ended[0]
			attrs := attribute.NewSet(got.Attributes()...)
			want := attribute.NewSet(attribute.String("job.id", "18446744073709551615"),
				attribute.StringSlice("job.queue", []string{"a", "b"}), attribute.Int64Slice("job.ids", []int64{1, 2}),
				attribute.Float64Slice("job.weights", []float64{0.5, 1}), attribute.BoolSlice("job.ready", []bool{true, false}),
				attribute.String("job.reason", "paused"))
			if got.SpanKind() != tc.want || len(got.Links()) != 0 || !attrs.Equals(&want) {
				t.Fatalf("kind=%v links=%v attrs=%v", got.SpanKind(), got.Links(), attrs.ToSlice())
			}
		})
	}
}

func TestGlobalDefaultsAndClearedParent(t *testing.T) {
	sdk := sdktrace.NewTracerProvider()
	oldTP, oldProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdk)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(oldTP)
		otel.SetTextMapPropagator(oldProp)
	})
	tp, prop := oteltrace.New(nil), oteltrace.NewPropagator(nil)
	ctx, parent := tp.Tracer("app").Start(t.Context(), "root")
	defer parent.End()
	h := tracing.MapCarrier{}
	prop.Inject(ctx, h)
	if sc := tracing.SpanFromContext(prop.Extract(t.Context(), h)).SpanContext(); !sc.IsValid() || sc != parent.SpanContext() {
		t.Fatalf("global TraceContext round trip = %+v", sc)
	}
	cleared := tracing.ContextWithSpan(ctx, nil)
	h = tracing.MapCarrier{}
	prop.Inject(cleared, h)
	if trace.SpanContextFromContext(cleared).IsValid() || len(h) != 0 {
		t.Fatalf("cleared context propagated %v", h)
	}
	_, s := oteltrace.New(noop.NewTracerProvider()).Tracer("app").Start(cleared, "noop")
	defer s.End()
	if sc := s.SpanContext(); sc != (tracing.SpanContext{}) {
		t.Fatalf("noop context = %+v", sc)
	}
}

type clearingBaggage struct{ propagation.Baggage }

func (p clearingBaggage) Extract(ctx context.Context, c propagation.TextMapCarrier) context.Context {
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	return p.Baggage.Extract(ctx, c)
}

type baggageOnFreshContext struct{ propagation.Baggage }

func (p baggageOnFreshContext) Extract(_ context.Context, c propagation.TextMapCarrier) context.Context {
	return p.Baggage.Extract(context.Background(), c)
}

func TestExtractWithActiveRecorderSpan(t *testing.T) {
	prop := oteltrace.NewPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	tp, _ := newProvider()
	bridged, outer := tp.Tracer("test").Start(t.Context(), "outer")
	defer outer.End()

	for _, tc := range []struct {
		name        string
		base        context.Context
		propagator  oteltrace.Propagator
		headers     tracing.MapCarrier
		wantBaggage string
	}{
		{"empty", t.Context(), prop, tracing.MapCarrier{}, ""},
		{"invalid traceparent", bridged, prop, tracing.MapCarrier{"traceparent": "00-aaaa-bbbb-01"}, ""},
		{"baggage only", bridged, prop, tracing.MapCarrier{"baggage": "tenant=gala"}, "gala"},
		{"propagator clears native parent", t.Context(), oteltrace.NewPropagator(clearingBaggage{}), tracing.MapCarrier{"baggage": "tenant=gala"}, "gala"},
		{"propagator returns a fresh context", t.Context(), oteltrace.NewPropagator(baggageOnFreshContext{}), tracing.MapCarrier{"baggage": "tenant=gala"}, "gala"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newTraceRecorder()
			ctx, local := rec.Tracer("test").Start(tc.base, "local")
			want := local.SpanContext()
			extracted := tc.propagator.Extract(ctx, tc.headers)
			current := tracing.SpanFromContext(extracted)
			if current != local || !current.IsRecording() {
				t.Errorf("current span = %T, recording = %t, want the active Recorder span", current, current.IsRecording())
			}
			current.SetAttributes(slog.String("after", "extract"))
			local.End()
			if got, ok := rec.SpanByName("local"); !ok || got.Attrs["after"] != "extract" {
				t.Errorf("local span attributes after Extract = %v", got.Attrs)
			}
			if got := baggage.FromContext(extracted).Member("tenant").Value(); got != tc.wantBaggage {
				t.Errorf("tenant = %q, want %q", got, tc.wantBaggage)
			}
			if got := trace.SpanContextFromContext(extracted); got.TraceID().String() != want.TraceID || got.SpanID().String() != want.SpanID {
				t.Errorf("native parent = %v, want %+v", got, want)
			}
		})
	}

	rec := newTraceRecorder()
	tracer := rec.Tracer("test")
	ctx, local := tracer.Start(bridged, "local")
	defer local.End()
	upstream, remote := tracer.Start(t.Context(), "upstream")
	defer remote.End()
	checkRemote := func(name string, from context.Context, want tracing.SpanContext) {
		t.Run(name, func(t *testing.T) {
			headers := tracing.MapCarrier{}
			rec.Inject(from, headers)
			extracted := prop.Extract(ctx, headers)
			current := tracing.SpanFromContext(extracted)
			if got := current.SpanContext(); got != want || current.IsRecording() {
				t.Errorf("extracted parent = %+v, recording = %t, want remote %+v", got, current.IsRecording(), want)
			}
			if got := trace.SpanContextFromContext(extracted); !got.IsRemote() || got.SpanID().String() != want.SpanID {
				t.Errorf("native parent = %v, want remote SpanID %s", got, want.SpanID)
			}
		})
	}
	checkRemote("valid remote parent", upstream, remote.SpanContext())
	checkRemote("valid remote parent with the same IDs", ctx, local.SpanContext())
}

func TestLateBridgeDistinguishesRemoteTraceState(t *testing.T) {
	raw := propagation.TraceContext{}
	headers := tracing.MapCarrier{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":  "vendor=first",
	}
	remote := raw.Extract(t.Context(), headers)
	ctx, local := newTraceRecorder().Tracer("app").Start(remote, "local")
	defer local.End()
	bridge := oteltrace.New(nil)
	if got := tracing.SpanFromContextWithBridge(ctx, bridge); got != local {
		t.Fatalf("unchanged remote parent displaced the local span: got %T", got)
	}

	headers["tracestate"] = "vendor=second"
	incoming := raw.Extract(ctx, headers)
	got := tracing.SpanFromContextWithBridge(incoming, bridge)
	native, ok := oteltrace.Unwrap(got)
	if !ok || !native.SpanContext().Equal(trace.SpanContextFromContext(incoming)) {
		t.Fatalf("resolved parent = %T %+v, want remote tracestate %q", got, got.SpanContext(), headers["tracestate"])
	}
}

func TestRecorderOTelMapCarrierPropagation(t *testing.T) {
	rec := newTraceRecorder()
	client := rec.Tracer("client")
	tp, exported := newProvider()
	prop := oteltrace.NewPropagator(propagation.TraceContext{})

	ctx, request := client.Start(t.Context(), "request")
	defer request.End()
	requestHeaders := tracing.MapCarrier{}
	rec.Inject(ctx, requestHeaders)
	if _, mixedCase := requestHeaders["Traceparent"]; mixedCase || requestHeaders["traceparent"] == "" {
		t.Errorf("Recorder injected headers %v, want lowercase traceparent", requestHeaders.Keys())
	}

	ctx = prop.Extract(t.Context(), requestHeaders)
	ctx, handle := tp.Tracer("server").Start(ctx, "handle")
	replyHeaders := tracing.MapCarrier{}
	prop.Inject(ctx, replyHeaders)
	handle.End()

	ctx = rec.Extract(t.Context(), replyHeaders)
	_, reply := client.Start(ctx, "reply")
	reply.End()

	spans := exported.Ended()
	if len(spans) != 1 {
		t.Fatalf("OTel recorded %d spans, want 1", len(spans))
	}
	parent, want := spans[0].Parent(), request.SpanContext()
	if parent.TraceID().String() != want.TraceID || parent.SpanID().String() != want.SpanID {
		t.Errorf("Recorder to OTel: handle parent = %v, want %+v", parent, want)
	}
	got, ok := rec.SpanByName("reply")
	want = handle.SpanContext()
	if !ok || got.TraceID != want.TraceID || got.ParentID != want.SpanID {
		t.Errorf("OTel to Recorder: reply = %+v, want parent %+v", got, want)
	}
}

func TestRecorderOTelUnsampledMapCarrierPropagation(t *testing.T) {
	upstream := oteltrace.New(sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample())))
	ctx, parent := upstream.Tracer("producer").Start(t.Context(), "publish")
	defer parent.End()
	want := parent.SpanContext()
	if !want.IsValid() || want.Sampled {
		t.Fatalf("expected a valid unsampled upstream span, got %+v", want)
	}

	prop := oteltrace.NewPropagator(propagation.TraceContext{})
	incoming := tracing.MapCarrier{}
	prop.Inject(ctx, incoming)
	rec := newTraceRecorder()
	remote := rec.Extract(t.Context(), incoming)
	if got := tracing.SpanFromContext(remote).SpanContext(); got != want {
		t.Errorf("Recorder extracted %+v, want %+v", got, want)
	}

	relayCtx, relay := rec.Tracer("relay").Start(remote, "process")
	defer relay.End()
	relayID := relay.SpanContext().SpanID
	if relayID == "" || relayID == want.SpanID {
		t.Fatalf("Recorder child SpanID = %q, parent SpanID = %q", relayID, want.SpanID)
	}

	for _, tc := range []struct {
		name   string
		ctx    context.Context
		spanID string
	}{
		{"forward", remote, want.SpanID},
		{"child", relayCtx, relayID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outgoing := tracing.MapCarrier{}
			rec.Inject(tc.ctx, outgoing)
			assertOTelPropagation(t, outgoing, tracing.SpanContext{TraceID: want.TraceID, SpanID: tc.spanID})
		})
	}
}

func TestRecorderOTelSamplingAcrossRecorders(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	parent := tracing.SpanContext{TraceID: traceID, SpanID: "00f067aa0ba902b7"}
	headers := tracing.MapCarrier{"traceparent": "00-" + traceID + "-" + parent.SpanID + "-00"}
	first, second := newTraceRecorder(), newTraceRecorder()
	recorders := []*traceRecorder{first, second}

	wantSnapshots := map[*traceRecorder]map[recorderSnapshot]bool{first: {}, second: {}}
	// 先登记最终校验。清理按逆序执行，两个 Recorder 的 span 都会先 End。
	t.Cleanup(func() {
		for i, rec := range recorders {
			assertRecorderSnapshots(t, i+1, rec.Spans(), wantSnapshots[rec])
		}
	})

	type spanKey struct{ traceID, spanID string }
	seen := map[spanKey]string{{parent.TraceID, parent.SpanID}: "upstream"}
	startSpan := func(
		rec *traceRecorder, ctx context.Context, name, wantParentID string, opts ...tracing.SpanOption,
	) (context.Context, tracing.SpanContext) {
		t.Helper()
		ctx, s := rec.Tracer("relay").Start(ctx, name, opts...)
		t.Cleanup(s.End)
		sc := s.SpanContext()
		wantSnapshots[rec][recorderSnapshot{name, sc.TraceID, sc.SpanID, wantParentID}] = true
		if !sc.IsValid() {
			t.Fatalf("%s: invalid span context %+v", name, sc)
		}
		key := spanKey{sc.TraceID, sc.SpanID}
		if previous, ok := seen[key]; ok {
			t.Fatalf("%s reused SpanID %s from %s in trace %s", name, sc.SpanID, previous, sc.TraceID)
		}
		seen[key] = name
		if got := tracing.SpanFromContext(ctx).SpanContext(); got != sc {
			t.Fatalf("%s: current span = %+v, want %+v", name, got, sc)
		}
		return ctx, sc
	}

	// 每个 Recorder 从消息头恢复父级，在本地嵌套三层后再传给下游。
	var branch context.Context
	for i, rec := range recorders {
		branch = rec.Extract(t.Context(), headers)
		if got := tracing.SpanFromContext(branch).SpanContext(); got != parent {
			t.Fatalf("Recorder %d extracted %+v, want %+v", i+1, got, parent)
		}
		for _, name := range []string{"receive", "process", "send"} {
			branch, parent = startSpan(rec, branch, name, parent.SpanID)
			if parent.TraceID != traceID || parent.Sampled {
				t.Fatalf("Recorder %d %s: got %+v, want unsampled trace %s", i+1, name, parent, traceID)
			}
		}
		headers = tracing.MapCarrier{}
		rec.Inject(branch, headers)
	}
	beforeFork := headers.Get("traceparent")
	assertOTelPropagation(t, headers, parent)

	rootCtx, root := startSpan(second, branch, "new root", "", tracing.WithNewRoot())
	if root.TraceID == traceID {
		t.Fatalf("WithNewRoot reused upstream TraceID %s", traceID)
	}
	rootChildCtx, rootChild := startSpan(second, rootCtx, "new root child", root.SpanID)
	originalChildCtx, originalChild := startSpan(second, branch, "original child", parent.SpanID)
	t.Run("original branch", func(t *testing.T) {
		afterFork := tracing.MapCarrier{}
		second.Inject(branch, afterFork)
		if got := afterFork.Get("traceparent"); got != beforeFork {
			t.Errorf("original branch traceparent after WithNewRoot = %q, before = %q", got, beforeFork)
		}
	})

	checkBranch := func(name string, ctx context.Context, created tracing.SpanContext, wantTraceID string, wantSampled bool) {
		t.Run(name, func(t *testing.T) {
			if created.TraceID != wantTraceID || created.Sampled != wantSampled {
				t.Fatalf("created span = %+v, want trace %s, sampled=%t", created, wantTraceID, wantSampled)
			}
			outgoing := tracing.MapCarrier{}
			second.Inject(ctx, outgoing)
			assertOTelPropagation(t, outgoing, created)
		})
	}
	checkBranch("new root", rootCtx, root, root.TraceID, true)
	checkBranch("new root child", rootChildCtx, rootChild, root.TraceID, true)
	checkBranch("original child", originalChildCtx, originalChild, traceID, false)
}

type recorderSnapshot struct{ name, traceID, spanID, parentID string }

func assertRecorderSnapshots(t *testing.T, number int, spans []SpanData, remaining map[recorderSnapshot]bool) {
	t.Helper()
	if len(spans) != len(remaining) {
		t.Errorf("Recorder %d: got %d snapshots, want %d", number, len(spans), len(remaining))
	}
	for _, s := range spans {
		got := recorderSnapshot{s.Name, s.TraceID, s.SpanID, s.ParentID}
		if !remaining[got] {
			t.Errorf("Recorder %d: unexpected snapshot %+v", number, got)
		}
		delete(remaining, got)
	}
	for missing := range remaining {
		t.Errorf("Recorder %d: missing snapshot %+v", number, missing)
	}
}

func assertOTelPropagation(t *testing.T, headers tracing.MapCarrier, want tracing.SpanContext) {
	t.Helper()
	flags := "00"
	if want.Sampled {
		flags = "01"
	}
	wantHeader := "00-" + want.TraceID + "-" + want.SpanID + "-" + flags
	if got := headers.Get("traceparent"); got != wantHeader {
		t.Fatalf("traceparent = %q, want %q", got, wantHeader)
	}
	received := oteltrace.NewPropagator(propagation.TraceContext{}).Extract(t.Context(), headers)
	if got := tracing.SpanFromContext(received).SpanContext(); got != want {
		t.Fatalf("OTel extracted %+v, want %+v", got, want)
	}
	if got := trace.SpanContextFromContext(received); got.SpanID().String() != want.SpanID || !got.IsRemote() {
		t.Fatalf("OTel SDK parent SpanID = %s, remote = %t, want SpanID = %s, remote = true",
			got.SpanID(), got.IsRemote(), want.SpanID)
	}
	downstream := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())))
	_, child := downstream.Tracer("consumer").Start(received, "consume")
	defer child.End()
	sc := child.SpanContext()
	if sc.TraceID().String() != want.TraceID || sc.IsSampled() != want.Sampled || child.IsRecording() != want.Sampled {
		t.Errorf("OTel child: trace=%s, sampled=%t, recording=%t, want trace %s, sampled=%t",
			sc.TraceID(), sc.IsSampled(), child.IsRecording(), want.TraceID, want.Sampled)
	}
}

func TestLinksReachSDK(t *testing.T) {
	tp, rec := newProvider()
	tr := tp.Tracer("test")
	ctx, up := tr.Start(context.Background(), "upstream")
	up.End()
	_, s := tr.Start(ctx, "batch", tracing.WithNewRoot(), tracing.WithLinks(tracing.LinkFromContext(ctx)))
	s.End()

	spans := rec.Ended()
	batch := spans[len(spans)-1]
	if batch.Parent().IsValid() {
		t.Fatal("WithNewRoot ignored")
	}
	if len(batch.Links()) != 1 || batch.Links()[0].SpanContext.TraceID().String() != up.SpanContext().TraceID {
		t.Fatalf("links = %+v", batch.Links())
	}
}

// 官方埋点库（这里用 OTel Tracer 直接模拟）创建的 span，能被 tracing 包读到。
func TestContextBridge(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	sdk := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	tracing.SetTracerProvider(oteltrace.New(sdk))
	t.Cleanup(func() { tracing.SetTracerProvider(nil) })

	ctx, ours := tracing.GetTracer("ours").Start(context.Background(), "ours")
	defer ours.End()
	ctx, native := sdk.Tracer("otelsql").Start(ctx, "native") // 只写 OTel 的 ctx
	defer native.End()

	if got := tracing.SpanFromContext(ctx).SpanContext().SpanID; got != native.SpanContext().SpanID().String() {
		t.Fatalf("bridge returned %s, want native span", got)
	}
	if native.SpanContext().TraceID().String() != ours.SpanContext().TraceID {
		t.Fatal("native span is not a child of ours")
	}
	if s, ok := oteltrace.Unwrap(tracing.SpanFromContext(ctx)); !ok || s.SpanContext().SpanID() != native.SpanContext().SpanID() {
		t.Fatal("Unwrap failed")
	}
	_ = trace.SpanFromContext(ctx) // 知道后端的代码可以直接用 OTel API
}

// 父 span 只存在于 tracing 的 ctx 里（例如交给后台 goroutine 时），OTel span 也要接上同一条链路。
func TestParentOnlyInTracingContext(t *testing.T) {
	tp, _ := newProvider()
	_, parent := tp.Tracer("test").Start(context.Background(), "request")
	defer parent.End()

	bg := tracing.ContextWithSpan(context.Background(), parent)
	carrier := propagation.MapCarrier{}
	oteltrace.NewPropagator(propagation.TraceContext{}).Inject(bg, carrier)
	sc := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), carrier))
	if !sc.IsValid() || sc.TraceID().String() != parent.SpanContext().TraceID || sc.SpanID().String() != parent.SpanContext().SpanID {
		t.Fatalf("injected traceparent = %q, want parent %+v", carrier.Get("traceparent"), parent.SpanContext())
	}
	_, child := tp.Tracer("test").Start(bg, "async job")
	defer child.End()
	if child.SpanContext().TraceID != parent.SpanContext().TraceID {
		t.Fatal("child started a new trace instead of joining the parent")
	}
}

func TestExplicitSpanOverridesNativeParent(t *testing.T) {
	for _, mode := range []string{"global", "injected"} {
		t.Run(mode, func(t *testing.T) {
			exported := tracetest.NewSpanRecorder()
			sdk := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(exported))
			tp := oteltrace.New(sdk)
			if mode == "global" {
				tracing.SetTracerProvider(tp)
				t.Cleanup(func() { tracing.SetTracerProvider(nil) })
			}
			prop := oteltrace.NewPropagator(propagation.TraceContext{})
			ctxA, a := sdk.Tracer("native").Start(t.Context(), "A")
			defer a.End()
			for _, provider := range []tracing.TracerProvider{tp, newTraceRecorder()} {
				_, b := provider.Tracer("replacement").Start(t.Context(), "B")
				defer b.End()
				ctxB := tracing.ContextWithSpan(ctxA, b)
				if got := tracing.SpanFromContext(ctxB); got != b {
					t.Fatalf("current span = %T %+v, want explicit %T %+v", got, got.SpanContext(), b, b.SpanContext())
				}
				h := propagation.MapCarrier{}
				prop.Inject(ctxB, h)
				if got := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(t.Context(), h)); got.SpanID().String() != b.SpanContext().SpanID {
					t.Fatalf("injected parent = %s, want %s", got.SpanID(), b.SpanContext().SpanID)
				}
				ctx, child := tp.Tracer("adapter").Start(ctxB, "child")
				child.End()
				ended := exported.Ended()
				if got := ended[len(ended)-1].Parent().SpanID().String(); got != b.SpanContext().SpanID {
					t.Fatalf("child parent = %s, want %s", got, b.SpanContext().SpanID)
				}
				ctx, native := sdk.Tracer("native").Start(ctx, "grandchild")
				prop.Inject(ctx, h)
				got := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(t.Context(), h))
				if got.SpanID() != native.SpanContext().SpanID() {
					t.Fatalf("injection lost newer native span: %v", got)
				}
				native.End()
			}
			if !trace.SpanContextFromContext(ctxA).Equal(a.SpanContext()) {
				t.Fatal("replacement changed original context")
			}
			// 从显式注入的适配器取得上下文后，后续替换也对原生埋点可见。
			local, head := tp.Tracer("adapter").Start(ctxA, "head")
			defer head.End()
			foreign := newTraceRecorder().Tracer("app")
			for range 2 {
				_, next := foreign.Start(t.Context(), "replacement")
				defer next.End()
				local = tracing.ContextWithSpan(local, next)
				if got := trace.SpanContextFromContext(local).SpanID().String(); got != next.SpanContext().SpanID {
					t.Fatalf("native parent after explicit replacement = %s, want %s", got, next.SpanContext().SpanID)
				}
			}
		})
	}
}

func TestGroupSkipsEmptyAttrAndInlinesUnnamedGroup(t *testing.T) {
	p, rec := newProvider()
	_, s := p.Tracer("jobs").Start(t.Context(), "op",
		tracing.WithAttrs(
			slog.Group("g",
				slog.Attr{},
				slog.String("", "dropped"),
				slog.Group("", slog.String("inline", "ok")),
				slog.String("k", "v"),
			),
		),
	)
	s.End()
	ended := rec.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	got := attribute.NewSet(ended[0].Attributes()...)
	want := attribute.NewSet(
		attribute.String("g.inline", "ok"),
		attribute.String("g.k", "v"),
	)
	if !got.Equals(&want) {
		t.Fatalf("attrs = %v, want %v", got.ToSlice(), want.ToSlice())
	}
}

// A non-OTel span lets the bridge tests distinguish the original span from
// a native span with the same IDs. Only identity and attributes matter here.
type SpanData struct {
	Name, TraceID, SpanID, ParentID string
	Attrs                           map[string]string
}

type traceRecorder struct{ spans []SpanData }

func newTraceRecorder() *traceRecorder     { return &traceRecorder{} }
func (r *traceRecorder) Spans() []SpanData { return r.spans }
func (r *traceRecorder) SpanByName(name string) (SpanData, bool) {
	for _, s := range r.spans {
		if s.Name == name {
			return s, true
		}
	}
	return SpanData{}, false
}

var sequence atomic.Uint64

func (r *traceRecorder) Tracer(string) tracing.Tracer { return r }
func (r *traceRecorder) Start(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	cfg := tracing.NewSpanConfig(opts...)
	parent := tracing.SpanFromContext(ctx).SpanContext()
	id := sequence.Add(1)
	sc := tracing.SpanContext{TraceID: fmt.Sprintf("%032x", id), SpanID: fmt.Sprintf("%016x", id), Sampled: true}
	var parentID string
	if parent.IsValid() && !cfg.NewRoot {
		sc.TraceID, sc.Sampled, sc.RandomTraceID = parent.TraceID, parent.Sampled, parent.RandomTraceID
		parentID = parent.SpanID
	}
	s := &foreignSpan{Span: tracing.SpanFromContext(context.Background()), rec: r, sc: sc,
		data: SpanData{Name: name, TraceID: sc.TraceID, SpanID: sc.SpanID, ParentID: parentID, Attrs: map[string]string{}}}
	s.SetAttributes(cfg.Attrs...)
	return tracing.ContextWithSpan(ctx, s), s
}

type foreignSpan struct {
	tracing.Span
	rec  *traceRecorder
	sc   tracing.SpanContext
	data SpanData
}

func (s *foreignSpan) SpanContext() tracing.SpanContext { return s.sc }
func (s *foreignSpan) IsRecording() bool                { return s.rec != nil }
func (s *foreignSpan) SetAttributes(attrs ...slog.Attr) {
	if s.rec != nil {
		for _, a := range attrs {
			s.data.Attrs[a.Key] = a.Value.Resolve().String()
		}
	}
}
func (s *foreignSpan) End() {
	if s.rec != nil {
		s.rec.spans = append(s.rec.spans, s.data)
		s.rec = nil
	}
}

func (*traceRecorder) Inject(ctx context.Context, c tracing.Carrier) {
	sc := tracing.SpanFromContext(ctx).SpanContext()
	if !sc.IsValid() {
		return
	}
	flags := 0
	if sc.Sampled {
		flags |= 1
	}
	if sc.RandomTraceID {
		flags |= 2
	}
	c.Set("traceparent", fmt.Sprintf("00-%s-%s-%02x", sc.TraceID, sc.SpanID, flags))
}

func (*traceRecorder) Extract(ctx context.Context, c tracing.Carrier) context.Context {
	// Decode the header without attaching an SDK bridge to the test context.
	native := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), c))
	if !native.IsValid() {
		return ctx
	}
	sc := tracing.SpanContext{TraceID: native.TraceID().String(), SpanID: native.SpanID().String(), Sampled: native.IsSampled(), RandomTraceID: native.TraceFlags().IsRandom()}
	return tracing.ContextWithSpan(ctx, &foreignSpan{Span: tracing.SpanFromContext(context.Background()), sc: sc})
}
