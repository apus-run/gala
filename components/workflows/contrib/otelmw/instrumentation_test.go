package otelmw_test

import (
	"context"
	"errors"
	"testing"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/otelmw"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceContextAndReplayMetrics(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	inst, err := otelmw.New(otelmw.WithTracerProvider(tracer), otelmw.WithMeterProvider(meter))
	check(t, err)
	ctx, startSpan := tracer.Tracer("app").Start(t.Context(), "start")
	meta := inst.Propagator().Extract(ctx)
	startSpan.End()
	regenerated := inst.Propagator().Inject(t.Context(), meta)
	rec := workflows.RunRecord{ID: "r1", Definition: workflows.DefinitionKey{Name: "approval", Version: 2}, Queue: "expenses"}
	run := inst.RunMiddleware()(func(ctx context.Context, _ workflows.RunRecord) ([]byte, error) {
		step := inst.StepMiddleware()(func(context.Context, workflows.StepInfo) (any, error) { return "result", nil })
		info := workflows.StepInfo{RunID: rec.ID, Definition: rec.Definition, StepKey: "approve"}
		if _, err := step(ctx, info); err != nil {
			return nil, err
		}
		info.Replayed = true
		_, err := step(ctx, info)
		return nil, err
	})
	_, err = run(regenerated, rec)
	check(t, err)
	var advances, steps int
	for _, span := range recorder.Ended() {
		switch span.Name() {
		case "workflow.advance approval":
			advances++
			links := span.Links()
			if len(links) != 1 || links[0].SpanContext.TraceID() != startSpan.SpanContext().TraceID() ||
				span.Parent().IsValid() || span.SpanKind() != trace.SpanKindConsumer {
				t.Fatalf("unexpected replay trace links %v and parent %v", links, span.Parent())
			}
		case "workflow.step approve":
			steps++
		}
	}
	if advances != 1 || steps != 1 {
		t.Fatalf("spans from advance = %d and step = %d", advances, steps)
	}

	unavailable := errors.New("Redis unavailable")
	notifier := inst.Notifier(workflows.NotifierFunc(func(context.Context, workflows.Wakeup) error { return unavailable }))
	if err := notifier.Notify(ctx, workflows.Wakeup{RunID: rec.ID, Queue: rec.Queue}); !errors.Is(err, unavailable) {
		t.Fatalf("wrapped Notify error = %v", err)
	}
	var metrics metricdata.ResourceMetrics
	check(t, reader.Collect(t.Context(), &metrics))
	counts := map[string]int64{}
	for _, scope := range metrics.ScopeMetrics {
		for _, m := range scope.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, point := range sum.DataPoints {
					counts[m.Name] += point.Value
				}
			}
		}
	}
	for _, name := range []string{"workflow.wakeup.errors", "workflow.step.executions", "workflow.step.replays"} {
		if counts[name] != 1 {
			t.Fatalf("metric %s = %d, want 1", name, counts[name])
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
