package instrument_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"

	"github.com/apus-run/gala/components/observe/adapters/prommetric"
	"github.com/apus-run/gala/components/observe/examples/instrument"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
	"github.com/apus-run/gala/components/observe/tracing"
	"github.com/apus-run/gala/components/observe/tracing/tracingtest"
	"github.com/prometheus/client_golang/prometheus"
)

func TestOperation(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	ops := instrument.New("db", "db.client.operation",
		instrument.WithTracerProvider(tr), instrument.WithMeterProvider(mr),
		instrument.WithSpanKind(tracing.SpanKindClient),
		instrument.WithLabels("db.collection.name"),
		instrument.WithErrorType(func(err error) string {
			if errors.Is(err, sql.ErrNoRows) {
				return "" // 查不到不算失败
			}
			return metrics.ErrorType(err)
		}))

	get := func(ctx context.Context, id string, result error) (err error) {
		ctx, op := ops.Start(ctx, "users.get", slog.String("db.collection.name", "users"), slog.String("user.id", id))
		defer func() { op.End(err) }()
		return result
	}
	ctx := context.Background()
	_ = get(ctx, "1", nil)
	_ = get(ctx, "2", sql.ErrNoRows)
	_ = get(ctx, "3", context.DeadlineExceeded)

	pts := mr.Points("db.client.operation.duration")
	if len(pts) != 3 {
		t.Fatalf("points = %d", len(pts))
	}
	if _, ok := pts[0].Attrs["user.id"]; ok {
		t.Fatal("undeclared high-cardinality attr leaked into metrics")
	}
	var timeouts, ok int
	for _, p := range pts {
		switch p.Attrs["error.type"] {
		case "timeout":
			timeouts++
		case "":
			ok++
		}
	}
	if timeouts != 1 || ok != 2 {
		t.Fatalf("error.type distribution: %+v", pts)
	}

	spans := tr.Spans()
	if len(spans) != 3 || spans[0].Kind != tracing.SpanKindClient || spans[0].Attrs["user.id"] != "1" {
		t.Fatalf("spans = %+v", spans)
	}
	if spans[1].Status == tracing.StatusError || spans[2].Status != tracing.StatusError {
		t.Fatal("span status should follow error classification")
	}
}

func TestDoWithPanic(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	ops := instrument.New("job", "job.run", instrument.WithTracerProvider(tr), instrument.WithMeterProvider(mr))

	var v int
	err := ops.Do(context.Background(), "compute", func(ctx context.Context) error {
		if tracing.TraceID(ctx) == "" {
			t.Error("ctx inside Do has no span")
		}
		v = 42
		return nil
	})
	if v != 42 || err != nil {
		t.Fatal(v, err)
	}
	cause := errors.New("job failed")
	func() {
		defer func() {
			if got := recover(); got != cause {
				t.Errorf("panic = %v, want the original error %v", got, cause)
			}
		}()
		_ = ops.Do(t.Context(), "explode", func(context.Context) error { panic(cause) })
	}()
	found := false
	for _, p := range mr.Points("job.run.duration") {
		if p.Attrs["operation"] == "explode" && p.Attrs["error.type"] == "panic" {
			found = true
		}
	}
	if s, _ := tr.SpanByName("explode"); !found || s.Status != tracing.StatusError {
		t.Fatalf("panic not recorded: %+v", mr.Points("job.run.duration"))
	}
}

func TestStartOwnsAttrsAndReservedLabels(t *testing.T) {
	tr, mr := tracingtest.New(), metricstest.New()
	ops := instrument.New("repo", "db", instrument.WithTracerProvider(tr), instrument.WithMeterProvider(mr),
		instrument.WithLabels("operation", "error.type", "table"))
	for _, err := range []error{nil, context.DeadlineExceeded} {
		attrs := []slog.Attr{slog.String("table", "orders"), slog.String("operation", "spoof"), slog.String("error.type", "spoof")}
		_, op := ops.Start(t.Context(), "select", attrs...)
		attrs[0] = slog.String("table", "changed")
		op.End(err)
	}
	points, spans := mr.Points("db.duration"), tr.Spans()
	if len(points) != 2 || len(spans) != 2 {
		t.Fatalf("points=%v spans=%v", points, spans)
	}
	for i, wantErr := range []string{"", "timeout"} {
		p, s := points[i], spans[i]
		if p.Attrs["operation"] != "select" || p.Attrs["table"] != "orders" || s.Attrs["table"] != "orders" ||
			p.Attrs["error.type"] != wantErr || s.Attrs["error.type"] != wantErr {
			t.Errorf("point=%+v span=%+v", p, s)
		}
	}
}

func TestHistogramUsesConfiguredBuckets(t *testing.T) {
	bounds := []float64{0.01, 0.2}
	opt := instrument.WithBuckets(bounds...)
	bounds[0] = 0.1
	reg := prometheus.NewRegistry()
	op := instrument.New("repo", "query", opt, instrument.WithMeterProvider(prommetric.New(reg)))
	_, call := op.Start(t.Context(), "select")
	call.End(nil)
	f, err := reg.Gather()
	if err != nil || len(f) != 1 {
		t.Fatal(f, err)
	}
	h := f[0].Metric[0].GetHistogram()
	if h.GetSampleCount() != 1 || len(h.Bucket) != 2 || h.Bucket[0].GetUpperBound() != 0.01 || h.Bucket[1].GetUpperBound() != 0.2 {
		t.Fatalf("histogram=%v", h)
	}
}
