package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/apus-run/gala/components/observe/metrics"
)

var earlyCounter = metrics.GetMeter("test").Counter("early.calls", metrics.WithLabels("k"))

func TestRecorderUnregisterSkipsRemainingCallbacks(t *testing.T) {
	rec := newMetricRecorder()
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

	rec := newMetricRecorder()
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

	rec2 := newMetricRecorder()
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
	a, b := newMetricRecorder(), newMetricRecorder()
	metrics.SetMeterProvider(a)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	h := metrics.GetMeter("orders").Histogram("latency", labels, buckets)
	attrs := []metrics.Attr{slog.String("route", "/orders"), slog.String("method", "GET")}
	h.Record(t.Context(), 1, attrs...)
	keys[0], bounds[0] = "method", 2
	metrics.SetMeterProvider(b)
	h.Record(t.Context(), 1, attrs...)
	for _, rec := range []*metricRecorder{a, b} {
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
	rec := newMetricRecorder()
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
	rec := newMetricRecorder()
	runMetricContract(t, rec, func() {
		for _, name := range []string{"conf.obs.gauge", "conf.obs.counter", "conf.concurrent.obs"} {
			rec.Points(name)
		}
	})
}

func TestCollectionRecordsColdInstrumentsInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := newMetricRecorder()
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
	runMetricContract(t, metrics.NoopMeterProvider(), nil)
}

func TestGlobalConformance(t *testing.T) {
	rec := newMetricRecorder()
	metrics.SetMeterProvider(rec)
	t.Cleanup(func() { metrics.SetMeterProvider(nil) })
	runMetricContract(t, metrics.GlobalMeterProvider(), func() { rec.Points("conf.obs.gauge") })
}

