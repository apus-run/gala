package sqljson

import (
	"bytes"
	"database/sql/driver"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
)

// Raw holds a single JSON document for deferred decoding. Nil encodes as
// JSON null. Use *Raw for a nullable SQL column.
// Raw 保存一份延迟解析的 JSON 文档。nil 编码为 JSON null，可空列用 *Raw。
type Raw []byte

// ParseRaw validates a document and takes an independent copy.
// ParseRaw 校验文档并保存独立副本。
func ParseRaw[T ~string | ~[]byte](data T) (Raw, error) {
	var raw Raw
	err := raw.UnmarshalJSON([]byte(data))
	return raw, err
}

func (r Raw) String() string { return string(r) }

// GoString keeps the document out of driver errors that format arguments with %#v.
// GoString 避免数据库驱动使用 %#v 格式化错误时输出文档内容。
func (r Raw) GoString() string {
	return fmt.Sprintf("sqljson.Raw(%d bytes)", len(r))
}

// Format redacts formatted output. Call String explicitly to read the document.
func (r Raw) Format(s fmt.State, _ rune) { io.WriteString(s, r.GoString()) }

func (r Raw) Value() (driver.Value, error) { return jsonValue(r.MarshalJSON()) }

func (r *Raw) Scan(src any) error {
	data, err := columnBytes(src, reflect.TypeFor[Raw]())
	if err != nil {
		return err
	}
	return r.UnmarshalJSON(data)
}

var errInvalidJSON = errors.New("invalid JSON document")

func (r Raw) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}
	if !jsontext.Value(r).IsValid() {
		return nil, &Error{reflect.TypeFor[Raw](), "encode", errInvalidJSON}
	}
	return r, nil
}

func (r *Raw) UnmarshalJSON(data []byte) error {
	if r == nil {
		return &Error{reflect.TypeFor[Raw](), "decode", errors.New("nil receiver")}
	}
	if !jsontext.Value(data).IsValid() {
		return &Error{reflect.TypeFor[Raw](), "decode", errInvalidJSON}
	}
	*r = bytes.Clone(data)
	return nil
}
