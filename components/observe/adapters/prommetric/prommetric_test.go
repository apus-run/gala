package prommetric_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/observe/adapters/prommetric"
	"github.com/apus-run/gala/components/observe/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestConcurrentRegistrationAndScrape(t *testing.T) {
	reg := prometheus.NewRegistry()
	provider := prommetric.New(reg)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			m := provider.Meter("workers")
			m.Counter("jobs").Add(t.Context(), 1)
			r := m.ObservableGauge("depth", func(_ context.Context, o metrics.Observer) error { o.Observe(1); return nil })
			defer r.Unregister()
			if _, err := reg.Gather(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	const want = `# HELP jobs_total jobs
# TYPE jobs_total counter
jobs_total 8
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "jobs_total"); err != nil {
		t.Fatal(err)
	}
}

func TestNamesBindAndObservable(t *testing.T) {
	ctx := context.Background()
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg, prommetric.WithNamespace("shop")).Meter("test")

	lookups := m.Counter("cache.lookups", metrics.WithDescription("Cache lookups."),
		metrics.WithUnit("{lookup}"), metrics.WithLabels("cache", "result"))
	hit := metrics.Bind(lookups, slog.String("cache", "users"), slog.String("result", "hit"))
	hit.Add(ctx, 1)
	hit.Add(ctx, 2)
	lookups.Add(ctx, 1, slog.String("cache", "users"), slog.String("result", "miss"))

	for _, pool := range []string{"primary", "replica"} { // 同名回调注册两次，共享一个 Collector
		r := m.ObservableGauge("db.pool.connections", func(_ context.Context, o metrics.Observer) error {
			o.Observe(4, slog.String("pool", pool))
			return nil
		}, metrics.WithDescription("Open connections."), metrics.WithUnit("{connection}"), metrics.WithLabels("pool"))
		defer r.Unregister()
	}

	const want = `
# HELP shop_cache_lookups_total Cache lookups.
# TYPE shop_cache_lookups_total counter
shop_cache_lookups_total{cache="users",result="hit"} 3
shop_cache_lookups_total{cache="users",result="miss"} 1
# HELP shop_db_pool_connections Open connections.
# TYPE shop_db_pool_connections gauge
shop_db_pool_connections{pool="primary"} 4
shop_db_pool_connections{pool="replica"} 4
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"shop_cache_lookups_total", "shop_db_pool_connections"); err != nil {
		t.Fatal(err)
	}
}

func TestHistogramOptsHook(t *testing.T) {
	reg := prometheus.NewRegistry()
	var seen string
	m := prommetric.New(reg, prommetric.WithHistogramOpts(func(name string, o *prometheus.HistogramOpts) {
		seen = name
		o.NativeHistogramBucketFactor = 1.1 // 开启 native histogram
	})).Meter("test")
	m.Histogram("http.server.request.duration", metrics.WithUnit("s")).Record(context.Background(), 0.1)
	if seen != "http.server.request.duration" {
		t.Fatalf("hook saw %q", seen)
	}
}

func TestLabelConflictDoesNotPanic(t *testing.T) {
	var reported int
	metrics.SetErrorHandler(func(error) { reported++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })

	m := prommetric.New(prometheus.NewRegistry()).Meter("test")
	m.Counter("calls", metrics.WithLabels("a")).Add(context.Background(), 1, slog.String("a", "x"))
	m.Counter("calls", metrics.WithLabels("a", "b")).Add(context.Background(), 1) // v3 会在这里 panic
	if reported == 0 {
		t.Fatal("conflict not reported")
	}
}