func TestBind(t *testing.T) {
	ctx := context.Background()
	rec := newMetricRecorder()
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

	rec := newMetricRecorder()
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
	a, b := newMetricRecorder(), newMetricRecorder()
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
	rec := newMetricRecorder()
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

	rec1, rec2 := newMetricRecorder(), newMetricRecorder()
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

	rec := newMetricRecorder()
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

// runMetricContract checks the behavior required of a metrics backend.
func runMetricContract(t *testing.T, mp metrics.MeterProvider, collect func()) {
	t.Helper()
	var mu sync.Mutex
	var errs []error
	metrics.SetErrorHandler(func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	if collect == nil {
		collect = func() {}
	}

	m := mp.Meter("github.com/apus-run/gala/components/observe/metrics/contract")
	ctx := context.Background()
	lbl := metrics.WithLabels("a", "b")
	a, b, undeclared := slog.String("a", "1"), slog.Int("b", 2), slog.String("zzz", "x")

	t.Run("AllInstruments", func(t *testing.T) {
		m.Counter("conf.counter", lbl, metrics.WithUnit("{call}")).Add(ctx, 1, a, b)
		m.UpDownCounter("conf.updown", lbl).Add(ctx, -1, a)
		m.Histogram("conf.histogram", lbl, metrics.WithUnit("s"), metrics.WithBuckets(0.1, 1)).Record(ctx, 0.5, b, a)
		m.Gauge("conf.gauge", lbl, metrics.WithUnit("By")).Set(ctx, 3, a, b)
		collect()
	})

	t.Run("LabelEdgeCases", func(t *testing.T) {
		c := m.Counter("conf.labels", lbl)
		c.Add(ctx, 1)                                           // 缺少全部 label
		c.Add(ctx, 1, a)                                        // 缺少部分 label
		c.Add(ctx, 1, a, b, undeclared)                         // 多出未声明的 label
		c.Add(ctx, 1, slog.Any("a", []int{1}), slog.Group("b")) // 非字符串值
		m.Counter("conf.nolabels").Add(ctx, 1, a)
		collect()
	})

	t.Run("RedeclarationAndConflicts", func(t *testing.T) {
		m.Counter("conf.same", lbl).Add(ctx, 1, a)
		m.Counter("conf.same", lbl).Add(ctx, 1, a)                                         // 同名同定义：应拿到同一个指标
		m.Counter("conf.same", metrics.WithLabels("c")).Add(ctx, 1, slog.String("c", "x")) // label 不同
		m.Histogram("conf.same").Record(ctx, 1)                                            // 类型不同
		m.Counter("conf.negative").Add(ctx, -1)                                            // Counter 不能减少
		m.Counter("9bad name-with.chars/ü").Add(ctx, 1)                                    // 需要清洗的名字
		m.Counter("conf.order", metrics.WithLabels("b", "a")).Add(ctx, 1, a, b)            // 同样的 label，换个顺序声明
		m.Histogram("conf.badbuckets", metrics.WithBuckets(1, 0.5)).Record(ctx, 1)
		m.Histogram("conf.reserved", metrics.WithLabels("le")).Record(ctx, 1, slog.String("le", "x"))
		m.Histogram("conf.hist").Record(ctx, 1)
		m.Gauge("conf.hist.count").Set(ctx, 1) // 与直方图展开后的名字冲突
		collect()
	})

	t.Run("Bind", func(t *testing.T) {
		metrics.Bind(m.Counter("conf.bind.counter", lbl), a).Add(ctx, 1, b)
		metrics.Bind(m.UpDownCounter("conf.bind.updown", lbl), a, b).Add(ctx, 1)
		metrics.Bind(m.Histogram("conf.bind.histogram", lbl), a, undeclared).Record(ctx, 1)
		metrics.Bind(m.Gauge("conf.bind.gauge", lbl), b).Set(ctx, 1, a)
		collect()
	})

	t.Run("Observable", func(t *testing.T) {
		g := m.ObservableGauge("conf.obs.gauge", func(_ context.Context, o metrics.Observer) error {
			o.Observe(1, a, b)
			o.Observe(2, slog.String("a", "other"), undeclared)
			return nil
		}, lbl)
		c := m.ObservableCounter("conf.obs.counter", func(_ context.Context, o metrics.Observer) error {
			o.Observe(10)
			return errors.New("callback failure is reported, not panicked")
		}, lbl)
		g2 := m.ObservableGauge("conf.obs.gauge", func(_ context.Context, o metrics.Observer) error {
			o.Observe(3, slog.String("a", "second-registration"))
			return nil
		}, lbl) // 同名第二个回调（例如两个连接池）
		m.ObservableGauge("conf.obs.nil", nil).Unregister()
		collect()
		g.Unregister()
		g.Unregister()
		c.Unregister()
		collect()
		g2.Unregister()
		collect()
	})

	t.Run("Concurrent", func(t *testing.T) {
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := m.Counter("conf.concurrent", lbl)
				h := metrics.Bind(m.Histogram("conf.concurrent.h", lbl), a)
				for range 100 {
					c.Add(ctx, 1, a, b)
					h.Record(ctx, 1, b)
				}
				r := m.ObservableGauge("conf.concurrent.obs", func(_ context.Context, o metrics.Observer) error {
					o.Observe(1, a)
					return nil
				}, lbl)
				collect()
				r.Unregister()
			}()
		}
		wg.Wait()
	})

	mu.Lock()
	defer mu.Unlock()
	for _, err := range errs {
		t.Logf("reported via HandleError (expected for conflicts): %v", err)
	}
}

// Point 是一次指标记录。
type Point struct {
	Scope string
	Name  string
	Type  string // counter / updown / histogram / gauge / observable_gauge / observable_counter
	Value float64
	Attrs map[string]string
}

// metricRecorder 实现 metrics.MeterProvider。
type metricRecorder struct {
	mu          sync.Mutex
	points      []Point
	observables map[*observable]struct{}
}

var _ metrics.MeterProvider = (*metricRecorder)(nil)

func newMetricRecorder() *metricRecorder {
	return &metricRecorder{observables: map[*observable]struct{}{}}
}

// Points 返回某个指标的所有记录。回调指标会在此时调用回调（模拟一次采集）。
func (r *metricRecorder) Points(name string) []Point {
	r.mu.Lock()
	var out []Point
	for _, p := range r.points {
		if p.Name == name {
			p.Attrs = maps.Clone(p.Attrs)
			out = append(out, p)
		}
	}
	var obs []*observable
	for o := range r.observables {
		if o.name == name {
			obs = append(obs, o)
		}
	}
	r.mu.Unlock()

	for _, o := range obs { // 不持锁调用回调，回调里可以安全地使用 metricRecorder
		r.mu.Lock()
		_, active := r.observables[o]
		r.mu.Unlock()
		if active {
			o.collect(&out)
		}
	}
	return out
}

