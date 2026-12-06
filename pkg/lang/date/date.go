// Package date provides calendar arithmetic, relative time formatting in English,
// and a calendar [Date] for values such as birthdays and due dates.
// 包 date 提供日历运算、英文相对时间格式化，以及只含年月日的 Date 类型。
//
// Calendar operations use the time's own location. Functions relative to the
// current instant use [scope.Now], whose clock can be set with [scope.WithClock].
package date

import (
	"context"
	"fmt"
	"time"

	"github.com/apus-run/gala/pkg/scope"
)

// ForHumans describes how far in the past or future t is relative to [scope.Now],
// expressed in the largest whole unit, such as "just now", "3 minutes ago",
// "in 2 hours", or "1 year ago".
//
// Days, weeks, months, and years follow the calendar in t's location, matching
// [DiffInDays] and [DiffInMonths]. For example, 30 days from October 5 returns
// "in 4 weeks", and February 1 to March 1 counts as 1 month.
func ForHumans(ctx context.Context, t time.Time) string {
	return relative(t, scope.Now(ctx).In(t.Location()), "just now", false)
}

// CompactForHumans formats the relative time like [ForHumans] using abbreviated
// unit suffixes such as "4m ago" or "in 2h". Values under one second still
// return "just now".
func CompactForHumans(ctx context.Context, t time.Time) string {
	return relative(t, scope.Now(ctx).In(t.Location()), "just now", true)
}

func relative(t, now time.Time, same string, compact bool) string {
	earlier, later := t, now
	future := earlier.After(later)
	if future {
		earlier, later = later, earlier
	}

	amount, unit, short := calendarUnit(earlier, later)
	if amount == 0 {
		return same
	}
	if compact {
		unit = short
	} else {
		unit = " " + unit
		if amount != 1 {
			unit += "s"
		}
	}

	if future {
		return fmt.Sprintf("in %d%s", amount, unit)
	}

	return fmt.Sprintf("%d%s ago", amount, unit)
}

// calendarUnit returns the count in the largest whole calendar unit, its name,
// and its abbreviation. The count is zero when the difference is under a second.
func calendarUnit(earlier, later time.Time) (int, string, string) {
	if months := DiffInMonths(earlier, later); months >= 12 {
		return months / 12, "year", "y"
	} else if months > 0 {
		return months, "month", "mo"
	}
	if days := DiffInDays(earlier, later); days >= 7 {
		return days / 7, "week", "w"
	} else if days > 0 {
		return days, "day", "d"
	}

	d := later.Sub(earlier)
	switch {
	case d >= time.Hour:
		return int(d / time.Hour), "hour", "h"
	case d >= time.Minute:
		return int(d / time.Minute), "minute", "m"
	}

	return int(d / time.Second), "second", "s"
}

// DurationForHumans formats a [time.Duration] in its largest whole unit, such
// as "less than a second", "45 seconds", "4 minutes", "1 hour", or "2 weeks".
// Negative durations are formatted using their absolute length.
func DurationForHumans(d time.Duration) string {
	d = d.Abs()
	if d < time.Second {
		return "less than a second"
	}

	amount, unit := largestUnit(d)
	if amount != 1 {
		unit += "s"
	}

	return fmt.Sprintf("%d %s", amount, unit)
}

func largestUnit(d time.Duration) (int64, string) {
	const day = 24 * time.Hour
	for _, u := range []struct {
		size time.Duration
		name string
	}{
		{365 * day, "year"}, {30 * day, "month"}, {7 * day, "week"}, {day, "day"},
		{time.Hour, "hour"}, {time.Minute, "minute"},
	} {
		if d >= u.size {
			return int64(d / u.size), u.name
		}
	}

	return int64(d / time.Second), "second"
}
