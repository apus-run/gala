package optional

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding"
	"fmt"
	"reflect"
	"strconv"
	"uuid"
)

// UnmarshalText treats empty text and the literal null as absent.
// UnmarshalText 实现 encoding.TextUnmarshaler 接口。
func (o *Value[T]) UnmarshalText(data []byte) error {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*o = Value[T]{}
		return nil
	}
	var v T
	switch dst := any(&v).(type) {
	case *bool:
		switch string(data) {
		case "true":
			*dst = true
		case "false":
			*dst = false
		default:
			return fmt.Errorf("optional: invalid boolean %q", data)
		}
	case *int:
		n, err := strconv.Atoi(string(data))
		if err != nil {
			return err
		}
		*dst = n
	case *string:
		*dst = string(data)
	case encoding.TextUnmarshaler:
		if err := dst.UnmarshalText(data); err != nil {
			return err
		}
	default:
		return fmt.Errorf("optional: unsupported type for UnmarshalText: %T", v)
	}
	*o = New(v)
	return nil
}

// MarshalText rejects present values whose text would be read as absent.
// Use JSON when empty strings and the literal "null" must round-trip.
// MarshalText 实现 encoding.TextMarshaler 接口。
func (o Value[T]) MarshalText() ([]byte, error) {
	if !o.Valid {
		return []byte{}, nil
	}

	var text []byte
	switch v := any(o.V).(type) {
	case bool:
		if v {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	case int:
		return []byte(strconv.FormatInt(int64(v), 10)), nil
	case string:
		text = []byte(v)
	default:
		t, ok := v.(encoding.TextMarshaler)
		if !ok {
			return nil, fmt.Errorf("optional: unsupported type for MarshalText: %T", v)
		}
		if rv := reflect.ValueOf(t); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return nil, fmt.Errorf("optional: cannot marshal nil %T as text", v)
		}
		var err error
		text, err = t.MarshalText()
		if err != nil {
			return nil, err
		}
	}
	if len(text) == 0 || bytes.Equal(text, []byte("null")) {
		return nil, fmt.Errorf("optional: text for %T would be read as absent", o.V)
	}
	return text, nil
}

// Scan implements sql.Scanner interface.
// Scan 实现 sql.Scanner 接口。
func (o *Value[T]) Scan(src any) error {
	// UUID columns may be binary, canonical text, a URN or empty.
	if reflect.TypeFor[T]() == reflect.TypeFor[uuid.UUID]() {
		return o.scanUUID(src)
	}
	var next sql.Null[T]
	if err := next.Scan(src); err != nil {
		return err
	}
	*o = Value[T](next)
	return nil
}

func (o *Value[T]) scanUUID(src any) error {
	var id uuid.UUID
	var text string
	switch v := src.(type) {
	case nil:
		*o = Value[T]{}
		return nil
	case string:
		text = v
	case []byte:
		if len(v) == len(id) {
			copy(id[:], v)
			*o = New(any(id).(T))
			return nil
		}
		text = string(v)
	default:
		return fmt.Errorf("optional: cannot scan %T into uuid.UUID", src)
	}
	if text == "" {
		*o = Value[T]{}
		return nil
	}
	if err := id.UnmarshalText([]byte(text)); err != nil {
		return fmt.Errorf("optional: scan uuid.UUID: %w", err)
	}
	*o = New(any(id).(T))
	return nil
}

// Value implements driver.Valuer and stores UUIDs as canonical text.
// Value 实现 driver.Valuer，UUID 使用标准文本格式。
func (o Value[T]) Value() (driver.Value, error) {
	if id, ok := any(o.V).(uuid.UUID); ok && o.Valid {
		return id.String(), nil
	}
	return sql.Null[T](o).Value()
}
