package optional

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// PatchField records whether a field was supplied in a JSON PATCH request.
// Decode each request into a fresh struct with a value field of this type.
// Its zero value represents an omitted field. With PatchField[*string], an
// explicit null is a present nil pointer.
// PatchField 记录 JSON PATCH 请求是否传入字段。每个请求应解码到新结构体的值字段。
// 零值表示字段缺失。使用 PatchField[*string] 时，显式 null 表示传入了 nil 指针。
type PatchField[T any] struct {
	value   T
	present bool
}

// Get returns the decoded value and whether the field was supplied.
// Get 返回解码后的值，以及请求是否传入了该字段。
func (f PatchField[T]) Get() (T, bool) {
	return f.value, f.present
}

// IsZero reports whether the field was omitted, for json:",omitzero".
func (f PatchField[T]) IsZero() bool { return !f.present }

// MarshalJSONTo forwards the caller's options and emits null for an absent field.
func (f PatchField[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !f.present {
		return enc.WriteToken(jsontext.Null)
	}
	return json.MarshalEncode(enc, &f.value)
}

// UnmarshalJSONFrom marks even an explicit null as present on success.
func (f *PatchField[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var value T
	if err := json.UnmarshalDecode(dec, &value); err != nil {
		return err
	}
	f.value, f.present = value, true
	return nil
}

// MarshalJSON encodes the field as a complete document.
func (f PatchField[T]) MarshalJSON() ([]byte, error) { return json.Marshal(f) }

// UnmarshalJSON commits only after validation of the complete document.
func (f *PatchField[T]) UnmarshalJSON(data []byte) error {
	var next PatchField[T]
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	*f = next
	return nil
}
