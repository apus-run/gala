// Package prommetric 用 Prometheus client_golang 实现 metrics.MeterProvider。
//
// 名称转换规则（与 OTel → Prometheus 的官方转换一致）：
//
//	http.server.request.duration + unit "s"  →  http_server_request_duration_seconds
//	order.repo.calls (Counter)               →  order_repo_calls_total
//	label "http.request.method"              →  http_request_method
//
// Prometheus 的高级功能通过 Option 在 main 里打开，组件代码不用改：
//
//	prommetric.New(reg,
//		prommetric.WithNamespace("shop"),
//		prommetric.WithConstLabels(prometheus.Labels{"env": "prod"}),
//		prommetric.WithTraceIDFunc(tracing.SampledTraceID),          // exemplar
//		prommetric.WithHistogramOpts(func(name string, o *prometheus.HistogramOpts) {
//			o.NativeHistogramBucketFactor = 1.1                      // native histogram
//		}),
//	)
//
// 本包不依赖 tracing。reg 就是你自己的 Registerer，可以继续注册任何原生 Collector。
package prommetric

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/apus-run/gala/components/observe/metrics"
)

type Option func(*Provider)

// WithNamespace 给所有指标名加前缀，例如 "myapp" → myapp_http_server_...。
func WithNamespace(ns string) Option { return func(p *Provider) { p.ns = sanitize(ns) } }

// WithConstLabels 给所有指标加固定 label（例如 service、env）。
func WithConstLabels(l prometheus.Labels) Option {
	labels := maps.Clone(l)
	return func(p *Provider) { p.constLabels = labels }
}

// TraceIDFunc 从 ctx 取出被采样的 trace id。签名只用标准类型，
// 因此 prommetric 不需要 import tracing；tracing.SampledTraceID 正好满足它。
type TraceIDFunc func(ctx context.Context) (traceID string, ok bool)

// WithTraceIDFunc 开启 Counter 和 Histogram 的 trace_id exemplar（默认关闭）。
// 需要 promhttp.HandlerOpts{EnableOpenMetrics: true} 才会输出。
func WithTraceIDFunc(f TraceIDFunc) Option { return func(p *Provider) { p.traceID = f } }

// WithHistogramOpts 在创建每个直方图前修改它的 HistogramOpts。name 是原始的指标名
// （如 "http.server.request.duration"），可以按名字只调整部分指标。
// 典型用途：开启 native histogram、调整分桶、设置 exemplar 数量；
// Name、Namespace 和 Subsystem 由 Provider 统一维护，回调内的修改不会生效。
func WithHistogramOpts(f func(name string, o *prometheus.HistogramOpts)) Option {
	return func(p *Provider) { p.histOpts = f }
}

type Provider struct {
	reg         prometheus.Registerer
	ns          string
	constLabels prometheus.Labels
	traceID     TraceIDFunc
	histOpts    func(string, *prometheus.HistogramOpts)

	mu    sync.Mutex
	cache map[string]entry // 按 Prometheus 指标名去重
}

type entry struct {
	base
	c prometheus.Collector
}

var _ metrics.MeterProvider = (*Provider)(nil)

// New 创建 Provider。reg 为 nil 时使用 prometheus.DefaultRegisterer。
func New(reg prometheus.Registerer, opts ...Option) *Provider {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	p := &Provider{reg: reg, cache: map[string]entry{}}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Registerer 返回底层 Registerer，便于在同一处注册原生 Collector。
func (p *Provider) Registerer() prometheus.Registerer { return p.reg }

// Meter 忽略 scope：Prometheus 没有 scope 概念，同名指标在所有 scope 间共享。
func (p *Provider) Meter(string) metrics.Meter { return meter{p} }

type meter struct{ p *Provider }

var noop = metrics.NoopMeterProvider().Meter("")

func (m meter) Counter(name string, opts ...metrics.Option) metrics.Counter {
	cfg := metrics.NewConfig(opts...)
	keys := sortedLabels(cfg)
	fq := m.p.name(name, cfg.Unit, "_total")
	vec, b, ok := get(m.p, fq, keys, func() *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: fq, Help: help(cfg, name), ConstLabels: m.p.constLabels,
		}, sanitizeAll(keys))
	})
	if !ok {
		return noop.Counter(name)
	}
	return counter{base: b, vec: vec, traceID: m.p.traceID}
}

