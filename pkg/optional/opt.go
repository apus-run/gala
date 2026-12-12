// Package optional represents values that may be absent in Go, SQL and JSON.
// Use Value for nullable data and PatchField when omitted fields and explicit
// JSON null have different meanings.
package optional

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
)

// Value holds a possibly absent T. Its zero value is absent.
// SQL NULL and JSON null clear the value. Use json:",omitzero" to omit it.
// Value 的零值表示缺失。Valid 为 true 时，V 可以是 T 的零值。
type Value[T any] struct {
	V     T
	Valid bool
}

// New returns a present value, even when v is zero.
func New[T any](v T) Value[T] { return Value[T]{V: v, Valid: true} }

// FromPtr copies the pointed-to value or returns an absent value for nil.
func FromPtr[T any](p *T) Value[T] {
	if p == nil {
		return Value[T]{}
	}
	return New(*p)
}

// IsZero reports whether v is absent.
func (v Value[T]) IsZero() bool { return !v.Valid }

// Get returns the value and whether it is present.
func (v Value[T]) Get() (T, bool) { return v.V, v.Valid }

// Ptr returns a pointer to a copy of the value, or nil when absent.
func (v Value[T]) Ptr() *T {
	if !v.Valid {
		return nil
	}
	return &v.V
}

// Or supplies a fallback for an absent value.
func (v Value[T]) Or(fallback T) T {
	if !v.Valid {
		return fallback
	}
	return v.V
}

// OrZero returns the value or the zero value of T.
func (v Value[T]) OrZero() (zero T) { return v.Or(zero) }

// Call calls f only for present values.
func (v Value[T]) Call(f func(T)) {
	if v.Valid {
		f(v.V)
	}
}

// OrCall evaluates fallback only for absent values.
func (v Value[T]) OrCall(fallback func() T) T {
	if !v.Valid {
		return fallback()
	}
	return v.V
}

// Map transforms a present value.
func Map[T, U any](v Value[T], f func(T) U) Value[U] {
	if !v.Valid {
		return Value[U]{}
	}
	return New(f(v.V))
}

// Then applies a lookup that may itself return an absent value.
func Then[T, U any](v Value[T], f func(T) Value[U]) Value[U] {
	if !v.Valid {
		return Value[U]{}
	}
	return f(v.V)
}

// MapErr transforms a present value, returning an absent value on failure.
func MapErr[T, U any](v Value[T], f func(T) (U, error)) (Value[U], error) {
	if !v.Valid {
		return Value[U]{}, nil
	}
	u, err := f(v.V)
	if err != nil {
		return Value[U]{}, err
	}
	return New(u), nil
}

// String returns the formatted value or an empty string when absent.
func (v Value[T]) String() string {
	if !v.Valid {
		return ""
	}
	return fmt.Sprint(v.V)
}

// MarshalJSONTo uses the enclosing document's options.
func (v Value[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !v.Valid {
		return enc.WriteToken(jsontext.Null)
	}
	return json.MarshalEncode(enc, &v.V)
}

// UnmarshalJSONFrom decodes a fresh value before replacing the receiver.
func (v *Value[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		if err := dec.SkipValue(); err != nil {
			return err
		}
		*v = Value[T]{}
		return nil
	}
	var next T
	if err := json.UnmarshalDecode(dec, &next); err != nil {
		return err
	}
	*v = New(next)
	return nil
}

// MarshalJSON encodes the value as a complete document.
func (v Value[T]) MarshalJSON() ([]byte, error) { return json.Marshal(v) }

// UnmarshalJSON commits only after validation of the complete document.
func (v *Value[T]) UnmarshalJSON(data []byte) error {
	var next Value[T]
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	*v = next
	return nil
}
