package sqljson

import (
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"reflect"
)

// Map is a string-keyed map stored as a JSON object. Its zero value
// encodes as {}. Initialize it before assigning entries, as with any Go map.
// Map 按 JSON 对象存储字符串键的映射，零值默认编码为 {}。写入前需要初始化。
type Map[V any] map[string]V

// GoString omits keys and values from driver diagnostics.
func (m Map[V]) GoString() string { return fmt.Sprintf("%T(%d entries)", m, len(m)) }

func (m Map[V]) Format(s fmt.State, _ rune) { io.WriteString(s, m.GoString()) }

// Get and Set expose entries to callers that can only invoke methods.
// Get 和 Set 供只能调用方法的脚本绑定使用。
func (m Map[V]) Get(key string) V { return m[key] }

func (m Map[V]) Set(key string, value V) { m[key] = value }

func (m Map[V]) Value() (driver.Value, error) {
	return jsonValue(marshalJSON(&m, columnOptions))
}

func (m *Map[V]) Scan(src any) error { return scanJSON(m, src) }

func (m Map[V]) MarshalJSON() ([]byte, error) { return marshalJSON(&m) }

func (m *Map[V]) UnmarshalJSON(data []byte) error {
	return unmarshalJSON(m, data)
}

func (m Map[V]) MarshalJSONTo(enc *jsontext.Encoder) error {
	target := reflect.TypeFor[Map[V]]()
	if m == nil {
		return encodeError(target, enc.WriteValue(jsontext.Value("{}")))
	}
	values := map[string]V(m)
	return encodeError(target, json.MarshalEncode(enc, &values))
}

func (m *Map[V]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return unmarshalJSONFrom((*map[string]V)(m), dec)
}
