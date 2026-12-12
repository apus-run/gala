package date_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/apus-run/gala/pkg/date"
)

func TestDateArithmeticFollowsTheCalendar(t *testing.T) {
	jan31 := date.Date{Year: 2024, Month: time.January, Day: 31}
	tests := []struct {
		got  date.Date
		want string
	}{
		{jan31.AddDays(1), "2024-02-01"},
		{jan31.AddDays(-31), "2023-12-31"},
		{jan31.AddMonths(1), "2024-02-29"},
		{jan31.AddMonths(13), "2025-02-28"},
		{date.Date{Year: 2024, Month: time.February, Day: 29}.AddYears(1), "2025-02-28"},
	}
	for _, test := range tests {
		if got := test.got.String(); got != test.want {
			t.Errorf("got %s, want %s", got, test.want)
		}
	}

	if days := jan31.DaysUntil(date.Date{Year: 2024, Month: time.March, Day: 1}); days != 30 {
		t.Errorf("January 31 to March 1, 2024 is %d days, want 30", days)
	}
	if days := jan31.DaysUntil(date.Date{Year: 2024, Month: time.January, Day: 1}); days != -30 {
		t.Errorf("January 31 back to January 1 is %d days, want -30", days)
	}
	if !jan31.Before(jan31.AddDays(1)) || jan31.Before(jan31) || !jan31.AddDays(1).After(jan31) {
		t.Error("Before and After disagree with the calendar")
	}
	if jan31.Weekday() != time.Wednesday || jan31.Format("Monday, January 2") != "Wednesday, January 31" {
		t.Errorf("January 31, 2024 is a %s, formatted %q", jan31.Weekday(), jan31.Format("Monday, January 2"))
	}
}

func TestDatesAreTextAndJSON(t *testing.T) {
	type invoice struct {
		DueOn  date.Date  `json:"due_on"`
		PaidOn *date.Date `json:"paid_on"`
	}

	var got invoice
	if err := json.Unmarshal([]byte(`{"due_on": "2026-11-20", "paid_on": null}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.DueOn != (date.Date{Year: 2026, Month: time.November, Day: 20}) || got.PaidOn != nil {
		t.Errorf("decoded %+v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil || string(encoded) != `{"due_on":"2026-11-20","paid_on":null}` {
		t.Errorf("encoded %s, %v", encoded, err)
	}

	for _, bad := range []string{"2026-02-30", "11/20/2026", "2026-11-20T00:00:00Z"} {
		if _, err := date.Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted it", bad)
		}
	}
}

func TestDateSQLValueAndScan(t *testing.T) {
	want := date.Date{Year: 2026, Month: time.November, Day: 20}
	value, err := want.Value()
	if err != nil || value != "2026-11-20" {
		t.Fatalf("Value() = %v, %v", value, err)
	}
	for name, src := range map[string]any{
		"date text":       value,
		"timestamp bytes": []byte("2026-11-20 00:00:00"),
		"driver time":     want.In(chicago(t)),
	} {
		t.Run(name, func(t *testing.T) {
			var got date.Date
			if err := got.Scan(src); err != nil || got != want {
				t.Errorf("Scan(%v) produced %v, %v", src, got, err)
			}
		})
	}
	for name, src := range map[string]any{"NULL": nil, "integer": 42, "invalid day": "2026-02-30"} {
		t.Run(name, func(t *testing.T) {
			got := want
			if err := got.Scan(src); err == nil || got != want {
				t.Errorf("Scan(%v) produced %v, %v; want original date and error", src, got, err)
			}
		})
	}
}

func TestDateForHumansCountsWholeDays(t *testing.T) {
	ctx := at(t, time.Date(2026, time.November, 18, 23, 0, 0, 0, time.UTC))
	today := date.Today(ctx)
	if got := today.AddDays(-15).CompactForHumans(ctx); got != "2w ago" {
		t.Errorf("CompactForHumans() = %q, want 2w ago", got)
	}
	tests := map[date.Date]string{
		today:               "today",
		today.AddDays(1):    "in 1 day",
		today.AddDays(-3):   "3 days ago",
		today.AddDays(15):   "in 2 weeks",
		today.AddMonths(-2): "2 months ago",
		today.AddYears(1):   "in 1 year",
	}
	for d, want := range tests {
		if got := d.ForHumans(ctx); got != want {
			t.Errorf("%s.ForHumans() = %q, want %q", d, got, want)
		}
	}
}

func TestDateIsZero(t *testing.T) {
	if !(date.Date{}).IsZero() {
		t.Error("zero Date.IsZero() = false, want true")
	}
	if (date.Date{Year: 2026, Month: time.November, Day: 20}).IsZero() {
		t.Error("non-zero Date.IsZero() = true, want false")
	}
}
