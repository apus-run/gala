package cron

import (
	"log"

	"github.com/apus-run/gala/components/task/cron"
	"github.com/apus-run/gala/server/middleware"
)

func defaultErrorHandler(jobID string, err error) {
	log.Printf("cron transport: job %q failed: %v", jobID, err)
}

// ServerOption 配置 Cron 传输服务。
type ServerOption func(*ServerOptions)

// ServerOptions 保存 Cron 传输服务配置。
type ServerOptions struct {
	cron         *cron.Cron
	cronOpts     []cron.Option
	middlewares  []middleware.Middleware
	disableScope bool
	errorHandler func(jobID string, err error)
}

// WithCron 注入已构造的 *cron.Cron 实例（nil 忽略；显式注入时将忽略 WithCronOptions）。
func WithCron(c *cron.Cron) ServerOption {
	return func(o *ServerOptions) {
		if c != nil {
			o.cron = c
		}
	}
}

// WithCronOptions 透传 components/task/cron.Option（如 WithLocation、WithInterval、WithPanicHandler、WithLockerProvider）。
func WithCronOptions(opts ...cron.Option) ServerOption {
	return func(o *ServerOptions) {
		for _, opt := range opts {
			if opt != nil {
				o.cronOpts = append(o.cronOpts, opt)
			}
		}
	}
}

// WithMiddlewares 追加 Server 级中间件（按传入顺序由外向内执行，nil 忽略）。
func WithMiddlewares(mws ...middleware.Middleware) ServerOption {
	return func(o *ServerOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	}
}

// WithDisableScope 控制是否禁用单次任务执行的 scope.New(ctx) 隔离（默认启用）。
func WithDisableScope(disable bool) ServerOption {
	return func(o *ServerOptions) {
		o.disableScope = disable
	}
}

// WithErrorHandler 设置任务返回非 nil error 时的错误回调（nil 忽略）。
func WithErrorHandler(fn func(jobID string, err error)) ServerOption {
	return func(o *ServerOptions) {
		if fn != nil {
			o.errorHandler = fn
		}
	}
}

// JobOption 配置单个定时任务。
type JobOption func(*jobOptions)

type jobOptions struct {
	cronOpts    []cron.JobOption
	middlewares []middleware.Middleware
}

func applyJobOptions(opts ...JobOption) jobOptions {
	var o jobOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// WithCronJobOptions 透传 components/task/cron.JobOption（如 SkipIfRunning）。
func WithCronJobOptions(opts ...cron.JobOption) JobOption {
	return func(o *jobOptions) {
		for _, opt := range opts {
			if opt != nil {
				o.cronOpts = append(o.cronOpts, opt)
			}
		}
	}
}

// WithJobMiddlewares 追加单任务级中间件（位于 Server 级中间件内层，nil 忽略）。
func WithJobMiddlewares(mws ...middleware.Middleware) JobOption {
	return func(o *jobOptions) {
		for _, mw := range mws {
			if mw != nil {
				o.middlewares = append(o.middlewares, mw)
			}
		}
	}
}
