package metricstest

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/apus-run/gala/components/observe/metrics"
)

// Run 是后端一致性测试（思路同标准库的 testing/slogtest）。
// 自己实现 metrics 后端时，用它证明后端在各种边界输入下不会 panic、并发安全：
//
//	func TestConformance(t *testing.T) {
//		reg := prometheus.NewRegistry()
//		metricstest.Run(t, prommetric.New(reg), func() { reg.Gather() })
//	}
//
// collect 触发一次采集/导出（可以为 nil），用于覆盖回调指标和导出路径。
// 后端内部错误应交给 metrics.HandleError 而不是 panic；Run 期间会临时接管错误处理。
func Run(t *testing.T, mp metrics.MeterProvider, collect func()) {
	t.Helper()
	var mu sync.Mutex
	var errs []error
	metrics.SetErrorHandler(func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() })
	t.Cleanup(func() { metrics.SetErrorHandler(nil) })
	if collect == nil {
		collect = func() {}
	}

	m := mp.Meter("github.com/apus-run/gala/components/observe/metrics/metricstest")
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
