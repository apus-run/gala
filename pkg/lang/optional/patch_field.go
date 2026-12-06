package opt

import "encoding/json"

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

// MarshalJSON encodes the wrapped value. Use the omitzero tag to keep an
// omitted field absent when encoding the enclosing struct.
// MarshalJSON 编码字段值。结构体字段使用 omitzero 标签时，输入中省略的字段在输出中也会省略。
func (f PatchField[T]) MarshalJSON() ([]byte, error) {
	return json.Marshal(f.value)
}

// UnmarshalJSON records the value and marks the field present on success.
// UnmarshalJSON 解码成功后保存值，并标记字段已传入。
func (f *PatchField[T]) UnmarshalJSON(data []byte) error {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	f.value, f.present = value, true
	return nil
}
