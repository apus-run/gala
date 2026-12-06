// Package metricstest 提供内存中的 MeterProvider（用于组件单测）和后端一致性测试 Run。
//
//	rec := metricstest.New()
//	c := cache.New("users", cache.WithMeterProvider(rec))
//	... 调用 ...
//	rec.Sum("cache.lookups", "result=hit")
package metricstest

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"

	"github.com/apus-run/gala/components/observe/metrics"
)

// Point 是一次指标记录。
type Point struct {
	Scope string
	Name  string
	Type  string // counter / updown / histogram / gauge / observable_gauge / observable_counter
	Value float64
	Attrs map[string]string
}

// Recorder 实现 metrics.MeterProvider。
type Recorder struct {
	mu          sync.Mutex
	points      []Point
	observables map[*observable]struct{}
}

var _ metrics.MeterProvider = (*Recorder)(nil)

func New() *Recorder { return &Recorder{observables: map[*observable]struct{}{}} }

// Points 返回某个指标的所有记录。回调指标会在此时调用回调（模拟一次采集）。
func (r *Recorder) Points(name string) []Point {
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

	for _, o := range obs { // 不持锁调用回调，回调里可以安全地使用 Recorder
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
func (r *Recorder) Sum(name string, filters ...string) float64 {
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
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.points = nil
	r.mu.Unlock()
}

func (r *Recorder) Meter(scope string) metrics.Meter { return meter{r, scope} }

type meter struct {
	r     *Recorder
	scope string
}

type inst struct {
	r                *Recorder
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
		metrics.HandleError(fmt.Errorf("metricstest: %s: nil callback", name))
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
		metrics.HandleError(fmt.Errorf("metricstest: %s: negative increment %v", i.name, v))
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