func (m meter) UpDownCounter(name string, opts ...metrics.Option) metrics.UpDownCounter {
	vec, b, ok := m.gaugeVec(name, opts)
	if !ok {
		return noop.UpDownCounter(name)
	}
	return upDown{gauge{base: b, vec: vec}}
}

func (m meter) Gauge(name string, opts ...metrics.Option) metrics.Gauge {
	vec, b, ok := m.gaugeVec(name, opts)
	if !ok {
		return noop.Gauge(name)
	}
	return gauge{base: b, vec: vec}
}

func (m meter) gaugeVec(name string, opts []metrics.Option) (*prometheus.GaugeVec, base, bool) {
	cfg := metrics.NewConfig(opts...)
	keys := sortedLabels(cfg)
	fq := m.p.name(name, cfg.Unit, "")
	return get(m.p, fq, keys, func() *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: fq, Help: help(cfg, name), ConstLabels: m.p.constLabels,
		}, sanitizeAll(keys))
	})
}

func (m meter) Histogram(name string, opts ...metrics.Option) metrics.Histogram {
	cfg := metrics.NewConfig(opts...)
	keys := sortedLabels(cfg)
	fq := m.p.name(name, cfg.Unit, "")
	o := prometheus.HistogramOpts{
		Name: fq, Help: help(cfg, name), ConstLabels: m.p.constLabels, Buckets: cfg.Buckets,
	}
	if len(o.Buckets) == 0 {
		o.Buckets = slices.Clone(prometheus.DefBuckets)
	}
	if m.p.histOpts != nil {
		custom := o
		custom.ConstLabels = make(prometheus.Labels, len(o.ConstLabels))
		maps.Copy(custom.ConstLabels, o.ConstLabels)
		m.p.histOpts(name, &custom)
		o = custom
		o.Name, o.Namespace, o.Subsystem = fq, "", ""
		o.Buckets = slices.Clone(custom.Buckets)
		o.ConstLabels = maps.Clone(custom.ConstLabels)
	}
	// client_golang 会在首次取子指标时 panic，这里提前检查并降级
	if err := validHistogram(o, keys); err != nil {
		metrics.HandleError(fmt.Errorf("prommetric: %s: %w", fq, err))
		return noop.Histogram(name)
	}
	vec, b, ok := get(m.p, fq, keys, func() *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(o, sanitizeAll(keys))
	})
	if !ok {
		return noop.Histogram(name)
	}
	return histogram{base: b, vec: vec, traceID: m.p.traceID}
}

func validHistogram(o prometheus.HistogramOpts, keys []string) error {
	for i := 1; i < len(o.Buckets); i++ {
		if !(o.Buckets[i] > o.Buckets[i-1]) {
			return fmt.Errorf("buckets must be strictly increasing: %v", o.Buckets)
		}
	}
	if slices.Contains(sanitizeAll(keys), "le") {
		return errors.New(`label "le" is reserved for histograms`)
	}
	if _, ok := o.ConstLabels["le"]; ok {
		return errors.New(`const label "le" is reserved for histograms`)
	}
	return nil
}

// sortedLabels 让本 Provider 创建的向量可按位置取值，也便于比较重复声明。
func sortedLabels(cfg metrics.Config) []string {
	return slices.Sorted(slices.Values(cfg.Labels))
}

func (m meter) ObservableGauge(name string, cb metrics.Callback, opts ...metrics.Option) metrics.Registration {
	return m.observable(name, cb, prometheus.GaugeValue, "", opts)
}

func (m meter) ObservableCounter(name string, cb metrics.Callback, opts ...metrics.Option) metrics.Registration {
	return m.observable(name, cb, prometheus.CounterValue, "_total", opts)
}

func (m meter) observable(name string, cb metrics.Callback, vt prometheus.ValueType, suffix string, opts []metrics.Option) metrics.Registration {
	if cb == nil {
		metrics.HandleError(fmt.Errorf("prommetric: %s: nil callback", name))
		return metrics.NoopRegistration
	}
	cfg := metrics.NewConfig(opts...)
	keys := sortedLabels(cfg)
	fq := m.p.name(name, cfg.Unit, suffix)
	fc, _, ok := get(m.p, fq, keys, func() *funcCollector {
		return &funcCollector{
			name: fq,
			desc: prometheus.NewDesc(fq, help(cfg, name), sanitizeAll(keys), m.p.constLabels),
			vt:   vt, keys: keys, cbs: map[*metrics.Callback]struct{}{},
		}
	})
	if !ok {
		return metrics.NoopRegistration
	}
	if fc.vt != vt {
		metrics.HandleError(fmt.Errorf("prommetric: %s already registered as a different observable type", fq))
		return metrics.NoopRegistration
	}
	return fc.add(cb)
}

