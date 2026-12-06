package oteltrace_test

import (
	"context"
	"log/slog"
	"reflect"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/apus-run/gala/components/observe/adapters/oteltrace"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
)

func TestBaggageAfterNativeExtractWithSameIDs(t *testing.T) {
	prop := oteltrace.NewPropagator(propagation.Baggage{})
	for _, mode := range []string{"injected", "global"} {
		t.Run(mode, func(t *testing.T) {
			tp, _ := newProvider()
			base := t.Context()
			if mode == "global" {
				tracing.SetTracerProvider(tp)
				t.Cleanup(func() { tracing.SetTracerProvider(nil) })
			} else {
				var outer tracing.Span
				base, outer = tp.Tracer("test").Start(base, "outer")
				defer outer.End()
			}
			rec := tracingtest.New()
			ctx, local := rec.Tracer("test").Start(base, "local")
			defer local.End()
			for _, state := range []string{"", "vendor=upstream"} {
				header := tracing.MapCarrier{"tracestate": state}
				rec.Inject(ctx, header)
				incoming := propagation.TraceContext{}.Extract(ctx, header)
				want := trace.SpanContextFromContext(incoming)
				if sc := local.SpanContext(); !want.IsRemote() || want.TraceID().String() != sc.TraceID ||
					want.SpanID().String() != sc.SpanID || want.IsSampled() != sc.Sampled || want.TraceState().String() != state {
					t.Fatalf("native Extract returned unexpected parent %v", want)
				}
				if got := tracing.SpanFromContext(incoming); got == local || got.IsRecording() {
					t.Errorf("native Extract with tracestate %q still resolves to the local span", state)
				}
				out := prop.Extract(incoming, tracing.MapCarrier{"baggage": "tenant=gala"})
				current := tracing.SpanFromContext(out)
				native, ok := oteltrace.Unwrap(current)
				if !ok || current.IsRecording() || !native.SpanContext().Equal(want) {
					t.Errorf("Gala parent after baggage = %T %+v, want remote %v", current, current.SpanContext(), want)
				}
				if sc := trace.SpanContextFromContext(out); !sc.Equal(want) {
					t.Errorf("native parent after baggage = %v, want %v", sc, want)
				}
				if got := baggage.FromContext(out).Member("tenant").Value(); got != "gala" {
					t.Errorf("extracted tenant = %q, want gala", got)
				}
			}
			if tracing.SpanFromContext(ctx) != local {
				t.Error("Extract replaced the span in the original context")
			}
		})
	}
}

type annotatedSpan struct {
	tracing.Span
	native trace.Span
}

func (s *annotatedSpan) Unwrap() trace.Span  { return s.native }
func (s *annotatedSpan) SetName(name string) { s.native.SetName(name) }
func (s *annotatedSpan) SetAttributes(attrs ...slog.Attr) {
	s.Span.SetAttributes(attrs...)
	s.Span.SetAttributes(slog.Bool("wrapped", true))
}

func TestBaggagePreservesWrappedSpan(t *testing.T) {
	tp, exported := newProvider()
	ctx, local := tp.Tracer("test").Start(t.Context(), "local")
	native, _ := oteltrace.Unwrap(local)
	wrapper := &annotatedSpan{Span: local, native: native}
	ctx = tracing.ContextWithSpan(ctx, wrapper)

	prop := oteltrace.NewPropagator(propagation.Baggage{})
	out := prop.Extract(ctx, tracing.MapCarrier{"baggage": "tenant=gala"})
	current := tracing.SpanFromContext(out)
	if current != wrapper || trace.SpanFromContext(out) != native {
		t.Errorf("baggage changed the active span: Gala %T, OTel %T", current, trace.SpanFromContext(out))
	}
	if got := baggage.FromContext(out).Member("tenant").Value(); got != "gala" {
		t.Errorf("extracted tenant = %q, want gala", got)
	}
	current.SetAttributes(slog.String("phase", "after"))
	local.End()
	ended := exported.Ended()
	if len(ended) != 1 {
		t.Fatalf("got %d ended spans, want 1", len(ended))
	}
	attrs := attribute.NewSet(ended[0].Attributes()...)
	if v, ok := attrs.Value("wrapped"); !ok || !v.AsBool() {
		t.Errorf("SetAttributes bypassed the wrapper: %v", attrs.ToSlice())
	}
}

