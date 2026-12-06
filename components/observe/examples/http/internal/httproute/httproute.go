// Package httproute 是 tracinghttp 和 metricshttp 共用的小工具。
package httproute

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
)

// Route 返回低基数的路由名，用于 span 名和 http.route 标签。
// custom 非空且返回非空串时优先使用；否则用 Go 1.22+ ServeMux 写在 r 上的 Pattern，
// "GET /orders/{id}" → "/orders/{id}"。都没有时返回 "unmatched"，绝不用原始路径。
//
// 必须在 next.ServeHTTP(w, r) 之后调用，且 r 就是传给 next 的那个请求。
func Route(r *http.Request, custom func(*http.Request) string) string {
	if custom != nil {
		if s := custom(r); s != "" {
			return s
		}
	}
	p := r.Pattern
	if p == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[i+1:]
	}
	if i := strings.IndexByte(p, '/'); i > 0 { // 去掉 host 部分："example.com/x" → "/x"
		p = p[i:]
	}
	return p
}

// Method 把非标准 method 归一成 "_OTHER"（OTel 语义约定），防止攻击者用任意 method 撑爆基数。
func Method(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	}
	return "_OTHER"
}

// Scheme 返回请求的协议（http / https）。
func Scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// IsAbort 报告 panic 值是否是 http.ErrAbortHandler：net/http 约定的"静默中止"，不算错误。
func IsAbort(v any) bool {
	err, ok := v.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}

// StatusRecorder 记录响应状态码和写出的字节数。
//
// 实现了 Flush、Hijack 和 Unwrap：老代码的 w.(http.Flusher) 断言、websocket 的
// Hijack、新代码的 http.NewResponseController 都能透传到底层 ResponseWriter。
type StatusRecorder struct {
	http.ResponseWriter
	Status      int
	Bytes       int64
	wroteHeader bool
}

func NewStatusRecorder(w http.ResponseWriter) *StatusRecorder {
	return &StatusRecorder{ResponseWriter: w, Status: http.StatusOK}
}

func (r *StatusRecorder) WriteHeader(code int) {
	// 101 是协议切换的最终状态，其余 1xx 之后还可以写最终状态码。
	if !r.wroteHeader && (code >= 200 || code == http.StatusSwitchingProtocols) {
		r.Status, r.wroteHeader = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *StatusRecorder) Write(b []byte) (int, error) {
	r.wroteHeader = true
	n, err := r.ResponseWriter.Write(b)
	r.Bytes += int64(n)
	return n, err
}

func (r *StatusRecorder) Flush() {
	_ = r.FlushError()
}

func (r *StatusRecorder) FlushError() error {
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if err == nil {
		r.wroteHeader = true
	}
	return err
}

// StatusOnPanic 返回已经发送的状态码。尚未提交响应时按服务端错误记录。
func (r *StatusRecorder) StatusOnPanic() int {
	if r.wroteHeader {
		return r.Status
	}
	return http.StatusInternalServerError
}

func (r *StatusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(r.ResponseWriter).Hijack()
}

func (r *StatusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
