package webhooks_test

import (
	"errors"
	"testing"

	"github.com/apus-run/gala/components/webhooks"
)

func TestSubscriptionValidate(t *testing.T) {
	valid := webhooks.Subscription{
		Tenant:   "shop",
		Endpoint: webhooks.Endpoint{ID: "orders", URL: "https://example.org/orders", Scheme: webhooks.SchemeV2a},
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*webhooks.Subscription)
	}{
		{"blank tenant", func(s *webhooks.Subscription) { s.Tenant = " " }},
		{"missing endpoint", func(s *webhooks.Subscription) { s.Endpoint.ID = "" }},
		{"ambiguous id", func(s *webhooks.Subscription) { s.Endpoint.ID = "shop.orders" }},
		{"negative age", func(s *webhooks.Subscription) { s.FailureAge = -1 }},
		{"missing host", func(s *webhooks.Subscription) { s.Endpoint.URL = "/orders" }},
		{"credentials", func(s *webhooks.Subscription) { s.Endpoint.URL = "https://user@example.org" }},
		{"fragment", func(s *webhooks.Subscription) { s.Endpoint.URL = "https://example.org/#orders" }},
		{"protocol", func(s *webhooks.Subscription) { s.Endpoint.URL = "ftp://example.org" }},
		{"signature scheme", func(s *webhooks.Subscription) { s.Endpoint.Scheme = "unknown" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := valid
			tc.change(&sub)
			if err := sub.Validate(); !errors.Is(err, webhooks.ErrInvalidSubscription) {
				t.Fatalf("Validate returned %v, want ErrInvalidSubscription", err)
			}
		})
	}
}
