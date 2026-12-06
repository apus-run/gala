package metrics_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/apus-run/gala/components/observe/metrics/metricstest"
)

var earlyCounter = metrics.GetMeter("test").Counter("early.calls", metrics.WithLabels("k"))

func TestRecorderUnregisterSkipsRemainingCallbacks(t *testing.T) {
	rec := metricstest.New()
	m := rec.Meter("test")
	var regs [2]metrics.Registration
	var calls int
	for i := range regs {
		regs[i] = m.ObservableGauge("depth", func(context.Context, metrics.Observer) error {
			calls++
			for _, r := range regs {
				r.Unregister()
			}
			return nil
		})
	}
	rec.Points("depth")
	if calls != 1 {
		t.Fatalf("ran %d callbacks after both registrations were removed", calls)
	}
}

func TestGlobalLateBinding(t *testing.T) {
	ctx := context.Background()
	earlyCounter.Add(ctx, 1) // noop

	rec := metricstest.New()
	metrics.SetMeterProvider(rec)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })

	earlyCounter.Add(ctx, 2, slog.String("k", "v"), slog.String("dropped", "x"))
	if got := rec.Sum("early.calls"); got != 2 {
		t.Fatalf("sum = %v, want 2", got)
	}
	p := rec.Points("early.calls")[0]
	if _, ok := p.Attrs["dropped"]; ok || p.Attrs["k"] != "v" {
		t.Fatalf("undeclared label should be dropped: %v", p.Attrs)
	}

	rec2 := metricstest.New()
	metrics.SetMeterProvider(rec2)
	earlyCounter.Add(ctx, 5)
	if rec2.Sum("early.calls") != 5 || rec.Sum("early.calls") != 2 {
		t.Fatal("instrument did not rebind to new provider")
	}
}

func BenchmarkGlobalCounterNoop(b *testing.B) {
	c := metrics.GetMeter("bench").Counter("c")
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		c.Add(ctx, 1)
	}
}

func TestDeclarationOwnsLabelsAndBuckets(t *testing.T) {
	keys, bounds := []string{"route"}, []float64{0.5, 1}
	labels, buckets := metrics.WithLabels(keys...), metrics.WithBuckets(bounds...)
	a, b := metricstest.New(), metricstest.New()
	metrics.SetMeterProvider(a)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	h := metrics.GetMeter("orders").Histogram("latency", labels, buckets)
	attrs := []metrics.Attr{slog.String("route", "/orders"), slog.String("method", "GET")}
	h.Record(t.Context(), 1, attrs...)
	keys[0], bounds[0] = "method", 2
	metrics.SetMeterProvider(b)
	h.Record(t.Context(), 1, attrs...)
	for _, rec := range []*metricstest.Recorder{a, b} {
		if rec.Sum("latency", "route=/orders") != 1 || rec.Sum("latency", "method=GET") != 0 {
			t.Fatalf("labels changed after declaration: %+v", rec.Points("latency"))
		}
	}
	first := metrics.NewConfig(buckets, metrics.WithDescription("Order lookup latency"))
	if first.Description != "Order lookup latency" {
		t.Fatalf("histogram description = %q", first.Description)
	}
	first.Buckets[0] = 3
	if got := metrics.NewConfig(buckets).Buckets; !slices.Equal(got, []float64{0.5, 1}) {
		t.Fatalf("buckets = %v", got)
	}
}

