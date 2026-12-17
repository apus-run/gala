package webhooks_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

func TestAttemptOutcomes(t *testing.T) {
	for _, tt := range []struct {
		attempt webhooks.Attempt
		valid   []webhooks.Action
	}{
		{webhooks.Attempt{StatusCode: 200}, []webhooks.Action{webhooks.Succeed}},
		{webhooks.Attempt{StatusCode: 299}, []webhooks.Action{webhooks.Succeed}},
		{webhooks.Attempt{StatusCode: 302}, []webhooks.Action{webhooks.Exhaust, webhooks.DisableEndpoint}},
		{webhooks.Attempt{StatusCode: 410}, []webhooks.Action{webhooks.Exhaust, webhooks.DisableEndpoint}},
		{webhooks.Attempt{StatusCode: 429}, []webhooks.Action{webhooks.Retry, webhooks.Exhaust, webhooks.DisableEndpoint}},
		{webhooks.Attempt{StatusCode: 503}, []webhooks.Action{webhooks.Retry, webhooks.Exhaust, webhooks.DisableEndpoint}},
		{webhooks.Attempt{Failure: webhooks.FailureNetwork}, []webhooks.Action{webhooks.Retry, webhooks.Exhaust, webhooks.DisableEndpoint}},
		{webhooks.Attempt{Failure: webhooks.FailurePolicy}, []webhooks.Action{webhooks.Exhaust}},
		{webhooks.Attempt{Failure: webhooks.FailureSigning}, []webhooks.Action{webhooks.Exhaust}},
		{webhooks.Attempt{Failure: webhooks.FailureInternal}, []webhooks.Action{webhooks.Exhaust}},
		{webhooks.Attempt{Failure: webhooks.FailureCanceled}, nil},
		{webhooks.Attempt{Failure: webhooks.FailureNetwork, StatusCode: 200}, nil},
		{webhooks.Attempt{Failure: webhooks.FailureNetwork, RetryAfter: time.Second}, nil},
		{webhooks.Attempt{Failure: 255}, nil},
		{webhooks.Attempt{StatusCode: 600}, nil},
		{webhooks.Attempt{}, nil},
	} {
		for _, action := range []webhooks.Action{webhooks.InvalidAction, webhooks.Succeed, webhooks.Retry, webhooks.Exhaust, webhooks.DisableEndpoint, 99} {
			err := (webhooks.Outcome{Action: action}).Validate(tt.attempt)
			if slices.Contains(tt.valid, action) {
				if err != nil {
					t.Errorf("attempt %+v, action %d: %v", tt.attempt, action, err)
				}
			} else if !errors.Is(err, webhooks.ErrInvalidOutcome) {
				t.Errorf("attempt %+v, action %d: want invalid outcome, got %v", tt.attempt, action, err)
			}
		}
	}
	for _, out := range []webhooks.Outcome{
		{Action: webhooks.Succeed, Delay: 1},
		{Action: webhooks.Succeed, ThrottleFor: 1},
		{Action: webhooks.Succeed, Delay: -1},
		{Action: webhooks.Succeed, ThrottleFor: -1},
	} {
		if !errors.Is(out.Validate(webhooks.Attempt{StatusCode: 204}), webhooks.ErrInvalidOutcome) {
			t.Errorf("invalid settlement accepted: %+v", out)
		}
	}
}