// 两个 Provider 共用一个 Registry、label 声明顺序不同：值必须落在正确的 label 上。
func TestLabelOrderAcrossProviders(t *testing.T) {
	ctx := context.Background()
	reg := prometheus.NewRegistry()
	m1 := prommetric.New(reg).Meter("a")
	m2 := prommetric.New(reg).Meter("b")
	m1.Counter("jobs", metrics.WithLabels("queue", "result")).Add(ctx, 1,
		slog.String("queue", "mail"), slog.String("result", "ok"))
	m2.Counter("jobs", metrics.WithLabels("result", "queue")).Add(ctx, 1,
		slog.String("queue", "mail"), slog.String("result", "ok"))

	const want = `
# HELP jobs_total jobs
# TYPE jobs_total counter
jobs_total{queue="mail",result="ok"} 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "jobs_total"); err != nil {
		t.Fatal(err)
	}
}

func TestRegistrationErrorHandlerCanRegisterMetric(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg).Meter("test")
	ctx := t.Context()
	m.Gauge("queue", metrics.WithLabels("queue")).Set(ctx, 0)
	metrics.SetErrorHandler(func(error) { m.Counter("telemetry.errors").Add(ctx, 1) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	done := make(chan struct{})
	go func() {
		m.Gauge("queue", metrics.WithLabels("zone")).Set(ctx, 1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("registering a diagnostic counter blocked inside the error handler")
	}
	const want = `# HELP telemetry_errors_total telemetry.errors
# TYPE telemetry_errors_total counter
telemetry_errors_total 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "telemetry_errors_total"); err != nil {
		t.Fatal(err)
	}
}

func TestReuseNativeVectorsByLabelName(t *testing.T) {
	reg := prometheus.NewRegistry()
	keys := []string{"zone", "http_method"} // 原生向量的标签顺序与 Gala 不同。
	reg.MustRegister(
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "calls_total", Help: "calls"}, keys),
		prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "active", Help: "active"}, keys),
		prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "depth", Help: "depth"}, keys),
		prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "latency", Help: "latency"}, keys),
	)
	ctx := t.Context()
	m := prommetric.New(reg).Meter("test")
	labels := metrics.WithLabels("http.method", "zone")
	method, zone := slog.String("http.method", "GET"), slog.String("zone", "west")
	c := m.Counter("calls", labels)
	c.Add(ctx, 1, method, zone)
	metrics.Bind(m.Counter("calls", labels), method, zone).Add(ctx, 1)
	u := m.UpDownCounter("active", labels)
	metrics.Bind(u, method, zone).Add(ctx, 2)
	u.Add(ctx, -1, method, zone)
	g := m.Gauge("depth", labels)
	g.Set(ctx, 1, method, zone)
	metrics.Bind(g, method, zone).Set(ctx, 2)
	h := m.Histogram("latency", labels)
	h.Record(ctx, 1, method, zone)
	metrics.Bind(h, method, zone).Record(ctx, 2)

	families, err := reg.Gather()
	if err != nil || len(families) != 4 {
		t.Fatalf("gathered %d families, err = %v", len(families), err)
	}
	want := map[string]float64{"calls_total": 2, "active": 1, "depth": 2, "latency": 2}
	for _, family := range families {
		points := family.GetMetric()
		if len(points) != 1 {
			t.Errorf("%s: got %d series", family.GetName(), len(points))
			continue
		}
		point := points[0]
		labels := point.GetLabel()
		if len(labels) != 2 || labels[0].GetName() != "http_method" || labels[0].GetValue() != "GET" ||
			labels[1].GetName() != "zone" || labels[1].GetValue() != "west" {
			t.Errorf("%s: labels = %v", family.GetName(), labels)
		}
		var value float64
		switch {
		case point.Counter != nil:
			value = point.Counter.GetValue()
		case point.Histogram != nil:
			value = float64(point.Histogram.GetSampleCount())
		default:
			value = point.GetGauge().GetValue()
		}
		if value != want[family.GetName()] {
			t.Errorf("%s: got %v, want %v", family.GetName(), value, want[family.GetName()])
		}
	}
}

