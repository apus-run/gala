// Package sse provides a production-ready Server-Sent Events middleware for Gin
// backed by components/sse | sse 基于 components/sse 为 Gin 提供生产级 SSE 中间件.
//
// # Notes | 说明
//
// Mount this middleware only on routes or route groups that stream events. It
// opens an *sse.Writer via components/sse, attaches it to the request context
// (read downstream with FromContext), applies a per-write timeout, and
// optionally manages heartbeats, connection limits, max stream duration,
// initial retry hints, and graceful shutdown cancellation.
// 仅在需要事件流的路由或路由组挂载本中间件。它通过 components/sse 开启
// *sse.Writer 并注入请求 context（下游通过 FromContext 读取），配置单次写超时，
// 并按需管理心跳、并发连接上限、最长连接时长、初始重连提示与优雅停机取消。
//
// Do not place buffering or compressing middlewares (such as gzip) ahead of
// this middleware: sse.NewWriter requires flushing and will abort with 500
// before entering the handler.
// 请勿在本中间件之前挂载缓冲或压缩中间件（如 gzip）：sse.NewWriter 需要 Flush
// 能力，不支持时会在进入 handler 前以 500 中止。
//
// # Example | 示例
//
//	mw := ssemw.NewBuilder().
//		SetWriteTimeout(10 * time.Second).
//		SetHeartbeat(15*time.Second, "keepalive").
//		SetMaxConnections(1000).
//		SetMaxDuration(30 * time.Minute).
//		SetShutdownContext(appCtx).
//		SetRetry(3 * time.Second).
//		Build()
//
//	r.GET("/events", mw, func(c *gin.Context) {
//		sw, ok := ssemw.FromContext(c.Request.Context())
//		if !ok {
//			return
//		}
//		_ = sw.Send(sse.Event{Data: []byte("hello")})
//	})
package sse

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/components/sse"
	"github.com/apus-run/gala/pkg/ctxkey"
)

const (
	defaultWriteTimeout     = 10 * time.Second
	defaultHeartbeatComment = "keepalive"
)

// WriterKey stores the request's *sse.Writer in a context.
// WriterKey 在 context 中存取本次请求的 *sse.Writer。
var WriterKey = ctxkey.NewContextKey[*sse.Writer]()

// FromContext returns the *sse.Writer attached to ctx by this middleware.
// FromContext 返回本中间件注入到 ctx 中的 *sse.Writer。
func FromContext(ctx context.Context) (*sse.Writer, bool) {
	if ctx == nil {
		return nil, false
	}
	w, ok := WriterKey.FromContext(ctx)
	return w, ok && w != nil
}

// Builder assembles the SSE middleware. Configure it before Build; setters and
// Build are not safe to call concurrently.
// Builder 组装 SSE 中间件。需在 Build 前完成配置；setter 与 Build 不能并发调用。
type Builder struct {
	writeTimeout      time.Duration
	heartbeatInterval time.Duration
	heartbeatComment  string
	maxDuration       time.Duration
	retry             time.Duration
	maxConnections    int64
	shutdownCtx       context.Context
	onError           func(*gin.Context, error)
}

// NewBuilder creates a Builder with a 10-second default per-write timeout.
// NewBuilder 创建 Builder，默认单次写超时为 10 秒。
func NewBuilder() *Builder {
	return &Builder{
		writeTimeout:     defaultWriteTimeout,
		heartbeatComment: defaultHeartbeatComment,
	}
}

// SetWriteTimeout bounds each Send or Comment write. Zero disables the bound.
// SetWriteTimeout 限制每次 Send 或 Comment 的写入超时；0 表示不限制。
func (b *Builder) SetWriteTimeout(d time.Duration) *Builder {
	if d < 0 {
		d = 0
	}
	b.writeTimeout = d
	return b
}

// SetHeartbeat enables periodic comment frames so idle proxies do not drop the
// connection. A non-positive interval disables heartbeats; an empty comment
// defaults to "keepalive". When a heartbeat write fails the request context is
// canceled immediately so downstream handlers can exit.
// SetHeartbeat 开启定时注释帧心跳，避免空闲代理断开连接。interval <= 0 关闭心跳；
// comment 为空时默认使用 "keepalive"。心跳写入失败时会立即取消请求 context，
// 通知下游 handler 尽快退出。
func (b *Builder) SetHeartbeat(interval time.Duration, comment string) *Builder {
	if interval <= 0 {
		b.heartbeatInterval = 0
		return b
	}
	b.heartbeatInterval = interval
	if comment == "" {
		comment = defaultHeartbeatComment
	}
	b.heartbeatComment = comment
	return b
}

// SetMaxDuration caps the lifetime of a single SSE stream via context timeout.
// Zero means unlimited.
// SetMaxDuration 通过 context 超时限制单条 SSE 连接的最长存活时间；0 表示不限制。
func (b *Builder) SetMaxDuration(d time.Duration) *Builder {
	if d < 0 {
		d = 0
	}
	b.maxDuration = d
	return b
}

