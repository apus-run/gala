package webhooks_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/webhooks"
)

func TestPublicationIdentity(t *testing.T) {
	e := webhooks.Event{Tenant: "alpha", ID: "invoice-42", Type: "invoice.paid", Payload: []byte("{ }")}
	if err := e.Validate(); err != nil || !e.Equal(e) {
		t.Fatalf("valid event: %v", err)
	}
	other := e
	other.Tenant = "beta"
	if other.Key() == e.Key() || other.Equal(e) {
		t.Fatal("tenant missing from event key")
	}
	other = e
	other.Payload = []byte("{}")
	if other.Key() != e.Key() || other.Equal(e) {
		t.Fatal("raw payload change must conflict")
	}
	for _, id := range []string{"", "a.b", "a b", "x\r\n", "\x7f", "你好"} {
		other.ID = id
		if !errors.Is(other.Validate(), webhooks.ErrInvalidEvent) {
			t.Errorf("invalid webhook-id %q accepted", id)
		}
	}
	e.Tenant = " "
	if !errors.Is(e.Validate(), webhooks.ErrInvalidEvent) {
		t.Error("blank tenant accepted")
	}
}

func TestLeaseCoversEntireAttempt(t *testing.T) {
	now := time.Unix(12345, 0)
	d := webhooks.Delivery{Lease: "first", LeaseUntil: now.Add(15 * time.Second)}
	const budget = 10 * time.Second
	if !d.CanStart(now, budget) || d.CanStart(now.Add(5*time.Second), budget) ||
		d.CanStart(now.Add(8*time.Second), budget) || d.CanStart(now, 0) {
		t.Fatal("lease must extend past the entire send and settlement budget")
	}
	d.Lease = ""
	if d.CanStart(now, budget) {
		t.Fatal("empty token admitted")
	}
}

func TestSecretRedaction(t *testing.T) {
	const marker = "whsec_SYNTHETIC_KEY"
	s := webhooks.NewSecret(marker)
	s.ExpiresAt = time.Unix(1000, 0).UTC()
	ep := webhooks.Endpoint{ID: "ep", Secrets: []webhooks.Secret{s}}
	d := webhooks.Delivery{ID: "delivery", Endpoint: ep}
	type privateFields struct {
		Name     string
		key      webhooks.Secret
		delivery webhooks.Delivery
	}
	for _, v := range []any{
		s, &s, ep, &ep, d, &d,
		[]webhooks.Secret{s},
		struct{ D *webhooks.Delivery }{&d},
		privateFields{Name: "job", key: s, delivery: d},
	} {
		t.Run(fmt.Sprintf("%T", v), func(t *testing.T) {
			check := func(label, output string) {
				t.Helper()
				if strings.Contains(output, marker) || strings.Contains(output, hex.EncodeToString([]byte(marker))) {
					t.Errorf("%s exposed a signing secret", label)
				}
			}
			for _, format := range []string{"%v", "%+v", "%#v", "%x", "%s"} {
				check(format, fmt.Sprintf(format, v))
			}
			var buf bytes.Buffer
			for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
				buf.Reset()
				slog.New(h).Info("attempt", "input", v)
				check(fmt.Sprintf("%T", h), buf.String())
			}
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			check("JSON", string(b))
		})
	}
}

func TestSecretJSONInput(t *testing.T) {
	var s webhooks.Secret
	if err := json.Unmarshal([]byte(`{"Value":"whsec_dummy","ExpiresAt":"2026-10-02T00:00:00Z"}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Value() != "whsec_dummy" {
		t.Fatal("signer cannot read the configured key")
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"ExpiresAt":"2026-10-02T00:00:00Z"}` {
		t.Fatal("JSON must only contain the expiry")
	}
}
