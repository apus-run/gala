// Package scope lets components share temporary state during one request or job attempt.
// Gala 的 components 和 pkg 通过同一个 context 共享本次处理的状态。
// Gala 服务自身的启动、停止和注册由服务生命周期管理。
//
// 每个 HTTP 请求、每次消息投递（包括重投）或任务尝试，都在入口用 [New] 创建工作单元。
// 入口还要提供应用能力时，改用 [With] 即可，它同时创建新的工作单元。
// 将返回的 ctx 传给下游。同一请求中再次调用 New 或 With 会让后续调用使用空缓存。
//
// 组件用 [Get] 取得必需的应用接口，能力缺失时 panic 会带上调用函数名。
// 用 [Find] 探测可选能力。[Logger] 优先使用应用的日志器，缺少 Logger 方法或方法返回 nil 时使用标准库默认日志器。
//
// 临时键值用 [Store] 和 [Load]，组件私有状态用 [Local]。
// 需要多个调用共享一次查询结果时用 [Once] 或 [OnceFor]。
// 测试中用 [WithClock] 设置 [Now] 读取的时间。
package scope

import (
	"context"
	"log/slog"
)

type key struct{}

// With starts a fresh work unit and attaches app for its components to use.
func With(ctx context.Context, app any) context.Context {
	return New(context.WithValue(ctx, key{}, app))
}

// Get returns the application as T. If the application is absent or does not
// implement T, it panics and names the calling function.
func Get[T any](ctx context.Context, function string) T {
	app, ok := Find[T](ctx)
	if !ok {
		panic("scope: " + function + " requires an application implementing the requested interface, pass its context from scope.With")
	}
	return app
}

// Find returns the application as T when it implements the requested interface.
func Find[T any](ctx context.Context) (T, bool) {
	app, ok := ctx.Value(key{}).(T)
	return app, ok
}

// Logger returns the application's non-nil logger, falling back to slog.Default
// when the application has no Logger method or the method returns nil.
func Logger(ctx context.Context) *slog.Logger {
	if app, ok := Find[interface{ Logger() *slog.Logger }](ctx); ok {
		if logger := app.Logger(); logger != nil {
			return logger
		}
	}
	return slog.Default()
}