// SetRetry sends an initial retry hint frame (millisecond granularity) right
// after opening the stream. Zero omits it.
// SetRetry 在建连后立即发送初始重连间隔提示帧（毫秒精度）；0 表示不发送。
func (b *Builder) SetRetry(d time.Duration) *Builder {
	if d < 0 {
		d = 0
	}
	b.retry = d
	return b
}

// SetMaxConnections limits the number of concurrent active SSE streams handled
// by the built middleware. Excess requests are rejected with 503 before SSE
// headers are written. Zero means unlimited.
// SetMaxConnections 限制该中间件实例允许的并发活跃 SSE 连接数。超限请求会在写出
// SSE 响应头前直接返回 503；0 表示不限制。
func (b *Builder) SetMaxConnections(n int64) *Builder {
	if n < 0 {
		n = 0
	}
	b.maxConnections = n
	return b
}

// SetShutdownContext binds server shutdown to active streams: once ctx is
// canceled, new requests are rejected with 503 and active streams have their
// request context canceled so http.Server.Shutdown does not hang.
// SetShutdownContext 将服务停机 context 绑定到活跃流：一旦 ctx 被取消，新请求返回
// 503，现有活跃流的请求 context 也会立即取消，避免阻塞 http.Server.Shutdown。
func (b *Builder) SetShutdownContext(ctx context.Context) *Builder {
	b.shutdownCtx = ctx
	return b
}

// SetOnError customizes the response when opening the SSE stream fails (before
// any header is committed). The middleware always aborts the chain afterward.
// SetOnError 自定义建流失败（响应头尚未提交）时的错误响应；回调后中间件仍会中止链。
func (b *Builder) SetOnError(fn func(*gin.Context, error)) *Builder {
	b.onError = fn
	return b
}

// Build returns the Gin middleware handler. Each Build call maintains its own
// active connection counter.
// Build 返回 Gin 中间件处理函数。每次 Build 独立维护活跃连接计数器。
func (b *Builder) Build() gin.HandlerFunc {
	writeTimeout := b.writeTimeout
	hbInterval := b.heartbeatInterval
	hbComment := b.heartbeatComment
	maxDuration := b.maxDuration
	retry := b.retry
	maxConns := b.maxConnections
	shutdownCtx := b.shutdownCtx
	onError := b.onError

	var active atomic.Int64

	return func(c *gin.Context) {
		if shutdownCtx != nil && shutdownCtx.Err() != nil {
			abortUnavailable(c)
			return
		}

		if maxConns > 0 {
			if active.Add(1) > maxConns {
				active.Add(-1)
				abortUnavailable(c)
				return
			}
			defer active.Add(-1)
		}

		origReq := c.Request
		sw, err := sse.NewWriter(c.Writer)
		if err != nil {
			slog.WarnContext(origReq.Context(), "sse: failed to open event stream",
				slog.String("method", origReq.Method),
				slog.String("path", origReq.URL.Path),
				slog.Any("err", err))
			if onError != nil {
				onError(c, err)
				c.Abort()
				return
			}
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"code": http.StatusInternalServerError,
				"msg":  err.Error(),
			})
			return
		}
		sw.WriteTimeout = writeTimeout

		if retry > 0 {
			if err := sw.Send(sse.Event{Retry: retry}); err != nil {
				// Headers are already committed; the client disconnected.
				// 响应头已提交，客户端已断开。
				c.Abort()
				return
			}
		}

		var (
			streamCtx context.Context
			cancel    context.CancelFunc
		)
		if maxDuration > 0 {
			streamCtx, cancel = context.WithTimeout(origReq.Context(), maxDuration)
		} else {
			streamCtx, cancel = context.WithCancel(origReq.Context())
		}
		defer func() {
			cancel()
			c.Request = origReq
		}()

		if shutdownCtx != nil {
			stopShutdown := context.AfterFunc(shutdownCtx, cancel)
			defer stopShutdown()
		}

		streamCtx = WriterKey.NewContext(streamCtx, sw)
		c.Request = origReq.WithContext(streamCtx)

		if hbInterval > 0 {
			hbStop := make(chan struct{})
			hbDone := make(chan struct{})
			go func() {
				defer close(hbDone)
				ticker := time.NewTicker(hbInterval)
				defer ticker.Stop()
				for {
					select {
					case <-hbStop:
						return
					case <-streamCtx.Done():
						return
					case <-ticker.C:
						if err := sw.Comment(hbComment); err != nil {
							cancel()
							return
						}
					}
				}
			}()
			// Stop and wait for the heartbeat goroutine before returning so
			// http.ResponseWriter is never touched after the handler finishes.
			// 返回前必须停止并等待心跳 goroutine 退出，避免 handler 结束后触碰 ResponseWriter。
			defer func() {
				close(hbStop)
				<-hbDone
			}()
		}

		c.Next()
	}
}

func abortUnavailable(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
		"code": http.StatusServiceUnavailable,
		"msg":  http.StatusText(http.StatusServiceUnavailable),
	})
}
