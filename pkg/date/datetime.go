package date

import (
	"database/sql/driver"
	"encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"time"
)

// DefaultDateLayout specifies the default app date strings layout.
// DefaultDateLayout 指定应用默认的日期字符串布局。
const DefaultDateLayout = "2006-01-02 15:04:05.000Z"

// NowDateTime returns new DateTime instance with the current local time.
// NowDateTime 返回持有当前本地时间的 DateTime 实例。
func NowDateTime() DateTime {
	return DateTime{t: time.Now()}
}

// ParseDateTime accepts DateTime, time.Time, integer Unix seconds and date
// or timestamp text (DefaultDateLayout, RFC3339, time.DateTime or time.DateOnly).
// Text without a zone is UTC. Empty text and nil represent the zero value.
// ParseDateTime 接收日期、时间戳、整数 Unix 秒和时间文本，空文本和 nil 表示零值。
func ParseDateTime(value any) (DateTime, error) {
	var t time.Time
	switch v := value.(type) {
	case nil:
		return DateTime{}, nil
	case DateTime:
		return v, nil
	case time.Time:
		t = v
	case []byte:
		return ParseDateTime(string(v))
	case string:
		if v == "" {
			return DateTime{}, nil
		}
		var err error
		t, err = parseDateTimeText(v)
		if err != nil {
			return DateTime{}, err
		}
	case int, int8, int16, int32, int64:
		t = time.Unix(reflect.ValueOf(v).Int(), 0).UTC()
	case uint, uint8, uint16, uint32, uint64:
		seconds := reflect.ValueOf(v).Uint()
		if seconds > math.MaxInt64 {
			return DateTime{}, fmt.Errorf("date: Unix seconds overflow int64")
		}
		t = time.Unix(int64(seconds), 0).UTC()
	default:
		return DateTime{}, fmt.Errorf("date: cannot parse DateTime from %T", value)
	}
	if year := t.UTC().Year(); year < 0 || year > 9999 {
		return DateTime{}, fmt.Errorf("date: year %d outside four-digit range", year)
	}
	return DateTime{t: t}, nil
}

func parseDateTimeText(text string) (time.Time, error) {
	// time.Parse accepts fractional seconds after a seconds field.
	for _, layout := range [...]string{
		DefaultDateLayout, time.RFC3339Nano, time.DateTime, time.DateOnly,
	} {
		if t, err := time.Parse(layout, text); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("date: invalid DateTime")
}

// DateTime represents a [time.Time] instance in UTC that is wrapped
// and serialized using the app default date layout.
// DateTime 包装一个 [time.Time] 实例，按应用默认日期布局以 UTC 序列化。
type DateTime struct {
	t time.Time
}

// Time returns the internal [time.Time] instance.
// Time 返回内部的 [time.Time] 实例。
func (d DateTime) Time() time.Time {
	return d.t
}

// IsZero checks whether the current DateTime instance has zero time value.
// IsZero 判断当前 DateTime 的时间值是否为零值。
func (d DateTime) IsZero() bool {
	return d.Time().IsZero()
}

// String serializes the current DateTime instance into a formatted
// UTC date string.
//
// The zero value is serialized to an empty string.
// String 将当前 DateTime 序列化为格式化的 UTC 日期字符串；零值序列化为空字符串。
func (d DateTime) String() string {
	t := d.Time()
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(DefaultDateLayout)
}

// MarshalJSON implements the [json.Marshaler] interface.
// MarshalJSON 实现 [json.Marshaler] 接口。
func (d DateTime) MarshalJSON() ([]byte, error) {
	return []byte(`"` + d.String() + `"`), nil
}

// UnmarshalJSON implements the [json.Unmarshaler] interface.
// UnmarshalJSON 实现 [json.Unmarshaler] 接口。
func (d *DateTime) UnmarshalJSON(b []byte) error {
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	return d.Scan(raw)
}

// Value implements the [driver.Valuer] interface.
// Value 实现 [driver.Valuer] 接口。
func (d DateTime) Value() (driver.Value, error) {
	return d.String(), nil
}

// Scan implements [sql.Scanner] interface to scan the provided value
// into the current DateTime instance.
// Scan 实现 [sql.Scanner] 接口，将给定值扫描进当前 DateTime 实例。
func (d *DateTime) Scan(value any) error {
	next, err := ParseDateTime(value)
	if err != nil {
		return err
	}
	*d = next
	return nil
}
