package sqljson

import (
	"bytes"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"reflect"
)

// Value is a nullable JSON column. The zero value represents SQL NULL.
// Use [New] to store a value, including the zero value of T.
// For Value[*T], a valid nil V represents the JSON literal null.
// Both kinds of null encode as null in JSON documents. Decoding null clears
// the field. Use the omitzero tag to omit invalid fields.
//
// Value 的零值表示 SQL NULL。用 [New] 存储有效值，包括 T 的零值。
// Value[*T] 的 Valid 为 true 且 V 为 nil 时，列中保存 JSON null。
// 两种空值在 JSON 文档中都输出 null，解码 null 时清空字段。
// 需要直接索引时可用 [Array] 和 [Map]。延迟解析的文档可用 [Raw]。
//
//	type Ticket struct {
//		Steps    Array[string]   `json:"steps" gorm:"type:json"`
//		Settings Value[Settings] `json:"settings,omitzero" gorm:"type:json"`
//	}
type Value[T any] struct {
	V     T
	Valid bool
}

// New wraps v for storage in a JSON column.
// New 将 v 包装为 JSON 列值。
func New[T any](v T) Value[T] {
	return Value[T]{V: v, Valid: true}
}

// IsZero reports whether the column represents SQL NULL.
func (j Value[T]) IsZero() bool { return !j.Valid }

// GoString omits the value when a driver formats a failed bind with %#v.
func (j Value[T]) GoString() string { return fmt.Sprintf("%T{Valid:%t}", j, j.Valid) }

// Format keeps the payload out of formatted diagnostics.
func (j Value[T]) Format(s fmt.State, _ rune) { io.WriteString(s, j.GoString()) }

// Value returns SQL NULL or the JSON encoding of V.
// Value 向数据库驱动返回 SQL NULL 或 V 的 JSON 文本。
func (j Value[T]) Value() (driver.Value, error) {
	if !j.Valid {
		return nil, nil
	}
	return jsonValue(marshalJSON(&j.V, columnOptions))
}

// Scan clears the column on SQL NULL. Any successfully decoded document,
// including JSON null, is a valid column value.
// Scan 遇到 SQL NULL 时清空列值。成功解码的 JSON 文档（包括 null）均为有效值。
func (j *Value[T]) Scan(src any) error {
	if src == nil {
		*j = Value[T]{}
		return nil
	}
	if err := scanJSON(&j.V, src); err != nil {
		return err
	}
	j.Valid = true
	return nil
}

// MarshalJSON encodes V directly or returns null for an invalid column.
// MarshalJSON 直接编码 V，无效时返回 null。
func (j Value[T]) MarshalJSON() ([]byte, error) {
	if !j.Valid {
		return []byte("null"), nil
	}
	return marshalJSON(&j.V)
}

// MarshalJSONTo forwards the caller's encoding options to V.
// MarshalJSONTo 将调用方的编码选项传给 V。
func (j Value[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !j.Valid {
		return encodeError(reflect.TypeFor[T](), enc.WriteToken(jsontext.Null))
	}
	return encodeError(reflect.TypeFor[T](), json.MarshalEncode(enc, &j.V))
}

// UnmarshalJSON replaces the column on success and clears it on JSON null.
// UnmarshalJSON 成功时替换列值，收到 null 时清空字段。
func (j *Value[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.Trim(data, " \t\r\n"), []byte("null")) {
		*j = Value[T]{}
		return nil
	}
	if err := unmarshalJSON(&j.V, data); err != nil {
		return err
	}
	j.Valid = true
	return nil
}

// UnmarshalJSONFrom decodes a fresh V with the caller's options.
// UnmarshalJSONFrom 按调用方的选项解码到新值。
func (j *Value[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		if err := dec.SkipValue(); err != nil {
			return &Error{reflect.TypeFor[T](), "decode", err}
		}
		*j = Value[T]{}
		return nil
	}
	if err := unmarshalJSONFrom(&j.V, dec); err != nil {
		return err
	}
	j.Valid = true
	return nil
}
