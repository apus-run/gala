package sqljson

import (
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"reflect"
)

// Array is a slice stored as a JSON array. Its zero value encodes as [].
// Array 按 JSON 数组存储切片，零值默认编码为 []。
type Array[T any] []T

// GoString omits elements from driver diagnostics.
func (a Array[T]) GoString() string { return fmt.Sprintf("%T(%d items)", a, len(a)) }

func (a Array[T]) Format(s fmt.State, _ rune) { io.WriteString(s, a.GoString()) }

func (a Array[T]) Value() (driver.Value, error) {
	return jsonValue(marshalJSON(&a, columnOptions))
}

// Scan accepts numeric arrays and, for byte-sized unsigned elements, legacy
// Base64 strings stored by JsonArray. Value always writes a JSON array.
func (a *Array[T]) Scan(src any) error {
	target := reflect.TypeFor[Array[T]]()
	data, err := columnBytes(src, target)
	if err != nil {
		return err
	}
	if reflect.TypeFor[T]().Kind() == reflect.Uint8 && jsontext.Value(data).Kind() == '"' {
		var decoded []byte
		if err := json.Unmarshal(data, &decoded); err != nil {
			return &Error{target, "decode", err}
		}
		reflect.ValueOf(a).Elem().SetBytes(decoded)
		return nil
	}
	return unmarshalJSON(a, data, columnOptions)
}

// The v2 codec calls the streaming methods below, including for byte arrays.
func (a Array[T]) MarshalJSON() ([]byte, error) { return marshalJSON(&a) }

func (a *Array[T]) UnmarshalJSON(data []byte) error { return unmarshalJSON(a, data) }

// A named byte avoids the standard []byte base64 encoding.
type arrayByte byte

func convertBytes[To, From ~byte](src []From) []To {
	if src == nil {
		return nil
	}
	dst := make([]To, len(src))
	for i, v := range src {
		dst[i] = To(v)
	}
	return dst
}

func (a Array[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	target := reflect.TypeFor[Array[T]]()
	if a == nil {
		return encodeError(target, enc.WriteValue(jsontext.Value("[]")))
	}
	if data, ok := any(a).(Array[byte]); ok {
		numbers := convertBytes[arrayByte](data)
		return encodeError(target, json.MarshalEncode(enc, &numbers, json.DefaultOptionsV2()))
	}
	values := []T(a)
	// Named uint8 enums must remain arrays even under legacy byte semantics.
	if reflect.TypeFor[T]().Kind() == reflect.Uint8 {
		return encodeError(target, json.MarshalEncode(enc, &values, json.DefaultOptionsV2()))
	}
	return encodeError(target, json.MarshalEncode(enc, &values))
}

func (a *Array[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dst, ok := any(a).(*Array[byte]); ok {
		var numbers []arrayByte
		if err := json.UnmarshalDecode(dec, &numbers, json.DefaultOptionsV2()); err != nil {
			return &Error{reflect.TypeFor[Array[T]](), "decode", err}
		}
		*dst = convertBytes[byte](numbers)
		return nil
	}
	if reflect.TypeFor[T]().Kind() == reflect.Uint8 {
		return unmarshalJSONFrom((*[]T)(a), dec, json.DefaultOptionsV2())
	}
	return unmarshalJSONFrom((*[]T)(a), dec)
}