// get 注册或取出同名 collector，并检查类型和 label 与之前的声明一致。
// 不一致时交给 HandleError 并返回 false（调用方退化为 noop），绝不 panic。
func get[T prometheus.Collector](p *Provider, fq string, keys []string, build func() T) (T, base, bool) {
	var zero T
	e, err := register(p, fq, keys, build)
	if err != nil {
		metrics.HandleError(err)
		return zero, base{}, false
	}
	t, ok := e.c.(T)
	if !ok {
		metrics.HandleError(fmt.Errorf("prommetric: %s already registered as %T", fq, e.c))
	}
	return t, e.base, ok
}

func register[T prometheus.Collector](p *Provider, fq string, keys []string, build func() T) (entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, cached := p.cache[fq]
	// 原生向量允许用另一套原始键声明同一组 Prometheus 标签，由 Registry 核对描述符。
	if !cached || (e.externalKeys != nil && !slices.Equal(e.keys, keys)) {
		e = entry{base: base{name: fq, keys: keys}, c: build()}
		_, hist := e.c.(*prometheus.HistogramVec)
		if err := p.suffixConflict(fq, hist); err != nil {
			return entry{}, err
		}
		if err := p.reg.Register(e.c); err != nil {
			var are prometheus.AlreadyRegisteredError
			if !errors.As(err, &are) {
				return entry{}, fmt.Errorf("prommetric: register %s: %w", fq, err)
			}
			e.c = are.ExistingCollector
			e.externalKeys = sanitizeAll(keys)
			if fc, ok := e.c.(*funcCollector); ok {
				e.keys = fc.keys
			}
		}
		p.cache[fq] = e
	}
	if !slices.Equal(e.keys, keys) {
		return entry{}, fmt.Errorf("prommetric: %s already registered with labels %v, got %v", fq, e.keys, keys)
	}
	return e, nil
}

// suffixConflict 检查直方图展开后的名字冲突：Histogram("foo") 会输出 foo_count、foo_sum、foo_bucket，
// 再有一个名叫 foo_count 的指标时 Register 不会报错，但之后每次 Gather 都会失败。调用方持有 p.mu。
func (p *Provider) suffixConflict(fq string, hist bool) error {
	suffixes := []string{"_count", "_sum", "_bucket"}
	if hist {
		for _, s := range suffixes {
			if _, ok := p.cache[fq+s]; ok {
				return fmt.Errorf("prommetric: histogram %s conflicts with existing metric %s", fq, fq+s)
			}
		}
	}
	for _, s := range suffixes {
		if base, ok := strings.CutSuffix(fq, s); ok {
			if _, ok := p.cache[base].c.(*prometheus.HistogramVec); ok {
				return fmt.Errorf("prommetric: %s conflicts with histogram %s", fq, base)
			}
		}
	}
	return nil
}

// ---- 同步指标 ----

// base 是各类指标共享的部分：名字、声明的 label、Bind 绑定的 label 值。
type base struct {
	name         string
	keys         []string
	externalKeys []string // 外部向量的声明顺序未知，使用规范化的 Prometheus 标签名查找。
	bound        []string // nil 表示未绑定
	boundSet     []bool   // 记录哪些声明位置已被显式绑定，避免部分绑定提前创建空标签序列。
}

func lookup[T any](vec interface {
	GetMetricWithLabelValues(...string) (T, error)
	GetMetricWith(prometheus.Labels) (T, error)
}, b base, values []string) (T, error) {
	if len(b.externalKeys) == 0 {
		return vec.GetMetricWithLabelValues(values...)
	}
	labels := make(prometheus.Labels, len(values))
	for i, key := range b.externalKeys {
		labels[key] = values[i]
	}
	return vec.GetMetricWith(labels)
}

// values 按声明顺序取 label 值：先用绑定值，再用调用时的属性覆盖；缺失的填空串，未声明的忽略。
func (b base) values(attrs []slog.Attr) []string {
	vals := make([]string, len(b.keys))
	copy(vals, b.bound)
	for _, a := range attrs {
		if i := slices.Index(b.keys, a.Key); i >= 0 {
			vals[i] = a.Value.Resolve().String()
		}
	}
	return vals
}

