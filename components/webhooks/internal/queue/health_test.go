package queue

import (
	"errors"
	"testing"
	"time"

	w "github.com/apus-run/gala/components/webhooks"
)

func TestRecord(t *testing.T) {
	now := time.Unix(200, 0)
	s := Health{Limit: 2, Age: time.Hour}
	end := w.Outcome{Action: w.Exhaust}
	net := w.Attempt{Failure: w.FailureNetwork}
	var err error
	s, err = s.Record(net, end, now)
	if err != nil || s.Disabled || s.Failures != 1 || s.FirstFailure != now {
		t.Fatal(s, err)
	}
	if next, err := s.Record(net, w.Outcome{Action: w.Retry}, now); err != nil || next != s {
		t.Fatal(next, err)
	}
	s, err = s.Record(w.Attempt{StatusCode: 503}, end, now.Add(time.Hour-1))
	if err != nil || s.Disabled || s.Failures != 2 {
		t.Fatal(s, err)
	}
	for _, reason := range []w.FailureKind{w.FailurePolicy, w.FailureSigning, w.FailureInternal} {
		a := w.Attempt{Failure: reason}
		if next, err := s.Record(a, end, now.Add(time.Hour)); err != nil || next != s {
			t.Fatal(reason, next, err)
		}
		if _, err := s.Record(a, w.Outcome{Action: w.Exhaust, ThrottleFor: time.Second}, now); !errors.Is(err, w.ErrInvalidOutcome) {
			t.Fatal(reason, err)
		}
	}
	if next, err := s.Record(net, end, now.Add(time.Hour)); err != nil || !next.Disabled {
		t.Fatal(next, err)
	}
	if next, err := s.Record(w.Attempt{StatusCode: 204}, w.Outcome{Action: w.Succeed}, now); err != nil || next.Failures != 0 || !next.FirstFailure.IsZero() {
		t.Fatal(next, err)
	}
}

func TestSameSubscriptionSecrets(t *testing.T) {
	sub := func(key string, expiry time.Time) w.Subscription {
		secret := w.NewSecret(key)
		secret.ExpiresAt = expiry
		return w.Subscription{Tenant: "a", Endpoint: w.Endpoint{
			ID: "ep", URL: "https://example.org", Scheme: w.SchemeV1, Secrets: []w.Secret{secret},
		}}
	}
	expiry := time.Unix(3600, 0).UTC()
	original := sub("first", expiry)
	if !SameSubscription(original, sub("first", expiry.In(time.FixedZone("east", 3600)))) {
		t.Fatal("same secret and expiry instant treated as a change")
	}
	if SameSubscription(original, sub("second", expiry)) || SameSubscription(original, sub("first", expiry.Add(time.Second))) {
		t.Fatal("changed signing key or expiry treated as a no-op")
	}
}
