package webhooks_test

import (
	"errors"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

func TestClaimRequest(t *testing.T) {
	if err := (webhooks.ClaimRequest{Limit: 1, Lease: time.Second}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, req := range []webhooks.ClaimRequest{{Limit: 1}, {Lease: time.Second}, {Limit: -1, Lease: time.Second}, {Limit: 1, Lease: -1}} {
		if !errors.Is(req.Validate(), webhooks.ErrInvalidClaim) {
			t.Errorf("invalid claim accepted: %+v", req)
		}
	}
}
