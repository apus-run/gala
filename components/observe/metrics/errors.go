package metrics

import (
	"log"
	"sync/atomic"
)

var errHandler atomic.Pointer[func(error)]

// SetErrorHandler 设置指标绑定和适配器错误（注册冲突、负数计数等）的处理方式。
// 默认写到标准库 log。nil 恢复默认。
func SetErrorHandler(f func(error)) {
	if f == nil {
		errHandler.Store(nil)
		return
	}
	errHandler.Store(&f)
}

// HandleError 将指标错误交给当前错误处理器。
func HandleError(err error) {
	if err == nil {
		return
	}
	if h := errHandler.Load(); h != nil {
		(*h)(err)
		return
	}
	log.Printf("metrics: %v", err)
}
