package date

import (
	"context"
	"time"
	_ "time/tzdata" // Support named locations even on hosts without zoneinfo.

	"github.com/apus-run/gala/pkg/scope"
)

// Today returns the calendar date in the location of [scope.Now].
func Today(ctx context.Context) Date {
	return Of(scope.Now(ctx))
}

// TodayIn returns the current calendar date in loc.
func TodayIn(ctx context.Context, loc *time.Location) Date {
	return Of(scope.Now(ctx).In(loc))
}
