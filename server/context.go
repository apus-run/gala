package server

import (
	"context"

	"github.com/apus-run/gala/pkg/ctxkey"
)

var requestBaseKey = ctxkey.NewContextKey[context.Context]()

// WithRequestBaseContext supplies the base for incoming requests while a transport runs under lifecycle.
// WithRequestBaseContext 为入站请求指定基础上下文，传输服务的启停仍由 lifecycle 控制。
func WithRequestBaseContext(lifecycle, base context.Context) context.Context {
	return requestBaseKey.NewContext(lifecycle, base)
}

// RequestBaseContext returns the request base set by Gala, or the Start context for a standalone transport.
// RequestBaseContext 返回 Gala 设置的请求基础上下文；独立启动传输服务时，返回传给 Start 的上下文。
func RequestBaseContext(ctx context.Context) context.Context {
	if base, ok := requestBaseKey.FromContext(ctx); ok {
		return base
	}
	return ctx
}