func TestNativeExtractReplacesWrappedRemoteWithSameIDs(t *testing.T) {
	header := tracing.MapCarrier{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "tracestate": "vendor=upstream"}
	raw := propagation.TraceContext{}
	tp, _ := newProvider()
	bag := oteltrace.NewPropagator(propagation.Baggage{})
	meta := tracing.MapCarrier{"baggage": "tenant=gala"}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"adapter Extract", oteltrace.NewPropagator(raw).Extract(t.Context(), header)},
		{"first binding on native context", tracing.ContextWithBridge(raw.Extract(t.Context(), header), tp)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native := trace.SpanFromContext(tc.ctx)
			wrapped := &annotatedSpan{Span: tracing.SpanFromContext(tc.ctx), native: native}
			ctx := tracing.ContextWithSpan(tc.ctx, wrapped)
			if tracing.SpanFromContext(bag.Extract(ctx, meta)) != wrapped {
				t.Fatal("baggage replaced the wrapped remote parent")
			}
			incoming := raw.Extract(ctx, header)
			for _, out := range []context.Context{incoming, bag.Extract(incoming, meta)} {
				got := tracing.SpanFromContext(out)
				n, ok := oteltrace.Unwrap(got)
				if got == wrapped || !ok || !n.SpanContext().Equal(native.SpanContext()) {
					t.Fatalf("same-ID native Extract kept the wrong parent: %T %+v", got, got.SpanContext())
				}
			}
		})
	}
}

func TestBaggageExtractRetainsBridge(t *testing.T) {
	rec := tracingtest.New()
	tracer := rec.Tracer("test")
	ctx, local := tracer.Start(t.Context(), "local")
	defer local.End()
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"active parent", ctx},
		{"no parent", t.Context()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bag := oteltrace.NewPropagator(propagation.Baggage{})
			out := bag.Extract(tc.ctx, tracing.MapCarrier{"baggage": "tenant=gala"})
			if baggage.FromContext(out).Member("tenant").Value() != "gala" {
				t.Fatal("lost baggage")
			}
			headers := tracing.MapCarrier{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"}
			incoming := propagation.TraceContext{}.Extract(out, headers)
			remote := trace.SpanContextFromContext(incoming)
			_, child := tracer.Start(incoming, tc.name)
			child.End()
			snap, ok := rec.SpanByName(tc.name)
			if !ok || snap.TraceID != remote.TraceID().String() || snap.ParentID != remote.SpanID().String() || child.SpanContext().Sampled {
				t.Fatalf("child trace=%s parent=%s sampled=%t, want unsampled child of %v", snap.TraceID, snap.ParentID, child.SpanContext().Sampled, remote)
			}
		})
	}
}

type forwardingBridge struct {
	provider *oteltrace.TracerProvider
	writes   int
}

func (b *forwardingBridge) SpanFromContext(ctx context.Context) (tracing.Span, bool) {
	return b.provider.SpanFromContext(ctx)
}

func (b *forwardingBridge) ContextWithSpan(ctx context.Context, s tracing.Span) context.Context {
	b.writes++
	return b.provider.ContextWithSpan(ctx, s)
}

