package safego

import "fmt"

// RunE returns fn's error or converts a panic to an error. A panicked error
// remains available through errors.Is and errors.As.
// RunE 原样返回 fn 的错误，将 panic 转为错误并保留错误链。
func RunE(fn func() error) (err error) {
	defer func() {
		if reason := recover(); reason != nil {
			if cause, ok := reason.(error); ok {
				err = fmt.Errorf("safego: caught panic: %w", cause)
			} else {
				err = fmt.Errorf("safego: caught panic: recovered: %v", reason)
			}
		}
	}()
	return fn()
}

// Run converts a panic from fn to an error.
// Run 将 fn 的 panic 转换为错误。
func Run(fn func()) error {
	return RunE(func() error {
		fn()
		return nil
	})
}