// bind 合并新绑定的属性，并报告是否已覆盖全部声明的 label。
func (b base) bind(attrs []slog.Attr) (base, bool) {
	vals := make([]string, len(b.keys))
	copy(vals, b.bound)
	set := make([]bool, len(b.keys))
	copy(set, b.boundSet)
	for _, a := range attrs {
		if i := slices.Index(b.keys, a.Key); i >= 0 {
			vals[i] = a.Value.Resolve().String()
			set[i] = true
		}
	}
	b.bound = vals
	b.boundSet = set
	return b, !slices.Contains(set, false)
}

func (b base) fail(err error) {
	metrics.HandleError(fmt.Errorf("prommetric: %s: %w", b.name, err))
}

type counter struct {
	base
	vec     *prometheus.CounterVec
	child   prometheus.Counter // Bind 后预先取好的子指标
	traceID TraceIDFunc
}

func (c counter) Add(ctx context.Context, v float64, a ...slog.Attr) {
	if v < 0 { // Prometheus 的 Counter.Add 遇到负数会 panic
		c.fail(fmt.Errorf("negative increment %v", v))
		return
	}
	m := c.child
	if m == nil || len(a) > 0 {
		var err error
		if m, err = lookup(c.vec, c.base, c.values(a)); err != nil {
			c.fail(err)
			return
		}
	}
	if c.traceID != nil {
		if id, ok := c.traceID(ctx); ok {
			if ea, ok := m.(prometheus.ExemplarAdder); ok {
				ea.AddWithExemplar(v, prometheus.Labels{"trace_id": id})
				return
			}
		}
	}
	m.Add(v)
}

func (c counter) Bind(a ...slog.Attr) metrics.Counter {
	var full bool
	c.base, full = c.bind(a)
	c.child = nil
	if !full {
		return c
	}
	child, err := lookup(c.vec, c.base, c.bound)
	if err != nil {
		c.fail(err)
		return noop.Counter(c.name)
	}
	c.child = child
	return c
}

type gauge struct {
	base
	vec   *prometheus.GaugeVec
	child prometheus.Gauge
}

func (g gauge) metric(a []slog.Attr) (prometheus.Gauge, bool) {
	if g.child != nil && len(a) == 0 {
		return g.child, true
	}
	m, err := lookup(g.vec, g.base, g.values(a))
	if err != nil {
		g.fail(err)
		return nil, false
	}
	return m, true
}

func (g gauge) Set(_ context.Context, v float64, a ...slog.Attr) {
	if m, ok := g.metric(a); ok {
		m.Set(v)
	}
}

func (g gauge) bindGauge(a []slog.Attr) (gauge, bool) {
	var full bool
	g.base, full = g.bind(a)
	g.child = nil
	if !full {
		return g, true
	}
	child, err := lookup(g.vec, g.base, g.bound)
	if err != nil {
		g.fail(err)
		return g, false
	}
	g.child = child
	return g, true
}

func (g gauge) Bind(a ...slog.Attr) metrics.Gauge {
	if b, ok := g.bindGauge(a); ok {
		return b
	}
	return noop.Gauge(g.name)
}

type upDown struct{ g gauge }

func (u upDown) Add(_ context.Context, v float64, a ...slog.Attr) {
	if m, ok := u.g.metric(a); ok {
		m.Add(v)
	}
}

func (u upDown) Bind(a ...slog.Attr) metrics.UpDownCounter {
	if b, ok := u.g.bindGauge(a); ok {
		return upDown{b}
	}
	return noop.UpDownCounter(u.g.name)
}

type histogram struct {
	base
	vec     *prometheus.HistogramVec
	child   prometheus.Observer
	traceID TraceIDFunc
}

func (h histogram) Record(ctx context.Context, v float64, a ...slog.Attr) {
	o := h.child
	if o == nil || len(a) > 0 {
		var err error
		if o, err = lookup(h.vec, h.base, h.values(a)); err != nil {
			h.fail(err)
			return
		}
	}
	if h.traceID != nil {
		// 把采样到的 trace_id 作为 exemplar：在 Grafana 里可以从指标直接跳到对应 trace。
		if id, ok := h.traceID(ctx); ok {
			if eo, ok := o.(prometheus.ExemplarObserver); ok {
				eo.ObserveWithExemplar(v, prometheus.Labels{"trace_id": id})
				return
			}
		}
	}
	o.Observe(v)
}

