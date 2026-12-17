//go:build webhookintegration

package webhooks

import (
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
)

func TestHTTPSenderReusesSmallResponses(t *testing.T) {
	var calls atomic.Int32
	s, url := LocalTLSSender(t, func(rw http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if ua := r.UserAgent(); ua != "gala-webhooks" {
			t.Errorf("unexpected user agent %q", ua)
		}
		rw.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(rw, "accepted")
	})
	d := &Delivery{Event: Event{ID: "e", Tenant: "a", Payload: []byte("{}")}, Endpoint: Endpoint{ID: "ep", URL: url, Scheme: SchemeV1, Secrets: []Secret{NewSecret(GenerateSecret())}}}
	var reused atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Reused {
			reused.Add(1)
		}
	}})
	for range 2 {
		if a := s.Send(ctx, d); a.StatusCode != http.StatusAccepted {
			t.Fatal(a)
		}
	}
	if calls.Load() != 2 || reused.Load() != 1 {
		t.Fatal("HTTP/1.1 connection not reused", calls.Load(), reused.Load())
	}
}
