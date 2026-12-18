package luo

import "net/http"

// HandlerFunc is an optional error-returning HTTP handler. Use Adapt to register
// it with a Group or any net/http router. Existing route methods continue to
// accept standard http.HandlerFunc values.
// HandlerFunc 是可选的返回错误的 HTTP 处理器。经 Adapt 注册到 Group 或任意
// net/http 路由器；现有路由方法继续接受标准 http.HandlerFunc。
type HandlerFunc func(http.ResponseWriter, *http.Request) error

// ErrorHandler handles a returned error. It owns logging, status mapping and
// response formatting; luo does not depend on a particular error type or codec.
// ErrorHandler 处理返回的错误，负责日志、状态码映射与响应格式化；
// luo 不依赖特定的错误类型或编解码器。
type ErrorHandler func(http.ResponseWriter, *http.Request, error)

// Adapt converts an error-returning handler to a standard http.HandlerFunc.
// Both arguments must be non-nil. The handler receives a tracking writer that
// supports Flush, FlushError, Hijack, ReadFrom, and http.ResponseController Unwrap.
// If handler returns an error after the response has already started, onError
// is called with a discarding ResponseWriter so it can log the error without
// corrupting the response.
// Adapt 把返回错误的处理器转换为标准 http.HandlerFunc。两个参数都必须非 nil。
// handler 收到用于跟踪响应状态的 writer，支持 Flush、FlushError、Hijack、ReadFrom
// 与 http.ResponseController Unwrap。
// 若处理器在响应已开始后返回错误，仍会调用 onError（便于记录日志），但传入的
// ResponseWriter 会静默丢弃写入，避免破坏已发出的响应。
func Adapt(handler HandlerFunc, onError ErrorHandler) http.HandlerFunc {
	if handler == nil || onError == nil {
		panic("luo: Adapt requires a handler and an error handler")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		tw, ok := w.(*responseTracker)
		if !ok {
			tw = &responseTracker{ResponseWriter: w}
		}
		if err := handler(tw, r); err != nil {
			if tw.started {
				onError(&discardWriter{header: make(http.Header)}, r, err)
				return
			}
			onError(w, r, err)
		}
	}
}
