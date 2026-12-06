package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// ErrorType 把 error 转成低基数的 "error.type" label 值（OTel 语义约定）：
//
//	nil                        → ""（成功）
//	context.Canceled           → "canceled"
//	context.DeadlineExceeded   → "timeout"，net.Error 超时同理
//	实现了 ErrorType() string 的错误 → 它的返回值（业务错误码，自行保证低基数）
//	其他                        → 错误的 Go 类型名，如 "*net.OpError"
//
// 绝不使用 err.Error()：错误消息里常有 id、地址等高基数内容。
func ErrorType(err error) string {
	if err == nil {
		return ""
	}
	var typed interface{ ErrorType() string }
	if errors.As(err, &typed) {
		return typed.ErrorType()
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return fmt.Sprintf("%T", err)
}
