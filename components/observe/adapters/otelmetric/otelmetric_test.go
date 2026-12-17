package otelmetric_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/observe/adapters/otelmetric"
	"github.com/apus-run/gala/components/observe/metrics"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestConcurrentCountersShareOneSDKStream(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			counter := provider.Meter("worker").Counter("jobs", metrics.WithLabels("queue"))
			counter.Add(t.Context(), 1, slog.String("queue", "email"))
		})
	}
	wg.Wait()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	if len(rm.ScopeMetrics) != 1 || len(rm.ScopeMetrics[0].Metrics) != 1 {
		t.Fatalf("duplicate streams: %+v", rm)
	}
	sum, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[float64])
	if !ok || len(sum.DataPoints) != 1 || sum.DataPoints[0].Value != 8 {
		t.Fatalf("counter: %+v", sum)
	}
}

func TestBindAndObservable(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	m := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))).Meter("test")

	c := metrics.Bind(m.Counter("jobs", metrics.WithLabels("queue")), slog.String("queue", "mail"))
	var reported int
	metrics.SetErrorHandler(func(error) { reported++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	c.Add(ctx, 2)
	c.Add(ctx, -2)
	c.Add(ctx, 3)
	reg := m.ObservableGauge("depth", func(_ context.Context, o metrics.Observer) error {
		o.Observe(7, slog.String("queue", "mail"))
		return nil
	}, metrics.WithLabels("queue"))
	defer reg.Unregister()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			switch d := mt.Data.(type) {
			case metricdata.Sum[float64]:
				got[mt.Name] = d.DataPoints[0].Value
			case metricdata.Gauge[float64]:
				got[mt.Name] = d.DataPoints[0].Value
			}
		}
	}
	if got["jobs"] != 5 || got["depth"] != 7 || reported != 1 {
		t.Fatalf("got %v, reported errors = %d", got, reported)
	}
}

func TestObservableCallbackCanUnregisterItself(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))).Meter("test")
	var reg metrics.Registration
	var calls int
	reg = m.ObservableGauge("pool.depth", func(_ context.Context, o metrics.Observer) error {
		calls++
		o.Observe(1)
		reg.Unregister()
		return nil
	})
	done := make(chan error, 1)
	ctx := t.Context()
	go func() {
		var rm metricdata.ResourceMetrics
		for range 2 {
			if err := reader.Collect(ctx, &rm); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil || calls != 1 {
			t.Fatalf("collect = %v, callbacks = %d", err, calls)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("collect blocked while unregistering inside the callback")
	}
	reg.Unregister()
}

func TestObservableFirstUseOfGlobalInstrument(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	p := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	m := metrics.GetMeter("cache")
	counter := metrics.Bind(m.Counter("lookups", metrics.WithLabels("cache", "result")), slog.String("cache", "users"))
	gauge := m.Gauge("size")
	metrics.SetMeterProvider(p)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	nextReader := sdkmetric.NewManualReader()
	next := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(nextReader)))
	first := true
	r := p.Meter("pool").ObservableGauge("depth", func(ctx context.Context, o metrics.Observer) error {
		o.Observe(1)
		if first {
			first = false
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			attrs := []slog.Attr{slog.String("result", "hit")}
			counter.Add(ctx, 2, attrs...)
			attrs[0] = slog.String("result", "miss")
			gauge.Set(ctx, 1)
			gauge.Set(ctx, 3)
			metrics.SetMeterProvider(next)
		}
		return nil
	})
	defer r.Unregister()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		for {
			var rm metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &rm); err != nil {
				done <- err
				return
			}
			var count, size float64
			for _, sm := range rm.ScopeMetrics {
				for _, mt := range sm.Metrics {
					switch mt.Name {
					case "lookups":
						p := mt.Data.(metricdata.Sum[float64]).DataPoints[0]
						result, _ := p.Attributes.Value("result")
						cache, _ := p.Attributes.Value("cache")
						if result.AsString() == "hit" && cache.AsString() == "users" {
							count = p.Value
						}
					case "size":
						size = mt.Data.(metricdata.Gauge[float64]).DataPoints[0].Value
					}
				}
			}
			if count == 2 && size == 3 {
				done <- nil
				return
			}
			select {
			case <-time.After(time.Millisecond):
			case <-ctx.Done():
				return
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cold callback measurements did not reach the original reader")
	}
	var replacement metricdata.ResourceMetrics
	if err := nextReader.Collect(ctx, &replacement); err != nil {
		t.Fatal(err)
	}
	for _, scope := range replacement.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name == "lookups" || metric.Name == "size" {
				t.Fatalf("callback measurement %q went to the replacement provider", metric.Name)
			}
		}
	}
}