func TestHistogramOwnsBucketStorage(t *testing.T) {
	reg := prometheus.NewRegistry()
	defaultFirst := prometheus.DefBuckets[0]
	t.Cleanup(func() { prometheus.DefBuckets[0] = defaultFirst })
	var customized *prometheus.HistogramOpts
	m := prommetric.New(reg, prommetric.WithHistogramOpts(func(_ string, o *prometheus.HistogramOpts) {
		o.Buckets[0] /= 2
		customized = o
	})).Meter("test")
	custom := m.Histogram("custom")
	customized.Buckets[0] = 2
	custom.Record(t.Context(), 1)
	if got := prometheus.DefBuckets[0]; got != defaultFirst {
		t.Errorf("custom histogram changed default first bucket to %v", got)
	}
	bounds := []float64{0.5, 1}
	h := prommetric.New(reg).Meter("test").Histogram("latency", metrics.WithBuckets(bounds...))
	bounds[0] = 2
	h.Record(t.Context(), 0.25)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		first := f.Metric[0].GetHistogram().Bucket[0].GetUpperBound()
		if f.GetName() == "latency" && first != 0.5 || f.GetName() == "custom" && first != defaultFirst/2 {
			t.Errorf("%s: first bucket = %v", f.GetName(), first)
		}
	}
}

func TestNativeHistogramSurvivesConflictingDeclarations(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "latency", Help: "latency"}, []string{"http_method"}))
	m := prommetric.New(reg).Meter("test")
	var reported int
	metrics.SetErrorHandler(func(error) { reported++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	m.Gauge("latency", metrics.WithLabels("http.method")).Set(t.Context(), 9)
	m.Histogram("latency", metrics.WithLabels("http_method")).Record(t.Context(), 2, slog.String("http_method", "GET"))
	m.Gauge("latency.count").Set(t.Context(), 9)
	m.Histogram("latency.sum").Record(t.Context(), 9)

	w := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if reported != 3 || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "latency_count{http_method=\"GET\"} 1\n") {
		t.Fatalf("reports=%d HTTP %d\n%s", reported, w.Code, w.Body.String())
	}
}

func TestConstLabelsOwnedByProviderAndHistogram(t *testing.T) {
	reg := prometheus.NewRegistry()
	labels := prometheus.Labels{"env": "prod"}
	option := prommetric.WithConstLabels(labels)
	labels["env"] = "changed before New"
	var retained prometheus.Labels
	m := prommetric.New(reg, option, prommetric.WithHistogramOpts(func(_ string, o *prometheus.HistogramOpts) {
		o.ConstLabels["env"] = "histogram"
		retained = o.ConstLabels
	})).Meter("test")
	h := m.Histogram("duration")
	retained["env"] = "changed after hook"
	h.Record(t.Context(), 1)
	m.Gauge("depth").Set(t.Context(), 1)
	families, err := reg.Gather()
	if err != nil || len(families) != 2 {
		t.Fatal(families, err)
	}
	want := map[string]string{"duration": "histogram", "depth": "prod"}
	for _, f := range families {
		if got := f.Metric[0].Label[0].GetValue(); got != want[f.GetName()] {
			t.Errorf("%s env=%q", f.GetName(), got)
		}
	}
}

func TestObservableLabelAliasReportsConflictAcrossProviders(t *testing.T) {
	reg := prometheus.NewRegistry()
	m1, m2 := prommetric.New(reg).Meter("a"), prommetric.New(reg).Meter("b")
	var reported, rejectedCalls int
	metrics.SetErrorHandler(func(error) { reported++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	register := func(m metrics.Meter, key, value string) metrics.Registration {
		return m.ObservableGauge("open", func(_ context.Context, o metrics.Observer) error {
			if key == "http_method" {
				rejectedCalls++
			}
			o.Observe(1, slog.String(key, value))
			return nil
		}, metrics.WithLabels(key))
	}
	defer register(m1, "http.method", "GET").Unregister()
	defer register(m2, "http_method", "PUT").Unregister()
	defer register(m2, "http.method", "POST").Unregister()
	const want = "# HELP open open\n# TYPE open gauge\nopen{http_method=\"GET\"} 1\nopen{http_method=\"POST\"} 1\n"
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "open"); err != nil {
		t.Fatal(err)
	}
	if rejectedCalls != 0 || reported != 1 {
		t.Fatalf("rejected callback ran %d times, reports=%d", rejectedCalls, reported)
	}
}

func TestUnregisterSkipsRemainingScrapeCallbacks(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg).Meter("test")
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
	if _, err := reg.Gather(); err != nil || calls != 1 {
		t.Fatalf("gather=%v, calls=%d", err, calls)
	}
}

