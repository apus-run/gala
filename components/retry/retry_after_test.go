package retry_test

import (
	"math"
	"testing"
	"time"

	"github.com/apus-run/gala/components/retry"
)

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	receivedAt := time.Date(2015, time.October, 21, 7, 27, 30, 0, time.UTC)
	jan2068 := time.Date(2068, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		value string
		delay time.Duration
		ok    bool
	}{
		{"seconds", "30", 30 * time.Second, true},
		{"leading zeros and optional whitespace", "\t0030 ", 30 * time.Second, true},
		{"HTTP date", "Wed, 21 Oct 2015 07:28:00 GMT", 30 * time.Second, true},
		{"RFC 850 date", "Wednesday, 21-Oct-15 07:28:00 GMT", 30 * time.Second, true},
		{"asctime date", "Wed Oct 21 07:28:00 2015", 30 * time.Second, true},
		{"asctime space-padded day", "Wed Nov  4 07:27:30 2015", 14 * 24 * time.Hour, true},
		{"asctime zero-padded day", "Wed Nov 04 07:27:30 2015", 14 * 24 * time.Hour, true},
		{"four-digit year beyond fifty years", "Sun, 01 Jan 2068 00:00:00 GMT", jan2068.Sub(receivedAt), true},
		{"zero seconds", "0", 0, true},
		{"date at receipt", "Wed, 21 Oct 2015 07:27:30 GMT", 0, true},
		{"expired date", "Wed, 21 Oct 2015 07:27:29 GMT", 0, true},
		{"expired by more than a duration", "Sat, 01 Jan 1600 00:00:00 GMT", 0, true},
		{"missing", "", 0, false},
		{"only whitespace", " \t", 0, false},
		{"negative seconds", "-1", 0, false},
		{"explicit plus sign", "+1", 0, false},
		{"fractional seconds", "1.5", 0, false},
		{"invalid date", "Wed, 32 Oct 2015 07:28:00 GMT", 0, false},
		{"IMF-fixdate with PST", "Mon, 21 Dec 2015 07:28:00 PST", 0, false},
		{"IMF-fixdate with UTC", "Wed, 21 Oct 2015 07:28:00 UTC", 0, false},
		{"RFC 850 with PST", "Wednesday, 21-Oct-15 07:28:00 PST", 0, false},
		{"RFC 850 with UTC", "Wednesday, 21-Oct-15 07:28:00 UTC", 0, false},
		{"HTTP date with fractional seconds", "Wed, 21 Oct 2015 07:28:00.500 GMT", 0, false},
		{"IMF-fixdate with zero fractional seconds", "Wed, 21 Oct 2015 07:28:00.000 GMT", 0, false},
		{"RFC 850 with zero fractional seconds", "Wednesday, 21-Oct-15 07:28:00.000 GMT", 0, false},
		{"asctime with fractional seconds", "Wed Oct 21 07:28:00.500 2015", 0, false},
		{"line break", "30\r\n", 0, false},
		{"largest whole seconds", "9223372036", 9223372036 * time.Second, true},
		{"seconds overflow duration", "9223372037", 0, false},
		{"maximum uint64 seconds", "18446744073709551615", 0, false},
		{"seconds overflow uint64", "18446744073709551616", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delay, ok := retry.ParseRetryAfter(tc.value, receivedAt)
			if delay != tc.delay || ok != tc.ok {
				t.Fatalf("ParseRetryAfter(%q) = (%v, %t), want (%v, %t)", tc.value, delay, ok, tc.delay, tc.ok)
			}
		})
	}
}