func TestCallbackErrorReachesReaderAndHandler(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))).Meter("test")
	want := errors.New("pool closed")
	ctx := t.Context()
	reported := make(chan error, 1)
	metrics.SetErrorHandler(func(err error) {
		m.Counter("callback.errors").Add(ctx, 1)
		reported <- err
	})
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	r := m.ObservableCounter("pool.waits", func(context.Context, metrics.Observer) error { return want })
	defer r.Unregister()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); !errors.Is(err, want) {
		t.Fatalf("reader error = %v, want %v", err, want)
	}
	select {
	case err := <-reported:
		if !errors.Is(err, want) {
			t.Fatalf("handler error = %v, want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("callback error handler could not register a diagnostic counter")
	}
}

// 单位为 "s" 且没有指定分桶时，使用秒级分桶，而不是 OTel SDK 按毫秒设计的默认值。
func TestSecondsHistogramDefaultBuckets(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))).Meter("test")
	m.Histogram("op.duration", metrics.WithUnit("s")).Record(context.Background(), 0.2)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	h := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[float64])
	if b := h.DataPoints[0].Bounds; len(b) == 0 || b[0] != 0.005 {
		t.Fatalf("bounds = %v", b)
	}
}

func TestInvalidInstrumentNamesReturnUsableNoops(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m := otelmetric.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))).Meter("test")
	var reported []error
	metrics.SetErrorHandler(func(err error) { reported = append(reported, err) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	cb := func(context.Context, metrics.Observer) error {
		t.Error("invalid observable was collected")
		return nil
	}
	ctx := t.Context()
	m.Counter("!counter").Add(ctx, 1)
	m.UpDownCounter("!active").Add(ctx, -1)
	m.Histogram("!duration").Record(ctx, 1)
	m.Gauge("!size").Set(ctx, 1)
	defer m.ObservableCounter("!total", cb).Unregister()
	defer m.ObservableGauge("!depth", cb).Unregister()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &data); err != nil {
		t.Fatal(err)
	}
	for _, scope := range data.ScopeMetrics {
		if len(scope.Metrics) != 0 {
			t.Errorf("invalid instruments exported metrics: %v", scope.Metrics)
		}
	}
	if len(reported) != 6 {
		t.Fatalf("reported %d declaration errors, want 6: %v", len(reported), reported)
	}
	for _, err := range reported {
		if !errors.Is(err, sdkmetric.ErrInstrumentName) {
			t.Errorf("declaration error = %v", err)
		}
	}
}

type rejectCallbacks struct {
	metric.MeterProvider
	err error
}

func (p rejectCallbacks) Meter(scope string, opts ...metric.MeterOption) metric.Meter {
	return rejectingMeter{p.MeterProvider.Meter(scope, opts...), p.err}
}

type rejectingMeter struct {
	metric.Meter
	err error
}

func (m rejectingMeter) RegisterCallback(metric.Callback, ...metric.Observable) (metric.Registration, error) {
	return nil, m.err
}

func TestRejectedRegistrationReportsBackendError(t *testing.T) {
	want := errors.New("callbacks disabled")
	var got []error
	metrics.SetErrorHandler(func(err error) { got = append(got, err) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	m := otelmetric.New(rejectCallbacks{sdkmetric.NewMeterProvider(), want}).Meter("test")
	r := m.ObservableGauge("depth", func(context.Context, metrics.Observer) error { return nil })
	r.Unregister()
	r.Unregister()
	if len(got) != 1 || !errors.Is(got[0], want) {
		t.Fatalf("reported = %v", got)
	}
}

func TestGlobalProviderExportsTypedLabels(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	p := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(p)
	t.Cleanup(func() { otel.SetMeterProvider(old) })
	h := otelmetric.New(nil).Meter("pool").Gauge("connections", metrics.WithLabels("ratio", "ready"))
	h.Set(t.Context(), 3, slog.Float64("ratio", 0.5), slog.Bool("ready", true))
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.ScopeMetrics) != 1 || len(data.ScopeMetrics[0].Metrics) != 1 {
		t.Fatalf("export = %+v", data)
	}
	points := data.ScopeMetrics[0].Metrics[0].Data.(metricdata.Gauge[float64]).DataPoints
	want := attribute.NewSet(attribute.Float64("ratio", 0.5), attribute.Bool("ready", true))
	if len(points) != 1 || points[0].Value != 3 || !points[0].Attributes.Equals(&want) {
		t.Fatalf("points = %+v", points)
	}
}
