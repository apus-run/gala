package tracing

import (
	"context"
)

// NoopTracerProvider 返回什么都不做的 TracerProvider。
func NoopTracerProvider() TracerProvider { return noopProvider{} }

// NoopPropagator 返回什么都不做的 Propagator。
func NoopPropagator() Propagator { return noopPropagator{} }

type noopProvider struct{}

func (noopProvider) Tracer(string) Tracer { return noopTracer{} }

type noopTracer struct{}

func (noopTracer) Start(ctx context.Context, _ string, _ ...SpanOption) (context.Context, Span) {
	return ctx, noopSpan{}
}

type noopSpan struct{}

func (noopSpan) IsRecording() bool            { return false }
func (noopSpan) End()                         {}
func (noopSpan) SetName(string)               {}
func (noopSpan) SetAttributes(...Attr)        {}
func (noopSpan) AddEvent(string, ...Attr)     {}
func (noopSpan) RecordError(error)            {}
func (noopSpan) SetStatus(StatusCode, string) {}
func (noopSpan) SpanContext() SpanContext     { return SpanContext{} }

type noopPropagator struct{}

func (noopPropagator) Inject(context.Context, Carrier)                        {}
func (noopPropagator) Extract(ctx context.Context, _ Carrier) context.Context { return ctx }
