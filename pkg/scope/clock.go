// 测试日期边界时，用 WithClock 将时间源放入 ctx，再传给读取 scope.Now 的组件，
// 例如 pkg/lang/date。子 ctx 和嵌套的工作单元都会继承这个设置。
//
// 需要先冻结再恢复时间时，每个独立测试创建自己的 Clock，将 clock.Now 传给 WithClock。
// StopAt 以 time.Local 表示传入的时刻。测试特定业务时区时，可传入返回该时区时间的函数。
// context 的 deadline 和标准库定时器仍按各自的时间机制运行。

package scope

import (
	"context"
	"sync/atomic"
	"time"
)

// Clock is a controllable time source for tests. Its zero value reads system
// time. A Clock is safe for concurrent use. Pass its Now method to WithClock.
type Clock struct {
	stopped atomic.Pointer[time.Time]
}

// Now returns the time the clock shows: the time it stopped at, or else
// time.Now.
func (c *Clock) Now() time.Time {
	if at := c.stopped.Load(); at != nil {
		return *at
	}

	return time.Now()
}

// StopAt stops the clock at t, until Run. The clock shows t in the local
// zone, as time.Now does, so a day computed from it starts at the same
// midnight whether or not the clock is stopped.
func (c *Clock) StopAt(t time.Time) {
	t = t.Round(0).In(time.Local)
	c.stopped.Store(&t)
}

// Run starts the clock again at the system's time.
func (c *Clock) Run() {
	c.stopped.Store(nil)
}

type clockKey struct{}

// WithClock overrides the time source for ctx and its descendants, including
// nested work units. Use clock.Now to install a controllable Clock.
func WithClock(ctx context.Context, now func() time.Time) context.Context {
	if now == nil {
		panic("scope: nil clock")
	}
	return context.WithValue(ctx, clockKey{}, now)
}

// Now reads the nearest clock installed with WithClock, defaulting to time.Now.
func Now(ctx context.Context) time.Time {
	if now, ok := ctx.Value(clockKey{}).(func() time.Time); ok {
		return now()
	}
	return time.Now()
}