func TestInvalidLabelValuesDoNotBreakScrapes(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg).Meter("jobs")
	var reports []error
	metrics.SetErrorHandler(func(e error) { reports = append(reports, e) })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	key := metrics.WithLabels("queue")
	bad, good := slog.String("queue", "\xff"), slog.String("queue", "orders")
	c, u := m.Counter("jobs", key), m.UpDownCounter("active", key)
	h, g := m.Histogram("duration", key), m.Gauge("depth", key)
	ctx := t.Context()
	c.Add(ctx, 1, bad)
	metrics.Bind(c, bad).Add(ctx, 1)
	u.Add(ctx, 1, bad)
	metrics.Bind(u, bad).Add(ctx, 1)
	g.Set(ctx, 1, bad)
	metrics.Bind(g, bad).Set(ctx, 1)
	h.Record(ctx, 1, bad)
	metrics.Bind(h, bad).Record(ctx, 1)
	r := m.ObservableGauge("waiting", func(_ context.Context, o metrics.Observer) error {
		o.Observe(2, bad)
		o.Observe(3, good)
		return nil
	}, key)
	defer r.Unregister()
	c.Add(ctx, 4, good)
	const want = `# HELP jobs_total jobs
# TYPE jobs_total counter
jobs_total{queue="orders"} 4
# HELP waiting waiting
# TYPE waiting gauge
waiting{queue="orders"} 3
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 9 {
		t.Fatalf("invalid label reports = %v", reports)
	}
	for _, err := range reports {
		if !strings.Contains(err.Error(), "UTF-8") {
			t.Fatalf("unexpected label error: %v", err)
		}
	}
}

func TestConflictingFamiliesKeepOriginalSamples(t *testing.T) {
	if prommetric.New(nil).Registerer() != prometheus.DefaultRegisterer {
		t.Fatal("nil registerer did not select the default")
	}
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg).Meter("test")
	var reports int
	metrics.SetErrorHandler(func(error) { reports++ })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	native := prometheus.NewGauge(prometheus.GaugeOpts{Name: "depth", Help: "Native depth"})
	reg.MustRegister(native)
	native.Set(7)
	m.UpDownCounter("depth", metrics.WithDescription("Other help")).Add(t.Context(), 1)
	m.Gauge("load.sum").Set(t.Context(), 2)
	m.Histogram("load").Record(t.Context(), 4)
	reserved := prommetric.New(reg, prommetric.WithConstLabels(prometheus.Labels{"le": "bad"}))
	reserved.Meter("").Histogram("latency").Record(t.Context(), 1)
	r := m.ObservableGauge("items_total", func(_ context.Context, o metrics.Observer) error {
		o.Observe(3)
		return nil
	})
	defer r.Unregister()
	m.ObservableCounter("items", func(context.Context, metrics.Observer) error {
		t.Error("conflicting callback ran")
		return nil
	}).Unregister()
	const want = `# HELP depth Native depth
# TYPE depth gauge
depth 7
# HELP items_total items_total
# TYPE items_total gauge
items_total 3
# HELP load_sum load.sum
# TYPE load_sum gauge
load_sum 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	if reports != 4 {
		t.Errorf("reports = %d, want 4", reports)
	}
}

func TestPrometheusUnitNames(t *testing.T) {
	for _, tc := range []struct{ unit, name string }{
		{"ms", "size_milliseconds"}, {"us", "size_microseconds"}, {"ns", "size_nanoseconds"},
		{"By", "size_bytes"}, {"KiBy", "size_kibibytes"}, {"MiBy", "size_mebibytes"},
		{"%", "size_percent"}, {"items/min", "size_items_min"}, {"{request}", "size"},
	} {
		t.Run(tc.unit, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			prommetric.New(reg).Meter("test").Gauge("size", metrics.WithUnit(tc.unit)).Set(t.Context(), 1)
			f, err := reg.Gather()
			if err != nil || len(f) != 1 || f[0].GetName() != tc.name {
				t.Fatalf("families=%v err=%v, want %s", f, err, tc.name)
			}
		})
	}
}

