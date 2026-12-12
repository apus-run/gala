package timeutils

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDateTimeRoundTrip(t *testing.T) {
	loc := time.FixedZone("UTC+05:45", 20700)
	ts := MustParse(time.RFC3339, "2024-02-29T12:34:56.123+05:45").In(loc)
	d := DateFromTime(ts)
	require.Equal(t, Date{Year: 2024, Month: 2, Day: 29, Hour: 12, Minute: 34, Second: 56}, d)
	require.Equal(t, ts.Truncate(time.Second), d.ToTime(loc))
	require.Equal(t, 29, MaxDaysInMonth(2))
	require.Equal(t, 30, MaxDaysInMonth(4))
	require.Equal(t, 32, d.WeekdayOfMonth())
	require.Equal(t, d.Day, WeekdayOfMonthToDayOfMonth(d.WeekdayOfMonth(), d.Month, d.Year))
	require.Equal(t, -1, WeekdayOfMonthToDayOfMonth(-1, 2, 2024))
	require.Equal(t, -1, WeekdayOfMonthToDayOfMonth(32, 2, 2023))
	require.Equal(t, 2, TimeDiffDays(ts.Add(49*time.Hour), ts))
	require.Equal(t, -2, TimeDiffDays(ts, ts.Add(49*time.Hour)))
}

func TestCalendarArithmeticAgainstUTC(t *testing.T) {
	for _, base := range []time.Time{
		time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2023, 12, 31, 23, 59, 59, 0, time.UTC),
	} {
		for _, n := range []int{-86401, -3600, -60, -1, 0, 1, 60, 3600, 86401} {
			d := DateFromTime(base)
			d.AddSecond(n)
			require.Equal(t, base.Add(time.Duration(n)*time.Second), d.ToTime(time.UTC))
		}
		for _, n := range []int{-367, -1, 0, 1, 367} {
			d := DateFromTime(base)
			d.AddDay(n)
			require.Equal(t, base.AddDate(0, 0, n), d.ToTime(time.UTC))
		}
	}
}

func TestAdvanceFields(t *testing.T) {
	for _, tc := range []struct {
		name              string
		set               func(*Date, int)
		target, unchanged int
		want              Date
	}{
		{"month", (*Date).AdvanceMonth, 2, 12, Date{2025, 2, 1, 0, 0, 0}},
		{"day", (*Date).AdvanceDay, 4, 31, Date{2025, 1, 4, 0, 0, 0}},
		{"hour", (*Date).AdvanceHour, 1, 23, Date{2025, 1, 1, 1, 0, 0}},
		{"minute", (*Date).AdvanceMinute, 7, 59, Date{2025, 1, 1, 0, 7, 0}},
		{"second", (*Date).AdvanceSecond, 3, 58, Date{2025, 1, 1, 0, 0, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := Date{2024, 12, 31, 23, 59, 58}
			d := base
			tc.set(&d, tc.unchanged)
			require.Equal(t, base, d)
			tc.set(&d, tc.target)
			require.Equal(t, tc.want, d)
		})
	}
}

func TestAdvanceDaySkipsShortMonths(t *testing.T) {
	for _, tc := range []struct {
		month, day, target int
		want               Date
	}{
		{1, 31, 30, Date{2024, 3, 30, 0, 0, 0}},
		{1, 31, 29, Date{2024, 2, 29, 0, 0, 0}},
		{2, 2, 31, Date{2024, 3, 31, 0, 0, 0}},
	} {
		d := Date{2024, tc.month, tc.day, 11, 12, 13}
		d.AdvanceDay(tc.target)
		require.Equal(t, tc.want, d)
	}
}

func TestAdvanceByResetsSmallerUnits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance func(*Date, int)
		want    Date
	}{
		{"year", (*Date).AdvanceYearBy, Date{2026, 1, 1, 0, 0, 0}},
		{"month", (*Date).AdvanceMonthBy, Date{2025, 2, 1, 0, 0, 0}},
		{"day", (*Date).AdvanceDayBy, Date{2025, 1, 2, 0, 0, 0}},
		{"hour", (*Date).AdvanceHourBy, Date{2025, 1, 1, 1, 0, 0}},
		{"minute", (*Date).AdvanceMinuteBy, Date{2025, 1, 1, 0, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := Date{2024, 12, 31, 23, 59, 58}
			d := base
			for _, n := range []int{-1, 0} {
				tc.advance(&d, n)
				require.Equal(t, base, d)
			}
			tc.advance(&d, 2)
			require.Equal(t, tc.want, d)
		})
	}
}

func TestTimerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require.Nil(t, TimerC(nil))
		StopTimer(nil)
		timer := time.NewTimer(time.Second)
		require.Equal(t, timer.C, TimerC(timer))
		StopTimer(timer)
		StopTimer(timer)
		time.Sleep(2 * time.Second)
		select {
		case <-timer.C:
			t.Fatal("stopped timer fired")
		default:
		}
		timer.Reset(time.Second)
		<-timer.C
		StopTimer(timer)
	})
}

func TestSleepAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, Sleep(ctx, 0), context.Canceled)
	require.ErrorIs(t, Sleep(ctx, time.Hour), context.Canceled)
}

func TestAdvanceDayOutOfRange(t *testing.T) {
	var zero Date
	zero.AdvanceDay(0)
	require.Equal(t, Date{}, zero)
	base := Date{Year: 2024, Month: 2, Day: 12}
	for _, day := range []int{-1, 0, 32} {
		d := base
		d.AdvanceDay(day)
		require.Equal(t, base, d)
	}
}