func TestParseRetryAfterRFC850Year(t *testing.T) {
	t.Parallel()
	receivedAt := time.Date(2015, time.October, 21, 7, 27, 30, 0, time.UTC)
	fiftyYears := time.Date(2065, time.October, 21, 7, 27, 30, 0, time.UTC).Sub(receivedAt)
	endOf2069 := time.Date(2069, time.December, 31, 23, 59, 30, 0, time.UTC)
	march2050 := time.Date(2050, time.March, 1, 0, 0, 0, 0, time.UTC)
	const leapDay = "Tuesday, 29-Feb-00 23:59:59 GMT"
	for _, tc := range []struct {
		name       string
		value      string
		receivedAt time.Time
		delay      time.Duration
		ok         bool
	}{
		{"68 resolves to 1968", "Monday, 01-Jan-68 00:00:00 GMT", receivedAt, 0, true},
		{"exactly fifty years ahead", "Wednesday, 21-Oct-65 07:27:30 GMT", receivedAt, fiftyYears, true},
		{"one second beyond fifty years resolves to 1965", "Thursday, 21-Oct-65 07:27:31 GMT", receivedAt, 0, true},
		{"70 resolves to 2070", "Wednesday, 01-Jan-70 00:00:00 GMT", endOf2069, 30 * time.Second, true},
		{"leap day resolves to 2000", leapDay, march2050.Add(-time.Second), 0, true},
		{"leap day is invalid in 2100", leapDay, march2050, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delay, ok := retry.ParseRetryAfter(tc.value, tc.receivedAt)
			if delay != tc.delay || ok != tc.ok {
				t.Fatalf("ParseRetryAfter(%q, %v) = (%v, %t), want (%v, %t)", tc.value, tc.receivedAt, delay, ok, tc.delay, tc.ok)
			}
		})
	}
}

func TestParseRetryAfterRFC850ReceiptZone(t *testing.T) {
	t.Parallel()
	receivedAt := time.Date(2000, time.March, 1, 0, 0, 30, 0, time.UTC)
	fiftyYears := time.Date(2050, time.March, 1, 0, 0, 30, 0, time.UTC).Sub(receivedAt)
	const atCutoff = "Tuesday, 01-Mar-50 00:00:30 GMT"       // 2050
	const beyondCutoff = "Wednesday, 01-Mar-50 00:00:31 GMT" // 1950

	// In UTC-08:00 receipt falls on February 29. Adding 50 local years would shift the cutoff by a day.
	for _, zone := range []*time.Location{time.UTC, time.FixedZone("UTC-08:00", -8*60*60)} {
		t.Run(zone.String(), func(t *testing.T) {
			at := receivedAt.In(zone)
			if delay, ok := retry.ParseRetryAfter(atCutoff, at); delay != fiftyYears || !ok {
				t.Errorf("ParseRetryAfter(%q, %v) = (%v, %t), want (%v, true)", atCutoff, at, delay, ok, fiftyYears)
			}
			if delay, ok := retry.ParseRetryAfter(beyondCutoff, at); delay != 0 || !ok {
				t.Errorf("ParseRetryAfter(%q, %v) = (%v, %t), want (0, true)", beyondCutoff, at, delay, ok)
			}
		})
	}
}

func TestParseRetryAfterLeapSecond(t *testing.T) {
	t.Parallel()
	receivedAt := time.Date(2017, time.January, 2, 0, 0, 0, 0, time.UTC)
	if delay, ok := retry.ParseRetryAfter("Sat, 31 Dec 2016 23:59:59 GMT", receivedAt); delay != 0 || !ok {
		t.Errorf("second before the leap second = (%v, %t), want (0, true)", delay, ok)
	}
	if delay, ok := retry.ParseRetryAfter("Sat, 31 Dec 2016 23:59:60 GMT", receivedAt); delay != 0 || ok {
		t.Errorf("leap second = (%v, %t), want (0, false)", delay, ok)
	}
}

func TestParseRetryAfterDateOverflow(t *testing.T) {
	t.Parallel()
	const value = "Wed, 21 Oct 2015 07:28:00 GMT"
	const maxDelay = time.Duration(math.MaxInt64)
	retryAt := time.Date(2015, time.October, 21, 7, 28, 0, 0, time.UTC)
	earliest := retryAt.Add(-maxDelay)
	if delay, ok := retry.ParseRetryAfter(value, earliest); delay != maxDelay || !ok {
		t.Fatalf("exact maximum delay = (%v, %t), want (%v, true)", delay, ok, maxDelay)
	}
	if delay, ok := retry.ParseRetryAfter(value, earliest.Add(-time.Nanosecond)); delay != 0 || ok {
		t.Fatalf("one nanosecond beyond maximum = (%v, %t), want (0, false)", delay, ok)
	}
}