// Sum 返回某个指标所有记录值之和，可按属性过滤（格式 "key=value"）。
func (r *metricRecorder) Sum(name string, filters ...string) float64 {
	var sum float64
next:
	for _, p := range r.Points(name) {
		for _, f := range filters {
			k, v, _ := strings.Cut(f, "=")
			if p.Attrs[k] != v {
				continue next
			}
		}
		sum += p.Value
	}
	return sum
}

// Reset 清空同步指标的记录（回调注册保留）。
func (r *metricRecorder) Reset() {
	r.mu.Lock()
	r.points = nil
	r.mu.Unlock()
}

func (r *metricRecorder) Meter(scope string) metrics.Meter { return meter{r, scope} }

type meter struct {
	r     *metricRecorder
	scope string
}

type inst struct {
	r                *metricRecorder
	scope, name, typ string
	cfg              metrics.Config
}

func (m meter) inst(name, typ string, opts []metrics.Option) inst {
	return inst{m.r, m.scope, name, typ, metrics.NewConfig(opts...)}
}

func (m meter) Counter(n string, o ...metrics.Option) metrics.Counter { return m.inst(n, "counter", o) }
func (m meter) UpDownCounter(n string, o ...metrics.Option) metrics.UpDownCounter {
	return m.inst(n, "updown", o)
}
func (m meter) Histogram(n string, o ...metrics.Option) metrics.Histogram {
	return m.inst(n, "histogram", o)
}
func (m meter) Gauge(n string, o ...metrics.Option) metrics.Gauge { return m.inst(n, "gauge", o) }

func (m meter) ObservableGauge(n string, cb metrics.Callback, o ...metrics.Option) metrics.Registration {
	return m.observe(n, "observable_gauge", cb, o)
}
func (m meter) ObservableCounter(n string, cb metrics.Callback, o ...metrics.Option) metrics.Registration {
	return m.observe(n, "observable_counter", cb, o)
}

func (m meter) observe(name, typ string, cb metrics.Callback, opts []metrics.Option) metrics.Registration {
	if cb == nil {
		metrics.HandleError(fmt.Errorf("metrics recorder: %s: nil callback", name))
		return metrics.NoopRegistration
	}
	o := &observable{inst: m.inst(name, typ, opts), cb: cb}
	m.r.mu.Lock()
	m.r.observables[o] = struct{}{}
	m.r.mu.Unlock()
	return metrics.NewRegistration(func() {
		m.r.mu.Lock()
		delete(m.r.observables, o)
		m.r.mu.Unlock()
	})
}

func (i inst) point(v float64, attrs []slog.Attr) Point {
	p := Point{Scope: i.scope, Name: i.name, Type: i.typ, Value: v, Attrs: map[string]string{}}
	for _, a := range i.cfg.Allowed(attrs) { // 与真实适配器一致：只保留声明过的 label
		p.Attrs[a.Key] = a.Value.Resolve().String()
	}
	return p
}

func (i inst) record(v float64, attrs []slog.Attr) {
	p := i.point(v, attrs)
	i.r.mu.Lock()
	i.r.points = append(i.r.points, p)
	i.r.mu.Unlock()
}

func (i inst) Add(_ context.Context, v float64, a ...slog.Attr) {
	if i.typ == "counter" && v < 0 {
		metrics.HandleError(fmt.Errorf("metrics recorder: %s: negative increment %v", i.name, v))
		return
	}
	i.record(v, a)
}
func (i inst) Record(_ context.Context, v float64, a ...slog.Attr) { i.record(v, a) }
func (i inst) Set(_ context.Context, v float64, a ...slog.Attr)    { i.record(v, a) }

type observable struct {
	inst
	cb metrics.Callback
}

func (o *observable) collect(out *[]Point) {
	err := o.cb(context.Background(), observerFunc(func(v float64, a ...slog.Attr) {
		*out = append(*out, o.point(v, a))
	}))
	metrics.HandleError(err)
}

type observerFunc func(float64, ...slog.Attr)

func (f observerFunc) Observe(v float64, a ...slog.Attr) { f(v, a...) }