func TestBaggagePreservesOriginalBridge(t *testing.T) {
	tp, _ := newProvider()
	raw := propagation.TraceContext{}
	header := tracing.MapCarrier{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	bag := oteltrace.NewPropagator(propagation.NewCompositeTextMapPropagator(raw, propagation.Baggage{}))
	for _, tc := range []struct {
		name    string
		prop    oteltrace.Propagator
		wrapped bool
	}{
		{"native value", bag, false},
		{"wrapped value", bag, true},
		{"wrapped value on fresh context", oteltrace.NewPropagator(baggageOnFreshContext{}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &forwardingBridge{provider: tp}
			ctx := tracing.ContextWithBridge(raw.Extract(t.Context(), header), bridge)
			native := trace.SpanFromContext(ctx)
			wrapper := &annotatedSpan{Span: tracing.SpanFromContext(ctx), native: native}
			var marker trace.Span
			if tc.wrapped {
				ctx = tracing.ContextWithSpan(ctx, wrapper)
				marker = trace.SpanFromContext(ctx)
			}
			writes := bridge.writes
			out := tc.prop.Extract(ctx, tracing.MapCarrier{"baggage": "tenant=gala"})
			if baggage.FromContext(out).Member("tenant").Value() != "gala" {
				t.Fatal("lost baggage")
			}
			if tracing.BoundContextBridge(out) != bridge || bridge.writes != writes {
				t.Error("baggage changed the bridge or rebound the parent")
			}
			if marker != nil && (trace.SpanFromContext(out) != marker || tracing.SpanFromContext(out) != wrapper) {
				t.Error("baggage replaced the wrapper or its binding marker")
			}
			next := &annotatedSpan{Span: wrapper.Span, native: native}
			out = tracing.ContextWithSpan(out, next)
			if bridge.writes != writes+1 || tracing.SpanFromContext(out) != next || trace.SpanFromContext(out) == marker {
				t.Fatal("explicit replacement did not use the original callback and a new binding")
			}
		})
	}
}

type namedNativeSpan struct {
	trace.Span
	names *[]string
}

func (s namedNativeSpan) SetName(name string) { *s.names = append(*s.names, name) }

type nativeSpanPropagator struct {
	propagation.TraceContext
	parent trace.Span
}

func (p nativeSpanPropagator) Extract(ctx context.Context, _ propagation.TextMapCarrier) context.Context {
	return trace.ContextWithSpan(ctx, p.parent)
}

func TestSameIDValueSpanReplacement(t *testing.T) {
	headers := tracing.MapCarrier{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	remote := oteltrace.NewPropagator(propagation.TraceContext{}).Extract(t.Context(), headers)
	span := tracing.SpanFromContext(remote)
	native, _ := oteltrace.Unwrap(span)
	for _, mode := range []string{"explicit binding", "propagator"} {
		t.Run(mode, func(t *testing.T) {
			var first, second []string
			ctx := remote
			var previous trace.Span
			for _, names := range []*[]string{&first, &second} {
				value := namedNativeSpan{native, names}
				if mode == "explicit binding" {
					ctx = tracing.ContextWithSpan(ctx, &annotatedSpan{Span: span, native: value})
					marker := trace.SpanFromContext(ctx)
					if reflect.TypeOf(marker).Kind() != reflect.Pointer || marker == previous {
						t.Fatal("explicit replacement did not create a new binding marker")
					}
					previous = marker
				} else {
					ctx = oteltrace.NewPropagator(nativeSpanPropagator{parent: value}).Extract(ctx, headers)
				}
			}
			bag := oteltrace.NewPropagator(propagation.Baggage{})
			before := trace.SpanFromContext(ctx)
			out := bag.Extract(ctx, tracing.MapCarrier{"baggage": "tenant=gala"})
			if mode == "explicit binding" && before != trace.SpanFromContext(out) {
				t.Error("baggage did not preserve the native binding marker")
			}
			if mode == "propagator" {
				if s, ok := trace.SpanFromContext(out).(namedNativeSpan); !ok || s.names != &second {
					t.Fatal("lost the native span installed by the propagator")
				}
			}
			tracing.SpanFromContext(out).SetName("Gala")
			trace.SpanFromContext(out).SetName("OTel")
			if len(first) != 0 || len(second) != 2 || second[0] != "Gala" || second[1] != "OTel" {
				t.Fatalf("SetName calls on old/new bindings = %v/%v", first, second)
			}
		})
	}
}

func TestRecorderOTelVersion00Flags(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const spanID = "00f067aa0ba902b7"
	const prefix = "00-" + traceID + "-" + spanID + "-"
	rec := tracingtest.New()
	ctx, local := rec.Tracer("test").Start(t.Context(), "local")
	defer local.End()
	for _, tc := range []struct {
		suffix  string
		valid   bool
		sampled bool
	}{
		{"00-", true, false}, {"01-", true, true}, {"02-", true, false},
		{"03", true, true}, {"03-", true, true}, {"04", false, false}, {"04-", false, false},
		{"01--", false, false}, {"01-extra", false, false},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			headers := tracing.MapCarrier{"traceparent": prefix + tc.suffix}
			native := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(t.Context(), headers))
			if native.IsValid() != tc.valid || native.IsSampled() != tc.sampled {
				t.Fatalf("OTel accepted=%t sampled=%t, want %t and %t", native.IsValid(), native.IsSampled(), tc.valid, tc.sampled)
			}
			got := tracing.SpanFromContext(rec.Extract(ctx, headers))
			if !tc.valid {
				if got != local {
					t.Errorf("invalid header replaced the local parent with %+v", got.SpanContext())
				}
				return
			}
			want := tracing.SpanContext{
				TraceID: native.TraceID().String(), SpanID: native.SpanID().String(),
				Sampled: native.IsSampled(), RandomTraceID: native.TraceFlags().IsRandom(),
			}
			if sc := got.SpanContext(); sc != want || got.IsRecording() {
				t.Errorf("Recorder extracted %+v, recording=%t, want remote %+v", sc, got.IsRecording(), want)
			}
		})
	}
}

func TestRecorderRandomFlagPropagation(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "00f067aa0ba902b7"
	raw := oteltrace.NewPropagator(propagation.TraceContext{})
	first, second := tracingtest.New(), tracingtest.New()
	for _, flags := range []string{"02", "03"} {
		t.Run(flags, func(t *testing.T) {
			header := tracing.MapCarrier{"traceparent": "00-" + traceID + "-" + parentID + "-" + flags}
			check := func(p tracing.Propagator, ctx context.Context, tid, sid, wantFlags string) {
				t.Helper()
				out := tracing.MapCarrier{}
				p.Inject(ctx, out)
				if got, want := out.Get("traceparent"), "00-"+tid+"-"+sid+"-"+wantFlags; got != want {
					t.Errorf("traceparent = %q, want %q", got, want)
				}
			}

			remote := first.Extract(t.Context(), header)
			check(first, remote, traceID, parentID, flags)
			childCtx, child := second.Tracer("test").Start(remote, "child")
			defer child.End()
			check(second, childCtx, traceID, child.SpanContext().SpanID, flags)
			check(raw, childCtx, traceID, child.SpanContext().SpanID, flags)
			check(first, raw.Extract(t.Context(), header), traceID, parentID, flags)

			rootCtx, root := second.Tracer("test").Start(childCtx, "root", tracing.WithNewRoot())
			defer root.End()
			sc := root.SpanContext()
			if sc.TraceID == traceID {
				t.Fatal("WithNewRoot reused the incoming trace ID")
			}
			check(second, rootCtx, sc.TraceID, sc.SpanID, "01")
		})
	}
}
