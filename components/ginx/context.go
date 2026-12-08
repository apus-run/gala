package ginx

import (
	"context"
	"fmt"
	"math"
	"mime"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/gala/pkg/lang/value"
)

// Context a wrapper of gin.Context | Context 是 gin.Context 的包装。
type Context struct {
	*gin.Context
}

// HandlerFunc defines the handler to wrap gin.Context
// HandlerFunc 定义包装 gin.Context 的处理函数。
type HandlerFunc func(*Context)

// ProxyHandlerFunc represents the reverse proxy handler function
// ProxyHandlerFunc 表示反向代理处理函数。
type ProxyHandlerFunc func(*Context) (*httputil.ReverseProxy, error)

// Method returns the request HTTP method | Method 返回请求的 HTTP 方法.
func (ctx *Context) Method() string {
	return ctx.Request.Method
}

// GetContext returns the request's context | GetContext 返回请求自带的 context.
func (ctx *Context) GetContext() context.Context {
	return ctx.Context.Request.Context()
}

// WithContext replaces the request's context in place | WithContext 替换请求携带的 context.
func (ctx *Context) WithContext(c context.Context) {
	if c == nil || ctx.Request == nil {
		return
	}
	ctx.Request = ctx.Request.WithContext(c)
}

// URLPath returns the matched route path | URLPath 返回匹配的路由路径.
func (ctx *Context) URLPath() string {
	return ctx.FullPath()
}

// StatusCode returns the response status code | StatusCode 返回响应状态码.
func (ctx *Context) StatusCode() int {
	return ctx.Writer.Status()
}

// BytesWritten returns the number of bytes written (0 before any write)
// | BytesWritten 返回已写出的字节数（未写出时返回 0）.
func (ctx *Context) BytesWritten() int64 {
	if n := ctx.Writer.Size(); n > 0 {
		return int64(n)
	}
	return 0
}

// Param returns a route parameter | Param 返回路由参数.
func (ctx *Context) Param(key string) value.AnyValue {
	return value.AnyValue{
		Value: ctx.Context.Param(key),
	}
}

// Query returns a URL query value | Query 返回 URL 查询参数.
func (ctx *Context) Query(key string) value.AnyValue {
	return value.AnyValue{
		Value: ctx.Context.Query(key),
	}
}

// HeaderValue returns a request header as AnyValue without shadowing gin.Context.Header
// | HeaderValue 以 AnyValue 形式读取请求头，不遮蔽 gin.Context.Header.
func (ctx *Context) HeaderValue(key string) value.AnyValue {
	return value.AnyValue{
		Value: ctx.GetHeader(key),
	}
}

// Cookie returns a request cookie value | Cookie 返回请求 Cookie 的值.
func (ctx *Context) Cookie(key string) value.AnyValue {
	val, err := ctx.Context.Cookie(key)
	return value.AnyValue{
		Value: val,
		Error: err,
	}
}

// Pagination parses page and page_size query parameters with default and upper
// bounds, returning 1-based page, clamped pageSize, and SQL offset.
// Pagination 解析 page 和 page_size 查询参数并做默认值与上限约束，返回从 1 开始的
// page、受限后的 pageSize 以及偏移量 offset。
func (ctx *Context) Pagination(defaultSize, maxSize int) (page, pageSize, offset int) {
	if maxSize <= 0 {
		maxSize = 100
	}
	if defaultSize <= 0 {
		defaultSize = 20
	}
	if defaultSize > maxSize {
		defaultSize = maxSize
	}

	page, err := ctx.Query("page").AsInt()
	if err != nil || page < 1 {
		page = 1
	}

	pageSize, err = ctx.Query("page_size").AsInt()
	if err != nil || pageSize < 1 {
		pageSize = defaultSize
	} else if pageSize > maxSize {
		pageSize = maxSize
	}

	// Keep the returned page and its SQL offset consistent even at the int limit.
	if page-1 > math.MaxInt/pageSize {
		page = math.MaxInt/pageSize + 1
	}
	offset = (page - 1) * pageSize
	return page, pageSize, offset
}

// JSON returns JSON response
// e.x. {"code":<code>, "msg":<msg>, "data":<data>, "details":<details>}
// Raw error values in resp.Data are omitted as null.
// JSON 返回 JSON 响应，例如 {"code":<code>, "msg":<msg>, "data":<data>, "details":<details>}；
// resp.Data 中传入的 error 对外输出 null。
func (ctx *Context) JSON(httpStatus int, resp Result) {
	if _, ok := resp.Data.(error); ok {
		resp.Data = nil
	}
	ctx.Context.JSON(httpStatus, resp)
}