func TestRecorderRejectsNegativeCounter(t *testing.T) {
	var reported int
	metrics.SetErrorHandler(func(error) { reported++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	rec := metricstest.New()
	m := rec.Meter("test")
	c := m.Counter("calls")
	c.Add(t.Context(), 5)
	c.Add(t.Context(), -2)
	m.UpDownCounter("active").Add(t.Context(), -2)
	if reported != 1 || rec.Sum("calls") != 5 || rec.Sum("active") != -2 {
		t.Fatalf("errors=%d calls=%v active=%v", reported, rec.Sum("calls"), rec.Sum("active"))
	}
}

func TestRecorderConformance(t *testing.T) {
	rec := metricstest.New()
	metricstest.Run(t, rec, func() {
		for _, name := range []string{"conf.obs.gauge", "conf.obs.counter", "conf.concurrent.obs"} {
			rec.Points(name)
		}
	})
}

func TestCollectionRecordsColdInstrumentsInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := metricstest.New()
		metrics.SetMeterProvider(rec)
		t.Cleanup(func() { metrics.SetMeterProvider(nil) })
		metrics.SetMeterProvider(metrics.GlobalMeterProvider())
		m := metrics.GetMeter("pool")
		active, size := m.UpDownCounter("active"), m.Gauge("size")
		var collected context.Context
		cb := metrics.Callback(func(ctx context.Context, _ metrics.Observer) error {
			collected = ctx
			active.Add(ctx, 1)
			active.Add(ctx, -1)
			size.Set(ctx, 5)
			return nil
		})
		if err := cb.RunDuringCollection(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		active.Add(t.Context(), 3)
		size.Set(t.Context(), 7)
		points := rec.Points("active")
		if len(points) != 3 || points[0].Value != 1 || points[1].Value != -1 || points[2].Value != 3 {
			t.Fatalf("active measurements = %+v", points)
		}
		if got := rec.Points("size"); len(got) != 2 || got[0].Value != 5 || got[1].Value != 7 {
			t.Fatalf("size measurements = %+v", got)
		}
		// 从回调派生并留存的 ctx 在采集结束后可以正常使用新指标。
		c := m.Counter("later")
		c.Add(collected, 4)
		if got := rec.Sum("later"); got != 4 {
			t.Fatalf("synchronous record after collection = %v", got)
		}
	})
}

func TestNoopConformance(t *testing.T) {
	metricstest.Run(t, metrics.NoopMeterProvider(), nil)
}

func TestGlobalConformance(t *testing.T) {
	rec := metricstest.New()
	metrics.SetMeterProvider(rec)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	metricstest.Run(t, metrics.GlobalMeterProvider(), func() { rec.Points("conf.obs.gauge") })
}

func TestBind(t *testing.T) {
	ctx := context.Background()
	rec := metricstest.New()
	m := rec.Meter("s")
	lbl := metrics.WithLabels("cache", "result")

	hit := metrics.Bind(m.Counter("lookups", lbl), slog.String("cache", "users"))
	hit.Add(ctx, 1, slog.String("result", "hit"))
	hit.Add(ctx, 2, slog.String("result", "miss"))
	if rec.Sum("lookups", "cache=users", "result=hit") != 1 || rec.Sum("lookups", "cache=users", "result=miss") != 2 {
		t.Fatalf("bound counter: %+v", rec.Points("lookups"))
	}

	h := metrics.Bind(m.Histogram("lat", metrics.WithLabels("op")), slog.String("op", "get"))
	h.Record(ctx, 0.5)
	g := metrics.Bind(m.Gauge("temp", metrics.WithLabels("room")), slog.String("room", "a"))
	g.Set(ctx, 21)
	u := metrics.Bind(m.UpDownCounter("inflight", metrics.WithLabels("op")), slog.String("op", "get"))
	u.Add(ctx, 1)
	if rec.Sum("lat", "op=get") != 0.5 || rec.Sum("temp", "room=a") != 21 || rec.Sum("inflight", "op=get") != 1 {
		t.Fatal("bound histogram/gauge/updown lost attrs")
	}
}

type businessCounter interface {
	Add(context.Context, float64, ...metrics.Attr)
}

func TestBindReportsUnsupportedCounterInterfaceOnce(t *testing.T) {
	var reported []error
	metrics.SetErrorHandler(func(err error) { reported = append(reported, err) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })

	rec := metricstest.New()
	type counterHandle struct{ metrics.Counter }
	raw := rec.Meter("cache").Counter("lookups", metrics.WithLabels("result"))
	var counter businessCounter = &counterHandle{raw}
	got := metrics.Bind(counter, slog.String("result", "hit"))
	if got != counter {
		t.Fatalf("Bind returned %T instead of the original counter", got)
	}
	if len(reported) != 1 || !strings.Contains(reported[0].Error(), "businessCounter") {
		t.Fatalf("errors at Bind = %v, want one identifying the business interface", reported)
	}
	got.Add(t.Context(), 1)
	got.Add(t.Context(), 2)
	if len(reported) != 1 || rec.Sum("lookups") != 3 || rec.Sum("lookups", "result=hit") != 0 {
		t.Fatalf("errors after Add = %v, measurements = %+v", reported, rec.Points("lookups"))
	}
}

