package retry

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ParseRetryAfter returns the delay requested by an HTTP Retry-After header.
// It accepts nonnegative decimal seconds or an HTTP date measured relative to
// receivedAt. A two-digit RFC 850 year is resolved to the latest matching
// timestamp at most 50 years after receivedAt.
// Zero seconds and parsed dates at or before receivedAt return (0, true).
// Missing, malformed and unrepresentable delays return (0, false).
// Go's [time] package excludes leap seconds, so a date containing 23:59:60
// returns (0, false) even if it has already passed.
//
// receivedAt 是收到响应的时刻。零秒或成功解析且已到期的日期返回 (0, true)，
// 缺失、格式错误或超出 time.Duration 范围的等待时间返回 (0, false)。
// 闰秒（23:59:60）沿用 Go 的时间规则，即使日期已过也返回 (0, false)。
func ParseRetryAfter(value string, receivedAt time.Time) (time.Duration, bool) {
	const maxDelay = time.Duration(math.MaxInt64)
	value = strings.Trim(value, " \t")
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		if seconds > uint64(maxDelay/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}

	retryAt, ok := parseRetryAfterDate(value, receivedAt)
	// Time.Sub saturates on overflow, so check the latest representable date first.
	if !ok || retryAt.After(receivedAt.Add(maxDelay)) {
		return 0, false
	}
	return max(retryAt.Sub(receivedAt), 0), true
}

func parseRetryAfterDate(value string, receivedAt time.Time) (time.Time, bool) {
	const rfc850 = "Monday, 02-Jan-06 15:04:05 GMT"
	var layout string
	switch strings.IndexByte(value, ',') {
	case len("Mon"):
		layout = http.TimeFormat
	case -1:
		layout = time.ANSIC
	default:
		layout = rfc850
	}
	date, err := time.Parse(layout, value)
	if err != nil {
		return time.Time{}, false
	}
	if layout == rfc850 {
		cutoff := receivedAt.UTC().AddDate(50, 0, 0)
		yearShift := (cutoff.Year() - date.Year()) / 100 * 100
		// Compare in the parsed century, where a two-digit 00 can represent February 29.
		if date.After(cutoff.AddDate(-yearShift, 0, 0)) {
			yearShift -= 100
		}
		date = date.AddDate(yearShift, 0, 0)
	}
	// Round-trip the spelling because time.Parse also accepts fractional seconds.
	if date.Format(layout) == value {
		return date, true
	}
	// HTTP asctime also allows a zero-padded single-digit day.
	return date, layout == time.ANSIC && date.Format("Mon Jan 02 15:04:05 2006") == value
}