// RawJSON writes an arbitrary JSON payload without the Result envelope
// (useful for health checks, OAuth, or third-party webhooks).
// RawJSON 直接写出任意 JSON（不套 Result 信封），适用于健康检查、OAuth 或第三方回调。
func (ctx *Context) RawJSON(httpStatus int, obj any) {
	ctx.Context.JSON(httpStatus, obj)
}

// JSONOK returns JSON response with successful business code and data
// e.x. {"code": 0, "msg":"成功", "data":<data>}
// JSONOK 返回业务成功码与数据的 JSON 响应，例如 {"code": 0, "msg":"成功", "data":<data>}。
func (ctx *Context) JSONOK(msg string, data any) {
	ctx.JSON(http.StatusOK, Result{
		Code: CodeOK,
		Msg:  msg,
		Data: data,
	})
}

// Success writes a JSON response with CodeOK and msg "ok", carrying the first
// data item if present (or null when omitted) | Success 写出 CodeOK、msg 为 "ok"
// 的 JSON 响应，有参数时携带第一个 data，省略时输出 null。
func (ctx *Context) Success(data ...any) {
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	ctx.JSONOK("ok", payload)
}

// JSONE returns JSON response with failure business code, msg and data
// e.x. {"code":<code>, "msg":<msg>, "data":<data>}
// Raw error values passed as data are omitted as null.
// JSONE 返回带失败业务码、msg 与 data 的 JSON 响应；传入的 error 对外输出 null。
func (ctx *Context) JSONE(code int, msg string, data any) {
	if code == CodeOK {
		code = CodeErr
	}
	ctx.JSON(http.StatusOK, Result{
		Code: code,
		Msg:  msg,
		Data: data,
	})
}

// Download writes an in-memory file as an attachment with RFC 5987 UTF-8
// filename encoding and nosniff protection.
// Download 把内存字节作为附件写出，支持 RFC 5987 UTF-8 文件名编码与 nosniff 防护。
func (ctx *Context) Download(filename, contentType string, data []byte) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	ctx.Header("Content-Disposition", disposition)
	ctx.Header("X-Content-Type-Options", "nosniff")
	ctx.Data(http.StatusOK, contentType, data)
}

// NotFound responds 404 when no route matched | NotFound 在没有匹配路由时响应 404。
func (ctx *Context) NotFound() {
	ctx.String(http.StatusNotFound, "the route not found")
}

// GetClientLocale returns the client's primary locale tag parsed from
// Accept-Language (e.g. "zh-CN" from "zh-CN,zh;q=0.9,en;q=0.8").
// GetClientLocale 从 Accept-Language 解析并返回客户端首选语言标签。
func (ctx *Context) GetClientLocale() string {
	raw := ctx.GetHeader(AcceptLanguageHeaderName)
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, ','); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.IndexByte(raw, ';'); i >= 0 {
		raw = raw[:i]
	}
	return strings.TrimSpace(raw)
}

// GetClientTimezoneOffset returns the client timezone offset in minutes within
// [-720, 840] (UTC-12 to UTC+14).
// GetClientTimezoneOffset 返回客户端时区偏移（分钟），校验合法范围 [-720, 840]。
func (ctx *Context) GetClientTimezoneOffset() (int16, error) {
	offset, err := strconv.ParseInt(ctx.GetHeader(ClientTimezoneOffsetHeaderName), 10, 16)
	if err != nil {
		return 0, err
	}
	if offset < -720 || offset > 840 {
		return 0, fmt.Errorf("ginx: timezone offset %d out of range [-720, 840]", offset)
	}
	return int16(offset), nil
}

// SetRequestId sets the given request id to context
// SetRequestId 把给定请求 id 写入 context。
func (ctx *Context) SetRequestId(requestId string) {
	ctx.Set(requestIdFieldKey, requestId)
}

// GetRequestId returns the current request id, checking REQUEST_ID,
// middlewares/requstid's request_id key, and the X-Request-ID header in order.
// GetRequestId 按 REQUEST_ID、middlewares/requstid 的 request_id 键和 X-Request-ID
// 请求头顺序返回当前请求 id，缺失或类型不符时返回空串。
func (ctx *Context) GetRequestId() string {
	for _, key := range []string{requestIdFieldKey, "request_id"} {
		if val, exists := ctx.Get(key); exists {
			if id, ok := val.(string); ok && id != "" {
				return id
			}
		}
	}
	if ctx.Request != nil {
		return ctx.GetHeader("X-Request-ID")
	}
	return ""
}
