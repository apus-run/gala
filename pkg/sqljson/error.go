package sqljson

import (
	"fmt"
	"reflect"
)

// Error describes a failed JSON operation. Err may include input
// data. Error reports only the target type and operation.
// Error 记录失败的编解码操作。Err 可能包含原始数据。
type Error struct {
	Type reflect.Type
	Op   string // "encode" or "decode"
	Err  error
}

func (e *Error) Error() string {
	return fmt.Sprintf("sqljson: %s failed for %v", e.Op, e.Type)
}

func (e *Error) GoString() string { return e.Error() }

func (e *Error) Unwrap() error { return e.Err }

func encodeError(target reflect.Type, err error) error {
	if err == nil {
		return nil
	}
	return &Error{target, "encode", err}
}
