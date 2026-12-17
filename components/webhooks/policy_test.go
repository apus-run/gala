package webhooks

import (
	"math"
	"testing"
	"time"
)

func TestThrottleIsIndependentOfRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		status                   int
		after, backoff, maxDelay time.Duration
		want                     Outcome
	}{
		{429, 0, 0, time.Hour, Outcome{Action: Exhaust, ThrottleFor: 30 * time.Second}},
		{502, 0, 0, time.Second, Outcome{Action: Exhaust, ThrottleFor: time.Second}},
		{504, 2 * time.Hour, 0, 24 * time.Hour, Outcome{Action: Exhaust, ThrottleFor: time.Hour}},
		{429, 0, 14 * time.Hour, 24 * time.Hour, Outcome{Action: Retry, Delay: 14 * time.Hour, ThrottleFor: 30 * time.Second}},
		{502, 5 * time.Second, time.Minute, time.Hour, Outcome{Action: Retry, Delay: time.Minute, ThrottleFor: 5 * time.Second}},
		{503, 2 * time.Hour, time.Minute, time.Hour, Outcome{Action: Retry, Delay: time.Hour}},
		{410, time.Hour, time.Minute, time.Hour, Outcome{Action: DisableEndpoint}},
		{400, time.Hour, time.Minute, time.Hour, Outcome{Action: Exhaust}},
	} {
		s := Schedule{}
		if tc.backoff > 0 {
			s = append(s, tc.backoff)
		}
		e := Engine{cfg: EngineConfig{Backoff: s, MaxDelay: tc.maxDelay}}
		a := Attempt{StatusCode: tc.status, RetryAfter: tc.after}
		got := e.decide(0, a)
		if got != tc.want || got.Validate(a) != nil {
			t.Errorf("status %d, after %v, schedule %v: got %+v, want %+v", tc.status, tc.after, s, got, tc.want)
		}
	}
}

func TestScheduleIsSnapshotted(t *testing.T) {
	s := Schedule{time.Minute}
	cfg := EngineConfig{Backoff: s}
	if err := cfg.defaults(); err != nil {
		t.Fatal(err)
	}
	s[0] = time.Hour
	if got, ok := cfg.Backoff.NextWithRetries(1); !ok || got != time.Minute {
		t.Fatal("engine retained mutable schedule", got)
	}
}

func TestBackoffIndexOverflow(t *testing.T) {
	e := Engine{cfg: EngineConfig{Backoff: Schedule{time.Minute}, MaxDelay: time.Hour}}
	if got := e.decide(math.MaxInt32, Attempt{StatusCode: 503}); got.Action != Exhaust {
		t.Fatal(got)
	}
}

func TestDecideAndJitter(t *testing.T) {
	for _, tt := range []struct {
		a      Attempt
		action Action
	}{
		{Attempt{StatusCode: 204}, Succeed},
		{Attempt{StatusCode: 302}, Exhaust},
		{Attempt{StatusCode: 410}, DisableEndpoint},
		{Attempt{StatusCode: 503}, Retry},
		{Attempt{Failure: FailureNetwork}, Retry},
		{Attempt{Failure: FailureSigning}, Exhaust},
		{Attempt{Failure: FailurePolicy}, Exhaust},
		{Attempt{Failure: FailureCanceled}, InvalidAction},
		{Attempt{}, InvalidAction},
	} {
		out := Decide(Schedule{time.Second}, 0, tt.a)
		if out.Action != tt.action || out.Action != InvalidAction && out.Validate(tt.a) != nil {
			t.Errorf("attempt %+v: %+v", tt.a, out)
		}
	}
	if out := Decide(nil, 0, Attempt{StatusCode: 429}); out.Action != Exhaust || out.ThrottleFor == 0 {
		t.Fatal(out)
	}
	if out := Decide(Schedule{time.Second}, 0, Attempt{StatusCode: 429, RetryAfter: 48 * time.Hour}); out.Delay != 24*time.Hour || out.ThrottleFor != time.Hour {
		t.Fatal(out)
	}
	cfg := EngineConfig{RetryJitter: true, Backoff: Schedule{time.Minute, math.MaxInt64}}
	if err := cfg.defaults(); err != nil {
		t.Fatal(err)
	}
	e := Engine{cfg: cfg}
	for range 100 {
		got := e.decide(0, Attempt{StatusCode: 503})
		if got.Delay < time.Minute || got.Delay > 72*time.Second {
			t.Fatal(got)
		}
		if got := e.decide(0, Attempt{StatusCode: 503, RetryAfter: 2 * time.Minute}); got.Delay != 2*time.Minute {
			t.Fatal(got)
		}
		if got := e.decide(1, Attempt{StatusCode: 503}); got.Delay != time.Hour {
			t.Fatal("overflow", got)
		}
	}
}

type negativeBackoff struct{}

func (negativeBackoff) NextWithRetries(int32) (time.Duration, bool) { return -time.Second, true }

func TestNegativeBackoffDoesNotSpin(t *testing.T) {
	if err := (&EngineConfig{Backoff: Schedule{time.Second, -time.Nanosecond}}).defaults(); err == nil {
		t.Error("negative schedule accepted")
	}
	a := Attempt{StatusCode: 429, RetryAfter: 5 * time.Second}
	if out := Decide(negativeBackoff{}, 0, a); out.Action != InvalidAction {
		t.Errorf("negative backoff accepted: %+v", out)
	}
	var reports int
	e := Engine{cfg: EngineConfig{Backoff: negativeBackoff{}, MaxDelay: time.Hour, OnError: func(error) { reports++ }}}
	if out := e.decide(0, a); out.Action != Retry || out.Delay != time.Minute || out.ThrottleFor != 5*time.Second {
		t.Errorf("unbounded immediate retry: %+v", out)
	}
	if out := e.decide(7, a); out.Action != Exhaust || out.ThrottleFor != 5*time.Second || reports != 2 {
		t.Errorf("bad fallback %+v, reports %d", out, reports)
	}
}