func TestBoundCounterAcrossProviderSwitch(t *testing.T) {
	a, b := metricstest.New(), metricstest.New()
	metrics.SetErrorHandler(func(err error) { t.Errorf("unexpected metric error: %v", err) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	metrics.SetMeterProvider(nil)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	var c businessCounter = metrics.GetMeter("cache").Counter("lookups", metrics.WithLabels("result"))
	attrs := []metrics.Attr{slog.String("result", "hit")}
	var hit businessCounter = metrics.Bind[metrics.Counter](c, attrs...)
	hit.Add(t.Context(), 1) // 在装配第一个 Provider 之前使用。
	metrics.SetMeterProvider(a)
	hit.Add(t.Context(), 1)
	pinned := metrics.Snapshot(hit)
	attrs[0] = slog.String("result", "miss")
	metrics.SetMeterProvider(b)
	pinned.Add(t.Context(), 2)
	hit.Add(t.Context(), 4)
	if a.Sum("lookups", "result=hit") != 3 || b.Sum("lookups", "result=hit") != 4 {
		t.Fatalf("A=%+v B=%+v", a.Points("lookups"), b.Points("lookups"))
	}
}

func TestRecorderObservableLifecycle(t *testing.T) {
	rec := metricstest.New()
	m := rec.Meter("queue")
	depth := 7.0
	reg := m.ObservableGauge("queue.depth", func(_ context.Context, o metrics.Observer) error {
		o.Observe(depth, slog.String("queue", "jobs"))
		return nil
	}, metrics.WithLabels("queue"))
	metrics.Snapshot(m.Counter("calls")).Add(t.Context(), 2)
	if rec.Sum("calls") != 2 || rec.Sum("queue.depth", "queue=jobs") != 7 {
		t.Fatal("initial scrape lost the counter or the observable gauge")
	}
	rec.Reset()
	depth = 9
	if rec.Sum("calls") != 0 || rec.Sum("queue.depth", "queue=jobs") != 9 {
		t.Fatal("Reset should clear stored values and keep the callback live")
	}
	reg.Unregister()
	if len(rec.Points("queue.depth")) != 0 {
		t.Fatal("unregistered callback still collected")
	}
}

func TestGlobalObservableReregisters(t *testing.T) {
	reg := metrics.GetMeter("test").ObservableCounter("jobs.done", func(_ context.Context, o metrics.Observer) error {
		o.Observe(42)
		return nil
	})
	defer reg.Unregister()

	rec1, rec2 := metricstest.New(), metricstest.New()
	metrics.SetMeterProvider(rec1)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	if rec1.Sum("jobs.done") != 42 {
		t.Fatal("not registered on first provider")
	}
	metrics.SetMeterProvider(rec2)
	if rec2.Sum("jobs.done") != 42 || len(rec1.Points("jobs.done")) != 0 {
		t.Fatal("callback should move to the new provider")
	}
	reg.Unregister()
	if len(rec2.Points("jobs.done")) != 0 {
		t.Fatal("unregister did not reach current provider")
	}
}

func BenchmarkBoundFallback(b *testing.B) {
	c := metrics.Bind(metrics.GetMeter("bench").Counter("c", metrics.WithLabels("k")), slog.String("k", "v"))
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		c.Add(ctx, 1)
	}
}

type logValuer string

func (v logValuer) LogValue() slog.Value { return slog.StringValue(string(v)) }

func TestBindNilInterfaceAndNilContext(t *testing.T) {
	var nilCounter metrics.Counter
	if got := metrics.Bind(nilCounter, slog.String("k", "v")); got != nil {
		t.Fatalf("Bind(nil) = %v, want nil", got)
	}

	rec := metricstest.New()
	metrics.SetMeterProvider(rec)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })

	c := metrics.GetMeter("test").Counter("nilctx", metrics.WithLabels("k"))
	var nilCtx context.Context
	c.Add(nilCtx, 1, slog.Any("k", logValuer("resolved")))
	if got := rec.Sum("nilctx", "k=resolved"); got != 1 {
		t.Fatalf("sum = %v, want 1 (points=%+v)", got, rec.Points("nilctx"))
	}
}

func TestWithLabelsDeduplicates(t *testing.T) {
	cfg := metrics.NewConfig(metrics.WithLabels("a", "b", "a"), metrics.WithLabels("b", "c"))
	if want := []string{"a", "b", "c"}; !slices.Equal(cfg.Labels, want) {
		t.Fatalf("Labels = %v, want %v", cfg.Labels, want)
	}
}
