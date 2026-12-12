package sqljson

import (
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// Changing these options changes the persisted format. Only Value and Scan
// use them. Document codecs inherit their caller's options.
// 这里的选项决定存储格式，仅用于 Value 和 Scan。
var columnOptions = json.JoinOptions(
	json.Deterministic(true),
	json.FormatNilSliceAsNull(true),
	json.FormatNilMapAsNull(true),
	json.MatchCaseInsensitiveNames(true),
	json.WithMarshalers(json.MarshalToFunc(func(enc *jsontext.Encoder, d time.Duration) error {
		return json.MarshalEncode(enc, int64(d))
	})),
	json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, d *time.Duration) error {
		return json.UnmarshalDecode(dec, (*int64)(d))
	})),
)

func jsonValue(data []byte, err error) (driver.Value, error) {
	if err != nil {
		return nil, err
	}
	return string(data), nil
}

func scanJSON[T any](dst *T, src any) error {
	data, err := columnBytes(src, reflect.TypeFor[T]())
	if err != nil {
		return err
	}
	return unmarshalJSON(dst, data, columnOptions)
}

func columnBytes(src any, target reflect.Type) ([]byte, error) {
	switch v := src.(type) {
	case []byte:
		return v, nil
	case string:
		return []byte(v), nil
	case int64, float64, bool:
		// SQLite's JSON affinity may return a top-level number as a driver scalar.
		data, err := json.Marshal(&v, columnOptions)
		if err != nil {
			return nil, &Error{target, "decode", err}
		}
		return data, nil
	case nil:
		return nil, &Error{target, "decode", errors.New("cannot scan SQL NULL into a non-nullable column")}
	default:
		return nil, &Error{target, "decode", fmt.Errorf("cannot scan %T as JSON", src)}
	}
}

func marshalJSON[T any](value *T, opts ...json.Options) ([]byte, error) {
	data, err := json.Marshal(value, opts...)
	if err != nil {
		return nil, &Error{reflect.TypeFor[T](), "encode", err}
	}
	return data, nil
}

func unmarshalJSON[T any](dst *T, data []byte, opts ...json.Options) error {
	var value T
	if err := json.Unmarshal(data, &value, opts...); err != nil {
		return &Error{reflect.TypeFor[T](), "decode", err}
	}
	*dst = value
	return nil
}

func unmarshalJSONFrom[T any](dst *T, dec *jsontext.Decoder, opts ...json.Options) error {
	var value T
	if err := json.UnmarshalDecode(dec, &value, opts...); err != nil {
		return &Error{reflect.TypeFor[T](), "decode", err}
	}
	*dst = value
	return nil
}