func (h histogram) Bind(a ...slog.Attr) metrics.Histogram {
	var full bool
	h.base, full = h.bind(a)
	h.child = nil
	if !full {
		return h
	}
	child, err := lookup(h.vec, h.base, h.bound)
	if err != nil {
		h.fail(err)
		return noop.Histogram(h.name)
	}
	h.child = child
	return h
}

// ---- 回调指标 ----

// funcCollector 是一个同名回调指标的 Collector。同名的多次注册（例如多个连接池）
// 共享它：Prometheus 不允许两个 Collector 描述同一个指标。
type funcCollector struct {
	name string
	desc *prometheus.Desc
	vt   prometheus.ValueType
	keys []string

	mu  sync.Mutex
	cbs map[*metrics.Callback]struct{}
}

func (f *funcCollector) add(cb metrics.Callback) metrics.Registration {
	key := &cb
	f.mu.Lock()
	f.cbs[key] = struct{}{}
	f.mu.Unlock()
	return metrics.NewRegistration(func() {
		f.mu.Lock()
		delete(f.cbs, key)
		f.mu.Unlock()
	})
}

func (f *funcCollector) Describe(ch chan<- *prometheus.Desc) { ch <- f.desc }

func (f *funcCollector) Collect(ch chan<- prometheus.Metric) {
	f.mu.Lock()
	cbs := slices.Collect(maps.Keys(f.cbs))
	f.mu.Unlock()

	b := base{name: f.name, keys: f.keys}
	seen := map[string]bool{}
	ob := observer(func(v float64, a ...slog.Attr) {
		vals := b.values(a)
		k := strings.Join(vals, "\xff")
		if seen[k] { // 重复的 label 组合会让整次抓取失败，丢弃并报告
			b.fail(fmt.Errorf("duplicate observation for labels %v", vals))
			return
		}
		seen[k] = true
		m, err := prometheus.NewConstMetric(f.desc, f.vt, v, vals...)
		if err != nil {
			b.fail(err)
			return
		}
		ch <- m
	})
	for _, cb := range cbs { // 不持锁调用回调，回调里可以安全地注销自己
		f.mu.Lock()
		_, active := f.cbs[cb]
		f.mu.Unlock()
		if !active {
			continue
		}
		if err := (*cb)(context.Background(), ob); err != nil {
			b.fail(err)
		}
	}
}

type observer func(float64, ...slog.Attr)

func (o observer) Observe(v float64, a ...slog.Attr) { o(v, a...) }

// ---- 名称处理 ----

func sanitizeAll(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = sanitize(k)
	}
	return out
}

func (p *Provider) name(name, unit, suffix string) string {
	n := sanitize(name)
	if u := unitSuffix(unit); u != "" && !strings.HasSuffix(n, "_"+u) {
		n += "_" + u
	}
	if suffix != "" && !strings.HasSuffix(n, suffix) {
		n += suffix
	}
	if p.ns != "" {
		n = p.ns + "_" + n
	}
	return n
}

func unitSuffix(u string) string {
	switch u {
	case "", "1":
		return ""
	case "s":
		return "seconds"
	case "ms":
		return "milliseconds"
	case "us":
		return "microseconds"
	case "ns":
		return "nanoseconds"
	case "By":
		return "bytes"
	case "KiBy":
		return "kibibytes"
	case "MiBy":
		return "mebibytes"
	case "%":
		return "percent"
	}
	if strings.HasPrefix(u, "{") { // "{request}" 这类注解单位不进名字
		return ""
	}
	return sanitize(u)
}

// sanitize 把名字转成 Prometheus 合法形式：[a-zA-Z_][a-zA-Z0-9_]*，并合并连续的下划线。
func sanitize(s string) string {
	b := make([]byte, 0, len(s)+1)
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
		if !ok {
			c = '_'
		}
		if c == '_' && len(b) > 0 && b[len(b)-1] == '_' {
			continue
		}
		b = append(b, c)
	}
	if len(b) > 0 && '0' <= b[0] && b[0] <= '9' {
		return "_" + string(b)
	}
	return string(b)
}

func help(cfg metrics.Config, name string) string {
	if cfg.Description != "" {
		return cfg.Description
	}
	return name
}
