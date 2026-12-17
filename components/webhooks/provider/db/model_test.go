package db

import (
	"testing"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
)

func TestAttemptRowRoundTrip(t *testing.T) {
	want := w.AttemptRecord{
		At:      time.Unix(12, 34).UTC(),
		Attempt: w.Attempt{StatusCode: 429, Duration: 13 * time.Millisecond, RetryAfter: 3 * time.Second, Error: "busy"},
		Outcome: w.Outcome{Action: w.Retry, Delay: 5 * time.Second, ThrottleFor: 7 * time.Second},
	}
	row := newAttemptRow("delivery", 4, want.At, want.Attempt, want.Outcome)
	if row.DeliveryID != "delivery" || row.Number != 4 || row.record() != want {
		t.Fatalf("unexpected receipt: %+v", row)
	}
}