func TestExemplarsUseSampledTraceID(t *testing.T) {
	type traceKey struct{}
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg, prommetric.WithTraceIDFunc(func(ctx context.Context) (string, bool) {
		v, ok := ctx.Value(traceKey{}).(string)
		return v, ok
	})).Meter("test")
	sampled := context.WithValue(t.Context(), traceKey{}, id)
	c, h := m.Counter("jobs"), m.Histogram("latency", metrics.WithBuckets(1))
	c.Add(sampled, 2)
	h.Record(sampled, 0.5)
	c.Add(t.Context(), 1)
	h.Record(t.Context(), 0.1)
	f, err := reg.Gather()
	if err != nil || len(f) != 2 || len(f[0].GetMetric()) != 1 || len(f[1].GetMetric()) != 1 {
		t.Fatal(f, err)
	}
	counter, hist := f[0].Metric[0].GetCounter(), f[1].Metric[0].GetHistogram()
	if counter.GetValue() != 3 || hist.GetSampleCount() != 2 || len(hist.GetBucket()) == 0 {
		t.Fatalf("counter=%v histogram=%v", counter, hist)
	}
	cExemplar, hExemplar := counter.GetExemplar(), hist.GetBucket()[0].GetExemplar()
	if cExemplar.GetValue() != 2 || hExemplar.GetValue() != 0.5 {
		t.Fatalf("counter exemplar=%v histogram exemplar=%v", cExemplar, hExemplar)
	}
	if len(cExemplar.GetLabel()) != 1 || len(hExemplar.GetLabel()) != 1 {
		t.Fatalf("exemplar labels: counter=%v histogram=%v", cExemplar.GetLabel(), hExemplar.GetLabel())
	}
	for _, label := range slices.Concat(cExemplar.GetLabel(), hExemplar.GetLabel()) {
		if label.GetName() != "trace_id" || label.GetValue() != id {
			t.Errorf("exemplar label = %v, want trace_id=%s", label, id)
		}
	}
}

func TestPartialBindDoesNotCreatePhantomSeries(t *testing.T) {
	ctx := t.Context()
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg).Meter("test")
	labels := metrics.WithLabels("cache", "result", "cache")

	lookups := m.Counter("cache.lookups", labels)
	orders := metrics.Bind(lookups, slog.String("cache", "orders"))
	orders.Add(ctx, 1, slog.String("result", "hit"))
	metrics.Bind(orders, slog.String("result", "miss")).Add(ctx, 2)

	lat := metrics.Bind(m.Histogram("cache.latency", labels, metrics.WithBuckets(1)), slog.String("cache", "orders"))
	lat.Record(ctx, 0.5, slog.String("result", "hit"))

	const want = `# HELP cache_lookups_total cache.lookups
# TYPE cache_lookups_total counter
cache_lookups_total{cache="orders",result="hit"} 1
cache_lookups_total{cache="orders",result="miss"} 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "cache_lookups_total"); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "cache_latency" && len(f.GetMetric()) != 1 {
			t.Fatalf("cache_latency series = %d, want 1", len(f.GetMetric()))
		}
	}
}

func TestHistogramOptsCannotRename(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := prommetric.New(reg, prommetric.WithHistogramOpts(func(_ string, o *prometheus.HistogramOpts) {
		o.Name = "renamed"
		o.Namespace = "other"
		o.Subsystem = "sub"
	})).Meter("test")
	m.Histogram("latency").Record(t.Context(), 0.2)
	families, err := reg.Gather()
	if err != nil || len(families) != 1 || families[0].GetName() != "latency" {
		t.Fatalf("families=%v err=%v, want latency", families, err)
	}
}
