package date_test

import (
	"math"
	"testing"
	"time"

	"github.com/apus-run/gala/pkg/date"
)

func TestDateTimeRejectsInvalidInput(t *testing.T) {
	original := date.NowDateTime()
	for _, input := range []any{"2026-02-31", "not a date", []byte("bad"), 1.5, true, uint64(math.MaxUint64), int64(math.MaxInt64)} {
		got := original
		if err := got.Scan(input); err == nil || got != original {
			t.Errorf("Scan(%v) = %v, %v; want unchanged and an error", input, got, err)
		}
		if _, err := date.ParseDateTime(input); err == nil {
			t.Errorf("ParseDateTime(%v) succeeded", input)
		}
	}
	got := original
	if err := got.UnmarshalJSON([]byte(`"2026-02-31"`)); err == nil || got != original {
		t.Errorf("invalid JSON date replaced original: %v, %v", got, err)
	}
}

func TestNowDateTime(t *testing.T) {
	before := time.Now()
	got := date.NowDateTime().Time()
	if got.Before(before) || got.After(time.Now()) {
		t.Fatalf("NowDateTime returned a time outside the call interval: %v", got)
	}
}

func TestParseDateTime(t *testing.T) {
	nowTime := time.Now().UTC()
	nowDateTime, _ := date.ParseDateTime(nowTime)
	nowStr := nowTime.Format(date.DefaultDateLayout)

	scenarios := []struct {
		value    any
		expected string
	}{
		{nil, ""},
		{"", ""},
		{nowDateTime, nowStr},
		{nowTime, nowStr},
		{1641024040, "2022-01-01 08:00:40.000Z"},
		{int32(1641024040), "2022-01-01 08:00:40.000Z"},
		{int64(1641024040), "2022-01-01 08:00:40.000Z"},
		{uint(1641024040), "2022-01-01 08:00:40.000Z"},
		{uint64(1641024040), "2022-01-01 08:00:40.000Z"},
		{uint32(1641024040), "2022-01-01 08:00:40.000Z"},
		{"2022-01-01 11:23:45.678", "2022-01-01 11:23:45.678Z"},
		{[]byte("2024-02-29T08:00:00+08:00"), "2024-02-29 00:00:00.000Z"},
		{"2024-02-29", "2024-02-29 00:00:00.000Z"},
	}

	for i, s := range scenarios {
		dt, err := date.ParseDateTime(s.value)
		if err != nil {
			t.Errorf("(%d) Failed to parse %v: %v", i, s.value, err)
			continue
		}

		if dt.String() != s.expected {
			t.Errorf("(%d) Expected %q, got %q", i, s.expected, dt.String())
		}
	}
}

func TestDateTimeTime(t *testing.T) {
	str := "2022-01-01 11:23:45.678Z"

	expected, err := time.Parse(date.DefaultDateLayout, str)
	if err != nil {
		t.Fatal(err)
	}

	dt, err := date.ParseDateTime(str)
	if err != nil {
		t.Fatal(err)
	}

	result := dt.Time()

	if !expected.Equal(result) {
		t.Errorf("Expected time %v, got %v", expected, result)
	}
}

func TestDateTimeIsZero(t *testing.T) {
	dt0 := date.DateTime{}
	if !dt0.IsZero() {
		t.Fatalf("Expected zero datatime, got %v", dt0)
	}

	dt1 := date.NowDateTime()
	if dt1.IsZero() {
		t.Fatalf("Expected non-zero datatime, got %v", dt1)
	}
}

func TestDateTimeString(t *testing.T) {
	dt0 := date.DateTime{}
	if dt0.String() != "" {
		t.Fatalf("Expected empty string for zer datetime, got %q", dt0.String())
	}

	expected := "2022-01-01 11:23:45.678Z"
	dt1, _ := date.ParseDateTime(expected)
	if dt1.String() != expected {
		t.Fatalf("Expected %q, got %v", expected, dt1)
	}
}

func TestDateTimeMarshalJSON(t *testing.T) {
	scenarios := []struct {
		date     string
		expected string
	}{
		{"", `""`},
		{"2022-01-01 11:23:45.678", `"2022-01-01 11:23:45.678Z"`},
	}

	for i, s := range scenarios {
		dt, err := date.ParseDateTime(s.date)
		if err != nil {
			t.Errorf("(%d) %v", i, err)
		}

		result, err := dt.MarshalJSON()
		if err != nil {
			t.Errorf("(%d) %v", i, err)
		}

		if string(result) != s.expected {
			t.Errorf("(%d) Expected %q, got %q", i, s.expected, string(result))
		}
	}
}

func TestDateTimeUnmarshalJSON(t *testing.T) {
	scenarios := []struct {
		date     string
		expected string
	}{
		{"", ""},
		{"invalid_json", ""},
		{"'123'", ""},
		{"2022-01-01 11:23:45.678", ""},
		{`"2022-01-01 11:23:45.678"`, "2022-01-01 11:23:45.678Z"},
	}

	for i, s := range scenarios {
		dt := date.DateTime{}
		dt.UnmarshalJSON([]byte(s.date))

		if dt.String() != s.expected {
			t.Errorf("(%d) Expected %q, got %q", i, s.expected, dt.String())
		}
	}
}

func TestDateTimeValue(t *testing.T) {
	now := date.NowDateTime()
	scenarios := []struct {
		value    any
		expected string
	}{
		{"", ""},
		{1641024040, "2022-01-01 08:00:40.000Z"},
		{"2022-01-01 11:23:45.678", "2022-01-01 11:23:45.678Z"},
		{now, now.String()},
	}

	for i, s := range scenarios {
		dt, _ := date.ParseDateTime(s.value)
		result, err := dt.Value()
		if err != nil {
			t.Errorf("(%d) %v", i, err)
			continue
		}

		if result != s.expected {
			t.Errorf("(%d) Expected %q, got %q", i, s.expected, result)
		}
	}
}

func TestDateTimeScan(t *testing.T) {
	now := date.NowDateTime()

	scenarios := []struct {
		value    any
		expected string
	}{
		{nil, ""},
		{"", ""},
		{now, now.String()},
		{now.Time(), now.String()},
		{1641024040, "2022-01-01 08:00:40.000Z"},
		{"2022-01-01 11:23:45.678", "2022-01-01 11:23:45.678Z"},
	}

	for i, s := range scenarios {
		dt := date.DateTime{}

		err := dt.Scan(s.value)
		if err != nil {
			t.Errorf("(%d) Failed to parse %v: %v", i, s.value, err)
			continue
		}

		if dt.String() != s.expected {
			t.Errorf("(%d) Expected %q, got %q", i, s.expected, dt.String())
		}
	}
}

func TestDateTimeRejectsAmbiguousZones(t *testing.T) {
	for _, s := range []string{"Mon, 02 Jan 2006 15:04:05 PST", "Mon Jan  2 15:04:05 CST 2006"} {
		if _, err := date.ParseDateTime(s); err == nil {
			t.Errorf("accepted ambiguous time %q", s)
		}
	}
}
